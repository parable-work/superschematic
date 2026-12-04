import { describe, expect, test } from 'bun:test';
import { SEAT } from './row-rule.js';
import {
  HttpProblem,
  SecretValue,
  decodeCursor,
  encodeCursor,
  problemBody,
  refusedCursor,
  tableCreate,
  tableDelete,
  tableDeleteCheck,
  tableFilter,
  tableList,
  tableMergeCheck,
  tableRead,
  tableUpdate,
  tableUpdateCheck,
  type RequestContext,
  type TableOperation,
  type TableRequest,
} from './index';

/*
The handlers of a generated router's table operations (D106), over a fake
of the repositories: what each kind reads and writes of its repository,
the mapping of a request's filter onto the repository's, and the problem
each error of the transaction is answered with. The generated router runs
them over the real repositories on Postgres in tsrestgen's
table_operations_runtime.test.ts.
*/

/** The columns of the tables the fake repositories hold, as a table's definition lists them. */
const issueColumns = [
  { name: 'id', column: 'id', required: true },
  { name: 'teamId', column: 'team_id', required: true, relation: 'Team' },
  { name: 'title', column: 'title', required: true },
  { name: 'body', column: 'body' },
  { name: 'assigneeId', column: 'assignee_id', relation: 'Member' },
  { name: 'secret', column: 'secret' },
  { name: 'deletedAt', column: 'deleted_at' },
];
const teamColumns = [
  { name: 'id', column: 'id', required: true },
  { name: 'key', column: '"key"', required: true },
  { name: 'name', column: '"name"', required: true },
];

type Call = readonly [method: string, ...args: unknown[]];

/** A fake of the repositories: one repository under member, whose methods answer what answers gives and record their calls. */
function fake(
  member: string,
  columns: unknown,
  answers: Partial<Record<'findOne' | 'findPage' | 'createOne' | 'updateOne' | 'deleteOne', (...args: any[]) => unknown>> = {},
  extraDef: Record<string, unknown> = {}
) {
  const calls: Call[] = [];
  const state: { actors: unknown[]; callers: unknown[]; transactions: number; failed?: unknown; open: boolean } = { actors: [], callers: [], transactions: 0, open: false };
  const method =
    (name: keyof typeof answers) =>
    async (...args: unknown[]) => {
      if (!state.open) throw new Error(`${name} ran outside the transaction`);
      calls.push([name, ...args]);
      const answer = answers[name];
      if (!answer) throw new Error(`the handler called ${name}, which the test did not expect`);
      return answer(...args);
    };
  const repository = {
    def: { columns, ...extraDef },
    findOne: method('findOne'),
    findPage: method('findPage'),
    createOne: method('createOne'),
    updateOne: method('updateOne'),
    deleteOne: method('deleteOne'),
  };
  const orm = {
    as(principal: unknown) {
      state.actors.push(principal);
      return orm;
    },
    withBehaviorCaller(caller: unknown) {
      state.callers.push(caller);
      return orm;
    },
    async transaction<T>(fn: (tx: Record<string, unknown>) => Promise<T>): Promise<T> {
      state.transactions++;
      state.open = true;
      try {
        return await fn({ [member]: repository });
      } catch (error) {
        // The transaction rolls back, and throws what its work threw.
        state.failed = error;
        throw error;
      } finally {
        state.open = false;
      }
    },
  };
  return { orm, calls, state };
}

const ctx = { principal: { subject: 'sam', permissions: ['issues.write', 'issues.read', 'issues.write'] }, serviceCaller: null } as unknown as RequestContext;
const request = (path: Record<string, unknown> = {}, input?: unknown, query: Record<string, unknown> = {}): TableRequest => ({ path, query, input });

const issueView = ['id', 'teamId', 'title', 'body', 'assigneeId'] as const;
const read: TableOperation = { kind: 'read', type: 'Issue', repository: 'issue', key: 'id', view: issueView };
const list: TableOperation = { kind: 'list', type: 'Issue', repository: 'issue', parents: ['teamId'], view: issueView, search: 'q' };
const create: TableOperation = { kind: 'create', type: 'Issue', repository: 'issue', parents: ['teamId'], view: issueView, body: ['title', 'body', 'assigneeId'] };
const update: TableOperation = { kind: 'update', type: 'Issue', repository: 'issue', key: 'id', view: issueView, body: ['title', 'body', 'assigneeId'] };
const remove: TableOperation = { kind: 'delete', type: 'Issue', repository: 'issue', key: 'id', parents: ['teamId'], view: issueView };
const createTeam: TableOperation = { kind: 'create', type: 'Team', repository: 'team', view: ['id', 'key', 'name'], body: ['key', 'name'] };

const row = { id: 'i1', teamId: 't1', title: 'Crash on save', body: null, assigneeId: 'm1', secret: 's3cret', deletedAt: null, createdBy: 'sam' };
const view = { id: 'i1', teamId: 't1', title: 'Crash on save', body: null, assigneeId: 'm1' };

/** The problem a handler's refusal is, as the route writes it. */
async function problemOf(run: Promise<unknown>) {
  try {
    await run;
  } catch (error) {
    expect(error).toBeInstanceOf(HttpProblem);
    const { status, code, detail, details, errors } = problemBody(error as HttpProblem, 'req-1') as Record<string, unknown>;
    return { status, code, detail, ...(details !== undefined ? { details } : {}), ...(errors !== undefined ? { errors } : {}) };
  }
  throw new Error('expected a refusal');
}

/** A Postgres error as pg's DatabaseError carries it. */
function pgError(code: string, fields: Record<string, string> = {}): Error {
  return Object.assign(new Error(`driver text: relation "issue" violates ${fields.constraint ?? 'a constraint'}`), { code, severity: 'ERROR', ...fields });
}

describe('a read', () => {
  test('answers the view of the live row its key names, in one transaction, as the behaviors’ caller', async () => {
    const { orm, calls, state } = fake('issue', issueColumns, { findOne: () => row });
    expect(await tableRead(orm, read, ctx, request({ id: 'i1' }))).toEqual(view);
    expect(calls).toEqual([['findOne', { id: { eq: 'i1' } }]]);
    expect(state.transactions).toBe(1);
    // The repositories act as the route's principal, and their behaviors
    // run as it with its permissions, each once.
    expect(state.actors).toEqual([ctx.principal]);
    expect(state.callers).toEqual([{ subject: 'sam', permissions: ['issues.write', 'issues.read'] }]);
  });

  test('the view holds its members alone, in its order, a @decrypted one opened', async () => {
    const secret: TableOperation = { ...read, view: ['title', 'secret', 'id'], decrypted: ['secret'] };
    const { orm } = fake('issue', issueColumns, { findOne: () => ({ ...row, secret: new SecretValue('s3cret') }) });
    const answered = (await tableRead(orm, secret, ctx, request({ id: 'i1' }))) as Record<string, unknown>;
    expect(answered).toEqual({ title: 'Crash on save', secret: 's3cret', id: 'i1' });
    expect(Object.keys(answered)).toEqual(['title', 'secret', 'id']);
    expect(JSON.stringify(answered)).not.toContain('createdBy');
  });

  test('keeps to the path’s parents, and a key that holds no such row is 404 not_found', async () => {
    const under: TableOperation = { ...read, parents: ['teamId'] };
    const { orm, calls } = fake('issue', issueColumns, { findOne: () => null });
    expect(await problemOf(tableRead(orm, under, ctx, request({ id: 'i1', teamId: 't2' })))).toEqual({
      status: 404,
      code: 'not_found',
      detail: 'Issue not found',
    });
    expect(calls).toEqual([['findOne', { teamId: { eq: 't2' }, id: { eq: 'i1' } }]]);
  });

  test('a principal whose subject is no id acts as no one, and its behaviors still run as it', async () => {
    const { orm, state } = fake('issue', issueColumns, { findOne: () => row });
    const service = { principal: { subject: 'billing-worker', permissions: ['issues.read'] }, serviceCaller: null } as unknown as RequestContext;
    expect(await tableRead(orm, read, service, request({ id: 'i1' }))).toEqual(view);
    expect(state.actors).toEqual([null]);
    expect(state.callers).toEqual([{ subject: 'billing-worker', permissions: ['issues.read'] }]);
  });

  test('a public route’s caller is no one', async () => {
    const { orm, state } = fake('issue', issueColumns, { findOne: () => row });
    await tableRead(orm, read, { principal: null, serviceCaller: null } as unknown as RequestContext, request({ id: 'i1' }));
    expect(state.actors).toEqual([null]);
    expect(state.callers).toEqual([{ subject: '' }]);
  });
});

