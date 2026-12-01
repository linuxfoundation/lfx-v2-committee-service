// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package nats

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/linuxfoundation/lfx-v2-committee-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-committee-service/pkg/constants"
)

// TestStorage_EachMember_PerKeyReadErrorIsSkippedNotReturned verifies that EachMember stays
// best-effort: a per-key read failure is logged and skipped, never surfaced as the returned error,
// so existing sync/repair commands keep scanning the rest of the bucket and printing their stats.
func TestStorage_EachMember_PerKeyReadErrorIsSkippedNotReturned(t *testing.T) {
	goodBytes, err := json.Marshal(orgMember("m-good", "org-1"))
	require.NoError(t, err)

	s := newTestStorageWithKV(&mockKV{
		listKeys:   []string{"m-good", "m-bad"},
		getEntries: map[string]jetstream.KeyValueEntry{"m-good": &mockEntry{value: goodBytes, rev: 1}},
		getErrs:    map[string]error{"m-bad": errors.New("nats: connection closed")},
	})

	var seen []string
	err = s.EachMember(context.Background(), func(m *model.CommitteeMember) error {
		seen = append(seen, m.UID)
		return nil
	})
	require.NoError(t, err, "EachMember must stay best-effort and not surface a per-key read failure")
	assert.Equal(t, []string{"m-good"}, seen)
}

// TestStorage_EachMemberStrict_PerKeyReadErrorIsAggregatedAndReturned verifies that
// EachMemberStrict still skips the bad key during iteration (callers relying on fn still see every
// good member) but reports the failure back once the scan completes, so a caller like "report
// board-seats" can tell a partial scan apart from a complete one.
func TestStorage_EachMemberStrict_PerKeyReadErrorIsAggregatedAndReturned(t *testing.T) {
	goodBytes, err := json.Marshal(orgMember("m-good", "org-1"))
	require.NoError(t, err)

	s := newTestStorageWithKV(&mockKV{
		listKeys:   []string{"m-good", "m-bad"},
		getEntries: map[string]jetstream.KeyValueEntry{"m-good": &mockEntry{value: goodBytes, rev: 1}},
		getErrs:    map[string]error{"m-bad": errors.New("nats: connection closed")},
	})

	var seen []string
	err = s.EachMemberStrict(context.Background(), func(m *model.CommitteeMember) error {
		seen = append(seen, m.UID)
		return nil
	})
	require.Error(t, err, "EachMemberStrict must report a partial scan back to the caller")
	assert.Equal(t, []string{"m-good"}, seen, "the good member must still be visited despite the bad key")
}

// TestStorage_EachMemberStrict_NoFailedReads_ReturnsNil verifies a complete scan (no per-key
// failures) returns a nil error from EachMemberStrict, same as EachMember.
func TestStorage_EachMemberStrict_NoFailedReads_ReturnsNil(t *testing.T) {
	goodBytes, err := json.Marshal(orgMember("m-good", "org-1"))
	require.NoError(t, err)

	s := newTestStorageWithKV(&mockKV{
		listKeys:   []string{"m-good"},
		getEntries: map[string]jetstream.KeyValueEntry{"m-good": &mockEntry{value: goodBytes, rev: 1}},
	})

	err = s.EachMemberStrict(context.Background(), func(*model.CommitteeMember) error { return nil })
	require.NoError(t, err)
}

// TestStorage_EachMember_FnErrorStopsIterationImmediately verifies that the first error fn returns
// still aborts the scan right away for both variants, regardless of strict.
func TestStorage_EachMember_FnErrorStopsIterationImmediately(t *testing.T) {
	m1Bytes, err := json.Marshal(orgMember("m1", "org-1"))
	require.NoError(t, err)
	m2Bytes, err := json.Marshal(orgMember("m2", "org-1"))
	require.NoError(t, err)

	s := newTestStorageWithKV(&mockKV{
		listKeys: []string{"m1", "m2"},
		getEntries: map[string]jetstream.KeyValueEntry{
			"m1": &mockEntry{value: m1Bytes, rev: 1},
			"m2": &mockEntry{value: m2Bytes, rev: 1},
		},
	})

	fnErr := errors.New("stop here")
	var seen []string
	err = s.EachMember(context.Background(), func(m *model.CommitteeMember) error {
		seen = append(seen, m.UID)
		return fnErr
	})
	require.ErrorIs(t, err, fnErr)
	assert.Len(t, seen, 1, "iteration must stop at the first member fn errors on")
}

