// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package sync

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/linuxfoundation/lfx-v2-committee-service/cmd/committee-cli/commands"
	"github.com/linuxfoundation/lfx-v2-committee-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-committee-service/internal/domain/port"
	"github.com/linuxfoundation/lfx-v2-committee-service/internal/infrastructure/composite"
	"github.com/linuxfoundation/lfx-v2-committee-service/internal/service"
	"github.com/linuxfoundation/lfx-v2-committee-service/pkg/constants"
	errs "github.com/linuxfoundation/lfx-v2-committee-service/pkg/errors"
)

// totalMembersAttributeSubcommand reconciles CommitteeBase.TotalMembers against actual member counts.
// A real run recounts each committee in the primary store (RecountTotalMembers), which counts and
// writes in one step; a dry run only compares the stored counter with the listed members.
//
// With --drift-only (PostgreSQL primary only) it recounts just the committees whose counter differs
// from their member rows, found by one query per batch instead of reading every committee, which
// makes it cheap enough to run as a scheduled job.
//
// A real run publishes each changed committee to the legacy committee index subject, as the
// member-event handler does; under audit the publisher drops that subject and the reindex event
// recorded with the write updates the index instead.
type totalMembersAttributeSubcommand struct {
	// drift opens the drift query; nil uses rc.PostgresStore. Tests replace it.
	drift func(ctx context.Context, rc commands.RunContext) (port.CommitteeTotalMembersDrift, func(), error)
}

func (s *totalMembersAttributeSubcommand) Name() string { return "total-members-attribute" }

func (s *totalMembersAttributeSubcommand) Help() string {
	return "reconcile CommitteeBase.TotalMembers against the actual member count in the primary store"
}

func (s *totalMembersAttributeSubcommand) Run(ctx context.Context, rc commands.RunContext) error {
	slog.DebugContext(ctx, "starting subcommand", "subcommand", s.Name(), "args", rc.Args)

	fs := flag.NewFlagSet("total-members-attribute", flag.ContinueOnError)
	fs.Usage = func() {
		_, _ = fmt.Fprintf(fs.Output(), "usage: committee-cli sync total-members-attribute [flags]\n\nflags:\n")
		fs.PrintDefaults()
	}
	committeeUID := fs.String("committee-uid", "", "limit sync to a single committee UID")
	projectUID := fs.String("project-uid", "", "limit sync to committees belonging to a project")
	sleep := fs.Duration("sleep", 0, "wait between each committee update (e.g. 200ms, 1s)")
	dryRun := fs.Bool("dry-run", false, "compute diffs without writing")
	driftOnly := fs.Bool("drift-only", false, "recount only the committees whose counter differs from their member rows, found with a "+
		"PostgreSQL query (dual-pg and postgres modes); for a scheduled job")
	if err := fs.Parse(rc.Args); err != nil {
		if err == flag.ErrHelp {
			return nil
		}
		return err
	}

	if *driftOnly {
		if *committeeUID != "" || *projectUID != "" || *sleep != 0 {
			return fmt.Errorf("--drift-only cannot be combined with --committee-uid, --project-uid or --sleep")
		}
		return s.runDriftOnly(ctx, rc, *dryRun)
	}

	if *committeeUID != "" && *projectUID != "" {
		return fmt.Errorf("--committee-uid and --project-uid are mutually exclusive")
	}

	rc.DryRun = *dryRun
	if !rc.DryRun && rc.Publisher == nil {
		return errs.NewUnexpected("Publisher is not wired in RunContext")
	}

	uids, err := s.resolveUIDs(ctx, rc, *committeeUID)
	if err != nil {
		return err
	}

	stats := commands.NewStats()
	stats.Total = len(uids)
	stats.DryRun = rc.DryRun

	// A single named committee is published to the index even when its counter is already right, so
	// rerunning one whose earlier index publish failed repairs the index too.
	republish := *committeeUID != ""
	var failed []string
	for _, uid := range uids {
		if err := s.syncOne(ctx, rc, uid, *projectUID, *sleep, republish, stats); err != nil {
			// syncOne already logged and incremented stats.Failed; keep going
			failed = append(failed, uid)
		}
	}

	stats.Log(ctx, "sync total-members-attribute")

	if stats.Failed > 0 {
		return failedCommitteesError(failed)
	}
	return nil
}

