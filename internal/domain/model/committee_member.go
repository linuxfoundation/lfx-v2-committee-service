// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package model

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/linuxfoundation/lfx-v2-committee-service/pkg/constants"
	errs "github.com/linuxfoundation/lfx-v2-committee-service/pkg/errors"
	"github.com/linuxfoundation/lfx-v2-committee-service/pkg/redaction"
	"github.com/linuxfoundation/lfx-v2-committee-service/pkg/utils"
)

// votingStatusNone is the legacy sentinel value a member may have when a
// non-voting committee was converted to voting without migrating member statuses.
const votingStatusNone = "None"

// appointedByMembershipEntitlement is the appointed_by value of a seat an
// organization holds through its membership (see IsMembershipEntitlement).
const appointedByMembershipEntitlement = "Membership Entitlement"

// IsMembershipEntitlement reports whether an appointed_by value marks a seat that comes from an
// organization's membership. Case and surrounding whitespace are ignored. Validation, org seat
// reassignment and the CLI board-seats report share it so they cannot disagree.
func IsMembershipEntitlement(appointedBy string) bool {
	return strings.EqualFold(strings.TrimSpace(appointedBy), appointedByMembershipEntitlement)
}

// Data issue codes report stored member data that does not meet the
// committee's current requirements or references an organization that is
// not a B2B org. They are computed on every member write and stored on the
// member record; they never block a write on their own.
const (
	// DataIssueOrganizationMissing means the committee requires an organization
	// (voting enabled or business email required) and the member does not meet
	// that requirement (see checkOrganizationRequirement).
	DataIssueOrganizationMissing = "organization_missing"
	// DataIssueOrganizationNotMember means the member's organization id is set
	// but does not resolve to a live B2B org.
	DataIssueOrganizationNotMember = "organization_not_member"
	// DataIssueVotingStatusMissing means the committee has voting enabled and
	// the member's voting status is empty or "None".
	DataIssueVotingStatusMissing = "voting_status_missing"
)

// CommitteeMember represents the complete committee member business entity
type CommitteeMember struct {
	CommitteeMemberBase
	// SkipNotification is request-scoped intent to suppress the invite/notification
	// email when the member is created. It is tagged json:"-" so it is never
	// persisted to the member KV record nor included in the default event marshal;
	// it is carried into the create event via CommitteeMemberCreatedEventData.
	SkipNotification bool `json:"-"`
	// IdentityLookup is the request-scoped outcome of the server's email-to-username
	// lookup for this member, so later steps of the same addition or update reuse it instead of
	// asking auth-service again. It is tagged json:"-" and absent from the API payload,
	// so it is never persisted, published, or supplied by a caller.
	IdentityLookup *IdentityLookup `json:"-"`
	// OrganizationSupplied is request-scoped: true when the caller's payload included an
	// organization object at all, even one whose id/name/website were empty or
	// whitespace-only. It distinguishes a caller who tried to supply organization data that
	// was then trimmed/sanitized away to nothing from a caller who omitted organization
	// entirely, so only the latter is eligible for the individual sentinel in
	// validateOrganizationFields. It is tagged json:"-" so it is never persisted or
	// published; set handler-side from the raw request before trimming/sanitizing.
	OrganizationSupplied bool `json:"-"`
}

// IdentityLookupStatus classifies the outcome of an email-to-username lookup.
type IdentityLookupStatus int

const (
	// IdentityLookupUnresolved means no lookup was made or the lookup failed.
	IdentityLookupUnresolved IdentityLookupStatus = iota
	// IdentityLookupFound means the email resolved to an LFID username.
	IdentityLookupFound
	// IdentityLookupAbsent means auth-service confirmed no account owns the email.
	IdentityLookupAbsent
)

// IdentityLookup records a completed email-to-username lookup, bound to the
// normalized email it was made for.
type IdentityLookup struct {
	Email    string
	Status   IdentityLookupStatus
	Username string
}

