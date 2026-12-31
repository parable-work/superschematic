import { canonicalJson } from './canonicaljson.js';
import type { SqlDatabase, SqlValue } from './d1.js';
import type { OrmOptions, OrmQueryable } from './orm.js';
import { localDateTimeOfDate, wallDateTimeText } from './pgtext.js';
import { HttpProblem } from './problem.js';
import type { QueuedBehaviorMessage } from './behavior-wake.js';
import { queueWakeKey, wakeAfterEnqueue } from './queue-wake.js';
import { settleFormulas, staleFormulaRows, type FormulaSettling } from './rules-formulas.js';
import { readPermissions } from './rules-permissions.js';
import { quoteIdentifier as quote } from './sql-text.js';
import { uuidFromDb, uuidToDb, uuidV7, uuidValue } from './uuid.js';

/*
The adapter of the behaviors' pure core (D103): the one host every
TypeScript database runs it through, generic and small, which holds no
behavior's name. A behavior adds no code here or to any generator: the
adapter reads the layout document the generator embeds in a database's
orm.ts (RulesLayout, written by internal/generator/behaviorlayout) to map
the core's logical names onto tables and columns.

The core comes injected (RulesCore), so this package never depends on
@superschematic/rules: the generated orm.ts imports that package and passes
its core in (withRulesCore). The Core* types here are copies of its
contract.ts, kept in step with it and with superschematic-rules, and the
compile of a generated orm.ts in tsgen's tests, which passes the package's
initSync to withRulesCore, is what holds the two contracts together.

execute runs one command inside the caller's transaction, as the core's
README (runtime/engine/rust/rules/README.md, "The host loop" and "The
adapter") says a host does: it runs the core with the answers it has; for a
step's reads it reads each row by its key through the store (readRow), a
soft-deletable table's live rows alone, and answers; for a step's locks it
takes each lock and records it; and for a done step it throws a refusal
(RulesRefusal) or applies the change set whole, every row write fenced on
the version the change set expects it at. On Postgres a lock is
pg_advisory_xact_lock on a hash of the key, which the transaction holds
until it ends. SQLite and D1 take none, and their reads run before the one
batch that writes, so there the change set's batch first checks that each
read made under a lock still answers as it did (RulesStore.locks,
'fenced'): of two commands that take one key, the second then runs again
over the first's writes. When a fenced write finds its row moved, or a
check its read changed, it applies nothing, forgets its answers and runs
the command again from fresh state with the same request id, up to
MAX_ATTEMPTS runs, and then refuses it as busy. A kind of read, write or
change it does not know (the core's enums are open) refuses the command as
internal. An operation the core answers as no change (a Workflow repeat,
D104, which its use settles before any guard) is a change set that writes
nothing and carries its result: its unit is empty, so no version moves, no
stamp is written and no change trigger fires.

A row read holds a table's audit fields (the layout's audit, createdBy,
D104) among its own fields, which a Workflow transition's by may name; no
change set writes one.

A row read as the caller (the request's asCaller: a row the command's
caller names, a Comments ref block's) is answered when the host's caller
may read the row (RulesHost.readFilter), or with write may write it
(RulesHost.writeFilter, #1360), and as a key no row holds when it may not.

A row read of a version graph's member (the layout's members, #1037) is
answered by entity key (readMember): a row with no fields when a ref that
is not discarded holds a row of the entity that is no tombstone, under a
live root which the host's caller reads (RulesHost.reaches), and none
otherwise. So a Comments ref block names a member by the key every ref's
row of it shares, and one that names nothing live, or a member of a root
the caller may not read, is refused as a row that is not there.

A soft-deletable table's deleted rows are the core's to read and write
too (#1360). A row read, and a walk below a row, asks for the soft-deleted
ones in place of the live with deleted; a walk above or below a row by an
own field that holds the key of a row of the same type (readWalk) is one
recursive statement, whose rows the caller's filter leaves out hide none
beyond them. A delete, a restore (runRestore) and a purge write every row
the change set names, those a use takes along with the command's own among
them: each delete of the command's type takes the caller's soft-delete
stamp, a restore clears it, and a purge deletes a soft-deleted row for
good. A deadline that purges stays armed on the row a soft delete keeps,
and a worker runs it on that row, so nothing here asks for a live row
first; on a row that is live again, or gone, the core answers no change
and the message is spent.

A command may carry the caller's preconditions (D16, D104), each use's
entry by its use id ({ Lease: { token: 3 } }), which the core checks
before it reads the row and hands that use's guard; the adapter passes
them on as the command or ExecuteOptions gives them and reads none of
them. A rule over the rows a principal holds asks for the rows of a type
whose use's owned field holds a value (a holding read, D104), which the
adapter reads by the layout's column of that field as it reads a linked
read's own field.

An operation of a use on the table as a whole (D104), a command without a
row (runTableOperation, the core's tableOperation action, a declaration's
scope schema), runs through the same loop: it names no key, so the core
reads no row of its own, and it reaches rows only through the reads and the
calls it makes on each (each such row's write fenced on its version, as
any). A read-only one is a change set that writes nothing and carries its
result. A rule over a table's rows asks for a page of a type's live rows
(the read across a table, rows): every live row in the key column's order,
each own field equal names held to its value by an equality the adapter
binds as it binds a linked read's own field, or IS NULL for a null, with
the rows of the sub-tables it names for each row read by one query per
sub-table per page. Equality over own columns is all the adapter learns of
the rule: what a behavior keeps, prefers or orders by is the core's.

A use's sub-tables are child tables of its row (the layout's tables), whose
rows the core reads (subRows) and the change set inserts, updates and
deletes in the unit, after the row's fenced write; a hard delete of the row
deletes them. A table whose behaviors arm deadlines keeps them in a queue
of its database (the layout's deadlines), one live message per row, use
and deadline, due when the deadline falls due: an arm deletes the key's
messages, a dead one among them, and inserts the new arming, a clear
deletes them, and a delete of the row deletes all of its messages but
those its own change set arms. A worker claims
a due message and runs the deadline through runDeadline, whose unit
spends the claim right after the row's fenced write and before the change
set's own deadline changes: a claim another command's arm or clear deleted
spends nothing, so its old arming never fires, and an arming the fired
command makes again survives the completion. Whether a deadline is still
armed is the claim's to say, never the core's (D103). A claimed fire a
guard vetoes releases its message, due again in VETOED_RETRY_SECONDS with
its attempt not counted, so it stays armed while the guard vetoes it.

A table whose writes its behaviors hear (Timers', Reactions', or another
table's Reactions through a relation of it) keeps a change queue (the
layout's changes), which a trigger of the table writes a message of for
each write of a row, whoever makes it: the core, a repository's bulk or
hard write, a script, psql. A worker claims a message and runs it through
runChange, which hands the core the write (Action change) with the row's
images as the trigger wrote them, mapped by the layout to the row's own
and owned fields; the core runs the uses that hear the row's writes on the
row as it is now and the listeners its relations reach, reading the rows
that link to a row (the linked read) where a rule asks, and a row it finds
gone purges its deadlines (the change set's gone). The unit spends the
claimed message after the row writes, as a deadline's, so a raw SQL write
is heard after its commit, and its deadlines reconcile then (D103).

A table whose behaviors emit events (Cx::emit, D104) keeps an event queue
(the layout's events): a change set's events are written to their row's
table's event queue in the unit, after the sub-table rows, each a message
with the use, the kind, the command's time and the payload, and a row's
delete keeps them, since the app may still need to hear them; an event of
a row whose table keeps no event queue refuses the command as internal. A
worker claims a message, one row's in the order they were written, and
spends it (spendEvent) in the transaction that runs the project's handler,
so the handler's writes and the completion commit together or not at all
(a repository's runEvent).

The generated repositories call it (./orm): each use's operations are
methods under the use's member (orm.order.status.transition(key, { to:
'paid' }), orm.ticket.timers.fireTimer(key, { deadline: 'respond' }), which
run execute with the row's updatedAt and updatedBy stamps as their own
columns), a due deadline runs through a repository's runDeadline, and a
table that composes behaviors creates,
updates and deletes its rows through the core (runCreate, runUpdate,
runDelete) so its uses' initializers, guards and validation run, and binds
in an upsert's insert the owned fields the core's create of each row gives
it (prepareCreate). A hand-written server over D1 runs execute on
sqliteRulesStore. The owned columns are read-only in the repositories'
inputs; a raw SQL write of one is never refused (D103).
*/

// ---- The core's contract, as the adapter reads it (copies of
// @superschematic/rules's contract.ts) ----

/** Where a use is anchored: the whole type, or one field by its name. */
export type CoreAnchor = 'type' | { readonly field: string };

/** One behavior on a type: superschematic_rules::UseSpec. */
export interface CoreUseSpec {
  readonly behavior: string;
  readonly config?: unknown;
  readonly anchor?: CoreAnchor;
}

/** One of a type's own fields, as a config that names a field is held to it: superschematic_rules::FieldSpec. */
export interface CoreFieldSpec {
  readonly name: string;
  /** Its IR type's name (string, Temporal.DateTime). */
  readonly type: string;
  /** Whether its values are instants: epoch milliseconds from a table's adapter. */
  readonly dateTime?: boolean;
  /** The to-one relation whose key the field holds (D103): the relation's name and its target type; absent for a field that holds none. */
  readonly relation?: CoreRelationSpec;
  /** The field's JSON Schema, which the layout gives for a field Derived derives: the output a deriver asks for (D73). */
  readonly schema?: unknown;
  /** Whether a copy of a row leaves the field out (Tree's copy, #1360). */
  readonly uncopied?: boolean;
  /** Whether the field names the row's owner, of its own and not a stamp (@audience's owner): in a copy of a row it holds the command's caller (#1360). */
  readonly owner?: boolean;
  /** Whether a restore of an earlier version of the row leaves the field as it is (Revisions' restoreRevision, #1360). */
  readonly unrestored?: boolean;
  /** Whether the field takes no null, given where unrestored is, for a type that composes Revisions (#1360). */
  readonly required?: boolean;
  /** Whether every value of the field is an object or a list, which a store may keep, and its adapter give, as its JSON text; given for the types of a schema with formulas (#1314). */
  readonly structured?: boolean;
  /** Whether the field is a Secret<T>, which no operation's result holds: Revisions leaves its value out of a revision and a proposal. */
  readonly secret?: boolean;
}

/** A to-one relation an own field holds the key of: superschematic_rules::RelationSpec. */
export interface CoreRelationSpec {
  /** The relation field's name (project for projectId). */
  readonly name: string;
  /** The type it points at. */
  readonly type: string;
}

/** A type the core runs: its name, its uses in list order, and its own fields. */
export interface CoreTypeSpec {
  readonly name: string;
  readonly uses?: readonly CoreUseSpec[];
  readonly fields?: readonly CoreFieldSpec[];
  readonly validatedBy?: readonly string[];
  /** The types whose behaviors hear a write of this type's rows on the rows of their own it concerns. */
  readonly heardBy?: readonly string[];
}

/** Who makes the call: a subject and the permissions it holds. */
export interface CoreCaller {
  readonly subject: string;
  readonly permissions?: readonly string[];
  readonly standsIn?: boolean;
  /** The subject the caller acts for (D77), which Provenance records (D73). */
  readonly actingFor?: string;
  /** What the caller is (D156): user, party, agent or extension; absent reads as user. */
  readonly kind?: string;
  /** The kind of the subject it acts for; absent reads as user. */
  readonly actingForKind?: string;
  /** The Agent whose run the caller is (D158, D200). */
  readonly agent?: string;
  /** The ids of the teams the caller belongs to (#735), which an audience may name (D156); absent when the host resolves none. */
  readonly teams?: readonly string[];
  /** How the host verified the caller for this call (D200), which an Approvals requirement's proof reads. */
  readonly assurance?: { readonly signedInAt?: number; readonly userVerified?: boolean };
  /** The channel kind the call came over (D157, #606): sms, email or another a channel adapter names, for a reply or an inbound message run as its sender, which Comments records as a message's via; absent for a call over the API. */
  readonly channel?: string;
  /** True when permissions are the answers of the host's own matcher (D103): each permission the host asked it about and was granted. The core holds the caller to those names alone, by equality, and admits nothing that matcher would refuse. */
  readonly exactPermissions?: boolean;
}

/** A concurrent-safe list delta for one own list field on an update command (superschematic_rules::ListOp, #814): ids to add, ids to remove, and an optional ceiling on the resulting length. */
export interface RuleListOp {
  readonly add?: readonly string[];
  readonly remove?: readonly string[];
  readonly max?: number;
}

/** What a command does, tagged by kind. Open: execute refuses a kind it does not know as internal. */
export type CoreAction =
  | { readonly kind: 'define' }
  | { readonly kind: 'publish'; readonly from?: CoreTypeSpec | null }
  | { readonly kind: 'create'; readonly id?: string | null; readonly own?: Readonly<Record<string, unknown>>; readonly params?: Readonly<Record<string, unknown>> }
  | { readonly kind: 'update'; readonly key: string; readonly patch: Readonly<Record<string, unknown>>; readonly listOps?: Readonly<Record<string, RuleListOp>> }
  | { readonly kind: 'delete'; readonly key: string }
  /** The restore of a soft-deleted row (#1360), with a patch of its own fields that lands with it: not_found for a key that names no deleted row, a live one's among them. */
  | { readonly kind: 'restore'; readonly key: string; readonly patch?: Readonly<Record<string, unknown>> }
  /** A read of a row through the core as the caller (D104's step 4, #713): each use's fields it computes through its reads, by use id, as the result; it runs no guard and writes nothing. */
  | { readonly kind: 'read'; readonly key: string }
  | { readonly kind: 'operation'; readonly key: string; readonly useId: string; readonly operation: string; readonly params?: unknown }
  /** An operation of a use on the table as a whole (D104), one its declaration's scope schema gives: no row, so no key, and no preconditions. */
  | { readonly kind: 'tableOperation'; readonly useId: string; readonly operation: string; readonly params?: unknown }
  | { readonly kind: 'deadline'; readonly key: string; readonly useId: string; readonly name: string; readonly at: number; readonly payload?: unknown }
  | { readonly kind: 'change'; readonly key: string; readonly change: CoreRowChange }
  /** A read of a row (D104's step 4): the fields each use computes through reads, by use id, as the change set's result. The adapter sends none: a row's own and owned fields it reads itself. */
  | { readonly kind: 'read'; readonly key: string }
  /** A caller's signal about a row (D77's primitive 2): the use whose behavior declares it, its name and its data. The core holds it to the declaration and writes nothing; the change set's signals hold the one sent. */
  | { readonly kind: 'signal'; readonly key: string; readonly useId: string; readonly name: string; readonly data?: unknown }
  /** An operation of the namespace as a whole (D77's primitive 3), by its behavior and name: it runs on no type and no row, over the types that compose the behavior (CoreReadRequest composing). */
  | { readonly kind: 'namespaceOperation'; readonly behavior: string; readonly operation: string; readonly params?: unknown };

/** What a write did to a row (D103): superschematic_rules::WriteKind. */
export type CoreWriteKind = 'insert' | 'update' | 'delete';

/** A row's fields as a write found or left them: its own fields by name and its uses' owned fields by use id and declared name, a field with no value absent (superschematic_rules::RowImage). */
export interface CoreRowImage {
  readonly own?: Readonly<Record<string, unknown>>;
  readonly owned?: Readonly<Record<string, Readonly<Record<string, unknown>>>>;
}

/**
 * A write of a row a table's change trigger wrote to its change queue
 * (D103): what it did, when (epoch milliseconds, the database's clock), and
 * the row before it (none for an insert) and after it (none for a delete):
 * superschematic_rules::RowChange.
 */
export interface CoreRowChange {
  readonly write: CoreWriteKind;
  readonly at: number;
  readonly before?: CoreRowImage;
  readonly after?: CoreRowImage;
  /** Where a command that ran the write before left off, as its result gave it: a write that concerns more rows than one command judges is run again with it. */
  readonly resume?: unknown;
}

/** One command: who calls, when (epoch milliseconds), what, and the host's id for the request. */
export interface CoreCommand {
  readonly caller: CoreCaller;
  readonly now: number;
  readonly action: CoreAction;
  readonly request?: string;
  /** The namespace the command runs in; defaults to "default" when absent. */
  readonly namespace?: string;
  /**
   * The caller's preconditions (D16, D104): each use's entry by its use id
   * (an implemented use's id is its behavior's name, { Lease: { token: 3 } }),
   * which the core checks before it reads the row and hands that use's
   * guard. Only an update, a delete, a restore and an operation present
   * them; absent or empty for none.
   */
  readonly preconditions?: Readonly<Record<string, unknown>>;
}

/**
 * A sub-table read's condition (#588): by field, the key's among them, each
 * test's operand in the ORM's filter grammar (eq, ne, gt, gte, lt, lte, in,
 * isNull), every test of every field holding.
 */
export type CoreCondition = Readonly<Record<string, Readonly<Record<string, unknown>>>>;

/** What the core asks the host to read, tagged by kind. Open. */
export type CoreReadRequest =
  /** One row: with asCaller, one the command's caller may read, and with write beside it one it may write; with deleted, a soft-deleted row and no live one (#1360). */
  | { readonly kind: 'row'; readonly type: string; readonly key: string; readonly asCaller?: boolean; readonly write?: boolean; readonly deleted?: boolean }
  | { readonly kind: 'hasRows'; readonly type: string }
  | { readonly kind: 'spec'; readonly type: string }
  /**
   * The rows of one sub-table of one use on one row, in key order by code
   * point: those that meet where alone when given (#588), of which the host
   * may answer more, since the core keeps those that meet it. One page of
   * them (#1360) with any of after, the rows past that key in the order
   * asked; descending, the key order turned round; limit, at most that many
   * rows; and without, the declared fields the adapter neither reads nor
   * answers.
   */
  | {
      readonly kind: 'subRows';
      readonly type: string;
      readonly key: string;
      readonly useId: string;
      readonly table: string;
      readonly where?: CoreCondition;
      readonly after?: string;
      readonly descending?: boolean;
      readonly limit?: number;
      readonly without?: readonly string[];
    }
  /**
   * How many rows of one sub-table of one use on one row meet where, or how
   * many it holds without one (#587): what a rule that needs the number and
   * none of the values reads (Stock's ledger, for its next sequence). The
   * core cannot apply where to a number, so the adapter counts the rows
   * that meet all of it, and refuses a test it cannot map as internal.
   */
  | { readonly kind: 'count'; readonly type: string; readonly key: string; readonly useId: string; readonly table: string; readonly where?: CoreCondition }
  /** The rows of a type whose own field holds a key, in its key column's order, at most limit, after the key after when given (D103). */
  | { readonly kind: 'linked'; readonly type: string; readonly field: string; readonly key: string; readonly after?: string; readonly limit: number; readonly asCaller?: boolean }
  /** The rows of a type whose use's owned field holds a value, in its key column's order, at most limit, after the key after when given (D104), answered as a linked read is. */
  | { readonly kind: 'holding'; readonly type: string; readonly useId: string; readonly field: string; readonly value: unknown; readonly after?: string; readonly limit: number }
  /**
   * The live rows of a type, each own field equal names holding its value (a
   * null: none), each with the rows of the sub-tables tables names, in its
   * key column's order, at most limit, after the key after when given (the
   * read across a table, D104), answered as a linked read is.
   */
  | {
      readonly kind: 'rows';
      readonly type: string;
      readonly equal?: Readonly<Record<string, unknown>>;
      readonly tables?: readonly CoreTableRef[];
      readonly after?: string;
      readonly limit: number;
    }
  /**
   * The live row of a type next before or after value in the order of a
   * use's owned field (#1316), answered as a linked read is, with one row or
   * none: among the rows whose own fields equal names hold its values and
   * whose key is none of except, the one whose field holds the nearest value
   * strictly on side, and of rows that hold one value the first by key.
   * What Ordered's moveBefore and moveAfter read in place of the group. The
   * core cannot tell the nearest row from rows it was not answered, so the
   * adapter answers it whole or refuses it as internal.
   */
  | {
      readonly kind: 'neighbor';
      readonly type: string;
      readonly useId: string;
      readonly field: string;
      readonly equal?: Readonly<Record<string, unknown>>;
      readonly value: unknown;
      readonly side: 'before' | 'after';
      readonly except?: readonly string[];
    }
  /**
   * The live rows above a row by an own field that holds the key of a row of
   * the same type (#1360): the row its field names, then the one that row's
   * names, at most depth, nearest first, answered as a linked read is with
   * each row's depth and more false. The row it starts from may be live or
   * deleted, and is not answered. With asCaller, a row the caller may not
   * read is left out and the walk goes on past it.
   */
  | { readonly kind: 'above'; readonly type: string; readonly field: string; readonly key: string; readonly depth: number; readonly asCaller?: boolean }
  /**
   * The rows below a row by such a field (#1360): the live ones whose field
   * holds its key, then those whose field holds one of theirs, at most depth
   * levels, by level and then by key, after the cursor after when given, at
   * most limit; with deleted, the soft-deleted ones alone. asCaller and
   * write keep the rows as a row read's do, and the walk goes on past one
   * left out. A cycle ends it.
   */
  | {
      readonly kind: 'below';
      readonly type: string;
      readonly field: string;
      readonly key: string;
      readonly depth: number;
      readonly after?: CoreCursor;
      readonly limit: number;
      readonly asCaller?: boolean;
      readonly write?: boolean;
      readonly deleted?: boolean;
    }
  /** The row of a key of a use's shared table, kept for the type's table as a whole (D103's step 4), with its version. */
  | { readonly kind: 'sharedRow'; readonly type: string; readonly useId: string; readonly table: string; readonly key: string }
  /** The live versions of the types that compose a behavior, in name order (D77's primitive 3): what an operation of the namespace runs over. The adapter answers its layout's types that compose it, since a table's API authorizes. */
  | { readonly kind: 'composing'; readonly behavior: string }
  /** The permissions each subject holds now (D200): what an Approvals requirement with recheckPermission reads of its signers. The adapter answers it from the host's permissions lookup (#1097), else from the layout's identity tables, and leaves out a subject it cannot answer for, which the core holds to none. */
  | { readonly kind: 'permissions'; readonly subjects: readonly string[]; readonly agents?: readonly string[] };

/** Where a page of a walk below a row ended (superschematic_rules::Cursor, #1360): the last row's distance from the row the walk starts at, and its key. */
export interface CoreCursor {
  readonly depth: number;
  readonly key: string;
}

/** One sub-table of a use, as a read across a table names it (D104): the use's id and the sub-table's declared name (superschematic_rules::TableRef). */
export interface CoreTableRef {
  readonly useId: string;
  readonly table: string;
}

/** One row as the host read it: own fields, owned fields by use id then declared name, and its version. */
export interface CoreRow {
  readonly own?: Readonly<Record<string, unknown>>;
  readonly owned?: Readonly<Record<string, Readonly<Record<string, unknown>>>>;
  readonly version: number;
}

/** One sub-table row as the host read it: its key, and its values by declared field name, the key's field left out and a NULL column absent. */
export interface CoreSubRow {
  readonly key: string;
  readonly values?: Readonly<Record<string, unknown>>;
}

/**
 * A row a linked, holding or table read answers, with its key, and with a
 * read across a table the rows of each sub-table it names, by use id and
 * then the table's declared name, each table's in key order, an empty list
 * for a row that has none; absent for a linked or a holding read
 * (superschematic_rules::KeyedRow).
 */
export interface CoreKeyedRow {
  readonly key: string;
  readonly row: CoreRow;
  readonly tables?: Readonly<Record<string, Readonly<Record<string, readonly CoreSubRow[]>>>>;
  /** With a walk above or below a row (#1360), the row's distance from it, 1 for the nearest; absent for every other read. */
  readonly depth?: number;
}

/** The rows a linked read answers, each with its key, and whether more follow (superschematic_rules::LinkedRows). */
export interface CoreLinkedRows {
  readonly rows: readonly CoreKeyedRow[];
  readonly more: boolean;
}

/** One row of a use's shared table as the host read it (D103's step 4): its key, its values by declared field name, the key's field left out and a NULL column absent, and the version its next write is held to. */
export interface CoreSharedRow {
  readonly key: string;
  readonly values?: Readonly<Record<string, unknown>>;
  readonly version: number;
}

/** The host's answer to one request, of the variant it asks for. */
export type CoreAnswer =
  | { readonly row: CoreRow | null }
  | { readonly hasRows: boolean }
  | { readonly spec: CoreTypeSpec | null }
  | { readonly subRows: readonly CoreSubRow[] }
  /** How many sub-table rows a count read's condition holds of (#587). */
  | { readonly count: number }
  | { readonly linked: CoreLinkedRows }
  | { readonly sharedRow: CoreSharedRow | null }
  /** The types a composing read asks for (D77's primitive 3), in name order. */
  | { readonly specs: readonly CoreTypeSpec[] }
  /** The permissions a permissions read asks for, by subject (D200); a subject the host cannot answer for is absent. */
  | { readonly permissions: Readonly<Record<string, readonly string[]>> };

/** One answered request, and how many locks the host held when it made the read. */
export interface CoreAnswered {
  readonly request: CoreReadRequest;
  readonly answer: CoreAnswer;
  readonly held?: number;
}

/** What the host has answered so far for one command. */
export interface CoreAnswers {
  readonly reads?: readonly CoreAnswered[];
  readonly locks?: readonly string[];
}

/** What one run returns. */
export type CoreStep = { readonly read: readonly CoreReadRequest[] } | { readonly lock: readonly string[] } | { readonly done: CoreOutcome };

/** A command's outcome. */
export type CoreOutcome = { readonly refused: CoreRefusal } | { readonly changed: CoreChangeSet };

/** The core's refusal codes. */
export type CoreCode =
  | 'invalid_schema'
  | 'incompatible_change'
  | 'not_found'
  | 'invalid_argument'
  | 'forbidden'
  | 'invalid_instance'
  | 'conflict'
  | 'vetoed'
  | 'busy'
  | 'behavior_error'
  | 'internal';

/** A refused command, as the core returns it. */
export interface CoreRefusal {
  readonly code: CoreCode;
  readonly status: number;
  readonly class: string;
  readonly message: string;
  readonly details?: Readonly<Record<string, unknown>>;
}

/** A row a change set names; the key null only for the row a create without an id makes. */
export interface CoreRowRef {
  readonly type: string;
  readonly key?: string | null;
}

/** The write of one row, tagged by kind. Open. */
export type CoreRowWrite =
  | {
      readonly kind: 'create';
      readonly type: string;
      readonly key: string | null;
      readonly own: Readonly<Record<string, unknown>>;
      readonly owned: Readonly<Record<string, Readonly<Record<string, unknown>>>>;
    }
  | {
      readonly kind: 'update';
      readonly type: string;
      readonly key: string;
      readonly expectedVersion: number;
      readonly own: Readonly<Record<string, unknown>>;
      /** The fields whose value is the field's own after the write and no patch of it (#1360), absent for none: a store that sets a column's value needs nothing of it. */
      readonly whole?: readonly string[];
      readonly owned: Readonly<Record<string, Readonly<Record<string, unknown>>>>;
    }
  /** A delete: owned holds the owned fields a soft delete writes with its stamp (#1360), absent when empty, which a hard delete ignores. */
  | { readonly kind: 'delete'; readonly type: string; readonly key: string; readonly expectedVersion: number; readonly owned?: Readonly<Record<string, Readonly<Record<string, unknown>>>> }
  /** A soft-deleted row live again (#1360), held to its version, with the own and owned fields that land with it. */
  | {
      readonly kind: 'restore';
      readonly type: string;
      readonly key: string;
      readonly expectedVersion: number;
      readonly own: Readonly<Record<string, unknown>>;
      /** The fields whose value is the field's own after the write and no patch of it (#1360), absent for none: a store that sets a column's value needs nothing of it. */
      readonly whole?: readonly string[];
      readonly owned: Readonly<Record<string, Readonly<Record<string, unknown>>>>;
    }
  /** A soft-deleted row deleted for good (#1360), with its sub-table rows and its deadlines. */
  | { readonly kind: 'purge'; readonly type: string; readonly key: string; readonly expectedVersion: number }
  /** A row a change command found gone (D103): no write of it; its deadlines go, and its sub-table rows when no row of the key is left at all. A soft-deleted row keeps the deadlines keeps names (#1360), absent for none: the ones that purge it. */
  | { readonly kind: 'gone'; readonly type: string; readonly key: string; readonly keeps?: readonly CoreDeadlineRef[] };

