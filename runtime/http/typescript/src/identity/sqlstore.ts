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

/** The guarded statements of one change, and how to read their answer. */
export interface Plan<T> {
  readonly writes: readonly SqlStatement[];
  readonly answer: (results: readonly SqlBatchResult[]) => SqlWork<T>;
}

/**
 * A fixed statement list can answer from its results alone. A plan may
 * also read first (including Postgres locks) and read back after writing.
 * On D1 those reads are outside the atomic batch, so the statements must
 * guard their own writes. Interactive runners keep even the answer in the
 * transaction: a refusal there rolls back the writes.
 */
export function change<T>(runner: SqlRunner, plan: () => SqlWork<Plan<T>>): Promise<T>;
export function change<T>(runner: SqlRunner, writes: readonly SqlStatement[], answer: (results: readonly SqlBatchResult[]) => T): Promise<T>;
export async function change<T>(
  runner: SqlRunner,
  plan: (() => SqlWork<Plan<T>>) | readonly SqlStatement[],
  answer?: (results: readonly SqlBatchResult[]) => T
): Promise<T> {
  if (runner.batch) {
    const { writes, answer: readBack } = typeof plan === 'function' ? await runner.run(plan, false) : { writes: plan, answer: undefined };
    const results = writes.length === 0 ? [] : await runner.batch(writes);
    return readBack ? runner.run(() => readBack(results), false) : answer!(results);
  }
  return runner.run(function* () {
    const { writes, answer: readBack } = typeof plan === 'function' ? yield* plan() : { writes: plan, answer: undefined };
    const results: SqlBatchResult[] = [];
    for (const stmt of writes) {
      if (stmt.kind === 'rows') results.push({ rows: yield* rows(stmt.sql, stmt.params), changes: 0 });
      else results.push({ rows: [], changes: yield* exec(stmt.sql, stmt.params) });
    }
    return readBack ? yield* readBack(results) : answer!(results);
  }, true);
}

export function read(sql: string, params: readonly SqlParam[] = []): SqlStatement {
  return { kind: 'rows', sql, params };
}

export function write(sql: string, params: readonly SqlParam[] = []): SqlStatement {
  return { kind: 'exec', sql, params };
}

export function* rows(sql: string, params: readonly SqlParam[] = []): SqlWork<SqlRow[]> {
  return (yield read(sql, params)) as SqlRow[];
}

