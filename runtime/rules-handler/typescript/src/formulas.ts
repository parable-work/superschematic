// What a host with a formula evaluator does for Formulas (#1314, #1315). The
// behaviors' core runs no function: a row's pending lists its stale formula
// fields with their inputs, and settle takes the values back. A field that
// gives its source, one JavaScript or TypeScript function of an object of
// its inputs, is computed by the host's evaluator
// (@superschematic/formulas makes one), which this module drives: the
// sources of a define's document it refuses, the rows of a unit that hold
// a stale formula, and the values and errors of a row's pending items.
//
// The module imports nothing but the contract, and the evaluator is an
// interface here, so the package takes no dependency on the one that
// implements it.

import type { Caller, Document, Unit } from './contract.js';

/**
 * Runs a formula's source. @superschematic/formulas' FormulaEvaluator is
 * one. Both calls answer at once, so a host runs them inside the
 * transaction of the write that made a row stale.
 */
export interface FormulaRunner {
  /** Undefined for a source a row can be computed with; why not otherwise. A define refuses a schema with a source it refuses. */
  check(source: string): { readonly message: string } | undefined;
  /** The value the source's function gives for an object of its inputs, null when it gives none, or why it gave nothing. Never throws for what the source does. */
  // The inputs are JSON. They are typed loosely so that an evaluator that
  // names its own JSON type is assignable.
  evaluate(source: string, inputs: Readonly<Record<string, any>>): { readonly ok: true; readonly value: unknown } | { readonly ok: false; readonly error: { readonly class?: string; readonly message: string } };
}

/** What a run settles formulas with: the evaluator, the caller the settle runs as, and a request's id and UUID for each request it makes. */
export interface FormulaSettling {
  readonly evaluator: FormulaRunner;
  /** Who reads what is pending and settles: the host's runner, which a settle gives the permission the type's config names. */
  readonly caller: Caller;
  readonly fresh: () => { request: string; id: string };
}

/** The id of a Formulas use: the behavior's name, since a type composes it once and on no field. */
export const FORMULAS_USE = 'Formulas';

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
export interface Computed {
  readonly values: Record<string, unknown>;
  readonly errors: Record<string, { class?: string; message: string }>;
}

/**
 * The Formulas sources of a define's document that the evaluator refuses,
 * each with why: what the handler's run takes as "sources", and refuses
 * the define with. A document names a type's behaviors at its top or, when
 * it wraps its types, under types.
 */
export function refusedSources(evaluator: FormulaRunner, document: Document): Record<string, string> {
  const refused: Record<string, string> = {};
  const types = isObject(document['types']) ? Object.values(document['types']) : [];
  for (const type of [document, ...types]) {
    if (!isObject(type) || !Array.isArray(type['behaviors'])) continue;
    for (const used of type['behaviors']) {
      if (!isObject(used) || used['name'] !== FORMULAS_USE || !isObject(used['config']) || !isObject(used['config']['fields'])) continue;
      for (const field of Object.values(used['config']['fields'])) {
        const source = isObject(field) ? field['source'] : undefined;
        if (typeof source !== 'string' || source in refused) continue;
        const why = evaluator.check(source);
        if (why !== undefined) refused[source] = why.message;
      }
    }
  }
  return refused;
}

/**
 * The rows a unit wrote that hold a stale formula field, each once: an
 * insert or an update whose Formulas use owns hasStale true.
 */
export function staleRows(unit: Unit): { type: string; id: string }[] {
  const rows = new Map<string, { type: string; id: string }>();
  for (const write of unit.writes) {
    if (write.write !== 'insert' && write.write !== 'update' && write.write !== 'rewrite') continue;
    const owned = isObject(write.owned) ? write.owned[FORMULAS_USE] : undefined;
    const key = JSON.stringify([write.type, write.id]);
    if (isObject(owned) && owned['hasStale'] === true) {
      rows.set(key, { type: write.type, id: write.id });
    } else {
      rows.delete(key);
    }
  }
  return [...rows.values()];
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
export function compute(evaluator: FormulaRunner, items: readonly PendingFormula[]): Computed | undefined {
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

/**
 * The caller that settles a type's formulas: the host's, holding the
 * permission the type's Formulas config names, which pending and settle
 * ask for. It reads the answer of a describe of the type; undefined when
 * that names no Formulas use.
 */
export function settlingCaller(caller: Caller, described: unknown): Caller | undefined {
  const uses = isObject(described) && Array.isArray(described['uses']) ? described['uses'] : [];
  const used = uses.find(one => isObject(one) && one['id'] === FORMULAS_USE);
  const permission = isObject(used) && isObject(used['config']) ? used['config']['permission'] : undefined;
  if (typeof permission !== 'string') return undefined;
  return { ...caller, permissions: [...new Set([...(caller.permissions ?? []), permission])] };
}

/** The pending items of an answer of pending, or of one row of staleFormulas; none when it is no such answer. */
export function pendingOf(answer: unknown): { basis: string; items: PendingFormula[] } | undefined {
  if (!isObject(answer) || typeof answer['basis'] !== 'string' || !Array.isArray(answer['items'])) return undefined;
  return { basis: answer['basis'], items: answer['items'] as PendingFormula[] };
}

function isObject(value: unknown): value is Record<string, unknown> {
  return typeof value === 'object' && value !== null && !Array.isArray(value);
}
