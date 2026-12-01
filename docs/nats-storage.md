# NATS Storage Reference

This service stores all state in NATS JetStream: Key-Value (KV) buckets, one Object Store, and three
streams. This document is the single reference for what exists, how keys are shaped, and which
secondary indexes are maintained.

> NATS KV is the default store, and in the default `kv` mode it is the only one. A PostgreSQL schema for this data can
> be kept next to it or take over, depending on `STORAGE_MODE` (`kv`, `dual`, `dual-pg`, `postgres`); in `kv` the service
> connects to PostgreSQL only when `POSTGRES_ENABLED=true`, and then it only applies the schema and reads and writes no committee data. See
> [postgres-schema.md](postgres-schema.md) for how each table and unique index maps to the buckets and
> lookup keys below, and how a storage mode is selected.

Sources of truth:

- Bucket, prefix, stream, and consumer names: `pkg/constants/storage.go`
- Bucket handle binding at startup (buckets are created by the chart, not the service): `internal/infrastructure/nats/client.go`
- Provisioning parameters (history, size, replicas): `charts/lfx-v2-committee-service/values.yaml`
- Index maintenance: `internal/infrastructure/nats/storage.go`, `internal/service/committee_member_writer.go`

## KV buckets

All buckets are provisioned by the Helm chart (`creation: true`, `keep: true` by default). With the
chart defaults every bucket below uses `file` storage, `history: 20`, `maxValueSize` 10MB,
`maxBytes` 1GB, and `replicas: 1`. The values are overridable per environment in `lfx-v2-argocd`,
so confirm against the live bucket (`nats kv status <bucket>`) during an incident.

| Bucket | Primary key | Value | Holds |
|---|---|---|---|
| `committees` | `<committee_uid>` | `CommitteeBase` JSON | Committee records, plus unique-name lookup keys (see below) |
| `committee-settings` | `<committee_uid>` | `CommitteeSettings` JSON | Per-committee settings (same UID as the committee) |
| `committee-members` | `<member_uid>` | `CommitteeMember` JSON | Members, plus unique and secondary-index keys |
| `committee-invites` | `<invite_uid>` | `CommitteeInvite` JSON | Invites, plus a unique lookup key |
| `committee-applications` | `<application_uid>` | `CommitteeApplication` JSON | Applications, plus a unique lookup key |
| `committee-links` | `<link_uid>` | `CommitteeLink` JSON | Links |
| `committee-folders` | `<folder_uid>` | `CommitteeLinkFolder` JSON | Link folders, plus a unique lookup key |
| `committee-documents-metadata` | `<document_uid>` | `CommitteeDocument` JSON | Document metadata, plus a unique lookup key. File bytes live in the Object Store. |
| `group-weekly-briefs` | `<brief_uid>` | `GroupWeeklyBrief` JSON | Full weekly briefs |
| `group-weekly-brief-uid-index` | `<committee_uid>.<yyyymmdd>` | `<brief_uid>` | Maps a (committee, window start) pair to its brief |
| `group-weekly-brief-throttle` | `<committee_uid>.<yyyymmdd>` | throttle counter JSON | Per-window generation and regeneration counters. `Claim` reads the counters and must write the increment successfully before it saves the brief, so a throttle-bucket failure can block generation. Only the read endpoint treats throttle data as optional. |

Weekly-brief keys pass through `sanitizeKVKey`, which rewrites `/`, `:`, and spaces to `.`.

## Object Store

| Store | Key | Holds |
|---|---|---|
| `committee-documents` | `<document_uid>` | The uploaded document file. Metadata is in `committee-documents-metadata`. Chart default: `file` storage, 10GB `maxBytes`. |

## Unique-constraint lookup keys

These keys live in the same bucket as the record they protect. They are created with KV `Create`
(fails if present) so a duplicate write returns a conflict. The value is the owning record's UID.

`<hash>` is a lowercase SHA-256 hex digest of the inputs joined with `|`. Normalization is per row, as
stated in the "Hash input" column: only the email-bearing rows are trimmed and lowercased; committee,
folder, and document names are hashed verbatim and stay case-sensitive.

