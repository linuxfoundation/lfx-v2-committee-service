// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package nats

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/linuxfoundation/lfx-v2-committee-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-committee-service/internal/domain/port"
	"github.com/linuxfoundation/lfx-v2-committee-service/internal/infrastructure/copybudget"
	"github.com/linuxfoundation/lfx-v2-committee-service/pkg/constants"
	errs "github.com/linuxfoundation/lfx-v2-committee-service/pkg/errors"
	"github.com/linuxfoundation/lfx-v2-committee-service/pkg/log"
	"github.com/linuxfoundation/lfx-v2-committee-service/pkg/utils"

	"github.com/nats-io/nats.go/jetstream"
	"golang.org/x/sync/errgroup"
)

type storage struct {
	client *NATSClient
}

// committeeLookupKeys returns the project+name uniqueness lookup key and, when the committee has an
// SSO group name, the SSO group uniqueness lookup key.
func committeeLookupKeys(ctx context.Context, committee *model.Committee) (nameKey, ssoKey string) {
	nameKey = fmt.Sprintf(constants.KVLookupPrefix, committee.BuildIndexKey(ctx))
	if committee.SSOGroupName != "" {
		ssoKey = fmt.Sprintf(constants.KVLookupSSOGroupNamePrefix, committee.SSOGroupName)
	}
	return nameKey, ssoKey
}

// committeeRollbackTimeout bounds how long committee lock cleanup may take once detached from the request.
const committeeRollbackTimeout = 5 * time.Second

// minRecoveryTimeout is the least a rollback or cleanup is given when the write it follows was made as the copy of a
// composite store (see copybudget) whose deadline has all but passed: enough to read the record and release the locks,
// so a stalled KV does not leave locks reserved, and little enough that a copy still ends soon after its deadline.
const minRecoveryTimeout = 2 * time.Second

// detachedCtx returns a context that survives cancellation of the request, bounded by
// committeeRollbackTimeout. The write errors that trigger a rollback are often caused by the request
// context itself (a client disconnect or an expired deadline), and the rollback must still be able to
// read the record and release the locks.
//
// When the write is the copy to KV that a composite store makes after PostgreSQL decided the request (dual-pg mode), the
// recovery does not get a fresh committeeRollbackTimeout on top of the deadline the copy has run out of, which would make
// the request wait for it: it gets what is left of the copy's deadline, but at least minRecoveryTimeout. A write that is not
// such a copy, which is every write in kv mode, never carries a deadline and is bounded as before.
func detachedCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	return recoveryCtx(ctx, committeeRollbackTimeout)
}

// recoveryCtx is the context of a rollback or cleanup, detached from the request's cancellation and bounded by usual, or by
// what is left of the copy's deadline where the write is a copy (see copybudget.Recovery). The lookup-key helpers use it too,
// so none of them gives a stalled copy another full timeout, and one recovery that calls another shares one deadline.
func recoveryCtx(ctx context.Context, usual time.Duration) (context.Context, context.CancelFunc) {
	ctx, timeout := copybudget.Recovery(ctx, usual, minRecoveryTimeout)
	return context.WithTimeout(context.WithoutCancel(ctx), timeout)
}

// recordState is what a follow-up read says about a write that returned an error.
type recordState int

const (
	// recordAbsent means the key is confirmed absent: the write did not happen.
	recordAbsent recordState = iota
	// recordMatches means the stored value equals what was written: the write landed despite the error.
	recordMatches
	// recordDiffers means the key holds something else: the write did not land.
	recordDiffers
	// recordUnreadable means the key could not be read, so the outcome is unknown.
	recordUnreadable
)

// readRecordState reports whether a write of want to key landed, by reading it back. The entry that
// was read is returned when the key is present (recordMatches or recordDiffers).
func readRecordState(ctx context.Context, kv jetstream.KeyValue, key string, want []byte) (recordState, jetstream.KeyValueEntry) {
	entry, err := kv.Get(ctx, key)
	switch {
	case errors.Is(err, jetstream.ErrKeyNotFound):
		return recordAbsent, nil
	case err != nil:
		return recordUnreadable, nil
	case bytes.Equal(entry.Value(), want):
		return recordMatches, entry
	default:
		return recordDiffers, entry
	}
}

// committeeLocksInUse returns the lookup keys the committee stored in entry currently holds, which
// must never be released by a request that lost a race with the update that stored it. The second
// result is false when the entry cannot be decoded, in which case the caller must keep everything.
func committeeLocksInUse(ctx context.Context, entry jetstream.KeyValueEntry) (map[string]struct{}, bool) {
	stored := &model.CommitteeBase{}
	if err := json.Unmarshal(entry.Value(), stored); err != nil {
		return nil, false
	}
	nameKey, ssoKey := committeeLookupKeys(ctx, &model.Committee{CommitteeBase: *stored})
	inUse := map[string]struct{}{nameKey: {}}
	if ssoKey != "" {
		inUse[ssoKey] = struct{}{}
	}
	return inUse, true
}

// holdsKey reports whether key is one of the held lookup keys.
func holdsKey(held map[string]struct{}, key string) bool {
	_, ok := held[key]
	return ok
}

// withoutKeys returns keys without the ones in skip.
func withoutKeys(keys []string, skip map[string]struct{}) []string {
	var kept []string
	for _, key := range keys {
		if _, held := skip[key]; !held {
			kept = append(kept, key)
		}
	}
	return kept
}

// reserveCommitteeLocks reserves the project+name lock and, when ssoKey is not empty, the SSO group
// lock, owned by committeeUID. A key that is already taken by another committee returns errs.Conflict
// (the SSO one wraps errs.ErrSSOGroupNameTaken). A key already owned by committeeUID, which can be left
// over from earlier data, counts as held and is not returned, so a failed operation never releases it.
// The keys newly reserved by this call are returned so the caller can release them; on error nothing
// stays reserved.
func (s *storage) reserveCommitteeLocks(ctx context.Context, committeeUID, nameKey, ssoKey string) ([]string, error) {
	var reserved []string
	if nameKey != "" {
		newlyReserved, errUnique := s.reserveCommitteeLock(ctx, committeeUID, nameKey)
		if errUnique != nil {
			if isJetStreamCASConflict(errUnique) {
				return nil, errs.NewConflict("committee with the same name for the project already exists")
			}
			return nil, errs.NewUnexpected("failed to create unique key for committee", errUnique)
		}
		if newlyReserved {
			reserved = append(reserved, nameKey)
		}
	}

	if ssoKey != "" {
		newlyReserved, errSSO := s.reserveCommitteeLock(ctx, committeeUID, ssoKey)
		if errSSO != nil {
			// A concurrent update of the same committee may have reused the name lock reserved above
			// and committed; releaseStaleCommitteeLocks leaves keys the stored committee uses alone.
			s.releaseStaleCommitteeLocks(ctx, committeeUID, reserved)
			if isJetStreamCASConflict(errSSO) {
				return nil, errs.NewConflict("committee with the same SSO group name already exists", errs.ErrSSOGroupNameTaken)
			}
			return nil, errs.NewUnexpected("failed to create unique key for SSO group name", errSSO)
		}
		if newlyReserved {
			reserved = append(reserved, ssoKey)
		}
	}

	return reserved, nil
}

// reserveCommitteeLock creates one lock owned by committeeUID. It returns (true, nil) when the key was
// newly reserved, (false, nil) when it already belongs to committeeUID, and the create
// error, a compare-and-swap conflict (see isJetStreamCASConflict), when another committee owns it.
func (s *storage) reserveCommitteeLock(ctx context.Context, committeeUID, key string) (bool, error) {
	return reserveOwnedKey(ctx, s.client.kvStore[constants.KVBucketNameCommittees], committeeUID, key)
}

// reserveOwnedKey creates key with ownerUID as its value. It returns (true, nil) when the key was newly
// reserved, (false, nil) when it already belongs to ownerUID, and the create
// error, a compare-and-swap conflict (see isJetStreamCASConflict), when someone else owns it.
func reserveOwnedKey(ctx context.Context, kv jetstream.KeyValue, ownerUID, key string) (bool, error) {
	_, errCreate := kv.Create(ctx, key, []byte(ownerUID))
	if errCreate == nil {
		return true, nil
	}
	if !isJetStreamCASConflict(errCreate) {
		return false, errCreate
	}
	if entry, errGet := kv.Get(ctx, key); errGet == nil && string(entry.Value()) == ownerUID {
		return false, nil
	}
	return false, errCreate
}

// releaseCommitteeLocks purges lookup keys owned by committeeUID. See releaseOwnedKeys.
func (s *storage) releaseCommitteeLocks(ctx context.Context, committeeUID string, keys ...string) {
	releaseOwnedKeys(ctx, s.client.kvStore[constants.KVBucketNameCommittees], committeeUID, keys, "committee")
}

// releaseOwnedKeys purges the keys whose value is ownerUID. A key owned by someone else is left alone:
// lookup keys are derived from a record, and earlier data can hold a key that now belongs to a different
// record. It is best-effort and runs on a context detached from the request: a key that cannot be
// removed is logged at critical priority because it keeps a name or address locked against reuse. kind
// names what the keys belong to ("committee" or "member") in the logs.
func releaseOwnedKeys(ctx context.Context, kv jetstream.KeyValue, ownerUID string, keys []string, kind string) {
	if len(keys) == 0 {
		return
	}
	ctx, cancel := detachedCtx(ctx)
	defer cancel()

	for _, key := range keys {
		entry, errGet := kv.Get(ctx, key)
		if errors.Is(errGet, jetstream.ErrKeyNotFound) {
			continue
		}
		if errGet != nil {
			slog.ErrorContext(ctx, "failed to read lookup key before releasing it; it stays locked until it is removed",
				"error", errGet,
				"key", key,
				"owner_kind", kind,
				"owner_uid", ownerUID,
				log.PriorityCritical(),
			)
			continue
		}
		if string(entry.Value()) != ownerUID {
			slog.WarnContext(ctx, "lookup key belongs to another record; not releasing it",
				"key", key,
				"owner_kind", kind,
				"owner_uid", ownerUID,
			)
			continue
		}
		if errPurge := kv.Purge(ctx, key, jetstream.LastRevision(entry.Revision())); errPurge != nil && !errors.Is(errPurge, jetstream.ErrKeyNotFound) {
			slog.ErrorContext(ctx, "failed to release lookup key; it stays locked until it is removed",
				"error", errPurge,
				"key", key,
				"owner_kind", kind,
				"owner_uid", ownerUID,
				log.PriorityCritical(),
			)
		}
	}
}

// Create persists a new committee and its optional settings in the NATS JetStream KV store.
//
// It first reserves the project+name lookup key and, when the committee has an SSO group name, the SSO
// group lookup key, returning errs.Conflict for a duplicate (the SSO conflict wraps
// errs.ErrSSOGroupNameTaken). If writing the committee fails afterwards, a read-back decides what
// happened: when the write is confirmed not to have landed the reservations are released, when it did
// land despite the error the create continues as a success, and when the state cannot be read the
// reservations are kept so a duplicate cannot be created.
func (s *storage) Create(ctx context.Context, committee *model.Committee) error {

	if committee == nil {
		return errs.NewValidation("committee cannot be nil")
	}

	committeeBaseBytes, errMarshal := json.Marshal(committee.CommitteeBase)
	if errMarshal != nil {
		return errs.NewUnexpected("failed to marshal committee base", errMarshal)
	}

	var settingsBytes []byte
	if committee.CommitteeSettings != nil {
		committee.CommitteeSettings.UID = committee.CommitteeBase.UID
		var errMarshalSettings error
		settingsBytes, errMarshalSettings = json.Marshal(committee.CommitteeSettings)
		if errMarshalSettings != nil {
			return errs.NewUnexpected("failed to marshal committee settings", errMarshalSettings)
		}
	}

	uid := committee.CommitteeBase.UID
	nameKey, ssoKey := committeeLookupKeys(ctx, committee)
	reserved, errReserve := s.reserveCommitteeLocks(ctx, uid, nameKey, ssoKey)
	if errReserve != nil {
		return errReserve
	}

	committeesKV := s.client.kvStore[constants.KVBucketNameCommittees]
	// baseChanged is set when the committee was stored and then changed by another writer before this
	// create could confirm it. Its revision is then not this create's, so it must never be rolled back.
	baseChanged := false
	baseRev, errCreate := committeesKV.Create(ctx, uid, committeeBaseBytes)
	if errCreate != nil {
		rctx, cancel := detachedCtx(ctx)
		defer cancel()
		state, stored := readRecordState(rctx, committeesKV, uid, committeeBaseBytes)
		switch state {
		case recordMatches:
			// The write landed; take the revision it was stored at from the read-back.
			baseRev = stored.Revision()
			slog.WarnContext(ctx, "committee create reported an error but the committee was stored; continuing",
				"error", errCreate,
				"committee_uid", uid,
			)
		case recordDiffers:
			// The committee was stored and then changed by another writer before the read-back, so
			// the stored bytes differ from what was written. If it still carries this create's lookup
			// keys the create landed and continues; otherwise whatever is stored under the UID is not
			// this create's committee and the reservations are released.
			if inUse, decoded := committeeLocksInUse(rctx, stored); decoded && holdsKey(inUse, nameKey) {
				baseRev = stored.Revision()
				baseChanged = true
				slog.WarnContext(ctx, "committee create reported an error but the committee was stored and changed; continuing",
					"error", errCreate,
					"committee_uid", uid,
				)
				break
			}
			s.releaseStaleCommitteeLocks(rctx, uid, reserved)
			return errs.NewUnexpected("failed to create committee", errCreate)
		case recordAbsent:
			s.releaseCommitteeLocks(rctx, uid, reserved...)
			return errs.NewUnexpected("failed to create committee", errCreate)
		default:
			return errs.NewUnexpected("failed to create committee", errCreate)
		}
	}

	slog.DebugContext(ctx, "created committee in NATS storage",
		"committee_uid", uid,
		"revision", baseRev,
	)

	// Create settings if they exist
	if settingsBytes != nil {
		settingsKV := s.client.kvStore[constants.KVBucketNameCommitteeSettings]
		rev, errCreate := settingsKV.Create(ctx, uid, settingsBytes)
		if errCreate != nil {
			rctx, cancel := detachedCtx(ctx)
			defer cancel()
			settingsState, _ := readRecordState(rctx, settingsKV, uid, settingsBytes)
			switch settingsState {
			case recordMatches:
				slog.WarnContext(ctx, "committee settings create reported an error but the settings were stored; continuing",
					"error", errCreate,
					"committee_uid", uid,
				)
				return nil
			case recordAbsent:
				if baseChanged {
					// Another writer changed the committee after this create stored it, so it is no
					// longer this create's to remove. Keep it and its lookup keys.
					slog.ErrorContext(ctx, "committee settings creation failed but the committee was changed by another writer; keeping it and its lookup keys",
						"error", errCreate,
						"committee_uid", uid,
						log.PriorityCritical(),
					)
					break
				}
				// Remove the committee written above so a failed create does not leave a committee
				// without settings, and release its locks only once it is gone. The delete is
				// conditional on the revision this create wrote, so a committee that something
				// else has since updated is kept.
				if errDelete := committeesKV.Delete(rctx, uid, jetstream.LastRevision(baseRev)); errDelete != nil && !errors.Is(errDelete, jetstream.ErrKeyNotFound) {
					slog.ErrorContext(ctx, "failed to remove committee after settings creation failed; keeping it and its lookup keys",
						"error", errDelete,
						"committee_uid", uid,
						log.PriorityCritical(),
					)
				} else {
					s.releaseCommitteeLocks(rctx, uid, reserved...)
				}
			}
			return errs.NewUnexpected("failed to create committee settings", errCreate)
		}

		slog.DebugContext(ctx, "created committee settings in NATS storage",
			"committee_uid", uid,
			"revision", rev,
		)
	}

	return nil
}

