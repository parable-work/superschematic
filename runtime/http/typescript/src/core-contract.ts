// Generated from superschematic-rules by tests/contract_vectors.rs. DO NOT EDIT.
// UPDATE_RULES_CONTRACT=1 cargo test -p superschematic-rules --test contract_vectors

/**
 * What a command does.
 */
export type Action =
  | { readonly kind: 'define' }
  | { readonly kind: 'publish'; readonly from?: TypeSpec | null }
  | { readonly kind: 'create'; readonly id?: string | null; readonly own?: Readonly<Record<string, unknown>>; readonly params?: Readonly<Record<string, unknown>> }
  | { readonly kind: 'update'; readonly key: string; readonly patch: Readonly<Record<string, unknown>>; readonly listOps?: Readonly<Record<string, ListOp>> }
  | { readonly kind: 'delete'; readonly key: string }
  | { readonly kind: 'restore'; readonly key: string; readonly patch?: Readonly<Record<string, unknown>> }
  | { readonly kind: 'operation'; readonly key: string; readonly useId: string; readonly operation: string; readonly params?: unknown }
  | { readonly kind: 'tableOperation'; readonly useId: string; readonly operation: string; readonly params?: unknown }
  | { readonly kind: 'deadline'; readonly key: string; readonly useId: string; readonly name: string; readonly at: number; readonly payload?: unknown }
  | { readonly kind: 'change'; readonly key: string; readonly change: RowChange }
  | { readonly kind: 'read'; readonly key: string }
  | { readonly kind: 'signal'; readonly key: string; readonly useId: string; readonly name: string; readonly data?: unknown }
  | { readonly kind: 'namespaceOperation'; readonly behavior: string; readonly operation: string; readonly params?: unknown };

/**
 * Where a use is anchored.
 */
export type Anchor =
  | 'type'
  | { readonly field: string };

/**
 * The host's answer to one request, of the variant the request asks for.
 */
export type Answer =
  | { readonly row: Row | null }
  | { readonly hasRows: boolean }
  | { readonly spec: TypeSpec | null }
  | { readonly subRows: readonly SubRow[] }
  | { readonly count: number }
  | { readonly linked: LinkedRows }
  | { readonly sharedRow: SharedRow | null }
  | { readonly specs: readonly TypeSpec[] }
  | { readonly permissions: Readonly<Record<string, readonly string[]>> };

/**
 * One answered request, and how many locks the host held when it made the
 * read.
 */
export interface Answered {
  readonly request: ReadRequest;
  readonly answer: Answer;
  /**
   * The number of locks the host held when it made the read. An answer
   * made under fewer locks than the host holds now was made before a
   * lock, and the core asks for the read again.
   */
  readonly held?: number;
}

/**
 * What the host has answered so far for one command: each request with
 * its answer, and the lock keys it holds, in the order it took them. A
 * host starts a command with none, adds what each step asks for, and
 * starts again with none when it runs the command again from fresh state
 * (a version that did not match). The core decides only on the answers
 * made under every lock the host holds ([`Answers::get`]).
 */
export interface Answers {
  readonly reads?: readonly Answered[];
  readonly locks?: readonly LockKey[];
}

/**
 * How the host authenticated a caller for one call (D200). The core
 * trusts the host's report as it trusts the subject.
 */
export interface Assurance {
  /**
   * When the caller's session last signed in, in epoch milliseconds.
   */
  readonly signedInAt?: number;
  /**
   * Whether the caller proved user verification for this call: a
   * passkey assertion with the UV flag, over a challenge bound to the
   * request. It counts as a sign-in at the call's time.
   */
  readonly userVerified?: boolean;
}

/**
 * Who makes the call: a subject and the permissions it holds. A service
 * standing in for an end user (D37) holds none, so a behavior that asks
 * whether it holds a permission is told no.
 */
