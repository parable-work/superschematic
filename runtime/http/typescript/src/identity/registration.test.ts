import { afterEach, describe, expect, test } from 'bun:test';
import { Hono } from 'hono';
import { HttpProblem } from '../problem';
import { createTestTenantContext, NoTenantError, withSystemBypass, withTenant } from '../tenancy';
import {
  IdentityService,
  hashPassword,
  mountIdentityRoutes,
  hashToken,
  newApiKey,
  postgresIdentityStore,
  type PgPool,
  type EmailVerifier,
  type IdentityServiceOptions,
  type RegistrationOptions,
  type SqlIdentityStore,
} from './index';
import { at, databaseKinds, descriptorWith, postgresDDL, sqliteDDL, type TestDatabase } from './fixture.testing';

/*
The registration modes of D81 end to end through Hono's app.request, on each
database the store tests run on, as the Go runtime's registration_test.go
holds them: approval-gated registration (202 and no session, a pending
login refused with its own code, the administrator's pending list and
approveUser), default roles, and the first administrator, two of whom at
once make one. And the login's email identity (#815): register writes it
unverified, a sign-in writes it for a user who has none, and the email
confirmation routes send and check its code through the notifier's
verification functions.
*/

const TEST_CONFIG = { password: { argon2: { memoryKiB: 64, iterations: 1, parallelism: 1 } }, trustedOrigins: ['https://app.example.com'] };
const ADMIN_PASSWORD = 'admin password';
const USER_PASSWORD = 'user password';
const NEW_PASSWORD = 'new user password';

const APPROVAL: RegistrationOptions = { approval: true, defaultRoles: ['member'] };
const FIRST_USER: RegistrationOptions = { approval: true, defaultRoles: ['member'], firstUser: { role: 'admin', permissions: ['identity', 'orders'] } };

interface Reply {
  status: number;
  body: Record<string, any>;
  cookies: string[];
}

interface Harness {
  store: SqlIdentityStore;
  adminId: string;
  memberId: string;
  do(method: string, path: string, body?: unknown, ...headers: string[]): Promise<Reply>;
  login(login: string, password: string): Promise<string>;
}

const open: TestDatabase[] = [];
afterEach(async () => {
  while (open.length > 0) await open.pop()!.close();
});

/** A service with registration over db, and, when seed is true, an admin holding admin (identity, orders) and a member holding none. */
async function harness(db: TestDatabase, registration: RegistrationOptions, seed = true): Promise<Harness> {
  const store = db.store();
  const now = at();
  const service = new IdentityService({ store, config: TEST_CONFIG, now: () => now, registration });
  const app = new Hono();
  mountIdentityRoutes(app, service, { sessions: { register: true }, administration: {} });
  let adminId = '';
  let memberId = '';
  if (seed) {
    const params = service.config.password.argon2;
    const admin = await store.createUser({ login: 'admin@example.com', name: 'Admin', passwordHash: await hashPassword(ADMIN_PASSWORD, params), at: now });
    const member = await store.createUser({ login: 'member@example.com', name: 'Member', passwordHash: await hashPassword(USER_PASSWORD, params), at: now });
    const role = await store.createRole('admin', ['identity', 'orders']);
    await store.grantRole(admin.id, role.id, now);
    adminId = admin.id;
    memberId = member.id;
  }
  const h: Harness = {
    store,
    adminId,
    memberId,
    async do(method, path, body, ...headers) {
      const init: RequestInit = { method, headers: [] as [string, string][] };
      for (let i = 0; i < headers.length; i += 2) (init.headers as [string, string][]).push([headers[i]!, headers[i + 1]!]);
      if (body !== undefined) {
        init.body = JSON.stringify(body);
        (init.headers as [string, string][]).push(['content-type', 'application/json']);
      }
      const response = await app.request(`http://api.example.com${path}`, init);
      const text = await response.text();
      return { status: response.status, body: text === '' ? {} : JSON.parse(text), cookies: response.headers.getSetCookie() };
    },
    async login(login, password) {
      const r = await h.do('POST', '/auth/login', { login, password });
      expect(r.status).toBe(200);
      return r.body.data.token as string;
    },
  };
  return h;
}

function expectReply(r: Reply, status: number, code?: string): void {
  expect({ status: r.status, code: r.body.code }).toEqual({ status, code: code ?? r.body.code });
}

const bearer = (token: string) => ['Authorization', `Bearer ${token}`];
const names = (roles: { name: string }[]) => roles.map(role => role.name);

