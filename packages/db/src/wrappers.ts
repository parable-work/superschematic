import type {
  ApprovalsGate,
  BehaviorConfigs,
  BudgetMeter,
  LeaseConfig,
  PresenceTransition,
  RetriesConfig,
  TimersDeadline,
  WorkflowOutcome,
  WorkflowTransition,
} from "@superschematic/schema";

// FK ON DELETE actions expressible on a relation. SET NULL clears the
// reference instead of deleting the row, so it needs a nullable foreign key
// column: the loader accepts it only on Nullable<Relation<T, ...>> (D83).
// SET DEFAULT restores the foreign key column's DEFAULT on delete, so a
// required relation needs Default<Relation<T, { onDelete: "SET DEFAULT" }>, V>
// (a nullable relation without a default resets to NULL).
export type OnDeleteAction = "CASCADE" | "RESTRICT" | "NO ACTION" | "SET NULL" | "SET DEFAULT";

/**
 * Pairs of fields that hold the same value on both rows of a link: the name of
 * a field of the class that holds the link, with the name of the target's.
 * A relation goes by its own name. `within: { problem: "problem" }` keeps a
 * reaction's message in the reaction's own problem.
 *
 * The foreign key holds each pair beside the reference, so a write on either
 * side that would part one is refused. Both fields of a pair are required,
 * since a database compares no pair with an empty one.
 */
export type Within<T> = { readonly [field: string]: 0 extends 1 & T ? string : Extract<keyof T, string> };

// Options carried by a relation's second type argument. onDelete controls the
// generated FK's ON DELETE action; omitting it keeps the default (CASCADE).
// within names the pairs of fields that both rows share.
export type RelationOptions<T = any> = { onDelete?: OnDeleteAction; within?: Within<T> };

// Opts is a constrained phantom: the `extends RelationOptions` bound gives the
// author typecheck and autocomplete on the option value, while the superschematic Go
// loader reads the actual value from the second type-argument node (mirroring
// Validate<T, C>). No embed is added because nothing reads a `__relationOpts`.
export type Relation<T, Opts extends RelationOptions<T> = {}> = T & { readonly __relation: true };

/** What a {@link ForeignKey} says of its link. */
export type ForeignKeyOptions<Target = any> = {
  /**
   * What a delete of the row that the ID names does: CASCADE deletes this row
   * too, RESTRICT and NO ACTION refuse the delete, SET NULL empties the ID,
   * which then is Nullable, and SET DEFAULT gives it its default. It has to be
   * written, since a row that goes with its creator is seldom what is meant.
   */
  readonly onDelete: OnDeleteAction;
  /**
   * The target's field that the ID holds, when it is not the key. The target
   * says that the value exists once, with @unique or a unique @index that
   * counts deleted rows.
   */
  readonly value?: 0 extends 1 & Target ? string : Extract<keyof Target, string>;
  /** The fields that hold the same value on both rows. */
  readonly within?: Within<Target>;
};
/**
 * A plain ID that the database holds to a row of `Target`, a table of the
 * same database: a write that names no row is refused, and a delete of the
 * row does what `onDelete` says.
 *
 * `createdBy: ForeignKey<Identity.UserID, User, { onDelete: "NO ACTION" }>`
 *
 * The field stays the ID that it is, under its own name, in every generated
 * type, and no read loads the row. A {@link Relation} is the related row
 * itself, which a read can include. An API's field that refers to a view is a
 * RefersTo.
 */
export type ForeignKey<T, Target, Opts extends ForeignKeyOptions<Target>> = T & { readonly __foreignKey: true };
// A field of the table T that a behavior's config reads a value of (D103,
// D104): one of T's own, or a to-one relation by its name or by the field
// that holds its key, its name and Id (authority or authorityId for
// authority: Relation<Authority>). A config reads the key, not the row it
// points at, so the loader reads the name as the key and either form loads
// to the same IR (#1129). Any name, for a T that is any.
export type FieldOf<T> = 0 extends 1 & T ? string : Extract<keyof T, string> | RelationKeyOf<T>;
// The names of T's to-one relations: authority for authority:
// Relation<Authority> or Nullable<Relation<Authority>>.
export type RelationNameOf<T> = {
  [K in Extract<keyof T, string>]-?: NonNullable<T[K]> extends { readonly __relation: true } ? K : never;
}[Extract<keyof T, string>];
// The fields that hold the keys of T's to-one relations: authorityId for
// authority.
export type RelationKeyOf<T> = `${RelationNameOf<T>}Id`;
// The rows of T whose relation points at this row.
export type HasMany<T> = T[] & { readonly __hasMany: true };
export type ManyToMany<T> = T[] & { readonly __manyToMany: true };
/**
 * How a new id is made: `version: 7` (RFC 9562) begins with the time in
 * milliseconds. Without the option an id is version 4, all random.
 */
export type AutoGenerateOptions = { readonly version?: 7 };
/**
 * The value is generated when a create sends none: by the column's DEFAULT,
 * or by the generated code where it makes the key before the insert.
 *
 * `AutoGenerate<Identity.UUID, { version: 7 }>` makes ids that begin with
 * the time, so new rows lie side by side in the key's index, which keeps
 * inserts into a large table fast. It promises no order: rows made before
 * have random ids, clocks differ, and a caller may send an id of its own.
 * Sort by `(createdAt, id)`. Whoever sees such an id reads when the row was
 * made, so an id that opens something by being known stays random, and the
 * build refuses the option on a `Secret`. The option only says how a new id
 * is made: a table may hold ids of both kinds, and may change between them.
 */
export type AutoGenerate<T, Opts extends AutoGenerateOptions = {}> = T & { readonly __autogen: true };
// The field is stored as JSONB.
export type JsonField<T> = T & { readonly __jsonField: true };
// The column holds the value encrypted with the DB service's field keys
// (outputs.sql.encryption, D85, #661): AES-256-GCM, bound to the table, the
// column and the row's key (v1 for strings, v2 with a type tag for other
// types). The ORMs encrypt it on write and decrypt it on read, and a read
// holds it as a SecretValue. Pair with @blindIndex for equality lookups.
export type Encrypted<T> = T & { readonly __encrypted: true };

// Workflow's config on a table (D103, D104): @superschematic/schema's
// WorkflowConfig, whose transitions may name who makes them (by), with the
// permission that moves a row past by (overridePermission), a move to the
// state the row is in answered as no change (repeat), and the states a
// transition leaves that still count as finished (finished, D113). An
// engine type's @behavior("Workflow", ...) takes the schema package's
// config, which has none of the four, and the build refuses them on it.
export interface WorkflowConfig extends Omit<BehaviorConfigs["Workflow"], "transitions"> {
  /** The moves the status may make. A state that no transition leaves is terminal. */
  readonly transitions: readonly WorkflowTransitionOn[];
  /** The permission that moves a caller past every transition's by; a transition's own permission is still needed. */
  readonly overridePermission?: string;
  /** "unchanged": a transition to the state the row is in answers { from, to, unchanged: true } and writes nothing; absent, it is the veto already_in_state. */
  readonly repeat?: "unchanged";
  /**
   * The outcome of each state it names that a transition leaves (D113):
   * such a state counts as finished for the rules that read an outcome,
   * Reactions' allTerminal and anyTerminal, as a terminal state does,
   * though a row may leave it. `finished: { done: "success" }` beside
   * `{ from: "done", to: "todo" }` lets a task be reopened and still close
   * its project. A terminal state's outcome is outcomes' to name.
   */
  readonly finished?: Readonly<Record<string, WorkflowOutcome>>;
  /**
   * A table of named states bound to the states (#817):
   * `named: { field: "state"; category: "category"; within: "team"; order: "position" }`
   * beside `state: Nullable<Relation<TeamState, { onDelete: "RESTRICT" }>>`.
   * transition takes state, a named state's key, in place of to: the row
   * moves to its category, under every guard a move meets, and takes it in
   * the same command. A move between two named states of one category
   * sets the relation alone. transition with to alone takes the category's
   * first named state by order, or none. An update may not set the
   * relation; a create may name a named state of the initial state's
   * category, and one of another category is refused. The build
   * requires the named table to freeze category (Constants) and the
   * relation to restrict a delete.
   */
  readonly named?: WorkflowNamedOn;
}

/** The table of named states a table's Workflow binds (#817). */
export interface WorkflowNamedOn {
  /** The to-one relation of the table to the table of named states. */
  readonly field: string;
  /** The field of the named states' table whose value is one of the Workflow's states. */
  readonly category: string;
  /** A to-one relation both tables hold: a row takes a named state of its own parent alone. */
  readonly within?: string;
  /** The field of the named states' table that orders a category's named states; key order when absent. */
  readonly order?: string;
}

/**
 * One move a table's Workflow may make, or several written as one (D109):
 * @superschematic/schema's WorkflowTransition, whose from and to may each
 * list states, and who may make it.
 */
export interface WorkflowTransitionOn extends Omit<WorkflowTransition, "from" | "to"> {
  /**
   * The state the row is in, or a list of them: a transition from each.
   * `{ from: ["backlog", "todo"], to: "started" }` is two transitions, each
   * with this one's permission and by.
   */
  readonly from: string | readonly string[];
  /**
   * The state the row moves to, or a list of them: a transition to each.
   * A state both lists hold moves to the others and not to itself, so the
   * same list in from and to is every move among its states.
   */
  readonly to: string | readonly string[];
  /**
   * The row's own fields that hold a subject (string, Identity.UUID or
   * Identity.UserID), createdBy among them, and seats of the table's Seats,
   * each as "seat:<name>" (D104): only a caller who is the subject one of
   * the fields holds, or who is seated in one of the seats, makes the
   * transition, with its permission too when it names one. A field is only
   * as strong as its writes, and a seat as its take permission: keep the
   * field out of any input a caller who should not make the move may write,
   * and name a take permission for the seat.
   */
  readonly by?: readonly string[];
}
// A state machine on the field (D103):
// `status: Workflow<{ states: ["draft", "paid"]; transitions: [{ from: "draft"; to: "paid" }] }>`.
// The config is a type argument of literal types, or `typeof` a constant
// declared `as const`. The type stays a table: the field's column holds the
// state, and each of Workflow's other fields takes a column named for the
// field (status_entered_at). Only Workflow's operations (status.transition)
// change them; the generated repository reads them and leaves them out of its
// inputs. The field's type is the union of the config's states. A table
// carries Workflow on any number of fields, and never beside @behavior.
export type Workflow<C extends WorkflowConfig> = C["states"][number];

/**
 * Timers' config on a table (D103): @superschematic/schema's TimersConfig,
 * its field starts and its status named by the table's own fields. sweepMs
 * is the engine's: a table's deadlines fall due one by one through the
 * API's @behaviorWorker, which reads none.
 */
export interface TimersOn<T> {
  readonly deadlines: Readonly<Record<string, TimersDeadlineOn<T>>>;
  /** The permission a caller needs to reset or snooze a deadline; nobody may when absent. */
  readonly permission?: string;
  /** The field whose Workflow the deadlines read and move (enters starts, then, until); implied when the table has one Workflow, needed when it has several. */
  readonly status?: Extract<keyof T, string>;
}

/** One deadline of TimersOn<T>: a field start names a field of T. */
export interface TimersDeadlineOn<T> extends Omit<TimersDeadline, "start"> {
  readonly start:
    | { readonly create: true }
    | { readonly enters: string }
    | { readonly field: Extract<keyof T, string> }
    | { readonly write: true };
}

/**
 * Named deadlines on a table's rows (D103):
 * `export abstract class Ticket implements Timers<Ticket, { deadlines: { ... } }>`.
 * The type stays a table. Timers keeps its state in a sub-table of the
 * row (ticket_timers_deadlines), arms each deadline as a message of the
 * table's deadline queue (ticket_deadline_queue), and fires it when the
 * API's @behaviorWorker(Ticket) claims it. Its operations
 * (timers.fireTimer, resetTimer, snoozeTimer) change it; the generated
 * repository has no write path for its sub-table. Like Trait<T> and
 * User<Config>, Timers resolves to the empty object type, so the compiler
 * imposes no members. The first type argument is the table itself.
 */
