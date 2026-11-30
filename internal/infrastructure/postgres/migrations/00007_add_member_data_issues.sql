-- Copyright The Linux Foundation and each contributor to LFX.
-- SPDX-License-Identifier: MIT

-- +goose Up
-- +goose StatementBegin

-- model.CommitteeMember.DataIssues: the data issue codes computed on the last
-- member write (organization_missing, organization_not_member,
-- voting_status_missing). Empty until the member is next written or
-- `committee-cli sync member-data-issues` backfills it.
ALTER TABLE committee_members
    ADD COLUMN data_issues TEXT[] NOT NULL DEFAULT '{}';

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
ALTER TABLE committee_members DROP COLUMN IF EXISTS data_issues;
-- +goose StatementEnd
