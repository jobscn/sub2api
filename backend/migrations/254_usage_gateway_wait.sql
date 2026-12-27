-- Only queued requests populate these optional fields. No historical backfill.
-- Preserve first_token_ms for upstream scheduling, alerts and existing reports.
ALTER TABLE usage_logs
    ADD COLUMN IF NOT EXISTS gateway_first_token_ms INTEGER,
    ADD COLUMN IF NOT EXISTS system_wait_ms INTEGER;
