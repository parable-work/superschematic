import { afterEach, describe, expect, test } from 'bun:test';
import { Hono } from 'hono';
import { mountOperation } from '../hono.js';
import type { OperationSpec } from '../operation.js';
import { base64UrlEncode, createOidcAuthRoutes, createOidcSignIn, OidcSessionCipher, type OidcSignInOptions } from '../oidc.js';
import type { PublicJwk } from '../serviceauth.js';
import { createTestTenantContext, withTenant } from '../tenancy.js';
import {
  IdentityService,
  d1IdentityStore,
  hashToken,
  identityAuthenticator,
  identityEventSubscriberPrincipal,
  identityTaskPrincipal,
  isStoreError,
  mountIdentityRoutes,
  type IdentityStoreErrorKind,
  type SqlIdentityStore,
} from './index';
import { HOUR, MINUTE, at, databaseKinds, descriptorJSON, descriptorWith, openMockD1, postgresDDL, sqliteDDL, type DatabaseKind, type TestDatabase } from './fixture.testing';

/*
Users an OIDC issuer signs in (#1323): the UserExternalIdentity table's
statements on every database the store tests run on, and the identity
service over it with createOidcSignIn's tokens, which the tests sign.
*/

const ISSUER = 'https://auth.example.com/oauth';
const CLIENT_ID = 'app_sales';
const SESSION_SECRET = 'a-session-secret-of-32-characters';

// What the loader and sqlgen write for the table with the fixture's schema.
const externalPostgresDDL = `${postgresDDL}
CREATE TABLE user_external_identity (
  id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
  user_id UUID NOT NULL REFERENCES "user" (id) ON DELETE CASCADE,
  issuer TEXT NOT NULL,
  subject TEXT NOT NULL,
  created_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL,
  last_seen_at TIMESTAMPTZ
);
CREATE UNIQUE INDEX user_external_identity_issuer_subject ON user_external_identity (issuer, subject);
CREATE INDEX user_external_identity_user ON user_external_identity (user_id);
`;
const externalSqliteTable = (userKey: string) => `
CREATE TABLE "user_external_identity" (
  "id" TEXT DEFAULT (lower(hex(randomblob(4)) || '-' || hex(randomblob(2)) || '-4' || substr(hex(randomblob(2)), 2) || '-a' || substr(hex(randomblob(2)), 2) || '-' || hex(randomblob(6)))) NOT NULL,
  "user_id" ${userKey} NOT NULL,
  "issuer" TEXT NOT NULL,
  "subject" TEXT NOT NULL,
  "created_at" TEXT DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')) NOT NULL,
  "last_seen_at" TEXT,
  PRIMARY KEY ("id"),
  FOREIGN KEY ("user_id") REFERENCES "user" ("id") ON DELETE CASCADE
);
CREATE UNIQUE INDEX "user_external_identity_issuer_subject" ON "user_external_identity" ("issuer", "subject");
CREATE INDEX "user_external_identity_user" ON "user_external_identity" ("user_id");
`;
const externalSqliteDDL = `${sqliteDDL}\n${externalSqliteTable('TEXT')}`;

const externalSection = {
  table: 'user_external_identity',
  columns: { id: 'id', user: 'user_id', issuer: 'issuer', subject: 'subject', createdAt: 'created_at', lastSeenAt: 'last_seen_at' },
};
const externalDescriptor = descriptorWith(d => {
  d.externalIdentity = externalSection;
});

const open: TestDatabase[] = [];
afterEach(async () => {
  while (open.length > 0) await open.pop()!.close();
});

async function openStore(kind: DatabaseKind): Promise<{ db: TestDatabase; store: SqlIdentityStore }> {
  const db = await kind.open(kind.name === 'postgres' ? externalPostgresDDL : externalSqliteDDL);
  open.push(db);
  return { db, store: db.store(externalDescriptor) };
}

async function expectKind(promise: Promise<unknown>, kind: IdentityStoreErrorKind): Promise<void> {
  const error = await promise.then(
    () => undefined,
    (e: unknown) => e
  );
  if (!isStoreError(error, kind)) throw new Error(`want a ${kind} refusal, got ${String(error)}`);
}

const count = async (db: TestDatabase, table: string): Promise<number> => Number((await db.query(`SELECT count(*) AS "n" FROM "${table}"`))[0]!.n);

