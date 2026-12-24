import { describe, expect, test } from 'bun:test';
import { Hono } from 'hono';
import {
  HttpProblem,
  InProcessMemoryStore,
  NoTenantError,
  ObjectNotFoundError,
  TenantContext,
  checkTenantId,
  createTestTenantContext,
  currentTenant,
  formatMemoryStoreKey,
  inMemoryBucket,
  internal,
  isSystemBypass,
  isTenantContext,
  normalizeTenantHost,
  problemBody,
  problemResponse,
  restoreWorkerTenantContext,
  serviceUnavailable,
  tenantBucket,
  tenantMemoryStore,
  withSystemBypass,
  withTenant,
  type MemoryStore,
} from './index.js';
import {
  NotFoundError,
  type Clauses,
  type Orm,
  type OrmDefinition,
  type OrmPool,
  type OrmQueryConfig,
  type OrmQueryResult,
  type PlainRepository,
  type TableStatements,
} from './orm.js';
import { errorHandler, mountOperation, tenantMiddleware } from './hono.js';
import { ormOf } from './orm-postgres.js';
import { sqliteOrm, sqliteOrmPool } from './orm-sqlite.js';
import { openSqlite } from './sqlite.js';
import { queriesOf, type QueryDefinition } from './queries.js';
import { enqueueSqlite, sqliteQueue } from './queue-sqlite.js';
import { workerQueueOf } from './queue-orm.js';
import type { QueueDefinition, QueueStatements } from './queue-core.js';
import { runWorker } from './worker.js';
import { searchTables, type SearchableDefinition } from './search-tables.js';
import { tableCreate, tableRead, type TableOperation } from './table-routes.js';
import type { RequestContext } from './operation.js';
import {
  IdentityService,
  parseIdentityDescriptor,
  postgresRunner,
  sqliteIdentityStore,
  bunSqlite,
  type IdentityDescriptor,
  type PgPool,
} from './identity/index.js';
import { Database } from 'bun:sqlite';

// ---- 1. Opaque TenantContext, checkTenantId, and AsyncLocalStorage propagation ----

describe('opaque TenantContext', () => {
  test('cannot be constructed directly or serialized as JSON', () => {
    expect(() => new TenantContext(Symbol('fake'), 'acme', 'test')).toThrow(TypeError);
    expect(() => new (TenantContext as unknown as new (...args: unknown[]) => TenantContext)('bad', 'acme', 'test')).toThrow(TypeError);

    const ctx = createTestTenantContext('acme', 'acme.example.com');
    expect(ctx.tenantId).toBe('acme');
    expect(ctx.resolvedFrom).toBe('test');
    expect(ctx.host).toBe('acme.example.com');
    expect(Object.isFrozen(ctx)).toBe(true);
    expect(() => ctx.toJSON()).toThrow(TypeError);
    expect(() => JSON.stringify(ctx)).toThrow(TypeError);
    expect(() => JSON.stringify({ tenant: ctx })).toThrow(TypeError);
  });

  test('isTenantContext rejects plain objects and forged prototypes', () => {
    const valid = createTestTenantContext('tenant-alpha');
    const restored = restoreWorkerTenantContext('tenant-beta');
    expect(isTenantContext(valid)).toBe(true);
    expect(isTenantContext(restored)).toBe(true);
    expect(restored.resolvedFrom).toBe('worker');

    expect(isTenantContext(null)).toBe(false);
    expect(isTenantContext(undefined)).toBe(false);
    expect(isTenantContext('tenant-alpha')).toBe(false);
    expect(isTenantContext({ tenantId: 'tenant-alpha', resolvedFrom: 'test' })).toBe(false);
    const forged = Object.assign(Object.create(TenantContext.prototype), { tenantId: 'tenant-alpha', resolvedFrom: 'test' });
    expect(isTenantContext(forged)).toBe(false);
  });

  test('checkTenantId accepts valid ids and rejects dangerous inputs', () => {
    for (const ok of ['acme', 'tenant_123', 'tenant-alpha.1', '550e8400-e29b-41d4-a716-446655440000', 'a'.repeat(128)]) {
      expect(() => checkTenantId(ok)).not.toThrow();
    }
    const bad = [
      '',
      'a'.repeat(129),
      'bad space',
      'bad\ttab',
      'bad\nline',
      'bad\x00nul',
      'bad\x1fctrl',
      'bad\x7fdel',
      'a/b',
      'a\\b',
      '..',
      'a..b',
      'a:b',
      'a*b',
      'a?b',
      'a[b',
      'a]b',
      'a@b',
    ];
    for (const value of bad) {
      expect(() => checkTenantId(value)).toThrow();
      expect(() => createTestTenantContext(value)).toThrow();
      expect(() => restoreWorkerTenantContext(value)).toThrow();
    }
  });

  test('withTenant and withSystemBypass isolate concurrent async flows and nesting', async () => {
    const alpha = createTestTenantContext('alpha');
    const beta = createTestTenantContext('beta');
    expect(currentTenant()).toBeUndefined();
    expect(isSystemBypass()).toBe(false);

    const [seenA, seenB] = await Promise.all([
      withTenant(alpha, async () => {
        await Bun.sleep(15);
        const inside = currentTenant()?.tenantId;
        const bypassed = await withSystemBypass(async () => {
          await Bun.sleep(5);
          return { tenant: currentTenant(), bypass: isSystemBypass() };
        });
        return { inside, after: currentTenant()?.tenantId, bypassed };
      }),
      withTenant(beta, async () => {
        await Bun.sleep(5);
        return currentTenant()?.tenantId;
      }),
    ]);

    expect(seenA.inside).toBe('alpha');
    expect(seenA.after).toBe('alpha');
    expect(seenA.bypassed).toEqual({ tenant: undefined, bypass: true });
    expect(seenB).toBe('beta');
    expect(currentTenant()).toBeUndefined();
    expect(isSystemBypass()).toBe(false);
  });
});

// ---- 2. Hono tenantMiddleware ----

describe('tenantMiddleware', () => {
  test('host mode normalizes Host, propagates TenantContext, skips healthz, and fails closed with uniform 404', async () => {
    const hosts = new Map<string, string>([['acme.example.com', 'tenant-acme']]);
    const reached: string[] = [];
    const app = new Hono();
    app.use(
      '*',
      tenantMiddleware({
        mode: 'host',
        lookupHost: async host => hosts.get(host) ?? null,
      })
    );
    app.get('/healthz', c => c.json({ ok: true, tenant: currentTenant()?.tenantId ?? null }));
    app.get('/readyz', c => c.json({ ready: true }));
    app.get('/items', c => {
      const ambient = currentTenant();
      const onCtx = c.get('tenant' as never) as TenantContext | undefined;
      reached.push(ambient?.tenantId ?? 'none');
      return c.json({
        ambientId: ambient?.tenantId,
        resolvedFrom: ambient?.resolvedFrom,
        host: ambient?.host,
        sameRef: ambient === onCtx,
      });
    });

    expect(normalizeTenantHost('ACME.Example.COM:8443')).toBe('acme.example.com');

    const ok = await app.request('http://acme.example.com/items', { headers: { host: 'ACME.Example.COM:8443' } });
    expect(ok.status).toBe(200);
    expect(await ok.json()).toEqual({
      ambientId: 'tenant-acme',
      resolvedFrom: 'host',
      host: 'acme.example.com',
      sameRef: true,
    });

    const health = await app.request('http://unknown.example.com/healthz', { headers: { host: 'unknown.example.com' } });
    expect(health.status).toBe(200);
    expect(await health.json()).toEqual({ ok: true, tenant: null });

    const ready = await app.request('http://unknown.example.com/readyz', { headers: { host: 'unknown.example.com' } });
    expect(ready.status).toBe(200);

    const unknown = await app.request('http://ghost.example.com/items', { headers: { host: 'ghost.example.com' } });
    expect(unknown.status).toBe(404);
    expect(unknown.headers.get('content-type')).toBe('application/problem+json');
    expect(await unknown.json()).toMatchObject({
      type: 'about:blank',
      title: 'Not Found',
      status: 404,
      code: 'not_found',
      detail: 'Not found',
    });
    expect(reached).toEqual(['tenant-acme']);
  });

  test('path-prefix and issuer-claim modes resolve tenants and fail closed on unknown keys', async () => {
    const keys = new Map<string, string>([['org-a', 'tid-a']]);
    const prefixApp = new Hono();
    prefixApp.use('*', tenantMiddleware({ mode: 'path-prefix', lookupKey: async key => keys.get(key) ?? null }));
    prefixApp.get('/:tenant/ping', c => c.json({ tenant: currentTenant()?.tenantId, from: currentTenant()?.resolvedFrom }));

    const hit = await prefixApp.request('http://app.local/org-a/ping');
    expect(hit.status).toBe(200);
    expect(await hit.json()).toEqual({ tenant: 'tid-a', from: 'path-prefix' });

    const miss = await prefixApp.request('http://app.local/org-missing/ping');
    expect(miss.status).toBe(404);
    expect(await miss.json()).toMatchObject({ code: 'not_found', detail: 'Not found' });

    const claimApp = new Hono();
    claimApp.use(
      '*',
      tenantMiddleware({
        mode: 'issuer-claim',
        issuerClaim: 'org_id',
        extractClaim: (c, claim) => c.req.header(`x-claim-${claim}`) ?? null,
        lookupKey: async key => keys.get(key) ?? null,
      })
    );
    claimApp.get('/ping', c => c.json({ tenant: currentTenant()?.tenantId, from: currentTenant()?.resolvedFrom }));

    const claimHit = await claimApp.request('http://app.local/ping', { headers: { 'x-claim-org_id': 'org-a' } });
    expect(claimHit.status).toBe(200);
    expect(await claimHit.json()).toEqual({ tenant: 'tid-a', from: 'issuer-claim' });

    const claimMiss = await claimApp.request('http://app.local/ping', { headers: { 'x-claim-org_id': 'org-nope' } });
    expect(claimMiss.status).toBe(404);
  });
});

