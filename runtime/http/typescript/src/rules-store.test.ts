import { afterAll, beforeAll, describe, expect, test } from 'bun:test';
import {
  MAX_ATTEMPTS,
  RulesRefusal,
  checkLayout,
  execute,
  readArmedDeadlines,
  readRow,
  readRows,
  readSubRows,
  runCreate,
  runDelete,
  runOperation,
  runTableOperation,
  runUpdate,
  type CoreAnswers,
  type CoreCaller,
  type CoreCommand,
  type CoreCondition,
  type CoreLinkedRows,
  type CoreReadRequest,
  type CoreRowWrite,
  type CoreStep,
  type CoreTypeSpec,
  type RulesCore,
  type RulesHost,
  type RulesLayout,
  type RulesStore,
  type RulesTable,
} from './rules';
import { principalCaller } from './behavior-routes';
import { bumpVersion, columnTypes, core, postgresDatabase, rulesCore, rulesDsn, sqliteDatabase, type TestDatabase } from './rules.testing';

// The adapter over a real database of each dialect, bun:sqlite through
// openSqlite (D1's interface, whose batch is the unit) and Postgres (a
// transaction, whose savepoint is the unit), on a table written by hand as
// sqlgen writes one that composes Workflow on status: the owned columns
// status and status_entered_at beside the own title, and @optimistic's
// _version, with its trigger on Postgres; and tables whose own columns hold
// subjects, a boolean, a number and JSON, one of which implements
// Approvals and keeps its sub-table with no queue (D104); and a table that
// implements Lease, whose owned columns hold a BIGINT token and JSON, whose
// directives are a sub-table and whose expiry a message of its deadline
// queue, and whose writes present the token as Lease's precondition (D16,
// D104); and a soft-deletable table of members whose own columns hold a
// UUID, a string, a number and a boolean, and whose use keeps two
// sub-tables, which the read across a table reads page by page with the
// sub-tables' rows of each, and over which an operation of the table as a
// whole runs as a command without a row (D104), on a core of the test's own
// that asks for the rows and writes each. The Postgres cases are skipped
// without SUPERSCHEMATIC_RULES_TEST_DATABASE_URL.

const flow = {
  states: ['draft', 'paid', 'shipped'],
  initial: 'draft',
  transitions: [
    { from: 'draft', to: 'paid' },
    { from: 'paid', to: 'shipped', permission: 'orders.ship' },
  ],
};

const layout: RulesLayout = {
  types: {
    Order: {
      type: 'Order',
      table: 'order',
      key: { field: 'id', column: 'id', type: 'string' },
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
      spec: { name: 'Order', uses: [{ behavior: 'Workflow', config: flow, anchor: { field: 'status' } }] },
    },
  },
};

/** A soft-deletable table that composes Workflow on status: its live rows hold NULL in deleted_at. */
const ticketLayout: RulesLayout = {
  types: { Ticket: { ...layout.types.Order!, type: 'Ticket', table: 'ticket', live: { column: 'deleted_at' }, spec: { ...layout.types.Order!.spec, name: 'Ticket' } } },
};

/**
 * A table whose own fields hold subjects (D104): asked_of, an own UUID
 * column, watchers, a list of them (a uuid[] on Postgres, JSON text on
 * SQLite, as an @audience table's audience ids, D156), and created_by, the audit column the repositories stamp (D87),
 * which the layout lists apart from the own columns, a row read holds among
 * the own fields and no change set writes; withdrawing a question is made
 * by the subject its createdBy holds.
 */
const questionLayout: RulesLayout = {
  types: {
    Question: {
      type: 'Question',
      table: 'question',
      key: { field: 'id', column: 'id', type: 'string' },
      version: '_version',
      own: [
        { field: 'prompt', column: 'prompt', type: 'string' },
        { field: 'askedOf', column: 'asked_of', type: 'Identity.UUID' },
        { field: 'watchers', column: 'watchers', type: 'Identity.UUID', list: true },
      ],
      audit: [{ field: 'createdBy', column: 'created_by', type: 'Identity.UUID' }],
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
      spec: {
        name: 'Question',
        uses: [{ behavior: 'Workflow', config: { states: ['open', 'withdrawn'], transitions: [{ from: 'open', to: 'withdrawn', by: ['createdBy'] }] }, anchor: { field: 'status' } }],
        fields: [
          { name: 'prompt', type: 'string' },
          { name: 'askedOf', type: 'Identity.UUID' },
          { name: 'watchers', type: 'Identity.UUID' },
          { name: 'createdBy', type: 'Identity.UUID' },
        ],
      },
    },
  },
};

/**
 * A table whose own columns hold a boolean, a number and JSON beside a
 * string (D104), and that implements Approvals, whose sub-table of
 * sign-offs (signOffs, doc_approvals_sign_offs) it keeps with neither a
 * deadline queue nor a change queue, as sqlgen writes one: a surrogate id,
 * the row's key with ON DELETE CASCADE and the unique index of (row,
 * number). The gate on sent excludes the creator, whom the audit
 * created_by holds, and a change of title consumes its sign-offs.
 */
const docLayout: RulesLayout = {
  types: {
    Doc: {
      type: 'Doc',
      table: 'doc',
      key: { field: 'id', column: 'id', type: 'string' },
      version: '_version',
      own: [
        { field: 'title', column: 'title', type: 'string' },
        { field: 'urgent', column: 'urgent', type: 'boolean' },
        { field: 'attempts', column: 'attempts', type: 'number' },
        { field: 'data', column: 'data', type: 'Generic.JSON' },
      ],
      audit: [{ field: 'createdBy', column: 'created_by', type: 'Identity.UUID' }],
      uses: [
        {
          id: 'Approvals',
          behavior: 'Approvals',
          member: 'approvals',
          fields: [],
          operations: [
            { name: 'signOff', writes: true },
            { name: 'withdrawSignOff', writes: true },
            { name: 'listSignOffs', writes: false },
          ],
          tables: [
            {
              name: 'signOffs',
              table: 'doc_approvals_sign_offs',
              row: 'doc_id',
              key: { name: 'number', field: 'number', column: 'number', type: 'string' },
              fields: [
                { name: 'state', field: 'state', column: 'state', type: 'string' },
                { name: 'subject', field: 'subject', column: 'subject', type: 'string' },
                { name: 'note', field: 'note', column: 'note', type: 'string' },
                { name: 'at', field: 'at', column: 'at', type: 'Temporal.DateTime', convert: 'epochMillis' },
                { name: 'consumedAt', field: 'consumedAt', column: 'consumed_at', type: 'Temporal.DateTime', convert: 'epochMillis' },
              ],
            },
          ],
        },
        {
          id: 'status',
          behavior: 'Workflow',
          anchor: 'status',
          member: 'status',
          fields: [
            { name: 'status', field: 'status', column: 'status', type: 'string', value: true },
            { name: 'enteredAt', field: 'statusEnteredAt', column: 'status_entered_at', type: 'Temporal.DateTime', convert: 'epochMillis' },
          ],
          operations: [{ name: 'transition', writes: true }],
        },
      ],
      spec: {
        name: 'Doc',
        uses: [
          { behavior: 'Approvals', config: { gates: { sent: { count: 1, permission: 'docs.review', resetOn: ['title'] } } }, anchor: 'type' },
          { behavior: 'Workflow', config: { states: ['draft', 'sent'], transitions: [{ from: 'draft', to: 'sent' }] }, anchor: { field: 'status' } },
        ],
        fields: [
          { name: 'title', type: 'string' },
          { name: 'urgent', type: 'boolean' },
          { name: 'attempts', type: 'number' },
          { name: 'data', type: 'Generic.JSON' },
          { name: 'createdBy', type: 'Identity.UUID' },
        ],
      },
    },
  },
};

/**
 * A table that implements Lease under requireToken (D104), as sqlgen lays
 * one out: its owned columns lease_holder, lease_token (BIGINT),
 * lease_acquired_at, lease_renewed_at, lease_expires_at, lease_expiries
 * (BIGINT) and lease_ended (JSON), its directives a sub-table
 * (job_lease_directives), and its expiry a message of its deadline queue
 * (job_deadline_queue).
 */
const jobLayout: RulesLayout = {
  types: {
    Job: {
      type: 'Job',
      table: 'job',
      key: { field: 'id', column: 'id', type: 'string' },
      version: '_version',
      own: [{ field: 'title', column: 'title', type: 'string' }],
      uses: [
        {
          id: 'Lease',
          behavior: 'Lease',
          member: 'lease',
          fields: [
            { name: 'holder', field: 'leaseHolder', column: 'lease_holder', type: 'string' },
            { name: 'token', field: 'leaseToken', column: 'lease_token', type: 'Generic.Int64' },
            { name: 'acquiredAt', field: 'leaseAcquiredAt', column: 'lease_acquired_at', type: 'Temporal.DateTime', convert: 'epochMillis' },
            { name: 'renewedAt', field: 'leaseRenewedAt', column: 'lease_renewed_at', type: 'Temporal.DateTime', convert: 'epochMillis' },
            { name: 'expiresAt', field: 'leaseExpiresAt', column: 'lease_expires_at', type: 'Temporal.DateTime', convert: 'epochMillis' },
            { name: 'ttlMs', field: 'leaseTtlMs', column: 'lease_ttl_ms', type: 'Generic.Int64' },
            { name: 'expiries', field: 'leaseExpiries', column: 'lease_expiries', type: 'Generic.Int64' },
            { name: 'ended', field: 'leaseEnded', column: 'lease_ended', type: 'Generic.JSON' },
          ],
          operations: ['acquire', 'heartbeat', 'release', 'expire', 'direct', 'acknowledge', 'resetExpiries'].map(name => ({ name, writes: true })),
          tables: [
            {
              name: 'directives',
              table: 'job_lease_directives',
              row: 'job_id',
              key: { name: 'number', field: 'number', column: 'number', type: 'string' },
              fields: [
                { name: 'token', field: 'token', column: 'token', type: 'Generic.Int64' },
                { name: 'name', field: 'name', column: 'name', type: 'string' },
                { name: 'data', field: 'data', column: 'data', type: 'Generic.JSON' },
                { name: 'dedupeKey', field: 'dedupeKey', column: 'dedupe_key', type: 'string' },
                { name: 'sentBy', field: 'sentBy', column: 'sent_by', type: 'string' },
                { name: 'sentAt', field: 'sentAt', column: 'sent_at', type: 'Temporal.DateTime', convert: 'epochMillis' },
                { name: 'acknowledgedAt', field: 'acknowledgedAt', column: 'acknowledged_at', type: 'Temporal.DateTime', convert: 'epochMillis' },
              ],
            },
          ],
        },
      ],
      deadlines: { queue: 'JobDeadline', table: 'job_deadline_queue', rowKey: 'row_key', use: 'use_id', name: 'name', at: 'at', payload: 'payload' },
      spec: { name: 'Job', uses: [{ behavior: 'Lease', config: { requireToken: true }, anchor: 'type' }], fields: [{ name: 'title', type: 'string' }] },
    },
  },
};

