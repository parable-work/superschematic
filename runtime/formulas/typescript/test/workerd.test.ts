// The package bundles for Workers (workerd). The main entry reaches no
// node: module and no .wasm, and the ./workerd entry the engine alone, by the
// name a Worker carries it under. The HTTP runtime's workerd harness runs
// ./workerd in workerd itself (test/workerd/fixtures/formulas); here Bun
// runs the main entry's bundle from a WebAssembly.Module.
import { expect, test } from 'bun:test';
import { mkdirSync, mkdtempSync, readFileSync, rmSync, symlinkSync, writeFileSync } from 'node:fs';
import { createRequire } from 'node:module';
import { tmpdir } from 'node:os';
import { dirname, join, resolve } from 'node:path';
import { fileURLToPath, pathToFileURL } from 'node:url';

const pkgDir = resolve(dirname(fileURLToPath(import.meta.url)), '..');

test('the workerd entry bundles with the engine as its one external module', async () => {
  const workDir = mkdtempSync(join(tmpdir(), 'formulas-workerd-'));
  try {
    mkdirSync(join(workDir, 'node_modules', '@superschematic'), { recursive: true });
    symlinkSync(pkgDir, join(workDir, 'node_modules', '@superschematic', 'formulas'));
    writeFileSync(join(workDir, 'entry.ts'), "export { openFormulaEvaluator } from '@superschematic/formulas/workerd';\n");
    const result = await Bun.build({
      entrypoints: [join(workDir, 'entry.ts')],
      target: 'browser',
      format: 'esm',
      conditions: ['workerd', 'worker', 'browser'],
      external: ['cloudflare:*', '*.wasm', 'node:*'],
      metafile: true,
    });
    expect(result.success).toBe(true);
    const imports = Object.values(result.metafile?.inputs ?? {}).flatMap(input => input.imports ?? []);
    expect(imports.filter(one => one.external).map(one => one.path)).toEqual(['./superschematic_formulas_quickjs.wasm']);
    // The file beside the entry is the engine every other host runs.
    expect(readFileSync(join(pkgDir, 'dist', 'superschematic_formulas_quickjs.wasm')).equals(readFileSync(join(pkgDir, 'engine', 'quickjs.wasm')))).toBe(true);
  } finally {
    rmSync(workDir, { recursive: true, force: true });
  }
});

test('the main entry bundles with no node: import and runs from a compiled module', async () => {
  const workDir = mkdtempSync(join(tmpdir(), 'formulas-workerd-'));
  try {
    const outDir = join(workDir, 'out');
    mkdirSync(join(workDir, 'node_modules', '@superschematic'), { recursive: true });
    symlinkSync(pkgDir, join(workDir, 'node_modules', '@superschematic', 'formulas'));
    writeFileSync(join(workDir, 'entry.ts'), "export { createFormulaEvaluator } from '@superschematic/formulas';\n");
    const result = await Bun.build({
      entrypoints: [join(workDir, 'entry.ts')],
      outdir: outDir,
      naming: { entry: 'main.[ext]' },
      target: 'browser',
      format: 'esm',
      conditions: ['workerd', 'worker', 'browser'],
      minify: true,
      external: ['cloudflare:*', '*.wasm', 'node:*'],
      metafile: true,
    });
    expect(result.success).toBe(true);
    const imports = Object.values(result.metafile?.inputs ?? {}).flatMap(input => input.imports ?? []);
    expect(imports.filter(one => one.external).map(one => one.path)).toEqual([]);
    expect(imports.some(one => one.path.startsWith('node:'))).toBe(false);

    const bundle = (await import(pathToFileURL(join(outDir, 'main.js')).href)) as typeof import('../dist/index.js');
    const wasm = await WebAssembly.compile(readFileSync(createRequire(join(workDir, 'entry.ts')).resolve('@superschematic/formulas/engine.wasm')));
    const evaluator = await bundle.createFormulaEvaluator({ wasm });
    expect(evaluator.evaluate('({ a, b }) => a + b', { a: 1, b: 2 })).toEqual({ ok: true, value: 3 });
    evaluator.close();
    // The engine quickjs-wasi ships has no steps and no prelude.
    const upstream = await WebAssembly.compile(readFileSync(createRequire(import.meta.url).resolve('quickjs-wasi/quickjs.wasm')));
    await expect(bundle.createFormulaEvaluator({ wasm: upstream })).rejects.toThrow("formulas: wasm is this package's engine");
  } finally {
    rmSync(workDir, { recursive: true, force: true });
  }
});
