import { afterAll, beforeAll, describe, expect, setSystemTime, test } from 'bun:test';
import pg from 'pg';
import { ormOf } from './orm-postgres';
import { NotFoundError, VersionConflictError, type Clauses, type Orm, type OrmDefinition, type TableDefinition, type WriteOptions } from './orm';
import { RulesRefusal, withRulesCore, type BehaviorEvents, type CoreReadRequest, type CoreRowWrite, type RulesCallOptions, type RulesCore, type RulesLayout, type RulesTableCallOptions } from './rules';
import { bumpVersion, rulesCore, rulesDsn } from './rules.testing';
import { uuidToDb } from './uuid';

// The generated repositories' runtime over a table that composes Workflow
// on status (D103), as tsgen writes its definition and layout
// (internal/generator/tsgen's fixture-workflow-db golden): createOne,
// updateOne and deleteOne go through the core in a transaction, an upsert
// inserts what the core's create gives a row and updates a row its key
// holds through the core's update, and orm.order.status holds Workflow's
// operations; and over a table that implements Constants and StateRules
// beside its Workflow, with no sub-table and a unique key, whose upserts
// are held to the rules those uses hold an update to (D104); and a
// repository's runEvent, which spends a worker's claim of a message of the
// table's event queue, written here by hand as the adapter writes one, and
// runs the project's handler in one transaction with it (D104); and an
// operation of the table as a whole, which a use's member holds with no key
// and the repository runs as a command without a row (D104). Postgres
// alone, the ORM's one dialect. Skipped without
// SUPERSCHEMATIC_RULES_TEST_DATABASE_URL; the generated package's own
// end-to-end test runs the generated definition itself.

/** The clauses tsgen writes for Postgres, which an upsert's statements are built from. */
const clauses: Clauses = {
  eq: '%s = $%d',
  gt: '%s > $%d',
  gte: '%s >= $%d',
  lt: '%s < $%d',
  lte: '%s <= $%d',
  ilike: '%s ILIKE $%d',
  in: '%s IN (%s)',
  isNull: '%s IS NULL',
  isNotNull: '%s IS NOT NULL',
  search: "%s ILIKE $%d ESCAPE '\\'",
  exists: 'EXISTS (%s)',
  notExists: 'NOT EXISTS (%s)',
  set: '%s = $%d',
  setNull: '%s = NULL',
  pageKey: 'page_key.%s',
  placeholder: '$%d',
  default: 'DEFAULT',
  or: ' OR ',
  group: '(%s)',
  where: ' WHERE ',
  and: ' AND ',
  orderBy: ' ORDER BY ',
  orderTerm: '%s %s',
  limit: ' LIMIT %d',
  offset: ' OFFSET %d',
  setExcluded: '%s = EXCLUDED.%s',
  excluded: 'EXCLUDED.%s',
  changed: '(%s) IS DISTINCT FROM (%s)',
  never: 'FALSE',
  null: 'NULL',
  notIn: '%s NOT IN (%s)',
};

const columnList = '"id", "title", "status", "status_entered_at", "updated_at", "_version"';

const orderTable: TableDefinition = {
  name: 'Order',
  table: '"order"',
  key: 'id',
  columns: [
    { name: 'id', column: 'id', field: 'id', qualified: '"order".id', uuid: true, key: true, auto: true, required: true },
    { name: 'title', column: 'title', field: 'title', qualified: '"order".title', required: true },
    { name: 'status', column: 'status', field: 'status', qualified: '"order".status', required: true },
    { name: 'statusEnteredAt', column: 'status_entered_at', field: 'statusEnteredAt', qualified: '"order".status_entered_at', timestamp: true },
    { name: 'updatedAt', column: 'updated_at', field: 'updatedAt', qualified: '"order".updated_at', timestamp: true, audit: 'updatedAt' },
    { name: '_version', column: '_version', field: '_version', qualified: '"order"._version', int64: true, auto: true, required: true, internal: true },
  ],
  statements: {
    columns: columnList,
    qualifiedColumns: '',
    getOne: `SELECT ${columnList} FROM "order" WHERE id = $1`,
    getMany: '',
    live: '',
    liveWhere: '',
    liveCondition: '',
    findOne: '',
    findMany: '',
    count: '',
    page: '',
    pageAfterKey: '',
    pageAfter: '',
    pageOrder: '',
    pageTiebreak: '',
    pageKeyExists: '',
    insert: 'INSERT INTO "order" (%s) VALUES (%s) RETURNING %s',
    insertMany: '',
    update: 'UPDATE "order" SET %s WHERE id = $%d',
    returning: ` RETURNING ${columnList}`,
    updateMany: '',
    updatedAt: 'updated_at = statement_timestamp()',
    updatedBy: 'updated_by = $%d',
    upsert: `INSERT INTO "order" (%s) VALUES %s ON CONFLICT %s DO UPDATE SET %s%s RETURNING ${columnList}, (xmax = 0) AS _inserted`,
    softDelete: '',
    softDeleteMany: '',
    delete: 'DELETE FROM "order" WHERE id = $1',
    deleteMany: '',
  },
  uniqueKeys: {
    id: { conflict: '(id)', keep: 'id = "order".id', rows: `SELECT ${columnList} FROM "order" WHERE (id) IN (%s)` },
  },
};

const ticketColumns = '"id", "title", "status", "status_entered_at", "deleted_at", "_version"';

/** A soft-deletable table that composes Workflow on status. */
const ticketTable: TableDefinition = {
  ...orderTable,
  name: 'Ticket',
  table: 'ticket',
  softDelete: true,
  columns: [
    { name: 'id', column: 'id', field: 'id', qualified: 'ticket.id', uuid: true, key: true, auto: true, required: true },
    { name: 'title', column: 'title', field: 'title', qualified: 'ticket.title', required: true },
    { name: 'status', column: 'status', field: 'status', qualified: 'ticket.status', required: true },
    { name: 'statusEnteredAt', column: 'status_entered_at', field: 'statusEnteredAt', qualified: 'ticket.status_entered_at', timestamp: true },
    { name: 'deletedAt', column: 'deleted_at', field: 'deletedAt', qualified: 'ticket.deleted_at', timestamp: true, audit: 'deletedAt' },
    { name: '_version', column: '_version', field: '_version', qualified: 'ticket._version', int64: true, auto: true, required: true, internal: true },
  ],
  statements: {
    ...orderTable.statements,
    columns: ticketColumns,
    getOne: `SELECT ${ticketColumns} FROM ticket WHERE id = $1`,
    live: ' AND deleted_at IS NULL',
    softDelete: 'UPDATE ticket SET deleted_at = $1 WHERE id = $2 AND deleted_at IS NULL',
  },
};

const flow = {
  initial: 'draft',
  states: ['draft', 'paid', 'shipped'],
  transitions: [
    { from: 'draft', to: 'paid' },
    { from: 'paid', permission: 'orders.ship', to: 'shipped' },
  ],
};

const rules: { types: Record<string, RulesLayout['types'][string]> } = {
  types: {
    Order: {
      type: 'Order',
      table: 'order',
      key: { field: 'id', column: 'id', type: 'Identity.UUID' },
      version: '_version',
      own: [{ field: 'title', column: 'title', type: 'string' }],
      uses: [
        {
          id: 'status',
          behavior: 'Workflow',
          anchor: 'status',
          fields: [
            { name: 'status', field: 'status', column: 'status', type: 'string', value: true },
            { name: 'enteredAt', field: 'statusEnteredAt', column: 'status_entered_at', type: 'Temporal.DateTime', convert: 'epochMillis' },
          ],
          operations: [{ name: 'transition', writes: true }],
        },
      ],
      events: { queue: 'OrderEvent', table: 'order_event_queue', rowKey: 'row_key', use: 'use_id', kind: 'kind', at: 'at', payload: 'payload' },
      spec: { name: 'Order', uses: [{ behavior: 'Workflow', config: flow, anchor: { field: 'status' } }] },
    },
  },
};

rules.types.Ticket = { ...rules.types.Order!, type: 'Ticket', table: 'ticket', live: { column: 'deleted_at' }, spec: { ...rules.types.Order!.spec, name: 'Ticket' } };

const definition: OrmDefinition = { clauses, defaultLimit: 100, historyActorCTE: '', clearHistoryActor: '', tables: { order: orderTable, ticket: ticketTable }, rules };

