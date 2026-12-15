// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/linuxfoundation/lfx-v2-committee-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-committee-service/internal/domain/port"
	"github.com/linuxfoundation/lfx-v2-committee-service/internal/infrastructure/mock"
	"github.com/linuxfoundation/lfx-v2-committee-service/pkg/constants"
	errs "github.com/linuxfoundation/lfx-v2-committee-service/pkg/errors"
	fgatypes "github.com/linuxfoundation/lfx-v2-fga-sync/pkg/types"
)

// TestMockCommitteeMemberWriter implements the full CommitteeWriter interface for testing
type TestMockCommitteeMemberWriter struct {
	*mock.MockRepository
	members            map[string]*model.CommitteeMember
	customRevisions    map[string]uint64 // for testing revision conflicts
	createErr          error             // when set, CreateMember returns it without storing anything
	rejectCancelledCtx bool              // when set, DeleteMember/GetMemberRevision return ctx.Err() if ctx is already done

	mu          sync.Mutex // guards deletedKeys (DeleteMember may run in a background cleanup goroutine)
	deletedKeys []string   // keys passed to DeleteMember (for asserting rollback / async stale cleanup)
}

// wasDeleted reports whether DeleteMember was called for key (thread-safe; the org-change stale-key
// cleanup runs in a background goroutine).
func (w *TestMockCommitteeMemberWriter) wasDeleted(key string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, k := range w.deletedKeys {
		if k == key {
			return true
		}
	}
	return false
}

// emailTaken reports whether another stored member of the same committee has member's email, which the
// storage layer rejects.
func (w *TestMockCommitteeMemberWriter) emailTaken(ctx context.Context, member *model.CommitteeMember) bool {
	for uid, other := range w.members {
		if uid != member.UID && other.CommitteeUID == member.CommitteeUID && other.BuildIndexKey(ctx) == member.BuildIndexKey(ctx) {
			return true
		}
	}
	return false
}

func NewTestMockCommitteeMemberWriter(mockRepo *mock.MockRepository) *TestMockCommitteeMemberWriter {
	return &TestMockCommitteeMemberWriter{
		MockRepository:  mockRepo,
		members:         make(map[string]*model.CommitteeMember),
		customRevisions: make(map[string]uint64),
	}
}

// Implement CommitteeBaseWriter interface
func (w *TestMockCommitteeMemberWriter) Create(ctx context.Context, committee *model.Committee) error {
	mockWriter := mock.NewMockCommitteeWriter(w.MockRepository)
	return mockWriter.Create(ctx, committee)
}

func (w *TestMockCommitteeMemberWriter) UpdateBase(ctx context.Context, committee *model.Committee, revision uint64) error {
	mockWriter := mock.NewMockCommitteeWriter(w.MockRepository)
	return mockWriter.UpdateBase(ctx, committee, revision)
}

func (w *TestMockCommitteeMemberWriter) UpdateHasMailingList(ctx context.Context, uid string, hasMailingList bool) (*model.CommitteeBase, bool, error) {
	mockWriter := mock.NewMockCommitteeWriter(w.MockRepository)
	return mockWriter.UpdateHasMailingList(ctx, uid, hasMailingList)
}

func (w *TestMockCommitteeMemberWriter) UpdateTotalMembers(ctx context.Context, uid string, totalMembers int) (*model.CommitteeBase, bool, error) {
	mockWriter := mock.NewMockCommitteeWriter(w.MockRepository)
	return mockWriter.UpdateTotalMembers(ctx, uid, totalMembers)
}

func (w *TestMockCommitteeMemberWriter) Delete(ctx context.Context, uid string, revision uint64) error {
	mockWriter := mock.NewMockCommitteeWriter(w.MockRepository)
	return mockWriter.Delete(ctx, uid, revision)
}

// Implement CommitteeSettingsWriter interface
func (w *TestMockCommitteeMemberWriter) UpdateSetting(ctx context.Context, settings *model.CommitteeSettings, revision uint64) error {
	mockWriter := mock.NewMockCommitteeWriter(w.MockRepository)
	return mockWriter.UpdateSetting(ctx, settings, revision)
}

// Implement CommitteeMemberWriter interface
func (w *TestMockCommitteeMemberWriter) CreateMember(ctx context.Context, member *model.CommitteeMember) error {
	if member == nil {
		return errs.NewValidation("member cannot be nil")
	}
	if w.createErr != nil {
		return w.createErr
	}
	if w.emailTaken(ctx, member) {
		return errs.NewConflict("member with the same email already exists in the committee")
	}

	// Store the member
	w.members[member.UID] = member
	return nil
}

func (w *TestMockCommitteeMemberWriter) UpdateMember(ctx context.Context, member *model.CommitteeMember, revision uint64) (*model.CommitteeMember, error) {
	if _, exists := w.members[member.UID]; !exists {
		return nil, errs.NewNotFound("committee member not found", fmt.Errorf("member UID: %s", member.UID))
	}

	if w.emailTaken(ctx, member) {
		return nil, errs.NewConflict("member with the same email already exists in the committee")
	}

	// Check revision if custom revision is set
	if expectedRev, hasCustom := w.customRevisions[member.UID]; hasCustom {
		if expectedRev != revision {
			return nil, errs.NewConflict("committee member has been modified by another process")
		}
	}

	// Update the member
	w.members[member.UID] = member
	return member, nil
}

func (w *TestMockCommitteeMemberWriter) DeleteMember(ctx context.Context, uid string, revision uint64) error {
	if w.rejectCancelledCtx && ctx.Err() != nil {
		return ctx.Err()
	}
	if _, exists := w.members[uid]; !exists {
		return errs.NewNotFound("member not found")
	}

	// Check revision for optimistic locking
	currentRevision, err := w.GetMemberRevision(ctx, uid)
	if err != nil {
		return err
	}

	if currentRevision != revision {
		return errs.NewConflict("committee member has been modified by another process")
	}

	delete(w.members, uid)
	w.mu.Lock()
	w.deletedKeys = append(w.deletedKeys, uid)
	w.mu.Unlock()
	return nil
}

func (w *TestMockCommitteeMemberWriter) GetMemberRevision(ctx context.Context, uid string) (uint64, error) {
	if w.rejectCancelledCtx && ctx.Err() != nil {
		return 0, ctx.Err()
	}
	// Check if member exists in our local storage
	if _, exists := w.members[uid]; exists {
		// Check if we have a custom revision set
		if rev, exists := w.customRevisions[uid]; exists {
			return rev, nil
		}
		return 1, nil
	}

	// Delegate to mock repository for members that might be in the global mock
	return w.MockRepository.GetMemberRevision(ctx, uid)
}

// SetMemberRevision allows tests to set custom revisions
func (w *TestMockCommitteeMemberWriter) SetMemberRevision(uid string, revision uint64) {
	if w.customRevisions == nil {
		w.customRevisions = make(map[string]uint64)
	}
	w.customRevisions[uid] = revision
}

// Implement CommitteeInviteWriter interface
func (w *TestMockCommitteeMemberWriter) CreateInvite(ctx context.Context, invite *model.CommitteeInvite) error {
	mockWriter := mock.NewMockCommitteeWriter(w.MockRepository)
	return mockWriter.CreateInvite(ctx, invite)
}

func (w *TestMockCommitteeMemberWriter) UpdateInvite(ctx context.Context, invite *model.CommitteeInvite, revision uint64) error {
	mockWriter := mock.NewMockCommitteeWriter(w.MockRepository)
	return mockWriter.UpdateInvite(ctx, invite, revision)
}

// Implement CommitteeApplicationWriter interface
func (w *TestMockCommitteeMemberWriter) CreateApplication(ctx context.Context, application *model.CommitteeApplication) error {
	mockWriter := mock.NewMockCommitteeWriter(w.MockRepository)
	return mockWriter.CreateApplication(ctx, application)
}

func (w *TestMockCommitteeMemberWriter) UpdateApplication(ctx context.Context, application *model.CommitteeApplication, revision uint64) error {
	mockWriter := mock.NewMockCommitteeWriter(w.MockRepository)
	return mockWriter.UpdateApplication(ctx, application, revision)
}

func (w *TestMockCommitteeMemberWriter) DeleteApplication(ctx context.Context, application *model.CommitteeApplication) error {
	mockWriter := mock.NewMockCommitteeWriter(w.MockRepository)
	return mockWriter.DeleteApplication(ctx, application)
}

func setupMemberWriterTest() (*committeeWriterOrchestrator, *mock.MockRepository, *TestMockCommitteeMemberWriter) {
	mockRepo := mock.NewMockRepository()
	memberWriter := NewTestMockCommitteeMemberWriter(mockRepo)

	// Create orchestrator with mocks
	orchestrator := &committeeWriterOrchestrator{
		committeeReader:    mock.NewMockCommitteeReader(mockRepo),
		committeeWriter:    memberWriter,
		committeePublisher: mock.NewMockCommitteePublisher(),
		projectRetriever:   mock.NewMockProjectRetriever(mockRepo),
	}

	return orchestrator, mockRepo, memberWriter
}

// writerTestUserReader is a configurable UserReader mock for committee_member_writer tests.
type writerTestUserReader struct {
	usernames map[string]string // email → username
	err       error             // returned by UsernameByEmail when non-nil
	calls     int               // number of UsernameByEmail calls
}

func (r *writerTestUserReader) UsernameByEmail(_ context.Context, email string) (string, error) {
	r.calls++
	if r.err != nil {
		return "", r.err
	}
	return r.usernames[email], nil
}

func (r *writerTestUserReader) EmailsByAuthToken(_ context.Context, _ string) (*model.UserEmails, error) {
	return nil, nil
}

func (r *writerTestUserReader) UserMetadataByPrincipal(_ context.Context, _ string) (*model.UserMetadata, error) {
	return nil, nil
}

// TestMockCommitteeReader is a minimal mock reader for testing
type TestMockCommitteeReader struct {
	memberRevisions map[string]uint64
}

func (r *TestMockCommitteeReader) GetBase(ctx context.Context, uid string) (*model.CommitteeBase, uint64, error) {
	return nil, 0, errs.NewNotFound("not implemented for this test")
}

func (r *TestMockCommitteeReader) ListAllUIDs(ctx context.Context) ([]string, error) {
	return nil, errs.NewNotFound("not implemented for this test")
}

func (r *TestMockCommitteeReader) FindUIDByProjectAndName(ctx context.Context, projectUID, name string) (string, error) {
	return "", errs.NewNotFound("not implemented for this test")
}

func (r *TestMockCommitteeReader) GetSettings(ctx context.Context, committeeUID string) (*model.CommitteeSettings, uint64, error) {
	return nil, 0, errs.NewNotFound("not implemented for this test")
}

func (r *TestMockCommitteeReader) GetMember(ctx context.Context, uid string) (*model.CommitteeMember, uint64, error) {
	return nil, 0, errs.NewNotFound("not implemented for this test")
}

func (r *TestMockCommitteeReader) GetMemberRevision(ctx context.Context, uid string) (uint64, error) {
	if revision, exists := r.memberRevisions[uid]; exists {
		return revision, nil
	}
	return 0, errs.NewNotFound("member not found")
}

func (r *TestMockCommitteeReader) ListMembersByCommittee(ctx context.Context, committeeUID string) ([]*model.CommitteeMember, error) {
	return []*model.CommitteeMember{}, errs.NewNotFound("not implemented for this test")
}

func (r *TestMockCommitteeReader) ListMembersByOrganization(_ context.Context, _ string) ([]*model.CommitteeMember, error) {
	return []*model.CommitteeMember{}, nil
}

func (r *TestMockCommitteeReader) ListMembersByEmail(_ context.Context, _ string) ([]*model.CommitteeMember, error) {
	return []*model.CommitteeMember{}, nil
}

func (r *TestMockCommitteeReader) ListMembersByUsername(_ context.Context, _ string) ([]*model.CommitteeMember, error) {
	return []*model.CommitteeMember{}, nil
}

func (r *TestMockCommitteeReader) ListAllMembers(_ context.Context) ([]*model.CommitteeMember, error) {
	return []*model.CommitteeMember{}, nil
}

