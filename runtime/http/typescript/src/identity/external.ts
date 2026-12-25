import { NoTenantError, currentTenant, withSystemBypass } from '../tenancy.js';
import type { DirectorySettings } from './directory.js';
import { DISABLED_MESSAGE, identityForbidden, pendingApproval } from './errors.js';
import { invitationAddress } from './invitationstore.js';
import { isStoreError, type ExternalSubject, type ExternalUserRecord, type IdentityStore, type LoginIdentityTrust, type StoredUser } from './store.js';
import type { Transport } from './token.js';

/*
Users an OIDC issuer signs in (#1323). The project's auth provider verifies
the request's credential and says who the token is about (ExternalSignIn,
ExternalCaller); ExternalUsers finds their row in the User table by the
issuer and the subject, creates it at their first sign-in, and keeps its
login and name as the token has them. When the issuer's directory keeps the
users (ExternalSignIn.directory), it alone creates them and writes their
login and name, and a caller with no row is refused. The caller's permissions are the
token's. The row decides who they are, and whether they may call at all: it
is read on every request, so a user an administrator disables is refused at
the next one, whatever their token or cookie says.
*/

/** The caller a verified external token is about. */
export interface ExternalCaller extends ExternalSubject {
  /** The token's email claim. */
  readonly email?: string;
  /** Whether the token says the issuer verified that address: its email_verified claim is the boolean true. */
  readonly emailVerified: boolean;
  /** What the token calls the person. */
  readonly name?: string;
  /** When the token was issued, in seconds after the Unix epoch. */
  readonly issuedAt?: number;
  /** The permissions the token carries, which are the principal's. */
  readonly permissions: readonly string[];
  /** The token's claims, as the principal's claims have them. */
  readonly claims: Readonly<Record<string, unknown>>;
  /** The issuer's grant the token is of, which the access log records. */
  readonly credential?: { readonly kind: 'oauth'; readonly id: string };
  /** The token is a client's own, not a person's: no user stands for it. */
  readonly client: boolean;
  /** bearer for a token in the Authorization header, cookie for one in a session cookie. */
  readonly transport: Transport;
}

/** The credential headers of a request, null for one it does not have. */
export interface ExternalCredentials {
  readonly authorization: string | null;
  readonly cookie: string | null;
}

/** What an identity service whose users sign in with an external issuer authenticates with. createOidcSignIn makes one. */
export interface ExternalSignIn {
  /**
   * Whether a first sign-in whose email address is a user's login already
   * signs in as that user, when the issuer verified the address.
   */
  readonly linkByEmail: boolean;
  /**
   * The issuer's directory, when it creates the users: a sign-in then
   * finds a row or is refused, and linkByEmail is the directory's to act
   * on. Absent when a first sign-in creates its user.
   */
  readonly directory?: DirectorySettings;
  /** The caller the credential is about, null for a request with none; a credential that does not verify is a 401 problem. */
  authenticate(credentials: ExternalCredentials): Promise<ExternalCaller | null>;
}

/** The user an ExternalCaller is. */
export interface ExternalUser {
  readonly id: string;
  readonly login: string;
  readonly name: string;
}

/** The user an ExternalCaller is, with what the service claims invitations and marks guests by (#1360). */
export interface ExternalUserSignedIn extends ExternalUser {
  /** The user's login, when it is the address the token's issuer says it verified (#1360): what an invitation may be claimed by. */
  readonly verifiedLogin?: string;
  /** Whether this is their first request, or their first since EXTERNAL_TOUCH_INTERVAL_SECONDS: the sign-in of a session the issuer keeps. */
  readonly signingIn: boolean;
  /** The user's row says they are a guest (#1360). */
  readonly guest?: boolean;
}

export interface ExternalUsersOptions {
  readonly store: IdentityStore;
  readonly linkByEmail: boolean;
  /** The trust a login's email identity is written with (#815); unverified when absent. */
  readonly identityTrust?: LoginIdentityTrust;
  readonly now?: () => Date;
  /** Whether the issuer's directory creates the users and writes their login and name, and no sign-in does. */
  readonly directory?: boolean;
}

/**
 * How often a subject's lastSeenAt is written, and how often claims the
 * store refused (an address that is another user's login, a name out of
 * bounds) are tried again.
 */
export const EXTERNAL_TOUCH_INTERVAL_SECONDS = 300;

// The most subjects whose newest claims are kept in memory. A subject that
// falls out costs one write that was already refused, at most.
const SEEN_LIMIT = 10_000;

