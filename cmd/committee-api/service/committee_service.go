// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	stderrors "errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	committeeservice "github.com/linuxfoundation/lfx-v2-committee-service/gen/committee_service"
	"github.com/linuxfoundation/lfx-v2-committee-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-committee-service/internal/domain/port"
	"github.com/linuxfoundation/lfx-v2-committee-service/internal/infrastructure/postgres"
	"github.com/linuxfoundation/lfx-v2-committee-service/internal/service"
	"github.com/linuxfoundation/lfx-v2-committee-service/pkg/constants"
	"github.com/linuxfoundation/lfx-v2-committee-service/pkg/errors"
	"github.com/linuxfoundation/lfx-v2-committee-service/pkg/redaction"
	"github.com/linuxfoundation/lfx-v2-committee-service/pkg/utils"
	fgatypes "github.com/linuxfoundation/lfx-v2-fga-sync/pkg/types"
	indexerTypes "github.com/linuxfoundation/lfx-v2-indexer-service/pkg/types"
	inviteapi "github.com/linuxfoundation/lfx-v2-invite-service/pkg/api"
	"golang.org/x/sync/errgroup"

	"goa.design/goa/v3/security"
)

// committeeServicesrvc service implementation with clean architecture
type committeeServicesrvc struct {
	committeeWriterOrchestrator service.CommitteeWriter
	committeeReaderOrchestrator service.CommitteeReader
	auth                        port.Authenticator
	storage                     port.CommitteeReaderWriter
	publisher                   port.CommitteePublisher
	inviteSender                port.InviteSender
	lfxSelfServeBaseURL         string
	userReader                  port.UserReader
	linkReader                  service.CommitteeLinkDataReader
	linkWriter                  service.CommitteeLinkDataWriter
	docReader                   service.CommitteeDocumentDataReader
	docWriter                   service.CommitteeDocumentDataWriter
	weeklyBriefReader           service.GroupWeeklyBriefDataReader
	weeklyBriefGenerator        service.GroupWeeklyBriefGenerator
	weeklyBriefWriter           service.GroupWeeklyBriefDataWriter
	weeklyBriefSharer           service.GroupWeeklyBriefDataSharer
	orgSeatReader               port.OrgCommitteeSeatReader
	extraReadiness              []port.ReadinessChecker
}

// JWTAuth implements the authorization logic for service "committee-service"
// for the "jwt" security scheme.
func (s *committeeServicesrvc) JWTAuth(ctx context.Context, token string, scheme *security.JWTScheme) (context.Context, error) {

	// Parse the Heimdall-authorized principal and email from the token.
	// Email is non-empty for user JWTs (set by Authelia's oidc_contextualizer); empty for M2M/anonymous.
	var principal, email string
	var err error
	if os.Getenv("COMMITTEE_AUDIT_ENABLED") == "true" {
		authenticator, ok := s.auth.(port.AuditAuthenticator)
		if !ok {
			return ctx, errors.NewForbidden("verified audit authentication is required")
		}
		var identity *model.AuthenticatedIdentity
		identity, err = authenticator.ParseIdentity(ctx, token, slog.Default())
		if err == nil {
			principal, email = identity.Principal, identity.Email
			// Anonymous reads remain supported, but no audit actor is invented;
			// an attempted anonymous source mutation fails at the store boundary.
			readOnly, _ := ctx.Value(constants.ReadOnlyRequestContextID).(bool)
			if principal != "_anonymous" && !readOnly {
				ctx, err = service.CaptureCommitteeAuditIdentity(ctx, identity, token)
			}
		}
	} else {
		principal, email, err = s.auth.ParsePrincipal(ctx, token, slog.Default())
	}
	if err != nil {
		slog.ErrorContext(ctx, "committeeService.jwt-auth",
			"error", err,
			"token_length", len(token),
		)
		return ctx, err
	}

	ctx = context.WithValue(ctx, constants.PrincipalContextID, principal)
	ctx = context.WithValue(ctx, constants.EmailContextID, email)
	return ctx, nil
}

// Create Committee
func (s *committeeServicesrvc) CreateCommittee(ctx context.Context, p *committeeservice.CreateCommitteePayload) (res *committeeservice.CommitteeFullWithReadonlyAttributes, err error) {
	slog.DebugContext(ctx, "committeeService.create-committee",
		"project_uid", p.ProjectUID,
		"name", p.Name,
		"x_sync", p.XSync,
	)

	// Enrich writer/auditor usernames from the auth service; caller-supplied LFIDs are untrusted.
	if err := s.enrichAllRoleFields(ctx, p.Writers, p.Auditors); err != nil {
		return nil, wrapError(ctx, err)
	}

	// After enrichment, every entry must have at least an email or a resolved username.
	if err := validateIdentityFields(p.Writers, p.Auditors); err != nil {
		return nil, wrapError(ctx, err)
	}

	// Convert payload to DTO
	request := s.convertPayloadToDomain(p)

	// Execute use case
	response, err := s.committeeWriterOrchestrator.Create(ctx, request, p.XSync)
	if err != nil {
		return nil, wrapError(ctx, err)
	}

	// Convert response to GOA result
	result := s.convertDomainToFullResponse(response)

	return result, nil
}

// GetCommitteeBase retrieves the committee base information by UID.
func (s *committeeServicesrvc) GetCommitteeBase(ctx context.Context, p *committeeservice.GetCommitteeBasePayload) (res *committeeservice.GetCommitteeBaseResult, err error) {

	slog.DebugContext(ctx, "committeeService.get-committee-base",
		"committee_uid", p.UID,
	)

	// Execute use case
	committeeBase, revision, err := s.committeeReaderOrchestrator.GetBase(ctx, *p.UID)
	if err != nil {
		return nil, wrapError(ctx, err)
	}

	// Convert domain model to GOA response
	result := s.convertBaseToResponse(committeeBase)

	// Create result with ETag (using revision from NATS)
	revisionStr := fmt.Sprintf("%d", revision)
	res = &committeeservice.GetCommitteeBaseResult{
		CommitteeBase: result,
		Etag:          &revisionStr,
	}

	return res, nil
}

// Update Committee
func (s *committeeServicesrvc) UpdateCommitteeBase(ctx context.Context, p *committeeservice.UpdateCommitteeBasePayload) (res *committeeservice.CommitteeBaseWithReadonlyAttributes, err error) {
	slog.DebugContext(ctx, "committeeService.update-committee-base",
		"committee_uid", p.UID,
		"x_sync", p.XSync,
	)

	// Parse ETag to get revision for optimistic locking
	parsedRevision, err := etagValidator(p.IfMatch)
	if err != nil {
		slog.ErrorContext(ctx, "invalid ETag",
			"error", err,
			"etag", p.IfMatch,
			"committee_uid", p.UID,
		)
		return nil, wrapError(ctx, err)
	}

	// Convert payload to domain model
	committee := s.convertPayloadToUpdateBase(p)

	// Execute use case
	updatedCommittee, err := s.committeeWriterOrchestrator.Update(ctx, committee, parsedRevision, p.XSync)
	if err != nil {
		return nil, wrapError(ctx, err)
	}

	// Convert response to GOA result
	result := s.convertBaseToResponse(&updatedCommittee.CommitteeBase)

	return result, nil
}

// Delete Committee
func (s *committeeServicesrvc) DeleteCommittee(ctx context.Context, p *committeeservice.DeleteCommitteePayload) error {
	slog.DebugContext(ctx, "committeeService.delete-committee",
		"committee_uid", p.UID,
		"x_sync", p.XSync,
	)

	// Parse ETag to get revision for optimistic locking
	parsedRevision, err := etagValidator(p.IfMatch)
	if err != nil {
		slog.ErrorContext(ctx, "invalid ETag",
			"error", err,
			"etag", p.IfMatch,
			"committee_uid", p.UID,
		)
		return wrapError(ctx, err)
	}

	// Execute delete use case
	errDelete := s.committeeWriterOrchestrator.Delete(ctx, *p.UID, parsedRevision, p.XSync)
	if errDelete != nil {
		return wrapError(ctx, errDelete)
	}

	return nil
}

// Get Committee Settings
func (s *committeeServicesrvc) GetCommitteeSettings(ctx context.Context, p *committeeservice.GetCommitteeSettingsPayload) (res *committeeservice.GetCommitteeSettingsResult, err error) {

	slog.DebugContext(ctx, "committeeService.get-committee-settings",
		"committee_uid", p.UID,
	)

	// Execute use case
	committeeSettings, revision, err := s.committeeReaderOrchestrator.GetSettings(ctx, *p.UID)
	if err != nil {
		return nil, wrapError(ctx, err)
	}

	// Convert domain model to GOA response
	result := s.convertSettingsToResponse(committeeSettings)

	// Create result with ETag (using revision from NATS)
	revisionStr := fmt.Sprintf("%d", revision)
	res = &committeeservice.GetCommitteeSettingsResult{
		CommitteeSettings: result,
		Etag:              &revisionStr,
	}

	return res, nil
}

// Update Committee Settings
func (s *committeeServicesrvc) UpdateCommitteeSettings(ctx context.Context, p *committeeservice.UpdateCommitteeSettingsPayload) (res *committeeservice.CommitteeSettingsWithReadonlyAttributes, err error) {
	slog.DebugContext(ctx, "committeeService.update-committee-settings",
		"committee_uid", p.UID,
		"x_sync", p.XSync,
	)

	// Parse ETag to get revision for optimistic locking
	parsedRevision, err := etagValidator(p.IfMatch)
	if err != nil {
		slog.ErrorContext(ctx, "invalid ETag",
			"error", err,
			"etag", p.IfMatch,
			"committee_uid", p.UID,
		)
		return nil, wrapError(ctx, err)
	}

	// Enrich writer/auditor usernames from the auth service; caller-supplied LFIDs are untrusted.
	if err := s.enrichAllRoleFields(ctx, p.Writers, p.Auditors); err != nil {
		return nil, wrapError(ctx, err)
	}

	// After enrichment, every entry must have at least an email or a resolved username.
	if err := validateIdentityFields(p.Writers, p.Auditors); err != nil {
		return nil, wrapError(ctx, err)
	}

	// Fetch existing settings so stored writer/auditor identity can be preserved during conversion.
	existingSettings, existingRevision, errGet := s.committeeReaderOrchestrator.GetSettings(ctx, *p.UID)
	if errGet != nil {
		return nil, wrapError(ctx, errGet)
	}
	if existingRevision != parsedRevision {
		return nil, wrapError(ctx, errors.NewConflict("committee settings have been modified by another process"))
	}
	if (p.LastReviewedBy != nil && *p.LastReviewedBy == "") || reviewFieldsChanged(p.LastReviewedAt, p.LastReviewedBy, existingSettings) {
		p.LastReviewedAt, p.LastReviewedBy, err = s.resolveReviewWrite(ctx, p.BearerToken, p.XSync, false, p.LastReviewedAt, p.LastReviewedBy)
		if err != nil {
			return nil, wrapError(ctx, err)
		}
	}

	// Convert payload to domain model, seeding each user from the existing record.
	settings := s.convertPayloadToUpdateSettings(p, existingSettings)

	// Execute use case
	updatedSettings, err := s.committeeWriterOrchestrator.UpdateSettings(ctx, settings, parsedRevision, p.XSync)
	if err != nil {
		return nil, wrapError(ctx, err)
	}

	// Convert response to GOA result
	result := s.convertSettingsToResponse(updatedSettings)

	return result, nil
}

// RecordCommitteeReview stamps a review by the authenticated human. Callers
// cannot choose a reviewer or backdate it; historical import remains a
// separately guarded settings PUT for the v1 sync helper.
func (s *committeeServicesrvc) RecordCommitteeReview(ctx context.Context, p *committeeservice.RecordCommitteeReviewPayload) (*committeeservice.CommitteeSettingsWithReadonlyAttributes, error) {
	// Same gate that enables audit capture at startup, so the action and the
	// review-action outbox marker can never disagree about durable storage.
	if enabled, err := postgres.AuditEnabled(os.Getenv); err != nil || !enabled {
		return nil, wrapError(ctx, errors.NewServiceUnavailable("durable review recording requires audited PostgreSQL-primary storage"))
	}
	if p.UID == nil {
		return nil, wrapError(ctx, errors.NewValidation("committee uid is required"))
	}
	revision, err := etagValidator(&p.IfMatch)
	if err != nil {
		return nil, wrapError(ctx, err)
	}
	at, by, err := s.resolveReviewWrite(ctx, p.BearerToken, false, true, nil, nil)
	if err != nil {
		return nil, wrapError(ctx, err)
	}
	current, currentRevision, err := s.committeeReaderOrchestrator.GetSettings(ctx, *p.UID)
	if err != nil {
		return nil, wrapError(ctx, err)
	}
	// The writer re-checks If-Match, but the cloned snapshot must be that
	// revision too, or a concurrent update could be overwritten with stale data.
	if currentRevision != revision {
		return nil, wrapError(ctx, errors.NewConflict("committee settings have been modified by another process"))
	}
	updated := *current
	updated.UID = *p.UID
	updated.LastReviewedAt, updated.LastReviewedBy = at, by
	ctx = context.WithValue(ctx, constants.ReviewActionContextID, true)
	result, err := s.committeeWriterOrchestrator.UpdateSettings(ctx, &updated, revision, false)
	if err != nil {
		return nil, wrapError(ctx, err)
	}
	return s.convertSettingsToResponse(result), nil
}

// CreateCommitteeMember adds a new member to a committee
func (s *committeeServicesrvc) CreateCommitteeMember(ctx context.Context, p *committeeservice.CreateCommitteeMemberPayload) (res *committeeservice.CommitteeMemberFullWithReadonlyAttributes, err error) {

	slog.DebugContext(ctx, "committeeMemberService.create-committee-member",
		"committee_uid", p.UID,
		"email", redaction.RedactEmail(p.Email),
		"x_sync", p.XSync,
	)

	// Convert payload to domain model
	request := s.convertMemberPayloadToDomain(p)

	if !p.SkipEnrichment {
		s.enrichMember(ctx, request)
	}

	// Execute use case
	response, err := s.committeeWriterOrchestrator.CreateMember(ctx, request, p.XSync, p.SkipEnrichment)
	if err != nil {
		return nil, wrapError(ctx, err)
	}

	// Convert response to GOA result
	result := s.convertMemberDomainToFullResponse(response)

	return result, nil
}

// BulkCreateCommitteeMembers adds up to 100 members to a committee and reports an added, skipped,
// or failed result for every submitted row. Each row is enriched and created exactly as a single
// create-committee-member request would be, inside the orchestrator's bounded worker pool.
func (s *committeeServicesrvc) BulkCreateCommitteeMembers(ctx context.Context, p *committeeservice.BulkCreateCommitteeMembersPayload) (res *committeeservice.CommitteeMemberBulkCreateResult, err error) {
	if p == nil {
		return nil, &committeeservice.BadRequestError{Message: "request payload is required"}
	}

	slog.DebugContext(ctx, "committeeMemberService.bulk-create-committee-members",
		"committee_uid", p.UID,
		"rows", len(p.Members),
		"x_sync", p.XSync,
	)

	members := make([]*model.CommitteeMember, len(p.Members))
	for i, row := range p.Members {
		members[i] = s.convertBulkMemberRowToDomain(p.UID, p.SkipNotification, row)
	}

	opts := service.BulkMemberCreateOptions{Sync: p.XSync, SkipEnrichment: p.SkipEnrichment}
	if !p.SkipEnrichment {
		opts.Enrich = s.enrichMember
	}

	results, err := s.committeeWriterOrchestrator.CreateMembers(ctx, p.UID, members, opts)
	if err != nil {
		return nil, wrapError(ctx, err)
	}

	return s.convertBulkMemberResultsToResponse(results), nil
}

// GetCommitteeMember retrieves a specific committee member by UID
func (s *committeeServicesrvc) GetCommitteeMember(ctx context.Context, p *committeeservice.GetCommitteeMemberPayload) (res *committeeservice.GetCommitteeMemberResult, err error) {

	slog.DebugContext(ctx, "committeeMemberService.get-committee-member",
		"committee_uid", p.UID,
		"member_uid", p.MemberUID,
	)

	// Execute use case
	committeeMember, revision, err := s.committeeReaderOrchestrator.GetMember(ctx, p.UID, p.MemberUID)
	if err != nil {
		return nil, wrapError(ctx, err)
	}

	// Convert domain model to GOA response
	result := s.convertMemberDomainToFullResponse(committeeMember)

	// Create result with ETag (using revision from NATS)
	revisionStr := fmt.Sprintf("%d", revision)
	res = &committeeservice.GetCommitteeMemberResult{
		Member: result,
		Etag:   &revisionStr,
	}

	return res, nil
}

// ListCommitteeMembers returns every member of a committee (PCC-1657). Delegates to the same
// ListMembersByCommittee secondary-index scan already used internally by LeaveCommittee and by
// the NATS list-members handler; this just exposes it over HTTP for gateway-only consumers.
func (s *committeeServicesrvc) ListCommitteeMembers(ctx context.Context, p *committeeservice.ListCommitteeMembersPayload) (res []*committeeservice.CommitteeMemberFullWithReadonlyAttributes, err error) {
	slog.DebugContext(ctx, "committeeMemberService.list-committee-members", "committee_uid", p.UID)

	if _, _, err := s.committeeReaderOrchestrator.GetBase(ctx, p.UID); err != nil {
		return nil, wrapError(ctx, err)
	}

	members, err := s.committeeReaderOrchestrator.ListMembersByCommittee(ctx, p.UID)
	if err != nil {
		return nil, wrapError(ctx, err)
	}

	result := make([]*committeeservice.CommitteeMemberFullWithReadonlyAttributes, 0, len(members))
	for _, m := range members {
		result = append(result, s.convertMemberDomainToFullResponse(m))
	}

	return result, nil
}

