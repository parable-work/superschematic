import { backend } from 'superscalar/backend';
import { VALID_SCALARS } from 'superscalar/scalars';
import { parseIdentityDescriptor, type IdentityDescriptor } from './descriptor.js';
import { compileLoginRules, type LoginRuleCheck } from './loginrules.js';
import { SqlDirectoryStore } from './directorystore.js';
import { SqlOAuthStore } from './oauthstore.js';
import { SqlInvitationStore } from './invitationstore.js';
import { compareCodePoints } from './permissions.js';
import { quoteIdentifier as quote } from '../sql-text.js';
import { NoTenantError, currentTenant, isSystemBypass, normalizeTenantHost } from '../tenancy.js';
import { isHyphenatedUUID, uuidFromDb, uuidToDb, uuidValue } from '../uuid.js';
import {
  answersMembership,
  IdentityStoreError,
  type ApiKeyRecord,
  type IdentityStore,
  type LoginRecord,
  type NewApiKeyRow,
  type NewRoleProposal,
  type NewSession,
  type NewUser,
  type RoleProposalKind,
  type RoleProposalStatus,
  type SessionRecord,
  type ExternalSubject,
  type ExternalUserRecord,
  type StoredApiKey,
  type StoredRole,
  type StoredRoleProposal,
  type StoredSession,
  type StoredUser,
  type TenantMembership,
  type LoginIdentityTrust,
  type StoredLoginIdentity,
} from './store.js';

/*
The identity store over SQL, built from a schema's identity descriptor, in
the two dialects D50 names: Postgres (postgres.ts binds pg) and SQLite
(sqlite.ts binds node:sqlite and bun:sqlite). It writes the statements the
Go runtime's SQLStore writes. It quotes every name the descriptor gives,
finds a login by equality once the login scalar parses it, through
superscalar's binding, and leaves the case rule to the column (CITEXT,
TEXT COLLATE NOCASE). A key is in its scalar's wire form outside the store:
an Identity.UUID key is its base62 form, as the generated types write it,
and hyphenated in the database.

Each operation is a generator that yields its statements and receives
their results, which a dialect's runner drives: the SQLite runner
synchronously, a transaction and all, so no other work on the event loop
runs a statement inside it, and the Postgres runner one awaited statement
at a time, a transaction on a connection of its own. On SQLite a timestamp
is text in UTC to the millisecond (YYYY-MM-DDTHH:MM:SS.sssZ, the DDL's
strftime default) and a role's permissions a JSON array; on Postgres
permissions are TEXT[], read and written as JSON. An API key's permissions
are kept as a role's are, and null for every permission its user holds.
*/

export type SqlDialect = 'postgres' | 'sqlite';

/** A value bound to a placeholder. The store binds text and null alone. */
export type SqlParam = string | null;

/** A row a statement returned, keyed by column alias. */
export type SqlRow = Record<string, unknown>;

/** One statement of an operation: rows answers its rows, exec the number of rows it changed. */
export interface SqlStatement {
  readonly kind: 'rows' | 'exec';
  /** The statement, with ? placeholders. */
  readonly sql: string;
  readonly params: readonly SqlParam[];
}

/** The result of one statement inside a runner's atomic batch (D1). */
export interface SqlBatchResult {
  readonly rows: SqlRow[];
  readonly changes: number;
}

/** An operation: a generator yielding statements and receiving each one's result. */
export type SqlWork<T> = Generator<SqlStatement, T, unknown>;

/** Runs a store's operations in one dialect. */
export interface SqlRunner {
  /** Bind authentication's statements to one tenant transaction when needed. */
  withAuthentication?<T>(read: (runner: SqlRunner) => Promise<T>): Promise<T>;
  readonly dialect: SqlDialect;
  /** Drives work, in one transaction when transaction is true. */
  run<T>(work: () => SqlWork<T>, transaction: boolean): Promise<T>;
  /**
   * Runs statements in order in one atomic batch, without BEGIN/COMMIT
   * (D1, D92). Present only on runners whose database has no interactive
   * transactions; transactional store methods use this in place of
   * run(..., true).
   */
  batch?(statements: readonly SqlStatement[]): Promise<SqlBatchResult[]>;
}

export function* rows(sql: string, params: readonly SqlParam[] = []): SqlWork<SqlRow[]> {
  return (yield { kind: 'rows', sql, params }) as SqlRow[];
}

export function* exec(sql: string, params: readonly SqlParam[] = []): SqlWork<number> {
  return (yield { kind: 'exec', sql, params }) as number;
}

/** Drives an operation synchronously, each statement's failure thrown into it. */
export function driveSync<T>(work: SqlWork<T>, execute: (statement: SqlStatement) => unknown): T {
  let next = work.next();
  while (!next.done) {
    let result: unknown;
    let failure: { error: unknown } | undefined;
    try {
      result = execute(next.value);
    } catch (error) {
      failure = { error };
    }
    next = failure ? work.throw(failure.error) : work.next(result);
  }
  return next.value;
}

/** Drives an operation, awaiting each statement, each one's failure thrown into it. */
export async function driveAsync<T>(work: SqlWork<T>, execute: (statement: SqlStatement) => Promise<unknown>): Promise<T> {
  let next = work.next();
  while (!next.done) {
    let result: unknown;
    let failure: { error: unknown } | undefined;
    try {
      result = await execute(next.value);
    } catch (error) {
      failure = { error };
    }
    next = failure ? work.throw(failure.error) : work.next(result);
  }
  return next.value;
}

// Keys. A key of a scalar whose SQL type is UUID (Identity.UUID and
// Identity.UserID, as superscalar's metadata types them) is base62 on the
// wire and hyphenated in the database, converted by the runtime's one copy
// of the two forms (uuid.ts, D79); any other is the same text in both,
// parsed by its scalar on the way in when superscalar knows it.

const UUID_KEY_SCALARS = new Set(['Identity.UUID', 'Identity.UserID']);

/** The key of every table the loader adds, the API key table among them, AutoGenerate<Identity.UUID>. */
export const SESSION_KEY_SCALAR = 'Identity.UUID';

export class KeyCodec {
  private readonly uuid: boolean;
  private readonly known: boolean;

  constructor(private readonly scalar: string) {
    this.uuid = UUID_KEY_SCALARS.has(scalar);
    this.known = VALID_SCALARS.includes(scalar);
  }

  /** Whether keys of this scalar are hyphenated UUIDs in the database. */
  get isUuid(): boolean {
    return this.uuid;
  }

  /** A wire key's database form, or undefined for a value that is not a key of the scalar, which names no row. */
  toDB(key: string): string | undefined {
    if (this.uuid) {
      // A value that is no UUID names no row.
      return uuidValue(key) === undefined ? undefined : uuidToDb(key);
    }
    if (this.known) {
      try {
        return backend.parse(this.scalar, key);
      } catch {
        return undefined;
      }
    }
    return key === '' ? undefined : key;
  }

  /** A database key's wire form. */
  toWire(key: unknown): string {
    const text = String(key);
    if (this.uuid && isHyphenatedUUID(text)) return uuidFromDb(text);
    return text;
  }
}

// Timestamps.

/** A timestamp as a statement binds it: UTC to the millisecond, the text SQLite keeps and Postgres reads. */
export function timeParam(at: Date): string {
  return at.toISOString();
}

/** A timestamp a row holds: a Date (pg's own parse of TIMESTAMPTZ) or text in RFC 3339, Postgres's or SQLite's layout. */
export function timeOf(value: unknown): Date | null {
  if (value === null || value === undefined) return null;
  if (value instanceof Date) return value;
  const text = String(value);
  const m = /^(\d{4}-\d{2}-\d{2})[T ](\d{2}:\d{2}:\d{2})(\.\d+)?(Z|[+-]\d{2}(?::?\d{2})?)?$/u.exec(text);
  if (!m) throw new Error(`identity: cannot read ${JSON.stringify(text)} as a timestamp`);
  const fraction = m[3] ? m[3].slice(0, 4).padEnd(4, '0') : '';
  let zone = m[4] ?? 'Z';
  if (/^[+-]\d{2}$/u.test(zone)) zone += ':00';
  else if (/^[+-]\d{4}$/u.test(zone)) zone = `${zone.slice(0, 3)}:${zone.slice(3)}`;
  const date = new Date(`${m[1]}T${m[2]}${fraction}${zone}`);
  if (Number.isNaN(date.getTime())) throw new Error(`identity: cannot read ${JSON.stringify(text)} as a timestamp`);
  return date;
}

export function textOf(value: unknown): string {
  return value === null || value === undefined ? '' : String(value);
}

/** The quoted table and column names the statements use. */
interface Names {
  user: string;
  userKey: string;
  userLogin: string;
  userName: string;
  userGuest: string;
  session: string;
  sessionId: string;
  sessionUser: string;
  tokenHash: string;
  createdAt: string;
  expiresAt: string;
  lastSeenAt: string;
  revokedAt: string;
  credential: string;
  credentialUser: string;
  passwordHash: string;
  passwordChangedAt: string;
  disabledAt: string;
  pendingAt: string;
  role: string;
  roleKey: string;
  roleName: string;
  rolePermissions: string;
  grant: string;
  grantTenant: string;
  grantUser: string;
  grantRole: string;
  grantedAt: string;
  apiKey: string;
  apiKeyId: string;
  apiKeyUser: string;
  apiKeyName: string;
  apiKeyTokenHash: string;
  apiKeyTokenHint: string;
  apiKeyPermissions: string;
  apiKeyAllowedOrigins: string;
  apiKeyAllowedAddresses: string;
  apiKeyCreatedAt: string;
  apiKeyExpiresAt: string;
  apiKeyLastUsedAt: string;
  apiKeyRevokedAt: string;
  proposal: string;
  proposalTenant: string;
  proposalId: string;
  proposalKind: string;
  proposalStatus: string;
  proposalRole: string;
  proposalUser: string;
  proposalRoleName: string;
  proposalPermissions: string;
  proposalProposedBy: string;
  proposalProposedAt: string;
  proposalDecidedBy: string;
  proposalDecidedAt: string;
  identity: string;
  identityId: string;
  identityKind: string;
  identityAddress: string;
  identityPrincipalKind: string;
  identityPrincipal: string;
  identityTrust: string;
  identityVerifiedAt: string;
  identityCreatedAt: string;
  identityRevokedAt: string;
  identityLoginOwned: string;
  identityTenant: string;
  tenantTable: string;
  tenantKey: string;
  tenantHost: string;
  memberTable: string;
  memberId: string;
  memberTenant: string;
  memberUser: string;
  memberCreatedAt: string;
  memberRevokedAt: string;
  memberGuest: string;
  external: string;
  externalUser: string;
  externalIssuer: string;
  externalSubject: string;
  externalCreatedAt: string;
  externalLastSeenAt: string;
  externalRemovedAt: string;
}

/** A role read with the database key of a user who holds it. */
interface GrantedRole {
  user: string;
  role: StoredRole;
}

/** The identity store over a SqlRunner. postgresIdentityStore and sqliteIdentityStore build one. */
export class SqlIdentityStore implements IdentityStore {
  readonly descriptor: IdentityDescriptor;
  private readonly runner: SqlRunner;
  private readonly userKey: KeyCodec;
  private readonly roleKey: KeyCodec;
  private readonly sessionKey = new KeyCodec(SESSION_KEY_SCALAR);
  private readonly apiKeyKey = new KeyCodec(SESSION_KEY_SCALAR);
  private readonly proposalKey = new KeyCodec(SESSION_KEY_SCALAR);
  private readonly identityKey = new KeyCodec(SESSION_KEY_SCALAR);
  private readonly loginScalar: string;
  private readonly nameScalar: string;
  private readonly nameIsLogin: boolean;
  /** The login field's Validate rules (#1035): a login the store writes is held to them. */
  private readonly loginRule: LoginRuleCheck;
  private readonly t: Names;
  private readonly oauthStore: SqlOAuthStore | undefined;
  private readonly directoryStore: SqlDirectoryStore | undefined;
  private readonly invitationStore: SqlInvitationStore | undefined;

  constructor(runner: SqlRunner, descriptor: string | unknown) {
    if (runner.dialect !== 'postgres' && runner.dialect !== 'sqlite') {
      throw new Error(`identity: unknown dialect ${JSON.stringify(runner.dialect)} (postgres or sqlite)`);
    }
    const d = parseIdentityDescriptor(descriptor);
    if (!VALID_SCALARS.includes(d.user.loginScalar)) {
      throw new Error(`identity: the login scalar ${JSON.stringify(d.user.loginScalar)} is not one superscalar knows`);
    }
    this.descriptor = d;
    this.runner = runner;
    this.userKey = new KeyCodec(d.user.keyScalar);
    this.roleKey = new KeyCodec(d.role?.keyScalar ?? d.user.keyScalar);
    this.loginScalar = d.user.loginScalar;
    this.nameScalar = d.user.nameScalar;
    this.nameIsLogin = d.user.columns.name === d.user.columns.login;
    this.loginRule = compileLoginRules(d.user.loginRules);
    const { user: u, session: s, credential: c, apiKey: k, role: r, roleGrant: g, roleProposal: p, channelIdentity: ci, tenancy: tn, externalIdentity: ex } = d;
    this.t = {
      user: quote(u.table),
      userKey: quote(u.columns.key),
      userLogin: quote(u.columns.login),
      userName: quote(u.columns.name),
      userGuest: u.columns.guest ? quote(u.columns.guest) : '',
      session: quote(s.table),
      sessionId: quote(s.columns.id),
      sessionUser: quote(s.columns.user),
      tokenHash: quote(s.columns.tokenHash),
      createdAt: quote(s.columns.createdAt),
      expiresAt: quote(s.columns.expiresAt),
      lastSeenAt: quote(s.columns.lastSeenAt),
      revokedAt: quote(s.columns.revokedAt),
      credential: quote(c.table),
      credentialUser: quote(c.columns.user),
      passwordHash: quote(c.columns.passwordHash),
      passwordChangedAt: quote(c.columns.passwordChangedAt),
      disabledAt: quote(c.columns.disabledAt),
      pendingAt: quote(c.columns.pendingAt),
      role: r ? quote(r.table) : '',
      roleKey: r ? quote(r.columns.key) : '',
      roleName: r ? quote(r.columns.name) : '',
      rolePermissions: r ? quote(r.columns.permissions) : '',
      grant: g ? quote(g.table) : '',
      grantTenant: g?.columns.tenant ? quote(g.columns.tenant) : '',
      grantUser: g ? quote(g.columns.user) : '',
      grantRole: g ? quote(g.columns.role) : '',
      grantedAt: g ? quote(g.columns.grantedAt) : '',
      apiKey: k ? quote(k.table) : '',
      apiKeyId: k ? quote(k.columns.id) : '',
      apiKeyUser: k ? quote(k.columns.user) : '',
      apiKeyName: k ? quote(k.columns.name) : '',
      apiKeyTokenHash: k ? quote(k.columns.tokenHash) : '',
      apiKeyTokenHint: k?.columns.tokenHint ? quote(k.columns.tokenHint) : '',
      apiKeyPermissions: k ? quote(k.columns.permissions) : '',
      apiKeyAllowedOrigins: k?.columns.allowedOrigins ? quote(k.columns.allowedOrigins) : '',
      apiKeyAllowedAddresses: k?.columns.allowedAddresses ? quote(k.columns.allowedAddresses) : '',
      apiKeyCreatedAt: k ? quote(k.columns.createdAt) : '',
      apiKeyExpiresAt: k ? quote(k.columns.expiresAt) : '',
      apiKeyLastUsedAt: k ? quote(k.columns.lastUsedAt) : '',
      apiKeyRevokedAt: k ? quote(k.columns.revokedAt) : '',
      proposal: p ? quote(p.table) : '',
      proposalTenant: p?.columns.tenant ? quote(p.columns.tenant) : '',
      proposalId: p ? quote(p.columns.id) : '',
      proposalKind: p ? quote(p.columns.kind) : '',
      proposalStatus: p ? quote(p.columns.status) : '',
      proposalRole: p ? quote(p.columns.role) : '',
      proposalUser: p ? quote(p.columns.user) : '',
      proposalRoleName: p ? quote(p.columns.roleName) : '',
      proposalPermissions: p ? quote(p.columns.permissions) : '',
      proposalProposedBy: p ? quote(p.columns.proposedBy) : '',
      proposalProposedAt: p ? quote(p.columns.proposedAt) : '',
      proposalDecidedBy: p ? quote(p.columns.decidedBy) : '',
      proposalDecidedAt: p ? quote(p.columns.decidedAt) : '',
      identity: ci ? quote(ci.table) : '',
      identityId: ci ? quote(ci.columns.id) : '',
      identityKind: ci ? quote(ci.columns.kind) : '',
      identityAddress: ci ? quote(ci.columns.address) : '',
      identityPrincipalKind: ci ? quote(ci.columns.principalKind) : '',
      identityPrincipal: ci ? quote(ci.columns.principal) : '',
      identityTrust: ci ? quote(ci.columns.trust) : '',
      identityVerifiedAt: ci ? quote(ci.columns.verifiedAt) : '',
      identityCreatedAt: ci ? quote(ci.columns.createdAt) : '',
      identityRevokedAt: ci ? quote(ci.columns.revokedAt) : '',
      identityLoginOwned: ci?.columns.loginOwned ? quote(ci.columns.loginOwned) : '',
      identityTenant: ci?.columns.tenant ? quote(ci.columns.tenant) : '',
      tenantTable: tn ? quote(tn.tenantTable) : '',
      tenantKey: tn ? quote(tn.tenantKey) : '',
      tenantHost: tn?.hostColumn ? quote(tn.hostColumn) : '',
      memberTable: tn?.members ? quote(tn.members.table) : '',
      memberId: tn?.members ? quote(tn.members.columns.id) : '',
      memberTenant: tn?.members ? quote(tn.members.columns.tenant) : '',
      memberUser: tn?.members ? quote(tn.members.columns.user) : '',
      memberCreatedAt: tn?.members ? quote(tn.members.columns.createdAt) : '',
      memberRevokedAt: tn?.members ? quote(tn.members.columns.revokedAt) : '',
      memberGuest: tn?.members?.columns.guest ? quote(tn.members.columns.guest) : '',
      external: ex ? quote(ex.table) : '',
      externalUser: ex ? quote(ex.columns.user) : '',
      externalIssuer: ex ? quote(ex.columns.issuer) : '',
      externalSubject: ex ? quote(ex.columns.subject) : '',
      externalCreatedAt: ex ? quote(ex.columns.createdAt) : '',
      externalLastSeenAt: ex ? quote(ex.columns.lastSeenAt) : '',
      externalRemovedAt: ex?.columns.removedAt ? quote(ex.columns.removedAt) : '',
    };
    this.invitationStore = d.invitation ? new SqlInvitationStore(runner, { ...d, invitation: d.invitation }, this.userKey) : undefined;
    this.oauthStore = d.oauth ? new SqlOAuthStore(runner, d, this.userKey) : undefined;
    this.directoryStore = ex?.columns.removedAt
      ? new SqlDirectoryStore(runner, d, {
          userKey: this.userKey,
          nameIsLogin: this.nameIsLogin,
          parseLogin: login => this.parseLogin(login),
          parseNewLogin: login => this.parseNewLogin(login),
          parseName: name => this.parseName(name),
          loginChangeStatements: (key, oldLogin, login, trust, at) => this.loginChangeStatements(key, oldLogin, login, trust, at),
          loginIdentityStatement: (key, login, trust, at) => this.loginIdentityStatement(key, login, trust, at),
          revokeStatements: (key, at) => this.revokeStatements(key, at),
        })
      : undefined;
  }