// NewIdentityLookup classifies a UsernameByEmail result. A NotFound error or an
// empty username is a confirmed absence; any other error stays unresolved so it
// is never mistaken for a missing account.
func NewIdentityLookup(email, username string, err error) *IdentityLookup {
	lookup := &IdentityLookup{Email: normalizeLookupEmail(email)}
	switch {
	case err != nil:
		var notFound errs.NotFound
		if errors.As(err, &notFound) {
			lookup.Status = IdentityLookupAbsent
		}
	case username != "":
		lookup.Status = IdentityLookupFound
		lookup.Username = username
	default:
		lookup.Status = IdentityLookupAbsent
	}
	return lookup
}

// ResolvedFor reports whether the lookup is a confirmed result (found or absent)
// for the given email, compared case- and whitespace-insensitively.
func (l *IdentityLookup) ResolvedFor(email string) bool {
	return l != nil && l.Status != IdentityLookupUnresolved && l.Email == normalizeLookupEmail(email)
}

func normalizeLookupEmail(email string) string {
	return strings.ToLower(strings.TrimSpace(email))
}

// CommitteeMemberBase represents the base committee member attributes
type CommitteeMemberBase struct {
	UID               string                      `json:"uid"`
	Username          string                      `json:"username"`
	Avatar            string                      `json:"avatar,omitempty"`
	Email             string                      `json:"email"`
	FirstName         string                      `json:"first_name"`
	LastName          string                      `json:"last_name"`
	JobTitle          string                      `json:"job_title,omitempty"`
	LinkedInProfile   string                      `json:"linkedin_profile,omitempty"`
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
	DataIssues        []string                    `json:"data_issues,omitempty"`
	CreatedAt         time.Time                   `json:"created_at"`
	UpdatedAt         time.Time                   `json:"updated_at"`
}

// Role represents committee role information
type CommitteeMemberRole struct {
	Name      string `json:"name"`
	StartDate string `json:"start_date,omitempty"`
	EndDate   string `json:"end_date,omitempty"`
}

// VotingInfo represents voting information for the committee member
type CommitteeMemberVotingInfo struct {
	Status    string `json:"status"`
	StartDate string `json:"start_date,omitempty"`
	EndDate   string `json:"end_date,omitempty"`
}

// Organization represents organization information for the committee member
type CommitteeMemberOrganization struct {
	ID      string `json:"id,omitempty"`
	Name    string `json:"name"`
	Website string `json:"website,omitempty"`
}

// NoOrganizationName is the organization name that records, explicitly, that a
// member has no organization. It is the name of the main v1 placeholder Account (see
// utils.IsV1PlaceholderOrgSFID). Placeholder ids are cleared on write, so this name is
// what is stored and read back.
const NoOrganizationName = "Individual - No Account"

// noOrganizationNames are the names of the v1 placeholder Accounts. v1 sync sends a
// placeholder id together with its Account name, so each name must be recognized once
// the id is cleared.
var noOrganizationNames = []string{
	NoOrganizationName,
	"Individual - No Account 20",
	"individual with no account",
}

// IsNone reports whether the organization explicitly records that the member has
// no organization: a v1 placeholder Account id, or the name of one without an id.
// Case and surrounding whitespace in the name are ignored. An empty organization is
// not explicit and reports false.
func (o CommitteeMemberOrganization) IsNone() bool {
	id := strings.TrimSpace(o.ID)
	if id != "" {
		return utils.IsV1PlaceholderOrgSFID(id)
	}
	name := strings.TrimSpace(o.Name)
	return slices.ContainsFunc(noOrganizationNames, func(placeholder string) bool {
		return strings.EqualFold(name, placeholder)
	})
}

// NormalizeNone stores an explicit "no organization" under exactly NoOrganizationName, because
// consumers compare that string. An organization that still has an id is left unchanged.
// OrganizationChanged treats the variants as equal, so neither this rewrite nor a client that
// resends a variant counts as an organization change.
func (o *CommitteeMemberOrganization) NormalizeNone() {
	if strings.TrimSpace(o.ID) == "" && o.IsNone() {
		o.Name = NoOrganizationName
	}
}

