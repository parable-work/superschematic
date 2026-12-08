// Native workerd D1 + Secrets Store fixture (#1084): runs d1IdentityStore,
// IdentityService, mountIdentityRoutes, and stackEnvWithSecrets against
// workerd's built-in SQLite D1 (`d1_databases`) and Secrets Store
// (`secrets_store_secrets`) configured via wrangler.jsonc with no JS stand-ins.
import { Hono } from 'hono';
import { loadDatabase } from '../../../../dist/index.js';
import { binding, stackEnvWithSecrets, type WorkersEnv } from '../../../../dist/workers.js';
import { ping } from '../../../../dist/d1.js';
import { IdentityService, d1IdentityStore, mountIdentityRoutes } from '../../../../dist/identity/index.js';

const DDL_STATEMENTS = [
  `CREATE TABLE "user" (
    "id" TEXT DEFAULT (lower(hex(randomblob(4)) || '-' || hex(randomblob(2)) || '-4' || substr(hex(randomblob(2)), 2) || '-' || substr('89ab', 1 + (random() & 3), 1) || substr(hex(randomblob(2)), 2) || '-' || hex(randomblob(6)))) NOT NULL,
    "email" TEXT COLLATE NOCASE NOT NULL CHECK (length("email") <= 255),
    "display_name" TEXT NOT NULL CHECK (length("display_name") >= 2 AND length("display_name") <= 80),
    "created_at" TEXT DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')) NOT NULL,
    PRIMARY KEY ("id")
  )`,
  `CREATE UNIQUE INDEX "user_email_key" ON "user" ("email")`,
  `CREATE TABLE "user_credential" (
    "id" TEXT DEFAULT (lower(hex(randomblob(4)) || '-' || hex(randomblob(2)) || '-4' || substr(hex(randomblob(2)), 2) || '-' || substr('89ab', 1 + (random() & 3), 1) || substr(hex(randomblob(2)), 2) || '-' || hex(randomblob(6)))) NOT NULL,
    "user_id" TEXT NOT NULL,
    "password_hash" TEXT NOT NULL,
    "password_changed_at" TEXT DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')) NOT NULL,
    "disabled_at" TEXT,
    "pending_at" TEXT,
    PRIMARY KEY ("id"),
    FOREIGN KEY ("user_id") REFERENCES "user" ("id") ON DELETE CASCADE
  )`,
  `CREATE UNIQUE INDEX "user_credential_user_id_key" ON "user_credential" ("user_id")`,
  `CREATE TABLE "session" (
    "id" TEXT DEFAULT (lower(hex(randomblob(4)) || '-' || hex(randomblob(2)) || '-4' || substr(hex(randomblob(2)), 2) || '-' || substr('89ab', 1 + (random() & 3), 1) || substr(hex(randomblob(2)), 2) || '-' || hex(randomblob(6)))) NOT NULL,
    "user_id" TEXT NOT NULL,
    "token_hash" TEXT NOT NULL CHECK (length("token_hash") >= 64 AND length("token_hash") <= 64),
    "created_at" TEXT DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')) NOT NULL,
    "expires_at" TEXT DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')) NOT NULL,
    "last_seen_at" TEXT,
    "revoked_at" TEXT,
    PRIMARY KEY ("id"),
    FOREIGN KEY ("user_id") REFERENCES "user" ("id") ON DELETE CASCADE
  )`,
  `CREATE UNIQUE INDEX "session_token_hash_key" ON "session" ("token_hash")`,
  `CREATE TABLE "user_api_key" (
    "id" TEXT DEFAULT (lower(hex(randomblob(4)) || '-' || hex(randomblob(2)) || '-4' || substr(hex(randomblob(2)), 2) || '-' || substr('89ab', 1 + (random() & 3), 1) || substr(hex(randomblob(2)), 2) || '-' || hex(randomblob(6)))) NOT NULL,
    "user_id" TEXT NOT NULL,
    "name" TEXT NOT NULL CHECK (length("name") >= 1 AND length("name") <= 100),
    "token_hash" TEXT NOT NULL CHECK (length("token_hash") >= 64 AND length("token_hash") <= 64),
    "token_hint" TEXT,
    "permissions" TEXT,
    "allowed_origins" TEXT,
    "allowed_addresses" TEXT,
    "created_at" TEXT DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')) NOT NULL,
    "expires_at" TEXT DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')) NOT NULL,
    "last_used_at" TEXT,
    "revoked_at" TEXT,
    PRIMARY KEY ("id"),
    FOREIGN KEY ("user_id") REFERENCES "user" ("id") ON DELETE CASCADE
  )`,
  `CREATE UNIQUE INDEX "user_api_key_token_hash_key" ON "user_api_key" ("token_hash")`,
  `CREATE TABLE "role" (
    "id" TEXT DEFAULT (lower(hex(randomblob(4)) || '-' || hex(randomblob(2)) || '-4' || substr(hex(randomblob(2)), 2) || '-' || substr('89ab', 1 + (random() & 3), 1) || substr(hex(randomblob(2)), 2) || '-' || hex(randomblob(6)))) NOT NULL,
    "name" TEXT NOT NULL,
    "permissions" TEXT DEFAULT '[]' NOT NULL,
    PRIMARY KEY ("id")
  )`,
  `CREATE UNIQUE INDEX "role_name_key" ON "role" ("name")`,
  `CREATE TABLE "user_role_grant" (
    "id" TEXT DEFAULT (lower(hex(randomblob(4)) || '-' || hex(randomblob(2)) || '-4' || substr(hex(randomblob(2)), 2) || '-' || substr('89ab', 1 + (random() & 3), 1) || substr(hex(randomblob(2)), 2) || '-' || hex(randomblob(6)))) NOT NULL,
    "user_id" TEXT NOT NULL,
    "role_id" TEXT NOT NULL,
    "granted_at" TEXT DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')) NOT NULL,
    PRIMARY KEY ("id"),
    FOREIGN KEY ("role_id") REFERENCES "role" ("id") ON DELETE CASCADE,
    FOREIGN KEY ("user_id") REFERENCES "user" ("id") ON DELETE CASCADE
  )`,
  `CREATE UNIQUE INDEX "uq_user_role_grant_user_role" ON "user_role_grant" ("user_id", "role_id")`,
];

