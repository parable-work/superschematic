// The JSON contract of the pure core (D103), as superschematic-rules
// (runtime/engine/rust/rules) reads and writes it: every value that crosses
// the binding, in serde's shape for each Rust type (camelCase members, an
// enum of variants with data as an object keyed by its variant, an enum
// tagged by `kind` where the Rust type says so). The core's README
// (runtime/engine/rust/rules/README.md) is its prose.
//
// The enums the README calls open (Action, ReadRequest, RowWrite,
// SubRowChange, DeadlineChange) gain variants as behaviors need them, so a
// host matches each with a fallback that refuses the command as internal
// rather than assume the union is closed.

export type {
  Anchor,
  UseSpec,
  FieldSpec,
  RelationSpec,
  TypeSpec,
  Caller,
  ListOp,
  Action,
  WriteKind,
  RowImage,
  RowChange,
  Command,
  ReadRequest,
  Cursor,
  TableRef,
  Row,
  SubRow,
  KeyedRow,
  LinkedRows,
  SharedRow,
  Answer,
  LockKey,
  Answered,
  Answers,
  Step,
  Outcome,
  Code,
  Refusal,
  RowRef,
  RowWrite,
  DeadlineRef,
  SubRowChange,
  SubRowWrite,
  SharedRowChange,
  SharedRowWrite,
  OutboxEvent,
  DeadlineChange,
  Signal,
  DecisionReceipt,
  ChangeSet,
} from './core-contract.js';

/** A signal a behavior declares (D77's primitive 2), as its declaration file has it: its name, the JSON Schema of its data, and who sends it: a caller who may read the row, one who may write it, or only the behavior's own operations. */
export interface DeclaredSignal {
  readonly name: string;
  readonly description?: string;
  readonly paramsSchema?: unknown;
  readonly access: 'read' | 'write' | 'operation';
}

/** A field a behavior declares, as its declaration file has it. */
export interface DeclaredField {
  readonly name: string;
  readonly description?: string;
  /** The IR type of the column it takes on a table (D103); a date-time is epoch milliseconds in the core. */
  readonly type?: string;
  readonly volatile?: boolean;
  readonly perReader?: boolean;
  /** True for a value field the behavior does not set when a row is created (Reconcile's observed, D104): on a table its column takes NULL. Only a declaration's value field says it. */
  readonly optional?: boolean;
}

/** A sub-table a behavior declares, as its declaration file has it: its name, the field whose value keys a row within its row, and its typed fields, the key among them. One whose scope is schema is kept for the table as a whole, its rows shared by every row of the type (D103's step 4). */
export interface DeclaredTable {
  readonly name: string;
  readonly description?: string;
  readonly key: string;
  readonly scope?: 'instance' | 'schema';
  readonly fields: readonly DeclaredField[];
}

/** An operation a behavior declares, as its declaration file has it. */
export interface DeclaredOperation {
  readonly name: string;
  readonly description?: string;
  readonly paramsSchema: unknown;
  readonly resultSchema: unknown;
  readonly writes?: boolean;
  readonly scope?: 'instance' | 'schema' | 'namespace';
  /** True for a writing operation of a row that writes beside it (D77's primitive 1, Comments'): its use's sub-tables and shared tables alone, so the row's version stays and no other use's guard is asked. */
  readonly beside?: boolean;
  /** True for one beside its row that makes new rows (#1360, Tree's copy) and writes nothing of a row that was there. */
  readonly creates?: boolean;
  readonly [member: string]: unknown;
}

/**
 * An event a behavior declares it emits about a row (D104), as its
 * declaration file has it: its kind, which names it in its table's event
 * queue and names the Workers method of the API that takes it, what it
 * says, and the JSON Schema of its payload, an object schema.
 */
export interface DeclaredEvent {
  readonly kind: string;
  readonly description?: string;
  readonly payloadSchema?: unknown;
}

/**
 * A contract between behaviors a declaration names (D103, D104): its name,
 * one the behaviors' core defines (Capacity), whether the behavior answers
 * its queries (implements) or asks them of other uses (asks), and what it
 * means here. The core resolves a type's implementers by these, never by a
 * behavior's name.
 */
export interface DeclaredContract {
  readonly name: string;
  readonly role: 'implements' | 'asks';
  readonly description?: string;
}

/**
 * A registered behavior's declaration file, as the compiler registers it
 * (registry/behaviors) and the core reads it in place: the shape
 * of registry.BehaviorDeclaration.
 */
