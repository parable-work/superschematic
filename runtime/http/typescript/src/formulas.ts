/*
What a host that settles a Formulas field's source reads of this package
(#1314). A generated TypeScript server makes the evaluator
(@superschematic/formulas) and opens its repositories with it
(OrmOptions.formulas), which settle a row's sources in the write's
transaction. The evaluator reads a TypeScript source with
stripTypeScriptTypes, which takes the types out and checks none. An
implementation that sweeps the rows a changed source left stale (the
Formulas use's staleFormulas) computes each row's items with
computeFormulas and settles them, as the repositories do.

It imports nothing of node: and nothing of the evaluator's package: the
evaluator is an interface here (FormulaRunner).
*/
export { stripTypeScriptTypes } from './vfs/ts-compiler.js';
export { computeFormulas, pendingFormulas } from './rules-formulas.js';
export type { ComputedFormulas, FormulaRunner, PendingFormula } from './rules-formulas.js';
