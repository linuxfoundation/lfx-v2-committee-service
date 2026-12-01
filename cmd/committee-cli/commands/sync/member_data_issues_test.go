// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package sync

import (
	"context"
	stderrors "errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/linuxfoundation/lfx-v2-committee-service/cmd/committee-cli/commands"
	"github.com/linuxfoundation/lfx-v2-committee-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-committee-service/internal/domain/port"
	"github.com/linuxfoundation/lfx-v2-committee-service/internal/infrastructure/mock"
	"github.com/linuxfoundation/lfx-v2-committee-service/pkg/errors"
)

const (
	dataIssuesLiveOrg    = "001B000000IqhSLIAZ"
	dataIssuesUnknownOrg = "001B000000ZZZZZZZZ"
)

func dataIssuesCLIMember(uid, committeeUID, orgID, votingStatus string, stored ...string) *model.CommitteeMember {
	return &model.CommitteeMember{CommitteeMemberBase: model.CommitteeMemberBase{
		UID:          uid,
		CommitteeUID: committeeUID,
		Email:        uid + "@example.com",
		Organization: model.CommitteeMemberOrganization{ID: orgID},
		Voting:       model.CommitteeMemberVotingInfo{Status: votingStatus},
		DataIssues:   stored,
	}}
}

// dataIssuesReader holds a voting committee c1 and a non-voting committee c2.
func dataIssuesReader() *mockReader {
	return &mockReader{
		bases: map[string]*model.CommitteeBase{
			"c1": {UID: "c1", EnableVoting: true},
			"c2": {UID: "c2"},
		},
		settings: map[string]*model.CommitteeSettings{
			"c1": {UID: "c1"},
			"c2": {UID: "c2"},
		},
		members: map[string][]*model.CommitteeMember{
			"c1": {
				dataIssuesCLIMember("missing-both", "c1", "", ""),
				dataIssuesCLIMember("compliant", "c1", dataIssuesLiveOrg, "Voting Rep"),
			},
			"c2": {
				dataIssuesCLIMember("not-member", "c2", dataIssuesUnknownOrg, ""),
				dataIssuesCLIMember("placeholder", "c2", "0014100001NrJWnAAN", ""),
				dataIssuesCLIMember("stale", "c2", "", "", model.DataIssueOrganizationMissing),
			},
		},
	}
}

func runMemberDataIssues(t *testing.T, r port.CommitteeReader, mw *mockMemberWriter, args ...string) (*stubCommitteeWriter, error) {
	t.Helper()
	orch := &stubCommitteeWriter{}
	err := (&memberDataIssuesSubcommand{}).Run(context.Background(), commands.RunContext{
		CommitteeReader:             r,
		CommitteeMemberWriter:       mw,
		CommitteeWriterOrchestrator: orch,
		B2BOrgResolver:              mock.NewMockB2BOrgResolver(dataIssuesLiveOrg, "0014100001NrJWnAAN"),
		Args:                        args,
	})
	return orch, err
}

func dataIssuesByUID(members []*model.CommitteeMember) map[string][]string {
	out := map[string][]string{}
	for _, m := range members {
		out[m.UID] = m.DataIssues
	}
	return out
}

func TestMemberDataIssues_DryRunWritesNothing(t *testing.T) {
	mw := &mockMemberWriter{}
	orch, err := runMemberDataIssues(t, dataIssuesReader(), mw)
	require.NoError(t, err)
	assert.Empty(t, mw.updated)
	assert.Empty(t, orch.indexed)
}

func TestMemberDataIssues_StoresAndReindexesChangedMembers(t *testing.T) {
	mw := &mockMemberWriter{}
	orch, err := runMemberDataIssues(t, dataIssuesReader(), mw, "--dry-run=false")
	require.NoError(t, err)

	assert.Equal(t, map[string][]string{
		"missing-both": {model.DataIssueOrganizationMissing, model.DataIssueVotingStatusMissing},
		"not-member":   {model.DataIssueOrganizationNotMember},
		"placeholder":  {model.DataIssueOrganizationNotMember},
		"stale":        nil,
	}, dataIssuesByUID(mw.updated), "compliant is unchanged and skipped")
	assert.Len(t, orch.indexed, 4, "every stored member is re-indexed")
	assert.Empty(t, orch.updated, "the backfill never goes through the validated update")
}

