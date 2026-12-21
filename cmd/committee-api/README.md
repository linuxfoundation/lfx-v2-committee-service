# Committee API

This directory contains the Committee API service. The service provides comprehensive committee management functionality including:

- It serves HTTP requests via Traefik to perform CRUD operations on committee data
- Manages committee base information (name, category, description, settings, etc.)
- Handles committee settings including voting configurations, member management, and access controls
- Manages committee members including their roles, voting status, organization details, and appointment information
- Handles invite, application, open-join, and self-leave membership flows
- Stores committee links, link folders, and document metadata/files
- Integrates with project services to ensure committee-project relationships

Applications with a BFF should use the REST API with HTTP requests to perform the needed operations on committees, while other resource API services can communicate with this service as needed.

This service contains the following API endpoints:

- `/committees`
  - `POST`: create a new committee with base information and settings
  - `GET /{uid}`: retrieve committee base information by UID (includes public data like name, category, description, voting settings, etc.)
  - `PUT /{uid}`: update committee base information (a full replace; the OpenAPI description of the operation has a per-field table of what is required, cleared, reset to a default or preserved when omitted, and JSON `null` is treated as omitted)
  - `DELETE /{uid}`: delete a committee by UID

- `/committees/{uid}/settings`
  - `GET`: retrieve committee settings by committee UID (includes sensitive data like writers, auditors, business email requirements)
  - `PUT`: update committee settings; ordinary callers cannot change review metadata. Writers, auditors, `chat_webhook_url` and the review pair are preserved when omitted; `business_email_required` must be supplied (omitting it or sending null returns 400); the other settings reset to their defaults (see the per-field table in the OpenAPI description)

  Review metadata is not accepted on committee creation. On settings PUT, omitted
  or unchanged `last_reviewed_at`/`last_reviewed_by` preserve the existing pair.
  Changed values from an ordinary settings caller are rejected. An X-Sync request
  from the exact `COMMITTEE_REVIEW_IMPORT_PRINCIPAL` M2M principal may import a
  historical pair, including LF usernames with spaces. That principal is empty
  by default, disabling imports. The trusted importer alone may clear a pair
  by sending an empty `last_reviewed_by` and omitting `last_reviewed_at`.

- `POST /committees/{uid}/review`: record a new committee review with `If-Match`.
  The service stamps the verified human token principal (LF username) and
  current server time; callers cannot impersonate another reviewer or backdate
  the review. Impersonated users and M2M tokens cannot use this action. It
  retains the review pair in the same committee settings resource.

- `/committees/{uid}/members`
  - `POST`: add a new member to a committee (requires email and other member details)
  - `POST /bulk`: add up to 100 members in one request; every submitted row gets an added, skipped, or failed result
  - `GET`: list all members of a committee
  - `GET /{member_uid}`: retrieve a specific committee member by member UID
  - `PUT /{member_uid}`: replace an existing committee member (requires complete resource with all fields)
  - `DELETE /{member_uid}`: remove a member from a committee

- `/committees/{uid}/invites`
  - `POST`: create an invite, or reinstate the existing invite for the same email when it is revoked, declined, expired, or accepted with its member no longer in the committee
  - `GET /{invite_uid}`: retrieve an invite
  - `POST /{invite_uid}/accept`: accept a pending or declined invite
  - `POST /{invite_uid}/decline`: decline a pending invite
  - `DELETE /{invite_uid}`: revoke a pending or declined invite

- `/committees/{uid}/applications`
  - `POST`: submit an application, or reinstate a rejected or withdrawn application
  - `GET /{application_uid}`: retrieve an application
  - `POST /{application_uid}/approve`: approve a pending application and create the member
  - `POST /{application_uid}/reject`: reject a pending application
  - `POST /{application_uid}/withdraw`: withdraw your own pending application

- `/committees/{uid}/links`
  - `GET`: list committee links
  - `POST`: create a committee link
  - `GET /{link_uid}`: retrieve a committee link
  - `PUT /{link_uid}`: replace a committee link's name, url (http or https), description and folder; `If-Match` required. Moving a link is a `PUT` that names the target folder; an omitted folder is the root
  - `DELETE /{link_uid}`: delete a committee link