const ADA = { issuer: ISSUER, subject: 'sub-ada' };
const newUser = (login: string, external?: { issuer: string; subject: string }) => ({ login, name: 'Ada Lovelace', passwordHash: '', at: at(), ...(external ? { external } : {}) });

for (const kind of databaseKinds) {
  describe(`external identities on ${kind.name}`, () => {
    test('createUser writes the subject with the user, and findExternalUser reads both at once', async () => {
      const { db, store } = await openStore(kind);
      await expectKind(store.findExternalUser(ADA), 'not_found');
      const created = await store.createUser(newUser('Ada@Example.com', ADA));
      const found = await store.findExternalUser(ADA);
      expect(found.user).toEqual({ id: created.id, login: 'ada@example.com', name: 'Ada Lovelace', disabled: false, pending: false, roles: [] });
      expect(found.lastSeenAt).toEqual(at());
      // The same subject of another issuer is another person.
      await expectKind(store.findExternalUser({ issuer: 'https://other.example.com', subject: 'sub-ada' }), 'not_found');
      expect(await count(db, 'user_external_identity')).toBe(1);
    });

    test('a subject that is a user already creates no second one', async () => {
      const { db, store } = await openStore(kind);
      await store.createUser(newUser('ada@example.com', ADA));
      await expectKind(store.createUser(newUser('ada2@example.com', ADA)), 'external_identity_taken');
      await expectKind(store.createUser(newUser('ada@example.com', { issuer: ISSUER, subject: 'sub-other' })), 'login_taken');
      expect(await count(db, 'user')).toBe(1);
      expect(await count(db, 'user_credential')).toBe(1);
      expect(await count(db, 'user_external_identity')).toBe(1);
    });

    test('linkExternalIdentity links a user once per issuer', async () => {
      const { db, store } = await openStore(kind);
      const user = await store.createUser(newUser('ada@example.com'));
      await expectKind(store.linkExternalIdentity('nobody@example.com', ADA, at()), 'not_found');
      await store.linkExternalIdentity('ADA@example.com', ADA, at());
      expect((await store.findExternalUser(ADA)).user.id).toBe(user.id);
      await expectKind(store.linkExternalIdentity('ada@example.com', { issuer: ISSUER, subject: 'sub-other' }, at()), 'external_identity_taken');
      await store.createUser(newUser('bob@example.com'));
      await expectKind(store.linkExternalIdentity('bob@example.com', ADA, at()), 'external_identity_taken');
      // Another issuer's subject is the same user's as well.
      await store.linkExternalIdentity('ada@example.com', { issuer: 'https://other.example.com', subject: 'x' }, at());
      expect(await count(db, 'user_external_identity')).toBe(2);
    });

    test('two links of one user at once make one', async () => {
      const { db, store } = await openStore(kind);
      await store.createUser(newUser('ada@example.com'));
      const results = await Promise.allSettled(['a', 'b', 'c'].map(subject => store.linkExternalIdentity('ada@example.com', { issuer: ISSUER, subject }, at())));
      expect(results.filter(r => r.status === 'fulfilled')).toHaveLength(1);
      expect(await count(db, 'user_external_identity')).toBe(1);
    });

    test('touchExternalIdentity writes a stale time once, and renameUser parses the name', async () => {
      const { store } = await openStore(kind);
      const user = await store.createUser(newUser('ada@example.com', ADA));
      await store.touchExternalIdentity(ADA, at(MINUTE), at(MINUTE - 5 * MINUTE));
      expect((await store.findExternalUser(ADA)).lastSeenAt).toEqual(at());
      await store.touchExternalIdentity(ADA, at(HOUR), at(HOUR - 5 * MINUTE));
      expect((await store.findExternalUser(ADA)).lastSeenAt).toEqual(at(HOUR));
      expect(await store.renameUser(user.id, 'Ada King')).toBe('Ada King');
      expect((await store.findExternalUser(ADA)).user.name).toBe('Ada King');
      await expectKind(store.renameUser(user.id, 'A'), 'invalid_name');
    });

    test('a store without the table refuses, and a service that needs it does not start', async () => {
      const { db } = await openStore(kind);
      const store = db.store(descriptorJSON);
      expect(store.hasExternalIdentities()).toBe(false);
      await expectKind(store.findExternalUser(ADA), 'no_external_identities');
      await expectKind(store.createUser(newUser('ada@example.com', ADA)), 'no_external_identities');
      expect(() => new IdentityService({ store, signIn: createOidcSignIn({ issuerUrl: ISSUER, clientId: CLIENT_ID }) })).toThrow('UserExternalIdentity');
    });
  });
}

