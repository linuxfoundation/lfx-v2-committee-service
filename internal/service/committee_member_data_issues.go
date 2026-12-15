// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	stderrors "errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"github.com/linuxfoundation/lfx-v2-committee-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-committee-service/internal/domain/port"
	"github.com/linuxfoundation/lfx-v2-committee-service/pkg/constants"
	errs "github.com/linuxfoundation/lfx-v2-committee-service/pkg/errors"
	"github.com/linuxfoundation/lfx-v2-committee-service/pkg/utils"
)

// OrgStatus classifies a member's organization id against b2b_org.
type OrgStatus int

const (
	// OrgStatusUnknown means the id could not be checked: no resolver is configured or the
	// lookup failed.
	OrgStatusUnknown OrgStatus = iota
	// OrgStatusNone means the member has no organization id.
	OrgStatusNone
	// OrgStatusMember means the id resolves to a live b2b_org.
	OrgStatusMember
	// OrgStatusNotMember means the id is set but does not resolve to a live b2b_org: it is not
	// SFID-shaped, it is the v1 placeholder, or member-service reports it not found.
	OrgStatusNotMember
)

// B2BOrgChecker classifies organization ids against b2b_org without changing them. Member writes,
// the settings fan-out and the data-issue backfill share it, so the check cannot drift between them.
type B2BOrgChecker struct {
	resolver port.B2BOrgResolver
	memo     *orgResolutionMemo
}

// NewB2BOrgChecker returns a checker that memoizes successful lookups for its lifetime. A nil
// resolver classifies every SFID-shaped id as OrgStatusUnknown.
func NewB2BOrgChecker(resolver port.B2BOrgResolver) *B2BOrgChecker {
	return &B2BOrgChecker{resolver: resolver, memo: newOrgResolutionMemo()}
}

// Status classifies id. On OrgStatusMember it also returns the resolved, normalized SFID. A lookup
// failure returns OrgStatusUnknown with the error.
func (c *B2BOrgChecker) Status(ctx context.Context, id string) (OrgStatus, string, error) {
	id = strings.TrimSpace(id)
	switch {
	case id == "":
		return OrgStatusNone, "", nil
	case !utils.IsSFIDShaped(id), utils.IsV1PlaceholderOrgSFID(id):
		return OrgStatusNotMember, "", nil
	case c == nil || c.resolver == nil:
		return OrgStatusUnknown, "", nil
	}

	lookupCtx, cancel := context.WithTimeout(ctx, b2bOrgLookupTimeout)
	defer cancel()

	sfid, found, err := c.memo.resolveByUID(lookupCtx, c.resolver, id)
	if err != nil {
		return OrgStatusUnknown, "", fmt.Errorf("resolve organization id against b2b_org: %w", err)
	}
	if !found {
		return OrgStatusNotMember, "", nil
	}
	return OrgStatusMember, utils.NormalizeAccountSFID(sfid), nil
}

// MemberDataIssues computes the member's data issues against the committee's current settings.
// status is the result of checking the member's current organization id. When the check could not
// be made (OrgStatusUnknown), organization_not_member is carried over from previous, but only when
// previous held the same organization id.
func MemberDataIssues(ctx context.Context, member, previous *model.CommitteeMember, committee *model.Committee, status OrgStatus) []string {
	orgNotMember := false
	switch status {
	case OrgStatusNotMember:
		orgNotMember = true
	case OrgStatusUnknown:
		if strings.TrimSpace(member.Organization.ID) != "" && previous != nil &&
			strings.TrimSpace(previous.Organization.ID) == strings.TrimSpace(member.Organization.ID) {
			orgNotMember = previous.HasDataIssue(model.DataIssueOrganizationNotMember)
		}
		if strings.TrimSpace(member.Organization.ID) != "" {
			slog.DebugContext(ctx, "organization id could not be checked; carrying over organization_not_member",
				"member_uid", member.UID,
				"organization_id", member.Organization.ID,
				"organization_not_member", orgNotMember,
			)
		}
	}
	return member.ComputeDataIssues(committee, orgNotMember)
}

