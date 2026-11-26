// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package sync

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/linuxfoundation/lfx-v2-committee-service/cmd/committee-cli/commands"
	"github.com/linuxfoundation/lfx-v2-committee-service/internal/domain/model"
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

func runMemberDataIssues(t *testing.T, r *mockReader, mw *mockMemberWriter, args ...string) (*stubCommitteeWriter, error) {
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