describe('a request’s filter as the repository’s', () => {
  test('each member is the row’s, its operators as they are', () => {
    const made = new Date('2026-01-01T00:00:00Z');
    expect(
      tableFilter({
        status: { eq: 'open', in: ['open', 'done'], ne: 'done', notIn: ['done', 'started'] },
        priority: { gt: 1, gte: 2, lt: 8, lte: 9, notIn: [3] },
        createdAt: { gte: made },
        dueOn: { isNull: true, lt: '2026-03-01' },
        assigneeId: { isNull: false, ne: 'm1' },
      })
    ).toEqual({
      status: { eq: 'open', in: ['open', 'done'], ne: 'done', notIn: ['done', 'started'] },
      priority: { gt: 1, gte: 2, lt: 8, lte: 9, notIn: [3] },
      createdAt: { gte: made },
      dueOn: { isNull: true, lt: '2026-03-01' },
      assigneeId: { isNull: false, ne: 'm1' },
    });
    expect(tableFilter({})).toEqual({});
  });

  test('contains is the repository’s ilike, with what a pattern reads otherwise escaped', () => {
    expect(tableFilter({ title: { contains: 'crash' } })).toEqual({ title: { ilike: 'crash' } });
    expect(tableFilter({ title: { contains: '100%_done\\now', eq: 'x' } })).toEqual({ title: { eq: 'x', ilike: '100\\%\\_done\\\\now' } });
    expect('contains' in tableFilter({ title: { contains: 'a' } }).title!).toBe(false);
  });
});

describe('a list', () => {
  const rows = [row, { ...row, id: 'i2', title: 'Second' }];

  test('pages through findPage: the parents, the filter, the search, the limit, the sort and the cursor', async () => {
    const { orm, calls } = fake('issue', issueColumns, { findPage: () => ({ rows, next: { id: 'i2' } }) });
    const page = await tableList(
      orm,
      list,
      ctx,
      request({ teamId: 't1' }, undefined, { q: 'crash save' }),
      { cursor: encodeCursor({ id: 'i0' }), limit: 2, sort: { field: 'title', desc: true } },
      { title: { contains: '50%' }, assigneeId: { isNull: true } }
    );
    expect(calls).toEqual([
      [
        'findPage',
        { title: { ilike: '50\\%' }, assigneeId: { isNull: true }, searchText: 'crash save', allOf: [{ teamId: { eq: 't1' } }] },
        { limit: 2, sort: { field: 'title', desc: true }, after: { id: 'i0' } },
      ],
    ]);
    expect(page).toEqual({ items: [view, { ...view, id: 'i2', title: 'Second' }], next: encodeCursor({ id: 'i2' }) });
    expect(decodeCursor<unknown>(page.next!)).toEqual({ id: 'i2' });
  });

  test('a filter’s path is a filter through the relations it steps through, its negations through not (#811)', async () => {
    const withPaths: TableOperation = { ...list, search: undefined, paths: { teamKey: 'team.key', assigneeName: 'assignee.name', commentBody: 'comments.body' } };
    const memberColumns = [
      { name: 'id', column: 'id', required: true, filter: ['eq'] },
      { name: 'name', column: 'name', filter: ['eq', 'ne', 'in', 'notIn', 'ilike', 'isNull'] },
    ];
    const commentColumns = [
      { name: 'id', column: 'id', required: true, filter: ['eq'] },
      { name: 'body', column: 'body', required: true, filter: ['eq', 'ne', 'in', 'notIn', 'ilike'] },
    ];
    const { orm, calls } = fake(
      'issue',
      issueColumns,
      { findPage: () => ({ rows: [], next: null }) },
      {
        relations: [
          { field: 'team', target: 'Team' },
          { field: 'assignee', target: 'Member' },
        ],
        many: [{ name: 'comments', target: 'Comment' }],
      }
    );
    const peers = {
      Team: { def: { columns: teamColumns.map(column => ({ ...column, filter: ['eq', 'ilike'] })) } },
      Member: { def: { columns: memberColumns } },
      Comment: { def: { columns: commentColumns } },
    };
    const transaction = orm.transaction.bind(orm);
    orm.transaction = fn =>
      transaction(tx => {
        Object.assign(tx.issue as object, { peers });
        return fn(tx);
      });
    await tableList(orm, withPaths, ctx, request({ teamId: 't1' }), { limit: 2 }, {
      title: { eq: 'Crash' },
      teamKey: { eq: 'core', contains: 'co_' },
      assigneeName: { ne: 'Lin', notIn: ['Max'], isNull: true },
      commentBody: { in: ['a', 'b'], isNull: false },
    });
    expect(calls).toEqual([
      [
        'findPage',
        {
          title: { eq: 'Crash' },
          allOf: [
            { team: { key: { eq: 'core', ilike: 'co\\_' } } },
            { not: { assignee: { name: { eq: 'Lin' } } } },
            { not: { assignee: { name: { in: ['Max'] } } } },
            { not: { assignee: { name: { isNull: false } } } },
            { comments: { body: { in: ['a', 'b'] } } },
            { comments: {} },
            { teamId: { eq: 't1' } },
          ],
        },
        { limit: 2 },
      ],
    ]);
    // A filter's groups (#816) are an anyOf of the allOf, each group its
    // fields and its paths, beside the members outside them.
    calls.length = 0;
    await tableList(orm, withPaths, ctx, request({ teamId: 't1' }), { limit: 2 }, {
      title: { eq: 'Crash' },
      or: [{ assigneeId: { eq: 'm1' } }, { status: { ne: 'done' }, assigneeName: { ne: 'Lin' } }, { commentBody: { contains: 'x' } }],
    });
    expect(calls).toEqual([
      [
        'findPage',
        {
          title: { eq: 'Crash' },
          allOf: [
            {
              anyOf: [
                { assigneeId: { eq: 'm1' } },
                { status: { ne: 'done' }, allOf: [{ not: { assignee: { name: { eq: 'Lin' } } } }] },
                { allOf: [{ comments: { body: { ilike: 'x' } } }] },
              ],
            },
            { teamId: { eq: 't1' } },
          ],
        },
        { limit: 2 },
      ],
    ]);
    // A step the repositories do not reach is the generator's error.
    const broken: TableOperation = { ...withPaths, paths: { teamKey: 'squad.key' } };
    await expect(tableList(orm, broken, ctx, request({ teamId: 't1' }), { limit: 2 }, { teamKey: { eq: 'core' } })).rejects.toThrow(
      'the filter teamKey of Issue names squad.key, whose step squad is no relation its repositories reach'
    );
  });

  test('passes multi-field sort terms through to findPage in order', async () => {
    const { orm, calls } = fake('issue', issueColumns, { findPage: () => ({ rows, next: null }) });
    await tableList(
      orm,
      list,
      ctx,
      request({ teamId: 't1' }),
      {
        limit: 2,
        sort: {
          field: 'title',
          desc: true,
          terms: [
            { field: 'title', desc: true },
            { field: 'id', desc: false },
          ],
        },
      }
    );
    expect(calls).toEqual([
      [
        'findPage',
        { allOf: [{ teamId: { eq: 't1' } }] },
        {
          limit: 2,
          sort: [
            { field: 'title', desc: true },
            { field: 'id', desc: false },
          ],
        },
      ],
    ]);
  });

  test('without a sort, a cursor, a filter, a search or a parent it asks for the first page of every row', async () => {
    const plain: TableOperation = { kind: 'list', type: 'Team', repository: 'team', view: ['id', 'key'] };
    const { orm, calls } = fake('team', teamColumns, { findPage: () => ({ rows: [{ id: 't1', key: 'core', name: 'Core' }], next: null }) });
    expect(await tableList(orm, plain, ctx, request(), { limit: 20 })).toEqual({ items: [{ id: 't1', key: 'core' }], next: null });
    expect(calls).toEqual([['findPage', {}, { limit: 20 }]]);
  });

  test('a search of no text searches nothing', async () => {
    for (const q of [undefined, '']) {
      const { orm, calls } = fake('issue', issueColumns, { findPage: () => ({ rows: [], next: null }) });
      await tableList(orm, list, ctx, request({ teamId: 't1' }, undefined, q === undefined ? {} : { q }), { limit: 2 });
      expect(calls[0]![1]).toEqual({ allOf: [{ teamId: { eq: 't1' } }] });
    }
  });

  test('the parents hold beside a filter of the same member', async () => {
    const { orm, calls } = fake('issue', issueColumns, { findPage: () => ({ rows: [], next: null }) });
    await tableList(orm, list, ctx, request({ teamId: 't1' }), { limit: 2 }, { teamId: { eq: 't2' } });
    expect(calls[0]![1]).toEqual({ teamId: { eq: 't2' }, allOf: [{ teamId: { eq: 't1' } }] });
  });

  test('a cursor that is no page key, or names no row of the order, is the refused-cursor 400', async () => {
    const refused = problemBody(refusedCursor(), 'req-1');
    const want = { status: 400, code: refused.code, detail: refused.detail, details: refused.details };
    for (const key of ['green', 7, ['i1']]) {
      const { orm, calls } = fake('issue', issueColumns, { findPage: () => ({ rows: [], next: null }) });
      expect(await problemOf(tableList(orm, list, ctx, request({ teamId: 't1' }), { cursor: encodeCursor(key), limit: 2 }))).toEqual(want);
      expect(calls).toEqual([]);
    }
    // The repositories' PageKeyError, by its name.
    const gone = Object.assign(new Error('no Issue row has the key’s id'), { name: 'PageKeyError' });
    const { orm } = fake('issue', issueColumns, {
      findPage: () => {
        throw gone;
      },
    });
    expect(await problemOf(tableList(orm, list, ctx, request({ teamId: 't1' }), { cursor: encodeCursor({ id: 'i9' }), limit: 2 }))).toEqual(want);
  });
});

