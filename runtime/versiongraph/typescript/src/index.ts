// @superschematic/versiongraph: the version-graph core
// (runtime/versiongraph/rust) built for wasm32-unknown-unknown, with typed
// compose, merge, diff, contentHash, validate, orderKeys and arrange over
// its JSON contract (runtime/versiongraph/README.md).

import {
  compileSource,
  coreOf,
  WASM_FILE,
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

/**
 * Instantiates the core. With no source it loads the wasm file shipped next
 * to this module; a bundler that understands `new URL(..., import.meta.url)`
 * copies it into the build.
 */
export async function init(source?: WasmSource, options: InitOptions = {}): Promise<VersionGraph> {
  const module = await compileSource(
    source ?? new URL(`./${WASM_FILE}`, import.meta.url),
    readFileUrl,
  );
  // The core imports nothing.
  return coreOf(await WebAssembly.instantiate(module, {}), options);
}

/**
 * Instantiates the core synchronously, for a caller that cannot await, such
 * as a behavior of D16's engine (D32). source is the module's bytes or a
 * compiled WebAssembly.Module. With no source, under bun and Node, it reads
 * the wasm file shipped next to this module; elsewhere it throws, and the
 * caller passes the module or calls init. A browser may refuse to compile a
 * large module synchronously on its main thread.
 */
export function initSync(
  source?: ArrayBuffer | ArrayBufferView | WebAssembly.Module,
  options: InitOptions = {},
): VersionGraph {
  let module: WebAssembly.Module;
  if (source instanceof WebAssembly.Module) {
    module = source;
  } else if (source instanceof ArrayBuffer || ArrayBuffer.isView(source)) {
    module = new WebAssembly.Module(source as BufferSource);
  } else if (source === undefined) {
    module = new WebAssembly.Module(readBundledSync() as BufferSource);
  } else {
    throw new TypeError(
      "versiongraph: initSync takes the wasm module's bytes or a compiled WebAssembly.Module; init loads a URL or a Response",
    );
  }
  // The core imports nothing.
  return coreOf(new WebAssembly.Instance(module, {}), options);
}

// A file: URL is the default source under bun and Node, whose fetch does not
// read files. The specifier is a variable so a browser bundler neither
// resolves nor bundles node:fs; a browser never takes this path.
async function readFileUrl(url: string): Promise<Uint8Array> {
  const specifier = "node:fs/promises";
  const fs = (await import(/* @vite-ignore */ /* webpackIgnore: true */ specifier)) as {
    readFile(path: URL): Promise<Uint8Array>;
  };
  return fs.readFile(new URL(url));
}

// initSync's default source: the wasm file next to this module, read with
// the node:fs that process.getBuiltinModule returns under bun and Node, so
// the module keeps no imports and no bundler resolves node:fs.
function readBundledSync(): Uint8Array {
  const url = new URL(`./${WASM_FILE}`, import.meta.url);
  const runtime = (globalThis as { process?: { getBuiltinModule?: (id: string) => unknown } }).process;
  const fs = runtime?.getBuiltinModule?.("node:fs") as { readFileSync(path: URL): Uint8Array } | undefined;
  if (fs === undefined || url.protocol !== "file:") {
    throw new Error(
      `versiongraph: initSync has no source and cannot read ${url.href} synchronously here; pass the module's bytes or a WebAssembly.Module, or call init`,
    );
  }
  return fs.readFileSync(url);
}