/** A deadline of a row by its use and name (superschematic_rules::DeadlineRef, #1360). */
export interface CoreDeadlineRef {
  readonly useId: string;
  readonly name: string;
}

/** One write of a sub-table row. */
export interface CoreSubRowWrite {
  readonly row: CoreRowRef;
  readonly useId: string;
  readonly table: string;
  readonly key: string;
  readonly change: { readonly kind: 'insert'; readonly values: Readonly<Record<string, unknown>> } | { readonly kind: 'update'; readonly values: Readonly<Record<string, unknown>> } | { readonly kind: 'delete' };
}

/** One write of a row of a use's shared table (D103's step 4): an insert of a key the table does not hold, or an update or a delete (D147) held to the version the host read it at. */
export interface CoreSharedRowWrite {
  readonly type: string;
  readonly useId: string;
  readonly table: string;
  readonly key: string;
  readonly change:
    | { readonly kind: 'insert'; readonly values: Readonly<Record<string, unknown>> }
    | { readonly kind: 'update'; readonly expectedVersion: number; readonly values: Readonly<Record<string, unknown>> }
    | { readonly kind: 'delete'; readonly expectedVersion: number };
}

/** An event a behavior emits about a row (Cx::emit, D104), which the adapter writes to the event queue of the row's table in the change set's unit. */
export interface CoreOutboxEvent {
  readonly row: CoreRowRef;
  readonly kind: string;
  readonly useId: string;
  readonly payload: unknown;
}

/** A deadline a use arms or clears, tagged by kind. Open. */
export type CoreDeadlineChange =
  | { readonly kind: 'arm'; readonly row: CoreRowRef; readonly useId: string; readonly name: string; readonly at: number; readonly payload: unknown }
  | { readonly kind: 'clear'; readonly row: CoreRowRef; readonly useId: string; readonly name: string };

/** A signal a command sends about a row (superschematic_rules::Signal, D77's primitive 2): the row, the use whose behavior declares it, its name and its data, at most 4096 bytes of compact JSON. The adapter stores none: its caller publishes each once its transaction commits, and drops them when it rolls back. */
export interface CoreSignal {
  readonly row: CoreRowRef;
  readonly useId: string;
  readonly name: string;
  readonly data: unknown;
}

/** Structured governance decision receipt emitted by behaviors (e.g. Approvals, #925). */
export interface CoreDecisionReceipt {
  readonly table: string;
  readonly signingKeyEnv?: string;
  readonly scopeId?: string;
  readonly targetType: string;
  readonly targetId: string;
  readonly operation: string;
  readonly outcome: string;
  readonly ruleSnapshot: unknown;
  readonly evidenceSnapshot: unknown;
  readonly actorId: string;
  readonly actingForId?: string | null;
  readonly createdAtMs: number;
}

/** Extract a decision receipt from a veto refusal when receipts.recordRefusals is enabled (#925). */
export function extractRefusalReceipt(refusal: CoreRefusal): CoreDecisionReceipt | undefined {
  const details = refusal.details as { readonly vetoDetails?: { readonly decisionReceipt?: CoreDecisionReceipt } } | undefined;
  return details?.vetoDetails?.decisionReceipt;
}

/** Everything one command changes, and what it returns. */
export interface CoreChangeSet {
  readonly rows: readonly CoreRowWrite[];
  readonly subRows: readonly CoreSubRowWrite[];
  /** The rows of the uses' shared tables it writes (D103's step 4); absent for none. */
  readonly sharedRows?: readonly CoreSharedRowWrite[];
  readonly events: readonly CoreOutboxEvent[];
  readonly deadlines: readonly CoreDeadlineChange[];
  /** The signals it sends (D77's primitive 2), stored nowhere; absent for none. */
  readonly signals?: readonly CoreSignal[];
  /** Governance decision receipts emitted by behaviors (#925); absent for none. */
  readonly receipts?: readonly CoreDecisionReceipt[];
  readonly result: unknown;
}

/**
 * The core the adapter runs, injected: @superschematic/rules's RulesCore
 * fits it. run is pure and synchronous; the same inputs give the same step.
 */
export interface RulesCore {
  run(spec: CoreTypeSpec, command: CoreCommand, answers?: CoreAnswers): CoreStep;
  /** The define check of each spec: null for one the core takes, its refusal for one it refuses. A host checks its layout's specs when it first runs a command. */
  check?(specs: readonly CoreTypeSpec[]): (CoreRefusal | null)[];
  /** The registered behaviors' declarations, as much of each as the adapter reads: whether an operation writes beside its row (D77's primitive 1), or writes as an operation of the namespace (D77's primitive 3), either of which a read of its use's sub-tables under a fenced lock has no check of; and which of its deadlines purge a soft-deleted row (#1360). */
  declarations?(): readonly { readonly name: string; readonly purges?: readonly string[]; readonly operations?: readonly { readonly beside?: boolean; readonly writes?: boolean; readonly scope?: string }[] }[];
  /** Hands the core the declaration files of declarative behaviors (D103's step 5), which it runs from then on: the adapter hands it a layout's declarations before it checks the layout's specs. */
  declare?(declarations: readonly object[]): readonly string[];
}

// ---- The layout document (internal/generator/behaviorlayout) ----

/** How the adapter converts a value between the core's JSON and its column: epochMillis is a timestamp the core holds as epoch milliseconds, bound and read as a Date on Postgres and as Date.prototype.toISOString's text on SQLite; localDateTime is a wall date-time (Temporal.LocalDateTime) the core holds as its canonical text, 2026-10-31T09:00:00, bound as the text and read back as it from a Postgres TIMESTAMP, whatever pg reads one as, and from SQLite's text in whichever form it holds. */
export type RulesConvert = 'epochMillis' | 'localDateTime';

/** A field of a table and the column that holds it. */
export interface RulesColumn {
  /** The field's name in the IR: the member a generated row holds it under, and the name the core gives an own field. */
  readonly field: string;
  /** Its column, unquoted. */
  readonly column: string;
  /** Its IR type's name: string, number, boolean or a scalar (Temporal.DateTime, Identity.UUID). */
  readonly type: string;
  /** How the adapter converts it; absent for none. */
  readonly convert?: RulesConvert;
  /**
   * True for a column that holds a list of type (a Postgres array, its
   * JSON text on SQLite): an @audience table's audience ids, a uuid[]
   * (D156), which the adapter converts element by element. Absent for one
   * value.
   */
  readonly list?: boolean;
  /**
   * 7 for a key of which a create that names none makes a version 7 UUID,
   * which begins with the time in milliseconds. Absent for any other column,
   * and for a key that is version 4, all random.
   */
  readonly uuidVersion?: 7;
}

/** A behavior's declared field and the column it takes. */
export interface RulesOwnedField extends RulesColumn {
  /** The declared name, as the core names it in a row's owned fields (enteredAt). */
  readonly name: string;
  /** The use's value field, the anchor field itself. */
  readonly value?: boolean;
}

/** An operation a behavior declares on a row, or on the table as a whole. */
export interface RulesOperation {
  readonly name: string;
  readonly writes: boolean;
  /** True for an operation of the table as a whole (D104), a declaration's scope schema: a repository method that takes no key, which the adapter runs as a command without a row (runTableOperation). */
  readonly table?: boolean;
  /**
   * Of an operation of the table as a whole, the member of its answer that
   * names one of the table's rows, an object whose key is the row's key in
   * its wire form, or null (Aliased's resolve: row). The core reads every
   * row, so the repository keeps the answer to its caller (D156): null for a
   * row the caller does not see. Absent for any other operation.
   */
  readonly answersRow?: string;
  /**
   * On a table whose @audience lists levels (#1324), the level the caller
   * needs on the row: the table's operationLevels', else the declaration's,
   * raised to one the table lists. Absent on any other table, where an
   * operation that writes needs a row its caller may write.
   */
  readonly level?: 'read' | 'comment' | 'edit';
  /**
   * On a table whose @audience lists no levels, 'read' for an operation that
   * writes and asks its caller only to read the row, since it writes nothing
   * of it: Comments' markRead, Tree's copy (#1360). Absent for any other.
   */
  readonly asks?: 'read';
  /** True for an operation that makes rows of the table (Tree's copy, #1360). */
  readonly creates?: boolean;
}

/**
 * A sub-table a use keeps per row (D103): a child table of the row, its
 * rows keyed within the row by the declared key, which only the use's
 * operations write.
 */
export interface RulesSubTable {
  /** The declared name, as the core names it in a change set (deadlines). */
  readonly name: string;
  /** The table, unquoted. */
  readonly table: string;
  /** The column that holds the row's key, which binds as the row table's key binds. */
  readonly row: string;
  /** The declared key field and its column. */
  readonly key: RulesOwnedField;
  /** The declared fields but the key, in the declaration's order. */
  readonly fields: readonly RulesOwnedField[];
  /** The parent table's @searchable indexing queue when writes to this sub-table trigger search indexing (Comments messages, D155); absent otherwise. */
  readonly searchQueue?: string;
}

/**
 * A table a use keeps for the type's table as a whole (D103's step 4), its
 * rows shared by every row of the type, as Numbering keeps its counts: keyed
 * by its declared key alone, with no column of a row's key, each row with a
 * version its writes are held to, which a row's delete leaves.
 */
export interface RulesSharedTable {
  /** The declared name, as the core names it in a read and a change set (counts). */
  readonly name: string;
  /** The table, unquoted. */
  readonly table: string;
  /** The declared key field and its column, the table's primary key. */
  readonly key: RulesOwnedField;
  /** The declared fields but the key, in the declaration's order. */
  readonly fields: readonly RulesOwnedField[];
  /** The column its rows' versions are in. */
  readonly version: string;
}

/** One use of a behavior on a table: one anchored on a field, or one the table implements (implements Timers<T, { ... }>). */
export interface RulesUse {
  /** The use's id, by which the core names its owned fields, sub-tables and operations: the anchor field's name, or the behavior's for a type anchor. */
  readonly id: string;
  readonly behavior: string;
  /** The member of the repository its operations sit under: the anchor field, or the behavior's storage key in camel case (timers); the id when absent. */
  readonly member?: string;
  /** The anchor field; absent for a type anchor. */
  readonly anchor?: string;
  readonly fields: readonly RulesOwnedField[];
  readonly operations: readonly RulesOperation[];
  /** The sub-tables the behavior keeps per row; absent for none. */
  readonly tables?: readonly RulesSubTable[];
  /** The tables the behavior keeps for the table as a whole (D103's step 4); absent for none. */
  readonly shared?: readonly RulesSharedTable[];
  /** The fields each reader reads its own of (Comments' unread), which the use's view reads through the core as the caller (#713); absent for none. */
  readonly view?: readonly string[];
}

/**
 * The queue a table whose behaviors arm deadlines keeps them in (D103), one
 * live message per row, use and deadline: its table and the columns of its
 * message's fields. The queue's own columns (id, state, due_at,
 * claim_token) are every queue's.
 */
export interface RulesDeadlines {
  /** The queue's type (TicketDeadline). */
  readonly queue: string;
  /** Its table, unquoted. */
  readonly table: string;
  /** The column of the row's key, which binds as the row table's key binds. */
  readonly rowKey: string;
  /** The column of the use's id. */
  readonly use: string;
  /** The column of the deadline's name. */
  readonly name: string;
  /** The column of the epoch milliseconds the deadline was armed to fall due at. */
  readonly at: string;
  /** The column of the arming's payload, JSON. */
  readonly payload: string;
}

/**
 * The queue a table whose writes its behaviors hear keeps them in (D103),
 * one message per write of a row, whoever makes it, which the table's
 * change trigger writes: its table and the columns of its message's
 * fields, each unquoted. The queue's own columns (id, state, due_at,
 * claim_token) are every queue's.
 */
export interface RulesChanges {
  /** The queue's type (TicketChange). */
  readonly queue: string;
  /** Its table. */
  readonly table: string;
  /** The column of the written row's key. */
  readonly rowKey: string;
  /** The column of what the write did: insert, update or delete. */
  readonly write: string;
  /** The column of the write's time, in epoch milliseconds by the database's clock. */
  readonly at: string;
  /** The column of the row's columns before the write, JSON by column. */
  readonly before: string;
  /** The column of the row's columns after the write, JSON by column. */
  readonly after: string;
}

/**
 * The queue a table whose behaviors emit events keeps them in (D104), one
 * message per event a behavior emits about a row, which the adapter writes
 * in the command's unit and a behavior worker claims and hands to the
 * project's handler: its table and the columns of its message's fields,
 * each unquoted. The queue's own columns (id, state, due_at, claim_token,
 * created_at) are every queue's.
 */
export interface RulesEvents {
  /** The queue's type (ProblemEvent). */
  readonly queue: string;
  /** Its table. */
  readonly table: string;
  /** The column of the row's key, which binds as the row table's key binds. */
  readonly rowKey: string;
  /** The column of the id of the use that emitted it. */
  readonly use: string;
  /** The column of the event's kind, as its behavior declares it. */
  readonly kind: string;
  /** The column of the time of the command that emitted it, in epoch milliseconds. */
  readonly at: string;
  /** The column of the payload, JSON. */
  readonly payload: string;
}

/** What a live row of a soft-deletable table holds: NULL in its deletedAt column. */
export interface RulesLive {
  /** The deletedAt column, unquoted. */
  readonly column: string;
}

/** A @fenced counter of a behavior table (D119), with unquoted column names. */
export interface RulesFence {
  /** The fence's counter column, unquoted. */
  readonly column: string;
  /** The covered columns, unquoted; absent or empty when the fence covers every update of the row. */
  readonly covers?: readonly string[];
}

/** The layout of one table that composes behaviors. */
export interface RulesTable {
  /** The type's name, as the core names it. */
  readonly type: string;
  /** The table, unquoted. */
  readonly table: string;
  /** The primary key. The core's key of a row is the key's wire form a generated row holds (a UUID's base62 text, a number's decimal text), which the adapter converts by its type. */
  readonly key: RulesColumn;
  /** The version column, _version, which @optimistic's trigger bumps on every update. */
  readonly version: string;
  /**
   * The condition a soft-deletable table's live rows meet, its deletedAt
   * column NULL; absent for a table without deletedAt. The adapter reads
   * and writes a live row alone, so the core refuses a command on a row the
   * repository holds deleted as not_found, and a soft delete another makes
   * under a command moves the row.
   */
  readonly live?: RulesLive;
  /** The own fields the core reads (a row's own) and a create and an update write, in column order. */
  readonly own: readonly RulesColumn[];
  /**
   * The audit fields the core reads beside the own fields and no command
   * writes (D104): createdBy (D87), a column the repositories stamp with
   * an operation's caller, which a Workflow transition's by may name. A row
   * read holds each among its own fields, converted as an own column is (a
   * UUID's base62); a change set that names one is refused as internal, as
   * any field the layout has no own column for, and a change message's
   * image leaves it out. Absent for none.
   */
  readonly audit?: readonly RulesColumn[];
  /**
   * The updatedAt column an update of a row's own or owned fields sets to
   * the database's clock when another row's command writes it (a Reactions
   * set or move through a link, on each row that points at the row, or on
   * hearing a linking row, #818; an operation of the row's Lease, Derived,
   * Budget, Payments or Supply that a rule of another row calls, #587), as
   * a repository's update of the row would; the command's own row takes its
   * caller's nowColumns instead. Absent for a table no rule writes so, or
   * with no updatedAt.
   */
  readonly updatedAt?: string;
  /** The uses, in the type's list order: each one the table implements, then each field's. */
  readonly uses: readonly RulesUse[];
  /** The queue the table's armed deadlines are messages of; absent when no behavior of it arms any. */
  readonly deadlines?: RulesDeadlines;
  /** The queue the table's change trigger writes a message of for each write its behaviors hear; absent for a table nothing hears. */
  readonly changes?: RulesChanges;
  /** The queue the events its behaviors emit are messages of (D104); absent for a table whose behaviors emit none. */
  readonly events?: RulesEvents;
  /** The indexing queue of a @searchable table (D155), woken after a command writes a row of this table; absent for any other table. */
  readonly searchQueue?: string;
  /** The table's @fenced counters (D119), in declaration order, with unquoted column names; absent for a table with none. */
  readonly fences?: readonly RulesFence[];
  /** The type as the core runs it. */
  readonly spec: CoreTypeSpec;
}

/** A database's layout document: each table that composes behaviors, by its type's name. */
export interface RulesLayout {
  /** The DB service name, for keying QUEUE_WAKES by "<database>/<queue>" (D145). */
  readonly database?: string;
  readonly types: Readonly<Record<string, RulesTable>>;
  /** The declaration files of the declarative behaviors (D103's step 5) the tables' uses name, each whole, which the adapter hands its core (RulesCore.declare) before it checks the layout's specs; absent for none. */
  readonly declarations?: readonly object[];
  /** Where the adapter answers the core's permissions read (D200): the database's identity tables; absent for a layout that names none, whose reads answer no subject. */
  readonly permissions?: RulesPermissions;
  /** The members of the database's version graphs, by type name, which a row read answers by entity key (#1037, readMember); absent for a database with no graph, or whose tables compose no Comments. */
  readonly members?: Readonly<Record<string, RulesMember>>;
  /** Every @tenantScoped SQL table and queue in the schema, so the behaviors store scopes every statement to the active tenant (#923). */
  readonly tenantTables?: readonly string[];
}

/**
 * Where a version graph's member type lives (#1037), each table and column
 * unquoted, as behaviorlayout.Member writes them: what the adapter reads to
 * tell whether an entity key names a live member, and the root whose
 * readers may name it.
 */
export interface RulesMember {
  /** The member type's name, as a ref block's schema names it. */
  readonly type: string;
  /** The member's table. */
  readonly table: string;
  /** The entity key, which every ref's row of the entity shares: its column, and its type, by which the adapter converts the core's key. */
  readonly key: RulesColumn;
  /** The column of the ref a row overrides the entity on. */
  readonly ref: string;
  /** The column that is true on a row that deletes the entity on its ref. */
  readonly tombstone: string;
  /** The column of the graph's root a row names. */
  readonly root: string;
  /** The root's type, which RulesHost.reaches is asked of. */
  readonly rootType: string;
  /** The root's table. */
  readonly rootTable: string;
  /** The root's key. */
  readonly rootKey: RulesColumn;
  /** The condition a live root meets, its deletedAt column NULL; absent for a root without deletedAt. */
  readonly rootLive?: RulesLive;
  /** The graph's ref table. */
  readonly refTable: string;
  /** Its key column. */
  readonly refKey: string;
  /** The column a discarded ref has set. */
  readonly refDiscarded: string;
}

/**
 * The identity tables a permissions read reads (D200), each table and
 * column unquoted, as behaviorlayout.Permissions writes them: the user
 * table and its key column, the credential's disabled and pending columns,
 * the role grants, and the roles' permissions.
 */
export interface RulesPermissions {
  readonly users: string;
  readonly user: RulesColumn;
  readonly credentials: string;
  readonly credentialUser: string;
  readonly disabledAt: string;
  readonly pendingAt: string;
  readonly grants: string;
  readonly grantUser: string;
  readonly grantRole: string;
  readonly roles: string;
  readonly roleKey: string;
  readonly rolePermissions: string;
  /**
   * The agents' definitions table (#625), its key column and the column of
   * the role each acts with, which names a row of roles by roleName: where
   * an Agent's permissions are read. Absent for a database with no agents.
   */
  readonly agents?: string;
  readonly agent?: RulesColumn;
  readonly agentRole?: string;
  readonly roleName?: string;
}

/** What a PermissionsLookup is asked: the subjects, and the Agents, whose permissions the core reads. */
export interface PermissionsLookupRequest {
  readonly subjects: readonly string[];
  readonly agents: readonly string[];
}

/**
 * Answers the permissions subjects hold now from outside the database
 * (#1097): what a host whose identity tables are not in the application's
 * schema gives the core's permissions read (D200), which an Approvals
 * requirement with recheckPermission makes of the subjects who signed
 * earlier. It resolves to each subject's, and each Agent's, permissions by
 * its id.
 *
 * It is asked when the core asks, each time, so a permission revoked since
 * a request began is no longer held: the adapter answers nothing from what
 * a request's caller held when it began. A host that means a recheck to
 * read such a snapshot answers from it here, and says so by doing it.
 *
 * It fails closed. A subject it leaves out, or names with what is no list,
 * holds none; so does every subject when it throws or resolves to what is
 * no object. Named, it answers in place of the layout's identity tables,
 * whose rows are never added to what it says.
 */
export type PermissionsLookup = (request: PermissionsLookupRequest) => Promise<Readonly<Record<string, readonly string[]>>> | Readonly<Record<string, readonly string[]>>;

// ---- The store ----

/** The SQL a store's statements are written in. */
export type RulesDialect = 'postgres' | 'sqlite';

/** One statement of a change set's apply: Postgres's $n or SQLite's ?n placeholders, as the store's dialect writes them. */
export interface RulesStatement {
  /** A write, or with check a condition: an SQL boolean expression, EXISTS (...) or NOT EXISTS (...). */
  readonly text: string;
  readonly values: readonly unknown[];
  /** The rows it must change; the unit is moved, and nothing of it applied, when it changes another number. Absent for any. */
  readonly expect?: number;
  /** text is a condition the unit holds to where it stands, in place of a write: the unit is moved, and nothing of it applied, when it is false. */
  readonly check?: boolean;
}

/** What the adapter reads and writes through: the caller's transaction (D103). */
export interface RulesStore {
  readonly dialect: RulesDialect;
  /**
   * How the store holds a lock a rule asks for: 'held', a lock its
   * transaction holds until it ends, taken before the reads it guards
   * (Postgres's advisory lock); or 'fenced', none, since its reads run
   * before the one unit that writes (SQLite's and D1's batch), so the
   * adapter puts first in that unit a check of each read made under a lock,
   * which moves the command when another changed what it read. Absent is
   * 'held'.
   */
  readonly locks?: 'held' | 'fenced';
  /** Runs a read in the caller's transaction and resolves to its rows, each by column. */
  query(text: string, values: readonly unknown[]): Promise<readonly Record<string, unknown>[]>;
  /** Runs statements as one unit in the caller's transaction, all of them or none: true when each changed the rows it expects and each check held, false, with none applied, when one did not. Rejects on a failure of the database. */
  apply(statements: readonly RulesStatement[]): Promise<boolean>;
  /** Takes a lock: one the caller's transaction holds until it ends, or none on a store whose locks are 'fenced'. */
  lock(key: string): Promise<void>;
}

export { tenantRulesStore, type RulesTenantResolution, type RulesTenantResolver } from './rules-tenant.js';

/**
 * A store over a Postgres connection in a transaction, the ORM's (OrmTx's
 * query, a PoolClient between BEGIN and COMMIT): apply runs in a savepoint
 * it rolls back to when a statement changes other than the rows it
 * expects or a check is false, and lock takes
 * pg_advisory_xact_lock(hashtextextended(key, 0)), which the transaction
 * holds until it ends.
 */
export function postgresRulesStore(queryable: OrmQueryable): RulesStore {
  const exec = (text: string, values: readonly unknown[] = []) => queryable.query({ text, values: [...values] });
  return {
    dialect: 'postgres',
    locks: 'held',
    async query(text, values) {
      return (await exec(text, values)).rows as Record<string, unknown>[];
    },
    async apply(statements) {
      if (statements.length === 0) return true;
      // A savepoint, so a moved row or a failed statement undoes the unit
      // and leaves the caller's transaction going on.
      await exec(`SAVEPOINT ${APPLY_SAVEPOINT}`);
      let applied = true;
      try {
        for (const statement of statements) {
          if (statement.check) {
            const { rows } = await exec(`SELECT (${statement.text}) AS held`, statement.values);
            if ((rows[0] as { held?: unknown } | undefined)?.held !== true) {
              applied = false;
              break;
            }
            continue;
          }
          const { rowCount } = await exec(statement.text, statement.values);
          if (statement.expect !== undefined && (rowCount ?? 0) !== statement.expect) {
            applied = false;
            break;
          }
        }
      } catch (error) {
        await undo(exec);
        throw error;
      }
      if (!applied) {
        await undo(exec);
        return false;
      }
      await exec(`RELEASE SAVEPOINT ${APPLY_SAVEPOINT}`);
      return true;
    },
    async lock(key) {
      await exec('SELECT pg_advisory_xact_lock(hashtextextended($1, 0))', [key]);
    },
  };
}

/** The savepoint postgresRulesStore applies a change set in, named apart from the ORM's nested transactions' sp_<depth>. */
const APPLY_SAVEPOINT = 'rules_apply';

/**
 * Collaborative's operations that merge an edit into a row's draft and may
 * commit it (#697, #1348). When the database refuses that commit, one runs
 * again and keeps the edit in the draft, with the reason.
 */
const COLLABORATIVE_MERGES: ReadonlySet<string> = new Set(['applyUpdate', 'editDocument', 'annotate', 'removeAnnotation', 'repointLinks']);

/** Rolls a unit back to its savepoint and releases it. A rollback that fails (a broken connection) is let go: the error that undid the unit is the one thrown. */
async function undo(exec: (text: string) => Promise<unknown>): Promise<void> {
  try {
    await exec(`ROLLBACK TO SAVEPOINT ${APPLY_SAVEPOINT}`);
    await exec(`RELEASE SAVEPOINT ${APPLY_SAVEPOINT}`);
  } catch {
    // The caller's transaction is lost either way; its own error says why.
  }
}

/** What sqliteRulesStore takes beside the database. */
export interface SqliteRulesStoreOptions {
  /**
   * How a value binds, as the store's caller stores it: the SQLite
   * repositories bind a Date as its RFC 3339 text and a list as its JSON
   * (sqliteOrmPool, D182). Absent, a value binds as it is, which D1 takes
   * only of its own types.
   */
  readonly bind?: (value: unknown) => SqlValue;
}

/**
 * A store over SQLite, D1's interface (a D1 binding, or openSqlite under
 * Bun): apply runs one batch, which D1 and openSqlite run atomically, with a
 * guard after each fenced statement that fails the batch when the
 * statement changed other than the rows it expects, and each check a guard
 * that fails it when the check is false. Its reads run outside the batch,
 * so it takes no lock: its locks are 'fenced', the adapter checking in the
 * batch each read made under one. The SQLite repositories run their
 * behaviors through it, on a file and on D1 (D182, D186), over a database
 * whose statements bind values as theirs do; a caller over a plain one
 * binds each value as options.bind says.
 */
export function sqliteRulesStore(db: SqlDatabase, options: SqliteRulesStoreOptions = {}): RulesStore {
  const bind = options.bind;
  const bound = (values: readonly unknown[]): SqlValue[] => (bind === undefined ? (values as SqlValue[]) : values.map(bind));
  return {
    dialect: 'sqlite',
    locks: 'fenced',
    async query(text, values) {
      return (await db.prepare(text).bind(...bound(values)).all()).results;
    },
    async apply(statements) {
      if (statements.length === 0) return true;
      const batch = [];
      for (const statement of statements) {
        if (statement.check) {
          const moved = `?${statement.values.length + 1}`;
          batch.push(db.prepare(`SELECT CASE WHEN (${statement.text}) THEN 1 ELSE json_extract('{}', ${moved}) END AS fenced`).bind(...bound(statement.values), SQLITE_MOVED));
          continue;
        }
        batch.push(db.prepare(statement.text).bind(...bound(statement.values)));
        if (statement.expect !== undefined) batch.push(db.prepare(SQLITE_FENCE).bind(statement.expect, SQLITE_MOVED));
      }
      try {
        await db.batch(batch);
        return true;
      } catch (error) {
        if (error instanceof Error && error.message.includes(SQLITE_MOVED)) return false;
        throw error;
      }
    },
    async lock() {
      // The batch holds a lock instead: execute checks in it each read
      // made under one (locks: 'fenced').
    },
  };
}

/**
 * The guard sqliteRulesStore puts after each fenced statement of a batch:
 * when the statement changed another number of rows than it expects (?1),
 * it raises SQLite's error for a malformed JSON path, ?2, which names the
 * fence, so the batch rolls back whole and the store reads the error as a
 * moved row. A check's guard raises the same error when the check is
 * false. D1 has no interactive transaction, so the batch is the unit.
 */
const SQLITE_FENCE = "SELECT CASE WHEN changes() = ?1 THEN 1 ELSE json_extract('{}', ?2) END AS fenced";
const SQLITE_MOVED = 'rules: a fenced row moved';

// ---- The host loop ----

/** How many times execute runs a command whose row moved before it refuses it as busy (D103). */
export const MAX_ATTEMPTS = 8;

