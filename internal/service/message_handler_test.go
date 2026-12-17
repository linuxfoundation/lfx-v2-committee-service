// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/linuxfoundation/lfx-v2-committee-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-committee-service/internal/domain/port"
	"github.com/linuxfoundation/lfx-v2-committee-service/internal/infrastructure/mock"
	committeeapi "github.com/linuxfoundation/lfx-v2-committee-service/pkg/api"
	"github.com/linuxfoundation/lfx-v2-committee-service/pkg/constants"
	errs "github.com/linuxfoundation/lfx-v2-committee-service/pkg/errors"
	emailapi "github.com/linuxfoundation/lfx-v2-email-service/pkg/api"
	fgatypes "github.com/linuxfoundation/lfx-v2-fga-sync/pkg/types"
	inviteapi "github.com/linuxfoundation/lfx-v2-invite-service/pkg/api"
)

// mockTransportMessenger implements port.TransportMessenger for testing
type mockTransportMessenger struct {
	subject string
	data    []byte
	respond func([]byte) error
}

// Subject returns the mock message subject
func (m *mockTransportMessenger) Subject() string {
	return m.subject
}

// Data returns the mock message data
func (m *mockTransportMessenger) Data() []byte {
	return m.data
}

// Respond sends a response using the mock function
func (m *mockTransportMessenger) Respond(data []byte) error {
	if m.respond != nil {
		return m.respond(data)
	}
	return nil
}

// newMockTransportMessenger creates a new mock transport messenger
func newMockTransportMessenger(subject string, data []byte) *mockTransportMessenger {
	return &mockTransportMessenger{
		subject: subject,
		data:    data,
	}
}

func TestMessageHandlerOrchestratorHandleCommitteeGetAttribute(t *testing.T) {
	ctx := context.Background()
	mockRepo := mock.NewMockRepository()

	// Setup test data
	testCommitteeUID := uuid.New().String()
	testCommittee := &model.Committee{
		CommitteeBase: model.CommitteeBase{
			UID:             testCommitteeUID,
			ProjectUID:      "test-project-uid",
			ProjectName:     "Test Project",
			Name:            "Test Committee",
			Category:        "technical",
			Description:     "Test committee description",
			Website:         messageHandlerStringPtr("https://example.com"),
			EnableVoting:    true,
			SSOGroupEnabled: false,
			SSOGroupName:    "test-sso-group",
			RequiresReview:  true,
			Public:          false,
			Calendar: model.Calendar{
				Public: true,
			},
			DisplayName:      "Test Display Name",
			ParentUID:        messageHandlerStringPtr("parent-committee-uid"),
			TotalMembers:     5,
			TotalVotingRepos: 3,
			CreatedAt:        time.Now().Add(-24 * time.Hour),
			UpdatedAt:        time.Now(),
		},
		CommitteeSettings: &model.CommitteeSettings{
			UID:                   testCommitteeUID,
			BusinessEmailRequired: true,
			Writers:               []model.CommitteeUser{{Username: "writer1"}, {Username: "writer2"}},
			Auditors:              []model.CommitteeUser{{Username: "auditor1"}},
			CreatedAt:             time.Now().Add(-24 * time.Hour),
			UpdatedAt:             time.Now(),
		},
	}

	tests := []struct {
		name             string
		setupMock        func()
		messageData      []byte
		attribute        string
		expectedError    bool
		errorType        error
		validateResponse func(*testing.T, []byte)
	}{
		{
			name: "successful retrieval of committee name",
			setupMock: func() {
				mockRepo.ClearAll()
				mockRepo.AddCommittee(testCommittee)
			},
			messageData:   []byte(testCommitteeUID),
			attribute:     "name",
			expectedError: false,
			validateResponse: func(t *testing.T, response []byte) {
				assert.Equal(t, "Test Committee", string(response))
			},
		},
		{
			name: "successful retrieval of committee project_uid",
			setupMock: func() {
				mockRepo.ClearAll()
				mockRepo.AddCommittee(testCommittee)
			},
			messageData:   []byte(testCommitteeUID),
			attribute:     "project_uid",
			expectedError: false,
			validateResponse: func(t *testing.T, response []byte) {
				assert.Equal(t, "test-project-uid", string(response))
			},
		},
		{
			name: "successful retrieval of committee uid",
			setupMock: func() {
				mockRepo.ClearAll()
				mockRepo.AddCommittee(testCommittee)
			},
			messageData:   []byte(testCommitteeUID),
			attribute:     "uid",
			expectedError: false,
			validateResponse: func(t *testing.T, response []byte) {
				assert.Equal(t, testCommitteeUID, string(response))
			},
		},
		{
			name: "successful retrieval of committee category",
			setupMock: func() {
				mockRepo.ClearAll()
				mockRepo.AddCommittee(testCommittee)
			},
			messageData:   []byte(testCommitteeUID),
			attribute:     "category",
			expectedError: false,
			validateResponse: func(t *testing.T, response []byte) {
				assert.Equal(t, "technical", string(response))
			},
		},
		{
			name: "successful retrieval of committee description with omitempty",
			setupMock: func() {
				mockRepo.ClearAll()
				mockRepo.AddCommittee(testCommittee)
			},
			messageData:   []byte(testCommitteeUID),
			attribute:     "description,omitempty",
			expectedError: false,
			validateResponse: func(t *testing.T, response []byte) {
				assert.Equal(t, "Test committee description", string(response))
			},
		},
		{
			name: "successful retrieval of committee sso_group_name with omitempty",
			setupMock: func() {
				mockRepo.ClearAll()
				mockRepo.AddCommittee(testCommittee)
			},
			messageData:   []byte(testCommitteeUID),
			attribute:     "sso_group_name,omitempty",
			expectedError: false,
			validateResponse: func(t *testing.T, response []byte) {
				assert.Equal(t, "test-sso-group", string(response))
			},
		},
		{
			name: "invalid UUID format error",
			setupMock: func() {
				mockRepo.ClearAll()
			},
			messageData:   []byte("invalid-uuid-format"),
			attribute:     "name",
			expectedError: true,
			validateResponse: func(t *testing.T, response []byte) {
				assert.Nil(t, response)
			},
		},
		{
			name: "empty UUID error",
			setupMock: func() {
				mockRepo.ClearAll()
			},
			messageData:   []byte(""),
			attribute:     "name",
			expectedError: true,
			validateResponse: func(t *testing.T, response []byte) {
				assert.Nil(t, response)
			},
		},
		{
			name: "committee not found error",
			setupMock: func() {
				mockRepo.ClearAll()
				// Don't store any committee
			},
			messageData:   []byte(uuid.New().String()),
			attribute:     "name",
			expectedError: true,
			errorType:     errs.NotFound{},
			validateResponse: func(t *testing.T, response []byte) {
				assert.Nil(t, response)
			},
		},
		{
			name: "attribute not found error",
			setupMock: func() {
				mockRepo.ClearAll()
				mockRepo.AddCommittee(testCommittee)
			},
			messageData:   []byte(testCommitteeUID),
			attribute:     "nonexistent_attribute",
			expectedError: true,
			errorType:     errs.NotFound{},
			validateResponse: func(t *testing.T, response []byte) {
				assert.Nil(t, response)
			},
		},
		{
			name: "empty attribute name error",
			setupMock: func() {
				mockRepo.ClearAll()
				mockRepo.AddCommittee(testCommittee)
			},
			messageData:   []byte(testCommitteeUID),
			attribute:     "",
			expectedError: true,
			errorType:     errs.NotFound{},
			validateResponse: func(t *testing.T, response []byte) {
				assert.Nil(t, response)
			},
		},
		{
			name: "non-string attribute error - boolean field",
			setupMock: func() {
				mockRepo.ClearAll()
				mockRepo.AddCommittee(testCommittee)
			},
			messageData:   []byte(testCommitteeUID),
			attribute:     "enable_voting",
			expectedError: true,
			errorType:     errs.Validation{},
			validateResponse: func(t *testing.T, response []byte) {
				assert.Nil(t, response)
			},
		},
		{
			name: "non-string attribute error - integer field",
			setupMock: func() {
				mockRepo.ClearAll()
				mockRepo.AddCommittee(testCommittee)
			},
			messageData:   []byte(testCommitteeUID),
			attribute:     "total_members",
			expectedError: true,
			errorType:     errs.Validation{},
			validateResponse: func(t *testing.T, response []byte) {
				assert.Nil(t, response)
			},
		},
		{
			name: "non-string attribute error - struct field",
			setupMock: func() {
				mockRepo.ClearAll()
				mockRepo.AddCommittee(testCommittee)
			},
			messageData:   []byte(testCommitteeUID),
			attribute:     "calendar,omitempty",
			expectedError: true,
			errorType:     errs.Validation{},
			validateResponse: func(t *testing.T, response []byte) {
				assert.Nil(t, response)
			},
		},
		{
			name: "non-string attribute error - time field",
			setupMock: func() {
				mockRepo.ClearAll()
				mockRepo.AddCommittee(testCommittee)
			},
			messageData:   []byte(testCommitteeUID),
			attribute:     "created_at",
			expectedError: true,
			errorType:     errs.Validation{},
			validateResponse: func(t *testing.T, response []byte) {
				assert.Nil(t, response)
			},
		},
		{
			name: "non-string attribute error - pointer field",
			setupMock: func() {
				mockRepo.ClearAll()
				mockRepo.AddCommittee(testCommittee)
			},
			messageData:   []byte(testCommitteeUID),
			attribute:     "website,omitempty",
			expectedError: true,
			errorType:     errs.Validation{},
			validateResponse: func(t *testing.T, response []byte) {
				assert.Nil(t, response)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Setup
			tt.setupMock()

			// Create message handler orchestrator
			handler := NewMessageHandlerOrchestrator(
				WithCommitteeReaderForMessageHandler(
					NewCommitteeReaderOrchestrator(
						WithCommitteeReader(mockRepo),
					),
				),
			)

			// Create mock transport messenger
			mockMsg := newMockTransportMessenger("test.subject", tt.messageData)

			// Execute
			response, err := handler.HandleCommitteeGetAttribute(ctx, mockMsg, tt.attribute)

			// Validate
			if tt.expectedError {
				require.Error(t, err)
				if tt.errorType != nil {
					assert.IsType(t, tt.errorType, err)
				}
			} else {
				require.NoError(t, err)
			}

			tt.validateResponse(t, response)
		})
	}
}

func TestMessageHandlerOrchestratorHandleCommitteeGetAttributeWithNilReader(t *testing.T) {
	ctx := context.Background()

	// Create handler without committee reader
	handler := NewMessageHandlerOrchestrator()

	// Create mock transport messenger
	testUID := uuid.New().String()
	mockMsg := newMockTransportMessenger("test.subject", []byte(testUID))

	// Execute - this should panic or cause nil pointer dereference
	// In a real implementation, this should be handled gracefully
	assert.Panics(t, func() {
		_, _ = handler.HandleCommitteeGetAttribute(ctx, mockMsg, "name")
	})
}

func TestNewMessageHandlerOrchestrator(t *testing.T) {
	mockRepo := mock.NewMockRepository()

	tests := []struct {
		name     string
		options  []messageHandlerOrchestratorOption
		validate func(*testing.T, port.MessageHandler)
	}{
		{
			name:    "create with no options",
			options: []messageHandlerOrchestratorOption{},
			validate: func(t *testing.T, handler port.MessageHandler) {
				assert.NotNil(t, handler)
			},
		},
		{
			name: "create with committee reader option",
			options: []messageHandlerOrchestratorOption{
				WithCommitteeReaderForMessageHandler(
					NewCommitteeReaderOrchestrator(
						WithCommitteeReader(mockRepo),
					),
				),
			},
			validate: func(t *testing.T, handler port.MessageHandler) {
				assert.NotNil(t, handler)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Execute
			handler := NewMessageHandlerOrchestrator(tt.options...)

			// Validate
			tt.validate(t, handler)
		})
	}
}

func TestMessageHandlerOrchestratorIntegration(t *testing.T) {
	ctx := context.Background()
	mockRepo := mock.NewMockRepository()
	mockRepo.ClearAll()

	// Setup comprehensive test data
	testCommitteeUID := uuid.New().String()
	testCommittee := &model.Committee{
		CommitteeBase: model.CommitteeBase{
			UID:              testCommitteeUID,
			ProjectUID:       "integration-test-project",
			ProjectName:      "Integration Test Project",
			Name:             "Integration Test Committee",
			Category:         "governance",
			Description:      "Committee for integration testing",
			EnableVoting:     true,
			SSOGroupEnabled:  true,
			SSOGroupName:     "integration-test-sso-group",
			RequiresReview:   false,
			Public:           true,
			TotalMembers:     10,
			TotalVotingRepos: 5,
			CreatedAt:        time.Now().Add(-48 * time.Hour),
			UpdatedAt:        time.Now().Add(-1 * time.Hour),
		},
		CommitteeSettings: &model.CommitteeSettings{
			UID:                   testCommitteeUID,
			BusinessEmailRequired: false,
			Writers:               []model.CommitteeUser{{Username: "integration-writer1"}, {Username: "integration-writer2"}},
			Auditors:              []model.CommitteeUser{{Username: "integration-auditor1"}, {Username: "integration-auditor2"}},
			CreatedAt:             time.Now().Add(-48 * time.Hour),
			UpdatedAt:             time.Now().Add(-1 * time.Hour),
		},
	}

	// Store the committee
	mockRepo.AddCommittee(testCommittee)

	// Create message handler orchestrator
	handler := NewMessageHandlerOrchestrator(
		WithCommitteeReaderForMessageHandler(
			NewCommitteeReaderOrchestrator(
				WithCommitteeReader(mockRepo),
			),
		),
	)

	t.Run("retrieve multiple string attributes for same committee", func(t *testing.T) {
		// Create mock transport messenger
		mockMsg := newMockTransportMessenger("test.subject", []byte(testCommitteeUID))

		// Test multiple string attributes
		stringAttributes := map[string]string{
			"uid":         testCommitteeUID,
			"project_uid": "integration-test-project",
			"name":        "Integration Test Committee",
			"category":    "governance",
		}

		for attribute, expectedValue := range stringAttributes {
			response, err := handler.HandleCommitteeGetAttribute(ctx, mockMsg, attribute)
			require.NoError(t, err, "Failed to get attribute: %s", attribute)
			assert.Equal(t, expectedValue, string(response), "Attribute %s value mismatch", attribute)
		}
	})

	t.Run("test error consistency across multiple calls", func(t *testing.T) {
		// Create mock transport messenger with invalid UUID
		mockMsg := newMockTransportMessenger("test.subject", []byte("invalid-uuid"))

		// Multiple calls should consistently fail
		for i := 0; i < 3; i++ {
			response, err := handler.HandleCommitteeGetAttribute(ctx, mockMsg, "name")
			require.Error(t, err, "Call %d should have failed", i+1)
			assert.Nil(t, response, "Call %d should return nil response", i+1)
		}
	})
}

// spyCommitteePublisher records Indexer calls so tests can assert on them.
type spyCommitteePublisher struct {
	// mu guards the Indexer fields: a member publication sends its member and roster records concurrently.
	mu               sync.Mutex
	indexerCallCount int
	lastSubject      string
	// lastIndexerMessage captures the most recently published indexer message for content assertions.
	lastIndexerMessage any
	// indexerErr, when non-nil, is returned by Indexer and then cleared so subsequent calls succeed.
	indexerErr error
	// capturedUpdateAccessMsgs records messages sent through the asynchronous-only operation.
	capturedUpdateAccessMsgs []any
	// capturedMemberPutMsgs records messages sent through the asynchronous-only member_put operation.
	capturedMemberPutMsgs []any
	// capturedMemberRemoveMsgs records messages sent through the asynchronous-only member_remove operation.
	capturedMemberRemoveMsgs []any
}

func (s *spyCommitteePublisher) Indexer(_ context.Context, subject string, message any, _ bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.indexerCallCount++
	s.lastSubject = subject
	s.lastIndexerMessage = message
	if s.indexerErr != nil {
		err := s.indexerErr
		s.indexerErr = nil // clear so redelivery can succeed
		return err
	}
	return nil
}
func (s *spyCommitteePublisher) UpdateAccess(_ context.Context, msg any) error {
	s.capturedUpdateAccessMsgs = append(s.capturedUpdateAccessMsgs, msg)
	return nil
}
func (s *spyCommitteePublisher) DeleteAccess(_ context.Context, _ any) error {
	return nil
}
func (s *spyCommitteePublisher) MemberPut(_ context.Context, msg any) error {
	s.capturedMemberPutMsgs = append(s.capturedMemberPutMsgs, msg)
	return nil
}
func (s *spyCommitteePublisher) MemberRemove(_ context.Context, msg any) error {
	s.capturedMemberRemoveMsgs = append(s.capturedMemberRemoveMsgs, msg)
	return nil
}
func (s *spyCommitteePublisher) Event(_ context.Context, _ string, _ any, _ bool) error {
	return nil
}