for (const kind of databaseKinds) {
  describe(`registration on ${kind.name}`, () => {
    const newHarness = async (registration: RegistrationOptions, seed = true) => {
      const db = await kind.open();
      open.push(db);
      return harness(db, registration, seed);
    };

    test('under approval register answers 202 with no session, login is refused as pending, and approval lets the user in with the default roles', async () => {
      const h = await newHarness(APPROVAL);
      for (const session of ['cookie', 'bearer']) {
        const login = `${session}@example.com`;
        const r = await h.do('POST', '/auth/register', { login, name: 'New', password: NEW_PASSWORD, session }, 'Sec-Fetch-Site', 'same-origin');
        expectReply(r, 202);
        expect(r.cookies).toEqual([]);
        expect(r.body.data).toEqual({ pending: true, user: { id: r.body.data.user.id, login, name: 'New' } });
      }

      expectReply(await h.do('POST', '/auth/login', { login: 'bearer@example.com', password: NEW_PASSWORD }), 403, 'pending_approval');
      expectReply(await h.do('POST', '/auth/login', { login: 'bearer@example.com', password: 'wrong password' }), 401, 'invalid_credentials');

      const admin = bearer(await h.login('admin@example.com', ADMIN_PASSWORD));
      const pending = await h.do('GET', '/auth/admin/users?pending=true', undefined, ...admin);
      expectReply(pending, 200);
      expect(pending.body.data.map((u: { login: string }) => u.login)).toEqual(['bearer@example.com', 'cookie@example.com']);
      for (const user of pending.body.data) {
        expect({ pending: user.pending, disabled: user.disabled, roles: names(user.roles) }).toEqual({ pending: true, disabled: false, roles: ['member'] });
      }
      expect((await h.do('GET', '/auth/admin/users?pending=false', undefined, ...admin)).body.data).toHaveLength(2);
      expect((await h.do('GET', '/auth/admin/users', undefined, ...admin)).body.data).toHaveLength(4);
      expectReply(await h.do('GET', '/auth/admin/users?pending=yes', undefined, ...admin), 400, 'bad_request');

      const id = pending.body.data[0].id as string;
      const member = bearer(await h.login('member@example.com', USER_PASSWORD));
      expectReply(await h.do('POST', `/auth/admin/users/${id}/approve`, undefined, ...member), 403, 'forbidden');
      expectReply(await h.do('POST', `/auth/admin/users/${id}/approve`), 401, 'unauthorized');
      const approved = await h.do('POST', `/auth/admin/users/${id}/approve`, undefined, ...admin);
      expectReply(approved, 200);
      expect(approved.body.data.pending).toBe(false);
      expectReply(await h.do('POST', `/auth/admin/users/${id}/approve`, undefined, ...admin), 409, 'not_pending');
      expectReply(await h.do('POST', `/auth/admin/users/${h.adminId}/approve`, undefined, ...admin), 409, 'not_pending');
      expectReply(await h.do('POST', '/auth/admin/users/1aB2cD3eF4gH5iJ6kL7mN8/approve', undefined, ...admin), 404, 'not_found');

      const me = await h.do('GET', '/auth/me', undefined, ...bearer(await h.login('bearer@example.com', NEW_PASSWORD)));
      expect(names(me.body.data.roles)).toEqual(['member']);
      expectReply(await h.do('POST', '/auth/login', { login: 'cookie@example.com', password: NEW_PASSWORD }), 403, 'pending_approval');
    });

    test("approval needs the caller to cover the roles register granted the user", async () => {
      const h = await newHarness(APPROVAL);
      await h.store.createRole('member', ['orders.read']);
      const clerk = await h.store.createRole('clerk', ['identity.users']);
      await h.store.grantRole(h.memberId, clerk.id, at());
      expectReply(await h.do('POST', '/auth/register', { login: 'new@example.com', password: NEW_PASSWORD }), 202);
      const admin = bearer(await h.login('admin@example.com', ADMIN_PASSWORD));
      const id = (await h.do('GET', '/auth/admin/users?pending=true', undefined, ...admin)).body.data[0].id as string;
      const r = await h.do('POST', `/auth/admin/users/${id}/approve`, undefined, ...bearer(await h.login('member@example.com', USER_PASSWORD)));
      expectReply(r, 403, 'forbidden');
      expect(r.body.details.permissions).toEqual(['orders.read']);
    });

    test('open registration signs the user in with the default roles, creating one no role has the name of', async () => {
      const h = await newHarness({ defaultRoles: ['member', 'reader'] });
      await h.store.createRole('reader', ['orders.read']);
      const r = await h.do('POST', '/auth/register', { login: 'new@example.com', password: NEW_PASSWORD });
      expectReply(r, 200);
      expect(r.body.data.pending).toBeUndefined();
      const me = await h.do('GET', '/auth/me', undefined, ...bearer(r.body.data.token));
      expect(names(me.body.data.roles)).toEqual(['member', 'reader']);
      expect(me.body.data.permissions).toEqual(['orders.read']);
    });

    test('the first registrant of a database with no grant is the administrator, signed in; the next waits for them', async () => {
      const h = await newHarness(FIRST_USER, false);
      const first = await h.do('POST', '/auth/register', { login: 'ada@example.com', password: "ada's password" });
      expectReply(first, 200);
      expect(first.body.data.pending).toBe(false);
      expect(first.body.data.expiresAt).toBeString();
      const token = first.body.data.token as string;
      const me = await h.do('GET', '/auth/me', undefined, ...bearer(token));
      expect(names(me.body.data.roles)).toEqual(['admin', 'member']);
      expect(me.body.data.permissions).toEqual(['identity', 'orders']);

      expectReply(await h.do('POST', '/auth/register', { login: 'bob@example.com', password: "bob's password" }), 202);
      expectReply(await h.do('POST', '/auth/login', { login: 'bob@example.com', password: "bob's password" }), 403, 'pending_approval');
      const bob = (await h.do('GET', '/auth/admin/users?pending=true', undefined, ...bearer(token))).body.data;
      expect(bob).toHaveLength(1);
      expectReply(await h.do('POST', `/auth/admin/users/${bob[0].id}/approve`, undefined, ...bearer(token)), 200);
      await h.login('bob@example.com', "bob's password");
    });

    test('a database with a grant has its administrator, so no registrant becomes one', async () => {
      const h = await newHarness(FIRST_USER);
      expectReply(await h.do('POST', '/auth/register', { login: 'eve@example.com', password: "eve's password" }), 202);
    });

    test('registrations that race on an empty database make one administrator', async () => {
      const h = await newHarness(FIRST_USER, false);
      const replies = await Promise.all(
        Array.from({ length: 8 }, (_, i) => h.do('POST', '/auth/register', { login: `racer${i}@example.com`, password: "racer's password" }))
      );
      expect(replies.filter(r => r.status === 200)).toHaveLength(1);
      expect(replies.filter(r => r.status === 202)).toHaveLength(7);
      const users = await h.store.listUsers();
      expect(users.filter(u => u.roles.some(role => role.name === 'admin'))).toHaveLength(1);
    });
  });
}

