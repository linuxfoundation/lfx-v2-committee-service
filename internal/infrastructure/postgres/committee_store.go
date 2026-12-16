// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package postgres

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/linuxfoundation/lfx-v2-committee-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-committee-service/internal/domain/port"
	errs "github.com/linuxfoundation/lfx-v2-committee-service/pkg/errors"
)

var (
	_ port.CommitteeBaseReader     = (*Store)(nil)
	_ port.CommitteeSettingsReader = (*Store)(nil)
	_ port.CommitteeBaseWriter     = (*Store)(nil)
	_ port.CommitteeSettingsWriter = (*Store)(nil)
	_ port.CommitteeCascadeDeleter = (*Store)(nil)
)

// committeeColumns are the committees columns the store writes, in the order committeeValues
// returns them. uid comes first; insertStatement and updateAssignments append the revision.
var committeeColumns = []string{
	"uid", "project_uid", "project_name", "project_slug", "name", "category", "description",
	"website", "mailing_list", "chat_channel", "enable_voting", "sso_group_enabled", "sso_group_name",
	"requires_review", "public", "join_mode", "calendar_public", "display_name", "parent_uid",
	"repository", "scope", "deliverables", "key_dates", "external_sources", "charter",
	"total_members", "total_voting_repos", "has_mailing_list", "created_at", "updated_at",
}

// settingsColumns are the committee_settings columns the store writes, in settingsValues order.
var settingsColumns = []string{
	"committee_uid", "business_email_required", "show_meeting_attendees", "member_visibility",
	"chat_webhook_url", "has_chat_webhook", "last_reviewed_at", "last_reviewed_by", "writers",
	"auditors", "created_at", "updated_at", "members_can_view_social_listening",
}

var (
	selectCommittee = "SELECT " + columnList(committeeColumns) + ", revision FROM committees"
	insertCommittee = insertStatement("committees", committeeColumns)
	// The first column (uid) identifies the row and is not assigned.
	updateCommittee = "UPDATE committees SET " + updateAssignments(committeeColumns[1:], 3) +
		" WHERE uid = $1 AND revision = $2"

	selectSettings = "SELECT " + columnList(settingsColumns) + ", revision FROM committee_settings"
	insertSettings = insertStatement("committee_settings", settingsColumns)
	updateSettings = "UPDATE committee_settings SET " + updateAssignments(settingsColumns[1:], 3) +
		" WHERE committee_uid = $1 AND revision = $2"
)

// committeeValues returns the values for committeeColumns.
func committeeValues(c *model.CommitteeBase) ([]any, error) {
	scope, err := jsonArray(c.Scope)
	if err != nil {
		return nil, err
	}
	deliverables, err := jsonArray(c.Deliverables)
	if err != nil {
		return nil, err
	}
	keyDates, err := jsonArray(c.KeyDates)
	if err != nil {
		return nil, err
	}
	sources, err := jsonArray(c.ExternalSources)
	if err != nil {
		return nil, err
	}
	charter, err := jsonObject(c.Charter)
	if err != nil {
		return nil, err
	}
	return []any{
		c.UID, c.ProjectUID, c.ProjectName, c.ProjectSlug, c.Name, c.Category, c.Description,
		c.Website, c.MailingList, c.ChatChannel, c.EnableVoting, c.SSOGroupEnabled, c.SSOGroupName,
		c.RequiresReview, c.Public, c.JoinMode, c.Calendar.Public, c.DisplayName, c.ParentUID,
		c.Repository, scope, deliverables, keyDates, sources, charter,
		c.TotalMembers, c.TotalVotingRepos, c.HasMailingList, c.CreatedAt, c.UpdatedAt,
	}, nil
}