// orgResolutionMemoKey carries an orgResolutionMemo through a context.
type orgResolutionMemoKey struct{}

// withOrgResolutionMemo returns a context whose member updates share one b2b_org memo, so a loop that
// updates many members (an event fan-out) looks each organization id up once. Only successful
// resolutions are memoized; a failed lookup is retried by the next member.
func withOrgResolutionMemo(ctx context.Context) context.Context {
	return context.WithValue(ctx, orgResolutionMemoKey{}, newOrgResolutionMemo())
}

// orgResolutionMemoFrom returns the memo withOrgResolutionMemo stored, or nil to resolve directly.
func orgResolutionMemoFrom(ctx context.Context) *orgResolutionMemo {
	memo, _ := ctx.Value(orgResolutionMemoKey{}).(*orgResolutionMemo)
	return memo
}

// memberOrgStatus checks the member's organization id for data issues. A lookup failure is logged
// and reported as OrgStatusUnknown; it never fails the write.
func (uc *committeeWriterOrchestrator) memberOrgStatus(ctx context.Context, member *model.CommitteeMember, memo *orgResolutionMemo) OrgStatus {
	checker := &B2BOrgChecker{resolver: uc.b2bOrgResolver, memo: memo}
	status, _, err := checker.Status(ctx, member.Organization.ID)
	if err != nil {
		slog.WarnContext(ctx, "organization id check unavailable; carrying over organization_not_member",
			"error", err,
			"organization_id", member.Organization.ID,
			"member_uid", member.UID,
		)
	}
	return status
}

// PublishMemberIndex re-indexes a stored member and its roster record as an update, without
// writing storage or sending its event or access-control messages.
func (uc *committeeWriterOrchestrator) PublishMemberIndex(ctx context.Context, member *model.CommitteeMember) error {
	if member == nil {
		return errs.NewValidation("committee member cannot be nil")
	}
	indexerMessage := model.CommitteeIndexerMessage{
		Action:         model.ActionUpdated,
		Tags:           member.Tags(),
		IndexingConfig: member.IndexingConfig(),
	}
	built, err := indexerMessage.Build(ctx, member)
	if err != nil {
		return errs.NewUnexpected("failed to build member indexer message", err)
	}
	if err := uc.committeePublisher.Indexer(ctx, constants.IndexCommitteeMemberSubject, built, false); err != nil {
		return err
	}
	return uc.publishMemberRosterIndex(ctx, model.ActionUpdated, member, false)
}