export type Timers<T, C extends TimersOn<T>> = NonNullable<unknown>;

/**
 * Reactions' config on a table (D103): its rules, each a when and a then, the
 * fields and relations they name typed by the table. holds and revised wait
 * for Rollups, Revisions and Branches on the core.
 */
export interface ReactionsOn<T> {
  readonly rules: readonly ReactionRuleOn<T>[];
  /** The field whose Workflow the rules read and move (enters, a changes rule on it, a then without a link); implied when the table has one Workflow, needed when it has several. */
  readonly status?: Extract<keyof T, string>;
}

/**
 * One rule of ReactionsOn<T>: what sets it off, and what it does. A rule that
 * hears the row itself (enters, changes) reads the row's own fields in a set;
 * one that hears the rows of another table (allTerminal, anyTerminal) reads
 * that table's, which the build checks.
 */
export type ReactionRuleOn<T> =
  | {
      readonly when:
        | { readonly enters: string }
        | { readonly changes: { readonly field: Extract<keyof T, string>; readonly to?: unknown; readonly from?: unknown } };
      readonly then: ReactionThenOn<T, Extract<keyof T, string>>;
    }
  | {
      readonly when:
        | { readonly allTerminal: { readonly schema: string; readonly link: string; readonly outcomes?: readonly WorkflowOutcome[] } }
        | { readonly anyTerminal: { readonly schema: string; readonly link: string; readonly outcomes: readonly WorkflowOutcome[] } };
      readonly then: ReactionThenOn<T, string>;
    };

/**
 * What a rule of ReactionsOn<T> does, one of the two (#818): move the row, or
 * the row its to-one relation link points at, to a state; or set own fields
 * of it, in one update of that row, which its validation, every behavior's
 * guard, Revisions and its change queue meet as they meet any update. A row
 * whose guards refuse the update is left as it is. Two rules with one when
 * do both, in the order the config lists them. Heard names the fields a
 * `{ field }` may read. With each, a set writes the rows of another table
 * whose relation link points at the row, only those whose status has no
 * outcome when unfinished, each in an update of its own; a command writes
 * 200 of them at most and goes on with the rest in another. The build holds
 * each's table, its link and the fields it sets to the schema.
 */
export type ReactionThenOn<T, Heard extends string = string> =
  | { readonly transition: string; readonly link?: Extract<keyof T, string>; readonly set?: never; readonly each?: never }
  | { readonly set: ReactionSetOn<T, Heard>; readonly link?: never; readonly transition?: never; readonly each?: never }
  | {
      readonly each: { readonly schema: string; readonly link: string; readonly unfinished?: boolean };
      readonly set: { readonly [field: string]: ReactionValueOn<Heard> | ReactionNextOn<unknown> };
      readonly link?: never;
      readonly transition?: never;
    }
  | {
      [L in RelationNameOf<T>]: {
        readonly link: L;
        readonly set: ReactionSetOn<NonNullable<T[L]>, Heard>;
        readonly transition?: never;
        readonly each?: never;
      };
    }[RelationNameOf<T>];

/**
 * The own fields of the table R a then sets, each by its name, a to-one
 * relation by the relation's (#818), which may also take `{ next }` with by
 * and within named by the table it points at. The build refuses a key, an
 * audit field and a field a behavior owns, a value that does not fit the
 * field, and null or `{ next }` for a field that is not optional.
 */
export type ReactionSetOn<R, Heard extends string = string> = {
  readonly [F in Extract<keyof R, string>]?: F extends RelationNameOf<R>
    ? ReactionValueOn<Heard> | ReactionNextOn<NonNullable<R[F]>>
    : ReactionValueOn<Heard>;
};

/**
 * What a then sets a field to (#818): a string, a number or a boolean; null,
 * which clears it; `{ field }`, the value an own field of the row the rule
 * heard holds when the rule runs, a to-one relation by its name giving its
 * key; `{ literal }`, any value, which a date-time (its ISO 8601 text with an
 * offset), a UUID (its hyphenated text) and a JSON field take; or
 * `{ key: true }`, the key of the row the rule heard, which a to-one relation
 * to its table takes. A to-one relation may also take `{ next }`
 * (ReactionNextOn). The build holds each value to the field it sets.
 */
export type ReactionValueOn<Heard extends string = string> =
  | string
  | number
  | boolean
  | null
  | { readonly field: Heard }
  | { readonly literal: unknown }
  | { readonly key: true };

/**
 * The row of the table R a to-one relation points at that follows the one it
 * points at now (#818): by the field by and then by key, among the rows whose
 * field within holds what that one's holds; null when none follows. by is a
 * number, a string, a date or a date-time, which the build checks.
 */
export type ReactionNextOn<R> = {
  readonly next: {
    readonly by: unknown extends R ? string : Extract<keyof R, string>;
    readonly within: unknown extends R ? string : Extract<keyof R, string>;
  };
};

/**
 * Rules that move Workflow statuses and set fields after a write commits
 * (D103, #818):
 * `export abstract class Project implements Reactions<Project, { rules: [...] }>`.
 * The type stays a table. A rule hears every write of the table's rows, and
 * of the rows of another table whose relation names this one (allTerminal,
 * anyTerminal: schema the table, link its relation field), whoever makes it,
 * through the table's change queue, which the API's @behaviorWorker runs.
 * Reactions has no operations. Like Timers, it resolves to the empty object
 * type; the first type argument is the table itself.
 */
export type Reactions<T, C extends ReactionsOn<T>> = NonNullable<unknown>;

/**
 * Constants' config on a table (D103, D104): @superschematic/schema's
 * ConstantsConfig, its fields named by the table's own, and fields that move
 * one way: up, a boolean that only turns true or a number or a date-time that
 * only grows; down, the other way. An engine type's @behavior("Constants", ...)
 * takes the schema package's config, which has no oneWay, and the build
 * refuses it there.
 */
export type ConstantsOn<T> = ConstantsRules<T> & ({ readonly fields: readonly FieldOf<T>[] } | { readonly oneWay: ConstantsRules<T>["oneWay"] & {} });

/** The members of ConstantsOn<T>, which names fields, oneWay or both. */
export interface ConstantsRules<T> {
  /** The table's own fields that keep the value their create gives them, one at least; left out beside oneWay, for a table whose one rule is a field that moves one way. */
  readonly fields?: readonly FieldOf<T>[];
  /** The permission a caller needs to change them after the create, or move a oneWay field back; nobody may when absent. */
  readonly permission?: string;
  /** Fields that move one way after the create, unless the caller holds permission; clearing one is a move down. */
  readonly oneWay?: { readonly [F in FieldOf<T>]?: "up" | "down" };
}

/**
 * Fields a table's create sets for good, and fields that move one way (D103,
 * D104): `export abstract class Task implements Constants<Task, { fields: ["owner"] }>`.
 * The type stays a table. An update through the core that changes one is
 * refused; a raw SQL write is not. Constants has no operations and stores
 * nothing. Like Timers, it resolves to the empty object type; the first type
 * argument is the table itself.
 */
export type Constants<T, C extends ConstantsOn<T>> = NonNullable<unknown>;

/** StateRules' config on a table (D103, D104): its fields named by the table's own, who may change a frozen field (by), and the Workflow it reads (status). */
export interface StateRulesOn<T> {
  readonly states: Readonly<Record<string, StateRuleOn<T>>>;
  /** The permission a caller needs to change a field a state freezes; nobody may when absent. What a state requires holds for every caller. */
  readonly permission?: string;
  /** The field whose Workflow the states are of; implied when the table has one Workflow, needed when it has several. */
  readonly status?: Extract<keyof T, string>;
}

/** One state's rules under StateRulesOn<T>. */
export interface StateRuleOn<T> {
  readonly required?: readonly FieldOf<T>[];
  readonly frozen?: readonly FieldOf<T>[] | "all";
  /**
   * The row's own fields that hold a subject (string, Identity.UUID or
   * Identity.UserID), createdBy among them, and seats of the table's Seats,
   * each as "seat:<name>" (D104): the subject one of the fields holds, or a
   * subject seated in one of the seats, changes a field the state freezes. A
   * field is only as strong as its writes, and a seat as its take
   * permission: keep the field out of any input a caller who should not
   * change what it frees may write, or list it in Constants' fields, and
   * name a take permission for the seat.
   */
  readonly by?: readonly (FieldOf<T> | `seat:${string}`)[];
}

/**
 * Rules per state of a table's Workflow (D103, D104):
 * `export abstract class Task implements StateRules<Task, { states: { ... } }>`.
 * The type stays a table. StateRules has no operations and stores nothing;
 * it resolves to the empty object type.
 */
export type StateRules<T, C extends StateRulesOn<T>> = NonNullable<unknown>;

/** Approvals' config on a table (D103, D104, D200): its gates, each a requirement or the rows it reads its requirements from, and the Workflow it reads (status). */
export interface ApprovalsOn<T> {
  readonly gates: Readonly<Record<string, ApprovalsGateOn<T>>>;
  /** Whether an update consumes every gate's sign-offs that names no resetOn; true when absent. */
  readonly resetOnChange?: boolean;
  /** The field whose Workflow the gates are of; implied when the table has one Workflow, needed when it has several. */
  readonly status?: Extract<keyof T, string>;
}

/** Which callers a requirement counts, and as whom (D200): a person calling as themselves; an agent run acting for a person, counted as that person; an agent run, counted as its Agent. */
export type ApprovalsCaller = "person" | "acting-for-person" | "agent";

/** What each sign-off of a requirement shows, from the assurance its host reports (D200). */
export type ApprovalsProof = "none" | "recent-sign-in" | "user-verification";

/** One condition on a table's own field under which a requirement applies (D200). */
export interface ApprovalsConditionOn<T> {
  readonly field: FieldOf<T>;
  /** every-matches and any-matches test glob patterns, contains the values, at-most the one number. */
  readonly test: "every-matches" | "any-matches" | "contains" | "at-most";
  readonly values: readonly string[];
  /** Whether the condition holds when its test fails. */
  readonly negate?: boolean;
}

/** Signed decision receipt configuration on an Approvals gate (#925). */
export interface ApprovalsReceiptsOn {
  /** Append-only table storing signed decision receipts for this gate. */
  readonly table: string;
  /** When true, also emit signed receipts when a gate refuses a transition. */
  readonly recordRefusals?: boolean;
  /** Name of a Secret<string> field in @envVars holding the Ed25519 signing key. */
  readonly signingKeyEnv?: string;
}

/** What every gate of ApprovalsOn<T> takes: the states it gates from, the fields whose change consumes its sign-offs, what a sign-off pins, an optional non-overridable floor, and optional signed decision receipts. */
export interface ApprovalsGateBaseOn<T> {
  /** The states of the Workflow a transition from is gated; every state when absent. */
  readonly from?: readonly string[];
  /** The own fields whose change, by an update, consumes the gate's sign-offs; [] for none; absent, resetOnChange decides. */
  readonly resetOn?: readonly FieldOf<T>[];
  /** signOff names the row's version its signer read, and a stale one is vetoed. */
  readonly pinned?: boolean;
  /** signOff names in read the value of each of these own fields as its signer read it, and a stale one is vetoed (D200). */
  readonly pinOn?: readonly FieldOf<T>[];
  /**
   * Additive governance floor (#925): every applicable requirement in
   * floorFrom MUST pass in addition to requirementsFrom (or the gate's static
   * requirement). Lower scopes can add requirements, never remove or weaken
   * floor requirements.
   */
  readonly floorFrom?: ApprovalsRequirementsFromOn<T>;
  /**
   * Emits self-contained, offline-verifiable signed decision receipts for
   * gated transitions (#925).
   */
  readonly receipts?: ApprovalsReceiptsOn;
}

