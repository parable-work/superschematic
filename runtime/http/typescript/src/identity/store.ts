/*
The identity runtime's storage (D50): the tables the core owns (sessions,
credentials, API keys, role grants) and the project's user and role tables.
Every id is in its key scalar's wire form: an Identity.UUID key is its
base62 form, as the generated types write it. sqlstore.ts implements it
over Postgres and SQLite from the schema's identity descriptor; a
deployment may pass another.
*/

/** Why a store refused an operation, which the service turns into a problem. */
export type IdentityStoreErrorKind =
  /** No row has the id, token hash or login, or the user has no live API key with the id. */
  | 'not_found'
  /** Another user has the login, in the login column's case rule. */
  | 'login_taken'
  /** Another role has the name. */
  | 'role_name_taken'
  /** The schema has no UserRole table. */
  | 'no_roles'
  /** The descriptor names no API key table (D114). */
  | 'no_api_keys'
  /** The descriptor's API key table omits allowedOrigins or allowedAddresses columns. */
  | 'no_api_key_bindings'
  /** The descriptor names no role proposal table (#625). */
  | 'no_role_proposals'
  /** The proposer attempted to approve their own role proposal (#625). */
  | 'self_approval'
  /** The login scalar does not parse the login, or the login field's Validate rules refuse it (#1035). */
  | 'invalid_login'
  /** The name scalar does not parse a display name the store would write. */
  | 'invalid_name'
  /** The issuer's subject is another user's already, or the user already signs in as another subject of the issuer (#1323). */
  | 'external_identity_taken'
  /** The descriptor names no external identity table (#1323). */
  | 'no_external_identities'
  /** The schema has no @team table for the directory's groups (#1323). */
  | 'no_directory_teams'
  /** Another team has the name, or the external id, the directory sync would write (#1323). */
  | 'team_taken'
  /** A row the app keeps holds the team the directory sync would delete (#1323). */
  | 'team_in_use'
  /** A member the directory sync would write is neither a user nor a team of the directory's (#1323). */
  | 'invalid_member'
  /** approveUser found the user not waiting for approval (D81), or a role proposal is already decided (#625). */
  | 'not_pending';

export class IdentityStoreError extends Error {
  constructor(
    readonly kind: IdentityStoreErrorKind,
    message: string,
    options?: { cause?: unknown }
  ) {
    super(`identity: ${message}`, options);
    this.name = 'IdentityStoreError';
  }
}

/** Whether error is a store's refusal of kind. */
export function isStoreError(error: unknown, kind: IdentityStoreErrorKind): error is IdentityStoreError {
  return error instanceof IdentityStoreError && error.kind === kind;
}

/** A role row. */
export interface StoredRole {
  readonly id: string;
  readonly name: string;
  readonly permissions: readonly string[];
}

export type RoleProposalKind = 'updateRole' | 'grantRole';
export type RoleProposalStatus = 'pending' | 'approved' | 'denied';

/** A UserRoleProposal row (#625). */
export interface StoredRoleProposal {
  readonly id: string;
  readonly kind: RoleProposalKind;
  readonly status: RoleProposalStatus;
  readonly roleId: string;
  readonly userId: string | null;
  readonly roleName: string | null;
  readonly permissions: readonly string[] | null;
  readonly proposedBy: string;
  readonly proposedAt: Date;
  readonly decidedBy: string | null;
  readonly decidedAt: Date | null;
}

/** A pending role proposal a store creates (#625). */
export interface NewRoleProposal {
  readonly kind: RoleProposalKind;
  readonly roleId: string;
  readonly userId?: string;
  readonly roleName?: string;
  readonly permissions?: readonly string[];
  readonly proposedBy: string;
  readonly proposedAt: Date;
}

/** A user as the identity routes show one. */
export interface StoredUser {
  readonly id: string;
  readonly login: string;
  readonly name: string;
  /** The user's credential has disabledAt set. */
  readonly disabled: boolean;
  /** The user's credential has pendingAt set: they wait for an administrator's approval (D81). */
  readonly pending: boolean;
  /** The roles the user holds, by name: getUser and listUsers fill them in, other methods leave them empty. */
  readonly roles: readonly StoredRole[];
  /**
   * The user's row says they are a guest (#1360), by the field the User trait
   * names; absent otherwise, and when the schema marks guests in its
   * @tenantMembers table alone, which tenantMembership reads.
   */
  readonly guest?: boolean;
}

