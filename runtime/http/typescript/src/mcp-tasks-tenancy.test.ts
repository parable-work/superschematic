import { afterAll, describe, expect, test } from 'bun:test';
import type { Principal } from './auth.js';
import type { SqlDatabase } from './d1.js';
import { identityEventSubscriberPrincipal, identityTaskPrincipal } from './identity/authenticator.js';
import type { IdentityStore, StoredUser } from './identity/store.js';
import {
  DEFAULT_MCP_TASK_TABLE,
  SqlMcpTaskStore,
  mcpTaskCallerOf,
  mcpTaskRunner,
  type McpPgPool,
  type McpSql,
  type McpTaskTable,
  type McpTaskWorkMessage,
  type McpToolSet,
  type RouterMcpBridgeContext,
} from './mcp.js';
import { mcpSqlOf } from './mcp-sql.js';
import { mcpTenantStoreBackends, type McpTenantStoreBackend } from './mcp-sql.testing.js';
import type { QueueDefinition } from './queue-core.js';
import { NoTenantError, createTestTenantContext, currentTenant, withTenant, type TenantContext } from './tenancy.js';

/*
The MCP task set on a tenant-scoped database (#1269): the tasks table and
the work queue tenant-scoped as tenancy's defaultScoped makes them, on
SQLite, and on Postgres, with row-level security forced and the store
connected as a role it holds, when
SUPERSCHEMATIC_HTTP_RUNTIME_TEST_DATABASE_URL names one. One tool, called
in two tenants by one caller with one idempotency key: each tenant has its
own task, whose row and work message hold the tenant; tasks/get,
tasks/update and tasks/cancel read the caller's tenant alone; the runner
runs a task in the tenant its message was claimed in and records the
result there; a call with no tenant is refused; and the prune sweeps every
tenant's. Every statement the store sends for a tenant's call names the
tenant. A tasks table of the deployment (@tenantGlobal) beside a
tenant-scoped work queue still runs each task in its call's tenant. A
task whose tenant is gone, or whose caller left it, fails and runs
nothing.
*/

const backends: readonly McpTenantStoreBackend[] = await mcpTenantStoreBackends('tasks');
afterAll(() => Promise.all(backends.map(backend => backend.close())));

const tools = [{ name: 'export.run', operation: 'exports.run', task: { mode: 'optional' as const, cancellable: true } }];

const alice = JSON.stringify(['user:alice', null]);
const alicePrincipal = { subject: 'user:alice', deployable: null, permissions: ['exports.run'] };

const ACME = '0b8a6c1e-3f0d-4b8e-9a51-7c2d4e6f8a10';
const GLOBEX = '5d2e8f4a-1c7b-4e3d-8b9a-0f6c2d4e8a21';
const acme = createTestTenantContext(ACME);
const globex = createTestTenantContext(GLOBEX);

const table: McpTaskTable = { ...DEFAULT_MCP_TASK_TABLE, tenant: 'tenant_id' };
/** The tasks table as @tenantGlobal() leaves it: no tenant column. */
const globalTable: McpTaskTable = { ...DEFAULT_MCP_TASK_TABLE, table: 'mcp_task_global' };

/** The @mcpTasks("work") queue, tenant-scoped as defaultScoped makes a queue. */
const work: QueueDefinition<McpTaskWorkMessage> = {
  name: 'McpTaskWork',
  table: 'mcp_task_work_queue',
  retries: 2,
  backoffSeconds: 1,
  maxBackoffSeconds: 60,
  leaseSeconds: 30,
  retainSeconds: 0,
  tenantScoped: true,
  fields: [
    { name: 'taskId', column: 'task_id', uuid: true },
    { name: 'action', column: '"action"' },
  ],
  statements: { insert: 'INSERT INTO mcp_task_work_queue', expire: '', claim: '', complete: '', fail: '', extend: '', release: '', prune: '' },
  sqliteStatements: { insert: 'INSERT INTO mcp_task_work_queue', expire: '', claim: '', complete: '', fail: '', extend: '', release: '', prune: '' },
};