export interface Caller {
  readonly subject: string;
  readonly permissions?: readonly string[];
  /**
   * True when no end user came with the call: the principal is a
   * service's own.
   */
  readonly standsIn?: boolean;
  /**
   * The subject the caller acts for (D77): an agent's principal acting
   * for a person, which Provenance records beside who wrote a field
   * (D73). `None` for a caller that acts for no one.
   */
  readonly actingFor?: string;
  /**
   * What the caller is (D156): `user`, `party`, `agent` or `extension`,
   * or of a host whose rows an audience may open to people outside it
   * (#1360), `guest`, or `link`, a share link with nobody signed in.
   * `None` reads as a user, as every host's caller did before D200.
   */
  readonly kind?: string;
  /**
   * What the subject it acts for is, in the words of `kind`. `None`
   * reads as a user: the engine's caller names the subject alone (D77).
   */
  readonly actingForKind?: string;
  /**
   * The Agent whose run the caller is (D158, D200). Each run is a
   * principal of its own, so a rule that asks "the same Agent" reads
   * this. `None` for a caller that is no agent run, or whose host does
   * not say.
   */
  readonly agent?: string;
  /**
   * The ids of the teams the caller belongs to, directly or through
   * another team (#735), as the host's authentication resolved them: an
   * audience that names a team admits its members (D156). Empty for a
   * host that resolves none.
   */
  readonly teams?: readonly string[];
  /**
   * How the host authenticated the caller for this call (D200), which an
   * Approvals requirement's proof reads. `None` when the host reports
   * nothing, which proves nothing.
   */
  readonly assurance?: Assurance;
  /**
   * The channel kind the call came over (D157, #606): `sms`, `email` or
   * another a channel adapter names, for a reply or an inbound message
   * the host runs as its sender, which Comments records as a message's
   * `via`. `None` for a call over the host's own API, which names none.
   */
  readonly channel?: string;
  /**
   * True when `permissions` are the answers of a matcher of the host's
   * own (D103): each permission the host asked its matcher about and
   * was granted, and no other. The core then holds the caller to those
   * names alone, by equality, and asks its own matcher nothing
   * ([`Caller::holds`]): a permission the host did not ask about is one
   * the caller does not hold, so the core never admits what the host's
   * matcher would refuse.
   */
  readonly exactPermissions?: boolean;
}

/**
 * Everything one command changes, and what it returns.
 */
export interface ChangeSet {
  /**
   * The rows the command writes, each held to its own version: the
   * command's own row first, when it writes it, then each other row in
   * the order the run reached it. The rows a delete, a restore or a
   * purge takes along ([`crate::Behavior::along`], #1360) come before the
   * command's own, the farthest first, so a row goes before the row it
   * points at;
   * a host tells the command's own by its type and key, never by its
   * place. Empty for a command that writes no row (a read-only
   * operation, the define and publish checks).
   */
  readonly rows: readonly RowWrite[];
  /**
   * Sub-table row writes, in the order the behaviors made them.
   */
  readonly subRows: readonly SubRowWrite[];
  /**
   * Writes of rows of the uses' shared tables, kept for a type's table
   * as a whole ([`crate::TableDecl::shared`]), in the order the behaviors
   * made them: an insert of a key the table does not hold, and an update
   * held to the version the host read the row at. The host applies each
   * held to one row, so one a concurrent writer moved, or inserted first,
   * runs the command again from fresh state, as a row write held to its
   * version does. Absent in JSON when there are none.
   */
  readonly sharedRows?: readonly SharedRowWrite[];
  /**
   * The events the behaviors emitted about rows, in the order they
   * emitted them ([`crate::Cx::emit`], D104): the host writes each to the
   * event queue of its row's table in the change set's transaction, with
   * the command's time, the row's delete included, and refuses as
   * internal a change set with one for a table that keeps no event queue.
   */
  readonly events: readonly OutboxEvent[];
  /**
   * Deadlines to arm or clear, in order: a later entry for the same row,
   * use and name replaces an earlier one.
   */
  readonly deadlines: readonly DeadlineChange[];
  /**
   * The signals the command sends (D77's primitive 2), in the order it
   * sent them: a caller's ([`crate::Action::Signal`]) or an operation's
   * ([`crate::Cx::signal`]). They are ephemeral: the host stores none,
   * publishes each to the event streams open on its row once the change
   * set's transaction commits, stamped with the caller's subject and the
   * command's time, and drops them when it rolls back. Delivery is at
   * most once and in no order with the events. Absent in JSON when there
   * are none.
   */
  readonly signals?: readonly Signal[];
  /**
   * Governance decision receipts emitted by behaviors (e.g. Approvals on
   * gated transitions, #925). The host signs each with its configured key
   * and persists it inside the change set's transaction. Absent in JSON
   * when there are none.
   */
  readonly receipts?: readonly DecisionReceipt[];
  /**
   * What the call returns: an operation's result, null for the rest.
   */
  readonly result: unknown;
}

