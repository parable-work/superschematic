import { describe, expect, test } from 'bun:test';
import pg from 'pg';
import type { TranscriptEntry, TranscriptStore } from './agents.js';
import { createTranscriptLog } from './agents-transcript.js';
import type { Clauses, OrmDefinition, TableStatements } from './orm.js';
import { JSON_TEXT } from './orm-json.js';
import { ormOf } from './orm-postgres.js';
import { sqliteOrm } from './orm-sqlite.js';
import { openSqlite } from './sqlite.js';
import { createTestTenantContext } from './tenancy.js';

type Row = Record<string, any>;
const at = '2026-12-01T12:00:00Z';
const note = (content: string): TranscriptEntry => ({ at, kind: 'note', content });
const call = (outcome: string, ref?: string): TranscriptEntry => ({ at, kind: 'call', tool: 'search', ref, outcome });

function bucket() {
  const objects = new Map<string, string>();
  const stats = { puts: 0, gets: 0, bytes: 0, inTransaction: false };
  const store: TranscriptStore = {
    async put(key, body) {
      expect(stats.inTransaction).toBe(false);
      expect(objects.has(key)).toBe(false);
      const text = String(body);
      stats.puts++;
      stats.bytes += text.length;
      objects.set(key, text);
    },
    async get(key) {
      expect(stats.inTransaction).toBe(false);
      stats.gets++;
      const text = objects.get(key);
      if (!text) throw new Error('missing object');
      return { text: async () => text };
    },
    async delete(key) {
      expect(stats.inTransaction).toBe(false);
      objects.delete(key);
    },
  };
  return { store, stats, objects };
}

// A legacy adapter provides only updateOne. Return independent row copies
// to exercise stale snapshots even without cross-process writes.
function harness(threshold = 1) {
  const row: Row = { id: 'run', status: 'running' };
  const { store, stats, objects } = bucket();
  const runs = {
    async findOne() { return structuredClone(row); },
    async updateOne(_id: string, patch: Row) { Object.assign(row, patch); },
  };
  const db = {
    async transaction(callback: (tx: unknown) => Promise<void>) {
      const before = structuredClone(row);
      stats.inTransaction = true;
      try {
        await callback(db);
      } catch (error) {
        Object.assign(row, before);
        throw error;
      } finally {
        stats.inTransaction = false;
      }
    },
  };
  const log = createTranscriptLog(store, threshold, () => runs, entries => entries.map(({ providerState, ...rest }) => rest));
  const append = (...entries: TranscriptEntry[]) => log.write(db, 'run', { change: { entries } });
  const post = (ref?: string) => log.write(db, 'run', { change: { entries: [call('done', ref)], post: true } });
  const finish = () => log.write(db, 'run', { finish: async () => { row.status = 'done'; } });
  return { row, log, db, store, stats, objects, append, post, finish };
}

