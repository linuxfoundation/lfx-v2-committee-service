// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package port

import (
	"context"

	"github.com/linuxfoundation/lfx-v2-committee-service/internal/domain/model"
)

// CommitteeMemberReader provides access to committee member reading operations
type CommitteeMemberReader interface {
	// GetMember retrieves a committee member by committee UID and member UID
	GetMember(ctx context.Context, uid string) (*model.CommitteeMember, uint64, error)
	// GetMemberRevision retrieves the revision number for a committee member
	GetMemberRevision(ctx context.Context, uid string) (uint64, error)
	// ListMembersByCommittee retrieves all members for a given committee UID using the secondary index.
	ListMembersByCommittee(ctx context.Context, committeeUID string) ([]*model.CommitteeMember, error)
	// ListMembersByOrganization retrieves all members held by an organization (by the SFID on
	// committee_member.organization.id) using the by-organization secondary index (Org Lens, LFXV2-1865).
	ListMembersByOrganization(ctx context.Context, orgSFID string) ([]*model.CommitteeMember, error)
	// ListAllMembers retrieves every member across all committees via a full bucket scan.
	// This is intended only for backfill/repair operations that must read all members
	// independently of the secondary index.
	ListAllMembers(ctx context.Context) ([]*model.CommitteeMember, error)
	// EachMember streams every committee member to fn one at a time via a full bucket scan, without
	// materializing the whole set in memory — for best-effort backfill/repair over large buckets. A
	// per-member read error is logged and skipped rather than aborting the scan or being reported back
	// to the caller; iteration stops and returns the first error fn returns. Use EachMemberStrict
	// instead when a partial scan must not be mistaken for a complete one.
	EachMember(ctx context.Context, fn func(*model.CommitteeMember) error) error
	// EachMemberStrict behaves like EachMember, except a per-member read error — while still logged and
	// skipped during iteration, same as EachMember — is aggregated and reported back as the returned
	// error once the scan completes, so a caller that only checks the returned error (e.g. "report
	// board-seats") cannot mistake a partial scan for a complete one.
	EachMemberStrict(ctx context.Context, fn func(*model.CommitteeMember) error) error
	// EachCommitteeMemberStrict streams the members of one committee to fn, read through the same
	// by-committee secondary index as ListMembersByCommittee, with EachMemberStrict's contract: a
	// member that cannot be read is logged and skipped during iteration and reported back as an
	// aggregated error once the iteration completes, and the first error fn returns stops it. A backend
	// may instead fail the stream at the first member it cannot read (PostgreSQL does), so the members
	// fn sees after a failed read can differ between backends; either way an incomplete read returns an
	// error. A member that is gone (its index entry outlived it) is not a failed read. A member missing
	// from the index is not seen.
	EachCommitteeMemberStrict(ctx context.Context, committeeUID string, fn func(*model.CommitteeMember) error) error
	// ListMembersByEmail retrieves all committee members whose normalized email matches the given
	// address, using the by-email secondary index. The email is normalized (TrimSpace+ToLower) and
	// SHA-256-hashed before the scan.
	ListMembersByEmail(ctx context.Context, email string) ([]*model.CommitteeMember, error)
	// ListMembersByUsername retrieves all committee members whose normalized username matches the
	// given LFID, using the by-username secondary index. The username is normalized
	// (TrimSpace+ToLower) and SHA-256-hashed before the scan.
	ListMembersByUsername(ctx context.Context, username string) ([]*model.CommitteeMember, error)
}