test('a D1 user whose key is no UUID is created with their subject in one batch', async () => {
  const id = `"id" TEXT PRIMARY KEY DEFAULT (lower(hex(randomblob(16))))`;
  const mock = openMockD1(`
    CREATE TABLE "user" ("id" INTEGER PRIMARY KEY AUTOINCREMENT, "email" TEXT COLLATE NOCASE NOT NULL UNIQUE, "display_name" TEXT NOT NULL);
    CREATE TABLE "user_credential" (${id}, "user_id" INTEGER NOT NULL UNIQUE REFERENCES "user"("id"), "password_hash" TEXT NOT NULL, "password_changed_at" TEXT NOT NULL, "disabled_at" TEXT, "pending_at" TEXT);
    ${externalSqliteTable('INTEGER')}`);
  try {
    const store = d1IdentityStore(
      mock.db,
      descriptorWith(d => {
        d.user.keyScalar = 'Numeric.Integer';
        for (const member of ['apiKey', 'oauth', 'role', 'roleGrant', 'roleProposal', 'channelIdentity']) delete d[member];
        d.externalIdentity = externalSection;
      })
    );
    const user = await store.createUser(newUser('ada@example.com', ADA));
    expect((await store.findExternalUser(ADA)).user.id).toBe(user.id);
    await expectKind(store.createUser(newUser('ada2@example.com', ADA)), 'external_identity_taken');
    await expectKind(store.createUser(newUser('ada@example.com', { issuer: ISSUER, subject: 'other' })), 'login_taken');
    expect(await mock.db.prepare('SELECT count(*) AS n FROM "user"').first('n')).toBe(1);
    await store.linkExternalIdentity('ada@example.com', { issuer: 'https://other.example.com', subject: 'x' }, at());
  } finally {
    mock.close();
  }
});

// The service, over tokens signed here.

interface Key {
  readonly kid: string;
  readonly privateKey: CryptoKey;
  readonly jwk: PublicJwk;
}

const key: Key = await (async () => {
  const pair = (await crypto.subtle.generateKey({ name: 'ECDSA', namedCurve: 'P-256' }, true, ['sign', 'verify'])) as CryptoKeyPair;
  const pub = (await crypto.subtle.exportKey('jwk', pair.publicKey)) as JsonWebKey;
  return { kid: 'k1', privateKey: pair.privateKey, jwk: { kty: 'EC', crv: 'P-256', kid: 'k1', use: 'sig', alg: 'ES256', x: pub.x, y: pub.y } };
})();

async function sign(typ: string, payload: Record<string, unknown>): Promise<string> {
  const enc = new TextEncoder();
  const input = `${base64UrlEncode(enc.encode(JSON.stringify({ alg: 'ES256', kid: key.kid, typ })))}.${base64UrlEncode(enc.encode(JSON.stringify(payload)))}`;
  const sig = await crypto.subtle.sign({ name: 'ECDSA', hash: 'SHA-256' }, key.privateKey, enc.encode(input));
  return `${input}.${base64UrlEncode(new Uint8Array(sig))}`;
}

const ORDERS: OperationSpec = {
  name: 'listOrders',
  namespace: 'orders',
  method: 'GET',
  path: '/orders',
  pathParams: [],
  queryParams: [],
  bodyParams: [],
  auth: { public: false, required: true, permissions: ['orders.read'] },
  manual: false,
};