interface OrderRow {
  id: string;
  title: string;
  status: string;
  statusEnteredAt: Date | null;
  updatedAt: Date;
  _version: number;
}

interface TicketRow {
  id: string;
  status: string;
  deletedAt: Date | null;
  _version: number;
}

interface Upserted<Row> {
  row: Row;
  status: 'inserted' | 'updated' | 'unchanged';
}

interface Repositories {
  readonly ticket: {
    createOne(input: { title: string }): Promise<TicketRow>;
    getOne(id: string): Promise<TicketRow>;
    updateOne(id: string, update: { title?: string }): Promise<TicketRow>;
    deleteOne(id: string): Promise<void>;
    readonly status: { transition(key: string, params: { to: string }, options?: RulesCallOptions): Promise<{ from: string; to: string }> };
  };
  readonly order: BehaviorEvents & {
    createOne(input: { id?: string; title: string }): Promise<OrderRow>;
    createMany(inputs: readonly { id?: string; title: string }[]): Promise<OrderRow[]>;
    getOne(id: string): Promise<OrderRow>;
    updateOne(id: string, update: { title?: string }, options?: WriteOptions): Promise<OrderRow>;
    upsertOne(input: { id?: string; title: string }, on: readonly ['id'], update: { title?: string }): Promise<OrderRow>;
    upsertOneResult(input: { id?: string; title: string }, on: readonly ['id'], update: { title?: string }): Promise<Upserted<OrderRow>>;
    upsertMany(inputs: readonly { id?: string; title: string }[], on: readonly ['id'], update: readonly 'title'[]): Promise<Upserted<OrderRow>[]>;
    deleteOne(id: string, options?: WriteOptions): Promise<void>;
    readonly status: { transition(key: string, params: { to: string }, options?: RulesCallOptions): Promise<{ from: string; to: string }> };
  };
}

