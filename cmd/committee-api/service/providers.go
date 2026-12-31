// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"fmt"
	"log"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"sync"
	"time"

	"github.com/linuxfoundation/lfx-v2-committee-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-committee-service/internal/domain/port"
	"github.com/linuxfoundation/lfx-v2-committee-service/internal/infrastructure/ai"
	"github.com/linuxfoundation/lfx-v2-committee-service/internal/infrastructure/auth"
	"github.com/linuxfoundation/lfx-v2-committee-service/internal/infrastructure/composite"
	"github.com/linuxfoundation/lfx-v2-committee-service/internal/infrastructure/m2m"
	infrastructure "github.com/linuxfoundation/lfx-v2-committee-service/internal/infrastructure/mock"
	"github.com/linuxfoundation/lfx-v2-committee-service/internal/infrastructure/nats"
	"github.com/linuxfoundation/lfx-v2-committee-service/internal/infrastructure/postgres"
	"github.com/linuxfoundation/lfx-v2-committee-service/internal/infrastructure/slack"
	"github.com/linuxfoundation/lfx-v2-committee-service/internal/infrastructure/stores"
	usecaseSvc "github.com/linuxfoundation/lfx-v2-committee-service/internal/service"
	"github.com/linuxfoundation/lfx-v2-committee-service/pkg/constants"
	inviteapi "github.com/linuxfoundation/lfx-v2-invite-service/pkg/api"

	"github.com/auth0/go-auth0/authentication"
	"github.com/auth0/go-auth0/authentication/oauth"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/oauth2"
)

var (
	// committeeStorage is the committee storage of the storage mode: in kv mode, the NATS KV storage and nothing else.
	committeeStorage           port.CommitteeReaderWriter
	committeeStores            *stores.Stores
	natsMessaging              port.ProjectReader
	natsUserReader             port.UserReader
	natsB2BOrgResolver         port.B2BOrgResolver
	natsB2BOrgFallbackResolver port.B2BOrgFallbackResolver
	natsPublisher              port.CommitteePublisher

	// expose the NATS client for direct access in subscriptions
	natsClient *nats.NATSClient

	natsDoOnce sync.Once
)

// initStorageMode reads and checks STORAGE_MODE and records the effective mode in the log and in the metrics. It
// returns an error only for a mode that was set on purpose and cannot be used; with the variable unset it returns
// composite.ModeKV and the service is as it has always been.
func initStorageMode(ctx context.Context, getenv func(string) string) (composite.Mode, error) {
	mode, err := composite.ModeFromEnv(getenv)
	if err != nil {
		return "", err
	}
	composite.NewMetrics().RecordMode(ctx, mode)
	return mode, nil
}

func natsInit(ctx context.Context) {

	natsDoOnce.Do(func() {
		if _, err := postgres.AuditEnabled(os.Getenv); err != nil {
			log.Fatal(err)
		}
		// Checked before NATS is connected: with STORAGE_MODE unset the mode is kv and nothing else changes; a mode
		// set on purpose that cannot be used stops the service here instead of running in another mode.
		mode, errMode := initStorageMode(ctx, os.Getenv)
		if errMode != nil {
			log.Fatalf("invalid storage mode: %v", errMode)
		}

		natsURL := os.Getenv("NATS_URL")
		if natsURL == "" {
			natsURL = "nats://localhost:4222"
		}

		natsTimeout := os.Getenv("NATS_TIMEOUT")
		if natsTimeout == "" {
			natsTimeout = "10s"
		}
		natsTimeoutDuration, err := time.ParseDuration(natsTimeout)
		if err != nil {
			log.Fatalf("invalid NATS timeout duration: %v", err)
		}

		natsMaxReconnect := os.Getenv("NATS_MAX_RECONNECT")
		if natsMaxReconnect == "" {
			natsMaxReconnect = "3"
		}
		natsMaxReconnectInt, err := strconv.Atoi(natsMaxReconnect)
		if err != nil {
			log.Fatalf("invalid NATS max reconnect value %s: %v", natsMaxReconnect, err)
		}

		natsReconnectWait := os.Getenv("NATS_RECONNECT_WAIT")
		if natsReconnectWait == "" {
			natsReconnectWait = "2s"
		}
		natsReconnectWaitDuration, err := time.ParseDuration(natsReconnectWait)
		if err != nil {
			log.Fatalf("invalid NATS reconnect wait duration %s : %v", natsReconnectWait, err)
		}

		config := nats.Config{
			URL:           natsURL,
			Timeout:       natsTimeoutDuration,
			MaxReconnect:  natsMaxReconnectInt,
			ReconnectWait: natsReconnectWaitDuration,
		}

		client, errNewClient := nats.NewClient(ctx, config)
		if errNewClient != nil {
			log.Fatalf("failed to create NATS client: %v", errNewClient)
		}
		natsClient = client
		committeeStores, committeeStorage = buildStores(ctx, mode, client)
		natsMessaging = nats.NewMessageRequest(client)
		natsUserReader = nats.NewUserRequest(client)
		natsB2BOrgResolver = nats.NewB2BOrgResolver(client)
		natsB2BOrgFallbackResolver = nats.NewB2BOrgFallbackResolver(client)
		natsPublisher = nats.NewMessagePublisher(client)
		if enabled, _ := postgres.AuditEnabled(os.Getenv); enabled {
			natsPublisher = usecaseSvc.NewAuditedCommitteePublisher(natsPublisher)
		}
	})
}

// buildStores builds the stores of the storage mode. In kv mode that is the NATS KV storage, as it has always been, and
// PostgreSQL is not touched. The other modes need PostgreSQL, which the mode asks for on purpose, so a PostgreSQL that cannot
// be set up, or an option that cannot be used, stops the service here instead of running it in another mode.
func buildStores(ctx context.Context, mode composite.Mode, client *nats.NATSClient) (*stores.Stores, port.CommitteeReaderWriter) {
	var pg *postgres.Store
	var opts []composite.Option
	if mode.UsesPostgres() {
		// The settings are checked before PostgreSQL is connected to, so a typo does not wait for a connection and a migration.
		var errOpts error
		if opts, errOpts = composite.OptionsFromEnv(mode, os.Getenv); errOpts != nil {
			log.Fatalf("invalid storage mode settings: %v", errOpts)
		}
		opts = append(opts, composite.WithMetrics(composite.NewMetrics()))
		postgresInit(ctx)
		if postgresPool == nil {
			log.Fatalf("storage mode %s needs PostgreSQL, which could not be set up", mode)
		}
		pg = postgres.NewStore(postgresPool)
		if enabled, _ := postgres.AuditEnabled(os.Getenv); enabled {
			pg = pg.WithAuditCapture()
		}
	}
	built, err := stores.Build(mode, client, pg, opts...)
	if err != nil {
		log.Fatalf("failed to build the stores for storage mode %s: %v", mode, err)
	}
	return built, built.Committees
}

