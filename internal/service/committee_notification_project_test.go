// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"testing"

	"github.com/linuxfoundation/lfx-v2-committee-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-committee-service/internal/domain/port"
	"github.com/linuxfoundation/lfx-v2-committee-service/internal/infrastructure/mock"
	"github.com/linuxfoundation/lfx-v2-committee-service/pkg/constants"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const projectCommitteeUID = "committee-formation"

// newProjectNotificationHandler returns a handler over a repository holding a
// "Formation Group" committee. liveName is what the project service reports
// (empty makes the lookup fail); storedName is the name saved on the committee.
func newProjectNotificationHandler(liveName, storedName string) (port.CommitteeNotificationHandler, *mockEmailSender, *mockInviteSender) {
	// The mock repository is shared, so the project UID follows the live name to
	// keep one case's project lookup out of the next.
	projectUID := "project-formation-" + liveName
	repo := mock.NewMockRepository()
	repo.AddCommittee(&model.Committee{
		CommitteeBase: model.CommitteeBase{
			UID:         projectCommitteeUID,
			ProjectUID:  projectUID,
			ProjectName: storedName,
			Name:        "Formation Group",
		},
	})
	if liveName != "" {
		repo.AddProjectName(projectUID, liveName)
	}
	reader := NewCommitteeReaderOrchestrator(WithCommitteeReader(mock.NewMockCommitteeReaderWriter(repo)))

	emails := &mockEmailSender{}
	invites := &mockInviteSender{}
	h := NewCommitteeNotificationHandler(reader, nil, nil, emails, invites, nil, nil,
		"https://app.dev.lfx.dev", mock.NewMockProjectRetriever(repo))
	return h, emails, invites
}

func projectTestMember(username, liveName string) *model.CommitteeMember {
	return &model.CommitteeMember{
		CommitteeMemberBase: model.CommitteeMemberBase{
			UID:           "member-formation",
			Username:      username,
			Email:         "first.last@example.com",
			FirstName:     "First",
			LastName:      "Last",
			CommitteeUID:  projectCommitteeUID,
			CommitteeName: "Formation Group",
			ProjectUID:    "project-formation-" + liveName,
		},
	}
}

func projectTestSettings(t *testing.T, oldWriters, newWriters []model.CommitteeUser, newAuditors ...model.CommitteeUser) []byte {
	t.Helper()
	return buildSettingsUpdatedPayload(t, &model.CommitteeSettingsUpdateEventData{
		CommitteeUID:  projectCommitteeUID,
		CommitteeName: "Formation Group",
		OldSettings:   &model.CommitteeSettings{Writers: oldWriters},
		Settings:      &model.CommitteeSettings{Writers: newWriters, Auditors: newAuditors},
	})
}

func TestGroupInvitesNameTheProject(t *testing.T) {
	ctx := context.Background()
	emailOnly := model.CommitteeUser{Email: "first.last@example.com", Name: "First Last"}

	paths := map[string]func(t *testing.T, h port.CommitteeNotificationHandler, live string){
		"member invite": func(t *testing.T, h port.CommitteeNotificationHandler, live string) {
			msg := newMockTransportMessenger(constants.CommitteeMemberCreatedSubject,
				buildMemberCreatedPayload(t, projectTestMember("", live)))
			_, err := h.HandleCommitteeMemberCreated(ctx, msg)
			require.NoError(t, err)
		},
		"settings invite": func(t *testing.T, h port.CommitteeNotificationHandler, _ string) {
			msg := newMockTransportMessenger(constants.CommitteeSettingsUpdatedSubject,
				projectTestSettings(t, nil, []model.CommitteeUser{emailOnly}))
			_, err := h.HandleCommitteeSettingsUpdated(ctx, msg)
			require.NoError(t, err)
		},
	}
	names := []struct {
		name, live, stored, want string
	}{
		{"live project name", "Example Project", "Old Name", "Example Project Formation"},
		{"lookup fails, stored name used", "", "Stored Project", "Stored Project Formation"},
		{"no project name known", "", "", "Formation"},
	}

	for path, run := range paths {
		for _, n := range names {
			t.Run(path+"/"+n.name, func(t *testing.T) {
				h, _, invites := newProjectNotificationHandler(n.live, n.stored)
				run(t, h, n.live)

				require.Len(t, invites.calls, 1)
				require.NotNil(t, invites.calls[0].Resource)
				assert.Equal(t, n.want, invites.calls[0].Resource.Name)
				// invite-service prints Type after Name, and other services filter
				// accept events on it, so it stays "group".
				assert.Equal(t, "group", invites.calls[0].Resource.Type)
			})
		}
	}
}

