// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package sync

import (
	"context"
	stderrors "errors"
	"flag"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/linuxfoundation/lfx-v2-committee-service/cmd/committee-cli/commands"
	"github.com/linuxfoundation/lfx-v2-committee-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-committee-service/internal/service"
	"github.com/linuxfoundation/lfx-v2-committee-service/pkg/constants"
	"github.com/linuxfoundation/lfx-v2-committee-service/pkg/errors"
	"github.com/linuxfoundation/lfx-v2-committee-service/pkg/utils"
)

// orgClearingReleased is when v0.4.15 shipped the b2b_org check that clears organization ids on
// write (LFXV2-2400). Members with organization_not_member written after it point at a write path
// that still stores such ids.
const orgClearingReleased = "2026-07-09T17:34:07Z"

// maxMemberDataIssueAttempts bounds the revision-conflict retries of one member's write.
const maxMemberDataIssueAttempts = 3

type memberDataIssuesSubcommand struct{}

func (s *memberDataIssuesSubcommand) Name() string { return "member-data-issues" }

func (s *memberDataIssuesSubcommand) Help() string {
	return "recompute and store every committee member's data_issues (b2b_org lookups included) and re-index changed members (idempotent; --reindex re-indexes unchanged members too)"
}

// memberDataIssuesStats extends the shared counters with the per-code results and the
// organization_not_member breakdown used to find the write path that still stores bad ids.
type memberDataIssuesStats struct {
	*commands.Stats
	byCode                   map[string]int
	orgNotMemberPlaceholder  int
	orgNotMemberCreatedSince int
	orgNotMemberUpdatedSince int
	lookupUnknown            int
	reindexed                int
	orphaned                 int
}