describe('a create', () => {
  test('sets the body’s members, one absent or null left unset, and each parent from the path', async () => {
    const { orm, calls } = fake('issue', issueColumns, { createOne: () => row });
    const body = { title: 'Crash on save', body: null, extra: 'not a member' };
    expect(await tableCreate(orm, create, ctx, request({ teamId: 't1' }, body))).toEqual(view);
    expect(calls).toEqual([['createOne', { title: 'Crash on save', teamId: 't1' }]]);
  });

  test('a unique key another row holds is 409 conflict, naming the key’s members and none of the driver’s words', async () => {
    for (const [detail, want] of [
      ['Key (key)=(core) already exists.', 'Team with that key already exists'],
      ['Key ("key", name)=(core, Core) already exists.', 'Team with that key and name already exists'],
      ['Schlüssel »(key)=(core)« existiert bereits.', 'Team with that key already exists'],
      // A key over an expression, and a violation that lists nothing.
      ['Key (lower(name::text))=(core) already exists.', 'Team conflicts with an existing row'],
      [undefined, 'Team conflicts with an existing row'],
    ] as const) {
      const failure = pgError('23505', { constraint: 'team_key_key', table: 'team', ...(detail === undefined ? {} : { detail }) });
      const { orm, state } = fake('team', teamColumns, {
        createOne: () => {
          throw failure;
        },
      });
      const problem = await problemOf(tableCreate(orm, createTeam, ctx, request({}, { key: 'core', name: 'Core' })));
      expect(problem).toEqual({ status: 409, code: 'conflict', detail: want });
      expect(JSON.stringify(problem)).not.toContain('driver text');
      // The transaction threw the driver's error, and the handler mapped it after.
      expect(state.failed).toBe(failure);
    }
  });

  test('a relation’s key that names no row is 400 at the member, and a parent’s is 404', async () => {
    const failing = (detail: string) =>
      fake('issue', issueColumns, {
        createOne: () => {
          throw pgError('23503', { constraint: 'fk_issue_x', table: 'issue', detail });
        },
      }).orm;
    expect(
      await problemOf(tableCreate(failing('Key (assignee_id)=(6f9619ff-8b86-4d01-b42d-00cf4fc964ff) is not present in table "member".'), create, ctx, request({ teamId: 't1' }, { title: 'x', assigneeId: 'm9' })))
    ).toEqual({
      status: 400,
      code: 'bad_request',
      detail: 'Request body does not match the declared input',
      details: { location: 'body', reason: 'validation failed' },
      errors: { assigneeId: [{ validator: 'reference', message: 'names no Member' }] },
    });
    expect(await problemOf(tableCreate(failing('Key (team_id)=(6f9619ff-8b86-4d01-b42d-00cf4fc964ff) is not present in table "team".'), create, ctx, request({ teamId: 't9' }, { title: 'x' })))).toEqual({
      status: 404,
      code: 'not_found',
      detail: 'Team not found',
    });
  });

  test('a write that stamps its caller and has none is 401 unauthorized', async () => {
    const { orm } = fake('issue', issueColumns, {
      createOne: () => {
        throw Object.assign(new Error('no acting user: the write stamps who made it'), { name: 'NoUserError' });
      },
    });
    expect(await problemOf(tableCreate(orm, create, ctx, request({ teamId: 't1' }, { title: 'x' })))).toEqual({
      status: 401,
      code: 'unauthorized',
      detail: 'Authentication required',
    });
  });
});

describe('an update', () => {
  test('sets the members the body sets: one left out leaves its column, and null clears one that may be null', async () => {
    const written = { ...row, title: 'Renamed', assigneeId: null };
    const { orm, calls } = fake('issue', issueColumns, { findOne: () => row, updateOne: () => written });
    expect(await tableUpdate(orm, update, ctx, request({ id: 'i1' }, { title: 'Renamed', assigneeId: null }))).toEqual({ ...view, title: 'Renamed', assigneeId: null });
    expect(calls).toEqual([
      ['findOne', { id: { eq: 'i1' } }],
      ['updateOne', 'i1', { title: 'Renamed', assigneeId: null }],
    ]);
  });

  test('null on a column that takes none is 400 at the member, and nothing is written', async () => {
    const { orm, calls } = fake('issue', issueColumns, { findOne: () => row });
    expect(await problemOf(tableUpdate(orm, update, ctx, request({ id: 'i1' }, { body: 'kept', title: null })))).toEqual({
      status: 400,
      code: 'bad_request',
      detail: 'Request body does not match the declared input',
      details: { location: 'body', reason: 'validation failed' },
      errors: { title: [{ validator: 'required', message: 'required field' }] },
    });
    expect(calls.map(call => call[0])).toEqual(['findOne']);
    // The database's own refusal of one, should the definition not say, is the same answer.
    const { orm: unsaid } = fake('issue', [{ name: 'title', column: 'title' }], {
      findOne: () => row,
      updateOne: () => {
        throw pgError('23502', { column: 'title', table: 'issue' });
      },
    });
    expect((await problemOf(tableUpdate(unsaid, update, ctx, request({ id: 'i1' }, { title: null })))).errors).toEqual({
      title: [{ validator: 'required', message: 'required field' }],
    });
  });

  test('a body that sets no member writes nothing and answers the row', async () => {
    for (const body of [{}, { extra: 1 }, { title: undefined }]) {
      const { orm, calls } = fake('issue', issueColumns, { findOne: () => row });
      expect(await tableUpdate(orm, update, ctx, request({ id: 'i1' }, body))).toEqual(view);
      expect(calls.map(call => call[0])).toEqual(['findOne']);
    }
  });

  test('a key that holds no live row is 404, before the body is read', async () => {
    const { orm, calls } = fake('issue', issueColumns, { findOne: () => null });
    expect(await problemOf(tableUpdate(orm, update, ctx, request({ id: 'i9' }, { title: null })))).toEqual({ status: 404, code: 'not_found', detail: 'Issue not found' });
    expect(calls.map(call => call[0])).toEqual(['findOne']);
    // A row that went between the read and the write: the repositories' NotFoundError, by its name.
    const { orm: gone } = fake('issue', issueColumns, {
      findOne: () => row,
      updateOne: () => {
        throw Object.assign(new Error('record not found'), { name: 'NotFoundError' });
      },
    });
    expect(await problemOf(tableUpdate(gone, update, ctx, request({ id: 'i1' }, { title: 'x' })))).toEqual({ status: 404, code: 'not_found', detail: 'Issue not found' });
  });

  test('a relation’s key that names no row is 400 at the member, whatever wraps the driver’s error', async () => {
    const { orm } = fake('issue', issueColumns, {
      findOne: () => row,
      updateOne: () => {
        throw new Error('orm: the update failed', { cause: pgError('23503', { detail: 'Key (assignee_id)=(x) is not present in table "member".' }) });
      },
    });
    expect((await problemOf(tableUpdate(orm, update, ctx, request({ id: 'i1' }, { assigneeId: 'm9' })))).errors).toEqual({
      assigneeId: [{ validator: 'reference', message: 'names no Member' }],
    });
  });
});

describe('a delete', () => {
  test('deletes the live row under its key and parents through deleteOne, and answers its view as it was', async () => {
    const { orm, calls } = fake('issue', issueColumns, { findOne: () => row, deleteOne: () => undefined });
    expect(await tableDelete(orm, remove, ctx, request({ id: 'i1', teamId: 't1' }))).toEqual(view);
    expect(calls).toEqual([
      ['findOne', { teamId: { eq: 't1' }, id: { eq: 'i1' } }],
      ['deleteOne', 'i1'],
    ]);
  });

  test('a row another table still references is 409 conflict, with none of the driver’s words', async () => {
    const referenced = pgError('23503', { constraint: 'fk_comment_issue', table: 'comment', detail: 'Key (id)=(x) is still referenced from table "comment".' });
    const { orm, state } = fake('issue', issueColumns, {
      findOne: () => row,
      deleteOne: () => {
        throw referenced;
      },
    });
    const problem = await problemOf(tableDelete(orm, remove, ctx, request({ id: 'i1', teamId: 't1' })));
    expect(problem).toEqual({ status: 409, code: 'conflict', detail: 'Issue is still referenced' });
    expect(JSON.stringify(problem)).not.toContain('comment');
    expect(state.failed).toBe(referenced);
  });

  test('a row under another parent is 404, and nothing is deleted', async () => {
    const { orm, calls } = fake('issue', issueColumns, { findOne: () => null });
    expect((await problemOf(tableDelete(orm, remove, ctx, request({ id: 'i1', teamId: 't2' })))).status).toBe(404);
    expect(calls.map(call => call[0])).toEqual(['findOne']);
  });
});

