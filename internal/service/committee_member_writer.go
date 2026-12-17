// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/linuxfoundation/lfx-v2-committee-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-committee-service/internal/domain/port"
	"github.com/linuxfoundation/lfx-v2-committee-service/pkg/concurrent"
	"github.com/linuxfoundation/lfx-v2-committee-service/pkg/constants"
	errs "github.com/linuxfoundation/lfx-v2-committee-service/pkg/errors"
	"github.com/linuxfoundation/lfx-v2-committee-service/pkg/log"
	"github.com/linuxfoundation/lfx-v2-committee-service/pkg/redaction"
	"github.com/linuxfoundation/lfx-v2-committee-service/pkg/utils"
	fgatypes "github.com/linuxfoundation/lfx-v2-fga-sync/pkg/types"
)

// type committeeWriterOrchestrator from committee_writer.go

// rollbackCreatedMember removes a member that was created earlier in the same request, which also
// releases its lookup entries. It is best-effort and only logs failures.
func (uc *committeeWriterOrchestrator) rollbackCreatedMember(ctx context.Context, uid string) {
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()

	rev, errGet := uc.committeeReader.GetMemberRevision(cleanupCtx, uid)
	if errGet != nil {
		slog.ErrorContext(ctx, "failed to read committee member for rollback",
			"error", errGet,
			"member_uid", uid,
			log.PriorityCritical(),
		)
		return
	}
	if errDelete := uc.committeeWriter.DeleteMember(cleanupCtx, uid, rev); errDelete != nil {
		slog.ErrorContext(ctx, "failed to roll back committee member",
			"error", errDelete,
			"member_uid", uid,
			log.PriorityCritical(),
		)
	}
}

// memberCreateTarget is the committee state a member create runs against. CreateMembers loads it
// once per import and shares it read-only across rows.
type memberCreateTarget struct {
	committee *model.CommitteeBase
	settings  *model.CommitteeSettings
	// orgs memoizes b2b_org resolutions across the rows of one import; nil resolves directly.
	orgs *orgResolutionMemo
	// requireResolvedIdentity refuses to write a member whose identity lookup is still unresolved.
	requireResolvedIdentity bool
	// existingVotingStatus is the voting status of the seat a reassignment replaces, so a carried-over
	// "None" gets the same legacy exemption an update does. Empty for every other create.
	existingVotingStatus string
}

// CreateMember creates a new committee member includes validation and rollback support
func (uc *committeeWriterOrchestrator) CreateMember(ctx context.Context, member *model.CommitteeMember, sync bool, skipEnrichment bool) (*model.CommitteeMember, error) {
	return uc.createMember(ctx, member, sync, skipEnrichment, "")
}

// createMember is CreateMember for a member that may replace an existing seat: existingVotingStatus
// is that seat's voting status (empty for a plain create); see memberCreateTarget.
func (uc *committeeWriterOrchestrator) createMember(ctx context.Context, member *model.CommitteeMember, sync bool, skipEnrichment bool, existingVotingStatus string) (result *model.CommitteeMember, err error) {
	slog.DebugContext(ctx, "creating committee member",
		"committee_uid", member.CommitteeUID,
		"member_email", redaction.RedactEmail(member.Email),
		"member_username", redaction.Redact(member.Username),
		"sync", sync,
	)

	// createMemberIn recovers its own panics; this covers loading the committee, before anything is persisted.
	defer func() {
		if r := recover(); r != nil {
			result, err = nil, handleCreatePanic(ctx, "committee member", r, false, nil)
		}
	}()

	target, errTarget := uc.loadMemberCreateTarget(ctx, member.CommitteeUID)
	if errTarget != nil {
		return nil, errTarget
	}
	target.existingVotingStatus = existingVotingStatus

	return uc.createMemberIn(ctx, member, target, sync, skipEnrichment)
}

// loadMemberCreateTarget reads the committee and its settings that a member create validates
// against. Missing settings are treated as empty settings.
func (uc *committeeWriterOrchestrator) loadMemberCreateTarget(ctx context.Context, committeeUID string) (*memberCreateTarget, error) {
	// Step 1: Validate that the committee exists
	committee, committeeRevision, errCommittee := uc.committeeReader.GetBase(ctx, committeeUID)
	if errCommittee != nil {
		slog.ErrorContext(ctx, "committee not found",
			"error", errCommittee,
			"committee_uid", committeeUID,
		)
		return nil, errCommittee
	}

	slog.DebugContext(ctx, "committee found",
		"committee_uid", committee.UID,
		"committee_name", committee.Name,
		"committee_category", committee.Category,
		"revision", committeeRevision,
	)

	// Get committee settings to check business email requirements
	var settings *model.CommitteeSettings
	settings, _, errSettings := uc.committeeReader.GetSettings(ctx, committeeUID)
	if errSettings != nil {
		var notFoundErr errs.NotFound
		if !errors.As(errSettings, &notFoundErr) {
			slog.ErrorContext(ctx, "failed to retrieve committee settings",
				"error", errSettings,
				"committee_uid", committeeUID,
			)
			return nil, errSettings
		}
	}
	// Use empty settings if not found
	if settings == nil {
		settings = &model.CommitteeSettings{}
	}

	slog.DebugContext(ctx, "committee settings retrieved",
		"committee_uid", committeeUID,
		"business_email_required", settings.BusinessEmailRequired,
	)

	return &memberCreateTarget{committee: committee, settings: settings}, nil
}

