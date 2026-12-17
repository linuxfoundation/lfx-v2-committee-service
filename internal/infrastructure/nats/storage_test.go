// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package nats

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	natsserver "github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/linuxfoundation/lfx-v2-committee-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-committee-service/internal/domain/port"
	"github.com/linuxfoundation/lfx-v2-committee-service/internal/infrastructure/storetest"
	"github.com/linuxfoundation/lfx-v2-committee-service/pkg/constants"
	errs "github.com/linuxfoundation/lfx-v2-committee-service/pkg/errors"
)

// memKV is a minimal in-memory KeyValue that records Create and Delete behavior. failCreateFor
// makes Create fail for a specific key so tests can exercise the "lookup key reserved, record write
// failed" path.
type memKV struct {
	jetstream.KeyValue
	keys          map[string][]byte
	failCreateFor string
	// ambiguousCreateFor makes Create store the value and then report an error, simulating a
	// timeout after the server already committed the write.
	ambiguousCreateFor string
	deleteErr          error

	// cancelOnCreate makes Create for that key cancel the request context and fail without storing,
	// simulating a client disconnect between reserving the lookup key and writing the record. Get
	// and Purge then honor the (cancelled) context they are given, like a real client would.
	cancelOnCreate string
	cancel         context.CancelFunc
}

func newMemKV() *memKV { return &memKV{keys: map[string][]byte{}} }

func (m *memKV) Create(_ context.Context, key string, value []byte, _ ...jetstream.KVCreateOpt) (uint64, error) {
	if key == m.failCreateFor {
		return 0, errors.New("simulated create failure")
	}
	if key == m.cancelOnCreate {
		m.cancel()
		return 0, context.Canceled
	}
	if _, ok := m.keys[key]; ok {
		return 0, jetstream.ErrKeyExists
	}
	m.keys[key] = value
	if key == m.ambiguousCreateFor {
		return 0, errors.New("simulated timeout after the write was committed")
	}
	return uint64(len(m.keys)), nil
}

func (m *memKV) Get(ctx context.Context, key string) (jetstream.KeyValueEntry, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	value, ok := m.keys[key]
	if !ok {
		return nil, jetstream.ErrKeyNotFound
	}
	return &mockEntry{value: value, rev: 1}, nil
}

func (m *memKV) Delete(_ context.Context, key string, _ ...jetstream.KVDeleteOpt) error {
	if m.deleteErr != nil {
		return m.deleteErr
	}
	delete(m.keys, key)
	return nil
}

func (m *memKV) Purge(ctx context.Context, key string, _ ...jetstream.KVDeleteOpt) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if m.deleteErr != nil {
		return m.deleteErr
	}
	delete(m.keys, key)
	return nil
}

func newTestStorageWithBucket(bucket string, kv jetstream.KeyValue) *storage {
	return &storage{client: &NATSClient{kvStore: map[string]jetstream.KeyValue{bucket: kv}}}
}

func testInvite(uid, email string) *model.CommitteeInvite {
	return &model.CommitteeInvite{UID: uid, CommitteeUID: "committee-1", InviteeEmail: email}
}

func testApplication(uid, email string) *model.CommitteeApplication {
	return &model.CommitteeApplication{UID: uid, CommitteeUID: "committee-1", ApplicantEmail: email}
}

func TestStorage_CreateInvite(t *testing.T) {
	ctx := context.Background()
	lookupKey := func(i *model.CommitteeInvite) string {
		return fmt.Sprintf(constants.KVLookupInvitePrefix, i.BuildIndexKey(ctx))
	}

	t.Run("writes the record and the uniqueness lookup key", func(t *testing.T) {
		kv := newMemKV()
		s := newTestStorageWithBucket(constants.KVBucketNameCommitteeInvites, kv)
		invite := testInvite("invite-1", "first.last@example.com")

		require.NoError(t, s.CreateInvite(ctx, invite))

		assert.Contains(t, kv.keys, "invite-1")
		assert.Equal(t, []byte("invite-1"), kv.keys[lookupKey(invite)])
	})

	t.Run("duplicate email in the same committee is a conflict and changes nothing", func(t *testing.T) {
		kv := newMemKV()
		s := newTestStorageWithBucket(constants.KVBucketNameCommitteeInvites, kv)
		require.NoError(t, s.CreateInvite(ctx, testInvite("invite-1", "first.last@example.com")))
		keysBefore := len(kv.keys)

		err := s.CreateInvite(ctx, testInvite("invite-2", " First.Last@Example.com "))

		var conflict errs.Conflict
		require.ErrorAs(t, err, &conflict)
		assert.Len(t, kv.keys, keysBefore)
		assert.NotContains(t, kv.keys, "invite-2")
	})

	t.Run("same email in a different committee is allowed", func(t *testing.T) {
		kv := newMemKV()
		s := newTestStorageWithBucket(constants.KVBucketNameCommitteeInvites, kv)
		require.NoError(t, s.CreateInvite(ctx, testInvite("invite-1", "first.last@example.com")))

		other := testInvite("invite-2", "first.last@example.com")
		other.CommitteeUID = "committee-2"

		require.NoError(t, s.CreateInvite(ctx, other))
	})

	t.Run("failed record write releases the lookup key so the pair is not locked", func(t *testing.T) {
		kv := newMemKV()
		kv.failCreateFor = "invite-1"
		s := newTestStorageWithBucket(constants.KVBucketNameCommitteeInvites, kv)

		err := s.CreateInvite(ctx, testInvite("invite-1", "first.last@example.com"))

		require.Error(t, err)
		assert.Empty(t, kv.keys)

		kv.failCreateFor = ""
		require.NoError(t, s.CreateInvite(ctx, testInvite("invite-1", "first.last@example.com")))
	})

	t.Run("ambiguous write error keeps the lookup key so a duplicate cannot be created", func(t *testing.T) {
		kv := newMemKV()
		kv.ambiguousCreateFor = "invite-1"
		s := newTestStorageWithBucket(constants.KVBucketNameCommitteeInvites, kv)
		invite := testInvite("invite-1", "first.last@example.com")

		require.Error(t, s.CreateInvite(ctx, invite))

		assert.Contains(t, kv.keys, "invite-1", "the record was committed")
		assert.Contains(t, kv.keys, lookupKey(invite), "the lookup key must be kept while the record may exist")

		var conflict errs.Conflict
		assert.ErrorAs(t, s.CreateInvite(ctx, testInvite("invite-2", "first.last@example.com")), &conflict)
	})

	t.Run("a cancelled request still releases the lookup key", func(t *testing.T) {
		kv := newMemKV()
		reqCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		kv.cancel, kv.cancelOnCreate = cancel, "invite-1"
		s := newTestStorageWithBucket(constants.KVBucketNameCommitteeInvites, kv)

		require.Error(t, s.CreateInvite(reqCtx, testInvite("invite-1", "first.last@example.com")))

		assert.Empty(t, kv.keys, "the lookup key must not stay locked because the request was cancelled")
	})

	t.Run("failure to release the lookup key does not mask the create error", func(t *testing.T) {
		kv := newMemKV()
		kv.failCreateFor = "invite-1"
		kv.deleteErr = errors.New("simulated delete failure")
		s := newTestStorageWithBucket(constants.KVBucketNameCommitteeInvites, kv)

		err := s.CreateInvite(ctx, testInvite("invite-1", "first.last@example.com"))

		var unexpected errs.Unexpected
		assert.ErrorAs(t, err, &unexpected)
	})

	t.Run("nil invite is a validation error", func(t *testing.T) {
		s := newTestStorageWithBucket(constants.KVBucketNameCommitteeInvites, newMemKV())

		var validation errs.Validation
		assert.ErrorAs(t, s.CreateInvite(ctx, nil), &validation)
	})
}

func TestStorage_CreateApplication(t *testing.T) {
	ctx := context.Background()
	lookupKey := func(a *model.CommitteeApplication) string {
		return fmt.Sprintf(constants.KVLookupApplicationPrefix, a.BuildIndexKey(ctx))
	}

	t.Run("writes the record and the uniqueness lookup key", func(t *testing.T) {
		kv := newMemKV()
		s := newTestStorageWithBucket(constants.KVBucketNameCommitteeApplications, kv)
		application := testApplication("application-1", "first.last@example.com")

		require.NoError(t, s.CreateApplication(ctx, application))

		assert.Contains(t, kv.keys, "application-1")
		assert.Equal(t, []byte("application-1"), kv.keys[lookupKey(application)])
	})

	t.Run("duplicate applicant in the same committee is a conflict and changes nothing", func(t *testing.T) {
		kv := newMemKV()
		s := newTestStorageWithBucket(constants.KVBucketNameCommitteeApplications, kv)
		require.NoError(t, s.CreateApplication(ctx, testApplication("application-1", "first.last@example.com")))
		keysBefore := len(kv.keys)

		err := s.CreateApplication(ctx, testApplication("application-2", "first.last@example.com"))

		var conflict errs.Conflict
		require.ErrorAs(t, err, &conflict)
		assert.Len(t, kv.keys, keysBefore)
		assert.NotContains(t, kv.keys, "application-2")
	})

	t.Run("failed record write releases the lookup key so the pair is not locked", func(t *testing.T) {
		kv := newMemKV()
		kv.failCreateFor = "application-1"
		s := newTestStorageWithBucket(constants.KVBucketNameCommitteeApplications, kv)

		err := s.CreateApplication(ctx, testApplication("application-1", "first.last@example.com"))

		require.Error(t, err)
		assert.Empty(t, kv.keys)

		kv.failCreateFor = ""
		require.NoError(t, s.CreateApplication(ctx, testApplication("application-1", "first.last@example.com")))
	})

	t.Run("ambiguous write error keeps the lookup key so a duplicate cannot be created", func(t *testing.T) {
		kv := newMemKV()
		kv.ambiguousCreateFor = "application-1"
		s := newTestStorageWithBucket(constants.KVBucketNameCommitteeApplications, kv)
		application := testApplication("application-1", "first.last@example.com")

		require.Error(t, s.CreateApplication(ctx, application))

		assert.Contains(t, kv.keys, lookupKey(application))

		var conflict errs.Conflict
		assert.ErrorAs(t, s.CreateApplication(ctx, testApplication("application-2", "first.last@example.com")), &conflict)
	})

	t.Run("a cancelled request still releases the lookup key", func(t *testing.T) {
		kv := newMemKV()
		reqCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		kv.cancel, kv.cancelOnCreate = cancel, "application-1"
		s := newTestStorageWithBucket(constants.KVBucketNameCommitteeApplications, kv)

		require.Error(t, s.CreateApplication(reqCtx, testApplication("application-1", "first.last@example.com")))

		assert.Empty(t, kv.keys, "the lookup key must not stay locked because the request was cancelled")
	})

	t.Run("delete releases the lookup key so the applicant can apply again", func(t *testing.T) {
		kv := newMemKV()
		s := newTestStorageWithBucket(constants.KVBucketNameCommitteeApplications, kv)
		application := testApplication("application-1", "first.last@example.com")
		require.NoError(t, s.CreateApplication(ctx, application))

		require.NoError(t, s.DeleteApplication(ctx, application))

		assert.Empty(t, kv.keys)
		require.NoError(t, s.CreateApplication(ctx, testApplication("application-2", "first.last@example.com")))
	})

	t.Run("nil application is a validation error", func(t *testing.T) {
		s := newTestStorageWithBucket(constants.KVBucketNameCommitteeApplications, newMemKV())

		var validation errs.Validation
		assert.ErrorAs(t, s.CreateApplication(ctx, nil), &validation)
	})
}

// lockKV is a minimal in-memory KeyValue with injectable failures, used to test how the storage
// layer reserves, moves, and releases committee lookup keys.
type lockKV struct {
	jetstream.KeyValue
	values map[string][]byte
	revs   map[string]uint64 // per-key revision: 1 on create, +1 on every update

	// Hooks to interleave another writer with an operation under test. Each runs once.
	beforeCreate   map[string]func() // at the start of Create for that key
	beforeUpdate   func()            // at the start of Update, before the revision check
	afterUpdate    func()            // after Update stored its value, before it returns
	afterAmbiguous func()            // after an ambiguous Update stored its value and before it reports the error

	failCreateFor string // Create fails without storing for this key
	ambiguousFor  string // Create/Update store the value, then report an error
	failUpdate    bool   // Update fails without storing
	purgeErr      error

	getErrFor          string // Get fails with a generic (not NotFound) error for this key
	failGetAfterUpdate bool   // once Update was attempted, Get fails with a generic error
	updateAttempted    bool
	deleteFailFor      string // Delete fails without applying for this key
	ambiguousDeleteFor string // Delete applies, then reports an error

	// cancelOnCreate makes Create for that key cancel the request context and fail without storing,
	// simulating a client disconnect. Get and Purge then honor the (cancelled) context they are given.
	cancelOnCreate string
	cancel         context.CancelFunc
}

func newLockKV() *lockKV { return &lockKV{values: map[string][]byte{}, revs: map[string]uint64{}} }

func (k *lockKV) Create(_ context.Context, key string, value []byte, _ ...jetstream.KVCreateOpt) (uint64, error) {
	if hook, ok := k.beforeCreate[key]; ok {
		delete(k.beforeCreate, key)
		hook()
	}
	if key == k.failCreateFor {
		return 0, errors.New("simulated create failure")
	}
	if key == k.cancelOnCreate {
		k.cancel()
		return 0, context.Canceled
	}
	if _, ok := k.values[key]; ok {
		return 0, jetstream.ErrKeyExists
	}
	k.values[key] = value
	k.revs[key] = 1
	if key == k.ambiguousFor {
		if hook := k.afterAmbiguous; hook != nil {
			k.afterAmbiguous = nil
			hook()
		}
		return 0, errors.New("simulated timeout after the write was committed")
	}
	return 1, nil
}