test('a registration a store cannot write is refused when the service is built', () => {
  const store = {} as SqlIdentityStore;
  expect(() => new IdentityService({ store, registration: { firstUser: { role: 'admin', permissions: [] } } })).toThrow(/needs a role and at least one permission/u);
  expect(() => new IdentityService({ store, registration: { firstUser: { role: 'admin', permissions: ['a..b'] } } })).toThrow(/is not dotted segments/u);
  expect(() => new IdentityService({ store, registration: { defaultRoles: [''] } })).toThrow(/a default role has no name/u);
});

/*
The login's email identity (#815), over a database that declares the
@channelIdentities table, as the sql generator writes it, and a descriptor
that names it, as identitydesc writes one for an email login and a UUID key.
*/

const CHANNEL_IDENTITY_DDL = {
  sqlite: `
CREATE TABLE "channel_identity" (
  "id" TEXT DEFAULT (lower(hex(randomblob(4)) || '-' || hex(randomblob(2)) || '-4' || substr(hex(randomblob(2)), 2) || '-' || substr('89ab', 1 + (random() & 3), 1) || substr(hex(randomblob(2)), 2) || '-' || hex(randomblob(6)))) NOT NULL PRIMARY KEY,
  "kind" TEXT NOT NULL,
  "address" TEXT NOT NULL,
  "principal_kind" TEXT DEFAULT 'user' NOT NULL,
  "principal_table" TEXT,
  "principal" TEXT NOT NULL,
  "trust" TEXT DEFAULT 'unverified' NOT NULL,
  "verified_at" TEXT,
  "code_hash" TEXT,
  "code_purpose" TEXT,
  "code_expires_at" TEXT,
  "code_attempts" INTEGER DEFAULT 0 NOT NULL,
  "created_at" TEXT DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')) NOT NULL,
  "revoked_at" TEXT,
  "opted_out_at" TEXT,
  "login_owned" INTEGER DEFAULT 0 NOT NULL
);`,
  postgres: `
CREATE TABLE channel_identity (
  id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
  kind TEXT NOT NULL,
  address TEXT NOT NULL,
  principal_kind TEXT DEFAULT 'user' NOT NULL,
  principal_table TEXT,
  principal UUID NOT NULL,
  trust TEXT DEFAULT 'unverified' NOT NULL,
  verified_at TIMESTAMPTZ,
  code_hash TEXT,
  code_purpose TEXT,
  code_expires_at TIMESTAMPTZ,
  code_attempts BIGINT DEFAULT 0 NOT NULL,
  created_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL,
  revoked_at TIMESTAMPTZ,
  opted_out_at TIMESTAMPTZ,
  login_owned BOOLEAN DEFAULT false NOT NULL
);`,
};

const withChannelIdentity = descriptorWith(d => {
  d.channelIdentity = {
    table: 'channel_identity',
    columns: {
      id: 'id',
      kind: 'kind',
      address: 'address',
      principalKind: 'principal_kind',
      principal: 'principal',
      trust: 'trust',
      verifiedAt: 'verified_at',
      createdAt: 'created_at',
      revokedAt: 'revoked_at',
      loginOwned: 'login_owned',
    },
  };
});

const withLegacyChannelIdentity = descriptorWith(d => {
  d.channelIdentity = {
    table: 'channel_identity',
    columns: {
      id: 'id',
      kind: 'kind',
      address: 'address',
      principalKind: 'principal_kind',
      principal: 'principal',
      trust: 'trust',
      verifiedAt: 'verified_at',
      createdAt: 'created_at',
      revokedAt: 'revoked_at',
    },
  };
});

/** A verifier that stands in for the notifier: it records each code it sends, and verifies the row when given the last one. */
function fakeVerifier(db: TestDatabase) {
  const sent: string[] = [];
  const verifier: EmailVerifier = {
    async startVerification(identity) {
      sent.push(identity);
    },
    async confirmIdentity(identity, code) {
      if (code !== '123456' || sent.at(-1) !== identity) return false;
      const rows = await db.query('SELECT id FROM channel_identity');
      const row = rows.find(r => String(r.id).replaceAll('-', '') !== '' && identityMatches(String(r.id), identity));
      if (!row) return false;
      await db.query(`UPDATE channel_identity SET trust = 'verified' WHERE id = ?`, [String(row.id)]);
      return true;
    },
  };
  return { sent, verifier };
}

/** Whether a row's id, hyphenated in the database, is the identity's wire id (its base62 form, or the same text). */
function identityMatches(dbId: string, wireId: string): boolean {
  if (dbId === wireId) return true;
  const hex = BigInt(`0x${dbId.replaceAll('-', '')}`);
  const alphabet = '0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz';
  let n = 0n;
  for (const ch of wireId) n = n * 62n + BigInt(alphabet.indexOf(ch));
  return n === hex;
}

interface IdentityRow {
  kind: string;
  address: string;
  principal_kind: string;
  principal: string;
  trust: string;
  verified_at: unknown;
  revoked_at: unknown;
  login_owned: unknown;
}

function isBoolTrue(value: unknown): boolean {
  return value === true || value === 1 || value === '1' || value === 'true';
}

async function identityRows(db: TestDatabase): Promise<IdentityRow[]> {
  return (await db.query(
    'SELECT kind, address, principal_kind, CAST(principal AS TEXT) AS principal, trust, verified_at, revoked_at, login_owned FROM channel_identity ORDER BY address, created_at'
  )) as unknown as IdentityRow[];
}