// postgresMigrateTimeout bounds the startup migration. goose waits up to five minutes for the
// migration lock held by another pod, and a hung migration would wait longer; neither may hold up
// the HTTP server, so on timeout the service logs the failure and runs without PostgreSQL. The
// HTTP server only listens after this returns and the chart's startup probe gives the pod about 30
// seconds, so the connect timeout (10s) plus this must stay well inside that budget.
var postgresMigrateTimeout = 15 * time.Second

var (
	postgresPool      *pgxpool.Pool
	postgresReadiness []port.ReadinessChecker

	postgresDoOnce sync.Once
)

// postgresUnavailable is the readiness check registered when PostgreSQL is enabled but could not be
// set up, so an operator who opted into the readiness check sees the failure there.
type postgresUnavailable struct{ reason error }

func (p postgresUnavailable) IsReady(context.Context) error { return p.reason }

// postgresInit sets up PostgreSQL behind the POSTGRES_ENABLED flag.
func postgresInit(ctx context.Context) {
	postgresDoOnce.Do(func() {
		postgresPool, postgresReadiness = initPostgres(ctx, os.Getenv)
	})
}

// storageNeedsPostgres reports whether the storage mode reads or writes PostgreSQL, which is only so when STORAGE_MODE
// asks for it on purpose. An unset or unusable mode does not: the mode check stops the service on the latter.
func storageNeedsPostgres(getenv func(string) string) bool {
	mode, err := composite.ModeFromEnv(getenv)
	return err == nil && mode.UsesPostgres()
}

// initPostgres connects to PostgreSQL and applies the schema migrations, when POSTGRES_ENABLED is "true" or the storage
// mode needs PostgreSQL. In kv mode PostgreSQL is never read or written, so it must never take the service down: with the
// flag off it is not touched at all (a POSTGRES_URL or a set of PG* variables alone does nothing), and with the flag on any failure (missing connection settings, bad
// settings, unreachable database, failed migration) is logged and the service carries on without it. The caller gets no
// pool in that case. A mode that needs PostgreSQL cannot carry on without it: the failure is logged the same way, and the
// caller (buildStores) stops the service when it gets no pool.
//
// The opt-in readiness check (POSTGRES_READINESS_CHECK=true) is the only way PostgreSQL can affect
// the probe, and then only by an operator's choice.
func initPostgres(ctx context.Context, getenv func(string) string) (*pgxpool.Pool, []port.ReadinessChecker) {
	required := storageNeedsPostgres(getenv)
	if getenv("POSTGRES_ENABLED") != "true" && !required {
		slog.InfoContext(ctx, "PostgreSQL is disabled (POSTGRES_ENABLED is not true); skipping")
		return nil, nil
	}

	pool, err := connectPostgres(ctx, getenv)
	if err != nil {
		if required {
			slog.ErrorContext(ctx, "the storage mode needs PostgreSQL but it is unavailable", "error", err)
		} else {
			slog.ErrorContext(ctx, "PostgreSQL is enabled but unavailable; continuing without it", "error", err)
		}
		if getenv("POSTGRES_READINESS_CHECK") == "true" {
			return nil, []port.ReadinessChecker{postgresUnavailable{reason: err}}
		}
		return nil, nil
	}

	// Readiness is opt-in: until the service depends on the database, a database outage must not
	// take pods out of rotation.
	var checks []port.ReadinessChecker
	if getenv("POSTGRES_READINESS_CHECK") == "true" {
		checks = append(checks, postgres.NewReady(pool))
	}
	return pool, checks
}

// connectPostgres opens the pool and applies the migrations. Errors carry no credentials.
func connectPostgres(ctx context.Context, getenv func(string) string) (*pgxpool.Pool, error) {
	cfg, err := postgres.ConfigFromEnv(getenv)
	if err != nil {
		return nil, err
	}

	pool, err := postgres.NewPool(ctx, cfg)
	if err != nil {
		return nil, err
	}

	db := postgres.OpenDB(pool)
	migrateCtx, cancel := context.WithTimeout(ctx, postgresMigrateTimeout)
	err = postgres.Migrate(migrateCtx, db)
	cancel()
	_ = db.Close() // releases only the sql.DB wrapper; the pool stays open
	if err != nil {
		pool.Close()
		return nil, err
	}

	slog.InfoContext(ctx, "connected to PostgreSQL", "url", postgres.RedactURL(cfg.URL), "max_conns", pool.Config().MaxConns)
	return pool, nil
}

// PostgresReadinessImpl sets up PostgreSQL if it is enabled and returns its extra readiness checks:
// none unless POSTGRES_READINESS_CHECK=true.
func PostgresReadinessImpl(ctx context.Context) []port.ReadinessChecker {
	postgresInit(ctx)
	return postgresReadiness
}

// ClosePostgres closes the PostgreSQL pool, if one was opened.
func ClosePostgres() {
	if postgresPool != nil {
		postgresPool.Close()
	}
}

func committeeStorageImpl(ctx context.Context) port.CommitteeReaderWriter {
	natsInit(ctx)
	return committeeStorage
}

func natsMessagingImpl(ctx context.Context) port.ProjectReader {
	natsInit(ctx)
	return natsMessaging
}

func natsPublisherImpl(ctx context.Context) port.CommitteePublisher {
	natsInit(ctx)
	return natsPublisher
}

// CommitteeReaderImpl initializes the committee reader implementation based on the repository source
func CommitteeReaderImpl(ctx context.Context) port.CommitteeReader {
	var committeeRetriever port.CommitteeReader

	// Repository implementation configuration
	repoSource := os.Getenv("REPOSITORY_SOURCE")
	if repoSource == "" {
		repoSource = "nats"
	}

	switch repoSource {
	case "mock":
		slog.InfoContext(ctx, "initializing mock committee reader")
		committeeRetriever = infrastructure.NewMockCommitteeReader(infrastructure.NewMockRepository())

	case "nats":
		slog.InfoContext(ctx, "initializing NATS committee reader")
		natsClient := committeeStorageImpl(ctx)
		if natsClient == nil {
			log.Fatalf("failed to initialize NATS client")
		}
		committeeRetriever = natsClient

	default:
		log.Fatalf("unsupported committee reader implementation: %s", repoSource)
	}

	return committeeRetriever
}

// CommitteeWriterImpl initializes the committee writer implementation based on the repository source
func CommitteeWriterImpl(ctx context.Context) port.CommitteeWriter {
	var committeeWriter port.CommitteeWriter

	// Repository implementation configuration
	repoSource := os.Getenv("REPOSITORY_SOURCE")
	if repoSource == "" {
		repoSource = "nats"
	}

	switch repoSource {
	case "mock":
		slog.InfoContext(ctx, "initializing mock committee writer")
		committeeWriter = infrastructure.NewMockCommitteeWriter(infrastructure.NewMockRepository())

	case "nats":
		slog.InfoContext(ctx, "initializing NATS committee writer")
		natsClient := committeeStorageImpl(ctx)
		if natsClient == nil {
			log.Fatalf("failed to initialize NATS client")
		}
		committeeWriter = natsClient

	default:
		log.Fatalf("unsupported committee writer implementation: %s", repoSource)
	}

	return committeeWriter
}

