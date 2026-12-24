import { afterEach, describe, expect, test } from 'bun:test';
import { Hono } from 'hono';
import { readFileSync } from 'node:fs';
import { mountOperation } from '../hono.js';
import type { OperationSpec } from '../operation.js';
import { createTestTenantContext, withTenant } from '../tenancy.js';
import {
  IdentityService,
  hashToken,
  identityAuthenticator,
  isStoreError,
  mountScimRoutes,
  type DirectoryListing,
  type DirectorySettings,
  type IdentityStoreErrorKind,
  type SqlIdentityStore,
} from './index';
import { parseIdentityDescriptor } from './descriptor';
import { HOUR, MINUTE, at, databaseKinds, descriptorJSON, type DatabaseKind, type TestDatabase } from './fixture.testing';

/*
The issuer's directory (#1323): syncDirectory, what a disable revokes, the
guards on its teams and the SCIM routes' secret, on every database the store
tests run on. scim-parity.test.ts holds the SCIM answers.
*/

const ISSUER = 'https://auth.example.com/oauth';
const SECRET = 'scim-secret-of-at-least-32-characters';
const directoryFile = (name: string) => readFileSync(new URL(`../../../testdata/identity/directory/${name}`, import.meta.url), 'utf8');
const descriptor = directoryFile('people-db.json');

const open: TestDatabase[] = [];
afterEach(async () => {
  while (open.length > 0) await open.pop()!.close();
});

function descriptorWithout(...members: string[]): string {
  const d = JSON.parse(descriptor) as Record<string, any>;
  for (const member of members) delete d[member];
  return JSON.stringify(d);
}

async function harness(kind: DatabaseKind, options: { directory?: Partial<DirectorySettings>; linkByEmail?: boolean; descriptor?: string } = {}) {
  const db = await kind.open(directoryFile(kind.name === 'postgres' ? 'create.sql' : 'sqlite/create.sql'));
  open.push(db);
  const store: SqlIdentityStore = db.store(options.descriptor ?? descriptor);
  const clock = { now: at() };
  const service = new IdentityService({
    store,
    now: () => clock.now,
    signIn: {
      linkByEmail: options.linkByEmail === true,
      directory: { issuer: ISSUER, secret: SECRET, ...options.directory },
      // The test's credential is the subject itself.
      authenticate: async ({ authorization }) => {
        const subject = authorization?.replace(/^Bearer /u, '');
        if (!subject || subject === SECRET) return null;
        return { issuer: ISSUER, subject, emailVerified: true, permissions: [], claims: {}, client: false, transport: 'bearer' };
      },
    },
  });
  const directory = service.directory!;
  const sync = (listing: DirectoryListing) => directory.sync(async () => listing);
  const users = async () =>
    (await directory.listUsers({ offset: 0, limit: 100 })).items.map(({ subject, login, name, active }) => `${subject} ${login} ${name}${active ? '' : ' (inactive)'}`).toSorted();
  const teams = async () => {
    const { items } = await directory.listTeams({ offset: 0, limit: 100 });
    const subjects = new Map((await directory.listUsers({ offset: 0, limit: 100 })).items.map(user => [user.id, user.subject]));
    const names = new Map(items.map(team => [team.id, `[${team.name}]`]));
    return items.map(team => `${team.externalId} ${team.name}: ${team.members.map(({ id }) => subjects.get(id) ?? names.get(id)).toSorted().join(', ')}`);
  };
  return { db, store, service, directory, clock, sync, users, teams };
}

async function expectKind(promise: Promise<unknown>, kind: IdentityStoreErrorKind): Promise<void> {
  const error = await promise.then(
    () => undefined,
    (e: unknown) => e
  );
  if (!isStoreError(error, kind)) throw new Error(`want a ${kind} refusal, got ${String(error)}`);
}