func TestMemberDataIssues_CommitteeFilter(t *testing.T) {
	mw := &mockMemberWriter{}
	_, err := runMemberDataIssues(t, dataIssuesReader(), mw, "--dry-run=false", "--committee-uid", "c1")
	require.NoError(t, err)
	assert.Equal(t, map[string][]string{
		"missing-both": {model.DataIssueOrganizationMissing, model.DataIssueVotingStatusMissing},
	}, dataIssuesByUID(mw.updated))
}

func TestMemberDataIssues_MemberFilter(t *testing.T) {
	mw := &mockMemberWriter{}
	_, err := runMemberDataIssues(t, dataIssuesReader(), mw, "--dry-run=false", "--member-uid", "not-member")
	require.NoError(t, err)
	assert.Equal(t, map[string][]string{"not-member": {model.DataIssueOrganizationNotMember}}, dataIssuesByUID(mw.updated))
}

func TestMemberDataIssues_WriteFailureFailsTheRun(t *testing.T) {
	mw := &mockMemberWriter{updateError: errors.NewUnexpected("storage unavailable")}
	_, err := runMemberDataIssues(t, dataIssuesReader(), mw, "--dry-run=false")
	require.Error(t, err)
}

func TestMemberDataIssues_RetriesConflicts(t *testing.T) {
	r := &mockReader{
		bases:    map[string]*model.CommitteeBase{"c1": {UID: "c1", EnableVoting: true}},
		settings: map[string]*model.CommitteeSettings{"c1": {UID: "c1"}},
		members:  map[string][]*model.CommitteeMember{"c1": {dataIssuesCLIMember("missing-both", "c1", "", "")}},
	}
	mw := &conflictOnceMemberWriter{}
	err := (&memberDataIssuesSubcommand{}).Run(context.Background(), commands.RunContext{
		CommitteeReader:             r,
		CommitteeMemberWriter:       mw,
		CommitteeWriterOrchestrator: &stubCommitteeWriter{},
		B2BOrgResolver:              mock.NewMockB2BOrgResolver(),
		Args:                        []string{"--dry-run=false"},
	})
	require.NoError(t, err)
	assert.Equal(t, 2, mw.calls, "one conflict, then a successful retry")
	require.Len(t, mw.updated, 1)
	assert.Equal(t, []string{model.DataIssueOrganizationMissing, model.DataIssueVotingStatusMissing}, mw.updated[0].DataIssues)
}

func TestMemberDataIssues_RequiresResolver(t *testing.T) {
	err := (&memberDataIssuesSubcommand{}).Run(context.Background(), commands.RunContext{
		CommitteeReader:             dataIssuesReader(),
		CommitteeMemberWriter:       &mockMemberWriter{},
		CommitteeWriterOrchestrator: &stubCommitteeWriter{},
	})
	require.Error(t, err)
}

func TestMemberDataIssues_InvalidSince(t *testing.T) {
	_, err := runMemberDataIssues(t, dataIssuesReader(), &mockMemberWriter{}, "--since", "yesterday")
	var validation errors.Validation
	require.ErrorAs(t, err, &validation)
}

func TestMemberDataIssues_LookupFailureKeepsStoredNotMember(t *testing.T) {
	r := &mockReader{
		bases:    map[string]*model.CommitteeBase{"c2": {UID: "c2"}},
		settings: map[string]*model.CommitteeSettings{"c2": {UID: "c2"}},
		members: map[string][]*model.CommitteeMember{"c2": {
			dataIssuesCLIMember("flagged", "c2", dataIssuesUnknownOrg, "", model.DataIssueOrganizationNotMember),
			dataIssuesCLIMember("unflagged", "c2", dataIssuesUnknownOrg, ""),
		}},
	}
	resolver := mock.NewMockB2BOrgResolver()
	resolver.Errors[dataIssuesUnknownOrg] = stderrors.New("member-service unavailable")
	mw := &mockMemberWriter{}
	err := (&memberDataIssuesSubcommand{}).Run(context.Background(), commands.RunContext{
		CommitteeReader:             r,
		CommitteeMemberWriter:       mw,
		CommitteeWriterOrchestrator: &stubCommitteeWriter{},
		B2BOrgResolver:              resolver,
		Args:                        []string{"--dry-run=false"},
	})
	require.NoError(t, err)
	assert.Empty(t, mw.updated, "an unchecked id neither gains nor loses organization_not_member")
	assert.Equal(t, 2, resolver.Calls[dataIssuesUnknownOrg], "a failed lookup is not memoized")
}

