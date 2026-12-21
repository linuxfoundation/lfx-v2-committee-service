// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package auth

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/linuxfoundation/lfx-v2-committee-service/internal/domain/model"
	errs "github.com/linuxfoundation/lfx-v2-committee-service/pkg/errors"
)

const (
	auditTokenRenewal = time.Minute
	// Heimdall serves its cached JWT until shortly before expiry, so inside the
	// renewal window an unchanged token is reused and asked for again only after
	// auditTokenRefetchInterval, never once it has less than auditTokenMinValidity left.
	auditTokenRefetchInterval = 5 * time.Second
	auditTokenMinValidity     = 10 * time.Second
	auditTokenHTTPTimeout     = 5 * time.Second
	auditTokenMaxSATokenLen   = 16 << 10
)

// AuditTokenEndpointSource obtains the relay's service bearer from a Heimdall
// token rule. The relay authenticates with its projected Kubernetes
// service-account token; Heimdall maps that subject to the service principal
// and audience in its policy table and returns a signed Heimdall token. The
// relay never holds a signing key. Every token passes the same signature,
// audience, expiry and principal checks as a file credential.
type AuditTokenEndpointSource struct {
	principal   string
	audience    string
	jwksURL     string
	tokenURL    string
	saTokenPath string
	auth        *JWTAuth
	client      *http.Client
	now         func() time.Time

	mu           sync.Mutex
	token        string
	expires      time.Time
	refetchAfter time.Time
}

// LogValue and String never expose a cached token if the source is logged.
func (s *AuditTokenEndpointSource) LogValue() slog.Value {
	return slog.StringValue("[audit token endpoint]")
}

func (s *AuditTokenEndpointSource) String() string { return "[audit token endpoint]" }

// NewAuditTokenEndpointSource configures the token-rule client. tokenURL is the
// Heimdall token route and saTokenPath the projected service-account token file.
// The service-account token is sent as a bearer, so tokenURL must be a trusted
// in-cluster or TLS endpoint; its audience is only useful to Heimdall.
func NewAuditTokenEndpointSource(tokenURL, saTokenPath, principal, audience, jwksURL string) (*AuditTokenEndpointSource, error) {
	if strings.TrimSpace(saTokenPath) == "" {
		return nil, errs.NewValidation("audit dispatch requires a token URL, service-account token file, service principal, audience and JWKS URL")
	}
	parsed, err := url.Parse(tokenURL)
	if err != nil || parsed.Hostname() == "" || parsed.User != nil ||
		(parsed.Scheme != "http" && parsed.Scheme != "https") {
		return nil, errs.NewValidation("audit dispatch requires a valid HTTP(S) token URL without credentials")
	}
	auth, err := newAuditVerifier(principal, audience, jwksURL)
	if err != nil {
		return nil, err
	}
	return &AuditTokenEndpointSource{principal: principal, audience: audience, jwksURL: jwksURL,
		tokenURL: tokenURL, saTokenPath: saTokenPath, auth: auth,
		client: &http.Client{
			Timeout: auditTokenHTTPTimeout,
			// A redirect must never carry the service-account token elsewhere.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}, now: time.Now}, nil
}

// Authorization returns a valid service bearer for the configured principal,
// requesting a new one when the cached token is near expiry. Each request rereads
// the service-account token, which the kubelet rotates. The lock is held across
// the request on purpose: the relay is the only caller and one fetch should
// serve concurrent callers, as in AuditSigningSource.
func (s *AuditTokenEndpointSource) Authorization(ctx context.Context) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	if s.token != "" {
		if now.Add(auditTokenRenewal).Before(s.expires) {
			return "Bearer " + s.token, nil
		}
		if now.Before(s.refetchAfter) && now.Add(auditTokenMinValidity).Before(s.expires) {
			return "Bearer " + s.token, nil
		}
	}
	token, err := s.fetch(ctx)
	if err != nil {
		return "", err
	}
	identity, ok := s.verify(ctx, token)
	if !ok {
		// The verifier caches Heimdall's keys, which may predate a rotation:
		// retry once with a fresh one before failing.
		if auth, err := newAuditVerifier(s.principal, s.audience, s.jwksURL); err == nil {
			s.auth = auth
		}
		if identity, ok = s.verify(ctx, token); !ok {
			return "", errs.NewServiceUnavailable("audit service credential verification failed")
		}
	}
	s.refetchAfter = time.Time{}
	if token == s.token {
		s.refetchAfter = now.Add(auditTokenRefetchInterval)
	}
	s.token, s.expires = token, identity.ExpiresAt
	return "Bearer " + token, nil
}

func (s *AuditTokenEndpointSource) verify(ctx context.Context, token string) (*model.AuthenticatedIdentity, bool) {
	identity, err := s.auth.ParseIdentity(ctx, token, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil || identity.Principal != s.principal || identity.ExpiresAt.IsZero() {
		return nil, false
	}
	return identity, true
}

// fetch exchanges the service-account token for a Heimdall service token.
// Errors never include either token, the response body or the URL.
func (s *AuditTokenEndpointSource) fetch(ctx context.Context) (string, error) {
	saToken, err := readAuditSAToken(ctx, s.saTokenPath)
	if err != nil {
		return "", err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, s.tokenURL, nil)
	if err != nil {
		return "", errs.NewServiceUnavailable("audit service credential is unavailable")
	}
	request.Header.Set("Authorization", "Bearer "+saToken)
	response, err := s.client.Do(request)
	if err != nil {
		return "", errs.NewServiceUnavailable("audit service credential is unavailable")
	}
	defer func() { _ = response.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 1<<16))
	if response.StatusCode != http.StatusOK {
		return "", errs.NewServiceUnavailable("audit service credential is unavailable")
	}
	token := strings.TrimSpace(response.Header.Get("Authorization"))
	token = strings.TrimPrefix(token, "Bearer ")
	if strings.Count(token, ".") != 2 || strings.ContainsAny(token, " \r\n\t") ||
		len("Bearer "+token) > model.CommitteeAuditMaxAuthorizationBytes {
		return "", errs.NewServiceUnavailable("invalid audit service credential")
	}
	return token, nil
}

// readAuditSAToken reads the projected service-account token. Errors never
// include the path or token material.
func readAuditSAToken(ctx context.Context, path string) (string, error) {
	if ctx.Err() != nil {
		return "", errs.NewServiceUnavailable("audit service-account token is unavailable")
	}
	file, err := os.Open(path)
	if err != nil {
		return "", errs.NewServiceUnavailable("audit service-account token is unavailable")
	}
	defer func() { _ = file.Close() }()
	data, err := io.ReadAll(io.LimitReader(file, auditTokenMaxSATokenLen+1))
	token := strings.TrimSpace(string(data))
	if err != nil || len(data) > auditTokenMaxSATokenLen || token == "" || strings.ContainsAny(token, " \r\n\t") {
		return "", errs.NewServiceUnavailable("invalid audit service-account token")
	}
	return token, nil
}