const ada = { subject: 'ada', login: 'ada@example.com', name: 'Ada Lovelace' };
const bob = { subject: 'bob', login: 'bob@example.com', name: 'Bob Hope' };
const cy = { subject: 'cy', login: 'cy@example.com', name: 'Cy Young' };

for (const kind of databaseKinds) {
  describe(`syncDirectory on ${kind.name}`, () => {
    test('creates, updates and takes out, and writes nothing the second time', async () => {
      const h = await harness(kind);
      const listing: DirectoryListing = {
        users: [ada, bob, { ...cy, active: false }],
        groups: [
          // Named before the group it holds.
          { externalId: 'g-all', name: 'Everyone', groups: ['g-eng'], users: ['cy'] },
          { externalId: 'g-eng', name: 'Engineering', users: ['ada', 'bob'] },
        ],
        complete: true,
      };
      expect(await h.sync(listing)).toEqual({
        users: { created: 3, updated: 0, removed: 0, unchanged: 0 },
        teams: { created: 2, updated: 0, deleted: 0, unchanged: 0 },
        refused: [],
      });
      expect(await h.users()).toEqual(['ada ada@example.com Ada Lovelace', 'bob bob@example.com Bob Hope', 'cy cy@example.com Cy Young (inactive)']);
      expect(await h.teams()).toEqual(['g-eng Engineering: ada, bob', 'g-all Everyone: [Engineering], cy']);
      expect(await h.sync(listing)).toEqual({
        users: { created: 0, updated: 0, removed: 0, unchanged: 3 },
        teams: { created: 0, updated: 0, deleted: 0, unchanged: 2 },
        refused: [],
      });
      h.clock.now = at(MINUTE);
      expect(
        await h.sync({
          users: [{ ...ada, name: undefined, login: 'ada.king@example.com' }, cy],
          groups: [{ externalId: 'g-eng', name: 'Platform', users: ['ada'] }],
          complete: true,
        })
      ).toEqual({
        users: { created: 0, updated: 2, removed: 1, unchanged: 0 },
        teams: { created: 0, updated: 1, deleted: 1, unchanged: 0 },
        refused: [],
      });
      expect(await h.users()).toEqual(['ada ada.king@example.com ada.king@example.com', 'cy cy@example.com Cy Young']);
      expect(await h.teams()).toEqual(['g-eng Platform: ada']);
      // Disabled, not deleted.
      const left = (await h.store.listUsers()).find(user => user.login === 'bob@example.com')!;
      expect(left.disabled).toBe(true);
      await expect(h.service.externalUsers!.resolve({ issuer: ISSUER, subject: 'bob', emailVerified: false, permissions: [], claims: {}, client: false, transport: 'bearer' })).rejects.toMatchObject({ status: 403 });
      // Back in the listing, they are the same user, who may sign in.
      expect((await h.sync({ users: [ada, bob, cy], complete: true })).users).toMatchObject({ created: 1, removed: 0 });
      const back = (await h.store.listUsers()).find(user => user.login === 'bob@example.com')!;
      expect(back).toMatchObject({ id: left.id, disabled: false });
      // A listing with no groups member leaves the teams.
      expect(await h.teams()).toEqual(['g-eng Platform: ada']);
    });

    test('a read that fails, or names none of the users held, writes nothing', async () => {
      const h = await harness(kind);
      await h.sync({ users: [ada, bob], groups: [{ externalId: 'g-1', name: 'One', users: ['ada'] }], complete: true });
      const before = [await h.users(), await h.teams()];
      await expect(
        h.directory.sync(async () => {
          throw new Error('the directory is down');
        })
      ).rejects.toThrow('the directory is down');
      await expect(h.sync({ users: [], groups: [], complete: true })).rejects.toThrow('it wrote nothing');
      await expect(h.sync({ users: [cy], complete: true })).rejects.toThrow('names none of the 2');
      for (const listing of [undefined, null, {}, { users: [ada] }, { users: 'x', complete: true }, { users: [{ subject: 'x' }], complete: true }, { users: [ada], groups: [{ name: 'x' }], complete: true }]) {
        await expect(h.sync(listing as never)).rejects.toThrow("syncDirectory's function answered");
      }
      expect([await h.users(), await h.teams()]).toEqual(before);
      // No groups at all is a read that saw none, and keeps the teams.
      expect((await h.sync({ users: [ada, bob], groups: [], complete: true })).teams.deleted).toBe(0);
      expect(await h.teams()).toEqual(before[1]!);
    });

    test('a listing that is not complete takes no one out', async () => {
      const h = await harness(kind);
      await h.sync({ users: [ada, bob], groups: [{ externalId: 'g-1', name: 'One' }], complete: true });
      const result = await h.sync({ users: [cy], groups: [{ externalId: 'g-2', name: 'Two', users: ['cy', 'ada'] }], complete: false });
      expect(result).toMatchObject({ users: { created: 1, removed: 0 }, teams: { created: 1, deleted: 0 }, refused: [] });
      expect(await h.users()).toHaveLength(3);
      expect(await h.teams()).toEqual(['g-1 One: ', 'g-2 Two: ada, cy']);
    });

    test('two people trade logins, and what the tables refuse is reported and takes no one out', async () => {
      const h = await harness(kind);
      await h.store.createUser({ login: 'local@example.com', name: 'Local User', passwordHash: 'x', at: at() });
      await h.sync({ users: [ada, bob, cy], groups: [{ externalId: 'g-1', name: 'One' }, { externalId: 'g-2', name: 'Two' }], complete: true });
      const result = await h.sync({
        users: [
          { ...ada, login: 'ada.new@example.com' },
          { ...bob, login: ada.login },
          { ...cy, login: 'local@example.com' },
          { subject: 'dee', login: 'local@example.com' },
          { subject: 'eve', login: 'not an address' },
          bob,
        ],
        groups: [
          { externalId: 'g-1', name: 'Two' },
          { externalId: 'g-2', name: 'Three', users: ['dee', 'cy'], groups: ['g-9'] },
          { externalId: 'g-2', name: 'Again' },
        ],
        complete: true,
      });
      expect(result.users).toEqual({ created: 0, updated: 2, removed: 0, unchanged: 0 });
      expect(result.teams).toEqual({ created: 0, updated: 2, deleted: 0, unchanged: 0 });
      expect(result.refused.map(({ kind, id }) => `${kind} ${id}`).toSorted()).toEqual(['group g-2', 'member g-2', 'member g-2', 'user bob', 'user cy', 'user dee', 'user eve']);
      expect(await h.users()).toEqual(['ada ada.new@example.com Ada Lovelace', 'bob ada@example.com Bob Hope', 'cy cy@example.com Cy Young']);
      expect(await h.teams()).toEqual(['g-2 Three: cy', 'g-1 Two: ']);
    });

    test('a group deleted from the listing leaves its name to a new one', async () => {
      const h = await harness(kind);
      await h.sync({ users: [ada], groups: [{ externalId: 'g-1', name: 'One', users: ['ada'] }], complete: true });
      const result = await h.sync({ users: [ada], groups: [{ externalId: 'g-2', name: 'One', users: ['ada'] }], complete: true });
      expect(result).toMatchObject({ teams: { created: 1, deleted: 1 }, refused: [] });
      expect(await h.teams()).toEqual(['g-2 One: ada']);
    });
  });

  describe(`the directory's rows on ${kind.name}`, () => {
    test("a disable revokes the user's sessions and API keys, which an enable does not bring back", async () => {
      const h = await harness(kind);
      await h.sync({ users: [ada], complete: true });
      const { id } = (await h.directory.listUsers({ offset: 0, limit: 1 })).items[0]!;
      const session = async (token: string) => h.store.createSession({ userId: id, tokenHash: hashToken(token), createdAt: h.clock.now, expiresAt: at(HOUR) });
      await session('one');
      await h.directory.updateUser(id, { active: false });
      await h.directory.updateUser(id, { active: true });
      const revoked = await h.db.query('SELECT "revoked_at" AS "revoked" FROM "session"');
      expect(revoked.map(row => row.revoked !== null)).toEqual([true]);
    });

    test("a user's password hash, roles and other issuers' rows stay as they are", async () => {
      const h = await harness(kind, { linkByEmail: true });
      const made = await h.store.createUser({ login: ada.login, name: 'Ada', passwordHash: 'a-hash', at: at() });
      await h.store.linkExternalIdentity(ada.login, { issuer: 'https://other.example.com', subject: 'x' }, at());
      await h.sync({ users: [ada], complete: true });
      expect((await h.directory.listUsers({ offset: 0, limit: 9 })).items.map(user => user.id)).toEqual([made.id]);
      await h.directory.removeUser(made.id);
      await h.sync({ users: [ada], complete: true });
      expect(await h.db.query('SELECT "password_hash" AS "hash", "disabled_at" AS "at" FROM "user_credential"')).toEqual([{ hash: 'a-hash', at: null }]);
      const other = await h.db.query(`SELECT "deactivated_at" AS "d", "removed_at" AS "r" FROM "user_external_identity" WHERE "issuer" = 'https://other.example.com'`);
      expect(other).toEqual([{ d: null, r: null }]);
    });

    test('many creates of one person at once make one', async () => {
      const h = await harness(kind);
      const same = await Promise.allSettled(Array.from({ length: 5 }, () => h.directory.createUser(ada)));
      expect(same.filter(r => r.status === 'fulfilled')).toHaveLength(1);
      // Which of the two is taken first is the race's; both are the 409.
      const taken = (reason: unknown) => isStoreError(reason, 'external_identity_taken') || isStoreError(reason, 'login_taken');
      for (const r of same) if (r.status === 'rejected') expect(taken(r.reason)).toBe(true);
      const login = await Promise.allSettled(['x', 'y', 'z'].map(subject => h.directory.createUser({ subject, login: 'one@example.com' })));
      expect(login.filter(r => r.status === 'fulfilled')).toHaveLength(1);
      for (const r of login) if (r.status === 'rejected') expect(isStoreError(r.reason, 'login_taken')).toBe(true);
      expect(await h.users()).toHaveLength(2);
    });

    test('members added at once are all there', async () => {
      const h = await harness(kind);
      const ids: string[] = [];
      for (const user of [ada, bob, cy]) ids.push((await h.directory.createUser(user)).id);
      const team = await h.directory.createTeam({ externalId: null, name: 'One', members: [] });
      await Promise.all([...ids, ids[0]!].map(id => h.directory.updateTeam(team.id, { members: { add: [id] } })));
      expect((await h.directory.getTeam(team.id)).members.map(({ id }) => id).toSorted()).toEqual(ids.toSorted());
      expect(await h.db.query('SELECT "id" FROM "directory_sync"')).toEqual([]);
    });

    test("a write of a directory team that does not go through the sync is refused, and an app team is the app's", async () => {
      const h = await harness(kind);
      const user = await h.directory.createUser(ada);
      const kept = await h.directory.createTeam({ externalId: 'g-1', name: 'Kept', members: [user.id] });
      const [key] = await h.db.query(`SELECT "id" FROM "team" WHERE "name" = 'Kept'`);
      const [member] = await h.db.query('SELECT "member" FROM "team_member"');
      const own = crypto.randomUUID();
      const refused = async (sql: string, params: string[] = []) => expect(h.db.query(sql, params)).rejects.toThrow(/directory/u);
      await refused(`UPDATE "team" SET "name" = 'Mine'`);
      await refused('DELETE FROM "team"');
      await refused('DELETE FROM "team_member"');
      await refused('UPDATE "team_member" SET "directory_synced_at" = NULL');
      await refused(`INSERT INTO "team" ("id", "name", "directory_external_id") VALUES (?, 'Mine', 'g-2')`, [own]);
      await h.db.query(`INSERT INTO "team" ("id", "name") VALUES (?, 'Mine')`, [own]);
      await refused('INSERT INTO "team_member" ("team", "member") VALUES (?, ?)', [String(key!.id), own]);
      // The app may put a directory team in its own.
      await h.db.query('INSERT INTO "team_member" ("team", "member") VALUES (?, ?)', [own, String(key!.id)]);
      await h.db.query('INSERT INTO "team_member" ("team", "member") VALUES (?, ?)', [own, String(member!.member)]);
      expect((await h.directory.listTeams({ offset: 0, limit: 9 })).items.map(team => team.id)).toEqual([kept.id]);
      await h.directory.removeUser(user.id);
      expect((await h.directory.getTeam(kept.id)).members).toEqual([]);
      // Their membership of the app's team is the app's.
      expect(await h.db.query('SELECT "member" FROM "team_member" WHERE "team" = ?', [own])).toHaveLength(2);
      await h.directory.deleteTeam(kept.id);
      expect(await h.db.query('SELECT "member" FROM "team_member"')).toHaveLength(1);
    });

    test('an app team that has the name keeps it', async () => {
      const h = await harness(kind);
      await h.db.query(`INSERT INTO "team" ("id", "name") VALUES (?, 'Mine')`, [crypto.randomUUID()]);
      await expectKind(h.directory.createTeam({ externalId: 'g-1', name: 'Mine', members: [] }), 'team_taken');
      const result = await h.sync({ users: [ada], groups: [{ externalId: 'g-1', name: 'Mine' }], complete: true });
      expect(result.refused).toEqual([{ kind: 'group', id: 'g-1', reason: 'a team has the name' }]);
      expect(await h.teams()).toEqual([]);
    });
  });
}

