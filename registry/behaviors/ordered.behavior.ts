// Ordered's class (D103, #1316): the build derives ordered.behavior.json
// from it (make behaviors), which the behaviors' core reads.
import { Generic } from "superscalar";
import { declaresBehavior, subTable, valueField, type JsonSchema } from "@superschematic/db";

interface OrderedConfig {
  /**
   * What the rows are ordered within: an own field or a to-one relation of
   * the table, a sheet's rows among themselves. One order for the whole table
   * when absent. It stays while the table has rows.
   */
  within?: JsonSchema<string, { pattern: "^[A-Za-z][A-Za-z0-9_]{0,63}$" }>;
}

type RowId = JsonSchema<string, { minLength: 1; maxLength: 256 }>;

interface BesideParams {
  /** The row to move beside, of the same group. */
  id: RowId;
}

type EndParams = JsonSchema<{}, { properties: {} }>;

interface PlaceParams {
  /** The position: an order key. */
  position: JsonSchema<string, { pattern: "^[0-9A-Za-z]+$" }>;
}

interface Placed {
  /** The row's position. */
  position: string;
}

interface ArrangeParams {
  /** Every row of the group, in the order wanted. */
  ids: JsonSchema<RowId[], { maxItems: 10000 }>;
  /**
   * The group to arrange, as the config's within holds it: required when the
   * config names one, null for the rows that hold none.
   */
  within?: unknown;
}

interface ArrangeResult {
  /** The rows given a new position, in the order wanted. */
  moved: { id: string; position: string }[];
}

/**
 * A table's rows in an order a person sets. Each row holds a position, an
 * order key with a key between any two, so a move writes one row and no row
 * after it. A create goes to the end of its group. With within, the rows are
 * ordered within each value of a field or a to-one relation, and a row whose
 * within moves goes to the end of the group it joins. A list with no sort
 * reads the rows in order. Nothing else writes a position.
 */
@declaresBehavior()
export abstract class Ordered<C extends OrderedConfig> {
  /**
   * The row's position in its group: an order key of 0-9A-Za-z that sorts by
   * its bytes. Absent on a row made before its table composed Ordered, until
   * a move or arrange gives it one.
   */
  @valueField position?: string;

  /**
   * Moves the row before another of its group. Writes nothing when it is
   * there already.
   * @writes
   * @returns The row's position.
   */
  abstract moveBefore(params: BesideParams): Placed;

  /**
   * Moves the row after another of its group. Writes nothing when it is
   * there already.
   * @writes
   * @returns The row's position.
   */
  abstract moveAfter(params: BesideParams): Placed;

  /**
   * Moves the row to the start of its group.
   * @writes
   * @returns The row's position.
   */
  abstract moveToStart(params: EndParams): Placed;

  /**
   * Moves the row to the end of its group.
   * @writes
   * @returns The row's position.
   */
  abstract moveToEnd(params: EndParams): Placed;

  /**
   * Gives the row a position. It is arrange's own: any other caller is
   * refused.
   * @writes
   * @returns The row's position.
   */
  abstract place(params: PlaceParams): Placed;

  /**
   * Puts every row of one group in the order given, with new positions for
   * the fewest: the longest run already in order keeps its own. It also
   * shortens positions that many moves at one place made long.
   * @scope schema
   * @writes
   * @returns The rows it moved.
   */
  abstract arrange(params: ArrangeParams): ArrangeResult;

  /**
   * On a table, one row per group, kept for the table as a whole: the lowest
   * and the highest position the group has given, which a delete leaves where
   * they were, and how many placements it has made. Every placement writes it
   * held to the version it read, so two at once never take one position.
   */
  @subTable({ key: "scope", shared: true })
  static ends = class {
    /**
     * The group: * for the whole table, - for the rows whose within holds
     * none, else = and the value.
     */
    scope: string;
    /** The lowest position the group has given. */
    first?: string;
    /** The highest position the group has given. */
    last?: string;
    /** How many placements the group has made. */
    moves: Generic.Int64;
  };
}