// FindUIDByProjectAndName looks up the UID of a live committee within a project by name,
// reading the same project+name uniqueness index key that Create reserves on committee
// creation and Delete releases on committee deletion. Returns errs.NotFound when
// no live committee matches (including a committee that has since been deleted).
//
// Index cleanup on delete/rename is best-effort (releaseCommitteeLocks logs failures and
// continues rather than aborting), so the index key alone is not sufficient evidence that
// a live committee exists: it may point at a UID that was deleted, or whose project/name
// has since changed. The primary record is resolved and re-verified against the requested
// project/name before reporting a hit, mirroring the stale-index defense already applied
// in ListMembersByEmail.
func (s *storage) FindUIDByProjectAndName(ctx context.Context, projectUID, name string) (string, error) {

	committee := &model.Committee{CommitteeBase: model.CommitteeBase{ProjectUID: projectUID, Name: name}}
	nameIndexKey := fmt.Sprintf(constants.KVLookupPrefix, committee.BuildIndexKey(ctx))

	entry, errGet := s.client.kvStore[constants.KVBucketNameCommittees].Get(ctx, nameIndexKey)
	if errGet != nil {
		if errors.Is(errGet, jetstream.ErrKeyNotFound) {
			return "", errs.NewNotFound("committee not found for project and name")
		}
		return "", errs.NewUnexpected("failed to get committee name index", errGet)
	}

	uid := string(entry.Value())

	base, _, errBase := s.GetBase(ctx, uid)
	if errBase != nil {
		var nf errs.NotFound
		if errors.As(errBase, &nf) {
			// Stale index key: the committee it points to was deleted and the
			// secondary index cleanup either lagged or failed.
			return "", errs.NewNotFound("committee not found for project and name")
		}
		return "", errs.NewUnexpected("failed to resolve committee for name index", errBase)
	}

	if base.ProjectUID != projectUID || base.Name != name {
		// Stale index key: the committee was renamed or reparented and the old
		// index entry either lagged or failed to be cleaned up.
		return "", errs.NewNotFound("committee not found for project and name")
	}

	return uid, nil
}

// get retrieves a model from the NATS KV store by bucket and UID.
// It unmarshals the data into the provided model and returns the revision.
// If the UID is empty, it returns a validation error.
// It can be used for any that has the similar need for fetching data by UID.
func (s *storage) get(ctx context.Context, bucket, uid string, model any, onlyRevision bool) (uint64, error) {

	if uid == "" {
		return 0, errs.NewValidation("committee UID cannot be empty")
	}

	data, errGet := s.client.kvStore[bucket].Get(ctx, uid)
	if errGet != nil {
		return 0, errGet
	}
	if bucket == constants.KVBucketNameCommitteeMembers {
		visible, err := memberCreateVisible(data.Value())
		if err == nil && !visible {
			return 0, jetstream.ErrKeyNotFound
		}
		// Keep legacy revision-only access to corrupt records for repair/deletion.
		if err != nil && !onlyRevision {
			return 0, err
		}
	}

	if !onlyRevision {
		errUnmarshal := json.Unmarshal(data.Value(), &model)
		if errUnmarshal != nil {
			return 0, errUnmarshal
		}
	}

	return data.Revision(), nil

}

// readError is the error of a failed read by uid. The validation error that get returns for an empty
// uid is passed on as it is, because the HTTP layer maps the outer error type and an internal error
// wrapping it would be a 500, not a 400; anything else is an internal error.
func readError(message string, err error) error {
	var validation errs.Validation
	if errors.As(err, &validation) {
		return validation
	}
	return errs.NewUnexpected(message, err)
}

// writeError is the error of a failed write guarded by a revision. A lost compare-and-swap (JetStream's
// "wrong last sequence") is a conflict, a 409, as the PostgreSQL store reports it. JetStream reports the
// same error when the key does not exist, so a re-read tells the two apart: an absent key is not found,
// a 404, as PostgreSQL reports it. The conflict carries no cause, so no NATS error text reaches a client.
// Anything else, including a re-read that fails, is an internal error.
func writeError(ctx context.Context, kv jetstream.KeyValue, key, notFound, conflict, message string, err error) error {
	if !isJetStreamCASConflict(err) {
		return errs.NewUnexpected(message, err)
	}
	rctx, cancel := detachedCtx(ctx)
	defer cancel()
	_, errGet := kv.Get(rctx, key)
	switch {
	case errors.Is(errGet, jetstream.ErrKeyNotFound):
		return errs.NewNotFound(notFound)
	case errGet != nil:
		// The re-read failed, so whether the record exists is not known: not a conflict.
		return errs.NewUnexpected(message, err)
	}
	return errs.NewConflict(conflict)
}

// GetBase retrieves a committee's base data and its current revision from the KV store by UID.
func (s *storage) GetBase(ctx context.Context, uid string) (*model.CommitteeBase, uint64, error) {

	committee := &model.CommitteeBase{}

	rev, errGet := s.get(ctx, constants.KVBucketNameCommittees, uid, committee, false)
	if errGet != nil {
		if errors.Is(errGet, jetstream.ErrKeyNotFound) {
			return nil, 0, errs.NewNotFound("committee not found", fmt.Errorf("committee UID: %s", uid))
		}
		return nil, 0, readError("failed to get committee", errGet)
	}

	return committee, rev, nil
}

// ListAllUIDs returns all active committee UIDs from the KV store, excluding secondary index keys.
func (s *storage) ListAllUIDs(ctx context.Context) ([]string, error) {
	keys, err := s.client.kvStore[constants.KVBucketNameCommittees].ListKeys(ctx)
	if err != nil {
		return nil, errs.NewUnexpected("failed to list keys from committees bucket", err)
	}

	var uids []string
	for key := range keys.Keys() {
		if strings.HasPrefix(key, "lookup/") || strings.HasPrefix(key, constants.KVSlugPrefix) {
			continue
		}
		uids = append(uids, key)
	}

	return uids, nil
}

// GetSettings retrieves a committee's settings and its current revision from the KV store by committee UID.
func (s *storage) GetSettings(ctx context.Context, uid string) (*model.CommitteeSettings, uint64, error) {

	settings := &model.CommitteeSettings{}

	rev, errGet := s.get(ctx, constants.KVBucketNameCommitteeSettings, uid, settings, false)
	if errGet != nil {
		if errors.Is(errGet, jetstream.ErrKeyNotFound) {
			return nil, 0, errs.NewNotFound("committee settings not found", fmt.Errorf("committee UID: %s", uid))
		}
		return nil, 0, readError("failed to get committee settings", errGet)
	}

	return settings, rev, nil
}

// UpdateBase updates a committee's base data in the KV store using optimistic locking via the provided revision.
//
// When the project, name or SSO group name changed it first reserves the new lookup keys (returning
// errs.Conflict for a duplicate, with the SSO conflict wrapping errs.ErrSSOGroupNameTaken), then writes
// the committee, then releases the lookup keys the committee no longer uses. If the write fails, a
// read-back decides what happened: when it is confirmed not to have landed the new keys are released,
// when it did land despite the error the update continues as a success, and when the state cannot be
// read the new keys are kept so a duplicate cannot be created.
func (s *storage) UpdateBase(ctx context.Context, committee *model.Committee, revision uint64) error {

	uid := committee.CommitteeBase.UID

	// Marshal the committee base data
	committeeBaseBytes, errMarshal := json.Marshal(committee.CommitteeBase)
	if errMarshal != nil {
		return errs.NewUnexpected("failed to marshal committee base", errMarshal)
	}

	committeesKV := s.client.kvStore[constants.KVBucketNameCommittees]

	// The stored record tells us which lookup keys the committee holds today.
	existing := &model.CommitteeBase{}
	if _, errGet := s.get(ctx, constants.KVBucketNameCommittees, uid, existing, false); errGet != nil {
		if errors.Is(errGet, jetstream.ErrKeyNotFound) {
			return errs.NewNotFound("committee not found", fmt.Errorf("committee UID: %s", uid))
		}
		return readError("failed to get committee", errGet)
	}
	oldNameKey, oldSSOKey := committeeLookupKeys(ctx, &model.Committee{CommitteeBase: *existing})
	newNameKey, newSSOKey := committeeLookupKeys(ctx, committee)

	reserveName, reserveSSO := "", ""
	if newNameKey != oldNameKey {
		reserveName = newNameKey
	}
	if newSSOKey != "" && newSSOKey != oldSSOKey {
		reserveSSO = newSSOKey
	}
	reserved, errReserve := s.reserveCommitteeLocks(ctx, uid, reserveName, reserveSSO)
	if errReserve != nil {
		return errReserve
	}

	// The lookup keys this update moves the committee away from. The old SSO group name is stale
	// whenever it changed, including when it was cleared.
	var stale []string
	if newNameKey != oldNameKey {
		stale = append(stale, oldNameKey)
	}
	if oldSSOKey != "" && oldSSOKey != newSSOKey {
		stale = append(stale, oldSSOKey)
	}

	// Update the committee base using optimistic locking (revision check)
	newRevision, errUpdate := committeesKV.Update(ctx, uid, committeeBaseBytes, revision)
	if errUpdate != nil {
		rctx, cancel := detachedCtx(ctx)
		defer cancel()
		state, stored := readRecordState(rctx, committeesKV, uid, committeeBaseBytes)
		switch state {
		case recordMatches:
			slog.WarnContext(ctx, "committee update reported an error but the committee was updated; continuing",
				"error", errUpdate,
				"committee_uid", uid,
			)
		case recordUnreadable:
			return errs.NewUnexpected("failed to update committee base", errUpdate)
		default:
			toRelease := reserved
			if state == recordDiffers {
				// Another update stored a different version. Locks that version still uses, such as a
				// name both updates asked for, belong to the committee as it is stored now.
				inUse, decoded := committeeLocksInUse(rctx, stored)
				if !decoded {
					return errs.NewUnexpected("failed to update committee base", errUpdate)
				}
				toRelease = withoutKeys(reserved, inUse)
			}
			s.releaseCommitteeLocks(rctx, uid, toRelease...)
			if state == recordDiffers {
				// The stored version may already carry this update's rename (an ambiguous write that
				// landed and was then changed by another writer). The old keys are released unless the
				// stored committee still uses them, which releaseStaleCommitteeLocks re-checks.
				s.releaseStaleCommitteeLocks(ctx, uid, stale)
			}
			if errors.Is(errUpdate, jetstream.ErrKeyNotFound) {
				return errs.NewNotFound("committee not found", fmt.Errorf("committee UID: %s", uid))
			}
			return writeError(ctx, committeesKV, uid, "committee not found", "committee has been modified by another process", "failed to update committee base", errUpdate)
		}
	}

	// Release the lookup keys the committee no longer uses. Best-effort: the update already succeeded.
	s.releaseStaleCommitteeLocks(ctx, uid, stale)

	slog.DebugContext(ctx, "updated committee base in NATS storage",
		"committee_uid", uid,
		"old_revision", revision,
		"new_revision", newRevision,
	)

	return nil
}

// UpdateHasMailingList implements CommitteeBaseWriter.
func (s *storage) UpdateHasMailingList(ctx context.Context, uid string, hasMailingList bool) (*model.CommitteeBase, bool, error) {
	committee := &model.CommitteeBase{}
	rev, err := s.get(ctx, constants.KVBucketNameCommittees, uid, committee, false)
	if err != nil {
		if errors.Is(err, jetstream.ErrKeyNotFound) {
			return nil, false, errs.NewNotFound("committee not found", fmt.Errorf("committee UID: %s", uid))
		}
		return nil, false, readError("failed to get committee", err)
	}

	if committee.HasMailingList == hasMailingList {
		return nil, false, nil
	}

	committee.HasMailingList = hasMailingList
	committee.UpdatedAt = time.Now()

	data, err := json.Marshal(committee)
	if err != nil {
		return nil, false, errs.NewUnexpected("failed to marshal committee", err)
	}

	newRevision, err := s.client.kvStore[constants.KVBucketNameCommittees].Update(ctx, uid, data, rev)
	if err != nil {
		if errors.Is(err, jetstream.ErrKeyNotFound) {
			return nil, false, errs.NewNotFound("committee not found", fmt.Errorf("committee UID: %s", uid))
		}
		return nil, false, writeError(ctx, s.client.kvStore[constants.KVBucketNameCommittees], uid, "committee not found", "committee has been modified by another process", "failed to update committee has_mailing_list flag", err)
	}

	slog.DebugContext(ctx, "updated has_mailing_list in NATS storage",
		"committee_uid", uid,
		"has_mailing_list", hasMailingList,
		"old_revision", rev,
		"new_revision", newRevision,
	)

	return committee, true, nil
}

