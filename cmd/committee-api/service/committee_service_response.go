// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"strings"

	committeeservice "github.com/linuxfoundation/lfx-v2-committee-service/gen/committee_service"
	"github.com/linuxfoundation/lfx-v2-committee-service/internal/domain/model"
)

// convertPayloadToDomain converts GOA payload to domain model
func (s *committeeServicesrvc) convertPayloadToDomain(p *committeeservice.CreateCommitteePayload) *model.Committee {
	// Convert payload to domain - split into Base and Settings
	base := s.convertPayloadToBase(p)
	settings := s.convertPayloadToSettings(p)

	request := &model.Committee{
		CommitteeBase:     base,
		CommitteeSettings: settings,
	}

	return request
}

// convertPayloadToBase converts GOA payload to CommitteeBase domain model
func (s *committeeServicesrvc) convertPayloadToBase(p *committeeservice.CreateCommitteePayload) model.CommitteeBase {
	// Check for nil payload to avoid panic
	if p == nil {
		return model.CommitteeBase{}
	}

	base := model.CommitteeBase{
		Name:            p.Name,
		Category:        p.Category,
		ProjectUID:      p.ProjectUID,
		EnableVoting:    p.EnableVoting,
		SSOGroupEnabled: p.SsoGroupEnabled,
		RequiresReview:  p.RequiresReview,
		Public:          p.Public,
	}

	// Handle Description with nil check
	if p.Description != nil {
		base.Description = *p.Description
	}

	// Handle DisplayName with nil check
	if p.DisplayName != nil {
		base.DisplayName = *p.DisplayName
	}

	// Handle Website (already a pointer, safe to assign directly)
	base.Website = p.Website
	base.MailingList = p.MailingList
	base.ChatChannel = p.ChatChannel

	// Handle ParentUID (already a pointer, safe to assign directly)
	base.ParentUID = p.ParentUID

	// Handle Repository (already a pointer, safe to assign directly)
	base.Repository = p.Repository
	base.Scope = p.Scope
	base.Deliverables = p.Deliverables

	// Handle KeyDates if present
	base.KeyDates = convertPayloadKeyDatesToModel(p.KeyDates)

	// Handle ExternalSources if present
	base.ExternalSources = convertPayloadExternalSourcesToModel(p.ExternalSources)

	// Handle Charter (URL only -- version/updated_at/updated_by are stamped server-side, see Create)
	// url is required in CharterWriteType, so it's always present once Charter itself is present.
	if p.Charter != nil {
		base.Charter = &model.Charter{URL: p.Charter.URL}
	}

	// Handle calendar if present
	if p.Calendar != nil {
		base.Calendar = model.Calendar{
			Public: p.Calendar.Public,
		}

	}

	base.JoinMode = p.JoinMode

	return base
}

// convertPayloadToSettings converts GOA payload to CommitteeSettings domain model
func (s *committeeServicesrvc) convertPayloadToSettings(p *committeeservice.CreateCommitteePayload) *model.CommitteeSettings {
	settings := &model.CommitteeSettings{
		BusinessEmailRequired:         p.BusinessEmailRequired,
		ChatWebhookURL:                p.ChatWebhookURL,
		Writers:                       convertPayloadUsersToModel(p.Writers, nil),
		Auditors:                      convertPayloadUsersToModel(p.Auditors, nil),
		ShowMeetingAttendees:          p.ShowMeetingAttendees,
		MembersCanViewSocialListening: p.MembersCanViewSocialListening,
		MemberVisibility:              p.MemberVisibility,
	}

	return settings
}

