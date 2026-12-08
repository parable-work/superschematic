/*
The row's version end to end (#1054), run by
TestGeneratedOptimisticVersionEndToEnd with API_DIR set to the
materialized fixture-optimistic-api package, SDK_DIR to its generated
TypeScript SDK, CREATE_SQL to fixture-optimistic-db's create.sql for
DIALECT, sqlite or postgres, and for postgres
SUPERSCHEMATIC_RULES_TEST_DATABASE_URL to the database. The generated
router serves the API over the generated repositories of
fixture-optimistic-db, whose Shelf is @optimistic: the database keeps
_version and bumps it on every update.

Each call but the raw ones is the generated SDK's. A client reads a shelf,
whose view carries the row's version, and sends the version it read back
with its write as RequestOptions.ifMatch, which the SDK sends as If-Match
and the table operation fences the write on: the current version writes,
and a stale one is a 409 that changes nothing.
*/
import { afterAll, beforeAll, describe, expect, test } from 'bun:test';
import { readFileSync } from 'node:fs';
import { Hono } from 'hono';
import type { Principal, RequestContext } from '@superschematic/http-runtime';
import { errorHandler, notFoundHandler } from '@superschematic/http-runtime/hono';
import { parseIdentityUUID } from 'superscalar/scalars';

const apiDir = process.env.API_DIR;
const sdkDir = process.env.SDK_DIR;
const createSQL = process.env.CREATE_SQL;
const dialect = process.env.DIALECT ?? 'sqlite';
const dsn = process.env.SUPERSCHEMATIC_RULES_TEST_DATABASE_URL;
if (!apiDir || !sdkDir || !createSQL) throw new Error('API_DIR, SDK_DIR and CREATE_SQL are required');
if (dialect === 'postgres' && !dsn) throw new Error('SUPERSCHEMATIC_RULES_TEST_DATABASE_URL is required for postgres');

const { buildRouter, tableOperations } = await import(`${apiDir}/router.ts`);
const { FixtureOptimisticApiSDK, ApiError } = await import(`${sdkDir}/index.ts`);

/** The caller every request is: a user's id, which a shelf's audit fields take. */
const SAM = parseIdentityUUID('00000000-0000-4000-8000-0000000000a1')!;

/** Establishes the subject the bearer credential names; no credential, no caller. */
const authenticate = Object.assign(
  async (ctx: RequestContext): Promise<Principal | null> => {
    const header = ctx.headers.get('authorization');
    if (!header?.startsWith('Bearer ')) return null;
    return { subject: header.slice('Bearer '.length), permissions: [] };
  },
  { readsAuthorization: true }
);

let app: Hono;
let cleanup: () => Promise<void> = async () => {};
/** The If-Match of each request the SDK sent, in order; null for one that sent none. */
const sentIfMatch: (string | null)[] = [];
let sdk: InstanceType<typeof FixtureOptimisticApiSDK>;

/** What a call is refused with: the SDK's error. */
async function refusal(call: Promise<unknown>): Promise<{ statusCode: number; code: string; message: string }> {
  try {
    await call;
  } catch (error) {
    expect(error).toBeInstanceOf(ApiError);
    return error as { statusCode: number; code: string; message: string };
  }
  throw new Error('the call was not refused');
}

