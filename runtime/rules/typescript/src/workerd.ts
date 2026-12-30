// @superschematic/rules workerd entry (#600): statically imports the compiled
// WebAssembly.Module shipped beside this file so initSync() and init() run in
// Cloudflare Workers (workerd) without reading from disk or referencing node:fs.

import wasmModule from './superschematic_rules_wasm.wasm';
import type { Answers, BehaviorDeclaration, Caller, Command, DocumentMarkdownOptions, DocumentNode, DocumentSpec, Expansion, ExpandInput, Refusal, Step, TypeSpec } from './contract.js';

export type * from './contract.js';

/** The file the module is shipped as, next to this module. */
export const WASM_FILE = 'superschematic_rules_wasm.wasm';

/**
 * Where the wasm module comes from: its bytes, a URL (fetched; file: URLs are
 * not supported under workerd), a fetch Response or a promise of one, or a
 * compiled WebAssembly.Module.
 */
export type WasmSource = ArrayBuffer | ArrayBufferView | URL | string | Response | PromiseLike<Response> | WebAssembly.Module;

export interface InitOptions {
  /**
   * Parses every output document. The default, JSON.parse, reads a number
   * as a double, so a value wider than 53 bits loses digits, which the core
   * would have kept (it keeps a number's text).
   */
  parse?: (text: string) => unknown;
  /** Serializes every input document. The default is JSON.stringify. */
  stringify?: (value: unknown) => string;
}

/** The codes of an input the module refused: JSON it could not read, JSON of another shape, or a defect of its own. */
export type RulesErrorCode = 'invalid_json' | 'invalid_input' | 'internal';

/**
 * An input the module refused (an error document), never a refusal of a
 * command: a command the core refuses is a step, { done: { refused } }.
 */
export class RulesError extends Error {
  readonly code: RulesErrorCode;

  constructor(code: RulesErrorCode, message: string) {
    super(message);
    this.name = 'RulesError';
    this.code = code;
  }
}

/** What check takes beside the specs. */
export interface CheckOptions {
  /** The caller the define check runs as; a subject of "" with no permissions unless set. */
  readonly caller?: Caller;
  /** The time it runs at, in epoch milliseconds; 0 unless set. */
  readonly now?: number;
}

/** The core, instantiated, with every behavior ported onto it registered. Every operation is synchronous. */
export interface RulesCore {
  run(spec: TypeSpec, command: Command, answers?: Answers): Step;
  declarations(): BehaviorDeclaration[];
  check(specs: readonly TypeSpec[], options?: CheckOptions): (Refusal | null)[];
  expand(input: ExpandInput): Expansion;
  declare(declarations: readonly BehaviorDeclaration[]): string[];
  ifc(command: Record<string, unknown>): Record<string, unknown>;
  documentFromMarkdown<Document extends object = DocumentNode>(markdown: string, spec?: DocumentSpec | null): Document;
  documentToMarkdown(document: object, spec?: DocumentSpec | null, options?: DocumentMarkdownOptions): string;
}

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
  const module = await compile(source ?? defaultWasmModule());
  // The core imports nothing.
  return coreOf(module, await WebAssembly.instantiate(module, {}), options);
}

/**
 * Instantiates the core synchronously. With no source it uses the statically
 * imported WebAssembly.Module shipped beside this module, without reading from
 * node:fs.
 */
export function initSync(source?: ArrayBuffer | ArrayBufferView | WebAssembly.Module, options: InitOptions = {}): RulesCore {
  let module: WebAssembly.Module;
  if (source === undefined) {
    module = defaultWasmModule();
  } else if (source instanceof WebAssembly.Module) {
    module = source;
  } else if (source instanceof ArrayBuffer || ArrayBuffer.isView(source)) {
    module = new WebAssembly.Module(source as BufferSource);
  } else {
    throw new TypeError('rules: initSync takes the wasm module\'s bytes or a compiled WebAssembly.Module; init loads a URL or a Response');
  }
  // The core imports nothing.
  return coreOf(module, new WebAssembly.Instance(module, {}), options);
}