// TestStorage_EachMember_ListKeysErrorPropagates verifies that an error from the initial ListKeys
// call (as opposed to a per-member Get) is wrapped and returned immediately.
func TestStorage_EachMember_ListKeysErrorPropagates(t *testing.T) {
	s := newTestStorageWithKV(&mockKV{listErr: errors.New("list keys boom")})

	err := s.EachMember(context.Background(), func(*model.CommitteeMember) error { return nil })
	require.Error(t, err)
	assert.Contains(t, err.Error(), "list keys boom")
}

// TestStorage_EachMember_CancelledContextReturnsErrorForBothVariants verifies that a context
// cancelled by the time the scan loop finishes is still surfaced as an error by EachMember AND
// EachMemberStrict alike, even when every key read succeeded (failedReads stays 0) — cancellation
// is not folded into the best-effort/strict distinction, unlike per-key read failures.
func TestStorage_EachMember_CancelledContextReturnsErrorForBothVariants(t *testing.T) {
	goodBytes, err := json.Marshal(orgMember("m-good", "org-1"))
	require.NoError(t, err)

	newCancelledCtx := func() context.Context {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		return ctx
	}

	t.Run("EachMember", func(t *testing.T) {
		s := newTestStorageWithKV(&mockKV{
			listKeys:   []string{"m-good"},
			getEntries: map[string]jetstream.KeyValueEntry{"m-good": &mockEntry{value: goodBytes, rev: 1}},
		})
		err := s.EachMember(newCancelledCtx(), func(*model.CommitteeMember) error { return nil })
		require.Error(t, err, "a cancelled context must still be surfaced even though EachMember is best-effort about read failures")
		assert.ErrorIs(t, err, context.Canceled)
	})

	t.Run("EachMemberStrict", func(t *testing.T) {
		s := newTestStorageWithKV(&mockKV{
			listKeys:   []string{"m-good"},
			getEntries: map[string]jetstream.KeyValueEntry{"m-good": &mockEntry{value: goodBytes, rev: 1}},
		})
		err := s.EachMemberStrict(newCancelledCtx(), func(*model.CommitteeMember) error { return nil })
		require.Error(t, err, "a cancelled context must be surfaced even with zero failedReads")
		assert.ErrorIs(t, err, context.Canceled)
	})
}

// filteringKV is mockKV with ListKeysFiltered applying the filter, as NATS does, so keys of other
// committees are not listed. Only the trailing "*" wildcard the by-committee filter uses is handled.
type filteringKV struct{ *mockKV }

func (f *filteringKV) ListKeysFiltered(_ context.Context, filters ...string) (jetstream.KeyLister, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}
	var keys []string
	for _, key := range f.listKeys {
		for _, filter := range filters {
			if strings.HasPrefix(key, strings.TrimSuffix(filter, "*")) {
				keys = append(keys, key)
				break
			}
		}
	}
	return &mockKeyLister{keys: keys}, nil
}

// committeeMemberEntry is a stored member record of the committee.
func committeeMemberEntry(t *testing.T, uid, committeeUID string) jetstream.KeyValueEntry {
	t.Helper()
	member := orgMember(uid, "org-1")
	member.CommitteeUID = committeeUID
	b, err := json.Marshal(member)
	require.NoError(t, err)
	return &mockEntry{value: b, rev: 1}
}

// byCommitteeKey is the by-committee index key of the member.
func byCommitteeKey(committeeUID, memberUID string) string {
	return fmt.Sprintf(constants.KVLookupMembersByCommitteePrefix, committeeUID, memberUID)
}