// convertPayloadToUpdateBase converts GOA UpdateCommitteeBasePayload to CommitteeBase domain model
func (s *committeeServicesrvc) convertPayloadToUpdateBase(p *committeeservice.UpdateCommitteeBasePayload) *model.Committee {
	// Check for nil payload to avoid panic
	if p == nil || p.UID == nil {
		return &model.Committee{}
	}

	base := model.CommitteeBase{
		UID:             *p.UID, // UID is required for updates
		Name:            p.Name,
		ProjectUID:      p.ProjectUID,
		Category:        p.Category,
		EnableVoting:    p.EnableVoting,
		SSOGroupEnabled: p.SsoGroupEnabled,
		RequiresReview:  p.RequiresReview,
		Public:          p.Public,
	}

	// Handle Description with nil check
	if p.Description != nil {
		base.Description = *p.Description
	}

	// Handle DisplayName with nil check
	if p.DisplayName != nil {
		base.DisplayName = *p.DisplayName
	}

	// Handle Website (already a pointer, safe to assign directly)
	base.Website = p.Website
	base.MailingList = p.MailingList
	base.ChatChannel = p.ChatChannel

	// Handle ParentUID (already a pointer, safe to assign directly)
	base.ParentUID = p.ParentUID

	// Handle Repository (already a pointer, safe to assign directly)
	base.Repository = p.Repository
	base.Scope = p.Scope
	base.Deliverables = p.Deliverables

	// Handle KeyDates if present
	base.KeyDates = convertPayloadKeyDatesToModel(p.KeyDates)

	// Handle ExternalSources if present
	base.ExternalSources = convertPayloadExternalSourcesToModel(p.ExternalSources)

	// Handle Charter (URL only -- comparison against existing + stamping happens in
	// mergeCommitteeData, since only there is the prior version/updated_at/updated_by known)
	// url is required in CharterWriteType, so it's always present once Charter itself is present.
	if p.Charter != nil {
		base.Charter = &model.Charter{URL: p.Charter.URL}
	}

	base.JoinMode = p.JoinMode

	// Handle calendar if present
	if p.Calendar != nil {
		base.Calendar = model.Calendar{
			Public: p.Calendar.Public,
		}
	}

	// Create committee with base data only (no settings for base update)
	committee := &model.Committee{
		CommitteeBase:     base,
		CommitteeSettings: nil, // Settings are not updated in base update
	}

	return committee
}

// convertPayloadKeyDatesToModel converts GOA KeyDate payloads to domain KeyDates.
func convertPayloadKeyDatesToModel(dates []*committeeservice.KeyDate) []model.KeyDate {
	if dates == nil {
		return nil
	}

	result := make([]model.KeyDate, 0, len(dates))
	for _, d := range dates {
		if d == nil {
			continue
		}

		result = append(result, model.KeyDate{
			Date:  d.Date,
			Label: d.Label,
		})
	}

	return result
}

// convertModelKeyDatesToResponse converts domain KeyDates to GOA response KeyDates.
func convertModelKeyDatesToResponse(dates []model.KeyDate) []*committeeservice.KeyDate {
	if dates == nil {
		return nil
	}

	result := make([]*committeeservice.KeyDate, 0, len(dates))
	for _, d := range dates {
		result = append(result, &committeeservice.KeyDate{
			Date:  d.Date,
			Label: d.Label,
		})
	}

	return result
}

// convertPayloadExternalSourcesToModel converts GOA ExternalSource payloads to domain ExternalSources.
func convertPayloadExternalSourcesToModel(sources []*committeeservice.ExternalSource) []model.ExternalSource {
	if sources == nil {
		return nil
	}

	result := make([]model.ExternalSource, 0, len(sources))
	for _, src := range sources {
		if src == nil {
			continue
		}

		entry := model.ExternalSource{
			Provider:   src.Provider,
			EntityType: src.EntityType,
			Label:      src.Label,
			URL:        src.URL,
		}

		if src.ExternalID != nil {
			entry.ExternalID = *src.ExternalID
		}
		if src.ExternalCategory != nil {
			entry.ExternalCategory = *src.ExternalCategory
		}
		if src.ExternalRegion != nil {
			entry.ExternalRegion = *src.ExternalRegion
		}
		if src.ExternalEventCategory != nil {
			entry.ExternalEventCategory = *src.ExternalEventCategory
		}

		result = append(result, entry)
	}

	return result
}

// convertModelExternalSourcesToResponse converts domain ExternalSources to GOA response ExternalSources.
func convertModelExternalSourcesToResponse(sources []model.ExternalSource) []*committeeservice.ExternalSource {
	if sources == nil {
		return nil
	}

	result := make([]*committeeservice.ExternalSource, 0, len(sources))
	for _, src := range sources {
		entry := &committeeservice.ExternalSource{
			Provider:   src.Provider,
			EntityType: src.EntityType,
			Label:      src.Label,
			URL:        src.URL,
		}

		if src.ExternalID != "" {
			entry.ExternalID = &src.ExternalID
		}
		if src.ExternalCategory != "" {
			entry.ExternalCategory = &src.ExternalCategory
		}
		if src.ExternalRegion != "" {
			entry.ExternalRegion = &src.ExternalRegion
		}
		if src.ExternalEventCategory != "" {
			entry.ExternalEventCategory = &src.ExternalEventCategory
		}

		result = append(result, entry)
	}

	return result
}