func (k *lockKV) Update(_ context.Context, key string, value []byte, revision uint64) (uint64, error) {
	if hook := k.beforeUpdate; hook != nil {
		k.beforeUpdate = nil
		hook()
	}
	k.updateAttempted = true
	if _, ok := k.values[key]; !ok {
		return 0, jetstream.ErrKeyNotFound
	}
	if k.failUpdate {
		return 0, errors.New("simulated update failure")
	}
	if revision != k.revs[key] {
		return 0, jetstream.ErrKeyExists // what a stale revision looks like from a real bucket
	}
	k.values[key] = value
	k.revs[key]++
	if key == k.ambiguousFor {
		if hook := k.afterAmbiguous; hook != nil {
			k.afterAmbiguous = nil
			hook()
		}
		return 0, errors.New("simulated timeout after the write was committed")
	}
	if hook := k.afterUpdate; hook != nil {
		k.afterUpdate = nil
		hook()
	}
	return k.revs[key], nil
}

func (k *lockKV) Get(ctx context.Context, key string) (jetstream.KeyValueEntry, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if key == k.getErrFor || (k.failGetAfterUpdate && k.updateAttempted) {
		return nil, errors.New("simulated read failure")
	}
	value, ok := k.values[key]
	if !ok {
		return nil, jetstream.ErrKeyNotFound
	}
	return &mockEntry{value: value, rev: k.revs[key]}, nil
}

func (k *lockKV) Delete(_ context.Context, key string, _ ...jetstream.KVDeleteOpt) error {
	if _, ok := k.values[key]; !ok {
		return jetstream.ErrKeyNotFound
	}
	if key == k.deleteFailFor {
		return errors.New("simulated delete failure")
	}
	delete(k.values, key)
	delete(k.revs, key)
	if key == k.ambiguousDeleteFor {
		return errors.New("simulated timeout after the delete was applied")
	}
	return nil
}

func (k *lockKV) Purge(ctx context.Context, key string, _ ...jetstream.KVDeleteOpt) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if k.purgeErr != nil {
		return k.purgeErr
	}
	delete(k.values, key)
	delete(k.revs, key)
	return nil
}

func newCommitteeLockStorage() (*storage, *lockKV, *lockKV) {
	committees, settings := newLockKV(), newLockKV()
	s := &storage{client: &NATSClient{kvStore: map[string]jetstream.KeyValue{
		constants.KVBucketNameCommittees:        committees,
		constants.KVBucketNameCommitteeSettings: settings,
	}}}
	return s, committees, settings
}

func testCommittee(uid, project, name, sso string) *model.Committee {
	return &model.Committee{
		CommitteeBase:     model.CommitteeBase{UID: uid, ProjectUID: project, Name: name, SSOGroupName: sso},
		CommitteeSettings: &model.CommitteeSettings{UID: uid},
	}
}

func nameLockKey(ctx context.Context, c *model.Committee) string {
	return fmt.Sprintf(constants.KVLookupPrefix, c.BuildIndexKey(ctx))
}

func ssoLockKey(sso string) string {
	return fmt.Sprintf(constants.KVLookupSSOGroupNamePrefix, sso)
}

func TestStorage_CreateCommittee(t *testing.T) {
	ctx := context.Background()

	t.Run("writes the committee, its settings and both lookup keys", func(t *testing.T) {
		s, committees, settings := newCommitteeLockStorage()
		c := testCommittee("c-1", "project-1", "Technical Steering Committee", "project-1-tsc")

		require.NoError(t, s.Create(ctx, c))

		assert.Contains(t, committees.values, "c-1")
		assert.Contains(t, settings.values, "c-1")
		assert.Equal(t, []byte("c-1"), committees.values[nameLockKey(ctx, c)])
		assert.Equal(t, []byte("c-1"), committees.values[ssoLockKey("project-1-tsc")])
	})

	t.Run("a committee without an SSO group name reserves only the name", func(t *testing.T) {
		s, committees, _ := newCommitteeLockStorage()
		c := testCommittee("c-1", "project-1", "Technical Steering Committee", "")

		require.NoError(t, s.Create(ctx, c))

		assert.Len(t, committees.values, 2, "the committee and its name lock")
	})

	t.Run("a duplicate name is a conflict and changes nothing", func(t *testing.T) {
		s, committees, settings := newCommitteeLockStorage()
		require.NoError(t, s.Create(ctx, testCommittee("c-1", "project-1", "TSC", "project-1-tsc")))
		committeeKeys, settingsKeys := len(committees.values), len(settings.values)

		err := s.Create(ctx, testCommittee("c-2", "project-1", "TSC", "project-1-tsc-2"))

		var conflict errs.Conflict
		require.ErrorAs(t, err, &conflict)
		assert.NotErrorIs(t, err, errs.ErrSSOGroupNameTaken)
		assert.Len(t, committees.values, committeeKeys)
		assert.Len(t, settings.values, settingsKeys)
	})

	t.Run("the same name in another project is allowed", func(t *testing.T) {
		s, _, _ := newCommitteeLockStorage()
		require.NoError(t, s.Create(ctx, testCommittee("c-1", "project-1", "TSC", "")))

		require.NoError(t, s.Create(ctx, testCommittee("c-2", "project-2", "TSC", "")))
	})

	t.Run("a taken SSO group name wraps the sentinel and releases the name lock", func(t *testing.T) {
		s, committees, _ := newCommitteeLockStorage()
		require.NoError(t, s.Create(ctx, testCommittee("c-1", "project-1", "TSC", "project-1-tsc")))
		other := testCommittee("c-2", "project-1", "Other", "project-1-tsc")

		err := s.Create(ctx, other)

		var conflict errs.Conflict
		require.ErrorAs(t, err, &conflict)
		assert.ErrorIs(t, err, errs.ErrSSOGroupNameTaken)
		assert.NotContains(t, committees.values, nameLockKey(ctx, other), "the name lock must not be left behind")
		assert.NotContains(t, committees.values, "c-2")
	})

	t.Run("a failed committee write releases both lookup keys", func(t *testing.T) {
		s, committees, _ := newCommitteeLockStorage()
		committees.failCreateFor = "c-1"
		c := testCommittee("c-1", "project-1", "TSC", "project-1-tsc")

		require.Error(t, s.Create(ctx, c))
		assert.Empty(t, committees.values)

		committees.failCreateFor = ""
		require.NoError(t, s.Create(ctx, c), "the name and SSO group name must be reusable")
	})

	t.Run("a failed settings write removes the committee and releases the lookup keys", func(t *testing.T) {
		s, committees, settings := newCommitteeLockStorage()
		settings.failCreateFor = "c-1"

		require.Error(t, s.Create(ctx, testCommittee("c-1", "project-1", "TSC", "project-1-tsc")))

		assert.Empty(t, committees.values)
		assert.Empty(t, settings.values)
	})

	t.Run("an ambiguous committee write that landed is treated as created", func(t *testing.T) {
		s, committees, settings := newCommitteeLockStorage()
		committees.ambiguousFor = "c-1"
		c := testCommittee("c-1", "project-1", "TSC", "project-1-tsc")

		require.NoError(t, s.Create(ctx, c))

		assert.Contains(t, settings.values, "c-1", "the create continues and writes the settings")
		assert.Contains(t, committees.values, nameLockKey(ctx, c))
		assert.Contains(t, committees.values, ssoLockKey("project-1-tsc"))
	})

	t.Run("a failed committee write whose state cannot be read keeps the lookup keys", func(t *testing.T) {
		s, committees, _ := newCommitteeLockStorage()
		committees.failCreateFor = "c-1"
		committees.getErrFor = "c-1"
		c := testCommittee("c-1", "project-1", "TSC", "project-1-tsc")

		require.Error(t, s.Create(ctx, c))

		assert.Contains(t, committees.values, nameLockKey(ctx, c), "an unconfirmed outcome must keep the reservation")
		assert.Contains(t, committees.values, ssoLockKey("project-1-tsc"))
	})

	t.Run("a cancelled request still releases the lookup keys", func(t *testing.T) {
		s, committees, _ := newCommitteeLockStorage()
		reqCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		committees.cancel, committees.cancelOnCreate = cancel, "c-1"

		require.Error(t, s.Create(reqCtx, testCommittee("c-1", "project-1", "TSC", "project-1-tsc")))

		assert.Empty(t, committees.values, "the locks must not stay held because the request was cancelled")
	})

	t.Run("an ambiguous committee write changed by another writer before the read-back still counts as created", func(t *testing.T) {
		s, committees, settings := newCommitteeLockStorage()
		committees.ambiguousFor = "c-1"
		c := testCommittee("c-1", "project-1", "TSC", "project-1-tsc")
		committees.afterAmbiguous = func() {
			stored := &model.CommitteeBase{}
			require.NoError(t, json.Unmarshal(committees.values["c-1"], stored))
			stored.HasMailingList = true
			changed, err := json.Marshal(stored)
			require.NoError(t, err)
			committees.values["c-1"] = changed
		}

		require.NoError(t, s.Create(ctx, c))

		assert.Contains(t, committees.values, nameLockKey(ctx, c), "the live committee must keep its name lock")
		assert.Contains(t, committees.values, ssoLockKey("project-1-tsc"))
		assert.Contains(t, settings.values, "c-1", "the create continues and writes the settings")
	})

	t.Run("a committee write that something unrelated replaced releases the reservations", func(t *testing.T) {
		s, committees, _ := newCommitteeLockStorage()
		committees.ambiguousFor = "c-1"
		c := testCommittee("c-1", "project-1", "TSC", "project-1-tsc")
		other := testCommittee("c-1", "project-9", "Something Else", "")
		committees.afterAmbiguous = func() {
			changed, err := json.Marshal(other.CommitteeBase)
			require.NoError(t, err)
			committees.values["c-1"] = changed
		}

		require.Error(t, s.Create(ctx, c))

		assert.NotContains(t, committees.values, nameLockKey(ctx, c))
		assert.NotContains(t, committees.values, ssoLockKey("project-1-tsc"))
	})

	t.Run("a committee changed by another writer is kept when the settings write then fails", func(t *testing.T) {
		s, committees, settings := newCommitteeLockStorage()
		committees.ambiguousFor = "c-1"
		settings.failCreateFor = "c-1"
		c := testCommittee("c-1", "project-1", "TSC", "project-1-tsc")
		committees.afterAmbiguous = func() {
			stored := &model.CommitteeBase{}
			require.NoError(t, json.Unmarshal(committees.values["c-1"], stored))
			stored.HasMailingList = true
			changed, err := json.Marshal(stored)
			require.NoError(t, err)
			committees.values["c-1"] = changed
		}

		require.Error(t, s.Create(ctx, c))

		assert.Contains(t, committees.values, "c-1", "the other writer's changes must not be rolled back")
		assert.Contains(t, committees.values, nameLockKey(ctx, c))
		assert.Contains(t, committees.values, ssoLockKey("project-1-tsc"))
	})

	t.Run("an ambiguous settings write that landed is treated as created", func(t *testing.T) {
		s, committees, settings := newCommitteeLockStorage()
		settings.ambiguousFor = "c-1"

		require.NoError(t, s.Create(ctx, testCommittee("c-1", "project-1", "TSC", "project-1-tsc")))

		assert.Contains(t, committees.values, "c-1")
		assert.Contains(t, settings.values, "c-1")
	})

	t.Run("a failed settings write whose committee cannot be removed keeps the committee and its lookup keys", func(t *testing.T) {
		s, committees, settings := newCommitteeLockStorage()
		settings.failCreateFor = "c-1"
		committees.deleteFailFor = "c-1"
		c := testCommittee("c-1", "project-1", "TSC", "project-1-tsc")

		require.Error(t, s.Create(ctx, c))

		assert.Contains(t, committees.values, "c-1")
		assert.Contains(t, committees.values, nameLockKey(ctx, c))
		assert.Contains(t, committees.values, ssoLockKey("project-1-tsc"))
	})

	t.Run("nil committee is a validation error", func(t *testing.T) {
		s, _, _ := newCommitteeLockStorage()

		var validation errs.Validation
		assert.ErrorAs(t, s.Create(ctx, nil), &validation)
	})
}

