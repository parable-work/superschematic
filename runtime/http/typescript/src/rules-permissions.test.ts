import { afterAll, beforeAll, describe, expect, test } from 'bun:test';
import type { RulesPermissions } from './rules';
import { readPermissions } from './rules-permissions';
import { postgresDatabase, rulesDsn, sqliteDatabase, type TestDatabase } from './rules.testing';
import { base62UUID, uuidValue } from './uuid';

/*
The core's permissions read (D200) through the adapter, as Approvals'
recheckPermission makes it: a user holds the permissions of every role a
grant gives them, each once; a user with no grant, a disabled one and a
pending one hold none; a subject no user row holds, or that is no UUID, is
left out; a layout that names no identity tables answers no subject. The
Go and Rust adapters' tests hold them to the same tables and answers.
*/

const ANN = '0e5c7d2a-4b1f-4c3e-9a8d-7f6e5d4c3b2a';
const BEN = '1f6d8e3b-5c2a-4d4f-8b9e-8a7f6e5d4c3b';
const CAM = '2a7e9f4c-6d3b-4e5a-9caf-9b8a7f6e5d4c';
const DOV = '3b8fa05d-7e4c-4f6b-8db0-ac9b8a7f6e5d';
const EVE = '4c9ab16e-8f5d-4a7c-9ec1-bdac9b8a7f6e';
const NOBODY = '5dabc27f-9a6e-4b8d-8fd2-cebdac9b8a7f';

/** Where fixture-approvals-identity-db's layout names its identity tables (behaviorlayout.Permissions). */
const identity: RulesPermissions = {
  users: 'account',
  user: { field: 'id', column: 'id', type: 'Identity.UUID' },
  credentials: 'user_credential',
  credentialUser: 'user_id',
  disabledAt: 'disabled_at',
  pendingAt: 'pending_at',
  grants: 'user_role_grant',
  grantUser: 'user_id',
  grantRole: 'role_id',
  roles: 'role',
  roleKey: 'id',
  rolePermissions: 'permissions',
};

/** The same with the agents' definitions table (#625), whose role column names a role by its name. */
const withAgents: RulesPermissions = { ...identity, agents: 'agent', agent: { field: 'id', column: 'id', type: 'Identity.UUID' }, agentRole: 'role', roleName: 'name' };

const TRIAGE = '6ebcd380-ab7f-4c9e-90e3-dfcebdac9b8a';
const SORTER = '7fcde491-bc80-4daf-81f4-e0dfcebdac9b';
const ROLELESS = '80def5a2-cd91-4eb0-92a5-f1e0dfcebdac';

const dialects: { name: string; skip: boolean; open: () => Promise<TestDatabase> }[] = [
  { name: 'bun:sqlite', skip: false, open: async () => sqliteDatabase() },
  { name: 'Postgres', skip: rulesDsn === '', open: postgresDatabase },
];