// ProjectRetrieverImpl initializes the project retriever implementation based on the repository source
func ProjectRetrieverImpl(ctx context.Context) port.ProjectReader {
	var projectReader port.ProjectReader

	// Repository implementation configuration
	repoSource := os.Getenv("REPOSITORY_SOURCE")
	if repoSource == "" {
		repoSource = "nats"
	}

	switch repoSource {
	case "mock":
		slog.InfoContext(ctx, "initializing mock project retriever")
		projectReader = infrastructure.NewMockProjectRetriever(infrastructure.NewMockRepository())

	case "nats":
		slog.InfoContext(ctx, "initializing NATS project retriever")
		natsClient := natsMessagingImpl(ctx)
		if natsClient == nil {
			log.Fatalf("failed to initialize NATS client")
		}
		projectReader = natsClient

	default:
		log.Fatalf("unsupported project reader implementation: %s", repoSource)
	}

	return projectReader
}

// UserReaderImpl initializes the user reader implementation based on the repository source
func UserReaderImpl(ctx context.Context) port.UserReader {
	var userReader port.UserReader

	// Repository implementation configuration
	repoSource := os.Getenv("REPOSITORY_SOURCE")
	if repoSource == "" {
		repoSource = "nats"
	}

	switch repoSource {
	case "mock":
		slog.InfoContext(ctx, "initializing mock user reader")
		userReader = infrastructure.NewMockUserReader()

	case "nats":
		slog.InfoContext(ctx, "initializing NATS user reader")
		natsInit(ctx)
		if natsUserReader == nil {
			log.Fatalf("failed to initialize NATS user reader")
		}
		userReader = natsUserReader

	default:
		log.Fatalf("unsupported user reader implementation: %s", repoSource)
	}

	return userReader
}

// B2BOrgResolverImpl initializes the b2b_org resolver used to validate committee member
// organization.id values (LFXV2-2400). Returns nil in mock mode.
func B2BOrgResolverImpl(ctx context.Context) port.B2BOrgResolver {
	repoSource := os.Getenv("REPOSITORY_SOURCE")
	if repoSource == "" {
		repoSource = "nats"
	}

	switch repoSource {
	case "mock":
		return nil
	case "nats":
		natsInit(ctx)
		return natsB2BOrgResolver
	default:
		log.Fatalf("unsupported b2b org resolver implementation: %s", repoSource)
	}

	return nil
}

// B2BOrgFallbackResolverImpl initializes the name/website b2b_org resolver consulted
// only for legacy, non-SFID-shaped organization.id values, before B2BOrgResolverImpl
// is attempted. Returns nil in mock mode.
func B2BOrgFallbackResolverImpl(ctx context.Context) port.B2BOrgFallbackResolver {
	repoSource := os.Getenv("REPOSITORY_SOURCE")
	if repoSource == "" {
		repoSource = "nats"
	}

	switch repoSource {
	case "mock":
		return nil
	case "nats":
		natsInit(ctx)
		return natsB2BOrgFallbackResolver
	default:
		log.Fatalf("unsupported b2b org fallback resolver implementation: %s", repoSource)
	}

	return nil
}

// AuthServiceImpl initializes the authentication service implementation
func AuthServiceImpl(ctx context.Context) port.Authenticator {
	var authService port.Authenticator

	// Repository implementation configuration
	authSource := os.Getenv("AUTH_SOURCE")
	if authSource == "" {
		authSource = "jwt"
	}

	switch authSource {
	case "mock":
		slog.InfoContext(ctx, "initializing mock authentication service")
		authService = infrastructure.NewMockAuthService()
	case "jwt":
		slog.InfoContext(ctx, "initializing JWT authentication service")
		jwtConfig := auth.JWTAuthConfig{
			JWKSURL:            os.Getenv("JWKS_URL"),
			Audience:           os.Getenv("JWT_AUDIENCE"),
			MockLocalPrincipal: os.Getenv("JWT_AUTH_DISABLED_MOCK_LOCAL_PRINCIPAL"),
			MockLocalEmail:     os.Getenv("JWT_AUTH_DISABLED_MOCK_LOCAL_EMAIL"),
		}
		if jwtConfig.JWKSURL == "" || jwtConfig.Audience == "" {
			log.Fatalf("JWT configuration incomplete: JWKS_URL and JWT_AUDIENCE are required")
		}
		jwtAuth, err := auth.NewJWTAuth(jwtConfig)
		if err != nil {
			log.Fatalf("failed to initialize JWT authentication service: %v", err)
		}
		authService = jwtAuth
	default:
		log.Fatalf("unsupported authentication service implementation: %s", authSource)
	}

	return authService
}

// AIAdapterImpl initializes the AI adapter used for weekly-brief generation.
// Selection is driven by AI_SOURCE:
//   - "fake" (default)  -> deterministic in-process adapter (local dev, CI, tests)
//   - "live"            -> LiteLLM HTTP adapter, configured via
//     LITELLM_BASE_URL, LITELLM_API_KEY, LITELLM_MODEL
//
// When AI_SOURCE is unset, "fake" is selected so a fresh install boots
// without LiteLLM credentials provisioned. Operators must explicitly set
// AI_SOURCE=live to enable the live adapter; in that mode, missing required
// LiteLLM env vars are a fail-fast at startup rather than a silent degrade.
func AIAdapterImpl(ctx context.Context) port.AIAdapter {
	aiSource := os.Getenv("AI_SOURCE")
	if aiSource == "" {
		aiSource = "fake"
	}

	switch aiSource {
	case "fake":
		slog.InfoContext(ctx, "initializing fake AI adapter", "ai_source", aiSource)
		return ai.NewFakeAdapter()
	case "live":
		cfg := ai.LiteLLMConfig{
			BaseURL:   os.Getenv("LITELLM_BASE_URL"),
			APIKey:    os.Getenv("LITELLM_API_KEY"),
			Model:     os.Getenv("LITELLM_MODEL"),
			PromptDir: os.Getenv("WEEKLY_BRIEF_PROMPT_DIR"),
		}
		if cfg.BaseURL == "" || cfg.APIKey == "" || cfg.Model == "" {
			log.Fatalf(
				"AI_SOURCE=live requires LITELLM_BASE_URL, LITELLM_API_KEY, and LITELLM_MODEL "+
					"(set AI_SOURCE=fake for local dev/CI); got base_url=%q, api_key_set=%t, model=%q",
				cfg.BaseURL, cfg.APIKey != "", cfg.Model,
			)
		}
		adapter := ai.NewLiteLLMAdapter(cfg)
		if cfg.PromptDir == "" {
			slog.WarnContext(ctx, "weekly-brief prompt template not loaded: WEEKLY_BRIEF_PROMPT_DIR is unset; "+
				"brief generation will fail until it is set to the ConfigMap mount path")
		}
		slog.InfoContext(ctx, "initializing live LiteLLM AI adapter",
			"ai_source", aiSource, "model", cfg.Model, "prompt_dir", cfg.PromptDir)
		return adapter
	default:
		log.Fatalf("unsupported AI adapter implementation: %s (expected one of: fake, live)", aiSource)
	}

	// unreachable
	return nil
}

