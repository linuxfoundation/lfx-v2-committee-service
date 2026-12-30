// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package nats

import (
	"context"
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
		// A member changed since the window may have held a leadership role during it.
		if m.CreatedAt.After(windowEnd) || (!isLeadershipRole(m.Role.Name) && !m.UpdatedAt.After(windowEnd)) {
			continue
		}
		change, err := r.leadershipChange(ctx, m, createdIn, windowStart, windowEnd)
		if err != nil {
			return port.WeeklyMemberActivity{}, err
		}
		if change != nil {
			out.LeadershipChanges = append(out.LeadershipChanges, change)
		}
	}
	return out, nil
}

// leadershipRoles are the committee roles whose holders the brief names when they change.
var leadershipRoles = []string{"Chair", "Vice Chair"}

func isLeadershipRole(role string) bool {
	return slices.Contains(leadershipRoles, role)
}

// leadershipChange returns the member, with the role it held at the window end, when that is a leadership
// role it took during the window: it joined with it, or the stored revisions show another role at the
// window start. A role already held then is a change only when its start date, as recorded at the time,
// falls in the window, so a renewed term is not announced. A role that starts after the window belongs to a
// later week. Without stored revisions, the current role and its start date decide. A failed history read
// is returned, so the brief is retried rather than written from a guess.
func (r *CommitteeWeeklyMemberReader) leadershipChange(ctx context.Context, m *model.CommitteeMember, joined bool, windowStart, windowEnd time.Time) (*model.CommitteeMember, error) {
	var revisions []port.CommitteeMemberRoleRevision
	if r.history != nil {
		var err error
		if revisions, err = r.history.MemberRoleHistory(ctx, m.UID); err != nil {
			return nil, err
		}
	}

	held := m.Role
	// A record untouched since the window still says what was held then, even if its stored revisions lag
	// behind it. One changed since is read from the revision at the window end.
	if end, found := revisionAt(revisions, windowEnd); found && m.UpdatedAt.After(windowEnd) {
		held = model.CommitteeMemberRole{Name: end.Role, StartDate: end.StartDate}
	}
	if !isLeadershipRole(held.Name) || startsAfter(held.StartDate, windowEnd) {
		return nil, nil
	}

	took := joined
	if !took {
		start, found := revisionAt(revisions, windowStart)
		switch {
		case !found:
			took = dateInWindow(held.StartDate, windowStart, windowEnd)
		case start.Role != held.Name:
			took = true
		default:
			took = dateInWindow(start.StartDate, windowStart, windowEnd)
		}
	}
	switch {
	case !took:
		return nil, nil
	case held.Name == m.Role.Name:
		return m, nil
	}
	then := *m
	then.Role = held
	return &then, nil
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

// dateInWindow reports whether a stored date is in the window.
func dateInWindow(value string, windowStart, windowEnd time.Time) bool {
	day := storedDay(value)
	return day != "" && day >= windowStart.UTC().Format(time.DateOnly) && day <= windowEnd.UTC().Format(time.DateOnly)
}

// startsAfter reports whether a stored date is later than the window.
func startsAfter(value string, windowEnd time.Time) bool {
	day := storedDay(value)
	return day != "" && day > windowEnd.UTC().Format(time.DateOnly)
}

// storedDay returns the day of a stored date ("2006-01-02", optionally followed by a time), or "".
func storedDay(value string) string {
	if len(value) < len(time.DateOnly) {
		return ""
	}
	day := value[:len(time.DateOnly)]
	if _, err := time.Parse(time.DateOnly, day); err != nil {
		return ""
	}
	return day
}
