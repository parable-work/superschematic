-- Generated PostgreSQL DDL for schema: x
-- This file is auto-generated. Do not edit manually.
-- It is the migration plan from an empty database to model 365b607eb81cf922738aacd4b3cdf433007521d459959b39ddfa9fde77405b33.

CREATE EXTENSION IF NOT EXISTS pgcrypto;

CREATE TABLE mcp_event_log (
  id UUID DEFAULT gen_random_uuid() NOT NULL,
  seq BIGINT NOT NULL,
  event_id UUID NOT NULL,
  "name" TEXT NOT NULL,
  subject_table TEXT NOT NULL,
  subject_key TEXT NOT NULL,
  payload_json JSONB NOT NULL,
  created_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL,
  CONSTRAINT mcp_event_log_pkey PRIMARY KEY (id)
);
COMMENT ON TABLE mcp_event_log IS 'Generated from schema type: McpEventLog';

CREATE TABLE mcp_event_subscription (
  id UUID DEFAULT gen_random_uuid() NOT NULL,
  caller_subject TEXT NOT NULL,
  event_name TEXT NOT NULL,
  filter_json JSONB,
  callback_url TEXT NOT NULL,
  secret TEXT NOT NULL,
  expires_at TIMESTAMPTZ NOT NULL,
  last_seq BIGINT DEFAULT 0 NOT NULL,
  created_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL,
  updated_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL,
  CONSTRAINT mcp_event_subscription_pkey PRIMARY KEY (id)
);
COMMENT ON TABLE mcp_event_subscription IS 'Generated from schema type: McpEventSubscription';

CREATE TABLE mcp_task (
  id UUID DEFAULT gen_random_uuid() NOT NULL,
  caller_subject TEXT NOT NULL,
  caller_json JSONB,
  tool_name TEXT NOT NULL,
  operation_key TEXT NOT NULL,
  idempotency_key TEXT,
  arguments_json JSONB NOT NULL,
  status TEXT NOT NULL,
  status_message TEXT,
  input_requests_json JSONB,
  input_responses_json JSONB,
  result_json JSONB,
  error_json JSONB,
  poll_interval_ms BIGINT DEFAULT 2000 NOT NULL,
  expires_at TIMESTAMPTZ NOT NULL,
  traceparent TEXT,
  created_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL,
  updated_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL,
  CONSTRAINT mcp_task_pkey PRIMARY KEY (id),
  CONSTRAINT ck_mcp_task_status CHECK (status ~ '^(working|input_required|completed|failed|cancelled)$')
);
COMMENT ON TABLE mcp_task IS 'Generated from schema type: McpTask';

CREATE TABLE mcp_task_work (
  id UUID DEFAULT gen_random_uuid() NOT NULL,
  task_id UUID NOT NULL,
  "action" TEXT NOT NULL,
  CONSTRAINT mcp_task_work_pkey PRIMARY KEY (id),
  CONSTRAINT ck_mcp_task_work_action CHECK ("action" ~ '^(start|resume|cancel|prune)$')
);
COMMENT ON TABLE mcp_task_work IS 'Generated from schema type: McpTaskWork';

CREATE TABLE mcp_task_work_queue (
  id UUID DEFAULT gen_random_uuid() NOT NULL,
  task_id UUID NOT NULL,
  "action" TEXT NOT NULL,
  state TEXT DEFAULT 'ready' NOT NULL,
  attempts INTEGER DEFAULT 0 NOT NULL,
  due_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL,
  claim_expires_at TIMESTAMPTZ,
  claim_token UUID,
  last_error TEXT,
  traceparent TEXT,
  created_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL,
  updated_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL,
  CONSTRAINT mcp_task_work_queue_pkey PRIMARY KEY (id),
  CONSTRAINT ck_mcp_task_work_queue_action CHECK ("action" ~ '^(start|resume|cancel|prune)$')
);
COMMENT ON TABLE mcp_task_work_queue IS 'Messages of the queue McpTaskWork, one row each.';

CREATE INDEX idx_mcp_event_log_created_at ON mcp_event_log USING BTREE (created_at);

CREATE INDEX idx_mcp_event_log_name_seq ON mcp_event_log USING BTREE ("name", seq);
CREATE INDEX idx_mcp_event_log_seq ON mcp_event_log USING BTREE (seq);
CREATE INDEX idx_mcp_event_log_event_id_name ON mcp_event_log USING BTREE (event_id, "name");

CREATE INDEX idx_mcp_event_subscription_caller ON mcp_event_subscription USING BTREE (caller_subject);

CREATE INDEX idx_mcp_event_subscription_event_expires ON mcp_event_subscription USING BTREE (event_name, expires_at);

CREATE INDEX idx_mcp_task_caller_id ON mcp_task USING BTREE (caller_subject, id);

CREATE INDEX idx_mcp_task_expires_at ON mcp_task USING BTREE (expires_at);

CREATE INDEX idx_mcp_task_work_queue_claim_expires_at ON mcp_task_work_queue USING BTREE (claim_expires_at) WHERE state = 'claimed';

CREATE INDEX idx_mcp_task_work_queue_due_at ON mcp_task_work_queue USING BTREE (due_at) WHERE state = 'ready';

CREATE INDEX idx_mcp_task_work_queue_updated_at ON mcp_task_work_queue USING BTREE (updated_at) WHERE state = 'done';
