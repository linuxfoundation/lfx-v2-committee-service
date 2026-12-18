// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	fgatypes "github.com/linuxfoundation/lfx-v2-fga-sync/pkg/types"

	"github.com/linuxfoundation/lfx-v2-committee-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-committee-service/internal/domain/port"
	"github.com/linuxfoundation/lfx-v2-committee-service/internal/infrastructure/mock"
	"github.com/linuxfoundation/lfx-v2-committee-service/pkg/constants"
	errs "github.com/linuxfoundation/lfx-v2-committee-service/pkg/errors"
)

func TestPublicCommitteeDisplayNameFallback(t *testing.T) {
	for _, tc := range []struct {
		name            string
		existing        model.CommitteeBase
		updated         model.CommitteeBase
		wantDisplayName string
	}{
		{
			name:            "publish and rename uses new name",
			existing:        model.CommitteeBase{Name: "Old Group"},
			updated:         model.CommitteeBase{Name: "New Group", Public: true},
			wantDisplayName: "New Group",
		},
		{
			name:            "rename follows auto-filled display name",
			existing:        model.CommitteeBase{Name: "Old Group", Public: true, DisplayName: "Old Group"},
			updated:         model.CommitteeBase{Name: "New Group", Public: true},
			wantDisplayName: "New Group",
		},
		{
			name:            "publishing without rename uses name",
			existing:        model.CommitteeBase{Name: "Group"},
			updated:         model.CommitteeBase{Name: "Group", Public: true},
			wantDisplayName: "Group",
		},
		{
			name:            "preserve existing display name",
			existing:        model.CommitteeBase{Name: "Old Group", DisplayName: "Alias"},
			updated:         model.CommitteeBase{Name: "New Group", Public: true},
			wantDisplayName: "Alias",
		},
		{
			name:            "explicit display name wins",
			existing:        model.CommitteeBase{Name: "Old Group"},
			updated:         model.CommitteeBase{Name: "New Group", Public: true, DisplayName: "Chosen Alias"},
			wantDisplayName: "Chosen Alias",
		},
		{
			name:            "explicit old name overrides auto-filled rename fallback",
			existing:        model.CommitteeBase{Name: "Old Group", Public: true, DisplayName: "Old Group"},
			updated:         model.CommitteeBase{Name: "New Group", Public: true, DisplayName: "Old Group"},
			wantDisplayName: "Old Group",
		},
		{
			name:     "private committee remains unnamed",
			existing: model.CommitteeBase{Name: "Old Group"},
			updated:  model.CommitteeBase{Name: "New Group"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			updated := &model.Committee{CommitteeBase: tc.updated}
			(&committeeWriterOrchestrator{}).mergeCommitteeData(context.Background(), &tc.existing, updated)
			assert.Equal(t, tc.wantDisplayName, updated.DisplayName)
		})
	}
}

func TestCreatePublicCommitteeDisplayNameFallback(t *testing.T) {
	for _, tc := range []struct {
		name            string
		public          bool
		displayName     string
		wantDisplayName string
	}{
		{name: "public without display name", public: true, wantDisplayName: "Group"},
		{name: "public with explicit display name", public: true, displayName: "Alias", wantDisplayName: "Alias"},
		{name: "private without display name"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := mock.NewMockRepository()
			repo.ClearAll()
			repo.AddProject("project-1", "project-one", "Project One")
			orchestrator := NewCommitteeWriterOrchestrator(
				WithCommitteeRetriever(mock.NewMockCommitteeReader(repo)),
				WithCommitteeWriter(NewTestMockCommitteeWriter(repo)),
				WithProjectRetriever(mock.NewMockProjectRetriever(repo)),
				WithCommitteePublisher(mock.NewMockCommitteePublisher()),
			)
			result, err := orchestrator.Create(context.Background(), &model.Committee{
				CommitteeBase: model.CommitteeBase{
					ProjectUID: "project-1", Name: "Group", Category: "Other",
					Public: tc.public, DisplayName: tc.displayName,
				},
			}, true)
			require.NoError(t, err)
			assert.Equal(t, tc.wantDisplayName, result.DisplayName)
		})
	}
}

// TestMockCommitteeWriter wraps the in-memory mock writer for the orchestrator tests
type TestMockCommitteeWriter struct {
	mock *mock.MockRepository
}

func NewTestMockCommitteeWriter(mockRepo *mock.MockRepository) *TestMockCommitteeWriter {
	return &TestMockCommitteeWriter{mock: mockRepo}
}

func (w *TestMockCommitteeWriter) Create(ctx context.Context, committee *model.Committee) error {
	mockWriter := mock.NewMockCommitteeWriter(w.mock)
	return mockWriter.Create(ctx, committee)
}

func (w *TestMockCommitteeWriter) UpdateBase(ctx context.Context, committee *model.Committee, revision uint64) error {
	mockWriter := mock.NewMockCommitteeWriter(w.mock)
	return mockWriter.UpdateBase(ctx, committee, revision)
}

func (w *TestMockCommitteeWriter) Delete(ctx context.Context, uid string, revision uint64) error {
	mockWriter := mock.NewMockCommitteeWriter(w.mock)
	return mockWriter.Delete(ctx, uid, revision)
}

func (w *TestMockCommitteeWriter) UpdateHasMailingList(ctx context.Context, uid string, hasMailingList bool) (*model.CommitteeBase, bool, error) {
	mockWriter := mock.NewMockCommitteeWriter(w.mock)
	return mockWriter.UpdateHasMailingList(ctx, uid, hasMailingList)
}

func (w *TestMockCommitteeWriter) RecountTotalMembers(ctx context.Context, uid string) (*model.CommitteeBase, bool, error) {
	mockWriter := mock.NewMockCommitteeWriter(w.mock)
	return mockWriter.RecountTotalMembers(ctx, uid)
}

func (w *TestMockCommitteeWriter) UpdateSetting(ctx context.Context, settings *model.CommitteeSettings, revision uint64) error {
	mockWriter := mock.NewMockCommitteeWriter(w.mock)
	return mockWriter.UpdateSetting(ctx, settings, revision)
}

func (w *TestMockCommitteeWriter) UpdateSettings(ctx context.Context, settings *model.CommitteeSettings, revision uint64) (*model.CommitteeSettings, error) {
	// Call the underlying UpdateSetting method
	err := w.UpdateSetting(ctx, settings, revision)
	if err != nil {
		return nil, err
	}
	// Return the updated settings
	return settings, nil
}

// CommitteeMemberWriter interface methods
func (w *TestMockCommitteeWriter) CreateMember(ctx context.Context, member *model.CommitteeMember) error {
	mockWriter := mock.NewMockCommitteeWriter(w.mock)
	return mockWriter.CreateMember(ctx, member)
}

func (w *TestMockCommitteeWriter) UpdateMember(ctx context.Context, member *model.CommitteeMember, revision uint64) (*model.CommitteeMember, error) {
	mockWriter := mock.NewMockCommitteeWriter(w.mock)
	return mockWriter.UpdateMember(ctx, member, revision)
}

func (w *TestMockCommitteeWriter) DeleteMember(ctx context.Context, memberUID string, revision uint64) error {
	mockWriter := mock.NewMockCommitteeWriter(w.mock)
	return mockWriter.DeleteMember(ctx, memberUID, revision)
}

// Implement CommitteeInviteWriter interface
func (w *TestMockCommitteeWriter) CreateInvite(ctx context.Context, invite *model.CommitteeInvite) error {
	mockWriter := mock.NewMockCommitteeWriter(w.mock)
	return mockWriter.CreateInvite(ctx, invite)
}

func (w *TestMockCommitteeWriter) UpdateInvite(ctx context.Context, invite *model.CommitteeInvite, revision uint64) error {
	mockWriter := mock.NewMockCommitteeWriter(w.mock)
	return mockWriter.UpdateInvite(ctx, invite, revision)
}

// Implement CommitteeApplicationWriter interface
func (w *TestMockCommitteeWriter) CreateApplication(ctx context.Context, application *model.CommitteeApplication) error {
	mockWriter := mock.NewMockCommitteeWriter(w.mock)
	return mockWriter.CreateApplication(ctx, application)
}

func (w *TestMockCommitteeWriter) UpdateApplication(ctx context.Context, application *model.CommitteeApplication, revision uint64) error {
	mockWriter := mock.NewMockCommitteeWriter(w.mock)
	return mockWriter.UpdateApplication(ctx, application, revision)
}

func (w *TestMockCommitteeWriter) DeleteApplication(ctx context.Context, application *model.CommitteeApplication) error {
	mockWriter := mock.NewMockCommitteeWriter(w.mock)
	return mockWriter.DeleteApplication(ctx, application)
}

func TestCommitteeWriterOrchestrator_Create(t *testing.T) {
	testCases := []struct {
		name           string
		setupMock      func(*mock.MockRepository)
		inputCommittee *model.Committee
		expectedError  error
		validate       func(t *testing.T, result *model.Committee, mockRepo *mock.MockRepository)
	}{
		{
			name: "successful committee creation without SSO group",
			setupMock: func(mockRepo *mock.MockRepository) {
				mockRepo.ClearAll()
				mockRepo.AddProject("project-1", "test-project", "Test Project")
			},
			inputCommittee: &model.Committee{
				CommitteeBase: model.CommitteeBase{
					ProjectUID:      "project-1",
					Name:            "Test Committee",
					Category:        "governance",
					Description:     "A test committee",
					EnableVoting:    true,
					SSOGroupEnabled: false,
					RequiresReview:  false,
					Public:          true,
				},
				CommitteeSettings: &model.CommitteeSettings{
					BusinessEmailRequired: true,
					Writers:               []model.CommitteeUser{{Username: "writer@example.com"}},
					Auditors:              []model.CommitteeUser{{Username: "auditor@example.com"}},
				},
			},
			expectedError: nil,
			validate: func(t *testing.T, result *model.Committee, mockRepo *mock.MockRepository) {
				assert.NotEmpty(t, result.CommitteeBase.UID)
				assert.Equal(t, "project-1", result.ProjectUID)
				assert.Equal(t, "Test Project", result.ProjectName)
				assert.Equal(t, "Test Committee", result.Name)
				assert.Equal(t, 1, mockRepo.GetCommitteeCount())
			},
		},
		{
			name: "successful committee creation with SSO group",
			setupMock: func(mockRepo *mock.MockRepository) {
				mockRepo.ClearAll()
				mockRepo.AddProject("project-1", "test-project", "Test Project")
			},
			inputCommittee: &model.Committee{
				CommitteeBase: model.CommitteeBase{
					ProjectUID:      "project-1",
					Name:            "SSO Committee",
					Category:        "technical",
					Description:     "Committee with SSO",
					EnableVoting:    true,
					SSOGroupEnabled: true,
					RequiresReview:  false,
					Public:          false,
				},
				CommitteeSettings: &model.CommitteeSettings{
					BusinessEmailRequired: false,
					Writers:               []model.CommitteeUser{{Username: "writer@example.com"}},
				},
			},
			expectedError: nil,
			validate: func(t *testing.T, result *model.Committee, mockRepo *mock.MockRepository) {
				assert.NotEmpty(t, result.CommitteeBase.UID)
				assert.NotEmpty(t, result.SSOGroupName)
				assert.Contains(t, result.SSOGroupName, "test-project")
				assert.Contains(t, result.SSOGroupName, "sso-committee")
				assert.Equal(t, 1, mockRepo.GetCommitteeCount())
			},
		},
		{
			name: "successful committee creation with parent committee",
			setupMock: func(mockRepo *mock.MockRepository) {
				mockRepo.ClearAll()
				mockRepo.AddProject("project-1", "test-project", "Test Project")

				// Add parent committee
				parentCommittee := &model.Committee{
					CommitteeBase: model.CommitteeBase{
						UID:        "parent-committee-1",
						ProjectUID: "project-1",
						Name:       "Parent Committee",
						Category:   "governance",
						CreatedAt:  time.Now().Add(-24 * time.Hour),
						UpdatedAt:  time.Now(),
					},
					CommitteeSettings: &model.CommitteeSettings{
						UID:       "parent-committee-1",
						CreatedAt: time.Now().Add(-24 * time.Hour),
						UpdatedAt: time.Now(),
					},
				}
				mockRepo.AddCommittee(parentCommittee)
			},
			inputCommittee: &model.Committee{
				CommitteeBase: model.CommitteeBase{
					ProjectUID:      "project-1",
					Name:            "Child Committee",
					Category:        "technical",
					Description:     "Child committee",
					ParentUID:       stringPtr("parent-committee-1"),
					EnableVoting:    false,
					SSOGroupEnabled: false,
					RequiresReview:  true,
					Public:          true,
				},
				CommitteeSettings: &model.CommitteeSettings{
					BusinessEmailRequired: true,
					Writers:               []model.CommitteeUser{{Username: "writer@example.com"}},
				},
			},
			expectedError: nil,
			validate: func(t *testing.T, result *model.Committee, mockRepo *mock.MockRepository) {
				assert.NotEmpty(t, result.CommitteeBase.UID)
				assert.Equal(t, "parent-committee-1", *result.ParentUID)
				assert.Equal(t, 2, mockRepo.GetCommitteeCount()) // parent + child
			},
		},
		{
			name: "project not found error",
			setupMock: func(mockRepo *mock.MockRepository) {
				mockRepo.ClearAll()
				// Don't add any projects
			},
			inputCommittee: &model.Committee{
				CommitteeBase: model.CommitteeBase{
					ProjectUID:      "nonexistent-project",
					Name:            "Test Committee",
					Category:        "governance",
					EnableVoting:    true,
					SSOGroupEnabled: false,
				},
				CommitteeSettings: &model.CommitteeSettings{},
			},
			expectedError: errs.NotFound{},
			validate: func(t *testing.T, result *model.Committee, mockRepo *mock.MockRepository) {
				assert.Nil(t, result)
				assert.Equal(t, 0, mockRepo.GetCommitteeCount())
			},
		},
		{
			name: "parent committee not found error",
			setupMock: func(mockRepo *mock.MockRepository) {
				mockRepo.ClearAll()
				mockRepo.AddProject("project-1", "test-project", "Test Project")
				// Don't add parent committee
			},
			inputCommittee: &model.Committee{
				CommitteeBase: model.CommitteeBase{
					ProjectUID:      "project-1",
					Name:            "Child Committee",
					Category:        "technical",
					ParentUID:       stringPtr("nonexistent-parent"),
					EnableVoting:    false,
					SSOGroupEnabled: false,
				},
				CommitteeSettings: &model.CommitteeSettings{},
			},
			expectedError: errs.NotFound{},
			validate: func(t *testing.T, result *model.Committee, mockRepo *mock.MockRepository) {
				assert.Nil(t, result)
				assert.Equal(t, 0, mockRepo.GetCommitteeCount())
			},
		},
		{
			name: "committee name already exists error",
			setupMock: func(mockRepo *mock.MockRepository) {
				mockRepo.ClearAll()
				mockRepo.AddProject("project-1", "test-project", "Test Project")

				// Add existing committee with same name
				existingCommittee := &model.Committee{
					CommitteeBase: model.CommitteeBase{
						UID:        "existing-committee",
						ProjectUID: "project-1",
						Name:       "Existing Committee",
						Category:   "governance",
						CreatedAt:  time.Now().Add(-24 * time.Hour),
						UpdatedAt:  time.Now(),
					},
					CommitteeSettings: &model.CommitteeSettings{
						UID:       "existing-committee",
						CreatedAt: time.Now().Add(-24 * time.Hour),
						UpdatedAt: time.Now(),
					},
				}
				mockRepo.AddCommittee(existingCommittee)
			},
			inputCommittee: &model.Committee{
				CommitteeBase: model.CommitteeBase{
					ProjectUID:      "project-1",
					Name:            "Existing Committee", // Same name as existing
					Category:        "technical",
					EnableVoting:    true,
					SSOGroupEnabled: false,
				},
				CommitteeSettings: &model.CommitteeSettings{},
			},
			expectedError: errs.Conflict{},
			validate: func(t *testing.T, result *model.Committee, mockRepo *mock.MockRepository) {
				assert.Nil(t, result)
				assert.Equal(t, 1, mockRepo.GetCommitteeCount()) // Only the existing one
			},
		},
		{
			name: "SSO group name conflict with retry logic",
			setupMock: func(mockRepo *mock.MockRepository) {
				mockRepo.ClearAll()
				mockRepo.AddProject("project-1", "test-project", "Test Project")

				// Add existing committee with SSO group that might conflict
				existingCommittee := &model.Committee{
					CommitteeBase: model.CommitteeBase{
						UID:             "existing-sso-committee",
						ProjectUID:      "project-1",
						Name:            "Existing SSO Committee",
						Category:        "governance",
						SSOGroupEnabled: true,
						SSOGroupName:    "project-1-existing-sso-committee",
						CreatedAt:       time.Now().Add(-24 * time.Hour),
						UpdatedAt:       time.Now(),
					},
					CommitteeSettings: &model.CommitteeSettings{
						UID:       "existing-sso-committee",
						CreatedAt: time.Now().Add(-24 * time.Hour),
						UpdatedAt: time.Now(),
					},
				}
				mockRepo.AddCommittee(existingCommittee)
			},
			inputCommittee: &model.Committee{
				CommitteeBase: model.CommitteeBase{
					ProjectUID:      "project-1",
					Name:            "New SSO Committee",
					Category:        "technical",
					EnableVoting:    true,
					SSOGroupEnabled: true,
				},
				CommitteeSettings: &model.CommitteeSettings{},
			},
			expectedError: nil,
			validate: func(t *testing.T, result *model.Committee, mockRepo *mock.MockRepository) {
				assert.NotEmpty(t, result.CommitteeBase.UID)
				assert.NotEmpty(t, result.SSOGroupName)
				assert.Equal(t, 2, mockRepo.GetCommitteeCount())
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			// Setup
			mockRepo := mock.NewMockRepository()
			tc.setupMock(mockRepo)

			committeeReader := mock.NewMockCommitteeReader(mockRepo)
			committeeWriter := NewTestMockCommitteeWriter(mockRepo)
			projectReader := mock.NewMockProjectRetriever(mockRepo)
			committeePublisher := mock.NewMockCommitteePublisher()

			orchestrator := NewCommitteeWriterOrchestrator(
				WithCommitteeRetriever(committeeReader),
				WithCommitteeWriter(committeeWriter),
				WithProjectRetriever(projectReader),
				WithCommitteePublisher(committeePublisher),
			)

			// Execute
			ctx := context.Background()
			result, err := orchestrator.Create(ctx, tc.inputCommittee, false)

			// Validate
			if tc.expectedError != nil {
				require.Error(t, err)
				assert.IsType(t, tc.expectedError, err)
			} else {
				require.NoError(t, err)
				require.NotNil(t, result)
			}

			tc.validate(t, result, mockRepo)
		})
	}
}