// createMemberIn validates and persists one member against an already loaded committee, then
// publishes its messages. Single creates roll back on panic; recoverable bulk
// operations keep their forward-only durable state.
func (uc *committeeWriterOrchestrator) createMemberIn(ctx context.Context, member *model.CommitteeMember, target *memberCreateTarget, sync bool, skipEnrichment bool) (result *model.CommitteeMember, err error) {
	recoverable, canRecover := uc.memberCreateRecovery()
	canRecover = canRecover && target.requireResolvedIdentity
	var pending *port.MemberCreatePreparation
	if canRecover {
		selected, err := recoverable.FindMemberCreate(ctx, member.CommitteeUID, member.Email)
		if err != nil {
			return nil, err
		}
		if selected != nil {
			if !selected.Pending {
				return selected.Member, errs.NewConflict("member already exists in the committee")
			}
			pending = selected
			lookup := member.IdentityLookup
			member = &model.CommitteeMember{CommitteeMemberBase: selected.Member.CommitteeMemberBase, SkipNotification: selected.Intent.SkipNotification, IdentityLookup: lookup}
			// Pending snapshots can outlive user deletion or an email reassignment.
			// A retry flag must not bypass current verification of their retained identity.
			skipEnrichment = false
			member.IdentityLookup = uc.resolveMemberIdentity(ctx, member.Email)
		}
	}
	if pending == nil {
		now := time.Now()
		member.UID = uuid.New().String()
		member.CreatedAt, member.UpdatedAt = now, now
	}
	rejectPending := false

	// created marks that the member was persisted, so an unexpected panic afterwards removes it again
	var created bool
	defer func() {
		if r := recover(); r != nil {
			result, err = nil, handleCreatePanic(ctx, "committee member", r, created, func() {
				uc.rollbackCreatedMember(ctx, member.UID)
			})
		}
		if pending != nil && err != nil {
			var invalid errs.Validation
			if rejectPending || errors.As(err, &invalid) {
				cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
				defer cancel()
				if abortErr := recoverable.AbortMemberCreate(cleanupCtx, pending.Member); abortErr != nil {
					result, err = nil, abortErr
				}
			}
		}
	}()

	committee, settings := target.committee, target.settings
	member.CommitteeName = committee.Name
	member.CommitteeCategory = committee.Category
	member.ProjectUID = committee.ProjectUID
	member.ProjectSlug = committee.ProjectSlug

	// Step 2a: Accept organization.id only when it resolves to a b2b_org (LFXV2-2400).
	orgStatus, errOrg := uc.sanitizeMemberOrganization(ctx, &member.Organization, target.orgs)
	if errOrg != nil {
		slog.WarnContext(ctx, "organization id resolution unavailable; keeping organization id unchanged",
			"error", errOrg,
			"organization_id", member.Organization.ID,
			"organization_name", member.Organization.Name,
		)
	}

	// Step 2b: Validate member against committee requirements (domain validation)
	fullCommittee := &model.Committee{CommitteeBase: *committee, CommitteeSettings: settings}
	if errValidation := member.ValidateCreateWithExistingStatus(fullCommittee, target.existingVotingStatus); errValidation != nil {
		slog.WarnContext(ctx, "committee member validation failed",
			"error", errValidation,
			"member_uid", member.UID,
			"committee_uid", member.CommitteeUID,
			"committee_category", committee.Category,
			"member_email", redaction.RedactEmail(member.Email),
			"member_username", redaction.Redact(member.Username),
		)
		return nil, errValidation
	}
	member.DataIssues = MemberDataIssues(ctx, member, nil, fullCommittee, orgStatus)

	// Step 3: Validate business email domain if required
	if settings.BusinessEmailRequired {
		if errEmailValidation := uc.validateCorporateEmailDomain(ctx, member.Email); errEmailValidation != nil {
			slog.WarnContext(ctx, "corporate email domain validation failed",
				"error", errEmailValidation,
				"email", redaction.RedactEmail(member.Email),
				"committee_uid", member.CommitteeUID,
			)
			return nil, errEmailValidation
		}
	}

	// Step 4: Resolve username from email, overriding any caller-supplied plain LFID.
	// A confirmed lookup the API handler already made for this email is reused; otherwise
	// clear first so a failed lookup never leaves an unverified value at rest.
	if member.Email != "" && !skipEnrichment {
		if member.IdentityLookup.ResolvedFor(member.Email) {
			slog.DebugContext(ctx, "reusing verified identity",
				"email", redaction.RedactEmail(member.Email),
				"username", redaction.Redact(member.IdentityLookup.Username),
			)
		} else {
			member.IdentityLookup = uc.resolveMemberIdentity(ctx, member.Email)
		}
		member.Username = ""
		if member.IdentityLookup.Status == model.IdentityLookupFound {
			member.Username = member.IdentityLookup.Username
		}

		// A bulk import never stores a member whose identity is still unknown after the retry
		// above: under auth-service throttling that would store account holders without their LFID.
		if target.requireResolvedIdentity && member.IdentityLookup.Status == model.IdentityLookupUnresolved {
			slog.WarnContext(ctx, "identity lookup unresolved; not creating member",
				"committee_uid", member.CommitteeUID,
				"email", redaction.RedactEmail(member.Email),
			)
			return nil, errs.NewServiceUnavailable("identity lookup unavailable for member; retry later")
		}
	}

	// Step 5: Validate username exists
	if errUsername := uc.validateUsernameExists(ctx, member.Username); errUsername != nil {
		slog.ErrorContext(ctx, "username validation failed",
			"error", errUsername,
			"username", redaction.Redact(member.Username),
		)
		return nil, errUsername
	}

	// Step 6: Validate organization exists (external service call)
	if errOrganization := uc.validateOrganizationExists(ctx, member.Organization.Name); errOrganization != nil {
		slog.ErrorContext(ctx, "organization validation failed",
			"error", errOrganization,
			"organization", member.Organization.Name,
		)
		return nil, errOrganization
	}

	if pending != nil && ((!skipEnrichment && member.Username != pending.Member.Username) || member.Organization != pending.Member.Organization) {
		rejectPending = true
		return nil, errs.NewServiceUnavailable("pending member identity or organization changed; resubmit after revalidation")
	}

	// Bulk persistence is forward-only: storage elects the one completion that
	// may publish and returns the original snapshot/intent when resuming a row.
	var errCreate error
	if canRecover {
		principal, _ := ctx.Value(constants.PrincipalContextID).(string)
		intent := port.MemberCreateIntent{SkipNotification: member.SkipNotification, CreatedBy: principal,
			AccountAbsent: member.IdentityLookup.ResolvedFor(member.Email) && member.IdentityLookup.Status == model.IdentityLookupAbsent}
		var outcome *port.MemberCreateResult
		outcome, errCreate = recoverable.CreateMemberRecoverable(ctx, member, intent)
		if errCreate == nil {
			if outcome == nil || outcome.Member == nil {
				return nil, errs.NewServiceUnavailable("member creation is not yet confirmed; retry later")
			}
			member = outcome.Member
			if !outcome.Added {
				return member, errs.NewConflict("member already exists in the committee")
			}
			member.SkipNotification = outcome.Intent.SkipNotification
			if outcome.Intent.AccountAbsent {
				member.IdentityLookup = model.NewIdentityLookup(member.Email, "", nil)
			}
			ctx = context.WithValue(ctx, constants.PrincipalContextID, outcome.Intent.CreatedBy)
		}
	} else {
		errCreate = uc.committeeWriter.CreateMember(ctx, member)
		created = errCreate == nil
	}
	if errCreate != nil {
		var conflictErr errs.Conflict
		if errors.As(errCreate, &conflictErr) {
			slog.WarnContext(ctx, "member already exists in committee",
				"error", errCreate,
				"committee_uid", member.CommitteeUID,
				"member_email", redaction.RedactEmail(member.Email),
			)
		} else {
			slog.ErrorContext(ctx, "failed to create committee member",
				"error", errCreate,
				"committee_uid", member.CommitteeUID,
				"member_uid", member.UID,
			)
		}
		return nil, errCreate
	}

	uc.reconcileMemberDataIssues(ctx, fullCommittee, member)

	slog.DebugContext(ctx, "committee member created successfully",
		"committee_uid", member.CommitteeUID,
		"member_uid", member.UID,
		"member_email", redaction.RedactEmail(member.Email),
		"member_username", redaction.Redact(member.Username),
	)

	// Step 9: Add organization user engagement
	if errEngagement := uc.addOrganizationUserEngagement(ctx, member.Organization.Name, member.Username); errEngagement != nil {
		// Log the error but don't fail the member creation
		slog.WarnContext(ctx, "failed to add organization user engagement",
			"error", errEngagement,
			"organization", member.Organization.Name,
			"username", redaction.Redact(member.Username),
			"committee_uid", member.CommitteeUID,
			"member_uid", member.UID,
		)
	}

	// Step 10: Publish indexer and access control messages
	eventData := &model.CommitteeMemberMessageData{
		Member:           member,
		SkipNotification: member.SkipNotification,
	}
	if errPublish := uc.publishMemberMessages(ctx, model.ActionCreated, eventData, sync); errPublish != nil {
		// Log the error but don't fail the member creation
		slog.WarnContext(ctx, "failed to publish member messages",
			"error", errPublish,
			"committee_uid", member.CommitteeUID,
			"member_uid", member.UID,
		)
	}

	return member, nil
}