func (r *TestMockCommitteeReader) EachMember(ctx context.Context, fn func(*model.CommitteeMember) error) error {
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

func (r *TestMockCommitteeReader) EachMemberStrict(ctx context.Context, fn func(*model.CommitteeMember) error) error {
	return r.EachMember(ctx, fn)
}

func (r *TestMockCommitteeReader) EachCommitteeMemberStrict(_ context.Context, _ string, _ func(*model.CommitteeMember) error) error {
	return errs.NewNotFound("not implemented for this test")
}

// Implement CommitteeInviteReader interface
func (r *TestMockCommitteeReader) GetInvite(ctx context.Context, uid string) (*model.CommitteeInvite, uint64, error) {
	return nil, 0, errs.NewNotFound("not implemented for this test")
}

func (r *TestMockCommitteeReader) ListInvites(ctx context.Context, committeeUID string) ([]*model.CommitteeInvite, error) {
	return []*model.CommitteeInvite{}, nil
}

func (r *TestMockCommitteeReader) ListAllInvites(_ context.Context) ([]*model.CommitteeInvite, error) {
	return []*model.CommitteeInvite{}, nil
}

// Implement CommitteeApplicationReader interface
func (r *TestMockCommitteeReader) GetApplication(ctx context.Context, uid string) (*model.CommitteeApplication, uint64, error) {
	return nil, 0, errs.NewNotFound("not implemented for this test")
}

func (r *TestMockCommitteeReader) ListApplications(ctx context.Context, committeeUID string) ([]*model.CommitteeApplication, error) {
	return []*model.CommitteeApplication{}, nil
}

func (r *TestMockCommitteeReader) ListAllApplications(_ context.Context) ([]*model.CommitteeApplication, error) {
	return []*model.CommitteeApplication{}, nil
}

func TestCommitteeWriterOrchestrator_CreateMember(t *testing.T) {
	t.Run("name validation precedes persistence and publication", func(t *testing.T) {
		tests := []struct {
			name          string
			firstName     string
			lastName      string
			skipEnrich    bool
			knownIdentity bool
			expectedError string
		}{
			{name: "omitted names", expectedError: "first_name is required"},
			{name: "missing first name", lastName: "Last", expectedError: "first_name is required"},
			{name: "missing last name", firstName: "First", expectedError: "last_name is required"},
			{name: "blank first name", firstName: " \t\u00a0", lastName: "Last", expectedError: "first_name is required"},
			{name: "blank last name", firstName: "First", lastName: " \n\u2003", expectedError: "last_name is required"},
			{name: "skip enrichment cannot bypass validation", skipEnrich: true, expectedError: "first_name is required"},
			{name: "verified identity cannot bypass validation", knownIdentity: true, expectedError: "first_name is required"},
			{name: "complete member", firstName: "First", lastName: "Last"},
			{name: "complete verified member", firstName: "First", lastName: "Last", knownIdentity: true},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				f := newBulkFixture()
				member := &model.CommitteeMember{CommitteeMemberBase: model.CommitteeMemberBase{
					CommitteeUID: f.committeeUID, Email: "first.last@example.com",
					FirstName: tt.firstName, LastName: tt.lastName,
				}}
				if tt.knownIdentity {
					member.IdentityLookup = model.NewIdentityLookup(member.Email, "first-last", nil)
				}
				created, err := f.orchestrator.CreateMember(context.Background(), member, false, tt.skipEnrich)
				if tt.expectedError == "" {
					require.NoError(t, err)
					require.NotNil(t, created)
					assert.EqualValues(t, 1, f.writer.writes.Load())
					assert.NotEmpty(t, f.publisher.IndexerMessages)
					return
				}
				require.Error(t, err)
				var validation errs.Validation
				require.ErrorAs(t, err, &validation)
				assert.EqualError(t, err, tt.expectedError)
				assert.Nil(t, created)
				assert.Zero(t, f.writer.writes.Load())
				assert.Empty(t, f.writer.members)
				assert.Empty(t, f.publisher.IndexerMessages)
				assert.Zero(t, f.publisher.MemberPutCallCount)
				assert.Nil(t, f.publisher.LastEvent)
			})
		}
	})

	tests := []struct {
		name           string
		setupMock      func(*mock.MockRepository)
		member         *model.CommitteeMember
		expectError    bool
		expectedError  string
		validateResult func(*testing.T, *model.CommitteeMember)
	}{
		{
			name: "successful member creation",
			setupMock: func(mockRepo *mock.MockRepository) {
				// Add a test committee
				committee := &model.Committee{
					CommitteeBase: model.CommitteeBase{
						UID:       "committee-123",
						Name:      "Test Committee",
						Category:  "Technical",
						CreatedAt: time.Now(),
						UpdatedAt: time.Now(),
					},
					CommitteeSettings: &model.CommitteeSettings{
						UID:                   "committee-123",
						BusinessEmailRequired: false,
						CreatedAt:             time.Now(),
						UpdatedAt:             time.Now(),
					},
				}
				mockRepo.AddCommittee(committee)
			},
			member: &model.CommitteeMember{
				CommitteeMemberBase: model.CommitteeMemberBase{
					CommitteeUID: "committee-123",
					Email:        "test@example.com",
					Username:     "testuser",
					FirstName:    "Test",
					LastName:     "User",
					Organization: model.CommitteeMemberOrganization{
						Name: "Test Org",
					},
				},
			},
			expectError: false,
			validateResult: func(t *testing.T, member *model.CommitteeMember) {
				assert.NotEmpty(t, member.UID, "UID should be generated")
				assert.NotZero(t, member.CreatedAt, "CreatedAt should be set")
				assert.NotZero(t, member.UpdatedAt, "UpdatedAt should be set")
				assert.Equal(t, "committee-123", member.CommitteeUID)
				assert.Equal(t, "test@example.com", member.Email)
			},
		},
		{
			// Regression guard (LFXV2-1442 / Org Lens board-committee tab): CreateMember MUST denormalize
			// project_uid/project_slug from the parent committee, and MUST override any caller-supplied
			// value with the committee's authoritative one. Members created without this (pre-LFXV2-1442)
			// carried an empty project_uid in KV truth and were silently dropped by the org-seat project
			// family filter. A trusted-but-wrong caller value must not be able to reintroduce the drift.
			name: "denormalizes project_uid/project_slug from committee, overriding caller input",
			setupMock: func(mockRepo *mock.MockRepository) {
				committee := &model.Committee{
					CommitteeBase: model.CommitteeBase{
						UID:         "committee-123",
						Name:        "Test Committee",
						Category:    "Technical",
						ProjectUID:  "project-authoritative",
						ProjectSlug: "authoritative-foundation",
						CreatedAt:   time.Now(),
						UpdatedAt:   time.Now(),
					},
					CommitteeSettings: &model.CommitteeSettings{
						UID:                   "committee-123",
						BusinessEmailRequired: false,
					},
				}
				mockRepo.AddCommittee(committee)
			},
			member: &model.CommitteeMember{
				CommitteeMemberBase: model.CommitteeMemberBase{
					CommitteeUID: "committee-123",
					Email:        "test@example.com",
					Username:     "testuser",
					Organization: model.CommitteeMemberOrganization{Name: "Test Org"},
					// Caller-supplied values that must be ignored in favor of the committee's.
					FirstName:   "First",
					LastName:    "Last",
					ProjectUID:  "project-wrong",
					ProjectSlug: "wrong-foundation",
				},
			},
			expectError: false,
			validateResult: func(t *testing.T, member *model.CommitteeMember) {
				assert.Equal(t, "project-authoritative", member.ProjectUID,
					"project_uid must be denormalized from the committee, not the caller")
				assert.Equal(t, "authoritative-foundation", member.ProjectSlug,
					"project_slug must be denormalized from the committee, not the caller")
			},
		},
		{
			name: "committee not found",
			setupMock: func(mockRepo *mock.MockRepository) {
				// Don't add any committee
			},
			member: &model.CommitteeMember{
				CommitteeMemberBase: model.CommitteeMemberBase{
					CommitteeUID: "nonexistent-committee",
					Email:        "test@example.com",
				},
			},
			expectError:   true,
			expectedError: "committee not found",
		},
		{
			name: "duplicate member in same committee",
			setupMock: func(mockRepo *mock.MockRepository) {
				committee := &model.Committee{
					CommitteeBase: model.CommitteeBase{
						UID:      "committee-123",
						Name:     "Test Committee",
						Category: "Technical",
					},
				}
				mockRepo.AddCommittee(committee)
			},
			member: &model.CommitteeMember{
				CommitteeMemberBase: model.CommitteeMemberBase{
					CommitteeUID: "committee-123",
					Email:        "duplicate@example.com",
					Username:     "testuser",
					FirstName:    "First",
					LastName:     "Last",
					Organization: model.CommitteeMemberOrganization{
						Name: "Test Org",
					},
				},
			},
			expectError:   true,
			expectedError: "member with the same email already exists in the committee",
		},
		{
			name: "missing required email",
			setupMock: func(mockRepo *mock.MockRepository) {
				committee := &model.Committee{
					CommitteeBase: model.CommitteeBase{
						UID:      "committee-123",
						Name:     "Test Committee",
						Category: "Technical",
					},
				}
				mockRepo.AddCommittee(committee)
			},
			member: &model.CommitteeMember{
				CommitteeMemberBase: model.CommitteeMemberBase{
					CommitteeUID: "committee-123",
					Username:     "testuser",
					// Missing Email
				},
			},
			expectError:   true,
			expectedError: "email is required",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			orchestrator, mockRepo, memberWriter := setupMemberWriterTest()
			tt.setupMock(mockRepo)

			// For duplicate test, create the first member
			if tt.name == "duplicate member in same committee" {
				firstMember := &model.CommitteeMember{
					CommitteeMemberBase: model.CommitteeMemberBase{
						UID:          uuid.New().String(),
						CommitteeUID: "committee-123",
						Email:        "duplicate@example.com",
						Username:     "firstuser",
					},
				}
				require.NoError(t, memberWriter.CreateMember(context.Background(), firstMember))
			}

			ctx := context.Background()
			result, err := orchestrator.CreateMember(ctx, tt.member, false, false)

			if tt.expectError {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.expectedError)
				assert.Nil(t, result)
			} else {
				require.NoError(t, err)
				require.NotNil(t, result)
				if tt.validateResult != nil {
					tt.validateResult(t, result)
				}
			}
		})
	}
}

func TestCommitteeWriterOrchestrator_CreateMember_BusinessEmailValidation(t *testing.T) {
	orchestrator, mockRepo, _ := setupMemberWriterTest()

	// Setup committee with business email required
	committee := &model.Committee{
		CommitteeBase: model.CommitteeBase{
			UID:      "committee-business-email",
			Name:     "Business Committee",
			Category: "Technical",
		},
		CommitteeSettings: &model.CommitteeSettings{
			UID:                   "committee-business-email",
			BusinessEmailRequired: true,
		},
	}
	mockRepo.AddCommittee(committee)

	member := &model.CommitteeMember{
		CommitteeMemberBase: model.CommitteeMemberBase{
			CommitteeUID: "committee-business-email",
			Email:        "test@example.com",
			Username:     "testuser",
			FirstName:    "First",
			LastName:     "Last",
			Organization: model.CommitteeMemberOrganization{
				Name:    "Test Org",
				Website: "https://testorg.com",
			},
		},
	}

	ctx := context.Background()
	result, err := orchestrator.CreateMember(ctx, member, false, false)

	// Since validateCorporateEmailDomain is currently a placeholder that returns nil,
	// this should succeed
	require.NoError(t, err)
	require.NotNil(t, result)
}

func TestCommitteeWriterOrchestrator_DeleteMember(t *testing.T) {
	tests := []struct {
		name           string
		setupMock      func(*mock.MockRepository, *TestMockCommitteeMemberWriter)
		memberUID      string
		committeeUID   string
		revision       uint64
		expectError    bool
		expectedError  string
		expectNotFound bool
		validateResult func(*testing.T, *TestMockCommitteeMemberWriter)
	}{
		{
			name: "successful member deletion",
			setupMock: func(mockRepo *mock.MockRepository, memberWriter *TestMockCommitteeMemberWriter) {
				// Add a test member
				member := &model.CommitteeMember{
					CommitteeMemberBase: model.CommitteeMemberBase{
						UID:          "member-123",
						CommitteeUID: "committee-123",
						Email:        "test@example.com",
						Username:     "testuser",
						CreatedAt:    time.Now(),
						UpdatedAt:    time.Now(),
					},
				}
				memberWriter.members["member-123"] = member

				// Add member to mock repo which will set revision automatically
				mockRepo.AddCommitteeMember("committee-123", member)
			},
			memberUID:    "member-123",
			committeeUID: "committee-123",
			revision:     1,
			expectError:  false,
			validateResult: func(t *testing.T, memberWriter *TestMockCommitteeMemberWriter) {
				// Verify member was deleted
				_, exists := memberWriter.members["member-123"]
				assert.False(t, exists, "Member should have been deleted")
			},
		},
		{
			name: "member not found",
			setupMock: func(mockRepo *mock.MockRepository, memberWriter *TestMockCommitteeMemberWriter) {
				// Don't add any member
			},
			memberUID:     "nonexistent-member",
			committeeUID:  "committee-123",
			revision:      1,
			expectError:   true,
			expectedError: "member not found",
		},
		{
			name: "revision mismatch",
			setupMock: func(mockRepo *mock.MockRepository, memberWriter *TestMockCommitteeMemberWriter) {
				// Add a test member
				member := &model.CommitteeMember{
					CommitteeMemberBase: model.CommitteeMemberBase{
						UID:          "member-456",
						CommitteeUID: "committee-123",
						Email:        "test2@example.com",
						Username:     "testuser2",
						CreatedAt:    time.Now(),
						UpdatedAt:    time.Now(),
					},
				}
				memberWriter.members["member-456"] = member

				// Add member to mock repo
				mockRepo.AddCommitteeMember("committee-123", member)
				// Set custom revision to 2 to simulate the member being updated
				memberWriter.SetMemberRevision("member-456", 2)
			},
			memberUID:     "member-456",
			committeeUID:  "committee-123",
			revision:      1, // Wrong revision
			expectError:   true,
			expectedError: "committee member has been modified by another process",
		},
		{
			name: "member belongs to another committee",
			setupMock: func(mockRepo *mock.MockRepository, memberWriter *TestMockCommitteeMemberWriter) {
				member := &model.CommitteeMember{CommitteeMemberBase: model.CommitteeMemberBase{
					UID:          "member-foreign",
					CommitteeUID: "committee-foreign",
					Email:        "first.last@example.com",
					Username:     "first-last",
				}}
				memberWriter.members[member.UID] = member
				mockRepo.AddCommitteeMember(member.CommitteeUID, member)
			},
			memberUID:      "member-foreign",
			committeeUID:   "committee-123",
			revision:       1,
			expectError:    true,
			expectedError:  "committee member not found",
			expectNotFound: true,
			validateResult: func(t *testing.T, memberWriter *TestMockCommitteeMemberWriter) {
				assert.Contains(t, memberWriter.members, "member-foreign")
				assert.Empty(t, memberWriter.deletedKeys)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			orchestrator, mockRepo, memberWriter := setupMemberWriterTest()
			tt.setupMock(mockRepo, memberWriter)
			publisher := &mock.MockCommitteePublisher{}
			orchestrator.committeePublisher = publisher

			ctx := context.Background()
			err := orchestrator.DeleteMember(ctx, tt.committeeUID, tt.memberUID, tt.revision, false, false)

			if tt.expectError {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.expectedError)
				if tt.expectNotFound {
					var notFound errs.NotFound
					assert.True(t, errors.As(err, &notFound))
					assert.Nil(t, publisher.LastIndexerMessage)
					assert.Nil(t, publisher.LastEvent)
					assert.Zero(t, publisher.MemberRemoveCallCount)
				}
				if tt.validateResult != nil {
					tt.validateResult(t, memberWriter)
				}
			} else {
				require.NoError(t, err)
				if tt.validateResult != nil {
					tt.validateResult(t, memberWriter)
				}
			}
		})
	}
}

