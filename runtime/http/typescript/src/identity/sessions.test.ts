import { Database } from 'bun:sqlite';
import { describe, expect, test } from 'bun:test';
import { readFileSync } from 'node:fs';
import { fileURLToPath } from 'node:url';
import { Hono } from 'hono';
import {
  IdentityService,
  bunSqlite,
  hashPassword,
  isStoreError,
  mountIdentityRoutes,
  postgresIdentityStore,
  sqliteIdentityStore,
  type IdentityPrincipal,
  type IdentitySession,
  type IdentityStore,
  type PgPool,
  type PgQueryConfig,
} from './index.js';

const fixtureDir = new URL('../../../testdata/identity/', import.meta.url);
const sqliteDDL = readFileSync(fileURLToPath(new URL('sqlite/create.sql', fixtureDir)), 'utf8');
const descriptor = JSON.parse(readFileSync(fileURLToPath(new URL('fixture-user-model-db.json', fixtureDir)), 'utf8')) as Record<string, unknown>;

const FAST_ARGON2 = { memoryKiB: 64, iterations: 1, parallelism: 1 };
const PASSWORD = 'correct horse battery';
const MISSING = '00000000-0000-4000-8000-000000000000';

async function setup(): Promise<{
  db: Database;
  store: IdentityStore;
  service: IdentityService;
  app: Hono;
  clock: { now: Date; advance(ms: number): void };
  memberId: string;
  adminId: string;
}> {
  const db = new Database(':memory:');
  db.exec('PRAGMA foreign_keys = ON');
  db.exec(sqliteDDL);
  const store = sqliteIdentityStore(bunSqlite(db), descriptor);
  const clock = {
    now: new Date('2026-10-08T12:00:00.000Z'),
    advance(ms: number) {
      this.now = new Date(this.now.getTime() + ms);
    },
  };
  const hash = await hashPassword(PASSWORD, FAST_ARGON2);
  const admin = await store.createUser({ login: 'admin@example.com', name: 'Admin', passwordHash: hash, at: clock.now });
  const member = await store.createUser({ login: 'member@example.com', name: 'Member', passwordHash: hash, at: clock.now });
  const service = new IdentityService({
    store,
    config: {
      sessionTtlSeconds: 3600,
      idleTimeoutSeconds: 600,
      touchIntervalSeconds: 60,
      trustedOrigins: ['https://app.example.com'],
      password: { argon2: FAST_ARGON2 },
    },
    now: () => clock.now,
    apiKeys: true,
  });
  const app = new Hono();
  mountIdentityRoutes(app, service, { sessions: { register: true }, administration: {} });
  return { db, store, service, app, clock, memberId: member.id, adminId: admin.id };
}

async function req(app: Hono, method: string, path: string, options: { body?: unknown; headers?: Record<string, string> } = {}) {
  const headers: Record<string, string> = { host: 'api.example.com', ...options.headers };
  if (options.body !== undefined) headers['content-type'] = 'application/json';
  const res = await app.request(path, {
    method,
    headers,
    ...(options.body !== undefined ? { body: JSON.stringify(options.body) } : {}),
  });
  const json = (await res.json()) as Record<string, unknown>;
  return { status: res.status, json, headers: res.headers, setCookies: res.headers.getSetCookie() };
}

