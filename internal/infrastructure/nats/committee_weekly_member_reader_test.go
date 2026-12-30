// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package nats

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/linuxfoundation/lfx-v2-committee-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-committee-service/internal/domain/port"
	"github.com/linuxfoundation/lfx-v2-committee-service/pkg/constants"
)

type stubMemberList struct {
	port.CommitteeMemberReader
	members []*model.CommitteeMember
}

func (s stubMemberList) ListMembersByCommittee(context.Context, string) ([]*model.CommitteeMember, error) {
	return s.members, nil
}

type stubRoleHistory struct {
	revisions []port.CommitteeMemberRoleRevision
	err       error
}

func (s stubRoleHistory) MemberRoleHistory(context.Context, string) ([]port.CommitteeMemberRoleRevision, error) {
	return s.revisions, s.err
}

func TestCommitteeWeeklyMemberReader_LeadershipChanges(t *testing.T) {
	start := time.Date(2026, 5, 10, 0, 0, 0, 0, time.UTC)
	end := time.Date(2026, 5, 16, 23, 59, 59, 0, time.UTC)
	before := start.Add(-24 * time.Hour)
	during := start.Add(24 * time.Hour)
	after := end.Add(24 * time.Hour)
	rev := func(role string, at time.Time) port.CommitteeMemberRoleRevision {
		return port.CommitteeMemberRoleRevision{Role: role, At: at}
	}

	tests := []struct {
		name      string
		role      string
		startDate string
		createdAt time.Time
		updatedAt time.Time
		history   port.CommitteeMemberRoleHistoryReader
		want      bool
		wantRole  string
	}{
		{name: "made chair this week", role: "Chair", createdAt: before, history: stubRoleHistory{revisions: []port.CommitteeMemberRoleRevision{rev("None", before), rev("Chair", during)}}, want: true},
		{name: "vice chair made chair", role: "Chair", createdAt: before, history: stubRoleHistory{revisions: []port.CommitteeMemberRoleRevision{rev("Vice Chair", before), rev("Chair", during)}}, want: true},
		{name: "chair all along, record edited", role: "Chair", createdAt: before, history: stubRoleHistory{revisions: []port.CommitteeMemberRoleRevision{rev("Chair", before), rev("Chair", during)}}},
		{name: "term renewed with a start date in the week", role: "Chair", startDate: "2026-05-11", createdAt: before, history: stubRoleHistory{revisions: []port.CommitteeMemberRoleRevision{{Role: "Chair", StartDate: "2025-05-11", At: before}, rev("Chair", during)}}},
		{name: "chair entered early, starting this week", role: "Chair", startDate: "2026-05-11", createdAt: before, history: stubRoleHistory{revisions: []port.CommitteeMemberRoleRevision{{Role: "Chair", StartDate: "2026-05-11", At: before}}}, want: true},
		{name: "made chair after the week", role: "Chair", createdAt: before, updatedAt: after, history: stubRoleHistory{revisions: []port.CommitteeMemberRoleRevision{rev("None", before), rev("Chair", after)}}},
		{name: "joined as chair", role: "Chair", createdAt: during, history: stubRoleHistory{revisions: []port.CommitteeMemberRoleRevision{rev("Chair", during)}}, want: true},
		{name: "not a leadership role", role: "Secretary", createdAt: during},
		{name: "no history, start date in week", role: "Chair", createdAt: before, startDate: "2026-05-11T00:00:00Z", want: true},
		{name: "no history, start date earlier", role: "Chair", createdAt: before, startDate: "2026-01-01"},
		{name: "chair entered early, starting next week", role: "Chair", startDate: "2026-05-18", createdAt: before, history: stubRoleHistory{revisions: []port.CommitteeMemberRoleRevision{rev("None", before), {Role: "Chair", StartDate: "2026-05-18", At: during}}}},
		{name: "start date moved after the week", role: "Chair", startDate: "2026-05-18", createdAt: before, updatedAt: after, history: stubRoleHistory{revisions: []port.CommitteeMemberRoleRevision{rev("None", before), {Role: "Chair", StartDate: "2026-05-11", At: during}, {Role: "Chair", StartDate: "2026-05-18", At: after}}}, want: true},
		{name: "made chair this week, stored revisions lag", role: "Chair", createdAt: before, history: stubRoleHistory{revisions: []port.CommitteeMemberRoleRevision{rev("None", before)}}, want: true},
		{name: "joined as chair starting next week", role: "Chair", startDate: "2026-05-18", createdAt: during},
		{name: "made chair this week, changed after it", role: "Secretary", createdAt: before, updatedAt: after, history: stubRoleHistory{revisions: []port.CommitteeMemberRoleRevision{rev("None", before), rev("Chair", during), rev("Secretary", after)}}, want: true, wantRole: "Chair"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			updatedAt := tc.updatedAt
			if updatedAt.IsZero() {
				updatedAt = during
			}
			m := &model.CommitteeMember{CommitteeMemberBase: model.CommitteeMemberBase{
				UID: "member-1", Role: model.CommitteeMemberRole{Name: tc.role, StartDate: tc.startDate},
				CreatedAt: tc.createdAt, UpdatedAt: updatedAt,
			}}
			reader := NewCommitteeWeeklyMemberReader(stubMemberList{members: []*model.CommitteeMember{m}}, tc.history)

			got, err := reader.ListMemberActivityForWindow(context.Background(), "committee-1", start, end)

			require.NoError(t, err)
			assert.Equal(t, tc.want, len(got.LeadershipChanges) == 1)
			if tc.wantRole != "" && len(got.LeadershipChanges) == 1 {
				assert.Equal(t, tc.wantRole, got.LeadershipChanges[0].Role.Name)
			}
		})
	}
}

