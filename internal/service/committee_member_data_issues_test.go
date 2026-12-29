// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/linuxfoundation/lfx-v2-committee-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-committee-service/internal/domain/port"
	"github.com/linuxfoundation/lfx-v2-committee-service/internal/infrastructure/mock"
	"github.com/linuxfoundation/lfx-v2-committee-service/pkg/constants"
	errs "github.com/linuxfoundation/lfx-v2-committee-service/pkg/errors"
)

const (
	dataIssuesCommitteeUID = "committee-data-issues"
	liveOrgSFID            = "001B000000IqhSLIAZ"
	unknownOrgSFID         = "001B000000ZZZZZZZZ"
	placeholderOrgSFID     = "0014100001NrJWnAAN"
)

func TestB2BOrgChecker_Status(t *testing.T) {
	resolver := mock.NewMockB2BOrgResolver(liveOrgSFID, placeholderOrgSFID)
	resolver.Errors["001B000000ERRORxxx"] = fmt.Errorf("b2b_org lookup failed")

	tests := []struct {
		name       string
		checker    *B2BOrgChecker
		id         string
		wantStatus OrgStatus
		wantSFID   string
		wantErr    bool
	}{
		{name: "empty id", checker: NewB2BOrgChecker(resolver), id: "  ", wantStatus: OrgStatusNone},
		{name: "live b2b_org", checker: NewB2BOrgChecker(resolver), id: " " + liveOrgSFID, wantStatus: OrgStatusMember, wantSFID: liveOrgSFID},
		{name: "unknown SFID", checker: NewB2BOrgChecker(resolver), id: unknownOrgSFID, wantStatus: OrgStatusNotMember},
		{name: "non-SFID id", checker: NewB2BOrgChecker(resolver), id: "51fde723-67df-4e0e-91c6-936d01d59559", wantStatus: OrgStatusNotMember},
		{name: "v1 placeholder even when member-service resolves it", checker: NewB2BOrgChecker(resolver), id: placeholderOrgSFID, wantStatus: OrgStatusNotMember},
		{name: "lookup failure", checker: NewB2BOrgChecker(resolver), id: "001B000000ERRORxxx", wantStatus: OrgStatusUnknown, wantErr: true},
		{name: "no resolver", checker: NewB2BOrgChecker(nil), id: liveOrgSFID, wantStatus: OrgStatusUnknown},
		{name: "no resolver still rejects the placeholder", checker: NewB2BOrgChecker(nil), id: placeholderOrgSFID, wantStatus: OrgStatusNotMember},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			status, sfid, err := tt.checker.Status(context.Background(), tt.id)
			assert.Equal(t, tt.wantStatus, status)
			assert.Equal(t, tt.wantSFID, sfid)
			assert.Equal(t, tt.wantErr, err != nil)
		})
	}
}

func TestB2BOrgChecker_MemoizesLookups(t *testing.T) {
	resolver := mock.NewMockB2BOrgResolver(liveOrgSFID)
	checker := NewB2BOrgChecker(resolver)
	for i := 0; i < 3; i++ {
		_, _, _ = checker.Status(context.Background(), liveOrgSFID)
		_, _, _ = checker.Status(context.Background(), unknownOrgSFID)
	}
	assert.Equal(t, 1, resolver.CallCount(liveOrgSFID))
	assert.Equal(t, 1, resolver.CallCount(unknownOrgSFID))
}

func TestMemberDataIssues_OrgStatus(t *testing.T) {
	committee := &model.Committee{CommitteeBase: model.CommitteeBase{UID: dataIssuesCommitteeUID}, CommitteeSettings: &model.CommitteeSettings{}}
	member := func(orgID string, issues ...string) *model.CommitteeMember {
		return &model.CommitteeMember{CommitteeMemberBase: model.CommitteeMemberBase{
			Organization: model.CommitteeMemberOrganization{ID: orgID},
			DataIssues:   issues,
		}}
	}
	notMember := []string{model.DataIssueOrganizationNotMember}

	tests := []struct {
		name     string
		member   *model.CommitteeMember
		previous *model.CommitteeMember
		status   OrgStatus
		want     []string
	}{
		{name: "not a member is flagged", member: member(unknownOrgSFID), status: OrgStatusNotMember, want: notMember},
		{name: "a member clears the flag", member: member(liveOrgSFID), previous: member(liveOrgSFID, notMember...), status: OrgStatusMember},
		{name: "unknown carries the flag over for the same id", member: member(liveOrgSFID), previous: member(" "+liveOrgSFID, notMember...), status: OrgStatusUnknown, want: notMember},
		{name: "unknown does not carry the flag to a different id", member: member(liveOrgSFID), previous: member(unknownOrgSFID, notMember...), status: OrgStatusUnknown},
		{name: "unknown without a previous member is not flagged", member: member(liveOrgSFID), status: OrgStatusUnknown},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, MemberDataIssues(context.Background(), tt.member, tt.previous, committee, tt.status))
		})
	}
}