/** How many runs of one attempt execute makes before it refuses a run still asking as internal, the core's MAX_ROUNDS. */
export const MAX_ROUNDS = 256;

/** What execute runs a command with. */
export interface RulesHost {
  readonly core: RulesCore;
  readonly layout: RulesLayout;
  readonly store: RulesStore;
  /** The time a command the wrappers build runs at, in epoch milliseconds; Date.now unless set. */
  readonly now?: () => number;
  /** The request id of a command the wrappers build, unique per command; crypto.randomUUID() unless set. */
  readonly request?: () => string;
  /**
   * Optional per-caller SQL WHERE filter restricting caller-scoped reads
   * (`ReadRequest.asCaller`: a linked read's, e.g., Rollups' read view, and
   * a row read's, e.g., a Comments ref block's row) of `type` to rows the
   * caller may read by the read table's `@audience` and row access rules.
   * Appends any bound parameters to `args` (with placeholders numbered from
   * `offset + 1`) and returns SQL boolean expressions to AND into `WHERE`.
   */
  readonly readFilter?: (type: string, args: unknown[], offset: number) => readonly string[];
  /**
   * As readFilter, for a read of what the caller may write
   * (`ReadRequest.write` beside `asCaller`, #1360): the rows a delete or a
   * restore of the caller's reaches. A host that sets a readFilter and no
   * writeFilter refuses such a read as internal, since it cannot tell a row
   * the caller may read from one it may write; a host with neither answers
   * every row.
   */
  readonly writeFilter?: (type: string, args: unknown[], offset: number) => readonly string[];
  /**
   * False sends no wake after a command (wakeQueues), for a host whose
   * queues no worker drains. The generated repositories set none, on
   * Postgres, SQLite and D1 alike, since a worker drains a D1 database's
   * queues on Workers too (D151, #702). Unset, the command wakes as the
   * module says.
   */
  readonly wakes?: boolean;
  /** Persist an accepted decision receipt inside the caller's transaction (#925). */
  readonly onReceipt?: (receipt: CoreDecisionReceipt) => Promise<void>;
  /** Persist a refused decision receipt in an independent audit transaction (#925). */
  readonly onRefusalReceipt?: (receipt: CoreDecisionReceipt) => Promise<void>;
  /**
   * Whether the caller the host's reads keep to reads the row of type whose
   * key, in its wire form, is key (#1037): what the adapter asks of a
   * version graph's root once an entity key named a live member of it
   * (readMember), so the member is read as its root is. The generated
   * repositories answer as the root's repository's reads do (D156). Absent
   * for a host with no caller to keep to, which reads every row: the
   * adapter run directly.
   */
  readonly reaches?: (type: string, key: string) => Promise<boolean>;
  /**
   * Answers the core's permissions read from outside the database (#1097),
   * in place of the layout's identity tables: OrmOptions.permissionsLookup
   * of the generated repositories. Absent, the layout's identity tables
   * answer, and a layout that names none holds every subject to none.
   */
  readonly permissionsLookup?: PermissionsLookup;
  /**
   * Told the messages of the behaviors' queues a command's unit left, once
   * the unit has applied and before the caller's transaction commits
   * (#1095): each deadline it armed, each event it emitted, and each row
   * it wrote of a table that keeps a change queue (queuedMessages). The
   * generated repositories collect them for OrmOptions.onBehaviorWake,
   * which reports them once the transaction has committed. Absent, nothing
   * is told.
   */
  readonly onQueued?: (messages: readonly QueuedBehaviorMessage[]) => void;
  /**
   * Told the signals a command emitted about its rows (D77's primitive 2, #697)
   * once its statements have applied. Callers publish them to open subscription
   * streams (SubscriptionHub) once the transaction commits and drop them on
   * rollback. Absent, signals are only returned on RulesResult.changes.signals.
   */
  readonly onSignals?: (signals: readonly CoreSignal[]) => void;
  /**
   * The host's formula evaluator and the caller it settles as (#1314,
   * ./rules-formulas): OrmOptions.formulas of the generated repositories.
   * With it a command whose unit leaves a row with a stale formula settles
   * the row's sources once the unit has applied, in the store's
   * transaction, so the write's caller reads the values; on a store with
   * no transaction of its own (D1) the settle is a second unit after the
   * write's. A settle the core refuses leaves the row stale, and the
   * write stands. Absent, a row's sources are the implementation's to
   * settle, as its named functions are.
   */
  readonly formulas?: FormulaSettling;
}

/** What an applied command came to. */
export interface RulesResult {
  /** The change set applied. */
  readonly changes: CoreChangeSet;
  /** What the command returns: an operation's result, null for the rest. */
  readonly result: unknown;
  /** The key of the command's row: a create's, the adapter's when the create named none; null for a define or publish check. */
  readonly key: string | null;
  /** How many times the command ran: 1 unless a row moved. */
  readonly attempts: number;
}

/** What execute takes beside the command. */
export interface ExecuteOptions {
  /**
   * The own fields of the command's own row as the store binds them, by
   * column: a repository's encoding of its input (a UUID's database form,
   * an Encrypted<T> envelope, the audit stamps), which a create's insert
   * and an update's set write in place of the change set's own values.
   * Absent, the change set's own values bind as they are.
   */
  readonly ownColumns?: Readonly<Record<string, unknown>>;
  /**
   * The columns a create's insert binds in a row of the command's type other
   * than the command's own, by column, as the store binds them: the
   * createdBy and updatedBy a repository stamps, on the rows an operation
   * makes (Tree's copy, #1360), beside the change set's own fields. Absent
   * for none.
   */
  readonly createdColumns?: Readonly<Record<string, unknown>>;
  /**
   * The columns an update of the command's own row sets to the database's
   * clock (stampNow), beside its own columns: the updatedAt a repository
   * stamps, which then comes from the clock its insert's default read,
   * whatever the host's says. A restore sets them when it writes an own
   * field of the row. Absent for none.
   */
  readonly nowColumns?: readonly string[];
  /**
   * The columns a delete of a row of the command's type sets in place of
   * deleting it, by column, as the store binds them: a soft-deletable
   * table's deletedAt and deletedBy, which the repository stamps. Every row
   * the command deletes takes them, the ones its own row takes along too
   * (#1360), so all of them hold one time. The update is fenced on the
   * version as the delete would be.
   */
  readonly softDelete?: Readonly<Record<string, unknown>>;
  /**
   * The columns a restore clears beside the layout's deletedAt, unquoted
   * (#1360): the deletedBy a repository's delete stamped, on every row the
   * command restores. Absent for none.
   */
  readonly restoreClears?: readonly string[];
  /**
   * The caller's preconditions (D16, D104), each use's entry by its use id,
   * which every run of the command presents to the core beside the
   * command's own, an entry here in place of the command's for the same
   * use: what a repository's write and operation pass on. The core refuses
   * them on a command that is no update, delete or operation, so none is
   * ever dropped. Absent or empty for none.
   */
  readonly preconditions?: Readonly<Record<string, unknown>>;
  /**
   * When set, fences an update or delete of the command's own row on that
   * `_version` (#679): execute throws RulesVersionConflictError when the live
   * row exists at another version, and the core's not_found refusal when no
   * live row holds the key.
   */
  readonly expectedVersion?: number;
}

/** Thrown by execute when ExecuteOptions.expectedVersion does not match the live row's _version (#679). */
export class RulesVersionConflictError extends Error {
  constructor(message = 'rules: version conflict') {
    super(message);
    this.name = 'RulesVersionConflictError';
  }
}

/**
 * Runs one command on a type of the layout to its outcome, in the store's
 * transaction: answers its reads, takes its locks, applies its change set
 * whole with each row fenced on its version, and runs it again from fresh
 * state when a row moved, up to MAX_ATTEMPTS times. Throws RulesRefusal for
 * the core's refusal, a busy one after the last attempt, and an internal
 * one for a kind it does not know or a type the layout lacks.
 *
 * A command with no request id gets one (the host's request, else
 * crypto.randomUUID()), kept for every run; a create with no id gets one
 * when its key is a UUID or a string, and is refused otherwise, since the
 * change set names every row it writes by its key. A create of a key the
 * table holds is refused as conflict, as the reference host refuses it.
 * A deadline command (a transcript's) runs only while its arming at its
 * time is a live message of the table's deadline queue, which the host
 * reads before each run, refusing it not_found when it is not, and
 * invalid_argument when it is not due at the command's time; its unit
 * spends that message (runDeadline runs a worker's).
 */
export async function execute(host: RulesHost, type: string, command: CoreCommand, options: ExecuteOptions = {}): Promise<RulesResult> {
  const run = await perform(host, type, command, options, { gone: false });
  if (!run.ran) throw internal(`${actionName(command.action)} of ${type} ran nothing (${run.why})`);
  return run.result;
}

/** A due deadline a host runs (D103): its row's key in the core's form, the use, the deadline's name, the time it was armed to fall due at and its payload. */
export interface CoreDeadline {
  readonly key: string;
  readonly useId: string;
  readonly name: string;
  readonly at: number;
  readonly payload: unknown;
}

/** A worker's claim of a deadline's message: the message's id and the claim's token. */
export interface DeadlineClaim {
  readonly id: string;
  readonly token: string;
}

/**
 * What running a due deadline came to: run, or nothing run because the
 * claim was lost, the row or the use is gone, or a guard vetoed the fire
 * and the claimed message was released, due again in VETOED_RETRY_SECONDS.
 */
export type DeadlineRun = { readonly ran: true; readonly result: RulesResult } | { readonly ran: false; readonly why: 'claim lost' | 'gone' | 'vetoed'; readonly refusal?: CoreRefusal };

/** How long a fire a guard vetoed waits before its released message falls due again, in seconds (D103). */
export const VETOED_RETRY_SECONDS = 60;

/** What runDeadline takes beside the deadline and the caller. */
export interface DeadlineOptions extends ExecuteOptions {
  /** The worker's claim of the deadline's message, which the unit that applies the change set spends; absent, the arming at the deadline's time is spent. */
  readonly claim?: DeadlineClaim;
}

/**
 * Runs a due deadline in the store's transaction, at max(now, at), spending
 * its claim in the unit that applies its change set (D103): the claim's
 * completion, after the row's fenced write and before the change set's own
 * deadline changes, so one the command arms again survives it. Whether the
 * deadline is still armed is the claim's to say, not the core's (D103): a
 * claim another command's re-arm or clear deleted, or one whose lease
 * expired and another worker holds, is lost, and nothing is applied. A
 * not_found of the core whose row or use is gone (the table holds no live
 * row of the key, or the layout no such use) spends the claim alone. With
 * a claim, a refusal vetoed (a guard holding the fire) releases the
 * claimed message, due again in VETOED_RETRY_SECONDS and counting no
 * attempt, so the deadline stays armed and its sub-table row pending, and
 * comes back while the guard vetoes it, as the engine's sweep tried it at
 * every run. Without a claim the arming at the deadline's time is read
 * before each run and spent by its key and time, and a veto is thrown. Any
 * other refusal is thrown, a not_found of something else a rule reached
 * among them.
 */
export async function runDeadline(host: RulesHost, type: string, deadline: CoreDeadline, caller: CoreCaller, options: DeadlineOptions = {}): Promise<DeadlineRun> {
  const action: CoreAction = { kind: 'deadline', key: deadline.key, useId: deadline.useId, name: deadline.name, at: deadline.at, payload: deadline.payload ?? null };
  const command: CoreCommand = { caller, now: Math.max((host.now ?? Date.now)(), deadline.at), action, request: (host.request ?? randomRequest)() };
  return perform(host, type, command, options, { claim: options.claim, gone: true });
}

/**
 * A message of a table's change queue as its trigger wrote it (D103): the
 * row's key, in its wire form or its column's (a UUID's base62 or
 * hyphenated text), what the write did (insert, update or delete), its
 * time in epoch milliseconds, which Postgres's BIGINT may hand over as
 * text, and the row's columns before and after it, each a JSON object by
 * column, or its text on SQLite, null or absent for none.
 */
export interface TableChange {
  readonly key: string;
  readonly write: string;
  readonly at: number | string;
  readonly before?: unknown;
  readonly after?: unknown;
}

/** What running a change came to (D103): run, or nothing run because the claim of its message was lost. */
export type ChangeRun = { readonly ran: true; readonly result: RulesResult } | { readonly ran: false; readonly why: 'claim lost' };

/** What runChange takes beside the change and the caller. */
export interface ChangeOptions extends ExecuteOptions {
  /** The worker's claim of the change's message, which the unit that applies the change set completes; absent, nothing is spent. */
  readonly claim?: DeadlineClaim;
}

/**
 * Runs a change of a row of a type, a message of the table's change queue,
 * through the core in the store's transaction, as caller (a behavior
 * worker's subject), at the host's time (D103): the core runs the uses of
 * the type that hear its writes on the row as it is now (Timers
 * reconciling its deadlines, Reactions' rules) and the listeners of the
 * types its relations point at (Reactions' allTerminal and anyTerminal),
 * and a row it finds gone purges its deadlines (Gone). The message is
 * converted as its trigger wrote it: the key as the key column reads, and
 * each image's columns by the layout to the row's own and owned fields as
 * a row read converts them. With a claim, the unit spends the claimed
 * message by its id and token after the row writes and before the
 * sub-table rows and deadlines, so a unit that did not apply because the
 * claim no longer holds its message runs nothing (claim lost), and one
 * that did not apply for a row that moved runs again, up to MAX_ATTEMPTS
 * times. Without one, nothing is spent. A refusal is thrown, nothing of it
 * applied: a worker's message then fails, as D68 retries it.
 *
 * A change that concerns more rows than one command judges (a row many
 * formulas look up, #1315) runs as several, each from where the one before
 * left off. With a claim, this runs one: its unit puts the message back,
 * ready and behind the ones that wait, with where it left off, and the
 * claim that takes it goes on. Without one, this runs them all, and the
 * result is the last's.
 */
export async function runChange(host: RulesHost, type: string, change: TableChange, caller: CoreCaller, options: ChangeOptions = {}): Promise<ChangeRun> {
  const table = tableOf(host.layout, type);
  const key = wireKeyOf(table, change.key);
  let row = rowChangeOf(table, host.store.dialect, key, change);
  for (;;) {
    const command: CoreCommand = { caller, now: (host.now ?? Date.now)(), action: { kind: 'change', key, change: row }, request: (host.request ?? randomRequest)() };
    const run = (await perform(host, type, command, options, { claim: options.claim, gone: false })) as ChangeRun;
    const resume = run.ran && options.claim === undefined ? resumeOf(run.result.result) : undefined;
    if (resume === undefined) return run;
    row = { ...row, resume };
  }
}

/** Where a change command's result says it left off; undefined for one that ran the write whole. */
function resumeOf(result: unknown): unknown {
  return typeof result === 'object' && result !== null ? ((result as { resume?: unknown }).resume ?? undefined) : undefined;
}

/**
 * How a deadline or a change command spends its message: by the worker's
 * claim of it, or a deadline's without one by the arming at its time,
 * which is read before each run; and whether a row or a use the core finds
 * gone spends a deadline's alone (runDeadline) or is a refusal (execute).
 */
interface Spending {
  readonly claim?: DeadlineClaim;
  readonly gone: boolean;
}

/**
 * The host loop of execute, runDeadline and runChange: runs the command to
 * its outcome and applies its change set whole, again from fresh state
 * when a fenced row moved, up to MAX_ATTEMPTS times. A deadline command's
 * unit spends its arming, and a claimed change's its message (spending);
 * a claim the unit could not spend that is no longer held is lost. A
 * claimed deadline the core refuses as vetoed releases its message.
 */
async function perform(host: RulesHost, type: string, command: CoreCommand, options: ExecuteOptions, spending: Spending): Promise<DeadlineRun> {
  const table = tableOf(host.layout, type);
  const refused = checked(host).get(type);
  if (refused) throw new RulesRefusal(refused);
  const run = prepared(host, table, command, options.preconditions);
  refuseOwnedWrites(table, run);
  if (options.expectedVersion !== undefined) {
    if (run.action.kind !== 'update' && run.action.kind !== 'delete' && run.action.kind !== 'restore') {
      throw internal('expectedVersion check is only supported on update, delete and restore commands');
    }
    if (table.version === '') {
      throw internal(`expectedVersion check requires a version column on ${type}`);
    }
  }
  const deadline = run.action.kind === 'deadline' ? run.action : undefined;
  // The queue table a claim's message is in: the deadline queue for a
  // deadline, the change queue for a change.
  const queue = spending.claim === undefined ? undefined : deadline !== undefined ? deadlinesOf(table).table : run.action.kind === 'change' ? changesOf(table).table : undefined;
  const claimedSpend = queue !== undefined && spending.claim !== undefined ? claimSpend(host, queue, spending.claim) : undefined;
  for (let attempt = 1; attempt <= MAX_ATTEMPTS; attempt++) {
    const spend = deadline !== undefined && spending.claim === undefined ? await readDeadlineSpend(host, table, run, deadline) : claimedSpend;
    let settled: Awaited<ReturnType<typeof settle>>;
    try {
      settled = await settle(host, table.spec, run, options.expectedVersion);
    } catch (error) {
      if (error instanceof RulesRefusal && host.onRefusalReceipt) {
        const rec = extractRefusalReceipt(error.refusal);
        if (rec) await host.onRefusalReceipt(rec);
      }
      if (deadline !== undefined && spending.claim !== undefined && error instanceof RulesRefusal && error.refusal.code === 'vetoed') {
        // A guard holds the fire: the message goes back, due again a
        // while on, its attempt not counted, and the deadline stays armed.
        if (await host.store.apply([releaseOf(host, table, spending.claim)])) return { ran: false, why: 'vetoed', refusal: error.refusal };
        return { ran: false, why: 'claim lost' };
      }
      if (isDatabaseBusyError(error)) throw new RulesRefusal(busyRefusal(type, run, attempt), { cause: error });
      if (deadline === undefined || spend === undefined || !spending.gone || !(error instanceof RulesRefusal) || error.refusal.code !== 'not_found') throw error;
      if (!(await deadlineGone(host, table, deadline))) throw error;
      // The row or the use is gone: its arming is spent alone.
      if (await host.store.apply([spend])) return { ran: false, why: 'gone', refusal: error.refusal };
      if (spending.claim !== undefined) return { ran: false, why: 'claim lost' };
      continue;
    }
    const { changes, reads, captures } = settled;
    // A change another command goes on with keeps its message, which goes
    // back behind the ones that wait (#1315).
    const resume = run.action.kind === 'change' && spending.claim !== undefined ? resumeOf(changes.result) : undefined;
    const spent = resume !== undefined && spending.claim !== undefined ? restOf(host, table, spending.claim, resume) : spend;
    const statements = [...fencesOf(host, reads, captures), ...(await statementsOf(host, type, run, changes, options, spent))];
    let applied: boolean;
    try {
      applied = await host.store.apply(statements);
    } catch (error) {
      if (isDatabaseBusyError(error)) throw new RulesRefusal(busyRefusal(type, run, attempt), { cause: error });
      if (isDatabaseConstraintError(error) && run.action.kind === 'operation') {
        const opAction = run.action;
        const use = table.uses.find(u => u.id === opAction.useId);
        if (use?.behavior === 'Collaborative') {
          const reasonMessage = error instanceof Error ? error.message : String(error);
          if (COLLABORATIVE_MERGES.has(opAction.operation)) {
            const rawParams = (opAction.params ?? {}) as Record<string, unknown>;
            if (rawParams._deferCommitReason === undefined) {
              const deferredCommand: CoreCommand = {
                ...command,
                action: {
                  ...opAction,
                  params: {
                    ...rawParams,
                    _deferCommitReason: { code: 'db_constraint', message: reasonMessage },
                  },
                },
              };
              return perform(host, type, deferredCommand, options, spending);
            }
          } else if (opAction.operation === 'commit') {
            throw new RulesRefusal({
              code: 'vetoed',
              status: 422,
              class: 'RuleError',
              message: `merged draft failed database constraint: ${reasonMessage}`,
              details: {
                useId: opAction.useId,
                behavior: 'Collaborative',
                vetoCode: 'invalid_draft',
                vetoDetails: { reasons: [{ code: 'db_constraint', message: reasonMessage }] },
              },
            });
          }
        }
      }
      throw error;
    }
    if (applied) {
      if (host.onReceipt && changes.receipts) {
        for (const rec of changes.receipts) {
          await host.onReceipt(rec);
        }
      }
      if (host.onQueued) {
        const queued = queuedMessages(host.layout, changes);
        if (queued.length > 0) host.onQueued(queued);
      }
      if (host.onSignals && changes.signals && changes.signals.length > 0) {
        host.onSignals(changes.signals);
      }
      wakeQueues(host, changes);
      if (host.formulas !== undefined) await settleStale(host, host.formulas, type, run, changes, reads);
      return { ran: true, result: { changes, result: changes.result ?? null, key: keyOfCommand(run), attempts: attempt } };
    }
    if (queue !== undefined && spending.claim !== undefined && !(await claimHeld(host, queue, spending.claim))) return { ran: false, why: 'claim lost' };
  }
  throw new RulesRefusal(busyRefusal(type, run, MAX_ATTEMPTS));
}

/**
 * Settles the sources of the rows an applied command left with a stale
 * formula (#1314), as the host's settling caller, through execute on the
 * same store: the transaction of the command's write. The settle's own
 * commands run on a host with no evaluator, so they settle nothing more.
 */
async function settleStale(host: RulesHost, formulas: FormulaSettling, type: string, command: CoreCommand, changes: CoreChangeSet, reads: readonly CoreAnswered[]): Promise<void> {
  const rows = staleFormulaRows(host.layout, { type, key: keyOfCommand(command) }, changes, reads);
  if (rows.length === 0) return;
  const { formulas: _settling, ...alone } = host;
  await settleFormulas(formulas, host.layout, rows, command.now, (rowType, asked, options) => execute(alone, rowType, asked, options), error => error instanceof RulesRefusal);
}

/** The SQLSTATEs of another transaction's keeping this one from the database, as the Go and Rust adapters take them: a serialization failure, a deadlock, a lock or statement timeout. */
const BUSY_STATES: ReadonlySet<unknown> = new Set(['40001', '40P01', '55P03', '57014']);

/**
 * Whether another transaction kept a command from Postgres (#1360): it is
 * refused as busy, whose cause is the database's error, which a batch runs
 * its transaction again for.
 */
function isDatabaseBusyError(error: unknown): boolean {
  return typeof error === 'object' && error !== null && BUSY_STATES.has((error as { code?: unknown }).code);
}

/** Returns true when an error raised by SQL apply is a database constraint violation (UNIQUE, FK, CHECK, NOT NULL, EXCLUSION) across Postgres and SQLite. */
function isDatabaseConstraintError(error: unknown): boolean {
  if (!error || typeof error !== 'object') return false;
  const code = (error as { code?: unknown }).code;
  if (typeof code === 'string') {
    // Class 23, integrity constraint violation, whole, as the Go and Rust adapters take it.
    if (/^23[0-9A-Z]{3}$/.test(code)) return true;
    if (code.startsWith('SQLITE_CONSTRAINT')) return true;
  }
  // node:sqlite says SQLite's code as a number, whose low byte is SQLITE_CONSTRAINT in every kind of one.
  const { errcode } = error as { errcode?: unknown };
  if (typeof errcode === 'number' && (errcode & 0xff) === 19) return true;
  const message = error instanceof Error ? error.message : String((error as { message?: unknown }).message ?? '');
  return (
    message.includes('SQLITE_CONSTRAINT') ||
    message.includes('UNIQUE constraint failed') ||
    message.includes('FOREIGN KEY constraint failed') ||
    message.includes('CHECK constraint failed') ||
    message.includes('NOT NULL constraint failed') ||
    message.includes('duplicate key value violates unique constraint') ||
    message.includes('violates check constraint') ||
    message.includes('violates foreign key constraint') ||
    message.includes('violates not-null constraint')
  );
}

/**
 * The messages of the behaviors' queues a command's unit left (#1095), read
 * from the change set its statements were written from: each deadline it
 * armed, on its table's deadline queue, due at the time its message's
 * due_at holds (deadlineStatements); each event, on its table's event
 * queue, due when written (eventStatement); and each row it wrote, on its
 * table's change queue, whose trigger writes the message, due when
 * written: every row a delete or a restore took along among them. A row
 * found gone is no write, a purge is of a row whose delete was heard
 * already (#1360), and a deadline cleared arms nothing. A table that keeps no such queue leaves none. The change
 * trigger writes no message for an update of no column it hears, so a
 * change may be named here that left none: a wake that finds nothing.
 */
export function queuedMessages(layout: RulesLayout, changes: CoreChangeSet): QueuedBehaviorMessage[] {
  const out: QueuedBehaviorMessage[] = [];
  for (const change of changes.deadlines ?? []) {
    if (change.kind !== 'arm') continue;
    const queue = layout.types[change.row.type]?.deadlines;
    if (queue !== undefined) out.push({ queue: queue.table, name: queue.queue, kind: 'deadlines', dueAt: change.at });
  }
  for (const event of changes.events ?? []) {
    const queue = layout.types[event.row.type]?.events;
    if (queue !== undefined) out.push({ queue: queue.table, name: queue.queue, kind: 'events' });
  }
  for (const row of changes.rows ?? []) {
    if (row.kind === 'gone' || row.kind === 'purge') continue;
    const queue = layout.types[row.type]?.changes;
    if (queue !== undefined) out.push({ queue: queue.table, name: queue.queue, kind: 'changes' });
  }
  return out;
}

/**
 * Tells the process's queue waker of what a command's unit left a behavior
 * worker (D145, D151): each event, on its table's event queue, due at
 * once; each deadline it armed, on its table's deadline queue, due at its
 * time; and each row it wrote, on its table's change queue, due at once,
 * whose trigger writes the message, and on its search queue, a purge on
 * the search queue alone (#1360), each queue once. A worker in drain
 * mode starts, and one whose platform drains at a Cron Trigger's firings
 * starts a run that waits for one due before the next firing, so an
 * urgent deadline, an event or a Reaction does not wait for its tick. The
 * wakes are sent once the statements have run, before the caller's
 * transaction commits, as an enqueue's are (D145): the run's drain waits a
 * while for what falls due, and the next firing finds what it missed. A
 * host with no waker sends nothing, a host whose wakes is false sends none,
 * and a wake never fails the command.
 */
function wakeQueues(host: RulesHost, changes: CoreChangeSet): void {
  if (host.wakes === false) return;
  const database = host.layout.database;
  for (const event of changes.events ?? []) {
    const queue = host.layout.types[event.row.type]?.events?.queue;
    if (queue !== undefined) wakeAfterEnqueue(queueWakeKey(database, queue));
  }
  for (const change of changes.deadlines ?? []) {
    if (change.kind !== 'arm') continue;
    const queue = host.layout.types[change.row.type]?.deadlines?.queue;
    if (queue !== undefined) wakeAfterEnqueue(queueWakeKey(database, queue), change.at);
  }
  const written = new Set<string>();
  const wakeWritten = (queue: string | undefined): void => {
    if (queue === undefined) return;
    const key = queueWakeKey(database, queue);
    if (written.has(key)) return;
    written.add(key);
    wakeAfterEnqueue(key);
  };
  for (const row of changes.rows ?? []) {
    if (row.kind === 'gone') continue;
    const table = host.layout.types[row.type];
    if (row.kind !== 'purge') wakeWritten(table?.changes?.queue);
    wakeWritten(table?.searchQueue);
  }
  for (const write of changes.subRows ?? []) {
    const table = host.layout.types[write.row.type];
    const use = table?.uses.find(u => u.id === write.useId);
    const sub = use?.tables?.find(t => t.name === write.table);
    wakeWritten(sub?.searchQueue);
  }
}

/**
 * Whether a deadline command's row or use is gone: the layout lists no
 * such use of the table, or the table holds no live row of the key, nor,
 * for a deadline that purges (#1360), a soft-deleted one. A not_found the
 * core gave while both are there is of something a rule reached, which the
 * run refuses rather than spends.
 */
async function deadlineGone(host: RulesHost, table: RulesTable, deadline: Extract<CoreAction, { kind: 'deadline' }>): Promise<boolean> {
  const use = table.uses.find(u => u.id === deadline.useId);
  if (use === undefined) return true;
  if ((await readRow(host, table.type, deadline.key)) !== null) return false;
  const purges = host.core.declarations?.().find(known => known.name === use.behavior)?.purges ?? [];
  return !purges.includes(deadline.name) || (await readRow(host, table.type, deadline.key, { deleted: true })) === null;
}

