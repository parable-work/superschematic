-- Generated PostgreSQL DDL for schema: fixture-webhook-endpoints-db
-- This file is auto-generated. Do not edit manually.

-- Enable required PostgreSQL extensions
-- Note: pgcrypto is only needed for PostgreSQL < 13 (for gen_random_uuid)
-- PostgreSQL 13+ has gen_random_uuid() built-in
CREATE EXTENSION IF NOT EXISTS pgcrypto;


-- Create tables (without foreign key constraints)

CREATE TABLE delivery (
  id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
  notice UUID,
  purpose TEXT DEFAULT 'notice' NOT NULL,
  recipient UUID,
  channel_kind TEXT NOT NULL,
  slot TEXT,
  address TEXT,
  attempt BIGINT DEFAULT 1 NOT NULL,
  state TEXT DEFAULT 'queued' NOT NULL,
  provider_message_id TEXT,
  detail TEXT,
  queued_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL,
  due_at TIMESTAMPTZ,
  sent_at TIMESTAMPTZ,
  delivered_at TIMESTAMPTZ,
  read_at TIMESTAMPTZ,
  failed_at TIMESTAMPTZ,
  acknowledged_at TIMESTAMPTZ,
  ended_at TIMESTAMPTZ,
  CONSTRAINT ck_delivery_attempt CHECK (attempt >= -9007199254740991 AND attempt <= 9007199254740991)
);

COMMENT ON TABLE delivery IS 'Generated from schema type: Delivery';

CREATE TABLE mcp_event_log (
  id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
  seq BIGINT NOT NULL,
  event_id UUID NOT NULL,
  "name" TEXT NOT NULL,
  subject_table TEXT NOT NULL,
  subject_key TEXT NOT NULL,
  payload_json JSONB NOT NULL,
  created_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL,
  CONSTRAINT ck_mcp_event_log_seq CHECK (seq >= -9007199254740991 AND seq <= 9007199254740991)
);

COMMENT ON TABLE mcp_event_log IS 'The log of the events'' occurrences.';

CREATE TABLE mcp_event_subscription (
  id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
  caller_subject TEXT NOT NULL,
  event_name TEXT NOT NULL,
  filter_json JSONB,
  callback_url TEXT NOT NULL,
  secret TEXT NOT NULL,
  expires_at TIMESTAMPTZ NOT NULL,
  last_seq BIGINT DEFAULT 0 NOT NULL,
  created_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL,
  updated_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL,
  endpoint BOOLEAN DEFAULT false NOT NULL,
  "owner" TEXT,
  description TEXT,
  disabled_at TIMESTAMPTZ,
  disabled_reason TEXT,
  previous_secret TEXT,
  previous_secret_until TIMESTAMPTZ,
  CONSTRAINT ck_mcp_event_subscription_last_seq CHECK (last_seq >= -9007199254740991 AND last_seq <= 9007199254740991)
);