// recountTotalMembersAttempts bounds the read-count-swap rounds of one RecountTotalMembers call.
const recountTotalMembersAttempts = 5

// RecountTotalMembers implements CommitteeBaseWriter. The KV store has no transaction that covers the
// committee and its members, so the recount converges instead: it reads the committee (and its
// revision) before counting, and swaps on that revision, so a recount that counted earlier loses the
// swap to any recount that wrote in between and counts again. After a write it counts once more and
// returns when the stored counter matches the count.
//
// Once a write has landed, a later failure (the check fails, or the members keep changing) returns the
// written committee and changed=true together with the error: the composite store replicates the
// landed change, and the error makes the caller retry (the member event is redelivered), because the
// landed count may be stale. A committee deleted in between is still not found.
//
// It counts with a strict member scan: a member that cannot be read fails the recount instead of
// being left out of the count, while a member deleted during the scan is skipped.
func (s *storage) RecountTotalMembers(ctx context.Context, uid string) (*model.CommitteeBase, bool, error) {
	kv := s.client.kvStore[constants.KVBucketNameCommittees]
	var written *model.CommitteeBase
	fail := func(err error) (*model.CommitteeBase, bool, error) {
		var notFound errs.NotFound
		if written == nil || errors.As(err, &notFound) {
			return nil, false, err
		}
		slog.WarnContext(ctx, "total_members recount wrote a count but did not confirm it",
			"committee_uid", uid,
			"total_members", written.TotalMembers,
			"error", err,
		)
		return written, true, err
	}
	for attempt := 0; attempt < recountTotalMembersAttempts; attempt++ {
		committee := &model.CommitteeBase{}
		rev, err := s.get(ctx, constants.KVBucketNameCommittees, uid, committee, false)
		if err != nil {
			if errors.Is(err, jetstream.ErrKeyNotFound) {
				return nil, false, errs.NewNotFound("committee not found", fmt.Errorf("committee UID: %s", uid))
			}
			return fail(readError("failed to get committee", err))
		}
		members, err := s.listMembersByCommittee(ctx, uid, true)
		if err != nil {
			return fail(err)
		}
		count := len(members)
		if committee.TotalMembers == count {
			if written != nil {
				return committee, true, nil
			}
			return nil, false, nil
		}

		committee.TotalMembers = count
		committee.UpdatedAt = time.Now()
		data, err := json.Marshal(committee)
		if err != nil {
			return fail(errs.NewUnexpected("failed to marshal committee", err))
		}
		newRevision, err := kv.Update(ctx, uid, data, rev)
		if err != nil {
			if errors.Is(err, jetstream.ErrKeyNotFound) {
				return nil, false, errs.NewNotFound("committee not found", fmt.Errorf("committee UID: %s", uid))
			}
			if isJetStreamCASConflict(err) {
				continue
			}
			return fail(writeError(ctx, kv, uid, "committee not found", "committee has been modified by another process", "failed to update committee total_members counter", err))
		}
		written = committee
		slog.DebugContext(ctx, "recounted total_members in NATS storage",
			"committee_uid", uid,
			"total_members", count,
			"old_revision", rev,
			"new_revision", newRevision,
		)
	}
	return fail(errs.NewConflict("committee total_members recount did not settle; the members are still changing"))
}

// UpdateSetting updates a committee's settings in the KV store using optimistic locking via the provided revision.
func (s *storage) UpdateSetting(ctx context.Context, settings *model.CommitteeSettings, revision uint64) error {

	// Marshal the committee settings data
	settingsBytes, errMarshal := json.Marshal(settings)
	if errMarshal != nil {
		return errs.NewUnexpected("failed to marshal committee settings", errMarshal)
	}

	// Update the committee settings using optimistic locking (revision check)
	newRevision, errUpdate := s.client.kvStore[constants.KVBucketNameCommitteeSettings].Update(ctx, settings.UID, settingsBytes, revision)
	if errUpdate != nil {
		if errors.Is(errUpdate, jetstream.ErrKeyNotFound) {
			return errs.NewNotFound("committee settings not found", fmt.Errorf("committee UID: %s", settings.UID))
		}
		return writeError(ctx, s.client.kvStore[constants.KVBucketNameCommitteeSettings], settings.UID, "committee settings not found", "committee settings have been modified by another process", "failed to update committee settings", errUpdate)
	}

	slog.DebugContext(ctx, "updated committee settings in NATS storage",
		"committee_uid", settings.UID,
		"old_revision", revision,
		"new_revision", newRevision,
	)

	return nil
}

// releaseStaleCommitteeLocks releases the lookup keys an update moved the committee away from, except
// any the committee holds again by now: a later update can rename the committee back to a name this
// one just left. The check re-reads the committee, so the keys are kept when it cannot be read. NATS KV
// has no multi-key transaction, so a rename racing exactly between this read and the release cannot be
// ruled out; closing that window would take a per-committee lock across service instances.
func (s *storage) releaseStaleCommitteeLocks(ctx context.Context, uid string, stale []string) {
	if len(stale) == 0 {
		return
	}
	rctx, cancel := detachedCtx(ctx)
	defer cancel()

	entry, errGet := s.client.kvStore[constants.KVBucketNameCommittees].Get(rctx, uid)
	switch {
	case errors.Is(errGet, jetstream.ErrKeyNotFound):
		// The committee is gone; nothing holds these keys.
	case errGet != nil:
		slog.WarnContext(ctx, "could not read the committee to check stale lookup keys; keeping them",
			"error", errGet,
			"committee_uid", uid,
		)
		return
	default:
		inUse, decoded := committeeLocksInUse(rctx, entry)
		if !decoded {
			return
		}
		stale = withoutKeys(stale, inUse)
	}

	s.releaseCommitteeLocks(rctx, uid, stale...)
}

// Delete removes a committee's base data and associated settings from the KV store and releases the
// committee's project+name and SSO group lookup keys.
// It uses optimistic locking for the base record and silently ignores missing settings. The lookup keys
// are released as soon as the base record is gone, before the settings are removed, so a settings
// failure cannot leave the name locked. Releasing is best-effort: a failure is logged at critical
// priority.
func (s *storage) Delete(ctx context.Context, uid string, revision uint64) error {

	committeesKV := s.client.kvStore[constants.KVBucketNameCommittees]

	// The stored record tells us which lookup keys to release.
	existing := &model.CommitteeBase{}
	if _, errGet := s.get(ctx, constants.KVBucketNameCommittees, uid, existing, false); errGet != nil {
		if errors.Is(errGet, jetstream.ErrKeyNotFound) {
			return errs.NewNotFound("committee not found", fmt.Errorf("committee UID: %s", uid))
		}
		return readError("failed to get committee", errGet)
	}
	nameKey, ssoKey := committeeLookupKeys(ctx, &model.Committee{CommitteeBase: *existing})

	// Delete committee base
	if errDeleteBase := committeesKV.Delete(ctx, uid, jetstream.LastRevision(revision)); errDeleteBase != nil {
		if errors.Is(errDeleteBase, jetstream.ErrKeyNotFound) {
			return errs.NewNotFound("committee not found", fmt.Errorf("committee UID: %s", uid))
		}
		// The delete may have been applied before the error was reported; only a read-back that
		// confirms the committee is gone lets the delete continue.
		rctx, cancel := detachedCtx(ctx)
		defer cancel()
		if _, errGet := committeesKV.Get(rctx, uid); !errors.Is(errGet, jetstream.ErrKeyNotFound) {
			return writeError(ctx, committeesKV, uid, "committee not found", "committee has been modified by another process", "failed to delete committee base", errDeleteBase)
		}
		slog.WarnContext(ctx, "committee delete reported an error but the committee is gone; continuing",
			"error", errDeleteBase,
			"committee_uid", uid,
		)
	}

	locks := []string{nameKey}
	if ssoKey != "" {
		locks = append(locks, ssoKey)
	}
	s.releaseCommitteeLocks(ctx, uid, locks...)

	// Delete committee settings if they exist
	errDeleteSettings := s.client.kvStore[constants.KVBucketNameCommitteeSettings].Delete(ctx, uid)
	if errors.Is(errDeleteSettings, jetstream.ErrKeyNotFound) {
		slog.WarnContext(ctx, "committee settings not found for deletion", "committee_uid", uid)
	} else if errDeleteSettings != nil {
		return errs.NewUnexpected("failed to delete committee settings", errDeleteSettings)
	}

	return nil
}

// ================== CommitteeMemberReader implementation ==================

// GetMember retrieves a committee member by member UID
func (s *storage) GetMember(ctx context.Context, memberUID string) (*model.CommitteeMember, uint64, error) {

	member := &model.CommitteeMember{}

	rev, errGet := s.get(ctx, constants.KVBucketNameCommitteeMembers, memberUID, member, false)
	if errGet != nil {
		if errors.Is(errGet, jetstream.ErrKeyNotFound) {
			return nil, 0, errs.NewNotFound("committee member not found", fmt.Errorf("member UID: %s", memberUID))
		}
		return nil, 0, readError("failed to get committee member", errGet)
	}

	return member, rev, nil
}

// ListMembersByCommittee retrieves all members for a given committee UID using the secondary index.
// It performs a server-side filtered scan of keys matching
// "lookup/committee-members-by-committee/<committeeUID>.*" so only members of the target
// committee are fetched, rather than scanning the entire bucket.
func (s *storage) ListMembersByCommittee(ctx context.Context, committeeUID string) ([]*model.CommitteeMember, error) {
	return s.listMembersByCommittee(ctx, committeeUID, false)
}

// listMembersByCommittee lists the members of a committee. A lenient scan (ListMembersByCommittee)
// logs and skips a member it cannot read; a strict scan, which a count relies on, fails instead, and
// skips only a member deleted during the scan, and fails when ctx ends before the scan finishes.
func (s *storage) listMembersByCommittee(ctx context.Context, committeeUID string, strict bool) ([]*model.CommitteeMember, error) {
	if committeeUID == "" {
		return nil, errs.NewValidation("committee UID cannot be empty")
	}

	slog.DebugContext(ctx, "listing committee members from NATS storage", "committee_uid", committeeUID)

	filter := fmt.Sprintf(constants.KVLookupMembersByCommitteeFilter, committeeUID)
	keys, errKeys := s.client.kvStore[constants.KVBucketNameCommitteeMembers].ListKeysFiltered(ctx, filter)
	if errKeys != nil {
		return nil, errs.NewUnexpected("failed to list member index keys for committee", errKeys)
	}

	// Stop the listing and drain it, so a scan that returns early does not leave the lister's
	// goroutine blocked on a full key channel. Stop ends the underlying watcher, which closes the
	// channel once the goroutine sees it.
	defer func() {
		_ = keys.Stop()
		for range keys.Keys() { //nolint:revive // drain only
		}
	}()

	var members []*model.CommitteeMember

	// Each key is "lookup/committee-members-by-committee/<committeeUID>.<memberUID>".
	// Extract the member UID from the suffix after the last dot.
	for key := range keys.Keys() {
		dotIdx := strings.LastIndex(key, ".")
		if dotIdx < 0 || dotIdx == len(key)-1 {
			slog.WarnContext(ctx, "skipping malformed member index key",
				"key", key,
				"committee_uid", committeeUID,
			)
			continue
		}
		// UIDs are UUIDs (RFC 4122 hex + hyphens only) and never contain dots,
		// so LastIndex is safe as the committee/member separator.
		memberUID := key[dotIdx+1:]

		member := &model.CommitteeMember{}
		_, errGet := s.get(ctx, constants.KVBucketNameCommitteeMembers, memberUID, member, false)
		if errGet != nil {
			if strict && !errors.Is(errGet, jetstream.ErrKeyNotFound) {
				return nil, readError("failed to get committee member", errGet)
			}
			slog.WarnContext(ctx, "failed to get member while listing by committee",
				"member_uid", memberUID,
				"error", errGet,
				"committee_uid", committeeUID,
			)
			continue
		}

		members = append(members, member)
	}
	if err := ctx.Err(); strict && err != nil {
		return nil, errs.NewServiceUnavailable("listing committee members was interrupted", err)
	}

	slog.DebugContext(ctx, "retrieved committee members from NATS storage",
		"committee_uid", committeeUID,
		"member_count", len(members),
	)

	return members, nil
}

// ListAllMembers retrieves every member across all committees via a full bucket scan.
// It is intended only for backfill/repair operations (e.g. the members-by-committee-index
// CLI subcommand) that need to read all members without relying on the secondary index.
func (s *storage) ListAllMembers(ctx context.Context) ([]*model.CommitteeMember, error) {
	slog.DebugContext(ctx, "listing all committee members from NATS storage")

	keys, errKeys := s.client.kvStore[constants.KVBucketNameCommitteeMembers].ListKeys(ctx)
	if errKeys != nil {
		return nil, errs.NewUnexpected("failed to list keys from committee members bucket", errKeys)
	}

	var members []*model.CommitteeMember

	for key := range keys.Keys() {
		// Skip all secondary-index keys.
		if strings.HasPrefix(key, "lookup/") {
			continue
		}

		member := &model.CommitteeMember{}
		_, errGet := s.get(ctx, constants.KVBucketNameCommitteeMembers, key, member, false)
		if errGet != nil {
			slog.WarnContext(ctx, "failed to get member while listing all",
				"key", key,
				"error", errGet,
			)
			continue
		}

		members = append(members, member)
	}

	slog.DebugContext(ctx, "retrieved all committee members from NATS storage",
		"member_count", len(members),
	)

	return members, nil
}

