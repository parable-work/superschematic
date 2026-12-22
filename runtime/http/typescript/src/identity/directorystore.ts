import { backend } from 'superscalar/backend';
import { VALID_SCALARS } from 'superscalar/scalars';
import { quoteIdentifier as quote } from '../sql-text.js';
import type { IdentityDescriptor } from './descriptor.js';
import { IdentityStoreError, type ExternalSubject, type LoginIdentityTrust } from './store.js';
import { KeyCodec, SESSION_KEY_SCALAR, rows, textOf, timeOf, timeParam, type SqlParam, type SqlRow, type SqlRunner, type SqlStatement, type SqlWork } from './sqlstore.js';

/*
The users and teams an issuer's directory keeps (#1323), in the tables the
identity descriptor's externalIdentity and directory members name.
SqlDirectoryStore writes them over the SqlRunner the identity store runs,
and both the SCIM routes (scim.ts) and syncDirectory (directory.ts) write
through it.

The directory's users are the ones with a UserExternalIdentity row of its
issuer whose removedAt is null. The store reads and writes no other user:
one an administrator made is only ever given a row when the caller links
them. It writes a user's login, name, disabledAt and those rows, and never
a password, a pending approval, a role or another issuer's row. A user who
leaves the directory is disabled and keeps their row, marked removed, so
the same subject coming back is the same user.

The directory's disable stands beside an administrator's: deactivatedAt
equals the credential's disabledAt while the directory is who disabled the
user, and only then does the directory enable them again.

A team of the directory's has syncedAt set. The database's triggers refuse
any write of one, or of its members, outside a transaction in which the
DirectorySync table holds a row, which each write here puts in first and
takes out last.

Every change is planned from what the database holds and then written: the
reads and the writes are one transaction, or on D1, which has none, the
writes are one batch. A plan that lost a race to another write is made
again, so its reads name the conflict.
*/

/** A user of the directory's. */
export interface DirectoryUser {
  readonly id: string;
  /** Who the issuer says they are: the sub of their tokens. */
  readonly subject: string;
  readonly login: string;
  readonly name: string;
  /** Whether they may sign in: false when the directory or an administrator disabled them. */
  readonly active: boolean;
  readonly createdAt: Date;
}

/** A user the directory creates. */
export interface NewDirectoryUser {
  readonly external: ExternalSubject;
  readonly login: string;
  /** Empty for a user the directory gives no name, who is called by their login. */
  readonly name: string;
  readonly active: boolean;
}

/** What the directory changes of a user; an absent member stays as it is. */
export interface DirectoryUserChange {
  readonly subject?: string;
  readonly login?: string;
  /** Empty is the login. */
  readonly name?: string;
  readonly active?: boolean;
}

/** How the sync writes: when, how far a login that is an address is trusted (#815), and whether a create links a user who has the login. */
export interface DirectoryWrite {
  readonly at: Date;
  readonly identityTrust: LoginIdentityTrust;
  readonly link: boolean;
}

/** A member of a directory's team: a user, or another team of the directory's. */
export interface DirectoryMember {
  readonly id: string;
  readonly kind: 'user' | 'team';
}

/** A team of the directory's. */
export interface DirectoryTeam {
  readonly id: string;
  /** The group's id at the issuer, null when it gave none. */
  readonly externalId: string | null;
  readonly name: string;
  readonly members: readonly DirectoryMember[];
}

/** What the directory changes of a team; an absent member stays as it is. */
export interface DirectoryTeamChange {
  readonly externalId?: string | null;
  readonly name?: string;
  readonly members?: DirectoryMembersChange;
}

/** A change of a team's members: replace is every member it has, before add and remove; an id in both is removed. */
export interface DirectoryMembersChange {
  readonly replace?: readonly string[];
  readonly add?: readonly string[];
  readonly remove?: readonly string[];
}

/** One filter, by equality. A login and a name are compared without regard to case. */
export type DirectoryUserFilter = { readonly by: 'login' | 'subject' | 'name' | 'id'; readonly value: string };
export type DirectoryTeamFilter = { readonly by: 'externalId' | 'name' | 'id'; readonly value: string };

/** A page of a list: how many rows to pass over, and the most to answer. */
export interface DirectoryPage {
  readonly offset: number;
  readonly limit: number;
}

/** A page's rows, and how many match in all. */
export interface DirectoryList<T> {
  readonly total: number;
  readonly items: readonly T[];
}