  /** The store of the users and teams the issuer's directory keeps (#1323), or undefined for a descriptor of a project with none. */
  directory(): SqlDirectoryStore | undefined {
    return this.directoryStore;
  }

  /** The OAuth store over the descriptor's OAuth tables (#695), or undefined for a descriptor without them. */
  oauth(): SqlOAuthStore | undefined {
    return this.oauthStore;
  }

  /** The invitations a sign-in claims (#1360), or undefined for a descriptor with no @invitations table. */
  invitations(): SqlInvitationStore | undefined {
    return this.invitationStore;
  }

  get dialect(): SqlDialect {
    return this.runner.dialect;
  }

  withAuthentication<T>(read: (store: IdentityStore) => Promise<T>): Promise<T> {
    // A derived store may carry state or implement additional checks of its
    // own. Only bind the standard SQL store, and never mutate a shared runner.
    if (Object.getPrototypeOf(this) !== SqlIdentityStore.prototype || !this.runner.withAuthentication) return read(this);
    return this.runner.withAuthentication(runner => {
      if (runner === this.runner) return read(this);
      return read(Object.create(this, { runner: { value: runner } }) as SqlIdentityStore);
    });
  }

  private run<T>(work: () => SqlWork<T>, transaction = false): Promise<T> {
    return this.runner.run(work, transaction);
  }

  /** Resolves the active tenant id for tenant-scoped role grants, failing closed when missing (#923). */
  private activeGrantTenant(forWrite: boolean): string | undefined {
    if (this.t.grantTenant === '') return undefined;
    const tenant = currentTenant();
    if (tenant !== undefined) return tenant.tenantId;
    if (!forWrite && isSystemBypass()) return undefined;
    throw new NoTenantError('identity: tenant-scoped role grant requires an active TenantContext');
  }

  /**
   * The end of a WHERE that keeps a statement over the channel identity
   * table to the active tenant (#923), and its parameter: empty when the
   * table is no tenant's. A system bypass names no tenant to write a login's
   * row in, so it is refused as no tenant is.
   */
  private inIdentityTenant(): { sql: string; params: SqlParam[] } {
    if (this.t.identityTenant === '') return { sql: '', params: [] };
    const tenant = currentTenant();
    if (tenant === undefined) throw new NoTenantError("identity: a login's tenant-scoped channel identity requires an active TenantContext");
    return { sql: ` AND ${this.t.identityTenant} = ?`, params: [tenant.tenantId] };
  }

  /** Resolves the active tenant id for tenant-scoped role proposals, failing closed when missing (#923). */
  private activeProposalTenant(forWrite: boolean): string | undefined {
    if (this.t.proposalTenant === '') return undefined;
    const tenant = currentTenant();
    if (tenant !== undefined) return tenant.tenantId;
    if (!forWrite && isSystemBypass()) return undefined;
    throw new NoTenantError('identity: tenant-scoped role proposal requires an active TenantContext');
  }

  /** The login scalar's parse of login. */
  private parseLogin(login: string): string {
    try {
      return backend.parse(this.loginScalar, login);
    } catch (error) {
      throw new IdentityStoreError('invalid_login', `the login is not a ${this.loginScalar}: ${(error as Error).message}`, { cause: error });
    }
  }

  /**
   * parseLogin for a login the store is about to write, a new user's or a
   * changed one: the parse must also pass the login field's Validate rules
   * (#1035).
   */
  private parseNewLogin(login: string): string {
    const parsed = this.parseLogin(login);
    const reason = this.loginRule(parsed);
    if (reason !== null) throw new IdentityStoreError('invalid_login', reason, { cause: new Error(reason) });
    return parsed;
  }

  /**
   * The name scalar's parse of a display name the store is about to write.
   * The name column has its scalar's bounds; a name outside them is the
   * caller's, not a failed write.
   */
  private parseName(name: string): string {
    if (!VALID_SCALARS.includes(this.nameScalar)) return name;
    try {
      return backend.parse(this.nameScalar, name);
    } catch (error) {
      throw new IdentityStoreError('invalid_name', `the name is not a ${this.nameScalar}: ${(error as Error).message}`, { cause: error });
    }
  }

  /** Normalises a stored login for equality checks, falling back to trim/lowercase if a legacy row is non-conforming. */
  private normalizeStoredLogin(login: string): string {
    try {
      return backend.parse(this.loginScalar, login);
    } catch {
      return login.trim().toLowerCase();
    }
  }

  /** A boolean true literal in the runner's SQL dialect. */
  private boolTrue(): string {
    return this.dialect === 'postgres' ? 'TRUE' : '1';
  }

  private notFound(what: string): IdentityStoreError {
    return new IdentityStoreError('not_found', `${what} not found`);
  }

  private noRoles(): IdentityStoreError {
    return new IdentityStoreError('no_roles', 'the schema has no roles');
  }

  private noApiKeys(): IdentityStoreError {
    return new IdentityStoreError('no_api_keys', 'the schema has no API keys');
  }

  private noApiKeyBindings(): IdentityStoreError {
    return new IdentityStoreError('no_api_key_bindings', 'the API key table has no binding columns');
  }

  /** The expression that reads a role's permissions as a JSON array. */
  private permissionsRead(alias: string): string {
    return this.listRead(alias, this.t.rolePermissions);
  }

  /** The expression that reads a column of strings as a JSON array, and as null when the column is. */
  private listRead(alias: string, name: string): string {
    const column = alias === '' ? name : `${alias}.${name}`;
    return this.dialect === 'postgres' ? `array_to_json(${column})::text` : column;
  }

  /** The expression that writes a role's permissions, or an API key's, from a JSON array. */
  private permissionsWrite(): string {
    return this.dialect === 'postgres' ? 'ARRAY(SELECT e FROM json_array_elements_text(CAST(? AS json)) WITH ORDINALITY AS p(e, n) ORDER BY n)' : '?';
  }

  private *exists(table: string, column: string, key: string): SqlWork<boolean> {
    return (yield* rows(`SELECT 1 AS "one" FROM ${table} WHERE ${column} = ?`, [key])).length > 0;
  }

  /** Selects a user's key, login, name, disabledAt, pendingAt and password hash, the credential joined when there is one. */
  private userSelect(): string {
    const t = this.t;
    return (
      `SELECT u.${t.userKey} AS "user_key", u.${t.userLogin} AS "user_login", u.${t.userName} AS "user_name", ${this.guestRead()}` +
      `c.${t.disabledAt} AS "disabled_at", c.${t.pendingAt} AS "pending_at", c.${t.passwordHash} AS "password_hash" ` +
      `FROM ${t.user} u LEFT JOIN ${t.credential} c ON c.${t.credentialUser} = u.${t.userKey}`
    );
  }

  /** The user's guest flag beside a select's other columns of u (#1360), when the schema has one. */
  private guestRead(): string {
    return this.t.userGuest === '' ? '' : `u.${this.t.userGuest} AS "user_guest", `;
  }

  private loginRecordOf(row: SqlRow): LoginRecord {
    return {
      user: {
        id: this.userKey.toWire(row.user_key),
        login: textOf(row.user_login),
        name: textOf(row.user_name),
        disabled: row.disabled_at !== null && row.disabled_at !== undefined,
        pending: row.pending_at !== null && row.pending_at !== undefined,
        roles: [],
        ...guestOf(row),
      },
      passwordHash: textOf(row.password_hash),
    };
  }

  private *findUser(column: string, value: string): SqlWork<LoginRecord> {
    const found = yield* rows(`${this.userSelect()} WHERE u.${column} = ?`, [value]);
    if (found.length === 0) throw this.notFound('user');
    return this.loginRecordOf(found[0]!);
  }

  findLogin(login: string): Promise<LoginRecord> {
    let parsed: string;
    try {
      parsed = this.parseLogin(login);
    } catch (error) {
      return Promise.reject(error);
    }
    return this.run(() => this.findUser(this.t.userLogin, parsed));
  }

  findCredential(userId: string): Promise<LoginRecord> {
    const key = this.userKey.toDB(userId);
    if (key === undefined) return Promise.reject(this.notFound('user'));
    return this.run(() => this.findUser(this.t.userKey, key));
  }

  getUser(id: string): Promise<StoredUser> {
    const key = this.userKey.toDB(id);
    if (key === undefined) return Promise.reject(this.notFound('user'));
    const store = this;
    return this.run(function* () {
      const rec = yield* store.findUser(store.t.userKey, key);
      const roles = yield* store.rolesOfUser(key);
      return { ...rec.user, roles };
    });
  }

  listUsers(): Promise<StoredUser[]> {
    const store = this;
    const t = this.t;
    return this.run(function* () {
      const users = (yield* rows(store.userSelect())).map(row => ({ ...store.loginRecordOf(row).user, roles: [] as StoredRole[] }));
      if (store.hasRoles()) {
        const grantTenant = store.activeGrantTenant(false);
        const where = grantTenant !== undefined ? ` WHERE g.${t.grantTenant} = ?` : '';
        const params: SqlParam[] = grantTenant !== undefined ? [grantTenant] : [];
        const granted = yield* store.queryRoles(
          `SELECT g.${t.grantUser} AS "grant_user", r.${t.roleKey} AS "role_key", r.${t.roleName} AS "role_name", ${store.permissionsRead('r')} AS "role_permissions" ` +
            `FROM ${t.grant} g JOIN ${t.role} r ON r.${t.roleKey} = g.${t.grantRole}${where}`,
          params,
          true
        );
        const byUser = new Map<string, StoredRole[]>();
        for (const g of granted) {
          const held = byUser.get(g.user) ?? [];
          held.push(g.role);
          byUser.set(g.user, held);
        }
        for (const user of users) {
          const held = byUser.get(user.id);
          if (held) user.roles = sortRoles(held);
        }
      }
      return users.sort((a, b) => compareCodePoints(a.login, b.login));
    });
  }

  createUser(user: NewUser): Promise<StoredUser> {
    let login: string;
    try {
      login = this.parseNewLogin(user.login);
    } catch (error) {
      return Promise.reject(error);
    }
    const named = user.name !== '' && !this.nameIsLogin;
    let name = login;
    if (named) {
      try {
        name = this.parseName(user.name);
      } catch (error) {
        return Promise.reject(error);
      }
    }
    const roles = user.roles ?? [];
    if ((roles.length > 0 || user.first) && !this.hasRoles()) return Promise.reject(this.noRoles());
    if (user.external && !this.hasExternalIdentities()) return Promise.reject(this.noExternalIdentities());
    let grantTenant: string | undefined;
    if (roles.length > 0 || user.first) {
      try {
        grantTenant = this.activeGrantTenant(true);
      } catch (error) {
        return Promise.reject(error);
      }
    }
    const store = this;
    const t = this.t;
    let columns = t.userLogin;
    let values = '?';
    const params: SqlParam[] = [login];
    if (!this.nameIsLogin) {
      columns += `, ${t.userName}`;
      values += ', ?';
      params.push(name);
    }
    const guest = user.guest === true && t.userGuest !== '';
    if (guest) {
      columns += `, ${t.userGuest}`;
      values += `, ${this.boolTrue()}`;
    }
    if (this.runner.batch) {
      const created = this.createUserBatch(this.runner.batch.bind(this.runner), user, login, name, columns, values, params, roles, grantTenant);
      return guest ? created.then(made => ({ ...made, guest: true })) : created;
    }
    const create = (candidate: boolean) =>
      this.run(function* () {
        // Two first users at once make one administrator, as two
        // bootstraps do (D81). On Postgres the lock conflicts with itself
        // and with every write to the grants, so a second waits for the
        // first to commit and then finds its grant; a SQLite transaction
        // holds the database's one write lock from its BEGIN IMMEDIATE.
        if (candidate && store.dialect === 'postgres') yield* exec(`LOCK TABLE ${t.grant} IN SHARE ROW EXCLUSIVE MODE`);
        const inserted = yield* rows(
          `INSERT INTO ${t.user} (${columns}) VALUES (${values}) ON CONFLICT (${t.userLogin}) DO NOTHING RETURNING ${t.userKey} AS "user_key"`,
          params
        );
        if (inserted.length === 0) throw new IdentityStoreError('login_taken', 'the login is taken');
        const key = textOf(inserted[0]!.user_key);
        let pending = user.pending === true;
        yield* exec(
          `INSERT INTO ${t.credential} (${t.credentialUser}, ${t.passwordHash}, ${t.passwordChangedAt}, ${t.pendingAt}) VALUES (?, ?, ?, ?)`,
          [key, user.passwordHash, timeParam(user.at), pending ? timeParam(user.at) : null]
        );
        const identity = store.loginIdentityStatement(key, login, user.identityTrust ?? 'unverified', user.at);
        if (identity) yield* exec(identity.sql, identity.params);
        // The subject's row goes in with the user's: when another first
        // sign-in of the same person wrote it first, the transaction rolls
        // back and leaves the one user that one created.
        if (user.external) yield* store.insertExternalIdentity(key, user.external, user.at);
        const granted: { name: string; permissions: readonly string[] }[] = roles.map(role => ({ name: role, permissions: [] }));
        if (candidate && user.first && (yield* store.noGrant(grantTenant))) {
          if (pending) {
            yield* exec(`UPDATE ${t.credential} SET ${t.pendingAt} = NULL WHERE ${t.credentialUser} = ?`, [key]);
            pending = false;
          }
          granted.push({ name: user.first.role, permissions: user.first.permissions });
          const membership = store.administratorMembership(grantTenant, user.at, `u.${t.userKey} = ?`, [key]);
          if (membership) yield* exec(membership.sql, membership.params);
        }
        const held = yield* store.grantNewRoles(key, granted, user.at, grantTenant);
        return { id: store.userKey.toWire(key), login, name, disabled: false, pending, roles: held, ...(guest ? { guest: true } : {}) };
      }, true);
    // A grant seen now rules out the first administrator without the lock,
    // so only the registrations of an empty database take it.
    if (!user.first) return create(false);
    return this.run(() => this.noGrant(grantTenant)).then(create);
  }