// BuildIndexKey generates a SHA-256 hash for use as a NATS KV key.
// The hash is generated from the committee UID and the member's email (i.e., committee_uid + email).
// This enforces uniqueness for committee members within a committee.
// This is necessary because the original input may contain special characters,
// exceed length limits, or have inconsistent formatting, and we do not control its content.
// Using a hash ensures a safe, fixed-length, and deterministic key.
func (cm *CommitteeMember) BuildIndexKey(ctx context.Context) string {

	committee := strings.TrimSpace(strings.ToLower(cm.CommitteeUID))
	email := strings.TrimSpace(strings.ToLower(cm.Email))
	// Combine normalized values with a delimiter
	data := fmt.Sprintf("%s|%s", committee, email)

	hash := sha256.Sum256([]byte(data))

	key := hex.EncodeToString(hash[:])

	slog.DebugContext(ctx, "member index key built",
		"committee_uid", cm.CommitteeUID,
		"email", redaction.RedactEmail(cm.Email),
		"key", key,
	)

	return key
}

// BuildEmailIndexKey returns the SHA-256 hex digest of the member's normalized email, used as the
// dot-free email segment of the lookup/committee-members-by-email/<hash>.<member_uid> secondary
// index. Returns "" when the member has no email (callers treat that as a no-op).
func (cm *CommitteeMember) BuildEmailIndexKey(ctx context.Context) string {
	email := strings.TrimSpace(strings.ToLower(cm.Email))
	if email == "" {
		return ""
	}
	hash := sha256.Sum256([]byte(email))
	key := hex.EncodeToString(hash[:])
	slog.DebugContext(ctx, "member email index key built",
		"email", redaction.RedactEmail(cm.Email),
		"key", key,
	)
	return key
}

// BuildUsernameIndexKey returns the SHA-256 hex digest of the member's normalized username, used
// as the dot-free username segment of the lookup/committee-members-by-username/<hash>.<member_uid>
// secondary index. Returns "" when the member has no username (callers treat that as a no-op).
func (cm *CommitteeMember) BuildUsernameIndexKey(ctx context.Context) string {
	username := strings.TrimSpace(strings.ToLower(cm.Username))
	if username == "" {
		return ""
	}
	hash := sha256.Sum256([]byte(username))
	key := hex.EncodeToString(hash[:])
	slog.DebugContext(ctx, "member username index key built",
		"username", redaction.Redact(cm.Username),
		"key", key,
	)
	return key
}

// Tags generates a consistent set of tags for the committee member.
// IMPORTANT: If you modify this method, please update the Committee Member tags in
// docs/indexer-contract.md to ensure consumers understand how to use these tags for searching.
func (cm *CommitteeMember) Tags() []string {
	var tags []string

	if cm == nil {
		return nil
	}

	if cm.UID != "" {
		// without prefix
		tags = append(tags, cm.UID)
		// with prefix
		tag := fmt.Sprintf("committee_member_uid:%s", cm.UID)
		tags = append(tags, tag)
	}

	if cm.CommitteeUID != "" {
		tag := fmt.Sprintf("committee_uid:%s", cm.CommitteeUID)
		tags = append(tags, tag)
	}

	if cm.CommitteeCategory != "" {
		tag := fmt.Sprintf("committee_category:%s", cm.CommitteeCategory)
		tags = append(tags, tag)
	}

	if cm.ProjectUID != "" {
		tag := fmt.Sprintf("project_uid:%s", cm.ProjectUID)
		tags = append(tags, tag)
	}

	if cm.ProjectSlug != "" {
		tag := fmt.Sprintf("project_slug:%s", cm.ProjectSlug)
		tags = append(tags, tag)
	}

	if cm.Username != "" {
		tag := fmt.Sprintf("username:%s", cm.Username)
		tags = append(tags, tag)
	}

	if cm.Email != "" {
		tag := fmt.Sprintf("email:%s", cm.Email)
		tags = append(tags, tag)
	}

	if cm.Voting.Status != "" {
		tag := fmt.Sprintf("voting_status:%s", cm.Voting.Status)
		tags = append(tags, tag)
	}

	// Add organization information as tags
	if cm.Organization.ID != "" {
		tag := fmt.Sprintf("organization_id:%s", cm.Organization.ID)
		tags = append(tags, tag)
	}

	if cm.Organization.Name != "" {
		tag := fmt.Sprintf("organization_name:%s", cm.Organization.Name)
		tags = append(tags, tag)
	}

	if cm.Organization.Website != "" {
		tag := fmt.Sprintf("organization_website:%s", cm.Organization.Website)
		tags = append(tags, tag)
	}

	for _, issue := range cm.DataIssues {
		tags = append(tags, fmt.Sprintf("data_issue:%s", issue))
	}

	return tags
}