/** The storage of the directory's users and teams. SqlDirectoryStore is one. */
export interface DirectoryStore {
  listUsers(issuer: string, page: DirectoryPage, filter?: DirectoryUserFilter): Promise<DirectoryList<DirectoryUser>>;
  /** A user of the directory's; not_found for any other. */
  getUser(issuer: string, id: string): Promise<DirectoryUser>;
  /**
   * Creates the user of a subject. A subject that left the directory comes
   * back as the user it was. A login another user has is login_taken, unless
   * write.link is set and that user is nobody at the issuer: they become the
   * subject's. A subject a user of the directory's has is
   * external_identity_taken.
   */
  createUser(user: NewDirectoryUser, write: DirectoryWrite): Promise<DirectoryUser>;
  /** Changes a user of the directory's. Setting active to false revokes their sessions, API keys and OAuth grants. */
  updateUser(issuer: string, id: string, change: DirectoryUserChange, write: DirectoryWrite): Promise<DirectoryUser>;
  /** Takes a user out of the directory: they are disabled, their credentials revoked and their memberships of its teams deleted. Their row stays. */
  removeUser(issuer: string, id: string, at: Date): Promise<void>;
  /** Whether the schema has a @team table to keep groups in. Without one the methods below refuse no_directory_teams. */
  hasTeams(): boolean;
  /** The directory's teams, without their members when members is false. */
  listTeams(page: DirectoryPage, filter?: DirectoryTeamFilter, members?: boolean): Promise<DirectoryList<DirectoryTeam>>;
  /** A team of the directory's; not_found for any other. */
  getTeam(id: string): Promise<DirectoryTeam>;
  /** Creates a team. Every member is a user of the directory's or a team of its own; another id is invalid_member. */
  createTeam(issuer: string, team: { readonly externalId: string | null; readonly name: string; readonly members: readonly string[] }, at: Date): Promise<DirectoryTeam>;
  updateTeam(issuer: string, id: string, change: DirectoryTeamChange, at: Date): Promise<DirectoryTeam>;
  /** Deletes a team of the directory's; team_in_use when a row the app keeps holds it. */
  deleteTeam(id: string): Promise<void>;
}

/** What SqlDirectoryStore takes of the identity store it is built by: the user model's own rules and statements. */
export interface DirectoryHost {
  readonly userKey: KeyCodec;
  /** Whether the user's name is their login. */
  readonly nameIsLogin: boolean;
  parseLogin(login: string): string;
  parseNewLogin(login: string): string;
  parseName(name: string): string;
  /** The statements that make a login's email identity the user's in place of the old login's (#815). */
  loginChangeStatements(key: string, oldLogin: string, login: string, trust: LoginIdentityTrust, at: Date): SqlWork<SqlStatement[]>;
  loginIdentityStatement(key: string, login: string, trust: LoginIdentityTrust, at: Date): SqlStatement | undefined;
  /** The statements that revoke a disabled user's sessions, API keys and OAuth grants. */
  revokeStatements(key: string, at: Date): SqlStatement[];
}

/** What a change writes, and the read of what it answers. */
interface Plan<T> {
  readonly writes: readonly SqlStatement[];
  readonly answer: () => SqlWork<T>;
}

/** The quoted names the statements use. */
interface Names {
  user: string;
  userKey: string;
  userLogin: string;
  userName: string;
  credential: string;
  credentialUser: string;
  passwordHash: string;
  passwordChangedAt: string;
  disabledAt: string;
  external: string;
  externalId: string;
  externalUser: string;
  issuer: string;
  subject: string;
  createdAt: string;
  deactivatedAt: string;
  removedAt: string;
  team: string;
  teamKey: string;
  teamName: string;
  teamExternalId: string;
  teamSyncedAt: string;
  member: string;
  memberId: string;
  memberTeam: string;
  memberMember: string;
  memberCreatedAt: string;
  memberSyncedAt: string;
  sync: string;
  syncId: string;
  syncStartedAt: string;
}

const write = (sql: string, params: readonly SqlParam[]): SqlStatement => ({ kind: 'exec', sql, params });

/** The directory store over a SqlRunner, which SqlIdentityStore.directory builds. */
export class SqlDirectoryStore implements DirectoryStore {
  private readonly n: Names;
  private readonly teams: boolean;
  private readonly teamNameScalar: string;
  private readonly teamKey = new KeyCodec(SESSION_KEY_SCALAR);

