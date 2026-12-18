<!-- Copyright The Linux Foundation and each contributor to LFX. -->
<!-- SPDX-License-Identifier: MIT -->

# Committee Storage Migration Runbook: NATS KV to PostgreSQL

How to move an environment's committee storage from NATS KV to PostgreSQL one mode at a time, and how to go back.
This is the procedure; [`postgres-schema.md`](postgres-schema.md) is the reference for what each mode does and why
(revision tokens, the `dual-pg` copy rules, the cascade delete). Read its "Selecting a storage mode" section first.

The environments are dev and prod. There is no staging step.

> **Entry and exit thresholds marked _proposed_ are defaults taken from the prod run, not agreed limits.** The owning
> team reviews them before the first prod flip that uses them (see [Sign-off](#sign-off)).

## Modes

| Mode | Reads | Writes | Decides |
| --- | --- | --- | --- |
| `kv` | KV | KV | KV |
| `dual` | KV (a sample is also read from PostgreSQL and compared) | KV, then a copy to PostgreSQL at the KV revision | KV |
| `dual-pg` | PostgreSQL | PostgreSQL, then a copy to KV (KV assigns its own revisions) | PostgreSQL |
| `postgres` | PostgreSQL | PostgreSQL | PostgreSQL |

Order: `kv` → `dual` → `dual-pg` → `postgres` → retire KV. Every step before retiring KV is reversible by changing
`STORAGE_MODE`, with the data steps below.

## Where prod is

| Step | Date | Notes |
| --- | --- | --- |
| `dual` | 2026-11-13 | lfx-v2-argocd#2101, after `storage migrate --include-orphans` |
| `dual-pg` | 2026-11-25 19:27 UTC | lfx-v2-argocd#2178, after `storage flip --confirm` |
| `postgres` | not yet | blocked by the index outbox (lfx-self-serve-ops#1309) |

Results and dated findings are on lfx-self-serve-ops#2039.

## Tools

These are `committee-cli storage` subcommands and need `NATS_URL` plus `POSTGRES_URL` or the `PG*` variables. Run
them from a one-off Job or pod that uses the `committee-cli` image built from the same release or commit as the running `committee-api`, pinned by its own digest, in the service's
namespace, so the credentials come from the service's own secret. They never need the API to be down.
Set the Job's `STORAGE_MODE` to the service's [effective mode](#confirm-the-effective-mode), not the values file's, and
copy its other storage settings: with `STORAGE_MODE` unset the Job runs in `kv`, so `prune-orphans --apply` in a service
running `dual` would delete the KV members and leave their PostgreSQL copies.

| Command | Use |
| --- | --- |
| `storage migrate [--dry-run] [--include-orphans]` | Copy KV to PostgreSQL. It creates and updates, never deletes. Rerun until `written=0`. |
| `storage migrate --direction pg-to-kv [--dry-run]` | The other way, through KV's own writers. Never deletes. |
| `storage verify [--entity ...] [--include-orphans] [--by-content]` | Compare the stores. Read-only. |
| `storage flip [--confirm]` | Advance the PostgreSQL revision sequence above every KV revision. Without `--confirm` it only says what it would do. |
| `storage prune-orphans [--apply] [--max N] [--skip-committee UID,...]` | Delete the members of committees that no longer exist (not their invites, links, folders, documents or briefs). `--skip-committee` leaves the members of the listed committees alone; see [Pruning orphan members](#pruning-orphan-members). A dry run unless `--apply`. It runs only with `STORAGE_MODE=kv` or `dual`, and is refused while `COMMITTEE_AUDIT_ENABLED=true`. |

`verify` compares revisions by default. In `dual-pg` the two stores hold each record at a different
revision, so use `--by-content` there; it also compares `updated_at` to the microsecond (except a weekly brief's, which KV stamps itself). Orphans (children of
deleted committees) are only counted unless `--include-orphans` is set. In `kv` and `dual` the counts must be equal in both
stores, apart from orphaned settings records (see step 1). In `dual-pg` and `postgres` a committee delete removes the PostgreSQL children and keeps most KV copies, so the
counts differ: explain every change against a baseline taken at the start of the soak.

### Pruning orphan members

`prune-orphans` publishes an index delete for each member it removes. lfx-v1-sync-helper turns that into a delete of the
member in v1, unless v1 has already deleted it, and tombstones the member's v1/v2 mappings. That is what fixes the mappings
of the members a v1 committee delete left behind, but it would remove live v1 members of a committee that is gone in v2
and still exists in v1. So:

1. Run it without `--apply` and keep the list of committees it prints (a dry run lists every one).
2. Check each committee against v1: find its v1 id in sync-helper's `committee.uid.<uid>` mapping and look it up in v1.
   Pass every committee v1 still has to `--skip-committee`; those need a re-sync into v2, not a member delete.
   A committee mapping that is tombstoned (its value is replaced, so the v1 id is lost) or missing proves nothing about
   v1: take the v1 committee id from the second field of an orphan member's `committee_member.uid.<member_uid>`
   mapping instead, which is the id sync-helper's member delete uses. A member with no live mapping of its own is never
   deleted in v1, so a committee none of whose orphans has one cannot lose v1 members to the prune.
3. Run it again with `--apply`, the `--skip-committee` list, and `--max` at least the count it reports to delete.
   A uid in the list that has no orphans refuses the run before anything is deleted, since it is likely mistyped: fix it,
   or drop it once that committee's members are no longer orphans.
4. Rerun `prune-orphans` until it finds only skipped committees. Each rerun repeats steps 1 to 3: a dry run first, then
   the v1 check of every committee it lists that you have not checked yet (a committee deleted in v2 since the last
   run may still exist in v1), then `--apply` with the updated `--skip-committee` list. Never rerun `--apply` on the
   previous list alone. A rerun retries only the members whose record is still
   in KV (a failed index delete keeps it). It does not retry a member whose index delete was published and whose
   delete then failed downstream: its record is gone, and the publish only buffers the message in the NATS client
   (see the [indexer contract](indexer-contract.md)). So also watch sync-helper's errors for `lfx.committee_member.*`
   deletes (`retries exhausted` or `manual reconciliation`), which carry the member uid as `object_id`. sync-helper
   tombstones a member's mappings only after its v1 delete succeeds, so that member's
   `committee_member.uid.<member_uid>` mapping still names its v1 project and committee: find the member there and
   remove or reconcile it by hand.

Members whose KV record is already gone but whose search document is still live are not found by `prune-orphans`.

## Confirm the effective mode

Do not trust the values file. After every rollout, for every pod:

1. The pod logs `storage mode` at INFO with `mode=<mode>`, and `connected to PostgreSQL` in the PostgreSQL modes.
   With `LOG_LEVEL=warn` or above neither appears: set it to `info` (not `debug`) for the check and restore it afterwards.
2. The `committee.storage.mode` gauge has a series with the expected `mode` attribute and value 1 for each pod.
3. Pods are `Ready` with 0 restarts. In `dual-pg` and `postgres` `/readyz` pings PostgreSQL, so a pod that cannot reach it
   leaves rotation.
4. `storage verify` reports no differences: with `--by-content` in `dual-pg`. In `postgres` it is not a check: KV is no longer
   written, so it diverges after the first write (see step 3).

A mode that was set and cannot be used stops the pod at startup with the cause (`invalid storage mode`, a missing
`POSTGRES_URL`, an unreachable database). The service never runs in another mode than the one asked for.

## What to watch

| Signal | Meaning | Healthy |
| --- | --- | --- |
| `committee.storage.secondary_write_failures` | A copy to the other store failed (logged with the uid). The request still succeeded. | None that `verify` does not find reconciled. |
| `committee.storage.read_compare_mismatches` | A sampled read differed between the stores (`dual`, `dual-pg`). | None that persist: a transient one during a concurrent write is expected. |
| `committee.storage.read_compare_errors` | The sampled comparison read failed. | None. |
| Pod restarts, `/readyz` | The service is up and PostgreSQL is reachable. | 0 restarts attributable to storage. |
| 5xx rate and write latency of the committee API | The user-visible effect. | No change from the pre-flip baseline. |

Tuning for `dual` and `dual-pg`: `STORAGE_READ_COMPARE_RATE` (default `0.01`; raise it while the traffic is low),
`STORAGE_COMPARE_TIMEOUT`, `STORAGE_SECONDARY_WRITE_TIMEOUT`.

## Before any flip

- **Window.** A low-traffic window with a named on-call owner, recorded on the environment's cutover ticket. Do not
  schedule over bulk jobs: the `lfx-v1-import-prod-*` jobs write thousands of members, and `storage flip` refuses while
  anything writes.
- **Writers.** Know every writer. Anything that writes the committee KV buckets directly bypasses the service and its
  copy to PostgreSQL (see [Writers outside the service](#writers-outside-the-service)).
- **Baseline.** Note the committee API's 5xx rate and write latency, and the highest revision of each KV stream.
- **Tools.** The `committee-cli` image digest (built from the same release or commit as the running `committee-api`), and read access for the Job.

## Transitions

Each transition has entry criteria, steps, exit criteria and a way back. Thresholds marked _proposed_ are not agreed.

### 0. Apply the schema (stay in `kv`)

- **Entry:** the database, credentials and chart wiring exist for the environment; the service runs in `kv`.
- **Steps:** set `POSTGRES_ENABLED=true` and restart. The API applies the migrations at startup; wait for
  `connected to PostgreSQL`. A failure here is only logged in `kv`.
- **Exit:** `storage migrate --dry-run` runs without "the PostgreSQL schema is not ready".
- **Back:** unset `POSTGRES_ENABLED`. Nothing depends on the schema yet.

### 1. `kv` → `dual`

- **Entry:** step 0 done. `storage verify` first, then `storage migrate --dry-run`, then `storage migrate` until
  `written=0`, then `storage verify` with no `extra` record (`migrate` cannot delete). Use `--include-orphans` on both:
  whatever is in KV is in PostgreSQL, even if orphaned. The exception is an orphaned committee settings record: the store
  creates settings only along with their committee, so `migrate` cannot copy it even with the flag. `verify` counts it as an
  orphan. Decide what to do with those records before KV is retired.
- **A `migrate` error is a data question, not a retry.** PostgreSQL's unique `(project_uid, name)` rejects a committee
  whose name another record in KV already holds, such as a half-created twin from an import. In prod six committees were
  rejected this way: back up the twin, check it has no settings, lookup key, members or index document, delete it from KV and
  from PostgreSQL, and rerun `migrate`.
- **Steps:** set `STORAGE_MODE=dual`, restart, [confirm the mode](#confirm-the-effective-mode).
- **Soak:** _proposed_ at least 7 days with normal write traffic (prod ran 12), with `STORAGE_READ_COMPARE_RATE` raised if
  the traffic is low. Include at least one bulk delete or import in the soak.
- **Orphans:** if the existing orphan members are to be removed, do it here, in `dual`, with `storage prune-orphans` (see
  [Pruning orphan members](#pruning-orphan-members)): it cannot run in `dual-pg` or `postgres`, and it deletes members only,
  so orphaned invites, links, folders, documents and briefs stay. A committee deleted in `kv` or `dual` now deletes its
  members too, so most orphans are from deletes made before that. A recent delete can still leave members behind when its
  member cleanup fails part-way (a failed member listing, index delete or record delete is logged at ERROR or WARN with the
  `committee_uid`), so do not rule out recent deletes when tracing where an orphan came from.
- **Exit:** `storage verify` (the revision-level check `flip` itself runs; `--by-content` also works) clean for every entity and equal orphan counts, apart from orphaned settings records handled as in Entry; no `secondary_write_failures`
  that a rerun of `migrate` does not clear; no persistent `read_compare_mismatches`; no restarts caused by PostgreSQL.
  Post the `verify` result on the ticket. An orphaned settings record cannot be copied (see the entry above), so it is a
  known exception to the equal counts: record each one and the decision about it on the ticket before this check.
- **Back:** set `kv`, restart. KV decided every write, so no data step is needed. PostgreSQL is left as a stale copy; a
  later return to `dual` starts with `migrate` again.

### 2. `dual` → `dual-pg`

- **Entry:** step 1 exit met, the window is open, writers known.
- **Steps, in order:**
  1. `storage verify --by-content` clean.
  2. `storage flip` without `--confirm`, then `storage flip --confirm`. It runs a revision-level `verify` first and
     refuses if any record differs, so a write that lands during its check usually makes it refuse; one after the check
     goes unnoticed. It takes 3 to 5 minutes; in a busy
     environment it can take several tries (prod needed three). Each refusal was a write that landed during the check;
     rerun it.
  3. Read the highest KV revision of every stream right before and after the switch. While no pod has switched,
     a write that landed after the flip is fixed by rerunning `flip`. Once any pod writes in `dual-pg`, `flip` refuses
     (KV revisions now differ), so advance the sequence directly, upward only, with no writes in flight (the read and the
     set are not one atomic step). This is what the code runs, with `<rev>` the highest revision over **every** KV bucket
     the tables mirror (revisions are counted per bucket, the sequence is shared):

     ```sql
     SELECT setval('committee_revision_seq', GREATEST(<rev>,
       (SELECT last_value FROM committee_revision_seq),
       (SELECT COALESCE(max(resource_revision), 0) FROM committee_audit_revisions)));
     ```

     Then check that `SELECT last_value FROM committee_revision_seq` is at least `<rev>`. A bare `setval` can lower the
     sequence, and a re-issued revision lets a stale token match another version of a record.
  4. Set `STORAGE_MODE=dual-pg`, restart, [confirm the mode](#confirm-the-effective-mode).
  5. `storage verify --by-content` clean, then make one real write (for example a member delete) and check the row,
     the copy in KV, the OpenSearch document and the committee's counts.
- **`flip` only works before the first write in `dual-pg`.** It needs KV and PostgreSQL at the same records and revisions. In
  `dual-pg` KV assigns its own revisions, so the first write after the switch makes it refuse.
- **Soak:** _proposed_ at least 7 days. Watch the signals above and member delete latency against the baseline.
- **Exit:** `storage verify --by-content` clean at the start and end of the soak, no unexplained
  `secondary_write_failures`, every change in the orphan counts explained by a committee delete since the baseline, and the outbox below is in place before the next step.
- **Back:** use the [rollback checklist](#rollback-dual-pg-or-postgres-to-kv).

### 3. `dual-pg` → `postgres`

- **Entry:** step 2 exit met, **and the index outbox (lfx-self-serve-ops#1309) is deployed.** Without it a crash between
  the PostgreSQL commit and the index or FGA publish loses that message until the next write to the resource. This
  already holds in `dual-pg`; in `postgres` there is no second store to fall back on. Also: every writer that targets
  KV has been moved or retired (see below), the existing orphans have been dealt with or accepted (`prune-orphans` runs only in `kv` and `dual`, and removes members
  only, so in prod, which is already in `dual-pg`, cleaning up needs a new, checked tool; do not step back to `dual` for it,
  because KV would decide again and could serve data a failed copy never reached it, and `dual` copies KV revisions that
  PostgreSQL rejects when they are lower), and the owning team has approved the plan.
- **Steps:** `storage verify --by-content` clean (the last time it is meaningful: `postgres` does not write KV, so from the
  first write `verify` reports updates as `mismatched`, creates as `extra` and deletes as `missing`), set
  `STORAGE_MODE=postgres`, restart, confirm the mode, and check the first writes by reading the rows, the index document
  and the FGA tuples.
- **Soak:** _proposed_ at least 14 days before KV is retired, with the rollback checklist rehearsed in dev.
- **Exit:** no restarts, no 5xx or write-latency change from the baseline, `/readyz` healthy, and no reader or writer
  left on the committee KV buckets. `verify` is not an exit check here; it is meaningful again only after a `pg-to-kv` copy.
- **Back:** [rollback checklist](#rollback-dual-pg-or-postgres-to-kv), then `kv`. A step back to `dual-pg` is the same
  checklist steps 0 to 3 (the audit check, the freeze, the copy to KV, then `verify --by-content`) then step 4 with `dual-pg` in place of `kv`, because
  `postgres` mode does not write KV; this path has not been run and is to be confirmed in the dev run-through.

### 4. Retire KV

Out of scope here until `postgres` has soaked. It needs its own plan: the KV buckets are still read by tooling outside
this service, the cascade difference ends, and the rollback checklist stops being available.

## Rollback

| From | To | What to do |
| --- | --- | --- |
| `dual` | `kv` | Set `kv`, restart. KV decided every write. |
| `dual-pg` or `postgres` | `kv` | The checklist below. |
| `postgres` | `dual-pg` | Checklist steps 0 to 3, then step 4 with `dual-pg` in place of `kv`. Unverified (see step 3). |

### Rollback: `dual-pg` or `postgres` to `kv`

0. **Check auditing first.** With `COMMITTEE_AUDIT_ENABLED=true` the CLI refuses every `storage` command except `verify`
   (`cmd/committee-cli/main.go`), and the API refuses to start in `kv` with capture on (`internal/infrastructure/stores/stores.go`),
   so this checklist cannot run as written. There is no approved audited rollback path yet (see Open items): do not stop the
   service or turn auditing off on your own, and escalate to the owning team before step 1.
1. **Stop the writes, enforced.** No request may write from before the final `verify` until every pod has switched: a write
   after the last copy is in PostgreSQL only, and KV would not serve it, and a delete in PostgreSQL leaves its record in KV.
   Scale the committee-service Deployment to 0 (the CLI Jobs do not need the API; pause the Argo CD sync first so it is not
   scaled back), and stop bulk jobs and sync helpers. Reads stop too; that is the price of a safe copy.
2. `storage migrate --direction pg-to-kv --dry-run`, then without `--dry-run`. Rerun until it exits `0` with
   `written=0` for every entity. A lost swap, or a name KV holds for another record, is listed with its uid and settles on a rerun
   or by hand.
3. `storage verify --by-content --include-orphans` must report no difference; without the flag a child that a committee
   delete left in KV is not reported. A `missing` record is one only KV holds: a record deleted in PostgreSQL whose delete
   did not reach KV, which after a `postgres` soak includes every delete made since the switch. The copy never deletes, and
   there is no tool that removes them in bulk yet (see Open items), so list them from `verify` and remove them by hand
   with the KV tooling. An `extra` record is one the copy could not bring over: look at the problem it listed.
4. With the Deployment still at 0, set `STORAGE_MODE=kv`. Then restore the replicas and resume the Argo CD sync, with bulk
   jobs and sync helpers still stopped, and confirm the mode and that the new pods are `Ready`.
5. Clients that hold a revision token from `dual-pg` or `postgres` must read the record again before they write it.

### In-flight writes

A flip or rollback needs no write between its last check and the switch. The API has no maintenance switch, so the window is made by scaling the Deployment to 0 (pause the Argo CD sync first)
and stopping bulk jobs and sync helpers, for a planned rollback as well as an emergency one: a quiet period is not a
freeze. Hold it from before the final check until the new mode is set and the pods are back: set the mode at 0 replicas, restore
the replicas and the sync, confirm the mode and `Ready` on the new pods, and only then let the other writers run. Rerun
`storage verify --by-content --include-orphans` after the last write and before the switch. The highest revision of each
KV stream and `max(revision)` of the PostgreSQL tables before and after are a supplementary check only: a delete of a row
below the maximum changes neither. If something wrote, rerun the check; do not switch on a stale one. For a forward flip,
`storage flip` refuses only when its own check finds a difference, so it does not catch every concurrent write; keep
writers stopped from that check until every pod has switched.

## Writers outside the service

In `dual` and `dual-pg` a write that goes to KV directly reaches only KV. In `dual-pg` that is the wrong side:
PostgreSQL decides, so KV holds a value no read serves, and `verify --by-content` shows the difference. In `postgres` the
same write is invisible. Before `postgres`, list every tool that writes the committee buckets and move it to the service,
the composite store or PostgreSQL.

- **`project-cli sync rename-project-slug`** (lfx-v2-project-service) rewrote `project_slug` and `updated_at` in the
  committee KV buckets only. It caused the 92 stale records found on 2026-12-03 (the CDM rename). Since lfx-v2-project-service#197
  it also updates `committees` and `committee_members` in PostgreSQL when `POSTGRES_URL` or `PGHOST` is set, in one
  transaction with the same `updated_at`; use a release that includes it, and run `storage verify --by-content` afterwards.
  Stop committee writes while it runs. In `dual` run it with `--committee-postgres=off` and then `storage migrate`, while writes
  are still stopped. The PostgreSQL rows take a new `revision` from `committee_revision_seq`. Its README has the details,
  including how to repair a KV that was already renamed.
- **lfx-v1-sync-helper** and other sync helpers that write committee KV (lfx-self-serve-ops#1137): inventory them and move
  them before `postgres`.
- **Readers of KV:** consumers that read the committee KV buckets (reporting, exports) keep working in `dual-pg`, which
  still copies to KV (a committee delete there removes only the committee, its settings and applications from KV, so KV
  readers still see its other children), and stop being current in `postgres`. Snowflake reporting (lfx-self-serve-ops#1209) reads
  PostgreSQL.
- **The `committee-cli sync` commands** that write committee data (`sync committee-fields`, member and invite writes, the
  audit syncs) go through the composite store and reach the stores the mode names. The index backfillers and exports keep
  using KV in every mode.

## Open items

- **TLS:** the service uses `PGSSLMODE=require` (encrypted, server certificate not verified), the same as the other services that
  use PostgreSQL. This is a known deviation from [`postgres-schema.md`](postgres-schema.md), which asks for `verify-full`
  before PostgreSQL is enabled in prod. The chart supports it (`database.caBundle` with the shared `aws-rds-ca` bundle); the
  rollout is deferred and tracked in lfx-self-serve-ops#2273.
- **Orphans:** the children of committees deleted in `kv` or `dual` are copied to PostgreSQL and counted equal in both
  stores. A committee delete cascades fully only in `dual-pg` and `postgres`; in `kv` and `dual` it removes the members and applications but not the other children. What to do with the existing orphaned invites, links, folders, documents and briefs is undecided, and `storage prune-orphans` cannot run in the PostgreSQL-primary modes and removes members only.
- **Rollback tooling gaps:** no tool removes the records a `postgres` soak deleted from KV (the `missing` records of rollback
  step 3), and there is no audited rollback path while `COMMITTEE_AUDIT_ENABLED=true`. Both are in scope of the dev run-through
  and need an owner before `postgres`.
- **The index outbox** (lfx-self-serve-ops#1309) blocks step 3.

## Sign-off

- [ ] Dev run-through completed with this runbook, including the rollback checklist, and the corrections folded back in.
- [ ] The thresholds marked _proposed_ reviewed and agreed by the owning team.
- [ ] Prod plan for the next flip reviewed by the owning team, with the window and the on-call owner named on the ticket.