describe.skipIf(rulesCore === undefined || rulesDsn === '')('a repository of a table that composes behaviors, on Postgres', () => {
  const schema = `rules_orm_${process.pid}_${Date.now()}`;
  let admin: pg.Pool;
  let pool: pg.Pool;
  let orm: Orm<Repositories>;

  beforeAll(async () => {
    admin = new pg.Pool({ connectionString: rulesDsn, max: 1 });
    await admin.query(`CREATE SCHEMA ${schema}`);
    pool = new pg.Pool({ connectionString: rulesDsn, max: 4, options: `-c search_path=${schema}` });
    await pool.query(`CREATE TABLE "order" (
  id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
  title TEXT NOT NULL,
  status TEXT,
  status_entered_at TIMESTAMPTZ,
  updated_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL,
  _version BIGINT DEFAULT 1 NOT NULL
)`);
    for (const ddl of bumpVersion('order')) await pool.query(ddl);
    await pool.query(`CREATE TABLE ticket (
  id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
  title TEXT NOT NULL,
  status TEXT,
  status_entered_at TIMESTAMPTZ,
  deleted_at TIMESTAMPTZ,
  _version BIGINT DEFAULT 1 NOT NULL
)`);
    for (const ddl of bumpVersion('ticket')) await pool.query(ddl);
    await pool.query(`CREATE TABLE order_event_queue (
  id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
  row_key UUID NOT NULL,
  use_id TEXT NOT NULL,
  kind TEXT NOT NULL,
  at BIGINT NOT NULL,
  payload JSONB,
  state TEXT DEFAULT 'ready' NOT NULL,
  attempts INTEGER DEFAULT 0 NOT NULL,
  due_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL,
  claim_expires_at TIMESTAMPTZ,
  claim_token UUID,
  last_error TEXT,
  created_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL,
  updated_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL
)`);
    orm = ormOf<Repositories>(pool, definition, withRulesCore(null, () => rulesCore!));
  });
  afterAll(async () => {
    await pool?.end();
    await admin?.query(`DROP SCHEMA ${schema} CASCADE`);
    await admin?.end();
  });

  let id: string;

  test("createOne runs Workflow's initializer: the row starts in the initial state, its key made in its wire form", async () => {
    const before = Date.now();
    const row = await orm.order.createOne({ title: 'Desk' });
    id = row.id;
    expect(row.id).toMatch(/^[0-9A-Za-z]{1,22}$/);
    expect(row).toMatchObject({ title: 'Desk', status: 'draft', _version: 1 });
    expect(row.statusEnteredAt!.getTime()).toBeGreaterThanOrEqual(before - 1);
  });

  test('createMany runs a create of the core for each row, in one transaction', async () => {
    const rows = await orm.order.createMany([{ title: 'Bench' }, { title: 'Cabinet' }]);
    expect(rows.map(row => [row.title, row.status, row._version])).toEqual([
      ['Bench', 'draft', 1],
      ['Cabinet', 'draft', 1],
    ]);
  });

  test("a use's operations sit under its id, run as the acting user holding no permissions unless the call names its caller", async () => {
    const before = await orm.order.getOne(id);
    expect(await orm.order.status.transition(id, { to: 'paid' })).toEqual({ from: 'draft', to: 'paid' });
    const paid = await orm.order.getOne(id);
    expect(paid).toMatchObject({ status: 'paid', _version: 2 });
    expect(paid.updatedAt.getTime()).toBeGreaterThanOrEqual(before.updatedAt.getTime());
    await expect(orm.order.status.transition(id, { to: 'shipped' })).rejects.toMatchObject({ code: 'forbidden', status: 403 });
    expect(await orm.order.status.transition(id, { to: 'shipped' }, { caller: { subject: 'sam', permissions: ['orders.ship'] } })).toEqual({ from: 'paid', to: 'shipped' });
  });

  test("the core's update and operation stamp updatedAt from the database's clock, as the insert's default does, so a host clock behind it stamps no row earlier than its insert", async () => {
    // The host's clock an hour behind the database's.
    setSystemTime(new Date(Date.now() - 60 * 60 * 1000));
    try {
      const created = await orm.order.createOne({ title: 'Stool' });
      const updated = await orm.order.updateOne(created.id, { title: 'Bar stool' });
      expect(updated.updatedAt.getTime()).toBeGreaterThanOrEqual(created.updatedAt.getTime());
      expect(await orm.order.status.transition(created.id, { to: 'paid' })).toEqual({ from: 'draft', to: 'paid' });
      const paid = await orm.order.getOne(created.id);
      expect(paid._version).toBe(3);
      expect(paid.updatedAt.getTime()).toBeGreaterThanOrEqual(updated.updatedAt.getTime());
    } finally {
      setSystemTime();
    }
  });

  test("withBehaviorCaller runs the commands as its caller, kept by withUser's copy and a transaction, a call's caller still first, and null unsets it", async () => {
    const shipper = orm.withBehaviorCaller({ subject: 'sam', permissions: ['orders.ship'] });
    const paid = async () => {
      const row = await shipper.order.createOne({ title: 'Crate' });
      expect(await shipper.order.status.transition(row.id, { to: 'paid' })).toEqual({ from: 'draft', to: 'paid' });
      return row.id;
    };
    const first = await paid();
    await expect(orm.order.status.transition(first, { to: 'shipped' })).rejects.toMatchObject({ code: 'forbidden', status: 403 });
    expect(await shipper.withUser('6fe1XoZ0UJpMNNdUOSMC2X').order.status.transition(first, { to: 'shipped' })).toEqual({ from: 'paid', to: 'shipped' });
    const second = await paid();
    expect(await shipper.transaction(tx => tx.order.status.transition(second, { to: 'shipped' }))).toEqual({ from: 'paid', to: 'shipped' });
    const third = await paid();
    await expect(shipper.order.status.transition(third, { to: 'shipped' }, { caller: { subject: 'ann', permissions: [] } })).rejects.toMatchObject({ code: 'forbidden' });
    await expect(shipper.withBehaviorCaller(null).order.status.transition(third, { to: 'shipped' })).rejects.toMatchObject({ code: 'forbidden' });
    await expect(shipper.transaction(async tx => tx.withBehaviorCaller(null).order.status.transition(third, { to: 'shipped' }))).rejects.toMatchObject({ code: 'forbidden' });
    expect(await orm.order.getOne(third)).toMatchObject({ status: 'paid' });
  });

  test('updateOne writes own fields through the core, and refuses an owned one', async () => {
    const row = await orm.order.updateOne(id, { title: 'Chair' });
    expect(row).toMatchObject({ title: 'Chair', status: 'shipped', _version: 4 });
    await expect(orm.order.updateOne(id, { status: 'draft' } as never)).rejects.toMatchObject({ code: 'invalid_instance', status: 422 });
    await expect(orm.order.updateOne(id, { statusEnteredAt: null } as never)).rejects.toBeInstanceOf(RulesRefusal);
    await expect(orm.order.createOne({ title: 'Lamp', status: 'paid' } as never)).rejects.toMatchObject({ code: 'invalid_instance' });
  });

  test("updateOne, deleteOne and an operation present the caller's preconditions to the core, which checks them before it reads the row and writes nothing when it refuses them", async () => {
    const row = await orm.order.createOne({ title: 'Fence' });
    // Workflow takes no precondition (D104): the core refuses an entry for
    // its use, as it would a stale fencing token's, and nothing is written.
    const refused = { status: 400, code: 'invalid_argument', class: 'PreconditionsError', message: 'preconditions of Order: /status: behavior Workflow takes no precondition' };
    await expect(orm.order.updateOne(row.id, { title: 'Gate' }, { preconditions: { status: { token: 1 } } })).rejects.toMatchObject(refused);
    await expect(orm.order.status.transition(row.id, { to: 'paid' }, { preconditions: { status: { token: 1 } } })).rejects.toMatchObject(refused);
    await expect(orm.order.deleteOne(row.id, { preconditions: { status: { token: 1 } } })).rejects.toMatchObject(refused);
    expect(await orm.order.getOne(row.id)).toMatchObject({ title: 'Fence', status: 'draft', _version: 1 });
    // Checked before the row is read: a key no row holds is refused alike,
    // not NotFoundError.
    await expect(orm.order.updateOne('6fe1XoZ0UJpMNNdUOSMC2X', { title: 'x' }, { preconditions: { status: {} } })).rejects.toMatchObject({ code: 'invalid_argument', class: 'PreconditionsError' });
    // None, or an empty set, presents none.
    expect(await orm.order.updateOne(row.id, { title: 'Gate' }, { preconditions: {} })).toMatchObject({ title: 'Gate', _version: 2 });
  });

  test('a precondition given to a write of a table that composes no behaviors throws before anything is written', async () => {
    const row = await orm.order.createOne({ title: 'Plain' });
    // The same tables, with Order left out of the layout: a plain table.
    const plain = ormOf<Repositories>(pool, { ...definition, rules: { types: { Ticket: rules.types.Ticket! } } }, withRulesCore(null, () => rulesCore!));
    const refusal = "orm: preconditions are a behavior table's (D104): Order composes none";
    await expect(plain.order.updateOne(row.id, { title: 'Fenced' }, { preconditions: { Lease: { token: 1 } } })).rejects.toThrow(refusal);
    await expect(plain.order.deleteOne(row.id, { preconditions: { Lease: { token: 1 } } })).rejects.toThrow(refusal);
    expect(await orm.order.getOne(row.id)).toMatchObject({ title: 'Plain', _version: 1 });
    expect(await plain.order.updateOne(row.id, { title: 'Open' }, { preconditions: {} })).toMatchObject({ title: 'Open' });
  });

  test("an upsert inserts a new row with what the core's create gives it, and updates a held row's own fields through the core, its state kept", async () => {
    const before = Date.now();
    const inserted = await orm.order.upsertOneResult({ title: 'Crate' }, ['id'], { title: 'Crate' });
    expect(inserted.status).toBe('inserted');
    expect(inserted.row).toMatchObject({ title: 'Crate', status: 'draft', _version: 1 });
    expect(inserted.row.statusEnteredAt!.getTime()).toBeGreaterThanOrEqual(before - 1);
    expect(await orm.order.status.transition(inserted.row.id, { to: 'paid' })).toEqual({ from: 'draft', to: 'paid' });
    const entered = (await orm.order.getOne(inserted.row.id)).statusEnteredAt!.getTime();

    // The conflict branch writes nothing, so the core's update moves the
    // version once.
    const updated = await orm.order.upsertOneResult({ id: inserted.row.id, title: 'Crate' }, ['id'], { title: 'Box' });
    expect(updated.status).toBe('updated');
    expect(updated.row).toMatchObject({ id: inserted.row.id, title: 'Box', status: 'paid', _version: 3 });
    expect(updated.row.statusEnteredAt!.getTime()).toBe(entered);
    expect(await orm.order.upsertOne({ id: inserted.row.id, title: 'Crate' }, ['id'], { title: 'Bin' })).toMatchObject({ title: 'Bin', status: 'paid', _version: 4 });

    const many = await orm.order.upsertMany([{ id: inserted.row.id, title: 'Tub' }, { title: 'Tray' }], ['id'], ['title']);
    expect(many.map(result => [result.status, result.row.title, result.row.status, result.row._version])).toEqual([
      ['updated', 'Tub', 'paid', 5],
      ['inserted', 'Tray', 'draft', 1],
    ]);
    expect(many[1]!.row.statusEnteredAt).toBeInstanceOf(Date);
  });

  test('an upsert that names an owned field is refused, in its input as createOne refuses it and in its update, and writes nothing', async () => {
    const repo = orm.order as any;
    await expect(repo.upsertOne({ title: 'Lamp', status: 'paid' }, ['id'], { title: 'Lamp' })).rejects.toMatchObject({ code: 'invalid_instance' });
    await expect(repo.upsertOne({ title: 'Lamp' }, ['id'], { status: 'paid' })).rejects.toThrow(
      'orm: upsertOne of Order sets the fields an update sets, not "status", which behavior Workflow on status owns (D103): only its operations change it'
    );
    await expect(repo.upsertMany([{ title: 'Lamp' }], ['id'], ['statusEnteredAt'])).rejects.toThrow(
      'orm: upsertMany of Order sets the fields an update sets, not "statusEnteredAt", which behavior Workflow on status owns (D103): only its operations change it'
    );
    const [{ lamps }] = (await pool.query(`SELECT COUNT(*)::int AS lamps FROM "order" WHERE title = 'Lamp'`)).rows;
    expect(lamps).toBe(0);
  });

  test('an update and a delete of a key no row holds throw NotFoundError, and deleteOne takes the row through the core', async () => {
    const ghost = '6fe1XoZ0UJpMNNdUOSMC2X';
    await expect(orm.order.updateOne(ghost, { title: 'x' })).rejects.toBeInstanceOf(NotFoundError);
    await expect(orm.order.deleteOne(ghost)).rejects.toBeInstanceOf(NotFoundError);
    await orm.order.deleteOne(id);
    await expect(orm.order.getOne(id)).rejects.toBeInstanceOf(NotFoundError);
  });

  test("a command runs in the caller's transaction: a refusal leaves it going on, and its rollback undoes the command", async () => {
    let kept: string | undefined;
    await expect(
      orm.transaction(async tx => {
        const row = await tx.order.createOne({ title: 'Shelf' });
        kept = row.id;
        await expect(tx.order.status.transition(row.id, { to: 'shipped' })).rejects.toMatchObject({ code: 'vetoed' });
        expect(await tx.order.status.transition(row.id, { to: 'paid' })).toEqual({ from: 'draft', to: 'paid' });
        throw new Error('roll back');
      })
    ).rejects.toThrow('roll back');
    await expect(orm.order.getOne(kept!)).rejects.toBeInstanceOf(NotFoundError);
  });

  test("runEvent spends a claimed event and runs the handler in one transaction: a handler that writes commits with the spend, and one that fails rolls the spend back", async () => {
    const row = await orm.order.createOne({ title: 'Bell' });
    // A message of the table's event queue as the adapter writes one, and a
    // worker's claim of it as its claim statement makes one.
    const queued = async (): Promise<string> =>
      (await pool.query(`INSERT INTO order_event_queue (row_key, use_id, kind, at, payload) VALUES ($1, 'status', 'rang', 1, '{"n": 1}') RETURNING id::text AS id`, [uuidToDb(row.id)])).rows[0].id;
    const claimed = async (id: string) => {
      const token = crypto.randomUUID();
      await pool.query(`UPDATE order_event_queue SET state = 'claimed', claim_token = $1, attempts = attempts + 1 WHERE id = $2`, [token, id]);
      return { id, token };
    };
    const messages = async () => (await pool.query(`SELECT id::text AS id, state FROM order_event_queue WHERE row_key = $1 ORDER BY created_at, id`, [uuidToDb(row.id)])).rows;
    const event = { rowKey: row.id, useId: 'status', kind: 'rang', at: 1, payload: { n: 1 } };

    const first = await claimed(await queued());
    const run = await orm.transaction(tx => tx.order.runEvent(event, { claim: first }, async () => void (await tx.order.updateOne(row.id, { title: 'Rung' }))));
    expect(run).toEqual({ ran: true });
    expect(await messages()).toEqual([]);
    expect(await orm.order.getOne(row.id)).toMatchObject({ title: 'Rung', _version: 2 });

    // A handler that fails rolls back its writes and the spend: the message
    // stays claimed, for the worker to fail.
    const second = await claimed(await queued());
    await expect(
      orm.transaction(tx =>
        tx.order.runEvent(event, { claim: second }, async () => {
          await tx.order.updateOne(row.id, { title: 'Lost' });
          throw new Error('the agent was not told');
        })
      )
    ).rejects.toThrow('the agent was not told');
    expect(await messages()).toEqual([{ id: second.id, state: 'claimed' }]);
    expect(await orm.order.getOne(row.id)).toMatchObject({ title: 'Rung', _version: 2 });

    // A claim another worker holds runs nothing; the one that holds it
    // spends it, in a transaction runEvent opens.
    let handled = 0;
    expect(await orm.order.runEvent(event, { claim: { id: second.id, token: crypto.randomUUID() } }, async () => void handled++)).toEqual({ ran: false, why: 'claim lost' });
    expect(handled).toBe(0);
    expect(await orm.order.runEvent(event, { claim: second }, async () => void handled++)).toEqual({ ran: true });
    expect(handled).toBe(1);
    expect(await messages()).toEqual([]);
  });

  test('a raw SQL write of an owned column is never refused', async () => {
    const row = await orm.order.createOne({ title: 'Stool' });
    expect(await orm.exec(`UPDATE "order" SET status = 'shipped' WHERE id = $1`, [uuidToDb(row.id)])).toBe(1);
    expect((await orm.order.getOne(row.id)).status).toBe('shipped');
  });

  test("deleteOne of a soft-deletable table stamps the live row deleted through the core, held to its version", async () => {
    const acting = orm.withUser('6fe1XoZ0UJpMNNdUOSMC2X');
    const ticket = await acting.ticket.createOne({ title: 'Leak' });
    await acting.ticket.deleteOne(ticket.id);
    await expect(acting.ticket.getOne(ticket.id)).rejects.toBeInstanceOf(NotFoundError);
    await expect(acting.ticket.deleteOne(ticket.id)).rejects.toBeInstanceOf(NotFoundError);
    const [row] = (await pool.query('SELECT status, deleted_at, _version FROM ticket WHERE id = $1', [uuidToDb(ticket.id)])).rows;
    expect(row.status).toBe('draft');
    expect(row.deleted_at).toBeInstanceOf(Date);
    expect(Number(row._version)).toBe(2);
  });

  test('an operation and an update of a soft-deleted row throw NotFoundError and write nothing, inside a transaction whose caller goes on', async () => {
    const acting = orm.withUser('6fe1XoZ0UJpMNNdUOSMC2X');
    const ticket = await acting.ticket.createOne({ title: 'Drip' });
    await acting.ticket.deleteOne(ticket.id);
    const stored = async () => (await pool.query('SELECT title, status, deleted_at, _version FROM ticket WHERE id = $1', [uuidToDb(ticket.id)])).rows[0];
    const gone = await stored();
    await expect(acting.ticket.status.transition(ticket.id, { to: 'paid' })).rejects.toBeInstanceOf(NotFoundError);
    await acting.transaction(async tx => {
      await expect(tx.ticket.status.transition(ticket.id, { to: 'paid' })).rejects.toBeInstanceOf(NotFoundError);
      await expect(tx.ticket.updateOne(ticket.id, { title: 'Changed' })).rejects.toBeInstanceOf(NotFoundError);
    });
    expect(await stored()).toEqual(gone);
    expect(gone).toMatchObject({ title: 'Drip', status: 'draft' });
    expect(Number(gone._version)).toBe(2);
  });

  test("an operation of the table as a whole sits under its use's member with no key, and runs in a transaction as a command without a row, as the call's caller (D104)", async () => {
    // A core of the test's own for the table's operation sweep, the real
    // one for the rest: it reads every live Order whose title is
    // params.title, moves each to paid held to the version it read, and
    // answers their keys and who called.
    const sweeping: RulesCore = {
      run(spec, command, answers = {}) {
        const action = command.action;
        if (action.kind !== 'tableOperation') return rulesCore!.run(spec, command, answers);
        const request: CoreReadRequest = { kind: 'rows', type: 'Order', equal: { title: (action.params as { title: string }).title }, limit: 500 };
        const read = (answers.reads ?? []).find(known => JSON.stringify(known.request) === JSON.stringify(request));
        if (read === undefined || !('linked' in read.answer)) return { read: [request] };
        const rows = read.answer.linked.rows;
        const writes: CoreRowWrite[] = rows.map(({ key, row }) => ({ kind: 'update', type: 'Order', key, expectedVersion: row.version, own: {}, owned: { status: { status: 'paid' } } }));
        return { done: { changed: { rows: writes, subRows: [], events: [], deadlines: [], result: { swept: rows.map(row => row.key).sort(), by: command.caller.subject } } } };
      },
    };
    const use = rules.types.Order!.uses[0]!;
    const layout: RulesLayout = { types: { ...rules.types, Order: { ...rules.types.Order!, uses: [{ ...use, operations: [...use.operations, { name: 'sweep', writes: true, table: true }] }] } } };
    interface Sweeping {
      readonly order: {
        createOne(input: { title: string }): Promise<OrderRow>;
        getOne(id: string): Promise<OrderRow>;
        readonly status: {
          transition(key: string, params: { to: string }, options?: RulesCallOptions): Promise<{ from: string; to: string }>;
          sweep(params: { title: string }, options?: RulesTableCallOptions): Promise<{ swept: string[]; by: string }>;
        };
      };
    }
    const sweeper = ormOf<Sweeping>(pool, { ...definition, rules: layout }, withRulesCore(null, () => sweeping));
    const swept = [await sweeper.order.createOne({ title: 'Sweep me' }), await sweeper.order.createOne({ title: 'Sweep me' })];
    const spared = await sweeper.order.createOne({ title: 'Spare me' });
    expect(await sweeper.order.status.sweep({ title: 'Sweep me' }, { caller: { subject: 'sam', permissions: [] } })).toEqual({ swept: swept.map(row => row.id).sort(), by: 'sam' });
    for (const row of swept) expect(await sweeper.order.getOne(row.id)).toMatchObject({ status: 'paid', _version: 2 });
    expect(await sweeper.order.getOne(spared.id)).toMatchObject({ status: 'draft', _version: 1 });
    // In a transaction of the caller's, as its acting user, and a row's own
    // operation beside it keeps its key.
    expect(await sweeper.withUser('6fe1XoZ0UJpMNNdUOSMC2X').transaction(tx => tx.order.status.sweep({ title: 'Spare me' }))).toEqual({ swept: [spared.id], by: '6fe1XoZ0UJpMNNdUOSMC2X' });
    expect(await sweeper.order.status.sweep({ title: 'Nobody' })).toEqual({ swept: [], by: '' });
    expect(await sweeper.order.getOne(spared.id)).toMatchObject({ status: 'paid', _version: 2 });
  });

  test('an ORM opened with no core refuses a write of the table, and a use named as a member of the repository is refused', async () => {
    const bare = ormOf<Repositories>(pool, definition);
    await expect(bare.order.createOne({ title: 'Desk' })).rejects.toThrow('opened with no core');
    const clash: RulesLayout = { types: { Order: { ...rules.types.Order!, uses: [{ ...rules.types.Order!.uses[0]!, id: 'getOne' }] } } };
    expect(() => ormOf(pool, { ...definition, rules: clash })).toThrow("Order's behavior Workflow on getOne would be the repository's own member getOne");
    // A use with no operations, as Reactions has none (D103), adds no
    // member, so none can clash.
    const quiet: RulesLayout = { types: { Order: { ...rules.types.Order!, uses: [...rules.types.Order!.uses, { id: 'Reactions', behavior: 'Reactions', member: 'getOne', fields: [], operations: [] }] } } };
    const repositories = ormOf<Repositories>(pool, { ...definition, rules: quiet });
    expect(Object.keys(repositories.order)).not.toContain('reactions');
    expect(typeof repositories.order.getOne).toBe('function');
  });
});