func TestHandleCommitteeMailingListChanged(t *testing.T) {
	ctx := context.Background()

	makeCommittee := func(uid string, hasMailingList bool) *model.Committee {
		return &model.Committee{
			CommitteeBase: model.CommitteeBase{
				UID:            uid,
				ProjectUID:     "proj-1",
				Name:           "Test Committee",
				Category:       "technical",
				HasMailingList: hasMailingList,
				CreatedAt:      time.Now().Add(-time.Hour),
				UpdatedAt:      time.Now(),
			},
		}
	}

	tests := []struct {
		name                  string
		messageData           []byte
		initialHasMailingList bool
		skipCommitteeSetup    bool // true for "not found" cases — no committee added to mock
		wantIndexerCalled     bool
		wantErr               bool
	}{
		{
			name: "flag transitions false→true: UpdateHasMailingList writes and re-index published",
			messageData: func() []byte {
				uid := uuid.New().String()
				b, _ := json.Marshal(model.CommitteeMailingListChangedEvent{CommitteeUID: uid, HasMailingList: true})
				return b
			}(),
			initialHasMailingList: false,
			wantIndexerCalled:     true,
		},
		{
			name: "flag already true: UpdateHasMailingList skips write, no re-index",
			messageData: func() []byte {
				uid := uuid.New().String()
				b, _ := json.Marshal(model.CommitteeMailingListChangedEvent{CommitteeUID: uid, HasMailingList: true})
				return b
			}(),
			initialHasMailingList: true,
			wantIndexerCalled:     false,
		},
		{
			name: "flag transitions true→false: UpdateHasMailingList writes and re-index published",
			messageData: func() []byte {
				uid := uuid.New().String()
				b, _ := json.Marshal(model.CommitteeMailingListChangedEvent{CommitteeUID: uid, HasMailingList: false})
				return b
			}(),
			initialHasMailingList: true,
			wantIndexerCalled:     true,
		},
		{
			name: "empty committee_uid: event discarded silently",
			messageData: func() []byte {
				b, _ := json.Marshal(model.CommitteeMailingListChangedEvent{CommitteeUID: "", HasMailingList: true})
				return b
			}(),
			wantErr:           false,
			wantIndexerCalled: false,
		},
		{
			name:        "invalid JSON: unmarshal error returned",
			messageData: []byte(`not-json`),
			wantErr:     true,
		},
		{
			name: "committee not found: UpdateHasMailingList returns error",
			messageData: func() []byte {
				b, _ := json.Marshal(model.CommitteeMailingListChangedEvent{CommitteeUID: uuid.New().String(), HasMailingList: true})
				return b
			}(),
			skipCommitteeSetup: true,
			wantErr:            true,
			wantIndexerCalled:  false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockRepo := mock.NewMockRepository()

			if !tt.skipCommitteeSetup {
				var event model.CommitteeMailingListChangedEvent
				if err := json.Unmarshal(tt.messageData, &event); err == nil && event.CommitteeUID != "" {
					mockRepo.AddCommittee(makeCommittee(event.CommitteeUID, tt.initialHasMailingList))
				}
			}

			spy := &spyCommitteePublisher{}

			handler := NewMessageHandlerOrchestrator(
				WithCommitteeReaderForMessageHandler(
					NewCommitteeReaderOrchestrator(WithCommitteeReader(mockRepo)),
				),
				WithCommitteeWriterForMessageHandler(mock.NewMockCommitteeWriter(mockRepo)),
				WithCommitteePublisherForMessageHandler(spy),
			)

			msg := newMockTransportMessenger(constants.MailingListCommitteeChangedSubject, tt.messageData)
			resp, err := handler.HandleCommitteeMailingListChanged(ctx, msg)

			if tt.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
				assert.Nil(t, resp, "fire-and-forget handler must return nil response")
			}

			assert.Equal(t, tt.wantIndexerCalled, spy.indexerCallCount > 0,
				"indexer called mismatch: got %d calls", spy.indexerCallCount)
		})
	}
}

// TestHandleCommitteeMailingListChanged_SanitizesCharterEmailForIndex guards against a
// regression where this handler re-indexed the raw *model.CommitteeBase returned by
// UpdateHasMailingList without stripping charter.updated_by.email (unlike the
// create/update flows in committee_writer.go, which call sanitizeCommitteeBaseForPublish).
func TestHandleCommitteeMailingListChanged_SanitizesCharterEmailForIndex(t *testing.T) {
	ctx := context.Background()
	uid := uuid.New().String()

	mockRepo := mock.NewMockRepository()
	mockRepo.AddCommittee(&model.Committee{
		CommitteeBase: model.CommitteeBase{
			UID:            uid,
			ProjectUID:     "proj-1",
			Name:           "Test Committee",
			Category:       "technical",
			HasMailingList: false,
			Charter: &model.Charter{
				URL:       "https://example.org/charter.pdf",
				Version:   1,
				UpdatedAt: time.Now(),
				UpdatedBy: &model.CommitteeUser{Username: "first-last", Email: "first.last@example.com"},
			},
		},
	})

	spy := &spyCommitteePublisher{}
	handler := NewMessageHandlerOrchestrator(
		WithCommitteeReaderForMessageHandler(
			NewCommitteeReaderOrchestrator(WithCommitteeReader(mockRepo)),
		),
		WithCommitteeWriterForMessageHandler(mock.NewMockCommitteeWriter(mockRepo)),
		WithCommitteePublisherForMessageHandler(spy),
	)

	messageData, err := json.Marshal(model.CommitteeMailingListChangedEvent{CommitteeUID: uid, HasMailingList: true})
	require.NoError(t, err)

	msg := newMockTransportMessenger(constants.MailingListCommitteeChangedSubject, messageData)
	_, err = handler.HandleCommitteeMailingListChanged(ctx, msg)
	require.NoError(t, err)
	require.Greater(t, spy.indexerCallCount, 0)

	indexerMsg, ok := spy.lastIndexerMessage.(*model.CommitteeIndexerMessage)
	require.True(t, ok, "published message must be *model.CommitteeIndexerMessage")

	dataJSON, err := json.Marshal(indexerMsg.Data)
	require.NoError(t, err)
	assert.NotContains(t, string(dataJSON), "first.last@example.com",
		"re-indexing after a mailing-list change must not leak the charter editor's email")
}

// mockStreamMessenger implements port.StreamMessenger for testing
type mockStreamMessenger struct {
	subject string
	data    []byte
}

func (m *mockStreamMessenger) Subject() string { return m.subject }
func (m *mockStreamMessenger) Data() []byte    { return m.data }

// spyCommitteeWriterOrchestrator records Update, UpdateMember, and UpdateSettings calls and can be configured to fail.
type spyCommitteeWriterOrchestrator struct {
	mu sync.Mutex

	updateCalls      int
	updateErr        error
	updatedCommittee *model.Committee

	updateMemberCalls           int
	updateMemberErr             error
	updateMemberErrs            []error
	updatedMembers              []*model.CommitteeMember
	indexedMembers              []*model.CommitteeMember
	indexAuthorizations         []string
	capturedSkipEnrichment      []bool
	capturedMemberProjections   []bool
	capturedInternalWrites      []bool
	capturedSettingsProjections []bool

	updateSettingsCalls int
	updateSettingsErr   error
	// updateSettingsErrs is an optional per-call error queue. If non-empty, each call to
	// UpdateSettings drains one entry from the front; once exhausted, updateSettingsErr is used.
	updateSettingsErrs []error
	capturedSettings   []*model.CommitteeSettings

	// onPublishMemberIndex, when set, runs after each PublishMemberIndex call is recorded.
	onPublishMemberIndex func()
}

func (s *spyCommitteeWriterOrchestrator) Create(_ context.Context, _ *model.Committee, _ bool) (*model.Committee, error) {
	return nil, nil
}
func (s *spyCommitteeWriterOrchestrator) Update(_ context.Context, c *model.Committee, _ uint64, _ bool) (*model.Committee, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.updateCalls++
	s.updatedCommittee = c
	return c, s.updateErr
}
func (s *spyCommitteeWriterOrchestrator) UpdateSettings(ctx context.Context, settings *model.CommitteeSettings, _ uint64, _ bool) (*model.CommitteeSettings, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.updateSettingsCalls++
	projection, _ := ctx.Value(constants.AuditProjectionContextID).(bool)
	s.capturedSettingsProjections = append(s.capturedSettingsProjections, projection)
	// Deep-copy the snapshot so later in-place mutations by the handler don't overwrite it.
	snap := *settings
	snap.Writers = append([]model.CommitteeUser(nil), settings.Writers...)
	snap.Auditors = append([]model.CommitteeUser(nil), settings.Auditors...)
	s.capturedSettings = append(s.capturedSettings, &snap)
	// Drain per-call error queue; fall back to the fixed error when exhausted.
	if len(s.updateSettingsErrs) > 0 {
		err := s.updateSettingsErrs[0]
		s.updateSettingsErrs = s.updateSettingsErrs[1:]
		return settings, err
	}
	return settings, s.updateSettingsErr
}
func (s *spyCommitteeWriterOrchestrator) Delete(_ context.Context, _ string, _ uint64, _ bool) error {
	return nil
}
func (s *spyCommitteeWriterOrchestrator) CreateMember(_ context.Context, _ *model.CommitteeMember, _ bool, _ bool) (*model.CommitteeMember, error) {
	return nil, nil
}
func (s *spyCommitteeWriterOrchestrator) UpdateMember(ctx context.Context, member *model.CommitteeMember, _ uint64, _ bool, skipEnrichment bool) (*model.CommitteeMember, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.updateMemberCalls++
	projection, _ := ctx.Value(constants.AuditProjectionContextID).(bool)
	s.capturedMemberProjections = append(s.capturedMemberProjections, projection)
	s.capturedInternalWrites = append(s.capturedInternalWrites, model.IsInternalMemberWrite(ctx))
	memberCopy := *member
	s.updatedMembers = append(s.updatedMembers, &memberCopy)
	s.capturedSkipEnrichment = append(s.capturedSkipEnrichment, skipEnrichment)
	if len(s.updateMemberErrs) > 0 {
		err := s.updateMemberErrs[0]
		s.updateMemberErrs = s.updateMemberErrs[1:]
		return member, err
	}
	return member, s.updateMemberErr
}
func (s *spyCommitteeWriterOrchestrator) DeleteMember(_ context.Context, _, _ string, _ uint64, _ bool, _ bool) error {
	return nil
}
func (s *spyCommitteeWriterOrchestrator) ReassignMember(_ context.Context, _ string, _ uint64, m *model.CommitteeMember, _ bool) (*model.CommitteeMember, error) {
	return m, nil
}
func (s *spyCommitteeWriterOrchestrator) PublishMemberIndex(ctx context.Context, member *model.CommitteeMember) error {
	s.mu.Lock()
	authorization, _ := ctx.Value(constants.AuthorizationContextID).(string)
	s.indexAuthorizations = append(s.indexAuthorizations, authorization)
	memberCopy := *member
	s.indexedMembers = append(s.indexedMembers, &memberCopy)
	hook := s.onPublishMemberIndex
	s.mu.Unlock()
	if hook != nil {
		hook()
	}
	return nil
}
func (s *spyCommitteeWriterOrchestrator) CreateMembers(_ context.Context, _ string, _ []*model.CommitteeMember, _ BulkMemberCreateOptions) ([]*model.BulkMemberResult, error) {
	return nil, nil
}

func buildCommitteeUpdatedMsg(committeeUID string, old, updated *model.CommitteeBase) []byte {
	data := model.CommitteeUpdateEventData{
		CommitteeUID: committeeUID,
		OldCommittee: old,
		Committee:    updated,
	}
	event := model.CommitteeEvent{Data: data}
	b, _ := json.Marshal(event)
	return b
}

func TestHandleCommitteeUpdated(t *testing.T) {
	ctx := context.Background()

	committeeUID := "committee-sync-test"
	oldBase := &model.CommitteeBase{
		Name:        "Old Name",
		Category:    "Board",
		ProjectUID:  "proj-1",
		ProjectSlug: "old-slug",
	}
	newBase := &model.CommitteeBase{
		Name:        "New Name",
		Category:    "Technical",
		ProjectUID:  "proj-1",
		ProjectSlug: "new-slug",
	}

	makeStaleMember := func(uid string) *model.CommitteeMember {
		return &model.CommitteeMember{
			CommitteeMemberBase: model.CommitteeMemberBase{
				UID:               uid,
				CommitteeUID:      committeeUID,
				CommitteeName:     oldBase.Name,
				CommitteeCategory: oldBase.Category,
				ProjectUID:        oldBase.ProjectUID,
				ProjectSlug:       oldBase.ProjectSlug,
				Username:          uid + "@example.com",
				Email:             uid + "@example.com",
			},
		}
	}

	tests := []struct {
		name            string
		messageData     []byte
		setupMock       func(*mock.MockRepository)
		writerErr       error
		wantErr         bool
		wantUpdateCalls int
		validateUpdated func(*testing.T, []*model.CommitteeMember)
	}{
		{
			name:        "invalid JSON returns error",
			messageData: []byte(`not-json`),
			setupMock:   func(_ *mock.MockRepository) {},
			wantErr:     true,
		},
		{
			name:            "no denormalized fields changed — skips sync",
			messageData:     buildCommitteeUpdatedMsg(committeeUID, oldBase, oldBase),
			setupMock:       func(_ *mock.MockRepository) {},
			wantErr:         false,
			wantUpdateCalls: 0,
		},
		{
			name:            "list members fails — propagates error",
			messageData:     buildCommitteeUpdatedMsg("unknown-committee", oldBase, newBase),
			setupMock:       func(_ *mock.MockRepository) {},
			wantErr:         false, // ListMembersByCommittee returns empty slice for unknown committee, not error
			wantUpdateCalls: 0,
		},
		{
			name:        "all members already up to date — no UpdateMember calls",
			messageData: buildCommitteeUpdatedMsg(committeeUID, oldBase, newBase),
			setupMock: func(repo *mock.MockRepository) {
				upToDate := makeStaleMember("up-to-date-member")
				upToDate.CommitteeName = newBase.Name
				upToDate.CommitteeCategory = newBase.Category
				upToDate.ProjectSlug = newBase.ProjectSlug
				repo.AddCommitteeMember(committeeUID, upToDate)
			},
			wantErr:         false,
			wantUpdateCalls: 0,
		},
		{
			name:        "stale members are synced",
			messageData: buildCommitteeUpdatedMsg(committeeUID, oldBase, newBase),
			setupMock: func(repo *mock.MockRepository) {
				repo.AddCommitteeMember(committeeUID, makeStaleMember("stale-1"))
				repo.AddCommitteeMember(committeeUID, makeStaleMember("stale-2"))
			},
			wantErr:         false,
			wantUpdateCalls: 2,
			validateUpdated: func(t *testing.T, members []*model.CommitteeMember) {
				t.Helper()
				for _, m := range members {
					assert.Equal(t, newBase.Name, m.CommitteeName)
					assert.Equal(t, newBase.Category, m.CommitteeCategory)
					assert.Equal(t, newBase.ProjectUID, m.ProjectUID)
					assert.Equal(t, newBase.ProjectSlug, m.ProjectSlug)
				}
			},
		},
		{
			name:        "UpdateMember fails — error accumulated, all members attempted",
			messageData: buildCommitteeUpdatedMsg(committeeUID, oldBase, newBase),
			setupMock: func(repo *mock.MockRepository) {
				repo.AddCommitteeMember(committeeUID, makeStaleMember("stale-a"))
				repo.AddCommitteeMember(committeeUID, makeStaleMember("stale-b"))
			},
			writerErr:       fmt.Errorf("index unavailable"),
			wantErr:         true,
			wantUpdateCalls: 2,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockRepo := mock.NewMockRepository()
			mockRepo.ClearAll()
			tt.setupMock(mockRepo)

			spy := &spyCommitteeWriterOrchestrator{updateMemberErr: tt.writerErr}

			handler := NewMessageHandlerOrchestrator(
				WithCommitteeReaderForMessageHandler(
					NewCommitteeReaderOrchestrator(WithCommitteeReader(mockRepo)),
				),
				WithCommitteeWriterOrchestratorForMessageHandler(spy),
			)

			msg := newMockTransportMessenger(constants.CommitteeUpdatedSubject, tt.messageData)
			_, err := handler.HandleCommitteeUpdated(ctx, msg)

			if tt.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}

			assert.Equal(t, tt.wantUpdateCalls, spy.updateMemberCalls,
				"UpdateMember call count mismatch")
			for _, internal := range spy.capturedInternalWrites {
				assert.True(t, internal, "the denormalized refresh must not fail on pre-existing data issues")
			}

			if tt.validateUpdated != nil {
				tt.validateUpdated(t, spy.updatedMembers)
			}
		})
	}
}

func buildTotalMembersSyncMsg(committeeUID string) []byte {
	member := model.CommitteeMember{
		CommitteeMemberBase: model.CommitteeMemberBase{CommitteeUID: committeeUID},
	}
	event := model.CommitteeEvent{Data: member}
	b, _ := json.Marshal(event)
	return b
}

// wrappedCommitteeWriter wraps a real MockCommitteeWriter and can be configured to force
// RecountTotalMembers to fail, for exercising the sync handler's error path. beforeRecount, when
// set, runs once before the first recount.
type wrappedCommitteeWriter struct {
	port.CommitteeWriter
	totalMembersErr error
	beforeRecount   func()
}

func (w *wrappedCommitteeWriter) RecountTotalMembers(ctx context.Context, uid string) (*model.CommitteeBase, bool, error) {
	if w.totalMembersErr != nil {
		return nil, false, w.totalMembersErr
	}
	if hook := w.beforeRecount; hook != nil {
		w.beforeRecount = nil
		hook()
	}
	return w.CommitteeWriter.RecountTotalMembers(ctx, uid)
}