/** A gate whose one requirement the config writes: @superschematic/schema's ApprovalsGate and D200's requirement members. */
export interface ApprovalsRequirementGateOn<T> extends ApprovalsGateBaseOn<T>, ApprovalsGate {
  /** The callers it counts; every caller, as its subject, when absent. */
  readonly callers?: readonly ApprovalsCaller[];
  /** none when absent. */
  readonly proof?: ApprovalsProof;
  /** For recent-sign-in, the most milliseconds a sign-in may come before the sign-off. */
  readonly proofWithinMs?: number;
  /** Whether the person the creator acted for, the table's createdFor, is refused a sign-off too; false when absent. */
  readonly excludeCreatorPerson?: boolean;
  /** Own fields that list subjects, persons and Agents who may not sign. */
  readonly excludeSubjectsIn?: readonly FieldOf<T>[];
  /** Whether each guard reads each signer's permission again; false when absent. */
  readonly recheckPermission?: boolean;
  /** The conditions under which it applies, all of them; it always applies when absent. */
  readonly when?: readonly ApprovalsConditionOn<T>[];
  readonly requirementsFrom?: never;
}

/** Where a gate reads its requirements from (D200): the rows of schema whose to-one relation link points at the row, or with in, at one of the keys the row's own list field holds. */
export interface ApprovalsRequirementsFromOn<T> {
  readonly schema: string;
  readonly link: string;
  readonly in?: FieldOf<T>;
}

/** A gate that reads its requirements from rows each instance writes (D200, #925). It names its own resetOn, and no requirement member: each row holds its own. */
export interface ApprovalsRowsGateOn<T> extends ApprovalsGateBaseOn<T> {
  readonly requirementsFrom?: ApprovalsRequirementsFromOn<T>;
  readonly floorFrom?: ApprovalsRequirementsFromOn<T>;
  readonly resetOn: readonly FieldOf<T>[];
  readonly count?: never;
  readonly permission?: never;
  readonly excludeCreator?: never;
  readonly callers?: never;
  readonly proof?: never;
  readonly proofWithinMs?: never;
  readonly excludeCreatorPerson?: never;
  readonly excludeSubjectsIn?: never;
  readonly recheckPermission?: never;
  readonly when?: never;
}

/** One gate of ApprovalsOn<T>: a requirement the config writes, or the rows it reads its requirements from (D200). */
export type ApprovalsGateOn<T> = ApprovalsRequirementGateOn<T> | ApprovalsRowsGateOn<T>;

/**
 * Sign-offs that gate the states of a table's Workflow (D103, D104, D200):
 * `export abstract class Task implements Approvals<Task, { gates: { ... } }>`.
 * The type stays a table. Approvals keeps its sign-offs in a sub-table of the
 * row (task_approvals_sign_offs); its operations (approvals.signOff,
 * withdrawSignOff, listSignOffs) change and read them. A gate that excludes
 * the creator reads the table's createdBy. A gate may read its requirements
 * from the rows of another table that each instance writes
 * (requirementsFrom), and a requirement may name which callers it counts,
 * the proof each sign-off shows, whom it excludes and when it applies. Like
 * Timers, it resolves to the empty object type; the first type argument is
 * the table itself.
 */
export type Approvals<T, C extends ApprovalsOn<T>> = NonNullable<unknown>;

/**
 * Lease's config on a table (D103, D104): @superschematic/schema's
 * LeaseConfig, its maxHoldField named by the table's own fields, and the
 * Workflow its moves read (status). sweepMs is the engine's runner's, and a
 * table's lease expires at its own deadline, which the API's @behaviorWorker
 * runs; directOn waits for Revisions and Branches on the core: a table takes
 * neither. An engine type's @behavior("Lease", ...) takes the schema
 * package's config, which has no status, and the build refuses it there.
 */
export interface LeaseOn<T> extends Omit<LeaseConfig, "maxHoldField" | "sweepMs" | "directOn"> {
  /** A Generic.Int64 field of the table whose positive value overrides maxHoldMs for the row. */
  readonly maxHoldField?: FieldOf<T>;
  /** The field whose Workflow onExpiry and escalate move, and in whose terminal states an expiry does not count; implied when the table has one Workflow, needed when it has several. */
  readonly status?: Extract<keyof T, string>;
  /** The engine's runner's: a table's lease expires at its own deadline, so a table's Lease takes none. */
  readonly sweepMs?: never;
  /** Waits for Revisions and Branches on the core (D103, step 4), so a table's Lease takes none. */
  readonly directOn?: never;
}

/**
 * An exclusive, time-bounded lease on a table's rows, numbered by a fencing
 * token (D16, D104): `export abstract class Job implements Lease<Job, { ... }>`.
 * The type stays a table. Its holder, token, times, expiries and how the last
 * lease ended are columns of the row (lease_holder, ...), its directives a
 * sub-table (job_lease_directives), and its expiry a message of the table's
 * deadline queue (job_deadline_queue), which the API's @behaviorWorker(Job)
 * runs. A write presents the token as Lease's precondition
 * ({ preconditions: { Lease: { token } } }). Its operations (lease.acquire,
 * heartbeat, release, expire, direct, acknowledge, resetExpiries) change it.
 * Like Timers, it resolves to the empty object type; the first type argument
 * is the table itself.
 */
export type Lease<T, C extends LeaseOn<T>> = NonNullable<unknown>;

/** A backoff of a Retries class on a table (D104). */
export interface RetryBackoffOn {
  /** The wait after the class's first failure since the row's last success, in milliseconds. */
  readonly firstMs: number;
  /** The longest wait, in milliseconds, at least firstMs. */
  readonly maxMs: number;
  /** How many times longer each next wait is; 2 when absent. */
  readonly factor?: number;
}

/** A capped failure class of RetriesOn<T>: its cap, its hint, and how long a failure of it waits (D104). */
export interface RetryClassOn {
  readonly attempts: number;
  readonly hint?: string;
  readonly backoff?: RetryBackoffOn;
}

/**
 * Retries' config on a table (D103, D104): @superschematic/schema's
 * RetriesConfig, its fields named by the table's own, with the waits a table
 * keeps: a class's backoff, the states an attempt starts in (retryInto), the
 * move its end makes (then), a time to give up after (giveUpAfterMs), a cap of
 * attempts in a window, and a field whose value keys the counts (keyField).
 * resultField writes through an update an operation makes, which waits for
 * the core to run one, so a table takes none. An engine type's
 * @behavior("Retries", ...) takes the schema package's config, and the build
 * refuses each of these there.
 */
export interface RetriesOn<T> extends Omit<RetriesConfig, "classes" | "limitsField" | "resultField"> {
  readonly classes: { readonly [failure: string]: RetryClassOn | "terminal" };
  /** A Generic.JSON field of the table with the row's own caps. */
  readonly limitsField?: FieldOf<T>;
  /** The field whose Workflow exhaustedState, from, retryInto and then name; implied when the table has one Workflow, needed when it has several. */
  readonly status?: Extract<keyof T, string>;
  /** The states an attempt starts in: a move into one waits for the row's retryAt and the window. */
  readonly retryInto?: readonly string[];
  /** The move a row's backoff makes when it ends, from one of from. */
  readonly then?: { readonly transition: string; readonly from: readonly string[] };
  /** Exhausts the row at its first failure this long after the first failure since its last success, in milliseconds. */
  readonly giveUpAfterMs?: number;
  /** At most attempts recorded in any ms milliseconds before the next start waits. */
  readonly window?: { readonly attempts: number; readonly ms: number };
  /** An own field whose value keys every class's count: a new value starts them again. */
  readonly keyField?: FieldOf<T>;
  /** Writes through an update an operation makes, which waits for the core to run one (D103, step 4), so a table's Retries takes none. */
  readonly resultField?: never;
}

/**
 * Retries per failure class on a table's rows, with waits between attempts
 * (D16, D104): `export abstract class Job implements Retries<Job, { ... }>`.
 * The type stays a table. Its counts, exhaustion and waits are columns of the
 * row (retries_total, ...), its attempts a sub-table (job_retries_attempts),
 * and then's move a message of the table's deadline queue. Its operation
 * (retries.recordAttempt) changes them. Like Timers, it resolves to the empty
 * object type; the first type argument is the table itself.
 */
export type Retries<T, C extends RetriesOn<T>> = NonNullable<unknown>;

/**
 * Presence's config on a table (D103, D104): @superschematic/schema's
 * PresenceConfig, its principalField named by the table's own fields, how long
 * a row stays present in each state of its Workflow (ttlByState) and the
 * Workflow it reads (status). sweepMs is the engine's runner's: a table's
 * misses fall due one by one through the API's @behaviorWorker, and the build
 * refuses it.
 */
export interface PresenceOn<T> {
  /** How long a row stays present after its create or its last beat, in milliseconds, at least 1000; with ttlByState, in each state it does not list. */
  readonly ttlMs: number;
  /** The field that holds the subject of the principal the row stands for (string, Identity.UUID or Identity.UserID), the only principal that may beat it; it does not change once set. */
  readonly principalField: FieldOf<T>;
  /** Moves the row's Workflow status, through transition, when it is missed while the status is one of from. */
  readonly onMissed?: PresenceTransition;
  /** Moves the row's Workflow status, through transition, at a beat while the status is one of from. */
  readonly onBeat?: PresenceTransition;
  /** Tables of the database that implement Lease: a miss expires the leases the principal holds on them through Lease's expire, but for one renewed since its last beat. The table's @behaviorWorker needs each one's Lease overridePermission. */
  readonly releaseLeases?: readonly string[];
  /** How long a row stays present in a state of its Workflow, by state, in milliseconds, at least 1000: counted from the later of the last beat and the entry into the state. */
  readonly ttlByState?: { readonly [state: string]: number };
  /** The field whose Workflow onMissed, onBeat and ttlByState read and move; implied when the table has one Workflow, needed when it has several. */
  readonly status?: Extract<keyof T, string>;
  /** The engine's runner's: a table's row is missed at its own deadline, so a table's Presence takes none. */
  readonly sweepMs?: never;
}

/**
 * A heartbeat on a table's rows (D103, D104):
 * `export abstract class Session implements Presence<Session, { ttlMs: 180000, principalField: "device" }>`.
 * The type stays a table. Presence keeps its state in owned columns
 * (presence_deadline, presence_last_beat_at, presence_missed,
 * presence_released) and arms each row's miss as a message of the table's
 * deadline queue, which the API's @behaviorWorker(Session) runs as it falls
 * due. Its operations (presence.beat, miss) change it. Like Timers, it
 * resolves to the empty object type; the first type argument is the table
 * itself.
 */
export type Presence<T, C extends PresenceOn<T>> = NonNullable<unknown>;

/** Budget's config on a table (D103, D104): its meters' fields and scopes named by the table's own, their periods, the permission observe needs, and the Workflow escalate moves (status). */
export interface BudgetOn<T> {
  readonly meters: { readonly [meter: string]: BudgetMeterOn<T> };
  /** The permission a caller needs to change a meter's limit, with setLimit or through limitField. */
  readonly limitPermission?: string;
  /** The permission a caller needs to record a provider's usage with observe; observe is refused when absent. */
  readonly observePermission?: string;
  /** A directive sent to the holder of the row's active lease when usage takes it or an enclosing scope over its limit; needs Lease. */
  readonly onExceeded?: { readonly direct: string };
  /** Moves the row's Workflow status, through transition, when usage leaves it over a limit while the status is one of from. */
  readonly escalate?: { readonly transition: string; readonly from: readonly string[] };
  /** The field whose Workflow escalate moves; implied when the table has one Workflow, needed when it has several. */
  readonly status?: Extract<keyof T, string>;
}

/** One meter of BudgetOn<T>: @superschematic/schema's BudgetMeter, its fields and its scope named by the table's own, and its period. */
export interface BudgetMeterOn<T> extends Omit<BudgetMeter, "limitField" | "reserveField" | "scope" | "reset"> {
  /** An integer field of the table that holds the row's limit; limit is the limit while it holds no value of at least 0. */
  readonly limitField?: FieldOf<T>;
  /** An integer field of the table whose positive value is the amount reserve takes, in place of reserve. */
  readonly reserveField?: FieldOf<T>;
  /** A to-one relation of the table whose target, which implements Budget with the meter, is the enclosing scope. */
  readonly scope?: Extract<keyof T, string>;
  /** When used starts again at 0, in UTC: each hour, day, Monday, first of the month, or multiple of everyMs (whole minutes) from the epoch. */
  readonly reset?: "hourly" | "daily" | "weekly" | "monthly" | { readonly everyMs: number };
  /** rolling: the meter counts its last period, from buckets of a sixtieth of it; needs reset. */
  readonly window?: "rolling";
}

