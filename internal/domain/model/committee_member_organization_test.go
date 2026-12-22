// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package model

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCommitteeMemberOrganization_IsNone(t *testing.T) {
	tests := []struct {
		name string
		org  CommitteeMemberOrganization
		want bool
	}{
		{name: "empty is not explicit", org: CommitteeMemberOrganization{}},
		{name: "whitespace is not explicit", org: CommitteeMemberOrganization{ID: " ", Name: " "}},
		{name: "placeholder id", org: CommitteeMemberOrganization{ID: "0014100001NrJWnAAN"}, want: true},
		{name: "placeholder name without an id", org: CommitteeMemberOrganization{Name: NoOrganizationName}, want: true},
		{name: "placeholder name ignores case and whitespace", org: CommitteeMemberOrganization{Name: "  individual - no account "}, want: true},
		{name: "a real id wins over the placeholder name", org: CommitteeMemberOrganization{ID: "001B000000IqhSLIAZ", Name: NoOrganizationName}},
		{name: "another name", org: CommitteeMemberOrganization{Name: "Individual"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, tt.org.IsNone())
		})
	}
}

func TestCommitteeMember_ValidateCreate_NoOrganization(t *testing.T) {
	for _, committee := range []*Committee{dataIssuesCommittee(true, false), dataIssuesCommittee(false, true)} {
		require.NoError(t, dataIssuesMember("", NoOrganizationName, "", "Voting Rep").ValidateCreate(committee))
		require.ErrorContains(t, dataIssuesMember("", "", "", "Voting Rep").ValidateCreate(committee), "organization id or organization name and domain are required")
		require.ErrorContains(t, dataIssuesMember("", "Example", "", "Voting Rep").ValidateCreate(committee), "organization id or organization name and domain are required")
	}
}

func TestCommitteeMember_NoOrganization_MembershipSeat(t *testing.T) {
	const wantErr = "an organization is required for a member appointed by Membership Entitlement"
	voting := dataIssuesCommittee(true, false)
	tests := []struct {
		name        string
		committee   *Committee
		status      string
		appointedBy string
		rejected    bool
	}{
		{name: "voting rep from a membership", committee: voting, status: "Voting Rep", appointedBy: "Membership Entitlement", rejected: true},
		{name: "alternate from a membership", committee: voting, status: "Alternate Voting Rep", appointedBy: "Membership Entitlement", rejected: true},
		{name: "observer from a membership", committee: voting, status: "Observer", appointedBy: "Membership Entitlement", rejected: true},
		{name: "voting rep from the community", committee: voting, status: "Voting Rep", appointedBy: "Community"},
		{name: "voting rep with no appointment", committee: voting, status: "Voting Rep"},
		{name: "business email only, from a membership", committee: dataIssuesCommittee(false, true), appointedBy: "Membership Entitlement", rejected: true},
		{name: "business email only, from the community", committee: dataIssuesCommittee(false, true), appointedBy: "Community"},
		{name: "organization not required", committee: dataIssuesCommittee(false, false), appointedBy: "Membership Entitlement"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// The website a v1-synced individual can carry must not count as an organization.
			for _, website := range []string{"", "http://placeholder.example"} {
				member := dataIssuesMember("", NoOrganizationName, website, tt.status)
				member.AppointedBy = tt.appointedBy
				err := member.ValidateCreate(tt.committee)
				issues := member.ComputeDataIssues(tt.committee, false)
				if tt.rejected {
					require.ErrorContains(t, err, wantErr)
					assert.Contains(t, issues, DataIssueOrganizationMissing)
					continue
				}
				require.NoError(t, err)
				assert.NotContains(t, issues, DataIssueOrganizationMissing)
			}
		})
	}

	t.Run("a real organization is accepted", func(t *testing.T) {
		member := dataIssuesMember("", "Example", "https://company.example", "Voting Rep")
		member.AppointedBy = "Membership Entitlement"
		require.NoError(t, member.ValidateCreate(voting))
	})

	t.Run("a stored placeholder id is no organization whatever the name", func(t *testing.T) {
		member := dataIssuesMember("0014100001NrJWnAAN", "Example", "https://company.example", "Voting Rep")
		member.AppointedBy = "Community"
		assert.Equal(t, []string{DataIssueOrganizationNotMember}, member.ComputeDataIssues(voting, true))
		member.AppointedBy = "Membership Entitlement"
		assert.Equal(t, []string{DataIssueOrganizationMissing, DataIssueOrganizationNotMember}, member.ComputeDataIssues(voting, true))
	})
}

func TestIsMembershipEntitlement(t *testing.T) {
	cases := []struct {
		in   string
		want bool
	}{
		{"Membership Entitlement", true},
		{"membership entitlement", true},        // case-insensitive
		{"MEMBERSHIP ENTITLEMENT", true},        // case-insensitive
		{"  Membership Entitlement  ", true},    // surrounding whitespace trimmed
		{"\tMembership Entitlement\n", true},    // other whitespace trimmed
		{"", false},                             // empty
		{"   ", false},                          // whitespace-only
		{"Community", false},                    // other appointment type
		{"Membership", false},                   // partial match must not pass
		{"Membership Entitlement Extra", false}, // superset must not pass
	}
	for _, c := range cases {
		assert.Equalf(t, c.want, IsMembershipEntitlement(c.in), "input=%q", c.in)
	}
}