func TestHandleCommitteeTotalMembersSync(t *testing.T) {
	ctx := context.Background()

	makeCommittee := func(uid string, totalMembers int) *model.Committee {
		return &model.Committee{
			CommitteeBase: model.CommitteeBase{
				UID:          uid,
				ProjectUID:   "proj-1",
				Name:         "Test Committee",
				Category:     "technical",
				TotalMembers: totalMembers,
				CreatedAt:    time.Now().Add(-time.Hour),
				UpdatedAt:    time.Now(),
			},
		}
	}

	committeeUID := uuid.New().String()

	tests := []struct {
		name              string
		subject           string
		messageData       []byte
		setupMock         func(*mock.MockRepository)
		writerErr         error
		wantErr           bool
		wantIndexerCalled bool
		validateCommittee func(*testing.T, *model.CommitteeBase)
	}{
		{
			name:              "irrelevant subject — skipped silently",
			subject:           "lfx.committee-api.some.other.subject",
			messageData:       buildTotalMembersSyncMsg(committeeUID),
			setupMock:         func(_ *mock.MockRepository) {},
			wantErr:           false,
			wantIndexerCalled: false,
		},
		{
			name:              "invalid JSON — returns parse error",
			subject:           constants.CommitteeMemberCreatedSubject,
			messageData:       []byte(`not-json`),
			setupMock:         func(_ *mock.MockRepository) {},
			wantErr:           true,
			wantIndexerCalled: false,
		},
		{
			name:    "event data cannot decode to CommitteeMember — discarded silently",
			subject: constants.CommitteeMemberCreatedSubject,
			messageData: func() []byte {
				event := model.CommitteeEvent{Data: "not-a-member"}
				b, _ := json.Marshal(event)
				return b
			}(),
			setupMock:         func(_ *mock.MockRepository) {},
			wantErr:           false,
			wantIndexerCalled: false,
		},
		{
			name:    "empty committee_uid — discarded silently",
			subject: constants.CommitteeMemberCreatedSubject,
			messageData: func() []byte {
				event := model.CommitteeEvent{Data: model.CommitteeMember{}}
				b, _ := json.Marshal(event)
				return b
			}(),
			setupMock:         func(_ *mock.MockRepository) {},
			wantErr:           false,
			wantIndexerCalled: false,
		},
		{
			name:              "committee not found — propagates error",
			subject:           constants.CommitteeMemberCreatedSubject,
			messageData:       buildTotalMembersSyncMsg(committeeUID),
			setupMock:         func(_ *mock.MockRepository) {},
			wantErr:           true,
			wantIndexerCalled: false,
		},
		{
			name:        "TotalMembers already correct — no storage update, but still re-indexed for redelivery safety",
			subject:     constants.CommitteeMemberCreatedSubject,
			messageData: buildTotalMembersSyncMsg(committeeUID),
			setupMock: func(repo *mock.MockRepository) {
				repo.AddCommittee(makeCommittee(committeeUID, 2))
				repo.AddCommitteeMember(committeeUID, &model.CommitteeMember{
					CommitteeMemberBase: model.CommitteeMemberBase{UID: uuid.New().String(), CommitteeUID: committeeUID},
				})
				repo.AddCommitteeMember(committeeUID, &model.CommitteeMember{
					CommitteeMemberBase: model.CommitteeMemberBase{UID: uuid.New().String(), CommitteeUID: committeeUID},
				})
			},
			wantErr:           false,
			wantIndexerCalled: true,
			validateCommittee: func(t *testing.T, c *model.CommitteeBase) {
				t.Helper()
				assert.Equal(t, 2, c.TotalMembers)
			},
		},
		{
			name:        "TotalMembers stale — update written and re-indexed (created subject)",
			subject:     constants.CommitteeMemberCreatedSubject,
			messageData: buildTotalMembersSyncMsg(committeeUID),
			setupMock: func(repo *mock.MockRepository) {
				repo.AddCommittee(makeCommittee(committeeUID, 1))
				repo.AddCommitteeMember(committeeUID, &model.CommitteeMember{
					CommitteeMemberBase: model.CommitteeMemberBase{UID: uuid.New().String(), CommitteeUID: committeeUID},
				})
				repo.AddCommitteeMember(committeeUID, &model.CommitteeMember{
					CommitteeMemberBase: model.CommitteeMemberBase{UID: uuid.New().String(), CommitteeUID: committeeUID},
				})
			},
			wantErr:           false,
			wantIndexerCalled: true,
			validateCommittee: func(t *testing.T, c *model.CommitteeBase) {
				t.Helper()
				assert.Equal(t, 2, c.TotalMembers)
			},
		},
		{
			name:        "TotalMembers stale — update written and re-indexed (deleted subject)",
			subject:     constants.CommitteeMemberDeletedSubject,
			messageData: buildTotalMembersSyncMsg(committeeUID),
			setupMock: func(repo *mock.MockRepository) {
				repo.AddCommittee(makeCommittee(committeeUID, 3))
				repo.AddCommitteeMember(committeeUID, &model.CommitteeMember{
					CommitteeMemberBase: model.CommitteeMemberBase{UID: uuid.New().String(), CommitteeUID: committeeUID},
				})
			},
			wantErr:           false,
			wantIndexerCalled: true,
			validateCommittee: func(t *testing.T, c *model.CommitteeBase) {
				t.Helper()
				assert.Equal(t, 1, c.TotalMembers)
			},
		},
		{
			name:        "RecountTotalMembers fails — propagates error",
			subject:     constants.CommitteeMemberCreatedSubject,
			messageData: buildTotalMembersSyncMsg(committeeUID),
			setupMock: func(repo *mock.MockRepository) {
				repo.AddCommittee(makeCommittee(committeeUID, 0))
				repo.AddCommitteeMember(committeeUID, &model.CommitteeMember{
					CommitteeMemberBase: model.CommitteeMemberBase{UID: uuid.New().String(), CommitteeUID: committeeUID},
				})
			},
			writerErr:         fmt.Errorf("storage unavailable"),
			wantErr:           true,
			wantIndexerCalled: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockRepo := mock.NewMockRepository()
			mockRepo.ClearAll()
			tt.setupMock(mockRepo)

			writer := &wrappedCommitteeWriter{
				CommitteeWriter: mock.NewMockCommitteeWriter(mockRepo),
				totalMembersErr: tt.writerErr,
			}
			spy := &spyCommitteePublisher{}

			handler := NewMessageHandlerOrchestrator(
				WithCommitteeReaderForMessageHandler(
					NewCommitteeReaderOrchestrator(WithCommitteeReader(mockRepo)),
				),
				WithCommitteeWriterForMessageHandler(writer),
				WithCommitteePublisherForMessageHandler(spy),
			)

			msg := &mockStreamMessenger{subject: tt.subject, data: tt.messageData}
			err := handler.HandleCommitteeTotalMembersSync(ctx, msg)

			if tt.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}

			assert.Equal(t, tt.wantIndexerCalled, spy.indexerCallCount > 0,
				"indexer called mismatch: got %d calls", spy.indexerCallCount)

			if tt.validateCommittee != nil {
				updated, _, errGet := mockRepo.GetBase(ctx, committeeUID)
				require.NoError(t, errGet)
				tt.validateCommittee(t, updated)
			}
		})
	}
}

// TestHandleCommitteeTotalMembersSync_OlderEventFinishingLastKeepsTheCount covers the lost update
// behind counters that were under by one: the event for an earlier member is still being handled
// when a later member is added and its event handled to the end. Because the store counts at the
// moment it writes, the earlier event finishing last cannot write back the older, smaller count.
func TestHandleCommitteeTotalMembersSync_OlderEventFinishingLastKeepsTheCount(t *testing.T) {
	ctx := context.Background()
	uid := uuid.New().String()

	mockRepo := mock.NewMockRepository()
	mockRepo.ClearAll()
	mockRepo.AddCommittee(&model.Committee{CommitteeBase: model.CommitteeBase{UID: uid, ProjectUID: "proj-1", Name: "Test Committee"}})
	mockRepo.AddCommitteeMember(uid, &model.CommitteeMember{
		CommitteeMemberBase: model.CommitteeMemberBase{UID: uuid.New().String(), CommitteeUID: uid},
	})

	writer := &wrappedCommitteeWriter{CommitteeWriter: mock.NewMockCommitteeWriter(mockRepo)}
	handler := NewMessageHandlerOrchestrator(
		WithCommitteeReaderForMessageHandler(
			NewCommitteeReaderOrchestrator(WithCommitteeReader(mockRepo)),
		),
		WithCommitteeWriterForMessageHandler(writer),
		WithCommitteePublisherForMessageHandler(&spyCommitteePublisher{}),
	)
	event := func() *mockStreamMessenger {
		return &mockStreamMessenger{subject: constants.CommitteeMemberCreatedSubject, data: buildTotalMembersSyncMsg(uid)}
	}

	// The newer member is added, and its event handled completely, while the older event is
	// between its start and its write.
	writer.beforeRecount = func() {
		mockRepo.AddCommitteeMember(uid, &model.CommitteeMember{
			CommitteeMemberBase: model.CommitteeMemberBase{UID: uuid.New().String(), CommitteeUID: uid},
		})
		require.NoError(t, handler.HandleCommitteeTotalMembersSync(ctx, event()))
	}
	require.NoError(t, handler.HandleCommitteeTotalMembersSync(ctx, event()))

	base, _, err := mockRepo.GetBase(ctx, uid)
	require.NoError(t, err)
	assert.Equal(t, 2, base.TotalMembers, "the older event finishing last must not write back its smaller count")
}

// TestHandleCommitteeTotalMembersSync_SanitizesCharterEmailForIndex guards against a
// regression where this handler re-indexed the raw *model.CommitteeBase returned by
// RecountTotalMembers (or GetBase, on the already-correct/redelivery path) without
// stripping charter.updated_by.email, unlike the create/update flows in
// committee_writer.go which call sanitizeCommitteeBaseForPublish.
func TestHandleCommitteeTotalMembersSync_SanitizesCharterEmailForIndex(t *testing.T) {
	ctx := context.Background()
	uid := uuid.New().String()

	mockRepo := mock.NewMockRepository()
	mockRepo.AddCommittee(&model.Committee{
		CommitteeBase: model.CommitteeBase{
			UID:          uid,
			ProjectUID:   "proj-1",
			Name:         "Test Committee",
			Category:     "technical",
			TotalMembers: 0,
			Charter: &model.Charter{
				URL:       "https://example.org/charter.pdf",
				Version:   1,
				UpdatedAt: time.Now(),
				UpdatedBy: &model.CommitteeUser{Username: "first-last", Email: "first.last@example.com"},
			},
		},
	})
	mockRepo.AddCommitteeMember(uid, &model.CommitteeMember{
		CommitteeMemberBase: model.CommitteeMemberBase{UID: uuid.New().String(), CommitteeUID: uid},
	})

	spy := &spyCommitteePublisher{}
	handler := NewMessageHandlerOrchestrator(
		WithCommitteeReaderForMessageHandler(
			NewCommitteeReaderOrchestrator(WithCommitteeReader(mockRepo)),
		),
		WithCommitteeWriterForMessageHandler(mock.NewMockCommitteeWriter(mockRepo)),
		WithCommitteePublisherForMessageHandler(spy),
	)

	msg := &mockStreamMessenger{subject: constants.CommitteeMemberCreatedSubject, data: buildTotalMembersSyncMsg(uid)}
	err := handler.HandleCommitteeTotalMembersSync(ctx, msg)
	require.NoError(t, err)
	require.Greater(t, spy.indexerCallCount, 0)

	indexerMsg, ok := spy.lastIndexerMessage.(*model.CommitteeIndexerMessage)
	require.True(t, ok, "published message must be *model.CommitteeIndexerMessage")

	dataJSON, err := json.Marshal(indexerMsg.Data)
	require.NoError(t, err)
	assert.NotContains(t, string(dataJSON), "first.last@example.com",
		"re-indexing after a total_members sync must not leak the charter editor's email")
}

func TestHandleCommitteeTotalMembersSync_MissingDependencies(t *testing.T) {
	ctx := context.Background()
	mockRepo := mock.NewMockRepository()
	mockRepo.ClearAll()

	msg := &mockStreamMessenger{
		subject: constants.CommitteeMemberCreatedSubject,
		data:    buildTotalMembersSyncMsg(uuid.New().String()),
	}

	tests := []struct {
		name    string
		handler port.MessageHandler
	}{
		{
			name: "missing committee reader",
			handler: NewMessageHandlerOrchestrator(
				WithCommitteeWriterForMessageHandler(mock.NewMockCommitteeWriter(mockRepo)),
				WithCommitteePublisherForMessageHandler(&spyCommitteePublisher{}),
			),
		},
		{
			name: "missing committee publisher",
			handler: NewMessageHandlerOrchestrator(
				WithCommitteeReaderForMessageHandler(NewCommitteeReaderOrchestrator(WithCommitteeReader(mockRepo))),
				WithCommitteeWriterForMessageHandler(mock.NewMockCommitteeWriter(mockRepo)),
			),
		},
		{
			name:    "missing committee writer",
			handler: NewMessageHandlerOrchestrator(),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.handler.HandleCommitteeTotalMembersSync(ctx, msg)
			require.Error(t, err)
		})
	}
}

// Helper function to create string pointer
func messageHandlerStringPtr(s string) *string {
	return &s
}

// TestHandleCommitteeTotalMembersSync_PublishFailureRedelivery verifies the
// retry-safe behaviour of HandleCommitteeTotalMembersSync when the KV write
// succeeds on first delivery but the indexer publish fails (causing a NAK).
// On redelivery the storage layer reports no change (the count is already
// correct), and the handler must still re-publish so the indexed value is
// eventually consistent with the stored one.
func TestHandleCommitteeTotalMembersSync_PublishFailureRedelivery(t *testing.T) {
	ctx := context.Background()
	committeeUID := uuid.New().String()

	mockRepo := mock.NewMockRepository()
	mockRepo.ClearAll()
	mockRepo.AddCommittee(&model.Committee{
		CommitteeBase: model.CommitteeBase{
			UID:          committeeUID,
			ProjectUID:   "proj-1",
			Name:         "Test Committee",
			Category:     "technical",
			TotalMembers: 1, // stale — one member already stored
			CreatedAt:    time.Now().Add(-time.Hour),
			UpdatedAt:    time.Now(),
		},
	})
	mockRepo.AddCommitteeMember(committeeUID, &model.CommitteeMember{
		CommitteeMemberBase: model.CommitteeMemberBase{UID: uuid.New().String(), CommitteeUID: committeeUID},
	})
	mockRepo.AddCommitteeMember(committeeUID, &model.CommitteeMember{
		CommitteeMemberBase: model.CommitteeMemberBase{UID: uuid.New().String(), CommitteeUID: committeeUID},
	})

	spy := &spyCommitteePublisher{indexerErr: fmt.Errorf("indexer unavailable")}
	handler := NewMessageHandlerOrchestrator(
		WithCommitteeReaderForMessageHandler(
			NewCommitteeReaderOrchestrator(WithCommitteeReader(mockRepo)),
		),
		WithCommitteeWriterForMessageHandler(mock.NewMockCommitteeWriter(mockRepo)),
		WithCommitteePublisherForMessageHandler(spy),
	)

	msg := &mockStreamMessenger{
		subject: constants.CommitteeMemberCreatedSubject,
		data:    buildTotalMembersSyncMsg(committeeUID),
	}

	// First delivery: KV write succeeds (stale 1 → 2), publish fails.
	err := handler.HandleCommitteeTotalMembersSync(ctx, msg)
	require.Error(t, err, "first delivery should fail when indexer publish fails")
	assert.Equal(t, 1, spy.indexerCallCount, "indexer should have been attempted once on first delivery")

	// Verify the KV write actually committed.
	stored, _, errGet := mockRepo.GetBase(ctx, committeeUID)
	require.NoError(t, errGet)
	assert.Equal(t, 2, stored.TotalMembers, "KV value must have been written on first delivery")

	// Second delivery (redelivery): storage now returns no-change, but the
	// handler must still publish so the index catches up.
	err = handler.HandleCommitteeTotalMembersSync(ctx, msg)
	require.NoError(t, err, "redelivery should succeed once the indexer publish can proceed")
	assert.Equal(t, 2, spy.indexerCallCount, "indexer must be called again on redelivery even when storage reports no change")
}

// ---------------------------------------------------------------------------
// Notification handler tests
// ---------------------------------------------------------------------------

// mockEmailSender records SendEmail calls for assertions.
type mockEmailSender struct {
	mu     sync.Mutex
	calls  []emailapi.SendEmailRequest
	retErr error
}

func (m *mockEmailSender) SendEmail(_ context.Context, req emailapi.SendEmailRequest) error {
	m.mu.Lock()
	m.calls = append(m.calls, req)
	m.mu.Unlock()
	return m.retErr
}

// mockInviteSender records SendInvite calls for assertions.
type mockInviteSender struct {
	mu        sync.Mutex
	calls     []inviteapi.SendInviteRequest
	retErr    error
	retResult port.InviteResult
}

func (m *mockInviteSender) SendInvite(_ context.Context, req inviteapi.SendInviteRequest) (port.InviteResult, error) {
	m.mu.Lock()
	m.calls = append(m.calls, req)
	m.mu.Unlock()
	return m.retResult, m.retErr
}

// mockUserReader is a simple UserReader for tests that returns fixed metadata.
type mockUserReader struct {
	meta               *model.UserMetadata
	err                error  // returned by UserMetadataByPrincipal
	primaryEmail       string // returned by EmailsByAuthToken
	username           string // returned by UsernameByEmail; empty means "no account found"
	usernameByEmailErr error  // returned by UsernameByEmail instead of err

	usernameByEmailCalls atomic.Int32 // number of UsernameByEmail calls
}

func (m *mockUserReader) UsernameByEmail(_ context.Context, _ string) (string, error) {
	m.usernameByEmailCalls.Add(1)
	if m.usernameByEmailErr != nil {
		return "", m.usernameByEmailErr
	}
	return m.username, nil
}

func (m *mockUserReader) EmailsByAuthToken(_ context.Context, _ string) (*model.UserEmails, error) {
	if m.primaryEmail != "" {
		return &model.UserEmails{PrimaryEmail: m.primaryEmail}, nil
	}
	return nil, nil
}

func (m *mockUserReader) UserMetadataByPrincipal(_ context.Context, _ string) (*model.UserMetadata, error) {
	return m.meta, m.err
}

// buildMemberCreatedPayloadOpts holds optional overrides for buildMemberCreatedPayload.
type buildMemberCreatedPayloadOpts struct {
	skipNotification       bool
	createdBy              string
	recipientAccountAbsent bool
}

func buildMemberCreatedPayload(t *testing.T, member *model.CommitteeMember, skipNotification ...bool) []byte {
	t.Helper()
	skip := false
	if len(skipNotification) > 0 {
		skip = skipNotification[0]
	}
	return buildMemberCreatedPayloadWithOpts(t, member, buildMemberCreatedPayloadOpts{skipNotification: skip})
}

func buildMemberCreatedPayloadWithOpts(t *testing.T, member *model.CommitteeMember, opts buildMemberCreatedPayloadOpts) []byte {
	t.Helper()
	event := model.CommitteeEvent{}
	built, err := event.Build(context.Background(), model.ResourceCommitteeMember, model.ActionCreated,
		&model.CommitteeMemberCreatedEventData{
			CommitteeMember:        member,
			SkipNotification:       opts.skipNotification,
			CreatedBy:              opts.createdBy,
			RecipientAccountAbsent: opts.recipientAccountAbsent,
		})
	require.NoError(t, err)
	data, err := json.Marshal(built)
	require.NoError(t, err)
	return data
}

func buildSettingsUpdatedPayload(t *testing.T, data *model.CommitteeSettingsUpdateEventData) []byte {
	t.Helper()
	event := model.CommitteeEvent{}
	built, err := event.Build(context.Background(), model.ResourceCommitteeSettings, model.ActionUpdated, data)
	require.NoError(t, err)
	payload, err := json.Marshal(built)
	require.NoError(t, err)
	return payload
}