describe('a row rule', () => {
  // A note is its author's and whoever it is shared with: userId and
  // sharedWith hold UUIDs, owner holds text, createdBy is the audit field.
  const noteColumns = [
    { name: 'id', column: 'id', required: true, uuid: true, filter: ['eq', 'in'] },
    { name: 'userId', column: 'user_id', required: true, uuid: true, relation: 'User', filter: ['eq', 'in'] },
    { name: 'sharedWith', column: 'shared_with', uuid: true, filter: ['eq', 'in', 'isNull'] },
    { name: 'owner', column: '"owner"', filter: ['eq', 'in', 'ilike'] },
    { name: 'text', column: '"text"', required: true },
    { name: 'createdBy', column: 'created_by', uuid: true, audit: 'createdBy', filter: ['eq', 'in'] },
  ];
  const noteView = ['id', 'userId', 'text'] as const;
  const mine = { by: ['userId', 'sharedWith', 'createdBy'], overridePermission: 'notes.admin' } as const;
  const readNote: TableOperation = { kind: 'read', type: 'Note', repository: 'note', key: 'id', view: noteView, ...mine };
  const listNotes: TableOperation = { kind: 'list', type: 'Note', repository: 'note', view: noteView, ...mine };
  const createNote: TableOperation = { kind: 'create', type: 'Note', repository: 'note', view: noteView, body: ['text'], ...mine };
  const updateNote: TableOperation = { kind: 'update', type: 'Note', repository: 'note', key: 'id', view: noteView, body: ['text'], ...mine };
  const removeNote: TableOperation = { kind: 'delete', type: 'Note', repository: 'note', key: 'id', view: noteView, ...mine };
  const caller = (subject: string, permissions: string[] = ['notes.write']) => ({ principal: { subject, permissions }, serviceCaller: null }) as unknown as RequestContext;
  const sam = '5wbwf6yUxVBcr48AMbz9cb';
  const note = { id: 'n1', userId: sam, sharedWith: null, owner: 'sam', text: 'Mine', createdBy: sam };
  const reach = { anyOf: [{ userId: { eq: sam } }, { sharedWith: { eq: sam } }, { createdBy: { eq: sam } }] };

  test('a read, an update and a delete reach the rows that name the caller, and any other is 404', async () => {
    for (const [run, operation] of [
      [tableRead, readNote],
      [tableUpdate, updateNote],
      [tableDelete, removeNote],
    ] as const) {
      const { orm, calls } = fake('note', noteColumns, { findOne: () => null });
      expect(await problemOf(run(orm, operation, caller(sam), request({ id: 'n1' }, { text: 'Theirs' })))).toEqual({ status: 404, code: 'not_found', detail: 'Note not found' });
      // The rule holds beside the key, and nothing is written.
      expect(calls).toEqual([['findOne', { id: { eq: 'n1' }, allOf: [reach] }]]);
    }
    const { orm } = fake('note', noteColumns, { findOne: () => note });
    expect(await tableRead(orm, readNote, caller(sam), request({ id: 'n1' }))).toEqual({ id: 'n1', userId: sam, text: 'Mine' });
  });

  test('a list keeps to them, beside the parents and whatever the filter says', async () => {
    const under: TableOperation = { ...listNotes, parents: ['teamId'] };
    const { orm, calls } = fake('note', noteColumns, { findPage: () => ({ rows: [note], next: null }) });
    await tableList(orm, under, caller(sam), request({ teamId: 't1' }), { limit: 5 }, { userId: { eq: 'someone-else' } });
    expect(calls[0]![1]).toEqual({ userId: { eq: 'someone-else' }, allOf: [{ teamId: { eq: 't1' } }, reach] });
  });

  test('the holder of the override permission reaches every row, by a grant that covers it', async () => {
    for (const granted of ['notes.admin', 'notes']) {
      const { orm, calls } = fake('note', noteColumns, { findOne: () => note, findPage: () => ({ rows: [note], next: null }) });
      await tableRead(orm, readNote, caller(sam, [granted]), request({ id: 'n1' }));
      await tableList(orm, listNotes, caller(sam, [granted]), request(), { limit: 5 });
      expect(calls).toEqual([
        ['findOne', { id: { eq: 'n1' } }],
        ['findPage', {}, { limit: 5 }],
      ]);
    }
    // A rule without one holds for every caller, and so does one whose permission the caller's do not cover.
    const strict: TableOperation = { ...readNote, overridePermission: undefined };
    const { orm, calls } = fake('note', noteColumns, { findOne: () => note });
    await tableRead(orm, strict, caller(sam, ['notes']), request({ id: 'n1' }));
    await tableRead(orm, readNote, caller(sam, ['notes.administer', 'note']), request({ id: 'n1' }));
    const held = ['findOne', { id: { eq: 'n1' }, allOf: [reach] }];
    expect(calls).toEqual([held, held]);
  });

  test('a subject that is no id is compared with text alone, and one no member can hold reaches nothing', async () => {
    const mixed: TableOperation = { ...listNotes, by: ['userId', 'owner'] };
    const { orm, calls } = fake('note', noteColumns, { findPage: () => ({ rows: [], next: null }) });
    await tableList(orm, mixed, caller('svc:billing-export'), request(), { limit: 5 });
    expect(calls[0]![1]).toEqual({ allOf: [{ anyOf: [{ owner: { eq: 'svc:billing-export' } }] }] });

    // Only members that hold ids: no row can name the caller, and the repository is not asked.
    for (const who of [caller('svc:billing-export'), { principal: null, serviceCaller: null } as unknown as RequestContext]) {
      const none = fake('note', noteColumns);
      expect(await tableList(none.orm, listNotes, who, request(), { limit: 5 })).toEqual({ items: [], next: null });
      expect(await problemOf(tableRead(none.orm, readNote, who, request({ id: 'n1' })))).toEqual({ status: 404, code: 'not_found', detail: 'Note not found' });
      expect(none.calls).toEqual([]);
    }
  });

  test('a member the repository keeps no filter for is the generator’s error, for every caller, before anything is read', async () => {
    // A filter drops a member it does not know, so a rule that named one would reach every row.
    const stale: TableOperation = { ...readNote, by: ['userId', 'text'] };
    for (const who of [caller(sam), caller(sam, ['notes.admin']), { principal: null, serviceCaller: null } as unknown as RequestContext]) {
      const { orm, calls } = fake('note', noteColumns, { findOne: () => note, findPage: () => ({ rows: [note], next: null }) });
      const want = 'table operation: the row rule of Note names text, which its repository keeps no equality filter for; rebuild the database’s types'.replace('’', "'");
      await expect(tableRead(orm, stale, who, request({ id: 'n1' }))).rejects.toThrow(want);
      await expect(tableList(orm, { ...listNotes, by: ['text'] }, who, request(), { limit: 5 })).rejects.toThrow(want);
      expect(calls).toEqual([]);
    }
  });

  test('a create names the caller in each member but createdBy, which the repository stamps', async () => {
    const { orm, calls } = fake('note', noteColumns, { createOne: () => note });
    const shared: TableOperation = { ...createNote, by: ['userId', 'owner', 'createdBy'] };
    expect(await tableCreate(orm, shared, caller(sam), request({}, { text: 'Mine', userId: 'someone-else' }))).toEqual({ id: 'n1', userId: sam, text: 'Mine' });
    expect(calls).toEqual([['createOne', { text: 'Mine', userId: sam, owner: sam }]]);
  });

  test('a create whose caller is no one is 401, and one whose caller has no id for a member that holds one is 403', async () => {
    const anonymous = fake('note', noteColumns);
    expect(await problemOf(tableCreate(anonymous.orm, createNote, { principal: null, serviceCaller: null } as unknown as RequestContext, request({}, { text: 'x' })))).toMatchObject({
      status: 401,
      code: 'unauthorized',
    });
    const service = fake('note', noteColumns);
    expect(await problemOf(tableCreate(service.orm, createNote, caller('svc:billing-export'), request({}, { text: 'x' })))).toMatchObject({
      status: 403,
      detail: 'Note: its userId names who it is for by id, and the caller has none',
    });
    expect([...anonymous.calls, ...service.calls]).toEqual([]);
  });

  test('a row rule by seat emits SEAT filter, mixes with UUID columns for non-UUID callers, and rejects unknown seats before override', async () => {
    const seatsDef = {
      seats: {
        table: 'note_seats_occupants',
        rowColumn: 'note_seats_occupants.note_id',
        seatColumn: 'note_seats_occupants.seat',
        subjectColumn: 'note_seats_occupants.subject',
        seats: { commander: {}, responder: { fromField: 'userId' } },
      },
    };
    const bySeat: TableOperation = { ...listNotes, by: ['userId', 'seat:commander'] };
    const { orm, calls } = fake('note', noteColumns, { findPage: () => ({ rows: [note], next: null }) }, seatsDef);
    // Non-UUID caller skips userId but keeps seat:commander.
    await tableList(orm, bySeat, caller('svc:oncall'), request(), { limit: 10 });
    expect(calls[0]![1]).toEqual({ allOf: [{ anyOf: [{ [SEAT]: { seat: 'commander', subject: 'svc:oncall' } }] }] });

    // UUID caller gets both branches ORed.
    await tableList(orm, bySeat, caller(sam), request(), { limit: 10 });
    expect(calls[1]![1]).toEqual({ allOf: [{ anyOf: [{ userId: { eq: sam } }, { [SEAT]: { seat: 'commander', subject: sam } }] }] });

    // Override permission lifts the seat rule.
    await tableList(orm, bySeat, caller(sam, ['notes.admin']), request(), { limit: 10 });
    expect(calls[2]![1]).toEqual({});

    // Missing seat fails even when caller holds overridePermission, before any read.
    const staleSeat: TableOperation = { ...readNote, by: ['seat:missing'] };
    const stale = fake('note', noteColumns, { findOne: () => note }, seatsDef);
    await expect(tableRead(stale.orm, staleSeat, caller(sam, ['notes.admin']), request({ id: 'n1' }))).rejects.toThrow(
      "table operation: the row rule of Note names seat:missing, which its repository keeps no Seats definition for; rebuild the database's types"
    );
    expect(stale.calls).toEqual([]);
  });
});

