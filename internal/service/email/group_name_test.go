// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package email

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestGroupLabel(t *testing.T) {
	tests := []struct {
		name, group, project, want string
	}{
		{"plain name", "TSC", "Example Project", "TSC group in Example Project"},
		{"ends with Group", "Formation Group", "Example Project", "Formation Group in Example Project"},
		{"ends with group in lower case", "Formation group", "Example Project", "Formation group in Example Project"},
		{"ends with upper-case GROUP and spaces", "  WORKING GROUP ", "", "WORKING GROUP"},
		{"group only inside a word", "Workgroup", "", "Workgroup group"},
		{"Group not last", "Group Leads", "", "Group Leads group"},
		{"no project", "TSC", "  ", "TSC group"},
		{"trailing Committee is dropped", "TSC Committee", "Example Project", "TSC group in Example Project"},
		{"trailing committee in lower case", "Security committee", "", "Security group"},
		{"Committee not last", "Committee Leads", "", "Committee Leads group"},
		{"named Committee", "Committee", "", "group"},
		{"name already has the project", "Example Project TSC", "Example Project", "Example Project TSC group"},
		{"project followed by punctuation", "Example Project: Formation Group", "Example Project", "Example Project: Formation Group"},
		{"trailing Committee belongs to the project", "Example Committee", "Example Committee", "Example Committee group"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, GroupLabel(tt.group, tt.project))
		})
	}
}

func TestGroupInviteName(t *testing.T) {
	tests := []struct {
		name, group, project, wantName, wantType string
	}{
		{"plain name", "TSC", "Example Project", "Example Project TSC", "group"},
		{"trailing Group gives way to the type", "Formation Group", "Example Project", "Example Project Formation", "group"},
		{"name already has the project", "Example Project Formation Group", "example project", "Example Project Formation", "group"},
		{"project only inside a word", "Maintainers", "AI", "AI Maintainers", "group"},
		{"no project", "Working Group", "", "Working", "group"},
		{"named Group, with project", "Group", "Example Project", "Example Project", "group"},
		{"named Group, no project", "Group", "", "new", "group"},
		{"trailing Committee gives way to the type", "TSC Committee", "Example Project", "Example Project TSC", "group"},
		{"named Committee, no project", "Committee", "", "new", "group"},
		{"project ends in Group", "Formation", "Example Group", "Example Group Formation", "group"},
		{"project followed by punctuation", "Example Project: Formation Group", "Example Project", "Example Project: Formation", "group"},
		{"project in brackets", "Formation (Example Project)", "Example Project", "Formation (Example Project)", "group"},
		{"project ends in Committee", "Group", "Example Committee", "Example Committee", "group"},
		{"group named after a project ending in Committee", "Example Committee", "Example Committee", "Example Committee", "group"},
		{"group and project both named Committee", "Committee", "Committee", "Committee", "group"},
		{"project ends in Group, group named Group", "Group", "Example Group", "Example", "group"},
		{"name already has a project ending in Group", "Formation Example Group", "Example Group", "Formation Example", "group"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			name, resourceType := GroupInviteName(tt.group, tt.project)
			assert.Equal(t, tt.wantName, name)
			assert.Equal(t, tt.wantType, resourceType)
		})
	}
}

func TestRoleEmailDoesNotRepeatTheProject(t *testing.T) {
	subject, html, text, err := RenderCommitteeRoleNotification(CommitteeRoleNotificationData{
		InviterName:   "First Last",
		Role:          "Member",
		CommitteeName: "Example Project TSC",
		ProjectName:   "Example Project",
	})
	assert.NoError(t, err)
	assert.Equal(t, "First Last added you as a Member on the Example Project TSC group", subject)
	assert.Contains(t, html, "<strong>Example Project TSC group</strong> in LFX Self-Serve.")
	assert.Contains(t, text, "on the Example Project TSC group in LFX Self-Serve.")
}