// flakyOldSeatReader wraps a real reader but forces GetMember(targetUID) to return a configurable
// non-NotFound (transient) error, to exercise ReassignMember's "old seat state unconfirmed" branch.
type flakyOldSeatReader struct {
	port.CommitteeReader
	targetUID string
	err       error
}

func (r *flakyOldSeatReader) GetMember(ctx context.Context, uid string) (*model.CommitteeMember, uint64, error) {
	if uid == r.targetUID {
		return nil, 0, r.err
	}
	return r.CommitteeReader.GetMember(ctx, uid)
}

func TestCommitteeWriterOrchestrator_ReassignMember(t *testing.T) {
	for _, tt := range []struct {
		name, firstName, lastName, expectedError string
	}{
		{name: "missing first name", lastName: "Last", expectedError: "first_name is required"},
		{name: "missing last name", firstName: "First", expectedError: "last_name is required"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newBulkFixture()
			oldMember := testMember("old-member", f.committeeUID, "first.last+old@example.com", "first-last", "")
			f.writer.members[oldMember.UID] = oldMember
			f.repo.AddCommitteeMember(f.committeeUID, oldMember)
			newMember := &model.CommitteeMember{CommitteeMemberBase: model.CommitteeMemberBase{
				CommitteeUID: f.committeeUID, Email: "first.last@example.com",
				FirstName: tt.firstName, LastName: tt.lastName,
			}}

			result, err := f.orchestrator.ReassignMember(context.Background(), oldMember.UID, 1, newMember, false)

			var validation errs.Validation
			require.ErrorAs(t, err, &validation)
			assert.EqualError(t, err, tt.expectedError)
			assert.Nil(t, result)
			assert.Zero(t, f.writer.writes.Load())
			assert.Empty(t, f.writer.deletedKeys)
			assert.Same(t, oldMember, f.writer.members[oldMember.UID])
			assert.Empty(t, f.publisher.IndexerMessages)
			assert.Nil(t, f.publisher.LastEvent)
		})
	}
}

// TestReassignMember_UnconfirmedOldSeatRetainsNewSeat verifies that when the old-seat delete fails and
// the confirming re-read also fails with a non-NotFound (transient) error, ReassignMember does NOT roll
// back the freshly created seat: rolling back when the delete may already have committed would leave the
// seat with no holder at all. Instead it retains the new seat and returns an error for manual
// reconciliation (a visible duplicate is preferable to silent data loss).
func TestReassignMember_UnconfirmedOldSeatRetainsNewSeat(t *testing.T) {
	orchestrator, mockRepo, memberWriter := setupMemberWriterTest()

	committee := &model.Committee{
		CommitteeBase: model.CommitteeBase{
			UID:      "committee-reassign-unconfirmed",
			Name:     "Reassign Unconfirmed Committee",
			Category: "Technical",
		},
		CommitteeSettings: &model.CommitteeSettings{
			UID:                   "committee-reassign-unconfirmed",
			BusinessEmailRequired: false,
		},
	}
	mockRepo.AddCommittee(committee)

	const oldMemberUID = "old-holder-unconfirmed"
	// Force the old-seat read (used by both DeleteMember and the post-delete confirm) to fail with a
	// transient, non-NotFound error so we land in the "unconfirmed" branch.
	orchestrator.committeeReader = &flakyOldSeatReader{
		CommitteeReader: orchestrator.committeeReader,
		targetUID:       oldMemberUID,
		err:             errs.NewUnexpected("nats read timeout"),
	}

	newMember := &model.CommitteeMember{
		CommitteeMemberBase: model.CommitteeMemberBase{
			CommitteeUID: "committee-reassign-unconfirmed",
			Email:        "new-holder@example.com",
			Username:     "newholder",
			FirstName:    "First",
			LastName:     "Last",
			Organization: model.CommitteeMemberOrganization{Name: "New Org"},
		},
	}

	ctx := context.Background()
	res, err := orchestrator.ReassignMember(ctx, oldMemberUID, 1, newMember, false)

	// The new seat is retained (nil member returned) and an error signals manual reconciliation.
	require.Error(t, err)
	assert.Nil(t, res)
	assert.Contains(t, err.Error(), "new seat retained")

	// The freshly created seat must still be present — it must NOT have been rolled back.
	var retained bool
	for _, m := range memberWriter.members {
		if m != nil && m.Email == newMember.Email {
			retained = true
			break
		}
	}
	assert.True(t, retained, "new seat must be retained (not rolled back) when the old seat state is unconfirmed")
}

func TestCommitteeWriterOrchestrator_validateCorporateEmailDomain(t *testing.T) {
	orchestrator, _, _ := setupMemberWriterTest()

	ctx := context.Background()
	err := orchestrator.validateCorporateEmailDomain(ctx, "test@example.com")

	// Currently a placeholder that returns nil
	assert.NoError(t, err)
}

func TestCommitteeWriterOrchestrator_validateUsernameExists(t *testing.T) {
	orchestrator, _, _ := setupMemberWriterTest()

	ctx := context.Background()
	err := orchestrator.validateUsernameExists(ctx, "testuser")

	// Currently a placeholder that returns nil
	assert.NoError(t, err)
}

func TestCommitteeWriterOrchestrator_validateOrganizationExists(t *testing.T) {
	orchestrator, _, _ := setupMemberWriterTest()

	ctx := context.Background()
	err := orchestrator.validateOrganizationExists(ctx, "Test Organization")

	// Currently a placeholder that returns nil
	assert.NoError(t, err)
}

type stubB2BOrgResolver struct {
	sfid string
	ok   bool
	err  error
}

func (s stubB2BOrgResolver) ResolveByUID(_ context.Context, _ string) (string, bool, error) {
	if s.err != nil {
		return "", false, s.err
	}
	return s.sfid, s.ok, nil
}

type stubB2BOrgFallbackResolver struct {
	sfid string
	ok   bool
	err  error

	// gotName and gotWebsite, when non-nil, capture the arguments ResolveSFID
	// was called with, so tests can assert the service forwards the org's
	// actual name/website rather than empty or swapped values.
	gotName    *string
	gotWebsite *string
}

func (s stubB2BOrgFallbackResolver) ResolveSFID(_ context.Context, name, website string) (string, bool, error) {
	if s.gotName != nil {
		*s.gotName = name
	}
	if s.gotWebsite != nil {
		*s.gotWebsite = website
	}
	if s.err != nil {
		return "", false, s.err
	}
	return s.sfid, s.ok, nil
}

func TestCommitteeWriterOrchestrator_sanitizeMemberOrganization(t *testing.T) {
	orchestrator, _, _ := setupMemberWriterTest()
	orchestrator.b2bOrgResolver = stubB2BOrgResolver{sfid: "0014100000Te2ovAAB", ok: true}

	org := model.CommitteeMemberOrganization{ID: "0014100000Te2ovAAB", Name: "LF"}
	_, err := orchestrator.sanitizeMemberOrganization(context.Background(), &org, nil)
	require.NoError(t, err)
	assert.Equal(t, "0014100000Te2ovAAB", org.ID)

	orchestrator.b2bOrgResolver = stubB2BOrgResolver{}
	org = model.CommitteeMemberOrganization{ID: "51fde723-67df-4e0e-91c6-936d01d59559", Name: "Acme", Website: "https://acme.com"}
	_, err = orchestrator.sanitizeMemberOrganization(context.Background(), &org, nil)
	require.NoError(t, err)
	assert.Empty(t, org.ID)
	assert.Equal(t, "Acme", org.Name)
	assert.Equal(t, "https://acme.com", org.Website)
}

func TestCommitteeWriterOrchestrator_sanitizeMemberOrganization_nonSFIDCleared(t *testing.T) {
	orchestrator, _, _ := setupMemberWriterTest()
	// Resolver would return found=true if called, but the pre-filter must prevent
	// non-SFID-shaped ids from even reaching the resolver (FR-005 / T017).
	orchestrator.b2bOrgResolver = stubB2BOrgResolver{sfid: "0014100000Te2ovAAB", ok: true}

	cases := []struct {
		name string
		id   string
	}{
		{"CDP UUID", "51fde723-67df-4e0e-91c6-936d01d59559"},
		{"hex digest", "abc123de45fg6789abcd1234ef567890"},
		{"arbitrary non-sfid", "not-a-sfid"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			org := model.CommitteeMemberOrganization{ID: tc.id, Name: "Acme"}
			_, err := orchestrator.sanitizeMemberOrganization(context.Background(), &org, nil)
			require.NoError(t, err)
			assert.Empty(t, org.ID, "non-SFID id %q must be cleared before lookup", tc.id)
		})
	}
}

func TestCommitteeWriterOrchestrator_sanitizeMemberOrganization_nonSFIDFallbackResolves(t *testing.T) {
	orchestrator, _, _ := setupMemberWriterTest()
	// Primary resolver is ID-keyed and must not be consulted for a non-SFID id.
	orchestrator.b2bOrgResolver = stubB2BOrgResolver{err: fmt.Errorf("should not call primary resolver")}
	var gotName, gotWebsite string
	orchestrator.b2bOrgFallbackResolver = stubB2BOrgFallbackResolver{
		sfid: "0014100000Te2ovAAB", ok: true,
		gotName: &gotName, gotWebsite: &gotWebsite,
	}

	org := model.CommitteeMemberOrganization{ID: "51fde723-67df-4e0e-91c6-936d01d59559", Name: "Acme", Website: "https://acme.com"}
	_, err := orchestrator.sanitizeMemberOrganization(context.Background(), &org, nil)
	require.NoError(t, err)
	assert.Equal(t, "Acme", gotName, "fallback must be called with the org's actual name")
	assert.Equal(t, "https://acme.com", gotWebsite, "fallback must be called with the org's actual website")
	assert.Equal(t, "0014100000Te2ovAAB", org.ID)
}

func TestCommitteeWriterOrchestrator_sanitizeMemberOrganization_nonSFIDFallbackMissClearsID(t *testing.T) {
	orchestrator, _, _ := setupMemberWriterTest()
	orchestrator.b2bOrgResolver = stubB2BOrgResolver{err: fmt.Errorf("should not call primary resolver")}
	orchestrator.b2bOrgFallbackResolver = stubB2BOrgFallbackResolver{ok: false}

	org := model.CommitteeMemberOrganization{ID: "51fde723-67df-4e0e-91c6-936d01d59559", Name: "Acme", Website: "https://acme.com"}
	_, err := orchestrator.sanitizeMemberOrganization(context.Background(), &org, nil)
	require.NoError(t, err, "a fallback miss must fail open, not return an error")
	assert.Empty(t, org.ID)
	assert.Equal(t, "Acme", org.Name, "org name/website must be preserved when only the id is cleared")
}

func TestCommitteeWriterOrchestrator_sanitizeMemberOrganization_nonSFIDFallbackErrorClearsID(t *testing.T) {
	orchestrator, _, _ := setupMemberWriterTest()
	orchestrator.b2bOrgResolver = stubB2BOrgResolver{err: fmt.Errorf("should not call primary resolver")}
	orchestrator.b2bOrgFallbackResolver = stubB2BOrgFallbackResolver{err: fmt.Errorf("nats request failed")}

	org := model.CommitteeMemberOrganization{ID: "51fde723-67df-4e0e-91c6-936d01d59559", Name: "Acme", Website: "https://acme.com"}
	_, err := orchestrator.sanitizeMemberOrganization(context.Background(), &org, nil)
	require.NoError(t, err, "a fallback resolver error must fail open, not propagate")
	assert.Empty(t, org.ID)
	assert.Equal(t, "Acme", org.Name, "org name/website must be preserved when only the id is cleared")
}

