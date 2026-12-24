// @superschematic/formulas runs the source of a Formulas field (#1314): one
// JavaScript or TypeScript function of an object of its inputs. The
// behaviors' core runs no function; it lists a row's stale fields with
// their inputs (pending) and takes the values back (settle). A field that
// gives its source in place of a function's name is computed here, by a
// host that has this evaluator.
//
// The source runs in QuickJS built to WebAssembly, the engine the Rust
// evaluator (runtime/engine/rust/formulas) runs too, byte for byte, so one
// source and one set of inputs give one value on every host. It has no
// authority of the host's: no clock (Date and performance are absent), no
// randomness (Math.random is absent), no network, no file and no process,
// no code built from text (eval and the Function constructors are absent),
// and every built-in frozen. Every call starts from the engine as it was
// once it had started, so no call sees anything of another's.
//
// A call ends. The engine counts its steps, a turn of a loop or a function
// entered, and stops when none is left; it counts the depth of its calls;
// and it holds a heap of a set size. Each is a count and no clock, so a
// source stops at the same place on every host. What it stopped at is the
// field's error.
//
// The engine is engine/quickjs.wasm, which the Rust crate's tool makes from
// quickjs-wasi's. This entry imports nothing, so it bundles for Workers. It
// takes the engine from its caller; ./node reads the package's own.

/** A value JSON writes. */
export type Json = null | boolean | number | string | Json[] | { [member: string]: Json };

/**
 * Why a source gave no value. Its class is one of FAILURE_CLASSES, and it is
 * what Formulas' settle takes as the field's error.
 */
export interface FormulaFailure {
  readonly class: FailureClass;
  readonly message: string;
}

/**
 * The classes of a failure: the source does not compile or is no function
 * (compile), the function threw (threw), it ran past its steps (timeout),
 * it asked for more heap than its limit (memory), or it gave what no field
 * holds, such as NaN, a function or a promise (result).
 */
export const FAILURE_CLASSES = ['compile', 'threw', 'timeout', 'memory', 'result'] as const;
export type FailureClass = (typeof FAILURE_CLASSES)[number];

/** What a call gave: the function's value, null when it gave none, or why it gave nothing. */
export type FormulaResult = { readonly ok: true; readonly value: Json } | { readonly ok: false; readonly error: FormulaFailure };

/** Runs formula sources. One evaluator serves any number of sources and rows, one call at a time. */
export interface FormulaEvaluator {
  /**
   * Whether a source is one a row can be computed with: it compiles, and
   * it is a function. Undefined when it is; the failure otherwise. A
   * define runs this, so a schema whose source does not compile is refused
   * before any row meets it.
   */
  check(source: string): FormulaFailure | undefined;
  /** Calls the source's function with an object of its inputs. Never throws for what the source does. */
  evaluate(source: string, inputs: Readonly<Record<string, Json>>): FormulaResult;
  /** Frees the engine. An evaluator is not used after it. */
  close(): void;
}

/**
 * Takes TypeScript's type syntax out of a source, leaving JavaScript. The
 * HTTP runtime's stripTypeScriptTypes is one. Without one a source is
 * JavaScript, and a type annotation in it does not compile.
 */
export type StripTypes = (source: string) => {
  readonly ok: boolean;
  readonly code: string;
  readonly diagnostics: readonly { readonly message: string; readonly line?: number; readonly column?: number }[];
};

export interface EvaluatorOptions {
  /** The engine: this package's engine/quickjs.wasm, as bytes or compiled. ./node reads it; a Worker imports it as @superschematic/formulas/engine.wasm. */
  readonly wasm: BufferSource | WebAssembly.Module;
  /** Reads TypeScript sources: see StripTypes. */
  readonly stripTypes?: StripTypes;
  /**
   * The steps one call may take: 200,000,000 when absent, a second at
   * the most. A function entered, a turn of a loop and 32 bytes
   * copied at once each take one, in the engine's own code as in what it
   * runs for the source. A count and no clock, so a source stops at the
   * same place on every host.
   */
  readonly budget?: number;
  /** The heap a call may hold, in bytes: 32 MiB when absent, 64 MiB at the most. */
  readonly memoryLimitBytes?: number;
  /** The longest value a call may give, as JSON text, in bytes: 1 MiB when absent. */
  readonly maxResultBytes?: number;
}