  constructor(
    private readonly runner: SqlRunner,
    descriptor: IdentityDescriptor,
    private readonly host: DirectoryHost
  ) {
    const { user: u, credential: c, externalIdentity: x, directory: d } = descriptor;
    if (!x || x.columns.deactivatedAt === undefined || x.columns.removedAt === undefined) {
      throw new Error('identity: the descriptor names no directory: externalIdentity has no deactivatedAt and removedAt');
    }
    if (!host.userKey.isUuid) throw new Error("identity: the directory sync needs a User table whose key is a UUID");
    this.teams = d !== undefined;
    this.teamNameScalar = d?.team.nameScalar ?? '';
    this.n = {
      user: quote(u.table),
      userKey: quote(u.columns.key),
      userLogin: quote(u.columns.login),
      userName: quote(u.columns.name),
      credential: quote(c.table),
      credentialUser: quote(c.columns.user),
      passwordHash: quote(c.columns.passwordHash),
      passwordChangedAt: quote(c.columns.passwordChangedAt),
      disabledAt: quote(c.columns.disabledAt),
      external: quote(x.table),
      externalId: quote(x.columns.id),
      externalUser: quote(x.columns.user),
      issuer: quote(x.columns.issuer),
      subject: quote(x.columns.subject),
      createdAt: quote(x.columns.createdAt),
      deactivatedAt: quote(x.columns.deactivatedAt),
      removedAt: quote(x.columns.removedAt),
      team: d ? quote(d.team.table) : '',
      teamKey: d ? quote(d.team.columns.key) : '',
      teamName: d ? quote(d.team.columns.name) : '',
      teamExternalId: d ? quote(d.team.columns.externalId) : '',
      teamSyncedAt: d ? quote(d.team.columns.syncedAt) : '',
      member: d ? quote(d.teamMember.table) : '',
      memberId: d ? quote(d.teamMember.columns.id) : '',
      memberTeam: d ? quote(d.teamMember.columns.team) : '',
      memberMember: d ? quote(d.teamMember.columns.member) : '',
      memberCreatedAt: d ? quote(d.teamMember.columns.createdAt) : '',
      memberSyncedAt: d ? quote(d.teamMember.columns.syncedAt) : '',
      sync: d ? quote(d.sync.table) : '',
      syncId: d ? quote(d.sync.columns.id) : '',
      syncStartedAt: d ? quote(d.sync.columns.startedAt) : '',
    };
  }

  // The dialects' differences.

  private get postgres(): boolean {
    return this.runner.dialect === 'postgres';
  }

  /** The end of a read whose row the plan's writes depend on, which on Postgres holds the row until they commit. */
  private lock(of: string): string {
    return this.postgres ? ` FOR UPDATE OF ${of}` : '';
  }

  /** The rows of a JSON array of ids a parameter holds, as e(id). */
  private ids(): string {
    return this.postgres
      ? '(SELECT CAST(value AS uuid) AS id FROM json_array_elements_text(CAST(? AS json)))'
      : '(SELECT value AS id FROM json_each(?))';
  }

  /** Runs a change: its reads and writes in one transaction, or on D1 its writes in one batch. */
  private async change<T>(plan: () => SqlWork<Plan<T>>): Promise<T> {
    const once = async (): Promise<T> => {
      const { runner } = this;
      if (runner.batch) {
        const { writes, answer } = await runner.run(plan, false);
        if (writes.length > 0) await runner.batch(writes);
        return runner.run(answer, false);
      }
      return runner.run(function* () {
        const { writes, answer } = yield* plan();
        for (const statement of writes) yield statement;
        return yield* answer();
      }, true);
    };
    try {
      return await once();
    } catch (error) {
      if (refusalOf(error) !== 'unique') throw error;
    }
    return once();
  }

  private notFound(what: string): IdentityStoreError {
    return new IdentityStoreError('not_found', `${what} not found`);
  }

  // Users.

  /** Selects a user of the directory's; its first parameter is the issuer. */
  private userSelect(): string {
    const n = this.n;
    return (
      `SELECT u.${n.userKey} AS "user_key", u.${n.userLogin} AS "user_login", u.${n.userName} AS "user_name", x.${n.subject} AS "subject", ` +
      `x.${n.createdAt} AS "created_at", c.${n.disabledAt} AS "disabled_at" ${this.userFrom()}`
    );
  }

  private userFrom(): string {
    const n = this.n;
    return (
      `FROM ${n.external} x JOIN ${n.user} u ON u.${n.userKey} = x.${n.externalUser} ` +
      `LEFT JOIN ${n.credential} c ON c.${n.credentialUser} = u.${n.userKey} WHERE x.${n.issuer} = ? AND x.${n.removedAt} IS NULL`
    );
  }

  private userOf(row: SqlRow): DirectoryUser {
    return {
      id: this.host.userKey.toWire(row.user_key),
      subject: textOf(row.subject),
      login: textOf(row.user_login),
      name: textOf(row.user_name),
      active: row.disabled_at === null || row.disabled_at === undefined,
      createdAt: timeOf(row.created_at)!,
    };
  }

  /** Reads a user of the directory's by their database key, their identity's row held for the writes that follow with lock. */
  private *userByKey(issuer: string, key: string, lock = false): SqlWork<DirectoryUser> {
    const found = yield* rows(`${this.userSelect()} AND x.${this.n.externalUser} = ?${lock ? this.lock('x') : ''}`, [issuer, key]);
    if (found.length === 0) throw this.notFound('user');
    return this.userOf(found[0]!);
  }