// CommitteePublisherImpl initializes the committee publisher implementation based on the messaging source
func CommitteePublisherImpl(ctx context.Context) port.CommitteePublisher {
	var committeePublisher port.CommitteePublisher

	// Messaging implementation configuration
	messagingSource := os.Getenv("MESSAGING_SOURCE")
	if messagingSource == "" {
		messagingSource = "nats"
	}

	switch messagingSource {
	case "mock":
		slog.InfoContext(ctx, "initializing mock committee publisher")
		committeePublisher = infrastructure.NewMockCommitteePublisher()

	case "nats":
		slog.InfoContext(ctx, "initializing NATS committee publisher")
		committeePublisher = natsPublisherImpl(ctx)

	default:
		log.Fatalf("unsupported committee publisher implementation: %s", messagingSource)
	}

	return committeePublisher
}

// CommitteeReaderWriterImpl initializes the committee reader/writer implementation based on the repository source
func CommitteeReaderWriterImpl(ctx context.Context) port.CommitteeReaderWriter {
	var storage port.CommitteeReaderWriter

	// Repository implementation configuration
	repoSource := os.Getenv("REPOSITORY_SOURCE")
	if repoSource == "" {
		repoSource = "nats"
	}

	switch repoSource {
	case "mock":
		slog.InfoContext(ctx, "initializing mock committee storage")
		storage = infrastructure.NewMockCommitteeReaderWriter(infrastructure.NewMockRepository())

	case "nats":
		slog.InfoContext(ctx, "initializing NATS committee storage")
		natsClient := committeeStorageImpl(ctx)
		if natsClient == nil {
			log.Fatalf("failed to initialize NATS client")
		}
		storage = natsClient

	default:
		log.Fatalf("unsupported committee storage implementation: %s", repoSource)
	}

	return storage
}

// CommitteeLinkReaderWriterImpl initializes the committee link reader/writer implementation based on the repository source
func CommitteeLinkReaderWriterImpl(ctx context.Context) port.CommitteeLinkReaderWriter {
	// Repository implementation configuration
	repoSource := os.Getenv("REPOSITORY_SOURCE")
	if repoSource == "" {
		repoSource = "nats"
	}

	switch repoSource {
	case "mock":
		slog.InfoContext(ctx, "initializing mock committee link storage")
		return infrastructure.NewMockLinkRepository()

	case "nats":
		slog.InfoContext(ctx, "initializing NATS committee link storage")
		natsInit(ctx)
		if committeeStores == nil {
			log.Fatalf("failed to initialize NATS client for link storage")
		}
		return committeeStores.Links

	default:
		log.Fatalf("unsupported committee link storage implementation: %s", repoSource)
	}

	// unreachable
	return nil
}

// EmailSenderImpl initializes the email sender for notification emails.
// Returns nil (disabling all outbound emails) when EMAILS_ENABLED is not "true".
func EmailSenderImpl(ctx context.Context) port.EmailSender {
	if os.Getenv("EMAILS_ENABLED") != "true" {
		slog.InfoContext(ctx, "outbound emails disabled — set EMAILS_ENABLED=true to enable")
		return nil
	}

	messagingSource := os.Getenv("MESSAGING_SOURCE")
	if messagingSource == "" {
		messagingSource = "nats"
	}

	switch messagingSource {
	case "mock":
		slog.InfoContext(ctx, "initializing mock email sender")
		return nil // notifications are skipped when emailSender is nil
	case "nats":
		slog.InfoContext(ctx, "initializing NATS email sender")
		natsInit(ctx)
		return nats.NewEmailSender(natsClient)
	default:
		log.Fatalf("unsupported messaging source for email sender: %s", messagingSource)
	}

	// unreachable
	return nil
}

// InviteSenderImpl initializes the invite sender for non-LFID users.
// Returns nil (disabling all outbound invites) when INVITES_ENABLED is not "true".
func InviteSenderImpl(ctx context.Context) port.InviteSender {
	if os.Getenv("INVITES_ENABLED") != "true" {
		slog.InfoContext(ctx, "outbound invites disabled — set INVITES_ENABLED=true to enable")
		return nil
	}

	messagingSource := os.Getenv("MESSAGING_SOURCE")
	if messagingSource == "" {
		messagingSource = "nats"
	}

	switch messagingSource {
	case "mock":
		slog.InfoContext(ctx, "initializing mock invite sender")
		return nil // invites are skipped when inviteSender is nil
	case "nats":
		slog.InfoContext(ctx, "initializing NATS invite sender")
		natsInit(ctx)
		return nats.NewInviteSender(natsClient)
	default:
		log.Fatalf("unsupported messaging source for invite sender: %s", messagingSource)
	}

	// unreachable
	return nil
}

// LFXSelfServeBaseURL derives the LFX Self-Serve base URL from environment variables.
// LFX_SELF_SERVE_BASE_URL takes precedence; otherwise it falls back to LFX_ENVIRONMENT.
// When LFX_ENVIRONMENT is unset, prod is assumed (safe default for deployed environments).
func LFXSelfServeBaseURL() string {
	if url := os.Getenv("LFX_SELF_SERVE_BASE_URL"); url != "" {
		return url
	}
	switch os.Getenv("LFX_ENVIRONMENT") {
	case "prod", "production":
		return "https://app.lfx.dev"
	case "staging", "stg", "stage":
		return "https://app.staging.lfx.dev"
	case "dev", "development":
		return "https://app.dev.lfx.dev"
	default:
		return "https://app.lfx.dev"
	}
}

// GroupWeeklyBriefReaderImpl initializes the working-group weekly brief reader.
// Phase 1 only supports the NATS-backed implementation; the storage struct
// already satisfies port.GroupWeeklyBriefReader.
func GroupWeeklyBriefReaderImpl(ctx context.Context) port.GroupWeeklyBriefReader {
	repoSource := os.Getenv("REPOSITORY_SOURCE")
	if repoSource == "" {
		repoSource = "nats"
	}

	switch repoSource {
	case "mock":
		slog.InfoContext(ctx, "initializing mock group weekly brief reader")
		// Phase 1 has no mock — return an always-miss stub so the mock
		// REPOSITORY_SOURCE still produces a working HTTP service.
		return &alwaysMissGroupWeeklyBriefReader{}

	case "nats":
		slog.InfoContext(ctx, "initializing NATS group weekly brief reader")
		natsInit(ctx)
		if natsClient == nil {
			log.Fatalf("failed to initialize NATS client for weekly brief reader")
		}
		return committeeStores.Briefs

	default:
		log.Fatalf("unsupported group weekly brief reader implementation: %s", repoSource)
	}

	// unreachable
	return nil
}