// settingsChangingReader disables voting on c1 when the member is re-read for its write (the second
// read with --member-uid), standing in for a settings refresh that finishes after the run read the
// committee.
type settingsChangingReader struct {
	*mockReader
	reads int
}

func (r *settingsChangingReader) GetMember(ctx context.Context, uid string) (*model.CommitteeMember, uint64, error) {
	r.reads++
	if r.reads == 2 {
		r.bases["c1"] = &model.CommitteeBase{UID: "c1"}
	}
	return r.mockReader.GetMember(ctx, uid)
}

func TestMemberDataIssues_WriteUsesFreshSettings(t *testing.T) {
	r := &settingsChangingReader{mockReader: &mockReader{
		bases:    map[string]*model.CommitteeBase{"c1": {UID: "c1", EnableVoting: true}},
		settings: map[string]*model.CommitteeSettings{"c1": {UID: "c1"}},
		members:  map[string][]*model.CommitteeMember{"c1": {dataIssuesCLIMember("missing-both", "c1", "", "")}},
	}}
	mw := &mockMemberWriter{}
	err := (&memberDataIssuesSubcommand{}).Run(context.Background(), commands.RunContext{
		CommitteeReader:             r,
		CommitteeMemberWriter:       mw,
		CommitteeWriterOrchestrator: &stubCommitteeWriter{},
		B2BOrgResolver:              mock.NewMockB2BOrgResolver(),
		Args:                        []string{"--dry-run=false", "--member-uid", "missing-both"},
	})
	require.NoError(t, err)
	assert.Empty(t, mw.updated, "the codes computed from the run's voting snapshot are not written once voting is disabled")
}

func TestMemberDataIssues_Reindex(t *testing.T) {
	t.Run("re-indexes unchanged members", func(t *testing.T) {
		mw := &mockMemberWriter{}
		orch, err := runMemberDataIssues(t, dataIssuesReader(), mw, "--dry-run=false", "--reindex")
		require.NoError(t, err)
		assert.Len(t, mw.updated, 4)
		assert.Len(t, orch.indexed, 5, "the four stored members and the unchanged compliant one")
	})
	t.Run("dry-run publishes nothing", func(t *testing.T) {
		orch, err := runMemberDataIssues(t, dataIssuesReader(), &mockMemberWriter{}, "--reindex")
		require.NoError(t, err)
		assert.Empty(t, orch.indexed)
	})
	t.Run("an index failure after the write names --reindex", func(t *testing.T) {
		err := (&memberDataIssuesSubcommand{}).Run(context.Background(), commands.RunContext{
			CommitteeReader:             dataIssuesReader(),
			CommitteeMemberWriter:       &mockMemberWriter{},
			CommitteeWriterOrchestrator: &failingIndexWriter{},
			B2BOrgResolver:              mock.NewMockB2BOrgResolver(dataIssuesLiveOrg),
			Args:                        []string{"--dry-run=false", "--member-uid", "stale"},
		})
		require.Error(t, err)
	})
}

// failingIndexWriter fails every member re-index.
type failingIndexWriter struct{ stubCommitteeWriter }

func (w *failingIndexWriter) PublishMemberIndex(_ context.Context, _ *model.CommitteeMember) error {
	return errors.NewUnexpected("indexer unavailable")
}

// unreadableMemberReader has a member of the unreadable committee that cannot be read: each strict
// read that covers that committee, the full scan or the committee-scoped read, yields the readable
// members and then reports the one it skipped. It counts the full scans.
type unreadableMemberReader struct {
	*mockReader
	unreadable string
	fullScans  int
}

func (r *unreadableMemberReader) EachMemberStrict(ctx context.Context, fn func(*model.CommitteeMember) error) error {
	r.fullScans++
	if err := r.mockReader.EachMemberStrict(ctx, fn); err != nil {
		return err
	}
	return errors.NewUnexpected("failed to read one or more members while streaming all")
}

func (r *unreadableMemberReader) EachCommitteeMemberStrict(ctx context.Context, committeeUID string, fn func(*model.CommitteeMember) error) error {
	if err := r.mockReader.EachCommitteeMemberStrict(ctx, committeeUID, fn); err != nil {
		return err
	}
	if committeeUID == r.unreadable {
		return errors.NewUnexpected("failed to read one or more members of the committee")
	}
	return nil
}