  async listUsers(issuer: string, page: DirectoryPage, filter?: DirectoryUserFilter): Promise<DirectoryList<DirectoryUser>> {
    const n = this.n;
    const params: SqlParam[] = [issuer];
    let where = '';
    if (filter) {
      const { by } = filter;
      let value: string | undefined = filter.value;
      if (by === 'id') {
        where = ` AND u.${n.userKey} = ?`;
        value = this.host.userKey.toDB(value);
      } else if (by === 'login') {
        where = ` AND u.${n.userLogin} = ?`;
        try {
          value = this.host.parseLogin(value);
        } catch {
          value = undefined;
        }
      } else {
        where = by === 'subject' ? ` AND x.${n.subject} = ?` : ` AND lower(u.${n.userName}) = lower(?)`;
      }
      // A value that is no login and no key is nobody's.
      if (value === undefined) return { total: 0, items: [] };
      params.push(value);
    }
    const store = this;
    return this.runner.run(function* () {
      const counted = yield* rows(`SELECT count(*) AS "n" ${store.userFrom()}${where}`, params);
      const total = Number(counted[0]!.n);
      if (page.limit <= 0 || page.offset >= total) return { total, items: [] };
      const found = yield* rows(`${store.userSelect()}${where} ORDER BY x.${n.createdAt}, x.${n.externalId} LIMIT ? OFFSET ?`, [
        ...params,
        String(page.limit),
        String(page.offset),
      ]);
      return { total, items: found.map(row => store.userOf(row)) };
    }, false);
  }

  async getUser(issuer: string, id: string): Promise<DirectoryUser> {
    const key = this.host.userKey.toDB(id);
    if (key === undefined) throw this.notFound('user');
    return this.runner.run(() => this.userByKey(issuer, key), false);
  }

  /** What a name the directory gives is written as: the login for none. */
  private nameOf(name: string, login: string): string {
    return name.trim() === '' ? login : this.host.parseName(name);
  }

  private loginTaken(): IdentityStoreError {
    return new IdentityStoreError('login_taken', 'the login is taken');
  }

  private subjectTaken(): IdentityStoreError {
    return new IdentityStoreError('external_identity_taken', "the subject is another user's of the directory");
  }

  /** The statements that make a user inactive as the directory's say so, which leaves an administrator's disable as it is. */
  private deactivate(issuer: string, key: string, at: Date): SqlStatement[] {
    const n = this.n;
    const time = timeParam(at);
    return [
      // First, while the credential still says whether someone else
      // disabled them, whose disable is not the directory's to end.
      write(
        `UPDATE ${n.external} SET ${n.deactivatedAt} = ? WHERE ${n.externalUser} = ? AND ${n.issuer} = ? ` +
          `AND NOT EXISTS (SELECT 1 FROM ${n.credential} c WHERE c.${n.credentialUser} = ? AND c.${n.disabledAt} IS NOT NULL)`,
        [time, key, issuer, key]
      ),
      // A user without a credential gets one with no password, which
      // matches none.
      write(
        `INSERT INTO ${n.credential} AS c (${n.credentialUser}, ${n.passwordHash}, ${n.passwordChangedAt}, ${n.disabledAt}) VALUES (?, '', ?, ?) ` +
          `ON CONFLICT (${n.credentialUser}) DO UPDATE SET ${n.disabledAt} = COALESCE(c.${n.disabledAt}, excluded.${n.disabledAt})`,
        [key, time, time]
      ),
      ...this.host.revokeStatements(key, at),
    ];
  }

  /** The statements that make a user active, which end the directory's own disable alone. */
  private activate(issuer: string, key: string): SqlStatement[] {
    const n = this.n;
    return [
      write(
        `UPDATE ${n.credential} SET ${n.disabledAt} = NULL WHERE ${n.credentialUser} = ? AND ${n.disabledAt} = ` +
          `(SELECT x.${n.deactivatedAt} FROM ${n.external} x WHERE x.${n.externalUser} = ? AND x.${n.issuer} = ?)`,
        [key, key, issuer]
      ),
      write(`UPDATE ${n.external} SET ${n.deactivatedAt} = NULL WHERE ${n.externalUser} = ? AND ${n.issuer} = ?`, [key, issuer]),
    ];
  }

  /** The statements that write what the directory changes of the user held, whose key is key. */
  private *rewrite(issuer: string, key: string, held: { login: string; name: string }, change: DirectoryUserChange, how: DirectoryWrite): SqlWork<SqlStatement[]> {
    const n = this.n;
    const writes: SqlStatement[] = [];
    let { login } = held;
    if (change.login !== undefined) {
      const parsed = this.host.parseNewLogin(change.login);
      if (parsed !== held.login) {
        const taken = yield* rows(`SELECT 1 AS "one" FROM ${n.user} WHERE ${n.userLogin} = ? AND ${n.userKey} <> ?`, [parsed, key]);
        if (taken.length > 0) throw this.loginTaken();
        writes.push(write(`UPDATE ${n.user} SET ${n.userLogin} = ? WHERE ${n.userKey} = ?`, [parsed, key]));
        writes.push(...(yield* this.host.loginChangeStatements(key, held.login, parsed, how.identityTrust, how.at)));
        login = parsed;
      }
    }
    if (change.name !== undefined && !this.host.nameIsLogin) {
      const name = this.nameOf(change.name, login);
      if (name !== held.name) writes.push(write(`UPDATE ${n.user} SET ${n.userName} = ? WHERE ${n.userKey} = ?`, [name, key]));
    }
    if (change.active !== undefined) writes.push(...(change.active ? this.activate(issuer, key) : this.deactivate(issuer, key, how.at)));
    return writes;
  }