/** An active membership of a tenant (#1360). */
export interface TenantMembership {
  /** The member is a guest: not one of everyone, whom an audience names to be shown a row. */
  readonly guest: boolean;
}

/** A user and the password hash they sign in with. */
export interface LoginRecord {
  readonly user: StoredUser;
  /** The credential's PHC string: empty when the user has no credential, or one with no password. */
  readonly passwordHash: string;
}

/** A session row. */
export interface StoredSession {
  readonly id: string;
  readonly userId: string;
  readonly createdAt: Date;
  readonly expiresAt: Date;
  readonly lastSeenAt: Date | null;
  readonly revokedAt: Date | null;
}

/** A session and its user. */
export interface SessionRecord {
  readonly session: StoredSession;
  readonly user: StoredUser;
}

/** An API key row (D114). */
export interface StoredApiKey {
  readonly id: string;
  readonly userId: string;
  readonly name: string;
  /** Trailing display hint of the key's token; null when absent. */
  readonly tokenHint: string | null;
  /**
   * The permissions the key was made with. Null means every permission its
   * user holds; a list, empty included, means the ones it names.
   */
  readonly permissions: readonly string[] | null;
  /** HTTP origins allowed to use the key; null for any origin. */
  readonly allowedOrigins: readonly string[] | null;
  /** Client IPs or CIDRs allowed to use the key; null for any address. */
  readonly allowedAddresses: readonly string[] | null;
  readonly createdAt: Date;
  readonly expiresAt: Date;
  readonly lastUsedAt: Date | null;
  readonly revokedAt: Date | null;
}

/** An API key and its user. */
export interface ApiKeyRecord {
  readonly apiKey: StoredApiKey;
  readonly user: StoredUser;
}

/** A user a store creates, with their credential. */
export interface NewUser {
  /** The login as the caller gave it; the store parses it with the login scalar. */
  readonly login: string;
  /** The display name, written when the name column is not the login's, once the name scalar parses it. Empty means the parsed login. */
  readonly name: string;
  readonly passwordHash: string;
  readonly at: Date;
  /** Writes pendingAt: the user waits for an administrator's approval (approveUser) before they sign in (D81). */
  readonly pending?: boolean;
  /** The names of the roles the user is granted with their row, each created with no permissions when no role has the name (D81). */
  readonly roles?: readonly string[];
  /**
   * When no role grant exists yet, makes the user the database's first
   * administrator, as identity bootstrap would (D81): never pending, and
   * granted role, created with permissions when no role has the name,
   * beside roles. Two users created at once make one administrator. When
   * role grants are a tenant's rows (#923) the user is the first of the
   * active tenant, and with a @tenantMembers table a member of it, no guest.
   */
  readonly first?: { readonly role: string; readonly permissions: readonly string[] };
  /**
   * The trust the login's email identity is written with (#815), in the
   * same transaction, when the descriptor names a channel identity table
   * and the login is an email address: unverified when absent, entered for
   * @userSessions({ emailConfirmation: "trusted" }).
   */
  readonly identityTrust?: LoginIdentityTrust;
  /**
   * The issuer's subject the user signs in as (#1323), written in the
   * same transaction with lastSeenAt set to at. A subject that is another
   * user's refuses external_identity_taken, and no user is created.
   */
  readonly external?: ExternalSubject;
  /** Makes the user a guest (#1360), in a schema whose User trait names the field; no field, no guest. */
  readonly guest?: boolean;
}

/** Who a person is to the OIDC issuer they sign in with (#1323): its iss and their sub there. */
export interface ExternalSubject {
  readonly issuer: string;
  readonly subject: string;
}

/** The user an issuer's subject signs in as (#1323), as findExternalUser answers it. */
export interface ExternalUserRecord {
  readonly user: StoredUser;
  /** When the subject last called, to touchExternalIdentity's interval; null before the first write. */
  readonly lastSeenAt: Date | null;
}

/** The trust a login's email identity is written with (#815). */
export type LoginIdentityTrust = 'unverified' | 'entered';

/** A user's live email channel identity for their login (#815), as loginIdentity answers it. */
export interface StoredLoginIdentity {
  /** The channel identity's id, in its key's wire form, which the notifier's startVerification and confirmIdentity take. */
  readonly id: string;
  /** The address, normalised: the login in lower case. */
  readonly address: string;
  /** unverified, verified or entered. */
  readonly trust: string;
}

