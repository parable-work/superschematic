// Tree's class (D103, #1360): the build derives tree.behavior.json from it
// (make behaviors), which the behaviors' core reads.
import { declaresBehavior, type Integer, type JsonSchema } from "@superschematic/db";

/** An own field or a relation of the table, by its name. */
type FieldName = JsonSchema<string, { pattern: "^[A-Za-z][A-Za-z0-9_]{0,63}$" }>;

interface TreeConfig {
  /**
   * The to-one relation of the table to itself that holds a row's parent. A
   * row whose parent holds none is at the top. It stays while the table has
   * rows.
   */
  parent: FieldName;
  /**
   * The table's Ordered field, whose within is the parent: the order of the
   * rows under one parent. moveTo and copy take a place in it.
   */
  order?: FieldName;
  /** An own text field that ancestors and subtree answer beside each row's id. */
  label?: FieldName;
  /** How many levels the tree may have, the top one counted; 64 when absent. */
  maxDepth?: JsonSchema<Integer, { minimum: 1; maximum: 256 }>;
  /**
   * The most rows one delete may take along and one copy may make, and how
   * many one purge deletes at a time; 1000 when absent.
   */
  maxRows?: JsonSchema<Integer, { minimum: 1; maximum: 5000 }>;
  /**
   * Deletes a row in the trash for good, with every deleted row below it,
   * this long after its delete. The table keeps deleted rows (deletedAt). A
   * deleted row stays until it is restored when absent.
   */
  trash?: {
    /** How many days a deleted row stays in the trash. */
    purgeAfterDays: JsonSchema<Integer, { minimum: 1; maximum: 3650 }>;
  };
}

type RowId = JsonSchema<string, { minLength: 1; maxLength: 256 }>;

/** The codes Tree's refusals carry. */
enum TreeVeto {
  /** A move under the row itself or under a row below it. */
  cycle,
  /** A create, a move, a restore or a copy that would put a row below maxDepth. */
  too_deep,
  /**
   * A move or a copy to a parent the caller may read and not edit, or a delete
   * or a restore that would take along rows the caller may not edit, which it
   * does not name.
   */
  out_of_reach,
  /** A delete or a copy of more than maxRows rows. */
  too_many,
  /** A create, a move or a restore under a row that is deleted. */
  parent_deleted,
}

interface MoveParams {
  /** The new parent, null for the top. Every move names it. */
  parent: JsonSchema<string, { minLength: 1; maxLength: 256 }> | null;
  /** The row to move before, of the new parent. It needs the config's order. */
  before?: RowId;
  /** The row to move after, of the new parent. It needs the config's order. */
  after?: RowId;
}

interface Moved {
  /** The row's parent, null at the top. */
  parent: string | null;
  /** The row's position under it, with the config's order. */
  position?: string;
}

type NoParams = JsonSchema<{}, { properties: {} }>;

interface TreeRow {
  /** The row's id. */
  id: string;
  /** What the config's label holds, when it holds something. */
  label?: string;
}

interface Ancestors {
  /**
   * The rows above the row, from the top down, those the caller may read.
   * Nothing says that one was left out.
   */
  ancestors: TreeRow[];
}

interface SubtreeParams {
  /** How many levels down to read; every level when absent. */
  depth?: JsonSchema<Integer, { minimum: 1; maximum: 256 }>;
  /** The most rows to answer; 100 when absent. */
  limit?: JsonSchema<Integer, { minimum: 1; maximum: 1000 }>;
  /** The next of the page before, to read on from it. */
  after?: JsonSchema<string, { minLength: 1; maxLength: 300 }>;
}

interface Subtree {
  /** The rows below the row the caller may read, the nearest first. */
  rows: {
    /** The row's id. */
    id: string;
    /** Its parent; absent when the caller may not read that row. */
    parent?: string;
    /** How many levels below the row it is, 1 for a child. */
    depth: Integer;
    /** What the config's label holds, when it holds something. */
    label?: string;
    /**
     * The row's position under its parent, with the config's order; absent
     * for a row that has none. Positions sort as text, by code unit, and a
     * row with none comes after those that have one.
     */
    position?: string;
  }[];
  /** What to give as after for the next page; absent on the last one. */
  next?: string;
}

interface CopyParams {
  /** The copy's parent, null for the top; the row's own when absent. */
  parent?: JsonSchema<string, { minLength: 1; maxLength: 256 }> | null;
  /** The row to put the copy before, of its parent. It needs the config's order. */
  before?: RowId;
  /** The row to put the copy after, of its parent. It needs the config's order. */
  after?: RowId;
  /** Copies the rows below too, those the caller may read. */
  deep?: boolean;
}

interface Copied {
  /** The copy's id. */
  id: string;
  /** How many rows were made, the copy itself among them. */
  copied: Integer;
}

/**
 * A table's rows as a tree, by a to-one relation of the table to itself:
 * pages under pages, folders in folders. No write puts a row under itself or
 * under a row below it, and a live row's parent is live. A delete takes the
 * rows below along, a restore brings back what its delete took, and with
 * trash a deleted row is deleted for good after some days, from the bottom
 * up. moveTo changes a row's parent and its place in one write; ancestors and
 * subtree read the rows above and below; copy makes new rows of a row and of
 * those below it.
 */
@declaresBehavior({ armsDeadlines: true, purges: ["purge"], vetoes: TreeVeto })
export abstract class Tree<C extends TreeConfig> {
  /**
   * On a deleted row, the key of the row whose delete took it along. Absent
   * on a live row and on one deleted by itself.
   */
  deletedWith: string;

  /**
   * Moves the row under another parent, or to the top, and to a place among
   * the rows there. With neither before nor after a row that changes its
   * parent goes to the end, and one that does not stays where it is.
   * @writes
   * @returns The row's parent and position.
   */
  abstract moveTo(params: MoveParams): Moved;

  /**
   * The rows above the row, from the top down: a breadcrumb.
   * @returns The rows the caller may read.
   */
  abstract ancestors(params: NoParams): Ancestors;

  /**
   * The rows below the row, a page at a time.
   * @returns The rows the caller may read, the nearest first.
   */
  abstract subtree(params: SubtreeParams): Subtree;

  /**
   * Makes a new row of the row, and with deep of every row below it the
   * caller may read, through the table's own create. The caller need only
   * read the row, which stays as it is, and write the parent the copy goes
   * under. The key, the audit and audience fields, unique fields and what
   * the behaviors keep are not copied, and the copy's owner is the caller.
   * In a RichText value a link, a mention or a card that named a row of the
   * copied part names its copy, and comment marks are left out.
   * @writes
   * @beside
   * @creates
   * @log false
   * @asks read
   * @returns The copy's id and how many rows were made.
   */
  abstract copy(params: CopyParams): Copied;
}
