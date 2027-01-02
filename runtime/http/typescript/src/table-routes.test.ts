import { describe, expect, test } from 'bun:test';
import { SEAT } from './row-rule.js';
import {
  HttpProblem,
  ListLimitError,
  SecretValue,
  VersionConflictError,
  copyTableFilter,
  decodeCursor,
  encodeCursor,
  problemBody,
  refusedCursor,
  tableAdd,
  tableAddCheck,
  tableCreate,
  tableDelete,
  tableDeleteCheck,
  tableFilter,
  tableList,
  tableMergeCheck,
  tableRead,
  tableRemove,
  tableRemoveCheck,
  tableUpdate,
  tableUpdateCheck,
  tableUpsert,
  tableUpsertCheck,
  type RequestContext,
  type TableOperation,
  type TableRequest,
} from './index';
import { CheckViolationError } from './orm';
import { sqliteOrm } from './orm-sqlite';
import { openSqlite } from './sqlite';
import type { Clauses, OrmDefinition, TableStatements } from './orm';
import { RulesRefusal } from './rules';
import { bumpVersion } from './rules.testing';
import { uuidFromDb } from './uuid';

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

  // The repositories take it as the caller it is, so a guest or a link is not
  // read as nobody (#1360); calledOrm records no acting user for a subject that is
  // no id.
  test('a principal whose subject is no id reads as itself, and its behaviors run as it', async () => {
    const { orm, state } = fake('issue', issueColumns, { findOne: () => row });
    const service = { principal: { subject: 'billing-worker', permissions: ['issues.read'] }, serviceCaller: null } as unknown as RequestContext;
    expect(await tableRead(orm, read, service, request({ id: 'i1' }))).toEqual(view);
    expect(state.actors).toEqual([service.principal]);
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

  test('a body with no value for a column that needs one is 400 at the member, and nothing is written (#1260)', async () => {
    const columns = [
      { name: 'id', column: 'id', required: true, key: true, auto: true },
      { name: 'title', column: 'title', required: true },
      { name: 'points', column: 'points', required: true },
      { name: 'stage', column: 'stage', required: true, default: 'draft' },
      { name: 'dueOn', column: 'due_on', required: true, auto: true },
      { name: 'state', column: 'state', required: true },
      { name: 'note', column: 'note' },
    ];
    const op: TableOperation = { ...createTeam, type: 'Card', repository: 'card', view: ['id', 'title'], body: ['title', 'points', 'stage', 'dueOn', 'state', 'note'], starts: ['state'] };
    const unset = [{ validator: 'required', message: 'required field' }];
    for (const [body, errors] of [
      [{}, { title: unset, points: unset }],
      [{ title: null, points: 0 }, { title: unset }],
      [{ title: '', note: 'kept' }, { points: unset }],
    ] as const) {
      const { orm, calls } = fake('card', columns);
      expect(await problemOf(tableCreate(orm, op, ctx, request({}, body)))).toEqual({
        status: 400,
        code: 'bad_request',
        detail: 'Request body does not match the declared input',
        details: { location: 'body', reason: 'validation failed' },
        errors,
      });
      expect(calls).toEqual([]);
    }
    const { orm, calls } = fake('card', columns, { createOne: input => ({ id: 'c1', ...input }) });
    await tableCreate(orm, op, ctx, request({}, { title: '', points: 0 }));
    expect(calls).toEqual([['createOne', { title: '', points: 0 }]]);

    // A key is one of them, unless it is a UUID, which the database gives.
    for (const uuid of [false, true]) {
      const { orm, calls } = fake('card', [{ name: 'id', column: 'id', required: true, key: true, uuid }], { createOne: () => ({ id: 'c1' }) });
      const made = tableCreate(orm, { ...createTeam, type: 'Card', repository: 'card', view: ['id'], body: ['id'] }, ctx, request({}, {}));
      if (uuid) expect(await made).toEqual({ id: 'c1' });
      else expect(await problemOf(made)).toMatchObject({ status: 400, errors: { id: unset } });
      expect(calls).toHaveLength(uuid ? 1 : 0);
    }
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

  test('a create passes the repository no times, and a refused import is 403 forbidden, in none of the repository\'s words', async () => {
    // A generated create gives createOne the body's members and no
    // options: a request names no time through it (#1044).
    const { orm, calls } = fake('issue', issueColumns, { createOne: () => row });
    await tableCreate(orm, create, ctx, request({ teamId: 't1' }, { title: 'x' }));
    expect(calls.filter(call => call[0] === 'createOne').map(call => call.length)).toEqual([2]);
    const refusing = fake('issue', issueColumns, {
      createOne: () => {
        throw Object.assign(new Error('orm: createOne of Issue gives the row its times: u1 needs permission data.import'), { name: 'ImportForbiddenError', code: 'import_forbidden' });
      },
    }).orm;
    expect(await problemOf(tableCreate(refusing, create, ctx, request({ teamId: 't1' }, { title: 'x' })))).toEqual({
      status: 403,
      code: 'forbidden',
      detail: 'Issue: its caller may not give a row its times',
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

  // A photo's album is what a comment's link holds equal to its own (within),
  // and its slot is what a frame refers to (value).
  const photoDef = {
    name: 'Photo',
    linked: ['albumId', 'slot'],
    columns: [
      { name: 'id', column: 'id', key: true, required: true },
      { name: 'albumId', column: 'album_id', required: true, relation: 'Album', link: { type: 'Album', constraint: 'fk_photo_album_id' } },
      { name: 'slot', column: 'slot', required: true },
      { name: 'originalId', column: 'original_id', relation: 'Photo', link: { type: 'Photo', within: { albumId: 'albumId' }, constraint: 'fk_photo_original_id' } },
      { name: 'author', column: 'author', link: { type: 'Member' } },
      { name: 'reviewer', column: 'reviewer', link: { type: 'Member', value: 'email' } },
    ],
  };
  const photo: TableOperation = { kind: 'update', type: 'Photo', repository: 'photo', key: 'id', view: ['id'], body: ['albumId', 'slot', 'originalId', 'author', 'reviewer'] };
  const namesNo = (member: string, type: string) => ({ status: 400, errors: { [member]: [{ validator: 'reference', message: `names no ${type}` }] } });
  const referenced = { status: 409, code: 'conflict', detail: 'Photo is still referenced' };

  test('Postgres tells a link that names no row from one of another row by its constraint and its columns', async () => {
    for (const [constraint, detail, want] of [
      ['fk_photo_original_id', 'Key (album_id, original_id)=(a1, p9) is not present in table "photo".', namesNo('originalId', 'Photo')],
      ['fk_photo_original_id', 'Key (album_id, id)=(a1, p1) is still referenced from table "photo".', referenced],
      ['fk_comment_photo_id', 'Key (album_id, id)=(a1, p1) is still referenced from table "comment".', referenced],
      ['fk_photo_album_id', 'Key (album_id)=(a9) is not present in table "album".', namesNo('albumId', 'Album')],
      ['fk_frame_slot', 'Key (slot)=(pier) is still referenced from table "frame".', referenced],
      ['fk_photo_author', 'Key (author)=(m9) is not present in table "member".', namesNo('author', 'Member')],
    ] as const) {
      const { columns, ...rest } = photoDef;
      const { orm } = fake(
        'photo',
        columns,
        {
          findOne: () => ({ id: 'p1' }),
          updateOne: () => {
            throw pgError('23503', { constraint, detail });
          },
        },
        rest
      );
      expect(await problemOf(tableUpdate(orm, photo, ctx, request({ id: 'p1' }, { slot: 'x' })))).toMatchObject(want);
    }
  });

  test('SQLite, which names no constraint, reads each link a write touches, with the members the row keeps', async () => {
    const answer = async (missing: string, patch: Record<string, unknown>) => {
      const asked: [string, unknown][] = [];
      const reads = (type: string, def: object) => ({
        def,
        findOne: async (filter: unknown) => {
          asked.push([type, filter]);
          return type === missing ? null : { id: 'x' };
        },
      });
      const key = [{ name: 'id', column: 'id', key: true, required: true }];
      const system = { photo: reads('Photo', photoDef), album: reads('Album', { name: 'Album', columns: key }), member: reads('Member', { name: 'Member', columns: key }) };
      const row = { id: 'p1', albumId: 'a1', slot: 'pier', originalId: 'p0', author: 'm1', reviewer: null };
      const tx = {
        photo: { def: photoDef, findOne: async () => row, updateOne: () => Promise.reject(new Error('FOREIGN KEY constraint failed')) },
        asSystem: () => system,
      };
      const orm = { as: () => orm, withBehaviorCaller: () => orm, transaction: <T>(fn: (t: typeof tx) => Promise<T>) => fn(tx) };
      return { problem: await problemOf(tableUpdate(orm, photo, ctx, request({ id: 'p1' }, patch))), asked };
    };
    // The link is read when the write sets the other member of its pair.
    const moved = await answer('Photo', { albumId: 'a2' });
    expect(moved.problem).toMatchObject(namesNo('originalId', 'Photo'));
    expect(moved.asked).toEqual([
      ['Album', { id: { eq: 'a2' } }],
      ['Photo', { id: { eq: 'p0' }, albumId: { eq: 'a2' } }],
    ]);
    expect((await answer('Member', { author: 'm9' })).problem).toMatchObject(namesNo('author', 'Member'));
    const reviewed = await answer('Member', { reviewer: 'nobody@example.com' });
    expect(reviewed.problem).toMatchObject(namesNo('reviewer', 'Member'));
    expect(reviewed.asked).toEqual([['Member', { email: { eq: 'nobody@example.com' } }]]);
    // Each link names its row, so a link of another row names this one.
    expect((await answer('none', { slot: 'dock' })).problem).toMatchObject(referenced);
    expect((await answer('none', { albumId: 'a2' })).problem).toMatchObject(referenced);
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

  test("a row that breaks a @check answers the check's sentence at its members", async () => {
    const deliveryDef = {
      name: 'Delivery',
      table: 'delivery',
      key: 'id',
      columns: [
        { name: 'id', column: 'id', key: true, required: true },
        { name: 'packedAt', column: 'packed_at' },
        { name: 'shippedAt', column: 'shipped_at' },
        { name: 'carrierId', column: 'carrier_id', relation: 'Carrier' },
      ],
    };
    // The repositories name the check that a refused row breaks.
    const broken = (name: string, message: string, under: string[]) =>
      new CheckViolationError('Delivery', { constraint: `ck_delivery_${name}`, name, message, under }, new Error(`CHECK constraint failed: ck_delivery_${name}`));
    const afterPacked = broken('shipped_after_packed', 'A delivery ships after it is packed', ['shippedAt']);
    const withCarrier = broken('shipped_together', 'A shipped delivery names its carrier', ['carrierId', 'shippedAt']);
    const ormFor = (refused: unknown) => {
      const repo = {
        def: deliveryDef,
        findOne: () => Promise.resolve({ id: 'd1' }),
        updateOne: () => Promise.reject(refused),
        deleteOne: () => Promise.reject(refused),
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
    const updateDelivery: TableOperation = { kind: 'update', type: 'Delivery', repository: 'delivery', key: 'id', view: ['id'], body: ['packedAt', 'shippedAt', 'carrierId'] };
    const update = (refused: unknown) => problemOf(tableUpdate(ormFor(refused), updateDelivery, ctx, request({ id: 'd1' }, { packedAt: '2026-12-26T09:00:00.000Z' })));

    const problem = await update(afterPacked);
    expect(problem).toMatchObject({ status: 400, details: { location: 'body', reason: 'validation failed' } });
    expect(problem.errors).toEqual({ shippedAt: [{ validator: 'shipped_after_packed', message: 'A delivery ships after it is packed' }] });
    const failure = [{ validator: 'shipped_together', message: 'A shipped delivery names its carrier' }];
    expect((await update(withCarrier)).errors).toEqual({ carrierId: failure, shippedAt: failure });

    // A delete that stamps the row writes it, and takes no body to put the error at.
    const deleteDelivery: TableOperation = { kind: 'delete', type: 'Delivery', repository: 'delivery', key: 'id', view: ['id'] };
    const deleted = await problemOf(tableDelete(ormFor(afterPacked), deleteDelivery, ctx, request({ id: 'd1' })));
    expect(deleted).toMatchObject({ status: 409, code: 'conflict', detail: 'A delivery ships after it is packed' });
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

    // The guard of a row the issuer's directory keeps (#1323) is 409 on each dialect.
    for (const error of [
      Object.assign(new Error("team is the directory's: only the directory sync writes the row"), { code: '23514', constraint: 'team_directory_guard' }),
      new Error("team is the directory's: only the directory sync writes the row"),
      new Error("D1_ERROR: team is the directory's: only the directory sync writes the row: SQLITE_CONSTRAINT"),
    ]) {
      const kept = await problemOf(tableUpdate(ormFor(error), updateTicket, ctx, request({ id: 't1' }, { state: 'open' })));
      expect(kept).toMatchObject({ status: 409, code: 'conflict', detail: "the issuer's directory keeps the Ticket: only the directory sync writes it" });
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

describe('member-list add and remove table operations (#814)', () => {
  const U1 = '00000000-0000-4000-8000-000000000001';
  const U2 = '00000000-0000-4000-8000-000000000002';
  const U3 = '00000000-0000-4000-8000-000000000003';
  const WIRE_1 = uuidFromDb(U1);
  const WIRE_2 = uuidFromDb(U2);
  const WIRE_3 = uuidFromDb(U3);

  const watchedColumns = [
    ...issueColumns,
    { name: 'watchers', column: 'watchers', list: true, uuid: true },
  ];
  const watchedView = ['id', 'teamId', 'title', 'watchers'] as const;
  const watchOp: TableOperation = {
    kind: 'add',
    type: 'Issue',
    repository: 'issue',
    key: 'id',
    view: watchedView,
    member: 'watchers',
    of: 'caller',
  };
  const unwatchOp: TableOperation = {
    kind: 'remove',
    type: 'Issue',
    repository: 'issue',
    key: 'id',
    view: watchedView,
    member: 'watchers',
    of: 'caller',
  };
  const addWatcherOp: TableOperation = {
    kind: 'add',
    type: 'Issue',
    repository: 'issue',
    key: 'id',
    view: watchedView,
    by: ['watchers'],
    overridePermission: 'issues.write',
    member: 'watchers',
    max: 5,
  };
  const removeWatcherOp: TableOperation = {
    kind: 'remove',
    type: 'Issue',
    repository: 'issue',
    key: 'id',
    view: watchedView,
    by: ['watchers'],
    overridePermission: 'issues.write',
    member: 'watchers',
  };

  const userCtx = (subject: string, permissions: string[] = []): RequestContext =>
    ({ principal: { subject, permissions }, serviceCaller: null }) as unknown as RequestContext;

  test('tableAdd and tableRemove with of: caller resolve subject, default max to 500, and enforce caller auth', async () => {
    const watchedRow = { ...row, watchers: [WIRE_1] };
    const { orm, calls } = fake('issue', watchedColumns, {
      findOne: () => ({ ...row, watchers: [] }),
      updateOne: () => watchedRow,
    });

    // Add caller with default max 500.
    const added = await tableAdd(orm, watchOp, userCtx(U1), request({ id: 'i1' }));
    expect(added).toEqual({ id: 'i1', teamId: 't1', title: 'Crash on save', watchers: [WIRE_1] });
    expect(calls).toEqual([
      ['findOne', { id: { eq: 'i1' } }],
      ['updateOne', 'i1', { watchers: { add: [U1], max: 500 } }],
    ]);

    // Remove caller.
    const rem = fake('issue', watchedColumns, {
      findOne: () => watchedRow,
      updateOne: () => ({ ...row, watchers: [] }),
    });
    const removed = await tableRemove(rem.orm, unwatchOp, userCtx(U1), request({ id: 'i1' }));
    expect(removed).toEqual({ id: 'i1', teamId: 't1', title: 'Crash on save', watchers: [] });
    expect(rem.calls).toEqual([
      ['findOne', { id: { eq: 'i1' } }],
      ['updateOne', 'i1', { watchers: { remove: [U1] } }],
    ]);

    // Missing principal -> 401 unauthorized (before any DB read).
    const noAuth = fake('issue', watchedColumns, {});
    expect(await problemOf(tableAdd(noAuth.orm, watchOp, { principal: null, serviceCaller: null } as unknown as RequestContext, request({ id: 'i1' })))).toMatchObject({
      status: 401,
      code: 'unauthorized',
    });
    expect(noAuth.calls).toEqual([]);

    // Non-UUID principal subject -> 403 forbidden.
    const nonUuid = fake('issue', watchedColumns, {});
    expect(await problemOf(tableAdd(nonUuid.orm, watchOp, userCtx('service-bot'), request({ id: 'i1' })))).toMatchObject({
      status: 403,
      code: 'forbidden',
    });

    // Standalone agent without actingFor -> 403 forbidden; agent with user actingFor -> succeeds using actingFor subject!
    const agentNoUser = { principal: { kind: 'agent', subject: U2, permissions: [] }, serviceCaller: null } as unknown as RequestContext;
    expect(await problemOf(tableAdd(nonUuid.orm, watchOp, agentNoUser, request({ id: 'i1' })))).toMatchObject({
      status: 403,
      code: 'forbidden',
    });

    const agentWithUser = {
      principal: { kind: 'agent', subject: U2, permissions: [], actingFor: { kind: 'user', subject: U1 } },
      serviceCaller: null,
    } as unknown as RequestContext;
    const onBehalf = fake('issue', watchedColumns, {
      findOne: () => ({ ...row, watchers: [] }),
      updateOne: () => watchedRow,
    });
    await tableAdd(onBehalf.orm, watchOp, agentWithUser, request({ id: 'i1' }));
    expect(onBehalf.calls[1]).toEqual(['updateOne', 'i1', { watchers: { add: [U1], max: 500 } }]);
  });

  test('tableAdd and tableRemove with {member} enforce parents, row rules, overridePermission, and map ListLimitError / RulesRefusal to 422', async () => {
    // Explicit max and {member} path param with override permission.
    const withOverride = fake('issue', watchedColumns, {
      findOne: () => ({ ...row, watchers: [WIRE_1] }),
      updateOne: () => ({ ...row, watchers: [WIRE_1, WIRE_2] }),
    });
    const out = await tableAdd(withOverride.orm, addWatcherOp, userCtx(U3, ['issues.write']), request({ id: 'i1', member: U2 }));
    expect(out).toEqual({ id: 'i1', teamId: 't1', title: 'Crash on save', watchers: [WIRE_1, WIRE_2] });
    expect(withOverride.calls).toEqual([
      ['findOne', { id: { eq: 'i1' } }],
      ['updateOne', 'i1', { watchers: { add: [U2], max: 5 } }],
    ]);

    // ListLimitError maps to HTTP 422 unprocessable_entity.
    const full = fake('issue', watchedColumns, {
      findOne: () => ({ ...row, watchers: [WIRE_1] }),
      updateOne: () => {
        throw new ListLimitError('watchers', 5);
      },
    });
    expect(await problemOf(tableAdd(full.orm, addWatcherOp, userCtx(U1, ['issues.write']), request({ id: 'i1', member: U2 })))).toEqual({
      status: 422,
      code: 'unprocessable_entity',
      detail: 'watchers holds at most 5 entries',
    });

    // Behavior-table RulesRefusal(422) maps cleanly to HTTP 422.
    const coreFull = fake('issue', watchedColumns, {
      findOne: () => ({ ...row, watchers: [WIRE_1] }),
      updateOne: () => {
        throw new RulesRefusal({ code: 'invalid_instance', class: 'InstanceValidationError', status: 422, message: 'watchers holds at most 5 entries' });
      },
    });
    expect(await problemOf(tableAdd(coreFull.orm, addWatcherOp, userCtx(U1, ['issues.write']), request({ id: 'i1', member: U2 })))).toEqual({
      status: 422,
      code: 'invalid_instance',
      detail: 'watchers holds at most 5 entries',
    });

    // Missing/unreachable row -> 404 without calling updateOne.
    const denied = fake('issue', watchedColumns, { findOne: () => null });
    expect(await problemOf(tableRemove(denied.orm, removeWatcherOp, userCtx(U3), request({ id: 'i1', member: U2 })))).toEqual({
      status: 404,
      code: 'not_found',
      detail: 'Issue not found',
    });
    expect(denied.calls.map(c => c[0])).toEqual(['findOne']);
  });

  test('tableAddCheck and tableRemoveCheck validate existence, caller auth, and max without writing', async () => {
    const capped: TableOperation = { ...addWatcherOp, max: 2 };

    // Full and absent -> 422 without calling updateOne.
    const full = fake('issue', watchedColumns, { findOne: () => ({ ...row, watchers: [WIRE_1, WIRE_2] }) });
    expect(await problemOf(tableAddCheck(full.orm, capped, userCtx(U1, ['issues.write']), request({ id: 'i1', member: U3 })))).toEqual({
      status: 422,
      code: 'unprocessable_entity',
      detail: 'watchers holds at most 2 entries',
    });
    expect(full.calls.map(c => c[0])).toEqual(['findOne']);

    // Already present at max (matching hyphenated U1 against stored base62 WIRE_1!) -> succeeds!
    const idem = fake('issue', watchedColumns, { findOne: () => ({ ...row, watchers: [WIRE_1, WIRE_2] }) });
    await expect(tableAddCheck(idem.orm, capped, userCtx(U1, ['issues.write']), request({ id: 'i1', member: U1 }))).resolves.toBeUndefined();
    expect(idem.calls.map(c => c[0])).toEqual(['findOne']);

    // Under max -> succeeds!
    const room = fake('issue', watchedColumns, { findOne: () => ({ ...row, watchers: [WIRE_1] }) });
    await expect(tableAddCheck(room.orm, capped, userCtx(U1, ['issues.write']), request({ id: 'i1', member: U2 }))).resolves.toBeUndefined();

    // Missing row -> 404 on both checks.
    const gone = fake('issue', watchedColumns, { findOne: () => null });
    expect(await problemOf(tableAddCheck(gone.orm, watchOp, userCtx(U1), request({ id: 'missing' })))).toMatchObject({ status: 404, code: 'not_found' });
    expect(await problemOf(tableRemoveCheck(gone.orm, unwatchOp, userCtx(U1), request({ id: 'missing' })))).toMatchObject({ status: 404, code: 'not_found' });

    // Unauthenticated caller for of: caller -> 401 on both checks.
    const noAuth = fake('issue', watchedColumns, {});
    const anon = { principal: null, serviceCaller: null } as unknown as RequestContext;
    expect(await problemOf(tableAddCheck(noAuth.orm, watchOp, anon, request({ id: 'i1' })))).toMatchObject({ status: 401 });
    expect(await problemOf(tableRemoveCheck(noAuth.orm, unwatchOp, anon, request({ id: 'i1' })))).toMatchObject({ status: 401 });

    // Valid remove check passes read-only.
    const okRemove = fake('issue', watchedColumns, { findOne: () => ({ ...row, watchers: [WIRE_1] }) });
    await expect(tableRemoveCheck(okRemove.orm, unwatchOp, userCtx(U1), request({ id: 'i1' }))).resolves.toBeUndefined();
    expect(okRemove.calls.map(c => c[0])).toEqual(['findOne']);
  });

  test('end-to-end over real SQLite ORM: watch, idempotent repeat preserving _version/updatedAt, max 422, and unwatch', async () => {
    const sqliteClauses: Clauses = {
      eq: '%s = ?%d',
      ne: '%s IS NOT ?%d',
      gt: '%s > ?%d',
      gte: '%s >= ?%d',
      lt: '%s < ?%d',
      lte: '%s <= ?%d',
      ilike: "%s LIKE ?%d ESCAPE '\\'",
      in: '%s IN (%s)',
      noneOf: '(%s IN (%s)) IS NOT 1',
      listContains: `EXISTS (SELECT 1 FROM json_tree(%s) AS _r WHERE CASE WHEN _r.parent IS NULL THEN NOT EXISTS (SELECT 1 FROM json_each(?%d) AS _w WHERE NOT EXISTS (SELECT 1 FROM json_each(_r.value) AS _c WHERE _c.value = _w.value)) ELSE 0 END)`,
      listOverlaps: `EXISTS (SELECT 1 FROM json_each(%s) AS _a JOIN json_each(?%d) AS _b ON _a.value = _b.value)`,
      listEq: `EXISTS (SELECT 1 FROM json_tree(%s) AS _r JOIN json_tree(?%d) AS _w ON _r.parent IS NULL AND _w.parent IS NULL WHERE CASE WHEN _r.parent IS NULL AND _w.parent IS NULL THEN json_array_length(_r.value) = json_array_length(_w.value) AND NOT EXISTS (SELECT 1 FROM json_each(_r.value) AS _a JOIN json_each(_w.value) AS _b ON _a.key = _b.key WHERE _a.value IS NOT _b.value) ELSE 0 END)`,
      isNull: '%s IS NULL',
      isNotNull: '%s IS NOT NULL',
      search: "%s LIKE ?%d ESCAPE '\\'",
      exists: 'EXISTS (%s)',
      notExists: 'NOT EXISTS (%s)',
      set: '%s = ?%d',
      setNull: '%s = NULL',
      pageKey: 'page_key.%s',
      placeholder: '?%d',
      default: '',
      where: ' WHERE ',
      and: ' AND ',
      orderBy: ' ORDER BY ',
      orderTerm: '%s %s',
      limit: ' LIMIT %d',
      offset: ' OFFSET %d',
      setExcluded: '%s = EXCLUDED.%s',
      excluded: 'EXCLUDED.%s',
      changed: '(%s) IS NOT (%s)',
      never: 'FALSE',
      null: 'NULL',
      notIn: '%s NOT IN (%s)',
      or: ' OR ',
      group: '(%s)',
      listAddSet: `%s = (SELECT json_group_array(_v) FROM (SELECT value AS _v FROM json_each(COALESCE(%s, '[]')) UNION ALL SELECT value AS _v FROM json_each(?%d) WHERE value NOT IN (SELECT value FROM json_each(COALESCE(%s, '[]')))))`,
      listAddChanged: `EXISTS (SELECT 1 FROM json_each(?%d) AS _u WHERE _u.value NOT IN (SELECT value FROM json_each(COALESCE(%s, '[]'))))`,
      listAddWithinMax: `(json_array_length(COALESCE(%s, '[]')) + (SELECT count(*) FROM json_each(?%d) AS _u WHERE _u.value NOT IN (SELECT value FROM json_each(COALESCE(%s, '[]'))))) <= ?%d`,
      listRemoveSet: `%s = COALESCE((SELECT json_group_array(_t.value) FROM json_each(COALESCE(%s, '[]')) AS _t WHERE _t.value NOT IN (SELECT value FROM json_each(?%d))), '[]')`,
      listRemoveChanged: `EXISTS (SELECT 1 FROM json_each(COALESCE(%s, '[]')) AS _t WHERE _t.value IN (SELECT value FROM json_each(?%d)))`,
      listPatchSet: `%s = (SELECT json_group_array(_v) FROM (SELECT value AS _v FROM json_each(COALESCE(%s, '[]')) WHERE value NOT IN (SELECT value FROM json_each(?%d)) UNION ALL SELECT value AS _v FROM json_each(?%d) WHERE value NOT IN (SELECT value FROM json_each(COALESCE(%s, '[]')))))`,
      listPatchWithinMax: `(json_array_length(COALESCE(%s, '[]')) - (SELECT count(*) FROM json_each(COALESCE(%s, '[]')) AS _t WHERE _t.value IN (SELECT value FROM json_each(?%d))) + (SELECT count(*) FROM json_each(?%d) AS _u WHERE _u.value NOT IN (SELECT value FROM json_each(COALESCE(%s, '[]'))))) <= ?%d`,
    };
    const cols = '"id", "team_id", "title", "watchers", "updated_at", "_version"';
    const def: OrmDefinition = {
      dialect: 'sqlite',
      clauses: sqliteClauses,
      defaultLimit: 100,
      historyActorCTE: '',
      clearHistoryActor: '',
      tables: {
        issue: {
          name: 'Issue',
          table: 'issue',
          key: 'id',
          columns: [
            { name: 'id', column: 'id', field: 'id', qualified: 'issue.id', key: true, required: true, uuid: true, filter: ['eq'] },
            { name: 'teamId', column: 'team_id', field: 'teamId', qualified: 'issue.team_id', required: true, uuid: true, filter: ['eq'] },
            { name: 'title', column: 'title', field: 'title', qualified: 'issue.title', required: true },
            { name: 'watchers', column: 'watchers', field: 'watchers', qualified: 'issue.watchers', list: true, uuid: true },
            { name: 'updatedAt', column: 'updated_at', field: 'updatedAt', qualified: 'issue.updated_at', timestamp: true, audit: 'updatedAt' },
            { name: '_version', column: '_version', field: '_version', qualified: 'issue._version', int64: true, auto: true, required: true, internal: true },
          ],
          statements: {
            columns: cols,
            qualifiedColumns: cols,
            getOne: `SELECT ${cols} FROM issue WHERE id = ?1`,
            findOne: `SELECT %s FROM issue%s%s LIMIT 1`,
            live: '',
            liveWhere: '',
            liveCondition: '',
            insert: `INSERT INTO issue (%s) VALUES (%s) RETURNING %s`,
            update: `UPDATE issue SET %s WHERE id = ?%d`,
            updatedAt: `updated_at = strftime('%%Y-%%m-%%dT%%H:%%M:%%fZ', 'now')`,
            returning: ` RETURNING ${cols}`,
          } as unknown as TableStatements,
          uniqueKeys: {},
        },
      },
    };
    const ISSUE_ID = '00000000-0000-4000-8000-000000000099';
    const TEAM_ID = '00000000-0000-4000-8000-000000000010';
    const db = openSqlite(':memory:');
    try {
      await db.exec(
        'CREATE TABLE issue (id TEXT PRIMARY KEY, team_id TEXT NOT NULL, title TEXT NOT NULL, watchers TEXT, updated_at TEXT, _version INTEGER NOT NULL DEFAULT 1)'
      );
      for (const ddl of bumpVersion('issue', 'sqlite')) await db.exec(ddl);
      const orm = sqliteOrm<{ issue: { createOne(i: Record<string, unknown>): Promise<Record<string, unknown>>; getOne(id: string): Promise<Record<string, unknown>> } }>(db, def);
      await orm.issue.createOne({ id: ISSUE_ID, teamId: TEAM_ID, title: 'Ship #814' });

      const cappedAdd: TableOperation = { ...addWatcherOp, max: 2 };

      // U1 watches the issue via of: 'caller'.
      const v1 = (await tableAdd(orm, watchOp, userCtx(U1), request({ id: ISSUE_ID }))) as Record<string, unknown>;
      expect(v1.watchers).toEqual([WIRE_1]);
      await db.exec(`UPDATE issue SET updated_at = '2025-02-02T00:00:00.000Z' WHERE id = '${ISSUE_ID}'`);
      const snap = await orm.issue.getOne(ISSUE_ID);

      // Repeat watch is idempotent: preserves _version and updated_at!
      const v1Repeat = (await tableAdd(orm, watchOp, userCtx(U1), request({ id: ISSUE_ID }))) as Record<string, unknown>;
      expect(v1Repeat.watchers).toEqual([WIRE_1]);
      const afterRepeat = await orm.issue.getOne(ISSUE_ID);
      expect(afterRepeat._version).toBe(snap._version);
      expect((afterRepeat.updatedAt as Date).toISOString()).toBe('2025-02-02T00:00:00.000Z');

      // U3 (not watching, no override) gets 404 on addIssueWatcher (by: ['watchers']).
      expect(await problemOf(tableAdd(orm, cappedAdd, userCtx(U3), request({ id: ISSUE_ID, member: U2 })))).toMatchObject({
        status: 404,
        code: 'not_found',
      });

      // U1 (already watching) adds U2 -> reaches max 2.
      const v2 = (await tableAdd(orm, cappedAdd, userCtx(U1), request({ id: ISSUE_ID, member: U2 }))) as Record<string, unknown>;
      expect(v2.watchers).toEqual([WIRE_1, WIRE_2]);

      // Adding U3 past max 2 -> 422 on both tableAddCheck and tableAdd!
      expect(await problemOf(tableAddCheck(orm, cappedAdd, userCtx(U1), request({ id: ISSUE_ID, member: U3 })))).toEqual({
        status: 422,
        code: 'unprocessable_entity',
        detail: 'watchers holds at most 2 entries',
      });
      expect(await problemOf(tableAdd(orm, cappedAdd, userCtx(U1), request({ id: ISSUE_ID, member: U3 })))).toEqual({
        status: 422,
        code: 'unprocessable_entity',
        detail: 'watchers holds at most 2 entries',
      });

      // U1 unwatches -> only WIRE_2 remains; repeat unwatch is idempotent (preserves _version).
      const afterUnwatch = (await tableRemove(orm, unwatchOp, userCtx(U1), request({ id: ISSUE_ID }))) as Record<string, unknown>;
      expect(afterUnwatch.watchers).toEqual([WIRE_2]);
      const vAfterUnwatch = (await orm.issue.getOne(ISSUE_ID))._version;
      await tableRemove(orm, unwatchOp, userCtx(U1), request({ id: ISSUE_ID }));
      expect((await orm.issue.getOne(ISSUE_ID))._version).toBe(vAfterUnwatch);
    } finally {
      db.close();
    }
  });
});

describe('copyTableFilter whole-filter helper (D112)', () => {
  interface HandWrittenFilter {
    readonly title?: { readonly eq?: string; readonly contains?: string };
    readonly priority?: { readonly gte?: number; readonly ne?: number; readonly isNull?: boolean };
    readonly teamKey?: { readonly eq?: string; readonly ne?: string; readonly isNull?: boolean };
    readonly commentBody?: { readonly contains?: string; readonly notIn?: readonly string[]; readonly isNull?: boolean };
    readonly or?: readonly Omit<HandWrittenFilter, 'or'>[];
  }

  interface FakeIssueOrmFilter {
    title?: { eq?: string; ilike?: string };
    priority?: { gte?: number; ne?: number; isNull?: boolean };
    allOf?: FakeIssueOrmFilter[];
    anyOf?: FakeIssueOrmFilter[];
    not?: FakeIssueOrmFilter;
    team?: { key?: { eq?: string; isNull?: boolean } };
    comments?: { body?: { ilike?: string; in?: readonly string[]; isNull?: boolean } };
  }

  test('copies plain fields, escapes contains, lowers relation paths, and converts OR groups into typed ORM filter', () => {
    const filter: HandWrittenFilter = {
      title: { contains: '50%_done\\now' },
      priority: { gte: 2, ne: 5 },
      teamKey: { eq: 'ENG', ne: 'OPS', isNull: true },
      commentBody: { contains: 'urgent_bug', notIn: ['spam'], isNull: false },
      or: [
        { title: { eq: 'Alpha' }, teamKey: { eq: 'CORE' } },
        { priority: { isNull: true } },
      ],
    };
    const ormFilter = copyTableFilter<FakeIssueOrmFilter>(filter, {
      teamKey: { path: 'team.key', required: true },
      commentBody: { path: 'comments.body', required: false },
    });
    expect(ormFilter).toEqual({
      title: { ilike: '50\\%\\_done\\\\now' },
      priority: { gte: 2, ne: 5 },
      allOf: [
        { team: { key: { eq: 'ENG' } } },
        { not: { team: { key: { eq: 'OPS' } } } },
        { not: { team: {} } },
        { comments: { body: { ilike: 'urgent\\_bug' } } },
        { not: { comments: { body: { in: ['spam'] } } } },
        { comments: { body: { isNull: false } } },
        {
          anyOf: [
            { title: { eq: 'Alpha' }, allOf: [{ team: { key: { eq: 'CORE' } } }] },
            { priority: { isNull: true } },
          ],
        },
      ],
    });
  });

  test('returns empty filter when no fields are set and ignores undefined members', () => {
    const filter: HandWrittenFilter = { title: undefined, or: [] };
    expect(copyTableFilter<FakeIssueOrmFilter>(filter)).toEqual({});
  });
});

describe('table operations: version fencing, PUT upsert, and nested views (#679)', () => {
  const ctxWithHeaders = (headers: Record<string, string>, principal?: RequestContext['principal']): RequestContext => ({
    requestId: 'req-679',
    headers: new Headers(headers),
    operation: { name: 'getIssueDetail', method: 'GET', path: '/issues/{id}', auth: true },
    principal: principal ?? { subject: '00000000-0000-4000-8000-000000000001', permissions: [] },
  });

  test('tableUpdate and tableDelete fence on If-Match / expectedVersion and map VersionConflictError to 409', async () => {
    const updateOp: TableOperation = {
      kind: 'update',
      type: 'Issue',
      repository: 'issue',
      key: 'id',
      view: ['id', 'title'],
      body: ['title'],
    };
    const deleteOp: TableOperation = {
      kind: 'delete',
      type: 'Issue',
      repository: 'issue',
      key: 'id',
      view: ['id', 'title'],
    };
    const versionedCols = [
      { name: 'id', column: 'id', key: true, required: true },
      { name: 'title', column: 'title', required: true },
      { name: '_version', column: '_version', int64: true, auto: true, required: true, internal: true },
    ];

    let expectedSeen: number | undefined;
    const makeOrm = (mode: 'ok' | 'conflict') => {
      const repo = {
        def: { name: 'Issue', table: 'issue', key: 'id', columns: versionedCols },
        findOne: async () => ({ id: 'i1', title: 'Old', _version: 3 }),
        updateOne: async () => ({ id: 'i1', title: 'Unfenced', _version: 4 }),
        updateOneIfVersion: async (_key: unknown, expected: number, patch: Record<string, unknown>) => {
          expectedSeen = expected;
          if (mode === 'conflict') throw new VersionConflictError('Issue', 'i1', expected, 4);
          return { id: 'i1', title: patch.title ?? 'Old', _version: expected + 1 };
        },
        deleteOne: async () => {},
        deleteOneIfVersion: async (_key: unknown, expected: number) => {
          expectedSeen = expected;
          if (mode === 'conflict') throw new VersionConflictError('Issue', 'i1', expected, 4);
        },
      };
      const tx = { issue: repo, asSystem: () => ({ issue: repo }) };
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

    // Explicit If-Match matching row._version calls updateOneIfVersion with 3.
    expectedSeen = undefined;
    const updated = await tableUpdate(makeOrm('ok'), updateOp, ctxWithHeaders({ 'if-match': '"3"' }), request({ id: 'i1' }, { title: 'New' }));
    expect(updated).toEqual({ id: 'i1', title: 'New' });
    expect(expectedSeen).toBe(3);

    // Explicit If-Match stale against liveRow._version -> 409 without even calling write!
    const staleBeforeWrite = await problemOf(
      tableUpdate(makeOrm('ok'), updateOp, ctxWithHeaders({ 'if-match': 'W/"2"' }), request({ id: 'i1' }, { title: 'Stale' }))
    );
    expect(staleBeforeWrite).toMatchObject({ status: 409, code: 'conflict' });

    // Concurrent write conflict during updateOneIfVersion -> 409.
    const concurrentUpdate = await problemOf(
      tableUpdate(makeOrm('conflict'), updateOp, ctxWithHeaders({}), request({ id: 'i1' }, { title: 'Race' }))
    );
    expect(concurrentUpdate).toMatchObject({ status: 409, code: 'conflict' });
    expect(expectedSeen).toBe(3);

    // Concurrent write conflict during deleteOneIfVersion -> 409.
    const concurrentDelete = await problemOf(
      tableDelete(makeOrm('conflict'), deleteOp, ctxWithHeaders({ 'if-match': '"3"' }), request({ id: 'i1' }))
    );
    expect(concurrentDelete).toMatchObject({ status: 409, code: 'conflict' });

    // Malformed If-Match -> 400 bad_request.
    const malformed = await problemOf(
      tableUpdate(makeOrm('ok'), updateOp, ctxWithHeaders({ 'if-match': '"not-a-number"' }), request({ id: 'i1' }, { title: 'X' }))
    );
    expect(malformed).toMatchObject({ status: 400, code: 'bad_request' });

    // Check handlers mirror version checks too.
    expect(
      await problemOf(tableUpdateCheck(makeOrm('ok'), updateOp, ctxWithHeaders({ 'if-match': '"2"' }), request({ id: 'i1' }, { title: 'X' })))
    ).toMatchObject({ status: 409, code: 'conflict' });
    expect(
      await problemOf(tableDeleteCheck(makeOrm('ok'), deleteOp, ctxWithHeaders({ 'if-match': '"2"' }), request({ id: 'i1' })))
    ).toMatchObject({ status: 409, code: 'conflict' });
  });

  test('tableUpsert inserts or replaces by key, clears omitted nullable fields, and enforces required columns', async () => {
    const upsertOp: TableOperation = {
      kind: 'upsert',
      type: 'Team',
      repository: 'team',
      key: 'id',
      view: ['id', 'name', 'note'],
      body: ['name', 'note'],
    };
    const teamCols = [
      { name: 'id', column: 'id', key: true, required: true },
      { name: 'name', column: 'name', required: true },
      { name: 'note', column: 'note' },
    ];
    let captured: { input: Record<string, unknown>; on: readonly string[]; update: Record<string, unknown> } | undefined;
    const repo = {
      def: { name: 'Team', table: 'team', key: 'id', columns: teamCols },
      findOne: async () => null,
      upsertOne: async (input: Record<string, unknown>, on: readonly string[], update: Record<string, unknown>) => {
        captured = { input, on, update };
        return { id: input.id, name: input.name, note: update.note ?? null };
      },
    };
    const tx = { team: repo, asSystem: () => ({ team: repo }) };
    const orm = {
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

    // Omitting optional nullable field `note` sets update.note = null on PUT replace.
    const res = await tableUpsert(orm, upsertOp, ctxWithHeaders({}), request({ id: 't1' }, { name: 'Core' }));
    expect(res).toEqual({ id: 't1', name: 'Core', note: null });
    expect(captured).toEqual({
      input: { id: 't1', name: 'Core' },
      on: ['id'],
      update: { name: 'Core', note: null },
    });

    // Required column `name`, null or left out, is refused with 400 at member, and the check handler agrees.
    captured = undefined;
    for (const body of [{ name: null }, {}, { note: 'x' }]) {
      for (const put of [tableUpsert, tableUpsertCheck]) {
        expect(await problemOf(put(orm, upsertOp, ctxWithHeaders({}), request({ id: 't1' }, body)))).toMatchObject({
          status: 400,
          errors: { name: [{ validator: 'required', message: 'required field' }] },
        });
      }
    }
    expect(captured).toBeUndefined();
    await expect(tableUpsertCheck(orm, upsertOp, ctxWithHeaders({}), request({ id: 't1' }, { name: 'Core' }))).resolves.toBeUndefined();
  });

  test('nested views via include pass ORM include, project to-one & one-to-many views, and log nested reveals', async () => {
    const readDetailOp: TableOperation = {
      kind: 'read',
      type: 'Issue',
      name: 'getIssueDetail',
      repository: 'issue',
      key: 'id',
      view: ['id', 'title', 'assignee', 'comments'],
      include: {
        assignee: {
          type: 'User',
          key: 'id',
          view: ['id', 'name', 'ssn'],
          decrypted: ['ssn'],
          reveal: { ssn: 'users:reveal' },
        },
        comments: {
          type: 'Comment',
          key: 'id',
          many: true,
          view: ['id', 'body'],
        },
      },
    };
    let includePassed: unknown;
    const accessLogs: Record<string, unknown>[] = [];
    const issueRepo = {
      def: { name: 'Issue', table: 'issue', key: 'id', columns: [{ name: 'id', column: 'id', key: true, required: true }] },
      findOne: async (_filter: unknown, options?: { include?: unknown }) => {
        includePassed = options?.include;
        return {
          id: 'i1',
          title: 'Bug',
          secret: 'dropped',
          assignee: { id: 'u1', name: 'Ada', ssn: new SecretValue('123-45-6789'), internal: true },
          comments: [
            { id: 'c1', body: 'First', raw: 1 },
            { id: 'c2', body: 'Second', raw: 2 },
          ],
        };
      },
    };
    const logRepo = {
      def: { name: 'AccessLog', table: 'access_log', key: 'id', access: 'log', columns: [] },
      createMany: async (rows: Record<string, unknown>[]) => {
        accessLogs.push(...rows);
        return rows;
      },
    };
    const tx = {
      issue: issueRepo,
      accessLog: logRepo,
      asSystem: () => ({ issue: issueRepo, accessLog: logRepo }),
    };
    const orm = {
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

    // Unprivileged caller sees nested ssn masked (SecretValue serializing as "[secret]") and no access log entry.
    const masked = await tableRead(orm, readDetailOp, ctxWithHeaders({}, { subject: 'u-caller', permissions: [] }), request({ id: 'i1' }));
    expect(includePassed).toEqual({ assignee: true, comments: true });
    expect((masked as { assignee: { ssn: unknown } }).assignee.ssn).toBeInstanceOf(SecretValue);
    expect(JSON.parse(JSON.stringify(masked))).toEqual({
      id: 'i1',
      title: 'Bug',
      assignee: { id: 'u1', name: 'Ada', ssn: '[secret]' },
      comments: [
        { id: 'c1', body: 'First' },
        { id: 'c2', body: 'Second' },
      ],
    });
    expect(accessLogs).toHaveLength(0);

    // Privileged caller sees nested ssn opened and access log targets User / u1 / ssn.
    const opened = await tableRead(
      orm,
      readDetailOp,
      ctxWithHeaders({}, { subject: 'u-admin', permissions: ['users:reveal'] }),
      request({ id: 'i1' })
    );
    expect(opened).toEqual({
      id: 'i1',
      title: 'Bug',
      assignee: { id: 'u1', name: 'Ada', ssn: '123-45-6789' },
      comments: [
        { id: 'c1', body: 'First' },
        { id: 'c2', body: 'Second' },
      ],
    });
    expect(accessLogs).toHaveLength(1);
    expect(accessLogs[0]).toMatchObject({
      kind: 'reveal',
      operation: 'getIssueDetail',
      targetType: 'User',
      targetId: 'u1',
      field: 'ssn',
    });
  });
});

describe('an operation under a soft-deleted parent (#1046)', () => {
  const itemColumns = [
    { name: 'id', column: 'id', key: true, required: true, filter: ['eq'] },
    { name: 'docId', column: 'doc_id', required: true, relation: 'Doc', filter: ['eq'] },
    { name: 'folderId', column: 'folder_id', required: true, relation: 'Folder', filter: ['eq'] },
    { name: 'title', column: 'title', required: true },
  ];
  const view = ['id', 'docId', 'title'] as const;
  const under = (kind: TableOperation['kind'], parents: readonly string[] = ['docId']): TableOperation => ({
    kind,
    type: 'Item',
    repository: 'item',
    ...(kind === 'list' || kind === 'create' ? {} : { key: 'id' }),
    parents,
    view,
    ...(kind === 'create' || kind === 'update' || kind === 'upsert' ? { body: ['title'] } : {}),
  });

  /** The repositories of an item under a doc, which keeps deleted rows, and a folder, which keeps none; what each was asked. */
  const ormOf = (doc: unknown, selects = false) => {
    const asked: string[] = [];
    const item = {
      def: { name: 'Item', key: 'id', columns: itemColumns },
      findOne: () => (asked.push('item.findOne'), Promise.resolve({ id: 'i1', docId: 'd1', title: 'First' })),
      findPage: () => (asked.push('item.findPage'), Promise.resolve({ rows: [], next: null })),
      createOne: () => (asked.push('item.createOne'), Promise.resolve({ id: 'i2', docId: 'd1', title: 'Second' })),
      updateOne: () => (asked.push('item.updateOne'), Promise.resolve({ id: 'i1', docId: 'd1', title: 'Renamed' })),
      deleteOne: () => (asked.push('item.deleteOne'), Promise.resolve()),
    };
    // A definition that can select a column (D90), or one written before it could.
    const docDef = { name: 'Doc', key: 'id', softDelete: true, columns: [{ name: 'id', column: 'id', key: true }], ...(selects ? { statements: { selectColumn: 'doc.%s' } } : {}) };
    // The parent is read as the system actor: the caller's own repository of it is not asked.
    const callers = { def: docDef, findOne: () => (asked.push('doc.findOne as the caller'), Promise.resolve(null)) };
    const docs = {
      def: docDef,
      findOne: (filter: unknown, options?: unknown) => {
        asked.push(`doc.findOne ${JSON.stringify(filter)}${options === undefined ? '' : ` ${JSON.stringify(options)}`}`);
        return Promise.resolve(doc);
      },
    };
    const folders = { def: { name: 'Folder', key: 'id', columns: [{ name: 'id', column: 'id', key: true }] }, findOne: () => (asked.push('folder.findOne'), Promise.resolve(null)) };
    const tx = { item, doc: callers, folder: folders, asSystem: () => ({ item, doc: docs, folder: folders }) };
    return {
      asked,
      orm: {
        as() {
          return this;
        },
        withBehaviorCaller() {
          return this;
        },
        transaction<T>(fn: (t: typeof tx) => Promise<T>): Promise<T> {
          return fn(tx);
        },
      },
    };
  };
  const gone = { status: 404, code: 'not_found', detail: 'Doc not found' };
  const probe = 'doc.findOne {"id":{"eq":"d1"}}';

  test('every kind is the 404 of the parent, before it reads or writes a row', async () => {
    const page = { limit: 10 } as Parameters<typeof tableList>[4];
    const runs: [string, (orm: object) => Promise<unknown>][] = [
      ['list', orm => tableList(orm, under('list'), ctx, request({ docId: 'd1' }), page)],
      ['read', orm => tableRead(orm, under('read'), ctx, request({ docId: 'd1', id: 'i1' }))],
      ['create', orm => tableCreate(orm, under('create'), ctx, request({ docId: 'd1' }, { title: 'Second' }))],
      ['update', orm => tableUpdate(orm, under('update'), ctx, request({ docId: 'd1', id: 'i1' }, { title: 'Renamed' }))],
      ['upsert', orm => tableUpsert(orm, under('upsert'), ctx, request({ docId: 'd1', id: 'i1' }, { title: 'Renamed' }))],
      ['delete', orm => tableDelete(orm, under('delete'), ctx, request({ docId: 'd1', id: 'i1' }))],
      ['update check', orm => tableUpdateCheck(orm, under('update'), ctx, request({ docId: 'd1', id: 'i1' }, { title: 'Renamed' }))],
      ['delete check', orm => tableDeleteCheck(orm, under('delete'), ctx, request({ docId: 'd1', id: 'i1' }))],
    ];
    for (const [kind, run] of runs) {
      const { orm, asked } = ormOf(null);
      expect([kind, await problemOf(run(orm))]).toEqual([kind, gone]);
      // The parent's live row alone was read, as the system actor: no includeDeleted, and no row of the item.
      expect([kind, asked]).toEqual([kind, [probe]]);
    }
  });

  test('a live parent serves the operation, and a parent whose table keeps no deleted rows is not read', async () => {
    const live = ormOf({ id: 'd1' });
    expect(await tableRead(live.orm, under('read'), ctx, request({ docId: 'd1', id: 'i1' }))).toEqual({ id: 'i1', docId: 'd1', title: 'First' });
    expect(live.asked).toEqual([probe, 'item.findOne']);
    expect(await tableDelete(live.orm, under('delete'), ctx, request({ docId: 'd1', id: 'i1' }))).toEqual({ id: 'i1', docId: 'd1', title: 'First' });
    expect(live.asked.slice(2)).toEqual([probe, 'item.findOne', 'item.deleteOne']);
    // A folder keeps no deleted rows: its row is there, or the item under it is not.
    const folder = ormOf(null);
    expect(await tableRead(folder.orm, under('read', ['folderId']), ctx, request({ folderId: 'f1', id: 'i1' }))).toEqual({ id: 'i1', docId: 'd1', title: 'First' });
    expect(folder.asked).toEqual(['item.findOne']);
    // Each parent the path names is held to it.
    const both = ormOf(null);
    expect(await problemOf(tableRead(both.orm, under('read', ['folderId', 'docId']), ctx, request({ folderId: 'f1', docId: 'd1', id: 'i1' })))).toEqual(gone);
    expect(both.asked).toEqual([probe]);
    // The parent's key alone is read, where its definition can select: no other value of the row, and no encrypted field.
    const selecting = ormOf({ id: 'd1' }, true);
    await tableRead(selecting.orm, under('read'), ctx, request({ docId: 'd1', id: 'i1' }));
    expect(selecting.asked).toEqual([`${probe} {"select":["id"]}`, 'item.findOne']);
    // An operation under no parent reads none.
    const none = ormOf(null);
    expect(await tableRead(none.orm, under('read', []), ctx, request({ id: 'i1' }))).toEqual({ id: 'i1', docId: 'd1', title: 'First' });
    expect(none.asked).toEqual(['item.findOne']);
  });
});