/** A session a store creates. */
export interface NewSession {
  readonly userId: string;
  readonly tokenHash: string;
  readonly createdAt: Date;
  readonly expiresAt: Date;
}

/** An API key a store creates (D114). newApiKey makes the key's text, whose hashToken is tokenHash. */
export interface NewApiKeyRow {
  readonly userId: string;
  readonly name: string;
  readonly tokenHash: string;
  /** Optional display hint of the key's token. */
  readonly tokenHint?: string | null;
  /** The permissions the key names, written as a role's are. Null writes null: every permission its user holds. */
  readonly permissions: readonly string[] | null;
  /** Optional HTTP origins allowed to use the key. */
  readonly allowedOrigins?: readonly string[] | null;
  /** Optional client IPs or CIDRs allowed to use the key. */
  readonly allowedAddresses?: readonly string[] | null;
  readonly createdAt: Date;
  readonly expiresAt: Date;
}

import type { DirectoryStore } from './directorystore.js';
import type { InvitationStore } from './invitationstore.js';
import type { OAuthStore } from './oauthstore.js';

/**
 * The storage interface. Mutations the user model ties together run in one
 * transaction: setPassword with its revocations, setDisabled with the
 * revocations of a disable, of sessions and API keys alike, createUser with
 * the credential, and deleteRole with the role's grants. A refusal is an
 * IdentityStoreError.
 */
export interface IdentityStore {
  /** Scope token lookup, membership, touch and roles to one connection.
   * The supplied store is valid only during the callback. */
  withAuthentication?<T>(read: (store: IdentityStore) => Promise<T>): Promise<T>;
  /** The user whose login equals login once the login scalar parses it, with their password hash. */
  findLogin(login: string): Promise<LoginRecord>;
  /** findLogin by the user's id. */
  findCredential(userId: string): Promise<LoginRecord>;
  /** The user with id and their roles. */
  getUser(id: string): Promise<StoredUser>;
  /** Every user with their roles, by login. */
  listUsers(): Promise<StoredUser[]>;
  /**
   * Creates a user and their credential, and grants them NewUser's roles,
   * in one transaction; the database generates the user's key. The user
   * it returns holds the roles it granted, and is pending when it wrote
   * pendingAt. Roles without a UserRole table refuse no_roles.
   */
  createUser(user: NewUser): Promise<StoredUser>;
  /**
   * Whether the descriptor names a channel identity table where a login
   * that is an email address is written (#815).
   */
  hasLoginIdentities?(): boolean;
  /**
   * The user's live email identity for their login (#815): the row of the
   * channel identity table of kind email whose address is the login and
   * whose principal is the user, not revoked. A user with none has one
   * written with trust, as a sign-in does for a user created before the
   * table was, or whose login changed: a new row, which takes no trust
   * from the old address's. Null when the store has no such table, or the
   * login is not an email address; a user that does not exist is
   * not_found.
   */
  loginIdentity?(userId: string, trust: LoginIdentityTrust, at: Date): Promise<StoredLoginIdentity | null>;
  /**
   * Updates the user's login atomically and syncs their login-owned email
   * channel identity (#815): revokes any live login-owned or old-login
   * email identity row, and inserts a new login-owned row for the new
   * address with trust if no live row already exists for it. Changing to
   * the same normalised login is an idempotent no-op. A taken login is
   * login_taken, an unparseable login is invalid_login, and a missing user
   * is not_found.
   */
  changeLogin?(userId: string, newLogin: string, trust: LoginIdentityTrust, at: Date): Promise<StoredUser>;

