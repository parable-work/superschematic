// Generated from runtime/http/typescript/src/formula-evaluation.ts. DO NOT EDIT.
// Shared by the HTTP and development hosts. The Rust contract test copies
// this module into the handler so both packages compile independently.

/**
 * Runs a formula's source. @superschematic/formulas' FormulaEvaluator is
 * one. The call answers at once, so a host runs it inside the transaction
 * of the write that made a row stale.
 */
export interface FormulaRunner {
  /** The value the source's function gives for an object of its inputs, null when it gives none, or why it gave nothing. Never throws for what the source does. */
  // The inputs are JSON. They are typed loosely so that an evaluator that
  // names its own JSON type is assignable.
  evaluate(source: string, inputs: Readonly<Record<string, any>>): { readonly ok: true; readonly value: unknown } | { readonly ok: false; readonly error: { readonly class?: string; readonly message: string } };
}

export interface FormulaContext<Caller, Runner extends FormulaRunner = FormulaRunner> {
  readonly evaluator: Runner;
  readonly caller: Caller;
}

export const FORMULAS_BEHAVIOR = 'Formulas';

/** One stale formula field of a row, as pending and staleFormulas list it. */
export interface PendingFormula {
  readonly field: string;
  /** The function's name, for a field that names one: the host's own code computes it, not the evaluator. */
  readonly function?: string;
  /** The function's source, for a field that gives it. */
  readonly source?: string;
  /** The inputs that hold a value, by the name the field's from gives them: an own field, a path to a field of a linked row ("customer.tier"), or a set, a number when it is folded and a list of rows otherwise (#1315). An input named in awaits holds the value it had before. */
  readonly inputs: Readonly<Record<string, unknown>>;
  /** The formula fields among its inputs that are stale too, and listed before it. */
  readonly awaits: readonly string[];
  /** The inputs that gave no value to compute with: the formula fields among them whose function failed, and the sets with more rows than a formula reads. */
  readonly failed: readonly string[];
}

/** What settle takes of a row: the values computed and the fields whose function failed. */
export interface ComputedFormulas {
  readonly values: Record<string, unknown>;
  readonly errors: Record<string, { class?: string; message: string }>;
}

/**
 * Computes a row's pending items, in the order pending lists them, which
 * is dependency order: each source is called with its inputs, and a value
 * computed here is what a later field that awaits it reads. A field whose
 * function is named and not given is left to the host's own code, and so
 * is every field that awaits it. A field with an input that gave no value
 * (a failed field, a set past its bound) is left to settle, which fails it
 * with the input it read: the row is settled for it alone, with no value
 * and no error given. Undefined when there is nothing to settle.
 */
export function computeFormulas(evaluator: FormulaRunner, items: readonly PendingFormula[]): ComputedFormulas | undefined {
  const values: Record<string, unknown> = {};
  const errors: Record<string, { class?: string; message: string }> = {};
  // Whether a settle is owed for a field the core fails itself.
  let owed = false;
  for (const item of items) {
    if (item.failed.length > 0) {
      owed ||= item.awaits.length === 0;
      continue;
    }
    if (item.source === undefined) continue;
    if (item.awaits.some(awaited => !(awaited in values))) continue;
    const inputs: Record<string, unknown> = { ...item.inputs };
    for (const awaited of item.awaits) {
      // A field that holds no value is no member of the inputs.
      if (values[awaited] === null) delete inputs[awaited];
      else inputs[awaited] = values[awaited];
    }
    const result = evaluator.evaluate(item.source, inputs);
    if (result.ok) {
      values[item.field] = result.value ?? null;
    } else {
      errors[item.field] = { ...(result.error.class === undefined ? {} : { class: result.error.class }), message: result.error.message };
    }
  }
  return !owed && Object.keys(values).length === 0 && Object.keys(errors).length === 0 ? undefined : { values, errors };
}

/** The pending items of an answer of pending, or of one row of staleFormulas; none when it is no such answer. */
export function pendingFormulas(answer: unknown): { basis: string; items: PendingFormula[] } | undefined {
  if (!isObject(answer) || typeof answer['basis'] !== 'string' || !Array.isArray(answer['items'])) return undefined;
  return { basis: answer['basis'], items: answer['items'] as PendingFormula[] };
}

export function isObject(value: unknown): value is Record<string, unknown> {
  return typeof value === 'object' && value !== null && !Array.isArray(value);
}
