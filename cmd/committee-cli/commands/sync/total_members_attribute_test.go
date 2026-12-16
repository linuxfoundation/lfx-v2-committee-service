// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package sync

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/linuxfoundation/lfx-v2-committee-service/cmd/committee-cli/commands"
	"github.com/linuxfoundation/lfx-v2-committee-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-committee-service/internal/domain/port"
	"github.com/linuxfoundation/lfx-v2-committee-service/internal/service"
)

// mockReader implements port.CommitteeReader with just the fields syncOne touches.
type mockReader struct {
	uids       []string
	listUIDErr error

	bases    map[string]*model.CommitteeBase
	revision map[string]uint64
	baseErr  map[string]error

	members    map[string][]*model.CommitteeMember
	membersErr map[string]error

	settings    map[string]*model.CommitteeSettings
	settingsErr map[string]error

	invites            []*model.CommitteeInvite
	invitesByCommittee map[string][]*model.CommitteeInvite
	inviteRevision     map[string]uint64
	inviteGetErr       map[string]error
	getBaseCalls       int
}

func (r *mockReader) ListAllUIDs(_ context.Context) ([]string, error) {
	return r.uids, r.listUIDErr
}

func (r *mockReader) GetBase(_ context.Context, uid string) (*model.CommitteeBase, uint64, error) {
	r.getBaseCalls++
	if err, ok := r.baseErr[uid]; ok {
		return nil, 0, err
	}
	return r.bases[uid], r.revision[uid], nil
}

func (r *mockReader) FindUIDByProjectAndName(_ context.Context, _, _ string) (string, error) {
	return "", errors.New("not implemented for this test")
}

func (r *mockReader) ListMembersByCommittee(_ context.Context, uid string) ([]*model.CommitteeMember, error) {
	if err, ok := r.membersErr[uid]; ok {
		return nil, err
	}
	return r.members[uid], nil
}

func (r *mockReader) ListMembersByOrganization(_ context.Context, _ string) ([]*model.CommitteeMember, error) {
	return nil, nil
}

func (r *mockReader) ListMembersByEmail(_ context.Context, _ string) ([]*model.CommitteeMember, error) {
	return nil, nil
}

func (r *mockReader) ListMembersByUsername(_ context.Context, _ string) ([]*model.CommitteeMember, error) {
	return nil, nil
}

// Stub methods required to satisfy port.CommitteeReader.

func (r *mockReader) GetMember(_ context.Context, uid string) (*model.CommitteeMember, uint64, error) {
	for _, members := range r.members {
		for _, m := range members {
			if m != nil && m.UID == uid {
				return m, 1, nil
			}
		}
	}
	return nil, 0, errors.New("member not found")
}
func (r *mockReader) GetMemberRevision(_ context.Context, _ string) (uint64, error) {
	return 0, nil
}
func (r *mockReader) GetInvite(_ context.Context, uid string) (*model.CommitteeInvite, uint64, error) {
	if err, ok := r.inviteGetErr[uid]; ok {
		return nil, 0, err
	}
	rev := r.inviteRevision[uid]
	for _, inv := range r.invites {
		if inv.UID == uid {
			return inv, rev, nil
		}
	}
	return nil, rev, nil
}
func (r *mockReader) ListInvites(_ context.Context, committeeUID string) ([]*model.CommitteeInvite, error) {
	if r.invitesByCommittee != nil {
		return r.invitesByCommittee[committeeUID], nil
	}
	var out []*model.CommitteeInvite
	for _, inv := range r.invites {
		if inv.CommitteeUID == committeeUID {
			out = append(out, inv)
		}
	}
	return out, nil
}
func (r *mockReader) ListAllInvites(_ context.Context) ([]*model.CommitteeInvite, error) {
	return r.invites, nil
}
func (r *mockReader) GetApplication(_ context.Context, _ string) (*model.CommitteeApplication, uint64, error) {
	return nil, 0, nil
}
func (r *mockReader) ListApplications(_ context.Context, _ string) ([]*model.CommitteeApplication, error) {
	return nil, nil
}

