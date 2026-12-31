// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"cmp"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/linuxfoundation/lfx-v2-committee-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-committee-service/internal/domain/port"
)

const (
	// maxNamedOrganizations is how many organizations the member summary names; the rest are summed.
	maxNamedOrganizations = 3
	// maxMemberFieldLen bounds a member-supplied name or organization name in the summary.
	maxMemberFieldLen = 80
)

// memberChangeSummary renders the week's member changes as counts. Joins and departures are grouped by
// organization and other updates are a bare count. It names no individual. When membersHidden is true it
// carries totals only, with no organizations.
func memberChangeSummary(members port.WeeklyMemberActivity, membersHidden bool) string {
	var parts []string

	if len(members.Joined) > 0 {
		if membersHidden {
			parts = append(parts, countPeople(len(members.Joined))+" joined")
		} else {
			parts = append(parts, organizationSummary(members.Joined, "joined"))
		}
	}

	if len(members.Departed) > 0 {
		if membersHidden {
			parts = append(parts, countPeople(len(members.Departed))+" left")
		} else {
			parts = append(parts, organizationSummary(members.Departed, "left"))
		}
	}

	if n := otherUpdates(members, membersHidden); n == 1 {
		parts = append(parts, "1 existing member record was updated")
	} else if n > 1 {
		parts = append(parts, fmt.Sprintf("%d existing member records were updated", n))
	}

	if len(parts) == 0 {
		return ""
	}
	return "Member changes this week: " + strings.Join(parts, ". ") + "."
}

// leadershipSummary names the members who took a leadership role or left the group while holding one. It
// is kept apart from the counts, in a claim of its own, so that no organization name can pass for a
// leadership statement. It is empty when the roster is hidden.
func leadershipSummary(members port.WeeklyMemberActivity, membersHidden bool) string {
	if membersHidden {
		return ""
	}
	parts := make([]string, 0, len(members.LeadershipChanges)+len(members.LeadershipDepartures))
	add := func(changed []*model.CommitteeMember, wording string) {
		for _, m := range changed {
			label := memberLabel(m)
			if label == "a new member" {
				label = "a member whose name is not recorded"
			}
			parts = append(parts, fmt.Sprintf("Leadership change: %s %s %s.", memberField(label), wording, memberField(m.Role.Name)))
		}
	}
	add(members.LeadershipDepartures, "stepped down as")
	add(members.LeadershipChanges, "is the new")
	return strings.Join(parts, " ")
}

// reportableMemberCount is how many member changes the brief can say something about. A hidden roster
// reports no leadership change, so one alone is not activity.
func reportableMemberCount(members port.WeeklyMemberActivity, membersHidden bool) int {
	n := len(members.Joined) + len(members.Updated) + len(members.Departed)
	if !membersHidden {
		n += len(members.LeadershipChanges) + len(members.LeadershipDepartures)
	}
	return n
}

// otherUpdates counts the updated members that are not already reported as a leadership change.
func otherUpdates(members port.WeeklyMemberActivity, membersHidden bool) int {
	if membersHidden {
		return len(members.Updated)
	}
	named := make(map[*model.CommitteeMember]bool, len(members.LeadershipChanges))
	for _, m := range members.LeadershipChanges {
		named[m] = true
	}
	n := 0
	for _, m := range members.Updated {
		if !named[m] {
			n++
		}
	}
	return n
}

type organizationCount struct {
	key   string
	name  string
	count int
}

// organizationSummary renders joins or departures as a total grouped by organization; verb says which.
func organizationSummary(changed []*model.CommitteeMember, verb string) string {
	byName := map[string]*organizationCount{}
	none, total := 0, 0
	for _, m := range changed {
		if m == nil {
			continue
		}
		total++
		name := memberField(m.Organization.Name)
		if name == "" || m.Organization.IsNone() {
			none++
			continue
		}
		// Group on the whole name: the displayed one is cleaned and truncated, and two names can share it.
		key := strings.ToLower(strings.Join(strings.Fields(m.Organization.Name), " "))
		if byName[key] == nil {
			byName[key] = &organizationCount{key: key, name: name}
		}
		byName[key].count++
	}

	orgs := make([]organizationCount, 0, len(byName))
	for _, o := range byName {
		orgs = append(orgs, *o)
	}
	slices.SortFunc(orgs, func(a, b organizationCount) int {
		return cmp.Or(cmp.Compare(b.count, a.count), cmp.Compare(a.name, b.name), cmp.Compare(a.key, b.key))
	})

	if len(orgs) == 0 {
		return countPeople(total) + " " + verb + ", with no organization listed"
	}
	if len(orgs) == 1 && none == 0 {
		if total == 1 {
			return "1 person " + verb + ", from " + orgs[0].name
		}
		return fmt.Sprintf("%s %s, all from %s", countPeople(total), verb, orgs[0].name)
	}

	named := orgs[:min(len(orgs), maxNamedOrganizations)]
	details := make([]string, 0, len(named)+2)
	for _, o := range named {
		details = append(details, fmt.Sprintf("%d from %s", o.count, o.name))
	}
	if rest := orgs[len(named):]; len(rest) > 0 {
		sum := 0
		for _, o := range rest {
			sum += o.count
		}
		noun := "organizations"
		if len(rest) == 1 {
			noun = "organization"
		}
		details = append(details, fmt.Sprintf("%d from %d other %s", sum, len(rest), noun))
	}
	if none > 0 {
		details = append(details, fmt.Sprintf("%d with no organization listed", none))
	}

	head := countPeople(total)
	if len(orgs) > 1 {
		head += fmt.Sprintf(" from %d organizations", len(orgs))
	}
	return head + " " + verb + ", including " + strings.Join(details, ", ")
}

func countPeople(n int) string {
	if n == 1 {
		return "1 person"
	}
	return fmt.Sprintf("%d people", n)
}

// leadershipPhrase is the wording only leadershipSummary may write.
var leadershipPhrase = regexp.MustCompile(`(?i)leadership\s+change`)

// memberField makes member-supplied text safe to place in a claim: one line, no double quotes, no
// leadership wording, bounded.
func memberField(s string) string {
	s = leadershipPhrase.ReplaceAllString(strings.Join(strings.Fields(s), " "), "")
	s = strings.ReplaceAll(strings.TrimSpace(s), `"`, "'")
	return truncateRunes(s, maxMemberFieldLen)
}