// runDriftOnly lists the drifting committees with the PostgreSQL drift query and recounts them in
// batches until none is left (service.ReconcileTotalMembers). The drift query reads PostgreSQL, so
// PostgreSQL must be the primary store. A dry run lists every drifting committee and writes nothing.
func (s *totalMembersAttributeSubcommand) runDriftOnly(ctx context.Context, rc commands.RunContext, dryRun bool) error {
	if !composite.Mode(rc.StorageMode).PostgresIsPrimary() {
		return fmt.Errorf("--drift-only needs PostgreSQL as the primary store (%s=dual-pg or postgres), not %q", composite.EnvStorageMode, rc.StorageMode)
	}
	open := s.drift
	if open == nil {
		open = func(ctx context.Context, rc commands.RunContext) (port.CommitteeTotalMembersDrift, func(), error) {
			if rc.PostgresStore == nil {
				return nil, nil, fmt.Errorf("--drift-only needs a PostgreSQL connection")
			}
			return rc.PostgresStore(ctx)
		}
	}
	if !dryRun && rc.Publisher == nil {
		return errs.NewUnexpected("Publisher is not wired in RunContext")
	}
	drift, closeDrift, err := open(ctx, rc)
	if err != nil {
		return err
	}
	defer closeDrift()

	stats := commands.NewStats()
	stats.DryRun = dryRun
	if dryRun {
		for after := ""; ; {
			uids, err := drift.ListTotalMembersDrift(ctx, after, service.TotalMembersReconcileBatch)
			if err != nil {
				return fmt.Errorf("failed to list committees with total_members drift: %w", err)
			}
			if len(uids) == 0 {
				break
			}
			for _, uid := range uids {
				slog.InfoContext(ctx, "total_members drift detected", "committee_uid", uid, "dry_run", true)
			}
			stats.Total += len(uids)
			stats.Updated += len(uids)
			after = uids[len(uids)-1]
		}
		stats.Log(ctx, "sync total-members-attribute --drift-only")
		return nil
	}

	ctx = context.WithValue(ctx, constants.AuthorizationContextID, "Bearer lfx-v2-committee-service")
	publish := func(ctx context.Context, committee *model.CommitteeBase) error {
		return service.PublishCommitteeIndexUpdate(ctx, rc.CommitteeReader, rc.Publisher, committee)
	}
	repaired, failed, err := service.ReconcileTotalMembers(ctx, drift, rc.CommitteeBaseWriter, publish, service.TotalMembersReconcileBatch)
	stats.Total, stats.Updated, stats.Failed = repaired+len(failed), repaired, len(failed)
	stats.Log(ctx, "sync total-members-attribute --drift-only")
	if err != nil {
		return fmt.Errorf("total_members reconcile did not finish: %w", err)
	}
	if len(failed) > 0 {
		return failedCommitteesError(failed)
	}
	return nil
}

// maxFailedUIDsInError bounds how many failed committee uids an error names.
const maxFailedUIDsInError = 20

// failedCommitteesError names the committees that failed, so each can be rerun with --committee-uid,
// which also republishes a committee whose counter a failed run already repaired.
func failedCommitteesError(failed []string) error {
	named := failed
	more := ""
	if len(named) > maxFailedUIDsInError {
		named = named[:maxFailedUIDsInError]
		more = fmt.Sprintf(" and %d more (see the warnings above)", len(failed)-maxFailedUIDsInError)
	}
	return fmt.Errorf("%d committee(s) failed the total_members recount or index publish; rerun each with --committee-uid: %s%s",
		len(failed), strings.Join(named, ", "), more)
}