- `/committees/{uid}/folders`
  - `GET`: list committee link folders
  - `POST`: create a committee link folder
  - `GET /{folder_uid}`: retrieve a committee link folder
  - `PUT /{folder_uid}`: rename a committee link folder; `If-Match` required. The name must be unique within the committee, and links and documents refer to the folder by UID, so none of them changes
  - `DELETE /{folder_uid}`: delete a committee link folder

- `/committees/{uid}/documents`
  - `POST`: upload a committee document using multipart form data
  - `GET /{document_uid}`: retrieve committee document metadata
  - `GET /{document_uid}/download`: download the stored document file
  - `PUT /{document_uid}`: replace a document's name, description and folder; `If-Match` required. The file is not changed. A name another document in the committee holds is a `409`. Moving a document is a `PUT` that names the target folder; an omitted folder is the root
  - `DELETE /{document_uid}`: delete committee document metadata and file data

- `/committees/{uid}/join`
  - `POST`: join an open committee as the authenticated user

- `/committees/{uid}/leave`
  - `DELETE`: leave a committee as the authenticated user

## Committee creation request decoding

`POST /committees` requires a single JSON object with exactly one top-level
`project_uid` key, using that exact spelling. Duplicate keys and case variants
such as `PROJECT_UID` return HTTP 400, including Unicode-escaped equivalents.
This keeps the project decoded by the service consistent with the project
authorized by Heimdall's case-sensitive body lookup. Existing Goa field and UUID
validation still applies. Other endpoints retain their existing decoding behavior.

## Committee update request semantics

`PUT /committees/{uid}` and `PUT /committees/{uid}/settings` are full replaces:
a writable field that is omitted is cleared or reset, not kept, unless it is
listed below as preserved. JSON `null` is treated exactly like an omitted field,
and a key that is not in the payload (the read-only fields) is ignored rather
than rejected. This describes the current, unversioned behavior.

- **Base.** `name`, `category` and `project_uid` must be present. Omitted
  `description`, `chat_channel`, `website`, `repository`, `mailing_list`,
  `parent_uid`, `scope`, `deliverables`, `key_dates` and `external_sources` are
  cleared. `enable_voting`, `sso_group_enabled`, `requires_review` and `public`
  reset to `false`, `join_mode` to `invite_only`, and `calendar.public` to
  `false`. An empty string is rejected with 400 for `website`, `repository`,
  `mailing_list`, `parent_uid` and `join_mode`, so omitting is the only way to
  clear the first four.
- **Base exceptions.** An omitted `charter` keeps the stored charter; send
  `{"url": ""}` to clear it (the record is kept with an empty URL and the change
  is stamped). On a public committee an omitted or empty `display_name` keeps a
  stored alias that differs from the name and otherwise takes the name; on a
  non-public committee it is cleared. `sso_group_name`, `created_at` and the
  computed counts are server-managed.
- **Settings.** `business_email_required` must be present. Omitted
  `member_visibility` resets to `hidden`, and `show_meeting_attendees` and
  `members_can_view_social_listening` reset to `false`.
- **Settings preserved when omitted.** `writers` and `auditors` (send `[]` to
  clear), `chat_webhook_url` (send `""` to clear; it is write-only and never
  returned, so a GET then PUT round trip keeps it) and the
  `last_reviewed_at`/`last_reviewed_by` pair, whose changes are restricted as
  described under the settings endpoint above.

The per-field tables in the OpenAPI descriptions of the two operations are the
source of truth for what each field requires, clears, resets or preserves.

## HTTP request limits

All routes enforce a 1 MiB total request-body limit before decoding or debug
body logging. `POST /committees/{uid}/documents` allows 11 MiB total for multipart
headers and metadata around a file of up to 10 MiB; the file-size limit remains
independently enforced. Oversized bodies return HTTP 413, including requests
without a Content-Length header. The server allows 60 seconds to read the
request headers and body. Empty invite-acceptance bodies remain supported.

## NATS Messaging Interface

In addition to HTTP endpoints, this service answers synchronous NATS request-reply subjects used by other LFX services to query committee state.

For the full subject reference — request/response schemas, typed Go import examples, and error handling — see [docs/nats-request-reply.md](../../docs/nats-request-reply.md).

## File Structure

