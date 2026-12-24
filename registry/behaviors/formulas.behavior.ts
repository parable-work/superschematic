// Formulas' class (D103): the build derives formulas.behavior.json from it
// (make behaviors), which the behaviors' core reads.
import { Generic } from "superscalar";
import { computed, declaresBehavior, volatile, type Hears, type Integer, type JsonSchema } from "@superschematic/db";

/** A string that is not empty. */
type Named = JsonSchema<string, { minLength: 1 }>;

/** The name an input is read by that is no field: no path. */
type InputName = JsonSchema<string, { pattern: "^[A-Za-z_][A-Za-z0-9_]{0,63}$" }>;

/**
 * What an instance of a set holds, by own field or by a field of the
 * instance a to-one relation of it reaches (product.category): the value the
 * field equals, or the tests of the field, every one of which it passes. A
 * date is tested against the text of a date and a date-time against that of
 * a date-time with its zone, by the day and by the instant.
 */
type SetCondition = JsonSchema<Record<string, string | number | boolean | JsonSchema<{
  /** The field has a value equal to this one; numbers compare by value. */
  eq?: string | number | boolean;
  /** The field has no value equal to this one: a field with no value passes. */
  ne?: string | number | boolean;
  /** The field has a value after this one: numbers by value, strings by code point. */
  gt?: string | number;
  /** The field has a value equal to this one or after it. */
  gte?: string | number;
  /** The field has a value before this one: numbers by value, strings by code point. */
  lt?: string | number;
  /** The field has a value equal to this one or before it. */
  lte?: string | number;
  /** The field has a value equal to one of these; an empty list filters nothing. */
  in?: JsonSchema<(string | number | boolean)[], { maxItems: 64 }>;
  /** The field has no value (true), or has one (false). */
  isNull?: boolean;
}, { minProperties: 1 }>>, { minProperties: 1; maxProperties: 8 }>;

interface FormulasConfig {
  /** The formula fields, by own top-level field. */
  fields: JsonSchema<Record<JsonSchema<string, { minLength: 1; maxLength: 64 }>, {
    /**
     * What the function reads, never the field itself: own top-level
     * fields, other formula fields among them; a field of a row a path of
     * to-one relations reaches (customer.tier); a set of the config, by
     * its name; and a field of a lookup's instance or of the row before, by
     * the name the config gives it (price.unit, previous.balance).
     */
    from: JsonSchema<Named[], { minItems: 1; maxItems: 16; uniqueItems: true }>;
    /**
     * The name of the function that computes the value, which the host maps
     * to code and the core only compares. A field names a function or gives
     * its source, never both.
     */
    function?: JsonSchema<string, { minLength: 1; maxLength: 200 }>;
    /**
     * The function itself: one JavaScript or TypeScript function of an
     * object of its inputs, which a host with an evaluator runs and the
     * core only compares. An edit of it makes every row's value stale.
     */
    source?: JsonSchema<string, { minLength: 1; maxLength: 8192 }>;
    /**
     * A text the author moves when a named function's body changes, so that
     * every row's value is stale again.
     */
    revision?: JsonSchema<string, { minLength: 1; maxLength: 64 }>;
    /**
     * Whether a caller may write the field over its function. The write
     * then holds until recompute: the field is not stale and no settle
     * writes it, and what reads it reads the value written.
     */
    overridable?: boolean;
  }>, { minProperties: 1; maxProperties: 64 }>;
  /**
   * The sets a formula reads, by name: the instances of another schema
   * that point at the instance through a to-one relation, folded to one
   * number or handed as the fields named of each.
   */
  sets?: JsonSchema<Record<InputName, Hears<{
    /** The schema whose instances point at this type's. */
    schema: JsonSchema<string, { pattern: "^[A-Za-z][A-Za-z0-9_-]{0,127}$" }>;
    /** That schema's to-one relation to this type, by its name. */
    link: Named;
    /**
     * What an instance holds to be in the set; every instance that points
     * here when absent.
     */
    where?: SetCondition;
    /**
     * Conditions of which an instance meets one to be in the set, beside
     * its where when it has one: each as where is.
     */
    or?: JsonSchema<SetCondition[], { minItems: 1; maxItems: 8 }>;
    /**
     * What the set is folded to: how many instances it has, or the sum, the
     * least or the greatest of field over those that hold a number. A set
     * gives a fold or fields, never both.
     */
    fold?: "count" | "sum" | "min" | "max";
    /** For sum, min and max, the numeric field of the set's instances. */
    field?: Named;
    /**
     * For a set with no fold, the own fields of each instance the function
     * is handed, as a list of objects in key order.
     */
    fields?: JsonSchema<Named[], { minItems: 1; maxItems: 16; uniqueItems: true }>;
  }>>, { maxProperties: 16 }>;
  /**
   * The lookups a formula reads, by name: the one instance of another schema
   * whose unique key holds what fields of this instance hold.
   */
  lookups?: JsonSchema<Record<InputName, {
    /** The schema the instance is of. */
    schema: JsonSchema<string, { pattern: "^[A-Za-z][A-Za-z0-9_-]{0,127}$" }>;
    /**
     * The fields of one unique key of that schema, each with the own field
     * that holds its value; a formula field holds none.
     */
    key: JsonSchema<Record<string, Named>, { minProperties: 1; maxProperties: 8 }>;
  }>, { maxProperties: 16 }>;
  /**
   * The rows before this one a formula reads, by name: each the own field
   * that carries Ordered, in whose order and group the row before is.
   */
  before?: JsonSchema<Record<InputName, Named>, { maxProperties: 4 }>;
  /** The permission a caller needs to read what is pending and to settle. */
  permission: Named;
}