// reconcileMemberDataIssues closes the race between a member write and a change to enable_voting or
// business_email_required. The write computed member's data issues against snapshot, read before the
// write. If a setting changed in between, the settings refresh may have listed the member before the
// write landed and skipped it, so neither stored codes for the current settings. After the write,
// this re-reads the committee and, when either setting differs from snapshot, recomputes the stored
// member's settings-dependent codes and stores them under the member's revision, retrying on a
// revision conflict. That write changes only derived data, so it is marked as a committee projection
// and is not audited as a second mutation. It sets member.DataIssues to the stored codes, both when
// it wrote them and when the settings refresh already had, so the caller publishes the reconciled
// codes rather than the ones it computed. A failure is logged and leaves member as written: the
// write has committed.
func (uc *committeeWriterOrchestrator) reconcileMemberDataIssues(ctx context.Context, snapshot *model.Committee, member *model.CommitteeMember) {
	for attempt := 0; ; attempt++ {
		current, err := LoadCommitteeForDataIssues(ctx, uc.committeeReader, member.CommitteeUID)
		if err != nil {
			slog.WarnContext(ctx, "failed to re-read committee settings after member write; data issues may be stale",
				"error", err, "member_uid", member.UID, "committee_uid", member.CommitteeUID)
			return
		}
		if SameDataIssueSettings(snapshot, current) {
			return
		}
		if attempt == maxDataIssueRefreshAttempts {
			slog.WarnContext(ctx, "member data issues not reconciled after repeated conflicts or settings changes",
				"member_uid", member.UID, "committee_uid", member.CommitteeUID)
			return
		}
		stored, revision, err := uc.committeeReader.GetMember(ctx, member.UID)
		if err != nil {
			slog.WarnContext(ctx, "failed to re-read member after a settings change; data issues may be stale",
				"error", err, "member_uid", member.UID, "committee_uid", member.CommitteeUID)
			return
		}
		if !stored.RefreshSettingsDataIssues(current) {
			member.DataIssues = slices.Clone(stored.DataIssues)
			return
		}
		updated, err := uc.committeeWriter.UpdateMember(model.WithCommitteeProjection(ctx), stored, revision)
		if err != nil {
			var conflict errs.Conflict
			if stderrors.As(err, &conflict) {
				continue
			}
			slog.WarnContext(ctx, "failed to store member data issues after a settings change",
				"error", err, "member_uid", member.UID, "committee_uid", member.CommitteeUID)
			return
		}
		slog.InfoContext(ctx, "committee settings changed during member write; data issues recomputed",
			"member_uid", member.UID, "committee_uid", member.CommitteeUID)
		member.DataIssues = slices.Clone(updated.DataIssues)
		snapshot = current
	}
}

// committeeSettingsReader is the part of a committee reader that LoadCommitteeForDataIssues needs.
type committeeSettingsReader interface {
	GetBase(ctx context.Context, uid string) (*model.CommitteeBase, uint64, error)
	GetSettings(ctx context.Context, uid string) (*model.CommitteeSettings, uint64, error)
}

// LoadCommitteeForDataIssues reads the committee and its settings that data issues are computed
// against. Missing settings are treated as empty settings, as member writes do.
func LoadCommitteeForDataIssues(ctx context.Context, reader committeeSettingsReader, committeeUID string) (*model.Committee, error) {
	base, _, err := reader.GetBase(ctx, committeeUID)
	if err != nil {
		return nil, err
	}
	settings, _, err := reader.GetSettings(ctx, committeeUID)
	if err != nil {
		var notFound errs.NotFound
		if !stderrors.As(err, &notFound) {
			return nil, err
		}
	}
	if settings == nil {
		settings = &model.CommitteeSettings{}
	}
	return &model.Committee{CommitteeBase: *base, CommitteeSettings: settings}, nil
}

// maxDataIssueRefreshAttempts bounds the revision-conflict retries of one member's data-issue refresh.
const maxDataIssueRefreshAttempts = 3

// maxDataIssueRefreshPasses bounds how often a refresh starts over because enable_voting or
// business_email_required changed again while it ran.
const maxDataIssueRefreshPasses = 3

// SameDataIssueSettings reports whether two committee snapshots agree on every setting the
// settings-dependent data issues are computed from.
func SameDataIssueSettings(a, b *model.Committee) bool {
	businessEmailRequired := func(c *model.Committee) bool {
		return c.CommitteeSettings != nil && c.BusinessEmailRequired
	}
	return a.EnableVoting == b.EnableVoting && businessEmailRequired(a) == businessEmailRequired(b)
}

