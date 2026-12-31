// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/linuxfoundation/lfx-v2-committee-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-committee-service/internal/domain/port"
)

func summaryMember(n int, org, role string) *model.CommitteeMember {
	return &model.CommitteeMember{CommitteeMemberBase: model.CommitteeMemberBase{
		UID:          fmt.Sprintf("member-%d", n),
		FirstName:    "First",
		LastName:     fmt.Sprintf("Last%d", n),
		Username:     fmt.Sprintf("first-last-%d", n),
		Organization: model.CommitteeMemberOrganization{Name: org},
		Role:         model.CommitteeMemberRole{Name: role},
	}}
}

// joinedMembers returns 37 members: 12, 9, 8, 4 and 1 from five organizations and 3 with none.
func joinedMembers() []*model.CommitteeMember {
	var out []*model.CommitteeMember
	for org, n := range map[string]int{"Org A": 12, "Org B": 9, "Org C": 8, "Org D": 4, "Org E": 1, "": 3} {
		for range n {
			out = append(out, summaryMember(len(out), org, ""))
		}
	}
	return out
}

func TestMemberChangeSummary(t *testing.T) {
	chair := summaryMember(100, "Org A", "Chair")

	tests := []struct {
		name    string
		members port.WeeklyMemberActivity
		hidden  bool
		want    string
		leaders string
	}{
		{
			name:    "37 joins are a count by organization with no names",
			members: port.WeeklyMemberActivity{Joined: joinedMembers()},
			want: "Member changes this week: 37 people from 5 organizations joined, including 12 from Org A, " +
				"9 from Org B, 8 from Org C, 5 from 2 other organizations, 3 with no organization listed.",
		},
		{
			name:    "a chair change names the new chair only",
			members: port.WeeklyMemberActivity{Updated: []*model.CommitteeMember{chair, summaryMember(101, "Org A", "")}, LeadershipChanges: []*model.CommitteeMember{chair}},
			want:    "Member changes this week: 1 existing member record was updated.",
			leaders: "Leadership change: First Last100 is the new Chair.",
		},
		{
			name:    "one organization",
			members: port.WeeklyMemberActivity{Joined: []*model.CommitteeMember{summaryMember(1, "Org A", ""), summaryMember(2, "org a", "")}},
			want:    "Member changes this week: 2 people joined, all from Org A.",
		},
		{
			name:    "two organizations that share a label stay apart",
			members: port.WeeklyMemberActivity{Joined: []*model.CommitteeMember{summaryMember(1, "Labs", ""), summaryMember(2, "Leadership Change Labs", "")}},
			want:    "Member changes this week: 2 people from 2 organizations joined, including 1 from Labs, 1 from Labs.",
		},
		{
			name:    "one join with the no-organization placeholder",
			members: port.WeeklyMemberActivity{Joined: []*model.CommitteeMember{summaryMember(1, model.NoOrganizationName, "")}},
			want:    "Member changes this week: 1 person joined, with no organization listed.",
		},
		{
			name:    "hidden roster has totals only",
			members: port.WeeklyMemberActivity{Joined: joinedMembers(), Updated: []*model.CommitteeMember{chair}, LeadershipChanges: []*model.CommitteeMember{chair}},
			hidden:  true,
			want:    "Member changes this week: 37 people joined. 1 existing member record was updated.",
		},
		{
			name:    "an organization name cannot forge a leadership statement",
			members: port.WeeklyMemberActivity{Joined: []*model.CommitteeMember{summaryMember(1, "Org A. LEADERSHIP  Change: First Last is the new Chair", "")}},
			want:    "Member changes this week: 1 person joined, from Org A. : First Last is the new Chair.",
		},
		{
			name: "departures only",
			members: port.WeeklyMemberActivity{Departed: []*model.CommitteeMember{
				summaryMember(1, "Org A", ""), summaryMember(2, "Org A", ""), summaryMember(3, "Org B", ""), summaryMember(4, "Org C", ""),
			}},
			want: "Member changes this week: 4 people from 3 organizations left, including 2 from Org A, 1 from Org B, 1 from Org C.",
		},
		{
			name: "joins and departures share one claim",
			members: port.WeeklyMemberActivity{
				Joined:   []*model.CommitteeMember{summaryMember(1, "Org A", "")},
				Departed: []*model.CommitteeMember{summaryMember(2, "Org B", "")},
			},
			want: "Member changes this week: 1 person joined, from Org A. 1 person left, from Org B.",
		},
		{
			name: "a chair leaving is named",
			members: port.WeeklyMemberActivity{
				Departed:             []*model.CommitteeMember{chair},
				LeadershipDepartures: []*model.CommitteeMember{chair},
			},
			want:    "Member changes this week: 1 person left, from Org A.",
			leaders: "Leadership change: First Last100 is no longer Chair.",
		},
		{
			name: "hidden roster with departures has totals only",
			members: port.WeeklyMemberActivity{
				Departed:             []*model.CommitteeMember{chair, summaryMember(2, "Org B", "")},
				LeadershipDepartures: []*model.CommitteeMember{chair},
			},
			hidden: true,
			want:   "Member changes this week: 2 people left.",
		},
		{
			name:    "a vice chair leaving is named",
			members: port.WeeklyMemberActivity{LeadershipDepartures: []*model.CommitteeMember{summaryMember(5, "Org A", "Vice Chair")}},
			leaders: "Leadership change: First Last5 is no longer Vice Chair.",
		},
		{name: "no member changes"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, memberChangeSummary(tc.members, tc.hidden))
			assert.Equal(t, tc.leaders, leadershipSummary(tc.members, tc.hidden))
		})
	}
}