async function expectProblem(promise: Promise<unknown>, status: number, code: string): Promise<HttpProblem> {
  try {
    await promise;
  } catch (error) {
    expect(error).toBeInstanceOf(HttpProblem);
    const problem = error as HttpProblem;
    expect({ status: problem.status, code: problem.code }).toEqual({ status, code });
    return problem;
  }
  throw new Error(`expected HttpProblem ${status} ${code}`);
}

for (const kind of databaseKinds) {
  describe(`login email identities on ${kind.name} (#815)`, () => {
    const openWith = async () => {
      const db = await kind.open(kind.name === 'postgres' ? postgresDDL + CHANNEL_IDENTITY_DDL.postgres : sqliteDDL + CHANNEL_IDENTITY_DDL.sqlite);
      open.push(db);
      return db;
    };
    const serve = (db: TestDatabase, store: SqlIdentityStore, options: Partial<IdentityServiceOptions>) => {
      const now = at();
      const service = new IdentityService({ store, config: TEST_CONFIG, now: () => now, apiKeys: true, ...options });
      const app = new Hono();
      mountIdentityRoutes(app, service, { sessions: { register: true } });
      const call = async (method: string, path: string, body?: unknown, token?: string): Promise<Reply> => {
        const headers: [string, string][] = [];
        if (token) headers.push(['Authorization', `Bearer ${token}`]);
        if (body !== undefined) headers.push(['content-type', 'application/json']);
        const response = await app.request(`http://api.example.com${path}`, { method, headers, ...(body !== undefined ? { body: JSON.stringify(body) } : {}) });
        const text = await response.text();
        // A route the app does not serve answers Hono's plain text 404.
        const json = response.headers.get('content-type')?.includes('json') ?? false;
        return { status: response.status, body: text === '' || !json ? {} : JSON.parse(text), cookies: response.headers.getSetCookie() };
      };
      return { service, call };
    };

    test('register writes the login as an unverified email identity, and a taken login writes none', async () => {
      const db = await openWith();
      const { call } = serve(db, db.store(withChannelIdentity), {});
      const r = await call('POST', '/auth/register', { login: 'Ada@Example.com', password: NEW_PASSWORD });
      expectReply(r, 200);
      expectReply(await call('POST', '/auth/register', { login: 'ada@example.com', password: NEW_PASSWORD }), 409, 'conflict');
      const rows = await identityRows(db);
      expect(rows.map(row => [row.kind, row.address, row.principal_kind, row.trust, row.verified_at ?? null, row.revoked_at ?? null])).toEqual([
        ['email', 'ada@example.com', 'user', 'unverified', null, null],
      ]);
      expect(identityMatches(rows[0]!.principal, r.body.data.user.id)).toBe(true);
    });

    test('trusted writes the identity entered, for a user an administrator creates as for one who registers', async () => {
      const db = await openWith();
      const store = db.store(withChannelIdentity);
      const { service, call } = serve(db, store, { emailConfirmation: 'trusted' });
      expectReply(await call('POST', '/auth/register', { login: 'bob@example.com', password: NEW_PASSWORD }), 200);
      const admin = await store.createRole('admin', ['identity']);
      const params = service.config.password.argon2;
      const root = await store.createUser({ login: 'root@example.com', name: '', passwordHash: await hashPassword(ADMIN_PASSWORD, params), at: at(), identityTrust: 'entered' });
      await store.grantRole(root.id, admin.id, at());
      const p = await service.authenticateToken((await service.login({ login: 'root@example.com', password: ADMIN_PASSWORD })).token, 'bearer');
      await service.createUser(p, { login: 'cy@example.com', password: NEW_PASSWORD });
      const rows = await identityRows(db);
      expect(rows.map(row => [row.address, row.trust, row.verified_at !== null && row.verified_at !== undefined])).toEqual([
        ['bob@example.com', 'entered', true],
        ['cy@example.com', 'entered', true],
        ['root@example.com', 'entered', true],
      ]);
    });

    test('a sign-in writes the identity of a user created before the table was, once', async () => {
      const db = await openWith();
      const before = db.store();
      const params = { memoryKiB: 64, iterations: 1, parallelism: 1 };
      await before.createUser({ login: 'dee@example.com', name: '', passwordHash: await hashPassword(USER_PASSWORD, params), at: at() });
      expect(await identityRows(db)).toEqual([]);
      const { call } = serve(db, db.store(withChannelIdentity), {});
      for (let i = 0; i < 2; i++) expectReply(await call('POST', '/auth/login', { login: 'dee@example.com', password: USER_PASSWORD }), 200);
      expect((await identityRows(db)).map(row => [row.address, row.trust])).toEqual([['dee@example.com', 'unverified']]);
    });

    test('issueSession writes it as a sign-in does, with or without passwords', async () => {
      const db = await openWith();
      const user = await db.store().createUser({ login: 'dee@example.com', name: '', passwordHash: '', at: at() });
      for (const passwords of [false, true]) {
        const { service } = serve(db, db.store(withChannelIdentity), { passwords });
        await service.issueSession(user.id);
        expect((await identityRows(db)).map(row => [row.address, row.trust])).toEqual([['dee@example.com', 'unverified']]);
      }
    });

    test('the confirmation routes send a code to the login address and confirm it, and are the caller own', async () => {
      const db = await openWith();
      const { sent, verifier } = fakeVerifier(db);
      const { call } = serve(db, db.store(withChannelIdentity), { emailConfirmation: true, verifier });
      const token = (await call('POST', '/auth/register', { login: 'eve@example.com', password: NEW_PASSWORD })).body.data.token as string;
      expectReply(await call('POST', '/auth/email/code'), 401, 'unauthorized');
      expectReply(await call('POST', '/auth/email/code', undefined, token), 200);
      expect(sent).toHaveLength(1);
      const wrong = await call('POST', '/auth/email/confirm', { code: '000000' }, token);
      expectReply(wrong, 400, 'bad_request');
      expect(wrong.body.errors.code[0].validator).toBe('invalid');
      const empty = await call('POST', '/auth/email/confirm', { code: '' }, token);
      expectReply(empty, 400, 'bad_request');
      expect(empty.body.errors.code[0].validator).toBe('required');
      expect((await identityRows(db))[0]!.trust).toBe('unverified');
      const confirmed = await call('POST', '/auth/email/confirm', { code: '123456' }, token);
      expectReply(confirmed, 200);
      expect(confirmed.body.data).toBe(true);
      expect((await identityRows(db))[0]!.trust).toBe('verified');
      // A verified address is sent nothing more, and confirming it again is true.
      expectReply(await call('POST', '/auth/email/code', undefined, token), 200);
      expect(sent).toHaveLength(1);
      expectReply(await call('POST', '/auth/email/confirm', { code: 'anything' }, token), 200);
      // An API key does not act on its own account.
      const key = (await call('POST', '/auth/keys', { name: 'script' }, token)).body.data.token as string;
      expectReply(await call('POST', '/auth/email/code', undefined, key), 403, 'forbidden');
      expectReply(await call('POST', '/auth/email/confirm', { code: '123456' }, key), 403, 'forbidden');
    });

    test('without emailConfirmation the routes are not served, and a descriptor without the table writes no identity', async () => {
      const db = await openWith();
      const { call } = serve(db, db.store(withChannelIdentity), {});
      const token = (await call('POST', '/auth/register', { login: 'fay@example.com', password: NEW_PASSWORD })).body.data.token as string;
      expect((await call('POST', '/auth/email/code', undefined, token)).status).toBe(404);
      const plain = serve(db, db.store(), { emailConfirmation: true, verifier: fakeVerifier(db).verifier });
      const other = (await plain.call('POST', '/auth/register', { login: 'gus@example.com', password: NEW_PASSWORD })).body.data.token as string;
      expect((await identityRows(db)).map(row => row.address)).toEqual(['fay@example.com']);
      expectReply(await plain.call('POST', '/auth/email/code', undefined, other), 404, 'not_found');
    });

    test('changeLogin updates login, revokes old login-owned identity, inserts new unverified/entered row, and leaves app-added rows untouched', async () => {
      const db = await openWith();
      const { verifier } = fakeVerifier(db);
      const { service, call } = serve(db, db.store(withChannelIdentity), { emailConfirmation: true, verifier });
      const reg = await call('POST', '/auth/register', { login: 'ada@example.com', password: NEW_PASSWORD });
      expectReply(reg, 200);
      const adaId = reg.body.data.user.id as string;
      const token = reg.body.data.token as string;
      expectReply(await call('POST', '/auth/email/code', undefined, token), 200);
      expectReply(await call('POST', '/auth/email/confirm', { code: '123456' }, token), 200);

      const initialRows = await identityRows(db);
      expect(initialRows).toHaveLength(1);
      expect(isBoolTrue(initialRows[0]!.login_owned)).toBe(true);
      const principalDb = initialRows[0]!.principal;

      // Insert a separate app-added (login_owned = false) verified email row.
      await db.query(
        `INSERT INTO channel_identity (kind, address, principal_kind, principal, trust, verified_at) VALUES (?, ?, ?, ?, ?, ?)`,
        ['email', 'alt@example.com', 'user', principalDb, 'verified', at().toISOString()]
      );

      const updated = await service.changeLogin(adaId, '  Ada2@Example.COM  ');
      expect(updated.login).toBe('ada2@example.com');
      expect((await service.store.getUser(adaId)).login).toBe('ada2@example.com');

      const rows = await identityRows(db);
      expect(rows.map(r => [r.address, r.trust, r.revoked_at !== null && r.revoked_at !== undefined, isBoolTrue(r.login_owned)])).toEqual([
        ['ada2@example.com', 'unverified', false, true],
        ['ada@example.com', 'verified', true, true],
        ['alt@example.com', 'verified', false, false],
      ]);

      // Under trusted mode, changeLogin inserts an entered row with verified_at set.
      const trusted = serve(db, db.store(withChannelIdentity), { emailConfirmation: 'trusted' });
      const updatedTrusted = await trusted.service.changeLogin(adaId, 'ada3@example.com');
      expect(updatedTrusted.login).toBe('ada3@example.com');
      const trustedRows = await identityRows(db);
      expect(
        trustedRows.map(r => [
          r.address,
          r.trust,
          r.verified_at !== null && r.verified_at !== undefined,
          r.revoked_at !== null && r.revoked_at !== undefined,
          isBoolTrue(r.login_owned),
        ])
      ).toEqual([
        ['ada2@example.com', 'unverified', false, true, true],
        ['ada3@example.com', 'entered', true, false, true],
        ['ada@example.com', 'verified', false, true, true],
        ['alt@example.com', 'verified', true, false, false],
      ]);
    });

    test('direct DB edit of users.email followed by login() revokes stale login-owned row, inserts new unverified row, and preserves app-added rows', async () => {
      const db = await openWith();
      const { verifier } = fakeVerifier(db);
      const { call } = serve(db, db.store(withChannelIdentity), { emailConfirmation: true, verifier });
      const reg = await call('POST', '/auth/register', { login: 'ada@example.com', password: NEW_PASSWORD });
      const token = reg.body.data.token as string;
      expectReply(await call('POST', '/auth/email/code', undefined, token), 200);
      expectReply(await call('POST', '/auth/email/confirm', { code: '123456' }, token), 200);

      const principalDb = (await identityRows(db))[0]!.principal;
      await db.query(
        `INSERT INTO channel_identity (kind, address, principal_kind, principal, trust, verified_at) VALUES (?, ?, ?, ?, ?, ?)`,
        ['email', 'alt@example.com', 'user', principalDb, 'verified', at().toISOString()]
      );

      // Direct DB edit bypassing changeLogin.
      await db.query(`UPDATE "user" SET "email" = ? WHERE "email" = ?`, ['direct@example.com', 'ada@example.com']);
      expectReply(await call('POST', '/auth/login', { login: 'direct@example.com', password: NEW_PASSWORD }), 200);

      const rows = await identityRows(db);
      expect(rows.map(r => [r.address, r.trust, r.revoked_at !== null && r.revoked_at !== undefined, isBoolTrue(r.login_owned)])).toEqual([
        ['ada@example.com', 'verified', true, true],
        ['alt@example.com', 'verified', false, false],
        ['direct@example.com', 'unverified', false, true],
      ]);
    });

    test('changeLogin to same login is a no-op, conflict rolls back, and unknown user or invalid login fail cleanly', async () => {
      const db = await openWith();
      const { verifier } = fakeVerifier(db);
      const { service, call } = serve(db, db.store(withChannelIdentity), { emailConfirmation: true, verifier });
      const ada = await call('POST', '/auth/register', { login: 'ada@example.com', password: NEW_PASSWORD });
      const adaId = ada.body.data.user.id as string;
      const adaToken = ada.body.data.token as string;
      expectReply(await call('POST', '/auth/email/code', undefined, adaToken), 200);
      expectReply(await call('POST', '/auth/email/confirm', { code: '123456' }, adaToken), 200);

      await call('POST', '/auth/register', { login: 'bob@example.com', password: NEW_PASSWORD });

      // Same login (different casing/whitespace): idempotent no-op, verified trust stays intact.
      const same = await service.changeLogin(adaId, '  ADA@example.com  ');
      expect(same.login).toBe('ada@example.com');
      const afterSame = (await identityRows(db)).filter(r => r.address === 'ada@example.com');
      expect(afterSame).toHaveLength(1);
      expect(afterSame[0]!.trust).toBe('verified');
      expect(afterSame[0]!.revoked_at ?? null).toBeNull();

      // Conflict with another user's login: fails with 409 conflict and rolls back everything.
      await expectProblem(service.changeLogin(adaId, 'BOB@example.com'), 409, 'conflict');
      expect((await service.store.getUser(adaId)).login).toBe('ada@example.com');
      const afterConflict = (await identityRows(db)).filter(r => r.address === 'ada@example.com');
      expect(afterConflict).toHaveLength(1);
      expect(afterConflict[0]!.trust).toBe('verified');
      expect(afterConflict[0]!.revoked_at ?? null).toBeNull();

      // Unknown user: 404 not_found.
      await expectProblem(service.changeLogin('1aB2cD3eF4gH5iJ6kL7mN8', 'nobody@example.com'), 404, 'not_found');

      // Empty or invalid login: 400 bad_request.
      await expectProblem(service.changeLogin(adaId, ''), 400, 'bad_request');
      await expectProblem(service.changeLogin(adaId, 'not-an-email'), 400, 'bad_request');
    });

    test('legacy descriptor omitting loginOwned works gracefully across createUser, loginIdentity, and changeLogin', async () => {
      const db = await openWith();
      const { service, call } = serve(db, db.store(withLegacyChannelIdentity), {});
      const reg = await call('POST', '/auth/register', { login: 'leg@example.com', password: NEW_PASSWORD });
      expectReply(reg, 200);
      const legId = reg.body.data.user.id as string;
      const principalDb = (await identityRows(db))[0]!.principal;
      await db.query(
        `INSERT INTO channel_identity (kind, address, principal_kind, principal, trust, verified_at) VALUES (?, ?, ?, ?, ?, ?)`,
        ['email', 'alt@example.com', 'user', principalDb, 'verified', at().toISOString()]
      );
      expectReply(await call('POST', '/auth/login', { login: 'leg@example.com', password: NEW_PASSWORD }), 200);
      const updated = await service.changeLogin(legId, 'leg2@example.com');
      expect(updated.login).toBe('leg2@example.com');
      const rows = await identityRows(db);
      expect(rows.map(r => [r.address, r.trust, r.revoked_at !== null && r.revoked_at !== undefined])).toEqual([
        ['alt@example.com', 'verified', false],
        ['leg2@example.com', 'unverified', false],
        ['leg@example.com', 'unverified', true],
      ]);
    });
  });
}