// setupDataIssuesUpdate stores a committee and one existing member for an UpdateMember test.
func setupDataIssuesUpdate(t *testing.T, enableVoting, businessEmailRequired bool, existing model.CommitteeMemberBase) (*committeeWriterOrchestrator, *TestMockCommitteeMemberWriter, *mock.MockB2BOrgResolver) {
	t.Helper()
	orchestrator, mockRepo, memberWriter := setupMemberWriterTest()
	resolver := mock.NewMockB2BOrgResolver(liveOrgSFID)
	orchestrator.b2bOrgResolver = resolver
	orchestrator.userReader = &writerTestUserReader{usernames: map[string]string{"first.last@example.com": "first-last"}}

	mockRepo.AddCommittee(&model.Committee{
		CommitteeBase:     model.CommitteeBase{UID: dataIssuesCommitteeUID, Name: "Committee", Category: "Board", EnableVoting: enableVoting},
		CommitteeSettings: &model.CommitteeSettings{UID: dataIssuesCommitteeUID, BusinessEmailRequired: businessEmailRequired},
	})
	existing.UID = "member-data-issues"
	existing.CommitteeUID = dataIssuesCommitteeUID
	existing.Email = "first.last@example.com"
	existing.Username = "first-last"
	existing.FirstName, existing.LastName = "First", "Last"
	existing.CreatedAt = time.Now().Add(-time.Hour)
	member := &model.CommitteeMember{CommitteeMemberBase: existing}
	mockRepo.AddCommitteeMember(dataIssuesCommitteeUID, member)
	memberWriter.members[member.UID] = member
	return orchestrator, memberWriter, resolver
}