// UpdateMember updates an existing committee member
func (uc *committeeWriterOrchestrator) UpdateMember(ctx context.Context, member *model.CommitteeMember, revision uint64, sync bool, skipEnrichment bool) (*model.CommitteeMember, error) {
	slog.DebugContext(ctx, "executing update committee member use case",
		"member_uid", member.UID,
		"committee_uid", member.CommitteeUID,
		"member_email", redaction.RedactEmail(member.Email),
		"member_username", redaction.Redact(member.Username),
		"revision", revision,
	)

	// Step 1: Retrieve existing member data from the repository
	existing, existingRevision, errGet := uc.committeeReader.GetMember(ctx, member.UID)
	if errGet != nil {
		slog.ErrorContext(ctx, "failed to retrieve existing committee member",
			"error", errGet,
			"member_uid", member.UID,
		)
		return nil, errGet
	}

	// Verify revision matches to ensure optimistic locking
	// We will check again during the update process, but this is for fail-fast
	if existingRevision != revision {
		slog.WarnContext(ctx, "revision mismatch during member update",
			"expected_revision", revision,
			"current_revision", existingRevision,
			"member_uid", member.UID,
		)
		return nil, errs.NewConflict("committee member has been modified by another process")
	}

	// Verify that the member belongs to the requested committee
	if existing.CommitteeUID != member.CommitteeUID {
		slog.ErrorContext(ctx, "committee member does not belong to the requested committee",
			"committee_uid", member.CommitteeUID,
			"member_uid", member.UID,
			"member_committee_uid", existing.CommitteeUID,
		)
		return nil, errs.NewValidation("committee member does not belong to the requested committee")
	}

	slog.DebugContext(ctx, "existing committee member retrieved",
		"member_uid", existing.UID,
		"existing_email", redaction.RedactEmail(existing.Email),
		"existing_username", redaction.Redact(existing.Username),
		"existing_organization", existing.Organization.Name,
		"committee_uid", existing.CommitteeUID,
	)

	// Step 2: Validate that the committee exists and get settings
	committee, committeeRevision, errCommittee := uc.committeeReader.GetBase(ctx, member.CommitteeUID)
	if errCommittee != nil {
		slog.ErrorContext(ctx, "committee not found during member update",
			"error", errCommittee,
			"committee_uid", member.CommitteeUID,
		)
		return nil, errCommittee
	}
	member.CommitteeName = committee.Name
	member.CommitteeCategory = committee.Category
	member.ProjectUID = committee.ProjectUID
	member.ProjectSlug = committee.ProjectSlug

	slog.DebugContext(ctx, "committee found for member update",
		"committee_uid", committee.UID,
		"committee_name", committee.Name,
		"committee_category", committee.Category,
		"revision", committeeRevision,
	)

	// Step 3: Fetch committee settings and validate member against committee requirements
	var settings *model.CommitteeSettings
	settings, _, errSettings := uc.committeeReader.GetSettings(ctx, member.CommitteeUID)
	if errSettings != nil {
		var notFoundErr errs.NotFound
		if !errors.As(errSettings, &notFoundErr) {
			slog.ErrorContext(ctx, "failed to retrieve committee settings during member update",
				"error", errSettings,
				"committee_uid", member.CommitteeUID,
			)
			return nil, errSettings
		}
	}
	if settings == nil {
		settings = &model.CommitteeSettings{}
	}

	slog.DebugContext(ctx, "committee settings retrieved for member update",
		"committee_uid", member.CommitteeUID,
		"business_email_required", settings.BusinessEmailRequired,
	)

	fullCommittee := &model.Committee{CommitteeBase: *committee, CommitteeSettings: settings}
	member.Organization.ID = strings.TrimSpace(member.Organization.ID)
	trimmedExistingOrgID := strings.TrimSpace(existing.Organization.ID)
	var orgStatus OrgStatus
	if member.Organization.ID != trimmedExistingOrgID {
		var errOrg error
		orgStatus, errOrg = uc.sanitizeMemberOrganization(ctx, &member.Organization, orgResolutionMemoFrom(ctx))
		if errOrg != nil {
			slog.WarnContext(ctx, "organization id resolution unavailable during update; keeping organization id unchanged",
				"error", errOrg,
				"organization_id", member.Organization.ID,
				"organization_name", member.Organization.Name,
				"member_uid", member.UID,
			)
		}
	} else {
		// An unchanged id is kept even when it no longer resolves; it is only flagged as a data issue.
		orgStatus = uc.memberOrgStatus(ctx, member, orgResolutionMemoFrom(ctx))
	}

	// The settings-dependent rules run only when the update changes the organization or voting
	// fields (ValidateUpdate decides), and never for an internal write that carries stored data forward.
	validationOpts := model.MemberValidationOptions{SkipSettingsRules: model.IsInternalMemberWrite(ctx)}
	if errValidation := member.ValidateUpdateWithOptions(fullCommittee, existing, validationOpts); errValidation != nil {
		slog.WarnContext(ctx, "committee member validation failed during update",
			"error", errValidation,
			"member_uid", member.UID,
			"committee_uid", member.CommitteeUID,
			"committee_category", committee.Category,
			"member_email", redaction.RedactEmail(member.Email),
			"member_username", redaction.Redact(member.Username),
		)
		return nil, errValidation
	}
	member.DataIssues = MemberDataIssues(ctx, member, existing, fullCommittee, orgStatus)

	// Step 4: Handle email changes - validate corporate domain and manage lookup keys
	oldEmailHash := existing.BuildEmailIndexKey(ctx)
	newEmailHash := member.BuildEmailIndexKey(ctx)
	emailChanged := oldEmailHash != newEmailHash
	if emailChanged {
		slog.DebugContext(ctx, "email change detected",
			"old_email", redaction.RedactEmail(existing.Email),
			"new_email", redaction.RedactEmail(member.Email),
		)

		// Validate business email domain if required
		if settings.BusinessEmailRequired {
			if errEmailValidation := uc.validateCorporateEmailDomain(ctx, member.Email); errEmailValidation != nil {
				slog.WarnContext(ctx, "corporate email domain validation failed during update",
					"error", errEmailValidation,
					"email", redaction.RedactEmail(member.Email),
					"committee_uid", member.CommitteeUID,
				)
				return nil, errEmailValidation
			}
		}

	}

	// Resolve username from email when auth can map the email to an LFID, overriding any
	// caller-supplied plain LFID. A confirmed lookup the API handler already made for this
	// email is reused; otherwise look it up once here.
	// When the lookup is absent or unresolved, keep the stored username only if the email did
	// not change. If the email changed, clear username to avoid persisting a username/email mismatch.
	// Invite acceptance and X-Skip-Enrichment skip this block and persist caller-supplied identity.
	if member.Email != "" && !skipEnrichment {
		if member.IdentityLookup.ResolvedFor(member.Email) {
			slog.DebugContext(ctx, "reusing verified identity during update",
				"email", redaction.RedactEmail(member.Email),
				"username", redaction.Redact(member.IdentityLookup.Username),
			)
		} else {
			slog.DebugContext(ctx, "resolving username from email during update",
				"email", redaction.RedactEmail(member.Email),
				"stored_username", redaction.Redact(existing.Username),
			)
			member.IdentityLookup = uc.resolveMemberIdentity(ctx, member.Email)
		}
		switch {
		case member.IdentityLookup.Status == model.IdentityLookupFound:
			member.Username = member.IdentityLookup.Username
			slog.DebugContext(ctx, "username resolved from email during update",
				"email", redaction.RedactEmail(member.Email),
				"username", redaction.Redact(member.Username),
			)
		case emailChanged:
			slog.WarnContext(ctx, "username not resolved during update; clearing username after email change",
				"lookup_unresolved", member.IdentityLookup.Status == model.IdentityLookupUnresolved,
				"email", redaction.RedactEmail(member.Email),
				"stored_username", redaction.Redact(existing.Username),
			)
			member.Username = ""
		default:
			if member.IdentityLookup.Status == model.IdentityLookupUnresolved {
				slog.WarnContext(ctx, "username lookup unresolved during update; keeping stored username",
					"email", redaction.RedactEmail(member.Email),
					"stored_username", redaction.Redact(existing.Username),
				)
			}
			member.Username = existing.Username
		}
	}

	// Step 5: Handle username changes - validate username exists
	usernameChanged := existing.Username != member.Username
	if usernameChanged {
		slog.DebugContext(ctx, "username change detected",
			"old_username", redaction.Redact(existing.Username),
			"new_username", redaction.Redact(member.Username),
		)

		if errUsername := uc.validateUsernameExists(ctx, member.Username); errUsername != nil {
			slog.ErrorContext(ctx, "username validation failed during update",
				"error", errUsername,
				"username", redaction.Redact(member.Username),
			)
			return nil, errUsername
		}
	}

	// Step 6: Handle organization changes - validate organization exists
	organizationChanged := existing.Organization.Name != member.Organization.Name
	if organizationChanged {
		slog.DebugContext(ctx, "organization change detected",
			"old_organization", existing.Organization.Name,
			"new_organization", member.Organization.Name,
		)

		if errOrganization := uc.validateOrganizationExists(ctx, member.Organization.Name); errOrganization != nil {
			slog.ErrorContext(ctx, "organization validation failed during update",
				"error", errOrganization,
				"organization", member.Organization.Name,
			)
			return nil, errOrganization
		}
	}

	// Step 7: Merge existing data with updated fields
	// Preserve immutable fields
	member.UID = existing.UID
	member.CreatedAt = existing.CreatedAt
	member.UpdatedAt = time.Now()

	slog.DebugContext(ctx, "merging existing member data with updates",
		"member_uid", member.UID,
		"email_changed", emailChanged,
		"username_changed", usernameChanged,
		"organization_changed", organizationChanged,
	)

	// Storage moves the member's lookup entries (by email, organization, and username) when they change,
	// and enforces that a new email is unique within the committee.

	// Step 8: Update the member in storage
	updatedMember, errUpdate := uc.committeeWriter.UpdateMember(ctx, member, revision)
	if errUpdate != nil {
		slog.ErrorContext(ctx, "failed to update committee member",
			"error", errUpdate,
			"member_uid", member.UID,
		)
		return nil, errUpdate
	}

	// Use the returned member from storage (which may have been modified)
	member = updatedMember
	uc.reconcileMemberDataIssues(ctx, fullCommittee, member)

	slog.DebugContext(ctx, "committee member updated successfully",
		"member_uid", member.UID,
		"committee_uid", member.CommitteeUID,
		"member_email", redaction.RedactEmail(member.Email),
		"member_username", redaction.Redact(member.Username),
	)

	// Step 9: Add organization user engagement if organization changed
	if organizationChanged {
		if errEngagement := uc.addOrganizationUserEngagement(ctx, member.Organization.Name, member.Username); errEngagement != nil {
			// Log the error but don't fail the member update
			slog.WarnContext(ctx, "failed to add organization user engagement during update",
				"error", errEngagement,
				"organization", member.Organization.Name,
				"username", redaction.Redact(member.Username),
				"committee_uid", member.CommitteeUID,
				"member_uid", member.UID,
			)
		}
	}

	// Step 10: Publish indexer messages
	updateEventData := &model.CommitteeMemberMessageData{
		Member:    member,
		OldMember: existing,
	}
	if errPublish := uc.publishMemberMessages(ctx, model.ActionUpdated, updateEventData, sync); errPublish != nil {
		// Log the error but don't fail the member update
		slog.WarnContext(ctx, "failed to publish member update messages",
			"error", errPublish,
			"committee_uid", member.CommitteeUID,
			"member_uid", member.UID,
		)
	}

	slog.DebugContext(ctx, "committee member update completed successfully",
		"member_uid", member.UID,
	)

	return member, nil
}

