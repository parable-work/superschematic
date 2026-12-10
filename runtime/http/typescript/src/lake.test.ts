import { describe, expect, it } from 'bun:test';
import {
  compileLakeSelectSql,
  createLakeRoutes,
  DEFAULT_LAKE_MANIFEST_PATH,
  DEFAULT_LAKE_QUERY_PATH,
  LAKE_PROTOCOL_VERSION,
  LakeValidationError,
  type LakeManifest,
} from './lake';

const SQLITE_MANIFEST: LakeManifest = {
  protocolVersion: LAKE_PROTOCOL_VERSION,
  service: 'prospect-tracker-db',
  revision: 'rev-123',
  queryEndpoint: DEFAULT_LAKE_QUERY_PATH,
  dialect: 'sqlite',
  tables: [
    {
      name: 'deal_notes',
      sqlTable: 'deal_notes',
      primaryKey: ['id'],
      updatedAtColumn: 'updated_at',
      columns: [
        { name: 'id', type: 'string', scalarRef: 'Identity.UUID', nullable: false },
        { name: 'prospect_id', type: 'string', nullable: false },
        { name: 'note', type: 'string', nullable: false },
        { name: 'amount_cents', type: 'int64', nullable: true },
        { name: 'updated_at', type: 'timestamp', nullable: false },
      ],
    },
  ],
};

describe('live lake runtime', () => {
  it('compiles strictly parameterized SQLite and PostgreSQL queries', () => {
    const sqlite = compileLakeSelectSql(SQLITE_MANIFEST, {
      table: 'deal_notes',
      columns: ['id', 'note'],
      filters: [
        { column: 'prospect_id', op: 'eq', value: 'p_1' },
        { column: 'amount_cents', op: 'gte', value: 1000 },
        { column: 'note', op: 'is_not_null' },
      ],
      limit: 25,
    });
    expect(sqlite.sql).toBe(
      'SELECT "id" AS "id", "note" AS "note" FROM "deal_notes" WHERE "prospect_id" = ? AND "amount_cents" >= ? AND "note" IS NOT NULL LIMIT ?',
    );
    expect(sqlite.params).toEqual(['p_1', 1000, 25]);

    const pgManifest: LakeManifest = { ...SQLITE_MANIFEST, dialect: 'postgres' };
    const pg = compileLakeSelectSql(pgManifest, {
      table: 'deal_notes',
      filters: [{ column: 'prospect_id', op: 'in', values: ['p_1', 'p_2'] }],
      limit: 50,
    });
    expect(pg.sql).toBe(
      'SELECT "id" AS "id", "prospect_id" AS "prospect_id", "note" AS "note", "amount_cents" AS "amount_cents", "updated_at" AS "updated_at" FROM "deal_notes" WHERE "prospect_id" IN ($1, $2) LIMIT $3',
    );
    expect(pg.params).toEqual(['p_1', 'p_2', 50]);
  });

  it('rejects unknown tables, unknown columns, and SQL injection attempts', () => {
    expect(() =>
      compileLakeSelectSql(SQLITE_MANIFEST, { table: 'users; DROP TABLE deal_notes;--' }),
    ).toThrow(LakeValidationError);
    expect(() =>
      compileLakeSelectSql(SQLITE_MANIFEST, { table: 'deal_notes', columns: ['id', 'password_hash'] }),
    ).toThrow(LakeValidationError);
    expect(() =>
      compileLakeSelectSql(SQLITE_MANIFEST, {
        table: 'deal_notes',
        filters: [{ column: 'id OR 1=1', op: 'eq', value: 'x' }],
      }),
    ).toThrow(LakeValidationError);
  });

  it('serves authenticated manifest and query routes over Hono', async () => {
    const executed: { sql: string; params: readonly unknown[] }[] = [];
    const app = createLakeRoutes({
      manifest: SQLITE_MANIFEST,
      bearerToken: 'lake-secret-token-123',
      execute: async (sql, params) => {
        executed.push({ sql, params });
        return [
          { id: 'n_1', prospect_id: 'p_1', note: 'Strong interest' },
          { id: 'n_2', prospect_id: 'p_1', note: 'Follow up Friday' },
        ];
      },
    });

    // Unauthenticated request refused with 401.
    const unauth = await app.request(DEFAULT_LAKE_MANIFEST_PATH);
    expect(unauth.status).toBe(401);

    // Wrong token refused with 401.
    const wrongTok = await app.request(DEFAULT_LAKE_MANIFEST_PATH, {
      headers: { Authorization: 'Bearer wrong-token' },
    });
    expect(wrongTok.status).toBe(401);

    // Valid token reads manifest.
    const manifestRes = await app.request(DEFAULT_LAKE_MANIFEST_PATH, {
      headers: { Authorization: 'Bearer lake-secret-token-123' },
    });
    expect(manifestRes.status).toBe(200);
    const manifestJson = (await manifestRes.json()) as LakeManifest;
    expect(manifestJson.service).toBe('prospect-tracker-db');
    expect(manifestJson.tables).toHaveLength(1);

    // Valid token runs read-only query and receives positional rows.
    const queryRes = await app.request(DEFAULT_LAKE_QUERY_PATH, {
      method: 'POST',
      headers: {
        Authorization: 'Bearer lake-secret-token-123',
        'Content-Type': 'application/json',
      },
      body: JSON.stringify({
        table: 'deal_notes',
        columns: ['id', 'note'],
        filters: [{ column: 'prospect_id', op: 'eq', value: 'p_1' }],
        limit: 10,
      }),
    });
    expect(queryRes.status).toBe(200);
    const queryJson = (await queryRes.json()) as {
      table: string;
      columns: { name: string }[];
      rows: unknown[][];
    };
    expect(queryJson.table).toBe('deal_notes');
    expect(queryJson.columns.map(c => c.name)).toEqual(['id', 'note']);
    expect(queryJson.rows).toEqual([
      ['n_1', 'Strong interest'],
      ['n_2', 'Follow up Friday'],
    ]);
    expect(executed).toHaveLength(1);
    expect(executed[0]?.params).toEqual(['p_1', 10]);
  });
});
