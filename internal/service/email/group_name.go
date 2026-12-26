// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package email

import "strings"

// GroupDisplayName returns the group's name followed by the word "group", unless
// the name already ends with that word.
func GroupDisplayName(name string) string {
	words := strings.Fields(name)
	if len(words) == 0 {
		return "group"
	}
	if strings.EqualFold(words[len(words)-1], "group") {
		return strings.TrimSpace(name)
	}
	return strings.TrimSpace(name) + " group"
}

// GroupLabel returns GroupDisplayName qualified by the owning project, when known.
func GroupLabel(name, projectName string) string {
	label := GroupDisplayName(name)
	if project := strings.TrimSpace(projectName); project != "" {
		label += " in " + project
	}
	return label
}

// GroupInviteName returns the resource name and type for a group invite.
// invite-service prints "<name> <type>", and other services filter accept events
// on the type, so the type stays "group" and the name is written to precede it:
// the project goes first (unless the name already has it) and a trailing "Group"
// is left to the type.
func GroupInviteName(groupName, projectName string) (name, resourceType string) {
	words := strings.Fields(groupName)
	if n := len(words); n > 0 && strings.EqualFold(words[n-1], "group") {
		words = words[:n-1]
	}
	name = strings.Join(words, " ")

	project := strings.TrimSpace(projectName)
	if project != "" && !strings.Contains(" "+strings.ToLower(name)+" ", " "+strings.ToLower(project)+" ") {
		name = strings.TrimSpace(project + " " + name)
	}
	if name == "" {
		// A group named just "Group" with no known project: printing its name
		// before the type would read "Group group".
		name = "new"
	}
	return name, "group"
}
