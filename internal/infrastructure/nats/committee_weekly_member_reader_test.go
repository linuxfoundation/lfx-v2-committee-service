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
			reader := NewCommitteeWeeklyMemberReader(stubMemberList{members: []*model.CommitteeMember{m}}, tc.history, nil)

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
	reader := NewCommitteeWeeklyMemberReader(stubMemberList{members: []*model.CommitteeMember{m}}, stubRoleHistory{err: errors.New("unavailable")}, nil)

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

type stubDepartures struct {
	departures []port.CommitteeMemberDeparture
	err        error
}

func (s stubDepartures) ListMemberDepartures(context.Context, string, time.Time) ([]port.CommitteeMemberDeparture, error) {
	return s.departures, s.err
}

func TestCommitteeWeeklyMemberReader_Departures(t *testing.T) {
	start := time.Date(2026, 5, 10, 0, 0, 0, 0, time.UTC)
	end := time.Date(2026, 5, 16, 23, 59, 59, 0, time.UTC)
	before := start.Add(-24 * time.Hour)
	during := start.Add(24 * time.Hour)
	member := func(uid, email, role string, createdAt time.Time) *model.CommitteeMember {
		return &model.CommitteeMember{CommitteeMemberBase: model.CommitteeMemberBase{
			UID: uid, Email: email, Role: model.CommitteeMemberRole{Name: role}, CreatedAt: createdAt, UpdatedAt: createdAt,
		}}
	}
	left := func(m *model.CommitteeMember) port.CommitteeMemberDeparture {
		return port.CommitteeMemberDeparture{Member: m, At: during.Add(time.Hour)}
	}
	const email = "first.last@example.com"

	tests := []struct {
		name                                        string
		current                                     []*model.CommitteeMember
		departures                                  []port.CommitteeMemberDeparture
		joined, departed, leaderLeft, leaderChanged int
	}{
		{name: "departure only", departures: []port.CommitteeMemberDeparture{left(member("old", email, "", before))}, departed: 1},
		{
			name:       "join and departure of different people",
			current:    []*model.CommitteeMember{member("new", "other@example.com", "", during)},
			departures: []port.CommitteeMemberDeparture{left(member("old", email, "", before))},
			joined:     1, departed: 1,
		},
		{name: "chair leaving", departures: []port.CommitteeMemberDeparture{left(member("old", email, "Chair", before))}, departed: 1, leaderLeft: 1},
		{name: "joined and left in the week", departures: []port.CommitteeMemberDeparture{left(member("old", email, "", during))}},
		{name: "joined and left as chair", departures: []port.CommitteeMemberDeparture{left(member("old", email, "Chair", during))}, leaderLeft: 1},
		{
			name:       "removed and added again",
			current:    []*model.CommitteeMember{member("new", "First.Last@example.com", "", during)},
			departures: []port.CommitteeMemberDeparture{left(member("old", email, "", before))},
		},
		{
			name:       "chair removed and added again as chair",
			current:    []*model.CommitteeMember{member("new", email, "Chair", during)},
			departures: []port.CommitteeMemberDeparture{left(member("old", email, "Chair", before))},
		},
		{
			name:       "chair removed and added again without the role",
			current:    []*model.CommitteeMember{member("new", email, "", during)},
			departures: []port.CommitteeMemberDeparture{left(member("old", email, "Chair", before))},
			leaderLeft: 1,
		},
		{
			name:       "new chair removed and added again is still new",
			current:    []*model.CommitteeMember{member("new", email, "Chair", during)},
			departures: []port.CommitteeMemberDeparture{left(member("old", email, "Chair", during))},
			joined:     1, leaderChanged: 1,
		},
		{
			name: "chair removed twice is named once",
			departures: []port.CommitteeMemberDeparture{
				left(member("old", email, "Chair", before)), left(member("again", email, "Chair", during)),
			},
			departed: 1, leaderLeft: 1,
		},
		{
			name:       "chair record removed right after its creation",
			departures: []port.CommitteeMemberDeparture{{Member: member("old", email, "Chair", during), At: during.Add(time.Second)}},
		},
		{name: "removed after the week", departures: []port.CommitteeMemberDeparture{{Member: member("old", email, "Chair", before), At: end.Add(time.Hour)}}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			reader := NewCommitteeWeeklyMemberReader(stubMemberList{members: tc.current}, nil, stubDepartures{departures: tc.departures})

			got, err := reader.ListMemberActivityForWindow(context.Background(), "committee-1", start, end)

			require.NoError(t, err)
			assert.Len(t, got.Joined, tc.joined, "joined")
			assert.Len(t, got.Departed, tc.departed, "departed")
			assert.Len(t, got.LeadershipDepartures, tc.leaderLeft, "leader left")
			assert.Len(t, got.LeadershipChanges, tc.leaderChanged, "leader changed")
		})
	}
}