// convertModelCharterToResponse converts a domain Charter to the GOA response Charter.
func convertModelCharterToResponse(charter *model.Charter) *committeeservice.Charter {
	if charter == nil {
		return nil
	}

	result := &committeeservice.Charter{
		URL:       charter.URL,
		Version:   charter.Version,
		UpdatedAt: charter.UpdatedAt.Format("2006-01-02T15:04:05Z07:00"),
	}
	result.UpdatedBy = committeeUserToGoaPublicAuditUser(charter.UpdatedBy)

	return result
}

// convertPayloadToUpdateSettings converts GOA UpdateCommitteeSettingsPayload to CommitteeSettings domain model.
// existing, when non-nil, is used to seed each writer/auditor entry so stored identity fields
// are preserved across PUT requests without the client having to send them.
func (s *committeeServicesrvc) convertPayloadToUpdateSettings(p *committeeservice.UpdateCommitteeSettingsPayload, existing *model.CommitteeSettings) *model.CommitteeSettings {
	// Check for nil payload to avoid panic
	if p == nil {
		return &model.CommitteeSettings{}
	}

	var existingWriters, existingAuditors []model.CommitteeUser
	if existing != nil {
		existingWriters = existing.Writers
		existingAuditors = existing.Auditors
	}

	settings := &model.CommitteeSettings{
		UID:                           *p.UID, // UID is required for updates
		BusinessEmailRequired:         p.BusinessEmailRequired,
		ChatWebhookURL:                p.ChatWebhookURL,
		LastReviewedAt:                p.LastReviewedAt,
		LastReviewedBy:                p.LastReviewedBy,
		Writers:                       convertPayloadUsersToModel(p.Writers, existingWriters),
		Auditors:                      convertPayloadUsersToModel(p.Auditors, existingAuditors),
		ShowMeetingAttendees:          p.ShowMeetingAttendees,
		MembersCanViewSocialListening: p.MembersCanViewSocialListening,
		MemberVisibility:              p.MemberVisibility,
	}

	return settings
}

func (s *committeeServicesrvc) convertDomainToFullResponse(response *model.Committee) *committeeservice.CommitteeFullWithReadonlyAttributes {
	if response == nil {
		return nil
	}

	result := &committeeservice.CommitteeFullWithReadonlyAttributes{
		UID:             &response.CommitteeBase.UID,
		ProjectUID:      &response.ProjectUID,
		Name:            &response.Name,
		Category:        &response.Category,
		EnableVoting:    response.EnableVoting,
		SsoGroupEnabled: response.SSOGroupEnabled,
		RequiresReview:  response.RequiresReview,
		Public:          response.Public,
		JoinMode:        response.JoinMode,
	}

	// Only set optional fields if they have values
	if response.Description != "" {
		result.Description = &response.Description
	}
	if response.Website != nil && *response.Website != "" {
		result.Website = response.Website
	}
	if response.MailingList != nil && *response.MailingList != "" {
		result.MailingList = response.MailingList
	}
	result.HasMailingList = response.HasMailingList
	if response.ChatChannel != nil && *response.ChatChannel != "" {
		result.ChatChannel = response.ChatChannel
	}
	if response.DisplayName != "" {
		result.DisplayName = &response.DisplayName
	}
	if response.ParentUID != nil && *response.ParentUID != "" {
		result.ParentUID = response.ParentUID
	}
	if response.Repository != nil && *response.Repository != "" {
		result.Repository = response.Repository
	}
	result.Scope = response.Scope
	result.Deliverables = response.Deliverables
	result.KeyDates = convertModelKeyDatesToResponse(response.KeyDates)
	result.ExternalSources = convertModelExternalSourcesToResponse(response.ExternalSources)
	result.Charter = convertModelCharterToResponse(response.Charter)
	if response.SSOGroupName != "" {
		result.SsoGroupName = &response.SSOGroupName
	}
	if response.TotalMembers > 0 {
		result.TotalMembers = &response.TotalMembers
	}
	if response.TotalVotingRepos > 0 {
		result.TotalVotingRepos = &response.TotalVotingRepos
	}

	// Handle Calendar mapping
	result.Calendar = &struct {
		Public bool
	}{
		Public: response.Calendar.Public,
	}

	// Include settings data if available
	if response.CommitteeSettings != nil {
		result.BusinessEmailRequired = response.BusinessEmailRequired
		if response.LastReviewedAt != nil && *response.LastReviewedAt != "" {
			result.LastReviewedAt = response.LastReviewedAt
		}
		if response.LastReviewedBy != nil && *response.LastReviewedBy != "" {
			result.LastReviewedBy = response.LastReviewedBy
		}
		if response.Writers != nil {
			result.Writers = convertModelUsersToResponse(response.Writers)
		}
		if response.Auditors != nil {
			result.Auditors = convertModelUsersToResponse(response.Auditors)
		}

		result.ShowMeetingAttendees = response.ShowMeetingAttendees
		result.MembersCanViewSocialListening = response.MembersCanViewSocialListening
		result.MemberVisibility = response.MemberVisibility
	}

	return result
}

