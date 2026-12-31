// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package nats

import (
	"context"
	"slices"
	"strings"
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
	departures   port.CommitteeMemberDepartureReader
}

// NewCommitteeWeeklyMemberReader builds the live reader from any
// port.CommitteeMemberReader. In production this is the NATS storage adapter;
// tests can pass a stub directly. history may be nil, when the store keeps no
// revisions; leadership changes are then read from the role start date alone.
// departures may be nil for the same reason; removals are then not reported.
func NewCommitteeWeeklyMemberReader(r port.CommitteeMemberReader, history port.CommitteeMemberRoleHistoryReader, departures port.CommitteeMemberDepartureReader) *CommitteeWeeklyMemberReader {
	return &CommitteeWeeklyMemberReader{memberReader: r, history: history, departures: departures}
}

// ListMemberActivityForWindow returns the joined / updated member sets for the
// committee within [windowStart, windowEnd].
//
//   - "Joined" = created_at within window
//   - "Updated" = updated_at within window AND created_at outside window
//     (avoids double-counting joins)
//   - "LeadershipChanges" = holds a leadership role it took during the window
//   - "Departed" = removed within window; see addDepartures for net zero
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
	if err := r.addDepartures(ctx, committeeUID, windowStart, windowEnd, &out); err != nil {
		return port.WeeklyMemberActivity{}, err
	}
	return out, nil
}

// addDepartures adds the members removed during the window. A person, matched by email or else username,
// is net zero when they both joined and left in it: a record created and removed in the window is not
// counted, and one removed and added again drops out of both Joined and Departed. A leadership role held
// at removal is reported once per person, including one taken in the window, except when the record was
// removed within correctionWindow of its creation. A person added back with the same role is not reported
// as leaving it, and not as new in it either when they already held it at the window start.
func (r *CommitteeWeeklyMemberReader) addDepartures(ctx context.Context, committeeUID string, windowStart, windowEnd time.Time, out *port.WeeklyMemberActivity) error {
	if r.departures == nil {
		return nil
	}
	departures, err := r.departures.ListMemberDepartures(ctx, committeeUID, windowStart)
	if err != nil {
		return err
	}

	rejoined := map[string]*model.CommitteeMember{}
	for _, m := range out.Joined {
		if id := personKey(m); id != "" {
			rejoined[id] = m
		}
	}
	netZero := map[*model.CommitteeMember]bool{}
	unchanged := map[string]bool{} // UIDs of records that only restore a role held at the window start
	reported := map[string]bool{}  // person and role already reported as left
	for _, d := range departures {
		m := d.Member
		if d.At.After(windowEnd) {
			continue
		}
		back := rejoined[personKey(m)]
		sameRole := back != nil && back.Role.Name == m.Role.Name
		createdIn := !m.CreatedAt.Before(windowStart)
		if createdIn {
			// Joined and left in the window: counted in neither.
		} else if back != nil {
			netZero[back] = true
		} else {
			out.Departed = append(out.Departed, m)
		}
		if !isLeadershipRole(m.Role.Name) || startsAfter(m.Role.StartDate, windowEnd) {
			continue
		}
		if sameRole {
			held, err := r.heldAtStart(ctx, m, windowStart)
			if err != nil {
				return err
			}
			if held {
				unchanged[back.UID] = true
			}
			continue
		}
		if createdIn && d.At.Sub(m.CreatedAt) < correctionWindow {
			continue
		}
		if id := personKey(m); id != "" {
			key := id + "|" + m.Role.Name
			if reported[key] {
				continue
			}
			reported[key] = true
		}
		out.LeadershipDepartures = append(out.LeadershipDepartures, m)
	}

	out.Joined = slices.DeleteFunc(out.Joined, func(m *model.CommitteeMember) bool { return netZero[m] })
	// Matched by UID: a leadership change may be a copy carrying the role held at the window end.
	out.LeadershipChanges = slices.DeleteFunc(out.LeadershipChanges, func(m *model.CommitteeMember) bool { return unchanged[m.UID] })
	return nil
}

// heldAtStart says whether a record already held its current role when the window started. Without a
// retained revision from then, a record older than the window is taken to have held it.
func (r *CommitteeWeeklyMemberReader) heldAtStart(ctx context.Context, m *model.CommitteeMember, windowStart time.Time) (bool, error) {
	if !m.CreatedAt.Before(windowStart) {
		return false, nil
	}
	if r.history == nil {
		return true, nil
	}
	revisions, err := r.history.MemberRoleHistory(ctx, m.UID)
	if err != nil {
		return false, err
	}
	start, found := revisionAt(revisions, windowStart)
	return !found || start.Role == m.Role.Name, nil
}

// personKey identifies the person behind a member record across removal and re-adding, or is "".
func personKey(m *model.CommitteeMember) string {
	if email := strings.ToLower(strings.TrimSpace(m.Email)); email != "" {
		return "email:" + email
	}
	if username := strings.ToLower(strings.TrimSpace(m.Username)); username != "" {
		return "username:" + username
	}
	return ""
}

// correctionWindow is how soon after its creation a removed record is taken for a mistake or a rolled-back
// write, not for someone leaving a role.
const correctionWindow = time.Minute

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