async function harness(kind: DatabaseKind, options: Partial<OidcSignInOptions> = {}, opened = openStore(kind)) {
  const { db, store } = await opened;
  const clock = { now: at() };
  const reads: string[] = [];
  const counted = new Proxy(store, {
    get(target, property) {
      const value = Reflect.get(target, property, target) as unknown;
      if (typeof value !== 'function') return value;
      return (...args: unknown[]) => {
        if (!String(property).startsWith('has')) reads.push(String(property));
        return (value as (...a: unknown[]) => unknown).apply(target, args);
      };
    },
  });
  const oidc = {
    issuerUrl: ISSUER,
    clientId: CLIENT_ID,
    sessionSecret: SESSION_SECRET,
    staticKeys: [key.jwk],
    now: () => clock.now.getTime(),
    ...options,
  };
  const service = new IdentityService({
    store: counted,
    config: { password: { argon2: { memoryKiB: 8, iterations: 1, parallelism: 1 } } },
    now: () => clock.now,
    signIn: createOidcSignIn(oidc),
    routes: [{ operationId: 'OrdersList', requiresAuth: true, permissions: ['orders.read'], requireOwnership: false, serviceOnly: false }],
  });
  const app = new Hono();
  mountIdentityRoutes(app, service, { sessions: { noLogin: true }, administration: {} });
  mountOperation(app, ORDERS, async ctx => ({ subject: ctx.principal!.subject, kind: ctx.principal!.kind, claims: ctx.principal!.claims, credential: ctx.principal!.credential ?? null }), {
    authenticate: identityAuthenticator(service),
  });
  const token = (claims: Record<string, unknown> = {}) => {
    const iat = Math.floor(clock.now.getTime() / 1000);
    return sign('at+jwt', {
      iss: ISSUER,
      aud: CLIENT_ID,
      sub: 'sub-ada',
      iat,
      exp: iat + 3600,
      permissions: ['orders.read'],
      roles: [],
      email: 'ada@example.com',
      name: 'Ada Lovelace',
      ...claims,
    });
  };
  const get = async (path: string, headers: Record<string, string>, method = 'GET') => {
    const res = await app.request(`https://api.example.com${path}`, { method, headers });
    const body = (await res.json()) as { data?: any; detail?: string; code?: string };
    // me answers the user beside the roles and permissions.
    if (body.data?.user) body.data = { ...body.data, ...body.data.user };
    return { status: res.status, body, headers: res.headers };
  };
  const bearer = async (claims?: Record<string, unknown>, path = '/auth/me') => get(path, { authorization: `Bearer ${await token(claims)}` });
  const cookie = async (claims?: Record<string, unknown>, idToken?: string) =>
    `oidc_session=${await new OidcSessionCipher(SESSION_SECRET).seal({ accessToken: await token(claims), ...(idToken ? { idToken } : {}), expiresAt: 0 })}`;
  const users = async () => (await store.listUsers()).map(({ login, name }) => ({ login, name }));
  return { db, store, service, clock, reads, oidc, app, token, get, bearer, cookie, users };
}

const serviceKinds = databaseKinds.filter(kind => ['bun:sqlite', 'D1', 'postgres'].includes(kind.name));

