import { expect, test } from 'bun:test';
import { mkdtempSync, readFileSync, readdirSync, rmSync, writeFileSync } from 'node:fs';
import { join } from 'node:path';
import { fileURLToPath } from 'node:url';

// Fresh object literals let tsc flag excess members at every depth. The
// generator's complete example also catches optional RulesLayout members
// that disappeared from the writer. Raw configs and schemas stay opaque.
test('RulesLayout reads every generated behavior layout', () => {
  const fixtures = fileURLToPath(new URL('../../../../internal/generator/behaviorlayout/testdata/', import.meta.url));
  const files = readdirSync(fixtures).filter(name => name.endsWith('.layout.json'));
  const contract = 'contract.layout.json';
  expect(files).toContain(contract);

  const root = fileURLToPath(new URL('../', import.meta.url));
  const dir = mkdtempSync(join(root, '.rules-layout-'));
  try {
    for (const name of files) {
      const layout = JSON.parse(readFileSync(join(fixtures, name), 'utf8'));
      // Only the Rust publishing runtime consumes these two layout members.
      delete layout.borrowed;
      delete layout.features;
      const type = name === contract ? 'Full<RulesLayout>' : 'RulesLayout';
      writeFileSync(join(dir, name + '.ts'), `import type { Full } from '../src/rules-contract.testing.js';
import type { RulesLayout } from '../src/rules.js';
export const layout: ${type} = ${JSON.stringify(layout, null, 2)};
`);
    }
    const project = join(dir, 'tsconfig.json');
    writeFileSync(project, JSON.stringify({
      extends: '../tsconfig.contract.json',
      compilerOptions: { rootDir: '..' },
      include: ['*.ts'],
    }));
    const tsc = join(root, 'node_modules/typescript/bin/tsc');
    const run = Bun.spawnSync(['node', tsc, '-p', project], { stdout: 'pipe', stderr: 'pipe' });
    expect(run.stdout.toString() + run.stderr.toString()).toBe('');
    expect(run.exitCode).toBe(0);
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
}, 60_000);
