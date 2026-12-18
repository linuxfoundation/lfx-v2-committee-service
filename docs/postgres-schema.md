# PostgreSQL Schema Reference

The revised audit contract permits optional actor JWT evidence in the protected
frozen outbox; profiles and dispatch headers are not retained. Migration `00005`
adds durable `committee_audit_revisions` lineage and explicit outbox `retired_at`.
The configured retention limit prunes only explicitly retired, broker-delivered
rows. Row ETags can advance independently of authoritative audit revisions for
derived reindex writes. See [the publisher contract](committee-audit.md).

The additive `committee_audit_outbox` table supports opt-in
[version 2 audit adoption](committee-audit.md), disabled by default.
It stores immutable envelope bytes, optional actor evidence and source identity/revision,
plus broker-delivery attempt metadata. Rows have no live-resource/user foreign
keys. Pending and unretired rows remain repair sources after broker delivery;
only explicitly retired rows are pruned under the configured retention policy.
`broker_delivered_at` does not mean history persistence. Existing
providers populate it only with `COMMITTEE_AUDIT_ENABLED=true` and PostgreSQL
as the authoritative source. `NewAuditedStore` automatically captures owned
mutations; `MutateWithAudit` supports explicitly enumerated same-transaction
source changes and events. Mutation revisions are unique per resource; bootstrap
projections share the source revision without fabricating a second mutation.
`next_attempt_at` provides bounded retry/backoff and poison-event fairness.

