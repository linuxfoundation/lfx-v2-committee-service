// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"strings"

	"github.com/linuxfoundation/lfx-v2-committee-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-committee-service/pkg/utils"
)

func organizationHasData(org model.CommitteeMemberOrganization) bool {
	return org.ID != "" || org.Name != "" || org.Website != ""
}

// organizationOmitsStoredID reports whether an update payload's organization, sent with no id, names
// the stored organization: the stored member has an id, and the trimmed name and website both equal
// the stored ones. A nil name or website counts as empty.
func organizationOmitsStoredID(name, website *string, stored model.CommitteeMemberOrganization) bool {
	if strings.TrimSpace(stored.ID) == "" {
		return false
	}
	var payloadName, payloadWebsite string
	if name != nil {
		payloadName = *name
	}
	if website != nil {
		payloadWebsite = *website
	}
	return strings.TrimSpace(payloadName) == strings.TrimSpace(stored.Name) &&
		strings.TrimSpace(payloadWebsite) == strings.TrimSpace(stored.Website)
}

func organizationPtrFromFields(id, name, website *string) *model.CommitteeMemberOrganization {
	org := organizationFromOptionalFields(id, name, website)
	if !organizationHasData(org) {
		return nil
	}
	return &org
}

func inviteOrganizationValue(invite *model.CommitteeInvite) model.CommitteeMemberOrganization {
	if invite == nil || invite.Organization == nil {
		return model.CommitteeMemberOrganization{}
	}
	return *invite.Organization
}

func organizationFromOptionalFields(id, name, website *string) model.CommitteeMemberOrganization {
	var org model.CommitteeMemberOrganization
	if id != nil {
		org.ID = strings.TrimSpace(*id)
	}
	if name != nil {
		org.Name = strings.TrimSpace(*name)
	}
	if website != nil {
		org.Website = strings.TrimSpace(*website)
	}
	normalizeMemberOrganization(&org)
	return org
}

func normalizeMemberOrganization(org *model.CommitteeMemberOrganization) {
	if org == nil {
		return
	}
	org.ID = utils.NormalizeAccountSFID(org.ID)
	org.Name = strings.TrimSpace(org.Name)
	org.Website = strings.TrimSpace(org.Website)
}

// acceptInviteOrganization selects the organization for member creation on invite accept.
// The stored invite organization is only used as a fallback when the accept payload omits
// an organization object entirely (supplied == false). When the payload supplies an
// organization object — even one whose fields are all empty or whitespace-only — that
// payload value is used as-is, so a supplied-but-blank organization is never silently
// replaced by the invite's own organization; it is left for validateOrganizationFields'
// OrganizationSupplied check to reject on org-gated committees.
func acceptInviteOrganization(invite *model.CommitteeInvite, supplied bool, id, name, website *string) model.CommitteeMemberOrganization {
	if !supplied {
		return inviteOrganizationValue(invite)
	}
	return organizationFromOptionalFields(id, name, website)
}
