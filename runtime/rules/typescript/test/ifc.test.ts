import { describe, expect, test } from 'bun:test';
import { readFileSync } from 'node:fs';
import { resolve } from 'node:path';
import { init } from '../src/index.js';

describe('@superschematic/rules WASM IFC parity', () => {
  test('matches runtime/http/testdata/ifc_parity.json', async () => {
    const core = await init(new URL('../dist/superschematic_rules_wasm.wasm', import.meta.url));
    const vectorsPath = resolve(import.meta.dir, '../../..', 'http/testdata/ifc_parity.json');
    const doc = JSON.parse(readFileSync(vectorsPath, 'utf8')) as {
      policies: unknown[];
      cases: Array<{ name: string; command: Record<string, unknown>; expect: unknown }>;
    };
    expect(doc.cases.length).toBeGreaterThan(0);
    for (const tc of doc.cases) {
      const command = { ...tc.command };
      if (!('policies' in command) && command.op !== 'eligible_approvers') {
        command.policies = doc.policies;
      }
      const actual = core.ifc(command);
      expect(actual, tc.name).toEqual(tc.expect as Record<string, unknown>);
    }
  });
});
