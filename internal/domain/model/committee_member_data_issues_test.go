// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package model

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func dataIssuesCommittee(enableVoting, businessEmailRequired bool) *Committee {
	return &Committee{
		CommitteeBase:     CommitteeBase{UID: "committee-1", EnableVoting: enableVoting},
		CommitteeSettings: &CommitteeSettings{BusinessEmailRequired: businessEmailRequired},
	}
}

func dataIssuesMember(orgID, orgName, orgWebsite, votingStatus string) *CommitteeMember {
	return &CommitteeMember{CommitteeMemberBase: CommitteeMemberBase{
		UID:          "member-1",
		Email:        "first.last@example.com",
		FirstName:    "First",
		LastName:     "Last",
		Voting:       CommitteeMemberVotingInfo{Status: votingStatus},
		Organization: CommitteeMemberOrganization{ID: orgID, Name: orgName, Website: orgWebsite},
	}}
}

func TestCommitteeMember_ComputeDataIssues(t *testing.T) {
	const orgID = "001B000000IqhSLIAZ"
	tests := []struct {
		name         string
		committee    *Committee
		member       *CommitteeMember
		appointedBy  string
		orgNotMember bool
		want         []string
	}{
		{
			name:      "no requirements and a clean member has no issues",
			committee: dataIssuesCommittee(false, false),
			member:    dataIssuesMember("", "", "", ""),
		},
		{
			name:      "voting committee with org id and status has no issues",
			committee: dataIssuesCommittee(true, false),
			member:    dataIssuesMember(orgID, "Example", "", "Voting Rep"),
		},
		{
			name:      "voting committee without org id or status",
			committee: dataIssuesCommittee(true, false),
			member:    dataIssuesMember("", "", "", ""),
			want:      []string{DataIssueOrganizationMissing, DataIssueVotingStatusMissing},
		},
		{
			name:      "name and website without an id count as organization information",
			committee: dataIssuesCommittee(false, true),
			member:    dataIssuesMember("", "Example", "https://example.com", ""),
		},
		{
			name:      "name and website without an id satisfy a voting committee's organization requirement",
			committee: dataIssuesCommittee(true, false),
			member:    dataIssuesMember("", "Example", "https://example.com", "Voting Rep"),
		},
		{
			name:      "name without a website is organization_missing",
			committee: dataIssuesCommittee(false, true),
			member:    dataIssuesMember("", "Example", "", ""),
			want:      []string{DataIssueOrganizationMissing},
		},
		{
			name:      "an explicit no organization is not organization_missing",
			committee: dataIssuesCommittee(true, true),
			member:    dataIssuesMember("", " individual - no account ", "", "Voting Rep"),
		},
		{
			name:      "website without a name is organization_missing",
			committee: dataIssuesCommittee(false, true),
			member:    dataIssuesMember("", "", "https://example.com", ""),
			want:      []string{DataIssueOrganizationMissing},
		},
		{
			name:      "whitespace-only name and website are organization_missing",
			committee: dataIssuesCommittee(false, true),
			member:    dataIssuesMember("", "  ", "\t", ""),
			want:      []string{DataIssueOrganizationMissing},
		},
		{
			name:      "whitespace-only website with a name is organization_missing",
			committee: dataIssuesCommittee(false, true),
			member:    dataIssuesMember("", "Example", "   ", ""),
			want:      []string{DataIssueOrganizationMissing},
		},
		{
			name:      "whitespace-only id is organization_missing",
			committee: dataIssuesCommittee(false, true),
			member:    dataIssuesMember("   ", "", "", ""),
			want:      []string{DataIssueOrganizationMissing},
		},
		{
			name:      "organization information is not required when the committee has no requirement",
			committee: dataIssuesCommittee(false, false),
			member:    dataIssuesMember("", "Example", "", ""),
		},
		{
			name:      "business email required alone does not need a voting status",
			committee: dataIssuesCommittee(false, true),
			member:    dataIssuesMember(orgID, "", "", ""),
		},
		{
			name:      "None voting status is missing on a voting committee",
			committee: dataIssuesCommittee(true, false),
			member:    dataIssuesMember(orgID, "", "", "none"),
			want:      []string{DataIssueVotingStatusMissing},
		},
		{
			name:      "None voting status is fine on a non-voting committee",
			committee: dataIssuesCommittee(false, false),
			member:    dataIssuesMember("", "", "", "None"),
		},
		{
			name:         "organization_not_member applies on any committee",
			committee:    dataIssuesCommittee(false, false),
			member:       dataIssuesMember(orgID, "", "", ""),
			orgNotMember: true,
			want:         []string{DataIssueOrganizationNotMember},
		},
		{
			name:         "organization_not_member needs an id",
			committee:    dataIssuesCommittee(false, false),
			member:       dataIssuesMember("", "", "", ""),
			orgNotMember: true,
		},
		{
			name:         "codes come in a fixed order",
			committee:    dataIssuesCommittee(true, true),
			member:       dataIssuesMember(orgID, "", "", ""),
			orgNotMember: true,
			want:         []string{DataIssueOrganizationNotMember, DataIssueVotingStatusMissing},
		},
		{
			name:         "a stored placeholder id is no organization whatever the name",
			committee:    dataIssuesCommittee(true, false),
			member:       dataIssuesMember("0014100001NrJWnAAN", "Example", "https://company.example", "Voting Rep"),
			appointedBy:  "Community",
			orgNotMember: true,
			want:         []string{DataIssueOrganizationNotMember},
		},
		{
			name:         "a stored placeholder id does not meet a membership seat",
			committee:    dataIssuesCommittee(true, false),
			member:       dataIssuesMember("0014100001NrJWnAAN", "Example", "https://company.example", "Voting Rep"),
			appointedBy:  "Membership Entitlement",
			orgNotMember: true,
			want:         []string{DataIssueOrganizationMissing, DataIssueOrganizationNotMember},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.member.AppointedBy = tt.appointedBy
			assert.Equal(t, tt.want, tt.member.ComputeDataIssues(tt.committee, tt.orgNotMember))
		})
	}
}