for (const kind of serviceKinds) {
  describe(`OIDC sign-in on ${kind.name}`, () => {
    test("a first sign-in creates the user, whose id is the principal's subject and whose permissions are the token's", async () => {
      const h = await harness(kind);
      const me = await h.bearer();
      expect(me.status).toBe(200);
      const [user] = await h.store.listUsers();
      expect(me.body.data).toMatchObject({ id: user!.id, login: 'ada@example.com', name: 'Ada Lovelace', permissions: ['orders.read'] });
      // A second request reads the user once and writes nothing.
      h.reads.length = 0;
      const orders = await h.bearer({ grant: 'g-1' }, '/orders');
      expect(h.reads).toEqual(['findExternalUser']);
      expect(orders.body.data).toMatchObject({
        subject: user!.id,
        kind: 'user',
        claims: { sub: 'sub-ada', email: 'ada@example.com', localUser: { login: 'ada@example.com', name: 'Ada Lovelace', transport: 'bearer' } },
        credential: { kind: 'oauth', id: 'g-1' },
      });
      expect((await h.bearer({ permissions: [] }, '/orders')).status).toBe(403);
      expect((await h.bearer(undefined, '/auth/capabilities')).body.data).toEqual({ operations: { OrdersList: true } });
      expect(await h.users()).toHaveLength(1);
    });

    test('a request without a credential is 401, and so is one with a session or API key of the service', async () => {
      const h = await harness(kind);
      expect((await h.get('/auth/me', {})).status).toBe(401);
      expect((await h.get('/auth/me', { authorization: 'Basic abc' })).status).toBe(401);
      const user = await h.store.createUser(newUser('bob@example.com'));
      const local = base64UrlEncode(crypto.getRandomValues(new Uint8Array(32)));
      await h.store.createSession({ userId: user.id, tokenHash: hashToken(local), createdAt: h.clock.now, expiresAt: at(HOUR) });
      expect((await h.get('/auth/me', { authorization: `Bearer ${local}` })).status).toBe(401);
      expect((await h.get('/auth/me', { cookie: `${h.service.cookieName}=${local}` })).status).toBe(401);
      await expect(h.service.authenticateToken(local, 'bearer')).rejects.toMatchObject({ status: 401 });
    });

    test('many first sign-ins at once make one user', async () => {
      const h = await harness(kind);
      const answers = await Promise.all(Array.from({ length: 8 }, () => h.bearer()));
      expect(answers.map(a => a.status)).toEqual(Array(8).fill(200));
      expect(new Set(answers.map(a => a.body.data.id)).size).toBe(1);
      expect(await count(h.db, 'user')).toBe(1);
      // The same person's, each with another address.
      const others = await Promise.all(Array.from({ length: 6 }, (_, i) => h.bearer({ sub: 'sub-bob', email: `bob${i}@example.com` })));
      expect(others.map(a => a.status)).toEqual(Array(6).fill(200));
      expect(new Set(others.map(a => a.body.data.id)).size).toBe(1);
      expect(await count(h.db, 'user')).toBe(2);
    });

    test('changed claims change the login and the name, and an older token does not put them back', async () => {
      const h = await harness(kind);
      const first = await h.bearer();
      const old = await h.token();
      h.clock.now = at(MINUTE);
      const renamed = await h.bearer({ email: 'ada.king@example.com', name: 'Ada King' });
      expect(renamed.body.data).toMatchObject({ id: first.body.data.id, login: 'ada.king@example.com', name: 'Ada King' });
      expect(await h.users()).toEqual([{ login: 'ada.king@example.com', name: 'Ada King' }]);
      const stale = await h.get('/auth/me', { authorization: `Bearer ${old}` });
      expect(stale.body.data).toMatchObject({ id: first.body.data.id, login: 'ada.king@example.com', name: 'Ada King' });
      // A token that says nothing of either changes neither, and a name the
      // schema refuses is not written.
      h.clock.now = at(2 * MINUTE);
      expect((await h.bearer({ email: undefined, name: undefined })).body.data.login).toBe('ada.king@example.com');
      expect((await h.bearer({ email: 'ada.king@example.com', name: 'A' })).body.data.name).toBe('Ada King');
    });

    test("a changed address that is another user's login is left, and tried again only after a while", async () => {
      const h = await harness(kind);
      await h.bearer();
      await h.bearer({ sub: 'sub-bob', email: 'bob@example.com', name: 'Bob Hope' });
      const kept = await h.bearer({ email: 'bob@example.com' });
      expect(kept.status).toBe(200);
      expect(kept.body.data.login).toBe('ada@example.com');
      h.reads.length = 0;
      expect((await h.bearer({ email: 'bob@example.com' })).status).toBe(200);
      expect(h.reads).toEqual(['findExternalUser']);
      h.clock.now = at(6 * MINUTE);
      await h.bearer({ email: 'bob@example.com' });
      expect(h.reads).toContain('changeLogin');
    });

    test("a login's channel identity that is a tenant's row waits for a request in a tenant", async () => {
      const [time, id] = kind.name === 'postgres' ? ['TIMESTAMPTZ', 'UUID DEFAULT gen_random_uuid()'] : ['TEXT', 'TEXT DEFAULT (lower(hex(randomblob(16))))'];
      const db = await kind.open(`${kind.name === 'postgres' ? externalPostgresDDL : externalSqliteDDL}
        CREATE TABLE channel_identity (id ${id} NOT NULL PRIMARY KEY, tenant_id TEXT NOT NULL, kind TEXT NOT NULL, address TEXT NOT NULL, principal_kind TEXT NOT NULL,
          principal ${kind.name === 'postgres' ? 'UUID' : 'TEXT'} NOT NULL, trust TEXT NOT NULL, verified_at ${time}, created_at ${time} NOT NULL, revoked_at ${time});`);
      open.push(db);
      const store = db.store(
        descriptorWith(d => {
          d.externalIdentity = externalSection;
          d.channelIdentity = {
            table: 'channel_identity',
            columns: { id: 'id', kind: 'kind', address: 'address', principalKind: 'principal_kind', principal: 'principal', trust: 'trust', verifiedAt: 'verified_at', createdAt: 'created_at', revokedAt: 'revoked_at', tenant: 'tenant_id' },
          };
        })
      );
      const h = await harness(kind, {}, Promise.resolve({ db, store }));
      const tenant = createTestTenantContext('tenant-1');

      // A first sign-in in no tenant is refused and creates no one.
      expect((await h.bearer()).status).toBe(403);
      expect(await h.users()).toEqual([]);
      expect((await withTenant(tenant, () => h.bearer())).body.data.login).toBe('ada@example.com');

      h.clock.now = at(MINUTE);
      const kept = await h.bearer({ email: 'ada.king@example.com' });
      expect({ status: kept.status, login: kept.body.data.login }).toEqual({ status: 200, login: 'ada@example.com' });
      expect((await withTenant(tenant, () => h.bearer({ email: 'ada.king@example.com' }))).body.data.login).toBe('ada.king@example.com');
    });

    test('lastSeenAt is written every few minutes, not on every request', async () => {
      const h = await harness(kind);
      await h.bearer();
      const seen = async () => (await h.store.findExternalUser(ADA)).lastSeenAt;
      h.clock.now = at(4 * MINUTE);
      await h.bearer();
      expect(await seen()).toEqual(at());
      h.clock.now = at(6 * MINUTE);
      await h.bearer();
      expect(await seen()).toEqual(at(6 * MINUTE));
    });

    test('a disabled user is refused at their next request, by token and by cookie', async () => {
      const h = await harness(kind);
      const cookie = await h.cookie();
      const me = await h.get('/auth/me', { cookie });
      expect(me.status).toBe(200);
      await h.store.setDisabled(me.body.data.id, true, h.clock.now);
      for (const answer of [await h.bearer(), await h.get('/auth/me', { cookie }), await h.get('/orders', { cookie })]) {
        expect(answer.status).toBe(403);
        expect(answer.body.detail).toBe('The user is disabled');
        expect(answer.headers.get('set-cookie')).toBeNull();
      }
      await h.store.setDisabled(me.body.data.id, false, h.clock.now);
      expect((await h.bearer()).status).toBe(200);
      await h.db.query(`UPDATE "user_credential" SET "pending_at" = ?`, [at().toISOString()]);
      expect((await h.bearer()).status).toBe(403);
    });

    test('a first sign-in without a usable address is 403 and creates no one', async () => {
      const h = await harness(kind);
      for (const email of [undefined, '', 'not an address', 7]) {
        const refused = await h.bearer({ email });
        expect(refused.status).toBe(403);
        expect(refused.body.detail).toContain('email');
      }
      expect(await h.users()).toEqual([]);
    });

    test("a missing name falls back to the given and family names, then to the login", async () => {
      const h = await harness(kind);
      await h.bearer({ name: undefined, given_name: 'Ada', family_name: 'King' });
      await h.bearer({ sub: 'b', email: 'bob@example.com', name: undefined });
      await h.bearer({ sub: 'c', email: 'cy@example.com', name: 'C' });
      expect(await h.users()).toEqual([
        { login: 'ada@example.com', name: 'Ada King' },
        { login: 'bob@example.com', name: 'bob@example.com' },
        { login: 'cy@example.com', name: 'cy@example.com' },
      ]);
    });

    test("an address that is a user's login already is refused without link_by_email", async () => {
      const h = await harness(kind);
      const user = await h.store.createUser(newUser('ada@example.com'));
      const refused = await h.bearer({ email_verified: true });
      expect(refused.status).toBe(403);
      expect(refused.body.detail).toContain('not linked');
      expect(await count(h.db, 'user')).toBe(1);
      expect(await count(h.db, 'user_external_identity')).toBe(0);
      expect((await h.store.listUsers())[0]!.id).toBe(user.id);
    });

    test('link_by_email links a verified address alone, and a user once per issuer', async () => {
      const h = await harness(kind, { linkByEmail: true });
      const user = await h.store.createUser(newUser('ada@example.com'));
      for (const email_verified of [undefined, false, 'true', 1, null]) {
        expect((await h.bearer({ email_verified })).status).toBe(403);
      }
      expect(await count(h.db, 'user_external_identity')).toBe(0);
      const linked = await h.bearer({ email_verified: true });
      expect(linked.status).toBe(200);
      expect(linked.body.data.id).toBe(user.id);
      // Another subject with the same address is not the same person.
      const other = await h.bearer({ sub: 'sub-other', email_verified: true });
      expect(other.status).toBe(403);
      expect(await count(h.db, 'user')).toBe(1);
      expect(await count(h.db, 'user_external_identity')).toBe(1);
    });

    test("a client's own token is no user's", async () => {
      const h = await harness(kind);
      const refused = await h.bearer({ sub: CLIENT_ID, client_id: CLIENT_ID });
      expect(refused.status).toBe(403);
      expect(refused.body.detail).toContain('client');
      expect((await h.bearer({ sub: 'svc', azp: 'svc' })).status).toBe(403);
      expect(await h.users()).toEqual([]);
    });
  });
}

