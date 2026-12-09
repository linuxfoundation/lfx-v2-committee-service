// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package model

import (
	"encoding/json"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"

	errs "github.com/linuxfoundation/lfx-v2-committee-service/pkg/errors"
)

// V1AuditSnapshot preserves only the historical fields actually present in a
// source image. An omitted field is unknown; JSON null, false and empty string
// remain distinct. Fields use legacy names deliberately, not guessed V2 values.
type V1AuditSnapshot struct {
	UID          string                     `json:"uid"`
	CommitteeUID string                     `json:"committee_uid"`
	ProjectUID   string                     `json:"project_uid"`
	Fields       map[string]json.RawMessage `json:"fields"`
}

// V1AuditPlanEvent is one planned historical event. Frozen holds the validated
// indexer version 2 historical_import message built from it (without transport
// headers); the private draft file stores that message, not this struct.
type V1AuditPlanEvent struct {
	EventID              string           `json:"event_id"`
	ResourceType         ResourceType     `json:"resource_type"`
	ResourceUID          string           `json:"resource_uid"`
	Action               MessageAction    `json:"action"`
	OccurredAt           time.Time        `json:"occurred_at"`
	ResourceRevision     uint64           `json:"resource_revision"`
	ActorRef             string           `json:"actor_ref"`
	HistoryCheckObject   string           `json:"history_check_object"`
	HistoryCheckRelation string           `json:"history_check_relation"`
	ScopeBefore          []string         `json:"scope_before,omitempty"`
	ScopeAfter           []string         `json:"scope_after,omitempty"`
	Schema               string           `json:"schema"`
	Before               *V1AuditSnapshot `json:"before,omitempty"`
	After                *V1AuditSnapshot `json:"after,omitempty"`
	Frozen               json.RawMessage  `json:"-"`
}

// V1AuditSchema names immutable, committee-owned historical snapshot shapes.
// These are separate from the complete native V2 resource schemas.
func V1AuditSchema(resource ResourceType) string {
	switch resource {
	case ResourceCommittee, ResourceCommitteeSettings, ResourceCommitteeMember:
		return string(resource) + ".legacy.v1"
	default:
		return ""
	}
}

// Values are field kinds, not defaults: b=boolean, s=string, u=credential-free
// URL/text (see v1AuditSafeURLText). Null is allowed for every captured source field. Never copy a raw
// database row, arbitrary profile or webhook into these closed field sets.
var v1AuditFields = map[ResourceType]map[string]byte{
	ResourceCommittee: {
		"mailing_list__c": 's', "public_name": 's', "type__c": 's',
		"description__c": 's', "committee_website__c": 'u', "mailing_list_email": 's',
		"chat_channel": 'u', "enable_voting__c": 'b', "sso_group_enabled": 'b',
		"sso_group_name": 's', "public_enabled": 'b', "join_mode": 's',
	},
	ResourceCommitteeSettings: {"business_email_required__c": 'b'},
	ResourceCommitteeMember: {
		"contact_name__c": 's', "contactemail__c": 's', "member_name": 's',
		"account__c": 's', "account_name": 's', "title": 's', "type__c": 's',
		"role__c": 's', "appointed_by__c": 's', "status__c": 's',
		"start_date__c": 's', "end_date__c": 's', "voting_status__c": 's',
		"votind_start_date__c": 's', "voting_end_date__c": 's',
	},
}

// V1AuditFieldTypes returns the closed field inventory of a historical snapshot
// schema as JSON value types ("string" or "boolean"), for publishing the matching
// indexer schema policy. It returns nil for an unsupported resource.
func V1AuditFieldTypes(resource ResourceType) map[string]string {
	allowed, ok := v1AuditFields[resource]
	if !ok {
		return nil
	}
	types := make(map[string]string, len(allowed))
	for key, kind := range allowed {
		if kind == 'b' {
			types[key] = "boolean"
		} else {
			types[key] = "string"
		}
	}
	return types
}

// V1AuditURLAdjustment names how a URL field was changed so that its source
// image could still be captured. It never carries the source value.
type V1AuditURLAdjustment struct {
	Field  string
	Action string
}

// URL adjustment actions reported by V1AuditFields.
const (
	// V1AuditURLStripped means a query and/or fragment was removed and the rest kept.
	V1AuditURLStripped = "query_or_fragment_stripped"
	// V1AuditURLOmitted means the field was left out (unknown), because no safe
	// part of it could be kept.
	V1AuditURLOmitted = "unsafe_url_omitted"
)

// V1AuditFields selects and canonicalizes the closed historical field inventory.
// Unlisted source fields are excluded, never forwarded to history. Strings are
// bounded but never truncated. A URL field with a query or fragment keeps only
// the part before it; a URL field that would still be unsafe is omitted, which
// marks it as not captured. Each such change is returned as an adjustment.
func V1AuditFields(resource ResourceType, source map[string]json.RawMessage) (map[string]json.RawMessage, []V1AuditURLAdjustment, error) {
	return v1AuditSelectFields(resource, source, true)
}