func TestHandleCommitteeMemberCreated(t *testing.T) {
	// LFID member: has username → email notification path
	lfidMember := &model.CommitteeMember{
		CommitteeMemberBase: model.CommitteeMemberBase{
			UID:           "member-uid-1",
			Username:      "alice_lfid",
			Email:         "alice@example.com",
			FirstName:     "Alice",
			LastName:      "Smith",
			CommitteeUID:  "committee-1",
			CommitteeName: "TSC Committee",
			Role:          model.CommitteeMemberRole{Name: "writer"},
		},
	}
	// Non-LFID member: no username → invite path
	nonLFIDMember := &model.CommitteeMember{
		CommitteeMemberBase: model.CommitteeMemberBase{
			UID:           "member-uid-2",
			Email:         "bob@example.com",
			FirstName:     "Bob",
			LastName:      "Jones",
			CommitteeUID:  "committee-1",
			CommitteeName: "TSC Committee",
			Role:          model.CommitteeMemberRole{Name: "Member"},
		},
	}
	// Non-LFID auditor: should receive InviteRoleView, not Manage
	nonLFIDAuditor := &model.CommitteeMember{
		CommitteeMemberBase: model.CommitteeMemberBase{
			UID:           "member-uid-3",
			Email:         "carol@example.com",
			FirstName:     "Carol",
			LastName:      "Lee",
			CommitteeUID:  "committee-1",
			CommitteeName: "TSC Committee",
			Role:          model.CommitteeMemberRole{Name: "Auditor"},
		},
	}
	// Non-LFID auditor with lowercase role name — role matching must be case-insensitive
	nonLFIDAuditorLower := &model.CommitteeMember{
		CommitteeMemberBase: model.CommitteeMemberBase{
			UID:           "member-uid-4",
			Email:         "diana@example.com",
			FirstName:     "Diana",
			LastName:      "Kim",
			CommitteeUID:  "committee-1",
			CommitteeName: "TSC Committee",
			Role:          model.CommitteeMemberRole{Name: "auditor"},
		},
	}

	// Email-only member whose missing account may already be confirmed by the addition
	emailOnlyMember := &model.CommitteeMember{
		CommitteeMemberBase: model.CommitteeMemberBase{
			UID:           "member-uid-5",
			Email:         "first.last@example.com",
			FirstName:     "First",
			LastName:      "Last",
			CommitteeUID:  "committee-1",
			CommitteeName: "TSC Committee",
			Role:          model.CommitteeMemberRole{Name: "Member"},
		},
	}

	tests := []struct {
		name                    string
		msgData                 []byte
		emailSender             *mockEmailSender
		inviteSender            *mockInviteSender
		userReader              *mockUserReader
		omitEmailSender         bool
		omitInviteSender        bool
		wantEmailCount          int
		wantInviteCount         int
		wantInviteRole          string
		wantInviterName         string // asserted on Inviter.Name in the first invite call
		wantEmailInviterName    string // asserted on InviterName in the LFID direct-email HTML
		wantRecipientHasAccount bool   // asserted on RecipientHasAccount in the first invite call
		wantUsernameLookups     *int32 // when set, asserted on UsernameByEmail calls
	}{
		{
			name:            "LFID member — email notification sent",
			msgData:         buildMemberCreatedPayload(t, lfidMember),
			emailSender:     &mockEmailSender{},
			inviteSender:    &mockInviteSender{},
			wantEmailCount:  1,
			wantInviteCount: 0,
		},
		{
			name: "LFID member with createdBy — inviter name resolved into direct email",
			msgData: buildMemberCreatedPayloadWithOpts(t, lfidMember, buildMemberCreatedPayloadOpts{
				createdBy: "admin-principal",
			}),
			emailSender:          &mockEmailSender{},
			inviteSender:         &mockInviteSender{},
			userReader:           &mockUserReader{meta: &model.UserMetadata{Name: "Jane Admin"}},
			wantEmailCount:       1,
			wantInviteCount:      0,
			wantEmailInviterName: "Jane Admin",
		},
		{
			name: "LFID member with createdBy but lookup fails — email uses default fallback",
			msgData: buildMemberCreatedPayloadWithOpts(t, lfidMember, buildMemberCreatedPayloadOpts{
				createdBy: "admin-principal",
			}),
			emailSender:          &mockEmailSender{},
			inviteSender:         &mockInviteSender{},
			userReader:           &mockUserReader{err: assert.AnError},
			wantEmailCount:       1,
			wantInviteCount:      0,
			wantEmailInviterName: "A committee administrator",
		},
		{
			name:            "non-LFID member — invite sent with Member role",
			msgData:         buildMemberCreatedPayload(t, nonLFIDMember),
			emailSender:     &mockEmailSender{},
			inviteSender:    &mockInviteSender{},
			wantEmailCount:  0,
			wantInviteCount: 1,
			wantInviteRole:  "Member",
		},
		{
			name: "non-LFID member with createdBy — inviter name resolved from userReader",
			msgData: buildMemberCreatedPayloadWithOpts(t, nonLFIDMember, buildMemberCreatedPayloadOpts{
				createdBy: "admin-principal",
			}),
			emailSender:     &mockEmailSender{},
			inviteSender:    &mockInviteSender{},
			userReader:      &mockUserReader{meta: &model.UserMetadata{Name: "Jane Admin"}},
			wantEmailCount:  0,
			wantInviteCount: 1,
			wantInviterName: "Jane Admin",
		},
		{
			name: "non-LFID member with createdBy — inviter name from GivenName+FamilyName when Name absent",
			msgData: buildMemberCreatedPayloadWithOpts(t, nonLFIDMember, buildMemberCreatedPayloadOpts{
				createdBy: "admin-principal",
			}),
			emailSender:     &mockEmailSender{},
			inviteSender:    &mockInviteSender{},
			userReader:      &mockUserReader{meta: &model.UserMetadata{GivenName: "Jane", FamilyName: "Admin"}},
			wantEmailCount:  0,
			wantInviteCount: 1,
			wantInviterName: "Jane Admin",
		},
		{
			name: "non-LFID member with createdBy but lookup fails — inviter name is empty",
			msgData: buildMemberCreatedPayloadWithOpts(t, nonLFIDMember, buildMemberCreatedPayloadOpts{
				createdBy: "admin-principal",
			}),
			emailSender:     &mockEmailSender{},
			inviteSender:    &mockInviteSender{},
			userReader:      &mockUserReader{err: assert.AnError},
			wantEmailCount:  0,
			wantInviteCount: 1,
			wantInviterName: "",
		},
		{
			// m2m (client_credentials) principals are not user records; the auth service
			// returns an error for them. The lookup is attempted (no short-circuit on the
			// principal format), the error causes inviterName to stay "", and the invite
			// service uses HasInviter=false: "You've been invited to join …".
			name: "non-LFID member with m2m createdBy — auth service returns not-found, inviter name is empty",
			msgData: buildMemberCreatedPayloadWithOpts(t, nonLFIDMember, buildMemberCreatedPayloadOpts{
				createdBy: "abc123@clients",
			}),
			emailSender:     &mockEmailSender{},
			inviteSender:    &mockInviteSender{},
			userReader:      &mockUserReader{err: assert.AnError},
			wantEmailCount:  0,
			wantInviteCount: 1,
			wantInviterName: "",
		},
		{
			name:            "non-LFID member with no createdBy — inviter name is empty",
			msgData:         buildMemberCreatedPayload(t, nonLFIDMember),
			emailSender:     &mockEmailSender{},
			inviteSender:    &mockInviteSender{},
			wantEmailCount:  0,
			wantInviteCount: 1,
			wantInviterName: "",
		},
		{
			name:            "non-LFID auditor member — invite sent with Member role",
			msgData:         buildMemberCreatedPayload(t, nonLFIDAuditor),
			emailSender:     &mockEmailSender{},
			inviteSender:    &mockInviteSender{},
			wantEmailCount:  0,
			wantInviteCount: 1,
			wantInviteRole:  "Member",
		},
		{
			name:            "non-LFID auditor member lowercase role — invite sent with Member role",
			msgData:         buildMemberCreatedPayload(t, nonLFIDAuditorLower),
			emailSender:     &mockEmailSender{},
			inviteSender:    &mockInviteSender{},
			wantEmailCount:  0,
			wantInviteCount: 1,
			wantInviteRole:  "Member",
		},
		{
			name: "member without email — no notification sent",
			msgData: buildMemberCreatedPayload(t, &model.CommitteeMember{
				CommitteeMemberBase: model.CommitteeMemberBase{
					Username:      "noemail",
					CommitteeUID:  "committee-1",
					CommitteeName: "TSC Committee",
					Role:          model.CommitteeMemberRole{Name: "writer"},
				},
			}),
			emailSender:     &mockEmailSender{},
			inviteSender:    &mockInviteSender{},
			wantEmailCount:  0,
			wantInviteCount: 0,
		},
		{
			name:            "LFID member — email send error — handler still returns nil",
			msgData:         buildMemberCreatedPayload(t, lfidMember),
			emailSender:     &mockEmailSender{retErr: assert.AnError},
			inviteSender:    &mockInviteSender{},
			wantEmailCount:  1,
			wantInviteCount: 0,
		},
		{
			name:            "non-LFID member — invite send error — handler still returns nil",
			msgData:         buildMemberCreatedPayload(t, nonLFIDMember),
			emailSender:     &mockEmailSender{},
			inviteSender:    &mockInviteSender{retErr: assert.AnError},
			wantEmailCount:  0,
			wantInviteCount: 1,
		},
		{
			name:            "invalid JSON — handler returns nil",
			msgData:         []byte("not json"),
			emailSender:     &mockEmailSender{},
			inviteSender:    &mockInviteSender{},
			wantEmailCount:  0,
			wantInviteCount: 0,
		},
		{
			name:             "no email sender and no invite sender — LFID member skipped",
			msgData:          buildMemberCreatedPayload(t, lfidMember),
			omitEmailSender:  true,
			omitInviteSender: true,
			wantEmailCount:   0,
			wantInviteCount:  0,
		},
		{
			name:             "no invite sender — non-LFID member skipped",
			msgData:          buildMemberCreatedPayload(t, nonLFIDMember),
			emailSender:      &mockEmailSender{},
			omitInviteSender: true,
			wantEmailCount:   0,
			wantInviteCount:  0,
		},
		{
			name:            "LFID member with skip_notification — no email sent",
			msgData:         buildMemberCreatedPayload(t, lfidMember, true),
			emailSender:     &mockEmailSender{},
			inviteSender:    &mockInviteSender{},
			wantEmailCount:  0,
			wantInviteCount: 0,
		},
		{
			name:            "non-LFID member with skip_notification — no invite sent",
			msgData:         buildMemberCreatedPayload(t, nonLFIDMember, true),
			emailSender:     &mockEmailSender{},
			inviteSender:    &mockInviteSender{},
			wantEmailCount:  0,
			wantInviteCount: 0,
		},
		{
			name:                    "non-LFID member — LFID lookup succeeds — RecipientHasAccount true",
			msgData:                 buildMemberCreatedPayload(t, nonLFIDMember),
			emailSender:             &mockEmailSender{},
			inviteSender:            &mockInviteSender{},
			userReader:              &mockUserReader{username: "bob-lfid"},
			wantEmailCount:          0,
			wantInviteCount:         1,
			wantRecipientHasAccount: true,
		},
		{
			name:                    "non-LFID member — LFID lookup fails — RecipientHasAccount false, invite still sent",
			msgData:                 buildMemberCreatedPayload(t, nonLFIDMember),
			emailSender:             &mockEmailSender{},
			inviteSender:            &mockInviteSender{},
			userReader:              &mockUserReader{usernameByEmailErr: assert.AnError},
			wantEmailCount:          0,
			wantInviteCount:         1,
			wantRecipientHasAccount: false,
		},
		{
			name: "non-LFID member — absence confirmed during addition — no account lookup",
			msgData: buildMemberCreatedPayloadWithOpts(t, emailOnlyMember, buildMemberCreatedPayloadOpts{
				recipientAccountAbsent: true,
			}),
			emailSender:             &mockEmailSender{},
			inviteSender:            &mockInviteSender{},
			userReader:              &mockUserReader{username: "first-last"},
			wantEmailCount:          0,
			wantInviteCount:         1,
			wantRecipientHasAccount: false,
			wantUsernameLookups:     new(int32),
		},
		{
			name:                    "non-LFID member — absence not confirmed — account looked up",
			msgData:                 buildMemberCreatedPayload(t, emailOnlyMember),
			emailSender:             &mockEmailSender{},
			inviteSender:            &mockInviteSender{},
			userReader:              &mockUserReader{username: "first-last"},
			wantEmailCount:          0,
			wantInviteCount:         1,
			wantRecipientHasAccount: true,
			wantUsernameLookups:     new(int32(1)),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var emailSender port.EmailSender
			if !tt.omitEmailSender {
				emailSender = tt.emailSender
			}
			var inviteSender port.InviteSender
			if !tt.omitInviteSender {
				inviteSender = tt.inviteSender
			}
			var userReader port.UserReader
			if tt.userReader != nil {
				userReader = tt.userReader
			}
			h := NewCommitteeNotificationHandler(nil, nil, nil, emailSender, inviteSender, userReader, nil, "https://app.dev.lfx.dev", nil)

			msg := newMockTransportMessenger(constants.CommitteeMemberCreatedSubject, tt.msgData)
			resp, err := h.HandleCommitteeMemberCreated(context.Background(), msg)

			assert.NoError(t, err)
			assert.Nil(t, resp)

			if tt.emailSender != nil {
				assert.Len(t, tt.emailSender.calls, tt.wantEmailCount, "email call count")
				if tt.wantEmailCount > 0 {
					assert.Equal(t, "alice@example.com", tt.emailSender.calls[0].To)
					assert.Contains(t, tt.emailSender.calls[0].Subject, "TSC Committee")
					assert.Contains(t, tt.emailSender.calls[0].HTML, "Alice Smith")
					assert.Contains(t, tt.emailSender.calls[0].HTML, "https://app.dev.lfx.dev/project/groups/committee-1")
					if tt.wantEmailInviterName != "" {
						assert.Contains(t, tt.emailSender.calls[0].HTML, tt.wantEmailInviterName, "inviter name in email HTML")
					}
				}
			}
			if tt.inviteSender != nil {
				assert.Len(t, tt.inviteSender.calls, tt.wantInviteCount, "invite call count")
				if tt.wantInviteCount > 0 {
					req := tt.inviteSender.calls[0]
					if assert.NotNil(t, req.Resource, "Resource must be set") {
						assert.Equal(t, "committee-1", req.Resource.UID)
						assert.Equal(t, "TSC Committee", req.Resource.Name)
						assert.Equal(t, "group", req.Resource.Type)
					}
					assert.Contains(t, req.ReturnURL, "committee-1")
					if tt.wantInviteRole != "" {
						assert.Equal(t, tt.wantInviteRole, req.Role, "invite role")
					}
					// Verify inviter name: never a multi-word placeholder that would be
					// split to a single letter by the invite-service firstName() helper.
					if req.Inviter != nil {
						assert.Equal(t, tt.wantInviterName, req.Inviter.Name, "inviter name")
					} else {
						assert.Equal(t, tt.wantInviterName, "", "inviter name (nil Inviter)")
					}
					assert.Equal(t, tt.wantRecipientHasAccount, req.RecipientHasAccount, "RecipientHasAccount")
				}
			}
			if tt.wantUsernameLookups != nil {
				assert.Equal(t, *tt.wantUsernameLookups, tt.userReader.usernameByEmailCalls.Load(), "UsernameByEmail calls")
			}
		})
	}
}