This is the PostgreSQL schema the committee service is moving its state to (see the storage
migration epic, [lfx-self-serve-ops#1133](https://github.com/linuxfoundation/lfx-self-serve-ops/issues/1133)).
**The default, `kv`, reads and writes no committee data in it**: NATS KV is the store, and the service runs unchanged
with no database configured (with `POSTGRES_ENABLED=true` it only connects and applies the schema). The `dual`,
`dual-pg` and `postgres` storage modes, the backfill and the way back to KV are
implemented; [Selecting a storage mode](#selecting-a-storage-mode) says what each one does and in what order to turn
them on. For what is stored in NATS see [nats-storage.md](nats-storage.md).

Sources of truth:

- Migrations: `internal/infrastructure/postgres/migrations/` (embedded into the binary)
- Runner: `internal/infrastructure/postgres/migrate.go`
- Tests: `internal/infrastructure/postgres/migrate_test.go`

## Tables

| Table | Replaces (NATS KV bucket) |
| --- | --- |
| `committees` | `committees` |
| `committee_settings` | `committee-settings` (`writers` and `auditors` are JSONB columns on this row) |
| `committee_members` | `committee-members` |
| `committee_invites` | `committee-invites` (adds `updated_at`) |
| `committee_applications` | `committee-applications` (adds `updated_at`) |
| `committee_link_folders` | `committee-folders` |
| `committee_links` | `committee-links` |
| `committee_documents` | `committee-documents-metadata` (file bytes stay in the NATS Object Store) |
| `group_weekly_briefs` | `group-weekly-briefs` and `group-weekly-brief-uid-index` |
| `group_weekly_brief_throttle` | `group-weekly-brief-throttle` |

Every table has a `revision` column fed by the shared sequence `committee_revision_seq`. It is the
optimistic-concurrency token the API exposes as `revision` / `etag` / `if_match`. While both stores are
written the composite store sets it from the KV revision; when PostgreSQL becomes the authority the
sequence must first be advanced above the highest KV revision so a stale pre-cutover token can never
match.

Design choices made so a backfill from KV cannot fail on existing data: ids are `TEXT`, there are no
`CHECK` constraints on enum-like columns, dates the Go models keep as strings stay `TEXT`, and there
are no foreign keys (KV has no referential integrity). Foreign keys can be added later as optional hardening, as
`NOT VALID` and then validated once `committee-cli storage verify` ([#1198](https://github.com/linuxfoundation/lfx-self-serve-ops/issues/1198))
reports no PostgreSQL orphans (`committee-cli storage prune-orphans` deletes the members of committees that are gone). The service
cascades a committee delete in code in the PostgreSQL-primary modes, so a key would be a guard and not what removes the children.
Deletes are hard deletes.

## Unique indexes: the KV lookup keys

The `lookup/...` keys in NATS become unique indexes. Each reproduces the normalization of the key it
replaces (the `BuildIndexKey` methods in `internal/domain/model`), so a record KV accepts is accepted
here and a duplicate KV rejects is rejected here.

| Unique index | KV lookup key | Normalization |
| --- | --- | --- |
| `committees_project_name_key` | `lookup/committees/<hash>` | `(project_uid, name)`, case-sensitive |
| `committees_sso_group_name_key` | `lookup/committee-sso-groups/<name>` | exact name, only where it is not empty |
| `committee_members_committee_email_key` | `lookup/committee-members/<hash>` | committee, email trimmed and lowercased |
| `committee_invites_committee_email_key` | `lookup/committee-invites/<hash>` | committee, email trimmed and lowercased |
| `committee_applications_committee_email_key` | `lookup/committee-applications/<hash>` | committee, email trimmed and lowercased |
| `committee_link_folders_committee_name_key` | `lookup/committee-folders/<hash>` | `(committee_uid, name)`, case-sensitive |
| `committee_documents_committee_name_key` | `lookup/committee-documents/<hash>` | `(committee_uid, name)`, case-sensitive |
| `group_weekly_briefs_committee_window_key` | `group-weekly-brief-uid-index` | committee and the UTC date of the window start |
| `group_weekly_brief_throttle_committee_window_key` | `group-weekly-brief-throttle` key | committee and the UTC date of the window start |

The four member secondary indexes (`lookup/committee-members-by-*`) become ordinary indexes on
`committee_members`: `committee_uid`, `organization_id`, the normalized email, and the normalized
username.

### Bulk member creation and KV lifecycle metadata

Bulk creation uses the existing transactional member create and unique email index
when PostgreSQL is primary (`postgres` or `dual-pg`). A concurrent unique conflict
is reported as `already_member` only after a primary-store read confirms the seat;
uncertain writes remain retryable. No bulk-specific SQL table or migration is added.

The KV-only `lookup/committee-member-creates/<committee-email-hash>` preparation
keys and primary-record `_create` metadata are recovery state, not memberships or
SQL indexes. They are never copied to PostgreSQL. Only visible committed members
are replicated/backfilled. `kv` and `dual` keep the KV recovery protocol described
in [nats-storage.md](nats-storage.md#recoverable-bulk-member-creation); PostgreSQL-primary
modes must not advertise that protocol solely because their composite has its methods.
Identity cleanup also visits a KV secondary to abort preparations left before a mode switch.

Local adapter tests verify capability selection, duplicate handling and missing-copy
repair with in-process KV ports; they do not prove PostgreSQL transaction/revision
parity without the existing database-backed tests. Mode-switch and rollout checks
remain required before deployment.

Emails and usernames are normalized with `committee_normalize_key()`, a function that reproduces Go's
`strings.TrimSpace(strings.ToLower(x))`. PostgreSQL's own `btrim(x)` strips only ASCII spaces, whereas
Go also strips tabs, newlines and no-break spaces, so the function lists the same characters as Go's
`unicode.IsSpace`. A test compares it against Go directly.

Residual differences from the KV keys:

- The KV keys also lowercase and trim `committee_uid`. Committee UIDs are lowercase UUIDs generated by
  the service, so the unique indexes use `committee_uid` as stored.
- `lower()` follows the database locale. The Turkic locales (`tr`, `az`) lowercase `I` to a dotless `i`,
  which Go does not, so the function maps `I` and the dotted capital `I` (U+0130) to `i` first and the
  result does not depend on the locale. Every other character uses the database's simple per-character
  case mapping, which matches Go on a database that uses the **libc locale provider** with a UTF-8
  locale (the default, and the RDS default) apart from rare characters whose case differs between
  Unicode versions. Two kinds of database do not match: a `C`/`POSIX` one folds ASCII only, and one
  created with the **ICU provider** applies contextual casing (for example the final sigma: ICU
  lowercases `ΟΣ` to `ος`, Go to `οσ`). Create the database with the libc provider and a UTF-8 locale;
  a test checks that case against Go. If exact parity for every character is ever needed, the store can
  compute the key in Go and store it in a column the database only enforces uniqueness on.

## Data classification

Personal data and credentials are marked on the columns themselves, so tooling can read the marking
from `col_description()` instead of relying on a comment in the SQL:

- `committee_settings.chat_webhook_url` is marked `SENSITIVE`. It is a bearer credential (anyone holding
  the URL can post to the committee's chat channel), the service never returns it or indexes it, and
  nothing that exports these tables (the warehouse pipeline, backups shared outside the service, ad-hoc
  queries) may include it. The schema does not enforce that exclusion yet; the store and the dbt tickets
  must (an export role without access to the column, or a separate table).
- `committee_audit_outbox.payload` is marked `SENSITIVE`, not just `PII`, because
  optional actor JWT evidence is retained alongside personal snapshots. Ordinary
  exports must exclude it. Migration `00006` updates already-created outbox tables
  without downgrading classification on rollback.
- Columns holding personal data are marked `PII`: member and applicant names, emails, usernames, avatars
  and profiles, invite and application free text, the `inviter`, `created_by` / `updated_by` and
  `last_edited_by` users, the `writers` / `auditors` lists, the committee `charter` (it records who
  last updated it), and the weekly brief `brief_text` and `source_refs` (member roster changes name members). A test fails when a marker is removed.

## Migrations

Migrations use [goose](https://github.com/pressly/goose), embedded with `go:embed`, and run through
`postgres.Migrate`. A session-level advisory lock lets one process migrate while others wait, and
each migration runs in its own transaction, so a failure leaves the schema at the last completed
version.

Rules for adding a migration:

- Keep it **additive** (new tables, columns, indexes). The previous release keeps running against the
  shared database while a new one migrates it, so a migration must not break the old code.
- Give it a `-- +goose Down` section that reverses it exactly. The tests apply every down and up.
  Exception: `00008` keeps `committee_audit_outbox.review_action` on rollback, like `00006`, so
  retained outbox rows keep their review-action provenance; its Up uses `ADD COLUMN IF NOT EXISTS`
  so reapplying it is safe.
- Once a table holds data, build indexes with `CREATE INDEX CONCURRENTLY` in a migration marked
  `-- +goose NO TRANSACTION`; a plain `CREATE INDEX` is only safe on the empty tables of the first
  migrations.
- Mark new personal data columns `PII` and credentials `SENSITIVE` with `COMMENT ON COLUMN`.
- Reproduce KV semantics, not an idealized schema: change a constraint here only together with the
  service behavior that depends on it.

## Connecting

What the service does with PostgreSQL depends on the storage mode (see [Selecting a storage mode](#selecting-a-storage-mode)).

**In `kv`, the default,** PostgreSQL is behind a feature flag, `POSTGRES_ENABLED` (default off; only the exact value `true`
enables it). With the flag off the service never connects, even if `POSTGRES_URL` (or the `PG*` variables) is set, so deployments are unchanged until
it is turned on (see the PostgreSQL table in [cmd/committee-api/README.md](../cmd/committee-api/README.md)). With the flag on,
at startup the service opens a `pgxpool` pool, pings the database, and runs `postgres.Migrate` (a session advisory lock keeps
replicas starting together from racing). In `kv` nothing reads or writes the data, so PostgreSQL must not be able to take the
service down: missing connection settings, a bad `POSTGRES_MAX_CONNS`, an unreachable database or a failed migration is
logged as an error and the service keeps running without it.

**In `dual`, `dual-pg` and `postgres`** the service uses the database, so it connects and migrates at startup whether or not
`POSTGRES_ENABLED` is set, and the same failures stop startup instead of being logged: the service never runs in another
mode than the one it was asked for. In `dual` a PostgreSQL that fails later never fails a request; in `dual-pg` and `postgres`
it is the primary store and does.

- The URL carries a password, so it is never logged and never appears in an error: `postgres.NewPool` removes the
  password (URL form, keyword form and `password=` query parameter) from everything it returns, and the startup log line
  uses `postgres.RedactURL`.
- What `/readyz` checks depends on the mode. In `dual-pg` and `postgres` the storage is ready only when PostgreSQL answers a
  ping and NATS is up, since the service needs both, and that check is always made, whatever `POSTGRES_READINESS_CHECK` says. In
  `kv` and `dual` the storage's readiness is NATS's, as it has always been, and a PostgreSQL outage does not take pods out of
  rotation. `POSTGRES_READINESS_CHECK=true` adds a separate PostgreSQL check, which is only registered when the service connects to
  PostgreSQL: in `kv` that needs `POSTGRES_ENABLED=true` as well, and the flag alone does nothing; in the PostgreSQL modes the
  service always connects. In `kv` and `dual` it is the only way PostgreSQL can affect the probe, so keep it off there; in
  `dual-pg` and `postgres` it repeats the ping the storage already makes.
  A failing check returns a generic 503 and logs the cause, and if PostgreSQL is enabled but could not be set up the check
  reports not ready.
- **The connection can be given as `POSTGRES_URL` or as `PGHOST`, `PGPORT` (default `5432`), `PGUSER`, `PGPASSWORD` and
  `PGDATABASE`.** `POSTGRES_URL` wins when both are set. The service builds the URL from the variables in-process, the way the
  newsletter service does, so a deployment can read them from the keys of the RDS secret that `lfx-v2-opentofu` creates for the
  database (`host`, `port`, `username`, `password`, `dbname`, merged into the Secret by the ExternalSecret). The password rotates
  with that secret: the ExternalSecret refreshes the Secret and Reloader restarts the pods, which read the new value at start.
  The variables change nothing by themselves: in `kv` with `POSTGRES_ENABLED` off they are never read, and `POSTGRES_ENABLED` and `STORAGE_MODE` decide
  whether the service connects. The URL it builds names no `sslmode`; the driver reads `PGSSLMODE` and `PGSSLROOTCERT`, which the chart defaults to `require` and empty. The driver also fills in from the `PG*` variables anything a `POSTGRES_URL` leaves out.
- Use `sslmode=verify-full` (with `sslrootcert`; with the `PG*` variables, `PGSSLMODE=verify-full` and `PGSSLROOTCERT`) outside local development, and before PostgreSQL is enabled in staging or prod (the chart defaults to `require`; set `database.caBundle.existingConfigMap` to mount the RDS CA bundle and `PGSSLROOTCERT` is set for you): `require` encrypts but does not verify the
  server certificate, and the driver default `prefer` can fall back to plaintext.
- The service applies the migrations itself at startup, so the role in `POSTGRES_URL` (or `PGUSER`) needs DDL rights. Before the
  service serves real traffic from this database, move the migrations to a separate role (a Job or init container) and
  give the runtime role DML only.

## Store

`postgres.Store` (`internal/infrastructure/postgres`) is the PostgreSQL implementation of the committee storage ports,
added one port at a time. The composite store selects it with `STORAGE_MODE` (see [Selecting a storage mode](#selecting-a-storage-mode)). It covers the
committee base and settings (create, get, list, find by project and name, update, update settings, delete, and the
`has_mailing_list` and `total_members` counters) and members (create, get, update, delete, and the by-committee,
by-organization, by-email and by-username listings).
Invites (create, get, update, list) and applications (create, get, update, delete, list) follow the same rules.
Links and link folders (create, get, update, delete, list) follow them too.
Document metadata (create, get, update, delete, name check, list) does too.
Weekly briefs and their throttle entries (get by window, put, index keys) follow the KV semantics described below.

- **Duplicates come from the schema.** The store does not check names itself. A violation of
  `committees_project_name_key`, `committees_sso_group_name_key` or a primary key becomes `errs.Conflict` (the SSO one
  wraps `errs.ErrSSOGroupNameTaken`), so the HTTP mapping is the same as with KV.
- **Revision is the concurrency token.** It is assigned from `committee_revision_seq` on insert and replaced on every
  update. An update or delete whose revision is stale matches no row and returns `errs.Conflict`, the error the service
  returns today when it finds the revision has moved; a missing record is `errs.NotFound`. The check is a single
  `UPDATE ... WHERE revision = $n`, so two writers with the same token cannot both win.
- **Multi-row operations are one transaction.** Creating a committee with settings, and deleting a committee with its
  settings, commit or roll back together. A failed create leaves nothing behind, with no lookup keys to clean up.
- **JSONB lists read back like KV.** `scope`, `deliverables`, `key_dates` and `external_sources` are `omitempty` in the
  KV record, so an empty list is stored as `[]` and read as `nil`. `writers` and `auditors` are not `omitempty`, and the
  service tells "not set" from "set to empty", so they keep the difference: `nil` is stored as JSON `null` and an empty
  list as `[]`.
- **Timestamps** come back in UTC and truncated to microseconds, the precision of `TIMESTAMPTZ`; KV keeps nanoseconds
  and the writer's zone. Comparisons between the stores (the composite store, `verify`) must normalise the same way.
- **Member lookups use the schema's indexes.** A member's email is unique per committee after the trim and lowercase
  that `committee_normalize_key` applies, so `First.Last@Example.com` and ` first.last@example.com ` are the same
  member. The by-email and by-username listings compare through the same function. The KV by-organization index is keyed
  by the 18-character form of the Salesforce account ID, so a member stored with the 15-character form is listed under
  either spelling: the query matches the 18-character form and its 15-character prefix.
- **Invites and applications** have the same per-committee unique email as members, so an email that was invited or
  applied from once is a conflict whatever the case, spacing or status of the first record. The model has no update
  time, so `updated_at` is the creation time on insert and the current time on every update, and is not read back.
  An invite with no expiry is stored as `NULL`. `UpdateInvite` checks a changed email against the unique index, where
  KV keeps the lookup key of the email the invite was created with. `DeleteApplication` is not an error when the
  application is already gone, as in KV, where the committee cascade may have removed it.
- **Links and folders** are found by uid within their committee: a record of another committee is `errs.NotFound` for
  get and delete, as in KV. Links have no unique name; a folder name is unique per committee and case-sensitive, so
  `Legal` and `legal` can both exist. Deleting a folder leaves its links alone (no foreign key, as in KV). `UpdateLinkFolder`
  checks a changed name against the unique index, where KV keeps the lookup key of the name the folder was created with.
  `UpdateLink` and `UpdateLinkFolder` find the record by uid and revision alone, as KV does, so a request path that must
  keep a record in its committee has to check that first: the link update (`PUT /committees/{uid}/links/{link_uid}`) loads
  the link through its committee before replacing it, and `UpdateLinkFolder` is still only for the audit-sync tooling. `ListAllLinks` and
  `ListAllLinkFolders` return every record when the committee is empty.
- **Document metadata** is found by uid within its committee for get and delete, like links; `UpdateDocumentMetadata`
  matches on the uid and revision alone, as KV does, so a request path has to check the committee first: the document
  update (`PUT /committees/{uid}/documents/{document_uid}`) loads the document through its committee before replacing it.
  A document name is unique per committee and case-sensitive, and `UpdateDocumentMetadata` checks a changed name against
  the unique index; KV does the same by moving the name lookup key (the new name is reserved first, so a name another
  document holds is a conflict that changes nothing, and the old name is released once the update has landed), so a
  rename behaves the same in every mode. `DocumentNameExists` is the same query the unique index answers. The file bytes stay in the
  NATS Object Store, keyed by the document uid: the store implements no file method (`GetDocumentFile`, `PutDocumentFile`,
  `DeleteDocumentFile`), so the composite store keeps calling the object store and deletes the file after the metadata.
- **Weekly briefs and throttle entries** are found by committee and the UTC day of `window_start`, the KV key
  `<committee_uid>.<yyyymmdd>`, whatever time zone the connection uses (the queries use the same
  `(window_start AT TIME ZONE 'UTC')::date` as the unique indexes). A put with a revision is a compare-and-swap and
  without one replaces the brief with the same uid, as in KV, and a lost swap is `errs.ServiceUnavailable`, the error KV
  returns; the throttle works the same way (revision 0 creates). Edits re-read and answer a lost swap with a revision
  mismatch, and generation is redelivered, but `Claim`, which inserts a new brief, returns it to the HTTP client.
  Differences from KV: a window holds one brief, so a second brief with another uid for the same window is that same
  retryable error, where KV lets it take over the index entry and orphans the first (`Claim` may then answer 503 after
  it has charged the throttle); `window_end` keeps microseconds, so the last
  nanosecond of the week (`23:59:59.999999999`) reads back as `23:59:59.999999`, still the same week. The throttle
  entry is returned as JSON for the brief's window, and a failed throttle lookup is logged and leaves it out, as in KV.
  `ListGroupWeeklyBriefIndexKeys` rebuilds the KV keys, with `/`, `:` and spaces replaced by dots as KV does (the
  replacer is repeated from the NATS adapter, so change both together). A put finds the brief by uid and writes the
  committee and window it is given, as KV does: the composite store must take the uid from a lookup by committee and
  window, never from a request. Revisions come from the shared sequence, not a bucket's, so a revision a client holds
  across the switch from KV gets one revision mismatch.
- **Whole-table reads stream.** `EachMember` and `EachMemberStrict` read rows one at a time and stop at the first error
  `fn` returns, so a full scan does not hold every member in memory. `ListAllMembers` still returns a slice because the
  port does; prefer `EachMember` for the whole table. A call back into the store from `fn` uses a second connection.
  `EachCommitteeMemberStrict` streams one committee's members the same way (`WHERE committee_uid = $1`); a row that
  cannot be read fails the stream, which is how this store reports what the KV store skips and reports afterwards.
- **Explicit revisions** let the composite store (#1197) carry the KV revision into a row in `dual` mode.
  `postgres.WithRevision(ctx, rev)` makes every create or update made with the returned context leave `rev` as the
  record's revision instead of a value from `committee_revision_seq`; it works for every record and for the counter
  updates. Derive a fresh context from the plain parent for each store call: a context reused for a second write
  stamps the same revision on another record. A committee create writes two rows, so `WithSettingsRevision` sets the
  settings row's revision (`WithRevision` sets the committee's). The guard is unchanged: an update or delete is still
  matched against the revision the caller read, so a stale token is rejected whether or not a new revision is given.
  An update rejects (`errs.Validation`) an explicit revision that is not above the one it replaces, because the same
  or a lower value would keep a token that was already handed out valid for the new content; the counter updates
  check against the committee's current revision, in Go and in the statement, and a statement that refuses the
  change is reported as an error, never as an unchanged value; replacing a brief by uid follows the same rule. A revision of 0 or above the range of
  the column is an error. In `dual` mode every write must carry its revision: a write without one takes a sequence
  value that can equal a KV revision a stale client still holds, unless the sequence was also advanced before `dual`
  started. At the flip from KV to PostgreSQL, call `Store.AdvanceRevisionSequence(ctx, highest)` (`committee-cli storage flip --confirm` does, after `verify` finds the stores equal) with the highest
  revision over **every** KV bucket the tables mirror (KV revisions are stream sequences counted per bucket, while
  all tables share this one sequence): the sequence then issues only values above it, so a token from before the flip
  can never match a revision issued after it, and a lower value never lowers the sequence. Call it while no writes
  are in flight, because the read and the set are not one atomic step. Rolling back from PostgreSQL to KV, and
  invalidating the tokens issued in between, is the composite store's to define: it needs no primitive here.
- **`dual-pg` mode and the way back.** In `dual-pg` PostgreSQL decides and each write is then copied to KV, which cannot be
  given a revision: it assigns its own, so a record is at one revision in PostgreSQL, the one a client holds, and at
  another in KV. A copy to KV is guarded by the revision KV has, is skipped when KV already holds the same content, and a
  delete is guarded by the revision KV has. KV stamps the update time of a weekly brief itself, so a brief in KV carries the
  time of its copy. A failed copy is counted and left for the next update of the record, and a record whose create was
  not copied stays missing in KV until `storage migrate --direction pg-to-kv` brings it over: that copy creates what KV
  lacks and replaces what KV holds with other content, through the KV store's own writers so that KV assigns the
  revisions, and never deletes. Switching back to `kv` needs two things: the switch is made with no writes in flight, and
  KV is known to hold what PostgreSQL holds, because it would otherwise serve what it last received. `storage verify` reports a record at another revision as a mismatch, which in `dual-pg` is every
  record that was copied, so for that check it is run with `--by-content`: the content of each record is compared, a weekly
  brief without the update time KV stamps itself, and what only PostgreSQL has is still reported as `extra`. A client that holds a token from `dual-pg` when `kv` takes over gets a revision mismatch,
  or, when the number happens to be the one KV has for that record, writes over what it did not read.

  **Rollback checklist** (`dual-pg` or `postgres` back to `kv`):

  1. Stop the writes: no request may write while the copy runs and until the mode is switched, because a write after the
     last copy is in PostgreSQL only and KV would not serve it.
  2. `storage migrate --direction pg-to-kv --dry-run`, then without `--dry-run`. Rerun it until it exits `0` and reports
     `written=0` for every entity: a lost swap or a name KV holds for another record is listed with its uid and settles on a rerun
     or by hand.
  3. `storage verify --by-content` must report no difference. A `missing` record is one only KV holds, a record deleted in
     PostgreSQL whose delete did not reach KV; the copy never deletes, so remove it by hand, or KV serves a record that was deleted.
     An `extra` record is one the copy could not bring over: look at the problem it listed.
  4. Switch the mode to `kv` and restart.
  5. Clients that hold a revision token issued by `dual-pg` or `postgres` must read the record again before they write it.

- **Cascade delete.** `Store.DeleteCommitteeCascade` removes the committee, its settings and every member, invite,
  application, link, link folder, document metadata row, weekly brief and throttle entry of the committee in one
  transaction, so a failure part way removes nothing. The revision guards the committee as in `Delete`. It returns the
  uids it removed (the applications whole, for their tags), and the service publishes an index delete for each and
  an access delete for each application and each invite; see `fga-contract.md` and `indexer-contract.md`. The tables have no foreign
  keys, so a row another writer commits for the committee after the statement that clears its table is left behind,
  as an orphan would be in KV. The stored files of the removed documents are not touched by the store: the service deletes the
  Object Store file of each returned document uid, when it is built with a document file deleter (the API is). In KV, `Delete` still removes only the
  committee and its settings, and the service removes the applications and the members (each member's record after its
  index delete), so a committee's invites, links, folders, documents and briefs stay behind as orphans there; this
  difference lasts until KV mode is retired. The composite
  store gives the service this cascade only where PostgreSQL is the primary store (`composite.WithCascade`, which returns a
  `CascadingStore` for `dual-pg` and `postgres`); in `kv` and `dual` the writer has no cascade, so KV removes the committee and its settings and the service removes the
  applications and members. In `dual-pg` the committee, its settings and the removed applications are then removed from KV too,
  under the revisions KV has, and the other children are left in KV as a delete in KV mode leaves them.

## Selecting a storage mode

`STORAGE_MODE` chooses which store the API and the CLI read and write; the composite store (`internal/infrastructure/composite`) runs
the two side by side, and `internal/infrastructure/stores` builds it for each aggregate (committees and their children,
links and folders, weekly briefs, documents).

| Mode | Reads | Writes |
|---|---|---|
| `kv` (default, unset or blank) | KV | KV only |
| `dual` | KV | KV, then a copy to PostgreSQL carrying the KV revision |
| `dual-pg` | PostgreSQL | PostgreSQL, then a copy to KV (KV assigns its own revisions) |
| `postgres` | PostgreSQL | PostgreSQL only (the files of documents stay in the Object Store) |

- **`kv` is today's behavior, unchanged.** No composite is built, PostgreSQL is never connected to (a `POSTGRES_URL`
  alone does nothing, and `POSTGRES_ENABLED` keeps its own opt-in meaning), and the service uses the same KV storage
  objects it always has.
- **A mode that was set must be usable, or startup stops.** An unrecognized value, a PostgreSQL mode without `POSTGRES_URL` or the `PG*` variables, a
  PostgreSQL that cannot be reached or migrated, and a tuning variable that cannot be parsed all stop the API (and the CLI
  command) with an error naming the cause. The service never runs in another mode than the one asked for. The API connects
  to PostgreSQL and applies the migrations at startup in these modes without `POSTGRES_ENABLED`; the CLI needs the
  migrations applied already.
- **PostgreSQL is a hard dependency in `postgres` and `dual-pg` and an optional follower in `dual`.** In `dual` a PostgreSQL
  that fails after startup never fails a request: the failed copy is logged and counted. In `postgres` and `dual-pg`
  `/readyz` already pings PostgreSQL (and NATS) through the storage, so a pod that cannot reach it leaves rotation without
  `POSTGRES_READINESS_CHECK`; in `dual` it does not, by design.
- **Tuning (`dual` and `dual-pg` only; not read in the other modes).** `STORAGE_READ_COMPARE_RATE` is the fraction of reads that
  are also made against the secondary store and compared (default `0.01`), `STORAGE_COMPARE_TIMEOUT` bounds that extra read
  (default `2s`) and `STORAGE_SECONDARY_WRITE_TIMEOUT` bounds the copy of a write (default `3s`). The copy is made on the
  request's path, so the write timeout is the most a degraded secondary store adds to a write. In `dual-pg` the copy to KV also
  carries its deadline to the KV adapter, whose rollback and cleanup after a failed write get what is left of it, but at
  least two seconds, so a stalled KV makes a request wait at most about two seconds more (before, it could wait the adapter's
  full five seconds on top of the copy's own deadline) while the cleanup still gets a chance to release what it reserved.
- **What to watch.** `committee.storage.secondary_write_failures` (copies that failed, by store and operation, with the uid in
  the log), `committee.storage.read_compare_mismatches` and `committee.storage.read_compare_errors`, and the
  `committee.storage.mode` gauge. A copy that failed is made up for by the next update of the same record, which now also creates
  a record the secondary store never got; `storage verify` finds the rest and `storage migrate` brings it over.
- **Only the KV maintenance commands stay on KV.** The CLI's index backfillers and exports (and `storage migrate`, `verify`
  and `flip`, which name both stores themselves) use the KV storage in every mode. The commands that write committee data
  (`sync committee-fields`, member and invite writes, and so on) and the audit syncs write through the composite, so a
  change reaches both stores the mode names.

The per-environment procedure, with entry and exit criteria, soak, rollback and the prod lessons, is in [`storage-migration-runbook.md`](storage-migration-runbook.md).

**Rollout order** (each step is reversible by the rollback checklist above, and `kv` stays the default until you change it):

1. Apply the schema, in `kv`: set `POSTGRES_ENABLED=true` (with the connection set) and restart. The API connects and runs
   the migrations at startup, and in `kv` a failure is only logged, so the service stays up. Wait for the
   `connected to PostgreSQL` log line, which is logged at INFO (with `LOG_LEVEL=warn` or above it never appears). Or check
   from the CLI: `storage migrate --dry-run` stops with "the PostgreSQL schema is not ready" until the schema exists, and
   writes nothing once it does. The CLI never applies the schema itself, and `storage migrate` and `storage verify` stop
   with the same error until the API has.
2. In `kv`: `storage migrate --dry-run`, then `storage migrate`, until `written=0`, then `storage verify`; it must report no
   `extra` record, because `migrate` cannot delete.
3. Set `STORAGE_MODE=dual`, restart. Watch the failure, mismatch and compare-error counters. Raise
   `STORAGE_READ_COMPARE_RATE` for a while if the traffic is low. Run `storage verify` again.
4. With no writes in flight: `storage verify` clean, `storage flip --confirm` (advances the revision sequence above every KV
   revision), then `STORAGE_MODE=dual-pg`. Check with `storage verify --by-content`, because the revisions now differ.
5. When PostgreSQL has been the primary store long enough, `STORAGE_MODE=postgres`.

Going back is the rollback checklist above: from `dual-pg` or `postgres`, `storage migrate --direction pg-to-kv`, verify, switch to
`kv`. A committee delete in `dual-pg` and `postgres` removes the committee's children too (the cascade); in `kv` and `dual` it
removes the committee, its settings, its applications and its members, and leaves the other children.

## Running the tests

The schema tests need a real PostgreSQL. Point `TEST_DATABASE_URL` at a database the tests may modify
(each test works in its own schema and drops it afterwards):

```bash
docker run -d --rm --name committee-pg -e POSTGRES_HOST_AUTH_METHOD=trust -e POSTGRES_DB=committee_test -p 127.0.0.1:5432:5432 postgres:16-alpine
until docker exec committee-pg pg_isready -h 127.0.0.1 -U postgres -d committee_test >/dev/null 2>&1; do sleep 1; done
TEST_DATABASE_URL='postgres://postgres@127.0.0.1:5432/committee_test?sslmode=disable' make test
```

Without `TEST_DATABASE_URL` the PostgreSQL tests are skipped locally. On CI (`CI` is set) a missing
`TEST_DATABASE_URL` fails the tests, and the build workflow provides a PostgreSQL service.

### Contract tests

`internal/infrastructure/storetest` holds the behavioral suites that every committee storage backend must pass, so
the PostgreSQL store is held to the same behavior as the NATS KV store and a difference between them is a failing
test, not a surprise at the cutover. A suite takes a `storetest.Backend`, which builds a fresh store, and each backend
runs it from its own package, in the test file next to the store: `TestContract_Committee` in
`internal/infrastructure/nats/storage_test.go` starts an in-process JetStream server with the buckets the deployment
creates (no external NATS is needed), and `TestContract_Committee` in `internal/infrastructure/postgres/store_test.go`
uses the per-test schema above.

A backend may declare where it differs, and the suites show any other difference as a failing case. The checks look at
the outer error, the one the HTTP layer maps, not anywhere in its chain, so an internal error that wraps a validation
error cannot pass as a validation error. The suites currently declare nothing. One known difference is deliberately
not exercised: in PostgreSQL, `UpdateInvite` and `UpdateApplication` check a changed email against the unique index,
where KV keeps the lookup key of the email the record was created with (see above). The differences the suites did find
in the KV store are fixed, and it now answers as PostgreSQL does:

- a lost compare-and-swap ("wrong last sequence") is `errs.Conflict`, a 409, where it was `errs.Unexpected`, a 500;
- JetStream also reports an update of a key that does not exist as a lost swap, so the KV store re-reads on a lost swap
  and answers not found, a 404, for an absent record; the conflict carries no NATS error text;
- a read with an empty uid is `errs.Validation`, a 400, where it was an internal error wrapping the validation error;
- creating a member with a uid that another member already holds is `errs.Conflict`, where it was an internal error,
  or, when the second member had the same committee and email, a success that wrote lookups for content that was never
  stored;
- creating an invite or an application with a uid that another one already holds is `errs.Conflict`, where it was an
  internal error that also left the reserved (committee, email) lock behind, so the same person could not be invited or
  apply to that committee afterwards;
- creating a link or a folder with a uid that another one already holds is `errs.Conflict`, where it was an internal
  error that, for a folder, also left the reserved (committee, name) lock behind, so the name stayed taken;
- creating a link or a folder with an empty uid or committee uid is `errs.Validation`, a 400, where an empty uid reached
  the bucket as an invalid key (an internal error);
- deleting a link or a folder with a stale revision is `errs.Conflict`, a 409, where it was an internal error, and the
  audit-sync update of a link or folder that does not exist is `errs.NotFound`, where it was a conflict;
- creating an invite or an application with an empty uid or committee uid is `errs.Validation`, a 400, where an empty uid
  reached the bucket as an invalid key (an internal error) and an empty committee uid was accepted and stored with no
  committee;
- creating a document with a uid that another one already holds is `errs.Conflict`, where it was an internal error that
  also left the reserved (committee, name) lock behind, and an empty uid or committee uid is `errs.Validation`; deleting
  one with a stale revision is `errs.Conflict` and updating one that does not exist is `errs.NotFound`, as for links;
- deleting a link folder or a document releases its name lock only while the lock still holds that record's uid, so a
  lock another record has taken over is left alone.

Two benign differences remain and are not errors:

- **A second brief for a window that has one.** The brief generator reuses the uid of the brief it finds, so this
  happens only when two first generations race. KV lets the second brief take over the window's index key and leaves
  the first in the briefs bucket, unreachable; PostgreSQL refuses it with `errs.ServiceUnavailable`, because of the
  unique index on (committee, window), and the retry reads the brief that won. The suite checks only what both
  guarantee: the window reads one brief and has one index key.

- **Identical writers with the same revision.** KV treats a failed swap whose stored record equals what the writer
  wrote as a write that landed (a lost acknowledgement), so two identical updates with the same revision both succeed,
  and so does a create repeated with identical content; PostgreSQL gives the second a conflict. The race cases have
  each writer write different content, and the duplicate cases use different content, for that reason.

Suites so far: committee and settings (create, get, update, delete, the name and SSO group name uniqueness, the
lookups, the counters, concurrent writers) and members (create, get, update, delete, the email uniqueness per
committee, the by-committee, organization, email and username lookups with their normalization, the streaming reads,
concurrent writers), invites and applications (create, get, update, the email uniqueness per committee, the listings,
the delete of an application, concurrent writers), and links and link folders (create, get within the committee, list,
the audit-sync list and update, delete with the revision within the committee, the folder name unique per committee
and case-sensitive, concurrent writers), and document metadata (create, get within the committee, the name check, the
audit-sync list and update, delete with the revision within the committee, the name unique per committee and
case-sensitive, concurrent writers), and weekly briefs with their throttle entries (put with and without a revision,
the read by committee and the UTC date of the window, the index keys and their separators, the throttle create and
compare-and-swap, concurrent writers). The brief suite found no KV defect: a lost swap on a brief or a throttle entry is
`errs.ServiceUnavailable` in both stores, the answer the callers retry on.