func TestMemberDataIssues_UnreadableMember(t *testing.T) {
	tests := []struct {
		name      string
		args      []string
		wantErr   bool
		fullScans int
		written   map[string][]string
	}{
		{name: "fails the full scan", wantErr: true, fullScans: 1},
		{name: "in the target committee fails a --committee-uid run",
			args: []string{"--committee-uid", "c2"}, wantErr: true},
		{name: "in another committee does not fail a --committee-uid run, which reads only its committee",
			args: []string{"--committee-uid", "c1"},
			written: map[string][]string{
				"missing-both": {model.DataIssueOrganizationMissing, model.DataIssueVotingStatusMissing},
			}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := &unreadableMemberReader{mockReader: dataIssuesReader(), unreadable: "c2"}
			mw := &mockMemberWriter{}
			_, err := runMemberDataIssues(t, r, mw, append([]string{"--dry-run=false"}, tt.args...)...)
			if tt.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
				assert.Equal(t, tt.written, dataIssuesByUID(mw.updated))
			}
			assert.Equal(t, tt.fullScans, r.fullScans, "--committee-uid must not scan every member")
		})
	}
}

func TestMemberDataIssuesStats_Count(t *testing.T) {
	since := time.Date(2026, 7, 9, 0, 0, 0, 0, time.UTC)
	before, after := since.Add(-time.Hour), since.Add(time.Hour)
	tests := []struct {
		name               string
		orgID              string
		created, updated   time.Time
		issues             []string
		placeholder        int
		createdSince       int
		updatedSince       int
		orgNotMemberByCode int
	}{
		{name: "placeholder, old", orgID: "0014100001NrJWnAAN", created: before, updated: before,
			issues: []string{model.DataIssueOrganizationNotMember}, placeholder: 1, orgNotMemberByCode: 1},
		{name: "created after since", orgID: dataIssuesUnknownOrg, created: after, updated: after,
			issues: []string{model.DataIssueOrganizationNotMember}, createdSince: 1, updatedSince: 1, orgNotMemberByCode: 1},
		{name: "updated after since", orgID: dataIssuesUnknownOrg, created: before, updated: after,
			issues: []string{model.DataIssueOrganizationNotMember}, updatedSince: 1, orgNotMemberByCode: 1},
		{name: "other codes are not broken down", orgID: "0014100001NrJWnAAN", created: after, updated: after,
			issues: []string{model.DataIssueVotingStatusMissing}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := &memberDataIssuesStats{byCode: map[string]int{}}
			member := dataIssuesCLIMember("m", "c", tt.orgID, "")
			member.CreatedAt, member.UpdatedAt = tt.created, tt.updated
			st.count(member, tt.issues, since)
			assert.Equal(t, tt.placeholder, st.orgNotMemberPlaceholder)
			assert.Equal(t, tt.createdSince, st.orgNotMemberCreatedSince)
			assert.Equal(t, tt.updatedSince, st.orgNotMemberUpdatedSince)
			assert.Equal(t, tt.orgNotMemberByCode, st.byCode[model.DataIssueOrganizationNotMember])
			assert.Equal(t, len(tt.issues), len(st.byCode))
		})
	}
}

// conflictOnceMemberWriter reports a revision conflict on its first UpdateMember call.
type conflictOnceMemberWriter struct {
	mockMemberWriter
	calls int
}

func (w *conflictOnceMemberWriter) UpdateMember(ctx context.Context, m *model.CommitteeMember, revision uint64) (*model.CommitteeMember, error) {
	w.calls++
	if w.calls == 1 {
		return nil, errors.NewConflict("committee member has been modified by another process")
	}
	return w.mockMemberWriter.UpdateMember(ctx, m, revision)
}

// votingDisablingWriter stores each written member back into the reader, and disables voting on c1
// as the first write lands, standing in for a voting-off refresh that skipped the member because its
// stored codes already matched the new settings.
type votingDisablingWriter struct {
	mockMemberWriter
	reader *mockReader
}

func (w *votingDisablingWriter) UpdateMember(ctx context.Context, m *model.CommitteeMember, revision uint64) (*model.CommitteeMember, error) {
	if len(w.updated) == 0 {
		w.reader.bases["c1"] = &model.CommitteeBase{UID: "c1"}
	}
	stored := *m
	w.reader.members[m.CommitteeUID] = []*model.CommitteeMember{&stored}
	return w.mockMemberWriter.UpdateMember(ctx, m, revision)
}

