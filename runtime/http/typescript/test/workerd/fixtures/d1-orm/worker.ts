// The D1 repositories fixture (D182, D186, D189): the generated repositories
// on SQLite of five databases, each its orm-sqlite.ts (<prefix>-orm.ts) and
// its sqlite/create.sql (<prefix>-sql.ts), which
// TestTheWorkerdD1FixtureIsCurrent writes here, run over the runtime's built
// ./d1 entry inside workerd: fixture-references-db's (records),
// fixture-recurrence-db's (filings), fixture-search-db's (search),
// fixture-notifications-db's (notices, with its queues.ts) and
// fixture-rich-derive-db's (pages). The behaviors' core is the wasm32 module the
// rules package ships, which the Worker passes createOrm (rules).
//
// D1 is SQLite behind a binding, which workerd does not serve on its own, so
// a stand-in here plays it over a Durable Object's SQLite storage, workerd's
// own SQLite, which runs no BEGIN or SAVEPOINT, as D1 runs none: prepare,
// bind and all, run and first, each statement run alone in the object and
// answered with its rows and its changes, as D1's meta counts them; and
// batch, whose statements run in one of the object's transactions, all or
// none, as D1 runs a batch. The test handler applies each create.sql there,
// triggers and all, and then, as the repositories run them:
//   - a private note is read by its owner and by no one else, in a read, a
//     list and a count, and a named one by whom it names: the audience's
//     triggers resolve it, and each read keeps to it through json_each;
//   - a reference to a private note is left out for another reader, and its
//     owner hears how many rows they cannot see point at it;
//   - a note's delete clears the references to it and enqueues a cleared
//     message, through the note's trigger;
//   - a file's upload is begun, its bytes put, completed, listed, read,
//     viewed, processed and detached, which enqueues its release;
//   - a ticket, which composes Comments, is created, renamed and its thread
//     posted to through the core, each change set one batch;
//   - a filing's recurrence is set, which plans its occurrences and arms its
//     deadlines in one batch; the remind deadline a worker claimed fires,
//     its batch spending the claim with the occurrence's reminder and the
//     events it emits, and a claim another holds spends and writes nothing;
//     the calendar merges the occurrences and a contract's end date;
//   - rows of five tables are indexed by the queue's worker, whose index
//     rows' words workerd's SQLite keeps in FTS5, and a search ranks them
//     with each caller's audience checked inside the query: a private row
//     never shows to another, a delete and an audience change hold at once,
//     a row's conversation is found with it, and scope keeps to its filter;
//   - an event raised in a transaction is routed by the notifier's worker
//     queue, claimed over the D1 binding: the owner hears of it by SMS, a
//     watcher who cannot read the ticket does not, the escalation waits as a
//     delayed message, a reply acknowledges as its sender, and a released
//     claim is due again;
//   - a page's document links to another page, whose backlink follows the
//     document's writes and a Collaborative commit, and the document's words
//     are indexed and not its JSON's (#1348);
//   - a thousand rows below one are deleted, restored and purged, each in
//     one command and one batch, over a core written here (#1360);
//   - a page of a row's sub-table is read in order, and checked again in the
//     batch when it was read under a lock (#1360).
import { DurableObject } from 'cloudflare:workers';
import { SecretValue } from '../../../../dist/index.js';
import {
  DOCUMENT_ROLE,
  NotFoundError,
  WebFieldKeyring,
  createNotifier,
  execute,
  indexSearch,
  readCalendar,
  runDeadline,
  runDelete,
  runRestore,
  searchTables,
  sqliteOrm,
  sqliteRulesStore,
  uuidFromDb,
  uuidToDb,
  type CoreCaller,
  type CoreReadRequest,
  type CoreRowWrite,
  type RulesCore,
  type RulesHost,
  type SqlDatabase,
  type SqlPreparedStatement,
  type SqlResult,
  type SqlValue,
} from '../../../../dist/d1.js';
import { openR2Bucket, type R2BucketBinding, type R2ObjectLike, type R2PutValue } from '../../../../dist/r2.js';
import { initSync } from '../../../../../../rules/typescript/dist/index.js';
import rulesWasm from './superschematic_rules_wasm.wasm';
import { createOrm } from './records-orm.ts';
import { createSQL } from './records-sql.ts';
import { createOrm as createFilings } from './filings-orm.ts';
import { createSQL as filingsSQL } from './filings-sql.ts';
import { contractTable, createOrm as createSearch } from './search-orm.ts';
import { createSQL as searchSQL } from './search-sql.ts';
import { createOrm as createNotices } from './notices-orm.ts';
import { createSQL as noticesSQL } from './notices-sql.ts';
import { createOrm as createPages } from './pages-orm.ts';
import { createSQL as pagesSQL } from './pages-sql.ts';
import { noticeWorkQueue } from './notices-queues.ts';
import type { ChannelAdapter, Providers } from '../../../../dist/providers/index.js';

type Row = Record<string, unknown>;

/** The SQLite D1 runs on, as a Durable Object holds it: each statement alone, and its changes. */
export class Database extends DurableObject {
  query(sql: string, values: SqlValue[]): { rows: Row[]; changes: number } {
    const rows = this.ctx.storage.sql.exec(sql, ...(values as never[])).toArray() as Row[];
    const changes = Number((this.ctx.storage.sql.exec('SELECT changes() AS n').one() as { n: number }).n);
    return { rows, changes: /^\s*(INSERT|UPDATE|DELETE)\b/iu.test(sql) ? changes : 0 };
  }

  script(sql: string): number {
    return this.ctx.storage.sql.exec(sql).rowsWritten;
  }

  /** A batch, as D1 runs one: every statement in one transaction, rolled back whole when one throws. */
  batch(statements: { sql: string; values: SqlValue[] }[]): { rows: Row[]; changes: number }[] {
    return this.ctx.storage.transactionSync(() => statements.map(({ sql, values }) => this.query(sql, values)));
  }
}

/** A value as D1 binds it: a boolean as 1 or 0, bytes as an ArrayBuffer. */
function d1Value(value: SqlValue): SqlValue {
  if (typeof value === 'boolean') return value ? 1 : 0;
  if (value instanceof Uint8Array) return value.slice().buffer;
  return value;
}

/** A statement of the stand-in, which its batch reads the text and values of. */
type StandInStatement = SqlPreparedStatement & { readonly sql: string; readonly values: SqlValue[] };

/** A result as D1 answers it. */
function resultOf<T>({ rows, changes }: { rows: Row[]; changes: number }): SqlResult<T> {
  return { results: rows as T[], success: true, meta: { duration: 0, changes, last_row_id: 0, changed_db: changes > 0 } };
}

