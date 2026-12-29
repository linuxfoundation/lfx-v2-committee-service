// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package model

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/linuxfoundation/lfx-v2-committee-service/pkg/redaction"
	indexerTypes "github.com/linuxfoundation/lfx-v2-indexer-service/pkg/types"
)

// CommitteeApplication represents a committee application business entity
type CommitteeApplication struct {
	UID               string    `json:"uid"`
	CommitteeUID      string    `json:"committee_uid"`
	ApplicantEmail    string    `json:"applicant_email"`
	ApplicantUsername string    `json:"applicant_username,omitempty"`
	Message           string    `json:"message"`
	Status            string    `json:"status"`
	ReviewerNotes     string    `json:"reviewer_notes"`
	CreatedAt         time.Time `json:"created_at"`
	// Organization supplied by the applicant at submission time. Used when
	// approving the application to populate the created committee member record,
	// so the member's org is set from what the applicant confirmed rather than
	// relying solely on profile metadata enrichment (which only provides a name,
	// not the id/website required for org-gated committees).
	Organization *CommitteeMemberOrganization `json:"organization,omitempty"`
	// OrganizationSupplied records whether the submission payload included an organization
	// object at all, before trimming or sanitizing (e.g. SFID normalization) could reduce it
	// to nil. ApproveApplication copies this onto the created member's OrganizationSupplied
	// field, so an application whose organization was supplied but cleared by sanitization
	// still fails validateOrganizationFields on an org-gated committee instead of silently
	// receiving the individual sentinel. Zero value (false) for applications submitted before
	// this field existed, matching their pre-existing sentinel-eligible behavior.
	OrganizationSupplied bool `json:"organization_supplied,omitempty"`
}

// BuildIndexKey generates a SHA-256 hash for use as a NATS KV key.
// The hash is generated from the committee UID and the applicant email (i.e., committee_uid + applicant_email).
// This enforces uniqueness for committee applications within a committee.
// This is necessary because the original input may contain special characters,
// exceed length limits, or have inconsistent formatting, and we do not control its content.
// Using a hash ensures a safe, fixed-length, and deterministic key.
func (ca *CommitteeApplication) BuildIndexKey(ctx context.Context) string {

	committee := strings.TrimSpace(strings.ToLower(ca.CommitteeUID))
	applicant := strings.TrimSpace(strings.ToLower(ca.ApplicantEmail))
	// Combine normalized values with a delimiter
	data := fmt.Sprintf("%s|%s", committee, applicant)

	hash := sha256.Sum256([]byte(data))

	key := hex.EncodeToString(hash[:])

	slog.DebugContext(ctx, "application index key built",
		"committee_uid", ca.CommitteeUID,
		"applicant_email", redaction.Redact(ca.ApplicantEmail),
		"key", key,
	)

	return key
}

// Tags generates a consistent set of tags for the committee application.
// IMPORTANT: If you modify this method, please update the Committee Tags documentation in the README.md
// to ensure consumers understand how to use these tags for searching.
func (ca *CommitteeApplication) Tags() []string {
	var tags []string

	if ca == nil {
		return nil
	}

	if ca.UID != "" {
		// without prefix
		tags = append(tags, ca.UID)
		// with prefix
		tag := fmt.Sprintf("committee_application_uid:%s", ca.UID)
		tags = append(tags, tag)
	}

	if ca.CommitteeUID != "" {
		tag := fmt.Sprintf("committee_uid:%s", ca.CommitteeUID)
		tags = append(tags, tag)
	}

	if ca.ApplicantEmail != "" {
		applicant := strings.TrimSpace(strings.ToLower(ca.ApplicantEmail))
		tag := fmt.Sprintf("applicant_email:%s", applicant)
		tags = append(tags, tag)
	}

	if ca.ApplicantUsername != "" {
		tag := fmt.Sprintf("username:%s", ca.ApplicantUsername)
		tags = append(tags, tag)
	}

	if ca.Status != "" {
		tag := fmt.Sprintf("status:%s", ca.Status)
		tags = append(tags, tag)
	}

	return tags
}

// IndexingConfig returns the indexer metadata for a committee application create/update message.
// Both the API service (publishApplicationIndexerMessage) and the CLI reindex command
// (reindex-applications) call this method so the indexer payload stays in sync automatically
// whenever it is updated.
// Do not call this for delete actions; the indexer expects no IndexingConfig on deletes.
func (ca *CommitteeApplication) IndexingConfig() *indexerTypes.IndexingConfig {
	public := false
	return &indexerTypes.IndexingConfig{
		ObjectID:             ca.UID,
		AccessCheckObject:    fmt.Sprintf("committee_application:%s", ca.UID),
		AccessCheckRelation:  "viewer",
		HistoryCheckObject:   fmt.Sprintf("committee:%s", ca.CommitteeUID),
		HistoryCheckRelation: "auditor",
		ParentRefs:           []string{fmt.Sprintf("committee:%s", ca.CommitteeUID)},
		Fulltext:             ca.Message,
		Tags:                 ca.Tags(),
		Public:               &public,
	}
}