func TestGroupRoleEmailsNameTheProject(t *testing.T) {
	ctx := context.Background()
	user := model.CommitteeUser{Username: "first-last", Email: "first.last@example.com", Name: "First Last"}
	settings := func(payload func(t *testing.T) []byte) func(*testing.T, port.CommitteeNotificationHandler) {
		return func(t *testing.T, h port.CommitteeNotificationHandler) {
			msg := newMockTransportMessenger(constants.CommitteeSettingsUpdatedSubject, payload(t))
			_, err := h.HandleCommitteeSettingsUpdated(ctx, msg)
			require.NoError(t, err)
		}
	}

	paths := map[string]func(*testing.T, port.CommitteeNotificationHandler){
		"member added": func(t *testing.T, h port.CommitteeNotificationHandler) {
			msg := newMockTransportMessenger(constants.CommitteeMemberCreatedSubject,
				buildMemberCreatedPayload(t, projectTestMember("first-last", "Example Project")))
			_, err := h.HandleCommitteeMemberCreated(ctx, msg)
			require.NoError(t, err)
		},
		"member removed": func(t *testing.T, h port.CommitteeNotificationHandler) {
			msg := newMockTransportMessenger(constants.CommitteeMemberDeletedSubject,
				buildMemberDeletedPayload(t, projectTestMember("first-last", "Example Project")))
			_, err := h.HandleCommitteeMemberDeleted(ctx, msg)
			require.NoError(t, err)
		},
		"role added": settings(func(t *testing.T) []byte {
			return projectTestSettings(t, nil, []model.CommitteeUser{user})
		}),
		"role changed": settings(func(t *testing.T) []byte {
			return projectTestSettings(t, []model.CommitteeUser{user}, nil, user)
		}),
		"role removed": settings(func(t *testing.T) []byte {
			return projectTestSettings(t, []model.CommitteeUser{user}, nil)
		}),
	}

	for path, run := range paths {
		t.Run(path, func(t *testing.T) {
			h, emails, _ := newProjectNotificationHandler("Example Project", "")
			run(t, h)

			require.Len(t, emails.calls, 1)
			email := emails.calls[0]
			assert.Contains(t, email.Subject, "the Formation Group in Example Project")
			assert.Contains(t, email.HTML, "<strong>Formation Group</strong> in <strong>Example Project</strong>")
			assert.Contains(t, email.Text, "the Formation Group in Example Project")
			for _, part := range []string{email.Subject, email.HTML, email.Text} {
				assert.NotContains(t, part, "Group group")
				assert.NotContains(t, part, "Group committee")
			}
		})
	}
}

// hangingProjectReader never answers, like an unresponsive project service.
type hangingProjectReader struct{ port.ProjectReader }

func (hangingProjectReader) Name(ctx context.Context, _ string) (string, error) {
	<-ctx.Done()
	return "", ctx.Err()
}

// deadlineCommitteeReader refuses reads on an expired context, as the KV store does.
type deadlineCommitteeReader struct{ CommitteeReader }

func (r deadlineCommitteeReader) GetBase(ctx context.Context, uid string) (*model.CommitteeBase, uint64, error) {
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}
	return r.CommitteeReader.GetBase(ctx, uid)
}

// A timed-out project lookup must leave time to read the stored name, even on
// the member-invite path where every lookup shares one budget.
func TestMemberInviteUsesStoredProjectNameWhenLookupHangs(t *testing.T) {
	repo := mock.NewMockRepository()
	repo.AddCommittee(&model.Committee{
		CommitteeBase: model.CommitteeBase{
			UID:         projectCommitteeUID,
			ProjectName: "Stored Project",
			Name:        "Formation Group",
		},
	})
	reader := deadlineCommitteeReader{NewCommitteeReaderOrchestrator(
		WithCommitteeReader(mock.NewMockCommitteeReaderWriter(repo)))}
	invites := &mockInviteSender{}
	h := NewCommitteeNotificationHandler(reader, nil, nil, nil, invites, nil, nil,
		"https://app.dev.lfx.dev", hangingProjectReader{})

	msg := newMockTransportMessenger(constants.CommitteeMemberCreatedSubject,
		buildMemberCreatedPayload(t, projectTestMember("", "hanging")))
	_, err := h.HandleCommitteeMemberCreated(context.Background(), msg)
	require.NoError(t, err)

	require.Len(t, invites.calls, 1)
	require.NotNil(t, invites.calls[0].Resource)
	assert.Equal(t, "Stored Project Formation", invites.calls[0].Resource.Name)
}

// A blank stored name is no name: the bodies must not render an empty "in".
func TestGroupRoleEmailIgnoresBlankStoredProjectName(t *testing.T) {
	h, emails, _ := newProjectNotificationHandler("", "   ")

	msg := newMockTransportMessenger(constants.CommitteeMemberCreatedSubject,
		buildMemberCreatedPayload(t, projectTestMember("first-last", "")))
	_, err := h.HandleCommitteeMemberCreated(context.Background(), msg)
	require.NoError(t, err)

	require.Len(t, emails.calls, 1)
	assert.Contains(t, emails.calls[0].Text, "on the Formation Group in LFX Self-Serve.")
	assert.Contains(t, emails.calls[0].HTML, "<strong>Formation Group</strong> in LFX Self-Serve.")
}
