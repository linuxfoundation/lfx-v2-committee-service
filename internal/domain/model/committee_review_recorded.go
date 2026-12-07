// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package model

import (
	"encoding/json"
	"fmt"
	"strings"

	indexertypes "github.com/linuxfoundation/lfx-v2-indexer-service/pkg/types"
)

// CommitteeReviewRecordedEvent carries only the review pair from a committed,
// verified human mutation. The outbox audit event ID makes retries traceable;
// no bearer token or writer/auditor directory data enters this stream.
type CommitteeReviewRecordedEvent struct {
	EventID   string `json:"event_id"`
	EventType string `json:"event_type"`
	Data      struct {
		CommitteeUID string `json:"committee_uid"`
		OldSettings  struct {
			LastReviewedAt *string `json:"last_reviewed_at,omitempty"`
			LastReviewedBy *string `json:"last_reviewed_by,omitempty"`
		} `json:"old_settings"`
		Settings struct {
			LastReviewedAt *string `json:"last_reviewed_at,omitempty"`
			LastReviewedBy *string `json:"last_reviewed_by,omitempty"`
		} `json:"settings"`
		UpdatedBy string `json:"updated_by"`
	} `json:"data"`
}

// ReviewRecordedFromAudit derives the reverse-sync handoff from the immutable
// settings audit event. Non-review changes and service-authored imports emit
// nothing. The caller must pass a restored, validated source outbox message.
func ReviewRecordedFromAudit(kind ResourceType, message *indexertypes.MessageV2) (*CommitteeReviewRecordedEvent, error) {
	if kind != ResourceCommitteeSettings || message == nil {
		return nil, nil
	}
	frozen, err := message.MarshalJSON()
	if err != nil {
		return nil, fmt.Errorf("invalid review audit event: %w", err)
	}
	var envelope indexertypes.IndexerMessageEnvelope
	if err := json.Unmarshal(frozen, &envelope); err != nil {
		return nil, fmt.Errorf("invalid review audit envelope: %w", err)
	}
	if envelope.Action != "updated" || envelope.Audit == nil || envelope.Audit.Origin != indexertypes.AuditOriginMutation ||
		envelope.Audit.Content == nil || envelope.Audit.Content.Schema != "committee_settings.v1" || envelope.IndexingConfig == nil {
		return nil, nil
	}
	// An authorized delegation may have a different initiating actor. The
	// verified effective principal is the one the review action stamped.
	actor := envelope.Audit.Attribution.EffectiveActorRef
	if !strings.HasPrefix(actor, "user:") {
		return nil, nil
	}
	var before, after struct {
		LastReviewedAt *string `json:"last_reviewed_at"`
		LastReviewedBy *string `json:"last_reviewed_by"`
	}
	if err := json.Unmarshal(envelope.Audit.Content.Before, &before); err != nil {
		return nil, fmt.Errorf("invalid before review snapshot: %w", err)
	}
	if err := json.Unmarshal(envelope.Audit.Content.After, &after); err != nil {
		return nil, fmt.Errorf("invalid after review snapshot: %w", err)
	}
	username := strings.TrimPrefix(actor, "user:")
	if after.LastReviewedAt == nil || after.LastReviewedBy == nil || *after.LastReviewedBy != username ||
		stringValue(before.LastReviewedAt) == stringValue(after.LastReviewedAt) &&
			stringValue(before.LastReviewedBy) == stringValue(after.LastReviewedBy) {
		return nil, nil
	}
	event := &CommitteeReviewRecordedEvent{EventID: envelope.Audit.EventID, EventType: "committee_settings.updated"}
	event.Data.CommitteeUID = envelope.IndexingConfig.ObjectID
	event.Data.OldSettings.LastReviewedAt, event.Data.OldSettings.LastReviewedBy = before.LastReviewedAt, before.LastReviewedBy
	event.Data.Settings.LastReviewedAt, event.Data.Settings.LastReviewedBy = after.LastReviewedAt, after.LastReviewedBy
	event.Data.UpdatedBy = username
	return event, nil
}

func stringValue(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}
