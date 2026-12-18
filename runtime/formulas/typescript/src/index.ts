// @superschematic/formulas runs the source of a Formulas field (#1314): one
// JavaScript or TypeScript function of an object of its inputs. The
// behaviors' core runs no function; it lists a row's stale fields with
// their inputs (pending) and takes the values back (settle). A field that
// gives its source in place of a function's name is computed here, by a
// host that has this evaluator.
//
// The source runs in QuickJS built to WebAssembly (quickjs-wasi), with no
// authority of the host's: no clock (Date and performance are absent), no
// randomness (Math.random is absent), no network, no file and no process,
// no code built from text (eval and the Function constructors are absent),
// and every built-in frozen, so a call leaves nothing behind for the next.
// A call may spend a budget of the engine's interrupt checks and a heap of
// a set size; past either it stops, and what it stopped at is the field's
// error. The same source and inputs give the same answer on every host.
//
// This entry imports quickjs-wasi alone, so it bundles for Workers. It
// takes the engine's module from its caller; ./node reads the one the
// dependency ships.

import { Intrinsics, JSException, QuickJS, type JSValueHandle } from 'quickjs-wasi';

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
 * (compile), the function threw (threw), it ran past its budget (timeout),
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
  /** The engine: quickjs-wasi's quickjs.wasm, as bytes or compiled. ./node reads it from the dependency; a Worker imports it. */
  readonly wasm: BufferSource | WebAssembly.Module;
  /** Reads TypeScript sources: see StripTypes. */
  readonly stripTypes?: StripTypes;
  /**
   * The interrupt checks one call may spend, each some thousands of the
   * engine's operations: 1000 when absent, about a tenth of a second on a
   * laptop. A count and no clock, so a source stops at the same place on
   * every host.
   */
  readonly budget?: number;
  /** The heap the engine may hold, in bytes: 32 MiB when absent. */
  readonly memoryLimitBytes?: number;
  /** The longest value a call may give, as JSON text, in bytes: 1 MiB when absent. */
  readonly maxResultBytes?: number;
}

export const DEFAULT_BUDGET = 1000;
export const DEFAULT_MEMORY_LIMIT_BYTES = 32 * 1024 * 1024;
export const DEFAULT_MAX_RESULT_BYTES = 1024 * 1024;

// The longest message a failure carries: what settle's errors take.
const MAX_MESSAGE = 2000;
// The engine's stack, as pi-codemode's inline sandbox sets it.
const MAX_STACK_BYTES = 256 * 1024;
// How many sources' JavaScript is kept.
const MAX_COMPILED = 256;

// Run once in a new engine, before any source. It takes away what would let
// a source build code from text or read anything but its inputs, freezes
// every object reachable from the global object, so a source can keep
// nothing between calls, and gives back the function that calls a source's
// function: it answers "v" and the value's JSON, or "r" and why the value
// is none a field holds.
const PRELUDE = `(() => {
  "use strict";
  const call = (fn, json) => {
    const value = fn(JSON.parse(json));
    if (value === undefined || value === null) return "vnull";
    const kind = typeof value;
    if (kind === "number" && !Number.isFinite(value)) return "rthe function gave " + String(value) + ", which is no number a field holds";
    if (kind === "function" || kind === "symbol" || kind === "bigint") return "rthe function gave a " + kind + ", which no field holds";
    if (kind === "object" && typeof value.then === "function") return "rthe function gave a promise: a formula gives its value at once";
    const text = JSON.stringify(value);
    if (text === undefined) return "rthe function gave a value JSON does not write";
    return "v" + text;
  };
  const none = function () { throw new TypeError("a formula builds no code from text"); };
  for (const fn of [function () {}, async function () {}, function* () {}, async function* () {}]) {
    Object.defineProperty(Object.getPrototypeOf(fn), "constructor", { value: none });
  }
  globalThis.Function = none;
  delete globalThis.eval;
  delete globalThis.queueMicrotask;
  delete Math.random;
  const seen = new Set();
  const harden = (value) => {
    if ((typeof value !== "object" && typeof value !== "function") || value === null || seen.has(value)) return;
    seen.add(value);
    Object.freeze(value);
    harden(Object.getPrototypeOf(value));
    for (const key of Reflect.ownKeys(value)) {
      const property = Object.getOwnPropertyDescriptor(value, key);
      if ("value" in property) harden(property.value);
      else { harden(property.get); harden(property.set); }
    }
  };
  harden(globalThis);
  harden(call);
  return call;
})()`;

/**
 * Builds an evaluator over the engine given. It is ready when the promise
 * resolves; every call after that is synchronous, so a host runs it inside
 * its own transaction.
 */
