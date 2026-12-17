// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package model_test

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/linuxfoundation/lfx-v2-committee-service/internal/domain/model"
)

func rosterTestMember() *model.CommitteeMember {
	return &model.CommitteeMember{CommitteeMemberBase: model.CommitteeMemberBase{
		UID:               "member-1",
		Username:          "first-last",
		Avatar:            "https://example.com/avatar.png",
		Email:             "first.last@example.com",
		FirstName:         "First",
		LastName:          "Last",
		JobTitle:          "Engineer",
		LinkedInProfile:   "https://www.linkedin.com/in/first-last",
		Role:              model.CommitteeMemberRole{Name: "Chair"},
		AppointedBy:       "Community",
		Status:            "Active",
		Voting:            model.CommitteeMemberVotingInfo{Status: "Voting Rep"},
		Organization:      model.CommitteeMemberOrganization{ID: "org-1", Name: "Example Org", Website: "example.com"},
		CommitteeUID:      "committee-1",
		CommitteeName:     "Technical Steering Committee",
		CommitteeCategory: "Technical",
		ProjectUID:        "project-1",
		ProjectSlug:       "example-project",
		DataIssues:        []string{model.DataIssueOrganizationNotMember},
		CreatedAt:         time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC),
		UpdatedAt:         time.Date(2026, 2, 3, 4, 5, 6, 0, time.UTC),
	}}
}

func TestCommitteeMember_Roster(t *testing.T) {
	t.Run("keeps the roster fields and drops e-mail, LinkedIn and data issues", func(t *testing.T) {
		member := rosterTestMember()
		raw, err := json.Marshal(member.Roster())
		require.NoError(t, err)

		var data map[string]any
		require.NoError(t, json.Unmarshal(raw, &data))
		for _, key := range []string{"email", "linkedin_profile", "data_issues"} {
			assert.NotContains(t, data, key, "the roster record must not carry %s, not even empty", key)
		}
		assert.NotContains(t, string(raw), member.Email)
		assert.NotContains(t, string(raw), member.LinkedInProfile)

		assert.Equal(t, "member-1", data["uid"])
		assert.Equal(t, "first-last", data["username"])
		assert.Equal(t, "First", data["first_name"])
		assert.Equal(t, "Last", data["last_name"])
		assert.Equal(t, "Engineer", data["job_title"])
		assert.Equal(t, map[string]any{"name": "Chair"}, data["role"])
		assert.Equal(t, map[string]any{"status": "Voting Rep"}, data["voting"])
		assert.Equal(t, map[string]any{"id": "org-1", "name": "Example Org", "website": "example.com"}, data["organization"])
		assert.Equal(t, "committee-1", data["committee_uid"])
	})

	t.Run("nil member", func(t *testing.T) {
		var member *model.CommitteeMember
		assert.Nil(t, member.Roster())
	})
}

func TestCommitteeMemberRoster_Tags(t *testing.T) {
	roster := rosterTestMember().Roster()
	assert.Equal(t, []string{
		"member-1",
		"committee_member_uid:member-1",
		"committee_uid:committee-1",
		"committee_category:Technical",
		"project_uid:project-1",
		"project_slug:example-project",
		"username:first-last",
		"voting_status:Voting Rep",
		"organization_id:org-1",
		"organization_name:Example Org",
		"organization_website:example.com",
	}, roster.Tags())

	for _, tag := range roster.Tags() {
		assert.False(t, strings.HasPrefix(tag, "email:"), tag)
		assert.False(t, strings.HasPrefix(tag, "data_issue:"), tag)
	}

	empty := (&model.CommitteeMember{}).Roster()
	assert.Empty(t, empty.Tags(), "empty values produce no tags")
}

func TestCommitteeMemberRoster_IndexingConfig(t *testing.T) {
	member := rosterTestMember()
	config := member.Roster().IndexingConfig()

	assert.Equal(t, "member-1", config.ObjectID)
	assert.Equal(t, "committee:committee-1", config.AccessCheckObject)
	assert.Equal(t, "roster_viewer", config.AccessCheckRelation)
	assert.Equal(t, "committee:committee-1", config.HistoryCheckObject)
	assert.Equal(t, "auditor", config.HistoryCheckRelation)
	assert.Nil(t, config.Public, "a public roster is granted through roster_viewer, never the indexer's public bypass")
	assert.Equal(t, []string{"committee:committee-1"}, config.ParentRefs)
	assert.Equal(t, "First Last Example Org", config.Fulltext)
	assert.NotContains(t, config.Fulltext, member.Email)
	assert.Equal(t, []string{"Technical Steering Committee", "First", "Last", "first-last", "First Last"}, config.NameAndAliases)
	assert.Equal(t, "First", config.SortName)
	assert.Equal(t, member.Roster().Tags(), config.Tags)
}
