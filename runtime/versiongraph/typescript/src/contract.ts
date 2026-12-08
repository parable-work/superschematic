// The JSON contract of the version-graph core (runtime/versiongraph/README.md)
// as TypeScript types. Every member is named exactly as the contract names it.
//
// Nothing checks these types at run time. The vector suite
// (test/vectors.test.ts) keeps them honest: it decodes every vector's input
// and output through them, with one decoder field per member that the
// compiler requires to cover the type exactly, checks each literal union
// against a record the compiler requires to list it exactly, and compares
// the decoded JSON, member order included, with the vector. It also fails
// when a member or literal here appears in no vector. So a member or a
// literal missing, extra or misnamed here fails it.

/** How a content column merges. */
export type Unit = "atomic" | "keyed" | "jsonSchema";

/** The class of one value: what the schema runtime's JSON for a field's type distinguishes. */
export type ElementClass =
  | "string"
  | "integer"
  | "number"
  | "boolean"
  | "uuid"
  | "dateTime"
  | "date"
  | "time"
  | "duration"
  | "enum"
  | "json"
  | "decimal"
  | "vector";

/**
 * A column's value class: an element class, a list of one (`[]`) or a list
 * of lists (`[][]`). A storage adapter normalizes the column by it
 * (runtime/versiongraph/README.md, "Canonical rows").
 */
export type ValueClass = ElementClass | `${ElementClass}[]` | `${ElementClass}[][]`;

/** A kind's `unit`: the whole entity as one conflict unit. */
export type EntityUnit = "entity";

/** A kind's containment edge. */
export interface ParentEdge {
  /** The column holding the parent row's entity key (a string, or null for none). */
  key: string;
  /** The parent's kind, which may be the kind itself. */
  kind: string;
}

/**
 * What a kind's history keeps: the facts the sql generator's triggers and
 * prune function hold, for a storage adapter that writes history itself.
 * The core checks it against the kind's columns and does not read it
 * otherwise.
 */
export interface KindHistory {
  /** How many days of history pruning keeps, an integer from 1 to 2147483647; absent for no retention. */
  retentionDays?: number;
  /** The columns every history image leaves out: none is content, nor a role column other than the author. */
  exclude: string[];
  /** The column a delete's image names its actor in, which history keeps; absent for none. */
  actor?: string;
}

/** Which column of a kind's rows plays which role, and how content merges. */
export interface KindDescriptor {
  /** The kind's name: the tree member that holds its rows. Unique. */
  kind: string;
  /** The table that holds the kind's rows. */
  table: string;
  /** The table that holds the kind's history images. */
  historyTable: string;
  /**
   * The table that holds the released tree's rows of the kind, which a
   * storage adapter rewrites at each release; absent for a kind that keeps
   * none. The core does not read it.
   */
  releasedTable?: string;
  /** The entity key column: the logical identity rows are matched on. */
  key: string;
  /** The row id column. */
  id: string;
  /** The column naming the ref the row was written on. */
  ref: string;
  /**
   * The column holding the graph root's key, which a storage adapter writes
   * on every row. The core does not read it.
   */
  root?: string;
  /** A boolean column; true marks the row as the entity's delete. */
  tombstone: string;
  /** The row version column. */
  version: string;
  /** The column naming who wrote the row; conflicts report it. */
  author?: string;
  parent?: ParentEdge;
  /** The column that orders siblings: an integer, or a string order key. */
  order?: string;
  /** At most one live row. Default false. */
  singleton?: boolean;
  /** A conflict unit per content column; atomic when absent. */
  units?: Record<string, Unit>;
  /**
   * "entity" makes the whole entity one conflict unit: two different edits
   * of it conflict at path "", as an edit against a delete does. Absent,
   * each column or group is a unit. Such a kind names no group and no
   * keyed or jsonSchema column.
   */
  unit?: EntityUnit;
  /**
   * Groups of content columns that merge as one unit each, by name: a
   * group conflicts at /<group>. A group's name is no column of the kind,
   * and each of its columns is atomic and in no other group.
   */
  groups?: Record<string, string[]>;
  /** Columns that are not content. */
  excluded?: string[];
  /** What the kind's history keeps. */
  history: KindHistory;
  /** Every column of the kind's table, with its value class. */
  columns: Record<string, ValueClass>;
}