// ---- 3. tenantMemoryStore ----

describe('tenantMemoryStore', () => {
  test('isolates keys and pub/sub channels across tenants with {store}@{tenant}:<name> keys', async () => {
    expect(formatMemoryStoreKey('rate', { name: '@alpha:user:1' })).toBe('rate@alpha:user:1');
    expect(formatMemoryStoreKey('rate', { name: 'user:1' })).toBe('rate:user:1');

    const alpha = createTestTenantContext('alpha');
    const beta = createTestTenantContext('beta');
    const backing = new InProcessMemoryStore('limits');
    const storeA = tenantMemoryStore(backing, alpha);
    const storeB = tenantMemoryStore(backing, beta);

    const ref = { name: 'req/home' };
    expect(await storeA.increment(ref, 60)).toBe(1);
    expect(await storeA.increment(ref, 60)).toBe(2);
    expect(await storeB.count(ref)).toBe(0);
    expect(await storeB.increment(ref, 60)).toBe(1);
    expect(await storeA.count(ref)).toBe(2);

    expect(await storeA.claim({ name: 'key-1' }, 30)).toBe(true);
    expect(await storeA.claim({ name: 'key-1' }, 30)).toBe(false);
    expect(await storeB.claim({ name: 'key-1' }, 30)).toBe(true);

    const seenA: string[] = [];
    const seenB: string[] = [];
    const subA = await storeA.subscribe({ name: 'updates' }, msg => seenA.push(msg));
    const subB = await storeB.subscribe({ name: 'updates' }, msg => seenB.push(msg));
    await storeA.publish({ name: 'updates' }, 'hello-a');
    await storeB.publish({ name: 'updates' }, 'hello-b');
    expect(seenA).toEqual(['hello-a']);
    expect(seenB).toEqual(['hello-b']);

    // Closing one tenant view must not close the backing store for other tenants.
    await storeA.close();
    expect(await storeB.count(ref)).toBe(1);
    await subA.unsubscribe();
    await subB.unsubscribe();
    await backing.close();
  });

  test('verifies formatted keys on backing store and rejects forged TenantContext', async () => {
    const seenKeys: string[] = [];
    const spy: MemoryStore = {
      async increment(ref) {
        seenKeys.push(formatMemoryStoreKey('cache', ref));
        return 1;
      },
      async count(ref) {
        seenKeys.push(formatMemoryStoreKey('cache', ref));
        return 0;
      },
      async claim() {
        return true;
      },
      async delete() {},
      async publish() {},
      async subscribe() {
        return { async close() {} };
      },
      async close() {},
    };

    const scoped = tenantMemoryStore(spy, createTestTenantContext('acme'));
    await scoped.increment({ name: 'item:42' }, 60);
    expect(seenKeys).toEqual(['cache@acme:item:42']);

    expect(() => tenantMemoryStore(spy, { tenantId: 'acme' } as unknown as TenantContext)).toThrow(TypeError);
  });
});

// ---- 4. tenantBucket and inMemoryBucket ----

describe('tenantBucket and inMemoryBucket', () => {
  test('prefixes every object with tenants/<id>/, isolates tenants, strips prefix on reads, and blocks traversal', async () => {
    const raw = inMemoryBucket('uploads');
    const alpha = createTestTenantContext('alpha');
    const beta = createTestTenantContext('beta');
    const bucketA = tenantBucket(raw, alpha);
    const bucketB = tenantBucket(raw, beta);

    const putA = await bucketA.put('docs/report.txt', new TextEncoder().encode('alpha-secret'), { contentType: 'text/plain' });
    const putB = await bucketB.put('docs/report.txt', new TextEncoder().encode('beta-secret'), { contentType: 'text/plain' });
    expect(putA.name).toBe('docs/report.txt');
    expect(putB.name).toBe('docs/report.txt');

    // Underlying bucket stores disjoint prefixed keys.
    const rawListed = await raw.list();
    expect(rawListed.objects.map(o => o.name)).toEqual(['tenants/alpha/docs/report.txt', 'tenants/beta/docs/report.txt']);

    // Each tenant sees only its own objects with the prefix stripped.
    const listA = await bucketA.list({ prefix: 'docs/' });
    expect(listA.objects.map(o => o.name)).toEqual(['docs/report.txt']);
    const headA = await bucketA.head('docs/report.txt');
    expect(headA?.name).toBe('docs/report.txt');
    const gotA = await bucketA.get('docs/report.txt');
    expect(gotA.object.name).toBe('docs/report.txt');
    expect(await new Response(gotA.body).text()).toBe('alpha-secret');
    const gotB = await bucketB.get('docs/report.txt');
    expect(gotB.object.name).toBe('docs/report.txt');
    expect(await new Response(gotB.body).text()).toBe('beta-secret');

    // Deleting in alpha does not affect beta; missing error does not leak tenants/alpha/.
    await bucketA.delete('docs/report.txt');
    expect(await bucketA.head('docs/report.txt')).toBeUndefined();
    expect(await bucketB.head('docs/report.txt')).toBeDefined();
    let missingErr: unknown;
    try {
      await bucketA.get('docs/report.txt');
    } catch (err) {
      missingErr = err;
    }
    expect(missingErr).toBeInstanceOf(ObjectNotFoundError);
    expect((missingErr as Error).message).not.toContain('tenants/alpha');

    // Path traversal attempts are refused.
    for (const bad of ['', '/etc/passwd', '../beta/docs/report.txt', 'docs/../../beta/x', 'a\\b', 'a\0b', '.']) {
      await expect(bucketA.head(bad)).rejects.toThrow();
      await expect(bucketA.put(bad, new Uint8Array([1]))).rejects.toThrow();
    }

    // Forged TenantContext is rejected.
    expect(() => tenantBucket(raw, { tenantId: 'alpha' } as unknown as TenantContext)).toThrow(TypeError);
  });
});

// ---- 5. ORM Tenant Scoping (SQLite E2E + Postgres SET LOCAL) ----

interface ItemRow {
  id: string;
  slug: string;
  title: string;
  deletedAt: Date | null;
}

function makeClauses(dialect: 'sqlite' | 'postgres'): Clauses {
  const isSqlite = dialect === 'sqlite';
  const ph = isSqlite ? '?%d' : '$%d';
  return {
    eq: `%s = ${ph}`,
    gt: `%s > ${ph}`,
    gte: `%s >= ${ph}`,
    lt: `%s < ${ph}`,
    lte: `%s <= ${ph}`,
    ilike: isSqlite ? `%s LIKE ${ph} ESCAPE '\\'` : `%s ILIKE ${ph} ESCAPE '\\'`,
    in: isSqlite ? '%s IN (%s)' : '%s = ANY($%d)',
    isNull: '%s IS NULL',
    isNotNull: '%s IS NOT NULL',
    search: isSqlite ? `%s LIKE ${ph} ESCAPE '\\'` : `%s ILIKE ${ph} ESCAPE '\\'`,
    exists: 'EXISTS (%s)',
    notExists: 'NOT EXISTS (%s)',
    set: `%s = ${ph}`,
    setNull: '%s = NULL',
    pageKey: 'page_key.%s',
    placeholder: ph,
    default: isSqlite ? '' : 'DEFAULT',
    or: ' OR ',
    group: '(%s)',
    where: ' WHERE ',
    and: ' AND ',
    orderBy: ' ORDER BY ',
    orderTerm: '%s %s',
    limit: ' LIMIT %d',
    offset: ' OFFSET %d',
    setExcluded: '%s = EXCLUDED.%s',
    excluded: 'EXCLUDED.%s',
    changed: '(%s) IS DISTINCT FROM (%s)',
    never: 'FALSE',
    null: 'NULL',
    notIn: isSqlite ? '%s NOT IN (%s)' : '%s <> ALL($%d)',
  };
}