func (r *mockReader) ListAllApplications(_ context.Context) ([]*model.CommitteeApplication, error) {
	return nil, nil
}
func (r *mockReader) GetSettings(_ context.Context, uid string) (*model.CommitteeSettings, uint64, error) {
	if err, ok := r.settingsErr[uid]; ok {
		return nil, 0, err
	}
	if r.settings != nil {
		return r.settings[uid], 0, nil
	}
	return nil, 0, nil
}

func (r *mockReader) ListAllMembers(_ context.Context) ([]*model.CommitteeMember, error) {
	var all []*model.CommitteeMember
	for _, members := range r.members {
		all = append(all, members...)
	}
	return all, nil
}

func (r *mockReader) EachMember(ctx context.Context, fn func(*model.CommitteeMember) error) error {
	members, err := r.ListAllMembers(ctx)
	if err != nil {
		return err
	}
	for _, m := range members {
		if err := fn(m); err != nil {
			return err
		}
	}
	return nil
}

func (r *mockReader) EachMemberStrict(ctx context.Context, fn func(*model.CommitteeMember) error) error {
	return r.EachMember(ctx, fn)
}

// EachCommitteeMemberStrict streams members[committeeUID] and then, like the KV store reporting a
// member it skipped, returns membersErr[committeeUID] if one is set.
func (r *mockReader) EachCommitteeMemberStrict(_ context.Context, committeeUID string, fn func(*model.CommitteeMember) error) error {
	for _, m := range r.members[committeeUID] {
		if err := fn(m); err != nil {
			return err
		}
	}
	return r.membersErr[committeeUID]
}

// mockBaseWriter implements the CommitteeBaseWriter methods syncOne touches,
// recording RecountTotalMembers calls. A recount counts the reader's members, as
// the real stores count their own, and fails with the reader's membersErr.
type mockBaseWriter struct {
	reader    *mockReader
	updateErr error
	recounted []string
	updated   []struct {
		uid   string
		total int
	}
}

func (w *mockBaseWriter) RecountTotalMembers(_ context.Context, uid string) (*model.CommitteeBase, bool, error) {
	if w.updateErr != nil {
		return nil, false, w.updateErr
	}
	w.recounted = append(w.recounted, uid)
	if err := w.reader.membersErr[uid]; err != nil {
		return nil, false, err
	}
	total := len(w.reader.members[uid])
	if base := w.reader.bases[uid]; base != nil && base.TotalMembers == total {
		return nil, false, nil
	}
	w.updated = append(w.updated, struct {
		uid   string
		total int
	}{uid, total})
	if base := w.reader.bases[uid]; base != nil {
		base.TotalMembers = total
	}
	return &model.CommitteeBase{UID: uid, TotalMembers: total}, true, nil
}

func (w *mockBaseWriter) Create(_ context.Context, _ *model.Committee) error { return nil }
func (w *mockBaseWriter) UpdateBase(_ context.Context, _ *model.Committee, _ uint64) error {
	return nil
}
func (w *mockBaseWriter) Delete(_ context.Context, _ string, _ uint64) error { return nil }
func (w *mockBaseWriter) UpdateHasMailingList(_ context.Context, uid string, hasMailingList bool) (*model.CommitteeBase, bool, error) {
	return &model.CommitteeBase{UID: uid, HasMailingList: hasMailingList}, true, nil
}
func (w *mockBaseWriter) UniqueNameProject(_ context.Context, _ *model.Committee) (string, error) {
	return "", nil
}
func (w *mockBaseWriter) UniqueSSOGroupName(_ context.Context, _ *model.Committee) (string, error) {
	return "", nil
}

// helpers

func run(t *testing.T, r *mockReader, w *mockBaseWriter, args ...string) error {
	t.Helper()
	return runWith(t, r, w, &mockPublisher{}, args...)
}

func runWith(t *testing.T, r *mockReader, w *mockBaseWriter, pub *mockPublisher, args ...string) error {
	t.Helper()
	w.reader = r
	s := &totalMembersAttributeSubcommand{}
	return s.Run(context.Background(), commands.RunContext{
		CommitteeReader:     r,
		CommitteeBaseWriter: w,
		Publisher:           pub,
		Args:                args,
	})
}

// tests

