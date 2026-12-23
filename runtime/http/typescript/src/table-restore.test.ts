import { describe, expect, test } from 'bun:test';
import { HttpProblem, tableList, tableRestore, tableRestoreCheck, type RequestContext, type TableOperation } from './index';

/*
A restore's handler and a list of deleted rows (#1360), over a fake of the
repositories: the deleted row is read by its key with its deletedAt set, the
repository's restore writes it with the body's members, fenced on If-Match
or on the version it was read at, and the view is of the row as it is live.
The generated router runs them over the real repositories in tsrestgen's
pt_routes_runtime.test.ts.
*/

const columns = [
  { name: 'id', column: 'id', required: true, key: true },
  { name: 'name', column: '"name"', required: true },
  { name: 'state', column: '"state"' },
  { name: '_version', column: '_version', required: true },
  { name: 'deletedAt', column: 'deleted_at', audit: 'deletedAt' },
];

type Folder = { id: string; name: string; state: string; _version: number; deletedAt: Date | null };

/** The fake repositories: a Folder table of rows by key, whose calls it records. */
function fake(rows: Record<string, Folder>, def: Record<string, unknown> = { softDelete: true }) {
  const calls: unknown[][] = [];
  const repository = {
    def: { columns, ...def },
    async findOne(filter: any, options?: unknown) {
      calls.push(['findOne', filter, options]);
      const row = rows[filter.id.eq];
      return row && row.deletedAt !== null ? row : null;
    },
    async findPage(_filter: unknown, options: unknown) {
      calls.push(['findPage', options]);
      return { rows: Object.values(rows), next: null };
    },
    async restore(id: string, patch: object, options: unknown) {
      calls.push(['restore', id, patch, options]);
      return { ...rows[id]!, ...patch, deletedAt: null };
    },
  };
  const orm = { as: () => orm, withBehaviorCaller: () => orm, transaction: <T>(fn: (tx: Record<string, unknown>) => Promise<T>) => fn({ folder: repository }) };
  return { orm, calls };
}

const deleted = (): Record<string, Folder> => ({ a: { id: 'a', name: 'A', state: 'open', _version: 3, deletedAt: new Date(0) } });
const ctx = { principal: { subject: 'sam', permissions: [] }, serviceCaller: null } as unknown as RequestContext;
const matching = (version: string) => ({ ...ctx, headers: new Headers({ 'if-match': version }) }) as unknown as RequestContext;
const restore: TableOperation = { kind: 'restore', type: 'Folder', repository: 'folder', key: 'id', view: ['id', 'name', 'deletedAt'] };
const place: TableOperation = { ...restore, body: ['name', 'state'], transitions: { state: ((from: string, to: string) => from !== to && to !== 'gone') as never } };
const at = (id: string, input?: unknown) => ({ path: { id }, query: {}, input });
const refusal = (work: Promise<unknown>): Promise<HttpProblem> => work.then(() => Promise.reject(new Error('it was not refused')), error => error);

describe('tableRestore', () => {
  test('restores the deleted row of the key at the version it was read, and answers it live', async () => {
    const { orm, calls } = fake(deleted());
    expect(await tableRestore(orm, restore, ctx, at('a'))).toEqual({ id: 'a', name: 'A', deletedAt: null });
    expect(calls).toEqual([
      ['findOne', { id: { eq: 'a' }, deletedAt: { isNull: false } }, { includeDeleted: true }],
      ['restore', 'a', {}, { expectedVersion: 3 }],
    ]);
  });

  test('writes the members its body sets, and holds them to the columns and the state machines', async () => {
    const { orm, calls } = fake(deleted());
    expect(await tableRestore(orm, place, ctx, at('a', { name: 'B', other: 1 }))).toMatchObject({ name: 'B' });
    expect(calls.at(-1)).toEqual(['restore', 'a', { name: 'B' }, { expectedVersion: 3 }]);
    expect((await refusal(tableRestore(orm, place, ctx, at('a', { name: null })))).status).toBe(400);
    expect(await refusal(tableRestore(orm, place, ctx, at('a', { state: 'gone' })))).toMatchObject({ status: 409, message: 'Folder.state cannot move from open to gone' });
  });

  test('a key that holds no deleted row is 404, and nothing is written', async () => {
    const { orm, calls } = fake({ live: { ...deleted().a!, id: 'live', deletedAt: null } });
    for (const id of ['live', 'gone']) expect(await refusal(tableRestore(orm, restore, ctx, at(id)))).toMatchObject({ status: 404, message: 'Folder not found' });
    expect(calls.some(([method]) => method === 'restore')).toBe(false);
  });

  test('is fenced on If-Match', async () => {
    const { orm, calls } = fake(deleted());
    expect(await refusal(tableRestore(orm, restore, matching('"2"'), at('a')))).toMatchObject({ status: 409, message: 'Folder is at version 3, not 2' });
    await tableRestore(orm, restore, matching('"3"'), at('a'));
    expect(calls.filter(([method]) => method === 'restore')).toEqual([['restore', 'a', {}, { expectedVersion: 3 }]]);
  });

  test('its dry run refuses what the restore would, and writes nothing', async () => {
    const { orm, calls } = fake(deleted());
    await tableRestoreCheck(orm, place, ctx, at('a', { name: 'B' }));
    expect((await refusal(tableRestoreCheck(orm, place, ctx, at('gone', {})))).status).toBe(404);
    expect((await refusal(tableRestoreCheck(orm, place, ctx, at('a', { state: 'gone' })))).status).toBe(409);
    expect((await refusal(tableRestoreCheck(orm, restore, matching('9'), at('a')))).status).toBe(409);
    expect(calls.some(([method]) => method === 'restore')).toBe(false);
  });

  test('a table that keeps no deleted rows is the generator\'s error', async () => {
    const { orm } = fake(deleted(), {});
    await expect(tableRestore(orm, restore, ctx, at('a'))).rejects.toThrow('its table keeps no deleted rows');
  });
});

test('a list of deleted rows asks the repository for them alone', async () => {
  const { orm, calls } = fake(deleted());
  const list: TableOperation = { kind: 'list', type: 'Folder', repository: 'folder', view: ['id'], deleted: true };
  expect(await tableList(orm, list, ctx, { path: {}, query: {} }, { limit: 5 } as never)).toEqual({ items: [{ id: 'a' }], next: null });
  expect(calls).toEqual([['findPage', { limit: 5, deletedOnly: true }]]);
});