// TestCommitteeWriterOrchestrator_Create_Charter exercises the charter stamping block in
// Create: version starts at 1 only when a non-empty URL was supplied, updated_by is resolved
// from the context principal, and an absent or empty-url charter stays nil rather than
// becoming a stamped empty object.
func TestCommitteeWriterOrchestrator_Create_Charter(t *testing.T) {
	testCases := []struct {
		name           string
		charter        *model.Charter
		withPrincipal  bool
		validateResult func(t *testing.T, charter *model.Charter)
	}{
		{
			name:          "charter with url stamps version 1 and updated_by from principal",
			charter:       &model.Charter{URL: "https://example.org/governance/charter.pdf"},
			withPrincipal: true,
			validateResult: func(t *testing.T, charter *model.Charter) {
				require.NotNil(t, charter)
				assert.Equal(t, "https://example.org/governance/charter.pdf", charter.URL)
				assert.Equal(t, 1, charter.Version)
				assert.False(t, charter.UpdatedAt.IsZero())
				require.NotNil(t, charter.UpdatedBy)
				assert.Equal(t, "first-last", charter.UpdatedBy.Username)
			},
		},
		{
			name:    "charter absent stays nil",
			charter: nil,
			validateResult: func(t *testing.T, charter *model.Charter) {
				assert.Nil(t, charter)
			},
		},
		{
			name:    "charter with empty url stays nil",
			charter: &model.Charter{URL: ""},
			validateResult: func(t *testing.T, charter *model.Charter) {
				assert.Nil(t, charter)
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			mockRepo := mock.NewMockRepository()
			mockRepo.ClearAll()
			mockRepo.AddProject("project-1", "test-project", "Test Project")

			committeeReader := mock.NewMockCommitteeReader(mockRepo)
			committeeWriter := NewTestMockCommitteeWriter(mockRepo)
			projectReader := mock.NewMockProjectRetriever(mockRepo)
			committeePublisher := mock.NewMockCommitteePublisher()

			orchestrator := NewCommitteeWriterOrchestrator(
				WithCommitteeRetriever(committeeReader),
				WithCommitteeWriter(committeeWriter),
				WithProjectRetriever(projectReader),
				WithCommitteePublisher(committeePublisher),
				WithUserReader(&writerTestUserReader{}),
			)

			inputCommittee := &model.Committee{
				CommitteeBase: model.CommitteeBase{
					ProjectUID: "project-1",
					Name:       "Test Committee",
					Category:   "governance",
					Charter:    tc.charter,
				},
			}

			ctx := context.Background()
			if tc.withPrincipal {
				ctx = context.WithValue(ctx, constants.PrincipalContextID, "first-last")
			}

			result, err := orchestrator.Create(ctx, inputCommittee, false)
			require.NoError(t, err)
			require.NotNil(t, result)

			tc.validateResult(t, result.Charter)
		})
	}
}

// TestCommitteeWriterOrchestrator_mergeCommitteeData_Charter exercises the charter stamping
// block in mergeCommitteeData: version/updated_at/updated_by are only restamped when the URL
// actually changes (including a change to/from ""); a same-value echo or an absent payload
// key (updated.Charter == nil) is a no-op that carries the existing charter forward untouched
// rather than being conflated with an explicit {url: ""} clear.
func TestCommitteeWriterOrchestrator_mergeCommitteeData_Charter(t *testing.T) {
	fixedTime := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)

	testCases := []struct {
		name           string
		existing       *model.Charter
		updated        *model.Charter
		withPrincipal  bool
		validateResult func(t *testing.T, charter *model.Charter)
	}{
		{
			name:          "same url is a no-op — existing charter carried forward untouched",
			existing:      &model.Charter{URL: "https://example.org/charter.pdf", Version: 2, UpdatedAt: fixedTime, UpdatedBy: &model.CommitteeUser{Username: "second-last"}},
			updated:       &model.Charter{URL: "https://example.org/charter.pdf"},
			withPrincipal: true,
			validateResult: func(t *testing.T, charter *model.Charter) {
				require.NotNil(t, charter)
				assert.Equal(t, "https://example.org/charter.pdf", charter.URL)
				assert.Equal(t, 2, charter.Version)
				assert.Equal(t, fixedTime, charter.UpdatedAt)
				require.NotNil(t, charter.UpdatedBy)
				assert.Equal(t, "second-last", charter.UpdatedBy.Username)
			},
		},
		{
			name:          "url changed stamps new version and updated_by from principal",
			existing:      &model.Charter{URL: "https://example.org/old.pdf", Version: 1, UpdatedAt: fixedTime, UpdatedBy: &model.CommitteeUser{Username: "second-last"}},
			updated:       &model.Charter{URL: "https://example.org/new.pdf"},
			withPrincipal: true,
			validateResult: func(t *testing.T, charter *model.Charter) {
				require.NotNil(t, charter)
				assert.Equal(t, "https://example.org/new.pdf", charter.URL)
				assert.Equal(t, 2, charter.Version)
				assert.True(t, charter.UpdatedAt.After(fixedTime))
				require.NotNil(t, charter.UpdatedBy)
				assert.Equal(t, "first-last", charter.UpdatedBy.Username)
			},
		},
		{
			name:          "cleared charter (empty url) is stamped like any other change",
			existing:      &model.Charter{URL: "https://example.org/old.pdf", Version: 1, UpdatedAt: fixedTime, UpdatedBy: &model.CommitteeUser{Username: "second-last"}},
			updated:       &model.Charter{URL: ""},
			withPrincipal: true,
			validateResult: func(t *testing.T, charter *model.Charter) {
				require.NotNil(t, charter)
				assert.Equal(t, "", charter.URL)
				assert.Equal(t, 2, charter.Version)
				require.NotNil(t, charter.UpdatedBy)
				assert.Equal(t, "first-last", charter.UpdatedBy.Username)
			},
		},
		{
			name:          "charter set for the first time starts at version 1",
			existing:      nil,
			updated:       &model.Charter{URL: "https://example.org/new.pdf"},
			withPrincipal: true,
			validateResult: func(t *testing.T, charter *model.Charter) {
				require.NotNil(t, charter)
				assert.Equal(t, 1, charter.Version)
				require.NotNil(t, charter.UpdatedBy)
				assert.Equal(t, "first-last", charter.UpdatedBy.Username)
			},
		},
		{
			name:          "no principal in context — updated_by stays nil",
			existing:      nil,
			updated:       &model.Charter{URL: "https://example.org/new.pdf"},
			withPrincipal: false,
			validateResult: func(t *testing.T, charter *model.Charter) {
				require.NotNil(t, charter)
				assert.Equal(t, 1, charter.Version)
				assert.Nil(t, charter.UpdatedBy)
			},
		},
		{
			name:          "both nil is a no-op",
			existing:      nil,
			updated:       nil,
			withPrincipal: true,
			validateResult: func(t *testing.T, charter *model.Charter) {
				assert.Nil(t, charter)
			},
		},
		{
			name:          "omitted charter on an update preserves an existing charter untouched",
			existing:      &model.Charter{URL: "https://example.org/charter.pdf", Version: 2, UpdatedAt: fixedTime, UpdatedBy: &model.CommitteeUser{Username: "second-last"}},
			updated:       nil,
			withPrincipal: true,
			validateResult: func(t *testing.T, charter *model.Charter) {
				require.NotNil(t, charter)
				assert.Equal(t, "https://example.org/charter.pdf", charter.URL)
				assert.Equal(t, 2, charter.Version)
				assert.Equal(t, fixedTime, charter.UpdatedAt)
				require.NotNil(t, charter.UpdatedBy)
				assert.Equal(t, "second-last", charter.UpdatedBy.Username)
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			orchestrator := &committeeWriterOrchestrator{userReader: &writerTestUserReader{}}

			existingBase := &model.CommitteeBase{
				UID:        "committee-1",
				ProjectUID: "project-1",
				Name:       "Existing Committee",
				Category:   "governance",
				Charter:    tc.existing,
			}
			updatedCommittee := &model.Committee{
				CommitteeBase: model.CommitteeBase{
					ProjectUID: "project-1",
					Name:       "Existing Committee",
					Category:   "governance",
					Charter:    tc.updated,
				},
			}

			ctx := context.Background()
			if tc.withPrincipal {
				ctx = context.WithValue(ctx, constants.PrincipalContextID, "first-last")
			}

			orchestrator.mergeCommitteeData(ctx, existingBase, updatedCommittee)

			tc.validateResult(t, updatedCommittee.Charter)
		})
	}
}

// TestCommitteeWriterOrchestrator_mergeCommitteeData_Charter_SetClearReSetCycle guards the
// version-never-resets guarantee across a full set -> clear -> re-set cycle, not just a single
// update -- each step increments version by exactly one and clearing never drops it back to 1.
func TestCommitteeWriterOrchestrator_mergeCommitteeData_Charter_SetClearReSetCycle(t *testing.T) {
	orchestrator := &committeeWriterOrchestrator{userReader: &writerTestUserReader{}}
	ctx := context.WithValue(context.Background(), constants.PrincipalContextID, "first-last")

	base := &model.CommitteeBase{
		UID:        "committee-1",
		ProjectUID: "project-1",
		Name:       "Existing Committee",
		Category:   "governance",
	}

	// Step 1: set for the first time -> version 1.
	step1 := &model.Committee{CommitteeBase: model.CommitteeBase{
		ProjectUID: "project-1", Name: "Existing Committee", Category: "governance",
		Charter: &model.Charter{URL: "https://example.org/v1.pdf"},
	}}
	orchestrator.mergeCommitteeData(ctx, base, step1)
	require.NotNil(t, step1.Charter)
	assert.Equal(t, 1, step1.Charter.Version)
	base.Charter = step1.Charter

	// Step 2: clear -> version 2, url "".
	step2 := &model.Committee{CommitteeBase: model.CommitteeBase{
		ProjectUID: "project-1", Name: "Existing Committee", Category: "governance",
		Charter: &model.Charter{URL: ""},
	}}
	orchestrator.mergeCommitteeData(ctx, base, step2)
	require.NotNil(t, step2.Charter)
	assert.Equal(t, "", step2.Charter.URL)
	assert.Equal(t, 2, step2.Charter.Version)
	base.Charter = step2.Charter

	// Step 3: re-set -> version 3, not reset to 1.
	step3 := &model.Committee{CommitteeBase: model.CommitteeBase{
		ProjectUID: "project-1", Name: "Existing Committee", Category: "governance",
		Charter: &model.Charter{URL: "https://example.org/v2.pdf"},
	}}
	orchestrator.mergeCommitteeData(ctx, base, step3)
	require.NotNil(t, step3.Charter)
	assert.Equal(t, "https://example.org/v2.pdf", step3.Charter.URL)
	assert.Equal(t, 3, step3.Charter.Version)
}

func TestCommitteeWriterOrchestrator_buildIndexerMessage(t *testing.T) {
	testCases := []struct {
		name           string
		action         model.MessageAction
		committee      any
		tags           []string
		expectedError  bool
		expectedAction model.MessageAction
	}{
		{
			name:   "successful indexer message build with created action",
			action: model.ActionCreated,
			committee: &model.CommitteeBase{
				UID:        "test-committee",
				ProjectUID: "test-project",
				Name:       "Test Committee",
			},
			tags:           []string{"project_uid:test-project"},
			expectedError:  false,
			expectedAction: model.ActionCreated,
		},
		{
			name:   "successful indexer message build with updated action",
			action: model.ActionUpdated,
			committee: &model.CommitteeBase{
				UID:        "test-committee",
				ProjectUID: "test-project",
				Name:       "Test Committee",
			},
			tags:           []string{"project_uid:test-project"},
			expectedError:  false,
			expectedAction: model.ActionUpdated,
		},
		{
			name:           "build with nil committee",
			action:         model.ActionCreated,
			committee:      nil,
			tags:           []string{"tag1", "tag2"},
			expectedError:  false, // The Build method doesn't validate nil input, it just creates a message with nil data
			expectedAction: model.ActionCreated,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			// Setup
			orchestrator := &committeeWriterOrchestrator{}
			ctx := context.Background()

			// Execute
			result, err := orchestrator.buildIndexerMessage(ctx, tc.action, tc.committee, tc.tags)

			// Validate
			if tc.expectedError {
				assert.Error(t, err)
				assert.Nil(t, result)
			} else {
				assert.NoError(t, err)
				assert.NotNil(t, result)
				assert.Equal(t, tc.expectedAction, result.Action)
				assert.Equal(t, tc.tags, result.Tags)

				// For nil committee case, validate that data is nil
				if tc.committee == nil {
					assert.Nil(t, result.Data)
				}
			}
		})
	}
}

func TestSanitizeCommitteeBaseForPublish(t *testing.T) {
	fixedTime := time.Date(2026, 9, 6, 12, 0, 0, 0, time.UTC)

	testCases := []struct {
		name          string
		base          model.CommitteeBase
		validateEmail func(t *testing.T, result model.CommitteeBase)
	}{
		{
			name: "charter nil is untouched",
			base: model.CommitteeBase{UID: "committee-1"},
			validateEmail: func(t *testing.T, result model.CommitteeBase) {
				assert.Nil(t, result.Charter)
			},
		},
		{
			name: "charter with no updated_by is untouched",
			base: model.CommitteeBase{
				UID:     "committee-1",
				Charter: &model.Charter{URL: "https://example.org/charter.pdf", Version: 1, UpdatedAt: fixedTime},
			},
			validateEmail: func(t *testing.T, result model.CommitteeBase) {
				require.NotNil(t, result.Charter)
				assert.Nil(t, result.Charter.UpdatedBy)
			},
		},
		{
			name: "charter updated_by email is stripped, other fields preserved",
			base: model.CommitteeBase{
				UID: "committee-1",
				Charter: &model.Charter{
					URL:       "https://example.org/charter.pdf",
					Version:   2,
					UpdatedAt: fixedTime,
					UpdatedBy: &model.CommitteeUser{Username: "first-last", Name: "First Last", Email: "first.last@example.com", Avatar: "https://example.com/avatar.png"},
				},
			},
			validateEmail: func(t *testing.T, result model.CommitteeBase) {
				require.NotNil(t, result.Charter)
				require.NotNil(t, result.Charter.UpdatedBy)
				assert.Empty(t, result.Charter.UpdatedBy.Email)
				assert.Equal(t, "first-last", result.Charter.UpdatedBy.Username)
				assert.Equal(t, "First Last", result.Charter.UpdatedBy.Name)
				assert.Equal(t, "https://example.com/avatar.png", result.Charter.UpdatedBy.Avatar)
				assert.Equal(t, "https://example.org/charter.pdf", result.Charter.URL)
				assert.Equal(t, 2, result.Charter.Version)
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			original := tc.base
			var originalEmail string
			if original.Charter != nil && original.Charter.UpdatedBy != nil {
				originalEmail = original.Charter.UpdatedBy.Email
			}

			result := sanitizeCommitteeBaseForPublish(tc.base)
			tc.validateEmail(t, result)

			// the input value must not be mutated -- callers reuse it after building the indexer message
			if tc.base.Charter != nil && tc.base.Charter.UpdatedBy != nil {
				assert.Equal(t, originalEmail, tc.base.Charter.UpdatedBy.Email)
			}
		})
	}
}

func TestCommitteeWriterOrchestrator_buildAccessControlMessage(t *testing.T) {
	testCases := []struct {
		name      string
		committee *model.Committee
		expected  fgatypes.GenericFGAMessage
	}{
		{
			name: "committee without parent",
			committee: &model.Committee{
				CommitteeBase: model.CommitteeBase{
					UID:        "committee-1",
					ProjectUID: "project-1",
					Public:     true,
					ParentUID:  nil,
				},
				CommitteeSettings: &model.CommitteeSettings{
					Writers:  []model.CommitteeUser{{Username: "writer1@example.com"}, {Username: "writer2@example.com"}},
					Auditors: []model.CommitteeUser{{Username: "auditor1@example.com"}},
				},
			},
			expected: fgatypes.GenericFGAMessage{
				ObjectType: "committee",
				Operation:  "update_access",
				Data: fgatypes.GenericAccessData{
					UID:    "committee-1",
					Public: true,
					Relations: map[string][]string{
						"writer":  {"writer1@example.com", "writer2@example.com"},
						"auditor": {"auditor1@example.com"},
					},
					References: map[string][]string{
						"project": {"project-1"},
					},
					ExcludeRelations: []string{"member"},
				},
			},
		},
		{
			name: "committee with parent",
			committee: &model.Committee{
				CommitteeBase: model.CommitteeBase{
					UID:        "committee-2",
					ProjectUID: "project-2",
					Public:     false,
					ParentUID:  stringPtr("parent-committee"),
				},
				CommitteeSettings: &model.CommitteeSettings{
					Writers:  []model.CommitteeUser{{Username: "writer@example.com"}},
					Auditors: []model.CommitteeUser{},
				},
			},
			expected: fgatypes.GenericFGAMessage{
				ObjectType: "committee",
				Operation:  "update_access",
				Data: fgatypes.GenericAccessData{
					UID:    "committee-2",
					Public: false,
					Relations: map[string][]string{
						"writer": {"writer@example.com"},
					},
					References: map[string][]string{
						"project": {"project-2"},
					},
					ExcludeRelations: []string{"member"},
				},
			},
		},
		{
			name: "committee with nil settings should work fine",
			committee: &model.Committee{
				CommitteeBase: model.CommitteeBase{
					UID:        "committee-3",
					ProjectUID: "project-3",
					Public:     true,
					ParentUID:  nil,
				},
				CommitteeSettings: nil,
			},
			expected: fgatypes.GenericFGAMessage{
				ObjectType: "committee",
				Operation:  "update_access",
				Data: fgatypes.GenericAccessData{
					UID:    "committee-3",
					Public: true,
					References: map[string][]string{
						"project": {"project-3"},
					},
					ExcludeRelations: []string{"member"},
				},
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			// Setup
			orchestrator := &committeeWriterOrchestrator{}
			ctx := context.Background()

			// Execute
			result := orchestrator.buildAccessControlMessage(ctx, tc.committee)

			// Validate
			assert.Equal(t, tc.expected, result)
		})
	}
}