  createUser(user: NewDirectoryUser, how: DirectoryWrite): Promise<DirectoryUser> {
    const store = this;
    const n = this.n;
    const { issuer, subject } = user.external;
    return checked('user', this.change(function* (): SqlWork<Plan<DirectoryUser>> {
      const login = store.host.parseNewLogin(user.login);
      const answer = (key: string) => () => store.userByKey(issuer, key);
      const bySubject = yield* rows(
        `SELECT u.${n.userKey} AS "user_key", u.${n.userLogin} AS "user_login", u.${n.userName} AS "user_name", x.${n.removedAt} AS "removed_at" ` +
          `FROM ${n.external} x JOIN ${n.user} u ON u.${n.userKey} = x.${n.externalUser} WHERE x.${n.issuer} = ? AND x.${n.subject} = ?${store.lock('x')}`,
        [issuer, subject]
      );
      if (bySubject.length > 0) {
        const row = bySubject[0]!;
        if (row.removed_at === null || row.removed_at === undefined) throw store.subjectTaken();
        const key = textOf(row.user_key);
        const held = { login: textOf(row.user_login), name: textOf(row.user_name) };
        const writes = yield* store.rewrite(issuer, key, held, { login: user.login, name: user.name, active: user.active }, how);
        writes.push(write(`UPDATE ${n.external} SET ${n.removedAt} = NULL WHERE ${n.externalUser} = ? AND ${n.issuer} = ?`, [key, issuer]));
        return { writes, answer: answer(key) };
      }

      const identity = (key: string) =>
        write(`INSERT INTO ${n.external} (${n.externalUser}, ${n.issuer}, ${n.subject}, ${n.createdAt}) VALUES (?, ?, ?, ?)`, [key, issuer, subject, timeParam(how.at)]);
      const byLogin = yield* rows(
        `SELECT u.${n.userKey} AS "user_key", u.${n.userLogin} AS "user_login", u.${n.userName} AS "user_name", ` +
          `(SELECT count(*) FROM ${n.external} x WHERE x.${n.externalUser} = u.${n.userKey} AND x.${n.issuer} = ?) AS "known" ` +
          `FROM ${n.user} u WHERE u.${n.userLogin} = ?${store.lock('u')}`,
        [issuer, login]
      );
      if (byLogin.length > 0) {
        const row = byLogin[0]!;
        if (!how.link || Number(row.known) > 0) throw store.loginTaken();
        const key = textOf(row.user_key);
        const held = { login: textOf(row.user_login), name: textOf(row.user_name) };
        const writes = yield* store.rewrite(issuer, key, held, { name: user.name, active: user.active }, how);
        return { writes: [identity(key), ...writes], answer: answer(key) };
      }

      const key = crypto.randomUUID();
      const time = timeParam(how.at);
      const writes: SqlStatement[] = [
        store.host.nameIsLogin
          ? write(`INSERT INTO ${n.user} (${n.userKey}, ${n.userLogin}) VALUES (?, ?)`, [key, login])
          : write(`INSERT INTO ${n.user} (${n.userKey}, ${n.userLogin}, ${n.userName}) VALUES (?, ?, ?)`, [key, login, store.nameOf(user.name, login)]),
        write(`INSERT INTO ${n.credential} (${n.credentialUser}, ${n.passwordHash}, ${n.passwordChangedAt}) VALUES (?, '', ?)`, [key, time]),
        identity(key),
      ];
      const address = store.host.loginIdentityStatement(key, login, how.identityTrust, how.at);
      if (address) writes.push(address);
      if (!user.active) writes.push(...store.deactivate(issuer, key, how.at));
      return { writes, answer: answer(key) };
    }));
  }

  async updateUser(issuer: string, id: string, change: DirectoryUserChange, how: DirectoryWrite): Promise<DirectoryUser> {
    const key = this.host.userKey.toDB(id);
    if (key === undefined) throw this.notFound('user');
    const store = this;
    const n = this.n;
    return checked('user', this.change(function* (): SqlWork<Plan<DirectoryUser>> {
      const held = yield* store.userByKey(issuer, key, true);
      const writes: SqlStatement[] = [];
      if (change.subject !== undefined && change.subject !== held.subject) {
        const taken = yield* rows(`SELECT 1 AS "one" FROM ${n.external} WHERE ${n.issuer} = ? AND ${n.subject} = ?`, [issuer, change.subject]);
        if (taken.length > 0) throw store.subjectTaken();
        writes.push(write(`UPDATE ${n.external} SET ${n.subject} = ? WHERE ${n.externalUser} = ? AND ${n.issuer} = ?`, [change.subject, key, issuer]));
      }
      writes.push(...(yield* store.rewrite(issuer, key, held, change, how)));
      return { writes, answer: () => store.userByKey(issuer, key) };
    }));
  }

