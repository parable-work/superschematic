import { afterAll, beforeAll, beforeEach, describe, expect, test } from 'bun:test';
import {
  RulesRefusal,
  execute,
  queuedMessages,
  readRow,
  readWalk,
  runChange,
  runCreate,
  runDeadline,
  runDelete,
  runOperation,
  runRestore,
  tenantRulesStore,
  type CoreAnswers,
  type CoreCaller,
  type CoreChangeSet,
  type CoreCommand,
  type CoreDeadlineChange,
  type CoreKeyedRow,
  type CoreReadRequest,
  type CoreRow,
  type CoreRowWrite,
  type CoreStep,
  type CoreTypeSpec,
  type RulesCore,
  type RulesHost,
  type RulesLayout,
  type RulesStatement,
  type RulesStore,
} from './rules';
import { setProcessQueueWaker } from './queue-wake';
import { bumpVersion, columnTypes, postgresDatabase, rulesDsn, sqliteDatabase, type TestDatabase } from './rules.testing';

// Soft deletes of more than one row (#1360) over a real database of each
// dialect, bun:sqlite and Postgres: the walks above and below a row, a
// delete that takes the rows below along, their restore, the deadline that
// purges them, and the change a delete is heard as. The core is one this
// test writes, Nest, which asks and writes as Tree does and holds no rule
// of its own: the pages below a page go with it, marked with its key, and
// come back by the mark. Each page keeps notes in a sub-table and its
// deadlines in the table's queue. The Postgres cases are skipped without
// SUPERSCHEMATIC_RULES_TEST_DATABASE_URL.

const layout: RulesLayout = {
  database: 'nest',
  tenantTables: ['page', 'page_nest_notes', 'page_deadline_queue'],
  types: {
    Page: {
      type: 'Page',
      table: 'page',
      key: { field: 'id', column: 'id', type: 'string' },
      version: '_version',
      live: { column: 'deleted_at' },
      own: [
        { field: 'parentId', column: 'parent_id', type: 'string' },
        { field: 'title', column: 'title', type: 'string' },
      ],
      updatedAt: 'updated_at',
      uses: [
        {
          id: 'Nest',
          behavior: 'Nest',
          fields: [{ name: 'deletedWith', field: 'nestDeletedWith', column: 'nest_deleted_with', type: 'string' }],
          operations: [{ name: 'ask', writes: false }],
          tables: [{ name: 'notes', table: 'page_nest_notes', row: 'page_id', key: { name: 'name', field: 'name', column: 'name', type: 'string' }, fields: [{ name: 'body', field: 'body', column: 'body', type: 'string' }] }],
        },
      ],
      deadlines: { queue: 'PageDeadline', table: 'page_deadline_queue', rowKey: 'row_key', use: 'use_id', name: 'name', at: 'at', payload: 'payload' },
      changes: { queue: 'PageChange', table: 'page_change_queue', rowKey: 'row_key', write: 'write', at: 'at', before: 'before', after: 'after' },
      searchQueue: 'PageSearch',
      spec: { name: 'Page', uses: [{ behavior: 'Nest', anchor: 'type' }] },
    },
    Plain: { type: 'Plain', table: 'plain', key: { field: 'id', column: 'id', type: 'string' }, version: '_version', own: [{ field: 'parentId', column: 'parent_id', type: 'string' }], uses: [], spec: { name: 'Plain' } },
  },
};

const DAY = 86_400_000;
const MARK = 'Nest';

const changed = (changes: Partial<CoreChangeSet>): CoreStep => ({ done: { changed: { rows: [], subRows: [], events: [], deadlines: [], result: null, ...changes } } });
const refused = (code: 'not_found' | 'vetoed', message: string): CoreStep => ({ done: { refused: { code, status: code === 'vetoed' ? 422 : 404, class: 'EngineError', message } } });

/** What Nest does where a test means it: how many rows a purge takes at once, and whether a delete reads each row's notes, as a guard of theirs would. */
interface NestOptions {
  readonly maxRows?: number;
  readonly readNotes?: boolean;
}

