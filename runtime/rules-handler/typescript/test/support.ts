// What the package's tests share: the handler's module as dist/ holds it
// (bun run build puts it there), the checkout's paths, a SQLite store over
// bun:sqlite, in memory or in a file of the test's own, a D1 database over
// bun:sqlite, the Postgres the tests run on, and superschematic-dev, the
// Rust host the cross-host tests read and write against.
import { Database } from 'bun:sqlite';
import { execFileSync } from 'node:child_process';
import { existsSync, mkdtempSync, readFileSync, rmSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { delimiter, join } from 'node:path';
import { fileURLToPath } from 'node:url';
import type { D1Database, D1PreparedStatement, D1Value } from '../dist/d1.js';
import { loadHandlerSync, SqliteStore, type HandlerModule, type SqlValue } from '../dist/index.js';
import { openSqlite } from '../dist/sqlite.js';

/** The checkout's root. */
export const checkout = fileURLToPath(new URL('../../../../', import.meta.url));

/** The handler, from the module dist/ holds. */
export const handler: HandlerModule = loadHandlerSync();

/** A directory of the test's own, removed by the returned function. */
export function scratch(prefix: string): { dir: string; remove: () => void } {
  const dir = mkdtempSync(join(tmpdir(), `rules-handler-${prefix}-`));
  return { dir, remove: () => rmSync(dir, { recursive: true, force: true }) };
}

/** The development layout over bun:sqlite: a file, or ":memory:". */
export function sqlite(path = ':memory:'): SqliteStore {
  return new SqliteStore(openSqlite(path), handler.layout());
}

/** Whether two JSON values are one value: numbers by value, objects by member whatever their order, arrays in order. */
export function same(expected: unknown, actual: unknown): boolean {
  if (Array.isArray(expected)) {
    return Array.isArray(actual) && expected.length === actual.length && expected.every((item, i) => same(item, actual[i]));
  }
  if (expected !== null && typeof expected === 'object') {
    if (actual === null || typeof actual !== 'object' || Array.isArray(actual)) return false;
    const a = Object.entries(expected as Record<string, unknown>);
    const b = actual as Record<string, unknown>;
    return a.length === Object.keys(b).length && a.every(([name, value]) => name in b && same(value, b[name]));
  }
  return expected === actual;
}

/** A D1 database over bun:sqlite, a file or ":memory:": prepare, bind and all, each statement run alone, and batch, whose statements run in one transaction, all of them or none, as D1 runs them. */
export function d1(path = ':memory:'): D1Database {
  const db = new Database(path, { create: true });
  type Bound = D1PreparedStatement & { readonly sql: string; readonly values: D1Value[] };
  const statement = (sql: string, values: D1Value[] = []): Bound => ({
    sql,
    values,
    bind: (...bound: D1Value[]) => statement(sql, bound),
    all: async () => ({ results: db.prepare(sql).all(...(values as SqlValue[])) as Record<string, unknown>[] }),
  });
  return {
    prepare: sql => statement(sql),
    batch: async statements => db.transaction(() => (statements as Bound[]).map(bound => db.prepare(bound.sql).all(...(bound.values as SqlValue[]))))(),
  };
}

/** The Postgres the tests run on: SUPERSCHEMATIC_RULES_TEST_DATABASE_URL, as rules-dev's tests read it; without it they say so and pass. */
export const postgresUrl: string | undefined = process.env.SUPERSCHEMATIC_RULES_TEST_DATABASE_URL || undefined;

/** A schema name of the test's own, which it drops after. */
export function schemaName(prefix: string): string {
  return `rh_${prefix}_${process.pid}_${Math.floor(Math.random() * 1e9)}`;
}

const workspace = join(checkout, 'runtime/engine/rust');
const onPath = (tool: string): boolean => (process.env.PATH ?? '').split(delimiter).some(dir => dir !== '' && existsSync(join(dir, tool)));

/**
 * superschematic-dev, the Rust host (runtime/engine/rust/rules-dev, its
 * server and postgres features), built here whenever cargo is on PATH (a
 * build of crates that have not changed is cargo's to skip), or the one
 * SUPERSCHEMATIC_DEV_BIN names; undefined, after saying so, without either.
 */
export function devBinary(): string | undefined {
  const named = process.env.SUPERSCHEMATIC_DEV_BIN;
  if (named) return named;
  const built = join(process.env.CARGO_TARGET_DIR || join(workspace, 'target'), 'debug', 'superschematic-dev');
  if (onPath('cargo')) {
    const rustVersion = readFileSync(join(checkout, 'tools.env'), 'utf8').match(/^RUST_VERSION=(\S+)/m)?.[1];
    execFileSync('cargo', ['build', '-p', 'superschematic-rules-dev', '--features', 'server,postgres', '--bin', 'superschematic-dev'], {
      cwd: workspace,
      env: { ...process.env, RUSTUP_TOOLCHAIN: process.env.RUSTUP_TOOLCHAIN || rustVersion },
      stdio: 'inherit',
    });
  }
  if (!existsSync(built)) {
    console.warn('cargo is not on PATH and SUPERSCHEMATIC_DEV_BIN names no superschematic-dev, so nothing is read across hosts');
    return undefined;
  }
  return built;
}

/** superschematic-dev serving a store (its flags: --db FILE, or --postgres URL --schema NAME), until stopped. */
export async function serving(bin: string, store: string[]): Promise<{ url: string; stop: () => Promise<void> }> {
  const child = Bun.spawn([bin, ...store, '--listen', '127.0.0.1:0', '--as', 'alice', '--permissions', 'orders'], { stderr: 'pipe', stdout: 'ignore' });
  const reader = child.stderr.getReader();
  const decoder = new TextDecoder();
  let text = '';
  for (;;) {
    const match = text.match(/serving (http:\/\/[^/\s]+)/);
    if (match) {
      reader.releaseLock();
      return {
        url: `${match[1]}/namespaces/default`,
        stop: async () => {
          child.kill('SIGTERM');
          await child.exited;
        },
      };
    }
    const { done, value } = await reader.read();
    if (done) throw new Error(`superschematic-dev exited: ${text}`);
    text += decoder.decode(value);
  }
}

/** A request to superschematic-dev: its answer's data, or a thrown error with its problem. */
export async function over(url: string, method: string, path: string, body?: unknown, type = 'application/json'): Promise<any> {
  // A string body is sent as it is, so its numbers keep their text.
  const text = typeof body === 'string' ? body : JSON.stringify(body);
  const response = await fetch(`${url}${path}`, { method, ...(body === undefined ? {} : { body: text, headers: { 'content-type': type } }) });
  const json = (await response.json()) as { data?: unknown };
  if (!response.ok) throw new Error(`${method} ${path}: ${response.status} ${JSON.stringify(json)}`);
  return json.data;
}