  /**
   * Creates a user, their credential and any roles in one atomic D1 batch
   * (D92): no BEGIN/COMMIT is issued, and every conditional write checks
   * inside the batch so a duplicate login or a racing first-user registration
   * never commits partial state.
   */
  private async createUserBatch(
    batch: (statements: readonly SqlStatement[]) => Promise<SqlBatchResult[]>,
    user: NewUser,
    login: string,
    name: string,
    columns: string,
    values: string,
    params: readonly SqlParam[],
    roles: readonly string[],
    grantTenant?: string
  ): Promise<StoredUser> {
    const t = this.t;
    const atParam = timeParam(user.at);
    const pendingParam = user.pending === true ? atParam : null;
    const grantFilter = grantTenant !== undefined ? ` WHERE ${t.grantTenant} = ?` : '';
    const grantFilterParams: SqlParam[] = grantTenant !== undefined ? [grantTenant] : [];
    const grantCols = grantTenant !== undefined ? `${t.grantTenant}, ${t.grantUser}, ${t.grantRole}, ${t.grantedAt}` : `${t.grantUser}, ${t.grantRole}, ${t.grantedAt}`;
    const grantConflict = grantTenant !== undefined ? `${t.grantTenant}, ${t.grantUser}, ${t.grantRole}` : `${t.grantUser}, ${t.grantRole}`;
    if (this.userKey.isUuid) {
      const userKey = crypto.randomUUID();
      const stmts: SqlStatement[] = [
        {
          kind: 'rows',
          sql: `INSERT INTO ${t.user} (${t.userKey}, ${columns}) VALUES (?, ${values}) ON CONFLICT (${t.userLogin}) DO NOTHING RETURNING ${t.userKey} AS "user_key"`,
          params: [userKey, ...params],
        },
      ];
      if (user.first) {
        stmts.push({
          kind: 'rows',
          sql:
            `INSERT INTO ${t.credential} (${t.credentialUser}, ${t.passwordHash}, ${t.passwordChangedAt}, ${t.pendingAt}) ` +
            `SELECT ?, ?, ?, CASE WHEN NOT EXISTS (SELECT 1 FROM ${t.grant}${grantFilter}) THEN NULL ELSE ? END ` +
            `WHERE EXISTS (SELECT 1 FROM ${t.user} WHERE ${t.userKey} = ?) ` +
            `RETURNING ${t.pendingAt} AS "pending_at"`,
          params: [userKey, user.passwordHash, atParam, ...grantFilterParams, pendingParam, userKey],
        });
        stmts.push({
          kind: 'exec',
          sql:
            `INSERT INTO ${t.role} (${t.roleName}, ${t.rolePermissions}) ` +
            `SELECT ?, ? WHERE EXISTS (SELECT 1 FROM ${t.user} WHERE ${t.userKey} = ?) AND NOT EXISTS (SELECT 1 FROM ${t.grant}${grantFilter}) ` +
            `ON CONFLICT (${t.roleName}) DO NOTHING`,
          params: [user.first.role, JSON.stringify(user.first.permissions), userKey, ...grantFilterParams],
        });
        // Before the grant, which says there is an administrator.
        const membership = this.administratorMembership(grantTenant, user.at, `u.${t.userKey} = ? AND NOT EXISTS (SELECT 1 FROM ${t.grant}${grantFilter})`, [
          userKey,
          ...grantFilterParams,
        ]);
        if (membership) stmts.push(membership);
        stmts.push({
          kind: 'exec',
          sql:
            `INSERT INTO ${t.grant} (${grantCols}) ` +
            `SELECT ${grantTenant !== undefined ? '?, ' : ''}?, r.${t.roleKey}, ? FROM ${t.role} r ` +
            `WHERE r.${t.roleName} = ? AND EXISTS (SELECT 1 FROM ${t.user} WHERE ${t.userKey} = ?) AND NOT EXISTS (SELECT 1 FROM ${t.grant}${grantFilter}) ` +
            `ON CONFLICT (${grantConflict}) DO NOTHING`,
          params: [...grantFilterParams, userKey, atParam, user.first.role, userKey, ...grantFilterParams],
        });
      } else {
        stmts.push({
          kind: 'exec',
          sql:
            `INSERT INTO ${t.credential} (${t.credentialUser}, ${t.passwordHash}, ${t.passwordChangedAt}, ${t.pendingAt}) ` +
            `SELECT ?, ?, ?, ? WHERE EXISTS (SELECT 1 FROM ${t.user} WHERE ${t.userKey} = ?)`,
          params: [userKey, user.passwordHash, atParam, pendingParam, userKey],
        });
      }
      // The login's email identity (#815), written only when the user row
      // was, as every statement after the first is.
      const identity = this.loginIdentityStatement(userKey, login, user.identityTrust ?? 'unverified', user.at, userKey);
      if (identity) stmts.push(identity);
      if (user.external) {
        // A subject another first sign-in wrote first breaks the unique
        // index here, which rolls the whole batch back.
        stmts.push({
          kind: 'exec',
          sql:
            `INSERT INTO ${t.external} (${t.externalUser}, ${t.externalIssuer}, ${t.externalSubject}, ${t.externalCreatedAt}, ${t.externalLastSeenAt}) ` +
            `SELECT ?, ?, ?, ?, ? WHERE EXISTS (SELECT 1 FROM ${t.user} WHERE ${t.userKey} = ?)`,
          params: [userKey, user.external.issuer, user.external.subject, atParam, atParam, userKey],
        });
      }
      for (const roleName of roles) {
        stmts.push({
          kind: 'exec',
          sql:
            `INSERT INTO ${t.role} (${t.roleName}, ${t.rolePermissions}) ` +
            `SELECT ?, ? WHERE EXISTS (SELECT 1 FROM ${t.user} WHERE ${t.userKey} = ?) ` +
            `ON CONFLICT (${t.roleName}) DO NOTHING`,
          params: [roleName, '[]', userKey],
        });
        stmts.push({
          kind: 'exec',
          sql:
            `INSERT INTO ${t.grant} (${grantCols}) ` +
            `SELECT ${grantTenant !== undefined ? '?, ' : ''}?, r.${t.roleKey}, ? FROM ${t.role} r ` +
            `WHERE r.${t.roleName} = ? AND EXISTS (SELECT 1 FROM ${t.user} WHERE ${t.userKey} = ?) ` +
            `ON CONFLICT (${grantConflict}) DO NOTHING`,
          params: [...grantFilterParams, userKey, atParam, roleName, userKey],
        });
      }
      const readsRoles = roles.length > 0 || user.first !== undefined;
      if (readsRoles) {
        stmts.push({
          kind: 'rows',
          sql:
            `SELECT r.${t.roleKey} AS "role_key", r.${t.roleName} AS "role_name", ${this.permissionsRead('r')} AS "role_permissions" ` +
            `FROM ${t.grant} g JOIN ${t.role} r ON r.${t.roleKey} = g.${t.grantRole} WHERE ${grantTenant !== undefined ? `g.${t.grantTenant} = ? AND ` : ''}g.${t.grantUser} = ?`,
          params: [...grantFilterParams, userKey],
        });
      }
      let results: SqlBatchResult[];
      try {
        results = await batch(stmts);
      } catch (error) {
        throw await this.externalConflict(error, user.external);
      }
      if (results[0]!.rows.length === 0) throw new IdentityStoreError('login_taken', 'the login is taken');
      const key = textOf(results[0]!.rows[0]!.user_key);
      const pending = user.first ? results[1]!.rows[0]?.pending_at !== null && results[1]!.rows[0]?.pending_at !== undefined : user.pending === true;
      const held = readsRoles ? sortRoles(results[results.length - 1]!.rows.map(row => this.roleOfRow(row))) : [];
      return { id: this.userKey.toWire(key), login, name, disabled: false, pending, roles: held };
    }
    // Non-UUID user key (e.g. database-generated integer or custom text): let
    // the UNIQUE index on login abort the batch on conflict so nothing else
    // writes, and look up the newly inserted user by login inside the same batch.
    const stmts: SqlStatement[] = [
      {
        kind: 'rows',
        sql: `INSERT INTO ${t.user} (${columns}) VALUES (${values}) RETURNING ${t.userKey} AS "user_key"`,
        params,
      },
    ];
    if (user.first) {
      stmts.push({
        kind: 'rows',
        sql:
          `INSERT INTO ${t.credential} (${t.credentialUser}, ${t.passwordHash}, ${t.passwordChangedAt}, ${t.pendingAt}) ` +
          `SELECT u.${t.userKey}, ?, ?, CASE WHEN NOT EXISTS (SELECT 1 FROM ${t.grant}${grantFilter}) THEN NULL ELSE ? END ` +
          `FROM ${t.user} u WHERE u.${t.userLogin} = ? ` +
          `RETURNING ${t.pendingAt} AS "pending_at"`,
        params: [user.passwordHash, atParam, ...grantFilterParams, pendingParam, login],
      });
      stmts.push({
        kind: 'exec',
        sql:
          `INSERT INTO ${t.role} (${t.roleName}, ${t.rolePermissions}) ` +
          `SELECT ?, ? WHERE NOT EXISTS (SELECT 1 FROM ${t.grant}${grantFilter}) ` +
          `ON CONFLICT (${t.roleName}) DO NOTHING`,
        params: [user.first.role, JSON.stringify(user.first.permissions), ...grantFilterParams],
      });
      // Before the grant, which says there is an administrator.
      const membership = this.administratorMembership(grantTenant, user.at, `u.${t.userLogin} = ? AND NOT EXISTS (SELECT 1 FROM ${t.grant}${grantFilter})`, [
        login,
        ...grantFilterParams,
      ]);
      if (membership) stmts.push(membership);
      stmts.push({
        kind: 'exec',
        sql:
          `INSERT INTO ${t.grant} (${grantCols}) ` +
          `SELECT ${grantTenant !== undefined ? '?, ' : ''}u.${t.userKey}, r.${t.roleKey}, ? FROM ${t.user} u JOIN ${t.role} r ON r.${t.roleName} = ? ` +
          `WHERE u.${t.userLogin} = ? AND NOT EXISTS (SELECT 1 FROM ${t.grant}${grantFilter}) ` +
          `ON CONFLICT (${grantConflict}) DO NOTHING`,
        params: [...grantFilterParams, atParam, user.first.role, login, ...grantFilterParams],
      });
    } else {
      stmts.push({
        kind: 'exec',
        sql:
          `INSERT INTO ${t.credential} (${t.credentialUser}, ${t.passwordHash}, ${t.passwordChangedAt}, ${t.pendingAt}) ` +
          `SELECT u.${t.userKey}, ?, ?, ? FROM ${t.user} u WHERE u.${t.userLogin} = ?`,
        params: [user.passwordHash, atParam, pendingParam, login],
      });
    }
    if (user.external) {
      stmts.push({
        kind: 'exec',
        sql:
          `INSERT INTO ${t.external} (${t.externalUser}, ${t.externalIssuer}, ${t.externalSubject}, ${t.externalCreatedAt}, ${t.externalLastSeenAt}) ` +
          `SELECT u.${t.userKey}, ?, ?, ?, ? FROM ${t.user} u WHERE u.${t.userLogin} = ?`,
        params: [user.external.issuer, user.external.subject, atParam, atParam, login],
      });
    }
    for (const roleName of roles) {
      stmts.push({
        kind: 'exec',
        sql: `INSERT INTO ${t.role} (${t.roleName}, ${t.rolePermissions}) VALUES (?, ?) ON CONFLICT (${t.roleName}) DO NOTHING`,
        params: [roleName, '[]'],
      });
      stmts.push({
        kind: 'exec',
        sql:
          `INSERT INTO ${t.grant} (${grantCols}) ` +
          `SELECT ${grantTenant !== undefined ? '?, ' : ''}u.${t.userKey}, r.${t.roleKey}, ? FROM ${t.user} u JOIN ${t.role} r ON r.${t.roleName} = ? ` +
          `WHERE u.${t.userLogin} = ? ON CONFLICT (${grantConflict}) DO NOTHING`,
        params: [...grantFilterParams, atParam, roleName, login],
      });
    }
    const readsRoles = roles.length > 0 || user.first !== undefined;
    if (readsRoles) {
      stmts.push({
        kind: 'rows',
        sql:
          `SELECT r.${t.roleKey} AS "role_key", r.${t.roleName} AS "role_name", ${this.permissionsRead('r')} AS "role_permissions" ` +
          `FROM ${t.grant} g JOIN ${t.role} r ON r.${t.roleKey} = g.${t.grantRole} JOIN ${t.user} u ON u.${t.userKey} = g.${t.grantUser} WHERE ${grantTenant !== undefined ? `g.${t.grantTenant} = ? AND ` : ''}u.${t.userLogin} = ?`,
        params: [...grantFilterParams, login],
      });
    }
    let results: SqlBatchResult[];
    try {
      results = await batch(stmts);
    } catch (error) {
      if (isUniqueConstraintError(error) && (await this.run(() => this.exists(t.user, t.userLogin, login)))) {
        throw new IdentityStoreError('login_taken', 'the login is taken', { cause: error });
      }
      throw await this.externalConflict(error, user.external);
    }
    const key = textOf(results[0]!.rows[0]!.user_key);
    const pending = user.first ? results[1]!.rows[0]?.pending_at !== null && results[1]!.rows[0]?.pending_at !== undefined : user.pending === true;
    const held = readsRoles ? sortRoles(results[results.length - 1]!.rows.map(row => this.roleOfRow(row))) : [];
    return { id: this.userKey.toWire(key), login, name, disabled: false, pending, roles: held };
  }

  hasExternalIdentities(): boolean {
    return this.descriptor.externalIdentity !== undefined;
  }

  private noExternalIdentities(): IdentityStoreError {
    return new IdentityStoreError('no_external_identities', 'the descriptor names no external identity table');
  }

  private externalTaken(cause?: unknown): IdentityStoreError {
    return new IdentityStoreError('external_identity_taken', "the issuer's subject is another user's, or the user signs in as another subject of the issuer", { cause });
  }

  /** Writes the row of a subject that signs in as the user with the database key key, inside a transaction. */
  private *insertExternalIdentity(key: string, external: ExternalSubject, at: Date): SqlWork<void> {
    const t = this.t;
    const written = yield* rows(
      `INSERT INTO ${t.external} (${t.externalUser}, ${t.externalIssuer}, ${t.externalSubject}, ${t.externalCreatedAt}, ${t.externalLastSeenAt}) VALUES (?, ?, ?, ?, ?) ` +
        `ON CONFLICT (${t.externalIssuer}, ${t.externalSubject}) DO NOTHING RETURNING ${t.externalSubject} AS "subject"`,
      [key, external.issuer, external.subject, timeParam(at), timeParam(at)]
    );
    if (written.length === 0) throw this.externalTaken();
  }

  /** What a batch that failed with error is refused as: external_identity_taken when the subject has a row now, else error itself. */
  private async externalConflict(error: unknown, external: ExternalSubject | undefined): Promise<unknown> {
    if (!external || !isUniqueConstraintError(error)) return error;
    const t = this.t;
    const found = await this.run(() =>
      rows(`SELECT 1 AS "one" FROM ${t.external} WHERE ${t.externalIssuer} = ? AND ${t.externalSubject} = ?`, [external.issuer, external.subject])
    );
    return found.length > 0 ? this.externalTaken(error) : error;
  }

  findExternalUser(external: ExternalSubject): Promise<ExternalUserRecord> {
    if (!this.hasExternalIdentities()) return Promise.reject(this.noExternalIdentities());
    const store = this;
    const t = this.t;
    return this.run(function* () {
      const found = yield* rows(
        `SELECT x.${t.externalUser} AS "user_key", x.${t.externalLastSeenAt} AS "last_seen_at", u.${t.userLogin} AS "user_login", u.${t.userName} AS "user_name", ${store.guestRead()}` +
          // Someone who left the directory signs in as nobody (#1323).
          `${t.externalRemovedAt === '' ? `c.${t.disabledAt}` : `COALESCE(x.${t.externalRemovedAt}, c.${t.disabledAt})`} AS "disabled_at", c.${t.pendingAt} AS "pending_at" ` +
          `FROM ${t.external} x JOIN ${t.user} u ON u.${t.userKey} = x.${t.externalUser} ` +
          `LEFT JOIN ${t.credential} c ON c.${t.credentialUser} = x.${t.externalUser} ` +
          `WHERE x.${t.externalIssuer} = ? AND x.${t.externalSubject} = ?`,
        [external.issuer, external.subject]
      );
      if (found.length === 0) throw store.notFound('user');
      const row = found[0]!;
      return { user: store.loginRecordOf(row).user, lastSeenAt: timeOf(row.last_seen_at) };
    });
  }

  linkExternalIdentity(login: string, external: ExternalSubject, at: Date): Promise<void> {
    if (!this.hasExternalIdentities()) return Promise.reject(this.noExternalIdentities());
    let parsed: string;
    try {
      parsed = this.parseLogin(login);
    } catch (error) {
      return Promise.reject(error);
    }
    const store = this;
    const t = this.t;
    if (this.runner.batch) {
      // One statement, which D1 runs alone: the user, the check that they
      // sign in as no other subject of the issuer, and the row.
      return this.run(function* () {
        const written = yield* rows(
          `INSERT INTO ${t.external} (${t.externalUser}, ${t.externalIssuer}, ${t.externalSubject}, ${t.externalCreatedAt}, ${t.externalLastSeenAt}) ` +
            `SELECT u.${t.userKey}, ?, ?, ?, ? FROM ${t.user} u WHERE u.${t.userLogin} = ? ` +
            `AND NOT EXISTS (SELECT 1 FROM ${t.external} x WHERE x.${t.externalUser} = u.${t.userKey} AND x.${t.externalIssuer} = ?) ` +
            `ON CONFLICT (${t.externalIssuer}, ${t.externalSubject}) DO NOTHING RETURNING ${t.externalSubject} AS "subject"`,
          [external.issuer, external.subject, timeParam(at), timeParam(at), parsed, external.issuer]
        );
        if (written.length > 0) return;
        if (!(yield* store.exists(t.user, t.userLogin, parsed))) throw store.notFound('user');
        throw store.externalTaken();
      });
    }
    return this.run(function* () {
      // The lock makes a second link of the same user wait and then find
      // the first's row; a SQLite transaction holds the database's one
      // write lock from its BEGIN IMMEDIATE.
      const found = yield* rows(
        `SELECT ${t.userKey} AS "user_key" FROM ${t.user} WHERE ${t.userLogin} = ?${store.dialect === 'postgres' ? ' FOR UPDATE' : ''}`,
        [parsed]
      );
      if (found.length === 0) throw store.notFound('user');
      const key = textOf(found[0]!.user_key);
      const linked = yield* rows(`SELECT 1 AS "one" FROM ${t.external} WHERE ${t.externalUser} = ? AND ${t.externalIssuer} = ?`, [key, external.issuer]);
      if (linked.length > 0) throw store.externalTaken();
      yield* store.insertExternalIdentity(key, external, at);
    }, true);
  }