func TestCommitteeWriterOrchestrator_UpdateMember_DataIssues(t *testing.T) {
	tests := []struct {
		name         string
		voting       bool
		businessMail bool
		existing     model.CommitteeMemberBase
		edit         func(*model.CommitteeMember)
		ctx          func(context.Context) context.Context
		wantErr      bool
		wantOrgID    string
		wantOrgName  string
		wantIssues   []string
	}{
		{
			name:       "unrelated edit on a member without organization or voting status succeeds and is flagged",
			voting:     true,
			edit:       func(m *model.CommitteeMember) { m.JobTitle = "Engineer" },
			wantIssues: []string{model.DataIssueOrganizationMissing, model.DataIssueVotingStatusMissing},
		},
		{
			name:       "unrelated edit keeping a legacy None status succeeds",
			voting:     true,
			existing:   model.CommitteeMemberBase{Voting: model.CommitteeMemberVotingInfo{Status: "None"}, Organization: model.CommitteeMemberOrganization{ID: liveOrgSFID}},
			edit:       func(m *model.CommitteeMember) { m.JobTitle = "Engineer" },
			wantOrgID:  liveOrgSFID,
			wantIssues: []string{model.DataIssueVotingStatusMissing},
		},
		{
			name:       "an unchanged organization id that no longer resolves is kept and flagged",
			existing:   model.CommitteeMemberBase{Organization: model.CommitteeMemberOrganization{ID: unknownOrgSFID, Name: "Example"}},
			edit:       func(m *model.CommitteeMember) { m.JobTitle = "Engineer" },
			wantOrgID:  unknownOrgSFID,
			wantIssues: []string{model.DataIssueOrganizationNotMember},
		},
		{
			name:       "an unchanged placeholder organization id is kept and flagged",
			existing:   model.CommitteeMemberBase{Organization: model.CommitteeMemberOrganization{ID: placeholderOrgSFID}},
			edit:       func(m *model.CommitteeMember) { m.JobTitle = "Engineer" },
			wantOrgID:  placeholderOrgSFID,
			wantIssues: []string{model.DataIssueOrganizationNotMember},
		},
		{
			name:     "submitting the placeholder as a new organization id clears it and the name and website still count",
			existing: model.CommitteeMemberBase{Organization: model.CommitteeMemberOrganization{Name: "Example", Website: "https://example.com"}},
			edit: func(m *model.CommitteeMember) {
				m.Organization.ID = placeholderOrgSFID
			},
			businessMail: true,
		},
		{
			name:     "submitting the placeholder id alone records an explicit no organization",
			voting:   true,
			existing: model.CommitteeMemberBase{Voting: model.CommitteeMemberVotingInfo{Status: "Voting Rep"}, Organization: model.CommitteeMemberOrganization{ID: liveOrgSFID, Name: "Example"}},
			edit: func(m *model.CommitteeMember) {
				m.Organization = model.CommitteeMemberOrganization{ID: placeholderOrgSFID}
			},
			businessMail: true,
			wantOrgName:  model.NoOrganizationName,
		},
		{
			name:         "a voting change on a member with an explicit no organization is accepted",
			voting:       true,
			existing:     model.CommitteeMemberBase{Voting: model.CommitteeMemberVotingInfo{Status: "Observer"}, Organization: model.CommitteeMemberOrganization{Name: model.NoOrganizationName}},
			edit:         func(m *model.CommitteeMember) { m.Voting.Status = "Voting Rep" },
			businessMail: true,
			wantOrgName:  model.NoOrganizationName,
		},
		{
			name:     "changing to a case variant of the no organization name stores the standard name",
			voting:   true,
			existing: model.CommitteeMemberBase{Voting: model.CommitteeMemberVotingInfo{Status: "Voting Rep"}, Organization: model.CommitteeMemberOrganization{ID: liveOrgSFID, Name: "Example"}},
			edit: func(m *model.CommitteeMember) {
				m.Organization = model.CommitteeMemberOrganization{Name: "individual - no account"}
			},
			businessMail: true,
			wantOrgName:  model.NoOrganizationName,
		},
		{
			// The rewrite does not count as an organization change that would reject the
			// unrelated edit.
			name:   "unrelated edit on a membership seat stored with a variant succeeds and stores the standard name",
			voting: true,
			existing: model.CommitteeMemberBase{
				AppointedBy:  "Membership Entitlement",
				Voting:       model.CommitteeMemberVotingInfo{Status: "Voting Rep"},
				Organization: model.CommitteeMemberOrganization{Name: "individual - no account"},
			},
			edit:        func(m *model.CommitteeMember) { m.JobTitle = "Engineer" },
			wantOrgName: model.NoOrganizationName,
			wantIssues:  []string{model.DataIssueOrganizationMissing},
		},
		{
			// v1 sync resends the placeholder id and its Account name on every update, after an
			// earlier write already stored the standard name.
			name:   "unrelated edit resending a placeholder account on a membership seat succeeds",
			voting: true,
			existing: model.CommitteeMemberBase{
				AppointedBy:  "Membership Entitlement",
				Voting:       model.CommitteeMemberVotingInfo{Status: "Voting Rep"},
				Organization: model.CommitteeMemberOrganization{Name: model.NoOrganizationName},
			},
			edit: func(m *model.CommitteeMember) {
				m.JobTitle = "Engineer"
				m.Organization = model.CommitteeMemberOrganization{ID: "001QP00000d1O8QYAU", Name: "Individual - No Account 20"}
			},
			wantOrgName: model.NoOrganizationName,
			wantIssues:  []string{model.DataIssueOrganizationMissing},
		},
		{
			name:     "resolving the organization clears the flag",
			existing: model.CommitteeMemberBase{Organization: model.CommitteeMemberOrganization{ID: unknownOrgSFID}, DataIssues: []string{model.DataIssueOrganizationNotMember}},
			edit: func(m *model.CommitteeMember) {
				m.Organization.ID = liveOrgSFID
			},
			wantOrgID: liveOrgSFID,
		},
		{
			name:     "changing the voting status still runs the voting rule",
			voting:   true,
			existing: model.CommitteeMemberBase{Voting: model.CommitteeMemberVotingInfo{Status: "Voting Rep"}, Organization: model.CommitteeMemberOrganization{ID: liveOrgSFID}},
			edit:     func(m *model.CommitteeMember) { m.Voting.Status = "None" },
			wantErr:  true,
		},
		{
			name:     "removing the organization on an organization-required committee defaults to individual sentinel",
			existing: model.CommitteeMemberBase{Organization: model.CommitteeMemberOrganization{ID: liveOrgSFID}},
			edit: func(m *model.CommitteeMember) {
				m.Organization = model.CommitteeMemberOrganization{}
			},
			businessMail: true,
			wantOrgName:  model.NoOrganizationName,
		},
		{
			name:     "an internal write changing the organization is not rejected",
			existing: model.CommitteeMemberBase{Organization: model.CommitteeMemberOrganization{ID: "51fde723-67df-4e0e-91c6-936d01d59559"}},
			edit: func(m *model.CommitteeMember) {
				m.Organization = model.CommitteeMemberOrganization{}
			},
			businessMail: true,
			ctx:          model.WithInternalMemberWrite,
			wantIssues:   []string{model.DataIssueOrganizationMissing},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			orchestrator, memberWriter, _ := setupDataIssuesUpdate(t, tt.voting, tt.businessMail, tt.existing)
			stored := *memberWriter.members["member-data-issues"]
			update := &stored
			update.DataIssues = nil // the API never supplies them
			tt.edit(update)

			ctx := context.Background()
			if tt.ctx != nil {
				ctx = tt.ctx(ctx)
			}
			result, err := orchestrator.UpdateMember(ctx, update, 1, false, true)
			if tt.wantErr {
				var validation errs.Validation
				require.ErrorAs(t, err, &validation)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantOrgID, result.Organization.ID)
			if tt.wantOrgName != "" {
				assert.Equal(t, tt.wantOrgName, result.Organization.Name)
			}
			assert.Equal(t, tt.wantIssues, result.DataIssues)
			assert.Equal(t, tt.wantIssues, memberWriter.members["member-data-issues"].DataIssues)
		})
	}
}