function makeItemOrmDef(dialect: 'sqlite' | 'postgres'): OrmDefinition {
  const isSqlite = dialect === 'sqlite';
  const cols = '"id", "slug", "title", "deleted_at"';
  const qCols = '"items"."id", "items"."slug", "items"."title", "items"."deleted_at"';
  const ph = isSqlite ? '?%d' : '$%d';
  const p1 = isSqlite ? '?1' : '$1';
  const statements: TableStatements = {
    columns: cols,
    qualifiedColumns: qCols,
    getOne: `SELECT ${cols} FROM "items" WHERE "id" = ${p1} AND "deleted_at" IS NULL`,
    getMany: isSqlite
      ? `SELECT ${cols} FROM "items" WHERE "id" IN (%s) AND "deleted_at" IS NULL`
      : `SELECT ${cols} FROM "items" WHERE "id" = ANY($1) AND "deleted_at" IS NULL`,
    live: ' AND "deleted_at" IS NULL',
    liveWhere: ' WHERE "deleted_at" IS NULL',
    liveCondition: '"items"."deleted_at" IS NULL',
    findOne: 'SELECT %s FROM "items"%s%s LIMIT 1',
    findMany: 'SELECT %s FROM "items"%s%s%s',
    count: 'SELECT COUNT(*) FROM "items"%s',
    page: 'SELECT %s FROM "items"%s%s LIMIT %d',
    pageAfterKey: '"items"."id" %s %s',
    pageAfter: '(%s, "items"."id") %s ((SELECT %s FROM "items" AS page_key WHERE page_key."id" = %s), %s)',
    pageOrder: ' ORDER BY %s %s',
    pageTiebreak: ', "items"."id" %s',
    pageKeyExists: `SELECT EXISTS (SELECT 1 FROM "items" WHERE "items"."id" = ${p1} AND "items"."deleted_at" IS NULL)`,
    insert: 'INSERT INTO "items" (%s) VALUES (%s) RETURNING %s',
    insertMany: 'INSERT INTO "items" (%s) VALUES %s RETURNING %s',
    update: `UPDATE "items" SET %s WHERE "id" = ${ph}`,
    returning: ` RETURNING ${cols}`,
    updateMany: 'UPDATE "items" SET %s%s',
    updatedAt: '',
    updatedBy: '',
    upsert: isSqlite
      ? `INSERT INTO "items" (%s) VALUES %s ON CONFLICT %s DO UPDATE SET %s%s RETURNING ${cols}`
      : `INSERT INTO "items" (%s) VALUES %s ON CONFLICT %s DO UPDATE SET %s%s RETURNING ${cols}, (xmax = 0) AS _inserted`,
    softDelete: isSqlite
      ? 'UPDATE "items" SET "deleted_at" = ?1 WHERE "id" = ?2 AND "deleted_at" IS NULL'
      : 'UPDATE "items" SET "deleted_at" = $1 WHERE "id" = $2 AND "deleted_at" IS NULL',
    softDeleteMany: isSqlite
      ? 'UPDATE "items" SET "deleted_at" = ?1%s'
      : 'UPDATE "items" SET "deleted_at" = $1%s',
    deleted: ' AND "deleted_at" IS NOT NULL',
    deletedCondition: '"items"."deleted_at" IS NOT NULL',
    delete: `DELETE FROM "items" WHERE "id" = ${p1}`,
    deleteMany: 'DELETE FROM "items"%s',
  };
  return {
    dialect,
    clauses: makeClauses(dialect),
    defaultLimit: 100,
    historyActorCTE: '',
    clearHistoryActor: '',
    tables: {
      items: {
        name: 'Item',
        table: '"items"',
        key: 'id',
        tenantScoped: true,
        tenantColumn: 'tenant_id',
        softDelete: true,
        columns: [
          { name: 'id', column: '"id"', field: 'id', qualified: '"items"."id"', key: true, required: true, filter: ['eq', 'in'], sort: true },
          { name: 'slug', column: '"slug"', field: 'slug', qualified: '"items"."slug"', required: true, filter: ['eq', 'in'], sort: true },
          { name: 'title', column: '"title"', field: 'title', qualified: '"items"."title"', required: true, filter: ['eq', 'contains'], sort: true },
          { name: 'deletedAt', column: '"deleted_at"', field: 'deletedAt', qualified: '"items"."deleted_at"', timestamp: true, audit: 'deletedAt' },
        ],
        uniqueKeys: {
          slug: {
            conflict: '("tenant_id", "slug")',
            keep: '"slug" = "items"."slug"',
            rows: `SELECT ${cols} FROM "items" WHERE ("tenant_id", "slug") IN (VALUES %s)`,
          },
        },
        statements,
      },
    },
  };
}

