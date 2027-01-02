import { describe, expect, test } from 'bun:test';
import { execute, readRow, runCreate, sqliteRulesStore, tenantRulesStore, type CoreCaller, type RulesHost, type RulesLayout } from './rules';
import { rewriteTenantSql } from './rules-tenant';
import { rulesCore } from './rules.testing';
import { openSqlite } from './sqlite';
import { NoTenantError } from './tenancy';

describe('rewriteTenantSql', () => {
  const tables = new Set(['order', 'order_seats', 'invoice_number_counts', 'user_role_grant']);
  const TENANT_A = '00000000-0000-0000-0000-000000000001';
  const active = () => ({ tenantId: TENANT_A });
  const missing = () => ({});
  const bypass = () => ({ bypass: true });
  const pgPh = (n: number) => `$${n}::uuid`;

  test('stamps tenant_id and ON CONFLICT on inserts into tenant-scoped tables', () => {
    const out = rewriteTenantSql(
      'INSERT INTO "invoice_number_counts" ("scope", "_version", "last") VALUES ($1, $2, $3) ON CONFLICT ("scope") DO NOTHING',
      ['2026', 1, 1],
      tables,
      active,
      pgPh
    );
    expect(out.text).toBe(
      'INSERT INTO "invoice_number_counts" ("tenant_id", "scope", "_version", "last") VALUES ($4::uuid, $1, $2, $3) ON CONFLICT ("tenant_id", "scope") DO NOTHING'
    );
    expect(out.values).toEqual(['2026', 1, 1, TENANT_A]);
  });

  test('scopes SELECT, UPDATE, DELETE, parenthesizes WHERE, and scopes subqueries', () => {
    const sel = rewriteTenantSql('SELECT "id" FROM "order" WHERE "id" = $1 OR "id" = $2 ORDER BY "id"', ['a', 'b'], tables, active, pgPh);
    expect(sel.text).toBe('SELECT "id" FROM "order" WHERE "order"."tenant_id" = $3::uuid AND ("id" = $1 OR "id" = $2) ORDER BY "id"');
    expect(sel.values).toEqual(['a', 'b', TENANT_A]);

    const del = rewriteTenantSql(
      'DELETE FROM "order_seats" WHERE "order_id" = $1 AND NOT EXISTS (SELECT 1 FROM "order" WHERE "id" = $2)',
      ['o1', 'o1'],
      tables,
      active,
      pgPh
    );
    expect(del.text).toBe(
      'DELETE FROM "order_seats" WHERE "tenant_id" = $3::uuid AND ("order_id" = $1 AND NOT EXISTS (SELECT 1 FROM "order" WHERE "order"."tenant_id" = $4::uuid AND ("id" = $2)))'
    );
    expect(del.values).toEqual(['o1', 'o1', TENANT_A, TENANT_A]);
  });

  test('scans a quoted assignment and nested conditions without moving the returning clause', () => {
    const sql = `UPDATE "order" SET "note" = 'ß) WHERE it''s FROM "order"' WHERE EXISTS (SELECT 1 FROM "order_seats" AS s WHERE s."id" = $1 LIMIT 1) OR id = $2 RETURNING "id"`;
    const result = rewriteTenantSql(sql, ['a', 'b'], tables, active, pgPh);
    expect(result.text).toBe(`UPDATE "order" SET "note" = 'ß) WHERE it''s FROM "order"' WHERE "tenant_id" = $3::uuid AND (EXISTS (SELECT 1 FROM "order_seats" AS s WHERE s."tenant_id" = $4::uuid AND (s."id" = $1) LIMIT 1) OR id = $2) RETURNING "id"`);
    expect(result.values).toEqual(['a', 'b', TENANT_A, TENANT_A]);
    expect(rewriteTenantSql('DELETE FROM "order" RETURNING "id"', [], tables, active, pgPh).text)
      .toBe('DELETE FROM "order" WHERE "tenant_id" = $1::uuid RETURNING "id"');
  });

  test('fails closed with NoTenantError when no tenant is active, and bypass refuses inserts', () => {
    expect(() => rewriteTenantSql('SELECT 1 FROM "order" WHERE "id" = $1', ['o1'], tables, missing, pgPh)).toThrow(NoTenantError);
    expect(rewriteTenantSql('SELECT 1 FROM "order" WHERE "id" = $1', ['o1'], tables, bypass, pgPh).text).toBe('SELECT 1 FROM "order" WHERE "id" = $1');
    expect(() => rewriteTenantSql('INSERT INTO "order" ("id") VALUES ($1)', ['o1'], tables, bypass, pgPh)).toThrow(NoTenantError);
  });

  test('passes non-tenant tables through unchanged even without a tenant', () => {
    const out = rewriteTenantSql('SELECT "id" FROM "global_setting" WHERE "id" = $1', ['s1'], tables, missing, pgPh);
    expect(out.text).toBe('SELECT "id" FROM "global_setting" WHERE "id" = $1');
    expect(out.values).toEqual(['s1']);
  });
});