// ListAllInvites retrieves every invite across all committees via a full bucket scan.
// It is intended only for backfill/repair operations (e.g. the reindex-invites CLI subcommand)
// that need to read all invites without relying on a secondary index.
func (s *storage) ListAllInvites(ctx context.Context) ([]*model.CommitteeInvite, error) {
	slog.DebugContext(ctx, "listing all committee invites from NATS storage")

	keys, errKeys := s.client.kvStore[constants.KVBucketNameCommitteeInvites].ListKeys(ctx)
	if errKeys != nil {
		return nil, errs.NewUnexpected("failed to list keys from committee invites bucket", errKeys)
	}

	var invites []*model.CommitteeInvite
	failedReads := 0

	for key := range keys.Keys() {
		// Skip all secondary-index keys.
		if strings.HasPrefix(key, "lookup/") {
			continue
		}

		invite := &model.CommitteeInvite{}
		_, errGet := s.get(ctx, constants.KVBucketNameCommitteeInvites, key, invite, false)
		if errGet != nil {
			slog.WarnContext(ctx, "failed to get invite while listing all",
				"key", key,
				"error", errGet,
			)
			failedReads++
			continue
		}

		invites = append(invites, invite)
	}

	slog.DebugContext(ctx, "retrieved all committee invites from NATS storage",
		"invite_count", len(invites),
		"failed_reads", failedReads,
	)

	if failedReads > 0 {
		return invites, errs.NewUnexpected(
			"failed to load one or more invites while listing all",
			fmt.Errorf("failed_reads=%d", failedReads),
		)
	}
	return invites, nil
}

// EachMember streams every committee member via a full bucket scan, invoking fn per member without
// accumulating the whole set in memory (best-effort backfill/repair). Secondary-index keys are
// skipped; a per-member read error is logged and skipped rather than stopping iteration, and is NOT
// reported back as the returned error — use EachMemberStrict when a partial scan must not be
// mistaken for a complete one. The first error fn returns still stops iteration immediately. A
// canceled ctx IS still surfaced as an error by both EachMember and EachMemberStrict alike (see
// eachMember) — only per-member read failures are best-effort for EachMember, not cancellation.
func (s *storage) EachMember(ctx context.Context, fn func(*model.CommitteeMember) error) error {
	return s.eachMember(ctx, fn, false)
}

// EachMemberStrict is EachMember, but returns an aggregated error when any per-member read failed
// (see eachMember).
func (s *storage) EachMemberStrict(ctx context.Context, fn func(*model.CommitteeMember) error) error {
	return s.eachMember(ctx, fn, true)
}

// EachCommitteeMemberStrict streams the members of one committee through the by-committee secondary
// index, the keys ListMembersByCommittee reads, and gets each member. It differs from
// ListMembersByCommittee in what it reports: a member that cannot be read, or an index key under the
// committee that does not name a member, is logged, skipped and counted, and the count is returned as
// an aggregated error once the iteration completes, so a repair scoped to one committee cannot report
// success over a member it missed.
//
// A key whose member record is gone is a stale index entry: DeleteMember removes the record before it
// releases the lookup keys, so the entry outlives the record during a concurrent delete, and for good
// when the release fails. That member no longer exists, so, as in ListMembersByCommittee (which skips
// it) and eachMemberWithRevision (which treats a key deleted between listing and reading as gone), it
// is not a failed read: it is logged and skipped. A record whose committee_uid is not committeeUID is
// skipped the same way, since it is not a member of this committee. A member missing from the index
// is not seen; `committee-cli sync members-by-committee-index` backfills the index.
func (s *storage) EachCommitteeMemberStrict(ctx context.Context, committeeUID string, fn func(*model.CommitteeMember) error) error {
	if committeeUID == "" {
		return errs.NewValidation("committee UID cannot be empty")
	}

	filter := fmt.Sprintf(constants.KVLookupMembersByCommitteeFilter, committeeUID)
	keys, errKeys := s.client.kvStore[constants.KVBucketNameCommitteeMembers].ListKeysFiltered(ctx, filter)
	if errKeys != nil {
		return errs.NewUnexpected("failed to list member index keys for committee", errKeys)
	}
	defer func() { _ = keys.Stop() }()

	// Each key is "lookup/committee-members-by-committee/<committeeUID>.<memberUID>".
	prefix := fmt.Sprintf(constants.KVLookupMembersByCommitteePrefix, committeeUID, "")
	failedReads := 0

	for key := range keys.Keys() {
		memberUID, ok := strings.CutPrefix(key, prefix)
		if !ok || memberUID == "" || strings.Contains(memberUID, ".") {
			slog.WarnContext(ctx, "member index key does not name a member of the committee",
				"key", key,
				"committee_uid", committeeUID,
			)
			failedReads++
			continue
		}

		member := &model.CommitteeMember{}
		_, errGet := s.get(ctx, constants.KVBucketNameCommitteeMembers, memberUID, member, false)
		if errors.Is(errGet, jetstream.ErrKeyNotFound) {
			slog.WarnContext(ctx, "skipping stale member index entry: the member no longer exists",
				"member_uid", memberUID,
				"committee_uid", committeeUID,
			)
			continue
		}
		if errGet != nil {
			slog.WarnContext(ctx, "failed to get member while streaming a committee's members",
				"member_uid", memberUID,
				"committee_uid", committeeUID,
				"error", errGet,
			)
			failedReads++
			continue
		}
		if member.CommitteeUID != committeeUID {
			slog.WarnContext(ctx, "skipping stale member index entry: the member belongs to another committee",
				"member_uid", memberUID,
				"committee_uid", committeeUID,
				"member_committee_uid", member.CommitteeUID,
			)
			continue
		}

		if err := fn(member); err != nil {
			return err
		}
	}

	// As in eachMemberWithRevision, a canceled ctx can close Keys() without an error.
	if err := ctx.Err(); err != nil {
		return errs.NewUnexpected("context cancelled while streaming a committee's members", err)
	}

	if failedReads > 0 {
		return errs.NewUnexpected(
			"failed to read one or more members of the committee",
			fmt.Errorf("committee_uid=%s failed_reads=%d", committeeUID, failedReads),
		)
	}
	return nil
}

// eachMember implements the shared bucket-scan loop behind EachMember and EachMemberStrict. A
// per-member read error is always logged and skipped so a single corrupt/concurrently-deleted record
// never aborts the scan, but whether that is also reported back as an aggregated error once the scan
// completes depends on strict: EachMember's existing callers are best-effort backfill/repair commands
// that must keep printing their run stats and exiting 0 on an otherwise-complete scan even if a handful
// of reads failed, while EachMemberStrict lets a caller like "report board-seats" tell a partial scan
// apart from a complete one. The first error fn returns still stops iteration immediately either way.
func (s *storage) eachMember(ctx context.Context, fn func(*model.CommitteeMember) error, strict bool) error {
	return s.eachMemberWithRevision(ctx, func(member *model.CommitteeMember, _ uint64) error { return fn(member) }, strict)
}

// eachMemberWithRevision is eachMember with the revision each member was read at.
func (s *storage) eachMemberWithRevision(ctx context.Context, fn func(*model.CommitteeMember, uint64) error, strict bool) error {
	keys, errKeys := s.client.kvStore[constants.KVBucketNameCommitteeMembers].ListKeys(ctx)
	if errKeys != nil {
		return errs.NewUnexpected("failed to list keys from committee members bucket", errKeys)
	}
	defer func() { _ = keys.Stop() }()

	failedReads := 0

	for key := range keys.Keys() {
		// Skip all secondary-index keys.
		if strings.HasPrefix(key, "lookup/") {
			continue
		}

		member := &model.CommitteeMember{}
		revision, errGet := s.get(ctx, constants.KVBucketNameCommitteeMembers, key, member, false)
		if errors.Is(errGet, jetstream.ErrKeyNotFound) {
			// Deleted between listing and reading: the member is gone, which is not a failed read.
			continue
		}
		if errGet != nil {
			slog.WarnContext(ctx, "failed to get member while streaming all", "key", key, "error", errGet)
			failedReads++
			continue
		}

		if err := fn(member, revision); err != nil {
			return err
		}
	}

	// A canceled ctx can make NATS close Keys() without surfacing an error through KeyLister, which
	// would otherwise let a strict caller mistake a truncated scan for a complete one even though
	// failedReads is still zero (mirrors the ctx.Err() check in ListMembersByOrganization above).
	if err := ctx.Err(); err != nil {
		return errs.NewUnexpected("context cancelled while streaming all members", err)
	}

	if strict && failedReads > 0 {
		return errs.NewUnexpected(
			"failed to read one or more members while streaming all",
			fmt.Errorf("failed_reads=%d", failedReads),
		)
	}
	return nil
}

// GetMemberRevision retrieves the revision number for a committee member
func (s *storage) GetMemberRevision(ctx context.Context, memberUID string) (uint64, error) {
	rev, err := s.get(ctx, constants.KVBucketNameCommitteeMembers, memberUID, &model.CommitteeMember{}, true)
	if err != nil {
		if errors.Is(err, jetstream.ErrKeyNotFound) {
			return 0, errs.NewNotFound("committee member not found", fmt.Errorf("member UID: %s", memberUID))
		}
		// Return validation errors (e.g. empty UID) and other typed errors as-is
		// so callers receive the correct error kind instead of an unexpected wrapper.
		var valErr errs.Validation
		if errors.As(err, &valErr) {
			return 0, err
		}
		return 0, errs.NewUnexpected("failed to get committee member revision", err)
	}
	return rev, nil
}

// ================== CommitteeMemberWriter implementation ==================

// memberLookupKeys are the lookup keys a member record holds in the committee-members bucket: the
// (committee, email) uniqueness lock and the four secondary indexes. A key that does not apply to the
// member (no organization, email, or username) is empty.
type memberLookupKeys struct {
	unique         string
	byCommittee    string
	byOrganization string
	byEmail        string
	byUsername     string
}

// buildMemberLookupKeys returns the lookup keys for member, using the same key formats as the
// IndexMemberBy* backfill methods.
func buildMemberLookupKeys(ctx context.Context, member *model.CommitteeMember) memberLookupKeys {
	keys := memberLookupKeys{unique: fmt.Sprintf(constants.KVLookupMemberPrefix, member.BuildIndexKey(ctx))}
	if member.UID == "" {
		return keys
	}
	if member.CommitteeUID != "" {
		keys.byCommittee = fmt.Sprintf(constants.KVLookupMembersByCommitteePrefix, member.CommitteeUID, member.UID)
	}
	if orgSFID := utils.NormalizeAccountSFID(member.Organization.ID); orgSFID != "" {
		keys.byOrganization = fmt.Sprintf(constants.KVLookupMembersByOrganizationPrefix, orgSFID, member.UID)
	}
	if hash := member.BuildEmailIndexKey(ctx); hash != "" {
		keys.byEmail = fmt.Sprintf(constants.KVLookupMembersByEmailPrefix, hash, member.UID)
	}
	if hash := member.BuildUsernameIndexKey(ctx); hash != "" {
		keys.byUsername = fmt.Sprintf(constants.KVLookupMembersByUsernamePrefix, hash, member.UID)
	}
	return keys
}

// indexes returns the secondary index keys in the order they are written, with what each is called in
// error messages. Keys that do not apply are omitted.
func (k memberLookupKeys) indexes() []memberIndexKey {
	var out []memberIndexKey
	for _, idx := range []memberIndexKey{
		{k.byCommittee, "committee"},
		{k.byOrganization, "organization"},
		{k.byEmail, "email"},
		{k.byUsername, "username"},
	} {
		if idx.key != "" {
			out = append(out, idx)
		}
	}
	return out
}

type memberIndexKey struct {
	key  string
	kind string
}

// held returns every key the member holds, as a set.
func (k memberLookupKeys) held() map[string]struct{} {
	held := map[string]struct{}{k.unique: {}}
	for _, idx := range k.indexes() {
		held[idx.key] = struct{}{}
	}
	return held
}

// memberKeysInUse returns the lookup keys the member stored in entry currently holds. The second result
// is false when the entry cannot be decoded, in which case the caller must keep everything.
func memberKeysInUse(ctx context.Context, entry jetstream.KeyValueEntry) (map[string]struct{}, bool) {
	stored := &model.CommitteeMember{}
	if err := json.Unmarshal(entry.Value(), stored); err != nil {
		return nil, false
	}
	return buildMemberLookupKeys(ctx, stored).held(), true
}

// releaseStaleMemberKeys releases lookup keys a member no longer uses, except any the member holds
// again by now. It re-reads the member, so the keys are kept when it cannot be read. NATS KV has no
// multi-key transaction, so a change racing exactly between that read and the release cannot be ruled
// out.
func (s *storage) releaseStaleMemberKeys(ctx context.Context, memberUID string, stale []string) {
	if len(stale) == 0 {
		return
	}
	rctx, cancel := detachedCtx(ctx)
	defer cancel()

	kv := s.client.kvStore[constants.KVBucketNameCommitteeMembers]
	entry, errGet := kv.Get(rctx, memberUID)
	switch {
	case errors.Is(errGet, jetstream.ErrKeyNotFound):
		// The member is gone; nothing holds these keys.
	case errGet != nil:
		slog.WarnContext(ctx, "could not read the member to check stale lookup keys; keeping them",
			"error", errGet,
			"member_uid", memberUID,
		)
		return
	default:
		inUse, decoded := memberKeysInUse(rctx, entry)
		if !decoded {
			return
		}
		stale = withoutKeys(stale, inUse)
	}

	releaseOwnedKeys(rctx, kv, memberUID, stale, "member")
}