  touchExternalIdentity(external: ExternalSubject, at: Date, staleBefore: Date): Promise<void> {
    if (!this.hasExternalIdentities()) return Promise.reject(this.noExternalIdentities());
    const t = this.t;
    return this.run(function* () {
      yield* exec(
        `UPDATE ${t.external} SET ${t.externalLastSeenAt} = ? WHERE ${t.externalIssuer} = ? AND ${t.externalSubject} = ? AND (${t.externalLastSeenAt} IS NULL OR ${t.externalLastSeenAt} < ?)`,
        [timeParam(at), external.issuer, external.subject, timeParam(staleBefore)]
      );
    });
  }

  renameUser(userId: string, name: string): Promise<string> {
    const key = this.userKey.toDB(userId);
    if (key === undefined) return Promise.reject(this.notFound('user'));
    let parsed = name;
    if (!this.nameIsLogin) {
      try {
        parsed = this.parseName(name);
      } catch (error) {
        return Promise.reject(error);
      }
    }
    const store = this;
    const t = this.t;
    return this.run(function* () {
      if (store.nameIsLogin) return (yield* store.findUser(t.userKey, key)).user.name;
      const written = yield* rows(`UPDATE ${t.user} SET ${t.userName} = ? WHERE ${t.userKey} = ? RETURNING ${t.userKey} AS "user_key"`, [parsed, key]);
      if (written.length === 0) throw store.notFound('user');
      return parsed;
    });
  }

  /** Whether no role grant exists. */
  private *noGrant(grantTenant?: string): SqlWork<boolean> {
    if (grantTenant !== undefined) {
      return (yield* rows(`SELECT 1 AS "one" FROM ${this.t.grant} WHERE ${this.t.grantTenant} = ? LIMIT 1`, [grantTenant])).length === 0;
    }
    return (yield* rows(`SELECT 1 AS "one" FROM ${this.t.grant} LIMIT 1`)).length === 0;
  }

  /**
   * The insert that makes the first administrator a member of tenant, no
   * guest, or null in a schema without a @tenantMembers table: every request
   * of someone who is no member is refused. A membership they have already
   * stays as it is. where picks the user's row u, and params bind it.
   */
  private administratorMembership(tenant: string | undefined, at: Date, where: string, params: readonly SqlParam[]): SqlStatement | null {
    const t = this.t;
    if (tenant === undefined || t.memberTable === '') return null;
    // Postgres does not type a value that is only selected.
    const createdAt = this.runner.dialect === 'postgres' ? 'CAST(? AS TIMESTAMPTZ)' : '?';
    return {
      kind: 'exec',
      sql:
        `INSERT INTO ${t.memberTable} (${t.memberTenant}, ${t.memberUser}, ${t.memberCreatedAt}) ` +
        `SELECT tn.${t.tenantKey}, u.${t.userKey}, ${createdAt} FROM ${t.tenantTable} tn CROSS JOIN ${t.user} u ` +
        `WHERE tn.${t.tenantKey} = ? AND ${where} ON CONFLICT DO NOTHING`,
      params: [timeParam(at), tenant, ...params],
    };
  }

  /** Grants the user with the database key user each role, creating the ones no role has the name of, and returns the roles by name. */
  private *grantNewRoles(user: string, roles: readonly { name: string; permissions: readonly string[] }[], at: Date, grantTenant?: string): SqlWork<StoredRole[]> {
    const t = this.t;
    const held: StoredRole[] = [];
    for (const role of roles) {
      yield* exec(
        `INSERT INTO ${t.role} (${t.roleName}, ${t.rolePermissions}) VALUES (?, ${this.permissionsWrite()}) ON CONFLICT (${t.roleName}) DO NOTHING`,
        [role.name, JSON.stringify(role.permissions)]
      );
      const found = yield* this.queryRoles(`${this.roleSelect()} WHERE r.${t.roleName} = ?`, [role.name], false);
      if (found.length === 0) throw new Error(`identity: role ${role.name} is missing once created`);
      const stored = found[0]!.role;
      if (grantTenant !== undefined) {
        yield* exec(
          `INSERT INTO ${t.grant} (${t.grantTenant}, ${t.grantUser}, ${t.grantRole}, ${t.grantedAt}) VALUES (?, ?, ?, ?) ON CONFLICT (${t.grantTenant}, ${t.grantUser}, ${t.grantRole}) DO NOTHING`,
          [grantTenant, user, this.roleKey.toDB(stored.id)!, timeParam(at)]
        );
      } else {
        yield* exec(
          `INSERT INTO ${t.grant} (${t.grantUser}, ${t.grantRole}, ${t.grantedAt}) VALUES (?, ?, ?) ON CONFLICT (${t.grantUser}, ${t.grantRole}) DO NOTHING`,
          [user, this.roleKey.toDB(stored.id)!, timeParam(at)]
        );
      }
      if (!held.some(r => r.name === stored.name)) held.push(stored);
    }
    return sortRoles(held);
  }

  approveUser(userId: string): Promise<void> {
    const key = this.userKey.toDB(userId);
    if (key === undefined) return Promise.reject(this.notFound('user'));
    const store = this;
    const t = this.t;
    if (this.runner.batch) {
      const batch = this.runner.batch.bind(this.runner);
      return batch([
        { kind: 'rows', sql: `SELECT 1 AS "one" FROM ${t.user} WHERE ${t.userKey} = ?`, params: [key] },
        { kind: 'exec', sql: `UPDATE ${t.credential} SET ${t.pendingAt} = NULL WHERE ${t.credentialUser} = ? AND ${t.pendingAt} IS NOT NULL`, params: [key] },
      ]).then(([found, updated]) => {
        if (found!.rows.length === 0) throw store.notFound('user');
        if (updated!.changes === 0) throw new IdentityStoreError('not_pending', 'the user is not pending');
      });
    }
    return this.run(function* () {
      if (!(yield* store.exists(t.user, t.userKey, key))) throw store.notFound('user');
      const changed = yield* exec(`UPDATE ${t.credential} SET ${t.pendingAt} = NULL WHERE ${t.credentialUser} = ? AND ${t.pendingAt} IS NOT NULL`, [key]);
      if (changed === 0) throw new IdentityStoreError('not_pending', 'the user is not pending');
    }, true);
  }

  setPassword(userId: string, passwordHash: string, at: Date, keepSession: string): Promise<void> {
    const key = this.userKey.toDB(userId);
    if (key === undefined) return Promise.reject(this.notFound('user'));
    let keep = '';
    if (keepSession !== '') {
      const k = this.sessionKey.toDB(keepSession);
      if (k === undefined) return Promise.reject(this.notFound('session'));
      keep = k;
    }
    const store = this;
    const t = this.t;
    if (this.runner.batch) {
      const batch = this.runner.batch.bind(this.runner);
      const atParam = timeParam(at);
      return batch([
        { kind: 'rows', sql: `SELECT 1 AS "one" FROM ${t.user} WHERE ${t.userKey} = ?`, params: [key] },
        {
          kind: 'exec',
          sql:
            `INSERT INTO ${t.credential} (${t.credentialUser}, ${t.passwordHash}, ${t.passwordChangedAt}) ` +
            `SELECT ?, ?, ? WHERE EXISTS (SELECT 1 FROM ${t.user} WHERE ${t.userKey} = ?)` +
            ` ON CONFLICT (${t.credentialUser}) DO UPDATE SET ${t.passwordHash} = excluded.${t.passwordHash}, ${t.passwordChangedAt} = excluded.${t.passwordChangedAt}`,
          params: [key, passwordHash, atParam, key],
        },
        this.revokeSessionsStatement(key, keep, at),
      ]).then(([found]) => {
        if (found!.rows.length === 0) throw store.notFound('user');
      });
    }
    return this.run(function* () {
      if (!(yield* store.exists(t.user, t.userKey, key))) throw store.notFound('user');
      yield* exec(
        `INSERT INTO ${t.credential} (${t.credentialUser}, ${t.passwordHash}, ${t.passwordChangedAt}) VALUES (?, ?, ?)` +
          ` ON CONFLICT (${t.credentialUser}) DO UPDATE SET ${t.passwordHash} = excluded.${t.passwordHash}, ${t.passwordChangedAt} = excluded.${t.passwordChangedAt}`,
        [key, passwordHash, timeParam(at)]
      );
      yield* store.revokeSessionsOf(key, keep, at);
    }, true);
  }

  rehashPassword(userId: string, oldHash: string, newHash: string): Promise<void> {
    const key = this.userKey.toDB(userId);
    if (key === undefined) return Promise.reject(this.notFound('user'));
    const t = this.t;
    return this.run(function* () {
      yield* exec(`UPDATE ${t.credential} SET ${t.passwordHash} = ? WHERE ${t.credentialUser} = ? AND ${t.passwordHash} = ?`, [newHash, key, oldHash]);
    });
  }

  setDisabled(userId: string, disabled: boolean, at: Date): Promise<void> {
    const key = this.userKey.toDB(userId);
    if (key === undefined) return Promise.reject(this.notFound('user'));
    const store = this;
    const t = this.t;
    if (this.runner.batch) {
      const batch = this.runner.batch.bind(this.runner);
      if (!disabled) {
        return batch([
          { kind: 'rows', sql: `SELECT 1 AS "one" FROM ${t.user} WHERE ${t.userKey} = ?`, params: [key] },
          { kind: 'exec', sql: `UPDATE ${t.credential} SET ${t.disabledAt} = NULL WHERE ${t.credentialUser} = ?`, params: [key] },
        ]).then(([found]) => {
          if (found!.rows.length === 0) throw store.notFound('user');
        });
      }
      const atParam = timeParam(at);
      const stmts: SqlStatement[] = [
        { kind: 'rows', sql: `SELECT 1 AS "one" FROM ${t.user} WHERE ${t.userKey} = ?`, params: [key] },
        {
          kind: 'exec',
          sql:
            `INSERT INTO ${t.credential} (${t.credentialUser}, ${t.passwordHash}, ${t.passwordChangedAt}, ${t.disabledAt}) ` +
            `SELECT ?, '', ?, ? WHERE EXISTS (SELECT 1 FROM ${t.user} WHERE ${t.userKey} = ?)` +
            ` ON CONFLICT (${t.credentialUser}) DO UPDATE SET ${t.disabledAt} = excluded.${t.disabledAt}`,
          params: [key, atParam, atParam, key],
        },
        ...this.revokeStatements(key, at),
      ];
      return batch(stmts).then(([found]) => {
        if (found!.rows.length === 0) throw store.notFound('user');
      });
    }
    return this.run(function* () {
      if (!(yield* store.exists(t.user, t.userKey, key))) throw store.notFound('user');
      if (!disabled) {
        yield* exec(`UPDATE ${t.credential} SET ${t.disabledAt} = NULL WHERE ${t.credentialUser} = ?`, [key]);
        return;
      }
      // A user without a credential gets one with no password, which
      // matches none, so the user still reads as disabled.
      yield* exec(
        `INSERT INTO ${t.credential} (${t.credentialUser}, ${t.passwordHash}, ${t.passwordChangedAt}, ${t.disabledAt}) VALUES (?, '', ?, ?)` +
          ` ON CONFLICT (${t.credentialUser}) DO UPDATE SET ${t.disabledAt} = excluded.${t.disabledAt}`,
        [key, timeParam(at), timeParam(at)]
      );
      for (const statement of store.revokeStatements(key, at)) yield* exec(statement.sql, statement.params);
    }, true);
  }

  /** The statements that revoke what a disabled user, with the database key key, signs in with: their sessions, API keys and OAuth grants. */
  private revokeStatements(key: string, at: Date): SqlStatement[] {
    const t = this.t;
    const stmts = [this.revokeSessionsStatement(key, '', at)];
    if (this.hasApiKeys()) {
      stmts.push({
        kind: 'exec',
        sql: `UPDATE ${t.apiKey} SET ${t.apiKeyRevokedAt} = ? WHERE ${t.apiKeyUser} = ? AND ${t.apiKeyRevokedAt} IS NULL`,
        params: [timeParam(at), key],
      });
    }
    if (this.oauthStore) stmts.push(...this.oauthStore.revokeUserGrantsStatements(key, at));
    return stmts;
  }

  createSession(session: NewSession): Promise<StoredSession> {
    const key = this.userKey.toDB(session.userId);
    if (key === undefined) return Promise.reject(this.notFound('user'));
    const store = this;
    const t = this.t;
    return this.run(function* () {
      const inserted = yield* rows(
        `INSERT INTO ${t.session} (${t.sessionUser}, ${t.tokenHash}, ${t.createdAt}, ${t.expiresAt}) VALUES (?, ?, ?, ?) RETURNING ${t.sessionId} AS "session_id"`,
        [key, session.tokenHash, timeParam(session.createdAt), timeParam(session.expiresAt)]
      );
      return {
        id: store.sessionKey.toWire(inserted[0]!.session_id),
        userId: session.userId,
        createdAt: session.createdAt,
        expiresAt: session.expiresAt,
        lastSeenAt: null,
        revokedAt: null,
      };
    });
  }

  findSession(tokenHash: string): Promise<SessionRecord> {
    const store = this;
    const t = this.t;
    return this.run(function* () {
      const found = yield* rows(
        `SELECT s.${t.sessionId} AS "session_id", s.${t.sessionUser} AS "user_key", s.${t.createdAt} AS "created_at", s.${t.expiresAt} AS "expires_at", ` +
          `s.${t.lastSeenAt} AS "last_seen_at", s.${t.revokedAt} AS "revoked_at", u.${t.userLogin} AS "user_login", u.${t.userName} AS "user_name", ${store.guestRead()}` +
          `c.${t.disabledAt} AS "disabled_at", c.${t.pendingAt} AS "pending_at" ` +
          `FROM ${t.session} s JOIN ${t.user} u ON u.${t.userKey} = s.${t.sessionUser} ` +
          `LEFT JOIN ${t.credential} c ON c.${t.credentialUser} = s.${t.sessionUser} ` +
          `WHERE s.${t.tokenHash} = ?`,
        [tokenHash]
      );
      if (found.length === 0) throw store.notFound('session');
      const row = found[0]!;
      const userId = store.userKey.toWire(row.user_key);
      return {
        session: {
          id: store.sessionKey.toWire(row.session_id),
          userId,
          createdAt: timeOf(row.created_at)!,
          expiresAt: timeOf(row.expires_at)!,
          lastSeenAt: timeOf(row.last_seen_at),
          revokedAt: timeOf(row.revoked_at),
        },
        user: {
          id: userId,
          login: textOf(row.user_login),
          name: textOf(row.user_name),
          disabled: row.disabled_at !== null && row.disabled_at !== undefined,
          pending: row.pending_at !== null && row.pending_at !== undefined,
          roles: [],
          ...guestOf(row),
        },
      };
    });
  }

  touchSession(sessionId: string, at: Date, staleBefore: Date): Promise<void> {
    const id = this.sessionKey.toDB(sessionId);
    if (id === undefined) return Promise.reject(this.notFound('session'));
    const t = this.t;
    return this.run(function* () {
      yield* exec(`UPDATE ${t.session} SET ${t.lastSeenAt} = ? WHERE ${t.sessionId} = ? AND (${t.lastSeenAt} IS NULL OR ${t.lastSeenAt} < ?)`, [
        timeParam(at),
        id,
        timeParam(staleBefore),
      ]);
    });
  }

  revokeSession(sessionId: string, at: Date): Promise<void> {
    const id = this.sessionKey.toDB(sessionId);
    if (id === undefined) return Promise.reject(this.notFound('session'));
    const t = this.t;
    return this.run(function* () {
      yield* exec(`UPDATE ${t.session} SET ${t.revokedAt} = ? WHERE ${t.sessionId} = ? AND ${t.revokedAt} IS NULL`, [timeParam(at), id]);
    });
  }

  listSessions(userId: string): Promise<StoredSession[]> {
    const user = this.userKey.toDB(userId);
    if (user === undefined) return Promise.reject(this.notFound('user'));
    const store = this;
    const t = this.t;
    return this.run(function* () {
      const found = yield* rows(
        `SELECT s.${t.sessionId} AS "session_id", s.${t.sessionUser} AS "user_key", s.${t.createdAt} AS "created_at", ` +
          `s.${t.expiresAt} AS "expires_at", s.${t.lastSeenAt} AS "last_seen_at", s.${t.revokedAt} AS "revoked_at" ` +
          `FROM ${t.session} s WHERE s.${t.sessionUser} = ? AND s.${t.revokedAt} IS NULL ` +
          `ORDER BY s.${t.createdAt} DESC, s.${t.sessionId} DESC`,
        [user]
      );
      return found.map(row => ({
        id: store.sessionKey.toWire(row.session_id),
        userId: store.userKey.toWire(row.user_key),
        createdAt: timeOf(row.created_at)!,
        expiresAt: timeOf(row.expires_at)!,
        lastSeenAt: timeOf(row.last_seen_at),
        revokedAt: timeOf(row.revoked_at),
      }));
    });
  }

  revokeUserSession(userId: string, sessionId: string, at: Date): Promise<void> {
    const user = this.userKey.toDB(userId);
    if (user === undefined) return Promise.reject(this.notFound('user'));
    const id = this.sessionKey.toDB(sessionId);
    if (id === undefined) return Promise.reject(this.notFound('session'));
    const store = this;
    const t = this.t;
    return this.run(function* () {
      const changed = yield* exec(
        `UPDATE ${t.session} SET ${t.revokedAt} = ? WHERE ${t.sessionId} = ? AND ${t.sessionUser} = ? AND ${t.revokedAt} IS NULL`,
        [timeParam(at), id, user]
      );
      if (changed === 0) throw store.notFound('session');
    });
  }

