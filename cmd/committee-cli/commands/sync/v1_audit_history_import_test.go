// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package sync

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/require"

	"github.com/linuxfoundation/lfx-v2-committee-service/cmd/committee-cli/commands"
	"github.com/linuxfoundation/lfx-v2-committee-service/cmd/committee-cli/commands/v1auditimport/v1auditimporttest"
	"github.com/linuxfoundation/lfx-v2-committee-service/internal/infrastructure/nats/natstest"
	"github.com/linuxfoundation/lfx-v2-committee-service/internal/service"
)

func TestV1AuditHistoryImportSubcommand(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	eventsPath, events := v1auditimporttest.WriteEvents(t, dir)
	statePath := filepath.Join(dir, "state.ndjson")
	tokenPath := filepath.Join(dir, "token")
	require.NoError(t, os.WriteFile(tokenPath, []byte("test-token\n"), 0600))

	client := natstest.NewClient(t)
	js, err := client.JetStream()
	require.NoError(t, err)
	stream, err := js.CreateStream(ctx, jetstream.StreamConfig{Name: "index-events", Subjects: []string{"lfx.index.>"}})
	require.NoError(t, err)

	run := func(args ...string) (*service.V1AuditDispatchReport, error) {
		var out, logs bytes.Buffer
		logger := slog.New(slog.NewJSONHandler(&logs, nil))
		err := (&v1AuditHistoryImportSubcommand{output: &out, logger: logger}).Run(ctx, commands.RunContext{Args: args, JetStream: client.JetStream})
		require.Zero(t, out.Len(), "the summary is a log line, not separate output")
		if logs.Len() == 0 {
			return nil, err
		}
		// One log line, whose fields are the report's.
		require.Equal(t, 1, bytes.Count(logs.Bytes(), []byte("\n")))
		require.Contains(t, logs.String(), `"msg":"v1-audit-history-import complete"`)
		require.Contains(t, logs.String(), `"failed":false`)
		var report service.V1AuditDispatchReport
		require.NoError(t, json.Unmarshal(logs.Bytes(), &report))
		return &report, err
	}
	base := []string{"--events", eventsPath, "--state", statePath}

	t.Run("preview sends and writes nothing", func(t *testing.T) {
		report, err := run(base...)
		require.NoError(t, err)
		require.Equal(t, len(events), report.WouldSend)
		require.NoFileExists(t, statePath)
		info, err := stream.Info(ctx)
		require.NoError(t, err)
		require.Zero(t, info.State.Msgs)
	})

	t.Run("apply publishes once with the de-duplication ID and journals each ack", func(t *testing.T) {
		// A capped batch still reports the file's total.
		report, err := run(append(base, "--apply", "--authorization-file", tokenPath, "--sleep", "0s", "--max-events", "1")...)
		require.NoError(t, err)
		require.Equal(t, 1, report.Sent)
		require.True(t, report.Limited)
		require.Equal(t, len(events), report.Events)

		report, err = run(append(base, "--apply", "--authorization-file", tokenPath, "--sleep", "0s")...)
		require.NoError(t, err)
		require.Equal(t, len(events)-1, report.Sent)

		for i, event := range events {
			msg, err := stream.GetMsg(ctx, uint64(i+1))
			require.NoError(t, err)
			require.Equal(t, "lfx.index."+event.ObjectType, msg.Subject)
			require.Equal(t, service.V1AuditImportPublisher+":"+v1auditimporttest.EventID(t, event), msg.Header.Get(jetstream.MsgIDHeader))
			var envelope struct {
				Headers map[string]string `json:"headers"`
			}
			require.NoError(t, json.Unmarshal(msg.Data, &envelope))
			require.Equal(t, "Bearer test-token", envelope.Headers["authorization"])
		}
		data, err := os.ReadFile(statePath)
		require.NoError(t, err)
		require.NotContains(t, string(data), "test-token", "the journal never holds the credential")

		// A second run inside the republish window sends nothing.
		report, err = run(append(base, "--apply", "--authorization-file", tokenPath)...)
		require.NoError(t, err)
		require.Equal(t, len(events), report.AwaitingHistory)
		info, err := stream.Info(ctx)
		require.NoError(t, err)
		require.Equal(t, uint64(len(events)), info.State.Msgs)
	})

	t.Run("a run that fails is summarized as failed", func(t *testing.T) {
		// A broker with no index-events stream refuses every publish.
		empty := natstest.NewClient(t)
		state := filepath.Join(t.TempDir(), "state.ndjson")
		var logs bytes.Buffer
		logger := slog.New(slog.NewJSONHandler(&logs, nil))
		err := (&v1AuditHistoryImportSubcommand{logger: logger}).Run(ctx, commands.RunContext{JetStream: empty.JetStream,
			Args: []string{"--events", eventsPath, "--state", state, "--apply", "--authorization-file", tokenPath, "--sleep", "0s"}})
		require.ErrorContains(t, err, "not acknowledged")
		require.Contains(t, logs.String(), `"msg":"v1-audit-history-import failed"`)
		require.Contains(t, logs.String(), `"level":"ERROR"`)
		var summary struct {
			Failed bool `json:"failed"`
			Sent   int  `json:"sent"`
		}
		require.NoError(t, json.Unmarshal(logs.Bytes(), &summary))
		require.True(t, summary.Failed)
		require.Zero(t, summary.Sent)
	})

	t.Run("signer mode publishes tokens minted for the import principal", func(t *testing.T) {
		keyPath, jwksURL, key := signerFixture(t)
		signerClient := natstest.NewClient(t)
		signerJS, err := signerClient.JetStream()
		require.NoError(t, err)
		signerStream, err := signerJS.CreateStream(ctx, jetstream.StreamConfig{Name: "index-events", Subjects: []string{"lfx.index.>"}})
		require.NoError(t, err)
		t.Setenv("COMMITTEE_AUDIT_PRINCIPAL", "lfx-v2-committee-service@clients")
		var logs bytes.Buffer
		err = (&v1AuditHistoryImportSubcommand{logger: slog.New(slog.NewJSONHandler(&logs, nil))}).Run(ctx, commands.RunContext{JetStream: signerClient.JetStream,
			Args: []string{"--events", eventsPath, "--state", filepath.Join(t.TempDir(), "state.ndjson"), "--apply", "--sleep", "0s",
				"--signer-key-file", keyPath, "--principal", "committee-v1-import@clients", "--audience", "lfx-v2-indexer-service", "--jwks-url", jwksURL}})
		require.NoError(t, err)
		require.Contains(t, logs.String(), `"msg":"v1-audit-history-import complete"`)
		require.NotContains(t, logs.String(), "eyJ", "no token in the run summary")
		for i := range events {
			msg, err := signerStream.GetMsg(ctx, uint64(i+1))
			require.NoError(t, err)
			requireMintedFor(t, msg.Data, key, "committee-v1-import@clients", "lfx-v2-indexer-service")
		}
	})

	t.Run("signer mode defaults the JWKS URL and returns signer errors", func(t *testing.T) {
		keyPath, _, _ := signerFixture(t)
		t.Setenv("JWKS_URL", "http://heimdall.invalid/.well-known/jwks")
		t.Setenv("COMMITTEE_AUDIT_PRINCIPAL", "lfx-v2-committee-service@clients")
		state := filepath.Join(t.TempDir(), "state.ndjson")
		var got []string
		cmd := &v1AuditHistoryImportSubcommand{newSigner: func(keyPath, principal, audience, jwksURL, keyID string) (service.V1AuditAuthorizationSource, error) {
			got = []string{keyPath, principal, audience, jwksURL, keyID}
			return nil, errors.New("invalid audit signing key")
		}}
		err := cmd.Run(ctx, commands.RunContext{Args: []string{"--events", eventsPath, "--state", state, "--apply",
			"--signer-key-file", keyPath, "--principal", "committee-v1-import@clients", "--audience", "lfx-v2-indexer-service", "--signer-key-id", "kid-1"}})
		require.EqualError(t, err, "invalid audit signing key")
		require.Equal(t, []string{keyPath, "committee-v1-import@clients", "lfx-v2-indexer-service", "http://heimdall.invalid/.well-known/jwks", "kid-1"}, got)
		require.NoFileExists(t, state)
	})

	keyPath, _, _ := signerFixture(t)
	sharedKey := filepath.Join(dir, "shared-key.pem")
	signer := func(principal string) []string {
		return []string{"--signer-key-file", keyPath, "--principal", principal, "--audience", "lfx-v2-indexer-service", "--jwks-url", "http://heimdall.invalid/jwks"}
	}
	for name, tc := range map[string]struct {
		args  []string
		want  string
		setup func(t *testing.T)
	}{
		"apply without a token":    {args: append(base, "--apply"), want: "--apply requires exactly one of --authorization-file and --signer-key-file"},
		"token without apply":      {args: append(base, "--authorization-file", tokenPath), want: "only used with --apply"},
		"republish under minimum":  {args: append(base, "--republish-after", "4m59s"), want: "--republish-after"},
		"negative sleep":           {args: append(base, "--sleep", "-1s"), want: "--sleep"},
		"no state":                 {args: []string{"--events", eventsPath}, want: "--events and --state"},
		"unknown flag":             {args: []string{"--private-marker"}, want: "invalid audit history import arguments"},
		"zero max events":          {args: append(base, "--max-events", "0"), want: "--max-events"},
		"too many max events":      {args: append(base, "--max-events", "10001"), want: "--max-events"},
		"extra argument":           {args: append(base, "private-marker"), want: "positional"},
		"missing events file":      {args: []string{"--events", filepath.Join(dir, "private-marker"), "--state", statePath}, want: "events file"},
		"world-readable token":     {args: append(base, "--apply", "--authorization-file", eventsPath+".shared"), want: "authorization file"},
		"both credentials":         {args: append(append(append([]string{}, base...), "--apply", "--authorization-file", tokenPath), signer("committee-v1-import@clients")...), want: "exactly one of"},
		"signer without apply":     {args: append(append([]string{}, base...), signer("committee-v1-import@clients")...), want: "only used with --apply"},
		"signer flags without key": {args: append(base, "--apply", "--authorization-file", tokenPath, "--principal", "committee-v1-import@clients"), want: "only used with --signer-key-file"},
		"signer without principal": {args: append(base, "--apply", "--signer-key-file", keyPath, "--audience", "a", "--jwks-url", "http://h/j"), want: "requires --principal, --audience and --jwks-url"},
		"signer without audience":  {args: append(base, "--apply", "--signer-key-file", keyPath, "--principal", "p@clients", "--jwks-url", "http://h/j"), want: "requires --principal, --audience and --jwks-url"},
		"signer without JWKS URL":  {args: append(base, "--apply", "--signer-key-file", keyPath, "--principal", "p@clients", "--audience", "a"), want: "requires --principal, --audience and --jwks-url"},
		"live relay principal":     {args: append(append(append([]string{}, base...), "--apply"), signer("lfx-v2-committee-service@clients")...), want: "not COMMITTEE_AUDIT_PRINCIPAL"},
		"live relay principal unknown": {args: append(append(append([]string{}, base...), "--apply"), signer("lfx-v2-committee-service@clients")...), want: "requires COMMITTEE_AUDIT_PRINCIPAL",
			setup: func(t *testing.T) { t.Setenv("COMMITTEE_AUDIT_PRINCIPAL", "") }},
		"signing key readable by others": {args: append(append(append([]string{}, base...), "--apply"), "--signer-key-file", sharedKey, "--principal", "committee-v1-import@clients",
			"--audience", "lfx-v2-indexer-service", "--jwks-url", "http://heimdall.invalid/jwks"), want: "not readable by others",
			setup: func(t *testing.T) {
				data, err := os.ReadFile(keyPath)
				require.NoError(t, err)
				require.NoError(t, os.WriteFile(sharedKey, data, 0o600))
				require.NoError(t, os.Chmod(sharedKey, 0o644))
			}},
		"signing key is a directory": {args: append(append(append([]string{}, base...), "--apply"), "--signer-key-file", dir, "--principal", "committee-v1-import@clients",
			"--audience", "lfx-v2-indexer-service", "--jwks-url", "http://heimdall.invalid/jwks"), want: "not readable by others"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("JWKS_URL", "")
			t.Setenv("COMMITTEE_AUDIT_PRINCIPAL", "lfx-v2-committee-service@clients")
			if name == "world-readable token" {
				require.NoError(t, os.WriteFile(eventsPath+".shared", []byte("private-marker"), 0600))
				require.NoError(t, os.Chmod(eventsPath+".shared", 0o640))
			}
			if tc.setup != nil {
				tc.setup(t)
			}
			_, err := run(tc.args...)
			require.ErrorContains(t, err, tc.want)
			require.NotContains(t, err.Error(), "private-marker")
		})
	}
}