// DeleteMember removes a committee member
func (uc *committeeWriterOrchestrator) DeleteMember(ctx context.Context, committeeUID, uid string, revision uint64, sync bool, skipNotification bool) error {
	slog.DebugContext(ctx, "executing delete committee member use case",
		"committee_uid", committeeUID,
		"member_uid", uid,
		"revision", revision,
	)

	// Step 1: Retrieve existing member data to get all the information needed for cleanup
	existing, existingRevision, errGet := uc.committeeReader.GetMember(ctx, uid)
	if errGet != nil {
		slog.ErrorContext(ctx, "failed to retrieve existing committee member for deletion",
			"error", errGet,
			"member_uid", uid,
		)
		return errGet
	}

	// The path committee is the authorization target; do not mutate a member of another committee.
	if existing.CommitteeUID != committeeUID {
		return errs.NewNotFound("committee member not found")
	}

	// Verify revision matches to ensure optimistic locking
	if existingRevision != revision {
		slog.WarnContext(ctx, "revision mismatch during member deletion",
			"expected_revision", revision,
			"current_revision", existingRevision,
			"member_uid", uid,
		)
		return errs.NewConflict("committee member has been modified by another process")
	}

	slog.DebugContext(ctx, "existing committee member retrieved for deletion",
		"member_uid", existing.UID,
		"member_email", redaction.RedactEmail(existing.Email),
		"member_username", redaction.Redact(existing.Username),
		"committee_uid", existing.CommitteeUID,
	)

	// Step 2: Delete the member record; storage also releases its uniqueness lock and lookup entries
	errDelete := uc.committeeWriter.DeleteMember(ctx, uid, revision)
	if errDelete != nil {
		slog.ErrorContext(ctx, "failed to delete committee member",
			"error", errDelete,
			"member_uid", uid,
		)
		return errDelete
	}

	slog.DebugContext(ctx, "committee member main record deleted successfully",
		"member_uid", uid,
	)

	// Step 3: Publish indexer message for member deletion
	deleteEventData := &model.CommitteeMemberMessageData{
		Member:           existing,
		SkipNotification: skipNotification,
	}
	if errPublish := uc.publishMemberMessages(ctx, model.ActionDeleted, deleteEventData, sync); errPublish != nil {
		slog.ErrorContext(ctx, "failed to publish member deletion message",
			"error", errPublish,
			"member_uid", uid,
		)
		return errPublish
	}

	slog.DebugContext(ctx, "committee member deletion completed successfully",
		"member_uid", uid,
	)

	return nil
}