for (const dialect of dialects) {
  describe.skipIf(dialect.skip)(`the permissions read on ${dialect.name}`, () => {
    let db: TestDatabase;
    const p = (n: number) => (db.dialect === 'postgres' ? `$${n}` : `?${n}`);

    beforeAll(async () => {
      db = await dialect.open();
      const postgres = db.dialect === 'postgres';
      const uuid = postgres ? 'UUID' : 'TEXT';
      const ts = postgres ? 'TIMESTAMPTZ' : 'TEXT';
      await db.exec(`CREATE TABLE "account" (id ${uuid} PRIMARY KEY, email TEXT)`);
      await db.exec(`CREATE TABLE "user_credential" (id ${uuid} PRIMARY KEY, user_id ${uuid}, disabled_at ${ts}, pending_at ${ts})`);
      await db.exec(`CREATE TABLE "role" (id ${uuid} PRIMARY KEY, name TEXT, permissions ${postgres ? 'TEXT[]' : 'TEXT'})`);
      await db.exec(`CREATE TABLE "user_role_grant" (id ${uuid} PRIMARY KEY, user_id ${uuid}, role_id ${uuid})`);
      for (const [i, user] of [ANN, BEN, CAM, DOV, EVE].entries()) {
        await db.exec(`INSERT INTO "account" (id, email) VALUES (${p(1)}, ${p(2)})`, [user, `user${i}@example.com`]);
      }
      const at = postgres ? new Date('2026-01-02T03:04:05Z') : '2026-01-02T03:04:05Z';
      for (const [i, [user, disabled, pending]] of ([[ANN, null, null], [BEN, null, null], [CAM, at, null], [DOV, null, at]] as const).entries()) {
        await db.exec(`INSERT INTO "user_credential" (id, user_id, disabled_at, pending_at) VALUES (${p(1)}, ${p(2)}, ${p(3)}, ${p(4)})`, [`00000000-0000-4000-8000-00000000000${i}`, user, disabled, pending]);
      }
      const list = (items: string[]) => (postgres ? items : JSON.stringify(items));
      const reviewer = '00000000-0000-4000-8000-0000000000a1';
      const lead = '00000000-0000-4000-8000-0000000000a2';
      await db.exec(`INSERT INTO "role" (id, name, permissions) VALUES (${p(1)}, 'reviewer', ${p(2)})`, [reviewer, list(['changes.read', 'changes.approve'])]);
      await db.exec(`INSERT INTO "role" (id, name, permissions) VALUES (${p(1)}, 'lead', ${p(2)})`, [lead, list(['changes.approve', 'changes.lead'])]);
      await db.exec(`CREATE TABLE "agent" (id ${uuid} PRIMARY KEY, name TEXT, role TEXT)`);
      for (const [agent, name, role] of [[TRIAGE, 'triage', 'reviewer'], [SORTER, 'sorter', 'lead'], [ROLELESS, 'roleless', 'no-such-role']] as const) {
        await db.exec(`INSERT INTO "agent" (id, name, role) VALUES (${p(1)}, ${p(2)}, ${p(3)})`, [agent, name, role]);
      }
      for (const [i, [user, role]] of [[ANN, reviewer], [ANN, lead], [CAM, reviewer], [DOV, reviewer], [EVE, lead]].entries()) {
        await db.exec(`INSERT INTO "user_role_grant" (id, user_id, role_id) VALUES (${p(1)}, ${p(2)}, ${p(3)})`, [`00000000-0000-4000-8000-0000000000b${i}`, user, role]);
      }
    });
    afterAll(async () => db?.close());

    test("each subject's permissions through its roles' grants, none while disabled or pending, and a subject no user row holds left out", async () => {
      const ann = base62UUID(uuidValue(ANN)!);
      const held = await db.transaction(store => readPermissions(store, identity, [ann, BEN, CAM, DOV, EVE, NOBODY, 'no-uuid']));
      expect(held).toEqual({
        [ann]: ['changes.read', 'changes.approve', 'changes.lead'],
        [BEN]: [],
        [CAM]: [],
        [DOV]: [],
        [EVE]: ['changes.approve', 'changes.lead'],
      });
    });

    test("each Agent's permissions through its agent role, by the role's name, beside the subjects' (#625)", async () => {
      const triage = base62UUID(uuidValue(TRIAGE)!);
      const held = await db.transaction(store => readPermissions(store, withAgents, [BEN], [triage, SORTER, ROLELESS, NOBODY, 'no-uuid']));
      expect(held).toEqual({ [BEN]: [], [triage]: ['changes.read', 'changes.approve'], [SORTER]: ['changes.approve', 'changes.lead'], [ROLELESS]: [] });
      // A layout with no agents table answers no Agent, which the core holds to none.
      expect(await db.transaction(store => readPermissions(store, identity, [], [TRIAGE]))).toEqual({});
    });

    test('a layout that names no identity tables answers no subject', async () => {
      expect(await db.transaction(store => readPermissions(store, undefined, [ANN]))).toEqual({});
    });

    test("a host's lookup that says what the identity tables say answers as the built-in read does, and stands in place of the tables (#1097)", async () => {
      const ann = base62UUID(uuidValue(ANN)!);
      const subjects = [ann, BEN, CAM, DOV, EVE, NOBODY, 'no-uuid'];
      const builtIn = await db.transaction(store => readPermissions(store, identity, subjects));
      // The same roles, as a gateway holds them: a disabled and a pending user hold none there too.
      const external: Record<string, string[]> = {
        [ann]: ['changes.read', 'changes.approve', 'changes.approve', 'changes.lead'],
        [BEN]: [],
        [CAM]: [],
        [DOV]: [],
        [EVE]: ['changes.approve', 'changes.lead'],
      };
      const lookedUp = await db.transaction(store => readPermissions(store, undefined, subjects, [], async () => external));
      expect(lookedUp).toEqual(builtIn);
      // Where the layout names the tables too, the lookup alone answers: a role the tables grant and it does not is not held.
      const narrowed = await db.transaction(store => readPermissions(store, identity, subjects, [], async () => ({ [ann]: ['changes.read'] })));
      expect(narrowed).toEqual({ [ann]: ['changes.read'] });
    });
  });
}

