// What a host with a formula evaluator does for Formulas (#1314, #1315). The
// behaviors' core runs no function: a row's pending lists its stale formula
// fields with their inputs, and settle takes the values back. A field that
// gives its source, one JavaScript or TypeScript function of an object of
// its inputs, is computed by the host's evaluator
// (@superschematic/formulas makes one), which this module drives: the
// sources of a define's document it refuses, the rows of a unit that hold
// a stale formula, and the values and errors of a row's pending items.
//
// The HTTP adapter shares formula-evaluation.ts through contract generation.
// Both hosts take an evaluator through an interface.

import type { Caller, Document, Unit } from './contract.js';

import { FORMULAS_BEHAVIOR as FORMULAS_USE, isObject, type FormulaRunner as Evaluator, type FormulaContext } from './formula-evaluation.js';
export { FORMULAS_BEHAVIOR as FORMULAS_USE, computeFormulas as compute, pendingFormulas as pendingOf, type PendingFormula, type ComputedFormulas as Computed } from './formula-evaluation.js';

/** A development host also checks each formula source when defining a schema. */
export interface FormulaRunner extends Evaluator {
  check(source: string): { readonly message: string } | undefined;
}

export interface FormulaSettling extends FormulaContext<Caller, FormulaRunner> {
  readonly fresh: () => { request: string; id: string };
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