  revokeUserSessions(userId: string, exceptSession: string, at: Date): Promise<void> {
    const key = this.userKey.toDB(userId);
    if (key === undefined) return Promise.reject(this.notFound('user'));
    let keep = '';
    if (exceptSession !== '') {
      const k = this.sessionKey.toDB(exceptSession);
      if (k === undefined) return Promise.reject(this.notFound('session'));
      keep = k;
    }
    const store = this;
    return this.run(function* () {
      yield* store.revokeSessionsOf(key, keep, at);
    });
  }

  /** The statement that revokes the live sessions of the user with the database key key, but keep. */
  private revokeSessionsStatement(key: string, keep: string, at: Date): SqlStatement {
    const t = this.t;
    let sql = `UPDATE ${t.session} SET ${t.revokedAt} = ? WHERE ${t.sessionUser} = ? AND ${t.revokedAt} IS NULL`;
    const params: SqlParam[] = [timeParam(at), key];
    if (keep !== '') {
      sql += ` AND ${t.sessionId} <> ?`;
      params.push(keep);
    }
    return { kind: 'exec', sql, params };
  }

  /** Revokes the live sessions of the user with the database key key, but the session with the database key keep. */
  private *revokeSessionsOf(key: string, keep: string, at: Date): SqlWork<void> {
    const stmt = this.revokeSessionsStatement(key, keep, at);
    yield* exec(stmt.sql, stmt.params);
  }

  hasApiKeys(): boolean {
    return this.descriptor.apiKey !== undefined;
  }

  hasLoginIdentities(): boolean {
    return this.descriptor.channelIdentity !== undefined;
  }

  /**
   * The insert of the login's email identity for the user with the database
   * key key (#815), or undefined when the descriptor names no channel
   * identity table or the login is not an email address. An entered row is
   * verified as it is written, as the notifier's addIdentity writes one.
   * A tenant's table takes the row in the active tenant (#923).
   * With guard, the row is written only when a user row has that key, as
   * a D1 batch's statements after the user's insert are.
   */
  private loginIdentityStatement(key: string, login: string, trust: LoginIdentityTrust, at: Date, guard?: string): SqlStatement | undefined {
    const t = this.t;
    const address = loginAddress(login);
    if (t.identity === '' || address === undefined) return undefined;
    const { cols, vals, params } = this.loginIdentityRow(key, address, trust, at);
    return {
      kind: 'exec',
      sql:
        `INSERT INTO ${t.identity} (${cols.join(', ')}) ` +
        // Postgres types a VALUES list's parameters by the columns; a D1
        // batch, SQLite alone, guards the row with a SELECT.
        (guard === undefined ? `VALUES (${vals.join(', ')})` : `SELECT ${vals.join(', ')} WHERE EXISTS (SELECT 1 FROM ${t.user} WHERE ${t.userKey} = ?)`),
      params: [...params, ...(guard === undefined ? [] : [guard])],
    };
  }

  /** The columns of a login's email identity, and what an insert gives each. */
  private loginIdentityRow(key: string, address: string, trust: LoginIdentityTrust, at: Date): { cols: string[]; vals: string[]; params: SqlParam[] } {
    const t = this.t;
    const cols = [t.identityKind, t.identityAddress, t.identityPrincipalKind, t.identityPrincipal, t.identityTrust, t.identityVerifiedAt, t.identityCreatedAt];
    const params: SqlParam[] = ['email', address, 'user', key, trust, trust === 'entered' ? timeParam(at) : null, timeParam(at)];
    if (t.identityTenant !== '') {
      cols.push(t.identityTenant);
      params.push(...this.inIdentityTenant().params);
    }
    const vals = cols.map(() => '?');
    if (t.identityLoginOwned !== '') {
      cols.push(t.identityLoginOwned);
      vals.push(this.boolTrue());
    }
    return { cols, vals, params };
  }

  loginIdentity(userId: string, trust: LoginIdentityTrust, at: Date): Promise<StoredLoginIdentity | null> {
    if (!this.hasLoginIdentities()) return Promise.resolve(null);
    const key = this.userKey.toDB(userId);
    if (key === undefined) return Promise.reject(this.notFound('user'));
    const store = this;
    const t = this.t;
    if (this.runner.batch) {
      return this.loginIdentityBatch(this.runner.batch.bind(this.runner), key, trust, at);
    }
    return this.run(function* () {
      const rec = yield* store.findUser(t.userKey, key);
      const address = loginAddress(rec.user.login);
      if (address === undefined) return null;
      const inTenant = store.inIdentityTenant();
      if (t.identityLoginOwned !== '') {
        yield* exec(
          `UPDATE ${t.identity} SET ${t.identityRevokedAt} = ? ` +
            `WHERE ${t.identityPrincipal} = ? AND ${t.identityKind} = ? AND ${t.identityLoginOwned} = ${store.boolTrue()} AND ${t.identityAddress} <> ? AND ${t.identityRevokedAt} IS NULL${inTenant.sql}`,
          [timeParam(at), key, 'email', address, ...inTenant.params]
        );
      }
      const select =
        `SELECT ${t.identityId} AS "identity_id", ${t.identityTrust} AS "identity_trust" FROM ${t.identity} ` +
        `WHERE ${t.identityKind} = ? AND ${t.identityAddress} = ? AND ${t.identityPrincipal} = ? AND ${t.identityRevokedAt} IS NULL${inTenant.sql} ` +
        `ORDER BY ${t.identityCreatedAt}, ${t.identityId} LIMIT 1`;
      let found = yield* rows(select, ['email', address, key, ...inTenant.params]);
      if (found.length === 0) {
        const insert = store.loginIdentityStatement(key, rec.user.login, trust, at)!;
        yield* exec(insert.sql, insert.params);
        found = yield* rows(select, ['email', address, key, ...inTenant.params]);
      }
      const row = found[0]!;
      return { id: store.identityKey.toWire(row.identity_id), address, trust: textOf(row.identity_trust) };
    }, true);
  }

  private async loginIdentityBatch(
    batch: (statements: readonly SqlStatement[]) => Promise<SqlBatchResult[]>,
    key: string,
    trust: LoginIdentityTrust,
    at: Date
  ): Promise<StoredLoginIdentity | null> {
    const t = this.t;
    const rec = await this.run(() => this.findUser(t.userKey, key));
    const address = loginAddress(rec.user.login);
    if (address === undefined) return null;
    const atParam = timeParam(at);
    const inTenant = this.inIdentityTenant();
    const stmts: SqlStatement[] = [];
    if (t.identityLoginOwned !== '') {
      stmts.push({
        kind: 'exec',
        sql:
          `UPDATE ${t.identity} SET ${t.identityRevokedAt} = ? ` +
          `WHERE ${t.identityPrincipal} = ? AND ${t.identityKind} = ? AND ${t.identityLoginOwned} = ${this.boolTrue()} AND ${t.identityAddress} <> ? AND ${t.identityRevokedAt} IS NULL${inTenant.sql}`,
        params: [atParam, key, 'email', address, ...inTenant.params],
      });
    }
    const { cols, vals, params } = this.loginIdentityRow(key, address, trust, at);
    stmts.push({
      kind: 'exec',
      sql:
        `INSERT INTO ${t.identity} (${cols.join(', ')}) ` +
        `SELECT ${vals.join(', ')} ` +
        `WHERE NOT EXISTS (SELECT 1 FROM ${t.identity} WHERE ${t.identityKind} = ? AND ${t.identityAddress} = ? AND ${t.identityPrincipal} = ? AND ${t.identityRevokedAt} IS NULL${inTenant.sql})`,
      params: [...params, 'email', address, key, ...inTenant.params],
    });
    const selectIdx = stmts.length;
    stmts.push({
      kind: 'rows',
      sql:
        `SELECT ${t.identityId} AS "identity_id", ${t.identityTrust} AS "identity_trust" FROM ${t.identity} ` +
        `WHERE ${t.identityKind} = ? AND ${t.identityAddress} = ? AND ${t.identityPrincipal} = ? AND ${t.identityRevokedAt} IS NULL${inTenant.sql} ` +
        `ORDER BY ${t.identityCreatedAt}, ${t.identityId} LIMIT 1`,
      params: ['email', address, key, ...inTenant.params],
    });
    const results = await batch(stmts);
    const row = results[selectIdx]!.rows[0]!;
    return { id: this.identityKey.toWire(row.identity_id), address, trust: textOf(row.identity_trust) };
  }

  changeLogin(userId: string, newLogin: string, trust: LoginIdentityTrust, at: Date): Promise<StoredUser> {
    let parsed: string;
    try {
      parsed = this.parseNewLogin(newLogin);
    } catch (error) {
      return Promise.reject(error);
    }
    const key = this.userKey.toDB(userId);
    if (key === undefined) return Promise.reject(this.notFound('user'));
    const newAddress = loginAddress(parsed);
    if (this.runner.batch) {
      return this.changeLoginBatch(this.runner.batch.bind(this.runner), key, parsed, newAddress, trust, at);
    }
    const store = this;
    const t = this.t;
    return this.run(function* () {
      const rec = yield* store.findUser(t.userKey, key);
      const oldNormalized = store.normalizeStoredLogin(rec.user.login);
      if (parsed === oldNormalized) {
        const roles = yield* store.rolesOfUser(key);
        return { ...rec.user, roles };
      }
      const taken = yield* rows(`SELECT 1 AS "one" FROM ${t.user} WHERE ${t.userLogin} = ? AND ${t.userKey} <> ?`, [parsed, key]);
      if (taken.length > 0) throw new IdentityStoreError('login_taken', 'the login is taken');
      try {
        yield* exec(`UPDATE ${t.user} SET ${t.userLogin} = ? WHERE ${t.userKey} = ?`, [parsed, key]);
      } catch (error) {
        if (isUniqueConstraintError(error)) {
          throw new IdentityStoreError('login_taken', 'the login is taken', { cause: error });
        }
        throw error;
      }
      for (const statement of yield* store.loginChangeStatements(key, rec.user.login, parsed, trust, at)) {
        yield* exec(statement.sql, statement.params);
      }
      const updated = yield* store.findUser(t.userKey, key);
      const roles = yield* store.rolesOfUser(key);
      return { ...updated.user, roles };
    }, true);
  }

  /**
   * The statements that follow a login's change from oldLogin to login on
   * the email identities of the user with the database key key (#815): the
   * old address's is revoked, and the new one's written when they have none.
   */
  private *loginChangeStatements(key: string, oldLogin: string, login: string, trust: LoginIdentityTrust, at: Date): SqlWork<SqlStatement[]> {
    const t = this.t;
    const newAddress = loginAddress(login);
    if (!this.hasLoginIdentities() || newAddress === undefined) return [];
    const inTenant = this.inIdentityTenant();
    const stmts: SqlStatement[] = [];
    const oldAddress = loginAddress(oldLogin);
    const owned = t.identityLoginOwned === '' ? undefined : `${t.identityLoginOwned} = ${this.boolTrue()}`;
    const old = oldAddress === undefined ? undefined : `${t.identityAddress} = ?`;
    if (owned !== undefined || old !== undefined) {
      stmts.push({
        kind: 'exec',
        sql:
          `UPDATE ${t.identity} SET ${t.identityRevokedAt} = ? ` +
          `WHERE ${t.identityPrincipal} = ? AND ${t.identityKind} = ? AND ${t.identityRevokedAt} IS NULL ` +
          `AND ${t.identityAddress} <> ? AND ${owned !== undefined && old !== undefined ? `(${owned} OR ${old})` : (owned ?? old)}${inTenant.sql}`,
        params: [timeParam(at), key, 'email', newAddress, ...(oldAddress === undefined ? [] : [oldAddress]), ...inTenant.params],
      });
    }
    const existing = yield* rows(
      `SELECT ${t.identityId} AS "identity_id" FROM ${t.identity} ` +
        `WHERE ${t.identityKind} = ? AND ${t.identityAddress} = ? AND ${t.identityPrincipal} = ? AND ${t.identityRevokedAt} IS NULL${inTenant.sql} LIMIT 1`,
      ['email', newAddress, key, ...inTenant.params]
    );
    if (existing.length === 0) stmts.push(this.loginIdentityStatement(key, login, trust, at)!);
    return stmts;
  }

  private async changeLoginBatch(
    batch: (statements: readonly SqlStatement[]) => Promise<SqlBatchResult[]>,
    key: string,
    parsed: string,
    newAddress: string | undefined,
    trust: LoginIdentityTrust,
    at: Date
  ): Promise<StoredUser> {
    const t = this.t;
    const atParam = timeParam(at);
    const normalizedNew = parsed.trim().toLowerCase();
    const stmts: SqlStatement[] = [
      {
        kind: 'rows',
        sql: `${this.userSelect()} WHERE u.${t.userKey} = ?`,
        params: [key],
      },
      {
        kind: 'rows',
        sql: `SELECT 1 AS "one" FROM ${t.user} WHERE ${t.userLogin} = ? AND ${t.userKey} <> ?`,
        params: [parsed, key],
      },
    ];
    if (this.hasLoginIdentities() && newAddress !== undefined) {
      const inTenant = this.inIdentityTenant();
      const matchOld =
        t.identityLoginOwned !== ''
          ? `(${t.identityLoginOwned} = ${this.boolTrue()} OR ${t.identityAddress} = lower(trim((SELECT ${t.userLogin} FROM ${t.user} WHERE ${t.userKey} = ?))))`
          : `${t.identityAddress} = lower(trim((SELECT ${t.userLogin} FROM ${t.user} WHERE ${t.userKey} = ?)))`;
      stmts.push({
        kind: 'exec',
        sql:
          `UPDATE ${t.identity} SET ${t.identityRevokedAt} = ? ` +
          `WHERE ${t.identityPrincipal} = ? AND ${t.identityKind} = ? AND ${t.identityRevokedAt} IS NULL${inTenant.sql} ` +
          `AND ${t.identityAddress} <> ? AND ${matchOld} ` +
          `AND EXISTS (SELECT 1 FROM ${t.user} WHERE ${t.userKey} = ? AND lower(trim(${t.userLogin})) <> ?) ` +
          `AND NOT EXISTS (SELECT 1 FROM ${t.user} WHERE ${t.userLogin} = ? AND ${t.userKey} <> ?)`,
        params: [atParam, key, 'email', ...inTenant.params, newAddress, key, key, normalizedNew, parsed, key],
      });
      const { cols, vals, params } = this.loginIdentityRow(key, newAddress, trust, at);
      stmts.push({
        kind: 'exec',
        sql:
          `INSERT INTO ${t.identity} (${cols.join(', ')}) ` +
          `SELECT ${vals.join(', ')} ` +
          `WHERE EXISTS (SELECT 1 FROM ${t.user} WHERE ${t.userKey} = ? AND lower(trim(${t.userLogin})) <> ?) ` +
          `AND NOT EXISTS (SELECT 1 FROM ${t.user} WHERE ${t.userLogin} = ? AND ${t.userKey} <> ?) ` +
          `AND NOT EXISTS (SELECT 1 FROM ${t.identity} WHERE ${t.identityKind} = ? AND ${t.identityAddress} = ? AND ${t.identityPrincipal} = ? AND ${t.identityRevokedAt} IS NULL${inTenant.sql})`,
        params: [...params, key, normalizedNew, parsed, key, 'email', newAddress, key, ...inTenant.params],
      });
    }
    stmts.push({
      kind: 'exec',
      sql:
        `UPDATE ${t.user} SET ${t.userLogin} = ? ` +
        `WHERE ${t.userKey} = ? AND lower(trim(${t.userLogin})) <> ? ` +
        `AND NOT EXISTS (SELECT 1 FROM ${t.user} WHERE ${t.userLogin} = ? AND ${t.userKey} <> ?)`,
      params: [parsed, key, normalizedNew, parsed, key],
    });
    const updatedIdx = stmts.length;
    stmts.push({
      kind: 'rows',
      sql: `${this.userSelect()} WHERE u.${t.userKey} = ?`,
      params: [key],
    });
    const rolesIdx = this.hasRoles() ? stmts.length : -1;
    if (this.hasRoles()) {
      const grantTenant = this.activeGrantTenant(false);
      stmts.push({
        kind: 'rows',
        sql:
          `SELECT r.${t.roleKey} AS "role_key", r.${t.roleName} AS "role_name", ${this.permissionsRead('r')} AS "role_permissions" ` +
          `FROM ${t.grant} g JOIN ${t.role} r ON r.${t.roleKey} = g.${t.grantRole} WHERE ${grantTenant !== undefined ? `g.${t.grantTenant} = ? AND ` : ''}g.${t.grantUser} = ?`,
        params: grantTenant !== undefined ? [grantTenant, key] : [key],
      });
    }
    const results = await batch(stmts);
    if (results[0]!.rows.length === 0) throw this.notFound('user');
    if (results[1]!.rows.length > 0) throw new IdentityStoreError('login_taken', 'the login is taken');
    const updatedRows = results[updatedIdx]!.rows;
    if (updatedRows.length === 0) throw this.notFound('user');
    const user = this.loginRecordOf(updatedRows[0]!).user;
    const roles = rolesIdx >= 0 ? sortRoles(results[rolesIdx]!.rows.map(row => this.roleOfRow(row))) : [];
    return { ...user, roles };
  }

