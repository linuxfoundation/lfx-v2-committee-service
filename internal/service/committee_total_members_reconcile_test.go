// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/linuxfoundation/lfx-v2-committee-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-committee-service/internal/domain/port"
	"github.com/linuxfoundation/lfx-v2-committee-service/internal/infrastructure/mock"
	"github.com/linuxfoundation/lfx-v2-committee-service/pkg/constants"
)

// fakeTotalMembersDrift returns the drifting uids it was given, or err.
type fakeTotalMembersDrift struct {
	uids      []string
	err       error
	lastLimit int
}

func (f *fakeTotalMembersDrift) ListTotalMembersDrift(_ context.Context, after string, limit int) ([]string, error) {
	f.lastLimit = limit
	if f.err != nil {
		return nil, f.err
	}
	var uids []string
	for _, uid := range f.uids {
		if uid > after && len(uids) < limit {
			uids = append(uids, uid)
		}
	}
	return uids, nil
}

func TestReconcileTotalMembersOnce(t *testing.T) {
	newRepo := func() *mock.MockRepository {
		repo := mock.NewMockRepository()
		repo.ClearAll()
		repo.AddCommittee(&model.Committee{CommitteeBase: model.CommitteeBase{UID: "committee-1", TotalMembers: 0}})
		repo.AddCommitteeMember("committee-1", &model.CommitteeMember{CommitteeMemberBase: model.CommitteeMemberBase{UID: "member-1", CommitteeUID: "committee-1"}})
		repo.AddCommittee(&model.Committee{CommitteeBase: model.CommitteeBase{UID: "committee-2", TotalMembers: 0}})
		return repo
	}

	tests := []struct {
		name         string
		drift        *fakeTotalMembersDrift
		limit        int
		wantRepaired int
		wantFailed   []string
		wantErr      bool
		wantCount    int
	}{
		{name: "a drifting committee is recounted", drift: &fakeTotalMembersDrift{uids: []string{"committee-1"}}, limit: 10, wantRepaired: 1, wantCount: 1},
		{name: "one failure does not stop the pass", drift: &fakeTotalMembersDrift{uids: []string{"committee-1", "missing"}}, limit: 10, wantRepaired: 1, wantFailed: []string{"missing"}, wantCount: 1},
		{name: "an already correct committee is not counted as repaired", drift: &fakeTotalMembersDrift{uids: []string{"committee-2"}}, limit: 10},
		{name: "the limit bounds the pass", drift: &fakeTotalMembersDrift{uids: []string{"committee-2", "committee-1"}}, limit: 1},
		{name: "a failed listing repairs nothing and is an error", drift: &fakeTotalMembersDrift{uids: []string{"committee-1"}, err: errors.New("boom")}, limit: 10, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo := newRepo()
			repaired, failed, _, err := ReconcileTotalMembersOnce(context.Background(), tt.drift, mock.NewMockCommitteeWriter(repo), nil, "", tt.limit)
			assert.Equal(t, tt.wantErr, err != nil, "error: %v", err)
			assert.Equal(t, tt.wantRepaired, repaired)
			assert.Equal(t, tt.wantFailed, failed)
			assert.Equal(t, tt.limit, tt.drift.lastLimit)
			base, _, err := repo.GetBase(context.Background(), "committee-1")
			require.NoError(t, err)
			assert.Equal(t, tt.wantCount, base.TotalMembers)
		})
	}
}

// recordingRecountWriter records the context each recount gets.
type recordingRecountWriter struct {
	port.CommitteeWriter
	attributed bool
}

func (w *recordingRecountWriter) RecountTotalMembers(ctx context.Context, uid string) (*model.CommitteeBase, bool, error) {
	w.attributed = ctx.Value(constants.AuditAttributionContextID) != nil
	return w.CommitteeWriter.RecountTotalMembers(ctx, uid)
}

