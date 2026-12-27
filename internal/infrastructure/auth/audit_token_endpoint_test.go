// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package auth

import (
	"context"
	"crypto/rsa"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	jose "gopkg.in/go-jose/go-jose.v2"
	"gopkg.in/go-jose/go-jose.v2/jwt"
)

// fakeTokenRule stands in for the Heimdall token rule: it requires the
// service-account bearer and signs a service token the way Heimdall would.
type fakeTokenRule struct {
	mu        sync.Mutex
	key       *rsa.PrivateKey
	keyID     string
	principal string
	audience  string
	saToken   string
	status    int
	requests  int
	header    string
	lifetime  time.Duration
	// reuse serves the last minted token again, as Heimdall's finalizer cache does.
	reuse bool
	last  string
}

func (f *fakeTokenRule) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests++
	if r.Method != http.MethodPost || r.Header.Get("Authorization") != "Bearer "+f.saToken {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	if f.status != 0 {
		w.WriteHeader(f.status)
		return
	}
	if f.header == "none" {
		return
	}
	if f.header != "" {
		w.Header().Set("Authorization", f.header)
		return
	}
	if f.reuse && f.last != "" {
		w.Header().Set("Authorization", "Bearer "+f.last)
		return
	}
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.PS256, Key: f.key}, (&jose.SignerOptions{}).WithType("JWT").WithHeader("kid", f.keyID))
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	now := time.Now()
	lifetime := f.lifetime
	if lifetime == 0 {
		lifetime = 5 * time.Minute
	}
	token, err := jwt.Signed(signer).Claims(jwt.Claims{
		Issuer: defaultIssuer, Subject: f.principal, ID: uuid.NewString(),
		IssuedAt: jwt.NewNumericDate(now), NotBefore: jwt.NewNumericDate(now), Expiry: jwt.NewNumericDate(now.Add(lifetime)),
	}).Claims(map[string]any{"aud": f.audience, "principal": f.principal}).CompactSerialize()
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	f.last = token
	w.Header().Set("Authorization", "Bearer "+token)
}

type tokenEndpointFixture struct {
	jwks   *signerJWKS
	rule   *fakeTokenRule
	server *httptest.Server
	saPath string
}

func newTokenEndpointFixture(t *testing.T, principal, audience string) *tokenEndpointFixture {
	t.Helper()
	jwks := newSignerJWKS(t)
	key := newSigningKey(t)
	jwks.publish("heimdall-key", key)
	rule := &fakeTokenRule{key: key, keyID: "heimdall-key", principal: principal, audience: audience, saToken: "sa-token"}
	server := httptest.NewServer(rule)
	t.Cleanup(server.Close)
	saPath := filepath.Join(t.TempDir(), "token")
	require.NoError(t, os.WriteFile(saPath, []byte("sa-token\n"), 0o600))
	return &tokenEndpointFixture{jwks: jwks, rule: rule, server: server, saPath: saPath}
}

func TestNewAuditTokenEndpointSource(t *testing.T) {
	jwks := newSignerJWKS(t)
	saPath := filepath.Join(t.TempDir(), "token")
	for _, tc := range []struct {
		name, tokenURL, saPath, principal, audience, jwks string
		wantErr                                           bool
	}{
		{name: "valid", tokenURL: "https://heimdall.example.com/internal/service-token", saPath: saPath, principal: "committee-relay@clients", audience: "lfx-v2-indexer-service", jwks: jwks.URL},
		{name: "empty service-account token path", tokenURL: "https://heimdall.example.com/t", principal: "committee-relay@clients", audience: "lfx-v2-indexer-service", jwks: jwks.URL, wantErr: true},
		{name: "empty URL", saPath: saPath, principal: "committee-relay@clients", audience: "lfx-v2-indexer-service", jwks: jwks.URL, wantErr: true},
		{name: "not a URL", tokenURL: "not-a-url", saPath: saPath, principal: "committee-relay@clients", audience: "lfx-v2-indexer-service", jwks: jwks.URL, wantErr: true},
		{name: "credentialed URL", tokenURL: (&url.URL{Scheme: "https", Host: "heimdall.example.com", Path: "/t", User: url.UserPassword("user", "private-marker")}).String(), saPath: saPath, principal: "committee-relay@clients", audience: "lfx-v2-indexer-service", jwks: jwks.URL, wantErr: true},
		{name: "unsupported scheme", tokenURL: "ftp://heimdall.example.com/t", saPath: saPath, principal: "committee-relay@clients", audience: "lfx-v2-indexer-service", jwks: jwks.URL, wantErr: true},
		{name: "user principal", tokenURL: "https://heimdall.example.com/t", saPath: saPath, principal: "first-last", audience: "lfx-v2-indexer-service", jwks: jwks.URL, wantErr: true},
		{name: "missing audience", tokenURL: "https://heimdall.example.com/t", saPath: saPath, principal: "committee-relay@clients", jwks: jwks.URL, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source, err := NewAuditTokenEndpointSource(tc.tokenURL, tc.saPath, tc.principal, tc.audience, tc.jwks)
			if tc.wantErr {
				require.Error(t, err)
				require.NotContains(t, err.Error(), "private-marker")
				return
			}
			require.NoError(t, err)
			require.NotNil(t, source)
		})
	}
}