COMMENT ON TABLE mcp_event_subscription IS 'Who receives each event as a signed POST: an MCP client''s subscription,
which it renews, and an endpoint another system registers over REST, which
stays (#821).';

CREATE TABLE notice (
  id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
  recipient UUID NOT NULL,
  recipient_kind TEXT DEFAULT 'user' NOT NULL,
  reference BIGINT NOT NULL,
  event_id UUID NOT NULL,
  event_kind TEXT NOT NULL,
  urgency TEXT NOT NULL,
  subject_table TEXT,
  subject_key TEXT,
  title TEXT NOT NULL,
  body TEXT,
  payload JSONB,
  route UUID,
  state TEXT DEFAULT 'unread' NOT NULL,
  escalation BIGINT DEFAULT 0 NOT NULL,
  created_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL,
  read_at TIMESTAMPTZ,
  acknowledged_at TIMESTAMPTZ,
  acknowledged_via TEXT,
  digested_at TIMESTAMPTZ,
  CONSTRAINT ck_notice_reference CHECK (reference >= -9007199254740991 AND reference <= 9007199254740991),
  CONSTRAINT ck_notice_escalation CHECK (escalation >= -9007199254740991 AND escalation <= 9007199254740991)
);

COMMENT ON TABLE notice IS 'The notifier, whose worker routes each event a write raises, and bridges
it into the log.';

CREATE TABLE notice_route (
  id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
  "name" TEXT NOT NULL,
  event_kind TEXT NOT NULL,
  subject_table TEXT,
  filter JSONB,
  recipients JSONB NOT NULL,
  urgency TEXT,
  escalation JSONB,
  enabled BOOLEAN DEFAULT true NOT NULL,
  created_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL,
  created_by UUID
);

COMMENT ON TABLE notice_route IS 'Generated from schema type: NoticeRoute';

CREATE TABLE ticket (
  id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
  title TEXT NOT NULL,
  status TEXT NOT NULL,
  created_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL
);

COMMENT ON TABLE ticket IS 'A ticket. Opening one raises ticket.opened, and a change of its status
ticket.changed.';

CREATE TABLE mcp_event_delivery_queue (
  id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
  subscription_id UUID NOT NULL,
  event_id UUID NOT NULL,
  event_name TEXT NOT NULL,
  payload_json JSONB NOT NULL,
  cursor TEXT NOT NULL,
  state TEXT DEFAULT 'ready' NOT NULL,
  attempts INTEGER DEFAULT 0 NOT NULL,
  due_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL,
  claim_expires_at TIMESTAMPTZ,
  claim_token UUID,
  last_error TEXT,
  traceparent TEXT,
  created_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL,
  updated_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL
);

COMMENT ON TABLE mcp_event_delivery_queue IS 'The queue of what is sent to them. A failed delivery is retried once, a
second later, then dead.';

CREATE TABLE notice_work_queue (
  id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
  step TEXT NOT NULL,
  event JSONB,
  notice UUID,
  delivery UUID,
  recipient UUID,
  subscription UUID,
  state TEXT DEFAULT 'ready' NOT NULL,
  attempts INTEGER DEFAULT 0 NOT NULL,
  due_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL,
  claim_expires_at TIMESTAMPTZ,
  claim_token UUID,
  last_error TEXT,
  traceparent TEXT,
  created_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL,
  updated_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL
);

COMMENT ON TABLE notice_work_queue IS 'Messages of the queue NoticeWork, one row each.';

-- Add foreign key constraints

-- Create indexes

CREATE INDEX idx_delivery_notice ON delivery USING BTREE (notice);

CREATE INDEX idx_delivery_provider_message ON delivery USING BTREE (provider_message_id);

CREATE INDEX idx_delivery_ended ON delivery USING BTREE (ended_at);

CREATE INDEX idx_mcp_event_log_name_seq ON mcp_event_log USING BTREE ("name", seq);

CREATE INDEX idx_mcp_event_log_seq ON mcp_event_log USING BTREE (seq);

CREATE INDEX idx_mcp_event_log_event_id_name ON mcp_event_log USING BTREE (event_id, "name");

CREATE INDEX idx_mcp_event_log_created_at ON mcp_event_log USING BTREE (created_at);

CREATE INDEX idx_mcp_event_subscription_event_expires ON mcp_event_subscription USING BTREE (event_name, expires_at);

CREATE INDEX idx_mcp_event_subscription_caller ON mcp_event_subscription USING BTREE (caller_subject);

CREATE INDEX idx_mcp_event_subscription_owner_created ON mcp_event_subscription USING BTREE ("owner", created_at);

CREATE UNIQUE INDEX uq_notice_reference ON notice USING BTREE (recipient, reference);

CREATE UNIQUE INDEX uq_notice_event ON notice USING BTREE (event_id, recipient);

CREATE INDEX idx_notice_waiting ON notice USING BTREE (recipient, state);

CREATE INDEX idx_notice_route_event_kind ON notice_route USING BTREE (event_kind);

CREATE INDEX idx_mcp_event_delivery_queue_due_at ON mcp_event_delivery_queue USING BTREE (due_at) WHERE state = 'ready';

CREATE INDEX idx_mcp_event_delivery_queue_claim_expires_at ON mcp_event_delivery_queue USING BTREE (claim_expires_at) WHERE state = 'claimed';

CREATE INDEX idx_mcp_event_delivery_queue_updated_at ON mcp_event_delivery_queue USING BTREE (updated_at) WHERE state = 'done';

CREATE INDEX idx_mcp_event_delivery_queue_subscription_created ON mcp_event_delivery_queue USING BTREE (subscription_id, created_at);

CREATE INDEX idx_notice_work_queue_due_at ON notice_work_queue USING BTREE (due_at) WHERE state = 'ready';

CREATE INDEX idx_notice_work_queue_claim_expires_at ON notice_work_queue USING BTREE (claim_expires_at) WHERE state = 'claimed';

CREATE INDEX idx_notice_work_queue_updated_at ON notice_work_queue USING BTREE (updated_at) WHERE state = 'done';

-- Create the functions and triggers that enqueue a queue's message after a
-- write to a table's rows, whatever writes it

DO $pin$
DECLARE
  path text;
BEGIN
  -- The function runs with its owner's rights, on the schemas this
  -- statement is applied with and pg_temp last, never on its caller's
  -- search_path (D103).
  SELECT pg_catalog.string_agg(pg_catalog.quote_ident(s.name), ', ' ORDER BY s.at) INTO path
  FROM pg_catalog.unnest(pg_catalog.current_schemas(false)) WITH ORDINALITY AS s(name, at)
  WHERE pg_catalog.left(s.name, 7) <> 'pg_temp';
  IF path IS NULL THEN
    RAISE EXCEPTION 'the search_path names no schema to create the function in';
  END IF;
  EXECUTE $fn$CREATE OR REPLACE FUNCTION ticket_raise_ticket_changed() RETURNS trigger AS $$
BEGIN
  -- Raises ticket.changed after a write to ticket: a raise step of NoticeWork (#824).
  IF TG_RELID IS DISTINCT FROM pg_catalog.to_regclass('ticket') THEN
    RAISE EXCEPTION 'ticket_raise_ticket_changed is the trigger function of ticket alone, not of %.%', TG_TABLE_SCHEMA, TG_TABLE_NAME
      USING ERRCODE = 'insufficient_privilege';
  END IF;
  IF TG_OP OPERATOR(pg_catalog.=) 'UPDATE' AND NOT (OLD.status IS DISTINCT FROM NEW.status) THEN
    RETURN NULL;
  END IF;
  INSERT INTO notice_work_queue (step, event) VALUES ('raise', pg_catalog.jsonb_build_object('id', pg_catalog.gen_random_uuid()::pg_catalog.text, 'table', 'Ticket', 'key', NEW.id::pg_catalog.text, 'kind', 'ticket.changed'));
  RETURN NULL;
END;
$$ LANGUAGE plpgsql SECURITY DEFINER SET search_path = $fn$ || path || ', pg_temp';
END
$pin$;

CREATE TRIGGER trg_ticket_raise_ticket_changed
  AFTER UPDATE ON ticket
  FOR EACH ROW EXECUTE FUNCTION ticket_raise_ticket_changed();

DO $pin$
DECLARE
  path text;
BEGIN
  -- The function runs with its owner's rights, on the schemas this
  -- statement is applied with and pg_temp last, never on its caller's
  -- search_path (D103).
  SELECT pg_catalog.string_agg(pg_catalog.quote_ident(s.name), ', ' ORDER BY s.at) INTO path
  FROM pg_catalog.unnest(pg_catalog.current_schemas(false)) WITH ORDINALITY AS s(name, at)
  WHERE pg_catalog.left(s.name, 7) <> 'pg_temp';
  IF path IS NULL THEN
    RAISE EXCEPTION 'the search_path names no schema to create the function in';
  END IF;
  EXECUTE $fn$CREATE OR REPLACE FUNCTION ticket_raise_ticket_opened() RETURNS trigger AS $$
BEGIN
  -- Raises ticket.opened after a write to ticket: a raise step of NoticeWork (#824).
  IF TG_RELID IS DISTINCT FROM pg_catalog.to_regclass('ticket') THEN
    RAISE EXCEPTION 'ticket_raise_ticket_opened is the trigger function of ticket alone, not of %.%', TG_TABLE_SCHEMA, TG_TABLE_NAME
      USING ERRCODE = 'insufficient_privilege';
  END IF;
  INSERT INTO notice_work_queue (step, event) VALUES ('raise', pg_catalog.jsonb_build_object('id', pg_catalog.gen_random_uuid()::pg_catalog.text, 'table', 'Ticket', 'key', NEW.id::pg_catalog.text, 'kind', 'ticket.opened'));
  RETURN NULL;
END;
$$ LANGUAGE plpgsql SECURITY DEFINER SET search_path = $fn$ || path || ', pg_temp';
END
$pin$;

CREATE TRIGGER trg_ticket_raise_ticket_opened
  AFTER INSERT ON ticket
  FOR EACH ROW EXECUTE FUNCTION ticket_raise_ticket_opened();