/** Nest, as a core. */
const nest = ({ maxRows = 5000, readNotes = false }: NestOptions = {}): RulesCore => ({
  declarations: () => [{ name: 'Nest', purges: ['purge'] }],
  run(_spec: CoreTypeSpec, command: CoreCommand, answers: CoreAnswers = {}): CoreStep {
    const action = command.action;
    const reads = answers.reads ?? [];
    const locks = answers.locks ?? [];
    const type = 'Page';
    // An answer to a request, made under every lock held, as the core asks.
    const answered = (request: CoreReadRequest) => reads.find(read => (read.held ?? 0) === locks.length && JSON.stringify(read.request) === JSON.stringify(request))?.answer;
    if (action.kind === 'create') {
      const parentId = (action.own as { parentId?: string }).parentId;
      const row: CoreRowWrite = { kind: 'create', type, key: action.id!, own: action.own, owned: {} };
      if (parentId === undefined) return changed({ rows: [row] });
      if (locks.length === 0) return { lock: [`Nest/${parentId}`] };
      const asked: CoreReadRequest = { kind: 'row', type, key: parentId };
      const parent = answered(asked);
      if (parent === undefined) return { read: [asked] };
      return 'row' in parent && parent.row !== null ? changed({ rows: [row] }) : refused('vetoed', 'the parent is not live');
    }
    if (!('key' in action)) throw new Error(`nest runs no ${action.kind}`);
    const key = action.key;
    if (action.kind === 'operation') {
      const { requests, lock, write } = action.params as { requests: readonly CoreReadRequest[]; lock?: boolean; write?: boolean };
      if (lock === true && locks.length === 0) return { lock: ['Nest/ask'] };
      if (reads.length === 0) return { read: requests };
      const rows: CoreRowWrite[] = write === true ? [{ kind: 'create', type, key: 'asked', own: { title: 'asked' }, owned: {} }] : [];
      return changed({ rows, result: requests.map(request => answered(request)) });
    }
    const deleted = action.kind === 'restore' || action.kind === 'deadline';
    const asked: CoreReadRequest = { kind: 'row', type, key, ...(deleted ? { deleted: true } : {}) };
    if ((action.kind === 'delete' || action.kind === 'restore') && locks.length === 0) return { lock: [`Nest/${key}`] };
    const own = answered(asked);
    if (own === undefined) return { read: [asked] };
    const row: CoreRow | null = 'row' in own ? own.row : null;
    if (action.kind === 'change') return changed(row === null ? { rows: [{ kind: 'gone', type, key, keeps: [{ useId: MARK, name: 'purge' }] }] } : {});
    if (row === null) return action.kind === 'deadline' ? changed({}) : refused('not_found', `${type} ${key} does not exist`);
    const walk: CoreReadRequest = { kind: 'below', type, field: 'parentId', key, depth: 256, limit: 5001, ...(deleted ? { deleted: true } : {}) };
    const page = answered(walk);
    if (page === undefined) return { read: [walk] };
    const below: readonly CoreKeyedRow[] = 'linked' in page ? page.linked.rows : [];
    const ref = (of: string) => ({ row: { type, key: of }, useId: MARK, name: 'purge' });
    switch (action.kind) {
      case 'delete': {
        // Every row below is locked, and what is below read again, until none is new.
        const missing = below.map(each => `Nest/${each.key}`).filter(lock => !locks.includes(lock));
        if (missing.length > 0) return { lock: missing };
        if (readNotes) {
          const notes = below.map((each): CoreReadRequest => ({ kind: 'subRows', type, key: each.key, useId: MARK, table: 'notes' }));
          const owed = notes.filter(request => answered(request) === undefined);
          if (owed.length > 0) return { read: owed };
        }
        return changed({
          rows: [
            ...[...below].reverse().map((each): CoreRowWrite => ({ kind: 'delete', type, key: each.key, expectedVersion: each.row.version, owned: { [MARK]: { deletedWith: key } } })),
            { kind: 'delete', type, key, expectedVersion: row.version },
          ],
          deadlines: [{ kind: 'arm', ...ref(key), at: command.now + 30 * DAY, payload: null }],
        });
      }
      case 'restore': {
        const back = below.filter(each => each.row.owned?.[MARK]?.deletedWith === key);
        const rows = [{ key, row }, ...back];
        return changed({
          rows: rows.map((each, i) => ({ kind: 'restore', type, key: each.key, expectedVersion: each.row.version, own: i === 0 ? (action.patch ?? {}) : {}, owned: i === 0 ? {} : { [MARK]: { deletedWith: null } } })),
          deadlines: rows.map((each): CoreDeadlineChange => ({ kind: 'clear', ...ref(each.key) })),
        });
      }
      case 'deadline': {
        const deepest = [...below].reverse().slice(0, maxRows);
        const stays = below.length > maxRows;
        return changed({
          rows: [...deepest, ...(stays ? [] : [{ key, row }])].map(each => ({ kind: 'purge', type, key: each.key, expectedVersion: each.row.version })),
          deadlines: stays ? [{ kind: 'arm', ...ref(key), at: command.now, payload: null }] : [],
        });
      }
      default:
        throw new Error(`nest runs no ${action.kind}`);
    }
  },
});

const wren: CoreCaller = { subject: 'wren', permissions: [] };
const NOW = 1_800_000_000_000;

const dialects: { name: string; skip: boolean; open: () => Promise<TestDatabase> }[] = [
  { name: 'bun:sqlite', skip: false, open: async () => sqliteDatabase() },
  { name: 'Postgres', skip: rulesDsn === '', open: postgresDatabase },
];

/** The tables, as sqlgen writes them; tenant adds the column a @tenantScoped table holds. */
async function createTables(db: TestDatabase, tenant = false): Promise<void> {
  const t = columnTypes(db.dialect);
  const pg = db.dialect === 'postgres';
  const id = pg ? 'UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY' : "TEXT DEFAULT (lower(hex(randomblob(16)))) NOT NULL PRIMARY KEY";
  const of = tenant ? `tenant_id ${pg ? 'UUID' : 'TEXT'} NOT NULL,` : '';
  await db.exec(`CREATE TABLE page (${of} id ${t.key}, parent_id TEXT REFERENCES page (id) ON DELETE CASCADE, title ${t.text}, nest_deleted_with ${t.text}, deleted_at ${t.timestamp}, deleted_by ${t.text}, updated_at ${t.timestamp}, _version ${t.version})`);
  await db.exec('CREATE INDEX idx_page_parent ON page (parent_id)');
  await db.exec(`CREATE TABLE plain (id ${t.key}, parent_id ${t.text}, _version ${t.version})`);
  if (pg) for (const ddl of bumpVersion('page')) await db.exec(ddl);
  await db.exec(`CREATE TABLE page_nest_notes (${of} id ${id}, page_id TEXT NOT NULL REFERENCES page (id) ON DELETE CASCADE, name TEXT NOT NULL, body TEXT, UNIQUE (page_id, name))`);
  await db.exec(`CREATE TABLE page_deadline_queue (${of} id ${id}, row_key TEXT NOT NULL, use_id TEXT NOT NULL, name TEXT NOT NULL, at BIGINT NOT NULL, payload ${t.json}, state TEXT DEFAULT 'ready' NOT NULL, attempts INTEGER DEFAULT 0 NOT NULL, due_at ${t.timestamp}, claim_expires_at ${t.timestamp}, claim_token ${pg ? 'UUID' : 'TEXT'}, last_error TEXT)`);
}

