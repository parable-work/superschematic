// One search index per environment (#740) over a tenant's rows, under
// row-level security. TestTenantScopedEnvironmentSearchEndToEnd generates a
// source database and the search database, each table of both a
// Workspace's, applies each create.sql in a schema of its own and runs these
// cases as a role the policies of both databases hold. A source's index
// rows and its grants' reach are copied, and copied again, in the tenant or
// as the system, and a search answers the tenant's rows alone.
import { afterAll, beforeAll, beforeEach, describe, expect, test } from 'bun:test';
import { createTestTenantContext, withTenant, type Principal } from '@superschematic/http-runtime';
import {
  indexEnvironmentSearch,
  issueGrant,
  reindexEnvironmentSearch,
  searchEnvironment,
  uuidToDb,
  type EnvironmentCopy,
  type EnvironmentIndex,
} from '@superschematic/http-runtime/postgres';
import { createOrm, type TenantSearchDbOrm } from './orm';
import { createOrm as createIndexOrm, environmentSearch } from '../tenant-index-db/orm';
import { alice, bob, database, heldBy, type HeldDatabase, type TestDatabase } from './harness';

const alpha = createTestTenantContext('00000000-0000-4000-8000-0000000000a1');
const beta = createTestTenantContext('00000000-0000-4000-8000-0000000000b2');
const reader: Principal = { subject: alice, permissions: [] };

describe('Postgres', () => {
  let source: TestDatabase;
  let search: TestDatabase;
  let heldSource: HeldDatabase;
  let heldSearch: HeldDatabase;
  let orm: TenantSearchDbOrm;
  let index: EnvironmentIndex;
  let copy: EnvironmentCopy;
  let ours: string;
  let theirs: string;

  beforeAll(async () => {
    source = await database('ts_orm_tenancy_env_source');
    search = await database('ts_orm_tenancy_env_index', new URL('../tenant-index-db/create.sql', import.meta.url));
    heldSource = await heldBy(source);
    heldSearch = await heldBy(search);
    for (const db of [source, search]) await db.pool.query(`INSERT INTO workspace (id, name) VALUES ($1, 'Alpha'), ($2, 'Beta')`, [alpha.tenantId, beta.tenantId]);
    orm = createOrm(heldSource.pool, alice);
    index = { orm: createIndexOrm(heldSearch.pool), definition: environmentSearch };
    copy = { database: 'app', index };
    await createOrm(source.pool, alice).role.createOne({ name: 'viewer', permissions: [], reaches: [] } as never);
  });

  afterAll(async () => {
    for (const held of [heldSource, heldSearch]) await held?.drop();
    for (const db of [source, search]) await db?.drop();
  });

  beforeEach(async () => {
    await source.pool.query('DELETE FROM project; DELETE FROM search_index; DELETE FROM "grant"');
    await search.pool.query('DELETE FROM environment_search_index');
    ours = ((await orm.inTenant(alpha).project.createOne({ title: 'Harbour lights' } as never)) as any).id;
    theirs = ((await orm.inTenant(beta).project.createOne({ title: 'Harbour bridge' } as never)) as any).id;
  });

  const indexRow = (as: TenantSearchDbOrm, id: string) => indexEnvironmentSearch(as, copy, { sourceTable: 'Project', sourceKey: uuidToDb(id) });
  const found = async (tenant: typeof alpha, as: Principal = reader): Promise<string[]> =>
    (await withTenant(tenant, () => searchEnvironment(index, { app: orm }, as, { q: 'harbour' }))).items.map(hit => hit.key);

  test("a row is copied to its tenant's index, on Postgres", async () => {
    expect(await indexRow(orm.inTenant(alpha), ours)).toBe('indexed');
    expect(await withTenant(beta, () => indexRow(orm, theirs))).toBe('indexed');
    expect(await found(alpha)).toEqual([ours]);
    expect(await found(beta)).toEqual([theirs]);
  });

  test("a reindex keeps every row it copied, a tenant's or every tenant's, on Postgres", async () => {
    await indexRow(orm.inTenant(alpha), ours);
    await indexRow(orm.inTenant(beta), theirs);
    expect(await withTenant(alpha, () => reindexEnvironmentSearch(orm, copy))).toBe(1);
    expect(await found(alpha)).toEqual([ours]);
    expect(await found(beta)).toEqual([theirs]);
    expect(await reindexEnvironmentSearch(orm, copy)).toBe(2);
    expect(await found(alpha)).toEqual([ours]);
    expect(await found(beta)).toEqual([theirs]);
  });

  test("a grant's reach is copied to the rows of its tenant, on Postgres", async () => {
    const as = orm.inTenant(alpha);
    await indexRow(as, ours);
    const { grant } = await issueGrant(as, { holder: bob, holderKind: 'party', role: 'viewer', targetType: 'Project', targetId: ours });
    const party: Principal = { subject: bob, kind: 'party', permissions: [], grants: [{ id: String(grant.id), targetType: 'Project', targetId: ours, reaches: {} }] };
    expect(await found(alpha, party)).toEqual([]);
    expect(await indexEnvironmentSearch(as, copy, { sourceTable: 'Grant', sourceKey: uuidToDb(String(grant.id)) })).toBe('grant');
    expect(await found(alpha, party)).toEqual([ours]);
    expect(await found(beta, party)).toEqual([]);
  });
});