func TestCommitteeWriterOrchestrator_CreateMember_DataIssues(t *testing.T) {
	newMember := func(org model.CommitteeMemberOrganization, status string) *model.CommitteeMember {
		return &model.CommitteeMember{CommitteeMemberBase: model.CommitteeMemberBase{
			CommitteeUID: dataIssuesCommitteeUID,
			Email:        "first.last+created@example.com",
			FirstName:    "First",
			LastName:     "Last",
			Organization: org,
			Voting:       model.CommitteeMemberVotingInfo{Status: status},
		}}
	}

	noOrganization := model.CommitteeMemberOrganization{Name: model.NoOrganizationName}
	tests := []struct {
		name         string
		voting       bool
		businessMail bool
		org          model.CommitteeMemberOrganization
		status       string
		wantOrg      model.CommitteeMemberOrganization
		wantErr      bool
	}{
		{
			name:    "a member without an organization on a voting committee defaults to individual sentinel",
			voting:  true,
			status:  "Voting Rep",
			wantOrg: noOrganization,
		},
		{
			name:    "a compliant member is created without issues",
			voting:  true,
			org:     model.CommitteeMemberOrganization{ID: liveOrgSFID},
			status:  "Voting Rep",
			wantOrg: model.CommitteeMemberOrganization{ID: liveOrgSFID},
		},
		{
			name:         "a member explicitly without an organization is created without issues",
			voting:       true,
			businessMail: true,
			org:          model.CommitteeMemberOrganization{ID: placeholderOrgSFID, Name: model.NoOrganizationName},
			status:       "Voting Rep",
			wantOrg:      noOrganization,
		},
		{
			name:    "a case variant of the no organization name is stored as the standard name",
			voting:  true,
			org:     model.CommitteeMemberOrganization{Name: " individual - no account "},
			status:  "Voting Rep",
			wantOrg: noOrganization,
		},
		{
			name:    "a case variant is stored as the standard name when no organization is required",
			org:     model.CommitteeMemberOrganization{Name: "individual - no account"},
			wantOrg: noOrganization,
		},
		{
			name:    "the second placeholder account is stored as no organization",
			voting:  true,
			org:     model.CommitteeMemberOrganization{ID: "001QP00000d1O8QYAU", Name: "Individual - No Account 20"},
			status:  "Voting Rep",
			wantOrg: noOrganization,
		},
		{
			name:    "the third placeholder account is stored as no organization",
			voting:  true,
			org:     model.CommitteeMemberOrganization{ID: "001Kc000002THcsIAG", Name: "individual with no account"},
			status:  "Voting Rep",
			wantOrg: noOrganization,
		},
		{
			name:    "a placeholder id sent with another name alone is rejected",
			voting:  true,
			org:     model.CommitteeMemberOrganization{ID: placeholderOrgSFID, Name: "Example"},
			status:  "Voting Rep",
			wantErr: true,
		},
		{
			name:    "a placeholder id sent with another name and a website keeps both",
			voting:  true,
			org:     model.CommitteeMemberOrganization{ID: placeholderOrgSFID, Name: "Example", Website: "https://example.com"},
			status:  "Voting Rep",
			wantOrg: model.CommitteeMemberOrganization{Name: "Example", Website: "https://example.com"},
		},
		{
			name:         "a member with only a name and website is created without organization_missing",
			businessMail: true,
			org:          model.CommitteeMemberOrganization{Name: "Example", Website: "https://example.com"},
			wantOrg:      model.CommitteeMemberOrganization{Name: "Example", Website: "https://example.com"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			orchestrator, memberWriter, _ := setupDataIssuesUpdate(t, tt.voting, tt.businessMail, model.CommitteeMemberBase{})
			created, err := orchestrator.CreateMember(context.Background(), newMember(tt.org, tt.status), false, true)
			if tt.wantErr {
				var validation errs.Validation
				require.ErrorAs(t, err, &validation)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantOrg, created.Organization)
			assert.Empty(t, created.DataIssues)
			stored := memberWriter.members[created.UID]
			assert.Equal(t, tt.wantOrg, stored.Organization)
			assert.Empty(t, stored.DataIssues)
		})
	}
}