// scanCommittee reads a row selected with selectCommittee.
func scanCommittee(row pgx.Row) (*model.CommitteeBase, uint64, error) {
	c := &model.CommitteeBase{}
	var scope, deliverables, keyDates, sources, charter []byte
	var revision int64
	if err := row.Scan(
		&c.UID, &c.ProjectUID, &c.ProjectName, &c.ProjectSlug, &c.Name, &c.Category, &c.Description,
		&c.Website, &c.MailingList, &c.ChatChannel, &c.EnableVoting, &c.SSOGroupEnabled, &c.SSOGroupName,
		&c.RequiresReview, &c.Public, &c.JoinMode, &c.Calendar.Public, &c.DisplayName, &c.ParentUID,
		&c.Repository, &scope, &deliverables, &keyDates, &sources, &charter,
		&c.TotalMembers, &c.TotalVotingRepos, &c.HasMailingList, &c.CreatedAt, &c.UpdatedAt,
		&revision,
	); err != nil {
		return nil, 0, err
	}
	c.CreatedAt, c.UpdatedAt = c.CreatedAt.UTC(), c.UpdatedAt.UTC()
	var err error
	if c.Scope, err = decodeArray[string](scope); err != nil {
		return nil, 0, fmt.Errorf("decode scope: %w", err)
	}
	if c.Deliverables, err = decodeArray[string](deliverables); err != nil {
		return nil, 0, fmt.Errorf("decode deliverables: %w", err)
	}
	if c.KeyDates, err = decodeArray[model.KeyDate](keyDates); err != nil {
		return nil, 0, fmt.Errorf("decode key_dates: %w", err)
	}
	if c.ExternalSources, err = decodeArray[model.ExternalSource](sources); err != nil {
		return nil, 0, fmt.Errorf("decode external_sources: %w", err)
	}
	if c.Charter, err = decodeObject[model.Charter](charter); err != nil {
		return nil, 0, fmt.Errorf("decode charter: %w", err)
	}
	return c, uint64(revision), nil
}

// settingsValues returns the values for settingsColumns.
func settingsValues(s *model.CommitteeSettings) ([]any, error) {
	writers, err := jsonList(s.Writers)
	if err != nil {
		return nil, err
	}
	auditors, err := jsonList(s.Auditors)
	if err != nil {
		return nil, err
	}
	return []any{
		s.UID, s.BusinessEmailRequired, s.ShowMeetingAttendees, s.MemberVisibility,
		s.ChatWebhookURL, s.HasChatWebhook, s.LastReviewedAt, s.LastReviewedBy, writers,
		auditors, s.CreatedAt, s.UpdatedAt, s.MembersCanViewSocialListening,
	}, nil
}

// scanSettings reads a row selected with selectSettings.
func scanSettings(row pgx.Row) (*model.CommitteeSettings, uint64, error) {
	s := &model.CommitteeSettings{}
	var writers, auditors []byte
	var revision int64
	if err := row.Scan(
		&s.UID, &s.BusinessEmailRequired, &s.ShowMeetingAttendees, &s.MemberVisibility,
		&s.ChatWebhookURL, &s.HasChatWebhook, &s.LastReviewedAt, &s.LastReviewedBy, &writers,
		&auditors, &s.CreatedAt, &s.UpdatedAt, &s.MembersCanViewSocialListening,
		&revision,
	); err != nil {
		return nil, 0, err
	}
	s.CreatedAt, s.UpdatedAt = s.CreatedAt.UTC(), s.UpdatedAt.UTC()
	var err error
	if s.Writers, err = decodeList[model.CommitteeUser](writers); err != nil {
		return nil, 0, fmt.Errorf("decode writers: %w", err)
	}
	if s.Auditors, err = decodeList[model.CommitteeUser](auditors); err != nil {
		return nil, 0, fmt.Errorf("decode auditors: %w", err)
	}
	return s, uint64(revision), nil
}

// committeeConflict translates a unique violation on committees into the conflict the KV store
// reports for the same lookup key. It returns nil when err is not one of them.
func committeeConflict(err error) error {
	constraint, ok := uniqueViolation(err)
	if !ok {
		return nil
	}
	switch constraint {
	case "committees_project_name_key":
		return errs.NewConflict("committee with the same name for the project already exists")
	case "committees_sso_group_name_key":
		return errs.NewConflict("committee with the same SSO group name already exists", errs.ErrSSOGroupNameTaken)
	default:
		return errs.NewConflict("committee already exists")
	}
}

