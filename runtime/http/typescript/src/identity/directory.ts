import { createHash, timingSafeEqual } from 'node:crypto';
import type {
  DirectoryList,
  DirectoryPage,
  DirectoryStore,
  DirectoryTeam,
  DirectoryTeamChange,
  DirectoryTeamFilter,
  DirectoryUser,
  DirectoryUserChange,
  DirectoryUserFilter,
} from './directorystore.js';
import type { ExternalSignIn } from './external.js';
import type { PushDeviceRevoker } from './service.js';
import { IdentityStoreError, type IdentityStore, type LoginIdentityTrust } from './store.js';

/*
The issuer's directory as the one writer of an API's users, and of the
teams it keeps (#1323). UserDirectory is what both ways in share: the SCIM
routes, which the issuer calls (scim.ts), and sync, which reads the
directory through a function of the project's and writes what differs.
*/

/** The directory an ExternalSignIn's issuer keeps, on a service whose users it alone creates. */
export interface DirectorySettings {
  /** The issuer the directory's users sign in with: the iss of their tokens. */
  readonly issuer: string;
  /**
   * The bearer secret of the SCIM routes, at least DIRECTORY_SECRET_MIN_LENGTH
   * characters. Without one the routes are not mounted. It opens no other
   * route, and no user's token opens these.
   */
  readonly secret?: string;
}

/** The fewest characters a SCIM secret has. */
export const DIRECTORY_SECRET_MIN_LENGTH = 32;

export interface UserDirectoryOptions extends DirectorySettings {
  readonly store: DirectoryStore;
  /** Whether a user of the project's who has the login of one the directory creates becomes them, when they are nobody at the issuer. */
  readonly link: boolean;
  readonly identityTrust: LoginIdentityTrust;
  readonly now: () => Date;
  /** Runs after a user is disabled or leaves the directory. */
  readonly disabled?: (userId: string) => Promise<void>;
}

/** A user as a directory lists them. */
export interface DirectoryUserEntry {
  /** Who the issuer says they are: the sub their tokens will carry. */
  readonly subject: string;
  readonly login: string;
  /** What they are called; their login when absent. */
  readonly name?: string;
  /** False for a user who may not sign in; true when absent. */
  readonly active?: boolean;
}

/** A group as a directory lists it. */
export interface DirectoryGroupEntry {
  /** The group's id at the issuer, by which a later listing finds its team. */
  readonly externalId: string;
  readonly name: string;
  /** The subjects of its members who are users. */
  readonly users?: readonly string[];
  /** The external ids of its members that are groups. */
  readonly groups?: readonly string[];
}

/** What a project's function reads of a directory. */
export interface DirectoryListing {
  readonly users: readonly DirectoryUserEntry[];
  /** The groups; absent when the function reads none, which leaves every team as it is. */
  readonly groups?: readonly DirectoryGroupEntry[];
  /**
   * Whether users, and groups when it is there, are all the directory has.
   * Only a complete listing takes out a user or a team it does not name.
   */
  readonly complete: boolean;
}

/** What a sync did not write, and why. */
export interface DirectoryRefusal {
  readonly kind: 'user' | 'group' | 'member';
  /** The user's subject or the group's external id; for a member, the group's. */
  readonly id: string;
  readonly reason: string;
}

/** What a sync wrote. */
export interface DirectorySyncResult {
  readonly users: { readonly created: number; readonly updated: number; readonly removed: number; readonly unchanged: number };
  readonly teams: { readonly created: number; readonly updated: number; readonly deleted: number; readonly unchanged: number };
  readonly refused: readonly DirectoryRefusal[];
}

/** The rows one read of a sync takes. */
const PAGE = 500;

/** The store's refusals of what a directory says, which a sync reports and passes over; any other failure ends it. */
const REFUSALS = new Set(['login_taken', 'external_identity_taken', 'invalid_login', 'invalid_name', 'team_taken', 'team_in_use', 'invalid_member']);

function reasonOf(error: unknown): string {
  if (error instanceof IdentityStoreError && REFUSALS.has(error.kind)) return error.message.replace(/^identity: /u, '');
  throw error;
}

const sha256 = (text: string) => createHash('sha256').update(text, 'utf8').digest();

/** The users and teams an issuer's directory keeps: IdentityService.directory. */
export class UserDirectory {
  private readonly secret: Buffer | undefined;