describe('ORM multi-tenant scoping', () => {
  test('SQLite end-to-end: enforces tenant isolation across CRUD, unique keys, pagination, fail-closed, and system bypass', async () => {
    const db = openSqlite(':memory:');
    try {
      await db.exec(
        'CREATE TABLE "items" ("id" TEXT NOT NULL PRIMARY KEY, "tenant_id" TEXT NOT NULL, "slug" TEXT NOT NULL, "title" TEXT NOT NULL, "deleted_at" TEXT, UNIQUE ("tenant_id", "slug"))'
      );
      const orm = sqliteOrm<{ items: PlainRepository<ItemRow> }>(db, makeItemOrmDef('sqlite'));
      const alpha = createTestTenantContext('alpha');
      const beta = createTestTenantContext('beta');

      // Fail closed without a TenantContext.
      await expect(orm.items.findMany()).rejects.toBeInstanceOf(NoTenantError);
      await expect(orm.items.findOne({ slug: { eq: 'shared' } })).rejects.toBeInstanceOf(NoTenantError);
      await expect(orm.items.getOne('a1')).rejects.toBeInstanceOf(NoTenantError);
      await expect(orm.items.createOne({ id: 'x1', slug: 'shared', title: 'No Tenant' })).rejects.toBeInstanceOf(NoTenantError);
      await expect(orm.items.updateOne('a1', { title: 'Nope' })).rejects.toBeInstanceOf(NoTenantError);
      await expect(orm.items.deleteOne('a1')).rejects.toBeInstanceOf(NoTenantError);

      // Forged TenantContext rejected by inTenant.
      expect(() => orm.inTenant({ tenantId: 'alpha' } as unknown as TenantContext)).toThrow(TypeError);

      // Both tenants can insert the identical @unique slug!
      const itemA1 = await withTenant(alpha, () => orm.items.createOne({ id: 'a1', slug: 'shared', title: 'Alpha One' }));
      const itemA2 = await orm.inTenant(alpha).items.createOne({ id: 'a2', slug: 'alpha-only', title: 'Alpha Two' });
      const itemB1 = await withTenant(beta, () => orm.items.createOne({ id: 'b1', slug: 'shared', title: 'Beta One' }));
      expect(itemA1.slug).toBe('shared');
      expect(itemA2.id).toBe('a2');
      expect(itemB1.slug).toBe('shared');

      // Same tenant inserting duplicate slug fails UNIQUE(tenant_id, slug).
      await expect(withTenant(alpha, () => orm.items.createOne({ id: 'a3', slug: 'shared', title: 'Dup' }))).rejects.toThrow();

      // Reads are strictly scoped per tenant.
      await withTenant(alpha, async () => {
        expect((await orm.items.findMany()).rows.map(r => r.id).sort()).toEqual(['a1', 'a2']);
        expect((await orm.items.findOne({ slug: { eq: 'shared' } }))?.id).toBe('a1');
        await expect(orm.items.getOne('b1')).rejects.toBeInstanceOf(NotFoundError);
        const byIds = await orm.items.getManyByIds(['a1', 'b1']);
        expect([...byIds.keys()]).toEqual(['a1']);
        expect(byIds.get('a1')).toEqual(itemA1);

        const page1 = await orm.items.findPage(undefined, { limit: 1 });
        expect(page1.rows.map(r => r.id)).toEqual(['a1']);
        expect(page1.next).not.toBeNull();
        const page2 = await orm.items.findPage(undefined, { limit: 10, after: page1.next! });
        expect(page2.rows.map(r => r.id)).toEqual(['a2']);
        expect(page2.next).toBeNull();
      });

      // Cross-tenant mutations fail closed (cannot update, delete, or hardDelete another tenant's row).
      await withTenant(beta, async () => {
        await expect(orm.items.updateOne('a1', { title: 'Tampered' })).rejects.toThrow();
        await expect(orm.items.deleteOne('a1')).rejects.toThrow();
        await expect(orm.items.hardDeleteOne('a1')).rejects.toThrow();
        const updatedCount = await orm.items.updateMany({ slug: { eq: 'shared' } }, { title: 'Beta Updated' });
        expect(updatedCount).toBe(1);
      });

      // Alpha's row is completely untouched!
      expect((await orm.inTenant(alpha).items.getOne('a1')).title).toBe('Alpha One');
      expect((await orm.inTenant(beta).items.getOne('b1')).title).toBe('Beta Updated');

      // Upsert on (tenant_id, slug) updates only the active tenant's row.
      const upsertedBeta = await withTenant(beta, () =>
        orm.items.upsertOne({ id: 'b1-new', slug: 'shared', title: 'Beta Upserted' }, ['slug'], { title: 'Beta Upserted' })
      );
      expect(upsertedBeta.title).toBe('Beta Upserted');
      expect((await orm.inTenant(alpha).items.getOne('a1')).title).toBe('Alpha One');

      // System bypass allows cross-tenant reads, while inserts STILL require a TenantContext!
      const allRows = await withSystemBypass(() => orm.items.findMany());
      expect(allRows.rows.map(r => r.id).sort()).toEqual(['a1', 'a2', 'b1']);
      const allViaAsSystem = await orm.asSystem().items.findMany();
      expect(allViaAsSystem.rows.map(r => r.id).sort()).toEqual(['a1', 'a2', 'b1']);
      await expect(orm.asSystem().items.createOne({ id: 'sys-1', slug: 'sys', title: 'Sys' })).rejects.toBeInstanceOf(NoTenantError);
      await expect(withSystemBypass(() => orm.items.createOne({ id: 'sys-2', slug: 'sys', title: 'Sys' }))).rejects.toBeInstanceOf(NoTenantError);

      // Soft delete and hard delete within own tenant.
      const actingOrm = orm.withUser('00000000-0000-4000-8000-000000000001');
      await withTenant(beta, async () => {
        // Beta still cannot soft-delete Alpha's row.
        await expect(actingOrm.items.deleteOne('a2')).rejects.toBeInstanceOf(NotFoundError);
      });
      await withTenant(alpha, async () => {
        await actingOrm.items.deleteOne('a2');
        await expect(orm.items.getOne('a2')).rejects.toBeInstanceOf(NotFoundError);
      });
      // A restore is held to its tenant as the delete is (#1042): beta finds no deleted row of alpha's.
      const restoring = actingOrm as unknown as { items: { restore(id: string): Promise<void> } };
      await expect(restoring.items.restore('a2')).rejects.toBeInstanceOf(NoTenantError);
      await withTenant(beta, async () => {
        await expect(restoring.items.restore('a2')).rejects.toBeInstanceOf(NotFoundError);
      });
      await expect(orm.inTenant(alpha).items.getOne('a2')).rejects.toBeInstanceOf(NotFoundError);
      await withTenant(alpha, async () => {
        await restoring.items.restore('a2');
        expect((await orm.items.getOne('a2')).title).toBe('Alpha Two');
        await actingOrm.items.deleteOne('a2');
        await orm.items.hardDeleteOne('a2');
      });
      expect((await orm.inTenant(alpha).items.findMany()).rows.map(r => r.id)).toEqual(['a1']);
      expect((await orm.inTenant(beta).items.findMany()).rows.map(r => r.id)).toEqual(['b1']);
    } finally {
      db.close();
    }
  });

  test('Postgres mock pool executes SET LOCAL inside a transaction for standalone ops, explicit tx, and bypass', async () => {
    const executed: { text: string; values: unknown[] }[] = [];
    const pool: OrmPool = {
      async query(config: OrmQueryConfig): Promise<OrmQueryResult> {
        executed.push({ text: config.text, values: [...config.values] });
        return { rows: [], rowCount: 0 };
      },
      async connect() {
        return {
          async query(config: OrmQueryConfig): Promise<OrmQueryResult> {
            executed.push({ text: config.text, values: [...config.values] });
            if (config.text.startsWith('SELECT COUNT(*)')) return { rows: [{ count: '0' }], rowCount: 1 };
            return { rows: [], rowCount: 0 };
          },
          release() {},
        };
      },
    };

    const orm: Orm<{ items: PlainRepository<ItemRow> }> = ormOf(pool, makeItemOrmDef('postgres'));
    const alpha = createTestTenantContext('tenant-pg-1');

    // Standalone read on a tenant-scoped Postgres table wraps in BEGIN + set_config + query + COMMIT.
    await withTenant(alpha, () => orm.items.findMany({ slug: { eq: 'hello' } }, { count: false }));
    expect(executed.map(e => e.text)).toEqual([
      'BEGIN',
      "SELECT set_config('app.tenant_id', $1, true)",
      'SELECT "items"."id", "items"."slug", "items"."title", "items"."deleted_at" FROM "items" WHERE "items"."slug" = $1 AND "items"."tenant_id" = $2 AND "deleted_at" IS NULL LIMIT 100',
      'COMMIT',
    ]);
    expect(executed[1]!.values).toEqual(['tenant-pg-1']);
    expect(executed[2]!.values).toEqual(['hello', 'tenant-pg-1']);

    // Explicit transaction with system bypass executes app.tenant_bypass = on.
    executed.length = 0;
    await withSystemBypass(() =>
      orm.transaction(async tx => {
        await tx.items.findMany(undefined, { count: false });
      })
    );
    expect(executed.map(e => e.text)).toEqual([
      'BEGIN',
      "SELECT set_config('app.tenant_bypass', 'on', true)",
      'SELECT "items"."id", "items"."slug", "items"."title", "items"."deleted_at" FROM "items" WHERE "deleted_at" IS NULL LIMIT 100',
      'COMMIT',
    ]);
  });
});

// ---- 6. Declared Queries :tenant(alias) ----

describe('declared queries :tenant(alias)', () => {
  test('substitutes %T{n} on Postgres and SQLite, supports view probes and system bypass, and fails closed', async () => {
    const ran: { text: string; values: unknown[] }[] = [];
    const run = async (text: string, values: unknown[]) => {
      ran.push({ text, values: [...values] });
      return { rows: [] };
    };

    const pgDefs: Record<string, QueryDefinition> = {
      bySlug: {
        text: 'SELECT i."id" FROM "items" i WHERE %T{0} AND i."slug" = $1',
        params: [{ name: 'slug', column: 'slug' }],
        row: [{ name: 'id', column: 'id' }],
        dialect: 'postgres',
        tenant: [{ alias: 'i', table: 'Item', column: 'i."tenant_id"' }],
      },
      viewProbe: {
        text: 'SELECT v."id" FROM "item_view" v WHERE %T{0}',
        params: [],
        row: [{ name: 'id', column: 'id' }],
        dialect: 'postgres',
        tenant: [{ alias: 'v', table: 'ItemView', column: 'src."tenant_id"', probe: 'EXISTS (SELECT 1 FROM "items" src%s AND src."id" = v."id")' }],
      },
    };
    const sqliteDefs: Record<string, QueryDefinition> = {
      bySlug: {
        text: 'SELECT i."id" FROM "items" i WHERE %T{0} AND i."slug" = ?1',
        params: [{ name: 'slug', column: 'slug' }],
        row: [{ name: 'id', column: 'id' }],
        dialect: 'sqlite',
        tenant: [{ alias: 'i', table: 'Item', column: 'i."tenant_id"' }],
      },
    };

    const scope = () => ({ tenant: currentTenant(), bypass: isSystemBypass() });
    const pgQueries = queriesOf(pgDefs, run, 100, () => 'all', scope);
    const sqliteQueries = queriesOf(sqliteDefs, run, 100, () => 'all', scope);
    const alpha = createTestTenantContext('tenant-q1');

    // Fail closed without tenant or bypass.
    await expect(pgQueries.bySlug!({ slug: 'x' })).rejects.toBeInstanceOf(NoTenantError);
    expect(ran).toHaveLength(0);

    // Postgres with active tenant.
    await withTenant(alpha, () => pgQueries.bySlug!({ slug: 'x' }));
    expect(ran[0]).toEqual({
      text: 'SELECT i."id" FROM "items" i WHERE (i."tenant_id" = $2) AND i."slug" = $1',
      values: ['x', 'tenant-q1'],
    });

    // SQLite with active tenant.
    ran.length = 0;
    await withTenant(alpha, () => sqliteQueries.bySlug!({ slug: 'x' }));
    expect(ran[0]).toEqual({
      text: 'SELECT i."id" FROM "items" i WHERE (i."tenant_id" = ?2) AND i."slug" = ?1',
      values: ['x', 'tenant-q1'],
    });

    // View probe with active tenant.
    ran.length = 0;
    await withTenant(alpha, () => pgQueries.viewProbe!());
    expect(ran[0]).toEqual({
      text: 'SELECT v."id" FROM "item_view" v WHERE EXISTS (SELECT 1 FROM "items" src WHERE src."tenant_id" = $1 AND src."id" = v."id")',
      values: ['tenant-q1'],
    });

    // System bypass emits TRUE.
    ran.length = 0;
    await withSystemBypass(() => pgQueries.bySlug!({ slug: 'x' }));
    expect(ran[0]).toEqual({
      text: 'SELECT i."id" FROM "items" i WHERE TRUE AND i."slug" = $1',
      values: ['x'],
    });
  });
});

