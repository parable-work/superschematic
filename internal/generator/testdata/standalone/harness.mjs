// What the standalone bundle's Node scripts share (tracker.mjs,
// approvals.mjs, graph.mjs, formulas.mjs). Each is run under Node, never Bun, with the directory
// that holds the artifacts `bun bundle.ts` wrote, copied out of the
// directory they were built in:
//
//   node <script>.mjs <dir>
//
// load imports bundle.mjs with a dynamic import() and checks it against
// artifacts.json; serve builds the API's router from the bundle's own
// exports and answers requests through it; listsTheManifest checks that
// the MCP endpoint's tools/list is the tools mcp-manifest.json lists.
// With DATABASE_URL and CREATE_SQL set, withSchema runs a scenario over
// the bundle's repositories on Postgres, in a schema of its own.

import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { join, resolve } from 'node:path';
import { pathToFileURL } from 'node:url';

/** The Postgres the scenarios run on, when the test names one. */
export const dsn = process.env.DATABASE_URL;

/** The bundle, as a dynamic import() of it gives it, with the documents beside it. */
export async function load() {
  const dir = resolve(process.argv[2] ?? '');
  if (process.versions.bun !== undefined) throw new Error('the script runs under Node, and this is Bun');
  if (Number(process.versions.node.split('.')[0]) < 24) throw new Error(`the bundle needs Node 24 or later, and this is ${process.versions.node}`);
  const artifacts = JSON.parse(readFileSync(join(dir, 'artifacts.json'), 'utf8'));
  const manifest = JSON.parse(readFileSync(join(dir, artifacts.manifest.file), 'utf8'));
  const openapi = JSON.parse(readFileSync(join(dir, artifacts.openapi.file), 'utf8'));
  const bundle = await import(pathToFileURL(join(dir, artifacts.bundle.file)).href);
  // The bundle exports what artifacts.json says it does: the API's
  // package, and the namespaces beside it.
  assert.deepEqual(Object.keys(bundle).sort(), artifacts.bundle.exports);
  assert.equal(typeof bundle.buildRouter, 'function');
  assert.equal(typeof bundle.operationSpecs, 'object');
  assert.equal(typeof bundle.orm.createOrm, 'function');
  assert.equal(typeof bundle.runtime.createLogger, 'function');
  assert.equal(typeof bundle.hono.errorHandler, 'function');
  assert.equal(typeof bundle.postgres.connectPostgres, 'function');
  assert.equal(typeof bundle.worker.runWorkers, 'function');
  return { dir, artifacts, manifest, openapi, bundle };
}

/** Establishes the subject and the permissions a bearer credential names, `<subject>[:<permission>,...]`. */
export const authenticate = Object.assign(
  async ctx => {
    const header = ctx.headers.get('authorization');
    if (!header?.startsWith('Bearer ')) return null;
    const [subject, permissions = ''] = header.slice('Bearer '.length).split(':');
    return { subject, permissions: permissions === '' ? [] : permissions.split(',') };
  },
  { readsAuthorization: true },
);

/**
 * The API's router over the bundle's repositories, on a pool the bundle's
 * Postgres entry opens. A pool connects when it is first used, so without
 * a database the routes that read none are served all the same. ormOptions
 * are what the repositories open with.
 */