// Under audit capture a write without trusted attribution is refused, so the reconcile identifies
// itself as the service.
func TestReconcileTotalMembersOnce_RecountsAsTheSystemActor(t *testing.T) {
	repo := mock.NewMockRepository()
	repo.ClearAll()
	repo.AddCommittee(&model.Committee{CommitteeBase: model.CommitteeBase{UID: "committee-1", TotalMembers: 3}})
	writer := &recordingRecountWriter{CommitteeWriter: mock.NewMockCommitteeWriter(repo)}
	repaired, failed, _, err := ReconcileTotalMembersOnce(context.Background(), &fakeTotalMembersDrift{uids: []string{"committee-1"}}, writer, nil, "", 10)
	require.NoError(t, err)
	assert.Equal(t, 1, repaired)
	assert.Empty(t, failed)
	assert.True(t, writer.attributed)
}

// repoDrift lists, from the mock repository, the candidate committees whose counter differs from their
// members, in uid order after the cursor, as the PostgreSQL drift query does; lists counts the calls.
type repoDrift struct {
	repo       *mock.MockRepository
	candidates []string
	lists      int
}

func (d *repoDrift) ListTotalMembersDrift(ctx context.Context, after string, limit int) ([]string, error) {
	d.lists++
	candidates := slices.Sorted(slices.Values(d.candidates))
	var uids []string
	for _, uid := range candidates {
		if len(uids) == limit {
			break
		}
		if uid <= after {
			continue
		}
		base, _, err := d.repo.GetBase(ctx, uid)
		if err != nil {
			uids = append(uids, uid) // a committee the recount will fail on
			continue
		}
		members, err := d.repo.ListMembersByCommittee(ctx, uid)
		if err != nil {
			return nil, err
		}
		if base.TotalMembers != len(members) {
			uids = append(uids, uid)
		}
	}
	return uids, nil
}

func TestReconcileTotalMembers_DrainsInBatches(t *testing.T) {
	ctx := context.Background()
	repo := mock.NewMockRepository()
	repo.ClearAll()
	drift := &repoDrift{repo: repo}
	for i := range 5 {
		uid := fmt.Sprintf("committee-%d", i)
		repo.AddCommittee(&model.Committee{CommitteeBase: model.CommitteeBase{UID: uid, TotalMembers: 0}})
		repo.AddCommitteeMember(uid, &model.CommitteeMember{CommitteeMemberBase: model.CommitteeMemberBase{UID: uid + "-member", CommitteeUID: uid}})
		drift.candidates = append(drift.candidates, uid)
	}
	// Committees the recount always fails on sort first and fill a whole batch; the reconcile pages past
	// them instead of stopping, so they cannot hold back the committees after them.
	drift.candidates = append([]string{"bad-1", "bad-2"}, drift.candidates...)

	var published []string
	recounted := func(_ context.Context, committee *model.CommitteeBase) error {
		published = append(published, committee.UID)
		return nil
	}
	repaired, failed, err := ReconcileTotalMembers(ctx, drift, mock.NewMockCommitteeWriter(repo), recounted, 2)

	require.NoError(t, err)
	assert.Equal(t, 5, repaired, "every drifting committee is repaired, not only the first batch")
	assert.Equal(t, []string{"bad-1", "bad-2"}, failed, "each failing committee is tried once")
	assert.Len(t, published, 5, "every repaired committee is handed to recounted")
	// Batches: [bad-1 bad-2], [c-0 c-1], [c-2 c-3], [c-4], then an empty listing ends the run.
	assert.Equal(t, 5, drift.lists)
	for i := range 5 {
		base, _, err := repo.GetBase(ctx, fmt.Sprintf("committee-%d", i))
		require.NoError(t, err)
		assert.Equal(t, 1, base.TotalMembers)
	}
}

// failAfterDrift lists the drifting committees until its listing starts failing.
type failAfterDrift struct {
	repoDrift
	okLists int
}