/** The deadline queue of a table, or an internal refusal for a table whose layout keeps none. */
function deadlinesOf(table: RulesTable): RulesDeadlines {
  if (table.deadlines === undefined) throw internal(`${table.type} keeps no deadline queue in the behaviors' layout, and a change set arms or runs a deadline of it`);
  return table.deadlines;
}

/** The change queue of a table, or an internal refusal for a table whose layout keeps none. */
function changesOf(table: RulesTable): RulesChanges {
  if (table.changes === undefined) throw internal(`${table.type} keeps no change queue in the behaviors' layout, and a worker's claim runs a change of it`);
  return table.changes;
}

/** The event queue of a table, or an internal refusal for a table whose layout keeps none. */
function eventsOf(table: RulesTable): RulesEvents {
  if (table.events === undefined) throw internal(`${table.type} keeps no event queue in the behaviors' layout, and a worker's claim spends an event of it`);
  return table.events;
}

/** The condition on a deadline message that it is live: ready, or claimed by a worker that has not completed it. */
const LIVE_MESSAGE = `"state" IN ('ready', 'claimed')`;

/**
 * A deadline without a claim must still have the same due time and
 * payload. Spend the message by its id so a replacement during the
 * command moves the entire unit, even if the due time stays the same.
 */
async function readDeadlineSpend(host: RulesHost, table: RulesTable, command: CoreCommand, deadline: Extract<CoreAction, { kind: 'deadline' }>): Promise<RulesStatement> {
  const q = deadlinesOf(table);
  const dialect = host.store.dialect;
  const p = (n: number) => placeholder(dialect, n);
  const text = `SELECT ${quote(q.at)}, ${quote(q.payload)}, "id" FROM ${quote(q.table)} WHERE ${quote(q.rowKey)} = ${p(1)} AND ${quote(q.use)} = ${p(2)} AND ${quote(q.name)} = ${p(3)} AND ${LIVE_MESSAGE}`;
  const rows = await host.store.query(text, [keyValue(table, deadline.key), deadline.useId, deadline.name]);
  const where = `${deadline.useId}.${deadline.name}`;
  const armed = rows.find(row => Number(row[q.at]) === deadline.at && canonicalJson(payloadOf(dialect, row[q.payload])) === canonicalJson(deadline.payload ?? null));
  if (!armed) {
    throw new RulesRefusal({ code: 'not_found', status: 404, class: 'EngineError', message: `${table.type} ${deadline.key} has no deadline ${where} armed at ${deadline.at}` });
  }
  if (deadline.at > command.now) {
    throw new RulesRefusal({ code: 'invalid_argument', status: 400, class: 'EngineError', message: `deadline ${where} of ${table.type} ${deadline.key} falls due at ${deadline.at}, after ${command.now}` });
  }
  return {
    text: `DELETE FROM ${quote(q.table)} WHERE "id" = ${dialect === 'postgres' ? '$1::uuid' : '?1'} AND ${LIVE_MESSAGE}`,
    values: [armed.id],
    expect: 1,
  };
}

/** The condition that a message is the one a claim, $1 its id and $2 its token, holds. */
function claimed(dialect: RulesDialect): string {
  return dialect === 'postgres' ? `"id" = $1::uuid AND "claim_token" = $2::uuid AND "state" = 'claimed'` : `"id" = ?1 AND "claim_token" = ?2 AND "state" = 'claimed'`;
}

/** The statement a unit spends a claimed message of a queue table with: its delete by the claim's id and token, which must delete one. */
function claimSpend(host: RulesHost, queue: string, claim: DeadlineClaim): RulesStatement {
  return { text: `DELETE FROM ${quote(queue)} WHERE ${claimed(host.store.dialect)}`, values: [claim.id, claim.token], expect: 1 };
}

/**
 * The statement that releases a claimed deadline message whose fire a
 * guard vetoed (D103): ready again, due VETOED_RETRY_SECONDS on by the
 * database's clock, the claim's attempt not counted, as D80's release
 * counts none; it must change one message, the claim's.
 */
function releaseOf(host: RulesHost, table: RulesTable, claim: DeadlineClaim): RulesStatement {
  const q = deadlinesOf(table);
  const text =
    host.store.dialect === 'postgres'
      ? `UPDATE ${quote(q.table)} SET "state" = 'ready', "attempts" = GREATEST("attempts" - 1, 0), "claim_token" = NULL, "claim_expires_at" = NULL, "due_at" = now() + make_interval(secs => $3), "updated_at" = now() WHERE ${claimed('postgres')}`
      : `UPDATE ${quote(q.table)} SET "state" = 'ready', "attempts" = MAX("attempts" - 1, 0), "claim_token" = NULL, "claim_expires_at" = NULL, "due_at" = strftime('%Y-%m-%dT%H:%M:%fZ', 'now', '+' || (?3) || ' seconds'), "updated_at" = strftime('%Y-%m-%dT%H:%M:%fZ', 'now') WHERE ${claimed('sqlite')}`;
  return { text, values: [claim.id, claim.token, VETOED_RETRY_SECONDS], expect: 1 };
}

/** The member of a change message's images that says where the command that ran it before left off: no column has the name. */
const REST = '$resume';

/**
 * The statement that puts back a claimed change message whose command left
 * some of the rows it concerns (#1315): ready again and due now, behind the
 * messages that wait, its attempts counted anew, its claim gone, and where
 * the command left off in its images; it must change one message, the
 * claim's.
 */
function restOf(host: RulesHost, table: RulesTable, claim: DeadlineClaim, resume: unknown): RulesStatement {
  const q = changesOf(table);
  const [before, after] = [quote(q.before), quote(q.after)];
  const text =
    host.store.dialect === 'postgres'
      ? `UPDATE ${quote(q.table)} SET "state" = 'ready', "attempts" = 0, "claim_token" = NULL, "claim_expires_at" = NULL, "due_at" = now(), "updated_at" = now(), ${before} = jsonb_set(${before}, '{${REST}}', $3::text::jsonb), ${after} = jsonb_set(${after}, '{${REST}}', $3::text::jsonb) WHERE ${claimed('postgres')}`
      : `UPDATE ${quote(q.table)} SET "state" = 'ready', "attempts" = 0, "claim_token" = NULL, "claim_expires_at" = NULL, "due_at" = strftime('%Y-%m-%dT%H:%M:%fZ', 'now'), "updated_at" = strftime('%Y-%m-%dT%H:%M:%fZ', 'now'), ${before} = json_set(${before}, '$."${REST}"', json(?3)), ${after} = json_set(${after}, '$."${REST}"', json(?3)) WHERE ${claimed('sqlite')}`;
  return { text, values: [claim.id, claim.token, JSON.stringify(resume)], expect: 1 };
}

/** Whether the claim still holds its message in the queue table: what a unit that did not apply is read after, to tell a moved row from a lost claim. */
async function claimHeld(host: RulesHost, queue: string, claim: DeadlineClaim): Promise<boolean> {
  const rows = await host.store.query(`SELECT 1 FROM ${quote(queue)} WHERE ${claimed(host.store.dialect)}`, [claim.id, claim.token]);
  return rows.length > 0;
}

/** Runs an operation of a use on a row and resolves to its result; options.preconditions are the caller's (D104). */
export async function runOperation(host: RulesHost, type: string, key: string, useId: string, operation: string, params: unknown, caller: CoreCaller, options?: ExecuteOptions): Promise<unknown> {
  const command = commandOf(host, caller, { kind: 'operation', key, useId, operation, params: params ?? {} });
  return (await execute(host, type, command, options)).result;
}

/**
 * Runs an operation of a use on the table as a whole (D104), a command
 * without a row, and resolves to its result: one a declaration's scope
 * schema gives, which reads rows through the read across a table and the
 * linked and holding reads, and writes them only through its calls on each,
 * each held to its version. A read-only one applies nothing; a writing one
 * whose calls wrote no row applies nothing either. Null or absent params
 * are {}. The core refuses options.preconditions on it, as on any command
 * that names no row.
 */
export async function runTableOperation(host: RulesHost, type: string, useId: string, operation: string, params: unknown, caller: CoreCaller, options?: ExecuteOptions): Promise<unknown> {
  const command = commandOf(host, caller, { kind: 'tableOperation', useId, operation, params: params ?? {} });
  return (await execute(host, type, command, options)).result;
}

/** What a create through the core takes beside its own fields. */
export interface CreateOptions extends ExecuteOptions {
  /** The key to write, in its wire form; absent, one the adapter makes (execute). */
  readonly id?: string;
  /** Each use's create parameters, by use id. */
  readonly params?: Readonly<Record<string, unknown>>;
}

/** Creates a row through the core, its uses' initializers, validation and guards run, and resolves to its key. */
export async function runCreate(host: RulesHost, type: string, own: Readonly<Record<string, unknown>>, caller: CoreCaller, options: CreateOptions = {}): Promise<string> {
  const command = commandOf(host, caller, { kind: 'create', id: options.id ?? null, own, params: options.params ?? {} });
  const result = await execute(host, type, command, options);
  return result.key!;
}

/** What an update through the core takes beside its merge patch. */
export interface UpdateOptions extends ExecuteOptions {
  /** Concurrent-safe list deltas, by own field name (#814): each entry's additions, removals and optional length ceiling are resolved by the core against the live row inside the optimistic-concurrency retry loop. */
  readonly listOps?: Readonly<Record<string, RuleListOp>>;
}

/** Updates a row's own fields through the core with a merge patch (and optional concurrent-safe list deltas via options.listOps); a patch or list op that names an owned field is refused (invalid_instance). options.preconditions are the caller's (D104). */
export async function runUpdate(host: RulesHost, type: string, key: string, patch: Readonly<Record<string, unknown>>, caller: CoreCaller, options?: UpdateOptions): Promise<void> {
  const listOps = options?.listOps;
  const action: CoreAction = listOps !== undefined && Object.keys(listOps).length > 0 ? { kind: 'update', key, patch, listOps } : { kind: 'update', key, patch };
  await execute(host, type, commandOf(host, caller, action), options);
}

/** Deletes a row through the core, with the rows its uses take along (#1360), their guards run; options.softDelete stamps each deleted in place of deleting it, and options.preconditions are the caller's (D104). */
export async function runDelete(host: RulesHost, type: string, key: string, caller: CoreCaller, options?: ExecuteOptions): Promise<void> {
  await execute(host, type, commandOf(host, caller, { kind: 'delete', key }), options);
}

/** What a restore through the core takes beside its merge patch (#1360). */
export interface RestoreOptions extends ExecuteOptions {
  /** Own fields to set with it, a merge patch as an update's: the row's new parent, when its own is not live. Absent for none. */
  readonly patch?: Readonly<Record<string, unknown>>;
}

/**
 * Restores a soft-deleted row through the core (#1360), with the rows its
 * uses bring back along with it, their guards run: each has the layout's
 * deletedAt and options.restoreClears cleared, and the command's own row
 * takes options.patch. A key that holds no soft-deleted row, a live row's
 * among them, is refused as not_found. options.preconditions are the
 * caller's (D104).
 */
export async function runRestore(host: RulesHost, type: string, key: string, caller: CoreCaller, options: RestoreOptions = {}): Promise<void> {
  const { patch, ...rest } = options;
  const action: CoreAction = patch !== undefined && Object.keys(patch).length > 0 ? { kind: 'restore', key, patch } : { kind: 'restore', key };
  await execute(host, type, commandOf(host, caller, action), rest);
}

/** A row's owned fields, by use id and then declared name, as the core gives them. */
export type CoreOwned = Readonly<Record<string, Readonly<Record<string, unknown>>>>;

/**
 * Runs a create of a row through the core to its change set and applies
 * nothing: its uses' create parameters, validation, guards and
 * initializers run, its reads are answered and its locks taken as execute
 * answers and takes them, and it resolves to the owned fields the change
 * set gives the row, or throws the core's refusal. An upsert's insert binds
 * them (./orm), so the row it inserts holds what a create would have given
 * it, in the caller's transaction, which holds the locks. A create with no
 * id runs with none, the key being the insert's to make. A change set that
 * writes anything but the one row, or that reads under a lock a store
 * fences (only its unit could check them), refuses the create as internal.
 */
export async function prepareCreate(host: RulesHost, type: string, own: Readonly<Record<string, unknown>>, caller: CoreCaller, options: { readonly id?: string; readonly params?: Readonly<Record<string, unknown>> } = {}): Promise<CoreOwned> {
  const table = tableOf(host.layout, type);
  const refused = checked(host).get(type);
  if (refused) throw new RulesRefusal(refused);
  const command = commandOf(host, caller, { kind: 'create', id: options.id ?? null, own, params: options.params ?? {} });
  refuseOwnedWrites(table, command);
  const { changes, reads, captures } = await settle(host, table.spec, command);
  const [write, ...more] = changes.rows ?? [];
  const alone = write !== undefined && write.kind === 'create' && write.type === type && more.length === 0;
  if (!alone || (changes.subRows ?? []).length > 0 || (changes.sharedRows ?? []).length > 0 || (changes.events ?? []).length > 0 || (changes.deadlines ?? []).length > 0) {
    throw internal(`an upsert of ${type} inserts the row a create of the core gives it, and that create writes more than the row; create the row with a create of its own`);
  }
  if (fencesOf(host, reads, captures).length > 0) {
    throw internal(`an upsert of ${type} binds what a create of the core gives the row, and that create reads under a lock this store holds only in a unit of its own; create the row with a create of its own`);
  }
  return write.owned ?? {};
}

/** Which rows a read of the core's keeps to: those the host's caller may read (asCaller), or with write may write, and with deleted the soft-deleted ones in place of the live (#1360). */
export interface RowReach {
  readonly asCaller?: boolean;
  readonly write?: boolean;
  readonly deleted?: boolean;
}

/**
 * The conditions that keep a read to the rows the host's caller may read,
 * or with write may write (#1360), their binds appended to values; none for
 * a read the core makes for itself, and for a host with no filter. A read
 * to write that names no caller is a defect, and one of a host that filters
 * its reads and not its writes is refused, since answering it by the read
 * filter would let a delete take rows its caller may only read.
 */
function callerConditions(host: RulesHost, type: string, values: unknown[], reach: RowReach): readonly string[] {
  if (reach.asCaller !== true) {
    if (reach.write === true) throw internal(`a read of ${type} to write names no caller to write as (#1360)`);
    return [];
  }
  if (reach.write !== true) return host.readFilter?.(type, values, values.length) ?? [];
  if (host.writeFilter !== undefined) return host.writeFilter(type, values, values.length);
  if (host.readFilter !== undefined) throw internal(`the host filters what its caller reads of ${type} and gives no writeFilter for what it writes (#1360)`);
  return [];
}

/**
 * Reads a row of a type by its key as the core reads it: its own fields, the audit fields the layout names among them (D104), and its owned fields, each column with no value absent, and its version; null when the table has no such row, or none that is live.
 *
 * With asCaller (a row read's `asCaller`, e.g., a Comments ref block's row)
 * the row is one the host's caller may read: the host's readFilter keeps
 * the read to it, and a row it does not keep is null, as a key no row
 * holds is. A host with no readFilter reads every row. With write beside
 * it, the row is one the caller may write (writeFilter, #1360). With
 * deleted, the row is a soft-deleted one in place of a live one, and null
 * for a table that keeps none.
 */
export async function readRow(host: RulesHost, type: string, key: string, only: RowReach | boolean = false): Promise<CoreRow | null> {
  const table = tableOf(host.layout, type);
  const reach: RowReach = typeof only === 'boolean' ? { asCaller: only } : only;
  if (reach.deleted === true && table.live === undefined) return null;
  const values: unknown[] = [keyValue(table, key)];
  let where = `${quote(table.key.column)} = ${placeholder(host.store.dialect, 1)}${reach.deleted === true ? softDeleted(table) : live(table)}`;
  for (const condition of callerConditions(host, table.type, values, reach)) where += ` AND (${condition})`;
  const text = `SELECT ${rowList(table)} FROM ${quote(table.table)} WHERE ${where}`;
  const rows = await host.store.query(text, values);
  const row = rows[0];
  return row === undefined ? null : rowFrom(table, row, host.store.dialect);
}

/**
 * Reads whether key, an entity key, names a live member of a version graph
 * that the host's caller may read (#1037), as the core reads a row: a row
 * with no fields, at version 0, when it does, and null when it does not,
 * or type is no member of the layout's.
 *
 * A member is live when a ref of the graph that is not discarded holds a
 * row of the entity that is no tombstone, and the root that row names is a
 * live row: one statement, the same on both dialects, which reads each such
 * root's key. An entity deleted on one ref and standing on another is
 * live; one whose only rows are tombstones, or on discarded refs, or under
 * a root that is gone or soft-deleted, is not, and neither is a key of
 * another shape, a member's row id among them.
 *
 * The member is its root's to read: with host.reaches, the caller must
 * read one of those roots, as the root's own reads would have it. A host
 * with none reads every row, so the member's being live is all that is
 * asked. Either way the answer is a row or none, and never says why.
 */
export async function readMember(host: RulesHost, type: string, key: string): Promise<CoreRow | null> {
  const member = host.layout.members?.[type];
  if (member === undefined) return null;
  const uuid = UUID_TYPES.has(member.key.type);
  // A key that is no value of the entity key's type names nothing.
  if (uuid && uuidValue(key) === undefined) return null;
  const rootKey = quote(member.rootKey.column);
  const text =
    `SELECT DISTINCT r.${rootKey} AS root FROM ${quote(member.table)} AS m` +
    ` JOIN ${quote(member.refTable)} AS f ON f.${quote(member.refKey)} = m.${quote(member.ref)} AND f.${quote(member.refDiscarded)} IS NULL` +
    ` JOIN ${quote(member.rootTable)} AS r ON r.${rootKey} = m.${quote(member.root)}${member.rootLive ? ` AND r.${quote(member.rootLive.column)} IS NULL` : ''}` +
    ` WHERE m.${quote(member.key.column)} = ${placeholder(host.store.dialect, 1)} AND NOT m.${quote(member.tombstone)} ORDER BY 1`;
  const rows = await host.store.query(text, [uuid ? uuidToDb(key) : key]);
  for (const row of rows) {
    if (host.reaches === undefined) return MEMBER_ROW;
    const root = UUID_TYPES.has(member.rootKey.type) ? uuidFromDb(String(row.root)) : String(row.root);
    if (await host.reaches(member.rootType, root)) return MEMBER_ROW;
  }
  return null;
}

/** The row a live member reads as (readMember): no field of its own, since a ref's row of it is one of several, and no version. */
const MEMBER_ROW: CoreRow = { own: {}, owned: {}, version: 0 };

/**
 * The select list of a row read: each own column, each audit column and
 * each owned column, in that order, under an alias of its place, so no two
 * columns' names meet in the row and none needs its case kept, and the
 * version.
 */
function rowList(table: RulesTable): string {
  const selected = [...ownRead(table), ...table.uses.flatMap(use => use.fields)];
  // A table the layout holds read-only, which composes no behavior and a
  // use reads (D152), has no version column; its rows read at 0.
  const version = table.version === '' ? '0' : quote(table.version);
  return [...selected.map((column, i) => `${quote(column.column)} AS c${i}`), `${version} AS v`].join(', ');
}

/**
 * The sets that move a row's version on with a write, the core's own: none
 * for a table the layout holds read-only (D152), which composes no behavior
 * and has no version column, whose repository's write runs through the core
 * all the same and writes its own fields alone.
 */
function versionMoves(table: RulesTable): string[] {
  return table.version === '' ? [] : [`${quote(table.version)} = ${quote(table.version)} + 1`];
}

/**
 * The SET assignments that advance @fenced counters on a row update or soft
 * delete (D119): each fence covering an assigned column, or any update when
 * covers is empty and hasSets is true, unless the write assigns the fence
 * column itself.
 */
function fenceMoves(fences: readonly RulesFence[] | undefined, assigned: ReadonlySet<string>, hasSets: boolean): string[] {
  return fencesMoved(fences, assigned, hasSets).map(column => `${quote(column)} = ${quote(column)} + 1`);
}

/** The columns of the fences a write moves, as fenceMoves sets them. */
function fencesMoved(fences: readonly RulesFence[] | undefined, assigned: ReadonlySet<string>, hasSets: boolean): string[] {
  if (fences === undefined || !hasSets) return [];
  return fences.filter(fence => !assigned.has(fence.column) && ((fence.covers ?? []).length === 0 || fence.covers!.some(column => assigned.has(column)))).map(fence => fence.column);
}

/** The condition a write holds a row's version to, bound by bind; none for a table the layout holds read-only (D152). */
function versionHeld(table: RulesTable, bind: () => string): string {
  return table.version === '' ? '' : ` AND ${quote(table.version)} = ${bind()}`;
}

/** The columns a row read holds among a row's own fields: the own columns, then the audit columns (D104). */
function ownRead(table: RulesTable): readonly RulesColumn[] {
  return table.audit === undefined || table.audit.length === 0 ? table.own : [...table.own, ...table.audit];
}

/** A row read by rowList's select list as the core reads it: each column converted in the store's dialect, one with no value absent, and a use with none absent. */
function rowFrom(table: RulesTable, row: Readonly<Record<string, unknown>>, dialect: RulesDialect): CoreRow {
  const own: Record<string, unknown> = {};
  const read = ownRead(table);
  read.forEach((column, i) => {
    const value = fromColumn(row[`c${i}`], column, table, dialect);
    if (value !== undefined) own[column.field] = value;
  });
  const fields: Record<string, Record<string, unknown>> = {};
  let at = read.length;
  for (const use of table.uses) {
    const values: Record<string, unknown> = {};
    for (const field of use.fields) {
      const value = fromColumn(row[`c${at++}`], field, table, dialect);
      if (value !== undefined) values[field.name] = value;
    }
    if (Object.keys(values).length > 0) fields[use.id] = values;
  }
  return { own, owned: fields, version: Number(row.v) };
}

/**
 * Reads the rows of a type whose own field holds a key, as the core reads
 * them (ReadRequest::Linked, D103): at most limit of them in the key
 * column's order, after the key after when given, a soft-deletable table's
 * live rows alone, each with its key in its wire form and converted as a
 * row read converts it, and whether more follow. A type the layout lacks
 * has none; a field that is no own column of the type refuses the command
 * as internal.
 */
export async function readLinked(host: RulesHost, type: string, field: string, key: string, after: string | undefined, limit: number, asCaller = false): Promise<CoreLinkedRows> {
  const table = host.layout.types[type];
  if (table === undefined) return { rows: [], more: false };
  const column = table.own.find(c => c.field === field);
  if (column === undefined) throw internal(`${type} has no own field ${field} in the behaviors' layout`);
  return rowsHolding(host, table, column, key, after, limit, 'a linked read', asCaller);
}

/**
 * Reads the rows of a type whose use's owned field holds a value, as the
 * core reads them (ReadRequest::Holding, D104): at most limit of them in
 * the key column's order, after the key after when given, a soft-deletable
 * table's live rows alone, the value bound as a command's value of the
 * field binds, each row with its key in its wire form and converted as a
 * row read converts it, and whether more follow. A type the layout lacks
 * has none; a use or a field the layout does not give the type refuses the
 * command as internal.
 */
export async function readHolding(host: RulesHost, type: string, useId: string, field: string, value: unknown, after: string | undefined, limit: number): Promise<CoreLinkedRows> {
  const table = host.layout.types[type];
  if (table === undefined) return { rows: [], more: false };
  const use = table.uses.find(u => u.id === useId);
  if (use === undefined) throw internal(`${type} has no use ${useId} in the behaviors' layout`);
  const column = use.fields.find(f => f.name === field);
  if (column === undefined) throw internal(`${type}'s use ${useId} (${use.behavior}) has no field ${field} in the behaviors' layout`);
  return rowsHolding(host, table, column, value, after, limit, 'a read of the rows that hold a value');
}

/**
 * Reads the row next before or after a value in the order of a use's owned
 * field, as the core reads it (ReadRequest::Neighbor, #1316): the one live
 * row whose own fields hold equal's values, whose key is none of except and
 * whose field's column holds the nearest value strictly on side of value,
 * the first by key among rows that hold one value; with its key in its wire
 * form and converted as a row read converts it. The column is compared and
 * ordered by its bytes, as the keys an Ordered position holds are made to
 * sort, under the collation the layout gives that column, so the index on
 * it answers the read from the value on and the table is not read for it.
 * The adapter reads a neighbor in the order of a string column alone, which
 * is what asks for one, and refuses any other as internal rather than order
 * it some other way. A value that is no string is beside no row, and a
 * type the layout lacks has none; a use or a field the layout does not give
 * the type, and a side that is neither, refuse the command as internal.
 */
export async function readNeighbor(
  host: RulesHost,
  type: string,
  useId: string,
  field: string,
  equal: Readonly<Record<string, unknown>> | undefined,
  value: unknown,
  side: 'before' | 'after',
  except: readonly string[] = []
): Promise<CoreLinkedRows> {
  const none: CoreLinkedRows = { rows: [], more: false };
  const table = host.layout.types[type];
  if (table === undefined) return none;
  const statement = neighborStatement(host, table, { useId, field, equal, value, side, except }, rowList(table));
  if (statement === undefined) return none;
  const found = await host.store.query(statement.text, statement.values);
  return { rows: found.slice(0, 1).map(row => ({ key: wireKeyOf(table, row.k), row: rowFrom(table, row, host.store.dialect) })), more: false };
}

/** A neighbor read (#1316), as the core asks it. */
type CoreNeighborRequest = Extract<CoreReadRequest, { kind: 'neighbor' }>;

/** The neighbor read of a row of table, its key as k and list selected; undefined when the value is beside no row. */
function neighborStatement(
  host: RulesHost,
  table: RulesTable,
  asked: Omit<CoreNeighborRequest, 'kind' | 'type'>,
  list: string
): { text: string; values: unknown[] } | undefined {
  const { useId, field, equal, value, side, except = [] } = asked;
  const type = table.type;
  const use = table.uses.find(u => u.id === useId);
  if (use === undefined) throw internal(`${type} has no use ${useId} in the behaviors' layout`);
  const column = use.fields.find(f => f.name === field);
  if (column === undefined) throw internal(`${type}'s use ${useId} (${use.behavior}) has no field ${field} in the behaviors' layout`);
  if (column.type !== 'string' || column.convert !== undefined || column.list === true) {
    throw internal(`the adapter reads a neighbor in the order of a string field alone, and ${type}.${column.field} is ${column.type}`);
  }
  if (side !== 'before' && side !== 'after') throw internal(`a neighbor read of ${type} names the side ${JSON.stringify(side)}, which is neither before nor after`);
  if (typeof value !== 'string') return undefined;
  const dialect = host.store.dialect;
  const values: unknown[] = [];
  const conditions = equalConditions(table, equal, dialect, values);
  if (conditions === undefined) return undefined;
  if (table.live) conditions.push(`${quote(table.live.column)} IS NULL`);
  const held = `${quote(column.column)} COLLATE ${dialect === 'postgres' ? '"C"' : 'BINARY'}`;
  values.push(value);
  conditions.push(`${held} ${side === 'before' ? '<' : '>'} ${placeholder(dialect, values.length)}`);
  for (const key of except) {
    values.push(keyValue(table, key));
    conditions.push(`${quote(table.key.column)} <> ${placeholder(dialect, values.length)}`);
  }
  const text = `SELECT ${quote(table.key.column)} AS k, ${list} FROM ${quote(table.table)} WHERE ${conditions.join(' AND ')} ORDER BY ${held} ${side === 'before' ? 'DESC' : 'ASC'}, ${quote(table.key.column)} LIMIT 1`;
  return { text, values };
}

/**
 * The check of a neighbor read made under a lock on a store that holds none
 * (#1360): the read made again finds the same row at the version it was
 * read at, or none again. Ordered asks one under Tree's locks, for a move
 * beside a row of another parent and for a restore.
 */
function neighborFence(host: RulesHost, table: RulesTable, request: CoreNeighborRequest, page: CoreLinkedRows): RulesStatement[] {
  const statement = neighborStatement(host, table, request, `${quote(table.version)} AS v`);
  if (statement === undefined) return [];
  const [found] = page.rows;
  if (found === undefined) return [{ text: `NOT EXISTS (${statement.text})`, values: statement.values, check: true }];
  const values = [...statement.values, keyValue(table, found.key), found.row.version];
  const at = (n: number) => placeholder(host.store.dialect, statement.values.length + n);
  return [{ text: `EXISTS (SELECT 1 FROM (${statement.text}) AS n WHERE n.k = ${at(1)} AND n.v = ${at(2)})`, values, check: true }];
}