func TestHandleCommitteeSettingsUpdated(t *testing.T) {
	alice := model.CommitteeUser{Username: "alice", Email: "alice@example.com", Name: "Alice"}
	bob := model.CommitteeUser{Username: "bob", Email: "bob@example.com", Name: "Bob"}
	noemail := model.CommitteeUser{Username: "noemail"}
	noLFIDUser := model.CommitteeUser{Email: "nolfid@example.com", Name: "No LFID User"}

	base := &model.CommitteeSettingsUpdateEventData{
		CommitteeUID:  "committee-1",
		CommitteeName: "TSC Committee",
	}

	tests := []struct {
		name                    string
		oldWriters              []model.CommitteeUser
		newWriters              []model.CommitteeUser
		oldAuditors             []model.CommitteeUser
		newAuditors             []model.CommitteeUser
		updatedBy               string
		userReader              *mockUserReader
		omitEmailSender         bool
		inviteSender            *mockInviteSender
		omitInviteSender        bool
		invalidJSON             bool
		wantSendCount           int
		wantInviteCount         int
		wantInviteRole          string
		wantInviterName         string
		wantInviteInviterName   *string
		wantRecipientHasAccount bool
	}{
		{
			name:          "new writer added — one email sent with Writer role",
			newWriters:    []model.CommitteeUser{alice},
			wantSendCount: 1,
		},
		{
			name:          "new auditor added — one email sent with Auditor role",
			newAuditors:   []model.CommitteeUser{alice},
			wantSendCount: 1,
		},
		{
			name:          "writer and auditor both added — two emails sent",
			newWriters:    []model.CommitteeUser{alice},
			newAuditors:   []model.CommitteeUser{bob},
			wantSendCount: 2,
		},
		{
			name:          "same user in both writer and auditor — deduplicated to one email",
			newWriters:    []model.CommitteeUser{alice},
			newAuditors:   []model.CommitteeUser{alice},
			wantSendCount: 1,
		},
		{
			name:          "writer already existed — no email sent",
			oldWriters:    []model.CommitteeUser{alice},
			newWriters:    []model.CommitteeUser{alice},
			wantSendCount: 0,
		},
		{
			name:          "new user has no email — no email sent",
			newWriters:    []model.CommitteeUser{noemail},
			wantSendCount: 0,
		},
		{
			name:          "new user has no stored email — skipped even if user reader is configured",
			newWriters:    []model.CommitteeUser{noemail},
			userReader:    &mockUserReader{primaryEmail: "noemail@example.com"},
			wantSendCount: 0,
		},
		{
			name:            "no email sender configured — no email sent",
			newWriters:      []model.CommitteeUser{alice},
			omitEmailSender: true,
			wantSendCount:   0,
		},
		{
			name:          "invalid JSON — returns nil without panic",
			invalidJSON:   true,
			wantSendCount: 0,
		},
		{
			name:            "user reader returns full name — used as inviter name",
			newWriters:      []model.CommitteeUser{alice},
			updatedBy:       "johndoe",
			userReader:      &mockUserReader{meta: &model.UserMetadata{Name: "John Doe"}},
			wantSendCount:   1,
			wantInviterName: "John Doe",
		},
		{
			name:            "user reader returns given+family name — combined as inviter name",
			newWriters:      []model.CommitteeUser{alice},
			updatedBy:       "johndoe",
			userReader:      &mockUserReader{meta: &model.UserMetadata{GivenName: "John", FamilyName: "Doe"}},
			wantSendCount:   1,
			wantInviterName: "John Doe",
		},
		{
			name:            "user reader returns empty metadata — falls back to committee administrator",
			newWriters:      []model.CommitteeUser{alice},
			updatedBy:       "johndoe",
			userReader:      &mockUserReader{meta: &model.UserMetadata{}},
			wantSendCount:   1,
			wantInviterName: "A committee administrator",
		},
		{
			name:            "no user reader — falls back to committee administrator",
			newWriters:      []model.CommitteeUser{alice},
			updatedBy:       "johndoe",
			wantSendCount:   1,
			wantInviterName: "A committee administrator",
		},
		{
			name:            "updatedBy empty — falls back to committee administrator",
			newWriters:      []model.CommitteeUser{alice},
			updatedBy:       "",
			wantSendCount:   1,
			wantInviterName: "A committee administrator",
		},
		{
			name:            "non-LFID writer added — invite sent with Manage role",
			newWriters:      []model.CommitteeUser{noLFIDUser},
			omitEmailSender: true,
			inviteSender:    &mockInviteSender{},
			wantSendCount:   0,
			wantInviteCount: 1,
			wantInviteRole:  string(inviteapi.InviteRoleManage),
		},
		{
			name:            "non-LFID auditor added — invite sent with View role",
			newAuditors:     []model.CommitteeUser{noLFIDUser},
			omitEmailSender: true,
			inviteSender:    &mockInviteSender{},
			wantSendCount:   0,
			wantInviteCount: 1,
			wantInviteRole:  string(inviteapi.InviteRoleView),
		},
		{
			name:             "no invite sender — non-LFID writer skipped",
			newWriters:       []model.CommitteeUser{noLFIDUser},
			omitEmailSender:  true,
			omitInviteSender: true,
			wantSendCount:    0,
			wantInviteCount:  0,
		},
		{
			name:            "non-LFID user in both writer and auditor — deduplicated to one invite",
			newWriters:      []model.CommitteeUser{noLFIDUser},
			newAuditors:     []model.CommitteeUser{noLFIDUser},
			omitEmailSender: true,
			inviteSender:    &mockInviteSender{},
			wantSendCount:   0,
			wantInviteCount: 1,
		},
		{
			name:            "non-LFID writer already existed — no invite sent",
			oldWriters:      []model.CommitteeUser{noLFIDUser},
			newWriters:      []model.CommitteeUser{noLFIDUser},
			omitEmailSender: true,
			inviteSender:    &mockInviteSender{},
			wantSendCount:   0,
			wantInviteCount: 0,
		},
		{
			name:                  "non-LFID writer — invite inviter name from user reader",
			newWriters:            []model.CommitteeUser{noLFIDUser},
			updatedBy:             "admin-principal",
			userReader:            &mockUserReader{meta: &model.UserMetadata{Name: "Jane Admin"}},
			omitEmailSender:       true,
			inviteSender:          &mockInviteSender{},
			wantSendCount:         0,
			wantInviteCount:       1,
			wantInviteRole:        string(inviteapi.InviteRoleManage),
			wantInviteInviterName: strPtr("Jane Admin"),
		},
		{
			name:                  "non-LFID writer — invite inviter name empty when lookup fails",
			newWriters:            []model.CommitteeUser{noLFIDUser},
			updatedBy:             "admin-principal",
			userReader:            &mockUserReader{err: assert.AnError},
			omitEmailSender:       true,
			inviteSender:          &mockInviteSender{},
			wantSendCount:         0,
			wantInviteCount:       1,
			wantInviteInviterName: strPtr(""),
		},
		{
			name:                  "non-LFID writer — invite inviter name empty when no updatedBy",
			newWriters:            []model.CommitteeUser{noLFIDUser},
			updatedBy:             "",
			omitEmailSender:       true,
			inviteSender:          &mockInviteSender{},
			wantSendCount:         0,
			wantInviteCount:       1,
			wantInviteInviterName: strPtr(""),
		},
		{
			name:                    "non-LFID writer — LFID lookup succeeds — RecipientHasAccount true",
			newWriters:              []model.CommitteeUser{noLFIDUser},
			omitEmailSender:         true,
			inviteSender:            &mockInviteSender{},
			userReader:              &mockUserReader{username: "nolfid-lfid"},
			wantSendCount:           0,
			wantInviteCount:         1,
			wantRecipientHasAccount: true,
		},
		{
			name:                    "non-LFID writer — LFID lookup fails — RecipientHasAccount false, invite still sent",
			newWriters:              []model.CommitteeUser{noLFIDUser},
			omitEmailSender:         true,
			inviteSender:            &mockInviteSender{},
			userReader:              &mockUserReader{usernameByEmailErr: assert.AnError},
			wantSendCount:           0,
			wantInviteCount:         1,
			wantRecipientHasAccount: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sender := &mockEmailSender{}
			var emailSender port.EmailSender
			if !tt.omitEmailSender {
				emailSender = sender
			}
			var inviteSender port.InviteSender
			if !tt.omitInviteSender && tt.inviteSender != nil {
				inviteSender = tt.inviteSender
			}
			var userReader port.UserReader
			if tt.userReader != nil {
				userReader = tt.userReader
			}
			h := NewCommitteeNotificationHandler(nil, nil, nil, emailSender, inviteSender, userReader, nil, "https://app.dev.lfx.dev", nil)

			var payload []byte
			if tt.invalidJSON {
				payload = []byte("not json")
			} else {
				d := *base
				d.OldSettings = &model.CommitteeSettings{Writers: tt.oldWriters, Auditors: tt.oldAuditors}
				d.Settings = &model.CommitteeSettings{Writers: tt.newWriters, Auditors: tt.newAuditors}
				d.UpdatedBy = tt.updatedBy
				payload = buildSettingsUpdatedPayload(t, &d)
			}

			msg := newMockTransportMessenger(constants.CommitteeSettingsUpdatedSubject, payload)
			resp, err := h.HandleCommitteeSettingsUpdated(context.Background(), msg)

			assert.NoError(t, err)
			assert.Nil(t, resp)
			assert.Len(t, sender.calls, tt.wantSendCount)
			if tt.wantSendCount > 0 {
				assert.Contains(t, sender.calls[0].HTML, "https://app.dev.lfx.dev/project/groups/committee-1")
				assert.Contains(t, sender.calls[0].Subject, "TSC Committee")
			}
			// Verify correct display role labels in email content (Writer→Manage, Auditor→View)
			if tt.name == "new writer added — one email sent with Writer role" {
				assert.Contains(t, sender.calls[0].HTML, "Manage")
			}
			if tt.name == "new auditor added — one email sent with Auditor role" {
				assert.Contains(t, sender.calls[0].HTML, "View")
			}
			if tt.wantInviterName != "" {
				assert.Contains(t, sender.calls[0].HTML, tt.wantInviterName)
			}
			if tt.inviteSender != nil {
				tt.inviteSender.mu.Lock()
				inviteCalls := make([]inviteapi.SendInviteRequest, len(tt.inviteSender.calls))
				copy(inviteCalls, tt.inviteSender.calls)
				tt.inviteSender.mu.Unlock()
				assert.Len(t, inviteCalls, tt.wantInviteCount, "invite call count")
				if tt.wantInviteCount > 0 && tt.wantInviteRole != "" {
					assert.Equal(t, tt.wantInviteRole, inviteCalls[0].Role, "invite role")
				}
				if tt.wantInviteCount > 0 && tt.wantInviteInviterName != nil {
					if inviteCalls[0].Inviter != nil {
						assert.Equal(t, *tt.wantInviteInviterName, inviteCalls[0].Inviter.Name, "invite inviter name")
					} else {
						assert.Equal(t, "", *tt.wantInviteInviterName, "invite inviter name (nil Inviter)")
					}
				}
				if tt.wantInviteCount > 0 {
					assert.Equal(t, tt.wantRecipientHasAccount, inviteCalls[0].RecipientHasAccount, "RecipientHasAccount")
				}
			}
		})
	}
}

func TestBuildCommitteeURL(t *testing.T) {
	assert.Equal(t, "https://app.dev.lfx.dev/project/groups/abc-123", buildCommitteeURL("https://app.dev.lfx.dev", "abc-123"))
	assert.Equal(t, "https://app.dev.lfx.dev/project/groups/abc-123", buildCommitteeURL("https://app.dev.lfx.dev/", "abc-123"))
}

func TestDiffNewCommitteeUsers(t *testing.T) {
	alice := model.CommitteeUser{Username: "alice"}
	bob := model.CommitteeUser{Username: "bob"}
	noLFID := model.CommitteeUser{Email: "nolfid@example.com"}
	noLFID2 := model.CommitteeUser{Email: "other@example.com"}

	// LFID users: diff by Username
	got := diffNewCommitteeUsers([]model.CommitteeUser{alice}, []model.CommitteeUser{alice, bob})
	assert.Equal(t, []model.CommitteeUser{bob}, got)

	got = diffNewCommitteeUsers(nil, []model.CommitteeUser{alice})
	assert.Equal(t, []model.CommitteeUser{alice}, got)

	got = diffNewCommitteeUsers([]model.CommitteeUser{alice}, []model.CommitteeUser{alice})
	assert.Empty(t, got)

	// Non-LFID users: diff by Email
	got = diffNewCommitteeUsers([]model.CommitteeUser{noLFID}, []model.CommitteeUser{noLFID, noLFID2})
	assert.Equal(t, []model.CommitteeUser{noLFID2}, got)

	got = diffNewCommitteeUsers([]model.CommitteeUser{noLFID}, []model.CommitteeUser{noLFID})
	assert.Empty(t, got, "non-LFID user already in old list should not appear as new")

	// Email normalization: different casing/whitespace must not produce a duplicate.
	noLFIDUpper := model.CommitteeUser{Email: "  NOLFID@EXAMPLE.COM  "}
	got = diffNewCommitteeUsers([]model.CommitteeUser{noLFID}, []model.CommitteeUser{noLFIDUpper})
	assert.Empty(t, got, "email match should be case- and whitespace-insensitive")
}

func buildMemberDeletedPayload(t *testing.T, member *model.CommitteeMember) []byte {
	t.Helper()
	return buildMemberDeletedPayloadWithSkip(t, member, false)
}

func buildMemberDeletedPayloadWithSkip(t *testing.T, member *model.CommitteeMember, skipNotification bool) []byte {
	t.Helper()
	event := model.CommitteeEvent{}
	built, err := event.Build(context.Background(), model.ResourceCommitteeMember, model.ActionDeleted, &model.CommitteeMemberDeletedEventData{
		CommitteeMember:  member,
		SkipNotification: skipNotification,
	})
	require.NoError(t, err)
	data, err := json.Marshal(built)
	require.NoError(t, err)
	return data
}

func TestHandleCommitteeMemberDeleted(t *testing.T) {
	lfidMember := &model.CommitteeMember{
		CommitteeMemberBase: model.CommitteeMemberBase{
			UID:           "member-uid-1",
			Username:      "alice_lfid",
			Email:         "alice@example.com",
			FirstName:     "Alice",
			LastName:      "Smith",
			CommitteeUID:  "committee-1",
			CommitteeName: "TSC Committee",
			Role:          model.CommitteeMemberRole{Name: "Member"},
		},
	}
	nonLFIDMember := &model.CommitteeMember{
		CommitteeMemberBase: model.CommitteeMemberBase{
			UID:           "member-uid-2",
			Email:         "bob@example.com",
			FirstName:     "Bob",
			LastName:      "Jones",
			CommitteeUID:  "committee-1",
			CommitteeName: "TSC Committee",
		},
	}

	tests := []struct {
		name            string
		msgData         []byte
		omitEmailSender bool
		emailSenderErr  error
		wantEmailCount  int
	}{
		{
			name:           "LF member deleted — removal email sent",
			msgData:        buildMemberDeletedPayload(t, lfidMember),
			wantEmailCount: 1,
		},
		{
			name:           "non-LF member deleted — no email sent",
			msgData:        buildMemberDeletedPayload(t, nonLFIDMember),
			wantEmailCount: 0,
		},
		{
			name: "LF member without email — no email sent",
			msgData: buildMemberDeletedPayload(t, &model.CommitteeMember{
				CommitteeMemberBase: model.CommitteeMemberBase{
					Username:      "alice_lfid",
					CommitteeUID:  "committee-1",
					CommitteeName: "TSC Committee",
				},
			}),
			wantEmailCount: 0,
		},
		{
			name:            "no email sender configured — no email sent",
			msgData:         buildMemberDeletedPayload(t, lfidMember),
			omitEmailSender: true,
			wantEmailCount:  0,
		},
		{
			name:           "email send error — handler returns nil (best-effort)",
			msgData:        buildMemberDeletedPayload(t, lfidMember),
			emailSenderErr: assert.AnError,
			wantEmailCount: 1,
		},
		{
			name:           "skip_notification set — no email sent",
			msgData:        buildMemberDeletedPayloadWithSkip(t, lfidMember, true),
			wantEmailCount: 0,
		},
		{
			name:           "invalid JSON — handler returns nil without panic",
			msgData:        []byte("not json"),
			wantEmailCount: 0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sender := &mockEmailSender{retErr: tt.emailSenderErr}
			var emailSender port.EmailSender
			if !tt.omitEmailSender {
				emailSender = sender
			}
			h := NewCommitteeNotificationHandler(nil, nil, nil, emailSender, nil, nil, nil, "https://app.dev.lfx.dev", nil)

			msg := newMockTransportMessenger(constants.CommitteeMemberDeletedSubject, tt.msgData)
			resp, err := h.HandleCommitteeMemberDeleted(context.Background(), msg)

			assert.NoError(t, err)
			assert.Nil(t, resp)
			assert.Len(t, sender.calls, tt.wantEmailCount, "email call count")
			if tt.wantEmailCount > 0 {
				assert.Equal(t, "alice@example.com", sender.calls[0].To)
				assert.Contains(t, sender.calls[0].Subject, "TSC Committee")
				assert.Contains(t, sender.calls[0].HTML, "Alice Smith")
				assert.Contains(t, sender.calls[0].HTML, "Member", "previous role in removal email")
			}
		})
	}
}

func TestClassifyCommitteeUsers(t *testing.T) {
	alice := model.CommitteeUser{Username: "alice", Email: "alice@example.com", Name: "Alice"}
	bob := model.CommitteeUser{Username: "bob", Email: "bob@example.com", Name: "Bob"}
	noLFID := model.CommitteeUser{Email: "nolfid@example.com", Name: "No LFID"}

	buildSettings := func(writers, auditors []model.CommitteeUser) *model.CommitteeSettings {
		return &model.CommitteeSettings{Writers: writers, Auditors: auditors}
	}

	t.Run("new user added as writer", func(t *testing.T) {
		changes := classifyCommitteeUsers(buildSettings(nil, nil), buildSettings([]model.CommitteeUser{alice}, nil))
		require.Len(t, changes, 1)
		assert.Equal(t, roleChangeKindAdded, changes[0].kind)
		assert.Equal(t, []string{"Writer"}, changes[0].newRoles)
	})

	t.Run("user added as both writer and auditor — one added entry", func(t *testing.T) {
		changes := classifyCommitteeUsers(buildSettings(nil, nil), buildSettings([]model.CommitteeUser{alice}, []model.CommitteeUser{alice}))
		require.Len(t, changes, 1)
		assert.Equal(t, roleChangeKindAdded, changes[0].kind)
		assert.Equal(t, []string{"Auditor", "Writer"}, changes[0].newRoles)
	})

	t.Run("writer swapped to auditor — one updated entry", func(t *testing.T) {
		changes := classifyCommitteeUsers(buildSettings([]model.CommitteeUser{alice}, nil), buildSettings(nil, []model.CommitteeUser{alice}))
		require.Len(t, changes, 1)
		assert.Equal(t, roleChangeKindUpdated, changes[0].kind)
		assert.Equal(t, []string{"Auditor"}, changes[0].newRoles)
	})

	t.Run("user gained additional role — one updated entry", func(t *testing.T) {
		changes := classifyCommitteeUsers(buildSettings([]model.CommitteeUser{alice}, nil), buildSettings([]model.CommitteeUser{alice}, []model.CommitteeUser{alice}))
		require.Len(t, changes, 1)
		assert.Equal(t, roleChangeKindUpdated, changes[0].kind)
		assert.Equal(t, []string{"Auditor", "Writer"}, changes[0].newRoles)
	})

	t.Run("user lost one of two roles — one updated entry", func(t *testing.T) {
		changes := classifyCommitteeUsers(buildSettings([]model.CommitteeUser{alice}, []model.CommitteeUser{alice}), buildSettings([]model.CommitteeUser{alice}, nil))
		require.Len(t, changes, 1)
		assert.Equal(t, roleChangeKindUpdated, changes[0].kind)
		assert.Equal(t, []string{"Writer"}, changes[0].newRoles)
	})

	t.Run("user fully removed — one removed entry", func(t *testing.T) {
		changes := classifyCommitteeUsers(buildSettings([]model.CommitteeUser{alice}, nil), buildSettings(nil, nil))
		require.Len(t, changes, 1)
		assert.Equal(t, roleChangeKindRemoved, changes[0].kind)
		assert.Empty(t, changes[0].newRoles)
	})

	t.Run("unchanged user — no entry", func(t *testing.T) {
		changes := classifyCommitteeUsers(buildSettings([]model.CommitteeUser{alice}, nil), buildSettings([]model.CommitteeUser{alice}, nil))
		assert.Empty(t, changes)
	})

	t.Run("multiple users with different outcomes", func(t *testing.T) {
		old := buildSettings([]model.CommitteeUser{alice}, []model.CommitteeUser{bob})
		new := buildSettings([]model.CommitteeUser{alice, noLFID}, nil)
		changes := classifyCommitteeUsers(old, new)
		// alice: Writer in both → no change; bob: Auditor removed; noLFID: added as Writer
		require.Len(t, changes, 2)
		kinds := map[roleChangeKind]bool{}
		for _, c := range changes {
			kinds[c.kind] = true
		}
		assert.True(t, kinds[roleChangeKindAdded], "noLFID should be added")
		assert.True(t, kinds[roleChangeKindRemoved], "bob should be removed")
	})

	t.Run("nil old settings — all users added", func(t *testing.T) {
		changes := classifyCommitteeUsers(nil, buildSettings([]model.CommitteeUser{alice}, nil))
		require.Len(t, changes, 1)
		assert.Equal(t, roleChangeKindAdded, changes[0].kind)
	})
}

