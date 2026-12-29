// The formula evaluator under workerd (#1314): @superschematic/formulas'
// ./workerd entry takes its engine from the module the Worker carries beside
// its bundle, as a generated Worker does, with no bytes compiled and no file
// read. Its test handler runs the cases the Bun and the Rust evaluators run
// (runtime/engine/testdata/formulas/sources.json), so a source gives on
// Workers the value, or the error, it gives everywhere: one that loops, one
// that asks for more heap than its limit and one that reaches for the clock,
// randomness, the network or the process, which the Worker around it has,
// among them.
import { openFormulaEvaluator, type FormulaResult, type Json } from '../../../../../../formulas/typescript/dist/workerd.js';
import { stripTypeScriptTypes } from '../../../../dist/formulas.js';
import shared from '../../../../../../engine/testdata/formulas/sources.json';

interface Case {
  readonly name: string;
  readonly source: string;
  readonly inputs: Record<string, Json>;
  readonly limits?: { readonly steps?: number; readonly memoryLimitBytes?: number; readonly maxResultBytes?: number };
  readonly value?: Json;
  readonly error?: { readonly class: string; readonly message: string };
}

function same(what: string, got: unknown, want: unknown): void {
  // Text holds a number to the bit and an object's members to their order.
  if (JSON.stringify(got) !== JSON.stringify(want)) throw new Error(`${what}: ${JSON.stringify(got)}, want ${JSON.stringify(want)}`);
}

export default {
  async test(): Promise<void> {
    const cases = shared.cases as unknown as readonly Case[];
    if (cases.length <= 80) throw new Error(`the shared file holds ${cases.length} cases`);
    // One evaluator serves the isolate, whatever a call before did to it; a
    // case with limits of its own has one of its own.
    const kept = await openFormulaEvaluator();
    for (const { name, source, inputs, limits, value, error } of cases) {
      const want = (error === undefined ? { ok: true, value } : { ok: false, error }) as FormulaResult;
      if (limits === undefined) {
        same(name, kept.evaluate(source, inputs), want);
        continue;
      }
      const { steps, ...rest } = limits;
      const one = await openFormulaEvaluator({ ...rest, ...(steps === undefined ? {} : { budget: steps }) });
      same(name, one.evaluate(source, inputs), want);
      one.close();
    }
    kept.close();

    // With the HTTP runtime's stripper, as a generated server opens it, a
    // source is TypeScript.
    const typed = await openFormulaEvaluator({ stripTypes: stripTypeScriptTypes });
    same(
      'a TypeScript source',
      typed.evaluate('({ subtotal, taxRate }: { subtotal: number; taxRate?: number }): number => subtotal * (1 + (taxRate ?? 0))', { subtotal: 20, taxRate: 0.5 }),
      { ok: true, value: 30 },
    );
    typed.close();
  },
};