| Bucket | Key | Hash input | Enforces |
|---|---|---|---|
| `committees` | `lookup/committees/<hash>` | `project_uid\|name` | One committee name per project |
| `committees` | `lookup/committee-sso-groups/<sso_group_name>` | (raw SSO group name) | Unique SSO group name |
| `committee-members` | `lookup/committee-members/<hash>` | `committee_uid\|email` (trimmed, lowercased) | One seat per email per committee |
| `committee-invites` | `lookup/committee-invites/<hash>` | `committee_uid\|invitee_email` (trimmed, lowercased) | One invite per email per committee |
| `committee-applications` | `lookup/committee-applications/<hash>` | `committee_uid\|applicant_email` (trimmed, lowercased) | One application per applicant per committee |
| `committee-folders` | `lookup/committee-folders/<hash>` | `committee_uid\|folder name` | Unique folder name per committee |
| `committee-documents-metadata` | `lookup/committee-documents/<hash>` | `committee_uid\|document name` | Unique document name per committee |

For invites, applications, link folders, and documents the key is an internal detail of the KV store:
the storage layer's `Create*` method reserves the key, writes the record, and returns a conflict error
on a duplicate. If the record write fails and the record is confirmed absent, the key is released so
the email or name is not left locked. If the write error is ambiguous (the record may have been
stored), the key is kept, which blocks re-creation instead of allowing a duplicate. Deleting a folder,
document, or application releases its key. Callers never see or build these keys.

Renaming a document or a link folder moves its key; both use one implementation (`namedRecord` in
`internal/infrastructure/nats`), and what follows applies to each. `UpdateDocumentMetadata` and `UpdateLinkFolder` read
the old name's key and its revision, then reserve the new name first, so a name another record holds is a conflict that
changes nothing. The reservation's value is the record uid and a token only that call knows (`<uid>#<token>`; the delete
and the old-name release accept the bare uid too). The record's revision is read again after the old key, so a key that
another rename of the record has since reserved is never taken for the name the caller saw. A request that has ended by
the time the name is reserved never sends the write, so the name is released at once, on a context detached from the
request. That release is best-effort: if the purge itself times out the name stays reserved, it is logged, and a retry
conflicts until the key is removed. The record is then written with the caller's revision, and the old name is released
only once the write has landed, by the revision it had before, so a key that was released and taken again in between is
left alone. A revision found stale before anything is reserved is a conflict that reserves nothing. One that goes stale
after the name is reserved is refused by the write, and the name it reserved is released, guarded by its revision.

An error that is not a refusal (a client that disconnects mid-write is the usual cause) is settled on a context detached
from the request:

- **Reservation reply lost.** The new name's key is read back; it is released only when it holds this call's token, so a
  key another attempt made is left alone.
- **Write error, record now holds the new name.** The write landed: the old name is released, and when the stored bytes
  are exactly the bytes written the update is reported as done and indexed as usual. A record changed since (the audit
  backfill rewrites the users and leaves `updated_at`) is not reported as done.
- **Write error, record deleted.** The write can no longer apply, and the delete released only the name the record held
  when it read it, so the old name's key and the new name's key are both released.
- **Write error, record has left both names, or holds the old name at a later revision.** The write can no longer
  apply, since it needs the revision it was sent at, so the new name's key is released, and the old name's key too when
  the record has left it.
- **Write error, record still holds the old name at the revision the write was sent at.** The write may still land, and
  a key released now could be taken by another document first, so the new name's key is kept and logged at critical
  priority. It stays locked until it is removed, and a retry of the same rename conflicts with it until then.
- **Record cannot be read back, or reads older than the revision the write was sent at.** Both keys are kept, for the
  same reason, and logged the same way. An older read is a stale read from a lagging replica: the record was read at that
  revision before the write was sent and revisions only grow, so it says nothing about whether the write can still land.

These steps assume that reads reflect writes: a record or key read earlier in the same call does not later read as missing
from a replica that never saw it. The KV API has no authoritative read to confirm that, and the chart's buckets default to
one replica (`replicas: 1`), where reads cannot lag. With more replicas and reads served by a follower, a stale read can
break the steps in two ways. A name can stay reserved: an old-name read that misses its key leaves it reserved after a
rename, and a recovery read that misses a stored reservation leaves it unreported until the key is removed. Or, if the
read-back after a write that landed wrongly reports the record as missing, the new name's key is released while a live
record holds it, which could let another record take the name.

