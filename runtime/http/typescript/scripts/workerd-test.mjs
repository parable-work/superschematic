// The workerd harness (D64, section 18.13 of docs/stack-model.md): runs the
// fixtures under test/workerd/fixtures with the workerd binary, which
// test/workerd's lockfile pins, apart from the runtime's own dependencies.
// For each fixture it:
//   1. bundles each of its .ts files as a Worker's bundle.ts bundles one,
//      `bun build --target=browser --conditions=workerd`, with superscalar's
//      WebAssembly module, cloudflare:workers and node:async_hooks, which
//      the nodejs_als flag gives, kept external (as node:*, since Bun
//      swaps a node: module named alone for an empty one), into
//      test/workerd/out/<fixture>/, beside superscalar's module and the
//      fixture's .js files;
//   2. writes its config.capnp there, with a fresh Ed25519 key pair for
//      each of the edge's two key slots in place of $CALLER_KEY_PEM (its
//      PKCS#8 PEM) and $CALLER_PUBLIC_PEM (its SubjectPublicKeyInfo PEM),
//      and of $CALLER_KEY_B_PEM and $CALLER_PUBLIC_B_PEM, as the generic
//      connector's key nodes give them (D63, section 9.2);
//   3. runs `workerd test` on it, which runs each Worker's test handler.
// A fixture with an expected-failure.txt passes when workerd fails and
// prints that text. The fixtures import the runtime's dist/, so run it
// after `bun run build`.
import { spawnSync } from 'node:child_process';
import { generateKeyPairSync } from 'node:crypto';
import { copyFileSync, cpSync, existsSync, mkdirSync, readFileSync, readdirSync, rmSync, writeFileSync } from 'node:fs';
import { dirname, join } from 'node:path';
import { fileURLToPath } from 'node:url';

const root = join(dirname(fileURLToPath(import.meta.url)), '..');
const harness = join(root, 'test', 'workerd');
const fixtures = join(harness, 'fixtures');
const workerd = join(harness, 'node_modules', '.bin', 'workerd');
const SUPERSCALAR_WASM = 'superscalar_wasm_bg.wasm';

function run(command, args, options = {}) {
  const done = spawnSync(command, args, { encoding: 'utf8', ...options });
  if (done.error) throw done.error;
  return done;
}

function must(command, args, options) {
  const done = run(command, args, options);
  if (done.status !== 0) {
    process.stderr.write(done.stdout + done.stderr);
    throw new Error(`${command} ${args.join(' ')} exited ${done.status}`);
  }
  return done;
}

for (const name of ['index', 'workers', 'd1', 'r2', 'workers-telemetry']) {
  if (!existsSync(join(root, 'dist', `${name}.js`))) throw new Error(`workerd-test: dist/${name}.js is missing; run bun run build first`);
}
must('bun', ['install', '--frozen-lockfile'], { cwd: harness });

