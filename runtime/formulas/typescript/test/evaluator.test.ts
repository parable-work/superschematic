// The evaluator's cases (#1314): what a source computes, and what stops one.
import { afterAll, expect, test } from 'bun:test';
import { readFileSync } from 'node:fs';
import { openFormulaEvaluator, type FormulaEvaluator, type FormulaResult, type Json } from '../dist/node.js';
// The HTTP runtime's type stripper, which a host gives as stripTypes. It
// imports nothing, so the test reads it where it is.
import { stripTypeScriptTypes } from '../../../http/typescript/src/vfs/ts-compiler.ts';

const evaluator: FormulaEvaluator = await openFormulaEvaluator();
afterAll(() => evaluator.close());

interface Case {
  readonly name: string;
  readonly source: string;
  readonly inputs: Record<string, unknown>;
  readonly limits?: { readonly steps?: number; readonly memoryLimitBytes?: number; readonly maxResultBytes?: number };
  readonly value?: unknown;
  readonly error?: { readonly class: string; readonly message: string };
}

// The Rust evaluator (runtime/engine/rust/formulas) runs the same file.
const shared = JSON.parse(readFileSync(new URL('../../../engine/testdata/formulas/sources.json', import.meta.url), 'utf8')) as { readonly cases: readonly Case[] };

const failed = (result: FormulaResult): { class: string; message: string } => {
  if (result.ok) throw new Error(`expected a failure, got ${JSON.stringify(result.value)}`);
  return result.error;
};

test('the shared sources come to what the Rust evaluator gives', async () => {
  expect(shared.cases.length).toBeGreaterThan(80);
  for (const { name, source, inputs, limits, value, error } of shared.cases) {
    const { steps, ...rest } = limits ?? {};
    const one = await openFormulaEvaluator({ ...rest, ...(steps === undefined ? {} : { budget: steps }) });
    const wanted = error === undefined ? { ok: true, value } : { ok: false, error };
    // Text holds a number to the bit and an object's members to their order.
    expect([name, JSON.stringify(one.evaluate(source, inputs as Record<string, Json>))]).toEqual([name, JSON.stringify(wanted)]);
    one.close();
  }
}, 60_000);

test('a source is called with an object of its inputs and gives its value', () => {
  expect(evaluator.evaluate('({ quantity, unitPrice }) => quantity * unitPrice', { quantity: 3, unitPrice: 2.5 })).toEqual({ ok: true, value: 7.5 });
  expect(evaluator.evaluate('function (row) { return { label: row.name.toUpperCase(), tags: [...row.tags].sort() }; }', { name: 'desk', tags: ['b', 'a'] })).toEqual({
    ok: true,
    value: { label: 'DESK', tags: ['a', 'b'] },
  });
  // A comment on the source's last line does not take the wrapper with it.
  expect(evaluator.evaluate('({ a }) => a + 1 // the next one', { a: 1 })).toEqual({ ok: true, value: 2 });
});

test('a function that gives nothing gives null', () => {
  expect(evaluator.evaluate('() => undefined', {})).toEqual({ ok: true, value: null });
  expect(evaluator.evaluate('() => {}', {})).toEqual({ ok: true, value: null });
  expect(evaluator.evaluate('({ a }) => a ?? null', {})).toEqual({ ok: true, value: null });
});

test('a source that does not compile, or is no function, fails the check', () => {
  expect(evaluator.check('({ a }) => a * 2')).toBeUndefined();
  expect(evaluator.check('({ a }) => a *')).toEqual({ class: 'compile', message: expect.stringContaining('SyntaxError') });
  expect(evaluator.check('42')).toEqual({ class: 'compile', message: "the source is a number, and a formula's source is one function of its inputs" });
  expect(evaluator.check('undefined')?.message).toBe("the source is undefined, and a formula's source is one function of its inputs");
  // TypeScript is read only by a host that gives stripTypes.
  expect(evaluator.check('(row: { a: number }): number => row.a')?.class).toBe('compile');
  expect(failed(evaluator.evaluate('({ a }) => a *', { a: 1 })).class).toBe('compile');
});

