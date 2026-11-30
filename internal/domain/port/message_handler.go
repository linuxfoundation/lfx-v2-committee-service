// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package port

import "context"

// CommitteeAttributeHandler handles request/reply messages from other services
// querying committee attribute data.
type CommitteeAttributeHandler interface {
	// HandleCommitteeGetAttribute handles committee get attribute messages
	HandleCommitteeGetAttribute(ctx context.Context, msg TransportMessenger, attribute string) ([]byte, error)
	// HandleCommitteeGetProject resolves a committee UID to its owning project UID.
	// Request payload: JSON-encoded GetCommitteeProjectRequest (pkg/api).
	// Success reply: JSON-encoded GetCommitteeProjectResponse with ProjectUID set.
	// Not-found reply: JSON-encoded GetCommitteeProjectResponse with Error set to "not found".
	HandleCommitteeGetProject(ctx context.Context, msg TransportMessenger) ([]byte, error)
	// HandleCommitteeNameToUID resolves a committee's UID from its project UID + name.
	// Request payload: JSON-encoded CommitteeNameToUIDRequest (pkg/api).
	// Reply: JSON-encoded CommitteeNameToUIDResponse. An empty CommitteeUID is a normal
	// (non-error) miss.
	HandleCommitteeNameToUID(ctx context.Context, msg TransportMessenger) ([]byte, error)
}

// CommitteeMemberHandler handles member-related messages: responding to external
// list-members queries, reacting to committee-change events that require member re-sync,
// and keeping the total_members counter accurate via durable stream events.
type CommitteeMemberHandler interface {
	// HandleCommitteeListMembers handles committee list members messages
	HandleCommitteeListMembers(ctx context.Context, msg TransportMessenger) ([]byte, error)
	// HandleCommitteeUpdated handles committee updated events and re-syncs denormalized member data
	HandleCommitteeUpdated(ctx context.Context, msg TransportMessenger) ([]byte, error)
	// HandleCommitteeTotalMembersSync reacts to committee_member.created and committee_member.deleted
	// stream events and updates the total_members counter on the committee record.
	HandleCommitteeTotalMembersSync(ctx context.Context, msg StreamMessenger) error
	// HandleCommitteeSettingsDataIssues reacts to committee_settings.updated events and refreshes
	// the members' data issues when business_email_required changed.
	HandleCommitteeSettingsDataIssues(ctx context.Context, msg TransportMessenger) ([]byte, error)
}

// CommitteeMailingListHandler handles events from mailing-list-api.
type CommitteeMailingListHandler interface {
	// HandleCommitteeMailingListChanged handles mailing list status change events from mailing-list-api
	HandleCommitteeMailingListChanged(ctx context.Context, msg TransportMessenger) ([]byte, error)
}

// CommitteeNotificationHandler handles events that trigger notification emails to committee members.
type CommitteeNotificationHandler interface {
	// HandleCommitteeMemberCreated sends a notification email when a member is added to a committee.
	HandleCommitteeMemberCreated(ctx context.Context, msg TransportMessenger) ([]byte, error)
	// HandleCommitteeMemberDeleted sends a removal notification email when an LF committee
	// member is deleted. Non-LF members receive no notification.
	HandleCommitteeMemberDeleted(ctx context.Context, msg TransportMessenger) ([]byte, error)
	// HandleCommitteeSettingsUpdated sends notification emails when Writers/Auditors are added,
	// have their role-set changed, or are fully removed from the committee.
	HandleCommitteeSettingsUpdated(ctx context.Context, msg TransportMessenger) ([]byte, error)
	// HandleInviteAccepted processes an invite acceptance event from the invite service.
	// It locates the settings record that owns the invite, promotes the user from non-LFID
	// (email-only) to LFID (username set, invite cleared), and fires FGA + indexer messages.
	HandleInviteAccepted(ctx context.Context, msg TransportMessenger) ([]byte, error)
	// HandleCommitteeDocumentCreated sends notification emails to all LFID members, writers, and
	// auditors of the committee when a new file document is uploaded. Best-effort: send errors
	// are logged but not returned.
	HandleCommitteeDocumentCreated(ctx context.Context, msg TransportMessenger) ([]byte, error)
	// HandleCommitteeLinkCreated sends notification emails to all LFID members, writers, and
	// auditors of the committee when a new link is added. Best-effort: send errors are logged
	// but not returned.
	HandleCommitteeLinkCreated(ctx context.Context, msg TransportMessenger) ([]byte, error)
	// HandleCommitteeApplicationSubmitted fans out notification emails to all LFID writers
	// when a new application is submitted (or reinstated). Best-effort: send errors are logged
	// but not returned.
	HandleCommitteeApplicationSubmitted(ctx context.Context, msg TransportMessenger) ([]byte, error)
	// HandleCommitteeApplicationUpdated sends a notification email to the applicant when their
	// application is approved or rejected. Best-effort: send errors are logged but not returned.
	HandleCommitteeApplicationUpdated(ctx context.Context, msg TransportMessenger) ([]byte, error)
}

// WeeklyBriefGenerateHandler handles the durable async weekly-brief generation
// workflow, reacting to generate-requested stream events.
type WeeklyBriefGenerateHandler interface {
	// HandleGenerateWeeklyBriefRequested runs the async Fulfill phase (source
	// gather → LLM → finalize) for a claimed weekly brief.
	HandleGenerateWeeklyBriefRequested(ctx context.Context, msg StreamMessenger) error
}

// UserEmailSyncHandler reacts to upstream user-email change events that may require
// re-resolving the username of affected committee members.
type UserEmailSyncHandler interface {
	// HandleUserEmailChanged reacts to a user-email change event from the durable
	// user-email-events stream. The caller (infrastructure layer) owns ACK/NAK.
	HandleUserEmailChanged(ctx context.Context, msg StreamMessenger) error
}

// UserEventHandler handles user lifecycle events from external services.
type UserEventHandler interface {
	// HandleUserDeleted scrubs the deleted user's username from committee members
	// and settings writers/auditors that still carry it.
	HandleUserDeleted(ctx context.Context, msg TransportMessenger) ([]byte, error)
}

// MessageHandler is the aggregate interface for all inbound NATS message handlers.
type MessageHandler interface {
	CommitteeAttributeHandler
	CommitteeMemberHandler
	CommitteeMailingListHandler
	CommitteeNotificationHandler
	WeeklyBriefGenerateHandler
	UserEmailSyncHandler
	UserEventHandler
}