func TestCommitteeWriterOrchestrator_sanitizeMemberOrganization_SFIDShapedMissClearsIDWithoutFallback(t *testing.T) {
	orchestrator, _, _ := setupMemberWriterTest()
	orchestrator.b2bOrgResolver = stubB2BOrgResolver{} // primary lookup misses
	// Fallback is configured to resolve successfully; it must not be consulted
	// for a SFID-shaped id, since a well-formed but unknown SFID is a stronger
	// misattribution risk than a legacy id in need of migration.
	orchestrator.b2bOrgFallbackResolver = stubB2BOrgFallbackResolver{sfid: "0014100000Te2ovAAB", ok: true}

	org := model.CommitteeMemberOrganization{ID: "001B000000IqhSLIAZ", Name: "Acme", Website: "https://acme.com"}
	_, err := orchestrator.sanitizeMemberOrganization(context.Background(), &org, nil)
	require.NoError(t, err)
	assert.Empty(t, org.ID, "SFID-shaped id that misses primary lookup must be cleared, not fallback-resolved")
}

func TestCommitteeWriterOrchestrator_sanitizeMemberOrganization_nilFallbackClearsID(t *testing.T) {
	orchestrator, _, _ := setupMemberWriterTest()
	orchestrator.b2bOrgResolver = stubB2BOrgResolver{err: fmt.Errorf("should not call primary resolver")}
	orchestrator.b2bOrgFallbackResolver = nil

	// Non-SFID-shaped id: fallback would be consulted here if configured, so this
	// exercises the nil-fallback branch. A SFID-shaped id never reaches fallback
	// at all, regardless of whether it's nil.
	org := model.CommitteeMemberOrganization{ID: "51fde723-67df-4e0e-91c6-936d01d59559", Name: "Acme", Website: "https://acme.com"}
	_, err := orchestrator.sanitizeMemberOrganization(context.Background(), &org, nil)
	require.NoError(t, err)
	assert.Empty(t, org.ID)
}

func TestCommitteeWriterOrchestrator_CreateMember_UnresolvedOrgIDClearsID(t *testing.T) {
	orchestrator, mockRepo, memberWriter := setupMemberWriterTest()
	orchestrator.b2bOrgResolver = stubB2BOrgResolver{} // not found

	committee := &model.Committee{
		CommitteeBase:     model.CommitteeBase{UID: "committee-123", Name: "Test Committee", Category: "Technical"},
		CommitteeSettings: &model.CommitteeSettings{BusinessEmailRequired: false},
	}
	mockRepo.AddCommittee(committee)

	member := &model.CommitteeMember{
		CommitteeMemberBase: model.CommitteeMemberBase{
			CommitteeUID: "committee-123",
			Email:        "test@example.com",
			Username:     "testuser",
			FirstName:    "Test",
			LastName:     "User",
			Organization: model.CommitteeMemberOrganization{
				// SFID-shaped so the pre-filter passes it through to the resolver;
				// the not-found stub then exercises the resolver's clear branch.
				ID:      "001B000000IqhSLIAZ",
				Name:    "Acme Corp",
				Website: "https://acme.com",
			},
		},
	}

	result, err := orchestrator.CreateMember(context.Background(), member, false, false)
	require.NoError(t, err)
	require.NotNil(t, result)
	assert.Empty(t, result.Organization.ID)
	assert.Equal(t, "Acme Corp", result.Organization.Name)
	assert.Equal(t, "https://acme.com", result.Organization.Website)

	stored := memberWriter.members[result.UID]
	require.NotNil(t, stored)
	assert.Empty(t, stored.Organization.ID)
	assert.Equal(t, "Acme Corp", stored.Organization.Name)
	assert.Equal(t, "https://acme.com", stored.Organization.Website)
}

func TestCommitteeWriterOrchestrator_UpdateMember_UnresolvedOrgIDClearsID(t *testing.T) {
	orchestrator, mockRepo, memberWriter := setupMemberWriterTest()
	orchestrator.b2bOrgResolver = stubB2BOrgResolver{} // not found
	orchestrator.userReader = &writerTestUserReader{usernames: map[string]string{"test@example.com": "testuser"}}

	committee := &model.Committee{
		CommitteeBase:     model.CommitteeBase{UID: "committee-123", Name: "Test Committee", Category: "Technical"},
		CommitteeSettings: &model.CommitteeSettings{BusinessEmailRequired: false},
	}
	mockRepo.AddCommittee(committee)

	existing := &model.CommitteeMember{
		CommitteeMemberBase: model.CommitteeMemberBase{
			UID:          "member-123",
			CommitteeUID: "committee-123",
			Email:        "test@example.com",
			Username:     "testuser",
			FirstName:    "Test",
			LastName:     "User",
			Organization: model.CommitteeMemberOrganization{Name: "Acme Corp"},
			CreatedAt:    time.Now().Add(-time.Hour),
			UpdatedAt:    time.Now().Add(-time.Hour),
		},
	}
	mockRepo.AddCommitteeMember("committee-123", existing)
	memberWriter.members["member-123"] = existing
	memberWriter.customRevisions["member-123"] = 1

	updated := &model.CommitteeMember{
		CommitteeMemberBase: model.CommitteeMemberBase{
			UID:          "member-123",
			CommitteeUID: "committee-123",
			Email:        "test@example.com",
			Username:     "testuser",
			FirstName:    "Test",
			LastName:     "User",
			Organization: model.CommitteeMemberOrganization{
				// SFID-shaped so the pre-filter passes it through to the resolver;
				// the not-found stub then exercises the resolver's clear branch.
				ID:      "001B000000IqhSLIAZ",
				Name:    "Acme Corp",
				Website: "https://acme.com",
			},
		},
	}

	result, err := orchestrator.UpdateMember(context.Background(), updated, 1, false, false)
	require.NoError(t, err)
	require.NotNil(t, result)
	assert.Empty(t, result.Organization.ID)
	assert.Equal(t, "Acme Corp", result.Organization.Name)
	assert.Equal(t, "https://acme.com", result.Organization.Website)
}

func TestCommitteeWriterOrchestrator_CreateMember_ResolverErrorKeepsOrgID(t *testing.T) {
	orchestrator, mockRepo, memberWriter := setupMemberWriterTest()
	// Use an SFID-shaped id: the pre-filter passes it through, and the fail-open path
	// keeps it when the resolver returns a transient error.
	const wantID = "001B000000IqhSLIAZ"
	orchestrator.b2bOrgResolver = stubB2BOrgResolver{err: fmt.Errorf("b2b_org lookup failed")}

	committee := &model.Committee{
		CommitteeBase:     model.CommitteeBase{UID: "committee-123", Name: "Test Committee", Category: "Technical"},
		CommitteeSettings: &model.CommitteeSettings{BusinessEmailRequired: false},
	}
	mockRepo.AddCommittee(committee)

	member := &model.CommitteeMember{
		CommitteeMemberBase: model.CommitteeMemberBase{
			CommitteeUID: "committee-123",
			Email:        "test@example.com",
			Username:     "testuser",
			FirstName:    "Test",
			LastName:     "User",
			Organization: model.CommitteeMemberOrganization{
				ID:      wantID,
				Name:    "Acme Corp",
				Website: "https://acme.com",
			},
		},
	}

	result, err := orchestrator.CreateMember(context.Background(), member, false, false)
	require.NoError(t, err)
	require.NotNil(t, result)
	assert.Equal(t, wantID, result.Organization.ID)

	stored := memberWriter.members[result.UID]
	require.NotNil(t, stored)
	assert.Equal(t, wantID, stored.Organization.ID)
}

func TestCommitteeWriterOrchestrator_UpdateMember_ResolverErrorKeepsOrgID(t *testing.T) {
	orchestrator, mockRepo, memberWriter := setupMemberWriterTest()
	// Use an SFID-shaped id: the pre-filter passes it through, and the fail-open path
	// keeps it when the resolver returns a transient error.
	const wantID = "001B000000IqhSLIAZ"
	orchestrator.b2bOrgResolver = stubB2BOrgResolver{err: fmt.Errorf("b2b_org lookup failed")}
	orchestrator.userReader = &writerTestUserReader{usernames: map[string]string{"test@example.com": "testuser"}}

	committee := &model.Committee{
		CommitteeBase:     model.CommitteeBase{UID: "committee-123", Name: "Test Committee", Category: "Technical"},
		CommitteeSettings: &model.CommitteeSettings{BusinessEmailRequired: false},
	}
	mockRepo.AddCommittee(committee)

	existing := &model.CommitteeMember{
		CommitteeMemberBase: model.CommitteeMemberBase{
			UID:          "member-123",
			CommitteeUID: "committee-123",
			Email:        "test@example.com",
			Username:     "testuser",
			FirstName:    "Test",
			LastName:     "User",
			Organization: model.CommitteeMemberOrganization{Name: "Acme Corp"},
			CreatedAt:    time.Now().Add(-time.Hour),
			UpdatedAt:    time.Now().Add(-time.Hour),
		},
	}
	mockRepo.AddCommitteeMember("committee-123", existing)
	memberWriter.members["member-123"] = existing
	memberWriter.customRevisions["member-123"] = 1

	updated := &model.CommitteeMember{
		CommitteeMemberBase: model.CommitteeMemberBase{
			UID:          "member-123",
			CommitteeUID: "committee-123",
			Email:        "test@example.com",
			Username:     "testuser",
			FirstName:    "Test",
			LastName:     "User",
			Organization: model.CommitteeMemberOrganization{
				ID:      wantID,
				Name:    "Acme Corp",
				Website: "https://acme.com",
			},
		},
	}

	result, err := orchestrator.UpdateMember(context.Background(), updated, 1, false, false)
	require.NoError(t, err)
	require.NotNil(t, result)
	assert.Equal(t, wantID, result.Organization.ID)

	stored := memberWriter.members["member-123"]
	require.NotNil(t, stored)
	assert.Equal(t, wantID, stored.Organization.ID)
}

func TestCommitteeWriterOrchestrator_UpdateMember_TrimsWhitespaceOrgIDWithoutLookup(t *testing.T) {
	orchestrator, mockRepo, memberWriter := setupMemberWriterTest()
	const wantID = "001B000000IqhSLIAZ"
	// The trimmed id is unchanged, so it is never sanitized (cleared) on a failed lookup. The
	// data-issue check still looks it up, and a failure there is fail-open.
	orchestrator.b2bOrgResolver = stubB2BOrgResolver{err: fmt.Errorf("b2b_org lookup unavailable")}
	orchestrator.userReader = &writerTestUserReader{usernames: map[string]string{"test@example.com": "testuser"}}

	committee := &model.Committee{
		CommitteeBase:     model.CommitteeBase{UID: "committee-123", Name: "Test Committee", Category: "Technical"},
		CommitteeSettings: &model.CommitteeSettings{BusinessEmailRequired: false},
	}
	mockRepo.AddCommittee(committee)

	existing := &model.CommitteeMember{
		CommitteeMemberBase: model.CommitteeMemberBase{
			UID:          "member-123",
			CommitteeUID: "committee-123",
			Email:        "test@example.com",
			Username:     "testuser",
			FirstName:    "Test",
			LastName:     "User",
			Organization: model.CommitteeMemberOrganization{ID: wantID, Name: "Acme Corp"},
			CreatedAt:    time.Now().Add(-time.Hour),
			UpdatedAt:    time.Now().Add(-time.Hour),
		},
	}
	mockRepo.AddCommitteeMember("committee-123", existing)
	memberWriter.members["member-123"] = existing
	memberWriter.customRevisions["member-123"] = 1

	updated := &model.CommitteeMember{
		CommitteeMemberBase: model.CommitteeMemberBase{
			UID:          "member-123",
			CommitteeUID: "committee-123",
			Email:        "test@example.com",
			Username:     "testuser",
			FirstName:    "Test",
			LastName:     "User",
			Organization: model.CommitteeMemberOrganization{
				ID:   "  " + wantID + "  ",
				Name: "Acme Corp",
			},
		},
	}

	result, err := orchestrator.UpdateMember(context.Background(), updated, 1, false, false)
	require.NoError(t, err)
	require.NotNil(t, result)
	assert.Equal(t, wantID, result.Organization.ID)

	stored := memberWriter.members["member-123"]
	require.NotNil(t, stored)
	assert.Equal(t, wantID, stored.Organization.ID)
}

func TestCommitteeWriterOrchestrator_addOrganizationUserEngagement(t *testing.T) {
	orchestrator, _, _ := setupMemberWriterTest()

	ctx := context.Background()
	err := orchestrator.addOrganizationUserEngagement(ctx, "Test Organization", "testuser")

	// Currently a placeholder that returns nil
	assert.NoError(t, err)
}

