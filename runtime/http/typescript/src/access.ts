import { base64url } from './encoding.js';
import type { Authenticator, GrantReach, Principal, PrincipalKind } from './auth.js';
import { armSeam, hashConformanceLabel } from './conformance.js';
import type { RequestContext } from './operation.js';
import { repositoriesOf, repositoryOfType, type PlainRepository } from './orm.js';
import { unauthorized } from './problem.js';
import { sha256Hex } from './sha256.js';
import { idKey } from './uuid.js';

/*
Per-record access (D156): the grants that let a caller who is no user reach
rows, and the access log.

A grant is a row of the database's @accessGrants table: its holder (a
party's or an agent run's id) and the holder's kind, the role it acts with,
its target row, when it starts and when it ends (a date, or the target's
field reaching a state), when it was revoked, and the SHA-256 of the token
its holder presents. The role is a row of the UserRole table: its
permissions are what the holder may do, and its reaches, "Type:path"
entries, which rows beside the target the holder reaches: a row of Type
whose path leads to the target. grantAuthenticator establishes the
holder of a grant's token as the principal of its kind, with the role's
permissions and the grant's reach, on every call, so a grant that ended or
was revoked is refused at the very next one. The repositories keep every
read of such a principal to the rows its grants reach (orm.ts,
accessConditions), through the same relation paths a row rule follows.

The access log is a row of the database's @accessLog table for each
sensitive access: a reveal of an Encrypted<T> field, a read an agent run
made, and every call made with an API key (D114) or a grant's token.
accessLogOf records them through the ORM, as the system actor, so a
caller's own access never hides its log row.

Nothing here imports pg: the ORM is the generated createOrm's, taken as a
value, and a repository is found by what its table's definition says it is
(TableDefinition.access).
*/

/** What a grant reaches, read whole: the row of the @accessGrants table. */
export interface GrantRow {
  readonly id: string;
  readonly holder: string;
  readonly holderKind: string;
  readonly role: string;
  readonly targetType: string;
  readonly targetId: string;
  readonly startsAt: Date;
  readonly endsAt: Date | null;
  readonly endsWhenField: string | null;
  readonly endsWhenState: string | null;
  readonly revokedAt: Date | null;
}

/** One entry of the access log. */
export interface AccessLogEntry {
  /**
   * What happened: reveal, agentRead, keyCall and grantCall (D156);
   * oauthCall, a call made with an OAuth access token, and oauthGrant and
   * oauthRevoke, an OAuth grant given and revoked (#695).
   */
  readonly kind: 'reveal' | 'agentRead' | 'keyCall' | 'grantCall' | 'oauthCall' | 'oauthGrant' | 'oauthRevoke' | 'ifcEgressBlock' | 'ifcDeclassify' | 'ifcAudit';
  readonly principal?: string;
  readonly principalKind?: PrincipalKind;
  readonly actingFor?: string;
  readonly credential?: string;
  readonly operation?: string;
  readonly targetType?: string;
  readonly targetId?: string;
  readonly field?: string;
}

/** Where the access log is written: accessLogOf's, or the project's own. */
export interface AccessLog {
  record(entry: AccessLogEntry): Promise<void>;
}

type Values = Record<string, unknown>;

/** A repository as this module runs it: the generated repositories' members it reads and writes through. */
type RepositoryShape = Pick<PlainRepository, 'def' | 'findOne' | 'findMany' | 'createOne' | 'updateOne'>;

/** An ORM as this module runs it: its repositories by member, and asSystem. */
interface OrmShape {
  asSystem(): OrmShape;
}

/** The repository of orm whose table is to access what kind says, or undefined. */
function accessRepository(orm: object, kind: 'grants' | 'log' | 'roles'): RepositoryShape | undefined {
  return repositoriesOf<RepositoryShape>(orm).find(([, repository]) => repository.def?.access === kind)?.[1];
}

/** The ORM as the system actor: what access reads and writes through, which no caller's audience or grants hold. */
function system(orm: object): object {
  return (orm as OrmShape).asSystem() as object;
}

/** The prefix of a grant's token, which tells a person and a secret scanner what it is. */
export const GRANT_TOKEN_PREFIX = 'grant_';

/** The SHA-256 of a token's text, as the grant's tokenHash holds it: lowercase hex. */
export function grantTokenHash(token: string): string {
  return sha256Hex(token);
}