describe('a create that names the state its row starts in', () => {
  const taskColumns = [
    { name: 'id', column: 'id', required: true, key: true },
    { name: 'title', column: 'title', required: true },
    { name: 'status', column: 'status', required: true },
  ];
  const createTask: TableOperation = { kind: 'create', type: 'Task', repository: 'task', view: ['id', 'title', 'status'], body: ['title', 'status'], starts: ['status'] };
  const backlog = { id: 't1', title: 'Write it', status: 'backlog' };

  /** The fake repository of Task with its Workflow's operations, whose transition answers what move gives and records its calls among the repository's. */
  function tasks(move: (key: unknown, params: unknown) => unknown, found: unknown = { ...backlog, status: 'started' }) {
    const { orm, calls, state } = fake('task', taskColumns, { createOne: () => backlog, findOne: () => found });
    const transaction = orm.transaction.bind(orm);
    orm.transaction = (fn => transaction(tx => fn({ task: { ...(tx.task as object), status: { transition: async (key: unknown, params: unknown) => (calls.push(['status.transition', key, params]), move(key, params)) } } }))) as typeof orm.transaction;
    return { orm, calls, state };
  }

  test('creates the row without the state, moves it by the Workflow’s transition, and answers the row as the move left it', async () => {
    const { orm, calls, state } = tasks(() => ({ from: 'backlog', to: 'started' }));
    expect(await tableCreate(orm, createTask, ctx, request({}, { title: 'Write it', status: 'started' }))).toEqual({ id: 't1', title: 'Write it', status: 'started' });
    expect(calls).toEqual([
      ['createOne', { title: 'Write it' }],
      ['status.transition', 't1', { to: 'started' }],
      ['findOne', { id: { eq: 't1' } }],
    ]);
    // One transaction holds the create and the move.
    expect(state.transactions).toBe(1);
  });

  test('a body that names no state, null, or the state the row is created in makes no move', async () => {
    for (const body of [{ title: 'Write it' }, { title: 'Write it', status: null }, { title: 'Write it', status: 'backlog' }]) {
      const { orm, calls } = tasks(() => {
        throw new Error('no move was asked for');
      });
      expect(await tableCreate(orm, createTask, ctx, request({}, body))).toEqual(backlog);
      expect(calls).toEqual([['createOne', { title: 'Write it' }]]);
    }
  });

  test('a move the Workflow refuses is its refusal, and the create is rolled back with it', async () => {
    const refusal = Object.assign(new Error('Task t1 cannot move from backlog to done'), { name: 'RulesRefusal', status: 409, code: 'no_transition', details: { from: 'backlog', to: 'done' } });
    const { orm, state } = tasks(() => {
      throw refusal;
    });
    await expect(tableCreate(orm, createTask, ctx, request({}, { title: 'Write it', status: 'done' }))).rejects.toBeDefined();
    // The transaction threw, so the row it created is not kept.
    expect(state.failed).toBeDefined();
  });

  test('a repository with no such Workflow is the generator’s error', async () => {
    const { orm } = fake('task', taskColumns, { createOne: () => backlog });
    await expect(tableCreate(orm, createTask, ctx, request({}, { title: 'Write it', status: 'started' }))).rejects.toThrow(
      "table operation: a create of Task starts its row in status, and its repository has no status.transition; rebuild the database's types"
    );
  });
});

describe('a create with behavior create parameters (#729)', () => {
  const filingColumns = [
    { name: 'id', column: 'id', required: true, key: true },
    { name: 'title', column: 'title', required: true },
  ];
  const createFiling: TableOperation = {
    kind: 'create',
    type: 'Filing',
    repository: 'filing',
    view: ['id', 'title'],
    body: ['title'],
    behaviors: true,
  };
  const createdFiling = { id: 'f1', title: 'VAT Return' };

  test('passes non-null behavior entries to repository.createOne options and keeps them out of row columns', async () => {
    const { orm, calls } = fake('filing', filingColumns, { createOne: () => createdFiling });
    const recurrence = { recurrence: { anchor: 'calendar', rule: 'FREQ=YEARLY', start: '2026-10-31', every: null } };
    expect(await tableCreate(orm, createFiling, ctx, request({}, { title: 'VAT Return', behaviors: { recurrence, ignored: null } }))).toEqual(createdFiling);
    expect(calls).toEqual([
      ['createOne', { title: 'VAT Return' }, { behaviors: { recurrence: { recurrence: { anchor: 'calendar', rule: 'FREQ=YEARLY', start: '2026-10-31' } } } }],
    ]);
  });

  test('omits create options when behaviors is absent, null, empty, or holds only null entries', async () => {
    for (const body of [
      { title: 'VAT Return' },
      { title: 'VAT Return', behaviors: null },
      { title: 'VAT Return', behaviors: {} },
      { title: 'VAT Return', behaviors: { recurrence: null } },
    ]) {
      const { orm, calls } = fake('filing', filingColumns, { createOne: () => createdFiling });
      expect(await tableCreate(orm, createFiling, ctx, request({}, body))).toEqual(createdFiling);
      expect(calls).toEqual([['createOne', { title: 'VAT Return' }]]);
    }
  });

  test('maps a behavior core refusal on createOne to its HTTP problem and rolls back', async () => {
    const refusal = { code: 'forbidden', status: 403, message: 'requires filings.manage' };
    const { orm, state } = fake('filing', filingColumns, {
      createOne: () => {
        throw Object.assign(new Error(refusal.message), { name: 'RulesRefusal', refusal });
      },
    });
    expect(
      await problemOf(tableCreate(orm, createFiling, ctx, request({}, { title: 'VAT Return', behaviors: { recurrence: { recurrence: { anchor: 'calendar' } } } })))
    ).toEqual({
      status: 403,
      code: 'forbidden',
      detail: 'requires filings.manage',
    });
    expect(state.failed).toBeDefined();
  });
});