// tokenExpiryLeeway shrinks the refresh window so we never present a token
// that's about to expire in flight. Matches the meeting-service ITX proxy.
const tokenExpiryLeeway = 60 * time.Second

// auth0TokenSource implements oauth2.TokenSource backed by an Auth0 SDK
// authentication client configured with a private-key JWT client assertion.
// Wrap with oauth2.ReuseTokenSource to get caching + automatic refresh.
type auth0TokenSource struct {
	ctx        context.Context
	authConfig *authentication.Authentication
	audience   string
}

// Token issues a client-credentials request, signing the assertion JWT with
// the configured RSA private key.
func (a *auth0TokenSource) Token() (*oauth2.Token, error) {
	ctx := a.ctx
	if ctx == nil {
		ctx = context.TODO()
	}
	tokenSet, err := a.authConfig.OAuth.LoginWithClientCredentials(ctx,
		oauth.LoginWithClientCredentialsRequest{Audience: a.audience},
		oauth.IDTokenValidationOptions{},
	)
	if err != nil {
		return nil, fmt.Errorf("failed to obtain M2M token from Auth0: %w", err)
	}
	return &oauth2.Token{
		AccessToken: tokenSet.AccessToken,
		TokenType:   tokenSet.TokenType,
		Expiry:      time.Now().Add(time.Duration(tokenSet.ExpiresIn)*time.Second - tokenExpiryLeeway),
	}, nil
}

// m2mHTTPClient builds the *http.Client used to call other LFX services on
// behalf of THIS service identity (NOT the caller's bearer token). The
// returned client transparently issues an Auth0 OAuth2 client-credentials
// request, signing the assertion JWT with the configured RSA private key
// (RS256), and refreshes the access token as needed.
//
// Env vars for live mode (required when QUERY_SERVICE_URL is set, except where noted):
//   - M2M_AUTH_CLIENT_ID       (required)
//   - M2M_AUTH_PRIVATE_KEY     (required; RSA private key in PEM format)
//   - M2M_AUTH_DOMAIN          (required; Auth0 domain, e.g. "linuxfoundation-dev.auth0.com")
//   - M2M_AUTH_AUDIENCE        (optional)
//
// Behaviour:
//   - When QUERY_SERVICE_URL is unset, the *SourceImpl callers short-circuit
//     to "no results" without making outbound requests; we return a plain
//     *http.Client so wiring stays uniform and the service still boots.
//   - When QUERY_SERVICE_URL IS set, M2M is required — we will be making
//     outbound calls and must not do so unauthenticated. Missing credentials
//     fail-fast at startup to prevent silent identity-less upstream calls.
func m2mHTTPClient(ctx context.Context) *http.Client {
	clientID := os.Getenv("M2M_AUTH_CLIENT_ID")
	privateKey := os.Getenv("M2M_AUTH_PRIVATE_KEY")
	domain := os.Getenv("M2M_AUTH_DOMAIN")
	audience := os.Getenv("M2M_AUTH_AUDIENCE")

	queryURL := os.Getenv("QUERY_SERVICE_URL")
	if clientID == "" || privateKey == "" || domain == "" {
		if queryURL != "" {
			// QUERY_SERVICE_URL is set but M2M is incomplete — refuse to issue
			// unauthenticated upstream calls. (Don't log the private key.)
			log.Fatalf(
				"QUERY_SERVICE_URL is set but M2M credentials are missing — refusing to issue unauthenticated upstream calls. "+
					"Set M2M_AUTH_CLIENT_ID, M2M_AUTH_PRIVATE_KEY (RSA PEM), M2M_AUTH_DOMAIN (and optionally M2M_AUTH_AUDIENCE), or unset QUERY_SERVICE_URL. "+
					"Got client_id_set=%t, private_key_set=%t, domain_set=%t",
				clientID != "", privateKey != "", domain != "",
			)
		}
		slog.WarnContext(ctx, "QUERY_SERVICE_URL not set; M2M HTTP client unused (returning unauthenticated client for uniform wiring)",
			"client_id_set", clientID != "",
			"private_key_set", privateKey != "",
			"domain_set", domain != "",
		)
		return &http.Client{Timeout: 15 * time.Second}
	}

	authConfig, err := authentication.New(ctx,
		domain,
		authentication.WithClientID(clientID),
		authentication.WithClientAssertion(privateKey, "RS256"),
	)
	if err != nil {
		// PrivateKey must be a valid RSA PEM; surface a clear message rather
		// than letting later token requests fail opaquely.
		log.Fatalf("failed to initialize Auth0 M2M client (ensure M2M_AUTH_PRIVATE_KEY contains a valid RSA private key in PEM format): %v", err)
	}
	tokenSource := oauth2.ReuseTokenSource(nil, &auth0TokenSource{
		ctx:        ctx,
		authConfig: authConfig,
		audience:   audience,
	})

	slog.InfoContext(ctx, "initialized M2M HTTP client with Auth0 private-key JWT assertion",
		"domain", domain,
		"audience_set", audience != "",
	)
	httpClient := oauth2.NewClient(ctx, tokenSource)
	httpClient.Timeout = 15 * time.Second
	return httpClient
}

// Live query-service sources share the same base URL and M2M HTTP client.
//
//   - QUERY_SERVICE_URL — base URL for all query-service calls. When empty,
//     every source degrades to "no results".
//   - QUERY_MAILING_LIST_TYPE — overrides the resource type queried by the
//     mailing-list source (defaults to m2m.DefaultMailingListType).
//   - QUERY_VOTE_TYPE — overrides the resource type queried by the vote
//     source (defaults to m2m.DefaultVoteType).
//   - QUERY_SURVEY_TYPE — overrides the resource type queried by the survey
//     source (defaults to m2m.DefaultSurveyType).
//
// The meeting source's resource type is fixed to "v1_past_meeting".

// MeetingSourceImpl builds the meeting source. When QUERY_SERVICE_URL is
// unset the resulting source returns zero meetings (graceful degrade).
func MeetingSourceImpl(ctx context.Context) port.MeetingSource {
	baseURL := os.Getenv("QUERY_SERVICE_URL")
	if baseURL == "" {
		slog.WarnContext(ctx, "QUERY_SERVICE_URL not set; meeting source will return zero meetings")
	}
	client := m2mHTTPClient(ctx)
	return m2m.NewMeetingSource(m2m.MeetingSourceConfig{
		BaseURL: baseURL,
		Timeout: 15 * time.Second,
	}, client)
}