  /**
   * An API key's columns as apiKeyOf reads them (default alias `k`, or empty
   * for RETURNING clauses), substituting NULL for optional columns omitted by
   * older v1 descriptors.
   */
  private apiKeyColumns(alias = 'k'): string {
    const t = this.t;
    const ref = (col: string) => (alias === '' ? col : `${alias}.${col}`);
    const hint = t.apiKeyTokenHint === '' ? 'NULL' : ref(t.apiKeyTokenHint);
    const origins = t.apiKeyAllowedOrigins === '' ? 'NULL' : this.listRead(alias, t.apiKeyAllowedOrigins);
    const addresses = t.apiKeyAllowedAddresses === '' ? 'NULL' : this.listRead(alias, t.apiKeyAllowedAddresses);
    return (
      `${ref(t.apiKeyId)} AS "key_id", ${ref(t.apiKeyUser)} AS "user_key", ${ref(t.apiKeyName)} AS "key_name", ${hint} AS "token_hint", ` +
      `${this.listRead(alias, t.apiKeyPermissions)} AS "key_permissions", ${origins} AS "allowed_origins", ${addresses} AS "allowed_addresses", ` +
      `${ref(t.apiKeyCreatedAt)} AS "created_at", ${ref(t.apiKeyExpiresAt)} AS "expires_at", ${ref(t.apiKeyLastUsedAt)} AS "last_used_at", ${ref(t.apiKeyRevokedAt)} AS "revoked_at"`
    );
  }

  private parseNullableList(raw: unknown, id: string, what: string): string[] | null {
    if (raw === null || raw === undefined) return null;
    if (raw === '') return [];
    let parsed: unknown;
    try {
      parsed = typeof raw === 'string' ? JSON.parse(raw) : raw;
    } catch (error) {
      throw new Error(`identity: read API key ${id}'s ${what}: ${(error as Error).message}`, { cause: error });
    }
    if (parsed === null) return null;
    if (!Array.isArray(parsed) || parsed.some(p => typeof p !== 'string')) {
      throw new Error(`identity: read API key ${id}'s ${what}: they are not a list of strings`);
    }
    return parsed as string[];
  }

  /** The API key a row of apiKeyColumns holds. Null list columns stay null. */
  private apiKeyOf(row: SqlRow): StoredApiKey {
    const id = this.apiKeyKey.toWire(row.key_id);
    const hint = row.token_hint === null || row.token_hint === undefined ? null : textOf(row.token_hint);
    return {
      id,
      userId: this.userKey.toWire(row.user_key),
      name: textOf(row.key_name),
      tokenHint: hint === '' ? null : hint,
      permissions: this.parseNullableList(row.key_permissions, id, 'permissions'),
      allowedOrigins: this.parseNullableList(row.allowed_origins, id, 'allowedOrigins'),
      allowedAddresses: this.parseNullableList(row.allowed_addresses, id, 'allowedAddresses'),
      createdAt: timeOf(row.created_at)!,
      expiresAt: timeOf(row.expires_at)!,
      lastUsedAt: timeOf(row.last_used_at),
      revokedAt: timeOf(row.revoked_at),
    };
  }

  createApiKey(key: NewApiKeyRow): Promise<StoredApiKey> {
    if (!this.hasApiKeys()) return Promise.reject(this.noApiKeys());
    const t = this.t;
    const allowedOrigins = key.allowedOrigins === undefined || key.allowedOrigins === null ? null : [...key.allowedOrigins];
    const allowedAddresses = key.allowedAddresses === undefined || key.allowedAddresses === null ? null : [...key.allowedAddresses];
    if ((allowedOrigins !== null && allowedOrigins.length > 0 && t.apiKeyAllowedOrigins === '') || (allowedAddresses !== null && allowedAddresses.length > 0 && t.apiKeyAllowedAddresses === '')) {
      return Promise.reject(this.noApiKeyBindings());
    }
    const user = this.userKey.toDB(key.userId);
    if (user === undefined) return Promise.reject(this.notFound('user'));
    const store = this;
    const permissions = key.permissions === null ? null : [...key.permissions];
    const cols = [t.apiKeyUser, t.apiKeyName, t.apiKeyTokenHash];
    const vals = ['?', '?', '?'];
    const params: SqlParam[] = [user, key.name, key.tokenHash];
    const rawHint = key.tokenHint ?? null;
    let storedHint: string | null = null;
    if (t.apiKeyTokenHint !== '') {
      cols.push(t.apiKeyTokenHint);
      if (rawHint === null || rawHint === '') {
        vals.push('NULL');
      } else {
        vals.push('?');
        params.push(rawHint);
        storedHint = rawHint;
      }
    }
    cols.push(t.apiKeyPermissions);
    if (permissions === null) {
      vals.push('NULL');
    } else {
      vals.push(this.permissionsWrite());
      params.push(JSON.stringify(permissions));
    }
    if (t.apiKeyAllowedOrigins !== '') {
      cols.push(t.apiKeyAllowedOrigins);
      if (allowedOrigins === null) {
        vals.push('NULL');
      } else {
        vals.push(this.permissionsWrite());
        params.push(JSON.stringify(allowedOrigins));
      }
    }
    if (t.apiKeyAllowedAddresses !== '') {
      cols.push(t.apiKeyAllowedAddresses);
      if (allowedAddresses === null) {
        vals.push('NULL');
      } else {
        vals.push(this.permissionsWrite());
        params.push(JSON.stringify(allowedAddresses));
      }
    }
    cols.push(t.apiKeyCreatedAt, t.apiKeyExpiresAt);
    vals.push('?', '?');
    params.push(timeParam(key.createdAt), timeParam(key.expiresAt));
    return this.run(function* () {
      const inserted = yield* rows(
        `INSERT INTO ${t.apiKey} (${cols.join(', ')}) VALUES (${vals.join(', ')}) RETURNING ${t.apiKeyId} AS "key_id"`,
        params
      );
      return {
        id: store.apiKeyKey.toWire(inserted[0]!.key_id),
        userId: store.userKey.toWire(user),
        name: key.name,
        tokenHint: storedHint,
        permissions,
        allowedOrigins,
        allowedAddresses,
        createdAt: key.createdAt,
        expiresAt: key.expiresAt,
        lastUsedAt: null,
        revokedAt: null,
      };
    });
  }

  findApiKey(tokenHash: string): Promise<ApiKeyRecord> {
    if (!this.hasApiKeys()) return Promise.reject(this.notFound('API key'));
    const store = this;
    const t = this.t;
    return this.run(function* () {
      const found = yield* rows(
        `SELECT ${store.apiKeyColumns()}, u.${t.userLogin} AS "user_login", u.${t.userName} AS "user_name", ${store.guestRead()}` +
          `c.${t.disabledAt} AS "disabled_at", c.${t.pendingAt} AS "pending_at" ` +
          `FROM ${t.apiKey} k JOIN ${t.user} u ON u.${t.userKey} = k.${t.apiKeyUser} ` +
          `LEFT JOIN ${t.credential} c ON c.${t.credentialUser} = k.${t.apiKeyUser} ` +
          `WHERE k.${t.apiKeyTokenHash} = ?`,
        [tokenHash]
      );
      if (found.length === 0) throw store.notFound('API key');
      const row = found[0]!;
      const apiKey = store.apiKeyOf(row);
      return {
        apiKey,
        user: {
          id: apiKey.userId,
          login: textOf(row.user_login),
          name: textOf(row.user_name),
          disabled: row.disabled_at !== null && row.disabled_at !== undefined,
          pending: row.pending_at !== null && row.pending_at !== undefined,
          roles: [],
          ...guestOf(row),
        },
      };
    });
  }

  touchApiKey(keyId: string, at: Date, staleBefore: Date): Promise<void> {
    if (!this.hasApiKeys()) return Promise.reject(this.noApiKeys());
    const id = this.apiKeyKey.toDB(keyId);
    if (id === undefined) return Promise.reject(this.notFound('API key'));
    const t = this.t;
    return this.run(function* () {
      yield* exec(
        `UPDATE ${t.apiKey} SET ${t.apiKeyLastUsedAt} = ? WHERE ${t.apiKeyId} = ? AND (${t.apiKeyLastUsedAt} IS NULL OR ${t.apiKeyLastUsedAt} < ?)`,
        [timeParam(at), id, timeParam(staleBefore)]
      );
    });
  }

  listApiKeys(userId: string): Promise<StoredApiKey[]> {
    if (!this.hasApiKeys()) return Promise.reject(this.noApiKeys());
    const user = this.userKey.toDB(userId);
    if (user === undefined) return Promise.reject(this.notFound('user'));
    const store = this;
    const t = this.t;
    return this.run(function* () {
      const found = yield* rows(
        `SELECT ${store.apiKeyColumns()} FROM ${t.apiKey} k WHERE k.${t.apiKeyUser} = ? AND k.${t.apiKeyRevokedAt} IS NULL ` +
          `ORDER BY k.${t.apiKeyCreatedAt} DESC, k.${t.apiKeyId} DESC`,
        [user]
      );
      return found.map(row => store.apiKeyOf(row));
    });
  }

  revokeApiKey(userId: string, keyId: string, at: Date): Promise<void> {
    if (!this.hasApiKeys()) return Promise.reject(this.noApiKeys());
    const user = this.userKey.toDB(userId);
    if (user === undefined) return Promise.reject(this.notFound('user'));
    const id = this.apiKeyKey.toDB(keyId);
    if (id === undefined) return Promise.reject(this.notFound('API key'));
    const store = this;
    const t = this.t;
    return this.run(function* () {
      const changed = yield* exec(
        `UPDATE ${t.apiKey} SET ${t.apiKeyRevokedAt} = ? WHERE ${t.apiKeyId} = ? AND ${t.apiKeyUser} = ? AND ${t.apiKeyRevokedAt} IS NULL`,
        [timeParam(at), id, user]
      );
      if (changed === 0) throw store.notFound('API key');
    });
  }

  rotateApiKey(userId: string, keyId: string, tokenHash: string, tokenHint: string | null, now: Date): Promise<StoredApiKey> {
    if (!this.hasApiKeys()) return Promise.reject(this.noApiKeys());
    const user = this.userKey.toDB(userId);
    if (user === undefined) return Promise.reject(this.notFound('user'));
    const id = this.apiKeyKey.toDB(keyId);
    if (id === undefined) return Promise.reject(this.notFound('API key'));
    const store = this;
    const t = this.t;
    const sets = [`${t.apiKeyTokenHash} = ?`];
    const params: SqlParam[] = [tokenHash];
    if (t.apiKeyTokenHint !== '') {
      if (tokenHint === null || tokenHint === '') {
        sets.push(`${t.apiKeyTokenHint} = NULL`);
      } else {
        sets.push(`${t.apiKeyTokenHint} = ?`);
        params.push(tokenHint);
      }
    }
    params.push(id, user, timeParam(now));
    return this.run(function* () {
      const updated = yield* rows(
        `UPDATE ${t.apiKey} SET ${sets.join(', ')} ` +
          `WHERE ${t.apiKeyId} = ? AND ${t.apiKeyUser} = ? AND ${t.apiKeyRevokedAt} IS NULL AND ${t.apiKeyExpiresAt} > ? ` +
          `RETURNING ${store.apiKeyColumns('')}`,
        params
      );
      if (updated.length === 0) throw store.notFound('API key');
      return store.apiKeyOf(updated[0]!);
    });
  }

  hasRoles(): boolean {
    return this.descriptor.role !== undefined;
  }

  /** Decodes one role row's key, name and permissions. */
  private roleOfRow(row: SqlRow): StoredRole {
    const name = textOf(row.role_name);
    let permissions: string[] = [];
    const raw = row.role_permissions;
    if (raw !== null && raw !== undefined && raw !== '') {
      const parsed: unknown = typeof raw === 'string' ? JSON.parse(raw) : raw;
      if (parsed !== null) {
        if (!Array.isArray(parsed) || parsed.some(p => typeof p !== 'string')) {
          throw new Error(`identity: role ${name}'s permissions are not a list of strings`);
        }
        permissions = parsed as string[];
      }
    }
    return { id: this.roleKey.toWire(row.role_key), name, permissions };
  }

  /** Reads roles: key, name and permissions, and the holder's key when withUser. */
  private *queryRoles(sql: string, params: readonly SqlParam[], withUser: boolean): SqlWork<GrantedRole[]> {
    const out: GrantedRole[] = [];
    for (const row of yield* rows(sql, params)) {
      out.push({
        user: withUser ? this.userKey.toWire(row.grant_user) : '',
        role: this.roleOfRow(row),
      });
    }
    return out;
  }

  private roleSelect(): string {
    const t = this.t;
    return `SELECT r.${t.roleKey} AS "role_key", r.${t.roleName} AS "role_name", ${this.permissionsRead('r')} AS "role_permissions" FROM ${t.role} r`;
  }

  /** The roles the user with the database key key holds, by name. */
  private *rolesOfUser(key: string): SqlWork<StoredRole[]> {
    if (!this.hasRoles()) return [];
    const t = this.t;
    const grantTenant = this.activeGrantTenant(false);
    const granted = yield* this.queryRoles(
      `SELECT r.${t.roleKey} AS "role_key", r.${t.roleName} AS "role_name", ${this.permissionsRead('r')} AS "role_permissions" ` +
        `FROM ${t.grant} g JOIN ${t.role} r ON r.${t.roleKey} = g.${t.grantRole} WHERE ${grantTenant !== undefined ? `g.${t.grantTenant} = ? AND ` : ''}g.${t.grantUser} = ?`,
      grantTenant !== undefined ? [grantTenant, key] : [key],
      false
    );
    return sortRoles(granted.map(g => g.role));
  }

  userRoles(userId: string): Promise<StoredRole[]> {
    if (!this.hasRoles()) return Promise.resolve([]);
    const key = this.userKey.toDB(userId);
    if (key === undefined) return Promise.reject(this.notFound('user'));
    return this.run(() => this.rolesOfUser(key));
  }

  listRoles(): Promise<StoredRole[]> {
    if (!this.hasRoles()) return Promise.reject(this.noRoles());
    const store = this;
    return this.run(function* () {
      return sortRoles((yield* store.queryRoles(store.roleSelect(), [], false)).map(g => g.role));
    });
  }

  private *roleByKey(key: string): SqlWork<StoredRole> {
    const found = yield* this.queryRoles(`${this.roleSelect()} WHERE r.${this.t.roleKey} = ?`, [key], false);
    if (found.length === 0) throw this.notFound('role');
    return found[0]!.role;
  }

  getRole(id: string): Promise<StoredRole> {
    if (!this.hasRoles()) return Promise.reject(this.noRoles());
    const key = this.roleKey.toDB(id);
    if (key === undefined) return Promise.reject(this.notFound('role'));
    return this.run(() => this.roleByKey(key));
  }

  createRole(name: string, permissions: readonly string[]): Promise<StoredRole> {
    if (!this.hasRoles()) return Promise.reject(this.noRoles());
    const store = this;
    const t = this.t;
    return this.run(function* () {
      const inserted = yield* rows(
        `INSERT INTO ${t.role} (${t.roleName}, ${t.rolePermissions}) VALUES (?, ${store.permissionsWrite()}) ON CONFLICT (${t.roleName}) DO NOTHING RETURNING ${t.roleKey} AS "role_key"`,
        [name, JSON.stringify(permissions)]
      );
      if (inserted.length === 0) throw new IdentityStoreError('role_name_taken', 'the role name is taken');
      return { id: store.roleKey.toWire(inserted[0]!.role_key), name, permissions: [...permissions] };
    });
  }

  updateRole(id: string, name: string, permissions: readonly string[]): Promise<StoredRole> {
    if (!this.hasRoles()) return Promise.reject(this.noRoles());
    const key = this.roleKey.toDB(id);
    if (key === undefined) return Promise.reject(this.notFound('role'));
    const store = this;
    const t = this.t;
    if (this.runner.batch) {
      const batch = this.runner.batch.bind(this.runner);
      return batch([
        { kind: 'rows', sql: `SELECT 1 AS "one" FROM ${t.role} WHERE ${t.roleKey} = ?`, params: [key] },
        { kind: 'rows', sql: `SELECT 1 AS "one" FROM ${t.role} WHERE ${t.roleName} = ? AND ${t.roleKey} <> ?`, params: [name, key] },
        {
          kind: 'rows',
          sql:
            `UPDATE ${t.role} SET ${t.roleName} = ?, ${t.rolePermissions} = ? ` +
            `WHERE ${t.roleKey} = ? AND NOT EXISTS (SELECT 1 FROM ${t.role} WHERE ${t.roleName} = ? AND ${t.roleKey} <> ?) ` +
            `RETURNING ${t.roleKey} AS "role_key", ${t.roleName} AS "role_name", ${t.rolePermissions} AS "role_permissions"`,
          params: [name, JSON.stringify(permissions), key, name, key],
        },
      ]).then(([found, taken, updated]) => {
        if (found!.rows.length === 0) throw store.notFound('role');
        if (taken!.rows.length > 0) throw new IdentityStoreError('role_name_taken', 'the role name is taken');
        if (updated!.rows.length === 0) throw store.notFound('role');
        return store.roleOfRow(updated!.rows[0]!);
      });
    }
    return this.run(function* () {
      if (!(yield* store.exists(t.role, t.roleKey, key))) throw store.notFound('role');
      const taken = yield* rows(`SELECT 1 AS "one" FROM ${t.role} WHERE ${t.roleName} = ? AND ${t.roleKey} <> ?`, [name, key]);
      if (taken.length > 0) throw new IdentityStoreError('role_name_taken', 'the role name is taken');
      yield* exec(`UPDATE ${t.role} SET ${t.roleName} = ?, ${t.rolePermissions} = ${store.permissionsWrite()} WHERE ${t.roleKey} = ?`, [
        name,
        JSON.stringify(permissions),
        key,
      ]);
      return yield* store.roleByKey(key);
    }, true);
  }

