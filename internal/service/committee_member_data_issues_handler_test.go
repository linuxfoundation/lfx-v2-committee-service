// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/linuxfoundation/lfx-v2-committee-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-committee-service/internal/infrastructure/mock"
	"github.com/linuxfoundation/lfx-v2-committee-service/pkg/constants"
)

const refreshCommitteeUID = "committee-refresh"

func refreshMember(uid, orgID, votingStatus string, stored ...string) *model.CommitteeMember {
	return &model.CommitteeMember{CommitteeMemberBase: model.CommitteeMemberBase{
		UID:          uid,
		CommitteeUID: refreshCommitteeUID,
		Email:        uid + "@example.com",
		FirstName:    "First",
		LastName:     "Last",
		Organization: model.CommitteeMemberOrganization{ID: orgID},
		Voting:       model.CommitteeMemberVotingInfo{Status: votingStatus},
		DataIssues:   stored,
	}}
}

// newRefreshHandler stores the committee and members and returns a handler wired to the real
// storage writer and a spy orchestrator that records index-only publishes.
func newRefreshHandler(t *testing.T, enableVoting, businessEmailRequired bool, members ...*model.CommitteeMember) (*mock.MockRepository, *spyCommitteeWriterOrchestrator, *committeeMemberHandler) {
	t.Helper()
	repo := mock.NewMockRepository()
	repo.ClearAll()
	repo.AddCommittee(&model.Committee{
		CommitteeBase:     model.CommitteeBase{UID: refreshCommitteeUID, Name: "Committee", Category: "Board", EnableVoting: enableVoting},
		CommitteeSettings: &model.CommitteeSettings{UID: refreshCommitteeUID, BusinessEmailRequired: businessEmailRequired},
	})
	for _, m := range members {
		repo.AddCommitteeMember(refreshCommitteeUID, m)
	}
	spy := &spyCommitteeWriterOrchestrator{}
	handler := NewCommitteeMemberHandler(
		NewCommitteeReaderOrchestrator(WithCommitteeReader(repo)),
		spy,
		mock.NewMockCommitteeWriter(repo),
		mock.NewMockCommitteePublisher(),
	).(*committeeMemberHandler)
	return repo, spy, handler
}

func storedDataIssues(t *testing.T, repo *mock.MockRepository, uid string) []string {
	t.Helper()
	member, _, err := repo.GetMember(context.Background(), uid)
	require.NoError(t, err)
	return member.DataIssues
}

func indexedUIDs(spy *spyCommitteeWriterOrchestrator) []string {
	var uids []string
	for _, m := range spy.indexedMembers {
		uids = append(uids, m.UID)
	}
	return uids
}

func TestHandleCommitteeUpdated_VotingToggleRefreshesDataIssues(t *testing.T) {
	const liveOrg = "001B000000IqhSLIAZ"
	tests := []struct {
		name        string
		oldVoting   bool
		newVoting   bool
		members     []*model.CommitteeMember
		wantIndexed []string
		wantStored  map[string][]string
	}{
		{
			name:      "turning voting on flags members without organization or status",
			oldVoting: false,
			newVoting: true,
			members: []*model.CommitteeMember{
				refreshMember("missing-both", "", ""),
				refreshMember("compliant", liveOrg, "Voting Rep"),
				refreshMember("not-member", liveOrg, "Voting Rep", model.DataIssueOrganizationNotMember),
			},
			wantIndexed: []string{"missing-both"},
			wantStored: map[string][]string{
				"missing-both": {model.DataIssueOrganizationMissing, model.DataIssueVotingStatusMissing},
				"compliant":    nil,
				"not-member":   {model.DataIssueOrganizationNotMember},
			},
		},
		{
			name:      "turning voting off clears the settings-dependent codes and keeps organization_not_member",
			oldVoting: true,
			newVoting: false,
			members: []*model.CommitteeMember{
				refreshMember("flagged", liveOrg, "", model.DataIssueOrganizationNotMember, model.DataIssueVotingStatusMissing),
			},
			wantIndexed: []string{"flagged"},
			wantStored:  map[string][]string{"flagged": {model.DataIssueOrganizationNotMember}},
		},
		{
			name:      "an unchanged voting setting does nothing",
			oldVoting: true,
			newVoting: true,
			members:   []*model.CommitteeMember{refreshMember("missing-both", "", "")},
			wantStored: map[string][]string{
				"missing-both": nil,
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo, spy, handler := newRefreshHandler(t, tt.newVoting, false, tt.members...)
			oldBase := &model.CommitteeBase{UID: refreshCommitteeUID, Name: "Committee", Category: "Board", EnableVoting: tt.oldVoting}
			newBase := &model.CommitteeBase{UID: refreshCommitteeUID, Name: "Committee", Category: "Board", EnableVoting: tt.newVoting}

			msg := newMockTransportMessenger(constants.CommitteeUpdatedSubject, buildCommitteeUpdatedMsg(refreshCommitteeUID, oldBase, newBase))
			_, err := handler.HandleCommitteeUpdated(context.Background(), msg)
			require.NoError(t, err)

			assert.Zero(t, spy.updateMemberCalls, "a settings refresh never goes through the validated update")
			assert.ElementsMatch(t, tt.wantIndexed, indexedUIDs(spy))
			for uid, want := range tt.wantStored {
				assert.Equal(t, want, storedDataIssues(t, repo, uid), uid)
			}
		})
	}
}