// reserveMemberKeys reserves the given lookup keys for memberUID in order: the uniqueness lock first
// (a duplicate returns errs.Conflict), then the secondary indexes. Keys the member already holds are
// not returned. The keys newly reserved are returned so the caller can release them, including when a
// later key fails: the caller knows whether the member record exists, which decides whether the keys
// reserved so far are still wanted, so nothing is released here. A write that fails without a conflict
// can still have landed (a timeout after the server stored it), so that key is returned too; releasing
// is ownership-checked, so a key that was never written is left alone.
func (s *storage) reserveMemberKeys(ctx context.Context, memberUID, unique string, indexes []memberIndexKey) ([]string, error) {
	kv := s.client.kvStore[constants.KVBucketNameCommitteeMembers]

	var reserved []string
	if unique != "" {
		newlyReserved, errUnique := reserveOwnedKey(ctx, kv, memberUID, unique)
		if errUnique != nil {
			if isJetStreamCASConflict(errUnique) {
				return reserved, errs.NewConflict("member with the same email already exists in the committee")
			}
			return append(reserved, unique), errs.NewUnexpected("failed to create unique key for member", errUnique)
		}
		if newlyReserved {
			reserved = append(reserved, unique)
		}
	}

	for _, idx := range indexes {
		newlyReserved, errIndex := reserveOwnedKey(ctx, kv, memberUID, idx.key)
		if errIndex != nil {
			return append(reserved, idx.key), errs.NewUnexpected("failed to index member by "+idx.kind, errIndex)
		}
		if newlyReserved {
			reserved = append(reserved, idx.key)
		}
	}

	return reserved, nil
}

// CreateMember creates a new committee member.
//
// It first reserves the (committee, email) uniqueness lock, returning errs.Conflict when the email is
// already a member of the committee, then writes the member record, then the secondary indexes (by
// committee, organization, email, and username). If a step fails the member and the keys written by
// this call are removed, so a failed create leaves nothing behind. A write error can be ambiguous (for
// example a timeout after the server stored the record), so a read-back decides: when the record is
// confirmed absent the keys are released, when it landed despite the error the create continues, and
// when its state cannot be read everything is kept so a duplicate cannot be created.
func (s *storage) CreateMember(ctx context.Context, member *model.CommitteeMember) error {

	if member == nil {
		return errs.NewValidation("committee member cannot be nil")
	}
	if member.CommitteeUID == "" || member.UID == "" {
		return errs.NewValidation("committee member CommitteeUID and UID must be non-empty")
	}

	memberBytes, errMarshal := json.Marshal(member)
	if errMarshal != nil {
		return errs.NewUnexpected("failed to marshal committee member", errMarshal)
	}

	kv := s.client.kvStore[constants.KVBucketNameCommitteeMembers]
	keys := buildMemberLookupKeys(ctx, member)

	reserved, errReserve := s.reserveMemberKeys(ctx, member.UID, keys.unique, nil)
	if errReserve != nil {
		releaseOwnedKeys(ctx, kv, member.UID, reserved, "member")
		return errReserve
	}

	// baseChanged is set when the member was stored and then changed by another writer before this
	// create could confirm it. Its revision is then not this create's, so it must never be rolled back.
	baseChanged := false
	baseRev, errCreate := kv.Create(ctx, member.UID, memberBytes)
	if errCreate != nil {
		rctx, cancel := detachedCtx(ctx)
		defer cancel()
		state, stored := readRecordState(rctx, kv, member.UID, memberBytes)
		switch state {
		case recordMatches:
			baseRev = stored.Revision()
			slog.WarnContext(ctx, "member create reported an error but the member was stored; continuing",
				"error", errCreate,
				"member_uid", member.UID,
			)
		case recordDiffers:
			// The stored record is this create's own write, changed by another writer since, only if this
			// call took the uniqueness lock. A lock the uid already held means the stored record predates
			// this create: a second member with the same uid, committee and email is a conflict, not a
			// create that landed.
			if inUse, decoded := memberKeysInUse(rctx, stored); decoded && holdsKey(inUse, keys.unique) && slices.Contains(reserved, keys.unique) {
				baseRev = stored.Revision()
				baseChanged = true
				slog.WarnContext(ctx, "member create reported an error but the member was stored and changed; continuing",
					"error", errCreate,
					"member_uid", member.UID,
				)
				break
			}
			s.releaseStaleMemberKeys(rctx, member.UID, reserved)
			if isJetStreamCASConflict(errCreate) {
				// A different member already holds the uid.
				return errs.NewConflict("committee member already exists")
			}
			return errs.NewUnexpected("failed to create committee member", errCreate)
		case recordAbsent:
			releaseOwnedKeys(rctx, kv, member.UID, reserved, "member")
			return errs.NewUnexpected("failed to create committee member", errCreate)
		default:
			return errs.NewUnexpected("failed to create committee member", errCreate)
		}
	}

	slog.DebugContext(ctx, "created committee member in NATS storage",
		"committee_uid", member.CommitteeUID,
		"member_uid", member.UID,
		"revision", baseRev,
	)

	// Write the secondary indexes. On a failure the member and everything this call wrote is removed
	// again, unless the member was changed by another writer, which is no longer this create's to remove.
	if indexReserved, errIndex := s.reserveMemberKeys(ctx, member.UID, "", keys.indexes()); errIndex != nil {
		if baseChanged {
			slog.ErrorContext(ctx, "member index write failed but the member was changed by another writer; keeping it and its lookup keys",
				"error", errIndex,
				"member_uid", member.UID,
				log.PriorityCritical(),
			)
			return errIndex
		}
		rctx, cancel := detachedCtx(ctx)
		defer cancel()
		if errDelete := kv.Delete(rctx, member.UID, jetstream.LastRevision(baseRev)); errDelete != nil && !errors.Is(errDelete, jetstream.ErrKeyNotFound) {
			slog.ErrorContext(ctx, "failed to remove member after index write failed; keeping it and its lookup keys",
				"error", errDelete,
				"member_uid", member.UID,
				log.PriorityCritical(),
			)
			return errIndex
		}
		releaseOwnedKeys(rctx, kv, member.UID, append(reserved, indexReserved...), "member")
		return errIndex
	}

	return nil
}

// UpdateMember updates an existing committee member.
//
// When the member's email, organization, username, or committee changed it reserves the new lookup keys
// first (a new email that is already a member of the committee returns errs.Conflict), writes the member
// using the revision as an optimistic-concurrency token, then releases the lookup keys the member no
// longer uses. A write error can be ambiguous, so a read-back decides: when the member is confirmed not
// to have been updated the new keys are released, when it was updated despite the error the update
// continues, and when its state cannot be read the new keys are kept so a duplicate cannot be created.
// A revision conflict returns errs.Conflict.
func (s *storage) UpdateMember(ctx context.Context, member *model.CommitteeMember, revision uint64) (*model.CommitteeMember, error) {

	if member == nil {
		return nil, errs.NewValidation("committee member cannot be nil")
	}

	// Marshal the committee member data
	memberBytes, errMarshal := json.Marshal(member)
	if errMarshal != nil {
		return nil, errs.NewUnexpected("failed to marshal committee member", errMarshal)
	}

	kv := s.client.kvStore[constants.KVBucketNameCommitteeMembers]

	// The stored member tells us which lookup keys it holds today.
	existing := &model.CommitteeMember{}
	if _, errGet := s.get(ctx, constants.KVBucketNameCommitteeMembers, member.UID, existing, false); errGet != nil {
		if errors.Is(errGet, jetstream.ErrKeyNotFound) {
			return nil, errs.NewNotFound("committee member not found", fmt.Errorf("member UID: %s", member.UID))
		}
		return nil, readError("failed to get committee member", errGet)
	}
	memberBytes, errMarshal = preserveMemberCreateState(ctx, kv, member.UID, memberBytes)
	if errMarshal != nil {
		if errors.Is(errMarshal, jetstream.ErrKeyNotFound) {
			return nil, errs.NewNotFound("committee member not found")
		}
		return nil, readError("failed to preserve member creation fence", errMarshal)
	}
	oldKeys := buildMemberLookupKeys(ctx, existing)
	newKeys := buildMemberLookupKeys(ctx, member)

	// Reserve what changed, and note what the member stops using.
	var (
		reserveUnique string
		reserveIdx    []memberIndexKey
		stale         []string
	)
	if newKeys.unique != oldKeys.unique {
		reserveUnique = newKeys.unique
		stale = append(stale, oldKeys.unique)
	}
	oldIdx := map[string]string{}
	for _, idx := range oldKeys.indexes() {
		oldIdx[idx.kind] = idx.key
	}
	newIdx := map[string]string{}
	for _, idx := range newKeys.indexes() {
		newIdx[idx.kind] = idx.key
		if oldIdx[idx.kind] != idx.key {
			reserveIdx = append(reserveIdx, idx)
		}
	}
	for kind, key := range oldIdx {
		if newIdx[kind] != key {
			stale = append(stale, key)
		}
	}

	reserved, errReserve := s.reserveMemberKeys(ctx, member.UID, reserveUnique, reserveIdx)
	if errReserve != nil {
		// Release what was reserved before the failure, except keys the stored member uses.
		s.releaseStaleMemberKeys(ctx, member.UID, reserved)
		return nil, errReserve
	}

	// Update the committee member using optimistic locking (revision check).
	// A compare-and-swap conflict (see isJetStreamCASConflict) is returned when the supplied revision does
	// not match the current last-sequence — i.e. a concurrent write won the race. Map it to Conflict so
	// callers can detect and retry with a fresh revision.
	newRevision, errUpdate := kv.Update(ctx, member.UID, memberBytes, revision)
	if errUpdate != nil {
		rctx, cancel := detachedCtx(ctx)
		defer cancel()
		state, stored := readRecordState(rctx, kv, member.UID, memberBytes)
		if state == recordMatches && isJetStreamCASConflict(errUpdate) {
			// The server rejected the revision, so this write did not land even though the stored bytes
			// equal it: another writer stored the same value. Keys that version uses stay with it.
			state = recordDiffers
		}
		if state == recordDiffers {
			if visible, err := memberCreateVisible(stored.Value()); err == nil && !visible {
				state = recordAbsent // A content-free delete fence is also logically absent.
			}
		}
		switch state {
		case recordMatches:
			slog.WarnContext(ctx, "member update reported an error but the member was updated; continuing",
				"error", errUpdate,
				"member_uid", member.UID,
			)
		case recordUnreadable:
			return nil, mapMemberUpdateError(errUpdate)
		default:
			toRelease := reserved
			if state == recordDiffers {
				// Another update stored a different version. Keys that version still uses belong to the
				// member as it is stored now.
				inUse, decoded := memberKeysInUse(rctx, stored)
				if !decoded {
					return nil, mapMemberUpdateError(errUpdate)
				}
				toRelease = withoutKeys(reserved, inUse)
			}
			releaseOwnedKeys(rctx, kv, member.UID, toRelease, "member")
			if state == recordDiffers {
				// The stored version may already carry this update's changes (an ambiguous write that
				// landed and was then changed by another writer), so the old keys are released unless
				// the stored member still uses them.
				s.releaseStaleMemberKeys(ctx, member.UID, stale)
			}
			if state == recordAbsent && isJetStreamCASConflict(errUpdate) {
				// The member was deleted after it was read: JetStream reports the update of a missing key
				// as a lost swap, but it is not found, as in the PostgreSQL store.
				return nil, errs.NewNotFound("committee member not found", fmt.Errorf("member UID: %s", member.UID))
			}
			return nil, mapMemberUpdateError(errUpdate)
		}
	}

	// Re-assert the keys the update moved the member to. Two in-flight updates of the same member to the
	// same new value share one reservation (the second sees the key as already its own), so a failing
	// update can release it before the winning update's write lands.
	s.ensureMemberKeys(ctx, member.UID, reserveUnique, reserveIdx)

	// Release the lookup keys the member no longer uses. Best-effort: the update already succeeded.
	s.releaseStaleMemberKeys(ctx, member.UID, stale)

	slog.DebugContext(ctx, "updated committee member in NATS storage",
		"committee_uid", member.CommitteeUID,
		"member_uid", member.UID,
		"old_revision", revision,
		"new_revision", newRevision,
	)

	return member, nil
}

// ensureMemberKeys re-asserts lookup keys an update just stored the member under. It re-reads the member
// and only restores keys the stored record still uses, so a member that was deleted or moved on to
// another value in the meantime never gets a lock it does not hold. A key that is missing is created
// again (a concurrent request released it), which is logged; a key another member owns now is logged at
// critical priority because the member is stored under it without owning it. It never fails the update,
// which has already been applied.
func (s *storage) ensureMemberKeys(ctx context.Context, memberUID, unique string, indexes []memberIndexKey) {
	keys := make([]string, 0, 1+len(indexes))
	if unique != "" {
		keys = append(keys, unique)
	}
	for _, idx := range indexes {
		keys = append(keys, idx.key)
	}
	if len(keys) == 0 {
		return
	}
	rctx, cancel := detachedCtx(ctx)
	defer cancel()

	kv := s.client.kvStore[constants.KVBucketNameCommitteeMembers]
	entry, errGet := kv.Get(rctx, memberUID)
	if errGet != nil {
		if !errors.Is(errGet, jetstream.ErrKeyNotFound) {
			slog.WarnContext(ctx, "could not read the member to re-assert its lookup keys",
				"error", errGet,
				"member_uid", memberUID,
			)
		}
		return
	}
	inUse, decoded := memberKeysInUse(rctx, entry)
	if !decoded {
		return
	}
	for _, key := range keys {
		if !holdsKey(inUse, key) {
			continue
		}
		restored, err := reserveOwnedKey(rctx, kv, memberUID, key)
		switch {
		case err != nil && isJetStreamCASConflict(err):
			slog.ErrorContext(ctx, "member was stored under a lookup key that another member owns",
				"key", key,
				"member_uid", memberUID,
				log.PriorityCritical(),
			)
		case err != nil:
			slog.WarnContext(ctx, "could not confirm a lookup key after the member update",
				"error", err,
				"key", key,
				"member_uid", memberUID,
			)
		case restored:
			slog.WarnContext(ctx, "restored a lookup key a concurrent request released",
				"key", key,
				"member_uid", memberUID,
			)
		}
	}
}