An update that keeps the name reserves no key, so a write error is settled by the same read-back: stored bytes equal to
the bytes written are reported as done, and anything else is an error.

A crash between reserving the new name and writing the record leaves the same lock. The PostgreSQL store's unique index
does the check in the same statement that writes the record, so it cannot leave a separate reservation behind; the two
stores agree on which renames succeed and which names conflict.

Document upload pre-checks the name before storing the file, removes the stored file if metadata
creation fails (unless the metadata is found to exist), and treats the metadata create as the
authoritative uniqueness check.

A folder is only deleted when it is empty. A link records its folder in `committee-links` and a document
records it in its own metadata (`folder_uid` in `committee-documents-metadata`), so the delete checks both: it
returns a validation error (HTTP 400) while the committee has a link or a document in the folder. The
documents are listed through the completion-checked snapshot described under
[Incident tips](#incident-tips), and the check fails closed: a document that was read always refuses the
delete, and a listing that ended early without finding one is an error, never an empty folder. The service
also refuses to start if its document storage cannot list documents, in every `STORAGE_MODE`.

For committees the keys are an internal detail of the KV store: `Create` reserves the project+name lock
and, when the committee has an SSO group name, the SSO group lock; `UpdateBase` reserves the new keys when
the project, name, or SSO group name changed and releases the old ones after the write; `Delete` releases
both as soon as the committee record is gone. A duplicate name returns a conflict. A duplicate SSO group
name returns a conflict that wraps `errs.ErrSSOGroupNameTaken`, which the service uses to generate the
next candidate name and try again.

When a write fails, a read-back decides what happened. If the write is confirmed not to have landed, the
keys reserved by that call are released. If it landed despite the error, the operation continues as a
success. If the state cannot be read, the keys are kept, which blocks reuse instead of allowing a
duplicate. The cleanup runs on a context detached from the request, so a cancelled request still
releases its keys. A key is only released when its value is the committee's own UID, and a key the
committee already owns is not treated as a conflict. A failed or superseded update never releases a key
that the committee as currently stored still uses, and an old SSO group name is released when it was
cleared as well as when it was replaced. Callers never see or build these keys.

NATS KV has no multi-key transaction, so a rename racing exactly between the read that checks which keys
the committee uses and the release of a stale key cannot be ruled out. Closing that window would take a
per-committee lock across service instances.

For members the uniqueness lock and the four secondary indexes (see below) are an internal detail of the
KV store, maintained by `CreateMember`, `UpdateMember`, and `DeleteMember`:

- `CreateMember` reserves the (committee, email) lock (a duplicate email in the committee returns a
  conflict), writes the member record, then writes the indexes by committee, organization, email, and
  username. If a step fails, the member and every key written by that call are removed again.
- `UpdateMember` compares the stored member with the new one. When the email changes it reserves the new
  lock (a taken email returns a conflict); it moves the organization, email, and username indexes when
  those values change, re-asserts the new keys after the write (two in-flight updates of the same member
  share a reservation, so one's failure can release a key the other still needs), and releases the keys
  the member no longer uses. A stale revision returns a conflict and releases whatever the call reserved.
- `DeleteMember` releases the lock and every index as soon as the record is gone. A record that cannot be
  decoded is still deleted, without releasing keys that cannot be derived from it.

The same read-back rules as for committees apply: a write error is checked by reading the record back, a
write that landed despite the error continues, an unreadable state keeps the keys, cleanup runs on a
context detached from the request, and a key is only released when its value is the member's own UID.
Callers never see or build these keys. The only code that writes an index directly is the KV-only
`MemberIndexBackfiller` used by the `committee-cli sync members-by-*-index` repair commands.

### Recoverable bulk member creation

KV-primary bulk creates use `CreateMemberRecoverable` in the same `committee-members` bucket.
The primary member UID is allocated once per logical operation. Before taking the
email reservation, its record contains the validated member snapshot and private
`_create` metadata (`pending`, `committed`, or `aborted`). A reservation by itself
is never proof that membership exists. Pending/aborted records are excluded from
member reads, revision reads, lists, strict scans, exports and backfills.

Retries resume the reservation owner's pending member inputs and complete the same
secondary indexes without replacing them with retry-supplied fields. Only the current
server-derived committee name/category, project UID/slug and `data_issues` (recomputed
against the committee's current settings) are refreshed during the revision-guarded
transition to `committed`, which elects one normal publication attempt.
Dependency errors before completion retain pending state and report a retryable failure.
A preparation-retirement failure after a confirmed winning commit is logged and retried
by later discovery; it does not discard that winner's publication outcome. Existing
completed members are returned without publishing another create event. In dual mode,
committed discovery also uses the guarded secondary-copy path to repair missing copies.

Pending metadata retains only the original notification opt-out, creator principal,
and confirmed-account-absence flag in addition to the member snapshot. It never
stores a token, request context, or `IdentityLookup`. Completion drops this intent
from the current value; ordinary member JSON, API responses, events and exports
never include `_create`. Historical KV revisions remain subject to the bucket's
configured history/retention policy (by default 20 revisions), not immediate erasure.
Pending operations retain their snapshot/intent until recovered or safely aborted;
do not expire them while their reservation may still be owned. User-deletion and
known user-email change handlers reach preparations directly and abort matching
operations before reconciling visible members. Username deletion keeps the existing
email-reuse guard; email-change events match the affected address. Current intent
is cleared through the fenced protocol, not an unsafe key purge. Pending resumes
always revalidate current identity, even with `X-Skip-Enrichment`.
A same-UID pending primary still acquires or reclaims its email reservation when
refreshed parent or identity-index metadata differs from the stored bytes; a
failed earlier reservation does not require the old metadata to remain unchanged.

For a legacy reservation whose primary owner is absent, recovery first races a
content-free aborted fence against the old writer's `Create` at that exact owner
UID. Only after that fence exists may the exact old reservation revision be purged.
If the old member landed instead, it remains visible: its primary is revision-fenced
as committed and missing owned indexes are repaired in place. It is never changed
to a disposable pending operation or rejected by replacement import fields/current
create policy. Legacy records have no recoverable notification intent, so recovery
suppresses an additional notification rather than replaying an invite.

Updates preserve a committed record's fence. Deletion replaces it with a content-
free aborted fence instead of removing the primary key, then releases its owned
lookup keys. These fences must not be purged/expired by incident scripts: a paused
create could otherwise resurrect a deleted member. Losing concurrent completion
attempts cannot overwrite the winning primary revision and clean up projections
that its current record no longer uses. Index readers treat the member record as
authoritative; the existing multi-key index-cleanup limitations still apply.
If a delete-fence write reports an error and its first read-back fails, a bounded
detached read must confirm this invocation's exact fence before lookup cleanup
and normal deletion publications proceed. A different fence or revision conflict
does not confirm this invocation's deletion.

Storage completion and external delivery are deliberately distinct. A process
crash between the committed transition and best-effort publication can lose that
publication, just as a successful core publish does not guarantee delivery. A
completed retry never replays create notifications; this is not an outbox or an
exactly-once email-delivery protocol.

Constants `KVLookupSettingsInvitePrefix` (`lookup/committee-settings-invite/<invite_uid>`) and
`KVSlugPrefix` (`slug/`) are defined, but no current write path creates keys with them. The `slug/`
prefix is only skipped when scanning for records.

## Member secondary indexes

All member secondary indexes live in the `committee-members` bucket. The key is
`lookup/<index>/<segment>.<member_uid>` and the value is `<member_uid>`. The dot-separated layout lets
callers do a server-side filtered scan with `ListKeysFiltered("<prefix>/<segment>.*")` instead of
reading the whole bucket. Hashes are lowercase SHA-256 hex of the trimmed, lowercased value, which
keeps keys dot-free and avoids storing raw emails or usernames in key names.

| Prefix | Segment | Semantics | Written on | Backfill / repair |
|---|---|---|---|---|
| `lookup/committee-members-by-committee/` | `<committee_uid>` | All members of a committee (list members; the strict committee-scoped read `EachCommitteeMemberStrict`, used by `sync member-data-issues --committee-uid`) | Member create | `committee-cli sync members-by-committee-index` |
| `lookup/committee-members-by-organization/` | `<org_sfid>` (`organization.id`; 15-char Salesforce IDs are canonicalized to the 18-char form) | All seats held by an organization (Org Lens, LFXV2-1865) | Member create; re-keyed when `organization.id` changes | `committee-cli sync members-by-organization-index` |
| `lookup/committee-members-by-email/` | `<email_hash>` | All seats held by an email; used to react to alternate-email changes and user merges (LFXV2-2521) | Member create; re-keyed when email changes | `committee-cli sync members-by-email-index` |
| `lookup/committee-members-by-username/` | `<username_hash>` | All seats held by an LFID username; used by the user-deleted scrub flow (LFXV2-2645) | Member create when a username is set; re-keyed when it changes | `committee-cli sync members-by-username-index` |

Writers: `CreateMember`, `UpdateMember`, and `DeleteMember` in `internal/infrastructure/nats/storage.go`
maintain these indexes (the service layer does not see them). On update, stale keys are removed after the
new ones are written; on delete, the member record is removed first and its index keys after it, so an
index key can outlive its member during a delete, or for good when the release fails. Readers skip such a
stale key: `ListMembersByCommittee` skips any member it cannot read, while `EachCommitteeMemberStrict`
skips a key whose member is gone (or belongs to another committee) without counting it, and reports a
member it cannot read as an error once the iteration completes. The `IndexMemberBy*` methods
(the `MemberIndexBackfiller` port) exist only for the repair commands in the last column. See
[`cmd/committee-cli/README.md`](../cmd/committee-cli/README.md) for the `sync` flags. `--dry-run` defaults differ per command (for example `members-by-committee-index` defaults to
`false`), so check each command's flags before running.

## JetStream streams

| Stream | Subjects | Retention | Durable consumer |
|---|---|---|---|
| `committee-member-events` | `lfx.committee-api.committee_member.*` | limits, 24h `maxAge` | `committee-service-total-members` (keeps `total_members` accurate) |
| `weekly-brief-events` | `lfx.committee-api.weekly_brief.*` | limits, 24h `maxAge` | `committee-service-weekly-brief-generate` (async brief generation) |
| `user-email-events` | `lfx.user-email.*` | limits, 24h `maxAge` | `committee-service-user-email-sync` (username re-resolution) |

## Incident tips

- **Scanning a bucket:** `ListKeys` on `committees`, `committee-members`, `committee-invites`,
  `committee-applications`, `committee-links`, `committee-folders`, and `committee-documents-metadata` also returns `lookup/`
  keys. The service filters those out (and `slug/` in `committees`); do the same in scripts and
  one-off repairs, or you will try to unmarshal a UID string as a record.
- **A key listing can end early without an error:** `ListKeys` (and `Keys`) have no error channel. When the
  watcher's subscription dies part way (for example the ordered consumer cannot be recreated), the library
  closes the updates channel, and a key lister reads that as the end of the listing, so a truncated listing looks
  complete. That is fine for a plain list endpoint, but not for a decision that needs every key, such as refusing
  to delete a folder that still holds a document. Those callers read a watcher snapshot and require its
  completion sentinel, treating a closed channel or a cancelled context before it as an error
  (`visitKVSnapshot`, used by the documents listing; `visitMemberCreateSnapshot` for member creation). Use one
  of them for any new code whose safety depends on a complete listing.
- **"Member exists but is missing from a list or lookup":** the secondary index is probably absent.
  Check with `nats kv ls committee-members | grep committee-members-by-`, then run the matching `sync members-by-*-index` command with
  `--dry-run` first.
- **Unexpected 409 on create:** a unique lookup key may outlive its record (for example,
  a failed rollback), but an absent member primary can also belong to a delayed writer.
  Identify the reservation's exact owner UID and revision. For member reservations,
  use the fence-first recovery described above: confirm a content-free aborted fence
  at that UID before purging only the exact old reservation revision. If the member
  landed instead, preserve it and repair its indexes. Never purge the UID fence or
  purge a member reservation based only on primary absence.
- **Stale index after an email, org, or username change:** the update path deletes the old key
  after writing the new one, so a leftover key points at a member that no longer matches its
  segment. Confirm against the member record, then purge it.
- **Weekly brief missing for a window:** look up `<committee_uid>.<yyyymmdd>` in
  `group-weekly-brief-uid-index`, then fetch the UID from `group-weekly-briefs`. If the index key is
  missing but the brief exists in `group-weekly-briefs`, the API cannot find it. `committee-cli sync backfill-weekly-brief-index` does not fix this: it walks the existing index keys and republishes search updates, so it never rebuilds the KV index. Restore the mapping by writing `<committee_uid>.<yyyymmdd>` -> `<brief_uid>` into `group-weekly-brief-uid-index`, then run the backfill to refresh search.
- **Do not hand-edit** primary records without going through the CLI or API; updates use optimistic
  concurrency (KV revision), and the indexer and FGA events are emitted by the service, not by the
  bucket.

Bulk recovery also stores a deterministic preparation key
`lookup/committee-member-creates/<committee-email-hash>` in the same bucket.
This makes a validated operation discoverable even if its primary/reservation
write never landed. Every retry selects that snapshot **before** shared current
identity/group validation. An invalid/stale pending snapshot is CAS-aborted
before its reservation is released; uncertain validation remains pending.
Concurrent discovery of a different pending UID requires selection/revalidation
on a retry, never silent substitution of unvalidated fields.

Preparation payload/intent is removed from the current lookup value at commit
or abort (history follows the approved bucket policy). The retained lookup holds
only the operation UID and terminal state. Legacy members are revision-fenced
even if all their indexes exist, including when a bulk pre-list found them;
an original creator can no longer roll back the reconciled member.

Pending preparations have email- and username-keyed discovery indexes:
`lookup/committee-member-creates-by-email/<email-hash>.<operation-uid>` and
`lookup/committee-member-creates-by-username/<username-hash>.<operation-uid>`.
The values contain only the operation UID/key and normalized identity hashes, not
raw identities, snapshots or notification intent. Indexes are installed before the
preparation. An identity event that reaches an index before its preparation can
fence that UID, preventing a delayed writer from committing it. Cleanup validates
the indexed identity and uses revision guards; retirement of an old UID never
removes the indexes of a newer generation. Interrupted cleanup retains only its
hashed descriptor in terminal preparation metadata until index removal succeeds.
Orphan index entries are safely fenced/pruned when that identity is next processed.

While the readiness key is absent, identity cleanup bootstraps older pending
preparations and records `lookup/committee-member-create-identity-index-ready`
only after indexing them successfully. Concurrent initial calls can each bootstrap.
The original preparation keys contain no dot separator for prefix filtering, so
bootstrap enumerates bucket metadata. After readiness, events use server-side
identity filters and do not enumerate membership or import history. Both scans
require the watcher's initial-snapshot completion sentinel; a truncated snapshot
cannot mark readiness or acknowledge partial cleanup. Bootstrap/lookup errors
remain retryable rather than silently skipping required identity cleanup.

### Lifecycle-aware rollout checklist

Tracked with the implementation in [lfx-self-serve-ops#1293](https://github.com/linuxfoundation/lfx-self-serve-ops/issues/1293):

- Upgrade all service readers and committee CLI/repair tools to lifecycle-aware
  versions before enabling bulk traffic. Older readers do not hide pending or
  aborted lifecycle records and older repair tools do not preserve their fences.
- Upgrade all preparation writers to maintain identity indexes before relying on
  the bootstrap marker. Do not mix pre-index bulk writers with indexed writers:
  an older writer could create an undiscoverable preparation after bootstrap.
  Preserve the readiness marker and identity indexes along with lifecycle fences.
- Do not downgrade readers/writers or purge lifecycle/fence keys after bulk
  operations have written them. Any downgrade needs a separately designed and
  approved compatibility/migration procedure; never erase fences as an ad-hoc fix.
- Verify deployed routing/auth, dependency recovery and downstream convergence
  separately; local unit tests do not establish deployed behavior. Record the
  representative bulk-versus-individual timing/failure/throttling comparison
  required by #1293 before treating the feature's acceptance criteria as complete.

Bulk creation is supported in all selectable storage modes. PostgreSQL-primary
modes (`postgres`, `dual-pg`) use their existing transactional member writes and
confirm concurrent duplicates with a primary read. They do not claim KV recovery
capability or copy `_create`/preparation metadata into SQL. Identity cleanup also
visits an available KV secondary to abort preparations left before a mode switch.
See [the SQL mapping](postgres-schema.md#bulk-member-creation-and-kv-lifecycle-metadata).