export const DEFAULT_BUDGET = 200_000_000;
export const DEFAULT_MEMORY_LIMIT_BYTES = 32 * 1024 * 1024;
export const MAX_MEMORY_LIMIT_BYTES = 64 * 1024 * 1024;
export const DEFAULT_MAX_RESULT_BYTES = 1024 * 1024;

/** How deep a value's lists and objects may lie in one another. */
export const MAX_NESTING = 100;

// The longest message a failure carries: what settle's errors take.
const MAX_MESSAGE = 2000;
// How many sources' JavaScript is kept.
const MAX_COMPILED = 256;

// QuickJS's intrinsics but for DATE, PERFORMANCE and WEAK_REF: a formula
// reads no clock and waits for no collection. EVAL stays, since the engine
// loads a source through it; the prelude takes the global away.
const INTRINSICS = ~((1 << 0) | (1 << 10) | (1 << 9));
// The engine's own stack, which its interpreter checks and a source may
// catch the end of, and the host's stack a call may take, as the engine's
// tool reckons frames.
const OWN_STACK_BYTES = 256 * 1024;
const RECKONED_STACK_BYTES = 1152 * 1024;
// What a function that calls no other may write below the stack pointer
// without moving it: 128 bytes in LLVM, and here with room to spare.
const RED_ZONE = 4096;
const EVERY_STEP = (1n << 63n) - 1n;

const NO_MEMORY = 'the function asked for more memory than its limit';
// What the engine itself says of a source that recurses past its own stack.
const TOO_DEEP = 'RangeError: Maximum call stack size exceeded';
const ENGINE_STOPPED = 'the engine stopped';

type EngineFunction = (...given: number[]) => number;

// The engine once it has started: the memory after the prelude, its stack
// pointer and the prelude's function.
interface Started {
  readonly module: WebAssembly.Module;
  readonly memory: Uint8Array;
  readonly stackPointer: number;
  readonly call: number;
}

// What a call came to: a value's JSON, or what the source did.
type Asked = { readonly gave: string } | FormulaFailure;

// One instance of the engine and the calls this module makes of it.
class Running {
  readonly #exports: Record<string, WebAssembly.ExportValue>;
  readonly memory: WebAssembly.Memory;

  constructor(module: WebAssembly.Module) {
    // What the engine asks its host: a clock that stands still, a random
    // source that gives zeros, and output that goes nowhere. Anything else
    // it imports is what no formula reaches, and stops the call.
    const zeros = (at: number, length: number): number => {
      new Uint8Array(this.memory.buffer, at >>> 0, length >>> 0).fill(0);
      return 0;
    };
    const given: Record<string, WebAssembly.ImportValue> = {
      host_interrupt: () => 0,
      clock_time_get: (_clock: number, _precision: bigint, at: number) => zeros(at, 8),
      random_get: (at: number, length: number) => zeros(at, length),
      fd_write: (_fd: number, _iovs: number, _count: number, written: number) => zeros(written, 4),
    };
    const imports: Record<string, Record<string, WebAssembly.ImportValue>> = {};
    for (const { module: from, name } of WebAssembly.Module.imports(module)) {
      (imports[from] ??= {})[name] =
        given[name] ??
        (() => {
          throw new WebAssembly.RuntimeError(`a formula reaches no ${name}`);
        });
    }
    this.#exports = new WebAssembly.Instance(module, imports).exports;
    this.memory = this.#exports['memory'] as WebAssembly.Memory;
  }