beforeAll(async () => {
  const sql = readFileSync(createSQL, 'utf8');
  let orm: any;
  if (dialect === 'sqlite') {
    const { Database } = await import('bun:sqlite');
    const { tmpdir } = await import('node:os');
    const { join } = await import('node:path');
    const { mkdtempSync, rmSync } = await import('node:fs');
    const { openSqlite } = await import('@superschematic/http-runtime/sqlite');
    const tmp = mkdtempSync(join(tmpdir(), 'ts-optimistic-'));
    const file = join(tmp, 'pantry.sqlite');
    const raw = new Database(file, { create: true });
    raw.exec(sql);
    raw.close();
    const db = openSqlite(file);
    const { createOrm } = await import('@schemas/fixture-optimistic-db-types/orm/sqlite');
    orm = createOrm(db);
    cleanup = async () => {
      db.close();
      rmSync(tmp, { recursive: true, force: true });
    };
  } else {
    const pg = (await import('pg')).default;
    const { createOrm } = await import('@schemas/fixture-optimistic-db-types/orm');
    const schema = `optimistic_ts_${process.hrtime.bigint()}`;
    const admin = new pg.Client({ connectionString: dsn });
    await admin.connect();
    await admin.query(`CREATE SCHEMA "${schema}"`);
    const pool = new pg.Pool({ connectionString: dsn, options: `-c search_path=${schema},public`, max: 4 });
    await pool.query(sql);
    orm = createOrm(pool);
    cleanup = async () => {
      await pool.end();
      await admin.query(`DROP SCHEMA IF EXISTS "${schema}" CASCADE`);
      await admin.end();
    };
  }

  // The one operation the implementation writes fills its view from the
  // row, the version among its members.
  const implementations = {
    shelves: {
      shelfLabel: async (args: { id: string }) => {
        const row = await orm.shelf.getOne(args.id);
        if (!row) throw new Error(`no shelf ${args.id}`);
        return { label: row.label, _version: row._version };
      },
    },
  };
  app = new Hono();
  app.route('/', buildRouter(implementations, { authenticate, orm }));
  app.notFound(notFoundHandler());
  app.onError(errorHandler());

  sdk = new FixtureOptimisticApiSDK({
    baseUrl: 'http://api.example.com',
    fetch: (input: RequestInfo | URL, init?: RequestInit) => {
      const headers = new Headers(init?.headers);
      sentIfMatch.push(headers.get('if-match'));
      headers.set('authorization', `Bearer ${SAM}`);
      return app.request(String(input), { ...init, headers });
    },
  });
});

afterAll(async () => {
  await cleanup();
});

