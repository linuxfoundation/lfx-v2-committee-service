-- Copyright The Linux Foundation and each contributor to LFX.
-- SPDX-License-Identifier: MIT

-- +goose Up
-- +goose StatementBegin

-- model.CommitteeApplication.OrganizationSupplied: true when the submission payload
-- included an organization object at all, even one that trimmed/sanitized away to
-- nothing usable. Without this column the postgres/dual-pg stores reload it as false,
-- so a supplied-but-unusable organization silently reads back as "never supplied" and
-- ApproveApplication seeds the individual sentinel instead of rejecting it.
ALTER TABLE committee_applications
    ADD COLUMN organization_supplied BOOLEAN NOT NULL DEFAULT false;

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
ALTER TABLE committee_applications DROP COLUMN IF EXISTS organization_supplied;
-- +goose StatementEnd
