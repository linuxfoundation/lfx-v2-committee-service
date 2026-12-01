// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package sync

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	jose "gopkg.in/go-jose/go-jose.v2"
	"gopkg.in/go-jose/go-jose.v2/jwt"
)

// signerFixture writes an owner-only signing key and serves its public key from
// a JWKS endpoint, as Heimdall publishes it.
func signerFixture(t *testing.T) (keyPath, jwksURL string, key *rsa.PrivateKey) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	keyPath = filepath.Join(t.TempDir(), "key.pem")
	require.NoError(t, os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}), 0o600))
	jwks := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &key.PublicKey, KeyID: "fixture-key", Algorithm: string(jose.PS256), Use: "sig"}}})
	}))
	t.Cleanup(jwks.Close)
	return keyPath, jwks.URL, key
}

// requireMintedFor checks a published envelope carries a token signed with key
// for principal and audience, with the key ID resolved from the JWKS.
func requireMintedFor(t *testing.T, data []byte, key *rsa.PrivateKey, principal, audience string) {
	t.Helper()
	var envelope struct {
		Headers map[string]string `json:"headers"`
	}
	require.NoError(t, json.Unmarshal(data, &envelope))
	bearer, ok := strings.CutPrefix(envelope.Headers["authorization"], "Bearer ")
	require.True(t, ok)
	parsed, err := jwt.ParseSigned(bearer)
	require.NoError(t, err)
	require.Equal(t, "fixture-key", parsed.Headers[0].KeyID)
	var claims struct {
		jwt.Claims
		Principal string `json:"principal"`
	}
	require.NoError(t, parsed.Claims(&key.PublicKey, &claims))
	require.Equal(t, principal, claims.Principal)
	require.Equal(t, principal, claims.Subject)
	require.Equal(t, jwt.Audience{audience}, claims.Audience)
}