const sqlite = databaseKinds.find(kind => kind.name === 'bun:sqlite')!;

describe('the OIDC session cookie', () => {
  test('a write by cookie from another site is refused before anything is read', async () => {
    const h = await harness(sqlite);
    const cookie = await h.cookie();
    const refused = await h.get('/auth/admin/roles', { cookie, origin: 'https://evil.example.com', 'sec-fetch-site': 'cross-site' }, 'POST');
    expect(refused.status).toBe(403);
    expect(refused.body.code).toBe('cross_origin');
    expect(h.reads).toEqual([]);
  });

  test("the ID token gives an address the access token lacks, when it is the same person's", async () => {
    const h = await harness(sqlite);
    const now = Math.floor(h.clock.now.getTime() / 1000);
    const id = (claims: Record<string, unknown>) => sign('JWT', { iss: ISSUER, aud: CLIENT_ID, sub: 'sub-ada', iat: now, exp: now + 300, email: 'ada@example.com', name: 'Ada Lovelace', ...claims });
    const bare = { email: undefined, name: undefined };
    expect((await h.get('/auth/me', { cookie: await h.cookie(bare, await id({ sub: 'sub-other' })) })).status).toBe(403);
    expect((await h.get('/auth/me', { cookie: await h.cookie(bare, await id({ exp: now - 600 })) })).status).toBe(403);
    const me = await h.get('/auth/me', { cookie: await h.cookie(bare, await id({})) });
    expect(me.body.data).toMatchObject({ login: 'ada@example.com', name: 'Ada Lovelace' });
  });
});