func TestMutualExclusivity(t *testing.T) {
	err := run(t, &mockReader{}, &mockBaseWriter{}, "--committee-uid", "uid-1", "--project-uid", "proj-1")
	if err == nil {
		t.Fatal("expected error when both flags are set")
	}
}

func TestSingleUID_ResolvesWithoutListAllUIDs(t *testing.T) {
	uid := "uid-1"
	r := &mockReader{
		bases:    map[string]*model.CommitteeBase{uid: {TotalMembers: 2}},
		revision: map[string]uint64{uid: 1},
		members:  map[string][]*model.CommitteeMember{uid: {{}, {}}},
	}
	w := &mockBaseWriter{}
	if err := run(t, r, w, "--committee-uid", uid); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// TotalMembers already correct → no write
	if len(w.updated) != 0 {
		t.Fatalf("expected no updates, got %d", len(w.updated))
	}
}

func TestProjectFilter_Skips(t *testing.T) {
	uid := "uid-1"
	r := &mockReader{
		uids:     []string{uid},
		bases:    map[string]*model.CommitteeBase{uid: {ProjectUID: "proj-other", TotalMembers: 0}},
		revision: map[string]uint64{uid: 1},
		members:  map[string][]*model.CommitteeMember{uid: {{}}},
	}
	w := &mockBaseWriter{}
	if err := run(t, r, w, "--project-uid", "proj-want"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(w.updated) != 0 {
		t.Fatalf("expected no updates due to project filter, got %d", len(w.updated))
	}
}

func TestNoDrift_Skips(t *testing.T) {
	uid := "uid-1"
	r := &mockReader{
		uids:     []string{uid},
		bases:    map[string]*model.CommitteeBase{uid: {TotalMembers: 3}},
		revision: map[string]uint64{uid: 7},
		members:  map[string][]*model.CommitteeMember{uid: {{}, {}, {}}},
	}
	w := &mockBaseWriter{}
	if err := run(t, r, w); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(w.updated) != 0 {
		t.Fatalf("expected no updates, got %d", len(w.updated))
	}
}

func TestDrift_DryRun_NoWrite(t *testing.T) {
	uid := "uid-1"
	r := &mockReader{
		uids:     []string{uid},
		bases:    map[string]*model.CommitteeBase{uid: {TotalMembers: 1}},
		revision: map[string]uint64{uid: 5},
		members:  map[string][]*model.CommitteeMember{uid: {{}, {}, {}}},
	}
	w := &mockBaseWriter{}
	if err := run(t, r, w, "--dry-run"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(w.recounted) != 0 {
		t.Fatal("dry-run must not write")
	}
}

func TestDrift_WritesCorrectValue(t *testing.T) {
	uid := "uid-1"
	const rev uint64 = 42
	r := &mockReader{
		uids:     []string{uid},
		bases:    map[string]*model.CommitteeBase{uid: {TotalMembers: 1}},
		revision: map[string]uint64{uid: rev},
		members:  map[string][]*model.CommitteeMember{uid: {{}, {}, {}}},
	}
	w := &mockBaseWriter{}
	if err := run(t, r, w); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(w.updated) != 1 {
		t.Fatalf("expected 1 update, got %d", len(w.updated))
	}
	if w.updated[0].total != 3 {
		t.Errorf("expected total=3, got %d", w.updated[0].total)
	}
	if w.updated[0].uid != uid {
		t.Errorf("expected uid=%s, got %s", uid, w.updated[0].uid)
	}
}

// A real run publishes each changed committee to the legacy index subject, and a failed publish fails
// the run; an unchanged committee is not published.
func TestDrift_PublishesTheRecountedCommittee(t *testing.T) {
	newReader := func() *mockReader {
		return &mockReader{
			uids:     []string{"uid-1", "uid-2"},
			bases:    map[string]*model.CommitteeBase{"uid-1": {UID: "uid-1", TotalMembers: 1}, "uid-2": {UID: "uid-2", TotalMembers: 1}},
			revision: map[string]uint64{"uid-1": 1, "uid-2": 2},
			members:  map[string][]*model.CommitteeMember{"uid-1": {{}, {}}, "uid-2": {{}}},
		}
	}

	pub := &mockPublisher{}
	require.NoError(t, runWith(t, newReader(), &mockBaseWriter{}, pub))
	assert.Equal(t, 1, pub.indexerCalls, "only the changed committee is published")

	err := runWith(t, newReader(), &mockBaseWriter{}, &mockPublisher{indexerErr: errors.New("indexer down")})
	require.Error(t, err)

	require.ErrorContains(t, (&totalMembersAttributeSubcommand{}).Run(context.Background(), commands.RunContext{
		CommitteeReader: newReader(), CommitteeBaseWriter: &mockBaseWriter{},
	}), "Publisher is not wired")
}

// A run for one named committee republishes it to the index even when its counter is already right,
// so rerunning a committee whose earlier index publish failed repairs the index; a full run does not.
func TestNamedCommitteeIsRepublishedWhenUnchanged(t *testing.T) {
	newReader := func() *mockReader {
		return &mockReader{
			uids:     []string{"uid-1"},
			bases:    map[string]*model.CommitteeBase{"uid-1": {UID: "uid-1", TotalMembers: 1}},
			revision: map[string]uint64{"uid-1": 1},
			members:  map[string][]*model.CommitteeMember{"uid-1": {{}}},
		}
	}

	pub := &mockPublisher{}
	require.NoError(t, runWith(t, newReader(), &mockBaseWriter{}, pub, "--committee-uid", "uid-1"))
	assert.Equal(t, 1, pub.indexerCalls)

	pub = &mockPublisher{}
	require.NoError(t, runWith(t, newReader(), &mockBaseWriter{}, pub))
	assert.Zero(t, pub.indexerCalls, "a full run publishes only changed committees")

	pub = &mockPublisher{}
	require.NoError(t, runWith(t, newReader(), &mockBaseWriter{}, pub, "--committee-uid", "uid-1", "--dry-run"))
	assert.Zero(t, pub.indexerCalls, "a dry run publishes nothing")

	err := runWith(t, newReader(), &mockBaseWriter{}, &mockPublisher{indexerErr: errors.New("indexer down")}, "--committee-uid", "uid-1")
	require.ErrorContains(t, err, "uid-1")
}

func TestFailedCommitteesError_BoundsTheList(t *testing.T) {
	var failed []string
	for i := range maxFailedUIDsInError + 3 {
		failed = append(failed, fmt.Sprintf("uid-%02d", i))
	}
	err := failedCommitteesError(failed)
	assert.ErrorContains(t, err, "23 committee(s) failed")
	assert.ErrorContains(t, err, "uid-19 and 3 more")
	assert.NotContains(t, err.Error(), "uid-20")
}

func TestListMembersError_FailsAndContinues(t *testing.T) {
	uid1, uid2 := "uid-1", "uid-2"
	r := &mockReader{
		uids: []string{uid1, uid2},
		bases: map[string]*model.CommitteeBase{
			uid1: {TotalMembers: 0},
			uid2: {TotalMembers: 0},
		},
		revision:   map[string]uint64{uid1: 1, uid2: 2},
		membersErr: map[string]error{uid1: errors.New("kv timeout")},
		members:    map[string][]*model.CommitteeMember{uid2: {{}}},
	}
	w := &mockBaseWriter{}
	err := run(t, r, w)
	if err == nil {
		t.Fatal("expected error due to failed committee")
	}
	// uid2 still processed and updated
	if len(w.updated) != 1 {
		t.Fatalf("expected uid2 to be updated, got %d updates", len(w.updated))
	}
}

func TestUpdateError_FailsAndContinues(t *testing.T) {
	uid1, uid2 := "uid-1", "uid-2"
	r := &mockReader{
		uids: []string{uid1, uid2},
		bases: map[string]*model.CommitteeBase{
			uid1: {TotalMembers: 0},
			uid2: {TotalMembers: 0},
		},
		revision: map[string]uint64{uid1: 1, uid2: 2},
		members: map[string][]*model.CommitteeMember{
			uid1: {{}},
			uid2: {{}},
		},
	}
	w := &conditionalFailWriter{inner: &mockBaseWriter{reader: r}, failOn: 0}
	s := &totalMembersAttributeSubcommand{}
	err := s.Run(context.Background(), commands.RunContext{
		CommitteeReader:     r,
		CommitteeBaseWriter: w,
		Publisher:           &mockPublisher{},
	})
	if err == nil {
		t.Fatal("expected error due to failed update")
	}
	// uid2 should still be attempted and succeed
	if len(w.inner.updated) != 1 {
		t.Fatalf("expected uid2 to succeed, got %d updates", len(w.inner.updated))
	}
}

func TestNoFailures_ReturnsNil(t *testing.T) {
	uid := "uid-1"
	r := &mockReader{
		uids:     []string{uid},
		bases:    map[string]*model.CommitteeBase{uid: {TotalMembers: 0}},
		revision: map[string]uint64{uid: 1},
		members:  map[string][]*model.CommitteeMember{uid: {{}}},
	}
	w := &mockBaseWriter{}
	if err := run(t, r, w); err != nil {
		t.Fatalf("expected nil error, got: %v", err)
	}
}

func TestSomeFailures_ReturnsError(t *testing.T) {
	uid := "uid-1"
	r := &mockReader{
		uids:       []string{uid},
		bases:      map[string]*model.CommitteeBase{uid: {TotalMembers: 0}},
		revision:   map[string]uint64{uid: 1},
		membersErr: map[string]error{uid: errors.New("boom")},
	}
	w := &mockBaseWriter{}
	if err := run(t, r, w); err == nil {
		t.Fatal("expected non-nil error when failures > 0")
	}
}

// conditionalFailWriter wraps mockBaseWriter and returns an error on a specific call index.
type conditionalFailWriter struct {
	inner  *mockBaseWriter
	failOn int
	calls  int
}

func (c *conditionalFailWriter) RecountTotalMembers(ctx context.Context, uid string) (*model.CommitteeBase, bool, error) {
	idx := c.calls
	c.calls++
	if idx == c.failOn {
		return nil, false, errors.New("write error")
	}
	return c.inner.RecountTotalMembers(ctx, uid)
}

func (c *conditionalFailWriter) Create(ctx context.Context, committee *model.Committee) error {
	return c.inner.Create(ctx, committee)
}
func (c *conditionalFailWriter) UpdateBase(ctx context.Context, committee *model.Committee, rev uint64) error {
	return c.inner.UpdateBase(ctx, committee, rev)
}
func (c *conditionalFailWriter) Delete(ctx context.Context, uid string, rev uint64) error {
	return c.inner.Delete(ctx, uid, rev)
}
func (c *conditionalFailWriter) UpdateHasMailingList(ctx context.Context, uid string, hasMailingList bool) (*model.CommitteeBase, bool, error) {
	return c.inner.UpdateHasMailingList(ctx, uid, hasMailingList)
}
func (c *conditionalFailWriter) UniqueNameProject(ctx context.Context, committee *model.Committee) (string, error) {
	return c.inner.UniqueNameProject(ctx, committee)
}
func (c *conditionalFailWriter) UniqueSSOGroupName(ctx context.Context, committee *model.Committee) (string, error) {
	return c.inner.UniqueSSOGroupName(ctx, committee)
}

// readerDrift is the drift query over a mockReader: the committees whose stored count differs from
// their members, plus any whose recount fails (membersErr), as PostgreSQL would still list them.
type readerDrift struct {
	reader *mockReader
	limits []int
	err    error
}

func (d *readerDrift) ListTotalMembersDrift(_ context.Context, after string, limit int) ([]string, error) {
	d.limits = append(d.limits, limit)
	if d.err != nil {
		return nil, d.err
	}
	var uids []string
	for _, uid := range d.reader.uids {
		if len(uids) == limit {
			break
		}
		if uid <= after {
			continue
		}
		if d.reader.membersErr[uid] != nil || d.reader.bases[uid].TotalMembers != len(d.reader.members[uid]) {
			uids = append(uids, uid)
		}
	}
	return uids, nil
}

func runDriftOnly(t *testing.T, mode string, r *mockReader, w *mockBaseWriter, args ...string) (*readerDrift, error) {
	t.Helper()
	return runDriftOnlyWith(t, mode, r, w, &readerDrift{reader: r}, &mockPublisher{}, args...)
}

func runDriftOnlyWith(t *testing.T, mode string, r *mockReader, w *mockBaseWriter, drift *readerDrift, pub *mockPublisher, args ...string) (*readerDrift, error) {
	t.Helper()
	w.reader = r
	s := &totalMembersAttributeSubcommand{drift: func(context.Context, commands.RunContext) (port.CommitteeTotalMembersDrift, func(), error) {
		return drift, func() {}, nil
	}}
	return drift, s.Run(context.Background(), commands.RunContext{
		CommitteeReader:     r,
		CommitteeBaseWriter: w,
		Publisher:           pub,
		StorageMode:         mode,
		Args:                append([]string{"--drift-only"}, args...),
	})
}

func TestDriftOnly(t *testing.T) {
	newReader := func() *mockReader {
		return &mockReader{
			uids: []string{"uid-1", "uid-2", "uid-3"},
			bases: map[string]*model.CommitteeBase{
				"uid-1": {TotalMembers: 0},
				"uid-2": {TotalMembers: 1},
				"uid-3": {TotalMembers: 5},
			},
			members: map[string][]*model.CommitteeMember{
				"uid-1": {{}, {}},
				"uid-2": {{}},
				"uid-3": {{}},
			},
		}
	}

	t.Run("recounts only the drifting committees", func(t *testing.T) {
		r, w := newReader(), &mockBaseWriter{}
		_, err := runDriftOnly(t, "dual-pg", r, w)
		require.NoError(t, err)
		assert.ElementsMatch(t, []string{"uid-1", "uid-3"}, w.recounted)
		assert.Equal(t, 2, r.bases["uid-1"].TotalMembers)
		assert.Equal(t, 1, r.bases["uid-3"].TotalMembers)
	})

	t.Run("a dry run lists the drift and writes nothing", func(t *testing.T) {
		r, w := newReader(), &mockBaseWriter{}
		drift, err := runDriftOnly(t, "postgres", r, w, "--dry-run")
		require.NoError(t, err)
		assert.Empty(t, w.recounted)
		assert.Equal(t, []int{service.TotalMembersReconcileBatch, service.TotalMembersReconcileBatch}, drift.limits,
			"the dry run pages until a listing is empty")
	})

	t.Run("a failed recount fails the run after the rest are repaired", func(t *testing.T) {
		r, w := newReader(), &mockBaseWriter{}
		r.membersErr = map[string]error{"uid-1": errors.New("boom")}
		_, err := runDriftOnly(t, "postgres", r, w)
		require.ErrorContains(t, err, "rerun each with --committee-uid: uid-1")
		assert.Equal(t, 1, r.bases["uid-3"].TotalMembers)
	})

	t.Run("each repaired committee is published", func(t *testing.T) {
		r, w, pub := newReader(), &mockBaseWriter{}, &mockPublisher{}
		_, err := runDriftOnlyWith(t, "postgres", r, w, &readerDrift{reader: r}, pub)
		require.NoError(t, err)
		assert.Equal(t, 2, pub.indexerCalls)
	})

	t.Run("a failed drift query fails the run", func(t *testing.T) {
		for _, args := range [][]string{nil, {"--dry-run"}} {
			r, w := newReader(), &mockBaseWriter{}
			_, err := runDriftOnlyWith(t, "postgres", r, w, &readerDrift{reader: r, err: errors.New("query timed out")}, &mockPublisher{}, args...)
			require.ErrorContains(t, err, "query timed out")
			assert.Empty(t, w.recounted)
		}
	})

	t.Run("a KV primary is refused", func(t *testing.T) {
		for _, mode := range []string{"kv", "dual"} {
			r, w := newReader(), &mockBaseWriter{}
			_, err := runDriftOnly(t, mode, r, w)
			require.ErrorContains(t, err, "needs PostgreSQL as the primary store")
			assert.Empty(t, w.recounted)
		}
	})

	t.Run("the per-committee flags are refused", func(t *testing.T) {
		for _, args := range [][]string{{"--committee-uid", "uid-1"}, {"--project-uid", "proj"}, {"--sleep", "1s"}} {
			r, w := newReader(), &mockBaseWriter{}
			_, err := runDriftOnly(t, "postgres", r, w, args...)
			require.ErrorContains(t, err, "cannot be combined")
		}
	})
}
