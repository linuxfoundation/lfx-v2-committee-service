# Invite & Application Flows

This document describes how committee membership is acquired, including the full lifecycle of invites and applications, allowed state transitions, and edge cases.

---

## Overview

Committees support four membership modes, configured via the `join_mode` field on the committee (stored on `CommitteeBase`):

| `join_mode` | How members join |
| ------------- | ----------------- |
| `closed` | Admin creates members directly via `POST /committees/{uid}/members` |
| `invite_only` | Admin creates an invite; invitee accepts it |
| `application` | User submits an application; reviewer approves it |
| `open` | User self-joins via `POST /committees/{uid}/join` |

Only one mode is active at a time. Endpoints that don't match the active `join_mode` return `403 Forbidden`.

### Member name validation

Every new committee member must have a non-blank `first_name` and `last_name`
after profile enrichment. Omitted, empty, and whitespace-only names are rejected
before member persistence or downstream create events. Single-member creation,
invite acceptance, application approval, self-join, and seat replacement return
`400 Bad Request` with `first_name is required` or `last_name is required`;
bulk creation reports the affected row as `failed` / `invalid` without stopping
valid rows. Skipping enrichment does not bypass this validation.

API callers may omit names when the verified account's profile supplies them.
For a person without a complete profile, callers must supply both names; the
service does not fabricate names. This prevents a v2 member from being stored
when v1 would reject creating its user/contact. Existing incomplete members can
still be updated without supplying names; this is a creation-time requirement.
Failed invite acceptance or application approval leaves its status unchanged.

---

## Closed Mode

When `join_mode: closed`, membership is entirely admin-controlled. There is no self-service path for users.

**How it works:**

- Admin calls `POST /committees/{uid}/members` with the new member's details.
- The member is created immediately with `status: Active`.
- Invites and applications are not accepted (`403 Forbidden`).

---

## Invite Flow

### Statuses

```
pending  ──accept──▶  accepted
pending  ──decline──▶ declined
pending  ──revoke──▶  revoked
declined ──accept──▶  accepted
declined ──revoke──▶  revoked
revoked  ──re-invite──▶ pending  (reinstates existing record)
declined ──re-invite──▶ pending  (reinstates existing record)
pending  ──re-invite──▶ pending  (only once it has expired: refreshes the existing record)
accepted ──re-invite──▶ pending  (only when the member is no longer in the committee)
```

### Endpoints

| Method | Path | Actor | Description |
| -------- | ------ | ------- | ------------- |
| `POST` | `/committees/{uid}/invites` | Admin | Create a new invite (or reinstate an existing one, see below) |
| `GET` | `/committees/{uid}/invites/{invite_uid}` | Admin | Retrieve an invite |
| `POST` | `/committees/{uid}/invites/{invite_uid}/accept` | Invitee | Accept a pending or declined invite |
| `POST` | `/committees/{uid}/invites/{invite_uid}/decline` | Invitee | Decline a pending invite |
| `DELETE` | `/committees/{uid}/invites/{invite_uid}` | Admin | Revoke a pending or declined invite |

### Rules

**Creating an invite** (`POST /committees/{uid}/invites`):

- Creates a new invite with `status: pending`.
- Optional body field `organization` (`id`, `name`, `website`) stores the invitee's organization on the invite record when provided.
- The service resolves the acting user (the authenticated principal) into an `inviter` object (`name`, `username`, `email`, `avatar`) and persists it on the invite, and sets `expires_at` to `created_at + 30 days` (mirroring the invite-service default token TTL). Both are indexed so the invitee can see who invited them and when the invite expires in-app, independent of email delivery. Inviter resolution is best-effort (`resolveInviterUser` in `cmd/committee-api/service/committee_service.go`): `username` is always the principal, while `name`/`avatar` (auth-service profile metadata) and `email` (primary email) degrade to empty on lookup failure. When there is no principal, `inviter` is omitted. On reinstate (see the rules below), both `inviter` and `expires_at` are refreshed to the re-inviting actor and a fresh 30-day window.
- If an invite for the same email already exists in this committee (there is one record per committee and email), it is reinstated to `pending` in the same call, with no new record created, when its status allows it:
  - `status: revoked` or `status: declined`.
  - `status: pending` whose stored, non-zero `expires_at` has passed. A record with no `expires_at` (a legacy record) is never treated as expired.
  - `status: accepted`, when no member with that email is in the committee any more (for example the member was removed after accepting). The email is compared without regard to case or surrounding spaces, here and when the existing invite is matched. The members are looked up by that email, as when an accepted invite is accepted again; if any of them cannot be read, the request fails and the invite is left as it was, so a member who may still exist is never invited a second time.
  - A reinstate starts a fresh window (`expires_at` is set to now + 30 days), refreshes `inviter` when the acting user resolves, and updates `role` and `organization` if provided. There is no cooldown after a decline.
  - Anything else, a `pending` invite that has not expired or an `accepted` invite whose member is still in the committee, returns `409 Conflict`.
