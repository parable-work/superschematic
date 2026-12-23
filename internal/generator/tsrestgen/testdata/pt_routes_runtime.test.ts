/*
A trash end to end (#1360): the restores and the lists of deleted rows of
fixture-pt-routes-api, run by TestPtRoutesGeneratedRestoreEndToEnd with
API_DIR set to its materialized package, SCENARIO to
internal/generator/testdata/pt_routes_scenario.json, whose cases the Go and
the Rust server run too, CREATE_SQL to fixture-pt-routes-db's create.sql and
SUPERSCHEMATIC_RULES_TEST_DATABASE_URL to the database; and, with
ORM_DIALECT sqlite, SQLITE_FILE a file of its own.

A request names its caller in its Authorization header,
`Test <subject>:<permissions>`.
*/
import { afterAll, beforeAll, expect, test } from 'bun:test';
import { readFileSync } from 'node:fs';
import pg from 'pg';
import { Hono } from 'hono';
import type { Principal, RequestContext } from '@superschematic/http-runtime';
import { errorHandler, notFoundHandler } from '@superschematic/http-runtime/hono';
import { createOrm } from '@schemas/fixture-pt-routes-db-types/orm';
import { parseIdentityUUID } from 'superscalar/scalars';

const { API_DIR: apiDir, CREATE_SQL: createSQL, SCENARIO: scenarioFile, SQLITE_FILE: sqliteFile, SUPERSCHEMATIC_RULES_TEST_DATABASE_URL: dsn } = process.env;
const onSqlite = process.env.ORM_DIALECT === 'sqlite';
if (!apiDir || !createSQL || !scenarioFile || !(onSqlite ? sqliteFile : dsn)) {
  throw new Error('API_DIR, SCENARIO, CREATE_SQL and SUPERSCHEMATIC_RULES_TEST_DATABASE_URL, or ORM_DIALECT=sqlite and SQLITE_FILE, are required');
}
const { buildRouter } = await import(`${apiDir}/router.ts`);

interface Step {
  as: string;
  do: string;
  body?: unknown;
  status?: number;
  data?: unknown;
  problem?: unknown;
  list?: string[];
  lines?: string[];
  field?: string;
  save?: Record<string, string>;
  wait?: number;
}
const scenario: { callers: Record<string, [string, string]>; cases: { name: string; steps: Step[] }[] } = JSON.parse(readFileSync(scenarioFile, 'utf8'));

const uuid = (hex: string): string => String(parseIdentityUUID(`00000000-0000-4000-8000-${hex.padStart(12, '0')}`)!);

const callers = async (ctx: RequestContext): Promise<Principal | null> => {
  const [subject, permissions = ''] = (ctx.headers.get('authorization') ?? '').slice('Test '.length).split(':');
  return subject ? { subject, kind: 'user', permissions: permissions === '' ? [] : permissions.split(',') } : null;
};

const schema = `pt_routes_ts_${process.hrtime.bigint()}`;
let pool: pg.Pool | undefined;
let sqlite: { close(): void } | undefined;
let app: Hono;

beforeAll(async () => {
  let orm: unknown;
  if (onSqlite) {
    const { openSqlite } = await import('@superschematic/http-runtime/sqlite');
    const { Database } = await import('bun:sqlite');
    const raw = new Database(sqliteFile!, { create: true });
    raw.exec(readFileSync(createSQL, 'utf8'));
    raw.close();
    const db = openSqlite(sqliteFile!);
    sqlite = db;
    orm = (await import('@schemas/fixture-pt-routes-db-types/orm/sqlite')).createOrm(db);
  } else {
    pool = new pg.Pool({ connectionString: dsn, options: `-c search_path=${schema},public`, max: 4 });
    await pool.query(`CREATE SCHEMA ${schema}`);
    await pool.query(readFileSync(createSQL, 'utf8'));
    orm = createOrm(pool);
  }
  app = new Hono();
  app.route('/', buildRouter({}, { authenticate: callers, orm } as never));
  app.notFound(notFoundHandler());
  app.onError(errorHandler());
});

afterAll(async () => {
  sqlite?.close();
  await pool?.query(`DROP SCHEMA ${schema} CASCADE`);
  await pool?.end();
});

/** Whether got holds all want says: an object's members, a list whole. */
function holds(got: any, want: any, at: string): void {
  if (Array.isArray(want)) {
    expect(got, at).toHaveLength(want.length);
    want.forEach((item, i) => holds(got[i], item, `${at}[${i}]`));
  } else if (want !== null && typeof want === 'object') {
    for (const [name, value] of Object.entries(want)) holds(got?.[name], value, `${at}.${name}`);
  } else {
    expect(got ?? null, at).toEqual(want);
  }
}

for (const { name, steps } of scenario.cases) {
  test(name, async () => {
    const saved: Record<string, string> = { nowhere: uuid('ff') };
    for (const [who, [subject]] of Object.entries(scenario.callers)) saved[`${who}Id`] = uuid(subject);
    const filled = (text: string): string => text.replace(/\$([A-Za-z0-9]+)/gu, (_, key: string) => saved[key] ?? `$${key}`);
    for (const step of steps) {
      const [method, path] = filled(step.do).split(' ') as [string, string];
      const [subject, permissions] = scenario.callers[step.as]!;
      const response = await app.request(`/api/${path}`, {
        method,
        headers: { authorization: `Test ${uuid(subject)}:${permissions}`, ...(step.body === undefined ? {} : { 'content-type': 'application/json' }) },
        ...(step.body === undefined ? {} : { body: filled(JSON.stringify(step.body)) }),
      });
      const text = await response.text();
      const at = `${step.as}: ${step.do}`;
      expect(response.status, `${at}: ${text}`).toBe(step.status ?? 200);
      const names = (rows: any[]): unknown[] => rows.map(row => row[step.field ?? 'name']);
      if (step.lines) {
        expect(names(text.trimEnd().split('\n').map(line => JSON.parse(line)).filter(line => 'name' in line)), at).toEqual(step.lines);
        continue;
      }
      const body = JSON.parse(text);
      if (step.data !== undefined) holds(body.data, JSON.parse(filled(JSON.stringify(step.data))), at);
      if (step.problem !== undefined) holds(body, step.problem, at);
      if (step.list) expect(names(body.data.items), at).toEqual(step.list);
      for (const [key, member] of Object.entries(step.save ?? {})) saved[key] = String(body.data[member]);
      if (step.wait) await Bun.sleep(step.wait);
    }
  });
}
