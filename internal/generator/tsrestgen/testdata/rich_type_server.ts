/*
The server TestRichTypeTypeScriptServer runs (#1348): the generated router
of fixture-rich-type-api over fixture-rich-type-db's generated repositories,
behind an authenticator that takes any bearer token. RICH_TYPE_DATABASE is
the database, a Postgres URL or a SQLite file, and RICH_TYPE_CREATE the SQL
it applies first.
*/
import { readFileSync } from 'node:fs';
import { Hono } from 'hono';
import { parseIdentityUUID } from 'superscalar/scalars';
import type { RequestContext } from '@superschematic/http-runtime';
import { errorHandler, notFoundHandler } from '@superschematic/http-runtime/hono';
import type { FixtureRichTypeDbOrm } from '@schemas/fixture-rich-type-db-types/orm';
import { buildRouter } from './router';
import { repositoryRefuses } from './rich_type_writes';

const database = process.env.RICH_TYPE_DATABASE!;
const create = readFileSync(process.env.RICH_TYPE_CREATE!, 'utf8');

async function open(): Promise<FixtureRichTypeDbOrm> {
  if (database.startsWith('postgres')) {
    const pg = (await import('pg')).default;
    const pool = new pg.Pool({ connectionString: database, max: 4 });
    await pool.query(create);
    return (await import('@schemas/fixture-rich-type-db-types/orm')).createOrm(pool);
  }
  const { Database } = await import('bun:sqlite');
  const raw = new Database(database, { create: true });
  raw.exec(create);
  raw.close();
  const { openSqlite } = await import('@superschematic/http-runtime/sqlite');
  return (await import('@schemas/fixture-rich-type-db-types/orm/sqlite')).createOrm(openSqlite(database));
}

const orm = await open();
await repositoryRefuses(orm);
const authenticate = Object.assign(
  async (ctx: RequestContext) => {
    const subject = ctx.headers.get('authorization')?.replace(/^Bearer /, '');
    return subject ? { subject: parseIdentityUUID(subject)!, permissions: [] } : null;
  },
  { readsAuthorization: true }
);
const app = new Hono();
app.route('/', buildRouter({}, { authenticate, orm }));
app.notFound(notFoundHandler());
app.onError(errorHandler());
const server = Bun.serve({ port: 0, hostname: '127.0.0.1', fetch: app.fetch });
console.log(`listening on http://127.0.0.1:${server.port}`);