func TestMemberDataIssues_RecomputesWhenSettingsChangeAfterWrite(t *testing.T) {
	r := &mockReader{
		bases:    map[string]*model.CommitteeBase{"c1": {UID: "c1", EnableVoting: true}},
		settings: map[string]*model.CommitteeSettings{"c1": {UID: "c1"}},
		members:  map[string][]*model.CommitteeMember{"c1": {dataIssuesCLIMember("no-status", "c1", dataIssuesLiveOrg, "")}},
	}
	mw := &votingDisablingWriter{reader: r}
	orch := &stubCommitteeWriter{}
	err := (&memberDataIssuesSubcommand{}).Run(context.Background(), commands.RunContext{
		CommitteeReader:             r,
		CommitteeMemberWriter:       mw,
		CommitteeWriterOrchestrator: orch,
		B2BOrgResolver:              mock.NewMockB2BOrgResolver(dataIssuesLiveOrg),
		Args:                        []string{"--dry-run=false"},
	})
	require.NoError(t, err)
	require.Len(t, mw.updated, 2, "the write computed while voting was on is recomputed once voting is off")
	assert.Equal(t, []string{model.DataIssueVotingStatusMissing}, mw.updated[0].DataIssues)
	assert.Empty(t, mw.updated[1].DataIssues)
	assert.Empty(t, r.members["c1"][0].DataIssues)
	assert.Len(t, orch.indexed, 2)
}

func TestMemberDataIssues_ReindexRefusedWhileAuditing(t *testing.T) {
	run := func(args ...string) error {
		return (&memberDataIssuesSubcommand{}).Run(context.Background(), commands.RunContext{
			CommitteeReader:             dataIssuesReader(),
			CommitteeMemberWriter:       &mockMemberWriter{},
			CommitteeWriterOrchestrator: &stubCommitteeWriter{},
			B2BOrgResolver:              mock.NewMockB2BOrgResolver(dataIssuesLiveOrg),
			AuditEnabled:                true,
			Args:                        args,
		})
	}
	var validation errors.Validation
	require.ErrorAs(t, run("--dry-run=false", "--reindex"), &validation)
	require.ErrorAs(t, run("--reindex"), &validation)
	require.NoError(t, run("--dry-run=false"), "changed members are still written; the audited store captures their projection")
}

// updatedSinceScanReader returns, from GetMember, a copy of the member updated after the scan read it.
type updatedSinceScanReader struct{ *mockReader }

func (r *updatedSinceScanReader) GetMember(ctx context.Context, uid string) (*model.CommitteeMember, uint64, error) {
	member, revision, err := r.mockReader.GetMember(ctx, uid)
	if err != nil {
		return nil, 0, err
	}
	updated := *member
	updated.JobTitle = "Updated Since Scan"
	return &updated, revision + 1, nil
}

func TestMemberDataIssues_ReindexPublishesFreshMember(t *testing.T) {
	r := &updatedSinceScanReader{mockReader: &mockReader{
		bases:    map[string]*model.CommitteeBase{"c1": {UID: "c1", EnableVoting: true}},
		settings: map[string]*model.CommitteeSettings{"c1": {UID: "c1"}},
		members:  map[string][]*model.CommitteeMember{"c1": {dataIssuesCLIMember("compliant", "c1", dataIssuesLiveOrg, "Voting Rep")}},
	}}
	orch := &stubCommitteeWriter{}
	err := (&memberDataIssuesSubcommand{}).Run(context.Background(), commands.RunContext{
		CommitteeReader:             r,
		CommitteeMemberWriter:       &mockMemberWriter{},
		CommitteeWriterOrchestrator: orch,
		B2BOrgResolver:              mock.NewMockB2BOrgResolver(dataIssuesLiveOrg),
		Args:                        []string{"--dry-run=false", "--reindex"},
	})
	require.NoError(t, err)
	require.Len(t, orch.indexed, 1)
	assert.Equal(t, "Updated Since Scan", orch.indexed[0].JobTitle, "the re-index carries the member as stored now, not the scan-time copy")
}