// ---- 7. Companion subsystems: RowFeatures, Search, Queues & Worker ----

describe('companion subsystems tenant isolation', () => {
  test('rowfeatures references stamp and isolate tenant_id on SQLite', async () => {
    const db = openSqlite(':memory:');
    try {
      const UUID =
        "lower(hex(randomblob(4)) || '-' || hex(randomblob(2)) || '-4' || substr(hex(randomblob(2)), 2) || '-' || substr('89ab', 1 + (random() & 3), 1) || substr(hex(randomblob(2)), 2) || '-' || hex(randomblob(6)))";
      await db.exec('CREATE TABLE "items" ("id" TEXT NOT NULL PRIMARY KEY, "tenant_id" TEXT NOT NULL, "slug" TEXT NOT NULL, "title" TEXT NOT NULL, "deleted_at" TEXT)');
      await db.exec(
        `CREATE TABLE "item_references" ("id" TEXT DEFAULT (${UUID}) NOT NULL PRIMARY KEY, "holder_id" TEXT NOT NULL, "tenant_id" TEXT NOT NULL, "target_table" TEXT NOT NULL, "target_key" TEXT NOT NULL, "role" TEXT NOT NULL, "added_by" TEXT, "added_at" TEXT DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')) NOT NULL, UNIQUE ("tenant_id", "holder_id", "target_table", "target_key", "role"))`
      );
      const base = makeItemOrmDef('sqlite');
      const orm = sqliteOrm<{
        items: PlainRepository<ItemRow>;
        references: {
          add(input: { from: { table: string; key: string }; to: { table: string; key: string }; role?: string }): Promise<void>;
          of(holder: { table: string; key: string }): Promise<{ to: { table: string; key: string }; role: string }[]>;
          remove(input: { from: { table: string; key: string }; to: { table: string; key: string }; role?: string }): Promise<void>;
        };
      }>(db, {
        ...base,
        references: {
          holders: {
            Item: { member: 'items', table: '"item_references"', row: '"holder_id"', maxPerRow: 10, tenantScoped: true },
          },
          targets: {
            Item: { member: 'items', table: '"items"', key: '"id"', tenantScoped: true },
          },
        },
      });
      const alpha = createTestTenantContext('alpha');
      const beta = createTestTenantContext('beta');

      await withTenant(alpha, async () => {
        await orm.items.createOne({ id: 'a1', slug: 's1', title: 'Alpha 1' });
        await orm.items.createOne({ id: 'a2', slug: 's2', title: 'Alpha 2' });
        await orm.references.add({ from: { table: 'Item', key: 'a1' }, to: { table: 'Item', key: 'a2' }, role: 'related' });
      });
      await withTenant(beta, async () => {
        await orm.items.createOne({ id: 'b1', slug: 's1', title: 'Beta 1' });
        await orm.items.createOne({ id: 'b2', slug: 's2', title: 'Beta 2' });
        await orm.references.add({ from: { table: 'Item', key: 'b1' }, to: { table: 'Item', key: 'b2' }, role: 'related' });
      });

      const refsA = await withTenant(alpha, () => orm.references.of({ table: 'Item', key: 'a1' }));
      expect(refsA.map(r => r.to.key)).toEqual(['a2']);

      // Beta cannot read or link Alpha's items.
      await expect(withTenant(beta, () => orm.references.of({ table: 'Item', key: 'a1' }))).rejects.toThrow();
      await expect(orm.references.of({ table: 'Item', key: 'a1' })).rejects.toBeInstanceOf(NoTenantError);
    } finally {
      db.close();
    }
  });

  test('searchTables filters search_index by tenant_id on SQLite FTS5', async () => {
    const db = openSqlite(':memory:');
    try {
      await db.exec('CREATE TABLE "items" ("id" TEXT NOT NULL PRIMARY KEY, "tenant_id" TEXT NOT NULL, "slug" TEXT NOT NULL, "title" TEXT NOT NULL, "deleted_at" TEXT)');
      await db.exec(
        'CREATE TABLE "search_index" ("tenant_id" TEXT NOT NULL, "source_table" TEXT NOT NULL, "source_key" TEXT NOT NULL, "title" TEXT NOT NULL, "body" TEXT NOT NULL DEFAULT \'\', "comments" TEXT NOT NULL DEFAULT \'\', "files" TEXT NOT NULL DEFAULT \'\', "scope" TEXT, "audience" TEXT, "agents" TEXT NOT NULL DEFAULT \'read\', PRIMARY KEY ("tenant_id", "source_table", "source_key"))'
      );
      await db.exec(
        'CREATE VIRTUAL TABLE "search_index_fts" USING fts5(title, body, comments, files, source_table UNINDEXED, source_key UNINDEXED, scope UNINDEXED)'
      );
      await db.exec(
        'INSERT INTO "search_index" ("tenant_id", "source_table", "source_key", "title", "body") VALUES (\'alpha\', \'Item\', \'a1\', \'Quarterly Roadmap\', \'alpha strategy\'), (\'beta\', \'Item\', \'b1\', \'Quarterly Roadmap\', \'beta secret strategy\')'
      );
      await db.exec(
        'INSERT INTO "search_index_fts" (title, body, comments, files, source_table, source_key, scope) VALUES (\'Quarterly Roadmap\', \'alpha strategy\', \'\', \'\', \'Item\', \'a1\', NULL), (\'Quarterly Roadmap\', \'beta secret strategy\', \'\', \'\', \'Item\', \'b1\', NULL)'
      );

      const searchable: SearchableDefinition = {
        index: '"search_index"',
        document: '',
        table: '"items"',
        key: '"id"',
        keyType: 'text',
        tenantScoped: true,
        tenantColumn: 'tenant_id',
        fields: [{ name: 'title', column: '"title"', weight: 'A' }],
      };
      const base = makeItemOrmDef('sqlite');
      const orm = sqliteOrm<{ items: PlainRepository<ItemRow> }>(db, {
        ...base,
        tables: {
          items: { ...base.tables.items!, searchable },
        },
      });
      const alpha = createTestTenantContext('alpha');
      const beta = createTestTenantContext('beta');

      await expect(searchTables(orm, null, { q: 'Roadmap' })).rejects.toBeInstanceOf(NoTenantError);

      const hitsA = await withTenant(alpha, () => searchTables(orm, null, { q: 'Roadmap' }));
      expect(hitsA.items.map(h => h.key)).toEqual(['a1']);
      expect(hitsA.total).toBe(1);

      const hitsB = await withTenant(beta, () => searchTables(orm, null, { q: 'Roadmap' }));
      expect(hitsB.items.map(h => h.key)).toEqual(['b1']);
      expect(hitsB.total).toBe(1);
    } finally {
      db.close();
    }
  });

  test('tenant-scoped queue stamps tenant_id on enqueue, fails closed without tenant, and worker restores TenantContext', async () => {
    const db = openSqlite(':memory:');
    try {
      const NOW = "strftime('%Y-%m-%dT%H:%M:%fZ', 'now')";
      const IN = (s: string) => `strftime('%Y-%m-%dT%H:%M:%fZ', 'now', '+' || (${s}) || ' seconds')`;
      const UUID =
        "lower(hex(randomblob(4)) || '-' || hex(randomblob(2)) || '-4' || substr(hex(randomblob(2)), 2) || '-' || substr('89ab', 1 + (random() & 3), 1) || substr(hex(randomblob(2)), 2) || '-' || hex(randomblob(6)))";
      await db.exec(
        `CREATE TABLE "jobs_queue" ("id" TEXT DEFAULT (${UUID}) NOT NULL PRIMARY KEY, "tenant_id" TEXT NOT NULL, "job_name" TEXT NOT NULL, "state" TEXT DEFAULT 'ready' NOT NULL, "attempts" INTEGER DEFAULT 0 NOT NULL, "due_at" TEXT DEFAULT (${NOW}) NOT NULL, "claim_expires_at" TEXT, "claim_token" TEXT, "last_error" TEXT, "traceparent" TEXT, "created_at" TEXT DEFAULT (${NOW}) NOT NULL, "updated_at" TEXT DEFAULT (${NOW}) NOT NULL)`
      );

      const stmts: QueueStatements = {
        insert: 'INSERT INTO "jobs_queue"',
        dueIn: `strftime('%Y-%m-%dT%H:%M:%fZ', 'now', '+' || (?1) || ' seconds')`,
        expire: `UPDATE "jobs_queue" SET state = 'dead', claim_token = NULL, claim_expires_at = NULL, updated_at = ${NOW} WHERE state = 'claimed' AND claim_expires_at <= ${NOW} AND attempts > ?1`,
        claim: `UPDATE "jobs_queue" SET state = 'claimed', attempts = attempts + 1, claim_token = ${UUID}, claim_expires_at = ${IN('?2')}, updated_at = ${NOW}
WHERE id IN (
  SELECT id FROM "jobs_queue"
  WHERE (state = 'ready' AND due_at <= ${NOW}) OR (state = 'claimed' AND claim_expires_at <= ${NOW})
  ORDER BY due_at, id
  LIMIT ?1
)
RETURNING id, claim_token, attempts, "job_name", traceparent, "tenant_id"`,
        complete: `DELETE FROM "jobs_queue" WHERE id = ?1 AND claim_token = ?2 AND state = 'claimed'`,
        fail: `UPDATE "jobs_queue" SET state = 'dead', last_error = ?5, claim_token = NULL, claim_expires_at = NULL, updated_at = ${NOW} WHERE id = ?1 AND claim_token = ?2 AND state = 'claimed' RETURNING state`,
        extend: `UPDATE "jobs_queue" SET claim_expires_at = ${IN('?3')}, updated_at = ${NOW} WHERE id = ?1 AND claim_token = ?2 AND state = 'claimed'`,
        release: `UPDATE "jobs_queue" SET state = 'ready', attempts = MAX(attempts - 1, 0), claim_token = NULL, claim_expires_at = NULL, updated_at = ${NOW} WHERE id = ?1 AND claim_token = ?2 AND state = 'claimed'`,
        prune: `DELETE FROM "jobs_queue" WHERE id IN (SELECT id FROM "jobs_queue" WHERE state = 'done' LIMIT ?2)`,
        nextDue: `SELECT (julianday(min(due_at)) - julianday(${NOW})) * 86400.0 FROM "jobs_queue" WHERE state = 'ready' AND due_at > ${NOW}`,
        due: `SELECT 1 FROM "jobs_queue" WHERE (state = 'ready' AND due_at <= ${NOW}) OR (state = 'claimed' AND claim_expires_at <= ${NOW}) LIMIT 1`,
      };

      const queueDef: QueueDefinition<{ jobName: string }> = {
        name: 'Jobs',
        table: '"jobs_queue"',
        leaseSeconds: 30,
        retries: 2,
        backoffSeconds: 1,
        maxBackoffSeconds: 60,
        retainSeconds: 0,
        tenantScoped: true,
        fields: [{ name: 'jobName', column: '"job_name"' }],
        statements: stmts,
        sqliteStatements: stmts,
      };

      // Enqueue without active TenantContext fails closed with NoTenantError.
      await expect(enqueueSqlite(db, queueDef, { jobName: 'orphan' })).rejects.toBeInstanceOf(NoTenantError);

      // Enqueue inside alpha and beta tenant contexts.
      const alpha = createTestTenantContext('tenant-alpha');
      const beta = createTestTenantContext('tenant-beta');
      await withTenant(alpha, () => enqueueSqlite(db, queueDef, { jobName: 'job-a' }));
      await withTenant(beta, () => enqueueSqlite(db, queueDef, { jobName: 'job-b' }));

      // Run worker and verify each handler receives the restored TenantContext.
      const observed: { jobName: string; tenantId?: string; resolvedFrom?: string }[] = [];
      const queue = sqliteQueue(db, queueDef);
      const workerQueue = workerQueueOf(queue, async msg => {
        const active = currentTenant();
        observed.push({ jobName: msg.jobName, tenantId: active?.tenantId, resolvedFrom: active?.resolvedFrom });
      });
      await runWorker(workerQueue, { signal: new AbortController().signal, drain: { idleMs: 60 }, idleMs: 10 });

      observed.sort((a, b) => a.jobName.localeCompare(b.jobName));
      expect(observed).toEqual([
        { jobName: 'job-a', tenantId: 'tenant-alpha', resolvedFrom: 'worker' },
        { jobName: 'job-b', tenantId: 'tenant-beta', resolvedFrom: 'worker' },
      ]);
      // Outside the worker handler, no ambient tenant leaks.
      expect(currentTenant()).toBeUndefined();
    } finally {
      db.close();
    }
  });
});

