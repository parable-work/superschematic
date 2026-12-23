// Writes the page's script to standard output, for run.mjs.
import { fileURLToPath } from 'node:url';

const loro = fileURLToPath(import.meta.resolve('loro-crdt/base64'));
const { outputs } = await Bun.build({
  entrypoints: [new URL('./page.ts', import.meta.url).pathname],
  target: 'browser',
  // The WebAssembly goes into the script, so there is one file to serve.
  plugins: [{ name: 'loro', setup: build => void build.onResolve({ filter: /^loro-crdt$/ }, () => ({ path: loro })) }],
});
await Bun.write(Bun.stdout, outputs[0]!);
export {};
