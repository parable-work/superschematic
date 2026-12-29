import { covers, type Principal } from './auth.js';
import { behaviorCaller, coreOperation } from './behavior-routes.js';
import type { FieldFilter, FieldFilters, RequestFilter } from './filter.js';
import type { RequestContext } from './operation.js';
import { calledOrm, type MergeableRepository, type PlainRepository } from './orm.js';
import { decodeCursor, encodeCursor, refusedCursor, sortTerms, type Page, type PageRequest } from './page.js';
import { HttpProblem, badRequest, conflict, forbidden, notFound, unauthorized, unprocessableEntity } from './problem.js';
import { HOLDS, SEAT } from './row-rule.js';
import { revealed } from './secret.js';
import { NoTenantError, currentTenant } from './tenancy.js';
import { uuidToDb, uuidValue } from './uuid.js';

/*
The handlers of a generated router's table operations (D106): the routes of
an API's operations marked @tableOperation, which read and write the rows
of one table of the API's database through the table's repository in the
database's orm.ts, with no implementation method. The route runs every
step an implemented route runs (the service step, the end-user step and
the permission check among them) and decodes the request as an implemented
route's is; the handler then does what the operation's kind says, a read,
a list, a create, an update, a delete or a restore, and answers the row's view: the
members the operation's result lists, each the row's member of the same
name, and nothing else of the row.

Every handler runs in one transaction of the repositories, as the
request's caller, the route's principal (orm.as), so the row's audit
fields record who called (D87) whichever copy of the runtime the
repositories were opened with, and as the behaviors' caller that principal
gives (behaviorCaller), so a table that composes behaviors is written
through the behaviors' core and a rule's refusal is answered as a behavior
operation answers it (D103). A handler has no hook before or after it.

An operation with a row rule (D108) reaches only the rows that name the
caller: a read, a list, an update and a delete keep the rows one of the
rule's members holds the caller's subject in, so a row that names another
is the 404 of one that is not there, and a create sets each member but
createdBy to the caller. A caller who holds the rule's override permission
reaches every row. A member may be a path through the table's relations
(D156): unit.contract.parties.party keeps the rows whose unit's contract
has a party row that names the caller, one condition of the row's WHERE,
each step a subquery over the next table's rows.

The repositories hold every read and write of the transaction to what its
caller sees (D156): an @audience table's rows the caller is in the audience
of, and for a party or an agent run the rows its grants reach. A row the
caller does not see is the 404 of one that is not there.

A @decrypted member that names a permission (D156) is opened only for a
caller who holds it, and answered masked to any other; each value it opens
is recorded in the database's access log, in the transaction.

A create whose body names the state its row starts in (D109), the field of
a Workflow of the table, creates the row in the Workflow's initial state
and makes the Workflow's transition to that state in the same transaction,
as the caller; a state the initial one does not lead to, or a transition
the caller may not make, is the transition's refusal, and no row is kept.

The refusals are the ones a hand-written operation answers (D42), mapped
once the transaction has rolled back: 404 not_found for a key that holds
no live row under the path's parents, 409 conflict for a unique key
another row holds and for a delete of a row another still references, 400
at the body's member for a relation's key that names no row and for a
null a column does not take, 404 for a parent the path names that does
not exist, and 401 unauthorized for a write that stamps its caller and
has none. No refusal carries a statement's or the
driver's words.

An operation under a parent the path names (docs/{docId}/items) stops for
a soft-deleted parent (#1046): every kind answers 404 not_found, `<Parent>
not found`, before it reads or writes a row, as a graph's routes and a
behavior's do for a soft-deleted row of theirs, and as a create answers for
a parent that does not exist. The handler reads the parent's live row as
the system actor, in the caller's tenant: the check is that the parent is
live, and the operation's own rows stay held to its row rule and to what
the repositories show its caller. A parent whose table has no deletedAt is
not read.

It imports nothing from pg or the repositories, so the main entry stays
free of them: it takes the repositories as a value, reads a table's
columns from the definition its repository holds, and recognizes an error
by its shape, the repositories' NotFoundError, NoUserError,
ImportForbiddenError and PageKeyError by their names and a Postgres error by its SQLSTATE,
whichever copy of the runtime or the driver threw it.
*/

/** Default maximum list length enforced by an add @tableOperation when max is unset (ir.DefaultTableOperationMax, #814). */
const DEFAULT_TABLE_OPERATION_MAX = 500;

/** What a table operation does, which its HTTP method and shape decide (ir.TableOperationKinds). */
export type TableOperationKind = 'read' | 'list' | 'create' | 'update' | 'upsert' | 'delete' | 'merge' | 'restore' | 'add' | 'remove';

/**
 * One nested view a table operation's result loads through a to-one or
 * one-to-many relation of its table (D90, D106, #679).
 */
export interface TableInclude {
  /** Target table type name (for access log targetType). */
  readonly type: string;
  /** Target table's key member name (for access log targetId). */
  readonly key?: string;
  /** True for a one-to-many relation (list of nested views). */
  readonly many?: boolean;
  /** The members of the nested view, in view order. */
  readonly view: readonly string[];
  /** The members of the nested view marked @decrypted. */
  readonly decrypted?: readonly string[];
  /** The @decrypted members of the nested view gated by a reveal permission (D156). */
  readonly reveal?: Readonly<Record<string, string>>;
  /** Further nested relations inside this view, recursively. */
  readonly include?: Readonly<Record<string, TableInclude>>;
}

/**
 * A table operation as the generated router carries it (D106): what the
 * loader filled of the operation's @tableOperation, and the members of its
 * views.
 */
export interface TableOperation {
  readonly kind: TableOperationKind;
  /** The table, or for a read and a list a keyed projection (D90), by its type: what a refusal names. */
  readonly type: string;
  /** The member of the repositories that holds the type's repository. */
  readonly repository: string;
  /** The table's key: the path parameter of a read, an update and a delete, and the row's member. Absent for a list and a create. */
  readonly key?: string;
  /**
   * The path parameters beside the key, each the key of one of the table's
   * to-one relations and the row's member that holds it (teamId): a create
   * sets each from the path, and every other kind keeps only the rows that
   * hold the path's.
   */
  readonly parents?: readonly string[];
  /**
   * The row's member that holds a membership's tenant, for an operation
   * over the @tenantMembers table (#1123): the request's tenant holds it
   * as a parent the path never names. A create writes it, and every other
   * kind keeps only the rows of the request's tenant.
   */
  readonly tenant?: string;
  /**
   * Members of the row and what each must hold (#820), for a read, an
   * update and a list of a table several uses share: a row that holds
   * something else is not there.
   */
  readonly fixed?: Readonly<Record<string, unknown>>;
  /**
   * The members of the view only the caller by names sees (#820): one whom
   * overridePermission lets read the row gets null. by then names one
   * member, which holds text.
   */
  readonly own?: readonly string[];
  /** The members of the result's view, each the row's member of the same name. */
  readonly view: readonly string[];
  /** The members of the view marked @decrypted, each the opened value of its Encrypted<T> column. */
  readonly decrypted?: readonly string[];
  /**
   * The @decrypted members only a holder of a permission sees (D156), by
   * member: any other caller gets the member masked, and each value opened
   * is recorded in the access log.
   */
  readonly reveal?: Readonly<Record<string, string>>;
  /**
   * The view's @computed members (#812), by member: each the use and field
   * a behavior of the table computes at a read ('rollups.values'), which
   * the handler fills from the use's view (orm.ts's UseView), read through
   * the behaviors' core as the caller, once per row, so a count leaves out
   * the rows the caller may not read. A value the read leaves out is null.
   */
  readonly computed?: Readonly<Record<string, string>>;
  /** The members of a create's, an update's and a restore's body, each the row's member it sets. Absent for a restore that takes none. */
  readonly body?: readonly string[];
  /** A list's SearchQuery argument (D62), by its query parameter. */
  readonly search?: string;
  /**
   * A list's filter's paths (#811), by the name the request filters by:
   * each a related row's field, dotted, through the table's to-one and
   * one-to-many relations (teamKey: 'team.key'). An item matches when
   * some related row the caller sees matches.
   */
  readonly paths?: Readonly<Record<string, string>>;
  /**
   * The row rule (D108): the row's members that name who may reach it,
   * each a member that holds a subject, a UUID, a list of UUIDs (#735), a
   * to-one relation's key, text or createdBy, or a path to one through the
   * table's relations (D156), dotted. Absent reaches every row the route
   * admits.
   */
  readonly by?: readonly string[];
  /** The permission whose holder the row rule does not hold back. */
  readonly overridePermission?: string;
  /**
   * The members of a create's body that name the state the row starts in
   * (D109), each the field of a Workflow of the table: the row is created
   * in the Workflow's initial state and moved by its transition.
   */
  readonly starts?: readonly string[];
  /**
   * Whether a create's body carries the expanded behaviors member (#729):
   * each behavior use's create parameters, passed to repository.createOne
   * in its options ({ behaviors }) instead of row columns.
   */
  readonly behaviors?: boolean;
  /**
   * The @stateMachine transition guards for members of an update's body
   * (D118), by member: checked against the row's current value before the
   * update writes, refusing any move not listed with 409 conflict naming
   * both states.
   */
  readonly transitions?: Readonly<Record<string, (from: never, to: never) => boolean>>;
  /** The ID-list column mutated by an add or remove operation (#814). */
  readonly member?: string;
  /** Tombstone masking config when the @source table implements Moderation (#931). */
  readonly tombstone?: { readonly field: string; readonly moderatorPermission: string };
  /** Whose ID an add or remove operates on when not supplied as {member}: 'caller' uses the authenticated caller's subject (#814). */
  readonly of?: 'caller';
  /** Maximum list length enforced by an add operation (#814); defaults to 500 when unset. */
  readonly max?: number;
  /** Nested views loaded through to-one and one-to-many relations via ORM include (D90, #679). */
  readonly include?: Readonly<Record<string, TableInclude>>;
  /** True for a list of the table's soft-deleted rows (#1360), the last deleted first unless the request sorts them. */
  readonly deleted?: boolean;
}

/** The request a table operation's handler takes: what the route decoded of it. */
export interface TableRequest {
  readonly path: Readonly<Record<string, unknown>>;
  readonly query: Readonly<Record<string, unknown>>;
  /** The body, as the operation's input type's parser read it: a member the request left out is absent, and one it sent as null is null. */
  readonly input?: unknown;
  /** Optional optimistic `_version` fence (#679); falls back to the request's `If-Match` header when unset. */
  readonly expectedVersion?: number;
}

type Row = Readonly<Record<string, unknown>>;
type Values = Record<string, unknown>;

/** A column of a table's definition, as a repository holds it (orm.ts's TableColumn): what the handlers read of it. */
interface ColumnShape {
  /** The row's member. */
  readonly name: string;
  /** Its column, quoted for SQL where it must be. */
  readonly column: string;
  /** The column is NOT NULL. */
  readonly required?: boolean;
  /** The target type of a to-one relation, whose key the column holds. */
  readonly relation?: string;
  /** The column holds a UUID, or with list a list of them. */
  readonly uuid?: boolean;
  /** The column holds a list. */
  readonly list?: boolean;
  /** The audit field the column is, which the repository stamps. */
  readonly audit?: string;
  /** The operations of the column's filter. */
  readonly filter?: readonly string[];
  /** The primary key. */
  readonly key?: boolean;
}