/**
 * Reserve-then-settle budgets on a table's rows (D103, D104):
 * `export abstract class Account implements Budget<Account, { meters: { ... } }>`.
 * The type stays a table. Budget keeps its meters in sub-tables of the row
 * (account_budget_meters, account_budget_holds, account_budget_buckets); its
 * operations (budget.reserve, checkReserve, recordUsage, settle, setLimit,
 * observe and the scope operations) change and read them. A meter's scope is
 * a to-one relation. Like Timers, it resolves to the empty object type; the
 * first type argument is the table itself.
 */
export type Budget<T, C extends BudgetOn<T>> = NonNullable<unknown>;

/** One seat of SeatsOn<T> (D104): how many it seats, what a take of a full seat does, the permissions that take and assign it, and the field whose subject it always seats. */
export interface SeatsSeatOn<T> {
  /** How many subjects the seat holds at most, the subject its fromField holds among them; no cap when absent. */
  readonly max?: number;
  /** What a take of a full seat does: "refuse", the veto seat_full (the default), or "displace", which unseats the subject seated longest. Needs max. */
  readonly onFull?: "refuse" | "displace";
  /** The permission a caller needs to seat itself; any caller may when absent. */
  readonly take?: string;
  /** The permission a caller needs to seat or unseat another subject; no caller may when absent. */
  readonly assign?: string;
  /**
   * An own field that holds a subject (string, Identity.UUID or
   * Identity.UserID): the subject it holds is seated, counts toward max, is
   * never displaced and cannot leave while the field holds them. An update
   * that gives it a subject not seated takes the seat past no permission,
   * held to max: seat_full under "refuse", and under "displace" the subject
   * seated longest leaves. A field is only as strong as its writes: keep it
   * out of any input a caller who should not sit in the seat may write, or
   * list it in Constants' fields.
   */
  readonly fromField?: FieldOf<T>;
}

/** Seats' config on a table (D104): its seats, by name. */
export interface SeatsOn<T> {
  readonly seats: Readonly<Record<string, SeatsSeatOn<T>>>;
}

/**
 * Named seats on a table's rows, each holding the subjects seated in it
 * (D104): `export abstract class Problem implements Seats<Problem, { seats: { ... } }>`.
 * The type stays a table. Seats keeps its occupants in a sub-table of the
 * row (problem_seats_occupants); its operations (seats.takeSeat, leaveSeat,
 * listSeats) change and read them, and a Workflow transition's or a
 * StateRules state's by names a seat as "seat:<name>". The behaviors' core
 * alone implements it: no engine type composes it. Like Timers, it resolves
 * to the empty object type; the first type argument is the table itself.
 */
export type Seats<T, C extends SeatsOn<T>> = NonNullable<unknown>;

/** Reconcile's config on a field (D104). */
export interface ReconcileConfig {
  /** The field whose Workflow an observation moves, along the fewest transitions it allows. */
  readonly status: string;
  /** The state of that Workflow the stale deadline moves a row to: every state but a terminal one reaches it, and it reaches every state. Needs staleAfterMs. */
  readonly unreachable?: string;
  /** How long after an observation's at a row goes stale, in milliseconds, at least 1000. Needs unreachable. */
  readonly staleAfterMs?: number;
  /** The permission a caller needs to observe. */
  readonly observePermission: string;
}

/**
 * The state a row's provider last reported, beside the Workflow field it
 * moves (D104):
 * `observed: Reconcile<{ status: "status"; unreachable: "unreachable"; staleAfterMs: 300000; observePermission: "sandboxes.observe" }>`.
 * The type stays a table: the field's column holds the observed state,
 * null before the first observation, and Reconcile's other fields take
 * columns named for the field (observed_observed_at, observed_drift,
 * observed_reconciled_at). Only its operation (observed.observe) and its
 * stale deadline, which the API's @behaviorWorker runs, change them. A
 * repository's row types the field string | null, as it types the
 * Workflow's status string; observe's input and result, in the API and the
 * SDKs, type it by the Workflow's states (<Table>ObservedState). The
 * behaviors' core alone implements it: no engine type composes it.
 */
export type Reconcile<C extends ReconcileConfig> = string | null;

/** Numbering's config on a field (D56, D103's step 4). */
export interface NumberingConfig {
  /** How a number prints: text with {seq}, or {seq:N} zero-padded to N digits (1 to 10), exactly once, and {yyyy} or {yy}, the UTC year the row was created in, as often as wanted. No other {...} is allowed. */
  readonly format: string;
  /** Counts per target of a required to-one relation of the table, named by the relation's field: each target's rows are numbered 1, 2, 3, ... of their own. */
  readonly scope?: { readonly link: string };
  /** yearly starts the count again at 1 each UTC year, the year the row was created in; the format must then print the year. */
  readonly reset?: "yearly";
}

/**
 * A number a person reads on each row, set when the row is created from a
 * count per table, per target of a relation, or per year (D56, D103's step
 * 4): `number: Numbering<{ format: "INV-{yyyy}-{seq:4}"; scope: { link: "customer" }; reset: "yearly" }>`,
 * INV-2026-0042. The type stays a table: the field's column holds the
 * label, null on a row made before the table composed Numbering until
 * assignNumber numbers it, and the number in its count takes the column
 * named for the field (number_seq). Its counts are a table of the use's
 * own, kept for the table as a whole (invoice_number_counts), which a
 * delete leaves, so a delete leaves a gap and a refused create takes no
 * number. Nothing changes a number once set: only its operation
 * (number.assignNumber) writes it, and only on a row with none. A
 * repository's row types the field string | null.
 */
export type Numbering<C extends NumberingConfig> = string | null;

/** Ordered's config on a field (#1316). */
export interface OrderedConfig {
  /** What the rows are ordered within: an own field or a to-one relation of the table, by its name, a sheet's rows among themselves. One order for the whole table when absent. It stays while the table has rows. */
  readonly within?: string;
}

/**
 * A table's rows in an order a person sets (#1316): `rank: Ordered` for
 * one order of the whole table, `rank: Ordered<{ within: "sheet" }>` for
 * each sheet's rows among themselves. The type stays a table: the field's
 * column holds the row's position, an order key that sorts as text, with a
 * key between any two, so a move writes one row. A create puts its row at
 * the end of its group, and so does a write that moves the row's within.
 * Only the use's operations change a position: rank.moveBefore and
 * rank.moveAfter put the row beside another of its group, rank.moveToStart
 * and rank.moveToEnd at an end, and the table's rank.arrange takes every
 * row of a group in the order wanted and writes the fewest. The use's ends
 * are a table of its own, kept for the table as a whole
 * (row_rank_ends), which every placement writes held to the version it
 * read, so two placements in one group never take one position. The
 * position is null on a row made before the table composed Ordered, until
 * arrange places it. A list with no sort, in development and runtime
 * mode, reads the rows in this order. A repository's row types the field
 * string | null.
 */
export type Ordered<C extends OrderedConfig = {}> = string | null;

/** Aliased's config on a field (D147). */
export interface AliasedConfig {
  /** How two names read as one: lower, the default, ignores their case and their runs of white space; slug keeps only their letters and digits, in lower case. */
  readonly normalize?: "lower" | "slug";
}

/**
 * A name on each row with the names it was also known by, unique across
 * the table (D147): `name: Aliased<string, { normalize: "slug" }>`. No two
 * rows hold one name, as a name or an alias, in its normalized form. The
 * type stays a table: the field's column holds the name, which a create
 * gives and only its operations change (name.rename, which keeps the old
 * name as an alias, name.addAlias, name.removeAlias, and name.resolve on
 * the table). Its aliases are a sub-table of the row (company_name_aliases)
 * and every name a row holds a row of a table of the use's own, kept for
 * the table as a whole and keyed by the normalized form (company_name_names),
 * which the database holds unique. A name another row holds is refused,
 * the veto name_taken, which names nothing of that row; resolve answers
 * the row to a caller who may read it (D156). A delete frees the row's
 * names, and a merge (Mergeable) moves the row merged away's aliases to
 * the row that stays, its name among them. T is the name's type, string.
 */
export type Aliased<T extends string, C extends AliasedConfig = {}> = T;

/** Revisions' config on a table (D16, D103's step 4): with review, a caller proposes a change of the own fields and a caller who holds the permission approves or rejects it; with fold, changes that follow each other make one revision, and with keep the ones without a name are deleted after some days (#1360). */
export interface RevisionsOn {
  /** Folds a change into the latest revision while less than quietMinutes, 1 to 60, went by since its last change and less than an hour since its first; each change makes a revision of its own when absent. A revision that is named, the base of a proposal, or made by an approval or a restore takes no more changes. */
  readonly fold?: { readonly quietMinutes: number };
  /** Deletes a revision without a name this many days, 1 to 3650, after the next one replaced it; the latest one stays, and one a proposal of the row names. Every revision stays when absent. */
  readonly keep?: { readonly days: number };
  /** Turns on the review step: propose, approve, reject and listProposals. */
  readonly review?: { readonly permission: string };
}

/**
 * The history of a table's rows' own fields, with an optional review step
 * (D16, D103's step 4):
 * `export abstract class Policy implements Revisions<Policy, { review: { permission: "policies.review" } }>`.
 * The type stays a table. A create keeps revision 1 of the row's own
 * fields, and every change of them the next, in a sub-table of the use
 * (policy_revisions_revisions), and the owned column revisions_revision
 * holds the latest number. nameRevision gives a revision a name, and
 * restoreRevision puts back the fields one holds, but who may read the row
 * and where it sits, as a revision of its own (#1360). With review, propose
 * keeps a merge patch of the own fields as a pending proposal
 * (policy_revisions_proposals), and approve applies it through every rule an
 * update meets and records the revision it makes; reject settles it. Its
 * operations (revisions.listRevisions, getRevision, nameRevision,
 * restoreRevision, propose, approve, reject, listProposals) read and change
 * them. A delete of the row deletes both. Like Timers, it resolves to the
 * empty object type; the first type argument is the table itself.
 */
export type Revisions<T, C extends RevisionsOn> = NonNullable<unknown>;

/** A kind of block a table's Comments takes on a message (D77, D103's step 4): ref, another row; action, a card for what the poster did; code, a place in code at a revision; attachment, a file the deployment keeps (D154). */
export type CommentsBlockKind = "ref" | "action" | "code" | "attachment";

/** What an attachment block may describe (D154): the URI schemes its uri may use, the media types it may have, and the largest file. */
export interface CommentsAttachmentsOn {
  /** The largest file an attachment block may describe, in bytes; no limit when absent. */
  readonly maxBytes?: number;
  /** The media types an attachment may have, each type/subtype or type/* in lower case; any when absent. */
  readonly mediaTypes?: readonly string[];
  /** The URI schemes an attachment's uri may use, in lower case: attachment, for a file of the row's Attachments (attachment:<id>); https alone when absent. */
  readonly schemes?: readonly string[];
}