/** What issueGrant takes: the grant's row, but its key, its token's hash and its stamps. */
export interface IssueGrantInput {
  readonly holder: string;
  /** party or agent; user for a calendar feed (D152), whose token reads its feed alone. */
  readonly holderKind: 'party' | 'agent' | 'user';
  readonly role: string;
  readonly targetType: string;
  readonly targetId: string;
  readonly startsAt?: Date;
  readonly endsAt?: Date | null;
  readonly endsWhen?: { readonly field: string; readonly state: string };
}

/**
 * Makes a grant (D156) and its token, which only the holder is given:
 * `grant_` and 43 characters of base64url, 32 random bytes, stored as the
 * SHA-256 of the whole text. It writes through orm as it is, so the grant
 * records who made it, and a caller the target is no row of reaches none.
 */
export async function issueGrant(orm: object, input: IssueGrantInput): Promise<{ readonly grant: Values; readonly token: string }> {
  const grants = accessRepository(orm, 'grants');
  if (!grants) throw new Error('issueGrant: the ORM has no @accessGrants table');
  const random = new Uint8Array(32);
  crypto.getRandomValues(random);
  const token = GRANT_TOKEN_PREFIX + base64url(random);
  const grant = await grants.createOne({
    holder: input.holder,
    holderKind: input.holderKind,
    role: input.role,
    targetType: input.targetType,
    targetId: input.targetId,
    startsAt: input.startsAt ?? new Date(),
    endsAt: input.endsAt ?? null,
    endsWhenField: input.endsWhen?.field ?? null,
    endsWhenState: input.endsWhen?.state ?? null,
    tokenHash: grantTokenHash(token),
    createdAt: new Date(),
  });
  return { grant, token };
}

/** Revokes a grant: the next call its token makes is refused. */
export async function revokeGrant(orm: object, id: string, at = new Date()): Promise<void> {
  const grants = accessRepository(system(orm), 'grants');
  if (!grants) throw new Error('revokeGrant: the ORM has no @accessGrants table');
  await grants.updateOne(id, { revokedAt: at });
}

/**
 * Why grant is not active at now, or undefined when it is (D156): it has
 * not started, it has ended by its date, it was revoked, or its target's
 * field holds the state that ends it, or its target is gone.
 */
export async function grantEnded(orm: object, grant: GrantRow, now: Date): Promise<string | undefined> {
  const dated = grantEndedByDate(grant, now);
  if (dated !== undefined || !grant.endsWhenField) return dated;
  return grantEndedByTarget(grant, await grantTargets(system(orm), grant.targetType, [grant.targetId]));
}

/** Why grant is not active at now by its dates and its revocation alone, or undefined. */
function grantEndedByDate(grant: GrantRow, now: Date): string | undefined {
  if (grant.revokedAt !== null && grant.revokedAt !== undefined) return 'revoked';
  if (new Date(grant.startsAt).getTime() > now.getTime()) return 'not started';
  if (grant.endsAt !== null && grant.endsAt !== undefined && new Date(grant.endsAt).getTime() <= now.getTime()) return 'expired';
  return undefined;
}

/** Why grant, which ends on its target's state, is not active, given its target type's rows by idKey: its target is gone or holds the ending state. */
function grantEndedByTarget(grant: GrantRow, targets: ReadonlyMap<string, Values> | undefined): string | undefined {
  const row = targets?.get(idKey(grant.targetId));
  if (row === undefined) return 'target gone';
  if (String(row[grant.endsWhenField!]) === grant.endsWhenState) return 'target ended';
  return undefined;
}

/** The rows of type whose keys ids name, in one read, by idKey; undefined when orm has no keyed table of type. */
async function grantTargets(db: object, type: string, ids: readonly unknown[]): Promise<Map<string, Values> | undefined> {
  const target = repositoryOfType<RepositoryShape>(db, type);
  const key = target?.def?.key;
  if (!target || !key) return undefined;
  const unique = [...new Map(ids.map(id => [idKey(id), id] as const)).values()];
  const { rows } = await target.findMany({ [key]: { in: unique } }, { count: false, limit: unique.length });
  return new Map(rows.map(row => [idKey(row[key]), row]));
}