/**
 * The conditions that a row's own fields hold every value equal names, a
 * null as no value, each bound into values as a command's own value of the
 * field binds: what a read across a table and a neighbor read (#1316) keep.
 * Undefined when a UUID field's value is no UUID, which no row holds. A
 * field that is no own column of the type refuses the command as internal.
 */
function equalConditions(table: RulesTable, equal: Readonly<Record<string, unknown>> | undefined, dialect: RulesDialect, values: unknown[]): string[] | undefined {
  const conditions: string[] = [];
  for (const [field, value] of Object.entries(equal ?? {})) {
    const column = table.own.find(c => c.field === field);
    if (column === undefined) throw internal(`${table.type} has no own field ${field} in the behaviors' layout`);
    if (value === null || value === undefined) {
      conditions.push(`${quote(column.column)} IS NULL`);
      continue;
    }
    if (UUID_TYPES.has(column.type) && (typeof value !== 'string' || uuidValue(value) === undefined)) return undefined;
    values.push(toColumn(value, column, table, dialect));
    conditions.push(`${quote(column.column)} = ${placeholder(dialect, values.length)}`);
  }
  return conditions;
}

/**
 * Reads a page of the live rows of a type, as the core reads them
 * (ReadRequest::Rows, the read across a table, D104): each own field equal
 * names held to its value, bound as a command's own value of the field
 * binds (a UUID's wire form as its column's text), or IS NULL for a null; at
 * most limit of them in the key column's order, after the key after when
 * given; a soft-deletable table's live rows alone; each with its key in its
 * wire form and converted as a row read converts it, and whether more
 * follow. Each row gets the rows of each sub-table tables names, read with
 * one query per sub-table for the whole page (on SQLite, one per hundred of
 * its rows, D1's limit of bound values), by use id and then declared
 * name, each table's in key order by code point and converted as a
 * sub-table read converts them, an empty list for a row that has none. A
 * type the layout lacks has none, and so does a value of a UUID field that
 * is no UUID, which no column of it can hold; a field that is no own column
 * of the type, or a use or sub-table the layout does not give it, refuses
 * the command as internal.
 */
export async function readRows(
  host: RulesHost,
  type: string,
  equal: Readonly<Record<string, unknown>> | undefined,
  tables: readonly CoreTableRef[] | undefined,
  after: string | undefined,
  limit: number
): Promise<CoreLinkedRows> {
  return (await readRowsWithRaw(host, type, equal, tables, after, limit)).page;
}

/** Raw cells of one sub-table row as the store read them, kept for fenced checks on SQLite and D1 (D103). */
interface RawSubRow {
  readonly key: unknown;
  readonly fields: readonly unknown[];
}

/** What is captured alongside an answer for the fenced checks: raw sub-table rows, on beside-writing behaviors; or that a row read was answered by a version graph's member (#1037), which no check holds. */
type RawSubRowsCapture =
  | { readonly kind: 'subRows'; readonly rows: readonly RawSubRow[] }
  | { readonly kind: 'page'; readonly tables: ReadonlyMap<string, readonly RawSubRow[]> }
  | { readonly kind: 'member' };

function rawSubRowKey(rowKey: string, useId: string, table: string): string {
  return `${rowKey}\u0000${useId}\u0000${table}`;
}

async function readRowsWithRaw(
  host: RulesHost,
  type: string,
  equal: Readonly<Record<string, unknown>> | undefined,
  tables: readonly CoreTableRef[] | undefined,
  after: string | undefined,
  limit: number
): Promise<{ readonly page: CoreLinkedRows; readonly rawSubRows: ReadonlyMap<string, readonly RawSubRow[]> }> {
  const emptyRaw = new Map<string, readonly RawSubRow[]>();
  const table = host.layout.types[type];
  if (table === undefined) return { page: { rows: [], more: false }, rawSubRows: emptyRaw };
  if (!Number.isSafeInteger(limit) || limit < 0) throw internal(`a read of ${type}'s rows asks for ${JSON.stringify(limit)} rows`);
  const dialect = host.store.dialect;
  const subs = (tables ?? []).map(ref => ({ ref, sub: subTableOf(table, ref.useId, ref.table) }));
  const values: unknown[] = [];
  const conditions = equalConditions(table, equal, dialect, values);
  if (conditions === undefined) return { page: { rows: [], more: false }, rawSubRows: emptyRaw };
  if (table.live) conditions.push(`${quote(table.live.column)} IS NULL`);
  if (after !== undefined) {
    values.push(keyValue(table, after));
    conditions.push(`${quote(table.key.column)} > ${placeholder(dialect, values.length)}`);
  }
  const where = conditions.length > 0 ? ` WHERE ${conditions.join(' AND ')}` : '';
  const text = `SELECT ${quote(table.key.column)} AS k, ${rowList(table)} FROM ${quote(table.table)}${where} ORDER BY ${quote(table.key.column)} LIMIT ${limit + 1}`;
  const found = await host.store.query(text, values);
  const page = found.slice(0, limit).map(row => ({ key: wireKeyOf(table, row.k), row: rowFrom(table, row, dialect) }));
  if (subs.length === 0) return { page: { rows: page, more: found.length > limit }, rawSubRows: emptyRaw };
  // Each named sub-table's rows of the page's rows, by the row's wire key.
  const byRow = new Map<string, Record<string, Record<string, CoreSubRow[]>>>(page.map(({ key }) => [key, {}]));
  const rawSubRows = new Map<string, RawSubRow[]>();
  for (const { ref, sub } of subs) {
    for (const [key, held] of byRow) {
      (held[ref.useId] ??= {})[ref.table] = [];
      rawSubRows.set(rawSubRowKey(key, ref.useId, ref.table), []);
    }
    if (page.length === 0) continue;
    const keys = page.map(({ key }) => keyValue(table, key));
    const list = [`${quote(sub.row)} AS r`, `${quote(sub.key.column)} AS k`, ...sub.fields.map((field, i) => `${quote(field.column)} AS c${i}`)].join(', ');
    const order = dialect === 'postgres' ? `${quote(sub.row)}, ${quote(sub.key.column)} COLLATE "C"` : `${quote(sub.row)}, ${quote(sub.key.column)}`;
    // The page's keys in statements of at most the bound values a SQLite
    // store takes, D1's 100, each a run of whole rows: a row's sub-table
    // rows stay in key order.
    const chunk = dialect === 'postgres' ? keys.length : SQLITE_BOUND_VALUES;
    const rows: Record<string, unknown>[] = [];
    for (let at = 0; at < keys.length; at += chunk) {
      const some = keys.slice(at, at + chunk);
      const among = some.map((_, i) => placeholder(dialect, i + 1)).join(', ');
      rows.push(...(await host.store.query(`SELECT ${list} FROM ${quote(sub.table)} WHERE ${quote(sub.row)} IN (${among}) ORDER BY ${order}`, some)));
    }
    for (const row of rows) {
      const rowKey = wireKeyOf(table, row.r);
      const held = byRow.get(rowKey);
      if (held === undefined) continue;
      const read: Record<string, unknown> = {};
      const cells: unknown[] = [];
      sub.fields.forEach((field, i) => {
        const cell = row[`c${i}`];
        cells.push(cell);
        const value = fromColumn(cell, field, table, dialect);
        if (value !== undefined) read[field.name] = value;
      });
      held[ref.useId]![ref.table]!.push({ key: String(row.k), values: read });
      rawSubRows.get(rawSubRowKey(rowKey, ref.useId, ref.table))!.push({ key: row.k, fields: cells });
    }
  }
  return { page: { rows: page.map(({ key, row }) => ({ key, row, tables: byRow.get(key)! })), more: found.length > limit }, rawSubRows };
}

/** The rows of a table whose column holds a value, a linked read's and a holding read's page: the value bound as the column binds it, at most limit of them after the key after, and whether more follow. */
async function rowsHolding(host: RulesHost, table: RulesTable, column: RulesColumn, value: unknown, after: string | undefined, limit: number, what: string, asCaller = false): Promise<CoreLinkedRows> {
  if (!Number.isSafeInteger(limit) || limit < 0) throw internal(`${what} of ${table.type} asks for ${JSON.stringify(limit)} rows`);
  const dialect = host.store.dialect;
  const values: unknown[] = [toColumn(value, column, table, dialect)];
  let where = `${quote(column.column)} = ${placeholder(dialect, 1)}${live(table)}`;
  if (after !== undefined) {
    values.push(keyValue(table, after));
    where += ` AND ${quote(table.key.column)} > ${placeholder(dialect, 2)}`;
  }
  for (const condition of callerConditions(host, table.type, values, { asCaller })) where += ` AND (${condition})`;
  const text = `SELECT ${quote(table.key.column)} AS k, ${rowList(table)} FROM ${quote(table.table)} WHERE ${where} ORDER BY ${quote(table.key.column)} LIMIT ${limit + 1}`;
  const found = await host.store.query(text, values);
  return { rows: found.slice(0, limit).map(row => ({ key: wireKeyOf(table, row.k), row: rowFrom(table, row, dialect) })), more: found.length > limit };
}

/** A read of the rows above or below a row (#1360), as the core asks it. */
export type CoreWalkRequest = Extract<CoreReadRequest, { kind: 'above' | 'below' }>;

/**
 * Reads the rows above or below a row by an own field that holds the key
 * of a row of the same type (ReadRequest::Above and Below, #1360), nearest
 * first, each with its depth, as walkStatement's one recursive statement
 * finds them. A type the layout lacks has none, and so do a key its key
 * column cannot hold and a walk of the deleted rows of a table that keeps
 * none; a field that is no own column of the type refuses the command as
 * internal.
 */
export async function readWalk(host: RulesHost, request: CoreWalkRequest): Promise<CoreLinkedRows> {
  const none: CoreLinkedRows = { rows: [], more: false };
  const table = host.layout.types[request.type];
  if (table === undefined) return none;
  const statement = walkStatement(host, table, request, rowList(table));
  if (statement === undefined) return none;
  const found = await host.store.query(statement.text, statement.values);
  const limit = request.kind === 'below' ? request.limit : found.length;
  return {
    rows: found.slice(0, limit).map(row => ({ key: wireKeyOf(table, row.k), row: rowFrom(table, row, host.store.dialect), depth: Number(row.d) })),
    more: found.length > limit,
  };
}

/**
 * The one statement of a walk (#1360), its rows selected as k (the key), d
 * (the depth) and list: a recursive walk of keys, which ends at depth
 * levels, joined to the rows it reached. The caller's filters and the
 * cursor keep the join and never the walk, so a row a filter leaves out
 * hides none above or below it. The table is joined under its own name,
 * which the filters qualify their columns with, and every reference to it
 * sits in a FROM or a JOIN a tenant's store scopes.
 *
 * A walk below never meets a cycle twice: each row names one row above it,
 * so a walk down reaches a row again only through the row it began at,
 * which it leaves out. A walk above a cycle runs to its depth, and the core
 * tells it by the key it meets again.
 *
 * Undefined for a walk no row can answer.
 */
function walkStatement(host: RulesHost, table: RulesTable, request: CoreWalkRequest, list: string): { readonly text: string; readonly values: unknown[] } | undefined {
  const dialect = host.store.dialect;
  const column = table.own.find(c => c.field === request.field);
  if (column === undefined) throw internal(`${table.type} has no own field ${request.field} in the behaviors' layout`);
  const counts: readonly unknown[] = request.kind === 'below' ? [request.depth, request.limit, request.after?.depth ?? 0] : [request.depth];
  if (counts.some(count => !Number.isSafeInteger(count) || (count as number) < 0)) {
    throw internal(`a walk ${request.kind} a row of ${table.type} asks for ${counts.map(count => JSON.stringify(count)).join(', ')}, which are no whole numbers`);
  }
  if (request.depth === 0 || (UUID_TYPES.has(table.key.type) && uuidValue(request.key) === undefined)) return undefined;
  const deleted = request.kind === 'below' && request.deleted === true;
  if (deleted && table.live === undefined) return undefined;
  const values: unknown[] = [];
  const bind = (value: unknown): string => {
    values.push(value);
    return placeholder(dialect, values.length);
  };
  const name = quote(table.table);
  const key = quote(table.key.column);
  const field = quote(column.column);
  const state = (of: string): string => (table.live === undefined ? '' : ` AND ${of}.${quote(table.live.column)} IS ${deleted ? 'NOT ' : ''}NULL`);
  let walk: string;
  if (request.kind === 'above') {
    walk =
      `SELECT s.${field}, 1 FROM ${name} AS s WHERE s.${key} = ${bind(keyValue(table, request.key))} AND s.${field} IS NOT NULL` +
      ` UNION ALL SELECT c.${field}, w."_walk_depth" + 1 FROM "_walk" AS w JOIN ${name} AS c ON c.${key} = w."_walk_key"${state('c')} WHERE w."_walk_depth" < ${request.depth} AND c.${field} IS NOT NULL`;
  } else {
    const parent = bind(toColumn(request.key, column, table, dialect));
    const start = bind(keyValue(table, request.key));
    walk =
      `SELECT s.${key}, 1 FROM ${name} AS s WHERE s.${field} = ${parent} AND s.${key} <> ${start}${state('s')}` +
      ` UNION ALL SELECT c.${key}, w."_walk_depth" + 1 FROM "_walk" AS w JOIN ${name} AS c ON c.${field} = w."_walk_key" AND c.${key} <> ${start}${state('c')} WHERE w."_walk_depth" < ${request.depth}`;
  }
  const conditions: string[] = [];
  if (request.kind === 'below' && request.after !== undefined) {
    const { depth } = request.after;
    conditions.push(`(w."_walk_depth" > ${depth} OR (w."_walk_depth" = ${depth} AND ${name}.${key} > ${bind(keyValue(table, request.after.key))}))`);
  }
  for (const condition of callerConditions(host, table.type, values, request)) conditions.push(`(${condition})`);
  const where = conditions.length > 0 ? ` WHERE ${conditions.join(' AND ')}` : '';
  const limit = request.kind === 'below' ? ` LIMIT ${request.limit + 1}` : '';
  return {
    text:
      `WITH RECURSIVE "_walk"("_walk_key", "_walk_depth") AS (${walk})` +
      ` SELECT ${name}.${key} AS k, w."_walk_depth" AS d, ${list} FROM "_walk" AS w JOIN ${name} ON ${name}.${key} = w."_walk_key"${state(name)}${where} ORDER BY w."_walk_depth", ${name}.${key}${limit}`,
    values,
  };
}

/**
 * The check of a walk made under a lock on a store that holds none
 * (#1360): the walk made again answers as many rows, the row that said
 * more follow among them, and each row it read at the version it read it
 * at. One statement for the whole page, the keys and versions one bound
 * JSON value, so a thousand rows stay under D1's hundred.
 */
function walkFence(host: RulesHost, table: RulesTable, request: CoreWalkRequest, page: CoreLinkedRows): RulesStatement[] {
  if (table.version === '' && page.rows.length > 0) {
    throw internal(`a read under a lock of rows of ${table.table}, which has no version column, cannot be checked when the command writes: nothing in a row says it moved since (D103)`);
  }
  const statement = walkStatement(host, table, request, `${table.version === '' ? '0' : `${quote(table.table)}.${quote(table.version)}`} AS v`);
  if (statement === undefined) return [];
  const values = [...statement.values];
  const bind = (value: unknown): string => {
    values.push(value);
    return placeholder(host.store.dialect, values.length);
  };
  const held = bind(JSON.stringify(page.rows.map(({ key, row }) => [String(keyValue(table, key)), row.version])));
  const known = `(CAST(p.k AS TEXT), p.v) IN (SELECT json_extract(value, '$[0]'), json_extract(value, '$[1]') FROM json_each(${held}))`;
  return [
    {
      text: `(SELECT COUNT(*) = ${bind(page.rows.length + (page.more ? 1 : 0))} AND COALESCE(SUM(${known}), 0) = ${bind(page.rows.length)} FROM (${statement.text}) AS p)`,
      values,
      check: true,
    },
  ];
}

/** The layouts checkLayout found well formed. */
const wellFormed = new WeakSet<RulesLayout>();

/**
 * Refuses a layout the Go and Rust adapters refuse when they read it
 * (#587), as internal: no types member, a null entry, an entry whose type
 * is not its key, one that names no table or key column, and one that
 * composes behaviors and names no version column, which only a table the
 * layout holds read-only may leave empty (D152). A layout is checked once.
 */
export function checkLayout(layout: RulesLayout): void {
  if (wellFormed.has(layout)) return;
  if (layout.types === undefined || layout.types === null) throw internal("the behaviors' layout holds no types member");
  for (const [name, table] of Object.entries(layout.types)) {
    if (table === undefined || table === null) throw internal(`the behaviors' layout's type ${name} is null`);
    if (table.type !== name) throw internal(`the behaviors' layout holds type ${table.type} under ${name}`);
    if (!table.table || !table.key?.column) throw internal(`the behaviors' layout's type ${name} names no table or key column`);
    if (!table.version && (table.uses?.length ?? 0) > 0) throw internal(`the behaviors' layout's type ${name} composes behaviors and names no version column`);
  }
  wellFormed.add(layout);
}

/** The table of a type, or an internal refusal for a type the layout lacks or a malformed layout (checkLayout). */
function tableOf(layout: RulesLayout, type: string): RulesTable {
  checkLayout(layout);
  const table = layout.types[type];
  if (table === undefined) {
    const known = Object.keys(layout.types);
    throw internal(`the behaviors' layout has no type ${type}; it holds ${known.length > 0 ? known.join(', ') : 'none'}`);
  }
  return table;
}

/** The refusal of a host's own failure: internal, 500, the class Error, as the core's Refusal::internal. */
function internal(message: string): RulesRefusal {
  return new RulesRefusal({ code: 'internal', status: 500, class: 'Error', message: `rules: ${message}` });
}

/** The command a wrapper builds: the caller, the host's time and a request id of its own. */
function commandOf(host: RulesHost, caller: CoreCaller, action: CoreAction): CoreCommand {
  return { caller, now: (host.now ?? Date.now)(), action, request: (host.request ?? randomRequest)() };
}

function randomRequest(): string {
  return crypto.randomUUID();
}

/** Each layout's define check, by type, made once per core and layout (RulesCore.check): a refusal for a type whose uses or configs the core refuses. */
const checks = new WeakMap<RulesCore, WeakMap<RulesLayout, ReadonlyMap<string, CoreRefusal>>>();

function checked(host: RulesHost): ReadonlyMap<string, CoreRefusal> {
  let byLayout = checks.get(host.core);
  if (byLayout === undefined) {
    byLayout = new WeakMap();
    checks.set(host.core, byLayout);
  }
  let refusals = byLayout.get(host.layout);
  if (refusals === undefined) {
    // The core runs the declarative behaviors the layout's uses name
    // (D103's step 5) before it checks the specs that name them.
    const declarations = host.layout.declarations ?? [];
    if (declarations.length > 0) host.core.declare?.(declarations);
    const names = Object.keys(host.layout.types);
    const found = host.core.check?.(names.map(name => host.layout.types[name]!.spec)) ?? [];
    const map = new Map<string, CoreRefusal>();
    names.forEach((name, i) => {
      const refusal = found[i];
      if (refusal) map.set(name, refusal);
    });
    refusals = map;
    byLayout.set(host.layout, refusals);
  }
  return refusals;
}

/** The command as every run of it runs: a request id, a create's key, and the preconditions the options add to its own. */
function prepared(host: RulesHost, table: RulesTable, command: CoreCommand, preconditions?: Readonly<Record<string, unknown>>): CoreCommand {
  let run = command;
  if (run.request === undefined || run.request === '') run = { ...run, request: (host.request ?? randomRequest)() };
  if (preconditions !== undefined && Object.keys(preconditions).length > 0) run = { ...run, preconditions: { ...run.preconditions, ...preconditions } };
  const action = run.action;
  if (action.kind === 'create' && (action.id === undefined || action.id === null || action.id === '')) {
    run = { ...run, action: { ...action, id: newKey(table, run.now) } };
  }
  return run;
}

/** The UUID types whose wire form is base62 and whose column holds the hyphenated text (D79). */
const UUID_TYPES: ReadonlySet<string> = new Set(['Identity.UUID', 'Identity.UserID']);

/** The most values a statement binds on a SQLite store: D1's limit of 100 bound parameters, which bun:sqlite's far higher one admits too. A read of a page's sub-table rows binds its keys in runs of this many. */
const SQLITE_BOUND_VALUES = 100;

/** A key for a create that names none at `now`: a UUID's wire form, of the key's version, or a random UUID's text for a string key. */
function newKey(table: RulesTable, now: number): string {
  if (UUID_TYPES.has(table.key.type)) return uuidFromDb(table.key.uuidVersion === 7 ? uuidV7(now) : crypto.randomUUID());
  if (table.key.type === 'string') return crypto.randomUUID();
  throw new RulesRefusal({
    code: 'invalid_argument',
    status: 400,
    class: 'EngineError',
    message: `a create of ${table.type} names no key, and the adapter makes none for a key of type ${table.key.type}: pass the id`,
  });
}

/** The key of a command's row: a create's id or the key it names; null for a define or publish check. */
function keyOfCommand(command: CoreCommand): string | null {
  const action = command.action;
  if (action.kind === 'create') return action.id ?? null;
  return 'key' in action ? action.key : null;
}

/**
 * Refuses a create, an update or a restore whose own fields name a field a behavior
 * owns under its field's IR name (statusEnteredAt), as the core refuses
 * one that names a field anchor's own field (rule owned): only the
 * behavior's operations change it. The anchor field itself is left to the
 * core, which refuses it in its own words.
 */
function refuseOwnedWrites(table: RulesTable, command: CoreCommand): void {
  const action = command.action;
  const own = action.kind === 'create' ? action.own : action.kind === 'update' || action.kind === 'restore' ? action.patch : undefined;
  const listOps = action.kind === 'update' ? action.listOps : undefined;
  if (own === undefined && listOps === undefined) return;
  const ownFields = new Set(table.own.map(column => column.field));
  const issues: { path: string; rule: string; message: string }[] = [];
  for (const use of table.uses) {
    for (const field of use.fields) {
      if ((field.value && use.anchor !== undefined) || ownFields.has(field.field)) continue;
      if (!((own !== undefined && field.field in own) || (listOps !== undefined && field.field in listOps))) continue;
      issues.push({ path: field.field, rule: 'owned', message: `${field.field} is behavior ${use.behavior}'s field: only its operations change it` });
    }
  }
  if (issues.length === 0) return;
  throw new RulesRefusal({
    code: 'invalid_instance',
    status: 422,
    class: 'InstanceValidationError',
    message: `${table.type}: ${issues.map(issue => `${issue.path}: ${issue.message}`).join('; ')}`,
    details: { issues },
  });
}

/**
 * Runs the core until its outcome: answers each read through the store,
 * recording with it how many locks were held when it was made, and takes
 * each lock asked for. Resolves to the change set and the answers the core
 * decided on; throws the core's refusal.
 */
async function settle(
  host: RulesHost,
  spec: CoreTypeSpec,
  command: CoreCommand,
  expectedVersion?: number
): Promise<{ changes: CoreChangeSet; reads: readonly CoreAnswered[]; captures: ReadonlyMap<CoreAnswered, RawSubRowsCapture> }> {
  const reads: CoreAnswered[] = [];
  const captures = new Map<CoreAnswered, RawSubRowsCapture>();
  // Where each request's answer is in reads, by its JSON: a delete that
  // takes a thousand rows along asks for some of each (#1360).
  const known = new Map<string, number>();
  const locks: string[] = [];
  const commandKey = keyOfCommand(command);
  for (let round = 0; round < MAX_ROUNDS; round++) {
    const step = host.core.run(spec, command, { reads, locks });
    if ('done' in step) {
      const outcome = step.done;
      if ('refused' in outcome) throw new RulesRefusal(outcome.refused);
      if ('changed' in outcome) return { changes: outcome.changed, reads, captures };
      throw internal(`the core's outcome is of a kind the adapter does not take: ${JSON.stringify(outcome)}`);
    }
    if ('read' in step) {
      for (const request of step.read) {
        const { answer, capture } = await answerOf(host, request, spec.name, commandKey);
        if (
          expectedVersion !== undefined &&
          request.kind === 'row' &&
          request.type === spec.name &&
          commandKey !== undefined &&
          request.key === commandKey &&
          'row' in answer &&
          answer.row !== null &&
          answer.row.version !== expectedVersion
        ) {
          throw new RulesVersionConflictError(`${spec.name} ${request.key} is at version ${answer.row.version}, not ${expectedVersion}`);
        }
        const answered: CoreAnswered = { request, answer, held: locks.length };
        if (capture !== undefined) captures.set(answered, capture);
        const same = JSON.stringify(request);
        const at = known.get(same);
        if (at !== undefined) reads[at] = answered;
        else known.set(same, reads.push(answered) - 1);
      }
      continue;
    }
    if ('lock' in step) {
      for (const key of step.lock) {
        if (locks.includes(key)) continue;
        await host.store.lock(key);
        locks.push(key);
      }
      continue;
    }
    throw internal(`the core's step is of a kind the adapter does not take: ${JSON.stringify(step)}`);
  }
  throw internal(`${actionName(command.action)} of ${spec.name}: the run still asked for reads or locks after ${MAX_ROUNDS} rounds`);
}

function actionName(action: CoreAction): string {
  return action.kind === 'operation' || action.kind === 'tableOperation' ? action.operation : action.kind === 'deadline' ? action.name : action.kind;
}

/** A row's key in its wire form, from either form: a UUID key's base62 text from its hyphenated or base62 text, any other key its text. */
function wireKeyOf(table: RulesTable, key: unknown): string {
  return UUID_TYPES.has(table.key.type) ? uuidFromDb(typeof key === 'string' ? key : String(key)) : String(key);
}

/**
 * A change message's write as the core takes it (D103): its kind, its time
 * as a number, and each image mapped from its columns to the row's own and
 * owned fields (imageOf). A write of another kind, or a time that is no
 * number, refuses the command as internal.
 */
function rowChangeOf(table: RulesTable, dialect: RulesDialect, key: string, change: TableChange): CoreRowChange {
  const write = change.write;
  if (write !== 'insert' && write !== 'update' && write !== 'delete') {
    throw internal(`${table.type}'s change of ${key} is a write of ${write}, which is no insert, update or delete`);
  }
  const at = typeof change.at === 'number' ? change.at : Number(change.at);
  if (!Number.isFinite(at)) throw internal(`${table.type}'s change of ${key} was written at ${JSON.stringify(change.at)}, which is no epoch milliseconds`);
  const before = imageOf(table, dialect, change.before, `${table.type}'s change of ${key}`);
  const after = imageOf(table, dialect, change.after, `${table.type}'s change of ${key}`);
  const resume = columnsOf(change.after, table.type)?.[REST] ?? columnsOf(change.before, table.type)?.[REST];
  return { write, at, ...(before !== undefined ? { before } : {}), ...(after !== undefined ? { after } : {}), ...(resume !== undefined && resume !== null ? { resume } : {}) };
}

/** The members of a write's image, by column, its text on SQLite parsed first; undefined for none. */
function columnsOf(image: unknown, what: string): Readonly<Record<string, unknown>> | undefined {
  if (image === null || image === undefined) return undefined;
  let members = image;
  if (typeof members === 'string') {
    try {
      members = JSON.parse(members);
    } catch (error) {
      throw internal(`${what}: an image that is no JSON: ${error instanceof Error ? error.message : String(error)}`);
    }
  }
  if (members === null) return undefined;
  if (typeof members !== 'object' || Array.isArray(members)) throw internal(`${what}: an image that is no JSON object by column: ${JSON.stringify(members)}`);
  return members as Readonly<Record<string, unknown>>;
}

/**
 * A write's image as the core takes it: none for null or absent; else the
 * JSON object the trigger wrote, by column (its text on SQLite, parsed
 * first), each layout own column's member an own field and each use's
 * owned column's member an owned field by use id and declared name, other
 * members passed over, each value converted as the row read converts its
 * column in the store's dialect (on SQLite, where json_object writes a
 * boolean column's 1 or 0, a true or false as 1 or 0 first), and a null or
 * a use with no field that has a value absent.
 */
