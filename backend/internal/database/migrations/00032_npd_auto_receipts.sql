-- +goose Up
-- Automatic self-employed (FNS 'Мой налог' / НПД) receipt tracking and token persistence.

ALTER TABLE payment_transactions
    ADD COLUMN IF NOT EXISTS npd_receipt_uuid VARCHAR(64) NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS npd_receipt_url VARCHAR(512) NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS npd_receipt_status VARCHAR(24) NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS npd_receipt_error TEXT NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS npd_receipt_at TIMESTAMPTZ;

-- Mark pre-existing historical transactions as legacy so automatic retry/sync
-- never double-issues receipts for past sales already handled manually.
UPDATE payment_transactions
SET npd_receipt_status = 'legacy'
WHERE npd_receipt_status = '' AND npd_receipt_uuid = '';

CREATE INDEX IF NOT EXISTS idx_payment_transactions_npd_pending
    ON payment_transactions (status, npd_receipt_status)
    WHERE npd_receipt_uuid = '';

ALTER TABLE fiscal_receipts
    ADD COLUMN IF NOT EXISTS payment_id VARCHAR(64) NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS source VARCHAR(32) NOT NULL DEFAULT 'manual',
    ADD COLUMN IF NOT EXISTS status VARCHAR(24) NOT NULL DEFAULT 'issued';

CREATE INDEX IF NOT EXISTS idx_fiscal_receipts_payment_id
    ON fiscal_receipts (payment_id)
    WHERE payment_id <> '';

CREATE TABLE IF NOT EXISTS npd_auth_state (
    id INT PRIMARY KEY DEFAULT 1,
    access_token TEXT NOT NULL DEFAULT '',
    refresh_token TEXT NOT NULL DEFAULT '',
    token_expire_at TIMESTAMPTZ,
    device_id VARCHAR(64) NOT NULL DEFAULT '',
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

-- +goose Down
DROP TABLE IF EXISTS npd_auth_state;
DROP INDEX IF EXISTS idx_fiscal_receipts_payment_id;
ALTER TABLE fiscal_receipts
    DROP COLUMN IF EXISTS status,
    DROP COLUMN IF EXISTS source,
    DROP COLUMN IF EXISTS payment_id;
DROP INDEX IF EXISTS idx_payment_transactions_npd_pending;
ALTER TABLE payment_transactions
    DROP COLUMN IF EXISTS npd_receipt_at,
    DROP COLUMN IF EXISTS npd_receipt_error,
    DROP COLUMN IF EXISTS npd_receipt_status,
    DROP COLUMN IF EXISTS npd_receipt_url,
    DROP COLUMN IF EXISTS npd_receipt_uuid;