func TestCommitteeWriterOrchestrator_UpdateAccessRouting(t *testing.T) {
	operations := []struct {
		name             string
		wantIndexerCalls int
		run              func(t *testing.T, orchestrator CommitteeWriter, sync bool)
	}{
		{
			name:             "create committee",
			wantIndexerCalls: 2,
			run: func(t *testing.T, orchestrator CommitteeWriter, sync bool) {
				_, err := orchestrator.Create(context.Background(), &model.Committee{
					CommitteeBase: model.CommitteeBase{
						ProjectUID: "project-1",
						Name:       "Committee",
						Category:   "governance",
					},
					CommitteeSettings: &model.CommitteeSettings{},
				}, sync)
				require.NoError(t, err)
			},
		},
		{
			name:             "update committee base",
			wantIndexerCalls: 1,
			run: func(t *testing.T, orchestrator CommitteeWriter, sync bool) {
				_, err := orchestrator.Update(context.Background(), &model.Committee{
					CommitteeBase: model.CommitteeBase{
						UID:        "committee-1",
						ProjectUID: "project-1",
						Name:       "Committee",
						Category:   "technical",
					},
				}, 1, sync)
				require.NoError(t, err)
			},
		},
		{
			name:             "update committee settings",
			wantIndexerCalls: 1,
			run: func(t *testing.T, orchestrator CommitteeWriter, sync bool) {
				_, err := orchestrator.UpdateSettings(context.Background(), &model.CommitteeSettings{
					UID:                   "committee-1",
					BusinessEmailRequired: true,
				}, 1, sync)
				require.NoError(t, err)
			},
		},
	}

	for _, operation := range operations {
		for _, sync := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/sync=%t", operation.name, sync), func(t *testing.T) {
				repo := mock.NewMockRepository()
				repo.ClearAll()
				repo.AddProject("project-1", "test-project", "Test Project")
				if operation.name != "create committee" {
					repo.AddCommittee(&model.Committee{
						CommitteeBase: model.CommitteeBase{
							UID:        "committee-1",
							ProjectUID: "project-1",
							Name:       "Committee",
							Category:   "governance",
						},
						CommitteeSettings: &model.CommitteeSettings{
							UID: "committee-1",
						},
					})
				}

				publisher := &mock.MockCommitteePublisher{}
				orchestrator := NewCommitteeWriterOrchestrator(
					WithCommitteeRetriever(mock.NewMockCommitteeReader(repo)),
					WithCommitteeWriter(NewTestMockCommitteeWriter(repo)),
					WithProjectRetriever(mock.NewMockProjectRetriever(repo)),
					WithCommitteePublisher(publisher),
				)

				operation.run(t, orchestrator, sync)

				assert.Len(t, publisher.IndexerSyncValues, operation.wantIndexerCalls)
				for _, indexerSync := range publisher.IndexerSyncValues {
					assert.Equal(t, sync, indexerSync)
				}
				assert.Equal(t, 1, publisher.UpdateAccessCallCount)
				assert.Equal(t, 0, publisher.MemberPutCallCount)
				assert.Equal(t, 0, publisher.MemberRemoveCallCount)
				assert.NotNil(t, publisher.LastUpdateAccessMessage)
			})
		}
	}
}

func newSSOTestOrchestrator(mockRepo *mock.MockRepository) CommitteeWriter {
	return NewCommitteeWriterOrchestrator(
		WithCommitteeRetriever(mock.NewMockCommitteeReader(mockRepo)),
		WithCommitteeWriter(NewTestMockCommitteeWriter(mockRepo)),
		WithProjectRetriever(mock.NewMockProjectRetriever(mockRepo)),
		WithCommitteePublisher(mock.NewMockCommitteePublisher()),
	)
}

func TestCommitteeWriterOrchestrator_Create_RegeneratesTakenSSOGroupName(t *testing.T) {
	ctx := context.Background()
	mockRepo := mock.NewMockRepository()
	mockRepo.ClearAll()
	mockRepo.AddProjectSlug("project-1", "test-project")
	mockRepo.AddProjectName("project-1", "Test Project")
	mockRepo.AddCommittee(&model.Committee{
		CommitteeBase:     model.CommitteeBase{UID: "existing", ProjectUID: "project-2", Name: "Other", SSOGroupName: "test-project-test-committee"},
		CommitteeSettings: &model.CommitteeSettings{UID: "existing"},
	})

	created, err := newSSOTestOrchestrator(mockRepo).Create(ctx, &model.Committee{
		CommitteeBase:     model.CommitteeBase{ProjectUID: "project-1", Name: "Test Committee", Public: true},
		CommitteeSettings: &model.CommitteeSettings{},
	}, false)

	require.NoError(t, err)
	assert.Equal(t, "test-project-test-committee-2", created.SSOGroupName)
	assert.Equal(t, 2, mockRepo.GetCommitteeCount())
}

func TestCommitteeWriterOrchestrator_Create_DuplicateNameIsAConflict(t *testing.T) {
	ctx := context.Background()
	mockRepo := mock.NewMockRepository()
	mockRepo.ClearAll()
	mockRepo.AddProjectSlug("project-1", "test-project")
	mockRepo.AddProjectName("project-1", "Test Project")
	orchestrator := newSSOTestOrchestrator(mockRepo)
	input := func() *model.Committee {
		return &model.Committee{
			CommitteeBase:     model.CommitteeBase{ProjectUID: "project-1", Name: "Test Committee"},
			CommitteeSettings: &model.CommitteeSettings{},
		}
	}
	_, err := orchestrator.Create(ctx, input(), false)
	require.NoError(t, err)

	_, err = orchestrator.Create(ctx, input(), false)

	var conflict errs.Conflict
	require.ErrorAs(t, err, &conflict)
	assert.NotErrorIs(t, err, errs.ErrSSOGroupNameTaken)
	assert.Equal(t, 1, mockRepo.GetCommitteeCount())
}

func TestCommitteeWriterOrchestrator_Update_RenameRegeneratesSSOGroupNameAndFreesOldName(t *testing.T) {
	ctx := context.Background()
	mockRepo := mock.NewMockRepository()
	mockRepo.ClearAll()
	mockRepo.AddProjectSlug("project-1", "test-project")
	mockRepo.AddProjectName("project-1", "Test Project")
	orchestrator := newSSOTestOrchestrator(mockRepo)

	created, err := orchestrator.Create(ctx, &model.Committee{
		CommitteeBase:     model.CommitteeBase{ProjectUID: "project-1", Name: "Test Committee", Public: true},
		CommitteeSettings: &model.CommitteeSettings{},
	}, false)
	require.NoError(t, err)
	require.Equal(t, "test-project-test-committee", created.SSOGroupName)

	updated, err := orchestrator.Update(ctx, &model.Committee{
		CommitteeBase: model.CommitteeBase{UID: created.CommitteeBase.UID, ProjectUID: "project-1", Name: "Renamed Committee", Public: true},
	}, 1, false)

	require.NoError(t, err)
	assert.Equal(t, "test-project-renamed-committee", updated.SSOGroupName)

	// The old name is free again once the committee was renamed.
	_, err = orchestrator.Create(ctx, &model.Committee{
		CommitteeBase:     model.CommitteeBase{ProjectUID: "project-1", Name: "Test Committee"},
		CommitteeSettings: &model.CommitteeSettings{},
	}, false)
	assert.NoError(t, err)
}

func TestCommitteeWriterOrchestrator_writeWithSSORetry(t *testing.T) {
	ssoTaken := errs.NewConflict("committee with the same SSO group name already exists", errs.ErrSSOGroupNameTaken)

	t.Run("a successful write runs once", func(t *testing.T) {
		orchestrator := &committeeWriterOrchestrator{}
		committee := &model.Committee{CommitteeBase: model.CommitteeBase{Name: "New Committee", SSOGroupName: "test-project-new-committee"}}
		calls := 0

		err := orchestrator.writeWithSSORetry(context.Background(), committee, "test-project", func() error {
			calls++
			return nil
		})

		require.NoError(t, err)
		assert.Equal(t, 1, calls)
		assert.Equal(t, "test-project-new-committee", committee.SSOGroupName)
	})

	t.Run("an SSO group name conflict regenerates the name and retries", func(t *testing.T) {
		orchestrator := &committeeWriterOrchestrator{}
		committee := &model.Committee{CommitteeBase: model.CommitteeBase{Name: "New Committee", SSOGroupName: "test-project-new-committee"}}
		var tried []string

		err := orchestrator.writeWithSSORetry(context.Background(), committee, "test-project", func() error {
			tried = append(tried, committee.SSOGroupName)
			if len(tried) < 3 {
				return ssoTaken
			}
			return nil
		})

		require.NoError(t, err)
		assert.Equal(t, []string{"test-project-new-committee", "test-project-new-committee-2", "test-project-new-committee-3"}, tried)
	})

	t.Run("other errors are returned without retrying", func(t *testing.T) {
		orchestrator := &committeeWriterOrchestrator{}
		committee := &model.Committee{CommitteeBase: model.CommitteeBase{Name: "New Committee", SSOGroupName: "test-project-new-committee"}}
		nameConflict := errs.NewConflict("committee with the same name for the project already exists")
		calls := 0

		err := orchestrator.writeWithSSORetry(context.Background(), committee, "test-project", func() error {
			calls++
			return nameConflict
		})

		assert.ErrorIs(t, err, nameConflict)
		assert.Equal(t, 1, calls)
	})

	t.Run("gives up after the maximum number of attempts", func(t *testing.T) {
		orchestrator := &committeeWriterOrchestrator{}
		committee := &model.Committee{CommitteeBase: model.CommitteeBase{Name: "New Committee", SSOGroupName: "test-project-new-committee"}}
		calls := 0

		err := orchestrator.writeWithSSORetry(context.Background(), committee, "test-project", func() error {
			calls++
			return ssoTaken
		})

		var unexpected errs.Unexpected
		require.ErrorAs(t, err, &unexpected)
		assert.Equal(t, maxSSOGroupNameAttempts, calls)
	})

	t.Run("a name that cannot be regenerated is an unexpected error", func(t *testing.T) {
		orchestrator := &committeeWriterOrchestrator{}
		committee := &model.Committee{CommitteeBase: model.CommitteeBase{Name: "New Committee", SSOGroupName: "test-project-new-committee-abc"}}

		err := orchestrator.writeWithSSORetry(context.Background(), committee, "test-project", func() error {
			return ssoTaken
		})

		var unexpected errs.Unexpected
		assert.ErrorAs(t, err, &unexpected)
	})
}

func TestCommitteeWriterOrchestrator_rollbackCreatedCommittee(t *testing.T) {
	newOrchestrator := func(mockRepo *mock.MockRepository) *committeeWriterOrchestrator {
		return &committeeWriterOrchestrator{
			committeeReader: mock.NewMockCommitteeReader(mockRepo),
			committeeWriter: mock.NewMockCommitteeWriter(mockRepo),
		}
	}

	t.Run("removes the committee and its name reservation", func(t *testing.T) {
		mockRepo := mock.NewMockRepository()
		mockRepo.ClearAll()
		committee := &model.Committee{
			CommitteeBase:     model.CommitteeBase{UID: "committee-to-rollback", ProjectUID: "project-1", Name: "Committee 1"},
			CommitteeSettings: &model.CommitteeSettings{UID: "committee-to-rollback"},
		}
		mockRepo.AddCommittee(committee)

		newOrchestrator(mockRepo).rollbackCreatedCommittee(context.Background(), "committee-to-rollback")

		assert.Equal(t, 0, mockRepo.GetCommitteeCount())
		again := &model.Committee{CommitteeBase: model.CommitteeBase{UID: "other", ProjectUID: "project-1", Name: "Committee 1"}}
		require.NoError(t, mock.NewMockCommitteeWriter(mockRepo).Create(context.Background(), again), "the name must be reusable after rollback")
	})

	t.Run("a committee that does not exist is a no-op", func(t *testing.T) {
		mockRepo := mock.NewMockRepository()
		mockRepo.ClearAll()

		newOrchestrator(mockRepo).rollbackCreatedCommittee(context.Background(), "nonexistent")

		assert.Equal(t, 0, mockRepo.GetCommitteeCount())
	})
}

func TestNewcommitteeWriterOrchestrator(t *testing.T) {
	testCases := []struct {
		name     string
		options  []committeeWriterOrchestratorOption
		validate func(t *testing.T, orchestrator CommitteeWriter)
	}{
		{
			name:    "create with no options",
			options: []committeeWriterOrchestratorOption{},
			validate: func(t *testing.T, orchestrator CommitteeWriter) {
				assert.NotNil(t, orchestrator)
			},
		},
		{
			name: "create with all options",
			options: []committeeWriterOrchestratorOption{
				WithCommitteeRetriever(mock.NewMockCommitteeReader(mock.NewMockRepository())),
				WithCommitteeWriter(mock.NewMockCommitteeWriter(mock.NewMockRepository())),
				WithProjectRetriever(mock.NewMockProjectRetriever(mock.NewMockRepository())),
				WithCommitteePublisher(mock.NewMockCommitteePublisher()),
			},
			validate: func(t *testing.T, orchestrator CommitteeWriter) {
				assert.NotNil(t, orchestrator)
				// Test that Create method is available
				ctx := context.Background()
				committee := &model.Committee{
					CommitteeBase: model.CommitteeBase{
						ProjectUID: "test-project",
						Name:       "Test Committee",
					},
					CommitteeSettings: &model.CommitteeSettings{},
				}
				_, err := orchestrator.Create(ctx, committee, false)
				// We expect an error since project doesn't exist, but method should be callable
				assert.Error(t, err)
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			// Execute
			orchestrator := NewCommitteeWriterOrchestrator(tc.options...)

			// Validate
			tc.validate(t, orchestrator)
		})
	}
}

// Helper functions

func stringPtr(s string) *string {
	return &s
}

// MockCommitteePublisherWithError is a mock publisher that can return errors for testing
type MockCommitteePublisherWithError struct {
	indexerError error
	accessError  error
}

func (p *MockCommitteePublisherWithError) Indexer(ctx context.Context, subject string, message any, sync bool) error {
	if p.indexerError != nil {
		return p.indexerError
	}
	return nil
}

func (p *MockCommitteePublisherWithError) UpdateAccess(ctx context.Context, message any) error {
	if p.accessError != nil {
		return p.accessError
	}
	return nil
}

func (p *MockCommitteePublisherWithError) DeleteAccess(ctx context.Context, message any) error {
	if p.accessError != nil {
		return p.accessError
	}
	return nil
}

func (p *MockCommitteePublisherWithError) MemberPut(ctx context.Context, message any) error {
	if p.accessError != nil {
		return p.accessError
	}
	return nil
}

func (p *MockCommitteePublisherWithError) MemberRemove(ctx context.Context, message any) error {
	if p.accessError != nil {
		return p.accessError
	}
	return nil
}

func (p *MockCommitteePublisherWithError) Event(ctx context.Context, subject string, event any, sync bool) error {
	// For testing purposes, we don't fail on events
	return nil
}

func TestCommitteeWriterOrchestrator_Create_PublishingErrors(t *testing.T) {
	testCases := []struct {
		name           string
		indexerError   error
		accessError    error
		expectComplete bool // Should committee still be created despite publishing errors?
	}{
		{
			name:           "indexer error does not fail creation",
			indexerError:   errors.New("indexer publishing failed"),
			accessError:    nil,
			expectComplete: true,
		},
		{
			name:           "access error does not fail creation",
			indexerError:   nil,
			accessError:    errors.New("access publishing failed"),
			expectComplete: true,
		},
		{
			name:           "both publishing errors do not fail creation",
			indexerError:   errors.New("indexer publishing failed"),
			accessError:    errors.New("access publishing failed"),
			expectComplete: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			// Setup
			mockRepo := mock.NewMockRepository()
			mockRepo.ClearAll()
			mockRepo.AddProject("project-1", "test-project", "Test Project")

			committeeReader := mock.NewMockCommitteeReader(mockRepo)
			committeeWriter := NewTestMockCommitteeWriter(mockRepo)
			projectReader := mock.NewMockProjectRetriever(mockRepo)

			// Use custom publisher that can return errors
			committeePublisher := &MockCommitteePublisherWithError{
				indexerError: tc.indexerError,
				accessError:  tc.accessError,
			}

			orchestrator := NewCommitteeWriterOrchestrator(
				WithCommitteeRetriever(committeeReader),
				WithCommitteeWriter(committeeWriter),
				WithProjectRetriever(projectReader),
				WithCommitteePublisher(committeePublisher),
			)

			committee := &model.Committee{
				CommitteeBase: model.CommitteeBase{
					ProjectUID:      "project-1",
					Name:            "Test Committee",
					Category:        "governance",
					EnableVoting:    true,
					SSOGroupEnabled: false,
				},
				CommitteeSettings: &model.CommitteeSettings{
					BusinessEmailRequired: true,
				},
			}

			// Execute
			ctx := context.Background()
			result, err := orchestrator.Create(ctx, committee, false)

			// Validate
			if tc.expectComplete {
				assert.NoError(t, err)
				assert.NotNil(t, result)
				assert.NotEmpty(t, result.CommitteeBase.UID)
				assert.Equal(t, 1, mockRepo.GetCommitteeCount())
			} else {
				assert.Error(t, err)
				assert.Nil(t, result)
			}
		})
	}
}

func TestCommitteeWriterOrchestrator_Create_PublishFailureDoesNotLogSuccess(t *testing.T) {
	var logs bytes.Buffer
	previousLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() {
		slog.SetDefault(previousLogger)
	})

	repo := mock.NewMockRepository()
	repo.ClearAll()
	repo.AddProject("project-1", "test-project", "Test Project")
	orchestrator := NewCommitteeWriterOrchestrator(
		WithCommitteeRetriever(mock.NewMockCommitteeReader(repo)),
		WithCommitteeWriter(NewTestMockCommitteeWriter(repo)),
		WithProjectRetriever(mock.NewMockProjectRetriever(repo)),
		WithCommitteePublisher(&MockCommitteePublisherWithError{
			accessError: errors.New("access publishing failed"),
		}),
	)

	result, err := orchestrator.Create(context.Background(), &model.Committee{
		CommitteeBase: model.CommitteeBase{
			ProjectUID: "project-1",
			Name:       "Test Committee",
			Category:   "governance",
		},
		CommitteeSettings: &model.CommitteeSettings{},
	}, false)

	require.NoError(t, err)
	require.NotNil(t, result)
	assert.Contains(t, logs.String(), "failed to publish")
	assert.NotContains(t, logs.String(), "messages published successfully")
}