func TestCommitteeWeeklyMemberReader_DepartureFailureIsReturned(t *testing.T) {
	start := time.Date(2026, 5, 10, 0, 0, 0, 0, time.UTC)
	reader := NewCommitteeWeeklyMemberReader(stubMemberList{}, nil, stubDepartures{err: errors.New("unavailable")})

	_, err := reader.ListMemberActivityForWindow(context.Background(), "committee-1", start, start.Add(7*24*time.Hour))

	require.Error(t, err)
}

func TestStorage_ListMemberDepartures(t *testing.T) {
	ctx := context.Background()
	js := startJetStreamTestServer(t)
	kv, err := js.CreateKeyValue(ctx, jetstream.KeyValueConfig{Bucket: constants.KVBucketNameCommitteeMembers, History: 20})
	require.NoError(t, err)
	s := &storage{client: &NATSClient{kvStore: map[string]jetstream.KeyValue{constants.KVBucketNameCommitteeMembers: kv}}}
	create := func(uid, committee string) {
		require.NoError(t, s.CreateMember(ctx, &model.CommitteeMember{CommitteeMemberBase: model.CommitteeMemberBase{
			UID: uid, CommitteeUID: committee, Email: uid + "@example.com",
			Organization: model.CommitteeMemberOrganization{Name: "Org A"},
		}}))
	}
	remove := func(uid string) {
		revision, errRevision := s.GetMemberRevision(ctx, uid)
		require.NoError(t, errRevision)
		require.NoError(t, s.DeleteMember(ctx, uid, revision))
	}
	since := time.Now().Add(-time.Minute)

	create("deleted", "committee-1")
	remove("deleted")
	// A recoverable create is removed by writing an aborted fence over the record, not a delete marker.
	create("fenced", "committee-1")
	entry, err := kv.Get(ctx, "fenced")
	require.NoError(t, err)
	record, err := decodeMemberCreateRecord(entry.Value())
	require.NoError(t, err)
	record.Create = &memberCreateState{State: memberCreateCommitted}
	data, err := json.Marshal(record)
	require.NoError(t, err)
	_, err = kv.Put(ctx, "fenced", data)
	require.NoError(t, err)
	remove("fenced")
	create("other-committee", "committee-2")
	remove("other-committee")
	create("current", "committee-1")

	departures, err := s.ListMemberDepartures(ctx, "committee-1", since)

	require.NoError(t, err)
	uids := []string{}
	for _, d := range departures {
		uids = append(uids, d.Member.UID)
		assert.Equal(t, "Org A", d.Member.Organization.Name)
		assert.False(t, d.At.Before(since))
	}
	assert.ElementsMatch(t, []string{"deleted", "fenced"}, uids)

	later, err := s.ListMemberDepartures(ctx, "committee-1", time.Now().Add(time.Minute))
	require.NoError(t, err)
	assert.Empty(t, later)
}

type failingHistoryFor string

func (f failingHistoryFor) MemberRoleHistory(_ context.Context, uid string) ([]port.CommitteeMemberRoleRevision, error) {
	if uid == string(f) {
		return nil, errors.New("unavailable")
	}
	return nil, nil
}