/**
 * What a command was refused for: the engine's codes that the core or a
 * host's adapter produces, and `behavior_error` for a defect.
 */
export type Code =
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

/**
 * One command: who calls, when, what, and the host's id for the request.
 * It may gain members, so a host builds it with [`Command::new`].
 */
export interface Command {
  readonly caller: Caller;
  /**
   * The time the command runs at, in epoch milliseconds: what a
   * behavior's context answers for now.
   */
  readonly now: number;
  readonly action: Action;
  /**
   * The host's id for the request: unique per command, and the same
   * each time the host runs the command again, after a read, a lock or
   * a row that moved. The keys a behavior makes (`Cx::new_key`) are
   * derived from it, so a run again makes the same keys. Empty when the
   * host gives none, and then a behavior that makes a key is refused.
   */
  readonly request?: string;
  /**
   * The caller's preconditions (D16, D104): each use's entry by its use
   * id (an implements use's id is its behavior's name: `{ "Lease": {
   * "token": 3 } }`), checked against the use's behavior before the row
   * is read, and handed to that use's guard as the request's
   * precondition ([`crate::View::precondition`]). Only an update, a
   * delete, a restore and an operation present them; empty for none.
   */
  readonly preconditions?: Readonly<Record<string, unknown>>;
  /**
   * The namespace the command runs in; absent or empty reads as `default`.
   */
  readonly namespace?: string;
}

/**
 * A condition on a sub-table's rows (D103: a sub-table's rows by a
 * condition, #588): the ORM's filter (D90, D99) over the table's declared
 * fields, its key's among them, each member a field and its tests, every
 * test of every member ANDed. A test's operand is a value, never null:
 */
export type Condition = Readonly<Record<string, Readonly<Record<string, unknown>>>>;

/**
 * Where a page of a [`ReadRequest::Below`] starts (#1360): the distance
 * and the key of the last row before it, in the walk's order, by distance
 * and then key.
 */
export interface Cursor {
  readonly depth: number;
  readonly key: string;
}

/**
 * A deadline of a row a use arms or clears. A deadline is named by its
 * row, its use and its name; arming one that is armed moves it. The list
 * of kinds is open, so a host matches it with a fallback arm.
 */
export type DeadlineChange =
  | { readonly kind: 'arm'; readonly row: RowRef; readonly useId: string; readonly name: string; readonly at: number; readonly payload: unknown }
  | { readonly kind: 'clear'; readonly row: RowRef; readonly useId: string; readonly name: string };

/**
 * One deadline of a use, by the use's id and the deadline's name.
 */
export interface DeadlineRef {
  readonly useId: string;
  readonly name: string;
}

/**
 * A structured decision receipt emitted by a governance behavior (e.g.
 * Approvals on gated transitions, #925). The pure core populates every
 * deterministic field; the host signs with `signingKeyEnv` (when configured)
 * and persists the row to `table` atomically inside the transaction (accepted)
 * or in an independent audit transaction (refused).
 */
export interface DecisionReceipt {
  /**
   * Append-only table configured on the gate (`receipts.table`).
   */
  readonly table: string;
  /**
   * Optional env var name holding the Ed25519 signing seed (`receipts.signingKeyEnv`).
   */
  readonly signingKeyEnv?: string;
  /**
   * Logical scope identifier (empty if derived by the host from tenant/global).
   */
  readonly scopeId?: string;
  /**
   * Target entity type name.
   */
  readonly targetType: string;
  /**
   * Target entity key.
   */
  readonly targetId: string;
  /**
   * Gated operation name (e.g. `Workflow.transition:merged`).
   */
  readonly operation: string;
  /**
   * Decision outcome: `"accepted"` or `"refused"`.
   */
  readonly outcome: string;
  /**
   * Canonical snapshot of evaluated rules (floor + requirements + pinned state).
   */
  readonly ruleSnapshot: unknown;
  /**
   * Canonical snapshot of evaluated evidence (sign-offs, assurances, missing items).
   */
  readonly evidenceSnapshot: unknown;
  /**
   * Acting principal subject.
   */
  readonly actorId: string;
  /**
   * Delegated principal subject when acting for a person.
   */
  readonly actingForId?: string | null;
  /**
   * Command timestamp in epoch milliseconds.
   */
  readonly createdAtMs: number;
}