func TestCommitteeWriterOrchestrator_Update(t *testing.T) {
	tests := []struct {
		name           string
		setupCommittee func(*mock.MockRepository) (*model.Committee, uint64)
		updateData     *model.Committee
		revision       uint64
		expectError    bool
		errorType      string
		validateResult func(*testing.T, *model.Committee)
	}{
		{
			name: "successful basic update",
			setupCommittee: func(mockRepo *mock.MockRepository) (*model.Committee, uint64) {
				mockRepo.AddProject("project-1", "test-project", "Test Project")

				committee := &model.Committee{
					CommitteeBase: model.CommitteeBase{
						UID:         "committee-1",
						ProjectUID:  "project-1",
						Name:        "Original Committee",
						Category:    "governance",
						Description: "Original description",
					},
				}
				mockRepo.AddCommittee(committee)
				return committee, uint64(1)
			},
			updateData: &model.Committee{
				CommitteeBase: model.CommitteeBase{
					UID:         "committee-1",
					ProjectUID:  "project-1",
					Name:        "Updated Committee",
					Category:    "technical",
					Description: "Updated description",
				},
			},
			revision:    uint64(1),
			expectError: false,
			validateResult: func(t *testing.T, result *model.Committee) {
				assert.Equal(t, "Updated Committee", result.Name)
				assert.Equal(t, "technical", result.Category)
				assert.Equal(t, "Updated description", result.Description)
			},
		},
		{
			name: "committee not found",
			setupCommittee: func(mockRepo *mock.MockRepository) (*model.Committee, uint64) {
				return nil, uint64(0)
			},
			updateData: &model.Committee{
				CommitteeBase: model.CommitteeBase{
					UID:        "nonexistent-committee",
					ProjectUID: "project-1",
					Name:       "Updated Committee",
					Category:   "governance",
				},
			},
			revision:    uint64(1),
			expectError: true,
			errorType:   "NotFound",
		},
		{
			name: "revision mismatch - optimistic locking",
			setupCommittee: func(mockRepo *mock.MockRepository) (*model.Committee, uint64) {

				mockRepo.AddProject("project-1", "test-project", "Test Project")

				committee := &model.Committee{
					CommitteeBase: model.CommitteeBase{
						UID:        "committee-1",
						ProjectUID: "project-1",
						Name:       "Original Committee",
						Category:   "governance",
					},
				}
				mockRepo.AddCommittee(committee)
				return committee, uint64(1) // Current revision is 1
			},
			updateData: &model.Committee{
				CommitteeBase: model.CommitteeBase{
					UID:        "committee-1",
					ProjectUID: "project-1",
					Name:       "Updated Committee",
					Category:   "governance",
				},
			},
			revision:    uint64(2), // Trying to update with wrong revision
			expectError: true,
			errorType:   "Conflict",
		},
		{
			name: "project change - valid new project",
			setupCommittee: func(mockRepo *mock.MockRepository) (*model.Committee, uint64) {

				mockRepo.AddProject("project-1", "old-project", "Old Project")
				mockRepo.AddProject("project-2", "new-project", "New Project")

				committee := &model.Committee{
					CommitteeBase: model.CommitteeBase{
						UID:        "committee-1",
						ProjectUID: "project-1",
						Name:       "Test Committee",
						Category:   "governance",
					},
				}
				mockRepo.AddCommittee(committee)
				return committee, uint64(1)
			},
			updateData: &model.Committee{
				CommitteeBase: model.CommitteeBase{
					UID:        "committee-1",
					ProjectUID: "project-2", // Changing project
					Name:       "Test Committee",
					Category:   "governance",
				},
			},
			revision:    uint64(1),
			expectError: false,
			validateResult: func(t *testing.T, result *model.Committee) {
				assert.Equal(t, "project-2", result.ProjectUID)
				assert.Equal(t, "New Project", result.ProjectName)
			},
		},
		{
			name: "project change - invalid project",
			setupCommittee: func(mockRepo *mock.MockRepository) (*model.Committee, uint64) {

				mockRepo.AddProject("project-1", "test-project", "Test Project")

				committee := &model.Committee{
					CommitteeBase: model.CommitteeBase{
						UID:        "committee-1",
						ProjectUID: "project-1",
						Name:       "Test Committee",
						Category:   "governance",
					},
				}
				mockRepo.AddCommittee(committee)
				return committee, uint64(1)
			},
			updateData: &model.Committee{
				CommitteeBase: model.CommitteeBase{
					UID:        "committee-1",
					ProjectUID: "nonexistent-project",
					Name:       "Test Committee",
					Category:   "governance",
				},
			},
			revision:    uint64(1),
			expectError: true,
			errorType:   "NotFound",
		},
		{
			name: "name change - unique name",
			setupCommittee: func(mockRepo *mock.MockRepository) (*model.Committee, uint64) {

				mockRepo.AddProject("project-1", "test-project", "Test Project")

				committee := &model.Committee{
					CommitteeBase: model.CommitteeBase{
						UID:        "committee-1",
						ProjectUID: "project-1",
						Name:       "Original Name",
						Category:   "governance",
					},
				}
				mockRepo.AddCommittee(committee)
				return committee, uint64(1)
			},
			updateData: &model.Committee{
				CommitteeBase: model.CommitteeBase{
					UID:        "committee-1",
					ProjectUID: "project-1",
					Name:       "New Unique Name",
					Category:   "governance",
				},
			},
			revision:    uint64(1),
			expectError: false,
			validateResult: func(t *testing.T, result *model.Committee) {
				assert.Equal(t, "New Unique Name", result.Name)
			},
		},
		{
			name: "name change - conflicting name",
			setupCommittee: func(mockRepo *mock.MockRepository) (*model.Committee, uint64) {

				mockRepo.AddProject("project-1", "test-project", "Test Project")

				// Add existing committee
				committee1 := &model.Committee{
					CommitteeBase: model.CommitteeBase{
						UID:        "committee-1",
						ProjectUID: "project-1",
						Name:       "Original Name",
						Category:   "governance",
					},
				}
				mockRepo.AddCommittee(committee1)

				// Add another committee with conflicting name
				committee2 := &model.Committee{
					CommitteeBase: model.CommitteeBase{
						UID:        "committee-2",
						ProjectUID: "project-1",
						Name:       "Conflicting Name",
						Category:   "technical",
					},
				}
				mockRepo.AddCommittee(committee2)

				return committee1, uint64(1)
			},
			updateData: &model.Committee{
				CommitteeBase: model.CommitteeBase{
					UID:        "committee-1",
					ProjectUID: "project-1",
					Name:       "Conflicting Name", // This name already exists
					Category:   "governance",
				},
			},
			revision:    uint64(1),
			expectError: true,
			errorType:   "Conflict",
		},
		{
			name: "parent change - valid parent",
			setupCommittee: func(mockRepo *mock.MockRepository) (*model.Committee, uint64) {

				mockRepo.AddProject("project-1", "test-project", "Test Project")

				// Add parent committee
				parentCommittee := &model.Committee{
					CommitteeBase: model.CommitteeBase{
						UID:        "parent-committee",
						ProjectUID: "project-1",
						Name:       "Parent Committee",
						Category:   "governance",
					},
				}
				mockRepo.AddCommittee(parentCommittee)

				// Add child committee
				childCommittee := &model.Committee{
					CommitteeBase: model.CommitteeBase{
						UID:        "child-committee",
						ProjectUID: "project-1",
						Name:       "Child Committee",
						Category:   "technical",
					},
				}
				mockRepo.AddCommittee(childCommittee)

				return childCommittee, uint64(1)
			},
			updateData: &model.Committee{
				CommitteeBase: model.CommitteeBase{
					UID:        "child-committee",
					ProjectUID: "project-1",
					Name:       "Child Committee",
					Category:   "technical",
					ParentUID:  func() *string { s := "parent-committee"; return &s }(),
				},
			},
			revision:    uint64(1),
			expectError: false,
			validateResult: func(t *testing.T, result *model.Committee) {
				require.NotNil(t, result.ParentUID)
				assert.Equal(t, "parent-committee", *result.ParentUID)
			},
		},
		{
			name: "parent change - invalid parent",
			setupCommittee: func(mockRepo *mock.MockRepository) (*model.Committee, uint64) {

				mockRepo.AddProject("project-1", "test-project", "Test Project")

				committee := &model.Committee{
					CommitteeBase: model.CommitteeBase{
						UID:        "committee-1",
						ProjectUID: "project-1",
						Name:       "Test Committee",
						Category:   "governance",
					},
				}
				mockRepo.AddCommittee(committee)
				return committee, uint64(1)
			},
			updateData: &model.Committee{
				CommitteeBase: model.CommitteeBase{
					UID:        "committee-1",
					ProjectUID: "project-1",
					Name:       "Test Committee",
					Category:   "governance",
					ParentUID:  func() *string { s := "nonexistent-parent"; return &s }(),
				},
			},
			revision:    uint64(1),
			expectError: true,
			errorType:   "NotFound",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			// Setup
			mockRepo := mock.NewMockRepository()
			mockRepo.ClearAll()

			var existingCommittee *model.Committee
			var currentRevision uint64

			if tc.setupCommittee != nil {
				existingCommittee, currentRevision = tc.setupCommittee(mockRepo)
			}

			// If we have an existing committee but no mock repo setup, add it
			if existingCommittee != nil && mockRepo.GetCommitteeCount() == 0 {
				if existingCommittee.ProjectUID != "" {
					mockRepo.AddProject(existingCommittee.ProjectUID, "test-project", "Test Project")
				}
				mockRepo.AddCommittee(existingCommittee)
			}

			committeeReader := mock.NewMockCommitteeReader(mockRepo)
			committeeWriter := NewTestMockCommitteeWriter(mockRepo)
			projectReader := mock.NewMockProjectRetriever(mockRepo)
			committeePublisher := mock.NewMockCommitteePublisher()

			orchestrator := NewCommitteeWriterOrchestrator(
				WithCommitteeRetriever(committeeReader),
				WithCommitteeWriter(committeeWriter),
				WithProjectRetriever(projectReader),
				WithCommitteePublisher(committeePublisher),
			)

			// Use current revision if not specified in test case
			revision := tc.revision
			if revision == 0 && currentRevision > 0 {
				revision = currentRevision
			}

			// Execute
			ctx := context.Background()
			result, err := orchestrator.Update(ctx, tc.updateData, revision, false)

			// Validate
			if tc.expectError {
				assert.Error(t, err)
				assert.Nil(t, result)
				if tc.errorType != "" {
					switch tc.errorType {
					case "NotFound":
						var notFoundErr errs.NotFound
						assert.True(t, errors.As(err, &notFoundErr), "Expected NotFound error, got: %v", err)
					case "Conflict":
						var conflictErr errs.Conflict
						assert.True(t, errors.As(err, &conflictErr), "Expected Conflict error, got: %v", err)
					case "Validation":
						var validationErr errs.Validation
						assert.True(t, errors.As(err, &validationErr), "Expected Validation error, got: %v", err)
					}
				}
			} else {
				assert.NoError(t, err)
				assert.NotNil(t, result)
				assert.Equal(t, tc.updateData.CommitteeBase.UID, result.CommitteeBase.UID)

				if tc.validateResult != nil {
					tc.validateResult(t, result)
				}
			}
		})
	}
}

// TestCommitteeWriterOrchestrator_Update_ReadonlyFieldsPreservation guards against
// regressing LFXV2-3304: total_members, total_voting_repos, and has_mailing_list are
// readonly/computed fields absent from the update payload (see CommitteeBaseAttributes
// in cmd/committee-api/design/type.go), so Update must carry them forward from the
// existing record rather than let them reset to their zero value.
func TestCommitteeWriterOrchestrator_Update_ReadonlyFieldsPreservation(t *testing.T) {
	mockRepo := mock.NewMockRepository()
	mockRepo.ClearAll()
	mockRepo.AddProject("project-1", "test-project", "Test Project")

	existingCommittee := &model.Committee{
		CommitteeBase: model.CommitteeBase{
			UID:              "committee-1",
			ProjectUID:       "project-1",
			Name:             "Original Committee",
			Category:         "governance",
			TotalMembers:     42,
			TotalVotingRepos: 3,
			HasMailingList:   true,
		},
	}
	mockRepo.AddCommittee(existingCommittee)

	orchestrator := NewCommitteeWriterOrchestrator(
		WithCommitteeRetriever(mock.NewMockCommitteeReader(mockRepo)),
		WithCommitteeWriter(NewTestMockCommitteeWriter(mockRepo)),
		WithProjectRetriever(mock.NewMockProjectRetriever(mockRepo)),
		WithCommitteePublisher(mock.NewMockCommitteePublisher()),
	)

	// The update payload never carries these fields — they're readonly/computed,
	// so a caller (e.g. the generated Goa payload) always sends the zero value here.
	updateData := &model.Committee{
		CommitteeBase: model.CommitteeBase{
			UID:        "committee-1",
			ProjectUID: "project-1",
			Name:       "Updated Committee",
			Category:   "technical",
		},
	}

	result, err := orchestrator.Update(context.Background(), updateData, uint64(1), false)

	assert.NoError(t, err)
	assert.NotNil(t, result)
	assert.Equal(t, "Updated Committee", result.Name)
	assert.Equal(t, 42, result.TotalMembers)
	assert.Equal(t, 3, result.TotalVotingRepos)
	assert.True(t, result.HasMailingList)
}

// TestCommitteeWriterOrchestrator_Update_CharterURLValidation checks that Update validates only a
// changed charter URL, so a stored legacy URL that fails the check does not block unrelated edits.
func TestCommitteeWriterOrchestrator_Update_CharterURLValidation(t *testing.T) {
	legacyURL := (&url.URL{Scheme: "https", Host: "example.org", Path: "/charter.pdf", User: url.UserPassword("first-last", "secret")}).String()
	tests := []struct {
		name        string
		storedURL   string
		charter     *model.Charter
		expectError bool
		expectedURL string
	}{
		{
			name:        "unchanged legacy URL is kept",
			storedURL:   legacyURL,
			charter:     &model.Charter{URL: legacyURL},
			expectedURL: legacyURL,
		},
		{
			name:        "absent charter keeps legacy URL",
			storedURL:   legacyURL,
			expectedURL: legacyURL,
		},
		{
			name:        "legacy URL replaced with a valid one",
			storedURL:   legacyURL,
			charter:     &model.Charter{URL: "https://example.org/charter.pdf"},
			expectedURL: "https://example.org/charter.pdf",
		},
		{
			name:        "legacy URL cleared",
			storedURL:   legacyURL,
			charter:     &model.Charter{URL: ""},
			expectedURL: "",
		},
		{
			name:        "new URL with credentials is rejected",
			storedURL:   "https://example.org/charter.pdf",
			charter:     &model.Charter{URL: legacyURL},
			expectError: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mockRepo := mock.NewMockRepository()
			mockRepo.ClearAll()
			mockRepo.AddProject("project-1", "test-project", "Test Project")
			mockRepo.AddCommittee(&model.Committee{
				CommitteeBase: model.CommitteeBase{
					UID:        "committee-1",
					ProjectUID: "project-1",
					Name:       "Original Committee",
					Category:   "governance",
					Charter:    &model.Charter{URL: tc.storedURL, Version: 1},
				},
			})

			orchestrator := NewCommitteeWriterOrchestrator(
				WithCommitteeRetriever(mock.NewMockCommitteeReader(mockRepo)),
				WithCommitteeWriter(NewTestMockCommitteeWriter(mockRepo)),
				WithProjectRetriever(mock.NewMockProjectRetriever(mockRepo)),
				WithCommitteePublisher(mock.NewMockCommitteePublisher()),
			)

			result, err := orchestrator.Update(context.Background(), &model.Committee{
				CommitteeBase: model.CommitteeBase{
					UID:        "committee-1",
					ProjectUID: "project-1",
					Name:       "Updated Committee",
					Category:   "governance",
					Charter:    tc.charter,
				},
			}, uint64(1), false)

			if tc.expectError {
				var validationErr errs.Validation
				require.ErrorAs(t, err, &validationErr)
				assert.NotContains(t, err.Error(), "secret")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, "Updated Committee", result.Name)
			require.NotNil(t, result.Charter)
			assert.Equal(t, tc.expectedURL, result.Charter.URL)
		})
	}
}

// TestCommitteeWriterOrchestrator_Update_IgnoresExplicitComputedFieldOverride guards
// the other direction: Update() is the client-facing base-update path and must never
// let a caller-supplied value win for these computed fields, even if one is set on the
// payload. Computed-field sync (total_members drift correction, has_mailing_list
// toggling) must go through the dedicated storage writers (UpdateTotalMembers,
// UpdateHasMailingList) instead — never through Update().
func TestCommitteeWriterOrchestrator_Update_IgnoresExplicitComputedFieldOverride(t *testing.T) {
	mockRepo := mock.NewMockRepository()
	mockRepo.ClearAll()
	mockRepo.AddProject("project-1", "test-project", "Test Project")

	existingCommittee := &model.Committee{
		CommitteeBase: model.CommitteeBase{
			UID:              "committee-1",
			ProjectUID:       "project-1",
			Name:             "Original Committee",
			Category:         "governance",
			TotalMembers:     42,
			TotalVotingRepos: 3,
			HasMailingList:   true,
		},
	}
	mockRepo.AddCommittee(existingCommittee)

	orchestrator := NewCommitteeWriterOrchestrator(
		WithCommitteeRetriever(mock.NewMockCommitteeReader(mockRepo)),
		WithCommitteeWriter(NewTestMockCommitteeWriter(mockRepo)),
		WithProjectRetriever(mock.NewMockProjectRetriever(mockRepo)),
		WithCommitteePublisher(mock.NewMockCommitteePublisher()),
	)

	// A caller should never be able to smuggle a computed-field change through the
	// generic Update() path — even an explicit, non-zero value must be ignored.
	updateData := &model.Committee{
		CommitteeBase: model.CommitteeBase{
			UID:              "committee-1",
			ProjectUID:       "project-1",
			Name:             "Updated Committee",
			Category:         "technical",
			TotalMembers:     999,
			TotalVotingRepos: 99,
			HasMailingList:   false,
		},
	}

	result, err := orchestrator.Update(context.Background(), updateData, uint64(1), false)

	assert.NoError(t, err)
	assert.NotNil(t, result)
	assert.Equal(t, "Updated Committee", result.Name)
	assert.Equal(t, 42, result.TotalMembers, "TotalMembers must be preserved from existing, not the caller's override")
	assert.Equal(t, 3, result.TotalVotingRepos, "TotalVotingRepos must be preserved from existing, not the caller's override")
	assert.True(t, result.HasMailingList, "HasMailingList must be preserved from existing, not the caller's override")
}