func TestHandleCommitteeSettingsUpdatedRoleChanges(t *testing.T) {
	alice := model.CommitteeUser{Username: "alice", Email: "alice@example.com", Name: "Alice"}
	noLFID := model.CommitteeUser{Email: "nolfid@example.com", Name: "No LFID"}

	base := &model.CommitteeSettingsUpdateEventData{
		CommitteeUID:  "committee-1",
		CommitteeName: "TSC Committee",
	}

	tests := []struct {
		name            string
		oldWriters      []model.CommitteeUser
		oldAuditors     []model.CommitteeUser
		newWriters      []model.CommitteeUser
		newAuditors     []model.CommitteeUser
		wantEmailCount  int
		wantInviteCount int
		wantInviteRole  string
		subjectContains string
		htmlContains    string
	}{
		{
			name:            "LF user: writer swapped to auditor — role updated email",
			oldWriters:      []model.CommitteeUser{alice},
			newAuditors:     []model.CommitteeUser{alice},
			wantEmailCount:  1,
			subjectContains: "updated your role",
			htmlContains:    "View", // Auditor → View display name
		},
		{
			// Gaining Auditor on top of Writer collapses to the same effective display role
			// ("Manage" supersedes "View"), so no email is sent — effective access is unchanged.
			name:            "LF user: gained auditor on top of writer — no email (effective role unchanged)",
			oldWriters:      []model.CommitteeUser{alice},
			newWriters:      []model.CommitteeUser{alice},
			newAuditors:     []model.CommitteeUser{alice},
			wantEmailCount:  0,
			wantInviteCount: 0,
		},
		{
			// Losing Auditor while keeping Writer: old=Writer+Auditor→["Manage"], new=Writer→["Manage"].
			// Effective display role is unchanged so no email is sent.
			name:            "LF user: lost auditor but kept writer — no email (effective role unchanged)",
			oldWriters:      []model.CommitteeUser{alice},
			oldAuditors:     []model.CommitteeUser{alice},
			newWriters:      []model.CommitteeUser{alice},
			wantEmailCount:  0,
			wantInviteCount: 0,
		},
		{
			// Losing Writer while keeping Auditor: old=Writer+Auditor→["Manage"], new=Auditor→["View"].
			// Effective role changed from Manage to View, so an update email is sent.
			name:            "LF user: lost writer but kept auditor — role updated email",
			oldWriters:      []model.CommitteeUser{alice},
			oldAuditors:     []model.CommitteeUser{alice},
			newAuditors:     []model.CommitteeUser{alice},
			wantEmailCount:  1,
			subjectContains: "updated your role",
			htmlContains:    "View", // new effective role
		},
		{
			name:            "LF user: fully removed — removal email",
			oldWriters:      []model.CommitteeUser{alice},
			wantEmailCount:  1,
			subjectContains: "removed you from",
		},
		{
			name:            "non-LF user: fully removed — no email, no invite",
			oldWriters:      []model.CommitteeUser{noLFID},
			wantEmailCount:  0,
			wantInviteCount: 0,
		},
		{
			name:            "non-LF user: writer swapped to auditor — re-invite with View role",
			oldWriters:      []model.CommitteeUser{noLFID},
			newAuditors:     []model.CommitteeUser{noLFID},
			wantEmailCount:  0,
			wantInviteCount: 1,
			wantInviteRole:  string(inviteapi.InviteRoleView),
		},
		{
			// When the scrub clears Username, classifyCommitteeUsers sees the old
			// username-keyed entry as removed and the new email-keyed entry as added.
			// wasInvitedInOldSettings must suppress the invite for the "added" entry
			// because the email was already present in old settings (as an LFID user).
			name:            "LF user: username cleared by scrub — removal email sent, no re-invite",
			oldWriters:      []model.CommitteeUser{alice},
			newWriters:      []model.CommitteeUser{{Username: "", Email: alice.Email, Name: alice.Name}},
			wantEmailCount:  1, // removal email for the username-keyed entry that disappeared
			wantInviteCount: 0, // email-only "added" entry must NOT trigger a re-invite
			subjectContains: "removed you from",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sender := &mockEmailSender{}
			inviter := &mockInviteSender{}
			h := NewCommitteeNotificationHandler(nil, nil, nil, sender, inviter, nil, nil, "https://app.dev.lfx.dev", nil)

			d := *base
			d.OldSettings = &model.CommitteeSettings{Writers: tt.oldWriters, Auditors: tt.oldAuditors}
			d.Settings = &model.CommitteeSettings{Writers: tt.newWriters, Auditors: tt.newAuditors}
			payload := buildSettingsUpdatedPayload(t, &d)

			msg := newMockTransportMessenger(constants.CommitteeSettingsUpdatedSubject, payload)
			resp, err := h.HandleCommitteeSettingsUpdated(context.Background(), msg)

			assert.NoError(t, err)
			assert.Nil(t, resp)
			assert.Len(t, sender.calls, tt.wantEmailCount, "email call count")
			if tt.wantEmailCount > 0 && tt.subjectContains != "" {
				assert.Contains(t, sender.calls[0].Subject, tt.subjectContains, "email subject")
			}
			if tt.wantEmailCount > 0 && tt.htmlContains != "" {
				assert.Contains(t, sender.calls[0].HTML, tt.htmlContains, "email HTML content")
			}

			inviter.mu.Lock()
			inviteCount := len(inviter.calls)
			var inviteRole string
			if inviteCount > 0 {
				inviteRole = inviter.calls[0].Role
			}
			inviter.mu.Unlock()
			assert.Equal(t, tt.wantInviteCount, inviteCount, "invite call count")
			if tt.wantInviteRole != "" {
				assert.Equal(t, tt.wantInviteRole, inviteRole, "invite role")
			}
		})
	}
}

func TestHandleInviteAccepted(t *testing.T) {
	ctx := context.Background()

	const inviteUID = "inv-abc"
	const username = "newuser"
	const committee1UID = "committee-1"
	const committee2UID = "committee-2"
	const writerEmail = "writer@example.com"
	const auditorEmail = "auditor@example.com"
	const memberEmail = "member@example.com"

	makeEvent := func(invUID, acceptedBy, recipientEmail, role string) []byte {
		event := inviteapi.InviteServiceAcceptedEvent{Invite: inviteapi.Invite{
			UID:        invUID,
			AcceptedBy: acceptedBy,
			Role:       role,
			Recipient:  inviteapi.Recipient{Email: recipientEmail},
		}}
		b, _ := json.Marshal(event)
		return b
	}

	makeEventWithName := func(invUID, acceptedBy, recipientEmail, recipientName, role string) []byte {
		event := inviteapi.InviteServiceAcceptedEvent{Invite: inviteapi.Invite{
			UID:        invUID,
			AcceptedBy: acceptedBy,
			Role:       role,
			Recipient:  inviteapi.Recipient{Email: recipientEmail, Name: recipientName},
		}}
		b, _ := json.Marshal(event)
		return b
	}

	makeCommitteeWithSettings := func(uid string, settings *model.CommitteeSettings) *model.Committee {
		return &model.Committee{
			CommitteeBase:     model.CommitteeBase{UID: uid, ProjectUID: "proj-1", Name: "Test Committee"},
			CommitteeSettings: settings,
		}
	}

	tests := []struct {
		name                  string
		setupRepo             func(*mock.MockRepository)
		userReader            *mockUserReader // optional; wired into handler when non-nil
		spyErr                error
		spyErrs               []error // per-call error queue; takes precedence over spyErr when non-nil
		spyMemberErr          error
		spyMemberErrs         []error
		msgData               []byte
		wantUpdateCalls       int
		wantUpdateMemberCalls int
		validateSettings      func(*testing.T, []*model.CommitteeSettings)
		validateMembers       func(*testing.T, []*model.CommitteeMember)
		validatePublisher     func(*testing.T, *spyCommitteePublisher)
	}{
		{
			name: "malformed payload — no update called",
			setupRepo: func(r *mock.MockRepository) {
				r.AddCommittee(makeCommitteeWithSettings(committee1UID,
					&model.CommitteeSettings{UID: committee1UID, Writers: []model.CommitteeUser{{Email: writerEmail}}}))
			},
			msgData:         []byte("not json"),
			wantUpdateCalls: 0,
		},
		{
			name: "missing uid — discarded",
			setupRepo: func(r *mock.MockRepository) {
				r.AddCommittee(makeCommitteeWithSettings(committee1UID,
					&model.CommitteeSettings{UID: committee1UID, Writers: []model.CommitteeUser{{Email: writerEmail}}}))
			},
			msgData:         makeEvent("", username, writerEmail, string(inviteapi.InviteRoleManage)),
			wantUpdateCalls: 0,
		},
		{
			name: "missing accepted_by — discarded",
			setupRepo: func(r *mock.MockRepository) {
				r.AddCommittee(makeCommitteeWithSettings(committee1UID,
					&model.CommitteeSettings{UID: committee1UID, Writers: []model.CommitteeUser{{Email: writerEmail}}}))
			},
			msgData:         makeEvent(inviteUID, "", writerEmail, string(inviteapi.InviteRoleManage)),
			wantUpdateCalls: 0,
		},
		{
			name: "happy path — enriches Writer entries across matching committees",
			setupRepo: func(r *mock.MockRepository) {
				// Two committees both have an email-only Writer entry.
				r.AddCommittee(makeCommitteeWithSettings(committee1UID,
					&model.CommitteeSettings{UID: committee1UID, Writers: []model.CommitteeUser{{Email: writerEmail}}}))
				r.AddCommittee(makeCommitteeWithSettings(committee2UID,
					&model.CommitteeSettings{UID: committee2UID, Writers: []model.CommitteeUser{{Email: writerEmail}}}))
			},
			msgData:         makeEvent(inviteUID, username, writerEmail, string(inviteapi.InviteRoleManage)),
			wantUpdateCalls: 2,
			validateSettings: func(t *testing.T, captured []*model.CommitteeSettings) {
				for _, s := range captured {
					require.Len(t, s.Writers, 1)
					assert.Equal(t, username, s.Writers[0].Username, "writer should be enriched")
				}
			},
		},
		{
			name: "Manage role invite — enriches Writers and matching members with same email",
			setupRepo: func(r *mock.MockRepository) {
				r.AddCommittee(makeCommitteeWithSettings(committee1UID,
					&model.CommitteeSettings{UID: committee1UID, Writers: []model.CommitteeUser{{Email: writerEmail}}}))
				r.AddCommitteeMember(committee1UID, &model.CommitteeMember{
					CommitteeMemberBase: model.CommitteeMemberBase{
						UID:          "member-writer",
						CommitteeUID: committee1UID,
						Email:        writerEmail,
					},
				})
			},
			msgData:               makeEvent(inviteUID, username, writerEmail, string(inviteapi.InviteRoleManage)),
			wantUpdateCalls:       1,
			wantUpdateMemberCalls: 1,
			validateSettings: func(t *testing.T, captured []*model.CommitteeSettings) {
				require.Len(t, captured, 1)
				assert.Equal(t, username, captured[0].Writers[0].Username, "writer should be enriched")
			},
			validateMembers: func(t *testing.T, captured []*model.CommitteeMember) {
				require.Len(t, captured, 1)
				assert.Equal(t, username, captured[0].Username, "member should be enriched for Manage role invite")
			},
		},
		{
			name: "View role invite — enriches Writers, Auditors, and matching members with same email",
			setupRepo: func(r *mock.MockRepository) {
				r.AddCommittee(makeCommitteeWithSettings(committee1UID, &model.CommitteeSettings{
					UID:      committee1UID,
					Writers:  []model.CommitteeUser{{Email: auditorEmail}},
					Auditors: []model.CommitteeUser{{Email: auditorEmail}},
				}))
				r.AddCommitteeMember(committee1UID, &model.CommitteeMember{
					CommitteeMemberBase: model.CommitteeMemberBase{
						UID:          "member-auditor",
						CommitteeUID: committee1UID,
						Email:        auditorEmail,
					},
				})
			},
			msgData:               makeEvent(inviteUID, username, auditorEmail, string(inviteapi.InviteRoleView)),
			wantUpdateCalls:       1,
			wantUpdateMemberCalls: 1,
			validateSettings: func(t *testing.T, captured []*model.CommitteeSettings) {
				require.Len(t, captured, 1)
				s := captured[0]
				assert.Equal(t, username, s.Writers[0].Username, "writer should be enriched")
				assert.Equal(t, username, s.Auditors[0].Username, "auditor should be enriched")
			},
			validateMembers: func(t *testing.T, captured []*model.CommitteeMember) {
				require.Len(t, captured, 1)
				assert.Equal(t, username, captured[0].Username, "member should be enriched for View role invite")
			},
		},
		{
			name: "Member role invite — enriches members, Writers, and Auditors with matching email",
			setupRepo: func(r *mock.MockRepository) {
				r.AddCommittee(makeCommitteeWithSettings(committee1UID, &model.CommitteeSettings{
					UID:      committee1UID,
					Writers:  []model.CommitteeUser{{Email: memberEmail}},
					Auditors: []model.CommitteeUser{{Email: memberEmail}},
				}))
				r.AddCommittee(makeCommitteeWithSettings(committee2UID, &model.CommitteeSettings{
					UID: committee2UID,
				}))
				r.AddCommitteeMember(committee1UID, &model.CommitteeMember{
					CommitteeMemberBase: model.CommitteeMemberBase{
						UID:          "member-1",
						CommitteeUID: committee1UID,
						Email:        memberEmail,
					},
				})
				r.AddCommitteeMember(committee2UID, &model.CommitteeMember{
					CommitteeMemberBase: model.CommitteeMemberBase{
						UID:          "member-2",
						CommitteeUID: committee2UID,
						Email:        memberEmail,
					},
				})
			},
			msgData:               makeEvent(inviteUID, username, memberEmail, string(inviteapi.InviteRoleMember)),
			wantUpdateCalls:       1,
			wantUpdateMemberCalls: 2,
			validateSettings: func(t *testing.T, captured []*model.CommitteeSettings) {
				require.Len(t, captured, 1)
				s := captured[0]
				assert.Equal(t, username, s.Writers[0].Username, "writer should be enriched")
				assert.Equal(t, username, s.Auditors[0].Username, "auditor should be enriched")
			},
			validateMembers: func(t *testing.T, captured []*model.CommitteeMember) {
				for _, member := range captured {
					assert.Equal(t, username, member.Username, "member should be enriched")
				}
			},
		},
		{
			name: "unknown invite role — enriches Writers, Auditors, and matching members",
			setupRepo: func(r *mock.MockRepository) {
				r.AddCommittee(makeCommitteeWithSettings(committee1UID, &model.CommitteeSettings{
					UID:      committee1UID,
					Writers:  []model.CommitteeUser{{Email: writerEmail}},
					Auditors: []model.CommitteeUser{{Email: writerEmail}},
				}))
				r.AddCommitteeMember(committee1UID, &model.CommitteeMember{
					CommitteeMemberBase: model.CommitteeMemberBase{
						UID:          "member-unknown-role",
						CommitteeUID: committee1UID,
						Email:        writerEmail,
					},
				})
			},
			msgData:               makeEvent(inviteUID, username, writerEmail, "SomeFutureRole"),
			wantUpdateCalls:       1,
			wantUpdateMemberCalls: 1,
			validateSettings: func(t *testing.T, captured []*model.CommitteeSettings) {
				require.Len(t, captured, 1)
				s := captured[0]
				assert.Equal(t, username, s.Writers[0].Username, "writer should be enriched for unknown role")
				assert.Equal(t, username, s.Auditors[0].Username, "auditor should be enriched for unknown role")
			},
			validateMembers: func(t *testing.T, captured []*model.CommitteeMember) {
				require.Len(t, captured, 1)
				assert.Equal(t, username, captured[0].Username, "member should be enriched for unknown role")
			},
		},
		{
			name: "no matching email in any committee — no update called",
			setupRepo: func(r *mock.MockRepository) {
				r.AddCommittee(makeCommitteeWithSettings(committee1UID,
					&model.CommitteeSettings{UID: committee1UID, Writers: []model.CommitteeUser{{Email: "other@example.com"}}}))
			},
			msgData:         makeEvent(inviteUID, username, writerEmail, string(inviteapi.InviteRoleManage)),
			wantUpdateCalls: 0,
		},
		{
			name: "already-enriched entry (has Username) — not double-enriched",
			setupRepo: func(r *mock.MockRepository) {
				r.AddCommittee(makeCommitteeWithSettings(committee1UID,
					&model.CommitteeSettings{UID: committee1UID, Writers: []model.CommitteeUser{{Email: writerEmail, Username: "already-set"}}}))
			},
			msgData:         makeEvent(inviteUID, username, writerEmail, string(inviteapi.InviteRoleManage)),
			wantUpdateCalls: 0,
		},
		{
			name: "conflict on write — non-conflict error surfaces immediately, no retry",
			setupRepo: func(r *mock.MockRepository) {
				r.AddCommittee(makeCommitteeWithSettings(committee1UID,
					&model.CommitteeSettings{UID: committee1UID, Writers: []model.CommitteeUser{{Email: writerEmail}}}))
			},
			spyErr:          fmt.Errorf("NATS unavailable"),
			msgData:         makeEvent(inviteUID, username, writerEmail, string(inviteapi.InviteRoleManage)),
			wantUpdateCalls: 1,
		},
		{
			name: "conflict on write — retries and succeeds on second attempt",
			setupRepo: func(r *mock.MockRepository) {
				r.AddCommittee(makeCommitteeWithSettings(committee1UID,
					&model.CommitteeSettings{UID: committee1UID, Writers: []model.CommitteeUser{{Email: writerEmail}}}))
			},
			// First UpdateSettings call returns a conflict; second succeeds.
			// GetSettings returns a deep copy each time, so the in-memory enrichment
			// from attempt 1 is not visible on re-read — a genuine second write happens.
			spyErrs:         []error{errs.NewConflict("revision mismatch"), nil},
			msgData:         makeEvent(inviteUID, username, writerEmail, string(inviteapi.InviteRoleManage)),
			wantUpdateCalls: 2,
		},
		{
			name: "member conflict on write — retries and succeeds on second attempt",
			setupRepo: func(r *mock.MockRepository) {
				r.AddCommittee(makeCommitteeWithSettings(committee1UID, &model.CommitteeSettings{UID: committee1UID}))
				r.AddCommitteeMember(committee1UID, &model.CommitteeMember{
					CommitteeMemberBase: model.CommitteeMemberBase{
						UID:          "member-retry",
						CommitteeUID: committee1UID,
						Email:        memberEmail,
					},
				})
			},
			spyMemberErrs:         []error{errs.NewConflict("revision mismatch"), nil},
			msgData:               makeEvent(inviteUID, username, memberEmail, string(inviteapi.InviteRoleMember)),
			wantUpdateCalls:       0,
			wantUpdateMemberCalls: 2,
			validateMembers: func(t *testing.T, captured []*model.CommitteeMember) {
				require.Len(t, captured, 2)
				assert.Equal(t, username, captured[len(captured)-1].Username)
			},
		},
		// ---- Name resolution tests ----
		{
			name: "name from user_metadata.read — member and settings user get metadata name",
			setupRepo: func(r *mock.MockRepository) {
				r.AddCommittee(makeCommitteeWithSettings(committee1UID, &model.CommitteeSettings{
					UID:     committee1UID,
					Writers: []model.CommitteeUser{{Email: writerEmail}},
				}))
				r.AddCommitteeMember(committee1UID, &model.CommitteeMember{
					CommitteeMemberBase: model.CommitteeMemberBase{
						UID:          "member-name-meta",
						CommitteeUID: committee1UID,
						Email:        writerEmail,
					},
				})
			},
			// Metadata supplies structured names; payload name should be ignored.
			userReader: &mockUserReader{meta: &model.UserMetadata{
				Name:       "Jane Smith",
				GivenName:  "Jane",
				FamilyName: "Smith",
			}},
			msgData:               makeEventWithName(inviteUID, username, writerEmail, "Payload Name Ignored", string(inviteapi.InviteRoleManage)),
			wantUpdateCalls:       1,
			wantUpdateMemberCalls: 1,
			validateSettings: func(t *testing.T, captured []*model.CommitteeSettings) {
				require.Len(t, captured, 1)
				require.Len(t, captured[0].Writers, 1)
				assert.Equal(t, username, captured[0].Writers[0].Username)
				assert.Equal(t, "Jane Smith", captured[0].Writers[0].Name, "settings user name should come from metadata")
			},
			validateMembers: func(t *testing.T, captured []*model.CommitteeMember) {
				require.Len(t, captured, 1)
				assert.Equal(t, username, captured[0].Username)
				assert.Equal(t, "Jane", captured[0].FirstName, "member first name should come from metadata GivenName")
				assert.Equal(t, "Smith", captured[0].LastName, "member last name should come from metadata FamilyName")
			},
		},
		{
			name: "name from metadata combined Name only — first/last split from meta.Name, payload ignored",
			setupRepo: func(r *mock.MockRepository) {
				r.AddCommittee(makeCommitteeWithSettings(committee1UID, &model.CommitteeSettings{
					UID:     committee1UID,
					Writers: []model.CommitteeUser{{Email: writerEmail}},
				}))
				r.AddCommitteeMember(committee1UID, &model.CommitteeMember{
					CommitteeMemberBase: model.CommitteeMemberBase{
						UID:          "member-name-meta-only",
						CommitteeUID: committee1UID,
						Email:        writerEmail,
					},
				})
			},
			// Metadata has only a combined Name (no GivenName/FamilyName); first/last must be
			// derived from meta.Name — payload must not bleed through.
			userReader:            &mockUserReader{meta: &model.UserMetadata{Name: "Meta Only"}},
			msgData:               makeEventWithName(inviteUID, username, writerEmail, "Payload Ignored", string(inviteapi.InviteRoleManage)),
			wantUpdateCalls:       1,
			wantUpdateMemberCalls: 1,
			validateSettings: func(t *testing.T, captured []*model.CommitteeSettings) {
				require.Len(t, captured, 1)
				require.Len(t, captured[0].Writers, 1)
				assert.Equal(t, "Meta Only", captured[0].Writers[0].Name, "settings name must come from metadata, not payload")
			},
			validateMembers: func(t *testing.T, captured []*model.CommitteeMember) {
				require.Len(t, captured, 1)
				assert.Equal(t, "Meta", captured[0].FirstName, "first name must be split from meta.Name, not payload")
				assert.Equal(t, "Only", captured[0].LastName, "last name must be split from meta.Name, not payload")
			},
		},
		{
			name: "name fallback to payload — member and settings user get payload name when metadata unavailable",
			setupRepo: func(r *mock.MockRepository) {
				r.AddCommittee(makeCommitteeWithSettings(committee1UID, &model.CommitteeSettings{
					UID:     committee1UID,
					Writers: []model.CommitteeUser{{Email: writerEmail}},
				}))
				r.AddCommitteeMember(committee1UID, &model.CommitteeMember{
					CommitteeMemberBase: model.CommitteeMemberBase{
						UID:          "member-name-payload",
						CommitteeUID: committee1UID,
						Email:        writerEmail,
					},
				})
			},
			// Metadata lookup returns nil (no metadata) — must fall back to Recipient.Name.
			userReader:            &mockUserReader{meta: nil},
			msgData:               makeEventWithName(inviteUID, username, writerEmail, "Alice Wonderland", string(inviteapi.InviteRoleManage)),
			wantUpdateCalls:       1,
			wantUpdateMemberCalls: 1,
			validateSettings: func(t *testing.T, captured []*model.CommitteeSettings) {
				require.Len(t, captured, 1)
				require.Len(t, captured[0].Writers, 1)
				assert.Equal(t, "Alice Wonderland", captured[0].Writers[0].Name, "settings user name should come from payload fallback")
			},
			validateMembers: func(t *testing.T, captured []*model.CommitteeMember) {
				require.Len(t, captured, 1)
				assert.Equal(t, "Alice", captured[0].FirstName, "first name should be split from payload Recipient.Name")
				assert.Equal(t, "Wonderland", captured[0].LastName, "last name should be split from payload Recipient.Name")
			},
		},
		{
			name: "no name from either source — username enriched but name fields left blank",
			setupRepo: func(r *mock.MockRepository) {
				r.AddCommittee(makeCommitteeWithSettings(committee1UID, &model.CommitteeSettings{
					UID:     committee1UID,
					Writers: []model.CommitteeUser{{Email: writerEmail}},
				}))
				r.AddCommitteeMember(committee1UID, &model.CommitteeMember{
					CommitteeMemberBase: model.CommitteeMemberBase{
						UID:          "member-name-none",
						CommitteeUID: committee1UID,
						Email:        writerEmail,
					},
				})
			},
			// No metadata, no payload name — only LFID should be enriched.
			userReader:            &mockUserReader{meta: nil},
			msgData:               makeEventWithName(inviteUID, username, writerEmail, "", string(inviteapi.InviteRoleManage)),
			wantUpdateCalls:       1,
			wantUpdateMemberCalls: 1,
			validateSettings: func(t *testing.T, captured []*model.CommitteeSettings) {
				require.Len(t, captured, 1)
				require.Len(t, captured[0].Writers, 1)
				assert.Equal(t, username, captured[0].Writers[0].Username, "username should still be enriched")
				assert.Empty(t, captured[0].Writers[0].Name, "name should be blank when no source supplies it")
			},
			validateMembers: func(t *testing.T, captured []*model.CommitteeMember) {
				require.Len(t, captured, 1)
				assert.Equal(t, username, captured[0].Username, "username should still be enriched")
				assert.Empty(t, captured[0].FirstName, "first name should be blank when no source supplies it")
				assert.Empty(t, captured[0].LastName, "last name should be blank when no source supplies it")
			},
		},
		{
			name: "existing name on record preserved — not overwritten by metadata",
			setupRepo: func(r *mock.MockRepository) {
				r.AddCommittee(makeCommitteeWithSettings(committee1UID, &model.CommitteeSettings{
					UID:     committee1UID,
					Writers: []model.CommitteeUser{{Email: writerEmail, Name: "Already Set"}},
				}))
				r.AddCommitteeMember(committee1UID, &model.CommitteeMember{
					CommitteeMemberBase: model.CommitteeMemberBase{
						UID:          "member-name-existing",
						CommitteeUID: committee1UID,
						Email:        writerEmail,
						FirstName:    "Already",
						LastName:     "Set",
					},
				})
			},
			// Metadata would supply a different name — existing values must be preserved.
			userReader: &mockUserReader{meta: &model.UserMetadata{
				Name:       "New Name",
				GivenName:  "New",
				FamilyName: "Name",
			}},
			msgData:               makeEventWithName(inviteUID, username, writerEmail, "Payload Name", string(inviteapi.InviteRoleManage)),
			wantUpdateCalls:       1,
			wantUpdateMemberCalls: 1,
			validateSettings: func(t *testing.T, captured []*model.CommitteeSettings) {
				require.Len(t, captured, 1)
				require.Len(t, captured[0].Writers, 1)
				assert.Equal(t, "Already Set", captured[0].Writers[0].Name, "existing settings user name must not be overwritten")
			},
			validateMembers: func(t *testing.T, captured []*model.CommitteeMember) {
				require.Len(t, captured, 1)
				assert.Equal(t, "Already", captured[0].FirstName, "existing first name must not be overwritten")
				assert.Equal(t, "Set", captured[0].LastName, "existing last name must not be overwritten")
			},
		},
		// ---- FGA invitee grant tests ----
		{
			name: "pending invite for matching email — FGA invitee relation published",
			setupRepo: func(r *mock.MockRepository) {
				r.AddCommittee(makeCommitteeWithSettings(committee1UID,
					&model.CommitteeSettings{UID: committee1UID}))
				r.AddCommitteeInvite(&model.CommitteeInvite{
					UID:          "pending-invite-1",
					CommitteeUID: committee1UID,
					InviteeEmail: writerEmail,
					Status:       string(inviteapi.InviteStatusPending),
				})
			},
			msgData:         makeEvent(inviteUID, username, writerEmail, string(inviteapi.InviteRoleManage)),
			wantUpdateCalls: 0,
			validatePublisher: func(t *testing.T, pub *spyCommitteePublisher) {
				require.Len(t, pub.capturedUpdateAccessMsgs, 1, "expected one FGA access publish for the pending invite")
				assert.Empty(t, pub.capturedMemberPutMsgs)
				assert.Empty(t, pub.capturedMemberRemoveMsgs)
				msg, ok := pub.capturedUpdateAccessMsgs[0].(fgatypes.GenericFGAMessage)
				require.True(t, ok)
				data, ok := msg.Data.(fgatypes.GenericAccessData)
				require.True(t, ok)
				assert.Equal(t, "pending-invite-1", data.UID)
				assert.Equal(t, []string{committee1UID}, data.References[constants.RelationCommittee])
				assert.Equal(t, []string{username}, data.Relations[constants.RelationInvitee])
			},
		},
		{
			name: "two pending invites across two committees — FGA published for both",
			setupRepo: func(r *mock.MockRepository) {
				r.AddCommittee(makeCommitteeWithSettings(committee1UID,
					&model.CommitteeSettings{UID: committee1UID}))
				r.AddCommittee(makeCommitteeWithSettings(committee2UID,
					&model.CommitteeSettings{UID: committee2UID}))
				r.AddCommitteeInvite(&model.CommitteeInvite{
					UID:          "pending-invite-c1",
					CommitteeUID: committee1UID,
					InviteeEmail: writerEmail,
					Status:       string(inviteapi.InviteStatusPending),
				})
				r.AddCommitteeInvite(&model.CommitteeInvite{
					UID:          "pending-invite-c2",
					CommitteeUID: committee2UID,
					InviteeEmail: writerEmail,
					Status:       string(inviteapi.InviteStatusPending),
				})
			},
			msgData:         makeEvent(inviteUID, username, writerEmail, string(inviteapi.InviteRoleManage)),
			wantUpdateCalls: 0,
			validatePublisher: func(t *testing.T, pub *spyCommitteePublisher) {
				assert.Len(t, pub.capturedUpdateAccessMsgs, 2, "expected one FGA publish per pending invite")
				assert.Empty(t, pub.capturedMemberPutMsgs)
				assert.Empty(t, pub.capturedMemberRemoveMsgs)
			},
		},
		{
			name: "accepted invite — FGA still published so user can see their own invite history",
			setupRepo: func(r *mock.MockRepository) {
				r.AddCommittee(makeCommitteeWithSettings(committee1UID,
					&model.CommitteeSettings{UID: committee1UID}))
				r.AddCommitteeInvite(&model.CommitteeInvite{
					UID:          "accepted-invite-1",
					CommitteeUID: committee1UID,
					InviteeEmail: writerEmail,
					Status:       string(inviteapi.InviteStatusAccepted),
				})
			},
			msgData:         makeEvent(inviteUID, username, writerEmail, string(inviteapi.InviteRoleManage)),
			wantUpdateCalls: 0,
			validatePublisher: func(t *testing.T, pub *spyCommitteePublisher) {
				require.Len(t, pub.capturedUpdateAccessMsgs, 1, "accepted invite should still get FGA invitee grant")
				assert.Empty(t, pub.capturedMemberPutMsgs)
				assert.Empty(t, pub.capturedMemberRemoveMsgs)
			},
		},
		{
			name: "invite for different email — FGA not published",
			setupRepo: func(r *mock.MockRepository) {
				r.AddCommittee(makeCommitteeWithSettings(committee1UID,
					&model.CommitteeSettings{UID: committee1UID}))
				r.AddCommitteeInvite(&model.CommitteeInvite{
					UID:          "other-invite-1",
					CommitteeUID: committee1UID,
					InviteeEmail: "other@example.com",
					Status:       string(inviteapi.InviteStatusPending),
				})
			},
			msgData:         makeEvent(inviteUID, username, writerEmail, string(inviteapi.InviteRoleManage)),
			wantUpdateCalls: 0,
			validatePublisher: func(t *testing.T, pub *spyCommitteePublisher) {
				assert.Empty(t, pub.capturedUpdateAccessMsgs, "invite for different email must not trigger FGA publish")
				assert.Empty(t, pub.capturedMemberPutMsgs)
				assert.Empty(t, pub.capturedMemberRemoveMsgs)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockRepo := mock.NewMockRepository()
			mockRepo.ClearAll()
			tt.setupRepo(mockRepo)

			spy := &spyCommitteeWriterOrchestrator{
				updateSettingsErr:  tt.spyErr,
				updateSettingsErrs: tt.spyErrs,
				updateMemberErr:    tt.spyMemberErr,
				updateMemberErrs:   tt.spyMemberErrs,
			}
			pub := &spyCommitteePublisher{}
			// Create a custom notification handler with the test's userReader
			var userReader port.UserReader
			if tt.userReader != nil {
				userReader = tt.userReader
			}
			notificationHandler := NewCommitteeNotificationHandler(
				NewCommitteeReaderOrchestrator(WithCommitteeReader(mockRepo)),
				spy,
				pub,
				nil, nil,
				userReader,
				nil, "", nil,
			)
			// We'll call HandleInviteAccepted directly on the notification handler
			handler := notificationHandler

			msg := newMockTransportMessenger(inviteapi.InviteServiceAcceptedSubject, tt.msgData)
			_, err := handler.HandleInviteAccepted(ctx, msg)

			require.NoError(t, err)
			assert.Equal(t, tt.wantUpdateCalls, spy.updateSettingsCalls, "UpdateSettings call count")
			assert.Equal(t, tt.wantUpdateMemberCalls, spy.updateMemberCalls, "UpdateMember call count")
			for _, projection := range spy.capturedMemberProjections {
				require.True(t, projection, "existing-seat enrichment is derived")
			}
			for _, internal := range spy.capturedInternalWrites {
				require.True(t, internal, "existing-seat enrichment must not fail on pre-existing data issues")
			}
			for _, projection := range spy.capturedSettingsProjections {
				require.False(t, projection, "settings grants remain authoritative")
			}

			if tt.validateSettings != nil && len(spy.capturedSettings) > 0 {
				tt.validateSettings(t, spy.capturedSettings)
			}
			if tt.validateMembers != nil && len(spy.updatedMembers) > 0 {
				tt.validateMembers(t, spy.updatedMembers)
			}
			if tt.validatePublisher != nil {
				tt.validatePublisher(t, pub)
			}
		})
	}
}

