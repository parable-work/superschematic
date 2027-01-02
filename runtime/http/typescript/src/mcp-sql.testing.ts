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
CREATE INDEX idx_mcp_event_log_seq ON mcp_event_log USING BTREE (seq);
CREATE INDEX idx_mcp_event_log_event_id_name ON mcp_event_log USING BTREE (event_id, "name");
CREATE INDEX idx_mcp_task_caller_id ON mcp_task USING BTREE (caller_subject, id);
`;

/** The tables as the SQLite DDL creates them. */
export const MCP_SQLITE_DDL = `
CREATE TABLE "mcp_event_log" ("id" TEXT NOT NULL, "seq" INTEGER NOT NULL, "event_id" TEXT NOT NULL, "name" TEXT NOT NULL, "subject_table" TEXT NOT NULL, "subject_key" TEXT NOT NULL, "payload_json" TEXT NOT NULL, "created_at" TEXT DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')) NOT NULL, PRIMARY KEY ("id"));
CREATE TABLE "mcp_event_subscription" ("id" TEXT NOT NULL, "caller_subject" TEXT NOT NULL, "event_name" TEXT NOT NULL, "filter_json" TEXT, "callback_url" TEXT NOT NULL, "secret" TEXT NOT NULL, "expires_at" TEXT NOT NULL, "last_seq" INTEGER DEFAULT 0 NOT NULL, "created_at" TEXT DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')) NOT NULL, "updated_at" TEXT DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')) NOT NULL, PRIMARY KEY ("id"));
CREATE TABLE "mcp_task" ("id" TEXT NOT NULL, "caller_subject" TEXT NOT NULL, "caller_json" TEXT, "tool_name" TEXT NOT NULL, "operation_key" TEXT NOT NULL, "idempotency_key" TEXT, "arguments_json" TEXT NOT NULL, "status" TEXT NOT NULL, "status_message" TEXT, "input_requests_json" TEXT, "input_responses_json" TEXT, "result_json" TEXT, "error_json" TEXT, "poll_interval_ms" INTEGER DEFAULT 2000 NOT NULL, "expires_at" TEXT NOT NULL, "traceparent" TEXT, "created_at" TEXT DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')) NOT NULL, "updated_at" TEXT DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')) NOT NULL, PRIMARY KEY ("id"));
CREATE INDEX "idx_mcp_event_log_name_seq" ON "mcp_event_log" ("name", "seq");
CREATE INDEX "idx_mcp_event_log_seq" ON "mcp_event_log" ("seq");
CREATE INDEX "idx_mcp_event_log_event_id_name" ON "mcp_event_log" ("event_id", "name");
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

/*
The same tables on a tenant-scoped database (tenancy.defaultScoped,
#1166): each has the tenant column the build adds, NOT NULL, and on
Postgres the row-level security sqlgen writes for a tenant-scoped table,
enabled and forced. Beside them are the @mcpEvents("deliveries") queue's
table, tenant-scoped as a queue is, and a @teamMembers table, for the
fan-out's teams (#1167). The @mcpTasks("tasks") table is tenant-scoped
the same way, with its @mcpTasks("work") queue's table (#1269), and
mcp_task_global is that table as @tenantGlobal() leaves it, with no
tenant column. On Postgres the store connects as a role that
row-level security holds, as a deployment's does, not as the superuser,
whom it never holds.
*/

/** The row-level security of a tenant-scoped table, as sqlgen writes it. */
function tenantIsolation(table: string): string {
  return `ALTER TABLE "${table}" ENABLE ROW LEVEL SECURITY;
ALTER TABLE "${table}" FORCE ROW LEVEL SECURITY;
CREATE POLICY "${table}_tenant_isolation" ON "${table}"
  USING (current_setting('app.tenant_bypass', true) = 'on' OR "tenant_id" = NULLIF(current_setting('app.tenant_id', true), '')::uuid)
  WITH CHECK (current_setting('app.tenant_bypass', true) = 'on' OR "tenant_id" = NULLIF(current_setting('app.tenant_id', true), '')::uuid);`;
}