/*
A tenant's channel identity table (#923): the descriptor names its tenant
column, and the login's row is written and read in the request's tenant.
*/

const TENANTS = { alpha: '11111111-1111-4111-8111-111111111111', beta: '22222222-2222-4222-8222-222222222222' };
type TenantName = keyof typeof TENANTS;

const withTenantChannelIdentity = descriptorWith(d => {
  d.channelIdentity = JSON.parse(withChannelIdentity).channelIdentity;
  d.channelIdentity.columns.tenant = 'tenant_id';
});

const inTenant = <T>(name: TenantName, fn: () => T): T => withTenant(createTestTenantContext(TENANTS[name]), fn);

/** The channel identity rows as "tenant address", with " revoked" after a revoked one, sorted. */
async function tenantIdentities(db: TestDatabase): Promise<string[]> {
  const rows = await db.query('SELECT CAST(tenant_id AS TEXT) AS tenant, address, revoked_at FROM channel_identity');
  const name = (id: unknown) => Object.entries(TENANTS).find(([, tenant]) => tenant === id)?.[0];
  return rows.map(row => `${name(row.tenant)} ${row.address}${row.revoked_at === null ? '' : ' revoked'}`).sort();
}

for (const kind of databaseKinds) {
  describe(`a tenant's login identity on ${kind.name}`, () => {
    const openTenanted = async () => {
      const ddl = kind.name === 'postgres' ? postgresDDL + CHANNEL_IDENTITY_DDL.postgres : sqliteDDL + CHANNEL_IDENTITY_DDL.sqlite;
      const db = await kind.open(ddl.replace(/\n\);$/u, `,\n  tenant_id ${kind.name === 'postgres' ? 'UUID' : 'TEXT'} NOT NULL\n);`));
      open.push(db);
      const store = db.store(withTenantChannelIdentity);
      return { db, store, service: new IdentityService({ store, config: TEST_CONFIG, now: () => at() }) };
    };
    const ADA = { login: 'ada@example.com', name: 'Ada', password: NEW_PASSWORD };

    test("register, a sign-in and changeLogin write and read the row in the request's tenant alone", async () => {
      const { db, store, service } = await openTenanted();
      const ada = (await inTenant('alpha', () => service.register(ADA))).user.id;
      expect(await tenantIdentities(db)).toEqual(['alpha ada@example.com']);
      await inTenant('alpha', () => service.login(ADA));
      expect(await tenantIdentities(db)).toEqual(['alpha ada@example.com']);
      await inTenant('beta', () => service.login(ADA));
      expect(await tenantIdentities(db)).toEqual(['alpha ada@example.com', 'beta ada@example.com']);
      const found = await Promise.all((['alpha', 'beta'] as const).map(name => inTenant(name, () => store.loginIdentity(ada, 'unverified', at()))));
      expect(found[0]!.id).not.toBe(found[1]!.id);

      await inTenant('beta', () => service.changeLogin(ada, 'ada2@example.com'));
      expect(await tenantIdentities(db)).toEqual(['alpha ada@example.com', 'beta ada2@example.com', 'beta ada@example.com revoked']);
      // The other tenant's row follows at the user's next sign-in there.
      await inTenant('alpha', () => service.login({ ...ADA, login: 'ada2@example.com' }));
      expect(await tenantIdentities(db)).toEqual(['alpha ada2@example.com', 'alpha ada@example.com revoked', 'beta ada2@example.com', 'beta ada@example.com revoked']);
    });

    test('in no tenant register and changeLogin are refused and change nothing, and a sign-in passes and writes no row', async () => {
      const { db, store, service } = await openTenanted();
      await expect(service.register(ADA)).rejects.toThrow(NoTenantError);
      await expect(withSystemBypass(() => service.register(ADA))).rejects.toThrow(NoTenantError);
      expect(await store.listUsers()).toEqual([]);
      const app = new Hono();
      mountIdentityRoutes(app, service, { sessions: { register: true } });
      const refused = await app.request('http://api.example.com/auth/register', { method: 'POST', headers: { 'content-type': 'application/json' }, body: JSON.stringify(ADA) });
      expect(refused.status).toBe(403);

      const ada = (await inTenant('alpha', () => service.register(ADA))).user.id;
      await db.query('DELETE FROM channel_identity');
      await service.login(ADA);
      expect(await tenantIdentities(db)).toEqual([]);
      await expect(service.changeLogin(ada, 'ada2@example.com')).rejects.toThrow(NoTenantError);
      expect((await store.getUser(ada)).login).toBe('ada@example.com');
    });
  });
}