for (const dialect of dialects) {
  describe.skipIf(dialect.skip)(`soft deletes of more than one row on ${dialect.name}`, () => {
    let db: TestDatabase;
    const p = (n: number) => (db.dialect === 'postgres' ? `$${n}` : `?${n}`);

    beforeAll(async () => {
      db = await dialect.open();
      await createTables(db);
    });
    beforeEach(async () => {
      await db.exec('DELETE FROM page_deadline_queue');
      await db.exec('DELETE FROM page_nest_notes');
      await db.exec('DELETE FROM page');
    });
    afterAll(async () => db?.close());

    const page = (id: string, parent: string | null, deletedWith?: string | null) =>
      db.exec(`INSERT INTO page (id, parent_id, title, nest_deleted_with, deleted_at, deleted_by) VALUES (${p(1)}, ${p(2)}, ${p(3)}, ${p(4)}, ${p(5)}, ${p(6)})`, [
        id,
        parent,
        `Page ${id}`,
        deletedWith ?? null,
        deletedWith === undefined ? null : '2026-01-01T00:00:00.000Z',
        deletedWith === undefined ? null : 'ada',
      ]);
    /** a over b and c, b over d and e, d over f. */
    const tree = async (deletedWith?: string | null) => {
      for (const [id, parent] of [['a', null], ['b', 'a'], ['c', 'a'], ['d', 'b'], ['e', 'b'], ['f', 'd']] as const) await page(id, parent, deletedWith);
    };
    const host = (store: RulesStore, options: NestOptions = {}, more: Partial<RulesHost> = {}): RulesHost => ({ core: nest(options), layout, store, now: () => NOW, ...more });
    const run = <T>(fn: (host: RulesHost) => Promise<T>, options: NestOptions = {}, more: Partial<RulesHost> = {}): Promise<T> => db.transaction(store => fn(host(store, options, more)));
    const stamp = { deleted_at: new Date(NOW), deleted_by: 'wren' };
    const softDelete = (dialectStamp = stamp) => (db.dialect === 'postgres' ? dialectStamp : { ...dialectStamp, deleted_at: dialectStamp.deleted_at.toISOString() });
    const remove = (key: string, options: NestOptions = {}) => run(h => runDelete(h, 'Page', key, wren, { softDelete: softDelete() }), options);
    const restore = (key: string, patch?: Record<string, unknown>) => run(h => runRestore(h, 'Page', key, wren, { patch, restoreClears: ['deleted_by'] }));
    const live = async () => (await db.rows('SELECT id FROM page WHERE deleted_at IS NULL ORDER BY id')).map(row => row.id);
    const all = async () => (await db.rows('SELECT id FROM page ORDER BY id')).map(row => row.id);
    const armed = async () => (await db.rows('SELECT row_key, name FROM page_deadline_queue ORDER BY row_key, name')).map(row => `${row.row_key}/${row.name}`);
    const walked = async (request: Record<string, unknown>, more: Partial<RulesHost> = {}) => {
      const { rows, more: follow } = await run(h => readWalk(h, { type: 'Page', field: 'parentId', depth: 64, limit: 100, ...request } as never), {}, more);
      return [rows.map(row => `${row.key}${row.depth}`).join(' '), follow];
    };

    test('a walk below a row answers its rows by depth and then by key, a page at a time, and one above it the live rows up to the top', async () => {
      await tree();
      await page('x', null);
      expect(await walked({ kind: 'below', key: 'a' })).toEqual(['b1 c1 d2 e2 f3', false]);
      expect(await walked({ kind: 'below', key: 'a', depth: 2 })).toEqual(['b1 c1 d2 e2', false]);
      expect(await walked({ kind: 'below', key: 'a', limit: 2 })).toEqual(['b1 c1', true]);
      expect(await walked({ kind: 'below', key: 'a', limit: 2, after: { depth: 1, key: 'c' } })).toEqual(['d2 e2', true]);
      expect(await walked({ kind: 'below', key: 'a', limit: 2, after: { depth: 2, key: 'e' } })).toEqual(['f3', false]);
      expect(await walked({ kind: 'below', key: 'x' })).toEqual(['', false]);
      expect(await walked({ kind: 'below', key: 'none' })).toEqual(['', false]);
      expect(await walked({ kind: 'below', key: 'a', deleted: true })).toEqual(['', false]);
      expect(await walked({ kind: 'above', key: 'f' })).toEqual(['d1 b2 a3', false]);
      expect(await walked({ kind: 'above', key: 'f', depth: 2 })).toEqual(['d1 b2', false]);
      expect(await walked({ kind: 'above', key: 'a' })).toEqual(['', false]);
      expect(await walked({ kind: 'below', type: 'Gone', key: 'a' })).toEqual(['', false]);
      expect(await walked({ kind: 'below', type: 'Plain', key: 'a', deleted: true })).toEqual(['', false]);
      await expect(walked({ kind: 'below', field: 'ownerId', key: 'a' })).rejects.toMatchObject({ code: 'internal', message: "rules: Page has no own field ownerId in the behaviors' layout" });
      const { rows } = await run(h => readWalk(h, { kind: 'above', type: 'Page', field: 'parentId', key: 'b', depth: 1 }));
      expect(rows).toEqual([{ key: 'a', depth: 1, row: { own: { title: 'Page a' }, owned: {}, version: 1 } }]);
    });

    test('a walk ends on a cycle: below never answers a row twice nor its own, and above runs to its depth', async () => {
      await tree();
      await db.exec("UPDATE page SET parent_id = 'f' WHERE id = 'a'");
      expect(await walked({ kind: 'below', key: 'a', depth: 1000 })).toEqual(['b1 c1 d2 e2 f3', false]);
      expect(await walked({ kind: 'below', key: 'd', depth: 1000 })).toEqual(['f1 a2 b3 c3 e4', false]);
      expect(await walked({ kind: 'above', key: 'a', depth: 6 })).toEqual(['f1 d2 b3 a4 f5 d6', false]);
      await db.exec("UPDATE page SET parent_id = 'a' WHERE id = 'a'");
      expect(await walked({ kind: 'below', key: 'a' })).toEqual(['b1 c1 d2 e2 f3', false]);
    });

    test('a walk below goes through live rows alone, or through deleted ones, whichever its own row is', async () => {
      await tree();
      await db.exec("UPDATE page SET deleted_at = '2026-01-01T00:00:00.000Z' WHERE id IN ('d', 'a')");
      expect(await walked({ kind: 'below', key: 'a' })).toEqual(['b1 c1 e2', false]);
      expect(await walked({ kind: 'below', key: 'b', deleted: true })).toEqual(['d1', false]);
      expect(await walked({ kind: 'above', key: 'd' })).toEqual(['b1', false]);
      expect(await walked({ kind: 'above', key: 'f' })).toEqual(['', false]);
    });

    test('the caller filters the answer of a walk and never the walk, and a read to write takes the write filter', async () => {
      await tree();
      const except = (hidden: string) => (_type: string, args: unknown[], offset: number) => {
        args.push(hidden);
        return [`"page"."id" <> ${p(offset + 1)}`];
      };
      const filters = { readFilter: except('b'), writeFilter: except('d') };
      expect(await walked({ kind: 'below', key: 'a', asCaller: true }, filters)).toEqual(['c1 d2 e2 f3', false]);
      expect(await walked({ kind: 'below', key: 'a', asCaller: true, limit: 2, after: { depth: 1, key: 'c' } }, filters)).toEqual(['d2 e2', true]);
      expect(await walked({ kind: 'below', key: 'a', asCaller: true, write: true }, filters)).toEqual(['b1 c1 e2 f3', false]);
      expect(await walked({ kind: 'above', key: 'f', asCaller: true }, filters)).toEqual(['d1 a3', false]);
      expect(await run(h => readRow(h, 'Page', 'd', { asCaller: true, write: true }), {}, filters)).toBeNull();
      expect(await run(h => readRow(h, 'Page', 'b', { asCaller: true, write: true }), {}, filters)).not.toBeNull();
      expect(await run(h => readRow(h, 'Page', 'b', true), {}, filters)).toBeNull();
      await expect(walked({ kind: 'below', key: 'a', write: true }, filters)).rejects.toMatchObject({ code: 'internal', message: 'rules: a read of Page to write names no caller to write as (#1360)' });
      await expect(walked({ kind: 'below', key: 'a', asCaller: true, write: true }, { readFilter: except('b') })).rejects.toMatchObject({ code: 'internal' });
    });

    test('a row read asks for the soft-deleted row in place of the live one, and a table with no soft delete has none', async () => {
      await page('a', null);
      await page('b', null, null);
      await db.exec("INSERT INTO plain (id) VALUES ('a') ON CONFLICT DO NOTHING");
      expect(await run(h => readRow(h, 'Page', 'a', { deleted: true }))).toBeNull();
      expect(await run(h => readRow(h, 'Page', 'b', { deleted: true }))).toMatchObject({ own: { title: 'Page b' } });
      expect(await run(h => readRow(h, 'Page', 'b'))).toBeNull();
      expect(await run(h => readRow(h, 'Plain', 'a', { deleted: true }))).toBeNull();
    });

    test('a delete stamps every row with one time and its mark, keeps the purge it arms, and leaves each row its notes', async () => {
      await tree();
      await db.exec("INSERT INTO page_nest_notes (page_id, name, body) VALUES ('d', 'n', 'kept')");
      for (const [row, name] of [['a', 'remind'], ['d', 'remind']]) await db.exec(`INSERT INTO page_deadline_queue (row_key, use_id, name, at) VALUES ('${row}', 'Nest', '${name}', 5)`);
      await remove('a', { readNotes: true });
      expect(await live()).toEqual([]);
      const rows = await db.rows('SELECT id, deleted_at, deleted_by, nest_deleted_with, updated_at, _version FROM page ORDER BY id');
      expect(rows.map(row => [row.id, new Date(row.deleted_at as string).getTime(), row.deleted_by, row.nest_deleted_with, row.updated_at, Number(row._version)])).toEqual(
        ['a', 'b', 'c', 'd', 'e', 'f'].map(id => [id, NOW, 'wren', id === 'a' ? null : 'a', null, 2])
      );
      expect(await armed()).toEqual(['a/purge']);
      expect(await db.rows('SELECT body FROM page_nest_notes')).toHaveLength(1);
    });

    test('a restore brings back the rows its delete took and no other, with the patch on its own row alone, and clears the purge', async () => {
      await tree();
      await remove('d');
      await remove('a');
      expect(await armed()).toEqual(['a/purge', 'd/purge']);
      await restore('a', { title: 'Back' });
      expect(await live()).toEqual(['a', 'b', 'c', 'e']);
      expect(await armed()).toEqual(['d/purge']);
      const rows = await db.rows('SELECT id, title, deleted_by, nest_deleted_with, _version FROM page ORDER BY id');
      expect(rows.map(row => [row.id, row.title, row.deleted_by, row.nest_deleted_with, Number(row._version)])).toEqual([
        ['a', 'Back', null, null, 3],
        ['b', 'Page b', null, null, 3],
        ['c', 'Page c', null, null, 3],
        ['d', 'Page d', 'wren', null, 2],
        ['e', 'Page e', null, null, 3],
        ['f', 'Page f', 'wren', 'd', 2],
      ]);
      await expect(restore('a')).rejects.toMatchObject({ code: 'not_found' });
      await expect(restore('none')).rejects.toMatchObject({ code: 'not_found' });
    });

    test("a restore binds the caller's encoded columns, but a field the core set otherwise, and stamps the clock only when it writes an own field", async () => {
      await tree(null);
      const core: RulesCore = {
        run(spec, command, answers) {
          const step = nest().run(spec, command, answers);
          if (!('done' in step) || !('changed' in step.done)) return step;
          const rows = step.done.changed.rows.map(row => (row.kind === 'restore' && command.action.kind === 'restore' && command.action.patch !== undefined ? { ...row, own: { ...row.own, parentId: null } } : row));
          return { done: { changed: { ...step.done.changed, rows } } };
        },
      };
      await db.transaction(store => runRestore({ ...host(store), core }, 'Page', 'b', wren, { patch: { title: 'plain', parentId: 'c' }, ownColumns: { title: 'encoded', parent_id: 'c' }, nowColumns: ['updated_at'] }));
      const [b] = await db.rows("SELECT title, parent_id, deleted_by, updated_at FROM page WHERE id = 'b'");
      expect(b).toMatchObject({ title: 'encoded', parent_id: null, deleted_by: 'ada' });
      expect(b!.updated_at).not.toBeNull();
      await db.transaction(store => runRestore(host(store), 'Page', 'c', wren, { nowColumns: ['updated_at'], restoreClears: ['deleted_by'] }));
      expect(await db.rows("SELECT updated_at, deleted_by FROM page WHERE id = 'c'")).toEqual([{ updated_at: null, deleted_by: null }]);
    });

    test('a restore held to another version than the row has is a version conflict', async () => {
      await page('a', null, null);
      await expect(run(h => runRestore(h, 'Page', 'a', wren, { expectedVersion: 7 }))).rejects.toThrow('Page a is at version 1, not 7');
      await run(h => runRestore(h, 'Page', 'a', wren, { expectedVersion: 1 }));
      expect(await live()).toEqual(['a']);
    });

    test('the change a delete is heard as keeps the purge a deleted row holds, and clears all when no row is there', async () => {
      await page('a', null);
      await remove('a');
      for (const row of ['a', 'z']) await db.exec(`INSERT INTO page_deadline_queue (row_key, use_id, name, at) VALUES ('${row}', 'Nest', 'remind', 5)`);
      await db.exec("INSERT INTO page_deadline_queue (row_key, use_id, name, at) VALUES ('z', 'Nest', 'purge', 5)");
      for (const key of ['a', 'z']) await run(h => runChange(h, 'Page', { key, write: 'delete', at: NOW }, wren));
      expect(await armed()).toEqual(['a/purge']);
    });

    test('a due purge deletes the row and every deleted row below it for good, their notes and messages with them', async () => {
      await tree();
      await db.exec("INSERT INTO page_nest_notes (page_id, name) VALUES ('d', 'n')");
      await remove('d');
      await remove('a');
      const token = '00000000-0000-4000-8000-000000000001';
      await db.exec(`UPDATE page_deadline_queue SET state = 'claimed', claim_token = '${token}' WHERE row_key = 'a'`);
      const [message] = await db.rows("SELECT id FROM page_deadline_queue WHERE row_key = 'a'");
      const due = { key: 'a', useId: MARK, name: 'purge', at: NOW + 30 * DAY, payload: null };
      const ran = await run(h => runDeadline(h, 'Page', due, wren, { claim: { id: String(message!.id), token } }));
      expect(ran).toMatchObject({ ran: true });
      expect(await all()).toEqual([]);
      expect(await armed()).toEqual([]);
      expect(await db.rows('SELECT id FROM page_nest_notes')).toEqual([]);
    });

    test('a purge past its most rows leaves the deadline armed on the row, which the next one ends', async () => {
      await tree();
      await remove('a');
      await run(h => runDeadline(h, 'Page', { key: 'a', useId: MARK, name: 'purge', at: NOW + 30 * DAY, payload: null }, wren), { maxRows: 3 });
      expect(await all()).toEqual(['a', 'b', 'c']);
      expect(await armed()).toEqual(['a/purge']);
      const [{ at }] = (await db.rows('SELECT at FROM page_deadline_queue')) as [{ at: unknown }];
      await run(h => runDeadline(h, 'Page', { key: 'a', useId: MARK, name: 'purge', at: Number(at), payload: null }, wren), { maxRows: 3 });
      expect(await all()).toEqual([]);
    });

    test('a purge of a row that is live again, or gone, writes nothing and spends its message', async () => {
      await page('a', null);
      for (const key of ['a', 'z']) {
        await db.exec(`INSERT INTO page_deadline_queue (row_key, use_id, name, at) VALUES ('${key}', 'Nest', 'purge', 5)`);
        expect(await run(h => runDeadline(h, 'Page', { key, useId: MARK, name: 'purge', at: 5, payload: null }, wren))).toMatchObject({ ran: true });
      }
      expect(await armed()).toEqual([]);
      expect(await live()).toEqual(['a']);
    });

    test('a purge the core refuses as not_found keeps its message while the deleted row is there', async () => {
      await page('a', null, null);
      await db.exec("INSERT INTO page_deadline_queue (row_key, use_id, name, at) VALUES ('a', 'Nest', 'purge', 5), ('a', 'Nest', 'remind', 5)");
      const core: RulesCore = { ...nest(), run: () => refused('not_found', 'Folder f does not exist') };
      const fire = (name: string) => db.transaction(store => runDeadline({ ...host(store), core }, 'Page', { key: 'a', useId: MARK, name, at: 5, payload: null }, wren));
      await expect(fire('purge')).rejects.toBeInstanceOf(RulesRefusal);
      expect(await fire('remind')).toMatchObject({ ran: false, why: 'gone' });
      expect(await armed()).toEqual(['a/purge']);
    });

    test('a thousand rows are deleted, restored and purged, each in one command of few statements that bind no more than D1 takes', async () => {
      await page('a', null);
      for (let at = 0; at < 1000; at += 100) {
        const rows = Array.from({ length: 100 }, (_, i) => at + i).map(n => `('r${String(n).padStart(4, '0')}', '${n < 100 ? 'a' : `r${String(n - 100).padStart(4, '0')}`}')`);
        await db.exec(`INSERT INTO page (id, parent_id) VALUES ${rows.join(', ')}`);
      }
      const statements: RulesStatement[][] = [];
      const counted = (store: RulesStore): RulesStore => ({ ...store, apply: unit => (statements.push([...unit]), store.apply(unit)) });
      const inOne = (fn: (host: RulesHost) => Promise<unknown>) => db.transaction(store => fn(host(counted(store))));
      await inOne(h => runDelete(h, 'Page', 'a', wren, { softDelete: softDelete() }));
      expect(await live()).toEqual([]);
      await inOne(h => runRestore(h, 'Page', 'a', wren, { restoreClears: ['deleted_by'] }));
      expect(await live()).toHaveLength(1001);
      expect(await armed()).toEqual([]);
      await inOne(h => runDelete(h, 'Page', 'a', wren, { softDelete: softDelete() }));
      await inOne(h => runDeadline(h, 'Page', { key: 'a', useId: MARK, name: 'purge', at: NOW + 30 * DAY, payload: null }, wren));
      expect(await all()).toEqual([]);
      expect(await armed()).toEqual([]);
      for (const unit of statements) for (const { values, text } of unit) {
        expect(values.length).toBeLessThanOrEqual(98);
        expect(text.length).toBeLessThan(100_000);
      }
      expect(statements.map(unit => unit.length < 60)).toEqual([true, true, true, db.dialect === 'postgres']);
    }, 60_000);

    test('a walk under a lock is held to the rows it read: one added, moved, changed or taken away runs the command again', async () => {
      const writes = [
        "INSERT INTO page (id, parent_id) VALUES ('g', 'f')",
        "UPDATE page SET parent_id = NULL, _version = _version + 1 WHERE id = 'd'",
        "UPDATE page SET title = 'New', _version = _version + 1 WHERE id = 'f'",
        "DELETE FROM page WHERE id = 'f'",
      ];
      for (const sql of writes) {
        await db.exec("DELETE FROM page");
        await tree();
        let written = false;
        const request: CoreReadRequest = { kind: 'below', type: 'Page', field: 'parentId', key: 'a', depth: 64, limit: 100 };
        const params = { requests: [request], lock: true, write: true };
        const attempts = await db.transaction(async store => {
          const once: RulesStore = {
            ...store,
            apply: async unit => {
              if (!written) {
                written = true;
                await db.concurrently(sql);
              }
              return store.apply(unit);
            },
          };
          return (await execute(host(once), 'Page', { caller: wren, now: NOW, action: { kind: 'operation', key: 'a', useId: MARK, operation: 'ask', params } })).attempts;
        });
        // A store that holds its locks trusts them.
        expect([sql, attempts]).toEqual([sql, db.dialect === 'postgres' ? 1 : 2]);
      }
      // A page that says more follow, one that is empty, one above and one of deleted rows each hold while nothing moves.
      await db.exec('DELETE FROM page');
      await tree();
      const base = { type: 'Page', field: 'parentId', depth: 64 } as const;
      const requests: CoreReadRequest[] = [
        { kind: 'below', ...base, key: 'a', limit: 2 },
        { kind: 'below', ...base, key: 'a', limit: 2, after: { depth: 1, key: 'c' } },
        { kind: 'below', ...base, key: 'f', limit: 2 },
        { kind: 'below', ...base, key: 'a', limit: 2, deleted: true },
        { kind: 'above', ...base, key: 'f' },
        { kind: 'row', type: 'Page', key: 'a', deleted: true },
      ];
      const result = await run(h => runOperation(h, 'Page', 'a', MARK, 'ask', { requests, lock: true, write: true }, wren));
      expect(result).toHaveLength(6);
    });

    test('the queues of every row a delete or a restore took along are woken, and a purge wakes the search queue alone', async () => {
      await tree();
      const woken: string[] = [];
      const queued: unknown[] = [];
      setProcessQueueWaker({ enqueued: async key => void woken.push(key), settled: async () => {} });
      try {
        const told = { onQueued: (messages: ReturnType<typeof queuedMessages>) => void queued.push(messages.map(message => message.kind)) };
        await run(h => runDelete(h, 'Page', 'a', wren, { softDelete: softDelete() }), {}, told);
        await run(h => runRestore(h, 'Page', 'a', wren), {}, told);
        await run(h => runDelete(h, 'Page', 'a', wren, { softDelete: softDelete() }), {}, told);
        woken.length = 0;
        await run(h => runDeadline(h, 'Page', { key: 'a', useId: MARK, name: 'purge', at: NOW + 30 * DAY, payload: null }, wren), {}, told);
      } finally {
        setProcessQueueWaker(undefined);
      }
      const six = Array.from({ length: 6 }, () => 'changes');
      expect(queued).toEqual([['deadlines', ...six], six, ['deadlines', ...six]]);
      expect(woken).toEqual(['nest/PageSearch']);
    });
  });
}

