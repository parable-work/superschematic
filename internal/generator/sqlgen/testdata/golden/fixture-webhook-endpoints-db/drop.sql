-- Drop statements for schema: fixture-webhook-endpoints-db
-- This file is auto-generated. Do not edit manually.
-- WARNING: This will drop all tables and data!

-- Drop the triggers and functions that enqueue on a write
DROP TRIGGER IF EXISTS trg_ticket_raise_ticket_changed ON ticket;
DROP FUNCTION IF EXISTS ticket_raise_ticket_changed();
DROP TRIGGER IF EXISTS trg_ticket_raise_ticket_opened ON ticket;
DROP FUNCTION IF EXISTS ticket_raise_ticket_opened();

-- Drop indexes
DROP INDEX IF EXISTS idx_notice_work_queue_due_at CASCADE;
DROP INDEX IF EXISTS idx_notice_work_queue_claim_expires_at CASCADE;
DROP INDEX IF EXISTS idx_notice_work_queue_updated_at CASCADE;
DROP INDEX IF EXISTS idx_mcp_event_delivery_queue_due_at CASCADE;
DROP INDEX IF EXISTS idx_mcp_event_delivery_queue_claim_expires_at CASCADE;
DROP INDEX IF EXISTS idx_mcp_event_delivery_queue_updated_at CASCADE;
DROP INDEX IF EXISTS idx_mcp_event_delivery_queue_subscription_created CASCADE;
DROP INDEX IF EXISTS idx_notice_route_event_kind CASCADE;
DROP INDEX IF EXISTS uq_notice_reference CASCADE;
DROP INDEX IF EXISTS uq_notice_event CASCADE;
DROP INDEX IF EXISTS idx_notice_waiting CASCADE;
DROP INDEX IF EXISTS idx_mcp_event_subscription_event_expires CASCADE;
DROP INDEX IF EXISTS idx_mcp_event_subscription_caller CASCADE;
DROP INDEX IF EXISTS idx_mcp_event_subscription_owner_created CASCADE;
DROP INDEX IF EXISTS idx_mcp_event_log_name_seq CASCADE;
DROP INDEX IF EXISTS idx_mcp_event_log_seq CASCADE;
DROP INDEX IF EXISTS idx_mcp_event_log_event_id_name CASCADE;
DROP INDEX IF EXISTS idx_mcp_event_log_created_at CASCADE;
DROP INDEX IF EXISTS idx_delivery_notice CASCADE;
DROP INDEX IF EXISTS idx_delivery_provider_message CASCADE;
DROP INDEX IF EXISTS idx_delivery_ended CASCADE;

-- Drop join tables first

-- Drop tables in reverse order (to handle foreign key dependencies)
DROP TABLE IF EXISTS notice_work_queue CASCADE;
DROP TABLE IF EXISTS mcp_event_delivery_queue CASCADE;
DROP TABLE IF EXISTS ticket CASCADE;
DROP TABLE IF EXISTS notice_route CASCADE;
DROP TABLE IF EXISTS notice CASCADE;
DROP TABLE IF EXISTS mcp_event_subscription CASCADE;
DROP TABLE IF EXISTS mcp_event_log CASCADE;
DROP TABLE IF EXISTS delivery CASCADE;

-- Note: Extensions are not dropped automatically
-- To drop extensions, run:
-- DROP EXTENSION IF EXISTS pgcrypto CASCADE;