// ReassignMember atomically replaces the holder of an existing seat for the Org Lens reassign flow
// (LFXV2-1865): it creates newMember (which runs the full create pipeline — validation, secondary
// indices by committee + organization, FGA, indexer publish) and then deletes the old member at
// oldRevision. NATS KV has no multi-key transaction, so atomicity is approximated with a rollback
// pattern keyed on the old seat's confirmed state after a failed delete:
//   - old seat already gone (NotFound) → the delete effectively succeeded; the new seat is retained.
//   - old seat still present → the new seat is rolled back (deleted) so no duplicate remains; if the
//     rollback ALSO fails, an error is returned so the caller knows manual recovery is required.
//   - old seat state unconfirmed (the confirming read itself failed) → the new seat is retained and an
//     error is returned, because rolling back when the delete may have committed would leave the seat
//     with no holder at all (silent data loss). A visible duplicate is preferable and reconcilable.
//
// Returns the created member on success.
func (uc *committeeWriterOrchestrator) ReassignMember(ctx context.Context, oldMemberUID string, oldRevision uint64, newMember *model.CommitteeMember, sync bool) (*model.CommitteeMember, error) {
	slog.DebugContext(ctx, "executing reassign committee member use case",
		"old_member_uid", oldMemberUID,
		"committee_uid", newMember.CommitteeUID,
		"new_member_email", redaction.RedactEmail(newMember.Email),
	)

	// The replacement inherits the old seat, so a voting status carried over from it gets the same
	// legacy "None" exemption an update of that seat would. A failed read leaves the create fully
	// validated, as before.
	existingVotingStatus := ""
	if oldMember, _, errOld := uc.committeeReader.GetMember(ctx, oldMemberUID); errOld == nil && oldMember != nil {
		existingVotingStatus = oldMember.Voting.Status
	}

	// Create the replacement holder first. CreateMember owns its own internal rollback for partial
	// create failures, so on error nothing is left behind and the old seat is untouched.
	created, errCreate := uc.createMember(ctx, newMember, sync, false, existingVotingStatus)
	if errCreate != nil {
		return nil, errCreate
	}

	// Delete the old holder. On success the reassign is complete.
	if errDelete := uc.DeleteMember(ctx, newMember.CommitteeUID, oldMemberUID, oldRevision, sync, false); errDelete != nil {
		// DeleteMember can fail after the old seat is already gone (e.g. a post-commit indexer publish
		// failed). Re-read the old seat to decide what to do: we only roll back the new seat when we can
		// POSITIVELY confirm the old holder still exists. If the re-read itself fails we cannot tell
		// whether the delete committed, so rolling back would risk leaving the seat with no holder at
		// all — we keep the new seat and surface an error for manual reconciliation instead.
		_, _, errGetOld := uc.committeeReader.GetMember(ctx, oldMemberUID)
		if errGetOld != nil {
			var notFound errs.NotFound
			if errors.As(errGetOld, &notFound) {
				// Old seat is already gone → the reassign effectively succeeded; keep the new seat.
				slog.WarnContext(ctx, "reassign delete reported failure but old seat is already gone; new seat retained",
					"committee_uid", newMember.CommitteeUID,
					"old_member_uid", oldMemberUID,
					"new_member_uid", created.UID,
					"error", errDelete,
				)
				return created, nil
			}
			// Old seat state is unconfirmed (transient read failure). Do NOT roll back: if the delete
			// actually committed, a rollback would lose the seat's holder entirely. Retain the new seat
			// and return an error so the at-worst duplicate can be reconciled manually.
			slog.ErrorContext(ctx, "reassign delete failed and old seat state is unconfirmed; new seat retained for manual reconciliation",
				"committee_uid", newMember.CommitteeUID,
				"old_member_uid", oldMemberUID,
				"new_member_uid", created.UID,
				"delete_error", errDelete,
				"read_error", errGetOld,
			)
			return nil, errs.NewUnexpected("reassign delete failed and the old seat could not be confirmed; new seat retained for manual reconciliation", errDelete, errGetOld)
		}

		// Old holder positively still exists — roll back the newly-created seat so no duplicate remains.
		var errRollback error
		if created != nil && created.UID != "" {
			if _, createdRev, errGet := uc.committeeReader.GetMember(ctx, created.UID); errGet == nil {
				errRollback = uc.DeleteMember(ctx, newMember.CommitteeUID, created.UID, createdRev, sync, false)
			} else {
				errRollback = errGet
			}
		}
		if errRollback != nil {
			slog.ErrorContext(ctx, "reassign rollback failed; duplicate committee seat may remain",
				"committee_uid", newMember.CommitteeUID,
				"old_member_uid", oldMemberUID,
				"new_member_uid", created.UID,
				"delete_error", errDelete,
				"rollback_error", errRollback,
			)
			return nil, errs.NewUnexpected("reassign failed and rollback of the new seat also failed; manual recovery required", errDelete, errRollback)
		}
		slog.WarnContext(ctx, "reassign delete failed; rolled back the new seat",
			"committee_uid", newMember.CommitteeUID,
			"old_member_uid", oldMemberUID,
			"new_member_uid", created.UID,
			"error", errDelete,
		)
		return nil, errDelete
	}

	slog.DebugContext(ctx, "committee member reassigned successfully",
		"old_member_uid", oldMemberUID,
		"new_member_uid", created.UID,
		"committee_uid", newMember.CommitteeUID,
	)
	return created, nil
}