  deleteRole(id: string): Promise<void> {
    if (!this.hasRoles()) return Promise.reject(this.noRoles());
    const key = this.roleKey.toDB(id);
    if (key === undefined) return Promise.reject(this.notFound('role'));
    const store = this;
    const t = this.t;
    if (this.runner.batch) {
      const batch = this.runner.batch.bind(this.runner);
      return batch([
        { kind: 'exec', sql: `DELETE FROM ${t.grant} WHERE ${t.grantRole} = ?`, params: [key] },
        { kind: 'exec', sql: `DELETE FROM ${t.role} WHERE ${t.roleKey} = ?`, params: [key] },
      ]).then(([, deleted]) => {
        if (deleted!.changes === 0) throw store.notFound('role');
      });
    }
    return this.run(function* () {
      yield* exec(`DELETE FROM ${t.grant} WHERE ${t.grantRole} = ?`, [key]);
      if ((yield* exec(`DELETE FROM ${t.role} WHERE ${t.roleKey} = ?`, [key])) === 0) throw store.notFound('role');
    }, true);
  }

  grantRole(userId: string, roleId: string, at: Date): Promise<void> {
    if (!this.hasRoles()) return Promise.reject(this.noRoles());
    let grantTenant: string | undefined;
    try {
      grantTenant = this.activeGrantTenant(true);
    } catch (error) {
      return Promise.reject(error);
    }
    const t = this.t;
    if (this.runner.batch) {
      return this.changeGrantBatch(userId, roleId, (user, role) =>
        grantTenant !== undefined
          ? {
              kind: 'exec',
              sql:
                `INSERT INTO ${t.grant} (${t.grantTenant}, ${t.grantUser}, ${t.grantRole}, ${t.grantedAt}) ` +
                `SELECT ?, ?, ?, ? WHERE EXISTS (SELECT 1 FROM ${t.user} WHERE ${t.userKey} = ?) AND EXISTS (SELECT 1 FROM ${t.role} WHERE ${t.roleKey} = ?) ` +
                `ON CONFLICT (${t.grantTenant}, ${t.grantUser}, ${t.grantRole}) DO NOTHING`,
              params: [grantTenant, user, role, timeParam(at), user, role],
            }
          : {
              kind: 'exec',
              sql:
                `INSERT INTO ${t.grant} (${t.grantUser}, ${t.grantRole}, ${t.grantedAt}) ` +
                `SELECT ?, ?, ? WHERE EXISTS (SELECT 1 FROM ${t.user} WHERE ${t.userKey} = ?) AND EXISTS (SELECT 1 FROM ${t.role} WHERE ${t.roleKey} = ?) ` +
                `ON CONFLICT (${t.grantUser}, ${t.grantRole}) DO NOTHING`,
              params: [user, role, timeParam(at), user, role],
            }
      );
    }
    return this.changeGrant(userId, roleId, function* (user, role) {
      if (grantTenant !== undefined) {
        yield* exec(
          `INSERT INTO ${t.grant} (${t.grantTenant}, ${t.grantUser}, ${t.grantRole}, ${t.grantedAt}) VALUES (?, ?, ?, ?) ON CONFLICT (${t.grantTenant}, ${t.grantUser}, ${t.grantRole}) DO NOTHING`,
          [grantTenant, user, role, timeParam(at)]
        );
      } else {
        yield* exec(
          `INSERT INTO ${t.grant} (${t.grantUser}, ${t.grantRole}, ${t.grantedAt}) VALUES (?, ?, ?) ON CONFLICT (${t.grantUser}, ${t.grantRole}) DO NOTHING`,
          [user, role, timeParam(at)]
        );
      }
    });
  }

  revokeRole(userId: string, roleId: string): Promise<void> {
    if (!this.hasRoles()) return Promise.reject(this.noRoles());
    let grantTenant: string | undefined;
    try {
      grantTenant = this.activeGrantTenant(true);
    } catch (error) {
      return Promise.reject(error);
    }
    const t = this.t;
    if (this.runner.batch) {
      return this.changeGrantBatch(userId, roleId, (user, role) =>
        grantTenant !== undefined
          ? {
              kind: 'exec',
              sql: `DELETE FROM ${t.grant} WHERE ${t.grantTenant} = ? AND ${t.grantUser} = ? AND ${t.grantRole} = ?`,
              params: [grantTenant, user, role],
            }
          : {
              kind: 'exec',
              sql: `DELETE FROM ${t.grant} WHERE ${t.grantUser} = ? AND ${t.grantRole} = ?`,
              params: [user, role],
            }
      );
    }
    return this.changeGrant(userId, roleId, function* (user, role) {
      if (grantTenant !== undefined) {
        yield* exec(`DELETE FROM ${t.grant} WHERE ${t.grantTenant} = ? AND ${t.grantUser} = ? AND ${t.grantRole} = ?`, [grantTenant, user, role]);
      } else {
        yield* exec(`DELETE FROM ${t.grant} WHERE ${t.grantUser} = ? AND ${t.grantRole} = ?`, [user, role]);
      }
    });
  }

  /** Runs change in one atomic D1 batch beside the user and role existence checks. */
  private changeGrantBatch(userId: string, roleId: string, statement: (user: string, role: string) => SqlStatement): Promise<void> {
    if (!this.hasRoles()) return Promise.reject(this.noRoles());
    const user = this.userKey.toDB(userId);
    if (user === undefined) return Promise.reject(this.notFound('user'));
    const role = this.roleKey.toDB(roleId);
    if (role === undefined) return Promise.reject(this.notFound('role'));
    const t = this.t;
    const batch = this.runner.batch!.bind(this.runner);
    return batch([
      { kind: 'rows', sql: `SELECT 1 AS "one" FROM ${t.user} WHERE ${t.userKey} = ?`, params: [user] },
      { kind: 'rows', sql: `SELECT 1 AS "one" FROM ${t.role} WHERE ${t.roleKey} = ?`, params: [role] },
      statement(user, role),
    ]).then(([userFound, roleFound]) => {
      if (userFound!.rows.length === 0) throw this.notFound('user');
      if (roleFound!.rows.length === 0) throw this.notFound('role');
    });
  }

  /** Runs change in a transaction once the user and the role are found, with their database keys. */
  private changeGrant(userId: string, roleId: string, change: (user: string, role: string) => SqlWork<void>): Promise<void> {
    if (!this.hasRoles()) return Promise.reject(this.noRoles());
    const user = this.userKey.toDB(userId);
    if (user === undefined) return Promise.reject(this.notFound('user'));
    const role = this.roleKey.toDB(roleId);
    if (role === undefined) return Promise.reject(this.notFound('role'));
    const store = this;
    const t = this.t;
    return this.run(function* () {
      if (!(yield* store.exists(t.user, t.userKey, user))) throw store.notFound('user');
      if (!(yield* store.exists(t.role, t.roleKey, role))) throw store.notFound('role');
      yield* change(user, role);
    }, true);
  }

  hasRoleProposals(): boolean {
    return this.descriptor.roleProposal !== undefined;
  }

  private noRoleProposals(): IdentityStoreError {
    return new IdentityStoreError('no_role_proposals', 'the schema has no role proposals');
  }

  private proposalColumns(): string {
    const t = this.t;
    return (
      `p.${t.proposalId} AS "proposal_id", p.${t.proposalKind} AS "proposal_kind", p.${t.proposalStatus} AS "proposal_status", ` +
      `p.${t.proposalRole} AS "proposal_role", p.${t.proposalUser} AS "proposal_user", p.${t.proposalRoleName} AS "proposal_role_name", ` +
      `${this.listRead('p', t.proposalPermissions)} AS "proposal_permissions", ` +
      `p.${t.proposalProposedBy} AS "proposal_proposed_by", p.${t.proposalProposedAt} AS "proposal_proposed_at", ` +
      `p.${t.proposalDecidedBy} AS "proposal_decided_by", p.${t.proposalDecidedAt} AS "proposal_decided_at"`
    );
  }

  private proposalOf(row: SqlRow): StoredRoleProposal {
    const id = this.proposalKey.toWire(row.proposal_id);
    let permissions: string[] | null = null;
    const raw = row.proposal_permissions;
    if (raw !== null && raw !== undefined) {
      permissions = [];
      if (raw !== '') {
        let parsed: unknown;
        try {
          parsed = typeof raw === 'string' ? JSON.parse(raw) : raw;
        } catch (error) {
          throw new Error(`identity: read role proposal ${id}'s permissions: ${(error as Error).message}`, { cause: error });
        }
        if (parsed !== null) {
          if (!Array.isArray(parsed) || parsed.some(p => typeof p !== 'string')) {
            throw new Error(`identity: read role proposal ${id}'s permissions: they are not a list of strings`);
          }
          permissions = parsed as string[];
        }
      }
    }
    return {
      id,
      kind: textOf(row.proposal_kind) as RoleProposalKind,
      status: textOf(row.proposal_status) as RoleProposalStatus,
      roleId: this.roleKey.toWire(row.proposal_role),
      userId: row.proposal_user !== null && row.proposal_user !== undefined ? this.userKey.toWire(row.proposal_user) : null,
      roleName: row.proposal_role_name !== null && row.proposal_role_name !== undefined ? textOf(row.proposal_role_name) : null,
      permissions,
      proposedBy: this.userKey.toWire(row.proposal_proposed_by),
      proposedAt: timeOf(row.proposal_proposed_at)!,
      decidedBy: row.proposal_decided_by !== null && row.proposal_decided_by !== undefined ? this.userKey.toWire(row.proposal_decided_by) : null,
      decidedAt: timeOf(row.proposal_decided_at),
    };
  }

  createRoleProposal(np: NewRoleProposal): Promise<StoredRoleProposal> {
    if (!this.hasRoleProposals()) return Promise.reject(this.noRoleProposals());
    let proposalTenant: string | undefined;
    try {
      proposalTenant = this.activeProposalTenant(true);
    } catch (error) {
      return Promise.reject(error);
    }
    const roleDb = this.roleKey.toDB(np.roleId);
    if (roleDb === undefined) return Promise.reject(this.notFound('role'));
    const proposerDb = this.userKey.toDB(np.proposedBy);
    if (proposerDb === undefined) return Promise.reject(this.notFound('user'));
    let targetUserDb: string | null = null;
    if (np.kind === 'grantRole') {
      const parsed = np.userId !== undefined ? this.userKey.toDB(np.userId) : undefined;
      if (parsed === undefined) return Promise.reject(this.notFound('user'));
      targetUserDb = parsed;
    }
    const roleName: string | null = np.kind === 'updateRole' ? (np.roleName ?? '') : null;
    const perms: string[] | null = np.kind === 'updateRole' ? [...(np.permissions ?? [])] : null;
    const store = this;
    const t = this.t;
    const tenantColPrefix = proposalTenant !== undefined ? `${t.proposalTenant}, ` : '';
    const tenantValPrefix = proposalTenant !== undefined ? '?, ' : '';
    const tenantParams: SqlParam[] = proposalTenant !== undefined ? [proposalTenant] : [];
    if (this.runner.batch) {
      const batch = this.runner.batch.bind(this.runner);
      const stmts: SqlStatement[] = [
        { kind: 'rows', sql: `SELECT 1 AS "one" FROM ${t.role} WHERE ${t.roleKey} = ?`, params: [roleDb] },
        { kind: 'rows', sql: `SELECT 1 AS "one" FROM ${t.user} WHERE ${t.userKey} = ?`, params: [proposerDb] },
      ];
      const guards: string[] = [
        `EXISTS (SELECT 1 FROM ${t.role} WHERE ${t.roleKey} = ?)`,
        `EXISTS (SELECT 1 FROM ${t.user} WHERE ${t.userKey} = ?)`,
      ];
      const guardParams: SqlParam[] = [roleDb, proposerDb];
      let targetIdx = -1;
      if (np.kind === 'grantRole' && targetUserDb !== null) {
        targetIdx = stmts.length;
        stmts.push({ kind: 'rows', sql: `SELECT 1 AS "one" FROM ${t.user} WHERE ${t.userKey} = ?`, params: [targetUserDb] });
        guards.push(`EXISTS (SELECT 1 FROM ${t.user} WHERE ${t.userKey} = ?)`);
        guardParams.push(targetUserDb);
      }
      let takenIdx = -1;
      if (np.kind === 'updateRole' && roleName !== null) {
        takenIdx = stmts.length;
        stmts.push({ kind: 'rows', sql: `SELECT 1 AS "one" FROM ${t.role} WHERE ${t.roleName} = ? AND ${t.roleKey} <> ?`, params: [roleName, roleDb] });
        guards.push(`NOT EXISTS (SELECT 1 FROM ${t.role} WHERE ${t.roleName} = ? AND ${t.roleKey} <> ?)`);
        guardParams.push(roleName, roleDb);
      }
      const insertParams: SqlParam[] = [...tenantParams, np.kind, 'pending', roleDb, targetUserDb, roleName];
      if (perms !== null) insertParams.push(JSON.stringify(perms));
      insertParams.push(proposerDb, timeParam(np.proposedAt), ...guardParams);
      stmts.push({
        kind: 'rows',
        sql:
          `INSERT INTO ${t.proposal} (${tenantColPrefix}${t.proposalKind}, ${t.proposalStatus}, ${t.proposalRole}, ${t.proposalUser}, ${t.proposalRoleName}, ${t.proposalPermissions}, ${t.proposalProposedBy}, ${t.proposalProposedAt}) ` +
          `SELECT ${tenantValPrefix}?, ?, ?, ?, ?, ${perms === null ? 'NULL' : '?'}, ?, ? WHERE ${guards.join(' AND ')} RETURNING ${t.proposalId} AS "proposal_id"`,
        params: insertParams,
      });
      return batch(stmts).then(results => {
        if (results[0]!.rows.length === 0) throw store.notFound('role');
        if (results[1]!.rows.length === 0) throw store.notFound('user');
        if (targetIdx >= 0 && results[targetIdx]!.rows.length === 0) throw store.notFound('user');
        if (takenIdx >= 0 && results[takenIdx]!.rows.length > 0) throw new IdentityStoreError('role_name_taken', 'the role name is taken');
        const inserted = results[results.length - 1]!.rows;
        if (inserted.length === 0) throw store.notFound('role proposal');
        return {
          id: store.proposalKey.toWire(inserted[0]!.proposal_id),
          kind: np.kind,
          status: 'pending',
          roleId: store.roleKey.toWire(roleDb),
          userId: targetUserDb !== null ? store.userKey.toWire(targetUserDb) : null,
          roleName,
          permissions: perms,
          proposedBy: store.userKey.toWire(proposerDb),
          proposedAt: np.proposedAt,
          decidedBy: null,
          decidedAt: null,
        };
      });
    }
    return this.run(function* () {
      if (!(yield* store.exists(t.role, t.roleKey, roleDb))) throw store.notFound('role');
      if (!(yield* store.exists(t.user, t.userKey, proposerDb))) throw store.notFound('user');
      if (np.kind === 'grantRole' && targetUserDb !== null) {
        if (!(yield* store.exists(t.user, t.userKey, targetUserDb))) throw store.notFound('user');
      }
      if (np.kind === 'updateRole' && roleName !== null) {
        const taken = yield* rows(`SELECT 1 AS "one" FROM ${t.role} WHERE ${t.roleName} = ? AND ${t.roleKey} <> ?`, [roleName, roleDb]);
        if (taken.length > 0) throw new IdentityStoreError('role_name_taken', 'the role name is taken');
      }
      const params: SqlParam[] = [...tenantParams, np.kind, 'pending', roleDb, targetUserDb, roleName];
      if (perms !== null) params.push(JSON.stringify(perms));
      params.push(proposerDb, timeParam(np.proposedAt));
      const inserted = yield* rows(
        `INSERT INTO ${t.proposal} (${tenantColPrefix}${t.proposalKind}, ${t.proposalStatus}, ${t.proposalRole}, ${t.proposalUser}, ${t.proposalRoleName}, ${t.proposalPermissions}, ${t.proposalProposedBy}, ${t.proposalProposedAt}) ` +
          `VALUES (${tenantValPrefix}?, ?, ?, ?, ?, ${perms === null ? 'NULL' : store.permissionsWrite()}, ?, ?) RETURNING ${t.proposalId} AS "proposal_id"`,
        params
      );
      return {
        id: store.proposalKey.toWire(inserted[0]!.proposal_id),
        kind: np.kind,
        status: 'pending',
        roleId: store.roleKey.toWire(roleDb),
        userId: targetUserDb !== null ? store.userKey.toWire(targetUserDb) : null,
        roleName,
        permissions: perms,
        proposedBy: store.userKey.toWire(proposerDb),
        proposedAt: np.proposedAt,
        decidedBy: null,
        decidedAt: null,
      };
    }, true);
  }

  listRoleProposals(status?: RoleProposalStatus): Promise<StoredRoleProposal[]> {
    if (!this.hasRoleProposals()) return Promise.reject(this.noRoleProposals());
    let proposalTenant: string | undefined;
    try {
      proposalTenant = this.activeProposalTenant(false);
    } catch (error) {
      return Promise.reject(error);
    }
    const store = this;
    const t = this.t;
    return this.run(function* () {
      const clauses: string[] = [];
      const params: SqlParam[] = [];
      if (proposalTenant !== undefined) {
        clauses.push(`p.${t.proposalTenant} = ?`);
        params.push(proposalTenant);
      }
      if (status !== undefined) {
        clauses.push(`p.${t.proposalStatus} = ?`);
        params.push(status);
      }
      let sql = `SELECT ${store.proposalColumns()} FROM ${t.proposal} p`;
      if (clauses.length > 0) sql += ` WHERE ${clauses.join(' AND ')}`;
      sql += ` ORDER BY p.${t.proposalProposedAt} DESC, p.${t.proposalId} DESC`;
      return (yield* rows(sql, params)).map(row => store.proposalOf(row));
    });
  }