func TestMemberDataIssues_WritePathLookupIsThrottled(t *testing.T) {
	r := &mockReader{
		bases:    map[string]*model.CommitteeBase{"c1": {UID: "c1", EnableVoting: true}},
		settings: map[string]*model.CommitteeSettings{"c1": {UID: "c1"}},
		members:  map[string][]*model.CommitteeMember{"c1": {dataIssuesCLIMember("no-status", "c1", dataIssuesUnknownOrg, "")}},
	}
	resolver := mock.NewMockB2BOrgResolver()
	resolver.Errors[dataIssuesUnknownOrg] = stderrors.New("member-service unavailable")
	const pause = 20 * time.Millisecond
	start := time.Now()
	err := (&memberDataIssuesSubcommand{}).Run(context.Background(), commands.RunContext{
		CommitteeReader:             r,
		CommitteeMemberWriter:       &mockMemberWriter{},
		CommitteeWriterOrchestrator: &stubCommitteeWriter{},
		B2BOrgResolver:              resolver,
		Args:                        []string{"--dry-run=false", "--sleep", pause.String()},
	})
	require.NoError(t, err)
	assert.Equal(t, 2, resolver.Calls[dataIssuesUnknownOrg], "the scan and the write path both look the failed id up")
	assert.GreaterOrEqual(t, time.Since(start), 2*pause, "each lookup of the failed id is followed by --sleep")
}

// votingEnablingReader enables voting on c1 after the scan's one read of it, standing in for a
// settings change during the run whose refresh failed for a member the scan visits later.
type votingEnablingReader struct{ *mockReader }

func (r *votingEnablingReader) GetBase(ctx context.Context, uid string) (*model.CommitteeBase, uint64, error) {
	base, revision, err := r.mockReader.GetBase(ctx, uid)
	if uid == "c1" {
		r.bases["c1"] = &model.CommitteeBase{UID: "c1", EnableVoting: true}
	}
	return base, revision, err
}

func TestMemberDataIssues_SettingsChangeDuringScanFailsTheRun(t *testing.T) {
	for _, dryRun := range []string{"--dry-run=true", "--dry-run=false"} {
		t.Run(dryRun, func(t *testing.T) {
			r := &votingEnablingReader{mockReader: &mockReader{
				bases:    map[string]*model.CommitteeBase{"c1": {UID: "c1"}, "c2": {UID: "c2"}},
				settings: map[string]*model.CommitteeSettings{"c1": {UID: "c1"}, "c2": {UID: "c2"}},
				members: map[string][]*model.CommitteeMember{
					"c1": {dataIssuesCLIMember("no-status", "c1", dataIssuesLiveOrg, "")},
					"c2": {dataIssuesCLIMember("compliant", "c2", dataIssuesLiveOrg, "")},
				},
			}}
			mw := &mockMemberWriter{}
			_, err := runMemberDataIssues(t, r, mw, dryRun)
			var unavailable errors.ServiceUnavailable
			require.ErrorAs(t, err, &unavailable, "the member skipped as current against voting-off settings is not reported current")
			assert.Contains(t, err.Error(), "--committee-uid for: c1")
			assert.NotContains(t, err.Error(), "c2")
			assert.Empty(t, mw.updated)
		})
	}
}

// votingSequenceReader returns c1 with enable_voting set from votingByRead, one entry per GetBase
// call; the last entry repeats.
type votingSequenceReader struct {
	*mockReader
	votingByRead []bool
	reads        int
}

func (r *votingSequenceReader) GetBase(ctx context.Context, uid string) (*model.CommitteeBase, uint64, error) {
	if uid == "c1" {
		r.bases["c1"] = &model.CommitteeBase{UID: "c1", EnableVoting: r.votingByRead[min(r.reads, len(r.votingByRead)-1)]}
		r.reads++
	}
	return r.mockReader.GetBase(ctx, uid)
}

func TestMemberDataIssues_SettingsChangeAfterStoreFindsMemberCurrentFailsTheRun(t *testing.T) {
	for _, extra := range []string{"--reindex=false", "--reindex=true"} {
		t.Run(extra, func(t *testing.T) {
			// The scan reads voting on, so the member's empty stored codes look stale. store's fresh read
			// sees voting off and finds them current, then voting is enabled again before the post-scan check.
			r := &votingSequenceReader{
				mockReader: &mockReader{
					bases:    map[string]*model.CommitteeBase{"c1": {UID: "c1"}},
					settings: map[string]*model.CommitteeSettings{"c1": {UID: "c1"}},
					members:  map[string][]*model.CommitteeMember{"c1": {dataIssuesCLIMember("missing-both", "c1", "", "")}},
				},
				votingByRead: []bool{true, false, true},
			}
			mw := &mockMemberWriter{}
			_, err := runMemberDataIssues(t, r, mw, "--dry-run=false", "--member-uid", "missing-both", extra)
			var unavailable errors.ServiceUnavailable
			require.ErrorAs(t, err, &unavailable, "the member store found current against voting-off settings is not reported current")
			assert.Contains(t, err.Error(), "--committee-uid for: c1")
			assert.Empty(t, mw.updated)
		})
	}
}