/** A string as a Cap'n Proto text literal's contents. */
function capnpText(value) {
  return value.replace(/\\/gu, '\\\\').replace(/"/gu, '\\"').replace(/\n/gu, '\\n');
}

// The edge's two rotating key slots (section 9.2), a's and b's.
const slotA = generateKeyPairSync('ed25519');
const slotB = generateKeyPairSync('ed25519');
const placeholders = {
  $CALLER_KEY_B_PEM: capnpText(slotB.privateKey.export({ type: 'pkcs8', format: 'pem' })),
  $CALLER_PUBLIC_B_PEM: capnpText(slotB.publicKey.export({ type: 'spki', format: 'pem' })),
  $CALLER_KEY_PEM: capnpText(slotA.privateKey.export({ type: 'pkcs8', format: 'pem' })),
  $CALLER_PUBLIC_PEM: capnpText(slotA.publicKey.export({ type: 'spki', format: 'pem' })),
};

const superscalarWasm = join(root, 'node_modules', 'superscalar', 'dist', 'workerd', SUPERSCALAR_WASM);
const RULES_WASM = 'superschematic_rules_wasm.wasm';
const rulesWasm = join(root, '..', '..', 'rules', 'typescript', 'dist', RULES_WASM);
const RULES_HANDLER_WASM = 'superschematic_rules_handler_wasm.wasm';
const rulesHandlerWasm = join(root, '..', '..', 'rules-handler', 'typescript', 'dist', RULES_HANDLER_WASM);
const FORMULAS_WASM = 'superschematic_formulas_quickjs.wasm';
const formulasWasm = join(root, '..', '..', 'formulas', 'typescript', 'dist', FORMULAS_WASM);
let failed = false;
for (const fixture of readdirSync(fixtures).sort()) {
  const source = join(fixtures, fixture);
  const out = join(harness, 'out', fixture);
  rmSync(out, { recursive: true, force: true });
  mkdirSync(out, { recursive: true });
  for (const file of readdirSync(source)) {
    if (file.endsWith('.ts')) {
      must(
        'bun',
        ['build', '--target=browser', '--conditions=workerd', '--conditions=worker', '--external=*.wasm', '--external=cloudflare:*', '--external=node:*', `--outdir=${out}`, join(source, file)],
        { cwd: root }
      );
    } else if (file.endsWith('.js')) {
      copyFileSync(join(source, file), join(out, file));
    }
  }
  if (!existsSync(superscalarWasm)) throw new Error(`workerd-test: ${superscalarWasm} is missing; scripts/superscalar-dep.sh builds superscalar's workerd build`);
  copyFileSync(superscalarWasm, join(out, SUPERSCALAR_WASM));

  const assetsDir = join(source, 'assets');
  if (existsSync(assetsDir)) {
    cpSync(assetsDir, join(out, 'assets'), { recursive: true });
  }

  const wranglerFile = ['wrangler.jsonc', 'wrangler.json'].find(name => existsSync(join(source, name)));
  const capnpFile = existsSync(join(source, 'config.capnp')) ? 'config.capnp' : undefined;
  const configFile = wranglerFile ?? capnpFile;
  if (!configFile) {
    throw new Error(`workerd-test: ${fixture}: missing config.capnp or wrangler.json(c)`);
  }
  let config = readFileSync(join(source, configFile), 'utf8');
  // The behaviors' core's module, which a fixture that runs the core embeds
  // (recurrence, D152), as a Worker's bundle carries it.
  if (config.includes(RULES_WASM)) {
    if (!existsSync(rulesWasm)) throw new Error(`workerd-test: ${rulesWasm} is missing; run bun run build in runtime/rules/typescript`);
    copyFileSync(rulesWasm, join(out, RULES_WASM));
  }
  // Development mode's handler module (D117), which a fixture's Worker
  // imports (rules-handler-d1), as a Worker's bundle carries it; a
  // wrangler config names no module, so its sources say.
  const sources = readdirSync(source)
    .filter(file => file.endsWith('.ts'))
    .map(file => readFileSync(join(source, file), 'utf8'))
    .join('\n');
  if (config.includes(RULES_HANDLER_WASM) || sources.includes(RULES_HANDLER_WASM)) {
    if (!existsSync(rulesHandlerWasm)) throw new Error(`workerd-test: ${rulesHandlerWasm} is missing; run bun run build in runtime/rules-handler/typescript`);
    copyFileSync(rulesHandlerWasm, join(out, RULES_HANDLER_WASM));
  }
  // The formula evaluator's engine (#1314), which a fixture that runs
  // sources embeds (formulas), as a Worker's bundle carries it.
  if (config.includes(FORMULAS_WASM)) {
    if (!existsSync(formulasWasm)) throw new Error(`workerd-test: ${formulasWasm} is missing; run bun run build in runtime/formulas/typescript`);
    copyFileSync(formulasWasm, join(out, FORMULAS_WASM));
  }
  for (const [placeholder, value] of Object.entries(placeholders)) config = config.split(placeholder).join(value);
  writeFileSync(join(out, configFile), config);

  const fixtureEnv = { ...process.env };
  const envFile = join(source, 'env.json');
  if (existsSync(envFile)) {
    Object.assign(fixtureEnv, JSON.parse(readFileSync(envFile, 'utf8')));
  }

  const args = wranglerFile
    ? ['test', '--experimental', '--data-dir', join(out, '.state'), join(out, configFile)]
    : ['test', join(out, configFile)];
  const done = run(workerd, args, { cwd: out, env: fixtureEnv });
  const output = done.stdout + done.stderr;
  const expectedFile = join(source, 'expected-failure.txt');
  if (existsSync(expectedFile)) {
    const expected = readFileSync(expectedFile, 'utf8').trim();
    if (done.status === 0 || !output.includes(expected)) {
      failed = true;
      console.error(`workerd-test: ${fixture}: want workerd to fail with ${JSON.stringify(expected)}; it exited ${done.status}:\n${output}`);
    } else {
      console.log(`workerd-test: ${fixture}: workerd refused it, as expected`);
    }
    continue;
  }
  if (done.status !== 0) {
    failed = true;
    console.error(`workerd-test: ${fixture}: workerd test exited ${done.status}:\n${output}`);
    continue;
  }
  console.log(`workerd-test: ${fixture}: ok`);
  if (process.env.WORKERD_TEST_VERBOSE) console.log(output);
}
if (failed) process.exit(1);