/**
 * The row of type whose key is id, read as the system actor, or undefined
 * when there is none or orm has no keyed table of type: what the active
 * grants' route reads to tell a target's owner (#735).
 */
export async function grantTarget(orm: object, type: string, id: unknown): Promise<Values | undefined> {
  return (await grantTargets(system(orm), type, [id]))?.get(idKey(id));
}

/** A repository a read of roles goes through: the UserRole table's. */
interface RoleRepository {
  findMany(filter: Values, options?: Values): Promise<{ rows: Values[] }>;
}

/** The roles of names, each name read once, in one read through roles, by name; a name no role has is left out. */
export async function rolesByName(roles: RoleRepository | null | undefined, names: Iterable<unknown>): Promise<Map<string, Values>> {
  const unique = [...new Set([...names].map(String))];
  if (!roles || unique.length === 0) return new Map();
  const { rows } = await roles.findMany({ name: { in: unique } }, { count: false, limit: unique.length });
  const out = new Map<string, Values>();
  for (const row of rows) if (!out.has(String(row.name))) out.set(String(row.name), row);
  return out;
}

/** The roles of ids, each read once, in one read through roles, by idKey; an id no role has is left out. */
export async function rolesById(roles: RoleRepository | null | undefined, ids: Iterable<unknown>): Promise<Map<string, Values>> {
  const unique = [...new Map([...ids].filter(id => id !== null && id !== undefined).map(id => [idKey(id), id] as const)).values()];
  if (!roles || unique.length === 0) return new Map();
  const { rows } = await roles.findMany({ id: { in: unique } }, { count: false, limit: unique.length });
  return new Map(rows.map(row => [idKey(row.id), row]));
}

/** The permissions of roles, each once, in the order the roles and their permissions come. */
export function permissionsOf(roles: Iterable<Values | undefined>): string[] {
  const out = new Set<string>();
  for (const role of roles) for (const permission of (role?.permissions as readonly string[] | null | undefined) ?? []) out.add(permission);
  return [...out];
}

/** A role's reaches, "Type:path" each, by type: the paths a grant of the role reaches rows of the type by. */
export function reachesOf(entries: readonly string[] | null | undefined): Record<string, string[]> {
  const out: Record<string, string[]> = {};
  for (const entry of entries ?? []) {
    const at = entry.indexOf(':');
    if (at <= 0 || at === entry.length - 1) continue;
    const type = entry.slice(0, at);
    (out[type] ??= []).push(entry.slice(at + 1));
  }
  return out;
}

/** What activeGrants keeps: a holder's grants, a target's, or every one. */
export interface ActiveGrantsFilter {
  readonly holder?: string;
  readonly targetType?: string;
  readonly targetId?: string;
  readonly now?: Date;
}

/**
 * The read of the active grants (D156): each grant that has started, has
 * not ended by its date or its target's state, and was not revoked, of a
 * holder, of a target, or every one, read as the system actor.
 */
export async function activeGrants(orm: object, filter: ActiveGrantsFilter = {}): Promise<Values[]> {
  return readGrants(orm, filter);
}

/** @internal Read a fan-out's grants without merging the holders' reach. */
export function grantsForHolders(orm: object, holders: readonly string[], now: Date): Promise<Values[]> {
  const ids = [...new Map(holders.map(id => [idKey(id), id])).values()];
  return ids.length ? readGrants(orm, { now }, ids) : Promise.resolve([]);
}