/** The graph root's table and its key column. */
export interface RootTable {
  table: string;
  key: string;
}

/** The graph descriptor the ORM generator writes as versiongraph/<name>.json. */
export interface Descriptor {
  /** The descriptor format; the core reads version 3 and refuses any other. */
  version: 3;
  /** The graph's name; the core does not read it. */
  graph?: string;
  root: RootTable;
  /**
   * The tables of the graph's refs, commits, patches, release pointers and
   * snapshot entries.
   */
  refTable: string;
  commitTable: string;
  patchTable: string;
  releaseTable: string;
  snapshotTable: string;
  kinds: KindDescriptor[];
}

/**
 * A row keyed by column name: a canonical row once a storage adapter has
 * normalized it. Values are whatever the configured JSON parser gives (see
 * `InitOptions.parse`).
 */
export type Row = Record<string, unknown>;

/** `{"<kind>": [row, ...]}`. A missing kind has no rows. */
export type Tree = Record<string, Row[]>;

export type FindingCode =
  | "absent_parent"
  | "duplicate_entity_key"
  | "singleton"
  | "parent_cycle"
  | "order_out_of_range";

/** A problem in a tree that compose reports and validate lists. */
export interface Finding {
  code: FindingCode;
  kind: string;
  /** Absent for a finding about a whole kind (`singleton`). */
  entityKey?: string;
  message: string;
}

export interface ComposeInput {
  descriptor: Descriptor;
  base: Tree;
  overlay: Tree;
}

export interface ComposeOutput {
  /** Every kind of the descriptor, with no tombstones. */
  tree: Tree;
  findings: Finding[];
}

/** The input a resolution takes a unit's value from. */
export type Take = "base" | "ours" | "theirs";

/** Settles one conflict by taking the unit from one input. */
export interface TakeResolution {
  kind: string;
  entityKey: string;
  path: string;
  take: Take;
}

/** Settles one conflict by giving the unit's value (JSON null is a value). */
export interface ValueResolution {
  kind: string;
  entityKey: string;
  path: string;
  value: unknown;
}

export type Resolution = TakeResolution | ValueResolution;

export interface MergeInput {
  descriptor: Descriptor;
  base: Tree;
  ours: Tree;
  theirs: Tree;
  resolutions?: Resolution[];
}

/**
 * A unit both sides changed differently: a column, an entry of a keyed or
 * jsonSchema column, a group of columns (/<group>), or the whole entity
 * (path ""), for an edit against a delete and for two edits of an entity
 * whose kind is one unit. `base`, `ours` and `theirs` are the unit's values,
 * absent where the unit is absent; a group's is the object of its columns,
 * and for path "" they are whole rows, absent on a deleted side.
 */
export interface Conflict {
  kind: string;
  entityKey: string;
  /** A JSON Pointer into the row, or /<group> for a group of columns. */
  path: string;
  base?: unknown;
  ours?: unknown;
  theirs?: unknown;
  /** The columns of a group, or of an entity that is one unit, that ours and theirs hold differently. */
  columns?: string[];
  oursAuthor?: unknown;
  theirsAuthor?: unknown;
}

export type Side = "ours" | "theirs" | "merged" | "conflict";

/** Where an entity's merged result came from. */
export interface EntityOutcome {
  kind: string;
  entityKey: string;
  side: Side;
  /** True when the result is a delete. */
  deleted?: boolean;
}

export interface MergeOutput {
  /** Every settled entity's result; apply it only when `conflicts` is empty. */
  merged: Tree;
  conflicts: Conflict[];
  entities: EntityOutcome[];
}

