// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	committeeservice "github.com/linuxfoundation/lfx-v2-committee-service/gen/committee_service"
	"github.com/linuxfoundation/lfx-v2-committee-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-committee-service/pkg/constants"
	errs "github.com/linuxfoundation/lfx-v2-committee-service/pkg/errors"
)

// myMembershipsReaderStub overrides stubCommitteeReader's ListMembersByUsername and GetBase so
// TestListMyCommitteeMemberships can drive the username scan and the committee existence check;
// every other method keeps stubCommitteeReader's "not used" panic.
type myMembershipsReaderStub struct {
	*stubCommitteeReader
	members       []*model.CommitteeMember
	membersErr    error
	usernames     []string
	committeeErrs map[string]error
	baseUIDs      []string
}

func (r *myMembershipsReaderStub) ListMembersByUsername(_ context.Context, username string) ([]*model.CommitteeMember, error) {
	r.usernames = append(r.usernames, username)
	return r.members, r.membersErr
}

func (r *myMembershipsReaderStub) GetBase(_ context.Context, uid string) (*model.CommitteeBase, uint64, error) {
	r.baseUIDs = append(r.baseUIDs, uid)
	if err := r.committeeErrs[uid]; err != nil {
		return nil, 0, err
	}
	return &model.CommitteeBase{UID: uid}, 1, nil
}

func TestListMyCommitteeMemberships(t *testing.T) {
	member := func(uid, committeeUID string) *model.CommitteeMember {
		return &model.CommitteeMember{CommitteeMemberBase: model.CommitteeMemberBase{
			UID:          uid,
			CommitteeUID: committeeUID,
			Username:     "first-last",
			Email:        "first.last@example.com",
			FirstName:    "First",
			LastName:     "Last",
		}}
	}

	tests := []struct {
		name          string
		principal     any
		reader        *myMembershipsReaderStub
		expectedError string
		expectedUIDs  []string
		expectedBases []string
	}{
		{
			name:      "returns the caller's member records, checking each committee once",
			principal: "first-last",
			reader: &myMembershipsReaderStub{members: []*model.CommitteeMember{
				member("member-1", "committee-1"),
				member("member-2", "committee-2"),
				member("member-3", "committee-1"),
			}},
			expectedUIDs:  []string{"member-1", "member-2", "member-3"},
			expectedBases: []string{"committee-1", "committee-2"},
		},
		{
			name:      "leaves out records whose committee was deleted",
			principal: "first-last",
			reader: &myMembershipsReaderStub{
				members: []*model.CommitteeMember{
					member("member-1", "committee-1"),
					member("member-2", "committee-gone"),
				},
				committeeErrs: map[string]error{"committee-gone": errs.NewNotFound("committee not found")},
			},
			expectedUIDs:  []string{"member-1"},
			expectedBases: []string{"committee-1", "committee-gone"},
		},
		{
			name:          "no memberships returns an empty slice",
			principal:     "first-last",
			reader:        &myMembershipsReaderStub{},
			expectedUIDs:  []string{},
			expectedBases: nil,
		},
		{
			name:      "a committee lookup failure other than not found is returned",
			principal: "first-last",
			reader: &myMembershipsReaderStub{
				members:       []*model.CommitteeMember{member("member-1", "committee-1")},
				committeeErrs: map[string]error{"committee-1": errs.NewServiceUnavailable("storage unavailable")},
			},
			expectedError: "storage unavailable",
		},
		{
			name:          "a member scan failure is returned",
			principal:     "first-last",
			reader:        &myMembershipsReaderStub{membersErr: errs.NewUnexpected("storage unavailable", nil)},
			expectedError: "storage unavailable",
		},
		{
			name:          "an anonymous caller is refused before any read",
			principal:     "_anonymous",
			reader:        &myMembershipsReaderStub{},
			expectedError: "signed-in user",
		},
		{
			name:          "a machine caller is refused before any read",
			principal:     "service-client@clients",
			reader:        &myMembershipsReaderStub{},
			expectedError: "signed-in user",
		},
		{
			name:          "a missing principal is refused before any read",
			principal:     nil,
			reader:        &myMembershipsReaderStub{},
			expectedError: "signed-in user",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			svc := &committeeServicesrvc{committeeReaderOrchestrator: tt.reader}
			ctx := context.Background()
			if tt.principal != nil {
				ctx = context.WithValue(ctx, constants.PrincipalContextID, tt.principal)
			}

			res, err := svc.ListMyCommitteeMemberships(ctx, &committeeservice.ListMyCommitteeMembershipsPayload{})

			if tt.expectedError != "" {
				assertGoaErrContains(t, err, tt.expectedError)
				if tt.expectedError == "signed-in user" {
					var forbidden *committeeservice.ForbiddenError
					require.ErrorAs(t, err, &forbidden)
					assert.Empty(t, tt.reader.usernames, "no member read for a caller without a user identity")
				}
				return
			}

			require.NoError(t, err)
			assert.Equal(t, []string{"first-last"}, tt.reader.usernames, "the scan uses the token's principal")
			assert.Equal(t, tt.expectedBases, tt.reader.baseUIDs)
			require.NotNil(t, res)
			uids := make([]string, 0, len(res))
			for _, m := range res {
				uids = append(uids, *m.UID)
				assert.Equal(t, "first.last@example.com", *m.Email, "the caller reads their own full record")
			}
			assert.Equal(t, tt.expectedUIDs, uids)
		})
	}
}
