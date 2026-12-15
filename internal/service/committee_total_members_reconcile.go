// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"log/slog"
	"time"

	"github.com/linuxfoundation/lfx-v2-committee-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-committee-service/internal/domain/port"
)

// TotalMembersReconcileBatch is how many drifting committees one reconcile batch lists and recounts.
const TotalMembersReconcileBatch = 100

// ReconcileTotalMembers repairs the total_members counters that no member event will correct:
// committees counted before the member-event consumer existed, and committees whose member events
// were lost. It is what `committee-cli sync total-members-attribute --drift-only` runs, on demand or
// on a schedule. It recounts drifting committees in batches of batch until none is left, or until
// a batch repairs nothing (every listed recount failed, so another batch would list the same
// committees), or ctx is done. Each recount goes through writer, which records a reindex projection
// under audit and replicates in the dual modes; recounts are idempotent, so several replicas may run
// it at once. It returns the totals it logs.
func ReconcileTotalMembers(ctx context.Context, drift port.CommitteeTotalMembersDrift, writer port.CommitteeBaseWriter, batch int) (repaired, failed int) {
	started := time.Now()
	for ctx.Err() == nil {
		batchRepaired, batchFailed := ReconcileTotalMembersOnce(ctx, drift, writer, batch)
		repaired += batchRepaired
		failed += batchFailed
		if batchRepaired == 0 {
			break
		}
	}
	if repaired > 0 || failed > 0 {
		slog.InfoContext(ctx, "reconciled committee total_members counters",
			"repaired", repaired,
			"failed", failed,
			"duration_ms", time.Since(started).Milliseconds(),
		)
	}
	return repaired, failed
}

// ReconcileTotalMembersOnce runs one batch: it lists at most limit drifting committees and recounts
// each one. It returns how many counters it changed and how many recounts failed. A failure is logged
// and left for a later reconcile.
func ReconcileTotalMembersOnce(ctx context.Context, drift port.CommitteeTotalMembersDrift, writer port.CommitteeBaseWriter, limit int) (repaired, failed int) {
	ctx = model.WithCommitteeSystemActor(ctx)
	listCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	uids, err := drift.ListTotalMembersDrift(listCtx, limit)
	cancel()
	if err != nil {
		if ctx.Err() == nil {
			slog.WarnContext(ctx, "failed to list committees with total_members drift", "error", err)
		}
		return 0, 0
	}
	for _, uid := range uids {
		if ctx.Err() != nil {
			return repaired, failed
		}
		recountCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		_, changed, err := writer.RecountTotalMembers(recountCtx, uid)
		cancel()
		switch {
		case err != nil:
			failed++
			slog.WarnContext(ctx, "failed to recount committee total_members", "committee_uid", uid, "error", err)
		case changed:
			repaired++
		}
	}
	return repaired, failed
}