// NeedsSyncWith reports whether this member's denormalized committee fields
// differ from the current state of the given committee. Used by the sync handler
// to skip members that are already up to date, making re-runs idempotent.
func (cm *CommitteeMember) NeedsSyncWith(committee *CommitteeBase) bool {
	if cm == nil || committee == nil {
		return false
	}
	return cm.CommitteeName != committee.Name ||
		cm.CommitteeCategory != committee.Category ||
		cm.ProjectUID != committee.ProjectUID ||
		cm.ProjectSlug != committee.ProjectSlug
}

// isNoneVotingStatus reports whether s represents the "None" voting status,
// using a case-insensitive comparison to guard against legacy data casing variations.
func isNoneVotingStatus(s string) bool {
	return strings.EqualFold(s, votingStatusNone)
}

// votingStatusMissing reports whether s carries no real voting status: empty
// or the legacy "None" sentinel.
func votingStatusMissing(s string) bool {
	return strings.TrimSpace(s) == "" || isNoneVotingStatus(strings.TrimSpace(s))
}

// committeeRequiresOrganization reports whether the committee's settings
// require members to carry organization information: voting is enabled or
// business email is required.
func committeeRequiresOrganization(committee *Committee) bool {
	if committee == nil {
		return false
	}
	businessEmailRequired := committee.CommitteeSettings != nil && committee.BusinessEmailRequired
	return committee.EnableVoting || businessEmailRequired
}

// ComputeDataIssues returns the data issue codes for this member against the
// committee's current settings, in a fixed order. orgNotMember reports whether
// the member's organization id was found not to resolve to a live B2B org; the
// caller owns that lookup. It shares its rules with validate so the two cannot
// drift: organization_missing uses the same checkOrganizationRequirement test
// as validateOrganizationFields, so a name and website without an id count as organization
// information.
func (cm *CommitteeMember) ComputeDataIssues(committee *Committee, orgNotMember bool) []string {
	if cm == nil || committee == nil {
		return nil
	}
	var issues []string
	if cm.checkOrganizationRequirement(committee) != nil {
		issues = append(issues, DataIssueOrganizationMissing)
	}
	if orgNotMember && strings.TrimSpace(cm.Organization.ID) != "" {
		issues = append(issues, DataIssueOrganizationNotMember)
	}
	if committee.EnableVoting && votingStatusMissing(cm.Voting.Status) {
		issues = append(issues, DataIssueVotingStatusMissing)
	}
	return issues
}

// HasDataIssue reports whether the member's stored data issues include code.
func (cm *CommitteeMember) HasDataIssue(code string) bool {
	if cm == nil {
		return false
	}
	for _, issue := range cm.DataIssues {
		if issue == code {
			return true
		}
	}
	return false
}

// RefreshSettingsDataIssues recomputes the member's data issues against the
// committee's current settings, keeping the stored organization_not_member
// result (which needs a B2B lookup the caller does not repeat). It reports
// whether the stored codes changed.
func (cm *CommitteeMember) RefreshSettingsDataIssues(committee *Committee) bool {
	if cm == nil || committee == nil {
		return false
	}
	next := cm.ComputeDataIssues(committee, cm.HasDataIssue(DataIssueOrganizationNotMember))
	if slices.Equal(next, cm.DataIssues) {
		return false
	}
	cm.DataIssues = next
	return true
}

// WithInternalMemberWrite marks a member update made by the service itself (an event handler or a
// CLI repair) that carries stored data forward. Such an update never fails on the settings-dependent
// rules, so a member's pre-existing data issues cannot block it. It must never be selected from
// caller-controlled HTTP headers or payload fields.
func WithInternalMemberWrite(ctx context.Context) context.Context {
	return context.WithValue(ctx, constants.InternalMemberWriteContextID, true)
}

