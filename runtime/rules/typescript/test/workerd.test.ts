// Verifies the workerd export condition of @superschematic/rules (#600):
// Bun.build with the workerd condition selects dist/workerd.js, keeps only
// ./superschematic_rules_wasm.wasm as an external import, emits zero node:
// imports in the metafile, and instantiates the core synchronously and
// asynchronously from the statically imported WebAssembly.Module.
import { expect, test } from 'bun:test';
import { mkdirSync, mkdtempSync, readdirSync, readFileSync, rmSync, symlinkSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { dirname, join, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';
import { WASM_FILE, type TypeSpec } from '../dist/workerd.js';

const pkgDir = resolve(dirname(fileURLToPath(import.meta.url)), '..');

const order: TypeSpec = {
  name: 'Order',
  uses: [{ behavior: 'Workflow', config: { states: ['draft', 'paid'], transitions: [{ from: 'draft', to: 'paid' }] }, anchor: { field: 'status' } }],
};

test('workerd export bundles without node: imports and defaults initSync/init to the wasm module', async () => {
  const workDir = mkdtempSync(join(tmpdir(), 'rules-workerd-'));
  try {
    const outDir = join(workDir, 'out');
    mkdirSync(join(workDir, 'node_modules', '@superschematic'), { recursive: true });
    symlinkSync(pkgDir, join(workDir, 'node_modules', '@superschematic', 'rules'));
    writeFileSync(
      join(workDir, 'entry.ts'),
      "export { init, initSync, RulesError, WASM_FILE } from '@superschematic/rules';\n",
    );

    const result = await Bun.build({
      entrypoints: [join(workDir, 'entry.ts')],
      outdir: outDir,
      naming: { entry: 'main.[ext]' },
      target: 'browser',
      format: 'esm',
      conditions: ['workerd', 'worker', 'browser'],
      minify: true,
      sourcemap: 'linked',
      external: ['cloudflare:*', '*.wasm', 'node:*'],
      metafile: true,
    });
    expect(result.success).toBe(true);
    expect(readdirSync(outDir).sort()).toEqual(['main.js', 'main.js.map']);

    const inputs = Object.keys(result.metafile?.inputs ?? {});
    expect(inputs.some(path => path.endsWith('dist/core.js'))).toBe(true);
    expect(inputs.some(path => path.endsWith('dist/index.js'))).toBe(false);
    const allImports = Object.values(result.metafile?.inputs ?? {}).flatMap(input => input.imports ?? []);
    const externalPaths = allImports.filter(imp => imp.external).map(imp => imp.path);
    expect(externalPaths).toEqual([`./${WASM_FILE}`]);
    expect(allImports.some(imp => imp.path.startsWith('node:'))).toBe(false);

    const main = readFileSync(join(outDir, 'main.js'), 'utf8');
    expect(main).toContain(`./${WASM_FILE}`);
    expect(main).not.toContain('node:fs');

    // Simulate workerd supplying the compiled WebAssembly.Module for the
    // static ./superschematic_rules_wasm.wasm import and execute both initSync()
    // and init() with no source argument.
    const wasmPath = join(pkgDir, 'dist', WASM_FILE);
    const stubPath = join(outDir, 'wasm-stub.mjs');
    writeFileSync(
      stubPath,
      `import { readFileSync } from 'node:fs';\nexport default new WebAssembly.Module(readFileSync(${JSON.stringify(wasmPath)}));\n`,
    );
    const runnablePath = join(outDir, 'runnable.mjs');
    writeFileSync(runnablePath, main.replaceAll(`./${WASM_FILE}`, './wasm-stub.mjs'));

    const bundled = (await import(runnablePath)) as typeof import('../dist/workerd.js');
    await expect(bundled.init('file:///unreadable.wasm')).rejects.toThrow('file: URLs are not readable under workerd');
    const syncCore = bundled.initSync();
    expect(() => syncCore.expand({ anchor: 'calendar', start: '2026-01-01', rule: 'FREQ=NEVER' })).toThrow(bundled.RulesError);
    expect(syncCore.check([order])).toEqual([null]);
    expect((await bundled.init()).check([order])).toEqual([null]);
  } finally {
    rmSync(workDir, { recursive: true, force: true });
  }
});
