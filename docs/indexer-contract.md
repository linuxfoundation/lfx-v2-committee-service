# Indexer Contract — Committee Service

This document is the authoritative reference for all data the committee service sends to the indexer service, which makes resources searchable via the [query service](https://github.com/linuxfoundation/lfx-v2-query-service).

**Update this document in the same PR as any change to indexer message construction.**

---

## Delivery

The [V1 historical audit import](v1-audit-history.md) defines separate,
committee-owned `*.legacy.v1` snapshot schemas and an offline planner. It builds
frozen version 2 envelopes with `audit.origin: historical_import` under the
dedicated `committee-v1-import` publisher, for `lfx.index.committee`,
`lfx.index.committee_settings` and `lfx.index.committee_member`. These append
history only and never use the projection-only `backfill` origin. They are sent
only by the operator-run `sync v1-audit-history-import` command, to the
`index-events` JetStream stream with `Nats-Msg-Id: committee-v1-import:<event_id>`
and the import client's credential; the service's own delivery path is
unchanged. `report v1-audit-history --print-indexer-policy` prints the indexer
policy entry the import publisher needs.

The principal/JWT attribution revision from indexer PR #93 is implemented using
SDK commit `dd650b261397706082c0a40564f093884eee7bbd`. Publisher profiles and
verification/identity output fields are not sent; the indexer owns verification
and retained username/email, and query-service owns live display metadata.
Derived updates emit `reindex` without advancing authoritative audit revisions.
See [the publisher contract](committee-audit.md) for evidence, separate row ETags,
retirement/pruning and rollout gates. Capture and dispatch remain disabled by default.

Version 2 audit adoption is opt-in (`COMMITTEE_AUDIT_ENABLED=true`) and requires
PostgreSQL-primary storage. The [audit publisher contract](committee-audit.md)
describes same-transaction source/outbox capture, original/effective attribution
and optional actor evidence, projection-only bootstrap, relay/replay and rollout gates.
During impersonation without the original user's token, that actor remains
unverified by the indexer. Adopted
committee/settings/member writes suppress their legacy index messages; the
separately enabled relay uses JetStream PubAck with fresh service credentials.
Default deployments and all other resource types keep the legacy behavior below.
No actual history start date or deployed coverage is implied by these defaults.

Legacy indexer messages are published fire-and-forget via `conn.Publish` (core NATS, not JetStream publish).
The audit relay above and the operator-run historical import are the exceptions: both publish with JetStream and wait for the PubAck.
`lfx-v2-indexer-service#68` migrated the indexer from a core NATS queue subscription to a JetStream
durable consumer. Under JetStream with `AckExplicitPolicy`, `msg.Ack()` sends to the internal
`$JS.ACK...` address — not the original publisher reply inbox — so `conn.Request()` callers would never
receive a reply and would time out.

The `sync bool` parameter accepted by `messagePublisher.Indexer` is intentionally ignored; it is kept
in the signature to avoid rippling call-site changes. Delivery guarantees are provided by the JetStream
stream: durable consumer, at-least-once delivery, exponential-backoff NAK on handler failure.

`conn.Publish` returns after the NATS client buffers the message locally — it is not a broker
acknowledgement and does not confirm that the JetStream stream has accepted the message.

### Committee delete

In audited PostgreSQL-primary mode, committee/settings/member deletes are frozen
in the same transaction as their source deletion and delivered through the audit
outbox with JetStream acknowledgments. Other child types retain legacy delivery.

In legacy mode, deleting a committee publishes `ActionDeleted` for the committee and its settings. The applications get one too,
and, when the store removes the committee's children itself (the PostgreSQL store's `DeleteCommitteeCascade`), so does
every removed member (its member and roster records), invite, link, link folder, document and group weekly brief, on its own subject with the uid as
the data and no tags. They are published fire-and-forget, with at most 32 in flight. The KV store removes only the
committee, its settings and its applications, so no other child gets one there.

---

## Resource Types