const as = <T>(tenant: TenantContext, fn: () => Promise<T>): Promise<T> => withTenant(tenant, fn);

/** Every tenant's task rows, read past row-level security, with their tenants. */
async function taskRows(backend: McpTenantStoreBackend): Promise<Array<{ readonly id: string; readonly tenantId: string; readonly status: string }>> {
  const rows = await backend.admin('SELECT CAST(id AS TEXT) AS id, CAST(tenant_id AS TEXT) AS tenant_id, status FROM mcp_task ORDER BY tenant_id');
  return rows.map(row => ({ id: String(row.id), tenantId: String(row.tenant_id), status: String(row.status) }));
}

/** Every tenant's work messages, read past row-level security, with their tenants, in the order they were written. */
async function workRows(backend: McpTenantStoreBackend): Promise<Array<McpTaskWorkMessage & { readonly tenantId: string }>> {
  const rows = await backend.admin('SELECT CAST(tenant_id AS TEXT) AS tenant_id, CAST(task_id AS TEXT) AS task_id, "action" FROM mcp_task_work_queue ORDER BY created_at, "action"');
  return rows.map(row => ({ tenantId: String(row.tenant_id), taskId: String(row.task_id), action: String(row.action) as McpTaskWorkMessage['action'] }));
}

/** A bridge that records the tenant and the principal each call ran with. */
function recordingBridge(calls: { tenant: string | undefined; principal: Principal | null; args: unknown }[]): (context: RouterMcpBridgeContext) => McpToolSet {
  return context => ({
    list: () => [],
    call: async (_name, args) => {
      calls.push({ tenant: currentTenant()?.tenantId, principal: context.principal, args });
      return { result: { ranIn: currentTenant()?.tenantId } };
    },
  });
}

const subjectOf = (caller: string) => {
  const { subject } = mcpTaskCallerOf(caller);
  return subject ? { subject, permissions: ['exports.run'] } : null;
};