type Export = (inPtr: number, inLen: number, outPtr: number, outLen: number) => number;

interface Exports {
  memory: WebAssembly.Memory;
  rules_alloc(len: number): number;
  rules_dealloc(ptr: number, len: number): void;
  rules_free(ptr: number, len: number): void;
  rules_run: Export;
  rules_declarations: Export;
  rules_check: Export;
  rules_expand: Export;
  rules_declare: Export;
  rules_ifc: Export;
  rules_document: Export;
}

const EXPORTS = ['memory', 'rules_alloc', 'rules_dealloc', 'rules_free', 'rules_run', 'rules_declarations', 'rules_check', 'rules_expand', 'rules_declare', 'rules_ifc', 'rules_document'] as const;

type Operation = 'run' | 'declarations' | 'check' | 'expand' | 'declare' | 'ifc' | 'document';

const RULES_OK = 0;
const RULES_ERROR = 1;

function coreOf(module: WebAssembly.Module, instance: WebAssembly.Instance, options: InitOptions): RulesCore {
  return new Core(module, exportsOf(instance), options);
}

function exportsOf(instance: WebAssembly.Instance): Exports {
  for (const name of EXPORTS) {
    if (!(name in instance.exports)) {
      throw new Error(`rules: the wasm module does not export ${name}`);
    }
  }
  return instance.exports as unknown as Exports;
}

async function compile(source: WasmSource): Promise<WebAssembly.Module> {
  if (source instanceof WebAssembly.Module) {
    return source;
  }
  if (source instanceof ArrayBuffer || ArrayBuffer.isView(source)) {
    return WebAssembly.compile(source as BufferSource);
  }
  if (source instanceof URL || typeof source === 'string') {
    const url = source.toString();
    if (url.startsWith('file:')) {
      throw new TypeError('rules: file: URLs are not readable under workerd; pass no source or a WebAssembly.Module');
    }
    source = fetch(url);
  }
  const response = await (source as Response | PromiseLike<Response>);
  if (!response.ok) {
    throw new Error(`rules: loading ${response.url || 'the wasm module'} failed: ${response.status}`);
  }
  if (typeof WebAssembly.compileStreaming === 'function' && response.headers.get('content-type')?.split(';')[0]?.trim() === 'application/wasm') {
    return WebAssembly.compileStreaming(response);
  }
  return WebAssembly.compile(await response.arrayBuffer());
}

const encoder = new TextEncoder();
const decoder = new TextDecoder();

class Core implements RulesCore {
  readonly #module: WebAssembly.Module;
  #exports: Exports;
  readonly #parse: (text: string) => unknown;
  readonly #stringify: (value: unknown) => string;
  #declared: BehaviorDeclaration[] = [];

  constructor(module: WebAssembly.Module, exports: Exports, options: InitOptions) {
    this.#module = module;
    this.#exports = exports;
    this.#parse = options.parse ?? JSON.parse;
    this.#stringify = options.stringify ?? JSON.stringify;
  }

  run(spec: TypeSpec, command: Command, answers?: Answers): Step {
    return this.#typed('run', answers === undefined ? { spec, command } : { spec, command, answers }) as Step;
  }

  declarations(): BehaviorDeclaration[] {
    return this.#typed('declarations', {}) as BehaviorDeclaration[];
  }

  check(specs: readonly TypeSpec[], options: CheckOptions = {}): (Refusal | null)[] {
    const input: { specs: readonly TypeSpec[]; caller?: Caller; now?: number } = { specs };
    if (options.caller !== undefined) input.caller = options.caller;
    if (options.now !== undefined) input.now = options.now;
    return this.#typed('check', input) as (Refusal | null)[];
  }

  expand(input: ExpandInput): Expansion {
    return this.#typed('expand', input) as Expansion;
  }

