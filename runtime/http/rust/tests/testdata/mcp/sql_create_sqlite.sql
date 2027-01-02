-- Generated SQLite DDL for schema: x
-- This file is auto-generated. Do not edit manually.
-- It is the migration plan from an empty database to model f25c0ccd33b20a8b05fa1a66ff7827ac524d45824e506e550355b7c53318b0a4.

CREATE TABLE "mcp_event_log" (
  "id" TEXT DEFAULT (lower(hex(randomblob(4)) || '-' || hex(randomblob(2)) || '-4' || substr(hex(randomblob(2)), 2) || '-' || substr('89ab', 1 + (random() & 3), 1) || substr(hex(randomblob(2)), 2) || '-' || hex(randomblob(6)))) NOT NULL,
  "seq" INTEGER NOT NULL,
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
  "last_seq" INTEGER DEFAULT 0 NOT NULL,
  "created_at" TEXT DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')) NOT NULL,
  "updated_at" TEXT DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')) NOT NULL,
  PRIMARY KEY ("id")
);

CREATE TABLE "mcp_task" (
  "id" TEXT DEFAULT (lower(hex(randomblob(4)) || '-' || hex(randomblob(2)) || '-4' || substr(hex(randomblob(2)), 2) || '-' || substr('89ab', 1 + (random() & 3), 1) || substr(hex(randomblob(2)), 2) || '-' || hex(randomblob(6)))) NOT NULL,
  "caller_subject" TEXT NOT NULL,
  "caller_json" TEXT,
  "tool_name" TEXT NOT NULL,
  "operation_key" TEXT NOT NULL,
  "idempotency_key" TEXT,
  "arguments_json" TEXT NOT NULL,
  "status" TEXT NOT NULL,
  "status_message" TEXT,
  "input_requests_json" TEXT,
  "input_responses_json" TEXT,
  "result_json" TEXT,
  "error_json" TEXT,
  "poll_interval_ms" INTEGER DEFAULT 2000 NOT NULL,
  "expires_at" TEXT NOT NULL,
  "traceparent" TEXT,
  "created_at" TEXT DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')) NOT NULL,
  "updated_at" TEXT DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')) NOT NULL,
  PRIMARY KEY ("id")
);

CREATE TABLE "mcp_task_work" (
  "id" TEXT DEFAULT (lower(hex(randomblob(4)) || '-' || hex(randomblob(2)) || '-4' || substr(hex(randomblob(2)), 2) || '-' || substr('89ab', 1 + (random() & 3), 1) || substr(hex(randomblob(2)), 2) || '-' || hex(randomblob(6)))) NOT NULL,
  "task_id" TEXT NOT NULL,
  "action" TEXT NOT NULL,
  PRIMARY KEY ("id")
);

CREATE TABLE "mcp_task_work_queue" (
  "id" TEXT DEFAULT (lower(hex(randomblob(4)) || '-' || hex(randomblob(2)) || '-4' || substr(hex(randomblob(2)), 2) || '-' || substr('89ab', 1 + (random() & 3), 1) || substr(hex(randomblob(2)), 2) || '-' || hex(randomblob(6)))) NOT NULL,
  "task_id" TEXT NOT NULL,
  "action" TEXT NOT NULL,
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

CREATE INDEX "idx_mcp_event_log_created_at" ON "mcp_event_log" ("created_at");

CREATE INDEX "idx_mcp_event_log_name_seq" ON "mcp_event_log" ("name", "seq");
CREATE INDEX "idx_mcp_event_log_seq" ON "mcp_event_log" ("seq");
CREATE INDEX "idx_mcp_event_log_event_id_name" ON "mcp_event_log" ("event_id", "name");

CREATE INDEX "idx_mcp_event_subscription_caller" ON "mcp_event_subscription" ("caller_subject");

CREATE INDEX "idx_mcp_event_subscription_event_expires" ON "mcp_event_subscription" ("event_name", "expires_at");

CREATE INDEX "idx_mcp_task_caller_id" ON "mcp_task" ("caller_subject", "id");

CREATE INDEX "idx_mcp_task_expires_at" ON "mcp_task" ("expires_at");

CREATE INDEX "idx_mcp_task_work_queue_claim_expires_at" ON "mcp_task_work_queue" ("claim_expires_at") WHERE state = 'claimed';

CREATE INDEX "idx_mcp_task_work_queue_due_at" ON "mcp_task_work_queue" ("due_at") WHERE state = 'ready';

CREATE INDEX "idx_mcp_task_work_queue_updated_at" ON "mcp_task_work_queue" ("updated_at") WHERE state = 'done';