func buildSettingsDataIssuesMsg(t *testing.T, oldRequired, newRequired bool) []byte {
	t.Helper()
	event := model.CommitteeEvent{Data: model.CommitteeSettingsUpdateEventData{
		CommitteeUID: refreshCommitteeUID,
		OldSettings:  &model.CommitteeSettings{UID: refreshCommitteeUID, BusinessEmailRequired: oldRequired},
		Settings:     &model.CommitteeSettings{UID: refreshCommitteeUID, BusinessEmailRequired: newRequired},
	}}
	raw, err := json.Marshal(event)
	require.NoError(t, err)
	return raw
}

func TestHandleCommitteeSettingsDataIssues(t *testing.T) {
	tests := []struct {
		name        string
		oldRequired bool
		newRequired bool
		stored      []string
		wantIndexed bool
		wantStored  []string
	}{
		{
			name:        "turning business email required on flags a member without organization",
			newRequired: true,
			wantIndexed: true,
			wantStored:  []string{model.DataIssueOrganizationMissing},
		},
		{
			name:        "turning it off clears the flag",
			oldRequired: true,
			stored:      []string{model.DataIssueOrganizationMissing},
			wantIndexed: true,
		},
		{
			name:        "an unchanged setting does nothing",
			oldRequired: true,
			newRequired: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo, spy, handler := newRefreshHandler(t, false, tt.newRequired, refreshMember("member", "", "", tt.stored...))

			msg := newMockTransportMessenger(constants.CommitteeSettingsUpdatedSubject, buildSettingsDataIssuesMsg(t, tt.oldRequired, tt.newRequired))
			_, err := handler.HandleCommitteeSettingsDataIssues(context.Background(), msg)
			require.NoError(t, err)

			assert.Equal(t, tt.wantIndexed, len(spy.indexedMembers) == 1)
			assert.Equal(t, tt.wantStored, storedDataIssues(t, repo, "member"))
			for _, authorization := range spy.indexAuthorizations {
				assert.Equal(t, "Bearer lfx-v2-committee-service", authorization, "the re-index carries the service identity")
			}
		})
	}
}

// TestRefreshMemberDataIssues_RestartsWhenSettingsChangeDuringPass covers a concurrent change to the
// other setting: the voting-off refresh computes against business_email_required=false, and the
// setting turns on after its member write. Without the restart, the refresh would leave the member
// without organization_missing.
func TestRefreshMemberDataIssues_RestartsWhenSettingsChangeDuringPass(t *testing.T) {
	tests := []struct {
		name        string
		changes     int
		wantErr     bool
		wantStored  []string
		wantIndexed int
	}{
		{
			name:        "a change during the first pass starts one more pass against the current settings",
			changes:     1,
			wantStored:  []string{model.DataIssueOrganizationMissing},
			wantIndexed: 2,
		},
		{
			name:        "settings that keep changing stop after the pass limit with a retryable error",
			changes:     maxDataIssueRefreshPasses,
			wantErr:     true,
			wantIndexed: maxDataIssueRefreshPasses,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo, spy, handler := newRefreshHandler(t, false, false,
				refreshMember("member", "", "", model.DataIssueOrganizationMissing, model.DataIssueVotingStatusMissing))

			businessEmailRequired := false
			changes := 0
			spy.onPublishMemberIndex = func() {
				if changes == tt.changes {
					return
				}
				changes++
				businessEmailRequired = !businessEmailRequired
				repo.AddCommittee(&model.Committee{
					CommitteeBase:     model.CommitteeBase{UID: refreshCommitteeUID, Name: "Committee", Category: "Board"},
					CommitteeSettings: &model.CommitteeSettings{UID: refreshCommitteeUID, BusinessEmailRequired: businessEmailRequired},
				})
			}

			err := handler.refreshMemberDataIssues(context.Background(), refreshCommitteeUID)
			if tt.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
				assert.Equal(t, tt.wantStored, storedDataIssues(t, repo, "member"))
			}
			assert.Len(t, spy.indexedMembers, tt.wantIndexed)
		})
	}
}

func TestHandleCommitteeSettingsDataIssues_IgnoresUndecodableEvents(t *testing.T) {
	_, spy, handler := newRefreshHandler(t, false, true, refreshMember("member", "", ""))
	_, err := handler.HandleCommitteeSettingsDataIssues(context.Background(), newMockTransportMessenger(constants.CommitteeSettingsUpdatedSubject, []byte("not-json")))
	require.NoError(t, err)
	assert.Empty(t, spy.indexedMembers)
}

func TestPromoteEmailOnlyMemberUsername_IsInternalWrite(t *testing.T) {
	repo := mock.NewMockRepository()
	repo.ClearAll()
	repo.AddCommittee(&model.Committee{
		CommitteeBase:     model.CommitteeBase{UID: refreshCommitteeUID, Name: "Committee", Category: "Board", EnableVoting: true},
		CommitteeSettings: &model.CommitteeSettings{UID: refreshCommitteeUID},
	})
	member := refreshMember("email-only", "", "")
	member.Email = "first.last@example.com"
	repo.AddCommitteeMember(refreshCommitteeUID, member)

	spy := &spyCommitteeWriterOrchestrator{}
	handler := NewUserEventHandler(NewCommitteeReaderOrchestrator(WithCommitteeReader(repo)), spy, nil)

	require.NoError(t, handler.promoteEmailOnlyMemberUsername(context.Background(), refreshCommitteeUID, "email-only", "first-last", "first.last@example.com"))
	require.Equal(t, 1, spy.updateMemberCalls)
	assert.Equal(t, []bool{true}, spy.capturedInternalWrites, "promotion must not fail on the member's pre-existing data issues")
}