/** Comments' config on a table (D77, D103's step 4): the longest body, how long an author may edit, the block kinds a message may hold, what an attachment block may describe, the permissions that moderate, pin, resolve and import, whether a reply reopens its resolved thread, and whether it emits events for the notifier (#713). Every member is optional. Streamed replies, claiming deliveries and code anchors wait for the core, so their members are not a table's. */
export interface CommentsOn {
  /** The longest body a post or an edit gives, in code points: 1 to 40000, 40000 when absent. */
  readonly maxBodyLength?: number;
  /** How long after a message's postedAt its author may edit it, in milliseconds, at least 1000; no limit when absent. A caller holding moderatePermission is not held to it. */
  readonly editWindowMs?: number;
  /** The block kinds a post or an edit may give, each once; every kind when absent, none when empty. */
  readonly blocks?: readonly CommentsBlockKind[];
  /** What an attachment block may describe (D154): its uri's scheme, its media type and its size. */
  readonly attachments?: CommentsAttachmentsOn;
  /** The permission that lets a caller edit and delete another's message, edit past editWindowMs, and purge. Absent, only a message's author edits or deletes it, and nobody purges. */
  readonly moderatePermission?: string;
  /** The permission a caller needs to pin and unpin. Absent, any caller the route lets call them may. */
  readonly pinPermission?: string;
  /** The permission that lets a caller resolve and reopen another's thread. Absent, only a thread's author does. */
  readonly resolvePermission?: string;
  /** Whether a reply that comes to stand in a resolved thread reopens it, whoever replies (#1048). Absent or false, a reply leaves the thread resolved. */
  readonly reopenOnReply?: boolean;
  /** The permission that lets a caller give a message the time it was posted at (post's postedAt) and a thread the time it was resolved at (resolve's resolvedAt), as an import of a conversation from another system does (#1044). Absent, nobody may. */
  readonly importPermission?: string;
  /** Whether a message that comes to stand, and an edit that adds a mention, emits mentioned and replied about the row (#713), which the API's @behaviorWorker hands to its Workers and the notifier raises into its inbox; none when absent. */
  readonly events?: boolean;
}

/**
 * A conversation on each of a table's rows (D77, D103's step 4):
 * `export abstract class Ticket implements Comments<Ticket, { moderatePermission: "tickets.moderate" }>`.
 * The type stays a table. Its messages, each top-level or a reply in the
 * thread of a top-level one, are rows of a sub-table of the use
 * (ticket_comments_messages), what each edit replaced another
 * (ticket_comments_edits), and the reactions a third
 * (ticket_comments_reactions); each conversation's high-water marks are a
 * row of a table of the use's own, kept for the table as a whole
 * (ticket_comments_conversations), which a delete of the row leaves, so a
 * row re-created with the key never reuses a message id. Every write is
 * beside the row: it moves no version of the row and asks no other
 * behavior's guard, so a lease another principal holds stops no reply. Its
 * operations (comments.post, edit, deleteMessage, purge, react, unreact,
 * pin, unpin, resolve, reopen, markRead, follow, listMessages, getMessage,
 * listEdits, listReactions, listPinned) change and read them, and its view
 * reads the caller's unread (#713). Like Timers, it
 * resolves to the empty object type; the first type argument is the table
 * itself.
 */
export type Comments<T, C extends CommentsOn> = NonNullable<unknown>;

/** A kind of schedule (D104): after, one run a delay after it is set; every, a run at each whole interval from when it is set; cron, a run at each time a cron line names. */
export type ScheduleKind = "after" | "every" | "cron";

/** Schedules' config on a table (D104): how many schedules a row holds live, the bounds of a delay, an interval and a cron line's runs, the kinds a schedule may be, the zone a cron line is read in, the outcomes a run reports, the outcome that tries a run again, the states that end every schedule, and the permission its operations need. */
export interface SchedulesOn<T> {
  /** How many schedules a row holds live, active or paused, at once: 1 to 100. */
  readonly max: number;
  /** The least delay or interval, and the least gap between a cron line's times of day, in milliseconds, at least 1000; a minute when absent. */
  readonly minMs?: number;
  /** The greatest delay or interval, and how far off a cron line's next run may be when it is set, in milliseconds; thirty days when absent. */
  readonly maxMs?: number;
  /** The kinds a schedule may be. */
  readonly kinds: readonly ScheduleKind[];
  /** The IANA time zone a cron line is read in when setSchedule names none; UTC when absent. Needs cron among kinds. */
  readonly timeZone?: string;
  /** The outcomes reportRun records of a run. */
  readonly outcomes: readonly string[];
  /** The outcome that tries a run again, afterMs after its report, unless the next regular run comes first. */
  readonly retry?: { readonly outcome: string; readonly afterMs: number };
  /** The states of the table's Workflow whose entry finishes every live schedule of the row. */
  readonly endOn?: { readonly enters: readonly string[] };
  /** The field whose Workflow endOn reads; implied when the table has one Workflow, needed when it has several. */
  readonly status?: Extract<keyof T, string>;
  /** The permission every operation of Schedules needs; any caller the route admits when absent. */
  readonly permission?: string;
}

/**
 * Named schedules on a table's rows (D104):
 * `export abstract class Problem implements Schedules<Problem, { max: 10, kinds: [...], outcomes: [...] }>`.
 * The type stays a table. Schedules keeps a row per schedule in a sub-table
 * (problem_schedules_schedules), arms each live one's next run as a message
 * of the table's deadline queue and writes each run's event to its event
 * queue, which the API's @behaviorWorker(Problem) runs, handing each event to
 * the project's Workers method; its operations (schedules.setSchedule,
 * pauseSchedule, resumeSchedule, cancelSchedule, reportRun, listSchedules)
 * change and read them. The behaviors' core alone implements it: no engine
 * type composes it. Like Timers, it resolves to the empty object type; the
 * first type argument is the table itself.
 */
export type Schedules<T, C extends SchedulesOn<T>> = NonNullable<unknown>;

/** A recurrence's anchor (D152): calendar, an RFC 5545 RRULE from a start; afterDone, an interval after the last completion; relative, an offset from a date a relation reaches. */
export type RecurrenceAnchor = "calendar" | "afterDone" | "relative";

/** A day of the week, as Recurrence's weekendDays names it (D152). */
export type RecurrenceWeekday = "monday" | "tuesday" | "wednesday" | "thursday" | "friday" | "saturday" | "sunday";

/** Recurrence's config on a table (D152): the anchors a row's recurrence may take, the zone it is read in, how far ahead its occurrences are kept and how long finished ones stay, how a due date on a weekend day or a holiday moves, the holiday table and the field naming a row's calendar, the relation a relative recurrence reads its date through, the lead times, and the permissions its operations need. */
export interface RecurrenceOn<T> {
  /** The anchors a row's recurrence may take. */
  readonly anchors: readonly RecurrenceAnchor[];
  /** The IANA time zone a recurrence is read in when setRecurrence names none; UTC when absent. */
  readonly timeZone?: string;
  /** How many days ahead the occurrences are kept materialised, 1 to 1100; 400 when absent. */
  readonly horizonDays?: number;
  /** How many days a finished occurrence is kept after its due; 1100 when absent. */
  readonly historyDays?: number;
  /** How a due date on a weekend day or a holiday moves when setRecurrence names none; none when absent. */
  readonly adjust?: "none" | "before" | "after";
  /** The days a due date moves off; saturday and sunday when absent. */
  readonly weekendDays?: readonly RecurrenceWeekday[];
  /** The holiday table (rows the app fills, each a date of a calendar, or with weekdayField a weekday a row with no date closes every week, in place of weekendDays, #729) and this table's field that names a row's calendar. */
  readonly holidays?: { readonly table: string; readonly calendarField: string; readonly dateField: string; readonly field: Extract<keyof T, string>; readonly weekdayField?: string };
  /** The relative anchor's date: this table's to-one relation, the type it points at, and that type's date field. */
  readonly relative?: { readonly via: Extract<keyof T, string>; readonly type: string; readonly field: string };
  /** How long before its due an occurrence opens (ISO 8601, P14D); with none it opens when the one before it falls due. */
  readonly opensBefore?: string;
  /** How long before its due an occurrence reminds (ISO 8601, P3D). */
  readonly remindBefore?: string;
  /** How long after its due an open occurrence is missed (ISO 8601, P1D); at its due when absent. */
  readonly overdueAfter?: string;
  /** The permission complete and listOccurrences need; any caller the route admits when absent. */
  readonly permission?: string;
  /** The permission setRecurrence, skip and moveOne need; permission when absent. */
  readonly managePermission?: string;
}

/**
 * A rule's dated occurrences on a table's rows (D152):
 * `export abstract class Filing implements Recurrence<Filing, { anchors: ["calendar"], timeZone: "Europe/London" }>`.
 * The type stays a table. Recurrence keeps the row's recurrence and its next
 * due in owned fields and an occurrence per date in a sub-table
 * (filing_recurrence_occurrences), each upcoming, open, done, missed or
 * skipped, up to horizonDays ahead; it arms each occurrence's open, remind
 * and overdue times as messages of the table's deadline queue, which the
 * API's @behaviorWorker(Filing) runs; its operations (recurrence.setRecurrence,
 * complete, skip, moveOne, listOccurrences) change and read them. A rule
 * change replans the occurrences that have not opened. The behaviors' core
 * alone implements it, and dates every language's occurrences alike. Like
 * Timers, it resolves to the empty object type; the first type argument is
 * the table itself.
 */
export type Recurrence<T, C extends RecurrenceOn<T>> = NonNullable<unknown>;

/** Tree's config on a table (#1360). */
export interface TreeOn<T> {
  /**
   * The to-one relation of the table to itself that holds a row's parent. It
   * is Nullable: a row at the top has none. It stays while the table has
   * rows.
   */
  readonly parent: RelationNameOf<T>;
  /** The table's Ordered field, whose within is the parent: moveTo and copy take a place in it. */
  readonly order?: FieldOf<T>;
  /** An own text field that ancestors and subtree answer beside each row's id. */
  readonly label?: FieldOf<T>;
  /** How many levels the tree may have, the top one counted, from 1 to 256; 64 when absent. */
  readonly maxDepth?: number;
  /** The most rows one delete takes along, one copy makes and one purge deletes at a time, from 1 to 5000; 1000 when absent. */
  readonly maxRows?: number;
  /** Deletes a row in the trash for good, with every deleted row below it, this many days after its delete, from 1 to 3650. The table has deletedAt. A deleted row stays when absent. */
  readonly trash?: { readonly purgeAfterDays: number };
}

/**
 * A table's rows as a tree (#1360), by a to-one relation of the table to
 * itself: `export abstract class Page implements Tree<Page, { parent:
 * "parent"; order: "rank" }>`. The type stays a table. No write puts a row
 * under itself or under a row below it, a delete takes the rows below along,
 * and on a table with deletedAt a restore brings back what its delete took.
 * Tree keeps deletedWith as an owned column: on a deleted row, the key of the
 * row whose delete took it. Its operations are tree.moveTo, tree.ancestors,
 * tree.subtree and tree.copy. Like Timers, it resolves to the empty object
 * type; the first type argument is the table itself.
 */
export type Tree<T, C extends TreeOn<T>> = NonNullable<unknown>;

/** A Pool member's availability (D104): open, near its limit, or out. */
export type PoolAvailability = "open" | "near" | "out";

/** Pool's config on a table (D104): the field that ranks its members, how long a member is out when no time is named, how often an out member past its time is rechecked, and the permission markOut and reportRoom need. */
export interface PoolOn<T> {
  /** The own number field whose value ranks the members, lowest first, ties by key. */
  readonly order: FieldOf<T>;
  /** How long a member is out when markOut or a check names no time, in milliseconds, at least 1000; thirty minutes when absent. */
  readonly outForMs?: number;
  /** How often an out member past its outUntil is rechecked, in milliseconds, at least 1000; two minutes when absent. */
  readonly recheckAfterMs?: number;
  /** The permission markOut and reportRoom need; any caller the route admits when absent. pick needs none. */
  readonly permission?: string;
}

/**
 * A pool of interchangeable rows (D104):
 * `export abstract class Account implements Pool<Account, { order: "rank" }>`.
 * The type stays a table. Pool keeps each row's availability, outUntil,
 * outReason and checkedAt as owned columns, arms an out row's recheck as a
 * message of the table's deadline queue and writes each recheck's event to
 * its event queue, which the API's @behaviorWorker(Account) runs, handing
 * each event to the project's Workers method; its operations (pool.markOut,
 * pool.reportRoom, and pool.pick, a read of the table as a whole) change and
 * read them. The behaviors' core alone implements it: no engine type
 * composes it. Like Timers, it resolves to the empty object type; the first
 * type argument is the table itself.
 */