func TestCommitteeWriterOrchestrator_Update_SSO_Scenarios(t *testing.T) {
	tests := []struct {
		name           string
		setupCommittee func(*mock.MockRepository) *model.Committee
		updateData     *model.Committee
		expectError    bool
		errorType      string
		validateResult func(*testing.T, *model.Committee)
	}{
		{
			name: "SSO enabled without name change - no SSO update",
			setupCommittee: func(mockRepo *mock.MockRepository) *model.Committee {
				mockRepo.AddProject("project-1", "test-project", "Test Project")
				committee := &model.Committee{
					CommitteeBase: model.CommitteeBase{
						UID:             "committee-1",
						ProjectUID:      "project-1",
						Name:            "SSO Committee",
						Category:        "governance",
						SSOGroupEnabled: true,
						SSOGroupName:    "test-project-sso-committee",
					},
				}
				mockRepo.AddCommittee(committee)
				return committee
			},
			updateData: &model.Committee{
				CommitteeBase: model.CommitteeBase{
					UID:             "committee-1",
					ProjectUID:      "project-1",
					Name:            "SSO Committee", // Same name
					Category:        "technical",     // Different category
					SSOGroupEnabled: true,
				},
			},
			expectError: false,
			validateResult: func(t *testing.T, result *model.Committee) {
				assert.Equal(t, "SSO Committee", result.Name)
				assert.Equal(t, "technical", result.Category)
				assert.True(t, result.SSOGroupEnabled)
				assert.Equal(t, "test-project-sso-committee", result.SSOGroupName) // Should remain unchanged
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			// Setup
			mockRepo := mock.NewMockRepository()
			mockRepo.ClearAll()

			_ = tc.setupCommittee(mockRepo)

			committeeReader := mock.NewMockCommitteeReader(mockRepo)
			committeeWriter := NewTestMockCommitteeWriter(mockRepo)
			projectReader := mock.NewMockProjectRetriever(mockRepo)
			committeePublisher := mock.NewMockCommitteePublisher()

			orchestrator := NewCommitteeWriterOrchestrator(
				WithCommitteeRetriever(committeeReader),
				WithCommitteeWriter(committeeWriter),
				WithProjectRetriever(projectReader),
				WithCommitteePublisher(committeePublisher),
			)

			// Execute
			ctx := context.Background()
			result, err := orchestrator.Update(ctx, tc.updateData, uint64(1), false)

			// Validate
			if tc.expectError {
				assert.Error(t, err)
				assert.Nil(t, result)
				if tc.errorType != "" {
					switch tc.errorType {
					case "NotFound":
						var notFoundErr errs.NotFound
						assert.True(t, errors.As(err, &notFoundErr), "Expected NotFound error, got: %v", err)
					case "Conflict":
						var conflictErr errs.Conflict
						assert.True(t, errors.As(err, &conflictErr), "Expected Conflict error, got: %v", err)
					case "Unexpected":
						var unexpectedErr errs.Unexpected
						assert.True(t, errors.As(err, &unexpectedErr), "Expected Unexpected error, got: %v", err)
					}
				}
			} else {
				assert.NoError(t, err)
				assert.NotNil(t, result)
				assert.Equal(t, tc.updateData.CommitteeBase.UID, result.CommitteeBase.UID)

				if tc.validateResult != nil {
					tc.validateResult(t, result)
				}
			}
		})
	}
}

func TestCommitteeWriterOrchestrator_Update_PublishingErrors(t *testing.T) {
	testCases := []struct {
		name           string
		indexerError   error
		accessError    error
		expectComplete bool
	}{
		{
			name:           "successful update with successful publishing",
			indexerError:   nil,
			accessError:    nil,
			expectComplete: true,
		},
		{
			name:           "indexer error does not fail update",
			indexerError:   errors.New("indexer publishing failed"),
			accessError:    nil,
			expectComplete: true,
		},
		{
			name:           "access error does not fail update",
			indexerError:   nil,
			accessError:    errors.New("access publishing failed"),
			expectComplete: true,
		},
		{
			name:           "both publishing errors do not fail update",
			indexerError:   errors.New("indexer publishing failed"),
			accessError:    errors.New("access publishing failed"),
			expectComplete: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			// Setup
			mockRepo := mock.NewMockRepository()
			mockRepo.ClearAll()
			mockRepo.AddProject("project-1", "test-project", "Test Project")

			// Add existing committee
			existingCommittee := &model.Committee{
				CommitteeBase: model.CommitteeBase{
					UID:        "committee-1",
					ProjectUID: "project-1",
					Name:       "Original Committee",
					Category:   "governance",
				},
			}
			mockRepo.AddCommittee(existingCommittee)

			committeeReader := mock.NewMockCommitteeReader(mockRepo)
			committeeWriter := NewTestMockCommitteeWriter(mockRepo)
			projectReader := mock.NewMockProjectRetriever(mockRepo)

			// Use custom publisher that can return errors
			committeePublisher := &MockCommitteePublisherWithError{
				indexerError: tc.indexerError,
				accessError:  tc.accessError,
			}

			orchestrator := NewCommitteeWriterOrchestrator(
				WithCommitteeRetriever(committeeReader),
				WithCommitteeWriter(committeeWriter),
				WithProjectRetriever(projectReader),
				WithCommitteePublisher(committeePublisher),
			)

			updateData := &model.Committee{
				CommitteeBase: model.CommitteeBase{
					UID:        "committee-1",
					ProjectUID: "project-1",
					Name:       "Updated Committee",
					Category:   "technical",
				},
			}

			// Execute
			ctx := context.Background()
			result, err := orchestrator.Update(ctx, updateData, uint64(1), false)

			// Validate
			if tc.expectComplete {
				assert.NoError(t, err)
				assert.NotNil(t, result)
				assert.Equal(t, "Updated Committee", result.Name)
				assert.Equal(t, "technical", result.Category)
			} else {
				assert.Error(t, err)
				assert.Nil(t, result)
			}
		})
	}
}

func TestCommitteeWriterOrchestrator_UpdateSettings_PublishingErrors(t *testing.T) {
	testCases := []struct {
		name           string
		indexerError   error
		accessError    error
		expectComplete bool
	}{
		{
			name:           "successful update with successful publishing",
			indexerError:   nil,
			accessError:    nil,
			expectComplete: true,
		},
		{
			name:           "indexer error does not fail settings update",
			indexerError:   errors.New("indexer publishing failed"),
			accessError:    nil,
			expectComplete: true,
		},
		{
			name:           "access error does not fail settings update",
			indexerError:   nil,
			accessError:    errors.New("access publishing failed"),
			expectComplete: true,
		},
		{
			name:           "both publishing errors do not fail settings update",
			indexerError:   errors.New("indexer publishing failed"),
			accessError:    errors.New("access publishing failed"),
			expectComplete: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			// Setup
			mockRepo := mock.NewMockRepository()
			mockRepo.ClearAll()
			mockRepo.AddProject("project-1", "test-project", "Test Project")

			// Add existing committee with settings
			existingCommittee := &model.Committee{
				CommitteeBase: model.CommitteeBase{
					UID:        "committee-1",
					ProjectUID: "project-1",
					Name:       "Test Committee",
					Category:   "governance",
				},
				CommitteeSettings: &model.CommitteeSettings{
					UID:                   "committee-1",
					BusinessEmailRequired: false,
					Writers:               []model.CommitteeUser{{Username: "old-writer@example.com"}},
					Auditors:              []model.CommitteeUser{{Username: "old-auditor@example.com"}},
					CreatedAt:             time.Now().Add(-24 * time.Hour),
					UpdatedAt:             time.Now().Add(-1 * time.Hour),
				},
			}
			mockRepo.AddCommittee(existingCommittee)

			committeeReader := mock.NewMockCommitteeReader(mockRepo)
			committeeWriter := NewTestMockCommitteeWriter(mockRepo)
			projectReader := mock.NewMockProjectRetriever(mockRepo)

			// Use custom publisher that can return errors
			committeePublisher := &MockCommitteePublisherWithError{
				indexerError: tc.indexerError,
				accessError:  tc.accessError,
			}

			orchestrator := NewCommitteeWriterOrchestrator(
				WithCommitteeRetriever(committeeReader),
				WithCommitteeWriter(committeeWriter),
				WithProjectRetriever(projectReader),
				WithCommitteePublisher(committeePublisher),
			)

			updateSettings := &model.CommitteeSettings{
				UID:                   "committee-1",
				BusinessEmailRequired: true,
				Writers:               []model.CommitteeUser{{Username: "new-writer@example.com"}},
				Auditors:              []model.CommitteeUser{{Username: "new-auditor@example.com"}},
			}

			// Execute
			ctx := context.Background()
			result, err := orchestrator.UpdateSettings(ctx, updateSettings, uint64(1), false)

			// Validate
			if tc.expectComplete {
				assert.NoError(t, err)
				assert.NotNil(t, result)
				assert.Equal(t, "committee-1", result.UID)
				assert.True(t, result.BusinessEmailRequired)
				assert.Equal(t, []model.CommitteeUser{{Username: "new-writer@example.com"}}, result.Writers)
				assert.Equal(t, []model.CommitteeUser{{Username: "new-auditor@example.com"}}, result.Auditors)
			} else {
				assert.Error(t, err)
				assert.Nil(t, result)
			}
		})
	}
}

func TestCommitteeWriterOrchestrator_UpdateSettings_WritersAuditorsPreservation(t *testing.T) {
	tests := []struct {
		name               string
		existingWriters    []model.CommitteeUser
		existingAuditors   []model.CommitteeUser
		updateWriters      []model.CommitteeUser // nil = omitted, []CommitteeUser{} = explicit clear
		updateAuditors     []model.CommitteeUser
		wantWriters        []model.CommitteeUser
		wantAuditors       []model.CommitteeUser
		existingReviewedAt *string
		existingReviewedBy *string
		updateReviewedAt   *string
		updateReviewedBy   *string
		wantReviewedAt     *string
		wantReviewedBy     *string
	}{
		{
			name:             "omitting writers/auditors preserves existing values",
			existingWriters:  []model.CommitteeUser{{Username: "existing-writer"}},
			existingAuditors: []model.CommitteeUser{{Username: "existing-auditor"}},
			updateWriters:    nil, // omitted
			updateAuditors:   nil, // omitted
			wantWriters:      []model.CommitteeUser{{Username: "existing-writer"}},
			wantAuditors:     []model.CommitteeUser{{Username: "existing-auditor"}},
		},
		{
			name:             "explicit empty slice clears writers/auditors",
			existingWriters:  []model.CommitteeUser{{Username: "existing-writer"}},
			existingAuditors: []model.CommitteeUser{{Username: "existing-auditor"}},
			updateWriters:    []model.CommitteeUser{}, // explicit clear
			updateAuditors:   []model.CommitteeUser{}, // explicit clear
			wantWriters:      []model.CommitteeUser{},
			wantAuditors:     []model.CommitteeUser{},
		},
		{
			name:             "providing new writers replaces existing",
			existingWriters:  []model.CommitteeUser{{Username: "old-writer"}},
			existingAuditors: []model.CommitteeUser{{Username: "old-auditor"}},
			updateWriters:    []model.CommitteeUser{{Username: "new-writer"}},
			updateAuditors:   []model.CommitteeUser{{Username: "new-auditor"}},
			wantWriters:      []model.CommitteeUser{{Username: "new-writer"}},
			wantAuditors:     []model.CommitteeUser{{Username: "new-auditor"}},
		},
		{
			name:               "omitting review fields preserves last attestation",
			existingReviewedAt: stringPtr("2026-01-01T00:00:00Z"),
			existingReviewedBy: stringPtr("old-reviewer"),
			wantReviewedAt:     stringPtr("2026-01-01T00:00:00Z"),
			wantReviewedBy:     stringPtr("old-reviewer"),
		},
		{
			name:               "review fields can be replaced",
			existingReviewedAt: stringPtr("2026-01-01T00:00:00Z"),
			existingReviewedBy: stringPtr("old-reviewer"),
			updateReviewedAt:   stringPtr("2026-02-01T00:00:00Z"),
			updateReviewedBy:   stringPtr("new-reviewer"),
			wantReviewedAt:     stringPtr("2026-02-01T00:00:00Z"),
			wantReviewedBy:     stringPtr("new-reviewer"),
		},
		{
			name:               "updating reviewer preserves review time",
			existingReviewedAt: stringPtr("2026-01-01T00:00:00Z"),
			existingReviewedBy: stringPtr("old-reviewer"),
			updateReviewedBy:   stringPtr("new-reviewer"),
			wantReviewedAt:     stringPtr("2026-01-01T00:00:00Z"),
			wantReviewedBy:     stringPtr("new-reviewer"),
		},
		{
			name:               "trusted clear marker clears both review fields",
			existingReviewedAt: stringPtr("2026-01-01T00:00:00Z"),
			existingReviewedBy: stringPtr("old-reviewer"),
			updateReviewedBy:   stringPtr(""),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mockRepo := mock.NewMockRepository()
			mockRepo.ClearAll()
			mockRepo.AddProject("project-1", "test-project", "Test Project")

			existingCommittee := &model.Committee{
				CommitteeBase: model.CommitteeBase{
					UID:        "committee-1",
					ProjectUID: "project-1",
					Name:       "Test Committee",
					Category:   "governance",
				},
				CommitteeSettings: &model.CommitteeSettings{
					UID:                   "committee-1",
					BusinessEmailRequired: false,
					Writers:               tc.existingWriters,
					Auditors:              tc.existingAuditors,
					LastReviewedAt:        tc.existingReviewedAt,
					LastReviewedBy:        tc.existingReviewedBy,
					CreatedAt:             time.Now().Add(-24 * time.Hour),
					UpdatedAt:             time.Now().Add(-1 * time.Hour),
				},
			}
			mockRepo.AddCommittee(existingCommittee)

			orchestrator := NewCommitteeWriterOrchestrator(
				WithCommitteeRetriever(mock.NewMockCommitteeReader(mockRepo)),
				WithCommitteeWriter(NewTestMockCommitteeWriter(mockRepo)),
				WithProjectRetriever(mock.NewMockProjectRetriever(mockRepo)),
				WithCommitteePublisher(mock.NewMockCommitteePublisher()),
			)

			updateSettings := &model.CommitteeSettings{
				UID:                   "committee-1",
				BusinessEmailRequired: true,
				Writers:               tc.updateWriters,
				Auditors:              tc.updateAuditors,
				LastReviewedAt:        tc.updateReviewedAt,
				LastReviewedBy:        tc.updateReviewedBy,
			}

			result, err := orchestrator.UpdateSettings(context.Background(), updateSettings, uint64(1), false)

			assert.NoError(t, err)
			assert.NotNil(t, result)
			assert.Equal(t, tc.wantWriters, result.Writers)
			assert.Equal(t, tc.wantAuditors, result.Auditors)
			assert.Equal(t, tc.wantReviewedAt, result.LastReviewedAt)
			assert.Equal(t, tc.wantReviewedBy, result.LastReviewedBy)
		})
	}
}

func TestCommitteeWriterOrchestrator_UpdateSettings_ChatWebhookURLSemantics(t *testing.T) {
	storedURL := "https://hooks.slack.example.org/services/TXXXXXXXX/BXXXXXXXX/placeholder"
	newURL := "https://hooks.slack.example.org/services/TYYYYYYYY/BYYYYYYYY/newtoken"
	emptyStr := ""

	tests := []struct {
		name        string
		existingURL *string
		updateURL   *string // nil = omitted, ptr("") = explicit clear, ptr(url) = replace
		wantURL     *string
	}{
		{
			name:        "omitting field preserves existing URL",
			existingURL: &storedURL,
			updateURL:   nil,
			wantURL:     &storedURL,
		},
		{
			name:        "empty string clears existing URL",
			existingURL: &storedURL,
			updateURL:   &emptyStr,
			wantURL:     nil,
		},
		{
			name:        "new HTTPS URL replaces existing",
			existingURL: &storedURL,
			updateURL:   &newURL,
			wantURL:     &newURL,
		},
		{
			name:        "omitting field when no URL stored leaves it nil",
			existingURL: nil,
			updateURL:   nil,
			wantURL:     nil,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mockRepo := mock.NewMockRepository()
			mockRepo.ClearAll()
			mockRepo.AddProject("project-1", "test-project", "Test Project")

			existingCommittee := &model.Committee{
				CommitteeBase: model.CommitteeBase{
					UID:        "committee-1",
					ProjectUID: "project-1",
					Name:       "Test Committee",
					Category:   "governance",
				},
				CommitteeSettings: &model.CommitteeSettings{
					UID:            "committee-1",
					ChatWebhookURL: tc.existingURL,
					CreatedAt:      time.Now().Add(-24 * time.Hour),
					UpdatedAt:      time.Now().Add(-1 * time.Hour),
				},
			}
			mockRepo.AddCommittee(existingCommittee)

			orchestrator := NewCommitteeWriterOrchestrator(
				WithCommitteeRetriever(mock.NewMockCommitteeReader(mockRepo)),
				WithCommitteeWriter(NewTestMockCommitteeWriter(mockRepo)),
				WithProjectRetriever(mock.NewMockProjectRetriever(mockRepo)),
				WithCommitteePublisher(mock.NewMockCommitteePublisher()),
			)

			updateSettings := &model.CommitteeSettings{
				UID:            "committee-1",
				ChatWebhookURL: tc.updateURL,
			}

			result, err := orchestrator.UpdateSettings(context.Background(), updateSettings, uint64(1), false)

			assert.NoError(t, err)
			assert.NotNil(t, result)
			assert.Equal(t, tc.wantURL, result.ChatWebhookURL)
		})
	}
}

