// Check the shared TypeScript vectors against serde's actual output.
import { expect, test } from 'bun:test';
import { readFileSync } from 'node:fs';
import { fileURLToPath } from 'node:url';
import { CONTRACT } from './contract-vectors.testing.ts';

interface Fixture {
  readonly values: Readonly<Record<string, readonly unknown[]>>;
}

const fixture = JSON.parse(
  readFileSync(fileURLToPath(new URL('../../../http/testdata/rules_contract.json', import.meta.url)), 'utf8'),
) as Fixture;

const names = Object.keys(CONTRACT);

test('the fixture and the contract values name the same types', () => {
  expect(Object.keys(fixture.values).map(name => name.replace(/^Core/, '')).sort()).toEqual([...names].sort());
});

test.each(names)('%s is the Rust type as serde writes it', name => {
  expect(fixture.values[`Core${name}`]).toEqual(CONTRACT[name as keyof typeof CONTRACT] as readonly unknown[]);
});