export interface BehaviorDeclaration {
  readonly name: string;
  readonly description?: string;
  readonly configSchema?: unknown;
  readonly createParamsSchema?: unknown;
  readonly requires?: readonly string[];
  readonly conflicts?: readonly string[];
  readonly fields?: readonly DeclaredField[];
  /** The field that holds the value when a type carries the behavior on a field (D103). */
  readonly value?: string;
  /** The sub-tables the behavior keeps per row (D103): each a child table of the row, deleted with it, which only its operations write. */
  readonly tables?: readonly DeclaredTable[];
  /** Whether the behavior arms deadlines, which a table that composes it keeps in a deadline queue (D103). */
  readonly armsDeadlines?: boolean;
  /** Whether the behavior hears its row's writes, which a table that composes it keeps in a change queue its trigger writes (D103). */
  readonly hearsChanges?: boolean;
  /** The deadlines it arms that purge a soft-deleted row, by name, the only ones a deleted row keeps (#1360); absent for none. */
  readonly purges?: readonly string[];
  /** The JSON Schema of the entry a caller presents the behavior as a command's precondition (D16, D104); absent for a behavior that takes none. */
  readonly preconditionSchema?: unknown;
  readonly operations?: readonly DeclaredOperation[];
  /** The events the behavior emits about a row (D104): a table that composes it keeps them in an event queue, which a behavior worker hands to the project's handler. Only a behavior the core alone implements declares any; absent for none. */
  readonly events?: readonly DeclaredEvent[];
  /** The contracts between behaviors it implements or asks (D104): Budget implements Capacity, which Pool asks; absent for none. */
  readonly contracts?: readonly DeclaredContract[];
  /** The signals it declares (D77's primitive 2): typing, viewing and draft of Comments; absent for none. */
  readonly signals?: readonly DeclaredSignal[];
  readonly vetoes?: readonly { readonly code: string; readonly description?: string }[];
  /** The rules of a declarative behavior (D103's step 5), in the vocabulary the core interprets: a behavior no Rust implements, which a host hands the core with declare. Absent for one the core implements. */
  readonly rules?: Record<string, unknown>;
  readonly [member: string]: unknown;
}

/**
 * A recurrence the core dates (D152), the core's expand operation's input:
 * an anchor (`calendar`, an RFC 5545 RRULE from a wall start; `afterDone`,
 * `every` after the last completion; `relative`, `offset` from a date and,
 * with `every`, from each of its anniversaries), the zone its wall times
 * are read in (UTC when absent), the adjustment of a due date that falls on
 * a weekend day or a holiday, the lead times (ISO 8601 spans: P14D, -P60D,
 * PT12H), and the window [from, to) of due instants in epoch milliseconds.
 */
export interface ExpandInput {
  readonly anchor: 'calendar' | 'afterDone' | 'relative';
  readonly timeZone?: string;
  /** The RRULE, with or without its `RRULE:` name: FREQ=YEARLY;BYMONTH=10;BYMONTHDAY=31. */
  readonly rule?: string;
  /** A wall date or date-time: the rule's start (calendar), the first due when nothing is done and the time of day (afterDone). */
  readonly start?: string;
  readonly every?: string;
  /** When the last occurrence was done, in epoch milliseconds (afterDone). */
  readonly lastDone?: number;
  /** A wall date or date-time, or epoch milliseconds (relative). */
  readonly date?: string | number;
  readonly offset?: string;
  readonly adjust?: 'none' | 'before' | 'after';
  /** The days a due date moves off; Saturday and Sunday when absent. */
  readonly weekendDays?: readonly string[];
  /** Wall dates a due date moves off: the holiday calendar's rows. */
  readonly holidays?: readonly string[];
  readonly opensBefore?: string;
  readonly remindBefore?: string;
  readonly overdueAfter?: string;
  readonly from?: number;
  readonly to?: number;
  /** At most this many occurrences, 1 to 5000; 1000 when absent. */
  readonly limit?: number;
}

/** One dated occurrence of a recurrence (D152). */
export interface ExpandedOccurrence {
  /** Its nominal wall date-time, before the adjustment: 2026-10-31T09:00. */
  readonly key: string;
  /** The wall date-time it falls due at, after the adjustment. */
  readonly due: string;
  readonly dueAt: number;
  readonly opensAt?: number;
  readonly remindAt?: number;
  readonly overdueAt: number;
  /** Why the adjustment moved it. */
  readonly shifted?: 'weekend' | 'holiday';
  /** An afterDone occurrence past the first, dated as if each before it were done on its due date. */
  readonly projected?: true;
}

/** What the core's expand operation answers (D152). */
export interface Expansion {
  readonly occurrences: readonly ExpandedOccurrence[];
  /** Whether more occurrences lie in the window past the limit. */
  readonly more: boolean;
}

/**
 * What a RichText field's document may hold (#1348): the field's JSON
 * Schema as the build writes it, whose x-rich-text lists the field's own
 * blocks. A generated types package's validators export one per field
 * (PageBodyRichText).
 */
export interface DocumentSpec {
  readonly type?: string | readonly string[];
  readonly 'x-rich-text'?: { readonly blocks?: readonly object[] };
}

/** A node of a RichText field's document (#1348): the document itself, a block, or a piece of text. */
export interface DocumentNode {
  type: string;
  attrs?: Record<string, unknown>;
  content?: DocumentNode[];
  marks?: { type: string; attrs?: Record<string, unknown> }[];
  text?: string;
}

/** How documentToMarkdown writes a document. */
export interface DocumentMarkdownOptions {
  /** Writes each block's id in a comment before it, which documentFromMarkdown reads back. */
  readonly ids?: boolean;
}