/** D1's interface over the object. */
function d1Over(object: DurableObjectStub<Database>): SqlDatabase {
  const statement = (sql: string, values: SqlValue[] = []): StandInStatement => {
    const all = async <T>(): Promise<SqlResult<T>> => resultOf<T>(await object.query(sql, values));
    return {
      sql,
      values,
      bind: (...bound: SqlValue[]) => statement(sql, bound.map(d1Value)),
      all,
      run: all,
      first: (async (column?: string) => {
        const row = (await all<Row>()).results[0];
        if (row === undefined) return null;
        return column === undefined ? row : row[column];
      }) as SqlPreparedStatement['first'],
      raw: (async () => (await all<Row>()).results.map(row => Object.values(row))) as SqlPreparedStatement['raw'],
    };
  };
  return {
    prepare: sql => statement(sql),
    batch: async <T>(statements: readonly SqlPreparedStatement[]) =>
      (await object.batch(statements.map(s => ({ sql: (s as StandInStatement).sql, values: (s as StandInStatement).values })))).map(result => resultOf<T>(result)),
    exec: async sql => ({ count: await object.script(sql), duration: 0 }),
  };
}

const DAY = 86_400_000;

/** A wall date-time at 09:00 of the first weekday at least some days from now. */
function weekday(daysFromNow: number): string {
  let at = new Date(Date.now() + daysFromNow * DAY);
  while (at.getUTCDay() === 0 || at.getUTCDay() === 6) at = new Date(at.getTime() + DAY);
  return `${at.toISOString().slice(0, 10)}T09:00`;
}

/** An r2_bucket binding over a map, as R2 holds objects. */
function memoryR2(): R2BucketBinding {
  const objects = new Map<string, Uint8Array>();
  const meta = (key: string): R2ObjectLike => ({ key, size: objects.get(key)!.length, uploaded: new Date() });
  return {
    async put(key: string, value: R2PutValue) {
      objects.set(key, typeof value === 'string' ? new TextEncoder().encode(value) : new Uint8Array(value instanceof ArrayBuffer ? value : (value as ArrayBufferView).buffer));
      return meta(key);
    },
    async get(key: string) {
      return objects.has(key) ? { ...meta(key), body: new Response(objects.get(key)!).body! } : null;
    },
    async head(key: string) {
      return objects.has(key) ? meta(key) : null;
    },
    async delete(keys: string | string[]) {
      for (const key of [keys].flat()) objects.delete(key);
    },
    async list() {
      return { objects: [...objects.keys()].sort().map(meta), truncated: false };
    },
  };
}

function check(condition: unknown, what: string): void {
  if (!condition) throw new Error(`d1-orm: ${what}`);
}

async function refuses(work: Promise<unknown>, what: string, test: (error: unknown) => boolean): Promise<void> {
  try {
    await work;
  } catch (error) {
    check(test(error), `${what}: ${String(error)}`);
    return;
  }
  throw new Error(`d1-orm: ${what}: it was not refused`);
}

async function sha256Hex(bytes: Uint8Array): Promise<string> {
  return Array.from(new Uint8Array(await crypto.subtle.digest('SHA-256', bytes)), b => b.toString(16).padStart(2, '0')).join('');
}

// The users, in the base62 wire form a principal's subject holds.
const ALICE = 'TKbHsHDO6x9RCjbs5c2u4';
const BOB = '1JwchoUsfFfo9IGmolouwH';
const CAROL = '3cKSm7Pv2EM8Wl4z4XvMh1';

export default {
  async test(_controller: unknown, env: { DATABASE: DurableObjectNamespace<Database> }) {
    // The behaviors' core, as a deploy's Worker loads its module.
    const rules = initSync(rulesWasm);
    const database = (name: string) => d1Over(env.DATABASE.get(env.DATABASE.idFromName(name)));
    await records(database('records'), rules);
    await filings(database('filings'), rules);
    await search(database('search'), rules);
    await documents(database('pages'), rules);
    await notices(database('notices'), rules);
    await searchTextTrigram(database('search-text-trigram'));
    await rowsAlong(database('rows-along'));
    await subRowPages(database('sub-row-pages'));
  },
};

/**
 * A page of a sub-table on D1 (#1360): the latest entries of a row's log,
 * without their text, read under a lock and so checked again in the batch.
 * A write of an entry past the page leaves the command as it ran, and a new
 * entry, which the page would hold, runs it again.
 */
async function subRowPages(db: SqlDatabase): Promise<void> {
  await db.exec(`CREATE TABLE memo (id TEXT NOT NULL PRIMARY KEY, _version INTEGER DEFAULT 1 NOT NULL);
CREATE TABLE memo_log_entries (memo_id TEXT NOT NULL REFERENCES memo (id) ON DELETE CASCADE, seq TEXT NOT NULL, text TEXT, done INTEGER, UNIQUE (memo_id, seq));
INSERT INTO memo (id) VALUES ('m1');
WITH RECURSIVE n (i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 300)
INSERT INTO memo_log_entries (memo_id, seq, text, done) SELECT 'm1', printf('%04d', i), 'entry ' || i, i % 2 FROM n;`);
  const latest: CoreReadRequest = { kind: 'subRows', type: 'Memo', key: 'm1', useId: 'Log', table: 'entries', where: { done: { eq: true } }, after: '0298', descending: true, limit: 2, without: ['text'] };
  const core: RulesCore = {
    declarations: () => [{ name: 'Log', operations: [{ beside: true }] }],
    run(_spec, _command, answers = {}) {
      if ((answers.locks ?? []).length === 0) return { lock: ['Memo/m1'] };
      const read = answers.reads?.[0];
      if (read === undefined) return { read: [latest] };
      return { done: { changed: { rows: [], subRows: [], events: [], deadlines: [], result: read.answer } } };
    },
  };
  const look = (between: string) => {
    let batches = 0;
    const racing: SqlDatabase = {
      ...db,
      prepare: sql => db.prepare(sql),
      batch: async statements => {
        if (batches++ === 0) await db.exec(between);
        return db.batch(statements);
      },
    };
    const host: RulesHost = {
      core,
      layout: {
        types: {
          Memo: {
            type: 'Memo',
            table: 'memo',
            key: { field: 'id', column: 'id', type: 'string' },
            version: '_version',
            own: [],
            uses: [
              {
                id: 'Log',
                behavior: 'Log',
                fields: [],
                operations: [{ name: 'look', writes: true }],
                tables: [
                  {
                    name: 'entries',
                    table: 'memo_log_entries',
                    row: 'memo_id',
                    key: { name: 'seq', field: 'seq', column: 'seq', type: 'string' },
                    fields: [
                      { name: 'text', field: 'text', column: 'text', type: 'string' },
                      { name: 'done', field: 'done', column: 'done', type: 'boolean' },
                    ],
                  },
                ],
              },
            ],
            spec: { name: 'Memo', uses: [] },
          },
        },
      },
      store: sqliteRulesStore(racing),
    };
    return execute(host, 'Memo', { caller: { subject: ALICE, permissions: [] }, now: 1000, action: { kind: 'operation', key: 'm1', useId: 'Log', operation: 'look', params: {} } });
  };
  const keys = (result: unknown) => JSON.stringify(result);
  const entry = (key: string) => ({ key, values: { done: true } });
  const past = await look("UPDATE memo_log_entries SET done = 0 WHERE seq IN ('0001', '0293', '0299')");
  check(past.attempts === 1 && keys(past.result) === keys({ subRows: [entry('0297'), entry('0295')] }), `a page of a sub-table is not moved by a row past it: ${past.attempts} ${keys(past.result)}`);
  const within = await look("UPDATE memo_log_entries SET done = 1 WHERE seq = '0296'");
  check(within.attempts === 2 && keys(within.result) === keys({ subRows: [entry('0297'), entry('0296')] }), `a row that comes into a page runs the command again: ${within.attempts} ${keys(within.result)}`);
}