// ---- 8. Per-Tenant Identity, Membership Revocation & Role Scoping ----

const TENANT_IDENTITY_DESCRIPTOR: IdentityDescriptor = {
  version: 1,
  user: {
    type: 'User',
    table: 'users',
    columns: { key: 'id', login: 'email', name: 'name' },
    keyScalar: 'Identity.UUID',
    loginScalar: 'Contact.Email',
    nameScalar: 'Identity.Name',
  },
  session: {
    table: 'sessions',
    columns: {
      id: 'id',
      user: 'user_id',
      tokenHash: 'token_hash',
      createdAt: 'created_at',
      expiresAt: 'expires_at',
      lastSeenAt: 'last_seen_at',
      revokedAt: 'revoked_at',
    },
  },
  credential: {
    table: 'user_credentials',
    columns: {
      id: 'id',
      user: 'user_id',
      passwordHash: 'password_hash',
      passwordChangedAt: 'password_changed_at',
      disabledAt: 'disabled_at',
      pendingAt: 'pending_at',
    },
  },
  role: {
    type: 'UserRole',
    table: 'user_roles',
    columns: { key: 'id', name: 'name', permissions: 'permissions' },
    keyScalar: 'Identity.UUID',
  },
  roleGrant: {
    table: 'user_role_grants',
    columns: { id: 'id', user: 'user_id', role: 'role_id', grantedAt: 'granted_at', tenant: 'tenant_id' },
  },
  roleProposal: {
    table: 'user_role_proposals',
    columns: {
      id: 'id',
      kind: 'kind',
      status: 'status',
      role: 'role_id',
      user: 'user_id',
      roleName: 'role_name',
      permissions: 'permissions',
      proposedBy: 'proposed_by',
      proposedAt: 'proposed_at',
      decidedBy: 'decided_by',
      decidedAt: 'decided_at',
      tenant: 'tenant_id',
    },
  },
  tenancy: {
    tenantTable: 'tenants',
    tenantKey: 'slug',
    hostColumn: 'domain',
    members: {
      table: 'tenant_members',
      columns: {
        id: 'id',
        tenant: 'tenant_id',
        user: 'user_id',
        createdAt: 'created_at',
        revokedAt: 'revoked_at',
      },
    },
  },
};