const itemColumns = '"id", "code", "sku", "title", "owner", "urgent", "plan", "reviewer", "status", "status_entered_at", "updated_at", "deleted_at", "_version"';

/**
 * A soft-deletable table that implements Constants and StateRules beside
 * its Workflow on status (D104), as the fixture-approvals-db golden lays
 * one out, with no sub-table, so it has upserts: by its unique key, code,
 * and by a unique index over lower(sku), an expression.
 */
const itemTable: TableDefinition = {
  ...orderTable,
  name: 'Item',
  table: 'item',
  softDelete: true,
  columns: [
    { name: 'id', column: 'id', field: 'id', qualified: 'item.id', uuid: true, key: true, auto: true, required: true },
    { name: 'code', column: 'code', field: 'code', qualified: 'item.code', required: true },
    { name: 'sku', column: 'sku', field: 'sku', qualified: 'item.sku' },
    { name: 'title', column: 'title', field: 'title', qualified: 'item.title', required: true },
    { name: 'owner', column: 'owner', field: 'owner', qualified: 'item.owner' },
    { name: 'urgent', column: 'urgent', field: 'urgent', qualified: 'item.urgent', boolean: true },
    { name: 'plan', column: 'plan', field: 'plan', qualified: 'item.plan' },
    { name: 'reviewer', column: 'reviewer', field: 'reviewer', qualified: 'item.reviewer' },
    { name: 'status', column: 'status', field: 'status', qualified: 'item.status', required: true },
    { name: 'statusEnteredAt', column: 'status_entered_at', field: 'statusEnteredAt', qualified: 'item.status_entered_at', timestamp: true },
    { name: 'updatedAt', column: 'updated_at', field: 'updatedAt', qualified: 'item.updated_at', timestamp: true, audit: 'updatedAt' },
    { name: 'deletedAt', column: 'deleted_at', field: 'deletedAt', qualified: 'item.deleted_at', timestamp: true, audit: 'deletedAt' },
    { name: '_version', column: '_version', field: '_version', qualified: 'item._version', int64: true, auto: true, required: true, internal: true },
  ],
  statements: {
    ...orderTable.statements,
    columns: itemColumns,
    getOne: `SELECT ${itemColumns} FROM item WHERE id = $1`,
    live: ' AND deleted_at IS NULL',
    liveCondition: 'item.deleted_at IS NULL',
    findOne: 'SELECT %s FROM item%s%s LIMIT 1',
    insert: 'INSERT INTO item (%s) VALUES (%s) RETURNING %s',
    update: 'UPDATE item SET %s WHERE id = $%d',
    returning: ` RETURNING ${itemColumns}`,
    upsert: `INSERT INTO item (%s) VALUES %s ON CONFLICT %s DO UPDATE SET %s%s RETURNING ${itemColumns}, (xmax = 0) AS _inserted`,
    softDelete: 'UPDATE item SET deleted_at = $1 WHERE id = $2 AND deleted_at IS NULL',
    delete: 'DELETE FROM item WHERE id = $1',
  },
  uniqueKeys: {
    id: { conflict: '(id)', keep: 'id = item.id', rows: `SELECT ${itemColumns} FROM item WHERE (id) IN (%s)` },
    code: { conflict: '(code)', keep: 'code = item.code', rows: `SELECT ${itemColumns} FROM item WHERE (code) IN (%s)` },
    sku: {
      conflict: '((lower(sku)))',
      keep: 'sku = item.sku',
      held: `SELECT ${itemColumns} FROM item WHERE (lower(sku)) = (SELECT (lower(sku)) FROM (VALUES (CAST($1 AS TEXT))) AS item (sku))`,
      expression: true,
    },
  },
};