func TestCommitteeWeeklyMemberReader_HistoryFailureIsReturned(t *testing.T) {
	start := time.Date(2026, 5, 10, 0, 0, 0, 0, time.UTC)
	m := &model.CommitteeMember{CommitteeMemberBase: model.CommitteeMemberBase{
		UID: "member-1", Role: model.CommitteeMemberRole{Name: "Chair"}, CreatedAt: start, UpdatedAt: start,
	}}
	reader := NewCommitteeWeeklyMemberReader(stubMemberList{members: []*model.CommitteeMember{m}}, stubRoleHistory{err: errors.New("unavailable")})

	_, err := reader.ListMemberActivityForWindow(context.Background(), "committee-1", start, start.Add(7*24*time.Hour))

	require.Error(t, err)
}

func TestStorage_MemberRoleHistory(t *testing.T) {
	ctx := context.Background()
	js := startJetStreamTestServer(t)
	kv, err := js.CreateKeyValue(ctx, jetstream.KeyValueConfig{Bucket: constants.KVBucketNameCommitteeMembers, History: 20})
	require.NoError(t, err)
	s := &storage{client: &NATSClient{kvStore: map[string]jetstream.KeyValue{constants.KVBucketNameCommitteeMembers: kv}}}

	for _, role := range []string{"None", "Chair"} {
		data, errMarshal := json.Marshal(model.CommitteeMemberBase{UID: "member-1", Role: model.CommitteeMemberRole{Name: role}})
		require.NoError(t, errMarshal)
		_, errPut := kv.Put(ctx, "member-1", data)
		require.NoError(t, errPut)
	}

	revisions, err := s.MemberRoleHistory(ctx, "member-1")
	require.NoError(t, err)
	require.Len(t, revisions, 2)
	assert.Equal(t, "None", revisions[0].Role)
	assert.Equal(t, "Chair", revisions[1].Role)

	missing, err := s.MemberRoleHistory(ctx, "member-2")
	require.NoError(t, err)
	assert.Empty(t, missing)
}