export async function createFormulaEvaluator(options: EvaluatorOptions): Promise<FormulaEvaluator> {
  const budget = options.budget ?? DEFAULT_BUDGET;
  const maxResult = options.maxResultBytes ?? DEFAULT_MAX_RESULT_BYTES;
  for (const [name, value] of [['budget', budget], ['memoryLimitBytes', options.memoryLimitBytes ?? DEFAULT_MEMORY_LIMIT_BYTES], ['maxResultBytes', maxResult]] as const) {
    if (!Number.isSafeInteger(value) || value < 1) {
      throw new TypeError(`formulas: ${name} is a whole number of at least 1, not ${String(value)}`);
    }
  }
  let polls = 0;
  const vm = await QuickJS.create({
    wasm: options.wasm,
    memoryLimit: options.memoryLimitBytes ?? DEFAULT_MEMORY_LIMIT_BYTES,
    maxStackSize: MAX_STACK_BYTES,
    interruptHandler: () => ++polls > budget,
    // No Date and no performance.now: a formula reads no clock. eval stays
    // an intrinsic, since the engine loads a source through it; the
    // prelude takes the global away.
    intrinsics: Intrinsics.ALL & ~Intrinsics.DATE & ~Intrinsics.PERFORMANCE & ~Intrinsics.WEAK_REF,
    // What the engine itself asks its host: a clock that stands still, a
    // random source that gives zeros, and output that goes nowhere.
    wasi: memory => ({
      clock_time_get(_clock: number, _precision: bigint, result: number): number {
        new DataView(memory.buffer).setBigUint64(result, 0n, true);
        return 0;
      },
      random_get(at: number, length: number): number {
        new Uint8Array(memory.buffer, at, length).fill(0);
        return 0;
      },
      fd_write(_fd: number, _iovs: number, _count: number, written: number): number {
        new DataView(memory.buffer).setUint32(written, 0, true);
        return 0;
      },
    }),
  });
  let call: JSValueHandle;
  try {
    call = vm.evalCode(PRELUDE, 'prelude.js');
  } catch (error) {
    vm.dispose();
    throw error;
  }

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

  // thrown names what a source stopped at. The engine's interrupt and its
  // out-of-memory error are no error a source can catch.
  const thrown = (error: unknown, compiling: boolean): FormulaFailure => {
    if (!(error instanceof JSException)) throw error;
    const [name, message] = [error.name, error.message];
    error.dispose();
    if (polls > budget) {
      vm.runGC();
      return failure('timeout', `the function ran past its budget of ${budget} interrupt checks`);
    }
    if (name === 'InternalError' && message === 'out of memory') {
      vm.runGC();
      return failure('memory', 'the function asked for more memory than its limit');
    }
    return failure(compiling ? 'compile' : 'threw', `${name}: ${message}`);
  };

  // load evaluates a source to its function, under the budget.
  const load = (source: string): JSValueHandle | FormulaFailure => {
    const made = javascript(source);
    if ('class' in made) return made;
    polls = 0;
    let loaded: JSValueHandle;
    try {
      // The line break keeps a source's last comment from taking the
      // closing parenthesis with it.
      loaded = vm.evalCode(`"use strict";(${made.code}\n)`, 'formula.js');
    } catch (error) {
      return thrown(error, true);
    }
    if (loaded.typeof !== 'function') {
      const kind = loaded.typeof;
      loaded.dispose();
      return failure('compile', `the source is ${kind === 'undefined' ? 'undefined' : `a ${kind}`}, and a formula's source is one function of its inputs`);
    }
    return loaded;
  };

  let closed = false;
  const open = (): void => {
    if (closed) throw new Error('formulas: the evaluator is closed');
  };
  return {
    check(source) {
      open();
      const loaded = load(source);
      if ('class' in loaded) return loaded;
      loaded.dispose();
      return undefined;
    },
    evaluate(source, inputs) {
      open();
      const loaded = load(source);
      if ('class' in loaded) return { ok: false, error: loaded };
      const given = vm.newString(JSON.stringify(inputs));
      let answer: string;
      try {
        polls = 0;
        const answered = vm.callFunction(call, vm.undefined, loaded, given);
        answer = String(vm.dump(answered));
        answered.dispose();
      } catch (error) {
        return { ok: false, error: thrown(error, false) };
      } finally {
        given.dispose();
        loaded.dispose();
      }
      if (answer.startsWith('r')) return { ok: false, error: failure('result', answer.slice(1)) };
      const text = answer.slice(1);
      // A string's length is at most its bytes, so the count is taken only
      // for a text near the limit.
      if (text.length > maxResult || (text.length * 3 > maxResult && new TextEncoder().encode(text).length > maxResult)) {
        return { ok: false, error: failure('result', `the function gave a value longer than ${maxResult} bytes of JSON`) };
      }
      return { ok: true, value: JSON.parse(text) as Json };
    },
    close() {
      if (closed) return;
      closed = true;
      call.dispose();
      vm.dispose();
    },
  };
}

function failure(kind: FailureClass, message: string): FormulaFailure {
  return { class: kind, message: message.length > MAX_MESSAGE ? `${message.slice(0, MAX_MESSAGE - 1)}…` : message };
}