// TestStorage_EachCommitteeMemberStrict verifies that the committee-scoped strict read yields only the
// committee's readable members, reports a member it could not read once the iteration completes, and
// skips a stale index entry without reporting it.
func TestStorage_EachCommitteeMemberStrict(t *testing.T) {
	readErr := errors.New("nats: connection closed")
	cancelled := func() context.Context {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		return ctx
	}

	tests := []struct {
		name      string
		committee string
		keys      []string
		entries   map[string]string // member UID -> committee UID stored on the record
		getErrs   map[string]error
		ctx       func() context.Context
		wantSeen  []string
		wantErr   bool
	}{
		{
			name:      "reads only the committee's members",
			committee: "c1",
			keys:      []string{byCommitteeKey("c1", "m1"), byCommitteeKey("c2", "m2"), byCommitteeKey("c1", "m3"), "m1", "m2", "m3"},
			entries:   map[string]string{"m1": "c1", "m2": "c2", "m3": "c1"},
			wantSeen:  []string{"m1", "m3"},
		},
		{
			name:      "an unreadable member is skipped and reported",
			committee: "c1",
			keys:      []string{byCommitteeKey("c1", "m-good"), byCommitteeKey("c1", "m-bad")},
			entries:   map[string]string{"m-good": "c1"},
			getErrs:   map[string]error{"m-bad": readErr},
			wantSeen:  []string{"m-good"},
			wantErr:   true,
		},
		{
			name:      "an unreadable member of another committee is not read",
			committee: "c1",
			keys:      []string{byCommitteeKey("c1", "m-good"), byCommitteeKey("c2", "m-bad")},
			entries:   map[string]string{"m-good": "c1"},
			getErrs:   map[string]error{"m-bad": readErr},
			wantSeen:  []string{"m-good"},
		},
		{
			name:      "a stale index entry whose member is gone is skipped, not a failed read",
			committee: "c1",
			keys:      []string{byCommitteeKey("c1", "m-good"), byCommitteeKey("c1", "m-gone")},
			entries:   map[string]string{"m-good": "c1"},
			wantSeen:  []string{"m-good"},
		},
		{
			name:      "an index entry whose member belongs to another committee is skipped",
			committee: "c1",
			keys:      []string{byCommitteeKey("c1", "m-good"), byCommitteeKey("c1", "m-other")},
			entries:   map[string]string{"m-good": "c1", "m-other": "c2"},
			wantSeen:  []string{"m-good"},
		},
		{
			name:      "an index key that names no member is reported",
			committee: "c1",
			keys:      []string{byCommitteeKey("c1", "m-good"), byCommitteeKey("c1", "")},
			entries:   map[string]string{"m-good": "c1"},
			wantSeen:  []string{"m-good"},
			wantErr:   true,
		},
		{
			name:      "a cancelled context is reported",
			committee: "c1",
			keys:      []string{byCommitteeKey("c1", "m-good")},
			entries:   map[string]string{"m-good": "c1"},
			ctx:       cancelled,
			wantSeen:  []string{"m-good"},
			wantErr:   true,
		},
		{
			name:    "an empty committee UID is refused",
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			entries := map[string]jetstream.KeyValueEntry{}
			for uid, committeeUID := range tt.entries {
				entries[uid] = committeeMemberEntry(t, uid, committeeUID)
			}
			s := newTestStorageWithKV(&filteringKV{&mockKV{listKeys: tt.keys, getEntries: entries, getErrs: tt.getErrs}})
			ctx := context.Background()
			if tt.ctx != nil {
				ctx = tt.ctx()
			}

			var seen []string
			err := s.EachCommitteeMemberStrict(ctx, tt.committee, func(m *model.CommitteeMember) error {
				seen = append(seen, m.UID)
				return nil
			})
			if tt.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, tt.wantSeen, seen)
		})
	}
}

// TestStorage_EachCommitteeMemberStrict_FnErrorStopsIteration verifies that the first error fn
// returns stops the iteration and is returned as is.
func TestStorage_EachCommitteeMemberStrict_FnErrorStopsIteration(t *testing.T) {
	s := newTestStorageWithKV(&mockKV{
		listKeys: []string{byCommitteeKey("c1", "m1"), byCommitteeKey("c1", "m2")},
		getEntries: map[string]jetstream.KeyValueEntry{
			"m1": committeeMemberEntry(t, "m1", "c1"),
			"m2": committeeMemberEntry(t, "m2", "c1"),
		},
	})

	fnErr := errors.New("stop here")
	calls := 0
	err := s.EachCommitteeMemberStrict(context.Background(), "c1", func(*model.CommitteeMember) error {
		calls++
		return fnErr
	})
	require.ErrorIs(t, err, fnErr)
	assert.Equal(t, 1, calls, "iteration must stop at the first member fn errors on")
}