/**
 * One own field of a type: its name, its IR type's name, whether its
 * values are instants, and the to-one relation whose key it holds.
 */
export interface FieldSpec {
  readonly name: string;
  /**
   * Its IR type's name (`string`, `Temporal.DateTime`).
   */
  readonly type: string;
  /**
   * Whether its values are instants: epoch milliseconds from a table's
   * adapter, or the ISO 8601 text an engine schema's date-time holds.
   */
  readonly dateTime?: boolean;
  /**
   * The to-one relation whose target's key the field holds; `None` for
   * a field that holds no key.
   */
  readonly relation?: RelationSpec;
  /**
   * The field's JSON Schema, which a host gives for a field a behavior
   * hands a model (D73: the output a deriver asks for a field Derived
   * derives) and the core holds a value of it to; `None` where the host
   * gives none.
   */
  readonly schema?: unknown;
  /**
   * Whether a copy of a row leaves the field out (#1360): the key, a
   * field a write stamps, one of the audience's, a unique one, one the
   * database computes.
   */
  readonly uncopied?: boolean;
  /**
   * Whether the field names the row's owner, of its own and not a stamp
   * (`@audience`'s `owner`): a copy of a row belongs to who makes it, so
   * it holds the command's caller there (#1360).
   */
  readonly owner?: boolean;
  /**
   * Whether restoring an earlier version of a row leaves the field as it
   * is, and refuses to be asked for it (Revisions' restoreRevision,
   * #1360): the key, a field a write stamps or the database computes, one
   * of the audience's, its owner, the relation an audience comes from and
   * a tree's parent, so a restore changes neither who may read the row
   * nor where it sits.
   */
  readonly unrestored?: boolean;
  /**
   * Whether the field takes no null: a restore of a version that holds no
   * value of it leaves the row's (#1360). A host gives it where it gives
   * `unrestored`, for a type that composes Revisions.
   */
  readonly required?: boolean;
  /**
   * Whether every value of the field is an object or a list, and none a
   * text: a store with no type for either keeps one as its JSON text,
   * and its adapter gives the text, which a behavior that hands what a
   * value holds to a function reads (Formulas, #1314), and one that
   * reads a member of it or merges into it (Retries, #1260). A host
   * gives it for the types of a schema with formulas and for the fields
   * a Retries names, unless it reads such a value itself.
   */
  readonly structured?: boolean;
  /**
   * Whether the field is a `Secret<T>`, which no operation's result holds:
   * an operation that answers a row's own fields as they were or would be
   * leaves its value out (Revisions' history and proposals).
   */
  readonly secret?: boolean;
}

/**
 * A row with its key, as a linked read answers it.
 */
export interface KeyedRow {
  readonly key: string;
  readonly row: Row;
  /**
   * With a read across a table ([`ReadRequest::Rows`], D104), the rows
   * of each sub-table it names, by use id and then the table's declared
   * name, each table's rows in key order (by code point), an empty list
   * for a row that has none; empty, and absent in JSON, for a linked or
   * a holding read.
   */
  readonly tables?: Readonly<Record<string, Readonly<Record<string, readonly SubRow[]>>>>;
  /**
   * With a walk ([`ReadRequest::Above`], [`ReadRequest::Below`], #1360),
   * how many steps the row is from the row the walk starts at: 1 for its
   * parent or a child. Absent for every other read.
   */
  readonly depth?: number;
}

/**
 * One page of the rows of a type whose own field holds a key, whose use's
 * owned field holds a value, or whose own fields hold the values a read
 * across the table names, each with
 * its key, in key order, and whether more follow it. A type the host does
 * not have answers no rows. The core's rules never depend on the order; a
 * host orders by its key column (the reference host by code point). A walk
 * (#1360) is the exception: its rows come nearest first, which its order
 * and its cursor say.
 */
export interface LinkedRows {
  readonly rows: readonly KeyedRow[];
  readonly more: boolean;
}

/**
 * A concurrent-safe list delta for one own list field on [`Action::Update`]
 * (#814): ids to add, ids to remove, and an optional ceiling on the
 * resulting length.
 */