func TestCommitteeWriterOrchestrator_ReassignMember_CarriesNoneVotingStatus(t *testing.T) {
	orchestrator, memberWriter, _ := setupDataIssuesUpdate(t, true, false, model.CommitteeMemberBase{
		Voting:       model.CommitteeMemberVotingInfo{Status: "None"},
		Organization: model.CommitteeMemberOrganization{ID: liveOrgSFID},
	})
	replacement := &model.CommitteeMember{CommitteeMemberBase: model.CommitteeMemberBase{
		CommitteeUID: dataIssuesCommitteeUID,
		Email:        "first.last+new@example.com",
		FirstName:    "First",
		LastName:     "Last",
		Organization: model.CommitteeMemberOrganization{ID: liveOrgSFID},
		Voting:       model.CommitteeMemberVotingInfo{Status: "None"},
	}}

	created, err := orchestrator.ReassignMember(context.Background(), "member-data-issues", 1, replacement, false)
	require.NoError(t, err)
	assert.Equal(t, []string{model.DataIssueVotingStatusMissing}, created.DataIssues)
	assert.NotContains(t, memberWriter.members, "member-data-issues")
}

func TestCommitteeWriterOrchestrator_PublishMemberIndex(t *testing.T) {
	orchestrator, _, _ := setupMemberWriterTest()
	publisher := orchestrator.committeePublisher.(*mock.MockCommitteePublisher)
	member := &model.CommitteeMember{CommitteeMemberBase: model.CommitteeMemberBase{
		UID: "member-1", CommitteeUID: "committee-1", Email: "first.last@example.com",
		DataIssues: []string{model.DataIssueOrganizationMissing},
	}}

	require.NoError(t, orchestrator.PublishMemberIndex(context.Background(), member))
	require.Equal(t, []string{constants.IndexCommitteeMemberSubject}, publisher.IndexerSubjects)
	assert.Nil(t, publisher.LastEvent, "a data-issue re-index sends no member event")

	raw, err := json.Marshal(publisher.LastIndexerMessage)
	require.NoError(t, err)
	var sent struct {
		Action string         `json:"action"`
		Tags   []string       `json:"tags"`
		Data   map[string]any `json:"data"`
	}
	require.NoError(t, json.Unmarshal(raw, &sent))
	assert.Equal(t, string(model.ActionUpdated), sent.Action)
	assert.Contains(t, sent.Tags, "data_issue:organization_missing")
	assert.Equal(t, []any{"organization_missing"}, sent.Data["data_issues"])

	assert.Error(t, orchestrator.PublishMemberIndex(context.Background(), nil))
}