describe.skipIf(rulesDsn === '')('two commands over one tree on Postgres', () => {
  let db: TestDatabase;
  beforeAll(async () => {
    db = await postgresDatabase();
    await createTables(db);
  });
  beforeEach(async () => {
    await db.exec('DELETE FROM page');
    await db.exec("INSERT INTO page (id, parent_id) VALUES ('a', NULL), ('b', 'a'), ('c', 'b')");
  });
  afterAll(async () => db?.close());

  /** Runs first, holds its transaction open until second has asked for a lock it waits for, and settles both. */
  const both = async (first: (host: RulesHost) => Promise<unknown>, second: (host: RulesHost) => Promise<unknown>) => {
    let entered!: () => void;
    const holds = new Promise<void>(resolve => (entered = resolve));
    const host = (store: RulesStore): RulesHost => ({ core: nest(), layout, store, now: () => NOW });
    const one = db.transaction(async store => {
      const result = await first(host(store));
      entered();
      const waiting = "SELECT count(*)::int AS n FROM pg_locks WHERE locktype = 'advisory' AND NOT granted";
      for (let i = 0; i < 500 && ((await db.rows(waiting))[0]!.n as number) === 0; i++) await Bun.sleep(10);
      return result;
    });
    await holds;
    return Promise.allSettled([one, db.transaction(store => second(host(store)))]);
  };
  const remove = (key: string) => (host: RulesHost) => runDelete(host, 'Page', key, wren, { softDelete: { deleted_at: new Date(NOW), deleted_by: 'wren' } });

  test('two deletes of one tree at once: the second finds the row gone, and every row holds one mark', async () => {
    const [first, second] = await both(remove('a'), remove('a'));
    expect(first.status).toBe('fulfilled');
    expect(second).toMatchObject({ status: 'rejected', reason: { code: 'not_found' } });
    expect((await db.rows('SELECT nest_deleted_with AS w FROM page ORDER BY id')).map(row => row.w)).toEqual([null, 'a', 'a']);
  });

  test('a delete and a delete of a row below it leave no row live, whichever is first', async () => {
    for (const [one, two] of [['a', 'b'], ['b', 'a']] as const) {
      await db.exec('UPDATE page SET deleted_at = NULL, nest_deleted_with = NULL');
      const settled = await both(remove(one), remove(two));
      expect(settled.map(each => each.status)).toEqual(['fulfilled', one === 'a' ? 'rejected' : 'fulfilled']);
      expect(await db.rows('SELECT id FROM page WHERE deleted_at IS NULL')).toEqual([]);
    }
  });

  test('a create under a row a delete takes waits for it and is refused, and one that came first is taken along', async () => {
    const create = (host: RulesHost) => runCreate(host, 'Page', { parentId: 'c' }, wren, { id: 'n' });
    const [, late] = await both(remove('a'), create);
    expect(late).toMatchObject({ status: 'rejected', reason: { code: 'vetoed' } });
    expect(await db.rows("SELECT id FROM page WHERE id = 'n'")).toEqual([]);
    await db.exec('UPDATE page SET deleted_at = NULL, nest_deleted_with = NULL');
    const settled = await both(create, remove('a'));
    expect(settled.map(each => each.status)).toEqual(['fulfilled', 'fulfilled']);
    expect(await db.rows("SELECT id, nest_deleted_with AS w FROM page WHERE id = 'n'")).toEqual([{ id: 'n', w: 'a' }]);
    expect(await db.rows('SELECT id FROM page WHERE deleted_at IS NULL')).toEqual([]);
  });
});

