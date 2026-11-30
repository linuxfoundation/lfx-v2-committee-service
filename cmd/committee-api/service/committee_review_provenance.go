// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/linuxfoundation/lfx-v2-committee-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-committee-service/internal/domain/port"
	errs "github.com/linuxfoundation/lfx-v2-committee-service/pkg/errors"
)

// Only an actual change to a review field requires import authorization. A
// GET/PUT of unchanged settings must not create an attestation.
func reviewFieldsChanged(at, by *string, existing *model.CommitteeSettings) bool {
	if at != nil && (existing.LastReviewedAt == nil || *at != *existing.LastReviewedAt) {
		return true
	}
	return by != nil && (existing.LastReviewedBy == nil || *by != *existing.LastReviewedBy)
}

// The signed token, not caller-supplied settings fields, identifies a human
// reviewer. Human reviews use the dedicated action; settings PUT permits only
// an explicit historical import from the exact allowlisted machine principal.
func (s *committeeServicesrvc) resolveReviewWrite(ctx context.Context, token *string, sync, reviewAction bool, at, by *string) (*string, *string, error) {
	if token == nil || *token == "" {
		return nil, nil, errs.NewForbidden("verified reviewer identity is required")
	}
	verifier, ok := s.auth.(port.AuditAuthenticator)
	if !ok {
		return nil, nil, errs.NewForbidden("verified reviewer identity is required")
	}
	identity, err := verifier.ParseIdentity(ctx, *token, slog.Default())
	if err != nil || identity == nil || identity.Principal == "" || identity.Principal == "_anonymous" {
		return nil, nil, errs.NewForbidden("verified reviewer identity is required")
	}
	importPrincipal := os.Getenv("COMMITTEE_REVIEW_IMPORT_PRINCIPAL")
	if !reviewAction && sync && importPrincipal != "" && identity.Principal == importPrincipal &&
		strings.HasSuffix(identity.Principal, "@clients") && identity.Actor == nil {
		if by != nil && *by == "" && at == nil {
			return nil, by, nil // Trusted clear marker, handled by the writer.
		}
		if at == nil || by == nil || strings.TrimSpace(*by) == "" || strings.Contains(*by, "@") {
			return nil, nil, errs.NewValidation("review import requires a timestamp and LF username")
		}
		if _, parseErr := time.Parse(time.RFC3339Nano, *at); parseErr != nil {
			return nil, nil, errs.NewValidation("review import timestamp must be RFC3339")
		}
		return at, by, nil
	}
	if !reviewAction {
		return nil, nil, errs.NewForbidden("record reviews through the dedicated action")
	}
	if strings.HasSuffix(identity.Principal, "@clients") || identity.Email == "" ||
		(identity.Actor != nil && identity.Actor.Username != identity.Principal) {
		return nil, nil, errs.NewForbidden("a human reviewer must attest as themselves")
	}
	stamp := time.Now().UTC().Format(time.RFC3339Nano)
	reviewer := identity.Principal
	return &stamp, &reviewer, nil
}