describe('live agent transcripts', () => {
  test('without a store new runs stay inline and a previously spilled head is never overwritten', async () => {
    const h = harness();
    const inline = createTranscriptLog(undefined, 1, () => ({
      async findOne() { return h.row; },
      async updateOne(_id, patch) { Object.assign(h.row, patch); },
    }), entries => entries);
    await inline.write(h.db, 'run', { change: { entries: [note('inline')] } });
    expect(h.row.transcript).toEqual([note('inline')]);
    await h.append(note('spilled'));
    await expect(inline.write(h.db, 'run', { change: { entries: [note('later')] } })).rejects.toThrow('store is missing');
    expect(await h.log.load(h.row)).toEqual([note('inline'), note('spilled')]);
  });

  test('competing finishes publish exactly one archive', async () => {
    const h = harness();
    await h.append(note('finished once'));
    expect((await Promise.all([h.finish(), h.finish()])).sort()).toEqual([false, true]);
    expect([...h.objects.keys()]).toEqual([h.row.transcriptObject]);
    expect(await h.log.load(h.row)).toEqual([note('finished once')]);
  });

  test('ordinary appends touch only the new segment, then finish folds and prunes', async () => {
    const h = harness(2);
    const first = { at, kind: 'completion' as const, providerState: 'state for replay' };
    await h.append(first);
    expect(h.row.transcript).toEqual([first]);
    expect(h.stats.puts).toBe(0);
    for (let i = 0; i < 128; i++) await h.append(note(String(i)));
    expect(h.stats.gets).toBe(0);
    expect(h.stats.puts).toBe(128);
    expect(h.stats.bytes).toBeLessThan(128 * 300);
    const stale = structuredClone(h.row);
    const live = await h.log.load(stale);
    expect(live[0]).toEqual(first);
    expect(live.at(-1)).toEqual(note('127'));
    const before = h.stats.gets;
    await h.finish();
    expect(h.stats.gets - before).toBe(128);
    expect([...h.objects.keys()]).toEqual([h.row.transcriptObject]);
    const archived = await h.log.load(stale);
    expect(archived).toHaveLength(129);
    expect(archived[0]).toEqual({ at, kind: 'completion' });
    expect(await h.append(note('too late'))).toBe(false);
    await h.log.prune(h.row);
    expect(h.objects.size).toBe(0);
  });

  test('call posts and approval polls keep inline semantics across segment boundaries', async () => {
    for (const threshold of [1, 4, 100]) {
      const h = harness(threshold);
      const poll = call('approval_required', 'approval');
      await h.append(poll, call('running', 'one'));
      await h.append(call('running', 'two'), poll);
      await h.post('one');
      await h.post();
      await h.post('three');
      await h.append({ ...call('approval_required'), args: { a: 1, b: 2 } });
      await h.append({ ...call('approval_required'), args: { b: 2, a: 1 } });
      expect(await h.log.load(h.row)).toEqual([
        poll, call('done', 'one'), call('done', 'two'), call('done', 'three'),
        { ...call('approval_required'), args: { a: 1, b: 2 } },
      ]);
    }
  });

  test('a retired legacy array is retried, a missing or foreign segment is refused', async () => {
    const h = harness();
    const key = h.row.transcriptObject = 'agent-runs/run.live.json';
    h.objects.set(key, JSON.stringify([note('legacy')]));
    const get = h.store.get;
    h.store.get = async name => {
      h.store.get = get;
      await h.append(note('first'));
      return get(name);
    };
    await h.append(note('second'));
    expect(await h.log.load(h.row)).toEqual([note('legacy'), note('first'), note('second')]);
    expect(h.objects.has(key)).toBe(false);
    const head = h.row.transcriptObject;
    const json = JSON.parse(h.objects.get(head)!);
    for (const previous of [head, head.replace('/run/', '/other/')]) {
      h.objects.set(head, JSON.stringify({ ...json, previous }));
      await expect(h.finish()).rejects.toThrow('agent transcript');
      expect(h.row.transcriptObject).toBe(head);
    }
    h.objects.delete(head);
    await expect(h.finish()).rejects.toThrow('missing object');
  });

  test('competing appends retry, a concurrent finish cannot drop a committed entry', async () => {
    const h = harness();
    await Promise.all([h.append(note('a')), h.append(note('b'))]);
    expect(h.objects.size).toBe(2);
    const put = h.store.put;
    h.store.put = async (key, body) => {
      h.store.put = put;
      await h.append(note('c'));
      return put(key, body);
    };
    await h.finish();
    expect(h.objects.size).toBe(1);
    expect((await h.log.load(h.row)).map(e => e.content).sort()).toEqual(['a', 'b', 'c']);
  });

  test('clean up failed writes but keep a possibly committed object after a lost acknowledgement', async () => {
    const h = harness();
    await h.append(note('kept'));
    const old = h.row.transcriptObject;
    await expect(h.log.write(h.db, 'run', { finish: async () => { throw new Error('rollback'); } })).rejects.toThrow('rollback');
    expect([...h.objects.keys()]).toEqual([old]);
    const put = h.store.put;
    h.store.put = async (key, body) => {
      h.store.put = put;
      await put(key, body);
      throw new Error('bucket unavailable');
    };
    await expect(h.append(note('not stored'))).rejects.toThrow('bucket unavailable');
    expect([...h.objects.keys()]).toEqual([old]);
    const tx = h.db.transaction;
    h.db.transaction = async callback => {
      await tx(callback);
      throw new Error('commit acknowledgement lost');
    };
    await expect(h.append(note('published'))).rejects.toThrow('commit acknowledgement lost');
    expect(await h.log.load(h.row)).toEqual([note('kept'), note('published')]);
  });
});