// MeetingAISummarySourceImpl builds the AI meeting summary source. It reuses
// the same QUERY_SERVICE_URL and M2M HTTP client as MeetingSourceImpl. When
// QUERY_SERVICE_URL is unset the source returns zero summaries (graceful degrade).
func MeetingAISummarySourceImpl(ctx context.Context) port.MeetingAISummarySource {
	baseURL := os.Getenv("QUERY_SERVICE_URL")
	if baseURL == "" {
		slog.WarnContext(ctx, "QUERY_SERVICE_URL not set; AI meeting summary source will return zero summaries")
	}
	client := m2mHTTPClient(ctx)
	return m2m.NewMeetingAISummarySource(m2m.MeetingAISummarySourceConfig{
		BaseURL: baseURL,
		Timeout: 15 * time.Second,
	}, client)
}

// MailingListSourceImpl builds the live mailing-list source. When
// QUERY_SERVICE_URL is unset the source returns zero threads (graceful
// degrade). The query-service resource type defaults to
// m2m.DefaultMailingListType and can be overridden via QUERY_MAILING_LIST_TYPE.
func MailingListSourceImpl(ctx context.Context) port.MailingListSource {
	baseURL := os.Getenv("QUERY_SERVICE_URL")
	if baseURL == "" {
		slog.WarnContext(ctx, "QUERY_SERVICE_URL not set; mailing list source will return zero threads")
	}
	client := m2mHTTPClient(ctx)
	return m2m.NewMailingListSource(m2m.MailingListSourceConfig{
		BaseURL: baseURL,
		Type:    os.Getenv("QUERY_MAILING_LIST_TYPE"), // empty → DefaultMailingListType inside NewMailingListSource
		Timeout: 15 * time.Second,
	}, client)
}

// VoteSourceImpl builds the live vote source. When QUERY_SERVICE_URL is unset
// the source returns zero votes (graceful degrade). The query-service resource
// type defaults to m2m.DefaultVoteType and can be overridden via
// QUERY_VOTE_TYPE.
func VoteSourceImpl(ctx context.Context) port.VoteSource {
	baseURL := os.Getenv("QUERY_SERVICE_URL")
	if baseURL == "" {
		slog.WarnContext(ctx, "QUERY_SERVICE_URL not set; vote source will return zero votes")
	}
	client := m2mHTTPClient(ctx)
	return m2m.NewVoteSource(m2m.VoteSourceConfig{
		BaseURL: baseURL,
		Type:    os.Getenv("QUERY_VOTE_TYPE"), // empty → DefaultVoteType inside NewVoteSource
		Timeout: 15 * time.Second,
	}, client)
}

// VoteResultSourceImpl builds the vote result source. It queries the
// query service for `vote_result` resources tagged by vote_uid. Results are
// indexed by the lfx-v2-voting-service once the PollResults DynamoDB table
// and lfx-v1-sync-helper stream handler are live. Until then, queries return
// zero results and the brief degrades to participation-count-only claim labels.
// The resource type defaults to m2m.DefaultVoteResultType and can be overridden
// via QUERY_VOTE_RESULT_TYPE.
func VoteResultSourceImpl(ctx context.Context) port.VoteResultSource {
	baseURL := os.Getenv("QUERY_SERVICE_URL")
	if baseURL == "" {
		slog.WarnContext(ctx, "QUERY_SERVICE_URL not set; vote result source disabled — brief will omit vote tallies")
		return nil
	}
	client := m2mHTTPClient(ctx)
	return m2m.NewVoteResultSource(m2m.VoteResultSourceConfig{
		BaseURL: baseURL,
		Type:    os.Getenv("QUERY_VOTE_RESULT_TYPE"), // empty → DefaultVoteResultType inside NewVoteResultSource
		Timeout: 15 * time.Second,
	}, client)
}

// SurveySourceImpl builds the live survey source. It queries the query service
// for `survey` resources tagged by committee_uid whose survey_cutoff_date falls
// within the window. When QUERY_SERVICE_URL is unset the source returns zero
// surveys (graceful degrade). The query-service resource type defaults to
// m2m.DefaultSurveyType and can be overridden via QUERY_SURVEY_TYPE.
func SurveySourceImpl(ctx context.Context) port.SurveySource {
	baseURL := os.Getenv("QUERY_SERVICE_URL")
	if baseURL == "" {
		slog.WarnContext(ctx, "QUERY_SERVICE_URL not set; survey source will return zero surveys")
	}
	client := m2mHTTPClient(ctx)
	return m2m.NewSurveySource(m2m.SurveySourceConfig{
		BaseURL: baseURL,
		Type:    os.Getenv("QUERY_SURVEY_TYPE"), // empty → DefaultSurveyType inside NewSurveySource
		Timeout: 15 * time.Second,
	}, client)
}

// ProjectMembershipSourceImpl builds the live project-membership source. It queries
// the query-service for project_membership resources tagged by project_uid whose
// purchase_date falls within the brief window. When QUERY_SERVICE_URL is unset the
// source returns zero memberships (graceful degrade). The resource type defaults to
// m2m.DefaultProjectMembershipType and can be overridden via QUERY_PROJECT_MEMBERSHIP_TYPE.
func ProjectMembershipSourceImpl(ctx context.Context) port.ProjectMembershipSource {
	baseURL := os.Getenv("QUERY_SERVICE_URL")
	if baseURL == "" {
		slog.WarnContext(ctx, "QUERY_SERVICE_URL not set; project membership source will return zero memberships")
	}
	client := m2mHTTPClient(ctx)
	return m2m.NewProjectMembershipSource(m2m.ProjectMembershipSourceConfig{
		BaseURL: baseURL,
		Type:    os.Getenv("QUERY_PROJECT_MEMBERSHIP_TYPE"), // empty → DefaultProjectMembershipType
		Timeout: 15 * time.Second,
	}, client)
}

// OrgCommitteeSeatReaderImpl builds the Org Lens org-committee-seat reader. In mock mode it returns
// synthetic sample seats; otherwise it reads the committee-members NATS KV bucket via the
// by-organization secondary index.
func OrgCommitteeSeatReaderImpl(ctx context.Context) port.OrgCommitteeSeatReader {
	repoSource := os.Getenv("REPOSITORY_SOURCE")
	if repoSource == "" {
		repoSource = "nats"
	}
	switch repoSource {
	case "mock":
		slog.InfoContext(ctx, "initializing mock org committee seat reader")
		return infrastructure.NewMockOrgCommitteeSeatReader()
	case "nats":
		natsInit(ctx)
		memberReader, ok := committeeStorage.(port.CommitteeMemberReader)
		if !ok {
			log.Fatalf("NATS storage does not implement CommitteeMemberReader")
		}
		baseReader, ok := committeeStorage.(port.CommitteeBaseReader)
		if !ok {
			log.Fatalf("NATS storage does not implement CommitteeBaseReader")
		}
		return nats.NewNATSOrgCommitteeSeatReader(memberReader, baseReader)
	default:
		log.Fatalf("unsupported org committee seat reader implementation: %s", repoSource)
	}
	// unreachable
	return nil
}