describe('createOidcAuthRoutes with users', () => {
  async function bff(claims: Record<string, unknown> = {}) {
    const h = await harness(sqlite);
    let nonce = '';
    const app = new Hono();
    app.route(
      '/sso',
      createOidcAuthRoutes({
        ...h.oidc,
        redirectUri: 'https://api.example.com/sso/callback',
        users: h.service.externalUsers!,
        fetch: (async () => {
          const now = Math.floor(h.clock.now.getTime() / 1000);
          return Response.json({
            access_token: await h.token(claims),
            id_token: await sign('JWT', { iss: ISSUER, aud: CLIENT_ID, sub: 'sub-ada', iat: now, exp: now + 300, nonce }),
            refresh_token: 'r1',
          });
        }) as unknown as typeof fetch,
      })
    );
    const pair = (res: Response, name: string) => res.headers.getSetCookie().find(c => c.startsWith(`${name}=`) && !c.startsWith(`${name}=;`))?.split(';')[0];
    const signIn = async () => {
      const login = await app.request('https://api.example.com/sso/login');
      const url = new URL(login.headers.get('location')!);
      nonce = url.searchParams.get('nonce')!;
      const res = await app.request(`https://api.example.com/sso/callback?code=c&state=${url.searchParams.get('state')}`, { headers: { cookie: pair(login, 'oidc_session_tx')! } });
      return { res, cookie: pair(res, 'oidc_session') };
    };
    return { h, app, signIn };
  }

  test('the callback creates the user before it sets the cookie, and /me and /refresh answer their id', async () => {
    const { h, app, signIn } = await bff();
    const { res, cookie } = await signIn();
    expect(res.status).toBe(302);
    const [user] = await h.store.listUsers();
    expect(user!.login).toBe('ada@example.com');
    expect((await h.get('/auth/me', { cookie: cookie! })).body.data.id).toBe(user!.id);
    const me = await app.request('https://api.example.com/sso/me', { headers: { cookie: cookie! } });
    expect(await me.json()).toMatchObject({ authenticated: true, user: { id: user!.id, sub: 'sub-ada' } });
    const refreshed = await app.request('https://api.example.com/sso/refresh', { method: 'POST', headers: { cookie: cookie! } });
    expect(await refreshed.json()).toMatchObject({ authenticated: true, user: { id: user!.id } });
    await h.store.setDisabled(user!.id, true, h.clock.now);
    expect((await app.request('https://api.example.com/sso/me', { headers: { cookie: cookie! } })).status).toBe(403);
    expect((await app.request('https://api.example.com/sso/refresh', { method: 'POST', headers: { cookie: cookie! } })).status).toBe(403);
    expect((await signIn()).cookie).toBeUndefined();
  });

  test('a sign-in the service refuses is 403 and sets no cookie', async () => {
    const { h, signIn } = await bff({ email: undefined });
    const { res, cookie } = await signIn();
    expect(res.status).toBe(403);
    expect(await res.json()).toMatchObject({ error: 'access_denied' });
    expect(cookie).toBeUndefined();
    expect(await h.users()).toEqual([]);
  });
});