  constructor(private readonly options: UserDirectoryOptions) {
    const { issuer, secret } = options;
    if (issuer === '') throw new Error('identity: the directory names no issuer');
    if (secret !== undefined && secret.length < DIRECTORY_SECRET_MIN_LENGTH) {
      throw new Error(`identity: the SCIM secret has fewer than ${DIRECTORY_SECRET_MIN_LENGTH} characters`);
    }
    this.secret = secret === undefined ? undefined : sha256(secret);
  }

  /** Whether the SCIM routes have a secret to be opened with. */
  get hasSecret(): boolean {
    return this.secret !== undefined;
  }

  /** Whether presented is the SCIM secret, in a time that says nothing of either. */
  verifySecret(presented: string): boolean {
    return this.secret !== undefined && timingSafeEqual(sha256(presented), this.secret);
  }

  /** Whether the schema keeps teams. */
  get hasTeams(): boolean {
    return this.options.store.hasTeams();
  }

  listUsers(page: DirectoryPage, filter?: DirectoryUserFilter): Promise<DirectoryList<DirectoryUser>> {
    return this.options.store.listUsers(this.options.issuer, page, filter);
  }

  getUser(id: string): Promise<DirectoryUser> {
    return this.options.store.getUser(this.options.issuer, id);
  }

  async createUser(entry: DirectoryUserEntry): Promise<DirectoryUser> {
    const { store, issuer } = this.options;
    const active = entry.active ?? true;
    const user = await store.createUser(
      { external: { issuer, subject: entry.subject }, login: entry.login, name: entry.name ?? '', active },
      this.write()
    );
    if (!active) await this.options.disabled?.(user.id);
    return user;
  }

  async updateUser(id: string, change: DirectoryUserChange): Promise<DirectoryUser> {
    const user = await this.options.store.updateUser(this.options.issuer, id, change, this.write());
    if (change.active === false) await this.options.disabled?.(user.id);
    return user;
  }

  /** Takes a user out of the directory, which disables them and keeps their row. */
  async removeUser(id: string): Promise<void> {
    await this.options.store.removeUser(this.options.issuer, id, this.options.now());
    await this.options.disabled?.(id);
  }

  listTeams(page: DirectoryPage, filter?: DirectoryTeamFilter, members = true): Promise<DirectoryList<DirectoryTeam>> {
    return this.options.store.listTeams(page, filter, members);
  }

  getTeam(id: string): Promise<DirectoryTeam> {
    return this.options.store.getTeam(id);
  }

  createTeam(team: { readonly externalId: string | null; readonly name: string; readonly members: readonly string[] }): Promise<DirectoryTeam> {
    return this.options.store.createTeam(this.options.issuer, team, this.options.now());
  }

  updateTeam(id: string, change: DirectoryTeamChange): Promise<DirectoryTeam> {
    return this.options.store.updateTeam(this.options.issuer, id, change, this.options.now());
  }

  deleteTeam(id: string): Promise<void> {
    return this.options.store.deleteTeam(id);
  }

  private write() {
    return { at: this.options.now(), identityTrust: this.options.identityTrust, link: this.options.link };
  }

  /**
   * Reads the directory with read and writes what differs from the tables:
   * users by their subject, and teams by their external id. A user or a
   * team a complete listing does not name leaves the directory. What the
   * tables cannot take, an address that is another user's login for one, is
   * reported and passed over, and its user or team is not taken out.
   *
   * Nothing is written when read fails, or when a complete listing names no
   * user the directory already has here: that is a listing of nobody, or of
   * another directory, and it would disable everyone. A complete listing
   * with no groups at all leaves the teams for the same reason.
   */
  async sync(read: () => Promise<DirectoryListing>): Promise<DirectorySyncResult> {
    const listing = checkListing(await read());
    const held = new Map<string, DirectoryUser>();
    for await (const user of paged(page => this.listUsers(page))) held.set(user.subject, user);
    if (listing.complete && held.size > 0 && !listing.users.some(user => held.has(user.subject))) {
      throw new Error(
        `identity: syncDirectory read a complete listing of ${listing.users.length} users that names none of the ${held.size} the directory has here; it wrote nothing, for that would disable every one of them`
      );
    }

    const refused: DirectoryRefusal[] = [];
    const users = { created: 0, updated: 0, removed: 0, unchanged: 0 };
    let waiting = unique(listing.users, user => user.subject, 'user', refused);
    const named = new Set(listing.users.map(user => user.subject));
    // Two people may trade logins, so a refused user is tried again for as
    // long as another's write went through.
    for (let progress = true; waiting.length > 0 && progress; ) {
      progress = false;
      const again: { entry: DirectoryUserEntry; reason: string }[] = [];
      for (const entry of waiting) {
        try {
          const outcome = await this.syncUser(entry, held);
          users[outcome]++;
          if (outcome !== 'unchanged') progress = true;
        } catch (error) {
          again.push({ entry, reason: reasonOf(error) });
        }
      }
      if (!progress) refused.push(...again.map(({ entry, reason }) => ({ kind: 'user' as const, id: entry.subject, reason })));
      waiting = again.map(({ entry }) => entry);
    }
    if (listing.complete) {
      for (const user of [...held.values()]) {
        if (named.has(user.subject)) continue;
        await this.removeUser(user.id);
        held.delete(user.subject);
        users.removed++;
      }
    }
    const teams = listing.groups && this.hasTeams ? await this.syncTeams(listing.groups, listing.complete, held, refused) : { created: 0, updated: 0, deleted: 0, unchanged: 0 };
    return { users, teams, refused };
  }

