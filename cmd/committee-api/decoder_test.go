// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	committeeservice "github.com/linuxfoundation/lfx-v2-committee-service/gen/committee_service"
	committeeservicesvr "github.com/linuxfoundation/lfx-v2-committee-service/gen/http/committee_service/server"
	goahttp "goa.design/goa/v3/http"
)

func TestRequestDecoder_CreateCommittee(t *testing.T) {
	const projectA = "7cad5a8d-19d0-41a4-81a6-043453daf9ee"
	const projectB = "a1b2c3d4-e5f6-4890-abcd-ef1234567890"
	fields := `,"name":"Example Committee","category":"Other"`
	canonical := `"project_uid":"` + projectA + `"`
	variant := `"PROJECT_UID":"` + projectB + `"`
	validBody := `{` + canonical + fields + `}`

	for _, tt := range []struct {
		name        string
		body        string
		contentType string
		status      int
	}{
		{"canonical key", validBody, "application/json", http.StatusCreated},
		{"formation group category", `{` + canonical + `,"name":"Example Committee","category":"Formation Group"}`, "application/json", http.StatusCreated},
		{"JSON with charset", validBody, "application/json; charset=utf-8", http.StatusCreated},
		{"default JSON", validBody, "", http.StatusCreated},
		{"trailing whitespace", validBody + " \n\t", "application/json", http.StatusCreated},
		{"escaped canonical key", `{"project\u005fuid":"` + projectA + `"` + fields + `}`, "application/json", http.StatusCreated},
		{"nested unrelated keys", `{` + canonical + fields + `,"extra":{"PROJECT_UID":"` + projectB + `","items":[{"project_uid":null}]}}`, "application/json", http.StatusCreated},
		{"variant after canonical", `{` + canonical + `,` + variant + fields + `}`, "application/json", http.StatusBadRequest},
		{"variant before canonical", `{` + variant + `,` + canonical + fields + `}`, "application/json", http.StatusBadRequest},
		{"variant only", `{` + variant + fields + `}`, "application/json", http.StatusBadRequest},
		{"mixed case", `{` + canonical + `,"Project_Uid":"` + projectB + `"` + fields + `}`, "application/json", http.StatusBadRequest},
		{"escaped variant", `{` + canonical + `,"\u0050ROJECT_UID":"` + projectB + `"` + fields + `}`, "application/json", http.StatusBadRequest},
		{"duplicate canonical", `{` + canonical + `,"project_uid":"` + projectB + `"` + fields + `}`, "application/json", http.StatusBadRequest},
		{"duplicate same value", `{` + canonical + `,` + canonical + fields + `}`, "application/json", http.StatusBadRequest},
		{"escaped duplicate", `{` + canonical + `,"project\u005fuid":"` + projectB + `"` + fields + `}`, "application/json", http.StatusBadRequest},
		{"null variant", `{` + canonical + `,"PROJECT_UID":null` + fields + `}`, "application/json", http.StatusBadRequest},
		{"missing project", `{"name":"Example Committee","category":"Other"}`, "application/json", http.StatusBadRequest},
		{"null project", `{"project_uid":null` + fields + `}`, "application/json", http.StatusBadRequest},
		{"invalid UUID", `{"project_uid":"not-a-uuid"` + fields + `}`, "application/json", http.StatusBadRequest},
		{"wrong project type", `{"project_uid":123` + fields + `}`, "application/json", http.StatusBadRequest},
		{"missing required name", `{` + canonical + `,"category":"Other"}`, "application/json", http.StatusBadRequest},
		{"invalid category", `{` + canonical + `,"name":"Example Committee","category":"invalid"}`, "application/json", http.StatusBadRequest},
		{"malformed JSON", `{` + canonical + `,`, "application/json", http.StatusBadRequest},
		{"empty body", "", "application/json", http.StatusBadRequest},
		{"null body", "null", "application/json", http.StatusBadRequest},
		{"array body", `[` + validBody + `]`, "application/json", http.StatusBadRequest},
		{"string body", `"example"`, "application/json", http.StatusBadRequest},
		{"second object", validBody + ` {"project_uid":"` + projectB + `"}`, "application/json", http.StatusBadRequest},
		{"trailing garbage", validBody + ` invalid`, "application/json", http.StatusBadRequest},
		{"XML encoding", `<body><project_uid>` + projectB + `</project_uid></body>`, "application/xml", http.StatusBadRequest},
		{"gob encoding", "", "application/gob", http.StatusBadRequest},
		{"unsupported media type", validBody, "text/plain", http.StatusBadRequest},
	} {
		t.Run(tt.name, func(t *testing.T) {
			// A map models the case-sensitive project lookup at the edge. Any
			// accepted request must deliver that same project to the endpoint.
			var edgeBody map[string]any
			_ = json.Unmarshal([]byte(tt.body), &edgeBody)
			called := false
			mux := goahttp.NewMuxer()
			endpoint := func(_ context.Context, v any) (any, error) {
				called = true
				payload := v.(*committeeservice.CreateCommitteePayload)
				if payload.ProjectUID != projectA || payload.ProjectUID != edgeBody["project_uid"] {
					t.Fatalf("decoded project %q differs from authorized project %v", payload.ProjectUID, edgeBody["project_uid"])
				}
				return &committeeservice.CommitteeFullWithReadonlyAttributes{ProjectUID: &payload.ProjectUID}, nil
			}
			handler := committeeservicesvr.NewCreateCommitteeHandler(endpoint, mux, requestDecoder, goahttp.ResponseEncoder,
				func(_ context.Context, _ http.ResponseWriter, err error) { t.Errorf("transport error: %v", err) }, nil)
			committeeservicesvr.MountCreateCommitteeHandler(mux, handler)
			req := httptest.NewRequest(http.MethodPost, "/committees?v=1", strings.NewReader(tt.body))
			req.Header.Set("Content-Type", tt.contentType)
			rec := httptest.NewRecorder()
			requestBodyLimitMiddleware()(mux).ServeHTTP(rec, req)
			if rec.Code != tt.status || called != (tt.status == http.StatusCreated) {
				t.Fatalf("status = %d, endpoint called = %t; want %d; response: %s", rec.Code, called, tt.status, rec.Body.String())
			}
		})
	}
}