func TestCommitteeWeeklyMemberReader_RestoredLeadership(t *testing.T) {
	start := time.Date(2026, 5, 10, 0, 0, 0, 0, time.UTC)
	end := time.Date(2026, 5, 16, 23, 59, 59, 0, time.UTC)
	before := start.Add(-24 * time.Hour)
	during := start.Add(24 * time.Hour)
	after := end.Add(24 * time.Hour)
	const email = "first.last@example.com"
	member := func(uid, mail, role string, createdAt time.Time) *model.CommitteeMember {
		return &model.CommitteeMember{CommitteeMemberBase: model.CommitteeMemberBase{
			UID: uid, Email: mail, Username: "first-last", Role: model.CommitteeMemberRole{Name: role},
			CreatedAt: createdAt, UpdatedAt: createdAt,
		}}
	}
	old := member("old", email, "Chair", before)
	startingLater := member("old", email, "Chair", before)
	startingLater.Role.StartDate = "2026-05-15"
	justBefore := member("old", email, "Chair", start.Add(-30*time.Second))
	changedAfter := member("new", email, "Secretary", during)
	changedAfter.UpdatedAt = after
	rev := func(role, startDate string, at time.Time) port.CommitteeMemberRoleRevision {
		return port.CommitteeMemberRoleRevision{Role: role, StartDate: startDate, At: at}
	}

	tests := []struct {
		name                              string
		current                           *model.CommitteeMember
		departed                          port.CommitteeMemberDeparture
		history                           port.CommitteeMemberRoleHistoryReader
		leaderLeft, leaderChanged, joined int
	}{
		{name: "held at window start", current: member("new", email, "Chair", during), departed: port.CommitteeMemberDeparture{Member: old, At: during},
			history: stubRoleHistory{revisions: []port.CommitteeMemberRoleRevision{rev("Chair", "", before)}}},
		{name: "another role at window start", current: member("new", email, "Chair", during), departed: port.CommitteeMemberDeparture{Member: old, At: during},
			history: stubRoleHistory{revisions: []port.CommitteeMemberRoleRevision{rev("None", "", before)}}, leaderChanged: 1},
		{name: "not yet started at window start", current: member("new", email, "Chair", during), departed: port.CommitteeMemberDeparture{Member: old, At: during},
			history: stubRoleHistory{revisions: []port.CommitteeMemberRoleRevision{rev("Chair", "2026-05-12", before)}}, leaderChanged: 1},
		{name: "role changed after the week", current: changedAfter, departed: port.CommitteeMemberDeparture{Member: old, At: during},
			history: stubRoleHistory{revisions: []port.CommitteeMemberRoleRevision{rev("Chair", "", before), rev("Chair", "", during), rev("Secretary", "", after)}}},
		{name: "removed before the role started", departed: port.CommitteeMemberDeparture{Member: startingLater, At: during}},
		{name: "correction across the window start", departed: port.CommitteeMemberDeparture{Member: justBefore, At: start.Add(20 * time.Second)}},
		{name: "added again with a new email", current: member("new", "new@example.com", "", during), departed: port.CommitteeMemberDeparture{Member: member("old", email, "", before), At: during}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			list := stubMemberList{}
			if tc.current != nil {
				list.members = []*model.CommitteeMember{tc.current}
			}
			reader := NewCommitteeWeeklyMemberReader(list, tc.history, stubDepartures{departures: []port.CommitteeMemberDeparture{tc.departed}})

			got, err := reader.ListMemberActivityForWindow(context.Background(), "committee-1", start, end)

			require.NoError(t, err)
			assert.Len(t, got.LeadershipDepartures, tc.leaderLeft, "leader left")
			assert.Len(t, got.LeadershipChanges, tc.leaderChanged, "leader changed")
			assert.Len(t, got.Joined, tc.joined, "joined")
		})
	}

	t.Run("history failure is returned", func(t *testing.T) {
		// Only the removed record's history fails, so the error can only come from judging the restored role.
		reader := NewCommitteeWeeklyMemberReader(stubMemberList{members: []*model.CommitteeMember{member("new", email, "Chair", during)}},
			failingHistoryFor("old"), stubDepartures{departures: []port.CommitteeMemberDeparture{{Member: old, At: during}}})

		_, err := reader.ListMemberActivityForWindow(context.Background(), "committee-1", start, end)

		require.Error(t, err)
	})
}
