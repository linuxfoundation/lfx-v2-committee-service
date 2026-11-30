// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	committeeservice "github.com/linuxfoundation/lfx-v2-committee-service/gen/committee_service"
	committeeserver "github.com/linuxfoundation/lfx-v2-committee-service/gen/http/committee_service/server"
	"github.com/linuxfoundation/lfx-v2-committee-service/internal/domain/model"
	committeeusecase "github.com/linuxfoundation/lfx-v2-committee-service/internal/service"
	"github.com/linuxfoundation/lfx-v2-committee-service/pkg/constants"
	errs "github.com/linuxfoundation/lfx-v2-committee-service/pkg/errors"
	goahttp "goa.design/goa/v3/http"
)

type reviewTestAuthenticator struct{ identity *model.AuthenticatedIdentity }

type reviewSettingsReader struct {
	committeeusecase.CommitteeReader
	current *model.CommitteeSettings
}

func (r reviewSettingsReader) GetSettings(context.Context, string) (*model.CommitteeSettings, uint64, error) {
	return r.current, 1, nil
}

type reviewSettingsWriter struct {
	committeeusecase.CommitteeWriter
	written      *model.CommitteeSettings
	reviewAction bool
}

func (w *reviewSettingsWriter) UpdateSettings(ctx context.Context, settings *model.CommitteeSettings, _ uint64, _ bool) (*model.CommitteeSettings, error) {
	w.written = settings
	w.reviewAction, _ = ctx.Value(constants.ReviewActionContextID).(bool)
	return settings, nil
}

func (a reviewTestAuthenticator) ParsePrincipal(_ context.Context, _ string, _ *slog.Logger) (string, string, error) {
	return a.identity.Principal, a.identity.Email, nil
}

func TestCreateCommitteeRejectsReviewMetadata(t *testing.T) {
	s := &committeeServicesrvc{}
	for _, payload := range []*committeeservice.CreateCommitteePayload{
		{LastReviewedAt: stringPtr("2026-01-01T00:00:00Z")},
		{LastReviewedBy: stringPtr("first-last")},
	} {
		if _, err := s.CreateCommittee(context.Background(), payload); err == nil {
			t.Error("committee creation must not accept caller-controlled review metadata")
		}
	}
}

func (a reviewTestAuthenticator) ParseIdentity(_ context.Context, _ string, _ *slog.Logger) (*model.AuthenticatedIdentity, error) {
	return a.identity, nil
}

