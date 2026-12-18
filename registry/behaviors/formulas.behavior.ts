// Formulas' class (D103): the build derives formulas.behavior.json from it
// (make behaviors), which the behaviors' core reads.
import { Generic } from "superscalar";
import { computed, declaresBehavior, volatile, type Integer, type JsonSchema } from "@superschematic/db";

/** A string that is not empty. */
type Named = JsonSchema<string, { minLength: 1 }>;

interface FormulasConfig {
  /** The formula fields, by own top-level field. */
  fields: JsonSchema<Record<JsonSchema<string, { minLength: 1; maxLength: 64 }>, {
    /**
     * The own top-level fields the function reads, other formula fields
     * among them, never the field itself.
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
  }>, { minProperties: 1; maxProperties: 64 }>;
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
   * The inputs that hold a value, by field name. An input named in awaits
   * holds the value it had before; the caller replaces it with the one it
   * computes.
   */
  inputs: object;
  /** The formula fields among its inputs that are stale too, and listed before it. */
  awaits: string[];
  /** The formula fields among its inputs whose function failed. */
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
    /** fresh: nothing to settle. awaits: a field it reads is still stale. */
    reason: string;
    /** For awaits, the fields it waits for. */
    awaits?: string[];
  }[];
  /** The fields still stale after it. */
  stale: string[];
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
 * fields among them. The core runs no function: it hashes each field's
 * function name or source, revision, output and inputs, holds the field stale while
 * that hash differs from the one it was settled under, and takes the values
 * a host computed through settle. A field that reads another formula field
 * awaits it, the fields are kept in dependency order, and a cycle refuses the
 * config. A value is written with the operation's update(), so the type's
 * validation and every guard judge it; a caller's write of a formula field,
 * and another behavior's, is refused. A function that fails settles its field
 * with no value and an error, and so does every field that reads it.
 */
@declaresBehavior({ vetoes: FormulasVeto })
export abstract class Formulas<C extends FormulasConfig> {
  /**
   * What each formula field was last settled under, by field: { hash, at },
   * and error: { class?, message, input? } when its function failed.
   */
  settled: Generic.JSON;
  /**
   * The formula fields whose inputs, function or revision moved since they
   * were settled, and the ones that read such a field, in dependency order.
   */
  @volatile stale: unknown;
  /** The error of each formula field whose function failed, by field. */
  @computed errors: unknown;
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
   * Lists the rows that hold a stale formula field, in key order, each as
   * pending answers it. Needs the config's permission.
   * @scope schema
   * @checks permission
   */
  abstract staleFormulas(params: StaleFormulasParams): StaleFormulasResult;
}