func TestStorage_UpdateBaseCommittee(t *testing.T) {
	ctx := context.Background()

	seed := func(t *testing.T) (*storage, *lockKV, *model.Committee) {
		t.Helper()
		s, committees, _ := newCommitteeLockStorage()
		c := testCommittee("c-1", "project-1", "TSC", "project-1-tsc")
		require.NoError(t, s.Create(ctx, c))
		return s, committees, c
	}
	renamed := func(name, sso string) *model.Committee {
		return testCommittee("c-1", "project-1", name, sso)
	}

	t.Run("a rename moves the name lock", func(t *testing.T) {
		s, committees, original := seed(t)
		updated := renamed("Steering Committee", "project-1-tsc")

		require.NoError(t, s.UpdateBase(ctx, updated, 1))

		assert.NotContains(t, committees.values, nameLockKey(ctx, original), "the old name must be released")
		assert.Equal(t, []byte("c-1"), committees.values[nameLockKey(ctx, updated)])
		assert.Contains(t, committees.values, ssoLockKey("project-1-tsc"), "an unchanged SSO group name keeps its lock")
	})

	t.Run("moving to another project moves the name lock", func(t *testing.T) {
		s, committees, original := seed(t)
		moved := testCommittee("c-1", "project-2", "TSC", "project-1-tsc")

		require.NoError(t, s.UpdateBase(ctx, moved, 1))

		assert.NotContains(t, committees.values, nameLockKey(ctx, original))
		assert.Contains(t, committees.values, nameLockKey(ctx, moved))
	})

	t.Run("renaming to a taken name is a conflict and changes nothing", func(t *testing.T) {
		s, committees, original := seed(t)
		require.NoError(t, s.Create(ctx, testCommittee("c-2", "project-1", "Other", "")))
		before := len(committees.values)

		err := s.UpdateBase(ctx, renamed("Other", "project-1-tsc"), 1)

		var conflict errs.Conflict
		require.ErrorAs(t, err, &conflict)
		assert.Len(t, committees.values, before)
		assert.Contains(t, committees.values, nameLockKey(ctx, original))
	})

	t.Run("a new SSO group name moves the SSO lock", func(t *testing.T) {
		s, committees, _ := seed(t)

		require.NoError(t, s.UpdateBase(ctx, renamed("TSC", "project-1-tsc-2"), 1))

		assert.NotContains(t, committees.values, ssoLockKey("project-1-tsc"))
		assert.Contains(t, committees.values, ssoLockKey("project-1-tsc-2"))
	})

	t.Run("a taken SSO group name wraps the sentinel and releases the new name lock", func(t *testing.T) {
		s, committees, _ := seed(t)
		require.NoError(t, s.Create(ctx, testCommittee("c-2", "project-1", "Other", "project-1-other")))
		updated := renamed("Steering Committee", "project-1-other")

		err := s.UpdateBase(ctx, updated, 1)

		require.ErrorIs(t, err, errs.ErrSSOGroupNameTaken)
		assert.NotContains(t, committees.values, nameLockKey(ctx, updated), "the new name lock must not be left behind")
	})

	t.Run("an update that changes neither name nor SSO group name reserves nothing", func(t *testing.T) {
		s, committees, _ := seed(t)
		before := len(committees.values)

		require.NoError(t, s.UpdateBase(ctx, renamed("TSC", "project-1-tsc"), 1))

		assert.Len(t, committees.values, before)
	})

	t.Run("a failed write releases the new lookup keys and keeps the old ones", func(t *testing.T) {
		s, committees, original := seed(t)
		committees.failUpdate = true
		updated := renamed("Steering Committee", "project-1-tsc-2")

		require.Error(t, s.UpdateBase(ctx, updated, 1))

		assert.NotContains(t, committees.values, nameLockKey(ctx, updated))
		assert.NotContains(t, committees.values, ssoLockKey("project-1-tsc-2"))
		assert.Contains(t, committees.values, nameLockKey(ctx, original))
		assert.Contains(t, committees.values, ssoLockKey("project-1-tsc"))
	})

	t.Run("an ambiguous write that landed is treated as updated and releases the old lookup keys", func(t *testing.T) {
		s, committees, original := seed(t)
		committees.ambiguousFor = "c-1"
		updated := renamed("Steering Committee", "project-1-tsc-2")

		require.NoError(t, s.UpdateBase(ctx, updated, 1))

		assert.Contains(t, committees.values, nameLockKey(ctx, updated))
		assert.Contains(t, committees.values, ssoLockKey("project-1-tsc-2"))
		assert.NotContains(t, committees.values, nameLockKey(ctx, original), "the old name must not stay locked")
		assert.NotContains(t, committees.values, ssoLockKey("project-1-tsc"), "the old SSO group name must not stay locked")
	})

	t.Run("a failed write whose state cannot be read keeps the new lookup keys", func(t *testing.T) {
		s, committees, _ := seed(t)
		committees.failUpdate = true
		committees.failGetAfterUpdate = true // the initial read succeeds; the read-back after the failed write does not
		updated := renamed("Steering Committee", "project-1-tsc")

		require.Error(t, s.UpdateBase(ctx, updated, 1))

		assert.Contains(t, committees.values, nameLockKey(ctx, updated), "an unconfirmed outcome must keep the reservation")
	})

	t.Run("a cancelled request still releases the new lookup keys", func(t *testing.T) {
		s, committees, _ := seed(t)
		committees.failUpdate = true
		updated := renamed("Steering Committee", "project-1-tsc-2")
		reqCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		// Cancel after the initial read and the lock reservations, just before the write, like a client
		// that disconnects mid-request.
		committees.beforeUpdate = cancel

		require.Error(t, s.UpdateBase(reqCtx, updated, 1))

		require.True(t, committees.updateAttempted, "the update must have been attempted, so the rollback ran")
		assert.NotContains(t, committees.values, nameLockKey(ctx, updated))
		assert.NotContains(t, committees.values, ssoLockKey("project-1-tsc-2"))
	})

	t.Run("moving back to a name whose lock the committee already owns is not a conflict", func(t *testing.T) {
		s, committees, original := seed(t)
		// A lock left over from earlier data: this committee already owns the target name's lock.
		target := renamed("Steering Committee", "project-1-tsc")
		committees.values[nameLockKey(ctx, target)] = []byte("c-1")

		require.NoError(t, s.UpdateBase(ctx, target, 1))

		assert.Contains(t, committees.values, nameLockKey(ctx, target), "an already-owned lock must be kept")
		assert.NotContains(t, committees.values, nameLockKey(ctx, original))
	})

	t.Run("a lock owned by another committee is not released", func(t *testing.T) {
		s, committees, original := seed(t)
		committees.values[nameLockKey(ctx, original)] = []byte("some-other-committee")

		require.NoError(t, s.UpdateBase(ctx, renamed("Steering Committee", "project-1-tsc"), 1))

		assert.Equal(t, []byte("some-other-committee"), committees.values[nameLockKey(ctx, original)])
	})

	t.Run("a failed SSO reservation does not release a name lock a concurrent update committed", func(t *testing.T) {
		s, committees, _ := seed(t)
		require.NoError(t, s.Create(ctx, testCommittee("c-2", "project-1", "Other", "project-1-other")))
		losing := renamed("Steering Committee", "project-1-other") // its SSO group name is taken by c-2
		winning := renamed("Steering Committee", "project-1-tsc")
		winning.Category = "Winner"
		// The losing update reserves the new name first; before it tries the SSO group name, the winning
		// update reuses that name lock and commits.
		committees.beforeCreate = map[string]func(){
			ssoLockKey("project-1-other"): func() { require.NoError(t, s.UpdateBase(ctx, winning, 1)) },
		}

		err := s.UpdateBase(ctx, losing, 1)

		require.ErrorIs(t, err, errs.ErrSSOGroupNameTaken)
		assert.Contains(t, committees.values, nameLockKey(ctx, winning), "the stored committee must keep its name lock")
	})

	t.Run("a stale revision fails the update and releases the new lookup keys", func(t *testing.T) {
		s, committees, _ := seed(t)
		require.NoError(t, s.UpdateBase(ctx, renamed("Steering Committee", "project-1-tsc"), 1))
		stale := renamed("Technical Committee", "project-1-tsc-2")

		require.Error(t, s.UpdateBase(ctx, stale, 1), "revision 1 is stale after the first update")

		assert.NotContains(t, committees.values, nameLockKey(ctx, stale))
		assert.NotContains(t, committees.values, ssoLockKey("project-1-tsc-2"))
	})

	t.Run("a losing concurrent update does not release a lock the winning update uses", func(t *testing.T) {
		s, committees, _ := seed(t)
		losing := renamed("Steering Committee", "project-1-tsc")
		winning := renamed("Steering Committee", "project-1-tsc")
		winning.Category = "Winner"
		// The losing update reserves the new name first; the winning update then reuses that lock and
		// commits at the same revision before the losing update's write.
		committees.beforeUpdate = func() {
			require.NoError(t, s.UpdateBase(ctx, winning, 1))
		}

		require.Error(t, s.UpdateBase(ctx, losing, 1))

		assert.Contains(t, committees.values, nameLockKey(ctx, winning), "the stored committee must keep its name lock")
		stored := &model.CommitteeBase{}
		require.NoError(t, json.Unmarshal(committees.values["c-1"], stored))
		assert.Equal(t, "Winner", stored.Category)
	})

	t.Run("an ambiguous rename that is later changed by another writer keeps the locks the committee uses", func(t *testing.T) {
		s, committees, original := seed(t)
		committees.ambiguousFor = "c-1"
		updated := renamed("Steering Committee", "project-1-tsc-2")
		// Another writer (for example a member count sync) changes the record before the read-back,
		// so the stored bytes no longer equal what the update wrote, but the rename is live.
		committees.afterAmbiguous = func() {
			stored := &model.CommitteeBase{}
			require.NoError(t, json.Unmarshal(committees.values["c-1"], stored))
			stored.TotalMembers = 5
			changed, err := json.Marshal(stored)
			require.NoError(t, err)
			committees.values["c-1"] = changed
		}

		require.Error(t, s.UpdateBase(ctx, updated, 1))

		assert.Contains(t, committees.values, nameLockKey(ctx, updated))
		assert.Contains(t, committees.values, ssoLockKey("project-1-tsc-2"))
		assert.NotContains(t, committees.values, nameLockKey(ctx, original), "the rename is live, so the old name must not stay locked")
		assert.NotContains(t, committees.values, ssoLockKey("project-1-tsc"), "the old SSO group name must not stay locked")
	})

	t.Run("a stale lock the committee holds again by cleanup time is kept", func(t *testing.T) {
		s, committees, original := seed(t)
		originalBytes := committees.values["c-1"]
		// Another update renames the committee back to its original name before this update's cleanup.
		committees.afterUpdate = func() { committees.values["c-1"] = originalBytes }

		require.NoError(t, s.UpdateBase(ctx, renamed("Steering Committee", "project-1-tsc"), 1))

		assert.Contains(t, committees.values, nameLockKey(ctx, original), "the name the committee holds again must stay locked")
	})

	t.Run("clearing the SSO group name releases the old SSO lock", func(t *testing.T) {
		s, committees, _ := seed(t)

		require.NoError(t, s.UpdateBase(ctx, renamed("TSC", ""), 1))

		assert.NotContains(t, committees.values, ssoLockKey("project-1-tsc"))
	})

	t.Run("an unknown committee is not found", func(t *testing.T) {
		s, _, _ := newCommitteeLockStorage()

		var notFound errs.NotFound
		assert.ErrorAs(t, s.UpdateBase(ctx, renamed("TSC", ""), 1), &notFound)
	})
}

func TestStorage_DeleteCommittee(t *testing.T) {
	ctx := context.Background()

	t.Run("removes the committee and settings and releases both lookup keys", func(t *testing.T) {
		s, committees, settings := newCommitteeLockStorage()
		c := testCommittee("c-1", "project-1", "TSC", "project-1-tsc")
		require.NoError(t, s.Create(ctx, c))

		require.NoError(t, s.Delete(ctx, "c-1", 1))

		assert.Empty(t, committees.values)
		assert.Empty(t, settings.values)
		require.NoError(t, s.Create(ctx, testCommittee("c-2", "project-1", "TSC", "project-1-tsc")), "the name and SSO group name must be reusable")
	})

	t.Run("still releases the lookup keys when the settings are already gone", func(t *testing.T) {
		s, committees, settings := newCommitteeLockStorage()
		require.NoError(t, s.Create(ctx, testCommittee("c-1", "project-1", "TSC", "project-1-tsc")))
		delete(settings.values, "c-1")

		require.NoError(t, s.Delete(ctx, "c-1", 1))

		assert.Empty(t, committees.values)
	})

	t.Run("a settings delete failure still releases the lookup keys", func(t *testing.T) {
		s, committees, settings := newCommitteeLockStorage()
		require.NoError(t, s.Create(ctx, testCommittee("c-1", "project-1", "TSC", "project-1-tsc")))
		settings.deleteFailFor = "c-1"

		err := s.Delete(ctx, "c-1", 1)

		require.Error(t, err)
		assert.NotContains(t, committees.values, "c-1")
		assert.Empty(t, committees.values, "the name and SSO group name must not stay locked after the committee is gone")
	})

	t.Run("a delete that was applied despite an error continues and releases the lookup keys", func(t *testing.T) {
		s, committees, settings := newCommitteeLockStorage()
		require.NoError(t, s.Create(ctx, testCommittee("c-1", "project-1", "TSC", "project-1-tsc")))
		committees.ambiguousDeleteFor = "c-1"

		require.NoError(t, s.Delete(ctx, "c-1", 1))

		assert.Empty(t, committees.values)
		assert.Empty(t, settings.values)
	})

	t.Run("a failed delete that cannot be confirmed keeps the committee and its lookup keys", func(t *testing.T) {
		s, committees, _ := newCommitteeLockStorage()
		c := testCommittee("c-1", "project-1", "TSC", "project-1-tsc")
		require.NoError(t, s.Create(ctx, c))
		committees.deleteFailFor = "c-1"

		require.Error(t, s.Delete(ctx, "c-1", 1))

		assert.Contains(t, committees.values, "c-1")
		assert.Contains(t, committees.values, nameLockKey(ctx, c))
	})

	t.Run("a lookup key owned by another committee is not released", func(t *testing.T) {
		s, committees, _ := newCommitteeLockStorage()
		c := testCommittee("c-1", "project-1", "TSC", "project-1-tsc")
		require.NoError(t, s.Create(ctx, c))
		committees.values[nameLockKey(ctx, c)] = []byte("some-other-committee")

		require.NoError(t, s.Delete(ctx, "c-1", 1))

		assert.Equal(t, []byte("some-other-committee"), committees.values[nameLockKey(ctx, c)])
		assert.NotContains(t, committees.values, ssoLockKey("project-1-tsc"), "the SSO lock this committee owns is released")
	})

	t.Run("a failure to release a lookup key does not fail the delete", func(t *testing.T) {
		s, committees, _ := newCommitteeLockStorage()
		require.NoError(t, s.Create(ctx, testCommittee("c-1", "project-1", "TSC", "project-1-tsc")))
		committees.purgeErr = errors.New("simulated purge failure")

		require.NoError(t, s.Delete(ctx, "c-1", 1))

		assert.NotContains(t, committees.values, "c-1")
	})

	t.Run("an unknown committee is not found", func(t *testing.T) {
		s, _, _ := newCommitteeLockStorage()

		var notFound errs.NotFound
		assert.ErrorAs(t, s.Delete(ctx, "missing", 1), &notFound)
	})
}

// startJetStreamTestServer starts an in-process NATS server with JetStream enabled and returns a
// connection to it. Unlike the fake KVs above, its key-value buckets enforce revisions, so tests that
// need the real behavior of jetstream.LastRevision use it.
func startJetStreamTestServer(t *testing.T) jetstream.JetStream {
	t.Helper()

	ns, err := natsserver.NewServer(&natsserver.Options{
		Host:      "127.0.0.1",
		Port:      -1,
		NoLog:     true,
		NoSigs:    true,
		JetStream: true,
		StoreDir:  t.TempDir(),
	})
	require.NoError(t, err)
	go ns.Start()
	require.True(t, ns.ReadyForConnections(4*time.Second), "NATS server not ready")
	t.Cleanup(ns.Shutdown)

	nc, err := nats.Connect(ns.ClientURL())
	require.NoError(t, err)
	t.Cleanup(nc.Close)

	js, err := jetstream.New(nc)
	require.NoError(t, err)
	return js
}

