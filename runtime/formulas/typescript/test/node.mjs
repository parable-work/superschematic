// Under Node: the ./node entry reads the engine the dependency ships and
// runs a source. The cases run under Bun (test/*.test.ts); this checks that
// the package loads and runs in Node.
import assert from "node:assert/strict";

const { openFormulaEvaluator } = await import("../dist/node.js");
const evaluator = await openFormulaEvaluator();
assert.deepEqual(evaluator.evaluate("({ quantity, unitPrice }) => quantity * unitPrice", { quantity: 3, unitPrice: 2 }), { ok: true, value: 6 });
assert.equal(evaluator.evaluate("() => { for (;;) {} }", {}).error.class, "timeout");
assert.equal(evaluator.evaluate("() => Date.now()", {}).error.message, "ReferenceError: Date is not defined");
evaluator.close();
console.log("node: @superschematic/formulas loads and runs a source");