func TestCommitteeMember_RefreshSettingsDataIssues(t *testing.T) {
	tests := []struct {
		name        string
		committee   *Committee
		stored      []string
		member      *CommitteeMember
		want        []string
		wantChanged bool
	}{
		{
			name:        "voting turned on adds the settings-dependent codes",
			committee:   dataIssuesCommittee(true, false),
			member:      dataIssuesMember("", "", "", ""),
			want:        []string{DataIssueOrganizationMissing, DataIssueVotingStatusMissing},
			wantChanged: true,
		},
		{
			name:        "voting turned off removes them",
			committee:   dataIssuesCommittee(false, false),
			stored:      []string{DataIssueOrganizationMissing, DataIssueVotingStatusMissing},
			member:      dataIssuesMember("", "", "", ""),
			wantChanged: true,
		},
		{
			name:      "stored organization_not_member is kept",
			committee: dataIssuesCommittee(false, false),
			stored:    []string{DataIssueOrganizationNotMember},
			member:    dataIssuesMember("001B000000IqhSLIAZ", "", "", ""),
			want:      []string{DataIssueOrganizationNotMember},
		},
		{
			name:      "unchanged codes report no change",
			committee: dataIssuesCommittee(false, true),
			stored:    []string{DataIssueOrganizationMissing},
			member:    dataIssuesMember("", "", "", ""),
			want:      []string{DataIssueOrganizationMissing},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.member.DataIssues = tt.stored
			assert.Equal(t, tt.wantChanged, tt.member.RefreshSettingsDataIssues(tt.committee))
			assert.Equal(t, tt.want, tt.member.DataIssues)
		})
	}
}