// failingSettingsKV wraps a real settings bucket so its Create fails, after running beforeCreate. The
// bucket still answers reads, so the failed write reads back as absent.
type failingSettingsKV struct {
	jetstream.KeyValue
	beforeCreate func()
}

func (k *failingSettingsKV) Create(_ context.Context, _ string, _ []byte, _ ...jetstream.KVCreateOpt) (uint64, error) {
	if k.beforeCreate != nil {
		k.beforeCreate()
	}
	return 0, errors.New("simulated settings create failure")
}

// newRealCommitteeStorage builds a storage over real JetStream committee and settings buckets, with
// the settings Create wrapped to fail.
func newRealCommitteeStorage(t *testing.T) (*storage, jetstream.KeyValue, *failingSettingsKV) {
	t.Helper()
	ctx := context.Background()
	js := startJetStreamTestServer(t)

	committees, err := js.CreateKeyValue(ctx, jetstream.KeyValueConfig{Bucket: constants.KVBucketNameCommittees})
	require.NoError(t, err)
	settings, err := js.CreateKeyValue(ctx, jetstream.KeyValueConfig{Bucket: constants.KVBucketNameCommitteeSettings})
	require.NoError(t, err)

	failing := &failingSettingsKV{KeyValue: settings}
	s := &storage{client: &NATSClient{kvStore: map[string]jetstream.KeyValue{
		constants.KVBucketNameCommittees:        committees,
		constants.KVBucketNameCommitteeSettings: failing,
	}}}
	return s, committees, failing
}

func TestStorage_CreateCommittee_RealJetStream_SettingsFailure(t *testing.T) {
	ctx := context.Background()

	t.Run("removes the committee and releases its lookup keys", func(t *testing.T) {
		s, committees, _ := newRealCommitteeStorage(t)
		c := testCommittee("c-1", "project-1", "TSC", "project-1-tsc")

		require.Error(t, s.Create(ctx, c))

		for _, key := range []string{"c-1", nameLockKey(ctx, c), ssoLockKey("project-1-tsc")} {
			_, err := committees.Get(ctx, key)
			assert.ErrorIs(t, err, jetstream.ErrKeyNotFound, "key %q must be gone", key)
		}
	})

	t.Run("keeps a committee another writer advanced after this create wrote it", func(t *testing.T) {
		s, committees, failing := newRealCommitteeStorage(t)
		c := testCommittee("c-1", "project-1", "TSC", "project-1-tsc")
		// Between this create's base write and its failing settings write, another writer updates the
		// committee, which advances its revision past the one this create wrote.
		failing.beforeCreate = func() {
			entry, err := committees.Get(ctx, "c-1")
			require.NoError(t, err)
			stored := &model.CommitteeBase{}
			require.NoError(t, json.Unmarshal(entry.Value(), stored))
			stored.HasMailingList = true
			changed, err := json.Marshal(stored)
			require.NoError(t, err)
			_, err = committees.Update(ctx, "c-1", changed, entry.Revision())
			require.NoError(t, err)
		}

		require.Error(t, s.Create(ctx, c))

		entry, err := committees.Get(ctx, "c-1")
		require.NoError(t, err, "the committee the other writer updated must survive the rollback")
		stored := &model.CommitteeBase{}
		require.NoError(t, json.Unmarshal(entry.Value(), stored))
		assert.True(t, stored.HasMailingList, "the other writer's change must be kept")
		_, err = committees.Get(ctx, nameLockKey(ctx, c))
		assert.NoError(t, err, "the committee must keep its name lock")
		_, err = committees.Get(ctx, ssoLockKey("project-1-tsc"))
		assert.NoError(t, err, "the committee must keep its SSO group lock")
	})
}

// ---- Members ----

func newMemberLockStorage() (*storage, *lockKV) {
	members := newLockKV()
	s := &storage{client: &NATSClient{kvStore: map[string]jetstream.KeyValue{
		constants.KVBucketNameCommitteeMembers: members,
	}}}
	return s, members
}

func testMember(uid, committeeUID, email, username, orgID string) *model.CommitteeMember {
	return &model.CommitteeMember{CommitteeMemberBase: model.CommitteeMemberBase{
		UID:          uid,
		CommitteeUID: committeeUID,
		Email:        email,
		Username:     username,
		Organization: model.CommitteeMemberOrganization{ID: orgID, Name: "Org " + orgID},
	}}
}

const testOrgSFID = "001B000000IqhSLIAZ" // 18 characters
const otherOrgSFID = "001B000000AbCdEFGH"

// memberKeys returns every lookup key of the member in the committee-members bucket.
func memberKeyList(ctx context.Context, m *model.CommitteeMember) []string {
	k := buildMemberLookupKeys(ctx, m)
	keys := []string{k.unique}
	for _, idx := range k.indexes() {
		keys = append(keys, idx.key)
	}
	return keys
}

func TestStorage_CreateMember(t *testing.T) {
	ctx := context.Background()
	newMember := func(uid string) *model.CommitteeMember {
		return testMember(uid, "committee-1", "first.last@example.com", "first-last", testOrgSFID)
	}

	t.Run("writes the record, the uniqueness lock and every index", func(t *testing.T) {
		s, kv := newMemberLockStorage()
		m := newMember("m-1")

		require.NoError(t, s.CreateMember(ctx, m))

		assert.Contains(t, kv.values, "m-1")
		assert.Equal(t, []byte("m-1"), kv.values[fmt.Sprintf(constants.KVLookupMemberPrefix, m.BuildIndexKey(ctx))])
		assert.Contains(t, kv.values, fmt.Sprintf(constants.KVLookupMembersByCommitteePrefix, "committee-1", "m-1"))
		assert.Contains(t, kv.values, fmt.Sprintf(constants.KVLookupMembersByOrganizationPrefix, testOrgSFID, "m-1"))
		assert.Contains(t, kv.values, fmt.Sprintf(constants.KVLookupMembersByEmailPrefix, m.BuildEmailIndexKey(ctx), "m-1"))
		assert.Contains(t, kv.values, fmt.Sprintf(constants.KVLookupMembersByUsernamePrefix, m.BuildUsernameIndexKey(ctx), "m-1"))
	})

	t.Run("a member without organization or username only gets the indexes that apply", func(t *testing.T) {
		s, kv := newMemberLockStorage()
		m := testMember("m-1", "committee-1", "first.last@example.com", "", "")

		require.NoError(t, s.CreateMember(ctx, m))

		assert.Len(t, kv.values, 4, "the record, the lock, the committee index and the email index")
	})

	t.Run("a duplicate email in the same committee is a conflict and changes nothing", func(t *testing.T) {
		s, kv := newMemberLockStorage()
		require.NoError(t, s.CreateMember(ctx, newMember("m-1")))
		before := len(kv.values)

		err := s.CreateMember(ctx, testMember("m-2", "committee-1", " First.Last@Example.com ", "other", ""))

		var conflict errs.Conflict
		require.ErrorAs(t, err, &conflict)
		assert.Len(t, kv.values, before)
		assert.NotContains(t, kv.values, "m-2")
	})

	t.Run("the same email in another committee is allowed", func(t *testing.T) {
		s, _ := newMemberLockStorage()
		require.NoError(t, s.CreateMember(ctx, newMember("m-1")))

		other := newMember("m-2")
		other.CommitteeUID = "committee-2"

		require.NoError(t, s.CreateMember(ctx, other))
	})

	t.Run("a failed record write releases the uniqueness lock", func(t *testing.T) {
		s, kv := newMemberLockStorage()
		kv.failCreateFor = "m-1"

		require.Error(t, s.CreateMember(ctx, newMember("m-1")))
		assert.Empty(t, kv.values)

		kv.failCreateFor = ""
		require.NoError(t, s.CreateMember(ctx, newMember("m-1")), "the email must be reusable")
	})

	t.Run("a failed record write whose state cannot be read keeps the lock", func(t *testing.T) {
		s, kv := newMemberLockStorage()
		kv.failCreateFor = "m-1"
		kv.getErrFor = "m-1"
		m := newMember("m-1")

		require.Error(t, s.CreateMember(ctx, m))

		assert.Contains(t, kv.values, fmt.Sprintf(constants.KVLookupMemberPrefix, m.BuildIndexKey(ctx)))
	})

	t.Run("an ambiguous record write that landed is treated as created", func(t *testing.T) {
		s, kv := newMemberLockStorage()
		kv.ambiguousFor = "m-1"
		m := newMember("m-1")

		require.NoError(t, s.CreateMember(ctx, m))

		for _, key := range memberKeyList(ctx, m) {
			assert.Contains(t, kv.values, key)
		}
	})

	t.Run("a uniqueness lock write that lands but reports an error is released", func(t *testing.T) {
		s, kv := newMemberLockStorage()
		m := newMember("m-1")
		kv.ambiguousFor = buildMemberLookupKeys(ctx, m).unique

		require.Error(t, s.CreateMember(ctx, m))

		assert.Empty(t, kv.values, "the lock that landed must not stay behind")
	})

	t.Run("an index write that lands but reports an error is removed with the member", func(t *testing.T) {
		s, kv := newMemberLockStorage()
		m := newMember("m-1")
		kv.ambiguousFor = buildMemberLookupKeys(ctx, m).byEmail

		require.Error(t, s.CreateMember(ctx, m))

		assert.Empty(t, kv.values, "no record, lock, or index may be left behind")
	})

	t.Run("a cancelled request still releases the uniqueness lock", func(t *testing.T) {
		s, kv := newMemberLockStorage()
		reqCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		kv.cancel, kv.cancelOnCreate = cancel, "m-1"

		require.Error(t, s.CreateMember(reqCtx, newMember("m-1")))

		assert.Empty(t, kv.values)
	})

	t.Run("a failed index write removes the member and every key written", func(t *testing.T) {
		s, kv := newMemberLockStorage()
		m := newMember("m-1")
		kv.failCreateFor = fmt.Sprintf(constants.KVLookupMembersByEmailPrefix, m.BuildEmailIndexKey(ctx), "m-1")

		require.Error(t, s.CreateMember(ctx, m))

		assert.Empty(t, kv.values, "no record, lock, or index may be left behind")

		kv.failCreateFor = ""
		require.NoError(t, s.CreateMember(ctx, newMember("m-1")), "the email must be reusable")
	})

	t.Run("a failed index write whose member cannot be removed keeps the member and its keys", func(t *testing.T) {
		s, kv := newMemberLockStorage()
		m := newMember("m-1")
		kv.failCreateFor = fmt.Sprintf(constants.KVLookupMembersByUsernamePrefix, m.BuildUsernameIndexKey(ctx), "m-1")
		kv.deleteFailFor = "m-1"

		require.Error(t, s.CreateMember(ctx, m))

		assert.Contains(t, kv.values, "m-1")
		assert.Contains(t, kv.values, fmt.Sprintf(constants.KVLookupMemberPrefix, m.BuildIndexKey(ctx)))
	})

	t.Run("a member changed by another writer is kept when an index write then fails", func(t *testing.T) {
		s, kv := newMemberLockStorage()
		m := newMember("m-1")
		kv.ambiguousFor = "m-1"
		kv.failCreateFor = fmt.Sprintf(constants.KVLookupMembersByCommitteePrefix, "committee-1", "m-1")
		kv.afterAmbiguous = func() {
			stored := &model.CommitteeMember{}
			require.NoError(t, json.Unmarshal(kv.values["m-1"], stored))
			stored.FirstName = "Changed"
			changed, err := json.Marshal(stored)
			require.NoError(t, err)
			kv.values["m-1"] = changed
		}

		require.Error(t, s.CreateMember(ctx, m))

		assert.Contains(t, kv.values, "m-1", "the other writer's changes must not be rolled back")
		assert.Contains(t, kv.values, fmt.Sprintf(constants.KVLookupMemberPrefix, m.BuildIndexKey(ctx)))
	})

	t.Run("a member without a committee or UID is a validation error", func(t *testing.T) {
		s, _ := newMemberLockStorage()

		var validation errs.Validation
		assert.ErrorAs(t, s.CreateMember(ctx, nil), &validation)
		assert.ErrorAs(t, s.CreateMember(ctx, testMember("", "committee-1", "a@example.com", "", "")), &validation)
		assert.ErrorAs(t, s.CreateMember(ctx, testMember("m-1", "", "a@example.com", "", "")), &validation)
	})
}