test('a function that throws fails with what it threw', () => {
  expect(failed(evaluator.evaluate('() => { throw new RangeError("no rate for that region"); }', {}))).toEqual({ class: 'threw', message: 'RangeError: no rate for that region' });
  expect(failed(evaluator.evaluate('({ a }) => a.b.c', {})).class).toBe('threw');
});

test('a function that loops forever stops at its budget, and the next call runs', async () => {
  expect(failed(evaluator.evaluate('() => { for (;;) {} }', {}))).toEqual({ class: 'timeout', message: 'the function ran past its budget of 200000000 steps' });
  const short = await openFormulaEvaluator({ budget: 2_000_000 });
  // A regular expression that backtracks without end is stopped too.
  expect(failed(short.evaluate('({ text }) => /(a+)+b/.test(text)', { text: 'a'.repeat(64) })).class).toBe('timeout');
  // So is a source whose own evaluation loops, before any row.
  expect(short.check('(() => { for (;;) {} })()')?.class).toBe('timeout');
  expect(short.evaluate('({ a }) => a + 1', { a: 1 })).toEqual({ ok: true, value: 2 });
  short.close();
}, 60_000);

test('a function that allocates past the heap limit stops, and the next call runs', async () => {
  const small = await openFormulaEvaluator({ memoryLimitBytes: 8 * 1024 * 1024 });
  try {
    expect(failed(small.evaluate('() => { const kept = []; for (;;) kept.push(new Array(1000).fill("x".repeat(100))); }', {}))).toEqual({
      class: 'memory',
      message: 'the function asked for more memory than its limit',
    });
    expect(failed(small.evaluate('() => "x".repeat(1 << 28).length', {})).class).toBe('memory');
    expect(small.evaluate('({ a }) => a + 1', { a: 1 })).toEqual({ ok: true, value: 2 });
  } finally {
    small.close();
  }
});

test('a function that recurses without end fails, and the next call runs', () => {
  expect(failed(evaluator.evaluate('() => { const again = () => again() + 1; return again(); }', {})).class).toBe('threw');
  expect(evaluator.evaluate('() => 1', {})).toEqual({ ok: true, value: 1 });
});

test('a function reaches no clock, no randomness, no network, no process and no code from text', () => {
  for (const [source, message] of [
    ['() => Date.now()', 'ReferenceError: Date is not defined'],
    ['() => new Date().getTime()', 'ReferenceError: Date is not defined'],
    ['() => performance.now()', 'ReferenceError: performance is not defined'],
    ['() => Math.random()', 'TypeError: not a function'],
    ['() => fetch("https://example.com")', 'ReferenceError: fetch is not defined'],
    ['() => process.env.HOME', 'ReferenceError: process is not defined'],
    ['() => require("node:fs")', 'ReferenceError: require is not defined'],
    ['() => eval("1 + 1")', 'ReferenceError: eval is not defined'],
    ['() => new Function("return 1")()', 'TypeError: a formula builds no code from text'],
    ['() => (() => {}).constructor("return 1")()', 'TypeError: a formula builds no code from text'],
    ['() => (async () => {}).constructor("return 1")()', 'TypeError: a formula builds no code from text'],
    ['() => setTimeout(() => {}, 0)', 'ReferenceError: setTimeout is not defined'],
  ] as const) {
    expect([source, failed(evaluator.evaluate(source, {}))]).toEqual([source, { class: 'threw', message }]);
  }
  // Math is otherwise whole.
  expect(evaluator.evaluate('({ a }) => Math.round(Math.sqrt(a))', { a: 17 })).toEqual({ ok: true, value: 4 });
});