// convertBaseToResponse converts domain CommitteeBase to GOA response type
func (s *committeeServicesrvc) convertBaseToResponse(base *model.CommitteeBase) *committeeservice.CommitteeBaseWithReadonlyAttributes {
	if base == nil {
		return nil
	}

	result := &committeeservice.CommitteeBaseWithReadonlyAttributes{
		UID:             &base.UID,
		ProjectUID:      &base.ProjectUID,
		Name:            &base.Name,
		Category:        &base.Category,
		EnableVoting:    base.EnableVoting,
		SsoGroupEnabled: base.SSOGroupEnabled,
		RequiresReview:  base.RequiresReview,
		Public:          base.Public,
		JoinMode:        base.JoinMode,
	}

	// Only set optional fields if they have values
	if base.ProjectName != "" {
		result.ProjectName = &base.ProjectName
	}
	if base.Description != "" {
		result.Description = &base.Description
	}
	if base.Website != nil && *base.Website != "" {
		result.Website = base.Website
	}
	if base.MailingList != nil && *base.MailingList != "" {
		result.MailingList = base.MailingList
	}
	result.HasMailingList = base.HasMailingList
	if base.ChatChannel != nil && *base.ChatChannel != "" {
		result.ChatChannel = base.ChatChannel
	}
	if base.DisplayName != "" {
		result.DisplayName = &base.DisplayName
	}
	if base.ParentUID != nil && *base.ParentUID != "" {
		result.ParentUID = base.ParentUID
	}
	if base.Repository != nil && *base.Repository != "" {
		result.Repository = base.Repository
	}
	result.Scope = base.Scope
	result.Deliverables = base.Deliverables
	result.KeyDates = convertModelKeyDatesToResponse(base.KeyDates)
	result.ExternalSources = convertModelExternalSourcesToResponse(base.ExternalSources)
	result.Charter = convertModelCharterToResponse(base.Charter)
	if base.SSOGroupName != "" {
		result.SsoGroupName = &base.SSOGroupName
	}
	if base.TotalMembers > 0 {
		result.TotalMembers = &base.TotalMembers
	}
	if base.TotalVotingRepos > 0 {
		result.TotalVotingRepos = &base.TotalVotingRepos
	}

	// Handle Calendar mapping
	result.Calendar = &struct {
		Public bool
	}{
		Public: base.Calendar.Public,
	}

	return result
}

// convertSettingsToResponse converts domain CommitteeSettings to GOA response type
func (s *committeeServicesrvc) convertSettingsToResponse(settings *model.CommitteeSettings) *committeeservice.CommitteeSettingsWithReadonlyAttributes {
	if settings == nil {
		return nil
	}

	result := &committeeservice.CommitteeSettingsWithReadonlyAttributes{
		UID:                           &settings.UID,
		BusinessEmailRequired:         settings.BusinessEmailRequired,
		ShowMeetingAttendees:          settings.ShowMeetingAttendees,
		MembersCanViewSocialListening: settings.MembersCanViewSocialListening,
		MemberVisibility:              settings.MemberVisibility,
	}

	// Only set optional fields if they have values
	if settings.LastReviewedAt != nil && *settings.LastReviewedAt != "" {
		result.LastReviewedAt = settings.LastReviewedAt
	}
	if settings.LastReviewedBy != nil && *settings.LastReviewedBy != "" {
		result.LastReviewedBy = settings.LastReviewedBy
	}

	// Convert timestamps to strings if they exist
	if !settings.CreatedAt.IsZero() {
		createdAt := settings.CreatedAt.Format("2006-01-02T15:04:05Z07:00")
		result.CreatedAt = &createdAt
	}

	if !settings.UpdatedAt.IsZero() {
		updatedAt := settings.UpdatedAt.Format("2006-01-02T15:04:05Z07:00")
		result.UpdatedAt = &updatedAt
	}

	result.Writers = convertModelUsersToResponse(settings.Writers)
	result.Auditors = convertModelUsersToResponse(settings.Auditors)

	result.HasChatWebhook = settings.ChatWebhookURL != nil && *settings.ChatWebhookURL != ""

	return result
}

