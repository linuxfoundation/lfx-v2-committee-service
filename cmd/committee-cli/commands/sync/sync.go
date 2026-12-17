// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package sync

import "github.com/linuxfoundation/lfx-v2-committee-service/cmd/committee-cli/commands"

// command is the "sync" command group.
type command struct{}

func (c *command) Name() string { return "sync" }

func (c *command) Help() string {
	return "reconcile committee data attributes against the source of truth in the KV store"
}

func (c *command) Subcommands() map[string]commands.Subcommand {
	return map[string]commands.Subcommand{
		"total-members-attribute":       &totalMembersAttributeSubcommand{},
		"member-project-attribute":      &memberProjectAttributeSubcommand{},
		"member-avatar-attribute":       &memberAvatarAttributeSubcommand{},
		"members-by-committee-index":    &membersByCommitteeIndexSubcommand{},
		"members-by-organization-index": &membersByOrganizationIndexSubcommand{},
		"members-by-email-index":        &membersByEmailIndexSubcommand{},
		"promote-email-only-members":    &promoteEmailOnlyMembersSubcommand{},
		"members-by-username-index":     &membersByUsernameIndexSubcommand{},
		"reindex-invites":               &reindexInvitesSubcommand{},
		"reindex-applications":          &reindexApplicationsSubcommand{},
		"reindex-settings":              &reindexSettingsSubcommand{},
		"reindex-committee-access":      &reindexCommitteeAccessSubcommand{},
		"repair-settings-index":         &repairSettingsIndexSubcommand{},
		"document-audit-users":          &documentAuditUsersSubcommand{},
		"member-data-issues":            &memberDataIssuesSubcommand{},
		"member-cdp-org-id":             &memberCDPOrgIDSubcommand{},
		"backfill-weekly-brief-index":   &backfillWeeklyBriefIndexSubcommand{},
		"committee-fields":              &committeeFieldsSubcommand{},
		"v1-audit-history-import":       &v1AuditHistoryImportSubcommand{},
	}
}

// NewCommand creates the sync command group.
func NewCommand() commands.Command {
	return &command{}
}