export type Pool<T, C extends PoolOn<T>> = NonNullable<unknown>;

/**
 * Where a rollup reads from on a table (D104's step 4): the table whose
 * rows point at the row (schema) and its to-one relation to this table
 * (link), the rows a HasMany of the table lists.
 */
export interface RollupSourceOn {
  /** The table whose rows point at this one; it composes a behavior, Workflow among them. */
  readonly schema: string;
  /** Its to-one relation to this table. */
  readonly link: string;
}

/**
 * One rollup of RollupsOn<T> (D104's step 4). count, all and any take no
 * field; countBy takes a string, enum or boolean field of the linking
 * table, or "Workflow.status", its Workflow's status; sum, min and max a
 * number field. all and any may gate states of the table's one Workflow
 * and count only terminal states with the outcomes they list. latest
 * waits for a later step on a table.
 */
export type RollupOn =
  | (RollupSourceOn & { readonly function: "count" })
  | (RollupSourceOn & { readonly function: "countBy" | "sum" | "min" | "max"; readonly field: string })
  | (RollupSourceOn & {
      readonly function: "all" | "any";
      /** The states of the table's Workflow that a transition into waits for the rollup to hold. */
      readonly gatedStates?: readonly string[];
      /** The outcomes a linked row's terminal state must have to count; every outcome when absent. */
      readonly outcomes?: readonly WorkflowOutcome[];
      /**
       * The moves into the gated states the gate lets through though the
       * rollup does not hold (D104's Barrier): a caller's who holds
       * permission, and the move each named deadline of the table's Timers
       * makes as it falls due, its then moving into a gated state.
       */
      readonly exemptions?: { readonly permission?: string; readonly deadlines?: readonly string[] };
    });

/** Rollups' config on a table (D104's step 4): the rollups, by name. */
export interface RollupsOn<T> {
  /** The rollups, by name: camelCase, at most 64 characters. */
  readonly rollups: Readonly<Record<string, RollupOn>>;
}

/**
 * Values derived from the rows that point at a table's row (D104's step
 * 4): `export abstract class Project implements Rollups<Project, { rollups:
 * { done: { schema: "Task"; link: "project"; function: "all"; gatedStates:
 * ["done"] } } }>`. The type stays a table. Rollups keeps no column: a
 * read of the row computes its values through the core, and an all or any
 * rollup that gates a state holds a transition into it until the rollup
 * holds. Like Timers, it resolves to the empty object type; the first type
 * argument is the table itself.
 */
export type Rollups<T, C extends RollupsOn<T>> = NonNullable<unknown>;

/** Dependencies' config on a table (D104's step 4): the tables whose rows may block it, the gated states and the outcomes that finish a blocker. */
export interface DependenciesOn<T> {
  /** The tables whose rows may block this table's, each composing one Workflow; the table itself when absent. */
  readonly schemas?: readonly string[];
  /** The states of the table's Workflow that a transition into waits for every blocker to finish; every terminal state when absent. */
  readonly gatedStates?: readonly string[];
  /** The outcomes of a blocker's terminal state that finish it; success when absent. */
  readonly satisfiedBy?: readonly WorkflowOutcome[];
}

/**
 * Blockers between a table's rows (D104's step 4): `export abstract class
 * Task implements Dependencies<Task, { gatedStates: ["done"] }>`. The type
 * stays a table. Dependencies keeps a row's blockers in a sub-table
 * (task_dependencies_blockers), and holds a transition of the table's one
 * Workflow into a gated state while a blocker is not finished; its
 * operations (dependencies.addBlocker, removeBlocker, listBlockers) change
 * and read them, and a create takes blockers in its parameters. Like
 * Timers, it resolves to the empty object type; the first type argument is
 * the table itself.
 */
export type Dependencies<T, C extends DependenciesOn<T>> = NonNullable<unknown>;

/** When a step of BlueprintOn<T> is stamped (D149): the table's own field equals a value, or is a list that includes one, compared as JSON. */
export type BlueprintWhenOn<T> =
  | { readonly field: Extract<keyof T, string>; readonly equals: unknown }
  | { readonly field: Extract<keyof T, string>; readonly includes: unknown };

/** One step of BlueprintOn<T>'s template (D149): the steps whose children block its child, when it is stamped, and the child's own fields beside its key and the copied ones. */
export interface BlueprintStepOn<T> {
  /** The keys of the steps of the template whose children block this step's child. */
  readonly after?: readonly string[];
  /** Stamps the step only when it holds; always when absent. A step left out passes the steps it comes after on to the steps that come after it. */
  readonly when?: BlueprintWhenOn<T>;
  /** Fields of the child, beside its key and the copied fields. */
  readonly data?: Readonly<Record<string, unknown>>;
}

/** Blueprint's config on a table (D149): the child table, its to-one relation to this one, the field each child holds its step's key in, the template's steps by key, and what each child copies. */
export interface BlueprintOn<T> {
  /** The child table. It composes Constants over keyField and every copied field, Dependencies when a step comes after another, and not Blueprint. */
  readonly schema: string;
  /** The child table's to-one relation to this table, through which each child points at its parent. */
  readonly parentLink: string;
  /** A string field of the child table that each child holds its step's key in. */
  readonly keyField: string;
  /** The steps, by key: letters, digits, dots, underscores, colons and hyphens, at most 500 of them. */
  readonly steps: Readonly<Record<string, BlueprintStepOn<T>>>;
  /** Fields of this table copied to every child, a field of the child table of the same name. */
  readonly copyFields?: readonly Extract<keyof T, string>[];
  /** To-one relations of this table copied to every child, a relation of the child table of the same name to the same table. */
  readonly copyLinks?: readonly Extract<keyof T, string>[];
}

/**
 * Children created with their parent (D149): `export abstract class Batch
 * implements Blueprint<Batch, { schema: "Job"; parentLink: "batch";
 * keyField: "step"; steps: { fetch: {}; index: { after: ["fetch"] } } }>`.
 * The type stays a table. A create of a row stamps a row of the child
 * table per step whose when holds, in the create's change set, each through
 * the child table's own create, with its key, the copied fields and
 * relations, the step's data, its relation to the row, and its blockers in
 * the child table's Dependencies, so the steps run in the template's order.
 * Blueprint keeps no column: a read of the row computes its children, the
 * child rows that point at it. Like Timers, it resolves to the empty
 * object type; the first type argument is the table itself.
 */
export type Blueprint<T, C extends BlueprintOn<T>> = NonNullable<unknown>;

/** One derived field of DerivedOn<T> (D73, #650): what it is derived from, each an own field of the table, never itself or another derived field, or a path of to-one relations to a field of the row they reach ("customer.tier"); what the model is asked; the label of its model; and the states of the table's Workflow it is derived in. */
export interface DerivedFieldOn<T> {
  readonly from: readonly (Extract<keyof T, string> | `${Extract<keyof T, string>}.${string}`)[];
  /** What the model is asked, given the inputs: 1 to 4000 characters. */
  readonly instruction: string;
  /** A label the deployment maps to a provider's model, which the core only compares. */
  readonly model: string;
  /** The states of the table's one Workflow in which the field is derived; every state when absent. */
  readonly states?: readonly string[];
}

/** Derived's config on a table (D73, D103's step 4): the derived fields, by the table's own field, the permission a deriver needs and how many failed attempts a field takes. */
export interface DerivedOn<T> {
  readonly fields: { readonly [F in Extract<keyof T, string>]?: DerivedFieldOn<T> };
  /** The permission a deriver needs to pull, settle and apply values. */
  readonly permission: string;
  /** How many failed attempts a field takes before it waits for its inputs to move: 1 to 10, 3 when absent. */
  readonly maxAttempts?: number;
}

/**
 * Own fields a model outside the core fills (D73, D103's step 4):
 * `export abstract class Ticket implements Derived<Ticket, { fields: { category: { from: ["subject", "body"]; instruction: "Classify the request."; model: "standard" } }; permission: "tickets.derive" }>`.
 * The type stays a table, and a derived field is an own field of it, typed
 * by the table, whose JSON Schema is the output a deriver asks for. Derived
 * keeps each derived field's hashes, override and attempts in a sub-table
 * (ticket_derived_derivations); a deriver pulls the stale fields with
 * derived.staleDerivations and settles its answers with
 * derived.settleDerivations, operations of the table as a whole, which
 * write each row's values through derived.applyDerived; a caller's write of
 * a derived field overrides it until derived.rederive. Like Timers, it
 * resolves to the empty object type; the first type argument is the table
 * itself.
 */
export type Derived<T, C extends DerivedOn<T>> = NonNullable<unknown>;

/** One formula field of FormulasOn<T> (#1312, #1313, #1314, #1315, #1319): what its function reads, each an own field of the table, other formula fields among them and never itself, a path of to-one relations to a field of the row they reach ("customer.tier"), a set the config declares, or a field of a lookup's row or of the row before ("price.unit"); the function's name or its source, one and never both; a text to move when a named function's body changes; and whether a caller may write the field over its function. */
export type FormulaFieldOn<T, S extends string = never, R extends string = never> = {
  readonly from: readonly (Extract<keyof T, string> | `${Extract<keyof T, string> | R}.${string}` | S)[];
  /** A text the author moves when a named function's body changes, so that every row's value is stale again. */
  readonly revision?: string;
  /** Whether a caller may write the field over its function (#1319). The write then holds until formulas.recompute: the field is not stale and no settle writes it, and what reads it reads the value written. */
  readonly overridable?: boolean;
} & (
  | {
      /** The name of the function that computes the value, which the host maps to code and the core only compares: 1 to 200 characters. */
      readonly function: string;
      readonly source?: never;
    }
  | {
      /** The function itself: one JavaScript or TypeScript function of an object of its inputs, which a host with an evaluator runs: 1 to 8192 characters. An edit of it makes every row's value stale. */
      readonly source: string;
      readonly function?: never;
    }
);

/** The tests a set's where takes of a field (#1315), which are the ORM's filter's by the same names: one or more, every one of which a row passes. An order (gt, gte, lt, lte) is of a number, a string, a date or a date-time field: numbers by value, strings by code point, a date by the day and a date-time by the instant. A date's operand is its text ("2026-01-31"), and a date-time's its text with its zone ("2026-01-31T09:00:00Z"). */
export type FormulaSetTestsOn =
  | FormulaSetTest<"eq", string | number | boolean>
  | FormulaSetTest<"ne", string | number | boolean>
  | FormulaSetTest<"gt", string | number>
  | FormulaSetTest<"gte", string | number>
  | FormulaSetTest<"lt", string | number>
  | FormulaSetTest<"lte", string | number>
  | FormulaSetTest<"in", readonly (string | number | boolean)[]>
  | FormulaSetTest<"isNull", boolean>;

/** The members a set's tests of a field may hold, each with its operand. */
interface FormulaSetOperands {
  /** The field has a value equal to this one; numbers compare by value. */
  readonly eq?: string | number | boolean;
  /** The field has no value equal to this one: a field with no value passes. */
  readonly ne?: string | number | boolean;
  /** The field has a value after this one. */
  readonly gt?: string | number;
  /** The field has a value equal to this one or after it. */
  readonly gte?: string | number;
  /** The field has a value before this one. */
  readonly lt?: string | number;
  /** The field has a value equal to this one or before it. */
  readonly lte?: string | number;
  /** The field has a value equal to one of these, at most 64; an empty list filters nothing. */
  readonly in?: readonly (string | number | boolean)[];
  /** The field has no value (true), or has one (false). */
  readonly isNull?: boolean;
}

/** A set's tests of a field that hold the test K, so that tests with none are refused. */
type FormulaSetTest<K extends keyof FormulaSetOperands, V> = FormulaSetOperands & { readonly [P in K]-?: V };

/** What a row of a set holds (#1315), by own field of the set's table or by a field of the row one to-one relation of it reaches ("product.category"): 1 to 8, each a string, a number or a boolean the field equals, or the tests of the field, every one of which the row passes: `{ kind: "goods"; amount: { gte: 10; lt: 100 } }`. */
export type FormulaSetConditionOn = Readonly<Record<string, string | number | boolean | FormulaSetTestsOn>>;