export async function serve({ bundle, manifest }, implementations, schema, options = () => ({}), ormOptions = {}) {
  const pool = await bundle.postgres.connectPostgres(
    { url: dsn ?? 'postgres://nobody@127.0.0.1:9/none' },
    { pool: { max: 2, ...(dsn ? { options: `-c search_path=${schema},public` } : {}) }, onIdleError: () => {} },
  );
  const orm = bundle.orm.createOrm(pool, ormOptions);
  // options adds what the router of this API takes beside its repositories.
  const app = bundle.buildRouter(implementations, { authenticate, orm, ...options(pool) });

  async function send(method, path, body, authorization) {
    return app.fetch(
      new Request(`http://standalone.test${path}`, {
        method,
        headers: {
          ...(authorization ? { authorization: `Bearer ${authorization}` } : {}),
          ...(body !== undefined ? { 'content-type': 'application/json' } : {}),
          accept: 'application/json, text/event-stream',
        },
        ...(body !== undefined ? { body: JSON.stringify(body) } : {}),
      }),
    );
  }
  /** A request to the router as the caller the credential names, or none. */
  async function call(method, path, body, authorization) {
    const response = await send(method, path, body, authorization);
    return { status: response.status, body: await response.json() };
  }
  /** A message to the MCP endpoint, which answers it as one server-sent event. */
  async function mcp(method, params, authorization) {
    const response = await send('POST', manifest.endpoint.path, { jsonrpc: '2.0', id: 1, method, ...(params ? { params } : {}) }, authorization);
    const text = await response.text();
    assert.equal(response.status, 200, text);
    const prefix = 'event: message\ndata: ';
    const answer = JSON.parse(text.startsWith(prefix) ? text.slice(prefix.length) : text);
    assert.equal(answer.error, undefined, text);
    return answer.result;
  }
  return { pool, orm, app, call, mcp };
}

/**
 * Checks the MCP endpoint against the manifest: as a caller that holds
 * every permission a tool's route requires, tools/list answers the
 * manifest's tools, each with its title, description, annotations and
 * argument schema.
 */
export async function listsTheManifest({ manifest }, { mcp }, subject) {
  assert.equal(manifest.endpoint.served, true);
  const permissions = [...new Set(manifest.tools.flatMap(tool => tool.operation.requiredPermissions))].sort();
  const listed = (await mcp('tools/list', undefined, `${subject}:${permissions.join(',')}`)).tools;
  assert.deepEqual(
    listed.map(tool => tool.name),
    manifest.tools.map(tool => tool.name),
  );
  for (const [index, tool] of manifest.tools.entries()) {
    const answer = listed[index];
    assert.equal(answer.title, tool.title);
    assert.equal(answer.description, tool.description);
    assert.deepEqual(answer.annotations, tool.annotations);
    // The endpoint adds the key argument of an @idempotent operation and
    // the token argument of a tool that confirms to the schema it lists.
    if (tool.idempotency?.argument === undefined && !tool.confirmation.required) {
      assert.deepEqual(answer.inputSchema, tool.inputSchema, tool.name);
    }
  }
  console.log(`ok: tools/list answers the manifest's ${listed.length} tools`);
}

/**
 * The request of a call of tool with args, as the manifest binds it: each
 * argument where the tool's operation says it goes in its route's request.
 * It is what a gateway that serves the manifest's tools sends the router.
 */
export function requestOf(tool, args) {
  let path = tool.operation.path;
  const query = new URLSearchParams();
  const body = {};
  let hasBody = false;
  for (const argument of tool.operation.arguments) {
    if (!(argument.key in args)) continue;
    const value = args[argument.key];
    if (argument.in === 'path') {
      path = path.replace(`{${argument.name}}`, encodeURIComponent(String(value)));
    } else if (argument.in === 'query') {
      query.set(argument.name, String(value));
    } else if (argument.in === 'body') {
      body[argument.name] = value;
      hasBody = true;
    } else {
      throw new Error(`${tool.name}: argument ${argument.key} goes in ${argument.in}`);
    }
  }
  return { method: tool.operation.method, path: query.size > 0 ? `${path}?${query}` : path, body: hasBody ? body : undefined };
}

/** Runs scenario on Postgres in schema, created from CREATE_SQL and dropped after; closes the pool either way. */
export async function withSchema({ bundle }, { pool }, schema, scenario) {
  if (!dsn) {
    await pool.end();
    return;
  }
  const admin = await bundle.postgres.connectPostgres({ url: dsn }, { pool: { max: 1 } });
  await admin.query(`CREATE SCHEMA ${schema}`);
  try {
    await pool.query(readFileSync(process.env.CREATE_SQL, 'utf8'));
    await scenario();
  } finally {
    await pool.end();
    await admin.query(`DROP SCHEMA IF EXISTS ${schema} CASCADE`);
    await admin.end();
  }
}
