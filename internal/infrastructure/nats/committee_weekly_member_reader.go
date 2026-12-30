// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package nats

import (
	"context"
	"log/slog"
	"slices"
	"time"

	"github.com/linuxfoundation/lfx-v2-committee-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-committee-service/internal/domain/port"
)

// CommitteeWeeklyMemberReader is the live implementation of
// port.CommitteeWeeklyMemberReader. It re-uses the existing
// port.CommitteeMemberReader to load the whole committee membership and then
// partitions the records into "joined this week" and "updated this week"
// buckets.
//
// Members are always considered a non-public source (privacy-protected
// information), so the orchestrator sets PrivateSourcePresent=true on the
// brief whenever this reader returns any rows.
type CommitteeWeeklyMemberReader struct {
	memberReader port.CommitteeMemberReader
	history      port.CommitteeMemberRoleHistoryReader
}

// NewCommitteeWeeklyMemberReader builds the live reader from any
// port.CommitteeMemberReader. In production this is the NATS storage adapter;
// tests can pass a stub directly. history may be nil, when the store keeps no
// revisions; leadership changes are then read from the role start date alone.
func NewCommitteeWeeklyMemberReader(r port.CommitteeMemberReader, history port.CommitteeMemberRoleHistoryReader) *CommitteeWeeklyMemberReader {
	return &CommitteeWeeklyMemberReader{memberReader: r, history: history}
}

// ListMemberActivityForWindow returns the joined / updated member sets for the
// committee within [windowStart, windowEnd].
//
//   - "Joined" = created_at within window
//   - "Updated" = updated_at within window AND created_at outside window
//     (avoids double-counting joins)
//   - "LeadershipChanges" = holds a leadership role it took during the window
func (r *CommitteeWeeklyMemberReader) ListMemberActivityForWindow(ctx context.Context, committeeUID string, windowStart, windowEnd time.Time) (port.WeeklyMemberActivity, error) {
	members, err := r.memberReader.ListMembersByCommittee(ctx, committeeUID)
	if err != nil {
		return port.WeeklyMemberActivity{}, err
	}
	out := port.WeeklyMemberActivity{}
	for _, m := range members {
		if m == nil {
			continue
		}
		createdIn := !m.CreatedAt.Before(windowStart) && !m.CreatedAt.After(windowEnd)
		updatedIn := !m.UpdatedAt.Before(windowStart) && !m.UpdatedAt.After(windowEnd)
		switch {
		case createdIn:
			out.Joined = append(out.Joined, m)
		case updatedIn:
			out.Updated = append(out.Updated, m)
		}
		if isLeadershipRole(m.Role.Name) && !m.CreatedAt.After(windowEnd) &&
			r.tookRoleInWindow(ctx, m, createdIn, windowStart, windowEnd) {
			out.LeadershipChanges = append(out.LeadershipChanges, m)
		}
	}
	return out, nil
}

// leadershipRoles are the committee roles whose holders the brief names when they change.
var leadershipRoles = []string{"Chair", "Vice Chair"}

func isLeadershipRole(role string) bool {
	return slices.Contains(leadershipRoles, role)
}

// tookRoleInWindow reports whether the member took its current role during the window: it joined with it,
// or the stored revisions show another role at the window start. A role already held then is a change only
// when its start date, as recorded at the time, falls in the window, so a renewed term is not announced.
// Without a revision from the window start, the current role start date decides. A role the revisions show
// was not yet held at the window end was taken later and belongs to a later week.
func (r *CommitteeWeeklyMemberReader) tookRoleInWindow(ctx context.Context, m *model.CommitteeMember, joined bool, windowStart, windowEnd time.Time) bool {
	var revisions []port.CommitteeMemberRoleRevision
	if r.history != nil {
		var err error
		if revisions, err = r.history.MemberRoleHistory(ctx, m.UID); err != nil {
			slog.WarnContext(ctx, "weekly-brief: member role history unavailable; using the role start date",
				"committee_uid", m.CommitteeUID, "error", err)
		}
	}
	if end, found := revisionAt(revisions, windowEnd); found && end.Role != m.Role.Name {
		return false
	}
	if joined {
		return true
	}
	start, found := revisionAt(revisions, windowStart)
	switch {
	case !found:
		return dateInWindow(m.Role.StartDate, windowStart, windowEnd)
	case start.Role != m.Role.Name:
		return true
	default:
		return dateInWindow(start.StartDate, windowStart, windowEnd)
	}
}

// revisionAt returns the last revision written at or before t.
func revisionAt(revisions []port.CommitteeMemberRoleRevision, t time.Time) (port.CommitteeMemberRoleRevision, bool) {
	last, found := port.CommitteeMemberRoleRevision{}, false
	for _, rev := range revisions {
		if rev.At.After(t) {
			break
		}
		last, found = rev, true
	}
	return last, found
}

// dateInWindow reports whether a stored date ("2006-01-02", optionally followed by a time) is in the window.
func dateInWindow(value string, windowStart, windowEnd time.Time) bool {
	if len(value) < len(time.DateOnly) {
		return false
	}
	day := value[:len(time.DateOnly)]
	if _, err := time.Parse(time.DateOnly, day); err != nil {
		return false
	}
	return day >= windowStart.UTC().Format(time.DateOnly) && day <= windowEnd.UTC().Format(time.DateOnly)
}