func TestReviewFieldsChanged(t *testing.T) {
	current := &model.CommitteeSettings{LastReviewedAt: stringPtr("2026-01-01T00:00:00Z"), LastReviewedBy: stringPtr("first-last")}
	for _, tc := range []struct {
		name   string
		at, by *string
		want   bool
	}{
		{"omitted", nil, nil, false},
		{"unchanged", stringPtr("2026-01-01T00:00:00Z"), stringPtr("first-last"), false},
		{"new time", stringPtr("2026-01-02T00:00:00Z"), nil, true},
		{"new reviewer", nil, stringPtr("other-user"), true},
		{"trusted clear", nil, stringPtr(""), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := reviewFieldsChanged(tc.at, tc.by, current); got != tc.want {
				t.Errorf("reviewFieldsChanged = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestResolveReviewWrite(t *testing.T) {
	t.Setenv("COMMITTEE_REVIEW_IMPORT_PRINCIPAL", "v1_sync_helper@clients")
	for _, tc := range []struct {
		name         string
		identity     model.AuthenticatedIdentity
		sync         bool
		reviewAction bool
		at, by       *string
		wantBy       string
		wantAt       string
		wantClear    bool
		wantError    bool
	}{
		{name: "review action stamps human", identity: model.AuthenticatedIdentity{Principal: "first-last", Email: "first.last@example.com"}, reviewAction: true, wantBy: "first-last"},
		{name: "human settings import forbidden", identity: model.AuthenticatedIdentity{Principal: "first-last", Email: "first.last@example.com"}, at: stringPtr("2099-01-01T00:00:00Z"), by: stringPtr("other-user"), wantError: true},
		{name: "trusted historical import", identity: model.AuthenticatedIdentity{Principal: "v1_sync_helper@clients"}, sync: true, at: stringPtr("2026-01-01T00:00:00Z"), by: stringPtr("name with spaces"), wantAt: "2026-01-01T00:00:00Z", wantBy: "name with spaces"},
		{name: "trusted clear", identity: model.AuthenticatedIdentity{Principal: "v1_sync_helper@clients"}, sync: true, by: stringPtr(""), wantClear: true},
		{name: "unmarked machine import", identity: model.AuthenticatedIdentity{Principal: "v1_sync_helper@clients"}, by: stringPtr("other-user"), wantError: true},
		{name: "other machine import", identity: model.AuthenticatedIdentity{Principal: "other@clients"}, sync: true, at: stringPtr("2026-01-01T00:00:00Z"), by: stringPtr("other-user"), wantError: true},
		{name: "delegated human review", identity: model.AuthenticatedIdentity{Principal: "target-user", Email: "target@example.com", Actor: &model.AuthenticatedActor{Username: "first-last"}}, reviewAction: true, wantError: true},
		{name: "human cannot clear", identity: model.AuthenticatedIdentity{Principal: "first-last", Email: "first.last@example.com"}, by: stringPtr(""), wantError: true},
		{name: "import missing timestamp", identity: model.AuthenticatedIdentity{Principal: "v1_sync_helper@clients"}, sync: true, by: stringPtr("first-last"), wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &committeeServicesrvc{auth: reviewTestAuthenticator{identity: &tc.identity}}
			at, by, err := s.resolveReviewWrite(context.Background(), stringPtr("verified-token"), tc.sync, tc.reviewAction, tc.at, tc.by)
			if (err != nil) != tc.wantError {
				t.Fatalf("error = %v, want error %v", err, tc.wantError)
			}
			if tc.wantError {
				return
			}
			if tc.wantClear {
				if at != nil || by == nil || *by != "" {
					t.Fatalf("clear marker = (%v, %v)", at, by)
				}
				return
			}
			if by == nil || *by != tc.wantBy || at == nil {
				t.Fatalf("review = (%v, %v), want reviewer %q", at, by, tc.wantBy)
			}
			if tc.wantAt != "" {
				if *at != tc.wantAt {
					t.Errorf("timestamp = %q, want %q", *at, tc.wantAt)
				}
			} else if stamp, parseErr := time.Parse(time.RFC3339Nano, *at); parseErr != nil || time.Since(stamp) > time.Second {
				t.Errorf("human review was not stamped at the current time: %q, %v", *at, parseErr)
			}
		})
	}
}

func TestUpdateCommitteeSettingsReviewerProvenance(t *testing.T) {
	t.Setenv("COMMITTEE_REVIEW_IMPORT_PRINCIPAL", "v1_sync_helper@clients")
	for _, tc := range []struct {
		name      string
		principal string
		email     string
		sync      bool
		wantAt    string
		wantBy    string
		existing  *model.CommitteeSettings
		requestAt *string
		requestBy *string
		wantError bool
		staleETag bool
	}{
		{name: "human cannot attest through settings", principal: "first-last", email: "first.last@example.com", requestAt: stringPtr("2026-01-01T00:00:00Z"), requestBy: stringPtr("other-user"), wantError: true},
		{name: "trusted importer retains v1 attribution", principal: "v1_sync_helper@clients", sync: true, requestAt: stringPtr("2026-01-01T00:00:00Z"), requestBy: stringPtr("other-user"), wantAt: "2026-01-01T00:00:00Z", wantBy: "other-user"},
		{name: "empty reviewer cannot bypass import authorization", principal: "first-last", email: "first.last@example.com", existing: &model.CommitteeSettings{UID: "committee-uid", LastReviewedAt: stringPtr("2026-01-01T00:00:00Z"), LastReviewedBy: stringPtr("")}, requestBy: stringPtr(""), wantError: true},
		{name: "stale snapshot cannot exempt old review", principal: "first-last", email: "first.last@example.com", existing: &model.CommitteeSettings{UID: "committee-uid", LastReviewedAt: stringPtr("2026-01-01T00:00:00Z"), LastReviewedBy: stringPtr("first-last")}, requestAt: stringPtr("2026-01-01T00:00:00Z"), requestBy: stringPtr("first-last"), staleETag: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writer := &reviewSettingsWriter{}
			existing := tc.existing
			if existing == nil {
				existing = &model.CommitteeSettings{UID: "committee-uid"}
			}
			svc := &committeeServicesrvc{
				auth:                        reviewTestAuthenticator{identity: &model.AuthenticatedIdentity{Principal: tc.principal, Email: tc.email}},
				committeeReaderOrchestrator: reviewSettingsReader{current: existing},
				committeeWriterOrchestrator: writer,
				userReader:                  newMockUserReader(),
			}
			uid, etag, token := "committee-uid", "1", "verified-token"
			if tc.staleETag {
				etag = "2" // Request anticipates the revision after an intervening review.
			}
			_, err := svc.UpdateCommitteeSettings(context.Background(), &committeeservice.UpdateCommitteeSettingsPayload{
				UID: &uid, IfMatch: &etag, BearerToken: &token, XSync: tc.sync,
				LastReviewedAt: tc.requestAt, LastReviewedBy: tc.requestBy,
			})
			if tc.staleETag {
				var conflict *committeeservice.ConflictError
				if !errors.As(err, &conflict) || writer.written != nil {
					t.Fatalf("expected Conflict before comparing old review fields, got err=%v written=%v", err, writer.written)
				}
				return
			}
			if tc.wantError {
				var forbidden *committeeservice.ForbiddenError
				if !errors.As(err, &forbidden) || writer.written != nil {
					t.Fatalf("expected Forbidden before writing, got err=%v written=%v", err, writer.written)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if writer.written == nil || writer.written.LastReviewedBy == nil || *writer.written.LastReviewedBy != tc.wantBy {
				t.Fatalf("stored reviewer = %v, want %q", writer.written, tc.wantBy)
			}
			if tc.wantAt != "" && *writer.written.LastReviewedAt != tc.wantAt {
				t.Errorf("stored timestamp = %q, want %q", *writer.written.LastReviewedAt, tc.wantAt)
			}
		})
	}
}

func TestRecordCommitteeReview(t *testing.T) {
	t.Setenv("STORAGE_MODE", "postgres")
	t.Setenv("COMMITTEE_AUDIT_ENABLED", "true")
	writer := &reviewSettingsWriter{}
	svc := &committeeServicesrvc{
		auth:                        reviewTestAuthenticator{identity: &model.AuthenticatedIdentity{Principal: "first-last", Email: "first.last@example.com"}},
		committeeReaderOrchestrator: reviewSettingsReader{current: &model.CommitteeSettings{UID: "committee-uid", LastReviewedBy: stringPtr("prior-reviewer")}},
		committeeWriterOrchestrator: writer,
	}
	uid, etag, token := "committee-uid", "1", "verified-token"
	_, err := svc.RecordCommitteeReview(context.Background(), &committeeservice.RecordCommitteeReviewPayload{
		UID: &uid, IfMatch: &etag, BearerToken: &token,
	})
	if err != nil {
		t.Fatal(err)
	}
	if writer.written == nil || writer.written.LastReviewedBy == nil || *writer.written.LastReviewedBy != "first-last" || writer.written.LastReviewedAt == nil {
		t.Fatalf("dedicated action did not stamp the verified human: %v", writer.written)
	}
	if !writer.reviewAction {
		t.Fatal("dedicated action must mark the audited storage mutation for durable delivery")
	}
	stamp, err := time.Parse(time.RFC3339Nano, *writer.written.LastReviewedAt)
	if err != nil || time.Since(stamp) > time.Second {
		t.Errorf("unexpected review time: %q, err=%v", *writer.written.LastReviewedAt, err)
	}
}

func TestRecordCommitteeReviewRejectsStaleSnapshot(t *testing.T) {
	t.Setenv("STORAGE_MODE", "postgres")
	t.Setenv("COMMITTEE_AUDIT_ENABLED", "true")
	writer := &reviewSettingsWriter{}
	svc := &committeeServicesrvc{
		auth:                        reviewTestAuthenticator{identity: &model.AuthenticatedIdentity{Principal: "first-last", Email: "first.last@example.com"}},
		committeeReaderOrchestrator: reviewSettingsReader{current: &model.CommitteeSettings{UID: "committee-uid"}},
		committeeWriterOrchestrator: writer,
	}
	// The snapshot is revision 1; the request anticipates a concurrent revision 2.
	uid, etag, token := "committee-uid", "2", "verified-token"
	_, err := svc.RecordCommitteeReview(context.Background(), &committeeservice.RecordCommitteeReviewPayload{
		UID: &uid, IfMatch: &etag, BearerToken: &token,
	})
	var conflict *committeeservice.ConflictError
	if !errors.As(err, &conflict) || writer.written != nil {
		t.Fatalf("expected Conflict before cloning a stale snapshot, got err=%v written=%v", err, writer.written)
	}
}

func TestRecordCommitteeReviewRequiresAuditedPostgres(t *testing.T) {
	for _, tc := range []struct {
		mode, audit string
	}{
		{mode: "kv", audit: "true"},
		{mode: "dual", audit: "true"},
		{mode: "postgres", audit: "false"},
	} {
		t.Run(tc.mode+"/"+tc.audit, func(t *testing.T) {
			t.Setenv("STORAGE_MODE", tc.mode)
			t.Setenv("COMMITTEE_AUDIT_ENABLED", tc.audit)
			svc := &committeeServicesrvc{}
			_, err := svc.RecordCommitteeReview(context.Background(), &committeeservice.RecordCommitteeReviewPayload{})
			var unavailable *committeeservice.ServiceUnavailableError
			if !errors.As(err, &unavailable) {
				t.Errorf("record review without durable storage: got %v, want service unavailable", err)
			}
		})
	}
}

func TestUpdateCommitteeSettingsForbiddenHTTPResponse(t *testing.T) {
	rec := httptest.NewRecorder()
	encode := committeeserver.EncodeUpdateCommitteeSettingsError(goahttp.ResponseEncoder, nil)
	if err := encode(context.Background(), rec, wrapError(context.Background(), errs.NewForbidden("trusted import required"))); err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusForbidden {
		t.Errorf("HTTP status = %d, want 403", rec.Code)
	}
}