// convertMemberPayloadToDomain converts GOA CreateCommitteeMemberPayload to domain model
func (s *committeeServicesrvc) convertMemberPayloadToDomain(p *committeeservice.CreateCommitteeMemberPayload) *model.CommitteeMember {
	// Check for nil payload to avoid panic
	if p == nil {
		return &model.CommitteeMember{}
	}

	member := &model.CommitteeMember{
		CommitteeMemberBase: model.CommitteeMemberBase{
			CommitteeUID: p.UID,
			Email:        p.Email,
			AppointedBy:  p.AppointedBy,
			Status:       p.Status,
		},
		SkipNotification: p.SkipNotification,
	}

	// Handle Username with nil check
	if p.Username != nil {
		member.Username = *p.Username
	}

	// Handle FirstName with nil check
	if p.FirstName != nil {
		member.FirstName = *p.FirstName
	}

	// Handle LastName with nil check
	if p.LastName != nil {
		member.LastName = *p.LastName
	}

	// Handle JobTitle with nil check
	if p.JobTitle != nil {
		member.JobTitle = *p.JobTitle
	}

	// Handle LinkedinProfile with nil check
	if p.LinkedinProfile != nil {
		member.LinkedInProfile = *p.LinkedinProfile
	}

	// Handle Role if present
	if p.Role != nil {
		member.Role = model.CommitteeMemberRole{
			Name: p.Role.Name,
		}
		if p.Role.StartDate != nil {
			member.Role.StartDate = *p.Role.StartDate
		}
		if p.Role.EndDate != nil {
			member.Role.EndDate = *p.Role.EndDate
		}
	}

	// Handle Voting if present
	if p.Voting != nil {
		member.Voting = model.CommitteeMemberVotingInfo{
			Status: p.Voting.Status,
		}
		if p.Voting.StartDate != nil {
			member.Voting.StartDate = *p.Voting.StartDate
		}
		if p.Voting.EndDate != nil {
			member.Voting.EndDate = *p.Voting.EndDate
		}
	}

	// Handle Organization if present. OrganizationSupplied is set from the raw presence of the
	// field, before the id/name/website values below are read, so a payload that supplies an
	// organization object with empty or whitespace-only fields is still distinguished from one
	// that omits organization entirely (see CommitteeMember.OrganizationSupplied).
	if p.Organization != nil {
		member.OrganizationSupplied = true
		if p.Organization.ID != nil {
			member.Organization.ID = *p.Organization.ID
		}
		if p.Organization.Name != nil {
			member.Organization.Name = *p.Organization.Name
		}
		if p.Organization.Website != nil {
			member.Organization.Website = *p.Organization.Website
		}
	}

	return member
}

// convertBulkMemberRowToDomain converts one bulk create row through the single create converter,
// so a bulk row maps to the domain exactly as the same body sent to create-committee-member would.
func (s *committeeServicesrvc) convertBulkMemberRowToDomain(uid string, skipNotification bool, row *committeeservice.CommitteeMemberBulkCreateRow) *model.CommitteeMember {
	if row == nil {
		return nil
	}
	return s.convertMemberPayloadToDomain(&committeeservice.CreateCommitteeMemberPayload{
		SkipNotification: skipNotification,
		UID:              uid,
		Username:         row.Username,
		Email:            row.Email,
		FirstName:        row.FirstName,
		LastName:         row.LastName,
		JobTitle:         row.JobTitle,
		LinkedinProfile:  row.LinkedinProfile,
		Role:             row.Role,
		AppointedBy:      row.AppointedBy,
		Status:           row.Status,
		Voting:           row.Voting,
		Organization:     row.Organization,
	})
}

// convertBulkMemberResultsToResponse converts bulk row outcomes to the GOA result and counts them.
func (s *committeeServicesrvc) convertBulkMemberResultsToResponse(results []*model.BulkMemberResult) *committeeservice.CommitteeMemberBulkCreateResult {
	res := &committeeservice.CommitteeMemberBulkCreateResult{
		Results: make([]*committeeservice.CommitteeMemberBulkCreateRowResult, 0, len(results)),
	}
	for _, r := range results {
		if r == nil {
			continue
		}
		row := &committeeservice.CommitteeMemberBulkCreateRowResult{
			Index:     r.Index,
			Email:     r.Email,
			Status:    string(r.Status),
			Retryable: r.Retryable,
		}
		if r.Reason != "" {
			reason := string(r.Reason)
			row.Reason = &reason
		}
		if r.Message != "" {
			message := r.Message
			row.Message = &message
		}
		if r.MemberUID != "" {
			memberUID := r.MemberUID
			row.MemberUID = &memberUID
		}
		switch r.Status {
		case model.BulkMemberAdded:
			res.Added++
			if r.Member != nil {
				row.Member = s.convertMemberDomainToFullResponse(r.Member)
			}
		case model.BulkMemberSkipped:
			res.Skipped++
		default:
			res.Failed++
		}
		res.Results = append(res.Results, row)
	}
	return res
}

