# LFX V2 Committee Service

This repository contains the source code for the LFX v2 platform committee service.

## Overview

The LFX v2 Committee Service is a RESTful API service that manages committees and their members within the Linux Foundation's LFX platform. It provides endpoints for creating, reading, updating, and deleting committees and committee members with built-in authorization and audit capabilities. Committees are associated with projects and can have hierarchical structures with parent-child relationships.

## File Structure

```bash
├── .github/                        # GitHub files
│   └── workflows/                  # GitHub Actions workflow files
├── charts/                         # Helm charts for running the service in kubernetes
├── cmd/                            # Services and tools (main packages)
│   ├── committee-api/              # Committee service code
│   │   ├── design/                 # API design specifications (Goa)
│   │   ├── service/                # Service implementation
│   │   ├── main.go                 # Application entry point
│   │   └── http.go                 # HTTP server setup
│   └── committee-cli/              # committee-cli operational tool
│       └── commands/               # Command and subcommand implementations
├── docs/                           # Feature and flow documentation
├── gen/                            # Generated code from Goa design
├── internal/                       # Internal service packages
│   ├── domain/                     # Domain logic layer (business logic)
│   │   ├── model/                  # Domain models and entities
│   │   └── port/                   # Repository and service interfaces
│   ├── service/                    # Service logic layer (use cases)
│   ├── infrastructure/             # Infrastructure layer
│   │   ├── auth/                   # Authentication implementations
│   │   ├── nats/                   # NATS storage implementation
│   │   ├── postgres/               # PostgreSQL schema migrations and runner (connection pool and startup migrations)
│   │   └── mock/                   # Mock implementations for testing
│   └── middleware/                 # HTTP middleware components
└── pkg/                            # Shared packages
```

## Key Features

- **RESTful API**: Full CRUD operations for committee and committee member management
- **NATS Messaging**: Inter-service communication for committee data retrieval via NATS subjects
- **Committee Hierarchies**: Support for parent-child committee relationships
- **Member Management**: Comprehensive committee member operations including roles, voting status, and organization details
- **Project Integration**: Committees are associated with projects for organizational structure
- **Clean Architecture**: Follows clean architecture principles with clear separation of domain, service, and infrastructure layers
- **NATS Storage**: Uses NATS key-value buckets for persistent committee data storage
- **Authorization**: JWT-based authentication with Heimdall middleware integration
- **OpenFGA Support**: Fine-grained authorization control for committee access (configurable)
- **Health Checks**: Built-in `/livez` and `/readyz` endpoints
- **Request Tracking**: Automatic request ID generation and propagation
- **Structured Logging**: JSON-formatted logs with contextual information
- **Committee Settings**: Configurable voting, membership, and access control settings

## Documentation

- [Invite & Application Flows](docs/invite-application-flows.md) — membership modes, invite/application lifecycle, state transitions, and edge cases
- [Indexer Contract](docs/indexer-contract.md) — authoritative reference for all messages sent to the indexer service
- [FGA Contract](docs/fga-contract.md) — authoritative reference for all messages sent to the fga-sync service
- [NATS Request-Reply Subjects](docs/nats-request-reply.md) — synchronous request/reply subjects served by this service for inter-service queries
- [Weekly Brief](docs/weekly-brief.md) — end-to-end generation pipeline, AI adapter and prompts, API access model, release gate, and how to add an activity source
- [NATS Storage Reference](docs/nats-storage.md) — KV buckets, Object Store, lookup/secondary-index key formats, streams, and incident tips
- [PostgreSQL Schema](docs/postgres-schema.md) — the schema the service can move its storage to, how each table and unique index maps to its NATS KV source, the migration rules, how to select a storage mode (`STORAGE_MODE`, default `kv`: NATS KV only, nothing reads or writes PostgreSQL) and roll it out or back, and how to run the schema tests
- [Storage Migration Runbook](docs/storage-migration-runbook.md) — the per-environment procedure for moving committee storage from NATS KV to PostgreSQL (`kv`, `dual`, `dual-pg`, `postgres`): entry and exit criteria for each mode, rollback, how to confirm the effective mode, and the writers outside the service to move first
- [Committee CLI](cmd/committee-cli/README.md) — operational tool for running data repair and sync tasks against the service

## Releases

### Creating a Release

To create a new release of the committee service:

1. Keep the committed chart placeholders in `charts/lfx-v2-committee-service/Chart.yaml`
   unchanged: `version: 0.0.1` and `appVersion: "latest"`. Do not bump them for
   template or configuration changes.

2. **After the pull request is merged**, create a GitHub release and choose the
   option for GitHub to also tag the repository. The tag must follow the format
   `v{version}` (e.g., `v0.2.0`). The `ko-build-tag.yaml` workflow derives both
   the published chart version and app version from that tag (`0.2.0`).

