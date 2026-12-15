// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package constants

const (
	// RelationParent is the relation name for the parent of an object.
	RelationParent = "parent"
	// RelationProject is the relation name for the project of an object.
	RelationProject = "project"
	// RelationWriter is the relation name for the writer of an object.
	RelationWriter = "writer"
	// RelationAuditor is the relation name for the auditor of an object.
	RelationAuditor = "auditor"
	// RelationMember is the relation name for a member of an object.
	RelationMember = "member"
	// RelationCommittee is the relation name linking a child object to its parent committee.
	RelationCommittee = "committee"
	// RelationInvitee is the relation name for the invitee of a committee_invite.
	RelationInvitee = "invitee"
	// RelationApplicant is the relation name for the applicant of a committee_application.
	RelationApplicant = "applicant"
	// RelationRosterViewer is the committee relation that may read the e-mail-free member roster.
	RelationRosterViewer = "roster_viewer"
	// RelationCommitteeForMemberRosterAccess is the committee relation that, when it points at the
	// committee itself, makes the committee's members roster viewers.
	RelationCommitteeForMemberRosterAccess = "committee_for_member_roster_access"
)

const (
	// MemberVisibilityBasicProfile is the member_visibility value that shows the roster
	// (names, roles and organizations, never e-mail) to everyone who can view the committee.
	MemberVisibilityBasicProfile = "basic_profile"
)
