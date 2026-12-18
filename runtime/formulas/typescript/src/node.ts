// The Node and Bun entry of @superschematic/formulas: an evaluator over the
// engine the quickjs-wasi dependency ships, read from disk. A Worker has no
// disk: it imports quickjs-wasi/quickjs.wasm itself and gives it to
// createFormulaEvaluator.

import { readFile } from 'node:fs/promises';
import { createRequire } from 'node:module';
import { createFormulaEvaluator, type EvaluatorOptions, type FormulaEvaluator } from './index.js';

export * from './index.js';

let engine: Promise<WebAssembly.Module> | undefined;

/** The engine's module, compiled once a process. */
export function quickjsWasm(): Promise<WebAssembly.Module> {
  engine ??= readFile(createRequire(import.meta.url).resolve('quickjs-wasi/quickjs.wasm')).then(bytes => WebAssembly.compile(bytes));
  return engine;
}

/** An evaluator over the engine the dependency ships, or the one given. */
export async function openFormulaEvaluator(options: Omit<EvaluatorOptions, 'wasm'> & Partial<Pick<EvaluatorOptions, 'wasm'>> = {}): Promise<FormulaEvaluator> {
  return createFormulaEvaluator({ ...options, wasm: options.wasm ?? (await quickjsWasm()) });
}
