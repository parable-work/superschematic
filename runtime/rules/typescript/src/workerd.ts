// @superschematic/rules workerd entry (#600): statically imports the compiled
// WebAssembly.Module shipped beside this file so initSync() and init() run in
// Cloudflare Workers (workerd) without reading from disk or referencing node:fs.

import wasmModule from './superschematic_rules_wasm.wasm';
import { instantiate, instantiateSync, type InitOptions, type RulesCore, type WasmSource } from './core.js';

export {
  WASM_FILE,
  RulesError,
  type CheckOptions,
  type InitOptions,
  type RulesCore,
  type RulesErrorCode,
  type WasmSource,
} from './core.js';
export type * from './contract.js';

function defaultWasmModule(): WebAssembly.Module {
  if (!(wasmModule instanceof WebAssembly.Module)) {
    throw new TypeError(
      'rules: ./superschematic_rules_wasm.wasm did not resolve to a compiled WebAssembly.Module; bundle with the workerd condition and include superschematic_rules_wasm.wasm beside main.js',
    );
  }
  return wasmModule;
}

/**
 * Instantiates the core. With no source it uses the statically imported
 * WebAssembly.Module shipped beside this module.
 */
export async function init(source?: WasmSource, options: InitOptions = {}): Promise<RulesCore> {
  return instantiate(source ?? defaultWasmModule(), options);
}

/**
 * Instantiates the core synchronously. With no source it uses the statically
 * imported WebAssembly.Module shipped beside this module, without reading from
 * node:fs.
 */
export function initSync(source?: ArrayBuffer | ArrayBufferView | WebAssembly.Module, options: InitOptions = {}): RulesCore {
  return instantiateSync(source === undefined ? defaultWasmModule() : source, options);
}
