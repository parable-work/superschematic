// What a host with a formula evaluator does for Formulas (#1314), for the
// behaviors' adapter (./rules) and the generated repositories over it. The
// behaviors' core runs no function: a row's pending lists its stale formula
// fields with their inputs, and settle takes the values back. A field that
// gives its source, one JavaScript or TypeScript function of an object of
// its inputs, is computed by the host's evaluator (@superschematic/formulas
// makes one), which this module drives: the rows a command's change set
// left with a stale formula, the values and errors of a row's pending
// items, and the settle of them, in the transaction of the write that left
// the row stale.
//
// Contract generation copies formula-evaluation.ts to the development
// host. Each adapter handles its own transactions and takes an evaluator
// through an interface.

import type { CoreAnswered, CoreCaller, CoreChangeSet, CoreCommand, CoreRow, ExecuteOptions, RulesLayout, RulesResult, RulesTable } from './rules.js';

import { FORMULAS_BEHAVIOR, computeFormulas, isObject, pendingFormulas, type FormulaContext } from './formula-evaluation.js';
export { FORMULAS_BEHAVIOR, computeFormulas, pendingFormulas, type FormulaRunner, type PendingFormula, type ComputedFormulas } from './formula-evaluation.js';

/** The host's evaluator and the caller it uses to settle formulas. */
export type FormulaSettling = FormulaContext<CoreCaller>;

/** The caller a host settles as when it names none. */
export const FORMULAS_CALLER: CoreCaller = { subject: 'formulas' };

/**
 * Whether a type's Formulas config gives any field its source. A type
 * whose formulas all name their functions is its implementation's to
 * settle, and a host reads nothing of it.
 */
export function hasFormulaSources(table: RulesTable): boolean {
  return formulasConfig(table)?.sources === true;
}

/**
 * The rows a command's change set wrote that hold a stale formula field,
 * each once: a create, an update or a restore whose row's Formulas use holds
 * hasStale true once it is applied, of a type one of whose formulas gives
 * its source. An update's change set, and a restore's, name the owned
 * fields they set alone, so a row that was stale before and is stale still is known by
 * the read the core made of it (reads).
 */
export function staleFormulaRows(layout: RulesLayout, command: { readonly type: string; readonly key: string | null }, changes: CoreChangeSet, reads: readonly CoreAnswered[]): { type: string; key: string }[] {
  const rows = new Map<string, { type: string; key: string }>();
  for (const write of changes.rows ?? []) {
    if (write.kind !== 'create' && write.kind !== 'update' && write.kind !== 'restore') continue;
    const table = layout.types[write.type];
    const use = table === undefined ? undefined : formulasConfig(table);
    if (use === undefined || !use.sources) continue;
    const key = write.key ?? (write.type === command.type ? command.key : null);
    if (key === null) continue;
    const id = JSON.stringify([write.type, key]);
    const set = write.owned?.[use.id]?.['hasStale'];
    const stale = set !== undefined ? set === true : write.kind !== 'create' && rowRead(reads, write.type, key)?.owned?.[use.id]?.['hasStale'] === true;
    if (stale) rows.set(id, { type: write.type, key });
    else rows.delete(id);
  }
  return [...rows.values()];
}

/**
 * The caller that settles a type's formulas: the host's, holding the
 * permission the type's Formulas config names, which pending and settle
 * ask for. Undefined for a type that composes no Formulas.
 */
export function settlingCaller(caller: CoreCaller, table: RulesTable): CoreCaller | undefined {
  const permission = formulasConfig(table)?.permission;
  if (permission === undefined) return undefined;
  return { ...caller, permissions: [...new Set([...(caller.permissions ?? []), permission])] };
}

/** How settleFormulas runs a command of the core: the adapter's execute over the store of the write, with no settling of its own. */
export type RunFormulaCommand = (type: string, command: CoreCommand, options: ExecuteOptions) => Promise<RulesResult>;

/** Whether an error is the core's refusal of a command, as the adapter throws it (its RulesRefusal). */
export type IsRefusal = (error: unknown) => boolean;

/**
 * Settles, through run, the sources of each row a command's change set
 * left with a stale formula (#1314): the row's pending, read as the
 * settling caller, its sources computed by the evaluator, and the settle
 * of them, each at the time of the command that left the row stale. The
 * settle's write of the row stamps the table's updatedAt, as any write of
 * it does, and leaves who updated it as the command wrote it. A pending or
 * a settle the core refuses leaves the row stale, as a host with no
 * evaluator would: the write stands, and a later write of the row settles
 * it. Any other failure is thrown. Resolves to the rows it settled.
 */
export async function settleFormulas(
  settling: FormulaSettling,
  layout: RulesLayout,
  rows: readonly { readonly type: string; readonly key: string }[],
  now: number,
  run: RunFormulaCommand,
  isRefusal: IsRefusal
): Promise<{ type: string; key: string }[]> {
  const settled: { type: string; key: string }[] = [];
  for (const row of rows) {
    const table = layout.types[row.type];
    const use = table === undefined ? undefined : formulasConfig(table);
    const caller = table === undefined ? undefined : settlingCaller(settling.caller, table);
    if (table === undefined || use === undefined || caller === undefined) continue;
    const operation = (name: string, params: unknown): CoreCommand => ({ caller, now, action: { kind: 'operation', key: row.key, useId: use.id, operation: name, params } });
    try {
      const listed = pendingFormulas((await run(row.type, operation('pending', {}), {})).result);
      const computed = listed === undefined ? undefined : computeFormulas(settling.evaluator, listed.items);
      if (listed === undefined || computed === undefined) continue;
      await run(row.type, operation('settle', { basis: listed.basis, values: computed.values, errors: computed.errors }), table.updatedAt === undefined ? {} : { nowColumns: [table.updatedAt] });
      settled.push({ type: row.type, key: row.key });
    } catch (error) {
      if (!isRefusal(error)) throw error;
    }
  }
  return settled;
}

// What the adapter reads of a type's Formulas use: its id, the permission
// its config names, and whether any field gives its source.
function formulasConfig(table: RulesTable): { readonly id: string; readonly permission: string | undefined; readonly sources: boolean } | undefined {
  const used = table.uses.find(use => use.behavior === FORMULAS_BEHAVIOR);
  if (used === undefined) return undefined;
  const config = (table.spec.uses ?? []).find(use => use.behavior === FORMULAS_BEHAVIOR)?.config;
  const fields = isObject(config) && isObject(config['fields']) ? Object.values(config['fields']) : [];
  const permission = isObject(config) && typeof config['permission'] === 'string' ? config['permission'] : undefined;
  return { id: used.id, permission, sources: fields.some(field => isObject(field) && typeof field['source'] === 'string') };
}

// The row the core read of a type's key, as the adapter answered it.
function rowRead(reads: readonly CoreAnswered[], type: string, key: string): CoreRow | undefined {
  for (const { request, answer } of reads) {
    if (request.kind === 'row' && request.type === type && request.key === key && 'row' in answer && answer.row !== null) return answer.row;
    // A row a restore brings back beside the command's own was read by a walk (#1360).
    if (request.kind === 'below' && request.type === type && 'linked' in answer) {
      const found = answer.linked.rows.find(row => row.key === key);
      if (found !== undefined) return found.row;
    }
  }
  return undefined;
}