func (s *memberDataIssuesSubcommand) Run(ctx context.Context, rc commands.RunContext) error {
	slog.DebugContext(ctx, "starting subcommand", "subcommand", s.Name(), "args", rc.Args)

	fs := flag.NewFlagSet("member-data-issues", flag.ContinueOnError)
	fs.Usage = func() {
		_, _ = fmt.Fprintf(fs.Output(), "usage: committee-cli sync member-data-issues [flags]\n\nflags:\n")
		fs.PrintDefaults()
	}
	committeeUID := fs.String("committee-uid", "", "limit the run to members of a single committee UID")
	memberUID := fs.String("member-uid", "", "limit the run to a single member UID")
	sleep := fs.Duration("sleep", 0, "wait after each b2b_org lookup (e.g. 50ms) to limit load on member-service")
	since := fs.String("since", orgClearingReleased, "RFC 3339 time; organization_not_member members created or updated after it are counted separately")
	reindex := fs.Bool("reindex", false, "also re-index members whose stored data_issues are already current (repairs a re-index that failed after the write)")
	dryRun := fs.Bool("dry-run", true, "compute what would be written without writing (pass --dry-run=false to write)")
	if err := fs.Parse(rc.Args); err != nil {
		if err == flag.ErrHelp {
			return nil
		}
		return err
	}

	sinceTime, errSince := time.Parse(time.RFC3339, *since)
	if errSince != nil {
		return errors.NewValidation("--since must be an RFC 3339 time", errSince)
	}
	if *reindex && rc.AuditEnabled {
		// The audited publisher drops member index messages, and an unchanged member has no storage
		// write to capture a projection, so --reindex would count members it never re-indexed.
		return errors.NewValidation("--reindex is refused while committee auditing is enabled (COMMITTEE_AUDIT_ENABLED): member index messages are not published; use the audit bootstrap/replay workflow")
	}
	if rc.CommitteeReader == nil {
		return errors.NewUnexpected("CommitteeReader is not wired in RunContext")
	}
	if rc.CommitteeMemberWriter == nil {
		return errors.NewUnexpected("CommitteeMemberWriter is not wired in RunContext")
	}
	if rc.CommitteeWriterOrchestrator == nil {
		return errors.NewUnexpected("CommitteeWriterOrchestrator is not wired in RunContext")
	}
	if rc.B2BOrgResolver == nil {
		return errors.NewUnexpected("B2BOrgResolver is not wired in RunContext")
	}

	rc.DryRun = *dryRun
	ctx = context.WithValue(ctx, constants.AuthorizationContextID, "Bearer lfx-v2-committee-service")

	stats := &memberDataIssuesStats{Stats: commands.NewStats(), byCode: map[string]int{}}
	stats.DryRun = rc.DryRun
	checker := service.NewB2BOrgChecker(rc.B2BOrgResolver)
	committees := map[string]*model.Committee{}
	// decidedAgainst records, per committee, each settings snapshot that a member was decided against:
	// members skipped as current, every member of a dry run, members store found already current on
	// its fresh read, and members store wrote (as of its post-write check). Nothing re-reads the
	// settings after those decisions, so a settings change during the run is caught after the scan.
	decidedAgainst := map[string][]*model.Committee{}
	lookedUp := map[string]bool{}

	// lookup checks an organization id and applies --sleep after each id that has not yet been looked
	// up successfully. The checker memoizes only successful lookups, so a failed id reaches
	// member-service again, from the next member holding it or from the write path, and is throttled
	// again. errSleep is set only when ctx ends during the wait.
	lookup := func(id string) (status service.OrgStatus, errStatus, errSleep error) {
		id = strings.TrimSpace(id)
		status, _, errStatus = checker.Status(ctx, id)
		if id != "" && !lookedUp[id] {
			if errStatus == nil {
				lookedUp[id] = true
			}
			if *sleep > 0 {
				errSleep = sleepWithCtx(ctx, *sleep)
			}
		}
		return status, errStatus, errSleep
	}

	visit := func(member *model.CommitteeMember) error {
		stats.Total++
		if *committeeUID != "" && member.CommitteeUID != *committeeUID {
			stats.Skipped++
			return nil
		}
		if *memberUID != "" && member.UID != *memberUID {
			stats.Skipped++
			return nil
		}

		// The kv and dual modes keep the members an earlier committee delete, or a failed member cleanup
		// during one, left behind, until storage prune-orphans removes them. They have no settings to compute codes against, so they are skipped, whether
		// the committee was gone before the scan or is deleted while the run writes its members.
		skipOrphan := func() {
			slog.WarnContext(ctx, "skipping member of a committee that no longer exists; run storage prune-orphans",
				"member_uid", member.UID, "committee_uid", member.CommitteeUID)
			stats.orphaned++
			stats.Skipped++
		}

		committee, errCommittee := s.committee(ctx, rc, committees, member.CommitteeUID)
		if isNotFound(errCommittee) {
			skipOrphan()
			return nil
		}
		if errCommittee != nil {
			slog.WarnContext(ctx, "failed to read committee for member data issues",
				"member_uid", member.UID, "committee_uid", member.CommitteeUID, "error", errCommittee)
			stats.Failed++
			return nil
		}

		status, errStatus, errSleep := lookup(member.Organization.ID)
		if errStatus != nil {
			slog.WarnContext(ctx, "organization id check unavailable; carrying over organization_not_member",
				"member_uid", member.UID, "organization_id", member.Organization.ID, "error", errStatus)
			stats.lookupUnknown++
		}
		if errSleep != nil {
			return errSleep
		}

		want := service.MemberDataIssues(ctx, member, member, committee, status)
		stats.count(member, want, sinceTime)
		current := slices.Equal(want, member.DataIssues)
		if rc.DryRun || (current && !*reindex) {
			recordSnapshot(decidedAgainst, member.CommitteeUID, committee)
		}

		if current {
			if !*reindex {
				stats.Skipped++
				return nil
			}
			// Re-index a fresh read, not the scan-time copy: a member update that committed since
			// the scan must not be replaced in search by the older snapshot.
			if !rc.DryRun {
				if err := s.store(ctx, rc, lookup, committees, decidedAgainst, member.UID, member.CommitteeUID, true); err != nil {
					if stderrors.Is(err, errCommitteeGone) {
						skipOrphan()
						return nil
					}
					slog.WarnContext(ctx, "failed to re-index member",
						"member_uid", member.UID, "committee_uid", member.CommitteeUID, "error", err)
					stats.Failed++
					return nil
				}
			}
			stats.reindexed++
			return nil
		}

		slog.InfoContext(ctx, "member data issues changed",
			"member_uid", member.UID,
			"committee_uid", member.CommitteeUID,
			"stored", member.DataIssues,
			"computed", want,
			"dry_run", rc.DryRun,
		)
		if rc.DryRun {
			stats.Updated++
			return nil
		}

		if err := s.store(ctx, rc, lookup, committees, decidedAgainst, member.UID, member.CommitteeUID, *reindex); err != nil {
			if stderrors.Is(err, errCommitteeGone) {
				skipOrphan()
				return nil
			}
			slog.WarnContext(ctx, "failed to store member data issues",
				"member_uid", member.UID, "committee_uid", member.CommitteeUID, "error", err)
			stats.Failed++
			return nil
		}
		stats.Updated++
		return nil
	}

	// Every read is strict: a member that cannot be read fails the run, so a partial repair cannot
	// exit successfully. --committee-uid reads only that committee's members (ListMembersByCommittee
	// would skip an unreadable one); visit's committee filter then matches every member it is given.
	var errEach error
	switch {
	case *memberUID != "":
		member, _, errGet := rc.CommitteeReader.GetMember(ctx, *memberUID)
		if errGet != nil {
			return errGet
		}
		errEach = visit(member)
	case *committeeUID != "":
		errEach = rc.CommitteeReader.EachCommitteeMemberStrict(ctx, *committeeUID, visit)
	default:
		errEach = rc.CommitteeReader.EachMemberStrict(ctx, visit)
	}
	if errEach != nil {
		return errors.NewUnexpected("failed to stream members", errEach)
	}

	stats.log(ctx, sinceTime)
	changed := settingsChangedDuringRun(ctx, rc, decidedAgainst)

	if stats.Failed > 0 {
		return errors.NewUnexpected(fmt.Sprintf("%d member(s) failed to update", stats.Failed))
	}
	if len(changed) > 0 {
		return errors.NewServiceUnavailable(fmt.Sprintf("enable_voting or business_email_required changed during the run for %d committee(s), so some members were checked against superseded settings; rerun with --committee-uid for: %s", len(changed), strings.Join(changed, ", ")))
	}
	return nil
}