func TestCommitteeWriterOrchestrator_UpdateMember_SharesOrgMemoAcrossFanOut(t *testing.T) {
	orchestrator, memberWriter, resolver := setupDataIssuesUpdate(t, false, false, model.CommitteeMemberBase{
		Organization: model.CommitteeMemberOrganization{ID: liveOrgSFID},
	})
	ctx := withOrgResolutionMemo(context.Background())
	for i := 0; i < 3; i++ {
		stored := *memberWriter.members["member-data-issues"]
		stored.JobTitle = fmt.Sprintf("Engineer %d", i)
		_, err := orchestrator.UpdateMember(ctx, &stored, 1, false, true)
		require.NoError(t, err)
	}
	assert.Equal(t, 1, resolver.CallCount(liveOrgSFID), "one lookup per organization id across the fan-out")

	_, err := orchestrator.UpdateMember(context.Background(), memberWriter.members["member-data-issues"], 1, false, true)
	require.NoError(t, err)
	assert.Equal(t, 2, resolver.CallCount(liveOrgSFID), "a plain update still checks the id")
}

// settingsChangingWriter runs onWrite once, just before the first member write reaches storage, to
// stand in for a settings change that lands between a member write's settings read and its write.
// afterWrite, when set, runs once just after that first write, to stand in for the settings refresh
// storing the member's codes before the write re-reads the settings. projections records, for each
// member update, whether its context was marked as a committee projection.
type settingsChangingWriter struct {
	port.CommitteeWriter
	onWrite     func()
	afterWrite  func()
	projections []bool
}

func (w *settingsChangingWriter) fire() {
	if w.onWrite != nil {
		onWrite := w.onWrite
		w.onWrite = nil
		onWrite()
	}
}

func (w *settingsChangingWriter) fireAfter() {
	if w.afterWrite != nil {
		afterWrite := w.afterWrite
		w.afterWrite = nil
		afterWrite()
	}
}

func (w *settingsChangingWriter) CreateMember(ctx context.Context, member *model.CommitteeMember) error {
	w.fire()
	err := w.CommitteeWriter.CreateMember(ctx, member)
	w.fireAfter()
	return err
}

func (w *settingsChangingWriter) UpdateMember(ctx context.Context, member *model.CommitteeMember, revision uint64) (*model.CommitteeMember, error) {
	w.fire()
	projection, _ := ctx.Value(constants.AuditProjectionContextID).(bool)
	w.projections = append(w.projections, projection)
	updated, err := w.CommitteeWriter.UpdateMember(ctx, member, revision)
	w.fireAfter()
	return updated, err
}