/** A UUID's two forms, its column's hyphenated text and its base62 wire form: dana's, and erin's. */
const DANA = { column: '0f8fad5b-d9cb-469f-a165-70867728950e', wire: 'TMXp8QPR6yGvKuV2GZQ10' };
const ERIN = { column: '7c9e6679-7425-40de-944b-e07fc1f90ae7', wire: '3n9R8RlRyqVJBUQUv6toL1' };

/**
 * A soft-deletable table of members (D104), whose own columns hold an
 * owner's UUID, a vendor, a rank and whether it is a key, whose use Tally
 * owns its state column and keeps two sub-tables, counts and notes, each a
 * child table of the row keyed by its name; its spec is no core's, since
 * the core here is the test's own (sweeper).
 */
const memberLayout: RulesLayout = {
  types: {
    Member: {
      type: 'Member',
      table: 'member',
      key: { field: 'id', column: 'id', type: 'string' },
      version: '_version',
      live: { column: 'deleted_at' },
      own: [
        { field: 'owner', column: 'owner', type: 'Identity.UUID' },
        { field: 'vendor', column: 'vendor', type: 'string' },
        { field: 'rank', column: 'rank', type: 'Generic.Int64' },
        { field: 'paid', column: 'paid', type: 'boolean' },
      ],
      uses: [
        {
          id: 'Tally',
          behavior: 'Tally',
          member: 'tally',
          fields: [{ name: 'state', field: 'tallyState', column: 'tally_state', type: 'string' }],
          operations: [{ name: 'sweep', writes: true, table: true }],
          tables: [
            {
              name: 'counts',
              table: 'member_tally_counts',
              row: 'member_id',
              key: { name: 'name', field: 'name', column: 'name', type: 'string' },
              fields: [
                { name: 'used', field: 'used', column: 'used', type: 'Generic.Int64' },
                { name: 'resetAt', field: 'resetAt', column: 'reset_at', type: 'Temporal.DateTime', convert: 'epochMillis' },
              ],
            },
            {
              name: 'notes',
              table: 'member_tally_notes',
              row: 'member_id',
              key: { name: 'name', field: 'name', column: 'name', type: 'string' },
              fields: [{ name: 'text', field: 'text', column: 'text', type: 'string' }],
            },
          ],
        },
      ],
      spec: { name: 'Member', uses: [] },
    },
  },
};

/**
 * A core of an operation of Member's table as a whole (D104), as the core
 * runs Pool's pick and Lease's expireHolder: it takes the lock params.lock
 * names first when it names one, then pages Member's live rows whose vendor
 * is params.vendor two at a time (with params.asCaller those its caller may
 * read, #1260), and with every page read either answers
 * how many it read and writes nothing (params.read), or writes each row's
 * state as params.state, each held to the version it read, and answers how
 * many it wrote. Any other command it refuses as internal.
 */
const sweeper: RulesCore = {
  run(_spec: CoreTypeSpec, command: CoreCommand, answers: CoreAnswers = {}): CoreStep {
    const action = command.action;
    if (action.kind !== 'tableOperation') return { done: { refused: { code: 'internal', status: 500, class: 'Error', message: `sweeper runs no ${action.kind}` } } };
    const params = (action.params ?? {}) as { vendor: string; state?: string; read?: boolean; lock?: string; asCaller?: boolean };
    if (params.lock !== undefined && (answers.locks ?? []).length === 0) return { lock: [params.lock] };
    const rows: CoreLinkedRows['rows'][number][] = [];
    let after: string | undefined;
    for (;;) {
      const request: CoreReadRequest = { kind: params.asCaller ? 'rowsAsCaller' : 'rows', type: 'Member', equal: { vendor: params.vendor }, ...(after !== undefined ? { after } : {}), limit: 2 };
      const answered = (answers.reads ?? []).find(known => JSON.stringify(known.request) === JSON.stringify(request));
      if (answered === undefined) return { read: [request] };
      if (!('linked' in answered.answer)) throw new Error('sweeper: a rows read answered with no linked rows');
      rows.push(...answered.answer.linked.rows);
      if (!answered.answer.linked.more) break;
      after = rows[rows.length - 1]!.key;
    }
    if (params.read) return { done: { changed: { rows: [], subRows: [], events: [], deadlines: [], result: { read: rows.length } } } };
    const writes: CoreRowWrite[] = rows.map(({ key, row }) => ({ kind: 'update', type: 'Member', key, expectedVersion: row.version, own: {}, owned: { Tally: { state: params.state ?? 'swept' } } }));
    return { done: { changed: { rows: writes, subRows: [], events: [], deadlines: [], result: { swept: rows.length } } } };
  },
};

/** A table a rule across rows writes, which composes no behavior. */
const bookingLayout: RulesLayout = {
  types: { Booking: { type: 'Booking', table: 'booking', key: { field: 'id', column: 'id', type: 'string' }, version: '_version', own: [], uses: [], spec: { name: 'Booking', uses: [] } } },
};

/**
 * A core whose create of a Booking is a rule across rows, as two bookings
 * of one room are: it takes the lock Room/r1, reads under it whether
 * Booking has rows, and creates its row only when there is none, refusing
 * conflict otherwise. Only the row it creates is written, so only the lock
 * holds two such commands apart.
 */
const oneBooking: RulesCore = {
  run(_spec: CoreTypeSpec, command: CoreCommand, answers: CoreAnswers = {}): CoreStep {
    if ((answers.locks ?? []).length === 0) return { lock: ['Room/r1'] };
    const read = (answers.reads ?? []).find(answered => answered.request.kind === 'hasRows' && (answered.held ?? 0) > 0);
    if (read === undefined) return { read: [{ kind: 'hasRows', type: 'Booking' }] };
    if ('hasRows' in read.answer && read.answer.hasRows) return { done: { refused: { code: 'conflict', status: 409, class: 'EngineError', message: 'room r1 is booked' } } };
    const id = command.action.kind === 'create' ? (command.action.id ?? null) : null;
    return { done: { changed: { rows: [{ kind: 'create', type: 'Booking', key: id, own: {}, owned: {} }], subRows: [], events: [], deadlines: [], result: null } } };
  },
};

const alice: CoreCaller = { subject: 'alice', permissions: [] };
const shipper: CoreCaller = { subject: 'sam', permissions: ['orders.ship'] };

const dialects: { name: string; skip: boolean; open: () => Promise<TestDatabase> }[] = [
  { name: 'bun:sqlite', skip: rulesCore === undefined, open: async () => sqliteDatabase() },
  { name: 'Postgres', skip: rulesCore === undefined || rulesDsn === '', open: postgresDatabase },
];