// mapMemberUpdateError maps a failed member write to the error kind callers handle.
func mapMemberUpdateError(err error) error {
	switch {
	case errors.Is(err, jetstream.ErrKeyNotFound):
		return errs.NewNotFound("committee member not found")
	case isJetStreamCASConflict(err):
		return errs.NewConflict("committee member revision conflict")
	default:
		return errs.NewUnexpected("failed to update committee member", err)
	}
}

// DeleteMember removes a committee member and releases its uniqueness lock and secondary indexes. The
// lookup keys are released as soon as the member record is gone; a failure to release one is logged at
// critical priority and does not fail the delete.
func (s *storage) DeleteMember(ctx context.Context, uid string, revision uint64) error {
	slog.DebugContext(ctx, "deleting committee member from storage",
		"member_uid", uid,
		"revision", revision,
	)

	kv := s.client.kvStore[constants.KVBucketNameCommitteeMembers]

	// The stored member tells us which lookup keys to release. A record that cannot be decoded is still
	// deleted, without releasing keys that cannot be derived from it, so corrupt data can be removed.
	existing := &model.CommitteeMember{}
	keysKnown := true
	if _, errGet := s.get(ctx, constants.KVBucketNameCommitteeMembers, uid, existing, false); errGet != nil {
		var syntaxErr *json.SyntaxError
		var typeErr *json.UnmarshalTypeError
		switch {
		case errors.Is(errGet, jetstream.ErrKeyNotFound):
			slog.WarnContext(ctx, "committee member not found for deletion",
				"member_uid", uid,
				"revision", revision,
			)
			return errs.NewNotFound("committee member not found")
		case errors.As(errGet, &syntaxErr) || errors.As(errGet, &typeErr):
			keysKnown = false
			slog.WarnContext(ctx, "committee member record could not be decoded; deleting it without releasing its lookup keys",
				"error", errGet,
				"member_uid", uid,
			)
		default:
			return readError("failed to get committee member", errGet)
		}
	}
	keys := buildMemberLookupKeys(ctx, existing)

	// Delete the member record with optimistic locking
	if err := deleteMemberRecord(ctx, kv, uid, revision); err != nil {
		if errors.Is(err, jetstream.ErrKeyNotFound) {
			slog.WarnContext(ctx, "committee member not found for deletion",
				"member_uid", uid,
				"revision", revision,
			)
			return errs.NewNotFound("committee member not found")
		}
		// The delete may have been applied before the error was reported; only a read-back that
		// confirms the member is gone lets the delete continue.
		rctx, cancel := detachedCtx(ctx)
		defer cancel()
		if _, errGet := kv.Get(rctx, uid); !errors.Is(errGet, jetstream.ErrKeyNotFound) {
			slog.ErrorContext(ctx, "failed to delete committee member from storage",
				"error", err,
				"member_uid", uid,
				"revision", revision,
			)
			return writeError(ctx, kv, uid, "committee member not found", "committee member revision conflict", "failed to delete committee member", err)
		}
		slog.WarnContext(ctx, "member delete reported an error but the member is gone; continuing",
			"error", err,
			"member_uid", uid,
		)
	}

	if keysKnown {
		held := []string{keys.unique}
		for _, idx := range keys.indexes() {
			held = append(held, idx.key)
		}
		releaseOwnedKeys(ctx, kv, uid, held, "member")
	}

	slog.DebugContext(ctx, "committee member deleted successfully from storage",
		"member_uid", uid,
	)

	return nil
}

// IndexMemberByCommittee writes the secondary index entry
// "lookup/committee-members-by-committee/<committee_uid>.<member_uid>" → <member_uid>
// into the committee-members bucket. This enables ListMembersByCommittee to use a server-side
// filtered scan instead of a full bucket scan.
// Returns the written key (for rollback tracking) and nil on success.
// A compare-and-swap conflict is treated as idempotent — the entry already exists, which is fine.
func (s *storage) IndexMemberByCommittee(ctx context.Context, member *model.CommitteeMember) (string, error) {
	if member == nil {
		return "", errs.NewValidation("committee member cannot be nil")
	}
	if member.CommitteeUID == "" || member.UID == "" {
		return "", errs.NewValidation("committee member CommitteeUID and UID must be non-empty")
	}
	key := fmt.Sprintf(constants.KVLookupMembersByCommitteePrefix, member.CommitteeUID, member.UID)
	if _, err := s.client.kvStore[constants.KVBucketNameCommitteeMembers].Create(ctx, key, []byte(member.UID)); err != nil {
		if isJetStreamCASConflict(err) {
			// Already present — idempotent; treat as success.
			return key, nil
		}
		return key, errs.NewUnexpected("failed to index member by committee", err)
	}
	return key, nil
}

// IndexMemberByOrganization writes the secondary index entry
// "lookup/committee-members-by-organization/<org_sfid>.<member_uid>" → <member_uid> into the
// committee-members bucket, so ListMembersByOrganization (Org Lens, LFXV2-1865) can use a server-side
// filtered scan instead of a full bucket scan. The org SFID is normalized to its 18-char form.
//
// Members without an organization.id are NOT org-affiliated seats, so no index entry is written and an
// empty key is returned (the caller treats that as a no-op). A compare-and-swap conflict (see isJetStreamCASConflict) is idempotent.
func (s *storage) IndexMemberByOrganization(ctx context.Context, member *model.CommitteeMember) (string, error) {
	if member == nil {
		return "", errs.NewValidation("committee member cannot be nil")
	}
	if member.UID == "" {
		return "", errs.NewValidation("committee member UID must be non-empty")
	}
	orgSFID := utils.NormalizeAccountSFID(member.Organization.ID)
	if orgSFID == "" {
		// No organization affiliation → nothing to index. Not an error.
		return "", nil
	}
	key := fmt.Sprintf(constants.KVLookupMembersByOrganizationPrefix, orgSFID, member.UID)
	if _, err := s.client.kvStore[constants.KVBucketNameCommitteeMembers].Create(ctx, key, []byte(member.UID)); err != nil {
		if isJetStreamCASConflict(err) {
			return key, nil
		}
		return key, errs.NewUnexpected("failed to index member by organization", err)
	}
	return key, nil
}

// orgMemberGetConcurrency bounds the parallel KV gets in ListMembersByOrganization. Large orgs hold
// thousands of seats, so sequential gets (~1.7 ms each) dominate the org-seats read.
const orgMemberGetConcurrency = 32