func TestStorage_UpdateMember(t *testing.T) {
	ctx := context.Background()
	t.Run("delete races preserve not-found mapping", testMemberUpdateDeleteRaces)

	seed := func(t *testing.T) (*storage, *lockKV, *model.CommitteeMember) {
		t.Helper()
		s, kv := newMemberLockStorage()
		m := testMember("m-1", "committee-1", "first.last@example.com", "first-last", testOrgSFID)
		require.NoError(t, s.CreateMember(ctx, m))
		return s, kv, m
	}
	changed := func(mutate func(*model.CommitteeMember)) *model.CommitteeMember {
		m := testMember("m-1", "committee-1", "first.last@example.com", "first-last", testOrgSFID)
		mutate(m)
		return m
	}

	t.Run("a change that touches no lookup key reserves and releases nothing", func(t *testing.T) {
		s, kv, original := seed(t)
		before := len(kv.values)

		updated, err := s.UpdateMember(ctx, changed(func(m *model.CommitteeMember) { m.FirstName = "Renamed" }), 1)

		require.NoError(t, err)
		assert.Equal(t, "Renamed", updated.FirstName)
		assert.Len(t, kv.values, before)
		for _, key := range memberKeyList(ctx, original) {
			assert.Contains(t, kv.values, key)
		}
	})

	t.Run("a case-only email change keeps the same keys", func(t *testing.T) {
		s, kv, original := seed(t)
		before := len(kv.values)

		_, err := s.UpdateMember(ctx, changed(func(m *model.CommitteeMember) { m.Email = "First.Last@Example.com" }), 1)

		require.NoError(t, err)
		assert.Len(t, kv.values, before)
		assert.Contains(t, kv.values, memberKeyList(ctx, original)[0])
	})

	t.Run("an email change moves the uniqueness lock and the email index", func(t *testing.T) {
		s, kv, original := seed(t)
		moved := changed(func(m *model.CommitteeMember) { m.Email = "new.address@example.com" })

		_, err := s.UpdateMember(ctx, moved, 1)

		require.NoError(t, err)
		oldKeys, newKeys := buildMemberLookupKeys(ctx, original), buildMemberLookupKeys(ctx, moved)
		assert.NotContains(t, kv.values, oldKeys.unique)
		assert.NotContains(t, kv.values, oldKeys.byEmail)
		assert.Contains(t, kv.values, newKeys.unique)
		assert.Contains(t, kv.values, newKeys.byEmail)
		assert.Contains(t, kv.values, oldKeys.byCommittee, "the committee index does not change")
		assert.Contains(t, kv.values, oldKeys.byUsername, "the username index does not change")
	})

	t.Run("an organization change moves the organization index", func(t *testing.T) {
		s, kv, original := seed(t)
		moved := changed(func(m *model.CommitteeMember) { m.Organization.ID = otherOrgSFID })

		_, err := s.UpdateMember(ctx, moved, 1)

		require.NoError(t, err)
		assert.NotContains(t, kv.values, buildMemberLookupKeys(ctx, original).byOrganization)
		assert.Contains(t, kv.values, buildMemberLookupKeys(ctx, moved).byOrganization)
	})

	t.Run("removing the organization releases its index, and adding one reserves it", func(t *testing.T) {
		s, kv, original := seed(t)
		cleared := changed(func(m *model.CommitteeMember) { m.Organization = model.CommitteeMemberOrganization{} })

		_, err := s.UpdateMember(ctx, cleared, 1)
		require.NoError(t, err)
		assert.NotContains(t, kv.values, buildMemberLookupKeys(ctx, original).byOrganization)

		_, err = s.UpdateMember(ctx, changed(func(m *model.CommitteeMember) { m.Organization.ID = otherOrgSFID }), 2)
		require.NoError(t, err)
		assert.Contains(t, kv.values, fmt.Sprintf(constants.KVLookupMembersByOrganizationPrefix, otherOrgSFID, "m-1"))
	})

	t.Run("a username change moves the username index and clearing it releases it", func(t *testing.T) {
		s, kv, original := seed(t)

		_, err := s.UpdateMember(ctx, changed(func(m *model.CommitteeMember) { m.Username = "new-name" }), 1)
		require.NoError(t, err)
		assert.NotContains(t, kv.values, buildMemberLookupKeys(ctx, original).byUsername)
		assert.Contains(t, kv.values, fmt.Sprintf(constants.KVLookupMembersByUsernamePrefix, (&model.CommitteeMember{CommitteeMemberBase: model.CommitteeMemberBase{Username: "new-name"}}).BuildUsernameIndexKey(ctx), "m-1"))

		_, err = s.UpdateMember(ctx, changed(func(m *model.CommitteeMember) { m.Username = "" }), 2)
		require.NoError(t, err)
		for key := range kv.values {
			assert.NotContains(t, key, "committee-members-by-username", "no username index may remain")
		}
	})

	t.Run("a new email that is already a member is a conflict and reserves nothing", func(t *testing.T) {
		s, kv, _ := seed(t)
		require.NoError(t, s.CreateMember(ctx, testMember("m-2", "committee-1", "taken@example.com", "", "")))
		before := len(kv.values)

		_, err := s.UpdateMember(ctx, changed(func(m *model.CommitteeMember) {
			m.Email = "taken@example.com"
			m.Organization.ID = otherOrgSFID // a second change that must not leak a reservation
		}), 1)

		var conflict errs.Conflict
		require.ErrorAs(t, err, &conflict)
		assert.Len(t, kv.values, before)
	})

	t.Run("a failed index reservation releases the keys reserved before it", func(t *testing.T) {
		s, kv, original := seed(t)
		moved := changed(func(m *model.CommitteeMember) {
			m.Email = "new.address@example.com"
			m.Organization.ID = otherOrgSFID
		})
		newKeys := buildMemberLookupKeys(ctx, moved)
		kv.failCreateFor = newKeys.byOrganization // reserved after the uniqueness lock and before the email index
		before := len(kv.values)

		_, err := s.UpdateMember(ctx, moved, 1)

		require.Error(t, err)
		assert.Len(t, kv.values, before)
		assert.NotContains(t, kv.values, newKeys.unique, "the lock reserved before the failure must be released")
		for _, key := range memberKeyList(ctx, original) {
			assert.Contains(t, kv.values, key, "the member's own keys are untouched")
		}
	})

	t.Run("a stale revision is a conflict and releases the new keys", func(t *testing.T) {
		s, kv, _ := seed(t)
		_, err := s.UpdateMember(ctx, changed(func(m *model.CommitteeMember) { m.FirstName = "First update" }), 1)
		require.NoError(t, err)
		stale := changed(func(m *model.CommitteeMember) { m.Email = "stale.change@example.com" })

		_, err = s.UpdateMember(ctx, stale, 1)

		var conflict errs.Conflict
		require.ErrorAs(t, err, &conflict)
		assert.NotContains(t, kv.values, buildMemberLookupKeys(ctx, stale).unique)
		assert.NotContains(t, kv.values, buildMemberLookupKeys(ctx, stale).byEmail)
	})

	t.Run("a stale revision is a conflict even when the stored member equals the requested one", func(t *testing.T) {
		s, kv, _ := seed(t)
		moved := changed(func(m *model.CommitteeMember) { m.Email = "new.address@example.com" })
		_, err := s.UpdateMember(ctx, moved, 1)
		require.NoError(t, err)

		// A second writer read the same revision and wants to store the identical value.
		_, err = s.UpdateMember(ctx, moved, 1)

		var conflict errs.Conflict
		require.ErrorAs(t, err, &conflict)
		for _, key := range memberKeyList(ctx, moved) {
			assert.Contains(t, kv.values, key, "the stored member's keys must stay")
		}
	})

	t.Run("an index write that lands but reports an error is released", func(t *testing.T) {
		s, kv, _ := seed(t)
		moved := changed(func(m *model.CommitteeMember) { m.Email = "new.address@example.com" })
		newKeys := buildMemberLookupKeys(ctx, moved)
		kv.ambiguousFor = newKeys.byEmail
		before := len(kv.values)

		_, err := s.UpdateMember(ctx, moved, 1)

		require.Error(t, err)
		assert.NotContains(t, kv.values, newKeys.byEmail)
		assert.NotContains(t, kv.values, newKeys.unique)
		assert.Len(t, kv.values, before)
	})

	t.Run("an ambiguous write that landed is treated as updated and releases the old keys", func(t *testing.T) {
		s, kv, original := seed(t)
		kv.ambiguousFor = "m-1"
		moved := changed(func(m *model.CommitteeMember) { m.Email = "new.address@example.com" })

		_, err := s.UpdateMember(ctx, moved, 1)

		require.NoError(t, err)
		assert.Contains(t, kv.values, buildMemberLookupKeys(ctx, moved).unique)
		assert.NotContains(t, kv.values, buildMemberLookupKeys(ctx, original).unique, "the old email must not stay locked")
	})

	t.Run("an ambiguous email change that another writer changed afterwards keeps the new keys and releases the old", func(t *testing.T) {
		s, kv, original := seed(t)
		kv.ambiguousFor = "m-1"
		moved := changed(func(m *model.CommitteeMember) { m.Email = "new.address@example.com" })
		kv.afterAmbiguous = func() {
			stored := &model.CommitteeMember{}
			require.NoError(t, json.Unmarshal(kv.values["m-1"], stored))
			stored.FirstName = "Changed"
			changedBytes, err := json.Marshal(stored)
			require.NoError(t, err)
			kv.values["m-1"] = changedBytes
		}

		_, err := s.UpdateMember(ctx, moved, 1)

		require.Error(t, err)
		assert.Contains(t, kv.values, buildMemberLookupKeys(ctx, moved).unique)
		assert.NotContains(t, kv.values, buildMemberLookupKeys(ctx, original).unique)
	})

	t.Run("a failed write whose state cannot be read keeps the new keys", func(t *testing.T) {
		s, kv, _ := seed(t)
		kv.failUpdate = true
		kv.failGetAfterUpdate = true
		moved := changed(func(m *model.CommitteeMember) { m.Email = "new.address@example.com" })

		_, err := s.UpdateMember(ctx, moved, 1)

		require.Error(t, err)
		assert.Contains(t, kv.values, buildMemberLookupKeys(ctx, moved).unique)
	})

	t.Run("a cancelled request still releases the new keys", func(t *testing.T) {
		s, kv, _ := seed(t)
		kv.failUpdate = true
		moved := changed(func(m *model.CommitteeMember) { m.Email = "new.address@example.com" })
		reqCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		kv.beforeUpdate = cancel

		_, err := s.UpdateMember(reqCtx, moved, 1)

		require.Error(t, err)
		require.True(t, kv.updateAttempted)
		assert.NotContains(t, kv.values, buildMemberLookupKeys(ctx, moved).unique)
	})

	t.Run("a key the member already owns is not a conflict", func(t *testing.T) {
		s, kv, original := seed(t)
		target := changed(func(m *model.CommitteeMember) { m.Email = "new.address@example.com" })
		// Left over from earlier data: this member already owns the target email's lock.
		kv.values[buildMemberLookupKeys(ctx, target).unique] = []byte("m-1")

		_, err := s.UpdateMember(ctx, target, 1)

		require.NoError(t, err)
		assert.Contains(t, kv.values, buildMemberLookupKeys(ctx, target).unique)
		assert.NotContains(t, kv.values, buildMemberLookupKeys(ctx, original).unique)
	})

	t.Run("a lock a concurrent request released after the write is restored", func(t *testing.T) {
		s, kv, _ := seed(t)
		moved := changed(func(m *model.CommitteeMember) { m.Email = "new.address@example.com" })
		newUnique := buildMemberLookupKeys(ctx, moved).unique
		// Another update of the same member to the same address shared this lock's reservation, and its
		// failure path released it between this update's reservation and its write landing.
		kv.afterUpdate = func() { delete(kv.values, newUnique); delete(kv.revs, newUnique) }

		_, err := s.UpdateMember(ctx, moved, 1)

		require.NoError(t, err)
		assert.Equal(t, []byte("m-1"), kv.values[newUnique], "the member must keep the lock for its new email")
	})

	t.Run("a lock is not restored for a member deleted after the write", func(t *testing.T) {
		s, kv, _ := seed(t)
		moved := changed(func(m *model.CommitteeMember) { m.Email = "new.address@example.com" })
		newUnique := buildMemberLookupKeys(ctx, moved).unique
		kv.afterUpdate = func() {
			delete(kv.values, "m-1")
			delete(kv.revs, "m-1")
			delete(kv.values, newUnique)
			delete(kv.revs, newUnique)
		}

		_, err := s.UpdateMember(ctx, moved, 1)

		require.NoError(t, err)
		assert.NotContains(t, kv.values, newUnique, "a deleted member must not get its lock back")
	})

	t.Run("a lock is not restored for a member another update moved on from", func(t *testing.T) {
		s, kv, _ := seed(t)
		moved := changed(func(m *model.CommitteeMember) { m.Email = "new.address@example.com" })
		newUnique := buildMemberLookupKeys(ctx, moved).unique
		kv.afterUpdate = func() {
			// Another update stored a third address and released the lock this update had reserved.
			third := changed(func(m *model.CommitteeMember) { m.Email = "third.address@example.com" })
			thirdBytes, err := json.Marshal(third)
			require.NoError(t, err)
			kv.values["m-1"] = thirdBytes
			delete(kv.values, newUnique)
			delete(kv.revs, newUnique)
		}

		_, err := s.UpdateMember(ctx, moved, 1)

		require.NoError(t, err)
		assert.NotContains(t, kv.values, newUnique, "an address the member no longer uses must stay free")
	})

	t.Run("a lock another member took after the write is not overwritten and does not fail the update", func(t *testing.T) {
		s, kv, _ := seed(t)
		moved := changed(func(m *model.CommitteeMember) { m.Email = "new.address@example.com" })
		newUnique := buildMemberLookupKeys(ctx, moved).unique
		kv.afterUpdate = func() { kv.values[newUnique] = []byte("some-other-member") }

		_, err := s.UpdateMember(ctx, moved, 1)

		require.NoError(t, err, "the update has already been applied")
		assert.Equal(t, []byte("some-other-member"), kv.values[newUnique])
	})

	t.Run("an unknown member is not found", func(t *testing.T) {
		s, _ := newMemberLockStorage()

		var notFound errs.NotFound
		_, err := s.UpdateMember(ctx, testMember("missing", "committee-1", "a@example.com", "", ""), 1)
		assert.ErrorAs(t, err, &notFound)
	})
}