/**
 * A table's repository, as the handlers run it, with the definition it
 * holds, the mergeInto of a Mergeable table (D147), the restore of one that
 * keeps its deleted rows (#1360), and the repositories of
 * the ORM's tables, by member, which a path through a relation steps to.
 */
type RepositoryShape = Pick<PlainRepository<Row>, 'def' | 'findOne' | 'findPage' | 'createOne' | 'createMany' | 'updateOne' | 'updateOneIfVersion' | 'upsertOne' | 'deleteOne' | 'deleteOneIfVersion' | 'restore'> &
  Partial<Pick<MergeableRepository<unknown>, 'mergeInto'>> & { readonly peers?: Readonly<Record<string, RepositoryShape>> };

/** A Workflow's operations on a repository, under the field's member (orm.ts's UseOperations): what a create that names a starting state runs. */
interface UseShape {
  transition?(key: unknown, params: Values): Promise<unknown>;
}

/** The repositories, as the handlers open a transaction of them (orm.ts's Orm). */
interface OrmShape {
  as(principal: unknown): OrmShape;
  withBehaviorCaller(caller: unknown): OrmShape;
  transaction<T>(fn: (tx: TxShape) => Promise<T>): Promise<T>;
}

/** A transaction's repositories, and the system actor's view of them. */
type TxShape = Readonly<Record<string, RepositoryShape | undefined>> & { asSystem?(): TxShape };

/** The columns of a repository's table, or none when it holds no definition. */
function columnsOf(repository: RepositoryShape): readonly ColumnShape[] {
  return repository.def?.columns ?? [];
}

/** A fence of a table's definition, as refusalOf matches a trigger refusal against it (D119). */
interface FenceShape {
  readonly field?: string;
  readonly column: string;
  readonly constraint?: string;
}

/** The @fenced counters of a repository's table, or none when it holds no definition. */
function fencesOf(repository: RepositoryShape): readonly FenceShape[] {
  return repository.def?.fences ?? [];
}

/** The constraint name a fence's trigger raises: the definition's own, or <table>_<column>_fence. */
function fenceConstraint(table: string | undefined, fence: FenceShape): string | undefined {
  if (fence.constraint !== undefined && fence.constraint !== '') return fence.constraint;
  if (table === undefined || table === '') return undefined;
  return `${unquoted(table)}_${unquoted(fence.column)}_fence`;
}

/** The body's validation shape (hono.ts's inputRefusal): the 400 of one member of an input that breaks a rule. */
export function memberRefusal(member: string, validator: string, message: string, cause: unknown): HttpProblem {
  return membersRefusal([member], validator, message, cause);
}

/** memberRefusal of each of members, which break the same rule. */
export function membersRefusal(members: readonly string[], validator: string, message: string, cause: unknown): HttpProblem {
  return badRequest('Request body does not match the declared input', {
    cause,
    details: { location: 'body', reason: 'validation failed' },
    extensions: { errors: Object.fromEntries(members.map(member => [member, [{ validator, message }]])) },
  });
}

/** A Postgres error, as the driver throws one: its SQLSTATE, and the words it has for the row, the columns, the constraint, and the message. */
interface DatabaseError {
  readonly code: string;
  readonly detail?: string;
  readonly column?: string;
  readonly constraint?: string;
  readonly message?: string;
}

/** The SQLSTATEs the handlers answer: a unique key held, a foreign key that names no row, a null a column does not take, a @fenced or @stateMachine check refusal, and an RLS insufficient_privilege refusal. */
const UNIQUE_VIOLATION = '23505';
const FOREIGN_KEY_VIOLATION = '23503';
const NOT_NULL_VIOLATION = '23502';
const CHECK_VIOLATION = '23514';
const INSUFFICIENT_PRIVILEGE = '42501';

const SQLSTATE = /^[0-9A-Z]{5}$/u;

/** The SQLite constraint messages mapped onto Postgres's SQLSTATEs so table routes handle both dialects alike. */
const SQLITE_CONSTRAINTS: readonly { readonly words: string; readonly code: string }[] = [
  { words: 'UNIQUE constraint failed: ', code: UNIQUE_VIOLATION },
  { words: 'NOT NULL constraint failed: ', code: NOT_NULL_VIOLATION },
  { words: 'FOREIGN KEY constraint failed: ', code: FOREIGN_KEY_VIOLATION },
  { words: 'FOREIGN KEY constraint failed', code: FOREIGN_KEY_VIOLATION },
];

const SQLITE_STATE_GUARD_SUFFIX = ' cannot make this move: its state machine does not list it';
const SQLITE_DIRECTORY_GUARD = /(\S+) is the directory's: only the directory sync writes the row/u;

/** Parses a SQLite or D1 constraint message into a Postgres-shaped DatabaseError, or undefined for any other message. */
function sqliteDatabaseError(message: string): DatabaseError | undefined {
  // A @fenced trigger aborts with "<table>.<column> is fenced: ..." (D119);
  // map it to Postgres check_violation (23514) with <table>_<column>_fence.
  const fencedAt = message.indexOf(' is fenced:');
  if (fencedAt > 0) {
    let target = message.slice(0, fencedAt);
    const sep = Math.max(target.lastIndexOf(' '), target.lastIndexOf(':'), target.lastIndexOf('\t'), target.lastIndexOf('\n'));
    if (sep >= 0) target = target.slice(sep + 1);
    const dot = target.indexOf('.');
    if (dot > 0 && dot < target.length - 1) {
      const table = target.slice(0, dot);
      const column = target.slice(dot + 1);
      return { code: CHECK_VIOLATION, column, constraint: `${table}_${column}_fence` };
    }
  }
  // A @stateMachine guard aborts with "<table>.<column> cannot make this move: its state machine does not list it" (D118);
  // map it to Postgres check_violation (23514) with <table>_<column>_transition_guard.
  const guardAt = message.indexOf(SQLITE_STATE_GUARD_SUFFIX);
  if (guardAt > 0) {
    let target = message.slice(0, guardAt);
    const sep = Math.max(target.lastIndexOf(' '), target.lastIndexOf(':'), target.lastIndexOf('\t'), target.lastIndexOf('\n'));
    if (sep >= 0) target = target.slice(sep + 1);
    const dot = target.indexOf('.');
    if (dot > 0 && dot < target.length - 1) {
      const table = target.slice(0, dot);
      const column = target.slice(dot + 1);
      return {
        code: CHECK_VIOLATION,
        column,
        constraint: `${table}_${column}_transition_guard`,
        message: `${target}${SQLITE_STATE_GUARD_SUFFIX}`,
      };
    }
  }
  // The guard of a row the issuer's directory keeps aborts with "<table> is
  // the directory's: ..." (#1323); map it to <table>_directory_guard.
  const directory = SQLITE_DIRECTORY_GUARD.exec(message);
  if (directory) return { code: CHECK_VIOLATION, constraint: `${directory[1]}_directory_guard` };
  for (const { words, code } of SQLITE_CONSTRAINTS) {
    const at = message.indexOf(words);
    if (at < 0) continue;
    if (!words.endsWith(': ')) return { code };
    let named = message.slice(at + words.length);
    const d1 = named.indexOf(': SQLITE_CONSTRAINT');
    if (d1 >= 0) named = named.slice(0, d1);
    const paren = named.indexOf(' (');
    if (paren >= 0) named = named.slice(0, paren);
    if (named.startsWith('index ')) return { code };
    const columns: string[] = [];
    for (const part of named.split(', ')) {
      const dot = part.lastIndexOf('.');
      if (dot < 0) {
        columns.length = 0;
        break;
      }
      columns.push(part.slice(dot + 1).trim());
    }
    if (code === UNIQUE_VIOLATION) {
      return columns.length > 0 ? { code, detail: `Key (${columns.join(', ')})=(...) already exists.` } : { code };
    }
    if (code === NOT_NULL_VIOLATION) {
      return columns.length === 1 ? { code, column: columns[0] } : { code };
    }
    if (code === FOREIGN_KEY_VIOLATION) {
      return columns.length === 1 ? { code, detail: `Key (${columns[0]})=(...) is not present.`, column: columns[0] } : { code };
    }
    return { code };
  }
  return undefined;
}

/** The Postgres or SQLite constraint error an error is, or is caused by; undefined for any other. */
export function databaseError(error: unknown): DatabaseError | undefined {
  for (let candidate = error, depth = 0; candidate !== null && typeof candidate === 'object' && depth < 4; depth++) {
    const { code, detail, column, constraint, message } = candidate as {
      code?: unknown;
      detail?: unknown;
      column?: unknown;
      constraint?: unknown;
      message?: unknown;
    };
    if (typeof code === 'string' && SQLSTATE.test(code)) {
      return {
        code,
        ...(typeof detail === 'string' ? { detail } : {}),
        ...(typeof column === 'string' ? { column } : {}),
        ...(typeof constraint === 'string' ? { constraint } : {}),
        ...(typeof message === 'string' ? { message } : {}),
      };
    }
    if (typeof message === 'string') {
      const sqlite = sqliteDatabaseError(message);
      if (sqlite !== undefined) return sqlite;
    }
    candidate = (candidate as { cause?: unknown }).cause;
  }
  return undefined;
}

/** A column's name as Postgres reports it: without the quotes a statement names it in. */
function unquoted(column: string): string {
  return column.startsWith('"') && column.endsWith('"') && column.length > 1 ? column.slice(1, -1).replaceAll('""', '"') : column;
}

/**
 * The columns a constraint's violation names: Postgres's detail lists them
 * before the values, "Key (team_id, slug)=(…)", whatever language its
 * words are in. None for a detail that lists none, and for a key over an
 * expression, whose parts are no column.
 */