const sqlite = databaseKinds.find(kind => kind.name === 'bun:sqlite')!;

describe('the SCIM routes', () => {
  const ME: OperationSpec = {
    name: 'me',
    namespace: 'people',
    method: 'GET',
    path: '/me',
    pathParams: [],
    queryParams: [],
    bodyParams: [],
    auth: { public: false, required: true, permissions: [] },
    manual: false,
  };
  const appOf = (service: IdentityService) => {
    const app = new Hono();
    mountScimRoutes(app, service);
    mountOperation(app, ME, async ctx => ({ subject: ctx.principal!.subject }), { authenticate: identityAuthenticator(service) });
    return async (path: string, token: string, init: RequestInit = {}) => app.request(`https://api.example.com${path}`, { ...init, headers: { authorization: `Bearer ${token}` } });
  };

  test("the secret opens no other route, and a user's token opens none of these", async () => {
    const h = await harness(sqlite);
    const get = appOf(h.service);
    await h.directory.createUser(ada);
    expect((await get('/me', 'ada')).status).toBe(200);
    expect((await get('/me', SECRET)).status).toBe(401);
    expect((await get('/scim/v2/Users', SECRET)).status).toBe(200);
    expect((await get('/scim/v2/Users', 'ada')).status).toBe(401);
    expect((await get(`/scim/v2/Users?access_token=${SECRET}`, 'ada')).status).toBe(401);
  });

  test('are absent without a secret, and a short one is refused', async () => {
    const h = await harness(sqlite, { directory: { secret: undefined } });
    const get = appOf(h.service);
    expect((await get('/scim/v2/Users', SECRET)).status).toBe(404);
    expect((await get('/scim/v2/Users', 'undefined')).status).toBe(404);
    expect(h.directory.verifySecret('')).toBe(false);
    await expect(harness(sqlite, { directory: { secret: 'x'.repeat(31) } })).rejects.toThrow('fewer than 32 characters');
  });

  test('a body over the cap is a SCIM error, and is not read without the secret', async () => {
    const h = await harness(sqlite);
    const get = appOf(h.service);
    const body = JSON.stringify({ displayName: 'x'.repeat(5 * 1024 * 1024) });
    const refused = await get('/scim/v2/Groups', SECRET, { method: 'POST', body });
    expect(refused.status).toBe(413);
    expect(await refused.json()).toMatchObject({ schemas: ['urn:ietf:params:scim:api:messages:2.0:Error'], status: '413' });
    expect((await get('/scim/v2/Groups', 'ada', { method: 'POST', body })).status).toBe(401);
  });

  test("a user whose login's channel identity is a tenant's row is refused in no tenant, and created in one", async () => {
    const d = JSON.parse(descriptor) as Record<string, any>;
    d.channelIdentity = {
      table: 'channel_identity',
      columns: { id: 'id', kind: 'kind', address: 'address', principalKind: 'principal_kind', principal: 'principal', trust: 'trust', verifiedAt: 'verified_at', createdAt: 'created_at', revokedAt: 'revoked_at', tenant: 'tenant_id' },
    };
    const h = await harness(sqlite, { descriptor: JSON.stringify(d) });
    await h.db.query(`CREATE TABLE channel_identity (id TEXT DEFAULT (lower(hex(randomblob(16)))) NOT NULL PRIMARY KEY, tenant_id TEXT NOT NULL, kind TEXT NOT NULL, address TEXT NOT NULL,
      principal_kind TEXT NOT NULL, principal TEXT NOT NULL, trust TEXT NOT NULL, verified_at TEXT, created_at TEXT NOT NULL, revoked_at TEXT)`);
    const get = appOf(h.service);
    const create = () => get('/scim/v2/Users', SECRET, { method: 'POST', body: JSON.stringify({ userName: ada.login, externalId: 'ada' }) });
    const refused = await create();
    expect(refused.status).toBe(403);
    expect(await refused.json()).toMatchObject({ detail: 'Tenant context required', status: '403' });
    expect(await h.users()).toEqual([]);
    expect((await withTenant(createTestTenantContext('tenant-1'), create)).status).toBe(201);
    expect(await h.db.query('SELECT tenant_id, address FROM channel_identity')).toEqual([{ tenant_id: 'tenant-1', address: ada.login }]);
  });

  test('a schema without teams has no Groups', async () => {
    const h = await harness(sqlite, { descriptor: descriptorWithout('directory') });
    const get = appOf(h.service);
    expect((await get('/scim/v2/Groups', SECRET)).status).toBe(404);
    expect(((await (await get('/scim/v2/ResourceTypes', SECRET)).json()) as { totalResults: number }).totalResults).toBe(1);
    expect((await get('/scim/v2/Users', SECRET, { method: 'POST', body: JSON.stringify({ userName: ada.login, externalId: 'ada' }) })).status).toBe(201);
    await expectKind(h.store.directory()!.getTeam('x'), 'no_directory_teams');
    expect((await h.sync({ users: [ada], groups: [{ externalId: 'g', name: 'G' }], complete: true })).teams.created).toBe(0);
  });
});

describe('the descriptor', () => {
  test("without the directory's columns has no directory store, and a service that needs one says so", async () => {
    const db = await sqlite.open();
    open.push(db);
    const store = db.store();
    expect(store.directory()).toBeUndefined();
    expect(parseIdentityDescriptor(descriptorJSON).directory).toBeUndefined();
    const d = JSON.parse(descriptor) as Record<string, any>;
    delete d.externalIdentity.columns.removedAt;
    expect(() => parseIdentityDescriptor(JSON.stringify(d))).toThrow('removedAt');
    delete d.externalIdentity.columns.deactivatedAt;
    delete d.directory;
    const old = db.store(JSON.stringify(d));
    expect(() => new IdentityService({ store: old, signIn: { linkByEmail: false, directory: { issuer: ISSUER }, authenticate: async () => null } })).toThrow('directory');
  });
});