/** What a subject's newest token said, and when the store refused it. */
interface SeenClaims {
  readonly issuedAt: number;
  readonly refused?: string;
  readonly at: number;
}

const FIRST_SIGN_IN_WITHOUT_EMAIL = 'A first sign-in needs an email address, and the token has no email claim';
const FIRST_SIGN_IN_BAD_EMAIL = "A first sign-in needs an email address, and this project does not accept the token's email claim as a login";
const EMAIL_TAKEN = "A user has the token's email address as their login already, and this sign-in is not linked to them";
const CLIENT_TOKEN = "The token is a client's own, and only a person signs in as a user";
const NOT_IN_DIRECTORY = "The issuer's directory has not added the user here";

/** Finds, creates and updates the users an external issuer signs in. */
export class ExternalUsers {
  private readonly store: IdentityStore;
  private readonly linkByEmail: boolean;
  private readonly identityTrust: LoginIdentityTrust;
  private readonly now: () => Date;
  private readonly directory: boolean;
  private readonly seen = new Map<string, SeenClaims>();

  constructor(options: ExternalUsersOptions) {
    if (!options.store.hasExternalIdentities?.()) {
      throw new Error("identity: signing users in with an external issuer needs the UserExternalIdentity table, which the store's identity descriptor does not name");
    }
    this.store = options.store;
    this.linkByEmail = options.linkByEmail;
    this.identityTrust = options.identityTrust ?? 'unverified';
    this.now = options.now ?? (() => new Date());
    this.directory = options.directory === true;
  }

  /**
   * The user caller is. Their first sign-in creates the row, with the
   * token's email address as the login; a later one writes a changed
   * address or name, and keeps the old address when the new one is another
   * user's login. A first sign-in without an address, one whose address is
   * the login of a user it may not be linked to, a client's own token, and
   * a user who is disabled or waits for approval are 403. Under a
   * directory, so is any caller with no row, and the row stays as the
   * directory wrote it.
   */
  async resolve(caller: ExternalCaller): Promise<ExternalUser> {
    const { id, login, name } = await this.signedIn(caller);
    return { id, login, name };
  }

  /** resolve, with whether this request signs the user in, by which verified address, and whether they are a guest. */
  async signedIn(caller: ExternalCaller): Promise<ExternalUserSignedIn> {
    if (caller.client) throw identityForbidden(CLIENT_TOKEN);
    const now = this.now();
    const external: ExternalSubject = { issuer: caller.issuer, subject: caller.subject };
    const known = await this.find(external);
    const { user, lastSeenAt } = known ?? (await this.signUp(caller, external, now));
    if (user.disabled) throw identityForbidden(DISABLED_MESSAGE);
    if (user.pending) throw pendingApproval();
    const interval = EXTERNAL_TOUCH_INTERVAL_SECONDS * 1000;
    const stale = lastSeenAt === null || now.getTime() - lastSeenAt.getTime() >= interval;
    if (stale) {
      await this.store.touchExternalIdentity!(external, now, new Date(now.getTime() - interval));
    }
    const { login, name } = this.directory ? user : await this.update(user, caller, now);
    const verified = caller.emailVerified && caller.email !== undefined ? invitationAddress(caller.email) : undefined;
    return {
      id: user.id,
      login,
      name,
      signingIn: stale || known === undefined,
      ...(verified !== undefined && verified === invitationAddress(login) ? { verifiedLogin: verified } : {}),
      ...(user.guest ? { guest: true } : {}),
    };
  }

  private async find(external: ExternalSubject): Promise<ExternalUserRecord | undefined> {
    try {
      return await this.store.findExternalUser!(external);
    } catch (error) {
      if (isStoreError(error, 'not_found')) return undefined;
      throw error;
    }
  }

  /** The user of a subject no user has yet: a new one, or the one whose verified address it is. */
  private async signUp(caller: ExternalCaller, external: ExternalSubject, now: Date): Promise<ExternalUserRecord> {
    if (this.directory) throw identityForbidden(NOT_IN_DIRECTORY);
    if (caller.email === undefined) throw identityForbidden(FIRST_SIGN_IN_WITHOUT_EMAIL);
    let refusal: unknown;
    try {
      return { user: await this.create(caller.email, caller.name ?? '', external, now, await this.invited(caller, now)), lastSeenAt: now };
    } catch (error) {
      if (isStoreError(error, 'invalid_login')) throw identityForbidden(FIRST_SIGN_IN_BAD_EMAIL);
      if (!isStoreError(error, 'login_taken') && !isStoreError(error, 'external_identity_taken')) throw error;
      refusal = error;
    }
    // Another request of the same person's first sign-in may have created
    // them since the read: theirs is the one user.
    const created = await this.find(external);
    if (created) return created;
    if (!isStoreError(refusal, 'login_taken')) throw refusal;
    if (!this.linkByEmail || !caller.emailVerified) throw identityForbidden(EMAIL_TAKEN);
    try {
      await this.store.linkExternalIdentity!(caller.email, external, now);
    } catch (error) {
      if (!isStoreError(error, 'external_identity_taken') && !isStoreError(error, 'not_found')) throw error;
    }
    const linked = await this.find(external);
    if (!linked) throw identityForbidden(EMAIL_TAKEN);
    return linked;
  }