// Create persists the committee and its optional settings in one transaction, so a failed create
// leaves nothing behind.
func (s *Store) Create(ctx context.Context, committee *model.Committee) error {
	if committee == nil {
		return errs.NewValidation("committee cannot be nil")
	}
	if s.capturesAudit() {
		return s.captureAudit(ctx, auditTarget{kind: model.ResourceCommittee, uid: committee.CommitteeBase.UID, settings: committee.CommitteeSettings != nil}, func(tx *Store) error { return tx.Create(ctx, committee) })
	}
	values, err := committeeValues(&committee.CommitteeBase)
	if err != nil {
		return unexpected("failed to encode committee", err)
	}
	var settings []any
	if committee.CommitteeSettings != nil {
		committee.CommitteeSettings.UID = committee.CommitteeBase.UID
		if settings, err = settingsValues(committee.CommitteeSettings); err != nil {
			return unexpected("failed to encode committee settings", err)
		}
	}

	err = s.withTx(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, insertCommittee, withRevisionArg(ctx, primaryRevision, values)...); err != nil {
			if conflict := committeeConflict(err); conflict != nil {
				return conflict
			}
			return unexpected("failed to create committee", err)
		}
		if settings == nil {
			return nil
		}
		if _, err := tx.Exec(ctx, insertSettings, withRevisionArg(ctx, settingsRevision, settings)...); err != nil {
			if _, ok := uniqueViolation(err); ok {
				return errs.NewConflict("committee settings already exist")
			}
			return unexpected("failed to create committee settings", err)
		}
		return nil
	})
	return err
}

// GetBase returns the committee and its revision.
func (s *Store) GetBase(ctx context.Context, uid string) (*model.CommitteeBase, uint64, error) {
	if uid == "" {
		return nil, 0, errs.NewValidation("committee UID cannot be empty")
	}
	base, revision, err := scanCommittee(s.db().QueryRow(ctx, selectCommittee+" WHERE uid = $1", uid))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, 0, errs.NewNotFound("committee not found", fmt.Errorf("committee UID: %s", uid))
	}
	if err != nil {
		return nil, 0, unexpected("failed to get committee", err)
	}
	return base, revision, nil
}

// ListAllUIDs returns the UID of every committee.
func (s *Store) ListAllUIDs(ctx context.Context) ([]string, error) {
	rows, err := s.db().Query(ctx, "SELECT uid FROM committees ORDER BY uid")
	if err != nil {
		return nil, unexpected("failed to list committees", err)
	}
	uids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, unexpected("failed to list committees", err)
	}
	return uids, nil
}

// FindUIDByProjectAndName returns the UID of the committee with the name in the project.
func (s *Store) FindUIDByProjectAndName(ctx context.Context, projectUID, name string) (string, error) {
	var uid string
	err := s.db().QueryRow(ctx, "SELECT uid FROM committees WHERE project_uid = $1 AND name = $2", projectUID, name).Scan(&uid)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", errs.NewNotFound("committee not found for project and name")
	}
	if err != nil {
		return "", unexpected("failed to find committee by project and name", err)
	}
	return uid, nil
}

// GetSettings returns the committee's settings and their revision.
func (s *Store) GetSettings(ctx context.Context, uid string) (*model.CommitteeSettings, uint64, error) {
	if uid == "" {
		return nil, 0, errs.NewValidation("committee UID cannot be empty")
	}
	settings, revision, err := scanSettings(s.db().QueryRow(ctx, selectSettings+" WHERE committee_uid = $1", uid))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, 0, errs.NewNotFound("committee settings not found", fmt.Errorf("committee UID: %s", uid))
	}
	if err != nil {
		return nil, 0, unexpected("failed to get committee settings", err)
	}
	return settings, revision, nil
}