func TestCommitteeWriterOrchestrator_Delete(t *testing.T) {
	tests := []struct {
		name           string
		setupCommittee func(*mock.MockRepository) (*model.Committee, uint64)
		uid            string
		revision       uint64
		expectError    bool
		errorType      string
		validateResult func(*testing.T, *mock.MockRepository)
	}{
		{
			name: "successful delete without SSO group",
			setupCommittee: func(mockRepo *mock.MockRepository) (*model.Committee, uint64) {
				mockRepo.AddProject("project-1", "test-project", "Test Project")

				committee := &model.Committee{
					CommitteeBase: model.CommitteeBase{
						UID:             "committee-1",
						ProjectUID:      "project-1",
						Name:            "Test Committee",
						Category:        "governance",
						Description:     "Test description",
						SSOGroupEnabled: false,
					},
					CommitteeSettings: &model.CommitteeSettings{
						UID:                   "committee-1",
						BusinessEmailRequired: true,
						Writers:               []model.CommitteeUser{{Username: "writer1"}},
						Auditors:              []model.CommitteeUser{{Username: "auditor1"}},
					},
				}
				mockRepo.AddCommittee(committee)
				return committee, uint64(1)
			},
			uid:         "committee-1",
			revision:    uint64(1),
			expectError: false,
			validateResult: func(t *testing.T, mockRepo *mock.MockRepository) {
				// Verify committee is deleted by trying to get it
				_, _, err := mockRepo.GetBase(context.Background(), "committee-1")
				var notFoundErr errs.NotFound
				assert.True(t, errors.As(err, &notFoundErr), "Committee should be deleted")

				// Verify settings are deleted
				_, _, err = mockRepo.GetSettings(context.Background(), "committee-1")
				assert.True(t, errors.As(err, &notFoundErr), "Committee settings should be deleted")
			},
		},
		{
			name: "successful delete with SSO group",
			setupCommittee: func(mockRepo *mock.MockRepository) (*model.Committee, uint64) {
				mockRepo.AddProject("project-1", "test-project", "Test Project")

				committee := &model.Committee{
					CommitteeBase: model.CommitteeBase{
						UID:             "committee-1",
						ProjectUID:      "project-1",
						Name:            "Test Committee",
						Category:        "governance",
						Description:     "Test description",
						SSOGroupEnabled: true,
						SSOGroupName:    "test-project-test-committee",
					},
					CommitteeSettings: &model.CommitteeSettings{
						UID:                   "committee-1",
						BusinessEmailRequired: true,
						Writers:               []model.CommitteeUser{{Username: "writer1"}},
						Auditors:              []model.CommitteeUser{{Username: "auditor1"}},
					},
				}
				mockRepo.AddCommittee(committee)
				return committee, uint64(1)
			},
			uid:         "committee-1",
			revision:    uint64(1),
			expectError: false,
			validateResult: func(t *testing.T, mockRepo *mock.MockRepository) {
				// Verify committee is deleted
				_, _, err := mockRepo.GetBase(context.Background(), "committee-1")
				var notFoundErr errs.NotFound
				assert.True(t, errors.As(err, &notFoundErr), "Committee should be deleted")

				// Verify settings are deleted
				_, _, err = mockRepo.GetSettings(context.Background(), "committee-1")
				assert.True(t, errors.As(err, &notFoundErr), "Committee settings should be deleted")
			},
		},
		{
			name: "delete with parent committee",
			setupCommittee: func(mockRepo *mock.MockRepository) (*model.Committee, uint64) {
				mockRepo.AddProject("project-1", "test-project", "Test Project")

				// Add parent committee
				parentCommittee := &model.Committee{
					CommitteeBase: model.CommitteeBase{
						UID:        "parent-committee",
						ProjectUID: "project-1",
						Name:       "Parent Committee",
						Category:   "governance",
					},
				}
				mockRepo.AddCommittee(parentCommittee)

				// Add child committee
				childCommittee := &model.Committee{
					CommitteeBase: model.CommitteeBase{
						UID:        "committee-1",
						ProjectUID: "project-1",
						Name:       "Child Committee",
						Category:   "technical",
						ParentUID:  stringPtr("parent-committee"),
					},
					CommitteeSettings: &model.CommitteeSettings{
						UID:                   "committee-1",
						BusinessEmailRequired: false,
					},
				}
				mockRepo.AddCommittee(childCommittee)
				return childCommittee, uint64(1)
			},
			uid:         "committee-1",
			revision:    uint64(1),
			expectError: false,
			validateResult: func(t *testing.T, mockRepo *mock.MockRepository) {
				// Verify child committee is deleted
				_, _, err := mockRepo.GetBase(context.Background(), "committee-1")
				var notFoundErr errs.NotFound
				assert.True(t, errors.As(err, &notFoundErr), "Child committee should be deleted")

				// Verify parent committee still exists
				_, _, err = mockRepo.GetBase(context.Background(), "parent-committee")
				assert.NoError(t, err, "Parent committee should still exist")
			},
		},
		{
			name: "delete non-existent committee",
			setupCommittee: func(mockRepo *mock.MockRepository) (*model.Committee, uint64) {
				mockRepo.AddProject("project-1", "test-project", "Test Project")
				return nil, uint64(1)
			},
			uid:         "non-existent-committee",
			revision:    uint64(1),
			expectError: true,
			errorType:   "NotFound",
		},
		{
			name: "delete with revision mismatch",
			setupCommittee: func(mockRepo *mock.MockRepository) (*model.Committee, uint64) {
				mockRepo.AddProject("project-1", "test-project", "Test Project")

				committee := &model.Committee{
					CommitteeBase: model.CommitteeBase{
						UID:        "committee-1",
						ProjectUID: "project-1",
						Name:       "Test Committee",
						Category:   "governance",
					},
				}
				mockRepo.AddCommittee(committee)
				// Note: Mock always returns revision 1, so we test with wrong revision
				return committee, uint64(1)
			},
			uid:         "committee-1",
			revision:    uint64(2), // Wrong revision - mock has revision 1
			expectError: true,
			errorType:   "Conflict",
		},
		{
			name: "delete committee without settings",
			setupCommittee: func(mockRepo *mock.MockRepository) (*model.Committee, uint64) {
				mockRepo.AddProject("project-1", "test-project", "Test Project")

				committee := &model.Committee{
					CommitteeBase: model.CommitteeBase{
						UID:        "committee-1",
						ProjectUID: "project-1",
						Name:       "Test Committee",
						Category:   "governance",
					},
					// No settings
					CommitteeSettings: nil,
				}
				mockRepo.AddCommittee(committee)
				return committee, uint64(1)
			},
			uid:         "committee-1",
			revision:    uint64(1),
			expectError: false,
			validateResult: func(t *testing.T, mockRepo *mock.MockRepository) {
				// Verify committee is deleted
				_, _, err := mockRepo.GetBase(context.Background(), "committee-1")
				var notFoundErr errs.NotFound
				assert.True(t, errors.As(err, &notFoundErr), "Committee should be deleted")
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Setup
			mockRepo := mock.NewMockRepository()
			mockRepo.ClearAll()

			var setupCommittee *model.Committee
			if tt.setupCommittee != nil {
				setupCommittee, _ = tt.setupCommittee(mockRepo)
			}

			committeeReader := mock.NewMockCommitteeReader(mockRepo)
			committeeWriter := NewTestMockCommitteeWriter(mockRepo)
			projectReader := mock.NewMockProjectRetriever(mockRepo)
			committeePublisher := mock.NewMockCommitteePublisher()

			orchestrator := NewCommitteeWriterOrchestrator(
				WithCommitteeRetriever(committeeReader),
				WithCommitteeWriter(committeeWriter),
				WithProjectRetriever(projectReader),
				WithCommitteePublisher(committeePublisher),
			)

			// Execute
			ctx := context.Background()
			err := orchestrator.Delete(ctx, tt.uid, tt.revision, false)

			// Validate
			if tt.expectError {
				require.Error(t, err)
				if tt.errorType != "" {
					switch tt.errorType {
					case "NotFound":
						var notFoundErr errs.NotFound
						assert.True(t, errors.As(err, &notFoundErr), "Expected NotFound error")
					case "Conflict":
						var conflictErr errs.Conflict
						assert.True(t, errors.As(err, &conflictErr), "Expected Conflict error")
					}
				}
			} else {
				require.NoError(t, err)
				if tt.validateResult != nil {
					tt.validateResult(t, mockRepo)
				}
			}

			// Additional validation for successful deletes
			if !tt.expectError && setupCommittee != nil {
				// Verify that the committee and settings are no longer accessible
				_, _, err := mockRepo.GetBase(ctx, tt.uid)
				var notFoundErr errs.NotFound
				assert.True(t, errors.As(err, &notFoundErr), "Committee should be deleted from repository")

				_, _, err = mockRepo.GetSettings(ctx, tt.uid)
				assert.True(t, errors.As(err, &notFoundErr), "Committee settings should be deleted from repository")
			}
		})
	}
}

func TestCommitteeWriterOrchestrator_DeleteAccessRouting(t *testing.T) {
	for _, sync := range []bool{true, false} {
		t.Run(fmt.Sprintf("sync=%t", sync), func(t *testing.T) {
			mockRepo := mock.NewMockRepository()
			mockRepo.ClearAll()
			mockRepo.AddProject("project-1", "test-project", "Test Project")
			mockRepo.AddCommittee(&model.Committee{
				CommitteeBase: model.CommitteeBase{
					UID:        "committee-1",
					ProjectUID: "project-1",
					Name:       "Test Committee",
					Category:   "governance",
				},
				CommitteeSettings: &model.CommitteeSettings{
					UID: "committee-1",
				},
			})

			publisher := &mock.MockCommitteePublisher{}
			orchestrator := NewCommitteeWriterOrchestrator(
				WithCommitteeRetriever(mock.NewMockCommitteeReader(mockRepo)),
				WithCommitteeWriter(NewTestMockCommitteeWriter(mockRepo)),
				WithProjectRetriever(mock.NewMockProjectRetriever(mockRepo)),
				WithCommitteePublisher(publisher),
			)

			err := orchestrator.Delete(context.Background(), "committee-1", 1, sync)

			require.NoError(t, err)
			assert.Equal(t, []bool{sync, sync}, publisher.IndexerSyncValues)
			assert.Equal(t, 1, publisher.DeleteAccessCallCount)
			assert.Zero(t, publisher.MemberPutCallCount)
			assert.Zero(t, publisher.MemberRemoveCallCount)

			msg, ok := publisher.LastDeleteAccessMessage.(fgatypes.GenericFGAMessage)
			require.True(t, ok)
			assert.Equal(t, "committee", msg.ObjectType)
			assert.Equal(t, "delete_access", msg.Operation)
			assert.Equal(t, fgatypes.GenericDeleteData{UID: "committee-1"}, msg.Data)
		})
	}
}

func TestCommitteeWriterOrchestrator_Delete_PublishingErrors(t *testing.T) {
	testCases := []struct {
		name           string
		indexerError   error
		accessError    error
		sync           bool
		expectComplete bool
	}{
		{
			name:           "successful delete with no publishing errors",
			indexerError:   nil,
			accessError:    nil,
			expectComplete: true,
		},
		{
			name:           "indexer error fails delete",
			indexerError:   errors.New("indexer publishing failed"),
			accessError:    nil,
			sync:           true,
			expectComplete: false,
		},
		{
			name:           "access error fails delete",
			indexerError:   nil,
			accessError:    errors.New("access publishing failed"),
			expectComplete: false,
		},
		{
			name:           "both publishing errors fail delete",
			indexerError:   errors.New("indexer publishing failed"),
			accessError:    errors.New("access publishing failed"),
			sync:           true,
			expectComplete: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			// Setup
			mockRepo := mock.NewMockRepository()
			mockRepo.ClearAll()
			mockRepo.AddProject("project-1", "test-project", "Test Project")

			// Add existing committee
			existingCommittee := &model.Committee{
				CommitteeBase: model.CommitteeBase{
					UID:             "committee-1",
					ProjectUID:      "project-1",
					Name:            "Test Committee",
					Category:        "governance",
					SSOGroupEnabled: true,
					SSOGroupName:    "test-project-test-committee",
				},
				CommitteeSettings: &model.CommitteeSettings{
					UID:                   "committee-1",
					BusinessEmailRequired: true,
					Writers:               []model.CommitteeUser{{Username: "writer1"}},
					Auditors:              []model.CommitteeUser{{Username: "auditor1"}},
				},
			}
			mockRepo.AddCommittee(existingCommittee)

			committeeReader := mock.NewMockCommitteeReader(mockRepo)
			committeeWriter := NewTestMockCommitteeWriter(mockRepo)
			projectReader := mock.NewMockProjectRetriever(mockRepo)

			// Use custom publisher that can return errors
			committeePublisher := &MockCommitteePublisherWithError{
				indexerError: tc.indexerError,
				accessError:  tc.accessError,
			}

			orchestrator := NewCommitteeWriterOrchestrator(
				WithCommitteeRetriever(committeeReader),
				WithCommitteeWriter(committeeWriter),
				WithProjectRetriever(projectReader),
				WithCommitteePublisher(committeePublisher),
			)

			// Execute
			ctx := context.Background()
			err := orchestrator.Delete(ctx, "committee-1", uint64(1), tc.sync)

			// Validate
			if tc.expectComplete {
				assert.NoError(t, err)
				// Verify committee is deleted even if publishing succeeded
				_, _, getErr := mockRepo.GetBase(ctx, "committee-1")
				var notFoundErr errs.NotFound
				assert.True(t, errors.As(getErr, &notFoundErr), "Committee should be deleted")
			} else {
				assert.Error(t, err)
				// Committee should still be deleted even if publishing failed
				// (based on the current implementation that returns the publishing error)
				_, _, getErr := mockRepo.GetBase(ctx, "committee-1")
				var notFoundErr errs.NotFound
				assert.True(t, errors.As(getErr, &notFoundErr), "Committee should still be deleted even if publishing failed")
			}
		})
	}
}