- [Committee](#committee)
- [Committee Settings](#committee-settings)
- [Committee Member](#committee-member)
- [Committee Member Roster](#committee-member-roster)
- [Committee Invite](#committee-invite)
- [Committee Application](#committee-application)
- [Committee Link](#committee-link)
- [Committee Link Folder](#committee-link-folder)
- [Committee Document](#committee-document)
- [Group Weekly Brief](#group-weekly-brief)

### Public resource audit users

Committee links, link folders, and documents are indexed under the parent
committee's `viewer` relation, which can admit anonymous users for public
committees. Their `created_by` and `updated_by` objects therefore never include
email. Both live writers and the CLI audit-user migration sanitize copies before
building indexer messages; stored audit records retain their original profiles.
REST responses use the email-free `PublicAuditUser` type, and read-time profile
enrichment fetches only display metadata, never primary email addresses.

**Existing-data rollout:** This fix does not remove emails from existing search
documents or index history. Before treating an environment as remediated,
coordinate a cleanup/reindex of existing `committee_link`,
`committee_link_folder`, and `committee_document` records and affected historical
payloads. Republishing must use the sanitized payload path; simply deploying the
new API does not clean existing indexed data. The audit-user migration only
republishes records it changes, so rerunning it is not a complete reindex.

---

## Committee

**Object type:** `committee`

**NATS subject:** `lfx.index.committee`

**Source struct:** `internal/domain/model/committee_base.go` — `CommitteeBase`

**Indexed on:** create, update, delete of a committee.

### Data Schema

These fields are indexed and queryable via `filters` or `cel_filter` in the query service.

| Field | Type | Description |
|---|---|---|
| `uid` | string | Committee unique identifier |
| `project_uid` | string | UID of the owning project |
| `project_name` | string (optional) | Name of the owning project |
| `project_slug` | string (optional) | Slug of the owning project |
| `name` | string | Committee name |
| `display_name` | string (optional) | Display name (may differ from name) |
| `category` | string | Committee category (e.g., `Board`, `TSC`) |
| `description` | string (optional) | Committee description |
| `website` | string (optional) | Committee website URL |
| `mailing_list` | string (optional) | Mailing list address |
| `chat_channel` | string (optional) | Chat channel identifier |
| `enable_voting` | bool | Whether voting is enabled |
| `sso_group_enabled` | bool | Whether SSO group is enabled |
| `sso_group_name` | string (optional) | SSO group name |
| `requires_review` | bool | Whether membership requires review |
| `public` | bool | Whether the committee is publicly visible |
| `join_mode` | string (optional) | How members can join |
| `calendar.public` | bool (optional) | Whether the committee calendar is public; omitted when the `calendar` object is empty |
| `parent_uid` | string (optional) | UID of the parent committee (if nested) |
| `repository` | string (optional) | Committee repository URL |
| `scope` | []string (optional) | Committee scope bullet points |
| `deliverables` | []string (optional) | Committee deliverables bullet points |
| `key_dates` | []object (optional) | Committee key-dates timeline, each with `date` (`YYYY-MM`) and `label` |
| `external_sources` | []object (optional) | Source-labeled external entities linked to the committee (e.g. OCG groups/events), each with `provider`, `entity_type`, `label`, `url`, and optional `external_id`, `external_category`, `external_region`, `external_event_category` |
| `charter` | object (optional) | Committee charter: a link to an externally hosted document, with `url` (empty once cleared), `version`, `updated_at`, and optional `updated_by`. Present once a charter has ever existed for the committee, including after removal. `charter.updated_by` has `avatar` (string), `name` (string), `username` (string — LFX username) — **`email` is deliberately omitted**, as it is for link, folder, and document audit users, because a public committee's charter is reachable by anonymous callers via `GET /committees/{uid}`; see `sanitizeCommitteeBaseForPublish` in `internal/service/committee_writer.go` |
| `total_members` | int | Current total member count. A derived counter, not set by API writes: the service recounts it from the committee's members on each `committee_member.created`/`deleted` event and by the `committee-cli sync total-members-attribute` repair (scheduled with `--drift-only`). Under audit a changed count is emitted as a reindex (projection) event with the committee's unchanged authoritative revision |
| `total_voting_repos` | int | Current total voting repos count |
| `has_mailing_list` | bool | Whether a related mailing list exists |
| `created_at` | timestamp | Creation time (RFC3339) |
| `updated_at` | timestamp | Last update time (RFC3339) |

### Tags

| Tag Format | Example | Purpose |
|---|---|---|
| `{uid}` | `061a110a-7c38-4cd3-bfcf-fc8511a37f35` | Direct lookup by UID |
| `committee_uid:{uid}` | `committee_uid:061a110a-7c38-4cd3-bfcf-fc8511a37f35` | Namespaced lookup by UID |
| `project_uid:{value}` | `project_uid:cbef1ed5-17dc-4a50-84e2-6cddd70f6878` | Find committees for a project |
| `project_slug:{value}` | `project_slug:test-project-slug-1` | Find committees by project slug |
| `parent_uid:{value}` | `parent_uid:9493eae5-cd73-4c4a-b28f-3b8ec5280f6c` | Find child committees of a parent |
| `category:{value}` | `category:Board` | Find committees by category |
| `display_name:{value}` | `display_name:Technical Steering Committee` | Find committee by display name |
| `sso_group_name:{value}` | `sso_group_name:my-project-technical-steering-committee` | Find committee by SSO group name / public URL slug |

### Access Control (IndexingConfig)

| Field | Value |
|---|---|
| `access_check_object` | `committee:{uid}` |
| `access_check_relation` | `viewer` |
| `history_check_object` | `committee:{uid}` |
| `history_check_relation` | `auditor` |

### Search Behavior

| Field | Value |
|---|---|
| `fulltext` | `name`, `display_name`, `description` (deduplicated) |
| `name_and_aliases` | `name`, `display_name` (deduplicated) |
| `sort_name` | `name` |
| `public` | set from `committee.public` |

### Parent References

| Ref | Condition |
|---|---|
| `project:{project_uid}` | Always set |
| `committee:{parent_uid}` | Only when `parent_uid` is set |

---

## Committee Settings

**Object type:** `committee_settings`

**NATS subject:** `lfx.index.committee_settings`

**Source struct:** `internal/domain/model/committee_settings.go` — `CommitteeSettings`

**Indexed on:** create, update, delete of committee settings. Settings share the same UID as their parent committee.

### Data Schema

| Field | Type | Description |
|---|---|---|
| `uid` | string | Committee UID (same as the parent committee) |
| `business_email_required` | bool | Whether a business email is required to join |
| `show_meeting_attendees` | bool | Whether meeting attendees are visible |
| `members_can_view_social_listening` | bool | Whether members of this committee can view Social Listening for the committee's foundation. Defaults to `false`. Records written before this field was introduced read as `false` from the API, but their indexed documents lack the field until the settings are re-indexed (`committee-cli sync reindex-settings`), so filter on `true`, not on `false`. This indexed copy is not an authorization source: consumers deciding access must read the live setting from `GET /committees/{uid}/settings`. |
| `member_visibility` | string | Who can see members |
| `has_chat_webhook` | bool | Whether a Slack Incoming Webhook URL is configured. Computed from `chat_webhook_url` at write time; the raw URL is never indexed. Records written before this field was introduced will have `false` regardless of whether a webhook was set. |
| `last_reviewed_at` | string (optional) | RFC3339 timestamp of the last membership review |
| `last_reviewed_by` | string (optional) | LF username of who performed the last review |
| `writers` | []object | Users with write access. Each object has `avatar` (string), `email` (string), `name` (string), `username` (string — LFX username), and optionally `invite` (object — see [Invite Object](#invite-object)) when the user has no LFID yet |
| `auditors` | []object | Users with audit access. Each object has `avatar` (string), `email` (string), `name` (string), `username` (string — LFX username), and optionally `invite` (object — see [Invite Object](#invite-object)) when the user has no LFID yet |
| `created_at` | timestamp | Creation time (RFC3339) |
| `updated_at` | timestamp | Last update time (RFC3339) |

Review values are server-stamped from a verified human principal on the
dedicated `POST /committees/{uid}/review` action, or imported by the explicitly
allowlisted v1 sync helper. Unrelated settings PUTs preserve the pair. The old/new settings domain event,
not an indexer snapshot, identifies a new review for reverse sync.

#### Invite Object

> **Legacy:** the service no longer writes invite metadata onto settings user entries — LFID settings invites are owned by the invite service, and acceptance is reconciled by email (see `docs/invite-application-flows.md`). The nested `invite` object may still appear on older indexed records; it is preserved across settings updates and cleared (with `username` populated) when the user's invite acceptance is reconciled.

| Field | Type | Description |
|---|---|---|
| `uid` | string | Invite UID returned by the invite service |
| `email` | string | Email address the invite was delivered to |
| `expires_at` | timestamp (optional) | Invite expiry time (RFC3339); absent if the invite service did not return an expiry |

### Tags

Same tag set as the parent [Committee](#committee).

### Access Control (IndexingConfig)

| Field | Value |
|---|---|
| `access_check_object` | `committee:{uid}` |
| `access_check_relation` | `auditor` |
| `history_check_object` | `committee:{uid}` |
| `history_check_relation` | `auditor` |

Settings are checked against the parent committee's `auditor` relation, the same
guard the API uses for `GET /committees/{uid}/settings`. A settings record shares its
committee's UID, and the OpenFGA model has no `committee_settings` type. Documents
indexed before this anchor was adopted used `committee_settings:{uid}`, which no
caller can satisfy; `committee-cli sync repair-settings-index` re-anchors them and
removes settings documents whose settings record no longer exists.

### Search Behavior

| Field | Value |
|---|---|
| `fulltext` | _(none)_ |
| `name_and_aliases` | _(none)_ |
| `sort_name` | _(none)_ |
| `public` | `false` (always — settings carry writer/auditor emails; auditor access check is required regardless of committee visibility) |

### Parent References

_(none)_

---

## Committee Member

**Object type:** `committee_member`

**NATS subject:** `lfx.index.committee_member`

**Source struct:** `internal/domain/model/committee_member.go` — `CommitteeMember`

**Indexed on:** create, update, delete of a committee member. A bulk member create publishes one create message per added row and none for skipped or failed rows. Also `ActionDeleted` when the parent committee is deleted, only when the store removes the committee's children itself (the PostgreSQL store; see [Committee delete](#committee-delete)). Also `ActionDeleted` from `committee-cli storage prune-orphans`, which deletes the members a deleted committee left behind in the `kv` and `dual` modes: it publishes only this indexer message, without the member deleted event and without a `member_remove`.

Also `ActionUpdated` when the member's [data issues](#data-issues) change without a member write: when the committee's `enable_voting` or `business_email_required` setting changes, and from `committee-cli sync member-data-issues`. These re-index the stored member as-is and publish only this indexer message, without a member event and without a `member_put`.

Bulk member recovery resumes the original member inputs/UID and missing storage indexes, refreshing only the service-derived committee name/category, project UID/slug and `data_issues` under the commit revision guard before electing one create publication attempt. A retirement-only cleanup error does not suppress the confirmed winner's publication outcome. Pending operations are not completed memberships, and completed retries do not replay publication. This preserves the best-effort delivery semantics above: a crash between storage completion and publication is not repaired by an automatic notification/event replay. See [recoverable bulk storage](nats-storage.md#recoverable-bulk-member-creation).

### Data Schema

| Field | Type | Description |
|---|---|---|
| `uid` | string | Member unique identifier |
| `committee_uid` | string | UID of the committee this member belongs to |
| `committee_name` | string | Name of the committee |
| `committee_category` | string | Category of the committee |
| `project_uid` | string (optional) | UID of the owning project |
| `project_slug` | string (optional) | Slug of the owning project |
| `username` | string | Member's username |
| `email` | string | Member's email address |
| `first_name` | string | Member's first name |
| `last_name` | string | Member's last name |
| `job_title` | string (optional) | Member's job title |
| `linkedin_profile` | string (optional) | Member's LinkedIn profile URL |
| `appointed_by` | string | Who appointed this member |
| `status` | string | Membership status |
| `role.name` | string | Role name within the committee |
| `role.start_date` | string (optional) | Role start date |
| `role.end_date` | string (optional) | Role end date |
| `voting.status` | string | Voting status (e.g., `Voting Rep`, `Non-Voting`) |
| `voting.start_date` | string (optional) | Voting eligibility start date |
| `voting.end_date` | string (optional) | Voting eligibility end date |
| `organization.id` | string (optional) | Member's organization ID |
| `organization.name` | string | Member's organization name |
| `organization.website` | string (optional) | Member's organization website |
| `avatar` | string (optional) | Member's avatar URL |
| `data_issues` | array of string (optional) | The member's [data issues](#data-issues); omitted when there are none |
| `created_at` | timestamp | Creation time (RFC3339) |
| `updated_at` | timestamp | Last update time (RFC3339) |

### Tags

| Tag Format | Example | Purpose |
|---|---|---|
| `{uid}` | `c53dc2b0-b7ed-483f-9296-b7d904e8d168` | Direct lookup by UID |
| `committee_member_uid:{uid}` | `committee_member_uid:c53dc2b0-b7ed-483f-9296-b7d904e8d168` | Namespaced lookup by UID |
| `committee_uid:{value}` | `committee_uid:061a110a-7c38-4cd3-bfcf-fc8511a37f35` | Find members of a committee |
| `committee_category:{value}` | `committee_category:Board` | Find members by committee category |
| `username:{value}` | `username:govofficial4` | Find members by username |
| `email:{value}` | `email:gac010@example.com` | Find members by email |
| `voting_status:{value}` | `voting_status:Voting Rep` | Find members by voting status |
| `organization_id:{value}` | `organization_id:org-789` | Find members by organization ID |
| `organization_name:{value}` | `organization_name:The Linux Foundation` | Find members by organization name |
| `organization_website:{value}` | `organization_website:linuxfoundation.org` | Find members by organization website |
| `project_uid:{value}` | `project_uid:cbef1ed5-17dc-4a50-84e2-6cddd70f6878` | Find members by project UID |
| `project_slug:{value}` | `project_slug:test-project` | Find members by project slug |
| `data_issue:{code}` | `data_issue:organization_missing` | Find members with a data issue; one tag per code |

> Tags for `username`, `email`, `voting_status`, `organization_id`, `organization_name`, `organization_website`, `project_uid`, and `project_slug` are only emitted when the value is non-empty.

### Data Issues

`data_issues` lists problems with a member's stored data. They never block a write by themselves: a create, and an update that changes the organization or voting fields, are still validated as before, but an update that leaves those fields alone, and every internal write, is accepted even when the member already has issues. An empty voting status and `None` both mean no status: replacing one with the other does not count as changing the voting fields, and an update of a member with either may send `None` on a voting committee. A create still rejects `None` there.

| Code | Meaning |
|---|---|
| `organization_missing` | The committee requires an organization (`enable_voting` or `business_email_required` is on) and the member has no usable organization information: neither a non-empty `organization.id` nor both a non-empty `organization.name` and `organization.website`. Values are trimmed, so whitespace-only values count as empty. This is the same test that member create and update validation applies, so a name and website count as organization information even without an id, and such a member is not flagged. |
| `organization_not_member` | `organization.id` is set but does not resolve to a live B2B organization (member-service `b2b_org` lookup), on any committee. Ids that are not SFID-shaped and the v1 placeholder account `0014100001NrJWnAAN` always count. |
| `voting_status_missing` | The committee has voting enabled and `voting.status` is empty or `None`. |

The codes are computed on every member write and stored with the member, and the API returns the stored value. They are recomputed for the committee's members when `enable_voting` or `business_email_required` changes. Each refresh pass computes against one read of both settings and re-reads them after its member writes; if either changed meanwhile, it starts over against the current values, so a concurrent change to the other setting does not leave codes computed from superseded settings. It makes at most three passes: if either setting changes again during the third, the refresh fails without another pass, and members it already wrote can keep codes computed from superseded settings, as with any failed refresh below. A member create or update likewise re-reads both settings after its write; if either changed since it read them, it recomputes the stored member's settings-dependent codes against the current values and writes them under the member's revision as a projection, not a second audited mutation, because the refresh may have listed the member before the write landed. It then publishes and returns the stored codes, including when the refresh already stored them. The settings-change refresh is best-effort: it runs once from the service's own event, logs each member it fails to refresh, and is not retried, so a member it fails to refresh keeps stale `data_issues` until the member is next written or `committee-cli sync member-data-issues --committee-uid <uid> --dry-run=false` is run (the command is a dry run by default). A member that is stored but fails to re-index is repaired by running it with both `--reindex` and `--dry-run=false`. Every member create and update with an SFID-shaped organization id other than the v1 placeholder looks it up in `b2b_org`, including an update that keeps the same id, so the write waits on a member-service lookup bounded at 10 seconds; the rows of one bulk create share each successful lookup. When the `b2b_org` lookup is unavailable, a write keeps the stored `organization_not_member` result for the same id. Members not written since the field was introduced carry no `data_issues` until they are next written or `committee-cli sync member-data-issues --dry-run=false` has run; that command recomputes every member whose committee still exists, and skips the members a deleted committee left behind: the `kv` and `dual` modes keep them, and the `postgres` and `dual-pg` modes hold the ones `storage migrate` copied from KV (`committee-cli storage prune-orphans` removes them in the `kv` and `dual` modes).

### Access Control (IndexingConfig)

| Field | Value |
|---|---|
| `access_check_object` | `committee:{committee_uid}` |
| `access_check_relation` | `viewer` |
| `history_check_object` | `committee:{committee_uid}` |
| `history_check_relation` | `auditor` |

### Search Behavior

| Field | Value |
|---|---|
| `fulltext` | `first_name`, `last_name`, `email`, `organization.name` |
| `name_and_aliases` | `committee_name`, `first_name`, `last_name`, `username`, `"first_name last_name"` (non-empty values only) |
| `sort_name` | `first_name` |
| `public` | _(omitted; viewer access check required)_ |

### Parent References

| Ref | Condition |
|---|---|
| `committee:{committee_uid}` | Always set |

---

## Committee Member Roster

**Object type:** `committee_member_roster`

**NATS subject:** `lfx.index.committee_member_roster`

**Source struct:** `internal/domain/model/committee_member_roster.go` — `CommitteeMemberRoster`, built from `CommitteeMember` by `CommitteeMember.Roster()`

The roster record is the e-mail-free copy of a [committee member](#committee-member), readable by `committee#roster_viewer` (see [Roster access](fga-contract.md#roster-access-roster_viewer)). It is published alongside the member record and does not replace it: the member record, its subject, its data and its `viewer` access check are unchanged. It has the same document ID (the member UID) under its own object type.

**Indexed on:** every publication of the member record: create, update and delete of a member (including bulk create, reassign, the member writes of user events and invite acceptance), the [data issues](#data-issues) re-index (`committee-cli sync member-data-issues`, which is also the backfill: with `--reindex --dry-run=false` it re-indexes every member and its roster record), the cascade delete of a committee by the PostgreSQL store, and `committee-cli storage prune-orphans`. A delete carries only the member UID, as the member record's does.

In audited mode (`COMMITTEE_AUDIT_ENABLED=true`) the member record goes through the audit outbox, but the roster record keeps the legacy fire-and-forget delivery on every member write: it is a derived projection with no history of its own. `sync member-data-issues --reindex` is refused in that mode, so it cannot backfill roster records there.

**Existing members:** a member gets its roster record on its next write. To publish every roster record without waiting, run `committee-cli sync member-data-issues --reindex --dry-run=false` after deploying. Until then, a roster query returns only the members written since the deploy.

### Data Schema

The fields are listed explicitly in `CommitteeMemberRoster`; a field added to the member record does not reach the roster record by itself.

| Field | Type | Description |
|---|---|---|
| `uid` | string | Member unique identifier |
| `committee_uid` | string | UID of the committee this member belongs to |
| `committee_name` | string | Name of the committee |
| `committee_category` | string | Category of the committee |
| `project_uid` | string (optional) | UID of the owning project |
| `project_slug` | string (optional) | Slug of the owning project |
| `username` | string (optional) | Member's username |
| `first_name` | string | Member's first name |
| `last_name` | string | Member's last name |
| `job_title` | string (optional) | Member's job title |
| `avatar` | string (optional) | Member's avatar URL |
| `appointed_by` | string | Who appointed this member |
| `status` | string | Membership status |
| `role.name` | string | Role name within the committee |
| `role.start_date` | string (optional) | Role start date |
| `role.end_date` | string (optional) | Role end date |
| `voting.status` | string | Voting status |
| `voting.start_date` | string (optional) | Voting eligibility start date |
| `voting.end_date` | string (optional) | Voting eligibility end date |
| `organization.id` | string (optional) | Member's organization ID |
| `organization.name` | string | Member's organization name |
| `organization.website` | string (optional) | Member's organization website |
| `created_at` | timestamp | Creation time (RFC3339) |
| `updated_at` | timestamp | Last update time (RFC3339) |

Not included: `email`, `linkedin_profile` and `data_issues`. The keys are absent, not empty.

### Tags

The [member tags](#tags-2) without `email:{value}` and `data_issue:{code}`: `{uid}`, `committee_member_uid:{uid}`, `committee_uid:{value}`, `committee_category:{value}`, `project_uid:{value}`, `project_slug:{value}`, `username:{value}`, `voting_status:{value}`, `organization_id:{value}`, `organization_name:{value}` and `organization_website:{value}`, each only when the value is non-empty.

### Access Control (IndexingConfig)

| Field | Value |
|---|---|
| `access_check_object` | `committee:{committee_uid}` |
| `access_check_relation` | `roster_viewer` |
| `history_check_object` | `committee:{committee_uid}` |
| `history_check_relation` | `auditor` |

### Search Behavior

| Field | Value |
|---|---|
| `fulltext` | `first_name`, `last_name`, `organization.name` (non-empty values only) |
| `name_and_aliases` | `committee_name`, `first_name`, `last_name`, `username`, `"first_name last_name"` (non-empty values only) |
| `sort_name` | `first_name` |
| `public` | _(omitted; a public roster is granted through `roster_viewer` on `user:*`, not the indexer's public bypass)_ |

### Parent References

| Ref | Condition |
|---|---|
| `committee:{committee_uid}` | Always set |

---

## Committee Document

**Object type:** `committee_document`

**NATS subject:** `lfx.index.committee_document`

**Source struct:** `internal/domain/model/committee_document.go` — `CommitteeDocument`

**Indexed on:** upload/create, update and delete of a committee document. `PUT /committees/{uid}/documents/{document_uid}` publishes `ActionUpdated` with the whole document, so a rename, a changed description and a move all arrive as one message: a move changes the `folder_uid` tag (a document at the root has none). The uploaded file is never changed by an update. Also `ActionDeleted` when the parent committee is deleted, only when the store removes the committee's children itself (the PostgreSQL store; see [Committee delete](#committee-delete)).

### Data Schema

| Field | Type | Description |
|---|---|---|
| `uid` | string | Document unique identifier |
| `committee_uid` | string | UID of the owning committee |
| `folder_uid` | string (optional) | UID of the folder this document belongs to |
| `name` | string | Display name for the document |
| `description` | string (optional) | Document description |
| `file_name` | string | Original uploaded file name |
| `file_size` | int | File size in bytes |
| `content_type` | string | Uploaded MIME type |
| `created_by` | object (optional) | User who uploaded the document. Object has `avatar` (string), `name` (string), `username` (string — LFX username). Email is deliberately omitted from viewer-accessible payloads |
| `updated_by` | object (optional) | User who last updated the document. Same shape as `created_by`; identical to `created_by` on upload |
| `created_at` | timestamp | Creation time (RFC3339) |
| `updated_at` | timestamp | Last update time (RFC3339) |

### Tags

| Tag Format | Example | Purpose |
|---|---|---|
| `{uid}` | `d0c1b2a3-...` | Direct lookup by UID |
| `committee_document_uid:{uid}` | `committee_document_uid:d0c1b2a3-...` | Namespaced lookup by UID |
| `committee_uid:{value}` | `committee_uid:061a110a-...` | Find documents belonging to a committee |
| `folder_uid:{value}` | `folder_uid:f0a1b2c3-...` | Find documents within a folder |
| `content_type:{value}` | `content_type:application/pdf` | Find documents by content type |
| `uploaded_by:{value}` | `uploaded_by:jdoe` | Find documents by uploader (username from `created_by.username`) |

> Tags for `folder_uid`, `content_type`, and `uploaded_by` are only emitted when the value is non-empty. Legacy KV records with only `uploaded_by_username` are normalized to `created_by.username` at index time after migration.

### Access Control (IndexingConfig)

| Field | Value |
|---|---|
| `access_check_object` | `committee:{committee_uid}` |
| `access_check_relation` | `viewer` |
| `history_check_object` | `committee:{committee_uid}` |
| `history_check_relation` | `auditor` |

### Search Behavior

| Field | Value |
|---|---|
| `fulltext` | `name`, `description`, `file_name` |
| `name_and_aliases` | `name` |
| `sort_name` | `name` |
| `public` | _(omitted; viewer access check required)_ |

### Parent References

| Ref | Condition |
|---|---|
| `committee:{committee_uid}` | Always set |

---

## Committee Invite

**Object type:** `committee_invite`

**NATS subject:** `lfx.index.committee_invite`

**Source struct:** `internal/domain/model/committee_invite.go` — `CommitteeInvite`

**Indexed on:** create and status updates of a committee invite (reinstate, revoke, accept, decline). Also `ActionDeleted` when the parent committee is deleted, only when the store removes the committee's children itself (the PostgreSQL store; see [Committee delete](#committee-delete)).

### Data Schema

| Field | Type | Description |
|---|---|---|
| `uid` | string | Invite unique identifier |
| `committee_uid` | string | UID of the committee this invite belongs to |
| `committee_name` | string | Name of the committee at the time the invite was created |
| `organization_required` | boolean | True when the committee has voting enabled or requires a business email; the UI uses this to decide whether to prompt for an organization on accept |
| `invitee_email` | string | Email address of the invitee |
| `role` | string | Role the invitee is being invited to |
| `organization` | object | Organization for the invitee (`id`, `name`, `website`) when provided on create |
| `status` | string | Invite status (e.g., `pending`, `accepted`, `declined`, `revoked`) |
| `inviter` | object (optional) | The user who created the invite (`name`, `username`, `email`, `avatar`), resolved from the authenticated principal at creation time; absent when the principal could not be resolved. Surfaced in-app so the invitee sees who invited them |
| `expires_at` | timestamp (optional) | Invite link expiry (RFC3339). Set at fresh creation to `created_at + 30 days`, mirroring the invite-service default token TTL. On reinstate of a revoked, declined, expired or member-less accepted invite, refreshed to `now + 30 days` (the original `created_at` is preserved, so this field is **not** always `created_at + 30 days`). Absent on legacy records created before this field existed |
| `created_at` | timestamp | Creation time (RFC3339) |

### Tags

| Tag Format | Example | Purpose |
|---|---|---|
| `{uid}` | `c53dc2b0-...` | Direct lookup by UID |
| `committee_invite_uid:{uid}` | `committee_invite_uid:c53dc2b0-...` | Namespaced lookup by UID |
| `committee_uid:{value}` | `committee_uid:061a110a-...` | Find invites for a committee |
| `invitee_email:{value}` | `invitee_email:user@example.com` | Find invites by invitee email |
| `status:{value}` | `status:pending` | Find invites by status |

> Tags for `invitee_email` and `status` are only emitted when the value is non-empty.

### Access Control (IndexingConfig)

| Field | Value |
|---|---|
| `access_check_object` | `committee:{committee_uid}` |
| `access_check_relation` | `viewer` |
| `history_check_object` | `committee:{committee_uid}` |
| `history_check_relation` | `auditor` |

### Search Behavior

| Field | Value |
|---|---|
| `fulltext` | `invitee_email` |
| `name_and_aliases` | `invitee_email` |
| `sort_name` | `invitee_email` |
| `public` | `false` (always) |

### Parent References

| Ref | Condition |
|---|---|
| `committee:{committee_uid}` | Always set |

---

## Committee Application

**Object type:** `committee_application`

**NATS subject:** `lfx.index.committee_application`

**Source struct:** `internal/domain/model/committee_application.go` — `CommitteeApplication`

**Indexed on:** create and status updates of a committee application (reapply, approve, reject, withdraw), and cascade `ActionDeleted` (plus KV record deletion) when the parent committee is deleted.

### Data Schema

| Field | Type | Description |
|---|---|---|
| `uid` | string | Application unique identifier |
| `committee_uid` | string | UID of the committee this application belongs to |
| `applicant_email` | string | Email address of the applicant |
| `applicant_username` | string (optional) | LFID username of the applicant (omitted for email-only applicants) |
| `message` | string | Application message from the applicant |
| `status` | string | Application status (`pending`, `approved`, `rejected`, `withdrawn`) |
| `reviewer_notes` | string | Notes left by the reviewer |
| `organization` | object (optional) | Organization confirmed by the applicant at submission time |
| `organization.id` | string (optional) | Organization ID |
| `organization.name` | string (optional) | Organization name |
| `organization.website` | string (optional) | Organization website |
| `created_at` | timestamp | Creation time (RFC3339) |

### Tags

| Tag Format | Example | Purpose |
|---|---|---|
| `{uid}` | `a1b2c3d4-...` | Direct lookup by UID |
| `committee_application_uid:{uid}` | `committee_application_uid:a1b2c3d4-...` | Namespaced lookup by UID |
| `committee_uid:{value}` | `committee_uid:061a110a-...` | Find applications for a committee |
| `applicant_email:{value}` | `applicant_email:user@example.com` | Find applications by applicant email |
| `username:{value}` | `username:first-last` | Find applications by applicant LFID username |
| `status:{value}` | `status:pending` | Find applications by status |

> Tags for `applicant_email`, `username`, and `status` are only emitted when the value is non-empty. The `username` tag is absent for email-only applicants who have not registered an LFID.

### Access Control (IndexingConfig)

| Field | Value |
|---|---|
| `access_check_object` | `committee_application:{uid}` |
| `access_check_relation` | `viewer` |
| `history_check_object` | `committee:{committee_uid}` |
| `history_check_relation` | `auditor` |

The `viewer` relation on `committee_application:{uid}` resolves to the applicant (`committee_application#applicant`) and any committee auditor (`committee_application#committee → committee#auditor`). Plain committee members and anonymous callers do not satisfy it.

### Search Behavior

| Field | Value |
|---|---|
| `fulltext` | `message` |
| `name_and_aliases` | _(none)_ |
| `sort_name` | _(none)_ |
| `public` | `false` (always) |

### Parent References

| Ref | Condition |
|---|---|
| `committee:{committee_uid}` | Always set |

---

## Committee Link

**Object type:** `committee_link`

**NATS subject:** `lfx.index.committee_link`

**Source struct:** `internal/domain/model/committee_link.go` — `CommitteeLink`

**Indexed on:** create, update and delete of a committee link. `PUT /committees/{uid}/links/{link_uid}` publishes `ActionUpdated` with the whole link, so a rename, a changed URL or description, and a move all arrive as one message: a move changes the `folder_uid` tag and the `committee_link_folder` parent ref (a link moved to the root has neither). Also `ActionDeleted` when the parent committee is deleted, only when the store removes the committee's children itself (the PostgreSQL store; see [Committee delete](#committee-delete)).

### Data Schema

| Field | Type | Description |
|---|---|---|
| `uid` | string | Link unique identifier |
| `committee_uid` | string | UID of the owning committee |
| `folder_uid` | string (optional) | UID of the folder this link belongs to |
| `name` | string | Link display name |
| `url` | string | Link URL |
| `description` | string (optional) | Link description |
| `created_by` | object (optional) | User who created the link. Object has `avatar` (string), `name` (string), `username` (string — LFX username). Email is deliberately omitted from viewer-accessible payloads |
| `updated_by` | object (optional) | User who last updated the link. Same shape as `created_by`; identical to `created_by` on create |
| `created_at` | timestamp | Creation time (RFC3339) |
| `updated_at` | timestamp | Last update time (RFC3339) |

### Tags

| Tag Format | Example | Purpose |
|---|---|---|
| `{uid}` | `a1b2c3d4-...` | Direct lookup by UID |
| `committee_link_uid:{uid}` | `committee_link_uid:a1b2c3d4-...` | Namespaced lookup by UID |
| `committee_uid:{value}` | `committee_uid:061a110a-...` | Find links belonging to a committee |
| `folder_uid:{value}` | `folder_uid:f0a1b2c3-...` | Find links within a folder |
| `uploaded_by:{value}` | `uploaded_by:jdoe` | Find links by creator (username from `created_by.username`) |

> `folder_uid` tag is only emitted when `folder_uid` is set. Legacy KV records with only `created_by_username` are normalized to `created_by.username` at index time after migration.

### Access Control (IndexingConfig)

| Field | Value |
|---|---|
| `access_check_object` | `committee:{committee_uid}` |
| `access_check_relation` | `viewer` |
| `history_check_object` | `committee:{committee_uid}` |
| `history_check_relation` | `auditor` |

### Search Behavior

| Field | Value |
|---|---|
| `fulltext` | `name`, `description`, `url` |
| `name_and_aliases` | `name` |
| `sort_name` | `name` |
| `public` | _(omitted; viewer access check required)_ |

### Parent References

| Ref | Condition |
|---|---|
| `committee:{committee_uid}` | Always set |
| `committee_link_folder:{folder_uid}` | Only when `folder_uid` is set |

---

## Committee Link Folder

**Object type:** `committee_link_folder`

**NATS subject:** `lfx.index.committee_link_folder`

**Source struct:** `internal/domain/model/committee_link.go` — `CommitteeLinkFolder`

**Indexed on:** create, update (rename) and delete of a committee link folder. `PUT /committees/{uid}/folders/{folder_uid}` publishes `ActionUpdated` with the whole folder, so the `name` and sort name change with it; links and documents refer to a folder by uid, so none of them is republished. Also `ActionDeleted` when the parent committee is deleted, only when the store removes the committee's children itself (the PostgreSQL store; see [Committee delete](#committee-delete)).

### Data Schema

| Field | Type | Description |
|---|---|---|
| `uid` | string | Folder unique identifier |
| `committee_uid` | string | UID of the owning committee |
| `name` | string | Folder name |
| `created_by` | object (optional) | User who created the folder. Object has `avatar` (string), `name` (string), `username` (string — LFX username). Email is deliberately omitted from viewer-accessible payloads |
| `updated_by` | object (optional) | User who last updated the folder. Same shape as `created_by`; identical to `created_by` on create |
| `created_at` | timestamp | Creation time (RFC3339) |
| `updated_at` | timestamp | Last update time (RFC3339) |

### Tags

| Tag Format | Example | Purpose |
|---|---|---|
| `{uid}` | `f0a1b2c3-...` | Direct lookup by UID |
| `committee_link_folder_uid:{uid}` | `committee_link_folder_uid:f0a1b2c3-...` | Namespaced lookup by UID |
| `committee_uid:{value}` | `committee_uid:061a110a-...` | Find folders belonging to a committee |
| `uploaded_by:{value}` | `uploaded_by:jdoe` | Find folders by creator (username from `created_by.username`) |

> Legacy KV records with only `created_by_username` are normalized to `created_by.username` at index time after migration.

### Access Control (IndexingConfig)

| Field | Value |
|---|---|
| `access_check_object` | `committee:{committee_uid}` |
| `access_check_relation` | `viewer` |
| `history_check_object` | `committee:{committee_uid}` |
| `history_check_relation` | `auditor` |

### Search Behavior

| Field | Value |
|---|---|
| `fulltext` | `name` |
| `name_and_aliases` | `name` |
| `sort_name` | `name` |
| `public` | _(omitted; viewer access check required)_ |

### Parent References

| Ref | Condition |
|---|---|
| `committee:{committee_uid}` | Always set |

---

## Group Weekly Brief

**Object type:** `group_weekly_brief`

**NATS subject:** `lfx.index.group_weekly_brief`

**Source struct:** `internal/domain/model/group_weekly_brief.go` — `GroupWeeklyBrief`

**Indexed on:** successful terminal writes in the `generated`, `edited`, and `error` states — specifically the generator's `Fulfill` path and the writer's `Update` path. The initial `generating` write issued by `Request()` does **not** emit a live index event. The `backfill-weekly-brief-index` CLI command (re-)indexes stored briefs in **all** states including `generating`; a `generating` entry will be overwritten automatically when the brief reaches a terminal state via live emission. Also `ActionDeleted` when the parent committee is deleted, only when the store removes the committee's children itself (the PostgreSQL store; see [Committee delete](#committee-delete)).

### Data Schema

| Field | Type | Description |
|---|---|---|
| `uid` | string | Brief unique identifier |
| `committee_uid` | string | UID of the committee this brief belongs to |
| `window_start` | timestamp | Start of the brief's reporting window (RFC3339) |
| `window_end` | timestamp | End of the brief's reporting window (RFC3339) |
| `state` | string | Draft state (e.g., `empty`, `generating`, `generated`, `edited`, `approved`, `error`) |
| `error_reason` | string (optional) | Machine-readable reason for the `error` state; omitted on non-error briefs. Known values: `no_sources` (no activity in the lookback window), `ai_error` (AI generation failure). |
| `brief_text` | string (optional) | Generated brief body; omitted when empty (e.g. `generating` or `error` state briefs). |
| `source_refs` | []object (optional) | References to the source artifacts the brief was generated from; omitted when empty. Each object has `kind` (string — source category, e.g. `meeting`, `mailing-list`, `doc`), `id` (string — source-system identifier, a URL or UID), and optionally `title` (string — short human label) and `excerpt` (string — source snippet). Restricted upstream sources carry only `kind` and `id`, never raw titles or excerpts (see Access Control). `title` and `excerpt` are omitted when empty. |
| `prompt_version` | string (optional) | Version identifier of the prompt used to generate the brief; omitted when empty. |
| `model` | string (optional) | Identifier of the model used to generate the brief; omitted when empty. |
| `regeneration_count` | int | Number of times the brief has been regenerated |
| `private_source_present` | bool | Whether any source artifact used was private. UI disclosure flag — does not gate query-service access (see Access Control). |
| `created_at` | timestamp | Creation time (RFC3339) |
| `updated_at` | timestamp | Last update time (RFC3339) |
| `last_edited_at` | timestamp (optional) | Time of the most recent chair edit via `PUT /current`; omitted (`null` / absent) on briefs that have never been edited. Uses a pointer-typed field so the zero time is not emitted. |
| `last_edited_by` | string (optional) | Heimdall principal (LFX username) who performed the most recent chair edit; omitted when `last_edited_at` is absent. |

> **State lifecycle.** A brief is created in `generating` when a generate is requested — the request is accepted (202) and the source gather + LLM run asynchronously. On success the brief moves to `generated`; a manual edit moves it to `edited`, and `approved` marks it ready. `error` is the terminal failure state (no activity in the window, or an AI/generation failure). Typical flow: `generating → generated → (edited) → approved`, with `error` reachable from `generating`. (`empty` is a reserved enum value; the current generate flow does not create briefs in the `empty` state.)

### Tags

| Tag Format | Example | Purpose |
|---|---|---|
| `{uid}` | `c53dc2b0-b7ed-483f-9296-b7d904e8d168` | Direct lookup by UID |
| `group_weekly_brief_uid:{uid}` | `group_weekly_brief_uid:c53dc2b0-b7ed-483f-9296-b7d904e8d168` | Namespaced lookup by UID |
| `committee_uid:{value}` | `committee_uid:061a110a-7c38-4cd3-bfcf-fc8511a37f35` | Find weekly briefs for a committee |
| `state:{value}` | `state:generated` | Find briefs by state |

### Access Control (IndexingConfig)

| Field | Value |
|---|---|
| `access_check_object` | `committee:{committee_uid}` |
| `access_check_relation` | `viewer` |
| `history_check_object` | `committee:{committee_uid}` |
| `history_check_relation` | `auditor` |

> **Access:** Brief visibility matches the committee's own visibility — if the committee is public,
> any viewer can query briefs; if private, only members and elevated users (auditors/admins) can.
> This mirrors the existing `GET /current` endpoint. `private_source_present` is a UI disclosure
> flag for the BFF/UI; it does not restrict access at the indexer/query-service layer.

The viewer access decision permits the **synthesized narrative** (`brief_text`), not
verbatim restricted upstream artifacts. Source references for private meetings,
AI meeting summaries whose access level is not `public`, private mailing-list
threads (including threads containing any private reply), all surveys, and all
project memberships contain only `kind` and `id`. They omit raw source titles,
summary bodies, thread snippets, survey response statistics, and membership
company/tier/purchase details. These sources remain available to the AI for
narrative synthesis. Public source references may retain titles and excerpts;
member-roster references continue to honor the committee's `member_visibility`.
This policy applies before chair review, starting in `generated` state, and to
both the REST response and the indexed document.

**Existing-data rollout:** The generation fix does not rewrite previously stored
briefs or indexed documents. Before treating an environment as remediated, remove
legacy `source_refs[].title` and `source_refs[].excerpt` from affected stored briefs
and refresh their search documents. Legacy references do not record per-source
visibility, so clearing these fields on all legacy references is the conservative
option; preserve `kind`, `id`, and the narrative. Reindexing alone with
`committee-cli sync backfill-weekly-brief-index` is **not** a sanitizer: clean the
stored records first. Coordinate this data cleanup separately; do not silently
regenerate or overwrite chair-edited narratives.

### Search Behavior

| Field | Value |
|---|---|
| `fulltext` | `brief_text` |
| `name_and_aliases` | _(none)_ |
| `sort_name` | _(none)_ |
| `public` | `false` (always — intentional; even for public committees, brief drafts are never indexed as public) |

### Parent References

| Ref | Condition |
|---|---|
| `committee:{committee_uid}` | Always set |
