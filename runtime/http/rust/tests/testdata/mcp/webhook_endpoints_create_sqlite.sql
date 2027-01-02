-- The MCP events' tables with webhook endpoints (#821), as superschematic
-- writes them for fixture-webhook-endpoints-db (internal/loader/tsreader/
-- testdata/services), whose other tables are left out.

CREATE TABLE "mcp_event_delivery_queue" (
  "id" TEXT DEFAULT (lower(hex(randomblob(4)) || '-' || hex(randomblob(2)) || '-4' || substr(hex(randomblob(2)), 2) || '-' || substr('89ab', 1 + (random() & 3), 1) || substr(hex(randomblob(2)), 2) || '-' || hex(randomblob(6)))) NOT NULL,
  "subscription_id" TEXT NOT NULL,
  "event_id" TEXT NOT NULL,
  "event_name" TEXT NOT NULL,
  "payload_json" TEXT NOT NULL,
  "cursor" TEXT NOT NULL,
  "state" TEXT DEFAULT 'ready' NOT NULL,
  "attempts" INTEGER DEFAULT 0 NOT NULL,
  "due_at" TEXT DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')) NOT NULL,
  "claim_expires_at" TEXT,
  "claim_token" TEXT,
  "last_error" TEXT,
  "traceparent" TEXT,
  "created_at" TEXT DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')) NOT NULL,
  "updated_at" TEXT DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')) NOT NULL,
  PRIMARY KEY ("id")
);

CREATE TABLE "mcp_event_log" (
  "id" TEXT DEFAULT (lower(hex(randomblob(4)) || '-' || hex(randomblob(2)) || '-4' || substr(hex(randomblob(2)), 2) || '-' || substr('89ab', 1 + (random() & 3), 1) || substr(hex(randomblob(2)), 2) || '-' || hex(randomblob(6)))) NOT NULL,
  "seq" INTEGER NOT NULL CHECK ("seq" >= -9007199254740991 AND "seq" <= 9007199254740991),
  "event_id" TEXT NOT NULL,
  "name" TEXT NOT NULL,
  "subject_table" TEXT NOT NULL,
  "subject_key" TEXT NOT NULL,
  "payload_json" TEXT NOT NULL,
  "created_at" TEXT DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')) NOT NULL,
  PRIMARY KEY ("id")
);

CREATE TABLE "mcp_event_subscription" (
  "id" TEXT DEFAULT (lower(hex(randomblob(4)) || '-' || hex(randomblob(2)) || '-4' || substr(hex(randomblob(2)), 2) || '-' || substr('89ab', 1 + (random() & 3), 1) || substr(hex(randomblob(2)), 2) || '-' || hex(randomblob(6)))) NOT NULL,
  "caller_subject" TEXT NOT NULL,
  "event_name" TEXT NOT NULL,
  "filter_json" TEXT,
  "callback_url" TEXT NOT NULL,
  "secret" TEXT NOT NULL,
  "expires_at" TEXT NOT NULL,
  "last_seq" INTEGER DEFAULT 0 NOT NULL CHECK ("last_seq" >= -9007199254740991 AND "last_seq" <= 9007199254740991),
  "created_at" TEXT DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')) NOT NULL,
  "updated_at" TEXT DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')) NOT NULL,
  "endpoint" INTEGER DEFAULT 0 NOT NULL,
  "owner" TEXT,
  "description" TEXT,
  "disabled_at" TEXT,
  "disabled_reason" TEXT,
  "previous_secret" TEXT,
  "previous_secret_until" TEXT,
  PRIMARY KEY ("id")
);

CREATE INDEX "idx_mcp_event_delivery_queue_claim_expires_at" ON "mcp_event_delivery_queue" ("claim_expires_at") WHERE state = 'claimed';

CREATE INDEX "idx_mcp_event_delivery_queue_due_at" ON "mcp_event_delivery_queue" ("due_at") WHERE state = 'ready';

CREATE INDEX "idx_mcp_event_delivery_queue_subscription_created" ON "mcp_event_delivery_queue" ("subscription_id", "created_at");

CREATE INDEX "idx_mcp_event_delivery_queue_updated_at" ON "mcp_event_delivery_queue" ("updated_at") WHERE state = 'done';

CREATE INDEX "idx_mcp_event_log_created_at" ON "mcp_event_log" ("created_at");

CREATE INDEX "idx_mcp_event_log_name_seq" ON "mcp_event_log" ("name", "seq");
CREATE INDEX "idx_mcp_event_log_seq" ON "mcp_event_log" ("seq");
CREATE INDEX "idx_mcp_event_log_event_id_name" ON "mcp_event_log" ("event_id", "name");

CREATE INDEX "idx_mcp_event_subscription_caller" ON "mcp_event_subscription" ("caller_subject");

CREATE INDEX "idx_mcp_event_subscription_event_expires" ON "mcp_event_subscription" ("event_name", "expires_at");

CREATE INDEX "idx_mcp_event_subscription_owner_created" ON "mcp_event_subscription" ("owner", "created_at");
