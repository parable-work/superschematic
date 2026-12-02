// @superschematic/versiongraph workerd entry (D138, #592): statically imports
// the compiled WebAssembly.Module shipped beside this file so init() and
// initSync() run in Cloudflare Workers (workerd) without dynamic wasm
// compilation, reading from disk, or referencing node:fs.

import wasmModule from "./superschematic_versiongraph.wasm";
import {
  compileSource,
  coreOf,
  type InitOptions,
  type VersionGraph,
  type WasmSource,
} from "./core.js";

export {
  WASM_FILE,
  VersionGraphError,
  type InitOptions,
  type VersionGraph,
  type WasmSource,
} from "./core.js";
export type * from "./contract.js";

function defaultWasmModule(): WebAssembly.Module {
  if (!(wasmModule instanceof WebAssembly.Module)) {
    throw new TypeError(
      "versiongraph: ./superschematic_versiongraph.wasm did not resolve to a compiled WebAssembly.Module; bundle with the workerd condition and include superschematic_versiongraph.wasm beside main.js",
    );
  }
  return wasmModule;
}

/**
 * Instantiates the core. With no source it uses the statically imported
 * WebAssembly.Module shipped beside this module.
 */
export async function init(source?: WasmSource, options: InitOptions = {}): Promise<VersionGraph> {
  const module = await compileSource(source ?? defaultWasmModule());
  // The core imports nothing.
  return coreOf(await WebAssembly.instantiate(module, {}), options);
}

/**
 * Instantiates the core synchronously. With no source it uses the statically
 * imported WebAssembly.Module shipped beside this module, without reading from
 * node:fs.
 */
export function initSync(
  source?: ArrayBuffer | ArrayBufferView | WebAssembly.Module,
  options: InitOptions = {},
): VersionGraph {
  let module: WebAssembly.Module;
  if (source === undefined) {
    module = defaultWasmModule();
  } else if (source instanceof WebAssembly.Module) {
    module = source;
  } else if (source instanceof ArrayBuffer || ArrayBuffer.isView(source)) {
    module = new WebAssembly.Module(source as BufferSource);
  } else {
    throw new TypeError(
      "versiongraph: initSync takes the wasm module's bytes or a compiled WebAssembly.Module; init loads a URL or a Response",
    );
  }
  // The core imports nothing.
  return coreOf(new WebAssembly.Instance(module, {}), options);
}