func TestRequestDecoder_OtherPayloads(t *testing.T) {
	for _, contentType := range []string{"application/json", "application/xml"} {
		t.Run(contentType, func(t *testing.T) {
			body := `{"organization":{"name":"Example Org"}}`
			if contentType == "application/xml" {
				body = `<body><organization><name>Example Org</name></organization></body>`
			}
			req := httptest.NewRequest(http.MethodPost, "/committees/example/join", strings.NewReader(body))
			req.Header.Set("Content-Type", contentType)
			var payload committeeservicesvr.JoinCommitteeRequestBody
			if err := requestDecoder(req).Decode(&payload); err != nil {
				t.Fatal(err)
			}
			if payload.Organization == nil || payload.Organization.Name == nil || *payload.Organization.Name != "Example Org" {
				t.Fatalf("unexpected decoded payload: %s", fmt.Sprint(payload))
			}
		})
	}
}

func TestRequestDecoder_BulkCreateCommitteeMembers(t *testing.T) {
	const committeeUID = "7cad5a8d-19d0-41a4-81a6-043453daf9ee"
	const first = `{"email":"first.last@example.com"}`
	const second = `{"email":"first.last+2@example.com"}`
	rows := func(n int) string {
		return `{"members":[` + strings.Repeat(first+",", n-1) + first + `]}`
	}
	for _, tt := range []struct {
		name      string
		body      string
		status    int
		wantRows  int
		wantError string
	}{
		{"null row", `{"members":[null]}`, http.StatusBadRequest, 0, "members[0]"},
		{"null first row", `{"members":[null,` + first + `]}`, http.StatusBadRequest, 0, "members[0]"},
		{"null middle row", `{"members":[` + first + `,null,` + second + `]}`, http.StatusBadRequest, 0, "members[1]"},
		{"null last row", `{"members":[` + first + `,null]}`, http.StatusBadRequest, 0, "members[1]"},
		{"one valid row", rows(1), http.StatusOK, 1, ""},
		{"valid row order", `{"members":[` + first + `,` + second + `]}`, http.StatusOK, 2, ""},
		{"maximum rows", rows(100), http.StatusOK, 100, ""},
		{"empty members", `{"members":[]}`, http.StatusBadRequest, 0, ""},
		{"too many members", rows(101), http.StatusBadRequest, 0, ""},
		{"null members", `{"members":null}`, http.StatusBadRequest, 0, ""},
		{"missing email", `{"members":[{}]}`, http.StatusBadRequest, 0, ""},
		{"null email", `{"members":[{"email":null}]}`, http.StatusBadRequest, 0, ""},
		{"invalid email", `{"members":[{"email":"not-an-email"}]}`, http.StatusBadRequest, 0, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			called := false
			mux := goahttp.NewMuxer()
			endpoint := func(_ context.Context, v any) (any, error) {
				called = true
				payload := v.(*committeeservice.BulkCreateCommitteeMembersPayload)
				if payload.UID != committeeUID || len(payload.Members) != tt.wantRows {
					t.Fatalf("unexpected bulk payload: %+v", payload)
				}
				if tt.name == "valid row order" && (payload.Members[0].Email != "first.last@example.com" || payload.Members[1].Email != "first.last+2@example.com") {
					t.Fatalf("submitted row order changed: %+v", payload.Members)
				}
				return &committeeservice.CommitteeMemberBulkCreateResult{
					Results: []*committeeservice.CommitteeMemberBulkCreateRowResult{},
					Added:   len(payload.Members),
				}, nil
			}
			handler := committeeservicesvr.NewBulkCreateCommitteeMembersHandler(endpoint, mux, requestDecoder, goahttp.ResponseEncoder,
				func(_ context.Context, _ http.ResponseWriter, err error) { t.Errorf("transport error: %v", err) }, nil)
			committeeservicesvr.MountBulkCreateCommitteeMembersHandler(mux, handler)
			req := httptest.NewRequest(http.MethodPost, "/committees/"+committeeUID+"/members/bulk?v=1", strings.NewReader(tt.body))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			requestBodyLimitMiddleware()(mux).ServeHTTP(rec, req)
			if rec.Code != tt.status || called != (tt.status == http.StatusOK) {
				t.Fatalf("status = %d, endpoint called = %t; want %d; response: %s", rec.Code, called, tt.status, rec.Body.String())
			}
			if tt.wantError != "" && !strings.Contains(rec.Body.String(), tt.wantError) {
				t.Fatalf("response must identify %s: %s", tt.wantError, rec.Body.String())
			}
		})
	}
}