// validateCorporateEmailDomain validates if the email domain is a corporate domain
// TODO: Implement actual corporate email domain validation logic
func (uc *committeeWriterOrchestrator) validateCorporateEmailDomain(ctx context.Context, email string) error {
	slog.DebugContext(ctx, "validating corporate email domain (placeholder)",
		"email", redaction.RedactEmail(email),
	)

	// TODO: https://linuxfoundation.atlassian.net/browse/LFXV2-328
	// Implement actual corporate email domain validation logic
	// This could involve calling LFX user service /v1/users/public-email

	return nil
}

// validateUsernameExists validates if the username exists in external systems
// TODO: Implement actual external service integration
func (uc *committeeWriterOrchestrator) validateUsernameExists(ctx context.Context, username string) error {
	slog.DebugContext(ctx, "validating username exists (placeholder)",
		"username", redaction.Redact(username),
	)

	// TODO: https://linuxfoundation.atlassian.net/browse/LFXV2-329
	// Implement actual username validation against external services
	// This could involve calling LFX user service or similar
	// For now, we'll just validate that username is not empty

	return nil
}

// validateOrganizationExists validates if the organization exists in external systems
// TODO: Implement actual external service integration
func (uc *committeeWriterOrchestrator) validateOrganizationExists(ctx context.Context, organizationName string) error {
	slog.DebugContext(ctx, "validating organization exists (placeholder)",
		"organization", redaction.Redact(organizationName),
	)

	// TODO: https://linuxfoundation.atlassian.net/browse/LFXV2-330
	// Implement actual organization validation against external services
	// This could involve calling LFX organization service or similar
	// For now, we'll just validate that organization name is not empty

	return nil
}

// b2bOrgLookupTimeout bounds the member-service NATS lookup in sanitizeMemberOrganization
// so member create/update does not inherit an unbounded caller context.
const b2bOrgLookupTimeout = 10 * time.Second

// sanitizeMemberOrganization validates organization.id against member-service b2b_org lookup.
// When the id is not found, it clears organization.id and returns nil so create/update continues
// with organization name and website only (LFXV2-2400). Infrastructure lookup errors are returned
// to callers, which fail-open (warn and keep the submitted id). A non-nil memo reuses successful
// resolutions across the rows of one bulk import; nil resolves directly. It also returns the
// resulting OrgStatus of organization.id, which the caller reuses for the member's data issues.
//
// The name/website fallback is only consulted for ids that are not SFID-shaped (legacy ids, e.g.
// CDP UUIDs, that inherently cannot be looked up against b2b_org). A submitted id that is
// SFID-shaped but does not resolve is cleared directly, without a fallback attempt: a well-formed
// but unknown SFID is a stronger signal of a stale or mistaken reference than a legacy id in need
// of migration, and retrying it via a name/website match risks silently attaching an unrelated
// organization to the member. The v1 placeholder Account id is treated the same way.
func (uc *committeeWriterOrchestrator) sanitizeMemberOrganization(ctx context.Context, org *model.CommitteeMemberOrganization, memo *orgResolutionMemo) (OrgStatus, error) {
	if org == nil {
		return OrgStatusNone, nil
	}

	org.ID = strings.TrimSpace(org.ID)
	if org.ID == "" {
		return OrgStatusNone, nil
	}
	// Pre-filter: ids that aren't SFID-shaped (e.g. legacy CDP UUIDs) cannot be
	// looked up against b2b_org directly, but may still resolve via the
	// name/website fallback before being cleared.
	if !utils.IsSFIDShaped(org.ID) {
		if uc.tryB2BOrgFallback(ctx, org, memo) {
			return OrgStatusMember, nil
		}
		slog.InfoContext(ctx, "clearing organization id that is not SFID-shaped",
			"organization_id", org.ID,
			"organization_name", org.Name,
			"organization_website", org.Website,
		)
		org.ID = ""
		return OrgStatusNone, nil
	}
	if uc.b2bOrgResolver == nil && !utils.IsV1PlaceholderOrgSFID(org.ID) {
		slog.DebugContext(ctx, "b2b org resolver not configured; skipping organization id resolution check")
		return OrgStatusUnknown, nil
	}

	checker := &B2BOrgChecker{resolver: uc.b2bOrgResolver, memo: memo}
	status, sfid, err := checker.Status(ctx, org.ID)
	switch {
	case err != nil:
		return OrgStatusUnknown, err
	case status == OrgStatusNotMember:
		slog.InfoContext(ctx, "clearing organization id that does not resolve to a b2b_org",
			"organization_id", org.ID,
			"organization_name", org.Name,
			"organization_website", org.Website,
		)
		org.ID = ""
		return OrgStatusNone, nil
	case status == OrgStatusMember:
		org.ID = sfid
	}
	return status, nil
}