// UpdateBase replaces the committee base when the revision is still current. A stale revision is a
// conflict; a missing committee is not found. A changed name or SSO group name is checked by the
// unique indexes, and the old name is free again as soon as the update commits.
func (s *Store) UpdateBase(ctx context.Context, committee *model.Committee, revision uint64) error {
	if committee == nil {
		return errs.NewValidation("committee cannot be nil")
	}
	if s.capturesAudit() {
		return s.captureAudit(ctx, auditTarget{kind: model.ResourceCommittee, uid: committee.CommitteeBase.UID}, func(tx *Store) error { return tx.UpdateBase(ctx, committee, revision) })
	}
	values, err := committeeValues(&committee.CommitteeBase)
	if err != nil {
		return unexpected("failed to encode committee", err)
	}
	// $1 is the uid and $2 the revision; the rest follow committeeColumns without the uid.
	if err := explicitAbove(ctx, primaryRevision, revision); err != nil {
		return err
	}
	args := append([]any{values[0], revisionArg(revision)}, values[1:]...)

	tag, err := s.db().Exec(ctx, updateCommittee, withRevisionArg(ctx, primaryRevision, args)...)
	if err != nil {
		if conflict := committeeConflict(err); conflict != nil {
			return conflict
		}
		return unexpected("failed to update committee base", err)
	}
	if tag.RowsAffected() == 0 {
		return s.missingOrStale(ctx, committeeExists, "committee UID", committee.CommitteeBase.UID, "committee not found", "committee has been modified by another process")
	}
	return nil
}

// UpdateSetting replaces the committee's settings when the revision is still current.
func (s *Store) UpdateSetting(ctx context.Context, settings *model.CommitteeSettings, revision uint64) error {
	if settings == nil {
		return errs.NewValidation("committee settings cannot be nil")
	}
	if s.capturesAudit() {
		return s.captureAudit(ctx, auditTarget{kind: model.ResourceCommitteeSettings, uid: settings.UID}, func(tx *Store) error { return tx.UpdateSetting(ctx, settings, revision) })
	}
	values, err := settingsValues(settings)
	if err != nil {
		return unexpected("failed to encode committee settings", err)
	}
	if err := explicitAbove(ctx, primaryRevision, revision); err != nil {
		return err
	}
	args := append([]any{values[0], revisionArg(revision)}, values[1:]...)

	tag, err := s.db().Exec(ctx, updateSettings, withRevisionArg(ctx, primaryRevision, args)...)
	if err != nil {
		return unexpected("failed to update committee settings", err)
	}
	if tag.RowsAffected() == 0 {
		return s.missingOrStale(ctx, settingsExist, "committee UID", settings.UID, "committee settings not found", "committee settings have been modified by another process")
	}
	return nil
}

// The existence checks behind missingOrStale, as constants so no caller can pass request data into
// the query text.
const (
	committeeExists = "SELECT EXISTS (SELECT 1 FROM committees WHERE uid = $1)"
	settingsExist   = "SELECT EXISTS (SELECT 1 FROM committee_settings WHERE committee_uid = $1)"
)

// missingOrStale explains why a revision-guarded write matched no row: the record is gone (not
// found) or its revision moved on (conflict). existsQuery is one of the constant existence queries (committeeExists, memberExists, linkExists and so on) and uidLabel names the uid in the error.
func (s *Store) missingOrStale(ctx context.Context, existsQuery, uidLabel, uid, notFound, stale string) error {
	return s.classifyRejected(ctx, existsQuery, []any{uid}, uidLabel, uid, notFound, stale)
}

// classifyRejected is missingOrStale for an existence query with more than the uid, such as one
// that also scopes the record to its committee.
func (s *Store) classifyRejected(ctx context.Context, existsQuery string, args []any, uidLabel, uid, notFound, stale string) error {
	var exists bool
	if err := s.db().QueryRow(ctx, existsQuery, args...).Scan(&exists); err != nil {
		return unexpected("failed to check the record after a rejected write", err)
	}
	if !exists {
		return errs.NewNotFound(notFound, fmt.Errorf("%s: %s", uidLabel, uid))
	}
	return errs.NewConflict(stale)
}

// The counter updates change one column in one statement, so concurrent updates cannot lose each
// other, and write nothing when the column already has the value. The text is built once here from
// fixed column names.
var updateHasMailingList = counterUpdate("has_mailing_list")

// recountTotalMembers sets total_members to the number of member rows of committee $1 in one
// statement, and matches no row when the column already has that number. $2 is the update time.
var recountTotalMembers = "UPDATE committees SET total_members = n.count, updated_at = $2, " +
	"revision = nextval('committee_revision_seq') " +
	"FROM (SELECT count(*)::integer AS count FROM committee_members WHERE committee_uid = $1) n " +
	"WHERE uid = $1 AND total_members IS DISTINCT FROM n.count " +
	"RETURNING " + columnList(committeeColumns) + ", revision"