/** Item's owner stays who its create named and urgent only turns true, unless the caller holds items.admin; while it is a draft only its reviewer edits its plan. */
const itemRules: RulesLayout = {
  types: {
    Item: {
      type: 'Item',
      table: 'item',
      key: { field: 'id', column: 'id', type: 'Identity.UUID' },
      version: '_version',
      live: { column: 'deleted_at' },
      own: [
        { field: 'code', column: 'code', type: 'string' },
        { field: 'sku', column: 'sku', type: 'string' },
        { field: 'title', column: 'title', type: 'string' },
        { field: 'owner', column: 'owner', type: 'string' },
        { field: 'urgent', column: 'urgent', type: 'boolean' },
        { field: 'plan', column: 'plan', type: 'string' },
        { field: 'reviewer', column: 'reviewer', type: 'string' },
      ],
      uses: [
        { id: 'Constants', behavior: 'Constants', member: 'constants', fields: [], operations: [] },
        { id: 'StateRules', behavior: 'StateRules', member: 'staterules', fields: [], operations: [] },
        { ...rules.types.Order!.uses[0]!, member: 'status' },
      ],
      spec: {
        name: 'Item',
        uses: [
          { behavior: 'Constants', config: { fields: ['owner'], oneWay: { urgent: 'up' }, permission: 'items.admin' }, anchor: 'type' },
          { behavior: 'StateRules', config: { states: { draft: { frozen: ['plan'], by: ['reviewer'] } } }, anchor: 'type' },
          { behavior: 'Workflow', config: { initial: 'draft', states: ['draft', 'done'], transitions: [{ from: 'draft', to: 'done' }] }, anchor: { field: 'status' } },
        ],
        fields: [
          { name: 'code', type: 'string' },
          { name: 'sku', type: 'string' },
          { name: 'title', type: 'string' },
          { name: 'owner', type: 'string' },
          { name: 'urgent', type: 'boolean' },
          { name: 'plan', type: 'string' },
          { name: 'reviewer', type: 'string' },
        ],
      },
    },
  },
};

const itemDefinition: OrmDefinition = { clauses, defaultLimit: 100, historyActorCTE: '', clearHistoryActor: '', tables: { item: itemTable }, rules: itemRules };

interface ItemRow {
  id: string;
  code: string;
  sku: string | null;
  title: string;
  owner: string | null;
  urgent: boolean | null;
  plan: string | null;
  reviewer: string | null;
  status: string;
  updatedAt: Date;
  _version: number;
}

interface ItemInput {
  code: string;
  sku?: string;
  title: string;
  owner?: string;
  urgent?: boolean;
  plan?: string;
  reviewer?: string;
}

type ItemUpdate = Partial<Omit<ItemInput, 'code' | 'sku'>>;

type ItemKey = readonly ['code'] | readonly ['sku'];

interface ItemRepositories {
  readonly item: {
    deleteOne(id: string): Promise<void>;
    upsertOne(input: ItemInput, on: ItemKey, update: ItemUpdate, options?: { onlyIfChanged?: boolean }): Promise<ItemRow>;
    upsertOneResult(input: ItemInput, on: ItemKey, update: ItemUpdate, options?: { onlyIfChanged?: boolean }): Promise<Upserted<ItemRow>>;
    upsertMany(inputs: readonly ItemInput[], on: ItemKey, update: readonly (keyof ItemUpdate)[], options?: { onlyIfChanged?: boolean }): Promise<Upserted<ItemRow>[]>;
  };
}