describe('an error of the transaction', () => {
  /** What an update answers when its write throws error. */
  const failing = (error: unknown) =>
    tableUpdate(
      fake('issue', issueColumns, {
        findOne: () => row,
        updateOne: () => {
          throw error;
        },
      }).orm,
      update,
      ctx,
      request({ id: 'i1' }, { title: 'x' })
    );

  test('a refusal of the behaviors’ core is answered as a behavior operation answers it', async () => {
    const refusal = {
      code: 'vetoed',
      status: 409,
      message: 'behavior StateRules vetoes update of Issue i1: a done issue takes no new title',
      details: { vetoCode: 'frozen' },
    };
    expect(await problemOf(failing(Object.assign(new Error(refusal.message), { name: 'RulesRefusal', refusal })))).toEqual({
      status: 409,
      code: 'vetoed',
      detail: refusal.message,
      details: { vetoCode: 'frozen' },
    });
    // The repositories' NotFoundError over the core's not_found keeps the core's words.
    const missing = { code: 'not_found', status: 404, message: 'Issue i1 does not exist' };
    const over = Object.assign(new Error('record not found', { cause: Object.assign(new Error(missing.message), { refusal: missing }) }), { name: 'NotFoundError' });
    expect(await problemOf(failing(over))).toEqual({ status: 404, code: 'not_found', detail: 'Issue i1 does not exist' });
    // A refusal of the core's own failure is the server's error, with none of its words.
    const internal = failing(Object.assign(new Error('core'), { refusal: { code: 'behavior_error', status: 500, message: 'a behavior threw' } }));
    await expect(internal).rejects.not.toBeInstanceOf(HttpProblem);
    await expect(internal).rejects.toThrow('behavior operation failed: behavior_error');
  });

  test('a problem the handler or the repositories threw is answered as it is', async () => {
    const problem = new HttpProblem(422, 'no', { code: 'unprocessable' });
    await expect(failing(problem)).rejects.toBe(problem);
  });

  test('any other error is thrown as it is, for the route’s own answer', async () => {
    const other = new Error('connection reset');
    await expect(failing(other)).rejects.toBe(other);
    // A Postgres error the handlers have no answer for.
    const deadlock = pgError('40P01');
    await expect(failing(deadlock)).rejects.toBe(deadlock);
    // A violation whose column is none of the body's.
    const unknown = pgError('23503', { detail: 'Key (owner_id)=(x) is not present in table "member".' });
    await expect(failing(unknown)).rejects.toBe(unknown);
  });

  test('a repository the repositories do not hold is the generator’s error', async () => {
    const { orm } = fake('team', teamColumns);
    await expect(tableRead(orm, read, ctx, request({ id: 'i1' }))).rejects.toThrow('the repositories hold no issue, the repository of Issue');
  });

  test('SQLite constraint errors map to the same 400, 404 and 409 problems as Postgres (#809)', async () => {
    const memberCols = [
      { name: 'id', column: 'id', key: true, required: true, uuid: true, filter: ['eq'] },
      { name: 'teamId', column: 'team', required: true, relation: 'Team', uuid: true, filter: ['eq'] },
      { name: 'member', column: 'member', required: true, uuid: true, filter: ['eq'] },
    ];
    const nestedCreate: TableOperation = {
      kind: 'create',
      type: 'TeamMember',
      repository: 'teamMember',
      parents: ['teamId'],
      view: ['id', 'teamId', 'member'],
      body: ['member'],
    };
    const flatCreate: TableOperation = {
      kind: 'create',
      type: 'TeamMember',
      repository: 'teamMember',
      view: ['id', 'teamId', 'member'],
      body: ['teamId', 'member'],
    };
    const ormFor = (createErr: Error, teamFound: unknown) => {
      const teamMemberRepo = {
        def: { name: 'TeamMember', key: 'id', columns: memberCols },
        createOne: () => Promise.reject(createErr),
      };
      const teamRepo = {
        def: { name: 'Team', key: 'id', columns: [{ name: 'id', column: 'id', key: true, required: true }] },
        findOne: () => Promise.resolve(teamFound),
      };
      const tx = {
        teamMember: teamMemberRepo,
        team: teamRepo,
        asSystem: () => ({ teamMember: teamMemberRepo, team: teamRepo }),
      };
      return {
        as() {
          return this;
        },
        withBehaviorCaller() {
          return this;
        },
        transaction<T>(fn: (t: typeof tx) => Promise<T>): Promise<T> {
          return fn(tx);
        },
      };
    };

    // Trigger RAISE(ABORT) naming team_member.member maps to 400 at member.
    for (const msg of [
      'FOREIGN KEY constraint failed: team_member.member (names no user or team)',
      'FOREIGN KEY constraint failed: team_member.member (team cannot be a member of itself)',
      'D1_ERROR: FOREIGN KEY constraint failed: team_member.member (names no user or team): SQLITE_CONSTRAINT',
    ]) {
      const p = await problemOf(tableCreate(ormFor(new Error(msg), { id: 't1' }), nestedCreate, ctx, request({ teamId: 't1' }, { member: 'u9' })));
      expect(p).toMatchObject({ status: 400, code: 'bad_request' });
      expect((p.errors as Record<string, unknown>)?.member).toEqual([{ validator: 'reference', message: 'names no row' }]);
    }

    // Bare SQLite FK error probes the target table: 404 when parent, 400 at teamId when body.
    const nestedMissing = await problemOf(tableCreate(ormFor(new Error('FOREIGN KEY constraint failed'), null), nestedCreate, ctx, request({ teamId: 't9' }, { member: 'u1' })));
    expect(nestedMissing).toMatchObject({ status: 404, code: 'not_found', detail: 'Team not found' });

    const flatMissing = await problemOf(tableCreate(ormFor(new Error('FOREIGN KEY constraint failed'), null), flatCreate, ctx, request({}, { teamId: 't9', member: 'u1' })));
    expect(flatMissing).toMatchObject({ status: 400, code: 'bad_request' });
    expect((flatMissing.errors as Record<string, unknown>)?.teamId).toEqual([{ validator: 'reference', message: 'names no Team' }]);

    // SQLite UNIQUE error maps to 409 naming the columns' members.
    const dup = await problemOf(tableCreate(ormFor(new Error('UNIQUE constraint failed: team_member.team, team_member.member'), { id: 't1' }), nestedCreate, ctx, request({ teamId: 't1' }, { member: 'u1' })));
    expect(dup).toMatchObject({ status: 409, code: 'conflict', detail: 'TeamMember with that teamId and member already exists' });
  });

  test('fence trigger refusals answer 409 conflict on Postgres and SQLite, and non-fence CHECK constraints stay unmapped (D119)', async () => {
    const updateDelivery: TableOperation = {
      kind: 'update',
      type: 'Delivery',
      repository: 'delivery',
      key: 'id',
      view: ['id', 'address', 'planVersion'],
      body: ['address', 'planVersion'],
    };
    const deliveryDef = {
      name: 'Delivery',
      table: 'delivery',
      key: 'id',
      columns: [
        { name: 'id', column: 'id', key: true, required: true },
        { name: 'address', column: 'address', required: true },
        { name: 'planVersion', column: 'plan_version', required: true },
      ],
      fences: [
        { field: 'planVersion', column: 'plan_version', covers: ['address'], bump: 'plan_version = delivery.plan_version + 1', constraint: 'delivery_plan_version_fence' },
      ],
    };
    const ormFor = (updateErr: unknown) => {
      const repo = {
        def: deliveryDef,
        findOne: () => Promise.resolve({ id: 'd1', address: '1 Main St', planVersion: 0 }),
        updateOne: () => Promise.reject(updateErr),
      };
      const tx = { delivery: repo, asSystem: () => ({ delivery: repo }) };
      return {
        as() {
          return this;
        },
        withBehaviorCaller() {
          return this;
        },
        transaction<T>(fn: (t: typeof tx) => Promise<T>): Promise<T> {
          return fn(tx);
        },
      };
    };

    // Postgres 23514 matching the fence trigger constraint maps to 409 conflict.
    const pgFence = Object.assign(new Error('delivery.plan_version is fenced'), { code: '23514', constraint: 'delivery_plan_version_fence' });
    const pgProblem = await problemOf(tableUpdate(ormFor(pgFence), updateDelivery, ctx, request({ id: 'd1' }, { address: '2 Main St', planVersion: 9 })));
    expect(pgProblem).toMatchObject({ status: 409, code: 'conflict', detail: 'Delivery planVersion conflicts with a concurrent write' });

    // SQLite / D1 fence trigger abort message maps to the same 409 conflict.
    for (const msg of [
      'delivery.plan_version is fenced: expected stored value + 1',
      'D1_ERROR: delivery.plan_version is fenced: expected stored value + 1: SQLITE_CONSTRAINT',
    ]) {
      const sqliteProblem = await problemOf(tableUpdate(ormFor(new Error(msg)), updateDelivery, ctx, request({ id: 'd1' }, { address: '2 Main St', planVersion: 9 })));
      expect(sqliteProblem).toMatchObject({ status: 409, code: 'conflict', detail: 'Delivery planVersion conflicts with a concurrent write' });
    }

    // Repository VersionConflictError maps to 409 conflict.
    const conflictErr = Object.assign(new Error('Delivery d1 is at another version'), { name: 'VersionConflictError' });
    const casProblem = await problemOf(tableUpdate(ormFor(conflictErr), updateDelivery, ctx, request({ id: 'd1' }, { address: '2 Main St' })));
    expect(casProblem).toMatchObject({ status: 409, code: 'conflict', detail: 'Delivery d1 is at another version' });

    // A non-fence CHECK constraint (23514 with another constraint name) is not mapped to 409.
    const otherCheck = Object.assign(new Error('new row violates check constraint "delivery_weight_positive"'), { code: '23514', constraint: 'delivery_weight_positive' });
    await expect(tableUpdate(ormFor(otherCheck), updateDelivery, ctx, request({ id: 'd1' }, { address: '2 Main St' }))).rejects.toBe(otherCheck);
  });

  test('state-guard trigger refusals answer 409 conflict on Postgres and SQLite (D118)', async () => {
    const updateTicket: TableOperation = {
      kind: 'update',
      type: 'Ticket',
      repository: 'ticket',
      key: 'id',
      view: ['id', 'state'],
      body: ['state'],
    };
    const ticketDef = {
      name: 'Ticket',
      table: 'ticket',
      key: 'id',
      columns: [
        { name: 'id', column: 'id', key: true, required: true },
        { name: 'state', column: 'state', required: true },
      ],
    };
    const ormFor = (updateErr: unknown) => {
      const repo = {
        def: ticketDef,
        findOne: () => Promise.resolve({ id: 't1', state: 'closed' }),
        updateOne: () => Promise.reject(updateErr),
      };
      const tx = { ticket: repo, asSystem: () => ({ ticket: repo }) };
      return {
        as() {
          return this;
        },
        withBehaviorCaller() {
          return this;
        },
        transaction<T>(fn: (t: typeof tx) => Promise<T>): Promise<T> {
          return fn(tx);
        },
      };
    };

    // Postgres 23514 naming <table>_<column>_transition_guard maps to 409 preserving the guard message.
    const pgGuard = Object.assign(new Error('ticket.state is terminal at closed: it cannot move to open'), {
      code: '23514',
      constraint: 'ticket_state_transition_guard',
    });
    const pgProblem = await problemOf(tableUpdate(ormFor(pgGuard), updateTicket, ctx, request({ id: 't1' }, { state: 'open' })));
    expect(pgProblem).toMatchObject({
      status: 409,
      code: 'conflict',
      detail: 'ticket.state is terminal at closed: it cannot move to open',
    });

    // SQLite / D1 state-guard trigger abort maps to 409 conflict.
    for (const msg of [
      'ticket.state cannot make this move: its state machine does not list it',
      'D1_ERROR: ticket.state cannot make this move: its state machine does not list it: SQLITE_CONSTRAINT',
    ]) {
      const sqliteProblem = await problemOf(tableUpdate(ormFor(new Error(msg)), updateTicket, ctx, request({ id: 't1' }, { state: 'open' })));
      expect(sqliteProblem).toMatchObject({
        status: 409,
        code: 'conflict',
        detail: 'ticket.state cannot make this move: its state machine does not list it',
      });
    }

    // Column CHECK constraints stay unmapped.
    const ck = Object.assign(new Error('new row violates check constraint "ck_ticket_state_values"'), {
      code: '23514',
      constraint: 'ck_ticket_state_values',
    });
    await expect(tableUpdate(ormFor(ck), updateTicket, ctx, request({ id: 't1' }, { state: 'open' }))).rejects.toBe(ck);
  });

  test('pre-write transition checks refuse invalid moves with 409 naming both states before writing (D118)', async () => {
    type TicketState = 'open' | 'in_progress' | 'closed';
    const ticketCanTransitionState = (from: TicketState, to: TicketState): boolean => {
      if (from === to) return true;
      if (from === 'open') return to === 'in_progress' || to === 'closed';
      if (from === 'in_progress') return to === 'closed';
      return false;
    };
    type ReviewState = 'retry' | 'approved';
    const ticketCanTransitionReview = (from: ReviewState | null, to: ReviewState | null): boolean => {
      if (from === to) return true;
      if (from === null) return to === 'retry';
      if (from === 'retry') return to === 'approved' || to === null;
      return false;
    };

    const updateTicket: TableOperation = {
      kind: 'update',
      type: 'Ticket',
      repository: 'ticket',
      key: 'id',
      view: ['id', 'state', 'review'],
      body: ['state', 'review'],
      transitions: {
        state: ticketCanTransitionState,
        review: ticketCanTransitionReview,
      },
    };
    const cols = [
      { name: 'id', column: 'id', key: true, required: true },
      { name: 'state', column: 'state', required: true },
      { name: 'review', column: 'review' },
    ];

    // Illegal transition from terminal state is refused before updateOne runs.
    {
      let wrote = false;
      const { orm } = fake('ticket', cols, {
        findOne: () => ({ id: 't1', state: 'closed', review: null }),
        updateOne: (_key, patch) => {
          wrote = true;
          return { id: 't1', state: 'closed', review: null, ...patch };
        },
      });
      const problem = await problemOf(tableUpdate(orm, updateTicket, ctx, request({ id: 't1' }, { state: 'open' })));
      expect(problem).toMatchObject({ status: 409, code: 'conflict', detail: 'Ticket.state cannot move from closed to open' });
      expect(wrote).toBe(false);
    }

    // Nullable field: null -> unlisted state and state -> null (when disallowed) name null in 409.
    {
      let wrote = false;
      const { orm } = fake('ticket', cols, {
        findOne: () => ({ id: 't1', state: 'open', review: null }),
        updateOne: (_key, patch) => {
          wrote = true;
          return { id: 't1', state: 'open', review: null, ...patch };
        },
      });
      const problem = await problemOf(tableUpdate(orm, updateTicket, ctx, request({ id: 't1' }, { review: 'approved' })));
      expect(problem).toMatchObject({ status: 409, code: 'conflict', detail: 'Ticket.review cannot move from null to approved' });
      expect(wrote).toBe(false);
    }
    {
      let wrote = false;
      const { orm } = fake('ticket', cols, {
        findOne: () => ({ id: 't1', state: 'open', review: 'approved' }),
        updateOne: (_key, patch) => {
          wrote = true;
          return { id: 't1', state: 'open', review: 'approved', ...patch };
        },
      });
      const problem = await problemOf(tableUpdate(orm, updateTicket, ctx, request({ id: 't1' }, { review: null })));
      expect(problem).toMatchObject({ status: 409, code: 'conflict', detail: 'Ticket.review cannot move from approved to null' });
      expect(wrote).toBe(false);
    }

    // Allowed transition and same-state no-op both reach updateOne.
    {
      const { orm, calls } = fake('ticket', cols, {
        findOne: () => ({ id: 't1', state: 'open', review: 'retry' }),
        updateOne: (_key, patch) => ({ id: 't1', state: 'open', review: 'retry', ...patch }),
      });
      const moved = await tableUpdate(orm, updateTicket, ctx, request({ id: 't1' }, { state: 'in_progress', review: null }));
      expect(moved).toEqual({ id: 't1', state: 'in_progress', review: null });
      expect(calls.filter(c => c[0] === 'updateOne')).toHaveLength(1);
    }
    {
      const { orm, calls } = fake('ticket', cols, {
        findOne: () => ({ id: 't1', state: 'closed', review: 'approved' }),
        updateOne: (_key, patch) => ({ id: 't1', state: 'closed', review: 'approved', ...patch }),
      });
      const same = await tableUpdate(orm, updateTicket, ctx, request({ id: 't1' }, { state: 'closed' }));
      expect(same).toEqual({ id: 't1', state: 'closed', review: 'approved' });
      expect(calls.filter(c => c[0] === 'updateOne')).toHaveLength(1);
    }
  });
});