func TestCommitteeWriterOrchestrator_publishMemberMessages(t *testing.T) {
	tests := []struct {
		name               string
		action             model.MessageAction
		data               *model.CommitteeMemberMessageData
		wantNameAndAliases []string
	}{
		{
			name:   "publish create message with member data",
			action: model.ActionCreated,
			data: &model.CommitteeMemberMessageData{
				Member: &model.CommitteeMember{
					CommitteeMemberBase: model.CommitteeMemberBase{
						UID:          "member-123",
						CommitteeUID: "committee-123",
						Email:        "test@example.com",
						Username:     "testuser",
					},
				},
			},
		},
		{
			name:   "publish update message with member data",
			action: model.ActionUpdated,
			data: &model.CommitteeMemberMessageData{
				Member: &model.CommitteeMember{
					CommitteeMemberBase: model.CommitteeMemberBase{
						UID:          "member-456",
						CommitteeUID: "committee-123",
						Email:        "updated@example.com",
						Username:     "updateduser",
					},
				},
				OldMember: &model.CommitteeMember{
					CommitteeMemberBase: model.CommitteeMemberBase{
						UID:          "member-456",
						CommitteeUID: "committee-123",
						Email:        "old@example.com",
						Username:     "olduser",
					},
				},
			},
		},
		{
			name:   "publish delete message with member data",
			action: model.ActionDeleted,
			data: &model.CommitteeMemberMessageData{
				Member: &model.CommitteeMember{
					CommitteeMemberBase: model.CommitteeMemberBase{
						UID:          "member-789",
						CommitteeUID: "committee-123",
						Email:        "deleted@example.com",
						Username:     "deleteduser",
					},
				},
			},
		},
		{
			name:   "publish create message includes combined full name in name_and_aliases",
			action: model.ActionCreated,
			data: &model.CommitteeMemberMessageData{
				Member: &model.CommitteeMember{
					CommitteeMemberBase: model.CommitteeMemberBase{
						UID:           "member-987",
						CommitteeUID:  "committee-123",
						CommitteeName: "Governing Board",
						Email:         "jsmith@example.com",
						FirstName:     "Jane",
						LastName:      "Smith",
						Username:      "jsmith",
					},
				},
			},
			wantNameAndAliases: []string{"Jane", "Smith", "Jane Smith"},
		},
	}

	// Verify that PrincipalContextID from context is propagated into the
	// created_by field of the emitted CommitteeEvent, so the notification
	// handler can resolve the inviter's display name.
	t.Run("publish create message — CreatedBy set from context principal", func(t *testing.T) {
		mockRepo := mock.NewMockRepository()
		memberWriter := NewTestMockCommitteeMemberWriter(mockRepo)
		publisher := &mock.MockCommitteePublisher{}
		orchestrator := &committeeWriterOrchestrator{
			committeeReader:    mock.NewMockCommitteeReader(mockRepo),
			committeeWriter:    memberWriter,
			committeePublisher: publisher,
			projectRetriever:   mock.NewMockProjectRetriever(mockRepo),
		}

		ctx := context.WithValue(context.Background(), constants.PrincipalContextID, "test-principal")
		err := orchestrator.publishMemberMessages(ctx, model.ActionCreated, &model.CommitteeMemberMessageData{
			Member: &model.CommitteeMember{
				CommitteeMemberBase: model.CommitteeMemberBase{
					UID: "member-abc", CommitteeUID: "committee-123",
					Email: "user@example.com",
				},
			},
		}, false)
		require.NoError(t, err)

		committeeEvent, ok := publisher.LastEvent.(*model.CommitteeEvent)
		require.True(t, ok, "LastEvent must be *model.CommitteeEvent")
		createdData, ok := committeeEvent.Data.(*model.CommitteeMemberCreatedEventData)
		require.True(t, ok, "event Data must be *model.CommitteeMemberCreatedEventData")
		assert.Equal(t, "test-principal", createdData.CreatedBy, "CreatedBy must be propagated from context")
	})

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockRepo := mock.NewMockRepository()
			memberWriter := NewTestMockCommitteeMemberWriter(mockRepo)
			publisher := &mock.MockCommitteePublisher{}
			orchestrator := &committeeWriterOrchestrator{
				committeeReader:    mock.NewMockCommitteeReader(mockRepo),
				committeeWriter:    memberWriter,
				committeePublisher: publisher,
				projectRetriever:   mock.NewMockProjectRetriever(mockRepo),
			}

			ctx := context.Background()
			err := orchestrator.publishMemberMessages(ctx, tt.action, tt.data, false)

			// Should succeed with mock publisher
			assert.NoError(t, err)

			if tt.wantNameAndAliases != nil {
				// The member and roster records publish concurrently, so pick the member record.
				idx := slices.Index(publisher.IndexerSubjects, constants.IndexCommitteeMemberSubject)
				require.GreaterOrEqual(t, idx, 0)
				msg, ok := publisher.IndexerMessages[idx].(*model.CommitteeIndexerMessage)
				require.True(t, ok)
				require.NotNil(t, msg.IndexingConfig)
				for _, want := range tt.wantNameAndAliases {
					assert.Contains(t, msg.IndexingConfig.NameAndAliases, want)
				}
			}
		})
	}
}

func TestCommitteeWriterOrchestrator_CreateMember_RollbackOnError(t *testing.T) {
	orchestrator, mockRepo, _ := setupMemberWriterTest()

	// Setup committee
	committee := &model.Committee{
		CommitteeBase: model.CommitteeBase{
			UID:      "committee-123",
			Name:     "Test Committee",
			Category: "Technical",
		},
	}
	mockRepo.AddCommittee(committee)

	// Create a member with an invalid committee UID to trigger an error
	member := &model.CommitteeMember{
		CommitteeMemberBase: model.CommitteeMemberBase{
			CommitteeUID: "nonexistent-committee",
			Email:        "test@example.com",
			Username:     "testuser",
			Organization: model.CommitteeMemberOrganization{
				Name: "Test Org",
			},
		},
	}

	ctx := context.Background()
	result, err := orchestrator.CreateMember(ctx, member, false, false)

	// Should fail because committee doesn't exist
	require.Error(t, err)
	assert.Contains(t, err.Error(), "committee not found")
	assert.Nil(t, result)
}

func TestCommitteeWriterOrchestrator_CreateMember_SettingsNotFound(t *testing.T) {
	orchestrator, mockRepo, _ := setupMemberWriterTest()

	// Setup committee without settings
	committee := &model.Committee{
		CommitteeBase: model.CommitteeBase{
			UID:      "committee-no-settings",
			Name:     "Committee Without Settings",
			Category: "Technical",
		},
		// No settings
	}
	mockRepo.AddCommittee(committee)

	member := &model.CommitteeMember{
		CommitteeMemberBase: model.CommitteeMemberBase{
			CommitteeUID: "committee-no-settings",
			Email:        "test@example.com",
			Username:     "testuser",
			FirstName:    "First",
			LastName:     "Last",
			Organization: model.CommitteeMemberOrganization{
				Name: "Test Org",
			},
		},
	}

	ctx := context.Background()
	result, err := orchestrator.CreateMember(ctx, member, false, false)

	// Should succeed with default settings
	require.NoError(t, err)
	require.NotNil(t, result)
}

func TestCommitteeWriterOrchestrator_DeleteMember_CompleteFlow(t *testing.T) {
	orchestrator, mockRepo, memberWriter := setupMemberWriterTest()

	// Setup a complete member with all data
	member := &model.CommitteeMember{
		CommitteeMemberBase: model.CommitteeMemberBase{
			UID:          "member-complete",
			CommitteeUID: "committee-123",
			Email:        "complete@example.com",
			Username:     "completeuser",
			FirstName:    "Complete",
			LastName:     "User",
			Organization: model.CommitteeMemberOrganization{
				Name: "Complete Org",
			},
			CreatedAt: time.Now(),
			UpdatedAt: time.Now(),
		},
	}

	// Add member to storage
	memberWriter.members["member-complete"] = member
	mockRepo.AddCommitteeMember("committee-123", member)

	ctx := context.Background()
	err := orchestrator.DeleteMember(ctx, "committee-123", "member-complete", 1, false, false)

	// Should succeed
	require.NoError(t, err)

	// Verify member was deleted
	_, exists := memberWriter.members["member-complete"]
	assert.False(t, exists, "Member should have been deleted from storage")
}

// TestCommitteeWriterOrchestrator_DeleteMember_MessagePublishingFailure verifies that DeleteMember
// still returns a member_remove publication error even though the member record and its
// secondary indices are already deleted. This asymmetry with create/update (which log and
// swallow publish errors) is deliberate: a lost member_remove leaves a removed member holding
// committee access, so deletion failures must stay loud rather than best-effort.
func TestCommitteeWriterOrchestrator_DeleteMember_MessagePublishingFailure(t *testing.T) {
	mockRepo := mock.NewMockRepository()
	memberWriter := NewTestMockCommitteeMemberWriter(mockRepo)
	orchestrator := &committeeWriterOrchestrator{
		committeeReader:    mock.NewMockCommitteeReader(mockRepo),
		committeeWriter:    memberWriter,
		committeePublisher: &failingRemovePublisher{spyCommitteePublisher: &spyCommitteePublisher{}},
		projectRetriever:   mock.NewMockProjectRetriever(mockRepo),
	}

	member := &model.CommitteeMember{
		CommitteeMemberBase: model.CommitteeMemberBase{
			UID:          "member-msg-fail",
			CommitteeUID: "committee-123",
			Email:        "msgfail@example.com",
			Username:     "msgfailuser",
		},
	}

	memberWriter.members["member-msg-fail"] = member
	mockRepo.AddCommitteeMember("committee-123", member)

	ctx := context.Background()
	err := orchestrator.DeleteMember(ctx, "committee-123", "member-msg-fail", 1, false, false)

	require.Error(t, err, "a member_remove publish failure must still be returned after the record is deleted")

	_, stillExists := memberWriter.members["member-msg-fail"]
	assert.False(t, stillExists, "the member record must already be deleted despite the returned publish error")
}

func TestCommitteeWriterOrchestrator_UpdateMember_Success(t *testing.T) {
	orchestrator, mockRepo, memberWriter := setupMemberWriterTest()
	orchestrator.userReader = &writerTestUserReader{usernames: map[string]string{"new@example.com": "newuser"}}

	// Setup committee with settings
	committee := &model.Committee{
		CommitteeBase: model.CommitteeBase{
			UID:      "committee-123",
			Name:     "Test Committee",
			Category: "Technical",
		},
		CommitteeSettings: &model.CommitteeSettings{
			BusinessEmailRequired: false,
		},
	}
	mockRepo.AddCommittee(committee)

	// Setup existing member
	existingMember := &model.CommitteeMember{
		CommitteeMemberBase: model.CommitteeMemberBase{
			UID:          "member-123",
			CommitteeUID: "committee-123",
			Email:        "old@example.com",
			Username:     "olduser",
			FirstName:    "Old",
			LastName:     "User",
			Organization: model.CommitteeMemberOrganization{
				Name: "Old Org",
			},
			CreatedAt: time.Now().Add(-time.Hour),
			UpdatedAt: time.Now().Add(-time.Hour),
		},
	}

	// Add member to mock repository (this is what the orchestrator will read from)
	mockRepo.AddCommitteeMember("committee-123", existingMember)

	// Also add to the member writer for storage operations
	memberWriter.members["member-123"] = existingMember
	memberWriter.customRevisions["member-123"] = 1

	// Create updated member with changes; caller supplies a plain LFID which must be overridden.
	updatedMember := &model.CommitteeMember{
		CommitteeMemberBase: model.CommitteeMemberBase{
			UID:          "member-123",
			CommitteeUID: "committee-123",
			Email:        "new@example.com", // Email changed
			Username:     "plain-lfid",      // caller-supplied; must be overridden by email lookup
			FirstName:    "New",
			LastName:     "User",
			Organization: model.CommitteeMemberOrganization{
				Name: "New Org", // Organization changed
			},
		},
	}

	ctx := context.Background()
	result, err := orchestrator.UpdateMember(ctx, updatedMember, 1, false, false)

	// Should succeed
	require.NoError(t, err)
	require.NotNil(t, result)

	// Verify the member was updated and the username was resolved from email.
	assert.Equal(t, "member-123", result.UID)
	assert.Equal(t, "new@example.com", result.Email)
	assert.Equal(t, "newuser", result.Username)
	assert.Equal(t, "New Org", result.Organization.Name)

	// Verify timestamps were preserved/updated correctly
	assert.Equal(t, existingMember.CreatedAt, result.CreatedAt)      // CreatedAt should be preserved
	assert.True(t, result.UpdatedAt.After(existingMember.UpdatedAt)) // UpdatedAt should be newer
}

func TestCommitteeWriterOrchestrator_UpdateMember_RevisionMismatch(t *testing.T) {
	orchestrator, mockRepo, memberWriter := setupMemberWriterTest()

	// Setup committee
	committee := &model.Committee{
		CommitteeBase: model.CommitteeBase{
			UID:      "committee-123",
			Name:     "Test Committee",
			Category: "Technical",
		},
	}
	mockRepo.AddCommittee(committee)

	// Setup existing member
	existingMember := &model.CommitteeMember{
		CommitteeMemberBase: model.CommitteeMemberBase{
			UID:          "member-123",
			CommitteeUID: "committee-123",
			Email:        "test@example.com",
			Username:     "testuser",
		},
	}
	memberWriter.members["member-123"] = existingMember
	memberWriter.customRevisions["member-123"] = 5 // Current revision is 5

	updatedMember := &model.CommitteeMember{
		CommitteeMemberBase: model.CommitteeMemberBase{
			UID:          "member-123",
			CommitteeUID: "committee-123",
			Email:        "updated@example.com",
		},
	}

	ctx := context.Background()
	result, err := orchestrator.UpdateMember(ctx, updatedMember, 3, false, false) // Using old revision 3

	// Should fail with conflict error
	require.Error(t, err)
	assert.Contains(t, err.Error(), "modified by another process")
	assert.Nil(t, result)
}

func TestCommitteeWriterOrchestrator_UpdateMember_MemberNotFound(t *testing.T) {
	orchestrator, _, _ := setupMemberWriterTest()

	updatedMember := &model.CommitteeMember{
		CommitteeMemberBase: model.CommitteeMemberBase{
			UID:          "nonexistent-member",
			CommitteeUID: "committee-123",
			Email:        "test@example.com",
		},
	}

	ctx := context.Background()
	result, err := orchestrator.UpdateMember(ctx, updatedMember, 1, false, false)

	// Should fail with not found error
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not found")
	assert.Nil(t, result)
}