function imageOf(table: RulesTable, dialect: RulesDialect, image: unknown, what: string): CoreRowImage | undefined {
  const columns = columnsOf(image, what);
  if (columns === undefined) return undefined;
  const value = (column: RulesColumn): unknown => {
    const cell = columns[column.column];
    return fromColumn(dialect === 'sqlite' && typeof cell === 'boolean' ? (cell ? 1 : 0) : cell, column, table, dialect);
  };
  const own: Record<string, unknown> = {};
  for (const column of table.own) {
    const found = value(column);
    if (found !== undefined) own[column.field] = found;
  }
  const owned: Record<string, Record<string, unknown>> = {};
  for (const use of table.uses) {
    const values: Record<string, unknown> = {};
    for (const field of use.fields) {
      const found = value(field);
      if (found !== undefined) values[field.name] = found;
    }
    if (Object.keys(values).length > 0) owned[use.id] = values;
  }
  return { own, owned };
}

/**
 * The answer to one of the core's reads, through the store, for a command
 * on the row of ownType whose key is ownKey; a kind of read the adapter
 * does not take refuses the command as internal.
 *
 * A row read of a type that is a version graph's member (the layout's
 * members, #1037) is answered by entity key too (readMember): for a type
 * the layout holds as a table as well, when no row has the key. The
 * command's own row is read by its key alone, so a command never runs on
 * an entity key.
 */
async function answerOf(host: RulesHost, request: CoreReadRequest, ownType?: string, ownKey?: string | null): Promise<{ readonly answer: CoreAnswer; readonly capture?: RawSubRowsCapture }> {
  switch (request.kind) {
    case 'row': {
      const row = host.layout.types[request.type] === undefined ? null : await readRow(host, request.type, request.key, request);
      // A member of a version graph is read by its entity key alone, and
      // none is soft-deleted or written as the caller (#1360).
      if (row !== null || request.write === true || request.deleted === true || host.layout.members?.[request.type] === undefined || (request.type === ownType && request.key === ownKey)) return { answer: { row } };
      const member = await readMember(host, request.type, request.key);
      return member === null ? { answer: { row } } : { answer: { row: member }, capture: { kind: 'member' } };
    }
    case 'hasRows': {
      const table = host.layout.types[request.type];
      if (table === undefined) return { answer: { hasRows: false } };
      const rows = await host.store.query(`SELECT 1 AS one FROM ${quote(table.table)}${table.live ? ` WHERE ${quote(table.live.column)} IS NULL` : ''} LIMIT 1`, []);
      return { answer: { hasRows: rows.length > 0 } };
    }
    case 'spec':
      // A version graph's member that composes no behavior is a type of
      // the database's all the same, with no use (#1037).
      return { answer: { spec: host.layout.types[request.type]?.spec ?? (host.layout.members?.[request.type] === undefined ? null : { name: request.type, uses: [] }) } };
    case 'subRows': {
      const { rows, raw } = await readSubRowsWithRaw(host, request.type, request.key, request.useId, request.table, request.where, request);
      return { answer: { subRows: rows }, capture: { kind: 'subRows', rows: raw } };
    }
    case 'count': {
      // How many of a row's sub-table rows meet a condition (#587), counted
      // in SQL: every test of the condition maps, since the core has no
      // rows to apply one the adapter left out to.
      const table = host.layout.types[request.type];
      if (table === undefined) return { answer: { count: 0 } };
      const { text, values } = countStatement(host.store.dialect, table, request.key, request.useId, request.table, request.where);
      const rows = await host.store.query(text, values);
      const cell = rows[0] === undefined ? undefined : Object.values(rows[0])[0];
      const count = typeof cell === 'bigint' ? Number(cell) : typeof cell === 'string' ? Number(cell) : cell;
      if (typeof count !== 'number' || !Number.isSafeInteger(count) || count < 0) throw internal(`a count of ${request.type}'s sub-table ${request.table} read ${String(cell)}, which is no count`);
      return { answer: { count } };
    }
    case 'linked':
      return { answer: { linked: await readLinked(host, request.type, request.field, request.key, request.after, request.limit, request.asCaller === true) } };
    case 'holding':
      return { answer: { linked: await readHolding(host, request.type, request.useId, request.field, request.value, request.after, request.limit) } };
    case 'rows': {
      const { page, rawSubRows } = await readRowsWithRaw(host, request.type, request.equal, request.tables, request.after, request.limit);
      return { answer: { linked: page }, capture: rawSubRows.size > 0 ? { kind: 'page', tables: rawSubRows } : undefined };
    }
    case 'neighbor':
      return { answer: { linked: await readNeighbor(host, request.type, request.useId, request.field, request.equal, request.value, request.side, request.except) } };
    case 'above':
    case 'below':
      return { answer: { linked: await readWalk(host, request) } };
    case 'sharedRow':
      return { answer: { sharedRow: await readSharedRow(host, request.type, request.useId, request.table, request.key) } };
    case 'composing':
      // The layout's types that compose the behavior, in name order: an
      // operation of the namespace runs over them (D77's primitive 3). The
      // layout is one database's and the table's API authorizes, so none is
      // left out (D103).
      return {
        answer: {
          specs: Object.keys(host.layout.types)
            .sort()
            .map(name => host.layout.types[name]!.spec)
            .filter(spec => (spec.uses ?? []).some(use => use.behavior === request.behavior)),
        },
      };
    case 'permissions':
      // The permissions each subject holds now (D200): the host's lookup's
      // answer (#1097), asked now, else the layout's identity tables'.
      return { answer: { permissions: await readPermissions(host.store, host.layout.permissions, request.subjects, request.agents ?? [], host.permissionsLookup) } };
    default:
      throw internal(`the adapter answers no read of this kind: ${JSON.stringify(request)}`);
  }
}

/** A shared table of a use of a table (D103's step 4), or an internal refusal for one the layout lacks. */
function sharedTableOf(table: RulesTable, useId: string, name: string): RulesSharedTable {
  const use = table.uses.find(u => u.id === useId);
  if (use === undefined) throw internal(`${table.type} has no use ${useId} in the behaviors' layout`);
  const shared = (use.shared ?? []).find(t => t.name === name);
  if (shared === undefined) throw internal(`${table.type}'s use ${useId} (${use.behavior}) keeps no shared table ${name} in the behaviors' layout`);
  return shared;
}

/**
 * Reads the row of a key of a use's shared table, as the core reads it
 * (ReadRequest::SharedRow, D103's step 4): its values by declared name,
 * each converted from its column as an owned field is and a NULL column
 * absent, and its version; null when the table holds no row of the key.
 */
export async function readSharedRow(host: RulesHost, type: string, useId: string, name: string, key: string): Promise<CoreSharedRow | null> {
  const table = tableOf(host.layout, type);
  const shared = sharedTableOf(table, useId, name);
  const dialect = host.store.dialect;
  const list = [`${quote(shared.version)} AS v`, ...shared.fields.map((field, i) => `${quote(field.column)} AS c${i}`)].join(', ');
  const rows = await host.store.query(`SELECT ${list} FROM ${quote(shared.table)} WHERE ${quote(shared.key.column)} = ${placeholder(dialect, 1)}`, [key]);
  const row = rows[0];
  if (row === undefined) return null;
  const values: Record<string, unknown> = {};
  shared.fields.forEach((field, i) => {
    const value = fromColumn(row[`c${i}`], field, table, dialect);
    if (value !== undefined) values[field.name] = value;
  });
  return { key, values, version: Number(row.v) };
}

/**
 * The statement of one write of a shared table's row (D103's step 4): an
 * insert of the key, each value the change names and version 1, that adds
 * the row unless the key is there and must add one; an update of the
 * values it names and the next version where the row is at the version
 * expected, which must change one. A concurrent writer that inserted the
 * key first, or moved the row on, leaves it unchanged, and the unit runs
 * the command again from fresh state, as a row held to its version does. A
 * value the table has no field for, the key's among them, refuses the
 * command as internal.
 */
function sharedRowStatement(table: RulesTable, shared: RulesSharedTable, dialect: RulesDialect, write: CoreSharedRowWrite): RulesStatement {
  const p = (n: number) => placeholder(dialect, n);
  const assigned = (values: Readonly<Record<string, unknown>>): (readonly [string, unknown])[] => {
    for (const name of Object.keys(values)) {
      if (!shared.fields.some(field => field.name === name)) throw internal(`shared table ${shared.table} has no field ${name}`);
    }
    return shared.fields.filter(field => field.name in values).map(field => [field.column, toColumn(values[field.name], field, table, dialect)] as const);
  };
  const change = write.change;
  switch (change.kind) {
    case 'insert': {
      const columns = assigned(change.values ?? {});
      const names = [shared.key.column, shared.version, ...columns.map(([column]) => column)].map(quote).join(', ');
      const values = [write.key, 1, ...columns.map(([, value]) => value)];
      const placeholders = values.map((_, i) => p(i + 1)).join(', ');
      return { text: `INSERT INTO ${quote(shared.table)} (${names}) VALUES (${placeholders}) ON CONFLICT (${quote(shared.key.column)}) DO NOTHING`, values, expect: 1 };
    }
    case 'update': {
      const columns = assigned(change.values ?? {});
      const sets = [...columns.map(([column], i) => `${quote(column)} = ${p(i + 3)}`), `${quote(shared.version)} = ${quote(shared.version)} + 1`].join(', ');
      return {
        text: `UPDATE ${quote(shared.table)} SET ${sets} WHERE ${quote(shared.key.column)} = ${p(1)} AND ${quote(shared.version)} = ${p(2)}`,
        values: [write.key, change.expectedVersion, ...columns.map(([, value]) => value)],
        expect: 1,
      };
    }
    case 'delete':
      // Held to its version (D147): a row a writer moved or deleted first deletes nothing, and the unit runs the command again.
      return {
        text: `DELETE FROM ${quote(shared.table)} WHERE ${quote(shared.key.column)} = ${p(1)} AND ${quote(shared.version)} = ${p(2)}`,
        values: [write.key, change.expectedVersion],
        expect: 1,
      };
    default:
      throw internal(`the adapter takes no shared-table row change of this kind: ${JSON.stringify(change)}`);
  }
}

/** The page a sub-table read asks for (#1360), each member absent for the whole table. */
type CoreSubRowsPage = Pick<Extract<CoreReadRequest, { kind: 'subRows' }>, 'after' | 'descending' | 'limit' | 'without'>;

/** A sub-table of a use of a table, or an internal refusal for one the layout lacks. */
function subTableOf(table: RulesTable, useId: string, name: string): RulesSubTable {
  const use = table.uses.find(u => u.id === useId);
  if (use === undefined) throw internal(`${table.type} has no use ${useId} in the behaviors' layout`);
  const sub = (use.tables ?? []).find(t => t.name === name);
  if (sub === undefined) throw internal(`${table.type}'s use ${useId} (${use.behavior}) keeps no table ${name} in the behaviors' layout`);
  return sub;
}

/**
 * Reads the rows of one sub-table of one use on a row, as the core reads
 * them (ReadRequest::SubRows): each by its key, in key order by code
 * point, its values by declared name, each converted from its column as
 * an owned field is and a NULL column absent.
 */
export async function readSubRows(host: RulesHost, type: string, key: string, useId: string, name: string): Promise<CoreSubRow[]> {
  return (await readSubRowsWithRaw(host, type, key, useId, name)).rows;
}

/**
 * readSubRows of the rows that meet a condition when one is given (#588),
 * of one page of them when one is asked for (#1360), with each row's cells
 * as the store gave them, a field the page is without left undefined.
 */
async function readSubRowsWithRaw(
  host: RulesHost,
  type: string,
  key: string,
  useId: string,
  name: string,
  where?: CoreCondition,
  page: CoreSubRowsPage = {}
): Promise<{ readonly rows: CoreSubRow[]; readonly raw: readonly RawSubRow[] }> {
  const table = tableOf(host.layout, type);
  const sub = subTableOf(table, useId, name);
  const dialect = host.store.dialect;
  const left = leftOut(table, sub, page.without);
  const list = [`${quote(sub.key.column)} AS k`, ...sub.fields.flatMap((field, i) => (left.has(field.name) ? [] : [`${quote(field.column)} AS c${i}`]))].join(', ');
  const { clauses, binds, limit } = pageClauses(dialect, table, sub, where, page, 2);
  const order = `${subKeyOrder(dialect, sub)}${page.descending === true ? ' DESC' : ''}${limit === undefined ? '' : ` LIMIT ${limit}`}`;
  const rows = await host.store.query(`SELECT ${list} FROM ${quote(sub.table)} WHERE ${quote(sub.row)} = ${placeholder(dialect, 1)}${andClauses(clauses)} ORDER BY ${order}`, [keyValue(table, key), ...binds]);
  const raw: RawSubRow[] = [];
  const out = rows.map(row => {
    const values: Record<string, unknown> = {};
    const cells: unknown[] = [];
    sub.fields.forEach((field, i) => {
      if (left.has(field.name)) {
        cells.push(undefined);
        return;
      }
      const cell = row[`c${i}`];
      cells.push(cell);
      const value = fromColumn(cell, field, table, dialect);
      if (value !== undefined) values[field.name] = value;
    });
    raw.push({ key: row.k, fields: cells });
    return { key: String(row.k), values };
  });
  return { rows: out, raw };
}

/** A sub-table's key as an SQL expression ordered by code point, as the core orders its keys: SQLite's default collation is already binary. */
function subKeyOrder(dialect: RulesDialect, sub: RulesSubTable): string {
  return dialect === 'postgres' ? `${quote(sub.key.column)} COLLATE "C"` : quote(sub.key.column);
}

/** The declared fields a page leaves out (#1360); one the layout's sub-table does not hold is the adapter's own failure. The key is always read. */
function leftOut(table: RulesTable, sub: RulesSubTable, without: readonly string[] = []): ReadonlySet<string> {
  for (const name of without) {
    if (name !== sub.key.name && !sub.fields.some(field => field.name === name)) throw internal(`${table.type}'s sub-table ${sub.name} has no field ${name} in the behaviors' layout`);
  }
  return new Set(without);
}

/**
 * The clauses that keep a sub-table's rows to a condition's (#588) and to
 * those past a page's after (#1360), their placeholders numbered from
 * first, their binds in order, and the page's limit. A test of the
 * condition the adapter cannot map answers more rows for the core to
 * apply it to, and a limit over those could leave out a row that meets
 * it, so such a page has no limit: the core cuts it.
 */
function pageClauses(
  dialect: RulesDialect,
  table: RulesTable,
  sub: RulesSubTable,
  where: CoreCondition | undefined,
  page: CoreSubRowsPage,
  first: number
): { readonly clauses: string[]; readonly binds: unknown[]; readonly limit: number | undefined } {
  const { limit } = page;
  if (limit !== undefined && (!Number.isSafeInteger(limit) || limit < 0)) throw internal(`a read of ${table.type}'s sub-table ${sub.name} asks for ${JSON.stringify(limit)} rows`);
  const { clauses, binds, whole } = conditionClauses(dialect, table, sub, where, first);
  if (page.after !== undefined) {
    binds.push(page.after);
    clauses.push(`${subKeyOrder(dialect, sub)} ${page.descending === true ? '<' : '>'} ${placeholder(dialect, first + binds.length - 1)}`);
  }
  return { clauses, binds, limit: whole ? limit : undefined };
}

/**
 * The statement of a count read (#587): how many of a use's sub-table rows
 * of one row meet a condition, and its values, the row's key first. A test
 * of the condition the adapter cannot map refuses the read as internal.
 */
function countStatement(dialect: RulesDialect, table: RulesTable, key: string, useId: string, name: string, where: CoreCondition | undefined): { readonly text: string; readonly values: unknown[] } {
  const sub = subTableOf(table, useId, name);
  const { clauses, binds } = conditionClauses(dialect, table, sub, where, 2, true);
  return {
    text: `SELECT COUNT(*) AS n FROM ${quote(sub.table)} WHERE ${quote(sub.row)} = ${placeholder(dialect, 1)}${andClauses(clauses)}`,
    values: [keyValue(table, key), ...binds],
  };
}

/** A deadline armed on a row: its use, its name, the time it falls due at and its payload. */
export interface ArmedDeadline {
  readonly useId: string;
  readonly name: string;
  readonly at: number;
  readonly payload: unknown;
}

/** The deadlines armed on a row, each a live message of the table's deadline queue, by use id and then name in code point order. */
export async function readArmedDeadlines(host: RulesHost, type: string, key: string): Promise<ArmedDeadline[]> {
  const table = tableOf(host.layout, type);
  const q = deadlinesOf(table);
  const dialect = host.store.dialect;
  const collate = dialect === 'postgres' ? ' COLLATE "C"' : '';
  const text = `SELECT ${quote(q.use)} AS u, ${quote(q.name)} AS n, ${quote(q.at)} AS a, ${quote(q.payload)} AS p FROM ${quote(q.table)} WHERE ${quote(q.rowKey)} = ${placeholder(dialect, 1)} AND ${LIVE_MESSAGE} ORDER BY ${quote(q.use)}${collate}, ${quote(q.name)}${collate}`;
  const rows = await host.store.query(text, [keyValue(table, key)]);
  return rows.map(row => ({ useId: String(row.u), name: String(row.n), at: Number(row.a), payload: payloadOf(dialect, row.p) }));
}

/** A deadline's payload as its column holds it: JSONB, which pg reads already parsed, or JSON text on SQLite; NULL is the JSON null. */
function payloadOf(dialect: RulesDialect, value: unknown): unknown {
  if (value === null || value === undefined) return null;
  return dialect === 'sqlite' && typeof value === 'string' ? JSON.parse(value) : value;
}

/** What spending an event's claim came to (D104): spent, or nothing spent because the claim of its message was lost. */
export type EventRun = { readonly ran: true } | { readonly ran: false; readonly why: 'claim lost' };

/**
 * Spends a worker's claim of a message of a type's event queue in the
 * store's transaction (D104): deletes the claimed message by its id and
 * token, which must delete one; a claim that no longer holds its message,
 * which another worker took over after the claim's lease, is lost, and
 * nothing is spent. Without a claim nothing is spent. A type whose table keeps no
 * event queue is refused as internal. A repository's runEvent spends it in
 * the transaction that runs the project's handler, so the two commit
 * together or not at all.
 */
export async function spendEvent(host: RulesHost, type: string, claim?: DeadlineClaim): Promise<EventRun> {
  const q = eventsOf(tableOf(host.layout, type));
  if (claim === undefined) return { ran: true };
  return (await host.store.apply([claimSpend(host, q.table, claim)])) ? { ran: true } : { ran: false, why: 'claim lost' };
}

/** A message of a table's event queue as an adapter reads it back: the row's key in the core's wire form, the use, the kind, the command's time and the payload, parsed. */
export interface QueuedEvent {
  readonly key: string;
  readonly useId: string;
  readonly kind: string;
  readonly at: number;
  readonly payload: unknown;
}

/**
 * Every message of a type's event queue, whatever its state, in the order
 * written: on Postgres the claim's order, created_at then id, each insert's
 * created_at its own clock_timestamp(); on SQLite and D1, whose created_at
 * a millisecond's inserts share and where no behavior worker claims (D53),
 * created_at then rowid, the order of the inserts. None for a table with
 * no event queue.
 */
export async function readQueuedEvents(host: RulesHost, type: string): Promise<QueuedEvent[]> {
  const table = tableOf(host.layout, type);
  const q = table.events;
  if (q === undefined) return [];
  const dialect = host.store.dialect;
  const order = dialect === 'postgres' ? '"created_at", "id"' : '"created_at", rowid';
  const text = `SELECT ${quote(q.rowKey)} AS k, ${quote(q.use)} AS u, ${quote(q.kind)} AS n, ${quote(q.at)} AS a, ${quote(q.payload)} AS p FROM ${quote(q.table)} ORDER BY ${order}`;
  const rows = await host.store.query(text, []);
  return rows.map(row => ({ key: wireKeyOf(table, row.k), useId: String(row.u), kind: String(row.n), at: Number(row.a), payload: payloadOf(dialect, row.p) }));
}

/**
 * The checks that hold a store whose locks are 'fenced' to the reads a
 * command made under a lock, each a condition the unit checks before its
 * writes: a row read is still at the version read, a row read absent is
 * still absent, a table read to have rows still has them or still none,
 * each multi-row page read (linked, holding, rows) still holds the exact
 * page read with each returned row at its version and no phantom inserts
 * before its end, a walk above or below a row still answers the same rows
 * at the same versions (walkFence, #1360), a neighbor read still finds the
 * same row at its version, or none (neighborFence, #1360), and each sub-table read of a behavior that writes beside
 * its rows still holds the exact sub-rows and values read, a page of one
 * (#1360) those of the page alone. A read of a
 * type the layout lacks, of a spec, or of the types that compose a
 * behavior, answers from the layout and needs none, as a read of
 * permissions, of no table, would. Answers made before the latest lock are
 * asked for again, so a command that takes a lock decides on reads made
 * under it alone.
 */
function fencesOf(host: RulesHost, reads: readonly CoreAnswered[], captures?: ReadonlyMap<CoreAnswered, RawSubRowsCapture>): RulesStatement[] {
  if (host.store.locks !== 'fenced') return [];
  const dialect = host.store.dialect;
  const fences: RulesStatement[] = [];
  // The rows read under a lock, whose versions the checks below hold: one
  // a row read asked for, and each a walk answered (#1360).
  const rowId = (type: string, key: string) => `${type}\u0000${key}`;
  const heldRows = new Set<string>();
  for (const { request, answer, held } of reads) {
    if ((held ?? 0) === 0) continue;
    if (request.kind === 'row') heldRows.add(rowId(request.type, request.key));
    else if ((request.kind === 'above' || request.kind === 'below') && 'linked' in answer) for (const { key } of answer.linked.rows) heldRows.add(rowId(request.type, key));
  }
  for (const entry of reads) {
    const { request, answer, held } = entry;
    if ((held ?? 0) === 0 || request.kind === 'spec' || request.kind === 'composing' || request.kind === 'permissions') continue;
    // A row read a version graph's member answered (#1037) names no row of
    // the type's table, and is held by no check: whether the member is
    // live is read once, as on a store that holds its locks.
    if (captures?.get(entry)?.kind === 'member') continue;
    const table = host.layout.types[request.type];
    if (table === undefined) continue;
    if (request.kind === 'row' && 'row' in answer) {
      const row = answer.row;
      // A row read as the caller that answered none says the caller reads
      // no such row, not that the table holds none, and is held by no
      // check: whether the caller reads it is read once.
      if (request.asCaller === true && row === null) continue;
      // A table the layout holds read-only (D152) has no version column: its row is held by its key.
      const versioned = row !== null && table.version !== '';
      const at = versioned ? ` AND ${quote(table.version)} = ${placeholder(dialect, 2)}` : '';
      // A table with no soft delete holds no deleted row, whatever is written.
      if (request.deleted === true && table.live === undefined) continue;
      const found = `SELECT 1 FROM ${quote(table.table)} WHERE ${quote(table.key.column)} = ${placeholder(dialect, 1)}${at}${request.deleted === true ? softDeleted(table) : live(table)}`;
      fences.push({ text: `${row === null ? 'NOT ' : ''}EXISTS (${found})`, values: versioned ? [keyValue(table, request.key), row.version] : [keyValue(table, request.key)], check: true });
    } else if (request.kind === 'hasRows' && 'hasRows' in answer) {
      const any = `SELECT 1 FROM ${quote(table.table)}${table.live ? ` WHERE ${quote(table.live.column)} IS NULL` : ''}`;
      fences.push({ text: `${answer.hasRows ? '' : 'NOT '}EXISTS (${any})`, values: [], check: true });
    } else if (request.kind === 'subRows' && 'subRows' in answer) {
      if (writesBeside(host, request.type, request.useId)) {
        const sub = subTableOf(table, request.useId, request.table);
        const capture = captures?.get(entry);
        const rawRows = capture?.kind === 'subRows' ? capture.rows : rawSubRowsFromAnswer(table, sub, dialect, answer.subRows);
        fences.push(...subRowFences(dialect, table, sub, request.key, rawRows, request.where, request));
      } else {
        // A sub-table's rows change only with a write of their row, which
        // moves its version, so the check of the row's own read under the
        // lock holds them too (Stock's records, Calendar's bookings, D103's
        // step 4).
        if (!heldRows.has(rowId(request.type, request.key))) throw internal(`a read under a lock of sub-table rows of ${request.type} ${request.key} is held to its row's version, and the run read no row of it under the lock (D103)`);
      }
    } else if (request.kind === 'count' && 'count' in answer) {
      // A count under a lock (#587) is held to the number it read: the
      // unit's check counts the rows again, so a sub-row another writer
      // added or took moves the command, whether or not the write moved its
      // row's version.
      const { text, values } = countStatement(dialect, table, request.key, request.useId, request.table, request.where);
      fences.push({ text: `(${text}) = ${placeholder(dialect, values.length + 1)}`, values: [...values, answer.count], check: true });
    } else if ((request.kind === 'above' || request.kind === 'below') && 'linked' in answer) {
      fences.push(...walkFence(host, table, request, answer.linked));
    } else if (request.kind === 'neighbor' && 'linked' in answer) {
      fences.push(...neighborFence(host, table, request, answer.linked));
    } else if (request.kind === 'linked' && 'linked' in answer) {
      const column = table.own.find(c => c.field === request.field);
      if (column === undefined) throw internal(`${request.type} has no own field ${request.field} in the behaviors' layout`);
      const baseValues: unknown[] = [toColumn(request.key, column, table, dialect)];
      const baseConditions: string[] = [`${quote(column.column)} = ${placeholder(dialect, 1)}`];
      if (table.live) baseConditions.push(`${quote(table.live.column)} IS NULL`);
      if (request.after !== undefined) {
        baseValues.push(keyValue(table, request.after));
        baseConditions.push(`${quote(table.key.column)} > ${placeholder(dialect, baseValues.length)}`);
      }
      fences.push(...pageFences(dialect, table, baseConditions, baseValues, answer.linked));
    } else if (request.kind === 'holding' && 'linked' in answer) {
      const use = table.uses.find(u => u.id === request.useId);
      if (use === undefined) throw internal(`${request.type} has no use ${request.useId} in the behaviors' layout`);
      const column = use.fields.find(f => f.name === request.field);
      if (column === undefined) throw internal(`${request.type}'s use ${request.useId} (${use.behavior}) has no field ${request.field} in the behaviors' layout`);
      const baseValues: unknown[] = [toColumn(request.value, column, table, dialect)];
      const baseConditions: string[] = [`${quote(column.column)} = ${placeholder(dialect, 1)}`];
      if (table.live) baseConditions.push(`${quote(table.live.column)} IS NULL`);
      if (request.after !== undefined) {
        baseValues.push(keyValue(table, request.after));
        baseConditions.push(`${quote(table.key.column)} > ${placeholder(dialect, baseValues.length)}`);
      }
      fences.push(...pageFences(dialect, table, baseConditions, baseValues, answer.linked));
    } else if (request.kind === 'rows' && 'linked' in answer) {
      const baseValues: unknown[] = [];
      const baseConditions: string[] = [];
      let impossible = false;
      for (const [field, value] of Object.entries(request.equal ?? {})) {
        const column = table.own.find(c => c.field === field);
        if (column === undefined) throw internal(`${request.type} has no own field ${field} in the behaviors' layout`);
        if (value === null || value === undefined) {
          baseConditions.push(`${quote(column.column)} IS NULL`);
          continue;
        }
        if (UUID_TYPES.has(column.type) && (typeof value !== 'string' || uuidValue(value) === undefined)) {
          impossible = true;
          break;
        }
        baseValues.push(toColumn(value, column, table, dialect));
        baseConditions.push(`${quote(column.column)} = ${placeholder(dialect, baseValues.length)}`);
      }
      if (impossible) continue;
      if (table.live) baseConditions.push(`${quote(table.live.column)} IS NULL`);
      if (request.after !== undefined) {
        baseValues.push(keyValue(table, request.after));
        baseConditions.push(`${quote(table.key.column)} > ${placeholder(dialect, baseValues.length)}`);
      }
      fences.push(...pageFences(dialect, table, baseConditions, baseValues, answer.linked));
      const capture = captures?.get(entry);
      for (const ref of request.tables ?? []) {
        if (!writesBeside(host, request.type, ref.useId) && table.version !== '') continue;
        const sub = subTableOf(table, ref.useId, ref.table);
        for (const keyed of answer.linked.rows) {
          const rawRows =
            capture?.kind === 'page'
              ? (capture.tables.get(rawSubRowKey(keyed.key, ref.useId, ref.table)) ?? [])
              : rawSubRowsFromAnswer(table, sub, dialect, keyed.tables?.[ref.useId]?.[ref.table] ?? []);
          fences.push(...subRowFences(dialect, table, sub, keyed.key, rawRows));
        }
      }
    }
  }
  return fences;
}