  approveRoleProposal(id: string, reviewerId: string, at: Date): Promise<StoredRoleProposal> {
    if (!this.hasRoleProposals()) return Promise.reject(this.noRoleProposals());
    let proposalTenant: string | undefined;
    let grantTenant: string | undefined;
    try {
      proposalTenant = this.activeProposalTenant(true);
      grantTenant = this.activeGrantTenant(true);
    } catch (error) {
      return Promise.reject(error);
    }
    const proposalDb = this.proposalKey.toDB(id);
    if (proposalDb === undefined) return Promise.reject(this.notFound('role proposal'));
    const reviewerDb = this.userKey.toDB(reviewerId);
    if (reviewerDb === undefined) return Promise.reject(this.notFound('user'));
    const store = this;
    const t = this.t;
    const pTenantAnd = proposalTenant !== undefined ? ` AND p.${t.proposalTenant} = ?` : '';
    const rawTenantAnd = proposalTenant !== undefined ? ` AND ${t.proposalTenant} = ?` : '';
    const pTenantParams: SqlParam[] = proposalTenant !== undefined ? [proposalTenant] : [];
    const gCols = grantTenant !== undefined ? `${t.grantTenant}, ${t.grantUser}, ${t.grantRole}, ${t.grantedAt}` : `${t.grantUser}, ${t.grantRole}, ${t.grantedAt}`;
    const gConflict = grantTenant !== undefined ? `${t.grantTenant}, ${t.grantUser}, ${t.grantRole}` : `${t.grantUser}, ${t.grantRole}`;
    const gTenantParams: SqlParam[] = grantTenant !== undefined ? [grantTenant] : [];
    if (this.runner.batch) {
      const batch = this.runner.batch.bind(this.runner);
      const atParam = timeParam(at);
      return batch([
        {
          kind: 'rows',
          sql:
            `SELECT ${this.proposalColumns()}, ` +
            `EXISTS (SELECT 1 FROM ${t.role} r WHERE r.${t.roleKey} = p.${t.proposalRole}) AS "role_exists", ` +
            `EXISTS (SELECT 1 FROM ${t.user} u WHERE u.${t.userKey} = p.${t.proposalUser}) AS "user_exists", ` +
            `EXISTS (SELECT 1 FROM ${t.role} r WHERE r.${t.roleName} = p.${t.proposalRoleName} AND r.${t.roleKey} <> p.${t.proposalRole}) AS "name_taken" ` +
            `FROM ${t.proposal} p WHERE p.${t.proposalId} = ?${pTenantAnd}`,
          params: [proposalDb, ...pTenantParams],
        },
        {
          kind: 'exec',
          sql:
            `UPDATE ${t.role} ` +
            `SET ${t.roleName} = (SELECT p.${t.proposalRoleName} FROM ${t.proposal} p WHERE p.${t.proposalId} = ?${pTenantAnd}), ` +
            `${t.rolePermissions} = COALESCE((SELECT p.${t.proposalPermissions} FROM ${t.proposal} p WHERE p.${t.proposalId} = ?${pTenantAnd}), '[]') ` +
            `WHERE ${t.roleKey} = (` +
            `SELECT p.${t.proposalRole} FROM ${t.proposal} p ` +
            `WHERE p.${t.proposalId} = ?${pTenantAnd} AND p.${t.proposalStatus} = 'pending' AND p.${t.proposalKind} = 'updateRole' ` +
            `AND p.${t.proposalProposedBy} <> ? AND p.${t.proposalRoleName} IS NOT NULL ` +
            `AND NOT EXISTS (SELECT 1 FROM ${t.role} r2 WHERE r2.${t.roleName} = p.${t.proposalRoleName} AND r2.${t.roleKey} <> p.${t.proposalRole}))`,
          params: [proposalDb, ...pTenantParams, proposalDb, ...pTenantParams, proposalDb, ...pTenantParams, reviewerDb],
        },
        {
          kind: 'exec',
          sql:
            `INSERT INTO ${t.grant} (${gCols}) ` +
            `SELECT ${grantTenant !== undefined ? '?, ' : ''}p.${t.proposalUser}, p.${t.proposalRole}, ? FROM ${t.proposal} p ` +
            `WHERE p.${t.proposalId} = ?${pTenantAnd} AND p.${t.proposalStatus} = 'pending' AND p.${t.proposalKind} = 'grantRole' ` +
            `AND p.${t.proposalProposedBy} <> ? AND p.${t.proposalUser} IS NOT NULL ` +
            `AND EXISTS (SELECT 1 FROM ${t.user} u WHERE u.${t.userKey} = p.${t.proposalUser}) ` +
            `AND EXISTS (SELECT 1 FROM ${t.role} r WHERE r.${t.roleKey} = p.${t.proposalRole}) ` +
            `ON CONFLICT (${gConflict}) DO NOTHING`,
          params: [...gTenantParams, atParam, proposalDb, ...pTenantParams, reviewerDb],
        },
        {
          kind: 'exec',
          sql:
            `UPDATE ${t.proposal} SET ${t.proposalStatus} = 'approved', ${t.proposalDecidedBy} = ?, ${t.proposalDecidedAt} = ? ` +
            `WHERE ${t.proposalId} = ?${rawTenantAnd} AND ${t.proposalStatus} = 'pending' AND ${t.proposalProposedBy} <> ? AND (` +
            `(${t.proposalKind} = 'updateRole' AND ${t.proposalRoleName} IS NOT NULL ` +
            `AND EXISTS (SELECT 1 FROM ${t.role} r WHERE r.${t.roleKey} = ${t.proposal}.${t.proposalRole}) ` +
            `AND NOT EXISTS (SELECT 1 FROM ${t.role} r2 WHERE r2.${t.roleName} = ${t.proposal}.${t.proposalRoleName} AND r2.${t.roleKey} <> ${t.proposal}.${t.proposalRole})) ` +
            `OR (${t.proposalKind} = 'grantRole' AND ${t.proposalUser} IS NOT NULL ` +
            `AND EXISTS (SELECT 1 FROM ${t.user} u WHERE u.${t.userKey} = ${t.proposal}.${t.proposalUser}) ` +
            `AND EXISTS (SELECT 1 FROM ${t.role} r WHERE r.${t.roleKey} = ${t.proposal}.${t.proposalRole})))`,
          params: [reviewerDb, atParam, proposalDb, ...pTenantParams, reviewerDb],
        },
      ]).then(([stateRes, , , decidedRes]) => {
        if (stateRes!.rows.length === 0) throw store.notFound('role proposal');
        const row = stateRes!.rows[0]!;
        const proposal = store.proposalOf(row);
        if (proposal.status !== 'pending') throw new IdentityStoreError('not_pending', 'the role proposal is already decided');
        if (textOf(row.proposal_proposed_by) === reviewerDb) {
          throw new IdentityStoreError('self_approval', 'the proposer cannot approve their own role proposal');
        }
        if (proposal.kind === 'updateRole') {
          if (proposal.roleName === null) throw store.notFound('role proposal');
          if (Number(row.role_exists) !== 1) throw store.notFound('role');
          if (Number(row.name_taken) === 1) throw new IdentityStoreError('role_name_taken', 'the role name is taken');
        } else if (proposal.kind === 'grantRole') {
          if (row.proposal_user === null || row.proposal_user === undefined) throw store.notFound('role proposal');
          if (Number(row.user_exists) !== 1) throw store.notFound('user');
          if (Number(row.role_exists) !== 1) throw store.notFound('role');
        } else {
          throw new Error(`identity: unknown role proposal kind ${JSON.stringify(proposal.kind)}`);
        }
        if (decidedRes!.changes === 0) throw new IdentityStoreError('not_pending', 'the role proposal is already decided');
        return {
          ...proposal,
          status: 'approved',
          decidedBy: store.userKey.toWire(reviewerDb),
          decidedAt: at,
        };
      });
    }
    return this.run(function* () {
      const lock = store.dialect === 'postgres' ? ' FOR UPDATE' : '';
      const found = yield* rows(
        `SELECT ${store.proposalColumns()} FROM ${t.proposal} p WHERE p.${t.proposalId} = ?${pTenantAnd}${lock}`,
        [proposalDb, ...pTenantParams]
      );
      if (found.length === 0) throw store.notFound('role proposal');
      const row = found[0]!;
      const proposal = store.proposalOf(row);
      if (proposal.status !== 'pending') throw new IdentityStoreError('not_pending', 'the role proposal is already decided');
      const proposedByDb = textOf(row.proposal_proposed_by);
      if (proposedByDb === reviewerDb) throw new IdentityStoreError('self_approval', 'the proposer cannot approve their own role proposal');
      const roleDb = textOf(row.proposal_role);
      if (proposal.kind === 'updateRole') {
        if (proposal.roleName === null) throw store.notFound('role proposal');
        if (!(yield* store.exists(t.role, t.roleKey, roleDb))) throw store.notFound('role');
        const taken = yield* rows(`SELECT 1 AS "one" FROM ${t.role} WHERE ${t.roleName} = ? AND ${t.roleKey} <> ?`, [proposal.roleName, roleDb]);
        if (taken.length > 0) throw new IdentityStoreError('role_name_taken', 'the role name is taken');
        yield* exec(`UPDATE ${t.role} SET ${t.roleName} = ?, ${t.rolePermissions} = ${store.permissionsWrite()} WHERE ${t.roleKey} = ?`, [
          proposal.roleName,
          JSON.stringify(proposal.permissions ?? []),
          roleDb,
        ]);
      } else if (proposal.kind === 'grantRole') {
        if (row.proposal_user === null || row.proposal_user === undefined) throw store.notFound('role proposal');
        const userDb = textOf(row.proposal_user);
        if (!(yield* store.exists(t.user, t.userKey, userDb))) throw store.notFound('user');
        if (!(yield* store.exists(t.role, t.roleKey, roleDb))) throw store.notFound('role');
        yield* exec(
          `INSERT INTO ${t.grant} (${gCols}) VALUES (${grantTenant !== undefined ? '?, ' : ''}?, ?, ?) ON CONFLICT (${gConflict}) DO NOTHING`,
          [...gTenantParams, userDb, roleDb, timeParam(at)]
        );
      } else {
        throw new Error(`identity: unknown role proposal kind ${JSON.stringify(proposal.kind)}`);
      }
      const changed = yield* exec(
        `UPDATE ${t.proposal} SET ${t.proposalStatus} = ?, ${t.proposalDecidedBy} = ?, ${t.proposalDecidedAt} = ? WHERE ${t.proposalId} = ?${rawTenantAnd} AND ${t.proposalStatus} = ?`,
        ['approved', reviewerDb, timeParam(at), proposalDb, ...pTenantParams, 'pending']
      );
      if (changed === 0) throw new IdentityStoreError('not_pending', 'the role proposal is already decided');
      return {
        ...proposal,
        status: 'approved',
        decidedBy: store.userKey.toWire(reviewerDb),
        decidedAt: at,
      };
    }, true);
  }

  denyRoleProposal(id: string, reviewerId: string, at: Date): Promise<StoredRoleProposal> {
    if (!this.hasRoleProposals()) return Promise.reject(this.noRoleProposals());
    let proposalTenant: string | undefined;
    try {
      proposalTenant = this.activeProposalTenant(true);
    } catch (error) {
      return Promise.reject(error);
    }
    const proposalDb = this.proposalKey.toDB(id);
    if (proposalDb === undefined) return Promise.reject(this.notFound('role proposal'));
    const reviewerDb = this.userKey.toDB(reviewerId);
    if (reviewerDb === undefined) return Promise.reject(this.notFound('user'));
    const store = this;
    const t = this.t;
    const pTenantAnd = proposalTenant !== undefined ? ` AND p.${t.proposalTenant} = ?` : '';
    const rawTenantAnd = proposalTenant !== undefined ? ` AND ${t.proposalTenant} = ?` : '';
    const pTenantParams: SqlParam[] = proposalTenant !== undefined ? [proposalTenant] : [];
    if (this.runner.batch) {
      const batch = this.runner.batch.bind(this.runner);
      return batch([
        { kind: 'rows', sql: `SELECT ${this.proposalColumns()} FROM ${t.proposal} p WHERE p.${t.proposalId} = ?${pTenantAnd}`, params: [proposalDb, ...pTenantParams] },
        {
          kind: 'exec',
          sql: `UPDATE ${t.proposal} SET ${t.proposalStatus} = ?, ${t.proposalDecidedBy} = ?, ${t.proposalDecidedAt} = ? WHERE ${t.proposalId} = ?${rawTenantAnd} AND ${t.proposalStatus} = ?`,
          params: ['denied', reviewerDb, timeParam(at), proposalDb, ...pTenantParams, 'pending'],
        },
      ]).then(([found, decided]) => {
        if (found!.rows.length === 0) throw store.notFound('role proposal');
        const proposal = store.proposalOf(found!.rows[0]!);
        if (proposal.status !== 'pending' || decided!.changes === 0) {
          throw new IdentityStoreError('not_pending', 'the role proposal is already decided');
        }
        return {
          ...proposal,
          status: 'denied',
          decidedBy: store.userKey.toWire(reviewerDb),
          decidedAt: at,
        };
      });
    }
    return this.run(function* () {
      const lock = store.dialect === 'postgres' ? ' FOR UPDATE' : '';
      const found = yield* rows(
        `SELECT ${store.proposalColumns()} FROM ${t.proposal} p WHERE p.${t.proposalId} = ?${pTenantAnd}${lock}`,
        [proposalDb, ...pTenantParams]
      );
      if (found.length === 0) throw store.notFound('role proposal');
      const proposal = store.proposalOf(found[0]!);
      if (proposal.status !== 'pending') throw new IdentityStoreError('not_pending', 'the role proposal is already decided');
      const changed = yield* exec(
        `UPDATE ${t.proposal} SET ${t.proposalStatus} = ?, ${t.proposalDecidedBy} = ?, ${t.proposalDecidedAt} = ? WHERE ${t.proposalId} = ?${rawTenantAnd} AND ${t.proposalStatus} = ?`,
        ['denied', reviewerDb, timeParam(at), proposalDb, ...pTenantParams, 'pending']
      );
      if (changed === 0) throw new IdentityStoreError('not_pending', 'the role proposal is already decided');
      return {
        ...proposal,
        status: 'denied',
        decidedBy: store.userKey.toWire(reviewerDb),
        decidedAt: at,
      };
    }, true);
  }

  hasTenants(): boolean {
    return this.t.tenantTable !== '';
  }

  hasTenantMembers(): boolean {
    return this.t.memberTable !== '';
  }

  async isTenantMember(tenantId: string, userId: string): Promise<boolean> {
    return (await this.tenantMembership(tenantId, userId)) !== null;
  }

  tenantMembership(tenantId: string, userId: string): Promise<TenantMembership | null> {
    if (!this.hasTenantMembers() || tenantId === '') return Promise.resolve(null);
    const userDb = this.userKey.toDB(userId);
    if (userDb === undefined) return Promise.resolve(null);
    const t = this.t;
    return this.run(function* () {
      const found = yield* rows(
        `SELECT ${t.memberGuest === '' ? '0' : t.memberGuest} AS "user_guest" FROM ${t.memberTable} WHERE ${t.memberTenant} = ? AND ${t.memberUser} = ? AND ${t.memberRevokedAt} IS NULL LIMIT 1`,
        [tenantId, userDb]
      );
      return found.length > 0 ? { guest: guestOf(found[0]!).guest === true } : null;
    });
  }

  resolveTenantByHost(host: string): Promise<string | null> {
    const t = this.t;
    if (t.tenantTable === '' || t.tenantHost === '') return Promise.resolve(null);
    const normalized = normalizeTenantHost(host);
    if (normalized === '') return Promise.resolve(null);
    return this.run(function* () {
      const found = yield* rows(
        `SELECT ${t.tenantKey} AS "tenant_key" FROM ${t.tenantTable} WHERE lower(${t.tenantHost}) = ? LIMIT 1`,
        [normalized]
      );
      return found.length > 0 ? textOf(found[0]!.tenant_key) : null;
    });
  }

  resolveTenantByKey(key: string): Promise<string | null> {
    const t = this.t;
    if (t.tenantTable === '' || key === '') return Promise.resolve(null);
    return this.run(function* () {
      const found = yield* rows(
        `SELECT ${t.tenantKey} AS "tenant_key" FROM ${t.tenantTable} WHERE ${t.tenantKey} = ? LIMIT 1`,
        [key]
      );
      return found.length > 0 ? textOf(found[0]!.tenant_key) : null;
    });
  }
}

answersMembership(SqlIdentityStore.prototype.isTenantMember);

/**
 * A login's address as the email channel identity a store writes for it
 * holds it (#815): trimmed and in lower case, or undefined for a login
 * with no @, which has none (identity_parity.json's loginAddresses).
 */
export function loginAddress(login: string): string | undefined {
  const address = login.trim().toLowerCase();
  return address.includes('@') ? address : undefined;
}

/**
 * A row's user_guest as a user's guest flag (#1360): present only when it is
 * set. What is no boolean of either dialect is a guest, who sees less.
 */
export function guestOf(row: SqlRow): { guest?: true } {
  const value = row.user_guest;
  return value === undefined || value === false || value === 0 || value === 0n ? {} : { guest: true };
}

/** Whether error is a Postgres or SQLite UNIQUE constraint refusal. */
function isUniqueConstraintError(error: unknown): boolean {
  if (typeof error === 'object' && error !== null && (error as { code?: unknown }).code === '23505') return true;
  const message = error instanceof Error ? error.message : String(error);
  return /UNIQUE constraint failed/iu.test(message);
}

/** Orders roles by name, in byte order, the same in every dialect and database collation. */
function sortRoles(roles: StoredRole[]): StoredRole[] {
  return roles.sort((a, b) => compareCodePoints(a.name, b.name));
}