  async removeUser(issuer: string, id: string, at: Date): Promise<void> {
    const key = this.host.userKey.toDB(id);
    if (key === undefined) throw this.notFound('user');
    const store = this;
    const n = this.n;
    return this.change(function* (): SqlWork<Plan<void>> {
      yield* store.userByKey(issuer, key, true);
      const writes = store.deactivate(issuer, key, at);
      writes.push(write(`UPDATE ${n.external} SET ${n.removedAt} = ? WHERE ${n.externalUser} = ? AND ${n.issuer} = ?`, [timeParam(at), key, issuer]));
      if (store.teams) {
        const held = yield* rows(`SELECT 1 AS "one" FROM ${n.member} WHERE ${n.memberMember} = ? AND ${n.memberSyncedAt} IS NOT NULL LIMIT 1`, [key]);
        if (held.length > 0) {
          writes.push(...store.syncing(at, [write(`DELETE FROM ${n.member} WHERE ${n.memberMember} = ? AND ${n.memberSyncedAt} IS NOT NULL`, [key])]));
        }
      }
      return { writes, answer: nothing };
    });
  }

  // Teams.

  hasTeams(): boolean {
    return this.teams;
  }

  private requireTeams(): void {
    if (!this.teams) throw new IdentityStoreError('no_directory_teams', 'the schema has no @team table');
  }

  /** The statements between the DirectorySync row's insert and its delete, which is what lets them write the directory's rows. */
  private syncing(at: Date, statements: readonly SqlStatement[]): SqlStatement[] {
    const n = this.n;
    const id = crypto.randomUUID();
    return [
      write(`INSERT INTO ${n.sync} (${n.syncId}, ${n.syncStartedAt}) VALUES (?, ?)`, [id, timeParam(at)]),
      ...statements,
      write(`DELETE FROM ${n.sync} WHERE ${n.syncId} = ?`, [id]),
    ];
  }

  private parseTeamName(name: string): string {
    if (name.trim() === '') throw new IdentityStoreError('invalid_name', 'the team has no name');
    if (!VALID_SCALARS.includes(this.teamNameScalar)) return name;
    try {
      return backend.parse(this.teamNameScalar, name);
    } catch (error) {
      throw new IdentityStoreError('invalid_name', `the name is not a ${this.teamNameScalar}: ${(error as Error).message}`, { cause: error });
    }
  }

  private teamSelect(): string {
    const n = this.n;
    return `SELECT t.${n.teamKey} AS "team_key", t.${n.teamName} AS "team_name", t.${n.teamExternalId} AS "external_id" FROM ${n.team} t WHERE t.${n.teamSyncedAt} IS NOT NULL`;
  }

  /** The teams rows hold, with their members unless members is false. */
  private *teamsOf(found: readonly SqlRow[], members: boolean): SqlWork<DirectoryTeam[]> {
    const n = this.n;
    const held = new Map<string, DirectoryMember[]>();
    if (members && found.length > 0) {
      const read = yield* rows(
        `SELECT m.${n.memberTeam} AS "team_key", m.${n.memberMember} AS "member", CASE WHEN n.${n.teamKey} IS NULL THEN 'user' ELSE 'team' END AS "kind" ` +
          `FROM ${n.member} m LEFT JOIN ${n.team} n ON n.${n.teamKey} = m.${n.memberMember} ` +
          `WHERE m.${n.memberTeam} IN (SELECT e.id FROM ${this.ids()} e) ORDER BY m.${n.memberCreatedAt}, m.${n.memberMember}`,
        [JSON.stringify(found.map(row => textOf(row.team_key)))]
      );
      for (const row of read) {
        const team = textOf(row.team_key);
        const kind = row.kind === 'team' ? ('team' as const) : ('user' as const);
        const id = (kind === 'team' ? this.teamKey : this.host.userKey).toWire(row.member);
        held.set(team, [...(held.get(team) ?? []), { id, kind }]);
      }
    }
    return found.map(row => ({
      id: this.teamKey.toWire(row.team_key),
      externalId: row.external_id === null || row.external_id === undefined ? null : textOf(row.external_id),
      name: textOf(row.team_name),
      members: held.get(textOf(row.team_key)) ?? [],
    }));
  }

  private *teamByKey(key: string, lock = false): SqlWork<DirectoryTeam> {
    const found = yield* rows(`${this.teamSelect()} AND t.${this.n.teamKey} = ?${lock ? this.lock('t') : ''}`, [key]);
    if (found.length === 0) throw this.notFound('team');
    return (yield* this.teamsOf(found, true))[0]!;
  }