/** Fallback raw sub-row encoding from a decoded sub-table answer when no raw capture was recorded. */
function rawSubRowsFromAnswer(table: RulesTable, sub: RulesSubTable, dialect: RulesDialect, rows: readonly CoreSubRow[]): RawSubRow[] {
  return rows.map(row => {
    const values = row.values ?? {};
    return {
      key: row.key,
      fields: sub.fields.map(field => (field.name in values ? toColumn(values[field.name], field, table, dialect) : null)),
    };
  });
}

/** Fence checks for one page of a linked, holding or rows read under a lock (D103). */
function pageFences(dialect: RulesDialect, table: RulesTable, baseConditions: readonly string[], baseValues: readonly unknown[], page: CoreLinkedRows): RulesStatement[] {
  const where = (extra: readonly string[]): string => {
    const all = [...baseConditions, ...extra];
    return all.length > 0 ? ` WHERE ${all.join(' AND ')}` : '';
  };
  // A row is held by its version, which every write of it moves. A table
  // the layout holds read-only (D152) has none, so nothing in a row says a
  // write changed what the core read of it: its rows are not held, and the
  // read is refused rather than checked by key and filter alone. A page of
  // no rows is held whole by the checks of what matches.
  if (table.version === '' && page.rows.length > 0) {
    throw internal(`a read under a lock of rows of ${table.table}, which has no version column, cannot be checked when the command writes: nothing in a row says it moved since (D103)`);
  }
  const fences: RulesStatement[] = [];
  for (const { key, row } of page.rows) {
    const values = [...baseValues, keyValue(table, key), row.version];
    const extra = [`${quote(table.key.column)} = ${placeholder(dialect, values.length - 1)}`, `${quote(table.version)} = ${placeholder(dialect, values.length)}`];
    fences.push({ text: `EXISTS (SELECT 1 FROM ${quote(table.table)}${where(extra)})`, values, check: true });
  }
  if (page.rows.length === 0) {
    fences.push({
      text: `${page.more ? '' : 'NOT '}EXISTS (SELECT 1 FROM ${quote(table.table)}${where([])})`,
      values: [...baseValues],
      check: true,
    });
    return fences;
  }
  if (page.more) {
    const lastKey = keyValue(table, page.rows[page.rows.length - 1]!.key);
    fences.push({
      text: `(SELECT COUNT(*) FROM ${quote(table.table)}${where([`${quote(table.key.column)} <= ${placeholder(dialect, baseValues.length + 1)}`])}) = ${placeholder(dialect, baseValues.length + 2)}`,
      values: [...baseValues, lastKey, page.rows.length],
      check: true,
    });
    fences.push({
      text: `EXISTS (SELECT 1 FROM ${quote(table.table)}${where([`${quote(table.key.column)} > ${placeholder(dialect, baseValues.length + 1)}`])})`,
      values: [...baseValues, lastKey],
      check: true,
    });
    return fences;
  }
  fences.push({
    text: `(SELECT COUNT(*) FROM ${quote(table.table)}${where([])}) = ${placeholder(dialect, baseValues.length + 1)}`,
    values: [...baseValues, page.rows.length],
    check: true,
  });
  return fences;
}

/**
 * Fence checks for one row's sub-table rows of a beside-writing behavior
 * under a lock (D103): that the rows that meet the read's condition (#588),
 * every row without one, are as many as it read, and each as it read it.
 * A page (#1360) is held the same way over the rows it covers: those past
 * its after and, when it is full, up to its last row, so a row past the
 * page moves nothing; a field it is without was not read and is not held.
 */
function subRowFences(dialect: RulesDialect, table: RulesTable, sub: RulesSubTable, rowKey: string, rawRows: readonly RawSubRow[], where?: CoreCondition, page: CoreSubRowsPage = {}): RulesStatement[] {
  const boundRow = keyValue(table, rowKey);
  const left = leftOut(table, sub, page.without);
  if (rawRows.length === 0) {
    const { clauses, binds, limit } = pageClauses(dialect, table, sub, where, page, 2);
    // A page of no rows asked for says nothing of the table.
    if (limit === 0) return [];
    return [{ text: `NOT EXISTS (SELECT 1 FROM ${quote(sub.table)} WHERE ${quote(sub.row)} = ${placeholder(dialect, 1)}${andClauses(clauses)})`, values: [boundRow, ...binds], check: true }];
  }
  const { clauses, binds, limit } = pageClauses(dialect, table, sub, where, page, 3);
  if (limit !== undefined && rawRows.length >= limit) {
    binds.push(rawRows[rawRows.length - 1]!.key);
    clauses.push(`${subKeyOrder(dialect, sub)} ${page.descending === true ? '>=' : '<='} ${placeholder(dialect, 2 + binds.length)}`);
  }
  const fences: RulesStatement[] = [
    {
      text: `(SELECT COUNT(*) FROM ${quote(sub.table)} WHERE ${quote(sub.row)} = ${placeholder(dialect, 1)}${andClauses(clauses)}) = ${placeholder(dialect, 2)}`,
      values: [boundRow, rawRows.length, ...binds],
      check: true,
    },
  ];
  for (const raw of rawRows) {
    const values: unknown[] = [boundRow, raw.key];
    const conds: string[] = [`${quote(sub.row)} = ${placeholder(dialect, 1)}`, `${quote(sub.key.column)} = ${placeholder(dialect, 2)}`];
    sub.fields.forEach((field, i) => {
      if (left.has(field.name)) return;
      const cell = raw.fields[i];
      if (cell === null || cell === undefined) {
        conds.push(`${quote(field.column)} IS NULL`);
      } else {
        values.push(cell);
        conds.push(`${quote(field.column)} = ${placeholder(dialect, values.length)}`);
      }
    });
    fences.push({ text: `EXISTS (SELECT 1 FROM ${quote(sub.table)} WHERE ${conds.join(' AND ')})`, values, check: true });
  }
  return fences;
}

/**
 * A sub-table read's condition as SQL (#588): the tests the adapter maps
 * onto a sub-table's columns, each an SQL clause the read and its check
 * under a lock add to the row's key, their placeholders numbered from
 * first, and their binds in order. The core applies the whole condition to
 * the rows it is answered, so a test this cannot map is left out: the read
 * answers more rows, never fewer. The Go and Rust adapters map the same
 * tests the same way.
 *
 * A test maps when its column holds a string, a number, a timestamp, a
 * UUID or a boolean and its operand is a value of that kind: eq, ne and in
 * on each, and gt, gte, lt and lte on a string (in code point order:
 * COLLATE "C" on Postgres, SQLite's binary order), a number and a timestamp
 * (SQLite's text of one normalized by strftime, so a row another writer
 * stamped in another form compares by its instant). isNull maps on any
 * column. A list, a JSON value, a wall date-time and a whole-number
 * column's operand that is no whole number map nothing. A field the
 * layout's sub-table does not hold is the adapter's own failure. With
 * exact, a count read's condition (#587), a test this cannot map is the
 * adapter's own failure too, since a count holds no rows for the core to
 * apply it to. whole says every test mapped.
 */
export function conditionClauses(
  dialect: RulesDialect,
  table: RulesTable,
  sub: RulesSubTable,
  where: CoreCondition | undefined,
  first: number,
  exact = false
): { readonly clauses: string[]; readonly binds: unknown[]; readonly whole: boolean } {
  const clauses: string[] = [];
  const binds: unknown[] = [];
  let whole = true;
  if (where === undefined) return { clauses, binds, whole };
  for (const field of Object.keys(where).sort()) {
    const column = sub.key.name === field ? sub.key : sub.fields.find(owned => owned.name === field);
    if (column === undefined) throw internal(`${table.type}'s sub-table ${sub.name} has no field ${field} in the behaviors' layout`);
    const kind = conditionKindOf(column);
    const name = quote(column.column);
    const expression = (ordered: boolean): string => {
      if (kind === 'moment' && dialect === 'sqlite') return `strftime('%Y-%m-%dT%H:%M:%fZ', ${name})`;
      if (kind === 'text' && dialect === 'postgres' && ordered) return `${name} COLLATE "C"`;
      return name;
    };
    const bind = (operand: unknown): string | undefined => {
      if (!fitsKind(kind, operand)) return undefined;
      binds.push(toColumn(operand, column, table, dialect));
      return placeholder(dialect, first + binds.length - 1);
    };
    const tests = where[field] ?? {};
    const mapTest = (test: string, operand: unknown): void => {
      if (test === 'isNull') {
        if (operand === true) clauses.push(`${name} IS NULL`);
        else if (operand === false) clauses.push(`${name} IS NOT NULL`);
        return;
      }
      const ordered = test === 'gt' || test === 'gte' || test === 'lt' || test === 'lte';
      if (ordered && (kind === 'uuid' || kind === 'boolean')) return;
      if (test === 'in') {
        if (!Array.isArray(operand) || operand.length === 0 || !operand.every(item => fitsKind(kind, item))) return;
        const held = operand.map(item => bind(item));
        clauses.push(`${expression(false)} IN (${held.join(', ')})`);
        return;
      }
      const op = CONDITION_OPERATORS[test];
      if (op === undefined) return;
      const placeheld = bind(operand);
      if (placeheld === undefined) return;
      clauses.push(`${expression(ordered)} ${test === 'ne' ? (dialect === 'postgres' ? 'IS DISTINCT FROM' : 'IS NOT') : op} ${placeheld}`);
    };
    for (const test of Object.keys(tests).sort()) {
      const mapped = clauses.length;
      mapTest(test, tests[test]);
      if (clauses.length > mapped) continue;
      whole = false;
      // A count (#587) holds no rows for the core to apply a test the
      // adapter left out to: it would count more rows than meet it.
      if (exact) {
        throw internal(`a count of ${table.type}'s sub-table ${sub.name} tests ${field} ${test} ${JSON.stringify(tests[test])}, which the adapter cannot apply in SQL, and a count holds no rows for the core to apply it to (#587)`);
      }
    }
  }
  return { clauses, binds, whole };
}

const CONDITION_OPERATORS: Readonly<Record<string, string>> = { eq: '=', ne: '<>', gt: '>', gte: '>=', lt: '<', lte: '<=' };

/** What a column's condition tests compare as. */
type ConditionKind = 'text' | 'integer' | 'number' | 'moment' | 'uuid' | 'boolean' | 'other';

function conditionKindOf(column: RulesColumn): ConditionKind {
  if (column.list === true || column.type === JSON_TYPE) return 'other';
  if (column.convert === 'epochMillis') return 'moment';
  if (column.convert === 'localDateTime') return 'other';
  if (UUID_TYPES.has(column.type)) return 'uuid';
  switch (column.type) {
    case 'string':
      return 'text';
    case 'boolean':
      return 'boolean';
    case 'Generic.Int64':
    case 'Generic.Int32':
      return 'integer';
    case 'number':
    case 'Generic.Float64':
    case 'Generic.Float32':
      return 'number';
    default:
      return 'other';
  }
}

/** Whether an operand is a value of the kind a column compares as. */
function fitsKind(kind: ConditionKind, operand: unknown): boolean {
  switch (kind) {
    case 'text':
    case 'uuid':
      return typeof operand === 'string';
    case 'boolean':
      return typeof operand === 'boolean';
    case 'integer':
      return typeof operand === 'number' && Number.isSafeInteger(operand);
    case 'number':
    case 'moment':
      return typeof operand === 'number' && Number.isFinite(operand);
    default:
      return false;
  }
}

/** The clauses of a condition as an SQL suffix: " AND <clause>" each. */
function andClauses(clauses: readonly string[]): string {
  return clauses.map(clause => ` AND ${clause}`).join('');
}

/**
 * Whether a use's behavior writes beside its rows (D77's primitive 1), or
 * through an operation of the namespace that writes (D77's primitive 3),
 * which writes its use's sub-table rows beside the row as one beside it
 * does: its sub-tables then change with no write of the row, so a read of
 * them under a lock has no row's version to hold it to. A core that gives
 * no declarations is taken to write none beside.
 */
function writesBeside(host: RulesHost, type: string, useId: string): boolean {
  const behavior = host.layout.types[type]?.uses.find(use => use.id === useId)?.behavior;
  if (behavior === undefined) return false;
  const declaration = host.core.declarations?.().find(known => known.name === behavior);
  return declaration?.operations?.some(operation => operation.beside === true || (operation.scope === 'namespace' && operation.writes === true)) ?? false;
}

/** The condition a fenced statement or a read adds for a soft-deletable table: the row is live. */
function live(table: RulesTable): string {
  return table.live ? ` AND ${quote(table.live.column)} IS NULL` : '';
}

/** The condition a fenced statement or a read adds for a soft-deleted row (#1360): the row's deletedAt is set. A table with no soft delete holds none. */
function softDeleted(table: RulesTable): string {
  if (table.live === undefined) throw internal(`${table.type} has no soft delete in the behaviors' layout, and a change set writes a deleted row of it`);
  return ` AND ${quote(table.live.column)} IS NOT NULL`;
}

/** One column a held write sets: to a value it binds, or to an SQL expression. */
type HeldSet = { readonly column: string; readonly value: unknown } | { readonly column: string; readonly sql: string };

/**
 * A write of rows of one table held to their versions and to being live or
 * soft-deleted: a delete for good when sets is absent. Rows that are
 * written alike share a statement (heldStatements).
 */
interface HeldWrite {
  readonly table: RulesTable;
  readonly sets?: readonly HeldSet[];
  readonly deleted: boolean;
  readonly rows: { readonly key: unknown; readonly version: number }[];
}

/** Whether two held writes write their rows alike, so one statement may write both's. */
function writtenAlike(a: HeldWrite, b: HeldWrite): boolean {
  if (a.table !== b.table || a.deleted !== b.deleted || a.sets?.length !== b.sets?.length) return false;
  return (a.sets ?? []).every((set, i) => {
    const other = b.sets![i]!;
    if (set.column !== other.column) return false;
    if ('sql' in set || 'sql' in other) return 'sql' in set && 'sql' in other && set.sql === other.sql;
    return Object.is(set.value, other.value) || (set.value instanceof Date && other.value instanceof Date && set.value.getTime() === other.value.getTime());
  });
}

/** The bound values a statement leaves for what a store adds to it: the tenant a tenant's store holds each statement to (./rules-tenant). */
const STORE_BOUND_VALUES = 2;

/**
 * The statements of a held write (#1360), each expected to change every row
 * it names: a delete that takes a thousand rows along is a few statements
 * and not a thousand, of at most the bound values D1 takes. A delete for
 * good on SQLite is one statement a row: SQLite applies a foreign key's
 * action as it deletes each row, in an order of its own, so a statement
 * that deletes a row and the row above it is refused by RESTRICT and
 * miscounted under CASCADE, where the change set's order, deepest first,
 * meets neither.
 */
function heldStatements(dialect: RulesDialect, write: HeldWrite): RulesStatement[] {
  const { table, sets } = write;
  const bound = (sets ?? []).filter(set => 'value' in set).length;
  const each = table.version === '' ? 1 : 2;
  const chunk = sets === undefined && dialect === 'sqlite' ? 1 : Math.max(1, Math.floor((SQLITE_BOUND_VALUES - STORE_BOUND_VALUES - bound) / each));
  const statements: RulesStatement[] = [];
  for (let at = 0; at < write.rows.length; at += chunk) {
    const rows = write.rows.slice(at, at + chunk);
    const values: unknown[] = [];
    const bind = (value: unknown): string => {
      values.push(value);
      return placeholder(dialect, values.length);
    };
    const set = (sets ?? []).map(one => `${quote(one.column)} = ${'sql' in one ? one.sql : bind(one.value)}`).join(', ');
    const held = rows.map(row => `${quote(table.key.column)} = ${bind(row.key)}${versionHeld(table, () => bind(row.version))}`);
    const where = `${held.length === 1 ? held[0]! : `(${held.map(row => `(${row})`).join(' OR ')})`}${write.deleted ? softDeleted(table) : live(table)}`;
    statements.push({ text: sets === undefined ? `DELETE FROM ${quote(table.table)} WHERE ${where}` : `UPDATE ${quote(table.table)} SET ${set} WHERE ${where}`, values, expect: rows.length });
  }
  return statements;
}

/** Deletes of every row of a table whose column holds one of keys, and each column of also its value: as few statements as D1's bound values allow (#1360). */
function deletesAmong(dialect: RulesDialect, table: string, column: string, keys: readonly unknown[], also: readonly (readonly [string, unknown])[] = []): RulesStatement[] {
  const chunk = SQLITE_BOUND_VALUES - STORE_BOUND_VALUES - also.length;
  const statements: RulesStatement[] = [];
  for (let at = 0; at < keys.length; at += chunk) {
    const some = keys.slice(at, at + chunk);
    const among = some.length === 1 ? `= ${placeholder(dialect, 1)}` : `IN (${some.map((_, i) => placeholder(dialect, i + 1)).join(', ')})`;
    const more = also.map(([name], i) => ` AND ${quote(name)} = ${placeholder(dialect, some.length + i + 1)}`).join('');
    statements.push({ text: `DELETE FROM ${quote(table)} WHERE ${quote(column)} ${among}${more}`, values: [...some, ...also.map(([, value]) => value)] });
  }
  return statements;
}

/**
 * The statements of a change set's unit, in the order D103 gives it:
 *
 *  0. each write of a row of a use's shared table (D103's step 4), an
 *     insert that must add one row and an update held to the version
 *     expected (sharedRowStatement), first, so a count another writer moved
 *     moves the unit before a row write a uniqueness over what it counts
 *     would refuse;
 *  1. each row write in the change set's order: a create's insert of its
 *     key, own fields and owned columns, an update's set of the patch's own
 *     columns, its owned columns and the next version where the row is live
 *     and at the version expected, a delete where the row is live and at
 *     the version expected (for a row of the command's type a soft delete's
 *     set of options.softDelete and the owned fields that land with it), a
 *     restore's set and a purge's delete where the row is soft-deleted and
 *     at the version expected (#1360), each fenced to change the rows it
 *     names, rows written alike together (heldStatements), and a gone
 *     row's deletes of its deadlines' messages, but those a soft-deleted
 *     row keeps, and its sub-table rows, each unless a row of the key is
 *     back, with no fence. The command's
 *     own row binds its own columns from options.ownColumns when the caller
 *     encoded them, and an update of it sets options.nowColumns to the
 *     database's clock; an update of another row's columns sets its
 *     table's updatedAt to that clock (#818), and a create of another row
 *     of the command's type binds options.createdColumns, the stamps of its
 *     creator (#1360);
 *  2. a deadline command's spend of its arming, or a claimed change's of
 *     its message (spend), which must delete one message;
 *  3. each sub-table row write, an insert that must add one row, an update
 *     of the values it names and a delete that must change one, a deleted
 *     row's left out;
 *  4. each event a behavior emits (D104), in the change set's order, a
 *     message of its row's table's event queue with the command's time, a
 *     deleted row's among them (eventStatement);
 *  5. for each row deleted, the messages of its deadlines, and on a hard
 *     delete and a purge the rows of its uses' sub-tables, which SQLite
 *     holds to no foreign key unless its connection turned them on. Its
 *     event messages stay;
 *  6. each deadline change, after them, so the deadline that purges a
 *     soft-deleted row stays armed (#1360): an arm deletes the key's
 *     messages, whatever their state, and inserts the new arming, due at
 *     its time, and a clear deletes them. A row deleted for good takes
 *     none, and a soft-deleted one arms alone.
 *
 * A create of a key the table holds is refused as conflict; an event of a
 * row whose table keeps no event queue, and a kind of write the adapter
 * does not know, refuse the command as internal.
 */
async function statementsOf(host: RulesHost, type: string, command: CoreCommand, changes: CoreChangeSet, options: ExecuteOptions, spend?: RulesStatement): Promise<RulesStatement[]> {
  const dialect = host.store.dialect;
  const commandKey = keyOfCommand(command);
  const statements: RulesStatement[] = [];
  /** The rows the change set deletes, purges among them, by type and key, and whether each delete is soft. */
  const deleted = new Map<string, { readonly table: RulesTable; readonly key: string; readonly soft: boolean }>();
  /** The held write the last row write made or joined, whose statements come when a row is written otherwise. */
  let pending: HeldWrite | undefined;
  const flush = (): void => {
    if (pending !== undefined) statements.push(...heldStatements(dialect, pending));
    pending = undefined;
  };
  const hold = (write: HeldWrite): void => {
    if (pending !== undefined && writtenAlike(pending, write)) {
      pending.rows.push(...write.rows);
      return;
    }
    flush();
    pending = write;
  };
  const rowId = (rowType: string, key: string) => `${rowType}\u0000${key}`;
  // A shared table's rows first (D103's step 4): a concurrent writer that
  // moved one, or inserted it first, moves the unit here, before a row write
  // that a uniqueness over what the shared row counts (a label) would refuse
  // as an error; and every command takes their locks before its rows'. A
  // row's delete leaves them, and each write is held to one row.
  for (const write of changes.sharedRows ?? []) {
    const table = tableOf(host.layout, write.type);
    statements.push(sharedRowStatement(table, sharedTableOf(table, write.useId, write.table), dialect, write));
  }
  for (const write of changes.rows ?? []) {
    const table = tableOf(host.layout, write.type);
    const values: unknown[] = [];
    const bind = (value: unknown): string => {
      values.push(value);
      return placeholder(dialect, values.length);
    };
    const mine = write.type === type && write.key === commandKey;
    if (write.kind === 'create' || write.kind === 'update' || write.kind === 'gone') flush();
    switch (write.kind) {
      case 'create': {
        if (write.key === null || write.key === undefined) throw internal(`a create of ${write.type} reached the adapter without a key`);
        const found = await host.store.query(`SELECT 1 AS one FROM ${quote(table.table)} WHERE ${quote(table.key.column)} = ${placeholder(dialect, 1)}`, [keyValue(table, write.key)]);
        if (found.length > 0) throw new RulesRefusal({ code: 'conflict', status: 409, class: 'EngineError', message: `${write.type} ${write.key} already exists` });
        const assigned = [[table.key.column, keyValue(table, write.key)] as const, ...ownColumns(table, dialect, write.own, mine ? options.ownColumns : write.type === type ? options.createdColumns : undefined), ...ownedColumns(table, dialect, write.owned)];
        const columns = assigned.map(([column]) => quote(column)).join(', ');
        const placeholders = assigned.map(([, value]) => bind(value)).join(', ');
        statements.push({ text: `INSERT INTO ${quote(table.table)} (${columns}) VALUES (${placeholders})`, values, expect: 1 });
        break;
      }
      case 'update': {
        const assigned = [...ownColumns(table, dialect, write.own, mine ? options.ownColumns : undefined), ...ownedColumns(table, dialect, write.owned)];
        const assignedCols = new Set(assigned.map(([column]) => column));
        const sets = assigned.map(([column, value]) => `${quote(column)} = ${bind(value)}`);
        if (mine) {
          for (const column of options.nowColumns ?? []) {
            sets.push(`${quote(column)} = ${stampNow(dialect)}`);
            assignedCols.add(column);
          }
        } else if (table.updatedAt !== undefined && assigned.length > 0 && !assignedCols.has(table.updatedAt)) {
          // Another row a rule of the command writes (a Reactions set or
          // move through a link or on each row, #818, or an operation a
          // rule calls on it, #587) takes the clock a repository's update
          // stamps.
          sets.push(`${quote(table.updatedAt)} = ${stampNow(dialect)}`);
          assignedCols.add(table.updatedAt);
        }
        // The version moves on with every write, the core's own: on
        // Postgres @optimistic's trigger sets it to the same value.
        sets.push(...versionMoves(table));
        sets.push(...fenceMoves(table.fences, assignedCols, sets.length > 0));
        const where = `${quote(table.key.column)} = ${bind(keyValue(table, write.key))}${versionHeld(table, () => bind(write.expectedVersion))}${live(table)}`;
        statements.push({ text: `UPDATE ${quote(table.table)} SET ${sets.join(', ')} WHERE ${where}`, values, expect: 1 });
        break;
      }
      case 'delete': {
        // Every row of the command's type takes the stamp, the rows its own
        // takes along too, so one delete is one time (#1360).
        const soft = write.type === type ? options.softDelete : undefined;
        deleted.set(rowId(write.type, write.key), { table, key: write.key, soft: soft !== undefined });
        const rows = [{ key: keyValue(table, write.key), version: write.expectedVersion }];
        if (soft === undefined) {
          hold({ table, deleted: false, rows });
          break;
        }
        const assigned = [...Object.entries(soft), ...ownedColumns(table, dialect, write.owned)];
        hold({ table, sets: heldSets(table, assigned.map(([column, value]) => ({ column, value }))), deleted: false, rows });
        break;
      }
      case 'restore': {
        // A restore clears the stamp and sets what lands with it (#1360).
        const own = ownColumns(table, dialect, write.own, mine ? restoredOwn(table, command, write.own, options.ownColumns) : undefined);
        const sets: HeldSet[] = [...own, ...ownedColumns(table, dialect, write.owned)].map(([column, value]) => ({ column, value }));
        for (const column of [table.live?.column, ...(write.type === type ? (options.restoreClears ?? []) : [])]) if (column !== undefined) sets.push({ column, sql: 'NULL' });
        // Only a restore that writes an own field moves updatedAt: any other
        // leaves the row as its delete found it, as a repository's does.
        // Neither is a field a use sets by itself, as Tree does for a row
        // whose parent is gone, an update of the caller's.
        if (own.length > 0) {
          const patched = command.action.kind === 'restore' && Object.keys(command.action.patch ?? {}).length > 0;
          const stamps = mine ? (patched ? (options.nowColumns ?? []) : []) : table.updatedAt !== undefined ? [table.updatedAt] : [];
          for (const column of stamps) if (!sets.some(set => set.column === column)) sets.push({ column, sql: stampNow(dialect) });
        }
        hold({ table, sets: heldSets(table, sets), deleted: true, rows: [{ key: keyValue(table, write.key), version: write.expectedVersion }] });
        break;
      }
      case 'purge':
        deleted.set(rowId(write.type, write.key), { table, key: write.key, soft: false });
        hold({ table, deleted: true, rows: [{ key: keyValue(table, write.key), version: write.expectedVersion }] });
        break;
      case 'gone': {
        // No write of a row a change command found gone: its deadlines'
        // messages go unless a live row of the key is back, but those a
        // soft-deleted row of it keeps, which purge it (#1360), and its
        // sub-table rows unless any row of the key is there (a soft delete
        // keeps them, as one through the core does).
        const key = keyValue(table, write.key);
        const p1 = placeholder(dialect, 1);
        if (table.deadlines !== undefined) {
          const { use, name } = table.deadlines;
          const values: unknown[] = [key];
          let kept = '';
          if (table.live !== undefined && (write.keeps ?? []).length > 0) {
            const each = write.keeps!.map(ref => {
              values.push(ref.useId, ref.name);
              return `(${quote(use)} = ${placeholder(dialect, values.length - 1)} AND ${quote(name)} = ${placeholder(dialect, values.length)})`;
            });
            kept = ` AND NOT (EXISTS (SELECT 1 FROM ${quote(table.table)} WHERE ${quote(table.key.column)} = ${p1}${softDeleted(table)}) AND (${each.join(' OR ')}))`;
          }
          statements.push({
            text: `DELETE FROM ${quote(table.deadlines.table)} WHERE ${quote(table.deadlines.rowKey)} = ${p1} AND NOT EXISTS (SELECT 1 FROM ${quote(table.table)} WHERE ${quote(table.key.column)} = ${p1}${live(table)})${kept}`,
            values,
          });
        }
        for (const sub of table.uses.flatMap(use => use.tables ?? [])) {
          statements.push({
            text: `DELETE FROM ${quote(sub.table)} WHERE ${quote(sub.row)} = ${p1} AND NOT EXISTS (SELECT 1 FROM ${quote(table.table)} WHERE ${quote(table.key.column)} = ${p1})`,
            values: [key],
          });
        }
        break;
      }
      default:
        throw internal(`the adapter takes no row write of this kind: ${JSON.stringify(write)}`);
    }
  }
  flush();
  if (spend !== undefined) statements.push(spend);
  /** The key of a row a change set names: the command's own for the row a create without an id makes, which the adapter gave one. */
  const keyOfRow = (row: CoreRowRef): string => {
    const key = row.key ?? (row.type === type ? commandKey : null);
    if (key === null || key === undefined) throw internal(`a change set of ${type} names a row of ${row.type} with no key`);
    return key;
  };
  for (const write of changes.subRows ?? []) {
    const key = keyOfRow(write.row);
    if (deleted.has(rowId(write.row.type, key))) continue;
    const table = tableOf(host.layout, write.row.type);
    statements.push(...subRowStatements(table, subTableOf(table, write.useId, write.table), dialect, key, write));
  }
  // On SQLite one command's events share the millisecond the table's
  // default stamps their created_at with, and the queue's claim holds a
  // row's line by created_at then id: each event takes an id of its own,
  // in ascending order, so a row's events are claimed as they were written
  // (D186), as Postgres's clock_timestamp() keeps them.
  const eventIds = dialect === 'sqlite' ? (changes.events ?? []).map(() => crypto.randomUUID()).sort() : [];
  for (const [n, event] of (changes.events ?? []).entries()) {
    const key = keyOfRow(event.row);
    const table = tableOf(host.layout, event.row.type);
    if (table.events === undefined) {
      throw internal(
        `${actionName(command.action)} of ${type} emits ${event.kind} of ${event.useId} on ${event.row.type} ${key}, and ${event.row.type}'s table ${table.table} keeps no event queue in the behaviors' layout: a behavior whose declaration lists its events gives its table one (D104)`
      );
    }
    statements.push(eventStatement(table, table.events, dialect, key, event, command.now, eventIds[n]));
  }
  // The rows deleted, by table, so a thousand of them go in a few statements.
  const gone = new Map<RulesTable, { keys: unknown[]; hard: unknown[] }>();
  for (const { table, key, soft } of deleted.values()) {
    let of = gone.get(table);
    if (of === undefined) gone.set(table, (of = { keys: [], hard: [] }));
    of.keys.push(keyValue(table, key));
    if (!soft) of.hard.push(keyValue(table, key));
  }
  for (const [table, { keys, hard }] of gone) {
    if (table.deadlines !== undefined) statements.push(...deletesAmong(dialect, table.deadlines.table, table.deadlines.rowKey, keys));
    for (const sub of table.uses.flatMap(use => use.tables ?? [])) statements.push(...deletesAmong(dialect, sub.table, sub.row, hard));
  }
  // Clears of one deadline that follow one another, which a restore writes
  // for every row it brings back, go together.
  let clears: { readonly table: RulesTable; readonly useId: string; readonly name: string; readonly keys: unknown[] } | undefined;
  const flushClears = (): void => {
    if (clears === undefined) return;
    const q = deadlinesOf(clears.table);
    statements.push(...deletesAmong(dialect, q.table, q.rowKey, clears.keys, [[q.use, clears.useId], [q.name, clears.name]]));
    clears = undefined;
  };
  for (const change of changes.deadlines ?? []) {
    const key = keyOfRow(change.row);
    const row = deleted.get(rowId(change.row.type, key));
    if (row !== undefined && (!row.soft || change.kind !== 'arm')) continue;
    const table = tableOf(host.layout, change.row.type);
    if (change.kind === 'clear') {
      deadlinesOf(table);
      if (clears === undefined || clears.table !== table || clears.useId !== change.useId || clears.name !== change.name) {
        flushClears();
        clears = { table, useId: change.useId, name: change.name, keys: [] };
      }
      clears.keys.push(keyValue(table, key));
      continue;
    }
    flushClears();
    statements.push(...deadlineStatements(table, dialect, key, change));
  }
  flushClears();
  return statements;
}