test('a call leaves nothing behind for the next', () => {
  // The global object and every built-in are frozen.
  expect(failed(evaluator.evaluate('() => { globalThis.kept = 1; }', {})).class).toBe('threw');
  expect(failed(evaluator.evaluate('() => { Array.prototype.kept = 1; }', {})).class).toBe('threw');
  expect(failed(evaluator.evaluate('() => { Math.PI = 3; }', {})).class).toBe('threw');
  // A source is evaluated again at each call, so what it closes over starts over.
  const counting = '(() => { let calls = 0; return () => ++calls; })()';
  expect(evaluator.evaluate(counting, {})).toEqual({ ok: true, value: 1 });
  expect(evaluator.evaluate(counting, {})).toEqual({ ok: true, value: 1 });
  // A function may change the inputs it was given: they are its own copy.
  const inputs = { items: [3, 1, 2] };
  expect(evaluator.evaluate('({ items }) => items.sort()', inputs)).toEqual({ ok: true, value: [1, 2, 3] });
  expect(inputs.items).toEqual([3, 1, 2]);
});

test('a value no field holds is a failure', () => {
  for (const [source, message] of [
    ['() => 0 / 0', 'the function gave NaN, which is no number a field holds'],
    ['() => 1 / 0', 'the function gave Infinity, which is no number a field holds'],
    ['() => () => 1', 'the function gave a function, which no field holds'],
    ['() => Symbol("a")', 'the function gave a symbol, which no field holds'],
    ['() => 10n', 'the function gave a bigint, which no field holds'],
    ['async () => 1', 'the function gave a promise: a formula gives its value at once'],
  ] as const) {
    expect([source, failed(evaluator.evaluate(source, {}))]).toEqual([source, { class: 'result', message }]);
  }
});

test('a value longer than the limit is a failure', async () => {
  const small = await openFormulaEvaluator({ maxResultBytes: 64 });
  try {
    expect(small.evaluate('() => "x".repeat(60)', {})).toEqual({ ok: true, value: 'x'.repeat(60) });
    expect(failed(small.evaluate('() => "x".repeat(100)', {}))).toEqual({ class: 'result', message: 'the function gave a value longer than 64 bytes of JSON' });
    // The limit counts bytes: thirty of a three-byte character pass it.
    expect(failed(small.evaluate('() => "\\u20ac".repeat(30)', {})).class).toBe('result');
  } finally {
    small.close();
  }
});

test('with stripTypes a source is TypeScript', async () => {
  const typed = await openFormulaEvaluator({ stripTypes: stripTypeScriptTypes });
  try {
    const source = '({ quantity, unitPrice }: { quantity: number; unitPrice: number }): number => quantity * unitPrice';
    expect(typed.check(source)).toBeUndefined();
    expect(typed.evaluate(source, { quantity: 2, unitPrice: 5 })).toEqual({ ok: true, value: 10 });
    expect(typed.evaluate('(row: Record<string, number>) => (row.a as number) + 1', { a: 1 })).toEqual({ ok: true, value: 2 });
    // What the stripper refuses is the source's failure.
    expect(typed.check('(() => { enum Size { S, M } return () => Size.S; })()')?.class).toBe('compile');
  } finally {
    typed.close();
  }
});

test('the options are held to whole numbers, and a closed evaluator runs nothing', async () => {
  await expect(openFormulaEvaluator({ budget: 0 })).rejects.toThrow('formulas: budget is a whole number of at least 1, not 0');
  await expect(openFormulaEvaluator({ memoryLimitBytes: 1.5 })).rejects.toThrow('formulas: memoryLimitBytes is a whole number of at least 1, not 1.5');
  await expect(openFormulaEvaluator({ memoryLimitBytes: 65 * 1024 * 1024 })).rejects.toThrow('formulas: memoryLimitBytes is at most 67108864, not 68157440');
  const closed = await openFormulaEvaluator();
  closed.close();
  closed.close();
  expect(() => closed.evaluate('() => 1', {})).toThrow('formulas: the evaluator is closed');
});

test('the same source and inputs give the same answer, call after call', () => {
  const source = '({ items }) => items.map(item => item.price * item.count).reduce((sum, next) => sum + next, 0)';
  const inputs = { items: [{ price: 1.1, count: 3 }, { price: 2.2, count: 7 }] };
  const first = evaluator.evaluate(source, inputs);
  for (let i = 0; i < 200; i++) expect(evaluator.evaluate(source, inputs)).toEqual(first);
});