func TestCommitteeWriterOrchestrator_UpdateMember_CommitteeNotFound(t *testing.T) {
	orchestrator, mockRepo, memberWriter := setupMemberWriterTest()

	// Setup existing member belonging to a valid committee
	existingMember := &model.CommitteeMember{
		CommitteeMemberBase: model.CommitteeMemberBase{
			UID:          "member-123",
			CommitteeUID: "committee-123",
			Email:        "test@example.com",
		},
	}
	// Add member to mock repository (this is what the orchestrator will read from)
	mockRepo.AddCommitteeMember("committee-123", existingMember)
	// Also add to the member writer for storage operations
	memberWriter.members["member-123"] = existingMember
	memberWriter.customRevisions["member-123"] = 1

	// Try to update member to belong to a nonexistent committee
	updatedMember := &model.CommitteeMember{
		CommitteeMemberBase: model.CommitteeMemberBase{
			UID:          "member-123",
			CommitteeUID: "nonexistent-committee",
			Email:        "updated@example.com",
		},
	}

	ctx := context.Background()
	result, err := orchestrator.UpdateMember(ctx, updatedMember, 1, false, false)

	// Should fail because member belongs to different committee
	require.Error(t, err)
	assert.Contains(t, err.Error(), "committee member does not belong to the requested committee")
	assert.Nil(t, result)
}

func TestCommitteeWriterOrchestrator_UpdateMember_EmailChangeWithCorporateValidation(t *testing.T) {
	orchestrator, mockRepo, memberWriter := setupMemberWriterTest()

	// Setup committee with business email required
	committee := &model.Committee{
		CommitteeBase: model.CommitteeBase{
			UID:      "committee-123",
			Name:     "Test Committee",
			Category: "Technical",
		},
		CommitteeSettings: &model.CommitteeSettings{
			BusinessEmailRequired: true, // Corporate email validation required
		},
	}
	mockRepo.AddCommittee(committee)

	// Setup existing member
	existingMember := &model.CommitteeMember{
		CommitteeMemberBase: model.CommitteeMemberBase{
			UID:          "member-123",
			CommitteeUID: "committee-123",
			Email:        "old@example.com",
			Username:     "testuser",
			Organization: model.CommitteeMemberOrganization{
				Name:    "Test Org",
				Website: "https://testorg.com",
			},
		},
	}
	memberWriter.members["member-123"] = existingMember
	memberWriter.customRevisions["member-123"] = 1
	mockRepo.AddCommitteeMember("committee-123", existingMember)

	// Create updated member with new email
	updatedMember := &model.CommitteeMember{
		CommitteeMemberBase: model.CommitteeMemberBase{
			UID:          "member-123",
			CommitteeUID: "committee-123",
			Email:        "new@corporate.com", // Email changed
			Username:     "testuser",
			Organization: model.CommitteeMemberOrganization{
				Name:    "Test Org",
				Website: "https://testorg.com",
			},
		},
	}

	ctx := context.Background()
	result, err := orchestrator.UpdateMember(ctx, updatedMember, 1, false, false)

	// Should succeed (corporate validation is mocked to always pass)
	require.NoError(t, err)
	require.NotNil(t, result)
	assert.Equal(t, "new@corporate.com", result.Email)
}

func TestCommitteeWriterOrchestrator_UpdateMember_EmailAlreadyExists(t *testing.T) {
	orchestrator, mockRepo, memberWriter := setupMemberWriterTest()

	// Setup committee
	committee := &model.Committee{
		CommitteeBase: model.CommitteeBase{
			UID:      "committee-123",
			Name:     "Test Committee",
			Category: "Technical",
		},
	}
	mockRepo.AddCommittee(committee)

	// Setup existing member 1
	existingMember1 := &model.CommitteeMember{
		CommitteeMemberBase: model.CommitteeMemberBase{
			UID:          "member-123",
			CommitteeUID: "committee-123",
			Email:        "member1@example.com",
		},
	}
	memberWriter.members["member-123"] = existingMember1
	memberWriter.customRevisions["member-123"] = 1

	// Setup existing member 2 with different email
	existingMember2 := &model.CommitteeMember{
		CommitteeMemberBase: model.CommitteeMemberBase{
			UID:          "member-456",
			CommitteeUID: "committee-123",
			Email:        "member2@example.com",
		},
	}
	memberWriter.members["member-456"] = existingMember2
	memberWriter.customRevisions["member-456"] = 1

	// Try to update member 1 to use member 2's email
	updatedMember := &model.CommitteeMember{
		CommitteeMemberBase: model.CommitteeMemberBase{
			UID:          "member-123",
			CommitteeUID: "committee-123",
			Email:        "member2@example.com", // Email already used by member-456
		},
	}

	ctx := context.Background()
	result, err := orchestrator.UpdateMember(ctx, updatedMember, 1, false, false)

	// Should fail with conflict error
	require.Error(t, err)
	assert.Contains(t, err.Error(), "already exists")
	assert.Nil(t, result)
}

func TestCommitteeWriterOrchestrator_CreateMember_UsernameResolution(t *testing.T) {
	addCommittee := func(mockRepo *mock.MockRepository) {
		mockRepo.AddCommittee(&model.Committee{
			CommitteeBase: model.CommitteeBase{UID: "c-1", Name: "C", Category: "TC"},
			CommitteeSettings: &model.CommitteeSettings{
				UID: "c-1", BusinessEmailRequired: false,
			},
		})
	}

	t.Run("plain LFID overridden by username from email lookup", func(t *testing.T) {
		orchestrator, mockRepo, _ := setupMemberWriterTest()
		orchestrator.userReader = &writerTestUserReader{usernames: map[string]string{"first.last@example.com": "first-last"}}
		addCommittee(mockRepo)

		result, err := orchestrator.CreateMember(context.Background(), &model.CommitteeMember{
			CommitteeMemberBase: model.CommitteeMemberBase{
				CommitteeUID: "c-1",
				Email:        "first.last@example.com",
				Username:     "plain-lfid",
				FirstName:    "First",
				LastName:     "Last",
				Organization: model.CommitteeMemberOrganization{Name: "Org"},
			},
		}, false, false)

		require.NoError(t, err)
		assert.Equal(t, "first-last", result.Username)
	})

	t.Run("username cleared when email present but lookup fails", func(t *testing.T) {
		orchestrator, mockRepo, _ := setupMemberWriterTest()
		orchestrator.userReader = &writerTestUserReader{err: errs.NewServiceUnavailable("auth service down")}
		addCommittee(mockRepo)

		result, err := orchestrator.CreateMember(context.Background(), &model.CommitteeMember{
			CommitteeMemberBase: model.CommitteeMemberBase{
				CommitteeUID: "c-1",
				Email:        "first.last@example.com",
				Username:     "plain-lfid",
				FirstName:    "First",
				LastName:     "Last",
				Organization: model.CommitteeMemberOrganization{Name: "Org"},
			},
		}, false, false)

		require.NoError(t, err)
		assert.Empty(t, result.Username)
	})

	t.Run("skip enrichment persists caller-supplied username without email lookup", func(t *testing.T) {
		orchestrator, mockRepo, _ := setupMemberWriterTest()
		orchestrator.userReader = &writerTestUserReader{usernames: map[string]string{"first.last@example.com": "other-lfid"}}
		addCommittee(mockRepo)

		result, err := orchestrator.CreateMember(context.Background(), &model.CommitteeMember{
			CommitteeMemberBase: model.CommitteeMemberBase{
				CommitteeUID: "c-1",
				Email:        "first.last@example.com",
				Username:     "sync-lfid",
				FirstName:    "First",
				LastName:     "Last",
				Organization: model.CommitteeMemberOrganization{Name: "Org"},
			},
		}, false, true)

		require.NoError(t, err)
		assert.Equal(t, "sync-lfid", result.Username)
	})
}

func TestCommitteeWriterOrchestrator_CreateMember_IdentityReuse(t *testing.T) {
	const email = "first.last@example.com"
	found := model.NewIdentityLookup(email, "first-last", nil)
	absent := model.NewIdentityLookup(email, "", errs.NewNotFound("user not found"))
	unresolved := model.NewIdentityLookup(email, "", errs.NewServiceUnavailable("auth service down"))

	tests := []struct {
		name           string
		userReader     *writerTestUserReader // nil leaves the orchestrator without a user reader
		lookup         *model.IdentityLookup
		username       string
		skipEnrichment bool
		wantCalls      int
		wantUsername   string
		wantStatus     model.IdentityLookupStatus
		wantAbsentFlag bool
	}{
		{
			name:         "found lookup for the email is reused without a call",
			userReader:   &writerTestUserReader{usernames: map[string]string{email: "first-last-live"}},
			lookup:       found,
			wantCalls:    0,
			wantUsername: "first-last",
			wantStatus:   model.IdentityLookupFound,
		},
		{
			name:           "absent lookup for the email is reused without a call",
			userReader:     &writerTestUserReader{usernames: map[string]string{email: "first-last-live"}},
			lookup:         absent,
			wantCalls:      0,
			wantUsername:   "",
			wantStatus:     model.IdentityLookupAbsent,
			wantAbsentFlag: true,
		},
		{
			name:         "unresolved lookup is retried",
			userReader:   &writerTestUserReader{usernames: map[string]string{email: "first-last"}},
			lookup:       unresolved,
			wantCalls:    1,
			wantUsername: "first-last",
			wantStatus:   model.IdentityLookupFound,
		},
		{
			name:         "unresolved lookup whose retry fails stays unresolved",
			userReader:   &writerTestUserReader{err: errs.NewServiceUnavailable("auth service down")},
			lookup:       unresolved,
			wantCalls:    1,
			wantUsername: "",
			wantStatus:   model.IdentityLookupUnresolved,
		},
		{
			name:         "found lookup for a different email is not reused",
			userReader:   &writerTestUserReader{usernames: map[string]string{email: "first-last"}},
			lookup:       model.NewIdentityLookup("other.last@example.com", "other-last", nil),
			wantCalls:    1,
			wantUsername: "first-last",
			wantStatus:   model.IdentityLookupFound,
		},
		{
			name:         "caller-supplied username without a lookup is overwritten",
			userReader:   &writerTestUserReader{usernames: map[string]string{email: "first-last"}},
			username:     "first-last-forged",
			wantCalls:    1,
			wantUsername: "first-last",
			wantStatus:   model.IdentityLookupFound,
		},
		{
			name:           "caller-supplied username with an absent lookup is cleared",
			userReader:     &writerTestUserReader{usernames: map[string]string{email: "first-last"}},
			lookup:         absent,
			username:       "first-last-forged",
			wantCalls:      0,
			wantUsername:   "",
			wantStatus:     model.IdentityLookupAbsent,
			wantAbsentFlag: true,
		},
		{
			name:           "skip enrichment keeps the caller username without a call",
			userReader:     &writerTestUserReader{usernames: map[string]string{email: "first-last"}},
			username:       "first-last-sync",
			skipEnrichment: true,
			wantCalls:      0,
			wantUsername:   "first-last-sync",
			wantStatus:     model.IdentityLookupUnresolved,
		},
		{
			name:         "nil user reader is unresolved, never absent",
			wantUsername: "",
			wantStatus:   model.IdentityLookupUnresolved,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			orchestrator, mockRepo, _ := setupMemberWriterTest()
			if tt.userReader != nil {
				orchestrator.userReader = tt.userReader
			}
			publisher := &mock.MockCommitteePublisher{}
			orchestrator.committeePublisher = publisher
			mockRepo.AddCommittee(&model.Committee{
				CommitteeBase:     model.CommitteeBase{UID: "c-1", Name: "C", Category: "TC"},
				CommitteeSettings: &model.CommitteeSettings{UID: "c-1"},
			})

			var lookup *model.IdentityLookup
			if tt.lookup != nil {
				copied := *tt.lookup
				lookup = &copied
			}
			result, err := orchestrator.CreateMember(context.Background(), &model.CommitteeMember{
				CommitteeMemberBase: model.CommitteeMemberBase{
					CommitteeUID: "c-1",
					Email:        email,
					Username:     tt.username,
					FirstName:    "First",
					LastName:     "Last",
					Organization: model.CommitteeMemberOrganization{Name: "Org"},
				},
				IdentityLookup: lookup,
			}, false, tt.skipEnrichment)
			require.NoError(t, err)

			if tt.userReader != nil {
				assert.Equal(t, tt.wantCalls, tt.userReader.calls, "UsernameByEmail calls")
			}
			assert.Equal(t, tt.wantUsername, result.Username)
			if tt.skipEnrichment {
				assert.Nil(t, result.IdentityLookup, "skip enrichment must not record a lookup")
			} else {
				require.NotNil(t, result.IdentityLookup)
				assert.Equal(t, tt.wantStatus, result.IdentityLookup.Status)
			}

			committeeEvent, ok := publisher.LastEvent.(*model.CommitteeEvent)
			require.True(t, ok, "LastEvent must be *model.CommitteeEvent")
			createdData, ok := committeeEvent.Data.(*model.CommitteeMemberCreatedEventData)
			require.True(t, ok, "event Data must be *model.CommitteeMemberCreatedEventData")
			assert.Equal(t, tt.wantAbsentFlag, createdData.RecipientAccountAbsent, "recipient_account_absent")
		})
	}
}