/** The sets of a held write with the version and the fences they move, as an update's. */
function heldSets(table: RulesTable, sets: readonly HeldSet[]): HeldSet[] {
  const out = [...sets];
  if (table.version !== '') out.push({ column: table.version, sql: `${quote(table.version)} + 1` });
  const assigned = new Set(sets.map(set => set.column));
  for (const fence of fencesMoved(table.fences, assigned, out.length > 0)) out.push({ column: fence, sql: `${quote(fence)} + 1` });
  return out;
}

/**
 * The caller's encoded columns of a restore, less those whose field a
 * behavior set otherwise (#1360): the patch a use lands on the row it
 * restores wins over the caller's own (a parent that is not live, set to
 * none), where an update's caller has no such rival.
 */
function restoredOwn(table: RulesTable, command: CoreCommand, own: Readonly<Record<string, unknown>>, encoded: Readonly<Record<string, unknown>> | undefined): Readonly<Record<string, unknown>> | undefined {
  if (encoded === undefined || command.action.kind !== 'restore') return encoded;
  const asked = command.action.patch ?? {};
  const lost = new Set(table.own.filter(column => column.field in own && (!(column.field in asked) || canonicalJson(own[column.field] ?? null) !== canonicalJson(asked[column.field] ?? null))).map(column => column.column));
  return Object.fromEntries(Object.entries(encoded).filter(([column]) => !lost.has(column)));
}

/**
 * The statement of one sub-table row write: an insert of the row's key,
 * the sub-row's key and each value the change names, by the layout's
 * field order, that adds the row unless it is there and must add one; an
 * update of the values it names, which must change one; nothing for an
 * update that names none; a delete that must change one. A statement that
 * changes another number moves the unit: only a raw SQL write of the
 * sub-table, which moves no version, can make it. A value the table has no
 * field for, the key's among them, refuses the command as internal.
 */
function subRowStatements(table: RulesTable, sub: RulesSubTable, dialect: RulesDialect, key: string, write: CoreSubRowWrite): RulesStatement[] {
  const p = (n: number) => placeholder(dialect, n);
  const where = `${quote(sub.row)} = ${p(1)} AND ${quote(sub.key.column)} = ${p(2)}`;
  const keys: unknown[] = [keyValue(table, key), write.key];
  const change = write.change;
  const assigned = (values: Readonly<Record<string, unknown>>): (readonly [string, unknown])[] => {
    for (const name of Object.keys(values)) {
      if (!sub.fields.some(field => field.name === name)) throw internal(`sub-table ${sub.table} has no field ${name}`);
    }
    return sub.fields.filter(field => field.name in values).map(field => [field.column, toColumn(values[field.name], field, table, dialect)] as const);
  };
  switch (change.kind) {
    case 'insert': {
      const columns = assigned(change.values ?? {});
      const names = [sub.row, sub.key.column, ...columns.map(([column]) => column)].map(quote).join(', ');
      const placeholders = [...keys, ...columns].map((_, i) => p(i + 1)).join(', ');
      const conflict = `${quote(sub.row)}, ${quote(sub.key.column)}`;
      return [{ text: `INSERT INTO ${quote(sub.table)} (${names}) VALUES (${placeholders}) ON CONFLICT (${conflict}) DO NOTHING`, values: [...keys, ...columns.map(([, value]) => value)], expect: 1 }];
    }
    case 'update': {
      const columns = assigned(change.values ?? {});
      if (columns.length === 0) return [];
      const sets = columns.map(([column], i) => `${quote(column)} = ${p(i + 3)}`).join(', ');
      return [{ text: `UPDATE ${quote(sub.table)} SET ${sets} WHERE ${where}`, values: [...keys, ...columns.map(([, value]) => value)], expect: 1 }];
    }
    case 'delete':
      return [{ text: `DELETE FROM ${quote(sub.table)} WHERE ${where}`, values: keys, expect: 1 }];
    default:
      throw internal(`the adapter takes no sub-table row change of this kind: ${JSON.stringify(change)}`);
  }
}

/**
 * The statement of one event a behavior emits (D104): an insert of a
 * message of the table's event queue, the row's key bound as the key
 * column binds it, the use, the kind, the command's time in epoch
 * milliseconds and the payload's JSON text, NULL for a null payload. On
 * Postgres its due_at and created_at are clock_timestamp(), statement by
 * statement, so one unit's events of a row keep their order in the
 * queue's claim, by created_at and then id; on SQLite and D1 the table's
 * defaults stamp them to the millisecond. An insert changes one row
 * whatever else holds the table, so it has no fence.
 */
function eventStatement(table: RulesTable, q: RulesEvents, dialect: RulesDialect, key: string, event: CoreOutboxEvent, now: number, id?: string): RulesStatement {
  const payload = event.payload === null || event.payload === undefined ? null : JSON.stringify(event.payload);
  const columns = [q.rowKey, q.use, q.kind, q.at, q.payload].map(quote);
  const values = [keyValue(table, key), event.useId, event.kind, now, payload];
  if (dialect === 'postgres') {
    return { text: `INSERT INTO ${quote(q.table)} (${[...columns, '"due_at"', '"created_at"'].join(', ')}) VALUES ($1, $2, $3, $4, $5::jsonb, clock_timestamp(), clock_timestamp())`, values };
  }
  // On SQLite, the message's id in the command's order of its events (D186).
  if (id === undefined) return { text: `INSERT INTO ${quote(q.table)} (${columns.join(', ')}) VALUES (?1, ?2, ?3, ?4, ?5)`, values };
  return { text: `INSERT INTO ${quote(q.table)} (${[...columns, '"id"'].join(', ')}) VALUES (?1, ?2, ?3, ?4, ?5, ?6)`, values: [...values, id] };
}

/**
 * The statements of one deadline change, on the table's deadline queue: an
 * arm deletes the key's messages, ready, claimed or dead, so a worker's
 * claim on an older arming spends nothing and is lost and a dead arming
 * the new one supersedes goes, and inserts the new one, due at its time; a
 * clear deletes them. The live unique index of the queue holds one message
 * per row, use and name, and an operator's retry of its dead messages
 * never meets a live one of the same deadline.
 */
function deadlineStatements(table: RulesTable, dialect: RulesDialect, key: string, change: CoreDeadlineChange): RulesStatement[] {
  const q = deadlinesOf(table);
  const p = (n: number) => placeholder(dialect, n);
  const live = { text: `DELETE FROM ${quote(q.table)} WHERE ${quote(q.rowKey)} = ${p(1)} AND ${quote(q.use)} = ${p(2)} AND ${quote(q.name)} = ${p(3)}` };
  switch (change.kind) {
    case 'arm': {
      const payload = change.payload === null || change.payload === undefined ? null : JSON.stringify(change.payload);
      const columns = [q.rowKey, q.use, q.name, q.at, q.payload, 'due_at'].map(quote).join(', ');
      const values = dialect === 'postgres' ? `$1, $2, $3, $4, $5::jsonb, to_timestamp($4::bigint / 1000.0)` : `?1, ?2, ?3, ?4, ?5, strftime('%Y-%m-%dT%H:%M:%fZ', ?4 / 1000.0, 'unixepoch')`;
      return [
        { ...live, values: [keyValue(table, key), change.useId, change.name] },
        { text: `INSERT INTO ${quote(q.table)} (${columns}) VALUES (${values})`, values: [keyValue(table, key), change.useId, change.name, change.at, payload] },
      ];
    }
    case 'clear':
      return [{ ...live, values: [keyValue(table, key), change.useId, change.name] }];
    default:
      throw internal(`the adapter takes no deadline change of this kind: ${JSON.stringify(change)}`);
  }
}

/**
 * The own columns a write sets: the caller's encoded columns for the
 * command's own row, then each own field of the change set by the layout's
 * column that they do not name: an operation's write of the row's own
 * fields (Revisions' approve, D103's step 4) beside the audit stamps its
 * caller encoded. A null for a field the table has no column for clears
 * nothing, as a merge patch's null for a member the document lacks; a
 * value for one refuses the command as internal.
 */
function ownColumns(table: RulesTable, dialect: RulesDialect, own: Readonly<Record<string, unknown>> | undefined, encoded: Readonly<Record<string, unknown>> | undefined): (readonly [string, unknown])[] {
  const out: (readonly [string, unknown])[] = Object.entries(encoded ?? {});
  const named = new Set(out.map(([column]) => column));
  for (const [field, value] of Object.entries(own ?? {})) {
    const column = table.own.find(c => c.field === field);
    if (column === undefined) {
      if (value === null) continue;
      throw internal(`${table.type} has no own field ${field} in the behaviors' layout`);
    }
    if (named.has(column.column)) continue;
    out.push([column.column, toColumn(value, column, table, dialect)]);
  }
  return out;
}

/** The owned columns a write sets, each use's declared field by its layout column; null clears one. */
function ownedColumns(table: RulesTable, dialect: RulesDialect, owned: Readonly<Record<string, Readonly<Record<string, unknown>>>> | undefined): (readonly [string, unknown])[] {
  const out: (readonly [string, unknown])[] = [];
  for (const [useId, fields] of Object.entries(owned ?? {})) {
    const use = table.uses.find(u => u.id === useId);
    if (use === undefined) throw internal(`${table.type} has no use ${useId} in the behaviors' layout`);
    for (const [name, value] of Object.entries(fields)) {
      const field = use.fields.find(f => f.name === name);
      if (field === undefined) throw internal(`${table.type}'s use ${useId} (${use.behavior}) has no field ${name} in the behaviors' layout`);
      out.push([field.column, toColumn(value, field, table, dialect)]);
    }
  }
  return out;
}

/**
 * The database's clock as an update stamps a row with it, sqlutil's
 * StampNow: on Postgres the statement's time, later than every earlier
 * statement of its transaction and so than the row's insert; on SQLite
 * its 'now', the statement's, in the form of its default.
 */
function stampNow(dialect: RulesDialect): string {
  return dialect === 'postgres' ? 'statement_timestamp()' : "strftime('%Y-%m-%dT%H:%M:%fZ', 'now')";
}

/** The nth placeholder in the store's dialect: $n on Postgres, ?n on SQLite and D1. */
function placeholder(dialect: RulesDialect, n: number): string {
  return dialect === 'postgres' ? `$${n}` : `?${n}`;
}

/**
 * A row key as its column binds it: a UUID's hyphenated text, any other key
 * its text. A key that is no UUID, for a UUID-keyed table, is the caller's:
 * invalid_argument (400), worded as the Go and Rust adapters word it (#587),
 * not a failure of the host's.
 */
function keyValue(table: RulesTable, key: string): unknown {
  if (!UUID_TYPES.has(table.key.type)) return key;
  if (uuidValue(key) === undefined) {
    throw new RulesRefusal({ code: 'invalid_argument', status: 400, class: 'EngineError', message: `${table.type}'s key ${JSON.stringify(key)} is no UUID, hyphenated or base62` });
  }
  return uuidToDb(key);
}

/** The IR type of a column that holds JSON (D103): JSONB on Postgres, its JSON text on SQLite. */
const JSON_TYPE = 'Generic.JSON';

/** The IR type of a BIGINT column (D104): a number to the core, which pg reads as its text unless the pool parses it. */
const INT64_TYPE = 'Generic.Int64';

/**
 * A value of the core's as its column binds it: null for none; a
 * timestamp's epoch milliseconds as a Date on Postgres and its ISO text on
 * SQLite; a wall date-time's canonical text; a UUID's hyphenated text; a
 * list of UUIDs (an @audience table's
 * ids, D156) as an array of their hyphenated texts on Postgres, which pg
 * binds as a uuid[], and its JSON text on SQLite; a JSON column's value,
 * whatever it is, as its JSON text, and an object or array in any other
 * column so too
 * (which Postgres casts to a JSON column, and which pg would otherwise bind
 * as an array); a boolean as 1 or 0 on SQLite.
 */
function toColumn(value: unknown, column: RulesColumn, table: RulesTable, dialect: RulesDialect): unknown {
  if (value === null || value === undefined) return null;
  if (column.convert === 'epochMillis') {
    const date = new Date(typeof value === 'number' ? value : Number(value));
    if (Number.isNaN(date.getTime())) throw internal(`${table.type}.${column.field}: ${JSON.stringify(value)} is no epoch milliseconds`);
    return dialect === 'postgres' ? date : date.toISOString();
  }
  if (column.convert === 'localDateTime') {
    const wall = typeof value === 'string' ? wallDateTimeText(value) : undefined;
    if (wall === undefined) throw internal(`${table.type}.${column.field}: ${JSON.stringify(value)} is no wall date-time`);
    return wall;
  }
  if (column.type === JSON_TYPE) return JSON.stringify(value);
  if (UUID_TYPES.has(column.type) && (column.list || Array.isArray(value))) {
    if (!Array.isArray(value)) throw internal(`${table.type}.${column.field}: ${JSON.stringify(value)} is no list of UUIDs`);
    const ids = value.map(id => (id === null || id === undefined ? null : uuidToDb(id)));
    return dialect === 'postgres' ? ids : JSON.stringify(ids);
  }
  if (column.list && Array.isArray(value)) {
    if (dialect === 'sqlite') return JSON.stringify(value);
    const isScalarType = column.type === 'string' || column.type === 'number' || column.type === 'boolean' || column.type.includes('.');
    const allStrings = value.length > 0 && value.every(item => item === null || item === undefined || typeof item === 'string');
    if (isScalarType || allStrings) return value;
  }
  if (UUID_TYPES.has(column.type) && typeof value === 'string') return uuidToDb(value);
  if (typeof value === 'object') return JSON.stringify(value);
  if (typeof value === 'boolean' && dialect === 'sqlite') return value ? 1 : 0;
  return value;
}

/**
 * A column's value as the core holds it: undefined for NULL, which the
 * row leaves absent; a timestamp as epoch milliseconds, from a Date on
 * Postgres and from ISO text on SQLite; a wall date-time as its canonical
 * text, from a TIMESTAMP's Date or text; a UUID as its base62 wire form,
 * and a list of UUIDs (an @audience table's ids, D156) as a list of them; a
 * boolean column's 1 or 0 as a boolean on SQLite; a JSON column's SQLite
 * text as the JSON it holds (pg reads a JSONB column already parsed, so on
 * Postgres its value is taken as it is, a string among them); a BIGINT pg
 * reads as a bigint, or as its text (a Generic.Int64 column on a pool that
 * does not parse it), as a number.
 */
function fromColumn(value: unknown, column: RulesColumn, table: RulesTable, dialect: RulesDialect): unknown {
  if (value === null || value === undefined) return undefined;
  if (column.type === JSON_TYPE && dialect === 'sqlite' && typeof value === 'string') {
    try {
      return JSON.parse(value);
    } catch {
      return value;
    }
  }
  if (column.convert === 'epochMillis') {
    const millis = value instanceof Date ? value.getTime() : typeof value === 'number' ? value : typeof value === 'bigint' ? Number(value) : Date.parse(String(value));
    if (Number.isNaN(millis)) throw internal(`${table.type}.${column.field}: ${JSON.stringify(String(value))} is no timestamp`);
    return millis;
  }
  if (column.convert === 'localDateTime') {
    const wall = value instanceof Date ? localDateTimeOfDate(value) : wallDateTimeText(String(value));
    if (wall === undefined) throw internal(`${table.type}.${column.field}: ${JSON.stringify(String(value))} is no wall date-time`);
    return wall;
  }
  if (UUID_TYPES.has(column.type) && (column.list || Array.isArray(value))) return uuidsFromDb(value, column, table);
  if (UUID_TYPES.has(column.type)) return uuidFromDb(value);
  if (column.list && dialect === 'sqlite' && typeof value === 'string') {
    try {
      return JSON.parse(value);
    } catch {
      return value;
    }
  }
  if (column.type === 'boolean' && typeof value === 'number') return value !== 0;
  if (typeof value === 'bigint') return Number(value);
  if (column.type === INT64_TYPE && typeof value === 'string' && /^-?[0-9]+$/.test(value)) return Number(value);
  if (value instanceof Date) return value.toISOString();
  return value;
}

/**
 * A list of UUIDs a column holds as the core holds it, each as its base62
 * wire form: pg reads a uuid[] as an array of hyphenated texts, and
 * SQLite's column holds the JSON text of one.
 */
function uuidsFromDb(value: unknown, column: RulesColumn, table: RulesTable): unknown[] {
  let list = value;
  if (typeof value === 'string') {
    try {
      list = JSON.parse(value);
    } catch {
      list = undefined;
    }
  }
  if (!Array.isArray(list)) throw internal(`${table.type}.${column.field}: ${JSON.stringify(String(value))} is no list of UUIDs`);
  return list.map(id => (id === null || id === undefined ? null : uuidFromDb(id)));
}

/**
 * The refusal of a command whose row kept moving: busy, 503, of the class
 * EngineError (D58), in the reference host's words
 * (superschematic-rules-testkit's MemoryHost), so every adapter refuses it
 * alike.
 */
export function busyRefusal(type: string, command: CoreCommand, attempts: number): CoreRefusal {
  const action = command.action;
  const name = actionName(action);
  const key = 'key' in action ? ` ${action.key}` : action.kind === 'create' && action.id ? ` ${action.id}` : '';
  return {
    code: 'busy',
    status: 503,
    class: 'EngineError',
    message: `${name} of ${type}${key}: the row kept moving while the command ran; it ran ${attempts} times and nothing was written, so it may be tried again`,
  };
}

/**
 * A refusal of the core's, thrown as the runtime's problem: its status,
 * code, message and details as the core gave them, and the engine's class
 * for it, so a route answers it as any other problem and a client branches
 * on code (vetoed, then details.vetoCode).
 */
export class RulesRefusal extends HttpProblem {
  /** The engine's class for the refusal: BehaviorVetoError, InstanceValidationError, OperationParamsError, ... */
  readonly class: string;
  /** The refusal as the core returned it. */
  readonly refusal: CoreRefusal;

  constructor(refusal: CoreRefusal, options: { readonly cause?: unknown } = {}) {
    // The class rides as an extension, so a served problem keeps it as the
    // core's error JSON does.
    super(refusal.status, refusal.message, { code: refusal.code, details: refusal.details, extensions: { class: refusal.class }, ...options });
    this.name = 'RulesRefusal';
    this.class = refusal.class;
    this.refusal = refusal;
  }
}

// ---- The repositories ----

/** What a behavior's operation on a repository takes beside its key and parameters. */
export interface RulesCallOptions<Preconditions = Readonly<Record<string, unknown>>> {
  /** The caller the core checks a behavior's permissions against; the ORM's acting user, holding no permissions, unless set. */
  readonly caller?: CoreCaller;
  /**
   * What the caller asserts of the row, each use's entry by its use id
   * (D16, D104): Lease's fencing token, { Lease: { token } }, which its
   * guard holds the operation to. The generated orm.ts types it per table
   * (<Type>Preconditions); absent for none.
   */
  readonly preconditions?: Preconditions;
}

/**
 * The methods a use's operations add to a table's repository under the
 * use's id: each operation's (key, params, options) to its result. The
 * generated orm.ts types each operation's parameters and result from its
 * declaration, as orm.order.status's
 * UseOperations<{ transition: { params: { to: 'draft' | 'paid' }; result: { from: string; to: string } } }, string>,
 * and the preconditions its options take by the table's uses
 * (<Type>Preconditions, D104).
 */
export type UseOperations<Ops extends Record<string, { readonly params: unknown; readonly result: unknown }>, Key = string, Preconditions = Readonly<Record<string, unknown>>> = {
  readonly [Name in keyof Ops]: (key: Key, params: Ops[Name]['params'], options?: RulesCallOptions<Preconditions>) => Promise<Ops[Name]['result']>;
};

/**
 * The view a use whose behavior declares fields the core's read computes
 * (Comments' unread, each reader's own; Rollups' values; Dependencies'
 * blocked) adds under the use's member, beside its operations (#713,
 * #812): view(key, options) reads the row through the core's read as the
 * caller, so a count leaves out the rows the caller may not read, and
 * resolves to those fields, as the generated orm.ts names and types them,
 * UseView<'unread', string, { readonly unread?: number }>. It writes
 * nothing.
 */
export type UseView<Fields extends string, Key = string, Values extends { readonly [Name in Fields]?: unknown } = { readonly [Name in Fields]?: unknown }> = {
  readonly view: (key: Key, options?: RulesTableCallOptions) => Promise<Values>;
};

/** What a behavior's operation of the table as a whole on a repository takes beside its parameters (D104): no preconditions, which only a row's command presents. */
export interface RulesTableCallOptions {
  /** The caller the core checks a behavior's permissions against; the ORM's acting user, holding no permissions, unless set. */
  readonly caller?: CoreCaller;
}

/**
 * The methods a use's operations of the table as a whole (D104) add to a
 * table's repository under the use's member, beside its operations of a
 * row: each operation's (params, options) to its result, with no key. The
 * generated orm.ts types each from its declaration, as orm.account.pool's
 * TableOperations<{ pick: { params: { exclude?: string[] }; result: { member: ... } } }>.
 */
export type TableOperations<Ops extends Record<string, { readonly params: unknown; readonly result: unknown }>> = {
  readonly [Name in keyof Ops]: (params: Ops[Name]['params'], options?: RulesTableCallOptions) => Promise<Ops[Name]['result']>;
};

/** What a repository's runDeadline takes beside the deadline. */
export interface RunDeadlineOptions {
  /** The worker's claim of the deadline's message, which the unit that applies the change set completes; absent, the arming at the deadline's time is spent. */
  readonly claim?: DeadlineClaim;
  /** The caller the deadline's command runs as; the ORM's acting user, holding no permissions, unless set. */
  readonly caller?: CoreCaller;
}

/**
 * The method a repository of a table whose behaviors arm deadlines has
 * (D103): runs a due deadline, a message of the table's deadline queue as
 * a worker claimed it, through the behaviors' core in the repository's
 * transaction (one it opens when it has none), and resolves to whether it
 * ran (DeadlineRun). The generated <Type>Repository adds it.
 */
export interface BehaviorDeadlines<Key = string> {
  runDeadline(deadline: { readonly rowKey: Key; readonly useId: string; readonly name: string; readonly at: number; readonly payload?: unknown }, options?: RunDeadlineOptions): Promise<DeadlineRun>;
}

/** What a repository's runChange takes beside the change. */
export interface RunChangeOptions {
  /** The worker's claim of the change's message, which the unit that applies the change set completes; absent, nothing is spent. */
  readonly claim?: DeadlineClaim;
  /** The caller the change's command runs as; the ORM's acting user, holding no permissions, unless set. */
  readonly caller?: CoreCaller;
}

/**
 * The method a repository of a table whose writes its behaviors hear has
 * (D103): runs a change of a row, a message of the table's change queue as
 * a worker claimed it, through the behaviors' core in the repository's
 * transaction (one it opens when it has none), and resolves to whether it
 * ran (ChangeRun). The generated <Type>Repository adds it.
 */
export interface BehaviorChanges<Key = string> {
  runChange(change: { readonly rowKey: Key; readonly write: string; readonly at: number | string; readonly before?: unknown; readonly after?: unknown }, options?: RunChangeOptions): Promise<ChangeRun>;
}

/** What a repository's runEvent takes beside the event and the handler. */
export interface RunEventOptions {
  /** The worker's claim of the event's message, which runEvent spends before it runs the handler; absent, nothing is spent. */
  readonly claim?: DeadlineClaim;
}

/**
 * The method a repository of a table whose behaviors emit events has
 * (D104): spends a worker's claim of a message of the table's event queue
 * and runs handle in the repository's transaction (one it opens when it
 * has none), both or neither: handle's rejection rolls the spend back, for
 * the worker to fail the message; a lost claim runs nothing. The event is
 * the message as the worker claimed it, which the claim alone spends. The
 * generated <Type>Repository adds it.
 */
export interface BehaviorEvents<Key = string> {
  runEvent(
    event: { readonly rowKey: Key; readonly useId: string; readonly kind: string; readonly at: number | string; readonly payload?: unknown },
    options: RunEventOptions,
    handle: () => Promise<void>
  ): Promise<EventRun>;
}

/**
 * A repository with no upserts: a table whose behaviors keep sub-tables or
 * arm deadlines has none (D103), since an upsert's insert applies no change
 * set and the core's create of such a row writes more than the row.
 */
export type WithoutUpserts<R> = Omit<R, 'upsertOne' | 'upsertOneResult' | 'upsertMany'>;

/**
 * A core that load makes when a repository first runs a command, so a
 * database whose orm.ts embeds a layout instantiates its core only when a
 * behavior first runs: the generated createOrm passes @superschematic/rules's
 * initSync.
 */
export function lazyCore(load: () => RulesCore): RulesCore {
  let core: RulesCore | undefined;
  const loaded = (): RulesCore => (core ??= load());
  return {
    run: (spec, command, answers) => loaded().run(spec, command, answers),
    check: specs => loaded().check?.(specs) ?? specs.map(() => null),
    declare: declarations => loaded().declare?.(declarations) ?? [],
    declarations: () => loaded().declarations?.() ?? [],
  };
}

/**
 * The options the generated createOrm passes ormOf for a database whose
 * orm.ts embeds a layout: options as createOrm takes them, a user's id, null
 * or OrmOptions, with the core it names, or one load makes on first use
 * (lazyCore).
 */
export function withRulesCore(options: string | null | undefined | OrmOptions, load: () => RulesCore): OrmOptions {
  const opts: OrmOptions = typeof options === 'object' && options !== null ? options : { user: options };
  return { ...opts, rules: opts.rules ?? lazyCore(load) };
}
