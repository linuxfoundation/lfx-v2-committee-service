<!-- Copyright The Linux Foundation and each contributor to LFX. -->
<!-- SPDX-License-Identifier: MIT -->

# V1 committee audit history: preview, import events and dispatch

## Status and safety boundary

`committee-cli report v1-audit-history` implements the **offline planning slice**
of `linuxfoundation/lfx-self-serve-ops#1420`. It reads local NDJSON and an
optional fixed mapping manifest. It runs before NATS, PostgreSQL, OpenSearch,
directory or storage-mode initialization, including with invalid connection
settings. It cannot publish, mutate resources, send notifications, change FGA,
allocate live revisions, bootstrap current search, or import history.

The optional output contains **frozen indexer import events**: version 2
`historical_import` messages built and validated with the indexer SDK, without
transport headers or credentials (see [Import events](#import-events)). This
command never sends them. `sync v1-audit-history-import` sends them and
`report v1-audit-history-reconcile` checks what the indexer stored (see
[Dispatch and reconciliation](#dispatch-and-reconciliation)); running the import
in each environment is #1421.

The native committee publisher (live `mutation` events under `committee-service`)
is separate. Imports use their own publisher, never touch its transactional
outbox or revision lineage, and do not change any live publication path.

## Source requirements

Export **every column** of `platform.committee_audit_log` as one `row_to_json`
object per line. Do not use the legacy audit API, CSV, or the materialized view:
those filter/transform data or omit the source UUID. Preserve JSON types/nulls and
timestamp precision. Keep exports outside Git and restrict permissions.

Required metadata: nonzero UUID `id`, `record_id`, action, record type and nonzero
RFC3339 `created_at`; members also require `sub_record_id`. Before/after images
must match INSERT/UPDATE/DELETE sides. An image's `sfid` must match the source
resource record ID. A member image must also identify its parent through
`collaboration_name__c`. Project scope comes only from each historical image's
`project_name__c`, never from today's resource or a name lookup.

Supported record types are `COMMITTEE` and `COMMITTEEMEMBER`. `sub_record_id` is
the **membership record's ID**, not `contact_name__c` (the person's ID).
`changed_record` is not used to reconstruct state: comparisons use the full
approved portions of before/after images. Empty images are treated as absent.
Duplicate JSON keys, noncanonical metadata key casing, invalid UTF-8, unpaired
UTF-16 surrogate escapes (such as `\uD800`), trailing JSON and excessive nesting
are rejected. Unknown top-level columns fail closed.

## Historical snapshot schemas

The local closed schema definitions live in
`internal/domain/model/v1_audit_history.go`:

- `committee.legacy.v1`: committee business attributes.
- `committee_settings.legacy.v1`: only observed business-email requirement.
- `committee_member.legacy.v1`: membership, organization, role and voting fields.

Each snapshot contains mapped `uid`, `committee_uid`, `project_uid` and a closed
`fields` object. **Legacy field names and values are deliberate**, not guessed V2
category, name, role or date conversions. The same closed shapes are registered
with the indexer for the import publisher (see [Import events](#import-events));
once adopted, changing the allowed shape needs a new version rather than silently
broadening it.

| Resource | Allowed fields |
| --- | --- |
| Committee | `mailing_list__c`, `public_name`, `type__c`, `description__c`, `committee_website__c`, `mailing_list_email`, `chat_channel`, `enable_voting__c`, `sso_group_enabled`, `sso_group_name`, `public_enabled`, `join_mode` |
| Settings | `business_email_required__c` |
| Member identity/context | `contact_name__c`, `contactemail__c`, `member_name`, `account__c`, `account_name`, `title`, `type__c` |
| Member state | `role__c`, `appointed_by__c`, `status__c`, `start_date__c`, `end_date__c`, `voting_status__c`, `votind_start_date__c`, `voting_end_date__c` |

Boolean source fields must remain booleans or null; other listed fields must be
strings or null. Unknown source-image fields are excluded, never forwarded.
Captured strings are bounded, never truncated. Website/chat URL values are
never stored with a possible credential:

- A URL with a query and/or fragment keeps only the part before its first `?`
  or `#` (for a `#channel` name, the first after the leading `#`), if that part
  is non-empty and safe. Older `chat_channel` values can be plain channel names
  such as `#general`; those are kept as text.
- The field is **omitted** (not captured) instead when the URL has userinfo
  (including a schemeless `user@host`), an unsupported scheme or an opaque
  `https:` form (no `//`), is an incoming-webhook URL, has an `@` in the removed
  part (the cut may have split userinfo), or has a client-side route fragment
  (`#/` or `#!`, as in `matrix.to` links, even after a query) whose removal
  would leave a misleading value.
  Webhook URLs are the Slack and Microsoft Teams webhook hosts, plus any URL
  with a `webhook`, `webhooks`, `webhookb2` or `hooks` path segment on any host
  (covering Discord, legacy Office 365 connectors and self-hosted chat servers).

The row's other fields are still captured, and the planner report counts each
change in `url_adjustments`. If an update differs only in a removed part, its
selected fields are equal and that resource's event is skipped. Webhooks, raw
request/profile maps, bookkeeping timestamps, unrelated personal fields and
live V2-only defaults are not copied.

An absent field means **unknown/not captured**. A captured null, false or empty
string retains its distinct value. An old settings image with no captured
settings fields is a snapshot with an empty `fields` object, not an invented
false value. Create/delete events require meaningful captured fields; updates
with no difference in the selected fields are skipped. A committee source row
can yield distinct committee and settings events, but only for changed groups.

Known gaps include grants/auditor rosters held outside this table, other V2-only
settings, events predating source capture, excluded/unmapped field changes,
removed URL queries/fragments and omitted unsafe URL fields, and
missing historical project scope. Ownership moves are reported as requiring
review rather than choosing an unapproved cross-scope history policy. No
completeness claim is made for skipped or absent data.

## Fixed offline mapping manifest

Without `--mappings`, the command is an inventory: rows needing IDs are reported
as skipped. It does not invent UUIDs or connect to live mapping stores.
For candidate plans, provide a reviewed export in this format (fake values):

```json
{
  "version": 1,
  "source": "dev-v1",
  "projects": {"project-1": "00000000-0000-4000-8000-000000000002"},
  "committees": {"committee-1": "00000000-0000-4000-8000-000000000001"},
  "members": {"member-record-1": "00000000-0000-4000-8000-000000000003"},
  "actors": {"actor-1": "user:first-last"},
  "v2_origin_actors": ["v2-sync-actor-1"],
  "native_history_since": "2026-12-01T00:00:00Z"
}
```

The manifest source must match `--source`: 1 to 57 characters of lowercase
letters, digits, `_` and `-`, starting with a letter and not ending in `_sha256`
or `_event` (those suffixes name derived actor namespaces). Keep namespaces
distinct across environments and freeze the export/manifest before comparing runs. Mapped targets
must be nonzero canonical UUIDs. Use authoritative retained mappings for deleted
members/resources; do not generate replacements, reinterpret tombstones as
permission to recreate resources, or match a person by email alone.

Each event's `resource_revision` is its source occurrence time in microseconds
since 1970 (UTC). That value is source-owned, identical on every rebuild and
ordered in time; it never comes from line position, current time, broker order
or the live revision sequence. Historical imports never consult or change live
revision lineage, so they cannot collide with live revisions. A row before 1970
has no positive revision and is invalid (`historical_time_before_epoch`). Two
different source events for one resource at the same microsecond (for example,
written in one v1 transaction) share a revision. Both are imported: the indexer
keeps distinct event IDs with equal revisions, and history is read in
`occurred_at`, publisher and `event_id` order. The summary counts them as
`same_instant_events` for review.

Source occurrence times are converted to UTC without loss of fractional
precision. Captured resource-date strings are preserved. Equal source timestamps
do not establish chronological order; source UUIDs are identities, not an ordering
oracle. Event IDs hash the source namespace, table, source UUID and target resource
type, so split events are distinct and repeated previews are deterministic.
Within a run, identical source UUID/content repeats are skipped and changed
content under the same UUID is invalid. This applies across the whole run, even
when `--committee-id` excludes one of the copies. No durable replay state is written.

### Changes made in v2

A change made in v2 is synced back to v1, and the v1 trigger records it as an
ordinary audit row. Its `created_by` is the v2-to-v1 sync's actor ID, with no
username or `user_source`, so v1 never recorded the human who made it. Once native
v2 committee history is live in an environment, v2 already holds that change with
its real actor, and importing the v1 row would record it twice.

Both optional manifest fields are environment-specific and must be reviewed:

- `v2_origin_actors`: the exact recorded `created_by` IDs the sync writes with.
  Listing them never changes rows by other actors. Confirm each ID is used only
  by the v2-to-v1 sync: every row it recorded after the cutover is skipped.
- `native_history_since`: an RFC 3339 time in UTC (ending in `Z`), when native
  committee history began in this environment (the deployment of the live
  committee audit publisher). It requires `v2_origin_actors`.

INSERT and UPDATE rows by a listed actor at or after the cutover are skipped as
`recorded_natively_in_v2`. DELETE rows are never skipped: the trigger records the
deleted row's previous last modifier, not the deleter, so a sync actor on a delete
does not show the delete came from v2. A v2-originated delete after the cutover
may therefore be planned although native history already records it, and it is
imported under the separate import publisher, so reconciliation cannot detect
the duplicate. Review DELETE events planned after the cutover before dispatch. Earlier rows, and every row while
no cutover is set, are the only record of those changes and are planned normally.
Map their actor explicitly (for example `service:<sync client>`) rather than
inventing a person.

The cutover is compared with the v1 row's `created_at`, which is when the sync
wrote the change to v1, not when it was made in v2. A change made in v2 just
before native history started can reach v1 just after it, and would be skipped
although v2 never recorded it. Set the cutover to when the publisher was fully
rolled out, plus the worst-case v2-to-v1 sync delay. Erring late only plans a few
duplicates, which reconciliation against native history can find; erring early
loses those changes without a trace. Before importing, compare the dry-run
`recorded_natively_in_v2` count with native v2 history for the same window.

## Attribution and authorization

An explicit `actors` mapping overrides the recorded actor identity. Otherwise a
valid recorded username becomes a candidate `user:<principal>`; a recorded
`<client>@clients` becomes `service:<client>`. The offline preview cannot verify
account existence, renamed/reassigned usernames or directory ownership: review
these mappings before freezing a dispatch manifest. No current email/profile is
looked up and no historical name/avatar capture is retained as actor identity.

If unresolved, preserve `legacy:<source>/<created_by>`. IDs that cannot fit the
bounded ref grammar use `legacy:<source>_sha256/<hash>`; their original value
remains in the protected source export. With no actor ID, use a source/event-derived
`legacy:<source>_event/<hash>` reference, not one invented user for unrelated
events. The indexer forbids `:` inside a legacy actor ID, so derived refs use
their own source namespaces; manifest sources may not end in `_sha256` or
`_event`, so the three forms cannot collide. No actor is replaced by the importer
and no JWT evidence is manufactured; legacy refs are accepted only for
`historical_import` events.
The compatible indexer/reader own null identity, false verification and current
display enrichment. A delete's recorded actor may be the previous last modifier,
not the deleter; this tool does not strengthen that source attribution claim.

Candidate history metadata uses the mapped `committee:<uid>#auditor` anchor,
including settings/member deletes, with captured project/committee scope. This
matches native settings documents, which are also checked against
`committee:<uid>#auditor` (see [the indexer contract](indexer-contract.md)); the
OpenFGA model has no `committee_settings` type. Never substitute a project grant.
This is **metadata validation, not a live FGA check**: it creates no grants, and
deleted committees may be unreadable when their tuples are gone.

## Commands, output and failure handling

Inventory without infrastructure or writes:

```bash
committee-cli report v1-audit-history \
  --input ~/scratch/v1-committee-audit.ndjson --source dev-v1
```

Bound a mapped preview and optionally write the private file of frozen import
events:

```bash
committee-cli report v1-audit-history \
  --input audit.ndjson --source dev-v1 --mappings mappings.json \
  --committee-id committee-1 --max-records 1000 \
  --plan-output private-draft.ndjson
```

`--dry-run` defaults true; false is rejected. The default limit is 10,000 nonempty
records read (including records outside the selected committee); maximum 100,000.
`limited: true` means unread input remains and the report is not a full inventory.
Input past the limit is only checked for remaining non-whitespace bytes, never read
as a record, so an oversized or malformed record there cannot fail the preview.
The manifest and individual source lines are bounded to 1 MiB, nesting to 64,
captured strings to 64 KiB, and each frozen import event to 960 KiB, leaving
64 KiB of the indexer's 1 MiB wire limit for the dispatch credential.

Stdout contains aggregate counts and line-number/fixed-reason diagnostics only:
`rows`, `importable`, `skipped`, `invalid`, `events`, `limited`,
`same_instant_events`, `reasons`, `issues`,
`actor_candidates` counts (`mapped`, `recorded_user`, `recorded_service`,
`legacy`) for unique in-scope parsed rows, and `url_adjustments` counts of URL
fields in planned snapshots that were stripped or omitted, keyed
`<field>:query_or_fragment_stripped` or `<field>:unsafe_url_omitted` (see
[Historical snapshot schemas](#historical-snapshot-schemas)). Recorded identities are candidates,
not evidence of a current-directory match or verification.
No names, emails, actor refs, snapshots, source values or private paths are logged.
Exit 0 means the bounded preview ran without invalid records, **not** that all
rows were importable or audit history was persisted. Check skipped/limited counts.

Only explicit `--plan-output` writes frozen import events with personal approved
snapshot fields, one `{"object_type": ..., "event": ...}` line each. Creation is exclusive, mode 0600; existing files are never overwritten,
including an input/manifest alias. Errors, cancellation (including SIGINT or
SIGTERM, even while a FIFO input is waiting for data), a closed stdout or invalid
records discard new draft output; cleanup failure is reported rather than claiming success.
Keep the file outside Git/general logs, protect its directory/backups, and include
it with source exports/manifests in erasure and retention handling. The file may
be partial because of skipped or bounded input; only a complete, reviewed run
should be dispatched.

To stop, terminate the preview; there is no remote state to roll back. Correct
source/mapping gaps without rewriting original exports, and rerun into a new
private filename. Do not relabel events, fabricate unknown values, bypass erased
source IDs or enable a permissive schema validator to turn skips into imports.
Once a file has been dispatched, keep it: it is the only input its state journal
accepts (see [Dispatch and reconciliation](#dispatch-and-reconciliation)).

## Import events

Each planned event is frozen as an indexer version 2 envelope for
`lfx.index.<object_type>` (`committee`, `committee_settings` or
`committee_member`), built with the indexer SDK and re-validated on restore:

- `audit.origin` is `historical_import`, so the indexer appends history only. It
  does not update current documents, tombstones or revision lineage, and emits no
  change events or notifications.
- `audit.publisher` is the dedicated import publisher `committee-v1-import`,
  separate from the live `committee-service` publisher.
- `audit.event_id`, `occurred_at`, `resource_revision`, actor refs (both
  `actor_ref` and `effective_actor_ref`), scope and `*.legacy.v1` snapshot content
  come from the plan. No JWT evidence is attached.
- `indexing_config` repeats the live anchors: access `committee:<uid>#viewer`
  for committees and members and `committee:<uid>#auditor` for settings, and
  history `committee:<uid>#auditor` for all three.
- `data` is `{"uid": <resource uid>}` (the resource UID string for deletes) and
  `tags` is empty. The indexer stores neither for imports, but both are part of
  its immutable fingerprint, so they are fixed and rebuilding a plan gives
  byte-identical events.

The indexer admits these events only for a registered publisher. Print the
policy entry to add to its audit policy manifest (`AUDIT_POLICY_FILE`) for the
import publisher's dedicated principal:

```bash
committee-cli report v1-audit-history --print-indexer-policy <client>@clients
```

The entry binds `committee-v1-import` to that principal, approves only the
`historical_import` origin for the three resource types, and lists the closed
`*.legacy.v1` snapshot schemas. It contains no credential. The indexer must also
have audit enabled in that environment.

Use a **dedicated principal** for the import, used for nothing else, and
withdraw it once the environment's import (#1421) is complete. Never bind the
live `committee-service` principal: the indexer admits by publisher, and the
import publisher may attest any historical actor. The policy's schemas check
field names and JSON types only; string bounds and the URL credential rules are
enforced by this tool's validator before an event is frozen, so only events
built by this tool should be sent with that credential.

The import authenticates in one of two ways (see [Run](#run)):

- **Signer mode** (`--signer-key-file`): the tool mints 5-minute Heimdall tokens
  for the dedicated principal (for example `committee-v1-import@clients`) with
  the Heimdall signing key, as the committee audit relay does. Each token is
  checked against the Heimdall JWKS before use and reused until a minute before
  it expires, so a long run keeps a valid token. The principal needs no Auth0
  client. Withdraw it by removing the import publisher's entry from the
  indexer's audit policy and restarting the indexer. Run it only where the
  signing key is already available (for example a Job using the
  committee-service signer Secret); the key can sign any identity, so never copy
  it to a workstation. The tool refuses a key file that is not a regular file or
  that others can read (group access is allowed for Secret mounts). It requires
  `COMMITTEE_AUDIT_PRINCIPAL`, the live relay's principal, in the environment,
  and refuses a `--principal` equal to it; set it in the import Job.
- **Token file** (`--authorization-file`): an externally issued Heimdall bearer
  for a dedicated machine client, read once per run. Revoke the client once the
  import is complete.

## Dispatch and reconciliation

Two commands run an import from a reviewed frozen events file. Both re-validate
every event before doing anything, never print event content, and track
progress in one append-only **state journal** per events file.

| Command | Reads | Writes |
| --- | --- | --- |
| `sync v1-audit-history-import` | events file, journal, token file or signing key | the `index-events` stream (only with `--apply`), the journal |
| `report v1-audit-history-reconcile` | events file, journal, OpenSearch `resource-history-v1` | the journal |

### State journal

The journal (`--state`) is created, mode 0600, by the first `--apply` run. Its
first line binds it to the SHA-256 of the events file, so it can never be applied
to a different or edited file, and each later line records one event's status
with its broker stream and sequence. It holds event IDs only, never content or
credentials. Replay accepts only the sequences the commands write (a check
outcome needs an earlier publish, and nothing follows a final status), and an
append cut off by a crash is dropped on the next run.

Only one run that writes may use a journal at a time. On Linux and macOS this is
an OS lock on the journal file itself, so every path or link to it shares the
lock, and it is released when the run ends, even if it is killed. Previews only
read and can run together. Elsewhere a `<state>.lock` file is used instead: if a
run is killed, check no other run is active, then delete the stale lock.

Use one events file and one journal per environment. Event IDs include the
manifest's source namespace, so each environment's events are distinct, but
reconciling a journal against another environment's OpenSearch would record
that environment's results.

An event's status is one of:

- **published**: the broker acknowledged it. That proves the stream stored it, not
  that the indexer wrote history.
- **missing**: reconciliation found no history record yet.
- **persisted**: the history record exists and matches the event, including the
  indexer's fingerprint of its immutable content. Final.
- **erased**: the history slot is an erasure fence. Final: never re-sent or given a
  new identity.
- **conflict**: a record with this event ID exists with different content. The
  indexer never overwrites it. Final: investigate, do not re-send.

### Prerequisites

1. The indexer in the environment runs a release with `historical_import` (indexer
   `dd650b2` or later) on every consumer of the indexing subjects, with audit
   enabled.
2. An operator has added the `--print-indexer-policy` entry for a **dedicated**
   import principal (see [Import events](#import-events)) and restarted the
   indexer so the policy loads. In signer mode, the token audience
   (`--audience`) must be one **only the indexer** accepts for publishers: the
   bearer travels inside every published event, so a shared audience would make
   it replayable against other services (see `docs/committee-audit.md`). It must
   be in the indexer's `jwt.audiences`; for example `lfx-v2-indexer-service`.
3. Committee native audit history is live in the environment, and the events file
   was planned with that environment's `native_history_since` cutover, so
   INSERT and UPDATE rows the v2 sync wrote after it are skipped. DELETE rows are
   never skipped (see the cutover rules above): review any DELETE event planned
   after the cutover, since native history may already record that delete.
4. A reviewed, complete events file from `report v1-audit-history --plan-output`
   with no invalid records.

### Run

```bash
# Preview: validates the file and journal and counts what would be sent.
committee-cli sync v1-audit-history-import --events events.ndjson --state state.ndjson

# Send a bounded batch in signer mode: tokens for the import principal are
# minted and renewed during the run. --jwks-url defaults to $JWKS_URL, and
# COMMITTEE_AUDIT_PRINCIPAL must name the live relay's principal.
COMMITTEE_AUDIT_PRINCIPAL=lfx-v2-committee-service@clients \
committee-cli sync v1-audit-history-import --events events.ndjson --state state.ndjson \
  --apply --signer-key-file /var/run/committee-audit-signer/key.pem \
  --principal committee-v1-import@clients --audience lfx-v2-indexer-service --max-events 100

# Or with a token file (mode 0600) holding the import client's access token,
# read once per run; replace it when it expires.
committee-cli sync v1-audit-history-import --events events.ndjson --state state.ndjson \
  --apply --authorization-file token --max-events 100

# Check what was stored (realtime GETs, no index refresh needed).
OPENSEARCH_URL=http://localhost:9200 \
  committee-cli report v1-audit-history-reconcile --events events.ndjson --state state.ndjson
```

Start with a small `--max-events` batch, reconcile it, and check the imported
history reads correctly before sending the rest. Each run gives its budget to
never-sent events first, in file order, and uses what is left to retry events
whose wait has passed (counted as `retried`), so events that stay missing never
hold back the rest. Events first sent in a run are never retried in that run.
Dispatch reports its counts as one JSON log line: `v1-audit-history-import
complete`, or `v1-audit-history-import failed` (level `ERROR`, `failed: true`,
partial counts) when the run stops on an error. Reconcile prints a JSON summary. Repeat dispatch and reconcile
until reconciliation reports `complete: true`: every event persisted or erased.
Only **missing** events change between rounds. A **conflict** is final and no
rerun resolves it, so stop and investigate conflicts (listed by event ID in
`conflict_events`) before continuing.

Each publish carries `Nats-Msg-Id: committee-v1-import:<event_id>` and waits for
the stream's acknowledgement. A failed or unacknowledged publish stops the run
without recording it; rerunning sends the same bytes with the same identity. A
redelivery is safe: the broker drops it inside its duplicate window (counted as
`broker_duplicate`), and the indexer treats identical content as already written.

A published event with no history yet is re-sent only after `--republish-after`
(default 15 minutes, at least 5, so past the stream's 2 minute duplicate window).
The indexer gives a message about five deliveries over about 15 seconds before it
stops redelivering, so a transient failure (such as a user lookup) can leave an
event **missing**; reconcile, then rerun dispatch to retry it. Events that stay
missing after several retries point to an indexer-side problem (policy, schema,
credential, user lookup): check the indexer logs before continuing.

Neither command deletes or rewrites history. To stop, interrupt the run; the
journal is consistent after every event. Imported history cannot be removed by
this tool: removal is the indexer's erasure process. Keep the events file and
journal with the source exports until the import is complete and any review is
done, and include them in retention and erasure handling.
