import { heldQuery, ormDefinition, ormDialect, ormTenantScope } from './orm.js';
import { readerOf, standingsOf, tellsPeople } from './people.js';
import type { MentionsDefinition } from './share.js';
import { quoteIdentifier } from './sql-text.js';
import { idKey, uuidFromDb, uuidToDb, uuidValue } from './uuid.js';

/*
The people a row's documents mention (#1348): a trigger of the database keeps
them in the table's sub-table and says whom a write added, whoever wrote it.
What is left is asked here: who of them may read the row now.

Whoever may not is told nothing by the notifier (notify.ts, mentioned), and
the writer, who can do something about it, is told whom that is: in the
answer of the edit that mentioned them (mentionsUnread), and in the list of
the row's mentions (mentionsOf). Both ask it of the person as they would read
the row themselves: with their teams, their grants, their membership and
whether they are a guest.
*/

/** The mentions table of type's rows in orm's database, or undefined for a type whose documents tell nobody. */
export function mentionsDefinitionOf(orm: object, type: string): MentionsDefinition | undefined {
  return ormDefinition(orm)?.share?.mentions?.[type];
}

/** The repositories of orm by their tables' types. */
interface Reads {
  readonly def: { readonly name: string; readonly key: string; readonly columns: readonly { readonly name: string; readonly uuid?: boolean }[] };
  findOne(filter: Record<string, unknown>): Promise<unknown>;
}

function repositoryOf(orm: object, type: string): Reads {
  const found = Object.values(orm).find(value => typeof value === 'object' && value !== null && (value as Reads).def?.name === type && typeof (value as Reads).findOne === 'function');
  if (!found) throw new Error(`mentions: the repositories hold no ${type}`);
  return found as Reads;
}

/**
 * The ids of the people the documents of type's row key mention now, as the
 * database writes them, in orm's tenant. One whose mention was taken out is
 * not among them.
 */
export async function mentionedPeople(orm: object, type: string, key: unknown): Promise<string[]> {
  const mentions = mentionsDefinitionOf(orm, type);
  if (mentions === undefined) return [];
  const { def } = repositoryOf(orm, type);
  const uuid = def.columns.find(column => column.name === def.key)?.uuid === true;
  if (uuid && uuidValue(String(key)) === undefined) return [];
  const sqlite = ormDialect(orm) === 'sqlite';
  const q = quoteIdentifier;
  const { columns } = mentions;
  const args: unknown[] = [uuid ? uuidToDb(key) : typeof key === 'bigint' ? key.toString() : key];
  let tenancy = '';
  if (columns.tenant !== undefined) {
    const { tenant, bypass } = ormTenantScope(orm);
    if (tenant !== undefined) {
      args.push(tenant.tenantId);
      tenancy = ` AND ${q(columns.tenant)} = ${sqlite ? '?2' : '$2'}`;
    } else if (!bypass) {
      return [];
    }
  }
  const { rows } = await heldQuery(orm, `SELECT ${q(columns.person)} AS person FROM ${q(mentions.table)} WHERE ${q(columns.row)} = ${sqlite ? '?1' : '$1'}${tenancy} AND ${q(columns.removedAt)} IS NULL ORDER BY ${q(columns.mentionedAt)}, ${q(columns.person)}`, args);
  return rows.map(row => uuidToDb(row.person));
}

/**
 * Those of ids, by idKey, who may read type's row key now, each asked as
 * themselves. A user who is disabled or waits for approval, one who is no
 * active member of the tenant, and an id that names no user read nothing.
 */
export async function peopleWhoRead(orm: object, type: string, key: unknown, ids: readonly string[], now = new Date()): Promise<Set<string>> {
  const out = new Set<string>();
  // A database with no User table has nobody to ask as.
  if (ids.length === 0 || !tellsPeople(orm)) return out;
  const standings = await standingsOf(orm, ids);
  for (const id of ids) {
    const standing = standings.get(idKey(id));
    if (standing === undefined || standing.disabled || !standing.member) continue;
    if (await readsRow(orm, await readerOf(orm, { kind: 'user', id }, now), type, key)) out.add(idKey(id));
  }
  return out;
}

/** Whether principal reads type's row key, through its repository. */
async function readsRow(orm: object, principal: unknown, type: string, key: unknown): Promise<boolean> {
  const repository = repositoryOf((orm as { as(principal: unknown): object }).as(principal), type);
  return (await repository.findOne({ [repository.def.key]: { eq: key } })) !== null;
}

/** A person a row's documents mention, and whether they may read the row: a RowMention. */
export interface RowMention {
  readonly id: string;
  readonly reads: boolean;
}

/** The people the documents of type's row key mention now, each with whether they may read the row. */
export async function mentionsOf(orm: object, type: string, key: unknown): Promise<RowMention[]> {
  if (mentionsDefinitionOf(orm, type) === undefined) throw new Error(`mentions: ${type} is marked no @mentions; rebuild the database's types`);
  const people = await mentionedPeople(orm, type, key);
  const readers = await peopleWhoRead(orm, type, key, people);
  return people.map(id => ({ id: uuidFromDb(id), reads: readers.has(idKey(id)) }));
}

/**
 * The people a write of type's row key added to those its documents
 * mentioned before it, who may not read the row, or undefined when it added
 * nobody: what applyUpdate and editDocument tell the writer (#1348), who may
 * then share the row with them.
 */
export async function mentionsUnread(orm: object, type: string, key: unknown, before: readonly string[]): Promise<string[] | undefined> {
  const known = new Set(before.map(id => idKey(id)));
  const added = (await mentionedPeople(orm, type, key)).filter(id => !known.has(idKey(id)));
  if (added.length === 0) return undefined;
  const readers = await peopleWhoRead(orm, type, key, added);
  return added.filter(id => !readers.has(idKey(id))).map(id => uuidFromDb(id));
}