  private async syncUser(entry: DirectoryUserEntry, held: Map<string, DirectoryUser>): Promise<'created' | 'updated' | 'unchanged'> {
    const user = held.get(entry.subject);
    if (!user) {
      held.set(entry.subject, await this.createUser(entry));
      return 'created';
    }
    const active = entry.active ?? true;
    const name = entry.name?.trim() ? entry.name : entry.login;
    if (sameLogin(user.login, entry.login) && user.name === name && user.active === active) return 'unchanged';
    const updated = await this.updateUser(user.id, { login: entry.login, name, active });
    held.set(entry.subject, updated);
    // A user an administrator disabled stays disabled, and a login the
    // scalar writes another way stays as it writes it.
    return updated.login === user.login && updated.name === user.name && updated.active === user.active ? 'unchanged' : 'updated';
  }

  private async syncTeams(
    groups: readonly DirectoryGroupEntry[],
    complete: boolean,
    users: ReadonlyMap<string, DirectoryUser>,
    refused: DirectoryRefusal[]
  ): Promise<DirectorySyncResult['teams']> {
    const teams = { created: 0, updated: 0, deleted: 0, unchanged: 0 };
    const held = new Map<string, DirectoryTeam>();
    const unnamed: DirectoryTeam[] = [];
    for await (const team of paged(page => this.listTeams(page))) {
      if (team.externalId === null) unnamed.push(team);
      else held.set(team.externalId, team);
    }
    const named = new Set(groups.map(group => group.externalId));
    // Teams out of the listing go first, whose names a new one may take.
    if (complete && groups.length > 0) {
      for (const team of [...held.values(), ...unnamed]) {
        if (team.externalId !== null && named.has(team.externalId)) continue;
        try {
          await this.deleteTeam(team.id);
          teams.deleted++;
          if (team.externalId !== null) held.delete(team.externalId);
        } catch (error) {
          refused.push({ kind: 'group', id: team.externalId ?? team.id, reason: reasonOf(error) });
        }
      }
    }
    // Every team is there before any member is written, for a group may be
    // a member of one listed before it.
    const entries = unique(groups, group => group.externalId, 'group', refused);
    const written = new Set<string>();
    const created = new Set<string>();
    let waiting = entries;
    for (let progress = true; waiting.length > 0 && progress; ) {
      progress = false;
      const again: { entry: DirectoryGroupEntry; reason: string }[] = [];
      for (const entry of waiting) {
        const team = held.get(entry.externalId);
        try {
          if (!team) {
            held.set(entry.externalId, await this.createTeam({ externalId: entry.externalId, name: entry.name, members: [] }));
            created.add(entry.externalId);
            progress = true;
          } else if (team.name !== entry.name) {
            const renamed = await this.updateTeam(team.id, { name: entry.name });
            held.set(entry.externalId, renamed);
            if (renamed.name !== team.name) {
              written.add(entry.externalId);
              progress = true;
            }
          }
        } catch (error) {
          again.push({ entry, reason: reasonOf(error) });
        }
      }
      if (!progress) refused.push(...again.map(({ entry, reason }) => ({ kind: 'group' as const, id: entry.externalId, reason })));
      waiting = again.map(({ entry }) => entry);
    }
    for (const entry of entries) {
      const team = held.get(entry.externalId);
      if (!team) continue;
      const members = new Set<string>();
      const member = (id: string | undefined, what: string) => {
        if (id === undefined || id === team.id) refused.push({ kind: 'member', id: entry.externalId, reason: `${what} is not in the directory here` });
        else members.add(id);
      };
      for (const subject of entry.users ?? []) member(users.get(subject)?.id, `the user ${JSON.stringify(subject)}`);
      for (const externalId of entry.groups ?? []) member(held.get(externalId)?.id, `the group ${JSON.stringify(externalId)}`);
      const has = new Set(team.members.map(({ id }) => id));
      if (members.size !== has.size || [...members].some(id => !has.has(id))) {
        await this.updateTeam(team.id, { members: { replace: [...members] } });
        written.add(entry.externalId);
      }
      if (created.has(entry.externalId)) teams.created++;
      else if (written.has(entry.externalId)) teams.updated++;
      else teams.unchanged++;
    }
    return teams;
  }
}

