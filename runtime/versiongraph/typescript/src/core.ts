// Shared, runtime-neutral core wrapper for @superschematic/versiongraph:
// no node:fs, no import.meta.url, and no static .wasm import, so both the
// Node/Bun/browser entry (index.ts) and the Cloudflare Workers entry
// (workerd.ts) share one implementation.

import type {
  ArrangeInput,
  ArrangeOutput,
  ComposeInput,
  ComposeOutput,
  ContentHashOutput,
  DiffInput,
  DiffOutput,
  ErrorCode,
  ErrorDocument,
  MergeInput,
  MergeOutput,
  OperationName,
  OrderKeysInput,
  OrderKeysOutput,
  TreeInput,
  UpgradeInput,
  UpgradeOutput,
  ValidateOutput,
} from "./contract.js";

export type * from "./contract.js";

/** The wasm file shipped beside this module. */
export const WASM_FILE = "superschematic_versiongraph.wasm";

/**
 * Where the wasm module comes from: its bytes, a URL (a `file:` URL is read
 * from disk under bun and Node; any other is fetched), a fetch Response or a
 * promise of one, or a compiled WebAssembly.Module.
 */
export type WasmSource =
  | ArrayBuffer
  | ArrayBufferView
  | URL
  | string
  | Response
  | PromiseLike<Response>
  | WebAssembly.Module;

export interface InitOptions {
  /**
   * Parses every output document. The default, JSON.parse, reads a number
   * as a double, so an integer or numeric column wider than 53 bits loses
   * digits; pass a parser that keeps them (JSON.parse with a reviver that
   * returns JSON.rawJSON(context.source), say) when rows carry such values.
   */
  parse?: (text: string) => unknown;
  /** Serializes every input document. The default is JSON.stringify. */
  stringify?: (value: unknown) => string;
}

/** An input the core refused. `code` is stable; `message` names the offending part of the input. */
export class VersionGraphError extends Error {
  readonly code: ErrorCode;

  constructor(code: ErrorCode, message: string) {
    super(message);
    this.name = "VersionGraphError";
    this.code = code;
  }
}

/** The core, instantiated. Every operation is synchronous. */
export interface VersionGraph {
  /** Lays one ref's rows over a base tree by entity key. */
  compose(input: ComposeInput): ComposeOutput;
  /** A three-way merge per entity, then per conflict unit. */
  merge(input: MergeInput): MergeOutput;
  /** Each entity's ADD, UPDATE or DELETE from one tree to another. */
  diff(input: DiffInput): DiffOutput;
  /** SHA-256 over the canonical JSON of each kind's content columns. */
  contentHash(input: TreeInput): ContentHashOutput;
  /** Duplicate keys, the singleton rule, absent parents, cycles and orders out of range. */
  validate(input: TreeInput): ValidateOutput;
  /** Order keys that sort strictly between two others, evenly spread. */
  orderKeys(input: OrderKeysInput): OrderKeysOutput;
  /** The rows of one parent that need a new order key to read in the order wanted. */
  arrange(input: ArrangeInput): ArrangeOutput;
  /** A tree written at an older schema epoch, as a newer epoch reads it. */
  upgrade(input: UpgradeInput): UpgradeOutput;
  /**
   * Runs one operation on a JSON document and returns the output document
   * as text, untouched by `parse`. Throws VersionGraphError for a refused
   * input, as the typed operations do.
   */
  run(operation: OperationName, input: string): string;
}

type Export = (inPtr: number, inLen: number, outPtr: number, outLen: number) => number;

interface Exports {
  memory: WebAssembly.Memory;
  vg_alloc(len: number): number;
  vg_dealloc(ptr: number, len: number): void;
  vg_free(ptr: number, len: number): void;
  vg_compose: Export;
  vg_merge: Export;
  vg_diff: Export;
  vg_content_hash: Export;
  vg_validate: Export;
  vg_order_keys: Export;
  vg_arrange: Export;
  vg_upgrade: Export;
}

const EXPORTS = [
  "memory",
  "vg_alloc",
  "vg_dealloc",
  "vg_free",
  "vg_compose",
  "vg_merge",
  "vg_diff",
  "vg_content_hash",
  "vg_validate",
  "vg_order_keys",
  "vg_arrange",
  "vg_upgrade",
] as const;

// The return codes of the C ABI (runtime/versiongraph/rust/src/ffi.rs).
const VG_OK = 0;
const VG_ERROR = 1;

export function coreOf(instance: WebAssembly.Instance, options: InitOptions): VersionGraph {
  for (const name of EXPORTS) {
    if (!(name in instance.exports)) {
      throw new Error(`versiongraph: the wasm module does not export ${name}`);
    }
  }
  return new Core(instance.exports as unknown as Exports, options);
}