// tryB2BOrgFallback attempts to resolve org.ID via the name/website fallback
// resolver. It returns true and sets org.ID when the fallback resolves a
// b2b_org SFID; false otherwise (resolver unconfigured, miss, or error).
func (uc *committeeWriterOrchestrator) tryB2BOrgFallback(ctx context.Context, org *model.CommitteeMemberOrganization, memo *orgResolutionMemo) bool {
	if uc.b2bOrgFallbackResolver == nil {
		return false
	}

	lookupCtx, cancel := context.WithTimeout(ctx, b2bOrgLookupTimeout)
	defer cancel()

	fallbackSFID, found, err := memo.resolveSFID(lookupCtx, uc.b2bOrgFallbackResolver, org.Name, org.Website)
	if err != nil {
		slog.WarnContext(ctx, "b2b org fallback resolution failed; clearing organization id",
			"organization_id", org.ID,
			"organization_name", org.Name,
			"organization_website", org.Website,
			"error", err,
		)
		return false
	}
	if !found {
		return false
	}

	slog.InfoContext(ctx, "resolved organization id via name/website fallback",
		"legacy_organization_id", org.ID,
		"organization_name", org.Name,
		"organization_website", org.Website,
		"resolved_organization_id", fallbackSFID,
	)
	org.ID = utils.NormalizeAccountSFID(fallbackSFID)
	return true
}

// addOrganizationUserEngagement adds user engagement to organization
// TODO: Implement actual external API integration
func (uc *committeeWriterOrchestrator) addOrganizationUserEngagement(ctx context.Context, organizationName, username string) error {
	slog.DebugContext(ctx, "adding organization user engagement (placeholder)",
		"organization", redaction.Redact(organizationName),
		"username", redaction.Redact(username),
	)

	// TODO: https://linuxfoundation.atlassian.net/browse/LFXV2-331 - Implement actual external API call
	// Example: POST /orgs/{org}/users/{username}/engagements
	// This should add the user engagement record to track committee participation

	return nil
}

// resolveMemberIdentity looks up the member's LFID username by email and classifies the
// outcome. A missing user reader is unresolved, never a confirmed absence.
func (uc *committeeWriterOrchestrator) resolveMemberIdentity(ctx context.Context, email string) *model.IdentityLookup {
	if uc.userReader == nil {
		slog.DebugContext(ctx, "user reader not configured, skipping username lookup",
			"email", redaction.RedactEmail(email),
		)
		return model.NewIdentityLookup(email, "", errs.NewServiceUnavailable("user reader not configured"))
	}

	slog.DebugContext(ctx, "resolving username from email",
		"email", redaction.RedactEmail(email),
	)
	username, errLookup := uc.lookupUsernameByEmail(ctx, email)
	if errLookup != nil {
		slog.WarnContext(ctx, "failed to lookup username by email",
			"error", errLookup,
			"email", redaction.RedactEmail(email),
		)
		// Continue without username - it's an optional field
	} else if username != "" {
		slog.DebugContext(ctx, "username resolved from email",
			"email", redaction.RedactEmail(email),
			"username", redaction.Redact(username),
		)
	}
	return model.NewIdentityLookup(email, username, errLookup)
}

// lookupUsernameByEmail looks up a user's LFID username by their email address.
func (uc *committeeWriterOrchestrator) lookupUsernameByEmail(ctx context.Context, email string) (string, error) {
	if uc.userReader == nil {
		slog.DebugContext(ctx, "user reader not configured, skipping username lookup",
			"email", redaction.RedactEmail(email),
		)
		return "", nil
	}

	slog.DebugContext(ctx, "looking up username by email",
		"email", redaction.RedactEmail(email),
	)

	username, err := uc.userReader.UsernameByEmail(ctx, email)
	if err != nil {
		return "", err
	}

	if username == "" {
		slog.DebugContext(ctx, "username lookup returned empty",
			"email", redaction.RedactEmail(email),
		)
		return "", nil
	}

	slog.DebugContext(ctx, "successfully looked up username by email",
		"email", redaction.RedactEmail(email),
		"username", redaction.Redact(username),
	)

	return username, nil
}

// buildMemberAccessControlMessage builds a GenericFGAMessage for a committee member operation.
// For create/update, it sends member_put to add the user to the "member" relation.
// For delete, it sends member_remove with empty relations to remove all tuples for the user.
// FGA subjects use LFX usernames (not Auth0 subs).
func (uc *committeeWriterOrchestrator) buildMemberAccessControlMessage(ctx context.Context, member *model.CommitteeMember, action model.MessageAction) fgatypes.GenericFGAMessage {
	slog.DebugContext(ctx, "building member access control message",
		"username", redaction.Redact(member.Username),
		"committee_uid", member.CommitteeUID,
		"action", action,
	)

	if action == model.ActionDeleted {
		return fgatypes.GenericFGAMessage{
			ObjectType: "committee",
			Operation:  "member_remove",
			Data: fgatypes.GenericMemberData{
				UID:       member.CommitteeUID,
				Username:  member.Username,
				Relations: []string{},
			},
		}
	}

	return fgatypes.GenericFGAMessage{
		ObjectType: "committee",
		Operation:  "member_put",
		Data: fgatypes.GenericMemberData{
			UID:       member.CommitteeUID,
			Username:  member.Username,
			Relations: []string{constants.RelationMember},
		},
	}
}

