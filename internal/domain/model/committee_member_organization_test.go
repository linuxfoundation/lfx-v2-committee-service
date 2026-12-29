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
		{name: "second placeholder id", org: CommitteeMemberOrganization{ID: "001QP00000d1O8QYAU", Name: "Individual - No Account 20"}, want: true},
		{name: "second placeholder name without an id", org: CommitteeMemberOrganization{Name: "Individual - No Account 20"}, want: true},
		{name: "third placeholder id", org: CommitteeMemberOrganization{ID: "001Kc000002THcsIAG", Name: "individual with no account"}, want: true},
		{name: "third placeholder name without an id", org: CommitteeMemberOrganization{Name: "Individual With No Account"}, want: true},
		{name: "a real id wins over the placeholder name", org: CommitteeMemberOrganization{ID: "001B000000IqhSLIAZ", Name: NoOrganizationName}},
		{name: "another name", org: CommitteeMemberOrganization{Name: "Individual"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, tt.org.IsNone())
		})
	}
}

func TestCommitteeMemberOrganization_NormalizeNone(t *testing.T) {
	tests := []struct {
		name string
		org  CommitteeMemberOrganization
		want CommitteeMemberOrganization
	}{
		{name: "case and whitespace variant", org: CommitteeMemberOrganization{Name: " individual - no account "}, want: CommitteeMemberOrganization{Name: NoOrganizationName}},
		{name: "another placeholder name keeps the website", org: CommitteeMemberOrganization{Name: "Individual - No Account 20", Website: "http://placeholder.example"}, want: CommitteeMemberOrganization{Name: NoOrganizationName, Website: "http://placeholder.example"}},
		{name: "a stored placeholder id is left unchanged", org: CommitteeMemberOrganization{ID: "0014100001NrJWnAAN", Name: "Example"}, want: CommitteeMemberOrganization{ID: "0014100001NrJWnAAN", Name: "Example"}},
		{name: "a real organization is left unchanged", org: CommitteeMemberOrganization{Name: "Example"}, want: CommitteeMemberOrganization{Name: "Example"}},
		{name: "empty stays empty"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.org.NormalizeNone()
			assert.Equal(t, tt.want, tt.org)
		})
	}
}

// Validation and data issues must agree on this rule, so each case checks both.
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
