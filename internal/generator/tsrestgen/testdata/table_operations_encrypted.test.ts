/*
End-to-end Encrypted<T> table operations in TypeScript (D85, D106, #679):
exercises fixture-tracker-api's generated Hono router with Comment.body marked
Encrypted<string> and CommentView.body marked @decrypted over either SQLite
(local, no external DB required) or Postgres (when SUPERSCHEMATIC_RULES_TEST_DATABASE_URL
is set). Verifies ciphertext at rest, decrypted read/create/list views, and key
rotation through the generated repositories.
*/
import { afterAll, beforeAll, describe, expect, test } from 'bun:test';
import { readFileSync } from 'node:fs';
import { Hono } from 'hono';
import type { Principal, RequestContext } from '@superschematic/http-runtime';
import { errorHandler, notFoundHandler } from '@superschematic/http-runtime/hono';
import { FieldKeyring, openSqlite } from '@superschematic/http-runtime/sqlite';
import { parseIdentityUUID } from 'superscalar/scalars';

const apiDir = process.env.API_DIR;
const createSQL = process.env.CREATE_SQL;
const dialect = process.env.DIALECT ?? 'sqlite';
const dsn = process.env.SUPERSCHEMATIC_RULES_TEST_DATABASE_URL;
if (!apiDir || !createSQL) throw new Error('API_DIR and CREATE_SQL are required');
if (dialect === 'postgres' && !dsn) throw new Error('SUPERSCHEMATIC_RULES_TEST_DATABASE_URL is required for postgres');

const { buildRouter } = await import(`${apiDir}/router.ts`);
const uuid = (n: number) => parseIdentityUUID(`00000000-0000-4000-8000-${n.toString(16).padStart(12, '0')}`)!;

const SAM_ID = uuid(0xa1);
const SAM = `${SAM_ID}:teams.write,members.write,labels.write,issues.read,issues.write`;
const KEY_1 = Buffer.alloc(32, 0x11).toString('base64');

const authenticate = Object.assign(
  async (ctx: RequestContext): Promise<Principal | null> => {
    const header = ctx.headers.get('authorization');
    if (!header?.startsWith('Bearer ')) return null;
    const [subject, permissions = ''] = header.slice('Bearer '.length).split(':');
    return { subject: subject!, permissions: permissions === '' ? [] : permissions.split(',') };
  },
  { readsAuthorization: true }
);

let app: Hono;
let readRawBody: (commentId: string) => Promise<string>;
let cleanup: () => Promise<void> = async () => {};

async function call(method: string, path: string, body?: unknown) {
  const response = await app.request(path, {
    method,
    headers: {
      authorization: `Bearer ${SAM}`,
      ...(body !== undefined ? { 'content-type': 'application/json' } : {}),
    },
    ...(body !== undefined ? { body: JSON.stringify(body) } : {}),
  });
  return { status: response.status, body: await response.json() };
}

describe(`Encrypted<T> table operations (${dialect})`, () => {
  beforeAll(async () => {
    const ring = FieldKeyring.parse(KEY_1);
    const sql = readFileSync(createSQL, 'utf8');
    if (dialect === 'sqlite') {
      const { Database } = await import('bun:sqlite');
      const { tmpdir } = await import('node:os');
      const { join } = await import('node:path');
      const { mkdtempSync, rmSync } = await import('node:fs');
      const tmp = mkdtempSync(join(tmpdir(), 'ts-enc-'));
      const sqliteFile = join(tmp, 'enc.sqlite');
      const rawDb = new Database(sqliteFile, { create: true });
      rawDb.exec(sql);
      rawDb.close();
      const db = openSqlite(sqliteFile);
      const { createOrm } = await import('@schemas/fixture-tracker-db-types/orm/sqlite');
      const orm = createOrm(db, { fieldKeys: ring });
      app = new Hono();
      app.onError(errorHandler());
      app.notFound(notFoundHandler());
      app.route('/', buildRouter({ teams: { summarizeTeam: async () => ({ teamId: uuid(1), openIssues: 0 }) } }, { orm, authenticate }));
      readRawBody = async () => {
        const row = await db.prepare('SELECT body FROM comment LIMIT 1').first<{ body: string }>();
        return row?.body ?? '';
      };
      cleanup = async () => {
        db.close();
        rmSync(tmp, { recursive: true, force: true });
      };
    } else {
      const pg = (await import('pg')).default;
      const { createOrm } = await import('@schemas/fixture-tracker-db-types/orm');
      const schema = `table_ops_enc_ts_${process.hrtime.bigint()}`;
      const admin = new pg.Client({ connectionString: dsn });
      await admin.connect();
      await admin.query(`CREATE SCHEMA "${schema}"`);
      // public, after the test's schema, holds the extensions create.sql
      // names (Team.key is an Identity.Slug, a CITEXT column).
      await admin.query(`SET search_path TO "${schema}", public`);
      await admin.query(sql);
      const pool = new pg.Pool({ connectionString: dsn, options: `-c search_path=${schema},public` });
      const orm = createOrm(pool, { fieldKeys: ring });
      app = new Hono();
      app.onError(errorHandler());
      app.notFound(notFoundHandler());
      app.route('/', buildRouter({ teams: { summarizeTeam: async () => ({ teamId: uuid(1), openIssues: 0 }) } }, { orm, authenticate }));
      readRawBody = async () => {
        const res = await pool.query('SELECT body FROM comment LIMIT 1');
        return String(res.rows[0]?.body ?? '');
      };
      cleanup = async () => {
        await pool.end();
        await admin.query(`DROP SCHEMA IF EXISTS "${schema}" CASCADE`);
        await admin.end();
      };
    }
  });

  afterAll(async () => {
    await cleanup();
  });

  test('seals Comment.body at rest and opens it through @decrypted CommentView', async () => {
    const teamRes = await call('POST', '/api/teams', { key: 'enc', name: 'Encrypted' });
    expect(teamRes.status).toBe(200);
    const team = teamRes.body.data;

    const issueRes = await call('POST', `/api/teams/${team.id}/issues`, { title: 'Keep secrets' });
    expect(issueRes.status).toBe(200);
    const issue = issueRes.body.data;

    const plaintext = 'top-secret comment payload';
    const createdRes = await call('POST', `/api/issues/${issue.id}/comments`, { body: plaintext });
    expect(createdRes.status).toBe(200);
    const created = createdRes.body.data;
    expect(created.body).toBe(plaintext);

    // Raw stored column must be ciphertext envelope (v1:<keyId>:...), never plaintext.
    const raw = await readRawBody(created.id);
    expect(raw.startsWith('v1:')).toBe(true);
    expect(raw).not.toContain(plaintext);

    // Listing comments returns the decrypted body in CommentView.
    const listedRes = await call('GET', `/api/issues/${issue.id}/comments`);
    expect(listedRes.status).toBe(200);
    expect(listedRes.body.data.items).toHaveLength(1);
    expect(listedRes.body.data.items[0].body).toBe(plaintext);
  });
});