// counter is a counter update and the query that tells why it changed nothing.
type counter struct {
	update string // the UPDATE, $1 uid, $2 value, $3 update time, $4 explicit revision
	state  string // the committee's revision and whether the column already has $2, for $1 uid
}

func counterUpdate(column string) counter {
	return counter{
		update: fmt.Sprintf("UPDATE committees SET %[1]s = $2, updated_at = $3, revision = %[3]s "+
			"WHERE uid = $1 AND %[1]s IS DISTINCT FROM $2 AND COALESCE($4::bigint, revision + 1) > revision "+
			"RETURNING %[2]s, revision", column, columnList(committeeColumns), revisionParam(4)),
		state: fmt.Sprintf("SELECT revision, %[1]s IS NOT DISTINCT FROM $2 FROM committees WHERE uid = $1", column),
	}
}

// UpdateHasMailingList sets has_mailing_list. It returns (nil, false, nil) when the flag already has
// that value and nothing is written.
func (s *Store) UpdateHasMailingList(ctx context.Context, uid string, hasMailingList bool) (*model.CommitteeBase, bool, error) {
	return s.updateCommitteeField(ctx, uid, updateHasMailingList, hasMailingList, "failed to update committee has_mailing_list flag")
}

// RecountTotalMembers sets total_members to the number of the committee's members. It returns
// (nil, false, nil) when the counter already has that number and nothing is written.
//
// The committee row is locked before the members are counted, so recounts run one after another and
// each counts every member committed before it started: a recount that started earlier can never
// commit an older count over a newer one. Under audit capture the lock is the one captureAudit takes,
// and a changed count is recorded as a reindex projection.
func (s *Store) RecountTotalMembers(ctx context.Context, uid string) (*model.CommitteeBase, bool, error) {
	// A recount takes its revision from the sequence; it is never replayed from another store.
	if _, ok := ctx.Value(primaryRevision).(int64); ok {
		return nil, false, errs.NewValidation("a total_members recount does not take an explicit revision")
	}
	var base *model.CommitteeBase
	var changed bool
	recount := func(tx *Store) error {
		var err error
		base, changed, err = tx.recountTotalMembers(ctx, uid)
		return err
	}
	var err error
	if s.capturesAudit() {
		err = s.captureAudit(ctx, auditTarget{kind: model.ResourceCommittee, uid: uid, projection: true}, recount)
	} else {
		err = s.withTx(ctx, func(tx pgx.Tx) error {
			bound := &Store{pool: s.pool, tx: tx}
			var locked string
			if err := tx.QueryRow(ctx, "SELECT uid FROM committees WHERE uid = $1 FOR UPDATE", uid).Scan(&locked); err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					return errs.NewNotFound("committee not found", fmt.Errorf("committee UID: %s", uid))
				}
				return unexpected("failed to lock committee for total_members recount", err)
			}
			return recount(bound)
		})
	}
	if err != nil {
		return nil, false, err
	}
	return base, changed, nil
}

// recountTotalMembers runs the recount statement on a store bound to a transaction that already
// holds the committee's row lock.
func (s *Store) recountTotalMembers(ctx context.Context, uid string) (*model.CommitteeBase, bool, error) {
	base, _, err := scanCommittee(s.db().QueryRow(ctx, recountTotalMembers, uid, time.Now()))
	if err == nil {
		return base, true, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, false, unexpected("failed to recount committee total_members", err)
	}
	var exists bool
	if err := s.db().QueryRow(ctx, committeeExists, uid).Scan(&exists); err != nil {
		return nil, false, unexpected("failed to check the committee after a recount", err)
	}
	if !exists {
		return nil, false, errs.NewNotFound("committee not found", fmt.Errorf("committee UID: %s", uid))
	}
	return nil, false, nil
}