  /**
   * Whether the descriptor names the UserExternalIdentity table (#1323),
   * which holds who a user is to the issuer they sign in with. Without
   * one, the four methods below, and createUser with external, refuse
   * no_external_identities.
   */
  hasExternalIdentities?(): boolean;
  /**
   * The user the issuer's subject signs in as, in one read by the table's
   * unique index; not_found for a subject no user has. One who left the
   * issuer's directory reads as disabled, whatever their credential says. The roles are left
   * empty: such a user's permissions are their token's.
   */
  findExternalUser?(external: ExternalSubject): Promise<ExternalUserRecord>;
  /**
   * Makes the subject the user's whose login equals login once the login
   * scalar parses it. A login no user has is not_found. A subject that is
   * a user's already, or a user who signs in as another subject of the
   * same issuer, is external_identity_taken; two links of one user at once
   * make one.
   */
  linkExternalIdentity?(login: string, external: ExternalSubject, at: Date): Promise<void>;
  /** Sets the subject's lastSeenAt to at when it is null or before staleBefore, so concurrent requests write it once. */
  touchExternalIdentity?(external: ExternalSubject, at: Date, staleBefore: Date): Promise<void>;
  /**
   * Writes the user's display name, once the name scalar parses it, and
   * answers what the user is now called. A name the scalar refuses is
   * invalid_name. A schema whose name is the login keeps the login.
   */
  renameUser?(userId: string, name: string): Promise<string>;
  /** Clears the credential's pendingAt (D81); a user who is not pending refuses not_pending. */
  approveUser(userId: string): Promise<void>;

  /** Writes the user's password hash and passwordChangedAt, and revokes the user's sessions but keepSession (none when empty). */
  setPassword(userId: string, passwordHash: string, at: Date, keepSession: string): Promise<void>;
  /** Replaces the user's password hash when it is still oldHash, keeping passwordChangedAt: the same password at a new cost. */
  rehashPassword(userId: string, oldHash: string, newHash: string): Promise<void>;
  /**
   * Sets the credential's disabledAt to at, or clears it. Disabling also
   * revokes the user's sessions and their live API keys, which enabling
   * does not bring back.
   */
  setDisabled(userId: string, disabled: boolean, at: Date): Promise<void>;

  /** Creates a session; the database generates its key. */
  createSession(session: NewSession): Promise<StoredSession>;
  /** The session whose token hash is tokenHash, and its user. */
  findSession(tokenHash: string): Promise<SessionRecord>;
  /** Sets lastSeenAt to at when it is null or before staleBefore, so concurrent requests write it once. */
  touchSession(sessionId: string, at: Date, staleBefore: Date): Promise<void>;
  /** Sets the session's revokedAt when it is null. */
  revokeSession(sessionId: string, at: Date): Promise<void>;
  /**
   * The user's sessions that are not revoked, newest first: by createdAt
   * descending, then by the database's key descending (#656).
   */
  listSessions(userId: string): Promise<StoredSession[]>;
  /**
   * Sets revokedAt on the user's session with sessionId when it is null
   * (#656). A session that does not exist, is another user's or is revoked
   * already is not_found.
   */
  revokeUserSession(userId: string, sessionId: string, at: Date): Promise<void>;
  /** Revokes every live session of the user but exceptSession (none when empty). */
  revokeUserSessions(userId: string, exceptSession: string, at: Date): Promise<void>;

  /**
   * Whether the descriptor names an API key table (D114). Without one,
   * findApiKey refuses not_found and the other API key methods no_api_keys.
   */
  hasApiKeys(): boolean;
  /** Creates an API key; the database generates its key. */
  createApiKey(key: NewApiKeyRow): Promise<StoredApiKey>;
  /** The API key whose token hash is tokenHash, and its user. */
  findApiKey(tokenHash: string): Promise<ApiKeyRecord>;
  /** Sets lastUsedAt to at when it is null or before staleBefore, so concurrent requests write it once. */
  touchApiKey(keyId: string, at: Date, staleBefore: Date): Promise<void>;
  /**
   * The user's API keys that are not revoked, expired ones included, newest
   * first: by createdAt descending, then by the database's key descending.
   */
  listApiKeys(userId: string): Promise<StoredApiKey[]>;
  /**
   * Sets revokedAt on the user's API key with keyId when it is null. A key
   * that does not exist, is another user's or is revoked already is
   * not_found.
   */
  revokeApiKey(userId: string, keyId: string, at: Date): Promise<void>;
  /**
   * Atomically replaces tokenHash and tokenHint on the user's live
   * (non-revoked, non-expired at now) API key with keyId, returning the
   * updated row or not_found.
   */
  rotateApiKey(userId: string, keyId: string, tokenHash: string, tokenHint: string | null, now: Date): Promise<StoredApiKey>;

  /**
   * The OAuth authorization server's storage (#695), over the same
   * database; undefined when the descriptor names no OAuth tables, or for
   * a store that keeps none. Disabling a user revokes their OAuth grants
   * with their sessions and API keys.
   */
  oauth?(): OAuthStore | undefined;