func TestMemberDataIssues_SettingsChangeAfterWriteCheckFailsTheRun(t *testing.T) {
	// The scan, store's fresh read and its post-write check all read voting on, so the member is
	// written with voting_status_missing. Voting is disabled before the post-scan check.
	r := &votingSequenceReader{
		mockReader: &mockReader{
			bases:    map[string]*model.CommitteeBase{"c1": {UID: "c1"}},
			settings: map[string]*model.CommitteeSettings{"c1": {UID: "c1"}},
			members:  map[string][]*model.CommitteeMember{"c1": {dataIssuesCLIMember("no-status", "c1", dataIssuesLiveOrg, "")}},
		},
		votingByRead: []bool{true, true, true, false},
	}
	mw := &mockMemberWriter{}
	_, err := runMemberDataIssues(t, r, mw, "--dry-run=false", "--member-uid", "no-status")
	var unavailable errors.ServiceUnavailable
	require.ErrorAs(t, err, &unavailable, "the member written against voting-on settings is not reported current")
	assert.Contains(t, err.Error(), "--committee-uid for: c1")
	require.Len(t, mw.updated, 1)
	assert.Equal(t, []string{model.DataIssueVotingStatusMissing}, mw.updated[0].DataIssues)
}

func TestRecordSnapshot_KeepsOnePerSettingsChange(t *testing.T) {
	// settings is one committee read: enable_voting and business_email_required.
	type settings struct{ voting, businessEmail bool }
	tests := []struct {
		name  string
		reads []settings
		want  []settings
	}{
		{
			name:  "enable_voting changes",
			reads: []settings{{true, false}, {true, false}, {true, false}, {false, false}, {false, false}, {true, false}},
			want:  []settings{{true, false}, {false, false}, {true, false}},
		},
		{
			name:  "business_email_required changes",
			reads: []settings{{false, false}, {false, true}, {false, true}, {false, false}},
			want:  []settings{{false, false}, {false, true}, {false, false}},
		},
		{
			name:  "both change",
			reads: []settings{{true, true}, {true, true}, {false, true}, {false, false}, {false, false}},
			want:  []settings{{true, true}, {false, true}, {false, false}},
		},
		{
			name:  "repeated reads add no snapshot",
			reads: []settings{{true, true}, {true, true}, {true, true}},
			want:  []settings{{true, true}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			decidedAgainst := map[string][]*model.Committee{}
			for _, read := range tt.reads {
				recordSnapshot(decidedAgainst, "c1", &model.Committee{
					CommitteeBase:     model.CommitteeBase{UID: "c1", EnableVoting: read.voting},
					CommitteeSettings: &model.CommitteeSettings{UID: "c1", BusinessEmailRequired: read.businessEmail},
				})
			}
			var got []settings
			for _, snapshot := range decidedAgainst["c1"] {
				got = append(got, settings{snapshot.EnableVoting, snapshot.BusinessEmailRequired})
			}
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestMemberDataIssues_OrphanedMembersAreSkipped(t *testing.T) {
	tests := []struct {
		name        string
		args        []string
		wantUpdated map[string][]string
	}{
		{
			name:        "dry run",
			args:        nil,
			wantUpdated: map[string][]string{},
		},
		{
			name:        "full scan",
			args:        []string{"--dry-run=false"},
			wantUpdated: map[string][]string{"no-status": {model.DataIssueVotingStatusMissing}},
		},
		{
			name:        "the orphan's committee",
			args:        []string{"--dry-run=false", "--committee-uid", "deleted"},
			wantUpdated: map[string][]string{},
		},
		{
			name:        "the orphan",
			args:        []string{"--dry-run=false", "--member-uid", "orphan"},
			wantUpdated: map[string][]string{},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Committee "deleted" is gone, as the kv and dual modes leave it: its member is still stored.
			r := &mockReader{
				bases:    map[string]*model.CommitteeBase{"c1": {UID: "c1", EnableVoting: true}},
				settings: map[string]*model.CommitteeSettings{"c1": {UID: "c1"}},
				baseErr:  map[string]error{"deleted": errors.NewNotFound("committee not found")},
				members: map[string][]*model.CommitteeMember{
					"c1":      {dataIssuesCLIMember("no-status", "c1", dataIssuesLiveOrg, "")},
					"deleted": {dataIssuesCLIMember("orphan", "deleted", "", "")},
				},
			}
			mw := &mockMemberWriter{}
			_, err := runMemberDataIssues(t, r, mw, tt.args...)
			require.NoError(t, err, "a member of a deleted committee does not fail the run")
			assert.Equal(t, tt.wantUpdated, dataIssuesByUID(mw.updated))
		})
	}
}

func TestMemberDataIssues_CommitteeReadFailureFailsTheRun(t *testing.T) {
	r := &mockReader{
		baseErr: map[string]error{"c1": errors.NewUnexpected("storage unavailable")},
		members: map[string][]*model.CommitteeMember{"c1": {dataIssuesCLIMember("no-status", "c1", dataIssuesLiveOrg, "")}},
	}
	_, err := runMemberDataIssues(t, r, &mockMemberWriter{}, "--dry-run=false")
	require.Error(t, err, "only a committee that is gone is skipped")
}

// deletingReader deletes committee "c1" after its first allowedReads committee reads, as a committee
// deleted while the run is in progress.
type deletingReader struct {
	*mockReader
	allowedReads int
	reads        int
}

func (r *deletingReader) GetBase(ctx context.Context, uid string) (*model.CommitteeBase, uint64, error) {
	if uid == "c1" {
		r.reads++
		if r.reads > r.allowedReads {
			return nil, 0, errors.NewNotFound("committee not found")
		}
	}
	return r.mockReader.GetBase(ctx, uid)
}

func TestMemberDataIssues_CommitteeDeletedDuringTheRunIsSkipped(t *testing.T) {
	tests := []struct {
		name         string
		member       *model.CommitteeMember
		allowedReads int
		wantUpdated  map[string][]string
	}{
		{
			// The scan reads the committee; store's fresh read finds it gone before writing.
			name:         "deleted before the write",
			member:       dataIssuesCLIMember("no-status", "c1", dataIssuesLiveOrg, ""),
			allowedReads: 1,
			wantUpdated:  map[string][]string{},
		},
		{
			// The write lands; the settings re-check after it finds the committee gone.
			name:         "deleted after the write",
			member:       dataIssuesCLIMember("no-status", "c1", dataIssuesLiveOrg, ""),
			allowedReads: 2,
			wantUpdated:  map[string][]string{"no-status": {model.DataIssueVotingStatusMissing}},
		},
		{
			// The member is already current; the post-scan settings check finds the committee gone.
			name:         "deleted before the post-scan check",
			member:       dataIssuesCLIMember("current", "c1", dataIssuesLiveOrg, "Voting Rep"),
			allowedReads: 1,
			wantUpdated:  map[string][]string{},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := &deletingReader{
				mockReader: &mockReader{
					bases:    map[string]*model.CommitteeBase{"c1": {UID: "c1", EnableVoting: true}},
					settings: map[string]*model.CommitteeSettings{"c1": {UID: "c1"}},
					members:  map[string][]*model.CommitteeMember{"c1": {tt.member}},
				},
				allowedReads: tt.allowedReads,
			}
			mw := &mockMemberWriter{}
			err := (&memberDataIssuesSubcommand{}).Run(context.Background(), commands.RunContext{
				CommitteeReader:             r,
				CommitteeMemberWriter:       mw,
				CommitteeWriterOrchestrator: &stubCommitteeWriter{},
				B2BOrgResolver:              mock.NewMockB2BOrgResolver(dataIssuesLiveOrg),
				Args:                        []string{"--dry-run=false"},
			})
			require.NoError(t, err, "a committee deleted during the run leaves orphans, not failures")
			assert.Equal(t, tt.wantUpdated, dataIssuesByUID(mw.updated))
			assert.Greater(t, r.reads, tt.allowedReads, "the committee was read after its deletion")
		})
	}
}
