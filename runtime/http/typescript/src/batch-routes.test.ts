import { describe, expect, test } from 'bun:test';
import { HttpProblem, batchCheck, batchOperation, conflict, forbidden, notFound, type BatchOperation, type RequestContext, type TableRequest } from './index';

/*
The handler of a generated router's batches (#819), over a fake whose
transactions keep or drop what was written in them. The generated router
runs it over the real repositories in tsrestgen's
batch_op_runtime.test.ts.
*/

/** Repositories whose transactions, nested as savepoints, keep their writes when they return and drop them when they throw. */
class Fake {
  readonly written: unknown[] = [];
  begun = 0;
  async transaction<T>(fn: (tx: Fake) => Promise<T>): Promise<T> {
    this.begun++;
    const tx = new Fake();
    const result = await fn(tx);
    this.written.push(...tx.written);
    return result;
  }
}

const update: BatchOperation = { operation: 'updateIssue', key: 'id' };
const context = (over: Partial<RequestContext> = {}): RequestContext =>
  ({ headers: new Headers(), requestId: 'r1', signal: new AbortController().signal, principal: null, ...over }) as unknown as RequestContext;
const ask = (ids: unknown[], onError?: string): TableRequest => ({ path: { teamId: 't' }, query: { q: 1 }, input: { ids, input: { title: 'x' }, ...(onError ? { onError } : {}) } }) as unknown as TableRequest;

/** A handler that writes its row in a savepoint of its own, and refuses the ids failures names. */
const writes =
  (failures: Record<string, () => unknown> = {}) =>
  (orm: object, row: TableRequest): Promise<unknown> =>
    (orm as Fake).transaction(async tx => {
      tx.written.push(row);
      const id = row.path.id as string;
      if (failures[id]) throw failures[id]();
      return { id };
    });

const failure = async (run: Promise<unknown>): Promise<any> => {
  try {
    await run;
  } catch (error) {
    return error;
  }
  throw new Error('nothing was thrown');
};

const databaseEnds = (code: string) => Object.assign(new Error('the database ended the transaction'), { code });