for (const dialect of dialects) {
  describe.skipIf(dialect.skip)(`another tenant's rows on ${dialect.name}`, () => {
    const A = '00000000-0000-0000-0000-0000000000a1';
    const B = '00000000-0000-0000-0000-0000000000b2';
    let db: TestDatabase;
    beforeAll(async () => {
      db = await dialect.open();
      await createTables(db, true);
    });
    afterAll(async () => db?.close());

    test('are never walked, deleted, restored or purged, though they name a row of this one', async () => {
      const as = (tenantId: string) => <T>(fn: (host: RulesHost) => Promise<T>) =>
        db.transaction(store => fn({ core: nest(), layout, store: tenantRulesStore(store, new Set(layout.tenantTables), () => ({ tenantId })), now: () => NOW }));
      const softDelete = { deleted_at: db.dialect === 'postgres' ? new Date(NOW) : new Date(NOW).toISOString(), deleted_by: 'wren' };
      const reset = async () => {
        await db.exec('DELETE FROM page_deadline_queue');
        await db.exec('DELETE FROM page');
        await db.exec(`INSERT INTO page (tenant_id, id, parent_id) VALUES ('${A}', 'a', NULL), ('${A}', 'b', 'a'), ('${B}', 'x', 'a'), ('${B}', 'y', 'b'), ('${A}', 'z', 'y')`);
      };
      const states = async () => (await db.rows('SELECT id, deleted_at FROM page ORDER BY id')).map(row => `${row.id}${row.deleted_at === null ? '' : '-'}`).join(' ');
      await reset();
      const below = { kind: 'below', type: 'Page', field: 'parentId', key: 'a', depth: 64, limit: 100 } as const;
      expect((await as(A)(h => readWalk(h, below))).rows.map(row => row.key)).toEqual(['b']);
      expect((await as(B)(h => readWalk(h, below))).rows.map(row => row.key)).toEqual(['x']);
      expect((await as(A)(h => readWalk(h, { kind: 'above', type: 'Page', field: 'parentId', key: 'z', depth: 64 }))).rows).toEqual([]);
      expect((await as(B)(h => readWalk(h, { kind: 'above', type: 'Page', field: 'parentId', key: 'y', depth: 64 }))).rows).toEqual([]);
      await expect(as(B)(h => runDelete(h, 'Page', 'a', wren, { softDelete }))).rejects.toMatchObject({ code: 'not_found' });
      await as(A)(h => runDelete(h, 'Page', 'a', wren, { softDelete }));
      expect(await states()).toBe('a- b- x y z');
      // The other tenant's rows deleted too, with this tenant's mark on them.
      await db.exec(`UPDATE page SET deleted_at = '2026-01-01T00:00:00.000Z', nest_deleted_with = 'a' WHERE tenant_id = '${B}'`);
      await expect(as(B)(h => runRestore(h, 'Page', 'a', wren))).rejects.toMatchObject({ code: 'not_found' });
      await as(A)(h => runRestore(h, 'Page', 'a', wren));
      expect(await states()).toBe('a b x- y- z');
      await db.exec('UPDATE page SET parent_id = NULL WHERE id IN (\'x\', \'y\')');
      await as(A)(h => runDelete(h, 'Page', 'a', wren, { softDelete }));
      const due = { key: 'a', useId: MARK, name: 'purge', at: NOW + 30 * DAY, payload: null };
      await expect(as(B)(h => runDeadline(h, 'Page', due, wren))).rejects.toMatchObject({ code: 'not_found' });
      expect(await states()).toBe('a- b- x- y- z');
      await as(A)(h => runDeadline(h, 'Page', due, wren));
      expect(await states()).toBe('x- y- z');
    });
  });
}