/**
 * A row and the thousand below it on D1 (#1360): the walk is one recursive
 * query, and the delete, the restore and the purge that ends them are each
 * one batch, whose statements bind no more than D1's 100 values. The core is
 * one written here, which takes every row below along.
 */
async function rowsAlong(db: SqlDatabase): Promise<void> {
  await db.exec(`CREATE TABLE page (id TEXT NOT NULL PRIMARY KEY, parent_id TEXT REFERENCES page (id) ON DELETE CASCADE, deleted_at TEXT, deleted_by TEXT, _version INTEGER DEFAULT 1 NOT NULL);
CREATE INDEX idx_page_parent ON page (parent_id);
CREATE TABLE page_deadline_queue (id TEXT DEFAULT (lower(hex(randomblob(16)))) NOT NULL PRIMARY KEY, row_key TEXT NOT NULL, use_id TEXT NOT NULL, name TEXT NOT NULL, at INTEGER NOT NULL, payload TEXT, state TEXT DEFAULT 'ready' NOT NULL, attempts INTEGER DEFAULT 0 NOT NULL, due_at TEXT, claim_expires_at TEXT, claim_token TEXT, last_error TEXT);
INSERT INTO page (id) VALUES ('root');
WITH RECURSIVE n (i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 1000)
INSERT INTO page (id, parent_id) SELECT 'p' || i, CASE WHEN i <= 10 THEN 'root' ELSE 'p' || (i / 10) END FROM n ORDER BY i;`);
  const type = 'Page';
  const PURGE = { useId: 'Nest', name: 'purge' };
  const core: RulesCore = {
    declarations: () => [{ name: 'Nest', purges: ['purge'] }],
    run(_spec, command, answers = {}) {
      const action = command.action;
      if (action.kind !== 'delete' && action.kind !== 'restore' && action.kind !== 'deadline') throw new Error(`nest runs no ${action.kind}`);
      const { key } = action;
      // Read under a lock, so the batch walks again before it writes.
      const held = answers.locks?.length ?? 0;
      if (held === 0) return { lock: [`Nest/${key}`] };
      const deleted = action.kind === 'delete' ? {} : { deleted: true };
      const requests: CoreReadRequest[] = [{ kind: 'row', type, key, ...deleted }, { kind: 'below', type, field: 'parentId', key, depth: 64, limit: 5001, ...deleted }];
      const found = requests.map(request => (answers.reads ?? []).find(read => read.held === held && JSON.stringify(read.request) === JSON.stringify(request))?.answer);
      const [own, below] = found;
      if (own === undefined || below === undefined) return { read: requests };
      const row = 'row' in own ? own.row : null;
      if (row === null) return { done: { refused: { code: 'not_found', status: 404, class: 'EngineError', message: `${type} ${key} does not exist` } } };
      const rows = [{ key, row }, ...('linked' in below ? below.linked.rows : [])];
      const fenced = (each: (typeof rows)[number]) => ({ type, key: each.key, expectedVersion: each.row.version });
      const ref = { row: { type, key }, ...PURGE };
      const writes: CoreRowWrite[] =
        action.kind === 'restore'
          ? rows.map(each => ({ kind: 'restore', ...fenced(each), own: {}, owned: {} }))
          : [...rows].reverse().map(each => ({ kind: action.kind === 'delete' ? 'delete' : 'purge', ...fenced(each) }));
      const deadlines = action.kind === 'delete' ? [{ kind: 'arm' as const, ...ref, at: command.now, payload: null }] : action.kind === 'restore' ? [{ kind: 'clear' as const, ...ref }] : [];
      return { done: { changed: { rows: writes, subRows: [], events: [], deadlines, result: null } } };
    },
  };
  let batches = 0;
  let largest = 0;
  const counted: SqlDatabase = {
    ...db,
    prepare: sql => db.prepare(sql),
    batch: statements => {
      batches++;
      for (const each of statements) largest = Math.max(largest, (each as StandInStatement).values.length);
      return db.batch(statements);
    },
  };
  const host: RulesHost = {
    core,
    layout: {
      types: {
        Page: {
          type,
          table: 'page',
          key: { field: 'id', column: 'id', type: 'string' },
          version: '_version',
          live: { column: 'deleted_at' },
          own: [{ field: 'parentId', column: 'parent_id', type: 'string' }],
          uses: [{ id: 'Nest', behavior: 'Nest', fields: [], operations: [] }],
          deadlines: { queue: 'PageDeadline', table: 'page_deadline_queue', rowKey: 'row_key', use: 'use_id', name: 'name', at: 'at', payload: 'payload' },
          spec: { name: type, uses: [{ behavior: 'Nest', anchor: 'type' }] },
        },
      },
    },
    store: sqliteRulesStore(counted),
  };
  const caller: CoreCaller = { subject: ALICE, permissions: [] };
  const count = async (where: string) => Number((await db.prepare(`SELECT COUNT(*) AS n FROM page WHERE ${where}`).first<{ n: number }>())!.n);
  const softDelete = () => ({ deleted_at: new Date().toISOString(), deleted_by: ALICE });

  await runDelete(host, type, 'root', caller, { softDelete: softDelete() });
  check((await count('deleted_at IS NOT NULL AND deleted_by IS NOT NULL')) === 1001 && batches === 1, `a delete takes a thousand rows in one batch: ${batches}`);
  await runRestore(host, type, 'root', caller, { restoreClears: ['deleted_by'] });
  check((await count('deleted_at IS NULL AND deleted_by IS NULL AND _version = 3')) === 1001 && batches === 2, `a restore brings them back in one batch: ${batches}`);
  await runDelete(host, type, 'root', caller, { softDelete: softDelete() });
  const { at } = (await db.prepare('SELECT at FROM page_deadline_queue').first<{ at: number }>())!;
  const ran = await runDeadline(host, type, { key: 'root', ...PURGE, at, payload: null }, caller);
  check(ran.ran && (await count('1 = 1')) === 0 && batches === 4, `a purge deletes them for good in one batch: ${batches}`);
  check((await db.prepare('SELECT 1 FROM page_deadline_queue').all()).results.length === 0, "a purge spends its row's message");
  check(largest <= 100, `a statement binds no more than D1 takes: ${largest}`);
}

/**
 * fixture-notifications-db's notifier on D1 (D153, D189): an event raised
 * in a transaction is a message of the dispatch queue, which the notifier's
 * worker queue claims over the D1 binding; the route reaches the ticket's
 * owner by SMS and skips a watcher who cannot read it; the escalation waits
 * as a delayed message; a reply acknowledges as its sender, and the
 * escalation then sends nothing; a claim released is due again.
 */