for (const dialect of dialects) {
  describe.skipIf(dialect.skip)(`the adapter on ${dialect.name}`, () => {
    let db: TestDatabase;
    let clock = 1_000_000;
    const p = (n: number) => (db.dialect === 'postgres' ? `$${n}` : `?${n}`);

    beforeAll(async () => {
      db = await dialect.open();
      const t = columnTypes(db.dialect);
      await db.exec(`CREATE TABLE "order" (
  id ${t.key},
  title ${t.text} NOT NULL,
  status ${t.text},
  status_entered_at ${t.timestamp},
  _version ${t.version}
)`);
      if (db.dialect === 'postgres') for (const ddl of bumpVersion('order')) await db.exec(ddl);
      await db.exec(`CREATE TABLE ticket (
  id ${t.key},
  title ${t.text} NOT NULL,
  status ${t.text},
  status_entered_at ${t.timestamp},
  deleted_at ${t.timestamp},
  _version ${t.version}
)`);
      if (db.dialect === 'postgres') for (const ddl of bumpVersion('ticket')) await db.exec(ddl);
      await db.exec(`CREATE TABLE booking (id ${t.key}, _version ${t.version})`);
      const uuid = db.dialect === 'postgres' ? 'UUID' : 'TEXT';
      await db.exec(`CREATE TABLE question (
  id ${t.key},
  prompt ${t.text} NOT NULL,
  asked_of ${uuid},
  watchers ${db.dialect === 'postgres' ? 'UUID[]' : 'TEXT'},
  created_by ${uuid},
  status ${t.text},
  status_entered_at ${t.timestamp},
  _version ${t.version}
)`);
      if (db.dialect === 'postgres') for (const ddl of bumpVersion('question')) await db.exec(ddl);
      await db.exec(`CREATE TABLE doc (
  id ${t.key},
  title ${t.text} NOT NULL,
  urgent ${t.boolean},
  attempts ${t.number},
  data ${t.json},
  created_by ${uuid},
  status ${t.text},
  status_entered_at ${t.timestamp},
  _version ${t.version}
)`);
      if (db.dialect === 'postgres') for (const ddl of bumpVersion('doc')) await db.exec(ddl);
      await db.exec(`CREATE TABLE doc_approvals_sign_offs (
  id ${db.dialect === 'postgres' ? 'UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY' : 'INTEGER PRIMARY KEY'},
  doc_id ${t.text} NOT NULL REFERENCES doc (id) ON DELETE CASCADE,
  number ${t.text} NOT NULL,
  state ${t.text},
  subject ${t.text},
  note ${t.text},
  at ${t.timestamp},
  consumed_at ${t.timestamp}
)`);
      await db.exec('CREATE UNIQUE INDEX doc_approvals_sign_offs_row_key ON doc_approvals_sign_offs (doc_id, number)');
      const surrogate = db.dialect === 'postgres' ? 'UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY' : 'INTEGER PRIMARY KEY';
      await db.exec(`CREATE TABLE job (
  id ${t.key},
  title ${t.text} NOT NULL,
  lease_holder ${t.text},
  lease_token ${t.integer},
  lease_acquired_at ${t.timestamp},
  lease_renewed_at ${t.timestamp},
  lease_expires_at ${t.timestamp},
  lease_ttl_ms ${t.integer},
  lease_expiries ${t.integer},
  lease_ended ${t.json},
  _version ${t.version}
)`);
      if (db.dialect === 'postgres') for (const ddl of bumpVersion('job')) await db.exec(ddl);
      await db.exec(`CREATE TABLE job_lease_directives (
  id ${surrogate},
  job_id ${t.text} NOT NULL REFERENCES job (id) ON DELETE CASCADE,
  number ${t.text} NOT NULL,
  token ${t.integer},
  name ${t.text},
  data ${t.json},
  dedupe_key ${t.text},
  sent_by ${t.text},
  sent_at ${t.timestamp},
  acknowledged_at ${t.timestamp},
  UNIQUE (job_id, number)
)`);
      const now = db.dialect === 'postgres' ? 'TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP' : "TEXT DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now'))";
      await db.exec(`CREATE TABLE job_deadline_queue (
  id ${db.dialect === 'postgres' ? 'UUID DEFAULT gen_random_uuid()' : 'TEXT DEFAULT (lower(hex(randomblob(16))))'} NOT NULL PRIMARY KEY,
  row_key TEXT NOT NULL,
  use_id TEXT NOT NULL,
  name TEXT NOT NULL,
  at ${t.integer} NOT NULL,
  payload ${t.json},
  state TEXT DEFAULT 'ready' NOT NULL,
  attempts INTEGER DEFAULT 0 NOT NULL,
  due_at ${now} NOT NULL,
  claim_expires_at ${t.timestamp},
  claim_token ${db.dialect === 'postgres' ? 'UUID' : 'TEXT'},
  last_error TEXT,
  updated_at ${now} NOT NULL
)`);
      await db.exec(`CREATE UNIQUE INDEX job_deadline_queue_live ON job_deadline_queue (row_key, use_id, name) WHERE state IN ('ready', 'claimed')`);
    });
    afterAll(async () => db?.close());

    /** Runs fn on a host over a transaction of the database, at the next tick of the test's clock. */
    const inTransaction = <T>(fn: (host: RulesHost) => Promise<T>, wrap: (store: RulesStore) => RulesStore = s => s): Promise<T> => {
      const now = (clock += 1000);
      return db.transaction(store => fn({ core: core(), layout, store: wrap(store), now: () => now }));
    };

    /** The row as the database holds it. */
    const stored = async (id: string) => {
      const rows = await db.rows(`SELECT title, status, status_entered_at, _version FROM "order" WHERE id = ${p(1)}`, [id]);
      const row = rows[0];
      if (!row) return undefined;
      const at = row.status_entered_at;
      return {
        title: row.title,
        status: row.status,
        enteredAt: at === null ? null : at instanceof Date ? at.getTime() : Date.parse(String(at)),
        version: Number(row._version),
      };
    };

    /** A store whose first moves apply calls each see the row moved by another connection first, as a write committed between the read and the apply. */
    const moving = (id: string, moves: number) => (store: RulesStore): RulesStore => {
      let calls = 0;
      return {
        ...store,
        async apply(statements) {
          if (calls++ < moves) await db.concurrently(`UPDATE "order" SET title = title || '!', _version = _version + 1 WHERE id = ${p(1)}`, [id]);
          return store.apply(statements);
        },
      };
    };

    test('a create initializes the owned columns from the config, at the command time, at version 1', async () => {
      const key = await inTransaction(host => runCreate(host, 'Order', { title: 'Desk' }, alice, { id: 'o1' }));
      const created = clock;
      expect(key).toBe('o1');
      expect(await stored('o1')).toEqual({ title: 'Desk', status: 'draft', enteredAt: created, version: 1 });
      expect(await inTransaction(host => readRow(host, 'Order', 'o1'))).toEqual({
        own: { title: 'Desk' },
        owned: { status: { status: 'draft', enteredAt: created } },
        version: 1,
      });
    });

    test('a transition writes the status and when it was entered, and moves the version on', async () => {
      const result = await inTransaction(host => runOperation(host, 'Order', 'o1', 'status', 'transition', { to: 'paid' }, alice));
      expect(result).toEqual({ from: 'draft', to: 'paid' });
      expect(await stored('o1')).toEqual({ title: 'Desk', status: 'paid', enteredAt: clock, version: 2 });
    });

    test('a veto and a permission the caller lacks refuse, and write nothing', async () => {
      const before = await stored('o1');
      await expect(inTransaction(host => runOperation(host, 'Order', 'o1', 'status', 'transition', { to: 'draft' }, alice))).rejects.toMatchObject({
        status: 409,
        code: 'vetoed',
        class: 'BehaviorVetoError',
      });
      const forbidden = inTransaction(host => runOperation(host, 'Order', 'o1', 'status', 'transition', { to: 'shipped' }, alice));
      await expect(forbidden).rejects.toBeInstanceOf(RulesRefusal);
      await expect(forbidden).rejects.toMatchObject({ status: 403, code: 'forbidden' });
      expect(await stored('o1')).toEqual(before);
    });

    // The core checks a config's permission by its dotted rule. A project's
    // own permissionMatcher decides instead (D103): principalCaller asks it
    // about each permission the API names, and the core holds the caller
    // to the ones it granted, by name.
    test("a project's permissionMatcher decides a behavior's permission in the core: one that admits by a rule of its own is admitted, and one that refuses what the dotted rule grants is refused", async () => {
      const paid = async (id: string): Promise<void> => {
        await inTransaction(host => runCreate(host, 'Order', { title: id }, alice, { id }));
        await inTransaction(host => runOperation(host, 'Order', id, 'status', 'transition', { to: 'paid' }, alice));
      };
      const ship = (id: string, caller: CoreCaller) => inTransaction(host => runOperation(host, 'Order', id, 'status', 'transition', { to: 'shipped' }, caller));
      const named = ['orders', 'orders.ship'];

      // A root permission covers every permission: no dotted rule says so.
      const rootWins = (held: readonly string[], required: readonly string[]): boolean => held.includes('root') || required.some(need => held.includes(need));
      const root = { subject: 'rae', permissions: ['root'] };
      await paid('m1');
      await expect(ship('m1', { subject: 'rae', permissions: ['root'] })).rejects.toMatchObject({ status: 403, code: 'forbidden' });
      const admitted = principalCaller(root, { permissionMatcher: rootWins, permissions: named });
      expect(admitted).toEqual({ subject: 'rae', permissions: ['orders', 'orders.ship'], exactPermissions: true });
      expect(await ship('m1', admitted)).toEqual({ from: 'paid', to: 'shipped' });

      // A permission is held by its own name alone: orders does not cover
      // orders.ship, which the dotted rule says it does.
      const byName = (held: readonly string[], required: readonly string[]): boolean => required.some(need => held.includes(need));
      const broad = { subject: 'bo', permissions: ['orders'] };
      await paid('m2');
      const refused = principalCaller(broad, { permissionMatcher: byName, permissions: named });
      expect(refused).toEqual({ subject: 'bo', permissions: ['orders'], exactPermissions: true });
      await expect(ship('m2', refused)).rejects.toMatchObject({ status: 403, code: 'forbidden' });
      expect((await stored('m2'))?.status).toBe('paid');
      // A permission the API does not name is refused, whatever the
      // matcher would say of it: it was never asked.
      await expect(ship('m2', principalCaller(root, { permissionMatcher: rootWins, permissions: ['orders'] }))).rejects.toMatchObject({ status: 403, code: 'forbidden' });
      await expect(ship('m2', principalCaller(root, { permissionMatcher: rootWins }))).rejects.toMatchObject({ status: 403, code: 'forbidden' });
      // With no matcher of the project's own the dotted rule decides, as before.
      expect(principalCaller(broad)).toEqual({ subject: 'bo', permissions: ['orders'] });
      expect(await ship('m2', principalCaller(broad))).toEqual({ from: 'paid', to: 'shipped' });
    });

    test('a write another connection commits between the read and the apply moves the row, and the command runs again from fresh state', async () => {
      await inTransaction(host => runCreate(host, 'Order', { title: 'Chair' }, alice, { id: 'o2' }));
      const result = await inTransaction(host => execute(host, 'Order', { caller: alice, now: clock, action: { kind: 'operation', key: 'o2', useId: 'status', operation: 'transition', params: { to: 'paid' } } }), moving('o2', 1));
      expect(result.attempts).toBe(2);
      expect(result.result).toEqual({ from: 'draft', to: 'paid' });
      // The other connection's write and the command's: both kept.
      expect(await stored('o2')).toEqual({ title: 'Chair!', status: 'paid', enteredAt: clock, version: 3 });
    });

    test('a row that keeps moving is refused as busy after the last attempt, and the command writes nothing', async () => {
      await inTransaction(host => runCreate(host, 'Order', { title: 'Lamp' }, alice, { id: 'o3' }));
      let thrown: unknown;
      try {
        await inTransaction(host => runOperation(host, 'Order', 'o3', 'status', 'transition', { to: 'paid' }, alice), moving('o3', MAX_ATTEMPTS));
      } catch (error) {
        thrown = error;
      }
      expect(thrown).toBeInstanceOf(RulesRefusal);
      expect((thrown as RulesRefusal).refusal).toMatchObject({ code: 'busy', status: 503, class: 'EngineError' });
      expect((thrown as RulesRefusal).message).toContain('it ran 8 times and nothing was written');
      expect(await stored('o3')).toEqual({ title: `Lamp${'!'.repeat(MAX_ATTEMPTS)}`, status: 'draft', enteredAt: expect.any(Number), version: 1 + MAX_ATTEMPTS });
    });

    test('a raw SQL write of an owned column is accepted, and the core reads what it wrote: the escape hatch', async () => {
      expect(await db.exec(`UPDATE "order" SET status = 'shipped', status_entered_at = NULL WHERE id = ${p(1)}`, ['o1'])).toBe(1);
      expect(await inTransaction(host => readRow(host, 'Order', 'o1'))).toMatchObject({ owned: { status: { status: 'shipped' } } });
      // shipped is terminal: no transition leaves it.
      await expect(inTransaction(host => runOperation(host, 'Order', 'o1', 'status', 'transition', { to: 'paid' }, shipper))).rejects.toMatchObject({
        code: 'vetoed',
        message: 'behavior Workflow vetoes transition of Order o1: shipped is a terminal state: no transition leaves it',
      });
    });

    test('a create of a key the table holds is conflict, a delete takes the row, and a command on a row that is gone is not_found', async () => {
      await expect(inTransaction(host => runCreate(host, 'Order', { title: 'Again' }, alice, { id: 'o2' }))).rejects.toMatchObject({ code: 'conflict', status: 409 });
      await inTransaction(host => runDelete(host, 'Order', 'o2', alice));
      expect(await stored('o2')).toBeUndefined();
      await expect(inTransaction(host => runDelete(host, 'Order', 'o2', alice))).rejects.toMatchObject({ code: 'not_found', status: 404, message: 'Order o2 does not exist' });
    });

    test('a command that fails leaves the caller transaction going on', async () => {
      const after = await inTransaction(async host => {
        await expect(runOperation(host, 'Order', 'o3', 'status', 'transition', { to: 'shipped' }, alice)).rejects.toMatchObject({ code: 'vetoed' });
        return runOperation(host, 'Order', 'o3', 'status', 'transition', { to: 'paid' }, alice);
      });
      expect(after).toEqual({ from: 'draft', to: 'paid' });
    });

    test("a row its table holds deleted is not_found to the core, and a soft delete another commits under a command moves the row to not_found", async () => {
      const onTickets = (store: RulesStore): RulesHost => ({ core: core(), layout: ticketLayout, store, now: () => clock });
      const softDelete = (id: string) => db.concurrently(`UPDATE ticket SET deleted_at = ${p(1)}, _version = _version + 1 WHERE id = ${p(2)}`, [db.dialect === 'postgres' ? new Date() : new Date().toISOString(), id]);
      const ticket = async (id: string) => (await db.rows(`SELECT status, _version FROM ticket WHERE id = ${p(1)}`, [id]))[0];
      await db.transaction(store => runCreate(onTickets(store), 'Ticket', { title: 'Leak' }, alice, { id: 't1' }));
      await softDelete('t1');
      expect(await db.transaction(store => readRow(onTickets(store), 'Ticket', 't1'))).toBeNull();
      await expect(db.transaction(store => runOperation(onTickets(store), 'Ticket', 't1', 'status', 'transition', { to: 'paid' }, alice))).rejects.toMatchObject({ code: 'not_found' });
      expect(await ticket('t1')).toMatchObject({ status: 'draft' });

      await db.transaction(store => runCreate(onTickets(store), 'Ticket', { title: 'Drip' }, alice, { id: 't2' }));
      let applies = 0;
      const deletedUnder = (store: RulesStore): RulesStore => ({
        ...store,
        async apply(statements) {
          if (applies++ === 0) await softDelete('t2');
          return store.apply(statements);
        },
      });
      await expect(db.transaction(store => runOperation(onTickets(deletedUnder(store)), 'Ticket', 't2', 'status', 'transition', { to: 'paid' }, alice))).rejects.toMatchObject({ code: 'not_found' });
      expect(applies).toBe(1);
      expect(await ticket('t2')).toMatchObject({ status: 'draft' });
      expect(Number((await ticket('t2'))!._version)).toBe(2);
    });

    test('two commands that take one lock, each creating its row only when the other has none, write one row: the second runs over the first', async () => {
      const create = (id: string): CoreCommand => ({ caller: alice, now: clock, request: id, action: { kind: 'create', id, own: {} } });
      // The first command pauses after its read under the lock, until the
      // second has run as far as it can.
      let release!: () => void;
      const gate = new Promise<void>(resolve => (release = resolve));
      let hasRead!: () => void;
      const read = new Promise<void>(resolve => (hasRead = resolve));
      let paused = false;
      const pausing = (store: RulesStore): RulesStore => ({
        ...store,
        async query(text, values) {
          const rows = await store.query(text, values);
          if (!paused && text.includes('LIMIT 1')) {
            paused = true;
            hasRead();
            await gate;
          }
          return rows;
        },
      });
      const outcome = (run: Promise<{ attempts: number }>) => run.then(result => `applied after ${result.attempts}`, (error: unknown) => (error instanceof RulesRefusal ? error.refusal.code : String(error)));
      const first = outcome(db.transaction(store => execute({ core: oneBooking, layout: bookingLayout, store: pausing(store) }, 'Booking', create('b1'))));
      await read;
      const second = outcome(db.transaction(store => execute({ core: oneBooking, layout: bookingLayout, store }, 'Booking', create('b2'))));
      // On Postgres the second waits on the advisory lock; on SQLite it
      // runs to its end, since nothing holds it.
      await Promise.race([second, new Promise(resolve => setTimeout(resolve, 200))]);
      release();
      const outcomes = [await first, await second];
      const rows = await db.rows('SELECT id FROM booking ORDER BY id');
      if (db.dialect === 'postgres') {
        expect(outcomes).toEqual(['applied after 1', 'conflict']);
        expect(rows).toEqual([{ id: 'b1' }]);
      } else {
        // The first's batch finds what it read under the lock changed, so it
        // runs again and reads the second's row.
        expect(outcomes).toEqual(['conflict', 'applied after 1']);
        expect(rows).toEqual([{ id: 'b2' }]);
      }
    });

    test('a row read holds the audit fields the layout names among its own fields, a UUID in base62', async () => {
      const onQuestions = (store: RulesStore): RulesHost => ({ core: core(), layout: questionLayout, store, now: () => clock });
      // Written past the adapter, as the repositories' create stamps
      // created_by with its hyphenated text.
      await db.exec(`INSERT INTO question (id, prompt, asked_of, created_by, status) VALUES (${p(1)}, ${p(2)}, ${p(3)}, ${p(4)}, 'open')`, ['q1', 'Which table?', ERIN.column, DANA.column]);
      await db.exec(`INSERT INTO question (id, prompt, status) VALUES (${p(1)}, ${p(2)}, 'open')`, ['q2', 'Which chair?']);
      expect(await db.transaction(store => readRow(onQuestions(store), 'Question', 'q1'))).toEqual({
        own: { prompt: 'Which table?', askedOf: ERIN.wire, createdBy: DANA.wire },
        owned: { status: { status: 'open' } },
        version: 1,
      });
      // A NULL audit column is absent, as any column with no value is.
      expect(await db.transaction(store => readRow(onQuestions(store), 'Question', 'q2'))).toEqual({ own: { prompt: 'Which chair?' }, owned: { status: { status: 'open' } }, version: 1 });
    });

    test('a by that names createdBy moves the row for the subject its audit column holds, refuses another, and its write leaves the audit column as it was', async () => {
      const onQuestions = (store: RulesStore): RulesHost => ({ core: core(), layout: questionLayout, store, now: () => clock });
      const withdraw = (caller: CoreCaller) => db.transaction(store => runOperation(onQuestions(store), 'Question', 'q1', 'status', 'transition', { to: 'withdrawn' }, caller));
      await expect(withdraw({ subject: ERIN.wire, permissions: [] })).rejects.toMatchObject({
        status: 409,
        code: 'vetoed',
        details: { vetoCode: 'not_principal', vetoDetails: { from: 'open', to: 'withdrawn', by: ['createdBy'] } },
      });
      // The caller's subject in either of a UUID's forms is the one the column holds.
      expect(await withdraw({ subject: DANA.column, permissions: [] })).toEqual({ from: 'open', to: 'withdrawn' });
      const [row] = await db.rows(`SELECT created_by, status, _version FROM question WHERE id = ${p(1)}`, ['q1']);
      expect({ createdBy: String(row!.created_by), status: row!.status, version: Number(row!._version) }).toEqual({ createdBy: DANA.column, status: 'withdrawn', version: 2 });
    });

    test('a list of UUIDs reads back as their base62 forms, and writes as a uuid[] on Postgres and its JSON text on SQLite', async () => {
      const onQuestions = (store: RulesStore): RulesHost => ({ core: core(), layout: questionLayout, store, now: () => clock });
      const held = (ids: readonly string[]) => (db.dialect === 'postgres' ? ids : JSON.stringify(ids));
      // Written past the adapter, as an @audience table's trigger writes its
      // ids: the hyphenated text of each.
      await db.exec(`INSERT INTO question (id, prompt, watchers, created_by, status) VALUES (${p(1)}, ${p(2)}, ${p(3)}, ${p(4)}, 'open')`, ['q3', 'Which lamp?', held([ERIN.column, DANA.column]), DANA.column]);
      const read = () => db.transaction(store => readRow(onQuestions(store), 'Question', 'q3'));
      expect((await read())?.own).toEqual({ prompt: 'Which lamp?', watchers: [ERIN.wire, DANA.wire], createdBy: DANA.wire });
      // An empty list is a list.
      await db.exec(`INSERT INTO question (id, prompt, watchers, status) VALUES (${p(1)}, ${p(2)}, ${p(3)}, 'open')`, ['q4', 'Which rug?', held([])]);
      expect((await db.transaction(store => readRow(onQuestions(store), 'Question', 'q4')))?.own).toEqual({ prompt: 'Which rug?', watchers: [] });
      // The core's write of the list, in either of a UUID's forms, binds the hyphenated text of each.
      await db.transaction(store => runUpdate(onQuestions(store), 'Question', 'q3', { watchers: [DANA.wire, ERIN.column] }, alice));
      const [row] = await db.rows(`SELECT watchers FROM question WHERE id = ${p(1)}`, ['q3']);
      expect(row!.watchers).toEqual(held([DANA.column, ERIN.column]));
      expect((await read())?.own.watchers).toEqual([DANA.wire, ERIN.wire]);
      // The operations on the row read it whole, its list among it.
      expect(await db.transaction(store => runOperation(onQuestions(store), 'Question', 'q3', 'status', 'transition', { to: 'withdrawn' }, { subject: DANA.wire, permissions: [] }))).toEqual({
        from: 'open',
        to: 'withdrawn',
      });
    });

    /** A host over a transaction of the database with docLayout, at the test's clock. */
    const onDocs = (store: RulesStore): RulesHost => ({ core: core(), layout: docLayout, store, now: () => (clock += 1000) });
    const readDoc = (id: string) => db.transaction(store => readRow(onDocs(store), 'Doc', id));

    test("own columns read back as the core's JSON: a boolean, from SQLite's 1 and 0 too, a number, and a JSON column's object, list and string", async () => {
      const data = { steps: [1, 'two', { three: 3 }], done: false, none: null };
      await db.transaction(store => runCreate(onDocs(store), 'Doc', { title: 'Plan', urgent: true, attempts: 2.5, data }, alice, { id: 'd1' }));
      expect(await readDoc('d1')).toEqual({
        own: { title: 'Plan', urgent: true, attempts: 2.5, data },
        owned: { status: { status: 'draft', enteredAt: expect.any(Number) } },
        version: 1,
      });
      const [raw] = await db.rows(`SELECT urgent FROM doc WHERE id = ${p(1)}`, ['d1']);
      expect(raw!.urgent).toBe(db.dialect === 'postgres' ? true : 1);
      await db.transaction(store => runUpdate(onDocs(store), 'Doc', 'd1', { urgent: false, attempts: 3, data: ['a', 2] }, alice));
      expect((await readDoc('d1'))?.own).toEqual({ title: 'Plan', urgent: false, attempts: 3, data: ['a', 2] });
      // A JSON string is a string, "5" among them, never the number its
      // text spells, and a JSON number a number.
      await db.transaction(store => runUpdate(onDocs(store), 'Doc', 'd1', { data: '5' }, alice));
      expect((await readDoc('d1'))?.own).toMatchObject({ data: '5' });
      await db.transaction(store => runUpdate(onDocs(store), 'Doc', 'd1', { data: 5, urgent: null }, alice));
      expect((await readDoc('d1'))?.own).toEqual({ title: 'Plan', attempts: 3, data: 5 });
    });

    test('a sub-table of a table with no deadline or change queue: a sign-off inserts its row, a read-only operation reads the rows and writes nothing, an update consumes them, a withdrawal deletes one, and a delete of the row deletes them', async () => {
      const reviewer: CoreCaller = { subject: 'erin', permissions: ['docs.review'] };
      const run = (operation: string, params: unknown, caller: CoreCaller) => db.transaction(store => runOperation(onDocs(store), 'Doc', 'd2', 'Approvals', operation, params, caller));
      const version = async () => Number((await db.rows(`SELECT _version FROM doc WHERE id = ${p(1)}`, ['d2']))[0]!._version);
      const subRows = () => db.transaction(store => readSubRows(onDocs(store), 'Doc', 'd2', 'Approvals', 'signOffs'));
      await db.transaction(store => runCreate(onDocs(store), 'Doc', { title: 'Memo' }, alice, { id: 'd2' }));
      // The audit column the repositories stamp, written past the adapter:
      // the creator the gate excludes, whom a row read holds as createdBy.
      await db.exec(`UPDATE doc SET created_by = ${p(1)} WHERE id = ${p(2)}`, [DANA.column, 'd2']);
      await expect(run('signOff', { state: 'sent' }, { subject: DANA.wire, permissions: ['docs.review'] })).rejects.toMatchObject({
        code: 'vetoed',
        details: { vetoCode: 'creator_cannot_sign' },
      });

      const before = await version();
      expect(await run('signOff', { state: 'sent', note: 'Fine' }, reviewer)).toMatchObject({ state: 'sent', subject: 'erin', note: 'Fine', signedBy: ['erin'], count: 1 });
      expect(await version()).toBe(before + 1);
      expect(await subRows()).toEqual([{ key: '0000000001', values: { state: 'sent', subject: 'erin', note: 'Fine', at: expect.any(Number) } }]);
      // A read-only operation reads the sub-table rows and writes nothing.
      expect(await run('listSignOffs', {}, reviewer)).toEqual({ items: [{ state: 'sent', subject: 'erin', note: 'Fine', at: expect.any(Number) }], next: null });
      expect(await version()).toBe(before + 1);

      // An update of the field the gate's resetOn names consumes its
      // sign-off: an update of the sub-table row.
      await db.transaction(store => runUpdate(onDocs(store), 'Doc', 'd2', { title: 'Memo, revised' }, alice));
      expect((await subRows())[0]!.values).toEqual({ state: 'sent', subject: 'erin', note: 'Fine', at: expect.any(Number), consumedAt: expect.any(Number) });
      // The next sign-off takes the next number, and its withdrawal deletes its row.
      expect(await run('signOff', { state: 'sent' }, reviewer)).toMatchObject({ state: 'sent', subject: 'erin', signedBy: ['erin'], count: 1 });
      expect((await subRows()).map(row => row.key)).toEqual(['0000000001', '0000000002']);
      expect(await run('withdrawSignOff', { state: 'sent' }, reviewer)).toMatchObject({ state: 'sent', subject: 'erin' });
      expect((await subRows()).map(row => row.key)).toEqual(['0000000001']);

      // A delete of the row deletes its sub-table rows.
      await db.transaction(store => runDelete(onDocs(store), 'Doc', 'd2', alice));
      expect(await readDoc('d2')).toBeNull();
      expect(await db.rows(`SELECT number FROM doc_approvals_sign_offs WHERE doc_id = ${p(1)}`, ['d2'])).toEqual([]);
    });

    /** A host over a transaction of the database with jobLayout, at the test's clock. */
    const onJobs = (store: RulesStore): RulesHost => ({ core: core(), layout: jobLayout, store, now: () => (clock += 1000) });
    const fenced = (token: unknown) => ({ preconditions: { Lease: { token } } });

    test("a lease's fencing token, Lease's precondition: an update, an operation and a delete that present the token the row is at are saved, and one that presents none or another is refused and writes nothing", async () => {
      const wren: CoreCaller = { subject: 'wren', permissions: [] };
      await db.transaction(store => runCreate(onJobs(store), 'Job', { title: 'Build' }, wren, { id: 'j1' }));
      const acquired = (await db.transaction(store => runOperation(onJobs(store), 'Job', 'j1', 'Lease', 'acquire', {}, wren))) as { token: number; expiresAt: number };
      expect(acquired).toEqual({ token: 1, expiresAt: clock + 60000, heartbeatMs: 20000 });
      // The BIGINT token reads back a number on both dialects, and the expiry is armed.
      expect((await db.transaction(store => readRow(onJobs(store), 'Job', 'j1')))?.owned).toEqual({
        Lease: { holder: 'wren', token: 1, acquiredAt: clock, renewedAt: clock, expiresAt: acquired.expiresAt, ttlMs: 60000, expiries: 0 },
      });
      expect(await db.transaction(store => readArmedDeadlines(onJobs(store), 'Job', 'j1'))).toEqual([{ useId: 'Lease', name: 'expire', at: acquired.expiresAt, payload: null }]);
      const version = async () => Number((await db.rows(`SELECT _version FROM job WHERE id = ${p(1)}`, ['j1']))[0]!._version);
      const before = await version();
      await expect(db.transaction(store => runUpdate(onJobs(store), 'Job', 'j1', { title: 'Mine' }, wren))).rejects.toMatchObject({ code: 'vetoed', details: { vetoCode: 'token_required' } });
      await expect(db.transaction(store => runUpdate(onJobs(store), 'Job', 'j1', { title: 'Mine' }, wren, fenced(0)))).rejects.toMatchObject({
        code: 'vetoed',
        details: { vetoCode: 'token_stale', vetoDetails: { token: 0, current: 1 } },
      });
      expect(await version()).toBe(before);
      await db.transaction(store => runUpdate(onJobs(store), 'Job', 'j1', { title: 'Mine' }, wren, fenced(1)));
      expect((await db.transaction(store => readRow(onJobs(store), 'Job', 'j1')))?.own).toEqual({ title: 'Mine' });
      const beat = (await db.transaction(store => runOperation(onJobs(store), 'Job', 'j1', 'Lease', 'heartbeat', {}, wren, fenced(1)))) as { expiresAt: number };
      expect(beat).toEqual({ expiresAt: clock + 60000, directives: [] });
      // The heartbeat cleared and armed the expiry again: one live message, at the new expiry.
      expect(await db.transaction(store => readArmedDeadlines(onJobs(store), 'Job', 'j1'))).toEqual([{ useId: 'Lease', name: 'expire', at: beat.expiresAt, payload: null }]);
      await expect(db.transaction(store => runDelete(onJobs(store), 'Job', 'j1', wren, fenced(0)))).rejects.toMatchObject({ code: 'vetoed', details: { vetoCode: 'token_stale' } });
      await db.transaction(store => runDelete(onJobs(store), 'Job', 'j1', wren, fenced(1)));
      expect(await db.transaction(store => readRow(onJobs(store), 'Job', 'j1'))).toBeNull();
      expect(await db.rows(`SELECT 1 FROM job_deadline_queue WHERE row_key = ${p(1)}`, ['j1'])).toEqual([]);
    });

    test("a malformed precondition is refused as invalid_argument before the row is read, a key no row holds among them, and one of a use whose behavior takes none too", async () => {
      const otto: CoreCaller = { subject: 'otto', permissions: [] };
      await db.transaction(store => runCreate(onJobs(store), 'Job', { title: 'Test' }, otto, { id: 'j2' }));
      const malformed = {
        code: 'invalid_argument',
        status: 400,
        class: 'PreconditionsError',
        message: "preconditions of Job: /Lease: must have required property 'token'",
        details: { issues: [{ path: '/Lease', message: "must have required property 'token'" }] },
      };
      await expect(db.transaction(store => runUpdate(onJobs(store), 'Job', 'j2', { title: 'x' }, otto, { preconditions: { Lease: {} } }))).rejects.toMatchObject({ refusal: malformed });
      await expect(db.transaction(store => runUpdate(onJobs(store), 'Job', 'j9', { title: 'x' }, otto, { preconditions: { Lease: {} } }))).rejects.toMatchObject({ refusal: malformed });
      await expect(db.transaction(store => runOperation(onJobs(store), 'Job', 'j2', 'Lease', 'acquire', {}, otto, fenced(-1)))).rejects.toMatchObject({ code: 'invalid_argument', class: 'PreconditionsError' });
      await expect(db.transaction(store => runDelete(onJobs(store), 'Job', 'j2', otto, { preconditions: { Retries: { token: 1 } } }))).rejects.toMatchObject({
        code: 'invalid_argument',
        message: 'preconditions of Job: /Retries: Job has no behavior use Retries (its uses that take preconditions: Lease)',
      });
      // A precondition on a create is refused: only an update, a delete and an operation present one.
      await expect(db.transaction(store => runCreate(onJobs(store), 'Job', { title: 'New' }, otto, { id: 'j3', ...fenced(0) }))).rejects.toMatchObject({ code: 'invalid_argument', class: 'PreconditionsError' });
      expect(await db.transaction(store => readRow(onJobs(store), 'Job', 'j3'))).toBeNull();
      expect((await db.transaction(store => readRow(onJobs(store), 'Job', 'j2')))?.version).toBe(1);
    });

    /** Member's table and its two sub-tables, as sqlgen lays them out, made once; and its rows, written past the adapter. */
    let members: Promise<void> | undefined;
    const memberTables = (): Promise<void> =>
      (members ??= (async () => {
        const t = columnTypes(db.dialect);
        const uuid = db.dialect === 'postgres' ? 'UUID' : 'TEXT';
        const surrogate = db.dialect === 'postgres' ? 'UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY' : 'INTEGER PRIMARY KEY';
        await db.exec(`CREATE TABLE member (
  id ${t.key},
  owner ${uuid},
  vendor ${t.text},
  rank ${t.integer},
  paid ${t.boolean},
  tally_state ${t.text},
  deleted_at ${t.timestamp},
  _version ${t.version}
)`);
        if (db.dialect === 'postgres') for (const ddl of bumpVersion('member')) await db.exec(ddl);
        for (const name of ['counts', 'notes']) {
          const fields = name === 'counts' ? `used ${t.integer}, reset_at ${t.timestamp}` : `text ${t.text}`;
          await db.exec(`CREATE TABLE member_tally_${name} (id ${surrogate}, member_id ${t.text} NOT NULL REFERENCES member (id) ON DELETE CASCADE, name ${t.text} NOT NULL, ${fields}, UNIQUE (member_id, name))`);
        }
        const insert = `INSERT INTO member (id, owner, vendor, rank, paid, deleted_at) VALUES (${p(1)}, ${p(2)}, ${p(3)}, ${p(4)}, ${p(5)}, ${p(6)})`;
        const bool = (value: boolean) => (db.dialect === 'postgres' ? value : value ? 1 : 0);
        const deleted = db.dialect === 'postgres' ? new Date(1_000) : new Date(1_000).toISOString();
        // m1 to m5 in key order: m4 is deleted, m5 has no owner, no rank and
        // no vendor, and m3 is another owner's.
        await db.exec(insert, ['m1', DANA.column, 'a', 2, bool(false), null]);
        await db.exec(insert, ['m2', DANA.column, 'a', 1, bool(true), null]);
        await db.exec(insert, ['m3', ERIN.column, 'b', 3, bool(false), null]);
        await db.exec(insert, ['m4', DANA.column, 'a', 4, bool(false), deleted]);
        await db.exec(insert, ['m5', null, null, null, null, null]);
        const reset = db.dialect === 'postgres' ? new Date(5_000) : new Date(5_000).toISOString();
        // The sub-tables' rows, inserted out of key order: m2's counts tokens
        // and calls, m1's note, none of m3's.
        await db.exec(`INSERT INTO member_tally_counts (member_id, name, used, reset_at) VALUES (${p(1)}, ${p(2)}, ${p(3)}, ${p(4)})`, ['m2', 'tokens', 10, reset]);
        await db.exec(`INSERT INTO member_tally_counts (member_id, name, used) VALUES (${p(1)}, ${p(2)}, ${p(3)})`, ['m2', 'calls', 3]);
        await db.exec(`INSERT INTO member_tally_counts (member_id, name, used) VALUES (${p(1)}, ${p(2)}, ${p(3)})`, ['m4', 'calls', 1]);
        await db.exec(`INSERT INTO member_tally_notes (member_id, name, text) VALUES (${p(1)}, ${p(2)}, ${p(3)})`, ['m1', 'why', 'spare']);
      })());
    /** A host over a transaction of the database with memberLayout and core, at the test's clock. */
    const onMembers = (store: RulesStore, rules: RulesCore = sweeper): RulesHost => ({ core: rules, layout: memberLayout, store, now: () => (clock += 1000) });
    const rowsOf = (equal: Readonly<Record<string, unknown>> | undefined, after?: string, limit = 500, tables?: { useId: string; table: string }[]) =>
      db.transaction(store => readRows(onMembers(store), 'Member', equal, tables, after, limit));
    const keys = (read: CoreLinkedRows) => read.rows.map(row => row.key);

    test("a read across a table answers the type's live rows in key order, each own field equal names held to its value: a string, a number, a boolean, a UUID in either form, and null for none (D104)", async () => {
      await memberTables();
      // Every live row, m4 deleted left out, each read as a row read reads it.
      const all = await rowsOf(undefined);
      expect(keys(all)).toEqual(['m1', 'm2', 'm3', 'm5']);
      expect(all.more).toBe(false);
      expect(all.rows[0]).toEqual({ key: 'm1', row: { own: { owner: DANA.wire, vendor: 'a', rank: 2, paid: false }, owned: {}, version: 1 } });
      expect(all.rows[3]).toEqual({ key: 'm5', row: { own: {}, owned: {}, version: 1 } });
      expect(keys(await rowsOf({ vendor: 'a' }))).toEqual(['m1', 'm2']);
      expect(keys(await rowsOf({ rank: 3 }))).toEqual(['m3']);
      expect(keys(await rowsOf({ paid: true }))).toEqual(['m2']);
      expect(keys(await rowsOf({ owner: DANA.wire, vendor: 'a' }))).toEqual(['m1', 'm2']);
      expect(keys(await rowsOf({ owner: ERIN.column }))).toEqual(['m3']);
      // A value of a UUID field that is no UUID: no column holds it.
      expect(keys(await rowsOf({ owner: 'x' }))).toEqual([]);
      expect(keys(await rowsOf({ owner: null }))).toEqual(['m5']);
      expect(keys(await rowsOf({ vendor: null, rank: null }))).toEqual(['m5']);
      expect(keys(await rowsOf({ vendor: 'nobody' }))).toEqual([]);
    });

    test('a read across a table pages: at most limit rows after the key after, and whether more follow', async () => {
      await memberTables();
      const first = await rowsOf(undefined, undefined, 2);
      expect([keys(first), first.more]).toEqual([['m1', 'm2'], true]);
      const second = await rowsOf(undefined, 'm2', 2);
      expect([keys(second), second.more]).toEqual([['m3', 'm5'], false]);
      expect(await rowsOf(undefined, 'm5', 2)).toEqual({ rows: [], more: false });
      const exact = await rowsOf({ vendor: 'a' }, undefined, 2);
      expect([keys(exact), exact.more]).toEqual([['m1', 'm2'], false]);
    });

    test("a read across a table as the caller answers the rows the host's readFilter keeps, or its rowsFilter when it has one, kept before the page is cut, and every row on a host with neither; a plain read on the same host holds no filter (#1260)", async () => {
      await memberTables();
      // The caller reads the members of rank 2 and up: m1 and m3.
      const types: string[] = [];
      const readFilter = (type: string, args: unknown[], offset: number) => {
        types.push(type);
        args.push(2);
        return [`"member"."rank" >= ${p(offset + 1)}`];
      };
      const nobody = () => ['1 = 0'];
      const byRows: Partial<RulesHost> = { readFilter: nobody, rowsFilter: readFilter };
      const read = (asCaller: boolean, host: Partial<RulesHost>, equal?: Record<string, unknown>, after?: string, limit = 500) =>
        db.transaction(async store => {
          const page = await readRows({ ...onMembers(store), ...host }, 'Member', equal, [{ useId: 'Tally', table: 'notes' }], after, limit, asCaller);
          return [...keys(page), ...(page.more ? ['...'] : [])];
        });
      for (const [equal, after, limit, seen, every] of [
        [undefined, undefined, 500, ['m1', 'm3'], ['m1', 'm2', 'm3', 'm5']],
        // A full page of two holds both the caller sees; a page of one says
        // that another it sees follows.
        [undefined, undefined, 2, ['m1', 'm3'], ['m1', 'm2', '...']],
        [undefined, undefined, 1, ['m1', '...'], ['m1', '...']],
        [{ vendor: 'a' }, undefined, 500, ['m1'], ['m1', 'm2']],
        [{ vendor: 'a' }, 'm1', 500, [], ['m2']],
        [{ owner: DANA.wire }, undefined, 500, ['m1'], ['m1', 'm2']],
      ] as const) {
        expect(await read(true, { readFilter }, equal, after, limit)).toEqual([...seen]);
        expect(await read(false, { readFilter }, equal, after, limit)).toEqual([...every]);
        expect(await read(true, byRows, equal, after, limit)).toEqual([...seen]);
        expect(await read(false, byRows, equal, after, limit)).toEqual([...every]);
        expect(await read(true, {}, equal, after, limit)).toEqual([...every]);
      }
      expect(new Set(types)).toEqual(new Set(['Member']));

      // The core asks it of the adapter as a kind of its own, and under a
      // lock on SQLite the page is checked among the caller's rows: a row
      // inserted after the read that the caller does not see leaves the
      // command as it ran, and one it sees runs it again.
      const sweep = (store: RulesStore, host: Partial<RulesHost>, lock?: string) =>
        execute({ ...onMembers(store), ...host }, 'Member', { caller: alice, now: clock, action: { kind: 'tableOperation', useId: 'Tally', operation: 'sweep', params: { vendor: 'b', read: true, asCaller: true, lock } } });
      for (const host of [{ readFilter }, byRows]) expect((await db.transaction(store => sweep(store, host))).result).toEqual({ read: 1 });
      if (db.dialect !== 'sqlite') return;
      for (const [host, rank, read, attempts] of [
        [{ readFilter }, 1, 1, 1],
        [{ readFilter }, 9, 2, 2],
        [byRows, 1, 1, 1],
        [byRows, 9, 2, 2],
      ] as const) {
        let applies = 0;
        const inserting = (store: RulesStore): RulesStore => ({
          ...store,
          async apply(statements) {
            if (applies++ === 0) await db.concurrently(`INSERT INTO member (id, vendor, rank) VALUES (${p(1)}, ${p(2)}, ${p(3)})`, [`n${rank}`, 'b', rank]);
            return store.apply(statements);
          },
        });
        try {
          const applied = await db.transaction(store => sweep(inserting(store), host, 'Member/sweep'));
          expect([applied.result, applied.attempts]).toEqual([{ read }, attempts]);
        } finally {
          await db.exec(`DELETE FROM member WHERE id = ${p(1)}`, [`n${rank}`]);
        }
      }
    });

    test("a read across a table takes each named sub-table's rows of every row of the page, each table's in key order and converted, an empty list for a row that has none", async () => {
      await memberTables();
      const read = await rowsOf({ owner: DANA.wire }, undefined, 500, [
        { useId: 'Tally', table: 'counts' },
        { useId: 'Tally', table: 'notes' },
      ]);
      expect(read.rows.map(row => [row.key, row.tables])).toEqual([
        ['m1', { Tally: { counts: [], notes: [{ key: 'why', values: { text: 'spare' } }] } }],
        [
          'm2',
          {
            Tally: {
              counts: [
                { key: 'calls', values: { used: 3 } },
                { key: 'tokens', values: { used: 10, resetAt: 5_000 } },
              ],
              notes: [],
            },
          },
        ],
      ]);
      // A page with no rows reads no sub-table and answers none.
      expect(await rowsOf({ vendor: 'nobody' }, undefined, 500, [{ useId: 'Tally', table: 'counts' }])).toEqual({ rows: [], more: false });
    });

    test("a read across a table of more rows than D1 binds values reads each named sub-table's rows of the page in statements of at most 100 bound values on SQLite", async () => {
      await memberTables();
      // 150 rows of their own vendor, each with a note: on SQLite a store
      // that refuses a statement of more than 100 bound values, as D1 does.
      const keysOf = Array.from({ length: 150 }, (_, i) => `z${String(i).padStart(3, '0')}`);
      for (const key of keysOf) {
        await db.exec(`INSERT INTO member (id, vendor) VALUES (${p(1)}, ${p(2)})`, [key, 'bulk']);
        await db.exec(`INSERT INTO member_tally_notes (member_id, name, text) VALUES (${p(1)}, ${p(2)}, ${p(3)})`, [key, 'why', key]);
      }
      const bound: number[] = [];
      const likeD1 = (store: RulesStore): RulesStore =>
        db.dialect === 'postgres'
          ? store
          : {
              ...store,
              async query(text, values) {
                bound.push(values.length);
                if (values.length > 100) throw new Error(`too many SQL variables: ${values.length}`);
                return store.query(text, values);
              },
            };
      try {
        const read = await db.transaction(store => readRows(onMembers(likeD1(store)), 'Member', { vendor: 'bulk' }, [{ useId: 'Tally', table: 'notes' }], undefined, 500));
        expect(keys(read)).toEqual(keysOf);
        expect(read.rows.map(row => row.tables)).toEqual(keysOf.map(key => ({ Tally: { notes: [{ key: 'why', values: { text: key } }] } })));
        if (db.dialect !== 'postgres') expect(bound).toEqual([1, 100, 50]);
      } finally {
        await db.exec(`DELETE FROM member_tally_notes WHERE member_id IN (SELECT id FROM member WHERE vendor = ${p(1)})`, ['bulk']);
        await db.exec(`DELETE FROM member WHERE vendor = ${p(1)}`, ['bulk']);
      }
    });

    test("a read across a table of a field that is no own column, or of a sub-table the layout does not give the type, refuses as internal; a type the layout lacks has no rows", async () => {
      await memberTables();
      await expect(rowsOf({ tallyState: 'x' })).rejects.toMatchObject({ code: 'internal', message: "rules: Member has no own field tallyState in the behaviors' layout" });
      await expect(rowsOf(undefined, undefined, 500, [{ useId: 'Tally', table: 'holds' }])).rejects.toMatchObject({ code: 'internal', message: "rules: Member's use Tally (Tally) keeps no table holds in the behaviors' layout" });
      expect(await db.transaction(store => readRows(onMembers(store), 'Nobody', {}, [], undefined, 500))).toEqual({ rows: [], more: false });
    });

    test('an operation of the table as a whole runs as a command without a row: a read-only one reads every page and writes nothing, and a writing one writes each row its calls write, held to its version (D104)', async () => {
      await memberTables();
      const versions = async () => (await db.rows('SELECT id, _version, tally_state FROM member ORDER BY id')).map(row => `${row.id}@${Number(row._version)}:${row.tally_state ?? '-'}`);
      const before = await versions();
      expect(await db.transaction(store => runTableOperation(onMembers(store), 'Member', 'Tally', 'sweep', { vendor: 'a', read: true }, alice))).toEqual({ read: 2 });
      expect(await versions()).toEqual(before);
      const applied = await db.transaction(store => execute(onMembers(store), 'Member', { caller: alice, now: clock, action: { kind: 'tableOperation', useId: 'Tally', operation: 'sweep', params: { vendor: 'a', state: 'out' } } }));
      expect([applied.result, applied.key, applied.attempts]).toEqual([{ swept: 2 }, null, 1]);
      expect(await versions()).toEqual(['m1@2:out', 'm2@2:out', 'm3@1:-', 'm4@1:-', 'm5@1:-']);
      // A command that writes no row applies nothing.
      expect(await db.transaction(store => runTableOperation(onMembers(store), 'Member', 'Tally', 'sweep', { vendor: 'nobody' }, alice))).toEqual({ swept: 0 });
      expect(await versions()).toEqual(['m1@2:out', 'm2@2:out', 'm3@1:-', 'm4@1:-', 'm5@1:-']);
    });

    test('a row another connection moves between the read across a table and the apply moves the operation of the table, which runs again over it', async () => {
      await memberTables();
      let applies = 0;
      const movingMember = (store: RulesStore): RulesStore => ({
        ...store,
        async apply(statements) {
          if (applies++ === 0) await db.concurrently(`UPDATE member SET rank = rank + 10, _version = _version + 1 WHERE id = ${p(1)}`, ['m2']);
          return store.apply(statements);
        },
      });
      const applied = await db.transaction(store => execute(onMembers(movingMember(store)), 'Member', { caller: alice, now: clock, action: { kind: 'tableOperation', useId: 'Tally', operation: 'sweep', params: { vendor: 'a', state: 'back' } } }));
      expect([applied.result, applied.attempts]).toEqual([{ swept: 2 }, 2]);
      const rows = await db.rows(`SELECT id, rank, tally_state, _version FROM member WHERE vendor = ${p(1)} AND deleted_at IS NULL ORDER BY id`, ['a']);
      expect(rows.map(row => [row.id, Number(row.rank), row.tally_state, Number(row._version)])).toEqual([
        ['m1', 2, 'back', 3],
        ['m2', 11, 'back', 4],
      ]);
    });

    test("a count read answers how many of a row's sub-table rows meet its condition, or how many it holds, 0 for a row that has none, and refuses a test it cannot apply as internal (#587)", async () => {
      await memberTables();
      const count = (key: string, where?: CoreCondition): CoreReadRequest => ({ kind: 'count', type: 'Member', key, useId: 'Tally', table: 'counts', ...(where === undefined ? {} : { where }) });
      const reads = [count('m2'), count('m2', { used: { gt: 5 } }), count('m2', { name: { in: ['calls', 'x'] } }), count('m3')];
      const counting = (requests: readonly CoreReadRequest[]): RulesCore => ({
        run(_spec, _command, answers = {}) {
          if ((answers.reads ?? []).length === 0) return { read: requests };
          return { done: { changed: { result: answers.reads!.map(read => read.answer) } } };
        },
      });
      const applied = await db.transaction(store => execute({ core: counting(reads), layout: memberLayout, store, now: () => clock }, 'Member', { caller: alice, now: clock, action: { kind: 'operation', key: 'm2', useId: 'Tally', operation: 'sweep', params: {} } }));
      expect(applied.result).toEqual([{ count: 2 }, { count: 1 }, { count: 1 }, { count: 0 }]);
      await expect(
        db.transaction(store => execute({ core: counting([count('m2', { used: { gte: 1.5 } })]), layout: memberLayout, store, now: () => clock }, 'Member', { caller: alice, now: clock, action: { kind: 'operation', key: 'm2', useId: 'Tally', operation: 'sweep', params: {} } }))
      ).rejects.toMatchObject({
        code: 'internal',
        message: "rules: a count of Member's sub-table counts tests used gte 1.5, which the adapter cannot apply in SQL, and a count holds no rows for the core to apply it to (#587)",
      });
    });

    test(`a read across a table under a lock ${dialect.name === 'Postgres' ? 'is made under the advisory lock' : 'is fenced in the unit on SQLite and retries when a concurrent write changes the page'}`, async () => {
      await memberTables();
      const result = await db.transaction(store => runTableOperation(onMembers(store), 'Member', 'Tally', 'sweep', { vendor: 'a', read: true, lock: 'Member/sweep' }, alice));
      expect(result).toEqual({ read: 2 });
      if (db.dialect === 'sqlite') {
        let applies = 0;
        const insertingMember = (store: RulesStore): RulesStore => ({
          ...store,
          async apply(statements) {
            if (applies++ === 0) await db.concurrently(`INSERT INTO member (id, vendor, rank) VALUES (${p(1)}, ${p(2)}, ${p(3)})`, ['m6', 'a', 6]);
            return store.apply(statements);
          },
        });
        const applied = await db.transaction(store =>
          execute(onMembers(insertingMember(store)), 'Member', {
            caller: alice,
            now: clock,
            action: { kind: 'tableOperation', useId: 'Tally', operation: 'sweep', params: { vendor: 'a', read: true, lock: 'Member/sweep' } },
          })
        );
        expect([applied.result, applied.attempts]).toEqual([{ read: 3 }, 2]);

        // Each write another connection makes between the read and the
        // apply runs the command again: a row of the page written, on a
        // column the read does not filter by, which moves its version
        // alone; a row of the page deleted.
        const sweepAfter = async (statement: string, values: unknown[], layout: RulesLayout = memberLayout) => {
          let applies = 0;
          const moving = (store: RulesStore): RulesStore => ({
            ...store,
            async apply(statements) {
              if (applies++ === 0) await db.concurrently(statement, values);
              return store.apply(statements);
            },
          });
          return db.transaction(store =>
            execute({ ...onMembers(moving(store)), layout }, 'Member', {
              caller: alice,
              now: clock,
              action: { kind: 'tableOperation', useId: 'Tally', operation: 'sweep', params: { vendor: 'a', read: true, lock: 'Member/sweep' } },
            })
          );
        };
        const written = await sweepAfter(`UPDATE member SET rank = rank + 10, _version = _version + 1 WHERE id = ${p(1)}`, ['m6']);
        expect([written.result, written.attempts]).toEqual([{ read: 3 }, 2]);
        const deleted = await sweepAfter(`DELETE FROM member WHERE id = ${p(1)}`, ['m6']);
        expect([deleted.result, deleted.attempts]).toEqual([{ read: 2 }, 2]);

        // A table the layout holds read-only (D152) has no version column:
        // nothing in a row says it moved, so a page of its rows read under
        // a lock is refused, not checked by key alone.
        // checkLayout refuses a table that composes behaviors with no
        // version column (#587), so the layout is checked before its
        // version is taken away, as Go's test builds a Layout past
        // ParseLayout, to reach the guard of the read itself.
        const unversioned: { -readonly [K in keyof RulesTable]: RulesTable[K] } = { ...memberLayout.types.Member! };
        const readOnly: RulesLayout = { ...memberLayout, types: { ...memberLayout.types, Member: unversioned } };
        checkLayout(readOnly);
        unversioned.version = '';
        await expect(sweepAfter('SELECT 1', [], readOnly)).rejects.toMatchObject({
          status: 500,
          code: 'internal',
          message: expect.stringContaining('a read under a lock of rows of member, which has no version column, cannot be checked when the command writes'),
        });
      }
    });

    if (dialect.name === 'bun:sqlite') {
      test('a linked read under a lock is fenced in the unit on SQLite and retries when a concurrent write adds a matching row', async () => {
        await memberTables();
        const linkedCore: RulesCore = {
          run(_spec, _command, answers = {}) {
            if ((answers.locks ?? []).length === 0) return { lock: ['Member/vendor-a'] };
            const found = answers.reads?.find(read => read.request.kind === 'linked' && (read.held ?? 0) > 0);
            if (found === undefined || !('linked' in found.answer)) {
              return { read: [{ kind: 'linked', type: 'Member', field: 'vendor', key: 'a', limit: 10 }] };
            }
            return { done: { changed: { result: { keys: found.answer.linked.rows.map(r => r.key) } } } };
          },
        };
        let applies = 0;
        const inserting = (store: RulesStore): RulesStore => ({
          ...store,
          async apply(statements) {
            if (applies++ === 0) await db.concurrently(`INSERT INTO member (id, vendor, rank) VALUES (${p(1)}, ${p(2)}, ${p(3)})`, ['m7', 'a', 7]);
            return store.apply(statements);
          },
        });
        const applied = await db.transaction(store =>
          execute(
            { core: linkedCore, layout: memberLayout, store: inserting(store), now: () => clock },
            'Member',
            { caller: alice, now: clock, action: { kind: 'tableOperation', useId: 'Tally', operation: 'sweep', params: {} } }
          )
        );
        expect([applied.result, applied.attempts]).toEqual([{ keys: ['m1', 'm2', 'm7'] }, 2]);
        await db.exec(`DELETE FROM member WHERE id = ${p(1)}`, ['m7']);
      });

      test('a sub-table read of a beside-writing behavior under a lock is fenced in the unit on SQLite and retries when a sub-row changes without bumping the parent version', async () => {
        await memberTables();
        const besideCore: RulesCore = {
          declarations: () => [{ name: 'Tally', operations: [{ beside: true }] }],
          run(_spec, _command, answers = {}) {
            if ((answers.locks ?? []).length === 0) return { lock: ['Member/m1/notes'] };
            const found = answers.reads?.find(read => read.request.kind === 'subRows' && (read.held ?? 0) > 0);
            if (found === undefined || !('subRows' in found.answer)) {
              return { read: [{ kind: 'subRows', type: 'Member', key: 'm1', useId: 'Tally', table: 'notes' }] };
            }
            return { done: { changed: { result: { notes: found.answer.subRows } } } };
          },
        };
        let applies = 0;
        const insertingSubRow = (store: RulesStore): RulesStore => ({
          ...store,
          async apply(statements) {
            if (applies++ === 0) await db.concurrently(`INSERT INTO member_tally_notes (member_id, name, text) VALUES (${p(1)}, ${p(2)}, ${p(3)})`, ['m1', 'b', 'fresh']);
            return store.apply(statements);
          },
        });
        const applied = await db.transaction(store =>
          execute(
            { core: besideCore, layout: memberLayout, store: insertingSubRow(store), now: () => clock },
            'Member',
            { caller: alice, now: clock, action: { kind: 'operation', key: 'm1', useId: 'Tally', operation: 'sweep', params: {} } }
          )
        );
        expect(applied.attempts).toBe(2);
        expect(applied.result).toEqual({
          notes: [
            { key: 'b', values: { text: 'fresh' } },
            { key: 'why', values: { text: 'spare' } },
          ],
        });

        // Updating a sub-row value without changing the parent row version also triggers a retry.
        applies = 0;
        const updatingSubRow = (store: RulesStore): RulesStore => ({
          ...store,
          async apply(statements) {
            if (applies++ === 0) await db.concurrently(`UPDATE member_tally_notes SET text = ${p(1)} WHERE member_id = ${p(2)} AND name = ${p(3)}`, ['edited', 'm1', 'b']);
            return store.apply(statements);
          },
        });
        const updated = await db.transaction(store =>
          execute(
            { core: besideCore, layout: memberLayout, store: updatingSubRow(store), now: () => clock },
            'Member',
            { caller: alice, now: clock, action: { kind: 'operation', key: 'm1', useId: 'Tally', operation: 'sweep', params: {} } }
          )
        );
        expect(updated.attempts).toBe(2);
        expect(updated.result).toEqual({
          notes: [
            { key: 'b', values: { text: 'edited' } },
            { key: 'why', values: { text: 'spare' } },
          ],
        });
        await db.exec(`DELETE FROM member_tally_notes WHERE member_id = ${p(1)} AND name = ${p(2)}`, ['m1', 'b']);
      });

      test('a count read under a lock is checked in the unit on SQLite and retries when a concurrent write adds a sub-row it counts (#587)', async () => {
        await memberTables();
        const countingCore: RulesCore = {
          run(_spec, _command, answers = {}) {
            if ((answers.locks ?? []).length === 0) return { lock: ['Member/m1/notes'] };
            const found = answers.reads?.find(read => read.request.kind === 'count' && (read.held ?? 0) > 0);
            if (found === undefined || !('count' in found.answer)) {
              return { read: [{ kind: 'count', type: 'Member', key: 'm1', useId: 'Tally', table: 'notes' }] };
            }
            return { done: { changed: { result: { notes: found.answer.count } } } };
          },
        };
        let applies = 0;
        const insertingSubRow = (store: RulesStore): RulesStore => ({
          ...store,
          async apply(statements) {
            if (applies++ === 0) await db.concurrently(`INSERT INTO member_tally_notes (member_id, name, text) VALUES (${p(1)}, ${p(2)}, ${p(3)})`, ['m1', 'c', 'counted']);
            return store.apply(statements);
          },
        });
        const applied = await db.transaction(store =>
          execute(
            { core: countingCore, layout: memberLayout, store: insertingSubRow(store), now: () => clock },
            'Member',
            { caller: alice, now: clock, action: { kind: 'operation', key: 'm1', useId: 'Tally', operation: 'sweep', params: {} } }
          )
        );
        expect([applied.result, applied.attempts]).toEqual([{ notes: 2 }, 2]);
        await db.exec(`DELETE FROM member_tally_notes WHERE member_id = ${p(1)} AND name = ${p(2)}`, ['m1', 'c']);
      });
    }

    if (dialect.name === 'Postgres') {
      test("a lock is the transaction's advisory lock on the key, which another connection cannot take until it ends", async () => {
        await db.transaction(async store => {
          await store.lock('Stock/sku-1');
          const [other] = await db.rows('SELECT pg_try_advisory_xact_lock(hashtextextended($1, 0)) AS taken', ['Stock/sku-1']);
          expect(other!.taken).toBe(false);
        });
        const [after] = await db.rows('SELECT pg_try_advisory_xact_lock(hashtextextended($1, 0)) AS taken', ['Stock/sku-1']);
        expect(after!.taken).toBe(true);
      });
    }
  });
}
