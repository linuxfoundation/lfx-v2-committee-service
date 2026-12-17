# committee-cli

A CLI tool for running operational tasks against the committee service. Commands are designed to be run manually by engineers or as one-off Kubernetes Jobs after incidents or data migrations.

## Why this exists

As services grow, there is a recurring need to reprocess data, apply corrections, or back-fill attributes — either to fix bugs, recover from incidents, or support new features. The CLI pattern addresses this by providing a single binary with shared infrastructure wiring, a consistent command/subcommand structure, dry-run support, structured output, and a deterministic exit code.

This is intended to replace the `scripts/migrations/` folder over time. Individual scripts are a simpler starting point, but they do not scale well: each one duplicates connection setup, lacks a shared contract for dry-run and statistics, and is harder to test. The CLI reuses the existing service and domain layers, which means every command benefits from the same NATS wiring, port abstractions, and orchestrators already in production.

## Usage

```text
committee-cli <command> <subcommand> [subcommand flags]
```

### Environment variables

| Env var | Default | Description |
|---|---|---|
| `NATS_URL` | `nats://localhost:4222` | NATS server address |
| `NATS_TIMEOUT` | `120s` | NATS connection dial/timeout (`nats.Timeout`); KV operations use caller context deadlines |
| `OPENSEARCH_URL` | `http://localhost:9200` | OpenSearch base URL (`sync member-cdp-org-id`) |
| `OPENSEARCH_INDEX` | `resources` | OpenSearch resources index (`sync member-cdp-org-id`) |
| `LOG_LEVEL` | `debug` | Log verbosity (e.g. `info`) |
| `POSTGRES_URL` | | PostgreSQL connection string; required by `storage migrate`, `storage verify` and `storage flip`, and by every command in `dual`, `dual-pg` and `postgres`. Holds a credential and is never logged. Instead of it you can set `PGHOST`, `PGUSER`, `PGPASSWORD` and `PGDATABASE` (and `PGPORT`, default `5432`), which the CLI turns into the same connection; `POSTGRES_URL` wins when both are set. `PGSSLMODE` and `PGSSLROOTCERT` choose TLS |
| `POSTGRES_MAX_CONNS` | `10` | PostgreSQL pool size (`storage migrate`, `storage verify`, `storage flip`, and every command in `dual`, `dual-pg` and `postgres`). Those modes refuse a pool of one connection, because a member scan holds a connection while the command reads the store again |
| `STORAGE_MODE` | `kv` | The store mode, shared with the API (`kv`, `dual`, `dual-pg`, `postgres`). Unset is `kv`, as before. A value that is not recognized, or a mode that needs PostgreSQL without `POSTGRES_URL` or the `PG*` variables (or with a PostgreSQL that cannot be reached or is not migrated), stops a command that connects before it runs; commands that need no infrastructure ignore it. In `dual`, `dual-pg` and `postgres` the commands that write committee data write through the composite store, so a change reaches both stores; the audit syncs go through the composite too, and only the KV maintenance commands (the index backfillers, the exports, and `storage migrate`, `verify` and `flip`) use KV in every mode |
| `STORAGE_READ_COMPARE_RATE`, `STORAGE_COMPARE_TIMEOUT`, `STORAGE_SECONDARY_WRITE_TIMEOUT` | `0.01`, `2s`, `3s` | Tune `dual` and `dual-pg`, as for the API; not read in the other modes |

### Commands

#### `report v1-audit-history`

Always-offline, dry-run-only planner for raw V1 committee audit NDJSON and an
optional fixed ID mapping manifest. It runs before infrastructure initialization
and never writes resources, publishes, looks up users or imports history. Stdout
contains only counts and safe line-number/reason diagnostics. Optional
`--plan-output` creates a new 0600 private file of frozen indexer
`historical_import` events (no credentials); this command never sends them. See
[the complete schema/mapping and safety runbook](../../docs/v1-audit-history.md).

```bash
committee-cli report v1-audit-history \
  --input ~/scratch/v1-committee-audit.ndjson --source dev-v1
```

Use `--mappings <file>` for explicit IDs, `--committee-id` for legacy committee
scope, and `--max-records` for a bounded preview. Missing mappings are reported,
never invented; each event's revision is its source time in microseconds. Exit 1
indicates invalid input or a processing/output failure; exit 0 does not mean all
source rows were importable. Sending is `sync v1-audit-history-import`.

`--print-indexer-policy <client>@clients` prints the indexer audit policy entry
that admits the import publisher (`committee-v1-import`) for that machine client,
approved only for `historical_import`, and exits.

#### `audit status`, `audit bootstrap`, `audit replay`, `audit retire`, `audit prune`

All `audit` operations connect only to PostgreSQL and do not require NATS to be reachable.
The commands use the revised principal/JWT attribution SDK. Profile-bearing
old payloads are rejected, not converted. See the [publisher contract](../../docs/committee-audit.md)
for evidence, reindex semantics, retention and compatibility prerequisites.

Operational commands for the private retained outbox (PostgreSQL required):

```text
committee-cli audit status
committee-cli audit bootstrap --committee <uid> --dry-run
committee-cli audit bootstrap --committee <uid>
committee-cli audit replay --event-id <original-event-id> --dry-run
committee-cli audit replay --event-id <original-event-id>
committee-cli audit status --event-id <original-event-id>
committee-cli audit retire --event-id <original-event-id> --delivery-attempt <verified-attempt> --confirmed-persisted
committee-cli audit prune
```

Bootstrap requires PostgreSQL-primary `STORAGE_MODE`, retains current committee,
settings and member projections with their authoritative revisions, and creates
**no historical mutation**. Dry-run validates the complete selection without
inserting outbox rows. Replay reschedules the original immutable retained bytes;
it never invents refreshed actor evidence or bypasses indexer erasure fences. Each
explicit bootstrap is a fresh projection operation; stored-event retries retain
the original identity/time. Retirement requires operator-confirmed indexer persistence,
not just PubAck, and matches the independently verified delivery attempt from
`audit status --event-id`. Retirement dry-run checks the same eligibility; replay
invalidates old confirmations. Prune uses bounded 1,000-row committed batches and
`COMMITTEE_AUDIT_OUTBOX_RETENTION`, and leaves pending,
unretired and revision-lineage records intact. Status emits
retained/pending counts and oldest pending age, not personal audit payloads.
The API's separately enabled relay performs delivery.

With `COMMITTEE_AUDIT_ENABLED=true`, source repair commands select the audited
store and explicit service attribution. Legacy storage-changing operations and
`sync reindex*`/`sync backfill*`/`sync repair-settings-index` commands are refused while auditing is active;
complete storage cutover before enabling audit capture. Run the CLI with the
service's audit settings: with `COMMITTEE_AUDIT_ENABLED=true` it also requires
`COMMITTEE_AUDIT_OUTBOX_RETENTION` (a positive duration, such as the service's
`720h`) and stops at startup without it. See the
[audit contract and runbook](../../docs/committee-audit.md).

#### `report v1-audit-history-reconcile`