func TestStorage_DeleteMember(t *testing.T) {
	testMemberDeleteFenceRecovery(t)
	ctx := context.Background()
	seed := func(t *testing.T) (*storage, *lockKV, *model.CommitteeMember) {
		t.Helper()
		s, kv := newMemberLockStorage()
		m := testMember("m-1", "committee-1", "first.last@example.com", "first-last", testOrgSFID)
		require.NoError(t, s.CreateMember(ctx, m))
		return s, kv, m
	}

	t.Run("removes the record, the uniqueness lock and every index", func(t *testing.T) {
		s, kv, m := seed(t)

		require.NoError(t, s.DeleteMember(ctx, "m-1", 1))

		assert.Empty(t, kv.values)
		require.NoError(t, s.CreateMember(ctx, testMember("m-2", "committee-1", m.Email, "", "")), "the email must be reusable")
	})

	t.Run("a delete that was applied despite an error continues and releases the keys", func(t *testing.T) {
		s, kv, _ := seed(t)
		kv.ambiguousDeleteFor = "m-1"

		require.NoError(t, s.DeleteMember(ctx, "m-1", 1))

		assert.Empty(t, kv.values)
	})

	t.Run("a failed delete that cannot be confirmed keeps the member and its keys", func(t *testing.T) {
		s, kv, m := seed(t)
		kv.deleteFailFor = "m-1"

		require.Error(t, s.DeleteMember(ctx, "m-1", 1))

		assert.Contains(t, kv.values, "m-1")
		for _, key := range memberKeyList(ctx, m) {
			assert.Contains(t, kv.values, key)
		}
	})

	t.Run("a lookup key owned by another member is not released", func(t *testing.T) {
		s, kv, m := seed(t)
		unique := buildMemberLookupKeys(ctx, m).unique
		kv.values[unique] = []byte("some-other-member")

		require.NoError(t, s.DeleteMember(ctx, "m-1", 1))

		assert.Equal(t, []byte("some-other-member"), kv.values[unique])
		assert.NotContains(t, kv.values, buildMemberLookupKeys(ctx, m).byEmail, "the member's own keys are released")
	})

	t.Run("a record that cannot be decoded is still deleted, without releasing keys it cannot derive", func(t *testing.T) {
		s, kv, m := seed(t)
		kv.values["m-1"] = []byte("{not valid json")

		require.NoError(t, s.DeleteMember(ctx, "m-1", 1))

		assert.NotContains(t, kv.values, "m-1", "corrupt data must be removable")
		assert.Contains(t, kv.values, buildMemberLookupKeys(ctx, m).unique, "keys that cannot be derived are left for repair")
	})

	t.Run("an unknown member is not found", func(t *testing.T) {
		s, _ := newMemberLockStorage()

		var notFound errs.NotFound
		assert.ErrorAs(t, s.DeleteMember(ctx, "missing", 1), &notFound)
	})
}

// failingMemberKV wraps a real committee-members bucket so Create fails for one key, after running
// beforeCreate. All other calls reach the real bucket, which enforces revisions.
type failingMemberKV struct {
	jetstream.KeyValue
	failKey      string
	beforeCreate func()
}

func (k *failingMemberKV) Create(ctx context.Context, key string, value []byte, opts ...jetstream.KVCreateOpt) (uint64, error) {
	if key == k.failKey {
		if k.beforeCreate != nil {
			k.beforeCreate()
		}
		return 0, errors.New("simulated create failure")
	}
	return k.KeyValue.Create(ctx, key, value, opts...)
}

// newRealMemberStorage builds a storage over a real JetStream committee-members bucket.
func newRealMemberStorage(t *testing.T) (*storage, jetstream.KeyValue, *failingMemberKV) {
	t.Helper()
	js := startJetStreamTestServer(t)
	real, err := js.CreateKeyValue(context.Background(), jetstream.KeyValueConfig{Bucket: constants.KVBucketNameCommitteeMembers})
	require.NoError(t, err)

	failing := &failingMemberKV{KeyValue: real}
	s := &storage{client: &NATSClient{kvStore: map[string]jetstream.KeyValue{
		constants.KVBucketNameCommitteeMembers: failing,
	}}}
	return s, real, failing
}

func TestStorage_Member_RealJetStream(t *testing.T) {
	ctx := context.Background()
	newMember := func() *model.CommitteeMember {
		return testMember("m-1", "committee-1", "first.last@example.com", "first-last", testOrgSFID)
	}
	exists := func(t *testing.T, kv jetstream.KeyValue, key string) bool {
		t.Helper()
		_, err := kv.Get(ctx, key)
		if errors.Is(err, jetstream.ErrKeyNotFound) {
			return false
		}
		require.NoError(t, err)
		return true
	}
	// A real bucket's revision is the stream sequence, so tests read it instead of assuming 1.
	revision := func(t *testing.T, kv jetstream.KeyValue, key string) uint64 {
		t.Helper()
		entry, err := kv.Get(ctx, key)
		require.NoError(t, err)
		return entry.Revision()
	}

	t.Run("an index failure removes the member and every key written", func(t *testing.T) {
		s, kv, failing := newRealMemberStorage(t)
		m := newMember()
		failing.failKey = buildMemberLookupKeys(ctx, m).byEmail

		require.Error(t, s.CreateMember(ctx, m))

		for _, key := range append(memberKeyList(ctx, m), "m-1") {
			assert.False(t, exists(t, kv, key), "key %q must be gone", key)
		}
	})

	t.Run("a member another writer advanced is kept when an index write then fails", func(t *testing.T) {
		s, kv, failing := newRealMemberStorage(t)
		m := newMember()
		failing.failKey = buildMemberLookupKeys(ctx, m).byEmail
		// Between the member write and the failing index write, another writer updates the member,
		// which advances its revision past the one this create wrote.
		failing.beforeCreate = func() {
			entry, err := kv.Get(ctx, "m-1")
			require.NoError(t, err)
			stored := &model.CommitteeMember{}
			require.NoError(t, json.Unmarshal(entry.Value(), stored))
			stored.FirstName = "Changed"
			changed, err := json.Marshal(stored)
			require.NoError(t, err)
			_, err = kv.Update(ctx, "m-1", changed, entry.Revision())
			require.NoError(t, err)
		}

		require.Error(t, s.CreateMember(ctx, m))

		entry, err := kv.Get(ctx, "m-1")
		require.NoError(t, err, "the member the other writer updated must survive the rollback")
		stored := &model.CommitteeMember{}
		require.NoError(t, json.Unmarshal(entry.Value(), stored))
		assert.Equal(t, "Changed", stored.FirstName)
		assert.True(t, exists(t, kv, buildMemberLookupKeys(ctx, m).unique), "the member must keep its uniqueness lock")
	})

	t.Run("a stale revision keeps the member and its keys on delete", func(t *testing.T) {
		s, kv, _ := newRealMemberStorage(t)
		m := newMember()
		require.NoError(t, s.CreateMember(ctx, m))
		staleRev := revision(t, kv, "m-1")
		changed := newMember()
		changed.FirstName = "Changed"
		_, err := s.UpdateMember(ctx, changed, staleRev)
		require.NoError(t, err)

		require.Error(t, s.DeleteMember(ctx, "m-1", staleRev), "the revision is stale after the update")

		for _, key := range append(memberKeyList(ctx, m), "m-1") {
			assert.True(t, exists(t, kv, key), "key %q must still exist", key)
		}
	})

	t.Run("a stale revision is a conflict on update and releases the new keys", func(t *testing.T) {
		s, kv, _ := newRealMemberStorage(t)
		require.NoError(t, s.CreateMember(ctx, newMember()))
		staleRev := revision(t, kv, "m-1")
		first := newMember()
		first.FirstName = "First update"
		_, err := s.UpdateMember(ctx, first, staleRev)
		require.NoError(t, err)
		stale := newMember()
		stale.Email = "stale.change@example.com"

		_, err = s.UpdateMember(ctx, stale, staleRev)

		var conflict errs.Conflict
		require.ErrorAs(t, err, &conflict)
		assert.False(t, exists(t, kv, buildMemberLookupKeys(ctx, stale).unique))
		assert.False(t, exists(t, kv, buildMemberLookupKeys(ctx, stale).byEmail))
	})

	t.Run("an email change moves the keys and delete then releases everything", func(t *testing.T) {
		s, kv, _ := newRealMemberStorage(t)
		original := newMember()
		require.NoError(t, s.CreateMember(ctx, original))
		moved := newMember()
		moved.Email = "new.address@example.com"

		_, err := s.UpdateMember(ctx, moved, revision(t, kv, "m-1"))
		require.NoError(t, err)
		assert.False(t, exists(t, kv, buildMemberLookupKeys(ctx, original).unique))
		assert.True(t, exists(t, kv, buildMemberLookupKeys(ctx, moved).unique))

		require.NoError(t, s.DeleteMember(ctx, "m-1", revision(t, kv, "m-1")))
		for _, key := range append(memberKeyList(ctx, moved), "m-1") {
			assert.False(t, exists(t, kv, key), "key %q must be gone", key)
		}
	})
}

// The HTTP layer maps the outer error type (cmd/committee-api/service/error.go), so these check it
// directly: errors.As would also accept an internal error that wraps the right one.
func requireOuterConflict(t *testing.T, err error) {
	t.Helper()
	_, ok := err.(errs.Conflict)
	require.True(t, ok, "want a conflict as the outer error, got %T: %v", err, err)
}

func requireOuterNotFound(t *testing.T, err error) {
	t.Helper()
	_, ok := err.(errs.NotFound)
	require.True(t, ok, "want not found as the outer error, got %T: %v", err, err)
}

// requireNoBackendText checks that an error a client can see carries no NATS error text.
func requireNoBackendText(t *testing.T, err error) {
	t.Helper()
	assert.NotContains(t, err.Error(), "nats")
	assert.NotContains(t, err.Error(), "sequence")
}

func requireOuterValidation(t *testing.T, err error) {
	t.Helper()
	_, ok := err.(errs.Validation)
	require.True(t, ok, "want a validation error as the outer error, got %T: %v", err, err)
}

func newConflictTestMember(uid, email string) *model.CommitteeMember {
	return &model.CommitteeMember{CommitteeMemberBase: model.CommitteeMemberBase{
		UID: uid, CommitteeUID: "c-1", Username: "first-last-" + uid, Email: email, FirstName: "First", LastName: "Last",
		CreatedAt: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC), UpdatedAt: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC),
	}}
}

// A write guarded by a revision that is no longer current is a conflict (a 409), as the PostgreSQL store
// reports it, whichever record it targets; a read or delete with an empty uid is a validation error (a 400).
func TestStorage_LostSwapIsConflict(t *testing.T) {
	ctx := context.Background()
	s := NewStorage(newKVClient(t))

	require.NoError(t, s.CreateMember(ctx, newConflictTestMember("m-1", "first.last@example.com")))
	_, memberRevision, err := s.GetMember(ctx, "m-1")
	require.NoError(t, err)

	invite := &model.CommitteeInvite{UID: "i-1", CommitteeUID: "c-1", InviteeEmail: "first.last@example.com", Status: "pending", CreatedAt: time.Now()}
	require.NoError(t, s.CreateInvite(ctx, invite))
	_, inviteRevision, err := s.GetInvite(ctx, "i-1")
	require.NoError(t, err)

	application := &model.CommitteeApplication{UID: "a-1", CommitteeUID: "c-1", ApplicantEmail: "first.last@example.com", Status: "pending", CreatedAt: time.Now()}
	require.NoError(t, s.CreateApplication(ctx, application))
	_, applicationRevision, err := s.GetApplication(ctx, "a-1")
	require.NoError(t, err)

	t.Run("delete member", func(t *testing.T) {
		err := s.DeleteMember(ctx, "m-1", memberRevision+1000)
		requireOuterConflict(t, err)
		requireNoBackendText(t, err)
		_, _, err = s.GetMember(ctx, "m-1")
		require.NoError(t, err, "a rejected delete changes nothing")
	})

	t.Run("update invite", func(t *testing.T) {
		invite.Status = "accepted"
		require.NoError(t, s.UpdateInvite(ctx, invite, inviteRevision))
		invite.Status = "stale writer"
		err := s.UpdateInvite(ctx, invite, inviteRevision)
		requireOuterConflict(t, err)
		requireNoBackendText(t, err)
		got, _, err := s.GetInvite(ctx, "i-1")
		require.NoError(t, err)
		assert.Equal(t, "accepted", got.Status)
	})

	t.Run("update application", func(t *testing.T) {
		application.Status = "approved"
		require.NoError(t, s.UpdateApplication(ctx, application, applicationRevision))
		application.Status = "stale writer"
		requireOuterConflict(t, s.UpdateApplication(ctx, application, applicationRevision))
		got, _, err := s.GetApplication(ctx, "a-1")
		require.NoError(t, err)
		assert.Equal(t, "approved", got.Status)
	})

	t.Run("update member", func(t *testing.T) {
		member, revision, err := s.GetMember(ctx, "m-1")
		require.NoError(t, err)
		member.JobTitle = "first writer"
		_, err = s.UpdateMember(ctx, member, revision)
		require.NoError(t, err)
		member.JobTitle = "stale writer"
		_, err = s.UpdateMember(ctx, member, revision)
		requireOuterConflict(t, err)
		requireNoBackendText(t, err)
	})

	// JetStream reports an update of a key that does not exist as a lost swap too, so the store re-reads
	// to tell the two apart, as the PostgreSQL store does.
	t.Run("an update of a missing record is not found", func(t *testing.T) {
		requireOuterNotFound(t, s.UpdateInvite(ctx, &model.CommitteeInvite{UID: "missing", CommitteeUID: "c-1", InviteeEmail: "first.last@example.com"}, 1))
		requireOuterNotFound(t, s.UpdateApplication(ctx, &model.CommitteeApplication{UID: "missing", CommitteeUID: "c-1", ApplicantEmail: "first.last@example.com"}, 1))
	})

	t.Run("an empty uid is a validation error", func(t *testing.T) {
		_, _, err := s.GetMember(ctx, "")
		requireOuterValidation(t, err)
		_, err = s.GetMemberRevision(ctx, "")
		requireOuterValidation(t, err)
		_, _, err = s.GetInvite(ctx, "")
		requireOuterValidation(t, err)
		_, _, err = s.GetApplication(ctx, "")
		requireOuterValidation(t, err)
		_, _, err = s.GetSettings(ctx, "")
		requireOuterValidation(t, err)
		requireOuterValidation(t, s.DeleteMember(ctx, "", 1))
	})
}

// failingUpdateKV wraps a real bucket so every Update fails with err, which is how a lost compare-and-swap
// looks to the store: jetstream.ErrKeyExists is JetStream's "wrong last sequence". After okGets reads,
// every Get fails with getErr, when it is set, so a test can make the re-read that follows a lost swap fail.
type failingUpdateKV struct {
	jetstream.KeyValue
	err    error
	getErr error
	okGets int
	gets   int
}

func (k *failingUpdateKV) Update(context.Context, string, []byte, uint64) (uint64, error) {
	return 0, k.err
}