```bash
├── design/                         # Goa design files
│   ├── committee.go                # Goa committee service specification
│   └── type.go                     # Goa data types and models
├── service/                        # Service implementation (presentation layer)
│   ├── committee_service.go        # Committee, member, invite/application, link, and document service implementation
│   ├── error.go                    # Error handling utilities
│   └── providers.go                # Dependency injection providers
├── main.go                         # Application startup and dependency injection
├── http.go                         # HTTP server setup and configuration
└── README.md                       # This documentation

# Dependencies from internal/ packages:
# - internal/service/              # Business logic and use case orchestration (committee, member, link, and document operations)
# - internal/domain/               # Domain models, ports, and business rules
# - internal/infrastructure/       # Infrastructure implementations (NATS storage, Auth, Messaging)
# - internal/middleware/           # HTTP middleware components
```

## Architecture

This service follows clean architecture principles with clear separation of concerns:

### Layers

1. **Presentation Layer** (`cmd/committee-api/`)
   - `committeeServicesrvc` struct implements the Goa-generated service interface
   - HTTP endpoint handlers for committee operations (`service/committee_service.go`)
   - HTTP server setup and configuration (`http.go`)
   - Dependency injection and startup (`main.go`)

2. **Service/Use Case Layer** (`internal/service/`)
   - `CommitteeWriter` orchestrates committee creation, updates, and deletion
   - `CommitteeReader` orchestrates committee data retrieval operations
   - `CommitteeMemberWriter` orchestrates committee member creation, updates, and deletion
   - `LinkWriter` / `LinkReader` orchestrate committee links and link folders
   - `DocumentWriter` / `DocumentReader` orchestrate committee document metadata and file storage
   - `MessageHandler` processes committee-related events and notifications
   - Contains business logic for committee, member, invite/application, link, and document operations
   - Validates business rules and coordinates between domain and infrastructure

3. **Domain Layer** (`internal/domain/`)
   - Domain models (`model/`) - committee base, settings, member, invite/application, link, and document entities
   - Port interfaces (`port/`) - committee, member, link, document, publisher, auth, and peer-service interfaces
   - Business rules and domain-specific validation for committee resources

4. **Infrastructure Layer** (`internal/infrastructure/`)
   - NATS KV, Object Store, request/reply, event, and stream-consumer implementations (`nats/`)
   - PostgreSQL schema migrations, connection pool and storage adapters (`postgres/`), selected by `STORAGE_MODE`; audited PostgreSQL-primary writes can retain immutable events transactionally
   - JWT authentication implementation (`auth/`)
   - Mock implementations for testing (`mock/`)
   - Messaging infrastructure

### Key Benefits

- **Storage Independence**: Can switch from NATS to PostgreSQL without changing business logic
- **Testability**: Each layer can be tested in isolation using comprehensive mocks
- **Maintainability**: Clear separation of concerns and dependency direction
- **Scalability**: Support for committee hierarchies, complex organizational structures, and member management
- **Integration**: Seamless integration with project services, member data, and external authentication systems

### Indexer Contract

This service indexes committee data into the indexer service, making it searchable via the query service.