// TestRequestDecoder_UpdateNullIsOmitted pins the update contract documented in the Goa design:
// JSON null decodes exactly like an omitted field (so preserve-when-omitted fields keep the stored
// value and defaulted fields get their default), null for a required field is rejected, and keys
// outside the payload, such as read-only fields, are ignored rather than rejected.
func TestRequestDecoder_UpdateNullIsOmitted(t *testing.T) {
	decode := func(t *testing.T, body string, v any) {
		t.Helper()
		r := httptest.NewRequest(http.MethodPut, "/committees/x", strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		if err := requestDecoder(r).Decode(v); err != nil {
			t.Fatalf("decode: %v", err)
		}
	}

	t.Run("settings", func(t *testing.T) {
		var nulls, omitted committeeservicesvr.UpdateCommitteeSettingsRequestBody
		decode(t, `{"business_email_required":true,"member_visibility":null,"show_meeting_attendees":null,"members_can_view_social_listening":null,"last_reviewed_at":null,"last_reviewed_by":null,"chat_webhook_url":null,"writers":null,"auditors":null,"has_chat_webhook":true,"created_at":"x"}`, &nulls)
		decode(t, `{"business_email_required":true}`, &omitted)
		if err := committeeservicesvr.ValidateUpdateCommitteeSettingsRequestBody(&nulls); err != nil {
			t.Fatalf("null optional fields and read-only keys must validate: %v", err)
		}
		pn := committeeservicesvr.NewUpdateCommitteeSettingsPayload(&nulls, "u", nil, nil, nil, false)
		po := committeeservicesvr.NewUpdateCommitteeSettingsPayload(&omitted, "u", nil, nil, nil, false)
		if !reflect.DeepEqual(pn, po) {
			t.Fatalf("null payload differs from omitted payload:\n null=%+v\n omit=%+v", pn, po)
		}
		if pn.Writers != nil || pn.Auditors != nil || pn.ChatWebhookURL != nil || pn.LastReviewedAt != nil || pn.LastReviewedBy != nil {
			t.Fatalf("null must leave preserve-when-omitted fields nil: %+v", pn)
		}
		if pn.MemberVisibility != "hidden" || pn.ShowMeetingAttendees || pn.MembersCanViewSocialListening {
			t.Fatalf("null must give the schema defaults: %+v", pn)
		}

		var nullRequired committeeservicesvr.UpdateCommitteeSettingsRequestBody
		decode(t, `{"business_email_required":null}`, &nullRequired)
		if err := committeeservicesvr.ValidateUpdateCommitteeSettingsRequestBody(&nullRequired); err == nil {
			t.Fatal("null business_email_required must be rejected as missing")
		}

		var empty committeeservicesvr.UpdateCommitteeSettingsRequestBody
		decode(t, `{"business_email_required":false,"writers":[],"auditors":[],"chat_webhook_url":""}`, &empty)
		pe := committeeservicesvr.NewUpdateCommitteeSettingsPayload(&empty, "u", nil, nil, nil, false)
		if pe.Writers == nil || pe.Auditors == nil || pe.ChatWebhookURL == nil || *pe.ChatWebhookURL != "" {
			t.Fatalf("explicit empty values must stay distinguishable from omitted: %+v", pe)
		}
	})

	t.Run("base", func(t *testing.T) {
		const required = `"project_uid":"7cad5a8d-19d0-41a4-81a6-043453daf9ee","name":"Example Committee","category":"Other"`
		var nulls, omitted committeeservicesvr.UpdateCommitteeBaseRequestBody
		decode(t, `{`+required+`,"description":null,"website":null,"mailing_list":null,"chat_channel":null,"enable_voting":null,"sso_group_enabled":null,"requires_review":null,"public":null,"calendar":null,"display_name":null,"parent_uid":null,"join_mode":null,"repository":null,"scope":null,"deliverables":null,"key_dates":null,"external_sources":null,"charter":null,"total_members":5,"sso_group_name":"x"}`, &nulls)
		decode(t, `{`+required+`}`, &omitted)
		if err := committeeservicesvr.ValidateUpdateCommitteeBaseRequestBody(&nulls); err != nil {
			t.Fatalf("null optional fields and read-only keys must validate: %v", err)
		}
		pn := committeeservicesvr.NewUpdateCommitteeBasePayload(&nulls, "u", nil, nil, nil, false)
		po := committeeservicesvr.NewUpdateCommitteeBasePayload(&omitted, "u", nil, nil, nil, false)
		if !reflect.DeepEqual(pn, po) {
			t.Fatalf("null payload differs from omitted payload:\n null=%+v\n omit=%+v", pn, po)
		}
		if pn.Charter != nil || pn.JoinMode != "invite_only" {
			t.Fatalf("null charter must stay nil (preserve) and null join_mode must default: %+v", pn)
		}

		const projectUID = `"project_uid":"7cad5a8d-19d0-41a4-81a6-043453daf9ee"`
		for name, body := range map[string]string{
			"project_uid": `{"project_uid":null,"name":"Example Committee","category":"Other"}`,
			"name":        `{` + projectUID + `,"name":null,"category":"Other"}`,
			"category":    `{` + projectUID + `,"name":"Example Committee","category":null}`,
			"all three":   `{"project_uid":null,"name":null,"category":null}`,
		} {
			t.Run("null required "+name, func(t *testing.T) {
				var nullRequired committeeservicesvr.UpdateCommitteeBaseRequestBody
				decode(t, body, &nullRequired)
				if err := committeeservicesvr.ValidateUpdateCommitteeBaseRequestBody(&nullRequired); err == nil {
					t.Fatalf("null %s must be rejected as missing", name)
				}
			})
		}

		for _, field := range []string{`"website":""`, `"repository":""`, `"mailing_list":""`, `"parent_uid":""`, `"join_mode":""`, `"charter":{}`} {
			var body committeeservicesvr.UpdateCommitteeBaseRequestBody
			decode(t, `{`+required+`,`+field+`}`, &body)
			if err := committeeservicesvr.ValidateUpdateCommitteeBaseRequestBody(&body); err == nil {
				t.Errorf("%s must be rejected", field)
			}
		}
	})
}