// convertPayloadToUpdateMember converts GOA UpdateCommitteeMemberPayload to domain model
func (s *committeeServicesrvc) convertPayloadToUpdateMember(p *committeeservice.UpdateCommitteeMemberPayload) *model.CommitteeMember {
	// Check for nil payload to avoid panic
	if p == nil {
		return &model.CommitteeMember{}
	}

	member := &model.CommitteeMember{
		CommitteeMemberBase: model.CommitteeMemberBase{
			UID:          p.MemberUID, // Member UID is required for updates
			CommitteeUID: p.UID,       // Committee UID from path parameter
			Email:        p.Email,
			AppointedBy:  p.AppointedBy,
			Status:       p.Status,
		},
	}

	// Handle Username with nil check
	if p.Username != nil {
		member.Username = *p.Username
	}

	// Handle FirstName with nil check
	if p.FirstName != nil {
		member.FirstName = *p.FirstName
	}

	// Handle LastName with nil check
	if p.LastName != nil {
		member.LastName = *p.LastName
	}

	// Handle JobTitle with nil check
	if p.JobTitle != nil {
		member.JobTitle = *p.JobTitle
	}

	// Handle LinkedinProfile with nil check
	if p.LinkedinProfile != nil {
		member.LinkedInProfile = *p.LinkedinProfile
	}

	// Handle Role if present
	if p.Role != nil {
		member.Role = model.CommitteeMemberRole{
			Name: p.Role.Name,
		}
		if p.Role.StartDate != nil {
			member.Role.StartDate = *p.Role.StartDate
		}
		if p.Role.EndDate != nil {
			member.Role.EndDate = *p.Role.EndDate
		}
	}

	// Handle Voting if present
	if p.Voting != nil {
		member.Voting = model.CommitteeMemberVotingInfo{
			Status: p.Voting.Status,
		}
		if p.Voting.StartDate != nil {
			member.Voting.StartDate = *p.Voting.StartDate
		}
		if p.Voting.EndDate != nil {
			member.Voting.EndDate = *p.Voting.EndDate
		}
	}

	// Handle Organization if present. OrganizationSupplied is set from the raw presence of the
	// field, before the id/name/website values below are read, so a payload that supplies an
	// organization object with empty or whitespace-only fields is still distinguished from one
	// that omits organization entirely (see CommitteeMember.OrganizationSupplied).
	if p.Organization != nil {
		member.OrganizationSupplied = true
		if p.Organization.ID != nil {
			member.Organization.ID = *p.Organization.ID
		}
		if p.Organization.Name != nil {
			member.Organization.Name = *p.Organization.Name
		}
		if p.Organization.Website != nil {
			member.Organization.Website = *p.Organization.Website
		}
	}

	return member
}