describe('list and revoke sessions (#656)', () => {
  test('store listSessions and revokeUserSession enforce ownership and order', async () => {
    const { db, store, memberId, adminId, clock } = await setup();
    try {
      const s1 = await store.createSession({
        userId: memberId,
        tokenHash: '1'.repeat(64),
        createdAt: clock.now,
        expiresAt: new Date(clock.now.getTime() + 3600_000),
      });
      const s2 = await store.createSession({
        userId: memberId,
        tokenHash: '2'.repeat(64),
        createdAt: new Date(clock.now.getTime() + 60_000),
        expiresAt: new Date(clock.now.getTime() + 3660_000),
      });
      const adminSess = await store.createSession({
        userId: adminId,
        tokenHash: '3'.repeat(64),
        createdAt: clock.now,
        expiresAt: new Date(clock.now.getTime() + 3600_000),
      });

      expect((await store.listSessions(memberId)).map(s => s.id)).toEqual([s2.id, s1.id]);

      // Cannot revoke another user's session.
      let err: unknown;
      try {
        await store.revokeUserSession(memberId, adminSess.id, clock.now);
      } catch (e) {
        err = e;
      }
      expect(isStoreError(err, 'not_found')).toBe(true);

      // Revoking own session removes it from listSessions and makes second revoke not_found.
      await store.revokeUserSession(memberId, s1.id, new Date(clock.now.getTime() + 120_000));
      expect((await store.listSessions(memberId)).map(s => s.id)).toEqual([s2.id]);
      let twice: unknown;
      try {
        await store.revokeUserSession(memberId, s1.id, new Date(clock.now.getTime() + 180_000));
      } catch (e) {
        twice = e;
      }
      expect(isStoreError(twice, 'not_found')).toBe(true);
    } finally {
      db.close();
    }
  });

  test('HTTP listSessions and revokeSession enforce auth, idle/expiry exclusion, cross-origin and cookie clearing', async () => {
    const { db, store, service, app, clock, memberId } = await setup();
    try {
      // Unauthenticated requests are 401.
      expect((await req(app, 'GET', '/auth/sessions')).status).toBe(401);
      expect((await req(app, 'DELETE', `/auth/sessions/${MISSING}`)).status).toBe(401);

      // Create an older session (will become idle), a middle bearer session, and a newest cookie session.
      const idleLogin = await req(app, 'POST', '/auth/login', { body: { login: 'member@example.com', password: PASSWORD } });
      expect(idleLogin.status).toBe(200);
      const idleToken = (idleLogin.json.data as { token: string }).token;

      clock.advance(2 * 60_000);
      const midLogin = await req(app, 'POST', '/auth/login', { body: { login: 'member@example.com', password: PASSWORD } });
      expect(midLogin.status).toBe(200);
      const midToken = (midLogin.json.data as { token: string }).token;

      clock.advance(2 * 60_000);
      const cookieLogin = await req(app, 'POST', '/auth/login', {
        body: { login: 'member@example.com', password: PASSWORD, session: 'cookie' },
        headers: { 'sec-fetch-site': 'same-origin' },
      });
      expect(cookieLogin.status).toBe(200);
      const cookieHeader = cookieLogin.setCookies[0]!.split(';')[0]!;

      // Admin's session must never be visible or revocable by member.
      const adminLogin = await req(app, 'POST', '/auth/login', { body: { login: 'admin@example.com', password: PASSWORD } });
      const adminToken = (adminLogin.json.data as { token: string }).token;
      const adminListed = await req(app, 'GET', '/auth/sessions', { headers: { authorization: `Bearer ${adminToken}` } });
      expect(adminListed.status).toBe(200);
      const adminSessId = (adminListed.json.data as IdentitySession[])[0]!.id;

      // Advance 7m (now = 11m): idleToken idle 11m >= 10m; midToken idle 9m < 10m; cookie idle 7m < 10m.
      clock.advance(7 * 60_000);
      // Insert an explicitly expired session row (expiresAt === now).
      await store.createSession({
        userId: memberId,
        tokenHash: 'e'.repeat(64),
        createdAt: new Date(clock.now.getTime() - 60_000),
        expiresAt: clock.now,
      });

      const listed = await req(app, 'GET', '/auth/sessions', { headers: { cookie: cookieHeader } });
      expect(listed.status).toBe(200);
      const sessions = listed.json.data as (IdentitySession & { tokenHash?: string; token?: string })[];
      expect(sessions).toHaveLength(2);
      expect(sessions[0]!.current).toBe(true);
      expect(sessions[1]!.current).toBe(false);
      expect(sessions[0]!.lastSeenAt).toBeDefined();
      expect(sessions[1]!.lastSeenAt).toBeUndefined();
      for (const s of sessions) {
        expect(s.tokenHash).toBeUndefined();
        expect(s.token).toBeUndefined();
      }
      const cookieSessId = sessions[0]!.id;
      const midSessId = sessions[1]!.id;

      // Idle session itself is rejected 401.
      expect((await req(app, 'GET', '/auth/me', { headers: { authorization: `Bearer ${idleToken}` } })).status).toBe(401);

      // API key caller is refused 403 forbidden.
      const keyRes = await req(app, 'POST', '/auth/keys', { body: { name: 'ci' }, headers: { authorization: `Bearer ${midToken}` } });
      expect(keyRes.status).toBe(200);
      const apiKey = (keyRes.json.data as { token: string }).token;
      const keyList = await req(app, 'GET', '/auth/sessions', { headers: { authorization: `Bearer ${apiKey}` } });
      expect([keyList.status, keyList.json.code]).toEqual([403, 'forbidden']);
      const keyRev = await req(app, 'DELETE', `/auth/sessions/${midSessId}`, { headers: { authorization: `Bearer ${apiKey}` } });
      expect([keyRev.status, keyRev.json.code]).toEqual([403, 'forbidden']);

      // OAuth token principal is refused 403 forbidden.
      const oauthPrincipal: IdentityPrincipal = {
        id: memberId,
        login: 'member@example.com',
        name: 'Member',
        roles: [],
        permissions: [],
        sessionId: '',
        apiKeyId: '',
        oauthGrantId: 'grant-1',
        transport: 'bearer',
      };
      await expect(service.listSessions(oauthPrincipal)).rejects.toMatchObject({ status: 403, code: 'forbidden' });
      await expect(service.revokeSession(oauthPrincipal, midSessId)).rejects.toMatchObject({ status: 403, code: 'forbidden' });

      // Cross-origin cookie DELETE is refused 403 cross_origin and does not revoke.
      const cross = await req(app, 'DELETE', `/auth/sessions/${midSessId}`, {
        headers: { cookie: cookieHeader, origin: 'https://evil.example', 'sec-fetch-site': 'cross-site' },
      });
      expect([cross.status, cross.json.code]).toEqual([403, 'cross_origin']);
      expect((await req(app, 'GET', '/auth/me', { headers: { authorization: `Bearer ${midToken}` } })).status).toBe(200);

      // Another user's session, missing UUID, and invalid id are 404.
      expect((await req(app, 'DELETE', `/auth/sessions/${adminSessId}`, { headers: { cookie: cookieHeader, 'sec-fetch-site': 'same-origin' } })).status).toBe(404);
      expect((await req(app, 'GET', '/auth/me', { headers: { authorization: `Bearer ${adminToken}` } })).status).toBe(200);
      expect((await req(app, 'DELETE', `/auth/sessions/${MISSING}`, { headers: { cookie: cookieHeader, 'sec-fetch-site': 'same-origin' } })).status).toBe(404);
      expect((await req(app, 'DELETE', '/auth/sessions/not-a-uuid', { headers: { cookie: cookieHeader, 'sec-fetch-site': 'same-origin' } })).status).toBe(404);

      // Revoking another session returns true, does not clear cookie, invalidates that session.
      const revOther = await req(app, 'DELETE', `/auth/sessions/${midSessId}`, { headers: { cookie: cookieHeader, 'sec-fetch-site': 'same-origin' } });
      expect([revOther.status, revOther.json.data]).toEqual([200, true]);
      expect(revOther.setCookies).toEqual([]);
      expect((await req(app, 'GET', '/auth/me', { headers: { authorization: `Bearer ${midToken}` } })).status).toBe(401);
      expect((await req(app, 'DELETE', `/auth/sessions/${midSessId}`, { headers: { cookie: cookieHeader, 'sec-fetch-site': 'same-origin' } })).status).toBe(404);

      // Revoking current cookie session returns true AND clears the cookie.
      const revSelf = await req(app, 'DELETE', `/auth/sessions/${cookieSessId}`, { headers: { cookie: cookieHeader, 'sec-fetch-site': 'same-origin' } });
      expect([revSelf.status, revSelf.json.data]).toEqual([200, true]);
      expect(revSelf.setCookies).toHaveLength(1);
      expect(revSelf.setCookies[0]).toContain('Max-Age=0');
      expect((await req(app, 'GET', '/auth/me', { headers: { cookie: cookieHeader } })).status).toBe(401);

      // Bearer revoking current session returns true without Set-Cookie and invalidates token.
      const freshLogin = await req(app, 'POST', '/auth/login', { body: { login: 'member@example.com', password: PASSWORD } });
      const freshToken = (freshLogin.json.data as { token: string }).token;
      const freshList = await req(app, 'GET', '/auth/sessions', { headers: { authorization: `Bearer ${freshToken}` } });
      const freshId = (freshList.json.data as IdentitySession[])[0]!.id;
      const revBearer = await req(app, 'DELETE', `/auth/sessions/${freshId}`, { headers: { authorization: `Bearer ${freshToken}` } });
      expect([revBearer.status, revBearer.json.data]).toEqual([200, true]);
      expect(revBearer.setCookies).toEqual([]);
      expect((await req(app, 'GET', '/auth/me', { headers: { authorization: `Bearer ${freshToken}` } })).status).toBe(401);
    } finally {
      db.close();
    }
  });

  test('postgresIdentityStore emits valid $1..$N SQL and TIMESTAMPTZ params for listSessions and revokeUserSession', async () => {
    const queries: PgQueryConfig[] = [];
    const userUuid = '11111111-1111-4111-8111-111111111111';
    const sessUuid = '22222222-2222-4222-8222-222222222222';
    const createdAt = new Date('2026-10-08T12:00:00.000Z');
    const expiresAt = new Date('2026-10-08T13:00:00.000Z');
    const pool: PgPool = {
      async query(config: PgQueryConfig) {
        queries.push(config);
        if (config.text.startsWith('SELECT')) {
          return {
            rows: [
              {
                session_id: sessUuid,
                user_key: userUuid,
                created_at: createdAt,
                expires_at: expiresAt,
                last_seen_at: null,
                revoked_at: null,
              },
            ],
            rowCount: 1,
          };
        }
        return { rows: [], rowCount: 1 };
      },
      async connect() {
        throw new Error('unexpected transaction');
      },
    };
    const pgStore = postgresIdentityStore(pool, descriptor);
    const listed = await pgStore.listSessions(userUuid);
    expect(listed).toHaveLength(1);
    expect(listed[0]!.createdAt).toEqual(createdAt);
    expect(listed[0]!.lastSeenAt).toBeNull();
    expect(queries[0]!.text).toContain('WHERE s."user_id" = $1 AND s."revoked_at" IS NULL ORDER BY s."created_at" DESC, s."id" DESC');
    expect(queries[0]!.values).toEqual([userUuid]);

    const revokedAt = new Date('2026-10-08T12:30:00.000Z');
    await pgStore.revokeUserSession(userUuid, sessUuid, revokedAt);
    expect(queries[1]!.text).toBe('UPDATE "session" SET "revoked_at" = $1 WHERE "id" = $2 AND "user_id" = $3 AND "revoked_at" IS NULL');
    expect(queries[1]!.values).toEqual([revokedAt.toISOString(), sessUuid, userUuid]);
  });
});