  async listTeams(page: DirectoryPage, filter?: DirectoryTeamFilter, members = true): Promise<DirectoryList<DirectoryTeam>> {
    this.requireTeams();
    const n = this.n;
    const params: SqlParam[] = [];
    let where = '';
    if (filter) {
      const value = filter.by === 'id' ? this.teamKey.toDB(filter.value) : filter.value;
      if (value === undefined) return { total: 0, items: [] };
      where =
        filter.by === 'id' ? ` AND t.${n.teamKey} = ?` : filter.by === 'externalId' ? ` AND t.${n.teamExternalId} = ?` : ` AND lower(t.${n.teamName}) = lower(?)`;
      params.push(value);
    }
    const store = this;
    return this.runner.run(function* () {
      const counted = yield* rows(`SELECT count(*) AS "n" FROM ${n.team} t WHERE t.${n.teamSyncedAt} IS NOT NULL${where}`, params);
      const total = Number(counted[0]!.n);
      if (page.limit <= 0 || page.offset >= total) return { total, items: [] };
      const found = yield* rows(`${store.teamSelect()}${where} ORDER BY t.${n.teamName}, t.${n.teamKey} LIMIT ? OFFSET ?`, [
        ...params,
        String(page.limit),
        String(page.offset),
      ]);
      return { total, items: yield* store.teamsOf(found, members) };
    }, false);
  }

  async getTeam(id: string): Promise<DirectoryTeam> {
    this.requireTeams();
    const key = this.teamKey.toDB(id);
    if (key === undefined) throw this.notFound('team');
    return this.runner.run(() => this.teamByKey(key), false);
  }

  /** The database keys of ids, each once: every one a user of the directory's, or a team of its own that is not team. */
  private *memberKeys(issuer: string, ids: readonly string[], team: string): SqlWork<string[]> {
    const n = this.n;
    const invalid = (id: string) => new IdentityStoreError('invalid_member', `${JSON.stringify(id)} is not the id of a user or a team of the directory's`);
    const keys = new Map<string, string>();
    for (const id of ids) {
      const key = this.teamKey.toDB(id);
      if (key === undefined || key === team) throw invalid(id);
      keys.set(key, id);
    }
    if (keys.size === 0) return [];
    const unknown = yield* rows(
      `SELECT e.id AS "id" FROM ${this.ids()} e ` +
        `WHERE NOT EXISTS (SELECT 1 FROM ${n.external} x WHERE x.${n.externalUser} = e.id AND x.${n.issuer} = ? AND x.${n.removedAt} IS NULL) ` +
        `AND NOT EXISTS (SELECT 1 FROM ${n.team} t WHERE t.${n.teamKey} = e.id AND t.${n.teamSyncedAt} IS NOT NULL) LIMIT 1`,
      [JSON.stringify([...keys.keys()]), issuer]
    );
    if (unknown.length > 0) throw invalid(keys.get(textOf(unknown[0]!.id)) ?? '');
    return [...keys.keys()];
  }

  /** Inserts the memberships of team that keys name and it does not have. */
  private addMembers(team: string, keys: readonly string[], at: Date): SqlStatement[] {
    if (keys.length === 0) return [];
    const n = this.n;
    const [uuid, time] = this.postgres ? ['CAST(? AS uuid)', 'CAST(? AS timestamptz)'] : ['?', '?'];
    return [
      write(
        `INSERT INTO ${n.member} (${n.memberTeam}, ${n.memberMember}, ${n.memberCreatedAt}, ${n.memberSyncedAt}) SELECT ${uuid}, e.id, ${time}, ${time} FROM ${this.ids()} e ` +
          `WHERE NOT EXISTS (SELECT 1 FROM ${n.member} m WHERE m.${n.memberTeam} = ? AND m.${n.memberMember} = e.id)`,
        [team, timeParam(at), timeParam(at), JSON.stringify(keys), team]
      ),
    ];
  }

  private *externalIdFree(externalId: string | null | undefined, team: string): SqlWork<void> {
    if (externalId === null || externalId === undefined) return;
    const n = this.n;
    const taken = yield* rows(`SELECT 1 AS "one" FROM ${n.team} WHERE ${n.teamExternalId} = ? AND ${n.teamKey} <> ?`, [externalId, team]);
    if (taken.length > 0) throw new IdentityStoreError('team_taken', "the external id is another team's");
  }