// convertMemberDomainToFullResponse converts domain CommitteeMember to GOA response type
func (s *committeeServicesrvc) convertMemberDomainToFullResponse(member *model.CommitteeMember) *committeeservice.CommitteeMemberFullWithReadonlyAttributes {
	if member == nil {
		return nil
	}

	result := &committeeservice.CommitteeMemberFullWithReadonlyAttributes{
		CommitteeUID: &member.CommitteeUID,
		UID:          &member.UID,
		Email:        &member.Email,
		AppointedBy:  member.AppointedBy,
		Status:       member.Status,
	}

	// Only set optional fields if they have values
	if member.Username != "" {
		result.Username = &member.Username
	}
	if member.FirstName != "" {
		result.FirstName = &member.FirstName
	}
	if member.LastName != "" {
		result.LastName = &member.LastName
	}
	if member.JobTitle != "" {
		result.JobTitle = &member.JobTitle
	}
	if member.LinkedInProfile != "" {
		result.LinkedinProfile = &member.LinkedInProfile
	}
	if member.CommitteeName != "" {
		result.CommitteeName = &member.CommitteeName
	}
	if member.CommitteeCategory != "" {
		result.CommitteeCategory = &member.CommitteeCategory
	}

	// Handle Role mapping - only include if role has meaningful data
	if member.Role.Name != "" {
		role := &struct {
			Name      string
			StartDate *string
			EndDate   *string
		}{
			Name: member.Role.Name,
		}
		if member.Role.StartDate != "" {
			role.StartDate = &member.Role.StartDate
		}
		if member.Role.EndDate != "" {
			role.EndDate = &member.Role.EndDate
		}
		result.Role = role
	}

	// Handle Voting mapping - only include if voting has meaningful data
	if member.Voting.Status != "" {
		voting := &struct {
			Status    string
			StartDate *string
			EndDate   *string
		}{
			Status: member.Voting.Status,
		}
		if member.Voting.StartDate != "" {
			voting.StartDate = &member.Voting.StartDate
		}
		if member.Voting.EndDate != "" {
			voting.EndDate = &member.Voting.EndDate
		}
		result.Voting = voting
	}

	// Handle Organization mapping - only include if organization has meaningful data
	if member.Organization.ID != "" || member.Organization.Name != "" || member.Organization.Website != "" {
		org := &struct {
			ID      *string
			Name    *string
			Website *string
		}{}
		if member.Organization.ID != "" {
			org.ID = &member.Organization.ID
		}
		if member.Organization.Name != "" {
			org.Name = &member.Organization.Name
		}
		if member.Organization.Website != "" {
			org.Website = &member.Organization.Website
		}
		result.Organization = org
	}

	// Data issues are read as stored; a read never recomputes them.
	if len(member.DataIssues) > 0 {
		result.DataIssues = append([]string(nil), member.DataIssues...)
	}

	// Convert timestamps to strings if they exist
	if !member.CreatedAt.IsZero() {
		createdAt := member.CreatedAt.Format("2006-01-02T15:04:05Z07:00")
		result.CreatedAt = &createdAt
	}

	if !member.UpdatedAt.IsZero() {
		updatedAt := member.UpdatedAt.Format("2006-01-02T15:04:05Z07:00")
		result.UpdatedAt = &updatedAt
	}

	return result
}

func (s *committeeServicesrvc) convertInviteDomainToResponse(invite *model.CommitteeInvite) *committeeservice.CommitteeInviteWithReadonlyAttributes {
	if invite == nil {
		return nil
	}
	result := &committeeservice.CommitteeInviteWithReadonlyAttributes{
		UID:          &invite.UID,
		CommitteeUID: &invite.CommitteeUID,
		InviteeEmail: &invite.InviteeEmail,
		Status:       invite.Status,
	}
	if invite.CommitteeName != "" {
		result.CommitteeName = &invite.CommitteeName
	}
	result.OrganizationRequired = &invite.OrganizationRequired
	if invite.Role != "" {
		result.Role = &invite.Role
	}
	if invite.Organization != nil {
		org := invite.Organization
		if org.ID != "" || org.Name != "" || org.Website != "" {
			orgResp := &struct {
				ID      *string
				Name    *string
				Website *string
			}{}
			if org.ID != "" {
				orgResp.ID = &org.ID
			}
			if org.Name != "" {
				orgResp.Name = &org.Name
			}
			if org.Website != "" {
				orgResp.Website = &org.Website
			}
			result.Organization = orgResp
		}
	}
	if invite.Inviter != nil {
		inviter := invite.Inviter
		// Emit an inviter object only when at least one field is populated, so an all-empty
		// inviter never surfaces as an empty object.
		if inviter.Name != "" || inviter.Username != "" || inviter.Email != "" || inviter.Avatar != "" {
			result.Inviter = convertModelUserToResponse(*inviter)
		}
	}
	if !invite.ExpiresAt.IsZero() {
		expiresAt := invite.ExpiresAt.Format("2006-01-02T15:04:05Z07:00")
		result.ExpiresAt = &expiresAt
	}
	if !invite.CreatedAt.IsZero() {
		createdAt := invite.CreatedAt.Format("2006-01-02T15:04:05Z07:00")
		result.CreatedAt = &createdAt
	}
	return result
}