- After the invite record is persisted (create or reinstate), the service dispatches a best-effort send-invite request to the invite service (`lfx.invite-service.send_invite`, `dispatchInviteEmail` in `cmd/committee-api/service/committee_service.go`) so the invitee receives an email. The request uses the invite-service permission vocabulary with `role: "Member"` (the committee role on the invite record is applied after acceptance). Dispatch is best-effort: `inviteSender.SendInvite` failures are logged (`failed to dispatch committee invite email` with `error`, `committee_uid`, `invite_uid`) and do not fail the API call. There is no automatic retry of a failed send, and committee-service exposes no dedicated "resend" endpoint. Recovery is via the invite lifecycle: revoke the invite and re-invite the same email (`POST /committees/{uid}/invites`), which reinstates the record and re-triggers `dispatchInviteEmail`.

  The request includes six `CustomClaims` (JWT `map[string]string`) so the BFF ([lfx-self-serve](https://github.com/linuxfoundation/lfx-self-serve)) can accept the invite on LFID registration without a secondary email-indexed fetch:

  | Claim key | Value | Notes |
  | --- | --- | --- |
  | `committee_invite_uid` | `invite.UID` | UID of this specific committee invite record; lets the BFF resolve the exact invite without an email query |
  | `organization_required` | `"true"` / `"false"` | String-formatted bool (Go `map[string]string` constraint); derived from `invite.OrganizationRequired` |
  | `committee_name` | `invite.CommitteeName` | Used by the BFF as the org-collection dialog header |
  | `organization_name` | `invite.Organization.Name` | Empty string when `Organization` is nil |
  | `organization_id` | `invite.Organization.ID` | Salesforce SFID; empty string when `Organization` is nil |
  | `organization_website` | `invite.Organization.Website` | Empty string when `Organization` is nil |

  All variable-length claims (`committee_name`, `organization_name`, `organization_id`, `organization_website`) are validated against the invite-service's 1024-byte per-claim limit before dispatch. Values that would exceed the limit are omitted (sent as empty string) and a warning is logged — relaying a truncated value is worse than omitting it, because the consumer treats non-empty claims as authoritative. **Note:** these custom claims are only present on invites dispatched via the API (`POST /committees/{uid}/invites`); the NATS-triggered `sendMemberInvite` path does not include them.

**Accepting an invite** (`POST .../accept`):

- Only the invitee can accept their own invite. The caller's email is resolved via the two-phase identity resolution described in [Identity Resolution](#identity-resolution): auth-service primary email (primary path) or the Heimdall JWT `email` claim (fallback for new accounts not yet propagated).
- Optional body field `organization`: when the accept payload includes an `organization` object at all, its `id`/`name`/`website` fields are used as-is for the new member (no merging with the invite's stored organization, even if the payload's fields are empty or whitespace-only). The invite's own stored organization is only used as a fallback when the payload omits `organization` entirely. On a committee with `enable_voting` or `business_email_required`, a payload that supplies an `organization` object whose fields are all empty or whitespace-only is rejected with `400 Bad Request` rather than falling back to the invite's own organization or the individual sentinel — see the sentinel/supplied-vs-omitted distinction described under [Open Mode](#open-mode).
- Allowed from: `pending`, `declined`.
- Blocked from: `revoked` (invite was withdrawn) — returns `409 Conflict`.
- **Blocked when expired:** a `pending`/`declined` invite whose stored non-zero `expires_at` has passed is rejected with `409 Conflict` ("invite has expired"), keeping in-app acceptance consistent with the email link, whose token shares the same TTL and is already dead. `expires_at` is `created_at + 30 days` for a fresh invite, but a reinstated invite gets a fresh `now + 30 days` window (its original `created_at` is preserved), so the check reads the stored value rather than deriving it. Legacy records with a zero `expires_at` are never treated as expired. The check runs after the `accepted`-status short-circuit, so an already-accepted invite still returns its member idempotently regardless of expiry.
- **Idempotent for `accepted` status:** if the invite is already `accepted` (e.g. when the caller retries a prior successful HTTP acceptance), the endpoint looks up the existing committee member by email and returns it as a success (`200 OK`). If no matching member record is found despite the accepted status (data inconsistency), returns `409 Conflict`.
- On success (from `pending`/`declined`): creates a committee member and marks the invite `accepted`. Member creation runs first — if it fails, the invite stays unchanged so the invitee can safely retry.
- Returns the created or existing committee member.

**Declining an invite** (`POST .../decline`):

- Only the invitee can decline.
- Allowed from: `pending` only.
- A declined invite can later be accepted or revoked.

**Revoking an invite** (`DELETE /committees/{uid}/invites/{invite_uid}`):

- Admin action.
- Allowed from: `pending`, `declined`.
- Blocked from: `accepted` (member already exists), `revoked` (already revoked).
- A revoked invite can be reinstated by issuing a new `POST /committees/{uid}/invites` for the same email.

---

## Application Flow

### Statuses

```
pending   ──approve──▶  approved
pending   ──reject──▶   rejected
pending   ──withdraw──▶ withdrawn
rejected  ──reapply──▶  pending  (reinstates existing record)
withdrawn ──reapply──▶  pending  (reinstates existing record)
```

### Endpoints

| Method | Path | Actor | Description |
| -------- | ------ | ------- | ------------- |
| `POST` | `/committees/{uid}/applications` | Applicant | Submit an application (or reinstate a rejected or withdrawn one) |
| `GET` | `/committees/{uid}/applications/{application_uid}` | Admin / Applicant | Retrieve an application |
| `POST` | `/committees/{uid}/applications/{application_uid}/approve` | Reviewer | Approve a pending application |
| `POST` | `/committees/{uid}/applications/{application_uid}/reject` | Reviewer | Reject a pending application |
| `POST` | `/committees/{uid}/applications/{application_uid}/withdraw` | Applicant | Withdraw their own pending application |

### Rules

**Submitting an application** (`POST /committees/{uid}/applications`):

- Only available when `join_mode: application`.
- The applicant's identity is resolved via the two-phase strategy described in [Identity Resolution](#identity-resolution) (auth-service primary path with JWT email claim fallback).
- Creates a new application with `status: pending`.
- Optional body field `organization` (`id`, `name`, `website`) stores the applicant's confirmed organization on the application record when provided. This is the organization the applicant selected in the join dialog.
- If an application for the same email already exists in this committee:
  - `status: rejected` or `status: withdrawn` — the existing application is reinstated to `pending` (no new record created); `reviewer_notes` are cleared, `message` is updated if provided, and `organization` is **replaced** with the new payload value if one is supplied.
  - Any other status (`pending`, `approved`) — returns `409 Conflict`.

**Approving an application** (`POST .../approve`):

- Only allowed when `status: pending`.
- On success: creates a committee member and marks the application `approved`. Member creation runs first — if it fails, the application stays `pending` so the reviewer can safely retry. If the status write then fails, approve re-reads the application and either keeps or deletes the member just created; the rules are under Withdrawing an application below.
- The stored `organization` from the application record is seeded onto the new committee member record. This preserves the organization the applicant confirmed at submission time and takes precedence over profile-metadata enrichment (which only fills `name`, not `id`/`website`). When no organization was stored on the application, the member's organization is populated only by the normal `enrichMemberOrganization` fallback (profile metadata, `name` only; a profile organization that means "no organization", such as `Individual - No Account`, is ignored, because it is not an explicit choice for this committee).
- The application's `organization_supplied` state (set at submission time from whether the payload included an `organization` object at all, independent of what the stored `organization` later resolves to) carries onto the member. On a committee with `enable_voting` or `business_email_required`: an application that never supplied an organization is approved with the sentinel organization name `Individual - No Account` (subject to the same profile-name-only partial-data check described under [Open Mode](#open-mode)); an application whose organization was supplied but is unusable by approval time (for example, cleared by member-create-time organization sanitization) is rejected with `400 Bad Request` instead of silently falling back to the sentinel.
- Returns the created committee member.

**Rejecting an application** (`POST .../reject`):

- Only allowed when `status: pending`.
- Optionally accepts `reviewer_notes`.
- A rejected application can be resubmitted by the applicant (see above).

**Withdrawing an application** (`POST .../withdraw`):

- Only the applicant can withdraw. The caller's email is resolved via [Identity Resolution](#identity-resolution) and compared to `applicant_email` without regard to case; a mismatch returns `403 Forbidden`.
- Only allowed when `status: pending`; any other status returns `409 Conflict`.
- Marks the application `withdrawn` and keeps the record, so the applicant can still view it and can resubmit later (see above).
- Publishes the indexer update and the `update_access` message like reject. No domain event is published, so no email is sent.
- If a withdraw lands while a reviewer's approve is creating the member, the approve's status write fails its revision check. The approve then re-reads the application. It deletes the member it created (no removal email) when the re-read shows `withdrawn` or `rejected`, or shows `pending` and the write was refused on its revision (for example, withdrawn and resubmitted). It keeps the member when the re-read shows `approved` (the write landed despite the error) or shows `pending` after any other write error, since a timed-out write may still land. It returns `409 Conflict` when the application was withdrawn or rejected, and the original error otherwise. If the delete fails, it returns `500` and logs at error level, and the member must be removed by hand. If the re-read itself fails, the outcome is unknown, so the member is kept, the original error is returned and an error-level log names the member for manual reconciliation. The re-read and delete run on a context detached from the request, bounded to 10 seconds.

**Email notifications (opt-in via `notify` request field, default `false`):**

- **Submitted / reinstated** — when `SubmitApplication` is called with `notify: true` and the call succeeds (both fresh-create and rejected/withdrawn→pending reinstatement paths), a `lfx.committee-api.committee_application.submitted` event is published. The notification handler fans out an email to all committee writers who have an LFID and a known email address. If the committee has no eligible writers, it falls back to the project-level writers (settings keyed by `committee.ProjectUID`). Fan-out uses `errgroup` with a concurrency limit of 5; individual send failures are logged but do not fail the API call. The email includes the project name alongside the committee name, and links to the committee page (`buildCommitteeURL`, `/project/groups/{uid}`) — not an applications-specific deep link.
- **Approved** — when `ApproveApplication` is called with `notify: true` and succeeds, a `lfx.committee-api.committee_application.updated` event is published. The notification handler sends a single accepted email to the applicant's email address. The generic member-added role notification is suppressed for LFID applicants when `notify: true` (the application-accepted email covers the same intent); email-only applicants still receive the invite-service invite.
- **Rejected** — when `RejectApplication` is called with `notify: true` and succeeds, the same updated event is published. The handler sends a single rejected email to the applicant, including `reviewer_notes` if set.
- Writers without an LFID (no `Username`) or without a known email address are skipped — both are required for a direct email.
- All sends are best-effort: failures are logged with `"committee_uid"` and (for submitted) `"username"` (redacted) and never propagate to callers.

---

## Open Mode

When `join_mode: open`, any authenticated user can join without an invite or approval.

**How it works:**

- User calls `POST /committees/{uid}/join`.
- Optional body field `organization` (`id`, `name`, `website`) stores the caller's confirmed organization on the new member record when provided. This is the organization the user entered in the join dialog. Committees with `enable_voting` or `business_email_required` reject the join with `400 Bad Request` when the supplied organization is unusable — present but without an `id`, a `name`+`website` pair, or an explicit "no organization": the name or id of a v1 placeholder account, as defined in [Data Issues](indexer-contract.md#data-issues); whitespace-only values count as missing — the same gate applied to invites and applications.
- A caller who omits the `organization` field entirely (no object in the body at all) is a true individual, not an incomplete submission: on a gated committee, the member is created with the sentinel organization name `Individual - No Account` *when the caller's profile also has no organization name* — see the next bullet for what happens when it does. A caller who *does* supply an `organization` object whose fields are empty or whitespace-only is still rejected — the service distinguishes "never supplied" from "supplied but empty" by what the raw request body contained, not by the post-trim field values, so an organization field can't be used to bypass the gate by sending blank strings. This same distinction applies to `POST /committees/{uid}/invites/{inviteUid}/accept` (see Invite Mode below).
- When the body is omitted or carries no organization, `enrichMemberOrganization` sets only `name` from profile metadata. Non-gated committees join successfully as before. On gated committees, the member gets the sentinel `Individual - No Account` only when the profile has no organization name; a profile organization that itself means "no organization", such as `Individual - No Account`, is ignored and counts as none. A profile name without a website is partial data, so a gated join with that name returns `400 Bad Request`.
- A committee member is created immediately with `status: Active`.

---

## Identity Resolution

Endpoints that act on behalf of the caller (accept/decline invite, submit application, join, leave) need the caller's **email address** to match records or create members. The JWT issued by Heimdall contains the user's `principal` (LFX username) and, for standard user logins, an `email` claim populated by Authelia's `oidc_contextualizer` from the OIDC userinfo endpoint. The service resolves the caller's email using the following two-phase strategy:

1. **Primary path — auth-service lookup:** The `principal` is mapped to an Auth0 sub (`auth0|{userID}`) and the service issues a NATS request/reply call to the auth-service:
   - **Subject:** `lfx.auth-service.user_emails.read`
   - **Request payload:** JSON `{"user":{"auth_token":"auth0|{userID}"}}` where `{userID}` is derived from the caller's LFX username via `pkg/auth.MapUsernameToAuthSub` (safe usernames are used directly; unsafe/legacy usernames are SHA-512 hashed and base58-encoded to ~88 characters). See `UserEmailsNATSRequest` in `internal/infrastructure/nats/models.go`.
   - **Response:** JSON with `{ "success": true, "data": { "primary_email": "...", "alternate_emails": [...] } }`

2. **Fallback — JWT email claim (new-user propagation race):** For brand-new LFID accounts, Auth0 may not have propagated the user to auth-service by the time the first authenticated request arrives. When auth-service returns `user not found` AND the Heimdall JWT carries a non-empty `email` claim, the service uses that JWT email claim as the caller's identity instead of returning 404. The verification guarantee is enforced at the Heimdall pipeline level: the `oidc_contextualizer` fetches the OIDC userinfo and Heimdall fails the request if `email_verified` is not `true`, so an unverified address can never reach the service. `ParsePrincipal` returns the email claim directly — no per-service gate is needed. M2M tokens and anonymous tokens produce no contextualizer output and therefore carry no `email` claim, so they do not benefit from this fallback. **Deployment note:** this fallback requires the lfx-platform Helm chart change (Heimdall `fail` on unverified email) and the `use_oidc_contextualizer: true` ArgoCD flag to be deployed first.

The service uses `primary_email` from the auth-service response (primary path) or the JWT `email` claim (fallback). Lookup failures map to HTTP status as follows: validation errors (missing principal, or no primary email in the response) → `400 Bad Request`; auth-service user not found AND no JWT email fallback available → `404 Not Found`; auth-service or NATS unavailable (transport failure) → `503 Service Unavailable`.

---

## Idempotency Notes

Both the invite and application flows are designed so transient failures during the terminal step do not leave records in an unrecoverable state:

- **Member creation happens before the invite/application is marked terminal.** If member creation succeeds but the status update fails, the invite/application remains in its pre-terminal state and the caller can safely retry. Duplicate member creation is handled by the member uniqueness check.
- **Revoked, declined and expired invites, accepted invites whose member is gone, and rejected or withdrawn applications are reinstateable**, so admin workflows that re-invite someone, or reviewer workflows that reject-then-reconsider, do not require manual record cleanup or a revoke first.

---

## LFID Invite Flow (Email-only Users)

This is separate from the **committee invite API** above. It covers users who appear on committee resources **without an LFID** (`username` empty): Writers and Auditors in settings, and Members on the roster.

Pending invite state is owned by the **invite service** (and committee invite endpoints for API-managed invites), not embedded on committee resource rows.

### Overview

| Context | Trigger | No LFID (`username` empty) | Has LFID |
| --- | --- | --- | --- |
| Settings Writers / Auditors | `committee_settings.updated` diff | Send invite via invite service (`Manage` / `View` role) | Direct role-notification email |
| Committee Members | `committee_member.created` | Send invite via invite service (`Member` role) | Direct member notification email |

| User state | `username` field | Action |
| --- | --- | --- |
| Has LFID | non-empty | Send a direct role-notification email via the email service |
| No LFID | empty | Send an invite request to the invite service |

The invite service delivers the invite email. When the user completes LFID signup and accepts, the invite service publishes an enriched acceptance event that committee-service consumes. The committee service does not persist any invite metadata on committee resource rows for settings invites — it only logs the invite UID returned by the invite service.

### Sending an Invite

**Settings (Writers / Auditors):** `HandleCommitteeSettingsUpdated` on `lfx.committee-api.committee_settings.updated` when the diff adds or changes email-only users.

**Members:** `HandleCommitteeMemberCreated` on `lfx.committee-api.committee_member.created` when the new member has no `username`.

**Request payload** (`inviteapi.SendInviteRequest`, structured fields):

| Field | Value |
| --- | --- |
| `recipient.email` | User's email address |
| `recipient.name` | User's display name (FirstName + LastName); empty string when no real name is available, which causes the invite-service to render "Hi," with no recipient name |
| `inviter.name` | Actor's display name resolved via auth-service; empty string when the acting user is unknown or the lookup fails, which causes the invite-service to use its `HasInviter=false` branch: "You've been invited to join …" |
| `resource.uid` | Committee UID |
| `resource.name` | The project name followed by the committee name without a trailing "Group" or "Committee", for example "Example Project Formation" for a committee named "Formation Group". The invite service prints `resource.type` after it. The project is not repeated when the committee name already contains it (punctuation counts as a word boundary), and a trailing "Committee" that is part of the project name is kept. The project name comes from the project service, falling back to the name stored on the committee; it is left out when neither is known |
| `resource.type` | `"group"` (other services filter accept events on it). For a committee whose whole name is "Group" or "Committee" with no known project, `resource.name` is `"new"`, to avoid "Group group" |
| `role` | `"Manage"` (Writer) or `"View"` (Auditor); for a user with multiple new roles, the highest-privilege role wins (`mapRoleToInviteRole(highestRole(...))`) |
| `return_url` | Deep link to the committee page |
| `recipient_has_account` | `true` when the recipient's email resolves to an existing LFX account via the auth service; `false` on any lookup error or when no account is found. Selects "Accept invitation" (existing account) vs "Accept invitation & create account" (new user) template in the invite service. Best-effort: a lookup failure falls back to `false` (new-user template). Set on all three dispatch paths: member roster, settings writers/auditors, and the invite API. For member-roster invites, a "no account" result already confirmed during the member addition is reused: the `committee_member.created` event carries `recipient_account_absent: true` and no lookup is repeated. A lookup that failed during the addition never sets that flag, so the account is still looked up here. Empty or whitespace-only auth-service replies are unresolved failures, not confirmed account absence; they retain this retry path. |

A re-invite is skipped when the user's effective access is unchanged (e.g. gaining Auditor on top of Writer).

**NATS subject:** `lfx.invite-service.send_invite` (`inviteapi.SendInviteSubject`, request/reply).

**On success**, the invite service returns an invite UID, which the committee service logs. The committee service does **not** write invite metadata onto committee resource rows and does **not** write a secondary KV mapping — the invite service owns the invite record, and acceptance is reconciled by email (below). The whole send is best-effort: a failure is logged inside `sendMemberInvite` / the settings invite path and does not block further processing.

### Invite Acceptance

**Triggered by:** a `lfx.invite-service.invite_accepted` event (`inviteapi.InviteServiceAcceptedSubject`) published by the **invite service** after it processes the self-serve acceptance and updates its own KV record. (Self-serve publishes the raw `lfx.invite.accepted` event to the invite service; the committee service consumes only the enriched re-publish.)

**NATS subscription:** registered in `cmd/committee-api/service/committee_handler.go` and `providers.go` under `inviteapi.InviteServiceAcceptedSubject`.

**Message payload** (`inviteapi.InviteServiceAcceptedEvent` — embeds the full `Invite` record):

```json
{
  "uid": "<invite UID>",
  "accepted_by": "<new LFID username>",
  "role": "Member",
  "recipient": {
    "email": "user@example.com"
  }
}
```

The handler requires `uid` (invite UID), `accepted_by` (new LFID username), and `recipient.email`; events missing any of these are discarded. `role` is informational; enrichment does not branch on it.

**Handler:** `(*messageHandlerOrchestrator).HandleInviteAccepted`

**Processing steps:**

1. Validate the event (`uid`, `accepted_by`, `recipient.email`); discard if any are missing.
2. Normalize `recipient.email` (lowercase, trimmed).
3. **(Upfront FGA phase)** Fetch all `CommitteeInvite` records for the normalized email (`fetchInvitesByEmail` via `ListAllInvites`). For each committee that has a matching invite, publish an FGA `invitee` tuple for every invite record (`publishInviteeFGAForCommittee`). This runs before the enrichment scan so the invite is immediately visible in the self-serve UI and the user can call `AcceptInvite` without waiting for the full scan to complete. See [LFXV2-2238](https://linuxfoundation.atlassian.net/browse/LFXV2-2238) for the planned email-index that will replace the `ListAllInvites` full-bucket scan.
4. List **all** committee UIDs (`ListAllUIDs`; a full scan — see [LFXV2-2238](https://linuxfoundation.atlassian.net/browse/LFXV2-2238)).
5. Enrich up to **10 committees concurrently** (bounded errgroup). For each committee, `enrichInvitedUserInCommittee` reconciles every email-only record matching that email. The invite `role` is **ignored** — acceptance always reconciles all resource data for the recipient email:
   - **Settings:** all email-only Writers and Auditors (`username == ""`) — set `username` from `accepted_by` via `UpdateSettings`, retrying up to 3 times on revision conflicts. `UpdateSettings` fires FGA and indexer messages and publishes `committee_settings.updated`.
   - **Members:** email-only roster rows — set `username` from `accepted_by` via `UpdateMember` (revision-conflict retries), same as Writers/Auditors. No auth email lookup on this path.

Because NATS event handlers have no inbound JWT, a service-identity bearer (`Bearer lfx-v2-committee-service`) is injected into the write context so the downstream FGA/indexer calls carry a recognized token.

Invite metadata is **not** read or written on committee resource rows during enrichment (the `CommitteeUser` struct no longer carries an invite field, and the legacy `KVLookupSettingsInvitePrefix` constant is unused — kept only for backward reference).

A subsequent `committee_settings.updated` event (re-fired by `UpdateSettings`) skips duplicate notification emails for users promoted from email-only entries, detected by `wasInvitedInOldSettings`.

### Member vs. Settings Invite

This LFID invite flow reconciles both **settings roles** (Writers / Auditors) and **roster Members** for the accepted email. It is distinct from the **committee invite API** (above), which manages `CommitteeInvite` records and creates a `CommitteeMember` immediately on accept. Members added via `committee_member.created` who lack an LFID also receive an invite-service invite (`sendMemberInvite` in `internal/service/message_handler.go`); `HandleInviteAccepted` promotes those email-only `CommitteeMember` rows in the same scan as settings entries.

### Local testing with NATS CLI

Use this to exercise `HandleInviteAccepted` without the UI or invite-service acceptance path.

**Prerequisites**

- `committee-api` running locally (see [cmd/committee-api/README.md](../cmd/committee-api/README.md)).
- `NATS_URL` points at the same NATS instance as the running service.
- Test data exists for an email you control: at least one **email-only** Writer, Auditor, or Member (`username` empty) on some committee. Use that same email in the event payload.

**1. Publish invite accepted**

Member enrichment uses `accepted_by` from the event directly (no auth email lookup), same as Writers and Auditors.

```bash
export NATS_URL="${NATS_URL:-nats://localhost:4222}"
export TEST_EMAIL="you+invite-test@example.com"
export TEST_USERNAME="your-lfid-username"

nats pub --server "$NATS_URL" lfx.invite-service.invite_accepted \
  "{\"uid\":\"local-test-invite-001\",\"accepted_by\":\"$TEST_USERNAME\",\"role\":\"Member\",\"recipient\":{\"email\":\"$TEST_EMAIL\"}}"
```

**2. Verify**

- **Settings (Writers / Auditors):** `GET /committees/{uid}/settings?v=1` — matching entries should have `username` set.
- **Members:** `GET /committees/{uid}/members/{member_uid}?v=1` or NATS KV:

```bash
nats kv get --server "$NATS_URL" committee-members <member_uid>
```

- **Logs:** look for `invite accepted — enriched email-only` on the `lfx.invite-service.invite_accepted` subscription.

**Unit tests:** `go test ./internal/service/ -run TestHandleInviteAccepted` covers the handler without NATS.

### Committee Invite API vs LFID Invite Flow

| Mechanism | Records | Acceptance path |
| --- | --- | --- |
| Committee invite API (`POST /committees/{uid}/invites`) | `CommitteeInvite` + member on accept | HTTP accept endpoint creates member immediately |
| LFID invite flow (this section) | Email-only Writers, Auditors, Members | `lfx.invite-service.invite_accepted` enriches matching rows with `username` |

Both can apply to the same person over time; enrichment matches by **email**, not invite UID on resource rows.

## Notification Suppression (skip_notification)

Both the member-create and member-delete endpoints accept an `X-Skip-Notification` header (`skip_notification` in the Goa payload) that suppresses outbound emails for that specific request. This is the mechanism used by V1/PCC-origin callers (e.g. `lfx-v1-sync-helper`) to prevent notification emails from firing on sync-driven writes.

### Member created (`POST /committees/{uid}/members`)

When `X-Skip-Notification: true` is set:

- `CommitteeMemberCreatedEventData.SkipNotification` is set to `true` in the `committee_member.created` NATS event payload.
- `HandleCommitteeMemberCreated` short-circuits before sending either the direct notification email or the invite-service invite.

### Bulk member create (`POST /committees/{uid}/members/bulk`)

Each added row runs the same create path as a single member create:

- The winning completion of an added row attempts its own `committee_member.created` publication, so each added member follows the normal notification/invite path. Publication remains best-effort, not a delivery guarantee.
- `X-Skip-Notification: true` applies to every row of the request.
- Skipped rows (`already_member`, `duplicate_in_request`) and failed rows publish no event, so nobody is notified for them.
- As with a single create, a direct bulk add does not change pending `CommitteeInvite` records.
- A pending row's retry uses its original member inputs, notification opt-out and creator, not replacement intent from the retry. Server-derived committee/project metadata is refreshed under the commit revision guard. A preparation-retirement failure does not suppress the confirmed winner's first publication attempt; completed retries publish no second create event.
- Legacy incomplete members lack retained notification intent; completing their indexes suppresses a new notification. An uncertain reservation is retryable, never enough for terminal `already_member`.
- Durable storage completion is not durable notification delivery: a crash before the elected best-effort publish can lose it. Recovery does not replay create notifications. See [recoverable storage](nats-storage.md#recoverable-bulk-member-creation).

### Member deleted (`DELETE /committees/{uid}/members/{member_uid}`)

When `X-Skip-Notification: true` is set:

- `CommitteeMemberDeletedEventData.SkipNotification` is set to `true` in the `committee_member.deleted` NATS event payload.
- `HandleCommitteeMemberDeleted` short-circuits before sending the removal notification email.

### NATS event payload shapes

`committee_member.created` data is a `CommitteeMemberCreatedEventData` (JSON-flattened `CommitteeMember` plus `"skip_notification": true|false`, `"created_by": "<principal>"` (omitempty) carrying the acting user's principal for inviter-name resolution, and `"recipient_account_absent": true` (omitempty) when the addition confirmed that no account owns the member's email).

`committee_member.deleted` data is a `CommitteeMemberDeletedEventData` (same shape: JSON-flattened `CommitteeMember` plus `"skip_notification": true|false`). Consumers that previously decoded a bare `CommitteeMember` from deleted events continue to work because the struct embeds `*CommitteeMember` and the extra field is `omitempty`.

### Scope

`skip_notification` only gates the **notification email** for the affected member. It does not suppress:

- Indexer messages (`lfx.index.*`) — those are always published.
- FGA access-control messages — those are always published.
- Settings-change emails (`HandleCommitteeSettingsUpdated`) — those are not gated by this flag.

Bulk pending-state identity cleanup is separate from invitation state: user deletion
and known user-email change events abort matching uncommitted operations without
sending member-created/deleted notifications. Pending resumes perform current identity
validation even with `X-Skip-Enrichment`. Already-visible legacy memberships remain
visible while missing indexes are repaired and never replay create notifications.