async function notices(db: SqlDatabase, rules: ReturnType<typeof initSync>): Promise<void> {
  await db.exec(noticesSQL);
  const orm = createNotices(db, { rules });
  const system = orm.asSystem();
  const sent: { to: string; body: string }[] = [];
  const sms: ChannelAdapter = {
    kind: 'sms',
    async send(message) {
      sent.push({ to: message.to, body: message.body });
      return { state: 'sent', providerMessageId: `sms-${sent.length}` };
    },
    async health() {
      return { ok: true };
    },
  };
  const providers = {
    configured: () => [{ slot: 'SMS', iface: 'channel' }],
    channel: async () => sms,
  } as unknown as Providers;
  const notifier = createNotifier({ orm, dispatch: noticeWorkQueue, providers });
  const queue = notifier.workerQueue(db);
  const drain = async (): Promise<number> => {
    let n = 0;
    for (let round = 0; round < 20; round++) {
      const claims = await queue.claim(10, 30);
      if (claims.length === 0) return n;
      for (const claim of claims) {
        await claim.handle(new AbortController().signal);
        await queue.complete(claim.id, claim.token);
        n++;
      }
    }
    throw new Error('d1-orm: the dispatch queue did not drain');
  };
  const PHONE = '+15550100001';
  await system.channelIdentity.createOne({ kind: 'phone', address: PHONE, principal: ALICE, trust: 'verified', verifiedAt: new Date() } as never);
  await system.channelIdentity.createOne({ kind: 'phone', address: '+15550100002', principal: BOB, trust: 'verified', verifiedAt: new Date() } as never);
  // Everyone's preference is the schema's seed row (#625), which noticesSQL
  // wrote: SMS, then email. Only SMS is configured here, so the test keeps
  // everyone to SMS by updating that row rather than adding a second one.
  check((await system.noticePreference.updateMany({ principal: { isNull: true } } as never, { channels: ['sms'] } as never)) === 1, 'the seeded default preference is there');
  await system.noticeRoute.createOne({ name: 'Overdue', eventKind: 'ticket.overdue', recipients: [{ path: 'owner' }, { path: 'watchers' }], escalation: [{ afterSeconds: 600, channels: ['sms'] }] } as never);
  const ticket = (await system.ticket.createOne({ title: 'Boiler pressure low', status: 'open', owner: ALICE, watchers: [BOB], audience: 'private' } as never)).id as string;

  await orm.transaction(tx => notifier.raise(tx, { table: 'Ticket', key: ticket, kind: 'ticket.overdue' }));
  check((await drain()) === 2, 'the event is routed and its delivery sent');
  check(sent.length === 1 && sent[0]!.to === PHONE && sent[0]!.body.includes('Boiler pressure low'), `the owner hears of it by SMS, and the watcher who cannot read it does not: ${JSON.stringify(sent)}`);
  check((await notifier.inbox({ kind: 'user', id: BOB })).length === 0, 'the watcher gets no notice');
  const waiting = await system.query<{ step: string; later: number }>("SELECT step, due_at > strftime('%Y-%m-%dT%H:%M:%fZ', 'now', '+500 seconds') AS later FROM notice_work_queue WHERE state = 'ready'");
  check(waiting.rows.length === 1 && waiting.rows[0]!.step === 'escalate' && Number(waiting.rows[0]!.later) === 1, `the escalation waits ten minutes: ${JSON.stringify(waiting.rows)}`);

  // A reply acknowledges as its sender, and the escalation sends nothing.
  const acked = await notifier.reply({ channel: 'sms', from: PHONE, body: 'ack' });
  check(acked.outcome === 'done', `a reply of ack acknowledges: ${JSON.stringify(acked)}`);
  check((await notifier.inbox({ kind: 'user', id: ALICE }))[0]!.state === 'acknowledged', 'the notice is acknowledged');
  await system.exec("UPDATE notice_work_queue SET due_at = strftime('%Y-%m-%dT%H:%M:%fZ', 'now') WHERE step = 'escalate'");
  const [claim] = await queue.claim(1, 30);
  check(claim !== undefined, 'the escalation falls due');
  await queue.release(claim!.id, claim!.token);
  check((await drain()) === 1 && sent.length === 2 && sent[1]!.body.includes('UNDO'), `a released claim is due again, and the escalation of an acknowledged notice sends nothing: ${JSON.stringify(sent)}`);
}