/*
The first administrator of a tenant (#923): in a schema with a @tenantMembers
table the registration that makes them one makes them a member too, or every
request they make in the tenant would be refused.
*/

const MEMBERS_DDL = {
  sqlite: `
DROP INDEX "uq_user_role_grant_user_role";
CREATE TABLE "workspace" ("id" TEXT PRIMARY KEY);
INSERT INTO "workspace" ("id") VALUES ('${TENANTS.alpha}'), ('${TENANTS.beta}');
ALTER TABLE "user_role_grant" ADD COLUMN "tenant_id" TEXT NOT NULL CHECK ("tenant_id" <> '') DEFAULT '';
CREATE UNIQUE INDEX "uq_user_role_grant_tenant" ON "user_role_grant" ("tenant_id", "user_id", "role_id");
CREATE TABLE "workspace_member" (
  "id" TEXT PRIMARY KEY DEFAULT (lower(hex(randomblob(16)))),
  "tenant_id" TEXT NOT NULL REFERENCES "workspace" ("id"),
  "user_id" TEXT NOT NULL REFERENCES "user" ("id"),
  "created_at" TEXT NOT NULL,
  "revoked_at" TEXT,
  "guest" INTEGER NOT NULL DEFAULT 0,
  UNIQUE ("tenant_id", "user_id")
);`,
  postgres: `
DROP INDEX uq_user_role_grant_user_role;
CREATE TABLE workspace (id UUID PRIMARY KEY);
INSERT INTO workspace (id) VALUES ('${TENANTS.alpha}'), ('${TENANTS.beta}');
ALTER TABLE user_role_grant ADD COLUMN tenant_id UUID NOT NULL REFERENCES workspace(id);
CREATE UNIQUE INDEX uq_user_role_grant_tenant ON user_role_grant (tenant_id, user_id, role_id);
CREATE TABLE workspace_member (
  id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
  tenant_id UUID NOT NULL REFERENCES workspace(id),
  user_id UUID NOT NULL REFERENCES "user"(id),
  created_at TIMESTAMPTZ NOT NULL,
  revoked_at TIMESTAMPTZ,
  guest BOOLEAN NOT NULL DEFAULT FALSE,
  UNIQUE (tenant_id, user_id)
);`,
};

