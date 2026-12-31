import { accessCallerOf, currentAccess, isMember, type AccessCaller, type Caller } from './caller.js';
import { currentConformance, recordConformanceAction } from './conformance.js';
import {
  AUDIT_HASH_VERSION,
  AuditSigner,
  GENESIS_HASH,
  GLOBAL_SCOPE_ID,
  canonicalJson,
  computeCheckpointDigest,
  computeEntryHash,
  formatUtcMicros,
  parseUtcMicros,
  toStoragePrecision,
  verifyChain,
  type ChainEntry,
  type ChainExportBundle,
  type ChainVerificationResult,
  type SignedChainCheckpoint,
  type VerifyChainOptions,
} from './audit.js';
import { NoTenantError, currentTenant, isSystemBypass, isTenantContext, type TenantContext } from './tenancy.js';
import { covers, type GrantReach } from './auth.js';
import { sha256Hex } from './sha256.js';
import { FieldEncryptionError } from './fieldcrypt-error.js';
import { canonicalJson as fieldCanonicalJson, isFieldKeyring, parseWebFieldKeys, type FieldCell, type FieldKeyringLike, type FieldKeys } from './fieldcrypt-web.js';
import { columnKey, decodeRow, decodeValue, decodeVector, encodeParam, vectorDistance, type RowField } from './pgcodec.js';
import { queriesOf, type QueryDefinition, type QueryTenantScope } from './queries.js';
import { HOLDS, SEAT, type SeatFilter } from './row-rule.js';
import { FORMULAS_CALLER, type FormulaRunner, type FormulaSettling } from './rules-formulas.js';
import { execute, postgresRulesStore, prepareCreate, sqliteRulesStore, tenantRulesStore, runChange, runCreate, runDeadline, runDelete, runRestore, runTableOperation, runUpdate, spendEvent, RulesRefusal, RulesVersionConflictError, type ChangeRun, type CoreCaller, type DeadlineRun, type EventRun, type ExecuteOptions, type RuleListOp, type RulesCallOptions, type RulesCore, type RulesColumn, type RulesHost, type RulesLayout, type RulesTable, type RulesTableCallOptions, type PermissionsLookup, type RunChangeOptions, type RunDeadlineOptions, type RunEventOptions, type RulesStore } from './rules.js';
import { parseArray } from './pgtext.js';
import { formatDuration, parseDuration } from './queue-core.js';
import { queueWakeKey, wakeAfterEnqueue } from './queue-wake.js';
import type { SearchableDefinition } from './search-tables.js';
import { rowFeatureMembers, type AttachmentsDefinition, type RowFeatureHost, type RowReferencesDefinition } from './rowfeatures.js';
import { mentionedPeople, mentionsDefinitionOf, mentionsOf, mentionsUnread } from './mentions.js';
import { MEMBERS_PRINCIPAL, isMembersPrincipal, marksGuests, type PeopleDefinition, type ShareDefinition } from './share.js';
import { likePattern, searchTerms } from './search.js';
import { SecretValue, revealed } from './secret.js';
import { base62UUID, isHyphenatedUUID, uuidFromDb, uuidToDb, uuidV7, uuidValue } from './uuid.js';
import type { CalendarSourceDefinition } from './calendar.js';
import type { SqlDatabase } from './d1.js';
import { CHECK_VIOLATION, databaseError } from './database-error.js';
import { SchemaBindingError, boundExtensionSchemasOf, boundSchemaOf, runTransaction, schemaPool } from './schema-binding.js';
import { BehaviorSignalCollector, reportBehaviorSignals, type BehaviorSignal, type BehaviorSignalHook } from './behavior-signal.js';
import { BehaviorWakeCollector, reportBehaviorWakes, type BehaviorWake, type BehaviorWakeHook } from './behavior-wake.js';

/*
The generated repositories' runtime (D79): a DB service's TypeScript types
package carries each table as data in its ./orm entry, its columns, what
each holds, and its statements on Postgres, which the generator writes from
the one source the Go ORM's come from (internal/generator/sqlutil). ormOf
runs them over a pg Pool, filling each statement as the Go ORM fills it, in
the same order, so the two languages run the same SQL: a test holds them to
it statement for statement.

A repository reads and writes a table's rows through the value codec
(./pgcodec): a row is the table's columns by member, a to-one relation's
foreign key as <field>Id, a UUID in its base62 wire form, a BIGINT a number,
a TIMESTAMPTZ a Date, a DATE its YYYY-MM-DD text, a JSON column its value.

The acting user stamps createdBy, updatedBy and deletedBy. An ORM opened
with no user of its own, as an API's Deps.orm is, acts as the caller of the
operation being run (D87): a generated router runs each implementation
within its caller (./caller), so an operation's writes record who called,
and a job's, a worker's and a manual route's record no one.
orm.withUser(id) or orm.as(principal) returns the ORM acting as that user,
or as no one for null, wherever it runs, and orm.asSystem() as the
database's system actor, which a job's or a worker's writes act as. A
write the Go ORM refuses without one, a create of a table with createdBy
and any delete of a soft-deletable table, throws NoUserError here too, and
so does an update of a table with updatedBy when the DB service sets
requireUpdatedBy. updatedAt is the database's time of each update, as
createdAt is its default's, so the host's clock stamps neither.

An import gives a row the times it was made and last written at in another
system (#1044): createOne(input, { import: { createdAt, updatedAt } })
writes the row's createdAt and updatedAt as given, updatedAt the createdAt
when it gives none. Only a caller holding the DB service's
outputs.sql.importPermission may: the definition names it
(importPermission), and the repository's caller, the ORM's behavior caller
(withBehaviorCaller), must hold it, as the behaviors' core holds a caller
to a permission. A definition that names none lets nobody, and the acting
user grants nothing, the system actor among them. A create that gives
times without it throws ImportForbiddenError and writes nothing: it is
never written at the clock's time instead. A time is a valid Date, not
after the host's clock, and updatedAt is not before createdAt. createMany
and the upserts take no times.

A soft-deletable table, one with deletedAt, stamps deletedAt (and
deletedBy) on deleteOne and deleteMany, and leaves its deleted rows out of
every read unless the options include them; hardDeleteOne removes a row,
and restore(id, patch) clears a deleted row's deletedAt and deletedBy, held
to what deleteOne is (#1042), and sets patch's own fields in the same
statement, held to what updateOne is (#1360). With includeDeleted, a filter
on deletedAt tells the deleted rows from the live ones ({ deletedAt: {
isNull: false } }) or keeps those deleted in a range (#1049). With
deletedOnly, findOne, findMany and findPage read the deleted rows alone,
the last deleted first unless the options order them (#1360). A filter
never drops a member: one on a column that has no filter operators throws,
naming the column.

orm.transaction(fn) runs fn with repositories bound to one connection, and
query and exec for raw SQL on it, and rolls back when fn throws. Its query
takes a pg query config too, so enqueue(tx, queue, message) writes a queue's
message in the transaction. transaction(fn, { isolation, readOnly }) begins
at an isolation level, read only or not, and tx.transaction(fn) nests a
savepoint, which a throw rolls back to without ending the transaction
(D89). query(text, values, { decode: table }), on the ORM and on a
transaction, reads its rows as the table's repository reads them.

upsertOne(input, on, update) inserts a row, or updates the row that holds
its unique key, and returns the row; upsertOneResult returns it with what
the upsert did, inserted, updated or unchanged; and upsertMany(inputs, on,
fields) upserts many rows in one statement, a batch at a time, each row
that holds an input's key taking the input's value of each field, and
returns each input's row and status (D89). With onlyIfChanged, an upsert
leaves a row whose fields already hold the update's values as it was:
unstamped, its triggers unfired, and unchanged. A write that may take more
than one statement runs in a transaction of its own when none is open, and
so does nearest with a vector index's settings (efSearch, iterativeScan,
maxScanTuples, probes, maxProbes), which it sets for the transaction.
findMany(filter, { count: false }) reads the rows without counting them.

A table's Encrypted<T> columns (D85) hold envelopes, which a write seals
and a read opens with the DB service's field keys (createOrm(pool, {
fieldKeys })), bound to the table, the field and the row's key: a create
of such a table generates a UUID key the input leaves unset, a read holds
each value in a SecretValue, and reencrypt reseals the envelopes of an
older key under the current one. No filter holds such a column; updateMany
cannot set one. An upsert seals an insert's under the input's key, and
sets an update's on the row it updates by a second statement, sealed
under that row's key, when the value differs from what the row holds
(D89); on a table that composes behaviors, the core's update of the row
seals and sets it with the update's other fields (D103).

A read selects some members and includes relations (D90), as the Go ORM's
field selection and hydration read them: select lists the members a row
holds, and include loads a to-one relation's row, under the relation's
field, and a one-to-many relation's rows, a @hasMany field's or those of
another table's relation that points at the row, each with what to read of
it in turn. A relation's rows load in one statement for all of a read's
rows, the target's find with no count, and leave a soft-deleted target
out. A filter reaches through a to-one relation, its member the target's
filter, anyOf ORs filters of the same table, and allOf ANDs them (D99), so
two OR groups are two filters of an allOf. not keeps the rows its filter
does not find (#811), a row on which it compares a null among them.

A projection (D90) is read through a repository of its own, which a
table's reads run over the view: getOne, findOne, findMany and findPage.
A view keyed by its source's key over a source with search fields takes a
searchText, which keeps the rows whose source row holds each word (D99).

A table that composes behaviors (D103, ./rules) is in the definition's
layout (rules). Its repository creates, updates and deletes its rows
through the behaviors' core, in a transaction, so each use's initializer,
validation and guards run and its owned columns take the values the core
gives them: createOne, createMany (a create of the core's per row) and
updateOne read each row back after, an update, a delete or an operation of
a key no live row holds throws NotFoundError, and a write of an owned field
is refused (RulesRefusal, invalid_instance). deleteOne stamps a
soft-deletable table's row deleted, and sets a @versioned table's history
actor, as the repository's own deletes do. upsertOne and upsertMany run,
in a transaction, the core's create of each input to its change set,
without applying it (prepareCreate), and insert the row with the owned
fields it gives, so an inserted row holds what createOne would have
written. The update of a row the key already holds runs through the
core's update, as updateOne's does: the upsert's conflict branch holds
for no row, so it locks the row the key holds and writes nothing, its
version and history as they were, and the repository reads the row back
by the key's columns and updates it through the core with the update's
fields, upsertMany's taken from each input in the inputs' order, as the
repository's caller, so the rules each use holds an update to, Constants'
and StateRules' (D104), hold it, its version moves once, and a refusal of
the core's writes nothing of the upsert. Only if changed, a row whose
fields already hold the update's values, as the database compares them,
is read back as it was, unchanged, and the core runs nothing. A key over
an expression cannot find the row, so an upsert on one whose update sets
a field is refused, as is an update that names an owned field, before
anything is written; one that sets no field leaves the row as it was.
updateMany and deleteMany do not go through the core. Each use's
operations are members under the use's member, its field or, for a use the
table implements, the behavior (orm.order.status.transition(key, { to:
'paid' }), orm.ticket.timers.fireTimer(key, { deadline: 'respond' })), run
as the acting user with no permissions unless the call names its caller,
each stamping updatedAt and updatedBy on the row it writes.
orm.withBehaviorCaller({ subject, permissions }) runs every command of the
ORM's repositories and transactions as that caller instead, a create's, an
update's and a delete's through the core among them, so an update that
needs a permission a behavior's config names (Constants' and StateRules'
permission, D104) can hold it; the acting user still stamps the audit
fields. A table whose behaviors keep sub-tables or arm deadlines has no
upserts: an upsert's insert applies no change set, and the core's create
of such a row writes its sub-table rows and arms its deadlines. Its
repository's runDeadline runs a due deadline, as a behavior worker claimed
it, through the core in a transaction (./rules, runDeadline). A table
whose writes its behaviors hear keeps a change queue its trigger writes on
every write of a row, the repositories' own and updateMany's,
deleteMany's and hardDeleteOne's among them, and its repository's
runChange runs one, as a behavior worker claimed it, through the core in a
transaction (./rules, runChange): so a bulk or hard write, and a raw SQL
write, arms and clears its deadlines after its commit, when the worker
runs its change. A table whose behaviors emit events keeps them in an
event queue (D104), and its repository's runEvent spends a behavior
worker's claim of one in the transaction that runs the project's handler,
so the handler's writes and the completion commit together or not at
all (./rules, spendEvent). A raw SQL write of an owned column or a sub-table row is
never refused (D103). updateOne, deleteOne and each operation take the
caller's preconditions (D16, D104) in their options, each use's entry by
its use id (orm.job.updateOne(key, { title }, { preconditions: { Lease: {
token } } })), which the core checks before it reads the row and the use's
guard holds the write to; a table that composes no behaviors throws for
any, since nothing would check them.

The @versioned history readers (getVersion, getVersions, listVersions,
getAsOf, listAsOfBy, pruneHistory) read each version's JSON/JSONB image
through decodeRow, enforcing per-record access and tenant scoping; pruneHistory
runs the generated Postgres prune function (and refuses on SQLite).

An ORM opened with a schema (OrmOptions.schema, #1094) runs every
statement in a transaction whose first statement sets the transaction's
search_path to that schema alone (./schema-binding): a transaction of its
own, a nested one's savepoints, a write of more than one statement, and a
single statement, a raw query's among them, which it wraps in one. A
tenant's set_config follows the search_path in the same transaction. The
name is checked when the ORM is opened, and SchemaBindingError is thrown
there, before any statement: for a name that is no schema's, for none
where requireSchema says one is required, and for a definition of
SQLite's, which has no schemas. Without a schema the statements and their
transactions are what they were.

An ORM opened with onBehaviorWake (#1095, ./behavior-wake) reports the
behavior queues a transaction wrote messages to once it has committed: a
behavior's command notes each deadline it armed, each event it emitted and
each row it wrote of a table that keeps a change queue, as its unit
applies; a savepoint that is rolled back drops what was noted in it; and
the hook is called once, after COMMIT and after the connection is back in
the pool, with the earliest due time of each queue. A transaction that
rolls back, or whose COMMIT fails, reports nothing. A behavior's command
always runs in a transaction, the caller's or one of its own, so every
such write is reported at the commit of the transaction that holds it.
*/

/** A column of a table, as a types package's ./orm entry describes it: a RowField, and what the repositories write and filter. */
export interface TableColumn extends RowField {
  /** The schema field the column stores: a to-one relation's field for its foreign key, "customer" for customerId. */
  readonly field: string;
  /** The column qualified by its table, as a condition and an order name it. */
  readonly qualified: string;
  /** The one kind of JSON value a JSON column holds, which its CHECK holds it to: null is no value of it. Unset for a column of any JSON value. */
  readonly jsonKind?: 'array' | 'object';
  /** The primary key. */
  readonly key?: boolean;
  /** A column the database fills unless a write sets it (AutoGenerate). */
  readonly auto?: boolean;
  /** 7 for a key whose new values are version 7 UUIDs, which begin with the time; unset for version 4. */
  readonly uuidVersion?: 7;
  /** Internal metadata, such as _version, which no write sets. */
  readonly internal?: boolean;
  /** The audit field the column is. */
  readonly audit?: 'createdAt' | 'updatedAt' | 'createdBy' | 'updatedBy' | 'deletedAt' | 'deletedBy';
  /** The target type of a to-one relation, whose key the column holds. */
  readonly relation?: string;
  /** The foreign key of a plain ID (ForeignKey), and of a relation that holds fields equal on both rows (within). */
  readonly link?: ColumnLink;
  /** The schema's default, which a create that leaves the member unset writes. */
  readonly default?: unknown;
  /** The operations of the column's filter, in the order their conditions are written. */
  readonly filter?: readonly string[];
  /** A column findPage orders by. One that is not required may be null, and its nulls come last in either direction (D112). */
  readonly sortable?: boolean;
  /** An Encrypted<T> field's column, which holds its envelope (D85, #661). */
  readonly encrypted?: boolean;
  /** The v2 envelope type tag for a non-string Encrypted<T> column (#661); unset for v1 strings. */
  readonly encryptedTag?: string;
  /** Companion `<col>_bidx` column (quoted) for a @blindIndex Encrypted<T> column (#661). */
  readonly blindIndexColumn?: string;
  /** Companion `<col>_bidx` column qualified by table for equality filters (#661). */
  readonly blindIndexQualified?: string;
  /** A vector(n) column's n, the length of the vectors nearest takes (D84). */
  readonly dimensions?: number;
  /** The format, of the column or a value %s, an upsert only if changed compares its values as, when not the value itself: a point's text (D89). */
  readonly compare?: string;
  /** Why the column may not hold a value, a message for each reason, none when it may: a RichText field's document (#1348). A create and an update of a value it refuses throw InvalidValueError, and null is SQL NULL. */
  readonly refuse?: (value: unknown) => readonly string[];
}

/** What the foreign key of a column names, by the members of the two rows. */
export interface ColumnLink {
  /** The table type the column names a row of. */
  readonly type: string;
  /** The member of that row whose value the column holds, when it is not the key. */
  readonly value?: string;
  /** The members that hold the same value on both rows (within): one of this row, by that of the row named. */
  readonly within?: Readonly<Record<string, string>>;
  /** The constraint of a link that says within, and of one whose column another row's link holds the value of: by it a refusal is told to be this link's. */
  readonly constraint?: string;
}

/** A table's statements on Postgres, sqlutil.TableStatements: format strings of %s and %d alone. */
export interface TableStatements {
  readonly columns: string;
  readonly qualifiedColumns: string;
  /** One column of a selection, the column %s, unquoted, qualified as qualifiedColumns qualifies each (D90). */
  readonly selectColumn?: string;
  readonly getOne: string;
  /** The columns %s of the row whose key is $1 (D90). */
  readonly getOneFields?: string;
  readonly getMany: string;
  readonly live: string;
  readonly liveWhere: string;
  readonly liveCondition: string;
  readonly findOne: string;
  readonly findMany: string;
  readonly count: string;
  readonly page: string;
  readonly pageAfterKey: string;
  readonly pageAfter: string;
  /**
   * The index-served UNION ALL keyset statement of an order by a column that
   * may be null (D112), reading the cursor once in a CTE (_pk) and joining the
   * non-null and null seek branches. Older generated definitions may carry the
   * legacy CASE predicate form; findPage handles both.
   */
  readonly pageAfterNulls?: string;
  readonly pageOrder: string;
  /** pageOrder for a column that may be null, its nulls last in either direction (D112). */
  readonly pageOrderNulls?: string;
  readonly pageTiebreak: string;
  readonly pageKeyExists: string;
  readonly insert: string;
  readonly insertMany: string;
  readonly update: string;
  readonly returning: string;
  readonly updateMany: string;
  readonly updatedAt: string;
  readonly updatedBy: string;
  readonly upsert: string;
  /** A soft delete of one row and of many, which also advance a fence that covers a column they stamp (D119). */
  readonly softDelete: string;
  readonly softDeleteMany: string;
  /** Keeps a statement that names a row by its key to a deleted one, as live does to a live one: a restore's (#1042); absent for a table without deletedAt, and in types written before it. */
  readonly deleted?: string;
  /** The condition of a list of deleted rows (deletedOnly, #1360), without the rows another row's delete took along (Tree); absent as deleted is. */
  readonly deletedCondition?: string;
  readonly delete: string;
  readonly deleteMany: string;
  /** A table with an Encrypted<T> column's: the rows another key sealed, and their reseal (D85). */
  readonly stale?: string;
  readonly reseal?: string;
  /** The rows nearest a vector, on a table with a vector column (D84). */
  readonly nearest?: string;
  /** Tenant scoping statements for @tenantScoped tables (#923). */
  readonly tenantColumn?: string;
  readonly tenantCondition?: string;
  readonly tenantAnd?: string;
  readonly tenantSetLocal?: string;
  readonly tenantBypassLocal?: string;
  /** Refresh statements for a materialized projection view (#664). */
  readonly refresh?: string;
  readonly refreshConcurrently?: string;
  /** Optimistic/versioned write fences (D106). */
  readonly versionFence?: string;
  readonly softDeleteIfVersion?: string;
  readonly deleteIfVersion?: string;
  readonly version?: string;
}

/** The parts of statements written around a column, sqlutil.Clauses: format strings whose first %s is the column. */
export interface Clauses {
  readonly eq: string;
  /** A filter's ne (D112): the rows eq leaves out, a row whose column is NULL among them. Absent in types written before it. */
  readonly ne?: string;
  readonly gt: string;
  readonly gte: string;
  readonly lt: string;
  readonly lte: string;
  readonly ilike: string;
  readonly in: string;
  /** A filter's notIn (D112): the rows in leaves out, a row whose column is NULL among them. Absent in types written before it. */
  readonly noneOf?: string;
  /** A list filter's contains, overlaps and eq on a native array column. Absent in types written before them. */
  readonly listContains?: string;
  readonly listOverlaps?: string;
  readonly listEq?: string;
  readonly isNull: string;
  readonly isNotNull: string;
  readonly search: string;
  readonly exists: string;
  readonly notExists: string;
  readonly set: string;
  readonly setNull: string;
  readonly pageKey: string;
  readonly placeholder: string;
  readonly default: string;
  readonly where: string;
  readonly and: string;
  readonly orderBy: string;
  readonly orderTerm: string;
  readonly limit: string;
  readonly offset: string;
  /**
   * An upsert's (D89): the assignment of the value the row it would have
   * inserted holds, that value, the condition of an update only if changed
   * and of one that compares nothing, and NULL, the value an update that
   * sets a column NULL compares.
   */
  readonly setExcluded: string;
  readonly excluded: string;
  readonly changed: string;
  readonly never: string;
  readonly null: string;
  /** nearest's excludeIds: the column is none of the placeholders. */
  readonly notIn: string;
  /** What joins an anyOf's filters, and what wraps a filter's conditions and then the filters, %s (D90). */
  readonly or?: string;
  readonly group?: string;
  /** Concurrent-safe UUID[] ID-list update and guard clauses (#814). Absent in types written before them. */
  readonly listAddSet?: string;
  readonly listAddChanged?: string;
  readonly listAddWithinMax?: string;
  readonly listRemoveSet?: string;
  readonly listRemoveChanged?: string;
  readonly listPatchSet?: string;
  readonly listPatchWithinMax?: string;
}

/** A unique key an upsert is keyed by: its conflict target and the assignment of the update an upsert that sets nothing names, which its WHERE FALSE never runs. */
export interface UniqueKeyDefinition {
  readonly conflict: string;
  readonly keep: string;
  /** The read of the rows that hold the keys of the tuples %s, which an upsert reads back when it leaves them as they were (D89); absent for an expression key. */
  readonly rows?: string;
  /** An expression key's read of the row that holds one input's value of it, $1 on its columns' values (D105); absent for a key over columns. */
  readonly held?: string;
  /** A unique index with an expression among its keys, whose rows an upsert cannot match to its inputs by their columns. */
  readonly expression?: boolean;
  /**
   * What upsertMany asks about a batch of inputs on a key of several parts,
   * one of them an expression: key, a text that holds a row's value of each
   * part, null when one is; eval, that text of each tuple %s, an input's
   * place and its columns' values, each cast to its type of types on
   * Postgres; and rows, the row that holds each tuple's value of the key.
   * Absent for a key over one expression, whose held says them all.
   */
  readonly batch?: { readonly key: string; readonly eval: string; readonly rows: string; readonly types?: readonly string[] };
}

/** A to-one relation of another table that points at a table: the filter member that probes for it. */
export interface ReferenceDefinition {
  /** The filter's member, referencedBy<Source><Field>. */
  readonly filter: string;
  /** The probe, the rows of the source that point at the row. */
  readonly probe: string;
  /** What leaves the source's deleted rows out of the probe, on a soft-deletable source. */
  readonly live?: string;
}

/**
 * One statement of a merge (D147), as sqlutil writes it: it takes the key
 * of the row merged away as $1 and the key of the row that stays as $2,
 * and, with actor, the acting user as $3, in the database's form of a UUID
 * for a uuid column, null for none.
 */
export interface MergeStatement {
  readonly sql: string;
  readonly actor?: 'uuid' | 'text';
}

/**
 * One foreign key of the schema that references a Mergeable table. source
 * is what the counts name its rows by: the type of the table that holds
 * it, or for a @manyToMany's join table the declaring type and the field,
 * dotted (Board.labels). field is what holds the reference.
 */
export interface MergeStep {
  readonly source: string;
  readonly field: string;
  /** On a relation of the table to itself, reads whether the row that stays sits under the row merged away through it, at any depth. */
  readonly selfReference?: string;
  /** Run first and counted nowhere: an Aliased use's insert of the name of the row merged away as an alias of the row that stays (D147). */
  readonly before?: readonly MergeStatement[];
  /**
   * The documents of a table its editors write together (Collaborative) that
   * name the row merged away (#1348), run next: rows reads the keys of type's
   * rows as text, taking the key of the row merged away as $1, and the use's
   * operation runs on each in the merge's transaction, with table, the merged
   * table's type, and the two keys. It writes the row's documents and their
   * draft. One the behaviors' core refuses keeps its documents as they were.
   */
  readonly documents?: { readonly type: string; readonly use: string; readonly operation: string; readonly table: string; readonly rows: string };
  /** Each deletes the rows that reference the row merged away and that one unique key of their table would refuse once repointed. */
  readonly collisions?: readonly MergeStatement[];
  /** Repoints every row that references the row merged away. */
  readonly repoint: MergeStatement;
  /**
   * The rows the step writes as per-record access holds them (D156): type,
   * the table whose access holds them, and rows, the read of one of them,
   * SELECT 1 FROM that table WHERE a condition that takes the key of the row
   * merged away as $1, which the conditions of the caller's write of type's
   * rows are added to. A merge for a caller refuses, before it writes, when
   * one of them is a row the caller may not write. With into, rows takes
   * the key of the row that stays as $2: the step removes deleted rows that
   * reference it. Absent for a step whose rows are the merged rows' own: an
   * Aliased use's, and the pairs of a @manyToMany the table declares.
   */
  readonly reach?: { readonly type: string; readonly rows: string; readonly into?: boolean };
}

/**
 * A link that holds fields equal on both of its rows (within), which a merge
 * could part: parted finds a row it would, taking the key of the row merged
 * away as $1 and the key of the row that stays as $2, and why says what.
 */
export interface MergePart {
  readonly parted: string;
  readonly why: string;
}

/** What mergeInto of a table that implements Mergeable runs (D147), written at build time from the schema's relations and unique indexes. */
export interface MergeDefinition {
  /** Reads the two rows, locked: a row per one it finds, true for the row merged away. */
  readonly lock: string;
  /** A step deletes rows of a @versioned table, whose tombstone records the acting user. */
  readonly historyActor?: boolean;
  /** The merge stamps a row deleted, so it needs an acting user before it writes, as a soft delete does. */
  readonly requiresUser?: boolean;
  /** The merge refuses, before it writes, when one of them finds a row. */
  readonly parts?: readonly MergePart[];
  /** Has the constraints of the links whose rows and fields both move wait until the last step, and settle holds them again. On SQLite the foreign keys wait until the commit, and there is no settle. */
  readonly defer?: string;
  readonly settle?: string;
  readonly steps: readonly MergeStep[];
}

/**
 * What a merge did to the tables that referenced the row merged away, each
 * by its type's name: the rows it repointed to the row that stays, and the
 * rows it deleted because a unique index of their table would have refused
 * them once repointed. No row is in both: one stamped deleted is counted
 * as deleted. The rows of a @manyToMany's join table are under the
 * declaring type and its field, dotted (Board.labels). The row merged away
 * is in neither.
 */
export interface MergeResult {
  readonly repointed: Readonly<Record<string, number>>;
  readonly deleted: Readonly<Record<string, number>>;
}

/** What the repository of a table that implements Mergeable adds (D147). */
export interface MergeableRepository<Key> {
  /**
   * Folds the row from into the row into, in one transaction, the
   * repository's own when it runs in one. For each relation of the schema
   * that references the table it deletes the rows that reference from and
   * that a unique index of their table would refuse once they referenced
   * into, stamping one deleted where the index holds live rows alone, then
   * repoints every other row that references from, deleted rows among
   * them, the rows of a @manyToMany's join table and a @hasMany's
   * back-reference too. Then it deletes from as deleteOne does.
   * NotFoundError when either is no live row, or in an operation one the
   * caller may not write (D156); MergeError when they are one row, when
   * into sits under from, at any depth, through a relation of the table to
   * itself, when a link holds a field equal on both rows (within) and into
   * has another value there (parted), and in an operation when a row it would
   * repoint or delete is one the caller may not write (out_of_reach,
   * naming its table); NoUserError, before it writes, when it stamps a row
   * deleted and no user acts. Its writes of the referencing tables are
   * set-based, as updateMany's are, and do not go through the behaviors'
   * core.
   */
  mergeInto(input: { readonly from: Key; readonly into: Key }): Promise<MergeResult>;
}

/**
 * The error of a merge the repository refuses before it writes: of a row
 * into itself (self), into a row that references the one merged away
 * through a relation of the table to itself (self_reference), one that would
 * part the fields a link holds equal on both rows (parted), or, in an
 * operation (D156), one that would repoint or delete a row of another
 * table the caller may not write (out_of_reach), which a table operation
 * answers 403.
 */
export class MergeError extends Error {
  constructor(
    readonly code: 'self' | 'self_reference' | 'parted' | 'out_of_reach',
    message: string
  ) {
    super(message);
    this.name = 'MergeError';
  }
}

/** A @versioned table's history table layout (D17, D32, D79). */
export interface TableHistoryDefinition {
  /** The history table, quoted for SQL where it must be. */
  readonly table: string;
  /** The operation column ('operation'). */
  readonly operation: string;
  /** The JSON/JSONB image column ('data'). */
  readonly data: string;
  /** The timestamp column ('recorded_at'). */
  readonly recordedAt: string;
  /** The primary key's Postgres SQL type (e.g. 'UUID', 'TEXT', 'BIGINT'), for unnest in getVersions. */
  readonly keySqlType?: string;
  /** The unquoted soft-delete column name inside data, when the table is soft-deletable. */
  readonly deletedAt?: string;
  /** The generated Postgres prune function name, when retentionDays is declared. */
  readonly pruneFunction?: string;
}

/** A term of a table's own order (TableDefinition.tableOrder), in the definition's dialect, sqlutil.OrderTermSQL. */
export interface TableOrderTerm {
  /** The term, qualified by its table: a column, or a column of text as code points order it. */
  readonly sql: string;
  /** The same of the row a page key names. */
  readonly pageKey: string;
  /** A column that may be null, whose nulls a page orders last. */
  readonly nulls?: boolean;
}

/** A table, as a types package's ./orm entry describes it. */
export interface TableDefinition {
  /** The table type. */
  readonly name: string;
  /** The table, quoted for SQL where it must be. */
  readonly table: string;
  /** The primary key's member. */
  readonly key: string;
  /** The columns, in the order every statement lists them. */
  readonly columns: readonly TableColumn[];
  readonly statements: TableStatements;
  /**
   * A table with deletedAt, which a delete stamps. On a readOnly table of
   * a graph member's released rows (D139), one whose graph's root has
   * deletedAt: its statements' live condition leaves out the rows of a
   * soft-deleted root, as a soft-deleted row's, and no write stamps them.
   */
  readonly softDelete?: boolean;
  /**
   * The table of a graph member's released rows (D139), which the graph's
   * release owns and rewrites: the ORM's repository of it has the reads
   * alone (READ_METHODS), and no create, update, upsert or delete.
   */
  readonly readOnly?: boolean;
  /** A @versioned or @optimistic table with a _version column (D106). */
  readonly hasVersion?: boolean;
  /**
   * The order a person sets the rows of a table that composes Ordered in
   * (#1316): what the use's within holds, when it names a field, then the
   * row's position. A findPage that names no sort orders by its terms,
   * then by the key, as a list with no sort reads in development and
   * runtime mode. Its columns are not sort fields: no caller names them.
   * Absent for every other table, whose pages read in key order.
   */
  readonly tableOrder?: readonly TableOrderTerm[];
  /** A @versioned table whose hard deletes set the history actor. */
  readonly historyActor?: boolean;
  /** A @versioned table's history table layout (D17, D79); absent for a table that is not @versioned. */
  readonly history?: TableHistoryDefinition;
  /** The table's @fenced fields, in the order declared (D119); absent for a table with none. */
  readonly fences?: readonly FenceDefinition[];
  /** The @check declarations the database holds the table's rows to, in the order declared; absent for a table with none. */
  readonly checks?: readonly CheckDefinition[];
  /**
   * The members that a link of another row holds the value of: the one that a
   * plain ID refers to (value), and those that a link holds equal on both rows
   * (within). The database refuses a write that changes one while such a row
   * names this one. Absent for a table with none.
   */
  readonly linked?: readonly string[];
  /** What mergeInto runs, for a table that implements Mergeable (D147); absent for any other. */
  readonly merge?: MergeDefinition;
  /** The search column, qualified, of a table with search fields, or of a view's source with them (D99). */
  readonly search?: string;
  /** A view's: the condition its search words' conditions sit in, %s their WHERE, the view's key in the keys of the source's rows they keep (D99). */
  readonly searchProbe?: string;
  /** The unique keys by name, their fields joined by ",". */
  readonly uniqueKeys: Readonly<Record<string, UniqueKeyDefinition>>;
  readonly referencedBy?: readonly ReferenceDefinition[];
  /** The to-one relations a read includes and a filter reaches through, in column order (D90). */
  readonly relations?: readonly RelationDefinition[];
  /** The one-to-many relations a read includes (D90). */
  readonly many?: readonly ManyDefinition[];
  /**
   * An @audience table's resolved columns (D156), which a read in an
   * operation compares its caller with; on a projection of one, its
   * source's, and the probe that holds the view to them.
   */
  readonly audience?: AudienceDefinition;
  /**
   * What the table is to per-record access (D156): the table of grants,
   * the access log, or the UserRole table whose rows a grant's role names;
   * or the membership of the @team table's teams (#735).
   */
  readonly access?: 'grants' | 'log' | 'roles' | 'teamMembers';
  /** What the table is to composable moderation (#931): one of its four structural parts. */
  readonly moderation?: 'reports' | 'restrictions' | 'audit' | 'escalations';
  /**
   * On the @teamMembers table (#735), the statement that reads the teams
   * the ids of its one parameter are members of, through every nesting
   * (sqlutil's TeamsSQL), which teamAuthenticator runs.
   */
  readonly teams?: string;
  /** The table's @calendarSource declarations (D152), which the calendar read and feed merge; absent for a table with none. */
  readonly calendar?: readonly CalendarSourceDefinition[];
  /** A @searchable table's index (D155), which the search across tables ranks and indexSearch builds; absent for a table that is not @searchable. */
  readonly searchable?: SearchableDefinition;
  /** The search indexing queue woken when writes to this table trigger search indexing (e.g. @accessGrants in a database with environment search, #604). */
  readonly searchQueue?: string;
  /** What the table is to the notifier (D153): one of its parts, or the table of channel identities; absent for any other table. */
  readonly notifier?: 'inbox' | 'deliveries' | 'routes' | 'preferences' | 'subscriptions' | 'channelTrust' | 'replies' | 'channelIdentities' | 'pushDevices';
  /** What the table is to the agent orchestration (D158): one of its parts; absent for any other table. */
  readonly agents?: 'definitions' | 'runs' | 'policies' | 'approvals' | 'controls' | 'actions' | 'memory';
  /** The table's @event declarations (D153), which the notifier raises and routes; absent for a table with none. */
  readonly events?: readonly EventDefinition[];
  /** A @party table (D157): its rows are principals of kind party, which act through grants alone; title is the member a party is named by. Absent for any other table. */
  readonly party?: { readonly title?: string };
  /** What the table is to the conversations (D157): the conversations, or their messages; absent for any other table. */
  readonly conversations?: 'conversations' | 'messages';
  /** The table's Seats behavior metadata for row-rule filtering (D104, D108); absent for a table that does not implement Seats. */
  readonly seats?: SeatsDefinition;
  /** Whether the table is @tenantScoped and enforces row-level tenant isolation (#923). */
  readonly tenantScoped?: boolean;
  /** Schema field names governed by @stateMachine on this table (#928). */
  readonly stateMachines?: readonly string[];
  /** The SQL column holding the tenant identifier on @tenantScoped tables; defaults to 'tenant_id' (#923). */
  readonly tenantColumn?: string;
  /** Tamper-evident hash-chained audit log metadata (#925). */
  readonly auditChain?: AuditChainDefinition;
  /** Whether this definition backs a PostgreSQL materialized projection view (#664). */
  readonly materialized?: boolean;
}

/** Descriptor for an @auditChain or chained @accessLog table (#925). */
export interface AuditChainDefinition {
  readonly scopeField?: string;
  readonly scopeColumn?: string;
  readonly signingKeyEnv?: string;
  readonly retentionDays?: number;
}

/** One declared seat of a table's Seats behavior (D104, D108). */
export interface SeatDefinition {
  /** When set, the table's own column that holds an occupant of this seat instead of the occupants sub-table. */
  readonly fromField?: string;
}

/** A table's Seats behavior metadata for row-rule filtering (D104, D108). */
export interface SeatsDefinition {
  /** The occupants sub-table, quoted for SQL where it must be. */
  readonly table: string;
  /** The occupants sub-table's FK column pointing at the parent row's key, qualified. */
  readonly rowColumn: string;
  /** The occupants sub-table's seat column, qualified. */
  readonly seatColumn: string;
  /** The occupants sub-table's subject column, qualified. */
  readonly subjectColumn: string;
  /** Declared seats by name. */
  readonly seats: Readonly<Record<string, SeatDefinition>>;
}

/** One @event of a table (D153): its kind, its default urgency, the member a notice is titled by and the members its payload carries. */
export interface EventDefinition {
  readonly kind: string;
  readonly urgency: 'urgent' | 'normal' | 'digest' | 'record';
  readonly title?: string;
  readonly payload?: readonly string[];
}

/**
 * What a read of an @audience table compares its caller with (D156): the
 * row's effective audience, null for everyone or the ids of the principals
 * it is visible to, and its effective agent access, each a column qualified
 * by its table. On a projection, probe is the view's key in the keys of its
 * source's rows of the WHERE %s.
 */
export interface AudienceDefinition {
  readonly effective: string;
  readonly agents: string;
  readonly probe?: string;
  /** Whether MEMBERS_PRINCIPAL among effective's ids is everyone, as on a table with public or links (#1360). */
  readonly members?: boolean;
  /** Whether the table's rows may be public, a null effective (#1360). */
  readonly public?: boolean;
  /** Whether a share link may open a row of the table (#1360). */
  readonly links?: boolean;
  /**
   * How the dialect asks whether the effective audience %s holds one of the
   * ids %s, when not Postgres's array overlap (D182): on SQLite, whose
   * audience is a JSON array, an EXISTS over json_each
   * (sqlutil.AudienceModel's Contains).
   */
  readonly contains?: string;
  /** A parameter, numbered %d, when not Postgres's $%d: SQLite's ?%d. */
  readonly placeholder?: string;
  /**
   * The statement that resolves again a batch of the table's rows that
   * inherit from one parent, on a table whose @audience names a queue
   * (#734): resolveAudience runs it (sqlutil.AudienceModel's Resolve).
   */
  readonly resolve?: string;
  /**
   * The column of the to-one relation the audience is inherited through, by
   * its member (folderId), and the type it names: a create that names one,
   * and an update that moves the row under another, needs the caller to be
   * able to write that row.
   */
  readonly parent?: { readonly column: string; readonly type: string };
  /**
   * The levels of a table whose @audience lists some (#1324), in order, the
   * first read, each with the column of the principals who hold it or a
   * later one, null for everyone. Absent, whoever sees a row may write it.
   */
  readonly levels?: readonly AudienceLevelDefinition[];
  /** Who may change whom a row of a table with levels is shared with (#1324). */
  readonly sharing?: AudienceSharingDefinition;
}

/** What a caller may do with a row of an @audience table that lists levels (#1324), from the least: each includes the ones before it. */
export type AudienceLevel = 'read' | 'comment' | 'edit';

/** The levels an @audience may list, from the least. */
const AUDIENCE_LEVELS: readonly AudienceLevel[] = ['read', 'comment', 'edit'];

/** One level of an @audience table (#1324): its name and its resolved column. */
export interface AudienceLevelDefinition {
  readonly level: AudienceLevel;
  readonly effective: string;
}

/**
 * Who may change whom a row is shared with (#1324): its owner, whom owner's
 * column holds, and a caller who holds permission, when the table's
 * @audience names one. fields are the members that say it, the owner's
 * among them when a write may set it.
 */
export interface AudienceSharingDefinition {
  readonly owner: string;
  readonly permission?: string;
  readonly fields: readonly string[];
}

/**
 * What a read or a write needs of a row (#1324): a level, or as the
 * predicate took it before levels, false for a read and true for a write,
 * which needs the table's last level.
 */
export type AudienceNeed = boolean | AudienceLevel;

/**
 * The level of definition need asks for: the first it lists at need or
 * above, or its last when it lists none that high. undefined for a table
 * with no levels, whose readers are its writers.
 */
function neededLevel(definition: AudienceDefinition, need: AudienceNeed): AudienceLevelDefinition | undefined {
  const levels = definition.levels;
  if (levels === undefined || levels.length === 0) return undefined;
  if (need === false) return levels[0];
  if (need === true) return levels[levels.length - 1];
  const rank = AUDIENCE_LEVELS.indexOf(need);
  return levels.find(each => AUDIENCE_LEVELS.indexOf(each.level) >= rank) ?? levels[levels.length - 1];
}

/**
 * The ids an audience admits caller by, as the database holds them: its
 * own, whom an agent run acts for, the teams it belongs to,
 * directly or through another team (#735), and the share links of its
 * request (#1360). A link alone is its own id, and an agent run that acts
 * for a guest gains no link.
 */
function audienceIds(caller: AccessCaller): string[] {
  const alone = caller.kind === 'link';
  const teams = alone ? [] : (caller.teams ?? []);
  const links = alone || (caller.kind === 'agent' && caller.guest) ? [] : (caller.links ?? []);
  const ids: string[] = [];
  for (const subject of [caller.subject, caller.kind === 'agent' ? caller.actingFor?.subject : undefined, ...teams, ...links]) {
    const value = subject === undefined ? undefined : uuidValue(subject);
    if (value !== undefined) ids.push(uuidToDb(subject!));
  }
  return ids;
}

/**
 * Whether a null in an effective column of definition admits caller, first
 * whether the column is the one read asks (#1360). A table with neither
 * public rows nor links keeps null for everyone, whom a guest and a link
 * alone are not of. One with public rows keeps it for a public row, which
 * every caller reads. Any other null of a table that has either is a row an
 * adoption has yet to resolve again, and stays with the members.
 */
function admitsNull(definition: AudienceDefinition, caller: AccessCaller, first: boolean): boolean {
  if (!definition.members) return !caller.guest && caller.kind !== 'link';
  if (definition.public && first) return true;
  return isMember(caller);
}

/**
 * Thrown by a write of a party or an agent run that leaves a row its
 * grants do not reach (D156): a create under a target no grant names; and
 * by a write of a row the caller reads and may not write so (#1324), with
 * what it lacks: the level the write needs, or for a change of whom the
 * row is shared with, `share`. A route answers it 403 forbidden; in a
 * transaction the write rolls back with it.
 */
export class AccessRefusedError extends Error {
  /** What the caller lacks on a row it reads: a level of the table's @audience, or share. */
  readonly needs?: AudienceLevel | 'share';
  constructor(message: string, needs?: AudienceLevel | 'share') {
    super(message);
    this.name = 'AccessRefusedError';
    if (needs !== undefined) this.needs = needs;
  }
}

/**
 * The conditions that keep a read, or with write a write, to what caller
 * may see of a table (D156), each value appended to args, its placeholder
 * numbered after offset: the reusable audience predicate a read of rows
 * across tables (a search, a calendar's feed, references, notifications)
 * applies as a repository does. For an @audience table, the rows whose
 * effective audience is everyone or holds the caller's id, or for an agent
 * run its own or the id of whom it acts for, and whose agent access lets an
 * agent run read them, or with write write them. On a table with levels
 * (#1324) write may name one, and the audience compared is that level's:
 * read is what false asks, and true asks the table's last. A caller with no
 * id, an anonymous one or one whose subject is no UUID, sees the rows
 * everyone may. definition.probe, a projection's, holds the view to its
 * source's rows that do.
 *
 * On a table with public rows or links (definition.members, #1360) a
 * signed-in caller who is no guest holds MEMBERS_PRINCIPAL beside its ids,
 * and admitsNull says whom a null admits. A share link alone sees no row of
 * a table no link opens. A caller nothing admits gets FALSE: the condition
 * is never left out.
 */
export function audienceConditions(definition: AudienceDefinition, caller: AccessCaller, args: unknown[], offset: number, write: AudienceNeed = false): string[] {
  let n = offset;
  if (caller.kind === 'link' && !definition.links) return ['FALSE'];
  const ids = audienceIds(caller);
  if (definition.members && isMember(caller)) ids.push(MEMBERS_PRINCIPAL);
  const effective = neededLevel(definition, write)?.effective ?? definition.effective;
  // A level after read asks read too, which whoever holds it has: a row
  // whose level a migration has yet to resolve holds a null there, and
  // stays with those who see it.
  const lists = effective === definition.effective ? [effective] : [definition.effective, effective];
  const nulls = lists.map((_, i) => admitsNull(definition, caller, i === 0));
  if (ids.length === 0 && nulls.includes(false)) return ['FALSE'];
  const parts: string[] = [];
  if (ids.length === 0) parts.push(...lists.map(list => `${list} IS NULL`));
  else {
    const placeholders = ids.map(id => {
      args.push(id);
      return fill(definition.placeholder ?? '$%d', ++n);
    });
    for (const [i, list] of lists.entries()) {
      const contains = fill(definition.contains ?? '%s && ARRAY[%s]::uuid[]', list, placeholders.join(', '));
      parts.push(nulls[i] ? `(${list} IS NULL OR ${contains})` : contains);
    }
  }
  if (caller.kind === 'agent') parts.push(write !== false && write !== 'read' ? `${definition.agents} = 'followRole'` : `${definition.agents} <> 'none'`);
  const text = parts.join(' AND ');
  return [definition.probe ? fill(definition.probe, ` WHERE ${text}`) : text];
}

/**
 * A fence of a table, a @fenced field (D119), sqlutil.FenceModel: a counter
 * every write of a column it covers sets to the stored value plus one,
 * which a trigger holds every writer to. An update, an updateMany and an
 * upsert's update add its bump to their assignments (fenceBumps); a soft
 * delete and a reseal carry it in their statements.
 */
export interface FenceDefinition {
  /** The fence's schema field (e.g. "planVersion"), as expectedFences and 409 responses name it. */
  readonly field?: string;
  /** The fence's column, as a statement names it. */
  readonly column: string;
  /** The columns a write of which advances the fence, as a statement names them; absent for a fence that counts every update of the row. */
  readonly covers?: readonly string[];
  /** The assignment that advances the fence by one. */
  readonly bump: string;
  /** The constraint name the fence's database trigger raises (<table>_<column>_fence). */
  readonly constraint?: string;
}

/** A @check of a table's type, as a route answers the database's refusal of a row it does not allow. */
export interface CheckDefinition {
  /** The constraint that holds a row to it (ck_<table>_<name>). */
  readonly constraint: string;
  /** Its name, which an error gives as its validator. */
  readonly name: string;
  /** What a refusal says. */
  readonly message: string;
  /** The members of a body the error stands under. */
  readonly under: readonly string[];
}

/**
 * The assignments that advance fences in an update whose assignments are
 * sets, each of which begins with its column and " = " (D119): the bump of
 * each fence that covers a column one of them sets, or of a fence with no
 * covers when they set any, once. Whether a value differs from the stored
 * one is not asked, which the statement cannot know. A fence the update
 * sets itself gets none: its caller is driving the counter, and the
 * fence's trigger judges the value written. A table with no fences has
 * none to advance.
 */
export function fenceBumps(fences: readonly FenceDefinition[] | undefined, sets: readonly string[]): string[] {
  const assigned = (column: string): boolean => sets.some(set => set.startsWith(`${column} = `));
  const bumps: string[] = [];
  for (const fence of fences ?? []) {
    if (assigned(fence.column)) continue;
    const covers = fence.covers ?? [];
    if (covers.length === 0 ? sets.length > 0 : covers.some(assigned)) bumps.push(fence.bump);
  }
  return bumps;
}

/** One expected @fenced counter value resolved against a table's definition (D119). */
interface ExpectedFence {
  readonly fence: FenceDefinition;
  readonly column: TableColumn;
  readonly expected: number;
}

/**
 * Resolves options.expectedFences against def's @fenced fields (D119),
 * refusing unknown names, non-integer values, duplicates, and updates that
 * also set a CAS-checked fence field.
 */
function resolveExpectedFences(def: TableDefinition, expectedFences: Readonly<Record<string, unknown>> | undefined, update: Values): ExpectedFence[] {
  if (expectedFences === undefined || expectedFences === null) return [];
  const columnNamed = (unquotedCol: string): TableColumn | undefined => def.columns.find(c => columnKey(c.column) === unquotedCol);
  const out: ExpectedFence[] = [];
  const seen = new Set<string>();
  for (const [name, raw] of Object.entries(expectedFences)) {
    if (raw === undefined) continue;
    const fence = (def.fences ?? []).find(f => {
      if (f.field === name || f.column === name || columnKey(f.column) === name) return true;
      const col = columnNamed(columnKey(f.column));
      return col !== undefined && (col.name === name || col.field === name);
    });
    if (!fence) {
      throw new Error(`orm: update ${def.name}: ${JSON.stringify(name)} is not a @fenced field of ${def.name}`);
    }
    const column = columnNamed(columnKey(fence.column));
    if (!column) {
      throw new Error(`orm: update ${def.name}: fence column ${fence.column} is missing from ${def.name}`);
    }
    if (seen.has(fence.column)) {
      throw new Error(`orm: update ${def.name}: expectedFences names ${column.name} more than once`);
    }
    seen.add(fence.column);
    if (typeof raw !== 'number' || !Number.isSafeInteger(raw)) {
      throw new Error(`orm: update ${def.name}: expectedFences.${name} must be an integer, not ${JSON.stringify(raw)}`);
    }
    if (update && update[column.name] !== undefined) {
      throw new Error(`orm: update ${def.name}: expectedFences.${name} advances ${column.name} itself; leave ${column.name} unset in update`);
    }
    out.push({ fence, column, expected: raw });
  }
  return out;
}

/** Refuses non-empty expectedFences on operations that do not support per-fence CAS. */
function refuseExpectedFences(tableName: string, expectedFences: Readonly<Record<string, unknown>> | undefined, method: string): void {
  if (expectedFences === undefined || expectedFences === null) return;
  for (const value of Object.values(expectedFences)) {
    if (value !== undefined) {
      throw new Error(`orm: ${method} of ${tableName} does not take expectedFences; fence updates with updateOne`);
    }
  }
}

/** A to-one relation of a table to another of its database (D90). */
export interface RelationDefinition {
  /** The relation field: the member a read includes the target's row under, and a filter reaches through. */
  readonly field: string;
  /** The row's member that holds the foreign key, <field>Id. */
  readonly column: string;
  /** The member of the ORM that holds the target's repository. */
  readonly target: string;
  /** A filter through the relation: the foreign key in the keys of the target's rows of the WHERE %s. */
  readonly probe: string;
}

/** Join-table metadata for a @manyToMany relation (D107). */
export interface ManyJoinDefinition {
  /** The join table, quoted where needed. */
  readonly table: string;
  /** The join table's owner key column, unquoted. */
  readonly ownerColumn: string;
  /** The join table's target key column, unquoted. */
  readonly targetColumn: string;
  /** Whether the join table carries a tenant_id column. */
  readonly tenantScoped?: boolean;
  /** Reads (owner_id, target_id) pairs for owner keys in IN (%s), with optional extra WHERE suffix %s, bounded by manyLimit. */
  readonly pairs: string;
  /** A filter through the @manyToMany relation: owner.key IN (SELECT join.owner_col FROM join INNER JOIN target ON ...%s). */
  readonly probe: string;
}

/** A one-to-many or many-to-many relation of a table (D90, D107). */
export interface ManyDefinition {
  /** The member a read includes the rows under. */
  readonly name: string;
  /** The member of the ORM that holds the other table's repository. */
  readonly target: string;
  /** The other table's member that holds the foreign key, <field>Id; absent for a @manyToMany join relation. */
  readonly column?: string;
  /** Join-table metadata for a @manyToMany relation (D107). */
  readonly join?: ManyJoinDefinition;
}

/** How nearest orders rows, on a database with a vector column (D84). */
export interface NearestDefinition {
  /** Each metric's distance of the vector column %s from the parameter $%d. */
  readonly metrics: Readonly<Record<VectorMetric, string>>;
  /** The rows nearest reads unless told. */
  readonly defaultK: number;
  /** The settings nearest's options set for its transaction (D89): the statement that sets the settings %s, and each setting. */
  readonly settings?: { readonly statement: string; readonly each: readonly NearestSettingDefinition[] };
}

/** A setting of a vector index's scan an option of nearest sets, sqlutil.NearestSetting (D89). */
export interface NearestSettingDefinition {
  readonly option: 'efSearch' | 'iterativeScan' | 'maxScanTuples' | 'probes' | 'maxProbes';
  /** The call that sets it to the parameter $%d for the transaction. */
  readonly sql: string;
  /** The values of the option the setting takes; absent for an integer from min to max. A value outside them leaves the setting as it is. */
  readonly values?: readonly string[];
  readonly min?: number;
  readonly max?: number;
}

/** The conditions of a JSON column's filter (sqlutil.JSONClauses): eq, ne, in and noneOf over the column %s and a parameter ?%d or the list %s; value is one parameter %d of in and noneOf. */
export interface JsonClauses {
  readonly eq: string;
  readonly ne: string;
  readonly in: string;
  readonly noneOf: string;
  readonly value: string;
}

/** What a database's ./orm entry gives ormOf beside its tables. */
export interface OrmDefinition {
  /** The DB service name, for keying QUEUE_WAKES by "<database>/<queue>" (D145). */
  readonly database?: string;
  /**
   * The dialect its statements are written in (D182): Postgres's unless
   * sqlite, whose definitions a types package's ./orm/sqlite entry holds and
   * sqliteOrm runs over a SqlDatabase (bun:sqlite or a D1 binding).
   */
  readonly dialect?: 'postgres' | 'sqlite';
  readonly clauses: Clauses;
  /**
   * A Generic.JSON column's conditions where the clauses do not compare JSON
   * values: SQLite's, whose column holds text, compare the nodes json_tree
   * reads of each value, as Postgres's JSONB compares its values
   * (sqlutil.SQLiteJSONClauses, D116); absent on Postgres.
   */
  readonly jsonClauses?: JsonClauses;
  readonly nearest?: NearestDefinition;
  /** The rows findMany and findPage read unless told. */
  readonly defaultLimit: number;
  /** The rows a one-to-many include reads of a relation for a read's rows, as the Go ORM's hydration does (D90). */
  readonly manyLimit?: number;
  /** The CTE a versioned table's hard delete sets the history actor through, and the statement that clears it. */
  readonly historyActorCTE: string;
  readonly clearHistoryActor: string;
  /** Who asSystem() acts as: the DB service's outputs.sql.systemActor; DEFAULT_SYSTEM_ACTOR unless set (D87). */
  readonly systemActor?: SystemActor;
  /** An update of a table with updatedBy needs an acting user, as a create of a table with createdBy does (D87). */
  readonly requireUpdatedBy?: boolean;
  /**
   * The permission a create that gives a row its times needs (#1044): the
   * DB service's outputs.sql.importPermission, which the repository's
   * caller must hold for createOne's options.import. Absent, nobody may,
   * and such a create is refused (ImportForbiddenError).
   */
  readonly importPermission?: string;
  /** The tables, by the member of the ORM that holds each one's repository. */
  readonly tables: Readonly<Record<string, TableDefinition>>;
  /** The declared queries, by name, which the ORM's queries member runs (D86). */
  readonly queries?: Readonly<Record<string, QueryDefinition>>;
  /**
   * The layout document of the tables that compose behaviors (D103,
   * ./rules): a repository of such a table creates, updates and deletes
   * its rows through the core, and holds each field-anchored use's
   * operations under the use's id. Absent for a database with none.
   */
  readonly rules?: RulesLayout;
  /**
   * The references of the database's @references tables and the ref blocks
   * of its tables' Comments (D154), which orm.references reads; absent for
   * a database with neither.
   */
  readonly references?: RowReferencesDefinition;
  /** The files of the database's @attachments tables (D154), which orm.attachments reads; absent for a database with none. */
  readonly attachments?: AttachmentsDefinition;
  /** The database's share links, invitations and mentions (#1360); absent for a database with none of them. */
  readonly share?: ShareDefinition;
  /** Where the database holds who is a member and a guest (#1360, standingOf in ./people); absent for one that tells nobody apart. */
  readonly people?: PeopleDefinition;
}

/** A database's system actor, which asSystem() acts as (D87): a user's id and the name an app shows for it. */
export interface SystemActor {
  readonly id: string;
  readonly name: string;
}

/**
 * The system actor of a database whose DB service names none: the fixed id
 * the generated Go APIs export as SystemUserID. An audit field holds a
 * user's id with no foreign key, so it needs no row of the user table.
 */
export const DEFAULT_SYSTEM_ACTOR: SystemActor = { id: '00000000-0000-4000-8000-000000000000', name: 'system' };

/** The system actor asSystem() acts as, its id in the base62 wire form a row holds. */
export function systemActorOf(orm: OrmDefinition): SystemActor {
  const actor = orm.systemActor ?? DEFAULT_SYSTEM_ACTOR;
  return { id: uuidFromDb(actor.id), name: actor.name };
}

/** What a repository runs a statement with: a pg Pool, PoolClient or Client. */
export interface OrmQueryable {
  query(config: { text: string; values: unknown[]; types?: unknown }): Promise<{ rows: unknown[]; rowCount: number | null }>;
}

/** What ormOf needs of a pg Pool: its queries and a connection of its own for a transaction. */
export interface OrmPool extends OrmQueryable {
  connect(): Promise<OrmQueryable & { release(err?: Error | boolean): void }>;
  /**
   * Runs fn in a transaction begin begins, and commits, rolling back when
   * fn throws, for a pool that runs its own: sqliteOrmPool's, one
   * connection taken in turn (D182). Absent on a pg Pool, whose transaction
   * takes a connection of its own.
   */
  transaction?<T>(begin: string, fn: (client: OrmQueryable) => Promise<T>): Promise<T>;
  /** What a pool over SQLite gives the repositories beside its statements (OrmSqlite); absent on a pg Pool. */
  readonly sqlite?: OrmSqlite;
}

/** A statement and its values, as a batch runs it. */
export interface OrmStatement {
  readonly text: string;
  readonly values: readonly unknown[];
}

/**
 * What sqliteOrmPool gives the repositories beside its statements
 * (D182): the database, whose statements bind values as the pool's do,
 * which the behaviors' core runs its commands on (sqliteRulesStore, D103);
 * the most parameters a statement binds there, which an upsert of many rows
 * batches by (D89); a batch, which runs statements as one unit in the
 * pool's turn, all of them or none; and, on D1, why the database runs no
 * transaction, which a write whose statements must commit together and
 * cannot go as one batch is refused with.
 */
export interface OrmSqlite {
  readonly db: SqlDatabase;
  readonly maxParameters: number;
  readonly noTransactions?: string;
  batch(statements: readonly OrmStatement[]): Promise<{ rows: Record<string, unknown>[]; rowCount: number }[]>;
}

/** A query config a transaction's query takes, as pg's does. */
export interface OrmQueryConfig {
  readonly text: string;
  readonly values?: readonly unknown[];
  readonly rowMode?: 'array';
  readonly types?: unknown;
}

/** What a transaction's query resolves to: the rows and how many rows the statement changed. */
export interface OrmQueryResult<R> {
  readonly rows: R[];
  readonly rowCount: number | null;
}

/**
 * Marks the repositories' own errors a caller can cause, for a handler's
 * behaviorOperation (./behavior-routes) to know one by: a registered
 * symbol, since a bundle may hold the class twice, and not the error's
 * name, which another library's error may have (a DOMException's
 * NotFoundError).
 */
const REPOSITORY_ERROR = Symbol.for('superschematic.orm.error');

/** The error of a read or a write that names no row: getOne, updateOne, deleteOne of a key no live row holds. */
export class NotFoundError extends Error {
  /** @internal */
  readonly [REPOSITORY_ERROR] = 'not_found';
  constructor(message = 'record not found') {
    super(message);
    this.name = 'NotFoundError';
  }
}

/**
 * The error of a create or a move under a row that is not there for its
 * caller: member holds the key of a row of type that does not exist, or that
 * the caller does not see. A table operation answers both as it answers a
 * key no row holds.
 */
export class ParentNotFoundError extends NotFoundError {
  constructor(
    readonly member: string,
    readonly type: string,
    key: unknown
  ) {
    super(`${type} ${String(key)} not found`);
  }
}

/** The error of a write fenced on a @fenced counter or version the row has moved from (D119). */
export class VersionConflictError extends Error {
  /** @internal */
  readonly [REPOSITORY_ERROR] = 'version_conflict';
  constructor(message = 'record is at another version') {
    super(message);
    this.name = 'VersionConflictError';
  }
}

/** The error of a write that stamps the acting user with none: orm.withUser(id) or orm.as(principal) gives one. */
export class NoUserError extends Error {
  constructor(
    message = 'no acting user: the write stamps who made it; act as one with orm.withUser(id), orm.as(principal) or orm.asSystem(), or write in an operation, whose caller acts'
  ) {
    super(message);
    this.name = 'NoUserError';
  }
}

/**
 * The error of a create that gives a row its times (createOne's
 * options.import) and may not (#1044): the database names no
 * importPermission, or the repository's caller does not hold it. Nothing
 * is written. A table operation answers it 403 forbidden.
 */
export class ImportForbiddenError extends Error {
  readonly code = 'import_forbidden';
  constructor(message = 'a create that gives a row its times needs the import permission') {
    super(message);
    this.name = 'ImportForbiddenError';
  }
}

/**
 * Whether caller holds permission, as the behaviors' core asks it
 * (superschematic_rules::Caller::holds): a service standing in for an end
 * user holds none; a caller whose permissions are its host's matcher's
 * answers (exactPermissions) holds the names it was granted and nothing
 * nested under one; any other holds what a permission of its own covers,
 * by the dotted rule a route's permissions are held to (./auth, covers).
 */
function callerHolds(caller: CoreCaller, permission: string): boolean {
  if (caller.standsIn) return false;
  const held = caller.permissions ?? [];
  return caller.exactPermissions ? held.includes(permission) : held.some(have => covers(have, permission));
}

/** The error of a declared query that returns one row, or one or none, whose statement read more than one (D95). */
export class TooManyRowsError extends Error {
  constructor(message = 'the query read more than one row') {
    super(message);
    this.name = 'TooManyRowsError';
  }
}

/** A write of a value its column refuses (TableColumn.refuse), such as a document a RichText field may not hold (#1348). */
export class InvalidValueError extends Error {
  constructor(
    readonly table: string,
    readonly field: string,
    readonly reasons: readonly string[]
  ) {
    super(`orm: ${table}.${field}: ${reasons.join('; ')}`);
    this.name = 'InvalidValueError';
  }
}

/**
 * A write of a row that breaks a @check of its table, which the database
 * refused. It names the check as the validators of the same values do, by
 * its name, its sentence and the fields it requires something of. A route
 * answers it as it answers the body's own check. The cause is the
 * database's error.
 */
export class CheckViolationError extends Error {
  /** The SQLSTATE of a refused CHECK, on SQLite too. */
  readonly code = CHECK_VIOLATION;
  readonly constraint: string;
  readonly check: string;
  readonly fields: readonly string[];
  constructor(
    readonly table: string,
    check: CheckDefinition,
    cause: unknown
  ) {
    super(check.message, { cause });
    this.name = 'CheckViolationError';
    this.constraint = check.constraint;
    this.check = check.name;
    this.fields = check.under;
  }
}

/** Each ORM's @checks by the constraint that holds a row to one, with the table's name. */
const checksOfOrms = new WeakMap<OrmDefinition, ReadonlyMap<string, { readonly table: string; readonly check: CheckDefinition }>>();

/** error as the repositories throw it: a CheckViolationError when the database refused a row that breaks a @check of a table of orm, and error itself for any other. */
function refusedWrite(orm: OrmDefinition | undefined, error: unknown): unknown {
  if (orm === undefined) return error;
  let checks = checksOfOrms.get(orm);
  if (checks === undefined) {
    checks = new Map(Object.values(orm.tables).flatMap(table => (table.checks ?? []).map(check => [check.constraint, { table: table.name, check }] as const)));
    checksOfOrms.set(orm, checks);
  }
  if (checks.size === 0 || error instanceof CheckViolationError) return error;
  const failed = databaseError(error);
  const broken = failed?.code === CHECK_VIOLATION && failed.constraint !== undefined ? checks.get(failed.constraint) : undefined;
  return broken ? new CheckViolationError(broken.table, broken.check, error) : error;
}

/**
 * The error of an ID-list delta update (`{ add, max }`) that would grow the
 * list past `max` entries (#814): mapped to HTTP 422 Unprocessable Entity by
 * table routes.
 */
export class ListLimitError extends Error {
  constructor(
    readonly field: string,
    readonly max: number,
    message = `${field} holds at most ${max} entries`
  ) {
    super(message);
    this.name = 'ListLimitError';
  }
}

/**
 * A concurrent-safe delta for a native UUID[] ID-list column in `updateOne`
 * (#814): appends entries of `add` not already present (preserving order,
 * deduplicated), removes entries of `remove` (`add` wins if an ID appears in
 * both), and bounds the resulting length by `max` when `add` inserts entries.
 */
export interface IdListUpdate<T = string> {
  readonly add?: readonly T[];
  readonly remove?: readonly T[];
  readonly max?: number;
}

/**
 * Reports whether value is an {@link IdListUpdate} delta object: a plain
 * object carrying at least one of `add`, `remove` or `max` and no other keys.
 */
export function isIdListUpdate(value: unknown): value is IdListUpdate {
  if (value === null || typeof value !== 'object' || Array.isArray(value)) return false;
  const proto = Object.getPrototypeOf(value);
  if (proto !== Object.prototype && proto !== null) return false;
  const keys = Object.keys(value as Record<string, unknown>);
  if (keys.length === 0) return false;
  for (const key of keys) {
    if (key !== 'add' && key !== 'remove' && key !== 'max') return false;
  }
  return true;
}

/** Whether column is a native UUID[] ID-list column (non-JSON). */
function isIdListColumn(column: TableColumn): boolean {
  return Boolean(column.list && column.uuid && !column.json && !column.jsonText);
}

/** Whether value should be handled as an ID-list delta on column. */
function isListUpdateValue(column: TableColumn, value: unknown): boolean {
  if (value === null || value === undefined || typeof value !== 'object' || Array.isArray(value)) return false;
  if (isIdListColumn(column)) return true;
  if (column.json || column.jsonText) return false;
  return isIdListUpdate(value);
}

interface NormalizedListOp {
  readonly column: TableColumn;
  /** Deduplicated add entries in canonical DB form (lowercase hyphenated UUID), preserving order. */
  readonly addDb: readonly string[];
  /** Deduplicated add entries in canonical wire form (base62 UUID), preserving order. */
  readonly addWire: readonly string[];
  /** Deduplicated (remove \ add) entries in canonical DB form, preserving order. */
  readonly removeDb: readonly string[];
  /** Deduplicated (remove \ add) entries in canonical wire form, preserving order. */
  readonly removeWire: readonly string[];
  /** Optional positive integer maximum list length. */
  readonly max?: number;
}

/**
 * Validates and normalizes an ID-list delta for column: deduplicates `add`
 * preserving order, computes `effectiveRemove = deduplicated(remove \ add)` so
 * the two lists are disjoint, and validates `max` as a positive integer when set.
 */
function normalizeListOp(tableName: string, column: TableColumn, raw: unknown): NormalizedListOp {
  if (!isIdListColumn(column)) {
    throw new Error(`orm: update ${tableName}.${column.name}: list delta updates ({ add, remove, max }) are only supported on UUID[] ID-list columns`);
  }
  if (raw === null || typeof raw !== 'object' || Array.isArray(raw)) {
    throw new Error(`orm: update ${tableName}.${column.name}: expected a list or IdListUpdate object`);
  }
  const obj = raw as Record<string, unknown>;
  for (const key of Object.keys(obj)) {
    if (key !== 'add' && key !== 'remove' && key !== 'max') {
      throw new Error(`orm: update ${tableName}.${column.name}: unknown list update option ${JSON.stringify(key)}`);
    }
  }
  let max: number | undefined;
  if (obj.max !== undefined) {
    if (typeof obj.max !== 'number' || !Number.isSafeInteger(obj.max) || obj.max <= 0) {
      throw new Error(`orm: update ${tableName}.${column.name}: max must be a positive integer, not ${JSON.stringify(obj.max)}`);
    }
    max = obj.max;
  }
  const addDb: string[] = [];
  const addWire: string[] = [];
  const addSeen = new Set<string>();
  if (obj.add !== undefined) {
    if (!Array.isArray(obj.add)) {
      throw new Error(`orm: update ${tableName}.${column.name}: add must be an array of UUIDs`);
    }
    for (const item of obj.add) {
      let dbId: string;
      try {
        dbId = uuidToDb(item);
      } catch (error) {
        throw new Error(`orm: ${tableName}.${column.name}: add: ${error instanceof Error ? error.message : String(error)}`, { cause: error });
      }
      if (addSeen.has(dbId)) continue;
      addSeen.add(dbId);
      addDb.push(dbId);
      addWire.push(uuidFromDb(dbId));
    }
  }
  const removeDb: string[] = [];
  const removeWire: string[] = [];
  const removeSeen = new Set<string>();
  if (obj.remove !== undefined) {
    if (!Array.isArray(obj.remove)) {
      throw new Error(`orm: update ${tableName}.${column.name}: remove must be an array of UUIDs`);
    }
    for (const item of obj.remove) {
      let dbId: string;
      try {
        dbId = uuidToDb(item);
      } catch (error) {
        throw new Error(`orm: ${tableName}.${column.name}: remove: ${error instanceof Error ? error.message : String(error)}`, { cause: error });
      }
      if (addSeen.has(dbId) || removeSeen.has(dbId)) continue;
      removeSeen.add(dbId);
      removeDb.push(dbId);
      removeWire.push(uuidFromDb(dbId));
    }
  }
  return { column, addDb, addWire, removeDb, removeWire, ...(max !== undefined ? { max } : {}) };
}

type IdListClauseKey =
  | 'listAddSet'
  | 'listAddChanged'
  | 'listAddWithinMax'
  | 'listRemoveSet'
  | 'listRemoveChanged'
  | 'listPatchSet'
  | 'listPatchWithinMax';

/** The clause of an ID-list delta update (#814), which types written before it do not carry. */
function idListClause(clauses: Clauses, clause: IdListClauseKey, table: string, column: string): string {
  const text = clauses[clause];
  if (!text) {
    throw new Error(`orm: ${table}.${column}: these types hold no clause for ${clause}: build them again`);
  }
  return text;
}

/** The clause of a filter's ne or notIn (D112), which types written before it do not carry. */
function negationClause(clauses: Clauses, clause: 'ne' | 'noneOf', table: string, column: string): string {
  const text = clauses[clause];
  if (!text) throw new Error(`orm: ${table}.${column}: these types hold no clause for ${clause === 'ne' ? 'ne' : 'notIn'}: build them again`);
  return text;
}

/** The operations of a time's filter, as sqlutil lists them: what deletedAt takes (#1049). */
const DELETED_AT_FILTER: readonly string[] = ['eq', 'ne', 'gt', 'gte', 'lt', 'lte', 'between', 'in', 'notIn', 'isNull'];

/**
 * The operations of a column's filter. deletedAt's are a time's (#1049),
 * which types written before it leave out: the runtime's own modules
 * filter by it, and a filter refuses a member it has no operators for.
 */
function filterOps(column: TableColumn): readonly string[] | undefined {
  if (column.filter && column.filter.length > 0) return column.filter;
  return column.audit === 'deletedAt' && column.timestamp ? DELETED_AT_FILTER : column.filter;
}

/** The clause of a list filter's contains, overlaps or eq, which types written before them do not carry. */
function listClause(clauses: Clauses, clause: 'listContains' | 'listOverlaps' | 'listEq', table: string, column: string): string {
  const text = clauses[clause];
  if (!text) {
    const op = clause === 'listContains' ? 'contains' : clause === 'listOverlaps' ? 'overlaps' : 'eq';
    throw new Error(`orm: ${table}.${column}: these types hold no clause for ${op}: build them again`);
  }
  return text;
}

/** findPage's error for an after key that holds no key, or whose row no longer exists in an order by another column. */
export class PageKeyError extends Error {
  constructor(message = 'the page key names no row of its sort') {
    super(message);
    this.name = 'PageKeyError';
  }
}

/**
 * The filters of a column, by its kind, as the Go ORM's (D79): each set
 * member is one condition, all of them ANDed. in with no values adds none,
 * and neither does notIn; ne and notIn keep the rows eq and in leave out
 * (D112), a row whose column is NULL among them; between is [min, max],
 * both included; isNull, on a column that may be null, true for IS NULL
 * and false for IS NOT NULL.
 */
export interface UuidFilter<T = string> {
  readonly eq?: T;
  readonly ne?: T;
  readonly in?: readonly T[];
  readonly notIn?: readonly T[];
}
export interface StringFilter<T = string> {
  readonly eq?: T;
  readonly ne?: T;
  readonly in?: readonly T[];
  readonly notIn?: readonly T[];
  /** Contains the text, in any case: ILIKE %text%. */
  readonly ilike?: string;
}
/**
 * A Generic.JSON column's filter: eq and in compare JSON values as JSONB
 * does, an object equal to another whatever the order of its keys and the
 * string "1" apart from the number 1. isNull, on a column that may be null,
 * tests SQL NULL, never the JSON null.
 */
export interface JsonFilter<T = unknown> {
  readonly eq?: T;
  readonly ne?: T;
  readonly in?: readonly T[];
  readonly notIn?: readonly T[];
}
export interface NumberFilter<T = number> {
  readonly eq?: T;
  readonly ne?: T;
  readonly gt?: T;
  readonly gte?: T;
  readonly lt?: T;
  readonly lte?: T;
  readonly between?: readonly [T, T];
  readonly in?: readonly T[];
  readonly notIn?: readonly T[];
}
export interface DateTimeFilter<T = Date> {
  readonly eq?: T;
  readonly ne?: T;
  readonly gt?: T;
  readonly gte?: T;
  readonly lt?: T;
  readonly lte?: T;
  readonly between?: readonly [T, T];
  readonly in?: readonly T[];
  readonly notIn?: readonly T[];
}
export interface DateFilter<T = string> {
  readonly eq?: T;
  readonly ne?: T;
  readonly gt?: T;
  readonly gte?: T;
  readonly lt?: T;
  readonly lte?: T;
  readonly between?: readonly [T, T];
  readonly in?: readonly T[];
  readonly notIn?: readonly T[];
}
/** A duration's filter, its values a duration's text; Postgres compares intervals with a day as 24 hours and a month as 30 days. */
export interface DurationFilter<T = string> {
  readonly eq?: T;
  readonly ne?: T;
  readonly gt?: T;
  readonly gte?: T;
  readonly lt?: T;
  readonly lte?: T;
  readonly between?: readonly [T, T];
}
export interface BoolFilter {
  readonly eq?: boolean;
  readonly ne?: boolean;
  readonly in?: readonly boolean[];
  readonly notIn?: readonly boolean[];
}
/** A list column's filter: contains (@>), overlaps (&&) and eq (=) over a native array. */
export interface ListFilter<T = string> {
  readonly contains?: readonly T[];
  readonly overlaps?: readonly T[];
  readonly eq?: readonly T[];
}
/** A location's (POINT or POINT[]) filter, which tests presence alone: Postgres has no equality for a POINT. */
export type PointFilter = Record<never, never>;
/** A @blindIndex Encrypted<T> column's filter: exact equality (eq, in) over its keyed digest (#661). */
export interface BlindIndexFilter<T = string> {
  readonly eq?: T;
  readonly in?: readonly T[];
}
/** What a column that may be null adds to its filter. */
export interface NullFilter {
  readonly isNull?: boolean;
}
/** A probe for the rows another table's relation points from: exists true keeps the rows some live row points at, false those none does. */
export interface ReferencedByFilter {
  readonly exists: boolean;
  /** Counts soft-deleted rows of the other table too. */
  readonly includeDeleted?: boolean;
}

/**
 * A relation a read includes (D90), as a table's ./orm entry types it: the
 * target's row, the target's own relations, and how many rows a row has of
 * it: one, one or none (a relation that may be null, or a soft-deletable
 * target, whose deleted rows a read leaves out), or many.
 */
export interface Related<Row, Relations, Kind extends 'one' | 'optional' | 'many'> {
  readonly row: Row;
  readonly relations: Relations;
  readonly kind: Kind;
}

/** What a read includes: each relation by its member, true for its rows, or what to read of them. */
export type IncludeOf<R> = {
  readonly [K in keyof R]?: R[K] extends Related<infer Row, infer Nested, infer Kind>
    ? Kind extends 'many'
      ? boolean | ManyIncludeOptions<Row, Nested>
      : boolean | ReadOptions<Row, Nested>
    : never;
};

/** What a read selects and includes (D90): the members its rows hold, every one unless set, and the relations it loads. */
export interface ReadOptions<Row = unknown, R = unknown> {
  /** The members each row holds; the foreign key of a relation the read includes is read too, and left out of the row. */
  readonly select?: readonly (keyof Row & string)[];
  /** The relations each row holds, loaded with one statement per relation for all of the read's rows. */
  readonly include?: IncludeOf<R>;
  /** Reads soft-deleted rows too (#664). */
  readonly includeDeleted?: boolean;
}

/**
 * Dotted to-one relation sort paths up to 2 hops (e.g. 'category.name',
 * 'category.parent.name'), bounded to terminate on self-referential relations (#664).
 */
export type RelationOrderPaths<R, Depth extends readonly unknown[] = [unknown, unknown]> = Depth extends readonly [unknown, ...infer Rest]
  ? {
      [K in keyof R & string]: R[K] extends Related<infer Row, infer Nested, 'one' | 'optional'>
        ? `${K}.${keyof Row & string}` | `${K}.${RelationOrderPaths<Nested, Rest>}`
        : never;
    }[keyof R & string]
  : never;

/** Options for including a one-to-many relation: select, nested include, includeDeleted, orderBy, and per-parent limit (#664). */
export interface ManyIncludeOptions<Row = unknown, R = unknown> extends ReadOptions<Row, R> {
  /** Order of the related rows for each parent, by own column or to-one relation path (#664). */
  readonly orderBy?: readonly OrderBy<(keyof Row & string) | RelationOrderPaths<R>>[];
  /** Maximum number of related rows returned per parent (#664). */
  readonly limit?: number;
}

/** The row a read with options O resolves to: the members it selects, and the relations it includes. */
export type Loaded<Row, R, O> = Selected<Row, O extends { readonly select: infer S } ? S : undefined> &
  IncludedOf<R, O extends { readonly include: infer I } ? I : undefined>;

type Selected<Row, S> = S extends readonly (infer M)[] ? Pick<Row, M & keyof Row> : Row;

type IncludedOf<R, I> = I extends object
  ? { -readonly [K in keyof I & keyof R as I[K] extends false | null | undefined ? never : K]: LoadedRelated<R[K], I[K]> }
  : unknown;

type LoadedRelated<Rel, Spec> =
  Rel extends Related<infer Row, infer Nested, infer Kind>
    ? Kind extends 'many'
      ? Loaded<Row, Nested, Spec>[]
      : Kind extends 'optional'
        ? Loaded<Row, Nested, Spec> | null
        : Loaded<Row, Nested, Spec>
    : never;

/**
 * A read's options O, refused where they name an option T does not have,
 * or include a relation R does not have, at any depth: a read's options
 * are inferred as they are written, so the check an object literal takes
 * against its type is written out here.
 */
export type Checked<O, T, R> = O &
  { readonly [K in Exclude<keyof O, keyof T>]: never } &
  (O extends { readonly include: infer I } ? { readonly include: CheckedInclude<I, R> } : unknown);

type CheckedInclude<I, R> = {
  readonly [K in keyof I]: K extends keyof R
    ? R[K] extends Related<infer Row, infer Nested, infer Kind>
      ? I[K] extends object
        ? Kind extends 'many'
          ? Checked<I[K], ManyIncludeOptions<Row, Nested>, Nested>
          : Checked<I[K], ReadOptions<Row, Nested>, Nested>
        : I[K]
      : never
    : never;
};

/** The order of findOne and findMany: a column's member, ascending or descending. */
export interface OrderBy<F extends string> {
  readonly field: F;
  readonly desc?: boolean;
}

/** The options of findOne and findMany. */
export interface FindOptions<F extends string, Row = unknown, R = unknown> extends ReadOptions<Row, R> {
  /** The order, by each column or to-one relation path in turn (#664). */
  readonly orderBy?: readonly OrderBy<F | RelationOrderPaths<R>>[];
  /** At most this many rows, 100 unless set; findMany alone. */
  readonly limit?: number;
  /** Skips this many rows first; findMany alone. */
  readonly offset?: number;
  /** Reads soft-deleted rows too. */
  readonly includeDeleted?: boolean;
  /**
   * Reads soft-deleted rows alone (#1360), the last deleted first unless
   * orderBy orders them. On a table that composes Tree it leaves out the
   * rows another row's delete took along. A table without deletedAt throws.
   */
  readonly deletedOnly?: boolean;
  /** false reads the rows without counting them first: findMany's total is then undefined (D89). */
  readonly count?: boolean;
}

/**
 * findMany's total under options O: undefined when O's count is false
 * (D89), a number when it counts, and either when O's count may be either.
 */
export type TotalOf<O> = O extends { readonly count?: infer C } ? (C extends false ? undefined : number) : number;

/** The order findPage reads rows in: a sort field, ascending or descending; ties break by the key in the direction of the last term. */
export interface PageSortOf<S extends string> {
  readonly field: S;
  readonly desc?: boolean;
  /** Optional multi-field terms when passed a PageSort from readPage (D60, amended). */
  readonly terms?: readonly { readonly field: S; readonly desc?: boolean }[];
}

/** The options of findPage. */
export interface PageOptions<S extends string, K, Row = unknown, R = unknown> extends ReadOptions<Row, R> {
  /** The order: one sort term or an ordered list of terms; the key ascending unless set. */
  readonly sort?: PageSortOf<S> | readonly PageSortOf<S>[];
  /** The key of the last row of the page before; the first page without it. */
  readonly after?: K | null;
  /** The rows a page holds, 1 or more; 100 unless set. */
  readonly limit?: number;
  /** Reads soft-deleted rows too. */
  readonly includeDeleted?: boolean;
  /**
   * Reads soft-deleted rows alone (#1360), the last deleted first unless
   * sort orders them, as findMany's option does. A page after a key whose
   * row was restored since is a PageKeyError in that order, which the row
   * has no place in.
   */
  readonly deletedOnly?: boolean;
}

/** A page of rows in findPage's order, and the key of its last row when more follow. */
export interface RowPage<R, K> {
  readonly rows: R[];
  readonly next: K | null;
}

/**
 * What an upsert did with a row (D89): inserted it; updated the row that
 * held its key; or left that row as it was, since the update set no field,
 * or, with onlyIfChanged, since each field it set already held its value.
 */
export type UpsertStatus = 'inserted' | 'updated' | 'unchanged';

/** A row an upsert wrote or found, and what it did with it. */
export interface UpsertResult<Row> {
  readonly row: Row;
  readonly status: UpsertStatus;
}

/** The options of upsertOne and upsertOneResult. */
export interface UpsertOptions {
  /**
   * Updates the row that holds the key only when a field the update sets
   * differs from what the row holds, IS DISTINCT FROM; a row it leaves as
   * it was keeps its updatedAt and updatedBy, fires no trigger, and is
   * unchanged (D89). An encrypted field compares its plaintext. A key over
   * an expression cannot read such a row back, and is refused.
   */
  readonly onlyIfChanged?: boolean;
}

/** The options of upsertMany. */
export interface UpsertManyOptions extends UpsertOptions {
  /** The most rows one statement writes, 1 or more; as many as Postgres binds the parameters of unless set, fewer when the table has more columns. */
  readonly batch?: number;
}

/** The members upsertMany takes from each input into the row that holds its key: an update's, but updatedBy, which it stamps. */
export type UpsertField<Update> = Exclude<keyof Update & string, 'updatedBy'>;

/**
 * The reads of a table, and of a projection (D90). Each read's options
 * may select members and include relations, and its rows hold what they
 * name: Loaded<Row, Relations, O>.
 */
export interface ReadRepository<Row, Filter, OrderField extends string, SortField extends string, Key, PageKey, Relations = unknown> {
  /** The live row whose key is id; NotFoundError when there is none. */
  getOne<const O extends ReadOptions<Row, Relations> = {}>(id: Key, options?: Checked<O, ReadOptions<Row, Relations>, Relations>): Promise<Loaded<Row, Relations, O>>;
  /** The live rows whose keys are among ids, by key, in its wire form; a key no live row holds is absent. */
  getManyByIds(ids: readonly Key[]): Promise<Map<Key, Row>>;
  /** The first row filter finds, in the options' order, or null. */
  findOne<const O extends FindOptions<OrderField, Row, Relations> = {}>(
    filter?: Filter | null,
    options?: Checked<O, FindOptions<OrderField, Row, Relations>, Relations>
  ): Promise<Loaded<Row, Relations, O> | null>;
  /** The rows filter finds, in the options' order, a limit of them at a time, and how many it finds in all, unless count is false (D89). */
  findMany<const O extends FindOptions<OrderField, Row, Relations> = {}>(
    filter?: Filter | null,
    options?: Checked<O, FindOptions<OrderField, Row, Relations>, Relations>
  ): Promise<{ rows: Loaded<Row, Relations, O>[]; total: TotalOf<O> }>;
  /** A page of the rows filter finds, in the sort's order, after the key of the page before (D60, amended). */
  findPage<const O extends PageOptions<SortField, PageKey, Row, Relations> = {}>(
    filter?: Filter | null,
    options?: Checked<O, PageOptions<SortField, PageKey, Row, Relations>, Relations>
  ): Promise<RowPage<Loaded<Row, Relations, O>, PageKey>>;
}

/**
 * What a write of one row through updateOne or deleteOne takes beside its
 * key and fields: the caller's preconditions (D16, D104), each use's entry
 * by its use id ({ Lease: { token } }), which the behaviors' core checks
 * before it reads the row and each use's guard holds the write to; and on
 * updateOne, expectedFences (D119), each @fenced field and the counter value
 * the caller read, which the update compares and advances by one, throwing
 * VersionConflictError when the live row has moved or NotFoundError when no
 * live row holds the key.
 */
export interface WriteOptions<Preconditions = Readonly<Record<string, unknown>>, Fences = Readonly<Record<string, number>>> {
  readonly preconditions?: Preconditions;
  readonly expectedFences?: Fences;
  /** Expected _version of the live row on a @versioned or @optimistic table (D106); throws VersionConflictError if the row has moved or NotFoundError if absent. */
  readonly expectedVersion?: number;
}

/**
 * What a create of one row through createOne takes beside its fields: each
 * use's create parameters, by the use's member ({ recurrence: { recurrence:
 * { anchor, rule, start } } }), which the behaviors' core checks and each
 * use's initializer runs in the create's command, so the row is inserted
 * with what they set, in one transaction and one version (#729). The
 * generated orm.ts types them per table (<Type>CreateBehaviors), a member
 * for each use whose behavior declares create parameters; a table that
 * composes no behaviors refuses them.
 *
 * import gives the row the times it was made and last written at, as an
 * import of rows from another system does (#1044, ImportTimes). Only a
 * caller holding the database's importPermission may give it.
 */
export interface CreateOptions<Behaviors = Readonly<Record<string, unknown>>> {
  readonly behaviors?: Behaviors;
  readonly import?: ImportTimes;
}

/**
 * The times createOne writes a row with in place of the database's clock
 * (#1044): an import's, of a row made in another system. The repository's
 * caller must hold the database's importPermission (the DB service's
 * outputs.sql.importPermission), which orm.withBehaviorCaller({ subject,
 * permissions }) gives it; a database that names none lets nobody, and a
 * create that gives times without it throws ImportForbiddenError and
 * writes nothing. Each time is a valid Date not after the host's clock,
 * and updatedAt is not before createdAt; a table with no createdAt
 * column, or none for an updatedAt given, takes none.
 */
export interface ImportTimes {
  /** The row's createdAt. */
  readonly createdAt: Date;
  /** The row's updatedAt. Absent, it is createdAt: the row was last written when it was made. */
  readonly updatedAt?: Date;
}

/** The repository of a table. */
export interface Repository<
  Row,
  Create,
  Update,
  Filter,
  OrderField extends string,
  SortField extends string,
  UniqueKey extends readonly string[],
  Key,
  PageKey,
  Relations = unknown,
  Preconditions = Readonly<Record<string, unknown>>,
  CreateBehaviors = Readonly<Record<string, unknown>>,
  Fences = Readonly<Record<string, number>>,
> extends ReadRepository<Row, Filter, OrderField, SortField, Key, PageKey, Relations> {
  /**
   * Inserts a row; an optional member left unset takes its column's default. options.behaviors are a behavior table's create parameters, by use member (#729).
   * options.import gives the row its createdAt and updatedAt, as an import does (#1044): its caller must hold the database's importPermission, else ImportForbiddenError.
   */
  createOne(input: Create, options?: CreateOptions<CreateBehaviors>): Promise<Row>;
  /** Inserts the rows in one statement, DEFAULT for each column a row leaves unset that another sets. A row's times are the database's clock's: an import creates row by row, with createOne. */
  createMany(inputs: readonly Create[]): Promise<Row[]>;
  /** Sets the members update sets, null setting a column NULL, on the live row whose key is id; NotFoundError when there is none, VersionConflictError when an expectedFences counter has moved. */
  updateOne(id: Key, update: Update, options?: WriteOptions<Preconditions, Fences>): Promise<Row>;
  /**
   * Updates the live row whose key is id only when its stored `_version`
   * equals expectedVersion (#679). Throws VersionConflictError when a live row
   * exists at another version and NotFoundError when no live row holds id.
   */
  updateOneIfVersion(id: Key, expectedVersion: number, update: Update, options?: WriteOptions<Preconditions, Fences>): Promise<Row>;
  /** Sets the members update sets on the live rows filter finds, and resolves to how many. */
  updateMany(filter: Filter | null, update: Update): Promise<number>;
  /**
   * Inserts input, or, when a row already holds its value of the unique key
   * on, applies update to that row instead, and returns the row (D79). An
   * update that sets no member leaves the row as it is. On a
   * soft-deletable table, a deleted row that holds the key is left as it is,
   * and upsertOne throws NotFoundError.
   */
  upsertOne(input: Create, on: UniqueKey, update: Update, options?: UpsertOptions): Promise<Row>;
  /** upsertOne, and what it did: inserted, updated or unchanged (D89). */
  upsertOneResult(input: Create, on: UniqueKey, update: Update, options?: UpsertOptions): Promise<UpsertResult<Row>>;
  /**
   * Inserts each input, or, when a row already holds its value of the
   * unique key on, sets each of update's fields of that row to the value
   * the input would have inserted, and returns each input's row and status,
   * in the inputs' order (D89). One statement writes a batch of rows; more
   * rows than a batch take a statement per batch, in one transaction. An
   * update of no field leaves each such row as it is; a deleted row of a
   * soft-deletable table that holds a key throws NotFoundError, as
   * upsertOne does. Two inputs of one batch that hold one key fail the
   * statement, unless the table composes behaviors, update names a field
   * and a row holds the key, which each input's update then updates in
   * turn, through the core. A key over an expression is refused: the rows the statement
   * returns are matched to the inputs by the key's columns.
   */
  upsertMany(inputs: readonly Create[], on: UniqueKey, update: readonly UpsertField<Update>[], options?: UpsertManyOptions): Promise<UpsertResult<Row>[]>;
  /** Deletes the live row whose key is id, stamping it on a soft-deletable table; NotFoundError when there is none. options.preconditions are a behavior table's (D104). */
  deleteOne(id: Key, options?: WriteOptions<Preconditions>): Promise<void>;
  /**
   * Deletes the live row whose key is id only when its stored `_version`
   * equals expectedVersion (#679). Throws VersionConflictError when a live row
   * exists at another version and NotFoundError when no live row holds id.
   */
  deleteOneIfVersion(id: Key, expectedVersion: number, options?: WriteOptions<Preconditions>): Promise<void>;
  /** Deletes the rows filter finds, stamping them on a soft-deletable table, and resolves to how many. */
  deleteMany(filter: Filter | null): Promise<number>;
}

/** Options for exportChain on an @auditChain repository (#925). */
export interface AuditExportOptions {
  readonly signer?: AuditSigner;
  readonly now?: Date;
}

/**
 * Append-only repository for an @auditChain or chained @accessLog table (#925).
 * Provides reads plus append, verifyChain, and exportChain while omitting
 * mutating update/delete/upsert methods.
 */
export interface AuditChainRepository<
  Row,
  Create,
  Filter,
  OrderField extends string,
  SortField extends string,
  Key,
  PageKey,
  Relations = unknown,
> extends ReadRepository<Row, Filter, OrderField, SortField, Key, PageKey, Relations> {
  /** Acquires a per-scope lock, reads the latest (seq, entry_hash), computes seq+1 and entry_hash, and inserts. */
  append(input: Create): Promise<Row>;
  /** Reads rows for scopeId in sequence order and verifies the SHA-256 hash chain. */
  verifyChain(scopeId?: string, opts?: VerifyChainOptions): Promise<ChainVerificationResult>;
  /** Verifies and exports the scope's chain with an optionally signed head checkpoint. */
  exportChain(scopeId?: string, opts?: AuditExportOptions): Promise<ChainExportBundle>;
}

/** What the repository of a @versioned or @optimistic table adds for IfVersion fences (D106). */
export interface OptimisticRepository<Row, Update, Key, Preconditions = Readonly<Record<string, unknown>>, Fences = Readonly<Record<string, number>>> {
  /** Updates the live row whose key is id only if its current _version matches expectedVersion; throws VersionConflictError on mismatch or NotFoundError if absent. */
  updateOneIfVersion(id: Key, expectedVersion: number, update: Update, options?: Omit<WriteOptions<Preconditions, Fences>, 'expectedVersion'>): Promise<Row>;
  /** Deletes the live row whose key is id only if its current _version matches expectedVersion; throws VersionConflictError on mismatch or NotFoundError if absent. */
  deleteOneIfVersion(id: Key, expectedVersion: number, options?: Omit<WriteOptions<Preconditions, Fences>, 'expectedVersion'>): Promise<void>;
}

/** A historical snapshot of a @versioned table row (D17, D79). */
export interface HistoryRecord<Row> {
  readonly version: number;
  readonly operation: string;
  readonly recordedAt: Date;
  readonly value: Row;
}

/** A key and version pair for batch history reads (D166). */
export interface VersionKey<Key> {
  readonly id: Key;
  readonly version: number;
}

/** Options for listVersions and listAsOfBy history reads. */
export interface HistoryOptions {
  readonly limit?: number;
  readonly offset?: number;
}

/** What the repository of a @versioned table adds (D17, D79). */
export interface VersionedRepository<Row, Key> {
  /** Reads the historical row at version; throws NotFoundError if absent or a delete tombstone. */
  getVersion(id: Key, version: number): Promise<Row>;
  /** Reads many historical rows in key order; missing versions and delete tombstones return null. */
  getVersions<const S extends readonly (keyof Row & string)[] | undefined = undefined>(
    keys: readonly VersionKey<Key>[],
    options?: { readonly select?: S }
  ): Promise<((S extends readonly (keyof Row & string)[] ? Pick<Row, S[number]> : Row) | null)[]>;
  /** Lists history records for id ordered by version ascending. */
  listVersions(id: Key, options?: HistoryOptions): Promise<HistoryRecord<Row>[]>;
  /** Reads the latest live historical row at or before ts; throws NotFoundError if absent, deleted, or soft-deleted. */
  getAsOf(id: Key, ts: Date | string): Promise<Row>;
  /** Lists the latest live historical rows referencing relationId through relationField at or before ts. */
  listAsOfBy(relationField: string, relationId: unknown, ts: Date | string, options?: HistoryOptions): Promise<HistoryRecord<Row>[]>;
  /** Prunes superseded history rows older than retentionDays (Postgres only, when retentionDays is declared). */
  pruneHistory(retentionDays: number, chunkRows?: number): Promise<number>;
}

/** Options for refreshing a materialized projection view (#664). */
export interface RefreshOptions {
  /**
   * Runs `REFRESH MATERIALIZED VIEW CONCURRENTLY` so reads are not blocked
   * while the view refreshes. Requires the view's unique index and cannot run
   * inside a transaction block.
   */
  readonly concurrently?: boolean;
}

/** What the repository of a materialized projection view adds (#664). */
export interface MaterializedViewRepository {
  /** Recomputes the materialized projection view. */
  refresh(options?: RefreshOptions): Promise<void>;
}

/** What the repository of a table with an Encrypted<T> column adds (D85). */
export interface EncryptedRepository {
  /**
   * Reseals under the current field key every envelope another key of the
   * keyring sealed, batch rows at a time, deleted rows among them, and
   * resolves to how many rows it resealed. Run it after a rotation puts a
   * new key first, before the old one leaves the secret.
   */
  reencrypt(options?: { readonly batch?: number }): Promise<number>;
}

/**
 * A metric nearest orders rows by (D84): cosine distance, 1 less the
 * cosine similarity; Euclidean (L2) distance; or the inner product,
 * largest first, whose distance is its negative. An hnsw or ivfflat index
 * with the metric's operator class, vector_cosine_ops, vector_l2_ops or
 * vector_ip_ops (halfvec_cosine_ops, halfvec_l2_ops or halfvec_ip_ops on a
 * @halfvec column), serves it.
 */
export type VectorMetric = 'cosine' | 'l2' | 'ip';

/**
 * How a vector index's scan goes on past the candidates it reads first
 * (pgvector 0.8 and later, D89): off reads efSearch candidates, or an
 * ivfflat index's probes lists, and keeps those the filter keeps, so a
 * filter that keeps few rows may leave fewer than k; relaxed_order scans
 * on until it has k rows or has read maxScanTuples tuples (maxProbes
 * lists), in an order a little out of the distance's; strict_order, which
 * an hnsw index alone takes, scans on in the distance's order.
 */
export type IterativeScan = 'off' | 'relaxed_order' | 'strict_order';

/** The options of nearest. */
export interface NearestOptions<Filter, Key = string, Row = unknown, R = unknown> extends ReadOptions<Row, R> {
  /** The most rows nearest reads, 1 or more; 10 unless set. */
  readonly k?: number;
  /** The metric; cosine unless set. */
  readonly metric?: VectorMetric;
  /** The rows nearest reads from, as findMany's filter keeps them. */
  readonly filter?: Filter | null;
  /** Reads soft-deleted rows too. */
  readonly includeDeleted?: boolean;
  /** Leaves out the rows of these keys: the row whose vector is asked for, say (D89). */
  readonly excludeIds?: readonly Key[];
  /**
   * The settings of the vector index's scan (D89), which nearest sets for
   * its transaction, in a transaction of its own when none is open, and
   * which in a transaction already open hold until it ends, as SET LOCAL's
   * do. efSearch is hnsw's ef_search, the candidates a scan reads, 1 to
   * 1000 (40 unless set); maxScanTuples the tuples an iterative scan reads
   * at most (20000); probes ivfflat's lists a scan reads, 1 to 32768 (1);
   * maxProbes the lists an iterative one reads at most. iterativeScan sets
   * both indexes' iterative scan, ivfflat's but to strict_order, which it
   * has not.
   */
  readonly efSearch?: number;
  readonly iterativeScan?: IterativeScan;
  readonly maxScanTuples?: number;
  readonly probes?: number;
  readonly maxProbes?: number;
}

/** A row nearest read, and its distance from the vector by the metric. */
export interface Neighbour<Row> {
  readonly row: Row;
  readonly distance: number;
}

/** What the repository of a table with a vector column adds (D84). */
export interface VectorRepository<Row, Filter, VectorField extends string, Key = string, Relations = unknown> {
  /**
   * The rows filter keeps whose field is nearest vector, by the metric,
   * nearest first, at most k of them, each with its distance. A vector
   * index serves the order and finds approximate neighbours; a filter that
   * keeps few rows may leave fewer than k. A row whose field is null has no
   * distance and is left out. Supports select and include (#664).
   */
  nearest<const O extends NearestOptions<Filter, Key, Row, Relations> = {}>(
    field: VectorField,
    vector: readonly number[],
    options?: Checked<O, NearestOptions<Filter, Key, Row, Relations>, Relations>
  ): Promise<Neighbour<Loaded<Row, Relations, O>>[]>;
}

/** The repository of a soft-deletable table, which can remove a row too. */
export interface SoftDeleteRepository<
  Row,
  Create,
  Update,
  Filter,
  OrderField extends string,
  SortField extends string,
  UniqueKey extends readonly string[],
  Key,
  PageKey,
  Relations = unknown,
  Preconditions = Readonly<Record<string, unknown>>,
  CreateBehaviors = Readonly<Record<string, unknown>>,
  Fences = Readonly<Record<string, number>>,
> extends Repository<Row, Create, Update, Filter, OrderField, SortField, UniqueKey, Key, PageKey, Relations, Preconditions, CreateBehaviors, Fences> {
  /** Removes the row whose key is id, deleted or not; NotFoundError when there is none. */
  hardDeleteOne(id: Key): Promise<void>;
  /**
   * Restores the soft-deleted row whose key is id (#1042): clears its
   * deletedAt and deletedBy, so every read holds it again, and resolves to
   * the row. It is held to what deleteOne is: a row the caller may write
   * (D156), and an acting user, without whom it throws NoUserError. patch
   * sets own fields in the same statement, held to what updateOne holds
   * them to, a new parent's audience among them (#1360): a unique key
   * another live row took while this one was deleted fails a restore, as it
   * fails any write, unless patch gives another value.
   * options.expectedVersion fences it as a delete's does. NotFoundError when
   * the key holds no deleted row, a live row's among them. A table that
   * composes behaviors restores through the behaviors' core.
   */
  restore(id: Key, patch?: Update, options?: WriteOptions<Preconditions>): Promise<Row>;
}

/**
 * A table's repository as the runtime's own modules (per-record access,
 * the notifier, the inbound path, the agents, search, the calendar and the
 * routes) reach it through an ORM whose generated types they do not hold:
 * the definition it runs on, and its reads and writes over plain rows, Row
 * as the module reads a row. Each repository of an ORM is one, beneath the
 * Repository its generated orm.ts types it as; a module that needs less
 * picks what it needs.
 */
export interface PlainRepository<Row = Record<string, unknown>> {
  readonly def: TableDefinition;
  findOne(filter: Readonly<Record<string, unknown>> | null | undefined, options?: Readonly<Record<string, unknown>>): Promise<Row | null>;
  findMany(filter: Readonly<Record<string, unknown>> | null | undefined, options?: Readonly<Record<string, unknown>>): Promise<{ rows: Row[]; total?: number }>;
  findPage(filter: Readonly<Record<string, unknown>> | null | undefined, options?: Readonly<Record<string, unknown>>): Promise<RowPage<Row, unknown>>;
  createOne(input: Readonly<Record<string, unknown>>, options?: CreateOptions): Promise<Row>;
  createMany(inputs: readonly Readonly<Record<string, unknown>>[]): Promise<Row[]>;
  updateOne(id: unknown, update: Readonly<Record<string, unknown>>, options?: WriteOptions): Promise<Row>;
  updateOneIfVersion?(id: unknown, expectedVersion: number, update: Readonly<Record<string, unknown>>, options?: WriteOptions): Promise<Row>;
  updateMany(filter: Readonly<Record<string, unknown>> | null, update: Readonly<Record<string, unknown>>): Promise<number>;
  upsertOne?(input: Readonly<Record<string, unknown>>, on: readonly string[], update: Readonly<Record<string, unknown>>, options?: UpsertOptions): Promise<Row>;
  deleteOne(id: unknown, options?: WriteOptions): Promise<void>;
  deleteOneIfVersion?(id: unknown, expectedVersion: number, options?: WriteOptions): Promise<void>;
  deleteMany(filter: Readonly<Record<string, unknown>> | null): Promise<number>;
  /** On a table with deletedAt (SoftDeleteRepository). */
  restore?(id: unknown, patch?: Readonly<Record<string, unknown>>, options?: WriteOptions): Promise<Row>;
}

/** What createOrm and ormOf take beside the pool. */
export interface OrmOptions {
  /**
   * The acting user's id, as withUser takes one, or null for no one.
   * Unset, the ORM acts as the caller of the operation being run (D87).
   */
  readonly user?: string | null;
  /**
   * The keys of the database's Encrypted<T> fields (D85): the DB service's
   * key secret, as its text, the SecretValue an env config holds it in, or
   * a keyring. A read or a write of such a field without them throws
   * FieldEncryptionError.
   */
  readonly fieldKeys?: FieldKeys;
  /**
   * The behaviors' core (D103, ./rules) the repositories of a database
   * whose definition holds a layout run their commands on: the generated
   * createOrm passes @superschematic/rules's, made on first use
   * (withRulesCore).
   */
  readonly rules?: RulesCore;
  /**
   * The Postgres schema every statement of the ORM runs in (#1094): each
   * in a transaction whose first statement is SET LOCAL search_path TO
   * that schema alone, so the connection returns to its pool as it left
   * it, behind a pooler in transaction mode too. A statement outside a
   * transaction runs in one of its own. The name is checked here
   * (checkSchemaName), and createOrm throws SchemaBindingError for one
   * that is no schema's, the empty string among them, and for a
   * definition of SQLite's, which has no schemas.
   *
   * A member that is there and undefined or null is a schema that is
   * missing, and throws: leave the member out to open an ORM bound to no
   * schema, which runs on the connection's own search_path.
   */
  readonly schema?: string;
  /**
   * True throws SchemaBindingError unless the ORM is bound to a schema:
   * by schema, or by a pool schemaPool bound. A host that serves a schema
   * per request sets it, so a schema it failed to resolve opens no ORM on
   * the connection's own search_path.
   */
  readonly requireSchema?: boolean;
  /**
   * The schemas, after schema on the search_path, that hold the extensions
   * its tables use: SET LOCAL search_path TO "app", "extensions". With
   * schema alone an extension in public is not found, so a CITEXT column
   * compares as text, with case, and an unqualified pg_trgm or pgcrypto
   * function fails. They are named, in order, and nothing else is added;
   * none, or an empty list, is schema alone.
   *
   * Each is checked as schema is (checkSchemaName), and createOrm throws
   * SchemaBindingError for one named twice, one that is schema, and any
   * given with no schema. A name schema lacks resolves in an extension
   * schema, so list a schema that holds extensions alone, as one created
   * for them, and give the migrate runner the same list
   * (--extension-schema), which refuses one that holds anything else.
   */
  readonly extensionSchemas?: readonly string[];
  /**
   * Answers the permissions subjects hold now, for the behaviors' core
   * (#1097, ./rules's PermissionsLookup): what an Approvals requirement
   * with recheckPermission reads of the subjects who signed earlier, where
   * the identity tables are not the database's. It is asked each time the
   * core asks, never from what a request's caller held when it began, and
   * in place of the layout's identity tables.
   */
  readonly permissionsLookup?: PermissionsLookup;
  /**
   * The host's formula evaluator (#1314, ./rules-formulas):
   * @superschematic/formulas makes one. With it a write through the
   * behaviors' core that leaves a row with a stale formula settles the
   * row's sources in the write's own transaction, so a createOne and an
   * updateOne resolve to the row with their values, and an operation's
   * write leaves them settled; on D1, which has no interactive
   * transaction, the settle is a second batch after the write's. A field
   * that names its function is the implementation's to settle, and so is
   * one that awaits it. A settle the core refuses leaves the row stale,
   * and the write stands. Without it a source is settled by hand, as a
   * named function is (the Formulas use's pending and settle).
   */
  readonly formulas?: FormulaRunner;
  /**
   * The caller the repositories settle formulas as (formulas): the host
   * itself, which each settle gives the permission its table's Formulas
   * config names. The subject "formulas" unless given.
   */
  readonly formulasCaller?: CoreCaller;
  /**
   * Called once after a transaction has committed, and its connection is
   * back in the pool, with each behavior queue the transaction wrote
   * messages to (#1095, ./behavior-wake's BehaviorWakeHook): the schema
   * the ORM is bound to, the queue's table and name, and the earliest
   * time a deadline it armed is due. A host publishes it as a hint to the
   * worker that drains the queues; the database's wake table
   * (outputs.sql.behaviorWake) is what survives a crash.
   *
   * It is not called for a transaction that wrote no such message, that
   * rolled back, or whose COMMIT failed, and what a rolled back savepoint
   * wrote is not reported. A transaction the host opened (orm.transaction)
   * reports at its own commit, never when an operation inside it ends.
   * What it returns is awaited before the write resolves; a hook that
   * throws or rejects is logged, and the write stands.
   */
  readonly onBehaviorWake?: BehaviorWakeHook;
  /**
   * Called once after a transaction has committed, and its connection is back
   * in the pool, with every behavior signal emitted during that transaction
   * (D77 primitive 2, #697). Not called on rollback or empty signal sets.
   */
  readonly onBehaviorSignals?: BehaviorSignalHook;
}

/** Who acts: a principal, as ctx.principal holds one, with its kind, whom it acts for and its grants, which its reads keep to (D156). */
export interface Actor extends Caller {
  readonly subject: string;
}

/** The isolation level a transaction runs at (D89); the server's default, read committed, unless set. */
export type IsolationLevel = 'read committed' | 'repeatable read' | 'serializable';

/** The options of an ORM's transaction (D89). */
export interface TransactionOptions {
  readonly isolation?: IsolationLevel;
  /** Begins it READ ONLY: a write in it fails. */
  readonly readOnly?: boolean;
}

/** The options of a raw query. */
export interface OrmQueryOptions {
  /**
   * Reads each row as a table's repository reads it, by its columns' names
   * (D89): a table's definition, which opens its Encrypted<T> columns too,
   * or the fields to read. A column of the definition the row does not
   * hold is left out, and one the definition does not name is dropped.
   */
  readonly decode?: TableDefinition | readonly RowField[];
}

/**
 * The members an ORM and a transaction hold beside their repositories. X is
 * what both hold beside these, which a transaction the ORM opens holds too:
 * a database's references and attachments (D154).
 */
export interface OrmMembers<R, X = unknown> {
  /**
   * The acting user's id, or undefined: for an ORM opened with no user of
   * its own, the caller of the operation being run (D87).
   */
  readonly actingUser: string | undefined;
  /** The ORM acting as the user id, which stamps createdBy, updatedBy and deletedBy, or as no one for null, wherever it runs. */
  withUser(id: string | null | undefined): this;
  /** The ORM acting as the principal's subject, or as no one without a principal or for a share link alone, its reads and writes kept to the principal (D156), wherever it runs. */
  as(principal: Actor | null | undefined): this;
  /** The ORM acting as the database's system actor (systemActorOf), for a job's or a worker's writes (D87). */
  asSystem(): this;
  /** The ORM bound to tenant for all tenant-scoped reads, writes, and transactions (#923). */
  inTenant(tenant: TenantContext): this;
  /**
   * The ORM whose behaviors' commands (a create, an update and a delete
   * through the core, and an operation, a deadline or a change given no
   * options.caller) run as caller (D103, D104): the subject and the
   * permissions the behaviors' configs name, such as Constants' and
   * StateRules' permission on an update. It is also the caller a create
   * that gives a row its times is held to (#1044): createOne's
   * options.import needs it to hold the database's importPermission.
   * Unset, a command runs as the acting user holding no permissions, the
   * system actor among them; null unsets it. Go's ORM is
   * WithBehaviorCaller.
   */
  withBehaviorCaller(caller: CoreCaller | null): this;
  /** Runs fn in a transaction, with repositories bound to it, and commits; rolls back when fn throws. options sets its isolation level and makes it read only (D89). */
  transaction<T>(fn: (tx: OrmTx<R, X>) => Promise<T>, options?: TransactionOptions): Promise<T>;
  /** Runs a statement: a text and its values, or a pg query config, as enqueue passes one; options.decode reads its rows as a table's repository does (D89). */
  query<Row = Record<string, unknown>>(text: string | OrmQueryConfig, values?: readonly unknown[], options?: OrmQueryOptions): Promise<OrmQueryResult<Row>>;
  /** Runs a statement and resolves to how many rows it changed. */
  exec(text: string, values?: readonly unknown[]): Promise<number>;
}

/**
 * An ORM: its repositories, by table, the members X its transactions hold
 * too (a database's references and attachments, D154), and the members of
 * OrmMembers.
 */
export type Orm<R, X = unknown> = R & X & OrmMembers<R, X>;

/** A transaction: its repositories, bound to it, the members X, and raw SQL on it. */
export type OrmTx<R, X = unknown> = R &
  X &
  Omit<OrmMembers<R, X>, 'transaction'> & {
    /**
     * Runs fn in a transaction nested in this one, a savepoint (D89): when
     * fn throws, its writes are rolled back and this transaction goes on,
     * as it may after a statement of fn's failed.
     */
    transaction<T>(fn: (tx: OrmTx<R, X>) => Promise<T>): Promise<T>;
  };

/** The members a repository's table may not take, which an ORM holds itself. */
export const ORM_MEMBERS: readonly string[] = ['actingUser', 'withUser', 'as', 'asSystem', 'inTenant', 'withBehaviorCaller', 'transaction', 'query', 'exec', 'queries', 'references', 'attachments'];

/** The key an ORM and a transaction hold their dialect under, which no member name takes. */
const ORM_DIALECT = Symbol.for('superschematic.orm.dialect');

/** Why an ORM's database runs no transaction, on D1 (D182): what a batch is refused with (batch-routes.ts, #819). */
const ORM_NO_TRANSACTIONS = Symbol.for('superschematic.orm.noTransactions');

/** The key an ORM and a transaction hold their bound tenant and system-bypass flags under. */
const ORM_TENANT = Symbol.for('superschematic.orm.tenant');

/** The key an ORM and a transaction hold their database's definition under. */
const ORM_DEFINITION = Symbol.for('superschematic.orm.definition');

/** The key an ORM and a transaction hold actsAsLink's answer under. */
const ORM_ACTS_AS_LINK = Symbol.for('superschematic.orm.actsAsLink');

/**
 * Whether orm, an ORM or a transaction of one, acts for a share link with no
 * other credential (#1360); false for the system's, whoever calls, and for
 * anything that is no ORM.
 */
export function actsAsLink(orm: object): boolean {
  return (orm as { [ORM_ACTS_AS_LINK]?: () => boolean })[ORM_ACTS_AS_LINK]?.() ?? false;
}

/** The key an ORM and a transaction hold vouchedOrm's under. */
const ORM_VOUCHED = Symbol.for('superschematic.orm.vouched');

/** The key an ORM and a transaction hold calledOrm's under. */
const ORM_CALLED = Symbol.for('superschematic.orm.called');

/** The definition of the database orm, an ORM or a transaction of one, was opened with; undefined for anything else. */
export function ormDefinition(orm: object): OrmDefinition | undefined {
  return (orm as { [ORM_DEFINITION]?: OrmDefinition })[ORM_DEFINITION];
}

/**
 * orm acting as principal, whose writes it stamps and whose permissions the
 * behaviors ask, and reading and writing every row of the tenant: for the
 * one write a share link of the level edit gives whoever accepts it
 * (#1360), who has no access to the row until it is made. No package entry
 * exports it.
 *
 * @internal
 */
export function vouchedOrm<T extends object>(orm: T, principal: Actor): T {
  const vouched = (orm as { [ORM_VOUCHED]?: (principal: Actor) => T })[ORM_VOUCHED];
  if (!vouched) throw new TypeError('vouchedOrm: not an ORM the runtime opened');
  return vouched(principal);
}

/**
 * orm acting as the caller of a generated route, who may have a subject that
 * is no UUID, a service's name or another issuer's id: its reads keep to the
 * caller, a guest or a member (#1360), and it stamps no write. as(principal)
 * refuses such a subject, which its callers rely on. No package entry
 * exports it.
 *
 * @internal
 */
export function calledOrm(orm: object, principal: Actor | null): object {
  const called = (orm as { [ORM_CALLED]?: (principal: Actor | null) => object })[ORM_CALLED];
  return called ? called(principal) : (orm as { as(principal: Actor | null): object }).as(principal);
}

/** The key a repository holds requireSharing's check under, which no table's member takes. */
const REPOSITORY_SHARING = Symbol.for('superschematic.orm.repositorySharing');

/**
 * Throws unless the caller repository acts for may change whom the row whose
 * key is id is shared with: NotFoundError for a row it does not see, and
 * AccessRefusedError for one it sees and may not share. includeDeleted asks
 * it of a deleted row too. No package entry exports it.
 *
 * @internal
 */
export async function requireSharing(repository: object, id: unknown, includeDeleted = false): Promise<void> {
  const check = (repository as { [REPOSITORY_SHARING]?: (id: unknown, includeDeleted: boolean) => Promise<void> })[REPOSITORY_SHARING];
  if (!check) throw new TypeError('requireSharing: not a repository the runtime opened');
  await check.call(repository, id, includeDeleted);
}

/** The key a repository holds holdRow's lock under, which no table's member takes. */
const REPOSITORY_HOLD = Symbol.for('superschematic.orm.repositoryHold');

/**
 * Locks the row of repository, a transaction's, whose key is id, until the
 * transaction ends. Whoever writes a row's links and invitations holds the
 * row first (#1360), so that two of them wait for each other in one order.
 * SQLite has one writer at a time, and D1 no transaction to hold it in:
 * there it does nothing. No package entry exports it.
 *
 * @internal
 */
export async function holdRow(repository: object, id: unknown): Promise<void> {
  const hold = (repository as { [REPOSITORY_HOLD]?: (id: unknown) => Promise<void> })[REPOSITORY_HOLD];
  if (!hold) throw new TypeError('holdRow: not a repository the runtime opened');
  await hold.call(repository, id);
}

/**
 * The key an ORM and a transaction hold the read of a row's mentions under
 * (#1348), which the main entry's route runs (rowfeature-routes.ts) whichever
 * copy of the runtime opened them.
 */
const ORM_MENTIONS = Symbol.for('superschematic.orm.mentions');

/**
 * The people a row's documents mention and whether each may read it, for a
 * caller who may edit the row: NotFoundError for one who does not see it,
 * and AccessRefusedError for one who reads it and may not edit it. The
 * answer says of others what they may read, so it is asked past the
 * caller's own reach.
 */
async function mentionsFor(self: object, type: string, key: unknown): Promise<unknown> {
  // In a transaction, which names the tenant row-level security holds the reads to.
  return (self as { transaction<T>(fn: (tx: object) => Promise<T>): Promise<T> }).transaction(async tx => {
    const repository = Object.values(tx).find((value): value is TableRepository => value instanceof TableRepository && value.def.name === type);
    if (!repository) throw new Error(`mentions: the repositories hold no ${type}`);
    await repository[REPOSITORY_EDITING](key);
    return mentionsOf((tx as { asSystem(): object }).asSystem(), type, key);
  });
}

/** What a caller may do with a row of a table whose @audience lists levels (#1400): a RowAccess. */
export interface RowAccess {
  /** The last of the table's levels the caller holds on the row. */
  readonly level: AudienceLevel;
  /** Whether the caller may change whom the row is shared with. */
  readonly shares: boolean;
}

/**
 * The key an ORM and a transaction hold the read of a caller's access to a
 * row under (#1400), which the main entry's routes run (rowfeature-routes.ts,
 * share-routes.ts) whichever copy of the runtime opened them.
 */
const ORM_ACCESS = Symbol.for('superschematic.orm.access');

/** The key a repository holds the read of its caller's access to a row under, which no table's member takes. */
const REPOSITORY_ACCESS = Symbol.for('superschematic.orm.repositoryAccess');

/** What the ORM's caller may do with type's row key: NotFoundError for a row it does not see. */
async function accessFor(self: object, type: string, key: unknown): Promise<RowAccess> {
  // In a transaction, so the level and the owner are one moment's, and row-level security has its tenant.
  return (self as { transaction<T>(fn: (tx: object) => Promise<T>): Promise<T> }).transaction(async tx => {
    const repository = Object.values(tx).find((value): value is TableRepository => value instanceof TableRepository && value.def.name === type);
    if (!repository) throw new Error(`access: the repositories hold no ${type}`);
    return repository[REPOSITORY_ACCESS](key);
  });
}

/** The key a repository holds the check of who may edit a row under, which no table's member takes. */
const REPOSITORY_EDITING = Symbol.for('superschematic.orm.repositoryEditing');

/** The key an ORM in no transaction holds the query heldQuery runs under. */
const ORM_HELD_QUERY = Symbol.for('superschematic.orm.heldQuery');

/** The raw query of an ORM or a transaction, of a text and its values. */
interface QueryShape {
  query(text: string, values?: readonly unknown[]): Promise<OrmQueryResult<Record<string, unknown>>>;
}

/**
 * Runs a statement the runtime writes itself over a database's tables, a
 * read of references or of the search index, as a repository runs its own:
 * on Postgres, outside a transaction, in one that sets the tenant, or the
 * system's bypass, row-level security holds the rows to. A raw query sets
 * neither. In a transaction it is the transaction's raw query, since the
 * transaction set them when it began.
 */
export function heldQuery(orm: object, text: string, values: readonly unknown[]): Promise<OrmQueryResult<Record<string, unknown>>> {
  const held = (orm as { [ORM_HELD_QUERY]?: QueryShape['query'] })[ORM_HELD_QUERY];
  return held ? held(text, values) : (orm as QueryShape).query(text, values);
}

/** The key a transaction holds the behavior queues it has written messages to under (takeBehaviorWakes). */
const ORM_WAKES = Symbol.for('superschematic.orm.behaviorWakes');

/**
 * Takes the behavior queues a transaction has written messages to so far
 * (#1095), and leaves none behind: OrmOptions.onBehaviorWake then reports
 * only what the transaction writes after. It is for a host that commits
 * the work of a transaction as part of something larger and sends the
 * hint itself once that has committed, or drops it when it has not. On an
 * ORM that is in no transaction, and on anything else, it takes nothing.
 * What it takes inside a savepoint that is rolled back afterwards was
 * never committed: take at the end.
 */
export function takeBehaviorWakes(tx: object): BehaviorWake[] {
  const collector = tx === null || typeof tx !== 'object' ? undefined : (tx as { [ORM_WAKES]?: BehaviorWakeCollector })[ORM_WAKES];
  return collector instanceof BehaviorWakeCollector ? collector.take() : [];
}

/**
 * The dialect an ORM or a transaction runs its statements in (D186):
 * 'sqlite' for one sqliteOrm opened, 'postgres' for the rest. A read across
 * tables written as raw SQL (the calendar's occurrences, search) writes its
 * statement in it.
 */
export function ormDialect(orm: object): 'postgres' | 'sqlite' {
  return (orm as { [ORM_DIALECT]?: 'postgres' | 'sqlite' })[ORM_DIALECT] ?? 'postgres';
}

/**
 * Returns the effective tenant context and system-bypass state for an ORM or
 * transaction handle, combining any explicitly bound `inTenant` / `asSystem`
 * state with ambient `currentTenant()` / `isSystemBypass()`.
 */
export function ormTenantScope(orm: object): QueryTenantScope {
  const state = (orm as { [ORM_TENANT]?: { readonly tenant?: TenantContext; readonly bypass: boolean } })[ORM_TENANT];
  return effectiveTenantOf(state?.tenant, state?.bypass ?? false);
}

const DEFAULT_TENANT_SET_LOCAL = "SELECT set_config('app.tenant_id', $1, true)";
const DEFAULT_TENANT_BYPASS_LOCAL = "SELECT set_config('app.tenant_bypass', 'on', true)";

interface TenantLocalStatement {
  readonly sql: string;
  readonly values: unknown[];
}

function quoteSqlIdentifier(name: string): string {
  return `"${name.replaceAll('"', '""')}"`;
}

function effectiveTenantOf(boundTenant: TenantContext | undefined, systemBypass: boolean): QueryTenantScope {
  return {
    tenant: boundTenant ?? currentTenant(),
    bypass: systemBypass || isSystemBypass(),
  };
}

function hasTenantScopedFeatures(orm: OrmDefinition): boolean {
  for (const def of Object.values(orm.tables)) {
    if (def.tenantScoped) return true;
  }
  if (orm.queries) {
    for (const q of Object.values(orm.queries)) {
      if (q.tenant && q.tenant.length > 0) return true;
    }
  }
  return false;
}

function tenantLocalConfig(orm: OrmDefinition, scope: QueryTenantScope, table?: TableDefinition): TenantLocalStatement | undefined {
  if (orm.dialect === 'sqlite') return undefined;
  if (scope.tenant) {
    return {
      sql: table?.statements.tenantSetLocal ?? DEFAULT_TENANT_SET_LOCAL,
      values: [scope.tenant.tenantId],
    };
  }
  if (scope.bypass && (hasTenantScopedFeatures(orm) || isSystemBypass())) {
    return {
      sql: table?.statements.tenantBypassLocal ?? DEFAULT_TENANT_BYPASS_LOCAL,
      values: [],
    };
  }
  return undefined;
}

/**
 * Fills a format string's %s and %d, in order, with args, and %% with %, as
 * Go's fmt.Sprintf fills the statements sqlutil writes.
 */
export function fill(format: string, ...args: readonly unknown[]): string {
  let i = 0;
  return format.replace(/%[sd%]/gu, verb => {
    if (verb === '%%') return '%';
    if (i >= args.length) throw new Error(`fill: ${JSON.stringify(format)} needs more than ${args.length} arguments`);
    return String(args[i++]);
  });
}

/**
 * What a dialect's entry gives the repositories' runtime beside a pool
 * (D182): the pg types each statement reads with on Postgres (./postgres's
 * ormOf), none on SQLite, and how a field keys secret is read into a
 * keyring, which ./fieldcrypt does with node:crypto on Postgres; an entry
 * without one (./d1 and ./sqlite) falls back to ./fieldcrypt-web over
 * WebCrypto so Encrypted<T> works on both Bun and Cloudflare Workers.
 */
export interface OrmRuntime {
  readonly types?: unknown;
  readonly parseFieldKeys?: (keys: FieldKeys) => FieldKeyringLike;
}

/** Runs a repository's statements: on a pool, or on the connection of a transaction. */
interface Runner {
  readonly queryable: OrmQueryable;
  readonly inTransaction: boolean;
  /** The ORM whose @checks a refused write is named by (CheckViolationError). */
  readonly orm?: OrmDefinition;
  /** The pg types each statement reads with on Postgres; none on SQLite (OrmRuntime). */
  readonly types?: unknown;
  /** The pool a write that takes more than one statement opens a transaction on, outside one (D89). */
  readonly pool?: OrmPool;
  /** What the pool over SQLite gives the repositories (OrmSqlite); absent on Postgres. */
  readonly sqlite?: OrmSqlite;
  /** What answers the behaviors' core's permissions read (OrmOptions.permissionsLookup); absent for an ORM opened with none. */
  readonly permissionsLookup?: PermissionsLookup;
  /** What the repositories settle formulas with (OrmOptions.formulas and formulasCaller, #1314); absent for an ORM opened with no evaluator. */
  readonly formulas?: FormulaSettling;
  /** Whom a committed transaction's behavior queues are reported to, and the schema they are in (OrmOptions.onBehaviorWake). */
  readonly wake?: WakeReport;
  /** The behavior queues the runner's transaction has written messages to; absent outside one. */
  readonly wakes?: BehaviorWakeCollector;
  /** Whom a committed transaction's behavior signals are reported to (OrmOptions.onBehaviorSignals, #697). */
  readonly signalHook?: BehaviorSignalHook;
  /** The behavior signals the runner's transaction has emitted; absent outside one. */
  readonly signals?: BehaviorSignalCollector;
}

/** What an ORM reports a committed transaction's behavior queues with: the host's hook, and the schema the ORM is bound to. */
interface WakeReport {
  readonly hook?: BehaviorWakeHook;
  readonly schema?: string;
}

/** What a transaction's runner keeps of the runner it began on: the types each statement reads with, SQLite's pool (OrmSqlite), the permissions lookup, what formulas are settled with, and what its behavior queues and signals are reported with and collected in. */
type RunnerBase = Pick<Runner, 'types' | 'sqlite' | 'permissionsLookup' | 'formulas' | 'wake' | 'wakes' | 'signalHook' | 'signals'>;

async function run(runner: Runner, text: string, values: unknown[]): Promise<{ rows: Record<string, unknown>[]; rowCount: number }> {
  try {
    const result = await runner.queryable.query(runner.types === undefined ? { text, values } : { text, values, types: runner.types });
    return { rows: result.rows as Record<string, unknown>[], rowCount: result.rowCount ?? 0 };
  } catch (error) {
    throw refusedWrite(runner.orm, error);
  }
}

/**
 * Runs statements as one unit (D182): one by one in a transaction of
 * SQLite's or Postgres's, and outside one, or on D1, whose transaction's
 * statements each commit as they run, as SQLite's batch, all of them or
 * none. Every statement is known before the first runs.
 */
async function runUnit(runner: Runner, statements: readonly OrmStatement[]): Promise<{ rows: Record<string, unknown>[]; rowCount: number }[]> {
  const sqlite = runner.sqlite;
  if (sqlite === undefined || statements.length === 1 || (runner.inTransaction && sqlite.noTransactions === undefined)) {
    const out: { rows: Record<string, unknown>[]; rowCount: number }[] = [];
    for (const statement of statements) out.push(await run(runner, statement.text, [...statement.values]));
    return out;
  }
  try {
    return await sqlite.batch(statements);
  } catch (error) {
    throw refusedWrite(runner.orm, error);
  }
}

type Values = Record<string, unknown>;

/**
 * The value of a row's one column, which a count or an EXISTS reads: pg
 * names it count or exists, SQLite after its expression (COUNT(*)), and
 * SQLite's EXISTS is 1 or 0 (D182).
 */
function firstValue(row: Record<string, unknown> | undefined): unknown {
  if (row === undefined) return undefined;
  for (const value of Object.values(row)) return value;
  return undefined;
}

/** A duration, or a list of them, as SQLite holds it: the scalar core's canonical text (D182). */
function sqliteDuration(value: unknown, codec: TableColumn): unknown {
  if (value === undefined || value === null) return null;
  const one = (v: unknown): string => {
    if (typeof v !== 'string') throw new Error(`${JSON.stringify(v)} is no duration`);
    return formatDuration(parseDuration(v));
  };
  if (codec.list && Array.isArray(value)) return value.map(v => (v === null || v === undefined ? null : one(v)));
  return one(value);
}

/** The alias an upsert returns whether it inserted a row as, sqlutil.UpsertInserted (D89). */
const UPSERT_INSERTED = '_inserted';

/** The most parameters Postgres binds in one statement, and the most an upsert's update stamps beside its rows (sqlutil.MaxParameters, sqlutil.UpsertStamps). */
const MAX_PARAMETERS = 65535;
const UPSERT_STAMPS = 2;

/** Each isolation level's SQL, as sqlutil.BeginTransaction writes it (D89). */
const ISOLATION_LEVELS: Readonly<Record<IsolationLevel, string>> = {
  'read committed': 'READ COMMITTED',
  'repeatable read': 'REPEATABLE READ',
  serializable: 'SERIALIZABLE',
};

/** The statement that begins a transaction of the options, sqlutil.BeginTransaction's. */
function beginStatement(options: TransactionOptions = {}): string {
  let begin = 'BEGIN';
  if (options.isolation !== undefined) {
    const level = ISOLATION_LEVELS[options.isolation];
    if (level === undefined) throw new Error(`orm: a transaction's isolation is ${Object.keys(ISOLATION_LEVELS).join(', ')}, not ${JSON.stringify(options.isolation)}`);
    begin += ` ISOLATION LEVEL ${level}`;
  }
  if (options.readOnly) begin += ' READ ONLY';
  return begin;
}

/**
 * Runs fn on a connection of pool, in a transaction begin opens, and
 * commits; rolls back when fn throws. A connection whose transaction could
 * not be ended is not returned to the pool. A pool that runs its own
 * transactions runs this one: SQLite's, and a pool bound to a schema
 * (schemaPool), whose transaction sets its search_path before tenantLocal
 * runs. On Postgres both end in runTransaction (./schema-binding), the one
 * place a transaction of the repositories begins, commits and rolls back.
 *
 * fn is handed the collector of the behavior queues the transaction
 * writes messages to (#1095). Once the transaction has committed and its
 * connection is released, wake's hook is called with what it holds, and
 * awaited; a transaction that throws, in fn, at its COMMIT or at its
 * rollback, reports nothing.
 */
async function inTransaction<T>(
  pool: OrmPool,
  begin: string,
  fn: (client: OrmQueryable, wakes: BehaviorWakeCollector, signals: BehaviorSignalCollector) => Promise<T>,
  tenantLocal?: TenantLocalStatement,
  wake?: WakeReport,
  signalHook?: BehaviorSignalHook
): Promise<T> {
  const wakes = new BehaviorWakeCollector(wake?.schema);
  const signals = new BehaviorSignalCollector();
  const work = (client: OrmQueryable): Promise<T> => fn(client, wakes, signals);
  let out: T;
  if (pool.transaction) {
    out =
      tenantLocal && !pool.sqlite
        ? await pool.transaction(begin, async client => {
            await client.query({ text: tenantLocal.sql, values: tenantLocal.values });
            return work(client);
          })
        : await pool.transaction(begin, work);
  } else {
    out = await runTransaction(pool, begin, tenantLocal ? [tenantLocal] : [], work);
  }
  // Committed, and its connection back in the pool.
  if (wake?.hook) await reportBehaviorWakes(wake.hook, wakes.take());
  if (signalHook) await reportBehaviorSignals(signalHook, signals.take());
  return out;
}

/** The text of a unique key's values in a row, each a column's value in its wire form, as an upsert matches the rows it returns to its inputs (D89); undefined when a value is unset. */
function keyText(columns: readonly TableColumn[], values: readonly unknown[]): string | undefined {
  const parts: unknown[] = [];
  for (const [i, column] of columns.entries()) {
    const value = values[i];
    if (value === undefined) return undefined;
    const wire = decodeValue(value, column);
    parts.push(wire instanceof Date ? wire.toISOString() : wire);
  }
  return JSON.stringify(parts);
}

/** What a read selects and includes, as the runtime reads it: a member of include is true or the options of a relation's read. */
interface ReadSpec {
  readonly select?: readonly string[];
  readonly include?: Readonly<Record<string, unknown>>;
  readonly includeDeleted?: boolean;
  readonly deletedOnly?: boolean;
  readonly orderBy?: readonly OrderBy<string>[];
  readonly limit?: number;
}

/** The columns a read selects, in order, and the members the caller selected, which every other column member leaves the rows for. */
interface Selection {
  readonly columns: readonly TableColumn[];
  readonly kept?: ReadonlySet<string>;
}

/**
 * Who an ORM acts as: a user's id, no one, or CALLER, the caller of the
 * operation being run, for an ORM opened with no user of its own (D87).
 */
const CALLER = Symbol('caller');
/** A repository's check of a write of one of its rows, which its reads alone carry too (readsOf): no name of an ORM's API. */
const REQUIRE_WRITE = Symbol('requireWrite');
type Acting = string | undefined | typeof CALLER;

/**
 * Whom an ORM's reads keep to (D156): the caller of the operation being
 * run (CALLER), which outside one is no one to keep to; every row (ALL),
 * the system actor's and a job's; or a principal, as as and withUser name
 * one.
 */
const ALL = 'all';
type Viewer = typeof CALLER | typeof ALL | AccessCaller;

/**
 * The viewer of a user's id, the anonymous one for none. An id says nothing
 * of whether the user is a guest (#1360): the caller of the operation being
 * run keeps what its request established, and any other is unmarked, held as
 * a guest where there may be one. as(principal) names one that is known.
 */
function viewerOf(orm: OrmDefinition, id: string | null | undefined): Viewer {
  if (id === null || id === undefined || id === '') return accessCallerOf(null);
  const now = currentAccess();
  if (now?.subject !== undefined && uuidValue(now.subject) === uuidValue(id)) {
    return { ...accessCallerOf({ subject: id, ...(now.kind === 'link' ? { kind: now.kind } : {}), ...(now.guest ? { guest: true } : {}) }), ...(now.unmarked ? { unmarked: true } : {}) };
  }
  return { ...accessCallerOf({ subject: id }), unmarked: true, ...(marksGuests(orm.people) ? { guest: true } : {}) };
}

/**
 * The user acting resolves to now. A caller whose subject is no UUID, a
 * custom authenticator's, is no user an audit field can hold, so it binds
 * no one, and neither does a share link alone (#1360); as(principal) still
 * refuses the first.
 */
function actingUser(acting: Acting): string | undefined {
  if (acting !== CALLER) return acting;
  const caller = currentAccess();
  const subject = caller?.kind === 'link' ? undefined : caller?.subject;
  return subject !== undefined && uuidValue(subject) !== undefined ? subject : undefined;
}

/** The repository of one table over a runner, acting as whom acting resolves to. */
function recordConformanceRead(def: TableDefinition, rows: readonly Values[], tenant?: TenantContext): void {
  if (!currentConformance()) return;
  if (def.audience === undefined && !def.tenantScoped) return;
  const tenantLabel = tenant?.tenantId;
  const rowLabels = rows.map(row => ({
    row_id: String(row[def.key] ?? ''),
    ...(tenantLabel ? { tenant_label: tenantLabel } : {}),
    effective_audience_ok: true,
  }));
  recordConformanceAction({
    type: 'AudienceRead',
    table: def.name,
    row_labels: rowLabels,
    count: rowLabels.length,
  });
}

function recordConformanceWrite(def: TableDefinition, rowId: string, kind: 'created' | 'updated' | 'deleted', tenant?: TenantContext): void {
  if (!currentConformance()) return;
  if (!def.tenantScoped && def.audience === undefined && !def.fences?.length && !def.stateMachines?.length) {
    return;
  }
  const tenantLabel = tenant?.tenantId;
  recordConformanceAction({
    type: 'WriteRow',
    table: def.name,
    row_id: rowId,
    ...(tenantLabel ? { tenant_label: tenantLabel } : {}),
    created_or_updated: kind,
  });
}

function recordConformanceFencesAndStates(
  def: TableDefinition,
  rowId: string,
  prevRow: Values | undefined,
  nextRow: Values | undefined,
  fences: readonly ExpectedFence[],
  update: Values,
  accepted: boolean,
): void {
  if (!currentConformance()) return;
  if (def.stateMachines && def.stateMachines.length > 0) {
    for (const field of def.stateMachines) {
      if (!Object.prototype.hasOwnProperty.call(update, field)) continue;
      const fromVal = prevRow?.[field];
      const toVal = nextRow ? nextRow[field] : update[field];
      recordConformanceAction({
        type: 'StateMachineTransition',
        table: def.name,
        row_id: rowId,
        field,
        from_state: fromVal === null || fromVal === undefined ? '' : String(fromVal),
        to_state: toVal === null || toVal === undefined ? '' : String(toVal),
        accepted,
      });
    }
  }
  const recordedFences = new Set<string>();
  for (const { fence, column, expected } of fences) {
    const field = fence.field ?? column.name;
    recordedFences.add(field);
    const nextRaw = nextRow?.[field];
    const nextVal = accepted && nextRaw !== undefined && nextRaw !== null ? Number(nextRaw) : expected;
    recordConformanceAction({
      type: 'FenceAdvance',
      table: def.name,
      row_id: rowId,
      field,
      prev_value: expected,
      next_value: nextVal,
      accepted,
    });
  }
  if (accepted && def.fences && prevRow && nextRow) {
    for (const fence of def.fences) {
      const field = fence.field ?? columnKey(fence.column);
      if (recordedFences.has(field)) continue;
      const prevVal = Number(prevRow[field] ?? 0);
      const nextVal = Number(nextRow[field] ?? prevVal);
      if (nextVal !== prevVal) {
        recordConformanceAction({
          type: 'FenceAdvance',
          table: def.name,
          row_id: rowId,
          field,
          prev_value: prevVal,
          next_value: nextVal,
          accepted: true,
        });
      }
    }
  }
}

class TableRepository implements PlainRepository<Values> {
  private readonly encrypted: readonly TableColumn[];
  /** The table's layout in the behaviors' layout document, when it composes behaviors (D103). */
  private readonly behaviors: RulesTable | undefined;
  /** The repositories of the ORM's tables, by member, which an include reads through (D90). */
  peers: Readonly<Record<string, TableRepository>> = {};

  constructor(
    private readonly orm: OrmDefinition,
    readonly def: TableDefinition,
    private readonly runner: Runner,
    private readonly acting: Acting,
    private readonly keys: FieldKeyringLike | undefined,
    private readonly rules: RulesCore | undefined = undefined,
    private readonly behaviorCaller: CoreCaller | undefined = undefined,
    private readonly viewer: Viewer = CALLER,
    private readonly boundTenant: TenantContext | undefined = undefined,
    private readonly systemBypass = false
  ) {
    this.encrypted = def.columns.filter(c => c.encrypted);
    this.behaviors = orm.rules?.types[def.name];
  }

  /** Unquoted SQL name of the tenant column on a @tenantScoped table. */
  private tenantColumnRaw(): string {
    return columnKey(this.def.tenantColumn ?? this.def.statements.tenantColumn ?? 'tenant_id');
  }

  /** Quoted SQL name of the tenant column on a @tenantScoped table. */
  private tenantColumnQuoted(): string {
    return quoteSqlIdentifier(this.tenantColumnRaw());
  }

  /** Qualified SQL name of the tenant column on a @tenantScoped table. */
  private tenantColumnQualified(): string {
    return `${this.def.table}.${this.tenantColumnQuoted()}`;
  }

  /**
   * Resolves the active tenant for a read, update, or delete on this table.
   * Returns undefined for non-tenant-scoped tables or when system bypass is
   * active without an active tenant. Throws NoTenantError otherwise.
   */
  private resolveTenantForReadOrModify(): TenantContext | undefined {
    if (!this.def.tenantScoped) return undefined;
    const { tenant, bypass } = effectiveTenantOf(this.boundTenant, this.systemBypass);
    if (tenant) return tenant;
    if (bypass) return undefined;
    throw new NoTenantError(`orm: ${this.def.name} is tenant-scoped and requires an active TenantContext or system bypass`);
  }

  /**
   * Resolves the active tenant for an insert or upsert on this table.
   * Inserts into @tenantScoped tables always require an active TenantContext,
   * even under asSystem() or withSystemBypass().
   */
  private requireTenantForInsert(): TenantContext | undefined {
    if (!this.def.tenantScoped) return undefined;
    const { tenant } = effectiveTenantOf(this.boundTenant, this.systemBypass);
    if (tenant) return tenant;
    throw new NoTenantError(`orm: inserting into tenant-scoped table ${this.def.name} requires an active TenantContext`);
  }

  private tenantConditionSql(paramIndex: number): string {
    if (this.def.statements.tenantCondition) {
      return fill(this.def.statements.tenantCondition, paramIndex);
    }
    return fill(this.clauses.eq, this.tenantColumnQualified(), paramIndex);
  }

  private tenantAndSql(paramIndex: number): string {
    if (this.def.statements.tenantAnd) {
      return fill(this.def.statements.tenantAnd, paramIndex);
    }
    return ` AND ${this.tenantColumnQuoted()} = ${fill(this.clauses.placeholder, paramIndex)}`;
  }

  private tenantQualifiedAndSql(paramIndex: number): string {
    return ` AND ${this.tenantColumnQualified()} = ${fill(this.clauses.placeholder, paramIndex)}`;
  }

  /**
   * Ensures standalone Postgres operations on a @tenantScoped table run inside
   * a transaction so SET LOCAL app.tenant_id / app.tenant_bypass always executes
   * and resets cleanly when the connection returns to the pool.
   */
  private withTenantTransaction<T>(fn: (repo: TableRepository) => Promise<T>): Promise<T> {
    if (!this.def.tenantScoped || this.runner.inTransaction || this.orm.dialect === 'sqlite' || !this.runner.pool) {
      return fn(this);
    }
    return this.atomically(fn);
  }

  /** Reports whether a UniqueKeyDefinition.rows SQL template already expects tenant_id in its IN tuples. */
  private keyRowsIncludesTenant(rowsSql: string): boolean {
    if (!this.def.tenantScoped) return false;
    const whereIdx = rowsSql.indexOf(' WHERE ');
    if (whereIdx < 0) return false;
    const inIdx = rowsSql.indexOf(' IN ', whereIdx);
    if (inIdx < 0) return false;
    const lhs = rowsSql.slice(whereIdx, inIdx);
    const raw = this.tenantColumnRaw();
    return lhs.includes(this.tenantColumnQuoted()) || new RegExp(`\\b${raw.replace(/[.*+?^${}()|[\]\\]/gu, '\\$&')}\\b`, 'u').test(lhs);
  }

  /** The acting user, resolved when a statement is written. */
  private get user(): string | undefined {
    return actingUser(this.acting);
  }

  /** Whom the reads keep to now (D156): every row outside an operation, else the caller. */
  private get sees(): typeof ALL | AccessCaller {
    if (this.viewer === CALLER) return currentAccess() ?? ALL;
    return this.viewer;
  }

  /** Whether the reads of the table keep to a caller now: an @audience table's, or any table's for a caller with grants (D156). */
  private get held(): boolean {
    const sees = this.sees;
    return sees !== ALL && (this.def.audience !== undefined || sees.grants !== undefined || sees.kind === 'link');
  }

  /** Whether the caller is a share link alone (#1360), which writes no row whatever the lists say. */
  private get linkAlone(): boolean {
    const sees = this.sees;
    return sees !== ALL && sees.kind === 'link';
  }

  /** Throws for a write a share link alone makes (#1360): everyone who holds the link is one caller, so nobody made it. */
  private refuseLink(what: string): void {
    if (this.linkAlone) throw new AccessRefusedError(`${this.def.name}: a share link ${what} no row; it takes a signed-in caller`);
  }

  /**
   * The conditions that keep a read, or with write a write, of the table
   * to what the caller sees (D156): an @audience table's audience
   * (audienceConditions), and for a party or an agent run, the rows one of
   * its grants reaches. None outside an operation, for the system actor,
   * and on a table no audience holds for a caller with no grants. A share
   * link alone sees no row of a table no link opens (#1360), one with no
   * audience among them, and writes none.
   */
  private accessConditions(args: unknown[], offset: number, write: AudienceNeed): string[] {
    const sees = this.sees;
    if (sees === ALL) return [];
    if (sees.kind === 'link' && (this.def.audience === undefined || neededLevel(this.def.audience, write)?.level === 'edit' || write === true)) return ['FALSE'];
    const out: string[] = [];
    let n = offset;
    if (this.def.audience) {
      const before = args.length;
      out.push(...audienceConditions(this.def.audience, sees, args, n, write));
      n += args.length - before;
    }
    if (sees.grants !== undefined) {
      const branches: string[] = [];
      // What the branches bind, which a path of every row drops with them.
      const bound = args.length;
      for (const grant of sees.grants) {
        if (grant.targetType === this.def.name) {
          args.push(this.encode(grant.targetId, this.keyColumn(), 'grant target'));
          branches.push(fill(this.clauses.eq, this.keyColumn().qualified, ++n));
        }
        for (const path of grant.reaches[this.def.name] ?? []) {
          // Every row of the table (`*` for read+write, or `read:*` for read-only discovery):
          // no grant branch is kept, while audienceConditions already pushed into `out` still hold.
          if (path === '*' || ((write === false || write === 'read') && path === 'read:*')) {
            args.length = bound;
            return out;
          }
          if (path === 'read:*' || path === 'create') continue;
          const filter = this.reachFilter(path, grant.targetType, grant.targetId);
          if (filter === undefined) continue;
          const before = args.length;
          const inner = this.filterConditions(filter, args, n, false);
          n += args.length - before;
          if (inner.length > 0) branches.push(fill(this.group, inner.join(this.clauses.and)));
        }
      }
      // No grant reaches a row of the table: none is there.
      out.push(branches.length === 0 ? 'FALSE' : fill(this.group, branches.join(this.clauses.or ?? ' OR ')));
    }
    return out;
  }

  /**
   * The filter of a role's path from the table to a grant's target (D156):
   * unit.contract is { unit: { contract: { <key>: { eq: targetId } } } },
   * each step a to-one or a one-to-many relation of the table it is on.
   * undefined for a path that names no relation, or that ends at another
   * table than the target's: it reaches no row.
   */
  private reachFilter(path: string, targetType: string, targetId: string): Values | undefined {
    const steps = path.split('.');
    let at: TableRepository = this;
    for (const step of steps) {
      const one = at.def.relations?.find(rel => rel.field === step);
      const many = one ? undefined : at.def.many?.find(rel => rel.name === step);
      const member = one?.target ?? many?.target;
      if (member === undefined) return undefined;
      const next = at.peers[member];
      if (next === undefined) return undefined;
      at = next;
    }
    if (at.def.name !== targetType) return undefined;
    let filter: Values = { [at.def.key]: { eq: targetId } };
    for (const step of [...steps].reverse()) filter = { [step]: filter };
    return filter;
  }

  /**
   * Throws NotFoundError unless the row whose key is id is one the caller
   * sees, or with write may write (D156). On a table with levels (#1324), a
   * row the caller sees and may not write so is an AccessRefusedError that
   * names the level it lacks.
   */
  private async requireReach(id: unknown, write: AudienceNeed, includeDeleted = false): Promise<void> {
    if (!this.held) return;
    if (!(await this.reachesRow(id, write, includeDeleted))) throw await this.unreached(id, write, includeDeleted);
  }

  /** requireReach for a write, which the references and the files of a row ask of the row (rowFeatureHost). */
  async [REQUIRE_WRITE](id: unknown): Promise<void> {
    await this.requireReach(id, true);
  }

  /** The error of a row the caller does not reach as write asks: the level it lacks when it sees the row, else not found. */
  private async unreached(id: unknown, write: AudienceNeed, includeDeleted = false): Promise<Error> {
    const level = this.held && this.def.audience ? neededLevel(this.def.audience, write)?.level : undefined;
    if (level !== undefined && level !== 'read' && (await this.reachesRow(id, false, includeDeleted))) {
      return new AccessRefusedError(`${this.def.name} ${String(id)}: the caller needs the level ${level} on the row`, level);
    }
    return new NotFoundError(`${this.def.name} ${String(id)} not found`);
  }

  /**
   * Holds a write of rows that name a row to inherit an audience from to
   * the callers who may write that row: a create, and an update that moves
   * a row. A parent the caller does not see is the ParentNotFoundError of
   * one that is not there; one it sees and may not write, on a table with
   * levels, the AccessRefusedError of the level. A caller's grants say
   * nothing here: what they reach, requireCreatedReach asks of the row.
   */
  private async requireParents(rows: readonly Values[]): Promise<void> {
    const parent = this.def.audience?.parent;
    const sees = this.sees;
    if (parent === undefined || sees === ALL) return;
    const keys = new Map<string, unknown>();
    for (const row of rows) {
      const key = row[parent.column];
      if (key !== undefined && key !== null && key !== '') keys.set(String(key), key);
    }
    if (keys.size === 0) return;
    const held = this.peerOfType(parent.type);
    const audience = held.def.audience;
    if (audience === undefined) return;
    const admits = async (key: unknown, write: AudienceNeed): Promise<boolean> => {
      const tenant = held.resolveTenantForReadOrModify();
      const column = held.keyColumn();
      const args: unknown[] = [held.encode(key, column, parent.column)];
      const conditions = [fill(held.clauses.eq, column.qualified, 1), ...audienceConditions(audience, sees, args, 1, write)];
      if (tenant) {
        args.push(tenant.tenantId);
        conditions.push(held.tenantConditionSql(args.length));
      }
      const s = held.def.statements;
      const found = await run(this.runner, fill(s.findOne, s.columns, held.liveWhere(held.whereOf(conditions), false), ''), args);
      return found.rows.length > 0;
    };
    for (const key of keys.values()) {
      if (await admits(key, true)) continue;
      const level = neededLevel(audience, true)?.level;
      if (level !== undefined && (await admits(key, false))) {
        throw new AccessRefusedError(`${parent.type} ${String(key)}: the caller needs the level ${level} on the row`, level);
      }
      throw new ParentNotFoundError(parent.column, parent.type, key);
    }
  }

  /**
   * Holds an update of the row whose key is id, change its members by name,
   * to what its audience asks beside writing the row: a move under another
   * row to inherit from needs that row (requireParents), and on a table
   * with levels (#1324) a change of whom the row is shared with needs its
   * owner, or a caller who holds the @audience's sharePermission. A member
   * given the value it holds changes nothing, so a client that writes back
   * a row it read is held to neither. caller is whose permissions are
   * asked, the one a behavior's operation runs as. deleted is the change of
   * a deleted row, which a restore makes (#1360).
   */
  private async requireChange(id: unknown, change: Values, caller: CoreCaller = this.caller(), deleted = false): Promise<void> {
    const sees = this.sees;
    const audience = this.def.audience;
    if (audience === undefined || sees === ALL) return;
    const parent = audience.parent;
    if (parent !== undefined && change[parent.column] !== undefined && change[parent.column] !== null && !(await this.holdsValues(id, change, [parent.column], undefined, deleted))) {
      await this.requireParents([change]);
    }
    const sharing = audience.sharing;
    const shared = sharing?.fields.filter(name => change[name] !== undefined) ?? [];
    if (sharing === undefined || shared.length === 0 || this.sharesAny(sharing, caller)) return;
    if (await this.holdsValues(id, change, shared, sharing.owner, deleted)) return;
    throw new AccessRefusedError(`${this.def.name} ${String(id)}: ${this.shareRule(sharing)}`, 'share');
  }

  /**
   * Holds the caller to what changing whom the row whose key is id is shared
   * with asks of it, with no change to make: requireReach's write of the row,
   * then requireChange's owner or sharePermission. A share link's and an
   * invitation's operations ask it first (#1360), a list of them and an edit
   * link's create too, which write no list. With includeDeleted the row may
   * be in the trash, whose links and invitations are listed and revoked.
   */
  async [REPOSITORY_SHARING](id: unknown, includeDeleted = false): Promise<void> {
    this.refuseLink('shares');
    await this.requireTenantReach(id, false, includeDeleted);
    await this.requireTenantReach(id, true, includeDeleted);
    const sharing = this.def.audience?.sharing;
    if (this.sees === ALL || sharing === undefined || this.sharesAny(sharing, this.caller())) return;
    if (await this.holdsValues(id, {}, [], sharing.owner, includeDeleted)) return;
    throw new AccessRefusedError(`${this.def.name} ${String(id)}: ${this.shareRule(sharing)}`, 'share');
  }

  /**
   * What the caller may do with the row whose key is id (#1400): the last of
   * the table's levels a read or a write at that level admits it to, and
   * whether REPOSITORY_SHARING does. A share link alone writes no row,
   * whatever level its list gives it.
   */
  async [REPOSITORY_ACCESS](id: unknown): Promise<RowAccess> {
    const levels = this.def.audience?.levels ?? [];
    if (levels.length === 0) throw new Error(`access: ${this.def.name}'s @audience lists no levels; rebuild the database's types`);
    const last = levels[levels.length - 1]!.level;
    for (const { level } of [...levels].reverse()) {
      if ((this.linkAlone && level === 'edit') || !(await this.reachesRow(id, level))) continue;
      if (level !== last || this.linkAlone) return { level, shares: false };
      try {
        await this[REPOSITORY_SHARING](id);
      } catch (error) {
        if (error instanceof AccessRefusedError) return { level, shares: false };
        throw error;
      }
      return { level, shares: true };
    }
    throw new NotFoundError(`${this.def.name} ${String(id)} not found`);
  }

  /** Locks the row whose key is id, on Postgres (holdRow). */
  async [REPOSITORY_HOLD](id: unknown): Promise<void> {
    if (this.orm.dialect === 'sqlite') return;
    const key = this.keyColumn();
    const args: unknown[] = [this.encode(id, key, 'key')];
    let text = `SELECT 1 FROM ${this.def.table} WHERE ${key.column} = ${fill(this.clauses.placeholder, 1)}`;
    const tenant = this.resolveTenantForReadOrModify();
    if (tenant) {
      args.push(tenant.tenantId);
      text += this.tenantAndSql(args.length);
    }
    await run(this.runner, `${text} FOR UPDATE`, args);
  }

  /** Holds the caller to seeing the row whose key is id, and to being one who may edit it (#1348). */
  async [REPOSITORY_EDITING](id: unknown): Promise<void> {
    this.refuseLink('asks whom the documents mention of');
    await this.requireTenantReach(id, false);
    await this.requireTenantReach(id, true);
  }

  /** Whether caller holds the permission that lets it change whom any row is shared with. */
  private sharesAny(sharing: AudienceSharingDefinition, caller: CoreCaller): boolean {
    return sharing.permission !== undefined && callerHolds(caller, sharing.permission);
  }

  private shareRule(sharing: AudienceSharingDefinition): string {
    return `its owner${sharing.permission === undefined ? '' : `, or a caller with permission ${sharing.permission},`} changes whom it is shared with`;
  }

  /**
   * Whether the row whose key is id holds the value change gives each of
   * the members named, of which none are held, or, with owner, is one whose owner's column names
   * the caller. includeDeleted asks it of a deleted row too.
   */
  private async holdsValues(id: unknown, change: Values, members: readonly string[], owner?: string, includeDeleted = false): Promise<boolean> {
    const sees = this.sees;
    const tenant = this.resolveTenantForReadOrModify();
    const key = this.keyColumn();
    const args: unknown[] = [this.encode(id, key, 'key')];
    const same: string[] = [];
    for (const member of members) {
      const column = this.def.columns.find(each => each.name === member);
      if (column === undefined) throw new Error(`orm: ${this.def.name}: its audience names ${member}, which it has no column of`);
      const value = change[member];
      // A list's delta ({ add, remove }) may change it whatever it holds.
      if (isListUpdateValue(column, value)) {
        same.push('FALSE');
        continue;
      }
      if (value === null || value === undefined) {
        same.push(`${column.qualified} IS NULL`);
        continue;
      }
      args.push(this.encode(value, column, 'update'));
      same.push(this.orm.dialect === 'sqlite' ? `${column.qualified} IS ${fill(this.clauses.placeholder, args.length)}` : `${column.qualified} IS NOT DISTINCT FROM ${fill(this.clauses.placeholder, args.length)}`);
    }
    let held = same.length === 0 ? 'FALSE' : same.join(this.clauses.and);
    const ids = owner !== undefined && sees !== ALL ? audienceIds(sees) : [];
    if (ids.length > 0) {
      const mine = ids.map(each => {
        args.push(each);
        return fill(this.clauses.placeholder, args.length);
      });
      held = `(${owner} IN (${mine.join(', ')}) OR ${fill(this.group, held)})`;
    }
    const conditions = [fill(this.clauses.eq, key.qualified, 1), held];
    if (tenant) {
      args.push(tenant.tenantId);
      conditions.push(this.tenantConditionSql(args.length));
    }
    const s = this.def.statements;
    const { rows } = await run(this.runner, fill(s.findOne, s.columns, this.liveWhere(this.whereOf(conditions), includeDeleted), ''), args);
    return rows.length > 0;
  }

  /**
   * requireReach before a write whose statements name the row by its key
   * alone: a command the behaviors' core runs on it (D103), and a merge
   * (D147). A statement of the repository's own names the tenant too, and
   * these do not, so on a @tenantScoped table the row is held to the
   * active tenant here, whoever the caller is (#923): another tenant's row
   * is not there, as for a read of it, and with no tenant and no system
   * bypass it is NoTenantError, as a read is.
   */
  private async requireTenantReach(id: unknown, write: AudienceNeed, includeDeleted = false): Promise<void> {
    if (!this.held && !this.def.tenantScoped) return;
    if (!(await this.reachesRow(id, write, includeDeleted))) throw await this.unreached(id, write, includeDeleted);
  }

  /**
   * Whether the row whose key is id is a live row the caller sees, or with
   * write may write (D156), and on a @tenantScoped table one of its
   * tenant's: the read requireReach holds a row to, asked of any table.
   * The behaviors' host asks it of a version graph's root for a member a
   * ref block names (#1037).
   */
  private async reachesRow(id: unknown, write: AudienceNeed, includeDeleted = false): Promise<boolean> {
    const tenant = this.resolveTenantForReadOrModify();
    const key = this.keyColumn();
    const args: unknown[] = [this.encode(id, key, 'key')];
    const conditions = [fill(this.clauses.eq, key.qualified, 1), ...this.accessConditions(args, 1, write)];
    if (tenant) {
      args.push(tenant.tenantId);
      conditions.push(this.tenantConditionSql(args.length));
    }
    const s = this.def.statements;
    const { rows } = await run(this.runner, fill(s.findOne, s.columns, this.liveWhere(this.whereOf(conditions), includeDeleted), ''), args);
    return rows.length > 0;
  }

  /** Throws AccessRefusedError when a party or an agent run created a row its grants do not reach (D156). */
  private async requireCreatedReach(row: Values): Promise<void> {
    const sees = this.sees;
    if (sees === ALL || sees.grants === undefined) return;
    try {
      await this.requireReach(row[this.def.key], true);
      return;
    } catch (error) {
      if (!(error instanceof NotFoundError || error instanceof AccessRefusedError)) throw error;
    }
    const createGrant = sees.grants.find(grant => (grant.reaches[this.def.name] ?? []).includes('create'));
    if (!createGrant) {
      throw new AccessRefusedError(`${this.def.name}: the row is not one the caller's grants reach`);
    }
    // Still enforce @audience and agentAccess !== 'none' on rows created via Type:create.
    if (this.def.audience) {
      const key = this.keyColumn();
      const args: unknown[] = [this.encode(row[this.def.key], key, 'key')];
      const conditions = [fill(this.clauses.eq, key.qualified, 1), ...audienceConditions(this.def.audience, sees, args, 1, true)];
      const s = this.def.statements;
      const { rows } = await run(this.runner, fill(s.findOne, s.columns, this.liveWhere(this.whereOf(conditions), false), ''), args);
      if (rows.length === 0) {
        throw new AccessRefusedError(`${this.def.name}: the row is not one the caller's audience admits`);
      }
    }
    if (sees.kind === 'agent' && sees.subject) {
      await this.grantCreatedTarget(sees, createGrant, String(row[this.def.key]));
    }
  }

  /**
   * Dynamically grants an agent run access to a row it just created via `Type:create`,
   * inside the same transaction so subsequent child creates, attachments, and links succeed
   * while remaining scoped to the run's lifetime and revocable on run finish/suspend.
   */
  private async grantCreatedTarget(sees: AccessCaller, sourceGrant: GrantReach, targetId: string): Promise<void> {
    const grantsPeer = Object.values(this.peers).find(peer => peer.def.access === 'grants');
    let grantedId = `created:${this.def.name}:${targetId}`;
    if (grantsPeer && sees.subject) {
      const sysGrants = new TableRepository(this.orm, grantsPeer.def, this.runner, undefined, this.keys, this.rules, this.behaviorCaller, ALL, this.boundTenant, true);
      const existing = await sysGrants.findOne({ [grantsPeer.def.key]: { eq: sourceGrant.id } });
      if (existing) {
        const created = await sysGrants.createOne({
          holder: sees.subject,
          holderKind: 'agent',
          role: String(existing.role),
          targetType: this.def.name,
          targetId,
          startsAt: new Date(),
          endsAt: existing.endsAt ?? null,
          endsWhenField: existing.endsWhenField ?? null,
          endsWhenState: existing.endsWhenState ?? null,
          tokenHash: sha256Hex(`created:${crypto.randomUUID()}:${this.def.name}:${targetId}`),
          createdAt: new Date(),
        });
        grantedId = String(created[grantsPeer.def.key] ?? grantedId);
      }
    }
    // Also update the caller's in-memory grants list so subsequent writes within the same transaction reach it immediately.
    if (Array.isArray(sees.grants) && !sees.grants.some(g => g.targetType === this.def.name && g.targetId === targetId)) {
      (sees.grants as GrantReach[]).push({
        id: grantedId,
        targetType: this.def.name,
        targetId,
        reaches: sourceGrant.reaches,
      });
    }
  }

  /** Throws for an upsert of a table whose reads keep to a caller (D156): its update would reach a row the caller may not see. */
  private refuseHeldUpsert(method: string): void {
    if (this.held) throw new Error(`orm: ${method} of ${this.def.name}: the table's rows keep to the operation's caller (D156), and an upsert's update could reach a row the caller does not see; create and update the row by its key`);
  }

  private peer(member: string): TableRepository {
    const peer = this.peers[member];
    if (!peer) throw new Error(`orm: ${this.def.name}'s relation reads ${member}, which the ORM has no repository of`);
    return peer;
  }

  /** The repository of the table of type name, on the same runner and caller. */
  private peerOfType(name: string): TableRepository {
    const peer = Object.values(this.peers).find(repository => repository.def.name === name);
    if (!peer) throw new Error(`orm: ${this.def.name}'s merge writes rows of ${name}, which the ORM has no repository of`);
    return peer;
  }

  /** Whether options select or include anything: the reads that do list their columns as the Go ORM's field selection does. */
  private static selects(options: ReadSpec): boolean {
    return options.select !== undefined || options.include !== undefined;
  }

  /**
   * The columns a read selects (D90), as the Go ORM's field selection
   * lists them: the members select names, or every one, then the foreign
   * key of each to-one relation it includes, and need, in column order;
   * then the key, last, when a one-to-many relation it includes maps its
   * rows by it, an encrypted column is opened under it, or a page's next
   * key holds it (page).
   */
  private selection(options: ReadSpec, need: readonly string[], page: boolean): Selection {
    const include = options.include ?? {};
    const relations = this.def.relations ?? [];
    const many = this.def.many ?? [];
    for (const name of Object.keys(include)) {
      if (!relations.some(r => r.field === name) && !many.some(m => m.name === name)) {
        const names = [...relations.map(r => r.field), ...many.map(m => m.name)];
        throw new Error(`orm: ${this.def.name} includes ${names.length ? names.join(', ') : 'no relation'}, not ${JSON.stringify(name)}`);
      }
    }
    const wanted = new Set<string>();
    if (options.select) {
      for (const member of options.select) {
        if (!this.def.columns.some(c => c.name === member)) throw new Error(`orm: ${this.def.name} selects its members, not ${JSON.stringify(member)}`);
        wanted.add(member);
      }
    } else {
      for (const column of this.def.columns) wanted.add(column.name);
    }
    for (const rel of relations) if (include[rel.field]) wanted.add(rel.column);
    for (const member of need) wanted.add(member);
    const columns = this.def.columns.filter(c => wanted.has(c.name));
    const key = this.keyColumn();
    const keyed = page || many.some(m => include[m.name]) || columns.some(c => c.encrypted);
    if (keyed && !wanted.has(key.name)) columns.push(key);
    if (columns.length === 0) throw new Error(`orm: a read of ${this.def.name} selects no member`);
    return { columns, kept: options.select ? new Set(options.select) : undefined };
  }

  /** The text of a selection: each column as selectColumn qualifies it. */
  private selectText(selection: Selection): string {
    const format = this.def.statements.selectColumn;
    if (format === undefined) throw new Error(`orm: ${this.def.name}'s definition predates select and include; regenerate its types package`);
    return selection.columns.map(c => fill(format, columnKey(c.column))).join(', ');
  }

  /** rows with each column member the caller did not select taken out: what a read reads only to include or open with. */
  private strip(rows: Values[], selection: Selection): void {
    const kept = selection.kept;
    if (!kept) return;
    for (const row of rows) {
      for (const column of selection.columns) if (!kept.has(column.name)) delete row[column.name];
    }
  }

  /**
   * The rows filter finds, as findMany reads them with no count, at most
   * limit, with the relations spec includes and need's members besides
   * what it selects: an include's read of a relation's rows (D90). When
   * partitionBy and spec.limit are both set (one-to-many include with limit,
   * #664), rows are capped per parent with ROW_NUMBER() OVER (PARTITION BY fk
   * ORDER BY ...) <= spec.limit instead of a single outer LIMIT across all
   * parents. The caller strips them once it has mapped them.
   */
  private async related(
    filter: Values,
    spec: ReadSpec,
    need: readonly string[],
    limit: number,
    partitionBy?: string
  ): Promise<{ rows: Values[]; selection: Selection }> {
    const selection = this.selection(spec, need, false);
    const args: unknown[] = [];
    const order = this.orderBy(spec.orderBy);
    const where = this.liveWhere(this.whereOf(this.conditions(filter, args, 0)), spec.includeDeleted, order.joins !== '');
    const s = this.def.statements;
    let rows: Record<string, unknown>[];
    if (partitionBy !== undefined && spec.limit !== undefined) {
      if (!Number.isInteger(spec.limit) || spec.limit < 0) {
        throw new Error(`orm: include limit for ${this.def.name} must be a non-negative integer, not ${String(spec.limit)}`);
      }
      if (spec.limit === 0) {
        return { rows: [], selection };
      }
      const fkCol = this.column(partitionBy);
      // With no order given, each parent's rows are read by the key, or,
      // of a table that composes Ordered, in the order a person set, then
      // by the key (#1316).
      const ownOrder = (this.def.tableOrder ?? []).map(term => `${term.sql} ASC${term.nulls ? ' NULLS LAST' : ''}, `).join('');
      const windowOrder = order.clause !== '' ? order.clause : this.clauses.orderBy + ownOrder + fill(this.clauses.orderTerm, this.keyColumn().qualified, 'ASC');
      const innerSelect = `${this.selectText(selection)}, ROW_NUMBER() OVER (PARTITION BY ${fkCol.qualified}${windowOrder}) AS _rn`;
      const innerSql = fill(s.findMany, innerSelect, order.joins + where, '', '');
      const outerCols = selection.columns.map(c => `_w."${columnKey(c.column)}"`).join(', ');
      const sql = `SELECT ${outerCols} FROM (${innerSql}) AS _w WHERE _w._rn <= ${spec.limit} ORDER BY _w._rn ASC`;
      ({ rows } = await run(this.runner, sql, args));
    } else {
      ({ rows } = await run(this.runner, fill(s.findMany, this.selectText(selection), order.joins + where, order.clause, fill(this.clauses.limit, limit)), args));
    }
    const decoded = await Promise.all(rows.map(row => this.decode(row)));
    await this.hydrate(decoded, spec.include);
    return { rows: decoded, selection };
  }

  /**
   * Loads the relations include names into rows (D90), as the Go ORM
   * hydrates them: each to-one relation in column order, with one read of
   * the rows the rows' foreign keys name, then each one-to-many relation,
   * with one read of the rows whose foreign key holds one of the rows'
   * keys. A key no live row holds leaves the relation null; a row with no
   * related rows holds an empty list.
   */
  private async hydrate(rows: Values[], include: Readonly<Record<string, unknown>> | undefined): Promise<void> {
    if (!include) return;
    const specOf = (value: unknown): ReadSpec => (value === true ? {} : (value as ReadSpec));
    for (const rel of this.def.relations ?? []) {
      if (!include[rel.field]) continue;
      const ids = distinct(rows.map(row => row[rel.column]));
      const found = new Map<unknown, Values>();
      if (ids.length > 0) {
        const target = this.peer(rel.target);
        const key = target.def.key;
        const read = await target.related({ [key]: { in: ids } }, specOf(include[rel.field]), [key], ids.length);
        for (const row of read.rows) found.set(row[key], row);
        target.strip(read.rows, read.selection);
      }
      for (const row of rows) {
        const id = row[rel.column];
        row[rel.field] = id === null || id === undefined ? null : (found.get(id) ?? null);
      }
    }
    for (const many of this.def.many ?? []) {
      if (!include[many.name]) continue;
      const keys = distinct(rows.map(row => row[this.def.key]));
      const groups = new Map<unknown, Values[]>();
      if (keys.length > 0) {
        const child = this.peer(many.target);
        if (many.join) {
          const pairs = await this.joinPairs(many.join, keys, child);
          const targetIds = distinct(pairs.map(([, targetId]) => targetId));
          const byId = new Map<unknown, Values>();
          if (targetIds.length > 0) {
            const childKey = child.def.key;
            const read = await child.related({ [childKey]: { in: targetIds } }, specOf(include[many.name]), [childKey], targetIds.length);
            for (const row of read.rows) byId.set(row[childKey], row);
            child.strip(read.rows, read.selection);
          }
          for (const [ownerId, targetId] of pairs) {
            const row = byId.get(targetId);
            if (!row) continue;
            const group = groups.get(ownerId);
            if (group) group.push(row);
            else groups.set(ownerId, [row]);
          }
        } else {
          const column = many.column!;
          const read = await child.related({ [column]: { in: keys } }, specOf(include[many.name]), [column], this.orm.manyLimit ?? 1000000, column);
          for (const row of read.rows) {
            const group = groups.get(row[column]);
            if (group) group.push(row);
            else groups.set(row[column], [row]);
          }
          child.strip(read.rows, read.selection);
        }
      }
      for (const row of rows) row[many.name] = groups.get(row[this.def.key]) ?? [];
    }
  }

  /**
   * Reads (ownerId, targetId) pairs from a @manyToMany join table for owner
   * keys, applying tenant scoping when the join table is tenant-scoped (D107).
   */
  private async joinPairs(join: ManyJoinDefinition, keys: readonly unknown[], child: TableRepository): Promise<readonly [unknown, unknown][]> {
    const ownerKey = this.keyColumn();
    const targetKey = child.keyColumn();
    const args: unknown[] = [];
    let n = 0;
    const placeholders = keys.map(key => {
      args.push(this.encode(key, ownerKey, 'in'));
      return fill(this.clauses.placeholder, ++n);
    });
    let extra = '';
    if (join.tenantScoped) {
      const tenant = this.def.tenantScoped
        ? this.resolveTenantForReadOrModify()
        : child.def.tenantScoped
          ? child.resolveTenantForReadOrModify()
          : undefined;
      if (tenant) {
        args.push(tenant.tenantId);
        extra = ` AND ${join.table}."tenant_id" = ${fill(this.clauses.placeholder, ++n)}`;
      }
    }
    const { rows } = await run(this.runner, fill(join.pairs, placeholders.join(', '), extra), args);
    return rows.map(row => [decodeValue(row[join.ownerColumn], ownerKey), decodeValue(row[join.targetColumn], targetKey)]);
  }

  private get clauses(): Clauses {
    return this.orm.clauses;
  }

  private column(member: string): TableColumn {
    const column = this.def.columns.find(c => c.name === member);
    if (!column) throw new Error(`orm: ${this.def.name} has no column ${member}`);
    return column;
  }

  private keyColumn(): TableColumn {
    return this.column(this.def.key);
  }

  /**
   * The key of type's row a behavior signal is about as a change notice
   * holds it (#1078, #1169): a UUID key hyphenated, as the trigger's
   * `<column>::text` writes it and a stream's watch compares it, where the
   * core holds the row's key in its wire form, base62; any other key as
   * the core holds it. Null for a signal about no row.
   */
  private signalKey(type: string, key: string | null | undefined): string | null {
    if (key === undefined || key === null) return null;
    const repository = this.def.name === type ? this : Object.values(this.peers).find(peer => peer.def.name === type);
    if (repository === undefined || !repository.keyColumn().uuid || uuidValue(key) === undefined) return key;
    return uuidToDb(key);
  }

  private audit(name: NonNullable<TableColumn['audit']>): TableColumn | undefined {
    return this.def.columns.find(c => c.audit === name);
  }

  private async decode(row: Record<string, unknown>): Promise<Values> {
    return this.open(decodeRow<Values>(row, this.def.columns));
  }

  /** A row a raw query read, as the repository reads one: its columns decoded and its encrypted ones opened (D89). */
  read(row: Record<string, unknown>): Promise<Values> {
    return this.decode(row);
  }

  /**
   * Runs fn with the repository in a transaction: this one in the
   * transaction it runs in, else one bound to a transaction of its own on
   * the pool, which fn's return commits and its throw rolls back (D89).
   */
  private async atomically<T>(fn: (repo: TableRepository) => Promise<T>): Promise<T> {
    if (this.runner.inTransaction) return fn(this);
    const pool = this.runner.pool;
    if (!pool) throw new Error(`orm: ${this.def.name} has no pool to open a transaction on`);
    const tenantLocal = tenantLocalConfig(this.orm, effectiveTenantOf(this.boundTenant, this.systemBypass), this.def);
    return inTransaction(
      pool,
      'BEGIN',
      (client, wakes, signals) => {
        const txRunner: Runner = {
          queryable: client,
          inTransaction: true,
          orm: this.orm,
          types: this.runner.types,
          sqlite: this.runner.sqlite,
          permissionsLookup: this.runner.permissionsLookup,
          formulas: this.runner.formulas,
          wake: this.runner.wake,
          wakes,
          signalHook: this.runner.signalHook,
          signals,
        };
        const repo = new TableRepository(
          this.orm,
          this.def,
          txRunner,
          this.acting,
          this.keys,
          this.rules,
          this.behaviorCaller,
          this.viewer,
          this.boundTenant,
          this.systemBypass
        );
        const peerEntries = Object.entries(this.peers);
        if (peerEntries.length > 0) {
          const txPeers: Record<string, TableRepository> = {};
          for (const [member, peer] of peerEntries) {
            txPeers[member] =
              peer.def === this.def
                ? repo
                : new TableRepository(
                    peer.orm,
                    peer.def,
                    txRunner,
                    peer.acting,
                    peer.keys,
                    peer.rules,
                    peer.behaviorCaller,
                    peer.viewer,
                    peer.boundTenant,
                    peer.systemBypass
                  );
          }
          for (const txPeer of Object.values(txPeers)) txPeer.peers = txPeers;
          repo.peers = txPeers;
        }
        return fn(repo);
      },
      tenantLocal,
      this.runner.wake,
      this.runner.signalHook
    );
  }

  /**
   * Throws for a write whose later statement needs an earlier one's answer,
   * on D1, whose transaction's statements each commit as they run (D182):
   * what would otherwise commit half.
   */
  private refuseOnD1(what: string): void {
    const why = this.runner.sqlite?.noTransactions;
    if (why !== undefined) throw new Error(`orm: ${what} of ${this.def.name}, and ${why}`);
  }

  /** The cell of column in the row whose key is key, in its wire or database form. */
  private cell(column: TableColumn, key: unknown): FieldCell {
    const keyColumn = this.keyColumn();
    return { table: this.def.name, field: column.field, row: keyColumn.uuid ? uuidToDb(key) : String(key) };
  }

  private ring(column: TableColumn): FieldKeyringLike {
    if (!this.keys) throw new FieldEncryptionError('no-keys', { table: this.def.name, field: column.field });
    return this.keys;
  }

  /** row with each encrypted member opened into a SecretValue, under the row's key. */
  private async open(row: Values): Promise<Values> {
    for (const column of this.encrypted) {
      const value = row[column.name];
      if (value === null || value === undefined) continue;
      const ring = this.ring(column);
      const cell = this.cell(column, row[this.def.key]);
      if (column.encryptedTag) {
        if (!ring.openValue) throw new FieldEncryptionError('malformed', cell, 'keyring does not support typed envelopes');
        const payload = await ring.openValue(cell, column.encryptedTag, String(value));
        let parsed: unknown = JSON.parse(payload);
        if (column.encryptedTag === 'Temporal.DateTime' && typeof parsed === 'string') parsed = new Date(parsed);
        row[column.name] = new SecretValue(parsed);
      } else {
        row[column.name] = new SecretValue(await ring.open(cell, String(value)));
      }
    }
    return row;
  }

  /** Serializes a plaintext value for an encrypted column (raw string for v1, canonical JSON for v2). */
  #serializeEncrypted(column: TableColumn, value: unknown, what: string): string {
    const plaintext = revealed(value);
    if (!column.encryptedTag) {
      if (typeof plaintext !== 'string') throw new Error(`orm: ${what} ${this.def.name}: ${column.name} is Encrypted<string>, and takes a string or a SecretValue of one`);
      return plaintext;
    }
    return fieldCanonicalJson(plaintext);
  }

  /** Computes the blind index token under the current key for column's plaintext value. */
  #blindIndexToken(column: TableColumn, value: unknown, what: string): string | null {
    if (value === undefined || value === null) return null;
    const ring = this.ring(column);
    const payload = this.#serializeEncrypted(column, value, what);
    if (column.encryptedTag) {
      if (!ring.blindIndexValue) throw new FieldEncryptionError('malformed', { table: this.def.name, field: column.field }, 'keyring does not support typed blind indexes');
      return ring.blindIndexValue(this.def.name, column.field, column.encryptedTag, payload);
    }
    if (!ring.blindIndex) throw new FieldEncryptionError('malformed', { table: this.def.name, field: column.field }, 'keyring does not support blind indexes');
    return ring.blindIndex(this.def.name, column.field, payload);
  }

  /** Computes all blind index tokens (across every key in the keyring) for equality lookup on column. */
  #blindIndexTokensAll(column: TableColumn, value: unknown, what: string): string[] {
    const ring = this.ring(column);
    const payload = this.#serializeEncrypted(column, value, what);
    if (column.encryptedTag) {
      if (!ring.blindIndexValueAll) throw new FieldEncryptionError('malformed', { table: this.def.name, field: column.field }, 'keyring does not support typed blind indexes');
      return ring.blindIndexValueAll(this.def.name, column.field, column.encryptedTag, payload);
    }
    if (!ring.blindIndexAll) throw new FieldEncryptionError('malformed', { table: this.def.name, field: column.field }, 'keyring does not support blind indexes');
    return ring.blindIndexAll(this.def.name, column.field, payload);
  }

  /** Whether two encrypted values (possibly SecretValues or objects/arrays) are equal. */
  #encryptedEqual(column: TableColumn, a: unknown, b: unknown): boolean {
    if (a === null || a === undefined) return b === null || b === undefined;
    if (b === null || b === undefined) return false;
    const ra = revealed(a);
    const rb = revealed(b);
    if (!column.encryptedTag) return ra === rb;
    return fieldCanonicalJson(ra) === fieldCanonicalJson(rb);
  }

  /** The envelope of an encrypted member's value (or SecretValue of one), in the row whose key is key. */
  private async seal(column: TableColumn, value: unknown, key: unknown, what: string): Promise<string> {
    const payload = this.#serializeEncrypted(column, value, what);
    if (key === undefined || key === null || key === '') {
      throw new Error(`orm: ${what} ${this.def.name}: ${this.def.key} is required, since ${column.name}'s envelope is bound to it`);
    }
    const ring = this.ring(column);
    const cell = this.cell(column, key);
    if (column.encryptedTag) {
      if (!ring.sealValue) throw new FieldEncryptionError('malformed', cell, 'keyring does not support typed envelopes');
      return await ring.sealValue(cell, column.encryptedTag, payload);
    }
    return await ring.seal(cell, payload);
  }

  /** Synthetic member key used on sealed copies to carry companion blind index tokens. */
  static #bidxMember(column: TableColumn): string {
    return `__ss_bidx:${column.name}`;
  }

  /**
   * input with its key, which a table with an encrypted column generates
   * when input leaves a UUID key unset (D85), and each encrypted member
   * sealed under it (plus any @blindIndex digest); input itself for any other table.
   */
  private async sealed(input: Values, what: string): Promise<Values> {
    if (this.encrypted.length === 0) return input;
    const out = { ...input };
    const key = this.keyColumn();
    const unset = (v: unknown): boolean => v === undefined || v === null || v === '';
    if (key.uuid && unset(out[key.name])) out[key.name] = key.uuidVersion === 7 ? uuidV7() : crypto.randomUUID();
    for (const column of this.encrypted) {
      const value = out[column.name];
      if (value === undefined) continue;
      if (value === null) {
        if (column.blindIndexColumn) out[TableRepository.#bidxMember(column)] = null;
        continue;
      }
      if (column.blindIndexColumn) out[TableRepository.#bidxMember(column)] = this.#blindIndexToken(column, value, what);
      out[column.name] = await this.seal(column, value, out[key.name], what);
    }
    return out;
  }

  /** update with each encrypted member it sets sealed for the row whose key is id (plus any @blindIndex digest). */
  private async sealedUpdate(update: Values, id: unknown, what: string): Promise<Values> {
    if (this.encrypted.length === 0 || !update) return update;
    const out = { ...update };
    for (const column of this.encrypted) {
      if (!(column.name in out)) continue;
      const value = out[column.name];
      if (value === undefined) continue;
      if (value === null) {
        if (column.blindIndexColumn) out[TableRepository.#bidxMember(column)] = null;
        continue;
      }
      if (column.blindIndexColumn) out[TableRepository.#bidxMember(column)] = this.#blindIndexToken(column, value, what);
      out[column.name] = await this.seal(column, value, id, what);
    }
    return out;
  }

  /** The first encrypted member update sets to a value, or undefined. */
  private setsEncrypted(update: Values | null | undefined): TableColumn | undefined {
    return update ? this.encrypted.find(c => update[c.name] !== undefined && update[c.name] !== null) : undefined;
  }

  private encode(value: unknown, column: TableColumn, what: string): unknown {
    if (what === 'create' || what === 'update') {
      this.refuseMembersId(column, value);
      const reasons = column.refuse?.(value) ?? [];
      if (reasons.length > 0) throw new InvalidValueError(this.def.name, column.name, reasons);
    }
    try {
      // A duration on SQLite is the scalar core's canonical text, as the Go
      // and Rust repositories write it there, not Postgres's INTERVAL text
      // (D182).
      if (this.orm.dialect === 'sqlite' && column.interval) return sqliteDuration(value, column);
      return encodeParam(value, column);
    } catch (error) {
      throw new Error(`orm: ${this.def.name}.${column.name}: ${what}: ${error instanceof Error ? error.message : String(error)}`, { cause: error });
    }
  }

  /**
   * Throws for a write that names MEMBERS_PRINCIPAL in a list of the row's
   * audience or as its owner (#1360): it would share the row with every
   * member. The database's trigger refuses it too, behind this.
   */
  private refuseMembersId(column: TableColumn, value: unknown): void {
    const audience = this.def.audience;
    if (!audience?.members || !(audience.sharing?.fields.includes(column.name) || audience.sharing?.owner === column.qualified)) return;
    const ids = isListUpdateValue(column, value) ? ((value as { readonly add?: unknown }).add ?? []) : value;
    if (Array.isArray(ids) ? ids.some(isMembersPrincipal) : isMembersPrincipal(ids)) {
      throw new InvalidValueError(this.def.name, column.name, [`the id ${MEMBERS_PRINCIPAL} stands for the members, and no row names it`]);
    }
  }

  private requireUser(): string {
    if (this.user === undefined) throw new NoUserError();
    return this.user;
  }

  /**
   * The filter's conditions, each value appended to args, its placeholder
   * numbered after offset (Go's conditions), then the conditions that keep
   * the rows to what the operation's caller sees, or with write may write
   * (D156, accessConditions).
   */
  conditions(filter: Values | null | undefined, args: unknown[], offset: number, write = false): string[] {
    const tenant = this.resolveTenantForReadOrModify();
    const before = args.length;
    const out = this.filterConditions(filter, args, offset, true);
    const access = this.accessConditions(args, offset + (args.length - before), write);
    const combined = [...out, ...access];
    if (tenant) {
      args.push(tenant.tenantId);
      combined.push(this.tenantConditionSql(offset + (args.length - before)));
    }
    return combined;
  }

  /**
   * The filter's conditions alone. A filter through a relation holds the
   * target's rows to what the caller sees too, unless access is false, as
   * a grant's path is: its steps are the role's to name.
   */
  private filterConditions(filter: Values | null | undefined, args: unknown[], offset: number, access: boolean): string[] {
    if (!filter) return [];
    const c = this.clauses;
    const conditions: string[] = [];
    let n = offset;
    const ordered = [...this.def.columns.filter(col => !col.relation), ...this.def.columns.filter(col => col.relation)];
    for (const column of ordered) {
      const ops = filterOps(column);
      const member = filter[column.name] as Values | null | undefined;
      // A row rule's list of ids (#735): the rows whose list holds the
      // caller's id, a condition the rule alone writes (HOLDS).
      const holds = member === undefined || member === null ? undefined : (member as Record<symbol, unknown>)[HOLDS];
      if (holds !== undefined && holds !== null && column.list && column.uuid) {
        const placeholder = fill(c.placeholder, ++n);
        args.push(uuidToDb(holds));
        conditions.push(this.orm.dialect === 'sqlite' ? `EXISTS (SELECT 1 FROM json_each(${column.qualified}) WHERE json_each.value = ${placeholder})` : `${placeholder}::uuid = ANY(${column.qualified})`);
      }
      if (column.encrypted && member !== undefined && member !== null) {
        if (!ops || ops.length === 0) {
          throw new Error(`orm: ${this.def.name}.${column.name} is Encrypted<T> without @blindIndex and cannot be filtered`);
        }
        for (const key of Object.keys(member)) {
          if (member[key] !== undefined && !ops.includes(key)) {
            throw new Error(`orm: ${this.def.name}.${column.name} is an encrypted @blindIndex field and does not support filter operator ${key}`);
          }
        }
      }
      if (member === undefined || member === null) continue;
      if (!ops || ops.length === 0) {
        // A filter never drops what its caller asks for (#1049): a member
        // left out would keep the rows the caller meant to leave out. A
        // member that names no value asks for nothing, as an empty one of
        // a column with operators does, and a row rule's condition is the
        // rule's own (HOLDS, above).
        const asks = typeof member !== 'object' || Object.values(member).some(value => value !== undefined && value !== null);
        if (!asks) continue;
        throw new Error(`orm: ${this.def.name}.${column.name} takes no filter: a filter of ${this.def.name} has no operators for it, and would drop the condition`);
      }
      const q = column.qualified;
      // A JSON column compares JSON values, by the dialect's own conditions
      // where its column holds text (D116).
      const json = column.json || column.jsonText ? this.orm.jsonClauses : undefined;
      for (const op of ops) {
        const value = member[op];
        if (value === undefined || value === null) continue;
        switch (op) {
          case 'eq':
            if (column.blindIndexQualified) {
              const tokens = this.#blindIndexTokensAll(column, value, op);
              const placeholders = tokens.map(tok => {
                args.push(tok);
                return fill(c.placeholder, ++n);
              });
              conditions.push(fill(c.in, column.blindIndexQualified, placeholders.join(', ')));
              break;
            }
            if (column.list) {
              conditions.push(fill(listClause(c, 'listEq', this.def.name, column.name), q, ++n));
            } else {
              conditions.push(fill(json ? json.eq : c.eq, q, ++n));
            }
            args.push(this.encode(value, column, op));
            break;
          case 'contains':
            conditions.push(fill(listClause(c, 'listContains', this.def.name, column.name), q, ++n));
            args.push(this.encode(value, column, op));
            break;
          case 'overlaps':
            conditions.push(fill(listClause(c, 'listOverlaps', this.def.name, column.name), q, ++n));
            args.push(this.encode(value, column, op));
            break;
          case 'gt':
          case 'gte':
          case 'lt':
          case 'lte':
            conditions.push(fill(c[op as 'gt' | 'gte' | 'lt' | 'lte'], q, ++n));
            args.push(this.encode(value, column, op));
            break;
          case 'ne':
            conditions.push(fill(json ? json.ne : negationClause(c, 'ne', this.def.name, column.name), q, ++n));
            args.push(this.encode(value, column, op));
            break;
          case 'ilike':
            conditions.push(fill(c.ilike, q, ++n));
            args.push(`%${String(value)}%`);
            break;
          case 'in':
          case 'notIn': {
            const values = value as readonly unknown[];
            if (values.length === 0) break;
            if (op === 'in' && column.blindIndexQualified) {
              const tokens: string[] = [];
              for (const v of values) tokens.push(...this.#blindIndexTokensAll(column, v, op));
              const placeholders = tokens.map(tok => {
                args.push(tok);
                return fill(c.placeholder, ++n);
              });
              conditions.push(fill(c.in, column.blindIndexQualified, placeholders.join(', ')));
              break;
            }
            const clause = json ? (op === 'in' ? json.in : json.noneOf) : op === 'in' ? c.in : negationClause(c, 'noneOf', this.def.name, column.name);
            const placeholders = values.map(v => {
              args.push(this.encode(v, column, op));
              return fill(json ? json.value : c.placeholder, ++n);
            });
            conditions.push(fill(clause, q, placeholders.join(', ')));
            break;
          }
          case 'between': {
            const [min, max] = value as readonly [unknown, unknown];
            conditions.push(fill(c.gte, q, ++n));
            args.push(this.encode(min, column, op));
            conditions.push(fill(c.lte, q, ++n));
            args.push(this.encode(max, column, op));
            break;
          }
          case 'isNull':
            conditions.push(fill(value ? c.isNull : c.isNotNull, q));
            break;
        }
      }
    }
    // A filter through a to-one relation (D90): the foreign key in the
    // keys of the target's live rows its filter finds.
    for (const rel of this.def.relations ?? []) {
      const through = filter[rel.field] as Values | null | undefined;
      if (through === undefined || through === null) continue;
      const target = this.peer(rel.target);
      const before = args.length;
      const inner = access ? target.conditions(through, args, n) : target.filterConditions(through, args, n, false);
      n += args.length - before;
      if (!access && target.def.tenantScoped) {
        const targetTenant = target.resolveTenantForReadOrModify();
        if (targetTenant) {
          args.push(targetTenant.tenantId);
          inner.push(target.tenantConditionSql(++n));
        }
      }
      if (target.def.softDelete) inner.push(target.def.statements.liveCondition);
      conditions.push(fill(rel.probe, target.whereOf(inner)));
    }
    // A filter through a one-to-many relation (D156): the key in the keys
    // its rows' foreign key holds, of the rows the filter finds, so a path
    // to a row's members reaches through a list of them.
    for (const many of this.def.many ?? []) {
      const through = filter[many.name] as Values | null | undefined;
      if (through === undefined || through === null) continue;
      const source = this.peer(many.target);
      const before = args.length;
      const inner = access ? source.conditions(through, args, n) : source.filterConditions(through, args, n, false);
      n += args.length - before;
      if (!access && source.def.tenantScoped) {
        const sourceTenant = source.resolveTenantForReadOrModify();
        if (sourceTenant) {
          args.push(sourceTenant.tenantId);
          inner.push(source.tenantConditionSql(++n));
        }
      }
      if (source.def.softDelete) inner.push(source.def.statements.liveCondition);
      if (many.join) {
        conditions.push(fill(many.join.probe, source.whereOf(inner)));
      } else {
        const foreign = source.def.columns.find(column => column.name === many.column);
        if (!foreign) throw new Error(`orm: ${this.def.name}'s relation ${many.name} reads ${many.column}, which ${source.def.name} has no column of`);
        conditions.push(`${this.keyColumn().qualified} IN (SELECT ${foreign.qualified} FROM ${source.def.table}${source.whereOf(inner)})`);
      }
    }
    for (const ref of this.def.referencedBy ?? []) {
      const probe = filter[ref.filter] as { exists?: boolean; includeDeleted?: boolean } | null | undefined;
      if (!probe) continue;
      // Whether a row it may not see points here is not a link's to ask (#1360).
      if (access && this.linkAlone) throw new AccessRefusedError(`${this.def.name}: a share link does not filter by ${ref.filter}`);
      let text = ref.probe;
      if (ref.live && !probe.includeDeleted) text += ref.live;
      conditions.push(fill(probe.exists ? c.exists : c.notExists, text));
    }
    const search = filter.searchText;
    if (this.def.search && typeof search === 'string') {
      const words: string[] = [];
      for (const term of searchTerms(search)) {
        words.push(fill(c.search, this.def.search, ++n));
        args.push(likePattern(term));
      }
      // A view's words are one condition, on its source's rows (D99).
      if (!this.def.searchProbe) conditions.push(...words);
      else if (words.length > 0) conditions.push(fill(this.def.searchProbe, this.whereOf(words)));
    }
    // A row rule's seat of the table's Seats behavior (D104, D108): the rows
    // where the caller holds the named seat, a condition the rule alone writes (SEAT).
    const seatFilter = (filter as Record<symbol, unknown>)[SEAT] as SeatFilter | null | undefined;
    if (seatFilter !== undefined && seatFilter !== null) {
      const seats = this.def.seats;
      const seatDef = seats && Object.hasOwn(seats.seats, seatFilter.seat) ? seats.seats[seatFilter.seat] : undefined;
      if (!seats || !seatDef) {
        throw new Error(`orm: ${this.def.name} has no Seats seat ${JSON.stringify(seatFilter.seat)}`);
      }
      const subject = seatFilter.subject;
      if (subject === '') {
        conditions.push('FALSE');
      } else {
        const canonical = isHyphenatedUUID(subject) ? base62UUID(uuidValue(subject)!) : subject;
        const seatParam = fill(c.placeholder, ++n);
        args.push(seatFilter.seat);
        const subjectParam = fill(c.placeholder, ++n);
        args.push(canonical);
        const exists = `EXISTS (SELECT 1 FROM ${seats.table} WHERE ${seats.rowColumn} = ${this.keyColumn().qualified} AND ${seats.seatColumn} = ${seatParam} AND ${seats.subjectColumn} = ${subjectParam})`;
        const branches: string[] = [exists];
        if (seatDef.fromField !== undefined && seatDef.fromField !== '') {
          const fromCol = this.def.columns.find(col => col.name === seatDef.fromField);
          if (fromCol) {
            if (fromCol.uuid) {
              if (uuidValue(subject) !== undefined) {
                branches.push(fill(c.eq, fromCol.qualified, ++n));
                args.push(this.encode(subject, fromCol, 'eq'));
              }
            } else {
              branches.push(fill(c.eq, fromCol.qualified, ++n));
              args.push(this.encode(canonical, fromCol, 'eq'));
              if (canonical !== subject) {
                branches.push(fill(c.eq, fromCol.qualified, ++n));
                args.push(this.encode(subject, fromCol, 'eq'));
              }
            }
          }
        }
        conditions.push(branches.length === 1 ? branches[0]! : fill(this.group, branches.join(c.or ?? ' OR ')));
      }
    }
    // not keeps the rows its filter does not find (#811): each row its
    // conditions do not all hold on, one on which they compare a null among
    // them. A filter of no condition finds every row, so its not keeps none.
    const not = filter.not as Values | null | undefined;
    if (not !== undefined && not !== null) {
      const before = args.length;
      const inner = this.filterConditions(not, args, n, access);
      n += args.length - before;
      conditions.push(inner.length === 0 ? 'FALSE' : `NOT COALESCE(${fill(this.group, inner.join(c.and))}, FALSE)`);
    }
    // allOf's filters' conditions are the filter's own, ANDed (D99), each
    // one's placeholders numbered after the last.
    const allOf = filter.allOf as readonly (Values | null | undefined)[] | null | undefined;
    for (const each of allOf ?? []) {
      const before = args.length;
      conditions.push(...this.filterConditions(each, args, n, access));
      n += args.length - before;
    }
    // anyOf ORs filters of the table (D90), each one's conditions ANDed.
    // A filter of no condition keeps every row, and so does the whole,
    // whose parameters then go too; it is the last condition, so no
    // placeholder follows theirs.
    const anyOf = filter.anyOf as readonly (Values | null | undefined)[] | null | undefined;
    if (anyOf && anyOf.length > 0) {
      const start = args.length;
      const branches: string[] = [];
      let every = false;
      for (const branch of anyOf) {
        const before = args.length;
        const inner = this.filterConditions(branch, args, n, access);
        n += args.length - before;
        if (inner.length === 0) {
          every = true;
          continue;
        }
        branches.push(fill(this.group, inner.join(c.and)));
      }
      if (every) args.length = start;
      else conditions.push(fill(this.group, branches.join(c.or ?? ' OR ')));
    }
    return conditions;
  }

  private get group(): string {
    return this.clauses.group ?? '(%s)';
  }

  whereOf(conditions: readonly string[]): string {
    return conditions.length === 0 ? '' : this.clauses.where + conditions.join(this.clauses.and);
  }

  /** The condition of a list of deleted rows (deletedOnly, #1360); a table that keeps none throws. */
  private deletedCondition(): string {
    const condition = this.def.statements.deletedCondition;
    if (condition) return condition;
    if (this.audit('deletedAt')) throw new Error(`orm: ${this.def.name}: these types hold no statement for deletedOnly: build them again`);
    throw new Error(`orm: ${this.def.name} keeps no deleted rows of its own, so it lists none (deletedOnly)`);
  }

  /** The WHERE of a filter, then what the options say of deleted rows: the live rows alone, the deleted ones alone (#1360), or both. */
  private readWhere(where: string, options: ReadSpec, qualified: boolean): string {
    if (!options.deletedOnly) return this.liveWhere(where, options.includeDeleted, qualified);
    return (where === '' ? this.clauses.where : where + this.clauses.and) + this.deletedCondition();
  }

  /** The order of a list that names none: a list of deleted rows is the last deleted first (#1360). */
  private readOrder(options: ReadSpec): readonly OrderBy<string>[] | undefined {
    if (!options.deletedOnly || (options.orderBy && options.orderBy.length > 0)) return options.orderBy;
    this.deletedCondition();
    return [{ field: this.audit('deletedAt')!.name, desc: true }, { field: this.def.key, desc: true }];
  }

  /** The WHERE of a filter, then the soft-delete condition unless deleted rows are asked for, as Go's FindMany writes it. */
  private liveWhere(where: string, includeDeleted: boolean | undefined, qualified = false): string {
    if (!this.def.softDelete || includeDeleted) return where;
    if (qualified) {
      const cond = this.def.statements.liveCondition;
      return where === '' ? this.clauses.where + cond : where + this.clauses.and + cond;
    }
    return where === '' ? this.def.statements.liveWhere : where + this.def.statements.live;
  }

  private orderBy(orderBy: readonly OrderBy<string>[] | undefined): { joins: string; clause: string } {
    if (!orderBy || orderBy.length === 0) return { joins: '', clause: '' };
    const aliases = new Map<string, string>();
    const joins: string[] = [];
    const terms = orderBy.map(o => {
      const dir = o.desc ? 'DESC' : 'ASC';
      if (!o.field.includes('.')) {
        const column = this.column(o.field);
        if (column.relation) throw new Error(`orm: ${this.def.name} orders by its columns, not the relation ${o.field}`);
        if (column.encrypted) throw new Error(`orm: ${this.def.name} cannot order by encrypted column ${o.field}`);
        return fill(this.clauses.orderTerm, column.qualified, dir);
      }
      const parts = o.field.split('.');
      let cur: TableRepository = this;
      let parentAlias = cur.def.table;
      let path = '';
      for (let i = 0; i < parts.length - 1; i++) {
        const seg = parts[i]!;
        const rel = (cur.def.relations ?? []).find(r => r.field === seg);
        if (!rel) throw new Error(`orm: ${cur.def.name} has no to-one relation ${JSON.stringify(seg)} in orderBy ${JSON.stringify(o.field)}`);
        const fkCol = cur.column(rel.column);
        const target = cur.peer(rel.target);
        // The order reads the target's rows whoever may see them, so it
        // would tell a caller of outside something of one hidden from them.
        const sees = target.sees;
        if (sees !== ALL && (sees.kind === 'link' || (sees.guest && target.def.audience))) {
          throw new AccessRefusedError(`${this.def.name}: a ${sees.kind === 'link' ? 'share link' : 'guest'} does not order by ${o.field}, which reads rows of ${target.def.name}`);
        }
        path = path === '' ? seg : `${path}.${seg}`;
        let alias = aliases.get(path);
        if (!alias) {
          alias = `_ord_${joins.length}`;
          aliases.set(path, alias);
          const targetKey = target.keyColumn();
          const leftRef = i === 0 ? fkCol.qualified : `${parentAlias}."${columnKey(fkCol.column)}"`;
          let on = `${leftRef} = ${alias}."${columnKey(targetKey.column)}"`;
          if (target.def.softDelete) {
            const del = target.audit('deletedAt');
            if (del) on += ` AND ${alias}."${columnKey(del.column)}" IS NULL`;
          }
          joins.push(` LEFT JOIN ${target.def.table} AS ${alias} ON ${on}`);
        }
        cur = target;
        parentAlias = alias;
      }
      const leafName = parts[parts.length - 1]!;
      const leaf = cur.column(leafName);
      if (leaf.relation) throw new Error(`orm: ${cur.def.name} orders by its columns, not the relation ${o.field}`);
      if (leaf.encrypted) throw new Error(`orm: ${cur.def.name} cannot order by encrypted column ${o.field}`);
      return fill(this.clauses.orderTerm, `${parentAlias}."${columnKey(leaf.column)}"`, dir);
    });
    return { joins: joins.join(''), clause: this.clauses.orderBy + terms.join(', ') };
  }

  async getOne(id: unknown, options: ReadSpec = {}): Promise<Values> {
    const tenant = this.resolveTenantForReadOrModify();
    return this.withTenantTransaction(async repo => {
      // A row the caller does not see is not there (D156).
      if (repo.held) {
        const row = await repo.findOne({ [repo.def.key]: { eq: id } }, options as FindOptions<string> & ReadSpec);
        if (row === null) throw new NotFoundError(`${repo.def.name} ${String(id)} not found`);
        return row;
      }
      const s = repo.def.statements;
      let text = s.getOne;
      let selection: Selection | undefined;
      if (TableRepository.selects(options)) {
        if (s.getOneFields === undefined) throw new Error(`orm: ${repo.def.name}'s definition predates select and include; regenerate its types package`);
        selection = repo.selection(options, [], false);
        text = fill(s.getOneFields, repo.selectText(selection));
      }
      const args: unknown[] = [repo.encode(id, repo.keyColumn(), 'key')];
      let sql = options.includeDeleted ? text : text + s.live;
      if (tenant) {
        args.push(tenant.tenantId);
        sql += repo.tenantAndSql(args.length);
      }
      const { rows } = await run(repo.runner, sql, args);
      if (rows.length === 0) throw new NotFoundError(`${repo.def.name} ${String(id)} not found`);
      return (await repo.loaded(rows, options, selection))[0]!;
    });
  }

  /** rows decoded, with the relations options include, and only the members it selects. */
  private async loaded(rows: readonly Record<string, unknown>[], options: ReadSpec, selection: Selection | undefined): Promise<Values[]> {
    const decoded = await Promise.all(rows.map(row => this.decode(row)));
    await this.hydrate(decoded, options.include);
    if (selection) this.strip(decoded, selection);
    return decoded;
  }

  async getManyByIds(ids: readonly unknown[]): Promise<Map<unknown, Values>> {
    const tenant = this.resolveTenantForReadOrModify();
    const out = new Map<unknown, Values>();
    if (ids.length === 0) return out;
    return this.withTenantTransaction(async repo => {
      if (repo.held) {
        const { rows } = await repo.findMany({ [repo.def.key]: { in: ids } }, { count: false, limit: ids.length });
        for (const row of rows) out.set(row[repo.def.key], row);
        return out;
      }
      const key = repo.keyColumn();
      const seen = new Set<unknown>();
      const values: unknown[] = [];
      for (const id of ids) {
        const value = repo.encode(id, key, 'key');
        if (seen.has(value)) continue;
        seen.add(value);
        values.push(value);
      }
      const placeholders = values.map((_, i) => fill(repo.clauses.placeholder, i + 1)).join(', ');
      const s = repo.def.statements;
      let sql = fill(s.getMany, placeholders) + s.live;
      if (tenant) {
        values.push(tenant.tenantId);
        sql += repo.tenantAndSql(values.length);
      }
      const { rows } = await run(repo.runner, sql, values);
      for (const row of rows) {
        const decoded = await repo.decode(row);
        out.set(decoded[repo.def.key], decoded);
      }
      return out;
    });
  }

  async findOne(filter: Values | null | undefined, options: FindOptions<string> & ReadSpec = {}): Promise<Values | null> {
    const tenant = this.resolveTenantForReadOrModify();
    return this.withTenantTransaction(async repo => {
      // A read that selects or includes lists its columns, as the Go ORM's
      // field selection does; one that does neither selects every column.
      const selection = TableRepository.selects(options) ? repo.selection(options, [], false) : undefined;
      const args: unknown[] = [];
      const order = repo.orderBy(repo.readOrder(options));
      const where = repo.readWhere(repo.whereOf(repo.conditions(filter, args, 0)), options, order.joins !== '');
      const s = repo.def.statements;
      const columns = selection ? repo.selectText(selection) : order.joins !== '' ? s.qualifiedColumns : s.columns;
      const { rows } = await run(repo.runner, fill(s.findOne, columns, order.joins + where, order.clause), args);
      const result = rows.length === 0 ? null : (await repo.loaded(rows, options, selection))[0]!;
      recordConformanceRead(repo.def, result ? [result] : [], tenant);
      return result;
    });
  }

  async findMany(filter: Values | null | undefined, options: FindOptions<string> & ReadSpec = {}): Promise<{ rows: Values[]; total?: number }> {
    const tenant = this.resolveTenantForReadOrModify();
    return this.withTenantTransaction(async repo => {
      const selection = TableRepository.selects(options) ? repo.selection(options, [], false) : undefined;
      const args: unknown[] = [];
      const order = repo.orderBy(repo.readOrder(options));
      const where = repo.readWhere(repo.whereOf(repo.conditions(filter, args, 0)), options, order.joins !== '');
      const c = repo.clauses;
      const limit = options.limit !== undefined && options.limit > 0 ? options.limit : repo.orm.defaultLimit;
      let limitOffset = fill(c.limit, limit);
      if (options.offset !== undefined && options.offset > 0) limitOffset += fill(c.offset, options.offset);
      const s = repo.def.statements;
      // The count first, as the Go ORM runs it, unless the options skip it
      // (D89).
      let total: number | undefined;
      if (options.count !== false) {
        const counted = await run(repo.runner, fill(s.count, where), args);
        total = Number(firstValue(counted.rows[0]) ?? 0);
      }
      const columns = selection ? repo.selectText(selection) : s.qualifiedColumns;
      const { rows } = await run(repo.runner, fill(s.findMany, columns, order.joins + where, order.clause, limitOffset), args);
      const loaded = await repo.loaded(rows, options, selection);
      recordConformanceRead(repo.def, loaded, tenant);
      return { rows: loaded, total };
    });
  }

  async findPage(filter: Values | null | undefined, options: PageOptions<string, Values> & ReadSpec = {}): Promise<RowPage<Values, Values>> {
    const tenant = this.resolveTenantForReadOrModify();
    if (options.limit !== undefined && options.limit < 0) throw new Error(`orm: a page of ${this.def.name} rows holds 1 or more, not ${options.limit}`);
    const limit = options.limit ? options.limit : this.orm.defaultLimit;
    const key = this.keyColumn();
    let rawSorts: readonly { readonly field: string; readonly desc?: boolean }[];
    // unsorted is a page that names no sort, which reads in the table's
    // default order: the key's, or the order a person set (#1316).
    let unsorted = false;
    if (options.sort === undefined) {
      rawSorts = [{ field: this.def.key, desc: false }];
      unsorted = true;
    } else if (Array.isArray(options.sort)) {
      rawSorts = options.sort.length > 0 ? options.sort : [{ field: this.def.key, desc: false }];
      unsorted = options.sort.length === 0;
    } else {
      const single = options.sort as PageSortOf<string>;
      rawSorts = single.terms && single.terms.length > 0 ? single.terms : [single];
    }
    const s = this.def.statements;
    const resolved: {
      /** The term qualified by the table, as the order and the keyset write it. */
      readonly sql: string;
      readonly desc: boolean;
      readonly nulls: boolean;
      readonly pageKey: string;
    }[] = [];
    const seen = new Set<string>();
    let keyIndex = -1;
    // A page that names no sort reads the rows of a table that composes
    // Ordered in the order a person set (#1316), where any other table's
    // reads them by the key: the table's order, then the key, which the
    // keyset below appends.
    const tableOrder = this.def.tableOrder;
    // One of deleted rows reads the last deleted first (#1360). Every row it
    // reads holds a deletedAt, so the order needs no place for nulls.
    const byDeletedAt = unsorted && options.deletedOnly === true;
    if (byDeletedAt) {
      const deletedAt = this.audit('deletedAt');
      if (deletedAt) {
        resolved.push({ sql: deletedAt.qualified, desc: true, nulls: false, pageKey: fill(this.clauses.pageKey, deletedAt.column) });
        rawSorts = [];
      }
    } else if (unsorted && tableOrder && tableOrder.length > 0) {
      for (const term of tableOrder) {
        const nulls = Boolean(term.nulls);
        if (nulls && (!s.pageAfterNulls || !s.pageOrderNulls)) {
          throw new Error(`orm: ${this.def.name}'s order holds a column that may be null, and these types hold no statement that pages by one: build them again`);
        }
        resolved.push({ sql: term.sql, desc: false, nulls, pageKey: term.pageKey });
      }
      rawSorts = [];
    }
    for (let i = 0; i < rawSorts.length; i++) {
      const term = rawSorts[i]!;
      const column = this.def.columns.find(c => c.name === term.field && (c.key || c.sortable));
      if (!column) {
        const fields = [this.def.key, ...this.def.columns.filter(c => c.sortable && !c.key).map(c => c.name)];
        throw new Error(`orm: ${this.def.name} sorts by ${fields.join(', ')}, not ${JSON.stringify(term.field)}`);
      }
      if (seen.has(column.name)) {
        throw new Error(`orm: ${this.def.name} sort repeats field ${JSON.stringify(column.name)}`);
      }
      seen.add(column.name);
      if (column.key === true) keyIndex = i;
      // A column that may be null orders its nulls last in either direction
      // (D112), by statements the types carry since.
      const nulls = column.key !== true && !column.required;
      if (nulls && (!s.pageAfterNulls || !s.pageOrderNulls)) {
        throw new Error(`orm: ${this.def.name}.${column.name} may be null, and these types hold no statement that pages by one: build them again`);
      }
      resolved.push({
        sql: column.qualified,
        desc: Boolean(term.desc),
        nulls,
        pageKey: fill(this.clauses.pageKey, column.column),
      });
    }
    const primary = resolved[0]!;
    const hasKey = keyIndex >= 0;
    const firstIsKey = keyIndex === 0;
    const args: unknown[] = [];
    const conditions = this.conditions(filter, args, 0);
    if (options.deletedOnly) conditions.push(this.deletedCondition());
    else if (this.def.softDelete && !options.includeDeleted) conditions.push(s.liveCondition);
    const [comparison, direction] = primary.desc ? ['<', 'DESC'] : ['>', 'ASC'];
    let after: unknown;
    let useNullsUnion = false;
    let afterPlaceholder = '';
    let afterKeyClause = '';
    let pageKeyTenant = '';
    if (options.after) {
      const value = options.after[this.def.key];
      if (value === undefined || value === null || value === '' || (key.uuid && (typeof value !== 'string' || uuidValue(value) === undefined))) {
        throw new PageKeyError(`the ${this.def.name} key holds no ${this.def.key}`);
      }
      after = this.encode(value, key, 'page key');
      args.push(after);
      const placeholder = fill(this.clauses.placeholder, args.length);
      const afterKey = fill(s.pageAfterKey, comparison, placeholder);
      if (firstIsKey) {
        conditions.push(afterKey);
      } else if (resolved.length === 1) {
        if (primary.nulls && s.pageAfterNulls!.startsWith('WITH ')) {
          useNullsUnion = true;
          afterPlaceholder = placeholder;
          afterKeyClause = afterKey;
          if (tenant) {
            args.push(tenant.tenantId);
            pageKeyTenant = ` AND page_key.${this.tenantColumnQuoted()} = ${fill(this.clauses.placeholder, args.length)}`;
          }
        } else {
          // The key's row gives the sort field's value. After a null come the
          // nulls past the key; after a value, every null and the values past
          // it.
          let afterValue = fill(s.pageAfter, primary.sql, comparison, primary.pageKey, placeholder, placeholder);
          if (primary.nulls) afterValue = fill(s.pageAfterNulls!, primary.pageKey, placeholder, primary.sql, afterKey, primary.sql, afterValue);
          conditions.push(afterValue);
        }
      } else {
        const pkPageKey = fill(this.clauses.pageKey, key.column);
        const keysetTerms = hasKey
          ? resolved.slice(0, keyIndex + 1)
          : [...resolved, { sql: key.qualified, desc: resolved[resolved.length - 1]!.desc, nulls: false, pageKey: pkPageKey }];
        const branches: string[] = [];
        const prefixes: string[] = [];
        for (let i = 0; i < keysetTerms.length; i++) {
          const t = keysetTerms[i]!;
          const op = t.desc ? '<' : '>';
          const afterTerm = t.nulls
            ? `((${t.pageKey} IS NOT NULL AND ${t.sql} IS NULL) OR (${t.sql} IS NOT NULL AND ${t.pageKey} IS NOT NULL AND ${t.sql} ${op} ${t.pageKey}))`
            : `${t.sql} ${op} ${t.pageKey}`;
          const eqTerm = t.nulls
            ? `((${t.sql} IS NULL AND ${t.pageKey} IS NULL) OR (${t.sql} IS NOT NULL AND ${t.pageKey} IS NOT NULL AND ${t.sql} = ${t.pageKey}))`
            : `${t.sql} = ${t.pageKey}`;
          branches.push(prefixes.length === 0 ? afterTerm : `(${prefixes.join(' AND ')} AND ${afterTerm})`);
          if (i + 1 < keysetTerms.length) prefixes.push(eqTerm);
        }
        let tenantClause = '';
        if (tenant) {
          args.push(tenant.tenantId);
          tenantClause = ` AND page_key.${this.tenantColumnQuoted()} = ${fill(this.clauses.placeholder, args.length)}`;
        }
        conditions.push(`EXISTS (SELECT 1 FROM ${this.def.table} AS page_key WHERE ${pkPageKey} = ${placeholder}${tenantClause} AND (${branches.join(' OR ')}))`);
      }
    }
    let order: string;
    if (resolved.length === 1) {
      order = fill(primary.nulls ? s.pageOrderNulls! : s.pageOrder, primary.sql, direction);
      if (!firstIsKey) order += fill(s.pageTiebreak, direction);
    } else {
      const parts = resolved.map(t => `${t.sql} ${t.desc ? 'DESC' : 'ASC'}${t.nulls ? ' NULLS LAST' : ''}`);
      if (!hasKey) parts.push(`${key.qualified} ${resolved[resolved.length - 1]!.desc ? 'DESC' : 'ASC'}`);
      order = ` ORDER BY ${parts.join(', ')}`;
    }
    // A page reads its rows' keys whatever it selects: the next key holds
    // the last one's.
    const selection = TableRepository.selects(options) ? this.selection(options, [], true) : undefined;
    const columns = selection ? this.selectText(selection) : s.qualifiedColumns;
    return this.withTenantTransaction(async repo => {
      const pageSql = useNullsUnion
        ? fill(
            s.pageAfterNulls!,
            primary.pageKey, afterPlaceholder, pageKeyTenant,
            columns,
            columns, primary.sql, primary.sql, primary.sql, comparison, afterPlaceholder, conditions.length > 0 ? this.clauses.and + conditions.join(this.clauses.and) : '', order, limit + 1,
            columns, primary.sql, primary.sql, conditions.length > 0 ? this.clauses.and + conditions.join(this.clauses.and) : '', order, limit + 1,
            columns, primary.sql, primary.sql, afterKeyClause, conditions.length > 0 ? this.clauses.and + conditions.join(this.clauses.and) : '', order, limit + 1,
            direction, direction, limit + 1,
          )
        : fill(s.page, columns, repo.whereOf(conditions), order, limit + 1);
      const { rows } = await run(repo.runner, pageSql, args);
      if (rows.length === 0 && options.after && !firstIsKey) {
        // A key whose row no longer exists places no row: only then is the
        // page empty without being the last. In the order rows were deleted
        // in, one restored since places none either (#1360).
        let existsSql = s.pageKeyExists;
        const existsArgs: unknown[] = [after];
        if (byDeletedAt && s.deleted) existsSql = `${existsSql.trimEnd().slice(0, -1)}${s.deleted})`;
        if (tenant) {
          existsArgs.push(tenant.tenantId);
          const trimmed = existsSql.trimEnd();
          existsSql = trimmed.endsWith(')')
            ? `${trimmed.slice(0, -1)}${repo.tenantAndSql(existsArgs.length)})`
            : `${existsSql}${repo.tenantAndSql(existsArgs.length)}`;
        }
        const exists = await run(repo.runner, existsSql, existsArgs);
        if (!firstValue(exists.rows[0])) {
          throw new PageKeyError(`no ${repo.def.name} row has the key's ${repo.def.key}`);
        }
      }
      // The relations load for every row read, the one past the page among
      // them, as the Go ORM's FindPage loads them; the next key is read
      // before the members the caller did not select leave the rows.
      const decoded = await Promise.all(rows.map(row => repo.decode(row)));
      await repo.hydrate(decoded, options.include);
      const kept = decoded.slice(0, limit);
      const next = decoded.length > limit ? { [repo.def.key]: kept[limit - 1]![repo.def.key] } : null;
      if (selection) repo.strip(kept, selection);
      return { rows: kept, next };
    });
  }

  async nearest(field: string, vector: readonly number[], options: NearestOptions<Values> & ReadSpec = {}): Promise<Neighbour<Values>[]> {
    this.resolveTenantForReadOrModify();
    const column = this.def.columns.find(c => c.name === field && c.vector);
    const s = this.def.statements;
    const nearest = this.orm.nearest;
    if (!column || !s.nearest || !nearest) throw new Error(`orm: ${this.def.name} has no vector field ${JSON.stringify(field)}`);
    if (!Array.isArray(vector) || vector.length !== column.dimensions) {
      throw new Error(`orm: ${this.def.name}.${field} holds vectors of ${column.dimensions} dimensions, not ${Array.isArray(vector) ? vector.length : 'none'}`);
    }
    const metric = options.metric ?? 'cosine';
    const distance = nearest.metrics[metric];
    if (distance === undefined) throw new Error(`orm: nearest orders by ${Object.keys(nearest.metrics).join(', ')}, not ${JSON.stringify(metric)}`);
    if (options.k !== undefined && options.k < 0) throw new Error(`orm: nearest reads 1 or more ${this.def.name} rows, not ${options.k}`);
    const k = options.k ? options.k : nearest.defaultK;
    // The filter's conditions, then the keys it leaves out, then the
    // soft-delete condition, then a vector that may be null's presence;
    // the vector is the last parameter, as the Go ORM's Nearest writes it.
    const selection = TableRepository.selects(options) ? this.selection(options, [], false) : undefined;
    const args: unknown[] = [];
    const conditions = this.conditions(options.filter, args, 0);
    if (options.excludeIds && options.excludeIds.length > 0) {
      const key = this.keyColumn();
      const placeholders = options.excludeIds.map(id => {
        args.push(this.encode(id, key, 'excludeIds'));
        return fill(this.clauses.placeholder, args.length);
      });
      conditions.push(fill(this.clauses.notIn, key.qualified, placeholders.join(', ')));
    }
    if (this.def.softDelete && !options.includeDeleted) conditions.push(s.liveCondition);
    if (!column.required) conditions.push(fill(this.clauses.isNotNull, column.qualified));
    if (this.orm.dialect === 'sqlite') {
      // SQLite holds a vector as the JSON text of its numbers and has no
      // vector index (#662): nearest scans the rows the filter keeps, each
      // with its vector, and orders them by the distance it computes of
      // each, pgvector's, as the Go ORM's Nearest on SQLite does. It finds
      // the exact neighbours; the index's settings set nothing.
      const target = vector.map(Number);
      const columns = selection ? this.selectText(selection) : s.qualifiedColumns;
      const text = fill(s.nearest, columns, column.qualified, this.whereOf(conditions));
      return this.withTenantTransaction(async (repo: TableRepository): Promise<Neighbour<Values>[]> => {
        const { rows } = await run(repo.runner, text, args);
        const scored: { row: Record<string, unknown>; distance: number; at: number }[] = [];
        rows.forEach((row, at) => {
          const held = (row as Record<string, unknown>)._vector;
          if (held === null || held === undefined) return;
          scored.push({ row: row as Record<string, unknown>, distance: vectorDistance(metric, decodeVector(held), target), at });
        });
        // Nearest first; two rows of one distance in the order the scan
        // read them; a NaN distance, the cosine distance from a vector of
        // zeros, last, as Postgres orders NaN.
        scored.sort((a, b) => {
          const aNaN = Number.isNaN(a.distance);
          const bNaN = Number.isNaN(b.distance);
          if (aNaN !== bNaN) return aNaN ? 1 : -1;
          if (!aNaN && a.distance !== b.distance) return a.distance - b.distance;
          return a.at - b.at;
        });
        const kept = scored.slice(0, k);
        const loaded = await repo.loaded(kept.map(n => n.row) as typeof rows, options, selection);
        return loaded.map((row, i) => ({ row, distance: kept[i]!.distance }));
      });
    }
    args.push(this.encode(vector, column, 'nearest'));
    const by = fill(distance, column.qualified, args.length);
    const columns = selection ? this.selectText(selection) : s.qualifiedColumns;
    const text = fill(s.nearest, columns, by, this.whereOf(conditions), by, k);
    // The index's settings, set for the transaction the read runs in, one
    // of its own when none is open (D89).
    const settings = this.nearestSettings(options);
    const read = async (repo: TableRepository): Promise<Neighbour<Values>[]> => {
      if (settings) await run(repo.runner, settings.text, settings.values);
      const { rows } = await run(repo.runner, text, args);
      const distances = rows.map(row => Number(row._distance));
      const loaded = await repo.loaded(rows, options, selection);
      return loaded.map((row, i) => ({ row, distance: distances[i]! }));
    };
    return settings ? this.atomically(read) : this.withTenantTransaction(read);
  }

  /** Recomputes a materialized projection view (#664). */
  async refresh(options: RefreshOptions = {}): Promise<void> {
    const s = this.def.statements;
    const sql = options.concurrently ? s.refreshConcurrently : s.refresh;
    if (!this.def.materialized || !sql) {
      throw new Error(`orm: ${this.def.name} is not a materialized projection`);
    }
    await run(this.runner, sql, []);
  }

  /** The statement that sets the vector index's settings the options name, and its values, or undefined when they name none. */
  private nearestSettings(options: NearestOptions<Values, unknown>): { text: string; values: string[] } | undefined {
    const settings = this.orm.nearest?.settings;
    if (!settings) return undefined;
    const calls: string[] = [];
    const values: string[] = [];
    for (const setting of settings.each) {
      const value = options[setting.option];
      if (value === undefined || value === null) continue;
      if (setting.values) {
        const takes = settings.each.filter(s => s.option === setting.option).some(s => s.values?.includes(String(value)));
        if (typeof value !== 'string' || !takes) {
          const all = [...new Set(settings.each.filter(s => s.option === setting.option).flatMap(s => s.values ?? []))];
          throw new Error(`orm: nearest's ${setting.option} is ${all.join(', ')}, not ${JSON.stringify(value)}`);
        }
        if (!setting.values.includes(value)) continue;
      } else if (typeof value !== 'number' || !Number.isInteger(value) || value < (setting.min ?? 1) || value > (setting.max ?? Number.MAX_SAFE_INTEGER)) {
        throw new Error(`orm: nearest's ${setting.option} is a whole number from ${setting.min ?? 1} to ${setting.max ?? Number.MAX_SAFE_INTEGER}, not ${JSON.stringify(value)}`);
      }
      values.push(String(value));
      calls.push(fill(setting.sql, values.length));
    }
    return calls.length === 0 ? undefined : { text: fill(settings.statement, calls.join(', ')), values };
  }

  /** The members a create writes, stamped with the acting user: createdBy needs one, as the Go ORM's CreateOne does. */
  private stamped(input: Values): Values {
    const out = { ...input };
    if (this.audit('createdBy')) out[this.audit('createdBy')!.name] = this.requireUser();
    const updatedBy = this.audit('updatedBy');
    if (updatedBy) {
      if (updatedBy.required || this.orm.requireUpdatedBy) out[updatedBy.name] = this.requireUser();
      else if (this.user !== undefined) out[updatedBy.name] = this.user;
    }
    return out;
  }

  /**
   * Whether a create writes the column, and what: the member when set, else
   * its default, as Go writes an unset enum's. null sets a required column of
   * any JSON value to the JSON null.
   */
  private insertValue(input: Values, column: TableColumn): { set: boolean; value?: unknown } {
    const value = input[column.name];
    if (isListUpdateValue(column, value)) {
      throw new Error(`orm: create ${this.def.name}.${column.name}: list delta updates ({ add, remove, max }) are only supported in updateOne`);
    }
    if (value === null && jsonNull(column)) return { set: true, value: this.encode(value, column, 'create') };
    if (value !== undefined && value !== null && !(column.default !== undefined && value === '')) {
      return { set: true, value: this.encode(value, column, 'create') };
    }
    if (column.default !== undefined) return { set: true, value: this.encode(column.default, column, 'default') };
    if (column.required && !column.auto && !column.key) {
      throw new Error(`orm: create ${this.def.name}: ${column.name} is required`);
    }
    return { set: false };
  }

  /** Whether a create writes the column at all: never createdAt, updatedAt or internal metadata. An import's times are importColumns'. */
  private insertable(column: TableColumn): boolean {
    return !column.internal && column.audit !== 'createdAt' && column.audit !== 'updatedAt';
  }

  /**
   * The audit times a create that gives them writes (#1044), each column
   * with its value as the insert binds it, or none for a create that gives
   * no times, which leaves both to the database's clock. It refuses, in
   * this order and before anything is written: a database that names no
   * importPermission and a caller that does not hold it
   * (ImportForbiddenError); a table with no createdAt column, or none for
   * the updatedAt given; and a time that is no valid Date, is after the
   * host's clock, or an updatedAt before createdAt. updatedAt is createdAt
   * when none is given: the row was last written when it was made.
   */
  private importColumns(given: ImportTimes | null | undefined): { column: TableColumn; value: unknown }[] {
    if (given === undefined || given === null) return [];
    const permission = this.orm.importPermission;
    if (permission === undefined || permission === '') {
      throw new ImportForbiddenError(
        `orm: createOne of ${this.def.name} gives the row its times, and the database names no importPermission (outputs.sql.importPermission), so nobody may`
      );
    }
    const caller = this.caller();
    if (!callerHolds(caller, permission)) {
      throw new ImportForbiddenError(`orm: createOne of ${this.def.name} gives the row its times: ${caller.subject === '' ? 'its caller' : caller.subject} needs permission ${permission}`);
    }
    const createdAt = this.audit('createdAt');
    const updatedAt = this.audit('updatedAt');
    if (!createdAt) throw new Error(`orm: create ${this.def.name}: import gives createdAt, and ${this.def.name} has no createdAt`);
    if (given.updatedAt !== undefined && given.updatedAt !== null && !updatedAt) {
      throw new Error(`orm: create ${this.def.name}: import gives updatedAt, and ${this.def.name} has no updatedAt`);
    }
    const now = Date.now();
    const time = (name: 'createdAt' | 'updatedAt', value: unknown): Date => {
      if (!(value instanceof Date) || Number.isNaN(value.getTime())) throw new Error(`orm: create ${this.def.name}: import.${name} is not a valid Date`);
      if (value.getTime() > now) throw new Error(`orm: create ${this.def.name}: import.${name} is after now`);
      return value;
    };
    const created = time('createdAt', given.createdAt);
    const updated = given.updatedAt === undefined || given.updatedAt === null ? created : time('updatedAt', given.updatedAt);
    if (updated.getTime() < created.getTime()) throw new Error(`orm: create ${this.def.name}: import.updatedAt is before import.createdAt`);
    const out = [{ column: createdAt, value: this.encode(created, createdAt, 'import') }];
    if (updatedAt) out.push({ column: updatedAt, value: this.encode(updated, updatedAt, 'import') });
    return out;
  }

  /** The columns, placeholders and values of one row's insert, in CreateOne's order: the key, the fields, the relations, then an import's times (importColumns). */
  private insertOne(input: Values, args: unknown[], times: readonly { column: TableColumn; value: unknown }[] = []): { columns: string[]; placeholders: string[] } {
    const tenant = this.requireTenantForInsert();
    const tenantRaw = tenant ? this.tenantColumnRaw() : undefined;
    const tenantQuoted = tenant ? this.tenantColumnQuoted() : undefined;
    const columns: string[] = [];
    const placeholders: string[] = [];
    let tenantStamped = false;
    const add = (column: TableColumn, value: unknown): void => {
      const isTenantCol = tenant !== undefined && columnKey(column.column) === tenantRaw;
      columns.push(column.column);
      args.push(isTenantCol ? tenant.tenantId : value);
      placeholders.push(fill(this.clauses.placeholder, args.length));
      if (isTenantCol) tenantStamped = true;
    };
    const key = this.keyColumn();
    const keyValue = this.insertValue(input, key);
    if (keyValue.set) add(key, keyValue.value);
    for (const column of this.def.columns) {
      if (column.key || column.relation || !this.insertable(column)) continue;
      if (tenant !== undefined && columnKey(column.column) === tenantRaw) {
        add(column, tenant.tenantId);
        continue;
      }
      const v = this.insertValue(input, column);
      if (v.set) {
        add(column, v.value);
        if (column.blindIndexColumn) {
          columns.push(column.blindIndexColumn);
          args.push(input[TableRepository.#bidxMember(column)] ?? null);
          placeholders.push(fill(this.clauses.placeholder, args.length));
        }
      }
    }
    for (const column of this.def.columns) {
      if (!column.relation) continue;
      const v = this.insertValue(input, column);
      if (v.set) {
        add(column, v.value);
        if (column.blindIndexColumn) {
          columns.push(column.blindIndexColumn);
          args.push(input[TableRepository.#bidxMember(column)] ?? null);
          placeholders.push(fill(this.clauses.placeholder, args.length));
        }
      }
    }
    for (const { column, value } of times) add(column, value);
    if (tenant !== undefined && !tenantStamped) {
      columns.push(tenantQuoted!);
      args.push(tenant.tenantId);
      placeholders.push(fill(this.clauses.placeholder, args.length));
    }
    return { columns, placeholders };
  }

  async createOne(input: Values, options?: CreateOptions): Promise<Values> {
    this.refuseLink('creates');
    // An import's rule first (#1044): a caller who may not give a row its
    // times learns nothing else of the create.
    const times = this.importColumns(options?.import);
    const tenant = this.requireTenantForInsert();
    if (this.behaviors) {
      const params = this.createParams(options?.behaviors);
      const created = await this.atomically(async repo => {
        await repo.requireParents([input]);
        return repo.createThroughCore(input, params, times);
      });
      await this.requireCreatedReach(created);
      recordConformanceWrite(this.def, String(created[this.def.key] ?? ''), 'created', tenant);
      return created;
    }
    const given = Object.keys(options?.behaviors ?? {});
    if (given.length > 0) throw new Error(`orm: createOne of ${this.def.name} gives behaviors ${given.join(', ')}, and ${this.def.name} composes none (#729)`);
    return this.withTenantTransaction(async repo => {
      await repo.requireParents([input]);
      const args: unknown[] = [];
      const { columns, placeholders } = repo.insertOne(await repo.sealed(repo.stamped(input), 'create'), args, times);
      const s = repo.def.statements;
      const { rows } = await run(repo.runner, fill(s.insert, columns.join(', '), placeholders.join(', '), s.columns), args);
      const created = await repo.decode(rows[0]!);
      await repo.requireCreatedReach(created);
      repo.wakeSearch(1);
      recordConformanceWrite(repo.def, String(created[repo.def.key] ?? ''), 'created', tenant);
      return created;
    });
  }

  async createMany(inputs: readonly Values[]): Promise<Values[]> {
    this.refuseLink('creates');
    this.requireTenantForInsert();
    if (inputs.length === 0) return [];
    if (this.behaviors) {
      // Each row a create of the core's, in order, in one transaction.
      return this.atomically(async repo => {
        await repo.requireParents(inputs);
        const rows: Values[] = [];
        for (const input of inputs) rows.push(await repo.createThroughCore(input));
        for (const row of rows) await repo.requireCreatedReach(row);
        return rows;
      });
    }
    // A VALUES list on SQLite takes no DEFAULT (D182): the rows go a row at
    // a time, each statement listing the columns its row sets, as one unit.
    if (this.orm.dialect === 'sqlite') return this.createRows(inputs);
    const order = this.insertOrder();
    const paramsPerRow = Math.max(1, order.length + (this.def.tenantScoped ? 1 : 0));
    const batch = Math.max(1, Math.floor(MAX_PARAMETERS / paramsPerRow));
    const rows = await Promise.all(
      inputs.map(async input => {
        const stamped = await this.sealed(this.stamped(input), 'create');
        return order.map(column => this.insertValue(stamped, column));
      })
    );
    const s = this.def.statements;
    const writeChunks = async (repo: TableRepository): Promise<Values[]> => {
      await repo.requireParents(inputs);
      const created: Values[] = [];
      for (let start = 0; start < rows.length; start += batch) {
        const chunk = rows.slice(start, start + batch);
        const args: unknown[] = [];
        const { columns, tuples } = repo.insertTuples(order, chunk, args);
        const result = await run(repo.runner, fill(s.insertMany, columns.join(', '), tuples.join(', '), s.columns), args);
        const decoded = await Promise.all(result.rows.map(row => repo.decode(row)));
        for (const row of decoded) await repo.requireCreatedReach(row);
        created.push(...decoded);
      }
      return created;
    };
    const created = await (rows.length > batch ? this.atomically(writeChunks) : this.withTenantTransaction(writeChunks));
    this.wakeSearch(created.length);
    return created;
  }

  /** createMany on SQLite (D182): an insert per row, in order, as one unit, which a batch holds on D1. */
  private async createRows(inputs: readonly Values[]): Promise<Values[]> {
    await this.requireParents(inputs);
    const s = this.def.statements;
    const statements = await Promise.all(
      inputs.map(async input => {
        const values: unknown[] = [];
        const { columns, placeholders } = this.insertOne(await this.sealed(this.stamped(input), 'create'), values);
        return { text: fill(s.insert, columns.join(', '), placeholders.join(', '), s.columns), values };
      })
    );
    const created = await Promise.all((await runUnit(this.runner, statements)).map(result => this.decode(result.rows[0]!)));
    for (const row of created) await this.requireCreatedReach(row);
    this.wakeSearch(created.length);
    return created;
  }

  /**
   * The columns a batch's rows have cells for, in CreateMany's order: the
   * fields, the key at its place among them, then the relations
   * (sqlutil.TableModel.InsertColumns).
   */
  private insertOrder(): TableColumn[] {
    const out: TableColumn[] = [];
    for (const c of this.def.columns) {
      if (!c.relation && (c.key || this.insertable(c))) {
        out.push(c);
        if (c.blindIndexColumn) {
          out.push({
            name: TableRepository.#bidxMember(c),
            field: c.field,
            column: c.blindIndexColumn,
            qualified: c.blindIndexQualified ?? c.blindIndexColumn,
          });
        }
      }
    }
    for (const c of this.def.columns) {
      if (c.relation) out.push(c);
    }
    return out;
  }

  /**
   * The columns and tuples of a batch insert of rows, each a cell per
   * column of order, each value appended to args: a column any row sets is
   * inserted, DEFAULT for a row that leaves it unset.
   */
  private insertTuples(order: readonly TableColumn[], rows: readonly { set: boolean; value?: unknown }[][], args: unknown[]): { columns: string[]; tuples: string[] } {
    const tenant = this.requireTenantForInsert();
    const tenantRaw = tenant ? this.tenantColumnRaw() : undefined;
    const tenantIdx = tenant !== undefined ? order.findIndex(c => columnKey(c.column) === tenantRaw) : -1;
    const inserted = order.map((_, i) => i === tenantIdx || rows.some(row => row[i]!.set));
    const columns = order.filter((_, i) => inserted[i]).map(c => c.column);
    const appendTenant = tenant !== undefined && tenantIdx < 0;
    if (appendTenant) columns.push(this.tenantColumnQuoted());
    const tuples = rows.map(row => {
      const cells: string[] = [];
      row.forEach((cell, i) => {
        if (!inserted[i]) return;
        if (i === tenantIdx && tenant !== undefined) {
          args.push(tenant.tenantId);
          cells.push(fill(this.clauses.placeholder, args.length));
          return;
        }
        if (cell.set) {
          args.push(cell.value);
          cells.push(fill(this.clauses.placeholder, args.length));
        } else {
          cells.push(this.clauses.default);
        }
      });
      if (appendTenant) {
        args.push(tenant!.tenantId);
        cells.push(fill(this.clauses.placeholder, args.length));
      }
      return `(${cells.join(', ')})`;
    });
    return { columns, tuples };
  }

  /**
   * The assignments of update, each value appended to args, in UpdateOne's
   * order: the fields, the relations' keys. stamps adds updatedAt and
   * updatedBy, as UpdateOne writes them. Refuses IdListUpdate values here;
   * updateOne separates list ops before calling setClauses.
   */
  private setClauses(update: Values, args: unknown[], stamps: boolean, compared?: { current: string[]; next: string[] }, method = 'update'): string[] {
    const sets: string[] = [];
    const c = this.clauses;
    const settable = (column: TableColumn): boolean => !column.key && !column.audit && !column.internal;
    const ordered = [...this.def.columns.filter(col => !col.relation && settable(col)), ...this.def.columns.filter(col => col.relation)];
    for (const column of ordered) {
      if (!(column.name in update)) continue;
      const value = update[column.name];
      if (value === undefined) continue;
      if (isListUpdateValue(column, value)) {
        throw new Error(`orm: ${method} of ${this.def.name}.${column.name}: list delta updates ({ add, remove, max }) are only supported in updateOne`);
      }
      if (value === null && !jsonNull(column)) {
        if (column.required) throw new Error(`orm: update ${this.def.name}: ${column.name} cannot be null`);
        sets.push(fill(c.setNull, column.column));
        if (column.blindIndexColumn) sets.push(fill(c.setNull, column.blindIndexColumn));
        // An upsert only if changed compares each column it sets with the
        // value it sets (D89).
        compared?.current.push(this.compareAs(column, column.qualified));
        compared?.next.push(c.null);
        continue;
      }
      args.push(this.encode(value, column, 'update'));
      sets.push(fill(c.set, column.column, args.length));
      if (column.blindIndexColumn) {
        args.push(update[TableRepository.#bidxMember(column)] ?? null);
        sets.push(fill(c.set, column.blindIndexColumn, args.length));
      }
      compared?.current.push(this.compareAs(column, column.qualified));
      compared?.next.push(this.compareAs(column, fill(c.placeholder, args.length)));
    }
    if (stamps) this.stamp(sets, update, args);
    return sets;
  }

  /**
   * Reads the live row for id on this.runner (enforcing soft-delete and
   * caller audience/grants), throwing NotFoundError when absent.
   */
  private async readLiveRow(id: unknown, encodedKey: unknown): Promise<{ raw: Record<string, unknown>; decoded: Values }> {
    const tenant = this.resolveTenantForReadOrModify();
    const s = this.def.statements;
    let rows: Record<string, unknown>[];
    if (this.held && s.findOne) {
      const key = this.keyColumn();
      const args: unknown[] = [encodedKey];
      const conditions = [fill(this.clauses.eq, key.qualified, 1), ...this.accessConditions(args, 1, true)];
      if (tenant) {
        args.push(tenant.tenantId);
        conditions.push(this.tenantConditionSql(args.length));
      }
      ({ rows } = await run(this.runner, fill(s.findOne, s.columns, this.liveWhere(this.whereOf(conditions), false), ''), args));
    } else {
      const args: unknown[] = [encodedKey];
      let sql = s.getOne + s.live;
      if (tenant) {
        args.push(tenant.tenantId);
        sql += this.tenantAndSql(args.length);
      }
      ({ rows } = await run(this.runner, sql, args));
    }
    if (rows.length === 0) throw new NotFoundError(`${this.def.name} ${String(id)} not found`);
    const raw = rows[0]!;
    return { raw, decoded: await this.decode(raw) };
  }

  /**
   * Separates plain-table updateOne fields into ordinary updates and
   * normalized ID-list deltas, refusing delta objects on non-ID-list columns.
   */
  private splitListOps(update: Values): { ordinary: Values; listOps: NormalizedListOp[] } {
    const ordinary: Values = { ...update };
    const listOps: NormalizedListOp[] = [];
    const settable = (column: TableColumn): boolean => !column.key && !column.audit && !column.internal;
    const ordered = [...this.def.columns.filter(col => !col.relation && settable(col)), ...this.def.columns.filter(col => col.relation)];
    for (const column of ordered) {
      if (!(column.name in update)) continue;
      const value = update[column.name];
      if (value === undefined || !isListUpdateValue(column, value)) continue;
      this.refuseMembersId(column, value);
      listOps.push(normalizeListOp(this.def.name, column, value));
      delete ordinary[column.name];
    }
    return { ordinary, listOps };
  }

  /** Validates options.expectedVersion for a write on a @versioned/@optimistic table (D106). */
  private assertExpectedVersion(expectedVersion: unknown, write: string): number | undefined {
    if (expectedVersion === undefined) return undefined;
    if (!this.hasVersion()) {
      throw new Error(`orm: ${write} of ${this.def.name} takes expectedVersion only on a @versioned or @optimistic table`);
    }
    if (typeof expectedVersion !== 'number' || !Number.isInteger(expectedVersion)) {
      throw new Error(`orm: ${write} of ${this.def.name} expectedVersion must be an integer`);
    }
    return expectedVersion;
  }

  /**
   * Resolves a 0-row UPDATE on a plain table that carried ID-list deltas (#814):
   * checks existence (NotFoundError), fence match (VersionConflictError), max
   * limits (ListLimitError), and idempotent no-op (returns decoded row unchanged).
   */
  private async resolveListUpdateMiss(
    id: unknown,
    encodedKey: unknown,
    fences: readonly ExpectedFence[],
    ops: readonly NormalizedListOp[],
    onlyListOps: boolean,
    expectedVersion?: number
  ): Promise<Values> {
    const { raw, decoded } = await this.readLiveRow(id, encodedKey);
    if (expectedVersion !== undefined) {
      const stored = Number(raw._version);
      if (stored !== expectedVersion) {
        throw new VersionConflictError(`${this.def.name} ${String(id)} is at version ${stored}, not ${expectedVersion}`);
      }
    }
    for (const { fence, column, expected } of fences) {
      const stored = Number(raw[columnKey(fence.column)]);
      if (stored !== expected) {
        throw new VersionConflictError(`${this.def.name} ${String(id)} ${fence.field ?? column.name} is ${stored}, not ${expected}`);
      }
    }
    let anyChanged = false;
    for (const op of ops) {
      const rawCurrent = decoded[op.column.name];
      const current = Array.isArray(rawCurrent) ? (rawCurrent as readonly unknown[]).map(x => String(x)) : [];
      const removeSet = new Set(op.removeWire);
      const afterRemove = current.filter(x => !removeSet.has(x));
      const afterRemoveSet = new Set(afterRemove);
      const toAdd = op.addWire.filter(x => !afterRemoveSet.has(x));
      if (op.max !== undefined && toAdd.length > 0 && afterRemove.length + toAdd.length > op.max) {
        throw new ListLimitError(op.column.field, op.max);
      }
      if (current.length !== afterRemove.length || toAdd.length > 0) {
        anyChanged = true;
      }
    }
    if (onlyListOps && !anyChanged) {
      return decoded;
    }
    if (fences.length > 0 || expectedVersion !== undefined) {
      throw new VersionConflictError(`${this.def.name} ${String(id)} is at another version`);
    }
    throw new NotFoundError(`${this.def.name} ${String(id)} not found`);
  }

  /**
   * Whether this table is fenced by `_version` (#679, D106): the generated
   * hasVersion flag when the definition sets it, else whether it holds a
   * `_version` column.
   */
  private hasVersion(): boolean {
    return this.def.hasVersion ?? this.def.columns.some(column => column.name === '_version');
  }

  /** Throws VersionConflictError if a live row holds encodedKey, or one deleted keeps, a restore's (#1360); otherwise NotFoundError (#679). */
  private async versionMiss(id: unknown, encodedKey: unknown, tenant: TenantContext | undefined, deleted?: string): Promise<never> {
    const args: unknown[] = [encodedKey];
    const held = `SELECT 1 FROM ${this.def.table} WHERE ${this.keyColumn().column} = ${fill(this.clauses.placeholder, 1)}`;
    let sql = deleted === undefined ? (this.def.statements.version ?? held + this.def.statements.live) : held + deleted;
    if (tenant) {
      args.push(tenant.tenantId);
      sql += this.tenantAndSql(args.length);
    }
    const found = await run(this.runner, sql, args);
    if (found.rows.length > 0) {
      throw new VersionConflictError(`${this.def.name} ${String(id)} is at another version`);
    }
    throw new NotFoundError(`${this.def.name} ${String(id)} not found`);
  }

  /** value, the column or a value of it, as an upsert only if changed compares the column (D89). */
  private compareAs(column: TableColumn, value: string): string {
    return column.compare ? fill(column.compare, value) : value;
  }

  private stamp(sets: string[], update: Values, args: unknown[]): void {
    const s = this.def.statements;
    // The database's clock, which its insert's default read too, so the
    // host's can't stamp a row earlier than its insert.
    if (this.audit('updatedAt')) sets.push(fill(s.updatedAt));
    const updatedBy = this.audit('updatedBy');
    if (updatedBy) {
      const by = update[updatedBy.name] ?? this.user;
      if (by !== undefined && by !== null) {
        args.push(this.encode(by, updatedBy, 'updatedBy'));
        sets.push(fill(s.updatedBy, args.length));
      } else if (this.orm.requireUpdatedBy) {
        throw new NoUserError();
      }
    }
  }

  async updateOne(id: unknown, update: Values, options: WriteOptions = {}): Promise<Values> {
    return this.updateOneFenced(id, update, options, this.assertExpectedVersion(options.expectedVersion, 'updateOne'));
  }

  async updateOneIfVersion(id: unknown, expectedVersion: number, update: Values, options: WriteOptions = {}): Promise<Values> {
    if (!this.hasVersion()) {
      throw new Error(`orm: ${this.def.name} has no _version column to fence updateOneIfVersion on`);
    }
    return this.updateOneFenced(id, update, options, expectedVersion);
  }

  private async updateOneFenced(id: unknown, update: Values, options: WriteOptions = {}, expectedVersion?: number): Promise<Values> {
    this.refuseLink('updates');
    const tenant = this.resolveTenantForReadOrModify();
    return this.withTenantTransaction(async repo => {
      // A row the caller may not write is not there (D156), and neither is
      // another tenant's, which the core's update would read by its key.
      await (repo.behaviors ? repo.requireTenantReach(id, true) : repo.requireReach(id, true));
      await repo.requireChange(id, update);
      const fences = resolveExpectedFences(repo.def, options.expectedFences, update);
      if (repo.behaviors) return repo.atomically(r => r.updateThroughCore(id, update, options.preconditions, fences, expectedVersion));
      repo.refusePreconditions(options.preconditions);
      const { ordinary, listOps } = repo.splitListOps(update);
      if (listOps.length === 0) {
        const tracingActive = currentConformance() !== undefined;
        let prevRow: Values | undefined;
        if (tracingActive && ((repo.def.stateMachines && repo.def.stateMachines.length > 0) || (repo.def.fences && repo.def.fences.length > 0))) {
          try {
            const loadedPrev = await repo.readLiveRow(id, repo.encode(id, repo.keyColumn(), 'key'));
            prevRow = loadedPrev.decoded;
          } catch {
            // Row may not exist; let UPDATE handle NotFoundError.
          }
        }
        const args: unknown[] = [];
        const sets = repo.setClauses(await repo.sealedUpdate(update, id, 'update'), args, true);
        if (sets.length === 0) throw new Error(`orm: update ${repo.def.name}: no fields to update`);
        // Each fence the assignments advance, their stamps among them (D119).
        sets.push(...fenceBumps(repo.def.fences, sets));
        for (const { fence } of fences) {
          if (!sets.some(set => set.startsWith(`${fence.column} = `))) sets.push(fence.bump);
        }
        const encodedKey = repo.encode(id, repo.keyColumn(), 'key');
        args.push(encodedKey);
        const s = repo.def.statements;
        let text = fill(s.update, sets.join(', '), args.length);
        if (expectedVersion !== undefined) {
          args.push(expectedVersion);
          text += s.versionFence ? fill(s.versionFence, args.length) : ` AND _version = ${fill(repo.clauses.placeholder, args.length)}`;
        }
        for (const { fence, column, expected } of fences) {
          args.push(repo.encode(expected, column, 'expectedFences'));
          text += ` AND ${fence.column} = ${fill(repo.clauses.placeholder, args.length)}`;
        }
        text += s.live;
        if (tenant) {
          args.push(tenant.tenantId);
          text += repo.tenantAndSql(args.length);
        }
        text += s.returning;
        let rows: Values[];
        try {
          rows = (await run(repo.runner, text, args)).rows;
        } catch (err) {
          if (tracingActive) {
            recordConformanceFencesAndStates(repo.def, String(id), prevRow, undefined, fences, update, false);
          }
          throw err;
        }
        if (rows.length === 0) {
          if (fences.length > 0 || expectedVersion !== undefined) {
            const existsArgs: unknown[] = [encodedKey];
            let existsSql = `SELECT 1 FROM ${repo.def.table} WHERE ${repo.keyColumn().column} = ${fill(repo.clauses.placeholder, 1)}${s.live}`;
            if (tenant) {
              existsArgs.push(tenant.tenantId);
              existsSql += repo.tenantAndSql(existsArgs.length);
            }
            const exists = await run(repo.runner, existsSql, existsArgs);
            if (exists.rows.length > 0) {
              if (tracingActive) {
                recordConformanceFencesAndStates(repo.def, String(id), prevRow, undefined, fences, update, false);
              }
              throw new VersionConflictError(`${repo.def.name} ${String(id)} is at another version`);
            }
          }
          throw new NotFoundError(`${repo.def.name} ${String(id)} not found`);
        }
        repo.wakeSearch(1);
        const decoded = await repo.decode(rows[0]!);
        if (tracingActive) {
          recordConformanceFencesAndStates(repo.def, String(decoded[repo.def.key] ?? id), prevRow, decoded, fences, update, true);
          recordConformanceWrite(repo.def, String(decoded[repo.def.key] ?? id), 'updated', tenant);
        }
        return decoded;
      }

      const encodedKey = repo.encode(id, repo.keyColumn(), 'key');
      const sealedOrdinary = await repo.sealedUpdate(ordinary, id, 'update');
      const args: unknown[] = [];
      const ordinarySets = repo.setClauses(sealedOrdinary, args, false);
      const activeListOps = listOps.filter(op => op.addDb.length > 0 || op.removeDb.length > 0);
      if (ordinarySets.length === 0 && activeListOps.length === 0) {
        // Only empty list ops were passed: read the live row without executing UPDATE.
        const { raw, decoded } = await repo.readLiveRow(id, encodedKey);
        if (expectedVersion !== undefined) {
          const stored = Number(raw._version);
          if (stored !== expectedVersion) {
            throw new VersionConflictError(`${repo.def.name} ${String(id)} is at version ${stored}, not ${expectedVersion}`);
          }
        }
        for (const { fence, column, expected } of fences) {
          const stored = Number(raw[columnKey(fence.column)]);
          if (stored !== expected) {
            throw new VersionConflictError(`${repo.def.name} ${String(id)} ${fence.field ?? column.name} is ${stored}, not ${expected}`);
          }
        }
        return decoded;
      }

      const c = repo.clauses;
      const sets: string[] = [...ordinarySets];
      const boundListOps: { readonly op: NormalizedListOp; readonly addIdx?: number; readonly removeIdx?: number }[] = [];
      for (const op of activeListOps) {
        const col = op.column.column;
        if (op.addDb.length > 0 && op.removeDb.length > 0) {
          args.push(repo.encode([...op.removeDb], op.column, 'update'));
          const removeIdx = args.length;
          args.push(repo.encode([...op.addDb], op.column, 'update'));
          const addIdx = args.length;
          sets.push(fill(idListClause(c, 'listPatchSet', repo.def.name, op.column.name), col, col, removeIdx, addIdx, col));
          boundListOps.push({ op, removeIdx, addIdx });
        } else if (op.addDb.length > 0) {
          args.push(repo.encode([...op.addDb], op.column, 'update'));
          const addIdx = args.length;
          sets.push(fill(idListClause(c, 'listAddSet', repo.def.name, op.column.name), col, col, addIdx, col));
          boundListOps.push({ op, addIdx });
        } else {
          args.push(repo.encode([...op.removeDb], op.column, 'update'));
          const removeIdx = args.length;
          sets.push(fill(idListClause(c, 'listRemoveSet', repo.def.name, op.column.name), col, col, removeIdx));
          boundListOps.push({ op, removeIdx });
        }
      }
      repo.stamp(sets, sealedOrdinary, args);
      sets.push(...fenceBumps(repo.def.fences, sets));
      for (const { fence } of fences) {
        if (!sets.some(set => set.startsWith(`${fence.column} = `))) sets.push(fence.bump);
      }

      args.push(encodedKey);
      const s = repo.def.statements;
      let text = fill(s.update, sets.join(', '), args.length);
      if (expectedVersion !== undefined) {
        args.push(expectedVersion);
        text += s.versionFence ? fill(s.versionFence, args.length) : ` AND _version = ${fill(c.placeholder, args.length)}`;
      }
      for (const { fence, column, expected } of fences) {
        args.push(repo.encode(expected, column, 'expectedFences'));
        text += ` AND ${fence.column} = ${fill(c.placeholder, args.length)}`;
      }
      text += s.live;
      if (tenant) {
        args.push(tenant.tenantId);
        text += repo.tenantAndSql(args.length);
      }
      for (const bound of boundListOps) {
        if (bound.addIdx === undefined || bound.op.max === undefined) continue;
        args.push(bound.op.max);
        const maxIdx = args.length;
        const col = bound.op.column.column;
        const addChanged = fill(idListClause(c, 'listAddChanged', repo.def.name, bound.op.column.name), bound.addIdx, col);
        const withinMax =
          bound.removeIdx !== undefined
            ? fill(idListClause(c, 'listPatchWithinMax', repo.def.name, bound.op.column.name), col, col, bound.removeIdx, bound.addIdx, col, maxIdx)
            : fill(idListClause(c, 'listAddWithinMax', repo.def.name, bound.op.column.name), col, bound.addIdx, col, maxIdx);
        text += ` AND (NOT (${addChanged}) OR (${withinMax}))`;
      }
      if (ordinarySets.length === 0) {
        const changedBranches: string[] = [];
        for (const bound of boundListOps) {
          const col = bound.op.column.column;
          if (bound.addIdx !== undefined) {
            changedBranches.push(fill(idListClause(c, 'listAddChanged', repo.def.name, bound.op.column.name), bound.addIdx, col));
          }
          if (bound.removeIdx !== undefined) {
            changedBranches.push(fill(idListClause(c, 'listRemoveChanged', repo.def.name, bound.op.column.name), col, bound.removeIdx));
          }
        }
        text += ` AND (${changedBranches.join(c.or ?? ' OR ')})`;
      }
      text += s.returning;
      const { rows } = await run(repo.runner, text, args);
      if (rows.length === 0) {
        return repo.resolveListUpdateMiss(id, encodedKey, fences, activeListOps, ordinarySets.length === 0, expectedVersion);
      }
      repo.wakeSearch(1);
      return repo.decode(rows[0]!);
    });
  }

  async updateMany(filter: Values | null, update: Values): Promise<number> {
    this.refuseLink('updates');
    for (const column of this.def.columns) this.refuseMembersId(column, update[column.name]);
    this.resolveTenantForReadOrModify();
    const encrypted = this.setsEncrypted(update);
    if (encrypted) {
      throw new Error(`orm: updateMany of ${this.def.name} cannot set ${encrypted.name}, an Encrypted<T> field: each row's envelope is bound to its key; set it with updateOne`);
    }
    return this.withTenantTransaction(async repo => {
      await repo.requireParents([update]);
      const sharing = repo.sees === ALL ? undefined : repo.def.audience?.sharing;
      if (sharing?.fields.some(name => update[name] !== undefined) && !repo.sharesAny(sharing, repo.caller())) {
        throw new AccessRefusedError(`${repo.def.name}: ${repo.shareRule(sharing)}; an updateMany that does needs the permission, or update each row by its key`, 'share');
      }
      const args: unknown[] = [];
      const sets = repo.setClauses(update, args, true, undefined, 'updateMany');
      if (sets.length === 0) throw new Error(`orm: update ${repo.def.name}: no fields to update`);
      // Each fence the assignments advance, their stamps among them (D119).
      sets.push(...fenceBumps(repo.def.fences, sets));
      const where = repo.liveWhere(repo.whereOf(repo.conditions(filter, args, args.length, true)), false);
      const { rowCount } = await run(repo.runner, fill(repo.def.statements.updateMany, sets.join(', '), where), args);
      repo.wakeChanges(rowCount);
      repo.wakeSearch(rowCount);
      return rowCount;
    });
  }

  /**
   * Wakes the worker of the table's change queue after a write past the
   * behaviors' core of count rows (D145), each of which its trigger wrote a
   * change of: updateMany's, deleteMany's and hardDeleteOne's. A write
   * through the core wakes it from the rules adapter. A table no behavior
   * hears has none. On SQLite and D1 the wake goes as on Postgres: a
   * Worker on D1 sends it to the worker's Workflow (D151, #702), and a
   * process with no waker sends nothing.
   */
  private wakeChanges(count: number): void {
    const queue = this.behaviors?.changes?.queue;
    if (queue !== undefined && count > 0) wakeAfterEnqueue(queueWakeKey(this.orm.database, queue));
  }

  /**
   * Wakes the search indexing worker of a @searchable table (or of an
   * @accessGrants table in a database with environment search, #604) after a
   * write that touched count > 0 rows. Best-effort: never fails the write.
   */
  private wakeSearch(count: number): void {
    const queue = this.def.searchable?.queue ?? this.def.searchQueue;
    if (queue !== undefined && count > 0) wakeAfterEnqueue(queueWakeKey(this.orm.database, queue));
  }

  async upsertOne(input: Values, on: readonly string[], update: Values, options: UpsertOptions = {}): Promise<Values> {
    return (await this.upsertOneResult(input, on, update, options)).row;
  }

  async upsertOneResult(input: Values, on: readonly string[], update: Values, options: UpsertOptions = {}): Promise<UpsertResult<Values>> {
    this.refuseLink('upserts');
    this.requireTenantForInsert();
    this.refuseUpsert('upsertOne');
    this.refuseHeldUpsert('upsertOne');
    const name = on.join(',');
    const key = this.uniqueKey(name);
    const onlyIfChanged = options.onlyIfChanged === true;
    const change = update ?? {};
    for (const [member, value] of Object.entries(change)) {
      if (value !== undefined) {
        this.refuseOwnedUpdate('upsertOne', member);
        const col = this.def.columns.find(c => c.name === member);
        if (col && isListUpdateValue(col, value)) {
          throw new Error(`orm: upsertOne of ${this.def.name}.${col.name}: list delta updates ({ add, remove, max }) are only supported in updateOne`);
        }
      }
    }
    const sealing = this.encrypted.filter(c => change[c.name] !== undefined && change[c.name] !== null);
    if (sealing.length > 0) this.refuseOnD1('an upsertOne that sets an Encrypted<T> field, which a second statement seals under the key of the row it updates,');
    const write = async (repo: TableRepository): Promise<UpsertResult<Values>> => repo.upsertRow((await repo.upsertInputs([input]))[0]!, name, key, change, sealing, onlyIfChanged);
    const needsTx = this.behaviors || sealing.length > 0 || onlyIfChanged || !setsField(this.def.columns, change);
    const result = await (needsTx ? this.atomically(write) : this.withTenantTransaction(write));
    if (result.status === 'inserted' || (!this.behaviors && result.status === 'updated')) this.wakeSearch(1);
    return result;
  }

  async upsertMany(inputs: readonly Values[], on: readonly string[], update: readonly string[], options: UpsertManyOptions = {}): Promise<UpsertResult<Values>[]> {
    this.refuseLink('upserts');
    this.requireTenantForInsert();
    this.refuseUpsert('upsertMany');
    this.refuseHeldUpsert('upsertMany');
    const name = on.join(',');
    const key = this.uniqueKey(name);
    const named = new Set(update ?? []);
    for (const member of named) {
      const column = this.def.columns.find(c => c.name === member);
      if (!column || column.key || column.audit || column.internal) {
        throw new Error(`orm: upsertMany of ${this.def.name} sets the fields an update sets, not ${JSON.stringify(member)}`);
      }
      this.refuseOwnedUpdate('upsertMany', member);
    }
    // In UpdateOne's order, whatever the order update names them in: the
    // fields, then the relations' keys.
    const fields = [...this.def.columns.filter(c => !c.relation), ...this.def.columns.filter(c => c.relation)].filter(c => named.has(c.name));
    if (options.batch !== undefined && !(Number.isInteger(options.batch) && options.batch > 0)) {
      throw new Error(`orm: upsertMany writes 1 or more ${this.def.name} rows a statement, not ${options.batch}`);
    }
    if (inputs.length === 0) return [];
    // As many rows as the database binds the parameters of, or fewer:
    // Postgres's, a SQLite file's or D1's (D89).
    const paramsPerRow = Math.max(1, this.insertOrder().length + (this.def.tenantScoped ? 1 : 0));
    const most = Math.max(1, Math.floor(((this.runner.sqlite?.maxParameters ?? MAX_PARAMETERS) - UPSERT_STAMPS) / paramsPerRow));
    const batch = Math.min(options.batch ?? most, most);
    const onlyIfChanged = options.onlyIfChanged === true;
    if (this.orm.dialect === 'sqlite') {
      if (this.behaviors) {
        this.refuseOnD1('upsertMany of a table that composes behaviors, which runs through the core in a transaction,');
        const sealing = fields.filter(c => c.encrypted);
        const results = await this.atomically(async repo => {
          const out: UpsertResult<Values>[] = [];
          for (const input of inputs) {
            const prepared = (await repo.upsertInputs([input]))[0]!;
            const perRow = fields.length > 0 ? insertedFields(input, fields) : {};
            out.push(await repo.upsertRow(prepared, name, key, perRow, sealing, onlyIfChanged));
          }
          return out;
        });
        if (results.some(r => r.status === 'inserted')) this.wakeSearch(1);
        return results;
      }
      if (fields.some(c => c.encrypted)) this.refuseOnD1('an upsertMany that sets an Encrypted<T> field, which a second statement seals under the key of each row it updates,');
      const onSQLite = async (repo: TableRepository): Promise<UpsertResult<Values>[]> => repo.upsertBatchesOnSQLite(inputs, name, key, fields, batch, onlyIfChanged);
      const results = await (fields.some(c => c.encrypted) ? this.atomically(onSQLite) : onSQLite(this));
      if (results.some(r => r.status !== 'unchanged')) this.wakeSearch(1);
      return results;
    }
    const write = async (repo: TableRepository): Promise<UpsertResult<Values>[]> => repo.upsertBatches(await repo.upsertInputs(inputs), name, key, fields, batch, onlyIfChanged);
    const needsTx = this.behaviors || !key.rows || inputs.length > batch || onlyIfChanged || fields.length === 0 || fields.some(c => c.encrypted);
    const results = await (needsTx ? this.atomically(write) : this.withTenantTransaction(write));
    if (results.some(r => r.status === 'inserted' || (!this.behaviors && r.status === 'updated'))) this.wakeSearch(1);
    return results;
  }

  /**
   * Throws for an upsert of a table whose behaviors keep sub-tables or arm
   * deadlines (D103), which the generated repository types leave out: its
   * insert would apply no change set, and the core's create of the row
   * writes its sub-table rows and arms its deadlines.
   */
  private refuseUpsert(method: string): void {
    const behaviors = this.behaviors;
    if (!behaviors) return;
    const keeping = behaviors.uses.filter(use => (use.tables ?? []).length > 0).map(use => use.behavior);
    if (keeping.length === 0 && behaviors.deadlines === undefined) return;
    throw new Error(
      `orm: ${method} of ${this.def.name}: the table's behaviors keep sub-tables or arm deadlines${keeping.length > 0 ? ` (${keeping.join(', ')})` : ''}, which an upsert's insert would leave unwritten, so the table has no upserts (D103); create the row with createOne`
    );
  }

  /**
   * Throws for an upsert whose update sets member, a field a behavior owns
   * (D103): only the behavior's operations change it, and an upsert's
   * update runs none of them.
   */
  private refuseOwnedUpdate(method: string, member: string): void {
    const column = this.def.columns.find(c => c.name === member);
    if (!column) return;
    const use = this.behaviors?.uses.find(u => u.fields.some(f => f.column === columnKey(column.column)));
    if (!use) return;
    throw new Error(`orm: ${method} of ${this.def.name} sets the fields an update sets, not ${JSON.stringify(member)}, which behavior ${use.behavior} on ${use.id} owns (D103): only its operations change it`);
  }

  /**
   * The inputs of an upsert, each with the owned fields the core's create of
   * the row it would insert gives it, by member, on a table that composes
   * behaviors (D103): each create runs to its change set, its uses'
   * validation, guards and initializers with it, and applies nothing
   * (prepareCreate), so the insert writes what createOne would have; the
   * update of a row the key holds sets none of them and runs through the
   * core's update (upsertRow, upsertBatches). A refusal of the core's is
   * thrown before anything is written. Any other table's inputs, as they
   * are.
   */
  private async upsertInputs(inputs: readonly Values[]): Promise<readonly Values[]> {
    const behaviors = this.behaviors;
    if (!behaviors) return inputs;
    const host = this.rulesHost();
    const out: Values[] = [];
    for (const input of inputs) {
      const keyed = input[this.def.key];
      const id = keyed === undefined || keyed === null || keyed === '' ? undefined : this.wireKey(keyed);
      const owned = await prepareCreate(host, this.def.name, this.coreOwn(input), this.caller(), { id });
      const row: Values = { ...input };
      for (const use of behaviors.uses) {
        for (const field of use.fields) {
          const value = owned[use.id]?.[field.name];
          const member = this.columnNamed(field.column);
          if (value === undefined || !member) continue;
          row[member.name] = field.convert === 'epochMillis' && value !== null ? new Date(Number(value)) : value;
        }
      }
      out.push(row);
    }
    return out;
  }

  private uniqueKey(name: string): UniqueKeyDefinition {
    const key = this.def.uniqueKeys[name];
    if (!key) throw new Error(`orm: ${this.def.name} has no unique key ${JSON.stringify(name)}; its keys are ${Object.keys(this.def.uniqueKeys).join('; ')}`);
    return key;
  }

  /** The columns of the unique key name, in its fields' order. */
  private keyColumns(name: string): TableColumn[] {
    return name.split(',').map(field => {
      const column = this.def.columns.find(c => c.field === field);
      if (!column) throw new Error(`orm: ${this.def.name}'s unique key ${name} names no column ${field}`);
      return column;
    });
  }

  /** The WHERE of an upsert's update: the live rows, and, only if changed, the rows whose columns current differ from the values next (D89). */
  private upsertWhere(current: readonly string[], next: readonly string[], onlyIfChanged: boolean): string {
    const conditions: string[] = [];
    if (this.def.softDelete) conditions.push(this.def.statements.liveCondition);
    if (onlyIfChanged) conditions.push(current.length === 0 ? this.clauses.never : fill(this.clauses.changed, current.join(', '), next.join(', ')));
    return this.whereOf(conditions);
  }

  /**
   * upsertOneResult on the repository's runner: the upsert, a read of a row
   * it left as it was, and the second statement of an encrypted field. An
   * update that sets no field compares none, so its WHERE is FALSE: it
   * leaves the row the key holds as it is, its version, stamps and history
   * all, and reads it back. On a
   * table that composes behaviors, the conflict branch of an update that
   * sets a field locks the row the key holds and writes nothing, and the
   * update runs through the core's on the row read back by the key (D103).
   */
  private async upsertRow(input: Values, name: string, key: UniqueKeyDefinition, update: Values, sealing: readonly TableColumn[], onlyIfChanged: boolean): Promise<UpsertResult<Values>> {
    const args: unknown[] = [];
    const sealed = await this.sealed(this.stamped(input), 'upsert');
    const { columns, placeholders } = this.insertOne(sealed, args);
    const plain = { ...update };
    for (const column of sealing) delete plain[column.name];
    const s = this.def.statements;
    if (this.behaviors && setsField(this.def.columns, update)) {
      // A branch that compares nothing updates and returns no row, and
      // locks the one the key holds, so its version and history stay as
      // they were until the core's update writes it.
      const where = this.upsertWhere([], [], true);
      const { rows } = await run(this.runner, fill(s.upsert, columns.join(', '), `(${placeholders.join(', ')})`, key.conflict, key.keep, where), args);
      if (rows.length > 0) return { row: await this.decode(rows[0]!), status: 'inserted' };
      const found = await this.heldRow(name, key, sealed);
      if (onlyIfChanged) {
        const read: unknown[] = [this.encode(found[this.def.key], this.keyColumn(), 'key')];
        const compared = { current: [] as string[], next: [] as string[] };
        this.setClauses(plain, read, false, compared);
        let tenantCond: string | undefined;
        const activeTenant = this.requireTenantForInsert();
        if (activeTenant) {
          read.push(activeTenant.tenantId);
          tenantCond = this.tenantConditionSql(read.length);
        }
        const differs = compared.current.length > 0 && (await run(this.runner, changedRead(this.def, this.clauses, this.keyColumn(), compared, tenantCond), read)).rows.length > 0;
        if (!differs) return this.resealed({ row: found, status: 'unchanged' }, update, sealing);
      }
      return { row: await this.updateThroughCore(found[this.def.key], update), status: 'updated' };
    }
    const compared = { current: [] as string[], next: [] as string[] };
    const sets = this.setClauses(plain, args, false, compared);
    const assignments = sets.length === 0 ? [key.keep] : [...sets];
    if (sets.length > 0) {
      this.stamp(assignments, update, args);
      assignments.push(...fenceBumps(this.def.fences, assignments));
    }
    const where = this.upsertWhere(compared.current, compared.next, onlyIfChanged || sets.length === 0);
    const upsert: OrmStatement = { text: fill(s.upsert, columns.join(', '), `(${placeholders.join(', ')})`, key.conflict, assignments.join(', '), where), values: args };
    // SQLite's upsert does not say whether it inserted (D182, as the Rust
    // repositories read it): whether a row held the key before it, read in
    // its unit, does. An input that leaves a column of the key unset holds
    // no row's.
    let existed: boolean | undefined;
    let rows: Record<string, unknown>[];
    if (this.orm.dialect === 'sqlite') {
      const before = this.keyRead(name, key, sealed);
      if (before) {
        const [read, wrote] = await runUnit(this.runner, [before, upsert]);
        existed = read!.rows.length > 0;
        rows = wrote!.rows;
      } else {
        existed = false;
        ({ rows } = await run(this.runner, upsert.text, [...upsert.values]));
      }
    } else {
      ({ rows } = await run(this.runner, upsert.text, [...upsert.values]));
    }
    let result: UpsertResult<Values>;
    if (rows.length > 0) {
      const inserted = existed === undefined ? rows[0]![UPSERT_INSERTED] === true : !existed;
      result = { row: await this.decode(rows[0]!), status: inserted ? 'inserted' : 'updated' };
    } else if (!onlyIfChanged && sets.length > 0) {
      throw new NotFoundError(`the ${this.def.name} row that holds the key ${name} is deleted`);
    } else {
      result = { row: await this.heldRow(name, key, sealed), status: 'unchanged' };
    }
    return this.resealed(result, update, sealing);
  }

  /**
   * upsertMany on the repository's runner, a batch at a time. On a table
   * that composes behaviors, the conflict branch of an update of a field
   * locks the rows the keys hold and writes nothing, and the update runs
   * through the core's on each row read back by its key, with the fields
   * its input gives, in the inputs' order (D103).
   */
  private async upsertBatches(
    inputs: readonly Values[],
    name: string,
    key: UniqueKeyDefinition,
    fields: readonly TableColumn[],
    batch: number,
    onlyIfChanged: boolean
  ): Promise<UpsertResult<Values>[]> {
    const order = this.insertOrder();
    const keyColumns = this.keyColumns(name);
    const at = keyColumns.map(c => order.indexOf(c));
    const plain = fields.filter(c => !c.encrypted);
    const sealing = fields.filter(c => c.encrypted);
    const core = this.behaviors !== undefined && fields.length > 0;
    const expr = key.rows ? undefined : parseExpressionKey(this.def, name, key, keyColumns, 'postgres');
    const c = this.clauses;
    const s = this.def.statements;
    const results: UpsertResult<Values>[] = [];
    for (let start = 0; start < inputs.length; start += batch) {
      const chunk = inputs.slice(start, start + batch);
      const cells = await Promise.all(
        chunk.map(async input => {
          const sealed = await this.sealed(this.stamped(input), 'upsert');
          return order.map(column => this.insertValue(sealed, column));
        })
      );
      const args: unknown[] = [];
      const { columns, tuples } = this.insertTuples(order, cells, args);
      // Each field takes the value the input would have inserted; through
      // the core, or when fields names none, the branch compares nothing,
      // so it updates and returns no row, and locks each one a key holds.
      const sets = core ? [] : plain.map(column => fill(c.setExcluded, column.column, column.column));
      const current = plain.map(column => this.compareAs(column, column.qualified));
      const next = plain.map(column => this.compareAs(column, fill(c.excluded, column.column)));
      const assignments = sets.length === 0 ? [key.keep] : [...sets];
      if (sets.length > 0) {
        this.stamp(assignments, {}, args);
        assignments.push(...fenceBumps(this.def.fences, assignments));
      }
      const where = sets.length === 0 ? this.upsertWhere([], [], true) : this.upsertWhere(current, next, onlyIfChanged);
      let sql = fill(s.upsert, columns.join(', '), tuples.join(', '), key.conflict, assignments.join(', '), where);
      if (expr) sql += `, CAST((${expr.exprSQL}) AS TEXT) AS _upsert_key`;
      const { rows } = await run(this.runner, sql, args);
      // A row is its input's by the key's values (or evaluated expression key);
      // an input that sets none of them, whose key the database generates, takes
      // the next row whose key no input holds, as the rows come back in order.
      const waiting = new Map<string, number[]>();
      const unkeyed: number[] = [];
      if (expr) {
        const evalKeys: (string | undefined)[] = chunk.map(() => undefined);
        if (rows.length > 0) {
          const keyedIdx: number[] = [];
          const keyedCells: { set: boolean; value?: unknown }[][] = [];
          cells.forEach((row, i) => {
            const kv = at.map(j => row[j]!);
            if (kv.every(cell => cell.set)) {
              keyedIdx.push(i);
              keyedCells.push(kv);
            }
          });
          if (keyedCells.length > 0) {
            const evaluated = await this.#evalExprKeys(expr, keyedCells);
            keyedIdx.forEach((i, ord) => {
              evalKeys[i] = evaluated[ord];
            });
          }
        }
        evalKeys.forEach((text, i) => {
          if (text === undefined) unkeyed.push(i);
          else waiting.set(text, [...(waiting.get(text) ?? []), i]);
        });
      } else {
        cells.forEach((row, i) => {
          const text = keyText(keyColumns, at.map(j => (row[j]!.set ? row[j]!.value : undefined)));
          if (text === undefined) unkeyed.push(i);
          else waiting.set(text, [...(waiting.get(text) ?? []), i]);
        });
      }
      const matched: (UpsertResult<Values> | undefined)[] = chunk.map(() => undefined);
      for (const raw of rows) {
        const text = expr
          ? raw['_upsert_key'] === null || raw['_upsert_key'] === undefined
            ? undefined
            : String(raw['_upsert_key'])
          : keyText(keyColumns, keyColumns.map(column => raw[columnKey(column.column)] ?? null));
        const i = (text === undefined ? undefined : waiting.get(text)?.shift()) ?? unkeyed.shift();
        if (i === undefined) throw new Error(`orm: upsertMany of ${this.def.name} wrote a row whose ${name} no input holds`);
        matched[i] = { row: await this.decode(raw), status: raw[UPSERT_INSERTED] === true ? 'inserted' : sets.length > 0 ? 'updated' : 'unchanged' };
      }
      // A row it did not return is one it left as it was, when fields names
      // none, only if changed or for the core to update, which it reads
      // back by its key, or a deleted one.
      const left = matched.flatMap((result, i) => (result === undefined ? [i] : []));
      if (left.length > 0) {
        if (!onlyIfChanged && sets.length > 0) throw new NotFoundError(`the ${this.def.name} row that holds the ${name} of input ${start + left[0]!} is deleted`);
        const leftCells = left.map(i => at.map(j => cells[i]![j]!));
        const found = expr ? await this.#exprRowsOfKeys(name, expr, leftCells) : await this.rowsOfKeys(name, key, keyColumns, leftCells);
        left.forEach((i, n) => {
          matched[i] = { row: found[n]!, status: 'unchanged' };
        });
      }
      const done = matched as UpsertResult<Values>[];
      if (!core && sealing.length > 0) {
        await this.#resealMany(done, chunk, sealing);
      }
      for (const [i, result] of done.entries()) {
        const input = chunk[i]!;
        if (core && result.status !== 'inserted') {
          // Only if changed, a row whose fields hold its input's values
          // already, as the database compares them, is left as it was.
          let differs = true;
          if (onlyIfChanged) {
            const read: unknown[] = [this.encode(result.row[this.def.key], this.keyColumn(), 'key')];
            const compared = { current: [] as string[], next: [] as string[] };
            this.setClauses(insertedFields(input, plain), read, false, compared);
            let tenantCond: string | undefined;
            const activeTenant = this.requireTenantForInsert();
            if (activeTenant) {
              read.push(activeTenant.tenantId);
              tenantCond = this.tenantConditionSql(read.length);
            }
            differs = compared.current.length > 0 && (await run(this.runner, changedRead(this.def, c, this.keyColumn(), compared, tenantCond), read)).rows.length > 0;
          }
          if (differs) {
            results.push({ row: await this.updateThroughCore(result.row[this.def.key], insertedFields(input, fields)), status: 'updated' });
            continue;
          }
          if (sealing.length > 0) {
            const update: Values = {};
            for (const column of sealing) update[column.name] = input[column.name] ?? null;
            results.push(await this.resealed(result, update, sealing));
            continue;
          }
        }
        results.push(result);
      }
    }
    return results;
  }

  /**
   * upsertMany on SQLite and D1 (D89, D182), as the Rust repositories run
   * it over sqlutil's SQLite statements: each batch, the most rows a
   * statement binds the parameters of there, reads the rows that hold its
   * keys, upserts its rows, a statement per set of columns its inputs set,
   * since a VALUES list on SQLite takes no DEFAULT, and reads the rows of
   * its keys again. Every statement is known before the first runs, so the
   * call runs as one unit (runUnit), one batch on D1. A returned row whose
   * key no row held before its batch was inserted; a row the statements did
   * not return is one they left as it was, when the update sets no field or
   * only if changed, or a deleted one. Two inputs of one batch that hold
   * one key are refused before anything runs, as Postgres refuses to change
   * a row twice in one statement. Encrypted fields are resealed in one
   * batched UPDATE per batch.
   */
  private async upsertBatchesOnSQLite(
    inputs: readonly Values[],
    name: string,
    key: UniqueKeyDefinition,
    fields: readonly TableColumn[],
    batch: number,
    onlyIfChanged: boolean
  ): Promise<UpsertResult<Values>[]> {
    const order = this.insertOrder();
    const keyColumns = this.keyColumns(name);
    const at = keyColumns.map(c => order.indexOf(c));
    const plain = fields.filter(c => !c.encrypted);
    const sealing = fields.filter(c => c.encrypted);
    const expr = key.rows ? undefined : parseExpressionKey(this.def, name, key, keyColumns, 'sqlite');
    const c = this.clauses;
    const s = this.def.statements;
    const statements: OrmStatement[] = [];
    const planned: {
      start: number;
      texts: (string | undefined)[];
      cells: { set: boolean; value?: unknown }[][];
      activeIdx?: number[];
      before?: number;
      groups: { members: number[]; statement: number }[];
      after?: number;
    }[] = [];
    for (let start = 0; start < inputs.length; start += batch) {
      const chunk = inputs.slice(start, start + batch);
      const cells = await Promise.all(
        chunk.map(async input => {
          const sealed = await this.sealed(this.stamped(input), 'upsert');
          return order.map(column => this.insertValue(sealed, column));
        })
      );
      let texts: (string | undefined)[];
      let activeIdx: number[] | undefined;
      let activeCells: { set: boolean; value?: unknown }[][];
      if (expr) {
        texts = chunk.map(() => undefined);
        const keyedIdx: number[] = [];
        const keyedCells: { set: boolean; value?: unknown }[][] = [];
        cells.forEach((row, i) => {
          const kv = at.map(j => row[j]!);
          if (kv.every(cell => cell.set)) {
            keyedIdx.push(i);
            keyedCells.push(kv);
          }
        });
        if (keyedCells.length > 0) {
          const evaluated = await this.#evalExprKeys(expr, keyedCells);
          keyedIdx.forEach((i, ord) => {
            texts[i] = evaluated[ord];
          });
        }
        const seen = new Map<string, number>();
        activeIdx = [];
        activeCells = [];
        keyedIdx.forEach((i, ord) => {
          const text = texts[i];
          if (text === undefined) return;
          const first = seen.get(text);
          if (first !== undefined) {
            throw new Error(`orm: upsertMany of ${this.def.name}: inputs ${start + first} and ${start + i} of one statement hold one ${name}, and an upsert changes a row once`);
          }
          seen.set(text, i);
          activeIdx!.push(i);
          activeCells.push(keyedCells[ord]!);
        });
      } else {
        texts = cells.map(row => keyText(keyColumns, at.map(j => (row[j]!.set ? row[j]!.value : undefined))));
        const seen = new Map<string, number>();
        texts.forEach((text, i) => {
          if (text === undefined) return;
          const first = seen.get(text);
          if (first !== undefined) {
            throw new Error(`orm: upsertMany of ${this.def.name}: inputs ${start + first} and ${start + i} of one statement hold one ${name}, and an upsert changes a row once`);
          }
          seen.set(text, i);
        });
        activeCells = cells.flatMap((row, i) => (texts[i] === undefined ? [] : [at.map(j => row[j]!)]));
      }
      const plan: (typeof planned)[number] = { start, texts, cells, activeIdx, groups: [] };
      if (activeCells.length > 0) {
        plan.before = statements.push(expr ? this.#exprKeysStatement(expr.rowsSQL, expr.colTypes, activeCells, true) : this.keysStatement(name, key, activeCells)) - 1;
      }
      // A statement per set of columns the inputs set, in the order the
      // sets first appear.
      const groups = new Map<string, number[]>();
      cells.forEach((row, i) => {
        const set = row.map(cell => (cell.set ? '1' : '0')).join('');
        const members = groups.get(set);
        if (members) members.push(i);
        else groups.set(set, [i]);
      });
      for (const members of groups.values()) {
        const args: unknown[] = [];
        const { columns, tuples } = this.insertTuples(
          order,
          members.map(i => cells[i]!),
          args
        );
        const sets = plain.map(column => fill(c.setExcluded, column.column, column.column));
        const current = plain.map(column => this.compareAs(column, column.qualified));
        const next = plain.map(column => this.compareAs(column, fill(c.excluded, column.column)));
        const assignments = sets.length === 0 ? [key.keep] : [...sets];
        if (sets.length > 0) {
          this.stamp(assignments, {}, args);
          assignments.push(...fenceBumps(this.def.fences, assignments));
        }
        const where = sets.length === 0 ? this.upsertWhere([], [], true) : this.upsertWhere(current, next, onlyIfChanged);
        let text = fill(s.upsert, columns.join(', '), tuples.join(', '), key.conflict, assignments.join(', '), where);
        if (expr) text += `, CAST((${expr.exprSQL}) AS TEXT) AS _upsert_key`;
        plan.groups.push({ members, statement: statements.push({ text, values: args }) - 1 });
      }
      if (activeCells.length > 0) {
        plan.after = statements.push(expr ? this.#exprKeysStatement(expr.rowsSQL, expr.colTypes, activeCells, true) : this.keysStatement(name, key, activeCells)) - 1;
      }
      planned.push(plan);
    }
    const ran = await runUnit(this.runner, statements);
    const textOf = (raw: Record<string, unknown>): string | undefined => keyText(keyColumns, keyColumns.map(column => raw[columnKey(column.column)] ?? null));
    const deletedAt = this.audit('deletedAt');
    const results: UpsertResult<Values>[] = [];
    for (const plan of planned) {
      const existed = new Set<string>();
      const existedOrd = new Set<number>();
      if (plan.before !== undefined) {
        for (const raw of ran[plan.before]!.rows) {
          if (expr) {
            const ord = Number(raw['_ss_ord']);
            const idx = plan.activeIdx?.[ord];
            if (idx !== undefined) existedOrd.add(idx);
          } else {
            const text = textOf(raw);
            if (text !== undefined) existed.add(text);
          }
        }
      }
      const matched: (UpsertResult<Values> | undefined)[] = plan.cells.map(() => undefined);
      for (const group of plan.groups) {
        const waiting = new Map<string, number>();
        const unkeyed: number[] = [];
        for (const i of group.members) {
          const text = plan.texts[i];
          if (text === undefined) unkeyed.push(i);
          else waiting.set(text, i);
        }
        for (const raw of ran[group.statement]!.rows) {
          const text = expr
            ? raw['_upsert_key'] === null || raw['_upsert_key'] === undefined
              ? undefined
              : String(raw['_upsert_key'])
            : textOf(raw);
          const held = text === undefined ? undefined : waiting.get(text);
          const i = held ?? unkeyed.shift();
          if (i === undefined) throw new Error(`orm: upsertMany of ${this.def.name} wrote a row whose ${name} no input holds`);
          if (held !== undefined) waiting.delete(text!);
          const inserted = expr ? !existedOrd.has(i) : plan.texts[i] === undefined || !existed.has(plan.texts[i]!);
          matched[i] = { row: await this.decode(raw), status: inserted ? 'inserted' : plain.length > 0 ? 'updated' : 'unchanged' };
        }
      }
      // A row no statement returned is one it left as it was, when the
      // update sets no field or only if changed, or a deleted one.
      const left = matched.flatMap((result, i) => (result === undefined ? [i] : []));
      if (left.length > 0) {
        if (!onlyIfChanged && plain.length > 0) throw new NotFoundError(`the ${this.def.name} row that holds the ${name} of input ${plan.start + left[0]!} is deleted`);
        if (expr) {
          const afterByIdx = new Map<number, Record<string, unknown>>();
          for (const raw of plan.after === undefined ? [] : ran[plan.after]!.rows) {
            const ord = Number(raw['_ss_ord']);
            const idx = plan.activeIdx?.[ord];
            if (idx !== undefined) afterByIdx.set(idx, raw);
          }
          for (const i of left) {
            const raw = afterByIdx.get(i);
            if (!raw || (deletedAt && raw[columnKey(deletedAt.column)] !== null && raw[columnKey(deletedAt.column)] !== undefined)) {
              throw new NotFoundError(`the ${this.def.name} row that holds the ${name} of input ${plan.start + i} is deleted`);
            }
            matched[i] = { row: await this.decode(raw), status: 'unchanged' };
          }
        } else {
          const after = new Map<string, Record<string, unknown>>();
          for (const raw of plan.after === undefined ? [] : ran[plan.after]!.rows) {
            const text = textOf(raw);
            if (text !== undefined) after.set(text, raw);
          }
          for (const i of left) {
            const text = plan.texts[i];
            const raw = text === undefined ? undefined : after.get(text);
            if (!raw || (deletedAt && raw[columnKey(deletedAt.column)] !== null && raw[columnKey(deletedAt.column)] !== undefined)) {
              throw new NotFoundError(`the ${this.def.name} row that holds the ${name} of input ${plan.start + i} is deleted`);
            }
            matched[i] = { row: await this.decode(raw), status: 'unchanged' };
          }
        }
      }
      const done = matched as UpsertResult<Values>[];
      if (sealing.length > 0) {
        await this.#resealMany(done, inputs.slice(plan.start, plan.start + plan.cells.length), sealing);
      }
      results.push(...done);
    }
    return results;
  }

  /**
   * The read of the rows that hold the unique key name's value of sealed,
   * an input as its insert binds it, by the key's rows over its columns, or
   * for a key over an expression by its held: what an upsert on SQLite reads
   * before it, in its unit, to say whether it inserted (D182); undefined
   * when the input leaves a column of the key unset, which no row then
   * holds.
   */
  private keyRead(name: string, key: UniqueKeyDefinition, sealed: Values): OrmStatement | undefined {
    const cells = this.keyColumns(name).map(c => this.insertValue(sealed, c));
    if (cells.some(cell => !cell.set)) return undefined;
    if (key.rows) return this.keysStatement(name, key, [cells]);
    if (key.held) {
      const values = cells.map(cell => cell.value);
      let text = key.held;
      const tenant = this.requireTenantForInsert();
      if (tenant) {
        values.push(tenant.tenantId);
        text += this.tenantAndSql(values.length);
      }
      return { text, values };
    }
    return undefined;
  }

  /** The read of the rows that hold the keys of the cells, each a key column's insert cell (UniqueKeyDefinition.rows). */
  private keysStatement(name: string, key: UniqueKeyDefinition, keys: readonly { set: boolean; value?: unknown }[][]): OrmStatement {
    const tenant = this.requireTenantForInsert();
    const includeTenantInTuple = tenant !== undefined && this.keyRowsIncludesTenant(key.rows!);
    const values: unknown[] = [];
    const tuples = keys.map(cells => {
      const placeholders: string[] = [];
      if (includeTenantInTuple) {
        values.push(tenant!.tenantId);
        placeholders.push(fill(this.clauses.placeholder, values.length));
      }
      for (const cell of cells) {
        if (!cell.set) throw new NotFoundError(`no ${this.def.name} row holds an unset ${name}`);
        values.push(cell.value);
        placeholders.push(fill(this.clauses.placeholder, values.length));
      }
      return `(${placeholders.join(', ')})`;
    });
    let text = fill(key.rows!, tuples.join(', '));
    if (tenant !== undefined && !includeTenantInTuple) {
      values.push(tenant.tenantId);
      text += this.tenantAndSql(values.length);
    }
    return { text, values };
  }

  /** Builds a batched VALUES statement for expression-key evaluation or lookup. */
  #exprKeysStatement(template: string, colTypes: readonly string[] | undefined, keys: readonly { set: boolean; value?: unknown }[][], scopeTenant = false): OrmStatement {
    const values: unknown[] = [];
    const tuples = keys.map((cells, ord) => {
      const parts: string[] = [String(ord)];
      cells.forEach((cell, j) => {
        values.push(cell.value);
        const placeholder = fill(this.clauses.placeholder, values.length);
        parts.push(colTypes ? `CAST(${placeholder} AS ${colTypes[j]!})` : placeholder);
      });
      return `(${parts.join(', ')})`;
    });
    let text = fill(template, tuples.join(', '));
    if (scopeTenant && this.def.tenantScoped) {
      const tenant = this.requireTenantForInsert();
      if (tenant) {
        values.push(tenant.tenantId);
        text += this.tenantQualifiedAndSql(values.length);
      }
    }
    return { text, values };
  }

  /** Evaluates an expression key over a batch of inputs, indexed by ordinality. */
  async #evalExprKeys(expr: ParsedExpressionKey, keys: readonly { set: boolean; value?: unknown }[][]): Promise<(string | undefined)[]> {
    const statement = this.#exprKeysStatement(expr.evalSQL, expr.colTypes, keys, false);
    const { rows } = await run(this.runner, statement.text, [...statement.values]);
    const out: (string | undefined)[] = keys.map(() => undefined);
    for (const raw of rows) {
      const ord = Number(raw['_ss_ord']);
      const val = raw['_upsert_key'];
      if (ord >= 0 && ord < out.length && val !== null && val !== undefined) out[ord] = String(val);
    }
    return out;
  }

  /** Reads the rows holding an expression key's values in one batched query, matched by ordinality. */
  async #exprRowsOfKeys(name: string, expr: ParsedExpressionKey, keys: readonly { set: boolean; value?: unknown }[][]): Promise<Values[]> {
    for (const cells of keys) {
      if (cells.some(cell => !cell.set)) throw new NotFoundError(`no ${this.def.name} row holds an unset ${name}`);
    }
    const statement = this.#exprKeysStatement(expr.rowsSQL, expr.colTypes, keys, true);
    const { rows } = await run(this.runner, statement.text, [...statement.values]);
    const byOrd = new Map<number, Record<string, unknown>>();
    for (const raw of rows) byOrd.set(Number(raw['_ss_ord']), raw);
    const deletedAt = this.audit('deletedAt');
    return Promise.all(
      keys.map(async (_, ord) => {
        const raw = byOrd.get(ord);
        if (!raw || (deletedAt && raw[columnKey(deletedAt.column)] !== null && raw[columnKey(deletedAt.column)] !== undefined)) {
          throw new NotFoundError(`the ${this.def.name} row that holds the key ${name} is deleted`);
        }
        return this.decode(raw);
      })
    );
  }

  /**
   * The row that holds the unique key name's value of sealed, an input as
   * its insert binds it, which an upsert left as it was: by rowsOfKeys, or,
   * for a key over an expression, whose columns read no row, by the
   * expression's value over them (held, D105). NotFoundError for a key no
   * live row holds.
   */
  private async heldRow(name: string, key: UniqueKeyDefinition, sealed: Values): Promise<Values> {
    const keyColumns = this.keyColumns(name);
    const cells = keyColumns.map(c => this.insertValue(sealed, c));
    if (key.rows) return (await this.rowsOfKeys(name, key, keyColumns, [cells]))[0]!;
    if (!key.held) throw new Error(`orm: ${this.def.name}'s unique key ${name}, over an expression, has no read of the row that holds it; regenerate the types package`);
    if (cells.some(cell => !cell.set)) throw new NotFoundError(`no ${this.def.name} row holds an unset ${name}`);
    const values = cells.map(cell => cell.value);
    let heldSql = key.held;
    const tenant = this.requireTenantForInsert();
    if (tenant) {
      values.push(tenant.tenantId);
      heldSql += this.tenantAndSql(values.length);
    }
    const { rows } = await run(this.runner, heldSql, values);
    const raw = rows[0];
    const deletedAt = this.audit('deletedAt');
    if (!raw || (deletedAt && raw[columnKey(deletedAt.column)] !== null && raw[columnKey(deletedAt.column)] !== undefined)) {
      throw new NotFoundError(`the ${this.def.name} row that holds the key ${name} is deleted`);
    }
    return this.decode(raw);
  }

  /**
   * The rows that hold the keys of the cells, each a key column's insert
   * cell, in their order, which an upsert left as they were: NotFoundError
   * for a key no live row holds (D89).
   */
  private async rowsOfKeys(name: string, key: UniqueKeyDefinition, keyColumns: readonly TableColumn[], keys: readonly { set: boolean; value?: unknown }[][]): Promise<Values[]> {
    const read = this.keysStatement(name, key, keys);
    const { rows } = await run(this.runner, read.text, [...read.values]);
    const byKey = new Map<string, Record<string, unknown>>();
    for (const raw of rows) {
      const text = keyText(keyColumns, keyColumns.map(column => raw[columnKey(column.column)] ?? null));
      if (text !== undefined) byKey.set(text, raw);
    }
    const deletedAt = this.audit('deletedAt');
    return Promise.all(
      keys.map(async cells => {
        const raw = byKey.get(keyText(keyColumns, cells.map(cell => cell.value))!);
        if (!raw || (deletedAt && raw[columnKey(deletedAt.column)] !== null && raw[columnKey(deletedAt.column)] !== undefined)) {
          throw new NotFoundError(`the ${this.def.name} row that holds the key ${name} is deleted`);
        }
        return this.decode(raw);
      })
    );
  }

  /**
   * result, with each encrypted field of update the row it updated holds
   * another value of set by a second statement, sealed under the row's key,
   * and updated (D89). A row the upsert inserted holds the input's already.
   */
  private async resealed(result: UpsertResult<Values>, update: Values, sealing: readonly TableColumn[]): Promise<UpsertResult<Values>> {
    if (result.status === 'inserted' || sealing.length === 0) return result;
    const change: Values = {};
    for (const column of sealing) {
      const wanted = update[column.name];
      if (wanted === undefined) continue;
      const held = result.row[column.name];
      const same = this.#encryptedEqual(column, held, wanted);
      if (!same) change[column.name] = wanted;
    }
    if (Object.keys(change).length === 0) return result;
    const updatedBy = this.audit('updatedBy');
    if (updatedBy && update[updatedBy.name] !== undefined) change[updatedBy.name] = update[updatedBy.name];
    return { row: await this.updateOne(result.row[this.def.key], change), status: 'updated' };
  }

  /**
   * Applies all changed Encrypted<T> fields across a batch of upsertMany
   * results in one batched UPDATE ... FROM (VALUES ...) statement per chunk,
   * sealing each ciphertext under its own row key, stamping updatedAt and
   * updatedBy, and advancing @fenced columns once per row.
   */
  async #resealMany(matched: UpsertResult<Values>[], chunk: readonly Values[], sealing: readonly TableColumn[]): Promise<void> {
    if (sealing.length === 0) return;
    const keyCol = this.keyColumn();
    interface PendingReseal {
      readonly idx: number;
      readonly encodedKey: unknown;
      readonly keyStr: string;
      readonly values: (string | null)[];
      readonly bidx: (string | null)[];
      readonly set: boolean[];
    }
    const colUsed = sealing.map(() => false);
    const pending: PendingReseal[] = [];
    for (let i = 0; i < matched.length; i++) {
      const result = matched[i]!;
      if (result.status === 'inserted') continue;
      const input = chunk[i]!;
      const id = result.row[this.def.key];
      const values: (string | null)[] = sealing.map(() => null);
      const bidx: (string | null)[] = sealing.map(() => null);
      const set: boolean[] = sealing.map(() => false);
      let rowChanged = false;
      for (let k = 0; k < sealing.length; k++) {
        const column = sealing[k]!;
        const wanted = input[column.name] ?? null;
        const held = result.row[column.name];
        const same = this.#encryptedEqual(column, held, wanted);
        if (same) continue;
        values[k] = wanted === null ? null : await this.seal(column, wanted, id, 'upsert');
        if (column.blindIndexColumn) {
          bidx[k] = wanted === null ? null : this.#blindIndexToken(column, wanted, 'upsert');
        }
        set[k] = true;
        colUsed[k] = true;
        rowChanged = true;
      }
      if (rowChanged) {
        const encodedKey = this.encode(id, keyCol, 'key');
        pending.push({ idx: i, encodedKey, keyStr: String(encodedKey), values, bidx, set });
      }
    }
    if (pending.length === 0) return;
    const activeCols: number[] = [];
    const partial: boolean[] = sealing.map(() => false);
    let paramsPerRow = 1;
    colUsed.forEach((used, k) => {
      if (!used) return;
      activeCols.push(k);
      paramsPerRow++;
      if (sealing[k]!.blindIndexColumn) paramsPerRow++;
      if (pending.some(p => !p.set[k])) {
        partial[k] = true;
        paramsPerRow++;
      }
    });
    const maxParams = this.runner.sqlite?.maxParameters ?? MAX_PARAMETERS;
    const maxRows = Math.max(1, Math.floor((maxParams - 1) / paramsPerRow));
    const vCols: string[] = ['_ss_key'];
    activeCols.forEach((k, colPos) => {
      vCols.push(`_ss_v${colPos}`);
      if (sealing[k]!.blindIndexColumn) vCols.push(`_ss_b${colPos}`);
      if (partial[k]) vCols.push(`_ss_set${colPos}`);
    });
    const sqlite = this.orm.dialect === 'sqlite';
    const s = this.def.statements;
    const live = s.live ?? '';
    for (let start = 0; start < pending.length; start += maxRows) {
      const sub = pending.slice(start, start + maxRows);
      const args: unknown[] = [];
      const tuples = sub.map(p => {
        const parts: string[] = [];
        args.push(p.encodedKey);
        const keyPh = fill(this.clauses.placeholder, args.length);
        if (sqlite) {
          parts.push(keyPh);
        } else {
          const keyType = keyCol.uuid ? 'UUID' : keyCol.numeric ? 'NUMERIC' : typeof p.encodedKey === 'number' || typeof p.encodedKey === 'bigint' ? 'BIGINT' : 'TEXT';
          parts.push(`CAST(${keyPh} AS ${keyType})`);
        }
        for (const k of activeCols) {
          args.push(p.values[k]);
          const valPh = fill(this.clauses.placeholder, args.length);
          parts.push(sqlite ? valPh : `CAST(${valPh} AS TEXT)`);
          if (sealing[k]!.blindIndexColumn) {
            args.push(p.bidx[k]);
            const bidxPh = fill(this.clauses.placeholder, args.length);
            parts.push(sqlite ? bidxPh : `CAST(${bidxPh} AS TEXT)`);
          }
          if (partial[k]) {
            args.push(sqlite ? (p.set[k] ? 1 : 0) : p.set[k]);
            const setPh = fill(this.clauses.placeholder, args.length);
            parts.push(sqlite ? setPh : `CAST(${setPh} AS BOOLEAN)`);
          }
        }
        return `(${parts.join(', ')})`;
      });
      const setClauses: string[] = [];
      activeCols.forEach((k, colPos) => {
        const column = sealing[k]!;
        if (partial[k]) {
          setClauses.push(`${column.column} = CASE WHEN _v._ss_set${colPos} THEN _v._ss_v${colPos} ELSE ${column.qualified} END`);
          if (column.blindIndexColumn) {
            const bidxQual = column.blindIndexQualified ?? column.blindIndexColumn;
            setClauses.push(`${column.blindIndexColumn} = CASE WHEN _v._ss_set${colPos} THEN _v._ss_b${colPos} ELSE ${bidxQual} END`);
          }
        } else {
          setClauses.push(`${column.column} = _v._ss_v${colPos}`);
          if (column.blindIndexColumn) {
            setClauses.push(`${column.blindIndexColumn} = _v._ss_b${colPos}`);
          }
        }
      });
      this.stamp(setClauses, {}, args);
      setClauses.push(...fenceBumps(this.def.fences, setClauses));
      let tenantClause = '';
      const tenant = this.requireTenantForInsert();
      if (tenant) {
        args.push(tenant.tenantId);
        tenantClause = this.tenantQualifiedAndSql(args.length);
      }
      const text = sqlite
        ? `WITH _v(${vCols.join(', ')}) AS (VALUES ${tuples.join(', ')}) UPDATE ${this.def.table} SET ${setClauses.join(', ')} FROM _v WHERE ${keyCol.qualified} = _v._ss_key${live}${tenantClause} RETURNING ${s.columns}`
        : `UPDATE ${this.def.table} SET ${setClauses.join(', ')} FROM (VALUES ${tuples.join(', ')}) AS _v(${vCols.join(', ')}) WHERE ${keyCol.qualified} = _v._ss_key${live}${tenantClause} RETURNING ${s.columns}`;
      const { rows } = await run(this.runner, text, args);
      const byKey = new Map<string, Values>();
      for (const raw of rows) {
        const decoded = await this.decode(raw);
        byKey.set(String(this.encode(decoded[this.def.key], keyCol, 'key')), decoded);
      }
      for (const p of sub) {
        const row = byKey.get(p.keyStr);
        if (!row) throw new NotFoundError(`${this.def.name} ${p.keyStr} not found`);
        matched[p.idx] = { row, status: 'updated' };
      }
    }
  }

  async deleteOne(id: unknown, options: WriteOptions = {}): Promise<void> {
    return this.deleteOneFenced(id, options, this.assertExpectedVersion(options.expectedVersion, 'deleteOne'));
  }

  async deleteOneIfVersion(id: unknown, expectedVersion: number, options: WriteOptions = {}): Promise<void> {
    if (!this.hasVersion()) {
      throw new Error(`orm: ${this.def.name} has no _version column to fence deleteOneIfVersion on`);
    }
    return this.deleteOneFenced(id, options, expectedVersion);
  }

  private async deleteOneFenced(id: unknown, options: WriteOptions = {}, expectedVersion?: number): Promise<void> {
    this.refuseLink('deletes');
    const tenant = this.resolveTenantForReadOrModify();
    refuseExpectedFences(this.def.name, options.expectedFences, expectedVersion !== undefined ? 'deleteOneIfVersion' : 'deleteOne');
    return this.withTenantTransaction(async repo => {
      await (repo.behaviors ? repo.requireTenantReach(id, true) : repo.requireReach(id, true));
      if (repo.behaviors) return repo.atomically(r => r.deleteThroughCore(id, options.preconditions, expectedVersion));
      repo.refusePreconditions(options.preconditions);
      if (!repo.def.softDelete) return repo.hardDeleteOneFenced(id, expectedVersion);
      const user = repo.requireUser();
      const key = repo.encode(id, repo.keyColumn(), 'key');
      const deletedBy = repo.audit('deletedBy');
      const args: unknown[] = deletedBy ? [new Date(), repo.encode(user, deletedBy, 'deletedBy'), key] : [new Date(), key];
      let sql: string;
      if (expectedVersion !== undefined) {
        args.push(expectedVersion);
        sql = repo.def.statements.softDeleteIfVersion ?? `${repo.def.statements.softDelete} AND _version = ${fill(repo.clauses.placeholder, args.length)}`;
      } else {
        sql = repo.def.statements.softDelete;
      }
      if (tenant) {
        args.push(tenant.tenantId);
        sql += repo.tenantAndSql(args.length);
      }
      const { rowCount } = await run(repo.runner, sql, args);
      if (rowCount === 0) {
        if (expectedVersion !== undefined) await repo.versionMiss(id, key, tenant);
        throw new NotFoundError(`${repo.def.name} ${String(id)} not found`);
      }
      repo.wakeSearch(rowCount);
    });
  }

  async deleteMany(filter: Values | null): Promise<number> {
    this.refuseLink('deletes');
    this.resolveTenantForReadOrModify();
    return this.withTenantTransaction(async repo => {
      const s = repo.def.statements;
      if (repo.def.softDelete) {
        const user = repo.requireUser();
        const deletedBy = repo.audit('deletedBy');
        const args: unknown[] = deletedBy ? [new Date(), repo.encode(user, deletedBy, 'deletedBy')] : [new Date()];
        const where = repo.liveWhere(repo.whereOf(repo.conditions(filter, args, args.length, true)), false);
        const { rowCount } = await run(repo.runner, fill(s.softDeleteMany, where), args);
        repo.wakeChanges(rowCount);
        repo.wakeSearch(rowCount);
        return rowCount;
      }
      const args: unknown[] = repo.def.historyActor ? [repo.actor()] : [];
      const where = repo.whereOf(repo.conditions(filter, args, args.length, true));
      const text = (repo.def.historyActor ? repo.orm.historyActorCTE : '') + fill(s.deleteMany, where);
      const { rowCount } = await run(repo.runner, text, args);
      await repo.clearActor();
      repo.wakeChanges(rowCount);
      repo.wakeSearch(rowCount);
      return rowCount;
    });
  }

  async hardDeleteOne(id: unknown): Promise<void> {
    return this.hardDeleteOneFenced(id);
  }

  private async hardDeleteOneFenced(id: unknown, expectedVersion?: number): Promise<void> {
    this.refuseLink('deletes');
    const tenant = this.resolveTenantForReadOrModify();
    return this.withTenantTransaction(async repo => {
      await repo.requireReach(id, true);
      const key = repo.encode(id, repo.keyColumn(), 'key');
      const s = repo.def.statements;
      const args: unknown[] = repo.def.historyActor ? [repo.actor(), key] : [key];
      let stmt: string;
      if (expectedVersion !== undefined) {
        args.push(expectedVersion);
        stmt = s.deleteIfVersion ?? `${s.delete} AND _version = ${fill(repo.clauses.placeholder, args.length)}`;
      } else {
        stmt = s.delete;
      }
      let text = (repo.def.historyActor ? repo.orm.historyActorCTE : '') + stmt;
      if (tenant) {
        args.push(tenant.tenantId);
        text += repo.tenantAndSql(args.length);
      }
      const { rowCount } = await run(repo.runner, text, args);
      await repo.clearActor();
      if (rowCount === 0) {
        if (expectedVersion !== undefined) await repo.versionMiss(id, key, tenant);
        throw new NotFoundError(`${repo.def.name} ${String(id)} not found`);
      }
      repo.wakeChanges(rowCount);
      repo.wakeSearch(rowCount);
    });
  }

  /**
   * Restores the soft-deleted row whose key is id (#1042): its deletedAt and
   * deletedBy cleared, so every read holds it again, and the own fields
   * patch names set by the same statement (#1360), which one that failed on
   * a unique key another live row took could not do in two. It is held to
   * what deleteOne is: the tenant, a row the caller may write (D156), read
   * among the deleted rows, and an acting user; and patch to what updateOne
   * holds it to, a new parent and a change of whom the row is shared with
   * among it. A key that holds no deleted row, a live row's among them, is
   * NotFoundError, as deleteOne's of a row already deleted is.
   */
  async restore(id: unknown, patch: Values = {}, options: WriteOptions = {}): Promise<Values> {
    this.refuseLink('restores');
    if (!this.def.softDelete || this.def.readOnly) {
      throw new Error(`orm: ${this.def.name} keeps no deleted rows of its own, so its repository has no restore`);
    }
    const expectedVersion = this.assertExpectedVersion(options.expectedVersion, 'restore');
    refuseExpectedFences(this.def.name, options.expectedFences, 'restore');
    const tenant = this.resolveTenantForReadOrModify();
    return this.withTenantTransaction(async repo => {
      await (repo.behaviors ? repo.requireTenantReach(id, true, true) : repo.requireReach(id, true, true));
      repo.requireUser();
      await repo.requireChange(id, patch, repo.caller(), true);
      if (repo.behaviors) return repo.atomically(r => r.restoreThroughCore(id, patch, options.preconditions, expectedVersion));
      repo.refusePreconditions(options.preconditions);
      const s = repo.def.statements;
      const deletedAt = repo.audit('deletedAt');
      const deletedBy = repo.audit('deletedBy');
      if (!s.deleted || !deletedAt) throw new Error(`orm: ${repo.def.name}: these types hold no statement for restore: build them again`);
      const args: unknown[] = [];
      const sets = repo.setClauses(await repo.sealedUpdate(patch, id, 'restore'), args, false, undefined, 'restore');
      // A restore that sets nothing leaves the row as its delete found it,
      // so only one with a patch stamps who updated it.
      if (sets.length > 0) repo.stamp(sets, patch, args);
      for (const column of deletedBy ? [deletedAt, deletedBy] : [deletedAt]) sets.push(fill(repo.clauses.setNull, column.column));
      sets.push(...fenceBumps(repo.def.fences, sets));
      const key = repo.encode(id, repo.keyColumn(), 'key');
      args.push(key);
      let sql = fill(s.update, sets.join(', '), args.length);
      if (expectedVersion !== undefined) {
        args.push(expectedVersion);
        sql += s.versionFence ? fill(s.versionFence, args.length) : ` AND _version = ${fill(repo.clauses.placeholder, args.length)}`;
      }
      sql += s.deleted;
      if (tenant) {
        args.push(tenant.tenantId);
        sql += repo.tenantAndSql(args.length);
      }
      const { rows } = await run(repo.runner, sql + s.returning, args);
      if (rows.length === 0) {
        if (expectedVersion !== undefined) await repo.versionMiss(id, key, tenant, s.deleted);
        throw new NotFoundError(`${repo.def.name} ${String(id)} not found among its deleted rows`);
      }
      repo.wakeSearch(1);
      return repo.decode(rows[0]!);
    });
  }

  async mergeInto(input: { readonly from: unknown; readonly into: unknown }): Promise<MergeResult> {
    this.refuseLink('merges');
    this.resolveTenantForReadOrModify();
    const merge = this.def.merge;
    if (!merge) throw new Error(`orm: ${this.def.name} does not implement Mergeable, so its repository has no mergeInto (D147)`);
    this.refuseOnD1('mergeInto');
    const keyColumn = this.keyColumn();
    const from = this.encode(input.from, keyColumn, 'from');
    const into = this.encode(input.into, keyColumn, 'into');
    if (String(from) === String(into)) throw new MergeError('self', `${this.def.name} ${String(input.from)} cannot be merged into itself`);
    const fold = async (repo: TableRepository): Promise<MergeResult> => {
      // A row the caller may not write is not there (D156), and neither is
      // another tenant's (#923): each of the two, as a delete of from and
      // an update of into would ask, before a statement repoints a row of
      // another table. repo is this repository in the merge's transaction,
      // with its viewer and its peers.
      await repo.requireTenantReach(input.from, true);
      await repo.requireTenantReach(input.into, true);
      // The merge stamps a row deleted, which records who deleted it.
      if (merge.requiresUser) repo.requireUser();
      const runner = repo.runner;
      // Both rows, locked in key order, so two merges of one pair wait for one another.
      const locked = await run(runner, merge.lock, [from, into]);
      const found = locked.rows.map(row => {
        const v = Object.values(row as Record<string, unknown>)[0];
        return v === true || v === 1;
      });
      if (!found.includes(true)) throw new NotFoundError(`${this.def.name} ${String(input.from)} not found`);
      if (!found.includes(false)) throw new NotFoundError(`${this.def.name} ${String(input.into)} not found`);
      // Every row a step would repoint or delete is one the caller may
      // write (D156), read with both rows locked: one the caller may not
      // write refuses the merge, naming its table, before a statement writes.
      for (const step of merge.steps) {
        if (step.reach === undefined) continue;
        // The conditions are written by the repository of the step's
        // table, which keeps to the same caller; the read runs here.
        const held = repo.peerOfType(step.reach.type);
        const values: unknown[] = step.reach.into ? [from, into] : [from];
        const conditions = held.accessConditions(values, values.length, true);
        if (conditions.length === 0) continue;
        const writable = fill(this.group, conditions.join(this.clauses.and));
        const { rows } = await run(runner, `${step.reach.rows} AND NOT COALESCE(${writable}, FALSE) LIMIT 1`, values);
        if (rows.length > 0) {
          throw new MergeError('out_of_reach', `${this.def.name} ${String(input.from)} cannot be merged away: ${step.reach.type} holds a row that references it, which the caller may not write`);
        }
      }
      // The fields a link holds equal on both rows stay equal: read with
      // both rows locked, before a statement writes.
      for (const part of merge.parts ?? []) {
        if ((await run(runner, part.parted, [from, into])).rows.length > 0) {
          throw new MergeError('parted', `${this.def.name} ${String(input.from)} cannot be merged into ${String(input.into)}: ${part.why}`);
        }
      }
      if (merge.defer !== undefined) await run(runner, merge.defer, []);
      const args = (statement: MergeStatement): unknown[] => {
        if (statement.actor === undefined) return [from, into];
        if (repo.user === undefined) return [from, into, null];
        return [from, into, statement.actor === 'uuid' ? uuidToDb(repo.user) : repo.user];
      };
      const repointed: Record<string, number> = {};
      const deleted: Record<string, number> = {};
      // A row a step deletes of a @versioned table leaves a tombstone, which records the acting user.
      if (merge.historyActor) {
        await run(runner, `${this.orm.historyActorCTE}SELECT _history_actor FROM history_actor`, [repo.user === undefined ? null : uuidToDb(repo.user)]);
      }
      for (const step of merge.steps) {
        if (step.selfReference !== undefined && (await run(runner, step.selfReference, [from, into])).rows.length > 0) {
          throw new MergeError(
            'self_reference',
            `${this.def.name} ${String(input.into)} sits under ${String(input.from)} through ${step.field}, and would sit under itself: point it elsewhere first`
          );
        }
        for (const before of step.before ?? []) await run(runner, before.sql, args(before));
        if (step.documents !== undefined) {
          const written = await repo.peerOfType(step.documents.type).repointDocuments(step.documents, from, into);
          if (written > 0) repointed[step.source] = (repointed[step.source] ?? 0) + written;
        }
        for (const collision of step.collisions ?? []) {
          const { rowCount } = await run(runner, collision.sql, args(collision));
          if (rowCount > 0) deleted[step.source] = (deleted[step.source] ?? 0) + rowCount;
        }
        if (step.repoint.sql !== '') {
          const { rowCount } = await run(runner, step.repoint.sql, args(step.repoint));
          if (rowCount > 0) repointed[step.source] = (repointed[step.source] ?? 0) + rowCount;
        }
      }
      if (merge.historyActor) await run(runner, this.orm.clearHistoryActor, []);
      if (merge.settle !== undefined) await run(runner, merge.settle, []);
      await repo.deleteOne(input.from);
      return { repointed, deleted };
    };
    const wakeMerged = (result: MergeResult): void => {
      const woken = new Set<string>();
      for (const source of new Set([...Object.keys(result.repointed), ...Object.keys(result.deleted)])) {
        if ((result.repointed[source] ?? 0) <= 0 && (result.deleted[source] ?? 0) <= 0) continue;
        const peer = Object.values(this.orm.tables).find(t => t.name === source);
        const queue = peer?.searchable?.queue ?? peer?.searchQueue;
        if (queue === undefined || woken.has(queue)) continue;
        woken.add(queue);
        wakeAfterEnqueue(queueWakeKey(this.orm.database, queue));
      }
    };
    if (!this.runner.inTransaction) {
      const result = await this.atomically(fold);
      wakeMerged(result);
      return result;
    }
    // In a caller's transaction, a savepoint: a merge that is refused or
    // fails writes nothing there either, and leaves the transaction usable.
    await run(this.runner, 'SAVEPOINT merge_into', []);
    // What the merge's commands leave the behaviors' queues is the
    // savepoint's: kept when it is released, dropped when it is rolled back.
    const wakes = this.runner.wakes;
    const signals = this.runner.signals;
    wakes?.begin();
    signals?.begin();
    let released = false;
    try {
      const result = await fold(this);
      await run(this.runner, 'RELEASE SAVEPOINT merge_into', []);
      wakes?.release();
      signals?.release();
      released = true;
      wakeMerged(result);
      return result;
    } catch (error) {
      if (!released) {
        wakes?.discard();
        signals?.discard();
      }
      await run(this.runner, 'ROLLBACK TO SAVEPOINT merge_into', []);
      await run(this.runner, 'RELEASE SAVEPOINT merge_into', []);
      throw error;
    }
  }

  /** Runs a merge's operation on each of this table's rows whose documents name the row merged away (MergeStep.documents), as the merge's caller, and resolves to how many it wrote. */
  private async repointDocuments(documents: NonNullable<MergeStep['documents']>, from: unknown, into: unknown): Promise<number> {
    const { rows } = await run(this.runner, documents.rows, [from]);
    const params = { table: documents.table, from: String(from), into: String(into) };
    let written = 0;
    for (const row of rows) {
      const key = this.wireKey(Object.values(row as Record<string, unknown>)[0]);
      const action = { kind: 'operation' as const, key, useId: documents.use, operation: documents.operation, params };
      try {
        const { result } = await execute(this.rulesHost(), this.def.name, { caller: this.caller(), now: Date.now(), action }, this.operationStamps());
        if ((result as { readonly changed?: boolean }).changed) written++;
      } catch (error) {
        // A row whose rules refuse the operation keeps its documents, and
        // refuses no merge.
        if (!(error instanceof RulesRefusal) || error.refusal.code === 'busy') throw error;
      }
    }
    return written;
  }

  // ---- @versioned history readers (D17, D32, D79) ----

  private requireHistory(method: string): TableHistoryDefinition {
    if (!this.def.history) {
      throw new Error(`orm: ${this.def.name} is not @versioned, so its repository has no ${method}`);
    }
    return this.def.history;
  }

  private historyColumns(select?: readonly string[]): readonly TableColumn[] {
    let cols = this.def.columns;
    if (select !== undefined) {
      if (select.length === 0) {
        throw new Error(`orm: getVersions of ${this.def.name} selects no field`);
      }
      const allowed = new Set(select);
      const known = new Set(cols.map(c => c.name));
      for (const name of allowed) {
        if (!known.has(name)) {
          throw new Error(`orm: getVersions of ${this.def.name} selects unknown field ${name}`);
        }
      }
      cols = cols.filter(c => allowed.has(c.name));
    }
    return cols.map(c => (c.jsonText ? { ...c, json: true, jsonText: false } : c));
  }

  private async decodeHistoryImage(raw: unknown, select?: readonly string[]): Promise<Values> {
    let image: unknown = raw;
    if (typeof image === 'string') {
      image = JSON.parse(image);
    }
    if (typeof image !== 'object' || image === null || Array.isArray(image)) {
      throw new Error(`orm: history image of ${this.def.name} is not a JSON object`);
    }
    const cols = this.historyColumns(select);
    const record = image as Record<string, unknown>;
    const decoded = decodeRow<Values>(record, cols);
    if (cols.some(c => c.encrypted)) {
      const hadKey = this.def.key in decoded;
      if (!hadKey) {
        const keyCol = this.keyColumn();
        const keySql = columnKey(keyCol.column);
        if (keySql in record) {
          decoded[this.def.key] = decodeValue(record[keySql], keyCol);
        }
      }
      const opened = await this.open(decoded);
      if (!hadKey) delete opened[this.def.key];
      return opened;
    }
    return decoded;
  }

  private historyTimestamp(ts: Date | string, method: string): Date {
    const date = ts instanceof Date ? ts : new Date(ts);
    if (Number.isNaN(date.getTime())) {
      throw new Error(`orm: ${method} of ${this.def.name} received an invalid timestamp`);
    }
    return date;
  }

  private historyLimitOffset(options?: HistoryOptions): string {
    const limit = options?.limit !== undefined && options.limit > 0 ? Math.trunc(options.limit) : this.orm.defaultLimit;
    const offset = options?.offset !== undefined && options.offset > 0 ? Math.trunc(options.offset) : 0;
    let clause = fill(this.clauses.limit, limit);
    if (offset > 0) clause += fill(this.clauses.offset, offset);
    return clause;
  }

  private parseHistoryRecordedAt(raw: unknown): Date {
    if (raw instanceof Date) return raw;
    const d = new Date(String(raw));
    if (Number.isNaN(d.getTime())) {
      throw new Error(`orm: history recorded_at of ${this.def.name} is not a valid timestamp: ${String(raw)}`);
    }
    return d;
  }

  async getVersion(id: unknown, version: number): Promise<Values> {
    const h = this.requireHistory('getVersion');
    const tenant = this.resolveTenantForReadOrModify();
    return this.withTenantTransaction(async repo => {
      await repo.requireReach(id, false, true);
      const keyCol = repo.keyColumn();
      const args: unknown[] = [repo.encode(id, keyCol, 'key'), version];
      let sql = `SELECT ${h.data} FROM ${h.table} WHERE ${keyCol.column} = ${fill(repo.clauses.placeholder, 1)} AND _version = ${fill(repo.clauses.placeholder, 2)} AND ${h.operation} <> 'DELETE'`;
      if (tenant) {
        args.push(tenant.tenantId);
        sql += repo.tenantAndSql(args.length);
      }
      const { rows } = await run(repo.runner, sql, args);
      if (rows.length === 0) {
        throw new NotFoundError(`${repo.def.name} ${String(id)} version ${version} not found`);
      }
      return repo.decodeHistoryImage(rows[0]![columnKey(h.data)]);
    });
  }

  async getVersions(keys: readonly VersionKey<unknown>[], options?: { readonly select?: readonly string[] }): Promise<(Values | null)[]> {
    const h = this.requireHistory('getVersions');
    // Validate select upfront even for an empty keys list (matching Go's GetVersionsWithFields).
    if (options?.select !== undefined) {
      this.historyColumns(options.select);
    }
    const tenant = this.resolveTenantForReadOrModify();
    return this.withTenantTransaction(async repo => {
      const out: (Values | null)[] = new Array<Values | null>(keys.length).fill(null);
      if (keys.length === 0) return out;
      const keyCol = repo.keyColumn();
      const accessHeld = repo.linkAlone || (repo.def.audience !== undefined && repo.accessConditions([], 0, false).length > 0);
      const reachCache = new Map<string, boolean>();
      const reachable: { readonly idx: number; readonly encodedKey: unknown; readonly version: number }[] = [];
      for (let i = 0; i < keys.length; i++) {
        const k = keys[i]!;
        const encodedKey = repo.encode(k.id, keyCol, 'key');
        if (accessHeld) {
          const cacheKey = String(encodedKey);
          let allowed = reachCache.get(cacheKey);
          if (allowed === undefined) {
            try {
              await repo.requireReach(k.id, false, true);
              allowed = true;
            } catch (error) {
              if (error instanceof NotFoundError) {
                allowed = false;
              } else {
                throw error;
              }
            }
            reachCache.set(cacheKey, allowed);
          }
          if (!allowed) continue;
        }
        reachable.push({ idx: i, encodedKey, version: k.version });
      }
      if (reachable.length === 0) return out;

      const dataKey = columnKey(h.data);
      const tenantColQuoted = repo.def.statements.tenantColumn ? `"${repo.def.statements.tenantColumn}"` : '"tenant_id"';
      if (repo.orm.dialect !== 'sqlite' && h.keySqlType) {
        const args: unknown[] = [
          reachable.map(r => r.encodedKey),
          reachable.map(r => r.version),
        ];
        let sql = `SELECT k.position, h.${h.data} FROM unnest($1::${h.keySqlType}[], $2::BIGINT[]) WITH ORDINALITY AS k(key_value, key_version, position) JOIN ${h.table} h ON h.${keyCol.column} = k.key_value AND h._version = k.key_version WHERE h.${h.operation} <> 'DELETE'`;
        if (tenant) {
          args.push(tenant.tenantId);
          sql += ` AND h.${tenantColQuoted} = $${args.length}`;
        }
        const { rows } = await run(repo.runner, sql, args);
        for (const row of rows) {
          const pos = Number(row.position);
          const entry = reachable[pos - 1];
          if (entry !== undefined) {
            out[entry.idx] = await repo.decodeHistoryImage(row[dataKey], options?.select);
          }
        }
        return out;
      }

      const maxParams = repo.runner.sqlite?.maxParameters ?? MAX_PARAMETERS;
      const batch = Math.max(1, Math.floor((maxParams - 1) / 3));
      for (let start = 0; start < reachable.length; start += batch) {
        const chunk = reachable.slice(start, start + batch);
        const args: unknown[] = [];
        const tuples: string[] = [];
        for (let i = 0; i < chunk.length; i++) {
          const entry = chunk[i]!;
          const p1 = fill(repo.clauses.placeholder, args.length + 1);
          const p2 = fill(repo.clauses.placeholder, args.length + 2);
          const p3 = fill(repo.clauses.placeholder, args.length + 3);
          args.push(entry.encodedKey, entry.version, start + i + 1);
          tuples.push(`(${p1}, ${p2}, ${p3})`);
        }
        let sql = `WITH k(key_value, key_version, position) AS (VALUES ${tuples.join(', ')}) SELECT k.position, h.${h.data} FROM k JOIN ${h.table} h ON h.${keyCol.column} = k.key_value AND h._version = k.key_version WHERE h.${h.operation} <> 'DELETE'`;
        if (tenant) {
          args.push(tenant.tenantId);
          sql += ` AND h.${tenantColQuoted} = ${fill(repo.clauses.placeholder, args.length)}`;
        }
        const { rows } = await run(repo.runner, sql, args);
        for (const row of rows) {
          const pos = Number(row.position);
          const entry = reachable[pos - 1];
          if (entry !== undefined) {
            out[entry.idx] = await repo.decodeHistoryImage(row[dataKey], options?.select);
          }
        }
      }
      return out;
    });
  }

  async listVersions(id: unknown, options?: HistoryOptions): Promise<HistoryRecord<Values>[]> {
    const h = this.requireHistory('listVersions');
    const tenant = this.resolveTenantForReadOrModify();
    return this.withTenantTransaction(async repo => {
      await repo.requireReach(id, false, true);
      const keyCol = repo.keyColumn();
      const args: unknown[] = [repo.encode(id, keyCol, 'key')];
      let sql = `SELECT _version, ${h.operation}, ${h.recordedAt}, ${h.data} FROM ${h.table} WHERE ${keyCol.column} = ${fill(repo.clauses.placeholder, 1)}`;
      if (tenant) {
        args.push(tenant.tenantId);
        sql += repo.tenantAndSql(args.length);
      }
      sql += ` ORDER BY _version ASC${repo.historyLimitOffset(options)}`;
      const { rows } = await run(repo.runner, sql, args);
      const opKey = columnKey(h.operation);
      const recKey = columnKey(h.recordedAt);
      const dataKey = columnKey(h.data);
      const records: HistoryRecord<Values>[] = [];
      for (const row of rows) {
        records.push({
          version: Number(row._version),
          operation: String(row[opKey]),
          recordedAt: repo.parseHistoryRecordedAt(row[recKey]),
          value: await repo.decodeHistoryImage(row[dataKey]),
        });
      }
      return records;
    });
  }

  async getAsOf(id: unknown, ts: Date | string): Promise<Values> {
    const h = this.requireHistory('getAsOf');
    const tsDate = this.historyTimestamp(ts, 'getAsOf');
    const tenant = this.resolveTenantForReadOrModify();
    return this.withTenantTransaction(async repo => {
      await repo.requireReach(id, false, true);
      const keyCol = repo.keyColumn();
      const args: unknown[] = [repo.encode(id, keyCol, 'key'), tsDate];
      let tenantClause = '';
      if (tenant) {
        args.push(tenant.tenantId);
        tenantClause = repo.tenantAndSql(args.length);
      }
      const deletedCond =
        h.deletedAt !== undefined
          ? repo.orm.dialect === 'sqlite'
            ? ` AND json_extract(${h.data}, '$.${h.deletedAt}') IS NULL`
            : ` AND (${h.data}->>'${h.deletedAt}') IS NULL`
          : '';
      const sql = `SELECT ${h.data} FROM (SELECT ${h.operation}, ${h.data} FROM ${h.table} WHERE ${keyCol.column} = ${fill(repo.clauses.placeholder, 1)} AND ${h.recordedAt} <= ${fill(repo.clauses.placeholder, 2)}${tenantClause} ORDER BY ${h.recordedAt} DESC, _version DESC LIMIT 1) latest WHERE ${h.operation} <> 'DELETE'${deletedCond}`;
      const { rows } = await run(repo.runner, sql, args);
      if (rows.length === 0) {
        throw new NotFoundError(`${repo.def.name} ${String(id)} not found at ${tsDate.toISOString()}`);
      }
      return repo.decodeHistoryImage(rows[0]![columnKey(h.data)]);
    });
  }

  async listAsOfBy(relationField: string, relationId: unknown, ts: Date | string, options?: HistoryOptions): Promise<HistoryRecord<Values>[]> {
    const h = this.requireHistory('listAsOfBy');
    const col = this.def.columns.find(c => c.name === relationField || c.field === relationField);
    if (!col) {
      throw new Error(`orm: listAsOfBy of ${this.def.name}: unknown field ${relationField}`);
    }
    const tsDate = this.historyTimestamp(ts, 'listAsOfBy');
    const tenant = this.resolveTenantForReadOrModify();
    return this.withTenantTransaction(async repo => {
      if (repo.linkAlone || (repo.def.audience !== undefined && repo.accessConditions([], 0, false).length > 0)) {
        throw new Error(
          `orm: listAsOfBy(${relationField}) of ${repo.def.name}: the table's rows keep to the operation's caller (D156), and the history of rows by ${relationField} is read as the system actor alone so far (D180)`
        );
      }
      const keyCol = repo.keyColumn();
      const encodedRel = String(repo.encode(relationId, col, relationField));
      const args: unknown[] = [tsDate, encodedRel];
      let tenantClause = '';
      if (tenant) {
        args.push(tenant.tenantId);
        tenantClause = repo.tenantAndSql(args.length);
      }
      const sqlite = repo.orm.dialect === 'sqlite';
      const deletedCond =
        h.deletedAt !== undefined
          ? sqlite
            ? ` AND json_extract(${h.data}, '$.${h.deletedAt}') IS NULL`
            : ` AND (${h.data}->>'${h.deletedAt}') IS NULL`
          : '';
      const relSqlCol = columnKey(col.column);
      const relExtract = sqlite ? `json_extract(${h.data}, '$.${relSqlCol}')` : `(${h.data}->>'${relSqlCol}')`;
      const sql = `WITH latest AS (SELECT _version, ${h.operation}, ${h.recordedAt}, ${h.data}, ROW_NUMBER() OVER (PARTITION BY ${keyCol.column} ORDER BY ${h.recordedAt} DESC, _version DESC) AS rn FROM ${h.table} WHERE ${h.recordedAt} <= ${fill(repo.clauses.placeholder, 1)}${tenantClause}) SELECT _version, ${h.operation}, ${h.recordedAt}, ${h.data} FROM latest WHERE rn = 1 AND ${h.operation} <> 'DELETE'${deletedCond} AND ${relExtract} = ${fill(repo.clauses.placeholder, 2)} ORDER BY ${h.recordedAt} ASC, _version ASC${repo.historyLimitOffset(options)}`;
      const { rows } = await run(repo.runner, sql, args);
      const opKey = columnKey(h.operation);
      const recKey = columnKey(h.recordedAt);
      const dataKey = columnKey(h.data);
      const records: HistoryRecord<Values>[] = [];
      for (const row of rows) {
        records.push({
          version: Number(row._version),
          operation: String(row[opKey]),
          recordedAt: repo.parseHistoryRecordedAt(row[recKey]),
          value: await repo.decodeHistoryImage(row[dataKey]),
        });
      }
      return records;
    });
  }

  async pruneHistory(retentionDays: number, chunkRows = 0): Promise<number> {
    const h = this.requireHistory('pruneHistory');
    if (this.orm.dialect === 'sqlite') {
      throw new Error(`orm: pruneHistory of ${this.def.name} is Postgres-only; SQLite has no history prune function`);
    }
    if (!h.pruneFunction) {
      throw new Error(`orm: ${this.def.name} has no retentionDays configured, so pruneHistory is unavailable`);
    }
    if (!Number.isInteger(retentionDays) || retentionDays < 0) {
      throw new Error(`orm: pruneHistory of ${this.def.name} retentionDays must be a non-negative integer`);
    }
    if (!Number.isInteger(chunkRows) || chunkRows < 0) {
      throw new Error(`orm: pruneHistory of ${this.def.name} chunkRows must be a non-negative integer`);
    }
    const maxRows = chunkRows > 0 ? chunkRows : null;
    const query = `SELECT ${h.pruneFunction}($1, $2) AS deleted`;
    let total = 0;
    for (;;) {
      const deleted = await this.withTenantTransaction(async repo => {
        const { rows } = await run(repo.runner, query, [retentionDays, maxRows]);
        return rows.length > 0 ? Number(rows[0]!.deleted ?? Object.values(rows[0]!)[0] ?? 0) : 0;
      });
      total += deleted;
      if (chunkRows <= 0 || deleted < chunkRows || deleted === 0) {
        return total;
      }
    }
  }

  // ---- Behaviors (D103) ----

  /**
   * The host the behaviors' core runs on: this repository's transaction,
   * with the ORM's types; on SQLite and D1 the rules module's SQLite store
   * over the pool's database (D103, D182), whose batch is a savepoint of a
   * transaction open on a file and D1's one atomic unit. A version graph's
   * member a ref block names is read as its root is (#1037): the host's
   * reaches asks the root's repository, on this runner and as this
   * repository's caller, whether its reads reach the root (D156), and
   * answers no for a root the ORM has no repository of.
   */
  private rulesHost(): RulesHost {
    if (!this.rules || !this.orm.rules) {
      throw new Error(`orm: ${this.def.name} composes behaviors (D103), and the ORM was opened with no core for them; createOrm passes @superschematic/rules's (withRulesCore)`);
    }
    const reaches = async (type: string, key: string): Promise<boolean> => {
      const root = Object.values(this.peers).find(repository => repository.def.name === type);
      return root !== undefined && root.reachesRow(key, false);
    };
    const tenantTables = new Set<string>(this.orm.rules.tenantTables ?? []);
    for (const def of Object.values(this.orm.tables)) {
      if (def.tenantScoped) tenantTables.add(columnKey(def.table));
    }
    // What the core writes is refused by the same checks as a repository's
    // own statement.
    const named = (store: RulesStore): RulesStore => ({
      ...store,
      apply: async statements => {
        try {
          return await store.apply(statements);
        } catch (error) {
          throw refusedWrite(this.orm, error);
        }
      },
    });
    const wrapTenant = (base: RulesStore) =>
      tenantTables.size === 0
        ? named(base)
        : tenantRulesStore(named(base), tenantTables, () => {
            const scope = effectiveTenantOf(this.boundTenant, this.systemBypass);
            return { tenantId: scope.tenant?.tenantId, bypass: scope.bypass };
          });
    // What the caller reads of a type, and what it may write of one: the
    // rows a delete or a restore of its takes along (#1360).
    const filter =
      (write: boolean) =>
      (type: string, args: unknown[], offset: number): readonly string[] => {
        const peer = Object.values(this.peers).find(p => p.def.name === type) ?? (this.def.name === type ? this : undefined);
        return peer ? peer.accessConditions(args, offset, write) : [];
      };
    const readFilter = filter(false);
    const writeFilter = filter(true);
    // What a command leaves the behaviors' queues and signals is collected in
    // the transaction it runs in, and reported once that has committed (#1095, #697).
    const wakes = this.runner.wakes;
    const signals = this.runner.signals;
    // The host's evaluator settles the sources a command leaves stale, in
    // the command's transaction (#1314).
    const formulas = this.runner.formulas;
    const onSignals = signals
      ? (emitted: readonly { readonly row: { readonly type: string; readonly key?: string | null }; readonly useId: string; readonly name: string; readonly data: unknown }[]) => {
          const layoutTypes = this.orm.rules?.types;
          const mapped: BehaviorSignal[] = emitted.map(sig => ({
            table: layoutTypes?.[sig.row.type]?.table ?? sig.row.type,
            key: this.signalKey(sig.row.type, sig.row.key),
            useId: sig.useId,
            name: sig.name,
            data: sig.data,
            ...(sig.name === 'presence' || sig.name === 'typing' || sig.name === 'viewing' ? { ephemeral: true } : {}),
          }));
          signals.add(mapped);
        }
      : undefined;
    if (this.orm.dialect === 'sqlite') {
      const sqlite = this.runner.sqlite;
      if (sqlite === undefined) throw new Error(`orm: ${this.def.name} composes behaviors (D103), and the repositories on SQLite run over no SqlDatabase; open them with sqliteOrm`);
      // On D1 a worker drains at a Cron Trigger's firings, and a command's
      // deadline due before the next one, its events and its writes wake
      // it as on Postgres (D151, #702); a process with no waker, a server
      // over a SQLite file, sends nothing.
      const lookup = this.runner.permissionsLookup;
      return {
        core: this.rules,
        layout: this.orm.rules,
        store: wrapTenant(sqliteRulesStore(sqlite.db)),
        reaches,
        readFilter,
        writeFilter,
        ...(lookup ? { permissionsLookup: lookup } : {}),
        ...(formulas ? { formulas } : {}),
        ...(wakes ? { onQueued: messages => wakes.add(messages) } : {}),
        ...(onSignals ? { onSignals } : {}),
      };
    }
    const queryable = this.runner.queryable;
    const permissionsLookup = this.runner.permissionsLookup;
    return {
      core: this.rules,
      layout: this.orm.rules,
      store: wrapTenant(postgresRulesStore({ query: config => queryable.query(this.runner.types === undefined ? config : { ...config, types: this.runner.types }) })),
      reaches,
      readFilter,
      writeFilter,
      ...(permissionsLookup ? { permissionsLookup } : {}),
      ...(formulas ? { formulas } : {}),
      ...(wakes ? { onQueued: messages => wakes.add(messages) } : {}),
      ...(onSignals ? { onSignals } : {}),
    };
  }

  /** The caller a behavior's command runs as, and an import is held to (#1044): the ORM's behavior caller (withBehaviorCaller), else the acting user, holding no permissions. */
  private caller(): CoreCaller {
    return this.behaviorCaller ?? { subject: this.user ?? '', permissions: [] };
  }

  /**
   * Throws for preconditions given to a write of a table that composes no
   * behaviors (D104): nothing would check them, and a write never drops
   * what its caller asserts. None, or an empty set, passes.
   */
  private refusePreconditions(preconditions: Readonly<Record<string, unknown>> | undefined): void {
    if (preconditions !== undefined && preconditions !== null && Object.keys(preconditions).length > 0) {
      throw new Error(`orm: preconditions are a behavior table's (D104): ${this.def.name} composes none`);
    }
  }

  /** The column of the table a layout column names, by its unquoted name. */
  private columnNamed(column: string): TableColumn | undefined {
    return this.def.columns.find(c => columnKey(c.column) === column);
  }

  /** The columns the table's behaviors own, by unquoted name. */
  private ownedColumns(): ReadonlySet<string> {
    return new Set((this.behaviors?.uses ?? []).flatMap(use => use.fields.map(field => field.column)));
  }

  /**
   * The own fields of input as the core reads them, by the layout's field
   * names, as the adapter reads a row's: each own column's member, an
   * encrypted one left out and a timestamp as epoch milliseconds, and each
   * owned field input names, which the core refuses (rule owned). ID-list
   * delta objects are skipped here and forwarded via coreListOps instead.
   */
  private coreOwn(input: Values): Values {
    const own: Values = {};
    const behaviors = this.behaviors!;
    const take = (column: RulesColumn): void => {
      const member = this.columnNamed(column.column);
      if (!member || member.encrypted) return;
      const value = input[member.name];
      if (value === undefined) return;
      if (isListUpdateValue(member, value)) return;
      own[column.field] = column.convert === 'epochMillis' && value !== null ? (value instanceof Date ? value.getTime() : Date.parse(String(value))) : value;
    };
    for (const column of behaviors.own) take(column);
    for (const use of behaviors.uses) for (const field of use.fields) take(field);
    return own;
  }

  /**
   * The ID-list delta updates of an update as the behaviors' core reads them
   * (RuleListOp, #814), by the layout's field names, with UUIDs normalized to
   * the canonical form the adapter's fromColumn produces. Refuses delta objects
   * on non-ID-list columns.
   */
  private coreListOps(update: Values): Record<string, RuleListOp> {
    const listOps: Record<string, RuleListOp> = {};
    const behaviors = this.behaviors!;
    const rulesByCol = new Map<string, RulesColumn>();
    for (const column of behaviors.own) rulesByCol.set(column.column, column);
    for (const use of behaviors.uses) for (const field of use.fields) rulesByCol.set(field.column, field);
    for (const column of this.def.columns) {
      if (column.key || column.audit || column.internal) continue;
      if (!(column.name in update)) continue;
      const value = update[column.name];
      if (value === undefined || !isListUpdateValue(column, value)) continue;
      this.refuseMembersId(column, value);
      const op = normalizeListOp(this.def.name, column, value);
      const rulesCol = rulesByCol.get(columnKey(column.column));
      const field = rulesCol?.field ?? column.field;
      const useWire = rulesCol === undefined || rulesCol.type === 'Identity.UUID' || rulesCol.type === 'Identity.UserID';
      const add = useWire ? op.addWire : op.addDb;
      const remove = useWire ? op.removeWire : op.removeDb;
      listOps[field] = {
        ...(add.length > 0 ? { add } : {}),
        ...(remove.length > 0 ? { remove } : {}),
        ...(op.max !== undefined ? { max: op.max } : {}),
      };
    }
    return listOps;
  }

  /** A create's own columns as the insert binds them, by unquoted column: every column createOne writes but the key, which the command names, and the owned columns, which the core sets. */
  private createColumns(input: Values): Values {
    const tenant = this.requireTenantForInsert();
    const owned = this.ownedColumns();
    const out: Values = {};
    for (const column of this.def.columns) {
      if (column.key || !this.insertable(column) || owned.has(columnKey(column.column))) continue;
      const v = this.insertValue(input, column);
      if (v.set) out[columnKey(column.column)] = v.value;
    }
    if (tenant) {
      out[this.tenantColumnRaw()] = tenant.tenantId;
    }
    return out;
  }

  /** An update's own columns as its set binds them, by unquoted column, with updatedBy, as updateOne writes them (updatedAt is nowColumns'); an owned column is left to the core, which refuses it, and ID-list deltas are skipped so options.ownColumns never overwrites write.own. */
  private updateColumns(update: Values): Values {
    const owned = this.ownedColumns();
    const out: Values = {};
    for (const column of this.def.columns) {
      if (column.key || column.audit || column.internal || owned.has(columnKey(column.column))) continue;
      const value = update[column.name];
      if (value === undefined) continue;
      if (isListUpdateValue(column, value)) continue;
      if (value === null && !jsonNull(column)) {
        if (column.required) throw new Error(`orm: update ${this.def.name}: ${column.name} cannot be null`);
        out[columnKey(column.column)] = null;
        continue;
      }
      out[columnKey(column.column)] = this.encode(value, column, 'update');
    }
    const updatedBy = this.audit('updatedBy');
    if (updatedBy) {
      const by = update[updatedBy.name] ?? this.user;
      if (by !== undefined && by !== null) out[columnKey(updatedBy.column)] = this.encode(by, updatedBy, 'updatedBy');
      else if (this.orm.requireUpdatedBy) throw new NoUserError();
    }
    return out;
  }

  /** The stamps an operation's write of the row binds: updatedBy when the ORM acts as a user (updatedAt is nowColumns'). */
  private operationColumns(): Values {
    const out: Values = {};
    const updatedBy = this.audit('updatedBy');
    if (updatedBy && this.user !== undefined) out[columnKey(updatedBy.column)] = this.encode(this.user, updatedBy, 'updatedBy');
    return out;
  }

  /**
   * The audit columns of a row an operation makes (Tree's copy, #1360), as
   * createOne stamps them: createdBy and updatedBy, when the ORM acts as a
   * user. With none a required one is left out, which the database refuses.
   */
  private createdColumns(): Values {
    const out: Values = {};
    for (const field of ['createdBy', 'updatedBy'] as const) {
      const column = this.audit(field);
      if (column && this.user !== undefined) out[columnKey(column.column)] = this.encode(this.user, column, field);
    }
    return out;
  }

  /** What an operation, a deadline and a change stamp: the row they write, and each row of the table they make. */
  private operationStamps(): Pick<ExecuteOptions, 'ownColumns' | 'nowColumns' | 'createdColumns'> {
    return { ownColumns: this.operationColumns(), nowColumns: this.nowColumns(), createdColumns: this.createdColumns() };
  }

  /** The columns the core's write of the row sets to the database's clock, as updateOne's statement stamps them: updatedAt. */
  private nowColumns(): string[] {
    const updatedAt = this.audit('updatedAt');
    return updatedAt ? [columnKey(updatedAt.column)] : [];
  }

  /** The key a command names, in its wire form. */
  private wireKey(id: unknown): string {
    return this.keyColumn().uuid ? uuidFromDb(id) : String(id);
  }

  /**
   * createOne through the core, in a transaction (this repository's), with
   * each use's create parameters by use id. An import's times
   * (importColumns) go with the create's own columns, which the adapter's
   * insert binds as they are, so the row holds them and no default's
   * clock: the core reads and writes neither column.
   */
  private async createThroughCore(input: Values, params?: Readonly<Record<string, unknown>>, times: readonly { column: TableColumn; value: unknown }[] = []): Promise<Values> {
    const stamped = await this.sealed(this.stamped(input), 'create');
    const keyed = stamped[this.def.key];
    const id = keyed === undefined || keyed === null || keyed === '' ? undefined : this.wireKey(keyed);
    const ownColumns = this.createColumns(stamped);
    for (const { column, value } of times) ownColumns[columnKey(column.column)] = value;
    const key = await runCreate(this.rulesHost(), this.def.name, this.coreOwn(stamped), this.caller(), { id, ownColumns, params });
    return this.getOne(key);
  }

  /**
   * A create's behaviors (#729), by use member, as the core's command takes
   * them, by use id: a member no use of the table has throws, and the core
   * refuses an entry of a use whose behavior takes no create parameters.
   */
  private createParams(behaviors: Readonly<Record<string, unknown>> | undefined): Readonly<Record<string, unknown>> | undefined {
    if (behaviors === undefined) return undefined;
    const uses = this.behaviors?.uses ?? [];
    const params: Record<string, unknown> = {};
    for (const [member, entry] of Object.entries(behaviors)) {
      if (entry === undefined) continue;
      const use = uses.find(each => (each.member ?? each.id) === member);
      if (!use) throw new Error(`orm: createOne of ${this.def.name} gives behaviors.${member}, and no behavior of ${this.def.name} sits under ${member} (its members: ${uses.map(each => each.member ?? each.id).join(', ')})`);
      params[use.id] = entry;
    }
    return params;
  }

  /** updateOne through the core, in a transaction (this repository's), presenting the caller's preconditions and any expectedFences (D119) or expectedVersion (#679). */
  private async updateThroughCore(
    id: unknown,
    update: Values,
    preconditions?: Readonly<Record<string, unknown>>,
    fences: readonly ExpectedFence[] = [],
    expectedVersion?: number
  ): Promise<Values> {
    if (fences.length > 0 || expectedVersion !== undefined) {
      const colList: string[] = fences.map(f => f.fence.column);
      if (expectedVersion !== undefined && !colList.includes('_version')) colList.push('_version');
      const cols = colList.join(', ');
      const lock = this.orm.dialect === 'sqlite' ? '' : ' FOR UPDATE';
      const encodedKey = this.encode(id, this.keyColumn(), 'key');
      const lockArgs: unknown[] = [encodedKey];
      let lockSql = `SELECT ${cols} FROM ${this.def.table} WHERE ${this.keyColumn().column} = ${fill(this.clauses.placeholder, 1)}${this.def.statements.live}`;
      const tenant = this.resolveTenantForReadOrModify();
      if (tenant) {
        lockArgs.push(tenant.tenantId);
        lockSql += this.tenantAndSql(lockArgs.length);
      }
      const current = await run(this.runner, `${lockSql}${lock}`, lockArgs);
      if (current.rows.length === 0) throw new NotFoundError(`${this.def.name} ${String(id)} not found`);
      if (expectedVersion !== undefined) {
        const stored = Number(current.rows[0]!._version);
        if (stored !== expectedVersion) {
          throw new VersionConflictError(`${this.def.name} ${String(id)} is at version ${stored}, not ${expectedVersion}`);
        }
      }
      for (const { fence, column, expected } of fences) {
        const stored = Number(current.rows[0]![columnKey(fence.column)]);
        if (stored !== expected) {
          throw new VersionConflictError(`${this.def.name} ${String(id)} ${fence.field ?? column.name} is ${stored}, not ${expected}`);
        }
      }
    }
    const sealed = await this.sealedUpdate(update, id, 'update');
    const listOps = this.coreListOps(sealed);
    const patch = this.coreOwn(sealed);
    const ownColumns = this.updateColumns(sealed);
    const nowColumns = this.nowColumns();
    const hasListOps = Object.keys(listOps).length > 0;
    if (Object.keys(patch).length === 0 && !hasListOps && Object.keys(ownColumns).length === 0 && nowColumns.length === 0) {
      throw new Error(`orm: update ${this.def.name}: no fields to update`);
    }
    for (const { fence, column, expected } of fences) {
      ownColumns[columnKey(fence.column)] = this.encode(expected + 1, column, 'expectedFences');
    }
    try {
      await runUpdate(this.rulesHost(), this.def.name, this.wireKey(id), patch, this.caller(), {
        ownColumns,
        nowColumns,
        preconditions,
        ...(expectedVersion !== undefined ? { expectedVersion } : {}),
        ...(hasListOps ? { listOps } : {}),
      });
    } catch (error) {
      if (error instanceof RulesVersionConflictError) {
        throw Object.assign(new VersionConflictError(error.message), { cause: error });
      }
      throw this.notFound(error, id);
    }
    return this.getOne(id);
  }

  /**
   * deleteOne through the core, in a transaction (this repository's): a
   * soft-deletable table's live row stamped deleted (deletedAt, deletedBy)
   * in place of deleted, a @versioned table's with the history actor set
   * for the transaction, as the repository's own deletes do. The core reads
   * a soft-deletable table's live rows alone (the layout's live), so a row
   * already deleted is not_found, and one another deletes under the command
   * moves it, which then runs again to not_found. The caller's
   * preconditions and optional expectedVersion (#679) are presented to the core.
   */
  private async deleteThroughCore(id: unknown, preconditions?: Readonly<Record<string, unknown>>, expectedVersion?: number): Promise<void> {
    let softDelete: Values | undefined;
    if (this.def.softDelete) {
      const user = this.requireUser();
      softDelete = {};
      const deletedAt = this.audit('deletedAt');
      if (deletedAt) softDelete[columnKey(deletedAt.column)] = new Date();
      const deletedBy = this.audit('deletedBy');
      if (deletedBy) softDelete[columnKey(deletedBy.column)] = this.encode(user, deletedBy, 'deletedBy');
    } else if (this.recordsActor()) {
      await run(this.runner, `${this.orm.historyActorCTE}SELECT _history_actor FROM history_actor`, [this.actor()]);
    }
    try {
      await runDelete(this.rulesHost(), this.def.name, this.wireKey(id), this.caller(), {
        softDelete,
        preconditions,
        ...(expectedVersion !== undefined ? { expectedVersion } : {}),
      });
    } catch (error) {
      if (error instanceof RulesVersionConflictError) {
        throw Object.assign(new VersionConflictError(error.message), { cause: error });
      }
      throw this.notFound(error, id);
    }
    if (!this.def.softDelete) await this.clearActor();
  }

  /**
   * restore through the core, in a transaction (this repository's), its
   * caller held to the row, to an acting user and to patch's audience
   * already (#1360): the row and those its behaviors bring back with it
   * live again, deletedAt and deletedBy cleared on each, and patch's fields
   * set on the row alone, sealed as an update's. As a restore of a table
   * with no behaviors, one that sets no field leaves updatedAt and
   * updatedBy as they were. The core reads the soft-deleted row, so a live
   * row's key is not_found.
   */
  private async restoreThroughCore(id: unknown, patch: Values, preconditions?: Readonly<Record<string, unknown>>, expectedVersion?: number): Promise<Values> {
    const sealed = await this.sealedUpdate(patch, id, 'restore');
    if (Object.keys(this.coreListOps(sealed)).length > 0) {
      throw new Error(`orm: ${this.def.name}: a restore sets a list whole, and takes no additions or removals of it`);
    }
    const deletedBy = this.audit('deletedBy');
    const sets = setsField(this.def.columns, sealed);
    try {
      await runRestore(this.rulesHost(), this.def.name, this.wireKey(id), this.caller(), {
        patch: this.coreOwn(sealed),
        ...(sets ? { ownColumns: this.updateColumns(sealed) } : {}),
        nowColumns: this.nowColumns(),
        restoreClears: deletedBy ? [columnKey(deletedBy.column)] : [],
        preconditions,
        ...(expectedVersion !== undefined ? { expectedVersion } : {}),
      });
    } catch (error) {
      if (error instanceof RulesVersionConflictError) {
        throw Object.assign(new VersionConflictError(error.message), { cause: error });
      }
      if (error instanceof RulesRefusal && error.refusal.code === 'not_found') {
        if (this.namesAnother(error.refusal.message, id)) throw Object.assign(new NotFoundError(error.refusal.message), { cause: error });
        throw Object.assign(new NotFoundError(`${this.def.name} ${String(id)} not found among its deleted rows`), { cause: error });
      }
      throw error;
    }
    const parent = this.def.audience?.parent;
    if (parent === undefined) return this.getOne(id);
    try {
      return await this.getOne(id);
    } catch (error) {
      if (!(error instanceof NotFoundError)) throw error;
      // The row inherited its audience from a parent it did not come back
      // under, so its caller would lose it: the restore writes nothing.
      throw Object.assign(new AccessRefusedError(`${this.def.name} ${String(id)}: restored without a live ${parent.column}, the caller could not read the row; name one`), { cause: error });
    }
  }

  /** error as the repository throws it: the core's not_found of the row as NotFoundError, as the repository's own statements throw it. */
  private notFound(error: unknown, id: unknown): unknown {
    if (error instanceof RulesRefusal && error.refusal.code === 'not_found') {
      const message = this.namesAnother(error.refusal.message, id) ? error.refusal.message : `${this.def.name} ${String(id)} not found`;
      return Object.assign(new NotFoundError(message), { cause: error });
    }
    return error;
  }

  /** Whether the message of a not_found of the core's (`{type} {key} ...`) is of another row of the type than id's: a new parent a write names (#1360). */
  private namesAnother(message: string, id: unknown): boolean {
    const type = `${this.def.name} `;
    return message.startsWith(type) && !message.startsWith(`${type}${this.wireKey(id)} `);
  }

  /**
   * error as an operation of a row throws it when the row is one its caller
   * is kept from (D156): the NotFoundError over the not_found refusal the
   * core answers for a key no row holds, in the core's own words
   * (`{type} {key} does not exist`, the key in its wire form), so a
   * behavior's route answers the two alike, 404 not_found, and never says
   * which. Any other error is returned as it is.
   */
  private keptNotFound(error: unknown, id: unknown): unknown {
    if (!(error instanceof NotFoundError) || error.cause !== undefined) return error;
    const refusal = new RulesRefusal({ code: 'not_found', status: 404, class: 'EngineError', message: `${this.def.name} ${this.wireKey(id)} does not exist` });
    return Object.assign(error, { cause: refusal });
  }

  /**
   * Runs run, a command of the behaviors' core on the row whose key is
   * key, in a transaction, once the row is one the caller reaches
   * (requireTenantReach), and throws keptNotFound's error for one it does
   * not. A @tenantScoped table's row is read in the transaction on
   * Postgres, which names the tenant to the database's row-level security
   * first, as a read's does (#923).
   */
  private async onReachedRow<T>(key: unknown, write: AudienceNeed, run: (repo: TableRepository) => Promise<T>): Promise<T> {
    this.resolveTenantForReadOrModify();
    return this.withTenantTransaction(async scoped => {
      try {
        await scoped.requireTenantReach(key, write);
      } catch (error) {
        throw scoped.keptNotFound(error, key);
      }
      return scoped.atomically(run);
    });
  }

  /**
   * Runs an operation of one of the table's uses on a row, in a transaction,
   * as options.caller presenting options.preconditions, and resolves to its
   * result; NotFoundError for a key no live row holds, and for a row the
   * caller does not see, or for an operation that writes, may not write
   * (D156), as a read, an updateOne and a deleteOne of it are, each over
   * the core's not_found refusal. A @tenantScoped table's row is its
   * tenant's (#923): another tenant's is not found in the same words, and
   * with no tenant the call is NoTenantError. needs is what the operation
   * asks of the row's audience: on a table with levels (#1324) the level the
   * build gives it, else whether it writes.
   */
  private async operate(useId: string, operation: string, needs: AudienceNeed, key: unknown, params: unknown, options: RulesCallOptions = {}): Promise<unknown> {
    // A link alone runs what needs read or comment, and holds it on the row
    // (#1360); a table whose levels leave comment out asks edit for it.
    if (this.linkAlone && (needs === true || (this.def.audience && neededLevel(this.def.audience, needs)?.level === 'edit'))) this.refuseLink(`runs ${operation}, which writes the row, on`);
    return this.onReachedRow(key, needs, async repo => {
      const caller = options.caller ?? repo.caller();
      await repo.requireProposal(useId, operation, key, params, caller);
      const host = repo.rulesHost();
      const action = { kind: 'operation' as const, key: repo.wireKey(key), useId, operation, params: params ?? {} };
      const command = { caller, now: Date.now(), action };
      const mentions = repo.tellsMentions(useId, operation) ? repo.unheld() : undefined;
      const mentioned = mentions && (await mentionedPeople(mentions, repo.def.name, key));
      try {
        const { changes, result } = await execute(host, repo.def.name, command, { ...repo.operationStamps(), preconditions: options.preconditions });
        // A row the operation made (Tree's copy, #1360) is one the caller's
        // grants reach, as a row createOne makes is, or nothing is written.
        for (const row of changes.rows ?? []) {
          if (row.kind === 'create' && row.type === repo.def.name && row.key !== action.key) await repo.requireCreatedReach({ [repo.def.key]: row.key });
        }
        // The writer hears which of the people the edit added may not read
        // the row (#1348), whom nobody else tells.
        const unread = mentions && mentioned && (await mentionsUnread(mentions, repo.def.name, key, mentioned));
        if (unread !== undefined) return { ...(result as Values), mentionsUnread: unread };
        return result;
      } catch (error) {
        throw repo.notFound(error, key);
      }
    });
  }

  /** Whether an operation is one of Collaborative's that writes documents, on a table that tells the people they mention (#1348). */
  private tellsMentions(useId: string, operation: string): boolean {
    if (operation !== 'applyUpdate' && operation !== 'editDocument') return false;
    return this.orm.share?.mentions?.[this.def.name] !== undefined && this.behaviors?.uses.find(use => use.id === useId)?.behavior === 'Collaborative';
  }

  /** The repositories of this one's transaction, past the caller's reach, for a read of the runtime's own. */
  private unheld(): object {
    const { types, sqlite, permissionsLookup, wakes } = this.runner;
    return txOf(this.orm, { types, sqlite, permissionsLookup, wakes }, this.runner.queryable, this.acting, this.keys, this.rules, undefined, 0, ALL, this.boundTenant, this.systemBypass);
  }

  /**
   * Holds a proposal of Revisions to what an update of its fields asks of
   * the row's audience (requireChange): its approval writes them, whoever
   * settles it, so who may propose them is asked here. A parent the patch
   * names that is not there for the caller is refused as the core refuses a
   * key no row holds.
   */
  private async requireProposal(useId: string, operation: string, key: unknown, params: unknown, caller: CoreCaller): Promise<void> {
    if (operation !== 'propose' || this.behaviors?.uses.find(use => use.id === useId)?.behavior !== 'Revisions') return;
    const patch = (params as { readonly patch?: unknown } | null | undefined)?.patch;
    if (patch === null || typeof patch !== 'object') return;
    for (const column of this.def.columns) this.refuseMembersId(column, (patch as Values)[column.name]);
    try {
      await this.requireChange(key, patch as Values, caller);
    } catch (error) {
      if (!(error instanceof ParentNotFoundError)) throw error;
      const refusal = new RulesRefusal({ code: 'not_found', status: 404, class: 'EngineError', message: `${error.type} not found` });
      throw Object.assign(error, { cause: refusal });
    }
  }

  /**
   * Reads the row of key through the core as options.caller (the core's
   * read, D104's step 4, #713) and resolves to the fields of the use useId
   * it computes through its reads (#812): a reader's own (Comments'
   * unread), a count of the rows that point at it the caller reads
   * (Rollups' values). The caller must reach the row as a read does, in
   * the active tenant on a @tenantScoped table (#923), and the read writes
   * nothing.
   */
  private async operateView(useId: string, key: unknown, options: RulesTableCallOptions = {}): Promise<Readonly<Record<string, unknown>>> {
    return this.onReachedRow(key, false, async repo => {
      const command = { caller: options.caller ?? repo.caller(), now: Date.now(), action: { kind: 'read' as const, key: repo.wireKey(key) } };
      try {
        const result = (await execute(repo.rulesHost(), repo.def.name, command)).result as Readonly<Record<string, Readonly<Record<string, unknown>>>> | null | undefined;
        return result?.[useId] ?? {};
      } catch (error) {
        throw repo.notFound(error, key);
      }
    });
  }

  /**
   * Runs an operation of one of the table's uses on the table as a whole
   * (D104), a command without a row, in a transaction, as options.caller,
   * and resolves to its result: a read-only one writes nothing, and a
   * writing one writes only the rows its calls write, each held to its
   * version. The core reads every row, so an answer that names one of the
   * table's rows (the layout's answersRow, Aliased's resolve) keeps to the
   * caller (D156): a row the caller does not see is null there, as for an
   * answer of no row.
   */
  private async operateTable(useId: string, operation: string, params: unknown, options: RulesTableCallOptions = {}): Promise<unknown> {
    this.refuseLink(`runs ${operation}, an operation of the whole table, which it opens`);
    return this.atomically(async repo => {
      const result = await runTableOperation(repo.rulesHost(), repo.def.name, useId, operation, params, options.caller ?? repo.caller());
      const row = this.behaviors?.uses.find(use => use.id === useId)?.operations.find(op => op.name === operation)?.answersRow;
      return row === undefined ? result : repo.keepAnsweredRow(result, row);
    });
  }

  /** result, a table operation's answer, with the row it names under member null when the caller does not see it (D156). */
  private async keepAnsweredRow(result: unknown, member: string): Promise<unknown> {
    if (!this.held || result === null || typeof result !== 'object') return result;
    const named = (result as Record<string, unknown>)[member];
    if (named === null || named === undefined || typeof named !== 'object') return result;
    try {
      await this.requireReach((named as Record<string, unknown>).key, false);
      return result;
    } catch (error) {
      if (!(error instanceof NotFoundError)) throw error;
      return { ...(result as Record<string, unknown>), [member]: null };
    }
  }

  /**
   * Runs a due deadline of one of the table's uses through the core, in a
   * transaction (this repository's, or one it opens), as options.caller or
   * the acting user, at max(now, at), stamping updatedAt and updatedBy on
   * the row it writes: a behavior worker's handler, with its claim, which
   * the unit that applies the change set completes (D103).
   */
  async runDeadline(deadline: { readonly rowKey: unknown; readonly useId: string; readonly name: string; readonly at: number; readonly payload?: unknown }, options: RunDeadlineOptions = {}): Promise<DeadlineRun> {
    return this.atomically(async repo => {
      const key = repo.wireKey(deadline.rowKey);
      const due = { key, useId: deadline.useId, name: deadline.name, at: Number(deadline.at), payload: deadline.payload ?? null };
      // The deadline that purges a soft-deleted row deletes it and the rows
      // below it for good (#1360), which a @versioned table's history
      // records the actor of, as it does a hard delete's.
      const purges = repo.recordsActor() && this.rules?.declarations?.().some(known => (known.purges ?? []).includes(due.name) && repo.behaviors?.uses.some(use => use.id === due.useId && use.behavior === known.name)) === true;
      if (purges) await run(repo.runner, `${repo.orm.historyActorCTE}SELECT _history_actor FROM history_actor`, [repo.actor()]);
      const ran = await runDeadline(repo.rulesHost(), repo.def.name, due, options.caller ?? repo.caller(), { claim: options.claim, ...repo.operationStamps() });
      if (purges) await repo.clearActor();
      return ran;
    });
  }

  /**
   * Runs a change of a row, a message of the table's change queue as its
   * trigger wrote it, through the core, in a transaction (this
   * repository's, or one it opens), as options.caller or the acting user,
   * stamping updatedAt and updatedBy on the row it writes: a behavior
   * worker's handler, with its claim, which the unit that applies the
   * change set completes (D103).
   */
  async runChange(change: { readonly rowKey: unknown; readonly write: string; readonly at: number | string; readonly before?: unknown; readonly after?: unknown }, options: RunChangeOptions = {}): Promise<ChangeRun> {
    return this.atomically(async repo => {
      const message = { key: repo.wireKey(change.rowKey), write: change.write, at: change.at, before: change.before, after: change.after };
      return runChange(repo.rulesHost(), repo.def.name, message, options.caller ?? repo.caller(), { claim: options.claim, ...repo.operationStamps() });
    });
  }

  /**
   * Hands an event of a row, a message of the table's event queue as a
   * behavior worker claimed it, to handle in a transaction (this
   * repository's, or one it opens) (D104): with the claim it first spends
   * the message by its id and token, then runs handle, so the handler's
   * writes and the completion commit together or not at all; a lost claim
   * runs nothing and says why, and handle's rejection rolls the spend back
   * and is thrown, for the worker to fail the message. Without a claim
   * nothing is spent.
   */
  async runEvent(
    _event: { readonly rowKey: unknown; readonly useId: string; readonly kind: string; readonly at: number | string; readonly payload?: unknown },
    options: RunEventOptions,
    handle: () => Promise<void>
  ): Promise<EventRun> {
    this.refuseOnD1("runEvent, which spends the event's claim in the transaction of its handler's writes,");
    return this.atomically(async repo => {
      const spent = await spendEvent(repo.rulesHost(), repo.def.name, options.claim);
      if (!spent.ran) return spent;
      await handle();
      return spent;
    });
  }

  /**
   * The members the table's uses add (D103): under each use's member, its
   * field or the behavior's for a use the table implements, its
   * operations, each of a row taking the row's key and each of the table
   * as a whole (D104) none; a use with none (Reactions) adds none. A use
   * whose member is one the repository has throws, which the build refuses
   * first.
   */
  async append(input: Values): Promise<Values> {
    this.refuseLink('appends');
    const chain = this.def.auditChain;
    if (!chain) throw new Error(`orm: ${this.def.name} is not an @auditChain table`);
    const scopeField = chain.scopeField;
    let scopeId = GLOBAL_SCOPE_ID;
    if (scopeField) {
      const raw = input[scopeField];
      if (raw !== undefined && raw !== null && String(raw) !== '') {
        scopeId = String(raw);
      } else if (this.def.tenantScoped && scopeField === 'tenantId') {
        const tc = this.boundTenant ?? currentTenant();
        if (tc) scopeId = tc.tenantId;
      }
    }
    const rawTable = this.def.table.replaceAll('"', '');
    const runAppend = async (repo: TableRepository): Promise<Values> => {
      if (this.orm.dialect !== 'sqlite') {
        await run(repo.runner, 'SELECT pg_advisory_xact_lock(hashtextextended($1, 0))', [`${rawTable}:${scopeId}`]);
      }
      let prevSeq = 0;
      let prevHash = GENESIS_HASH;
      const scopeCol = chain.scopeColumn;
      const headRes = scopeCol
        ? await run(
            repo.runner,
            this.orm.dialect === 'sqlite'
              ? `SELECT "seq", "entry_hash" FROM ${this.def.table} WHERE "${scopeCol}" = ?1 ORDER BY "seq" DESC LIMIT 1`
              : `SELECT "seq", "entry_hash" FROM ${this.def.table} WHERE "${scopeCol}"::text = $1 ORDER BY "seq" DESC LIMIT 1`,
            [scopeId],
          )
        : await run(repo.runner, `SELECT "seq", "entry_hash" FROM ${this.def.table} ORDER BY "seq" DESC LIMIT 1`, []);
      if (headRes.rows.length > 0) {
        prevSeq = Number(headRes.rows[0]!.seq);
        prevHash = String(headRes.rows[0]!.entry_hash).trim();
      }
      const nextSeq = prevSeq + 1;
      const micros = toStoragePrecision(new Date());
      const createdAt = this.orm.dialect === 'sqlite' ? formatUtcMicros(micros) : new Date(Math.trunc(micros / 1000));
      const payloadObj: Record<string, unknown> = {};
      for (const [k, v] of Object.entries(input)) {
        if (k === 'id' || k === 'seq' || k === 'prevHash' || k === 'entryHash' || k === 'createdAt' || k === scopeField) {
          continue;
        }
        payloadObj[k] = v;
      }
      const canon = canonicalJson(payloadObj);
      const entryHash = computeEntryHash(scopeId, nextSeq, prevHash, micros, canon);
      return repo.createOne({
        ...input,
        seq: nextSeq,
        prevHash,
        entryHash,
        createdAt,
      });
    };
    return this.withTenantTransaction(runAppend);
  }

  async verifyChain(scopeId?: string, opts: VerifyChainOptions = {}): Promise<ChainVerificationResult> {
    const chain = this.def.auditChain;
    if (!chain) throw new Error(`orm: ${this.def.name} is not an @auditChain table`);
    const effectiveScope = scopeId && scopeId.length > 0 ? scopeId : GLOBAL_SCOPE_ID;
    const entries = await this.readChainEntries(effectiveScope);
    return verifyChain(entries, {
      ...opts,
      expectedScopeId: opts.expectedScopeId ?? effectiveScope,
    });
  }

  async exportChain(scopeId?: string, opts: AuditExportOptions = {}): Promise<ChainExportBundle> {
    const chain = this.def.auditChain;
    if (!chain) throw new Error(`orm: ${this.def.name} is not an @auditChain table`);
    const effectiveScope = scopeId && scopeId.length > 0 ? scopeId : GLOBAL_SCOPE_ID;
    const entries = await this.readChainEntries(effectiveScope);
    const verified = verifyChain(entries, { expectedScopeId: effectiveScope });
    const rawTable = this.def.table.replaceAll('"', '');
    const cpBody = {
      table: rawTable,
      scopeId: effectiveScope,
      headSeq: verified.headSeq,
      headHash: verified.headHash,
      entryCount: verified.entryCount,
      exportedAtMicros: toStoragePrecision(opts.now ?? new Date()),
    };
    let checkpoint: SignedChainCheckpoint;
    if (opts.signer) {
      checkpoint = await opts.signer.signCheckpoint(cpBody);
    } else {
      checkpoint = { ...cpBody, checkpointDigest: computeCheckpointDigest(cpBody) };
    }
    return {
      kind: 'auditChainExport',
      version: AUDIT_HASH_VERSION,
      table: rawTable,
      scopeId: effectiveScope,
      entries,
      checkpoint,
    };
  }

  private async readChainEntries(scopeId: string): Promise<ChainEntry[]> {
    const chain = this.def.auditChain!;
    const scopeField = chain.scopeField;
    const filter = scopeField && scopeId !== GLOBAL_SCOPE_ID ? { [scopeField]: scopeId } : null;
    const found = await this.findMany(filter, { orderBy: [{ field: 'seq', desc: false }], limit: 100_000, count: false });
    const entries: ChainEntry[] = [];
    for (const row of found.rows) {
      const rowScope =
        scopeField && row[scopeField] !== undefined && row[scopeField] !== null && String(row[scopeField]) !== ''
          ? String(row[scopeField])
          : GLOBAL_SCOPE_ID;
      if (scopeField && scopeId !== GLOBAL_SCOPE_ID && rowScope !== scopeId) continue;
      const createdRaw = row.createdAt;
      const createdAtMicros =
        createdRaw instanceof Date ? toStoragePrecision(createdRaw) : parseUtcMicros(String(createdRaw));
      const payloadObj: Record<string, unknown> = {};
      for (const [k, v] of Object.entries(row)) {
        if (k === 'id' || k === 'seq' || k === 'prevHash' || k === 'entryHash' || k === 'createdAt' || k === scopeField) {
          continue;
        }
        payloadObj[k] = v instanceof Date ? formatUtcMicros(toStoragePrecision(v)) : v;
      }
      entries.push({
        scopeId: rowScope,
        seq: Number(row.seq),
        prevHash: String(row.prevHash).trim(),
        entryHash: String(row.entryHash).trim(),
        createdAtMicros,
        payload: payloadObj,
      });
    }
    return entries;
  }

  bindUses(): void {
    for (const use of this.behaviors?.uses ?? []) {
      if (use.operations.length === 0 && !use.view?.length) continue;
      const member = use.member ?? use.id;
      if (member in this) throw new Error(`orm: ${this.def.name}'s behavior ${use.behavior} on ${member} would be the repository's own member ${member}`);
      const operations: Record<string, ((key: unknown, params: unknown, options?: RulesCallOptions) => Promise<unknown>) | ((params: unknown, options?: RulesTableCallOptions) => Promise<unknown>)> = {};
      for (const operation of use.operations) {
        operations[operation.name] = operation.table
          ? (params: unknown, options?: RulesTableCallOptions) => this.operateTable(use.id, operation.name, params, options)
          : (key: unknown, params: unknown, options?: RulesCallOptions) => this.operate(use.id, operation.name, operation.level ?? (operation.writes && operation.asks !== 'read'), key, params, options);
      }
      // The fields the core's read computes, read through the core as the
      // caller (#713, #812): a reader's own unread, a rollup's values.
      if (use.view?.length) operations.view = (key: unknown, options?: RulesTableCallOptions) => this.operateView(use.id, key, options);
      Object.defineProperty(this, member, { value: Object.freeze(operations), enumerable: true });
    }
  }

  async reencrypt(options: { readonly batch?: number } = {}): Promise<number> {
    this.resolveTenantForReadOrModify();
    const s = this.def.statements;
    if (this.encrypted.length === 0 || !s.stale || !s.reseal) throw new Error(`orm: ${this.def.name} has no Encrypted<T> field to reencrypt`);
    const ring = this.ring(this.encrypted[0]!);
    const batch = options.batch !== undefined && options.batch > 0 ? Math.trunc(options.batch) : this.orm.defaultLimit;
    const key = columnKey(this.keyColumn().column);
    return this.withTenantTransaction(async repo => {
      let resealed = 0;
      for (;;) {
        const { rows } = await run(repo.runner, s.stale!, [ring.currentPrefix, batch]);
        if (rows.length === 0) return resealed;
        for (const row of rows) {
          const held = repo.encrypted.map(c => row[columnKey(c.column)] ?? null);
          const bidxCols = repo.encrypted.filter(c => c.blindIndexColumn !== undefined);
          const bidxValues: unknown[] = [];
          const sealed = await Promise.all(
            repo.encrypted.map(async (c, i) => {
              const envelope = held[i];
              if (envelope === null) return null;
              const envStr = String(envelope);
              const cell = repo.cell(c, row[key]);
              if (ring.isCurrent(envStr)) return envelope;
              if (c.encryptedTag) {
                const payload = await ring.openValue!(cell, c.encryptedTag, envStr);
                return await ring.sealValue!(cell, c.encryptedTag, payload);
              }
              return await ring.seal(cell, await ring.open(cell, envStr));
            })
          );
          for (const c of bidxCols) {
            const idx = repo.encrypted.indexOf(c);
            const envelope = held[idx];
            if (envelope === null) {
              bidxValues.push(null);
              continue;
            }
            const heldBidx = row[columnKey(c.blindIndexColumn!)] ?? null;
            const envStr = String(envelope);
            if (ring.isCurrent(envStr) && heldBidx !== null && ring.isCurrentBlindIndex?.(String(heldBidx))) {
              bidxValues.push(heldBidx);
              continue;
            }
            const cell = repo.cell(c, row[key]);
            if (c.encryptedTag) {
              const payload = await ring.openValue!(cell, c.encryptedTag, envStr);
              bidxValues.push(ring.blindIndexValue!(repo.def.name, c.field, c.encryptedTag, payload));
            } else {
              const plain = await ring.open(cell, envStr);
              bidxValues.push(ring.blindIndex!(repo.def.name, c.field, plain));
            }
          }
          const { rowCount } = await run(repo.runner, s.reseal!, [...sealed, ...bidxValues, row[key], ...held]);
          resealed += rowCount;
        }
      }
    });
  }

  /** The history actor of a hard delete: the acting user, hyphenated, or null. */
  private actor(): string | null {
    return this.user === undefined ? null : uuidToDb(this.user);
  }

  /** Whether a hard delete names its actor in a statement of its own: a @versioned table's, but SQLite's, whose ORM has no setting to name one in. */
  private recordsActor(): boolean {
    return this.def.historyActor === true && this.orm.historyActorCTE !== '';
  }

  /** Empties the history actor after a hard delete in a transaction, so a later statement in it does not record the same actor. */
  private async clearActor(): Promise<void> {
    if (this.recordsActor() && this.runner.inTransaction) await run(this.runner, this.orm.clearHistoryActor, []);
  }
}

/** Whether null is a value of the column: the JSON null, in a column of any JSON value that may not be SQL NULL. */
function jsonNull(column: TableColumn): boolean {
  return Boolean((column.json || column.jsonText) && column.required && !column.refuse && !column.jsonKind);
}

/** Whether update sets a field of a table of columns, a column an update sets (setClauses'): any but the key, the audit fields and internal metadata. */
function setsField(columns: readonly TableColumn[], update: Values): boolean {
  return columns.some(column => !column.key && !column.audit && !column.internal && update[column.name] !== undefined);
}

/** The update upsertMany makes of the row that holds input's key (D89): each of fields at the value input would have inserted, its member's, else its default, else null. */
interface ParsedExpressionKey {
  readonly exprSQL: string;
  readonly colTypes?: readonly string[];
  readonly evalSQL: string;
  readonly rowsSQL: string;
}

/**
 * Derives the SQL expression, Postgres parameter cast types, batched
 * evaluation SQL, and batched ordinality lookup SQL from sqlutil's
 * UniqueKeyDefinition.held query (D105), or takes them from its batch.
 */
function parseExpressionKey(def: TableDefinition, name: string, key: UniqueKeyDefinition, keyColumns: readonly TableColumn[], dialect: 'postgres' | 'sqlite'): ParsedExpressionKey {
  if (key.batch) return { exprSQL: key.batch.key, colTypes: key.batch.types, evalSQL: key.batch.eval, rowsSQL: key.batch.rows };
  const held = key.held;
  if (!held) {
    throw new Error(`orm: ${def.name}'s unique key ${name}, over an expression, has no read of the row that holds it; regenerate the types package`);
  }
  const whereMarker = ' WHERE (';
  const eqMarker = ') = (SELECT (';
  const whereIdx = held.indexOf(whereMarker);
  const eqIdx = whereIdx >= 0 ? held.indexOf(eqMarker, whereIdx + whereMarker.length) : -1;
  if (whereIdx < 0 || eqIdx < 0) {
    throw new Error(`orm: ${def.name}'s unique key ${name}, over an expression, has an unrecognized held query`);
  }
  const exprSQL = held.slice(whereIdx + whereMarker.length, eqIdx);
  const qualCols = def.statements.qualifiedColumns || def.columns.map(c => c.qualified).join(', ');
  const quotedCols = keyColumns.map(c => c.column).join(', ');
  if (dialect === 'sqlite') {
    const tailMarker = `) AS ${def.table})`;
    const tailIdx = held.indexOf(tailMarker, eqIdx);
    const predicateSuffix = tailIdx >= 0 ? held.slice(tailIdx + tailMarker.length) : '';
    const sqliteCols = ['column1 AS _ss_ord', ...keyColumns.map((c, i) => `column${i + 2} AS ${c.column}`)].join(', ');
    const sqliteFrom = `(SELECT ${sqliteCols} FROM (VALUES %s)) AS ${def.table}`;
    return {
      exprSQL,
      evalSQL: `SELECT _ss_ord, CAST((${exprSQL}) AS TEXT) AS _upsert_key FROM ${sqliteFrom}`,
      rowsSQL: `WITH _ss_eval AS (SELECT _ss_ord, (${exprSQL}) AS _ss_key FROM ${sqliteFrom}) SELECT ${qualCols}, _ss_eval._ss_ord FROM _ss_eval JOIN ${def.table} ON (${exprSQL}) = _ss_eval._ss_key${predicateSuffix}`,
    };
  }
  const valuesMarker = 'FROM (VALUES (';
  const valuesIdx = held.indexOf(valuesMarker, eqIdx);
  const asMarker = `)) AS ${def.table} (`;
  const asIdx = valuesIdx >= 0 ? held.indexOf(asMarker, valuesIdx + valuesMarker.length) : -1;
  if (valuesIdx < 0 || asIdx < 0) {
    throw new Error(`orm: ${def.name}'s unique key ${name}, over an expression, has an unrecognized VALUES cast list`);
  }
  const castsText = held.slice(valuesIdx + valuesMarker.length, asIdx);
  const colTypes = castsText.split(', ').map(part => {
    const asPos = part.lastIndexOf(' AS ');
    if (asPos < 0 || !part.endsWith(')')) return 'TEXT';
    return part.slice(asPos + 4, -1);
  });
  const tailMarker = `)) AS ${def.table} (${quotedCols}))`;
  const tailIdx = held.indexOf(tailMarker, valuesIdx);
  const predicateSuffix = tailIdx >= 0 ? held.slice(tailIdx + tailMarker.length) : '';
  const pgAliasCols = `_ss_ord, ${quotedCols}`;
  return {
    exprSQL,
    colTypes,
    evalSQL: `SELECT _ss_ord, CAST((${exprSQL}) AS TEXT) AS _upsert_key FROM (VALUES %s) AS ${def.table} (${pgAliasCols})`,
    rowsSQL: `WITH _ss_eval AS (SELECT _ss_ord, (${exprSQL}) AS _ss_key FROM (VALUES %s) AS ${def.table} (${pgAliasCols})) SELECT ${qualCols}, _ss_eval._ss_ord FROM _ss_eval JOIN ${def.table} ON (${exprSQL}) = _ss_eval._ss_key${predicateSuffix}`,
  };
}

function insertedFields(input: Values, fields: readonly TableColumn[]): Values {
  const update: Values = {};
  for (const column of fields) {
    const value = input[column.name];
    if (value === null && jsonNull(column)) update[column.name] = null;
    else if (value !== undefined && value !== null && !(column.default !== undefined && value === '')) update[column.name] = value;
    else update[column.name] = column.default ?? null;
  }
  return update;
}

/**
 * The read of a table's row whose key, keyColumn, is $1 when its columns
 * compared.current differ from the values compared.next, IS DISTINCT FROM,
 * findOne's statement: an upsert only if changed of a table that composes
 * behaviors asks it of the row its key holds, which its statement locked
 * and left as it was, before the core's update (D89, D103).
 */
function changedRead(
  def: TableDefinition,
  clauses: Clauses,
  keyColumn: TableColumn,
  compared: { readonly current: readonly string[]; readonly next: readonly string[] },
  tenantCondition?: string
): string {
  const conditions = [fill(clauses.eq, keyColumn.qualified, 1), fill(clauses.changed, compared.current.join(', '), compared.next.join(', '))];
  if (tenantCondition) conditions.push(tenantCondition);
  return fill(def.statements.findOne, def.statements.columns, clauses.where + conditions.join(clauses.and), '');
}

/** The values of values that are neither null nor undefined, each once, in order. */
function distinct(values: readonly unknown[]): unknown[] {
  const seen = new Set<unknown>();
  const out: unknown[] = [];
  for (const value of values) {
    if (value === null || value === undefined || seen.has(value)) continue;
    seen.add(value);
    out.push(value);
  }
  return out;
}

/** The methods of a readOnly table's repository (D139): a table's reads, and no write. */
export const READ_METHODS = ['getOne', 'getManyByIds', 'findOne', 'findMany', 'findPage', 'nearest'] as const;

/** The repository of a readOnly table (D139): the reads of repository alone, each bound to it. */
function readsOf(repository: TableRepository): Readonly<Record<(typeof READ_METHODS)[number], unknown>> {
  const reads: Partial<Record<(typeof READ_METHODS)[number] | typeof REQUIRE_WRITE, unknown>> = {};
  for (const method of READ_METHODS) reads[method] = repository[method].bind(repository);
  holdsWrites(reads, repository);
  return Object.freeze(reads as Record<(typeof READ_METHODS)[number], unknown>);
}

/** Gives a repository's reads its check of a write, which is no method of theirs to list or to call by name. */
function holdsWrites(reads: object, repository: TableRepository): void {
  Object.defineProperty(reads, REQUIRE_WRITE, { value: repository[REQUIRE_WRITE].bind(repository), enumerable: false });
}

/** The repository of an @auditChain table (#925): reads plus append, verifyChain, and exportChain. */
function auditChainOf(repository: TableRepository): Readonly<Record<string, unknown>> {
  const methods: Record<string, unknown> = {};
  for (const method of READ_METHODS) methods[method] = repository[method].bind(repository);
  methods.append = repository.append.bind(repository);
  methods.verifyChain = repository.verifyChain.bind(repository);
  methods.exportChain = repository.exportChain.bind(repository);
  holdsWrites(methods, repository);
  return Object.freeze(methods);
}

function repositories(
  orm: OrmDefinition,
  runner: Runner,
  acting: Acting,
  keys: FieldKeyringLike | undefined,
  rules: RulesCore | undefined,
  behaviorCaller: CoreCaller | undefined,
  viewer: Viewer = CALLER,
  boundTenant: TenantContext | undefined = undefined,
  systemBypass = false
): Record<string, unknown> {
  const tables: Record<string, TableRepository> = {};
  for (const [member, def] of Object.entries(orm.tables)) {
    if (ORM_MEMBERS.includes(member)) throw new Error(`orm: the table ${def.name} would be the ORM's own member ${member}`);
    tables[member] = new TableRepository(orm, def, runner, acting, keys, rules, behaviorCaller, viewer, boundTenant, systemBypass);
    tables[member].bindUses();
  }
  // An include and a filter through a relation read the target through
  // its repository on the same runner, acting as the same user (D90).
  for (const repository of Object.values(tables)) repository.peers = tables;
  // A readOnly table's repository is its reads alone (D139): the graph's
  // release owns its rows, so the object carries no write to call.
  const out: Record<string, unknown> = {};
  for (const [member, repository] of Object.entries(tables)) {
    out[member] = repository.def.readOnly
      ? readsOf(repository)
      : repository.def.auditChain
        ? auditChainOf(repository)
        : repository;
  }
  return out;
}

/** The ORM's queries member over runner, on a database that declares queries (D86), their :audience and :tenant marks held to whom viewer and tenant name (#735, #923). */
function declaredQueries(
  orm: OrmDefinition,
  runner: Runner,
  viewer: Viewer,
  boundTenant: TenantContext | undefined,
  systemBypass: boolean
): { queries?: unknown } {
  if (!orm.queries) return {};
  const sees = (): typeof ALL | AccessCaller => (viewer === CALLER ? currentAccess() ?? ALL : viewer);
  const tenantScope = (): QueryTenantScope => effectiveTenantOf(boundTenant, systemBypass);
  const queryRunner = (def: QueryDefinition) => (text: string, values: unknown[]) => {
    if (def.tenant && def.tenant.length > 0 && !runner.inTransaction && orm.dialect !== 'sqlite' && runner.pool) {
      const local = tenantLocalConfig(orm, tenantScope());
      return inTransaction(
        runner.pool,
        'BEGIN',
        client => run({ queryable: client, inTransaction: true, orm: runner.orm, types: runner.types, sqlite: runner.sqlite }, text, values),
        local
      );
    }
    return run(runner, text, values);
  };
  const queries: Record<string, unknown> = {};
  for (const [name, def] of Object.entries(orm.queries)) {
    queries[name] = queriesOf({ [name]: def }, queryRunner(def), orm.defaultLimit, sees, tenantScope)[name];
  }
  return { queries };
}

function userOf(id: string | null | undefined): string | undefined {
  if (id === null || id === undefined || id === '') return undefined;
  if (uuidValue(id) === undefined) throw new Error(`orm: the acting user ${JSON.stringify(id)} is no UUID`);
  return id;
}

/**
 * The user a principal acts as: its subject, or no one for a share link
 * alone, which is nobody (#1360). A subject that is no UUID is refused, as
 * withUser refuses it: held as no one it would read every row of a table
 * without an audience, where its callers take the refusal for reading none.
 */
function userActing(principal: Actor | null | undefined): string | undefined {
  return principal?.kind === 'link' ? undefined : userOf(principal?.subject);
}

/** The user a route's caller acts as: userActing's, or no one for a subject that is no UUID, which no audit field can hold. */
function userCalling(principal: Actor | null): string | undefined {
  return principal && uuidValue(principal.subject) === undefined ? undefined : userActing(principal);
}

/**
 * The raw query of an ORM or a transaction over runner: a text and its
 * values, or a pg query config, its rows decoded as a table's repository,
 * acting as whom acting resolves to with the field keys, reads them when
 * options say so (D89).
 */
function queryOf(orm: OrmDefinition, runner: Runner, acting: Acting, keys: FieldKeyringLike | undefined) {
  return async <Row>(text: string | OrmQueryConfig, values?: readonly unknown[], options?: OrmQueryOptions): Promise<OrmQueryResult<Row>> => {
    const config = typeof text === 'string' ? { text, values: [...(values ?? [])] } : { ...text, values: [...(text.values ?? values ?? [])] };
    const decode = options?.decode;
    const refused = (error: unknown): never => {
      throw refusedWrite(orm, error);
    };
    if (decode === undefined) {
      const result = await runner.queryable.query(config).catch(refused);
      return { rows: result.rows as Row[], rowCount: result.rowCount };
    }
    // The rows read as a repository reads them, with its types.
    const types = config.types ?? runner.types;
    const result = await runner.queryable.query(types === undefined ? config : { ...config, types }).catch(refused);
    const read: (row: Record<string, unknown>) => unknown | Promise<unknown> = Array.isArray(decode)
      ? row => decodeRow(row, decode as readonly RowField[])
      : row => new TableRepository(orm, decode as TableDefinition, runner, acting, keys).read(row);
    return { rows: (await Promise.all((result.rows as Record<string, unknown>[]).map(read))) as Row[], rowCount: result.rowCount };
  };
}

/**
 * A transaction over client, acting as whom acting resolves to, with the
 * field keys, its behaviors' commands run as behaviorCaller when set, nested
 * in depth savepoints, 0 for a transaction of its own (D89). A savepoint
 * acts as the transaction it is nested in, the caller (D87) and the
 * behavior caller among them.
 */
function requireValidTenant(tenant: TenantContext): TenantContext {
  if (!isTenantContext(tenant)) {
    throw new TypeError('orm.inTenant requires a valid TenantContext');
  }
  return tenant;
}

/** Whether viewer is, as the operation is run, a share link alone. */
function linkViewer(viewer: Viewer): boolean {
  const caller = viewer === CALLER ? currentAccess() : viewer;
  return caller !== undefined && caller !== ALL && (caller as AccessCaller).kind === 'link';
}

function txOf<R>(
  orm: OrmDefinition,
  base: RunnerBase,
  client: OrmQueryable,
  acting: Acting,
  keys: FieldKeyringLike | undefined,
  rules: RulesCore | undefined,
  behaviorCaller: CoreCaller | undefined,
  depth = 0,
  viewer: Viewer = CALLER,
  boundTenant: TenantContext | undefined = undefined,
  systemBypass = false
): OrmTx<R> {
  const runner: Runner = { queryable: client, inTransaction: true, orm, ...base };
  const query = queryOf(orm, runner, acting, keys);
  return withRowFeatures(orm, viewer, boundTenant, systemBypass, {
    [ORM_DIALECT]: orm.dialect ?? 'postgres',
    [ORM_NO_TRANSACTIONS]: runner.sqlite?.noTransactions,
    [ORM_TENANT]: { tenant: boundTenant, bypass: systemBypass },
    [ORM_DEFINITION]: orm,
    [ORM_ACTS_AS_LINK]: () => linkViewer(viewer),
    [ORM_CALLED]: (principal: Actor | null) => txOf<R>(orm, base, client, userCalling(principal), keys, rules, behaviorCaller, depth, accessCallerOf(principal), boundTenant, systemBypass),
    [ORM_VOUCHED]: (principal: Actor) => txOf<R>(orm, base, client, userCalling(principal), keys, rules, behaviorCaller, depth, ALL, boundTenant, systemBypass),
    [ORM_WAKES]: runner.wakes,
    [ORM_MENTIONS](this: object, type: string, key: unknown) {
      return mentionsFor(this, type, key);
    },
    [ORM_ACCESS](this: object, type: string, key: unknown) {
      return accessFor(this, type, key);
    },
    ...repositories(orm, runner, acting, keys, rules, behaviorCaller, viewer, boundTenant, systemBypass),
    ...declaredQueries(orm, runner, viewer, boundTenant, systemBypass),
    get actingUser() {
      return actingUser(acting);
    },
    withUser: (id: string | null | undefined) => txOf<R>(orm, base, client, userOf(id), keys, rules, behaviorCaller, depth, viewerOf(orm, id), boundTenant, systemBypass),
    as: (principal: Actor | null | undefined) => txOf<R>(orm, base, client, userActing(principal), keys, rules, behaviorCaller, depth, accessCallerOf(principal), boundTenant, systemBypass),
    asSystem: () => txOf<R>(orm, base, client, systemActorOf(orm).id, keys, rules, behaviorCaller, depth, ALL, boundTenant, true),
    inTenant: (tenant: TenantContext) => txOf<R>(orm, base, client, acting, keys, rules, behaviorCaller, depth, viewer, requireValidTenant(tenant), systemBypass),
    withBehaviorCaller: (caller: CoreCaller | null) => txOf<R>(orm, base, client, acting, keys, rules, caller ?? undefined, depth, viewer, boundTenant, systemBypass),
    query,
    exec: async (text: string, values?: readonly unknown[]) => (await query(text, values)).rowCount ?? 0,
    // A nested transaction is a savepoint, named for its depth, as
    // sqlutil.Savepoint writes it: released when fn returns, rolled back to
    // and released when it throws, which leaves this transaction going on.
    async transaction<T>(fn: (tx: OrmTx<R>) => Promise<T>): Promise<T> {
      const savepoint = `sp_${depth + 1}`;
      await client.query({ text: `SAVEPOINT ${savepoint}`, values: [] });
      // What fn leaves the behaviors' queues is the savepoint's (#1095):
      // kept when it is released, dropped when it is rolled back.
      runner.wakes?.begin();
      runner.signals?.begin();
      let out: T;
      try {
        out = await fn(txOf<R>(orm, base, client, acting, keys, rules, behaviorCaller, depth + 1, viewer, boundTenant, systemBypass));
      } catch (error) {
        runner.wakes?.discard();
        runner.signals?.discard();
        await client.query({ text: `ROLLBACK TO SAVEPOINT ${savepoint}`, values: [] });
        await client.query({ text: `RELEASE SAVEPOINT ${savepoint}`, values: [] });
        throw error;
      }
      await client.query({ text: `RELEASE SAVEPOINT ${savepoint}`, values: [] });
      runner.wakes?.release();
      runner.signals?.release();
      return out;
    },
  }) as unknown as OrmTx<R>;
}

/**
 * An ORM's or a transaction's references and attachments members, when its
 * database declares them (D154), over target itself: its raw query, its
 * repositories, which read as its viewer, and its transaction.
 */
function withRowFeatures<T extends object>(orm: OrmDefinition, viewer: Viewer, boundTenant: TenantContext | undefined, systemBypass: boolean, target: T): T {
  if (!orm.references && !orm.attachments) return target;
  const members = rowFeatureMembers(rowFeatureHost(orm, viewer, boundTenant, systemBypass, target));
  if (members.references) refuseLinkWrites(members.references, ['add', 'remove'], 'references', viewer);
  if (members.attachments) refuseLinkWrites(members.attachments, ['begin', 'complete', 'caption', 'detach', 'file', 'release', 'pending', 'processed'], 'files', viewer);
  return Object.assign(target, members);
}

/** Has the writes of a row feature refuse a share link alone (#1360), as the repositories' do. */
function refuseLinkWrites<T extends object>(feature: T, writes: readonly (keyof T & string)[], what: string, viewer: Viewer): void {
  for (const name of writes) {
    const write = feature[name] as unknown as (...args: unknown[]) => Promise<unknown>;
    (feature as Record<string, unknown>)[name] = async (...args: unknown[]) => {
      if (linkViewer(viewer)) throw new AccessRefusedError(`a share link changes no ${what}`);
      return write.apply(feature, args);
    };
  }
}

function rowFeatureHost(orm: OrmDefinition, viewer: Viewer, boundTenant: TenantContext | undefined, systemBypass: boolean, target: object): RowFeatureHost {
  const self = target as unknown as Record<string, unknown> & {
    transaction<T>(fn: (tx: object) => Promise<T>): Promise<T>;
    readonly actingUser: string | undefined;
  };
  return {
    dialect: orm.dialect ?? 'postgres',
    ...(orm.database ? { database: orm.database } : {}),
    ...(orm.references ? { references: orm.references } : {}),
    ...(orm.attachments ? { attachments: orm.attachments } : {}),
    async query(text, values) {
      const result = await heldQuery(self, text, values);
      return { rows: result.rows, rowCount: result.rowCount ?? 0 };
    },
    repository: member => self[member] as ReturnType<RowFeatureHost['repository']>,
    async requireWrite(member, key) {
      const repository = self[member] as { [REQUIRE_WRITE](id: unknown): Promise<void> } | undefined;
      if (!repository) throw new Error(`orm: no repository ${member}`);
      await repository[REQUIRE_WRITE](key);
    },
    transaction: fn => self.transaction(tx => fn(rowFeatureHost(orm, viewer, boundTenant, systemBypass, tx))),
    actingUser: () => self.actingUser,
    sees: () => (viewer === CALLER ? currentAccess() ?? ALL : viewer),
    tenantScope: () => effectiveTenantOf(boundTenant, systemBypass),
    notFound: message => new NotFoundError(message),
  };
}

/**
 * The repositories of a database's tables over pool, as its types package's
 * ./orm entry describes them, acting as the user options names, or as the
 * user it is when a string, or as no one for null; with no user, as the
 * caller of the operation being run (D87). runtime is what the dialect's
 * entry gives (OrmRuntime): ./postgres's ormOf and ./d1's and ./sqlite's
 * sqliteOrm call it, and createOrm there with the definitions and types the
 * result. The field keys are read once, and a malformed secret throws
 * FieldEncryptionError here.
 */
export function ormOfRuntime<R>(pool: OrmPool, orm: OrmDefinition, runtime: OrmRuntime, options?: string | null | OrmOptions): Orm<R> {
  const opts: OrmOptions = typeof options === 'object' && options !== null ? options : { user: options };
  // A schema that is no schema's name throws here, before any statement.
  const bound = schemaBound(pool, orm, opts);
  const keys = opts.fieldKeys === undefined ? undefined : keyringOf(opts.fieldKeys, runtime);
  // A system actor that is no UUID throws here, not at a job's first write.
  systemActorOf(orm);
  // The schema a committed transaction's behavior queues are reported in is
  // the one the ORM is bound to, and none for an ORM bound to none.
  const schema = boundSchemaOf(bound);
  const opened: OpenedRuntime = {
    ...runtime,
    ...(opts.permissionsLookup ? { permissionsLookup: opts.permissionsLookup } : {}),
    ...(opts.formulas ? { formulas: { evaluator: opts.formulas, caller: opts.formulasCaller ?? FORMULAS_CALLER } } : {}),
    wake: { ...(opts.onBehaviorWake ? { hook: opts.onBehaviorWake } : {}), ...(schema !== undefined ? { schema } : {}) },
    ...(opts.onBehaviorSignals ? { signalHook: opts.onBehaviorSignals } : {}),
  };
  return ormWith<R>(bound, orm, opened, opts.user === undefined ? CALLER : userOf(opts.user), keys, opts.rules, undefined, opts.user === undefined ? CALLER : viewerOf(orm, opts.user));
}

/** What an ORM was opened with beside its dialect's runtime: the permissions lookup its options name, what its formulas are settled with, and what its behavior queues and signals are reported with. */
type OpenedRuntime = OrmRuntime & {
  readonly permissionsLookup?: PermissionsLookup;
  readonly formulas?: FormulaSettling;
  readonly wake?: WakeReport;
  readonly signalHook?: BehaviorSignalHook;
};

/**
 * The pool an ORM runs on (#1094): pool itself for options that name no
 * schema, else pool bound to the schema (schemaPool), every statement of
 * which runs in a transaction that sets its search_path first. Throws
 * SchemaBindingError for a schema member that is undefined, null, empty or
 * no schema's name, for requireSchema with no schema, and for a definition
 * or a pool of SQLite's.
 */
function schemaBound(pool: OrmPool, orm: OrmDefinition, opts: OrmOptions): OrmPool {
  const named = Object.hasOwn(opts, 'schema');
  // No list, null or an empty one is the schema alone: today's binding.
  const given = opts.extensionSchemas as unknown;
  const extended = given !== undefined && given !== null && !(Array.isArray(given) && given.length === 0);
  if (!named && opts.requireSchema !== true && !extended) return pool;
  if (orm.dialect === 'sqlite' || pool.sqlite !== undefined) {
    throw new SchemaBindingError('unsupported', 'orm: SQLite has no schemas, so its repositories are bound to none: open them without schema, extensionSchemas and requireSchema');
  }
  // With requireSchema alone, a pool schemaPool bound names the schema, and its extension schemas.
  const schema = named ? opts.schema : boundSchemaOf(pool);
  if (extended && (schema === undefined || schema === null)) {
    throw new SchemaBindingError('unsupported', 'orm: extension schemas follow a schema on the search_path, and none was given; name the schema they serve');
  }
  // Options that name none take a bound pool's own.
  const extensionSchemas = extended ? opts.extensionSchemas : boundExtensionSchemasOf(pool);
  return schemaPool(pool, schema as string, { extensionSchemas });
}

/** The keyring of keys: already read, read by the runtime's parseFieldKeys, or parsed via WebCrypto (./fieldcrypt-web). */
function keyringOf(keys: FieldKeys, runtime: OrmRuntime): FieldKeyringLike {
  if (isFieldKeyring(keys)) return keys;
  if (runtime.parseFieldKeys) return runtime.parseFieldKeys(keys);
  return parseWebFieldKeys(keys);
}

function ormWith<R>(
  pool: OrmPool,
  orm: OrmDefinition,
  runtime: OpenedRuntime,
  acting: Acting,
  keys: FieldKeyringLike | undefined,
  rules: RulesCore | undefined,
  behaviorCaller: CoreCaller | undefined,
  viewer: Viewer = CALLER,
  boundTenant: TenantContext | undefined = undefined,
  systemBypass = false
): Orm<R> {
  const runner: Runner = {
    queryable: pool,
    inTransaction: false,
    orm,
    pool,
    types: runtime.types,
    sqlite: pool.sqlite,
    permissionsLookup: runtime.permissionsLookup,
    formulas: runtime.formulas,
    wake: runtime.wake,
    signalHook: runtime.signalHook,
  };
  const query = queryOf(orm, runner, acting, keys);
  return withRowFeatures(orm, viewer, boundTenant, systemBypass, {
    [ORM_DIALECT]: orm.dialect ?? 'postgres',
    [ORM_NO_TRANSACTIONS]: pool.sqlite?.noTransactions,
    [ORM_TENANT]: { tenant: boundTenant, bypass: systemBypass },
    [ORM_DEFINITION]: orm,
    [ORM_ACTS_AS_LINK]: () => linkViewer(viewer),
    [ORM_CALLED]: (principal: Actor | null) => ormWith<R>(pool, orm, runtime, userCalling(principal), keys, rules, behaviorCaller, accessCallerOf(principal), boundTenant, systemBypass),
    [ORM_VOUCHED]: (principal: Actor) => ormWith<R>(pool, orm, runtime, userCalling(principal), keys, rules, behaviorCaller, ALL, boundTenant, systemBypass),
    [ORM_MENTIONS](this: object, type: string, key: unknown) {
      return mentionsFor(this, type, key);
    },
    [ORM_ACCESS](this: object, type: string, key: unknown) {
      return accessFor(this, type, key);
    },
    [ORM_HELD_QUERY]: async (text: string, values: readonly unknown[]) => {
      const local = tenantLocalConfig(orm, effectiveTenantOf(boundTenant, systemBypass));
      if (!local) return query(text, values);
      return inTransaction(pool, 'BEGIN', client => queryOf(orm, { ...runner, queryable: client, inTransaction: true }, acting, keys)<Record<string, unknown>>(text, values), local);
    },
    ...repositories(orm, runner, acting, keys, rules, behaviorCaller, viewer, boundTenant, systemBypass),
    ...declaredQueries(orm, runner, viewer, boundTenant, systemBypass),
    get actingUser() {
      return actingUser(acting);
    },
    withUser: (id: string | null | undefined) => ormWith<R>(pool, orm, runtime, userOf(id), keys, rules, behaviorCaller, viewerOf(orm, id), boundTenant, systemBypass),
    as: (principal: Actor | null | undefined) => ormWith<R>(pool, orm, runtime, userActing(principal), keys, rules, behaviorCaller, accessCallerOf(principal), boundTenant, systemBypass),
    asSystem: () => ormWith<R>(pool, orm, runtime, systemActorOf(orm).id, keys, rules, behaviorCaller, ALL, boundTenant, true),
    inTenant: (tenant: TenantContext) => ormWith<R>(pool, orm, runtime, acting, keys, rules, behaviorCaller, viewer, requireValidTenant(tenant), systemBypass),
    withBehaviorCaller: (caller: CoreCaller | null) => ormWith<R>(pool, orm, runtime, acting, keys, rules, caller ?? undefined, viewer, boundTenant, systemBypass),
    async transaction<T>(fn: (tx: OrmTx<R>) => Promise<T>, options?: TransactionOptions): Promise<T> {
      const local = tenantLocalConfig(orm, effectiveTenantOf(boundTenant, systemBypass));
      return inTransaction(
        pool,
        beginStatement(options),
        (client, wakes, signals) =>
          fn(
            txOf<R>(
              orm,
              { types: runtime.types, sqlite: pool.sqlite, permissionsLookup: runtime.permissionsLookup, formulas: runtime.formulas, wake: runtime.wake, wakes, signalHook: runtime.signalHook, signals },
              client,
              acting,
              keys,
              rules,
              behaviorCaller,
              0,
              viewer,
              boundTenant,
              systemBypass
            )
          ),
        local,
        runtime.wake,
        runtime.signalHook
      );
    },
    query,
    exec: async (text: string, values?: readonly unknown[]) => (await query(text, values)).rowCount ?? 0,
  }) as unknown as Orm<R>;
}