func (k *failingUpdateKV) Get(ctx context.Context, key string) (jetstream.KeyValueEntry, error) {
	k.gets++
	if k.getErr != nil && k.gets > k.okGets {
		return nil, k.getErr
	}
	return k.KeyValue.Get(ctx, key)
}

// vanishingKV wraps a real bucket so Update fails with a lost swap and the key is gone afterwards, which
// is a record deleted between the read and the guarded write.
type vanishingKV struct {
	jetstream.KeyValue
	updated bool
}

func (k *vanishingKV) Update(context.Context, string, []byte, uint64) (uint64, error) {
	k.updated = true
	return 0, jetstream.ErrKeyExists
}

func (k *vanishingKV) Get(ctx context.Context, key string) (jetstream.KeyValueEntry, error) {
	if k.updated {
		return nil, jetstream.ErrKeyNotFound
	}
	return k.KeyValue.Get(ctx, key)
}

// rereadFailsKV wraps a real bucket so every read after a successful Update fails.
type rereadFailsKV struct {
	jetstream.KeyValue
	updated     bool
	failedReads int
}

func (k *rereadFailsKV) Update(ctx context.Context, key string, value []byte, revision uint64) (uint64, error) {
	rev, err := k.KeyValue.Update(ctx, key, value, revision)
	k.updated = err == nil
	return rev, err
}

func (k *rereadFailsKV) Get(ctx context.Context, key string) (jetstream.KeyValueEntry, error) {
	if k.updated {
		k.failedReads++
		return nil, errors.New("simulated read failure")
	}
	return k.KeyValue.Get(ctx, key)
}

// A recount whose write landed reports the change even when the check after it fails, so the composite
// store replicates it, and returns the error too, so the caller retries the unconfirmed count.
func TestStorage_RecountReportsALandedWrite(t *testing.T) {
	ctx := context.Background()
	client := newKVClient(t)
	s := NewStorage(client)
	// The fixture stores a count of 4 that no member backs.
	require.NoError(t, s.Create(ctx, storetest.NewCommittee("uid-1", "project-1", "Committee One")))
	real := client.kvStore[constants.KVBucketNameCommittees]
	kv := &rereadFailsKV{KeyValue: real}
	client.kvStore[constants.KVBucketNameCommittees] = kv

	base, changed, err := s.RecountTotalMembers(ctx, "uid-1")
	require.Equal(t, 1, kv.failedReads, "the check after the write failed")
	require.Error(t, err, "an unconfirmed count is retried")
	require.True(t, changed, "the landed write is still reported, so it is replicated")
	require.Equal(t, 0, base.TotalMembers)

	client.kvStore[constants.KVBucketNameCommittees] = real
	stored, _, err := s.GetBase(ctx, "uid-1")
	require.NoError(t, err)
	require.Equal(t, 0, stored.TotalMembers)
}

// The counter updates read the committee and write it back guarded by the revision they read, so another
// writer in between makes the write lose the swap: a conflict, not an internal error (a recount retries a
// lost swap a few times first). A different failure
// stays an internal error.
func TestStorage_CounterLostSwapIsConflict(t *testing.T) {
	ctx := context.Background()
	client := newKVClient(t)
	s := NewStorage(client)
	require.NoError(t, s.Create(ctx, storetest.NewCommittee("uid-1", "project-1", "Committee One")))
	real := client.kvStore[constants.KVBucketNameCommittees]

	client.kvStore[constants.KVBucketNameCommittees] = &failingUpdateKV{KeyValue: real, err: jetstream.ErrKeyExists}
	_, _, err := s.RecountTotalMembers(ctx, "uid-1")
	requireOuterConflict(t, err)
	requireNoBackendText(t, err)
	_, _, err = s.UpdateHasMailingList(ctx, "uid-1", false)
	requireOuterConflict(t, err)

	client.kvStore[constants.KVBucketNameCommittees] = &failingUpdateKV{KeyValue: real, err: errors.New("simulated failure")}
	_, _, err = s.RecountTotalMembers(ctx, "uid-1")
	_, ok := err.(errs.Unexpected)
	require.True(t, ok, "want an internal error as the outer error, got %T: %v", err, err)
}

// newKVClient starts an in-process JetStream server with every bucket the service binds to, which
// the deployment creates ahead of time, and returns a client connected to it.
func newKVClient(t *testing.T) *NATSClient {
	t.Helper()
	js := startJetStreamTestServer(t)
	url := js.Conn().ConnectedUrl()

	ctx := context.Background()
	for _, bucket := range []string{
		constants.KVBucketNameCommittees,
		constants.KVBucketNameCommitteeSettings,
		constants.KVBucketNameCommitteeMembers,
		constants.KVBucketNameCommitteeInvites,
		constants.KVBucketNameCommitteeApplications,
		constants.KVBucketNameCommitteeLinks,
		constants.KVBucketNameCommitteeFolders,
		constants.KVBucketNameCommitteeDocuments,
		constants.KVBucketNameGroupWeeklyBriefs,
		constants.KVBucketNameGroupWeeklyBriefUIDIndex,
		constants.KVBucketNameGroupWeeklyBriefThrottle,
	} {
		_, err := js.CreateKeyValue(ctx, jetstream.KeyValueConfig{Bucket: bucket, History: 5})
		require.NoError(t, err, bucket)
	}
	_, err := js.CreateObjectStore(ctx, jetstream.ObjectStoreConfig{Bucket: constants.ObjectStoreNameCommitteeDocuments})
	require.NoError(t, err)

	client, err := NewClient(ctx, Config{URL: url, Timeout: 5 * time.Second, MaxReconnect: 3, ReconnectWait: time.Second})
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })
	return client
}

// The NATS KV store runs the same behavioral suites as the PostgreSQL store (see
// internal/infrastructure/postgres/store_test.go), with no differences declared for the committee
// suite.
func TestContract_Committee(t *testing.T) {
	storetest.RunCommitteeContract(t, storetest.Backend{Name: "kv"}, func(t *testing.T) port.CommitteeReaderWriter {
		return NewStorage(newKVClient(t))
	})
}

// memberReadFailsKV wraps the members bucket so reading one member fails, and records whether the
// key listings it opened were stopped.
type memberReadFailsKV struct {
	jetstream.KeyValue
	failKey string
	err     error
	listers []*stopRecordingLister
}

func (k *memberReadFailsKV) ListKeysFiltered(ctx context.Context, filters ...string) (jetstream.KeyLister, error) {
	lister, err := k.KeyValue.ListKeysFiltered(ctx, filters...)
	if err != nil {
		return nil, err
	}
	recording := &stopRecordingLister{KeyLister: lister}
	k.listers = append(k.listers, recording)
	return recording, nil
}

// stopRecordingLister records Stop.
type stopRecordingLister struct {
	jetstream.KeyLister
	stopped bool
}

func (l *stopRecordingLister) Stop() error {
	l.stopped = true
	return l.KeyLister.Stop()
}

func (k *memberReadFailsKV) Get(ctx context.Context, key string) (jetstream.KeyValueEntry, error) {
	if key == k.failKey {
		return nil, k.err
	}
	return k.KeyValue.Get(ctx, key)
}

// The recount counts with a strict scan: a member it cannot read fails the recount rather than being
// left out of the count, while a member that is gone (deleted during the scan) is not counted.
func TestStorage_RecountCountsWithAStrictScan(t *testing.T) {
	tests := []struct {
		name      string
		err       error
		wantErr   bool
		wantCount int
	}{
		{name: "an unreadable member fails the recount", err: errors.New("simulated read failure"), wantErr: true, wantCount: 4},
		{name: "a deleted member is not counted", err: jetstream.ErrKeyNotFound, wantCount: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			client := newKVClient(t)
			s := NewStorage(client)
			// The fixture stores a count of 4 that no member backs.
			require.NoError(t, s.Create(ctx, storetest.NewCommittee("uid-1", "project-1", "Committee One")))
			require.NoError(t, s.CreateMember(ctx, storetest.NewMember("m-1", "uid-1", "first.last@example.com")))
			require.NoError(t, s.CreateMember(ctx, storetest.NewMember("m-2", "uid-1", "first.last2@example.com")))
			real := client.kvStore[constants.KVBucketNameCommitteeMembers]
			members := &memberReadFailsKV{KeyValue: real, failKey: "m-2", err: tt.err}
			client.kvStore[constants.KVBucketNameCommitteeMembers] = members

			_, _, err := s.RecountTotalMembers(ctx, "uid-1")
			if tt.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			require.NotEmpty(t, members.listers)
			for _, lister := range members.listers {
				assert.True(t, lister.stopped, "every key listing is stopped, including one a failed scan left early")
			}
			client.kvStore[constants.KVBucketNameCommitteeMembers] = real
			stored, _, err := s.GetBase(ctx, "uid-1")
			require.NoError(t, err)
			require.Equal(t, tt.wantCount, stored.TotalMembers)
		})
	}
}

// pendingKeysLister is a key listing whose producer, like the NATS one, blocks sending each key until
// it is read, and reports on done when it has finished.
type pendingKeysLister struct {
	keys chan string
	done chan struct{}
}

func newPendingKeysLister(keys []string) *pendingKeysLister {
	l := &pendingKeysLister{keys: make(chan string), done: make(chan struct{})}
	go func() {
		defer close(l.done)
		defer close(l.keys)
		for _, key := range keys {
			l.keys <- key
		}
	}()
	return l
}

func (l *pendingKeysLister) Keys() <-chan string { return l.keys }
func (l *pendingKeysLister) Stop() error         { return nil }

// pendingKeysKV lists the given keys for any filter and fails reading the member failKey.
type pendingKeysKV struct {
	jetstream.KeyValue
	lister  *pendingKeysLister
	failKey string
}

func (k *pendingKeysKV) ListKeysFiltered(context.Context, ...string) (jetstream.KeyLister, error) {
	return k.lister, nil
}

func (k *pendingKeysKV) Get(ctx context.Context, key string) (jetstream.KeyValueEntry, error) {
	if key == k.failKey {
		return nil, errors.New("simulated read failure")
	}
	return k.KeyValue.Get(ctx, key)
}

// A strict scan that fails on its first member still reads the rest of the listing, so the listing's
// producer is not left blocked on keys nobody reads.
func TestStorage_RecountDrainsTheListingWhenTheScanFailsEarly(t *testing.T) {
	ctx := context.Background()
	client := newKVClient(t)
	s := NewStorage(client)
	require.NoError(t, s.Create(ctx, storetest.NewCommittee("uid-1", "project-1", "Committee One")))
	keys := []string{fmt.Sprintf(constants.KVLookupMembersByCommitteePrefix, "uid-1", "m-unreadable")}
	for i := range 300 {
		keys = append(keys, fmt.Sprintf(constants.KVLookupMembersByCommitteePrefix, "uid-1", fmt.Sprintf("m-%d", i)))
	}
	lister := newPendingKeysLister(keys)
	client.kvStore[constants.KVBucketNameCommitteeMembers] = &pendingKeysKV{
		KeyValue: client.kvStore[constants.KVBucketNameCommitteeMembers],
		lister:   lister,
		failKey:  "m-unreadable",
	}

	_, _, err := s.RecountTotalMembers(ctx, "uid-1")
	require.Error(t, err)
	select {
	case <-lister.done:
	case <-time.After(5 * time.Second):
		t.Fatal("the listing's producer is still blocked on unread keys")
	}
	_, open := <-lister.keys
	assert.False(t, open, "the listing was read to its end")
}

func TestTotalMembersRecountRace(t *testing.T) {
	storetest.RunTotalMembersRecountRace(t, context.Background(), storetest.Backend{Name: "kv"}, func(t *testing.T) port.CommitteeReaderWriter {
		return NewStorage(newKVClient(t))
	})
}

// JetStream reports an update of a missing key as a lost swap, so a lost swap re-reads the key. A re-read that
// itself fails says nothing about whether the record exists: that is an internal error, not a conflict. A key
// that is gone is not found.
func TestStorage_LostSwapRereadOutcome(t *testing.T) {
	ctx := context.Background()
	client := newKVClient(t)
	s := NewStorage(client)
	require.NoError(t, s.Create(ctx, storetest.NewCommittee("uid-1", "project-1", "Committee One")))
	real := client.kvStore[constants.KVBucketNameCommittees]

	// The recount reads the committee once before it writes, so the second read is the one after the lost swap.
	client.kvStore[constants.KVBucketNameCommittees] = &failingUpdateKV{KeyValue: real, err: jetstream.ErrKeyExists, getErr: errors.New("simulated read failure"), okGets: 1}
	_, _, err := s.RecountTotalMembers(ctx, "uid-1")
	_, ok := err.(errs.Unexpected)
	require.True(t, ok, "want an internal error when the re-read fails, got %T: %v", err, err)

	client.kvStore[constants.KVBucketNameCommittees] = &failingUpdateKV{KeyValue: real, err: jetstream.ErrKeyExists, getErr: jetstream.ErrKeyNotFound, okGets: 1}
	_, _, err = s.RecountTotalMembers(ctx, "uid-1")
	requireOuterNotFound(t, err)

	client.kvStore[constants.KVBucketNameCommittees] = &failingUpdateKV{KeyValue: real, err: jetstream.ErrKeyExists}
	_, _, err = s.RecountTotalMembers(ctx, "uid-1")
	requireOuterConflict(t, err)
}

// A member deleted after it was read, before the guarded update, is not found (a 404), not a conflict.
func TestStorage_UpdateMemberDeletedBeforeSwapIsNotFound(t *testing.T) {
	ctx := context.Background()
	client := newKVClient(t)
	s := NewStorage(client)
	require.NoError(t, s.CreateMember(ctx, newConflictTestMember("m-1", "first.last@example.com")))
	member, revision, err := s.GetMember(ctx, "m-1")
	require.NoError(t, err)

	client.kvStore[constants.KVBucketNameCommitteeMembers] = &vanishingKV{KeyValue: client.kvStore[constants.KVBucketNameCommitteeMembers]}
	member.JobTitle = "updated"
	_, err = s.UpdateMember(ctx, member, revision)
	requireOuterNotFound(t, err)
}