Create and update indexer messages include an `IndexingConfig` that provides the metadata controlling how the document is stored, searched, and access-checked in the index. Delete messages omit `IndexingConfig` — only the object ID is needed to remove the document. For the full field reference and message format details, see the [indexer service client guide](https://github.com/linuxfoundation/lfx-v2-indexer-service/blob/main/docs/client-guide.md).

For the data schemas, tags, access control values, parent references, and fulltext fields for all resource types — see [`docs/indexer-contract.md`](../../docs/indexer-contract.md).

## Development

### Prerequisites

- [**Go**](https://go.dev/): the service is built with the Go programming language [[Install](https://go.dev/doc/install)]
- [**Kubernetes**](https://kubernetes.io/): used for deployment of resources [[Install](https://kubernetes.io/releases/download/)]
- [**Helm**](https://helm.sh/): used to manage kubernetes applications [[Install](https://helm.sh/docs/intro/install/)]
- [**NATS**](https://docs.nats.io/): used to communicate with other LFX V2 services [[Install](https://docs.nats.io/running-a-nats-service/introduction/installation)]
- [**GOA Framework**](https://goa.design/): used for API code generation

#### GOA Framework

Follow the [GOA installation guide](https://goa.design/docs/2-getting-started/1-installation/) to install GOA:

```bash
go install goa.design/goa/v3/cmd/goa@latest
```

Verify the installation:

```bash
goa version
```

### Building and Development

#### 1. Generate Code

The service uses GOA to generate API code from the design specification. Run the following command to generate all necessary code:

```bash
make apigen

# or directly run the "goa gen" command
goa gen github.com/linuxfoundation/lfx-v2-committee-service/cmd/committee-api/design
```

This command generates:

- HTTP server and client code
- OpenAPI specification
- Service interfaces and types
- Transport layer implementations

#### 2. Set up resources and external services

The service relies on some resources and external services being spun up prior to running this service.

- [NATS service](https://docs.nats.io/): ensure you have a NATS server instance running and set the `NATS_URL` environment variable with the URL of the server

    ```bash
    export NATS_URL=nats://lfx-platform-nats.lfx.svc.cluster.local:4222
    ```

- [NATS key-value bucket](https://docs.nats.io/nats-concepts/jetstream/key-value-store): once you have a NATS service running, you need to create buckets used by the committee service.

    ```bash
    # if using the nats cli tool
    nats kv add committees --history=20 --storage=file --max-value-size=10485760 --max-bucket-size=1073741824
    nats kv add committee-settings --history=20 --storage=file --max-value-size=10485760 --max-bucket-size=1073741824
    nats kv add committee-members --history=20 --storage=file --max-value-size=10485760 --max-bucket-size=1073741824
    ```

#### 3. Export environment variables

**Core**

The listen port and bind interface are set with the `-p` (default `8080`) and `--bind` (default `*`) command-line flags, not environment variables.

| Environment Variable | Default | Required | Description |
|---|---|---|---|
| `LOG_LEVEL` | `info` | no | Log verbosity (`debug`, `info`, `warn`; any other value falls back to `info`) |
| `LOG_ADD_SOURCE` | `false` | no | Include source file/line in structured log output |

**NATS**

| Environment Variable | Default | Required | Description |
|---|---|---|---|
| `NATS_URL` | `nats://localhost:4222` | no | NATS server address |
| `NATS_TIMEOUT` | `10s` | no | NATS dial/connection timeout |
| `NATS_MAX_RECONNECT` | `3` | no | Maximum NATS reconnect attempts |
| `NATS_RECONNECT_WAIT` | `2s` | no | Delay between NATS reconnect attempts |
| `REPOSITORY_SOURCE` | `nats` | no | Storage backend: `nats` or `mock` (mock is for local dev/testing only) |
| `MESSAGING_SOURCE` | `nats` | no | Messaging backend for the committee publisher (indexer, FGA/access, member and domain events) and the email/invite senders: `nats` or `mock`. `mock` captures publishes in memory and skips notifications, so events never reach NATS; use it for local/test only. |

**Storage mode** (the default, `kv`, is what the service has always done)

| Environment Variable | Default | Required | Description |
|---|---|---|---|
| `STORAGE_MODE` | `kv` | no | Which store reads and writes: `kv` (NATS KV only), `dual` (reads KV; writes KV, then PostgreSQL), `dual-pg` (reads PostgreSQL; writes PostgreSQL, then KV) or `postgres` (PostgreSQL only); see [lfx-self-serve-ops#1197](https://github.com/linuxfoundation/lfx-self-serve-ops/issues/1197). Unset or blank is `kv`: the service reads and writes NATS KV exactly as it does without the setting. A value that is not one of the four, a mode that uses PostgreSQL without `POSTGRES_URL` or the `PG*` variables, or a PostgreSQL that cannot be reached or migrated in such a mode, stops the service at startup with an error naming the cause. A mode is never replaced by `kv` silently. The effective mode is logged at startup (`storage mode`) and exported as the `committee.storage.mode` metric. |

These tune the modes that write both stores (`dual` and `dual-pg`); they are not read in `kv` or `postgres`, and a value that is set and cannot be used stops the service at startup.

| Environment Variable | Default | Required | Description |
|---|---|---|---|
| `STORAGE_READ_COMPARE_RATE` | `0.01` | no | The fraction of reads, from `0` to `1`, that are also made against the secondary store and compared; the primary store's result is always the one returned. |
| `STORAGE_COMPARE_TIMEOUT` | `2s` | no | Bounds the extra read of a compared request (a Go duration). |
| `STORAGE_SECONDARY_WRITE_TIMEOUT` | `3s` | no | Bounds the copy of a write to the secondary store, which is made on the request's path: the most a degraded secondary store adds to a write. A failed or timed-out copy never fails the request; it is logged and counted (`committee.storage.secondary_write_failures`). |

In `dual`, `dual-pg` and `postgres`, PostgreSQL is connected to and migrated at startup whether or not `POSTGRES_ENABLED` is set, and unlike the flag's fail-open behavior below, a failure stops the service: those modes cannot run without it. With `kv`, the default, `POSTGRES_ENABLED` is the only thing that connects to PostgreSQL and nothing reads or writes the database. See [docs/postgres-schema.md](../../docs/postgres-schema.md#selecting-a-storage-mode) for what each mode does, what to watch, and the rollout order.

**Committee audit publisher** (disabled by default)

The merged indexer attribution SDK is adopted: refs use exact principals, actor
JWT evidence is optional, and the indexer owns retained identity/verification.
Both flags stay off by default; see the [publisher contract](../../docs/committee-audit.md)
for revision, retention and coordinated deployment prerequisites.

| Environment Variable | Default | Required | Description |
|---|---|---|---|
| `COMMITTEE_AUDIT_ENABLED` | `false` | no | Transactional committee/settings/member capture; requires `postgres` or `dual-pg` and real JWT authentication. Fences legacy index messages for the adopted types. |
| `COMMITTEE_AUDIT_OUTBOX_RETENTION` | — | for capture | Explicit positive policy duration; only confirmed-retired, broker-delivered records are pruned. Pending/PubAck-only records and revision lineage are retained. |
| `COMMITTEE_AUDIT_DISPATCH_ENABLED` | `false` | no | Start the bounded outbox relay, independently of capture; retained events can drain with capture off while normal source writes are paused. Requires PostgreSQL, NATS and an explicit retention policy. Invalid static dispatch configuration fails startup, and so does a missing, unreadable or non-RSA signing key in signer mode; after startup, missing/expired credentials, transient JWKS failures or failed renewals pause only dispatch and retry retained events. |
| `COMMITTEE_AUDIT_TOKEN_FILE` | — | for dispatch (or the signing key or token URL) | Private externally refreshed Heimdall service bearer file; read and validated for each delivery, never persisted in outbox events. |
| `COMMITTEE_AUDIT_SIGNER_KEY_FILE`, `COMMITTEE_AUDIT_SIGNER_KEY_ID` | — | for dispatch (or the token file or token URL) | Heimdall signing key (RSA PEM) the relay uses to mint its own 5-minute token for `COMMITTEE_AUDIT_PRINCIPAL` only; the key ID is found in `JWKS_URL` when unset. Mutually exclusive with `COMMITTEE_AUDIT_TOKEN_FILE` and `COMMITTEE_AUDIT_TOKEN_URL`. The key can sign any identity: see the trust note in the audit contract. |
| `COMMITTEE_AUDIT_TOKEN_URL`, `COMMITTEE_AUDIT_TOKEN_SA_FILE` | — | for dispatch (or the token file or signing key) | Heimdall token rule URL and the projected service-account token file the relay presents to it; Heimdall returns a short-lived token for the service account's policy principal and audience in the `Authorization` response header, verified against `COMMITTEE_AUDIT_PRINCIPAL`, `COMMITTEE_AUDIT_AUDIENCE` and `JWKS_URL`. No signing key is held. Mutually exclusive with the other two sources. |
| `COMMITTEE_AUDIT_PRINCIPAL`, `COMMITTEE_AUDIT_AUDIENCE` | — | for dispatch | Approved relay `@clients` identity and the indexer's accepted audience. Signature verification uses `JWKS_URL`. |

See [the audit contract and rollout runbook](../../docs/committee-audit.md) before
enabling either flag. Source projection bootstrap, approved publisher schemas,
private history permissions, credential refresh and reconciliation are rollout
requirements; merge/deployment alone is not an audit coverage start date.

**PostgreSQL** (off by default in `kv`; in the other modes it is the store, see above)

| Environment Variable | Default | Required | Description |
|---|---|---|---|
| `POSTGRES_ENABLED` | `false` | no | Feature flag. Only the exact value `true` turns PostgreSQL on; otherwise the service never connects, even if `POSTGRES_URL` is set. When on in `kv` mode, a missing URL, bad settings, an unreachable database or a failed migration is logged as an error and the service keeps running without PostgreSQL, so the database cannot take the service down. (In the other storage modes the same failures stop the service.) |
| `POSTGRES_URL` | — | when `POSTGRES_ENABLED=true`, unless the `PG*` variables are set | PostgreSQL connection string. With the flag on, the service connects and applies the schema migrations at startup. The URL carries a password: it is logged and returned in errors with the password removed. |
| `PGHOST`, `PGPORT`, `PGUSER`, `PGPASSWORD`, `PGDATABASE` | — (`PGPORT`: `5432`) | when `POSTGRES_ENABLED=true` or `STORAGE_MODE` needs PostgreSQL, and there is no `POSTGRES_URL` | The same connection as separate variables, used when `POSTGRES_URL` is not set (`POSTGRES_URL` wins when both are). The service builds the URL from them, as the newsletter service does, so the chart can read them from the keys of the RDS secret (`host`, `port`, `username`, `password`, `dbname`) and a rotated password reaches the pods through Reloader. `PGHOST`, `PGUSER`, `PGPASSWORD` and `PGDATABASE` are all needed, `PGHOST` must be a single host name or address (an IPv6 literal may carry its brackets), and `PGPORT` must be a number from 1 to 65535. They change nothing by themselves: in `kv` with `POSTGRES_ENABLED` off they are never read, and `POSTGRES_ENABLED` and `STORAGE_MODE` decide whether the service connects. |
| `PGSSLMODE`, `PGSSLROOTCERT` | chart: `require` and empty; driver default `prefer` | no | TLS for the connection. The driver reads these for any connection string that names no `sslmode`, including `POSTGRES_URL` (the URL built from the `PG*` variables names none). The chart sets `require`, which encrypts and refuses a server without TLS but does not verify the certificate; `verify-full` also verifies the certificate and needs the RDS CA bundle: set the chart value `database.caBundle.existingConfigMap` (for example `aws-rds-ca`, published by the trust-manager Bundle in `lfx-v2-argocd`), which mounts it and sets `PGSSLROOTCERT`, then set `PGSSLMODE` to `verify-full`. With no root certificate `verify-full` refuses every connection, so `require` stays the default; use `disable` only for a local database without TLS. A `sslmode` inside `POSTGRES_URL` takes precedence. |
| `POSTGRES_MAX_CONNS` | `10` | no | Connection pool size per process; must be a positive integer |
| `POSTGRES_READINESS_CHECK` | `false` | no | Set to `true` to make `/readyz` also ping PostgreSQL; in `kv` it needs `POSTGRES_ENABLED=true` too, since the service does not otherwise connect (opt-in, so a database outage does not remove pods from rotation in `kv` and `dual`, where the service does not depend on it; in `dual-pg` and `postgres` the storage's own readiness already pings PostgreSQL and NATS, flag or not). If PostgreSQL is enabled but could not be set up, the check reports not ready |

**Authentication**

| Environment Variable | Default | Required | Description |
|---|---|---|---|
| `AUTH_SOURCE` | `jwt` | no | Auth backend: `jwt` (verify real tokens) or `mock` (bypass auth for local dev) |
| `JWKS_URL` | — | when `AUTH_SOURCE=jwt` | Endpoint for verifying ID tokens and JWT access tokens |
| `JWT_AUDIENCE` | — | when `AUTH_SOURCE=jwt` | Expected audience claim on incoming JWTs. No runtime default; startup fails if empty (the Helm chart supplies it for deployments). |
| `JWT_AUTH_DISABLED_MOCK_LOCAL_PRINCIPAL` | — | no | Mock auth principal for local development (bypasses JWT validation when set; works with `AUTH_SOURCE=jwt` and `AUTH_SOURCE=mock`) |
| `JWT_AUTH_DISABLED_MOCK_LOCAL_EMAIL` | — | no | Email returned with the mock principal (used for audit stamps and invite flows) |

**Feature flags**

| Environment Variable | Default | Required | Description |
|---|---|---|---|
| `EMAILS_ENABLED` | — | no | Set to `true` to enable outbound email dispatch. Disabled by default. |
| `INVITES_ENABLED` | — | no | Set to `true` to enable the invite sender. Disabled by default. |

**Weekly brief / AI**

| Environment Variable | Default | Required | Description |
|---|---|---|---|
| `AI_SOURCE` | `fake` | no | Weekly-brief AI backend: `fake` (deterministic stub, no credentials needed) or `live` (calls LiteLLM) |
| `LITELLM_BASE_URL` | — | when `AI_SOURCE=live` | LiteLLM endpoint URL (e.g. `https://litellm.example.com`) |
| `LITELLM_API_KEY` | — | when `AI_SOURCE=live` | API key for the LiteLLM endpoint |
| `LITELLM_MODEL` | — | when `AI_SOURCE=live` | Model identifier (e.g. `anthropic/claude-sonnet-4-6`) |
| `WEEKLY_BRIEF_PROMPT_DIR` | — | when `AI_SOURCE=live` | Path to the ConfigMap-mounted directory containing `system_prompt` and `user_prompt_template`. If unset or the files cannot be loaded, the service starts but every live weekly-brief generation fails. |

**Query service (weekly brief sources)**

| Environment Variable | Default | Required | Description |
|---|---|---|---|
| `QUERY_SERVICE_URL` | — | no | Base URL of the query service. Set it to include query-service activity in weekly briefs. When unset, all weekly-brief data sources return zero results. |
| `QUERY_VOTE_TYPE` | `vote` | no | Resource type name for votes in the query service |
| `QUERY_VOTE_RESULT_TYPE` | `vote_result` | no | Resource type name for vote results |
| `QUERY_MAILING_LIST_TYPE` | `groupsio_mailing_list_message` | no | Resource type name for mailing list activity |
| `QUERY_SURVEY_TYPE` | `survey` | no | Resource type name for survey activity |
| `QUERY_PROJECT_MEMBERSHIP_TYPE` | `project_membership` | no | Resource type name for project membership events |

**M2M authentication (required when `QUERY_SERVICE_URL` is set)**

| Environment Variable | Default | Required | Description |
|---|---|---|---|
| `M2M_AUTH_CLIENT_ID` | — | when `QUERY_SERVICE_URL` set | Auth0 M2M client ID |
| `M2M_AUTH_PRIVATE_KEY` | — | when `QUERY_SERVICE_URL` set | RSA private key in PEM format for M2M client-assertion JWT |
| `M2M_AUTH_DOMAIN` | — | when `QUERY_SERVICE_URL` set | Auth0 tenant domain (e.g. `linuxfoundation-dev.auth0.com`) |
| `M2M_AUTH_AUDIENCE` | — | no | Auth0 M2M audience. The service provides no default; when unset, it sends an empty audience to Auth0. Set the query service's audience explicitly when required by your Auth0 configuration. |

**Deployment**

| Environment Variable | Default | Required | Description |
|---|---|---|---|
| `LFX_ENVIRONMENT` | `production` | no | Deployment environment: `production`/`prod`, `staging`/`stg`/`stage`, or `development`/`dev`; unrecognized values fall back to production. Controls the self-serve base URL default used in notification deep-links. |
| `LFX_SELF_SERVE_BASE_URL` | *(derived from `LFX_ENVIRONMENT`)* | no | Override for the self-serve front-end URL. Takes precedence over `LFX_ENVIRONMENT`. |

#### 4. Development Workflow

1. **Make design or implementation changes**: Edit files in the `design/` directory for design changes, and edit the other files for implementation changes.

2. **Regenerate code**: Run `make apigen` after design changes

3. **Build the service**:

   ```bash
   make build
   ```

4. **Run the service**:

   ```bash
   make run

   # or run with debug logs enabled
   LOG_LEVEL=debug make run

   # or run with the go command to set custom flags
   # -bind string   interface to bind on (default "*")
   # -d          enable debug logging (default false)
   # -p    string   listen port (default "8080")
   go run
   ```

   Once the service is running, make a request to the `/livez` endpoint to ensure that the service is alive.

   ```bash
    curl http://localhost:8080/livez
   ```

   You should get a 200 status code response with a text/plain content payload of `OK`.

5. **Run tests**:

   ```bash
   make test

   # or run go test to set custom flags
   go test . -v
   ```

   The PostgreSQL schema tests in `internal/infrastructure/postgres` need a real database and are
   skipped when `TEST_DATABASE_URL` is not set (on CI they fail instead). To run them, start a
   throwaway PostgreSQL bound to loopback and point the variable at it; see
   [docs/postgres-schema.md](../../docs/postgres-schema.md#running-the-tests):

   ```bash
   docker run -d --rm --name committee-pg -e POSTGRES_HOST_AUTH_METHOD=trust -e POSTGRES_DB=committee_test -p 127.0.0.1:5432:5432 postgres:16-alpine
   until docker exec committee-pg pg_isready -h 127.0.0.1 -U postgres -d committee_test >/dev/null 2>&1; do sleep 1; done
   TEST_DATABASE_URL='postgres://postgres@127.0.0.1:5432/committee_test?sslmode=disable' make test
   ```

6. **Lint the code**

   ```bash
   # From the root of the directory, run megalinter (https://megalinter.io/latest/mega-linter-runner/) to ensure the code passes the linter checks. The CI/CD has a check that uses megalinter.
   # GOTOOLCHAIN=auto lets the Go linters fetch the go.mod toolchain, as in CI.
   npx mega-linter-runner --env GOTOOLCHAIN=auto .
   ```

7. **Docker build + K8**

    ```bash
    # Build the dockerfile (from the root of the repo)
    docker build -t lfx-v2-committee-service:<release_number> .
    ```

    **Using default values** (suitable for a shared/staging cluster with existing NATS buckets and Heimdall):

    ```bash
    # Install the helm chart using default values
    make helm-install

    # Update an already-installed chart
    make helm-install
    ```

    **Using a local values override** (recommended for local development — lets you customise image tag, disable auth, etc.):

    ```bash
    # 1. Copy the example local values file (only needed once)
    cp charts/lfx-v2-committee-service/values.local.example.yaml \
       charts/lfx-v2-committee-service/values.local.yaml

    # 2. Edit values.local.yaml to suit your environment, then install:
    make helm-install-local

    # Preview what Kubernetes manifests will be rendered without installing:
    make helm-templates-local
    ```

    > `values.local.yaml` is gitignored — your local overrides will never be committed.

    ```bash
    # Check that the REST API is accessible by hitting the `/livez` endpoint (you should get a response of OK if it is working):
    #
    # Note: replace the hostname with the host from ./charts/lfx-v2-committee-service/templates/httproute.yaml
    curl http://lfx-api.k8s.orb.local/livez
    ```

### Authorization with OpenFGA

When deployed via Kubernetes, the committee service uses OpenFGA for fine-grained authorization control. The authorization is handled by Heimdall middleware before requests reach the service.

#### Configuration

OpenFGA authorization is controlled by the `openfga.enabled` value in the Helm chart:

```yaml
# In values.yaml or via --set flag
openfga:
  enabled: true  # Enable OpenFGA authorization (default)
  # enabled: false  # Disable for local development only
```

#### Local Development

For local development without OpenFGA:

1. Set `openfga.enabled: false` in your Helm values
2. All requests will be allowed through (after JWT authentication)
3. **Warning**: Never disable OpenFGA in production environments

### Add new API endpoints

Note: follow the [Development Workflow](#4-development-workflow) section on how to run the service code

1. **Update design files**: Edit the committee design file in `design/committee.go` to include specification of the new endpoint with all of its supported parameters, responses, and errors, etc.
2. **Regenerate code**: Run `make apigen` after design changes to generate the new Goa interfaces and types
3. **Implement code**: Implement the new endpoint in `service/` following the existing patterns. Add the necessary business logic to the use case layer in `internal/service/` if needed. Include comprehensive tests for the new endpoint.
4. **Update heimdall ruleset**: Ensure that `/charts/lfx-v2-committee-service/templates/ruleset.yaml` has the route and method for the endpoint set so that authentication is configured when deployed. If the endpoint modifies data (PUT, DELETE, PATCH), consider adding OpenFGA authorization checks in the ruleset for proper access control

### Adding New Business Logic

For complex committee operations that require multiple steps or external service integration:

1. **Extend Use Cases**: Add new methods to the `CommitteeWriter` interface in `internal/service/`
2. **Update Domain Models**: Modify committee models in `internal/domain/model/` if new data structures are needed  
3. **Extend Port Interfaces**: Update port interfaces in `internal/domain/port/` to support new storage or external service operations
4. **Implement Infrastructure**: Add concrete implementations in `internal/infrastructure/` for new external service integrations
5. **Add Tests**: Create comprehensive unit tests with mocks for all new components