/** The rows of a set of FormulasOn<T> (#1315): the table whose rows point at this one, the to-one relation they point through, and what a row holds to be among them. */
interface FormulaSetSourceOn {
  /** The table whose rows point at this one, which composes a behavior. */
  readonly schema: string;
  /** Its to-one relation to this table. */
  readonly link: string;
  /** What a row holds to be in the set. */
  readonly where?: FormulaSetConditionOn;
  /** Conditions of which a row meets one, beside its where when it has one: 1 to 8. */
  readonly or?: readonly FormulaSetConditionOn[];
}

/**
 * One set of FormulasOn<T> (#1315): the rows of another table that point
 * at the row, folded to one number (their count, or the sum, min or max of
 * a number field) or handed to the function as the fields named of each,
 * 1 to 16, in key order. A set reads at most 10,000 rows and hands at most
 * 1,000: past that the fields that read it settle with an error.
 */
export type FormulaSetOn =
  | (FormulaSetSourceOn & { readonly fold: "count"; readonly field?: never; readonly fields?: never })
  | (FormulaSetSourceOn & { readonly fold: "sum" | "min" | "max"; readonly field: string; readonly fields?: never })
  | (FormulaSetSourceOn & { readonly fields: readonly string[]; readonly fold?: never; readonly field?: never });

/** One lookup of FormulasOn<T> (#1315): the one row of another table whose unique key holds what fields of this row hold. The table composes a behavior and declares no `@audience`. */
export interface FormulaLookupOn<T> {
  /** The table the row is of. */
  readonly schema: string;
  /** Every field of that table's key, or of one unique index of it, each with the own field of this table that holds its value, which is no formula. */
  readonly key: Readonly<Record<string, Extract<keyof T, string>>>;
}

/** Formulas' config on a table (#1312, #1315): the formula fields, by the table's own field, the sets, the lookups and the rows before they read, each by a name no field of the table has, and the permission a host needs to read what is pending and to settle. S is the sets' names and R those of the lookups and of the rows before, which Formulas<T, C> reads from the config. */
export interface FormulasOn<T, S extends string = never, R extends string = never> {
  readonly fields: { readonly [F in Extract<keyof T, string>]?: FormulaFieldOn<T, S, R> };
  /** The sets of rows that point at the row, by the name a field's from reads them under: at most 16, each read by a field. */
  readonly sets?: { readonly [N in S]: FormulaSetOn };
  /** The rows of other tables found by a unique key, by the name a field's from reads their fields under ("price.unit"): at most 16, each read by a field. */
  readonly lookups?: { readonly [N in R]?: FormulaLookupOn<T> };
  /** The rows before this one, by the name a field's from reads their fields under ("previous.balance"): each the own field that carries Ordered, in whose order and group the row before is. At most 4, on a table that declares no `@audience`. */
  readonly before?: { readonly [N in R]?: Extract<keyof T, string> };
  /** The permission a host needs to read what is pending and to settle values. */
  readonly permission: string;
}

/** The names of the sets a Formulas config declares. */
export type FormulaSetNames<C> = C extends { readonly sets: infer Sets } ? Extract<keyof Sets, string> : never;

/** The names of the lookups and of the rows before a Formulas config declares. */
export type FormulaRowNames<C> =
  | (C extends { readonly lookups: infer Lookups } ? Extract<keyof Lookups, string> : never)
  | (C extends { readonly before: infer Before } ? Extract<keyof Before, string> : never);

/**
 * Own fields a function computes from other own fields of the row (#1312,
 * #1313):
 * `export abstract class Line implements Formulas<Line, { fields: { subtotal: { from: ["quantity", "unitPrice"]; function: "lines.subtotal" }; total: { from: ["subtotal", "taxRate"]; function: "lines.total" } }; permission: "lines.compute" }>`.
 * The type stays a table, and a formula field is an own field of it, typed
 * by the table and optional, so a list filters and sorts on its column.
 * The core runs no function: it holds a field stale while the hash of its
 * function, revision and inputs differs from the one it was settled under,
 * keeps the fields in dependency order and refuses a circle. A host reads
 * a row's stale fields with formulas.pending, or the table's with
 * formulas.staleFormulas, computes them, and writes them with
 * formulas.settle; a caller's write of a formula field is refused, unless
 * the field is `overridable: true` (#1319): the write then holds, read as
 * formulas.overridden with who wrote it and when, until formulas.recompute
 * gives the field back to its function.
 *
 * A function reads beyond the row what the config declares (#1315): a
 * field of a row a path of to-one relations reaches, and a set of the rows
 * that point at the row:
 * `Formulas<Order, { sets: { amounts: { schema: "Line"; link: "order"; fold: "sum"; field: "amount" } }; fields: { total: { from: ["amounts", "shipping", "customer.tier"]; function: "orders.total" } }; permission: "orders.compute" }>`.
 * A write of a row of a set makes the fields that read it stale on the row
 * it points at; a write of a row a path reaches shows at the next read.
 *
 * It also reads a row of another table found by a unique key, and the row
 * before this one in the order and group of an Ordered field:
 * `Formulas<Entry, { lookups: { rate: { schema: "Rate"; key: { currency: "currency" } } }; before: { previous: "position" }; fields: { balance: { from: ["previous.balance", "amount", "rate.value"]; function: "ledger.balance" } }; permission: "ledger.compute" }>`.
 * A write of either row makes the fields that read it stale.
 *
 * Like Timers, it resolves to the empty object type; the first type
 * argument is the table itself.
 */
export type Formulas<T, C extends FormulasOn<T, FormulaSetNames<C>, FormulaRowNames<C>>> = NonNullable<unknown>;

/** Provenance's config on a table (D73, D103's step 4): the fields it records, which writes enter review, and the states of the table's Workflow a move into which requires fields out of review. */
export interface ProvenanceOn<T> {
  /** The table's own fields it records; every one when absent. */
  readonly fields?: readonly Extract<keyof T, string>[];
  /** Which writes enter review: the behaviors whose writes are proposed, the confidence at or above which one is accepted with no reviewer, and the permission a reviewer needs. */
  readonly review?: { readonly sources: readonly string[]; readonly below?: number; readonly permission: string };
  /** By state of the table's one Workflow, the recorded fields a move into it requires out of review, or all. */
  readonly gates?: Readonly<Record<string, { readonly reviewed: readonly Extract<keyof T, string>[] | "all" }>>;
}

/**
 * Who set each of a table's own fields last, and through what (D73, D103's
 * step 4): `export abstract class Ticket implements Provenance<Ticket, { review: { sources: ["Derived"]; permission: "tickets.review" } }>`.
 * The type stays a table. Provenance records each field's last write, its
 * source (caller, or the behavior whose operation wrote it), who made it and
 * for whom, when and with what confidence, in a sub-table
 * (ticket_provenance_records); with review, a write from a source is
 * proposed until a reviewer accepts or rejects it (provenance.accept,
 * reject), and the owned column provenance_in_review, which a list filters
 * on, holds whether any field is proposed. A gate holds a move of the
 * table's Workflow into its state while a field it lists is proposed. Like
 * Timers, it resolves to the empty object type; the first type argument is
 * the table itself.
 */
export type Provenance<T, C extends ProvenanceOn<T>> = NonNullable<unknown>;

/** A count Stock reads, or the own field of the table that holds one. */
export type StockAmountOn<T> = number | { readonly field: Extract<keyof T, string> };

/** Stock's config on a table (D70, D103's step 4): the permission receiving, adjusting and counting need, the unit price a hold returns, when a row reads low, the most one item holds, and whether a hold may take more than is available. */
export interface StockOn<T> {
  /** What receiveStock, adjustStock and countStock need; a count below what claims hold needs its .override. */
  readonly permission: string;
  /** The own integer field that holds the unit price, in its currency's minor units, and the currency: an ISO 4217 code or the own field that holds one. */
  readonly price?: { readonly field: Extract<keyof T, string>; readonly currency: string | { readonly field: Extract<keyof T, string> } };
  /** Stock.low is true while available is at or below this count or the own field's. */
  readonly lowAt?: StockAmountOn<T>;
  /** The most units one claim item holds, at least 1. */
  readonly maxPerHold?: number;
  /** Whether a hold may take more than is available; false when absent. */
  readonly backorder?: boolean;
}

/**
 * Units a supply counts (D70, D103's step 4): `export abstract class
 * Inventory implements Stock<Inventory, { permission: "stock.adjust";
 * price: { field: "priceCents"; currency: "GBP" } }>`. The type stays a
 * table. Stock keeps onHand and held as owned columns (stock_on_hand,
 * stock_held), each change of what is on hand a row of its ledger
 * (inventory_stock_movements) and its record of each claim item it holds
 * in another (inventory_stock_holds); available and low are computed at a
 * read. Its operations (stock.receiveStock, adjustStock, countStock and
 * listStockMovements) change and read them, and it implements the contract
 * Supply: Holds calls its holdFor, commitFor, releaseFor and returnFor on
 * the row, each holding the row's lock, and asks its checkHold, so a caller
 * takes units through a claim alone. Like Timers, it resolves to the empty
 * object type; the first type argument is the table itself.
 */
export type Stock<T, C extends StockOn<T>> = NonNullable<unknown>;

/** What each item of a hold asks: a quantity of units, a count or an own field (an each hold's element's field), or an interval of time from a date-time field, ending at another or after durationMs. */
export type HoldAskOn =
  | { readonly quantity: number | { readonly field: string } }
  | { readonly interval: { readonly start: string; readonly end: string } | { readonly start: string; readonly durationMs: number } };

/** One hold of HoldsOn<T> (D70): a to-one relation of the table (one item), or an own list field each of whose elements names a key of the supply table schema; the supply implements Supply (Stock or Calendar). */
export type HoldOn<T> = HoldAskOn &
  (
    | { readonly link: Extract<keyof T, string> }
    | { readonly each: { readonly field: Extract<keyof T, string>; readonly target: string }; readonly schema: string }
  );

/** Holds' config on a table (D70, D103's step 4): the holds by name, the states of the table's Workflow that take, commit, release and return them, and the most items a claim holds. */
export interface HoldsOn<T> {
  /** The holds, by name: camelCase, at most 16. */
  readonly holds: Readonly<Record<string, HoldOn<T>>>;
  /** The states whose entry takes the holds; the create alone when absent. */
  readonly takeOn?: readonly string[];
  /** The states whose entry commits what is held. */
  readonly commitOn?: readonly string[];
  /** The states whose entry lets go of what is held. */
  readonly releaseOn?: readonly string[];
  /** The states whose entry puts committed units back. */
  readonly returnOn?: readonly string[];
  /** The most items the holds ask together, 1 to 1000; 100 when absent. */
  readonly maxItems?: number;
  /** The Workflow whose status moves the holds: its field, when the table has several. */
  readonly status?: string;
}

/**
 * One claim's holds on any supply, tied to its Workflow (D70, D103's step
 * 4): `export abstract class Checkout implements Holds<Checkout, { holds: {
 * lines: { each: { field: "lines"; target: "inventoryId" }; schema:
 * "Inventory"; quantity: { field: "quantity" } } }; takeOn: ["held"];
 * commitOn: ["placed"]; releaseOn: ["cancelled"] }>`. The type stays a
 * table, beside its status Workflow. Holds keeps state and total as owned
 * columns (holds_state, holds_total), which a Reactions rule hears, and
 * each item it has taken in a sub-table (checkout_holds_items); items is
 * computed at a read, the items not taken yet pending. Entering a takeOn
 * state takes every item or none through each supply's Supply, under each
 * supply's lock; commitOn, releaseOn and returnOn move them on; an update
 * of a field a hold reads while it holds is refused. Its operations
 * (holds.retakeHolds, listHolds) take again and read. Like Timers, it
 * resolves to the empty object type; the first type argument is the table
 * itself.
 */
export type Holds<T, C extends HoldsOn<T>> = NonNullable<unknown>;

