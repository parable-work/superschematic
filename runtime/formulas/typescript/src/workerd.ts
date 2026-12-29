// The Workers entry of @superschematic/formulas (#1314): an evaluator over
// the package's own engine, as a module of the Worker's. A Worker has no
// disk and workerd compiles no WebAssembly from bytes, so this entry imports
// the engine under a name of its own, which the build copies beside it: a
// Worker's bundle keeps the import external and carries the file beside
// main.js, as it does the behaviors' core's module.

import engine from './superschematic_formulas_quickjs.wasm';
import { createFormulaEvaluator, type EvaluatorOptions, type FormulaEvaluator } from './index.js';

export * from './index.js';

/** The engine's module, which workerd compiled. */
export function quickjsWasm(): WebAssembly.Module {
  if (!(engine instanceof WebAssembly.Module)) {
    throw new TypeError(
      'formulas: ./superschematic_formulas_quickjs.wasm did not resolve to a compiled WebAssembly.Module; bundle with *.wasm external and carry superschematic_formulas_quickjs.wasm beside main.js',
    );
  }
  return engine;
}

/**
 * An evaluator over the package's engine, or the one given. Each holds an
 * engine and its memory, so a Worker makes one for its isolate and keeps it.
 */
export async function openFormulaEvaluator(options: Omit<EvaluatorOptions, 'wasm'> & Partial<Pick<EvaluatorOptions, 'wasm'>> = {}): Promise<FormulaEvaluator> {
  return createFormulaEvaluator({ ...options, wasm: options.wasm ?? quickjsWasm() });
}
