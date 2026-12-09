// fixture-approvals-identity-db's Change through its generated repositories
// on Postgres (#1097, #1094): its gate reads each signer's permission
// again at each guard (recheckPermission, D200). Here the signers are a
// gateway's, not rows of the database's identity tables, which stay empty:
// the repositories are opened with a permissions lookup
// (createOrm(pool, { permissionsLookup })), which the behaviors' core's
// permissions read asks each time, and bound to the test's schema
// (schema), over a pool whose connections name no schema.
// TestApprovalsRecheckWithAPermissionsLookupOnPostgres generates the
// package and runs these cases.
import { afterAll, beforeAll, describe, expect, test } from 'bun:test';
import pg from 'pg';
import type { PermissionsLookup } from '@superschematic/http-runtime/postgres';
import { alice, bob, database, dsn, type TestDatabase } from './harness';
import { createOrm } from './orm';

const APPROVE = 'changes.approve';

let db: TestDatabase;
/** A pool whose connections' search_path names no schema of the test's. */
let pool: pg.Pool;

/** What the gateway grants now, by subject. */
const granted = new Map<string, string[]>();
/** Each read the lookup was asked. */
const asked: { subjects: readonly string[]; agents: readonly string[] }[] = [];
let failing = false;

const lookup: PermissionsLookup = async request => {
  asked.push(request);
  if (failing) throw new Error('the gateway is down');
  return Object.fromEntries(request.subjects.filter(subject => granted.has(subject)).map(subject => [subject, granted.get(subject)!]));
};

/** The repositories as a signer: their subject, and the permissions the request's caller held when it began. */
const as = (orm: ReturnType<typeof createOrm>, who: string, ...permissions: string[]) => orm.withUser(who).withBehaviorCaller({ subject: who, permissions });

/** The core's refusal of a command: its code and its details' text. */
async function refusal(command: Promise<unknown>): Promise<{ code: string; details: string }> {
  try {
    await command;
  } catch (error) {
    const refused = (error as { refusal?: { code: string; details?: unknown } }).refusal;
    if (refused === undefined) throw error;
    return { code: refused.code, details: JSON.stringify(refused.details ?? null) };
  }
  throw new Error('the command was not refused');
}

const MISSING = { code: 'vetoed', details: expect.stringContaining('approvals_missing') };

beforeAll(async () => {
  db = await database('ts_approvals_lookup');
  pool = new pg.Pool({ connectionString: dsn, max: 2 });
});

afterAll(async () => {
  await pool?.end();
  await db?.drop();
});

describe("Approvals' recheckPermission with a permissions lookup", () => {
  test('a sign-off counts while the lookup says its signer holds the permission, and stops counting once it is revoked there', async () => {
    const orm = createOrm(pool, { schema: db.schema, requireSchema: true, permissionsLookup: lookup });
    granted.set(alice, [APPROVE]);
    const reviewer = as(orm, alice, APPROVE);
    const change = await reviewer.change.createOne({ title: 'Bump the timeout' } as never);
    const id = change.id as never;
    await reviewer.change.approvals.signOff(id, { state: 'ready' } as never);

    // Revoked at the gateway after signing: the recheck reads it now.
    asked.length = 0;
    granted.delete(alice);
    expect(await refusal(reviewer.change.status.transition(id, { to: 'ready' } as never))).toEqual(MISSING);
    expect(asked.length).toBeGreaterThan(0);
    expect(asked.every(request => request.subjects.includes(alice))).toBe(true);

    // Granted back, the same sign-off counts again.
    granted.set(alice, [APPROVE]);
    expect(await reviewer.change.status.transition(id, { to: 'ready' } as never)).toEqual({ from: 'open', to: 'ready' });
    await reviewer.change.status.transition(id, { to: 'open' } as never);

    // A permission that covers nothing of the gate's does not count, and one that is no list is none.
    granted.set(alice, ['changes.read']);
    expect(await refusal(reviewer.change.status.transition(id, { to: 'ready' } as never))).toEqual(MISSING);
    granted.set(alice, APPROVE as never);
    expect(await refusal(reviewer.change.status.transition(id, { to: 'ready' } as never))).toEqual(MISSING);
    // The identity tables were never written: the lookup alone answered.
    expect((await db.pool.query('SELECT count(*)::int AS n FROM account')).rows[0].n).toBe(0);
  });

  test("the recheck is not answered from what the request's caller held when it began, unless the host's lookup says so", async () => {
    const orm = createOrm(pool, { schema: db.schema, permissionsLookup: lookup });
    granted.set(bob, [APPROVE]);
    // The caller holds the permission in its own request: the snapshot.
    const reviewer = as(orm, bob, APPROVE);
    const change = await reviewer.change.createOne({ title: 'Raise the limit' } as never);
    const id = change.id as never;
    await reviewer.change.approvals.signOff(id, { state: 'ready' } as never);
    granted.delete(bob);
    // The snapshot still says it holds the permission, and the gate does not read it.
    expect(await refusal(reviewer.change.status.transition(id, { to: 'ready' } as never))).toEqual(MISSING);

    // A host that means the snapshot to answer says so, in its lookup.
    const snapshot: PermissionsLookup = request => Object.fromEntries(request.subjects.filter(subject => subject === bob).map(subject => [subject, [APPROVE]]));
    const trusting = as(createOrm(pool, { schema: db.schema, permissionsLookup: snapshot }), bob, APPROVE);
    expect(await trusting.change.status.transition(id, { to: 'ready' } as never)).toEqual({ from: 'open', to: 'ready' });
  });

  test('a lookup that throws, and no lookup where the identity tables hold no signer, both deny', async () => {
    const orm = createOrm(pool, { schema: db.schema, permissionsLookup: lookup });
    granted.set(alice, [APPROVE]);
    const reviewer = as(orm, alice, APPROVE);
    const change = await reviewer.change.createOne({ title: 'Lower the timeout' } as never);
    const id = change.id as never;
    await reviewer.change.approvals.signOff(id, { state: 'ready' } as never);

    failing = true;
    try {
      expect(await refusal(reviewer.change.status.transition(id, { to: 'ready' } as never))).toEqual(MISSING);
    } finally {
      failing = false;
    }

    // With no lookup the layout's identity tables answer, and they hold no such user.
    const builtIn = as(createOrm(pool, { schema: db.schema }), alice, APPROVE);
    expect(await refusal(builtIn.change.status.transition(id, { to: 'ready' } as never))).toEqual(MISSING);

    // The lookup, asked again, admits it.
    expect(await reviewer.change.status.transition(id, { to: 'ready' } as never)).toEqual({ from: 'open', to: 'ready' });
    // Nothing set a session's search_path on the way.
    expect((await pool.query('SHOW search_path')).rows[0].search_path).not.toContain(db.schema);
  });
});