/** fixture-references-db's references, files and a conversation on D1 (D182, D186). */
async function records(db: SqlDatabase, rules: ReturnType<typeof initSync>): Promise<void> {
  {
    await db.exec(createSQL);
    const orm = createOrm(db, { user: ALICE, rules });
    const system = orm.asSystem();
    const note = async (title: string, owner: string, audience: string, audienceNamed?: string[]) =>
      (await system.note.createOne({ title, owner, audience, ...(audienceNamed ? { audienceNamed } : {}), createdAt: new Date() } as never)).id as string;

    // The audience, resolved by its triggers and kept to by each read.
    const hidden = await note("Bob's private note", BOB, 'private');
    const shared = await note('Shared with Carol', BOB, 'named', [CAROL]);
    const open = await note("Alice's open note", ALICE, 'everyone');
    const asBob = createOrm(db, { user: BOB, rules });
    const asCarol = createOrm(db, { user: CAROL, rules });
    check((await asBob.note.getOne(hidden as never)).title === "Bob's private note", 'the owner reads a private note');
    await refuses(asCarol.note.getOne(hidden as never), 'another reads a private note', error => error instanceof NotFoundError);
    check((await asCarol.note.getOne(shared as never)).title === 'Shared with Carol', 'a named reader reads a named note');
    const carolSees = await asCarol.note.findMany({}, {});
    check(carolSees.total === 2 && carolSees.rows.every(row => row.id !== hidden), `another lists only the notes she may see: ${JSON.stringify(carolSees.rows.map(row => row.title))}`);
    const effective = await system.query<{ effective_audience: string }>('SELECT effective_audience FROM note WHERE id = ?1', [uuidToDb(shared)]);
    check(JSON.parse(effective.rows[0]!.effective_audience).length === 2, 'a named note resolves to its owner and whom it names');

    // References, held to what each reader may read.
    await system.references.add({ from: { table: 'Note', key: open }, to: { table: 'Note', key: hidden }, role: 'see also' });
    const quiet = await note("Alice's private note", ALICE, 'private');
    await system.references.add({ from: { table: 'Note', key: quiet }, to: { table: 'Note', key: hidden } });
    const seenByBob = await asBob.references.referencedBy({ table: 'Note', key: hidden });
    check(JSON.stringify(seenByBob) === JSON.stringify({ items: [{ table: 'Note', key: open, via: 'reference', role: 'see also' }], hidden: 1 }), `the owner hears of the rows he cannot see: ${JSON.stringify(seenByBob)}`);
    await refuses(asCarol.references.referencedBy({ table: 'Note', key: hidden }), "another reads a private note's backlinks", error => error instanceof NotFoundError);
    check((await asCarol.references.of({ table: 'Note', key: open })).length === 0, 'a reference to a note another cannot read is left out');

    // A target's delete clears the references to it, and tells the holder.
    const target = await note('Short-lived', ALICE, 'everyone');
    await orm.references.add({ from: { table: 'Note', key: open }, to: { table: 'Note', key: target }, role: 'blocks' });
    await orm.note.deleteOne(target as never);
    check((await orm.references.of({ table: 'Note', key: open })).every(r => r.to.key !== target), "a deleted note's references are cleared");
    const cleared = await system.query<{ holder_key: string; role: string }>('SELECT holder_key, role FROM reference_cleared_queue WHERE target_key = ?1', [uuidToDb(target)]);
    check(cleared.rows.length === 1 && cleared.rows[0]!.holder_key === uuidToDb(open) && cleared.rows[0]!.role === 'blocks', `a cleared message names the holder: ${JSON.stringify(cleared.rows)}`);

    // A file: begun, uploaded, completed and read.
    const r2 = memoryR2();
    const bucket = openR2Bucket(r2, { name: 'records-files', binding: 'RECORDS_FILES', r2: { account: '0123456789abcdef0123456789abcdef', accessKeyId: '8f2b4d6e0a1c3e5f7b9d1f3a5c7e9b0d', token: 'r2-token-value' } });
    const bytes = new TextEncoder().encode('The plan, in brief.');
    const { attachment, upload } = await orm.attachments.begin({ to: { table: 'Note', key: open }, name: 'plan.txt', mediaType: 'text/plain', size: bytes.length, sha256: await sha256Hex(bytes) }, { bucket });
    check(attachment.state === 'pending' && attachment.expiresAt instanceof Date && upload.method === 'PUT', 'an upload begins');
    await r2.put(attachment.objectKey, bytes);
    const file = await orm.attachments.complete({ table: 'Note', id: attachment.id }, { bucket });
    check(file.state === 'ready' && file.extraction === 'pending' && file.uploadedAt instanceof Date, 'a complete upload makes the file ready');
    check((await orm.attachments.list({ table: 'Note', key: open })).map(f => f.id).join() === file.id, "the note lists its file");
    check((await orm.attachments.get({ table: 'Note', id: file.id })).name === 'plan.txt', 'a file is read by its id');
    check((await orm.attachments.download({ table: 'Note', id: file.id }, { bucket })).attachment.preview === 'pending', "a file's first view asks its preview");
    check((await orm.attachments.pending('extraction')).some(p => p.objectKey === file.objectKey), "the file's text is pending");
    check((await orm.attachments.processed({ objectKey: file.objectKey, extraction: { state: 'done', text: 'The plan, in brief.' } })) === 1, "a processor's text lands on the file");
    await orm.attachments.detach({ table: 'Note', id: file.id });
    const released = await system.query<{ reason: string }>('SELECT reason FROM attachment_released_queue WHERE object_key = ?1 ORDER BY created_at, rowid', [file.objectKey]);
    check(released.rows.map(r => r.reason).join() === 'expired,detached', `a detached file's object is released: ${JSON.stringify(released.rows)}`);
    check((await orm.attachments.release({ objectKey: file.objectKey }, { bucket })).deleted, 'the object goes once no file names it');

    // A ticket composes Comments: its create and its thread's post run
    // through the core, each change set one batch (D186).
    const ticket = (await orm.ticket.createOne({ title: 'Written on D1' } as never)).id as string;
    check((await orm.ticket.getOne(ticket as never)).title === 'Written on D1', "a behaviors' table is written through the core");
    const renamed = (await orm.ticket.updateOne(ticket as never, { title: 'Renamed on D1' } as never)) as { title: string };
    check(renamed.title === 'Renamed on D1' && (await orm.ticket.getOne(ticket as never)).title === 'Renamed on D1', "a behaviors' table's row is updated through the core");
    await orm.withBehaviorCaller({ subject: ALICE, permissions: [] }).ticket.comments.post(ticket as never, { body: 'Posted on D1.' } as never);
    const posted = await system.query<{ body: string; state: string }>('SELECT body, state FROM ticket_comments_messages WHERE ticket_id = ?1', [uuidToDb(ticket)]);
    check(posted.rows.length === 1 && posted.rows[0]!.body === 'Posted on D1.' && posted.rows[0]!.state === 'posted', `a post lands as one message: ${JSON.stringify(posted.rows)}`);
    const raw = crypto.randomUUID();
    await orm.exec('INSERT INTO ticket (id, title) VALUES (?1, ?2)', [raw, 'Written by hand']);
    check((await orm.ticket.getOne(uuidFromDb(raw) as never)).title === 'Written by hand', "a raw write of a behaviors' table is read");
  }
}

/** weekday on a day every month has: a monthly rule from the 29th, 30th or 31st has no occurrence in a shorter month. */
function everyMonthDay(daysFromNow: number): string {
  let start = weekday(daysFromNow);
  while (start.slice(8, 10) > '28') start = weekday(++daysFromNow);
  return start;
}