// CommitteeWeeklyMemberReaderImpl builds the live weekly member reader. The
// reader is backed by any port.CommitteeMemberReader — in production this is
// the NATS storage adapter — and partitions members by created_at/updated_at
// against the window.
func CommitteeWeeklyMemberReaderImpl(ctx context.Context) port.CommitteeWeeklyMemberReader {
	repoSource := os.Getenv("REPOSITORY_SOURCE")
	if repoSource == "" {
		repoSource = "nats"
	}
	switch repoSource {
	case "mock":
		return &emptyWeeklyMemberReader{}
	case "nats":
		natsInit(ctx)
		memberReader, ok := committeeStorage.(port.CommitteeMemberReader)
		if !ok {
			log.Fatalf("NATS storage does not implement CommitteeMemberReader")
		}
		// Every mode but postgres writes members to KV, whose revisions say which role a member held before
		// and who was removed.
		var history port.CommitteeMemberRoleHistoryReader
		var departures port.CommitteeMemberDepartureReader
		if mode, errMode := composite.ModeFromEnv(os.Getenv); errMode == nil && mode != composite.ModePostgres {
			backend := nats.NewStorageBackend(natsClient)
			history, departures = backend, backend
		}
		return nats.NewCommitteeWeeklyMemberReader(memberReader, history, departures)
	default:
		log.Fatalf("unsupported repository source for weekly member reader: %s", repoSource)
	}
	return nil
}

// GroupWeeklyBriefWriterImpl returns the persistence port the generator uses
// for brief + throttle writes.
func GroupWeeklyBriefWriterImpl(ctx context.Context) port.GroupWeeklyBriefWriter {
	repoSource := os.Getenv("REPOSITORY_SOURCE")
	if repoSource == "" {
		repoSource = "nats"
	}
	switch repoSource {
	case "mock":
		return &inMemoryGroupWeeklyBriefWriter{}
	case "nats":
		natsInit(ctx)
		return committeeStores.Briefs
	default:
		log.Fatalf("unsupported repository source for weekly brief writer: %s", repoSource)
	}
	return nil
}

// emptyWeeklyMemberReader is the mock-mode fallback: no joins, no updates.
type emptyWeeklyMemberReader struct{}

func (emptyWeeklyMemberReader) ListMemberActivityForWindow(_ context.Context, _ string, _, _ time.Time) (port.WeeklyMemberActivity, error) {
	return port.WeeklyMemberActivity{}, nil
}

// inMemoryGroupWeeklyBriefWriter is the mock-mode fallback. It never persists
// but satisfies the interface so the orchestrator can run end-to-end.
type inMemoryGroupWeeklyBriefWriter struct{}

func (inMemoryGroupWeeklyBriefWriter) PutGroupWeeklyBrief(_ context.Context, b *model.GroupWeeklyBrief) (*model.GroupWeeklyBrief, error) {
	if b.UID == "" {
		b.UID = "mock-" + b.CommitteeUID
	}
	b.Revision++
	return b, nil
}

func (inMemoryGroupWeeklyBriefWriter) GetGroupWeeklyBriefThrottle(_ context.Context, _ string, _ time.Time) (*model.GroupWeeklyBriefThrottle, error) {
	return nil, nil
}

func (inMemoryGroupWeeklyBriefWriter) PutGroupWeeklyBriefThrottle(_ context.Context, t *model.GroupWeeklyBriefThrottle) (*model.GroupWeeklyBriefThrottle, error) {
	t.Revision++
	return t, nil
}

// alwaysMissGroupWeeklyBriefReader is a stub used when REPOSITORY_SOURCE=mock
// — it always reports "no brief", which is a valid 200/null response.
type alwaysMissGroupWeeklyBriefReader struct{}

func (alwaysMissGroupWeeklyBriefReader) GetGroupWeeklyBriefForWindow(_ context.Context, _ string, _ model.GroupWeeklyBrief) (*model.GroupWeeklyBrief, []byte, error) {
	return nil, nil, nil
}

func (alwaysMissGroupWeeklyBriefReader) ListGroupWeeklyBriefIndexKeys(_ context.Context) ([]string, error) {
	return nil, nil
}

// CommitteeDocumentReaderWriterImpl initializes the committee document reader/writer implementation
// using a dedicated infrastructure adapter (not the shared storage struct) so it can be swapped
// to S3 or another backend by adding a new case here without touching domain or service code.
func CommitteeDocumentReaderWriterImpl(ctx context.Context) port.CommitteeDocumentReaderWriter {
	repoSource := os.Getenv("REPOSITORY_SOURCE")
	if repoSource == "" {
		repoSource = "nats"
	}

	switch repoSource {
	case "mock":
		slog.InfoContext(ctx, "initializing mock committee document storage")
		return infrastructure.NewMockDocumentRepository()

	case "nats":
		slog.InfoContext(ctx, "initializing NATS committee document storage")
		natsInit(ctx)
		return committeeStores.Documents

	default:
		log.Fatalf("unsupported committee document storage implementation: %s", repoSource)
	}

	// unreachable
	return nil
}

// CommitteeDocumentListerImpl returns the lister of the committee document storage. The link writer uses it to refuse
// deleting a folder that still holds a document, so a storage that cannot list stops the service at startup instead of
// letting such a folder be deleted.
func CommitteeDocumentListerImpl(docStorage port.CommitteeDocumentReaderWriter) port.CommitteeDocumentLister {
	lister, ok := docStorage.(port.CommitteeDocumentLister)
	if !ok {
		log.Fatalf("committee document storage %T cannot list documents, which deleting a folder needs", docStorage)
	}
	return lister
}

// SlackSenderImpl returns a Slack Incoming Webhook sender.
// The natural gate is whether a chat_webhook_url is stored for the committee;
// no env flag is needed.
func SlackSenderImpl(_ context.Context) port.SlackSender {
	return slack.NewWebhookSender(nil)
}