/** The tenant-scoped tables as the Postgres DDL creates them. */
export const MCP_TENANT_POSTGRES_DDL = `
CREATE TABLE mcp_event_log (
  "tenant_id" UUID NOT NULL,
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
  "tenant_id" UUID NOT NULL,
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
CREATE TABLE mcp_event_delivery_queue (
  "tenant_id" UUID NOT NULL,
  id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY, subscription_id UUID NOT NULL, event_id UUID NOT NULL, event_name TEXT NOT NULL,
  payload_json JSONB NOT NULL, "cursor" TEXT NOT NULL, state TEXT DEFAULT 'ready' NOT NULL, attempts INTEGER DEFAULT 0 NOT NULL,
  due_at TIMESTAMPTZ DEFAULT now() NOT NULL, claim_expires_at TIMESTAMPTZ, claim_token UUID, last_error TEXT,
  created_at TIMESTAMPTZ DEFAULT now() NOT NULL, updated_at TIMESTAMPTZ DEFAULT now() NOT NULL
);
CREATE TABLE team_member (
  "tenant_id" UUID NOT NULL,
  id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
  team_id UUID NOT NULL,
  member_id UUID NOT NULL
);
CREATE TABLE mcp_task (
  "tenant_id" UUID NOT NULL,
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
CREATE TABLE mcp_task_global (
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
  CONSTRAINT mcp_task_global_pkey PRIMARY KEY (id)
);
CREATE TABLE mcp_task_work_queue (
  "tenant_id" UUID NOT NULL,
  id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY, task_id UUID NOT NULL, "action" TEXT NOT NULL, state TEXT DEFAULT 'ready' NOT NULL, attempts INTEGER DEFAULT 0 NOT NULL,
  due_at TIMESTAMPTZ DEFAULT now() NOT NULL, claim_expires_at TIMESTAMPTZ, claim_token UUID, last_error TEXT, traceparent TEXT,
  created_at TIMESTAMPTZ DEFAULT now() NOT NULL, updated_at TIMESTAMPTZ DEFAULT now() NOT NULL
);
CREATE INDEX idx_mcp_event_log_name_seq ON mcp_event_log ("tenant_id", "name", seq);
CREATE INDEX idx_mcp_event_log_seq ON mcp_event_log ("tenant_id", seq);
CREATE INDEX idx_mcp_event_log_event_id_name ON mcp_event_log ("tenant_id", event_id, "name");
CREATE INDEX idx_mcp_task_caller_id ON mcp_task ("tenant_id", caller_subject, id);
${['mcp_event_log', 'mcp_event_subscription', 'mcp_event_delivery_queue', 'team_member', 'mcp_task', 'mcp_task_work_queue'].map(tenantIsolation).join('\n')}
`;