// refreshMemberDataIssues recomputes the settings-dependent data issues of every member of a
// committee after enable_voting or business_email_required changed, and stores and re-indexes the
// members whose codes changed. It writes storage directly: no validation, no member event and no
// access-control message, because nothing a caller owns changed. organization_not_member is kept
// as stored; it does not depend on the committee's settings.
//
// A pass computes every member against one committee snapshot. The other setting can change while
// the pass runs, and a concurrent refresh for that change can store its codes before this pass
// overwrites them with the older snapshot. So after its member writes, a pass re-reads the committee
// and starts over when either setting differs from its snapshot.
func (h *committeeMemberHandler) refreshMemberDataIssues(ctx context.Context, committeeUID string) error {
	if h.committeeWriter == nil || h.committeeWriterOrchestrator == nil {
		return errs.NewValidation("committee writer and orchestrator are required to refresh member data issues")
	}
	committee, err := LoadCommitteeForDataIssues(ctx, h.committeeReader, committeeUID)
	if err != nil {
		return err
	}
	for pass := 1; ; pass++ {
		errPass := h.refreshMemberDataIssuesPass(ctx, committee)

		current, err := LoadCommitteeForDataIssues(ctx, h.committeeReader, committeeUID)
		if err != nil {
			return stderrors.Join(errPass, err)
		}
		if SameDataIssueSettings(committee, current) {
			return errPass
		}
		if pass == maxDataIssueRefreshPasses {
			return stderrors.Join(errPass, errs.NewServiceUnavailable("committee settings kept changing during the member data issue refresh; retry later"))
		}
		slog.InfoContext(ctx, "committee settings changed during member data issue refresh; starting over",
			"committee_uid", committeeUID,
			"pass", pass,
			"enable_voting", current.EnableVoting,
			"business_email_required", current.CommitteeSettings != nil && current.BusinessEmailRequired)
		committee = current
	}
}

// refreshMemberDataIssuesPass refreshes every member of the committee against one committee
// snapshot and returns the joined failures.
func (h *committeeMemberHandler) refreshMemberDataIssuesPass(ctx context.Context, committee *model.Committee) error {
	committeeUID := committee.CommitteeBase.UID
	members, err := h.committeeReader.ListMembersByCommittee(ctx, committeeUID)
	if err != nil {
		return err
	}

	var refreshErrors []error
	refreshed := 0
	for _, listed := range members {
		if !listed.RefreshSettingsDataIssues(committee) {
			continue
		}
		member, errRefresh := h.storeMemberDataIssues(ctx, committee, listed.UID)
		if errRefresh != nil {
			slog.ErrorContext(ctx, "failed to refresh member data issues",
				"member_uid", listed.UID, "committee_uid", committeeUID, "error", errRefresh)
			refreshErrors = append(refreshErrors, errRefresh)
			continue
		}
		if member == nil {
			continue
		}
		refreshed++
		if errIndex := h.committeeWriterOrchestrator.PublishMemberIndex(ctx, member); errIndex != nil {
			slog.ErrorContext(ctx, "failed to re-index member after data issue refresh",
				"member_uid", member.UID, "committee_uid", committeeUID, "error", errIndex)
			refreshErrors = append(refreshErrors, errIndex)
		}
	}

	slog.InfoContext(ctx, "member data issues refreshed",
		"committee_uid", committeeUID,
		"members_listed", len(members),
		"members_refreshed", refreshed,
		"failures", len(refreshErrors))

	return stderrors.Join(refreshErrors...)
}

// storeMemberDataIssues re-reads one member, recomputes its settings-dependent data issues and
// stores them, retrying on a revision conflict. It returns nil when the stored member is already
// current, for example because a concurrent write recomputed it.
func (h *committeeMemberHandler) storeMemberDataIssues(ctx context.Context, committee *model.Committee, memberUID string) (*model.CommitteeMember, error) {
	var lastErr error
	for attempt := 0; attempt < maxDataIssueRefreshAttempts; attempt++ {
		member, revision, err := h.committeeReader.GetMember(ctx, committee.CommitteeBase.UID, memberUID)
		if err != nil {
			return nil, err
		}
		if !member.RefreshSettingsDataIssues(committee) {
			return nil, nil
		}
		updated, err := h.committeeWriter.UpdateMember(ctx, member, revision)
		if err == nil {
			return updated, nil
		}
		var conflict errs.Conflict
		if !stderrors.As(err, &conflict) {
			return nil, err
		}
		lastErr = err
	}
	return nil, lastErr
}
