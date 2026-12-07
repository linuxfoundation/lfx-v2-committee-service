// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package model

import (
	"testing"

	indexertypes "github.com/linuxfoundation/lfx-v2-indexer-service/pkg/types"
	"github.com/stretchr/testify/require"
)

func TestReviewRecordedFromAudit(t *testing.T) {
	for _, tc := range []struct {
		name        string
		kind        ResourceType
		oldReviewer string
		actor       string
		wantEvent   bool
	}{
		{name: "verified human review", kind: ResourceCommitteeSettings, oldReviewer: "prior-reviewer", actor: "user:first-last", wantEvent: true},
		{name: "delegated human review", kind: ResourceCommitteeSettings, oldReviewer: "prior-reviewer", actor: "user:delegate", wantEvent: true},
		{name: "unchanged pair", kind: ResourceCommitteeSettings, oldReviewer: "first-last", actor: "user:first-last"},
		{name: "service import is not a human review", kind: ResourceCommitteeSettings, oldReviewer: "prior-reviewer", actor: "service:v1_sync_helper"},
		{name: "other resource", kind: ResourceCommittee, actor: "user:first-last"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := auditMutationFixture(t, tc.kind, ActionUpdated)
			if tc.kind == ResourceCommitteeSettings {
				stamp := "2026-11-06T12:00:00Z"
				old := m.Before.(CommitteeSettingsAuditSnapshot)
				old.LastReviewedAt, old.LastReviewedBy = &stamp, &tc.oldReviewer
				m.Before = old
				updated := old
				updated.LastReviewedBy = new(string)
				*updated.LastReviewedBy = "first-last"
				m.After = updated
				m.Data = CommitteeSettings{UID: "committee-1", LastReviewedAt: &stamp, LastReviewedBy: updated.LastReviewedBy}
			}
			if tc.actor != "user:first-last" {
				var effective *indexertypes.AuditActor
				if tc.actor == "user:delegate" {
					effective = &indexertypes.AuditActor{Ref: "user:first-last", JWT: "test.effective.evidence"}
				}
				attribution, err := indexertypes.NewAuditAttribution(indexertypes.AuditActor{Ref: tc.actor, JWT: "test.signed.evidence"}, effective)
				require.NoError(t, err)
				m.Attribution = attribution
			}
			message, err := NewCommitteeAuditMutation(m)
			require.NoError(t, err)
			event, err := ReviewRecordedFromAudit(tc.kind, message)
			require.NoError(t, err)
			if tc.wantEvent {
				require.NotNil(t, event)
				require.Equal(t, "event-1", event.EventID)
				require.Equal(t, "committee-1", event.Data.CommitteeUID)
				require.Equal(t, "first-last", event.Data.UpdatedBy)
				require.Equal(t, "prior-reviewer", *event.Data.OldSettings.LastReviewedBy)
				require.Equal(t, "first-last", *event.Data.Settings.LastReviewedBy)
			} else {
				require.Nil(t, event)
			}
		})
	}
}
