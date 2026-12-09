// fixture-user-model-db's user table through its generated repositories on
// Postgres, its email a CITEXT column, with the extensions in a schema of
// their own (extension schemas): in a database of the test's own, citext,
// pg_trgm and pgcrypto are installed in "extensions", the package's
// create.sql is applied to "app", and the repositories are bound to "app"
// over a pool whose connections name neither. With "extensions" listed a
// login in another case finds the user; with "app" alone the email compares
// as text, with case, and finds no one. TestExtensionSchemasOnPostgres
// generates the package and runs these cases.
import { afterAll, beforeAll, describe, expect, test } from 'bun:test';
import { readFileSync } from 'node:fs';
import pg from 'pg';
import { dsn } from './harness';
import { createOrm } from './orm';
import type { ContactEmail, IdentityName } from './types';

const database = `ts_orm_ext_${process.pid}_${Date.now().toString(36)}`;
const email = (text: string) => text as ContactEmail;
const display = (text: string) => text as IdentityName;

let admin: pg.Client;
let setup: pg.Client;
let pool: pg.Pool;

const at = (name: string): string => {
  const url = new URL(dsn);
  url.pathname = `/${name}`;
  return url.toString();
};

beforeAll(async () => {
  admin = new pg.Client({ connectionString: dsn });
  await admin.connect();
  await admin.query(`CREATE DATABASE ${database}`);
  setup = new pg.Client({ connectionString: at(database) });
  await setup.connect();
  await setup.query('CREATE SCHEMA extensions');
  for (const extension of ['citext', 'pg_trgm', 'pgcrypto']) await setup.query(`CREATE EXTENSION ${extension} SCHEMA extensions`);
  await setup.query('CREATE SCHEMA app');
  // The DDL names no schema: applied with app first, and the extensions'
  // schema after it for their types. Its CREATE EXTENSION IF NOT EXISTS
  // finds each one installed already.
  await setup.query('SET search_path TO app, extensions');
  await setup.query(readFileSync(new URL('./create.sql', import.meta.url), 'utf8'));
  await setup.query('RESET search_path');
  pool = new pg.Pool({ connectionString: at(database), max: 1 });
});

afterAll(async () => {
  await pool?.end();
  await setup?.end();
  await admin?.query(`DROP DATABASE IF EXISTS ${database} WITH (FORCE)`);
  await admin?.end();
});

describe('extension schemas through the generated repositories', () => {
  test("a CITEXT login in another case finds its user with the extensions' schema listed, and no one with the schema alone", async () => {
    const before = (await pool.query('SHOW search_path')).rows[0].search_path;
    const listed = createOrm(pool, { schema: 'app', extensionSchemas: ['extensions'], requireSchema: true });
    const alone = createOrm(pool, { schema: 'app' });
    const alice = await listed.user.createOne({ email: email('alice@example.com'), displayName: display('Alice') });
    expect((await listed.user.findOne({ email: { eq: email('ALICE@EXAMPLE.COM') } }))?.id).toBe(alice.id);
    expect((await listed.user.findMany({ email: { in: [email('Alice@Example.com')] } }, { limit: 5 })).rows.map(row => row.id)).toEqual([alice.id]);
    // The hazard the option closes: no error, and no user.
    expect(await alone.user.findOne({ email: { eq: email('ALICE@EXAMPLE.COM') } })).toBeNull();
    expect((await alone.user.findOne({ email: { eq: email('alice@example.com') } }))?.id).toBe(alice.id);
    // The connection is as it was.
    expect((await pool.query('SHOW search_path')).rows[0].search_path).toBe(before);
    // Nothing of the extensions is in public.
    const { rows } = await setup.query("SELECT count(*)::int AS n FROM pg_extension WHERE extnamespace = 'public'::regnamespace AND extname IN ('citext', 'pg_trgm', 'pgcrypto')");
    expect(rows[0].n).toBe(0);
  });
});