/*
The permissions read with a host's lookup (#1097): what answers Approvals'
recheckPermission where the identity tables are not the database's. It is
asked each time the core asks, in place of the identity tables, and
whatever it does not plainly say is held to none.
*/
describe("the permissions read with a host's lookup", () => {
  /** A store whose tables must not be read: the lookup stands in their place. */
  const unread = { dialect: 'postgres', query: () => Promise.reject(new Error('the identity tables were read')) } as unknown as Parameters<typeof readPermissions>[0];

  test('answers what the lookup says of the subjects and the Agents asked about, each permission once, and reads no table', async () => {
    const asked: unknown[] = [];
    const lookup = async (request: { subjects: readonly string[]; agents: readonly string[] }) => {
      asked.push(request);
      return { [ANN]: ['changes.read', 'changes.approve', 'changes.read'], [BEN]: [], [TRIAGE]: ['changes.approve'], [NOBODY]: ['changes.lead'] };
    };
    // The layout names identity tables too: with a lookup they are not read.
    expect(await readPermissions(unread, withAgents, [ANN, BEN, CAM], [TRIAGE, SORTER], lookup)).toEqual({
      [ANN]: ['changes.read', 'changes.approve'],
      [BEN]: [],
      [TRIAGE]: ['changes.approve'],
    });
    expect(asked).toEqual([{ subjects: [ANN, BEN, CAM], agents: [TRIAGE, SORTER] }]);
    // Nobody asked about: nothing to look up.
    expect(await readPermissions(unread, undefined, [], [], lookup)).toEqual({});
    expect(asked).toHaveLength(1);
  });

  test('is asked each time, so a permission revoked between two reads is no longer held', async () => {
    const granted = new Map<string, string[]>([[ANN, ['changes.approve']]]);
    let calls = 0;
    const lookup = async (request: { subjects: readonly string[] }) => {
      calls++;
      return Object.fromEntries(request.subjects.filter(s => granted.has(s)).map(s => [s, granted.get(s)!]));
    };
    expect(await readPermissions(unread, undefined, [ANN], [], lookup)).toEqual({ [ANN]: ['changes.approve'] });
    granted.delete(ANN);
    expect(await readPermissions(unread, undefined, [ANN], [], lookup)).toEqual({});
    granted.set(ANN, ['changes.approve']);
    expect(await readPermissions(unread, undefined, [ANN], [], lookup)).toEqual({ [ANN]: ['changes.approve'] });
    expect(calls).toBe(3);
  });

  test('holds every subject to none when the lookup throws, rejects, or resolves to what is no object', async () => {
    const failing: (() => unknown)[] = [
      () => {
        throw new Error('gateway down');
      },
      () => Promise.reject(new Error('gateway down')),
      () => undefined,
      () => null,
      () => 'changes.approve',
      () => [ANN],
      () => 7,
    ];
    for (const lookup of failing) {
      expect(await readPermissions(unread, identity, [ANN, EVE], [TRIAGE], lookup as never)).toEqual({});
    }
  });

  test('holds a subject to none when the lookup leaves it out or names it with what is no list, and drops what is no permission', async () => {
    const lookup = () => ({
      [ANN]: 'changes.approve',
      [BEN]: { 'changes.approve': true },
      [CAM]: null,
      [DOV]: ['changes.approve', 7, null, '', ['changes.lead'], 'changes.read'],
      'no-uuid': ['changes.approve'],
    });
    expect(await readPermissions(unread, identity, [ANN, BEN, CAM, DOV, EVE], [], lookup as never)).toEqual({ [DOV]: ['changes.approve', 'changes.read'] });
    // A member every object inherits is no answer.
    expect(await readPermissions(unread, identity, ['toString', 'constructor', '__proto__'], [], (() => ({})) as never)).toEqual({});
  });

  test('with no lookup and no identity tables, every subject is held to none', async () => {
    expect(await readPermissions(unread, undefined, [ANN, EVE], [TRIAGE])).toEqual({});
    expect(await readPermissions(unread, undefined, [ANN, EVE], [TRIAGE], undefined)).toEqual({});
  });
});