test('a durable task and an event subscriber of such a user keep what was recorded, until the user is disabled', async () => {
  const h = await harness(sqlite);
  const { id } = (await h.bearer()).body.data;
  const task = identityTaskPrincipal(h.service);
  const subscriber = identityEventSubscriberPrincipal(h.service);
  expect(await task('', { subject: id })).toBeNull();
  expect(await subscriber({ subject: id, kind: 'user' })).toBeNull();
  await h.store.setDisabled(id, true, h.clock.now);
  await expect(task('', { subject: id })).rejects.toThrow('disabled');
  await expect(subscriber({ subject: id, kind: 'user' })).rejects.toThrow('disabled');
});

describe('with tenants', () => {
  const TENANT = '11111111-1111-4111-8111-111111111111';
  test('a user signs in outside a tenant, changes their address there, and needs a membership inside one', async () => {
    const db = await sqlite.open(`${externalSqliteDDL}
      ALTER TABLE "user_role_grant" ADD COLUMN "tenant_id" TEXT;
      CREATE TABLE "tenant" ("id" TEXT PRIMARY KEY);
      CREATE TABLE "membership" ("id" TEXT PRIMARY KEY, "tenant_id" TEXT NOT NULL, "user_id" TEXT NOT NULL, "created_at" TEXT, "revoked_at" TEXT);
      INSERT INTO "tenant" VALUES ('${TENANT}');`);
    open.push(db);
    const store = db.store(
      descriptorWith(d => {
        d.externalIdentity = externalSection;
        d.roleGrant.columns.tenant = 'tenant_id';
        d.tenancy = {
          tenantTable: 'tenant',
          tenantKey: 'id',
          members: { table: 'membership', columns: { id: 'id', tenant: 'tenant_id', user: 'user_id', createdAt: 'created_at', revokedAt: 'revoked_at' } },
        };
      })
    );
    const service = new IdentityService({
      store,
      now: () => at(),
      signIn: { linkByEmail: false, authenticate: async () => ({ ...ADA, email, emailVerified: true, permissions: ['orders'], claims: { sub: ADA.subject }, client: false, transport: 'bearer' as const }) },
    });
    let email = 'ada@example.com';
    const request = { method: 'GET', host: 'api.example.com', headers: new Headers() };
    const { id } = await service.authenticate(request);
    email = 'ada.king@example.com';
    expect((await service.authenticate(request)).login).toBe('ada.king@example.com');
    const inTenant = () => withTenant(createTestTenantContext(TENANT), () => service.authenticate(request));
    await expect(inTenant()).rejects.toMatchObject({ status: 403 });
    const [{ key: userKey }] = (await db.query(`SELECT "id" AS "key" FROM "user"`)) as [{ key: string }];
    await db.query(`INSERT INTO "membership" VALUES ('m1', ?, ?, 'now', NULL)`, [TENANT, userKey]);
    expect((await inTenant()).id).toBe(id);
  });
});