describe('tenantRulesStore + readFilter end-to-end on SQLite', () => {
  const core = rulesCore!;
  const TENANT_A = '00000000-0000-0000-0000-0000000000a1';
  const TENANT_B = '00000000-0000-0000-0000-0000000000b2';
  const caller: CoreCaller = { subject: 'alice', permissions: ['order.place'] };

  const layout: RulesLayout = {
    tenantTables: ['order', 'order_seats', 'card'],
    types: {
      Order: {
        type: 'Order',
        table: 'order',
        key: { field: 'id', column: 'id', type: 'string' },
        version: '_version',
        own: [{ field: 'title', column: 'title', type: 'string' }],
        uses: [
          {
            id: 'status',
            behavior: 'Workflow',
            anchor: 'status',
            member: 'status',
            fields: [
              { name: 'status', field: 'status', column: 'status', type: 'string', value: true },
              { name: 'enteredAt', field: 'statusEnteredAt', column: 'status_entered_at', type: 'Temporal.DateTime', convert: 'epochMillis' },
            ],
            operations: [{ name: 'transition', writes: true }],
          },
          {
            id: 'Rollups',
            behavior: 'Rollups',
            member: 'rollups',
            fields: [],
            operations: [],
          },
        ],
        spec: {
          name: 'Order',
          uses: [
            {
              behavior: 'Workflow',
              anchor: { field: 'status' },
              config: {
                states: ['draft', 'placed'],
                transitions: [{ from: 'draft', to: 'placed', permission: 'order.place' }],
                outcomes: { placed: 'success' },
              },
            },
            {
              behavior: 'Rollups',
              config: {
                rollups: {
                  cards: { schema: 'Card', link: 'order', function: 'count' },
                  byStatus: { schema: 'Card', link: 'order', function: 'countBy', field: 'status' },
                  allDone: { schema: 'Card', link: 'order', function: 'all', gatedStates: ['placed'] },
                },
              },
            },
          ],
          fields: [{ name: 'title', type: 'string' }],
        },
      },
      Card: {
        type: 'Card',
        table: 'card',
        key: { field: 'id', column: 'id', type: 'string' },
        version: '_version',
        own: [
          { field: 'orderId', column: 'order_id', type: 'string' },
          { field: 'audience', column: 'audience', type: 'string' },
        ],
        uses: [
          {
            id: 'status',
            behavior: 'Workflow',
            anchor: 'status',
            member: 'status',
            fields: [
              { name: 'status', field: 'status', column: 'status', type: 'string', value: true },
              { name: 'enteredAt', field: 'statusEnteredAt', column: 'status_entered_at', type: 'Temporal.DateTime', convert: 'epochMillis' },
            ],
            operations: [{ name: 'transition', writes: true }],
          },
        ],
        spec: {
          name: 'Card',
          uses: [
            {
              behavior: 'Workflow',
              anchor: { field: 'status' },
              config: {
                states: ['backlog', 'done'],
                transitions: [{ from: 'backlog', to: 'done' }],
                outcomes: { done: 'success' },
              },
            },
          ],
          fields: [
            { name: 'orderId', type: 'string', relation: { name: 'order', type: 'Order' } },
            { name: 'audience', type: 'string' },
          ],
        },
      },
    },
  };

  async function setupDb() {
    const db = openSqlite(':memory:');
    await db.exec(
      [
        'CREATE TABLE "order" ("tenant_id" TEXT NOT NULL, "id" TEXT PRIMARY KEY, "title" TEXT NOT NULL, "status" TEXT NOT NULL, "status_entered_at" TEXT NOT NULL, "_version" INTEGER NOT NULL DEFAULT 1);',
        'CREATE TABLE "card" ("tenant_id" TEXT NOT NULL, "id" TEXT PRIMARY KEY, "order_id" TEXT NOT NULL, "audience" TEXT NOT NULL, "status" TEXT NOT NULL, "status_entered_at" TEXT NOT NULL, "_version" INTEGER NOT NULL DEFAULT 1);',
      ].join('\n')
    );
    return db;
  }

  test('blocks cross-tenant workflow transition and rollup read, and fails closed without tenant', async () => {
    const db = await setupDb();
    const tenantTables = new Set(layout.tenantTables);
    const hostFor = (tenantId?: string): RulesHost => ({
      core,
      layout,
      store: tenantRulesStore(sqliteRulesStore(db), tenantTables, () => (tenantId ? { tenantId } : {})),
      now: () => 1000,
    });

    const orderId = await runCreate(hostFor(TENANT_A), 'Order', { title: 'A order' }, caller, { id: 'o1' });
    expect(orderId).toBe('o1');

    // Tenant B cannot read or transition Tenant A's order!
    expect(await readRow(hostFor(TENANT_B), 'Order', 'o1')).toBeNull();
    await expect(
      execute(hostFor(TENANT_B), 'Order', {
        caller,
        now: 2000,
        action: { kind: 'operation', key: 'o1', useId: 'status', operation: 'transition', params: { to: 'placed' } },
      })
    ).rejects.toMatchObject({ refusal: { code: 'not_found', status: 404 } });

    await expect(
      execute(hostFor(TENANT_B), 'Order', {
        caller,
        now: 2000,
        action: { kind: 'read', key: 'o1' },
      })
    ).rejects.toMatchObject({ refusal: { code: 'not_found', status: 404 } });

    // No tenant context fails closed with NoTenantError!
    await expect(readRow(hostFor(undefined), 'Order', 'o1')).rejects.toThrow(NoTenantError);

    // Tenant A's row did not move and Tenant A can transition it.
    const rowBefore = await readRow(hostFor(TENANT_A), 'Order', 'o1');
    expect(rowBefore?.owned.status?.status).toBe('draft');
    await execute(hostFor(TENANT_A), 'Order', {
      caller,
      now: 2000,
      action: { kind: 'operation', key: 'o1', useId: 'status', operation: 'transition', params: { to: 'placed' } },
    });
    const rowAfter = await readRow(hostFor(TENANT_A), 'Order', 'o1');
    expect(rowAfter?.owned.status?.status).toBe('placed');
  });

  test('Rollups read_view respects readFilter per caller while Workflow guard still counts hidden rows', async () => {
    const db = await setupDb();
    const tenantTables = new Set(layout.tenantTables);
    const hostFor = (audience: 'public' | 'all'): RulesHost => ({
      core,
      layout,
      store: tenantRulesStore(sqliteRulesStore(db), tenantTables, () => ({ tenantId: TENANT_A })),
      readFilter: (type, args, offset) => {
        if (type === 'Card' && audience === 'public') {
          args.push('public');
          return [`"audience" = ?${offset + 1}`];
        }
        return [];
      },
      now: () => 1000,
    });

    await runCreate(hostFor('all'), 'Order', { title: 'Board 1' }, caller, { id: 'b1' });
    await runCreate(hostFor('all'), 'Card', { orderId: 'b1', audience: 'public' }, caller, { id: 'c1' });
    await runCreate(hostFor('all'), 'Card', { orderId: 'b1', audience: 'secret' }, caller, { id: 'c2' });
    // Move the public card to done; leave the secret card in backlog.
    await execute(hostFor('all'), 'Card', {
      caller,
      now: 2000,
      action: { kind: 'operation', key: 'c1', useId: 'status', operation: 'transition', params: { to: 'done' } },
    });

    // Public caller sees only 1 card (done), never the secret backlog card.
    const publicRead = await execute(hostFor('public'), 'Order', {
      caller,
      now: 3000,
      action: { kind: 'read', key: 'b1' },
    });
    expect(publicRead.result).toEqual({
      Rollups: { values: { cards: 1, byStatus: { done: 1 }, allDone: true } },
    });

    // Privileged caller sees both cards (1 backlog, 1 done).
    const allRead = await execute(hostFor('all'), 'Order', {
      caller,
      now: 3000,
      action: { kind: 'read', key: 'b1' },
    });
    expect(allRead.result).toEqual({
      Rollups: { values: { cards: 2, byStatus: { backlog: 1, done: 1 }, allDone: false } },
    });

    // Even when the public caller triggers the Workflow transition, the guard
    // counts EVERY card (including the hidden backlog card) and vetoes!
    await expect(
      execute(hostFor('public'), 'Order', {
        caller,
        now: 4000,
        action: { kind: 'operation', key: 'b1', useId: 'status', operation: 'transition', params: { to: 'placed' } },
      })
    ).rejects.toMatchObject({ refusal: { code: 'vetoed' } });
  });
});