// convertPayloadUsersToModel converts Goa payload user objects to domain model CommitteeUser slice.
// Returns nil when users is nil (field omitted by caller) and an empty non-nil slice when users
// is an explicit empty array, preserving the caller's intent to clear the list.
//
// existing, when provided, seeds each incoming user with the stored record matched by normalized
// identity key (username for LFID users, lowercased-trimmed email for non-LFID users).
// Incoming API fields are overlaid on top of the seeded values.
func convertPayloadUsersToModel(users []*committeeservice.CommitteeUser, existing []model.CommitteeUser) []model.CommitteeUser {
	if users == nil {
		return nil
	}
	if len(users) == 0 {
		return []model.CommitteeUser{}
	}

	existingByKey := make(map[string]model.CommitteeUser, len(existing))
	for _, u := range existing {
		if key := userIdentityKey(u.Username, u.Email); key != "" {
			existingByKey[key] = u
		}
	}

	result := make([]model.CommitteeUser, 0, len(users))
	for _, u := range users {
		if u == nil {
			continue
		}
		hasUsername := u.Username != nil && strings.TrimSpace(*u.Username) != ""
		hasEmail := u.Email != nil && strings.TrimSpace(*u.Email) != ""
		if !hasUsername && !hasEmail {
			continue
		}
		// Seed from the existing stored record so read-only fields are preserved.
		var cu model.CommitteeUser
		if key := userIdentityKey(ptrStr(u.Username), ptrStr(u.Email)); key != "" {
			cu = existingByKey[key]
		}
		// Overlay fields the API is allowed to set.
		if u.Avatar != nil {
			cu.Avatar = *u.Avatar
		}
		if u.Email != nil {
			cu.Email = strings.TrimSpace(*u.Email)
		}
		if u.Name != nil {
			cu.Name = *u.Name
		}
		if hasUsername {
			cu.Username = strings.TrimSpace(*u.Username)
		}
		result = append(result, cu)
	}
	return result
}

// userIdentityKey returns a normalized identity key for matching users across lists.
// LFID users are keyed by username; non-LFID users fall back to lowercased-trimmed email.
func userIdentityKey(username, email string) string {
	if u := strings.TrimSpace(username); u != "" {
		return "username:" + strings.ToLower(u)
	}
	if e := strings.ToLower(strings.TrimSpace(email)); e != "" {
		return "email:" + e
	}
	return ""
}

// ptrStr safely dereferences a *string, returning "" for nil.
func ptrStr(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// convertModelUserToResponse projects a single domain CommitteeUser to its Goa response type,
// emitting only non-empty fields as pointers. Shared by the slice converter and the invite
// inviter mapping so the empty-string guards live in one place.
func convertModelUserToResponse(u model.CommitteeUser) *committeeservice.CommitteeUser {
	cu := &committeeservice.CommitteeUser{}
	if u.Avatar != "" {
		cu.Avatar = &u.Avatar
	}
	if u.Email != "" {
		cu.Email = &u.Email
	}
	if u.Name != "" {
		cu.Name = &u.Name
	}
	if u.Username != "" {
		cu.Username = &u.Username
	}
	return cu
}

// convertModelUsersToResponse converts domain model CommitteeUser slice to Goa response type.
// Returns nil when users is nil so that omitted fields are not serialized as empty arrays.
func convertModelUsersToResponse(users []model.CommitteeUser) []*committeeservice.CommitteeUser {
	if users == nil {
		return nil
	}
	result := make([]*committeeservice.CommitteeUser, 0, len(users))
	for _, u := range users {
		result = append(result, convertModelUserToResponse(u))
	}
	return result
}

func (s *committeeServicesrvc) convertApplicationDomainToResponse(app *model.CommitteeApplication) *committeeservice.CommitteeApplicationWithReadonlyAttributes {
	if app == nil {
		return nil
	}
	result := &committeeservice.CommitteeApplicationWithReadonlyAttributes{
		UID:          &app.UID,
		CommitteeUID: &app.CommitteeUID,
		Status:       app.Status,
	}
	if app.ApplicantEmail != "" {
		result.ApplicantEmail = &app.ApplicantEmail
	}
	if app.Message != "" {
		result.Message = &app.Message
	}
	if app.ReviewerNotes != "" {
		result.ReviewerNotes = &app.ReviewerNotes
	}
	if !app.CreatedAt.IsZero() {
		createdAt := app.CreatedAt.Format("2006-01-02T15:04:05Z07:00")
		result.CreatedAt = &createdAt
	}
	if app.Organization != nil {
		orgID := app.Organization.ID
		orgName := app.Organization.Name
		var orgWebsite *string
		if w := app.Organization.Website; w != "" {
			orgWebsite = &w
		}
		result.Organization = &struct {
			ID      *string
			Name    *string
			Website *string
		}{
			ID:      &orgID,
			Name:    &orgName,
			Website: orgWebsite,
		}
	}
	return result
}
