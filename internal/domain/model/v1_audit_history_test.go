// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package model_test

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/linuxfoundation/lfx-v2-committee-service/internal/domain/model"
)

func TestV1AuditFields(t *testing.T) {
	stripped := func(field string) []model.V1AuditURLAdjustment {
		return []model.V1AuditURLAdjustment{{Field: field, Action: model.V1AuditURLStripped}}
	}
	omitted := func(field string) []model.V1AuditURLAdjustment {
		return []model.V1AuditURLAdjustment{{Field: field, Action: model.V1AuditURLOmitted}}
	}
	for _, tc := range []struct {
		name, raw string
		// want is the expected fields object; empty means the source is kept as is.
		want        string
		adjustments []model.V1AuditURLAdjustment
		invalid     bool
	}{
		{name: "false", raw: `{"public_enabled":false}`},
		{name: "null", raw: `{"public_enabled":null}`},
		{name: "empty string", raw: `{"public_name":""}`},
		{name: "unknown excluded", raw: `{"chat_webhook_url":"private-marker"}`, want: `{}`},
		{name: "wrong boolean", raw: `{"public_enabled":"false"}`, invalid: true},
		{name: "wrong string", raw: `{"public_name":1}`, invalid: true},
		{name: "URL query", raw: `{"chat_channel":"https://example.com/chat?secret=private-marker"}`,
			want: `{"chat_channel":"https://example.com/chat"}`, adjustments: stripped("chat_channel")},
		{name: "bare URL query", raw: `{"committee_website__c":"example.com?secret=private-marker"}`,
			want: `{"committee_website__c":"example.com"}`, adjustments: stripped("committee_website__c")},
		{name: "URL fragment", raw: `{"chat_channel":"https://example.com/#private-marker"}`,
			want: `{"chat_channel":"https://example.com/"}`, adjustments: stripped("chat_channel")},
		{name: "URL query and fragment", raw: `{"committee_website__c":"https://example.com/committee?a=private-marker#private-marker"}`,
			want: `{"committee_website__c":"https://example.com/committee"}`, adjustments: stripped("committee_website__c")},
		{name: "URL fragment holding a query", raw: `{"committee_website__c":"https://example.com/committee#a?b=private-marker"}`,
			want: `{"committee_website__c":"https://example.com/committee"}`, adjustments: stripped("committee_website__c")},
		{name: "URL empty query", raw: `{"committee_website__c":"https://example.com/?"}`,
			want: `{"committee_website__c":"https://example.com/"}`, adjustments: stripped("committee_website__c")},
		{name: "other fields kept beside an adjusted URL", raw: `{"public_name":"Committee example","committee_website__c":"https://example.com/?a=private-marker"}`,
			want: `{"public_name":"Committee example","committee_website__c":"https://example.com/"}`, adjustments: stripped("committee_website__c")},
		{name: "fragment route", raw: `{"chat_channel":"https://matrix.example.com/#/#private-marker:example.com"}`,
			want: `{}`, adjustments: omitted("chat_channel")},
		{name: "hashbang route", raw: `{"committee_website__c":"https://example.com/#!/private-marker"}`,
			want: `{}`, adjustments: omitted("committee_website__c")},
		{name: "URL credentials", raw: `{"committee_website__c":"https://first-last:` + `private-marker@example.com"}`,
			want: `{}`, adjustments: omitted("committee_website__c")},
		{name: "URL credentials with query", raw: `{"committee_website__c":"https://first-last:` + `private-marker@example.com/?a=b"}`,
			want: `{}`, adjustments: omitted("committee_website__c")},
		{name: "URL credentials split by query", raw: `{"committee_website__c":"https://first-last:private?marker@example.com"}`,
			want: `{}`, adjustments: omitted("committee_website__c")},
		{name: "URL numeric credentials split by fragment", raw: `{"committee_website__c":"https://first-last:1234#private-marker@example.com"}`,
			want: `{}`, adjustments: omitted("committee_website__c")},
		{name: "URL username split by query", raw: `{"committee_website__c":"https://private-marker?@example.com/org"}`,
			want: `{}`, adjustments: omitted("committee_website__c")},
		{name: "bare URL credentials", raw: `{"committee_website__c":"private-marker@example.com/committee"}`,
			want: `{}`, adjustments: omitted("committee_website__c")},
		{name: "bare URL credentials with query", raw: `{"chat_channel":"private-marker@example.com?a=b"}`,
			want: `{}`, adjustments: omitted("chat_channel")},
		{name: "query before a fragment route", raw: `{"committee_website__c":"https://example.com/?a=private-marker#/route"}`,
			want: `{}`, adjustments: omitted("committee_website__c")},
		{name: "opaque URL credentials", raw: `{"committee_website__c":"https:first-last:` + `private-marker@example.com"}`,
			want: `{}`, adjustments: omitted("committee_website__c")},
		{name: "unsupported scheme", raw: `{"committee_website__c":"ftp://example.com/private-marker"}`,
			want: `{}`, adjustments: omitted("committee_website__c")},
		// Webhook hosts are split so secret scanners do not treat fixtures as secrets.
		{name: "Slack webhook", raw: `{"chat_channel":"https://hooks.slack` + `.com/services/private-marker"}`,
			want: `{}`, adjustments: omitted("chat_channel")},
		{name: "Slack webhook with query", raw: `{"chat_channel":"https://hooks.slack` + `.com/services/private-marker?a=b"}`,
			want: `{}`, adjustments: omitted("chat_channel")},
		{name: "bare Slack webhook", raw: `{"chat_channel":"Hooks.Slack` + `.com./services/private-marker"}`,
			want: `{}`, adjustments: omitted("chat_channel")},
		{name: "Discord webhook", raw: `{"chat_channel":"https://discord` + `.com/api/webhooks/private-marker"}`,
			want: `{}`, adjustments: omitted("chat_channel")},
		{name: "Teams webhook", raw: `{"chat_channel":"https://example.webhook.office` + `.com/private-marker"}`,
			want: `{}`, adjustments: omitted("chat_channel")},
		{name: "legacy Outlook webhook", raw: `{"chat_channel":"https://outlook.office` + `.com/webhook/private-marker/IncomingWebhook/private-marker/private-marker"}`,
			want: `{}`, adjustments: omitted("chat_channel")},
		{name: "legacy Office 365 webhook", raw: `{"committee_website__c":"https://Outlook.Office365` + `.com/webhookb2/private-marker"}`,
			want: `{}`, adjustments: omitted("committee_website__c")},
		{name: "Outlook link", raw: `{"committee_website__c":"https://outlook.office.com/calendar/view"}`},
		{name: "self-hosted hooks path", raw: `{"chat_channel":"https://chat.example.com/hooks/private-marker"}`,
			want: `{}`, adjustments: omitted("chat_channel")},
		{name: "self-hosted hooks path with token", raw: `{"chat_channel":"https://chat.example.com/Hooks/private-marker/private-marker"}`,
			want: `{}`, adjustments: omitted("chat_channel")},
		{name: "bare webhooks path", raw: `{"committee_website__c":"example.com/api/v10/webhooks/private-marker"}`,
			want: `{}`, adjustments: omitted("committee_website__c")},
		{name: "hooks only as a word", raw: `{"committee_website__c":"https://example.com/git-hooks-guide"}`},
		{name: "plain channel name", raw: `{"chat_channel":"#general"}`},
		{name: "channel name with query", raw: `{"chat_channel":"#general?secret=private-marker"}`,
			want: `{"chat_channel":"#general"}`, adjustments: stripped("chat_channel")},
		{name: "channel name outside chat_channel", raw: `{"committee_website__c":"#private-marker"}`,
			want: `{}`, adjustments: omitted("committee_website__c")},
		{name: "chat link", raw: `{"chat_channel":"https://example.com/chat/general"}`},
		{name: "Discord channel link", raw: `{"chat_channel":"https://discord.com/channels/1/2"}`},
		{name: "bare website", raw: `{"committee_website__c":"example.com/committee"}`},
		{name: "all kinds", raw: `{"public_name":"Committee example","committee_website__c":"https://example.com/","enable_voting__c":true,"chat_channel":null}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var source map[string]json.RawMessage
			require.NoError(t, json.Unmarshal([]byte(tc.raw), &source))
			fields, adjustments, err := model.V1AuditFields(model.ResourceCommittee, source)
			if tc.invalid {
				require.Error(t, err)
				require.NotContains(t, err.Error(), "private-marker")
				return
			}
			require.NoError(t, err)
			want := tc.want
			if want == "" {
				want = tc.raw
			}
			got, err := json.Marshal(fields)
			require.NoError(t, err)
			require.JSONEq(t, want, string(got))
			require.NotContains(t, string(got), "private-marker")
			require.Equal(t, tc.adjustments, adjustments)
		})
	}
}

func TestValidateV1AuditSnapshot(t *testing.T) {
	for _, tc := range []struct {
		name   string
		modify func(*model.V1AuditSnapshot)
		valid  bool
	}{
		{"closed", func(*model.V1AuditSnapshot) {}, true},
		{"unknown field omitted", func(s *model.V1AuditSnapshot) { s.Fields = map[string]json.RawMessage{} }, true},
		{"null fields object", func(s *model.V1AuditSnapshot) { s.Fields = nil }, false},
		{"unregistered field", func(s *model.V1AuditSnapshot) { s.Fields["private_key"] = json.RawMessage(`"private-marker"`) }, false},
		{"invalid UUID", func(s *model.V1AuditSnapshot) { s.ProjectUID = "project-1" }, false},
		{"mismatched scope", func(s *model.V1AuditSnapshot) { s.CommitteeUID = s.ProjectUID }, false},
		{"safe URL", func(s *model.V1AuditSnapshot) {
			s.Fields["committee_website__c"] = json.RawMessage(`"https://example.com/committee"`)
		}, true},
		{"unsanitized URL", func(s *model.V1AuditSnapshot) {
			s.Fields["committee_website__c"] = json.RawMessage(`"https://example.com/?secret=private-marker"`)
		}, false},
		{"webhook URL", func(s *model.V1AuditSnapshot) {
			s.Fields["chat_channel"] = json.RawMessage(`"https://chat.example.com/hooks/private-marker"`)
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			snapshot := model.V1AuditSnapshot{
				UID: "00000000-0000-4000-8000-000000000001", CommitteeUID: "00000000-0000-4000-8000-000000000001",
				ProjectUID: "00000000-0000-4000-8000-000000000002", Fields: map[string]json.RawMessage{"public_enabled": json.RawMessage(`false`)},
			}
			tc.modify(&snapshot)
			err := model.ValidateV1AuditSnapshot(model.ResourceCommittee, snapshot)
			if tc.valid {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
				require.NotContains(t, err.Error(), "private-marker")
			}
		})
	}
}