// errCommitteeGone reports that a member's committee was deleted while the run handled the member.
var errCommitteeGone = stderrors.New("committee no longer exists")

// isNotFound reports whether err is a NotFound error.
func isNotFound(err error) bool {
	var notFound errors.NotFound
	return stderrors.As(err, &notFound)
}

// settingsChangedDuringRun re-reads each committee whose members were judged against a cached
// settings snapshot, and returns, sorted, the committees where any such snapshot differs from the
// current settings, or whose settings cannot be re-read. A committee deleted during the run is left
// out: its members are orphans a rerun would skip. The settings-change refresh normally fixes those
// members, but it is best-effort, so the run reports them rather than claim they are current.
func settingsChangedDuringRun(ctx context.Context, rc commands.RunContext, decidedAgainst map[string][]*model.Committee) []string {
	var changed []string
	for committeeUID, snapshots := range decidedAgainst {
		current, err := service.LoadCommitteeForDataIssues(ctx, rc.CommitteeReader, committeeUID)
		if isNotFound(err) {
			slog.WarnContext(ctx, "committee deleted during the run; its members are orphans for storage prune-orphans",
				"committee_uid", committeeUID)
			continue
		}
		if err != nil {
			slog.WarnContext(ctx, "failed to re-read committee settings after the scan; its members may need a rerun",
				"committee_uid", committeeUID, "error", err)
			changed = append(changed, committeeUID)
			continue
		}
		for _, snapshot := range snapshots {
			if !service.SameDataIssueSettings(snapshot, current) {
				slog.WarnContext(ctx, "committee settings changed during the run; its members may need a rerun",
					"committee_uid", committeeUID)
				changed = append(changed, committeeUID)
				break
			}
		}
	}
	slices.Sort(changed)
	return changed
}

// recordSnapshot adds committee to the snapshots decided against for committeeUID, unless the latest
// one recorded has the same settings. store reloads the committee on every call, so comparing
// pointers would keep one snapshot per member it handles.
func recordSnapshot(decidedAgainst map[string][]*model.Committee, committeeUID string, committee *model.Committee) {
	if seen := decidedAgainst[committeeUID]; len(seen) == 0 || !service.SameDataIssueSettings(seen[len(seen)-1], committee) {
		decidedAgainst[committeeUID] = append(seen, committee)
	}
}

// orgLookup checks an organization id with --sleep throttling; see the lookup closure in Run.
type orgLookup func(id string) (status service.OrgStatus, errStatus, errSleep error)

// committee returns the committee and settings the member's data issues are computed against,
// read once per committee (store replaces it with each fresh read). Run re-reads it after the scan
// to catch a settings change that this cached copy missed.
func (s *memberDataIssuesSubcommand) committee(ctx context.Context, rc commands.RunContext, cache map[string]*model.Committee, committeeUID string) (*model.Committee, error) {
	if committee, ok := cache[committeeUID]; ok {
		return committee, nil
	}
	committee, err := service.LoadCommitteeForDataIssues(ctx, rc.CommitteeReader, committeeUID)
	if err != nil {
		return nil, err
	}
	cache[committeeUID] = committee
	return committee, nil
}