export interface ListOp {
  readonly add?: readonly string[];
  readonly remove?: readonly string[];
  readonly max?: number;
}

/**
 * A key the host locks before it answers the reads a rule across rows
 * decides on: on Postgres a transaction's advisory lock, on SQLite and D1
 * the one writer that already holds (D103). The text is the behavior's
 * logical name for what it serializes (`Stock/sku-1`); the host hashes or
 * maps it as its locks need.
 */
export type LockKey = string;

/**
 * An event a behavior emits about a row, which the host writes to the
 * event queue of the row's table in the change set's transaction (D103,
 * D104), each message the row's key, the use, the kind, the command's time
 * and the payload, for a worker of the API to hand to the project's
 * handler: the row it is about, its kind, the use that emitted it and its
 * payload. Its kind is one the behavior's declaration lists
 * ([`crate::Declaration::events`]); the core refuses another as a defect.
 */
export interface OutboxEvent {
  readonly row: RowRef;
  readonly kind: string;
  readonly useId: string;
  readonly payload: unknown;
}

/**
 * A command's outcome: a refusal, or a change set to apply (boxed, so a
 * step stays small).
 */
export type Outcome =
  | { readonly refused: Refusal }
  | { readonly changed: ChangeSet };

/**
 * What the core asks the host to read. The list grows as behaviors need
 * more (a sub-table's rows by a condition, #588, and their count, #587),
 * so a host matches it with a fallback arm.
 */
export type ReadRequest =
  | { readonly kind: 'row'; readonly type: string; readonly key: string; readonly asCaller?: boolean; readonly write?: boolean; readonly deleted?: boolean }
  | { readonly kind: 'hasRows'; readonly type: string }
  | { readonly kind: 'spec'; readonly type: string }
  | { readonly kind: 'subRows'; readonly type: string; readonly key: string; readonly useId: string; readonly table: string; readonly where?: Condition; readonly after?: string; readonly descending?: boolean; readonly limit?: number; readonly without?: readonly string[] }
  | { readonly kind: 'count'; readonly type: string; readonly key: string; readonly useId: string; readonly table: string; readonly where?: Condition }
  | { readonly kind: 'linked'; readonly type: string; readonly field: string; readonly key: string; readonly after?: string; readonly limit: number; readonly asCaller?: boolean }
  | { readonly kind: 'holding'; readonly type: string; readonly useId: string; readonly field: string; readonly value: unknown; readonly after?: string; readonly limit: number }
  | { readonly kind: 'rows'; readonly type: string; readonly equal?: Readonly<Record<string, unknown>>; readonly tables?: readonly TableRef[]; readonly after?: string; readonly limit: number }
  | { readonly kind: 'rowsAsCaller'; readonly type: string; readonly equal?: Readonly<Record<string, unknown>>; readonly tables?: readonly TableRef[]; readonly after?: string; readonly limit: number }
  | { readonly kind: 'neighbor'; readonly type: string; readonly useId: string; readonly field: string; readonly equal?: Readonly<Record<string, unknown>>; readonly value: unknown; readonly side: Side; readonly except?: readonly string[] }
  | { readonly kind: 'above'; readonly type: string; readonly field: string; readonly key: string; readonly depth: number; readonly asCaller?: boolean }
  | { readonly kind: 'below'; readonly type: string; readonly field: string; readonly key: string; readonly depth: number; readonly after?: Cursor; readonly limit: number; readonly asCaller?: boolean; readonly write?: boolean; readonly deleted?: boolean }
  | { readonly kind: 'sharedRow'; readonly type: string; readonly useId: string; readonly table: string; readonly key: string }
  | { readonly kind: 'composing'; readonly behavior: string }
  | { readonly kind: 'permissions'; readonly subjects: readonly string[]; readonly agents?: readonly string[] };

/**
 * A refused command.
 */
export interface Refusal {
  readonly code: Code;
  /**
   * The HTTP status: the code's.
   */
  readonly status: number;
  /**
   * The engine's class for the refusal: `EngineError`,
   * `BehaviorVetoError`, `SchemaDocumentError`, `InstanceValidationError`,
   * `OperationParamsError`, `CreateParamsError`, `PreconditionsError`,
   * `IncompatibleChangeError`, `BehaviorError`, or `Error` for an internal
   * failure.
   */
  readonly class: string;
  readonly message: string;
  /**
   * The class's members beyond the code and the message, as the
   * scenario corpus records them; `None` for a plain `EngineError`.
   * Boxed, so a result that may hold a refusal stays small.
   */
  readonly details?: Readonly<Record<string, unknown>>;
}