const withMembers = (keyScalar?: string) =>
  descriptorWith(d => {
    // A key that is no UUID takes D1's other batch, which finds the user by login.
    if (keyScalar) d.user.keyScalar = keyScalar;
    d.roleGrant.columns.tenant = 'tenant_id';
    d.tenancy = {
      tenantTable: 'workspace',
      tenantKey: 'id',
      members: {
        table: 'workspace_member',
        columns: { id: 'id', tenant: 'tenant_id', user: 'user_id', createdAt: 'created_at', revokedAt: 'revoked_at', guest: 'guest' },
      },
    };
  });

const memberCases = databaseKinds.flatMap(kind => [
  { kind, on: kind.name as string, descriptor: withMembers() },
  ...(kind.name === 'D1' ? [{ kind, on: 'D1, a key that is no UUID', descriptor: withMembers('string') }] : []),
]);

for (const { kind, on, descriptor } of memberCases) {
  describe(`a tenant's first administrator on ${on}`, () => {
    const openTenanted = async () => {
      const db = await kind.open(kind.name === 'postgres' ? postgresDDL + MEMBERS_DDL.postgres : sqliteDDL + MEMBERS_DDL.sqlite);
      open.push(db);
      const service = new IdentityService({ store: db.store(descriptor), config: TEST_CONFIG, now: () => at(), registration: FIRST_USER });
      const register = (tenant: TenantName, login: string) => inTenant(tenant, () => service.register({ login, name: 'A User', password: NEW_PASSWORD, session: 'bearer' }));
      const memberships = async () =>
        (await db.query('SELECT CAST(m.tenant_id AS TEXT) AS tenant, u.email AS login, m.guest, m.revoked_at FROM workspace_member m JOIN "user" u ON u.id = m.user_id'))
          .map(row => `${Object.entries(TENANTS).find(([, id]) => id === row.tenant)?.[0]} ${row.login}${row.guest ? ' guest' : ''}${row.revoked_at === null ? '' : ' ended'}`)
          .sort();
      return { service, register, memberships };
    };
    const get = (token: string) => ({ method: 'GET', host: 'api.example.com', headers: new Headers({ authorization: `Bearer ${token}` }) });

    test('is a member of the tenant, no guest, and nobody else who registers is', async () => {
      const { service, register, memberships } = await openTenanted();
      const ada = await register('alpha', 'ada@example.com');
      if (ada.pending) throw new Error('the first administrator waits for approval');
      const caller = await inTenant('alpha', () => service.authenticate(get(ada.session.token)));
      expect(names([...caller.roles])).toEqual(['admin', 'member']);
      expect(caller.guest).toBeFalsy();
      await expect(inTenant('beta', () => service.authenticate(get(ada.session.token)))).rejects.toMatchObject({ status: 403 });

      expect((await register('alpha', 'bob@example.com')).pending).toBe(true);
      await register('beta', 'cy@example.com');
      expect(await memberships()).toEqual(['alpha ada@example.com', 'beta cy@example.com']);
    });

    test('registrations that race in a tenant make one member', async () => {
      const { register, memberships } = await openTenanted();
      const all = await Promise.all(['ada', 'bob', 'cy', 'di'].map(name => register('alpha', `${name}@example.com`)));
      const active = all.filter(one => !one.pending);
      expect(active.length).toBe(1);
      expect(await memberships()).toEqual([`alpha ${active[0]!.user.login}`]);
    });

    test('a taken login writes no membership', async () => {
      const { register, memberships } = await openTenanted();
      await register('alpha', 'ada@example.com');
      await expect(register('beta', 'ada@example.com')).rejects.toMatchObject({ status: 409 });
      expect(await memberships()).toEqual(['alpha ada@example.com']);
    });
  });
}