async function readGrants(orm: object, filter: ActiveGrantsFilter, holders?: readonly string[]): Promise<Values[]> {
  const db = system(orm);
  const grants = accessRepository(db, 'grants');
  if (!grants) throw new Error('activeGrants: the ORM has no @accessGrants table');
  const now = filter.now ?? new Date();
  const where: Values = {
    revokedAt: { isNull: true },
    startsAt: { lte: now },
    ...(holders ? { holder: { in: holders } } : filter.holder !== undefined ? { holder: { eq: filter.holder } } : {}),
    ...(filter.targetType !== undefined ? { targetType: { eq: filter.targetType } } : {}),
    ...(filter.targetId !== undefined ? { targetId: { eq: filter.targetId } } : {}),
    anyOf: [{ endsAt: { isNull: true } }, { endsAt: { gt: now } }],
  };
  const { rows } = await grants.findMany(where, { count: false, limit: 10000 });
  // A full page may truncate a holder. Split the group until each
  // result is complete or we reach the existing single-holder limit.
  if (holders && holders.length > 1 && rows.length >= 10000) {
    const mid = Math.floor(holders.length / 2);
    const left = await readGrants(orm, filter, holders.slice(0, mid));
    return left.concat(await readGrants(orm, filter, holders.slice(mid)));
  }
  const current = rows.filter(row => grantEndedByDate(row as unknown as GrantRow, now) === undefined);
  // The targets of the grants that end on a target's state: one read per target type.
  const ending = new Map<string, unknown[]>();
  for (const row of current) {
    const grant = row as unknown as GrantRow;
    if (grant.endsWhenField) ending.set(grant.targetType, [...(ending.get(grant.targetType) ?? []), grant.targetId]);
  }
  const targets = new Map<string, Map<string, Values> | undefined>();
  for (const [type, ids] of ending) targets.set(type, await grantTargets(db, type, ids));
  return current.filter(row => {
    const grant = row as unknown as GrantRow;
    return !grant.endsWhenField || grantEndedByTarget(grant, targets.get(grant.targetType)) === undefined;
  });
}

/** What grantAuthenticator takes. */
export interface GrantAuthenticatorOptions {
  /** The ORM of the database that holds the @accessGrants table and the UserRole table its roles are rows of. */
  readonly orm: object;
  /** Establishes every caller that presents no grant's token: the identity service's, say. Absent, such a request has no principal. */
  readonly inner?: Authenticator;
  /** The time a grant is held to; the clock's unless set. */
  readonly now?: () => Date;
  /**
   * What an agent run's token meets: refused 401 (refuse, the default), or
   * handed to inner as any other request is (inner), which accepts it only
   * where it is the dispatcher's authenticator, agents.authenticator. The
   * generated server wraps an implementation's authenticator with inner,
   * so a run's token reaches the API's routes where the implementation
   * says (D194).
   */
  readonly runTokens?: 'refuse' | 'inner';
}

/**
 * The router's Authenticator for grants (D156): a request whose
 * Authorization is `Bearer grant_...` runs as the grant's holder, a party
 * or any other holder but an agent run, with its role's permissions and
 * the grant's reach; every other request is inner's to establish. The
 * grant is read on every call, so a grant that ended, by its date or its
 * target's state, or was revoked is refused 401 unauthorized at the very
 * next call, as an unknown token is. A grant an agent run holds is the
 * run's token, which the agent dispatcher's authenticator alone resolves
 * (agents.authenticator, D194): it narrows the run's permissions to whom
 * it acts for and its reach to a party's paths, and holds its calls to its
 * autonomy. Here it is refused 401, since as its grant's bare holder the
 * run would act with its role's permissions, neither narrowed nor gated.
 */
export function grantAuthenticator(options: GrantAuthenticatorOptions): Authenticator {
  return grantAuthenticatorOf(options, false);
}

/**
 * grantAuthenticator that resolves an agent run's token too, as its
 * grant's bare holder: the agent dispatcher's alone (agents.ts's
 * principalOf, D194), which narrows what it answers. The package does not
 * export it.
 *
 * @internal
 */
export function grantAuthenticatorAdmittingRuns(options: GrantAuthenticatorOptions): Authenticator {
  return grantAuthenticatorOf(options, true);
}