function violatedColumns(detail: string | undefined, columns: readonly ColumnShape[], tenantColumn?: string): ColumnShape[] | undefined {
  const listed = /\(([^()]*)\)=\(/u.exec(detail ?? '')?.[1];
  if (listed === undefined) return undefined;
  const skipTenant = tenantColumn !== undefined ? unquoted(tenantColumn) : 'tenant_id';
  const hasDeclaredTenant = columns.some(candidate => unquoted(candidate.column) === skipTenant);
  const out: ColumnShape[] = [];
  for (const part of listed.split(',')) {
    const name = unquoted(part.trim());
    if (name === skipTenant && !hasDeclaredTenant) continue;
    const column = columns.find(candidate => unquoted(candidate.column) === name);
    if (!column) return undefined;
    out.push(column);
  }
  return out.length > 0 ? out : undefined;
}

/** A list of names as a sentence holds it: a, b and c. */
function listed(names: readonly string[]): string {
  return names.length < 2 ? names.join('') : `${names.slice(0, -1).join(', ')} and ${names[names.length - 1]}`;
}

/**
 * The problem a table operation answers an error of its transaction with
 * (D42), or the error itself for one it has no answer for, which the route
 * then answers as any error it did not expect:
 *
 * - the repositories' NotFoundError, a row that went between the
 *   handler's read and its write: 404 not_found;
 * - their NoUserError, a write that stamps its caller with none: 401
 *   unauthorized;
 * - their ImportForbiddenError, a create that gives a row its times from
 *   a caller who may not (#1044): 403 forbidden. A table operation's
 *   create passes no times, so a request names none through it;
 * - their PageKeyError, a cursor that names no row of its order: the
 *   refused-cursor 400;
 * - a unique key another row holds (23505): 409 conflict, naming the key's
 *   members when the violation lists its columns;
 * - on a create and an update, a foreign key that names no row (23503):
 *   400 at the body's member that holds it, validator reference, or 404
 *   not_found when the member is a parent's, the row the path names;
 * - on a delete, a foreign key that still holds the row (23503 too):
 *   409 conflict, the row is still referenced;
 * - a null a column does not take (23502): 400 at the body's member,
 *   validator required, as updateOne's own check answers it;
 * - a team or a membership the issuer's directory keeps (23514 under its
 *   guard's name): 409 conflict.
 */
function refusalOf(
  operation: TableOperation,
  columns: readonly ColumnShape[],
  error: unknown,
  fences: readonly FenceShape[] = [],
  tableName?: string,
  tenantColumn?: string
): unknown {
  if (error instanceof HttpProblem) return error;
  const name = error instanceof Error ? error.name : undefined;
  if (name === 'NoTenantError') return forbidden('Tenant context is required', { cause: error });
  // A create or a move under a row the caller does not see, or none holds:
  // answered as the foreign key's violation is.
  if (name === 'NotFoundError' && typeof (error as { member?: unknown }).member === 'string') {
    const { member, type } = error as { member: string; type?: string };
    if (!operation.parents?.includes(member) && operation.body?.includes(member)) return memberRefusal(member, 'reference', `names no ${type ?? 'row'}`, error);
    return notFound(`${type ?? 'row'} not found`, { cause: error });
  }
  if (name === 'NotFoundError') return notFound(`${operation.type} not found`, { cause: error });
  if (name === 'VersionConflictError') {
    return conflict(error instanceof Error && error.message !== '' ? error.message : `${operation.type} conflicts with a concurrent write`, { cause: error });
  }
  if (name === 'ListLimitError') {
    return unprocessableEntity(error instanceof Error && error.message !== '' ? error.message : `${operation.type} list limit exceeded`, { cause: error });
  }
  if (name === 'NoUserError') return unauthorized(undefined, { cause: error });
  if (name === 'PageKeyError') return refusedCursor();
  // A merge that would write a row of another table the caller may not write (D156).
  if (name === 'MergeError' && (error as { code?: unknown }).code === 'out_of_reach') {
    return forbidden(error instanceof Error ? error.message : `${operation.type} cannot be merged by its caller`, { cause: error });
  }
  // A merge of a row into itself, or into a row under it (D147).
  if (name === 'MergeError') return conflict(error instanceof Error ? error.message : `${operation.type} cannot be merged so`, { cause: error });
  // A party's or an agent run's write that leaves a row its grants do not reach (D156).
  if (name === 'AccessRefusedError') return forbidden(`${operation.type}: the row is not one the caller's grants reach`, { cause: error });
  // A create that gives a row its times, from a caller who may not (#1044).
  if (name === 'ImportForbiddenError') return forbidden(`${operation.type}: its caller may not give a row its times`, { cause: error });
  const failed = databaseError(error);
  if (!failed) return error;
  const body = operation.body ?? [];
  switch (failed.code) {
    case UNIQUE_VIOLATION: {
      const held = violatedColumns(failed.detail, columns, tenantColumn);
      return conflict(
        held ? `${operation.type} with that ${listed(held.map(column => column.name))} already exists` : `${operation.type} conflicts with an existing row`,
        { cause: error }
      );
    }
    case FOREIGN_KEY_VIOLATION: {
      // A delete breaks a foreign key only from the other side: a row of
      // another table still points at this one.
      if (operation.kind === 'delete') return conflict(`${operation.type} is still referenced`, { cause: error });
      if (operation.kind !== 'create' && operation.kind !== 'update' && operation.kind !== 'upsert' && operation.kind !== 'restore') return error;
      for (const column of violatedColumns(failed.detail, columns, tenantColumn) ?? []) {
        const related = column.relation ?? 'row';
        if (operation.parents?.includes(column.name)) return notFound(`${related} not found`, { cause: error });
        if (body.includes(column.name)) return memberRefusal(column.name, 'reference', `names no ${related}`, error);
      }
      return error;
    }
    case NOT_NULL_VIOLATION: {
      const column = columns.find(candidate => unquoted(candidate.column) === failed.column);
      return column && body.includes(column.name) ? memberRefusal(column.name, 'required', 'required field', error) : error;
    }
    case CHECK_VIOLATION: {
      if (failed.constraint !== undefined) {
        // A @stateMachine guard refuses a transition not listed on the
        // field's machine (D118), naming <table>_<column>_transition_guard.
        if (failed.constraint.endsWith('_transition_guard')) {
          const message =
            failed.message !== undefined && failed.message !== ''
              ? failed.message
              : `${operation.type} cannot make that state transition`;
          return conflict(message, { cause: error });
        }
        // The guard of a team or a membership the issuer's directory keeps
        // (#1323), which its sync alone writes.
        if (failed.constraint.endsWith('_directory_guard')) {
          return conflict(`the issuer's directory keeps the ${operation.type}: only the directory sync writes it`, { cause: error });
        }
        // A @fenced trigger refuses a write that did not advance its counter by
        // one (D119), naming <table>_<column>_fence.
        const fence = fences.find(candidate => fenceConstraint(tableName, candidate) === failed.constraint);
        if (fence) {
          const field = fence.field ?? columns.find(candidate => unquoted(candidate.column) === unquoted(fence.column))?.name;
          const subject = field ? `${operation.type} ${field}` : operation.type;
          return conflict(`${subject} conflicts with a concurrent write`, { cause: error });
        }
      }
      return error;
    }
    case INSUFFICIENT_PRIVILEGE: {
      return forbidden('Access denied', { cause: error });
    }
  }
  return error;
}

/**
 * Runs a table operation's work in one transaction of the repositories,
 * as the route's principal, or as no one without one. A principal whose
 * subject is no user's id stamps no write, as the Go server's WithCaller
 * binds no one for it, so a write that stamps its caller is the 401; its
 * reads are its own, a guest's or a member's (#1360);
 * and as the behaviors' caller the route gives, on the operation's
 * repository. It resolves to what the work answers. An error is mapped once the transaction has rolled
 * back: a refusal of the behaviors' core as a behavior operation answers
 * it (coreOperation), and any other as refusalOf says.
 */
async function inTransaction<T>(orm: object, operation: TableOperation, ctx: RequestContext, request: TableRequest, work: (repository: RepositoryShape, tx: TxShape) => Promise<T>): Promise<T> {
  let columns: readonly ColumnShape[] = [];
  let fences: readonly FenceShape[] = [];
  let tableName: string | undefined;
  let tenantColumn: string | undefined;
  try {
    return await coreOperation(() =>
      (calledOrm(orm, ctx.principal ?? null) as OrmShape)
        .withBehaviorCaller(behaviorCaller(ctx))
        .transaction(async tx => {
          const repository = tx[operation.repository];
          if (!repository) throw new Error(`table operation: the repositories hold no ${operation.repository}, the repository of ${operation.type}`);
          columns = columnsOf(repository);
          fences = fencesOf(repository);
          tableName = repository.def?.table;
          tenantColumn = repository.def?.tenantScoped ? (repository.def.tenantColumn ?? 'tenant_id') : undefined;
          await liveParents(operation, columns, tx, request);
          return work(repository, tx);
        })
    );
  } catch (error) {
    throw refusalOf(operation, columns, error, fences, tableName, tenantColumn);
  }
}

/**
 * Stops an operation under a soft-deleted parent (#1046): each parent the
 * path names whose table keeps deleted rows must hold a live row of the
 * path's key, or the operation is the 404 of a parent that is not there,
 * `<Parent> not found`, whatever its kind, before it reads or writes a row.
 * A graph's routes and a behavior's answer the same for a soft-deleted row
 * of theirs. The parent is read as the system actor, in the caller's
 * tenant: the check is that the parent is live, and the operation's own
 * rows stay held to its row rule and to what the repositories show its
 * caller (D156). A parent whose table keeps no deleted rows is not read:
 * its row is there or the row under it is not.
 */
async function liveParents(operation: TableOperation, columns: readonly ColumnShape[], tx: TxShape, request: TableRequest): Promise<void> {
  const parents = operation.parents ?? [];
  if (parents.length === 0) return;
  let system: TxShape | undefined;
  for (const parent of parents) {
    const relation = columns.find(candidate => candidate.name === parent)?.relation;
    if (relation === undefined) continue;
    system ??= tx.asSystem?.() ?? tx;
    const target = Object.values(system).find(candidate => typeof candidate === 'object' && candidate?.def?.name === relation) as RepositoryShape | undefined;
    if (!target?.def?.softDelete) continue;
    const key = target.def.key ?? target.def.columns?.find(candidate => candidate.key)?.name;
    if (key === undefined) continue;
    // The key alone is read, where the definition can select (D90): the
    // check opens no encrypted field of the parent and reads no other value.
    const filter = { [key]: { eq: request.path[parent] } };
    const found = target.def.statements?.selectColumn === undefined ? await target.findOne(filter) : await target.findOne(filter, { select: [key] });
    if (found === null) throw notFound(`${relation} not found`);
  }
}

/** The condition no row meets: a key in no keys. */
const NO_ROW = Symbol('no row');

/**
 * The rows an operation's row rule reaches for the request's caller
 * (D108): undefined for every row, an operation with no rule's and a
 * caller's who holds its override permission; else the repository's
 * filter that keeps the rows one of the rule's members holds the caller's
 * subject in, or NO_ROW when none can, a request with no caller's and a
 * subject that is no UUID against members that hold only UUIDs. A member
 * that holds a UUID is compared with a subject that is one, in either of
 * its forms, and text with the subject as it is. A member the repository
 * keeps no equality filter for is the generator's error, thrown before
 * anything is read: a filter drops a member it does not know, and a rule
 * that dropped one would reach every row.
 */
/**
 * Resolves the subject a row rule (`by: ['ownerId']`) stamps or matches against.
 * For an agent run, owner columns reference the `actingFor` user rather than the `AgentRun` UUID.
 */
function rowRuleSubject(principal: Principal | null | undefined): { readonly subject?: string; readonly agentWithoutUser?: boolean } {
  if (!principal) return {};
  // Everyone who holds a share link is one subject, which owns nothing (#1360).
  if (principal.kind === 'link') return {};
  if (principal.kind === 'agent') {
    if (principal.actingFor?.kind === 'user' && principal.actingFor.subject) {
      return { subject: principal.actingFor.subject };
    }
    return { agentWithoutUser: true };
  }
  return principal.subject ? { subject: principal.subject } : {};
}

const SEAT_PREFIX = 'seat:';

type RowRuleMember =
  | { readonly kind: 'column'; readonly steps: string[]; readonly column: ColumnShape }
  | { readonly kind: 'seat'; readonly seat: string };

function reachOf(operation: TableOperation, repository: RepositoryShape, ctx: RequestContext): Values | typeof NO_ROW | undefined {
  const by = operation.by ?? [];
  if (by.length === 0) return undefined;
  const members: RowRuleMember[] = by.map(member => {
    if (member.startsWith(SEAT_PREFIX)) {
      const seat = member.slice(SEAT_PREFIX.length);
      const seats = repository.def?.seats?.seats;
      if (!seats || !Object.hasOwn(seats, seat)) {
        throw new Error(`table operation: the row rule of ${operation.type} names ${member}, which its repository keeps no Seats definition for; rebuild the database's types`);
      }
      return { kind: 'seat', seat };
    }
    return { kind: 'column', ...pathOf(operation, repository, member) };
  });
  const principal = ctx.principal;
  const override = operation.overridePermission;
  if (override !== undefined && principal?.permissions.some(granted => covers(granted, override))) return undefined;
  const { subject } = rowRuleSubject(principal);
  if (subject === undefined || subject === '') return NO_ROW;
  const named: Values[] = [];
  for (const member of members) {
    if (member.kind === 'seat') {
      named.push({ [SEAT]: { seat: member.seat, subject } });
      continue;
    }
    const { steps, column } = member;
    if (column.uuid === true && uuidValue(subject) === undefined) continue;
    // A list of ids holds the caller where it holds its id (#735), a
    // condition of the rule's alone.
    let filter: Values = { [column.name]: column.list === true ? { [HOLDS]: subject } : { eq: subject } };
    for (const step of [...steps].reverse()) filter = { [step]: filter };
    named.push(filter);
  }
  return named.length === 0 ? NO_ROW : { anyOf: named };
}

/**
 * A member of a row rule (D108), or a path to one (D156): the relations it
 * steps through, each a to-one or a one-to-many relation of the table the
 * step before reached, and the column at its end, which holds the subject.
 * A step or a member the repositories do not know is the generator's
 * error, thrown before anything is read: a filter drops a member it does
 * not know, and a rule that dropped one would reach every row.
 */
function pathOf(operation: TableOperation, repository: RepositoryShape, member: string): { steps: string[]; column: ColumnShape } {
  const steps = member.split('.');
  const last = steps.pop()!;
  let at = repository;
  for (const step of steps) {
    const target = at.def?.relations?.find(rel => rel.field === step)?.target ?? at.def?.many?.find(rel => rel.name === step)?.target;
    const next = target === undefined ? undefined : at.peers?.[target];
    if (next === undefined) {
      throw new Error(`table operation: the row rule of ${operation.type} names ${member}, whose step ${step} is no relation its repositories reach; rebuild the database's types`);
    }
    at = next;
  }
  const column = columnsOf(at).find(candidate => candidate.name === last);
  if (!column?.filter?.includes('eq') && !(column?.list === true && column.uuid === true)) {
    throw new Error(`table operation: the row rule of ${operation.type} names ${member}, which its repository keeps no equality filter for; rebuild the database's types`);
  }
  return { steps, column };
}

interface OpenedReveal {
  readonly targetType: string;
  readonly targetId: string | null;
  readonly field: string;
}

/** Builds the ORM `include` tree from a table operation's nested view map (D90, #679). */
function ormIncludeOf(include?: Readonly<Record<string, TableInclude>>): Values | undefined {
  if (!include) return undefined;
  const entries = Object.entries(include);
  if (entries.length === 0) return undefined;
  const out: Values = {};
  for (const [relation, spec] of entries) {
    const nested = ormIncludeOf(spec.include);
    out[relation] = nested === undefined ? true : { include: nested };
  }
  return out;
}

interface ViewProjectionSpec {
  readonly type: string;
  readonly key?: string;
  readonly view: readonly string[];
  readonly decrypted?: readonly string[];
  readonly reveal?: Readonly<Record<string, string>>;
  readonly include?: Readonly<Record<string, TableInclude>>;
  readonly tombstone?: { readonly field: string; readonly moderatorPermission: string };
}

/**
 * Projects one row (root or nested) onto the view's declared members (D106),
 * recursively projecting included to-one and one-to-many relations (D90, #679)
 * and opening `@decrypted` members while respecting reveal permissions (D156).
 * A root row a moderator removed (#931) masks the tombstone's field and
 * moderationRemovedBy for a caller without the moderator permission, and
 * carries a tombstone.
 */
function projectView(spec: ViewProjectionSpec, row: Row, ctx?: RequestContext, opened?: OpenedReveal[]): Values {
  const tombstone = spec.tombstone;
  const isModeratedRemoved =
    tombstone !== undefined &&
    row.moderationRemovedAt !== null &&
    row.moderationRemovedAt !== undefined &&
    !ctx?.principal?.permissions.some(granted => covers(granted, tombstone.moderatorPermission));

  const view: [string, unknown][] = spec.view.map(member => {
    if (isModeratedRemoved && member === tombstone!.field) {
      return [member, null];
    }
    if (isModeratedRemoved && member === 'moderationRemovedBy') {
      return [member, null];
    }
    const nested = spec.include?.[member];
    if (nested !== undefined) {
      const value = row[member];
      if (nested.many) {
        const items = Array.isArray(value) ? (value as readonly Row[]) : [];
        return [member, items.map(item => projectView(nested, item, ctx, opened))];
      }
      if (value === null || value === undefined || typeof value !== 'object') return [member, null];
      return [member, projectView(nested, value as Row, ctx, opened)];
    }
    if (!spec.decrypted?.includes(member)) return [member, row[member]];
    const permission = spec.reveal?.[member];
    if (permission === undefined) return [member, revealed(row[member])];
    if (!ctx?.principal?.permissions.some(granted => covers(granted, permission))) return [member, row[member]];
    if (row[member] !== null && row[member] !== undefined) {
      opened?.push({
        targetType: spec.type,
        targetId: spec.key === undefined ? null : String(row[spec.key] ?? ''),
        field: member,
      });
    }
    return [member, revealed(row[member])];
  });
  const out = Object.fromEntries(view);
  if (isModeratedRemoved) {
    out.tombstone = {
      removed: true,
      reason: String(row.moderationTombstoneReason ?? 'removed by moderator'),
    };
  }
  return out;
}

/** A use's view on a repository, under the use's member (orm.ts's UseView): what a @computed member reads. */
type ViewShape = (key: unknown) => Promise<Readonly<Record<string, unknown>> | null | undefined>;

/**
 * The @computed members of a row's view (#812), each the value its use's
 * view answers for the row: the repository reads the row through the
 * behaviors' core as the transaction's behavior caller, the route's, once
 * per use, so a count leaves out the rows the caller may not read. A value
 * the read leaves out (a min of no row) is null. A use the repository
 * holds no view for is the generator's error.
 */
async function computedOf(operation: TableOperation, repository: RepositoryShape, row: Row): Promise<Values> {
  const out: Values = {};
  const computed = Object.entries(operation.computed ?? {});
  if (computed.length === 0) return out;
  const key = repository.def?.key;
  if (key === undefined) throw new Error(`table operation: ${operation.type}'s repository names no key, which its view's @computed members read the row by`);
  const read = new Map<string, Readonly<Record<string, unknown>>>();
  for (const [member, path] of computed) {
    const dot = path.indexOf('.');
    const use = path.slice(0, dot);
    const field = path.slice(dot + 1);
    let fields = read.get(use);
    if (fields === undefined) {
      const view = ((repository as unknown as Record<string, { readonly view?: ViewShape } | undefined>)[use])?.view;
      if (typeof view !== 'function') {
        throw new Error(`table operation: ${operation.type}'s view computes ${member} from ${path}, and its repository holds no view under ${use}; rebuild the database's types`);
      }
      fields = (await view(row[key])) ?? {};
      read.set(use, fields);
    }
    out[member] = fields[field] ?? null;
  }
  return out;
}

/** The members operation keeps to the caller its row rule names, null for any other. */
function othersOf(operation: TableOperation, row: Row, ctx: RequestContext): Values {
  if (operation.own === undefined || row[operation.by![0]!] === rowRuleSubject(ctx.principal).subject) return {};
  return Object.fromEntries(operation.own.map(member => [member, null]));
}

/**
 * The views of rows, each member opened under a reveal permission recorded
 * in the database's access log (D156), in the operation's transaction, as
 * the system actor, so the caller's own audience never hides the record.
 * A reveal with no access log to record it in is refused: a value is never
 * opened unrecorded. A @computed member (#812) is its use's view of the
 * row, read through the behaviors' core as the caller.
 */
async function viewsOf(operation: TableOperation, repository: RepositoryShape, rows: readonly Row[], ctx: RequestContext, tx: TxShape): Promise<Values[]> {
  const views: Values[] = [];
  const records: Values[] = [];
  for (const row of rows) {
    const opened: OpenedReveal[] = [];
    views.push({ ...projectView(operation, row, ctx, opened), ...(await computedOf(operation, repository, row)), ...othersOf(operation, row, ctx) });
    for (const reveal of opened) {
      const principal = ctx.principal;
      records.push({
        at: new Date(),
        kind: 'reveal',
        principal: principal?.subject ?? null,
        principalKind: principal ? (principal.kind ?? 'user') : null,
        actingFor: principal?.actingFor?.subject ?? null,
        credential: principal?.credential?.id ?? null,
        operation: ctx.operation.name,
        targetType: reveal.targetType,
        targetId: reveal.targetId,
        field: reveal.field,
      });
    }
  }
  if (records.length > 0) {
    const system = tx.asSystem?.() ?? tx;
    const log = Object.values(system).find(repository => typeof repository === 'object' && repository?.def?.access === 'log') as RepositoryShape | undefined;
    if (!log) throw new Error(`table operation: ${operation.type} reveals ${String(records[0]!.field)}, and the database has no @accessLog table to record it in (D156)`);
    await log.createMany(records);
  }
  return views;
}

/** Re-reads a written row with `include` when the result view nests relations (D90, #679). */
async function hydrateWrittenRow(repository: RepositoryShape, operation: TableOperation, columns: readonly ColumnShape[], row: Row): Promise<Row> {
  const include = ormIncludeOf(operation.include);
  if (include === undefined) return row;
  const key = operation.key ?? columns.find(column => column.key)?.name;
  if (key === undefined) return row;
  return (await repository.findOne({ [key]: { eq: row[key] } }, { include })) ?? row;
}

/**
 * Reads an optional optimistic `_version` fence from `request.expectedVersion`
 * or the HTTP `If-Match` header (e.g. `If-Match: "3"`, `W/"3"`, `3`) (#679).
 * Wildcard `*` and absent headers return undefined; malformed values throw 400.
 */
function expectedVersionOf(ctx: RequestContext, request: TableRequest): number | undefined {
  if (request.expectedVersion !== undefined) {
    if (!Number.isSafeInteger(request.expectedVersion) || request.expectedVersion < 0) {
      throw badRequest('Invalid expectedVersion: must be a non-negative integer');
    }
    return request.expectedVersion;
  }
  const header = ctx.headers?.get('if-match')?.trim();
  if (header === undefined || header === '' || header === '*') return undefined;
  let token = header;
  if (token.startsWith('W/') || token.startsWith('w/')) token = token.slice(2).trim();
  if (token.startsWith('"') && token.endsWith('"') && token.length >= 2) token = token.slice(1, -1).trim();
  if (!/^\d+$/u.test(token)) {
    throw badRequest('Invalid If-Match header: expected an integer row version');
  }
  const parsed = Number(token);
  if (!Number.isSafeInteger(parsed)) {
    throw badRequest('Invalid If-Match header: expected an integer row version');
  }
  return parsed;
}

/**
 * The operation's parents and the values the row's members hold for them:
 * the path's, and for an operation over the @tenantMembers table the
 * request's tenant (#1123), which no request names. With no tenant, the
 * operation is refused, 403, as a tenant-scoped table's are.
 */
function parentValues(operation: TableOperation, request: TableRequest): [string, unknown][] {
  const out = (operation.parents ?? []).map((parent): [string, unknown] => [parent, request.path[parent]]);
  if (operation.tenant !== undefined) {
    const tenant = currentTenant();
    if (tenant === undefined) throw new NoTenantError(`${operation.type}: a membership is the request's tenant's, and the request resolved none`);
    out.push([operation.tenant, tenant.tenantId]);
  }
  return out;
}

/** The condition each of the operation's parents is: the row's member holds the path's, or the request's tenant; and each of its fixed members'. */
function parentsOf(operation: TableOperation, request: TableRequest): Values {
  return Object.fromEntries([...parentValues(operation, request), ...Object.entries(operation.fixed ?? {})].map(([member, value]): [string, unknown] => [member, { eq: value }]));
}

/**
 * The live row whose key is the path's, whose parents are the path's and
 * which the operation's row rule reaches for the caller (D108), or the
 * 404: a row that names another caller is not told apart from one that is
 * not there.
 */
function liveRow(repository: RepositoryShape, operation: TableOperation, ctx: RequestContext, request: TableRequest, withInclude = false): Promise<Row> {
  return keyedRow(repository, operation, ctx, request, withInclude, false);
}

/**
 * The soft-deleted row a restore's path names (#1360), held as liveRow
 * holds the live one, and the 404 for a key that holds a live row. It is
 * asked for by its deletedAt, not by deletedOnly, which leaves out the rows
 * a Tree's delete took along with another: a caller may restore one of
 * those by its key.
 */
function deletedRow(repository: RepositoryShape, operation: TableOperation, ctx: RequestContext, request: TableRequest): Promise<Row> {
  if (!repository.restore || !repository.def?.softDelete) {
    throw new Error(`table operation: ${operation.type}'s repository has no restore: its table keeps no deleted rows; rebuild the database's types`);
  }
  return keyedRow(repository, operation, ctx, request, false, true);
}

async function keyedRow(repository: RepositoryShape, operation: TableOperation, ctx: RequestContext, request: TableRequest, withInclude: boolean, deleted: boolean): Promise<Row> {
  const key = operation.key;
  if (key === undefined) throw new Error(`table operation: a ${operation.kind} of ${operation.type} names no key`);
  const reach = reachOf(operation, repository, ctx);
  if (reach === NO_ROW) throw notFound(`${operation.type} not found`);
  const include = withInclude ? ormIncludeOf(operation.include) : undefined;
  const where = {
    ...parentsOf(operation, request),
    [key]: { eq: request.path[key] },
    ...(deleted ? { deletedAt: { isNull: false } } : {}),
    ...(reach === undefined ? {} : { allOf: [reach] }),
  };
  const options = { ...(include !== undefined ? { include } : {}), ...(deleted ? { includeDeleted: true } : {}) };
  const row = Object.keys(options).length > 0 ? await repository.findOne(where, options) : await repository.findOne(where);
  if (row === null) throw notFound(`${operation.type} not found`);
  return row;
}

/** The body's members, as its input type's parser read them. */
function bodyOf(operation: TableOperation, request: TableRequest): Row {
  const input = request.input;
  if (input === null || typeof input !== 'object' || Array.isArray(input)) {
    throw new Error(`table operation: a ${operation.kind} of ${operation.type} takes its body's members, and the route decoded none`);
  }
  return input as Row;
}

/**
 * A read (D106): the view of the live row whose key is the path's, under
 * the path's parents; 404 not_found for a key that holds none, a
 * soft-deleted row's and a row's under another parent among them.
 */
export function tableRead(orm: object, operation: TableOperation, ctx: RequestContext, request: TableRequest): Promise<unknown> {
  return inTransaction(orm, operation, ctx, request, async (repository, tx) => (await viewsOf(operation, repository, [await liveRow(repository, operation, ctx, request, true)], ctx, tx))[0]);
}

/** The text a contains matches, as the repository's ilike reads it between its two %: with \, % and _ escaped by \, so each matches itself. */
function likeText(text: string): string {
  return text.replace(/[\\%_]/gu, '\\$&');
}

/**
 * A request's filter (FilterBy) as the repository's filter (orm.ts): each
 * field's member the row's member of the same name, eq, ne, in, notIn, gt,
 * gte, lt, lte and isNull as they are, and contains the repository's
 * ilike, the text it holds in any case, with what a pattern reads
 * otherwise escaped. A field paths names (#811) is left to pathFilters,
 * and the groups (#816), a list under or, to groupFilter.
 */
export function tableFilter(filter: RequestFilter | FieldFilters, paths: Readonly<Record<string, string>> = {}): Record<string, Record<string, unknown>> {
  const out: [string, Record<string, unknown>][] = [];
  for (const [field, member] of Object.entries(filter) as [string, FieldFilter | readonly FieldFilters[] | undefined][]) {
    if (member === undefined || Object.hasOwn(paths, field) || Array.isArray(member)) continue;
    const { contains, ...compared }: FieldFilter = member as FieldFilter;
    out.push([field, contains === undefined ? compared : { ...compared, ilike: likeText(contains) }]);
  }
  return Object.fromEntries(out);
}

/** Path target metadata for copyTableFilter: dotted relation path and whether its terminal column is NOT NULL. */
export interface FilterPathTarget {
  readonly path: string;
  readonly required?: boolean;
}

function copyPathFilters(
  filter: RequestFilter | FieldFilters,
  paths: Readonly<Record<string, string | FilterPathTarget>>
): Values[] {
  const out: Values[] = [];
  for (const [name, target] of Object.entries(paths)) {
    const member = filter[name];
    if (member === undefined) continue;
    const rawPath = typeof target === 'string' ? target : target.path;
    const required = typeof target === 'string' ? false : target.required === true;
    const parts = rawPath.split('.');
    const last = parts.pop();
    if (last === undefined || last === '' || parts.length === 0) continue;
    const through = (inner: Values): Values => {
      let nested = inner;
      for (const step of [...parts].reverse()) nested = { [step]: nested };
      return nested;
    };
    const held = through(required ? {} : { [last]: { isNull: false } });
    const { eq, ne, in: inValues, notIn, gt, gte, lt, lte, contains, isNull } = member;
    const some: Values = {};
    for (const [op, value] of Object.entries({ eq, gt, gte, lt, lte })) {
      if (value !== undefined && value !== null) some[op] = value;
    }
    if (inValues !== undefined && inValues.length > 0) some.in = inValues;
    if (contains !== undefined) some.ilike = likeText(contains);
    if (Object.keys(some).length > 0) out.push(through({ [last]: some }));
    if (ne !== undefined && ne !== null) out.push({ not: through({ [last]: { eq: ne } }) });
    if (notIn !== undefined && notIn.length > 0) out.push({ not: through({ [last]: { in: notIn } }) });
    if (isNull === false) out.push(held);
    if (isNull === true) out.push({ not: held });
  }
  return out;
}

/**
 * Copies a typed request filter (FilterBy, D106/D112) into a repository filter
 * (orm.ts) whole: plain fields (with contains escaped as ilike), relation paths
 * (#811), and OR groups (#816). Hand-written lists use this directly or via the
 * generated helpers in filters.ts so they cannot miss a new operator.
 */
export function copyTableFilter<TFilter extends object = Record<string, unknown>>(
  filter: object,
  paths: Readonly<Record<string, string | FilterPathTarget>> = {}
): TFilter {
  const req = filter as RequestFilter;
  const pathKeys: Record<string, string> = {};
  for (const [name, target] of Object.entries(paths)) {
    pathKeys[name] = typeof target === 'string' ? target : target.path;
  }
  const allOf: Values[] = copyPathFilters(req, paths);
  const groups = req.or;
  if (Array.isArray(groups) && groups.length > 0) {
    allOf.push({
      anyOf: groups.map((group: FieldFilters) => {
        const groupPaths = copyPathFilters(group, paths);
        return { ...tableFilter(group, pathKeys), ...(groupPaths.length > 0 ? { allOf: groupPaths } : {}) };
      }),
    });
  }
  const out: Values = {
    ...tableFilter(req, pathKeys),
    ...(allOf.length > 0 ? { allOf } : {}),
  };
  return out as TFilter;
}

/**
 * The repository's filters of a request's filter's paths (#811), each one
 * condition an allOf holds: the rows some related row matches, a row of
 * the ones the repository lets the caller see, as a filter through a
 * relation finds them. eq, in, gt, gte, lt, lte and contains hold on one
 * related row together. ne and notIn keep the rows no related row matches
 * eq and in on, through the repository's not, so a row with no related
 * row is among them. isNull false keeps the rows some related row holds a
 * value on, and true the others. A step or a field the repositories do not
 * know is the generator's error, thrown before anything is read.
 */
export function pathFilters(operation: TableOperation, repository: RepositoryShape, filter: RequestFilter | FieldFilters): Values[] {
  const out: Values[] = [];
  for (const [name, path] of Object.entries(operation.paths ?? {})) {
    const member = filter[name];
    if (member === undefined) continue;
    const { steps, column } = pathTo(operation, repository, name, path);
    const through = (last: Values): Values => {
      let nested = last;
      for (const step of [...steps].reverse()) nested = { [step]: nested };
      return nested;
    };
    const held = through(column.required === true ? {} : { [column.name]: { isNull: false } });
    const { eq, ne, in: inValues, notIn, gt, gte, lt, lte, contains, isNull } = member;
    const some: Values = {};
    for (const [op, value] of Object.entries({ eq, gt, gte, lt, lte })) {
      if (value !== undefined && value !== null) some[op] = value;
    }
    if (inValues !== undefined && inValues.length > 0) some.in = inValues;
    if (contains !== undefined) some.ilike = likeText(contains);
    if (Object.keys(some).length > 0) out.push(through({ [column.name]: some }));
    if (ne !== undefined && ne !== null) out.push({ not: through({ [column.name]: { eq: ne } }) });
    if (notIn !== undefined && notIn.length > 0) out.push({ not: through({ [column.name]: { in: notIn } }) });
    if (isNull === false) out.push(held);
    if (isNull === true) out.push({ not: held });
  }
  return out;
}

/**
 * The repository's filter of a request's groups (#816), one condition an
 * allOf holds: an anyOf of the groups, each the repository's filter of its
 * fields (tableFilter) and of its paths (pathFilters), so a row is kept
 * when every member of one group holds. Undefined for a request that sent
 * no group.
 */
export function groupFilter(operation: TableOperation, repository: RepositoryShape, filter: RequestFilter): Values | undefined {
  const groups = filter.or;
  if (!Array.isArray(groups) || groups.length === 0) return undefined;
  return {
    anyOf: groups.map((group: FieldFilters) => {
      const paths = pathFilters(operation, repository, group);
      return { ...tableFilter(group, operation.paths), ...(paths.length > 0 ? { allOf: paths } : {}) };
    }),
  };
}

/**
 * A filter's path (#811): the relations it steps through, each a to-one or
 * a one-to-many relation of the table the step before reached, and the
 * column at its end. A step or a column the repositories do not know, or
 * one its repository keeps no filter on, is the generator's error.
 */
function pathTo(operation: TableOperation, repository: RepositoryShape, name: string, path: string): { steps: string[]; column: ColumnShape } {
  const steps = path.split('.');
  const last = steps.pop()!;
  let at = repository;
  for (const step of steps) {
    const target = at.def?.relations?.find(rel => rel.field === step)?.target ?? at.def?.many?.find(rel => rel.name === step)?.target;
    const next = target === undefined ? undefined : at.peers?.[target];
    if (next === undefined) {
      throw new Error(`table operation: the filter ${name} of ${operation.type} names ${path}, whose step ${step} is no relation its repositories reach; rebuild the database's types`);
    }
    at = next;
  }
  const column = columnsOf(at).find(candidate => candidate.name === last);
  if (!column?.filter?.includes('eq')) {
    throw new Error(`table operation: the filter ${name} of ${operation.type} names ${path}, which its repository keeps no filter on; rebuild the database's types`);
  }
  return { steps, column };
}

/**
 * A list (D106): a page of the live rows' views through the repository's
 * findPage. The rows are the ones under the path's parents that the
 * request's filter keeps (tableFilter, pathFilters for a field of a related
 * row, #811, and groupFilter for its groups, #816) and, with a search
 * argument that
 * holds text, whose search fields hold each of its words (D62); the page
 * holds the request's limit of them in its sort's order, the repository's
 * own, by key, without one, after the request's cursor. A list of deleted
 * rows (#1360) holds the soft-deleted ones in the live ones' place, the last
 * deleted first. A cursor is the
 * repository's page key, as encodeCursor writes it; one that names no row
 * of the order is the refused-cursor 400. The router binds a sorted page's
 * next to its sort as it binds an implementation's (bindPage).
 */
export function tableList(
  orm: object,
  operation: TableOperation,
  ctx: RequestContext,
  request: TableRequest,
  page: PageRequest,
  filter: RequestFilter = {}
): Promise<Page<unknown>> {
  return inTransaction(orm, operation, ctx, request, async (repository, tx) => {
    const search = operation.search === undefined ? undefined : request.query[operation.search];
    const parents = parentsOf(operation, request);
    const reach = reachOf(operation, repository, ctx);
    // A caller the row rule names in no row lists none.
    if (reach === NO_ROW) return { items: [], next: null };
    // The parents and the row rule hold beside the filter, whatever it says
    // of them, and so does each of its paths (#811) and its groups (#816).
    const groups = groupFilter(operation, repository, filter);
    const held = [
      ...pathFilters(operation, repository, filter),
      ...(groups === undefined ? [] : [groups]),
      ...(Object.keys(parents).length > 0 ? [parents] : []),
      ...(reach === undefined ? [] : [reach]),
    ];
    const rows: Values = {
      ...tableFilter(filter, operation.paths),
      ...(typeof search === 'string' && search !== '' ? { searchText: search } : {}),
      ...(held.length > 0 ? { allOf: held } : {}),
    };
    let after: unknown;
    if (page.cursor !== undefined) {
      after = decodeCursor<unknown>(page.cursor);
      if (after === null || typeof after !== 'object' || Array.isArray(after)) throw refusedCursor();
    }
    let sortOption: { readonly field: string; readonly desc: boolean } | readonly { readonly field: string; readonly desc: boolean }[] | undefined;
    if (page.sort) {
      const terms = sortTerms(page.sort);
      sortOption = terms.length === 1 ? { field: terms[0]!.field, desc: terms[0]!.desc } : terms.map(t => ({ field: t.field, desc: t.desc }));
    }
    const include = ormIncludeOf(operation.include);
    const found = await repository.findPage(rows, {
      limit: page.limit,
      ...(sortOption !== undefined ? { sort: sortOption } : {}),
      ...(after !== undefined ? { after } : {}),
      ...(include !== undefined ? { include } : {}),
      ...(operation.deleted ? { deletedOnly: true } : {}),
    });
    return {
      items: await viewsOf(operation, repository, found.rows, ctx, tx),
      next: found.next === null || found.next === undefined ? null : encodeCursor(found.next),
    };
  });
}

/**
 * Removes null and undefined properties from objects inside create behavior
 * parameters (#729), matching behaviorParams: API wire types accept null for
 * optional members as absence, while a behavior's createParamsSchema types
 * optional parameters without null.
 */
function stripNullBehaviorMembers(value: unknown): unknown {
  if (Array.isArray(value)) return value.map(stripNullBehaviorMembers);
  if (value === null || typeof value !== 'object') return value;
  const out: Values = {};
  for (const [key, member] of Object.entries(value as Row)) {
    if (member === null || member === undefined) continue;
    out[key] = stripNullBehaviorMembers(member);
  }
  return out;
}

/**
 * When SQLite refuses a foreign key without naming the column, probes each
 * relation column written by a create or update against the target table (as
 * system, including soft-deleted rows) so a missing parent answers 404 and a
 * missing body reference answers 400 at that member, matching Postgres and the
 * Rust runtime.
 */
async function probeForeignKeys(operation: TableOperation, columns: readonly ColumnShape[], tx: TxShape, written: Values, error: unknown): Promise<never> {
  const failed = databaseError(error);
  if (failed?.code === FOREIGN_KEY_VIOLATION && failed.detail === undefined) {
    const system = tx.asSystem?.() ?? tx;
    const body = operation.body ?? [];
    for (const member of [...(operation.parents ?? []), ...body]) {
      const value = written[member];
      if (value === undefined || value === null) continue;
      const column = columns.find(candidate => candidate.name === member);
      if (!column?.relation) continue;
      const target = Object.values(system).find(candidate => typeof candidate === 'object' && candidate?.def?.name === column.relation) as RepositoryShape | undefined;
      const targetKey = target?.def?.columns?.find(candidate => candidate.key)?.name;
      if (!target || !targetKey) continue;
      const found = await target.findOne({ [targetKey]: { eq: value } }, { includeDeleted: true });
      if (found === null) {
        if (operation.parents?.includes(member)) throw notFound(`${column.relation} not found`, { cause: error });
        if (body.includes(member)) throw memberRefusal(member, 'reference', `names no ${column.relation}`, error);
      }
    }
  }
  throw error;
}

/**
 * A create (D106): a row of the body's members, one that is absent or
 * null left unset, so its column takes its default, and of each parent the
 * path names; the view of the row as the write left it.
 */
export function tableCreate(orm: object, operation: TableOperation, ctx: RequestContext, request: TableRequest): Promise<unknown> {
  return inTransaction(orm, operation, ctx, request, async (repository, tx) => {
    const body = bodyOf(operation, request);
    const starts = operation.starts ?? [];
    const input: Values = {};
    for (const member of operation.body ?? []) {
      // The state a row starts in is its Workflow's to set, below.
      if (starts.includes(member)) continue;
      const value = Object.hasOwn(body, member) ? body[member] : undefined;
      if (value !== undefined && value !== null) input[member] = value;
    }
    for (const [parent, value] of parentValues(operation, request)) input[parent] = value;
    // The row rule's members name the caller in the new row (D108):
    // createdBy as the repository stamps it, each other one set here. A
    // path names rows of other tables, which a create does not set (D156).
    const columns = columnsOf(repository);
    for (const member of operation.by ?? []) {
      if (member.includes('.') || member.startsWith(SEAT_PREFIX)) continue;
      const column = columns.find(candidate => candidate.name === member);
      if (column?.audit !== undefined) continue;
      const { subject, agentWithoutUser } = rowRuleSubject(ctx.principal);
      if (agentWithoutUser) {
        throw forbidden(`${operation.type}: its ${member} requires a user actingFor principal, not an agent run`);
      }
      if (subject === undefined || subject === '') throw unauthorized();
      if (column?.uuid === true && uuidValue(subject) === undefined) {
        throw forbidden(`${operation.type}: its ${member} names who it is for by id, and the caller has none`);
      }
      // A list of ids the rule names holds the caller alone (#735).
      input[member] = column?.list === true ? [subject] : subject;
    }
    let behaviors: Values | undefined;
    if (operation.behaviors && Object.hasOwn(body, 'behaviors')) {
      const raw = body.behaviors;
      if (raw !== undefined && raw !== null && typeof raw === 'object' && !Array.isArray(raw)) {
        const entries: Values = {};
        for (const [member, value] of Object.entries(raw as Row)) {
          if (value !== undefined && value !== null) entries[member] = stripNullBehaviorMembers(value);
        }
        if (Object.keys(entries).length > 0) behaviors = entries;
      }
    }
    let created: Row;
    try {
      created = behaviors ? await repository.createOne(input, { behaviors }) : await repository.createOne(input);
    } catch (error) {
      await probeForeignKeys(operation, columns, tx, input, error);
      throw error;
    }
    // The state the body names for the row to start in (D109): the row is
    // created in its Workflow's initial state, and moved by the Workflow's
    // own transition, in this transaction and as the route's caller, so
    // the transition's permission, its by and every behavior that hears
    // the move hold as they do for a caller who makes it. A refusal of
    // the move rolls the create back.
    let moved = false;
    for (const member of starts) {
      const to = Object.hasOwn(body, member) ? body[member] : undefined;
      if (to === undefined || to === null || to === created[member]) continue;
      const key = columns.find(column => column.key)?.name;
      const use = (repository as unknown as Readonly<Record<string, UseShape | undefined>>)[member];
      if (key === undefined || typeof use?.transition !== 'function') {
        throw new Error(`table operation: a create of ${operation.type} starts its row in ${member}, and its repository has no ${member}.transition; rebuild the database's types`);
      }
      await use.transition(created[key], { to });
      moved = true;
    }
    if (!moved) {
      const hydrated = await hydrateWrittenRow(repository, operation, columns, created);
      return (await viewsOf(operation, repository, [hydrated], ctx, tx))[0];
    }
    const key = columns.find(column => column.key)!.name;
    const include = ormIncludeOf(operation.include);
    const row = include !== undefined ? await repository.findOne({ [key]: { eq: created[key] } }, { include }) : await repository.findOne({ [key]: { eq: created[key] } });
    return (await viewsOf(operation, repository, [row ?? created], ctx, tx))[0];
  });
}

/**
 * The members a body sets on a row that is there, an update's or a
 * restore's (#1360): one the request left out is absent, and one that is
 * null for a column that may not be is the 400 at that member, validator
 * required.
 */
function patchOf(operation: TableOperation, columns: readonly ColumnShape[], request: TableRequest): Values {
  const body = bodyOf(operation, request);
  const patch: Values = {};
  for (const member of operation.body ?? []) {
    if (!Object.hasOwn(body, member) || body[member] === undefined) continue;
    if (body[member] === null && columns.find(column => column.name === member)?.required) {
      throw memberRefusal(member, 'required', 'required field', undefined);
    }
    patch[member] = body[member];
  }
  return patch;
}

/** Refuses a patch that moves a @stateMachine field of row where its machine does not (D118), 409 naming both states. */
function refuseMoves(operation: TableOperation, row: Row, patch: Values): void {
  for (const [member, canTransition] of Object.entries(operation.transitions ?? {})) {
    if (!Object.hasOwn(patch, member)) continue;
    const from = row[member] ?? null;
    const to = patch[member] ?? null;
    if (!(canTransition as (from: unknown, to: unknown) => boolean)(from, to)) {
      throw conflict(`${operation.type}.${member} cannot move from ${String(from)} to ${String(to)}`);
    }
  }
}

/**
 * An update (D106): of the live row under the path's key and parents, 404
 * without one, the members the body sets. A member the request left out
 * leaves its column as it is; one that is null sets a column that may be
 * null to NULL, and is the 400 at that member, validator required, for a
 * column that may not; a body that sets no member writes nothing (D105).
 * It answers the view of the row as the write left it.
 */
export function tableUpdate(orm: object, operation: TableOperation, ctx: RequestContext, request: TableRequest): Promise<unknown> {
  return inTransaction(orm, operation, ctx, request, async (repository, tx) => {
    const requestedVersion = expectedVersionOf(ctx, request);
    const row = await liveRow(repository, operation, ctx, request, true);
    const columns = columnsOf(repository);
    const hasVersion = columns.some(column => column.name === '_version') && typeof row._version === 'number';
    if (requestedVersion !== undefined) {
      if (!hasVersion) {
        throw badRequest(`${operation.type} does not support version-fenced updates`);
      }
      if (row._version !== requestedVersion) {
        throw conflict(`${operation.type} is at version ${String(row._version)}, not ${requestedVersion}`);
      }
    }
    const update = patchOf(operation, columns, request);
    if (Object.keys(update).length === 0) return (await viewsOf(operation, repository, [row], ctx, tx))[0];
    refuseMoves(operation, row, update);
    const expectedVersion = requestedVersion ?? (hasVersion ? (row._version as number) : undefined);
    let updated: Row;
    try {
      updated =
        expectedVersion !== undefined && typeof repository.updateOneIfVersion === 'function'
          ? await repository.updateOneIfVersion(row[operation.key!], expectedVersion, update)
          : await repository.updateOne(row[operation.key!], update);
    } catch (error) {
      await probeForeignKeys(operation, columns, tx, update, error);
      throw error;
    }
    const hydrated = await hydrateWrittenRow(repository, operation, columns, updated);
    return (await viewsOf(operation, repository, [hydrated], ctx, tx))[0];
  });
}

/**
 * An upsert by PUT (D106, #679): inserts the row under the path's key and
 * parents when no row holds the key, or replaces the body's members on the
 * existing live row via repository.upsertOne. Enforces parent scope, row rules,
 * required-field null checks, and @stateMachine guards before writing.
 */
export function tableUpsert(orm: object, operation: TableOperation, ctx: RequestContext, request: TableRequest): Promise<unknown> {
  return inTransaction(orm, operation, ctx, request, async (repository, tx) => {
    const key = operation.key;
    if (key === undefined) throw new Error(`table operation: an upsert of ${operation.type} names no key`);
    if (typeof repository.upsertOne !== 'function') {
      throw new Error(`table operation: ${operation.type}'s repository has no upsertOne`);
    }
    const body = bodyOf(operation, request);
    const columns = columnsOf(repository);
    const input: Values = { [key]: request.path[key] };
    const update: Values = {};
    for (const member of operation.body ?? []) {
      const colRequired = columns.find(column => column.name === member)?.required === true;
      if (!Object.hasOwn(body, member) || body[member] === undefined) {
        if (!colRequired) update[member] = null;
        continue;
      }
      const value = body[member];
      if (value === null) {
        if (colRequired) {
          throw memberRefusal(member, 'required', 'required field', undefined);
        }
        update[member] = null;
        continue;
      }
      input[member] = value;
      update[member] = value;
    }
    for (const [parent, value] of parentValues(operation, request)) {
      input[parent] = value;
    }
    for (const member of operation.by ?? []) {
      if (member.includes('.') || member.startsWith(SEAT_PREFIX)) continue;
      const column = columns.find(candidate => candidate.name === member);
      if (column?.audit !== undefined) continue;
      const { subject, agentWithoutUser } = rowRuleSubject(ctx.principal);
      if (agentWithoutUser) {
        throw forbidden(`${operation.type}: its ${member} requires a user actingFor principal, not an agent run`);
      }
      if (subject === undefined || subject === '') throw unauthorized();
      if (column?.uuid === true && uuidValue(subject) === undefined) {
        throw forbidden(`${operation.type}: its ${member} names who it is for by id, and the caller has none`);
      }
      input[member] = column?.list === true ? [subject] : subject;
    }
    const parents = parentsOf(operation, request);
    const reach = reachOf(operation, repository, ctx);
    if (Object.keys(parents).length > 0 || reach !== undefined || operation.transitions) {
      const existing = await repository.findOne({ [key]: { eq: request.path[key] } });
      if (existing !== null) {
        if (reach === NO_ROW) throw notFound(`${operation.type} not found`);
        const reachable = await repository.findOne({
          ...parents,
          [key]: { eq: request.path[key] },
          ...(reach === undefined ? {} : { allOf: [reach] }),
        });
        if (reachable === null) throw notFound(`${operation.type} not found`);
        if (operation.transitions) {
          for (const [member, canTransition] of Object.entries(operation.transitions)) {
            if (!Object.hasOwn(update, member)) continue;
            const from = reachable[member] ?? null;
            const to = update[member] ?? null;
            if (!(canTransition as (from: unknown, to: unknown) => boolean)(from, to)) {
              throw conflict(`${operation.type}.${member} cannot move from ${String(from)} to ${String(to)}`);
            }
          }
        }
      }
    }
    let upserted: Row;
    try {
      upserted = await repository.upsertOne(input, [key], update);
    } catch (error) {
      await probeForeignKeys(operation, columns, tx, input, error);
      throw error;
    }
    const hydrated = await hydrateWrittenRow(repository, operation, columns, upserted);
    return (await viewsOf(operation, repository, [hydrated], ctx, tx))[0];
  });
}

/**
 * A merge (D147): the live row under the path's key folded into the live
 * row of {into}, 404 for either that holds none, through the repository's
 * mergeInto, which repoints every relation that references the one, an
 * Aliased field's aliases and names among them, and deletes it, in the
 * route's transaction; a merge of a row into itself, or into a row that
 * references it through a relation of the table to itself, is 409, and one
 * that would repoint or delete a row of another table the caller may not
 * write is 403 (D156). It answers the view of the row that stays as the
 * merge left it.
 */
export function tableMerge(orm: object, operation: TableOperation, ctx: RequestContext, request: TableRequest): Promise<unknown> {
  return inTransaction(orm, operation, ctx, request, async (repository, tx) => {
    const key = operation.key!;
    if (!repository.mergeInto) throw new Error(`table operation: ${operation.type}'s repository has no mergeInto: the table does not implement Mergeable`);
    const from = await liveRow(repository, operation, ctx, request);
    const into = await liveRow(repository, operation, ctx, { ...request, path: { ...request.path, [key]: request.path.into } });
    await repository.mergeInto({ from: from[key], into: into[key] });
    const include = ormIncludeOf(operation.include);
    const stays = include !== undefined ? await repository.findOne({ [key]: { eq: into[key] } }, { include }) : await repository.findOne({ [key]: { eq: into[key] } });
    if (stays === null) throw notFound(`${operation.type} not found`);
    return (await viewsOf(operation, repository, [stays], ctx, tx))[0];
  });
}

/**
 * A delete (D106): of the live row under the path's key and parents, 404
 * without one, through the repository's deleteOne, which stamps a
 * soft-deletable table's row deleted and removes any other's. It answers
 * the view of the row as it was before.
 */
export function tableDelete(orm: object, operation: TableOperation, ctx: RequestContext, request: TableRequest): Promise<unknown> {
  return inTransaction(orm, operation, ctx, request, async (repository, tx) => {
    const requestedVersion = expectedVersionOf(ctx, request);
    const row = await liveRow(repository, operation, ctx, request, true);
    const columns = columnsOf(repository);
    const hasVersion = columns.some(column => column.name === '_version') && typeof row._version === 'number';
    if (requestedVersion !== undefined) {
      if (!hasVersion) {
        throw badRequest(`${operation.type} does not support version-fenced deletes`);
      }
      if (row._version !== requestedVersion) {
        throw conflict(`${operation.type} is at version ${String(row._version)}, not ${requestedVersion}`);
      }
    }
    // The view is the row's as it was: a @computed member is read before
    // the delete, while the row is there to read (#812).
    const [view] = await viewsOf(operation, repository, [row], ctx, tx);
    const expectedVersion = requestedVersion ?? (hasVersion ? (row._version as number) : undefined);
    if (expectedVersion !== undefined && typeof repository.deleteOneIfVersion === 'function') {
      await repository.deleteOneIfVersion(row[operation.key!], expectedVersion);
    } else {
      await repository.deleteOne(row[operation.key!]);
    }
    return view;
  });
}

/**
 * What a restore runs on (#1360): the deleted row of the path's key, the
 * patch its body sets, if it takes one, held to the row's columns and state
 * machines, and the version the write is fenced on, If-Match's or the one
 * the row was read at.
 */
async function restoring(repository: RepositoryShape, operation: TableOperation, ctx: RequestContext, request: TableRequest): Promise<{ row: Row; patch: Values; expectedVersion: number | undefined }> {
  const requestedVersion = expectedVersionOf(ctx, request);
  const row = await deletedRow(repository, operation, ctx, request);
  const columns = columnsOf(repository);
  const hasVersion = columns.some(column => column.name === '_version') && typeof row._version === 'number';
  if (requestedVersion !== undefined) {
    if (!hasVersion) throw badRequest(`${operation.type} does not support version-fenced restores`);
    if (row._version !== requestedVersion) throw conflict(`${operation.type} is at version ${String(row._version)}, not ${requestedVersion}`);
  }
  const patch = operation.body === undefined ? {} : patchOf(operation, columns, request);
  refuseMoves(operation, row, patch);
  return { row, patch, expectedVersion: requestedVersion ?? (hasVersion ? (row._version as number) : undefined) };
}

/**
 * A restore (#1360): the soft-deleted row under the path's key and parents
 * is live again, with the members its body sets when it takes one, through
 * the repository's restore, which holds the caller to what a delete does
 * and the patch to what an update does. 404 for a key that holds no
 * deleted row, a live row's among them, and for one the row rule or the
 * caller's audience hides. It answers the view of the row as it is live.
 */
export function tableRestore(orm: object, operation: TableOperation, ctx: RequestContext, request: TableRequest): Promise<unknown> {
  return inTransaction(orm, operation, ctx, request, async (repository, tx) => {
    const { row, patch, expectedVersion } = await restoring(repository, operation, ctx, request);
    const columns = columnsOf(repository);
    let restored: Row;
    try {
      restored = await repository.restore!(row[operation.key!], patch, expectedVersion !== undefined ? { expectedVersion } : {});
    } catch (error) {
      await probeForeignKeys(operation, columns, tx, patch, error);
      throw error;
    }
    const hydrated = await hydrateWrittenRow(repository, operation, columns, restored);
    return (await viewsOf(operation, repository, [hydrated], ctx, tx))[0];
  });
}

/**
 * Dry-run pre-check for tableRestore (D98, #1360): the deleted row exists,
 * is reachable by the caller and matches the optional `_version` fence, and
 * the patch sets what it may, without writing.
 */
export async function tableRestoreCheck(orm: object, operation: TableOperation, ctx: RequestContext, request: TableRequest): Promise<void> {
  await inTransaction(orm, operation, ctx, request, async repository => {
    await restoring(repository, operation, ctx, request);
  });
}

/**
 * Dry-run pre-check for tableUpdate (D98, #675, #679): reads the target row as
 * the caller (enforcing existence, parent scope, @audience, and row rules),
 * verifies optional `_version` fencing, checks required-field null writes, and
 * validates state-machine transitions without writing to the database.
 */
export async function tableUpdateCheck(orm: object, operation: TableOperation, ctx: RequestContext, request: TableRequest): Promise<void> {
  await inTransaction(orm, operation, ctx, request, async repository => {
    const requestedVersion = expectedVersionOf(ctx, request);
    const row = await liveRow(repository, operation, ctx, request);
    const columns = columnsOf(repository);
    if (requestedVersion !== undefined) {
      const hasVersion = columns.some(column => column.name === '_version') && typeof row._version === 'number';
      if (!hasVersion) {
        throw badRequest(`${operation.type} does not support version-fenced updates`);
      }
      if (row._version !== requestedVersion) {
        throw conflict(`${operation.type} is at version ${String(row._version)}, not ${requestedVersion}`);
      }
    }
    const update = patchOf(operation, columns, request);
    refuseMoves(operation, row, update);
  });
}

/**
 * Dry-run pre-check for tableUpsert (D98, #679): validates required-field null
 * writes, row-rule caller identity, and (when a row already exists at `{key}`)
 * parent/row-rule reachability and state-machine transitions without writing.
 */
export async function tableUpsertCheck(orm: object, operation: TableOperation, ctx: RequestContext, request: TableRequest): Promise<void> {
  await inTransaction(orm, operation, ctx, request, async repository => {
    const key = operation.key;
    if (key === undefined) throw new Error(`table operation: an upsert of ${operation.type} names no key`);
    const body = bodyOf(operation, request);
    const columns = columnsOf(repository);
    const update: Values = {};
    for (const member of operation.body ?? []) {
      const colRequired = columns.find(column => column.name === member)?.required === true;
      if (!Object.hasOwn(body, member) || body[member] === undefined) {
        if (!colRequired) update[member] = null;
        continue;
      }
      if (body[member] === null && colRequired) {
        throw memberRefusal(member, 'required', 'required field', undefined);
      }
      update[member] = body[member];
    }
    for (const member of operation.by ?? []) {
      if (member.includes('.') || member.startsWith(SEAT_PREFIX)) continue;
      const column = columns.find(candidate => candidate.name === member);
      if (column?.audit !== undefined) continue;
      const { subject, agentWithoutUser } = rowRuleSubject(ctx.principal);
      if (agentWithoutUser) {
        throw forbidden(`${operation.type}: its ${member} requires a user actingFor principal, not an agent run`);
      }
      if (subject === undefined || subject === '') throw unauthorized();
      if (column?.uuid === true && uuidValue(subject) === undefined) {
        throw forbidden(`${operation.type}: its ${member} names who it is for by id, and the caller has none`);
      }
    }
    const parents = parentsOf(operation, request);
    const reach = reachOf(operation, repository, ctx);
    if (Object.keys(parents).length > 0 || reach !== undefined || operation.transitions) {
      const existing = await repository.findOne({ [key]: { eq: request.path[key] } });
      if (existing !== null) {
        if (reach === NO_ROW) throw notFound(`${operation.type} not found`);
        const reachable = await repository.findOne({
          ...parents,
          [key]: { eq: request.path[key] },
          ...(reach === undefined ? {} : { allOf: [reach] }),
        });
        if (reachable === null) throw notFound(`${operation.type} not found`);
        if (operation.transitions) {
          for (const [member, canTransition] of Object.entries(operation.transitions)) {
            if (!Object.hasOwn(update, member)) continue;
            const from = reachable[member] ?? null;
            const to = update[member] ?? null;
            if (!(canTransition as (from: unknown, to: unknown) => boolean)(from, to)) {
              throw conflict(`${operation.type}.${member} cannot move from ${String(from)} to ${String(to)}`);
            }
          }
        }
      }
    }
  });
}

/**
 * Dry-run pre-check for tableDelete (D98, #675, #679): verifies the target row
 * exists, is reachable by the caller, and matches optional `_version` fencing
 * without deleting it.
 */
export async function tableDeleteCheck(orm: object, operation: TableOperation, ctx: RequestContext, request: TableRequest): Promise<void> {
  await inTransaction(orm, operation, ctx, request, async repository => {
    const requestedVersion = expectedVersionOf(ctx, request);
    const row = await liveRow(repository, operation, ctx, request);
    if (requestedVersion !== undefined) {
      const hasVersion = columnsOf(repository).some(column => column.name === '_version') && typeof row._version === 'number';
      if (!hasVersion) {
        throw badRequest(`${operation.type} does not support version-fenced deletes`);
      }
      if (row._version !== requestedVersion) {
        throw conflict(`${operation.type} is at version ${String(row._version)}, not ${requestedVersion}`);
      }
    }
  });
}

/**
 * Dry-run pre-check for tableMerge (D98, #675): verifies both source and
 * destination rows exist, are reachable by the caller, and are distinct
 * without mutating them.
 */
export async function tableMergeCheck(orm: object, operation: TableOperation, ctx: RequestContext, request: TableRequest): Promise<void> {
  await inTransaction(orm, operation, ctx, request, async repository => {
    const key = operation.key!;
    if (!repository.mergeInto) throw new Error(`table operation: ${operation.type}'s repository has no mergeInto: the table does not implement Mergeable`);
    const from = await liveRow(repository, operation, ctx, request);
    const into = await liveRow(repository, operation, ctx, { ...request, path: { ...request.path, [key]: request.path.into } });
    if (from[key] === into[key]) {
      throw conflict(`${operation.type} cannot be merged into itself`);
    }
  });
}

/**
 * Resolves the target ID-list member column and target UUID for an add or
 * remove table operation (#814): either the authenticated caller's subject
 * (`of === 'caller'`, 401 without a caller, 403 when non-UUID or an agent
 * without a user actingFor) or the `{member}` path parameter.
 */
function resolveMemberTarget(operation: TableOperation, ctx: RequestContext, request: TableRequest): { readonly member: string; readonly id: string } {
  const member = operation.member;
  if (member === undefined || member === '') {
    throw new Error(`table operation: a ${operation.kind} of ${operation.type} names no member`);
  }
  if (operation.of === 'caller') {
    const { subject, agentWithoutUser } = rowRuleSubject(ctx.principal);
    if (agentWithoutUser) {
      throw forbidden(`${operation.type}: its ${member} requires a user actingFor principal, not an agent run`);
    }
    if (subject === undefined || subject === '') throw unauthorized();
    if (uuidValue(subject) === undefined) {
      throw forbidden(`${operation.type}: its ${member} names who it is for by id, and the caller has none`);
    }
    return { member, id: subject };
  }
  const raw = request.path.member;
  if (typeof raw !== 'string' || raw === '') {
    throw new Error(`table operation: a ${operation.kind} of ${operation.type} names no path parameter member`);
  }
  return { member, id: raw };
}

/** Effective maximum list length for an add operation (#814). */
function effectiveAddMax(operation: TableOperation): number {
  return operation.max !== undefined && operation.max > 0 ? operation.max : DEFAULT_TABLE_OPERATION_MAX;
}

/**
 * An add (#814): appends the caller (`of: 'caller'`) or `{member}` to the live
 * row's ID-list column `member` bounded by `max` (default 500), idempotently
 * without bumping `_version` or `updatedAt` when already present. Answers the
 * row's view, 404 when unreachable, or 422 when adding would exceed `max`.
 */
export function tableAdd(orm: object, operation: TableOperation, ctx: RequestContext, request: TableRequest): Promise<unknown> {
  return inTransaction(orm, operation, ctx, request, async (repository, tx) => {
    const { member, id } = resolveMemberTarget(operation, ctx, request);
    const row = await liveRow(repository, operation, ctx, request);
    const updated = await repository.updateOne(row[operation.key!], {
      [member]: { add: [id], max: effectiveAddMax(operation) },
    });
    const hydrated = await hydrateWrittenRow(repository, operation, columnsOf(repository), updated);
    return (await viewsOf(operation, repository, [hydrated], ctx, tx))[0];
  });
}

/**
 * A remove (#814): removes the caller (`of: 'caller'`) or `{member}` from the
 * live row's ID-list column `member`, idempotently without bumping `_version`
 * or `updatedAt` when absent. Answers the row's view, or 404 when unreachable.
 */
export function tableRemove(orm: object, operation: TableOperation, ctx: RequestContext, request: TableRequest): Promise<unknown> {
  return inTransaction(orm, operation, ctx, request, async (repository, tx) => {
    const { member, id } = resolveMemberTarget(operation, ctx, request);
    const row = await liveRow(repository, operation, ctx, request);
    const updated = await repository.updateOne(row[operation.key!], {
      [member]: { remove: [id] },
    });
    const hydrated = await hydrateWrittenRow(repository, operation, columnsOf(repository), updated);
    return (await viewsOf(operation, repository, [hydrated], ctx, tx))[0];
  });
}

/**
 * Dry-run pre-check for tableAdd (D98, #814): verifies the target row exists
 * and is reachable by the caller, resolves the target ID, and checks that
 * adding it would not exceed `max` (returning 422 if full and not already
 * present) without writing to the database.
 */
export async function tableAddCheck(orm: object, operation: TableOperation, ctx: RequestContext, request: TableRequest): Promise<void> {
  await inTransaction(orm, operation, ctx, request, async repository => {
    const { member, id } = resolveMemberTarget(operation, ctx, request);
    const row = await liveRow(repository, operation, ctx, request);
    const max = effectiveAddMax(operation);
    const rawCurrent = row[member];
    const current = Array.isArray(rawCurrent) ? (rawCurrent as readonly unknown[]) : [];
    const targetKey = uuidValue(id) !== undefined ? uuidToDb(id) : id;
    const present = current.some(entry => {
      if (typeof entry !== 'string') return false;
      const entryKey = uuidValue(entry) !== undefined ? uuidToDb(entry) : entry;
      return entryKey === targetKey;
    });
    if (!present && current.length >= max) {
      throw unprocessableEntity(`${member} holds at most ${max} entries`);
    }
  });
}

/**
 * Dry-run pre-check for tableRemove (D98, #814): verifies the target row exists
 * and is reachable by the caller, and resolves the target ID without writing to
 * the database.
 */
export async function tableRemoveCheck(orm: object, operation: TableOperation, ctx: RequestContext, request: TableRequest): Promise<void> {
  await inTransaction(orm, operation, ctx, request, async repository => {
    resolveMemberTarget(operation, ctx, request);
    await liveRow(repository, operation, ctx, request);
  });
}
