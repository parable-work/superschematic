// The standalone bundle of fixture-tracker-api under Node (harness.mjs):
// a declared route the implementation writes, behind its guard; the
// OpenAPI document the router serves; the MCP endpoint, whose tools are
// the manifest's; and, on Postgres, table operations over the bundle's
// repositories and a tool's call through the route the manifest binds it
// to.

import assert from 'node:assert/strict';
import { dsn, listsTheManifest, load, serve, withSchema } from './harness.mjs';

const loaded = await load();
const { manifest, openapi } = loaded;
const schema = `standalone_tracker_${process.hrtime.bigint()}`;

const SAM = '00000000-0000-4000-8000-0000000000a1';
const summarized = [];
const implementations = {
  teams: {
    summarizeTeam: async args => {
      summarized.push(args.id);
      return { teamId: args.id, openIssues: 3 };
    },
  },
};
const served = await serve(loaded, implementations, schema);
const { call, mcp } = served;

// A declared route, which the implementation writes, behind its guard.
const team = '00000000-0000-4000-8000-0000000000b1';
const summary = await call('GET', `/api/teams/${team}/summary`, undefined, SAM);
assert.equal(summary.status, 200, JSON.stringify(summary.body));
assert.equal(summary.body.data.openIssues, 3);
assert.equal(summarized.length, 1);
assert.equal((await call('GET', `/api/teams/${team}/summary`)).status, 401);
assert.equal(summarized.length, 1);
console.log('ok: served GET /api/teams/{id}/summary');

// The document the router serves is openapi.json's, with the running
// service's version and server in place of the build's placeholders.
const document = await call('GET', '/api/openapi.json');
assert.equal(document.status, 200);
assert.deepEqual(document.body.paths, openapi.paths);
assert.deepEqual(document.body.components, openapi.components);
assert.equal(openapi.info.version, '__OPENAPI_VERSION__');
console.log('ok: served the OpenAPI document of openapi.json');

await listsTheManifest(loaded, served, SAM);

await withSchema(loaded, served, schema, async () => {
  const writer = `${SAM}:teams.write`;
  const created = await call('POST', '/api/teams', { key: 'core', name: 'Core' }, writer);
  assert.equal(created.status, 200, JSON.stringify(created.body));
  const id = created.body.data.id;
  const read = await call('GET', `/api/teams/${id}`, undefined, SAM);
  assert.equal(read.status, 200, JSON.stringify(read.body));
  assert.equal(read.body.data.key, 'core');
  // A tool's call runs through the route the manifest binds it to.
  const tool = manifest.tools.find(candidate => candidate.name === 'get_team');
  assert.equal(tool.operation.method, 'GET');
  assert.equal(tool.operation.path, '/api/teams/{id}');
  assert.deepEqual(tool.operation.arguments, [{ in: 'path', key: 'id', name: 'id' }]);
  const result = await mcp('tools/call', { name: 'get_team', arguments: { id } }, SAM);
  assert.notEqual(result.isError, true, JSON.stringify(result));
  assert.ok(JSON.stringify(result).includes('core'), JSON.stringify(result));
  console.log('ok: served table operations and a tool call on Postgres');
});
console.log(`ok: node ${process.versions.node}${dsn ? ' on Postgres' : ''}`);
