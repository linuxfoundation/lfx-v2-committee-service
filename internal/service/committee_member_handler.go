// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"encoding/json"
	stderrors "errors"
	"log/slog"

	"github.com/google/uuid"
	"github.com/linuxfoundation/lfx-v2-committee-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-committee-service/internal/domain/port"
	"github.com/linuxfoundation/lfx-v2-committee-service/pkg/constants"
	"github.com/linuxfoundation/lfx-v2-committee-service/pkg/errors"
	"github.com/linuxfoundation/lfx-v2-committee-service/pkg/log"
)

type committeeMemberHandler struct {
	committeeReader             CommitteeReader
	committeeWriterOrchestrator CommitteeWriter
	committeeWriter             port.CommitteeWriter
	committeePublisher          port.CommitteePublisher
}

func NewCommitteeMemberHandler(
	reader CommitteeReader,
	writerOrch CommitteeWriter,
	writer port.CommitteeWriter,
	publisher port.CommitteePublisher,
) port.CommitteeMemberHandler {
	return &committeeMemberHandler{
		committeeReader:             reader,
		committeeWriterOrchestrator: writerOrch,
		committeeWriter:             writer,
		committeePublisher:          publisher,
	}
}

func (h *committeeMemberHandler) HandleCommitteeListMembers(ctx context.Context, msg port.TransportMessenger) ([]byte, error) {
	uid := string(msg.Data())

	ctx = log.AppendCtx(ctx, slog.String("committee_uid", uid))
	slog.DebugContext(ctx, "executing list committee members use case")

	if _, err := uuid.Parse(uid); err != nil {
		return nil, errors.NewValidation("invalid committee UID in list_members request", err)
	}

	_, _, err := h.committeeReader.GetBase(ctx, uid)
	if err != nil {
		return nil, err
	}

	members, err := h.committeeReader.ListMembersByCommittee(ctx, uid)
	if err != nil {
		return nil, err
	}

	membersJSON, err := json.Marshal(members)
	if err != nil {
		return nil, errors.NewUnexpected("failed to marshal committee members", err)
	}

	slog.DebugContext(ctx, "committee members retrieved successfully", "member_count", len(members))

	return membersJSON, nil
}

func (h *committeeMemberHandler) HandleCommitteeUpdated(ctx context.Context, msg port.TransportMessenger) ([]byte, error) {
	ctx = model.WithCommitteeSystemActor(ctx)
	ctx = model.WithCommitteeProjection(ctx)
	ctx = model.WithInternalMemberWrite(ctx)
	if h.committeeWriterOrchestrator == nil {
		return nil, errors.NewValidation("committee writer orchestrator is required for handling committee_updated events")
	}

	var event model.CommitteeEvent
	if err := json.Unmarshal(msg.Data(), &event); err != nil {
		return nil, errors.NewValidation("failed to unmarshal CommitteeEvent in committee_updated handler", err)
	}

	rawData, errMarshal := json.Marshal(event.Data)
	if errMarshal != nil {
		slog.WarnContext(ctx, "CommitteeUpdated event has unexpected data shape — discarding", "error", errMarshal)
		return nil, nil
	}
	var data model.CommitteeUpdateEventData
	if err := json.Unmarshal(rawData, &data); err != nil {
		slog.WarnContext(ctx, "CommitteeUpdated event data cannot be decoded — discarding", "error", err)
		return nil, nil
	}

	requiresMemberSync := data.RequiresMemberSync()
	votingChanged := data.EnableVotingChanged()
	if !requiresMemberSync && !votingChanged {
		slog.DebugContext(ctx, "no denormalized fields or voting setting changed — skipping member sync",
			"committee_uid", data.CommitteeUID)
		return nil, nil
	}

	if data.CommitteeUID == "" {
		slog.WarnContext(ctx, "CommitteeUpdated event missing committee_uid — discarding")
		return nil, nil
	}

	ctx = context.WithValue(ctx, constants.AuthorizationContextID, "Bearer lfx-v2-committee-service")

	var syncErrors []error
	if requiresMemberSync {
		syncErrors = h.syncDenormalizedMemberFields(ctx, data)
	}

	// enable_voting decides two data issues. The denormalized sync above already recomputed them for
	// the members it rewrote; this refreshes the rest without rewriting anything they own.
	if votingChanged {
		slog.InfoContext(ctx, "enable_voting changed — refreshing member data issues",
			"committee_uid", data.CommitteeUID)
		if err := h.refreshMemberDataIssues(ctx, data.CommitteeUID); err != nil {
			syncErrors = append(syncErrors, err)
		}
	}

	if len(syncErrors) > 0 {
		return nil, stderrors.Join(syncErrors...)
	}

	return nil, nil
}

