// Node, Bun and browser entry of @superschematic/rules.

import { instantiate, instantiateSync, type InitOptions, type RulesCore, type WasmSource, WASM_FILE } from './core.js';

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

/**
 * Instantiates the core. With no source it loads the wasm file shipped next
 * to this module (WASM_FILE); a bundler that understands
 * `new URL(..., import.meta.url)` copies it into the build.
 */
export async function init(source?: WasmSource, options: InitOptions = {}): Promise<RulesCore> {
  return instantiate(source ?? new URL(`./${WASM_FILE}`, import.meta.url), options, readFileUrl);
}

/**
 * Instantiates the core synchronously, for a caller that cannot await, as
 * the generated orm.ts does when a repository first runs a behavior's
 * command. source is the module's bytes or a compiled WebAssembly.Module.
 * With no source, under Bun and Node, it reads the wasm file shipped next
 * to this module with the node:fs process.getBuiltinModule returns;
 * elsewhere it throws, and the caller passes the module or calls init.
 */
export function initSync(source?: ArrayBuffer | ArrayBufferView | WebAssembly.Module, options: InitOptions = {}): RulesCore {
  return instantiateSync(source === undefined ? readBundledSync() : source, options);
}

// A file: URL is the default source under Bun and Node, whose fetch does not
// read files. The specifier is a variable so a browser bundler neither
// resolves nor bundles node:fs; a browser never takes this path.
async function readFileUrl(url: string): Promise<Uint8Array> {
  const specifier = 'node:fs/promises';
  const fs = (await import(/* @vite-ignore */ /* webpackIgnore: true */ specifier)) as {
    readFile(path: URL): Promise<Uint8Array>;
  };
  return fs.readFile(new URL(url));
}

// initSync's default source: the wasm file next to this module, read with
// the node:fs that process.getBuiltinModule returns under Bun and Node, so
// no bundler needs to resolve node:fs.
function readBundledSync(): Uint8Array {
  const url = new URL(`./${WASM_FILE}`, import.meta.url);
  const runtime = (globalThis as { process?: { getBuiltinModule?: (id: string) => unknown } }).process;
  const fs = runtime?.getBuiltinModule?.('node:fs') as { readFileSync(path: URL): Uint8Array } | undefined;
  if (fs === undefined || url.protocol !== 'file:') {
    throw new Error(`rules: initSync has no source and cannot read ${url.href} synchronously here; pass the module's bytes or a WebAssembly.Module, or call init`);
  }
  return fs.readFileSync(url);
}