func TestCommitteeWriterOrchestrator_UpdateMember_UsernameResolution(t *testing.T) {
	const (
		committeeUID = "c-1391-update-identity"
		memberUID    = "m-1391-update-identity"
		storedEmail  = "first.last@example.com"
		changedEmail = "first.last2@example.com"
	)
	authDown := errs.NewServiceUnavailable("auth service down")
	found := func(email, username string) *model.IdentityLookup {
		return model.NewIdentityLookup(email, username, nil)
	}
	absent := func(email string) *model.IdentityLookup {
		return model.NewIdentityLookup(email, "", errs.NewNotFound("user not found"))
	}
	unresolved := func(email string) *model.IdentityLookup {
		return model.NewIdentityLookup(email, "", authDown)
	}

	tests := []struct {
		name              string
		storedUsername    string
		email             string
		submittedUsername string
		lookup            *model.IdentityLookup
		userReader        *writerTestUserReader // nil leaves the orchestrator without a user reader
		skipEnrichment    bool
		wantCalls         int
		wantUsername      string
		wantStatus        model.IdentityLookupStatus
		wantPut           []string
		wantRemove        []string
	}{
		{
			name:           "found lookup for the unchanged email is reused without a call",
			storedUsername: "first-last",
			email:          storedEmail,
			lookup:         found(storedEmail, "first-last"),
			userReader:     &writerTestUserReader{usernames: map[string]string{storedEmail: "first-last-live"}},
			wantCalls:      0,
			wantUsername:   "first-last",
			wantStatus:     model.IdentityLookupFound,
			wantPut:        []string{"first-last"},
		},
		{
			name:           "found lookup for a changed email is reused and replaces the old identity",
			storedUsername: "first-last",
			email:          changedEmail,
			lookup:         found(changedEmail, "first-last2"),
			userReader:     &writerTestUserReader{usernames: map[string]string{changedEmail: "first-last-live"}},
			wantCalls:      0,
			wantUsername:   "first-last2",
			wantStatus:     model.IdentityLookupFound,
			wantPut:        []string{"first-last2"},
			wantRemove:     []string{"first-last"},
		},
		{
			name:           "found lookup matches case- and whitespace-insensitively",
			storedUsername: "first-last",
			email:          "First.Last@Example.com",
			lookup:         found(" first.last@example.com ", "first-last"),
			userReader:     &writerTestUserReader{usernames: map[string]string{"First.Last@Example.com": "first-last-live"}},
			wantCalls:      0,
			wantUsername:   "first-last",
			wantStatus:     model.IdentityLookupFound,
			wantPut:        []string{"first-last"},
		},
		{
			name:           "absent lookup for the unchanged email keeps the stored username without a call",
			storedUsername: "first-last",
			email:          storedEmail,
			lookup:         absent(storedEmail),
			userReader:     &writerTestUserReader{usernames: map[string]string{storedEmail: "first-last-live"}},
			wantCalls:      0,
			wantUsername:   "first-last",
			wantStatus:     model.IdentityLookupAbsent,
			wantPut:        []string{"first-last"},
		},
		{
			name:              "absent lookup keeps an email-only member email-only and ignores a forged username",
			storedUsername:    "",
			email:             storedEmail,
			submittedUsername: "first-last-forged",
			lookup:            absent(storedEmail),
			userReader:        &writerTestUserReader{usernames: map[string]string{storedEmail: "first-last-live"}},
			wantCalls:         0,
			wantUsername:      "",
			wantStatus:        model.IdentityLookupAbsent,
		},
		{
			name:           "absent lookup for a changed email clears the username without a call",
			storedUsername: "first-last",
			email:          changedEmail,
			lookup:         absent(changedEmail),
			userReader:     &writerTestUserReader{usernames: map[string]string{changedEmail: "first-last-live"}},
			wantCalls:      0,
			wantUsername:   "",
			wantStatus:     model.IdentityLookupAbsent,
			wantRemove:     []string{"first-last"},
		},
		{
			name:           "unresolved lookup is retried and its result used",
			storedUsername: "first-last",
			email:          changedEmail,
			lookup:         unresolved(changedEmail),
			userReader:     &writerTestUserReader{usernames: map[string]string{changedEmail: "first-last2"}},
			wantCalls:      1,
			wantUsername:   "first-last2",
			wantStatus:     model.IdentityLookupFound,
			wantPut:        []string{"first-last2"},
			wantRemove:     []string{"first-last"},
		},
		{
			name:           "failed retry for the unchanged email keeps the stored username",
			storedUsername: "first-last",
			email:          storedEmail,
			lookup:         unresolved(storedEmail),
			userReader:     &writerTestUserReader{err: authDown},
			wantCalls:      1,
			wantUsername:   "first-last",
			wantStatus:     model.IdentityLookupUnresolved,
			wantPut:        []string{"first-last"},
		},
		{
			name:           "failed retry for a changed email clears the username",
			storedUsername: "first-last",
			email:          changedEmail,
			lookup:         unresolved(changedEmail),
			userReader:     &writerTestUserReader{err: authDown},
			wantCalls:      1,
			wantUsername:   "",
			wantStatus:     model.IdentityLookupUnresolved,
			wantRemove:     []string{"first-last"},
		},
		{
			name:           "lookup for a different email is not reused",
			storedUsername: "first-last",
			email:          changedEmail,
			lookup:         found("other.last@example.com", "other-last"),
			userReader:     &writerTestUserReader{usernames: map[string]string{changedEmail: "first-last2"}},
			wantCalls:      1,
			wantUsername:   "first-last2",
			wantStatus:     model.IdentityLookupFound,
			wantPut:        []string{"first-last2"},
			wantRemove:     []string{"first-last"},
		},
		{
			name:              "caller-supplied username without a lookup is overridden",
			storedUsername:    "first-last",
			email:             changedEmail,
			submittedUsername: "first-last-forged",
			userReader:        &writerTestUserReader{usernames: map[string]string{changedEmail: "first-last2"}},
			wantCalls:         1,
			wantUsername:      "first-last2",
			wantStatus:        model.IdentityLookupFound,
			wantPut:           []string{"first-last2"},
			wantRemove:        []string{"first-last"},
		},
		{
			name:              "empty lookup result for a changed email clears the username",
			storedUsername:    "first-last",
			email:             changedEmail,
			submittedUsername: "first-last-forged",
			userReader:        &writerTestUserReader{usernames: map[string]string{}},
			wantCalls:         1,
			wantUsername:      "",
			wantStatus:        model.IdentityLookupAbsent,
			wantRemove:        []string{"first-last"},
		},
		{
			name:           "nil user reader is unresolved and keeps the stored username",
			storedUsername: "first-last",
			email:          storedEmail,
			wantUsername:   "first-last",
			wantStatus:     model.IdentityLookupUnresolved,
			wantPut:        []string{"first-last"},
		},
		{
			name:              "skip enrichment persists the caller-supplied username without a call",
			storedUsername:    "first-last",
			email:             changedEmail,
			submittedUsername: "first-last-accepted",
			userReader:        &writerTestUserReader{err: authDown},
			skipEnrichment:    true,
			wantCalls:         0,
			wantUsername:      "first-last-accepted",
			wantPut:           []string{"first-last-accepted"},
			wantRemove:        []string{"first-last"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			orchestrator, mockRepo, memberWriter := setupMemberWriterTest()
			orchestrator.userReader = nil
			if tt.userReader != nil {
				orchestrator.userReader = tt.userReader
			}
			publisher := &spyCommitteePublisher{}
			orchestrator.committeePublisher = publisher
			addUpdateIdentityFixture(t, mockRepo, memberWriter, committeeUID, memberUID, storedEmail, tt.storedUsername)

			var lookup *model.IdentityLookup
			if tt.lookup != nil {
				copied := *tt.lookup
				lookup = &copied
			}
			result, err := orchestrator.UpdateMember(context.Background(), &model.CommitteeMember{
				CommitteeMemberBase: model.CommitteeMemberBase{
					UID: memberUID, CommitteeUID: committeeUID, Email: tt.email,
					Username: tt.submittedUsername, FirstName: "First", LastName: "Last",
					Organization: model.CommitteeMemberOrganization{Name: "Org"},
				},
				IdentityLookup: lookup,
			}, 1, false, tt.skipEnrichment)
			require.NoError(t, err)

			if tt.userReader != nil {
				assert.Equal(t, tt.wantCalls, tt.userReader.calls, "UsernameByEmail calls")
			}
			assert.Equal(t, tt.wantUsername, result.Username)
			assert.Equal(t, tt.wantUsername, memberWriter.members[memberUID].Username, "stored username")
			assert.Equal(t, "First", memberWriter.members[memberUID].FirstName, "unrelated fields round-trip")
			if tt.skipEnrichment {
				assert.Nil(t, result.IdentityLookup, "skip enrichment must not record a lookup")
			} else {
				require.NotNil(t, result.IdentityLookup)
				assert.Equal(t, tt.wantStatus, result.IdentityLookup.Status)
			}
			assert.Equal(t, tt.wantPut, memberAccessUsernames(t, publisher.capturedMemberPutMsgs), "member_put usernames")
			assert.Equal(t, tt.wantRemove, memberAccessUsernames(t, publisher.capturedMemberRemoveMsgs), "member_remove usernames")
		})
	}

	t.Run("empty email is rejected before any account lookup", func(t *testing.T) {
		orchestrator, mockRepo, memberWriter := setupMemberWriterTest()
		userReader := &writerTestUserReader{usernames: map[string]string{storedEmail: "first-last"}}
		orchestrator.userReader = userReader
		addUpdateIdentityFixture(t, mockRepo, memberWriter, committeeUID, memberUID, storedEmail, "first-last")

		_, err := orchestrator.UpdateMember(context.Background(), &model.CommitteeMember{
			CommitteeMemberBase: model.CommitteeMemberBase{
				UID: memberUID, CommitteeUID: committeeUID, Email: "",
				Username: "first-last-forged", FirstName: "First", LastName: "Last",
				Organization: model.CommitteeMemberOrganization{Name: "Org"},
			},
		}, 1, false, false)

		var validationErr errs.Validation
		require.ErrorAs(t, err, &validationErr)
		assert.Zero(t, userReader.calls, "UsernameByEmail calls")
		assert.Equal(t, "first-last", memberWriter.members[memberUID].Username, "stored member unchanged")
	})
}

// addUpdateIdentityFixture seeds a committee and an existing member for update identity tests
// and removes both from the shared mock repository when the test ends.
func addUpdateIdentityFixture(t *testing.T, mockRepo *mock.MockRepository, memberWriter *TestMockCommitteeMemberWriter, committeeUID, memberUID, email, username string) {
	t.Helper()
	mockRepo.AddCommittee(&model.Committee{
		CommitteeBase:     model.CommitteeBase{UID: committeeUID, Name: "C 1391", Category: "TC"},
		CommitteeSettings: &model.CommitteeSettings{UID: committeeUID},
	})
	existing := &model.CommitteeMember{
		CommitteeMemberBase: model.CommitteeMemberBase{
			UID: memberUID, CommitteeUID: committeeUID, Email: email,
			Username: username, FirstName: "First", LastName: "Last",
			Organization: model.CommitteeMemberOrganization{Name: "Org"},
			CreatedAt:    time.Now().Add(-time.Hour), UpdatedAt: time.Now().Add(-time.Hour),
		},
	}
	mockRepo.AddCommitteeMember(committeeUID, existing)
	// Store a distinct snapshot so the writer's copy never aliases the repository's existing member.
	stored := *existing
	memberWriter.members[memberUID] = &stored
	memberWriter.customRevisions[memberUID] = 1
	t.Cleanup(func() {
		repoWriter := mock.NewMockCommitteeWriter(mockRepo)
		require.NoError(t, repoWriter.DeleteMember(context.Background(), memberUID, 1))
		require.NoError(t, repoWriter.Delete(context.Background(), committeeUID, 1))
	})
}

// memberAccessUsernames returns the usernames carried by captured member_put/member_remove messages.
func memberAccessUsernames(t *testing.T, msgs []any) []string {
	t.Helper()
	var usernames []string
	for _, msg := range msgs {
		fgaMsg, ok := msg.(fgatypes.GenericFGAMessage)
		require.True(t, ok, "access message should be a GenericFGAMessage")
		memberData, ok := fgaMsg.Data.(fgatypes.GenericMemberData)
		require.True(t, ok, "FGA message Data should be GenericMemberData")
		assert.Equal(t, "c-1391-update-identity", memberData.UID, "access message must reference the committee UID")
		usernames = append(usernames, memberData.Username)
	}
	return usernames
}