func TestContract_Members(t *testing.T) {
	storetest.RunMemberContract(t, storetest.Backend{Name: "kv"}, func(t *testing.T) port.CommitteeReaderWriter {
		return NewStorage(newKVClient(t))
	})
}

func TestContract_Invites(t *testing.T) {
	storetest.RunInviteContract(t, storetest.Backend{Name: "kv"}, func(t *testing.T) port.CommitteeReaderWriter {
		return NewStorage(newKVClient(t))
	})
}

func TestContract_Applications(t *testing.T) {
	storetest.RunApplicationContract(t, storetest.Backend{Name: "kv"}, func(t *testing.T) port.CommitteeReaderWriter {
		return NewStorage(newKVClient(t))
	})
}

// A create that is refused because its uid is taken releases the lookup key it reserved, guarded by the
// revision of its own reservation: a key another create took over since is left alone.
func TestReleaseLookupKey(t *testing.T) {
	ctx := context.Background()
	kv := newKVClient(t).kvStore[constants.KVBucketNameCommitteeInvites]
	present := func(key string) bool {
		_, err := kv.Get(ctx, key)
		return err == nil
	}

	reserved, err := kv.Create(ctx, "lookup/one", []byte("i-1"))
	require.NoError(t, err)
	releaseLookupKey(ctx, kv, "lookup/one", reserved+1000, errors.New("refused"), "invite_uid", "i-1")
	assert.True(t, present("lookup/one"), "a key that is no longer the caller's reservation is left alone")

	releaseLookupKey(ctx, kv, "lookup/one", reserved, errors.New("refused"), "invite_uid", "i-1")
	assert.False(t, present("lookup/one"), "the caller's own reservation is released")

	// A second release of the same reservation hits the revision guard, and a key that never existed is not
	// found: neither is an error, and nothing is created.
	releaseLookupKey(ctx, kv, "lookup/one", reserved, errors.New("refused"), "invite_uid", "i-1")
	releaseLookupKey(ctx, kv, "lookup/never-existed", 1, errors.New("refused"), "invite_uid", "i-1")
	assert.False(t, present("lookup/one"))
	assert.False(t, present("lookup/never-existed"))
}

// A delete frees the name lock of the record it deleted, and only while the lock still holds that record's
// uid: a lock another record holds is left alone, and a lock that is already gone is not an error.
func TestPurgeOwnedLookupKey(t *testing.T) {
	ctx := context.Background()
	kv := newKVClient(t).kvStore[constants.KVBucketNameCommitteeDocuments]
	present := func(key string) bool {
		_, err := kv.Get(ctx, key)
		return err == nil
	}

	_, err := kv.Create(ctx, "lookup/name", []byte("d-other"))
	require.NoError(t, err)
	purgeOwnedLookupKey(ctx, kv, "lookup/name", "d-1")
	assert.True(t, present("lookup/name"), "a lock another record holds is left alone")

	purgeOwnedLookupKey(ctx, kv, "lookup/name", "d-other")
	assert.False(t, present("lookup/name"), "the record's own lock is released")

	purgeOwnedLookupKey(ctx, kv, "lookup/name", "d-other")
	purgeOwnedLookupKey(ctx, kv, "lookup/never-existed", "d-1")
	assert.False(t, present("lookup/never-existed"), "a lock that is already gone is not an error")
}

// failingCreateKV wraps a real bucket so Create of one key fails with err, which is how a refused write
// looks to the store.
type failingCreateKV struct {
	jetstream.KeyValue
	key string
	err error
}

func (k *failingCreateKV) Create(ctx context.Context, key string, value []byte, opts ...jetstream.KVCreateOpt) (uint64, error) {
	if key == k.key {
		return 0, k.err
	}
	return k.KeyValue.Create(ctx, key, value, opts...)
}

// On a clustered stream the server can refuse an expected-sequence check with error 10164 ("wrong last
// sequence", without the sequence) instead of 10071, which nats.go maps to ErrKeyExists and not 10164. Both are
// the same refusal, so a create refused with either releases the lookup key it reserved and is a conflict.
func TestStorage_TakenUIDRefusedWithEitherWrongLastSequenceCode(t *testing.T) {
	ctx := context.Background()
	inflight := &jetstream.APIError{Code: 400, ErrorCode: 10164, Description: "wrong last sequence"}
	require.NotErrorIs(t, inflight, jetstream.ErrKeyExists, "nats.go does not map 10164 to ErrKeyExists")

	client := newKVClient(t)
	s := NewStorage(client)
	require.NoError(t, s.CreateMember(ctx, newConflictTestMember("m-1", "first.last@example.com")))

	cases := map[string]struct {
		bucket string
		key    string
		create func(uid string) error
	}{
		"invite": {constants.KVBucketNameCommitteeInvites, "i-new", func(uid string) error {
			return s.CreateInvite(ctx, storetest.NewInvite(uid, "committee-9", "first.last9@example.com"))
		}},
		"application": {constants.KVBucketNameCommitteeApplications, "a-new", func(uid string) error {
			return s.CreateApplication(ctx, storetest.NewApplication(uid, "committee-9", "first.last9@example.com"))
		}},
		"member": {constants.KVBucketNameCommitteeMembers, "m-1", func(uid string) error {
			member := newConflictTestMember(uid, "first.last9@example.com")
			member.CommitteeUID = "committee-9"
			return s.CreateMember(ctx, member)
		}},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			real := client.kvStore[c.bucket]
			client.kvStore[c.bucket] = &failingCreateKV{KeyValue: real, key: c.key, err: inflight}
			requireOuterConflict(t, c.create(c.key))

			// The refused create reserved nothing: the same email can still be used in that committee.
			client.kvStore[c.bucket] = real
			require.NoError(t, c.create(c.key+"-retry"))
		})
	}
}

// On a clustered stream the server can answer a refused expected-sequence check with error 10164 instead of
// 10071, and nats.go maps only 10071 to jetstream.ErrKeyExists. Every place that reads a refused create or
// swap as "the key is taken" must see both, or a taken name is a 500 where it is a 409, a retried index
// write fails where it is idempotent, and a lost swap on a member update goes unnoticed.
func TestStorage_ClusteredWrongLastSequenceReadsAsTaken(t *testing.T) {
	ctx := context.Background()
	inflight := &jetstream.APIError{Code: 400, ErrorCode: 10164, Description: "wrong last sequence"}
	require.NotErrorIs(t, inflight, jetstream.ErrKeyExists, "nats.go does not map 10164 to ErrKeyExists")

	t.Run("committee name and SSO group locks are a conflict", func(t *testing.T) {
		client := newKVClient(t)
		s := NewStorage(client)
		committee := storetest.NewCommittee("uid-1", "project-1", "Committee One")
		committee.SSOGroupName = "sso-group-1"
		nameKey, ssoKey := committeeLookupKeys(ctx, committee)
		real := client.kvStore[constants.KVBucketNameCommittees]
		for name, key := range map[string]string{"name": nameKey, "sso": ssoKey} {
			client.kvStore[constants.KVBucketNameCommittees] = &failingCreateKV{KeyValue: real, key: key, err: inflight}
			requireOuterConflict(t, s.Create(ctx, committee))
			client.kvStore[constants.KVBucketNameCommittees] = real
			_, errGet := real.Get(ctx, nameKey)
			require.ErrorIs(t, errGet, jetstream.ErrKeyNotFound, "%s: a refused create reserves nothing", name)
		}
		require.NoError(t, s.Create(ctx, committee))
	})

	t.Run("a lock the owner already holds counts as held, and another owner's is taken", func(t *testing.T) {
		kv := newKVClient(t).kvStore[constants.KVBucketNameCommitteeMembers]
		_, err := kv.Create(ctx, "lookup/held", []byte("m-1"))
		require.NoError(t, err)
		wrapped := &failingCreateKV{KeyValue: kv, key: "lookup/held", err: inflight}

		newlyReserved, err := reserveOwnedKey(ctx, wrapped, "m-1", "lookup/held")
		require.NoError(t, err)
		assert.False(t, newlyReserved)
		_, err = reserveOwnedKey(ctx, wrapped, "m-2", "lookup/held")
		require.Error(t, err)
		assert.True(t, isJetStreamCASConflict(err))
	})

	t.Run("a member email lock is a conflict", func(t *testing.T) {
		client := newKVClient(t)
		s := NewStorageBackend(client)
		client.kvStore[constants.KVBucketNameCommitteeMembers] = &failingCreateKV{KeyValue: client.kvStore[constants.KVBucketNameCommitteeMembers], key: "lookup/unique", err: inflight}
		reserved, err := s.reserveMemberKeys(ctx, "m-1", "lookup/unique", nil)
		requireOuterConflict(t, err)
		assert.Empty(t, reserved)
	})

	t.Run("an invite or application lock is a conflict", func(t *testing.T) {
		client := newKVClient(t)
		s := NewStorage(client)
		invite := storetest.NewInvite("i-1", "committee-9", "first.last9@example.com")
		application := storetest.NewApplication("a-1", "committee-9", "first.last9@example.com")
		for _, c := range []struct {
			bucket, key string
			create      func() error
		}{
			{constants.KVBucketNameCommitteeInvites, fmt.Sprintf(constants.KVLookupInvitePrefix, invite.BuildIndexKey(ctx)), func() error { return s.CreateInvite(ctx, invite) }},
			{constants.KVBucketNameCommitteeApplications, fmt.Sprintf(constants.KVLookupApplicationPrefix, application.BuildIndexKey(ctx)), func() error { return s.CreateApplication(ctx, application) }},
		} {
			real := client.kvStore[c.bucket]
			client.kvStore[c.bucket] = &failingCreateKV{KeyValue: real, key: c.key, err: inflight}
			requireOuterConflict(t, c.create())
			client.kvStore[c.bucket] = real
			require.NoError(t, c.create(), "a refused create reserves nothing")
		}
	})

	t.Run("an index write that already exists is idempotent", func(t *testing.T) {
		client := newKVClient(t)
		s := NewStorageBackend(client)
		member := newConflictTestMember("m-1", "first.last@example.com")
		member.Organization.ID = storetest.SFID15
		for name, index := range map[string]func(context.Context, *model.CommitteeMember) (string, error){
			"committee": s.IndexMemberByCommittee, "organization": s.IndexMemberByOrganization,
			"email": s.IndexMemberByEmail, "username": s.IndexMemberByUsername,
		} {
			key, err := index(ctx, member)
			require.NoError(t, err, name)
			require.NotEmpty(t, key, name)

			real := client.kvStore[constants.KVBucketNameCommitteeMembers]
			client.kvStore[constants.KVBucketNameCommitteeMembers] = &failingCreateKV{KeyValue: real, key: key, err: inflight}
			again, err := index(ctx, member)
			client.kvStore[constants.KVBucketNameCommitteeMembers] = real
			require.NoError(t, err, name)
			assert.Equal(t, key, again, name)
		}
	})

	t.Run("a member update that loses the swap is a conflict", func(t *testing.T) {
		assert.IsType(t, errs.Conflict{}, mapMemberUpdateError(inflight))

		// The same member stored by another writer must not make the lost swap look like it landed.
		client := newKVClient(t)
		s := NewStorage(client)
		require.NoError(t, s.CreateMember(ctx, newConflictTestMember("m-1", "first.last@example.com")))
		member, revision, err := s.GetMember(ctx, "m-1")
		require.NoError(t, err)
		real := client.kvStore[constants.KVBucketNameCommitteeMembers]
		client.kvStore[constants.KVBucketNameCommitteeMembers] = &failingUpdateKV{KeyValue: real, err: inflight}
		_, err = s.UpdateMember(ctx, member, revision)
		requireOuterConflict(t, err)
	})

	t.Run("a lost swap on a counter update is a conflict", func(t *testing.T) {
		client := newKVClient(t)
		s := NewStorage(client)
		require.NoError(t, s.Create(ctx, storetest.NewCommittee("uid-1", "project-1", "Committee One")))
		real := client.kvStore[constants.KVBucketNameCommittees]
		client.kvStore[constants.KVBucketNameCommittees] = &failingUpdateKV{KeyValue: real, err: inflight}
		_, _, err := s.RecountTotalMembers(ctx, "uid-1")
		requireOuterConflict(t, err)
	})
}

func TestContract_Links(t *testing.T) {
	storetest.RunLinkContract(t, storetest.Backend{Name: "kv"}, func(t *testing.T) storetest.LinkStore {
		return NewStorageBackend(newKVClient(t))
	})
}

func TestContract_LinkFolders(t *testing.T) {
	storetest.RunFolderContract(t, storetest.Backend{Name: "kv"}, func(t *testing.T) storetest.LinkStore {
		return NewStorageBackend(newKVClient(t))
	})
}

// kvDocumentStore is the KV document metadata store as the contract suite sees it: the create, get,
// name check and delete of the document storage, and the audit-sync update and list of the storage.
type kvDocumentStore struct {
	port.CommitteeDocumentReaderWriter
	sync port.DocumentAuditSyncStorage
}

func (d kvDocumentStore) UpdateDocumentMetadata(ctx context.Context, doc *model.CommitteeDocument, revision uint64) error {
	return d.sync.UpdateDocumentMetadata(ctx, doc, revision)
}

func (d kvDocumentStore) ListAllDocuments(ctx context.Context, committeeUID string) ([]*model.CommitteeDocument, error) {
	return d.sync.ListAllDocuments(ctx, committeeUID)
}

func TestContract_Documents(t *testing.T) {
	storetest.RunDocumentContract(t, storetest.Backend{Name: "kv"}, func(t *testing.T) storetest.DocumentStore {
		client := newKVClient(t)
		return kvDocumentStore{CommitteeDocumentReaderWriter: NewDocumentStorage(client), sync: NewStorageBackend(client)}
	})
}

func TestContract_Briefs(t *testing.T) {
	storetest.RunBriefContract(t, storetest.Backend{Name: "kv"}, func(t *testing.T) storetest.BriefStore {
		return NewStorageBackend(newKVClient(t))
	})
}
