import { DurableObject } from 'cloudflare:workers';
import { Hono } from 'hono';
import type { SqlDatabase, SqlPreparedStatement, SqlResult, SqlValue } from '../../../../dist/d1.js';
import { IdentityService, d1IdentityStore, mountIdentityRoutes } from '../../../../dist/identity/index.js';

type Row = Record<string, unknown>;

const TX_CONTROL = /^\s*(BEGIN|COMMIT|END|ROLLBACK|SAVEPOINT|RELEASE)\b/iu;

const DDL = `
CREATE TABLE "user" (
  "id" TEXT DEFAULT (lower(hex(randomblob(4)) || '-' || hex(randomblob(2)) || '-4' || substr(hex(randomblob(2)), 2) || '-' || substr('89ab', 1 + (random() & 3), 1) || substr(hex(randomblob(2)), 2) || '-' || hex(randomblob(6)))) NOT NULL,
  "email" TEXT COLLATE NOCASE NOT NULL CHECK (length("email") <= 255),
  "display_name" TEXT NOT NULL CHECK (length("display_name") >= 2 AND length("display_name") <= 80),
  "created_at" TEXT DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')) NOT NULL,
  PRIMARY KEY ("id")
);
CREATE UNIQUE INDEX "user_email_key" ON "user" ("email");
CREATE TABLE "user_credential" (
  "id" TEXT DEFAULT (lower(hex(randomblob(4)) || '-' || hex(randomblob(2)) || '-4' || substr(hex(randomblob(2)), 2) || '-' || substr('89ab', 1 + (random() & 3), 1) || substr(hex(randomblob(2)), 2) || '-' || hex(randomblob(6)))) NOT NULL,
  "user_id" TEXT NOT NULL,
  "password_hash" TEXT NOT NULL,
  "password_changed_at" TEXT DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')) NOT NULL,
  "disabled_at" TEXT,
  "pending_at" TEXT,
  PRIMARY KEY ("id"),
  FOREIGN KEY ("user_id") REFERENCES "user" ("id") ON DELETE CASCADE
);
CREATE UNIQUE INDEX "user_credential_user_id_key" ON "user_credential" ("user_id");
CREATE TABLE "session" (
  "id" TEXT DEFAULT (lower(hex(randomblob(4)) || '-' || hex(randomblob(2)) || '-4' || substr(hex(randomblob(2)), 2) || '-' || substr('89ab', 1 + (random() & 3), 1) || substr(hex(randomblob(2)), 2) || '-' || hex(randomblob(6)))) NOT NULL,
  "user_id" TEXT NOT NULL,
  "token_hash" TEXT NOT NULL CHECK (length("token_hash") >= 64 AND length("token_hash") <= 64),
  "created_at" TEXT DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')) NOT NULL,
  "expires_at" TEXT DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')) NOT NULL,
  "last_seen_at" TEXT,
  "revoked_at" TEXT,
  PRIMARY KEY ("id"),
  FOREIGN KEY ("user_id") REFERENCES "user" ("id") ON DELETE CASCADE
);
CREATE UNIQUE INDEX "session_token_hash_key" ON "session" ("token_hash");
CREATE TABLE "user_api_key" (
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
);
CREATE UNIQUE INDEX "user_api_key_token_hash_key" ON "user_api_key" ("token_hash");
CREATE TABLE "role" (
  "id" TEXT DEFAULT (lower(hex(randomblob(4)) || '-' || hex(randomblob(2)) || '-4' || substr(hex(randomblob(2)), 2) || '-' || substr('89ab', 1 + (random() & 3), 1) || substr(hex(randomblob(2)), 2) || '-' || hex(randomblob(6)))) NOT NULL,
  "name" TEXT NOT NULL,
  "permissions" TEXT DEFAULT '[]' NOT NULL,
  PRIMARY KEY ("id")
);
CREATE UNIQUE INDEX "role_name_key" ON "role" ("name");
CREATE TABLE "user_role_grant" (
  "id" TEXT DEFAULT (lower(hex(randomblob(4)) || '-' || hex(randomblob(2)) || '-4' || substr(hex(randomblob(2)), 2) || '-' || substr('89ab', 1 + (random() & 3), 1) || substr(hex(randomblob(2)), 2) || '-' || hex(randomblob(6)))) NOT NULL,
  "user_id" TEXT NOT NULL,
  "role_id" TEXT NOT NULL,
  "granted_at" TEXT DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')) NOT NULL,
  PRIMARY KEY ("id"),
  FOREIGN KEY ("role_id") REFERENCES "role" ("id") ON DELETE CASCADE,
  FOREIGN KEY ("user_id") REFERENCES "user" ("id") ON DELETE CASCADE
);
CREATE UNIQUE INDEX "uq_user_role_grant_user_role" ON "user_role_grant" ("user_id", "role_id");
`;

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

export class Database extends DurableObject {
  query(sql: string, values: SqlValue[]): { rows: Row[]; changes: number } {
    if (TX_CONTROL.test(sql)) throw new Error(`D1_ERROR: transactions are not supported (${sql.trim()})`);
    const rows = this.ctx.storage.sql.exec(sql, ...(values as never[])).toArray() as Row[];
    const changes = Number((this.ctx.storage.sql.exec('SELECT changes() AS n').one() as { n: number }).n);
    return { rows, changes: /^\s*(INSERT|UPDATE|DELETE)\b/iu.test(sql) ? changes : 0 };
  }

  script(sql: string): number {
    for (const line of sql.split('\n')) {
      if (TX_CONTROL.test(line)) throw new Error(`D1_ERROR: transactions are not supported (${line.trim()})`);
    }
    return this.ctx.storage.sql.exec(sql).rowsWritten;
  }