export async function compileSource(
  source: WasmSource,
  readFileUrl?: (url: string) => Promise<Uint8Array>,
): Promise<WebAssembly.Module> {
  if (source instanceof WebAssembly.Module) {
    return source;
  }
  if (source instanceof ArrayBuffer || ArrayBuffer.isView(source)) {
    return WebAssembly.compile(source as BufferSource);
  }
  if (source instanceof URL || typeof source === "string") {
    const url = source.toString();
    if (url.startsWith("file:")) {
      if (readFileUrl === undefined) {
        throw new Error(`versiongraph: file: URLs are not supported in this runtime (${url})`);
      }
      return WebAssembly.compile((await readFileUrl(url)) as BufferSource);
    }
    source = fetch(url);
  }
  const response = await (source as Response | PromiseLike<Response>);
  if (!response.ok) {
    throw new Error(`versiongraph: loading ${response.url || "the wasm module"} failed: ${response.status}`);
  }
  // Streaming compilation needs the application/wasm content type; any
  // other response is read whole.
  if (
    typeof WebAssembly.compileStreaming === "function" &&
    response.headers.get("content-type")?.split(";")[0]?.trim() === "application/wasm"
  ) {
    return WebAssembly.compileStreaming(response);
  }
  return WebAssembly.compile(await response.arrayBuffer());
}

const encoder = new TextEncoder();
const decoder = new TextDecoder();

class Core implements VersionGraph {
  readonly #exports: Exports;
  readonly #operations: Record<OperationName, Export>;
  readonly #parse: (text: string) => unknown;
  readonly #stringify: (value: unknown) => string;

  constructor(exports: Exports, options: InitOptions) {
    this.#exports = exports;
    this.#operations = {
      compose: exports.vg_compose,
      merge: exports.vg_merge,
      diff: exports.vg_diff,
      content_hash: exports.vg_content_hash,
      validate: exports.vg_validate,
      order_keys: exports.vg_order_keys,
      arrange: exports.vg_arrange,
      upgrade: exports.vg_upgrade,
    };
    this.#parse = options.parse ?? JSON.parse;
    this.#stringify = options.stringify ?? JSON.stringify;
  }

  compose(input: ComposeInput): ComposeOutput {
    return this.#typed("compose", input) as ComposeOutput;
  }

  merge(input: MergeInput): MergeOutput {
    return this.#typed("merge", input) as MergeOutput;
  }

  diff(input: DiffInput): DiffOutput {
    return this.#typed("diff", input) as DiffOutput;
  }

  contentHash(input: TreeInput): ContentHashOutput {
    return this.#typed("content_hash", input) as ContentHashOutput;
  }

  validate(input: TreeInput): ValidateOutput {
    return this.#typed("validate", input) as ValidateOutput;
  }

  orderKeys(input: OrderKeysInput): OrderKeysOutput {
    return this.#typed("order_keys", input) as OrderKeysOutput;
  }

  arrange(input: ArrangeInput): ArrangeOutput {
    return this.#typed("arrange", input) as ArrangeOutput;
  }

  upgrade(input: UpgradeInput): UpgradeOutput {
    return this.#typed("upgrade", input) as UpgradeOutput;
  }

  run(operation: OperationName, input: string): string {
    const call = this.#operations[operation];
    if (call === undefined) {
      throw new Error(`versiongraph: unknown operation ${String(operation)}`);
    }
    const { code, output } = this.#call(call, encoder.encode(input));
    if (code === VG_OK) {
      return output;
    }
    if (code === VG_ERROR) {
      throw errorFrom(output);
    }
    throw new Error(`versiongraph: the core refused its arguments (${code})`);
  }

  #typed(operation: OperationName, input: unknown): unknown {
    return this.#parse(this.run(operation, this.#stringify(input)));
  }

  #call(operation: Export, bytes: Uint8Array): { code: number; output: string } {
    const core = this.#exports;
    const inPtr = core.vg_alloc(bytes.length);
    // Two 32-bit slots the core writes the output pointer and length into.
    const slots = core.vg_alloc(8);
    try {
      // Views are taken after every call that may grow memory, which
      // detaches the previous buffer.
      new Uint8Array(core.memory.buffer, inPtr, bytes.length).set(bytes);
      const code = operation(inPtr, bytes.length, slots, slots + 4);
      if (code !== VG_OK && code !== VG_ERROR) {
        return { code, output: "" };
      }
      const view = new DataView(core.memory.buffer);
      const outPtr = view.getUint32(slots, true);
      const outLen = view.getUint32(slots + 4, true);
      try {
        return { code, output: decoder.decode(new Uint8Array(core.memory.buffer, outPtr, outLen)) };
      } finally {
        core.vg_free(outPtr, outLen);
      }
    } finally {
      core.vg_dealloc(inPtr, bytes.length);
      core.vg_dealloc(slots, 8);
    }
  }
}

function errorFrom(output: string): Error {
  let document: Partial<ErrorDocument>;
  try {
    document = JSON.parse(output) as Partial<ErrorDocument>;
  } catch {
    return new Error(`versiongraph: unreadable error document: ${output}`);
  }
  const error = document.error;
  if (typeof error?.code !== "string" || typeof error.message !== "string") {
    return new Error(`versiongraph: unreadable error document: ${output}`);
  }
  return new VersionGraphError(error.code, error.message);
}