function grantAuthenticatorOf(options: GrantAuthenticatorOptions, admitsRuns: boolean): Authenticator {
  const db = system(options.orm);
  const grants = accessRepository(db, 'grants');
  const roles = accessRepository(db, 'roles');
  if (!grants) throw new TypeError('grantAuthenticator: the ORM has no @accessGrants table');
  if (!roles) throw new TypeError('grantAuthenticator: the ORM has no UserRole table, whose rows a grant\'s role names');
  const authenticate = async (ctx: RequestContext): Promise<Principal | null> => {
    const header = ctx.headers.get('authorization') ?? '';
    const token = header.startsWith('Bearer ') ? header.slice('Bearer '.length).trim() : '';
    if (!token.startsWith(GRANT_TOKEN_PREFIX)) return options.inner ? options.inner(ctx) : null;
    const seam = armSeam('grant_check');
    try {
      const grant = (await grants.findOne({ tokenHash: { eq: grantTokenHash(token) } })) as unknown as GrantRow | null;
      if (grant === null) {
        seam.record({
          type: 'GrantCheck',
          grant_id: hashConformanceLabel(token),
          holder_label: 'anonymous',
          active_at_check: false,
          target_ok: false,
          verdict: 'deny',
        });
        throw unauthorized();
      }
      const holderLabel = hashConformanceLabel(grant.holder) || 'anonymous';
      // A calendar feed's token reads its feed alone (D152): a leaked feed URL
      // is no credential of any route.
      if (grant.targetType === 'CalendarFeed' || grant.targetType.startsWith('CalendarFeed;')) {
        seam.record({
          type: 'GrantCheck',
          grant_id: grant.id,
          holder_label: holderLabel,
          active_at_check: true,
          target_ok: false,
          verdict: 'deny',
        });
        throw unauthorized("A calendar feed's token reads its feed alone");
      }
      // An agent run's token is the dispatcher's to resolve (D194).
      if (!admitsRuns && grant.holderKind === 'agent') {
        seam.record({
          type: 'GrantCheck',
          grant_id: grant.id,
          holder_label: holderLabel,
          active_at_check: true,
          target_ok: false,
          verdict: 'deny',
        });
        if (options.runTokens === 'inner') return options.inner ? options.inner(ctx) : null;
        throw unauthorized("An agent run's token is resolved by the agent dispatcher's authenticator alone");
      }
      const ended = await grantEnded(db, grant, options.now?.() ?? new Date());
      if (ended !== undefined) {
        seam.record({
          type: 'GrantCheck',
          grant_id: grant.id,
          holder_label: holderLabel,
          active_at_check: false,
          target_ok: true,
          verdict: 'deny',
        });
        throw unauthorized(`The grant has ${ended === 'not started' ? 'not started' : 'ended'}`);
      }
      const role = await roles.findOne({ name: { eq: grant.role } });
      const permissions = (role?.permissions as readonly string[] | null | undefined) ?? [];
      const reach: GrantReach = {
        id: grant.id,
        targetType: grant.targetType,
        targetId: grant.targetId,
        reaches: reachesOf(role?.reaches as readonly string[] | null | undefined),
      };
      seam.record({
        type: 'GrantCheck',
        grant_id: grant.id,
        holder_label: holderLabel,
        active_at_check: true,
        target_ok: true,
        verdict: 'allow',
      });
      return {
        subject: grant.holder,
        kind: grant.holderKind === 'agent' ? 'agent' : 'party',
        permissions: [...permissions],
        grants: [reach],
        credential: { kind: 'grant', id: grant.id },
      };
    } finally {
      seam.close();
    }
  };
  return Object.assign(authenticate, { readsAuthorization: true });
}

/**
 * The access log over orm's @accessLog table (D156), written as the system
 * actor; undefined for an ORM with none, so a router that takes it logs
 * nothing.
 */
export function accessLogOf(orm: object | undefined): AccessLog | undefined {
  if (orm === undefined || orm === null) return undefined;
  const log = accessRepository(orm, 'log');
  if (!log) return undefined;
  const db = system(orm);
  const repository = accessRepository(db, 'log')!;
  return {
    async record(entry: AccessLogEntry): Promise<void> {
      await repository.createOne({ at: new Date(), ...entry });
    },
  };
}

/** The access log entry of a call (D156): an API key's or a grant's call, and an agent run's read; undefined for any other. */
export function callEntry(principal: Principal | null, operation: string, method: string): AccessLogEntry | undefined {
  if (!principal) return undefined;
  const who = {
    principal: principal.subject,
    principalKind: principal.kind ?? 'user',
    ...(principal.actingFor ? { actingFor: principal.actingFor.subject } : {}),
    operation,
  } as const;
  if (principal.kind === 'agent' && (method === 'GET' || method === 'HEAD')) {
    return { kind: 'agentRead', ...who, ...(principal.credential ? { credential: principal.credential.id } : {}) };
  }
  if (principal.credential?.kind === 'apiKey') return { kind: 'keyCall', ...who, credential: principal.credential.id };
  if (principal.credential?.kind === 'grant') return { kind: 'grantCall', ...who, credential: principal.credential.id };
  if (principal.credential?.kind === 'oauth') return { kind: 'oauthCall', ...who, credential: principal.credential.id };
  return undefined;
}
