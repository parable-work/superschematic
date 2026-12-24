// The Node and Bun entry of @superschematic/formulas: an evaluator over the
// package's own engine, read from disk. A Worker has no disk: it imports
// @superschematic/formulas/engine.wasm itself and gives it to
// createFormulaEvaluator.

import { readFile } from 'node:fs/promises';
import { fileURLToPath } from 'node:url';
import { createFormulaEvaluator, type EvaluatorOptions, type FormulaEvaluator } from './index.js';

export * from './index.js';

let engine: Promise<WebAssembly.Module> | undefined;

/** The engine's module, compiled once a process. */
export function quickjsWasm(): Promise<WebAssembly.Module> {
  engine ??= readFile(fileURLToPath(new URL('../engine/quickjs.wasm', import.meta.url).href)).then(bytes => WebAssembly.compile(bytes));
  return engine;
}

/** An evaluator over the package's engine, or the one given. */
export async function openFormulaEvaluator(options: Omit<EvaluatorOptions, 'wasm'> & Partial<Pick<EvaluatorOptions, 'wasm'>> = {}): Promise<FormulaEvaluator> {
  return createFormulaEvaluator({ ...options, wasm: options.wasm ?? (await quickjsWasm()) });
}
