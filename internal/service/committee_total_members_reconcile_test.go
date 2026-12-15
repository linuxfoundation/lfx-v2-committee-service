// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"errors"
	"fmt"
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

func (f *fakeTotalMembersDrift) ListTotalMembersDrift(_ context.Context, limit int) ([]string, error) {
	f.lastLimit = limit
	if f.err != nil {
		return nil, f.err
	}
	if len(f.uids) > limit {
		return f.uids[:limit], nil
	}
	return f.uids, nil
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
		wantFailed   int
		wantCount    int
	}{
		{name: "a drifting committee is recounted", drift: &fakeTotalMembersDrift{uids: []string{"committee-1"}}, limit: 10, wantRepaired: 1, wantCount: 1},
		{name: "one failure does not stop the pass", drift: &fakeTotalMembersDrift{uids: []string{"missing", "committee-1"}}, limit: 10, wantRepaired: 1, wantFailed: 1, wantCount: 1},
		{name: "an already correct committee is not counted as repaired", drift: &fakeTotalMembersDrift{uids: []string{"committee-2"}}, limit: 10},
		{name: "the limit bounds the pass", drift: &fakeTotalMembersDrift{uids: []string{"committee-2", "committee-1"}}, limit: 1},
		{name: "a failed listing repairs nothing", drift: &fakeTotalMembersDrift{uids: []string{"committee-1"}, err: errors.New("boom")}, limit: 10},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo := newRepo()
			repaired, failed := ReconcileTotalMembersOnce(context.Background(), tt.drift, mock.NewMockCommitteeWriter(repo), tt.limit)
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
	repaired, failed := ReconcileTotalMembersOnce(context.Background(), &fakeTotalMembersDrift{uids: []string{"committee-1"}}, writer, 10)
	assert.Equal(t, 1, repaired)
	assert.Zero(t, failed)
	assert.True(t, writer.attributed)
}

// repoDrift lists, from the mock repository, the candidate committees whose counter differs from their
// members, as the PostgreSQL drift query does; lists counts the calls.
type repoDrift struct {
	repo       *mock.MockRepository
	candidates []string
	lists      int
}

func (d *repoDrift) ListTotalMembersDrift(ctx context.Context, limit int) ([]string, error) {
	d.lists++
	var uids []string
	for _, uid := range d.candidates {
		if len(uids) == limit {
			break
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
	// A committee the recount always fails on is left for later and cannot keep the reconcile looping.
	drift.candidates = append([]string{"committee-missing"}, drift.candidates...)

	repaired, failed := ReconcileTotalMembers(ctx, drift, mock.NewMockCommitteeWriter(repo), 2)

	assert.Equal(t, 5, repaired, "every drifting committee is repaired, not only the first batch")
	// The failing committee sorts first, so it takes a slot in each batch: five batches repair one
	// committee each, and the sixth repairs nothing and ends the reconcile.
	assert.Equal(t, 6, failed, "the failing committee is retried once per batch until a batch repairs nothing")
	for i := range 5 {
		base, _, err := repo.GetBase(ctx, fmt.Sprintf("committee-%d", i))
		require.NoError(t, err)
		assert.Equal(t, 1, base.TotalMembers)
	}
}