describe.skipIf(rulesCore === undefined || rulesDsn === '')('an upsert of a table that implements Constants and StateRules, on Postgres', () => {
  const schema = `rules_orm_upsert_${process.pid}_${Date.now()}`;
  let admin: pg.Pool;
  let pool: pg.Pool;
  let orm: Orm<ItemRepositories>;

  beforeAll(async () => {
    admin = new pg.Pool({ connectionString: rulesDsn, max: 1 });
    await admin.query(`CREATE SCHEMA ${schema}`);
    pool = new pg.Pool({ connectionString: rulesDsn, max: 4, options: `-c search_path=${schema}` });
    await pool.query(`CREATE TABLE item (
  id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
  code TEXT NOT NULL UNIQUE,
  sku TEXT,
  title TEXT NOT NULL,
  owner TEXT,
  urgent BOOLEAN,
  plan TEXT,
  reviewer TEXT,
  status TEXT,
  status_entered_at TIMESTAMPTZ,
  updated_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL,
  deleted_at TIMESTAMPTZ,
  _version BIGINT DEFAULT 1 NOT NULL
)`);
    await pool.query('CREATE UNIQUE INDEX item_lower_sku ON item ((lower(sku)))');
    for (const ddl of bumpVersion('item')) await pool.query(ddl);
    orm = ormOf<ItemRepositories>(pool, itemDefinition, withRulesCore(null, () => rulesCore!));
  });
  afterAll(async () => {
    await pool?.end();
    await admin?.query(`DROP SCHEMA ${schema} CASCADE`);
    await admin?.end();
  });

  /** The row that holds code as the table holds it, read past the ORM; undefined when none does. */
  const stored = async (code: string) => (await pool.query('SELECT title, owner, urgent, plan, reviewer, status, updated_at, deleted_at, _version FROM item WHERE code = $1', [code])).rows[0];

  /** An input whose key, k1, the table holds after the first test. */
  const held: ItemInput = { code: 'k1', title: 'Kettle' };

  test("an upsert of a new key inserts what the core's create gives the row, and one that sets no field leaves the held row as it is", async () => {
    const inserted = await orm.item.upsertOneResult({ code: 'k1', title: 'Kettle', owner: 'ann', urgent: false, plan: 'boil', reviewer: 'rita' }, ['code'], { title: 'Kettle' });
    expect(inserted.status).toBe('inserted');
    expect(inserted.row).toMatchObject({ code: 'k1', title: 'Kettle', owner: 'ann', urgent: false, plan: 'boil', reviewer: 'rita', status: 'draft', _version: 1 });
    const before = await stored('k1');
    const same = await orm.item.upsertOneResult(held, ['code'], {});
    expect(same.status).toBe('unchanged');
    expect(same.row).toMatchObject({ id: inserted.row.id, title: 'Kettle', owner: 'ann', plan: 'boil', _version: 1 });
    // It updates nothing, so the bump trigger never runs: the row keeps its
    // version and its stamp.
    expect(await stored('k1')).toEqual(before);
    const many = await orm.item.upsertMany([held, { code: 'k0', title: 'Tray' }], ['code'], []);
    expect(many.map(result => [result.status, result.row.code, result.row._version])).toEqual([
      ['unchanged', 'k1', 1],
      ['inserted', 'k0', 1],
    ]);
    expect(await stored('k1')).toEqual(before);
  });

  test('an upsert of a held key that changes a constant is refused and leaves the row as it was; a caller with the permission changes it, moving its version once', async () => {
    const before = await stored('k1');
    await expect(orm.item.upsertOne(held, ['code'], { owner: 'bob' })).rejects.toMatchObject({
      code: 'invalid_instance',
      status: 422,
      refusal: { details: { issues: [{ path: 'owner', rule: 'constant' }] } },
    });
    await expect(orm.item.upsertOne(held, ['code'], { title: 'Pot', owner: 'bob' })).rejects.toBeInstanceOf(RulesRefusal);
    expect(await stored('k1')).toEqual(before);
    const keeper = orm.withBehaviorCaller({ subject: 'root', permissions: ['items.admin'] });
    const changed = await keeper.item.upsertOneResult(held, ['code'], { owner: 'bob' });
    expect(changed).toMatchObject({ status: 'updated', row: { owner: 'bob', title: 'Kettle', _version: Number(before._version) + 1 } });
    expect(await stored('k1')).toMatchObject({ owner: 'bob', _version: String(Number(before._version) + 1) });
  });

  test('an upsert that moves a one-way field forward is updated and saved, and one that moves it back is refused and leaves the row as it was', async () => {
    const earlier = await stored('k1');
    const forward = await orm.item.upsertOneResult(held, ['code'], { urgent: true });
    expect(forward).toMatchObject({ status: 'updated', row: { urgent: true, _version: Number(earlier._version) + 1 } });
    const before = await stored('k1');
    expect(before.urgent).toBe(true);
    await expect(orm.item.upsertOne(held, ['code'], { urgent: false })).rejects.toMatchObject({
      code: 'vetoed',
      refusal: { details: { behavior: 'Constants', vetoCode: 'one_way', vetoDetails: { field: 'urgent', direction: 'up' } } },
    });
    expect(await stored('k1')).toEqual(before);
  });

  test('an upsert that changes a frozen field is refused for a caller its by does not name, and saved, stamped, for the subject it names', async () => {
    const before = await stored('k1');
    const frozen = { code: 'vetoed', refusal: { details: { behavior: 'StateRules', vetoCode: 'frozen_fields', vetoDetails: { state: 'draft', fields: ['plan'], by: ['reviewer'] } } } };
    await expect(orm.item.upsertOne(held, ['code'], { plan: 'steep' })).rejects.toMatchObject(frozen);
    await expect(orm.withBehaviorCaller({ subject: 'sam', permissions: [] }).item.upsertOne(held, ['code'], { plan: 'steep' })).rejects.toMatchObject(frozen);
    expect(await stored('k1')).toEqual(before);
    const saved = await orm.withBehaviorCaller({ subject: 'rita', permissions: [] }).item.upsertOneResult(held, ['code'], { plan: 'steep' });
    expect(saved).toMatchObject({ status: 'updated', row: { plan: 'steep', status: 'draft', _version: Number(before._version) + 1 } });
    expect(saved.row.updatedAt.getTime()).toBeGreaterThan(before.updated_at.getTime());
  });

  test('an upsert only if changed whose fields hold its values already is unchanged at its version; one that differs runs through the core', async () => {
    const before = await stored('k1');
    const same = await orm.item.upsertOneResult(held, ['code'], { title: 'Kettle', urgent: true }, { onlyIfChanged: true });
    expect(same.status).toBe('unchanged');
    expect(same.row).toMatchObject({ title: 'Kettle', urgent: true, _version: Number(before._version) });
    expect(await stored('k1')).toEqual(before);
    await expect(orm.item.upsertOne(held, ['code'], { title: 'Pot', urgent: false }, { onlyIfChanged: true })).rejects.toMatchObject({ code: 'vetoed', refusal: { details: { vetoCode: 'one_way' } } });
    expect(await stored('k1')).toEqual(before);
    const differs = await orm.item.upsertOneResult(held, ['code'], { title: 'Teapot', urgent: true }, { onlyIfChanged: true });
    expect(differs).toMatchObject({ status: 'updated', row: { title: 'Teapot', urgent: true, _version: Number(before._version) + 1 } });
  });

  test("upsertMany updates each held row through the core with its input's fields, in the inputs' order, as the repository's caller", async () => {
    const before = await stored('k1');
    const results = await orm.withBehaviorCaller({ subject: 'rita', permissions: [] }).item.upsertMany(
      [
        { code: 'k2', title: 'Cup', owner: 'cy', plan: 'fill', reviewer: 'rita' },
        { code: 'k1', title: 'Kettle', plan: 'pour' },
      ],
      ['code'],
      ['title', 'plan']
    );
    expect(results.map(result => [result.status, result.row.code, result.row.title, result.row.owner, result.row.plan, result.row.status, result.row._version])).toEqual([
      ['inserted', 'k2', 'Cup', 'cy', 'fill', 'draft', 1],
      ['updated', 'k1', 'Kettle', 'bob', 'pour', 'draft', Number(before._version) + 1],
    ]);
    const after = await stored('k1');
    const unchanged = await orm.item.upsertMany([{ code: 'k1', title: 'Kettle', plan: 'pour' }], ['code'], ['title', 'plan'], { onlyIfChanged: true });
    expect(unchanged.map(result => [result.status, result.row._version])).toEqual([['unchanged', Number(after._version)]]);
    expect(await stored('k1')).toEqual(after);
  });

  test("an upsertMany whose second input's held row would change a constant is refused and writes none of the batch", async () => {
    const before = await stored('k1');
    await expect(
      orm.item.upsertMany(
        [
          { code: 'k3', title: 'Jug', owner: 'jo' },
          { code: 'k1', title: 'Kettle', owner: 'zed' },
        ],
        ['code'],
        ['owner']
      )
    ).rejects.toMatchObject({ code: 'invalid_instance', refusal: { details: { issues: [{ path: 'owner', rule: 'constant' }] } } });
    expect(await stored('k3')).toBeUndefined();
    expect(await stored('k1')).toEqual(before);
  });

  test('an upsert of a key a soft-deleted row holds throws NotFoundError and writes nothing', async () => {
    const acting = orm.withUser('6fe1XoZ0UJpMNNdUOSMC2X');
    const row = await acting.item.upsertOne({ code: 'k4', title: 'Lid' }, ['code'], {});
    await acting.item.deleteOne(row.id);
    const gone = await stored('k4');
    expect(gone.deleted_at).toBeInstanceOf(Date);
    await expect(acting.item.upsertOne({ code: 'k4', title: 'Lid' }, ['code'], { title: 'Cap' })).rejects.toBeInstanceOf(NotFoundError);
    await expect(acting.item.upsertOne({ code: 'k4', title: 'Lid' }, ['code'], { title: 'Cap' }, { onlyIfChanged: true })).rejects.toBeInstanceOf(NotFoundError);
    await expect(acting.item.upsertMany([{ code: 'k5', title: 'Tin' }, { code: 'k4', title: 'Cap' }], ['code'], ['title'])).rejects.toBeInstanceOf(NotFoundError);
    await expect(acting.item.upsertOne({ code: 'k4', title: 'Lid' }, ['code'], {})).rejects.toBeInstanceOf(NotFoundError);
    expect(await stored('k4')).toEqual(gone);
    expect(await stored('k5')).toBeUndefined();
  });

  test('an upsert on a key over an expression updates through the core, leaves unchanged rows alone, and supports upsertMany', async () => {
    const mug = await orm.item.upsertOne({ code: 'k6', sku: 's6', title: 'Mug', owner: 'ann' }, ['sku'], {});
    const before = await stored('k6');
    // S6 conflicts with s6 under lower(sku).
    const input = { code: 'k7', sku: 'S6', title: 'Cup', owner: 'ann' };
    // It updates nothing and reads the held row back by the expression's
    // value of the input, so s6 keeps its text, its version and its stamp.
    const kept = await orm.item.upsertOneResult(input, ['sku'], {});
    expect(kept.status).toBe('unchanged');
    expect(kept.row).toMatchObject({ id: mug.id, code: 'k6', sku: 's6', title: 'Mug', _version: 1 });
    expect(await stored('k6')).toEqual(before);
    expect(await stored('k7')).toBeUndefined();
    // An update that changes a constant is still refused through the core.
    await expect(orm.item.upsertOne(input, ['sku'], { owner: 'bob' })).rejects.toMatchObject({
      code: 'invalid_instance',
      refusal: { details: { issues: [{ path: 'owner', rule: 'constant' }] } },
    });
    // An update of title runs through the core, moving version once.
    const updated = await orm.item.upsertOneResult(input, ['sku'], { title: 'Urn' }, { onlyIfChanged: true });
    expect(updated.status).toBe('updated');
    expect(updated.row).toMatchObject({ id: mug.id, code: 'k6', sku: 's6', title: 'Urn', _version: 2 });
    const sameAgain = await orm.item.upsertOneResult(input, ['sku'], { title: 'Urn' }, { onlyIfChanged: true });
    expect(sameAgain.status).toBe('unchanged');
    expect(sameAgain.row._version).toBe(2);
    // upsertMany over lower(sku) inserts new rows and updates conflicting ones through the core.
    const many = await orm.item.upsertMany(
      [
        { code: 'k8', sku: 's8', title: 'Bowl', owner: 'ann' },
        { code: 'k9', sku: 'S6', title: 'Vase', owner: 'ann' },
      ],
      ['sku'],
      ['title'],
      { onlyIfChanged: true }
    );
    expect(many.map(r => [r.status, r.row.sku, r.row.title, r.row._version])).toEqual([
      ['inserted', 's8', 'Bowl', 1],
      ['updated', 's6', 'Vase', 3],
    ]);
  });

  test('Postgres upsertMany without behaviors matches expression keys, DEFAULT and unchanged rows in one batch (#1618)', async () => {
    const { item } = ormOf<ItemRepositories>(pool, { ...itemDefinition, rules: undefined });
    const seed = [
      { code: 'a', sku: 'alpha', title: 'Keep', status: 'draft' },
      { code: 'b', sku: 'beta', title: 'Before', status: 'draft' },
    ];
    await item.upsertMany(seed, ['sku'], ['title']);
    const inputs = [
      { code: 'c', sku: 'BETA', title: 'After', status: 'draft' },
      { code: 'd', title: 'New', status: 'draft' },
      { code: 'e', sku: 'ALPHA', title: 'Keep', status: 'draft' },
    ];
    const results = await item.upsertMany(inputs, ['sku'], ['title'], { onlyIfChanged: true });
    expect(results.map(({ status, row }) => [status, row.code, row.title, row._version])).toEqual([
      ['updated', 'b', 'After', 2],
      ['inserted', 'd', 'New', 1],
      ['unchanged', 'a', 'Keep', 1],
    ]);
  });
});