test('the statements of a walk are one recursive query in each dialect', async () => {
  for (const dialect of ['postgres', 'sqlite'] as const) {
    const texts: string[] = [];
    const store: RulesStore = { dialect, query: async text => (texts.push(text), []), apply: async () => true, lock: async () => {} };
    await readWalk({ core: nest(), layout, store }, { kind: 'below', type: 'Page', field: 'parentId', key: 'a', depth: 3, limit: 10, after: { depth: 1, key: 'c' } });
    await readWalk({ core: nest(), layout, store }, { kind: 'above', type: 'Page', field: 'parentId', key: 'a', depth: 3 });
    const p = dialect === 'postgres' ? '$' : '?';
    const list = '"parent_id" AS c0, "title" AS c1, "nest_deleted_with" AS c2, "_version" AS v';
    expect(texts).toEqual([
      `WITH RECURSIVE "_walk"("_walk_key", "_walk_depth") AS (SELECT s."id", 1 FROM "page" AS s WHERE s."parent_id" = ${p}1 AND s."id" <> ${p}2 AND s."deleted_at" IS NULL UNION ALL SELECT c."id", w."_walk_depth" + 1 FROM "_walk" AS w JOIN "page" AS c ON c."parent_id" = w."_walk_key" AND c."id" <> ${p}2 AND c."deleted_at" IS NULL WHERE w."_walk_depth" < 3) SELECT "page"."id" AS k, w."_walk_depth" AS d, ${list} FROM "_walk" AS w JOIN "page" ON "page"."id" = w."_walk_key" AND "page"."deleted_at" IS NULL WHERE (w."_walk_depth" > 1 OR (w."_walk_depth" = 1 AND "page"."id" > ${p}3)) ORDER BY w."_walk_depth", "page"."id" LIMIT 11`,
      `WITH RECURSIVE "_walk"("_walk_key", "_walk_depth") AS (SELECT s."parent_id", 1 FROM "page" AS s WHERE s."id" = ${p}1 AND s."parent_id" IS NOT NULL UNION ALL SELECT c."parent_id", w."_walk_depth" + 1 FROM "_walk" AS w JOIN "page" AS c ON c."id" = w."_walk_key" AND c."deleted_at" IS NULL WHERE w."_walk_depth" < 3 AND c."parent_id" IS NOT NULL) SELECT "page"."id" AS k, w."_walk_depth" AS d, ${list} FROM "_walk" AS w JOIN "page" ON "page"."id" = w."_walk_key" AND "page"."deleted_at" IS NULL ORDER BY w."_walk_depth", "page"."id"`,
    ]);
  }
});