  batch(statements: { sql: string; values: SqlValue[] }[]): { rows: Row[]; changes: number }[] {
    return this.ctx.storage.transactionSync(() => statements.map(({ sql, values }) => this.query(sql, values)));
  }
}

type StandInStatement = SqlPreparedStatement & { readonly sql: string; readonly values: SqlValue[] };

function d1Value(value: SqlValue): SqlValue {
  if (typeof value === 'boolean') return value ? 1 : 0;
  if (value instanceof Uint8Array) return value.slice().buffer;
  return value;
}

function resultOf<T>({ rows, changes }: { rows: Row[]; changes: number }): SqlResult<T> {
  return { results: rows as T[], success: true, meta: { duration: 0, changes, last_row_id: 0, changed_db: changes > 0 } };
}

function d1Over(object: DurableObjectStub<Database>): SqlDatabase {
  const statement = (sql: string, values: SqlValue[] = []): StandInStatement => {
    const all = async <T>(): Promise<SqlResult<T>> => resultOf<T>(await object.query(sql, values));
    return {
      sql,
      values,
      bind: (...bound: SqlValue[]) => statement(sql, bound.map(d1Value)),
      all,
      run: all,
      first: (async (column?: string) => {
        const row = (await all<Row>()).results[0];
        if (row === undefined) return null;
        return column === undefined ? row : row[column];
      }) as SqlPreparedStatement['first'],
      raw: (async () => (await all<Row>()).results.map(row => Object.values(row))) as SqlPreparedStatement['raw'],
    };
  };
  return {
    prepare: sql => statement(sql),
    batch: async <T>(statements: readonly SqlPreparedStatement[]) =>
      (await object.batch(statements.map(s => ({ sql: (s as StandInStatement).sql, values: (s as StandInStatement).values })))).map(result => resultOf<T>(result)),
    exec: async sql => ({ count: await object.script(sql), duration: 0 }),
  };
}

function assert(condition: unknown, message: string): asserts condition {
  if (!condition) throw new Error(`d1-identity assertion failed: ${message}`);
}

export default {
  async test(_ctrl: unknown, env: { DATABASE: DurableObjectNamespace<Database> }): Promise<void> {
    const stub = env.DATABASE.get(env.DATABASE.idFromName('identity-test'));
    await stub.script(DDL);
    const db = d1Over(stub);
    const store = d1IdentityStore(db, DESCRIPTOR);
    const service = new IdentityService({
      store,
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

    // First user registers and becomes administrator immediately.
    const first = await req('POST', '/auth/register', { login: 'ada@example.com', name: 'Ada', password: 'ada-long-password' });
    assert(first.status === 200, `first register status=${first.status} body=${JSON.stringify(first.json)}`);
    assert(first.json.data.pending === false, 'first user should not be pending');
    const adminToken = first.json.data.token as string;
    const me = await req('GET', '/auth/me', undefined, adminToken);
    assert(me.status === 200, `me status=${me.status}`);
    assert(
      JSON.stringify(me.json.data.roles.map((r: { name: string }) => r.name)) === JSON.stringify(['admin', 'member']),
      `unexpected roles: ${JSON.stringify(me.json.data.roles)}`
    );

    // Second user registers pending, cannot log in until approved.
    const second = await req('POST', '/auth/register', { login: 'bob@example.com', name: 'Bob', password: 'bob-long-password' });
    assert(second.status === 202, `second register status=${second.status}`);
    const bobId = second.json.data.user.id as string;
    const blocked = await req('POST', '/auth/login', { login: 'bob@example.com', password: 'bob-long-password' });
    assert(blocked.status === 403 && blocked.json.code === 'pending_approval', `pending login=${blocked.status}`);

    // Admin approves Bob, Bob signs in, creates and rotates an API key, then admin disables Bob.
    const approved = await req('POST', `/auth/admin/users/${bobId}/approve`, undefined, adminToken);
    assert(approved.status === 200 && approved.json.data.pending === false, `approve=${approved.status}`);
    const bobLogin = await req('POST', '/auth/login', { login: 'bob@example.com', password: 'bob-long-password' });
    assert(bobLogin.status === 200, `bob login=${bobLogin.status}`);
    const bobToken = bobLogin.json.data.token as string;

    const apiKey = await req('POST', '/auth/keys', { name: 'cli' }, bobToken);
    assert(apiKey.status === 200, `create api key=${apiKey.status} body=${JSON.stringify(apiKey.json)}`);
    const rotated = await req('POST', `/auth/keys/${apiKey.json.data.id}/rotate`, undefined, bobToken);
    assert(rotated.status === 200, `rotate api key=${rotated.status} body=${JSON.stringify(rotated.json)}`);
    const keyMe = await req('GET', '/auth/me', undefined, rotated.json.data.token as string);
    assert(keyMe.status === 200 && keyMe.json.data.user.id === bobId, `bob key me=${keyMe.status} body=${JSON.stringify(keyMe.json)}`);

    const disabled = await req('POST', `/auth/admin/users/${bobId}/disable`, undefined, adminToken);
    assert(disabled.status === 200, `disable=${disabled.status} body=${JSON.stringify(disabled.json)}`);
    const afterDisable = await req('GET', '/auth/me', undefined, bobToken);
    assert(afterDisable.status === 401, `bob session after disable=${afterDisable.status}`);
    const keyAfterDisable = await req('GET', '/auth/me', undefined, rotated.json.data.token as string);
    assert(keyAfterDisable.status === 401, `bob key after disable=${keyAfterDisable.status}`);
  },
};