Checks each sent import event against the indexer's stored history
(`resource-history-v1` in OpenSearch) and records it in the state journal as
persisted, missing, erased or conflict. It runs without NATS and writes only the
journal. `complete: true` means every event is persisted or erased. See
[Dispatch and reconciliation](../../docs/v1-audit-history.md#dispatch-and-reconciliation).

| Flag | Default | Description |
|---|---|---|
| `--events` | | The frozen events file that was sent |
| `--state` | | The import's state journal |
| `--opensearch-url` | `$OPENSEARCH_URL`, else `http://localhost:9200` | OpenSearch base URL, without credentials |

#### `sync v1-audit-history-import`

Sends a reviewed frozen events file from `report v1-audit-history --plan-output`
to the indexer, recording each broker acknowledgement in the state journal.
Without `--apply` it only reports what it would send. Never-sent events go first,
in file order; a published event without history is re-sent, with the same bytes
and identity, after `--republish-after`, from what is left of `--max-events`.
Persisted, erased and conflicting events are never sent again. See
[Dispatch and reconciliation](../../docs/v1-audit-history.md#dispatch-and-reconciliation).

| Flag | Default | Description |
|---|---|---|
| `--events` | | Frozen events file |
| `--state` | | State journal, created (0600) by the first `--apply` run and bound to the events file |
| `--apply` | `false` | Publish |
| `--authorization-file` | | With `--apply`, this or `--signer-key-file`: a 0600 file holding the dedicated import client's bearer token, read once per run |
| `--signer-key-file` | | With `--apply`, this or `--authorization-file`: the Heimdall signing key (PEM; a regular file others cannot read). Tokens for `--principal` are minted, checked against the JWKS and renewed during the run. See [Import events](../../docs/v1-audit-history.md#import-events) |
| `--principal` | | Signer mode, required: the dedicated import principal (`<name>@clients`) bound to `committee-v1-import` in the indexer's audit policy. Signer mode also requires `COMMITTEE_AUDIT_PRINCIPAL` (the live relay's principal) in the environment and refuses a `--principal` equal to it |
| `--audience` | | Signer mode, required: an audience **only the indexer** accepts (for example `lfx-v2-indexer-service`); the token travels inside every published event, so a shared audience would make it replayable |
| `--jwks-url` | `$JWKS_URL` | Signer mode: Heimdall JWKS URL used to check each minted token |
| `--signer-key-id` | | Signer mode, optional: the signing key ID; resolved from the JWKS when empty |
| `--max-events` | `100` | Maximum events published in this run (1..10000) |
| `--republish-after` | `15m` | Wait before re-sending a published event with no history (at least `5m`) |
| `--sleep` | `200ms` | Pause between publishes |

**Output:** Structured JSON log line at the end of the run (`... complete`, or `... failed` at `ERROR` with partial counts) with fields `failed`, `apply`, `events`, `sent`, `would_send`, `retried`, `broker_duplicate`, `awaiting_history`, `persisted`, `erased`, `conflicts`, `limited`.

#### `sync total-members-attribute`

Reconciles `CommitteeBase.TotalMembers` against the actual member count in the primary store for `STORAGE_MODE` (KV in `kv` and `dual`, PostgreSQL in `dual-pg` and `postgres`). Drift can occur when a member event is missed or a consumer is lagged, or for committees whose members all existed before the member-event consumer did.

A real run recounts each committee with `RecountTotalMembers`, which counts the members and writes the counter in one step in the primary store, and replicates a changed committee to the secondary store in the dual modes. It then publishes the changed committee to the legacy `lfx.index.committee` subject, as the member-event handler does (under audit that subject is dropped and the reindex event below updates the index instead); a failed publish counts as a failure. `--dry-run` compares the stored counter with the listed members and writes nothing.

The command is allowed while audit capture is enabled (`COMMITTEE_AUDIT_ENABLED=true`). It runs as the service actor, and each changed counter is recorded as a reindex (projection) outbox event with no new authoritative audit revision, which the relay then delivers to the indexer; an unchanged counter records nothing.

`--drift-only` (PostgreSQL primary only: `dual-pg` and `postgres`) recounts just the committees whose counter differs from their member rows. It pages through them in uid order with one PostgreSQL query per batch of 100 and recounts each once, so a committee whose recount keeps failing cannot hold back the ones after it, and a run with nothing to repair is one read-only query. It exits non-zero when the drift query failed or any committee failed, and the error names the failed committees. With `--dry-run` it lists every drifting committee and writes nothing. This is the mode to run on a schedule: the CronJob manifest [`manifests/total-members-reconcile-cronjob.yaml`](../../manifests/total-members-reconcile-cronjob.yaml) runs it hourly, and its header has the runbook. It repairs counters that no member event will correct: committees counted before the member-event consumer existed and committees whose member events were lost.

A committee can fail after its counter was repaired, when the index publish after the recount fails. A later `--drift-only` run no longer lists it, since its counter is right, so rerun it with `--committee-uid`: a run for one named committee publishes it to the index even when its counter is already right. With audit capture on, the outbox delivers the reindex event and retries it, so no rerun is needed for the index.

**Subcommand flags**

| Flag | Default | Description |
|---|---|---|
| `--committee-uid` | `""` | Limit sync to a single committee |
| `--project-uid` | `""` | Limit sync to committees belonging to a project |
| `--sleep` | `0` | Wait between each update to reduce indexer pressure (e.g. `200ms`, `1s`) |
| `--dry-run` | `false` | Compute diffs without writing |
| `--drift-only` | `false` | Recount only the committees whose counter differs from their member rows (PostgreSQL primary only); cannot be combined with `--committee-uid`, `--project-uid` or `--sleep` |

**Exit code:** `0` if no committees failed, `1` otherwise.

**Output:** Structured JSON log line on completion with fields `total`, `updated`, `skipped`, `failed`, `duration_ms`, `rate_per_sec`.

**Examples**

Recount only the drifting committees (PostgreSQL primary), as the scheduled job does:
```sh
STORAGE_MODE=dual-pg POSTGRES_URL=... NATS_URL=nats://localhost:4222 \
  committee-cli sync total-members-attribute --drift-only --dry-run
```

Dry-run across all committees (safe first step):
```sh
NATS_URL=nats://localhost:4222 LOG_LEVEL=debug \
  committee-cli sync total-members-attribute --dry-run
```

Full run with a 200ms pause between updates:
```sh
NATS_URL=nats://localhost:4222 \
  committee-cli sync total-members-attribute --sleep=200ms
```

Target a single committee:
```sh
NATS_URL=nats://localhost:4222 \
  committee-cli sync total-members-attribute --committee-uid=abc-123
```

#### `sync members-by-committee-index`

Backfills the committee→member secondary index (`lookup/committee-members-by-committee/<committeeUID>.<memberUID>`) for members that existed before the index was introduced. The new `ListMembersByCommittee` implementation reads exclusively from this index, so this command must be run against each environment before deploying the updated service.

**Subcommand flags**

| Flag | Default | Description |
|---|---|---|
| `--committee-uid` | `""` | Limit backfill to members of a single committee |
| `--sleep` | `0` | Wait between each write to reduce pressure (e.g. `200ms`, `1s`) |
| `--dry-run` | `false` | Log what would be written without writing |

**Exit code:** `0` if no members failed, `1` otherwise.

**Output:** Structured JSON log line on completion with fields `total`, `updated`, `skipped`, `failed`, `duration_ms`, `rate_per_sec`.

The command is idempotent — index entries are written with write-if-absent semantics and `ErrKeyExists` is treated as success, so re-running is safe.

**Examples**

Dry-run to preview scope (safe first step):
```sh
NATS_URL=nats://localhost:4222 LOG_LEVEL=info \
  committee-cli sync members-by-committee-index --dry-run
```

Full backfill with a 100ms pause between writes:
```sh
NATS_URL=nats://localhost:4222 \
  committee-cli sync members-by-committee-index --sleep=100ms
```

Backfill a single committee:
```sh
NATS_URL=nats://localhost:4222 \
  committee-cli sync members-by-committee-index --committee-uid=abc-123
```

#### `sync reindex-applications`

Re-publishes all committee applications from NATS KV to OpenSearch (via the indexer) and OpenFGA (via fga-sync). This command is required after deploying the `committee_application` FGA type to migrate existing applications from the old `committee:{uid}#viewer` access-check object to the new per-application `committee_application:{uid}#viewer` object. Run once per environment immediately after deploying the service version that introduces the new FGA type.

For each application the command publishes two messages:
- An indexer `ActionUpdated` message with `AccessCheckObject: committee_application:{uid}` so query-service search enforces the correct applicant/auditor boundary.
- An `update_access` FGA message writing `committee_application:{uid}#committee@committee:{committeeUID}` and (when the applicant email resolves to an LFID) `committee_application:{uid}#applicant@user:{username}`.

**Subcommand flags**

| Flag | Default | Description |
|---|---|---|
| `--committee-uid` | `""` | Limit reindex to applications of a single committee |
| `--sleep` | `0` | Wait between each application publish (e.g. `200ms`, `1s`) |
| `--dry-run` | `false` | Log what would be published without writing |

**Exit code:** `0` if no applications failed, `1` otherwise.

**Output:** Structured JSON log line on completion with fields `total`, `updated`, `skipped`, `failed`, `duration_ms`, `rate_per_sec`.

**Examples**

Dry-run to preview scope (safe first step):
```sh
NATS_URL=nats://localhost:4222 LOG_LEVEL=info \
  committee-cli sync reindex-applications --dry-run
```

Full reindex with a 200ms pause between applications:
```sh
NATS_URL=nats://localhost:4222 \
  committee-cli sync reindex-applications --sleep=200ms
```

Reindex a single committee's applications:
```sh
NATS_URL=nats://localhost:4222 \
  committee-cli sync reindex-applications --committee-uid=abc-123
```

#### `sync reindex-invites`

Re-publishes all committee invites from NATS KV to OpenSearch (via the indexer) and OpenFGA (via fga-sync). For each invite, the command fetches the parent committee's base and settings, backfills `committee_name` (if missing) and recomputes `organization_required` (`enable_voting || business_email_required`), persists any changed fields back to NATS KV, then publishes the updated invite to the indexer and access-control subjects.

Committee base and settings are fetched once per unique committee UID and cached for the duration of the run. If the committee fetch fails the invite is published as-is without modifying its stored fields.

**Subcommand flags**

| Flag | Default | Description |
|---|---|---|
| `--committee-uid` | `""` | Limit reindex to invites of a single committee |
| `--sleep` | `0` | Wait between each invite publish (e.g. `200ms`, `1s`) |
| `--dry-run` | `false` | Log what would be published and updated without writing |

**Exit code:** `0` if no invites failed, `1` otherwise.

**Output:** Structured JSON log line on completion with fields `total`, `updated`, `skipped`, `failed`, `duration_ms`, `rate_per_sec`.

**Examples**

Dry-run to preview scope (safe first step):
```sh
NATS_URL=nats://localhost:4222 LOG_LEVEL=info \
  committee-cli sync reindex-invites --dry-run
```

Full reindex with a 200ms pause between invites:
```sh
NATS_URL=nats://localhost:4222 \
  committee-cli sync reindex-invites --sleep=200ms
```

Reindex a single committee's invites:
```sh
NATS_URL=nats://localhost:4222 \
  committee-cli sync reindex-invites --committee-uid=abc-123
```

#### `sync document-audit-users`

Backfills `created_by` and `updated_by` user profile objects on committee link folders, links, and document metadata stored in NATS KV, then publishes indexer `ActionUpdated` messages so OpenSearch carries display names ahead of the BFF Shared By mapping follow-up.

**Subcommand flags**

| Flag | Default | Description |
|---|---|---|
| `--update` | `false` | Write KV changes and publish indexer messages (default is preview-only) |
| `--sleep` | `0` | Pause between auth-service profile lookups (e.g. `200ms`, `1s`) |
| `--committee-uid` | `""` | Limit migration to one committee |
| `--resource-type` | `""` | Optional filter: `folder`, `link`, or `document` |
| `--reindex-only` | `false` | Re-publish indexer messages without KV writes (recovery after partial migration) |

**Exit code:** `0` on success, `1` on failure.

**Examples**

Preview all document resources (default):

```sh
NATS_URL=nats://localhost:4222 \
  committee-cli sync document-audit-users
```

Apply for one committee with rate limiting:

```sh
committee-cli sync document-audit-users \
  --update --committee-uid=<uid> --sleep=200ms
```

Migrate documents only:

```sh
committee-cli sync document-audit-users \
  --update --resource-type=document --sleep=200ms
```

#### `sync backfill-weekly-brief-index`

Emits an indexer message for every group weekly brief stored in NATS KV, regardless of state. Use this immediately after deploying the live indexer emission (LFXV2-3046) to ensure briefs that pre-date the emission are visible in the query service.

The command walks all keys in the `group-weekly-brief-uid-index` KV bucket (key format: `{committee_uid}.{yyyymmdd}`), fetches each brief from `group-weekly-briefs`, and publishes an `ActionUpdated` indexer message on `lfx.index.group_weekly_brief`. All brief states are indexed (`generating`, `generated`, `edited`, `error`, etc.). A publish failure for one brief is logged and counted as `failed` without aborting the run.

An absent `group-weekly-brief-uid-index` bucket (fresh deployment, no briefs yet) is treated as empty — the command completes with zero work rather than returning an error.

The command is idempotent — republishing an already-indexed brief causes the indexer to overwrite its record with the current KV state, which is safe.

**Subcommand flags**

| Flag | Default | Description |
|---|---|---|
| `--committee-uid` | `""` | Limit backfill to briefs of a single committee |
| `--sleep` | `0` | Wait between each publish to reduce indexer pressure (e.g. `200ms`, `1s`) |
| `--dry-run` | `false` | Log what would be published without actually publishing |

**Exit code:** `0` if no briefs failed, `1` otherwise.

**Output:** Structured JSON log line on completion with fields `total`, `updated`, `skipped`, `failed`, `duration_ms`, `rate_per_sec`.

**When to run:** once, against each environment, after the live-emission service version is deployed. Use `--dry-run` first to verify scope. If the indexer is backlogged, add `--sleep=200ms` to pace publishes.

**Examples**

Dry-run to preview scope (safe first step):
```sh
NATS_URL=nats://nats.lfx.svc:4222 LOG_LEVEL=info \
  committee-cli sync backfill-weekly-brief-index --dry-run
```

Full backfill with a 200ms pause between publishes:
```sh
NATS_URL=nats://nats.lfx.svc:4222 \
  committee-cli sync backfill-weekly-brief-index --sleep=200ms
```

Backfill a single committee:
```sh
NATS_URL=nats://nats.lfx.svc:4222 \
  committee-cli sync backfill-weekly-brief-index --committee-uid=abc-123
```

#### `sync member-cdp-org-id`

Repairs committee members that store a **CDP organization UUID** in `organization.id` (self-serve PR #779). Discovers affected members via OpenSearch (`committee_member` docs with UUID `data.organization.id`), loads each from NATS KV, resolves the canonical **b2b_org Salesforce SFID** via member-service (NATS `lfx.member.b2b_org_lookup_by_website`, matched by organization name/website), and updates through the writer orchestrator (reindexes + fixes the by-organization secondary index).

Use `--committee-uid` or `--member-uid` to scope via indexed NATS reads instead of the OpenSearch discovery query.

The repair is an internal write: it is not rejected by the committee's organization or voting rules, so clearing an unresolved id on a committee that requires an organization succeeds; the member then has an `organization_missing` [data issue](../../docs/indexer-contract.md#data-issues) unless it still has both an organization name and website.

Tracked in [LFXV2-2647](https://linuxfoundation.atlassian.net/browse/LFXV2-2647).

**Subcommand flags**

| Flag | Default | Description |
|---|---|---|
| `--committee-uid` | `""` | Limit repair to members of a single committee |
| `--member-uid` | `""` | Limit repair to a single committee member |
| `--opensearch-url` | `$OPENSEARCH_URL` | Override OpenSearch base URL |
| `--opensearch-index` | `$OPENSEARCH_INDEX` | Override OpenSearch resources index |
| `--clear-unresolved` | `false` | When SFID cannot be resolved, clear `organization.id` (keep name/website) |
| `--sleep` | `0` | Wait between each write (e.g. `200ms`, `1s`) |
| `--dry-run` | `true` | Log planned repairs without writing (pass `--dry-run=false` to apply) |

**Examples**

Dry-run:
```sh
NATS_URL=nats://localhost:4222 \
OPENSEARCH_URL=http://localhost:9200 \
  committee-cli sync member-cdp-org-id
```

Apply repairs:
```sh
NATS_URL=nats://localhost:4222 \
OPENSEARCH_URL=http://localhost:9200 \
  committee-cli sync member-cdp-org-id --dry-run=false --sleep=200ms
```

#### `sync member-data-issues`

Recomputes every committee member's `data_issues` (`organization_missing`, `organization_not_member`, `voting_status_missing`; see [Data Issues](../../docs/indexer-contract.md#data-issues)) against the committee's current settings, checking each organization id against member-service (`lfx.member.b2b_org_lookup`, memoized per id). Members whose codes changed are written straight to storage (no validation, no member event, no access-control message) and re-indexed with an `ActionUpdated` indexer message, for the member record and its [roster record](../../docs/indexer-contract.md#committee-member-roster). With `--reindex --dry-run=false` every member is re-indexed, which is how existing members get their roster records after the release that introduced them. It flags organization ids; it never clears them. Idempotent; run it once after deploying the release that introduced `data_issues`, and again whenever the stored codes are in doubt.

The `SUMMARY sync member-data-issues` log line counts members per code and breaks `organization_not_member` down into members holding the v1 placeholder account and members created or updated after `--since` (by default the release that started clearing such ids on write), to locate any write path that still stores them. When a lookup fails, the member keeps its stored `organization_not_member` result and is counted in `org_lookup_unknown`.

Each write re-reads the member and then its committee's settings, so a settings change during the run is not overwritten with the settings read at its start, and re-reads the settings after the write, recomputing the member if they changed meanwhile. Members that are skipped as current, and every member of a dry run, are judged against settings read once per committee, a member the write path finds already current is left unwritten without a later read, and a written member's settings are not read again after its post-write check, so after the scan the run re-reads each such committee; if `enable_voting` or `business_email_required` changed during the run, it fails and names the committees to rerun with `--committee-uid`. If a member is stored but its re-index fails, the run fails and a plain rerun skips that member, since its stored codes are now current: rerun with `--reindex`, which also re-indexes members whose codes did not change (counted in `reindexed_unchanged`). Every read is strict, so a member that cannot be read fails the run instead of being skipped. Without a filter the run scans every member; `--committee-uid` reads only that committee's members, through the by-committee index (`lookup/committee-members-by-committee/`), so it takes time in proportion to the committee and a member of another committee that cannot be read does not fail it. An index entry whose member no longer exists is skipped with a warning, not counted as a failed read; a member missing from the index is not seen, so run [`sync members-by-committee-index`](#sync-members-by-committee-index) first if the index is in doubt. In the `postgres` and `dual-pg` modes the read is a `WHERE committee_uid` query. A member whose committee no longer exists has no settings to compute its codes against: it is skipped with a warning and counted in `orphaned`, and does not fail the run. The `kv` and `dual` modes leave such members behind, and the `postgres` and `dual-pg` modes hold the ones that `storage migrate` copied from KV, since PostgreSQL has no foreign keys. The same holds for a committee deleted while the run is in progress: its members are skipped as orphans, and the post-scan settings check leaves it out. [`storage prune-orphans`](#storage-prune-orphans) removes such members, but runs only in the `kv` and `dual` modes and not while `COMMITTEE_AUDIT_ENABLED=true`. `--reindex` is refused while `COMMITTEE_AUDIT_ENABLED=true`, because the audited publisher does not publish member index messages; use the audit bootstrap/replay workflow instead.

**Subcommand flags**

| Flag | Default | Description |
|---|---|---|
| `--committee-uid` | `""` | Limit the run to members of a single committee (reads only that committee's members) |
| `--member-uid` | `""` | Limit the run to a single committee member |
| `--reindex` | `false` | Also re-index members whose stored codes are already current |
| `--since` | `2026-07-09T17:34:07Z` | `organization_not_member` members created or updated after this RFC 3339 time are counted separately |
| `--sleep` | `0` | Wait after each new organization lookup (e.g. `50ms`) |
| `--dry-run` | `true` | Log and count the changes without writing (pass `--dry-run=false` to apply) |

**Exit code** — non-zero if any member failed to be read, written or re-indexed, if a member's committee could not be read for any reason other than being gone, or if a committee's settings changed during the run (or could not be re-read after the scan).

**Examples**

Dry-run:
```sh
NATS_URL=nats://localhost:4222 committee-cli sync member-data-issues
```

Apply:
```sh
NATS_URL=nats://localhost:4222 committee-cli sync member-data-issues --dry-run=false
```

To run it in a cluster, use the Job manifest [`manifests/member-data-issues-job.yaml`](../../manifests/member-data-issues-job.yaml). Its header has the runbook: a dry run, an audit outbox baseline, the apply, and a verifying dry run.

#### `sync member-avatar-attribute`

Backfills or refreshes the `avatar` field on committee member records from the auth-service `user_metadata.picture` attribute. Use `--sleep` to respect Auth0 rate limits when running across large committees. The command is idempotent — re-running updates the stored avatar to the current auth-service value. Pass `--missing-only` to skip members who already have an avatar.

**Subcommand flags**

| Flag | Default | Description |
|---|---|---|
| `--committee-uid` | `""` | Limit backfill to members of a single committee |
| `--missing-only` | `false` | Only enrich members whose avatar is currently empty |
| `--sleep` | `0` | Wait between each auth-service lookup (e.g. `200ms`, `1s`) |
| `--dry-run` | `true` | Compute what would be written without writing (pass `--dry-run=false` to apply) |

**Exit code:** `0` if no members failed, `1` otherwise.

**Output:** Structured JSON log line on completion with fields `total`, `updated`, `skipped`, `failed`, `duration_ms`, `rate_per_sec`.

**Examples**

Dry-run across all committees (safe first step):
```sh
NATS_URL=nats://localhost:4222 LOG_LEVEL=info \
  committee-cli sync member-avatar-attribute
```

Apply only to members with missing avatars, rate-limited:
```sh
NATS_URL=nats://localhost:4222 \
  committee-cli sync member-avatar-attribute --dry-run=false --missing-only --sleep=200ms
```

Refresh all avatars for a single committee:
```sh
NATS_URL=nats://localhost:4222 \
  committee-cli sync member-avatar-attribute --dry-run=false --committee-uid=abc-123
```

#### `sync member-project-attribute`

Reconciles each committee member's denormalized `project_uid` and `project_slug` against the parent committee's stored values. Members created before the denormalization was introduced (LFXV2-1442) carry empty `project_uid` fields, which the Org Lens by-organization read silently drops from the project-family filter. Re-running is safe; members already matching their committee are skipped.

`--committee-uid` and `--project-uid` are mutually exclusive.

**Subcommand flags**

| Flag | Default | Description |
|---|---|---|
| `--committee-uid` | `""` | Limit repair to members of a single committee |
| `--project-uid` | `""` | Limit repair to members whose committee belongs to this project |
| `--sleep` | `0` | Wait between each member write (e.g. `200ms`, `1s`) |
| `--dry-run` | `true` | Compute what would be written without writing (pass `--dry-run=false` to apply) |

**Exit code:** `0` if no members failed, `1` otherwise.

**Output:** Structured JSON log line on completion with fields `total`, `updated`, `skipped`, `failed`, `duration_ms`, `rate_per_sec`.

**Examples**

Dry-run across all committees (safe first step):
```sh
NATS_URL=nats://localhost:4222 LOG_LEVEL=info \
  committee-cli sync member-project-attribute
```

Apply to all members with a 200ms pause:
```sh
NATS_URL=nats://localhost:4222 \
  committee-cli sync member-project-attribute --dry-run=false --sleep=200ms
```

Repair members for a single committee:
```sh
NATS_URL=nats://localhost:4222 \
  committee-cli sync member-project-attribute --dry-run=false --committee-uid=abc-123
```

#### `sync members-by-email-index`

Backfills the email→member secondary index (`lookup/committee-members-by-email/<email_hash>.<member_uid>`) for members that carry an email address. Members without an email are skipped. Required when deploying a service version that relies on this index for the first time (LFXV2-2521). The command is idempotent — re-running is safe.

**Subcommand flags**

| Flag | Default | Description |
|---|---|---|
| `--sleep` | `0` | Wait between each write (e.g. `200ms`, `1s`) |
| `--dry-run` | `true` | Compute what would be written without writing (pass `--dry-run=false` to apply) |

**Exit code:** `0` if no members failed, `1` otherwise.

**Output:** Structured JSON log line on completion with fields `total`, `updated`, `skipped`, `failed`, `duration_ms`, `rate_per_sec`.

**Examples**

Dry-run to preview scope (safe first step):
```sh
NATS_URL=nats://localhost:4222 LOG_LEVEL=info \
  committee-cli sync members-by-email-index
```

Full backfill with a 100ms pause between writes:
```sh
NATS_URL=nats://localhost:4222 \
  committee-cli sync members-by-email-index --dry-run=false --sleep=100ms
```

#### `sync members-by-organization-index`

Backfills the organization→member secondary index (`lookup/committee-members-by-organization/<org_sfid>.<member_uid>`) for members that carry an `organization.id` (Salesforce SFID). Members without an organization ID are skipped. Required for the Org Lens board-and-committee read (LFXV2-1865). The command is idempotent — re-running is safe.

**Subcommand flags**

| Flag | Default | Description |
|---|---|---|
| `--org-sfid` | `""` | Limit backfill to members of a single organization SFID |
| `--sleep` | `0` | Wait between each write (e.g. `200ms`, `1s`) |
| `--dry-run` | `true` | Compute what would be written without writing (pass `--dry-run=false` to apply) |

**Exit code:** `0` if no members failed, `1` otherwise.

**Output:** Structured JSON log line on completion with fields `total`, `updated`, `skipped`, `failed`, `duration_ms`, `rate_per_sec`.

**Examples**

Dry-run to preview scope (safe first step):
```sh
NATS_URL=nats://localhost:4222 LOG_LEVEL=info \
  committee-cli sync members-by-organization-index
```

Full backfill with a 100ms pause between writes:
```sh
NATS_URL=nats://localhost:4222 \
  committee-cli sync members-by-organization-index --dry-run=false --sleep=100ms
```

Backfill a single organization:
```sh
NATS_URL=nats://localhost:4222 \
  committee-cli sync members-by-organization-index --dry-run=false --org-sfid=001XXXXXXXXXXXXXXXXX
```

#### `sync members-by-username-index`

Backfills the username→member secondary index (`lookup/committee-members-by-username/<username_hash>.<member_uid>`) for members that carry a username. Members without a username are skipped. Required when deploying a service version that relies on this index (LFXV2-2645). The command is idempotent — re-running is safe.

**Subcommand flags**

| Flag | Default | Description |
|---|---|---|
| `--sleep` | `0` | Wait between each write (e.g. `200ms`, `1s`) |
| `--dry-run` | `true` | Compute what would be written without writing (pass `--dry-run=false` to apply) |

**Exit code:** `0` if no members failed, `1` otherwise.

**Output:** Structured JSON log line on completion with fields `total`, `updated`, `skipped`, `failed`, `duration_ms`, `rate_per_sec`.

**Examples**

Dry-run to preview scope (safe first step):
```sh
NATS_URL=nats://localhost:4222 LOG_LEVEL=info \
  committee-cli sync members-by-username-index
```

Full backfill with a 100ms pause between writes:
```sh
NATS_URL=nats://localhost:4222 \
  committee-cli sync members-by-username-index --dry-run=false --sleep=100ms
```

#### `sync promote-email-only-members`

Scans all committee member seats with an email but no username (email-only seats), resolves the LFID username from the auth service once per unique email, and promotes each resolvable seat via `UpdateMember`. Intended to catch up seats that were synced before their user had an LFID (LFXV2-2521). Already-promoted seats are skipped; the command is safe to re-run.

**Subcommand flags**

| Flag | Default | Description |
|---|---|---|
| `--sleep` | `0` | Wait between each auth-service lookup (e.g. `200ms`, `1s`) |
| `--dry-run` | `true` | Resolve usernames and log what would be promoted without writing (pass `--dry-run=false` to apply) |

**Exit code:** `0` if no members failed, `1` otherwise.

**Output:** Structured JSON log line on completion with fields `total`, `updated`, `skipped`, `failed`, `duration_ms`, `rate_per_sec`.

**Examples**

Dry-run to preview how many seats would be promoted (safe first step):
```sh
NATS_URL=nats://localhost:4222 LOG_LEVEL=info \
  committee-cli sync promote-email-only-members
```

Apply promotions with rate limiting:
```sh
NATS_URL=nats://localhost:4222 \
  committee-cli sync promote-email-only-members --dry-run=false --sleep=200ms
```

#### `sync reindex-settings`

Re-publishes all committee settings documents from NATS KV to OpenSearch (via the indexer) with `public=false`, correcting any settings documents that were previously indexed with `public=true` (inherited from the committee's own visibility). Run once per environment after deploying the service version that introduced the settings-visibility fix. The command is idempotent — republishing a correctly-indexed settings document is safe.

**Subcommand flags**

| Flag | Default | Description |
|---|---|---|
| `--committee-uid` | `""` | Limit reindex to settings of a single committee |
| `--sleep` | `0` | Wait between each publish (e.g. `200ms`, `1s`) |
| `--dry-run` | `false` | Log what would be published without actually publishing |

**Exit code:** `0` if no committees failed, `1` otherwise.

**Output:** Structured JSON log line on completion with fields `total`, `updated`, `skipped`, `failed`, `duration_ms`, `rate_per_sec`.

**When to run:** once, against each environment, after deploying the service version that fixed committee settings indexing visibility. Use `--dry-run` first to verify scope.

**Examples**

Dry-run to preview scope (safe first step):
```sh
NATS_URL=nats://localhost:4222 LOG_LEVEL=info \
  committee-cli sync reindex-settings --dry-run
```

Full reindex with a 200ms pause between publishes:
```sh
NATS_URL=nats://localhost:4222 \
  committee-cli sync reindex-settings --sleep=200ms
```

Reindex settings for a single committee:
```sh
NATS_URL=nats://localhost:4222 \
  committee-cli sync reindex-settings --committee-uid=abc-123
```

#### `sync reindex-committee-access`

Re-publishes every committee's `update_access` message to fga-sync from its stored base and settings: the same message a committee or settings write sends (see [`docs/fga-contract.md`](../../docs/fga-contract.md#update_access)). It brings committees written before a change to that message up to date without waiting for their next edit; the roster grants (`roster_viewer`, `committee_for_member_roster_access`, from `member_visibility`) are the reason it exists. A committee without a settings record is published with empty settings, as a committee write does. A dry run unless `--dry-run=false` is given.

| Flag | Default | Description |
|---|---|---|
| `--committee-uid` | `""` | Limit to a single committee |
| `--sleep` | `0` | Wait between each publish (e.g. `200ms`, `1s`) |
| `--dry-run` | `true` | Log what would be published without publishing |

**Exit code:** `0` if no committees failed, `1` otherwise.

Like the other `sync reindex*` commands it is refused while `COMMITTEE_AUDIT_ENABLED=true`; in that mode committees get their grants on their next write.

**When to run:** once per environment, after deploying the release that writes the roster grants. Prefer a period of low write traffic: like `reindex-settings`, it publishes the state it has just read, so a committee or settings write landing in that instant can be overtaken until that committee's next write. Re-running is safe.

```sh
NATS_URL=nats://localhost:4222 LOG_LEVEL=info committee-cli sync reindex-committee-access
NATS_URL=nats://localhost:4222 committee-cli sync reindex-committee-access --dry-run=false --sleep=200ms
```

#### `sync repair-settings-index`

Brings every committee settings document in OpenSearch onto the `committee:<uid>#auditor` access and history anchor with `public=false`, and removes settings documents whose settings record no longer exists. Settings used to be indexed against `committee_settings:<uid>`, an OpenFGA type that does not exist, so no caller could see them through the query service. Some were also indexed as public. A dry run unless `--apply` is given.

- **Pass 1** re-publishes the settings of every committee in storage, like `reindex-settings` (which also uses the new anchor).
- **Pass 2** lists current (`latest`) settings documents in OpenSearch that pass 1 did not cover. A document is deleted when storage reports its settings as not found and its committee read either succeeds or is also not found; the settings record is the source of its document. Any other read error counts as a failure and the document is kept. A document whose settings still exist is reported as `unresolved`, kept, and makes the run exit `1` so it is reviewed.
- **`--verify`** only reads OpenSearch. It counts every current document that is not yet on `committee:<object_id>#auditor` for access and history, or is public, with one exact query, so duplicate `latest` copies are counted too. It lists up to 1000 of them and exits `1` while any remain. Run it after the indexer has processed the messages.

Every search refuses partial results: a response that timed out, ended early or lost shards fails the run instead of being read as complete.

Logs carry committee UIDs and counts only, never settings data.

**Subcommand flags**

| Flag | Default | Description |
|---|---|---|
| `--apply` | `false` | Publish index updates and deletes; without it the run only reports |
| `--verify` | `false` | Only read the index and report documents that still need repair (cannot be combined with `--apply`) |
| `--committee-uid` | `""` | Limit both passes to one committee |
| `--sleep` | `0` | Wait between each publish (e.g. `200ms`, `1s`) |
| `--opensearch-url` | `$OPENSEARCH_URL` | Override the OpenSearch base URL |
| `--opensearch-index` | `$OPENSEARCH_INDEX` | Override the resources index |

**Exit code:** `0` on success; `1` if any document failed or was left unresolved, if OpenSearch returned incomplete results, or, with `--verify`, while any document still needs repair.

**When to run:** in each environment, after deploying the service version that anchors settings on the committee. Run a dry run first, then `--apply`, then `--verify` until it passes. Prefer a period of low write traffic: like `reindex-settings`, pass 1 publishes the settings it has just read, so a settings update landing in that instant could be overtaken until the committee's next settings change. Re-running the command is safe.

**Examples**

```sh
NATS_URL=nats://localhost:4222 OPENSEARCH_URL=http://localhost:9200 LOG_LEVEL=info \
  committee-cli sync repair-settings-index

NATS_URL=nats://localhost:4222 OPENSEARCH_URL=http://localhost:9200 \
  committee-cli sync repair-settings-index --apply --sleep=200ms

OPENSEARCH_URL=http://localhost:9200 \
  committee-cli sync repair-settings-index --verify
```

#### `sync committee-fields`

With `COMMITTEE_AUDIT_ENABLED=true`, live `--from=v2 --dry-run=false` republishes
are rejected: re-saving unchanged V2 data would fabricate an audit edit and can
also generate an SSO group name. Dry-run remains available, and real `--from=v1`
changes still use normal mutation auditing. Schedule legacy V2-to-V1 repair in a
controlled pre-adoption maintenance window rather than suppressing its history.

Reconciles chosen fields of chosen committees between LFX v1 and v2, in the direction you pick with `--from`. It is one command for all committee field drift, so there is no per-field command. Dry-run by default.

- `--from=v1` copies the v1 value into v2. It writes through the writer orchestrator, so the indexer message, FGA update, and `committee.updated` event are published as for an API update. In v2 only the named fields change. Values over the committee API's length limits (`description` 2000, `display_name` 100, `chat_channel` 500 characters) are rejected, because the orchestrator does not re-check them.
- `--from=v2` republishes the committee in v2 unchanged, so the v1 sync helper writes the fields to v1. It only works for fields the sync helper sends to v1, and it cannot push an empty text value (the v1 API ignores empty strings).

v1 data is read from the sync helper's mirror (`v1-objects`, resolved through `v1-mappings`), so it can lag live v1 by one replication cycle. `business_email_required` is a committee setting and is written through the settings path.

**Other v1 fields can change too.** Both directions publish a full committee update, and the v1 sync helper turns it into a PATCH of every v2 field it maps to v1 (name, category, description, website, join mode, chat channel, public, display name), not only the selected ones. Running `--from=v2 --field=public` can therefore also overwrite a different v1 description or website with the v2 value, including fields this command lists as not supported. Compare the other fields first if v1 may hold newer values. The command logs this as a warning on every run.

**SSO group names.** In both directions, updating a public (or SSO-enabled) committee that has no SSO group name makes the writer orchestrator reserve one, which is also the committee's URL slug. This happens on any update, not only when `public` is turned on, so `--from=v2` can trigger it too. The run logs `an SSO group name will be generated` for each such committee, including in dry-run.

**Real writes** need the real NATS server with the project service reachable (the update looks up the project slug and name by request), and the indexer, fga-sync and v1 sync helper running to act on the published messages. Start with one committee and check the result before running a list.

**A successful run means the update was stored and its messages were sent, not that v1 changed.** The writer orchestrator logs a failure to publish the update messages and still returns success, as it does for every caller, so the command cannot see it. For `--from=v2`, where the published event is the whole repair, check the v1 record (or the sync helper's logs) afterwards.

Run `committee-cli sync committee-fields --list-fields` to see every field, where it lives in v1 and v2, and which directions it supports. Selecting an unsupported field or direction fails before anything is read or written.

**Subcommand flags**

| Flag | Default | Description |
|---|---|---|
| `--committee-uid` | required | Committee UIDs; comma-separated and/or repeated |
| `--field` | required | Fields to reconcile; comma-separated and/or repeated |
| `--from` | required | `v1` or `v2` |
| `--list-fields` | `false` | Print the supported fields and exit |
| `--sleep` | `0` | Wait between committees (e.g. `200ms`) |
| `--dry-run` | `true` | Report what would change without writing; pass `--dry-run=false` to write |

**Exit code:** `0` if no committee failed, `1` otherwise.

**Examples**

Copy v1's `public` and `display_name` into v2 for two committees (dry-run):
```sh
committee-cli sync committee-fields \
  --committee-uid=<uid-1>,<uid-2> --field=public,display_name --from=v1
```

Push v2's values to v1 for one committee:
```sh
committee-cli sync committee-fields \
  --committee-uid=<uid> --field=public,display_name --from=v2 --dry-run=false
```

#### `report board-seats`

Reports every current seat on every Board-category committee, grouped by org, with each seat's org-editability (`is_org_editable`, derived from `appointed_by == "Membership Entitlement"`). Read-only — this command never writes to the KV store and has no `--dry-run` (PCC-1522).

The companion check this report is meant to answer — "is the seat's org still an active SFDC member?" — is not yet possible: `lfx-v2-member-service` has no API to list memberships by project/org (PCC-1610). Every seat and the top-level report carry a `membership_check`/`membership_comparison` field explicitly marked unavailable rather than silently omitted.

Board membership, `committee_name`, `project_uid`, and `project_slug` are all resolved directly from each member's parent committee (looked up once per distinct committee UID and cached for the run), not from the member's own denormalized snapshot of those fields — which can be stale or empty for members created before LFXV2-1442. This means the report is correct even for members `sync member-project-attribute` has never touched (that command only repairs `project_uid`/`project_slug` on the member record itself; it is not a prerequisite for this report). Only a deleted parent committee (a genuine not-found) is skipped with a warning; any other parent-committee lookup failure (e.g. a transient KV read error), or any other incomplete scan, aborts the run with exit code 1 rather than silently producing a shorter report.

**Subcommand flags**

| Flag | Default | Description |
|---|---|---|
| `--committee-uid` | `""` | Limit the report to a single committee UID; errors if that committee does not exist or is not Board category |
| `--project-uid` | `""` | Limit the report to Board committees belonging to this project UID |
| `--output` | `""` | Write the JSON report to this file instead of stdout |

**Exit code:** `0` on success, `1` on error (e.g. a failed or incomplete KV scan, a non-NotFound parent-committee lookup failure, `--committee-uid` not found or not Board category).

**Output:** A single indented JSON document (see `boardSeatsReport` in `commands/report/board_seats.go`) with per-org, per-seat detail. `username`/`email` are redacted (`pkg/redaction`).

**Without `--output`, the report is written to stdout, which is shared with this binary's structured JSON log stream** (`pkg/log`'s handler and any warnings from `EachMemberStrict` also write there). A run with no warnings produces one extra log line before the report; any warnings interleave with it. Prefer `--output <path>` for machine consumption, or set `LOG_LEVEL=warn` to suppress the non-warning noise.

**Examples**

Report all Board seats to a file:
```sh
NATS_URL=nats://localhost:4222 \
  committee-cli report board-seats --output=/tmp/board-seats.json
```

Report Board seats for a single project:
```sh
NATS_URL=nats://localhost:4222 LOG_LEVEL=warn \
  committee-cli report board-seats --project-uid=abc-123
```

#### `storage migrate`

Copies committee data from the NATS KV store into PostgreSQL, or with `--direction pg-to-kv` back from PostgreSQL into KV (see *The way back* below): committees with their settings, members, invites, applications, links, link folders, document metadata, weekly briefs and weekly-brief throttle entries. By default (`kv-to-pg`) it reads each record with the revision it has in KV and writes the same revision into the row, so a token a client holds from before the move stays valid. It never deletes anything, and it can be run again: a record whose revision already matches is left alone, one that KV has moved past is updated, and one PostgreSQL is ahead of is reported.

The schema must already be applied: start the API once with `POSTGRES_ENABLED=true`, which runs the migrations. The command checks and says so if it is not.

**Subcommand flags**

| Flag | Default | Description |
|---|---|---|
| `--direction` | `kv-to-pg` | `kv-to-pg` copies KV into PostgreSQL, keeping the revisions; `pg-to-kv` copies PostgreSQL into KV, which gives each record a revision of its own. Neither deletes |
| `--entity` | all | Comma-separated entities to copy: `committees` (with settings), `members`, `invites`, `applications`, `links`, `folders`, `documents`, `briefs`, `throttles` |
| `--dry-run` | `false` | Read and classify everything, write nothing (to PostgreSQL, or with `pg-to-kv` to KV); `written` is what a run would write |
| `--include-orphans` | `false` | Also copy children whose committee does not exist in the source store: KV, or with `pg-to-kv` PostgreSQL |
| `--workers` | `4` | Records written concurrently (to PostgreSQL, or with `pg-to-kv` to KV) |
| `--batch-size` | `100` | Records read ahead of the workers. The buckets are streamed and never loaded whole, so this bounds the memory the records use; the uid of every committee (one string each), and of every served brief, is also held, for the orphan check and the brief order. With `pg-to-kv` the settings of every committee are held too, read before the committees are streamed, so that the scan never needs a second connection |

**Orphans.** KV never removed a deleted committee's members, invites, links, folders, documents or briefs, so a run usually finds some. They are skipped and listed with their uids, and are not an error, unless `--include-orphans` copies them. The same goes for settings: KV deletes a committee's base before its settings, so a failed delete leaves the settings behind. They are counted in the `settings` line's `orphans` and listed, and their revisions count for the highest revision seen, but they are never copied, even with `--include-orphans`, because PostgreSQL creates settings only along with their committee.

**Documents.** Only the metadata moves; the files stay in the Object Store, which the move does not touch.

**Weekly briefs.** PostgreSQL holds one brief per committee and window, and a brief is found by that window. KV can hold two briefs for one window, when two first generations raced; only the one the window index names was ever served. The served briefs are copied first, and the briefs by one worker whatever `--workers` says, so the one a reader saw is the one that is kept, and the other is reported as `constraint`. A brief keeps the update time KV stamped.

**Timestamps.** Invites and applications have no update time of their own in KV: PostgreSQL's is set to the creation time when the row is created, and to the time of the copy when a later run updates it.

**Problems** are listed with the uid and a kind: `constraint` (a unique index PostgreSQL enforces and KV did not, such as two emails that differ only in case), `invalid`, `write`, `read`, `ahead` (PostgreSQL has a newer revision than KV: a migration cannot reconcile it, so do not run it against a database that is already primary), `missing` (a committee that exists in PostgreSQL without its settings) and `source` (a KV scan that could not read every record). A problem is never dropped silently, and every one is in the log; the summary lists up to 100.

**Exit code:** `0` if every record was copied, left alone or reported as an orphan; `1` if any record could not be copied or read.

**Output:** a line per entity with `scanned`, `written`, `unchanged`, `orphans` and `errors`, the problems, and the highest KV revision seen. At the flip to PostgreSQL the revision sequence has to be advanced past the highest revision over every KV bucket, so note it from each run; the same summary is logged as `backfill summary`.

**The way back: `storage migrate --direction pg-to-kv`.** For rolling back from `dual-pg` or `postgres` mode to `kv`, and for the records whose create copy to KV failed in `dual-pg`, which nothing else brings over. PostgreSQL decides: a record KV lacks is created, one KV holds with other content is replaced, and one with the same content is left alone, whatever revision each store holds it at. KV assigns the revisions itself, through its own create and update, so its secondary indexes are written as they always are. The flags and the exit code are as above, with these differences:

- It **never deletes**. A record only KV holds stays, and `storage verify --by-content` reports it as `missing`; remove it by hand if KV must not serve it.
- A record KV holds with other content is **replaced** by PostgreSQL's, guarded by the revision KV has now; a replace that loses to another writer is reported as `constraint`, and a rerun settles it. The create of a weekly brief is not guarded, because KV has no guarded create for it: a brief another writer stores for the window meanwhile is overwritten. Run it with no writes in flight.
- A weekly brief is compared without its update time, which KV stamps itself, and a window KV already holds for another brief is a `constraint`. Documents move as metadata only.
- **Known limitation: moves and renames.** The copy finds a document, link or folder in KV under its committee. One that was moved to another committee in PostgreSQL, which only the audit-sync tooling does, is not found there and its create conflicts on the uid; it is reported as `constraint` with its uid on every run, and `verify --by-content` shows it as a difference. The name lookup keys of documents and folders are not reconciled either, since KV's own update of them never did. Put such a record right by hand in KV before the switch.
- Settings are created in KV only along with their committee: settings missing next to a committee KV already holds are reported as `missing`.
- Orphans are the PostgreSQL children whose committee has no row there.
- The output ends with a reminder that nothing was deleted, instead of the highest revision. See the rollback checklist in `docs/postgres-schema.md`.

**Examples**

Dry run first (safe):
```sh
NATS_URL=nats://localhost:4222 POSTGRES_URL=postgres://user:password@localhost:5432/committee   committee-cli storage migrate --dry-run
```

Only the members and invites, with more workers:
```sh
NATS_URL=nats://localhost:4222 POSTGRES_URL=postgres://user:password@localhost:5432/committee   committee-cli storage migrate --entity=members,invites --workers=16
```

#### `storage verify`

Compares the committee data in the NATS KV store with the data in PostgreSQL, entity by entity, and exits non-zero on any difference, so it can run as a soak check after a `storage migrate` and as a gate in the cutover runbook. It only reads: it never writes to either store, and it is safe to run against production.

For each entity it streams both stores and compares them by uid:

- **`missing`**: the record is in KV and not in PostgreSQL.
- **`extra`**: the record is in PostgreSQL and not in KV. `migrate` never deletes, so a record removed from KV after a copy is reported here.
- **`mismatch`**: the record is in both and differs in its **content** (a SHA-256 over the record normalized as below) or its **revision**, or both; the finding says which. It does not print the values, which can be personal data.
- **`source`**: a scan could not be completed (a record that cannot be read, or a store that cannot be listed or reached). The comparison of that entity is incomplete, so this is a difference too. When the KV scan is the one that failed, the PostgreSQL rows it did not reach are not reported `extra`, since they may well be in KV; the finding says how many could not be checked.

The content hash is over the model as JSON without its revision (which is compared on its own), with every `time.Time` of the model in UTC and to the microsecond PostgreSQL keeps. Nothing else is changed: a text field that looks like a time, such as the dates the models keep as strings, is compared as the text it is, and an empty list and a missing one differ, as the PostgreSQL store keeps them. Anything that differs is a mismatch.

The schema must already be applied, as for `migrate`.

**Subcommand flags**

| Flag | Default | Description |
|---|---|---|
| `--entity` | all | Comma-separated entities to compare: `committees` (with settings), `members`, `invites`, `applications`, `links`, `folders`, `documents`, `briefs`, `throttles` |
| `--include-orphans` | `false` | Expect the children whose committee does not exist in KV to have been copied (`migrate --include-orphans`), so one that is missing from PostgreSQL is a difference. By default they are only counted |
| `--by-content` | `false` | Compare the content of each record and not its revision, for `dual-pg` mode, where KV holds each record at a revision of its own and not the one PostgreSQL gave it. A weekly brief is compared without its update time too, which KV stamps with the time of the copy. What only PostgreSQL has is still reported `extra` |

**Orphans** are reported and are not a difference by themselves. `orphans(kv)` are KV children of a committee KV no longer has, which `migrate` skips unless asked; `orphans(postgresql)` are rows whose committee has no row in PostgreSQL, the rows that would stop a foreign key being added, so a run with none is the evidence that the keys can be added. Both are listed with their uids (`kv-orphan`, `pg-orphan`), after the differences, so that they cannot push the differences out of the lines that are listed. The settings of a committee KV no longer has (see `storage migrate`) are `kv-orphan` too, and are never reported `missing`, since `migrate` cannot copy them.

**Weekly briefs.** A brief that `migrate` reported as `constraint`, the second brief KV holds for a window, is not in PostgreSQL and is reported here as `missing`.

**Memory.** Entities are compared one at a time. For the entity being compared the command holds a digest and a revision for each row PostgreSQL has, and the uid of every committee in each store; the records themselves are streamed.

**Exit code:** `0` when there is no `missing`, `extra`, `mismatch` or `source` finding; `1` otherwise. Orphans do not change it.

**Output:** a line per entity with the records read from each store, `matched`, the counts of each kind of difference, `errors` and the orphans, then the findings with their uids (up to 100; every one is in the log as `verify finding`), and `no differences between KV and PostgreSQL` when there are none. The same counts are logged as `verify summary`.

A write that lands in KV while the command runs can show as a difference. Run it with writes stopped, or run it again: a difference that goes away on the next run was a write in flight.

**Examples**

After a migrate:
```sh
NATS_URL=nats://localhost:4222 POSTGRES_URL=postgres://user:password@localhost:5432/committee   committee-cli storage verify
```

Only the members, expecting the orphans to have been copied:
```sh
NATS_URL=nats://localhost:4222 POSTGRES_URL=postgres://user:password@localhost:5432/committee   committee-cli storage verify --entity=members --include-orphans
```

#### `storage prune-orphans`

Deletes the committee members whose committee no longer exists in KV. KV and `dual` mode never delete a committee's members with it (only the PostgreSQL-primary modes do), so they stay behind, can never be listed again, and make `storage verify` report `orphans(postgresql)` for the copies in PostgreSQL: the rows that stop the `committee_uid` foreign key being added.

It is **a dry run unless `--apply` is given**: it lists the orphans, grouped by committee, and deletes nothing. With `--apply` each orphan is handled in this order: the indexer is told to drop its member and roster documents, then the member is deleted through the stores of the storage mode (in `dual` mode KV first, at the revision the scan read, and then PostgreSQL), and in `dual` mode PostgreSQL is read afterwards, because the composite store only logs a failed PostgreSQL delete: a row that is still there is deleted directly, and counted as failed if that fails too. The indexer goes first so that a failure at any step leaves the member where the next run finds it again, and a rerun repeats the steps (they are idempotent) and never leaves a stale search document behind. It does **not** publish the member deleted event or change any access tuple. The event notifies the person, and nobody should be told that they were removed from a committee that was deleted long ago; its other consumers have already handled the committee's own delete. The access tuples of a deleted committee are removed by that committee's `delete_access` (see `docs/fga-contract.md`).

| Flag | Default | Meaning |
|---|---|---|
| `--apply` | `false` | Delete the orphans; without it the run only reports them |
| `--max` | `1000` | Refuse to delete more than this many members in one run, so a scan that wrongly finds a store orphaned deletes nothing; check the list, then raise it |

In `dual` mode the scan covers PostgreSQL too: a member only PostgreSQL holds (its KV record was deleted, and the PostgreSQL delete was lost) is found and deleted like the others, and is reported as `only in PostgreSQL`. A scan that cannot read every committee or member deletes nothing, and so does a KV with no committees at all. The committee list it compares the members with comes from a key listing that can end early without an error, so before anything is deleted, and in a dry run too, it reads every committee the orphans point at, one by one: if any of them still exists, or cannot be read, the run stops with an error and deletes nothing. A member that changed since the scan (a stale revision) is reported as failed and left alone, and a member that is already gone counts as such.

**Exit code:** `0` when every orphan was deleted (or the run was a dry run); `1` if any delete or any indexer message failed, in which case run it again.

**Output:** the number of orphans and committees, the committees with the most orphans (up to 50), and with `--apply` `deleted`, `already_gone`, `failed` and `indexer_failed`; the failures are in the log.

```bash
NATS_URL=nats://localhost:4222 POSTGRES_URL=postgres://user:password@localhost:5432/committee STORAGE_MODE=dual   committee-cli storage prune-orphans
NATS_URL=nats://localhost:4222 POSTGRES_URL=postgres://user:password@localhost:5432/committee STORAGE_MODE=dual   committee-cli storage prune-orphans --apply
```

It runs only with `STORAGE_MODE=kv` or `dual`, the modes that leave orphans behind: in the PostgreSQL-primary modes the delete goes to PostgreSQL first, which issues its own revisions, and KV is not the store that says whether a committee exists. Run it with the mode the service runs with, so the deletes reach both stores; in `kv` mode only KV is changed. The member list of KV is read with a key listing that can, rarely, end early without an error, which can only make a run find fewer orphans and never delete a member of a committee that exists: run `storage verify` afterwards, and run the command again if it still reports member orphans.

#### `storage flip`

Makes PostgreSQL ready to issue the revisions: it advances the revision sequence of PostgreSQL above the highest revision of any record in the NATS KV store, so that a token a client holds from before the cutover can never equal a revision issued after it. KV counts the revisions of each bucket on its own while every table in PostgreSQL shares one sequence, so the highest revision is taken over every record of every bucket the tables mirror, the orphans included.

It first runs `storage verify` over everything and **refuses** unless KV and PostgreSQL hold the same records at the same revisions (no `missing`, `extra`, `mismatch` or `source` finding), and it refuses if a scan of KV cannot be completed, since the highest revision of the records it did not reach is not known. Without `--confirm` it is a dry run: it changes nothing and says what it would do. The read of the highest revision and the advance are not one atomic step, so run it with no writes in flight.

| Flag | Default | Description |
|---|---|---|
| `--confirm` | `false` | Advance the sequence. Without it nothing is changed |

```sh
NATS_URL=nats://localhost:4222 POSTGRES_URL=postgres://user:password@localhost:5432/committee   committee-cli storage flip
NATS_URL=nats://localhost:4222 POSTGRES_URL=postgres://user:password@localhost:5432/committee   committee-cli storage flip --confirm
```

## Building

### Local binary

```sh
make build-cli
# produces bin/committee-cli
```

Or directly with Go:
```sh
go build -o bin/committee-cli ./cmd/committee-cli
```

### Docker image

```sh
make docker-build-cli
# tags: ghcr.io/linuxfoundation/lfx-v2-committee-service/committee-cli:<version>
#       ghcr.io/linuxfoundation/lfx-v2-committee-service/committee-cli:latest
```

In CI, the image is built and published automatically by the existing `ko-build-*.yaml` workflows alongside the API image.

## Running as a Kubernetes Job

```sh
kubectl create job lfx-committee-cli-sync-total-members \
  --image=ghcr.io/linuxfoundation/lfx-v2-committee-service/committee-cli:<tag> \
  --namespace=lfx \
  -- sync total-members-attribute --sleep=200ms
```

Monitor progress:
```sh
kubectl logs -f job/lfx-committee-cli-sync-total-members -n lfx
```

The Job is kept after completion so its logs and exit status remain accessible as a run record. You can re-trigger by creating a new Job with the same image.

## Adding new commands

1. Create `cmd/committee-cli/commands/<group>.go` and implement the `Command` and `Subcommand` interfaces from `command.go`.
2. Register the new command in `buildRegistry()` in `cmd/committee-cli/main.go`.

No changes to shared infrastructure or domain packages are required unless the new command needs a port method that does not yet exist.