describe('agent principal row-rule ownership resolution', () => {
  const itemColumns = [
    { name: 'id', column: 'id', required: true },
    { name: 'name', column: 'name', required: true },
    { name: 'ownerId', column: 'owner_id', required: true, relation: 'User', filter: ['eq'] },
  ];
  const ownedCreate: TableOperation = {
    kind: 'create',
    type: 'Item',
    repository: 'item',
    view: ['id', 'name', 'ownerId'],
    body: ['name'],
    by: ['ownerId'],
  };
  const ownedList: TableOperation = {
    kind: 'list',
    type: 'Item',
    repository: 'item',
    view: ['id', 'name', 'ownerId'],
    by: ['ownerId'],
  };

  test('tableCreate stamps by: ["ownerId"] from actingFor.subject for an agent run acting for a user', async () => {
    const { orm, calls } = fake('item', itemColumns, {
      createOne: input => ({ id: 'item-1', ...input }),
    });
    const agentCtx = {
      principal: {
        subject: 'agent-run-uuid-999',
        kind: 'agent',
        actingFor: { kind: 'user', subject: 'user-alice-uuid' },
        permissions: ['items.write'],
      },
      serviceCaller: null,
    } as unknown as RequestContext;

    const created = await tableCreate(orm, ownedCreate, agentCtx, request({}, { name: 'Acme' }));
    expect(created).toEqual({ id: 'item-1', name: 'Acme', ownerId: 'user-alice-uuid' });
    expect(calls[0]).toEqual(['createOne', { name: 'Acme', ownerId: 'user-alice-uuid' }]);
  });

  test('tableCreate refuses 403 forbidden when an agent run has no user actingFor for by: ["ownerId"]', async () => {
    const { orm, calls } = fake('item', itemColumns, {
      createOne: input => ({ id: 'item-1', ...input }),
    });
    const noUserAgentCtx = {
      principal: {
        subject: 'agent-run-uuid-999',
        kind: 'agent',
        permissions: ['items.write'],
      },
      serviceCaller: null,
    } as unknown as RequestContext;

    const prob = await problemOf(tableCreate(orm, ownedCreate, noUserAgentCtx, request({}, { name: 'Acme' })));
    expect(prob.status).toBe(403);
    expect(prob.code).toBe('forbidden');
    expect(calls).toHaveLength(0);

    const partyAgentCtx = {
      principal: {
        subject: 'agent-run-uuid-999',
        kind: 'agent',
        actingFor: { kind: 'party', subject: 'party-1', table: 'Contact' },
        permissions: ['items.write'],
      },
      serviceCaller: null,
    } as unknown as RequestContext;
    const partyProb = await problemOf(tableCreate(orm, ownedCreate, partyAgentCtx, request({}, { name: 'Acme' })));
    expect(partyProb.status).toBe(403);
    expect(partyProb.code).toBe('forbidden');
  });

  test('tableList scopes by: ["ownerId"] to actingFor.subject for an agent run acting for a user', async () => {
    const { orm, calls } = fake('item', itemColumns, {
      findPage: () => ({ rows: [{ id: 'item-1', name: 'Acme', ownerId: 'user-alice-uuid' }], hasMore: false }),
    });
    const agentCtx = {
      principal: {
        subject: 'agent-run-uuid-999',
        kind: 'agent',
        actingFor: { kind: 'user', subject: 'user-alice-uuid' },
        permissions: ['items.read'],
      },
      serviceCaller: null,
    } as unknown as RequestContext;

    await tableList(orm, ownedList, agentCtx, request(), { limit: 20 });
    expect(calls[0]![0]).toBe('findPage');
    expect(calls[0]![1]).toEqual({ allOf: [{ anyOf: [{ ownerId: { eq: 'user-alice-uuid' } }] }] });
  });
});