/** fixture-recurrence-db's Recurrence and calendar on D1 (D152, D186). */
async function filings(db: SqlDatabase, rules: ReturnType<typeof initSync>): Promise<void> {
  await db.exec(filingsSQL);
  const orm = createFilings(db, { rules });
  const system = orm.asSystem();
  const manager: CoreCaller = { subject: ALICE, permissions: ['filings.manage', 'filings.work'] };
  const start = everyMonthDay(40);
  // The first due day is a holiday of the east calendar: it moves.
  await orm.holiday.createOne({ calendar: 'east', date: start.slice(0, 10), name: 'Closed' } as never);
  const filing = (await orm.filing.createOne({ title: 'Quarterly return', holidayCalendar: 'east' } as never)).id as string;
  const set = (await orm.filing.recurrence.setRecurrence(filing as never, { anchor: 'calendar', rule: 'FREQ=MONTHLY', start } as never, { caller: manager })) as { recurrence: { revision: number } };
  check(set.recurrence.revision === 1, `setRecurrence sets the first revision: ${JSON.stringify(set)}`);
  const occurrences = async () =>
    (await system.query<Row>('SELECT key, state, shifted, reminded_at FROM filing_recurrence_occurrences WHERE filing_id = ?1 ORDER BY due_at, key', [uuidToDb(filing)])).rows;
  const planned = await occurrences();
  check(planned.length >= 12 && planned[0]!.key === start && planned[0]!.shifted === 'holiday', `the plan's occurrences land in its batch, moved off the holiday: ${JSON.stringify(planned.slice(0, 2))}`);
  check(planned.every(row => row.state === 'upcoming'), 'every occurrence is upcoming');
  const armed = (await system.query<Row>("SELECT id, row_key, use_id, name, at, payload FROM filing_deadline_queue WHERE row_key = ?1 AND state = 'ready'", [uuidToDb(filing)])).rows;
  const remind = armed.find(row => row.name === 'remind');
  check(remind !== undefined && armed.some(row => row.name === 'open'), `the open and remind deadlines are armed in the same batch: ${JSON.stringify(armed.map(row => row.name))}`);

  // A worker's claim of the remind deadline, as its queue claims one.
  const token = crypto.randomUUID();
  await system.exec("UPDATE filing_deadline_queue SET state = 'claimed', claim_token = ?2, attempts = attempts + 1 WHERE id = ?1", [remind!.id, token]);
  const due = { rowKey: remind!.row_key, useId: String(remind!.use_id), name: 'remind', at: Number(remind!.at), payload: typeof remind!.payload === 'string' ? JSON.parse(remind!.payload) : null };
  // A claim another token holds spends nothing, and its batch writes nothing.
  const lost = await orm.filing.runDeadline(due, { claim: { id: String(remind!.id), token: crypto.randomUUID() }, caller: manager });
  check(!lost.ran && lost.why === 'claim lost', `a lost claim runs nothing: ${JSON.stringify(lost)}`);
  check((await occurrences())[0]!.reminded_at === null, 'a lost claim writes no reminder');
  const fired = await orm.filing.runDeadline(due, { claim: { id: String(remind!.id), token }, caller: manager });
  check(fired.ran, `the claimed deadline runs: ${JSON.stringify(fired)}`);
  const reminded = (await occurrences())[0]!;
  check(reminded.reminded_at !== null && reminded.state === 'open', `its batch records the reminder and opens the occurrence: ${JSON.stringify(reminded)}`);
  const spent = await system.query<Row>('SELECT id FROM filing_deadline_queue WHERE id = ?1', [remind!.id]);
  check(spent.rows.length === 0, 'the same batch spends the claim');
  const events = await system.query<{ kind: string }>('SELECT kind FROM filing_event_queue WHERE row_key = ?1 ORDER BY created_at, id', [uuidToDb(filing)]);
  check(events.rows.map(row => row.kind).sort().join() === 'opened,reminded', `the fire emits the opening and the reminder: ${JSON.stringify(events.rows)}`);

  // The calendar, as the manager reads it: the filing's occurrences and a
  // contract's end date, in start order.
  const ends = weekday(20).slice(0, 10);
  const contract = (await orm.contract.createOne({ title: 'Lease', endsOn: ends } as never)).id as string;
  const read = await readCalendar(orm, { subject: ALICE, permissions: ['filings.manage', 'filings.work'] }, { from: new Date(), to: new Date(Date.now() + 50 * DAY) });
  check(read.entries.some(entry => entry.source === 'contract' && entry.key === contract && entry.start === ends && entry.allDay === true), `the calendar shows the contract's end: ${JSON.stringify(read.entries)}`);
  const deadline = read.entries.find(entry => entry.source === 'filing' && entry.key === filing);
  check(deadline?.occurrence?.key === start && deadline.kind === 'deadline' && deadline.title === 'Quarterly return', `the calendar shows the filing's occurrence: ${JSON.stringify(deadline)}`);
  const starts = read.entries.map(entry => entry.start);
  check(JSON.stringify([...starts].sort()) === JSON.stringify(starts), 'the calendar is in start order');
}

/** fixture-rich-derive-db's links and words of a document on D1 (#1348). */
async function documents(db: SqlDatabase, rules: ReturnType<typeof initSync>): Promise<void> {
  await db.exec(pagesSQL);
  const orm = createPages(db, { user: ALICE, rules });
  const doc = (...nodes: object[]) => ({ type: 'doc', content: [{ type: 'paragraph', content: nodes }] });
  const text = (words: string) => ({ type: 'text', text: words });
  const linkTo = (key: string) => ({ ...text('the plan'), marks: [{ type: 'rowLink', attrs: { table: 'Page', key } }] });
  const page = async (title: string, body: unknown) => (await orm.page.createOne({ title, owner: ALICE, body } as never)).id as string;
  const plan = await page('Plan', null);
  const backlinks = async () => (await orm.references.referencedBy({ table: 'Page', key: plan })).items.map(item => `${item.table}:${item.key}:${item.role}`).join();
  const notes = await page('Notes', doc(text('Walnut, see '), linkTo(plan)));
  const held = `Page:${notes}:${DOCUMENT_ROLE}`;
  check((await backlinks()) === held, `the page a document links to lists it: ${await backlinks()}`);
  await orm.page.updateOne(notes, { body: doc(text('Walnut and '), linkTo(uuidToDb(plan) as string)) } as never);
  check((await backlinks()) === held, 'another text with the same link, its key hyphenated, keeps the backlink');
  const found = async (q: string) => (await searchTables(orm, { subject: ALICE, permissions: [] }, { q })).items.map(hit => hit.key).join();
  const drain = async () => {
    const { rows } = await orm.asSystem().query<{ source_table: string; source_key: string }>('DELETE FROM search_indexing_queue RETURNING source_table, source_key');
    for (const row of rows) await indexSearch(orm, { sourceTable: row.source_table, sourceKey: row.source_key });
  };
  await drain();
  check((await found('walnut')) === notes, "a document's word is found");
  check((await found('paragraph')) === '' && (await found('attrs')) === '', "a document's JSON is not");
  await orm.page.updateOne(notes, { body: doc(text('Juniper')) } as never);
  check((await backlinks()) === '', 'the backlink leaves with the link');
  await drain();
  check((await found('walnut')) === '' && (await found('juniper')) === notes, 'a write of the document alone is indexed');

  const board = (await orm.board.createOne({ title: 'Board', body: doc(text('Hello.')) } as never)).id as string;
  const edit = async (edits: object[]) => orm.withBehaviorCaller({ subject: ALICE, permissions: [] }).board.collaborative.editDocument(board, { field: 'body', edits } as never);
  await edit([{ insert: doc(linkTo(plan)), at: 'end' }]);
  check((await backlinks()) === `Board:${board}:${DOCUMENT_ROLE}`, `a commit of a draft keeps the document's references: ${await backlinks()}`);
  await edit([{ setDocument: doc(text('Bye.')) }]);
  check((await backlinks()) === '', 'and takes them away');
}