  /**
   * The storage of the users and teams an issuer's directory keeps (#1323),
   * over the same database; undefined when the descriptor's
   * externalIdentity has no deactivatedAt and removedAt, or for a store
   * that keeps none.
   */
  directory?(): DirectoryStore | undefined;

  /** Whether the schema has a UserRole table. Without one, userRoles answers none and the other role methods refuse no_roles. */
  hasRoles(): boolean;
  /** The roles the user holds, by name. */
  userRoles(userId: string): Promise<StoredRole[]>;
  /** Every role, by name. */
  listRoles(): Promise<StoredRole[]>;
  getRole(id: string): Promise<StoredRole>;
  createRole(name: string, permissions: readonly string[]): Promise<StoredRole>;
  /** Rewrites a role's name and permissions. */
  updateRole(id: string, name: string, permissions: readonly string[]): Promise<StoredRole>;
  /** Deletes a role and its grants. */
  deleteRole(id: string): Promise<void>;
  /** Grants the user the role; a role already held stays granted. A user or role that does not exist is not_found. */
  grantRole(userId: string, roleId: string, at: Date): Promise<void>;
  /** Revokes the role from the user; one not held stays revoked. A user or role that does not exist is not_found. */
  revokeRole(userId: string, roleId: string): Promise<void>;

  /** Whether the descriptor names a role proposal table (#625). */
  hasRoleProposals?(): boolean;
  /** Inserts a pending role edit or grant proposal (#625). */
  createRoleProposal?(proposal: NewRoleProposal): Promise<StoredRoleProposal>;
  /** Lists role proposals newest first, optionally filtered by status (#625). */
  listRoleProposals?(status?: RoleProposalStatus): Promise<StoredRoleProposal[]>;
  /** Atomically verifies pending status, refuses self-approval, applies the change, and marks approved (#625). */
  approveRoleProposal?(id: string, reviewerId: string, at: Date): Promise<StoredRoleProposal>;
  /** Atomically verifies pending status and marks denied (#625). */
  denyRoleProposal?(id: string, reviewerId: string, at: Date): Promise<StoredRoleProposal>;

  /** Whether the descriptor declares a @tenant table, which resolveTenantByKey reads (#1269). */
  hasTenants?(): boolean;
  /** Whether the descriptor declares a @tenantMembers table (#923). */
  hasTenantMembers?(): boolean;
  /** Whether userId holds an active, non-revoked membership row in tenantId (#923). */
  isTenantMember?(tenantId: string, userId: string): Promise<boolean>;
  /**
   * userId's active, non-revoked membership of tenantId, and null without
   * one (#1360). A store without it is asked isTenantMember, and its members
   * are no guests: one whose schema marks guests must have it.
   */
  tenantMembership?(tenantId: string, userId: string): Promise<TenantMembership | null>;
  /**
   * The invitations a sign-in claims (#1360), over the same database;
   * undefined when the descriptor names no @invitations table, or for a
   * store that keeps none.
   */
  invitations?(): InvitationStore | undefined;
  /** Resolves a normalized request Host to a tenant key using the descriptor's @tenant table (#923). */
  resolveTenantByHost?(host: string): Promise<string | null>;
  /** Resolves a tenant key directly against the descriptor's @tenant table (#923). */
  resolveTenantByKey?(key: string): Promise<string | null>;
}

/** The isTenantMember that tenantMembership alone answers: the runtime's own stores'. */
const answeredByMembership = new WeakSet<object>();

/** Marks check as asking nothing that the store's tenantMembership does not. */
export function answersMembership(check: NonNullable<IdentityStore['isTenantMember']>): void {
  answeredByMembership.add(check);
}

/**
 * userId's active membership of tenantId, from a store that may know no
 * guests (#1360). isTenantMember still decides who is a member where a
 * project has its own, over the runtime's store too: it may refuse one the
 * table holds, or admit one it does not, who is no guest. tenantMembership
 * then says only whether a member is a guest.
 */
export async function membershipOf(store: IdentityStore, tenantId: string, userId: string): Promise<TenantMembership | null> {
  const check = store.isTenantMember;
  if (store.tenantMembership && (!check || answeredByMembership.has(check))) return store.tenantMembership(tenantId, userId);
  if (!(await check!.call(store, tenantId, userId))) return null;
  return (await store.tenantMembership?.(tenantId, userId)) ?? { guest: false };
}