describe(`the row's version of fixture-optimistic-api (${dialect})`, () => {
  test("a view lists _version among its members, and a write's body names none", () => {
    for (const name of ['listShelves', 'getShelf', 'createShelf', 'updateShelf', 'deleteShelf']) {
      expect(tableOperations[name].view).toEqual(['id', 'label', '_version']);
    }
    expect(tableOperations.updateShelf.body).toEqual(['label']);
  });

  test('a client reads a row and sends the version it read with its write: the current version writes, and a stale one is a 409', async () => {
    const created = await sdk.shelves.createShelf({ label: 'Top' });
    expect(Object.keys(created)).toEqual(['id', 'label', '_version']);
    expect(typeof created._version).toBe('number');

    // Two clients read the shelf, each holding the version it read.
    const ada = await sdk.shelves.getShelf(created.id);
    const bob = await sdk.shelves.getShelf(created.id);
    expect(ada).toEqual(created);
    expect(bob._version).toBe(ada._version);

    // Ada writes with the version she read, which is the row's: it writes,
    // and the answer carries the next version.
    sentIfMatch.length = 0;
    const adas = await sdk.shelves.updateShelf(created.id, { label: "Ada's" }, { ifMatch: ada._version });
    expect(sentIfMatch).toEqual([`"${ada._version}"`]);
    expect(adas.label).toBe("Ada's");
    expect(adas._version).toBe(ada._version + 1);

    // Bob writes with the version he read, which the row has moved on
    // from: a 409, and nothing is written.
    const stale = await refusal(sdk.shelves.updateShelf(created.id, { label: "Bob's" }, { ifMatch: bob._version }));
    expect([stale.statusCode, stale.code]).toEqual([409, 'conflict']);
    expect(await sdk.shelves.getShelf(created.id)).toEqual({ id: created.id, label: "Ada's", _version: adas._version });

    // Bob reads again and sends what he read: it writes.
    const again = await sdk.shelves.getShelf(created.id);
    const bobs = await sdk.shelves.updateShelf(created.id, { label: "Bob's" }, { ifMatch: again._version });
    expect([bobs.label, bobs._version]).toEqual(["Bob's", again._version + 1]);
  });

  test('a list carries each row its version, which a write of that row sends', async () => {
    const first = await sdk.shelves.createShelf({ label: 'Listed one' });
    const second = await sdk.shelves.createShelf({ label: 'Listed two' });
    await sdk.shelves.updateShelf(second.id, { label: 'Listed two, moved' });

    const page = await sdk.shelves.listShelves();
    const items: { id: string; label: string; _version: number }[] = Array.isArray(page) ? page : page.items;
    const listed = new Map(items.map(item => [item.id, item]));
    expect(listed.get(first.id)).toEqual(first);
    expect(listed.get(second.id)!._version).toBe(second._version + 1);

    // The version the list showed fences the write, as a read's does.
    const moved = await sdk.shelves.updateShelf(first.id, { label: 'Listed one, moved' }, { ifMatch: listed.get(first.id)!._version });
    expect(moved._version).toBe(first._version + 1);
    const stale = await refusal(sdk.shelves.updateShelf(second.id, { label: 'stale' }, { ifMatch: second._version }));
    expect(stale.statusCode).toBe(409);
  });

  test('a delete is fenced as an update is', async () => {
    const shelf = await sdk.shelves.createShelf({ label: 'To go' });
    const moved = await sdk.shelves.updateShelf(shelf.id, { label: 'Still here' });

    const stale = await refusal(sdk.shelves.deleteShelf(shelf.id, { ifMatch: shelf._version }));
    expect([stale.statusCode, stale.code]).toEqual([409, 'conflict']);
    expect((await sdk.shelves.getShelf(shelf.id)).label).toBe('Still here');

    const deleted = await sdk.shelves.deleteShelf(shelf.id, { ifMatch: moved._version });
    expect(deleted.id).toBe(shelf.id);
    expect((await refusal(sdk.shelves.getShelf(shelf.id))).statusCode).toBe(404);
  });

  test('a write that sends no version is not fenced: the last one wins', async () => {
    const shelf = await sdk.shelves.createShelf({ label: 'Unfenced' });
    await sdk.shelves.updateShelf(shelf.id, { label: 'First' });
    sentIfMatch.length = 0;
    const last = await sdk.shelves.updateShelf(shelf.id, { label: 'Last' });
    expect(sentIfMatch).toEqual([null]);
    expect([last.label, last._version]).toEqual(['Last', shelf._version + 2]);
  });

  test('an operation written by hand answers the version its implementation read, which fences a write too', async () => {
    const shelf = await sdk.shelves.createShelf({ label: 'By hand' });
    const label = await sdk.shelves.shelfLabel(shelf.id);
    expect(label).toEqual({ label: 'By hand', _version: shelf._version });

    const moved = await sdk.shelves.updateShelf(shelf.id, { label: 'By hand, moved' }, { ifMatch: label._version });
    expect(await sdk.shelves.shelfLabel(shelf.id)).toEqual({ label: 'By hand, moved', _version: moved._version });
    expect((await refusal(sdk.shelves.updateShelf(shelf.id, { label: 'stale' }, { ifMatch: label._version }))).statusCode).toBe(409);
  });

  test('a body that names _version is refused: the version a write expects travels in If-Match', async () => {
    const shelf = await sdk.shelves.createShelf({ label: 'Body' });
    const response = await app.request(`/api/shelves/${shelf.id}`, {
      method: 'PATCH',
      headers: { authorization: `Bearer ${SAM}`, 'content-type': 'application/json' },
      body: JSON.stringify({ label: 'Sneaky', _version: 99 }),
    });
    expect(response.status).toBe(400);
    expect(await sdk.shelves.getShelf(shelf.id)).toEqual(shelf);
  });
});