// IsInternalMemberWrite reports whether ctx was marked by WithInternalMemberWrite.
func IsInternalMemberWrite(ctx context.Context) bool {
	internal, _ := ctx.Value(constants.InternalMemberWriteContextID).(bool)
	return internal
}

// MemberValidationOptions adjusts update validation.
type MemberValidationOptions struct {
	// SkipSettingsRules skips the rules that depend on committee settings
	// (organization required, "None" voting status rejected). Internal writes
	// that only carry stored data forward set it so pre-existing data issues
	// never fail them.
	SkipSettingsRules bool
}

// Validate validates the committee member against the committee's requirements.
// It covers all standard cases including the restriction that voting-enabled
// committees may not have members with voting_status "None".
func (cm *CommitteeMember) Validate(committee *Committee) error {
	return cm.validate(committee, "", false)
}

// ValidateCreate validates a new member after profile enrichment. Both names must
// be present before persistence so a downstream v1 sync can create a contact.
// Updates use ValidateUpdate so incomplete legacy members remain editable.
func (cm *CommitteeMember) ValidateCreate(committee *Committee) error {
	return cm.ValidateCreateWithExistingStatus(committee, "")
}

// ValidateCreateWithExistingStatus is ValidateCreate for a create that carries
// a seat forward (a reassignment): existingStatus is the voting status of the
// seat being replaced, so a carried-over "None" gets the same legacy exemption
// an update does.
func (cm *CommitteeMember) ValidateCreateWithExistingStatus(committee *Committee, existingStatus string) error {
	if err := cm.validate(committee, existingStatus, false); err != nil {
		return err
	}
	if strings.TrimSpace(cm.FirstName) == "" {
		return errs.NewValidation("first_name is required")
	}
	if strings.TrimSpace(cm.LastName) == "" {
		return errs.NewValidation("last_name is required")
	}
	return nil
}

// ValidateUpdate runs all of the same checks as Validate and additionally
// applies the legacy-None exemption: if the existing member has no voting
// status (empty, or the v1 migration artifact "None"), the incoming update may
// send "None" or correct it without being rejected. The settings-dependent rules run only
// when the update changes the organization or voting fields, or turns the seat into
// a membership seat, so an edit to an unrelated field never fails on a
// problem the member already had.
func (cm *CommitteeMember) ValidateUpdate(committee *Committee, existing *CommitteeMember) error {
	return cm.ValidateUpdateWithOptions(committee, existing, MemberValidationOptions{})
}

// ValidateUpdateWithOptions is ValidateUpdate with options; see
// MemberValidationOptions.
func (cm *CommitteeMember) ValidateUpdateWithOptions(committee *Committee, existing *CommitteeMember, opts MemberValidationOptions) error {
	existingStatus := ""
	skipSettingsRules := opts.SkipSettingsRules
	if existing != nil {
		existingStatus = existing.Voting.Status
		// An empty status and "None" both mean no status (see VotingChanged),
		// so a member stored with either may carry "None" through an update.
		if votingStatusMissing(existingStatus) {
			existingStatus = votingStatusNone
		}
		becameMembershipSeat := cm != nil && IsMembershipEntitlement(cm.AppointedBy) && !IsMembershipEntitlement(existing.AppointedBy)
		if !cm.OrganizationChanged(existing) && !cm.VotingChanged(existing) && !becameMembershipSeat {
			skipSettingsRules = true
		}
	}
	return cm.validate(committee, existingStatus, skipSettingsRules)
}

// OrganizationChanged reports whether the member's organization fields differ
// from existing, ignoring surrounding whitespace. Every "no organization" name means
// the same thing (see NormalizeNone), so replacing one with another is not a change.
func (cm *CommitteeMember) OrganizationChanged(existing *CommitteeMember) bool {
	if cm == nil || existing == nil {
		return true
	}
	a, b := cm.Organization, existing.Organization // copies, so neither member is modified
	a.NormalizeNone()
	b.NormalizeNone()
	return strings.TrimSpace(a.ID) != strings.TrimSpace(b.ID) ||
		strings.TrimSpace(a.Name) != strings.TrimSpace(b.Name) ||
		strings.TrimSpace(a.Website) != strings.TrimSpace(b.Website)
}

