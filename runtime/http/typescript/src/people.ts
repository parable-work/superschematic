import { grantsForHolders, reachesOf, rolesByName } from './access.js';
import type { GrantReach, Principal } from './auth.js';
import { heldQuery, ormDefinition, ormDialect, ormTenantScope } from './orm.js';
import { quoteIdentifier } from './sql-text.js';
import { hasTeamMembers, teamsOf } from './teams.js';
import { idKey, uuidToDb, uuidValue } from './uuid.js';

/*
Who another person is (#1360): what the database says of someone who is not
the caller of the request, whom the notifier would tell, whose calendar feed
is read, whom an agent run acts for, or whom a document mentions. The
caller's own flag comes with the principal its authenticator establishes;
these have none, so each read asks the User and the @tenantMembers tables
for them, at the time it runs, and keeps nothing.

Whoever the database cannot vouch for is held as a guest: a user with no
row, one who is no active member of the tenant, and anyone at all in a
database that has public rows or links and no User table.
*/

/** What the database says of one person, in the active tenant. */
export interface Standing {
  /** Whether the person is disabled, or waits for approval, and so may not sign in. */
  readonly disabled: boolean;
  /** Whether they are an active member of the tenant; true for everyone in a database with no @tenantMembers table. */
  readonly member: boolean;
  readonly guest: boolean;
}

/** Whether a table of orm has public rows or links, where everyone means the members. */
function marksMembers(orm: object): boolean {
  return Object.values(ormDefinition(orm)?.tables ?? {}).some(table => table.audience?.members === true);
}

/** Whether orm's database says who a person is: it tells its members or its guests apart from others. */
export function tellsPeople(orm: object): boolean {
  return ormDefinition(orm)?.people !== undefined;
}

/**
 * The standing of each of ids in orm's tenant, bound or active, by idKey. One
 * that names no user has none. Throws for a database that says nothing of
 * its people (tellsPeople).
 */
export async function standingsOf(orm: object, ids: readonly string[]): Promise<Map<string, Standing>> {
  const people = ormDefinition(orm)?.people;
  if (people === undefined) throw new TypeError('standingsOf: the database has no User table whose members or guests it tells apart');
  const out = new Map<string, Standing>();
  const named = [...new Set(ids.filter(id => uuidValue(id) !== undefined).map(id => uuidToDb(id)))];
  if (named.length === 0) return out;
  const sqlite = ormDialect(orm) === 'sqlite';
  const tenant = ormTenantScope(orm).tenant?.tenantId;
  const q = quoteIdentifier;
  const { credential, members } = people;
  const args: unknown[] = [sqlite ? JSON.stringify(named) : named];
  const disabled = credential
    ? `EXISTS (SELECT 1 FROM ${q(credential.table)} c WHERE c.${q(credential.user)} = u.${q(people.key)} AND (c.${q(credential.disabledAt)} IS NOT NULL${credential.pendingAt ? ` OR c.${q(credential.pendingAt)} IS NOT NULL` : ''}))`
    : 'FALSE';
  const columns = [`u.${q(people.key)} AS id`, `${disabled} AS disabled`, `${people.guest ? `u.${q(people.guest)}` : 'FALSE'} AS guest`];
  let join = '';
  if (members && tenant !== undefined) {
    args.push(tenant);
    columns.push(`m.${q(members.user)} IS NOT NULL AS member`, `${members.guest ? `m.${q(members.guest)}` : 'FALSE'} AS member_guest`);
    join =
      ` LEFT JOIN ${q(members.table)} m ON m.${q(members.user)} = u.${q(people.key)} AND m.${q(members.tenant)} = ${sqlite ? '?2' : '$2'}` +
      (members.revokedAt ? ` AND m.${q(members.revokedAt)} IS NULL` : '');
  }
  const among = sqlite ? 'IN (SELECT value FROM json_each(?1))' : '= ANY($1::uuid[])';
  const { rows } = await heldQuery(orm, `SELECT ${columns.join(', ')} FROM ${q(people.table)} u${join} WHERE u.${q(people.key)} ${among}`, args);
  const on = (value: unknown): boolean => value === true || value === 1 || value === 1n;
  for (const row of rows) {
    const key = idKey(row.id);
    const before = out.get(key);
    // Two memberships of one person would each be a row: a guest by any is one.
    const member = members === undefined || on(row.member);
    out.set(key, {
      disabled: on(row.disabled),
      member,
      guest: !member || on(row.guest) || on(row.member_guest) || before?.guest === true,
    });
  }
  return out;
}

/** The standing of the person id names in orm's tenant, or undefined for no user. */
export async function standingOf(orm: object, id: string): Promise<Standing | undefined> {
  return (await standingsOf(orm, [id])).get(idKey(id));
}

/**
 * Whether the person id names is held as a guest in orm's tenant: one whom
 * the database marks, or cannot vouch for. No one is where nothing tells a
 * guest from a member.
 */
export async function isGuest(orm: object, id: string): Promise<boolean> {
  if (tellsPeople(orm)) return (await standingOf(orm, id))?.guest ?? true;
  return marksMembers(orm);
}

