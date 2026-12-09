// The standalone bundle of fixture-approvals-api under Node (harness.mjs),
// whose database's tables compose behaviors: the bundle reads the
// behaviors' core, a WebAssembly module, beside itself as it is imported,
// and its repositories run on it. The MCP endpoint lists the manifest's
// tools; on Postgres, a create and an update run through the core, which
// refuses a field that only moves one way, and a behavior's operation is
// called as the manifest binds its tool.

import assert from 'node:assert/strict';
import { dsn, listsTheManifest, load, requestOf, serve, withSchema } from './harness.mjs';

const loaded = await load();
const { artifacts, manifest } = loaded;
assert.deepEqual(
  artifacts.assets.map(asset => asset.file),
  ['superscalar_wasm_bg.wasm', 'superschematic_rules_wasm.wasm'],
);
const schema = `standalone_approvals_${process.hrtime.bigint()}`;

const ALICE = '00000000-0000-4000-8000-0000000000a1';
const BOB = '00000000-0000-4000-8000-0000000000b2';
const CAROL = '00000000-0000-4000-8000-0000000000c3';

let orm;
// reassignTask sets who reviews a task and who owns it; no case calls it.
const implementations = {
  taskAdmin: { reassignTask: async args => orm.task.updateOne(args.id, args.input) },
};
const served = await serve(loaded, implementations, schema);
orm = served.orm;
const { call } = served;

await listsTheManifest(loaded, served, ALICE);

await withSchema(loaded, served, schema, async () => {
  // A create through the core, which starts the task's workflow.
  const task = await orm.withUser(ALICE).task.createOne({ title: 'Launch', owner: BOB, reviewer: CAROL, plan: 'First plan', urgent: false, attempts: 0 });
  assert.equal(task.status, 'planned');
  // Constants: urgent only turns true.
  const asBob = orm.withBehaviorCaller({ subject: task.owner, permissions: [] });
  assert.equal((await asBob.task.updateOne(task.id, { urgent: true })).urgent, true);
  await assert.rejects(asBob.task.updateOne(task.id, { urgent: false }), error => {
    assert.equal(error.refusal?.status, 409);
    assert.equal(error.refusal?.details?.vetoCode, 'one_way');
    return true;
  });
  // The workflow's transition, called as the manifest binds its tool.
  const tool = manifest.tools.find(candidate => candidate.name === 'task_status_transition');
  const request = requestOf(tool, { id: task.id, to: 'working' });
  assert.equal(request.method, 'POST');
  assert.equal(request.path, `/api/task/${task.id}/status/transition`);
  const moved = await call(request.method, request.path, request.body, task.owner);
  assert.equal(moved.status, 200, JSON.stringify(moved.body));
  assert.deepEqual(moved.body.data, { from: 'planned', to: 'working' });
  console.log('ok: ran the behaviors through the core on Postgres');
});
console.log(`ok: node ${process.versions.node}${dsn ? ' on Postgres' : ''}`);