3. **The GitHub Actions workflow will automatically**:
   - Gate the release on the weekly-brief live LLM eval — see [Release gate](#release-gate-weekly-brief-live-llm-eval) below
   - Build and publish the container images (committee-api and committee-cli)
   - Package and publish the Helm chart to GitHub Pages
   - Publish the chart to GitHub Container Registry (GHCR)
   - Sign the chart with Cosign
   - Generate SLSA provenance
   - Dispatch `create-version-bump-pr.yml` on `lfx-v2-argocd` so staging and
     prod image tags and chart pins are opened as a pull request

### Release gate: weekly-brief live LLM eval

Every `v*` tag push runs the [working-group weekly-brief live LLM eval suite](evals/weekly-brief/README.md)
as a hard gate before any images, Helm charts, SBOMs, or cosign signatures
are published. The wiring lives in
[`.github/workflows/ko-build-tag.yaml`](.github/workflows/ko-build-tag.yaml),
which invokes the reusable
[`.github/workflows/weekly-brief-eval-live.yml`](.github/workflows/weekly-brief-eval-live.yml)
as a `needs:` dependency of the `publish` job. A failing eval aborts the
release.

Configuration in CI is **not via GitHub repository secrets**:

- `LITELLM_BASE_URL` and `LITELLM_MODEL` are pinned in the workflow's
  `env:` block. To change the endpoint or model, edit
  [`.github/workflows/weekly-brief-eval-live.yml`](.github/workflows/weekly-brief-eval-live.yml)
  and merge the change — defaults are
  `https://litellm.dev.v2.cluster.linuxfound.info` and `claude-sonnet-4-6`.
- `LITELLM_API_KEY` is fetched from **AWS Secrets Manager** at
  `/cloudops/managed-secrets/litellm/lfx-one-cicd`, via the OIDC role
  `arn:aws:iam::450177423209:role/lfx-v2-github-actions`. To rotate the
  key, update the AWS Secrets Manager entry — no workflow change required.

`ko-build-tag.yaml` grants the calling `eval-live` job
`permissions: id-token: write` so the called workflow's OIDC token
exchange with AWS can succeed; a reusable workflow cannot elevate
permissions beyond what its caller grants.

Missing credentials fail the workflow loudly rather than silently skipping
(the live test calls `t.Fatalf` under `-tags=live`). To validate against a
specific endpoint before cutting a release, run the workflow on demand via
**Actions → Weekly-Brief Live Eval → Run workflow**.

### Important Notes

- The `appVersion` in `Chart.yaml` should always remain `"latest"` in the committed code.
- During release, `ko-build-tag.yaml` supplies both chart `version` and `appVersion` from the git tag; the committed chart version remains `0.0.1`.
- The container image tags are automatically managed by the consolidated CI/CD pipeline using the git tag.
- Both container images (committee-api) and the Helm chart are published together in a single workflow.

## Development

To contribute to this repository:

1. Fork the repository
2. Commit your changes to a feature branch in your fork. Ensure your commits
   are signed with the [Developer Certificate of Origin
   (DCO)](https://developercertificate.org/).
   You can use the `git commit -s` command to sign your commits.
3. Keep the committed chart version placeholders unchanged when modifying chart templates or configuration; release automation supplies the published versions.
4. Submit your pull request

For detailed development instructions, including local setup, testing, and API development guidelines, see the [Committee API README](cmd/committee-api/README.md).

## Dependency vulnerability scanning

MegaLinter's OSV scan remains blocking. Its bundled Go 1.26-era analyzer cannot
load this service's Go 1.27 module, so vulnerability findings fall back to version
matching. Upgrading that analyzer is tracked in
[lfx-self-serve#6097](https://github.com/linuxfoundation/lfx-self-serve/issues/6097);
do not disable scanning or downgrade the service's Go minor to work around it.

When a scanner table appears to report an installed version as already fixed,
inspect the complete affected ranges in its JSON output and the source advisory:

```bash
osv-scanner scan source --format json \
  --experimental-exclude .git --experimental-exclude gen \
  --experimental-exclude megalinter-reports --experimental-exclude templates \
  --recursive .
```

The [verified GO-2026-6278 record][websocket-advisory] at Go vulnerability-database
revision `0db6d52` (2026-11-23) includes a reintroduced range starting at WebSocket
`v1.5.3`, fixed at `v1.5.4-0.20240701034025-d67f41855da4`. The
[upstream fix][websocket-mask-fix] postdates the `v1.5.3` tag, so this module pins
that exact fix commit rather than suppressing the advisory. A single fixed-version
table cell or stale lookup response is not evidence that a package is unaffected.

[websocket-advisory]: https://raw.githubusercontent.com/golang/vulndb/0db6d52dd97bd2ece1030efae06302b118182e83/data/osv/GO-2026-6278.json
[websocket-mask-fix]: https://github.com/gorilla/websocket/commit/d67f41855da42d7bccd9ef050c49f7e54e783b95

## License

Copyright The Linux Foundation and each contributor to LFX.

This project’s source code is licensed under the MIT License. A copy of the
license is available in `LICENSE`.

This project’s documentation is licensed under the Creative Commons Attribution
4.0 International License \(CC-BY-4.0\). A copy of the license is available in
`LICENSE-docs`.
