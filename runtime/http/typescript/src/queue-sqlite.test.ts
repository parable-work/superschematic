import { afterEach, describe, expect, test } from 'bun:test';
import { mkdtempSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import * as d1 from './d1';
import { UNREADABLE, type QueueDefinition, type QueueStatements } from './queue-core';
import { enqueueSqlite, enqueueStatement, sqliteColumnValue, sqliteMemberValue, sqliteQueue, utcTimestamp } from './queue-sqlite';
import { ClaimLostError, openSqlite, type SqliteDatabase } from './sqlite';
import { claimsOver, enqueue, workerQueueOf } from './queue-orm';
import { sqliteOrmPool } from './orm-sqlite';

/** A message of every kind of column a queue's message writes on SQLite. */
interface OrderPlaced {
  orderId: string;
  placedAt?: Date | string;
  priority?: string;
  quantity: number;
  gift?: boolean | null;
  wait?: string | null;
  note?: string | null;
  shipTo: { line1: string; city: string };
  tags?: string[];
  seenAt?: (Date | string)[];
}

const NOW = "strftime('%Y-%m-%dT%H:%M:%fZ', 'now')";
const IN = (seconds: string): string => `strftime('%Y-%m-%dT%H:%M:%fZ', 'now', '+' || (${seconds}) || ' seconds')`;
const UUID =
  "lower(hex(randomblob(4)) || '-' || hex(randomblob(2)) || '-4' || substr(hex(randomblob(2)), 2) || '-' || substr('89ab', 1 + (random() & 3), 1) || substr(hex(randomblob(2)), 2) || '-' || hex(randomblob(6)))";

/**
 * The statements sqlutil.SQLiteQueueStatements writes for a table and its
 * columns, as a types package's queues.ts holds them.
 */
function statements(table: string, columns: string[], keepDone: boolean): QueueStatements {
  const claimed = `WHERE id = ?1 AND claim_token = ?2 AND state = 'claimed'`;
  return {
    insert: `INSERT INTO ${table}`,
    dueIn: `strftime('%Y-%m-%dT%H:%M:%fZ', 'now', '+' || (?1) || ' seconds')`,
    expire: `UPDATE ${table} SET state = 'dead', claim_token = NULL, claim_expires_at = NULL,
  last_error = 'the claim of its last attempt expired before its handler finished', updated_at = ${NOW}
WHERE state = 'claimed' AND claim_expires_at <= ${NOW} AND attempts > ?1`,
    claim: `UPDATE ${table} SET state = 'claimed', attempts = attempts + 1, claim_token = ${UUID},
  claim_expires_at = ${IN('?2')}, updated_at = ${NOW}
WHERE id IN (
  SELECT id FROM ${table}
  WHERE (state = 'ready' AND due_at <= ${NOW}) OR (state = 'claimed' AND claim_expires_at <= ${NOW})
  ORDER BY due_at, id
  LIMIT ?1
)
RETURNING id, claim_token, attempts${columns.map(c => `, ${c}`).join('')}`,
    complete: keepDone
      ? `UPDATE ${table} SET state = 'done', claim_token = NULL, claim_expires_at = NULL, updated_at = ${NOW}\n${claimed}`
      : `DELETE FROM ${table}\n${claimed}`,
    fail: `UPDATE ${table} SET
  state = CASE WHEN attempts > ?3 THEN 'dead' ELSE 'ready' END,
  due_at = CASE WHEN attempts > ?3 THEN due_at ELSE ${IN('COALESCE(MIN(?4 * (1 << MIN(attempts - 1, 40)), ?6), ?4 * (1 << MIN(attempts - 1, 40)))')} END,
  last_error = ?5, claim_token = NULL, claim_expires_at = NULL, updated_at = ${NOW}
${claimed}
RETURNING state`,
    extend: `UPDATE ${table} SET claim_expires_at = ${IN('?3')}, updated_at = ${NOW}\n${claimed}`,
    release: `UPDATE ${table} SET state = 'ready', attempts = MAX(attempts - 1, 0), claim_token = NULL, claim_expires_at = NULL, updated_at = ${NOW}\n${claimed}`,
    prune: `DELETE FROM ${table} WHERE id IN (
  SELECT id FROM ${table}
  WHERE state = 'done' AND updated_at <= strftime('%Y-%m-%dT%H:%M:%fZ', 'now', '-' || (?1) || ' seconds')
  ORDER BY updated_at
  LIMIT ?2
)`,
    nextDue: `SELECT (julianday(min(due_at)) - julianday(${NOW})) * 86400.0 FROM ${table} WHERE state = 'ready' AND due_at > ${NOW}`,
    due: `SELECT 1 FROM ${table}
WHERE (state = 'ready' AND due_at <= ${NOW}) OR (state = 'claimed' AND claim_expires_at <= ${NOW})
LIMIT 1`,
  };
}

/** The table of a queue on SQLite, as the SQLite model writes it from sqlgen's (D27). */
function createTable(table: string, columns: string): string {
  return `CREATE TABLE ${table} (
  id TEXT DEFAULT (${UUID}) NOT NULL PRIMARY KEY,
  ${columns}
  state TEXT DEFAULT 'ready' NOT NULL,
  attempts INTEGER DEFAULT 0 NOT NULL,
  due_at TEXT DEFAULT (${NOW}) NOT NULL,
  claim_expires_at TEXT,
  claim_token TEXT,
  last_error TEXT,
  created_at TEXT DEFAULT (${NOW}) NOT NULL,
  updated_at TEXT DEFAULT (${NOW}) NOT NULL
)`;
}

const COLUMNS = ['order_id', 'placed_at', 'priority', 'quantity', 'gift', 'wait', 'note', 'ship_to', 'tags', 'seen_at'];

const orderPlaced: QueueDefinition<OrderPlaced> = {
  name: 'OrderPlaced',
  table: 'order_placed_queue',
  retries: 3,
  backoffSeconds: 60,
  maxBackoffSeconds: 200,
  leaseSeconds: 120,
  retainSeconds: 3600,
  fields: [
    { name: 'orderId', column: 'order_id', uuid: true },
    { name: 'placedAt', column: 'placed_at', timestamp: true },
    { name: 'priority', column: 'priority', default: 'low' },
    { name: 'quantity', column: 'quantity' },
    { name: 'gift', column: 'gift', boolean: true },
    { name: 'wait', column: 'wait', interval: true },
    { name: 'note', column: 'note' },
    { name: 'shipTo', column: 'ship_to', json: true },
    { name: 'tags', column: 'tags', list: true },
    { name: 'seenAt', column: 'seen_at', list: true, timestamp: true },
  ],
  statements: statements('order_placed_queue', COLUMNS, true),
  sqliteStatements: statements('order_placed_queue', COLUMNS, true),
};

const ping: QueueDefinition<{ sentAt?: string }> = {
  name: 'Ping',
  table: 'ping_queue',
  retries: 5,
  backoffSeconds: 30,
  maxBackoffSeconds: 3600,
  leaseSeconds: 60,
  retainSeconds: 0,
  fields: [{ name: 'sentAt', column: 'sent_at', timestamp: true }],
  statements: statements('ping_queue', ['sent_at'], false),
  sqliteStatements: statements('ping_queue', ['sent_at'], false),
};

let dir = '';
let open: SqliteDatabase[] = [];

/** A new SQLite file holding the queues' tables and an orders table, opened twice: two connections, as two processes would. */
function database(): [SqliteDatabase, SqliteDatabase] {
  dir = mkdtempSync(join(tmpdir(), 'queue-sqlite-'));
  const path = join(dir, 'queue.sqlite');
  const db = openSqlite(path);
  const other = openSqlite(path);
  open.push(db, other);
  const setup = openSqlite(path);
  for (const ddl of [
    createTable(
      'order_placed_queue',
      `order_id TEXT NOT NULL,
  placed_at TEXT DEFAULT (${NOW}) NOT NULL,
  priority TEXT NOT NULL,
  quantity INTEGER NOT NULL,
  gift INTEGER,
  wait TEXT,
  note TEXT,
  ship_to TEXT NOT NULL,
  tags TEXT DEFAULT '[]' NOT NULL,
  seen_at TEXT DEFAULT '[]' NOT NULL,`
    ),
    createTable('ping_queue', 'sent_at TEXT,'),
    'CREATE TABLE orders (id TEXT NOT NULL PRIMARY KEY)',
  ]) {
    setup.prepare(ddl).run();
  }
  setup.close();
  return [db, other];
}

afterEach(() => {
  for (const db of open) db.close();
  open = [];
  if (dir !== '') rmSync(dir, { recursive: true, force: true });
  dir = '';
});

/** A message's row: its state, attempts and last error, and the seconds until it is due. */
async function row(db: SqliteDatabase, id: string): Promise<{ state: string; attempts: number; last_error: string | null; due_in: number }> {
  const r = await db
    .prepare(`SELECT state, attempts, last_error, (julianday(due_at) - julianday('now')) * 86400 AS due_in FROM order_placed_queue WHERE id = ?1`)
    .bind(id)
    .first<{ state: string; attempts: number; last_error: string | null; due_in: number }>();
  if (r === null) throw new Error(`no message ${id}`);
  return r;
}

const MESSAGE: OrderPlaced = {
  orderId: '6F1C2F2E-7D1A-4B4A-9D43-3C7A1B2C3D4E',
  placedAt: '2026-10-11T09:15:00.123456+02:00',
  quantity: 9007199254740991,
  gift: false,
  wait: '90m',
  shipTo: { line1: '1 Main St', city: 'Springfield' },
  tags: ['a', 'b "c"', 'x,y'],
  seenAt: [new Date('2026-10-09T12:30:15.250Z')],
};

describe('the queue client on SQLite', () => {
  test('a message enqueued in a batch commits with its writes, or not at all', async () => {
    const [db] = database();
    await db.batch([db.prepare('INSERT INTO orders (id) VALUES (?1)').bind('one'), enqueueStatement(db, orderPlaced, MESSAGE)]);
    await expect(
      db.batch([db.prepare('INSERT INTO orders (id) VALUES (?1)').bind('one'), enqueueStatement(db, orderPlaced, { ...MESSAGE, orderId: '0c7a0e14-6a43-4f0e-8f1b-5d6c7e8f9a0b' })])
    ).rejects.toThrow();
    const columns = await db.prepare('SELECT order_id, placed_at, priority, quantity, gift, wait, note, ship_to, tags, seen_at FROM order_placed_queue').raw();
    expect(columns).toEqual([
      [
        '6f1c2f2e-7d1a-4b4a-9d43-3c7a1b2c3d4e',
        '2026-10-11T07:15:00.123456Z',
        'low',
        9007199254740991,
        0,
        '1h30m0s',
        null,
        '{"line1":"1 Main St","city":"Springfield"}',
        '["a","b \\"c\\"","x,y"]',
        '["2026-10-09T12:30:15.250Z"]',
      ],
    ]);
  });

  test('a message enqueued with a delay waits it out by the database clock, and one with none is claimed past it (D80)', async () => {
    const [db] = database();
    const later = '0c7a0e14-6a43-4f0e-8f1b-5d6c7e8f9a0b';
    await db.batch([enqueueStatement(db, orderPlaced, { ...MESSAGE, orderId: later }, { delaySeconds: 300 })]);
    await enqueueSqlite(db, orderPlaced, { ...MESSAGE, orderId: '1d8b1f25-7b54-4a1f-9a2c-6e7d8f9a0b1c' }, { delaySeconds: 0.5 });
    const due = (await db
      .prepare("SELECT order_id, round((julianday(due_at) - julianday('now')) * 86400, 1), state, attempts FROM order_placed_queue ORDER BY due_at")
      .raw()) as [string, number, string, number][];
    expect(due.map(row => [row[0], row[2], row[3]])).toEqual([
      ['1d8b1f25-7b54-4a1f-9a2c-6e7d8f9a0b1c', 'ready', 0],
      [later, 'ready', 0],
    ]);
    expect(due[0]?.[1]).toBeGreaterThan(-5);
    expect(due[0]?.[1]).toBeLessThanOrEqual(0.5);
    expect(due[1]?.[1]).toBeGreaterThan(295);
    expect(due[1]?.[1]).toBeLessThanOrEqual(300);
    const queue = sqliteQueue(db, orderPlaced);
    await db.prepare('DELETE FROM order_placed_queue WHERE order_id <> ?1').bind(later).run();
    expect(await queue.claim(5)).toEqual([]);
    await enqueueSqlite(db, orderPlaced, MESSAGE);
    const claims = await queue.claim(5);
    expect(claims.map(c => c.attempt)).toEqual([1]);
    expect(() => enqueueStatement(db, orderPlaced, MESSAGE, { delaySeconds: -1 })).toThrow(/delaySeconds is -1; it is a number of seconds, zero or more/);
  });

  test('a claim reads each field as the TypeScript types hold it, and two connections claim different messages', async () => {
    const [db, other] = database();
    await enqueueSqlite(db, orderPlaced, { ...MESSAGE, gift: true, priority: 'high', note: 'ring twice' });
    await enqueueSqlite(db, orderPlaced, { orderId: '0c7a0e14-6a43-4f0e-8f1b-5d6c7e8f9a0b', quantity: -3, shipTo: { line1: '2 Elm St', city: 'Shelbyville' } });
    const queue = sqliteQueue(db, orderPlaced);
    const first = await queue.claim(1);
    const second = await sqliteQueue(other, orderPlaced).claim(5);
    expect(first.length).toBe(1);
    expect(second.length).toBe(1);
    expect(first[0]!.id).not.toBe(second[0]!.id);
    const byOrder = new Map([...first, ...second].map(c => [c.message.orderId, c]));
    // A UUID is handed on in base62, the form a repository's row holds it in.
    const full = byOrder.get('3Nf1lmBDcdDKfsC9ccR4DG')!;
    expect(full.attempt).toBe(1);
    expect(full.message).toEqual({
      orderId: '3Nf1lmBDcdDKfsC9ccR4DG',
      placedAt: new Date('2026-10-11T07:15:00.123Z'),
      priority: 'high',
      quantity: 9007199254740991,
      gift: true,
      wait: '1h30m0s',
      note: 'ring twice',
      shipTo: { line1: '1 Main St', city: 'Springfield' },
      tags: ['a', 'b "c"', 'x,y'],
      seenAt: [new Date('2026-10-09T12:30:15.250Z')],
    });
    const unset = byOrder.get('NXgbePD9wdfLRTkUZGl1X')!;
    expect(unset.message.priority).toBe('low');
    expect(unset.message.tags).toEqual([]);
    expect('gift' in unset.message).toBe(false);
    expect(await queue.claim(5)).toEqual([]);
  });

  test('a failure waits the backoff doubled for each attempt, up to the maximum, until the message is dead', async () => {
    const [db] = database();
    await enqueueSqlite(db, orderPlaced, MESSAGE);
    const queue = sqliteQueue(db, orderPlaced);
    for (const [attempt, wait] of [
      [1, 60],
      [2, 120],
      [3, 200],
    ] as const) {
      const [claim] = await queue.claim(1);
      expect(claim!.attempt).toBe(attempt);
      expect(await queue.fail(claim!.id, claim!.token, `try ${attempt}`)).toBe(false);
      const r = await row(db, claim!.id);
      expect(r.state).toBe('ready');
      expect(r.last_error).toBe(`try ${attempt}`);
      expect(r.due_in).toBeGreaterThan(wait - 5);
      expect(r.due_in).toBeLessThanOrEqual(wait + 0.01);
      expect(await queue.claim(1)).toEqual([]);
      await expect(queue.complete(claim!.id, claim!.token)).rejects.toBeInstanceOf(ClaimLostError);
      await db.prepare(`UPDATE order_placed_queue SET due_at = strftime('%Y-%m-%dT%H:%M:%fZ', 'now', '-1 seconds')`).run();
    }
    const [last] = await queue.claim(1);
    expect(await queue.fail(last!.id, last!.token, 'the last')).toBe(true);
    expect((await row(db, last!.id)).state).toBe('dead');
    expect(await queue.claim(1)).toEqual([]);
  });

  test('bury makes a message dead at its first attempt, whatever retries it has left', async () => {
    const [db] = database();
    await enqueueSqlite(db, orderPlaced, MESSAGE);
    const queue = sqliteQueue(db, orderPlaced);
    const [claim] = await queue.claim(1);
    await queue.bury!(claim!.id, claim!.token, 'gone for good');
    const r = await row(db, claim!.id);
    expect(r.state).toBe('dead');
    expect(r.last_error).toBe('gone for good');
    expect(await queue.claim(1)).toEqual([]);
  });

  test('extend, release and complete change a message while its token claims it, and an expired claim is claimed again', async () => {
    const [db] = database();
    await enqueueSqlite(db, orderPlaced, MESSAGE);
    const queue = sqliteQueue(db, orderPlaced);
    const [claim] = await queue.claim(1, 10);
    await queue.extend(claim!.id, claim!.token, 600);
    const { expires } = (await db
      .prepare(`SELECT (julianday(claim_expires_at) - julianday('now')) * 86400 AS expires FROM order_placed_queue`)
      .first<{ expires: number }>())!;
    expect(expires).toBeGreaterThan(590);
    await queue.release(claim!.id, claim!.token);
    expect((await row(db, claim!.id)).attempts).toBe(0);
    await expect(queue.release(claim!.id, claim!.token)).rejects.toBeInstanceOf(ClaimLostError);

    const [again] = await queue.claim(1);
    expect(again!.token).not.toBe(claim!.token);
    await db.prepare(`UPDATE order_placed_queue SET claim_expires_at = strftime('%Y-%m-%dT%H:%M:%fZ', 'now', '-1 seconds')`).run();
    const [taken] = await queue.claim(1);
    expect(taken!.id).toBe(again!.id);
    expect(taken!.attempt).toBe(2);
    await expect(queue.complete(again!.id, again!.token)).rejects.toBeInstanceOf(ClaimLostError);
    await queue.complete(taken!.id, taken!.token);
    expect((await row(db, taken!.id)).state).toBe('done');
  });

  test("a claim marks dead a message whose last attempt's claim expired", async () => {
    const [db] = database();
    await enqueueSqlite(db, orderPlaced, MESSAGE);
    await db.prepare(`UPDATE order_placed_queue SET state = 'claimed', attempts = 4, claim_token = 'x', claim_expires_at = strftime('%Y-%m-%dT%H:%M:%fZ', 'now', '-1 seconds')`).run();
    expect(await sqliteQueue(db, orderPlaced).claim(1)).toEqual([]);
    const r = await db.prepare('SELECT state, last_error FROM order_placed_queue').first<{ state: string; last_error: string }>();
    expect(r).toEqual({ state: 'dead', last_error: 'the claim of its last attempt expired before its handler finished' });
  });

  test('a prune deletes the done messages past the retention a batch at a time, never a dead one', async () => {
    const [db] = database();
    const queue = sqliteQueue(db, orderPlaced);
    for (let i = 0; i < 7; i++) await enqueueSqlite(db, orderPlaced, MESSAGE);
    const claims = await queue.claim(7);
    for (const c of claims) await queue.complete(c.id, c.token);
    await db.prepare(`UPDATE order_placed_queue SET updated_at = strftime('%Y-%m-%dT%H:%M:%fZ', 'now', '-2 hours')`).run();
    await db.prepare(`UPDATE order_placed_queue SET updated_at = strftime('%Y-%m-%dT%H:%M:%fZ', 'now', '-1 minutes') WHERE id = ?1`).bind(claims[0]!.id).run();
    await db.prepare(`UPDATE order_placed_queue SET state = 'dead', updated_at = '2000-01-01T00:00:00.000Z' WHERE id = ?1`).bind(claims[1]!.id).run();
    expect(await queue.prune(3)).toBe(3);
    expect(await queue.prune(3)).toBe(2);
    expect(await queue.prune(3)).toBe(0);
    const left = await db.prepare('SELECT id, state FROM order_placed_queue ORDER BY state').all<{ id: string; state: string }>();
    expect(left.results).toEqual([
      { id: claims[1]!.id, state: 'dead' },
      { id: claims[0]!.id, state: 'done' },
    ]);
  });

  test('a queue that keeps no done message deletes it as it completes it', async () => {
    const [db] = database();
    await enqueueSqlite(db, ping, {});
    const queue = sqliteQueue(db, ping);
    const [claim] = await queue.claim(1);
    expect(claim!.message).toEqual({});
    await queue.complete(claim!.id, claim!.token);
    expect(await db.prepare('SELECT COUNT(*) AS n FROM ping_queue').first('n')).toBe(0);
  });

  test('a row the claim cannot read fails alone, and the others reach their handlers', async () => {
    const [db] = database();
    await enqueueSqlite(db, orderPlaced, MESSAGE);
    await db.prepare(`INSERT INTO order_placed_queue (order_id, priority, quantity, ship_to) VALUES ('0c7a0e14-6a43-4f0e-8f1b-5d6c7e8f9a0b', 'low', 1, '{not json')`).run();
    const claims = await sqliteQueue(db, orderPlaced).claim(5);
    expect(claims.map(c => c.message.orderId)).toEqual(['3Nf1lmBDcdDKfsC9ccR4DG']);
    const bad = await db
      .prepare(`SELECT state, attempts, last_error FROM order_placed_queue WHERE order_id = '0c7a0e14-6a43-4f0e-8f1b-5d6c7e8f9a0b'`)
      .first<{ state: string; attempts: number; last_error: string }>();
    expect(bad!.state).toBe('ready');
    expect(bad!.attempts).toBe(1);
    expect(bad!.last_error.startsWith(`${UNREADABLE}: `)).toBe(true);
  });

  test('a base62 UUID goes hyphenated, as Go and Rust write it, and text that is no UUID is refused', async () => {
    const [db] = database();
    await enqueueSqlite(db, orderPlaced, { ...MESSAGE, orderId: '3Nf1lmBDcdDKfsC9ccR4DG' });
    expect(await db.prepare('SELECT order_id FROM order_placed_queue').first('order_id')).toBe('6f1c2f2e-7d1a-4b4a-9d43-3c7a1b2c3d4e');
    expect(() => enqueueStatement(db, orderPlaced, { ...MESSAGE, orderId: 'not a uuid' })).toThrow(/is no UUID/);
  });

  test("a NULL maximum backoff caps nothing, as Postgres's LEAST ignores it", async () => {
    const [db] = database();
    await enqueueSqlite(db, orderPlaced, MESSAGE);
    const queue = sqliteQueue(db, { ...orderPlaced, maxBackoffSeconds: null as unknown as number });
    const [claim] = await queue.claim(1);
    expect(await queue.fail(claim!.id, claim!.token, 'once')).toBe(false);
    const r = await row(db, claim!.id);
    expect(r.state).toBe('ready');
    expect(r.due_in).toBeGreaterThan(55);
  });

  test("a server's read-then-enqueue batches run beside a polling worker in another process, never busy", async () => {
    const [db] = database();
    const file = (db as unknown as { path: string }).path;
    const stop = join(dir, 'stop');
    const script = join(dir, 'worker.ts');
    writeFileSync(
      script,
      `import { openSqlite, sqliteQueue } from ${JSON.stringify(join(import.meta.dir, 'sqlite.ts'))};
import { existsSync } from 'node:fs';
const definition = JSON.parse(process.argv[3]);
const db = openSqlite(process.argv[2]);
const queue = sqliteQueue(db, definition);
let done = 0;
while (!existsSync(process.argv[4])) {
  for (const claim of await queue.claim(10)) {
    await queue.complete(claim.id, claim.token);
    done++;
  }
  await Bun.sleep(1);
}
console.log(done);
db.close();
`
    );
    const worker = Bun.spawn(['bun', script, file, JSON.stringify(orderPlaced), stop], { stdout: 'pipe', stderr: 'pipe' });
    const total = 300;
    for (let i = 0; i < total; i++) {
      await db.batch([db.prepare('SELECT COUNT(*) AS n FROM orders'), db.prepare('INSERT INTO orders (id) VALUES (?1)').bind(`o${i}`), enqueueStatement(db, orderPlaced, MESSAGE)]);
    }
    for (let i = 0; i < 1000 && (await db.prepare(`SELECT COUNT(*) AS n FROM order_placed_queue WHERE state = 'done'`).first('n')) !== total; i++) {
      await Bun.sleep(10);
    }
    writeFileSync(stop, '');
    const [code, out, err] = await Promise.all([worker.exited, new Response(worker.stdout).text(), new Response(worker.stderr).text()]);
    expect(err).toBe('');
    expect(code).toBe(0);
    expect(Number(out.trim())).toBe(total);
  });

  test("a batch that reads before it writes waits for another process's write lock, never failing on a stale snapshot", async () => {
    const [db] = database();
    const file = (db as unknown as { path: string }).path;
    const locked = join(dir, 'locked');
    const script = join(dir, 'writer.ts');
    // Another process holds the write lock with a write pending for 300 ms,
    // as a worker's claim would.
    writeFileSync(
      script,
      `import { Database } from 'bun:sqlite';
import { writeFileSync } from 'node:fs';
const db = new Database(process.argv[2]);
db.run('PRAGMA busy_timeout = 5000');
db.run('BEGIN IMMEDIATE');
db.run("INSERT INTO orders (id) VALUES ('other')");
writeFileSync(process.argv[3], '');
Bun.sleepSync(300);
db.run('COMMIT');
db.close();
`
    );
    const writer = Bun.spawn(['bun', script, file, locked], { stderr: 'pipe' });
    for (let i = 0; i < 500 && !(await Bun.file(locked).exists()); i++) await Bun.sleep(10);
    // A deferred transaction would read a snapshot here, then fail to write
    // once the other commits (SQLITE_BUSY_SNAPSHOT); an IMMEDIATE one waits.
    await db.batch([db.prepare('SELECT COUNT(*) AS n FROM orders'), db.prepare("INSERT INTO orders (id) VALUES ('mine')"), enqueueStatement(db, orderPlaced, MESSAGE)]);
    expect(await writer.exited).toBe(0);
    expect(await db.prepare('SELECT COUNT(*) AS n FROM orders').first('n')).toBe(2);
    expect(await db.prepare("SELECT journal_mode AS m FROM pragma_journal_mode").first('m')).toBe('wal');
  });

  test('the ./d1 entry exports no claims: no worker claims on D1', () => {
    expect('sqliteQueue' in d1).toBe(false);
    expect('enqueueStatement' in d1).toBe(true);
  });

  test('a definition with no statements on SQLite is refused', () => {
    const [db] = database();
    const { sqliteStatements: _, ...postgresOnly } = orderPlaced;
    expect(() => sqliteQueue(db, postgresOnly)).toThrow(/carries no statements on SQLite/);
    expect(() => enqueueStatement(db, postgresOnly, MESSAGE)).toThrow(/carries no statements on SQLite/);
  });
});

describe('a field on SQLite', () => {
  test('a timestamp is RFC 3339 in UTC, its fraction kept', () => {
    expect(utcTimestamp('2026-10-11T09:15:00.123456+02:00')).toBe('2026-10-11T07:15:00.123456Z');
    expect(utcTimestamp('2026-10-11T00:15:00-01:30')).toBe('2026-10-11T01:45:00Z');
    expect(utcTimestamp('2026-10-11T09:15:00.5z')).toBe('2026-10-11T09:15:00.5Z');
    expect(utcTimestamp('2026-10-11T09:15:00+0200')).toBe('2026-10-11T07:15:00Z');
    expect(utcTimestamp(new Date('2026-10-11T09:15:00.5Z'))).toBe('2026-10-11T09:15:00.500Z');
    expect(() => utcTimestamp('yesterday')).toThrow(/no RFC 3339 timestamp/);
  });

  test('a vector, and a list of them, is its JSON text (#662)', () => {
    const vector = { name: 'v', column: 'v', vector: true, dimensions: 3 };
    const vectors = { name: 'vs', column: 'vs', list: true, vector: true, dimensions: 3 };
    expect(sqliteColumnValue([0.5, -1, 1e-7], vector)).toBe('[0.5,-1,1e-7]');
    expect(sqliteMemberValue('[0.5,-1,1e-7]', vector)).toEqual([0.5, -1, 1e-7]);
    expect(() => sqliteColumnValue([1, Number.NaN, 0], vector)).toThrow(/finite numbers/);
    expect(sqliteColumnValue([[0.5, -1, 2], [0.25, 0, -0.125]], vectors)).toBe('[[0.5,-1,2],[0.25,0,-0.125]]');
    expect(sqliteColumnValue([], vectors)).toBe('[]');
    expect(sqliteMemberValue('[[0.5,-1,2],[0.25,0,-0.125]]', vectors)).toEqual([[0.5, -1, 2], [0.25, 0, -0.125]]);
    expect(() => sqliteColumnValue([[1, 2, 3], 'x'], vectors)).toThrow(/element 1: .*no vector/);
  });

  test('each mark converts its column both ways', () => {
    expect(sqliteColumnValue(true, { name: 'b', column: 'b', boolean: true })).toBe(1);
    expect(() => sqliteColumnValue('yes', { name: 'b', column: 'b', boolean: true })).toThrow(/no boolean/);
    expect(sqliteMemberValue(0, { name: 'b', column: 'b', boolean: true })).toBe(false);
    expect(sqliteColumnValue([true, false], { name: 'b', column: 'b', list: true, boolean: true })).toBe('[true,false]');
    expect(sqliteColumnValue(['A1B2C3D4-E5F6-4A7B-8C9D-0E1F2A3B4C5D'], { name: 'u', column: 'u', list: true, uuid: true })).toBe('["a1b2c3d4-e5f6-4a7b-8c9d-0e1f2a3b4c5d"]');
    expect(sqliteColumnValue('1500ms', { name: 'd', column: 'd', interval: true })).toBe('1.5s');
    expect(sqliteMemberValue('250µs', { name: 'd', column: 'd', interval: true })).toBe('250us');
    expect(sqliteColumnValue(['1500ms', '90m', '250\u00b5s'], { name: 'ds', column: 'ds', list: true, interval: true })).toBe('["1.5s","1h30m0s","250us"]');
    expect(sqliteColumnValue([], { name: 'ds', column: 'ds', list: true, interval: true })).toBe('[]');
    expect(() => sqliteColumnValue(['1 day'], { name: 'ds', column: 'ds', list: true, interval: true })).toThrow(/element 0: .*no duration/);
    expect(sqliteMemberValue('["250\u00b5s","1500ms"]', { name: 'ds', column: 'ds', list: true, interval: true })).toEqual(['250us', '1.5s']);
    expect(sqliteMemberValue('[]', { name: 'ds', column: 'ds', list: true, interval: true })).toEqual([]);
    expect(() => sqliteMemberValue('["not a duration"]', { name: 'ds', column: 'ds', list: true, interval: true })).toThrow(/element 0: .*no duration/);
    expect(() => sqliteColumnValue({ lat: 1, lon: 2 }, { name: 'p', column: 'p', point: true })).toThrow(/no storage for a location/);
    expect(() => sqliteColumnValue([{ lat: 1, lon: 2 }], { name: 'ps', column: 'ps', list: true, point: true })).toThrow(/no storage for a location/);
    expect(sqliteColumnValue(9007199254740991n, { name: 'n', column: 'n' })).toBe(9007199254740991);
    expect(() => sqliteColumnValue(9007199254740992n, { name: 'n', column: 'n' })).toThrow(/out of the range/);
  });

  test('duration lists round-trip through SQLite in canonical text and fail invalid rows alone', async () => {
    const [db] = database();
    await db
      .prepare(createTable('intervals_planned_queue', "seq INTEGER NOT NULL,\n  splits TEXT DEFAULT '[]' NOT NULL,\n  pauses TEXT,"))
      .run();
    const def: QueueDefinition<{ seq: number; splits: string[]; pauses?: string[] }> = {
      ...ping,
      name: 'IntervalsPlanned',
      table: 'intervals_planned_queue',
      retainSeconds: 3600,
      fields: [
        { name: 'seq', column: 'seq' },
        { name: 'splits', column: 'splits', list: true, interval: true },
        { name: 'pauses', column: 'pauses', list: true, interval: true },
      ],
      statements: statements('intervals_planned_queue', ['seq', 'splits', 'pauses'], true),
      sqliteStatements: statements('intervals_planned_queue', ['seq', 'splits', 'pauses'], true),
    };
    await enqueueSqlite(db, def, { seq: 1, splits: ['90m', '-1m30.25s', '250\u00b5s'], pauses: ['1500ms'] });
    await enqueueSqlite(db, def, { seq: 2, splits: [] });
    await db.prepare(`INSERT INTO intervals_planned_queue (seq, splits) VALUES (3, '["1500ms","250\u00b5s"]')`).run();
    await db.prepare(`INSERT INTO intervals_planned_queue (seq, splits) VALUES (4, '["not a duration"]')`).run();

    const stored = await db.prepare('SELECT seq, splits, pauses FROM intervals_planned_queue WHERE seq <= 2 ORDER BY seq').raw();
    expect(stored).toEqual([
      [1, '["1h30m0s","-1m30.25s","250us"]', '["1.5s"]'],
      [2, '[]', null],
    ]);

    const claims = await sqliteQueue(db, def).claim(10);
    expect(claims.map(c => c.message).sort((a, b) => a.seq - b.seq)).toEqual([
      { seq: 1, splits: ['1h30m0s', '-1m30.25s', '250us'], pauses: ['1.5s'] },
      { seq: 2, splits: [] },
      { seq: 3, splits: ['1.5s', '250us'] },
    ]);
    const bad = await db
      .prepare('SELECT state, attempts, last_error FROM intervals_planned_queue WHERE seq = 4')
      .first<{ state: string; attempts: number; last_error: string }>();
    expect(bad?.state).toBe('ready');
    expect(bad?.attempts).toBe(1);
    expect(bad?.last_error.startsWith(`${UNREADABLE}: `)).toBe(true);
  });
});

describe('JSON columns on SQLite', () => {
  test("a JSON column's text is decoded once: a JSON string reads as the string, and JSON of another kind than its type's is refused", () => {
    const any = { name: 'detail', column: 'detail', json: true };
    expect(sqliteMemberValue('"1"', any)).toBe('1');
    expect(sqliteMemberValue('"x"', any)).toBe('x');
    expect(sqliteMemberValue('1', any)).toBe(1);
    expect(sqliteMemberValue('[1,"x"]', any)).toEqual([1, 'x']);
    const address = { name: 'shipTo', column: 'ship_to', json: true, shape: 'object' as const };
    expect(sqliteMemberValue('{"line1":"1 Main St"}', address)).toEqual({ line1: '1 Main St' });
    expect(sqliteMemberValue('null', address)).toBeNull();
    expect(() => sqliteMemberValue('"no address"', address)).toThrow('holds a string, where its type is an object');
    expect(() => sqliteMemberValue('{"a":1}', { ...address, shape: 'list' as const })).toThrow('holds an object, where its type is a list');
    expect(() => sqliteMemberValue('{not json', address)).toThrow(/^holds no JSON: /);
    expect(() => sqliteMemberValue(1, address)).toThrow('the column holds 1, no JSON text');
  });

  test('a JSON value reads back as it was enqueued, a JSON string among them', async () => {
    const [db] = database();
    await db.prepare(createTable('note_queue', 'seq INTEGER NOT NULL,\n  detail TEXT NOT NULL,')).run();
    const note: QueueDefinition<{ seq: number; detail: unknown }> = {
      ...ping,
      name: 'Note',
      table: 'note_queue',
      retainSeconds: 3600,
      fields: [
        { name: 'seq', column: 'seq' },
        { name: 'detail', column: 'detail', json: true },
      ],
      statements: statements('note_queue', ['seq', 'detail'], true),
      sqliteStatements: statements('note_queue', ['seq', 'detail'], true),
    };
    const values: unknown[] = ['1', 'x', '', '{"a":1}', 1, 2.5, true, false, { a: '1', b: [1, 'x'] }, ['1', 2]];
    for (const [seq, detail] of values.entries()) await enqueueSqlite(db, note, { seq, detail });
    const claims = await sqliteQueue(db, note).claim(values.length + 1);
    expect(claims.map(c => c.message).sort((a, b) => a.seq - b.seq)).toEqual(values.map((detail, seq) => ({ seq, detail })));
  });
});

describe('a queue with a key on SQLite (D80)', () => {
  test("enqueueStatement ends with the queue's conflict clause, so one message waits per key", async () => {
    const [db] = database();
    const setup = [
      "CREATE TABLE stock_checked_queue (id TEXT PRIMARY KEY DEFAULT (lower(hex(randomblob(16)))), sku TEXT NOT NULL, quantity INTEGER NOT NULL, state TEXT NOT NULL DEFAULT 'ready')",
      "CREATE UNIQUE INDEX uq_stock_checked_queue_ready_key ON stock_checked_queue (sku) WHERE state = 'ready'",
    ];
    for (const ddl of setup) await db.prepare(ddl).run();
    const sqlite = statements('stock_checked_queue', ['sku', 'quantity'], false);
    const definition: QueueDefinition<{ sku: string; quantity: number }> = {
      name: 'StockChecked',
      table: 'stock_checked_queue',
      retries: 5,
      backoffSeconds: 30,
      maxBackoffSeconds: 3600,
      leaseSeconds: 60,
      retainSeconds: 0,
      fields: [
        { name: 'sku', column: 'sku' },
        { name: 'quantity', column: 'quantity' },
      ],
      statements: sqlite,
      sqliteStatements: { ...sqlite, conflict: "ON CONFLICT (sku) WHERE state = 'ready' DO NOTHING" },
    };
    for (const quantity of [1, 2, 3]) await db.batch([enqueueStatement(db, definition, { sku: 'SKU-1', quantity })]);
    expect(await db.prepare('SELECT sku, quantity FROM stock_checked_queue').raw()).toEqual([['SKU-1', 1]]);
  });
});

describe('the enqueue in an ORM transaction and the claims over a SqlDatabase (D189)', () => {
  type Client = { query(config: { text: string; values: unknown[] }): Promise<{ rows: unknown[]; rowCount: number | null }> };
  /** What a transaction of sqliteOrm's is to enqueue: its dialect, and a query on its connection. */
  const over = (client: Client) => ({
    [Symbol.for('superschematic.orm.dialect')]: 'sqlite',
    query: (config: { text: string; values: unknown[] }) => client.query(config),
  });

  test("enqueue writes SQLite's statement in the ORM's transaction, which a rollback undoes, with a delay by the database's clock", async () => {
    const [db] = database();
    const pool = sqliteOrmPool(db);
    await pool.transaction('BEGIN', client => enqueue(over(client), orderPlaced, MESSAGE, { delaySeconds: 600 }));
    await expect(
      pool.transaction('BEGIN', async client => {
        await enqueue(over(client), orderPlaced, { ...MESSAGE, orderId: '0c7a0e14-6a43-4f0e-8f1b-5d6c7e8f9a0b' });
        throw new Error('the change failed');
      })
    ).rejects.toThrow('the change failed');
    const rows = await db.prepare(`SELECT order_id, (julianday(due_at) - julianday('now')) * 86400 AS due_in FROM order_placed_queue`).all<{ order_id: string; due_in: number }>();
    expect(rows.results.map(r => r.order_id)).toEqual(['6f1c2f2e-7d1a-4b4a-9d43-3c7a1b2c3d4e']);
    expect(rows.results[0]!.due_in).toBeGreaterThan(590);
    // Due later: no claim takes it yet.
    expect(await claimsOver(db, orderPlaced).claim(5)).toEqual([]);
  });

  test("claimsOver claims over a SqlDatabase in the connection's turn, after a transaction open on it", async () => {
    const [db] = database();
    await enqueueSqlite(db, ping, {});
    const pool = sqliteOrmPool(db);
    const queue = claimsOver(db, ping);
    const order: string[] = [];
    let open!: () => void;
    const held = new Promise<void>(resolve => (open = resolve));
    const handler = pool.transaction('BEGIN', async client => {
      await held;
      await client.query({ text: 'INSERT INTO orders (id) VALUES (?1)', values: ['held'] });
      order.push('committed');
    });
    await new Promise(resolve => setTimeout(resolve, 5));
    // A claim the worker makes while a handler's transaction is open waits for it.
    const claimed = queue.claim(1).then(claims => order.push(`claimed ${claims.length}`));
    await new Promise(resolve => setTimeout(resolve, 20));
    open();
    await handler;
    await claimed;
    expect(order).toEqual(['committed', 'claimed 1']);
    // A worker's queue of the claims hands each message to its handler.
    await enqueueSqlite(db, ping, { sentAt: '2026-11-26T10:00:00Z' });
    const handled: unknown[] = [];
    const worker = workerQueueOf(queue, async message => void handled.push(message));
    const [message] = await worker.claim(1, 30);
    await message!.handle(new AbortController().signal);
    await worker.complete(message!.id, message!.token);
    expect(handled).toEqual([{ sentAt: new Date('2026-11-26T10:00:00Z') }]);
    expect(worker.slot).toBeUndefined();
    expect(worker.nextDue).toBeDefined();
    expect(await worker.nextDue!()).toBeUndefined();
    await enqueueSqlite(db, ping, {}, { delaySeconds: 45 });
    const due = await worker.nextDue!();
    expect(due).toBeGreaterThan(35);
    // Allow small headroom for SQLite's julianday() float64 subtraction rounding up by tens of microseconds in the same millisecond.
    expect(due).toBeLessThanOrEqual(46);
  });

  test('nextDue reads the seconds until the first ready message that waits falls due, and undefined when none waits (D145)', async () => {
    const [db] = database();
    const queue = sqliteQueue(db, orderPlaced);
    expect(await queue.nextDue()).toBeUndefined();
    await enqueueSqlite(db, orderPlaced, MESSAGE);
    expect(await queue.nextDue()).toBeUndefined();
    await enqueueSqlite(db, orderPlaced, { ...MESSAGE, orderId: '0c7a0e14-6a43-4f0e-8f1b-5d6c7e8f9a0b' }, { delaySeconds: 90 });
    await enqueueSqlite(db, orderPlaced, { ...MESSAGE, orderId: '1d8b1f25-7b54-4a1f-9a2c-6e7d8f9a0b1c' }, { delaySeconds: 40 });
    const seconds = await queue.nextDue();
    expect(seconds).toBeGreaterThan(30);
    expect(seconds).toBeLessThanOrEqual(41);
    const { nextDue: _, ...legacy } = orderPlaced.sqliteStatements!;
    expect(await sqliteQueue(db, { ...orderPlaced, sqliteStatements: legacy }).nextDue()).toBeUndefined();
  });

  test('Default<T, "now"> fields omit unset values so SQLite stamps them and keep explicit ones (#667)', async () => {
    interface Stamped {
      seq: number;
      at: Date;
      on: string;
      clock: string;
    }
    type StampedEnqueue = Omit<Stamped, 'at' | 'on' | 'clock'> & Partial<Pick<Stamped, 'at' | 'on' | 'clock'>>;
    const [db] = database();
    await db
      .prepare(
        createTable(
          'stamped_queue',
          `seq INTEGER NOT NULL,
  at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')),
  on_date TEXT NOT NULL DEFAULT (date('now')),
  clock TEXT NOT NULL DEFAULT (time('now')),`
        )
      )
      .run();
    const def: QueueDefinition<Stamped, StampedEnqueue> = {
      ...ping,
      name: 'Stamped',
      table: 'stamped_queue',
      retainSeconds: 3600,
      fields: [
        { name: 'seq', column: 'seq' },
        { name: 'at', column: 'at', timestamp: true, defaultNow: true },
        { name: 'on', column: 'on_date', defaultNow: true },
        { name: 'clock', column: 'clock', defaultNow: true },
      ],
      statements: statements('stamped_queue', ['seq', 'at', 'on_date', 'clock'], true),
      sqliteStatements: statements('stamped_queue', ['seq', 'at', 'on_date', 'clock'], true),
    };
    await enqueueSqlite(db, def, { seq: 1 });
    await enqueueSqlite(db, def, { seq: 2, at: null as unknown as Date, on: '', clock: '' });
    await enqueueSqlite(db, def, { seq: 3, at: new Date('2026-01-02T03:04:05.500Z'), on: '2026-01-02', clock: '03:04:05' });

    const claims = (await sqliteQueue(db, def).claim(10)).sort((a, b) => a.message.seq - b.message.seq);
    expect(claims).toHaveLength(3);
    for (const c of [claims[0]!, claims[1]!]) {
      expect(c.message.at).toBeInstanceOf(Date);
      expect(Number.isNaN(c.message.at.getTime())).toBe(false);
      expect(c.message.on).toMatch(/^\d{4}-\d{2}-\d{2}$/);
      expect(c.message.clock).toMatch(/^\d{2}:\d{2}:\d{2}$/);
    }
    expect(claims[2]!.message).toEqual({
      seq: 3,
      at: new Date('2026-01-02T03:04:05.500Z'),
      on: '2026-01-02',
      clock: '03:04:05',
    });
  });

  test('in-order serialized queue breaks same-millisecond ties by rowid rather than random UUID (#588)', async () => {
    interface RowEvent {
      rowKey: string;
      seq: number;
    }
    const [db] = database();
    await db
      .prepare(createTable('row_event_queue', 'row_key TEXT NOT NULL,\n  seq INTEGER NOT NULL,'))
      .run();
    const head = `((m.state = 'ready' AND m.due_at <= ${NOW}) OR (m.state = 'claimed' AND m.claim_expires_at <= ${NOW}))
    AND NOT EXISTS (SELECT 1 FROM row_event_queue AS o WHERE o.row_key = m.row_key AND o.id <> m.id
      AND (o.state = 'claimed' OR (m.state = 'ready' AND o.state = 'ready' AND (o.created_at, o.rowid) < (m.created_at, m.rowid))))`;
    const base = statements('row_event_queue', ['row_key', 'seq'], false);
    const inOrderStatements: QueueStatements = {
      ...base,
      claim: `UPDATE row_event_queue SET state = 'claimed', attempts = attempts + 1, claim_token = ${UUID},
  claim_expires_at = ${IN('?2')}, updated_at = ${NOW}
WHERE id IN (
  SELECT m.id FROM row_event_queue AS m
  WHERE ${head}
  ORDER BY m.due_at, m.rowid
  LIMIT ?1
)
RETURNING id, claim_token, attempts, row_key, seq`,
      due: `SELECT 1 FROM row_event_queue AS m\nWHERE ${head}\nLIMIT 1`,
    };
    const def: QueueDefinition<RowEvent> = {
      ...ping,
      name: 'RowEvent',
      table: 'row_event_queue',
      retainSeconds: 0,
      fields: [
        { name: 'rowKey', column: 'row_key' },
        { name: 'seq', column: 'seq' },
      ],
      statements: inOrderStatements,
      sqliteStatements: inOrderStatements,
    };

    // Insert 3 events for the same row_key with identical millisecond timestamps
    // and descending UUIDs so an id tie-breaker would claim them backwards (3, 2, 1).
    const sameTime = '2026-01-01T00:00:00.000Z';
    for (const [id, seq] of [
      ['ffffffff-ffff-4fff-8fff-ffffffffffff', 1],
      ['88888888-8888-4888-8888-888888888888', 2],
      ['00000000-0000-4000-8000-000000000000', 3],
    ] as const) {
      await db
        .prepare(
          'INSERT INTO row_event_queue (id, row_key, seq, state, attempts, due_at, created_at, updated_at) VALUES (?1, ?2, ?3, \'ready\', 0, ?4, ?4, ?4)'
        )
        .bind(id, 'row-1', seq, sameTime)
        .run();
    }

    const q = sqliteQueue(db, def);
    const seen: number[] = [];
    for (let i = 0; i < 3; i++) {
      const claimed = await q.claim(10);
      expect(claimed).toHaveLength(1);
      seen.push(claimed[0]!.message.seq);
      await q.complete(claimed[0]!.id, claimed[0]!.token);
    }
    expect(seen).toEqual([1, 2, 3]);
  });

  test('canonicalizes Generic.Decimal scalars and lists on SQLite and refuses vector fields (#662)', async () => {
    const [db] = database();
    await db
      .prepare(createTable('price_queue', 'rate NUMERIC NOT NULL,\n  tiers TEXT,'))
      .run();
    const st = statements('price_queue', ['rate', 'tiers'], false);
    const priceDef: QueueDefinition<{ rate: string; tiers?: string[] }> = {
      ...ping,
      name: 'PriceQuoted',
      table: 'price_queue',
      retainSeconds: 0,
      fields: [
        { name: 'rate', column: 'rate', numeric: true },
        { name: 'tiers', column: 'tiers', list: true, numeric: true },
      ],
      statements: st,
      sqliteStatements: st,
    };

    await enqueueSqlite(db, priceDef, { rate: '007.50', tiers: ['01.20', '-0.00'] });
    await enqueueSqlite(db, priceDef, { rate: '0.0000001' });
    const claims = await sqliteQueue(db, priceDef).claim(10);
    expect(claims).toHaveLength(2);
    expect(claims[0]!.message).toEqual({ rate: '7.5', tiers: ['1.2', '0'] });
    expect(claims[1]!.message).toEqual({ rate: '0.0000001' });

    expect(() => sqliteColumnValue('NaN', { name: 'rate', column: 'rate', numeric: true })).toThrow('Generic.Decimal');
    expect(sqliteMemberValue(1e-7, { name: 'rate', column: 'rate', numeric: true })).toBe('0.0000001');
  });

  test('holds vector fields as their JSON text on SQLite (#662)', async () => {
    const [db] = database();
    await db
      .prepare(createTable('embed_queue', `embedding TEXT NOT NULL CHECK (json_array_length(embedding) >= 3 AND json_array_length(embedding) <= 3),\n  chunks TEXT,`))
      .run();
    const st = statements('embed_queue', ['embedding', 'chunks'], false);
    const embedDef: QueueDefinition<{ embedding: number[]; chunks?: number[][] }> = {
      ...ping,
      name: 'EmbedJob',
      table: 'embed_queue',
      retainSeconds: 0,
      fields: [
        { name: 'embedding', column: 'embedding', vector: true, dimensions: 3 },
        { name: 'chunks', column: 'chunks', list: true, vector: true, dimensions: 3 },
      ],
      statements: st,
      sqliteStatements: st,
    };

    await enqueueSqlite(db, embedDef, { embedding: [0.5, -1, 1e-7], chunks: [[1, 2, 3], [0.25, 0, -0.125]] });
    await enqueueSqlite(db, embedDef, { embedding: [0, 0, 1] });
    const claims = await sqliteQueue(db, embedDef).claim(10);
    expect(claims).toHaveLength(2);
    expect(claims[0]!.message).toEqual({ embedding: [0.5, -1, 1e-7], chunks: [[1, 2, 3], [0.25, 0, -0.125]] });
    expect(claims[1]!.message).toEqual({ embedding: [0, 0, 1] });
    // The column's CHECK holds a vector to its dimensions.
    await expect(enqueueSqlite(db, embedDef, { embedding: [1, 2] })).rejects.toThrow();
  });
});
