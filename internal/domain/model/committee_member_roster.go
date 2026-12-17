// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package model

import (
	"fmt"
	"strings"
	"time"

	indexertypes "github.com/linuxfoundation/lfx-v2-indexer-service/pkg/types"

	"github.com/linuxfoundation/lfx-v2-committee-service/pkg/constants"
)

// CommitteeMemberRoster is the roster projection of a committee member: the fields a
// committee#roster_viewer may read. It lists its fields explicitly so a field added to
// CommitteeMemberBase never reaches the roster without a decision. It has no e-mail, no
// LinkedIn profile and no data issues.
type CommitteeMemberRoster struct {
	UID               string                      `json:"uid"`
	Username          string                      `json:"username,omitempty"`
	Avatar            string                      `json:"avatar,omitempty"`
	FirstName         string                      `json:"first_name"`
	LastName          string                      `json:"last_name"`
	JobTitle          string                      `json:"job_title,omitempty"`
	Role              CommitteeMemberRole         `json:"role"`
	AppointedBy       string                      `json:"appointed_by"`
	Status            string                      `json:"status"`
	Voting            CommitteeMemberVotingInfo   `json:"voting"`
	Organization      CommitteeMemberOrganization `json:"organization"`
	CommitteeUID      string                      `json:"committee_uid"`
	CommitteeName     string                      `json:"committee_name"`
	CommitteeCategory string                      `json:"committee_category"`
	ProjectUID        string                      `json:"project_uid,omitempty"`
	ProjectSlug       string                      `json:"project_slug,omitempty"`
	CreatedAt         time.Time                   `json:"created_at"`
	UpdatedAt         time.Time                   `json:"updated_at"`
}

// Roster returns the member's roster projection, or nil for a nil member.
func (cm *CommitteeMember) Roster() *CommitteeMemberRoster {
	if cm == nil {
		return nil
	}
	return &CommitteeMemberRoster{
		UID:               cm.UID,
		Username:          cm.Username,
		Avatar:            cm.Avatar,
		FirstName:         cm.FirstName,
		LastName:          cm.LastName,
		JobTitle:          cm.JobTitle,
		Role:              cm.Role,
		AppointedBy:       cm.AppointedBy,
		Status:            cm.Status,
		Voting:            cm.Voting,
		Organization:      cm.Organization,
		CommitteeUID:      cm.CommitteeUID,
		CommitteeName:     cm.CommitteeName,
		CommitteeCategory: cm.CommitteeCategory,
		ProjectUID:        cm.ProjectUID,
		ProjectSlug:       cm.ProjectSlug,
		CreatedAt:         cm.CreatedAt,
		UpdatedAt:         cm.UpdatedAt,
	}
}

// Tags returns the roster record's search tags: the member tags without e-mail or data issues.
func (r *CommitteeMemberRoster) Tags() []string {
	if r == nil {
		return nil
	}

	var tags []string
	if r.UID != "" {
		tags = append(tags, r.UID, "committee_member_uid:"+r.UID)
	}
	for _, tag := range []struct{ prefix, value string }{
		{"committee_uid", r.CommitteeUID},
		{"committee_category", r.CommitteeCategory},
		{"project_uid", r.ProjectUID},
		{"project_slug", r.ProjectSlug},
		{"username", r.Username},
		{"voting_status", r.Voting.Status},
		{"organization_id", r.Organization.ID},
		{"organization_name", r.Organization.Name},
		{"organization_website", r.Organization.Website},
	} {
		if tag.value != "" {
			tags = append(tags, fmt.Sprintf("%s:%s", tag.prefix, tag.value))
		}
	}
	return tags
}

// IndexingConfig builds the roster record's search metadata. Reads are checked against the
// parent committee's roster_viewer relation and history against its auditor relation. The
// record is never anonymously public: a public roster is granted through roster_viewer.
func (r *CommitteeMemberRoster) IndexingConfig() *indexertypes.IndexingConfig {
	var names []string
	for _, value := range []string{r.CommitteeName, r.FirstName, r.LastName, r.Username} {
		if value != "" {
			names = append(names, value)
		}
	}
	if r.FirstName != "" && r.LastName != "" {
		names = append(names, r.FirstName+" "+r.LastName)
	}
	var fulltext []string
	for _, value := range []string{r.FirstName, r.LastName, r.Organization.Name} {
		if value != "" {
			fulltext = append(fulltext, value)
		}
	}
	committee := "committee:" + r.CommitteeUID
	return &indexertypes.IndexingConfig{
		ObjectID: r.UID, AccessCheckObject: committee, AccessCheckRelation: constants.RelationRosterViewer,
		HistoryCheckObject: committee, HistoryCheckRelation: constants.RelationAuditor,
		SortName: r.FirstName, NameAndAliases: names, ParentRefs: []string{committee},
		Tags: r.Tags(), Fulltext: strings.Join(fulltext, " "),
	}
}
