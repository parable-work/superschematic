// The standalone bundle of fixture-formulas-api under Node (harness.mjs),
// whose database's formulas give their source (#1314): the bundle reads the
// formula evaluator's engine, a WebAssembly module, beside itself as it is
// imported, and its evaluator runs a source, a TypeScript one too. On
// Postgres, a create and an update through the API's routes answer with the
// values the sources compute.

import assert from 'node:assert/strict';
import { dsn, listsTheManifest, load, serve, withSchema } from './harness.mjs';

const loaded = await load();
const { artifacts, bundle } = loaded;
assert.deepEqual(
  artifacts.assets.map(asset => asset.file),
  ['superscalar_wasm_bg.wasm', 'superschematic_formulas_quickjs.wasm', 'superschematic_rules_wasm.wasm'],
);
const evaluator = await bundle.formulas.openFormulaEvaluator();
assert.deepEqual(evaluator.evaluate('({ a, b }: { a: number; b: number }): number => a * b', { a: 6, b: 7 }), { ok: true, value: 42 });
console.log('ok: the evaluator ran a TypeScript source');

const schema = `standalone_formulas_${process.hrtime.bigint()}`;
const served = await serve(loaded, {}, schema, undefined, { formulas: evaluator, formulasCaller: { subject: 'fixture-formulas-api/Formulas' } });
await listsTheManifest(loaded, served, 'ada');

await withSchema(loaded, served, schema, async () => {
  const computed = ({ status, body }) => {
    assert.equal(status, 200, JSON.stringify(body));
    const { id, subtotal, total, halved, discount } = body.data;
    return { id, values: { subtotal, total, halved, discount } };
  };
  // ada holds no permission: the host settles as the API.
  const { id, values } = computed(await served.call('POST', '/api/lines', { label: 'tea', quantity: 2, unitPrice: 10, taxRate: 0.5 }, 'ada'));
  assert.deepEqual(values, { subtotal: 20, total: 30, halved: 1, discount: null });
  assert.deepEqual(computed(await served.call('PATCH', `/api/lines/${id}`, { quantity: 3 }, 'ada')).values, { subtotal: 30, total: 45, halved: 1.5, discount: null });
  console.log('ok: a create and an update answered the computed values on Postgres');
});
console.log(`ok: node ${process.versions.node}${dsn ? ' on Postgres' : ''}`);