/** The tenant-scoped tables as the SQLite DDL creates them, a statement a line. */
export const MCP_TENANT_SQLITE_DDL = `
CREATE TABLE "mcp_event_log" ("tenant_id" TEXT NOT NULL, "id" TEXT NOT NULL, "seq" INTEGER NOT NULL, "event_id" TEXT NOT NULL, "name" TEXT NOT NULL, "subject_table" TEXT NOT NULL, "subject_key" TEXT NOT NULL, "payload_json" TEXT NOT NULL, "created_at" TEXT DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')) NOT NULL, PRIMARY KEY ("id"));
CREATE TABLE "mcp_event_subscription" ("tenant_id" TEXT NOT NULL, "id" TEXT NOT NULL, "caller_subject" TEXT NOT NULL, "event_name" TEXT NOT NULL, "filter_json" TEXT, "callback_url" TEXT NOT NULL, "secret" TEXT NOT NULL, "expires_at" TEXT NOT NULL, "last_seq" INTEGER DEFAULT 0 NOT NULL, "created_at" TEXT DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')) NOT NULL, "updated_at" TEXT DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')) NOT NULL, PRIMARY KEY ("id"));
CREATE TABLE mcp_event_delivery_queue ("tenant_id" TEXT NOT NULL, id TEXT DEFAULT (lower(hex(randomblob(16)))) NOT NULL PRIMARY KEY, subscription_id TEXT NOT NULL, event_id TEXT NOT NULL, event_name TEXT NOT NULL, payload_json TEXT NOT NULL, "cursor" TEXT NOT NULL, state TEXT DEFAULT 'ready' NOT NULL, attempts INTEGER DEFAULT 0 NOT NULL, due_at TEXT DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')) NOT NULL, claim_expires_at TEXT, claim_token TEXT, last_error TEXT, created_at TEXT DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')) NOT NULL, updated_at TEXT DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')) NOT NULL);
CREATE TABLE "team_member" ("tenant_id" TEXT NOT NULL, "id" TEXT DEFAULT (lower(hex(randomblob(16)))) NOT NULL PRIMARY KEY, "team_id" TEXT NOT NULL, "member_id" TEXT NOT NULL);
CREATE TABLE "mcp_task" ("tenant_id" TEXT NOT NULL, "id" TEXT NOT NULL, "caller_subject" TEXT NOT NULL, "caller_json" TEXT, "tool_name" TEXT NOT NULL, "operation_key" TEXT NOT NULL, "idempotency_key" TEXT, "arguments_json" TEXT NOT NULL, "status" TEXT NOT NULL, "status_message" TEXT, "input_requests_json" TEXT, "input_responses_json" TEXT, "result_json" TEXT, "error_json" TEXT, "poll_interval_ms" INTEGER DEFAULT 2000 NOT NULL, "expires_at" TEXT NOT NULL, "traceparent" TEXT, "created_at" TEXT DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')) NOT NULL, "updated_at" TEXT DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')) NOT NULL, PRIMARY KEY ("id"));
CREATE TABLE "mcp_task_global" ("id" TEXT NOT NULL, "caller_subject" TEXT NOT NULL, "caller_json" TEXT, "tool_name" TEXT NOT NULL, "operation_key" TEXT NOT NULL, "idempotency_key" TEXT, "arguments_json" TEXT NOT NULL, "status" TEXT NOT NULL, "status_message" TEXT, "input_requests_json" TEXT, "input_responses_json" TEXT, "result_json" TEXT, "error_json" TEXT, "poll_interval_ms" INTEGER DEFAULT 2000 NOT NULL, "expires_at" TEXT NOT NULL, "traceparent" TEXT, "created_at" TEXT DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')) NOT NULL, "updated_at" TEXT DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')) NOT NULL, PRIMARY KEY ("id"));
CREATE TABLE mcp_task_work_queue ("tenant_id" TEXT NOT NULL, id TEXT DEFAULT (lower(hex(randomblob(16)))) NOT NULL PRIMARY KEY, task_id TEXT NOT NULL, "action" TEXT NOT NULL, state TEXT DEFAULT 'ready' NOT NULL, attempts INTEGER DEFAULT 0 NOT NULL, due_at TEXT DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')) NOT NULL, claim_expires_at TEXT, claim_token TEXT, last_error TEXT, traceparent TEXT, created_at TEXT DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')) NOT NULL, updated_at TEXT DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')) NOT NULL);
CREATE INDEX "idx_mcp_event_log_name_seq" ON "mcp_event_log" ("tenant_id", "name", "seq");
CREATE INDEX "idx_mcp_event_log_seq" ON "mcp_event_log" ("tenant_id", "seq");
CREATE INDEX "idx_mcp_event_log_event_id_name" ON "mcp_event_log" ("tenant_id", "event_id", "name");
CREATE INDEX "idx_mcp_task_caller_id" ON "mcp_task" ("tenant_id", "caller_subject", "id");
`;

/** A tenant-scoped backend: admin runs a statement as the superuser (on SQLite, on the file), past row-level security. */
export interface McpTenantStoreBackend extends McpStoreBackend {
  admin(sql: string, values?: readonly unknown[]): Promise<Record<string, unknown>[]>;
}