// ListMembersByOrganization retrieves all committee members held by an organization (by the SFID on
// committee_member.organization.id) using the by-organization secondary index. It performs a
// server-side filtered scan of "lookup/committee-members-by-organization/<org_sfid>.*" so only the
// org's members are fetched, then reads the member records with bounded concurrency. The org SFID is
// normalized to its 18-char form before scanning.
func (s *storage) ListMembersByOrganization(ctx context.Context, orgSFID string) ([]*model.CommitteeMember, error) {
	orgSFID = utils.NormalizeAccountSFID(orgSFID)
	if orgSFID == "" {
		return nil, errs.NewValidation("organization SFID cannot be empty")
	}

	start := time.Now()
	slog.DebugContext(ctx, "listing committee members by organization from NATS storage", "org_sfid", orgSFID)

	filter := fmt.Sprintf(constants.KVLookupMembersByOrganizationFilter, orgSFID)
	keys, errKeys := s.client.kvStore[constants.KVBucketNameCommitteeMembers].ListKeysFiltered(ctx, filter)
	if errKeys != nil {
		return nil, errs.NewUnexpected("failed to list member index keys for organization", errKeys)
	}
	defer func() { _ = keys.Stop() }()

	// Each key is "lookup/committee-members-by-organization/<org_sfid>.<member_uid>".
	// The member UID (a UUID, no dots) is the suffix after the last dot.
	var memberUIDs []string
	for key := range keys.Keys() {
		dotIdx := strings.LastIndex(key, ".")
		if dotIdx < 0 || dotIdx == len(key)-1 {
			slog.WarnContext(ctx, "skipping malformed org member index key", "key", key, "org_sfid", orgSFID)
			continue
		}
		memberUIDs = append(memberUIDs, key[dotIdx+1:])
	}
	if err := ctx.Err(); err != nil {
		return nil, errs.NewUnexpected("context cancelled while listing member index keys for organization", err)
	}

	// Each goroutine writes only its own slot, so no locking is needed; skipped entries stay nil.
	fetched := make([]*model.CommitteeMember, len(memberUIDs))
	var g errgroup.Group
	g.SetLimit(orgMemberGetConcurrency)
	for i, memberUID := range memberUIDs {
		if ctx.Err() != nil {
			break
		}
		g.Go(func() error {
			// A queued worker may start after cancellation; don't issue a doomed KV read.
			if ctx.Err() != nil {
				return nil
			}
			member := &model.CommitteeMember{}
			_, errGet := s.get(ctx, constants.KVBucketNameCommitteeMembers, memberUID, member, false)
			if errGet != nil {
				// On cancellation every in-flight get fails; the list call returns the ctx error below,
				// so skip the per-member warn rather than logging one line per seat.
				if ctx.Err() == nil {
					slog.WarnContext(ctx, "failed to get member while listing by organization",
						"member_uid", memberUID, "error", errGet, "org_sfid", orgSFID)
				}
				return nil
			}

			// Defensive consistency check: the secondary index is a hint, the member record is the source
			// of truth. The org-change stale-key cleanup is best-effort, so a failed cleanup can leave an
			// index key pointing at a member whose organization.id has since changed. Skip such entries so a
			// stale key never leaks a seat into another org's list.
			if memberOrg := utils.NormalizeAccountSFID(member.Organization.ID); memberOrg != orgSFID {
				slog.WarnContext(ctx, "skipping stale org member index entry; member org no longer matches",
					"member_uid", memberUID, "index_org_sfid", orgSFID, "member_org_sfid", memberOrg)
				return nil
			}

			fetched[i] = member
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, errs.NewUnexpected("failed to get members for organization", err)
	}
	if err := ctx.Err(); err != nil {
		return nil, errs.NewUnexpected("context cancelled while listing members by organization", err)
	}

	members := make([]*model.CommitteeMember, 0, len(fetched))
	for _, member := range fetched {
		if member != nil {
			members = append(members, member)
		}
	}

	slog.DebugContext(ctx, "retrieved committee members by organization from NATS storage",
		"org_sfid", orgSFID, "member_count", len(members), "duration_ms", time.Since(start).Milliseconds())

	return members, nil
}

// IndexMemberByEmail writes the secondary index entry
// "lookup/committee-members-by-email/<email_hash>.<member_uid>" → <member_uid> into the
// committee-members bucket, so ListMembersByEmail can use a server-side filtered scan rather than
// a full bucket scan. The email segment is the SHA-256 hex of the normalized email
// (strings.TrimSpace + strings.ToLower), matching model.CommitteeMember.BuildEmailIndexKey.
//
// Members without an email produce an empty hash and no index entry is written (returns "", nil).
// A compare-and-swap conflict is treated as idempotent success.
func (s *storage) IndexMemberByEmail(ctx context.Context, member *model.CommitteeMember) (string, error) {
	if member == nil {
		return "", errs.NewValidation("committee member cannot be nil")
	}
	if member.UID == "" {
		return "", errs.NewValidation("committee member UID must be non-empty")
	}
	hash := member.BuildEmailIndexKey(ctx)
	if hash == "" {
		return "", nil
	}
	key := fmt.Sprintf(constants.KVLookupMembersByEmailPrefix, hash, member.UID)
	if _, err := s.client.kvStore[constants.KVBucketNameCommitteeMembers].Create(ctx, key, []byte(member.UID)); err != nil {
		if isJetStreamCASConflict(err) {
			return key, nil
		}
		return key, errs.NewUnexpected("failed to index member by email", err)
	}
	return key, nil
}

// ListMembersByEmail retrieves all committee members whose normalized email matches the given
// address, using the by-email secondary index. It performs a server-side filtered scan of
// "lookup/committee-members-by-email/<email_hash>.*" so only members with that email are fetched.
// A defensive consistency re-check skips stale entries left by in-flight email-change cleanups.
func (s *storage) ListMembersByEmail(ctx context.Context, email string) ([]*model.CommitteeMember, error) {
	probe := &model.CommitteeMember{CommitteeMemberBase: model.CommitteeMemberBase{Email: email}}
	emailHash := probe.BuildEmailIndexKey(ctx)
	if emailHash == "" {
		return nil, errs.NewValidation("email cannot be empty")
	}

	slog.DebugContext(ctx, "listing committee members by email from NATS storage")

	filter := fmt.Sprintf(constants.KVLookupMembersByEmailFilter, emailHash)
	keys, errKeys := s.client.kvStore[constants.KVBucketNameCommitteeMembers].ListKeysFiltered(ctx, filter)
	if errKeys != nil {
		return nil, errs.NewUnexpected("failed to list member index keys for email", errKeys)
	}
	defer func() { _ = keys.Stop() }()

	var members []*model.CommitteeMember

	// Each key is "lookup/committee-members-by-email/<email_hash>.<member_uid>".
	// The member UID (a UUID, no dots) is the suffix after the last dot.
	for key := range keys.Keys() {
		dotIdx := strings.LastIndex(key, ".")
		if dotIdx < 0 || dotIdx == len(key)-1 {
			slog.WarnContext(ctx, "skipping malformed email member index key", "key", key)
			continue
		}
		memberUID := key[dotIdx+1:]

		member := &model.CommitteeMember{}
		_, errGet := s.get(ctx, constants.KVBucketNameCommitteeMembers, memberUID, member, false)
		if errGet != nil {
			if errors.Is(errGet, jetstream.ErrKeyNotFound) {
				// Stale index key: the member was deleted but the index entry lagged behind.
				slog.WarnContext(ctx, "skipping stale email member index entry; member no longer exists",
					"member_uid", memberUID)
				continue
			}
			return nil, errs.NewUnexpected("failed to get member while listing by email", errGet)
		}

		// Defensive consistency check: email-change stale-key cleanup is best-effort,
		// so a lagging cleanup can leave an index key pointing at a member whose email has since
		// changed. Skip such entries.
		if member.BuildEmailIndexKey(ctx) != emailHash {
			slog.WarnContext(ctx, "skipping stale email member index entry; member email no longer matches",
				"member_uid", memberUID, "index_email_hash", emailHash)
			continue
		}

		members = append(members, member)
	}

	slog.DebugContext(ctx, "retrieved committee members by email from NATS storage",
		"member_count", len(members))

	return members, nil
}

// IndexMemberByUsername writes the secondary index entry
// "lookup/committee-members-by-username/<username_hash>.<member_uid>" → <member_uid> into the
// committee-members bucket, so ListMembersByUsername can use a server-side filtered scan rather
// than a full bucket scan. The username segment is the SHA-256 hex of the normalized username
// (strings.TrimSpace + strings.ToLower), matching model.CommitteeMember.BuildUsernameIndexKey.
//
// Members without a username produce an empty hash and no index entry is written (returns "", nil).
// A compare-and-swap conflict is treated as idempotent success.
func (s *storage) IndexMemberByUsername(ctx context.Context, member *model.CommitteeMember) (string, error) {
	if member == nil {
		return "", errs.NewValidation("committee member cannot be nil")
	}
	if member.UID == "" {
		return "", errs.NewValidation("committee member UID must be non-empty")
	}
	hash := member.BuildUsernameIndexKey(ctx)
	if hash == "" {
		return "", nil
	}
	key := fmt.Sprintf(constants.KVLookupMembersByUsernamePrefix, hash, member.UID)
	if _, err := s.client.kvStore[constants.KVBucketNameCommitteeMembers].Create(ctx, key, []byte(member.UID)); err != nil {
		if isJetStreamCASConflict(err) {
			return key, nil
		}
		return key, errs.NewUnexpected("failed to index member by username", err)
	}
	return key, nil
}

// ListMembersByUsername retrieves all committee members whose normalized username matches the given
// LFID, using the by-username secondary index. It performs a server-side filtered scan of
// "lookup/committee-members-by-username/<username_hash>.*" so only members with that username are
// fetched. A defensive consistency re-check skips stale entries left by in-flight username-change
// cleanups.
func (s *storage) ListMembersByUsername(ctx context.Context, username string) ([]*model.CommitteeMember, error) {
	probe := &model.CommitteeMember{CommitteeMemberBase: model.CommitteeMemberBase{Username: username}}
	usernameHash := probe.BuildUsernameIndexKey(ctx)
	if usernameHash == "" {
		return nil, errs.NewValidation("username cannot be empty")
	}

	slog.DebugContext(ctx, "listing committee members by username from NATS storage")

	filter := fmt.Sprintf(constants.KVLookupMembersByUsernameFilter, usernameHash)
	keys, errKeys := s.client.kvStore[constants.KVBucketNameCommitteeMembers].ListKeysFiltered(ctx, filter)
	if errKeys != nil {
		return nil, errs.NewUnexpected("failed to list member index keys for username", errKeys)
	}
	defer func() { _ = keys.Stop() }()

	var members []*model.CommitteeMember

	// Each key is "lookup/committee-members-by-username/<username_hash>.<member_uid>".
	// The member UID (a UUID, no dots) is the suffix after the last dot.
	for key := range keys.Keys() {
		dotIdx := strings.LastIndex(key, ".")
		if dotIdx < 0 || dotIdx == len(key)-1 {
			slog.WarnContext(ctx, "skipping malformed username member index key", "key", key)
			continue
		}
		memberUID := key[dotIdx+1:]

		member := &model.CommitteeMember{}
		_, errGet := s.get(ctx, constants.KVBucketNameCommitteeMembers, memberUID, member, false)
		if errGet != nil {
			if errors.Is(errGet, jetstream.ErrKeyNotFound) {
				// Stale index key: the member was deleted but the index entry lagged behind.
				slog.WarnContext(ctx, "skipping stale username member index entry; member no longer exists",
					"member_uid", memberUID)
				continue
			}
			return nil, errs.NewUnexpected("failed to get member while listing by username", errGet)
		}

		// Defensive consistency check: username-change stale-key cleanup runs asynchronously,
		// so a lagging cleanup can leave an index key pointing at a member whose username has since
		// changed. Skip such entries.
		if member.BuildUsernameIndexKey(ctx) != usernameHash {
			slog.WarnContext(ctx, "skipping stale username member index entry; member username no longer matches",
				"member_uid", memberUID, "index_username_hash", usernameHash)
			continue
		}

		members = append(members, member)
	}

	slog.DebugContext(ctx, "retrieved committee members by username from NATS storage",
		"member_count", len(members))

	return members, nil
}

// ================== CommitteeInviteReader implementation ==================

// GetInvite retrieves a committee invite by invite UID
func (s *storage) GetInvite(ctx context.Context, uid string) (*model.CommitteeInvite, uint64, error) {

	invite := &model.CommitteeInvite{}

	rev, errGet := s.get(ctx, constants.KVBucketNameCommitteeInvites, uid, invite, false)
	if errGet != nil {
		if errors.Is(errGet, jetstream.ErrKeyNotFound) {
			return nil, 0, errs.NewNotFound("committee invite not found", fmt.Errorf("invite UID: %s", uid))
		}
		return nil, 0, readError("failed to get committee invite", errGet)
	}

	return invite, rev, nil
}

// ListInvites retrieves all invites for a given committee UID
func (s *storage) ListInvites(ctx context.Context, committeeUID string) ([]*model.CommitteeInvite, error) {
	slog.DebugContext(ctx, "listing committee invites from NATS storage", "committee_uid", committeeUID)

	keys, errKeys := s.client.kvStore[constants.KVBucketNameCommitteeInvites].ListKeys(ctx)
	if errKeys != nil {
		return nil, errs.NewUnexpected("failed to list keys from committee invites bucket", errKeys)
	}

	var invites []*model.CommitteeInvite

	for key := range keys.Keys() {
		if strings.HasPrefix(key, "lookup/") {
			continue
		}

		invite := &model.CommitteeInvite{}
		_, errGet := s.get(ctx, constants.KVBucketNameCommitteeInvites, key, invite, false)
		if errGet != nil {
			slog.WarnContext(ctx, "failed to get invite while listing",
				"key", key,
				"error", errGet,
				"committee_uid", committeeUID)
			continue
		}

		if invite.CommitteeUID == committeeUID {
			invites = append(invites, invite)
		}
	}

	slog.DebugContext(ctx, "retrieved committee invites from NATS storage",
		"committee_uid", committeeUID,
		"invite_count", len(invites),
	)

	return invites, nil
}

// ================== CommitteeInviteWriter implementation ==================

// CreateInvite creates a new committee invite. It first reserves the (committee, invitee email)
// uniqueness lookup key and returns errs.Conflict if an invite for that pair already exists. If
// writing the invite record fails and the record is confirmed absent, the key is released so the
// pair is not left locked (see rollbackLookupKey).
func (s *storage) CreateInvite(ctx context.Context, invite *model.CommitteeInvite) error {

	if invite == nil {
		return errs.NewValidation("committee invite cannot be nil")
	}
	if invite.UID == "" || invite.CommitteeUID == "" {
		return errs.NewValidation("committee invite UID and CommitteeUID must be non-empty")
	}

	inviteBytes, errMarshal := json.Marshal(invite)
	if errMarshal != nil {
		return errs.NewUnexpected("failed to marshal committee invite", errMarshal)
	}

	kv := s.client.kvStore[constants.KVBucketNameCommitteeInvites]

	uniqueKey := fmt.Sprintf(constants.KVLookupInvitePrefix, invite.BuildIndexKey(ctx))
	uniqueRev, errUnique := kv.Create(ctx, uniqueKey, []byte(invite.UID))
	if errUnique != nil {
		if isJetStreamCASConflict(errUnique) {
			return errs.NewConflict("invite for the same email already exists in the committee")
		}
		return errs.NewUnexpected("failed to create unique key for invite", errUnique)
	}

	rev, errCreate := kv.Create(ctx, invite.UID, inviteBytes)
	if errCreate != nil {
		if isJetStreamCASConflict(errCreate) {
			// A different invite already holds the uid, so the key reserved for this one is nobody's.
			releaseLookupKey(ctx, kv, uniqueKey, uniqueRev, errCreate, "invite_uid", invite.UID, "committee_uid", invite.CommitteeUID)
			return errs.NewConflict("committee invite already exists")
		}
		rollbackLookupKey(ctx, kv, invite.UID, uniqueKey, errCreate, "invite_uid", invite.UID, "committee_uid", invite.CommitteeUID)
		return errs.NewUnexpected("failed to create committee invite", errCreate)
	}

	slog.DebugContext(ctx, "created committee invite in NATS storage",
		"committee_uid", invite.CommitteeUID,
		"invite_uid", invite.UID,
		"revision", rev,
	)

	return nil
}

// UpdateInvite updates an existing committee invite
func (s *storage) UpdateInvite(ctx context.Context, invite *model.CommitteeInvite, revision uint64) error {

	if invite == nil {
		return errs.NewValidation("committee invite cannot be nil")
	}

	inviteBytes, errMarshal := json.Marshal(invite)
	if errMarshal != nil {
		return errs.NewUnexpected("failed to marshal committee invite", errMarshal)
	}

	newRevision, errUpdate := s.client.kvStore[constants.KVBucketNameCommitteeInvites].Update(ctx, invite.UID, inviteBytes, revision)
	if errUpdate != nil {
		if errors.Is(errUpdate, jetstream.ErrKeyNotFound) {
			return errs.NewNotFound("committee invite not found", fmt.Errorf("invite UID: %s", invite.UID))
		}
		return writeError(ctx, s.client.kvStore[constants.KVBucketNameCommitteeInvites], invite.UID, "committee invite not found", "committee invite has been modified by another process", "failed to update committee invite", errUpdate)
	}

	slog.DebugContext(ctx, "updated committee invite in NATS storage",
		"invite_uid", invite.UID,
		"old_revision", revision,
		"new_revision", newRevision,
	)

	return nil
}

// ================== CommitteeApplicationReader implementation ==================

// GetApplication retrieves a committee application by application UID
func (s *storage) GetApplication(ctx context.Context, uid string) (*model.CommitteeApplication, uint64, error) {

	application := &model.CommitteeApplication{}

	rev, errGet := s.get(ctx, constants.KVBucketNameCommitteeApplications, uid, application, false)
	if errGet != nil {
		if errors.Is(errGet, jetstream.ErrKeyNotFound) {
			return nil, 0, errs.NewNotFound("committee application not found", fmt.Errorf("application UID: %s", uid))
		}
		return nil, 0, readError("failed to get committee application", errGet)
	}

	return application, rev, nil
}

// ListApplications retrieves all applications for a given committee UID
func (s *storage) ListApplications(ctx context.Context, committeeUID string) ([]*model.CommitteeApplication, error) {
	slog.DebugContext(ctx, "listing committee applications from NATS storage", "committee_uid", committeeUID)

	keys, errKeys := s.client.kvStore[constants.KVBucketNameCommitteeApplications].ListKeys(ctx)
	if errKeys != nil {
		return nil, errs.NewUnexpected("failed to list keys from committee applications bucket", errKeys)
	}

	var applications []*model.CommitteeApplication

	for key := range keys.Keys() {
		if strings.HasPrefix(key, "lookup/") {
			continue
		}

		application := &model.CommitteeApplication{}
		_, errGet := s.get(ctx, constants.KVBucketNameCommitteeApplications, key, application, false)
		if errGet != nil {
			slog.WarnContext(ctx, "failed to get application while listing",
				"key", key,
				"error", errGet,
				"committee_uid", committeeUID)
			continue
		}

		if application.CommitteeUID == committeeUID {
			applications = append(applications, application)
		}
	}

	slog.DebugContext(ctx, "retrieved committee applications from NATS storage",
		"committee_uid", committeeUID,
		"application_count", len(applications),
	)

	return applications, nil
}

// ListAllApplications retrieves every application across all committees via a full bucket scan.
// It is intended only for backfill/repair operations (e.g. the reindex-applications CLI subcommand)
// that need to read all applications without relying on a secondary index.
func (s *storage) ListAllApplications(ctx context.Context) ([]*model.CommitteeApplication, error) {
	slog.DebugContext(ctx, "listing all committee applications from NATS storage")

	keys, errKeys := s.client.kvStore[constants.KVBucketNameCommitteeApplications].ListKeys(ctx)
	if errKeys != nil {
		return nil, errs.NewUnexpected("failed to list keys from committee applications bucket", errKeys)
	}

	var applications []*model.CommitteeApplication
	failedReads := 0

	for key := range keys.Keys() {
		// Skip all secondary-index keys.
		if strings.HasPrefix(key, "lookup/") {
			continue
		}

		application := &model.CommitteeApplication{}
		_, errGet := s.get(ctx, constants.KVBucketNameCommitteeApplications, key, application, false)
		if errGet != nil {
			slog.WarnContext(ctx, "failed to get application while listing all",
				"key", key,
				"error", errGet,
			)
			failedReads++
			continue
		}

		applications = append(applications, application)
	}

	slog.DebugContext(ctx, "retrieved all committee applications from NATS storage",
		"application_count", len(applications),
		"failed_reads", failedReads,
	)

	if failedReads > 0 {
		return applications, errs.NewUnexpected(
			"failed to load one or more applications while listing all",
			fmt.Errorf("failed_reads=%d", failedReads),
		)
	}

	return applications, nil
}

// ================== CommitteeApplicationWriter implementation ==================

// CreateApplication creates a new committee application. It first reserves the (committee,
// applicant email) uniqueness lookup key and returns errs.Conflict if an application for that pair
// already exists. If writing the application record fails and the record is confirmed absent, the
// key is released so the pair is not left locked (see rollbackLookupKey).
func (s *storage) CreateApplication(ctx context.Context, application *model.CommitteeApplication) error {

	if application == nil {
		return errs.NewValidation("committee application cannot be nil")
	}
	if application.UID == "" || application.CommitteeUID == "" {
		return errs.NewValidation("committee application UID and CommitteeUID must be non-empty")
	}

	applicationBytes, errMarshal := json.Marshal(application)
	if errMarshal != nil {
		return errs.NewUnexpected("failed to marshal committee application", errMarshal)
	}

	kv := s.client.kvStore[constants.KVBucketNameCommitteeApplications]

	uniqueKey := fmt.Sprintf(constants.KVLookupApplicationPrefix, application.BuildIndexKey(ctx))
	uniqueRev, errUnique := kv.Create(ctx, uniqueKey, []byte(application.UID))
	if errUnique != nil {
		if isJetStreamCASConflict(errUnique) {
			return errs.NewConflict("application from the same user already exists in the committee")
		}
		return errs.NewUnexpected("failed to create unique key for application", errUnique)
	}

	rev, errCreate := kv.Create(ctx, application.UID, applicationBytes)
	if errCreate != nil {
		if isJetStreamCASConflict(errCreate) {
			// A different application already holds the uid, so the key reserved for this one is nobody's.
			releaseLookupKey(ctx, kv, uniqueKey, uniqueRev, errCreate, "application_uid", application.UID, "committee_uid", application.CommitteeUID)
			return errs.NewConflict("committee application already exists")
		}
		rollbackLookupKey(ctx, kv, application.UID, uniqueKey, errCreate, "application_uid", application.UID, "committee_uid", application.CommitteeUID)
		return errs.NewUnexpected("failed to create committee application", errCreate)
	}

	slog.DebugContext(ctx, "created committee application in NATS storage",
		"committee_uid", application.CommitteeUID,
		"application_uid", application.UID,
		"revision", rev,
	)

	return nil
}

// UpdateApplication updates an existing committee application
func (s *storage) UpdateApplication(ctx context.Context, application *model.CommitteeApplication, revision uint64) error {

	if application == nil {
		return errs.NewValidation("committee application cannot be nil")
	}

	applicationBytes, errMarshal := json.Marshal(application)
	if errMarshal != nil {
		return errs.NewUnexpected("failed to marshal committee application", errMarshal)
	}

	newRevision, errUpdate := s.client.kvStore[constants.KVBucketNameCommitteeApplications].Update(ctx, application.UID, applicationBytes, revision)
	if errUpdate != nil {
		if errors.Is(errUpdate, jetstream.ErrKeyNotFound) {
			return errs.NewNotFound("committee application not found", fmt.Errorf("application UID: %s", application.UID))
		}
		return writeError(ctx, s.client.kvStore[constants.KVBucketNameCommitteeApplications], application.UID, "committee application not found", "committee application has been modified by another process", "failed to update committee application", errUpdate)
	}

	slog.DebugContext(ctx, "updated committee application in NATS storage",
		"application_uid", application.UID,
		"old_revision", revision,
		"new_revision", newRevision,
	)

	return nil
}

// DeleteApplication removes a committee application from NATS KV storage.
// No LastRevision check is used because this is called from cascade deletion where
// optimistic locking on the child record is unnecessary.
func (s *storage) DeleteApplication(ctx context.Context, application *model.CommitteeApplication) error {

	if application == nil {
		return errs.NewValidation("committee application cannot be nil")
	}

	errDelete := s.client.kvStore[constants.KVBucketNameCommitteeApplications].Delete(ctx, application.UID)
	if errDelete != nil {
		if !errors.Is(errDelete, jetstream.ErrKeyNotFound) {
			return errs.NewUnexpected("failed to delete committee application", errDelete)
		}
		slog.WarnContext(ctx, "committee application not found during cascade delete — already removed?",
			"application_uid", application.UID,
		)
	}

	// Remove the uniqueness index key; best-effort — a stale lookup key only blocks re-creation,
	// which cannot happen once the parent committee is gone.
	lookupKey := fmt.Sprintf(constants.KVLookupApplicationPrefix, application.BuildIndexKey(ctx))
	if errLookup := s.client.kvStore[constants.KVBucketNameCommitteeApplications].Delete(ctx, lookupKey); errLookup != nil {
		if !errors.Is(errLookup, jetstream.ErrKeyNotFound) {
			slog.WarnContext(ctx, "failed to delete committee application lookup key during cascade",
				"lookup_key", lookupKey,
				"application_uid", application.UID,
			)
		}
	}

	slog.DebugContext(ctx, "committee application deleted from NATS storage",
		"application_uid", application.UID,
		"committee_uid", application.CommitteeUID,
	)

	return nil
}

// rollbackLookupKey releases a uniqueness lookup key that was reserved earlier in the same Create
// after writing the record itself returned an error.
//
// A write error can be ambiguous: for example, a timeout after the server already stored the
// record. Releasing the key in that case would let a duplicate through, so the key is only released
// once the record is confirmed absent. If its absence cannot be confirmed the key is kept, which
// fails safe by blocking re-creation until the state is reconciled.
//
// The write error is often caused by the request context itself (a client disconnect or an expired
// deadline between reserving the key and writing the record). The rollback therefore runs on a
// context detached from the request's cancellation, bounded by rollbackTimeout, so it can still read
// the record and release the key.
//
// The lookup key is not logged: for invites and applications it is an unsalted hash of the
// committee and the email, so callers pass non-identifying attributes (record and committee UIDs).
// createErr is the error the record write returned and is logged with the read error.
func rollbackLookupKey(ctx context.Context, kv jetstream.KeyValue, recordKey, lookupKey string, createErr error, attrs ...any) {
	ctx, cancel := recoveryCtx(ctx, rollbackTimeout)
	defer cancel()

	if _, errGet := kv.Get(ctx, recordKey); !errors.Is(errGet, jetstream.ErrKeyNotFound) {
		slog.WarnContext(ctx, "record write reported an error but the record is not confirmed absent; keeping lookup key",
			append([]any{"create_error", createErr, "lookup_error", errGet}, attrs...)...,
		)
		return
	}

	purgeLookupKey(ctx, kv, lookupKey, createErr, attrs)
}

// releaseLookupKey releases the lookup key a create reserved, when the record write was refused because
// the uid is already held by another record. The key is this call's own: its reservation succeeded a
// moment ago, so the record that holds the uid cannot own it (the reservation would have failed), and no
// record of this create exists. reserved is the revision the reservation returned: the purge is guarded by
// it, so a key another create took over in the meantime is left alone. It runs on a context detached from
// the request, like rollbackLookupKey. Unlike the rollback after an ambiguous write error, it does not
// need to confirm the record is absent: the server refused the write on the existing key.
func releaseLookupKey(ctx context.Context, kv jetstream.KeyValue, lookupKey string, reserved uint64, createErr error, attrs ...any) {
	ctx, cancel := recoveryCtx(ctx, rollbackTimeout)
	defer cancel()
	purgeLookupKey(ctx, kv, lookupKey, createErr, attrs, jetstream.LastRevision(reserved))
}

// purgeLookupKey purges a lookup key and logs a failure. A purge guarded by a revision that no longer
// matches means the key is not the caller's any more, which is left as it is.
func purgeLookupKey(ctx context.Context, kv jetstream.KeyValue, lookupKey string, createErr error, attrs []any, opts ...jetstream.KVDeleteOpt) {
	errPurge := kv.Purge(ctx, lookupKey, opts...)
	switch {
	case errPurge == nil, errors.Is(errPurge, jetstream.ErrKeyNotFound):
	case isJetStreamCASConflict(errPurge):
		slog.WarnContext(ctx, "lookup key was taken over before this create could release it; leaving it",
			append([]any{"create_error", createErr}, attrs...)...,
		)
	default:
		slog.ErrorContext(ctx, "failed to release lookup key; the name or email stays locked until it is removed",
			append([]any{"error", errPurge, "create_error", createErr, log.PriorityCritical()}, attrs...)...,
		)
	}
}

// lookupHeldBy reports whether a lookup key's value says uid holds it: the bare uid, or the uid followed by the
// per-attempt token a document rename adds to its reservation (see storage.UpdateDocumentMetadata).
func lookupHeldBy(value, uid string) bool {
	return value == uid || strings.HasPrefix(value, uid+"#")
}

// purgeOwnedLookupKey purges a uniqueness lookup key after its record was deleted, only while the key
// still holds the record's uid and by the revision it was read at: a key that another record now holds
// is left alone. A key already gone is fine; a failed purge is logged.
func purgeOwnedLookupKey(ctx context.Context, kv jetstream.KeyValue, lookupKey, ownerUID string) {
	// The record is already deleted, so the release must not be cut short by the request ending.
	ctx, cancel := recoveryCtx(ctx, rollbackTimeout)
	defer cancel()
	entry, errGet := kv.Get(ctx, lookupKey)
	if errGet != nil {
		if !errors.Is(errGet, jetstream.ErrKeyNotFound) {
			slog.ErrorContext(ctx, "failed to read lookup key before releasing it; the name stays locked until it is removed",
				"error", errGet, "key", lookupKey, "owner_uid", ownerUID, log.PriorityCritical())
		}
		return
	}
	if !lookupHeldBy(string(entry.Value()), ownerUID) {
		return
	}
	purgeLookupKey(ctx, kv, lookupKey, nil, []any{"key", lookupKey, "owner_uid", ownerUID}, jetstream.LastRevision(entry.Revision()))
}

// rollbackTimeout bounds how long a lookup-key rollback may take once detached from the request.
const rollbackTimeout = 5 * time.Second

// IsReady checks whether the underlying NATS client connection is healthy and ready to serve requests.
func (s *storage) IsReady(ctx context.Context) error {
	return s.client.IsReady(ctx)
}

// MemberRoleHistory returns the role of each retained revision of a member record, oldest first. Deletes and
// records of a creation that was never committed carry no role and are left out.
func (s *storage) MemberRoleHistory(ctx context.Context, memberUID string) ([]port.CommitteeMemberRoleRevision, error) {
	entries, err := s.client.kvStore[constants.KVBucketNameCommitteeMembers].History(ctx, memberUID)
	if errors.Is(err, jetstream.ErrKeyNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, errs.NewUnexpected("failed to read committee member history", err)
	}
	revisions := make([]port.CommitteeMemberRoleRevision, 0, len(entries))
	for _, entry := range entries {
		record := committedMemberRevision(entry)
		if record == nil {
			continue
		}
		revisions = append(revisions, port.CommitteeMemberRoleRevision{Role: record.Role.Name, StartDate: record.Role.StartDate, At: entry.Created()})
	}
	return revisions, nil
}

// ListMemberDepartures returns the members of the committee removed at or after since, each as its last
// committed revision. A removal releases the member's by-committee lookup key, which leaves a marker under
// that committee. A member whose key could not be released, or whose earlier revisions are no longer
// retained, is left out.
func (s *storage) ListMemberDepartures(ctx context.Context, committeeUID string, since time.Time) ([]port.CommitteeMemberDeparture, error) {
	if committeeUID == "" {
		return nil, errs.NewValidation("committee UID cannot be empty")
	}
	removed, err := s.releasedMemberUIDs(ctx, committeeUID, since)
	if err != nil {
		return nil, err
	}
	kv := s.client.kvStore[constants.KVBucketNameCommitteeMembers]
	var departures []port.CommitteeMemberDeparture
	for _, uid := range removed {
		entries, errHistory := kv.History(ctx, uid)
		if errors.Is(errHistory, jetstream.ErrKeyNotFound) {
			continue
		}
		if errHistory != nil {
			return nil, errs.NewUnexpected("failed to read removed committee member history", errHistory)
		}
		var last *model.CommitteeMember
		var at time.Time
		for _, entry := range entries {
			if record := committedMemberRevision(entry); record != nil {
				last, at = record.member(), time.Time{}
			} else if last != nil && at.IsZero() {
				// The first write after the last committed one is the removal; a fence may be rewritten later.
				at = entry.Created()
			}
		}
		if last == nil || last.CommitteeUID != committeeUID || at.Before(since) {
			continue
		}
		departures = append(departures, port.CommitteeMemberDeparture{Member: last, At: at})
	}
	return departures, nil
}

// releasedMemberUIDs returns the members whose by-committee lookup key was released at or after since.
func (s *storage) releasedMemberUIDs(ctx context.Context, committeeUID string, since time.Time) ([]string, error) {
	filter := fmt.Sprintf(constants.KVLookupMembersByCommitteeFilter, committeeUID)
	watcher, err := s.client.kvStore[constants.KVBucketNameCommitteeMembers].Watch(ctx, filter, jetstream.MetaOnly())
	if err != nil {
		return nil, errs.NewUnexpected("failed to look for removed committee members", err)
	}
	defer func() { _ = watcher.Stop() }()

	prefix := fmt.Sprintf(constants.KVLookupMembersByCommitteePrefix, committeeUID, "")
	var uids []string
	for {
		select {
		case <-ctx.Done():
			return nil, errs.NewUnexpected("search for removed committee members was interrupted", ctx.Err())
		case entry, ok := <-watcher.Updates():
			if !ok {
				return nil, errs.NewUnexpected("search for removed committee members ended early")
			}
			if entry == nil { // every current entry has been delivered
				return uids, nil
			}
			if entry.Operation() == jetstream.KeyValuePut || entry.Created().Before(since) {
				continue
			}
			if uid, found := strings.CutPrefix(entry.Key(), prefix); found && uid != "" {
				uids = append(uids, uid)
			}
		}
	}
}

// committedMemberRevision returns the member record an entry wrote, or nil for a removal, a creation that
// was never committed or a value that cannot be read.
func committedMemberRevision(entry jetstream.KeyValueEntry) *memberCreateRecord {
	if entry.Operation() != jetstream.KeyValuePut {
		return nil
	}
	record, err := decodeMemberCreateRecord(entry.Value())
	if err != nil || (record.Create != nil && record.Create.State != memberCreateCommitted) {
		return nil
	}
	return record
}

// NewStorageBackend creates the concrete NATS storage implementation.
func NewStorageBackend(client *NATSClient) *storage {
	return &storage{
		client: client,
	}
}

// NewStorage creates a new NATS JetStream KV-backed storage that implements the CommitteeReaderWriter port.
func NewStorage(client *NATSClient) port.CommitteeReaderWriter {
	return NewStorageBackend(client)
}