export function* exec(sql: string, params: readonly SqlParam[] = []): SqlWork<number> {
  return (yield write(sql, params)) as number;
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

  private run<T>(work: () => SqlWork<T>): Promise<T> {
    return this.runner.run(work, false);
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
    return change(this.runner, function* (): SqlWork<Plan<StoredUser>> {
      let first = user.first;
      // Only candidates need the grant-table lock. Recheck eligibility in
      // every guarded statement, also on D1 where only the batch is atomic.
      if (first && store.dialect === 'postgres') {
        if (yield* store.noGrant(grantTenant)) yield* exec(`LOCK TABLE ${t.grant} IN SHARE ROW EXCLUSIVE MODE`);
        else first = undefined;
      }
      const at = timeParam(user.at);
      const tenantFilter = grantTenant !== undefined ? ` WHERE ${t.grantTenant} = ?` : '';
      const tenantParams = grantTenant !== undefined ? [grantTenant] : [];
      const eligible = `NOT EXISTS (SELECT 1 FROM ${t.grant}${tenantFilter})`;
      const byLogin = `u.${t.userLogin} = ?`;
      const pending = store.dialect === 'postgres' ? 'CAST(? AS TIMESTAMPTZ)' : '?';
      // Let the database generate the key, including a custom non-UUID key.
      // The unique login identifies this insert for the rest of the plan.
      // A duplicate must abort the whole plan before any dependent writes.
      const writes = [
        read(`INSERT INTO ${t.user} (${columns}) VALUES (${values}) RETURNING ${t.userKey} AS "user_key"`, params),
        (first ? read : write)(
          `INSERT INTO ${t.credential} (${t.credentialUser}, ${t.passwordHash}, ${t.passwordChangedAt}, ${t.pendingAt}) ` +
            `SELECT u.${t.userKey}, ?, ?, ${first ? `CASE WHEN ${eligible} THEN NULL ELSE ${pending} END` : pending} ` +
            `FROM ${t.user} u WHERE ${byLogin}${first ? ` RETURNING ${t.pendingAt} AS "pending_at"` : ''}`,
          [user.passwordHash, at, ...(first ? tenantParams : []), user.pending ? at : null, login]
        ),
      ];
      const identity = store.loginIdentityStatement(undefined, login, user.identityTrust ?? 'unverified', user.at);
      if (identity) writes.push(identity);
      if (user.external) {
        // A racing sign-in of the same subject breaks the unique index and
        // rolls back the user, credential and channel identity as well.
        writes.push(write(
          `INSERT INTO ${t.external} (${t.externalUser}, ${t.externalIssuer}, ${t.externalSubject}, ${t.externalCreatedAt}, ${t.externalLastSeenAt}) ` +
            `SELECT u.${t.userKey}, ?, ?, ?, ? FROM ${t.user} u WHERE ${byLogin}`,
          [user.external.issuer, user.external.subject, at, at, login]
        ));
      }
      const grant = (role: string, permissions: readonly string[], administrator: boolean) => {
        const guard = administrator ? ` AND ${eligible}` : '';
        const extra = administrator ? tenantParams : [];
        writes.push(write(
          `INSERT INTO ${t.role} (${t.roleName}, ${t.rolePermissions}) ` +
            `SELECT ?, ${store.permissionsWrite()} FROM ${t.user} u WHERE ${byLogin}${guard} ON CONFLICT (${t.roleName}) DO NOTHING`,
          [role, JSON.stringify(permissions), login, ...extra]
        ));
        writes.push(store.grantInsert(
          grantTenant,
          `u.${t.userKey}, r.${t.roleKey}, ? FROM ${t.user} u JOIN ${t.role} r ON r.${t.roleName} = ? WHERE ${byLogin}${guard}`,
          [at, role, login, ...extra]
        ));
      };
      if (first) {
        // Membership must precede the grant which ends eligibility.
        const membership = store.administratorMembership(grantTenant, user.at, `${byLogin} AND ${eligible}`, [login, ...tenantParams]);
        if (membership) writes.push(membership);
        grant(first.role, first.permissions, true);
      }
      for (const role of roles) grant(role, [], false);
      const readsRoles = roles.length > 0 || first !== undefined;
      if (readsRoles) {
        writes.push(read(
          `${store.roleSelect()} JOIN ${t.grant} g ON r.${t.roleKey} = g.${t.grantRole} JOIN ${t.user} u ON u.${t.userKey} = g.${t.grantUser} ` +
            `WHERE ${grantTenant !== undefined ? `g.${t.grantTenant} = ? AND ` : ''}${byLogin}`,
          [...tenantParams, login]
        ));
      }
      return {
        writes,
        *answer(results) {
          const id = store.userKey.toWire(results[0]!.rows[0]!.user_key);
          const pendingAt = results[1]!.rows[0]?.pending_at;
          const pending = first ? pendingAt !== null && pendingAt !== undefined : user.pending === true;
          const held = readsRoles ? sortRoles(results.at(-1)!.rows.map(row => store.roleOfRow(row))) : [];
          return { id, login, name, disabled: false, pending, roles: held, ...(guest ? { guest: true } : {}) };
        },
      };
    }).catch(async error => {
      if (isUniqueConstraintError(error) && (await this.run(() => this.exists(t.user, t.userLogin, login)))) {
        throw new IdentityStoreError('login_taken', 'the login is taken', { cause: error });
      }
      throw await this.externalConflict(error, user.external);
    });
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

  /** A unique conflict on an existing issuer subject is external_identity_taken. */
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
    const t = this.t;
    const lock = this.dialect === 'postgres' ? ' FOR UPDATE' : '';
    // Serialize two links to the same user before checking the issuer.
    return change(this.runner, [
      read(`SELECT 1 AS "one" FROM ${t.user} WHERE ${t.userLogin} = ?${lock}`, [parsed]),
      write(
        `INSERT INTO ${t.external} (${t.externalUser}, ${t.externalIssuer}, ${t.externalSubject}, ${t.externalCreatedAt}, ${t.externalLastSeenAt}) ` +
          `SELECT u.${t.userKey}, ?, ?, ?, ? FROM ${t.user} u WHERE u.${t.userLogin} = ? ` +
          `AND NOT EXISTS (SELECT 1 FROM ${t.external} x WHERE x.${t.externalUser} = u.${t.userKey} AND x.${t.externalIssuer} = ?) ` +
          `ON CONFLICT (${t.externalIssuer}, ${t.externalSubject}) DO NOTHING`,
        [external.issuer, external.subject, timeParam(at), timeParam(at), parsed, external.issuer]
      ),
    ], ([found, written]) => {
      if (found!.rows.length === 0) throw this.notFound('user');
      if (written!.changes === 0) throw this.externalTaken();
    });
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

  approveUser(userId: string): Promise<void> {
    const key = this.userKey.toDB(userId);
    if (key === undefined) return Promise.reject(this.notFound('user'));
    const t = this.t;
    return change(this.runner, [
      this.userExists(key),
      write(`UPDATE ${t.credential} SET ${t.pendingAt} = NULL WHERE ${t.credentialUser} = ? AND ${t.pendingAt} IS NOT NULL`, [key]),
    ], ([found, updated]) => {
      if (found!.rows.length === 0) throw this.notFound('user');
      if (updated!.changes === 0) throw new IdentityStoreError('not_pending', 'the user is not pending');
    });
  }

  private userExists(key: string): SqlStatement {
    const t = this.t;
    return read(`SELECT 1 AS "one" FROM ${t.user} WHERE ${t.userKey} = ?`, [key]);
  }

  private changeUser(key: string, writes: SqlStatement[]): Promise<void> {
    return change(this.runner, [this.userExists(key), ...writes], ([found]) => {
      if (found!.rows.length === 0) throw this.notFound('user');
    });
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
    const t = this.t;
    return this.changeUser(key, [
      write(
        `INSERT INTO ${t.credential} (${t.credentialUser}, ${t.passwordHash}, ${t.passwordChangedAt}) ` +
          `SELECT ${t.userKey}, ?, ? FROM ${t.user} WHERE ${t.userKey} = ? ` +
          `ON CONFLICT (${t.credentialUser}) DO UPDATE SET ${t.passwordHash} = excluded.${t.passwordHash}, ${t.passwordChangedAt} = excluded.${t.passwordChangedAt}`,
        [passwordHash, timeParam(at), key]
      ),
      this.revokeSessionsStatement(key, keep, at),
    ]);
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
    const t = this.t;
    if (!disabled) {
      return this.changeUser(key, [write(`UPDATE ${t.credential} SET ${t.disabledAt} = NULL WHERE ${t.credentialUser} = ?`, [key])]);
    }
    const time = timeParam(at);
    // A user without a credential gets one with no matching password.
    return this.changeUser(key, [
      write(
        `INSERT INTO ${t.credential} (${t.credentialUser}, ${t.passwordHash}, ${t.passwordChangedAt}, ${t.disabledAt}) ` +
          `SELECT ${t.userKey}, '', ?, ? FROM ${t.user} WHERE ${t.userKey} = ? ` +
          `ON CONFLICT (${t.credentialUser}) DO UPDATE SET ${t.disabledAt} = excluded.${t.disabledAt}`,
        [time, time, key]
      ),
      ...this.revokeStatements(key, at),
    ]);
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
   * During creation the key is generated by the database and is read
   * from the just-inserted user, whose login is unique.
   */
  private loginIdentityStatement(key: string | undefined, login: string, trust: LoginIdentityTrust, at: Date): SqlStatement | undefined {
    const t = this.t;
    const address = loginAddress(login);
    if (t.identity === '' || address === undefined) return undefined;
    const { cols, vals, params } = this.loginIdentityRow(key, address, trust, at);
    const insert = `INSERT INTO ${t.identity} (${cols.join(', ')})`;
    return key === undefined
      ? write(`${insert} SELECT ${vals.join(', ')} FROM ${t.user} u WHERE u.${t.userLogin} = ?`, [...params, login])
      : write(`${insert} VALUES (${vals.join(', ')})`, params);
  }

  /** The columns of a login's email identity, and what an insert gives each. */
  private loginIdentityRow(key: string | undefined, address: string, trust: LoginIdentityTrust, at: Date): { cols: string[]; vals: string[]; params: SqlParam[] } {
    const t = this.t;
    const cols = [t.identityKind, t.identityAddress, t.identityPrincipalKind, t.identityPrincipal, t.identityTrust, t.identityVerifiedAt, t.identityCreatedAt];
    const params: SqlParam[] = ['email', address, 'user', ...(key === undefined ? [] : [key]), trust, trust === 'entered' ? timeParam(at) : null, timeParam(at)];
    if (t.identityTenant !== '') {
      cols.push(t.identityTenant);
      params.push(...this.inIdentityTenant().params);
    }
    const vals = cols.map(col => (col === t.identityPrincipal && key === undefined ? `u.${t.userKey}` : '?'));
    if (t.identityLoginOwned !== '') {
      cols.push(t.identityLoginOwned);
      vals.push(this.boolTrue());
    }
    return { cols, vals, params };
  }

  /**
   * Normalize in TypeScript against the actual stored spelling. The read
   * locks the user on Postgres. D1 must read before the batch, so every
   * write also checks that exact spelling, independently of the column's
   * collation. Replan once if another sign-in changed it in between.
   */
  private onLogin<T>(key: string, build: (login: string, current: SqlStatement) => Plan<T>): Promise<T> {
    const t = this.t;
    const lock = this.dialect === 'postgres' ? ' FOR UPDATE' : '';
    const exact = this.dialect === 'postgres' ? `CAST(${t.userLogin} AS TEXT)` : `${t.userLogin} COLLATE BINARY`;
    const stale = new Error('identity: the login changed during the operation');
    const store = this;
    const once = () => change(this.runner, function* (): SqlWork<Plan<T>> {
      const [row] = yield* rows(`SELECT ${t.userLogin} AS "login" FROM ${t.user} WHERE ${t.userKey} = ?${lock}`, [key]);
      if (!row) throw store.notFound('user');
      const login = textOf(row.login);
      const current = read(`SELECT 1 AS "one" FROM ${t.user} WHERE ${t.userKey} = ? AND ${exact} = ?`, [key, login]);
      const plan = build(login, current);
      return {
        writes: [current, ...plan.writes],
        *answer([held, ...results]) {
          if (held!.rows.length === 0) throw stale;
          return yield* plan.answer(results);
        },
      };
    });
    return once().catch(error => {
      if (error === stale) return once();
      throw error;
    });
  }

  loginIdentity(userId: string, trust: LoginIdentityTrust, at: Date): Promise<StoredLoginIdentity | null> {
    if (!this.hasLoginIdentities()) return Promise.resolve(null);
    const key = this.userKey.toDB(userId);
    if (key === undefined) return Promise.reject(this.notFound('user'));
    const t = this.t;
    const store = this;
    return this.onLogin<StoredLoginIdentity | null>(key, (login, current) => {
      const address = loginAddress(login);
      if (address === undefined) return { writes: [], *answer() { return null; } };
      const writes = this.loginChangeStatements(key, undefined, login, trust, at, current);
      const tenant = this.inIdentityTenant();
      writes.push(read(
        `SELECT ${t.identityId} AS "identity_id", ${t.identityTrust} AS "identity_trust" FROM ${t.identity} ` +
          `WHERE ${t.identityKind} = ? AND ${t.identityAddress} = ? AND ${t.identityPrincipal} = ? AND ${t.identityRevokedAt} IS NULL${tenant.sql} ` +
          `ORDER BY ${t.identityCreatedAt}, ${t.identityId} LIMIT 1`,
        ['email', address, key, ...tenant.params]
      ));
      return {
        writes,
        *answer(results) {
          const row = results.at(-1)!.rows[0]!;
          return { id: store.identityKey.toWire(row.identity_id), address, trust: textOf(row.identity_trust) };
        },
      };
    });
  }

  async changeLogin(userId: string, newLogin: string, trust: LoginIdentityTrust, at: Date): Promise<StoredUser> {
    const parsed = this.parseNewLogin(newLogin);
    const key = this.userKey.toDB(userId);
    if (key === undefined) throw this.notFound('user');
    const t = this.t;
    const store = this;
    try {
      return await this.onLogin(key, (login, current) => {
        const writes: SqlStatement[] = [];
        if (parsed !== this.normalizeStoredLogin(login)) {
          // Both the identity writes and the final login update depend on
          // the old login still being current and the new one being free.
          const eligible = read(
            `${current.sql} AND NOT EXISTS (SELECT 1 FROM ${t.user} WHERE ${t.userLogin} = ? AND ${t.userKey} <> ?)`,
            [...current.params, parsed, key]
          );
          writes.push(...this.loginChangeStatements(key, login, parsed, trust, at, eligible));
          writes.push(write(
            `UPDATE ${t.user} SET ${t.userLogin} = ? WHERE ${t.userKey} = ? AND EXISTS (${eligible.sql})`,
            [parsed, key, ...eligible.params]
          ));
        }
        const updated = writes.length - 1;
        const index = writes.push(read(`${this.userSelect()} WHERE u.${t.userKey} = ?`, [key])) - 1;
        const roles = this.rolesStatement(key);
        if (roles) writes.push(roles);
        return {
          writes,
          *answer(results) {
            const row = results[index]!.rows[0];
            if (!row) throw store.notFound('user');
            if (updated >= 0 && results[updated]!.changes === 0) throw new IdentityStoreError('login_taken', 'the login is taken');
            const held = roles ? sortRoles(results.at(-1)!.rows.map(r => store.roleOfRow(r))) : [];
            return { ...store.loginRecordOf(row).user, roles: held };
          },
        };
      });
    } catch (error) {
      if (isUniqueConstraintError(error)) throw new IdentityStoreError('login_taken', 'the login is taken', { cause: error });
      throw error;
    }
  }

  /**
   * Revoke old login-owned addresses (or a legacy login's address), and
   * insert the new identity only if the user has none for that address.
   * A sign-in has no old login and leaves app-managed identities alone.
   */
  private loginChangeStatements(
    key: string,
    oldLogin: string | undefined,
    login: string,
    trust: LoginIdentityTrust,
    at: Date,
    guard?: SqlStatement
  ): SqlStatement[] {
    const t = this.t;
    const address = loginAddress(login);
    if (!this.hasLoginIdentities() || address === undefined) return [];
    const tenant = this.inIdentityTenant();
    const writes: SqlStatement[] = [];
    const oldAddress = oldLogin === undefined ? undefined : loginAddress(oldLogin);
    const revoke: string[] = [];
    if (t.identityLoginOwned !== '') revoke.push(`${t.identityLoginOwned} = ${this.boolTrue()}`);
    if (oldAddress !== undefined) revoke.push(`${t.identityAddress} = ?`);
    const condition = guard ? ` AND EXISTS (${guard.sql})` : '';
    const extra = guard?.params ?? [];
    if (revoke.length > 0) {
      writes.push(write(
        `UPDATE ${t.identity} SET ${t.identityRevokedAt} = ? ` +
          `WHERE ${t.identityPrincipal} = ? AND ${t.identityKind} = ? AND ${t.identityRevokedAt} IS NULL ` +
          `AND ${t.identityAddress} <> ? AND (${revoke.join(' OR ')})${tenant.sql}${condition}`,
        [timeParam(at), key, 'email', address, ...(oldAddress === undefined ? [] : [oldAddress]), ...tenant.params, ...extra]
      ));
    }
    const { cols, vals, params } = this.loginIdentityRow(key, address, trust, at);
    writes.push(write(
      `INSERT INTO ${t.identity} (${cols.join(', ')}) SELECT ${vals.join(', ')} ` +
        `WHERE NOT EXISTS (SELECT 1 FROM ${t.identity} WHERE ${t.identityKind} = ? AND ${t.identityAddress} = ? ` +
        `AND ${t.identityPrincipal} = ? AND ${t.identityRevokedAt} IS NULL${tenant.sql})${condition}`,
      [...params, 'email', address, key, ...tenant.params, ...extra]
    ));
    return writes;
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

  private rolesStatement(key: string): SqlStatement | undefined {
    if (!this.hasRoles()) return undefined;
    const t = this.t;
    const tenant = this.activeGrantTenant(false);
    return read(
      `${this.roleSelect()} JOIN ${t.grant} g ON r.${t.roleKey} = g.${t.grantRole} WHERE ${tenant !== undefined ? `g.${t.grantTenant} = ? AND ` : ''}g.${t.grantUser} = ?`,
      tenant !== undefined ? [tenant, key] : [key]
    );
  }

  /** The roles the user with the database key key holds, by name. */
  private *rolesOfUser(key: string): SqlWork<StoredRole[]> {
    const query = this.rolesStatement(key);
    if (!query) return [];
    return sortRoles((yield* rows(query.sql, query.params)).map(row => this.roleOfRow(row)));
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
    const t = this.t;
    const taken = `SELECT 1 AS "one" FROM ${t.role} WHERE ${t.roleName} = ? AND ${t.roleKey} <> ?`;
    return change(this.runner, [
      read(`SELECT 1 AS "one" FROM ${t.role} WHERE ${t.roleKey} = ?`, [key]),
      read(taken, [name, key]),
      read(
        `UPDATE ${t.role} SET ${t.roleName} = ?, ${t.rolePermissions} = ${this.permissionsWrite()} ` +
          `WHERE ${t.roleKey} = ? AND NOT EXISTS (${taken}) ` +
          `RETURNING ${t.roleKey} AS "role_key", ${t.roleName} AS "role_name", ${this.permissionsRead('')} AS "role_permissions"`,
        [name, JSON.stringify(permissions), key, name, key]
      ),
    ], ([found, collision, updated]) => {
      if (found!.rows.length === 0) throw this.notFound('role');
      if (collision!.rows.length > 0) throw new IdentityStoreError('role_name_taken', 'the role name is taken');
      if (updated!.rows.length === 0) throw this.notFound('role');
      return this.roleOfRow(updated!.rows[0]!);
    });
  }

  deleteRole(id: string): Promise<void> {
    if (!this.hasRoles()) return Promise.reject(this.noRoles());
    const key = this.roleKey.toDB(id);
    if (key === undefined) return Promise.reject(this.notFound('role'));
    const t = this.t;
    return change(this.runner, [
      write(`DELETE FROM ${t.grant} WHERE ${t.grantRole} = ?`, [key]),
      write(`DELETE FROM ${t.role} WHERE ${t.roleKey} = ?`, [key]),
    ], ([, deleted]) => {
      if (deleted!.changes === 0) throw this.notFound('role');
    });
  }

  grantRole(userId: string, roleId: string, at: Date): Promise<void> {
    return this.changeGrant(userId, roleId, { at });
  }

  revokeRole(userId: string, roleId: string): Promise<void> {
    return this.changeGrant(userId, roleId, null);
  }

  /** A grant's columns and values, including the active tenant when scoped. */
  private grantInsert(tenant: string | undefined, select: string, params: readonly SqlParam[]): SqlStatement {
    const t = this.t;
    const columns = (tenant !== undefined ? `${t.grantTenant}, ` : '') + `${t.grantUser}, ${t.grantRole}`;
    return write(
      `INSERT INTO ${t.grant} (${columns}, ${t.grantedAt}) SELECT ${tenant !== undefined ? '?, ' : ''}${select} ON CONFLICT (${columns}) DO NOTHING`,
      tenant !== undefined ? [tenant, ...params] : params
    );
  }

  /** Grant at the given time, or revoke an existing grant. */
  private async changeGrant(userId: string, roleId: string, grant: { at: Date } | null): Promise<void> {
    if (!this.hasRoles()) throw this.noRoles();
    const tenant = this.activeGrantTenant(true);
    const user = this.userKey.toDB(userId);
    if (user === undefined) throw this.notFound('user');
    const role = this.roleKey.toDB(roleId);
    if (role === undefined) throw this.notFound('role');
    const t = this.t;
    const statement = grant !== null
      ? this.grantInsert(
          tenant,
          `u.${t.userKey}, r.${t.roleKey}, ? FROM ${t.user} u CROSS JOIN ${t.role} r WHERE u.${t.userKey} = ? AND r.${t.roleKey} = ?`,
          [timeParam(grant.at), user, role]
        )
      : write(
          `DELETE FROM ${t.grant} WHERE ${tenant !== undefined ? `${t.grantTenant} = ? AND ` : ''}${t.grantUser} = ? AND ${t.grantRole} = ?`,
          tenant !== undefined ? [tenant, user, role] : [user, role]
        );
    return change(this.runner, [
      this.userExists(user),
      read(`SELECT 1 AS "one" FROM ${t.role} WHERE ${t.roleKey} = ?`, [role]),
      statement,
    ], ([userFound, roleFound]) => {
      if (userFound!.rows.length === 0) throw this.notFound('user');
      if (roleFound!.rows.length === 0) throw this.notFound('role');
    });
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
    const t = this.t;
    const tenantColPrefix = proposalTenant !== undefined ? `${t.proposalTenant}, ` : '';
    const tenantValPrefix = proposalTenant !== undefined ? '?, ' : '';
    const tenantParams: SqlParam[] = proposalTenant !== undefined ? [proposalTenant] : [];
    const target = targetUserDb !== null
      ? this.userExists(targetUserDb)
      : read(`SELECT 1 AS "one" FROM ${t.role} WHERE ${t.roleName} = ? AND ${t.roleKey} <> ?`, [roleName, roleDb]);
    const checks = [
      read(`SELECT 1 AS "one" FROM ${t.role} WHERE ${t.roleKey} = ?`, [roleDb]),
      this.userExists(proposerDb),
      target,
    ];
    // The same predicates guard the insert and identify which refusal to
    // return. A grant needs its target user, an edit needs an unused name.
    const guards = checks.map(check => `${check === target && roleName !== null ? 'NOT ' : ''}EXISTS (${check.sql})`);
    const insertParams: SqlParam[] = [...tenantParams, np.kind, 'pending', roleDb, targetUserDb, roleName];
    if (perms !== null) insertParams.push(JSON.stringify(perms));
    insertParams.push(proposerDb, timeParam(np.proposedAt), ...checks.flatMap(check => check.params));
    const insert = read(
      `INSERT INTO ${t.proposal} (${tenantColPrefix}${t.proposalKind}, ${t.proposalStatus}, ${t.proposalRole}, ${t.proposalUser}, ${t.proposalRoleName}, ${t.proposalPermissions}, ${t.proposalProposedBy}, ${t.proposalProposedAt}) ` +
        `SELECT ${tenantValPrefix}?, ?, ?, ?, ?, ${perms === null ? 'NULL' : this.permissionsWrite()}, ?, ? WHERE ${guards.join(' AND ')} RETURNING ${t.proposalId} AS "proposal_id"`,
      insertParams
    );
    return change(this.runner, [...checks, insert], ([role, proposer, checked, result]) => {
      if (role!.rows.length === 0) throw this.notFound('role');
      if (proposer!.rows.length === 0) throw this.notFound('user');
      if (targetUserDb !== null && checked!.rows.length === 0) throw this.notFound('user');
      if (roleName !== null && checked!.rows.length > 0) throw new IdentityStoreError('role_name_taken', 'the role name is taken');
      const inserted = result!.rows;
      if (inserted.length === 0) throw this.notFound('role proposal');
      return {
        id: this.proposalKey.toWire(inserted[0]!.proposal_id),
        kind: np.kind,
        status: 'pending',
        roleId: this.roleKey.toWire(roleDb),
        userId: targetUserDb !== null ? this.userKey.toWire(targetUserDb) : null,
        roleName,
        permissions: perms,
        proposedBy: this.userKey.toWire(proposerDb),
        proposedAt: np.proposedAt,
        decidedBy: null,
        decidedAt: null,
      };
    });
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
    const t = this.t;
    const pTenantAnd = proposalTenant !== undefined ? ` AND p.${t.proposalTenant} = ?` : '';
    const rawTenantAnd = proposalTenant !== undefined ? ` AND ${t.proposalTenant} = ?` : '';
    const pTenantParams: SqlParam[] = proposalTenant !== undefined ? [proposalTenant] : [];
    const lock = this.dialect === 'postgres' ? ' FOR UPDATE OF p' : '';
    const emptyPermissions = this.dialect === 'postgres' ? 'ARRAY[]::text[]' : "'[]'";
    const atParam = timeParam(at);
    return change(this.runner, [
      {
        kind: 'rows',
        sql:
          `SELECT ${this.proposalColumns()}, ` +
          `EXISTS (SELECT 1 FROM ${t.role} r WHERE r.${t.roleKey} = p.${t.proposalRole}) AS "role_exists", ` +
          `EXISTS (SELECT 1 FROM ${t.user} u WHERE u.${t.userKey} = p.${t.proposalUser}) AS "user_exists", ` +
          `EXISTS (SELECT 1 FROM ${t.role} r WHERE r.${t.roleName} = p.${t.proposalRoleName} AND r.${t.roleKey} <> p.${t.proposalRole}) AS "name_taken" ` +
          `FROM ${t.proposal} p WHERE p.${t.proposalId} = ?${pTenantAnd}${lock}`,
        params: [proposalDb, ...pTenantParams],
      },
      {
        kind: 'exec',
        sql:
          `UPDATE ${t.role} ` +
          `SET ${t.roleName} = (SELECT p.${t.proposalRoleName} FROM ${t.proposal} p WHERE p.${t.proposalId} = ?${pTenantAnd}), ` +
          `${t.rolePermissions} = COALESCE((SELECT p.${t.proposalPermissions} FROM ${t.proposal} p WHERE p.${t.proposalId} = ?${pTenantAnd}), ${emptyPermissions}) ` +
          `WHERE ${t.roleKey} = (` +
          `SELECT p.${t.proposalRole} FROM ${t.proposal} p ` +
          `WHERE p.${t.proposalId} = ?${pTenantAnd} AND p.${t.proposalStatus} = 'pending' AND p.${t.proposalKind} = 'updateRole' ` +
          `AND p.${t.proposalProposedBy} <> ? AND p.${t.proposalRoleName} IS NOT NULL ` +
          `AND NOT EXISTS (SELECT 1 FROM ${t.role} r2 WHERE r2.${t.roleName} = p.${t.proposalRoleName} AND r2.${t.roleKey} <> p.${t.proposalRole}))`,
        params: [proposalDb, ...pTenantParams, proposalDb, ...pTenantParams, proposalDb, ...pTenantParams, reviewerDb],
      },
      this.grantInsert(
        grantTenant,
        `p.${t.proposalUser}, p.${t.proposalRole}, ? FROM ${t.proposal} p ` +
          `WHERE p.${t.proposalId} = ?${pTenantAnd} AND p.${t.proposalStatus} = 'pending' AND p.${t.proposalKind} = 'grantRole' ` +
          `AND p.${t.proposalProposedBy} <> ? AND p.${t.proposalUser} IS NOT NULL ` +
          `AND EXISTS (SELECT 1 FROM ${t.user} u WHERE u.${t.userKey} = p.${t.proposalUser}) ` +
          `AND EXISTS (SELECT 1 FROM ${t.role} r WHERE r.${t.roleKey} = p.${t.proposalRole})`,
        [atParam, proposalDb, ...pTenantParams, reviewerDb]
      ),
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
    ], ([stateRes, , , decidedRes]) => {
      if (stateRes!.rows.length === 0) throw this.notFound('role proposal');
      const row = stateRes!.rows[0]!;
      const proposal = this.proposalOf(row);
      if (proposal.status !== 'pending') throw new IdentityStoreError('not_pending', 'the role proposal is already decided');
      if (textOf(row.proposal_proposed_by) === reviewerDb) {
        throw new IdentityStoreError('self_approval', 'the proposer cannot approve their own role proposal');
      }
      if (proposal.kind === 'updateRole') {
        if (proposal.roleName === null) throw this.notFound('role proposal');
        if (Number(row.role_exists) !== 1) throw this.notFound('role');
        if (Number(row.name_taken) === 1) throw new IdentityStoreError('role_name_taken', 'the role name is taken');
      } else if (proposal.kind === 'grantRole') {
        if (row.proposal_user === null || row.proposal_user === undefined) throw this.notFound('role proposal');
        if (Number(row.user_exists) !== 1) throw this.notFound('user');
        if (Number(row.role_exists) !== 1) throw this.notFound('role');
      } else {
        throw new Error(`identity: unknown role proposal kind ${JSON.stringify(proposal.kind)}`);
      }
      if (decidedRes!.changes === 0) throw new IdentityStoreError('not_pending', 'the role proposal is already decided');
      return {
        ...proposal,
        status: 'approved',
        decidedBy: this.userKey.toWire(reviewerDb),
        decidedAt: at,
      };
    });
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
    const t = this.t;
    const pTenantAnd = proposalTenant !== undefined ? ` AND p.${t.proposalTenant} = ?` : '';
    const rawTenantAnd = proposalTenant !== undefined ? ` AND ${t.proposalTenant} = ?` : '';
    const pTenantParams: SqlParam[] = proposalTenant !== undefined ? [proposalTenant] : [];
    const lock = this.dialect === 'postgres' ? ' FOR UPDATE OF p' : '';
    return change(this.runner, [
      { kind: 'rows', sql: `SELECT ${this.proposalColumns()} FROM ${t.proposal} p WHERE p.${t.proposalId} = ?${pTenantAnd}${lock}`, params: [proposalDb, ...pTenantParams] },
      {
        kind: 'exec',
        sql: `UPDATE ${t.proposal} SET ${t.proposalStatus} = ?, ${t.proposalDecidedBy} = ?, ${t.proposalDecidedAt} = ? WHERE ${t.proposalId} = ?${rawTenantAnd} AND ${t.proposalStatus} = ?`,
        params: ['denied', reviewerDb, timeParam(at), proposalDb, ...pTenantParams, 'pending'],
      },
    ], ([found, decided]) => {
      if (found!.rows.length === 0) throw this.notFound('role proposal');
      const proposal = this.proposalOf(found!.rows[0]!);
      if (proposal.status !== 'pending' || decided!.changes === 0) {
        throw new IdentityStoreError('not_pending', 'the role proposal is already decided');
      }
      return {
        ...proposal,
        status: 'denied',
        decidedBy: this.userKey.toWire(reviewerDb),
        decidedAt: at,
      };
    });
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