// A table whose rows hang below one another, a caller's audience on each
// (#1360), over a core this test writes: Nest's delete takes the rows right
// below along, its restore brings them back, and its deadline purges them.
const leafColumns = '"id", "title", "parent_id", "readers", "editors", "agents", "updated_by", "deleted_at", "deleted_by", "_version"';
const leafTable: TableDefinition = {
  ...orderTable,
  name: 'Leaf',
  table: 'leaf',
  softDelete: true,
  hasVersion: true,
  historyActor: true,
  audience: {
    effective: 'leaf.readers',
    agents: 'leaf.agents',
    levels: [
      { level: 'read', effective: 'leaf.readers' },
      { level: 'edit', effective: 'leaf.editors' },
    ],
  },
  columns: [
    { name: 'id', column: 'id', field: 'id', qualified: 'leaf.id', uuid: true, key: true, auto: true, required: true, filter: ['eq', 'in'] },
    { name: 'title', column: 'title', field: 'title', qualified: 'leaf.title', required: true },
    { name: 'parentId', column: 'parent_id', field: 'parentId', qualified: 'leaf.parent_id', uuid: true },
    { name: 'updatedBy', column: 'updated_by', field: 'updatedBy', qualified: 'leaf.updated_by', uuid: true, audit: 'updatedBy' },
    { name: 'deletedAt', column: 'deleted_at', field: 'deletedAt', qualified: 'leaf.deleted_at', timestamp: true, audit: 'deletedAt' },
    { name: 'deletedBy', column: 'deleted_by', field: 'deletedBy', qualified: 'leaf.deleted_by', uuid: true, audit: 'deletedBy' },
    { name: '_version', column: '_version', field: '_version', qualified: 'leaf._version', int64: true, auto: true, required: true, internal: true },
  ],
  statements: {
    ...orderTable.statements,
    columns: leafColumns,
    getOne: `SELECT ${leafColumns} FROM leaf WHERE id = $1`,
    live: ' AND deleted_at IS NULL',
    liveCondition: 'leaf.deleted_at IS NULL',
    deleted: ' AND deleted_at IS NOT NULL',
    deletedCondition: 'leaf.deleted_at IS NOT NULL',
    findOne: 'SELECT %s FROM leaf%s%s LIMIT 1',
    update: 'UPDATE leaf SET %s WHERE id = $%d',
    returning: ` RETURNING ${leafColumns}`,
    softDelete: 'UPDATE leaf SET deleted_at = $1 WHERE id = $2 AND deleted_at IS NULL',
  },
};

const leafRules: RulesLayout = {
  types: {
    Leaf: {
      type: 'Leaf',
      table: 'leaf',
      key: { field: 'id', column: 'id', type: 'Identity.UUID' },
      version: '_version',
      live: { column: 'deleted_at' },
      own: [
        { field: 'title', column: 'title', type: 'string' },
        { field: 'parentId', column: 'parent_id', type: 'Identity.UUID' },
      ],
      uses: [{ id: 'Nest', behavior: 'Nest', member: 'nest', fields: [], operations: [{ name: 'may', writes: false }] }],
      deadlines: { queue: 'LeafDeadline', table: 'leaf_deadline_queue', rowKey: 'row_key', use: 'use_id', name: 'name', at: 'at', payload: 'payload' },
      spec: { name: 'Leaf', uses: [{ behavior: 'Nest', anchor: 'type' }] },
    },
  },
};