// ListMyCommitteeMemberships returns the caller's own member records. The caller is the token's
// principal and nothing in the request can name another user, so the route needs no FGA check.
// Only the username is matched: an e-mail claim is not proof of owning a member record's e-mail.
func (s *committeeServicesrvc) ListMyCommitteeMemberships(ctx context.Context, p *committeeservice.ListMyCommitteeMembershipsPayload) (res []*committeeservice.CommitteeMemberFullWithReadonlyAttributes, err error) {
	principal, _ := ctx.Value(constants.PrincipalContextID).(string)
	principal = strings.TrimSpace(principal)
	if principal == "" || principal == "_anonymous" || strings.HasSuffix(principal, "@clients") {
		return nil, wrapError(ctx, errors.NewForbidden("committee memberships can only be listed for a signed-in user"))
	}
	slog.DebugContext(ctx, "committeeService.list-my-committee-memberships", "principal", redaction.Redact(principal))

	members, err := s.committeeReaderOrchestrator.ListMembersByUsername(ctx, principal)
	if err != nil {
		return nil, wrapError(ctx, err)
	}

	// Leave out members a deleted committee left behind (the KV store keeps them).
	committeeExists := map[string]bool{}
	result := make([]*committeeservice.CommitteeMemberFullWithReadonlyAttributes, 0, len(members))
	for _, m := range members {
		exists, seen := committeeExists[m.CommitteeUID]
		if !seen {
			_, _, errGet := s.committeeReaderOrchestrator.GetBase(ctx, m.CommitteeUID)
			var notFound errors.NotFound
			switch {
			case errGet == nil:
				exists = true
			case stderrors.As(errGet, &notFound):
				exists = false
			default:
				return nil, wrapError(ctx, errGet)
			}
			committeeExists[m.CommitteeUID] = exists
		}
		if exists {
			result = append(result, s.convertMemberDomainToFullResponse(m))
		}
	}

	return result, nil
}

// GetOrgCommitteeSeats lists a B2B org's committee seats across the membership project family for the
// Org Lens Board & Committee tab, paginated. The org filter is the sole scoping control (best-effort:
// org_id is self-reported until LFXV2-330).
func (s *committeeServicesrvc) GetOrgCommitteeSeats(ctx context.Context, p *committeeservice.GetOrgCommitteeSeatsPayload) (res *committeeservice.OrgCommitteeSeatPage, err error) {
	slog.DebugContext(ctx, "committeeService.get-org-committee-seats",
		"org_uid", p.UID,
		"project_uids_count", len(p.ProjectUids),
	)

	if s.orgSeatReader == nil {
		return nil, wrapError(ctx, errors.NewServiceUnavailable("org committee seat reader is not configured"))
	}
	if len(seatCursorKey) == 0 {
		// Page-token signing key not provisioned in this environment (ORG_SEAT_PAGE_TOKEN_HMAC_KEY).
		// Degrade this endpoint only — the rest of the service stays healthy — rather than serving
		// forgeable page tokens or crashing the pod.
		return nil, wrapError(ctx, errors.NewServiceUnavailable("org committee seat pagination is unavailable: ORG_SEAT_PAGE_TOKEN_HMAC_KEY is not configured"))
	}

	members, err := s.orgSeatReader.ListOrgCommitteeSeats(ctx, p.UID, p.ProjectUids)
	if err != nil {
		return nil, wrapError(ctx, err)
	}

	// Deterministic keyset order: sort by member UID so a page boundary is "after the last UID
	// returned". This is stable against deletes and re-fetches within a snapshot; it is NOT
	// insert-stable — because UIDs are random UUIDs, a seat inserted concurrently between page calls
	// may sort before the cursor and be missed (acceptable here: the org's seat set is near-static and
	// a fresh re-list converges). Unlike an offset, it never shifts or skips already-returned rows.
	slices.SortFunc(members, func(a, b *model.CommitteeMember) int {
		return strings.Compare(uidOf(a), uidOf(b))
	})

	pageSize := defaultOrgSeatPageSize
	if p.PageSize != nil && *p.PageSize > 0 {
		pageSize = *p.PageSize
	}
	if pageSize > maxOrgSeatPageSize {
		pageSize = maxOrgSeatPageSize
	}

	afterUID, errCursor := decodeSeatCursor(p.PageToken)
	if errCursor != nil {
		return nil, wrapError(ctx, errors.NewValidation("invalid page_token"))
	}

	page := &committeeservice.OrgCommitteeSeatPage{
		Seats: make([]*committeeservice.OrgCommitteeSeat, 0, pageSize),
	}
	var lastUID string
	for _, m := range members {
		if m == nil {
			continue
		}
		if afterUID != "" && m.UID <= afterUID { // keyset: skip up to and including the cursor UID
			continue
		}
		if len(page.Seats) >= pageSize {
			// At least one eligible row remains beyond this page → emit a next-page cursor.
			next := encodeSeatCursor(lastUID)
			page.PageToken = &next
			break
		}
		page.Seats = append(page.Seats, orgSeatFromMember(m))
		lastUID = m.UID
	}
	return page, nil
}

// uidOf safely reads a member UID for sorting (nil sorts first).
func uidOf(m *model.CommitteeMember) string {
	if m == nil {
		return ""
	}
	return m.UID
}

// org-committee-seat pagination defaults (LFXV2-1865).
const (
	defaultOrgSeatPageSize = 100
	maxOrgSeatPageSize     = 5000
)

// seatCursorKey signs page tokens so clients treat them as opaque and cannot forge or hand-construct a
// cursor. It is sourced solely from ORG_SEAT_PAGE_TOKEN_HMAC_KEY and must be stable across replicas and
// rolling restarts so pagination survives horizontal scaling. There is deliberately no hardcoded
// fallback for any environment (a public in-repo key would make tokens forgeable, which is unacceptable
// even in shared dev): when the env var is unset the key is empty and GetOrgCommitteeSeats degrades to a
// 503 — only the org-seat read is disabled, the rest of the service stays healthy and never crashes.
var seatCursorKey = []byte(os.Getenv("ORG_SEAT_PAGE_TOKEN_HMAC_KEY"))

// encodeSeatCursor produces an opaque, HMAC-signed page token for the keyset position (the last UID
// returned): base64url( HMAC-SHA256(afterUID) || afterUID ).
func encodeSeatCursor(afterUID string) string {
	mac := hmac.New(sha256.New, seatCursorKey)
	mac.Write([]byte(afterUID))
	return base64.RawURLEncoding.EncodeToString(append(mac.Sum(nil), []byte(afterUID)...))
}