func TestCommitteeMember_ValidateUpdate_SettingsRulesOnlyOnRelevantChanges(t *testing.T) {
	const orgRequiredError = "organization id or organization name and domain are required when business email is required or voting is enabled"
	const noneError = `voting_status "None" is not allowed on voting-enabled committees`

	withJobTitle := func(m *CommitteeMember, title string) *CommitteeMember {
		c := *m
		c.JobTitle = title
		return &c
	}
	nonCompliant := dataIssuesMember("", "", "", "")
	noOrganization := func(appointedBy string) *CommitteeMember {
		m := dataIssuesMember("", NoOrganizationName, "", "Voting Rep")
		m.AppointedBy = appointedBy
		return m
	}
	membershipSeat := func(orgName, orgWebsite string) *CommitteeMember {
		m := dataIssuesMember("", orgName, orgWebsite, "Voting Rep")
		m.AppointedBy = "Membership Entitlement"
		return m
	}

	tests := []struct {
		name      string
		committee *Committee
		incoming  *CommitteeMember
		existing  *CommitteeMember
		opts      MemberValidationOptions
		wantErr   string
	}{
		{
			name:      "unrelated edit on a member without organization succeeds",
			committee: dataIssuesCommittee(true, true),
			incoming:  withJobTitle(nonCompliant, "Engineer"),
			existing:  nonCompliant,
		},
		{
			name:      "changing the organization runs the organization rule",
			committee: dataIssuesCommittee(true, false),
			incoming:  dataIssuesMember("", "Example", "", "Voting Rep"),
			existing:  dataIssuesMember("", "", "", "Voting Rep"),
			wantErr:   orgRequiredError,
		},
		{
			name:      "changing the voting status runs the voting rule",
			committee: dataIssuesCommittee(true, false),
			incoming:  dataIssuesMember("001B000000IqhSLIAZ", "", "", "None"),
			existing:  dataIssuesMember("001B000000IqhSLIAZ", "", "", "Voting Rep"),
			wantErr:   noneError,
		},
		{
			name:      "changing the voting status runs the organization rule, which defaults a completely empty organization to the individual sentinel",
			committee: dataIssuesCommittee(true, false),
			incoming:  dataIssuesMember("", "", "", "Voting Rep"),
			existing:  dataIssuesMember("", "", "", "Observer"),
		},
		{
			name:      "internal writes skip the rules even when the fields change",
			committee: dataIssuesCommittee(true, false),
			incoming:  dataIssuesMember("", "", "", "None"),
			existing:  dataIssuesMember("001B000000IqhSLIAZ", "", "", "Voting Rep"),
			opts:      MemberValidationOptions{SkipSettingsRules: true},
		},
		{
			name:      "whitespace alone is not a change",
			committee: dataIssuesCommittee(true, false),
			incoming:  dataIssuesMember(" ", "", "", " None "),
			existing:  dataIssuesMember("", "", "", "None"),
		},
		{
			name:      "None replacing an empty voting status is not a change",
			committee: dataIssuesCommittee(true, true),
			incoming:  withJobTitle(dataIssuesMember("", "", "", "None"), "Engineer"),
			existing:  nonCompliant,
		},
		{
			name:      "an empty voting status replacing None is not a change",
			committee: dataIssuesCommittee(true, true),
			incoming:  withJobTitle(nonCompliant, "Engineer"),
			existing:  dataIssuesMember("", "", "", "None"),
		},
		{
			name:      "an organization change may carry None over an empty voting status",
			committee: dataIssuesCommittee(true, false),
			incoming:  dataIssuesMember("001B000000IqhSLIAZ", "", "", "None"),
			existing:  nonCompliant,
		},
		{
			name:      "becoming a membership seat runs the organization rule",
			committee: dataIssuesCommittee(true, false),
			incoming:  noOrganization("Membership Entitlement"),
			existing:  noOrganization("Community"),
			wantErr:   "an organization is required for a member appointed by Membership Entitlement",
		},
		{
			name:      "unrelated edit on a membership seat without organization succeeds",
			committee: dataIssuesCommittee(true, false),
			incoming:  withJobTitle(noOrganization("Membership Entitlement"), "Engineer"),
			existing:  noOrganization("Membership Entitlement"),
		},
		{
			name:      "resending a variant of the stored no organization name is not a change",
			committee: dataIssuesCommittee(true, false),
			incoming:  membershipSeat("Individual - No Account 20", ""),
			existing:  noOrganization("Membership Entitlement"),
		},
		{
			name:      "replacing a real organization with a no organization variant is a change",
			committee: dataIssuesCommittee(true, false),
			incoming:  membershipSeat("Individual - No Account 20", ""),
			existing:  membershipSeat("Example", "https://example.com"),
			wantErr:   "an organization is required for a member appointed by Membership Entitlement",
		},
		{
			name:      "email is still required when the settings rules are skipped",
			committee: dataIssuesCommittee(false, false),
			incoming:  &CommitteeMember{},
			existing:  &CommitteeMember{},
			wantErr:   "email is required",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.incoming.ValidateUpdateWithOptions(tt.committee, tt.existing, tt.opts)
			if tt.wantErr == "" {
				assert.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Equal(t, tt.wantErr, err.Error())
		})
	}
}