// syncDenormalizedMemberFields rewrites the committee fields denormalized onto each member after a
// rename, category change or project move, and returns the failures.
func (h *committeeMemberHandler) syncDenormalizedMemberFields(ctx context.Context, data model.CommitteeUpdateEventData) []error {
	ctx = withOrgResolutionMemo(ctx)
	slog.InfoContext(ctx, "denormalized fields changed — syncing members",
		"committee_uid", data.CommitteeUID)

	members, err := h.committeeReader.ListMembersByCommittee(ctx, data.CommitteeUID)
	if err != nil {
		return []error{err}
	}

	var syncErrors []error

	for _, member := range members {
		if !member.NeedsSyncWith(data.Committee) {
			slog.DebugContext(ctx, "member already up to date — skipping",
				"member_uid", member.UID, "committee_uid", data.CommitteeUID)
			continue
		}

		member.CommitteeName = data.Committee.Name
		member.CommitteeCategory = data.Committee.Category
		member.ProjectUID = data.Committee.ProjectUID
		member.ProjectSlug = data.Committee.ProjectSlug

		revision, errRev := h.committeeReader.GetMemberRevision(ctx, member.UID)
		if errRev != nil {
			slog.ErrorContext(ctx, "failed to get member revision during sync",
				"member_uid", member.UID, "committee_uid", data.CommitteeUID, "error", errRev)
			syncErrors = append(syncErrors, errRev)
			continue
		}

		if _, errUpdate := h.committeeWriterOrchestrator.UpdateMember(ctx, member, revision, false, false); errUpdate != nil {
			slog.ErrorContext(ctx, "failed to update member during sync",
				"member_uid", member.UID, "committee_uid", data.CommitteeUID, "error", errUpdate)
			syncErrors = append(syncErrors, errUpdate)
		}
	}

	slog.InfoContext(ctx, "member sync completed",
		"committee_uid", data.CommitteeUID,
		"members_processed", len(members),
		"failures", len(syncErrors))

	return syncErrors
}

// HandleCommitteeSettingsDataIssues reacts to committee_settings.updated events: when
// business_email_required changed, it refreshes the committee's member data issues.
func (h *committeeMemberHandler) HandleCommitteeSettingsDataIssues(ctx context.Context, msg port.TransportMessenger) ([]byte, error) {
	ctx = model.WithCommitteeSystemActor(ctx)
	ctx = model.WithCommitteeProjection(ctx)

	var event model.CommitteeEvent
	if err := json.Unmarshal(msg.Data(), &event); err != nil {
		slog.WarnContext(ctx, "failed to unmarshal committee_settings.updated event", "error", err)
		return nil, nil
	}
	raw, err := json.Marshal(event.Data)
	if err != nil {
		slog.WarnContext(ctx, "committee_settings.updated event has unexpected data shape", "error", err)
		return nil, nil
	}
	var data model.CommitteeSettingsUpdateEventData
	if err := json.Unmarshal(raw, &data); err != nil {
		slog.WarnContext(ctx, "cannot decode CommitteeSettingsUpdateEventData from event", "error", err)
		return nil, nil
	}

	if !data.BusinessEmailRequiredChanged() {
		return nil, nil
	}
	if data.CommitteeUID == "" {
		slog.WarnContext(ctx, "committee_settings.updated event missing committee_uid — discarding")
		return nil, nil
	}

	ctx = context.WithValue(ctx, constants.AuthorizationContextID, "Bearer lfx-v2-committee-service")

	slog.InfoContext(ctx, "business_email_required changed — refreshing member data issues",
		"committee_uid", data.CommitteeUID)
	if err := h.refreshMemberDataIssues(ctx, data.CommitteeUID); err != nil {
		return nil, err
	}
	return nil, nil
}

