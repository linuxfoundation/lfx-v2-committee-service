// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package commands

import (
	"context"
	"log/slog"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/linuxfoundation/lfx-v2-committee-service/internal/domain/port"
	"github.com/linuxfoundation/lfx-v2-committee-service/internal/infrastructure/postgres"
	"github.com/linuxfoundation/lfx-v2-committee-service/internal/service"
)

// Command represents a top-level CLI command group (e.g. "sync").
type Command interface {
	Name() string
	Help() string
	Subcommands() map[string]Subcommand
}

// Subcommand represents a single runnable operation within a command group.
type Subcommand interface {
	Name() string
	Help() string
	Run(ctx context.Context, rc RunContext) error
}

// OfflineSubcommand is implemented by subcommands that can answer some invocations without any
// infrastructure, such as printing a static catalog. main runs those invocations before it
// connects to NATS, the way it does for --help.
type OfflineSubcommand interface {
	Subcommand
	// RunsOffline reports whether an invocation with these args needs no infrastructure.
	RunsOffline(args []string) bool
}

// RunContext carries the wired infrastructure and global flags into a subcommand.
type RunContext struct {
	CommitteeReader port.CommitteeReader
	// KVCommitteeReader reads the committees and members from the NATS KV store whatever the storage mode, for the commands
	// that repair what KV holds (the member index backfillers): they must enumerate the records they write indexes for.
	// Where it is not set they read CommitteeReader.
	KVCommitteeReader           port.CommitteeReader
	CommitteeWriterOrchestrator service.CommitteeWriter
	// CommitteeMemberWriter provides direct storage-layer access to member write operations
	// (create, update, delete). This is used by data-repair subcommands that bypass the
	// business-logic orchestrator and write to the storage layer directly.
	CommitteeMemberWriter port.CommitteeMemberWriter
	// MemberIndexBackfiller writes the NATS KV member secondary indexes directly, for the
	// members-by-*-index backfill subcommands. It is KV-specific and goes away with the KV member
	// storage.
	MemberIndexBackfiller port.MemberIndexBackfiller
	// CommitteeInviteWriter provides direct storage-layer access to invite write operations
	// (e.g. backfilling fields during reindex). Bypasses the business-logic orchestrator.
	CommitteeInviteWriter port.CommitteeInviteWriter
	// Publisher provides direct access to indexer and access-control messaging (e.g. reindex
	// subcommands that need to publish without going through the writer orchestrator).
	Publisher         port.CommitteePublisher
	UserReader        port.UserReader
	DocumentAuditSync port.DocumentAuditSyncStorage
	// GroupWeeklyBriefReader provides direct access to brief storage for backfill subcommands.
	GroupWeeklyBriefReader port.GroupWeeklyBriefReader
	// CommitteeApplicationReader provides direct storage-layer access to application read operations
	// (e.g. listing all applications during reindex). Bypasses the business-logic orchestrator.
	CommitteeApplicationReader port.CommitteeApplicationReader
	// CommitteeApplicationWriter provides direct storage-layer access to application write operations
	// (e.g. backfilling fields during reindex). Bypasses the business-logic orchestrator.
	CommitteeApplicationWriter port.CommitteeApplicationWriter
	// CommitteeBaseWriter provides direct storage-layer access to committee base write operations
	// (e.g. UpdateTotalMembers). Bypasses the business-logic orchestrator.
	CommitteeBaseWriter port.CommitteeBaseWriter
	// B2BOrgFallbackResolver resolves a b2b_org SFID by name/website via member-service,
	// used by data-repair subcommands that need to resolve an organization identity
	// without a direct SFID (e.g. member-cdp-org-id).
	B2BOrgFallbackResolver port.B2BOrgFallbackResolver
	// B2BOrgResolver checks an organization id against b2b_org via member-service, used by
	// subcommands that classify stored organization ids (e.g. member-data-issues).
	B2BOrgResolver port.B2BOrgResolver
	// KVStore binds a NATS KV bucket by name. Subcommands that read buckets owned by another
	// service (e.g. committee-fields reading the v1 sync helper's mirror) use it, so that
	// knowledge stays in the subcommand and out of the storage ports.
	KVStore func(ctx context.Context, bucket string) (jetstream.KeyValue, error)
	// JetStream returns a JetStream context on the CLI's NATS connection, for the subcommands that publish to a
	// stream with broker acknowledgements and de-duplication (the v1 audit history import).
	JetStream func() (jetstream.JetStream, error)
	// KVExport streams the KV records with their revisions, for the storage subcommands that copy or compare data.
	KVExport port.KVExportReader
	// KVRepair reads and writes the KV records, for the storage subcommand that copies the data back from PostgreSQL.
	KVRepair port.KVRepairStore
	// PostgresStore connects to PostgreSQL for the subcommands that need it and returns the store and a
	// function that releases the connection. The other subcommands never connect.
	PostgresStore func(ctx context.Context) (store *postgres.Store, closeStore func(), err error)
	// StorageMode is the storage mode the CLI runs with (STORAGE_MODE), for the subcommands that only make sense in some modes.
	StorageMode string
	// AuditEnabled reports COMMITTEE_AUDIT_ENABLED. The audited publisher then drops committee and
	// member index messages, so a command that only re-indexes cannot do its job.
	AuditEnabled bool
	DryRun       bool
	Args         []string // remaining args after command + subcommand, for subcommand flag parsing
}

// Stats tracks counters for a command run.
type Stats struct {
	Total   int
	Updated int
	Skipped int
	Failed  int
	DryRun  bool
	start   time.Time
}

// NewStats creates a Stats with the start time set to now.
func NewStats() *Stats {
	return &Stats{start: time.Now()}
}

// Log emits the run summary as a structured JSON log line.
func (s *Stats) Log(ctx context.Context, commandName string) {
	duration := time.Since(s.start)
	rate := 0.0
	if duration.Seconds() > 0 {
		rate = float64(s.Total) / duration.Seconds()
	}
	slog.InfoContext(ctx, commandName+" complete",
		"total", s.Total,
		"updated", s.Updated,
		"skipped", s.Skipped,
		"failed", s.Failed,
		"dry_run", s.DryRun,
		"duration_ms", duration.Milliseconds(),
		"rate_per_sec", rate,
	)
}

// KVReader is the reader of the commands that repair what the KV store holds: the KV store's own when it is wired,
// otherwise CommitteeReader.
func (rc RunContext) KVReader() port.CommitteeReader {
	if rc.KVCommitteeReader != nil {
		return rc.KVCommitteeReader
	}
	return rc.CommitteeReader
}