func (d *failAfterDrift) ListTotalMembersDrift(ctx context.Context, after string, limit int) ([]string, error) {
	if d.lists >= d.okLists {
		return nil, errors.New("query timed out")
	}
	return d.repoDrift.ListTotalMembersDrift(ctx, after, limit)
}

// A listing that fails part way is an error, and the repairs made before it are still counted.
func TestReconcileTotalMembers_ListingFailureIsAnError(t *testing.T) {
	ctx := context.Background()
	repo := mock.NewMockRepository()
	repo.ClearAll()
	drift := &failAfterDrift{repoDrift: repoDrift{repo: repo}, okLists: 1}
	for i := range 3 {
		uid := fmt.Sprintf("committee-%d", i)
		repo.AddCommittee(&model.Committee{CommitteeBase: model.CommitteeBase{UID: uid, TotalMembers: 0}})
		repo.AddCommitteeMember(uid, &model.CommitteeMember{CommitteeMemberBase: model.CommitteeMemberBase{UID: uid + "-member", CommitteeUID: uid}})
		drift.candidates = append(drift.candidates, uid)
	}

	repaired, failed, err := ReconcileTotalMembers(ctx, drift, mock.NewMockCommitteeWriter(repo), nil, 2)

	require.Error(t, err)
	assert.Equal(t, 2, repaired, "the first batch's repairs are kept")
	assert.Empty(t, failed)
}

// A committee whose recounted call fails (its index update was not published) is counted as failed,
// not repaired; a cancelled context ends the reconcile with an error.
func TestReconcileTotalMembersOnce_RecountedFailureAndCancellation(t *testing.T) {
	repo := mock.NewMockRepository()
	repo.ClearAll()
	repo.AddCommittee(&model.Committee{CommitteeBase: model.CommitteeBase{UID: "committee-1", TotalMembers: 3}})
	drift := &fakeTotalMembersDrift{uids: []string{"committee-1"}}
	failPublish := func(context.Context, *model.CommitteeBase) error { return errors.New("publish failed") }

	repaired, failed, _, err := ReconcileTotalMembersOnce(context.Background(), drift, mock.NewMockCommitteeWriter(repo), failPublish, "", 10)
	require.NoError(t, err)
	assert.Zero(t, repaired)
	assert.Equal(t, []string{"committee-1"}, failed)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, _, err = ReconcileTotalMembers(ctx, drift, mock.NewMockCommitteeWriter(repo), nil, 10)
	require.ErrorIs(t, err, context.Canceled)
}

// cancelingRecountWriter cancels the run's context during the recount it wraps, like a job that is
// stopped part way through the last recount of a batch.
type cancelingRecountWriter struct {
	port.CommitteeWriter
	cancel context.CancelFunc
}

func (w *cancelingRecountWriter) RecountTotalMembers(ctx context.Context, uid string) (*model.CommitteeBase, bool, error) {
	w.cancel()
	return nil, false, ctx.Err()
}

// A context cancelled during the last recount of a batch ends the batch with an error, even when
// nothing in it was repaired.
func TestReconcileTotalMembersOnce_CancelledDuringTheLastRecount(t *testing.T) {
	repo := mock.NewMockRepository()
	repo.ClearAll()
	repo.AddCommittee(&model.Committee{CommitteeBase: model.CommitteeBase{UID: "committee-1", TotalMembers: 3}})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	writer := &cancelingRecountWriter{CommitteeWriter: mock.NewMockCommitteeWriter(repo), cancel: cancel}

	repaired, failed, last, err := ReconcileTotalMembersOnce(ctx, &fakeTotalMembersDrift{uids: []string{"committee-1"}}, writer, nil, "", 10)
	require.ErrorIs(t, err, context.Canceled)
	assert.Zero(t, repaired)
	assert.Equal(t, []string{"committee-1"}, failed)
	assert.Equal(t, "committee-1", last)
}