// ListTotalMembersDrift returns up to limit committees, in uid order after the uid after, whose
// total_members differs from the number of their member rows. The cursor bounds the member count as
// well, so a later page does not count the members of committees an earlier page passed. It only
// reads; RecountTotalMembers repairs each one.
func (s *Store) ListTotalMembersDrift(ctx context.Context, after string, limit int) ([]string, error) {
	rows, err := s.db().Query(ctx, `SELECT c.uid FROM committees c
		LEFT JOIN (SELECT committee_uid, count(*)::integer AS count FROM committee_members
			WHERE committee_uid > $1 GROUP BY committee_uid) m
			ON m.committee_uid = c.uid
		WHERE c.uid > $1 AND c.total_members <> COALESCE(m.count, 0)
		ORDER BY c.uid LIMIT $2`, after, limit)
	if err != nil {
		return nil, unexpected("failed to list committees with total_members drift", err)
	}
	uids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, unexpected("failed to list committees with total_members drift", err)
	}
	return uids, nil
}

// updateCommitteeField runs one of the counter updates above.
func (s *Store) updateCommitteeField(ctx context.Context, uid string, c counter, value any, failure string) (*model.CommitteeBase, bool, error) {
	if s.capturesAudit() {
		var base *model.CommitteeBase
		var changed bool
		err := s.captureAudit(ctx, auditTarget{kind: model.ResourceCommittee, uid: uid, projection: true}, func(tx *Store) error {
			var err error
			base, changed, err = tx.updateCommitteeField(ctx, uid, c, value, failure)
			return err
		})
		if err != nil {
			return nil, false, err
		}
		return base, changed, nil
	}
	// A counter update has no revision to compare with, so an explicit one is checked against the
	// committee's current revision for the same reason as in the guarded updates.
	if explicit, ok := ctx.Value(primaryRevision).(int64); ok {
		var current int64
		var same bool
		err := s.db().QueryRow(ctx, c.state, uid, value).Scan(&current, &same)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, false, unexpected(failure, err)
		}
		if err == nil && explicit <= current {
			return nil, false, errs.NewValidation(errExplicitRevisionNotAbove)
		}
	}
	base, _, err := scanCommittee(s.db().QueryRow(ctx, c.update, uid, value, time.Now(), explicitRevision(ctx, primaryRevision)))
	if err == nil {
		return base, true, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, false, unexpected(failure, err)
	}
	return s.counterNotChanged(ctx, uid, c, value, failure)
}

// counterNotChanged explains why a counter update matched no row. The committee is missing, or
// already has the value (nothing to write), or the statement refused the change: the explicit
// revision is not above the committee's current one, which can happen when another write moved the
// revision after the check in Go. That last case is an error, not an unchanged value, so a caller
// that carries revisions does not lose the update silently.
func (s *Store) counterNotChanged(ctx context.Context, uid string, c counter, value any, failure string) (*model.CommitteeBase, bool, error) {
	var current int64
	var same bool
	err := s.db().QueryRow(ctx, c.state, uid, value).Scan(&current, &same)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, false, errs.NewNotFound("committee not found", fmt.Errorf("committee UID: %s", uid))
	}
	if err != nil {
		return nil, false, unexpected(failure, err)
	}
	if same {
		return nil, false, nil
	}
	if _, ok := ctx.Value(primaryRevision).(int64); ok {
		return nil, false, errs.NewValidation(errExplicitRevisionNotAbove)
	}
	return nil, false, errs.NewConflict("committee has been modified by another process")
}

// Delete removes the committee and its settings in one transaction when the revision is still
// current. Its name and SSO group name are free again once it commits.
func (s *Store) Delete(ctx context.Context, uid string, revision uint64) error {
	if uid == "" {
		return errs.NewValidation("committee UID cannot be empty")
	}
	if s.capturesAudit() {
		return s.captureAudit(ctx, auditTarget{kind: model.ResourceCommittee, uid: uid, settings: true}, func(tx *Store) error { return tx.Delete(ctx, uid, revision) })
	}
	err := s.withTx(ctx, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, "DELETE FROM committees WHERE uid = $1 AND revision = $2", uid, revisionArg(revision))
		if err != nil {
			return unexpected("failed to delete committee base", err)
		}
		if tag.RowsAffected() == 0 {
			return errNoMatch
		}
		if _, err := tx.Exec(ctx, "DELETE FROM committee_settings WHERE committee_uid = $1", uid); err != nil {
			return unexpected("failed to delete committee settings", err)
		}
		return nil
	})
	if errors.Is(err, errNoMatch) {
		return s.missingOrStale(ctx, committeeExists, "committee UID", uid, "committee not found", "committee has been modified by another process")
	}
	return err
}