func TestAuditTokenEndpointSource_Authorization(t *testing.T) {
	const principal, audience = "committee-relay@clients", "lfx-v2-indexer-service"
	newSource := func(t *testing.T, f *tokenEndpointFixture) *AuditTokenEndpointSource {
		t.Helper()
		source, err := NewAuditTokenEndpointSource(f.server.URL, f.saPath, principal, audience, f.jwks.URL)
		require.NoError(t, err)
		return source
	}

	t.Run("returns a verified token for the relay", func(t *testing.T) {
		f := newTokenEndpointFixture(t, principal, audience)
		bearer, err := newSource(t, f).Authorization(context.Background())
		require.NoError(t, err)
		gotPrincipal, claims, kid := relayIdentity(t, f.jwks.URL, bearer)
		require.Equal(t, principal, gotPrincipal)
		require.Equal(t, audience, claims["aud"])
		require.Equal(t, "heimdall-key", kid)
	})

	t.Run("reuses the token until a minute before expiry", func(t *testing.T) {
		f := newTokenEndpointFixture(t, principal, audience)
		source := newSource(t, f)
		first, err := source.Authorization(context.Background())
		require.NoError(t, err)
		again, err := source.Authorization(context.Background())
		require.NoError(t, err)
		require.Equal(t, first, again)
		require.Equal(t, 1, f.rule.requests)

		source.now = func() time.Time { return time.Now().Add(4*time.Minute + 30*time.Second) }
		_, err = source.Authorization(context.Background())
		require.NoError(t, err)
		require.Equal(t, 2, f.rule.requests, "a token inside the renewal window is replaced")
	})

	t.Run("an unchanged cached token is not refetched on every call near expiry", func(t *testing.T) {
		f := newTokenEndpointFixture(t, principal, audience)
		f.rule.reuse = true
		source := newSource(t, f)
		// 50s left: inside the renewal window, but still valid.
		clock := time.Now().Add(4*time.Minute + 10*time.Second)
		source.now = func() time.Time { return clock }
		first, err := source.Authorization(context.Background())
		require.NoError(t, err)
		again, err := source.Authorization(context.Background())
		require.NoError(t, err)
		require.Equal(t, first, again)
		require.Equal(t, 2, f.rule.requests, "the unchanged token is accepted once")
		for i := 0; i < 3; i++ {
			_, err = source.Authorization(context.Background())
			require.NoError(t, err)
		}
		require.Equal(t, 2, f.rule.requests, "no refetch within the throttle interval")

		clock = clock.Add(6 * time.Second)
		_, err = source.Authorization(context.Background())
		require.NoError(t, err)
		require.Equal(t, 3, f.rule.requests, "refetch resumes after the interval")

		clock = time.Now().Add(4*time.Minute + 55*time.Second)
		_, err = source.Authorization(context.Background())
		require.NoError(t, err)
		require.Equal(t, 4, f.rule.requests, "a token about to expire is always refetched")
	})

	t.Run("rereads the rotated service-account token", func(t *testing.T) {
		f := newTokenEndpointFixture(t, principal, audience)
		source := newSource(t, f)
		_, err := source.Authorization(context.Background())
		require.NoError(t, err)
		source.now = func() time.Time { return time.Now().Add(10 * time.Minute) }
		f.rule.mu.Lock()
		f.rule.saToken = "rotated"
		f.rule.mu.Unlock()
		require.NoError(t, os.WriteFile(f.saPath, []byte("rotated"), 0o600))
		_, err = source.Authorization(context.Background())
		require.NoError(t, err)
		require.Equal(t, 2, f.rule.requests, "the renewal presented the rotated token")
	})

	for _, tc := range []struct {
		name    string
		prepare func(t *testing.T, f *tokenEndpointFixture)
		wantErr string
	}{
		{"token for another principal", func(t *testing.T, f *tokenEndpointFixture) { f.rule.principal = "other@clients" }, "verification failed"},
		{"token for another audience", func(t *testing.T, f *tokenEndpointFixture) { f.rule.audience = "some-other-service" }, "verification failed"},
		{"token signed by an unpublished key", func(t *testing.T, f *tokenEndpointFixture) { f.rule.key = newSigningKey(t) }, "verification failed"},
		{"rule denies the caller", func(t *testing.T, f *tokenEndpointFixture) { f.rule.status = http.StatusForbidden }, "unavailable"},
		{"rule returns no token", func(t *testing.T, f *tokenEndpointFixture) { f.rule.header = "none" }, "invalid audit service credential"},
		{"rule returns garbage", func(t *testing.T, f *tokenEndpointFixture) { f.rule.header = "Bearer private-marker" }, "invalid audit service credential"},
		{"service-account token rejected", func(t *testing.T, f *tokenEndpointFixture) { f.rule.saToken = "different" }, "unavailable"},
		{"service-account token file missing", func(t *testing.T, f *tokenEndpointFixture) { require.NoError(t, os.Remove(f.saPath)) }, "unavailable"},
		{"service-account token file empty", func(t *testing.T, f *tokenEndpointFixture) { require.NoError(t, os.WriteFile(f.saPath, nil, 0o600)) }, "invalid audit service-account token"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newTokenEndpointFixture(t, principal, audience)
			tc.prepare(t, f)
			_, err := newSource(t, f).Authorization(context.Background())
			require.ErrorContains(t, err, tc.wantErr)
			require.NotContains(t, err.Error(), "private-marker")
			require.NotContains(t, err.Error(), "sa-token")
		})
	}

	t.Run("a redirect is not followed", func(t *testing.T) {
		f := newTokenEndpointFixture(t, principal, audience)
		var leaked bool
		other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			leaked = true
			w.WriteHeader(http.StatusOK)
		}))
		t.Cleanup(other.Close)
		redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, other.URL, http.StatusTemporaryRedirect)
		}))
		t.Cleanup(redirect.Close)
		source, err := NewAuditTokenEndpointSource(redirect.URL, f.saPath, principal, audience, f.jwks.URL)
		require.NoError(t, err)
		_, err = source.Authorization(context.Background())
		require.ErrorContains(t, err, "unavailable")
		require.False(t, leaked, "the redirect target must never be contacted")
	})

	t.Run("a canceled context does not read the service-account token", func(t *testing.T) {
		f := newTokenEndpointFixture(t, principal, audience)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err := newSource(t, f).Authorization(ctx)
		require.ErrorContains(t, err, "unavailable")
		require.Zero(t, f.rule.requests)
	})

	t.Run("JWKS unavailable", func(t *testing.T) {
		f := newTokenEndpointFixture(t, principal, audience)
		f.jwks.mu.Lock()
		f.jwks.down = true
		f.jwks.mu.Unlock()
		_, err := newSource(t, f).Authorization(context.Background())
		require.ErrorContains(t, err, "verification failed")
	})

	t.Run("an expired token is rejected", func(t *testing.T) {
		f := newTokenEndpointFixture(t, principal, audience)
		f.rule.lifetime = -time.Hour
		_, err := newSource(t, f).Authorization(context.Background())
		require.ErrorContains(t, err, "verification failed")
	})
}
