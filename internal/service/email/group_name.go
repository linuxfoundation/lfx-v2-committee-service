// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package email

import (
	"slices"
	"strings"
	"unicode"
)

// GroupDisplayName returns the group's name followed by the word "group". A
// name that already ends with that word is left as it is, and a trailing
// "Committee" gives way to it ("TSC Committee" reads "TSC group") unless that
// word is part of the project's name.
func GroupDisplayName(name, projectName string) string {
	words := strings.Fields(name)
	if endsWith(words, "committee") && !endsWithProject(name, projectName) {
		words = words[:len(words)-1]
	}
	label := strings.Join(words, " ")
	switch {
	case label == "":
		return "group"
	case endsWith(words, "group"):
		return label
	default:
		return label + " group"
	}
}

// GroupLabel returns GroupDisplayName qualified by the owning project, when the
// project is known and the group's name does not already say it.
func GroupLabel(name, projectName string) string {
	label := GroupDisplayName(name, projectName)
	if project := projectQualifier(name, projectName); project != "" {
		label += " in " + project
	}
	return label
}

// GroupInviteName returns the resource name and type for a group invite.
// invite-service prints "<name> <type>", and other services filter accept events
// on the type, so the type stays "group" and the name is written to precede it:
// the project goes first (unless the group name already has it) and a trailing
// "Group" or "Committee" is left to the type.
func GroupInviteName(groupName, projectName string) (name, resourceType string) {
	words := strings.Fields(groupName)
	if endsWith(words, "group") || (endsWith(words, "committee") && !endsWithProject(groupName, projectName)) {
		words = words[:len(words)-1]
	}
	name = strings.Join(words, " ")

	project := strings.Join(strings.Fields(projectName), " ")
	switch {
	case project == "":
	case name == "":
		name = project
	case projectQualifier(groupName, project) != "":
		name = project + " " + name
	}

	// The project name can end in "Group" too, and the type already says it.
	if words = strings.Fields(name); endsWith(words, "group") {
		name = strings.Join(words[:len(words)-1], " ")
	}
	if name == "" {
		// A group named just "Group" or "Committee" with no known project:
		// printing its name before the type would read "Group group".
		name = "new"
	}
	return name, "group"
}

// projectQualifier returns the project name to print beside the group's name,
// or "" when it is unknown or the group's name already contains it.
func projectQualifier(groupName, projectName string) string {
	project := strings.TrimSpace(projectName)
	group, want := nameTokens(groupName), nameTokens(project)
	for i := 0; len(want) > 0 && i+len(want) <= len(group); i++ {
		if slices.Equal(group[i:i+len(want)], want) {
			return ""
		}
	}
	return project
}

// endsWithProject reports whether the group's name ends with the project's.
func endsWithProject(groupName, projectName string) bool {
	group, want := nameTokens(groupName), nameTokens(projectName)
	return len(want) > 0 && len(group) >= len(want) && slices.Equal(group[len(group)-len(want):], want)
}

// nameTokens splits a name into lower-case words, treating punctuation as a
// boundary so "Example Project: Formation" contains "Example Project".
func nameTokens(name string) []string {
	return strings.FieldsFunc(strings.ToLower(name), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && !unicode.IsMark(r)
	})
}

func endsWith(words []string, word string) bool {
	return len(words) > 0 && strings.EqualFold(words[len(words)-1], word)
}
