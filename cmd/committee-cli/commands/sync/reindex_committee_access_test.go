// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package sync

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/linuxfoundation/lfx-v2-committee-service/internal/domain/model"
	errs "github.com/linuxfoundation/lfx-v2-committee-service/pkg/errors"
	fgatypes "github.com/linuxfoundation/lfx-v2-fga-sync/pkg/types"
)

func TestReindexCommitteeAccess(t *testing.T) {
	reader := func() *mockReader {
		return &mockReader{
			uids: []string{"c-basic", "c-hidden", "c-no-settings"},
			bases: map[string]*model.CommitteeBase{
				"c-basic":       {UID: "c-basic", ProjectUID: "proj-1", Public: true},
				"c-hidden":      {UID: "c-hidden", ProjectUID: "proj-1", Public: true},
				"c-no-settings": {UID: "c-no-settings", ProjectUID: "proj-1"},
			},
			settings: map[string]*model.CommitteeSettings{
				"c-basic":  {UID: "c-basic", MemberVisibility: "basic_profile", Writers: []model.CommitteeUser{{Username: "first-last"}}},
				"c-hidden": {UID: "c-hidden", MemberVisibility: "hidden"},
			},
			settingsErr: map[string]error{
				"c-no-settings": errs.NewNotFound("committee settings not found"),
			},
		}
	}

	t.Run("publishes each committee's access message with its roster grants", func(t *testing.T) {
		pub := &mockPublisher{}
		err := (&reindexCommitteeAccessSubcommand{}).Run(context.Background(), newSettingsRC(reader(), pub, "--dry-run=false"))
		require.NoError(t, err)
		require.Equal(t, 3, pub.updateAccessCalls)

		byUID := map[string]fgatypes.GenericAccessData{}
		for _, raw := range pub.updateAccessMsgs {
			msg, ok := raw.(fgatypes.GenericFGAMessage)
			require.True(t, ok)
			assert.Equal(t, "committee", msg.ObjectType)
			assert.Equal(t, "update_access", msg.Operation)
			data, ok := msg.Data.(fgatypes.GenericAccessData)
			require.True(t, ok)
			byUID[data.UID] = data
		}

		basic := byUID["c-basic"]
		assert.Equal(t, []string{"committee:c-basic"}, basic.References["committee_for_member_roster_access"])
		assert.Equal(t, []string{"*"}, basic.Relations["roster_viewer"])
		assert.Equal(t, []string{"first-last"}, basic.Relations["writer"], "the full access state is republished")

		hidden := byUID["c-hidden"]
		assert.NotContains(t, hidden.References, "committee_for_member_roster_access")
		assert.NotContains(t, hidden.Relations, "roster_viewer")

		noSettings := byUID["c-no-settings"]
		assert.NotContains(t, noSettings.References, "committee_for_member_roster_access",
			"a committee without settings is published as a committee write does, with a hidden roster")
		assert.Equal(t, []string{"member"}, noSettings.ExcludeRelations)
	})

	t.Run("is a dry run by default", func(t *testing.T) {
		pub := &mockPublisher{}
		err := (&reindexCommitteeAccessSubcommand{}).Run(context.Background(), newSettingsRC(reader(), pub))
		require.NoError(t, err)
		assert.Zero(t, pub.updateAccessCalls)
	})

	t.Run("a single committee", func(t *testing.T) {
		pub := &mockPublisher{}
		err := (&reindexCommitteeAccessSubcommand{}).Run(context.Background(), newSettingsRC(reader(), pub, "--dry-run=false", "--committee-uid=c-hidden"))
		require.NoError(t, err)
		require.Equal(t, 1, pub.updateAccessCalls)
	})

	t.Run("a settings read failure skips the committee and fails the run", func(t *testing.T) {
		r := reader()
		r.settingsErr["c-hidden"] = errs.NewUnexpected("nats timeout")
		pub := &mockPublisher{}
		err := (&reindexCommitteeAccessSubcommand{}).Run(context.Background(), newSettingsRC(r, pub, "--dry-run=false"))
		require.Error(t, err)
		assert.Equal(t, 2, pub.updateAccessCalls, "no message for a committee whose settings could not be read")
	})

	t.Run("a publish failure fails the run", func(t *testing.T) {
		pub := &mockPublisher{accessErr: errs.NewUnexpected("nats down")}
		err := (&reindexCommitteeAccessSubcommand{}).Run(context.Background(), newSettingsRC(reader(), pub, "--dry-run=false"))
		require.Error(t, err)
	})
}