func v1AuditSelectFields(resource ResourceType, source map[string]json.RawMessage, sanitize bool) (map[string]json.RawMessage, []V1AuditURLAdjustment, error) {
	allowed, ok := v1AuditFields[resource]
	if !ok {
		return nil, nil, errs.NewValidation("unsupported historical resource schema")
	}
	fields := make(map[string]json.RawMessage)
	var adjustments []V1AuditURLAdjustment
	for key, kind := range allowed {
		raw, present := source[key]
		if !present {
			continue
		}
		var value any
		if json.Unmarshal(raw, &value) != nil {
			return nil, nil, errs.NewValidation("invalid historical snapshot value")
		}
		if value != nil {
			if kind == 'b' {
				if _, ok := value.(bool); !ok {
					return nil, nil, errs.NewValidation("historical snapshot requires boolean")
				}
			} else {
				text, ok := value.(string)
				if !ok || len(text) > 65536 {
					return nil, nil, errs.NewValidation("historical snapshot requires bounded string")
				}
				if kind == 'u' && !v1AuditSafeURLText(key, text) {
					if !sanitize {
						return nil, nil, errs.NewValidation("unsafe historical snapshot URL")
					}
					stripped, ok := v1AuditStripURLText(key, text)
					if !ok {
						adjustments = append(adjustments, V1AuditURLAdjustment{Field: key, Action: V1AuditURLOmitted})
						continue
					}
					adjustments = append(adjustments, V1AuditURLAdjustment{Field: key, Action: V1AuditURLStripped})
					value = stripped
				}
			}
		}
		canonical, _ := json.Marshal(value)
		fields[key] = canonical
	}
	return fields, adjustments, nil
}

// v1AuditStripURLText removes a query and/or fragment from an unsafe URL value
// and reports whether the remainder is non-empty and safe. The value is cut at
// its first '?' or '#', which is where url.Parse ends the path. A fragment that
// starts with '/' or '!' is a client-side route that carries the location (for
// example matrix.to links), so dropping it would leave a misleading value.
func v1AuditStripURLText(key, text string) (string, bool) {
	start := 0
	if key == "chat_channel" && strings.HasPrefix(text, "#") {
		// A plain channel name such as "#general" starts with '#'.
		start = 1
	}
	cut := strings.IndexAny(text[start:], "?#")
	if cut < 0 {
		return "", false
	}
	cut += start
	// A '#/' or '#!' fragment is a route even when a query precedes it, and an
	// '@' in the removed part means the cut may have split userinfo, leaving a
	// credential that url.Parse then reads as the host.
	if hash := strings.IndexByte(text[start:], '#'); hash >= 0 {
		if fragment := text[start+hash:]; strings.HasPrefix(fragment, "#/") || strings.HasPrefix(fragment, "#!") {
			return "", false
		}
	}
	if strings.Contains(text[cut:], "@") {
		return "", false
	}
	stripped := text[:cut]
	if stripped == "" || !v1AuditSafeURLText(key, stripped) {
		return "", false
	}
	return stripped, true
}

// Older chat_channel values can be plain channel names rather than URLs.
var v1AuditChannelName = regexp.MustCompile(`^#[^\s#?/@:]{1,256}$`)

// v1AuditSafeURLText rejects URL forms that can carry credentials: userinfo,
// queries, fragments, opaque http(s) values such as "https:user:pass@host",
// unsupported schemes and incoming-webhook URLs, whose secret is in the path.
func v1AuditSafeURLText(key, text string) bool {
	if key == "chat_channel" && v1AuditChannelName.MatchString(text) {
		return true
	}
	parsed, err := url.Parse(text)
	if err != nil || parsed.User != nil || parsed.RawQuery != "" || parsed.ForceQuery || parsed.Fragment != "" ||
		parsed.Opaque != "" || (parsed.Scheme != "" && parsed.Scheme != "http" && parsed.Scheme != "https") {
		return false
	}
	host, path := parsed.Hostname(), parsed.Path
	if parsed.Scheme == "" && parsed.Host == "" {
		// A bare "host/path" value parses entirely as a path.
		var rest string
		host, rest, _ = strings.Cut(parsed.Path, "/")
		path = "/" + rest
		// Without a scheme, userinfo such as "token@host" stays in the path.
		if strings.Contains(host, "@") {
			return false
		}
	}
	host, path = strings.TrimSuffix(strings.ToLower(host), "."), strings.ToLower(path)
	if host == "hooks.slack.com" || strings.HasSuffix(host, ".webhook.office.com") {
		return false
	}
	// Webhook tokens often sit in the path, including on self-hosted chat servers
	// (Mattermost, Rocket.Chat), Discord (/api/webhooks/) and legacy Office 365
	// connectors (outlook.office.com/webhook/ or /webhookb2/), so reject those
	// segments on any host.
	for _, segment := range strings.Split(path, "/") {
		switch segment {
		case "webhook", "webhooks", "webhookb2", "hooks":
			return false
		}
	}
	return true
}

// ValidateV1AuditSnapshot rejects unregistered fields, invalid mapped IDs and
// unsafe URL values: a frozen snapshot must already hold sanitized values.
// Passing is local schema validation, not indexer policy approval or admission.
func ValidateV1AuditSnapshot(resource ResourceType, snapshot V1AuditSnapshot) error {
	for _, id := range []string{snapshot.UID, snapshot.CommitteeUID, snapshot.ProjectUID} {
		parsed, err := uuid.Parse(id)
		if err != nil || parsed == uuid.Nil || parsed.String() != id {
			return errs.NewValidation("historical snapshot requires canonical mapped UUIDs")
		}
	}
	if resource != ResourceCommitteeMember && snapshot.UID != snapshot.CommitteeUID {
		return errs.NewValidation("historical committee/settings identity must match committee scope")
	}
	fields, _, err := v1AuditSelectFields(resource, snapshot.Fields, false)
	if err != nil {
		return err
	}
	if snapshot.Fields == nil || len(fields) != len(snapshot.Fields) {
		return errs.NewValidation("historical snapshot requires a closed fields object")
	}
	return nil
}