// TestPublishMemberMessages_ClearedUsername_RevokesOldFGATuple verifies that when a member's
// username is cleared (e.g. via the user-deleted scrub), the old FGA tuple is revoked so the
// deleted identity no longer holds the member relation on the committee.
func TestPublishMemberMessages_ClearedUsername_RevokesOldFGATuple(t *testing.T) {
	mockRepo := mock.NewMockRepository()
	spy := &spyCommitteePublisher{}
	orchestrator := &committeeWriterOrchestrator{
		committeeReader:    mock.NewMockCommitteeReader(mockRepo),
		committeeWriter:    NewTestMockCommitteeMemberWriter(mockRepo),
		committeePublisher: spy,
		projectRetriever:   mock.NewMockProjectRetriever(mockRepo),
	}

	oldMember := &model.CommitteeMember{
		CommitteeMemberBase: model.CommitteeMemberBase{
			UID: "m-scrubbed", CommitteeUID: "c-1",
			Email: "user@example.com", Username: "scrubbed_user",
			FirstName: "Scrubbed", LastName: "User",
		},
	}
	updatedMember := &model.CommitteeMember{
		CommitteeMemberBase: model.CommitteeMemberBase{
			UID: "m-scrubbed", CommitteeUID: "c-1",
			Email: "user@example.com", Username: "",
			FirstName: "Scrubbed", LastName: "User",
		},
	}

	err := orchestrator.publishMemberMessages(context.Background(), model.ActionUpdated, &model.CommitteeMemberMessageData{
		Member:    updatedMember,
		OldMember: oldMember,
	}, false)
	require.NoError(t, err)

	// Exactly one FGA call: revoke the old tuple for the cleared username, and no grant.
	require.Len(t, spy.capturedMemberRemoveMsgs, 1, "expected exactly one member_remove publish when username is cleared")
	assert.Empty(t, spy.capturedMemberPutMsgs, "clearing a username must not publish member_put")

	// The removal must carry the old identity, not the empty one.
	fgaMsg, ok := spy.capturedMemberRemoveMsgs[0].(fgatypes.GenericFGAMessage)
	require.True(t, ok, "access message should be a GenericFGAMessage")
	memberData, ok := fgaMsg.Data.(fgatypes.GenericMemberData)
	require.True(t, ok, "FGA message Data should be GenericMemberData")
	assert.Equal(t, "scrubbed_user", memberData.Username, "FGA removal must reference the old username")
	assert.Equal(t, "c-1", memberData.UID, "FGA removal must reference the correct committee UID")
}

// TestPublishMemberMessages_ChangedUsername_RevokesOldBeforeGrantingNew verifies that when a
// member's username changes, the old identity is revoked via member_remove before the new
// identity is granted via member_put, and that a revoke failure prevents the put.
func TestPublishMemberMessages_ChangedUsername_RevokesOldBeforeGrantingNew(t *testing.T) {
	mockRepo := mock.NewMockRepository()
	spy := &spyCommitteePublisher{}
	orchestrator := &committeeWriterOrchestrator{
		committeeReader:    mock.NewMockCommitteeReader(mockRepo),
		committeeWriter:    NewTestMockCommitteeMemberWriter(mockRepo),
		committeePublisher: spy,
		projectRetriever:   mock.NewMockProjectRetriever(mockRepo),
	}

	oldMember := &model.CommitteeMember{
		CommitteeMemberBase: model.CommitteeMemberBase{
			UID: "m-renamed", CommitteeUID: "c-1",
			Email: "user@example.com", Username: "old_username",
			FirstName: "Renamed", LastName: "User",
		},
	}
	newMember := &model.CommitteeMember{
		CommitteeMemberBase: model.CommitteeMemberBase{
			UID: "m-renamed", CommitteeUID: "c-1",
			Email: "user@example.com", Username: "new_username",
			FirstName: "Renamed", LastName: "User",
		},
	}

	t.Run("successful revoke is followed by the put", func(t *testing.T) {
		err := orchestrator.publishMemberMessages(context.Background(), model.ActionUpdated, &model.CommitteeMemberMessageData{
			Member:    newMember,
			OldMember: oldMember,
		}, false)
		require.NoError(t, err)

		require.Len(t, spy.capturedMemberRemoveMsgs, 1, "expected one member_remove for the old identity")
		require.Len(t, spy.capturedMemberPutMsgs, 1, "expected one member_put for the new identity")

		removeMsg, ok := spy.capturedMemberRemoveMsgs[0].(fgatypes.GenericFGAMessage)
		require.True(t, ok)
		removeData, ok := removeMsg.Data.(fgatypes.GenericMemberData)
		require.True(t, ok)
		assert.Equal(t, "old_username", removeData.Username, "revoke must reference the old identity")

		putMsg, ok := spy.capturedMemberPutMsgs[0].(fgatypes.GenericFGAMessage)
		require.True(t, ok)
		putData, ok := putMsg.Data.(fgatypes.GenericMemberData)
		require.True(t, ok)
		assert.Equal(t, "new_username", putData.Username, "grant must reference the new identity")
	})

	t.Run("revoke failure prevents the put", func(t *testing.T) {
		failingSpy := &failingRemovePublisher{spyCommitteePublisher: &spyCommitteePublisher{}}
		failingOrchestrator := &committeeWriterOrchestrator{
			committeeReader:    mock.NewMockCommitteeReader(mockRepo),
			committeeWriter:    NewTestMockCommitteeMemberWriter(mockRepo),
			committeePublisher: failingSpy,
			projectRetriever:   mock.NewMockProjectRetriever(mockRepo),
		}

		err := failingOrchestrator.publishMemberMessages(context.Background(), model.ActionUpdated, &model.CommitteeMemberMessageData{
			Member:    newMember,
			OldMember: oldMember,
		}, false)
		require.Error(t, err)
		assert.Empty(t, failingSpy.capturedMemberPutMsgs, "a failed revoke must prevent the put")
	})
}

// failingRemovePublisher wraps spyCommitteePublisher and always fails MemberRemove, so tests can
// verify that a revoke failure prevents a subsequent grant.
type failingRemovePublisher struct {
	*spyCommitteePublisher
}

func (f *failingRemovePublisher) MemberRemove(ctx context.Context, msg any) error {
	_ = f.spyCommitteePublisher.MemberRemove(ctx, msg)
	return errs.NewUnexpected("member_remove publish failed", nil)
}

// TestPublishMemberMessages_SyncControlsOnlyIndexer verifies that sync=true reaches the indexer
// publication while both membership FGA publications remain asynchronous regardless of sync.
func TestPublishMemberMessages_SyncControlsOnlyIndexer(t *testing.T) {
	mockRepo := mock.NewMockRepository()
	publisher := &mock.MockCommitteePublisher{}
	orchestrator := &committeeWriterOrchestrator{
		committeeReader:    mock.NewMockCommitteeReader(mockRepo),
		committeeWriter:    NewTestMockCommitteeMemberWriter(mockRepo),
		committeePublisher: publisher,
		projectRetriever:   mock.NewMockProjectRetriever(mockRepo),
	}

	member := &model.CommitteeMember{
		CommitteeMemberBase: model.CommitteeMemberBase{
			UID: "m-sync-check", CommitteeUID: "c-1",
			Email: "user@example.com", Username: "sync_check_user",
			FirstName: "Sync", LastName: "Check",
		},
	}

	err := orchestrator.publishMemberMessages(context.Background(), model.ActionCreated, &model.CommitteeMemberMessageData{
		Member: member,
	}, true)
	require.NoError(t, err)

	require.Len(t, publisher.IndexerSyncValues, 2, "the member record and its roster record")
	assert.True(t, publisher.IndexerSyncValues[0], "indexer publication must honor sync=true")
	assert.True(t, publisher.IndexerSyncValues[1], "roster publication must honor sync=true")
	assert.Equal(t, 1, publisher.MemberPutCallCount, "member_put must publish regardless of sync")
}

// TestPublishMemberMessages_PublishesRosterRecord verifies that every member publication also
// publishes the e-mail-free roster record on its own subject, checked against roster_viewer.
func TestPublishMemberMessages_PublishesRosterRecord(t *testing.T) {
	member := &model.CommitteeMember{CommitteeMemberBase: model.CommitteeMemberBase{
		UID: "member-1", CommitteeUID: "committee-1",
		Email: "first.last@example.com", Username: "first-last",
		FirstName: "First", LastName: "Last",
		LinkedInProfile: "https://www.linkedin.com/in/first-last",
	}}

	for _, action := range []model.MessageAction{model.ActionCreated, model.ActionUpdated, model.ActionDeleted} {
		t.Run(string(action), func(t *testing.T) {
			publisher := &mock.MockCommitteePublisher{}
			orchestrator := &committeeWriterOrchestrator{committeePublisher: publisher}

			err := orchestrator.publishMemberMessages(context.Background(), action, &model.CommitteeMemberMessageData{
				Member: member, OldMember: member,
			}, false)
			require.NoError(t, err)

			var roster *model.CommitteeIndexerMessage
			for i, subject := range publisher.IndexerSubjects {
				if subject == constants.IndexCommitteeMemberRosterSubject {
					require.Nil(t, roster, "one roster message per member publication")
					roster = publisher.IndexerMessages[i].(*model.CommitteeIndexerMessage)
				}
			}
			require.NotNil(t, roster, "the roster record is published with the member record")
			assert.Contains(t, publisher.IndexerSubjects, constants.IndexCommitteeMemberSubject, "the member record is still published")
			assert.Equal(t, action, roster.Action)

			if action == model.ActionDeleted {
				assert.Equal(t, "member-1", roster.Data, "a delete carries only the member UID")
				assert.Nil(t, roster.IndexingConfig)
				return
			}
			data, ok := roster.Data.(map[string]any)
			require.True(t, ok)
			assert.NotContains(t, data, "email")
			assert.NotContains(t, data, "linkedin_profile")
			assert.Equal(t, "First", data["first_name"])
			require.NotNil(t, roster.IndexingConfig)
			assert.Equal(t, "committee:committee-1", roster.IndexingConfig.AccessCheckObject)
			assert.Equal(t, constants.RelationRosterViewer, roster.IndexingConfig.AccessCheckRelation)
			assert.NotContains(t, roster.Tags, "email:first.last@example.com")
		})
	}
}

func addMemberWriterTestCommittee(mockRepo *mock.MockRepository, uid string) {
	mockRepo.AddCommittee(&model.Committee{
		CommitteeBase:     model.CommitteeBase{UID: uid, Name: "Test Committee", Category: "Technical"},
		CommitteeSettings: &model.CommitteeSettings{UID: uid},
	})
}

// TestCreateMember_StorageFailurePublishesNothing verifies that a failed storage create is returned to
// the caller and nothing is published for a member that was not created. Storage owns the uniqueness
// lock and the lookup entries, and removes them itself when it fails.
func TestCreateMember_StorageFailurePublishesNothing(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"conflict", errs.NewConflict("member with the same email already exists in the committee")},
		{"unexpected", errs.NewUnexpected("failed to index member by email")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			orchestrator, mockRepo, memberWriter := setupMemberWriterTest()
			addMemberWriterTestCommittee(mockRepo, "committee-failure")
			publisher := &mock.MockCommitteePublisher{}
			orchestrator.committeePublisher = publisher
			memberWriter.createErr = tc.err

			result, err := orchestrator.CreateMember(context.Background(), testMember("", "committee-failure", "first.last@example.com", "", ""), false, false)

			require.Error(t, err)
			assert.ErrorIs(t, err, tc.err)
			assert.Nil(t, result)
			assert.Empty(t, memberWriter.members)
			assert.Nil(t, publisher.LastIndexerMessage)
			assert.Zero(t, publisher.MemberPutCallCount)
		})
	}
}

func testMember(uid, committeeUID, email, username, orgName string) *model.CommitteeMember {
	return &model.CommitteeMember{CommitteeMemberBase: model.CommitteeMemberBase{
		UID:          uid,
		CommitteeUID: committeeUID,
		Email:        email,
		Username:     username,
		FirstName:    "First",
		LastName:     "Last",
		Organization: model.CommitteeMemberOrganization{Name: orgName},
	}}
}

// TestRollbackCreatedMember covers the panic-recovery rollback: a member that was created earlier in
// the request is removed again, even when the request context was cancelled (a client that timed out).
// Storage removes the member's lookup entries together with the record.
func TestRollbackCreatedMember(t *testing.T) {
	t.Run("removes the member using a context that survives request cancellation", func(t *testing.T) {
		orchestrator, _, memberWriter := setupMemberWriterTest()
		orchestrator.committeeReader = memberWriter
		memberWriter.rejectCancelledCtx = true // like storage on a cancelled request context
		member := testMember("member-to-roll-back", "committee-123", "first.last@example.com", "", "")
		memberWriter.members[member.UID] = member

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		orchestrator.rollbackCreatedMember(ctx, member.UID)

		assert.True(t, memberWriter.wasDeleted(member.UID), "the rollback must run even though the request context is cancelled")
		assert.NotContains(t, memberWriter.members, member.UID)
	})

	t.Run("a member that does not exist is a no-op", func(t *testing.T) {
		orchestrator, _, memberWriter := setupMemberWriterTest()
		orchestrator.committeeReader = memberWriter

		orchestrator.rollbackCreatedMember(context.Background(), "unknown-member")

		assert.Empty(t, memberWriter.deletedKeys)
	})
}

// panickingCommitteeReader panics when the member flow reads the committee.
type panickingCommitteeReader struct{ port.CommitteeReader }

func (panickingCommitteeReader) GetBase(context.Context, string) (*model.CommitteeBase, uint64, error) {
	panic("committee read blew up: secret-detail")
}

// A panic during create used to be recovered and swallowed, so the caller got (nil, nil).
func TestCreateMember_PanicReturnsError(t *testing.T) {
	orchestrator, _, memberWriter := setupMemberWriterTest()
	orchestrator.committeeReader = panickingCommitteeReader{}

	created, err := orchestrator.CreateMember(context.Background(),
		testMember("", "committee-123", "first.last@example.com", "", ""), false, true)

	assert.Nil(t, created)
	var unexpected errs.Unexpected
	require.ErrorAs(t, err, &unexpected)
	assert.NotContains(t, err.Error(), "secret-detail")
	assert.Empty(t, memberWriter.members, "nothing was persisted, so nothing is left behind")
}
