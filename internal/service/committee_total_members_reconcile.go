// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/linuxfoundation/lfx-v2-committee-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-committee-service/internal/domain/port"
	"github.com/linuxfoundation/lfx-v2-committee-service/pkg/constants"
)

// TotalMembersReconcileBatch is how many drifting committees one reconcile batch lists and recounts.
const TotalMembersReconcileBatch = 100

// TotalMembersRecounted is called after a recount changed a committee's counter, with the committee
// as written; an error counts the committee as failed. The CLI uses it to publish the legacy index
// update (PublishCommitteeIndexUpdate).
type TotalMembersRecounted func(ctx context.Context, committee *model.CommitteeBase) error

// committeeSettingsGetter reads a committee's settings, for its indexing config.
type committeeSettingsGetter interface {
	GetSettings(ctx context.Context, committeeUID string) (*model.CommitteeSettings, uint64, error)
}

// PublishCommitteeIndexUpdate publishes committee to the legacy committee index subject, with the
// indexing config its settings give (published without them when they cannot be read). Under audit the
// audited publisher drops that subject, and the reindex event recorded with the write reaches the index
// instead, so it is safe to call in every mode.
func PublishCommitteeIndexUpdate(ctx context.Context, settings committeeSettingsGetter, publisher port.CommitteePublisher, committee *model.CommitteeBase) error {
	fullCommittee := &model.Committee{CommitteeBase: *committee}
	if s, _, err := settings.GetSettings(ctx, committee.UID); err == nil {
		fullCommittee.CommitteeSettings = s
	}
	indexerMsg, err := buildIndexerMessage(ctx, model.ActionUpdated, sanitizeCommitteeBaseForPublish(*committee), fullCommittee.Tags())
	if err != nil {
		return err
	}
	indexerMsg.IndexingConfig = buildCommitteeIndexingConfig(fullCommittee)
	return publisher.Indexer(ctx, constants.IndexCommitteeSubject, indexerMsg, false)
}

// ReconcileTotalMembers repairs the total_members counters that no member event will correct:
// committees counted before the member-event consumer existed, and committees whose member events
// were lost. It is what `committee-cli sync total-members-attribute --drift-only` runs, on demand or
// on a schedule. It recounts drifting committees in batches of batch until none is left, or until
// a batch repairs nothing (every listed committee failed, so another batch would list the same
// committees). Each recount goes through writer, which records a reindex projection under audit and
// replicates in the dual modes, and then calls recounted (when not nil) for a changed counter;
// recounts are idempotent, so several runs may overlap.
//
// It returns how many committees it repaired and how many distinct committees failed. err is set when
// the drift query fails or ctx ends before the reconcile finishes; the counts still say what was done.
func ReconcileTotalMembers(ctx context.Context, drift port.CommitteeTotalMembersDrift, writer port.CommitteeBaseWriter, recounted TotalMembersRecounted, batch int) (repaired, failed int, err error) {
	started := time.Now()
	failedUIDs := map[string]struct{}{}
	for {
		batchRepaired, batchFailed, batchErr := ReconcileTotalMembersOnce(ctx, drift, writer, recounted, batch)
		repaired += batchRepaired
		for _, uid := range batchFailed {
			failedUIDs[uid] = struct{}{}
		}
		if batchErr != nil {
			err = batchErr
			break
		}
		if batchRepaired == 0 {
			break
		}
	}
	failed = len(failedUIDs)
	if repaired > 0 || failed > 0 || err != nil {
		slog.InfoContext(ctx, "reconciled committee total_members counters",
			"repaired", repaired,
			"failed", failed,
			"complete", err == nil,
			"duration_ms", time.Since(started).Milliseconds(),
		)
	}
	return repaired, failed, err
}

// ReconcileTotalMembersOnce runs one batch: it lists at most limit drifting committees and recounts
// each one. It returns how many counters it changed and the uids whose recount (or recounted call)
// failed; a failure is logged and left for a later reconcile. err is set when the listing fails or ctx
// ends during the batch.
func ReconcileTotalMembersOnce(ctx context.Context, drift port.CommitteeTotalMembersDrift, writer port.CommitteeBaseWriter, recounted TotalMembersRecounted, limit int) (repaired int, failed []string, err error) {
	if err := ctx.Err(); err != nil {
		return 0, nil, err
	}
	ctx = model.WithCommitteeSystemActor(ctx)
	listCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	uids, err := drift.ListTotalMembersDrift(listCtx, limit)
	cancel()
	if err != nil {
		return 0, nil, fmt.Errorf("failed to list committees with total_members drift: %w", err)
	}
	for _, uid := range uids {
		if err := ctx.Err(); err != nil {
			return repaired, failed, err
		}
		recountCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		committee, changed, err := writer.RecountTotalMembers(recountCtx, uid)
		if err == nil && changed && recounted != nil {
			err = recounted(recountCtx, committee)
		}
		cancel()
		switch {
		case err != nil:
			failed = append(failed, uid)
			slog.WarnContext(ctx, "failed to recount committee total_members", "committee_uid", uid, "error", err)
		case changed:
			repaired++
		}
	}
	return repaired, failed, nil
}