func (h *committeeMemberHandler) HandleCommitteeTotalMembersSync(ctx context.Context, msg port.StreamMessenger) error {
	ctx = model.WithCommitteeSystemActor(ctx)
	if h.committeeWriter == nil || h.committeeReader == nil || h.committeePublisher == nil {
		return errors.NewValidation("committee writer, reader, and publisher are required for handling total_members sync events")
	}

	subject := msg.Subject()

	if subject != constants.CommitteeMemberCreatedSubject && subject != constants.CommitteeMemberDeletedSubject {
		slog.DebugContext(ctx, "stream message subject not relevant for total_members sync — skipping",
			"subject", subject,
		)
		return nil
	}

	var event model.CommitteeEvent
	if err := json.Unmarshal(msg.Data(), &event); err != nil {
		return errors.NewValidation("failed to unmarshal CommitteeEvent in total_members_sync handler", err)
	}

	rawData, err := json.Marshal(event.Data)
	if err != nil {
		slog.WarnContext(ctx, "total_members sync event has unexpected data shape — discarding", "error", err)
		return nil
	}

	var member model.CommitteeMember
	if err := json.Unmarshal(rawData, &member); err != nil {
		slog.WarnContext(ctx, "total_members sync event data cannot be decoded — discarding", "error", err)
		return nil
	}

	if member.CommitteeUID == "" {
		slog.WarnContext(ctx, "total_members sync event missing committee_uid — discarding")
		return nil
	}

	committeeUID := member.CommitteeUID

	ctx = context.WithValue(ctx, constants.AuthorizationContextID, "Bearer lfx-v2-committee-service")
	ctx = log.AppendCtx(ctx, slog.String("committee_uid", committeeUID))

	slog.DebugContext(ctx, "starting total_members sync", "subject", subject)

	// The store counts the members itself, under the committee's lock where it has one, so events
	// handled out of order cannot leave an older count behind.
	committee, changed, err := h.committeeWriter.RecountTotalMembers(ctx, committeeUID)
	if err != nil {
		return err
	}
	if !changed {
		// The counter was already right. Publish the committee again anyway in case an earlier
		// delivery wrote the counter and then failed before its index publish. That matters only to
		// the legacy lfx.index.committee path; under audit the publisher drops that subject and a
		// changed count reaches the index through the reindex event recorded with the write.
		slog.DebugContext(ctx, "total_members already correct — republishing to the legacy index subject")
		base, _, err := h.committeeReader.GetBase(ctx, committeeUID)
		if err != nil {
			return err
		}
		committee = base
	} else {
		slog.DebugContext(ctx, "updated total_members counter", "total_members", committee.TotalMembers)
	}

	fullCommittee := &model.Committee{CommitteeBase: *committee}
	if settings, _, errSettings := h.committeeReader.GetSettings(ctx, committeeUID); errSettings == nil {
		fullCommittee.CommitteeSettings = settings
	}

	indexerMsg, err := buildIndexerMessage(ctx, model.ActionUpdated, sanitizeCommitteeBaseForPublish(*committee), fullCommittee.Tags())
	if err != nil {
		return err
	}
	indexerMsg.IndexingConfig = buildCommitteeIndexingConfig(fullCommittee)

	if err := h.committeePublisher.Indexer(ctx, constants.IndexCommitteeSubject, indexerMsg, false); err != nil {
		return err
	}

	return nil
}
