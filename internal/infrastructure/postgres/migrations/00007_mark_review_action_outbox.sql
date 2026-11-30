-- Copyright The Linux Foundation and each contributor to LFX.
-- SPDX-License-Identifier: MIT

-- +goose Up
ALTER TABLE committee_audit_outbox
    ADD COLUMN IF NOT EXISTS review_action boolean NOT NULL DEFAULT false;

-- +goose Down
-- Retained outbox records and their review-action provenance must survive rollback.
SELECT 1;