/** fixture-search-db's search across tables on D1 (D155, D186). */
async function search(db: SqlDatabase, rules: ReturnType<typeof initSync>): Promise<void> {
  await db.exec(searchSQL);
  const orm = createSearch(db, { user: ALICE, rules });
  const system = orm.asSystem();
  const user = (subject: string) => ({ subject, permissions: [] });
  // What the queue's worker runs: every ready message, indexed.
  const drain = async (): Promise<number> => {
    let n = 0;
    for (;;) {
      const { rows } = await system.query<{ source_table: string; source_key: string }>(
        "DELETE FROM search_indexing_queue WHERE id IN (SELECT id FROM search_indexing_queue WHERE state = 'ready' ORDER BY created_at LIMIT 100) RETURNING source_table, source_key"
      );
      if (rows.length === 0) return n;
      for (const row of rows) await indexSearch(orm, { sourceTable: row.source_table, sourceKey: row.source_key });
      n += rows.length;
    }
  };
  const found = async (subject: string, q: string, extra: object = {}) => (await searchTables(orm, user(subject), { q, limit: 100, ...extra })).items.map(hit => `${hit.table}:${hit.key}`);
  const asAlice = orm.as(user(ALICE));
  const privateFolder = (await asAlice.folder.createOne({ name: 'Walnut private', owner: ALICE, audience: 'private', createdAt: new Date() } as never)).id as string;
  const sharedFolder = (await asAlice.folder.createOne({ name: 'Walnut shared', owner: ALICE, createdAt: new Date() } as never)).id as string;
  const privateDoc = (await asAlice.document.createOne({ folderId: privateFolder, title: 'Walnut plan', text: 'The plan in brief.', createdAt: new Date() } as never)).id as string;
  const sharedDoc = (await asAlice.document.createOne({ folderId: sharedFolder, title: 'Memo', text: 'A walnut desk for the hall.', createdAt: new Date() } as never)).id as string;
  const contract = (await system.contract.createOne({ name: 'Walnut supply', summary: 'Timber for the year.' } as never)).id as string;
  const unit = (await system.unit.createOne({ name: 'Annex', notes: 'Walnut floors.', contractId: contract } as never)).id as string;
  const noteP1 = (await system.note.createOne({ project: 'p1', title: 'Walnut idea', text: 'Oil it twice.' } as never)).id as string;
  const noteP2 = (await system.note.createOne({ project: 'p2', title: 'Pine idea', text: 'A walnut stain on pine.' } as never)).id as string;
  check((await drain()) === 8, 'every write enqueued its row');
  const words = await system.query<{ words: number; rows: number }>('SELECT (SELECT count(*) FROM search_index_fts) AS words, (SELECT count(*) FROM search_index) AS rows');
  check(words.rows[0]!.words === 8 && words.rows[0]!.rows === 8, `workerd's SQLite keeps each index row's words in FTS5: ${JSON.stringify(words.rows)}`);

  const alices = await found(ALICE, 'walnut');
  const bobs = await found(BOB, 'walnut');
  check(alices.includes(`Folder:${privateFolder}`) && alices.includes(`Document:${privateDoc}`), `the owner finds her private rows: ${JSON.stringify(alices)}`);
  check(!bobs.includes(`Folder:${privateFolder}`) && !bobs.includes(`Document:${privateDoc}`) && bobs.includes(`Document:${sharedDoc}`), `another never finds them: ${JSON.stringify(bobs)}`);
  check(alices.length - bobs.length === 2 && new Set(bobs.map(key => key.split(':')[0])).size >= 4, 'the ranking spans the tables each may read');
  const page = await searchTables(orm, user(BOB), { q: 'walnut', limit: 2 });
  check(page.total === bobs.length && page.more && page.items.map(hit => `${hit.table}:${hit.key}`).join() === bobs.slice(0, 2).join(), 'a page keeps the total and the order');
  check(JSON.stringify(await found(BOB, 'walnut stain')) === JSON.stringify([`Note:${noteP2}`]), 'two words: a row holds both');
  check(JSON.stringify(await found(BOB, 'idea', { scope: 'p1' })) === JSON.stringify([`Note:${noteP1}`]), 'scope keeps to its filter');

  // A conversation is found with its row, once the queue drains.
  await orm.withBehaviorCaller({ subject: ALICE, permissions: [] }).unit.comments.post(unit as never, { body: 'The sycamore by the gate needs a trim.' } as never);
  check((await drain()) === 1, "a post enqueues its row");
  const sycamore = (await searchTables(orm, user(BOB), { q: 'sycamore' })).items;
  check(sycamore.length === 1 && sycamore[0]!.key === unit && sycamore[0]!.matched === 'comments', `a row's conversation is found with it: ${JSON.stringify(sycamore)}`);

  // An audience change and a delete hold at once, with no drain.
  await asAlice.folder.updateOne(sharedFolder as never, { audience: 'private' } as never);
  const hidden = await found(BOB, 'walnut');
  check(!hidden.includes(`Folder:${sharedFolder}`) && !hidden.includes(`Document:${sharedDoc}`), `a folder made private hides it and its documents at once: ${JSON.stringify(hidden)}`);
  await system.note.deleteOne(noteP2 as never);
  check(!(await found(BOB, 'walnut')).includes(`Note:${noteP2}`), 'a soft delete takes the index row at once');

  // Encrypted<T> on D1 inside workerd (D85, D182, #611): WebCrypto seals on
  // write, opens on read/update/raw-decode, and reencrypt rotates keys with
  // zero node:crypto imports.
  const key1 = 'AQIDBAUGBwgJCgsMDQ4PEBESExQVFhcYGRobHB0eHyA=';
  const key2 = 'ZWZnaGlqa2xtbm9wcXJzdHV2d3h5ent8fX5/gIGCg4Q=';
  const encOrm = createSearch(db, { user: ALICE, rules, fieldKeys: new SecretValue(key1) }).asSystem();
  const sealedContract = (await encOrm.contract.createOne({ name: 'Sealed timber', summary: 'Encrypted terms.', terms: 'confidential-d1-terms-v1' } as never)) as { id: string; terms: { reveal(): string } | null };
  check(sealedContract.terms?.reveal() === 'confidential-d1-terms-v1', `createOne opens Encrypted<T> on D1: ${String(sealedContract.terms?.reveal())}`);
  const rawEnvelope = (await encOrm.query<{ terms: string }>('SELECT terms FROM contract WHERE id = ?1', [uuidToDb(sealedContract.id)])).rows[0]!.terms;
  const ring1 = WebFieldKeyring.parse(key1);
  check(rawEnvelope.startsWith(`v1:${ring1.currentId}:`) && !rawEnvelope.includes('confidential-d1-terms-v1'), `D1 stores ciphertext envelope: ${rawEnvelope}`);
  const readBack = (await encOrm.contract.getOne(sealedContract.id as never)) as { terms: { reveal(): string } | null };
  check(readBack.terms?.reveal() === 'confidential-d1-terms-v1', 'getOne decrypts Encrypted<T> on D1');
  const updated = (await encOrm.contract.updateOne(sealedContract.id as never, { terms: 'confidential-d1-terms-v2' } as never)) as { terms: { reveal(): string } | null };
  check(updated.terms?.reveal() === 'confidential-d1-terms-v2', 'updateOne reseals and opens Encrypted<T> on D1');
  const decodedQuery = await encOrm.query<{ terms: { reveal(): string } | null }>('SELECT * FROM contract WHERE id = ?1', [uuidToDb(sealedContract.id)], { decode: contractTable });
  check(decodedQuery.rows[0]!.terms?.reveal() === 'confidential-d1-terms-v2', 'query({ decode }) decrypts Encrypted<T> on D1');
  const rotatedOrm = createSearch(db, { user: ALICE, rules, fieldKeys: `${key2},${key1}` }).asSystem();
  const resealed = await rotatedOrm.contract.reencrypt();
  check(resealed === 1, `reencrypt on D1 reseals stale row: ${resealed}`);
  const key2Only = createSearch(db, { user: ALICE, rules, fieldKeys: key2 }).asSystem();
  const afterRotate = (await key2Only.contract.getOne(sealedContract.id as never)) as { terms: { reveal(): string } | null };
  check(afterRotate.terms?.reveal() === 'confidential-d1-terms-v2', 'key2 alone opens resealed Encrypted<T> row on D1');
}