describe('batchOperation', () => {
  test('hands the operation a request of its own for each row, in one transaction', async () => {
    const orm = new Fake();
    const { results } = await batchOperation(orm, update, context(), ask(['a', 'b']), writes());
    expect(results).toEqual([
      { id: 'a', ok: true, value: { id: 'a' } },
      { id: 'b', ok: true, value: { id: 'b' } },
    ]);
    expect(orm.begun).toBe(1);
    expect(orm.written).toEqual([
      { path: { teamId: 't', id: 'a' }, query: {}, input: { title: 'x' } },
      { path: { teamId: 't', id: 'b' }, query: {}, input: { title: 'x' } },
    ]);
  });

  test("a refused row is the batch's problem, or its own row's", async () => {
    const refusals = { b: () => forbidden('not yours', { details: { needs: 'edit' } }), c: () => notFound('gone') };
    const orm = new Fake();
    const thrown = await failure(batchOperation(orm, update, context(), ask(['a', 'b', 'c']), writes(refusals)));
    expect(thrown).toBeInstanceOf(HttpProblem);
    expect([thrown.status, thrown.message, thrown.details]).toEqual([403, 'not yours', { needs: 'edit', batch: { id: 'b', index: 1 } }]);
    expect(orm.written).toEqual([]);
    const { results } = await batchOperation(orm, update, context(), ask(['a', 'b', 'c'], 'continue'), writes(refusals));
    expect(results[1]).toEqual({ id: 'b', ok: false, problem: { status: 403, title: 'Forbidden', detail: 'not yours', code: 'forbidden', details: { needs: 'edit' } } });
    expect(results[2]).toEqual({ id: 'c', ok: false, problem: { status: 404, title: 'Not Found', detail: 'gone', code: 'not_found' } });
    expect(orm.written.length).toBe(1);
  });

  test('details that are no object keep their place beside the row', async () => {
    const thrown = await failure(batchOperation(new Fake(), update, context(), ask(['a']), writes({ a: () => conflict('moved', { details: ['x'] }) })));
    expect(thrown.details).toEqual({ details: ['x'], batch: { id: 'a', index: 0 } });
  });

  test("a failure of the server's rolls a batch back, whatever onError says", async () => {
    for (const thrown of [new Error('no connection'), new HttpProblem(503, 'busy', { code: 'busy' })]) {
      const orm = new Fake();
      expect(await failure(batchOperation(orm, update, context(), ask(['a', 'b'], 'continue'), writes({ b: () => thrown })))).toBe(thrown);
      expect(orm.written).toEqual([]);
    }
  });

  test('a batch the database ends runs again, and is busy when it ends it each time', async () => {
    for (const code of ['40P01', '40001']) {
      let failures = 2;
      const orm = new Fake();
      const once = writes({ b: () => (failures-- > 0 ? new Error('query failed', { cause: databaseEnds(code) }) : conflict('kept')) });
      const { results } = await batchOperation(orm, update, context(), ask(['a', 'b'], 'continue'), once);
      expect([orm.begun, results.map(row => row.ok), orm.written.length]).toEqual([3, [true, false], 1]);
    }
    const orm = new Fake();
    const thrown = await failure(batchOperation(orm, update, context(), ask(['a']), writes({ a: () => databaseEnds('40P01') })));
    expect([thrown.status, thrown.code, orm.begun, orm.written]).toEqual([503, 'busy', 5, []]);
  });

  test('a batch stops between rows once its caller is gone, and keeps nothing', async () => {
    const gone = new AbortController();
    const orm = new Fake();
    const run = writes();
    const thrown = await failure(
      batchOperation(orm, update, context({ signal: gone.signal }), ask(['a', 'b', 'c']), async (tx, row) => {
        gone.abort();
        return run(tx, row);
      })
    );
    expect([thrown.status, orm.written]).toEqual([504, []]);
  });

  test('an operation with no transaction of its own gets a savepoint for each row', async () => {
    const orm = new Fake();
    const { results } = await batchOperation(orm, { ...update, savepoint: true }, context(), ask(['a', 'b'], 'continue'), async (tx, row) => {
      (tx as Fake).written.push(row.path.id);
      if (row.path.id === 'a') throw conflict('no');
    });
    expect([results.map(row => row.ok), orm.written]).toEqual([[false, true], ['b']]);
  });

  test('two spellings of one UUID are one row, and If-Match names one', async () => {
    const id = '00000000-0000-4000-8000-0000000000ab';
    const twice = await failure(batchOperation(new Fake(), update, context(), ask([id, id.toUpperCase()]), writes()));
    expect([twice.status, twice.extensions]).toEqual([400, { errors: { 'ids[1]': [{ validator: 'unique', message: 'names the row ids[0] names' }] } }]);
    const fenced = context({ headers: new Headers({ 'if-match': '"2"' }) });
    expect((await failure(batchOperation(new Fake(), update, fenced, ask(['a']), writes()))).status).toBe(400);
  });

  test('a database with no transactions refuses a batch', async () => {
    const orm = Object.assign(new Fake(), { [Symbol.for('superschematic.orm.noTransactions')]: 'D1 runs none (D182)' });
    const thrown = await failure(batchOperation(orm, update, context(), ask(['a']), writes()));
    expect([thrown.status, thrown.message]).toEqual([501, 'A batch runs in one transaction, and D1 runs none (D182)']);
  });
});

describe('batchCheck', () => {
  const refuses = async (_orm: object, row: TableRequest): Promise<void> => {
    if (row.path.id === 'b') throw notFound('gone');
  };
  test('refuses what an aborting batch would, and no row of one that continues', async () => {
    const orm = new Fake();
    await batchCheck(orm, update, context(), ask(['a']), refuses);
    expect((await failure(batchCheck(orm, update, context(), ask(['a', 'b']), refuses))).details).toEqual({ batch: { id: 'b', index: 1 } });
    await batchCheck(orm, update, context(), ask(['a', 'b'], 'continue'), refuses);
    expect((await failure(batchCheck(orm, update, context(), ask(['a', 'a'], 'continue'), refuses))).status).toBe(400);
    expect(orm.begun).toBe(0);
  });
});