func TestCommitteeMember_ValidateCreateWithExistingStatus(t *testing.T) {
	committee := dataIssuesCommittee(true, false)
	member := dataIssuesMember("001B000000IqhSLIAZ", "", "", "None")

	err := member.ValidateCreate(committee)
	require.Error(t, err, "a plain create on a voting committee rejects None")

	assert.NoError(t, member.ValidateCreateWithExistingStatus(committee, "None"),
		"a reassignment carrying None over from the replaced seat is exempt, as an update would be")

	noOrg := dataIssuesMember("", "", "", "Voting Rep")
	assert.NoError(t, noOrg.ValidateCreateWithExistingStatus(committee, "None"),
		"a completely empty organization on a reassignment defaults to the individual sentinel, as it would on any other write")
	assert.Equal(t, NoOrganizationName, noOrg.Organization.Name)
}

// TestCommitteeMember_IndividualSentinel_SurvivesLaterRevalidation is a regression test for the
// sentinel being rejected on its own later re-validation (PR #320 review feedback): a member
// created with no organization at all is assigned the NoOrganizationName sentinel, and a
// later update that re-runs the organization rule for an unrelated reason (here, a voting status
// change) must not reject that already-persisted sentinel.
func TestCommitteeMember_IndividualSentinel_SurvivesLaterRevalidation(t *testing.T) {
	committee := dataIssuesCommittee(true, false)

	created := dataIssuesMember("", "", "", "Observer")
	require.NoError(t, created.ValidateCreateWithExistingStatus(committee, ""))
	assert.Equal(t, NoOrganizationName, created.Organization.Name,
		"a true individual member is assigned the sentinel on create")

	existing := *created
	incoming := *created
	incoming.Voting.Status = "Voting Rep"

	err := incoming.ValidateUpdateWithOptions(committee, &existing, MemberValidationOptions{})
	require.NoError(t, err, "an unrelated voting-status change must not reject the member's own already-persisted sentinel")
	assert.Equal(t, NoOrganizationName, incoming.Organization.Name,
		"the sentinel is left untouched, not reassigned")
}

// TestCommitteeMember_ValidateOrganizationFields_OrganizationSupplied covers PR #320 review
// feedback (Issue B): a caller whose organization object was supplied but trimmed/sanitized away
// to nothing must be rejected rather than silently defaulted to the individual sentinel, while a
// caller who never supplied organization data at all still gets the sentinel.
func TestCommitteeMember_ValidateOrganizationFields_OrganizationSupplied(t *testing.T) {
	committee := dataIssuesCommittee(true, false)

	supplied := dataIssuesMember("", "", "", "Voting Rep")
	supplied.OrganizationSupplied = true
	err := supplied.ValidateCreate(committee)
	require.Error(t, err, "organization data that was supplied but ended up empty must be rejected, not defaulted")
	assert.Equal(t, "organization id or organization name and domain are required when business email is required or voting is enabled", err.Error())
	assert.Empty(t, supplied.Organization.Name, "the sentinel must not be assigned when OrganizationSupplied is true")

	notSupplied := dataIssuesMember("", "", "", "Voting Rep")
	require.NoError(t, notSupplied.ValidateCreate(committee))
	assert.Equal(t, NoOrganizationName, notSupplied.Organization.Name,
		"a caller who never supplied organization data at all still gets the sentinel")
}

func TestCommitteeMember_Tags_DataIssues(t *testing.T) {
	member := dataIssuesMember("", "", "", "")
	member.DataIssues = []string{DataIssueOrganizationMissing, DataIssueVotingStatusMissing}
	tags := member.Tags()
	assert.Contains(t, tags, "data_issue:organization_missing")
	assert.Contains(t, tags, "data_issue:voting_status_missing")

	member.DataIssues = nil
	for _, tag := range member.Tags() {
		assert.NotContains(t, tag, "data_issue:")
	}
}

func TestInternalMemberWriteContext(t *testing.T) {
	ctx := context.Background()
	assert.False(t, IsInternalMemberWrite(ctx))
	assert.True(t, IsInternalMemberWrite(WithInternalMemberWrite(ctx)))
}