/** The subset of the generated run repository used by the dispatcher. */
function runDefinition(dialect: 'sqlite' | 'postgres'): OrmDefinition {
  const sqlite = dialect === 'sqlite';
  const ph = sqlite ? '?%d' : '$%d';
  const clause = `%s = ${ph}`;
  const names = ['id', 'status', 'input', 'reads', 'transcript', 'transcriptObject'];
  const columns = names.map(name => ({
    name, field: name, column: `"${name}"`, qualified: `agent_history."${name}"`,
    key: name === 'id', filter: ['eq', 'isNull'],
    ...(['input', 'transcript'].includes(name) ? (sqlite ? { jsonText: true } : { json: true }) : {}),
  }));
  const fields = columns.map(c => c.qualified).join(', ');
  return {
    dialect, defaultLimit: 100, historyActorCTE: '', clearHistoryActor: '',
    clauses: {
      eq: clause, set: clause, setNull: '%s = NULL', placeholder: ph, isNull: '%s IS NULL',
      where: ' WHERE ', and: ' AND ', or: ' OR ', group: '(%s)', limit: ' LIMIT %d',
    } as Clauses,
    tables: {
      runs: {
        name: 'AgentRun', table: 'agent_history', key: 'id', columns, tenantScoped: true,
        statements: {
          columns: fields, qualifiedColumns: fields,
          findOne: 'SELECT %s FROM agent_history%s%s LIMIT 1',
          findMany: 'SELECT %s FROM agent_history%s%s%s',
          updateMany: 'UPDATE agent_history SET %s%s',
        } as TableStatements,
      },
    },
  };
}

const dsn = process.env.SUPERSCHEMATIC_HTTP_RUNTIME_TEST_DATABASE_URL ?? '';
for (const dialect of ['sqlite', 'postgres'] as const) {
  test.skipIf(dialect === 'postgres' && !dsn)(`${dialect} binds JSON paths in tenant scope and conditionally publishes heads and counters`, async () => {
    const definition = runDefinition(dialect);
    const sqlite = dialect === 'sqlite' ? openSqlite(':memory:') : undefined;
    const pool = sqlite ? undefined : new pg.Pool({ connectionString: dsn, max: 1 });
    const jsonType = sqlite ? 'TEXT' : 'JSONB';
    const schema = `CREATE TEMP TABLE agent_history (
      id TEXT, tenant_id TEXT, status TEXT, input ${jsonType}, reads INTEGER, transcript ${jsonType}, "transcriptObject" TEXT
    );
    INSERT INTO agent_history VALUES
      ('other', 'beta', 'running', '{"threadId":"a"}', 0, NULL, NULL),
      ('run', 'alpha', 'running', '{"_conversation":{"threadId":"a"}}', 0, NULL, NULL),
      ('numeric', 'alpha', 'running', '{"threadId":1}', 0, NULL, NULL)`;
    try {
      if (sqlite) await sqlite.exec(schema.replaceAll('\n', ' '));
      else await pool!.query(schema);
      const base = sqlite ? sqliteOrm<any>(sqlite, definition) : ormOf<any>(pool!, definition);
      const db = base.inTenant(createTestTenantContext('alpha'));
      const thread = (value: string) => ({
        status: { eq: 'running' },
        anyOf: [
          { input: { [JSON_TEXT]: { path: ['threadId'], value } } },
          { input: { [JSON_TEXT]: { path: ['_conversation', 'threadId'], value } } },
        ],
      });
      expect((await db.runs.findMany(thread('a'), { count: false })).rows.map((r: Row) => r.id)).toEqual(['run']);
      expect(await db.runs.findOne(thread('1'))).toBeNull();
      expect(await db.runs.findOne(thread("a' OR '1'='1"))).toBeNull();
      await expect(db.runs.findOne({ input: { [JSON_TEXT]: { path: ['bad.key'], value: 'a' } } })).rejects.toThrow('invalid JSON string filter');

      const h = bucket();
      const current = () => db.runs.findOne({ id: { eq: 'run' } });
      const log = createTranscriptLog(h.store, 3, (tx = db) => tx.runs, entries => entries);
      const append = (text: string) => log.write(db, 'run', { change: { entries: [note(text)] }, update: row => ({ reads: row.reads + 1 }) });
      await Promise.all([append('a'), append('b')]);
      expect((await current()).transcript).toHaveLength(2);
      await Promise.all([append('c'), append('d')]);
      const run = await current();
      expect(run.reads).toBe(4);
      expect(run.transcript).toBeNull();
      expect((await log.load(run)).map(e => e.content).sort()).toEqual(['a', 'b', 'c', 'd']);
      expect(h.objects.size).toBe(2);
      await expect(log.write(db, 'run', { finish: async () => { throw new Error('failed transition'); } })).rejects.toThrow('failed transition');
      expect((await current()).transcriptObject).toBe(run.transcriptObject);
      expect(h.objects.size).toBe(2);
    } finally {
      sqlite?.close();
      await pool?.end();
    }
  });
}