describe('a view member a behavior computes at a read (#812)', () => {
  const batchView = ['id', 'title', 'progress'] as const;
  const computed = { progress: 'rollups.values' };
  const readBatch: TableOperation = { kind: 'read', type: 'Batch', repository: 'batch', key: 'id', view: batchView, computed };
  const listBatches: TableOperation = { kind: 'list', type: 'Batch', repository: 'batch', view: batchView, computed };
  const removeBatch: TableOperation = { kind: 'delete', type: 'Batch', repository: 'batch', key: 'id', view: batchView, computed };
  const rows = [
    { id: 'b1', title: 'One', _version: 1 },
    { id: 'b2', title: 'Two', _version: 1 },
  ];

  /** A fake of the repositories whose batch repository holds Rollups' view under rollups, answering each batch's steps. */
  function batches(steps: Record<string, number>) {
    const calls: Call[] = [];
    const repository = {
      def: { key: 'id', columns: [{ name: 'id', column: 'id', required: true, key: true }, { name: 'title', column: 'title', required: true }] },
      findOne: async (filter: unknown) => {
        calls.push(['findOne', filter]);
        return rows[0];
      },
      findPage: async (filter: unknown, options: unknown) => {
        calls.push(['findPage', filter, options]);
        return { rows, next: null };
      },
      deleteOne: async (key: unknown) => {
        calls.push(['deleteOne', key]);
        return true;
      },
      rollups: {
        view: async (key: string) => {
          calls.push(['view', key]);
          return { values: steps[key] === undefined ? undefined : { steps: steps[key] } };
        },
      },
    };
    const orm = {
      as: () => orm,
      withBehaviorCaller: () => orm,
      transaction: <T>(fn: (tx: Record<string, unknown>) => Promise<T>) => fn({ batch: repository }),
    };
    return { orm, calls };
  }

  test("a read fills the member from the use's view of the row, in the view's order", async () => {
    const { orm, calls } = batches({ b1: 2 });
    const answer = await tableRead(orm, readBatch, ctx, request({ id: 'b1' }));
    expect(answer).toEqual({ id: 'b1', title: 'One', progress: { steps: 2 } });
    expect(Object.keys(answer as object)).toEqual(['id', 'title', 'progress']);
    expect(calls.map(call => call[0])).toEqual(['findOne', 'view']);
  });

  test('a list reads each row once, and a value the read leaves out is null', async () => {
    const { orm, calls } = batches({ b1: 2 });
    const page = await tableList(orm, listBatches, ctx, request(), { limit: 20 });
    expect(page.items).toEqual([
      { id: 'b1', title: 'One', progress: { steps: 2 } },
      { id: 'b2', title: 'Two', progress: null },
    ]);
    expect(calls.filter(call => call[0] === 'view')).toEqual([
      ['view', 'b1'],
      ['view', 'b2'],
    ]);
  });

  test('a delete reads the member before it deletes the row', async () => {
    const { orm, calls } = batches({ b1: 0 });
    expect(await tableDelete(orm, removeBatch, ctx, request({ id: 'b1' }))).toEqual({ id: 'b1', title: 'One', progress: { steps: 0 } });
    expect(calls.map(call => call[0])).toEqual(['findOne', 'view', 'deleteOne']);
  });

  test("a repository that holds no view under the use is the generator's error", async () => {
    const { orm } = batches({});
    await expect(tableRead(orm, { ...readBatch, computed: { progress: 'tally.values' } }, ctx, request({ id: 'b1' }))).rejects.toThrow(
      "table operation: Batch's view computes progress from tally.values, and its repository holds no view under tally; rebuild the database's types"
    );
  });
});

describe('table operation dry-run pre-checks (#675)', () => {
  test('tableUpdateCheck refuses missing rows, row-rule denials, nulling required fields, and invalid state transitions without mutating', async () => {
    // Missing row -> 404, findOne only.
    const missing = fake('issue', issueColumns, { findOne: () => null });
    expect(await problemOf(tableUpdateCheck(missing.orm, update, ctx, request({ id: 'missing' }, { title: 'New' })))).toMatchObject({
      status: 404,
      code: 'not_found',
    });
    expect(missing.calls.map(c => c[0])).toEqual(['findOne']);

    // Row rule restricts findOne filter to caller; non-matching caller sees 404 without mutating.
    const ruledCols = [...issueColumns, { name: 'createdBy', column: 'created_by', filter: ['eq'] }];
    const ruled: TableOperation = { ...update, by: ['createdBy'] };
    const otherCtx = { principal: { subject: 'eve', permissions: ['issues.write'] }, serviceCaller: null } as unknown as RequestContext;
    const denied = fake('issue', ruledCols, { findOne: () => null });
    expect(await problemOf(tableUpdateCheck(denied.orm, ruled, otherCtx, request({ id: 'i1' }, { title: 'Hijack' })))).toMatchObject({
      status: 404,
      code: 'not_found',
    });
    expect(denied.calls.map(c => c[0])).toEqual(['findOne']);
    expect(denied.calls[0]?.[1]).toEqual({ id: { eq: 'i1' }, allOf: [{ anyOf: [{ createdBy: { eq: 'eve' } }] }] });

    // Nulling required field -> 400, findOne only.
    const nulled = fake('issue', issueColumns, { findOne: () => row });
    expect(await problemOf(tableUpdateCheck(nulled.orm, update, ctx, request({ id: 'i1' }, { title: null })))).toMatchObject({
      status: 400,
    });
    expect(nulled.calls.map(c => c[0])).toEqual(['findOne']);

    // Invalid state machine transition -> 409, findOne only.
    const smOp: TableOperation = {
      ...update,
      body: ['title', 'status'],
      transitions: { status: (from, to) => from === 'open' && to === 'closed' },
    };
    const smColumns = [...issueColumns, { name: 'status', column: 'status', required: true }];
    const badSm = fake('issue', smColumns, { findOne: () => ({ ...row, status: 'closed' }) });
    expect(await problemOf(tableUpdateCheck(badSm.orm, smOp, ctx, request({ id: 'i1' }, { status: 'open' })))).toMatchObject({
      status: 409,
    });
    expect(badSm.calls.map(c => c[0])).toEqual(['findOne']);

    // Valid update pre-check succeeds with only findOne (never calls updateOne).
    const valid = fake('issue', smColumns, { findOne: () => ({ ...row, status: 'open' }) });
    await expect(tableUpdateCheck(valid.orm, smOp, ctx, request({ id: 'i1' }, { status: 'closed' }))).resolves.toBeUndefined();
    expect(valid.calls.map(c => c[0])).toEqual(['findOne']);
  });

  test('tableDeleteCheck refuses missing or unauthorized rows without calling deleteOne', async () => {
    const missing = fake('issue', issueColumns, { findOne: () => null });
    expect(await problemOf(tableDeleteCheck(missing.orm, remove, ctx, request({ id: 'missing', teamId: 't1' })))).toMatchObject({
      status: 404,
      code: 'not_found',
    });
    expect(missing.calls.map(c => c[0])).toEqual(['findOne']);

    const ok = fake('issue', issueColumns, { findOne: () => row });
    await expect(tableDeleteCheck(ok.orm, remove, ctx, request({ id: 'i1', teamId: 't1' }))).resolves.toBeUndefined();
    expect(ok.calls.map(c => c[0])).toEqual(['findOne']);
  });

  test('tableMergeCheck refuses self-merge and missing source/target without mutating', async () => {
    const mergeOp: TableOperation = { kind: 'merge', type: 'Issue', repository: 'issue', key: 'id', view: issueView };
    let mergeCalls = 0;
    const withMerge = (findOne?: (filter: Record<string, unknown>) => unknown) => {
      const f = fake('issue', issueColumns, findOne ? { findOne } : {});
      const baseTx = f.orm.transaction.bind(f.orm);
      f.orm.transaction = async <T>(fn: (tx: Record<string, unknown>) => Promise<T>): Promise<T> =>
        baseTx(tx => {
          (tx.issue as Record<string, unknown>).mergeInto = async () => {
            mergeCalls++;
            throw new Error('mergeInto must not run during pre-check');
          };
          return fn(tx);
        });
      return f;
    };

    // Self-merge -> 409 conflict after verifying source/target exist, without mutating.
    const self = withMerge(() => row);
    expect(await problemOf(tableMergeCheck(self.orm, mergeOp, ctx, request({ id: 'i1', into: 'i1' })))).toMatchObject({
      status: 409,
      code: 'conflict',
    });
    expect(self.calls.map(c => c[0])).toEqual(['findOne', 'findOne']);

    // Missing target -> 404, read-only.
    const missingTarget = withMerge(filter => ((filter.id as { eq?: string })?.eq === 'i1' ? row : null));
    expect(await problemOf(tableMergeCheck(missingTarget.orm, mergeOp, ctx, request({ id: 'i1', into: 'i2' })))).toMatchObject({
      status: 404,
      code: 'not_found',
    });
    expect(missingTarget.calls.map(c => c[0])).toEqual(['findOne', 'findOne']);

    // Both exist -> passes cleanly without mutating.
    const ok = withMerge(filter => ((filter.id as { eq?: string })?.eq === 'i1' ? row : { ...row, id: 'i2' }));
    await expect(tableMergeCheck(ok.orm, mergeOp, ctx, request({ id: 'i1', into: 'i2' }))).resolves.toBeUndefined();
    expect(ok.calls.map(c => c[0])).toEqual(['findOne', 'findOne']);
    expect(mergeCalls).toBe(0);
  });
});