// decodeSeatCursor verifies a page token's signature and returns the keyset position. A nil/empty token
// is the first page (""). A malformed or tampered token is an error so the caller can return 400.
func decodeSeatCursor(token *string) (string, error) {
	if token == nil || *token == "" {
		return "", nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(*token)
	if err != nil || len(raw) < sha256.Size {
		return "", fmt.Errorf("malformed page_token")
	}
	sig, afterUID := raw[:sha256.Size], raw[sha256.Size:]
	mac := hmac.New(sha256.New, seatCursorKey)
	mac.Write(afterUID)
	if !hmac.Equal(sig, mac.Sum(nil)) {
		return "", fmt.Errorf("invalid page_token signature")
	}
	return string(afterUID), nil
}

// isMembershipEntitlement reports whether a seat is org-reassignable — appointment type
// "Membership Entitlement" (case-insensitive), independent of committee type.
func isMembershipEntitlement(appointedBy string) bool {
	return strings.EqualFold(strings.TrimSpace(appointedBy), "Membership Entitlement")
}

// seatEnumNone is the Default the seat DTO declares for role_name, voting_status and
// appointed_by (cmd/committee-api/design/type.go). The three attributes are Required, so
// Goa generates no zero-fill for them; a member stored with a blank value (accept-invite,
// approve-application and join build members without one) would otherwise be serialised
// as "" and rejected by every generated client's enum validation, failing the whole page.
const seatEnumNone = "None"

// seatEnumOrNone returns v with surrounding whitespace trimmed, or seatEnumNone when v is
// blank (empty or whitespace-only). Trimming keeps the wire value consistent with
// isMembershipEntitlement, which ignores surrounding whitespace, so is_org_editable and the
// emitted appointed_by always agree. Beyond trimming, non-blank values are passed through
// untouched: no case-folding and no enum mapping.
func seatEnumOrNone(v string) string {
	t := strings.TrimSpace(v)
	if t == "" {
		return seatEnumNone
	}
	return t
}

// orgSeatFromMember maps a domain committee member to the Org Lens seat DTO, computing the
// endpoint-derived is_org_editable / reason from the appointment type.
func orgSeatFromMember(m *model.CommitteeMember) *committeeservice.OrgCommitteeSeat {
	// Editability is derived from the RAW appointment type (isMembershipEntitlement is
	// case/space-insensitive) before any enum defaulting is applied to the wire value.
	editable := isMembershipEntitlement(m.AppointedBy)
	seat := &committeeservice.OrgCommitteeSeat{
		UID:               m.UID,
		CommitteeUID:      m.CommitteeUID,
		CommitteeName:     m.CommitteeName,
		CommitteeCategory: m.CommitteeCategory,
		FirstName:         m.FirstName,
		LastName:          m.LastName,
		Email:             m.Email,
		RoleName:          seatEnumOrNone(m.Role.Name),
		VotingStatus:      seatEnumOrNone(m.Voting.Status),
		AppointedBy:       seatEnumOrNone(m.AppointedBy),
		OrganizationID:    utils.NormalizeAccountSFID(m.Organization.ID),
		IsOrgEditable:     editable,
	}
	if m.JobTitle != "" {
		jt := m.JobTitle
		seat.JobTitle = &jt
	}
	// project_uid / project_slug are optional foundation tags on the model; only set them when present
	// so empty values aren't serialized as empty strings.
	if m.ProjectUID != "" {
		pu := m.ProjectUID
		seat.ProjectUID = &pu
	}
	if m.ProjectSlug != "" {
		ps := m.ProjectSlug
		seat.ProjectSlug = &ps
	}
	if m.Avatar != "" {
		av := m.Avatar
		seat.Avatar = &av
	}
	if m.Username != "" {
		un := m.Username
		seat.Username = &un
	}
	if !editable {
		reason := "This seat is held by foundation election or appointment, not by your organization's membership entitlement."
		seat.Reason = &reason
	}
	return seat
}

// ReassignOrgCommitteeSeat reassigns a Membership-Entitlement committee seat to a new holder for the
// Org Lens Board & Committee tab. It enforces, in code, that the seat belongs to the path org and that
// the seat is a Membership-Entitlement seat, then performs an atomic ReassignMember (create new +
// delete old, with rollback) preserving role/voting/appointed_by.
func (s *committeeServicesrvc) ReassignOrgCommitteeSeat(ctx context.Context, p *committeeservice.ReassignOrgCommitteeSeatPayload) (res *committeeservice.OrgCommitteeSeat, err error) {
	slog.DebugContext(ctx, "committeeService.reassign-org-committee-seat",
		"org_uid", p.UID,
		"member_uid", p.MemberUID,
		"committee_uid", p.CommitteeUID,
		"new_holder_email", redaction.RedactEmail(p.Email),
	)

	// Read the current member (system of record) for the entitlement guard + field preservation.
	member, rev, err := s.committeeReaderOrchestrator.GetMember(ctx, p.CommitteeUID, p.MemberUID)
	if err != nil {
		return nil, wrapError(ctx, err)
	}

	// Org-ownership guard: the seat must belong to the org named in the path. The edge only checks
	// b2b_org:{uid}#writer, so without this a caller authorized for one org could mutate another
	// org's seat by passing a foreign committee_uid/member_uid. Return NotFound to avoid leaking
	// the existence of seats outside the caller's org. Normalize both sides to the 18-char canonical
	// SFID so a 15-char stored organization.id still matches the 18-char path UID (same Salesforce record).
	if !strings.EqualFold(utils.NormalizeAccountSFID(member.Organization.ID), utils.NormalizeAccountSFID(p.UID)) {
		return nil, wrapError(ctx, errors.NewNotFound("seat not found"))
	}

	// Service-side entitlement guard: only "Membership Entitlement" seats are org-reassignable
	// (by appointment type, independent of committee type). FGA cannot express this.
	if !isMembershipEntitlement(member.AppointedBy) {
		return nil, wrapError(ctx, errors.NewForbidden("seat is not org-editable (not a Membership Entitlement seat)"))
	}

	// Build the replacement seat. A reassignment preserves the seat itself — its committee, role,
	// voting status, appointment type, and holding organization — and swaps only the person holding
	// it. Construct a FRESH base and copy ONLY those seat-defining fields (an allowlist), so future
	// additions to CommitteeMemberBase don't silently leak the previous holder's identity/profile/
	// timestamps onto the new seat. UID/Username are left empty (assigned by CreateMember;
	// username is resolved from the new holder's email).
	newMember := &model.CommitteeMember{CommitteeMemberBase: model.CommitteeMemberBase{
		Role:              member.Role,
		AppointedBy:       member.AppointedBy,
		Status:            member.Status,
		Voting:            member.Voting,
		Organization:      member.Organization,
		CommitteeUID:      member.CommitteeUID,
		CommitteeName:     member.CommitteeName,
		CommitteeCategory: member.CommitteeCategory,
		ProjectUID:        member.ProjectUID,
		ProjectSlug:       member.ProjectSlug,
		FirstName:         p.FirstName,
		LastName:          p.LastName,
		Email:             p.Email,
	}}

	// Atomic reassign via the orchestrator's defined create+delete+rollback pattern: the new holder
	// is created (full pipeline incl. by-committee + by-organization indices) and the old member is
	// deleted; if the delete fails the new member is rolled back so no duplicate seat remains.
	created, err := s.committeeWriterOrchestrator.ReassignMember(ctx, p.MemberUID, rev, newMember, false)
	if err != nil {
		return nil, wrapError(ctx, err)
	}

	return orgSeatFromMember(created), nil
}

// UpdateCommitteeMember updates an existing committee member
func (s *committeeServicesrvc) UpdateCommitteeMember(ctx context.Context, p *committeeservice.UpdateCommitteeMemberPayload) (res *committeeservice.CommitteeMemberFullWithReadonlyAttributes, err error) {

	slog.DebugContext(ctx, "committeeMemberService.update-committee-member",
		"committee_uid", p.UID,
		"member_uid", p.MemberUID,
		"email", redaction.RedactEmail(p.Email),
		"x_sync", p.XSync,
	)

	// Parse ETag to get revision for optimistic locking
	parsedRevision, err := etagValidator(p.IfMatch)
	if err != nil {
		slog.ErrorContext(ctx, "invalid ETag",
			"error", err,
			"etag", p.IfMatch,
			"committee_uid", p.UID,
			"member_uid", p.MemberUID,
		)
		return nil, wrapError(ctx, err)
	}

	// Convert payload to domain model
	committeeMember := s.convertPayloadToUpdateMember(p)

	if errKeep := s.keepStoredOrganizationID(ctx, p, committeeMember, parsedRevision); errKeep != nil {
		return nil, wrapError(ctx, errKeep)
	}

	if !p.SkipEnrichment {
		s.enrichMember(ctx, committeeMember)
	}

	// Execute use case
	updatedMember, err := s.committeeWriterOrchestrator.UpdateMember(ctx, committeeMember, parsedRevision, p.XSync, p.SkipEnrichment)
	if err != nil {
		return nil, wrapError(ctx, err)
	}

	// Convert response to GOA result
	result := s.convertMemberDomainToFullResponse(updatedMember)

	return result, nil
}

// keepStoredOrganizationID carries the stored organization id onto an update whose payload sends the
// organization with no id (absent or null) and the stored name and website. LFX Self Serve sends
// organization.id as null on every member edit, so without this an edit that leaves the organization
// alone would clear an id set by v1 sync or the CLI. An explicit "" id still clears the id, a different
// name or website names a different organization whose id is not carried over, and a payload with no
// organization object is left as it is. The stored member is read only when the payload qualifies, and
// only a read at the If-Match revision is used: any other revision fails the orchestrator's check.
func (s *committeeServicesrvc) keepStoredOrganizationID(ctx context.Context, p *committeeservice.UpdateCommitteeMemberPayload, member *model.CommitteeMember, revision uint64) error {
	if p == nil || p.Organization == nil || p.Organization.ID != nil || s.storage == nil {
		return nil
	}
	existing, existingRevision, err := s.storage.GetMember(ctx, p.MemberUID)
	if err != nil {
		slog.ErrorContext(ctx, "failed to retrieve committee member before update",
			"error", err,
			"committee_uid", p.UID,
			"member_uid", p.MemberUID,
		)
		return err
	}
	if existingRevision != revision || existing.CommitteeUID != p.UID {
		// The orchestrator rejects this update; leave the payload as sent.
		return nil
	}
	if !organizationOmitsStoredID(p.Organization.Name, p.Organization.Website, existing.Organization) {
		return nil
	}
	member.Organization.ID = existing.Organization.ID
	slog.DebugContext(ctx, "keeping stored organization id for an update that omits it",
		"committee_uid", p.UID,
		"member_uid", p.MemberUID,
		"organization_id", existing.Organization.ID,
	)
	return nil
}

// DeleteCommitteeMember removes a member from a committee
func (s *committeeServicesrvc) DeleteCommitteeMember(ctx context.Context, p *committeeservice.DeleteCommitteeMemberPayload) error {

	slog.DebugContext(ctx, "committeeMemberService.delete-committee-member",
		"committee_uid", p.UID,
		"member_uid", p.MemberUID,
		"x_sync", p.XSync,
	)

	// Parse ETag to get revision for optimistic locking
	parsedRevision, err := etagValidator(p.IfMatch)
	if err != nil {
		slog.ErrorContext(ctx, "invalid ETag",
			"error", err,
			"etag", p.IfMatch,
			"committee_uid", p.UID,
			"member_uid", p.MemberUID,
		)
		return wrapError(ctx, err)
	}

	// Execute delete use case
	errDelete := s.committeeWriterOrchestrator.DeleteMember(ctx, p.UID, p.MemberUID, parsedRevision, p.XSync, p.SkipNotification)
	if errDelete != nil {
		return wrapError(ctx, errDelete)
	}

	return nil
}

// GetInvite retrieves a single invite by UID
func (s *committeeServicesrvc) GetInvite(ctx context.Context, p *committeeservice.GetInvitePayload) (*committeeservice.CommitteeInviteWithReadonlyAttributes, error) {
	slog.DebugContext(ctx, "committeeService.get-invite",
		"committee_uid", p.UID,
		"invite_uid", p.InviteUID,
	)

	invite, _, err := s.storage.GetInvite(ctx, p.InviteUID)
	if err != nil {
		return nil, wrapError(ctx, err)
	}

	if invite.CommitteeUID != p.UID {
		return nil, wrapError(ctx, errors.NewNotFound("invite not found in this committee"))
	}

	s.enrichInviteFromCommittee(ctx, invite, p.UID)

	return s.convertInviteDomainToResponse(invite), nil
}

// CreateInvite creates a new invite for a committee
func (s *committeeServicesrvc) CreateInvite(ctx context.Context, p *committeeservice.CreateInvitePayload) (*committeeservice.CommitteeInviteWithReadonlyAttributes, error) {
	slog.DebugContext(ctx, "committeeService.create-invite",
		"committee_uid", p.UID,
		"invitee_email", redaction.RedactEmail(p.InviteeEmail),
	)

	// Verify committee exists.
	committeeBase, _, err := s.storage.GetBase(ctx, p.UID)
	if err != nil {
		return nil, wrapError(ctx, err)
	}

	// Best-effort: settings drive organization_required; missing settings means false.
	committeeSettings, _, settingsErr := s.storage.GetSettings(ctx, p.UID)
	if settingsErr != nil {
		slog.WarnContext(ctx, "CreateInvite: failed to get committee settings for organization_required",
			"committee_uid", p.UID, "error", settingsErr)
	}
	orgRequired := committeeBase.EnableVoting || (committeeSettings != nil && committeeSettings.BusinessEmailRequired)

	var inviteOrgID, inviteOrgName, inviteOrgWebsite *string
	if p.Organization != nil {
		inviteOrgID = p.Organization.ID
		inviteOrgName = p.Organization.Name
		inviteOrgWebsite = p.Organization.Website
	}
	inviteOrganization := organizationPtrFromFields(inviteOrgID, inviteOrgName, inviteOrgWebsite)

	// Resolve the inviter (name/username/email/avatar) from the authenticated principal
	// once, then persist it on the invite so the invitee can see who invited them in-app
	// without depending on email delivery. Best-effort: a nil result degrades to no inviter
	// rather than failing invite creation.
	inviter := s.resolveInviterUser(ctx)

	createdAt := time.Now().UTC()
	invite := &model.CommitteeInvite{
		UID:                  uuid.New().String(),
		CommitteeUID:         p.UID,
		CommitteeName:        committeeBase.Name,
		OrganizationRequired: orgRequired,
		InviteeEmail:         p.InviteeEmail,
		Organization:         inviteOrganization,
		Status:               "pending",
		CreatedAt:            createdAt,
		Inviter:              inviter,
		// Mirror the invite-service default token TTL (30 days) so the persisted expiry
		// matches the actual invite link lifetime.
		ExpiresAt: createdAt.Add(model.InviteDefaultTTL),
	}
	if p.Role != nil {
		invite.Role = *p.Role
	}

	// Create the invite; storage reports a conflict when one already exists for this email, in
	// which case the existing invite is reinstated instead when its status allows it
	if errCreate := s.storage.CreateInvite(ctx, invite); errCreate != nil {
		var conflictErr errors.Conflict
		if !stderrors.As(errCreate, &conflictErr) {
			return nil, wrapError(ctx, errCreate)
		}

		// Uniqueness conflict: find the existing invite for this email that may be reinstated.
		// Storage keeps one invite per committee and email, so there is at most one candidate.
		existing, errList := s.storage.ListInvites(ctx, p.UID)
		if errList != nil {
			return nil, wrapError(ctx, errList)
		}
		now := time.Now().UTC()
		invitee := strings.TrimSpace(p.InviteeEmail) // the conflict key trims and lowercases the email, so match the same way
		var existingInvite *model.CommitteeInvite
		var rev uint64
		for _, listed := range existing {
			if !strings.EqualFold(strings.TrimSpace(listed.InviteeEmail), invitee) {
				continue
			}
			// Decide on the stored invite, not the listed copy, and write it back under the revision it was
			// read at, so an accept or a revoke that lands in between is not overwritten.
			current, currentRev, errGet := s.storage.GetInvite(ctx, listed.UID)
			if errGet != nil {
				return nil, wrapError(ctx, errGet)
			}
			reinstate, errCheck := s.canReinstateInvite(ctx, current, now)
			if errCheck != nil {
				return nil, wrapError(ctx, errCheck)
			}
			if reinstate {
				existingInvite, rev = current, currentRev
				break
			}
		}
		if existingInvite == nil {
			return nil, wrapError(ctx, errCreate)
		}

		// Reinstate the existing invite by setting it back to pending
		existingInvite.Status = "pending"
		existingInvite.CommitteeName = committeeBase.Name
		existingInvite.OrganizationRequired = orgRequired
		// Reinstating is effectively re-sending the invite: start a fresh expiry window from
		// now. If a new inviter resolved (non-nil), refresh it; otherwise keep the stored
		// attribution rather than overwriting valid data with nil (matches the pattern in
		// enrichInviteFromCommittee, which deliberately leaves fields unchanged on lookup failure).
		if inviter != nil {
			existingInvite.Inviter = inviter
		}
		existingInvite.ExpiresAt = time.Now().UTC().Add(model.InviteDefaultTTL)
		if p.Role != nil {
			existingInvite.Role = *p.Role
		}
		if p.Organization != nil {
			existingInvite.Organization = organizationPtrFromFields(inviteOrgID, inviteOrgName, inviteOrgWebsite)
		}
		if errUpdate := s.storage.UpdateInvite(ctx, existingInvite, rev); errUpdate != nil {
			return nil, wrapError(ctx, errUpdate)
		}

		s.publishInviteIndexerMessage(ctx, model.ActionUpdated, existingInvite, p.XSync)
		s.publishInviteAccessControlMessage(ctx, model.ActionUpdated, existingInvite, p.XSync, nil)
		s.dispatchInviteEmail(ctx, committeeBase, existingInvite)

		return s.convertInviteDomainToResponse(existingInvite), nil
	}

	s.publishInviteIndexerMessage(ctx, model.ActionCreated, invite, p.XSync)
	s.publishInviteAccessControlMessage(ctx, model.ActionCreated, invite, p.XSync, nil)
	s.dispatchInviteEmail(ctx, committeeBase, invite)

	return s.convertInviteDomainToResponse(invite), nil
}

// canReinstateInvite reports whether a new POST for an invite's email may reinstate the existing
// invite to pending instead of returning a conflict:
//   - revoked and declined invites;
//   - pending invites whose stored, non-zero expires_at has passed (a zero expires_at is a legacy
//     record and is never treated as expired);
//   - accepted invites whose member is no longer in the committee.
//
// Anything else, a pending invite that has not expired or an accepted invite whose member still
// exists, stays a conflict. The member check uses the same lookup as AcceptInvite, the members
// with the invitee's email, and fails closed: that lookup returns an error when any of them cannot
// be read, and the invite is then not reinstated, so a member who may still exist is never invited
// a second time. (Listing the committee's members would not do: the KV adapter skips a member it
// cannot read and returns no error.)
func (s *committeeServicesrvc) canReinstateInvite(ctx context.Context, invite *model.CommitteeInvite, now time.Time) (bool, error) {
	switch invite.Status {
	case "revoked", "declined":
		return true, nil
	case "pending":
		return !invite.ExpiresAt.IsZero() && now.After(invite.ExpiresAt), nil
	case "accepted":
		members, err := s.storage.ListMembersByEmail(ctx, invite.InviteeEmail)
		if err != nil {
			return false, err
		}
		for _, member := range members {
			if member != nil && strings.EqualFold(member.CommitteeUID, invite.CommitteeUID) {
				return false, nil
			}
		}
		return true, nil
	default:
		return false, nil
	}
}

// inviteDispatchTimeout is the total budget for a single invite dispatch (name
// lookup + send). The name-resolve sub-timeout below consumes a portion of this
// budget, leaving the remainder for the actual SendInvite call.
const inviteDispatchTimeout = 5 * time.Second

// inviteNameResolveTimeout is the slice of the dispatch budget reserved for the
// best-effort auth-service name lookup. Must be less than inviteDispatchTimeout.
const inviteNameResolveTimeout = 2 * time.Second

// resolveInviteeDisplayName looks up a combined display name for the invitee via the
// auth service when the invitee already has an LFID. Returns the display name and
// whether the invitee has a known LFID. Callers use hasAccount to select the
// appropriate invite email template.
//
// Return values:
//   - ("", false): invitee has no LFID, or any lookup step fails before the username
//     is established.
//   - ("", true): username found but the subsequent profile-metadata lookup failed;
//     the account exists, name is unknown.
//   - (name, true): username and display name both resolved successfully.
func (s *committeeServicesrvc) resolveInviteeDisplayName(ctx context.Context, email string) (displayName string, hasAccount bool) {
	if s.userReader == nil {
		return "", false
	}
	email = strings.ToLower(strings.TrimSpace(email))
	if email == "" {
		return "", false
	}
	username, err := s.userReader.UsernameByEmail(ctx, email)
	if err != nil {
		var notFound errors.NotFound
		if !stderrors.As(err, &notFound) {
			slog.WarnContext(ctx, "username lookup failed for invite recipient — sending without name",
				"email", redaction.RedactEmail(email), "error", err)
		}
		return "", false
	}
	if username == "" {
		return "", false
	}
	meta, err := s.userReader.UserMetadataByPrincipal(ctx, username)
	if err != nil {
		slog.WarnContext(ctx, "user metadata lookup failed for invite recipient — sending without name",
			"username", redaction.Redact(username), "error", err)
		return "", true
	}
	if meta == nil {
		return "", true
	}
	if n := strings.TrimSpace(meta.Name); n != "" {
		return n, true
	}
	return strings.TrimSpace(meta.GivenName + " " + meta.FamilyName), true
}

// resolveInviterUser resolves the authenticated principal into an inviter profile
// (name, username, email, avatar) so it can be persisted on the invite and surfaced
// in-app — letting the invitee see who invited them without depending on email delivery.
// Username is the principal (LFID); name and avatar come from the auth-service profile
// metadata; email from the principal's primary email. The two auth-service lookups run
// concurrently within inviteNameResolveTimeout. Returns nil only when there is no principal;
// when a principal is present but the user reader is unavailable, returns a username-only
// inviter. Individual lookup failures degrade to partial data (best-effort — this never fails
// invite creation).
func (s *committeeServicesrvc) resolveInviterUser(ctx context.Context) *model.CommitteeUser {
	principal, _ := ctx.Value(constants.PrincipalContextID).(string)
	principal = strings.TrimSpace(principal)
	if principal == "" {
		return nil
	}
	// With a principal but no user reader, profile/email enrichment is unavailable — still return
	// the username so attribution is preserved (the contract omits inviter only when there is no
	// principal, not when enrichment is unavailable).
	if s.userReader == nil {
		return &model.CommitteeUser{Username: principal}
	}

	var name, avatar, email string
	var wg sync.WaitGroup

	wg.Add(1)
	go func() {
		defer wg.Done()
		metaCtx, cancel := context.WithTimeout(ctx, inviteNameResolveTimeout)
		defer cancel()
		meta, err := s.userReader.UserMetadataByPrincipal(metaCtx, principal)
		if err != nil {
			slog.WarnContext(ctx, "failed to resolve inviter profile metadata — persisting inviter without name/avatar",
				"error", err, "principal", redaction.Redact(principal))
			return
		}
		if meta == nil {
			return
		}
		if n := strings.TrimSpace(meta.Name); n != "" {
			name = n
		} else if full := strings.TrimSpace(strings.TrimSpace(meta.GivenName) + " " + strings.TrimSpace(meta.FamilyName)); full != "" {
			name = full
		}
		avatar = strings.TrimSpace(meta.Picture)
	}()

	wg.Add(1)
	go func() {
		defer wg.Done()
		emailCtx, cancel := context.WithTimeout(ctx, inviteNameResolveTimeout)
		defer cancel()
		emails, err := s.userReader.EmailsByAuthToken(emailCtx, principal)
		if err != nil {
			slog.WarnContext(ctx, "failed to resolve inviter email — persisting inviter without email",
				"error", err, "principal", redaction.Redact(principal))
			return
		}
		if emails != nil {
			email = strings.TrimSpace(emails.PrimaryEmail)
		}
	}()

	wg.Wait()

	// Return the inviter even when only the username resolved — the username alone is
	// useful and lets the UI render an inviter attribution.
	return &model.CommitteeUser{
		Name:     name,
		Username: principal,
		Email:    email,
		Avatar:   avatar,
	}
}

// dispatchInviteEmail publishes a send-invite request to the invite service so the
// invitee receives an email. Best-effort: failures are logged and do not fail the
// caller, since the invite record has already been persisted.
func (s *committeeServicesrvc) dispatchInviteEmail(ctx context.Context, committee *model.CommitteeBase, invite *model.CommitteeInvite) {
	if s.inviteSender == nil {
		slog.DebugContext(ctx, "invite sender not configured — skipping invite dispatch",
			"committee_uid", committee.UID, "invite_uid", invite.UID)
		return
	}

	// Single budget for the whole dispatch: name lookup (sub-timeout) + SendInvite.
	// Both operations share the same parent context so the total cannot exceed
	// inviteDispatchTimeout even when both are slow.
	dispatchCtx, dispatchCancel := context.WithTimeout(ctx, inviteDispatchTimeout)
	defer dispatchCancel()

	// Resolve the invitee display name (drives the email greeting and which template is
	// used). The inviter was already resolved and persisted at invite-creation time, so it
	// is reused from the invite record here rather than looked up a second time.
	resolveCtx, resolveCancel := context.WithTimeout(dispatchCtx, inviteNameResolveTimeout)
	recipientName, recipientHasAccount := s.resolveInviteeDisplayName(resolveCtx, invite.InviteeEmail)
	resolveCancel()

	var emailInviter *inviteapi.Inviter
	if invite.Inviter != nil {
		emailInviter = &inviteapi.Inviter{
			Name:     invite.Inviter.Name,
			Username: invite.Inviter.Username,
			Email:    invite.Inviter.Email,
			Avatar:   invite.Inviter.Avatar,
		}
	}

	// Role on the invite record is the committee role applied after acceptance.
	// The Role field on SendInviteRequest is the invite-service permission grant
	// — its vocabulary is Manage/View/Member, not committee roles like "chair".
	// Match the parallel "add committee member" path in message_handler.go
	// sendMemberInvite and pass "Member".

	// Extract org fields before building claims — Organization is a pointer.
	var orgName, orgID, orgWebsite string
	if invite.Organization != nil {
		orgName = invite.Organization.Name
		orgID = invite.Organization.ID
		orgWebsite = invite.Organization.Website
	}

	_, err := s.inviteSender.SendInvite(dispatchCtx, inviteapi.SendInviteRequest{
		Recipient: &inviteapi.Recipient{
			Email: strings.TrimSpace(invite.InviteeEmail),
			Name:  recipientName,
		},
		Inviter: emailInviter,
		Resource: &inviteapi.Resource{
			UID:  committee.UID,
			Name: committee.Name,
			Type: "group",
		},
		Role:                "Member",
		RecipientHasAccount: recipientHasAccount,
		ReturnURL:           strings.TrimRight(s.lfxSelfServeBaseURL, "/") + "/project/groups/" + committee.UID,
		// Emit variable-length values only when they are within the invite-service's 1024-byte
		// per-claim limit. If a value would exceed the limit it is omitted (empty string) and
		// a warning is logged — relaying a truncated value downstream is worse than omitting it,
		// because the consumer treats non-empty claims as authoritative and would persist broken data.
		CustomClaims: map[string]string{
			"committee_invite_uid":  invite.UID,
			"organization_required": strconv.FormatBool(invite.OrganizationRequired),
			"committee_name":        safeClaimValue(ctx, invite.CommitteeName, "committee_name", invite.UID),
			"organization_name":     safeClaimValue(ctx, orgName, "organization_name", invite.UID),
			"organization_id":       safeClaimValue(ctx, orgID, "organization_id", invite.UID),
			"organization_website":  safeClaimValue(ctx, orgWebsite, "organization_website", invite.UID),
		},
	})
	if err != nil {
		slog.WarnContext(ctx, "failed to dispatch committee invite email",
			"error", err, "committee_uid", committee.UID, "invite_uid", invite.UID)
		return
	}
	slog.DebugContext(ctx, "dispatched committee invite email",
		"committee_uid", committee.UID, "invite_uid", invite.UID)
}

// safeClaimValue returns s when it is within the invite-service's 1024-byte per-claim limit.
// If s exceeds the limit it logs a warning and returns "" so the consumer falls back to
// its no-value behaviour rather than persisting a truncated (and therefore broken) string.
func safeClaimValue(ctx context.Context, s, claimKey, inviteUID string) string {
	const maxClaimValueBytes = 1024
	if len(s) <= maxClaimValueBytes {
		return s
	}
	slog.WarnContext(ctx, "claim value exceeds invite-service limit — omitting from JWT",
		"claim_key", claimKey, "invite_uid", inviteUID,
		"byte_length", len(s), "limit", maxClaimValueBytes)
	return ""
}

// RevokeInvite revokes a pending or declined invite
func (s *committeeServicesrvc) RevokeInvite(ctx context.Context, p *committeeservice.RevokeInvitePayload) error {
	slog.DebugContext(ctx, "committeeService.revoke-invite",
		"committee_uid", p.UID,
		"invite_uid", p.InviteUID,
	)

	invite, rev, err := s.storage.GetInvite(ctx, p.InviteUID)
	if err != nil {
		return wrapError(ctx, err)
	}

	if invite.CommitteeUID != p.UID {
		return wrapError(ctx, errors.NewNotFound("invite not found in this committee"))
	}

	if invite.Status == "accepted" || invite.Status == "revoked" {
		return wrapError(ctx, errors.NewConflict("invite has already been processed"))
	}

	invite.Status = "revoked"
	s.enrichInviteFromCommittee(ctx, invite, p.UID)
	if err := s.storage.UpdateInvite(ctx, invite, rev); err != nil {
		return wrapError(ctx, err)
	}

	s.publishInviteIndexerMessage(ctx, model.ActionUpdated, invite, false)
	s.publishInviteAccessControlMessage(ctx, model.ActionUpdated, invite, false, nil)

	return nil
}

// AcceptInvite accepts a pending or previously-declined invite and creates a committee member.
// Idempotent for already-accepted invites: returns the existing member when found, or 409 Conflict
// when the invite is accepted but no matching member record exists (data inconsistency).
func (s *committeeServicesrvc) AcceptInvite(ctx context.Context, p *committeeservice.AcceptInvitePayload) (*committeeservice.CommitteeMemberFullWithReadonlyAttributes, error) {
	slog.DebugContext(ctx, "committeeService.accept-invite",
		"committee_uid", p.UID,
		"invite_uid", p.InviteUID,
	)

	invite, rev, err := s.storage.GetInvite(ctx, p.InviteUID)
	if err != nil {
		return nil, wrapError(ctx, err)
	}

	if invite.CommitteeUID != p.UID {
		return nil, wrapError(ctx, errors.NewNotFound("invite not found in this committee"))
	}

	// Enforce invite ownership: only the invitee can accept their own invite
	email, err := s.resolveCallerEmail(ctx)
	if err != nil {
		return nil, wrapError(ctx, err)
	}
	if !strings.EqualFold(email, invite.InviteeEmail) {
		return nil, wrapError(ctx, errors.NewForbidden("you are not the invitee for this invite"))
	}

	if invite.Status == "revoked" {
		return nil, wrapError(ctx, errors.NewConflict("invite has already been processed"))
	}

	if invite.Status == "accepted" {
		// Idempotent: the invite is already accepted (e.g. caller retrying a prior successful HTTP acceptance).
		// Find and return the existing member so the caller can treat this as a success.
		members, listErr := s.storage.ListMembersByEmail(ctx, invite.InviteeEmail)
		if listErr != nil {
			return nil, wrapError(ctx, listErr)
		}
		for _, m := range members {
			if m != nil && strings.EqualFold(m.CommitteeUID, p.UID) {
				return s.convertMemberDomainToFullResponse(m), nil
			}
		}
		// Invite is accepted but no matching member record found — data inconsistency.
		return nil, wrapError(ctx, errors.NewConflict("invite has already been processed"))
	}

	// Reject expired invites so in-app acceptance stays consistent with the email link, whose token
	// shares the same TTL and is already dead by this point. Only pending/declined invites reach here
	// (revoked/accepted are handled above, so an already-accepted member is still returned
	// idempotently regardless of expiry). Legacy records with a zero ExpiresAt are unaffected.
	if !invite.ExpiresAt.IsZero() && time.Now().UTC().After(invite.ExpiresAt) {
		return nil, wrapError(ctx, errors.NewConflict("invite has expired"))
	}

	// Create the committee member first — if this fails the invite remains pending/declined
	// and the invitee can retry without being stuck in an inconsistent state.
	// PrincipalContextID is the invitee's LFX username (Heimdall principal claim).
	var acceptOrgID, acceptOrgName, acceptOrgWebsite *string
	if p.Body != nil && p.Body.Organization != nil {
		acceptOrgID = p.Body.Organization.ID
		acceptOrgName = p.Body.Organization.Name
		acceptOrgWebsite = p.Body.Organization.Website
	}
	memberOrganization := acceptInviteOrganization(invite, acceptOrgID, acceptOrgName, acceptOrgWebsite)

	member := &model.CommitteeMember{
		CommitteeMemberBase: model.CommitteeMemberBase{
			CommitteeUID: invite.CommitteeUID,
			Email:        invite.InviteeEmail,
			Role:         model.CommitteeMemberRole{Name: invite.Role},
			Status:       "Active",
			Organization: memberOrganization,
		},
	}
	s.enrichMember(ctx, member)

	// sync=false: member_put is always asynchronous FGA publish now (LFXV2-2856), so an access
	// check immediately after this returns may still 403 until fga-sync converges. This is a
	// deliberate revert of PR #163's sync=true workaround, not a regression of LFXV2-2645 — the
	// eventual-consistency window is mitigated by client-side polling in Self Serve (LFXV2-2890),
	// which must ship before this change.
	response, err := s.committeeWriterOrchestrator.CreateMember(ctx, member, false, false)
	if err != nil {
		return nil, wrapError(ctx, err)
	}

	// Member created successfully — now mark the invite accepted.
	invite.Status = "accepted"
	s.enrichInviteFromCommittee(ctx, invite, p.UID)
	if err := s.storage.UpdateInvite(ctx, invite, rev); err != nil {
		return nil, wrapError(ctx, err)
	}

	s.publishInviteIndexerMessage(ctx, model.ActionUpdated, invite, false)
	// Re-publish the access control message on accept: the invitee may now have an LFID
	// account (e.g. they registered via the LFID invite flow), so this resolves and writes
	// the invitee tuple if it wasn't written at invite creation time. The member addition's
	// confirmed identity result is reused for the invitee email.
	s.publishInviteAccessControlMessage(ctx, model.ActionUpdated, invite, false, member.IdentityLookup)

	return s.convertMemberDomainToFullResponse(response), nil
}

// DeclineInvite declines a pending invite
func (s *committeeServicesrvc) DeclineInvite(ctx context.Context, p *committeeservice.DeclineInvitePayload) (*committeeservice.CommitteeInviteWithReadonlyAttributes, error) {
	slog.DebugContext(ctx, "committeeService.decline-invite",
		"committee_uid", p.UID,
		"invite_uid", p.InviteUID,
	)

	invite, rev, err := s.storage.GetInvite(ctx, p.InviteUID)
	if err != nil {
		return nil, wrapError(ctx, err)
	}

	if invite.CommitteeUID != p.UID {
		return nil, wrapError(ctx, errors.NewNotFound("invite not found in this committee"))
	}

	// Enforce invite ownership: only the invitee can decline their own invite
	email, err := s.resolveCallerEmail(ctx)
	if err != nil {
		return nil, wrapError(ctx, err)
	}
	if !strings.EqualFold(email, invite.InviteeEmail) {
		return nil, wrapError(ctx, errors.NewForbidden("you are not the invitee for this invite"))
	}

	if invite.Status != "pending" {
		return nil, wrapError(ctx, errors.NewConflict("invite has already been processed"))
	}

	invite.Status = "declined"
	s.enrichInviteFromCommittee(ctx, invite, p.UID)
	if err := s.storage.UpdateInvite(ctx, invite, rev); err != nil {
		return nil, wrapError(ctx, err)
	}

	s.publishInviteIndexerMessage(ctx, model.ActionUpdated, invite, false)
	s.publishInviteAccessControlMessage(ctx, model.ActionUpdated, invite, false, nil)

	return s.convertInviteDomainToResponse(invite), nil
}

// GetApplication retrieves a single application by UID
func (s *committeeServicesrvc) GetApplication(ctx context.Context, p *committeeservice.GetApplicationPayload) (*committeeservice.CommitteeApplicationWithReadonlyAttributes, error) {
	slog.DebugContext(ctx, "committeeService.get-application",
		"committee_uid", p.UID,
		"application_uid", p.ApplicationUID,
	)

	application, _, err := s.storage.GetApplication(ctx, p.ApplicationUID)
	if err != nil {
		return nil, wrapError(ctx, err)
	}

	if application.CommitteeUID != p.UID {
		return nil, wrapError(ctx, errors.NewNotFound("application not found in this committee"))
	}

	return s.convertApplicationDomainToResponse(application), nil
}

// SubmitApplication submits an application to join a committee
func (s *committeeServicesrvc) SubmitApplication(ctx context.Context, p *committeeservice.SubmitApplicationPayload) (*committeeservice.CommitteeApplicationWithReadonlyAttributes, error) {
	slog.DebugContext(ctx, "committeeService.submit-application",
		"committee_uid", p.UID,
	)

	// Verify committee exists and get base to check join_mode
	base, _, err := s.storage.GetBase(ctx, p.UID)
	if err != nil {
		return nil, wrapError(ctx, err)
	}

	if base.JoinMode != "application" {
		return nil, wrapError(ctx, errors.NewForbidden("committee does not accept applications"))
	}

	// Resolve the applicant's email via the auth-service NATS lookup.
	email, err := s.resolveCallerEmail(ctx)
	if err != nil {
		return nil, wrapError(ctx, err)
	}

	// Resolve the canonical LFID username from the resolved email — best-effort.
	// Using UsernameByEmail (rather than the raw PrincipalContextID) avoids storing
	// a JWT sub when the principal is not yet an LFID (e.g. new-user fallback path).
	// Left empty when the applicant has no LFID yet or the user-reader is unavailable.
	var applicantUsername string
	if s.userReader != nil {
		if u, uErr := s.userReader.UsernameByEmail(ctx, email); uErr == nil {
			applicantUsername = u
		}
	}

	slog.DebugContext(ctx, "committeeService.submit-application: resolved applicant",
		"committee_uid", p.UID,
		"applicant_email_redacted", redaction.RedactEmail(email),
		"applicant_username_redacted", redaction.Redact(applicantUsername),
	)

	application := &model.CommitteeApplication{
		UID:               uuid.New().String(),
		CommitteeUID:      p.UID,
		ApplicantEmail:    email,
		ApplicantUsername: applicantUsername,
		Status:            "pending",
		CreatedAt:         time.Now().UTC(),
	}
	if p.Message != nil {
		application.Message = *p.Message
	}
	if p.Organization != nil {
		application.Organization = organizationPtrFromFields(p.Organization.ID, p.Organization.Name, p.Organization.Website)
	}

	// Create the application; storage reports a conflict when one already exists for this
	// applicant, in which case a rejected or withdrawn application is reinstated instead
	if errCreate := s.storage.CreateApplication(ctx, application); errCreate != nil {
		var conflictErr errors.Conflict
		if !stderrors.As(errCreate, &conflictErr) {
			return nil, wrapError(ctx, errCreate)
		}

		// Uniqueness conflict: look for a rejected or withdrawn application to reinstate
		existing, errList := s.storage.ListApplications(ctx, p.UID)
		if errList != nil {
			return nil, wrapError(ctx, errList)
		}
		var closedApp *model.CommitteeApplication
		for _, app := range existing {
			if strings.EqualFold(strings.TrimSpace(app.ApplicantEmail), strings.TrimSpace(email)) && (app.Status == "rejected" || app.Status == "withdrawn") {
				closedApp = app
				break
			}
		}
		if closedApp == nil {
			return nil, wrapError(ctx, errCreate)
		}

		// Reinstate the application by setting it back to pending.
		// Use the fresh record from GetApplication as the write base to avoid
		// overwriting concurrent status/notes changes with the stale list snapshot.
		current, rev, errGet := s.storage.GetApplication(ctx, closedApp.UID)
		if errGet != nil {
			return nil, wrapError(ctx, errGet)
		}
		if current.Status != "rejected" && current.Status != "withdrawn" {
			return nil, wrapError(ctx, errCreate)
		}
		current.Status = "pending"
		current.ReviewerNotes = ""
		if applicantUsername != "" {
			current.ApplicantUsername = applicantUsername
		}
		if p.Message != nil {
			current.Message = *p.Message
		}
		if p.Organization != nil {
			current.Organization = organizationPtrFromFields(p.Organization.ID, p.Organization.Name, p.Organization.Website)
		}
		if errUpdate := s.storage.UpdateApplication(ctx, current, rev); errUpdate != nil {
			return nil, wrapError(ctx, errUpdate)
		}

		s.publishApplicationIndexerMessage(ctx, model.ActionUpdated, current, p.XSync)
		s.publishApplicationAccessControlMessage(ctx, current, nil)
		if p.Notify {
			s.publishApplicationEvent(ctx, model.ActionCreated, current)
		}

		return s.convertApplicationDomainToResponse(current), nil
	}

	s.publishApplicationIndexerMessage(ctx, model.ActionCreated, application, p.XSync)
	s.publishApplicationAccessControlMessage(ctx, application, nil)
	if p.Notify {
		s.publishApplicationEvent(ctx, model.ActionCreated, application)
	}

	return s.convertApplicationDomainToResponse(application), nil
}

// ApproveApplication approves a pending application and creates a committee member
func (s *committeeServicesrvc) ApproveApplication(ctx context.Context, p *committeeservice.ApproveApplicationPayload) (*committeeservice.CommitteeMemberFullWithReadonlyAttributes, error) {
	slog.DebugContext(ctx, "committeeService.approve-application",
		"committee_uid", p.UID,
		"application_uid", p.ApplicationUID,
	)

	application, rev, err := s.storage.GetApplication(ctx, p.ApplicationUID)
	if err != nil {
		return nil, wrapError(ctx, err)
	}

	if application.CommitteeUID != p.UID {
		return nil, wrapError(ctx, errors.NewNotFound("application not found in this committee"))
	}

	if application.Status != "pending" {
		return nil, wrapError(ctx, errors.NewConflict("application has already been processed"))
	}

	// Create the committee member first — if this fails the application remains pending
	// and the reviewer can retry without being stuck in an inconsistent state.
	member := &model.CommitteeMember{
		CommitteeMemberBase: model.CommitteeMemberBase{
			CommitteeUID: application.CommitteeUID,
			Email:        application.ApplicantEmail,
			Status:       "Active",
		},
	}
	// Seed org from the stored application when present. The applicant confirmed their
	// organization at submission time, so we trust that value over profile metadata
	// enrichment (which only fills Name, not ID/website required for org-gated committees).
	if application.Organization != nil {
		member.Organization = *application.Organization
	}

	// Resolve username and profile fields from the applicant's email.
	s.enrichMember(ctx, member)
	s.enrichMemberOrganization(ctx, member)

	// When the caller opts in to the application-accepted email (notify: true)
	// and the applicant has a resolved LFID, suppress the generic member-added
	// role notification — the accepted email already covers the approval.
	// Email-only applicants (no LFID) are excluded from this suppression so the
	// invite-service path still fires for them.
	if p.Notify && member.Username != "" {
		member.SkipNotification = true
	}

	response, err := s.committeeWriterOrchestrator.CreateMember(ctx, member, false, false)
	if err != nil {
		return nil, wrapError(ctx, err)
	}

	// Member created successfully — now mark the application approved.
	application.Status = "approved"
	if p.ReviewerNotes != nil {
		application.ReviewerNotes = *p.ReviewerNotes
	}

	if err := s.storage.UpdateApplication(ctx, application, rev); err != nil {
		// Remove the member this approval created only when its write provably did not land
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		current, _, errGet := s.storage.GetApplication(cleanupCtx, application.UID)
		if errGet != nil {
			slog.ErrorContext(ctx, "approval status write and re-read failed; created member kept for manual reconciliation",
				"error", errGet,
				"committee_uid", application.CommitteeUID,
				"application_uid", application.UID,
				"member_uid", response.UID,
			)
			return nil, wrapError(ctx, err)
		}
		if current.Status == "approved" {
			return nil, wrapError(ctx, err)
		}
		// A pending re-read proves nothing unless the store rejected the write on its revision
		var revisionConflict errors.Conflict
		if current.Status == "pending" && !stderrors.As(err, &revisionConflict) {
			slog.ErrorContext(ctx, "approval status write outcome unknown; created member kept for manual reconciliation",
				"error", err,
				"committee_uid", application.CommitteeUID,
				"application_uid", application.UID,
				"member_uid", response.UID,
			)
			return nil, wrapError(ctx, err)
		}
		if errRemove := s.removeApprovedMember(cleanupCtx, application.CommitteeUID, response.UID); errRemove != nil {
			return nil, wrapError(ctx, errors.NewUnexpected("approval failed and removing the created member also failed; manual recovery required", err, errRemove))
		}
		if current.Status != "pending" {
			return nil, wrapError(ctx, errors.NewConflict("application has already been processed"))
		}
		return nil, wrapError(ctx, err)
	}

	s.publishApplicationIndexerMessage(ctx, model.ActionUpdated, application, false)
	// Reuse the member addition's confirmed identity result for the applicant email.
	s.publishApplicationAccessControlMessage(ctx, application, member.IdentityLookup)
	if p.Notify {
		s.publishApplicationEvent(ctx, model.ActionUpdated, application)
	}

	return s.convertMemberDomainToFullResponse(response), nil
}

// removeApprovedMember deletes the member an approval created when its status write did not land.
func (s *committeeServicesrvc) removeApprovedMember(ctx context.Context, committeeUID, memberUID string) error {
	rev, err := s.storage.GetMemberRevision(ctx, memberUID)
	if err == nil {
		err = s.committeeWriterOrchestrator.DeleteMember(ctx, committeeUID, memberUID, rev, false, true)
	}
	if err != nil {
		slog.ErrorContext(ctx, "failed to remove member created by an approval whose status write did not land",
			"error", err,
			"committee_uid", committeeUID,
			"member_uid", memberUID,
		)
	}
	return err
}

// RejectApplication rejects a pending application
func (s *committeeServicesrvc) RejectApplication(ctx context.Context, p *committeeservice.RejectApplicationPayload) (*committeeservice.CommitteeApplicationWithReadonlyAttributes, error) {
	slog.DebugContext(ctx, "committeeService.reject-application",
		"committee_uid", p.UID,
		"application_uid", p.ApplicationUID,
	)

	application, rev, err := s.storage.GetApplication(ctx, p.ApplicationUID)
	if err != nil {
		return nil, wrapError(ctx, err)
	}

	if application.CommitteeUID != p.UID {
		return nil, wrapError(ctx, errors.NewNotFound("application not found in this committee"))
	}

	if application.Status != "pending" {
		return nil, wrapError(ctx, errors.NewConflict("application has already been processed"))
	}

	application.Status = "rejected"
	if p.ReviewerNotes != nil {
		application.ReviewerNotes = *p.ReviewerNotes
	}

	if err := s.storage.UpdateApplication(ctx, application, rev); err != nil {
		return nil, wrapError(ctx, err)
	}

	s.publishApplicationIndexerMessage(ctx, model.ActionUpdated, application, false)
	s.publishApplicationAccessControlMessage(ctx, application, nil)
	if p.Notify {
		s.publishApplicationEvent(ctx, model.ActionUpdated, application)
	}

	return s.convertApplicationDomainToResponse(application), nil
}

// WithdrawApplication lets the applicant withdraw their own pending application
func (s *committeeServicesrvc) WithdrawApplication(ctx context.Context, p *committeeservice.WithdrawApplicationPayload) (*committeeservice.CommitteeApplicationWithReadonlyAttributes, error) {
	slog.DebugContext(ctx, "committeeService.withdraw-application",
		"committee_uid", p.UID,
		"application_uid", p.ApplicationUID,
	)

	application, rev, err := s.storage.GetApplication(ctx, p.ApplicationUID)
	if err != nil {
		return nil, wrapError(ctx, err)
	}

	if application.CommitteeUID != p.UID {
		return nil, wrapError(ctx, errors.NewNotFound("application not found in this committee"))
	}

	// Enforce application ownership: only the applicant can withdraw their own application
	email, err := s.resolveCallerEmail(ctx)
	if err != nil {
		return nil, wrapError(ctx, err)
	}
	if !strings.EqualFold(strings.TrimSpace(email), strings.TrimSpace(application.ApplicantEmail)) {
		return nil, wrapError(ctx, errors.NewForbidden("you are not the applicant for this application"))
	}

	if application.Status != "pending" {
		return nil, wrapError(ctx, errors.NewConflict("application has already been processed"))
	}

	application.Status = "withdrawn"
	if err := s.storage.UpdateApplication(ctx, application, rev); err != nil {
		return nil, wrapError(ctx, err)
	}

	s.publishApplicationIndexerMessage(ctx, model.ActionUpdated, application, false)
	s.publishApplicationAccessControlMessage(ctx, application, nil)

	return s.convertApplicationDomainToResponse(application), nil
}

// JoinCommittee allows self-join when join_mode is "open"
func (s *committeeServicesrvc) JoinCommittee(ctx context.Context, p *committeeservice.JoinCommitteePayload) (*committeeservice.CommitteeMemberFullWithReadonlyAttributes, error) {
	slog.DebugContext(ctx, "committeeService.join-committee", "committee_uid", p.UID)

	// Verify committee exists and get base to check join_mode
	base, _, err := s.storage.GetBase(ctx, p.UID)
	if err != nil {
		return nil, wrapError(ctx, err)
	}

	if base.JoinMode != "open" {
		return nil, wrapError(ctx, errors.NewForbidden("committee join_mode is not open"))
	}

	// PrincipalContextID is the caller's LFX username (Heimdall principal claim).
	// Coordinated with the LFXV2-1964 migration so FGA tuple subjects match authorization checks.
	username, _ := ctx.Value(constants.PrincipalContextID).(string)
	if username == "" {
		return nil, wrapError(ctx, errors.NewValidation("unable to determine user username from identity"))
	}

	// Resolve the user's email via the auth-service NATS lookup.
	email, err := s.resolveCallerEmail(ctx)
	if err != nil {
		return nil, wrapError(ctx, err)
	}

	// Create member via the existing orchestrator. An optional request body may carry
	// the caller's organization (required by voting / business-email committees);
	// when absent, enrichMemberOrganization remains the last-resort fallback.
	var joinOrgID, joinOrgName, joinOrgWebsite *string
	if p.Body != nil && p.Body.Organization != nil {
		joinOrgID = p.Body.Organization.ID
		joinOrgName = p.Body.Organization.Name
		joinOrgWebsite = p.Body.Organization.Website
	}
	member := &model.CommitteeMember{
		CommitteeMemberBase: model.CommitteeMemberBase{
			CommitteeUID: p.UID,
			Email:        email,
			Status:       "Active",
			Organization: organizationFromOptionalFields(joinOrgID, joinOrgName, joinOrgWebsite),
		},
	}
	s.enrichMember(ctx, member)
	s.enrichMemberOrganization(ctx, member)

	response, err := s.committeeWriterOrchestrator.CreateMember(ctx, member, p.XSync, false)
	if err != nil {
		return nil, wrapError(ctx, err)
	}

	return s.convertMemberDomainToFullResponse(response), nil
}

// LeaveCommittee allows a member to leave a committee
func (s *committeeServicesrvc) LeaveCommittee(ctx context.Context, p *committeeservice.LeaveCommitteePayload) error {
	slog.DebugContext(ctx, "committeeService.leave-committee", "committee_uid", p.UID)

	// Resolve the user's email via the auth-service NATS lookup.
	email, err := s.resolveCallerEmail(ctx)
	if err != nil {
		return wrapError(ctx, err)
	}

	// Find the member by listing all members and matching email
	members, err := s.storage.ListMembersByCommittee(ctx, p.UID)
	if err != nil {
		return wrapError(ctx, err)
	}

	var memberToRemove *model.CommitteeMember
	for _, m := range members {
		if strings.EqualFold(m.Email, email) {
			memberToRemove = m
			break
		}
	}

	if memberToRemove == nil {
		return wrapError(ctx, errors.NewNotFound("you are not a member of this committee"))
	}

	// Get revision for optimistic locking
	rev, err := s.storage.GetMemberRevision(ctx, memberToRemove.UID)
	if err != nil {
		return wrapError(ctx, err)
	}

	// Use orchestrator (not direct storage) to ensure event publishing and cleanup
	if err := s.committeeWriterOrchestrator.DeleteMember(ctx, p.UID, memberToRemove.UID, rev, p.XSync, false); err != nil {
		return wrapError(ctx, err)
	}

	return nil
}

// Check if the service is able to take inbound requests.
func (s *committeeServicesrvc) Readyz(ctx context.Context) (res []byte, err error) {
	// Check NATS readiness
	if err := s.storage.IsReady(ctx); err != nil {
		slog.ErrorContext(ctx, "service not ready", "error", err)
		return nil, wrapError(ctx, err) // maps the domain error to the 503 the probes expect
	}

	// Check the opt-in dependencies (PostgreSQL when POSTGRES_READINESS_CHECK=true)
	for _, checker := range s.extraReadiness {
		if err := checker.IsReady(ctx); err != nil {
			slog.ErrorContext(ctx, "service not ready", "error", err)
			return nil, wrapError(ctx, errors.NewServiceUnavailable("a dependency is not ready"))
		}
	}

	return []byte("OK\n"), nil
}

// Check if the service is alive.
func (s *committeeServicesrvc) Livez(ctx context.Context) (res []byte, err error) {
	// This always returns as long as the service is still running. As this
	// endpoint is expected to be used as a Kubernetes liveness check, this
	// service must likewise self-detect non-recoverable errors and
	// self-terminate.
	return []byte("OK\n"), nil
}

// resolveCallerEmail looks up the primary email for the authenticated caller by sending
// their principal (LFID username or JWT sub) to auth-service via NATS
// (lfx.auth-service.user_emails.read).
func (s *committeeServicesrvc) resolveCallerEmail(ctx context.Context) (string, error) {
	if s.userReader == nil {
		return "", errors.NewServiceUnavailable("user reader is not configured")
	}

	principal, _ := ctx.Value(constants.PrincipalContextID).(string)
	principal = strings.TrimSpace(principal)
	if principal == "" {
		return "", errors.NewValidation("unable to determine user identity from token")
	}

	userEmails, err := s.userReader.EmailsByAuthToken(ctx, principal)
	if err != nil {
		// New LFID users are not yet propagated to auth-service immediately after registration.
		// Fall back to the email claim from the Heimdall JWT (populated by Authelia's
		// oidc_contextualizer) so the invite can be accepted without waiting for propagation.
		var notFoundErr errors.NotFound
		if stderrors.As(err, &notFoundErr) {
			if ctxEmail, _ := ctx.Value(constants.EmailContextID).(string); ctxEmail != "" {
				slog.InfoContext(ctx, "resolveCallerEmail: auth-service user not found, using JWT email claim as fallback",
					"principal", redaction.Redact(principal),
				)
				return ctxEmail, nil
			}
		}
		return "", err
	}

	if userEmails.PrimaryEmail == "" {
		return "", errors.NewValidation("no primary email found for user")
	}

	return userEmails.PrimaryEmail, nil
}

// enrichInviteFromCommittee populates invite fields derived from the committee.
// It sets CommitteeName when missing and refreshes OrganizationRequired from the
// committee's current settings (voting enabled or business email required).
// Best-effort: a GetBase failure leaves the invite fully unchanged. A GetSettings
// failure leaves OrganizationRequired unchanged (CommitteeName may already have
// been backfilled). All errors are logged.
func (s *committeeServicesrvc) enrichInviteFromCommittee(ctx context.Context, invite *model.CommitteeInvite, committeeUID string) {
	cb, _, err := s.storage.GetBase(ctx, committeeUID)
	if err != nil {
		slog.WarnContext(ctx, "enrichInviteFromCommittee: failed to get committee base",
			"committee_uid", committeeUID, "error", err)
		return
	}
	if invite.CommitteeName == "" {
		invite.CommitteeName = cb.Name
	}
	settings, _, settingsErr := s.storage.GetSettings(ctx, committeeUID)
	if settingsErr != nil {
		// Leave OrganizationRequired unchanged on a transient settings failure rather than
		// clobbering a correctly-stored value with one derived from nil settings.
		slog.WarnContext(ctx, "enrichInviteFromCommittee: failed to get committee settings",
			"committee_uid", committeeUID, "error", settingsErr)
		return
	}
	invite.OrganizationRequired = cb.EnableVoting || settings.BusinessEmailRequired
}

// publishInviteIndexerMessage publishes an indexer message for invite operations.
// Publishing is best-effort: failures are logged but do not fail the request.
// IndexingConfig is required because the indexer is data-agnostic; publishers supply all indexing metadata.
func (s *committeeServicesrvc) publishInviteIndexerMessage(ctx context.Context, action model.MessageAction, invite *model.CommitteeInvite, sync bool) {
	tags := invite.Tags()
	indexingConfig := &indexerTypes.IndexingConfig{
		ObjectID:             invite.UID,
		AccessCheckObject:    fmt.Sprintf("committee_invite:%s", invite.UID),
		AccessCheckRelation:  "viewer",
		HistoryCheckObject:   fmt.Sprintf("committee:%s", invite.CommitteeUID),
		HistoryCheckRelation: "auditor",
		ParentRefs:           []string{fmt.Sprintf("committee:%s", invite.CommitteeUID)},
		SortName:             invite.InviteeEmail,
		NameAndAliases:       []string{invite.InviteeEmail},
		Fulltext:             invite.InviteeEmail,
		Tags:                 tags,
	}

	var data any
	if action == model.ActionDeleted {
		data = invite.UID
	} else {
		public := false
		indexingConfig.Public = &public
		data = invite
	}

	indexerMessage := model.CommitteeIndexerMessage{
		Action:         action,
		Tags:           tags,
		IndexingConfig: indexingConfig,
	}

	built, err := indexerMessage.Build(ctx, data)
	if err != nil {
		slog.WarnContext(ctx, "failed to build invite indexer message",
			"error", err,
			"action", string(action),
			"invite_uid", invite.UID,
		)
		return
	}

	if pubErr := s.publisher.Indexer(ctx, constants.IndexCommitteeInviteSubject, built, sync); pubErr != nil {
		slog.WarnContext(ctx, "failed to publish invite indexer message",
			"error", pubErr,
			"action", string(action),
			"invite_uid", invite.UID,
		)
	}
}

// publishInviteAccessControlMessage publishes an FGA access control message for a committee invite.
// For create/update it writes update_access tuples so that:
//   - the parent committee relation is set (enables auditor from committee visibility), and
//   - the invitee relation is set when the email resolves to an LFID username.
//
// For delete it writes a delete_access message to clean up all tuples for the invite object.
// Publishing is best-effort: failures are logged but do not fail the request.
func (s *committeeServicesrvc) publishInviteAccessControlMessage(ctx context.Context, action model.MessageAction, invite *model.CommitteeInvite, _ bool, identity *model.IdentityLookup) {
	var msg fgatypes.GenericFGAMessage

	if action == model.ActionDeleted {
		msg = fgatypes.GenericFGAMessage{
			ObjectType: "committee_invite",
			Operation:  "delete_access",
			Data:       fgatypes.GenericDeleteData{UID: invite.UID},
		}
	} else {
		data := fgatypes.GenericAccessData{
			UID: invite.UID,
			// References the parent committee so that auditor from committee resolves.
			References: map[string][]string{
				constants.RelationCommittee: {invite.CommitteeUID},
			},
		}

		// Resolve the invitee email to an LFID username and, if found, include the
		// invitee relation tuple. Mirrors the committee member path: unresolved emails
		// (no LFID account yet) skip the tuple; it will be written on invite acceptance.
		if s.userReader != nil {
			if username, err := s.accessTupleUsername(ctx, invite.InviteeEmail, identity); err == nil && username != "" {
				data.Relations = map[string][]string{
					constants.RelationInvitee: {username},
				}
			} else if err != nil {
				slog.DebugContext(ctx, "invite access control: username lookup failed, invitee tuple skipped",
					"error", err,
					"invite_uid", invite.UID,
					"email", redaction.RedactEmail(invite.InviteeEmail),
				)
			}
		}

		// ExcludeRelations prevents fga-sync from deleting a previously-written invitee
		// tuple when we have no resolved username (e.g. transient user-service outage or
		// unregistered email). Mirrors the committee member ExcludeRelations pattern.
		if data.Relations == nil {
			data.ExcludeRelations = []string{constants.RelationInvitee}
		}

		msg = fgatypes.GenericFGAMessage{
			ObjectType: "committee_invite",
			Operation:  "update_access",
			Data:       data,
		}
	}

	var pubErr error
	if action == model.ActionDeleted {
		pubErr = s.publisher.DeleteAccess(ctx, msg)
	} else {
		pubErr = s.publisher.UpdateAccess(ctx, msg)
	}

	if pubErr != nil {
		slog.WarnContext(ctx, "failed to publish invite access control message",
			"error", pubErr,
			"action", string(action),
			"invite_uid", invite.UID,
		)
	}
}

// accessTupleUsername resolves an email to an LFID username for an access tuple. A confirmed
// identity result from this request's member addition is reused when it was made for the same
// email (absent resolves to no username); otherwise auth-service is asked as before.
func (s *committeeServicesrvc) accessTupleUsername(ctx context.Context, email string, identity *model.IdentityLookup) (string, error) {
	if identity.ResolvedFor(email) {
		return identity.Username, nil
	}
	return s.userReader.UsernameByEmail(ctx, email)
}

// publishApplicationAccessControlMessage publishes an FGA access control message for a committee
// application. For create/update it writes update_access tuples so that:
//   - the parent committee relation is set (enables auditor from committee visibility), and
//   - the applicant relation is set when the email resolves to an LFID username.
//
// Publishing is best-effort: failures are logged but do not fail the request.
func (s *committeeServicesrvc) publishApplicationAccessControlMessage(ctx context.Context, application *model.CommitteeApplication, identity *model.IdentityLookup) {
	data := fgatypes.GenericAccessData{
		UID: application.UID,
		// References the parent committee so that auditor from committee resolves.
		References: map[string][]string{
			constants.RelationCommittee: {application.CommitteeUID},
		},
	}

	// Resolve the applicant email to an LFID username and, if found, include the
	// applicant relation tuple. Mirrors the invite pattern: unresolved emails
	// (no LFID account yet) skip the tuple; it will be written on next reindex.
	if s.userReader != nil {
		if username, err := s.accessTupleUsername(ctx, application.ApplicantEmail, identity); err == nil && username != "" {
			data.Relations = map[string][]string{
				constants.RelationApplicant: {username},
			}
		} else if err != nil {
			slog.DebugContext(ctx, "application access control: username lookup failed, applicant tuple skipped",
				"error", err,
				"application_uid", application.UID,
				"email", redaction.RedactEmail(application.ApplicantEmail),
			)
		}
	}

	// ExcludeRelations prevents fga-sync from deleting a previously-written applicant
	// tuple when we have no resolved username (e.g. transient user-service outage).
	// Mirrors the committee member and invite ExcludeRelations pattern.
	if data.Relations == nil {
		data.ExcludeRelations = []string{constants.RelationApplicant}
	}

	msg := fgatypes.GenericFGAMessage{
		ObjectType: "committee_application",
		Operation:  "update_access",
		Data:       data,
	}

	if err := s.publisher.UpdateAccess(ctx, msg); err != nil {
		slog.WarnContext(ctx, "failed to publish application access control message",
			"error", err,
			"application_uid", application.UID,
		)
	}
}

// publishApplicationIndexerMessage publishes an indexer message for application operations.
// Publishing is best-effort: failures are logged but do not fail the request.
// IndexingConfig is sourced from application.IndexingConfig() so that both this function
// and the CLI reindex command share a single definition of the indexer payload.
func (s *committeeServicesrvc) publishApplicationIndexerMessage(ctx context.Context, action model.MessageAction, application *model.CommitteeApplication, sync bool) {
	var data any
	var indexingConfig *indexerTypes.IndexingConfig
	if action == model.ActionDeleted {
		// Delete messages carry only the UID; no IndexingConfig is needed.
		data = application.UID
	} else {
		data = application
		indexingConfig = application.IndexingConfig()
	}

	indexerMessage := model.CommitteeIndexerMessage{
		Action:         action,
		Tags:           application.Tags(),
		IndexingConfig: indexingConfig,
	}

	built, err := indexerMessage.Build(ctx, data)
	if err != nil {
		slog.WarnContext(ctx, "failed to build application indexer message",
			"error", err,
			"action", string(action),
			"application_uid", application.UID,
		)
		return
	}

	if pubErr := s.publisher.Indexer(ctx, constants.IndexCommitteeApplicationSubject, built, sync); pubErr != nil {
		slog.WarnContext(ctx, "failed to publish application indexer message",
			"error", pubErr,
			"action", string(action),
			"application_uid", application.UID,
		)
	}
}

// publishApplicationEvent publishes a domain event for application state changes so that
// downstream notification handlers can react to them. Best-effort: failures are logged but
// do not fail the HTTP request.
func (s *committeeServicesrvc) publishApplicationEvent(ctx context.Context, action model.MessageAction, application *model.CommitteeApplication) {
	event := model.CommitteeEvent{}
	built, err := event.Build(ctx, model.ResourceCommitteeApplication, action, application)
	if err != nil {
		slog.WarnContext(ctx, "failed to build application event",
			"error", err,
			"action", string(action),
			"application_uid", application.UID,
		)
		return
	}
	if err := s.publisher.Event(ctx, built.Subject, built, false); err != nil {
		slog.WarnContext(ctx, "failed to publish application event",
			"error", err,
			"action", string(action),
			"application_uid", application.UID,
		)
	}
}

// validateIdentityFields returns a validation error if any writer or auditor entry has
// neither a username nor an email address, since such entries cannot be resolved or stored.
// Email-only entries are allowed — enrichAllRoleFields may fill in the username if the email
// resolves, but an entry is still valid even when the email is unresolvable (Username stays "").
// Username-only entries (no email) are allowed — the caller-supplied LFID is persisted as-is.
func validateIdentityFields(writers, auditors []*committeeservice.CommitteeUser) error {
	check := func(role string, users []*committeeservice.CommitteeUser) error {
		for i, u := range users {
			if u == nil {
				continue
			}
			hasUsername := u.Username != nil && strings.TrimSpace(*u.Username) != ""
			hasEmail := u.Email != nil && strings.TrimSpace(*u.Email) != ""
			if !hasUsername && !hasEmail {
				return errors.NewValidation(fmt.Sprintf("%s[%d]: username or email is required", role, i))
			}
		}
		return nil
	}
	if err := check("writers", writers); err != nil {
		return err
	}
	return check("auditors", auditors)
}

// enrichAllRoleFields overwrites the Username, Name, and Avatar fields on every CommitteeUser
// across all supplied slices with authoritative values from the auth service.
// Each unique email is looked up exactly once; at most 8 lookups run concurrently.
// Misses (unknown email or lookup not found) clear Username to "" so no stale LFID is persisted.
// Entries with only a caller-supplied Username and no Email are left untouched —
// they pass through and are persisted as-is.
// Username transport errors fail the request so incorrect LFIDs are never silently kept.
// Metadata (name/avatar) errors only log a warning; display fields do not block the write.
func (s *committeeServicesrvc) enrichAllRoleFields(ctx context.Context, slices ...[]*committeeservice.CommitteeUser) error {
	if s.userReader == nil {
		return errors.NewServiceUnavailable("user reader is not configured")
	}

	byEmail := make(map[string][]*committeeservice.CommitteeUser)

	for _, slice := range slices {
		for _, u := range slice {
			if u == nil {
				continue
			}
			normEmail := ""
			if u.Email != nil {
				normEmail = strings.ToLower(strings.TrimSpace(*u.Email))
			}
			if normEmail == "" {
				continue
			}
			byEmail[normEmail] = append(byEmail[normEmail], u)
		}
	}

	if len(byEmail) == 0 {
		return nil
	}

	// enrichResult holds the resolved identity and profile for one email address.
	type enrichResult struct {
		username string
		metadata *model.UserMetadata
	}

	results := make(map[string]enrichResult, len(byEmail))
	var mu sync.Mutex
	const maxConcurrent = 8
	g, gCtx := errgroup.WithContext(ctx)
	g.SetLimit(maxConcurrent)

	for email := range byEmail {
		g.Go(func() error {
			username, err := s.userReader.UsernameByEmail(gCtx, email)
			if err != nil {
				var notFound errors.NotFound
				if stderrors.As(err, &notFound) {
					mu.Lock()
					results[email] = enrichResult{}
					mu.Unlock()
					return nil
				}
				return err
			}
			if username == "" {
				// Empty username with no error is treated as not found — no valid LFID to persist.
				mu.Lock()
				results[email] = enrichResult{}
				mu.Unlock()
				return nil
			}

			// Username resolved — now fetch authoritative profile data.
			// Metadata failures are non-fatal: display fields must not block the write.
			var meta *model.UserMetadata
			m, metaErr := s.userReader.UserMetadataByPrincipal(gCtx, username)
			if metaErr != nil {
				slog.WarnContext(gCtx, "user metadata lookup failed; name/avatar will not be enriched",
					"email", redaction.RedactEmail(email), "username", redaction.Redact(username), "error", metaErr)
			} else {
				meta = m
			}

			mu.Lock()
			results[email] = enrichResult{username: username, metadata: meta}
			mu.Unlock()
			return nil
		})
	}

	if err := g.Wait(); err != nil {
		return errors.NewUnexpected("enriching committee user role fields failed", err)
	}

	// Apply resolved username, name, and avatar. Only overwrite name/avatar when the auth service
	// returned a non-empty value so a partial metadata response cannot erase stored display fields.
	// UserMetadata carries additional fields (JobTitle, Organization, etc.) that CommitteeUser does
	// not currently model; they are fetched now so the domain struct is complete for future callers.
	for email, users := range byEmail {
		r := results[email]
		for _, u := range users {
			username := r.username
			u.Username = &username
			if r.metadata != nil {
				if r.metadata.Name != "" {
					name := r.metadata.Name
					u.Name = &name
				}
				if r.metadata.Picture != "" {
					picture := r.metadata.Picture
					u.Avatar = &picture
				}
			}
		}
	}
	return nil
}

// enrichMember resolves the LFID username and profile metadata for a member from their email
// address. When email is present the auth-service lookup always runs, overriding any
// caller-supplied plain LFID so only registered usernames are persisted.
// Lookups are best-effort: failures log a warning and leave profile fields unchanged.
// Creation still requires complete names after enrichment; an incomplete profile does
// not bypass the orchestrator's validation before persistence.
// FirstName and LastName are only overwritten when the auth service returns a non-empty value
// and the caller did not supply them, so caller-provided display names are preserved.
func (s *committeeServicesrvc) enrichMember(ctx context.Context, member *model.CommitteeMember) {
	if s.userReader == nil {
		return
	}
	email := strings.ToLower(strings.TrimSpace(member.Email))
	if email == "" {
		return
	}

	// Clear any caller-supplied value so a failed lookup never leaves a plain LFID at rest.
	member.Username = ""

	// Transport errors warn and return without enrichment. The orchestrator still validates
	// required create fields, so a caller must supply names if the profile cannot supply them.
	username, err := s.userReader.UsernameByEmail(ctx, email)
	// Record the outcome so the orchestrator reuses a confirmed result instead of asking again.
	member.IdentityLookup = model.NewIdentityLookup(email, username, err)
	if err != nil {
		var notFound errors.NotFound
		if !stderrors.As(err, &notFound) {
			slog.WarnContext(ctx, "username lookup failed; member identity will not be enriched",
				"email", redaction.RedactEmail(email), "error", err)
		}
		return
	}
	if username == "" {
		return
	}
	member.Username = username

	meta, metaErr := s.userReader.UserMetadataByPrincipal(ctx, username)
	if metaErr != nil {
		slog.WarnContext(ctx, "user metadata lookup failed; member profile will not be enriched",
			"username", redaction.Redact(username), "error", metaErr)
		return
	}
	if meta == nil {
		return
	}
	if member.FirstName == "" && meta.GivenName != "" {
		member.FirstName = meta.GivenName
	}
	if member.LastName == "" && meta.FamilyName != "" {
		member.LastName = meta.FamilyName
	}
	// Empty picture clears a removed photo; a failed lookup returned early above (fail-soft).
	member.Avatar = meta.Picture
}

// lookupUserMetadata fetches profile metadata from auth-service, trying each lookup key until one succeeds.
// Keys may be an LFID username, JWT principal, or auth0| sub — auth-service user_metadata.read accepts all of these.
func (s *committeeServicesrvc) lookupUserMetadata(ctx context.Context, keys ...string) *model.UserMetadata {
	if s.userReader == nil {
		return nil
	}
	for _, key := range keys {
		key = strings.TrimSpace(key)
		if key == "" {
			continue
		}
		meta, err := s.userReader.UserMetadataByPrincipal(ctx, key)
		if err == nil && meta != nil {
			return meta
		}
	}
	return nil
}

// enrichMemberOrganization fills organization.Name from auth-service profile metadata when
// missing. It does not set ID or website; org-gated committees still require a complete
// organization from the invite record, application record, or accept payload before member
// validation runs. This enrichment is a last-resort fallback for non-gated cases.
func (s *committeeServicesrvc) enrichMemberOrganization(ctx context.Context, member *model.CommitteeMember) {
	if member.Organization.ID != "" {
		return
	}
	if member.Organization.Name != "" {
		return
	}

	principal, _ := ctx.Value(constants.PrincipalContextID).(string)
	metadataKeys := make([]string, 0, 3)
	if member.Username != "" {
		metadataKeys = append(metadataKeys, member.Username)
	}
	if principal != "" {
		metadataKeys = append(metadataKeys, principal)
	}
	if meta := s.lookupUserMetadata(ctx, metadataKeys...); meta != nil && strings.TrimSpace(meta.Organization) != "" {
		member.Organization.Name = strings.TrimSpace(meta.Organization)
	}
}

// NewCommitteeService returns the committee-service service implementation with dependencies.
func NewCommitteeService(
	createCommitteeUseCase service.CommitteeWriter,
	readCommitteeUseCase service.CommitteeReader,
	authService port.Authenticator,
	storage port.CommitteeReaderWriter,
	publisher port.CommitteePublisher,
	inviteSender port.InviteSender,
	lfxSelfServeBaseURL string,
	userReader port.UserReader,
	linkReader service.CommitteeLinkDataReader,
	linkWriter service.CommitteeLinkDataWriter,
	docReader service.CommitteeDocumentDataReader,
	docWriter service.CommitteeDocumentDataWriter,
	weeklyBriefReader service.GroupWeeklyBriefDataReader,
	weeklyBriefGenerator service.GroupWeeklyBriefGenerator,
	weeklyBriefWriter service.GroupWeeklyBriefDataWriter,
	weeklyBriefSharer service.GroupWeeklyBriefDataSharer,
	orgSeatReader port.OrgCommitteeSeatReader,
	extraReadiness ...port.ReadinessChecker,
) committeeservice.Service {
	return &committeeServicesrvc{
		committeeWriterOrchestrator: createCommitteeUseCase,
		committeeReaderOrchestrator: readCommitteeUseCase,
		auth:                        authService,
		storage:                     storage,
		publisher:                   publisher,
		inviteSender:                inviteSender,
		lfxSelfServeBaseURL:         lfxSelfServeBaseURL,
		userReader:                  userReader,
		linkReader:                  linkReader,
		linkWriter:                  linkWriter,
		docReader:                   docReader,
		docWriter:                   docWriter,
		weeklyBriefReader:           weeklyBriefReader,
		weeklyBriefGenerator:        weeklyBriefGenerator,
		weeklyBriefWriter:           weeklyBriefWriter,
		weeklyBriefSharer:           weeklyBriefSharer,
		orgSeatReader:               orgSeatReader,
		extraReadiness:              extraReadiness,
	}
}

// GetCurrentWeeklyBrief returns the working-group weekly brief for the UTC
// Sun→Sat window selected by model.WeeklyWindow (on a Saturday this is the
// current, not-yet-completed week), plus optional throttle counters.
// On a miss, both fields are nil and the HTTP status is 200 (per BFF contract).
func (s *committeeServicesrvc) GetCurrentWeeklyBrief(ctx context.Context, p *committeeservice.GetCurrentWeeklyBriefPayload) (*committeeservice.GroupWeeklyBriefCurrentResult, error) {
	slog.DebugContext(ctx, "committeeService.get-current-weekly-brief",
		"committee_uid", p.UID,
	)

	// Authorization (committee viewer relation) is enforced at the edge by
	// Heimdall before the request reaches this service; no in-code check here.

	// Verify the committee exists so a typo'd UID returns 404, not 200/null.
	if _, _, err := s.committeeReaderOrchestrator.GetBase(ctx, p.UID); err != nil {
		return nil, wrapError(ctx, err)
	}

	if s.weeklyBriefReader == nil {
		return nil, wrapError(ctx, errors.NewServiceUnavailable("weekly brief reader is not configured"))
	}

	brief, throttleBytes, err := s.weeklyBriefReader.GetCurrent(ctx, p.UID, time.Now().UTC())
	if err != nil {
		return nil, wrapError(ctx, err)
	}

	res := &committeeservice.GroupWeeklyBriefCurrentResult{}
	if brief != nil {
		res.Brief = domainGroupWeeklyBriefToGoa(brief)
	}
	if brief != nil && len(throttleBytes) > 0 {
		throttle := &model.GroupWeeklyBriefThrottle{}
		if err := json.Unmarshal(throttleBytes, throttle); err == nil {
			res.Throttle = domainGroupWeeklyBriefThrottleToGoa(throttle)
		} else {
			slog.WarnContext(ctx, "failed to unmarshal weekly-brief throttle entry", "error", err)
		}
	}
	return res, nil
}

// domainGroupWeeklyBriefToGoa converts a domain GroupWeeklyBrief to its Goa
// response type.
func domainGroupWeeklyBriefToGoa(b *model.GroupWeeklyBrief) *committeeservice.GroupWeeklyBriefWithReadonlyAttributes {
	uid := b.UID
	committeeUID := b.CommitteeUID
	// RFC3339Nano so window_end exposes the model's inclusive nanosecond end
	// (…23:59:59.999999999Z); plain RFC3339 would truncate it to seconds and
	// misrepresent the documented window. window_start has no sub-second part,
	// so Nano renders it without a fractional component.
	windowStart := b.WindowStart.UTC().Format(time.RFC3339Nano)
	windowEnd := b.WindowEnd.UTC().Format(time.RFC3339Nano)
	state := string(b.State)
	regenCount := b.RegenerationCount
	privPresent := b.PrivateSourcePresent

	out := &committeeservice.GroupWeeklyBriefWithReadonlyAttributes{
		UID:                  &uid,
		CommitteeUID:         &committeeUID,
		WindowStart:          &windowStart,
		WindowEnd:            &windowEnd,
		State:                &state,
		RegenerationCount:    &regenCount,
		PrivateSourcePresent: &privPresent,
	}
	// Only emit CreatedAt/UpdatedAt when set — Validate() doesn't require them,
	// so formatting a zero time would surface "0001-01-01T00:00:00Z" in the
	// response. Mirrors how LastAttemptAt is handled below.
	if !b.CreatedAt.IsZero() {
		v := b.CreatedAt.UTC().Format(time.RFC3339)
		out.CreatedAt = &v
	}
	if !b.UpdatedAt.IsZero() {
		v := b.UpdatedAt.UTC().Format(time.RFC3339)
		out.UpdatedAt = &v
	}
	if b.State == model.GroupWeeklyBriefStateError && b.ErrorReason != "" {
		v := b.ErrorReason
		out.ErrorReason = &v
	}
	if b.BriefText != "" {
		v := b.BriefText
		out.BriefText = &v
	}
	if b.PromptVersion != "" {
		v := b.PromptVersion
		out.PromptVersion = &v
	}
	if b.Model != "" {
		v := b.Model
		out.Model = &v
	}
	for _, sr := range b.SourceRefs {
		kind := sr.Kind
		id := sr.ID
		ref := &committeeservice.GroupWeeklyBriefSourceRef{
			Kind: &kind,
			ID:   &id,
		}
		if sr.Title != "" {
			t := sr.Title
			ref.Title = &t
		}
		if sr.Excerpt != "" {
			e := sr.Excerpt
			ref.Excerpt = &e
		}
		out.SourceRefs = append(out.SourceRefs, ref)
	}
	// Edit-audit fields are only present once a chair has saved an edit; mirror
	// the CreatedAt/UpdatedAt zero-time handling above.
	if b.LastEditedAt != nil && !b.LastEditedAt.IsZero() {
		v := b.LastEditedAt.UTC().Format(time.RFC3339)
		out.LastEditedAt = &v
	}
	if b.LastEditedBy != "" {
		v := b.LastEditedBy
		out.LastEditedBy = &v
	}
	// Always surface the revision: clients echo it back as the edit/save
	// optimistic-concurrency token (PUT /current).
	rev := b.Revision
	out.Revision = &rev
	return out
}

// previewOutputToGoa maps a GroupWeeklyBriefPreviewOutput to its Goa wire type.
// Window times are formatted as RFC3339Nano to preserve the nanosecond-precision
// inclusive end that WeeklyWindow produces (23:59:59.999999999Z), matching the
// window fields returned by domainGroupWeeklyBriefToGoa for GET /current.
func previewOutputToGoa(out *service.GroupWeeklyBriefPreviewOutput) *committeeservice.GroupWeeklyBriefPreviewResult {
	res := &committeeservice.GroupWeeklyBriefPreviewResult{}
	if out.BriefText != "" {
		v := out.BriefText
		res.BriefText = &v
	}
	psp := out.PrivateSourcePresent
	res.PrivateSourcePresent = &psp
	if !out.WindowStart.IsZero() {
		v := out.WindowStart.UTC().Format(time.RFC3339Nano)
		res.WindowStart = &v
	}
	if !out.WindowEnd.IsZero() {
		v := out.WindowEnd.UTC().Format(time.RFC3339Nano)
		res.WindowEnd = &v
	}
	if out.PromptVersion != "" {
		v := out.PromptVersion
		res.PromptVersion = &v
	}
	if out.Model != "" {
		v := out.Model
		res.Model = &v
	}
	for _, sr := range out.SourceRefs {
		kind := sr.Kind
		id := sr.ID
		ref := &committeeservice.GroupWeeklyBriefSourceRef{
			Kind: &kind,
			ID:   &id,
		}
		if sr.Title != "" {
			t := sr.Title
			ref.Title = &t
		}
		if sr.Excerpt != "" {
			e := sr.Excerpt
			ref.Excerpt = &e
		}
		res.SourceRefs = append(res.SourceRefs, ref)
	}
	return res
}

// domainGroupWeeklyBriefThrottleToGoa converts a domain throttle to its Goa
// response type: the split counters (generates / regenerations) with their
// limits, plus the window reset timestamp.
func domainGroupWeeklyBriefThrottleToGoa(t *model.GroupWeeklyBriefThrottle) *committeeservice.GroupWeeklyBriefThrottle {
	gUsed := t.GeneratesUsed
	gLimit := model.GroupWeeklyBriefGenerateLimit
	rUsed := t.RegenerationsUsed
	rLimit := model.GroupWeeklyBriefRegenerationLimit
	out := &committeeservice.GroupWeeklyBriefThrottle{
		GeneratesUsed:      &gUsed,
		GeneratesLimit:     &gLimit,
		RegenerationsUsed:  &rUsed,
		RegenerationsLimit: &rLimit,
	}
	if !t.WindowResetsAt.IsZero() {
		v := t.WindowResetsAt.UTC().Format(time.RFC3339)
		out.WindowResetsAt = &v
	}
	return out
}

// GenerateWeeklyBrief is the POST /committees/{uid}/weekly-briefs/generate
// handler. It runs the synchronous claim phase (edited-guard, throttle limits,
// persist the brief in the "generating" state) and publishes a generate-requested
// event; the durable consumer then runs the source gather + LLM + finalize
// asynchronously. The endpoint responds 202 with the brief in "generating" — the
// client polls GET /current to observe the terminal "generated"/"error" state.
func (s *committeeServicesrvc) GenerateWeeklyBrief(ctx context.Context, p *committeeservice.GenerateWeeklyBriefPayload) (*committeeservice.GroupWeeklyBriefGenerateResult, error) {
	slog.DebugContext(ctx, "committeeService.generate-weekly-brief",
		"committee_uid", p.UID,
		"force", p.Force,
	)

	// Authorization (committee writer relation) is enforced at the edge by
	// Heimdall before the request reaches this service; no in-code check here.

	// Verify the committee exists so a typo'd UID returns 404, not 429.
	base, _, err := s.committeeReaderOrchestrator.GetBase(ctx, p.UID)
	if err != nil {
		return nil, wrapError(ctx, err)
	}
	if base == nil {
		return nil, wrapError(ctx, errors.NewNotFound("committee not found"))
	}

	if s.weeklyBriefGenerator == nil {
		return nil, wrapError(ctx, errors.NewServiceUnavailable("weekly brief generator is not configured"))
	}
	// The publisher is required: without it we can't enqueue the async fulfill
	// step, which would leave the brief stuck in "generating". Fail fast before
	// claiming rather than returning 202 for work nothing will pick up.
	if s.publisher == nil {
		return nil, wrapError(ctx, errors.NewServiceUnavailable("weekly brief publisher is not configured"))
	}

	// Use a single "now" for both the claim and the event so the async phase
	// computes exactly the same window as the synchronous claim.
	now := time.Now().UTC()

	// Default to hidden — matches the API schema default (dsl.Default("hidden"))
	// and the migration backfill. Any settings read failure (transient NATS
	// error, missing record) leaves membersHidden=true so names never leak.
	// Only names after a successful read of "basic_profile".
	membersHidden := true
	if settings, _, errSettings := s.committeeReaderOrchestrator.GetSettings(ctx, p.UID); errSettings == nil && settings != nil {
		membersHidden = settings.MemberVisibility != "basic_profile"
	}

	out, errClaim := s.weeklyBriefGenerator.Claim(ctx, service.GroupWeeklyBriefGenerateInput{
		CommitteeUID:  p.UID,
		CommitteeName: base.Name,
		ProjectUID:    base.ProjectUID,
		ProjectName:   base.ProjectName,
		Force:         p.Force,
		Now:           now,
		MembersHidden: membersHidden,
	})
	if errClaim != nil {
		return nil, wrapError(ctx, errClaim)
	}

	// Publish the generate-requested event for the durable consumer to fulfill.
	// If publishing fails the brief is left "generating" with nothing to advance
	// it, so surface 503 and let the caller retry.
	event := service.GenerateWeeklyBriefRequestedEvent{
		CommitteeUID:  p.UID,
		CommitteeName: base.Name,
		ProjectUID:    base.ProjectUID,
		ProjectName:   base.ProjectName,
		Force:         p.Force,
		RequestedAt:   now,
		MembersHidden: membersHidden,
	}
	if errPub := s.publisher.Event(ctx, constants.GenerateWeeklyBriefRequestedSubject, event, false); errPub != nil {
		slog.ErrorContext(ctx, "failed to publish weekly-brief generate-requested event",
			"committee_uid", p.UID, "error", errPub)
		return nil, wrapError(ctx, errors.NewServiceUnavailable("failed to enqueue weekly-brief generation", errPub))
	}

	res := &committeeservice.GroupWeeklyBriefGenerateResult{}
	if out.Brief != nil {
		res.Brief = domainGroupWeeklyBriefToGoa(out.Brief)
	}
	if out.Throttle != nil {
		res.Throttle = domainGroupWeeklyBriefThrottleToGoa(out.Throttle)
	}
	return res, nil
}

// PreviewGenerateWeeklyBrief is the POST /committees/{uid}/weekly-briefs/preview-generate
// handler. It synchronously gathers sources and runs the AI adapter for the current
// UTC Sun→Sat window, returning the generated brief text and source refs without
// persisting anything. No throttle is consumed, no brief state is changed, and no
// KV write occurs. Responds 404 when the window has no activity.
func (s *committeeServicesrvc) PreviewGenerateWeeklyBrief(ctx context.Context, p *committeeservice.PreviewGenerateWeeklyBriefPayload) (*committeeservice.GroupWeeklyBriefPreviewResult, error) {
	slog.DebugContext(ctx, "committeeService.preview-generate-weekly-brief",
		"committee_uid", p.UID,
	)

	// Authorization (committee writer relation) is enforced at the edge by
	// Heimdall before the request reaches this service; no in-code check here.

	// Verify the committee exists first — a typo'd UID must return 404
	// regardless of whether the generator is configured.
	base, _, err := s.committeeReaderOrchestrator.GetBase(ctx, p.UID)
	if err != nil {
		return nil, wrapError(ctx, err)
	}
	if base == nil {
		return nil, wrapError(ctx, errors.NewNotFound("committee not found"))
	}

	if s.weeklyBriefGenerator == nil {
		return nil, wrapError(ctx, errors.NewServiceUnavailable("weekly brief generator is not configured"))
	}

	// Default to hidden — same safe default as GenerateWeeklyBrief. A transient
	// settings read failure leaves membersHidden=true so names never leak.
	membersHidden := true
	if settings, _, errSettings := s.committeeReaderOrchestrator.GetSettings(ctx, p.UID); errSettings == nil && settings != nil {
		membersHidden = settings.MemberVisibility != "basic_profile"
	}

	out, err := s.weeklyBriefGenerator.Preview(ctx, service.GroupWeeklyBriefGenerateInput{
		CommitteeUID:  p.UID,
		CommitteeName: base.Name,
		ProjectUID:    base.ProjectUID,
		ProjectName:   base.ProjectName,
		Force:         false,
		Now:           time.Now().UTC(),
		MembersHidden: membersHidden,
	})
	if err != nil {
		return nil, wrapError(ctx, err)
	}

	return previewOutputToGoa(out), nil
}

// UpdateCurrentWeeklyBrief is the PUT /committees/{uid}/weekly-briefs/current
// handler. It saves chair-edited brief text for the current UTC Sun→Sat window,
// transitioning the brief to "edited" and preserving source_refs. Optimistic
// concurrency is enforced on the revision token the caller read from
// GET /current: a stale token yields 409 with the current revision so the
// client can refetch and retry; a missing brief yields 404; empty text 400.
func (s *committeeServicesrvc) UpdateCurrentWeeklyBrief(ctx context.Context, p *committeeservice.UpdateCurrentWeeklyBriefPayload) (*committeeservice.GroupWeeklyBriefWithReadonlyAttributes, error) {
	slog.DebugContext(ctx, "committeeService.update-current-weekly-brief",
		"committee_uid", p.UID,
		"revision", p.Revision,
	)

	// Authorization (committee writer relation) is enforced at the edge by
	// Heimdall before the request reaches this service; no in-code check here.

	// Fail fast on misconfiguration before any storage I/O.
	if s.weeklyBriefWriter == nil {
		return nil, wrapError(ctx, errors.NewServiceUnavailable("weekly brief writer is not configured"))
	}

	// Verify the committee exists so a typo'd UID returns 404 for the committee
	// rather than 404 for a missing brief.
	base, _, err := s.committeeReaderOrchestrator.GetBase(ctx, p.UID)
	if err != nil {
		return nil, wrapError(ctx, err)
	}
	if base == nil {
		return nil, wrapError(ctx, errors.NewNotFound("committee not found"))
	}

	// PrincipalContextID is the caller's LFX username (Heimdall principal claim),
	// recorded as last_edited_by. Reject a missing principal rather than persist
	// an empty editor — this endpoint's audit trail depends on it, and it mirrors
	// the guard the sibling write handlers use (CreateCommitteeLink, etc.).
	editedBy, _ := ctx.Value(constants.PrincipalContextID).(string)
	if editedBy == "" {
		return nil, wrapError(ctx, errors.NewValidation("unable to determine user identity from token"))
	}

	updated, err := s.weeklyBriefWriter.Update(ctx, service.GroupWeeklyBriefUpdateInput{
		CommitteeUID: p.UID,
		BriefText:    p.BriefText,
		Revision:     p.Revision,
		EditedBy:     editedBy,
		Now:          time.Now().UTC(),
	})
	if err != nil {
		return nil, wrapError(ctx, err)
	}

	return domainGroupWeeklyBriefToGoa(updated), nil
}

// ShareWeeklyBriefToChat posts the current weekly brief to the committee's
// configured Slack Incoming Webhook URL. Authorization (committee writer
// relation) is enforced at the edge by Heimdall.
func (s *committeeServicesrvc) ShareWeeklyBriefToChat(ctx context.Context, p *committeeservice.ShareWeeklyBriefToChatPayload) error {
	slog.DebugContext(ctx, "committeeService.share-weekly-brief-to-chat",
		"committee_uid", p.UID,
		"revision", p.Revision,
	)

	if s.weeklyBriefSharer == nil {
		return wrapError(ctx, errors.NewServiceUnavailable("weekly brief sharer is not configured"))
	}

	// Verify the committee exists so a typo'd UID returns 404 for the committee
	// rather than 404 for a missing brief.
	base, _, err := s.committeeReaderOrchestrator.GetBase(ctx, p.UID)
	if err != nil {
		return wrapError(ctx, err)
	}
	if base == nil {
		return wrapError(ctx, errors.NewNotFound("committee not found"))
	}

	if err := s.weeklyBriefSharer.ShareToChat(ctx, service.GroupWeeklyBriefShareInput{
		CommitteeUID: p.UID,
		Revision:     p.Revision,
		Now:          time.Now().UTC(),
	}); err != nil {
		return wrapError(ctx, err)
	}
	return nil
}

// ListCommitteeLinks returns all links for a committee, optionally filtered by folder.
func (s *committeeServicesrvc) ListCommitteeLinks(ctx context.Context, p *committeeservice.ListCommitteeLinksPayload) (res []*committeeservice.CommitteeLinkWithReadonlyAttributes, err error) {
	slog.DebugContext(ctx, "committeeService.list-committee-links", "committee_uid", p.UID)

	if _, _, err := s.committeeReaderOrchestrator.GetBase(ctx, *p.UID); err != nil {
		return nil, wrapError(ctx, err)
	}

	links, err := s.linkReader.ListLinks(ctx, *p.UID)
	if err != nil {
		return nil, wrapError(ctx, err)
	}

	result := make([]*committeeservice.CommitteeLinkWithReadonlyAttributes, 0, len(links))
	for _, l := range links {
		if p.FolderUID != nil && (l.FolderUID == nil || *l.FolderUID != *p.FolderUID) {
			continue
		}
		l.CreatedBy, l.UpdatedBy = s.normalizeLegacyAuditUsers(l.CreatedBy, l.UpdatedBy)
		result = append(result, domainLinkToGoa(l))
	}
	return result, nil
}

// CreateCommitteeLink creates a new link for a committee.
func (s *committeeServicesrvc) CreateCommitteeLink(ctx context.Context, p *committeeservice.CreateCommitteeLinkPayload) (res *committeeservice.CommitteeLinkWithReadonlyAttributes, err error) {
	slog.DebugContext(ctx, "committeeService.create-committee-link", "committee_uid", p.UID)

	if _, _, err := s.committeeReaderOrchestrator.GetBase(ctx, *p.UID); err != nil {
		return nil, wrapError(ctx, err)
	}

	createdBy, updatedBy := s.stampAuditUsers(ctx)
	if createdBy == nil {
		return nil, errors.NewValidation("unable to determine user identity from token")
	}

	link := &model.CommitteeLink{
		CommitteeUID: *p.UID,
		Name:         p.Name,
		URL:          p.URL,
		CreatedBy:    createdBy,
		UpdatedBy:    updatedBy,
	}
	if p.Description != nil {
		link.Description = *p.Description
	}
	if p.FolderUID != nil {
		link.FolderUID = p.FolderUID
	}

	created, err := s.linkWriter.CreateLink(ctx, link, p.XSync)
	if err != nil {
		return nil, wrapError(ctx, err)
	}
	return domainLinkToGoa(created), nil
}

// GetCommitteeLink returns a single link for a committee with an ETag.
func (s *committeeServicesrvc) GetCommitteeLink(ctx context.Context, p *committeeservice.GetCommitteeLinkPayload) (res *committeeservice.GetCommitteeLinkResult, err error) {
	slog.DebugContext(ctx, "committeeService.get-committee-link", "committee_uid", p.UID, "link_uid", p.LinkUID)

	link, revision, err := s.linkReader.GetLink(ctx, *p.UID, *p.LinkUID)
	if err != nil {
		return nil, wrapError(ctx, err)
	}

	link.CreatedBy, link.UpdatedBy = s.normalizeAuditUsers(ctx, link.CreatedBy, link.UpdatedBy, "", "")

	revisionStr := fmt.Sprintf("%d", revision)
	return &committeeservice.GetCommitteeLinkResult{
		CommitteeLink: domainLinkToGoa(link),
		Etag:          &revisionStr,
	}, nil
}

// UpdateCommitteeLink replaces a link's name, URL, description and folder. The request carries all of them: an
// omitted description clears it and an omitted folder_uid moves the link to the root, so moving a link is an update
// that names the target folder.
func (s *committeeServicesrvc) UpdateCommitteeLink(ctx context.Context, p *committeeservice.UpdateCommitteeLinkPayload) (res *committeeservice.CommitteeLinkWithReadonlyAttributes, err error) {
	slog.DebugContext(ctx, "committeeService.update-committee-link", "committee_uid", p.UID, "link_uid", p.LinkUID)

	parsedRevision, err := etagValidator(p.IfMatch)
	if err != nil {
		slog.ErrorContext(ctx, "invalid ETag", "error", err, "etag", p.IfMatch, "link_uid", p.LinkUID)
		return nil, wrapError(ctx, err)
	}

	_, updatedBy := s.stampAuditUsers(ctx)
	if updatedBy == nil {
		return nil, wrapError(ctx, errors.NewValidation("unable to determine user identity from token"))
	}

	link := &model.CommitteeLink{
		UID:          *p.LinkUID,
		CommitteeUID: *p.UID,
		Name:         p.Name,
		URL:          p.URL,
		FolderUID:    p.FolderUID,
		UpdatedBy:    updatedBy,
	}
	if p.Description != nil {
		link.Description = *p.Description
	}

	updated, err := s.linkWriter.UpdateLink(ctx, link, parsedRevision, p.XSync)
	if err != nil {
		return nil, wrapError(ctx, err)
	}

	updated.CreatedBy, updated.UpdatedBy = s.normalizeAuditUsers(ctx, updated.CreatedBy, updated.UpdatedBy, "", "")
	return domainLinkToGoa(updated), nil
}

// DeleteCommitteeLink removes a link from a committee.
func (s *committeeServicesrvc) DeleteCommitteeLink(ctx context.Context, p *committeeservice.DeleteCommitteeLinkPayload) (err error) {
	slog.DebugContext(ctx, "committeeService.delete-committee-link", "committee_uid", p.UID, "link_uid", p.LinkUID)

	parsedRevision, err := etagValidator(p.IfMatch)
	if err != nil {
		slog.ErrorContext(ctx, "invalid ETag", "error", err, "etag", p.IfMatch, "link_uid", p.LinkUID)
		return wrapError(ctx, err)
	}

	if err := s.linkWriter.DeleteLink(ctx, *p.UID, *p.LinkUID, parsedRevision, p.XSync); err != nil {
		return wrapError(ctx, err)
	}
	return nil
}

// ListCommitteeLinkFolders returns all link folders for a committee.
func (s *committeeServicesrvc) ListCommitteeLinkFolders(ctx context.Context, p *committeeservice.ListCommitteeLinkFoldersPayload) (res []*committeeservice.CommitteeLinkFolderWithReadonlyAttributes, err error) {
	slog.DebugContext(ctx, "committeeService.list-committee-link-folders", "committee_uid", p.UID)

	if _, _, err := s.committeeReaderOrchestrator.GetBase(ctx, *p.UID); err != nil {
		return nil, wrapError(ctx, err)
	}

	folders, err := s.linkReader.ListLinkFolders(ctx, *p.UID)
	if err != nil {
		return nil, wrapError(ctx, err)
	}

	result := make([]*committeeservice.CommitteeLinkFolderWithReadonlyAttributes, 0, len(folders))
	for _, f := range folders {
		f.CreatedBy, f.UpdatedBy = s.normalizeLegacyAuditUsers(f.CreatedBy, f.UpdatedBy)
		result = append(result, domainFolderToGoa(f))
	}
	return result, nil
}

// GetCommitteeLinkFolder returns a single link folder for a committee with an ETag.
func (s *committeeServicesrvc) GetCommitteeLinkFolder(ctx context.Context, p *committeeservice.GetCommitteeLinkFolderPayload) (res *committeeservice.GetCommitteeLinkFolderResult, err error) {
	slog.DebugContext(ctx, "committeeService.get-committee-link-folder", "committee_uid", p.UID, "folder_uid", p.FolderUID)

	folder, revision, err := s.linkReader.GetLinkFolder(ctx, *p.UID, *p.FolderUID)
	if err != nil {
		return nil, wrapError(ctx, err)
	}

	folder.CreatedBy, folder.UpdatedBy = s.normalizeAuditUsers(ctx, folder.CreatedBy, folder.UpdatedBy, "", "")

	revisionStr := fmt.Sprintf("%d", revision)
	return &committeeservice.GetCommitteeLinkFolderResult{
		CommitteeLinkFolder: domainFolderToGoa(folder),
		Etag:                &revisionStr,
	}, nil
}

// CreateCommitteeLinkFolder creates a new link folder for a committee.
func (s *committeeServicesrvc) CreateCommitteeLinkFolder(ctx context.Context, p *committeeservice.CreateCommitteeLinkFolderPayload) (res *committeeservice.CommitteeLinkFolderWithReadonlyAttributes, err error) {
	slog.DebugContext(ctx, "committeeService.create-committee-link-folder", "committee_uid", p.UID)

	if _, _, err := s.committeeReaderOrchestrator.GetBase(ctx, *p.UID); err != nil {
		return nil, wrapError(ctx, err)
	}

	createdBy, updatedBy := s.stampAuditUsers(ctx)
	if createdBy == nil {
		return nil, errors.NewValidation("unable to determine user identity from token")
	}

	folder := &model.CommitteeLinkFolder{
		CommitteeUID: *p.UID,
		Name:         p.Name,
		CreatedBy:    createdBy,
		UpdatedBy:    updatedBy,
	}

	created, err := s.linkWriter.CreateLinkFolder(ctx, folder, p.XSync)
	if err != nil {
		return nil, wrapError(ctx, err)
	}
	return domainFolderToGoa(created), nil
}

// UpdateCommitteeLinkFolder renames a link folder. The name must stay unique within the committee.
func (s *committeeServicesrvc) UpdateCommitteeLinkFolder(ctx context.Context, p *committeeservice.UpdateCommitteeLinkFolderPayload) (res *committeeservice.CommitteeLinkFolderWithReadonlyAttributes, err error) {
	slog.DebugContext(ctx, "committeeService.update-committee-link-folder", "committee_uid", p.UID, "folder_uid", p.FolderUID)

	parsedRevision, err := etagValidator(&p.IfMatch)
	if err != nil {
		slog.ErrorContext(ctx, "invalid ETag", "error", err, "etag", p.IfMatch, "folder_uid", p.FolderUID)
		return nil, wrapError(ctx, err)
	}

	_, updatedBy := s.stampAuditUsers(ctx)
	if updatedBy == nil {
		return nil, wrapError(ctx, errors.NewValidation("unable to determine user identity from token"))
	}

	folder := &model.CommitteeLinkFolder{
		UID:          p.FolderUID,
		CommitteeUID: p.UID,
		Name:         p.Name,
		UpdatedBy:    updatedBy,
	}

	updated, err := s.linkWriter.UpdateLinkFolder(ctx, folder, parsedRevision, p.XSync)
	if err != nil {
		return nil, wrapError(ctx, err)
	}

	updated.CreatedBy, updated.UpdatedBy = s.normalizeAuditUsers(ctx, updated.CreatedBy, updated.UpdatedBy, "", "")
	return domainFolderToGoa(updated), nil
}

// DeleteCommitteeLinkFolder removes a link folder from a committee.
func (s *committeeServicesrvc) DeleteCommitteeLinkFolder(ctx context.Context, p *committeeservice.DeleteCommitteeLinkFolderPayload) (err error) {
	slog.DebugContext(ctx, "committeeService.delete-committee-link-folder", "committee_uid", p.UID, "folder_uid", p.FolderUID)

	parsedRevision, err := etagValidator(p.IfMatch)
	if err != nil {
		slog.ErrorContext(ctx, "invalid ETag", "error", err, "etag", p.IfMatch, "folder_uid", p.FolderUID)
		return wrapError(ctx, err)
	}

	if err := s.linkWriter.DeleteLinkFolder(ctx, *p.UID, *p.FolderUID, parsedRevision, p.XSync); err != nil {
		return wrapError(ctx, err)
	}
	return nil
}

// domainLinkToGoa converts a domain CommitteeLink to its Goa result type.
func domainLinkToGoa(l *model.CommitteeLink) *committeeservice.CommitteeLinkWithReadonlyAttributes {
	uid := l.UID
	committeeUID := l.CommitteeUID
	name := l.Name
	url := l.URL
	createdAt := l.CreatedAt.UTC().Format(time.RFC3339)
	updatedAt := l.UpdatedAt.UTC().Format(time.RFC3339)

	res := &committeeservice.CommitteeLinkWithReadonlyAttributes{
		UID:          &uid,
		CommitteeUID: &committeeUID,
		FolderUID:    l.FolderUID,
		Name:         &name,
		URL:          &url,
		CreatedBy:    committeeUserToGoaPublicAuditUser(l.CreatedBy),
		UpdatedBy:    committeeUserToGoaPublicAuditUser(l.UpdatedBy),
		CreatedAt:    &createdAt,
		UpdatedAt:    &updatedAt,
	}
	if l.Description != "" {
		desc := l.Description
		res.Description = &desc
	}
	return res
}

// domainFolderToGoa converts a domain CommitteeLinkFolder to its Goa result type.
func domainFolderToGoa(f *model.CommitteeLinkFolder) *committeeservice.CommitteeLinkFolderWithReadonlyAttributes {
	uid := f.UID
	committeeUID := f.CommitteeUID
	name := f.Name
	createdAt := f.CreatedAt.UTC().Format(time.RFC3339)
	updatedAt := f.UpdatedAt.UTC().Format(time.RFC3339)

	res := &committeeservice.CommitteeLinkFolderWithReadonlyAttributes{
		UID:          &uid,
		CommitteeUID: &committeeUID,
		Name:         &name,
		CreatedBy:    committeeUserToGoaPublicAuditUser(f.CreatedBy),
		UpdatedBy:    committeeUserToGoaPublicAuditUser(f.UpdatedBy),
		CreatedAt:    &createdAt,
		UpdatedAt:    &updatedAt,
	}
	return res
}

// ─── Committee Document Endpoints ───

// UploadCommitteeDocument handles multipart file upload for a committee document.
func (s *committeeServicesrvc) UploadCommitteeDocument(ctx context.Context, p *committeeservice.UploadCommitteeDocumentPayload) (res *committeeservice.CommitteeDocumentWithReadonlyAttributes, err error) {
	slog.DebugContext(ctx, "committeeService.upload-committee-document", "committee_uid", p.UID)

	createdBy, updatedBy := s.stampAuditUsers(ctx)
	if createdBy == nil {
		return nil, errors.NewValidation("unable to determine user identity from token")
	}

	// Verify committee exists before attaching a document to it.
	if _, _, err := s.storage.GetBase(ctx, p.UID); err != nil {
		return nil, wrapError(ctx, err)
	}

	if p.FolderUID != nil {
		if _, _, err := s.linkReader.GetLinkFolder(ctx, p.UID, *p.FolderUID); err != nil {
			return nil, wrapError(ctx, errors.NewValidation("folder_uid does not exist or does not belong to this committee"))
		}
	}

	doc := &model.CommitteeDocument{
		CommitteeUID: p.UID,
		Name:         p.Name,
		CreatedBy:    createdBy,
		UpdatedBy:    updatedBy,
	}
	if p.Description != nil {
		doc.Description = *p.Description
	}
	if p.FolderUID != nil {
		doc.FolderUID = p.FolderUID
	}
	doc.FileName = p.FileName
	doc.ContentType = p.ContentType

	created, err := s.docWriter.UploadDocument(ctx, doc, p.File, p.XSync)
	if err != nil {
		return nil, wrapError(ctx, err)
	}
	return domainDocumentToGoa(created), nil
}

// GetCommitteeDocument returns metadata for a single committee document with an ETag.
func (s *committeeServicesrvc) GetCommitteeDocument(ctx context.Context, p *committeeservice.GetCommitteeDocumentPayload) (res *committeeservice.GetCommitteeDocumentResult, err error) {
	slog.DebugContext(ctx, "committeeService.get-committee-document", "committee_uid", p.UID, "document_uid", p.DocumentUID)

	doc, revision, err := s.docReader.GetDocumentMetadata(ctx, *p.UID, *p.DocumentUID)
	if err != nil {
		return nil, wrapError(ctx, err)
	}

	doc.CreatedBy, doc.UpdatedBy = s.normalizeAuditUsers(ctx, doc.CreatedBy, doc.UpdatedBy, "", "")

	revisionStr := fmt.Sprintf("%d", revision)
	return &committeeservice.GetCommitteeDocumentResult{
		CommitteeDocument: domainDocumentToGoa(doc),
		Etag:              &revisionStr,
	}, nil
}

// DownloadCommitteeDocument returns the raw file data for a committee document.
// The returned io.ReadCloser also implements io.WriterTo so it can set
// Content-Type and Content-Disposition headers before writing bytes to the
// http.ResponseWriter (Goa calls WriteTo after the empty EncodeResponse no-op).
func (s *committeeServicesrvc) DownloadCommitteeDocument(ctx context.Context, p *committeeservice.DownloadCommitteeDocumentPayload) (body io.ReadCloser, err error) {
	slog.DebugContext(ctx, "committeeService.download-committee-document", "committee_uid", p.UID, "document_uid", p.DocumentUID)

	doc, _, err := s.docReader.GetDocumentMetadata(ctx, *p.UID, *p.DocumentUID)
	if err != nil {
		return nil, wrapError(ctx, err)
	}

	fileData, err := s.docReader.GetDocumentFile(ctx, *p.DocumentUID)
	if err != nil {
		return nil, wrapError(ctx, err)
	}

	return &documentDownloadBody{
		data:        fileData,
		contentType: doc.ContentType,
		fileName:    doc.FileName,
	}, nil
}

// UpdateCommitteeDocument replaces a document's name, description and folder, using optimistic locking via If-Match.
// The uploaded file is not changed. The request carries all three: an omitted description clears it and an omitted
// folder_uid moves the document to the root, so moving a document is an update that names the target folder.
func (s *committeeServicesrvc) UpdateCommitteeDocument(ctx context.Context, p *committeeservice.UpdateCommitteeDocumentPayload) (res *committeeservice.CommitteeDocumentWithReadonlyAttributes, err error) {
	slog.DebugContext(ctx, "committeeService.update-committee-document", "committee_uid", p.UID, "document_uid", p.DocumentUID)

	revision, err := etagValidator(&p.IfMatch)
	if err != nil {
		return nil, wrapError(ctx, err)
	}

	_, updatedBy := s.stampAuditUsers(ctx)
	if updatedBy == nil {
		return nil, wrapError(ctx, errors.NewValidation("unable to determine user identity from token"))
	}

	// The folder is named in the request, not in the path, so one that does not exist is a bad request, as it is on
	// upload. Any other failure to look it up is not the caller's mistake and stays what it is.
	if p.FolderUID != nil && *p.FolderUID != "" {
		if _, _, err := s.linkReader.GetLinkFolder(ctx, p.UID, *p.FolderUID); err != nil {
			var notFound errors.NotFound
			if stderrors.As(err, &notFound) {
				return nil, wrapError(ctx, errors.NewValidation("folder_uid does not exist or does not belong to this committee"))
			}
			return nil, wrapError(ctx, err)
		}
	}

	doc := &model.CommitteeDocument{
		UID:          p.DocumentUID,
		CommitteeUID: p.UID,
		Name:         p.Name,
		FolderUID:    p.FolderUID,
		UpdatedBy:    updatedBy,
	}
	if p.Description != nil {
		doc.Description = *p.Description
	}

	updated, err := s.docWriter.UpdateDocument(ctx, doc, revision, p.XSync)
	if err != nil {
		return nil, wrapError(ctx, err)
	}

	updated.CreatedBy, updated.UpdatedBy = s.normalizeAuditUsers(ctx, updated.CreatedBy, updated.UpdatedBy, "", "")
	return domainDocumentToGoa(updated), nil
}

// DeleteCommitteeDocument deletes a committee document using optimistic locking via If-Match.
func (s *committeeServicesrvc) DeleteCommitteeDocument(ctx context.Context, p *committeeservice.DeleteCommitteeDocumentPayload) (err error) {
	slog.DebugContext(ctx, "committeeService.delete-committee-document", "committee_uid", p.UID, "document_uid", p.DocumentUID)

	revision, err := etagValidator(&p.IfMatch)
	if err != nil {
		return wrapError(ctx, err)
	}

	if err := s.docWriter.DeleteDocument(ctx, p.UID, p.DocumentUID, revision, p.XSync); err != nil {
		return wrapError(ctx, err)
	}
	return nil
}

// domainDocumentToGoa converts a domain CommitteeDocument to its Goa result type.
func domainDocumentToGoa(d *model.CommitteeDocument) *committeeservice.CommitteeDocumentWithReadonlyAttributes {
	uid := d.UID
	committeeUID := d.CommitteeUID
	name := d.Name
	fileName := d.FileName
	fileSize := d.FileSize
	contentType := d.ContentType
	createdAt := d.CreatedAt.UTC().Format(time.RFC3339)
	updatedAt := d.UpdatedAt.UTC().Format(time.RFC3339)

	res := &committeeservice.CommitteeDocumentWithReadonlyAttributes{
		UID:          &uid,
		CommitteeUID: &committeeUID,
		Name:         &name,
		FileName:     &fileName,
		FileSize:     &fileSize,
		ContentType:  &contentType,
		CreatedBy:    committeeUserToGoaPublicAuditUser(d.CreatedBy),
		UpdatedBy:    committeeUserToGoaPublicAuditUser(d.UpdatedBy),
		CreatedAt:    &createdAt,
		UpdatedAt:    &updatedAt,
	}
	if d.Description != "" {
		v := d.Description
		res.Description = &v
	}
	if d.FolderUID != nil {
		res.FolderUID = d.FolderUID
	}
	return res
}

// documentDownloadBody is an io.ReadCloser that also implements io.WriterTo.
// When Goa calls WriteTo(w) with the http.ResponseWriter, it sets the
// Content-Type and Content-Disposition headers before writing file bytes,
// ensuring headers are sent before the body without touching generated code.
type documentDownloadBody struct {
	data        []byte
	contentType string
	fileName    string
	offset      int
}

func (b *documentDownloadBody) Read(p []byte) (n int, err error) {
	if b.offset >= len(b.data) {
		return 0, io.EOF
	}
	n = copy(p, b.data[b.offset:])
	b.offset += n
	return n, nil
}

func (b *documentDownloadBody) Close() error { return nil }

func (b *documentDownloadBody) WriteTo(w io.Writer) (int64, error) {
	if hw, ok := w.(http.ResponseWriter); ok {
		if b.contentType != "" {
			hw.Header().Set("Content-Type", b.contentType)
		}
		if b.fileName != "" {
			// Sanitize filename for RFC 6266 compliance: replace characters
			// that could cause header injection or malformed headers.
			safeName := strings.Map(func(r rune) rune {
				if r == '"' || r == '\\' || r == '\n' || r == '\r' {
					return '_'
				}
				return r
			}, b.fileName)
			hw.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, safeName))
		}
	}
	n, err := w.Write(b.data)
	return int64(n), err
}