describe('per-tenant identity and membership enforcement', () => {
  test('descriptor parses tenancy and optional roleGrant/roleProposal tenant columns and rejects unknown keys', () => {
    const parsed = parseIdentityDescriptor(JSON.stringify(TENANT_IDENTITY_DESCRIPTOR));
    expect(parsed.tenancy?.tenantTable).toBe('tenants');
    expect(parsed.tenancy?.members?.table).toBe('tenant_members');
    expect(parsed.roleGrant?.columns.tenant).toBe('tenant_id');
    expect(parsed.roleProposal?.columns.tenant).toBe('tenant_id');

    // Optional hostColumn and members may be omitted.
    const minimal = parseIdentityDescriptor({
      ...TENANT_IDENTITY_DESCRIPTOR,
      tenancy: { tenantTable: 'tenants', tenantKey: 'slug' },
    });
    expect(minimal.tenancy?.hostColumn).toBeUndefined();
    expect(minimal.tenancy?.members).toBeUndefined();

    // Unknown nested member inside tenancy is rejected.
    expect(() =>
      parseIdentityDescriptor({
        ...TENANT_IDENTITY_DESCRIPTOR,
        tenancy: { tenantTable: 'tenants', tenantKey: 'slug', bogus: 'nope' },
      })
    ).toThrow();
  });

  test('one global user holds distinct roles per tenant and revoking one tenant rejects 403 while preserving the other', async () => {
    const rawDb = new Database(':memory:');
    try {
      const UUID =
        "lower(hex(randomblob(4)) || '-' || hex(randomblob(2)) || '-4' || substr(hex(randomblob(2)), 2) || '-' || substr('89ab', 1 + (random() & 3), 1) || substr(hex(randomblob(2)), 2) || '-' || hex(randomblob(6)))";
      rawDb.exec(`
        PRAGMA foreign_keys = ON;
        CREATE TABLE tenants (
          slug TEXT NOT NULL PRIMARY KEY,
          domain TEXT NOT NULL UNIQUE
        );
        CREATE TABLE users (
          id TEXT DEFAULT (${UUID}) NOT NULL PRIMARY KEY,
          email TEXT NOT NULL UNIQUE COLLATE NOCASE,
          name TEXT NOT NULL
        );
        CREATE TABLE sessions (
          id TEXT DEFAULT (${UUID}) NOT NULL PRIMARY KEY,
          user_id TEXT NOT NULL REFERENCES users(id),
          token_hash TEXT NOT NULL UNIQUE,
          created_at TEXT NOT NULL,
          expires_at TEXT NOT NULL,
          last_seen_at TEXT,
          revoked_at TEXT
        );
        CREATE TABLE user_credentials (
          id TEXT DEFAULT (${UUID}) NOT NULL PRIMARY KEY,
          user_id TEXT NOT NULL UNIQUE REFERENCES users(id),
          password_hash TEXT NOT NULL,
          password_changed_at TEXT NOT NULL,
          disabled_at TEXT,
          pending_at TEXT
        );
        CREATE TABLE user_roles (
          id TEXT DEFAULT (${UUID}) NOT NULL PRIMARY KEY,
          name TEXT NOT NULL UNIQUE,
          permissions TEXT NOT NULL DEFAULT '[]'
        );
        CREATE TABLE user_role_grants (
          id TEXT DEFAULT (${UUID}) NOT NULL PRIMARY KEY,
          tenant_id TEXT NOT NULL REFERENCES tenants(slug),
          user_id TEXT NOT NULL REFERENCES users(id),
          role_id TEXT NOT NULL REFERENCES user_roles(id),
          granted_at TEXT NOT NULL,
          UNIQUE (tenant_id, user_id, role_id)
        );
        CREATE TABLE user_role_proposals (
          id TEXT DEFAULT (${UUID}) NOT NULL PRIMARY KEY,
          tenant_id TEXT NOT NULL REFERENCES tenants(slug),
          kind TEXT NOT NULL,
          status TEXT NOT NULL,
          role_id TEXT NOT NULL REFERENCES user_roles(id),
          user_id TEXT REFERENCES users(id),
          role_name TEXT,
          permissions TEXT,
          proposed_by TEXT NOT NULL REFERENCES users(id),
          proposed_at TEXT NOT NULL,
          decided_by TEXT REFERENCES users(id),
          decided_at TEXT
        );
        CREATE TABLE tenant_members (
          id TEXT DEFAULT (${UUID}) NOT NULL PRIMARY KEY,
          tenant_id TEXT NOT NULL REFERENCES tenants(slug),
          user_id TEXT NOT NULL REFERENCES users(id),
          created_at TEXT NOT NULL,
          revoked_at TEXT
        );
        INSERT INTO tenants (slug, domain) VALUES ('alpha', 'alpha.app.test'), ('beta', 'beta.app.test');
      `);

      const store = sqliteIdentityStore(bunSqlite(rawDb), TENANT_IDENTITY_DESCRIPTOR);
      expect(store.hasTenantMembers()).toBe(true);
      expect(await store.resolveTenantByHost('ALPHA.app.test:443')).toBe('alpha');
      expect(await store.resolveTenantByHost('unknown.app.test')).toBeNull();
      expect(await store.resolveTenantByKey('beta')).toBe('beta');
      expect(await store.resolveTenantByKey('missing')).toBeNull();

      const service = new IdentityService({
        store,
        config: { password: { argon2: { memoryKiB: 64, iterations: 1, parallelism: 1 } } },
      });

      const alpha = createTestTenantContext('alpha', 'alpha.app.test');
      const beta = createTestTenantContext('beta', 'beta.app.test');

      // Create global roles and one global user.
      const adminRole = await store.createRole('admin', ['items.read', 'items.write']);
      const viewerRole = await store.createRole('viewer', ['items.read']);
      const reg = await service.register({ login: 'alice@example.com', name: 'Alice', password: 'a strong password' });
      expect(reg.pending).toBe(false);
      const userId = reg.user.id;

      // Granting roles without an active TenantContext fails closed with NoTenantError.
      await expect(store.grantRole(userId, adminRole.id, new Date())).rejects.toBeInstanceOf(NoTenantError);

      // Grant admin in alpha and viewer in beta.
      await withTenant(alpha, () => store.grantRole(userId, adminRole.id, new Date()));
      await withTenant(beta, () => store.grantRole(userId, viewerRole.id, new Date()));

      // Insert active memberships in both alpha and beta.
      const userRow = rawDb.query('SELECT id FROM users LIMIT 1').get() as { id: string };
      rawDb
        .prepare('INSERT INTO tenant_members (tenant_id, user_id, created_at) VALUES (?, ?, ?)')
        .run('alpha', userRow.id, new Date().toISOString());
      rawDb
        .prepare('INSERT INTO tenant_members (tenant_id, user_id, created_at) VALUES (?, ?, ?)')
        .run('beta', userRow.id, new Date().toISOString());

      // Log in with a global cookie session.
      const login = await service.login({ login: 'alice@example.com', password: 'a strong password', session: 'cookie' });
      const cookieHeader = `${service.cookieName}=${login.token}`;
      const reqAlpha = { method: 'GET', host: 'alpha.app.test', headers: new Headers({ cookie: cookieHeader }) };
      const reqBeta = { method: 'GET', host: 'beta.app.test', headers: new Headers({ cookie: cookieHeader }) };

      // Same session yields admin permissions in alpha and viewer permissions in beta!
      const pAlpha = await withTenant(alpha, () => service.authenticate(reqAlpha));
      expect(pAlpha.roles.map(r => r.name)).toEqual(['admin']);
      expect(pAlpha.permissions).toEqual(['items.read', 'items.write']);

      const pBeta = await withTenant(beta, () => service.authenticate(reqBeta));
      expect(pBeta.roles.map(r => r.name)).toEqual(['viewer']);
      expect(pBeta.permissions).toEqual(['items.read']);

      // Revoke membership in alpha only!
      rawDb
        .prepare('UPDATE tenant_members SET revoked_at = ? WHERE tenant_id = ? AND user_id = ?')
        .run(new Date().toISOString(), 'alpha', userRow.id);

      // Alpha immediately rejects with 403 forbidden and does NOT clear the global session cookie!
      let alphaErr: unknown;
      try {
        await withTenant(alpha, () => service.authenticate(reqAlpha));
      } catch (err) {
        alphaErr = err;
      }
      expect(alphaErr).toBeInstanceOf(HttpProblem);
      expect((alphaErr as HttpProblem).status).toBe(403);
      expect((alphaErr as HttpProblem).code).toBe('forbidden');
      expect((alphaErr as HttpProblem).headers?.['set-cookie']).toBeUndefined();

      // The exact same session STILL works in beta!
      const pBetaAfter = await withTenant(beta, () => service.authenticate(reqBeta));
      expect(pBetaAfter.id).toBe(userId);
      expect(pBetaAfter.roles.map(r => r.name)).toEqual(['viewer']);
    } finally {
      rawDb.close();
    }
  });

  test('postgresRunner sets app.tenant_id locally when a TenantContext is active', async () => {
    const queries: { text: string; values: unknown[] }[] = [];
    const pool: PgPool = {
      async query(cfg) {
        queries.push({ text: cfg.text, values: [...cfg.values] });
        return { rows: [], rowCount: 0 };
      },
      async connect() {
        return {
          async query(cfg) {
            queries.push({ text: cfg.text, values: [...cfg.values] });
            return { rows: [], rowCount: 0 };
          },
          release() {},
        };
      },
    };
    const runner = postgresRunner(pool);
    await withTenant(createTestTenantContext('tenant-pg-id'), () =>
      runner.run(function* () {
        yield { kind: 'rows', sql: 'SELECT 1', params: [] };
        return true;
      }, false)
    );
    expect(queries.map(q => q.text)).toEqual([
      'BEGIN',
      "SELECT set_config('app.tenant_id', $1, true)",
      'SELECT 1',
      'COMMIT',
    ]);
    expect(queries[1]!.values).toEqual(['tenant-pg-id']);
  });
});

