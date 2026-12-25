import type { Principal } from './auth.js';
import { heldQuery, ormDefinition, ormDialect, ormTenantScope } from './orm.js';
import { quoteIdentifier } from './sql-text.js';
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