const postgres = databaseKinds.find(kind => kind.name === 'postgres');
if (postgres) {
  test('session and API key authentication each take one scoped connection and roll back a refusal', async () => {
    const db = await postgres.open(postgresDDL + MEMBERS_DDL.postgres);
    open.push(db);
    const pool = (db as TestDatabase & { pool: PgPool }).pool;
    const statements: string[] = [];
    let releases = 0;
    const tracked: PgPool = {
      query: config => pool.query(config),
      async connect() {
        const client = await pool.connect();
        return {
          query(config) {
            statements.push(config.text);
            return client.query(config);
          },
          release(error) {
            releases++;
            client.release(error);
          },
        };
      },
    };
    const store = postgresIdentityStore(tracked, withMembers());
    const service = new IdentityService({ store, config: TEST_CONFIG, now: () => at(), registration: FIRST_USER });
    const ada = await inTenant('alpha', () => service.register({ login: 'ada@example.com', name: 'Ada User', password: NEW_PASSWORD, session: 'bearer' }));
    if (ada.pending) throw new Error('admin pending');
    const key = newApiKey();
    await inTenant('alpha', () => store.createApiKey({
      userId: ada.user.id, name: 'integration', permissions: null, tokenHash: hashToken(key), createdAt: at(), expiresAt: at(60000),
    }));
    for (const token of [ada.session.token, key]) {
      for (const tenant of ['alpha', 'beta'] as const) {
        statements.length = 0;
        releases = 0;
        const auth = inTenant(tenant, () => service.authenticateToken(token, 'bearer'));
        if (tenant === 'alpha') expect(names([...(await auth).roles])).toEqual(['admin', 'member']);
        else await expect(auth).rejects.toMatchObject({ status: 403 });
        expect(statements.filter(sql => sql === 'BEGIN')).toHaveLength(1);
        expect(statements.filter(sql => sql.includes('set_config'))).toHaveLength(1);
        expect(statements.at(-1)).toBe(tenant === 'alpha' ? 'COMMIT' : 'ROLLBACK');
        expect(releases).toBe(1);
      }
    }
  });
}