func TestMessageHandlerOrchestratorHandleCommitteeGetProject(t *testing.T) {
	ctx := context.Background()

	testCommitteeUID := uuid.New().String()
	testProjectUID := "test-project-uid"
	testCommittee := &model.Committee{
		CommitteeBase: model.CommitteeBase{
			UID:        testCommitteeUID,
			ProjectUID: testProjectUID,
			Name:       "Test Committee",
		},
	}

	tests := []struct {
		name             string
		setupMock        func(mockRepo *mock.MockRepository)
		messageData      []byte
		expectedError    bool
		errorType        interface{}
		validateResponse func(*testing.T, []byte)
	}{
		{
			name: "success - returns project UID",
			setupMock: func(mockRepo *mock.MockRepository) {
				mockRepo.ClearAll()
				mockRepo.AddCommittee(testCommittee)
			},
			messageData:   mustMarshalGetProjectJSON(t, committeeapi.GetCommitteeProjectRequest{CommitteeUID: testCommitteeUID}),
			expectedError: false,
			validateResponse: func(t *testing.T, response []byte) {
				var resp committeeapi.GetCommitteeProjectResponse
				require.NoError(t, json.Unmarshal(response, &resp))
				assert.Equal(t, testProjectUID, resp.ProjectUID)
				assert.Empty(t, resp.Error)
			},
		},
		{
			name: "not found - returns error envelope",
			setupMock: func(mockRepo *mock.MockRepository) {
				mockRepo.ClearAll()
			},
			messageData:   mustMarshalGetProjectJSON(t, committeeapi.GetCommitteeProjectRequest{CommitteeUID: uuid.New().String()}),
			expectedError: false,
			validateResponse: func(t *testing.T, response []byte) {
				var resp committeeapi.GetCommitteeProjectResponse
				require.NoError(t, json.Unmarshal(response, &resp))
				assert.Equal(t, "not found", resp.Error)
				assert.Empty(t, resp.ProjectUID)
			},
		},
		{
			name:          "malformed JSON payload - returns validation error",
			setupMock:     func(mockRepo *mock.MockRepository) {},
			messageData:   []byte(`not-json`),
			expectedError: true,
			errorType:     errs.Validation{},
			validateResponse: func(t *testing.T, response []byte) {
				assert.Nil(t, response)
			},
		},
		{
			name:          "invalid UUID in payload - returns validation error",
			setupMock:     func(mockRepo *mock.MockRepository) {},
			messageData:   mustMarshalGetProjectJSON(t, committeeapi.GetCommitteeProjectRequest{CommitteeUID: "not-a-uuid"}),
			expectedError: true,
			errorType:     errs.Validation{},
			validateResponse: func(t *testing.T, response []byte) {
				assert.Nil(t, response)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockRepo := mock.NewMockRepository()
			tt.setupMock(mockRepo)

			handler := NewMessageHandlerOrchestrator(
				WithCommitteeReaderForMessageHandler(
					NewCommitteeReaderOrchestrator(
						WithCommitteeReader(mockRepo),
					),
				),
			)

			mockMsg := newMockTransportMessenger(constants.CommitteeGetProjectSubject, tt.messageData)

			response, err := handler.HandleCommitteeGetProject(ctx, mockMsg)

			if tt.expectedError {
				require.Error(t, err)
				if tt.errorType != nil {
					assert.IsType(t, tt.errorType, err)
				}
			} else {
				require.NoError(t, err)
			}

			tt.validateResponse(t, response)
		})
	}
}

// mustMarshalGetProjectJSON marshals v to JSON and fails the test on error.
func mustMarshalGetProjectJSON(t *testing.T, v interface{}) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	require.NoError(t, err)
	return b
}