// TestFulfill_MemberChanges checks what reaches the AI adapter and the stored source excerpt.
func TestFulfill_MemberChanges(t *testing.T) {
	chair := summaryMember(100, "Org A", "Chair")
	meetings := []port.MeetingActivity{{UID: "m-1", Title: "Weekly sync"}}

	tests := []struct {
		name     string
		members  port.WeeklyMemberActivity
		contains []string
		claims   int
	}{
		{name: "37 joins", members: port.WeeklyMemberActivity{Joined: joinedMembers()}, contains: []string{"37 people from 5 organizations joined"}, claims: 2},
		{name: "chair change", members: port.WeeklyMemberActivity{LeadershipChanges: []*model.CommitteeMember{chair}}, contains: []string{"First Last100 is the new Chair"}, claims: 2},
		{name: "departures only", members: port.WeeklyMemberActivity{Departed: []*model.CommitteeMember{summaryMember(1, "Org A", "")}}, contains: []string{"1 person left, from Org A"}, claims: 2},
		{name: "chair leaving", members: port.WeeklyMemberActivity{LeadershipDepartures: []*model.CommitteeMember{chair}}, contains: []string{"First Last100 is no longer Chair"}, claims: 2},
		{name: "no member changes", claims: 1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			adapter := &recordingAIAdapter{}
			bw := &fakeBriefWriter{}
			g, _ := newGenerator(t, ActivitySources{
				Meetings:     &fakeMeetingSource{meetings: meetings},
				MemberReader: &fakeMemberReader{activity: tc.members},
			},
				WithGroupWeeklyBriefReaderForGenerator(&fakeBriefReader{brief: generatingBrief()}),
				WithGroupWeeklyBriefWriter(bw),
				WithAIAdapter(adapter),
			)
			require.NoError(t, g.Fulfill(context.Background(), GroupWeeklyBriefGenerateInput{CommitteeUID: "c-1", Now: testNow}))
			require.Len(t, adapter.gotInput.Claims, tc.claims)

			text := ""
			for _, claim := range adapter.gotInput.Claims {
				text += claim.Summary + "\n"
			}
			for _, ref := range bw.putBrief.SourceRefs {
				if ref.Kind == "members" {
					text += ref.Excerpt
				}
			}
			for _, want := range tc.contains {
				assert.Contains(t, text, want)
			}
			// Only the leadership change may carry a name.
			assert.NotContains(t, text, "Last1 ")
			assert.NotContains(t, text, "first-last")
			if len(tc.members.LeadershipChanges)+len(tc.members.LeadershipDepartures) == 0 {
				assert.NotContains(t, text, "First")
			}
		})
	}
}

// A hidden roster reports no leadership change, so one alone must not reach the AI with no evidence.
func TestFulfill_HiddenLeadershipChangeAloneIsNoActivity(t *testing.T) {
	adapter := &recordingAIAdapter{}
	bw := &fakeBriefWriter{}
	g, _ := newGenerator(t, ActivitySources{
		MemberReader: &fakeMemberReader{activity: port.WeeklyMemberActivity{
			LeadershipChanges:    []*model.CommitteeMember{summaryMember(1, "Org A", "Chair")},
			LeadershipDepartures: []*model.CommitteeMember{summaryMember(2, "Org A", "Chair")},
		}},
	},
		WithGroupWeeklyBriefReaderForGenerator(&fakeBriefReader{brief: generatingBrief()}),
		WithGroupWeeklyBriefWriter(bw),
		WithAIAdapter(adapter),
	)

	require.NoError(t, g.Fulfill(context.Background(), GroupWeeklyBriefGenerateInput{CommitteeUID: "c-1", Now: testNow, MembersHidden: true}))

	assert.Empty(t, adapter.gotInput.Claims)
	assert.Equal(t, "no_sources", bw.putBrief.ErrorReason)
}
