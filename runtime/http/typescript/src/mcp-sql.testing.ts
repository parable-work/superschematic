// What the durable MCP task and event set tests share (#1106): the tables
// a DB schema's @mcpTasks("tasks"), @mcpEvents("log") and
// @mcpEvents("subscriptions") classes expand to, as sqlgen writes them
// for each dialect, and the databases a test runs on: a SQLite file
// always, and Postgres when SUPERSCHEMATIC_HTTP_RUNTIME_TEST_DATABASE_URL
// names one, each fresh database a schema of its own. tsconfig.json leaves
// it out of the build.
import { mkdtempSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import type { SqlDatabase } from './d1.js';
import type { McpPgPool } from './mcp-sql.js';
import { openSqlite } from './sqlite.js';

/** The tables as the Postgres DDL creates them. */
export const MCP_POSTGRES_DDL = `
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
CREATE INDEX idx_mcp_event_log_name_seq ON mcp_event_log USING BTREE ("name", seq);
CREATE INDEX idx_mcp_task_caller_id ON mcp_task USING BTREE (caller_subject, id);
`;

/** The tables as the SQLite DDL creates them. */
export const MCP_SQLITE_DDL = `
CREATE TABLE "mcp_event_log" ("id" TEXT NOT NULL, "seq" INTEGER NOT NULL, "event_id" TEXT NOT NULL, "name" TEXT NOT NULL, "subject_table" TEXT NOT NULL, "subject_key" TEXT NOT NULL, "payload_json" TEXT NOT NULL, "created_at" TEXT DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')) NOT NULL, PRIMARY KEY ("id"));
CREATE TABLE "mcp_event_subscription" ("id" TEXT NOT NULL, "caller_subject" TEXT NOT NULL, "event_name" TEXT NOT NULL, "filter_json" TEXT, "callback_url" TEXT NOT NULL, "secret" TEXT NOT NULL, "expires_at" TEXT NOT NULL, "last_seq" INTEGER DEFAULT 0 NOT NULL, "created_at" TEXT DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')) NOT NULL, "updated_at" TEXT DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')) NOT NULL, PRIMARY KEY ("id"));
CREATE TABLE "mcp_task" ("id" TEXT NOT NULL, "caller_subject" TEXT NOT NULL, "caller_json" TEXT, "tool_name" TEXT NOT NULL, "operation_key" TEXT NOT NULL, "idempotency_key" TEXT, "arguments_json" TEXT NOT NULL, "status" TEXT NOT NULL, "status_message" TEXT, "input_requests_json" TEXT, "input_responses_json" TEXT, "result_json" TEXT, "error_json" TEXT, "poll_interval_ms" INTEGER DEFAULT 2000 NOT NULL, "expires_at" TEXT NOT NULL, "traceparent" TEXT, "created_at" TEXT DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')) NOT NULL, "updated_at" TEXT DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')) NOT NULL, PRIMARY KEY ("id"));
CREATE INDEX "idx_mcp_event_log_name_seq" ON "mcp_event_log" ("name", "seq");
CREATE INDEX "idx_mcp_task_caller_id" ON "mcp_task" ("caller_subject", "id");
`;

/** A field key secret: 32 bytes in base64. */
export const MCP_TEST_FIELD_KEYS = Buffer.alloc(32, 7).toString('base64');

/** A dialect a test runs the durable sets on: fresh opens a database with the tables and nothing in them. */
export interface McpStoreBackend {
  readonly name: 'sqlite' | 'postgres';
  fresh(): Promise<McpPgPool | SqlDatabase>;
  /** A second connection to the database fresh opened last, as another replica opens one. */
  another(): Promise<McpPgPool | SqlDatabase>;
  /** The Postgres URL of the database fresh opened last, its schema on the search path. */
  readonly url?: () => string;
  readonly fieldKeys: string;
  close(): Promise<void>;
}

/** The backends of this run: SQLite, and Postgres when the environment names one. */
export async function mcpStoreBackends(label: string): Promise<McpStoreBackend[]> {
  const out: McpStoreBackend[] = [];
  const dir = mkdtempSync(join(tmpdir(), `mcp-${label}-`));
  let files = 0;
  let lastFile = '';
  const opened: { close(): void }[] = [];
  out.push({
    name: 'sqlite',
    fieldKeys: MCP_TEST_FIELD_KEYS,
    async fresh() {
      lastFile = join(dir, `mcp-${files++}.db`);
      const db = await openSqlite(lastFile);
      await db.exec(MCP_SQLITE_DDL.trim());
      opened.push(db);
      return db;
    },
    async another() {
      const db = await openSqlite(lastFile);
      opened.push(db);
      return db;
    },
    async close() {
      for (const db of opened.splice(0)) db.close();
    },
  });
  const url = process.env.SUPERSCHEMATIC_HTTP_RUNTIME_TEST_DATABASE_URL;
  if (url) {
    const { Pool } = await import('pg');
    const admin = new Pool({ connectionString: url, max: 1 });
    const pools: { end(): Promise<void> }[] = [];
    let schemas = 0;
    let schema = '';
    const poolOf = () => {
      const pool = new Pool({ connectionString: url, max: 6, options: `-c search_path=${schema}` });
      pools.push(pool);
      return pool as unknown as McpPgPool;
    };
    out.push({
      name: 'postgres',
      fieldKeys: MCP_TEST_FIELD_KEYS,
      async fresh() {
        schema = `mcp_${label}_${process.pid}_${schemas++}`;
        await admin.query(`DROP SCHEMA IF EXISTS ${schema} CASCADE`);
        await admin.query(`CREATE SCHEMA ${schema}`);
        await admin.query(`SET search_path TO ${schema}; ${MCP_POSTGRES_DDL}`.replaceAll('USING BTREE', ''));
        await admin.query('SET search_path TO DEFAULT');
        return poolOf();
      },
      async another() {
        return poolOf();
      },
      url: () => `${url}${url.includes('?') ? '&' : '?'}options=${encodeURIComponent(`-c search_path=${schema}`)}`,
      async close() {
        await Promise.allSettled(pools.splice(0).map(pool => pool.end()));
      },
    });
  }
  return out;
}