func (s *totalMembersAttributeSubcommand) resolveUIDs(ctx context.Context, rc commands.RunContext, committeeUID string) ([]string, error) {
	if committeeUID != "" {
		slog.DebugContext(ctx, "syncing single committee", "committee_uid", committeeUID)
		return []string{committeeUID}, nil
	}
	slog.DebugContext(ctx, "no committee-uid provided, listing all committees")
	uids, err := rc.CommitteeReader.ListAllUIDs(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to list committee UIDs: %w", err)
	}
	slog.DebugContext(ctx, "committees to sync", "total", len(uids))
	return uids, nil
}

func (s *totalMembersAttributeSubcommand) syncOne(ctx context.Context, rc commands.RunContext, uid, projectUID string, sleep time.Duration, republish bool, stats *commands.Stats) error {
	ctx = context.WithValue(ctx, constants.AuthorizationContextID, "Bearer lfx-v2-committee-service")

	base, _, err := rc.CommitteeReader.GetBase(ctx, uid)
	if err != nil {
		stats.Failed++
		slog.WarnContext(ctx, "failed to get committee base", "committee_uid", uid, "error", err)
		return err
	}

	if projectUID != "" && base.ProjectUID != projectUID {
		slog.DebugContext(ctx, "skipping committee, project does not match",
			"committee_uid", uid,
			"committee_project_uid", base.ProjectUID,
			"filter_project_uid", projectUID,
		)
		stats.Skipped++
		return nil
	}

	if rc.DryRun {
		members, err := rc.CommitteeReader.ListMembersByCommittee(ctx, uid)
		if err != nil {
			stats.Failed++
			slog.WarnContext(ctx, "failed to list members", "committee_uid", uid, "error", err)
			return err
		}
		if base.TotalMembers == len(members) {
			slog.DebugContext(ctx, "skipping committee, total_members already correct",
				"committee_uid", uid,
				"total_members", base.TotalMembers,
			)
			stats.Skipped++
			return nil
		}
		slog.InfoContext(ctx, "total_members drift detected",
			"committee_uid", uid,
			"was", base.TotalMembers,
			"now", len(members),
			"dry_run", true,
		)
		stats.Updated++
		return nil
	}

	updated, changed, err := rc.CommitteeBaseWriter.RecountTotalMembers(ctx, uid)
	if err != nil {
		stats.Failed++
		slog.WarnContext(ctx, "failed to recount committee total_members",
			"committee_uid", uid,
			"error", err,
		)
		return err
	}
	if !changed {
		if republish {
			current, _, err := rc.CommitteeReader.GetBase(ctx, uid)
			if err == nil {
				err = service.PublishCommitteeIndexUpdate(ctx, rc.CommitteeReader, rc.Publisher, current)
			}
			if err != nil {
				stats.Failed++
				slog.WarnContext(ctx, "failed to republish the committee to the index", "committee_uid", uid, "error", err)
				return err
			}
			slog.InfoContext(ctx, "total_members already correct; republished the committee to the index",
				"committee_uid", uid,
				"total_members", current.TotalMembers,
			)
			stats.Skipped++
			return nil
		}
		slog.DebugContext(ctx, "skipping committee, total_members already correct",
			"committee_uid", uid,
			"total_members", base.TotalMembers,
		)
		stats.Skipped++
		return nil
	}

	slog.InfoContext(ctx, "total_members drift detected",
		"committee_uid", uid,
		"was", base.TotalMembers,
		"now", updated.TotalMembers,
		"dry_run", false,
	)
	if err := service.PublishCommitteeIndexUpdate(ctx, rc.CommitteeReader, rc.Publisher, updated); err != nil {
		stats.Failed++
		slog.WarnContext(ctx, "failed to publish the recounted committee to the index",
			"committee_uid", uid,
			"error", err,
		)
		return err
	}

	stats.Updated++
	if sleep > 0 {
		time.Sleep(sleep)
	}
	return nil
}