// publishMemberMessages publishes indexer and access control messages for committee member operations
func (uc *committeeWriterOrchestrator) publishMemberMessages(ctx context.Context, action model.MessageAction, data *model.CommitteeMemberMessageData, sync bool) error {
	slog.DebugContext(ctx, "publishing member messages",
		"action", action,
	)

	// Build indexer message for the member
	indexerMessage := model.CommitteeIndexerMessage{
		Action: action,
	}

	// Customize the indexer message based on the action
	var memberData any
	switch action {
	case model.ActionCreated, model.ActionUpdated:
		// Add tags for create/update operations (when we have the full member data)
		indexerMessage.Tags = data.Member.Tags()

		indexerMessage.IndexingConfig = data.Member.IndexingConfig()
		memberData = data.Member
	case model.ActionDeleted:
		// Indexer message only expects the UID for deleted operations
		memberData = data.Member.UID
	}

	indexerMessageBuild, errBuildIndexerMessage := indexerMessage.Build(ctx, memberData)
	if errBuildIndexerMessage != nil {
		slog.ErrorContext(ctx, "failed to build member indexer message",
			"error", errBuildIndexerMessage,
			"action", action,
		)
		return errs.NewUnexpected("failed to build member indexer message", errBuildIndexerMessage)
	}

	// Build event message for the member
	var eventInput any
	switch action {
	case model.ActionUpdated:
		// For updates, create the structured event data
		eventInput = &model.CommitteeMemberUpdateEventData{
			MemberUID: data.Member.UID,
			OldMember: data.OldMember,
			Member:    data.Member,
		}
	case model.ActionCreated:
		// For create, carry the request-scoped skip-notification flag and acting user alongside the member.
		principal, _ := ctx.Value(constants.PrincipalContextID).(string)
		// A confirmed "no account" result is carried so the invite handler skips repeating it.
		member := data.Member
		accountAbsent := member != nil && member.Username == "" &&
			member.IdentityLookup.ResolvedFor(member.Email) &&
			member.IdentityLookup.Status == model.IdentityLookupAbsent
		eventInput = &model.CommitteeMemberCreatedEventData{
			CommitteeMember:        data.Member,
			SkipNotification:       data.SkipNotification,
			CreatedBy:              principal,
			RecipientAccountAbsent: accountAbsent,
		}
	case model.ActionDeleted:
		// For delete, carry the request-scoped skip-notification flag alongside the member.
		eventInput = &model.CommitteeMemberDeletedEventData{
			CommitteeMember:  data.Member,
			SkipNotification: data.SkipNotification,
		}
	}

	eventMessage := model.CommitteeEvent{}
	eventMessageBuild, errBuildEventMessage := eventMessage.Build(ctx, model.ResourceCommitteeMember, action, eventInput)
	if errBuildEventMessage != nil {
		slog.ErrorContext(ctx, "failed to build member event message",
			"error", errBuildEventMessage,
			"action", action,
		)
		return errs.NewUnexpected("failed to build member event message", errBuildEventMessage)
	}

	// Build access control message for the member
	accessControlMessage := uc.buildMemberAccessControlMessage(ctx, data.Member, action)

	// Publish messages concurrently
	messages := []func() error{
		func() error {
			return uc.committeePublisher.Indexer(ctx, constants.IndexCommitteeMemberSubject, indexerMessageBuild, sync)
		},
		func() error {
			return uc.publishMemberRosterIndex(ctx, action, data.Member, sync)
		},
		func() error {
			return uc.committeePublisher.Event(ctx, eventMessageBuild.Subject, eventMessageBuild, false)
		},
		func() error {
			// Only publish access message if username is present
			// Without a username, there's no user identity to grant access to in FGA
			if data.Member.Username == "" {
				// If username was cleared on update (e.g. user-deleted scrub), revoke the old FGA tuple
				// so the deleted identity no longer holds the member relation on this committee.
				if action == model.ActionUpdated && data.OldMember != nil && data.OldMember.Username != "" {
					oldAccessMsg := uc.buildMemberAccessControlMessage(ctx, data.OldMember, model.ActionDeleted)
					return uc.committeePublisher.MemberRemove(ctx, oldAccessMsg)
				}
				slog.DebugContext(ctx, "skipping access message for member without username",
					"member_uid", data.Member.UID,
					"action", action,
				)
				return nil
			}
			// On update, remove old username tuple if identity changed to avoid stale FGA tuples.
			if action == model.ActionUpdated &&
				data.OldMember != nil &&
				data.OldMember.Username != "" &&
				data.OldMember.Username != data.Member.Username {
				oldAccessMsg := uc.buildMemberAccessControlMessage(ctx, data.OldMember, model.ActionDeleted)
				if err := uc.committeePublisher.MemberRemove(ctx, oldAccessMsg); err != nil {
					return err
				}
			}

			if action == model.ActionDeleted {
				return uc.committeePublisher.MemberRemove(ctx, accessControlMessage)
			}
			return uc.committeePublisher.MemberPut(ctx, accessControlMessage)
		},
	}

	errPublishingMessage := concurrent.NewWorkerPool(len(messages)).Run(ctx, messages...)
	if errPublishingMessage != nil {
		slog.ErrorContext(ctx, "failed to publish member messages",
			"error", errPublishingMessage,
			"action", action,
		)
		return errPublishingMessage
	}

	return nil
}

// publishMemberRosterIndex publishes the member's e-mail-free roster record (see
// model.CommitteeMemberRoster) on its own subject, alongside the full member record. A delete
// carries only the member UID, like the member record's.
func (uc *committeeWriterOrchestrator) publishMemberRosterIndex(ctx context.Context, action model.MessageAction, member *model.CommitteeMember, sync bool) error {
	if member == nil {
		return errs.NewValidation("committee member cannot be nil")
	}
	indexerMessage := model.CommitteeIndexerMessage{Action: action}
	var payload any = member.UID
	if action != model.ActionDeleted {
		roster := member.Roster()
		indexerMessage.Tags = roster.Tags()
		indexerMessage.IndexingConfig = roster.IndexingConfig()
		payload = roster
	}
	built, err := indexerMessage.Build(ctx, payload)
	if err != nil {
		slog.ErrorContext(ctx, "failed to build member roster indexer message",
			"error", err,
			"action", action,
		)
		return errs.NewUnexpected("failed to build member roster indexer message", err)
	}
	return uc.committeePublisher.Indexer(ctx, constants.IndexCommitteeMemberRosterSubject, built, sync)
}

// memberCreateRecovery respects the authoritative adapter's runtime capability.
func (uc *committeeWriterOrchestrator) memberCreateRecovery() (port.RecoverableCommitteeMemberWriter, bool) {
	writer, ok := uc.committeeWriter.(port.RecoverableCommitteeMemberWriter)
	return writer, ok && writer.SupportsMemberCreateRecovery()
}

// AbortMemberCreatesForIdentity clears pending identity snapshots through the storage protocol.
// Transactional stores have no pending KV state; composites also visit a KV secondary.
func (uc *committeeWriterOrchestrator) AbortMemberCreatesForIdentity(ctx context.Context, username, email string) error {
	if writer, ok := uc.committeeWriter.(port.RecoverableCommitteeMemberWriter); ok {
		return writer.AbortMemberCreatesForIdentity(ctx, username, email)
	}
	return nil
}