  declare(declarations: readonly BehaviorDeclaration[]): string[] {
    const { declared } = this.#typed('declare', { declarations }) as { declared: string[] };
    for (const declaration of declarations) {
      const text = JSON.stringify(declaration);
      if (!this.#declared.some(known => JSON.stringify(known) === text)) this.#declared.push(declaration);
    }
    return declared;
  }

  ifc(command: Record<string, unknown>): Record<string, unknown> {
    return this.#typed('ifc', command) as Record<string, unknown>;
  }

  documentFromMarkdown<Document extends object = DocumentNode>(markdown: string, spec?: DocumentSpec | null): Document {
    // No document holds half of a surrogate pair, and the core reads no JSON
    // that has one: it is the replacement character, as it is once encoded.
    const text = markdown.replace(/\p{Surrogate}/gu, '\uFFFD');
    return (this.#typed('document', { markdown: text, spec: spec ?? undefined }) as { document: Document }).document;
  }

  documentToMarkdown(document: object, spec?: DocumentSpec | null, options: DocumentMarkdownOptions = {}): string {
    return (this.#typed('document', { document, spec: spec ?? undefined, ids: options.ids }) as { markdown: string }).markdown;
  }

  #typed(operation: Operation, input: unknown): unknown {
    return this.#parse(this.#run(operation, this.#stringify(input)));
  }

  #run(operation: Operation, input: string): string {
    const { code, output } = this.#call(operation, encoder.encode(input));
    if (code === RULES_OK) {
      return output;
    }
    if (code === RULES_ERROR) {
      throw errorFrom(output);
    }
    throw new Error(`rules: the core refused its arguments (${code})`);
  }

  #call(operation: Operation, bytes: Uint8Array): { code: number; output: string } {
    try {
      return this.#copy(operation, bytes);
    } catch (error) {
      if (error instanceof WebAssembly.RuntimeError) {
        this.#exports = exportsOf(new WebAssembly.Instance(this.#module, {}));
        if (this.#declared.length > 0) this.#copy('declare', encoder.encode(this.#stringify({ declarations: this.#declared })));
        throw new RulesError('internal', `rules: the core trapped while it ran ${operation} (${error.message}); it runs on a fresh instance from the next call`);
      }
      throw error;
    }
  }

  #copy(operation: Operation, bytes: Uint8Array): { code: number; output: string } {
    const core = this.#exports;
    const calls: Record<Operation, Export> = {
      run: core.rules_run,
      declarations: core.rules_declarations,
      check: core.rules_check,
      expand: core.rules_expand,
      declare: core.rules_declare,
      ifc: core.rules_ifc,
      document: core.rules_document,
    };
    const call = calls[operation];
    const inPtr = core.rules_alloc(bytes.length);
    const slots = core.rules_alloc(8);
    try {
      new Uint8Array(core.memory.buffer, inPtr, bytes.length).set(bytes);
      const code = call(inPtr, bytes.length, slots, slots + 4);
      if (code !== RULES_OK && code !== RULES_ERROR) {
        return { code, output: '' };
      }
      const view = new DataView(core.memory.buffer);
      const outPtr = view.getUint32(slots, true);
      const outLen = view.getUint32(slots + 4, true);
      try {
        return { code, output: decoder.decode(new Uint8Array(core.memory.buffer, outPtr, outLen)) };
      } finally {
        core.rules_free(outPtr, outLen);
      }
    } finally {
      core.rules_dealloc(inPtr, bytes.length);
      core.rules_dealloc(slots, 8);
    }
  }
}

function errorFrom(output: string): Error {
  let document: { error?: { code?: unknown; message?: unknown } };
  try {
    document = JSON.parse(output) as typeof document;
  } catch {
    return new Error(`rules: unreadable error document: ${output}`);
  }
  const error = document.error;
  if (typeof error?.code !== 'string' || typeof error.message !== 'string') {
    return new Error(`rules: unreadable error document: ${output}`);
  }
  return new RulesError(error.code as RulesErrorCode, error.message);
}