// ---- 9. Closed RFC 9457 Error-Sanitization Boundary ----

describe('closed error-sanitization boundary', () => {
  test('problemBody and problemResponse always sanitize status >= 500 and omit details/extensions', async () => {
    const cases = [
      internal('ERROR: relation "secret_accounts" violates unique constraint "secret_idx" Key (tenant_id, email)=(alpha, a@b.com)', {
        details: { sql: 'SELECT * FROM secret_accounts', stack: 'at db.ts:12' },
        extensions: { internalCode: 'PG_23505' },
      }),
      new HttpProblem(500, 'raw panic with password=hunter2', { details: { host: '10.0.0.5' } }),
      new HttpProblem(502, 'upstream 10.0.1.9:8080 connection refused', { code: 'upstream_error', details: { ip: '10.0.1.9' } }),
      serviceUnavailable('postgres pool exhausted at 10.0.0.12', { details: { poolSize: 20 } }),
    ];

    for (const problem of cases) {
      const body = problemBody(problem, 'req-safe-1');
      expect(body.detail).toBe('An unexpected error occurred');
      expect('details' in body).toBe(false);
      expect('internalCode' in body).toBe(false);
      expect(body.requestId).toBe('req-safe-1');

      const res = problemResponse(problem, 'req-safe-1');
      const wire = await res.text();
      expect(wire).not.toContain('secret_accounts');
      expect(wire).not.toContain('hunter2');
      expect(wire).not.toContain('10.0.');
      expect(wire).not.toContain('postgres');
      expect(wire).not.toContain('PG_23505');
    }
  });

  test('hono routes and errorHandler map NoTenantError cleanly to 403 forbidden', async () => {
    const app = new Hono();
    app.onError(errorHandler());
    mountOperation(
      app,
      {
        name: 'getItem',
        method: 'GET',
        path: '/api/items',
        auth: { required: false, public: true, permissions: [] },
        pathParams: [],
        queryParams: [],
        bodyParams: [],
      },
      async () => {
        throw new NoTenantError('orm: Item requires an active TenantContext');
      }
    );
    app.get('/raw-no-tenant', () => {
      throw new NoTenantError('missing tenant');
    });

    const opRes = await app.request('/api/items');
    expect(opRes.status).toBe(403);
    expect(await opRes.json()).toMatchObject({
      status: 403,
      code: 'forbidden',
      detail: 'Tenant context is required',
    });

    const rawRes = await app.request('/raw-no-tenant');
    expect(rawRes.status).toBe(403);
    expect(await rawRes.json()).toMatchObject({
      status: 403,
      code: 'forbidden',
      detail: 'Tenant context is required',
    });
  });

  test('table-routes maps 23505 (tenant_id, slug), SQLite UNIQUE, 42501 RLS, and NoTenantError without leakage', async () => {
    const createOp: TableOperation = {
      kind: 'create',
      type: 'Item',
      repository: 'items',
      key: 'id',
      body: ['slug', 'title'],
      view: ['id', 'slug', 'title'],
    };
    const readOp: TableOperation = {
      kind: 'read',
      type: 'Item',
      repository: 'items',
      key: 'id',
      view: ['id', 'slug', 'title'],
    };
    const ctx = {
      method: 'POST',
      path: '/api/items',
      pathParams: {},
      query: new URLSearchParams(),
      headers: new Headers(),
      requestId: 'req-tr',
      principal: null,
      serviceCaller: null,
      signal: new AbortController().signal,
      raw: new Request('http://app.local/api/items'),
      operation: { name: 'createItem', method: 'POST', path: '/api/items', auth: { required: false, public: true, permissions: [] }, pathParams: [], queryParams: [], bodyParams: [] },
    } as RequestContext;

    const fakeOrm = (failWith: unknown) => {
      const repo = {
        def: {
          table: '"items"',
          tenantScoped: true,
          tenantColumn: 'tenant_id',
          columns: [
            { name: 'id', column: '"id"', key: true, required: true, filter: ['eq'] },
            { name: 'slug', column: '"slug"', required: true, filter: ['eq'] },
            { name: 'title', column: '"title"', required: true, filter: ['eq'] },
          ],
        },
        async createOne() {
          throw failWith;
        },
        async findOne() {
          throw failWith;
        },
      };
      const handle = {
        as() {
          return handle;
        },
        withBehaviorCaller() {
          return handle;
        },
        async transaction<T>(fn: (tx: { items: typeof repo }) => Promise<T>): Promise<T> {
          return fn({ items: repo });
        },
      };
      return handle;
    };

    // Postgres 23505 on (tenant_id, slug) -> clean 409 without leaking tenant_id, constraint, or key tuple.
    const pgDup = Object.assign(new Error('duplicate key value violates unique constraint "items_tenant_id_slug_key"'), {
      code: '23505',
      constraint: 'items_tenant_id_slug_key',
      detail: 'Key (tenant_id, slug)=(tenant-secret-1, hello) already exists.',
    });
    let err: unknown;
    try {
      await tableCreate(fakeOrm(pgDup), createOp, ctx, { path: {}, query: {}, input: { slug: 'hello', title: 'Hi' } });
    } catch (e) {
      err = e;
    }
    expect(err).toBeInstanceOf(HttpProblem);
    const dupBody = problemBody(err as HttpProblem, 'req-1');
    expect(dupBody).toMatchObject({ status: 409, code: 'conflict', detail: 'Item with that slug already exists' });
    expect(JSON.stringify(dupBody)).not.toContain('tenant_id');
    expect(JSON.stringify(dupBody)).not.toContain('items_tenant_id_slug_key');
    expect(JSON.stringify(dupBody)).not.toContain('tenant-secret-1');

    // SQLite UNIQUE constraint failed on (items.tenant_id, items.slug) -> same clean 409.
    const sqliteDup = new Error('UNIQUE constraint failed: items.tenant_id, items.slug');
    let errSqlite: unknown;
    try {
      await tableCreate(fakeOrm(sqliteDup), createOp, ctx, { path: {}, query: {}, input: { slug: 'hello', title: 'Hi' } });
    } catch (e) {
      errSqlite = e;
    }
    expect(errSqlite).toBeInstanceOf(HttpProblem);
    expect(problemBody(errSqlite as HttpProblem, 'req-2')).toMatchObject({
      status: 409,
      code: 'conflict',
      detail: 'Item with that slug already exists',
    });

    // Postgres 42501 RLS insufficient_privilege -> clean 403 without leaking table/policy names.
    const rlsErr = Object.assign(new Error('new row violates row-level security policy "items_tenant_isolation" for table "items"'), {
      code: '42501',
    });
    let errRls: unknown;
    try {
      await tableCreate(fakeOrm(rlsErr), createOp, ctx, { path: {}, query: {}, input: { slug: 'hello', title: 'Hi' } });
    } catch (e) {
      errRls = e;
    }
    expect(errRls).toBeInstanceOf(HttpProblem);
    const rlsBody = problemBody(errRls as HttpProblem, 'req-3');
    expect(rlsBody).toMatchObject({ status: 403, code: 'forbidden', detail: 'Access denied' });
    expect(JSON.stringify(rlsBody)).not.toContain('items_tenant_isolation');
    expect(JSON.stringify(rlsBody)).not.toContain('42501');

    // NoTenantError -> clean 403.
    let errNoTenant: unknown;
    try {
      await tableRead(fakeOrm(new NoTenantError('orm: Item requires tenant')), readOp, ctx, { path: { id: 'a1' }, query: {} });
    } catch (e) {
      errNoTenant = e;
    }
    expect(errNoTenant).toBeInstanceOf(HttpProblem);
    expect(problemBody(errNoTenant as HttpProblem, 'req-4')).toMatchObject({
      status: 403,
      code: 'forbidden',
      detail: 'Tenant context is required',
    });
  });
});