const DESCRIPTOR = {
  version: 1,
  user: { type: 'User', table: 'user', columns: { key: 'id', login: 'email', name: 'display_name' }, keyScalar: 'Identity.UUID', loginScalar: 'Contact.Email', nameScalar: 'Identity.Name' },
  session: { table: 'session', columns: { id: 'id', user: 'user_id', tokenHash: 'token_hash', createdAt: 'created_at', expiresAt: 'expires_at', lastSeenAt: 'last_seen_at', revokedAt: 'revoked_at' } },
  credential: { table: 'user_credential', columns: { id: 'id', user: 'user_id', passwordHash: 'password_hash', passwordChangedAt: 'password_changed_at', disabledAt: 'disabled_at', pendingAt: 'pending_at' } },
  apiKey: {
    table: 'user_api_key',
    columns: {
      id: 'id',
      user: 'user_id',
      name: 'name',
      tokenHash: 'token_hash',
      tokenHint: 'token_hint',
      permissions: 'permissions',
      allowedOrigins: 'allowed_origins',
      allowedAddresses: 'allowed_addresses',
      createdAt: 'created_at',
      expiresAt: 'expires_at',
      lastUsedAt: 'last_used_at',
      revokedAt: 'revoked_at',
    },
  },
  role: { type: 'Role', table: 'role', columns: { key: 'id', name: 'name', permissions: 'permissions' }, keyScalar: 'Identity.UUID' },
  roleGrant: { table: 'user_role_grant', columns: { id: 'id', user: 'user_id', role: 'role_id', grantedAt: 'granted_at' } },
};

function check(cond: unknown, msg: string): asserts cond {
  if (!cond) throw new Error(msg);
}

export default {
  async test(_controller: unknown, env: WorkersEnv): Promise<void> {
    // 1. Secrets Store secret read via stackEnvWithSecrets.
    const values = await stackEnvWithSecrets(env, ['APP_SECRET']);
    check(values.APP_SECRET === 'super-secret-value-1084', `unexpected secret value: ${values.APP_SECRET}`);

    // 2. Native workerd D1 binding resolved through loadDatabase + binding().
    const conn = loadDatabase('APP_DB_DATABASE', values);
    check('d1' in conn, `expected d1 connection, got ${JSON.stringify(conn)}`);
    const db = binding(env, conn.d1.binding, 'd1');
    await ping(db);

    await db.batch(DDL_STATEMENTS.map(sql => db.prepare(sql)));

    // 3. Full identity flow over native D1.
    const service = new IdentityService({
      store: d1IdentityStore(db, DESCRIPTOR),
      apiKeys: true,
      config: { password: { argon2: { memoryKiB: 64, iterations: 1, parallelism: 1 } } },
      registration: { approval: true, defaultRoles: ['member'], firstUser: { role: 'admin', permissions: ['identity', 'notes'] } },
    });
    const app = new Hono();
    mountIdentityRoutes(app, service, { sessions: { register: true }, administration: {} });

    const req = async (method: string, path: string, body?: unknown, token?: string) => {
      const headers: Record<string, string> = {};
      if (body !== undefined) headers['content-type'] = 'application/json';
      if (token) headers.authorization = `Bearer ${token}`;
      const res = await app.request(`https://app.example.com${path}`, {
        method,
        headers,
        ...(body !== undefined ? { body: JSON.stringify(body) } : {}),
      });
      const text = await res.text();
      return { status: res.status, json: (text.startsWith('{') ? JSON.parse(text) : { raw: text }) as Record<string, any> };
    };

    const reg = await req('POST', '/auth/register', { login: 'ada@example.test', password: 'correct-horse-battery-staple', name: 'Ada Lovelace' });
    check(reg.status === 200, `register status = ${reg.status}: ${JSON.stringify(reg.json)}`);
    const adminToken = reg.json.data.token as string;
    check(typeof adminToken === 'string' && adminToken.length > 10, `missing session token: ${JSON.stringify(reg.json)}`);

    const me = await req('GET', '/auth/me', undefined, adminToken);
    check(me.status === 200, `/auth/me status = ${me.status}`);
    check(me.json.data.user.login === 'ada@example.test', `unexpected user: ${JSON.stringify(me.json)}`);
    check(
      JSON.stringify(me.json.data.roles.map((r: { name: string }) => r.name)) === JSON.stringify(['admin', 'member']),
      `expected admin+member roles: ${JSON.stringify(me.json)}`
    );

    const createdKey = await req('POST', '/auth/keys', { name: 'ci-token' }, adminToken);
    check(createdKey.status === 200, `create api key status = ${createdKey.status}: ${JSON.stringify(createdKey.json)}`);
    const apiKeyToken = createdKey.json.data.token as string;
    check(typeof apiKeyToken === 'string' && apiKeyToken.length > 10, `missing api key token: ${JSON.stringify(createdKey.json)}`);

    const viaKey = await req('GET', '/auth/me', undefined, apiKeyToken);
    check(viaKey.status === 200 && viaKey.json.data.user.login === 'ada@example.test', `bearer /auth/me status = ${viaKey.status}`);
  },
};