func TestMessageHandlerOrchestratorHandleCommitteeNameToUID(t *testing.T) {
	ctx := context.Background()

	testCommitteeUID := uuid.New().String()
	testProjectUID := uuid.New().String()
	testCommittee := &model.Committee{
		CommitteeBase: model.CommitteeBase{
			UID:        testCommitteeUID,
			ProjectUID: testProjectUID,
			Name:       "Test Committee",
		},
	}

	tests := []struct {
		name             string
		setupMock        func(mockRepo *mock.MockRepository)
		messageData      []byte
		expectedError    bool
		errorType        interface{}
		validateResponse func(*testing.T, []byte)
	}{
		{
			name: "success - committee exists, returns committee UID",
			setupMock: func(mockRepo *mock.MockRepository) {
				mockRepo.ClearAll()
				mockRepo.AddCommittee(testCommittee)
			},
			messageData: mustMarshalGetProjectJSON(t, committeeapi.CommitteeNameToUIDRequest{
				ProjectUID: testProjectUID,
				Name:       "Test Committee",
			}),
			expectedError: false,
			validateResponse: func(t *testing.T, response []byte) {
				var resp committeeapi.CommitteeNameToUIDResponse
				require.NoError(t, json.Unmarshal(response, &resp))
				assert.Equal(t, testCommitteeUID, resp.CommitteeUID)
				assert.Empty(t, resp.Error)
			},
		},
		{
			name: "not found - no committee for project and name",
			setupMock: func(mockRepo *mock.MockRepository) {
				mockRepo.ClearAll()
				mockRepo.AddCommittee(testCommittee)
			},
			messageData: mustMarshalGetProjectJSON(t, committeeapi.CommitteeNameToUIDRequest{
				ProjectUID: testProjectUID,
				Name:       "Some Other Committee",
			}),
			expectedError: false,
			validateResponse: func(t *testing.T, response []byte) {
				var resp committeeapi.CommitteeNameToUIDResponse
				require.NoError(t, json.Unmarshal(response, &resp))
				assert.Empty(t, resp.CommitteeUID)
				assert.Empty(t, resp.Error)
			},
		},
		{
			name: "not found - same name but different project",
			setupMock: func(mockRepo *mock.MockRepository) {
				mockRepo.ClearAll()
				mockRepo.AddCommittee(testCommittee)
			},
			messageData: mustMarshalGetProjectJSON(t, committeeapi.CommitteeNameToUIDRequest{
				ProjectUID: uuid.New().String(),
				Name:       "Test Committee",
			}),
			expectedError: false,
			validateResponse: func(t *testing.T, response []byte) {
				var resp committeeapi.CommitteeNameToUIDResponse
				require.NoError(t, json.Unmarshal(response, &resp))
				assert.Empty(t, resp.CommitteeUID)
			},
		},
		{
			name:          "malformed JSON payload - returns validation error",
			setupMock:     func(mockRepo *mock.MockRepository) {},
			messageData:   []byte(`not-json`),
			expectedError: true,
			errorType:     errs.Validation{},
			validateResponse: func(t *testing.T, response []byte) {
				assert.Nil(t, response)
			},
		},
		{
			name:      "invalid project UUID in payload - returns validation error",
			setupMock: func(mockRepo *mock.MockRepository) {},
			messageData: mustMarshalGetProjectJSON(t, committeeapi.CommitteeNameToUIDRequest{
				ProjectUID: "not-a-uuid",
				Name:       "Test Committee",
			}),
			expectedError: true,
			errorType:     errs.Validation{},
			validateResponse: func(t *testing.T, response []byte) {
				assert.Nil(t, response)
			},
		},
		{
			name:      "missing name in payload - returns validation error",
			setupMock: func(mockRepo *mock.MockRepository) {},
			messageData: mustMarshalGetProjectJSON(t, committeeapi.CommitteeNameToUIDRequest{
				ProjectUID: testProjectUID,
				Name:       "",
			}),
			expectedError: true,
			errorType:     errs.Validation{},
			validateResponse: func(t *testing.T, response []byte) {
				assert.Nil(t, response)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockRepo := mock.NewMockRepository()
			tt.setupMock(mockRepo)

			handler := NewMessageHandlerOrchestrator(
				WithCommitteeReaderForMessageHandler(
					NewCommitteeReaderOrchestrator(
						WithCommitteeReader(mockRepo),
					),
				),
			)

			mockMsg := newMockTransportMessenger(constants.CommitteeNameToUIDSubject, tt.messageData)

			response, err := handler.HandleCommitteeNameToUID(ctx, mockMsg)

			if tt.expectedError {
				require.Error(t, err)
				if tt.errorType != nil {
					assert.IsType(t, tt.errorType, err)
				}
			} else {
				require.NoError(t, err)
			}

			tt.validateResponse(t, response)
		})
	}
}

func TestHandleUserDeleted(t *testing.T) {
	ctx := context.Background()

	const deletedUsername = "deleted.user"
	const committeeUID1 = "committee-1"

	makeEvent := func(username string) []byte {
		b, _ := json.Marshal(V1UserDeletedEvent{Username: username})
		return b
	}

	makeHandler := func(repo *mock.MockRepository, spy *spyCommitteeWriterOrchestrator) port.MessageHandler {
		return NewMessageHandlerOrchestrator(
			WithCommitteeReaderForMessageHandler(
				NewCommitteeReaderOrchestrator(WithCommitteeReader(repo)),
			),
			WithCommitteeWriterOrchestratorForMessageHandler(spy),
		)
	}

	tests := []struct {
		name                    string
		data                    []byte
		setupRepo               func(*mock.MockRepository)
		spyMemberErrs           []error
		wantUpdateMemberCalls   int
		wantUpdateSettingsCalls int
		validateMembers         func(*testing.T, []*model.CommitteeMember)
		validateSettings        func(*testing.T, []*model.CommitteeSettings)
		validateSkipEnrichment  bool
	}{
		{
			name:                  "empty username: event discarded — no updates",
			data:                  makeEvent(""),
			setupRepo:             func(_ *mock.MockRepository) {},
			wantUpdateMemberCalls: 0,
		},
		{
			name:                  "whitespace-only username: event discarded — no updates",
			data:                  makeEvent("   "),
			setupRepo:             func(_ *mock.MockRepository) {},
			wantUpdateMemberCalls: 0,
		},
		{
			name:                  "invalid JSON: unmarshal error returned — no updates",
			data:                  []byte(`not-json`),
			setupRepo:             func(_ *mock.MockRepository) {},
			wantUpdateMemberCalls: 0,
		},
		{
			name: "member match — username cleared, skipEnrichment = true",
			data: makeEvent(deletedUsername),
			setupRepo: func(repo *mock.MockRepository) {
				repo.AddCommittee(&model.Committee{
					CommitteeBase: model.CommitteeBase{
						UID:        committeeUID1,
						ProjectUID: "proj-1",
						Name:       "Test Committee 1",
					},
				})
				repo.AddCommitteeMember(committeeUID1, &model.CommitteeMember{
					CommitteeMemberBase: model.CommitteeMemberBase{
						UID:          "member-1",
						CommitteeUID: committeeUID1,
						Username:     deletedUsername,
						Email:        "deleted@example.com",
					},
				})
			},
			wantUpdateMemberCalls:  1,
			validateSkipEnrichment: true,
			validateMembers: func(t *testing.T, captured []*model.CommitteeMember) {
				require.Len(t, captured, 1)
				assert.Equal(t, "", captured[0].Username, "member username should be cleared")
				assert.Equal(t, "deleted@example.com", captured[0].Email, "member email should be unchanged")
			},
		},
		{
			name: "event username case differs from stored member — still scrubbed",
			data: makeEvent("Deleted.User"),
			setupRepo: func(repo *mock.MockRepository) {
				repo.AddCommittee(&model.Committee{
					CommitteeBase: model.CommitteeBase{
						UID:        committeeUID1,
						ProjectUID: "proj-1",
						Name:       "Test Committee 1",
					},
				})
				repo.AddCommitteeMember(committeeUID1, &model.CommitteeMember{
					CommitteeMemberBase: model.CommitteeMemberBase{
						UID:          "member-case",
						CommitteeUID: committeeUID1,
						Username:     "deleted.user",
						Email:        "deleted@example.com",
					},
				})
			},
			wantUpdateMemberCalls:  1,
			validateSkipEnrichment: true,
			validateMembers: func(t *testing.T, captured []*model.CommitteeMember) {
				require.Len(t, captured, 1)
				assert.Equal(t, "", captured[0].Username)
			},
		},
		{
			data: makeEvent(deletedUsername),
			setupRepo: func(repo *mock.MockRepository) {
				repo.AddCommittee(&model.Committee{
					CommitteeBase: model.CommitteeBase{
						UID:        committeeUID1,
						ProjectUID: "proj-1",
						Name:       "Test Committee 1",
					},
				})
				repo.AddCommitteeMember(committeeUID1, &model.CommitteeMember{
					CommitteeMemberBase: model.CommitteeMemberBase{
						UID:          "member-2",
						CommitteeUID: committeeUID1,
						Username:     "otheruser",
						Email:        "other@example.com",
					},
				})
			},
			wantUpdateMemberCalls: 0,
		},
		{
			name: "conflict retry — retries and succeeds on second attempt",
			data: makeEvent(deletedUsername),
			setupRepo: func(repo *mock.MockRepository) {
				repo.AddCommittee(&model.Committee{
					CommitteeBase: model.CommitteeBase{
						UID:        committeeUID1,
						ProjectUID: "proj-1",
						Name:       "Test Committee 1",
					},
				})
				repo.AddCommitteeMember(committeeUID1, &model.CommitteeMember{
					CommitteeMemberBase: model.CommitteeMemberBase{
						UID:          "member-4",
						CommitteeUID: committeeUID1,
						Username:     deletedUsername,
						Email:        "deleted@example.com",
					},
				})
			},
			spyMemberErrs:          []error{errs.NewConflict("revision mismatch"), nil},
			wantUpdateMemberCalls:  2,
			validateSkipEnrichment: true,
		},
		{
			name: "settings match — writer username cleared",
			data: makeEvent(deletedUsername),
			setupRepo: func(repo *mock.MockRepository) {
				repo.AddCommittee(&model.Committee{
					CommitteeBase: model.CommitteeBase{
						UID:        committeeUID1,
						ProjectUID: "proj-1",
						Name:       "Test Committee",
					},
					CommitteeSettings: &model.CommitteeSettings{
						UID: committeeUID1,
						Writers: []model.CommitteeUser{
							{Username: deletedUsername, Email: "deleted@example.com"},
						},
					},
				})
			},
			wantUpdateSettingsCalls: 1,
			validateSettings: func(t *testing.T, captured []*model.CommitteeSettings) {
				require.Len(t, captured, 1)
				require.Len(t, captured[0].Writers, 1)
				assert.Equal(t, "", captured[0].Writers[0].Username, "writer username should be cleared")
			},
		},
		{
			name: "settings no match — no update",
			data: makeEvent(deletedUsername),
			setupRepo: func(repo *mock.MockRepository) {
				repo.AddCommittee(&model.Committee{
					CommitteeBase: model.CommitteeBase{
						UID:        committeeUID1,
						ProjectUID: "proj-1",
						Name:       "Test Committee",
					},
					CommitteeSettings: &model.CommitteeSettings{
						UID: committeeUID1,
						Writers: []model.CommitteeUser{
							{Username: "other", Email: "other@example.com"},
						},
					},
				})
			},
			wantUpdateSettingsCalls: 0,
		},
		{
			name:      "nil reader — no panic, no updates",
			data:      makeEvent(deletedUsername),
			setupRepo: func(_ *mock.MockRepository) {},
			// handler will have nil reader, should not panic
			wantUpdateMemberCalls: 0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockRepo := mock.NewMockRepository()
			mockRepo.ClearAll()
			tt.setupRepo(mockRepo)

			spy := &spyCommitteeWriterOrchestrator{updateMemberErrs: tt.spyMemberErrs}

			var handler port.UserEventHandler
			if tt.name == "nil reader — no panic, no updates" {
				// Create handler without reader to test nil case
				handler = NewUserEventHandler(nil, spy, nil)
			} else {
				h := makeHandler(mockRepo, spy)
				// Extract the UserEventHandler from the aggregator
				handler = h.(port.UserEventHandler)
			}

			msg := newMockTransportMessenger(constants.V1SyncHelperUserDeletedSubject, tt.data)
			resp, err := handler.HandleUserDeleted(ctx, msg)

			// HandleUserDeleted returns nil, nil on success
			assert.NoError(t, err, "HandleUserDeleted should not return error for this test")
			assert.Nil(t, resp, "HandleUserDeleted should return nil response")

			assert.Equal(t, tt.wantUpdateMemberCalls, spy.updateMemberCalls,
				"UpdateMember call count mismatch")
			assert.Equal(t, tt.wantUpdateSettingsCalls, spy.updateSettingsCalls,
				"UpdateSettings call count mismatch")
			for _, internal := range spy.capturedInternalWrites {
				assert.True(t, internal, "the username scrub must not fail on pre-existing data issues")
			}

			if tt.validateSkipEnrichment {
				require.Len(t, spy.capturedSkipEnrichment, tt.wantUpdateMemberCalls,
					"capturedSkipEnrichment length mismatch")
				// Check all captured skipEnrichment values are true
				for i, val := range spy.capturedSkipEnrichment {
					assert.True(t, val, "skipEnrichment should be true for call %d", i+1)
				}
			}

			if tt.validateMembers != nil {
				tt.validateMembers(t, spy.updatedMembers)
			}

			if tt.validateSettings != nil {
				tt.validateSettings(t, spy.capturedSettings)
			}
		})
	}
}

func TestHandleUserDeleted_EmailReuseGuard(t *testing.T) {
	ctx := context.Background()

	const deletedUsername = "deleted.user"
	const committeeUID1 = "committee-1"

	eventBytes, err := json.Marshal(V1UserDeletedEvent{
		Username: deletedUsername,
		Email:    "old@example.com",
	})
	require.NoError(t, err)

	mockRepo := mock.NewMockRepository()
	mockRepo.AddCommittee(&model.Committee{
		CommitteeBase: model.CommitteeBase{
			UID:        committeeUID1,
			ProjectUID: "proj-1",
			Name:       "Test Committee",
		},
	})
	mockRepo.AddCommitteeMember(committeeUID1, &model.CommitteeMember{
		CommitteeMemberBase: model.CommitteeMemberBase{
			UID:          "member-reuse",
			CommitteeUID: committeeUID1,
			Username:     deletedUsername,
			Email:        "new@example.com",
		},
	})

	spy := &spyCommitteeWriterOrchestrator{}
	handler := NewMessageHandlerOrchestrator(
		WithCommitteeReaderForMessageHandler(
			NewCommitteeReaderOrchestrator(WithCommitteeReader(mockRepo)),
		),
		WithCommitteeWriterOrchestratorForMessageHandler(spy),
	)

	msg := newMockTransportMessenger(constants.V1SyncHelperUserDeletedSubject, eventBytes)
	_, err = handler.HandleUserDeleted(ctx, msg)
	require.NoError(t, err)
	assert.Equal(t, 0, spy.updateMemberCalls, "member with different email should not be scrubbed")
}

func TestHandleUserDeleted_UsernameOnlySettingsWithEventEmail(t *testing.T) {
	ctx := context.Background()

	const deletedUsername = "deleted.user"
	const committeeUID1 = "committee-1"

	eventBytes, err := json.Marshal(V1UserDeletedEvent{
		Username: deletedUsername,
		Email:    "deleted@example.com",
	})
	require.NoError(t, err)

	mockRepo := mock.NewMockRepository()
	mockRepo.AddCommittee(&model.Committee{
		CommitteeBase: model.CommitteeBase{
			UID:        committeeUID1,
			ProjectUID: "proj-1",
			Name:       "Test Committee",
		},
		CommitteeSettings: &model.CommitteeSettings{
			UID: committeeUID1,
			Writers: []model.CommitteeUser{
				{Username: deletedUsername},
			},
		},
	})

	spy := &spyCommitteeWriterOrchestrator{}
	handler := NewMessageHandlerOrchestrator(
		WithCommitteeReaderForMessageHandler(
			NewCommitteeReaderOrchestrator(WithCommitteeReader(mockRepo)),
		),
		WithCommitteeWriterOrchestratorForMessageHandler(spy),
	)

	msg := newMockTransportMessenger(constants.V1SyncHelperUserDeletedSubject, eventBytes)
	_, err = handler.HandleUserDeleted(ctx, msg)
	require.NoError(t, err)
	assert.Equal(t, 0, spy.updateSettingsCalls, "username-only writer should not be scrubbed when event carries email")
}

// staleIndexCommitteeReader wraps a CommitteeReader but overrides ListMembersByUsername to
// return a fixed set of members, simulating a stale secondary index that still points to a
// member whose username has since changed.
type staleIndexCommitteeReader struct {
	CommitteeReader
	staleMembers []*model.CommitteeMember
}

func (r *staleIndexCommitteeReader) ListMembersByUsername(_ context.Context, _ string) ([]*model.CommitteeMember, error) {
	return r.staleMembers, nil
}

// TestHandleUserDeleted_StaleIndexReuse verifies that the reuse guard (re-reading the member
// and checking current.Username before clearing) prevents a scrub when the secondary index
// returns a stale candidate whose username has already been reassigned to a different value.
func TestHandleUserDeleted_StaleIndexReuse(t *testing.T) {
	ctx := context.Background()

	const deletedUsername = "deleted.user"
	const committeeUID1 = "committee-1"

	// Set up a repo where the member now carries a different username (post-reassignment).
	mockRepo := mock.NewMockRepository()
	mockRepo.ClearAll()
	mockRepo.AddCommittee(&model.Committee{
		CommitteeBase: model.CommitteeBase{
			UID:        committeeUID1,
			ProjectUID: "proj-1",
			Name:       "Test Committee",
		},
	})
	mockRepo.AddCommitteeMember(committeeUID1, &model.CommitteeMember{
		CommitteeMemberBase: model.CommitteeMemberBase{
			UID:          "member-reassigned",
			CommitteeUID: committeeUID1,
			Username:     "otheruser", // already reassigned to a different person
		},
	})

	// Build the real reader from the mock repo.
	baseReader := NewCommitteeReaderOrchestrator(WithCommitteeReader(mockRepo))

	// Wrap it so ListMembersByUsername returns the stale index candidate, as if the
	// index still maps "deleted.user" to "member-reassigned".
	staleEntry := &model.CommitteeMember{
		CommitteeMemberBase: model.CommitteeMemberBase{
			UID:          "member-reassigned",
			CommitteeUID: committeeUID1,
			Username:     deletedUsername,
		},
	}
	staleReader := &staleIndexCommitteeReader{
		CommitteeReader: baseReader,
		staleMembers:    []*model.CommitteeMember{staleEntry},
	}

	spy := &spyCommitteeWriterOrchestrator{}
	handler := NewMessageHandlerOrchestrator(
		WithCommitteeReaderForMessageHandler(staleReader),
		WithCommitteeWriterOrchestratorForMessageHandler(spy),
	)

	b, _ := json.Marshal(V1UserDeletedEvent{Username: deletedUsername})
	msg := newMockTransportMessenger(constants.V1SyncHelperUserDeletedSubject, b)
	_, err := handler.HandleUserDeleted(ctx, msg)

	assert.NoError(t, err)
	assert.Equal(t, 0, spy.updateMemberCalls,
		"reuse guard must skip update when re-read shows member username has been reassigned")
}

// ── isSafeURL ─────────────────────────────────────────────────────────────────

func TestIsSafeURL(t *testing.T) {
	tests := []struct {
		url  string
		want bool
	}{
		{"https://example.com", true},
		{"http://example.com/path?q=1", true},
		{"javascript:alert(1)", false},
		{"ftp://files.example.com", false},
		{"data:text/html,<h1>hi</h1>", false},
		{"", false},
		{"not a url at all", false},
	}
	for _, tt := range tests {
		t.Run(tt.url, func(t *testing.T) {
			assert.Equal(t, tt.want, isSafeURL(tt.url))
		})
	}
}

func strPtr(s string) *string { return &s }
