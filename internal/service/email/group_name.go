// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package email

import "strings"

// GroupDisplayName returns the group's name followed by the word "group". A
// name that already ends with that word is left as it is, and a trailing
// "Committee" gives way to it: "TSC Committee" reads "TSC group".
func GroupDisplayName(name string) string {
	words := strings.Fields(name)
	if n := len(words); n > 0 && strings.EqualFold(words[n-1], "committee") {
		words = words[:n-1]
	}
	label := strings.Join(words, " ")
	if label == "" {
		return "group"
	}
	if strings.EqualFold(words[len(words)-1], "group") {
		return label
	}
	return label + " group"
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
// the project goes first (unless the group name already has it) and any trailing
// "Group" or "Committee" is left to the type.
func GroupInviteName(groupName, projectName string) (name, resourceType string) {
	full := strings.Join(strings.Fields(groupName), " ")

	project := strings.Join(strings.Fields(projectName), " ")
	if project != "" && !strings.Contains(" "+strings.ToLower(full)+" ", " "+strings.ToLower(project)+" ") {
		full = project + " " + full
	}

	// Trim the composed name, not only the group's: the project name can end
	// with either word too.
	words := strings.Fields(full)
	for n := len(words); n > 0 && (strings.EqualFold(words[n-1], "group") || strings.EqualFold(words[n-1], "committee")); n = len(words) {
		words = words[:n-1]
	}
	if len(words) == 0 {
		// A group named just "Group" or "Committee" with no known project:
		// printing its name before the type would read "Group group".
		return "new", "group"
	}
	return strings.Join(words, " "), "group"
}
