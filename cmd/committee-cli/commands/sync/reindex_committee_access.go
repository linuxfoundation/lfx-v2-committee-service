// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package sync

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"time"

	"github.com/linuxfoundation/lfx-v2-committee-service/cmd/committee-cli/commands"
	"github.com/linuxfoundation/lfx-v2-committee-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-committee-service/internal/service"
	"github.com/linuxfoundation/lfx-v2-committee-service/pkg/constants"
	errs "github.com/linuxfoundation/lfx-v2-committee-service/pkg/errors"
)

// reindexCommitteeAccessSubcommand re-publishes every committee's update_access message from its
// stored base and settings, the same message a committee or settings write sends. It brings
// committees written before a change to that message (such as the roster_viewer grants) up to date
// without waiting for their next edit.
type reindexCommitteeAccessSubcommand struct{}

func (s *reindexCommitteeAccessSubcommand) Name() string { return "reindex-committee-access" }

func (s *reindexCommitteeAccessSubcommand) Help() string {
	return "re-publish every committee's FGA update_access message from NATS KV (dry run unless --dry-run=false)"
}

func (s *reindexCommitteeAccessSubcommand) Run(ctx context.Context, rc commands.RunContext) error {
	slog.DebugContext(ctx, "starting subcommand", "subcommand", s.Name(), "args", rc.Args)

	fs := flag.NewFlagSet("reindex-committee-access", flag.ContinueOnError)
	fs.Usage = func() {
		_, _ = fmt.Fprintf(fs.Output(), "usage: committee-cli sync reindex-committee-access [flags]\n\nflags:\n")
		fs.PrintDefaults()
	}
	committeeUID := fs.String("committee-uid", "", "limit to a single committee UID")
	sleep := fs.Duration("sleep", 0, "wait between each publish (e.g. 200ms, 1s)")
	dryRun := fs.Bool("dry-run", true, "log what would be published without publishing; pass --dry-run=false to publish")
	if err := fs.Parse(rc.Args); err != nil {
		if err == flag.ErrHelp {
			return nil
		}
		return err
	}

	rc.DryRun = *dryRun

	if rc.CommitteeReader == nil {
		return errs.NewUnexpected("CommitteeReader is not wired in RunContext")
	}
	if rc.Publisher == nil {
		return errs.NewUnexpected("publisher is not wired in RunContext")
	}

	var uids []string
	if *committeeUID != "" {
		uids = []string{*committeeUID}
	} else {
		var listErr error
		uids, listErr = rc.CommitteeReader.ListAllUIDs(ctx)
		if listErr != nil {
			return errs.NewUnexpected("failed to list committee UIDs", listErr)
		}
	}

	stats := commands.NewStats()
	stats.Total = len(uids)
	stats.DryRun = rc.DryRun

	for _, uid := range uids {
		base, _, getBaseErr := rc.CommitteeReader.GetBase(ctx, uid)
		if getBaseErr != nil {
			slog.WarnContext(ctx, "reindex-committee-access: failed to fetch committee base, skipping",
				"committee_uid", uid, "error", getBaseErr)
			stats.Failed++
			continue
		}

		// A committee without a settings record is published with empty settings, as a committee
		// write does: no writers, no auditors, hidden roster.
		settings, _, getSettingsErr := rc.CommitteeReader.GetSettings(ctx, uid)
		if getSettingsErr != nil {
			var notFound errs.NotFound
			if !errors.As(getSettingsErr, &notFound) {
				slog.WarnContext(ctx, "reindex-committee-access: failed to fetch committee settings, skipping",
					"committee_uid", uid, "error", getSettingsErr)
				stats.Failed++
				continue
			}
			settings = &model.CommitteeSettings{}
		}

		message := service.BuildCommitteeAccessControlMessage(ctx, &model.Committee{CommitteeBase: *base, CommitteeSettings: settings})

		if rc.DryRun {
			slog.InfoContext(ctx, "dry-run: would publish committee access",
				"committee_uid", uid,
				"committee_public", base.Public,
				"member_visibility", settings.MemberVisibility,
				"roster_for_members", settings.MemberVisibility == constants.MemberVisibilityBasicProfile,
			)
			stats.Updated++
			continue
		}

		if err := rc.Publisher.UpdateAccess(ctx, message); err != nil {
			slog.WarnContext(ctx, "reindex-committee-access: failed to publish update_access",
				"committee_uid", uid, "error", err)
			stats.Failed++
			continue
		}
		stats.Updated++

		if *sleep > 0 {
			time.Sleep(*sleep)
		}
	}

	stats.Log(ctx, "sync reindex-committee-access")

	if stats.Failed > 0 {
		return errs.NewUnexpected(fmt.Sprintf("%d committee(s) failed to publish access", stats.Failed))
	}
	return nil
}