/**
 * A to-one relation an own field holds the key of, as the core's spec
 * names it: the relation field's name and its target type.
 */
export interface RelationSpec {
  /**
   * The relation field's name (`project`).
   */
  readonly name: string;
  /**
   * The type it points at (`Project`).
   */
  readonly type: string;
}

/**
 * One row as the host read it: its own fields, each use's owned fields by
 * use id, and the version its writes are held to (D103: the column
 * `@optimistic` keeps).
 */
export interface Row {
  /**
   * The author's fields, by field name.
   */
  readonly own?: Readonly<Record<string, unknown>>;
  /**
   * The behaviors' fields: by use id, then by the field's declared name.
   * A field with no value is absent or null.
   */
  readonly owned?: Readonly<Record<string, Readonly<Record<string, unknown>>>>;
  readonly version: number;
}

/**
 * A write of a row the table's change trigger wrote to the outbox (D103):
 * what it did, when (epoch milliseconds, the database's clock), and the row
 * before it (none for an insert) and after it (none for a delete).
 */
export interface RowChange {
  readonly write: WriteKind;
  readonly at: number;
  readonly before?: RowImage;
  readonly after?: RowImage;
  /**
   * Where a command that ran the write before left off, as its result
   * gave it (`{ "resume": ... }`): a write that concerns more rows than
   * one command writes ([`crate::Behavior::concerns`]) is run again with
   * it, until a result gives none. Absent for the first command.
   */
  readonly resume?: unknown;
}

/**
 * A row's fields as a write found or left them: its own fields by name and
 * its uses' owned fields by use id and declared name, a field with no
 * value absent.
 */
export interface RowImage {
  readonly own?: Readonly<Record<string, unknown>>;
  readonly owned?: Readonly<Record<string, Readonly<Record<string, unknown>>>>;
}

/**
 * A row a change set names: its type and its key. The key is `None` only
 * for the row a create without an id makes, which the host keys as its
 * layout does; every entry that names the row so is that row's.
 */
export interface RowRef {
  readonly type: string;
  readonly key?: string | null;
}

/**
 * The write of one row. The list of kinds is open, so a host matches it
 * with a fallback arm.
 */
export type RowWrite =
  | { readonly kind: 'create'; readonly type: string; readonly key: string | null; readonly own: Readonly<Record<string, unknown>>; readonly owned: Readonly<Record<string, Readonly<Record<string, unknown>>>> }
  | { readonly kind: 'update'; readonly type: string; readonly key: string; readonly expectedVersion: number; readonly own: Readonly<Record<string, unknown>>; readonly whole?: readonly string[]; readonly owned: Readonly<Record<string, Readonly<Record<string, unknown>>>> }
  | { readonly kind: 'delete'; readonly type: string; readonly key: string; readonly expectedVersion: number; readonly owned?: Readonly<Record<string, Readonly<Record<string, unknown>>>> }
  | { readonly kind: 'restore'; readonly type: string; readonly key: string; readonly expectedVersion: number; readonly own: Readonly<Record<string, unknown>>; readonly whole?: readonly string[]; readonly owned: Readonly<Record<string, Readonly<Record<string, unknown>>>> }
  | { readonly kind: 'purge'; readonly type: string; readonly key: string; readonly expectedVersion: number }
  | { readonly kind: 'gone'; readonly type: string; readonly key: string; readonly keeps?: readonly DeadlineRef[] };

/**
 * One row of a use's shared table as the host read it
 * ([`ReadRequest::SharedRow`]): its key, its values by the declared field's
 * name, the key's field left out and a NULL column absent, and the version
 * its next write is held to, 1 when it was inserted and one more with each
 * update.
 */
export interface SharedRow {
  readonly key: string;
  readonly values?: Readonly<Record<string, unknown>>;
  readonly version: number;
}

/**
 * What happens to a row of a shared table. The list of kinds is open, so
 * a host matches it with a fallback arm.
 */
