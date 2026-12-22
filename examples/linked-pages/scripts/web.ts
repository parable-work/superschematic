// Builds the web page's script and its styles into web/dist.
import { fileURLToPath } from 'node:url';

const { outputs } = await Bun.build({
  entrypoints: [fileURLToPath(new URL('../web/src/main.ts', import.meta.url))],
  outdir: fileURLToPath(new URL('../web/dist', import.meta.url)),
  target: 'browser',
  minify: true,
  plugins: [
    {
      // Loro's build that carries its WebAssembly in the script, since Bun
      // bundles no .wasm import. With Vite, vite-plugin-wasm does it.
      name: 'loro',
      setup: build => void build.onResolve({ filter: /^loro-crdt$/ }, () => ({ path: fileURLToPath(import.meta.resolve('loro-crdt/base64')) })),
    },
  ],
});
for (const { path, size } of outputs) console.log(`${path} ${Math.round(size / 1024)} KB`);
export {};