/** The tenant-scoped backends of this run: SQLite, and Postgres, as a role row-level security holds, when the environment names one. */
export async function mcpTenantStoreBackends(label: string): Promise<McpTenantStoreBackend[]> {
  const out: McpTenantStoreBackend[] = [];
  const dir = mkdtempSync(join(tmpdir(), `mcp-tenant-${label}-`));
  let files = 0;
  let last: SqlDatabase | undefined;
  let lastFile = '';
  const opened: { close(): void }[] = [];
  out.push({
    name: 'sqlite',
    fieldKeys: MCP_TEST_FIELD_KEYS,
    async fresh() {
      lastFile = join(dir, `mcp-${files++}.db`);
      const db = await openSqlite(lastFile);
      await db.exec(MCP_TENANT_SQLITE_DDL.trim());
      opened.push(db);
      last = db;
      return db;
    },
    async another() {
      const db = await openSqlite(lastFile);
      opened.push(db);
      return db;
    },
    async admin(sql, values = []) {
      return (
        await last!
          .prepare(sql)
          .bind(...(values as never[]))
          .all<Record<string, unknown>>()
      ).results;
    },
    async close() {
      for (const db of opened.splice(0)) db.close();
    },
  });
  const url = process.env.SUPERSCHEMATIC_HTTP_RUNTIME_TEST_DATABASE_URL;
  if (url) {
    const { Pool } = await import('pg');
    const admin = new Pool({ connectionString: url, max: 1 });
    // A role row-level security holds: no superuser, no BYPASSRLS, and a
    // password, which a server off loopback asks of it.
    const role = `mcp_tenant_${label}_${process.pid}`.toLowerCase();
    const password = `pw_${crypto.randomUUID().replaceAll('-', '')}`;
    await admin.query(`DROP ROLE IF EXISTS ${role}`).catch(() => undefined);
    await admin.query(`CREATE ROLE ${role} LOGIN PASSWORD '${password}' NOSUPERUSER NOBYPASSRLS`);
    const roleUrl = new URL(url);
    roleUrl.username = role;
    roleUrl.password = password;
    const pools: { end(): Promise<void> }[] = [];
    const schemas: string[] = [];
    let schemaCount = 0;
    let schema = '';
    const poolOf = () => {
      const pool = new Pool({ connectionString: roleUrl.toString(), max: 6, options: `-c search_path=${schema},public` });
      pools.push(pool);
      return pool as unknown as McpPgPool;
    };
    out.push({
      name: 'postgres',
      fieldKeys: MCP_TEST_FIELD_KEYS,
      async fresh() {
        schema = `mcp_tenant_${label}_${process.pid}_${schemaCount++}`;
        schemas.push(schema);
        await admin.query(`DROP SCHEMA IF EXISTS ${schema} CASCADE`);
        await admin.query(`CREATE SCHEMA ${schema}`);
        await admin.query(`SET search_path TO ${schema}, public; ${MCP_TENANT_POSTGRES_DDL}`);
        await admin.query('SET search_path TO DEFAULT');
        await admin.query(`GRANT USAGE ON SCHEMA ${schema} TO ${role}`);
        await admin.query(`GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA ${schema} TO ${role}`);
        return poolOf();
      },
      async another() {
        return poolOf();
      },
      url: () => `${roleUrl.toString()}${roleUrl.search ? '&' : '?'}options=${encodeURIComponent(`-c search_path=${schema},public`)}`,
      async admin(sql, values = []) {
        const client = await admin.connect();
        try {
          await client.query(`SET search_path TO ${schema}, public`);
          let n = 0;
          return (await client.query(sql.replace(/\?/g, () => `$${++n}`), [...values])).rows;
        } finally {
          await client.query('SET search_path TO DEFAULT').catch(() => undefined);
          client.release();
        }
      },
      async close() {
        await Promise.allSettled(pools.splice(0).map(pool => pool.end()));
        for (const name of schemas.splice(0)) await admin.query(`DROP SCHEMA IF EXISTS ${name} CASCADE`).catch(() => undefined);
        await admin.query(`DROP ROLE IF EXISTS ${role}`).catch(() => undefined);
        await admin.end();
      },
    });
  }
  return out;
}
