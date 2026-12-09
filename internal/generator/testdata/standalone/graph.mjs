// The standalone bundle of fixture-graph-api under Node (harness.mjs),
// whose database declares a version graph: the bundle reads the version
// graph's core, a WebAssembly module, beside itself as it is imported, and
// a graph's facade, built from the bundle's own exports, runs on it. The
// MCP endpoint lists the manifest's tools; on Postgres, a branch and a
// save of a recipe are called as the manifest binds their tools.

import assert from 'node:assert/strict';
import { dsn, listsTheManifest, load, requestOf, serve, withSchema } from './harness.mjs';

const loaded = await load();
const { artifacts, bundle, manifest } = loaded;
assert.ok(
  artifacts.assets.some(asset => asset.file === 'superschematic_versiongraph.wasm'),
  JSON.stringify(artifacts.assets),
);
const schema = `standalone_graph_${process.hrtime.bigint()}`;

const ANN = '00000000-0000-4000-8000-0000000000a1';
const WRITER = `${ANN}:recipes.write`;

let orm;
let graph;
const implementations = {
  recipe: { getRecipe: async args => orm.recipe.getOne(args.id) },
};
const served = await serve(loaded, implementations, schema, pool => {
  // The facade a host's entrypoint builds: the graph over a client of the
  // database's pool.
  graph = new bundle.graphs.RecipeGraph(bundle.versiongraph.pgPool(pool));
  return { graphs: { recipe: graph } };
});
orm = served.orm;
const { call, pool } = served;

// The core makes order keys, and reads no database to.
const ranks = await graph.orderKeys(null, null, 3);
assert.equal(ranks.length, 3);
assert.deepEqual([...ranks].sort(), ranks);
console.log('ok: the version graph core made order keys');

await listsTheManifest(loaded, served, ANN);

/** A call of the tool name with args, as the manifest binds it, as the writer. */
async function tool(name, args) {
  const request = requestOf(
    manifest.tools.find(candidate => candidate.name === name),
    args,
  );
  const answer = await call(request.method, request.path, request.body, WRITER);
  assert.equal(answer.status, 200, `${name}: ${JSON.stringify(answer.body)}`);
  return answer.body.data;
}

await withSchema(loaded, served, schema, async () => {
  const recipe = (await bundle.orm.createOrm(pool, ANN).recipe.createOne({ title: 'Soup' })).id;
  // A branch makes the recipe's primary line and a change set of it.
  const draft = await tool('recipe_branch', { id: recipe, name: 'draft' });
  assert.equal(draft.name, 'draft');
  assert.equal(draft.sealed, false);
  // A save writes rows with the core's order keys.
  const saved = await tool('recipe_save', {
    id: recipe,
    ref: draft.id,
    version: draft.version,
    edits: { part: { upsert: [{ rank: ranks[0], heading: 'Intro' }, { rank: ranks[1], heading: 'Method' }] } },
  });
  assert.deepEqual(
    saved.saved.part.map(part => part.heading),
    ['Intro', 'Method'],
  );
  console.log('ok: ran the version graph on Postgres');
});
console.log(`ok: node ${process.versions.node}${dsn ? ' on Postgres' : ''}`);