// TestCommitteeWriterOrchestrator_MemberWrite_ReconcilesSettingsChange covers voting being enabled
// after a member write read the settings but before it stored the member. The voting-on refresh can
// list the member before the write lands and skip it, so the write itself must recompute the codes
// against the current settings.
func TestCommitteeWriterOrchestrator_MemberWrite_ReconcilesSettingsChange(t *testing.T) {
	want := []string{model.DataIssueOrganizationMissing}

	setup := func(t *testing.T) (*committeeWriterOrchestrator, *mock.MockRepository, *settingsChangingWriter) {
		t.Helper()
		repo := mock.NewMockRepository()
		repo.ClearAll()
		committee := func(enableVoting bool) *model.Committee {
			return &model.Committee{
				CommitteeBase:     model.CommitteeBase{UID: dataIssuesCommitteeUID, Name: "Committee", Category: "Board", EnableVoting: enableVoting},
				CommitteeSettings: &model.CommitteeSettings{UID: dataIssuesCommitteeUID},
			}
		}
		repo.AddCommittee(committee(false))
		writer := &settingsChangingWriter{
			CommitteeWriter: mock.NewMockCommitteeWriter(repo),
			onWrite:         func() { repo.AddCommittee(committee(true)) },
		}
		orchestrator := &committeeWriterOrchestrator{
			committeeReader:    mock.NewMockCommitteeReader(repo),
			committeeWriter:    writer,
			committeePublisher: mock.NewMockCommitteePublisher(),
			projectRetriever:   mock.NewMockProjectRetriever(repo),
			b2bOrgResolver:     mock.NewMockB2BOrgResolver(liveOrgSFID),
			userReader:         &writerTestUserReader{usernames: map[string]string{"first.last@example.com": "first-last"}},
		}
		return orchestrator, repo, writer
	}
	addMember := func(t *testing.T, repo *mock.MockRepository) {
		t.Helper()
		repo.AddCommitteeMember(dataIssuesCommitteeUID, &model.CommitteeMember{CommitteeMemberBase: model.CommitteeMemberBase{
			UID: "member-data-issues", CommitteeUID: dataIssuesCommitteeUID,
			Email: "first.last@example.com", Username: "first-last", FirstName: "First", LastName: "Last",
			Organization: model.CommitteeMemberOrganization{ID: liveOrgSFID},
			Voting:       model.CommitteeMemberVotingInfo{Status: "Voting Rep"},
		}})
	}

	t.Run("update", func(t *testing.T) {
		orchestrator, repo, writer := setup(t)
		addMember(t, repo)
		stored, revision, err := repo.GetMember(context.Background(), "member-data-issues")
		require.NoError(t, err)
		update := *stored
		update.Organization = model.CommitteeMemberOrganization{}

		result, err := orchestrator.UpdateMember(context.Background(), &update, revision, false, true)
		require.NoError(t, err)
		assert.Equal(t, want, result.DataIssues)
		reread, _, err := repo.GetMember(context.Background(), "member-data-issues")
		require.NoError(t, err)
		assert.Equal(t, want, reread.DataIssues)
		assert.Equal(t, []bool{false, true}, writer.projections, "only the derived rewrite is a projection")
	})

	// The settings refresh stores the member's current codes after the write lands but before the
	// write re-reads the settings, so the reconcile has nothing to store but must still return them.
	t.Run("update after the refresh stored the codes", func(t *testing.T) {
		orchestrator, repo, writer := setup(t)
		addMember(t, repo)
		writer.afterWrite = func() {
			refreshed, revision, err := repo.GetMember(context.Background(), "member-data-issues")
			require.NoError(t, err)
			refreshed.DataIssues = slices.Clone(want)
			_, err = mock.NewMockCommitteeWriter(repo).UpdateMember(context.Background(), refreshed, revision)
			require.NoError(t, err)
		}
		stored, revision, err := repo.GetMember(context.Background(), "member-data-issues")
		require.NoError(t, err)
		update := *stored
		update.Organization = model.CommitteeMemberOrganization{}

		result, err := orchestrator.UpdateMember(context.Background(), &update, revision, false, true)
		require.NoError(t, err)
		assert.Equal(t, want, result.DataIssues)
		assert.Equal(t, []bool{false}, writer.projections, "nothing left to store")
	})

	t.Run("create", func(t *testing.T) {
		orchestrator, repo, _ := setup(t)
		created, err := orchestrator.CreateMember(context.Background(), &model.CommitteeMember{CommitteeMemberBase: model.CommitteeMemberBase{
			CommitteeUID: dataIssuesCommitteeUID,
			Email:        "first.last@example.com", FirstName: "First", LastName: "Last",
			Organization: model.CommitteeMemberOrganization{Name: "Example"},
			Voting:       model.CommitteeMemberVotingInfo{Status: "Voting Rep"},
		}}, false, true)
		require.NoError(t, err)
		assert.Equal(t, want, created.DataIssues)
		reread, _, err := repo.GetMember(context.Background(), created.UID)
		require.NoError(t, err)
		assert.Equal(t, want, reread.DataIssues)
	})
}