  #global(name: string): WebAssembly.Global {
    return this.#exports[name] as WebAssembly.Global;
  }

  get stackPointer(): number {
    return Number(this.#global('__stack_pointer').value);
  }

  // allow gives the calls that follow their steps and the whole stack.
  allow(steps: bigint): void {
    this.#global('steps').value = steps;
    this.#global('stack').value = RECKONED_STACK_BYTES;
  }

  // reset puts the engine back as it was once it had started. Its stack is
  // the memory's start, so what a call left starts below the lowest address
  // the stack reached; a new instance has reached 0. False when its memory
  // has grown since, which cannot be taken back.
  reset(started: Started): boolean {
    const held = new Uint8Array(this.memory.buffer);
    if (held.length !== started.memory.length) return false;
    const from = Math.max(Number(this.#global('low').value) - RED_ZONE, 0);
    held.set(from === 0 ? started.memory : started.memory.subarray(from), from);
    this.#global('__stack_pointer').value = started.stackPointer;
    this.#global('low').value = started.stackPointer;
    return true;
  }

  call(name: string, ...given: number[]): number {
    return (this.#exports[name] as EngineFunction)(...given) ?? 0;
  }

  // place writes a text and a zero after it to the engine's memory and
  // gives where it is and its length; undefined when there is no room.
  #place(text: string): { at: number; length: number } | undefined {
    const bytes = new TextEncoder().encode(text);
    const at = this.call('wasm_malloc', bytes.length + 1) >>> 0;
    if (at === 0) return undefined;
    const held = new Uint8Array(this.memory.buffer, at, bytes.length + 1);
    held.set(bytes);
    held[bytes.length] = 0;
    return { at, length: bytes.length };
  }

  eval(code: string, file: string): number {
    const [source, name] = [this.#place(code), this.#place(file)];
    if (source === undefined || name === undefined) throw new Error('formulas: the engine has no room for the source');
    return this.call('qjs_eval', source.at, source.length, name.at, 0);
  }

  // string makes a text a value of the engine's; undefined when it has no room.
  #string(text: string): number | undefined {
    const placed = this.#place(text);
    if (placed === undefined) return undefined;
    const value = this.call('qjs_new_string', placed.at, placed.length);
    this.call('wasm_free', placed.at);
    return this.call('qjs_is_exception', value) === 0 ? value : undefined;
  }

  // text is the text of a value of the engine's that is a string;
  // undefined when the engine has no room for it.
  #text(value: number): string | undefined {
    const at = this.call('qjs_get_string', value) >>> 0;
    if (at === 0) return undefined;
    const held = new Uint8Array(this.memory.buffer);
    return new TextDecoder().decode(held.slice(at, held.indexOf(0, at)));
  }

  // answer evaluates a source to its function and calls the prelude's
  // function with it, or with no inputs asks whether it is one. It throws
  // when the engine stopped.
  answer(prelude: number, source: string, inputs: string | undefined, steps: bigint, memoryLimit: number): Asked {
    const full = failure('memory', NO_MEMORY);
    if (inputs !== undefined && (inputs.length > memoryLimit || (inputs.length * 3 > memoryLimit && new TextEncoder().encode(inputs).length > memoryLimit))) return full;
    this.allow(steps);
    // The line break keeps a source's last comment from taking the closing
    // parenthesis with it.
    const loaded = this.eval(`"use strict";(${source}\n)`, 'formula.js');
    const thrown = this.call('qjs_is_exception', loaded) !== 0;
    const given = [thrown ? this.call('qjs_get_exception') : loaded];
    this.allow(steps);
    const what = this.#string(thrown ? 'thrown' : inputs === undefined ? 'check' : 'run');
    if (what === undefined) return full;
    if (!thrown && inputs !== undefined) {
      const json = this.#string(inputs);
      if (json === undefined) return full;
      given.push(json);
    }
    const list = this.call('wasm_malloc', 16) >>> 0;
    if (list === 0) return full;
    const view = new DataView(this.memory.buffer);
    for (const [index, argument] of [what, ...given].entries()) view.setInt32(list + index * 4, argument, true);
    const answered = this.call('qjs_call', prelude, this.call('qjs_get_undefined'), given.length + 1, list);
    // The prelude catches what a source throws, so what leaves it is the
    // heap's end.
    if (this.call('qjs_is_exception', answered) !== 0) return full;
    const text = this.#text(answered);
    const said = text?.slice(1) ?? '';
    switch (text?.[0]) {
      case 'v':
        return { gave: said };
      case 'r':
        return failure('result', said);
      case 'c':
        return failure('compile', said);
      case 't':
        return failure(thrown ? 'compile' : 'threw', said);
      default:
        return full;
    }
  }

  // stopped is what a call the engine did not end came to: its steps or its
  // stack ran out, or it stopped for a reason of its own.
  stopped(error: unknown, budget: number): FormulaFailure {
    if ((this.#global('steps').value as bigint) < 0n) return failure('timeout', `the function ran past its budget of ${budget} steps`);
    if (Number(this.#global('stack').value) < 0) return failure('threw', TOO_DEEP);
    // A host whose own stack was nearly full before the call.
    if (error instanceof RangeError) return failure('threw', TOO_DEEP);
    if (error instanceof WebAssembly.RuntimeError) return failure('threw', ENGINE_STOPPED);
    // What this host lacked says nothing of the source.
    throw error;
  }
}

function start(module: WebAssembly.Module): Started {
  const [prelude] = WebAssembly.Module.customSections(module, 'superschematic.prelude');
  if (prelude === undefined) {
    throw new TypeError("formulas: wasm is this package's engine, @superschematic/formulas/engine.wasm, and not quickjs-wasi's own");
  }
  const running = new Running(module);
  running.allow(EVERY_STEP);
  running.call('_initialize');
  if (running.call('qjs_init2', INTRINSICS) !== 0) throw new Error('formulas: the engine did not start');
  running.call('qjs_set_max_stack_size', OWN_STACK_BYTES);
  const call = running.eval(new TextDecoder().decode(prelude), 'prelude.js');
  if (running.call('qjs_is_function', call) === 0) throw new Error("formulas: the engine's prelude gave no function");
  return { module, memory: new Uint8Array(running.memory.buffer).slice(), stackPointer: running.stackPointer, call };
}

/**
 * Builds an evaluator over the engine given. It is ready when the promise
 * resolves; every call after that is synchronous, so a host runs it inside
 * its own transaction.
 */
export async function createFormulaEvaluator(options: EvaluatorOptions): Promise<FormulaEvaluator> {
  const budget = options.budget ?? DEFAULT_BUDGET;
  const maxResult = options.maxResultBytes ?? DEFAULT_MAX_RESULT_BYTES;
  const memoryLimit = options.memoryLimitBytes ?? DEFAULT_MEMORY_LIMIT_BYTES;
  for (const [name, value] of [['budget', budget], ['memoryLimitBytes', memoryLimit], ['maxResultBytes', maxResult]] as const) {
    if (!Number.isSafeInteger(value) || value < 1) {
      throw new TypeError(`formulas: ${name} is a whole number of at least 1, not ${String(value)}`);
    }
  }
  if (memoryLimit > MAX_MEMORY_LIMIT_BYTES) {
    throw new TypeError(`formulas: memoryLimitBytes is at most ${MAX_MEMORY_LIMIT_BYTES}, not ${memoryLimit}`);
  }
  const started = start(options.wasm instanceof WebAssembly.Module ? options.wasm : await WebAssembly.compile(options.wasm));
  let running: Running | undefined;

  const compiled = new Map<string, { readonly code: string } | FormulaFailure>();
  const javascript = (source: string): { readonly code: string } | FormulaFailure => {
    const known = compiled.get(source);
    if (known !== undefined) return known;
    let made: { readonly code: string } | FormulaFailure = { code: source };
    if (options.stripTypes !== undefined) {
      const stripped = options.stripTypes(source);
      if (stripped.ok) {
        made = { code: stripped.code };
      } else {
        const first = stripped.diagnostics[0];
        const where = first?.line === undefined ? '' : ` (line ${first.line}${first.column === undefined ? '' : `, column ${first.column}`})`;
        made = failure('compile', `${first?.message ?? 'the source is no TypeScript this host reads'}${where}`);
      }
    }
    if (compiled.size >= MAX_COMPILED) compiled.clear();
    compiled.set(source, made);
    return made;
  };

  // ask runs one call to its answer, on the engine as it was once it had
  // started.
  const ask = (source: string, inputs: string | undefined): Asked => {
    const made = javascript(source);
    if ('class' in made) return made;
    if (running === undefined || !running.reset(started)) {
      running = new Running(started.module);
      const more = (started.memory.length - running.memory.buffer.byteLength) / 65536;
      if (more > 0) running.memory.grow(more);
      running.reset(started);
    }
    let asked: Asked;
    try {
      running.allow(EVERY_STEP);
      running.call('qjs_set_memory_limit', memoryLimit);
      asked = running.answer(started.call, made.code, inputs, BigInt(budget), memoryLimit);
    } catch (error) {
      asked = running.stopped(error, budget);
    }
    // A host with no type stripper reads JavaScript alone, and the engine
    // names a token and not the language.
    if ('class' in asked && asked.class === 'compile' && options.stripTypes === undefined && asked.message.startsWith('SyntaxError')) {
      return failure('compile', `${asked.message} (this host runs JavaScript: a source with TypeScript's types does not compile)`);
    }
    return asked;
  };

  let closed = false;
  const open = (): void => {
    if (closed) throw new Error('formulas: the evaluator is closed');
  };
  return {
    check(source) {
      open();
      const asked = ask(source, undefined);
      return 'class' in asked ? asked : undefined;
    },
    evaluate(source, inputs) {
      open();
      const asked = ask(source, JSON.stringify(inputs));
      if ('class' in asked) return { ok: false, error: asked };
      const text = asked.gave;
      // A string's length is at most its bytes, so the count is taken only
      // for a text near the limit.
      if (text.length > maxResult || (text.length * 3 > maxResult && new TextEncoder().encode(text).length > maxResult)) {
        return { ok: false, error: failure('result', `the function gave a value longer than ${maxResult} bytes of JSON`) };
      }
      if (nesting(text) > MAX_NESTING) return { ok: false, error: failure('result', `the function gave a value nested more than ${MAX_NESTING} deep`) };
      return { ok: true, value: JSON.parse(text) as Json };
    },
    close() {
      closed = true;
      running = undefined;
    },
  };
}

// nesting is how deep the lists and objects of a JSON text lie in one
// another, 1 for a list of numbers.
function nesting(json: string): number {
  let [depth, deepest, text] = [0, 0, false];
  for (let at = 0; at < json.length; at++) {
    const unit = json.charCodeAt(at);
    if (text) {
      if (unit === 0x5c) at++;
      else if (unit === 0x22) text = false;
    } else if (unit === 0x22) text = true;
    else if (unit === 0x5b || unit === 0x7b) deepest = Math.max(deepest, ++depth);
    else if (unit === 0x5d || unit === 0x7d) depth--;
  }
  return deepest;
}

function failure(kind: FailureClass, message: string): FormulaFailure {
  const characters = message.length > MAX_MESSAGE ? [...message] : [];
  return { class: kind, message: characters.length > MAX_MESSAGE ? `${characters.slice(0, MAX_MESSAGE - 1).join('')}…` : message };
}