/** What the directory's writes run with: the store and the sign-in of the API's identity service. */
export interface UserDirectoryDeps {
  readonly store: IdentityStore;
  /** The sign-in whose directory it is, as the generated externalSignIn(env) makes it. */
  readonly signIn: Pick<ExternalSignIn, 'linkByEmail' | 'directory'>;
  /** The trust a login's email identity is written with (#815); unverified when absent. */
  readonly identityTrust?: LoginIdentityTrust;
  /** Revokes a disabled user's push devices: the notifier, when the API has one. */
  readonly pushDevices?: Pick<PushDeviceRevoker, 'revokePrincipalPushDevices'>;
  readonly now?: () => Date;
}

/** The directory a service or a job writes through. It throws when the sign-in has none, or the store cannot keep one. */
export function userDirectory(deps: UserDirectoryDeps): UserDirectory {
  const settings = deps.signIn.directory;
  if (!settings) throw new Error("identity: the sign-in's issuer keeps no directory");
  const store = deps.store.directory?.();
  if (!store) {
    throw new Error("identity: a directory that creates the users needs the columns the directory sync writes, which the store's identity descriptor does not name");
  }
  return new UserDirectory({
    ...settings,
    store,
    link: deps.signIn.linkByEmail,
    identityTrust: deps.identityTrust ?? 'unverified',
    now: deps.now ?? (() => new Date()),
    disabled: async id => {
      await deps.pushDevices?.revokePrincipalPushDevices(id);
    },
  });
}

/**
 * Reads the issuer's directory with read and writes what differs from the
 * API's users and teams, as UserDirectory.sync says: what a job runs on a
 * schedule for an issuer that sends no SCIM. The generated package's
 * syncDirectory gives it deps.
 */
export function syncDirectory(deps: UserDirectoryDeps, read: () => Promise<DirectoryListing>): Promise<DirectorySyncResult> {
  return userDirectory(deps).sync(read);
}

/** Whether two logins are one in the login column's case rule. */
function sameLogin(a: string, b: string): boolean {
  return a === b.trim() || a.toLowerCase() === b.trim().toLowerCase();
}

/** Every row of a list, read a page at a time before any is written. */
async function* paged<T>(read: (page: DirectoryPage) => Promise<DirectoryList<T>>): AsyncGenerator<T> {
  for (let offset = 0; ; offset += PAGE) {
    const { total, items } = await read({ offset, limit: PAGE });
    yield* items;
    if (items.length === 0 || offset + PAGE >= total) return;
  }
}

/** The entries whose key no earlier one has; each other is refused. */
function unique<T>(entries: readonly T[], keyOf: (entry: T) => string, kind: 'user' | 'group', refused: DirectoryRefusal[]): T[] {
  const seen = new Set<string>();
  return entries.filter(entry => {
    const key = keyOf(entry);
    if (seen.has(key)) {
      refused.push({ kind, id: key, reason: `the listing names the ${kind} twice` });
      return false;
    }
    seen.add(key);
    return true;
  });
}

/** Holds what a project's function answered to a DirectoryListing's shape, so a page of errors is no listing. */
function checkListing(listing: DirectoryListing): DirectoryListing {
  const refuse = (what: string) => new TypeError(`identity: syncDirectory's function answered ${what}`);
  if (typeof listing !== 'object' || listing === null) throw refuse('no listing');
  if (!Array.isArray(listing.users)) throw refuse('a listing whose users is not a list');
  if (typeof listing.complete !== 'boolean') throw refuse('a listing whose complete is not a boolean');
  if (listing.groups !== undefined && !Array.isArray(listing.groups)) throw refuse('a listing whose groups is not a list');
  const text = (value: unknown) => typeof value === 'string' && value !== '';
  for (const user of listing.users) {
    if (!text(user?.subject) || !text(user.login)) throw refuse('a user without a subject and a login');
  }
  for (const group of listing.groups ?? []) {
    if (!text(group?.externalId) || !text(group.name)) throw refuse('a group without an externalId and a name');
  }
  return listing;
}