  /**
   * Whether the user a first sign-in creates is a guest (#1360): one whose
   * verified address an invitation waits for, in a schema that marks guests
   * by the user's row. With tenants the membership the claim writes says so.
   */
  private async invited(caller: ExternalCaller, now: Date): Promise<boolean> {
    if (!caller.emailVerified || this.store.hasTenantMembers?.()) return false;
    return ((await this.store.invitations?.()?.open(caller.email!, now)) ?? []).length > 0;
  }

  private async create(login: string, name: string, external: ExternalSubject, now: Date, guest: boolean): Promise<StoredUser> {
    const user = { login, name, passwordHash: '', at: now, identityTrust: this.identityTrust, external, guest };
    try {
      return await this.store.createUser(user);
    } catch (error) {
      // A name the schema refuses keeps no one out: they are called by
      // their login, as a user who registers without a name is.
      if (name === '' || !isStoreError(error, 'invalid_name')) throw error;
      return this.store.createUser({ ...user, name: '' });
    }
  }

  /** Writes the token's address and name when they differ from the user's, and answers what the user has now. */
  private async update(user: StoredUser, caller: ExternalCaller, now: Date): Promise<{ login: string; name: string }> {
    const held = { login: user.login, name: user.name };
    const key = `${caller.issuer}\n${caller.subject}`;
    const issuedAt = caller.issuedAt ?? 0;
    const seen = this.seen.get(key);
    // A person holds more than one live token at once, and the older of two
    // must not put an old address back.
    if (seen && issuedAt < seen.issuedAt) return held;
    const login = caller.email !== undefined && normalize(caller.email) !== normalize(user.login) ? caller.email : undefined;
    const name = caller.name !== undefined && caller.name.trim() !== user.name ? caller.name : undefined;
    const claims = JSON.stringify([login ?? null, name ?? null]);
    if (login === undefined && name === undefined) {
      this.remember(key, { issuedAt, at: now.getTime() });
      return held;
    }
    if (seen?.refused === claims && now.getTime() - seen.at < EXTERNAL_TOUCH_INTERVAL_SECONDS * 1000) return held;
    const changed = login === undefined ? held.login : await this.changeLogin(user, login, now);
    const updated = { login: changed ?? held.login, name: name === undefined ? held.name : await this.rename(user, name) };
    // The address waits for the person's next request in a tenant.
    if (changed === undefined) return updated;
    const refused = (login !== undefined && updated.login === held.login) || (name !== undefined && updated.name === held.name);
    this.remember(key, { issuedAt, at: now.getTime(), ...(refused ? { refused: claims } : {}) });
    return updated;
  }

  /**
   * The user's login once it changes, the one they have when the store
   * refuses it, or undefined when it is a row of a tenant's table (#923) and
   * the request is in no tenant.
   */
  private async changeLogin(user: StoredUser, login: string, now: Date): Promise<string | undefined> {
    const change = () => this.store.changeLogin!(user.id, login, this.identityTrust, now);
    try {
      // The store reads the user's roles with the change. A request of no
      // tenant names none to read tenant-scoped ones in.
      const changed = await (currentTenant() ? change() : withSystemBypass(change));
      return changed.login;
    } catch (error) {
      if (isStoreError(error, 'login_taken') || isStoreError(error, 'invalid_login')) return user.login;
      if (error instanceof NoTenantError) return undefined;
      throw error;
    }
  }

  private async rename(user: StoredUser, name: string): Promise<string> {
    try {
      return await this.store.renameUser!(user.id, name);
    } catch (error) {
      if (isStoreError(error, 'invalid_name')) return user.name;
      throw error;
    }
  }

  private remember(key: string, seen: SeenClaims): void {
    this.seen.delete(key);
    this.seen.set(key, seen);
    if (this.seen.size > SEEN_LIMIT) this.seen.delete(this.seen.keys().next().value!);
  }
}

function normalize(login: string): string {
  return login.trim().toLowerCase();
}