export type SharedRowChange =
  | { readonly kind: 'insert'; readonly values: Readonly<Record<string, unknown>> }
  | { readonly kind: 'update'; readonly expectedVersion: number; readonly values: Readonly<Record<string, unknown>> }
  | { readonly kind: 'delete'; readonly expectedVersion: number };

/**
 * One write of a row of a use's shared table: the type, the use that owns
 * the table, the table's declared name, and the row's key in it.
 */
export interface SharedRowWrite {
  readonly type: string;
  readonly useId: string;
  readonly table: string;
  readonly key: string;
  readonly change: SharedRowChange;
}

/**
 * The side of a value a [`ReadRequest::Neighbor`] reads on, in a field's
 * order (#1316).
 */
export type Side =
  | 'before'
  | 'after';

/**
 * A signal a command sends about a row (D77's primitive 2): the row, the
 * use whose behavior declares it, its name and its data, at most
 * [`MAX_SIGNAL_DATA_BYTES`] of compact JSON. The host publishes it after the
 * commit as the engine's stream message: `{ namespace, schema, instanceId,
 * behavior, name, data, from, at }`, `from` the caller's subject and `at`
 * the command's time.
 */
export interface Signal {
  readonly row: RowRef;
  readonly useId: string;
  readonly name: string;
  readonly data: unknown;
}

/**
 * What one run returns.
 */
export type Step =
  | { readonly read: readonly ReadRequest[] }
  | { readonly lock: readonly LockKey[] }
  | { readonly done: Outcome };

/**
 * One sub-table row as the host read it: its key and its values by the
 * declared field's name, the key's field left out, a NULL column absent.
 */
export interface SubRow {
  readonly key: string;
  readonly values?: Readonly<Record<string, unknown>>;
}

/**
 * What happens to a sub-table row. The list of kinds is open, so a host
 * matches it with a fallback arm.
 */
export type SubRowChange =
  | { readonly kind: 'insert'; readonly values: Readonly<Record<string, unknown>> }
  | { readonly kind: 'update'; readonly values: Readonly<Record<string, unknown>> }
  | { readonly kind: 'delete' };

/**
 * One write of a sub-table row: the row that owns it, the use that owns
 * the sub-table, the sub-table's declared name, and the row's key in it.
 */
export interface SubRowWrite {
  readonly row: RowRef;
  readonly useId: string;
  readonly table: string;
  readonly key: string;
  readonly change: SubRowChange;
}

/**
 * One sub-table of a use, as a read across a table names it (D104): the
 * use's id and the sub-table's declared name.
 */
export interface TableRef {
  readonly useId: string;
  readonly table: string;
}

/**
 * A type the core runs: its name, its uses in list order and its own
 * fields. Guards, validation, initializers and after-change hooks run in
 * the uses' order.
 */
export interface TypeSpec {
  readonly name: string;
  readonly uses?: readonly UseSpec[];
  /**
   * The type's own fields, by name: what a config that names a field is
   * held to (a Timers field start). Empty when the host gives none.
   */
  readonly fields?: readonly FieldSpec[];
  /**
   * Other types whose behaviors validate writes of this type's rows
   * (such as a type whose Approvals gate reads its requirements from
   * this type via `requirementsFrom`, #625). Empty for every other type.
   */
  readonly validatedBy?: readonly string[];
  /**
   * The types whose behaviors hear a write of this type's rows on the
   * rows of their own it concerns ([`crate::Behavior::hears`]), this type
   * among them when a behavior of its own does: what a Formulas lookup
   * and the row before are heard by (#1315). A host that computes it
   * asks [`crate::Core::hears`] of each type. Empty for every other
   * type.
   */
  readonly heardBy?: readonly string[];
}

/**
 * One behavior on a type: its name, its config and its anchor.
 */
export interface UseSpec {
  /**
   * The behavior's declared name (`Workflow`).
   */
  readonly behavior: string;
  /**
   * The config as the schema gives it; `None` when it gives none, which
   * the core checks as `{}` and refuses for a behavior that needs a
   * config (one that refuses `{}` for its shape). A config given as
   * JSON null is given.
   */
  readonly config?: unknown;
  readonly anchor?: Anchor;
}

/**
 * What a write did to a row (D103).
 */
export type WriteKind =
  | 'insert'
  | 'update'
  | 'delete';
