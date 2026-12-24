/*
The generated TypeScript server of fixture-importer-api (#820) as
internal/importtest drives it: the API's routes, and the routes under /test
its cases reach behind them with. API_DIR is the materialized package,
CREATE_SQL the database's create.sql, and DATABASE_URL a Postgres database,
or SQLITE_FILE a file.
*/
import { readFileSync } from 'node:fs';
import pg from 'pg';
import { Hono } from 'hono';
import { ImportStop, inMemoryBucket, type ImportCaller, type Principal, type RequestContext } from '@superschematic/http-runtime';
import { errorHandler, notFoundHandler } from '@superschematic/http-runtime/hono';

const { API_DIR: apiDir, CREATE_SQL: createSQL, DATABASE_URL: dsn, SQLITE_FILE: sqliteFile } = process.env;
const { buildRouter } = await import(`${apiDir}/router.ts`);
const { importersOf } = await import(`${apiDir}/importers.ts`);

/** What a person holds now in place of what their header says: null for one no one can look up, a code for one who may not go on. */
const people = new Map<string, string[] | null | string>();

const authenticate = async (ctx: RequestContext): Promise<Principal | null> => {
  const header = ctx.headers.get('authorization');
  if (!header?.startsWith('Test ')) return null;
  const [subject, permissions = ''] = header.slice('Test '.length).split(':');
  const extra = JSON.parse(ctx.headers.get('x-test-principal') ?? '{}') as Partial<Principal>;
  return { subject: subject!, kind: 'user', permissions: permissions === '' ? [] : permissions.split(','), ...extra };
};

const personOf = async ({ subject, permissions }: ImportCaller): Promise<Principal | null> => {
  const now = people.get(subject);
  if (now === null) return null;
  if (typeof now === 'string') throw new ImportStop(now, 'The person who started the import may not go on');
  return { subject, kind: 'user', permissions: now ?? permissions };
};

const bucket = inMemoryBucket('files');
let orm: any;
let queue: any;
let sql: (text: string) => Promise<unknown[]>;
const { importWorkQueue } = await import('@schemas/fixture-importer-db-types/queues');
if (sqliteFile) {
  const { Database } = await import('bun:sqlite');
  const raw = new Database(sqliteFile, { create: true });
  raw.exec('PRAGMA journal_mode = WAL; PRAGMA busy_timeout = 5000; PRAGMA foreign_keys = ON;');
  raw.exec(readFileSync(createSQL!, 'utf8'));
  sql = async text => (/^\s*select/iu.test(text) ? raw.query(text).all() : (raw.exec(text), []));
  const { claimsOver, openSqlite } = await import('@superschematic/http-runtime/sqlite');
  const db = openSqlite(sqliteFile);
  orm = (await import('@schemas/fixture-importer-db-types/orm/sqlite')).createOrm(db);
  queue = claimsOver(db, importWorkQueue);
} else {
  const { postgresQueue } = await import('@superschematic/http-runtime/postgres');
  const schema = `importer_ts_${process.hrtime.bigint()}`;
  const options = `-c search_path=${schema},public`;
  const admin = new pg.Client({ connectionString: dsn, options });
  await admin.connect();
  await admin.query(`CREATE SCHEMA ${schema}`);
  await admin.query(readFileSync(createSQL!, 'utf8'));
  sql = async text => (await admin.query(text)).rows ?? [];
  const pool = new pg.Pool({ connectionString: dsn, options, max: 8 });
  orm = (await import('@schemas/fixture-importer-db-types/orm')).createOrm(pool);
  queue = postgresQueue(pool, importWorkQueue);
  process.on('SIGTERM', () => {
    void admin.query(`DROP SCHEMA ${schema} CASCADE`).finally(() => process.exit(0));
  });
}

const imports = importersOf({ orm, files: bucket }, { personOf });
const app = new Hono();
app.onError(errorHandler());
app.notFound(notFoundHandler());
app.route('/', buildRouter({}, { authenticate, orm, imports, rateLimit: false }));

const post = (path: string, run: (body: any) => Promise<unknown>): void => {
  app.post(`/test/${path}`, async c => c.json((await run(await c.req.json())) ?? {}));
};
const textOf = (error: unknown): string => (error instanceof Error ? [error.message, error.cause ? textOf(error.cause) : ''].join(' ').trim() : String(error));
const handle = async (message: any, last: boolean): Promise<string | undefined> => {
  try {
    await imports.handle(message, undefined, last);
    return undefined;
  } catch (error) {
    return textOf(error);
  }
};
post('sql', async ({ text }) => sql(text));
post('person', async ({ subject, now }) => {
  if (now === undefined) people.delete(subject);
  else people.set(subject, now);
});
post('objects', async () => (await bucket.list()).objects.map((object: any) => object.name));
post('prune', async () => ({ pruned: await imports.prune(100) }));
post('handle', async ({ message, last }) => ({ error: await handle(message, last ?? false) }));
// Settles every message that is due, workers of them at a time, and says
// what those that failed were logged with.
post('drain', async ({ workers = 1 }) => {
  const errors: string[] = [];
  await Promise.all(
    Array.from({ length: workers }, async () => {
      for (;;) {
        const [claim] = await queue.claim(1);
        if (!claim) return;
        const error = await handle(claim.message, claim.attempt > importWorkQueue.retries);
        if (error === undefined) await queue.complete(claim.id, claim.token);
        else {
          errors.push(error);
          await queue.fail(claim.id, claim.token, error);
        }
      }
    })
  );
  return { errors };
});

const server = Bun.serve({ port: 0, hostname: '127.0.0.1', idleTimeout: 0, maxRequestBodySize: 1 << 30, fetch: app.fetch });
console.log(`LISTENING ${server.port}`);
