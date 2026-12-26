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
