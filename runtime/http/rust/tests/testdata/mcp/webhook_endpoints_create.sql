-- The MCP events' tables with webhook endpoints (#821), as superschematic
-- writes them for fixture-webhook-endpoints-db (internal/loader/tsreader/
-- testdata/services), whose other tables are left out.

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

CREATE INDEX idx_mcp_event_log_name_seq ON mcp_event_log USING BTREE ("name", seq);
CREATE INDEX idx_mcp_event_log_seq ON mcp_event_log USING BTREE (seq);
CREATE INDEX idx_mcp_event_log_event_id_name ON mcp_event_log USING BTREE (event_id, "name");

CREATE INDEX idx_mcp_event_log_created_at ON mcp_event_log USING BTREE (created_at);

CREATE INDEX idx_mcp_event_subscription_event_expires ON mcp_event_subscription USING BTREE (event_name, expires_at);

CREATE INDEX idx_mcp_event_subscription_caller ON mcp_event_subscription USING BTREE (caller_subject);

CREATE INDEX idx_mcp_event_subscription_owner_created ON mcp_event_subscription USING BTREE ("owner", created_at);

CREATE INDEX idx_mcp_event_delivery_queue_due_at ON mcp_event_delivery_queue USING BTREE (due_at) WHERE state = 'ready';

CREATE INDEX idx_mcp_event_delivery_queue_claim_expires_at ON mcp_event_delivery_queue USING BTREE (claim_expires_at) WHERE state = 'claimed';

CREATE INDEX idx_mcp_event_delivery_queue_updated_at ON mcp_event_delivery_queue USING BTREE (updated_at) WHERE state = 'done';

CREATE INDEX idx_mcp_event_delivery_queue_subscription_created ON mcp_event_delivery_queue USING BTREE (subscription_id, created_at);