// childTables are the tables whose rows belong to a committee through committee_uid, and where the
// removed uids of each go. Applications are handled apart because they come back whole.
var childTables = []struct {
	table string
	uids  func(*model.CommitteeRemovedChildren) *[]string
}{
	{"committee_members", func(r *model.CommitteeRemovedChildren) *[]string { return &r.MemberUIDs }},
	{"committee_invites", func(r *model.CommitteeRemovedChildren) *[]string { return &r.InviteUIDs }},
	{"committee_links", func(r *model.CommitteeRemovedChildren) *[]string { return &r.LinkUIDs }},
	{"committee_link_folders", func(r *model.CommitteeRemovedChildren) *[]string { return &r.FolderUIDs }},
	{"committee_documents", func(r *model.CommitteeRemovedChildren) *[]string { return &r.DocumentUIDs }},
	{"group_weekly_briefs", func(r *model.CommitteeRemovedChildren) *[]string { return &r.BriefUIDs }},
}

// DeleteCommitteeCascade removes the committee, its settings and every row that belongs to it in one
// transaction, so a failure part way leaves everything in place. The revision guards the committee as in
// Delete. A row another writer adds for the committee while this runs and commits after the statement
// that removes that table's rows is not removed: there are no foreign keys, so nothing stops it.
func (s *Store) DeleteCommitteeCascade(ctx context.Context, uid string, revision uint64) (*model.CommitteeRemovedChildren, error) {
	if uid == "" {
		return nil, errs.NewValidation("committee UID cannot be empty")
	}
	if s.capturesAudit() {
		var removed *model.CommitteeRemovedChildren
		err := s.captureAudit(ctx, auditTarget{kind: model.ResourceCommittee, uid: uid, settings: true, cascade: true}, func(tx *Store) error {
			var err error
			removed, err = tx.DeleteCommitteeCascade(ctx, uid, revision)
			return err
		})
		if err != nil {
			return nil, err
		}
		return removed, nil
	}
	removed := &model.CommitteeRemovedChildren{}
	err := s.withTx(ctx, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, "DELETE FROM committees WHERE uid = $1 AND revision = $2", uid, revisionArg(revision))
		if err != nil {
			return unexpected("failed to delete committee base", err)
		}
		if tag.RowsAffected() == 0 {
			return errNoMatch
		}
		for _, statement := range []struct{ query, what string }{
			{"DELETE FROM committee_settings WHERE committee_uid = $1", "committee settings"},
			{"DELETE FROM group_weekly_brief_throttle WHERE committee_uid = $1", "weekly brief throttle entries"},
		} {
			if _, err := tx.Exec(ctx, statement.query, uid); err != nil {
				return unexpected("failed to delete "+statement.what, err)
			}
		}
		for _, child := range childTables {
			rows, err := tx.Query(ctx, "DELETE FROM "+child.table+" WHERE committee_uid = $1 RETURNING uid", uid)
			if err != nil {
				return unexpected("failed to delete from "+child.table, err)
			}
			uids, err := pgx.CollectRows(rows, pgx.RowTo[string])
			if err != nil {
				return unexpected("failed to delete from "+child.table, err)
			}
			sort.Strings(uids)
			*child.uids(removed) = uids
		}
		rows, err := tx.Query(ctx, "DELETE FROM committee_applications WHERE committee_uid = $1 RETURNING "+columnList(applicationColumns)+", revision", uid)
		if err != nil {
			return unexpected("failed to delete committee applications", err)
		}
		if removed.Applications, err = pgx.CollectRows(rows, collectApplication); err != nil {
			return unexpected("failed to delete committee applications", err)
		}
		return nil
	})
	if errors.Is(err, errNoMatch) {
		return nil, s.missingOrStale(ctx, committeeExists, "committee UID", uid, "committee not found", "committee has been modified by another process")
	}
	if err != nil {
		return nil, err
	}
	return removed, nil
}

// errNoMatch is returned inside a transaction when a revision-guarded statement matched no row.
var errNoMatch = errors.New("no row matched")
