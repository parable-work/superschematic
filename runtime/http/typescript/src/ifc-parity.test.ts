import { describe, expect, test } from 'bun:test';
import { readFileSync } from 'node:fs';
import { resolve } from 'node:path';
import { evaluateIfcCommand } from './ifc.js';

describe('TypeScript IFC parity against runtime/http/testdata/ifc_parity.json', () => {
  test('matches every canonical Rust parity vector byte-for-byte', () => {
    const vectorsPath = resolve(import.meta.dir, '../../testdata/ifc_parity.json');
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
      const actual = evaluateIfcCommand(command);
      expect(actual, tc.name).toEqual(tc.expect as Record<string, unknown>);
    }
  });
});