// store re-reads the member and then its committee, recomputes its data issues on the fresh copies
// and writes the member straight to storage (no validation and no member event, since nothing a
// caller owns changed), then re-indexes it. It retries on a revision conflict. A settings refresh
// that rewrites the member fails this write on its revision. The fresh committee replaces the cached
// one. The b2b_org check is repeated for the fresh copy's organization id through lookup, whose memo
// makes that free unless the id changed meanwhile or its earlier lookup failed, in which case --sleep
// throttles it again. After a write it re-reads the committee and starts
// over when enable_voting or business_email_required changed meanwhile. A member already current is
// left unwritten (with reindex, it is re-indexed). The committee a member was found current against,
// or written against once the post-write check confirms it, is recorded in decidedAgainst, so Run's
// post-scan check reports a settings change after that read. A committee deleted meanwhile returns
// errCommitteeGone, so Run counts the member as orphaned rather than failed.
func (s *memberDataIssuesSubcommand) store(ctx context.Context, rc commands.RunContext, lookup orgLookup,
	committees map[string]*model.Committee, decidedAgainst map[string][]*model.Committee,
	memberUID, committeeUID string, reindex bool) error {
	var lastErr error
	for attempt := 0; attempt < maxMemberDataIssueAttempts; attempt++ {
		fresh, revision, err := rc.CommitteeReader.GetMember(ctx, memberUID)
		if err != nil {
			return err
		}
		committee, err := service.LoadCommitteeForDataIssues(ctx, rc.CommitteeReader, committeeUID)
		if isNotFound(err) {
			return errCommitteeGone
		}
		if err != nil {
			return err
		}
		committees[committeeUID] = committee
		status, errStatus, errSleep := lookup(fresh.Organization.ID)
		if errStatus != nil {
			slog.WarnContext(ctx, "organization id check unavailable; carrying over organization_not_member",
				"member_uid", fresh.UID, "organization_id", fresh.Organization.ID, "error", errStatus)
		}
		if errSleep != nil {
			return errSleep
		}
		want := service.MemberDataIssues(ctx, fresh, fresh, committee, status)
		if slices.Equal(want, fresh.DataIssues) {
			recordSnapshot(decidedAgainst, committeeUID, committee)
			if reindex {
				return rc.CommitteeWriterOrchestrator.PublishMemberIndex(ctx, fresh)
			}
			return nil
		}
		// Write a copy so a failed attempt leaves what was read untouched.
		toWrite := *fresh
		toWrite.DataIssues = want
		updated, err := rc.CommitteeMemberWriter.UpdateMember(ctx, &toWrite, revision)
		if err != nil {
			var conflict errors.Conflict
			if stderrors.As(err, &conflict) {
				lastErr = err
				continue
			}
			return err
		}
		if updated == nil {
			updated = &toWrite
		}
		if err := rc.CommitteeWriterOrchestrator.PublishMemberIndex(ctx, updated); err != nil {
			return errors.NewUnexpected("member data issues stored but not re-indexed; rerun with --reindex", err)
		}
		// A settings refresh that lands after the committee read above can skip this member, because
		// its stored codes still matched the new settings when the refresh listed it, and then this
		// write stores codes from the superseded settings. Re-read the settings and, if they changed,
		// recompute against the current values.
		current, err := service.LoadCommitteeForDataIssues(ctx, rc.CommitteeReader, committeeUID)
		if isNotFound(err) {
			return errCommitteeGone
		}
		if err != nil {
			return err
		}
		if service.SameDataIssueSettings(committee, current) {
			recordSnapshot(decidedAgainst, committeeUID, committee)
			return nil
		}
		committees[committeeUID] = current
		lastErr = errors.NewServiceUnavailable("committee settings changed while the member's data issues were written; rerun for this member")
	}
	return lastErr
}

// count records the computed codes for the summary.
func (st *memberDataIssuesStats) count(member *model.CommitteeMember, issues []string, since time.Time) {
	for _, issue := range issues {
		st.byCode[issue]++
		if issue != model.DataIssueOrganizationNotMember {
			continue
		}
		if utils.IsV1PlaceholderOrgSFID(member.Organization.ID) {
			st.orgNotMemberPlaceholder++
		}
		if member.CreatedAt.After(since) {
			st.orgNotMemberCreatedSince++
		}
		if member.UpdatedAt.After(since) {
			st.orgNotMemberUpdatedSince++
		}
	}
}

func (st *memberDataIssuesStats) log(ctx context.Context, since time.Time) {
	st.Log(ctx, "sync member-data-issues")
	codes := make([]string, 0, len(st.byCode))
	for code, n := range st.byCode {
		codes = append(codes, fmt.Sprintf("%s=%d", code, n))
	}
	slices.Sort(codes)
	slog.InfoContext(ctx, "SUMMARY sync member-data-issues",
		"members_by_code", strings.Join(codes, " "),
		"organization_not_member_placeholder", st.orgNotMemberPlaceholder,
		"organization_not_member_created_since", st.orgNotMemberCreatedSince,
		"organization_not_member_updated_since", st.orgNotMemberUpdatedSince,
		"since", since.Format(time.RFC3339),
		"org_lookup_unknown", st.lookupUnknown,
		"reindexed_unchanged", st.reindexed,
		"orphaned", st.orphaned,
		"dry_run", st.DryRun,
	)
}