/** One stale formula field of a row. */
interface PendingItem {
  field: string;
  /** The function's name, for a field that names one. */
  function?: string;
  /** The function's source, for a field that gives it. */
  source?: string;
  revision?: string;
  /**
   * The inputs that hold a value, by the name from gives each: a field's
   * name, a path, a set's name, a field of a lookup or of the row before. An input named in awaits holds the value it
   * had before; the caller replaces it with the one it computes.
   */
  inputs: object;
  /**
   * The formula fields among its inputs that are stale too, and listed
   * before it, and those of the row before that are not settled there yet,
   * which no value of this row gives: the field is settled once they are.
   */
  awaits: string[];
  /**
   * The inputs that give it no value: the formula fields whose function
   * failed, on this row or the row before, and the sets with more instances
   * than a formula reads.
   */
  failed: string[];
  /** The field's JSON Schema: what the value must be. */
  output: JsonSchema<unknown, { type: ["object", "boolean"] }>;
}

interface PendingParams {}

interface PendingResult {
  /** The hash of what the row's formulas read, which a settle presents. */
  basis: string;
  /** The stale fields, each after the fields it reads. */
  items: PendingItem[];
}

interface SettleParams {
  /** The basis pending or staleFormulas gave. */
  basis: Named;
  /** The values computed, by formula field. */
  values?: JsonSchema<Record<string, unknown>, { maxProperties: 64 }>;
  /** The fields whose function failed, by formula field. */
  errors?: JsonSchema<Record<string, {
    /** What kind of failure it is, in the host's words. */
    class?: JsonSchema<string, { maxLength: 64 }>;
    message: JsonSchema<string, { minLength: 1; maxLength: 2000 }>;
  }>, { maxProperties: 64 }>;
}

interface SettleResult {
  /** The fields that took a value, in dependency order. */
  settled: string[];
  /** The fields settled with an error, in dependency order. */
  failed: string[];
  skipped: {
    field: string;
    /**
     * fresh: nothing to settle. awaits: a field it reads is still stale.
     * overridden: a caller wrote the field, which holds until recompute.
     */
    reason: string;
    /** For awaits, the fields it waits for. */
    awaits?: string[];
  }[];
  /** The fields still stale after it. */
  stale: string[];
}

interface RecomputeParams {
  /** The overridden fields to give back; every one when absent. */
  fields?: JsonSchema<Named[], { minItems: 1; maxItems: 64; uniqueItems: true }>;
}