/**
 * Whether the person id names is an active member of orm's tenant, for a read
 * on behalf of somebody who has left it: a list that still names them opens
 * nothing, as their own request is refused before it asks. Everyone is where
 * the database keeps no members, or tells nobody apart.
 */
export async function isActiveMember(orm: object, id: string): Promise<boolean> {
  if (ormDefinition(orm)?.people?.members === undefined) return true;
  return (await standingOf(orm, id))?.member ?? false;
}

/**
 * principal with the guest flag the database gives the person it is, or acts
 * for as an agent run: for a principal the runtime makes of somebody who is
 * not calling. A flag it has is kept, and a share link's id, which is a
 * request's alone, is not.
 */
export async function withStanding(orm: object, principal: Principal): Promise<Principal> {
  const { links: _links, ...kept } = principal;
  if (kept.guest) return kept;
  const kind = kept.kind ?? 'user';
  const person = kind === 'user' ? kept.subject : kind === 'agent' && (kept.actingFor?.kind ?? 'user') === 'user' ? kept.actingFor?.subject : undefined;
  if (person === undefined || person === '') return kept;
  return (await isGuest(orm, person)) ? { ...kept, guest: true } : kept;
}

/** Whom a read is made on behalf of: a user, a party or an agent, by its id. */
export interface Reader {
  readonly kind: 'user' | 'party' | 'agent';
  readonly id: string;
}

interface AccessTable {
  readonly def?: { readonly name: string; readonly access?: string; readonly relations?: readonly { readonly field: string; readonly target: string }[] };
}

/**
 * The principal a person who is not calling reads as (D156): a user by its id
 * with its current teams, and with its grants where the database keeps some,
 * a party or an agent with its active grants, and each user with whether it
 * is a guest (withStanding). It holds no permission, so a rule that asks for
 * one refuses it.
 */
export async function readerOf(orm: object, reader: Reader, now = new Date()): Promise<Principal> {
  const principals = await principalsOf(orm, [reader], now, false);
  return principals.get(reader)!;
}

/** @internal Prepare only this transaction's readers. Membership and role
 * lookups are shared, but grants, teams and the final row read stay scoped
 * to each recipient. A missing membership gets no principal. */
export function notificationReaders(orm: object, readers: readonly Reader[], now: Date): Promise<Map<Reader, Principal>> {
  return principalsOf(orm, readers, now, true);
}

async function principalsOf(orm: object, readers: readonly Reader[], now: Date, membersOnly: boolean): Promise<Map<Reader, Principal>> {
  const out = new Map<Reader, Principal>();
  if (readers.length === 0) return out;
  const users = readers.filter(r => r.kind === 'user').map(r => r.id);
  const standings = tellsPeople(orm) ? await standingsOf(orm, users) : undefined;
  const check = membersOnly && ormDefinition(orm)?.people?.members !== undefined;
  const allowed = check ? readers.filter(r => r.kind !== 'user' || standings?.get(idKey(r.id))?.member) : readers;
  const system = (orm as { asSystem(): Record<string, unknown> }).asSystem();
  const tables = Object.entries(system).filter((entry): entry is [string, AccessTable] => typeof entry[1] === 'object' && entry[1] !== null && (entry[1] as AccessTable).def !== undefined);
  const hasGrants = tables.some(([, table]) => table.def?.access === 'grants');
  const holders = allowed.filter(r => r.kind !== 'user' || hasGrants).map(r => r.id);
  const held = await grantsForHolders(system, holders, now);
  const byHolder = new Map<string, GrantReach[]>();
  if (held.length) {
    const member =
      tables.find(([, table]) => table.def?.name === 'UserRoleGrant')?.[1].def?.relations?.find(relation => relation.field === 'role')?.target ??
      tables.find(([, table]) => table.def?.access === 'roles')?.[0];
    const byName = await rolesByName(member === undefined ? undefined : (system[member] as Parameters<typeof rolesByName>[0]), held.map(grant => grant.role));
    for (const grant of held) {
      const holder = idKey(grant.holder);
      const grants = byHolder.get(holder) ?? [];
      grants.push({
        id: String(grant.id),
        targetType: String(grant.targetType),
        targetId: String(grant.targetId),
        reaches: reachesOf(byName.get(String(grant.role))?.reaches as string[] | undefined),
      });
      byHolder.set(holder, grants);
    }
  }
  const teamMembers = hasTeamMembers(orm);
  const unknownGuest = standings !== undefined || marksMembers(orm);
  for (const reader of allowed) {
    const key = idKey(reader.id);
    const user = reader.kind === 'user';
    const grants = user && !hasGrants ? undefined : byHolder.get(key) ?? (user ? undefined : []);
    const guest = user && (standings?.get(key)?.guest ?? unknownGuest);
    // teamsOf returns the union of its inputs. Never pass a group of users.
    const teams = user && teamMembers ? await teamsOf(orm, [reader.id]).catch(() => []) : undefined;
    out.set(reader, {
      subject: reader.id,
      kind: reader.kind,
      permissions: [],
      ...(guest ? { guest: true } : {}),
      ...(grants ? { grants } : {}),
      ...(teams ? { teams } : {}),
    });
  }
  return out;
}