// VotingChanged reports whether the member's voting status differs from
// existing, ignoring surrounding whitespace. An empty status and the legacy
// "None" sentinel both mean no voting status (see votingStatusMissing), so
// replacing one with the other is not a change.
func (cm *CommitteeMember) VotingChanged(existing *CommitteeMember) bool {
	if cm == nil || existing == nil {
		return true
	}
	if votingStatusMissing(cm.Voting.Status) && votingStatusMissing(existing.Voting.Status) {
		return false
	}
	return strings.TrimSpace(cm.Voting.Status) != strings.TrimSpace(existing.Voting.Status)
}

// validate is the shared implementation for the Validate* methods.
// existingStatus is the current voting status of the member being updated
// (empty string for creates). skipSettingsRules skips the rules that depend on
// committee settings.
func (cm *CommitteeMember) validate(committee *Committee, existingStatus string, skipSettingsRules bool) error {
	if cm == nil {
		return errs.NewValidation("committee member cannot be nil")
	}

	if committee == nil {
		return errs.NewValidation("committee cannot be nil")
	}

	if err := cm.validateRequiredFields(); err != nil {
		return err
	}

	if skipSettingsRules {
		return nil
	}

	if err := cm.validateOrganizationFields(committee); err != nil {
		return err
	}

	if err := cm.validateVotingStatus(committee, existingStatus); err != nil {
		return err
	}

	return nil
}

// validateRequiredFields validates basic required fields for all committee members
func (cm *CommitteeMember) validateRequiredFields() error {
	if cm.Email == "" {
		return errs.NewValidation("email is required")
	}

	return nil
}

// validateVotingStatus rejects "None" as an incoming voting status on voting-enabled committees,
// unless the existing member already carries "None" (the legacy corrective path).
// Pass an empty string for existingStatus on creates.
func (cm *CommitteeMember) validateVotingStatus(committee *Committee, existingStatus string) error {
	if committee.EnableVoting && isNoneVotingStatus(cm.Voting.Status) && !isNoneVotingStatus(existingStatus) {
		return errs.NewValidation(`voting_status "None" is not allowed on voting-enabled committees`)
	}
	return nil
}

// validateOrganizationFields applies the organization requirement on a write. A member written with
// no organization at all, where the caller did not send one (OrganizationSupplied is false), is an
// individual rather than an incomplete submission, so NoOrganizationName is recorded instead of
// rejecting the write. A seat that comes from a membership gets no such default, because it needs a
// real organization. Everything else must meet checkOrganizationRequirement, including an
// organization that was sent but was blank or was cleared before validation.
func (cm *CommitteeMember) validateOrganizationFields(committee *Committee) error {
	omitted := cm.Organization == (CommitteeMemberOrganization{}) && !cm.OrganizationSupplied
	if committeeRequiresOrganization(committee) && omitted && !IsMembershipEntitlement(cm.AppointedBy) {
		cm.Organization.Name = NoOrganizationName
	}
	return cm.checkOrganizationRequirement(committee)
}

// checkOrganizationRequirement returns a validation error when the committee requires an
// organization (business_email_required or voting enabled) and the member does not have one.
// The member meets it with an organization id, with both an organization name and website, or
// with a recorded "no organization" (see CommitteeMemberOrganization.IsNone), except in a
// seat that comes from a membership. Values are trimmed, so whitespace-only values count
// as empty. It never changes the member: validateOrganizationFields and the organization_missing
// data issue both use it, so the two cannot drift.
func (cm *CommitteeMember) checkOrganizationRequirement(committee *Committee) error {
	if !committeeRequiresOrganization(committee) {
		return nil
	}

	if cm.Organization.IsNone() {
		if IsMembershipEntitlement(cm.AppointedBy) {
			return errs.NewValidation("an organization is required for a member appointed by Membership Entitlement")
		}
		return nil
	}

	hasNameAndWebsite := strings.TrimSpace(cm.Organization.Name) != "" && strings.TrimSpace(cm.Organization.Website) != ""
	if strings.TrimSpace(cm.Organization.ID) == "" && !hasNameAndWebsite {
		return errs.NewValidation("organization id or organization name and domain are required when business email is required or voting is enabled")
	}

	return nil
}