// QueueSubscriptions starts all NATS subscriptions with the provided dependencies
func QueueSubscriptions(ctx context.Context, committeeReader port.CommitteeReader) error {
	slog.InfoContext(ctx, "starting NATS subscriptions")

	// Initialize NATS client first
	natsInit(ctx)

	// Build the weekly-brief generator so the message handler can fulfill async
	// generate requests off the durable stream (same wiring as the HTTP path).
	weeklyBriefGenerator := usecaseSvc.NewGroupWeeklyBriefGeneratorOrchestrator(
		usecaseSvc.WithGroupWeeklyBriefReaderForGenerator(GroupWeeklyBriefReaderImpl(ctx)),
		usecaseSvc.WithGroupWeeklyBriefWriter(GroupWeeklyBriefWriterImpl(ctx)),
		usecaseSvc.WithActivitySources(usecaseSvc.ActivitySources{
			Meetings:           MeetingSourceImpl(ctx),
			AISummaries:        MeetingAISummarySourceImpl(ctx),
			MailingLists:       MailingListSourceImpl(ctx),
			Votes:              VoteSourceImpl(ctx),
			VoteResults:        VoteResultSourceImpl(ctx),
			Surveys:            SurveySourceImpl(ctx),
			ProjectMemberships: ProjectMembershipSourceImpl(ctx),
			MemberReader:       CommitteeWeeklyMemberReaderImpl(ctx),
		}),
		usecaseSvc.WithAIAdapter(AIAdapterImpl(ctx)),
		usecaseSvc.WithGroupWeeklyBriefPublisher(CommitteePublisherImpl(ctx)),
	)

	// Create message handler service
	messageHandlerService := &MessageHandlerService{
		messageHandler: usecaseSvc.NewMessageHandlerOrchestrator(
			usecaseSvc.WithGroupWeeklyBriefGeneratorForMessageHandler(weeklyBriefGenerator),
			usecaseSvc.WithCommitteeReaderForMessageHandler(
				// get the committee reader directly from the repository implementation
				usecaseSvc.NewCommitteeReaderOrchestrator(
					usecaseSvc.WithCommitteeReader(committeeReader),
				),
			),
			usecaseSvc.WithCommitteeWriterOrchestratorForMessageHandler(
				usecaseSvc.NewCommitteeWriterOrchestrator(
					usecaseSvc.WithCommitteeRetriever(committeeReader),
					usecaseSvc.WithCommitteeWriter(CommitteeWriterImpl(ctx)),
					usecaseSvc.WithProjectRetriever(ProjectRetrieverImpl(ctx)),
					usecaseSvc.WithUserReader(UserReaderImpl(ctx)),
					usecaseSvc.WithCommitteePublisher(CommitteePublisherImpl(ctx)),
					usecaseSvc.WithB2BOrgResolver(B2BOrgResolverImpl(ctx)),
				),
			),
			usecaseSvc.WithCommitteeWriterForMessageHandler(CommitteeWriterImpl(ctx)),
			usecaseSvc.WithCommitteePublisherForMessageHandler(CommitteePublisherImpl(ctx)),
			usecaseSvc.WithEmailSenderForMessageHandler(EmailSenderImpl(ctx)),
			usecaseSvc.WithInviteSenderForMessageHandler(InviteSenderImpl(ctx)),
			usecaseSvc.WithLFXSelfServeBaseURLForMessageHandler(LFXSelfServeBaseURL()),
			usecaseSvc.WithUserReaderForMessageHandler(UserReaderImpl(ctx)),
			usecaseSvc.WithProjectReaderForMessageHandler(ProjectRetrieverImpl(ctx)),
			usecaseSvc.WithLinkReaderForMessageHandler(CommitteeLinkReaderWriterImpl(ctx)),
		),
	}

	// Get the NATS client - we need to access it directly
	natsClient := getNATSClient()
	if natsClient == nil {
		return fmt.Errorf("NATS client not initialized")
	}

	// Start subscriptions for each subject
	subjects := map[string]func(context.Context, port.TransportMessenger){
		constants.CommitteeGetNameSubject:              messageHandlerService.HandleMessage,
		constants.CommitteeListMembersSubject:          messageHandlerService.HandleMessage,
		constants.CommitteeGetProjectSubject:           messageHandlerService.HandleMessage,
		constants.CommitteeNameToUIDSubject:            messageHandlerService.HandleMessage,
		constants.MailingListCommitteeChangedSubject:   messageHandlerService.HandleMessage,
		constants.CommitteeUpdatedSubject:              messageHandlerService.HandleMessage,
		constants.CommitteeMemberCreatedSubject:        messageHandlerService.HandleMessage,
		constants.CommitteeMemberDeletedSubject:        messageHandlerService.HandleMessage,
		constants.CommitteeSettingsUpdatedSubject:      messageHandlerService.HandleMessage,
		inviteapi.InviteServiceAcceptedSubject:         messageHandlerService.HandleMessage,
		constants.CommitteeDocumentCreatedSubject:      messageHandlerService.HandleMessage,
		constants.CommitteeLinkCreatedSubject:          messageHandlerService.HandleMessage,
		constants.CommitteeApplicationSubmittedSubject: messageHandlerService.HandleMessage,
		constants.CommitteeApplicationUpdatedSubject:   messageHandlerService.HandleMessage,
		constants.V1SyncHelperUserDeletedSubject:       messageHandlerService.HandleMessage,
	}

	for subject, handler := range subjects {
		slog.InfoContext(ctx, "subscribing to NATS subject", "subject", subject)
		if _, err := natsClient.SubscribeWithTransportMessenger(ctx, subject, constants.CommitteeAPIQueue, handler); err != nil {
			slog.ErrorContext(ctx, "failed to subscribe to NATS subject",
				"error", err,
				"subject", subject,
			)
			return fmt.Errorf("failed to subscribe to subject %s: %w", subject, err)
		}
	}

	streamConsumers := map[string]func(context.Context, port.StreamMessenger) error{
		constants.ConsumerNameTotalMembersSync: messageHandlerService.messageHandler.HandleCommitteeTotalMembersSync,
	}

	for consumer, handler := range streamConsumers {
		slog.InfoContext(ctx, "starting stream consumer", "consumer", consumer)
		if _, err := natsClient.StartCommitteeMemberConsumer(ctx, handler); err != nil {
			slog.ErrorContext(ctx, "failed to start stream consumer",
				"error", err,
				"consumer", consumer,
			)
			return fmt.Errorf("failed to start stream consumer %s: %w", consumer, err)
		}
	}

	// Start the durable consumer that fulfills async weekly-brief generation.
	slog.InfoContext(ctx, "starting stream consumer", "consumer", constants.ConsumerNameWeeklyBriefGenerate)
	if _, err := natsClient.StartWeeklyBriefGenerateConsumer(ctx, messageHandlerService.messageHandler.HandleGenerateWeeklyBriefRequested); err != nil {
		slog.ErrorContext(ctx, "failed to start weekly-brief generate consumer", "error", err)
		return fmt.Errorf("failed to start weekly-brief generate consumer: %w", err)
	}

	// Start the durable consumer that reacts to upstream user-email change events.
	slog.InfoContext(ctx, "starting stream consumer", "consumer", constants.ConsumerNameUserEmailSync)
	if _, err := natsClient.StartUserEmailConsumer(ctx, messageHandlerService.messageHandler.HandleUserEmailChanged); err != nil {
		slog.ErrorContext(ctx, "failed to start user-email sync consumer", "error", err)
		return fmt.Errorf("failed to start user-email sync consumer: %w", err)
	}

	slog.InfoContext(ctx, "NATS subscriptions started successfully")
	return nil
}

// getNATSClient returns the initialized NATS client
// This is a helper function to access the client for subscription management
func getNATSClient() *nats.NATSClient {
	return natsClient
}