for (const backend of backends) {
  describe(`MCP tasks on a tenant-scoped database on ${backend.name} (#1269)`, () => {
    const storeOver = (db: McpPgPool | SqlDatabase | McpSql, names: McpTaskTable = table) => new SqlMcpTaskStore(db, { tools, table: names, work });

    test("each tenant's task is its own, with its row and its work message", async () => {
      const store = storeOver(await backend.fresh());
      const call = () => store.create({ caller: alice, callerPrincipal: alicePrincipal, tool: 'export.run', args: { format: 'csv' }, idempotencyKey: 'k1' });
      const inAcme = await as(acme, call);
      const inGlobex = await as(globex, call);
      // One caller, one key, two tenants: a key is its tenant's.
      expect(inGlobex.taskId).not.toBe(inAcme.taskId);
      // A repeat in the same tenant answers the task it made.
      expect((await as(acme, call)).taskId).toBe(inAcme.taskId);

      const acmeKey = (await as(acme, () => store.load(inAcme.taskId)))!.key;
      const globexKey = (await as(globex, () => store.load(inGlobex.taskId)))!.key;
      expect((await taskRows(backend)).map(row => [row.tenantId, row.id])).toEqual([
        [ACME, acmeKey],
        [GLOBEX, globexKey],
      ]);
      expect(await workRows(backend)).toEqual([
        { tenantId: ACME, taskId: acmeKey, action: 'start' },
        { tenantId: GLOBEX, taskId: globexKey, action: 'start' },
      ]);

      // The caller's tenant alone: the same caller at the other tenant finds no task.
      expect((await as(acme, () => store.get(alice, inAcme.taskId)))?.status).toBe('working');
      expect(await as(globex, () => store.get(alice, inAcme.taskId))).toBeUndefined();
      expect(await as(globex, () => store.load(inAcme.taskId))).toBeUndefined();
      await expect(as(globex, () => store.cancel(alice, inAcme.taskId))).rejects.toThrow('Unknown task');
      await expect(as(globex, () => store.update(alice, inAcme.taskId, {}))).rejects.toThrow('Unknown task');
      // A worker of the other tenant records nothing on it.
      expect(await as(globex, () => store.complete(inAcme.taskId, { content: [] }))).toBeUndefined();
      expect(await as(globex, () => store.fail(inAcme.taskId, { code: -32603, message: 'no' }))).toBeUndefined();
      expect((await as(acme, () => store.get(alice, inAcme.taskId)))?.status).toBe('working');

      // A cancel in its own tenant writes its message under that tenant.
      expect((await as(acme, () => store.cancel(alice, inAcme.taskId))).status).toBe('cancelled');
      expect((await workRows(backend)).filter(row => row.action === 'cancel')).toEqual([{ tenantId: ACME, taskId: acmeKey, action: 'cancel' }]);
      expect((await as(globex, () => store.get(alice, inGlobex.taskId)))?.status).toBe('working');
    });

    test('the runner runs a task in the tenant of its message and records the result there', async () => {
      const db = await backend.fresh();
      const store = storeOver(db);
      const inAcme = await as(acme, () => store.create({ caller: alice, callerPrincipal: alicePrincipal, tool: 'export.run', args: { n: 1 } }));
      const inGlobex = await as(globex, () => store.create({ caller: alice, callerPrincipal: alicePrincipal, tool: 'export.run', args: { n: 2 } }));
      const calls: { tenant: string | undefined; principal: Principal | null; args: unknown }[] = [];
      // A worker opens the set again, over another connection.
      const worker = storeOver(await backend.another());
      const runner = mcpTaskRunner({ tasks: worker, tools: recordingBridge(calls), principalOf: subjectOf });
      const messages = await workRows(backend);
      expect(messages.map(message => message.tenantId)).toEqual([ACME, GLOBEX]);

      // A message handled in another tenant than its own finds no task and runs nothing.
      await as(globex, () => runner.handle({ taskId: messages[0]!.taskId, action: 'start' }));
      expect(calls).toEqual([]);
      expect((await as(acme, () => store.get(alice, inAcme.taskId)))?.status).toBe('working');

      // Each message in the tenant its row holds, as a worker restores it.
      for (const message of messages) {
        await as(createTestTenantContext(message.tenantId), () => runner.handle({ taskId: message.taskId, action: message.action }));
      }
      expect(calls.map(call => [call.tenant, call.principal?.subject, call.args])).toEqual([
        [ACME, 'user:alice', { n: 1 }],
        [GLOBEX, 'user:alice', { n: 2 }],
      ]);
      const done = await as(acme, () => store.get(alice, inAcme.taskId));
      expect(done?.status).toBe('completed');
      expect((done?.result as { structuredContent?: unknown })?.structuredContent).toEqual({ ranIn: ACME });
      expect(((await as(globex, () => store.get(alice, inGlobex.taskId)))?.result as { structuredContent?: unknown })?.structuredContent).toEqual({ ranIn: GLOBEX });
      expect((await taskRows(backend)).map(row => [row.tenantId, row.status])).toEqual([
        [ACME, 'completed'],
        [GLOBEX, 'completed'],
      ]);
    });

    test('a call with no tenant is refused', async () => {
      const store = storeOver(await backend.fresh());
      const created = await as(acme, () => store.create({ caller: alice, callerPrincipal: alicePrincipal, tool: 'export.run', args: {} }));
      await expect(store.create({ caller: alice, callerPrincipal: alicePrincipal, tool: 'export.run', args: {} })).rejects.toBeInstanceOf(NoTenantError);
      await expect(store.get(alice, created.taskId)).rejects.toBeInstanceOf(NoTenantError);
      await expect(store.load(created.taskId)).rejects.toBeInstanceOf(NoTenantError);
      await expect(store.cancel(alice, created.taskId)).rejects.toBeInstanceOf(NoTenantError);
      await expect(store.update(alice, created.taskId, {})).rejects.toBeInstanceOf(NoTenantError);
      await expect(store.complete(created.taskId, { content: [] })).rejects.toBeInstanceOf(NoTenantError);
      expect(await taskRows(backend)).toHaveLength(1);
      // A runner with no tenant fails its message rather than run the task.
      const calls: { tenant: string | undefined; principal: Principal | null; args: unknown }[] = [];
      const runner = mcpTaskRunner({ tasks: store, tools: recordingBridge(calls), principalOf: subjectOf });
      await expect(runner.handle({ taskId: (await workRows(backend))[0]!.taskId, action: 'start' })).rejects.toBeInstanceOf(NoTenantError);
      expect(calls).toEqual([]);
    });

    test("the prune sweeps every tenant's expired tasks, with no tenant", async () => {
      let now = Date.parse('2026-07-28T00:00:00.000Z');
      const store = new SqlMcpTaskStore(await backend.fresh(), { tools, table, work, now: () => now });
      await as(acme, () => store.create({ caller: alice, tool: 'export.run', args: {}, ttlMs: 1000 }));
      await as(globex, () => store.create({ caller: alice, tool: 'export.run', args: {}, ttlMs: 1000 }));
      const kept = await as(globex, () => store.create({ caller: alice, tool: 'export.run', args: {}, ttlMs: 60_000 }));
      now += 1000;
      expect(await store.prune(10)).toBe(2);
      expect((await taskRows(backend)).map(row => row.tenantId)).toEqual([GLOBEX]);
      expect((await as(globex, () => store.get(alice, kept.taskId)))?.status).toBe('working');
    });

    test("every statement of a tenant's call names the tenant", async () => {
      const sql = mcpSqlOf(await backend.fresh());
      const sent: { sql: string; values: readonly unknown[]; scope: unknown }[] = [];
      const recording: McpSql = {
        dialect: sql.dialect,
        query: (text, values, scope) => {
          sent.push({ sql: text, values: values ?? [], scope });
          return sql.query(text, values, scope);
        },
        atomic: (steps, scope) => {
          for (const step of steps) if ('sql' in step) sent.push({ sql: step.sql, values: step.values, scope });
          return sql.atomic(steps, scope);
        },
        transaction: (fn, scope) => sql.transaction(fn, scope),
      };
      const store = storeOver(recording);
      await as(acme, async () => {
        const made = await store.create({ caller: alice, callerPrincipal: alicePrincipal, tool: 'export.run', args: {}, idempotencyKey: 'k' });
        await store.get(alice, made.taskId);
        await store.setInputRequired(made.taskId, { confirm: { method: 'elicitation/create', params: {} } });
        await store.update(alice, made.taskId, { confirm: { action: 'accept' } });
        await store.setProgress(made.taskId, 'half way');
        await store.cancel(alice, made.taskId);
        await store.complete(made.taskId, { content: [] });
        await store.fail(made.taskId, { code: -32603, message: 'late' });
      });
      const onTasks = sent.filter(statement => statement.sql.includes('"mcp_task"'));
      expect(onTasks.length).toBeGreaterThanOrEqual(8);
      for (const statement of onTasks) {
        expect(statement.sql).toContain('"tenant_id"');
        expect(statement.values).toContain(ACME);
        expect(statement.scope).toEqual({ tenantId: ACME });
      }
      // The idempotency lock, which names no table, is the tenant's too.
      for (const statement of sent.filter(s => s.sql.includes('pg_advisory_xact_lock'))) expect(String(statement.values[0])).toContain(ACME);
      // The prune names none: it runs under the bypass.
      sent.length = 0;
      await store.prune(10);
      expect(sent.map(statement => statement.scope)).toEqual([{ bypass: true }]);
    });

    test("a tasks table of the deployment runs each task in its call's tenant, through the tenant-scoped work queue", async () => {
      const db = await backend.fresh();
      const store = storeOver(db, globalTable);
      const inAcme = await as(acme, () => store.create({ caller: alice, callerPrincipal: alicePrincipal, tool: 'export.run', args: { n: 1 } }));
      const inGlobex = await as(globex, () => store.create({ caller: alice, callerPrincipal: alicePrincipal, tool: 'export.run', args: { n: 2 } }));
      const messages = await workRows(backend);
      expect(messages.map(message => message.tenantId)).toEqual([ACME, GLOBEX]);
      const calls: { tenant: string | undefined; principal: Principal | null; args: unknown }[] = [];
      const runner = mcpTaskRunner({ tasks: storeOver(await backend.another(), globalTable), tools: recordingBridge(calls), principalOf: subjectOf });
      for (const message of messages) {
        await as(createTestTenantContext(message.tenantId), () => runner.handle({ taskId: message.taskId, action: message.action }));
      }
      expect(calls.map(call => [call.tenant, call.args])).toEqual([
        [ACME, { n: 1 }],
        [GLOBEX, { n: 2 }],
      ]);
      // What the global table costs: a task is its caller's alone, in any tenant the caller is in.
      expect((await as(globex, () => store.get(alice, inAcme.taskId)))?.status).toBe('completed');
      expect((await as(acme, () => store.get(alice, inGlobex.taskId)))?.status).toBe('completed');
      expect(await as(globex, () => store.get(JSON.stringify(['user:bob', null]), inAcme.taskId))).toBeUndefined();
    });

    test('a task whose tenant is gone, or whose caller left it, fails with the reason and runs nothing', async () => {
      const store = storeOver(await backend.fresh());
      const user: StoredUser = { id: 'user:alice', login: 'alice', name: 'Alice', disabled: false, pending: false, roles: [{ name: 'agent', permissions: ['exports'] } as unknown as StoredUser['roles'][number]] };
      const tenants = new Set([ACME, GLOBEX]);
      const members = new Set([`${ACME}/user:alice`, `${GLOBEX}/user:alice`]);
      const identity = {
        store: {
          getUser: async () => user,
          hasTenants: () => true,
          resolveTenantByKey: async (key: string) => (tenants.has(key) ? key : null),
          hasTenantMembers: () => true,
          isTenantMember: async (tenantId: string, userId: string) => members.has(`${tenantId}/${userId}`),
        } as unknown as IdentityStore,
      };
      const calls: { tenant: string | undefined; principal: Principal | null; args: unknown }[] = [];
      const runner = mcpTaskRunner({ tasks: store, tools: recordingBridge(calls), principalOf: identityTaskPrincipal(identity) });
      const run = async (tenant: TenantContext) => {
        const made = await as(tenant, () => store.create({ caller: alice, callerPrincipal: alicePrincipal, tool: 'export.run', args: {} }));
        await as(tenant, async () => runner.handle({ taskId: (await store.load(made.taskId))!.key, action: 'start' }));
        return as(tenant, () => store.get(alice, made.taskId));
      };

      // A member of a tenant that stands: the task runs there.
      expect((await run(acme))?.status).toBe('completed');
      expect(calls.map(call => call.tenant)).toEqual([ACME]);

      // The caller left the tenant after the call.
      members.delete(`${ACME}/user:alice`);
      const left = await run(acme);
      expect(left?.status).toBe('failed');
      expect(left?.error).toEqual({
        code: -32603,
        message: `the task's caller could not be established: user user:alice is no longer a member of tenant ${ACME}, which the task was made in`,
      });

      // The tenant is gone.
      tenants.delete(GLOBEX);
      const gone = await run(globex);
      expect(gone?.status).toBe('failed');
      expect(gone?.error).toEqual({
        code: -32603,
        message: `the task's caller could not be established: tenant ${GLOBEX}, which the task was made in, is gone`,
      });
      expect(calls).toHaveLength(1);

      // A webhook subscriber's lookup is as it was: no membership is asked of it here.
      expect((await as(acme, () => identityEventSubscriberPrincipal(identity)({ subject: 'user:alice', kind: 'user' })))?.subject).toBe('user:alice');
    });
  });
}