interface RecomputeResult {
  /** The fields given back to their functions, in dependency order. */
  recomputed: string[];
}

interface StaleFormulasParams {
  /** At most this many rows, 50 when absent. */
  limit?: JsonSchema<Integer, { minimum: 1; maximum: 100 }>;
  /** The next of the previous page. */
  cursor?: string;
  /**
   * Reads every row and not only those flagged stale: after a function or a
   * revision changed, or the behavior joined a table that has rows.
   */
  all?: boolean;
}

interface StaleFormulasResult {
  items: {
    id: string;
    basis: string;
    items: PendingItem[];
  }[];
  /** The cursor of the next page; null on the last. */
  next: string | null;
}

/** The codes Formulas' refusals carry. */
enum FormulasVeto {
  /** settle with a basis the row's inputs or the config no longer give. */
  moved,
}

/**
 * Own fields a function computes from other own fields of the row, formula
 * fields among them, from fields of the rows its to-one relations reach, of
 * a row a lookup finds by a unique key and of the row before it in an
 * Ordered field's order, and from sets of the rows that point at it. The core runs no function: it hashes each field's
 * function name or source, revision, output and inputs, holds the field stale while
 * that hash differs from the one it was settled under, and takes the values
 * a host computed through settle. A field that reads another formula field
 * awaits it, the fields are kept in dependency order, and a cycle refuses the
 * config. A value is written with the operation's update(), so the type's
 * validation and every guard judge it; a caller's write of a formula field,
 * and another behavior's, is refused, unless the field is overridable: the
 * write then holds, recorded with who wrote it and when, until recompute
 * gives the field back to its function. A function that fails settles its
 * field with no value and an error, and so does every field that reads it.
 */
@declaresBehavior({ vetoes: FormulasVeto })
export abstract class Formulas<C extends FormulasConfig> {
  /**
   * What each formula field was last settled under, by field: { hash, at },
   * error: { class?, message, input? } when its function failed, and of, the
   * hash of the formula, when a formula reads the field on the row before. A
   * field a caller wrote over its function holds { overridden: { by, at } }
   * instead.
   */
  settled: Generic.JSON;
  /**
   * The formula fields whose inputs, function or revision moved since they
   * were settled, and the ones that read such a field, in dependency order.
   */
  @volatile stale: unknown;
  /** The error of each formula field whose function failed, by field. */
  @computed errors: unknown;
  /**
   * Who wrote each formula field that holds a caller's value and not its
   * function's, and when, by field: { by, at }.
   */
  @computed overridden: unknown;
  /** Whether any formula field is stale. staleFormulas reads it by index. */
  hasStale: boolean;
  /** Whether any formula field holds an error. */
  hasError: boolean;

  /**
   * Lists the row's stale formula fields, each after the fields it reads,
   * with its function, its inputs and the field's JSON Schema as output, and
   * the basis to present. Needs the config's permission.
   * @checks permission
   */
  abstract pending(params: PendingParams): PendingResult;

  /**
   * Settles what a host computed from pending: a value or an error by field,
   * with the basis it read. The fields are taken in dependency order: each
   * value is written, then every field that reads it is judged again, so one
   * whose input settled to the value it held is not stale. A field that reads
   * a failed field fails with it. A value the field's type refuses settles as
   * an error. A field that still awaits another is skipped. A basis that
   * moved refuses the call. Needs the config's permission.
   * @writes
   * @checks permission
   */
  abstract settle(params: SettleParams): SettleResult;

  /**
   * Gives overridden fields back to their functions: each is stale again,
   * and holds the value written until a settle computes it anew. A field
   * that is not overridden is left as it is.
   * @writes
   */
  abstract recompute(params: RecomputeParams): RecomputeResult;

  /**
   * Lists the rows that hold a stale formula field that can be settled, in
   * key order, each as pending answers it: a row that only waits for the row
   * before is not listed. A write of a row a path reaches flags no row, so
   * with a path in the config it reads every row. Needs the config's
   * permission.
   * @scope schema
   * @checks permission
   */
  abstract staleFormulas(params: StaleFormulasParams): StaleFormulasResult;
}