/** A day's opening hours, each range `["HH:MM", "HH:MM"]` from 00:00 to 24:00, by day of the week. */
export type CalendarDaysOn = Readonly<
  Partial<Record<"mon" | "tue" | "wed" | "thu" | "fri" | "sat" | "sun", readonly (readonly [string, string])[]>>
>;

/** Queue one unit of a linked supply per claim. Holds reserves it on entry to the offered state. */
export interface WaitlistOn<T> {
  readonly claimant: FieldOf<T>;
  readonly offered: string;
  readonly accepted: string;
  readonly released: string;
  readonly offerMs: number;
  readonly offerPermission: string;
}
export type Waitlist<T, C extends WaitlistOn<T>> = NonNullable<unknown>;

/** One business key per row with half-open validity intervals in calendar dates. */
export interface EffectiveDatesOn {
  readonly valueType: "integer" | "number" | "string" | "boolean" | "object";
  readonly writePermission: string;
  readonly readPermission?: string;
}
export type EffectiveDates<T, C extends EffectiveDatesOn> = NonNullable<unknown>;

/** Persist one provider request per row and control recovery when its outcome is unknown. */
export interface ExternalActionOn {
  readonly recovery: "idempotent" | "query" | "manual";
  readonly requestPermission: string;
  readonly workerPermission: string;
  readonly reviewPermission: string;
  readonly leaseMs?: number;
}
export type ExternalAction<T, C extends ExternalActionOn> = NonNullable<unknown>;

/** Count staffed time while a row is in active Workflow states. */
export interface ServiceClockOn {
  readonly status?: string;
  readonly active: readonly string[];
  readonly paused?: readonly string[];
  readonly stopped: readonly string[];
  readonly timeZone: string;
  readonly hours: CalendarDaysOn;
  readonly holidays?: readonly string[];
  readonly calendarVersion: string;
  readonly targetMs: number;
  readonly warningMs?: number;
  readonly permission?: string;
}
export type ServiceClock<T, C extends ServiceClockOn> = NonNullable<unknown>;

/** A set of named requirements for entering Workflow states. */
export interface ChecklistOn<T> {
  readonly status?: string;
  readonly items: Readonly<Record<string, { readonly permission?: string; readonly resetOn?: readonly FieldOf<T>[] }>>;
  readonly gates: Readonly<Record<string, readonly string[]>>;
  readonly frozenIn?: readonly string[];
}
export type Checklist<T, C extends ChecklistOn<T>> = NonNullable<unknown>;

/** Use an empty config on a source and name the reviewed source types on the decision. */
export type EvidenceOn =
  | { readonly schemas?: never; readonly gatedStates?: never; readonly reviewPermission?: never; readonly status?: never }
  | { readonly schemas: readonly string[]; readonly gatedStates: readonly string[]; readonly reviewPermission: string; readonly status?: string };
export type Evidence<T, C extends EvidenceOn> = NonNullable<unknown>;

/** Calendar's config on a table (D70, D103's step 4): weekly hours in an IANA time zone, how many holds may overlap, the grid and the length bounds of a hold, its buffers, the lead time and horizon, and the permission that sets a row's own hours and closures. */
export interface CalendarOn<T> {
  /** The IANA time zone the hours are in, read in the database the core bundles. */
  readonly timeZone: string;
  /** The weekly opening hours, by day. */
  readonly hours: CalendarDaysOn;
  /** How many holds may overlap at once, 1 to 10000, or the own integer field that holds it; 1 when absent. */
  readonly capacity?: number | { readonly field: Extract<keyof T, string> };
  /** The start grid, a whole number of slotMs after an opening time; any whole minute when absent. */
  readonly slotMs?: number;
  /** The shortest hold; slotMs, or a minute, when absent. */
  readonly minMs?: number;
  /** The longest hold, at most 31 days; a day when absent. */
  readonly maxMs?: number;
  /** The time kept free before and after each hold. */
  readonly bufferMs?: { readonly before?: number; readonly after?: number };
  /** How soon after now a hold may start; 0 when absent. */
  readonly leadMs?: number;
  /** How far ahead of now a hold may start; no limit when absent. */
  readonly horizonMs?: number;
  /** What setOpeningHours, addClosure and removeClosure need; nobody may call them when absent. */
  readonly permission?: string;
}

/**
 * Time a supply opens (D70, D103's step 4): `export abstract class Desk
 * implements Calendar<Desk, { timeZone: "Europe/London"; hours: { mon:
 * [["09:00", "17:30"]] }; slotMs: 900000; permission: "desk.manage" }>`.
 * The type stays a table. Calendar keeps its record of each claim item
 * that holds time of the row (desk_calendar_bookings), the row's closures
 * (desk_calendar_closures) and its own hours, time zone and count of
 * closures (desk_calendar_settings) in sub-tables; its fields timeZone,
 * hours and closures are computed at a read. Its operations
 * (calendar.setOpeningHours, addClosure, removeClosure, listBookings, and
 * findAvailability on the table as a whole) set and read them, and it
 * implements the contract Supply: Holds calls its holdFor, commitFor and
 * releaseFor on the row, each holding the row's lock, and asks its
 * checkHold, so a caller books time through a claim alone. Stock and
 * Calendar conflict. Like Timers, it resolves to the empty object type;
 * the first type argument is the table itself.
 */
export type Calendar<T, C extends CalendarOn<T>> = NonNullable<unknown>;

/** Payments' config on a table (D70, D103's step 4): what the row owes, an own integer field in a currency or the total of the table's Holds; the states a move into waits for money, voids in and captures in; what a refund drawn directly and the provider's adapter need; and, on a refund row, the relation to what it refunds and the states that issue it. */
export interface PaymentsOn<T> {
  /** What the row owes: an own integer field in its currency's minor units, or the total of the table's Holds, which the table lists before Payments. */
  readonly amount: { readonly field: Extract<keyof T, string> } | { readonly holds: true };
  /** The currency of an amount from a field: an ISO 4217 code or the own field that holds one. */
  readonly currency?: string | { readonly field: Extract<keyof T, string> };
  /** automatic (the default) or manual, which captures in captureOn's states. */
  readonly capture?: "automatic" | "manual";
  /** With capture manual, the states whose entry captures what is authorized. */
  readonly captureOn?: readonly string[];
  /** By state of the table's Workflow, what a move into it waits for: everything due authorized, or paid. */
  readonly require?: Readonly<Record<string, "authorized" | "paid">>;
  /** The states whose entry voids the attempts a provider can still void. */
  readonly voidOn?: readonly string[];
  /** Whether money captured in a voidOn state is refunded or kept for an operator; keep when absent. */
  readonly afterRelease?: "refund" | "keep";
  /** What refundPayment needs; a refund row refunds when absent. */
  readonly refunds?: { readonly permission: string };
  /** What the provider's adapter needs: recordPaymentEvent, listPaymentActions and settleRefundFor. */
  readonly record: { readonly permission: string };
  /** On a refund row, the required to-one relation to the row it refunds. */
  readonly refundOf?: { readonly link: Extract<keyof T, string> };
  /** On a refund row, the states whose entry asks the row it refunds for its amount. */
  readonly issueOn?: readonly string[];
}

/**
 * What a row owes and how it is settled (D70, D103's step 4): `export
 * abstract class Order implements Payments<Order, { amount: { field:
 * "totalCents" }; currency: "GBP"; require: { placed: "paid" }; record: {
 * permission: "payments.record" } }>`. The type stays a table, beside its
 * status Workflow. Payments keeps due, authorized, captured, refunded,
 * outstanding, overpaid, currency and state as owned columns, which a
 * Reactions rule hears, its attempts, actions, refunds and a refund row's
 * issues in sub-tables (order_payments_attempts and the rest), and the
 * provider events in a table kept for the table as a whole; attempts is
 * computed at a read. Its operations (payments.openPayment,
 * recordPaymentEvent, capturePayment, voidPayment, refundPayment,
 * refundFor, settleRefundFor, and listPaymentActions on the table as a
 * whole) record what a provider's adapter is to do and what it reports;
 * the core calls no provider. Like Timers, it resolves to the empty object
 * type; the first type argument is the table itself.
 */
export type Payments<T, C extends PaymentsOn<T>> = NonNullable<unknown>;

/** Moderation's config on a table (#931): allowed report reasons, permissions, tombstone field, and author field. */
export interface ModerationOn<T> {
  /** The abuse-report reasons callers may submit, at least one and unique. */
  readonly reasons: readonly [string, ...string[]];
  /** The permission a caller needs to view reports, remove/restore content, and apply restrictions. */
  readonly moderatorPermission: string;
  /** The permission a caller needs to escalate an item to platform safety; moderatorPermission when absent. */
  readonly escalatePermission?: string;
  /** The permission whose holder may restrict a peer moderator or owner; absent, no moderator may restrict another moderator or owner. */
  readonly ownerPermission?: string;
  /** The own field of the table replaced with a sanitized tombstone on removal for non-moderators. */
  readonly tombstoneField: Extract<keyof T, string>;
  /** The field of the table holding the author principal subject to timeout/ban actions. */
  readonly authorField: FieldOf<T> | "createdBy";
}

/**
 * Composable content moderation on a reportable table (#931):
 * `export abstract class Post implements Moderation<Post, { reasons: ["spam", ...]; moderatorPermission: "moderation.act"; tombstoneField: "body"; authorField: "createdBy" }>`.
 * Adds owned fields `moderation_removed_at`, `moderation_tombstone_reason`, and
 * internal `moderation_removed_by`, operations `moderation.report`,
 * `moderation.remove`, and `moderation.restore`, and masks `tombstoneField` on
 * non-moderator `@source` views and `Comments` reads when removed.
 */
export type Moderation<T, C extends ModerationOn<T>> = NonNullable<unknown>;

/** Optional truncated commit history config for Collaborative (#697). */
export interface CollaborativeHistoryOn {
  /** Record committed collaborative changes in the truncated history sub-table. */
  readonly enabled?: boolean;
  /** Maximum number of history entries retained per row; 100 when absent. */
  readonly maxEntries?: number;
}

/** Collaborative's config on a table (#697): named collaborative fields, auto-commit behavior, size/rate limits, compaction, and optional truncated history. */
export interface CollaborativeOn<T> {
  /** Own fields of the table edited collaboratively as one Loro CRDT document (text, RichText documents, @jsonField objects, maps, or lists). */
  readonly fields: readonly [FieldOf<T>, ...FieldOf<T>[]];
  /** Automatically commit the merged draft to the row in one transaction whenever it validates; true when absent. */
  readonly autoCommit?: boolean;
  /** Maximum serialized CRDT document size in bytes; 1048576 (1 MiB) when absent. */
  readonly maxDocumentBytes?: number;
  /** Maximum single update payload size in bytes; 262144 (256 KiB) when absent. */
  readonly maxUpdateBytes?: number;
  /** Maximum number of updates one editor may apply per minute; 600 when absent. */
  readonly maxUpdatesPerMinute?: number;
  /** Number of pending updates before compacting the update log into the snapshot; 64 when absent. */
  readonly compactAfterUpdates?: number;
  /** Number of commits before compaction truncates history to a shallow snapshot (0 disables shallow truncation); 100 when absent. */
  readonly shallowAfterCommits?: number;
  /** Optional truncated history sub-table of collaborative commits. */
  readonly history?: CollaborativeHistoryOn;
}

/**
 * Collaborative CRDT editing over named fields of a table (#697):
 * `export abstract class Note implements Collaborative<Note, { fields: ["title", "body"] }>`.
 * The type stays a table. Named collaborative fields (text, @jsonField
 * objects, maps, lists) are edited as one Loro CRDT draft stored in sub-tables
 * (`snapshots`, `updates`, `contributors`, and optional `history`), merged
 * through the server, validated against the table's scalars and constraints
 * before committing to the row in one transaction, and streamed to editors as
 * signals (`draftUpdate`, `draftCommitted`, `draftDiscarded`, `presence`).
 * Like Timers, it resolves to the empty object type; the first type argument
 * is the table itself.
 */
export type Collaborative<T, C extends CollaborativeOn<T>> = NonNullable<unknown>;