/** @searchField FTS5 trigram index + sync triggers + <3-char fallback on workerd D1 (D62, #642). */
async function searchTextTrigram(db: SqlDatabase): Promise<void> {
  const statements = [
    `CREATE TABLE "product" ("id" TEXT PRIMARY KEY, "title" TEXT NOT NULL, "search_text" TEXT GENERATED ALWAYS AS (COALESCE("title", '')) VIRTUAL)`,
    `CREATE VIRTUAL TABLE "product_search_fts" USING fts5(search_text, content='product', content_rowid='rowid', tokenize='trigram')`,
    `CREATE TRIGGER "product_search_fts_insert" AFTER INSERT ON "product" FOR EACH ROW BEGIN INSERT INTO "product_search_fts" (rowid, search_text) VALUES (NEW.rowid, NEW."search_text"); END`,
    `CREATE TRIGGER "product_search_fts_update" AFTER UPDATE ON "product" FOR EACH ROW WHEN OLD."search_text" IS NOT NEW."search_text" OR OLD.rowid IS NOT NEW.rowid BEGIN INSERT INTO "product_search_fts" ("product_search_fts", rowid, search_text) VALUES ('delete', OLD.rowid, OLD."search_text"); INSERT INTO "product_search_fts" (rowid, search_text) VALUES (NEW.rowid, NEW."search_text"); END`,
    `CREATE TRIGGER "product_search_fts_delete" AFTER DELETE ON "product" FOR EACH ROW BEGIN INSERT INTO "product_search_fts" ("product_search_fts", rowid, search_text) VALUES ('delete', OLD.rowid, OLD."search_text"); END`,
  ];
  for (const sql of statements) await db.prepare(sql).run();
  const orm = sqliteOrm<{
    readonly product: {
      createOne(input: { id: string; title: string }): Promise<{ id: string; title: string }>;
      updateOne(id: string, update: { title: string }): Promise<{ id: string; title: string }>;
      deleteOne(id: string): Promise<void>;
      findMany(filter: { searchText?: string }): Promise<{ rows: { id: string; title: string }[]; total: number }>;
    };
  }>(db, {
    dialect: 'sqlite',
    clauses: {
      eq: '%s = ?%d', ne: '%s IS DISTINCT FROM ?%d', gt: '%s > ?%d', gte: '%s >= ?%d', lt: '%s < ?%d', lte: '%s <= ?%d',
      ilike: "%s LIKE ?%d ESCAPE '\\'", in: '%s IN (%s)', noneOf: '(%s IN (%s)) IS NOT TRUE',
      isNull: '%s IS NULL', isNotNull: '%s IS NOT NULL', search: "%s LIKE ?%d ESCAPE '\\'",
      exists: 'EXISTS (%s)', notExists: 'NOT EXISTS (%s)', set: '%s = ?%d', setNull: '%s = NULL',
      pageKey: 'page_key.%s', placeholder: '?%d', default: '', or: ' OR ', group: '(%s)',
      where: ' WHERE ', and: ' AND ', orderBy: ' ORDER BY ', orderTerm: '%s %s', limit: ' LIMIT %d', offset: ' OFFSET %d',
      setExcluded: '%s = EXCLUDED.%s', excluded: 'EXCLUDED.%s', changed: '(%s) IS DISTINCT FROM (%s)',
      never: 'FALSE', null: 'NULL', notIn: '%s NOT IN (%s)',
    },
    defaultLimit: 100,
    historyActorCTE: '',
    clearHistoryActor: '',
    tables: {
      product: {
        name: 'Product',
        table: 'product',
        key: 'id',
        search: 'product.search_text',
        columns: [
          { name: 'id', column: 'id', field: 'id', qualified: 'product.id', key: true, required: true },
          { name: 'title', column: 'title', field: 'title', qualified: 'product.title', required: true },
        ],
        statements: {
          columns: '"id", "title"',
          qualifiedColumns: '"product"."id", "product"."title"',
          getOne: 'SELECT "id", "title" FROM product WHERE id = ?1',
          getMany: 'SELECT "id", "title" FROM product WHERE id IN (%s)',
          live: '', liveWhere: '', liveCondition: '',
          findOne: 'SELECT %s FROM product%s%s LIMIT 1',
          findMany: 'SELECT %s FROM product%s%s%s',
          count: 'SELECT COUNT(*) FROM product%s',
          page: 'SELECT %s FROM product%s%s LIMIT %d',
          pageAfterKey: 'product.id %s %s',
          pageAfter: '(%s, product.id) %s ((SELECT %s FROM product AS page_key WHERE page_key.id = %s), %s)',
          pageOrder: ' ORDER BY %s %s', pageTiebreak: ', product.id %s',
          pageKeyExists: 'SELECT EXISTS (SELECT 1 FROM product WHERE product.id = ?1)',
          insert: 'INSERT INTO product (%s) VALUES (%s) RETURNING %s',
          insertMany: 'INSERT INTO product (%s) VALUES %s RETURNING %s',
          update: 'UPDATE product SET %s WHERE id = ?%d',
          returning: ' RETURNING "id", "title"',
          updateMany: 'UPDATE product SET %s%s',
          updatedAt: '', updatedBy: '', upsert: '', softDelete: '', softDeleteMany: '',
          delete: 'DELETE FROM product WHERE id = ?1',
          deleteMany: 'DELETE FROM product%s',
        },
      },
    },
  });
  await orm.product.createOne({ id: 'p1', title: 'Red Anvil 50%_off\\ "quote" AND OR' });
  await orm.product.createOne({ id: 'p2', title: 'Blue Hammer go' });
  const ids = async (q: string) => (await orm.product.findMany({ searchText: q })).rows.map(r => r.id).sort().join(',');
  check((await ids('anvil')) === 'p1', 'workerd FTS5 trigram matches >=3-char term');
  check((await ids('go')) === 'p2', 'workerd falls back to LIKE for <3-char term');
  check((await ids('50%_off\\')) === 'p1', 'workerd matches LIKE wildcards literally');
  check((await ids('"quote" AND OR')) === 'p1', 'workerd quotes FTS5 syntax and operators');
  const eqp = await db.prepare('EXPLAIN QUERY PLAN SELECT "product"."id" FROM product WHERE product.rowid IN (SELECT rowid FROM "product_search_fts" WHERE "product_search_fts" MATCH ?1)').bind('"anvil"').all();
  const eqpText = eqp.results.map(r => String((r as { detail?: unknown }).detail ?? '')).join('\n');
  check(eqpText.includes('product_search_fts VIRTUAL TABLE INDEX'), `workerd EXPLAIN QUERY PLAN uses FTS5 trigram index: ${eqpText}`);
  await orm.product.updateOne('p1', { title: 'Copper Wrench' });
  check((await ids('anvil')) === '' && (await ids('wrench')) === 'p1', 'workerd update trigger keeps FTS5 trigram in sync');
  await orm.product.deleteOne('p2');
  check((await ids('hammer')) === '', 'workerd delete trigger removes FTS5 trigram entry');
  await db.prepare(`INSERT INTO "product_search_fts" ("product_search_fts") VALUES ('integrity-check')`).run();
}