export interface DiffInput {
  descriptor: Descriptor;
  from: Tree;
  to: Tree;
}

export type ChangeOperation = "ADD" | "UPDATE" | "DELETE";

export interface Change {
  kind: string;
  entityKey: string;
  operation: ChangeOperation;
  /** `to`'s row: its tombstone for a DELETE, when `to` has one. */
  row?: Row;
}

export interface DiffOutput {
  changes: Change[];
}

/** The input of content_hash and validate. */
export interface TreeInput {
  descriptor: Descriptor;
  tree: Tree;
}

export interface ContentHashOutput {
  /** SHA-256, as lowercase hex, of the tree's canonical content. */
  contentHash: string;
}

export interface ValidateOutput {
  /** Empty for a valid tree. */
  findings: Finding[];
}

/** The input of order_keys. A bound that is absent or null is the start or the end. */
export interface OrderKeysInput {
  /** The key the new keys sort above. */
  before?: string | null;
  /** The key the new keys sort below. */
  after?: string | null;
  /** How many keys to make, from 0 to 1000000. */
  count: number;
}

export interface OrderKeysOutput {
  /** The keys, lowest first: evenly spread, each as short as it can be. */
  keys: string[];
}

/** The input of arrange: one parent's live children of a kind, in the order wanted. */
export interface ArrangeInput {
  descriptor: Descriptor;
  tree: Tree;
  /** A kind whose order is a string key. */
  kind: string;
  /** The parent's entity key; absent or null for the rows that have no parent. */
  parent?: string | null;
  /** The entity key of every live child of the parent, in the order wanted. */
  keys: string[];
}

export interface ArrangeOutput {
  /** The rows that need a new order key, each as an engine writes it, in the order wanted. */
  rows: Row[];
}

/** A transform that moves a column's value to another name, over any value there. */
export interface RenameTransform {
  rename: { from: string; to: string };
}

/** A transform that removes a column. */
export interface DropTransform {
  drop: { column: string };
}

/** A transform that sets a column a row lacks or holds as null; the value is not null. */
export interface FillTransform {
  fill: { column: string; value: unknown };
}

/** A transform that replaces a value equal to a pair's first (as JSON, a number as written) with its second, by the first pair that matches. */
export interface MapTransform {
  map: { column: string; values: [unknown, unknown][] };
}

/** One transform of a kind's rows in an epoch step. No transform names a role column. */
export type EpochTransform = RenameTransform | DropTransform | FillTransform | MapTransform;

/** How a row written before `epoch` reads at it: each kind's transforms, in order. */
export interface EpochStep {
  /** An integer from 1; the steps are listed in rising epoch order. */
  epoch: number;
  kinds: Record<string, EpochTransform[]>;
}

/** The input of upgrade: a tree written at epoch `from`, read at epoch `to`. */
export interface UpgradeInput {
  descriptor: Descriptor;
  /** The graph's epoch steps, each at most `to`. */
  epochs: EpochStep[];
  from: number;
  to: number;
  tree: Tree;
}

export interface UpgradeOutput {
  /** The tree as epoch `to` reads it, with every kind of the descriptor. */
  tree: Tree;
}

/** The core's operations, as the vectors and the C ABI (`vg_<op>`) name them. */
export type OperationName =
  | "compose"
  | "merge"
  | "diff"
  | "content_hash"
  | "validate"
  | "order_keys"
  | "arrange"
  | "upgrade";

export type ErrorCode =
  | "invalid_json"
  | "invalid_request"
  | "invalid_descriptor"
  | "unknown_kind"
  | "invalid_row"
  | "duplicate_entity_key"
  | "order_out_of_range"
  | "invalid_resolution"
  | "unmatched_resolution"
  | "no_order_key"
  | "order_not_a_key"
  | "invalid_arrangement"
  | "invalid_transform"
  | "internal";

/** What the core returns for a refused input. */
export interface ErrorDocument {
  error: {
    code: ErrorCode;
    message: string;
  };
}