const nestCore: RulesCore = {
  declarations: () => [{ name: 'Nest', purges: ['purge'] }],
  run(_spec, command, answers = {}) {
    const action = command.action;
    if (!('key' in action)) throw new Error(`nest runs no ${action.kind}`);
    const { key } = action;
    const type = 'Leaf';
    const deleted = action.kind === 'restore' || action.kind === 'deadline' ? { deleted: true } : {};
    const requests: CoreReadRequest[] =
      action.kind === 'operation'
        ? [{ kind: 'row', type, key, asCaller: true }, { kind: 'row', type, key, asCaller: true, write: true }]
        : [{ kind: 'row', type, key, ...deleted }, { kind: 'below', type, field: 'parentId', key, depth: 2, limit: 10, ...deleted }];
    const found = requests.map(request => (answers.reads ?? []).find(read => JSON.stringify(read.request) === JSON.stringify(request))?.answer);
    if (found.some(answer => answer === undefined)) return { read: requests };
    const done = (rows: CoreRowWrite[], result: unknown = null) => ({ done: { changed: { rows, subRows: [], events: [], deadlines: [], result } } });
    const rowOf = (n: number) => { const answer = found[n]!; return 'row' in answer ? answer.row : null; };
    if (action.kind === 'operation') return done([], { read: rowOf(0) !== null, write: rowOf(1) !== null });
    const row = rowOf(0);
    if (row === null) return { done: { refused: { code: 'not_found', status: 404, class: 'EngineError', message: `${type} ${key} does not exist` } } };
    const below = 'linked' in found[1]! ? found[1].linked.rows : [];
    const rows = [...below, { key, row }];
    switch (action.kind) {
      case 'delete':
        return done(rows.map(each => ({ kind: 'delete', type, key: each.key, expectedVersion: each.row.version })));
      case 'restore':
        return done([...rows].reverse().map(each => ({ kind: 'restore', type, key: each.key, expectedVersion: each.row.version, own: each.key === key ? (action.patch ?? {}) : {}, owned: {} })));
      case 'deadline':
        return done(rows.map(each => ({ kind: 'purge', type, key: each.key, expectedVersion: each.row.version })));
      default:
        throw new Error(`nest runs no ${action.kind}`);
    }
  },
};

describe.skipIf(rulesDsn === '')('a repository whose core deletes and restores more than one row, on Postgres (#1360)', () => {
  const schema = `rules_leaf_${process.pid}_${Date.now()}`;
  const ALICE = '00000000-0000-4000-8000-00000000000a';
  const BOB = '00000000-0000-4000-8000-00000000000b';
  const ROOT = '00000000-0000-4000-8000-000000000001';
  const CHILD = '00000000-0000-4000-8000-000000000002';
  let admin: pg.Pool;
  let pool: pg.Pool;

  interface Leaves {
    readonly leaf: {
      deleteOne(id: string): Promise<void>;
      restore(id: string, patch?: { title?: string }, options?: WriteOptions): Promise<{ title: string; deletedAt: Date | null }>;
      runDeadline(due: { rowKey: string; useId: string; name: string; at: number }): Promise<unknown>;
      readonly nest: { may(key: string, params: object): Promise<{ read: boolean; write: boolean }> };
    };
  }
  const as = (user: string) =>
    ormOf<Leaves>(
      pool,
      {
        clauses,
        defaultLimit: 100,
        historyActorCTE: "WITH history_actor AS MATERIALIZED (\n\tSELECT set_config('superschematic.history_actor_id', COALESCE($1::text, ''), true) AS _history_actor\n)\n",
        clearHistoryActor: "SELECT set_config('superschematic.history_actor_id', '', true)",
        tables: { leaf: leafTable },
        rules: leafRules,
      },
      withRulesCore(user, () => nestCore)
    ).leaf;
  const stored = async () => (await pool.query('SELECT title, deleted_at IS NOT NULL AS deleted, deleted_by, updated_by, _version::int AS version FROM leaf ORDER BY id')).rows;

  beforeAll(async () => {
    admin = new pg.Pool({ connectionString: rulesDsn, max: 1 });
    await admin.query(`CREATE SCHEMA ${schema}`);
    pool = new pg.Pool({ connectionString: rulesDsn, max: 4, options: `-c search_path=${schema}` });
    await pool.query(`CREATE TABLE leaf (
  id UUID NOT NULL PRIMARY KEY,
  title TEXT NOT NULL,
  parent_id UUID REFERENCES leaf (id) ON DELETE CASCADE,
  readers UUID[],
  editors UUID[],
  agents TEXT DEFAULT 'followRole' NOT NULL,
  updated_by UUID,
  deleted_at TIMESTAMPTZ,
  deleted_by UUID,
  _version BIGINT DEFAULT 1 NOT NULL
)`);
    for (const ddl of bumpVersion('leaf')) await pool.query(ddl);
    await pool.query("CREATE TABLE leaf_deadline_queue (id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY, row_key UUID NOT NULL, use_id TEXT NOT NULL, name TEXT NOT NULL, at BIGINT NOT NULL, payload JSONB, state TEXT DEFAULT 'ready' NOT NULL)");
    await pool.query('CREATE TABLE purged (id UUID NOT NULL, actor TEXT)');
    await pool.query("CREATE FUNCTION purged() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN INSERT INTO purged VALUES (OLD.id, current_setting('superschematic.history_actor_id', true)); RETURN OLD; END $$");
    await pool.query('CREATE TRIGGER purged AFTER DELETE ON leaf FOR EACH ROW EXECUTE FUNCTION purged()');
    await pool.query('INSERT INTO leaf (id, title, parent_id, readers, editors) VALUES ($1, $5, NULL, ARRAY[$3, $4]::uuid[], ARRAY[$3]::uuid[]), ($2, $6, $1, NULL, NULL)', [ROOT, CHILD, ALICE, BOB, 'Root', 'Child']);
  });
  afterAll(async () => {
    await pool?.end();
    await admin?.query(`DROP SCHEMA ${schema} CASCADE`);
    await admin?.end();
  });

  test('the core asks what the caller may write apart from what it reads', async () => {
    expect(await as(ALICE).nest.may(ROOT, {})).toEqual({ read: true, write: true });
    expect(await as(BOB).nest.may(ROOT, {})).toEqual({ read: true, write: false });
  });

  test('a delete stamps who deleted each row, and a restore clears both and sets its patch on its own row alone', async () => {
    await as(ALICE).deleteOne(ROOT);
    expect(await stored()).toEqual([
      { title: 'Root', deleted: true, deleted_by: ALICE, updated_by: null, version: 2 },
      { title: 'Child', deleted: true, deleted_by: ALICE, updated_by: null, version: 2 },
    ]);
    await expect(as(ALICE).restore(ROOT, {}, { expectedVersion: 1 })).rejects.toBeInstanceOf(VersionConflictError);
    expect(await as(ALICE).restore(ROOT, { title: 'Again' })).toMatchObject({ title: 'Again' });
    expect(await stored()).toEqual([
      { title: 'Again', deleted: false, deleted_by: null, updated_by: ALICE, version: 3 },
      { title: 'Child', deleted: false, deleted_by: null, updated_by: null, version: 3 },
    ]);
    await expect(as(ALICE).restore(ROOT)).rejects.toBeInstanceOf(NotFoundError);
  });

  test('a restore with no patch leaves who updated the row, and a purge records who ran it for every row', async () => {
    await as(ALICE).deleteOne(ROOT);
    await as(ALICE).restore(ROOT);
    expect((await stored())[0]).toMatchObject({ updated_by: ALICE, deleted: false, version: 5 });
    await as(ALICE).deleteOne(ROOT);
    await pool.query("INSERT INTO leaf_deadline_queue (row_key, use_id, name, at) VALUES ($1, 'Nest', 'purge', 1)", [ROOT]);
    await as(BOB).runDeadline({ rowKey: ROOT, useId: 'Nest', name: 'purge', at: 1 });
    expect(await stored()).toEqual([]);
    expect((await pool.query('SELECT 1 FROM leaf_deadline_queue')).rows).toEqual([]);
    const { rows } = await pool.query('SELECT id, actor FROM purged ORDER BY id');
    expect(rows.map(row => [row.id, uuidToDb(row.actor)])).toEqual([[ROOT, BOB], [CHILD, BOB]]);
  });
});