func TestCommitteeWriterOrchestrator_Delete_EdgeCases(t *testing.T) {
	tests := []struct {
		name        string
		setup       func(*mock.MockRepository)
		uid         string
		revision    uint64
		expectError bool
		errorType   string
	}{
		{
			name: "delete with empty UID",
			setup: func(mockRepo *mock.MockRepository) {
				mockRepo.AddProject("project-1", "test-project", "Test Project")
			},
			uid:         "",
			revision:    uint64(1),
			expectError: true,
			errorType:   "NotFound", // Mock treats empty UID as "not found"
		},
		{
			name: "delete with zero revision",
			setup: func(mockRepo *mock.MockRepository) {
				mockRepo.AddProject("project-1", "test-project", "Test Project")

				committee := &model.Committee{
					CommitteeBase: model.CommitteeBase{
						UID:        "committee-1",
						ProjectUID: "project-1",
						Name:       "Test Committee",
						Category:   "governance",
					},
				}
				mockRepo.AddCommittee(committee)
			},
			uid:         "committee-1",
			revision:    uint64(0),
			expectError: true,
			errorType:   "Conflict",
		},
		{
			name: "delete committee with missing project slug",
			setup: func(mockRepo *mock.MockRepository) {
				// Add project name but not slug
				mockRepo.AddProjectName("project-1", "Test Project")

				committee := &model.Committee{
					CommitteeBase: model.CommitteeBase{
						UID:             "committee-1",
						ProjectUID:      "project-1",
						Name:            "Test Committee",
						Category:        "governance",
						SSOGroupEnabled: true,
						SSOGroupName:    "test-project-test-committee",
					},
				}
				mockRepo.AddCommittee(committee)
			},
			uid:         "committee-1",
			revision:    uint64(1),
			expectError: false, // Should still succeed - deletion should be graceful
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Setup
			mockRepo := mock.NewMockRepository()
			mockRepo.ClearAll()

			if tt.setup != nil {
				tt.setup(mockRepo)
			}

			committeeReader := mock.NewMockCommitteeReader(mockRepo)
			committeeWriter := NewTestMockCommitteeWriter(mockRepo)
			projectReader := mock.NewMockProjectRetriever(mockRepo)
			committeePublisher := mock.NewMockCommitteePublisher()

			orchestrator := NewCommitteeWriterOrchestrator(
				WithCommitteeRetriever(committeeReader),
				WithCommitteeWriter(committeeWriter),
				WithProjectRetriever(projectReader),
				WithCommitteePublisher(committeePublisher),
			)

			// Execute
			ctx := context.Background()
			err := orchestrator.Delete(ctx, tt.uid, tt.revision, false)

			// Validate
			if tt.expectError {
				require.Error(t, err)
				if tt.errorType != "" {
					switch tt.errorType {
					case "NotFound":
						var notFoundErr errs.NotFound
						assert.True(t, errors.As(err, &notFoundErr), "Expected NotFound error")
					case "Conflict":
						var conflictErr errs.Conflict
						assert.True(t, errors.As(err, &conflictErr), "Expected Conflict error")
					case "Validation":
						var validationErr errs.Validation
						assert.True(t, errors.As(err, &validationErr), "Expected Validation error")
					}
				}
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestCommitteeWriterOrchestrator_Delete_ApplicationCascade(t *testing.T) {
	setupCommittee := func(mockRepo *mock.MockRepository, appUIDs []string) {
		mockRepo.AddProject("project-1", "test-project", "Test Project")
		mockRepo.AddCommittee(&model.Committee{
			CommitteeBase: model.CommitteeBase{
				UID:        "committee-1",
				ProjectUID: "project-1",
				Name:       "Test Committee",
				Category:   "governance",
			},
			CommitteeSettings: &model.CommitteeSettings{UID: "committee-1"},
		})
		for i, uid := range appUIDs {
			mockRepo.AddCommitteeApplication(&model.CommitteeApplication{
				UID:            uid,
				CommitteeUID:   "committee-1",
				ApplicantEmail: fmt.Sprintf("applicant%d@example.com", i+1),
				Status:         "pending",
			})
		}
	}

	t.Run("no applications — only committee messages emitted", func(t *testing.T) {
		mockRepo := mock.NewMockRepository()
		mockRepo.ClearAll()
		setupCommittee(mockRepo, nil)

		publisher := &mock.MockCommitteePublisher{}
		orchestrator := NewCommitteeWriterOrchestrator(
			WithCommitteeRetriever(mock.NewMockCommitteeReader(mockRepo)),
			WithCommitteeWriter(NewTestMockCommitteeWriter(mockRepo)),
			WithProjectRetriever(mock.NewMockProjectRetriever(mockRepo)),
			WithCommitteePublisher(publisher),
		)

		require.NoError(t, orchestrator.Delete(context.Background(), "committee-1", 1, false))
		assert.Len(t, publisher.IndexerSyncValues, 2, "only committee + settings indexer messages")
		assert.Equal(t, 1, publisher.DeleteAccessCallCount, "only committee delete_access")
	})

	t.Run("two applications each get ActionDeleted indexer and committee_application delete_access", func(t *testing.T) {
		mockRepo := mock.NewMockRepository()
		mockRepo.ClearAll()
		setupCommittee(mockRepo, []string{"app-1", "app-2"})
		// Seed an application for a different committee — must not be touched.
		mockRepo.AddCommitteeApplication(&model.CommitteeApplication{
			UID:            "app-other",
			CommitteeUID:   "other-committee",
			ApplicantEmail: "first.last@example.com",
			Status:         "pending",
		})

		publisher := &mock.MockCommitteePublisher{}
		orchestrator := NewCommitteeWriterOrchestrator(
			WithCommitteeRetriever(mock.NewMockCommitteeReader(mockRepo)),
			WithCommitteeWriter(NewTestMockCommitteeWriter(mockRepo)),
			WithProjectRetriever(mock.NewMockProjectRetriever(mockRepo)),
			WithCommitteePublisher(publisher),
		)

		require.NoError(t, orchestrator.Delete(context.Background(), "committee-1", 1, false))

		// Total counts: 2 (committee+settings) + 2 applications = 4 indexer;
		//               1 (committee) + 2 applications = 3 delete_access.
		assert.Len(t, publisher.IndexerSyncValues, 4, "indexer call count")
		assert.Equal(t, 3, publisher.DeleteAccessCallCount, "delete_access call count")

		// Verify application indexer messages: ActionDeleted on the right subject per UID.
		seenAppIndexerUIDs := map[string]bool{}
		for i, subj := range publisher.IndexerSubjects {
			if subj != constants.IndexCommitteeApplicationSubject {
				continue
			}
			msg, ok := publisher.IndexerMessages[i].(*model.CommitteeIndexerMessage)
			require.True(t, ok, "application indexer message should be *CommitteeIndexerMessage")
			assert.Equal(t, model.ActionDeleted, msg.Action, "application indexer action must be ActionDeleted")
			uid, ok := msg.Data.(string)
			require.True(t, ok, "application delete indexer Data should be the UID string")
			seenAppIndexerUIDs[uid] = true
		}
		assert.Equal(t, map[string]bool{"app-1": true, "app-2": true}, seenAppIndexerUIDs,
			"indexer ActionDeleted must cover exactly the two application UIDs")

		// Verify application delete_access messages: correct object type and UID per application.
		seenAppDeleteUIDs := map[string]bool{}
		for _, raw := range publisher.DeleteAccessMessages {
			msg, ok := raw.(fgatypes.GenericFGAMessage)
			require.True(t, ok)
			if msg.ObjectType != "committee_application" {
				continue
			}
			assert.Equal(t, "delete_access", msg.Operation)
			data, ok := msg.Data.(fgatypes.GenericDeleteData)
			require.True(t, ok)
			seenAppDeleteUIDs[data.UID] = true
		}
		assert.Equal(t, map[string]bool{"app-1": true, "app-2": true}, seenAppDeleteUIDs,
			"delete_access must cover exactly the two application UIDs")

		// app-other belongs to a different committee and must not appear in any cascade message.
		assert.False(t, seenAppIndexerUIDs["app-other"], "app-other must not receive indexer delete")
		assert.False(t, seenAppDeleteUIDs["app-other"], "app-other must not receive delete_access")

		// Verify KV deletion: app-1 and app-2 must be gone; app-other must be untouched.
		_, _, errGet1 := mockRepo.GetApplication(context.Background(), "app-1")
		assert.Error(t, errGet1, "app-1 must be deleted from KV")
		_, _, errGet2 := mockRepo.GetApplication(context.Background(), "app-2")
		assert.Error(t, errGet2, "app-2 must be deleted from KV")
		app, _, errGetOther := mockRepo.GetApplication(context.Background(), "app-other")
		assert.NoError(t, errGetOther, "app-other must still exist in KV")
		assert.NotNil(t, app)
	})

	t.Run("ListApplications error — committee delete succeeds with only committee messages", func(t *testing.T) {
		mockRepo := mock.NewMockRepository()
		mockRepo.ClearAll()
		setupCommittee(mockRepo, []string{"app-1"})
		mockRepo.ListApplicationsError = errors.New("nats timeout")
		t.Cleanup(func() { mockRepo.ListApplicationsError = nil })

		publisher := &mock.MockCommitteePublisher{}
		orchestrator := NewCommitteeWriterOrchestrator(
			WithCommitteeRetriever(mock.NewMockCommitteeReader(mockRepo)),
			WithCommitteeWriter(NewTestMockCommitteeWriter(mockRepo)),
			WithProjectRetriever(mock.NewMockProjectRetriever(mockRepo)),
			WithCommitteePublisher(publisher),
		)

		// Delete must still succeed even though ListApplications failed.
		require.NoError(t, orchestrator.Delete(context.Background(), "committee-1", 1, false))

		// Only the committee's own messages should have been emitted.
		assert.Len(t, publisher.IndexerSyncValues, 2, "only committee + settings indexer on list failure")
		assert.Equal(t, 1, publisher.DeleteAccessCallCount, "only committee delete_access on list failure")
		for _, subj := range publisher.IndexerSubjects {
			assert.NotEqual(t, constants.IndexCommitteeApplicationSubject, subj,
				"no application indexer message must be emitted on list failure")
		}

		// KV record must be untouched since the cascade was skipped.
		// Reset the error before checking so GetApplication can proceed.
		mockRepo.ListApplicationsError = nil
		app, _, errGetApp := mockRepo.GetApplication(context.Background(), "app-1")
		assert.NoError(t, errGetApp, "app-1 must still exist in KV when cascade was skipped")
		assert.NotNil(t, app)
	})
}

func TestCommitteeWriterOrchestrator_buildMemberAccessControlMessage(t *testing.T) {
	testCases := []struct {
		name     string
		member   *model.CommitteeMember
		action   model.MessageAction
		expected fgatypes.GenericFGAMessage
	}{
		{
			name: "create — adds member relation",
			member: &model.CommitteeMember{
				CommitteeMemberBase: model.CommitteeMemberBase{
					CommitteeUID: "committee-1",
					Username:     "user@example.com",
				},
			},
			action: model.ActionCreated,
			expected: fgatypes.GenericFGAMessage{
				ObjectType: "committee",
				Operation:  "member_put",
				Data: fgatypes.GenericMemberData{
					UID:       "committee-1",
					Username:  "user@example.com",
					Relations: []string{"member"},
				},
			},
		},
		{
			name: "update — adds member relation",
			member: &model.CommitteeMember{
				CommitteeMemberBase: model.CommitteeMemberBase{
					CommitteeUID: "committee-2",
					Username:     "user2@example.com",
				},
			},
			action: model.ActionUpdated,
			expected: fgatypes.GenericFGAMessage{
				ObjectType: "committee",
				Operation:  "member_put",
				Data: fgatypes.GenericMemberData{
					UID:       "committee-2",
					Username:  "user2@example.com",
					Relations: []string{"member"},
				},
			},
		},
		{
			name: "delete — member_remove with empty relations",
			member: &model.CommitteeMember{
				CommitteeMemberBase: model.CommitteeMemberBase{
					CommitteeUID: "committee-3",
					Username:     "user3@example.com",
				},
			},
			action: model.ActionDeleted,
			expected: fgatypes.GenericFGAMessage{
				ObjectType: "committee",
				Operation:  "member_remove",
				Data: fgatypes.GenericMemberData{
					UID:       "committee-3",
					Username:  "user3@example.com",
					Relations: []string{},
				},
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			orchestrator := &committeeWriterOrchestrator{}
			ctx := context.Background()

			result := orchestrator.buildMemberAccessControlMessage(ctx, tc.member, tc.action)

			assert.Equal(t, tc.expected, result)
		})
	}
}

func TestBuildCommitteeSettingsIndexingConfig(t *testing.T) {
	tests := []struct {
		name          string
		committeeBase model.CommitteeBase
	}{
		{
			name: "public committee — settings must not be indexed as public",
			committeeBase: model.CommitteeBase{
				UID:        "uid-public",
				ProjectUID: "proj-1",
				Public:     true,
			},
		},
		{
			name: "private committee — settings must not be indexed as public",
			committeeBase: model.CommitteeBase{
				UID:        "uid-private",
				ProjectUID: "proj-2",
				Public:     false,
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			committee := &model.Committee{CommitteeBase: tc.committeeBase}
			settings := &model.CommitteeSettings{UID: tc.committeeBase.UID}
			cfg := settings.IndexingConfig(committee.Tags())
			require.NotNil(t, cfg.Public, "Public must be set (not nil) to prevent indexer defaulting to public")
			assert.False(t, *cfg.Public, "committee_settings must never be indexed as public — writer/auditor emails would be exposed")
			assert.Equal(t, "auditor", cfg.AccessCheckRelation)
			assert.Equal(t, fmt.Sprintf("committee:%s", tc.committeeBase.UID), cfg.AccessCheckObject)
			assert.Equal(t, fmt.Sprintf("committee:%s", tc.committeeBase.UID), cfg.HistoryCheckObject)
			assert.Equal(t, "auditor", cfg.HistoryCheckRelation)
		})
	}
}

func TestBuildCommitteeIndexingConfig_DisplayNameDedup(t *testing.T) {
	tests := []struct {
		name               string
		committee          *model.Committee
		wantAliases        []string
		wantDisplayNameTag string
		wantFulltext       string
	}{
		{
			name: "distinct display_name included in aliases and tags",
			committee: &model.Committee{
				CommitteeBase: model.CommitteeBase{
					UID:         "uid-1",
					ProjectUID:  "proj-1",
					Name:        "TSC",
					DisplayName: "Technical Steering Committee",
				},
			},
			wantAliases:        []string{"TSC", "Technical Steering Committee"},
			wantDisplayNameTag: "display_name:Technical Steering Committee",
			wantFulltext:       "TSC Technical Steering Committee",
		},
		{
			name: "display_name matching name is deduplicated",
			committee: &model.Committee{
				CommitteeBase: model.CommitteeBase{
					UID:         "uid-2",
					ProjectUID:  "proj-2",
					Name:        "TSC",
					DisplayName: "TSC",
				},
			},
			wantAliases:        []string{"TSC"},
			wantDisplayNameTag: "display_name:TSC",
			wantFulltext:       "TSC",
		},
		{
			name: "empty display_name omitted from aliases and tags",
			committee: &model.Committee{
				CommitteeBase: model.CommitteeBase{
					UID:        "uid-3",
					ProjectUID: "proj-3",
					Name:       "TSC",
				},
			},
			wantAliases:        []string{"TSC"},
			wantDisplayNameTag: "",
			wantFulltext:       "TSC",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := buildCommitteeIndexingConfig(tc.committee)
			assert.Equal(t, tc.wantAliases, cfg.NameAndAliases)

			var foundTag string
			for _, tag := range cfg.Tags {
				if strings.HasPrefix(tag, "display_name:") {
					foundTag = tag
					break
				}
			}
			assert.Equal(t, tc.wantDisplayNameTag, foundTag, "display_name tag")
			assert.Equal(t, tc.wantFulltext, cfg.Fulltext, "fulltext")
		})
	}
}

func TestCommitteeWriterOrchestrator_SocialListeningSetting(t *testing.T) {
	newOrchestrator := func(mockRepo *mock.MockRepository) CommitteeWriter {
		return NewCommitteeWriterOrchestrator(
			WithCommitteeRetriever(mock.NewMockCommitteeReader(mockRepo)),
			WithCommitteeWriter(NewTestMockCommitteeWriter(mockRepo)),
			WithProjectRetriever(mock.NewMockProjectRetriever(mockRepo)),
			WithCommitteePublisher(mock.NewMockCommitteePublisher()),
		)
	}

	for _, category := range []string{"Board", "Technical Steering Committee"} {
		t.Run("create: "+category, func(t *testing.T) {
			mockRepo := mock.NewMockRepository()
			mockRepo.ClearAll()
			mockRepo.AddProject("project-1", "test-project", "Test Project")

			result, err := newOrchestrator(mockRepo).Create(context.Background(), &model.Committee{
				CommitteeBase:     model.CommitteeBase{ProjectUID: "project-1", Name: "Test Committee", Category: category},
				CommitteeSettings: &model.CommitteeSettings{MembersCanViewSocialListening: true},
			}, false)

			assert.NoError(t, err)
			assert.True(t, result.MembersCanViewSocialListening)
		})

		t.Run("update settings: "+category, func(t *testing.T) {
			mockRepo := mock.NewMockRepository()
			mockRepo.ClearAll()
			mockRepo.AddProject("project-1", "test-project", "Test Project")
			mockRepo.AddCommittee(&model.Committee{
				CommitteeBase:     model.CommitteeBase{UID: "committee-1", ProjectUID: "project-1", Name: "Test Committee", Category: category},
				CommitteeSettings: &model.CommitteeSettings{UID: "committee-1"},
			})

			result, err := newOrchestrator(mockRepo).UpdateSettings(context.Background(), &model.CommitteeSettings{
				UID:                           "committee-1",
				MembersCanViewSocialListening: true,
			}, uint64(1), false)

			assert.NoError(t, err)
			assert.True(t, result.MembersCanViewSocialListening)
		})
	}
}

// panickingProjectReader panics on the project lookup, which Create runs before anything is persisted.
type panickingProjectReader struct{ port.ProjectReader }

func (panickingProjectReader) Slug(context.Context, string) (string, error) {
	panic("project lookup blew up: secret-detail")
}

func TestHandleCreatePanic(t *testing.T) {
	t.Run("rolls back an entity that was already persisted", func(t *testing.T) {
		rolledBack := 0
		err := handleCreatePanic(context.Background(), "committee", "boom: secret-detail", true, func() { rolledBack++ })

		assert.Equal(t, 1, rolledBack)
		var unexpected errs.Unexpected
		require.ErrorAs(t, err, &unexpected)
		assert.Equal(t, "failed to create committee", unexpected.Error())
		assert.NotContains(t, err.Error(), "secret-detail", "the panic value must not reach the caller")
	})

	t.Run("does not roll back when nothing was persisted", func(t *testing.T) {
		err := handleCreatePanic(context.Background(), "committee member", "boom", false, func() {
			t.Fatal("rollback must not run before the entity is persisted")
		})

		var unexpected errs.Unexpected
		require.ErrorAs(t, err, &unexpected)
	})
}

// A panic during create used to be recovered and swallowed, so the caller got (nil, nil).
func TestCommitteeWriterOrchestrator_Create_PanicReturnsError(t *testing.T) {
	mockRepo := mock.NewMockRepository()
	mockRepo.ClearAll()
	orchestrator := NewCommitteeWriterOrchestrator(
		WithCommitteeRetriever(mock.NewMockCommitteeReader(mockRepo)),
		WithCommitteeWriter(NewTestMockCommitteeWriter(mockRepo)),
		WithProjectRetriever(panickingProjectReader{}),
		WithCommitteePublisher(mock.NewMockCommitteePublisher()),
	)

	created, err := orchestrator.Create(context.Background(), &model.Committee{
		CommitteeBase:     model.CommitteeBase{ProjectUID: "project-1", Name: "Test Committee", Public: true},
		CommitteeSettings: &model.CommitteeSettings{},
	}, false)

	assert.Nil(t, created)
	var unexpected errs.Unexpected
	require.ErrorAs(t, err, &unexpected)
	assert.NotContains(t, err.Error(), "secret-detail")
}

// cascadingTestWriter is the in-memory committee writer with the cascade a PostgreSQL store does: it
// removes the committee and reports the children it was told to have removed.
type cascadingTestWriter struct {
	*TestMockCommitteeWriter
	removed                *model.CommitteeRemovedChildren
	cascadeErr             error
	cascadeCalls           int
	deleteCalls            int
	deleteApplicationCalls int
}

func (w *cascadingTestWriter) Delete(ctx context.Context, uid string, revision uint64) error {
	w.deleteCalls++
	return w.TestMockCommitteeWriter.Delete(ctx, uid, revision)
}

func (w *cascadingTestWriter) DeleteApplication(ctx context.Context, application *model.CommitteeApplication) error {
	w.deleteApplicationCalls++
	return w.TestMockCommitteeWriter.DeleteApplication(ctx, application)
}

func (w *cascadingTestWriter) DeleteCommitteeCascade(ctx context.Context, uid string, revision uint64) (*model.CommitteeRemovedChildren, error) {
	w.cascadeCalls++
	if w.cascadeErr != nil {
		return nil, w.cascadeErr
	}
	if err := w.TestMockCommitteeWriter.Delete(ctx, uid, revision); err != nil {
		return nil, err
	}
	return w.removed, nil
}

// A store that cascades removes the children itself, so the service cleans up their index entries, and the
// access tuples of the children that have their own, from what the store reports.
func TestCommitteeWriterOrchestrator_Delete_StoreCascade(t *testing.T) {
	setup := func(removed *model.CommitteeRemovedChildren, opts ...committeeWriterOrchestratorOption) (*cascadingTestWriter, *mock.MockCommitteePublisher, CommitteeWriter) {
		mockRepo := mock.NewMockRepository()
		mockRepo.ClearAll()
		mockRepo.AddProject("project-1", "test-project", "Test Project")
		mockRepo.AddCommittee(&model.Committee{
			CommitteeBase:     model.CommitteeBase{UID: "committee-1", ProjectUID: "project-1", Name: "Test Committee", Category: "governance"},
			CommitteeSettings: &model.CommitteeSettings{UID: "committee-1"},
		})
		writer := &cascadingTestWriter{TestMockCommitteeWriter: NewTestMockCommitteeWriter(mockRepo), removed: removed}
		publisher := &mock.MockCommitteePublisher{}
		return writer, publisher, NewCommitteeWriterOrchestrator(append([]committeeWriterOrchestratorOption{
			WithCommitteeRetriever(mock.NewMockCommitteeReader(mockRepo)),
			WithCommitteeWriter(writer),
			WithProjectRetriever(mock.NewMockProjectRetriever(mockRepo)),
			WithCommitteePublisher(publisher),
		}, opts...)...)
	}

	t.Run("every removed child gets an index delete, and applications an access delete too", func(t *testing.T) {
		application := &model.CommitteeApplication{UID: "a-1", CommitteeUID: "committee-1", ApplicantEmail: "first.last@example.com", Status: "pending"}
		writer, publisher, orchestrator := setup(&model.CommitteeRemovedChildren{
			MemberUIDs: []string{"m-1", "m-2"}, InviteUIDs: []string{"i-1"}, LinkUIDs: []string{"l-1"}, FolderUIDs: []string{"f-1"},
			DocumentUIDs: []string{"d-1"}, BriefUIDs: []string{"b-1"}, Applications: []*model.CommitteeApplication{application},
		})

		require.NoError(t, orchestrator.Delete(context.Background(), "committee-1", 1, true))

		assert.Equal(t, 1, writer.cascadeCalls)
		assert.Zero(t, writer.deleteCalls, "the cascade replaces the plain delete")
		assert.Zero(t, writer.deleteApplicationCalls, "the store already removed the applications")

		uidsBySubject := map[string][]string{}
		syncBySubject := map[string]bool{}
		for i, subject := range publisher.IndexerSubjects {
			msg, ok := publisher.IndexerMessages[i].(*model.CommitteeIndexerMessage)
			require.True(t, ok)
			assert.Equal(t, model.ActionDeleted, msg.Action, subject)
			uid, ok := msg.Data.(string)
			require.True(t, ok, subject)
			uidsBySubject[subject] = append(uidsBySubject[subject], uid)
			syncBySubject[subject] = publisher.IndexerSyncValues[i]
		}
		for subject := range uidsBySubject {
			slices.Sort(uidsBySubject[subject])
		}
		assert.Equal(t, map[string][]string{
			constants.IndexCommitteeSubject:            {"committee-1"},
			constants.IndexCommitteeSettingsSubject:    {"committee-1"},
			constants.IndexCommitteeMemberSubject:      {"m-1", "m-2"},
			constants.IndexCommitteeInviteSubject:      {"i-1"},
			constants.IndexCommitteeLinkSubject:        {"l-1"},
			constants.IndexCommitteeLinkFolderSubject:  {"f-1"},
			constants.IndexCommitteeDocumentSubject:    {"d-1"},
			constants.IndexGroupWeeklyBriefSubject:     {"b-1"},
			constants.IndexCommitteeApplicationSubject: {"a-1"},
		}, uidsBySubject)
		assert.True(t, syncBySubject[constants.IndexCommitteeSubject], "the committee's own messages keep the caller's sync")
		assert.False(t, syncBySubject[constants.IndexCommitteeMemberSubject])

		// Access: the committee, the application and the invite have objects of their own; members do not, and no
		// member event goes out, so nothing reacts to a member leaving a committee that no longer exists.
		deleted := map[string]string{}
		for _, raw := range publisher.DeleteAccessMessages {
			msg, ok := raw.(fgatypes.GenericFGAMessage)
			require.True(t, ok)
			assert.Equal(t, "delete_access", msg.Operation)
			data, ok := msg.Data.(fgatypes.GenericDeleteData)
			require.True(t, ok)
			deleted[msg.ObjectType] = data.UID
		}
		assert.Equal(t, map[string]string{"committee": "committee-1", "committee_application": "a-1", "committee_invite": "i-1"}, deleted)
		assert.Equal(t, 3, publisher.DeleteAccessCallCount)
		assert.Zero(t, publisher.MemberRemoveCallCount)
		assert.Nil(t, publisher.LastEvent)
	})

	t.Run("a failed cascade publishes nothing", func(t *testing.T) {
		writer, publisher, orchestrator := setup(nil)
		writer.cascadeErr = errs.NewUnexpected("failed to delete from committee_documents")

		err := orchestrator.Delete(context.Background(), "committee-1", 1, false)

		var unexpected errs.Unexpected
		require.ErrorAs(t, err, &unexpected)
		assert.Empty(t, publisher.IndexerSubjects)
		assert.Zero(t, publisher.DeleteAccessCallCount)
	})

	t.Run("the files of the removed documents are deleted, and no others", func(t *testing.T) {
		ctx := context.Background()
		files := mock.NewMockDocumentRepository()
		for _, uid := range []string{"d-1", "d-2", "d-other"} {
			require.NoError(t, files.PutDocumentFile(ctx, uid, []byte("contents of "+uid)))
		}
		_, _, orchestrator := setup(&model.CommitteeRemovedChildren{DocumentUIDs: []string{"d-1", "d-2"}}, WithDocumentFileDeleter(files))

		require.NoError(t, orchestrator.Delete(ctx, "committee-1", 1, false))

		for _, uid := range []string{"d-1", "d-2"} {
			_, err := files.GetDocumentFile(ctx, uid)
			var notFound errs.NotFound
			require.ErrorAs(t, err, &notFound, uid)
		}
		data, err := files.GetDocumentFile(ctx, "d-other")
		require.NoError(t, err)
		assert.Equal(t, "contents of d-other", string(data), "a document of another committee is left alone")
	})

	t.Run("a file that cannot be deleted does not skip the others, and is reported", func(t *testing.T) {
		ctx := context.Background()
		files := &failingFileDeleter{MockDocumentRepository: mock.NewMockDocumentRepository(), failing: "d-1"}
		for _, uid := range []string{"d-1", "d-2", "d-3"} {
			require.NoError(t, files.PutDocumentFile(ctx, uid, []byte("x")))
		}
		_, publisher, orchestrator := setup(&model.CommitteeRemovedChildren{
			DocumentUIDs: []string{"d-1", "d-2", "d-3"}, MemberUIDs: []string{"m-1"},
		}, WithDocumentFileDeleter(files))

		err := orchestrator.Delete(ctx, "committee-1", 1, false)

		require.Error(t, err)
		for _, uid := range []string{"d-2", "d-3"} {
			_, errGet := files.GetDocumentFile(ctx, uid)
			var notFound errs.NotFound
			require.ErrorAs(t, errGet, &notFound, uid)
		}
		assert.Contains(t, publisher.IndexerSubjects, constants.IndexCommitteeMemberSubject, "the other children are still cleaned up")
	})

	t.Run("without a file deleter the removed documents are still cleaned up elsewhere", func(t *testing.T) {
		_, publisher, orchestrator := setup(&model.CommitteeRemovedChildren{DocumentUIDs: []string{"d-1"}})

		require.NoError(t, orchestrator.Delete(context.Background(), "committee-1", 1, false))

		assert.Contains(t, publisher.IndexerSubjects, constants.IndexCommitteeDocumentSubject)
	})

	t.Run("a store that reports no removed children is not a panic", func(t *testing.T) {
		_, publisher, orchestrator := setup(nil)

		require.NoError(t, orchestrator.Delete(context.Background(), "committee-1", 1, false))

		assert.Equal(t, 1, publisher.DeleteAccessCallCount, "only the committee's access delete")
	})

	t.Run("a stale revision is a conflict before the store is asked", func(t *testing.T) {
		writer, publisher, orchestrator := setup(&model.CommitteeRemovedChildren{})

		err := orchestrator.Delete(context.Background(), "committee-1", 99, false)

		var conflict errs.Conflict
		require.ErrorAs(t, err, &conflict)
		assert.Zero(t, writer.cascadeCalls)
		assert.Empty(t, publisher.IndexerSubjects)
	})

	t.Run("a failed publish does not skip the others, and is reported", func(t *testing.T) {
		removed := &model.CommitteeRemovedChildren{}
		for i := range 2 * maxCascadePublishers {
			removed.MemberUIDs = append(removed.MemberUIDs, fmt.Sprintf("m-%d", i))
		}
		removed.InviteUIDs = []string{"i-1"}
		removed.LinkUIDs = []string{"l-1"}
		removed.Applications = []*model.CommitteeApplication{{UID: "a-1", CommitteeUID: "committee-1", ApplicantEmail: "first.last@example.com", Status: "pending"}}
		for name, failing := range map[string]string{
			"a child": constants.IndexCommitteeMemberSubject, "the committee itself": constants.IndexCommitteeSubject,
			"an application": constants.IndexCommitteeApplicationSubject,
		} {
			t.Run(name, func(t *testing.T) {
				_, publisher, orchestrator := setup(removed)
				publisher.IndexerErrors = map[string]error{failing: errors.New("simulated publish failure")}

				err := orchestrator.Delete(context.Background(), "committee-1", 1, false)

				require.Error(t, err)
				counts := map[string]int{}
				for _, subject := range publisher.IndexerSubjects {
					counts[subject]++
				}
				assert.Equal(t, len(removed.MemberUIDs), counts[constants.IndexCommitteeMemberSubject], "every member was attempted")
				assert.Equal(t, 1, counts[constants.IndexCommitteeInviteSubject])
				assert.Equal(t, 1, counts[constants.IndexCommitteeLinkSubject])
				assert.Equal(t, 1, counts[constants.IndexCommitteeApplicationSubject])
				// The committee's own access delete is not asserted: it is published with the committee's
				// messages, where a failing committee index publish can cancel it. The children's always go.
				deleted := map[string]bool{}
				for _, raw := range publisher.DeleteAccessMessages {
					msg, ok := raw.(fgatypes.GenericFGAMessage)
					require.True(t, ok)
					deleted[msg.ObjectType] = true
				}
				assert.True(t, deleted["committee_invite"], "the invite's access delete")
				assert.True(t, deleted["committee_application"], "the application's access delete")
			})
		}
	})

	t.Run("a request that ends after the delete committed still cleans up the children", func(t *testing.T) {
		_, publisher, orchestrator := setup(&model.CommitteeRemovedChildren{
			MemberUIDs: []string{"m-1"}, InviteUIDs: []string{"i-1"},
			Applications: []*model.CommitteeApplication{{UID: "a-1", CommitteeUID: "committee-1", ApplicantEmail: "first.last@example.com", Status: "pending"}},
		})
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		_ = orchestrator.Delete(ctx, "committee-1", 1, false)

		assert.Contains(t, publisher.IndexerSubjects, constants.IndexCommitteeSubject)
		assert.Contains(t, publisher.IndexerSubjects, constants.IndexCommitteeSettingsSubject)
		assert.Contains(t, publisher.IndexerSubjects, constants.IndexCommitteeMemberSubject)
		assert.Contains(t, publisher.IndexerSubjects, constants.IndexCommitteeInviteSubject)
		assert.Contains(t, publisher.IndexerSubjects, constants.IndexCommitteeApplicationSubject)
		deleted := map[string]bool{}
		for _, raw := range publisher.DeleteAccessMessages {
			msg, ok := raw.(fgatypes.GenericFGAMessage)
			require.True(t, ok)
			deleted[msg.ObjectType] = true
		}
		assert.True(t, deleted["committee"], "the committee's delete_access")
		assert.True(t, deleted["committee_invite"])
		assert.True(t, deleted["committee_application"])
	})

	t.Run("a committee with many children has every one of them cleaned up", func(t *testing.T) {
		removed := &model.CommitteeRemovedChildren{}
		for i := range 5 * maxCascadePublishers {
			removed.MemberUIDs = append(removed.MemberUIDs, fmt.Sprintf("m-%d", i))
		}
		_, publisher, orchestrator := setup(removed)

		require.NoError(t, orchestrator.Delete(context.Background(), "committee-1", 1, false))

		members := 0
		for _, subject := range publisher.IndexerSubjects {
			if subject == constants.IndexCommitteeMemberSubject {
				members++
			}
		}
		assert.Equal(t, len(removed.MemberUIDs), members)
	})
}

// failingFileDeleter is the in-memory document storage whose file delete fails for one document.
type failingFileDeleter struct {
	*mock.MockDocumentRepository
	failing string
}

func (f *failingFileDeleter) DeleteDocumentFile(ctx context.Context, documentUID string) error {
	if documentUID == f.failing {
		return errs.NewUnexpected("simulated file delete failure")
	}
	return f.MockDocumentRepository.DeleteDocumentFile(ctx, documentUID)
}

// partialMemberListReader reads the first member of a committee and then fails, as a KV listing can.
type partialMemberListReader struct {
	port.CommitteeReader
}

func (r partialMemberListReader) EachCommitteeMemberStrict(ctx context.Context, committeeUID string, fn func(*model.CommitteeMember) error) error {
	members, err := r.ListMembersByCommittee(ctx, committeeUID)
	if err != nil {
		return err
	}
	if len(members) > 0 {
		if err := fn(members[0]); err != nil {
			return err
		}
	}
	return errors.New("nats timeout")
}

// cancelAfterDeleteWriter cancels the request once the committee delete has committed, as a client that goes away does.
type cancelAfterDeleteWriter struct {
	*TestMockCommitteeWriter
	cancel context.CancelFunc
}

func (w cancelAfterDeleteWriter) Delete(ctx context.Context, uid string, revision uint64) error {
	err := w.TestMockCommitteeWriter.Delete(ctx, uid, revision)
	w.cancel()
	return err
}

// committeeAccessDeleted reports whether the committee's own delete_access was published.
func committeeAccessDeleted(t *testing.T, publisher *mock.MockCommitteePublisher) bool {
	t.Helper()
	for _, raw := range publisher.DeleteAccessMessages {
		msg, ok := raw.(fgatypes.GenericFGAMessage)
		require.True(t, ok)
		if msg.ObjectType == "committee" {
			return true
		}
	}
	return false
}

// ctxMemberListReader fails a member listing on a cancelled context, as a KV listing does.
type ctxMemberListReader struct {
	port.CommitteeReader
}

func (r ctxMemberListReader) EachCommitteeMemberStrict(ctx context.Context, committeeUID string, fn func(*model.CommitteeMember) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return r.CommitteeReader.EachCommitteeMemberStrict(ctx, committeeUID, fn)
}

// goneMemberReader reports one member as already gone when its revision is read.
type goneMemberReader struct {
	port.CommitteeReader
	gone string
}

func (r goneMemberReader) GetMemberRevision(ctx context.Context, uid string) (uint64, error) {
	if uid == r.gone {
		return 0, errs.NewNotFound("committee member not found")
	}
	return r.CommitteeReader.GetMemberRevision(ctx, uid)
}

// failingMemberDeleteWriter fails the delete of one member.
type failingMemberDeleteWriter struct {
	*TestMockCommitteeWriter
	failing string
}

func (w failingMemberDeleteWriter) DeleteMember(ctx context.Context, uid string, revision uint64) error {
	if uid == w.failing {
		return errs.NewUnexpected("simulated member delete failure")
	}
	return w.TestMockCommitteeWriter.DeleteMember(ctx, uid, revision)
}

func TestCommitteeWriterOrchestrator_Delete_MemberCascade(t *testing.T) {
	setup := func(t *testing.T, members int) *mock.MockRepository {
		t.Helper()
		mockRepo := mock.NewMockRepository()
		mockRepo.ClearAll()
		mockRepo.AddProject("project-1", "test-project", "Test Project")
		for _, uid := range []string{"committee-1", "committee-2"} {
			mockRepo.AddCommittee(&model.Committee{
				CommitteeBase:     model.CommitteeBase{UID: uid, ProjectUID: "project-1", Name: "Group " + uid, Category: "governance"},
				CommitteeSettings: &model.CommitteeSettings{UID: uid},
			})
		}
		for i := range members {
			mockRepo.AddCommitteeMember("committee-1", &model.CommitteeMember{CommitteeMemberBase: model.CommitteeMemberBase{
				UID: fmt.Sprintf("member-%d", i), CommitteeUID: "committee-1", Email: fmt.Sprintf("first.last+%d@example.com", i),
			}})
		}
		mockRepo.AddCommitteeMember("committee-2", &model.CommitteeMember{CommitteeMemberBase: model.CommitteeMemberBase{
			UID: "member-other", CommitteeUID: "committee-2", Email: "first.last@example.com",
		}})
		return mockRepo
	}
	newOrchestrator := func(reader port.CommitteeReader, mockRepo *mock.MockRepository, publisher *mock.MockCommitteePublisher) CommitteeWriter {
		return NewCommitteeWriterOrchestrator(
			WithCommitteeRetriever(reader),
			WithCommitteeWriter(NewTestMockCommitteeWriter(mockRepo)),
			WithProjectRetriever(mock.NewMockProjectRetriever(mockRepo)),
			WithCommitteePublisher(publisher),
		)
	}
	memberIndexerDeletes := func(t *testing.T, publisher *mock.MockCommitteePublisher) map[string]bool {
		t.Helper()
		uids := map[string]bool{}
		for i, subject := range publisher.IndexerSubjects {
			if subject != constants.IndexCommitteeMemberSubject {
				continue
			}
			msg, ok := publisher.IndexerMessages[i].(*model.CommitteeIndexerMessage)
			require.True(t, ok)
			assert.Equal(t, model.ActionDeleted, msg.Action)
			uid, ok := msg.Data.(string)
			require.True(t, ok)
			uids[uid] = true
		}
		return uids
	}
	memberExists := func(mockRepo *mock.MockRepository, uid string) bool {
		_, _, err := mockRepo.GetMember(context.Background(), uid)
		return err == nil
	}

	t.Run("the members of the deleted committee are removed from the index and the store", func(t *testing.T) {
		mockRepo := setup(t, 2)
		publisher := &mock.MockCommitteePublisher{}

		require.NoError(t, newOrchestrator(mockRepo, mockRepo, publisher).Delete(context.Background(), "committee-1", 1, false))

		assert.Equal(t, map[string]bool{"member-0": true, "member-1": true}, memberIndexerDeletes(t, publisher))
		assert.False(t, memberExists(mockRepo, "member-0"))
		assert.False(t, memberExists(mockRepo, "member-1"))
		assert.True(t, memberExists(mockRepo, "member-other"), "a member of another committee is untouched")
		assert.Zero(t, publisher.MemberRemoveCallCount, "the committee's delete_access covers its members")
		assert.Nil(t, publisher.LastEvent, "no member deleted event, which would notify each person")
		assert.Equal(t, 1, publisher.DeleteAccessCallCount, "only the committee's delete_access")
	})

	t.Run("a failed indexer delete keeps the member and fails the request", func(t *testing.T) {
		mockRepo := setup(t, 2)
		publisher := &mock.MockCommitteePublisher{IndexerErrors: map[string]error{
			constants.IndexCommitteeMemberSubject: errors.New("nats down"),
		}}

		err := newOrchestrator(mockRepo, mockRepo, publisher).Delete(context.Background(), "committee-1", 1, false)
		require.Error(t, err)

		_, _, errGet := mockRepo.GetBase(context.Background(), "committee-1")
		assert.Error(t, errGet, "the committee delete has committed")
		assert.True(t, memberExists(mockRepo, "member-0"), "prune-orphans can find the member again")
		assert.True(t, memberExists(mockRepo, "member-1"))
	})

	t.Run("a listing that fails part-way still removes the members it read", func(t *testing.T) {
		mockRepo := setup(t, 1)
		publisher := &mock.MockCommitteePublisher{}

		reader := partialMemberListReader{CommitteeReader: mockRepo}
		require.NoError(t, newOrchestrator(reader, mockRepo, publisher).Delete(context.Background(), "committee-1", 1, false))

		assert.Equal(t, map[string]bool{"member-0": true}, memberIndexerDeletes(t, publisher))
		assert.False(t, memberExists(mockRepo, "member-0"))
	})

	t.Run("a member already gone is not a failure", func(t *testing.T) {
		mockRepo := setup(t, 2)
		publisher := &mock.MockCommitteePublisher{}
		reader := goneMemberReader{CommitteeReader: mockRepo, gone: "member-0"}

		require.NoError(t, newOrchestrator(reader, mockRepo, publisher).Delete(context.Background(), "committee-1", 1, false))

		assert.False(t, memberExists(mockRepo, "member-1"))
	})

	t.Run("a failed record delete fails the request and the others are still removed", func(t *testing.T) {
		mockRepo := setup(t, 2)
		publisher := &mock.MockCommitteePublisher{}
		orchestrator := NewCommitteeWriterOrchestrator(
			WithCommitteeRetriever(mockRepo),
			WithCommitteeWriter(failingMemberDeleteWriter{TestMockCommitteeWriter: NewTestMockCommitteeWriter(mockRepo), failing: "member-0"}),
			WithProjectRetriever(mock.NewMockProjectRetriever(mockRepo)),
			WithCommitteePublisher(publisher),
		)

		require.Error(t, orchestrator.Delete(context.Background(), "committee-1", 1, false))

		assert.True(t, memberExists(mockRepo, "member-0"))
		assert.False(t, memberExists(mockRepo, "member-1"))
	})

	t.Run("a request cancelled after the committee delete still removes the members", func(t *testing.T) {
		mockRepo := setup(t, 2)
		publisher := &mock.MockCommitteePublisher{}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		orchestrator := NewCommitteeWriterOrchestrator(
			WithCommitteeRetriever(ctxMemberListReader{CommitteeReader: mockRepo}),
			WithCommitteeWriter(cancelAfterDeleteWriter{TestMockCommitteeWriter: NewTestMockCommitteeWriter(mockRepo), cancel: cancel}),
			WithProjectRetriever(mock.NewMockProjectRetriever(mockRepo)),
			WithCommitteePublisher(publisher),
		)

		// Everything after the committee delete commits runs detached from the request.
		_ = orchestrator.Delete(ctx, "committee-1", 1, false)

		assert.Contains(t, publisher.IndexerSubjects, constants.IndexCommitteeSubject)
		assert.Contains(t, publisher.IndexerSubjects, constants.IndexCommitteeSettingsSubject)
		assert.True(t, committeeAccessDeleted(t, publisher), "the committee's delete_access")
		assert.Equal(t, map[string]bool{"member-0": true, "member-1": true}, memberIndexerDeletes(t, publisher))
		assert.False(t, memberExists(mockRepo, "member-0"))
		assert.False(t, memberExists(mockRepo, "member-1"))
	})

	t.Run("more members than the publishers at once are all removed", func(t *testing.T) {
		count := 2*maxCascadePublishers + 1
		mockRepo := setup(t, count)
		publisher := &mock.MockCommitteePublisher{}

		require.NoError(t, newOrchestrator(mockRepo, mockRepo, publisher).Delete(context.Background(), "committee-1", 1, false))

		assert.Len(t, memberIndexerDeletes(t, publisher), count)
		members, err := mockRepo.ListMembersByCommittee(context.Background(), "committee-1")
		require.NoError(t, err)
		assert.Empty(t, members)
	})
}