  createTeam(issuer: string, team: { readonly externalId: string | null; readonly name: string; readonly members: readonly string[] }, at: Date): Promise<DirectoryTeam> {
    const store = this;
    const n = this.n;
    return checked('team', this.change(function* (): SqlWork<Plan<DirectoryTeam>> {
      store.requireTeams();
      const name = store.parseTeamName(team.name);
      const key = crypto.randomUUID();
      yield* store.externalIdFree(team.externalId, key);
      const members = yield* store.memberKeys(issuer, team.members, key);
      const writes = store.syncing(at, [
        write(`INSERT INTO ${n.team} (${n.teamKey}, ${n.teamName}, ${n.teamExternalId}, ${n.teamSyncedAt}) VALUES (?, ?, ?, ?)`, [key, name, team.externalId, timeParam(at)]),
        ...store.addMembers(key, members, at),
      ]);
      return { writes, answer: () => store.teamByKey(key) };
    }));
  }

  async updateTeam(issuer: string, id: string, change: DirectoryTeamChange, at: Date): Promise<DirectoryTeam> {
    this.requireTeams();
    const key = this.teamKey.toDB(id);
    if (key === undefined) throw this.notFound('team');
    const store = this;
    const n = this.n;
    return checked('team', this.change(function* (): SqlWork<Plan<DirectoryTeam>> {
      const held = yield* rows(`${store.teamSelect()} AND t.${n.teamKey} = ?${store.lock('t')}`, [key]);
      if (held.length === 0) throw store.notFound('team');
      yield* store.externalIdFree(change.externalId, key);
      const name = change.name === undefined ? textOf(held[0]!.team_name) : store.parseTeamName(change.name);
      const externalId = change.externalId === undefined ? ((held[0]!.external_id ?? null) as string | null) : change.externalId;
      const writes = [
        write(`UPDATE ${n.team} SET ${n.teamName} = ?, ${n.teamExternalId} = ?, ${n.teamSyncedAt} = ? WHERE ${n.teamKey} = ?`, [name, externalId, timeParam(at), key]),
      ];
      const { replace, add = [], remove = [] } = change.members ?? {};
      const removed = new Set(remove);
      const wanted = yield* store.memberKeys(issuer, [...(replace ?? []), ...add].filter(member => !removed.has(member)), key);
      if (replace) {
        writes.push(
          write(`DELETE FROM ${n.member} WHERE ${n.memberTeam} = ? AND ${n.memberMember} NOT IN (SELECT e.id FROM ${store.ids()} e)`, [key, JSON.stringify(wanted)])
        );
      } else if (remove.length > 0) {
        // An id that is nobody's is no member already.
        const gone = remove.map(member => store.teamKey.toDB(member)).filter(member => member !== undefined);
        writes.push(write(`DELETE FROM ${n.member} WHERE ${n.memberTeam} = ? AND ${n.memberMember} IN (SELECT e.id FROM ${store.ids()} e)`, [key, JSON.stringify(gone)]));
      }
      writes.push(...store.addMembers(key, wanted, at));
      return { writes: store.syncing(at, writes), answer: () => store.teamByKey(key) };
    }));
  }

  async deleteTeam(id: string): Promise<void> {
    this.requireTeams();
    const key = this.teamKey.toDB(id);
    if (key === undefined) throw this.notFound('team');
    const store = this;
    const n = this.n;
    return checked('team', this.change(function* (): SqlWork<Plan<void>> {
      yield* store.teamByKey(key, true);
      return { writes: store.syncing(new Date(), [write(`DELETE FROM ${n.team} WHERE ${n.teamKey} = ?`, [key])]), answer: nothing };
    }));
  }
}

function* nothing(): SqlWork<void> {}

/** Turns what the database refused of a user's or a team's row into the store's refusal: a taken name, a value its column's rules refuse, a team another row holds. */
async function checked<T>(what: 'user' | 'team', work: Promise<T>): Promise<T> {
  try {
    return await work;
  } catch (error) {
    if (error instanceof IdentityStoreError) throw error;
    const refusal = refusalOf(error);
    if (refusal === 'check') throw new IdentityStoreError('invalid_name', `the ${what}'s name breaks a rule of its column`, { cause: error });
    if (what === 'team' && refusal === 'unique') throw new IdentityStoreError('team_taken', 'a team has the name', { cause: error });
    if (what === 'team' && refusal === 'foreign') throw new IdentityStoreError('team_in_use', 'a row holds the team', { cause: error });
    throw error;
  }
}

/** Which constraint a Postgres or SQLite error names, if one. */
function refusalOf(error: unknown): 'unique' | 'check' | 'foreign' | undefined {
  const code = typeof error === 'object' && error !== null ? (error as { code?: unknown }).code : undefined;
  if (code === '23505') return 'unique';
  if (code === '23514' || code === '22001') return 'check';
  if (code === '23503' || code === '23001') return 'foreign';
  const message = error instanceof Error ? error.message : String(error);
  if (/UNIQUE constraint failed/iu.test(message)) return 'unique';
  if (/CHECK constraint failed/iu.test(message)) return 'check';
  if (/FOREIGN KEY constraint failed/iu.test(message)) return 'foreign';
  return undefined;
}
