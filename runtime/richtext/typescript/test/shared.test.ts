// The trees every reader of a draft reads alike (#1348): the core writes
// runtime/engine/testdata/richtext/tree.json, and reads them by the same
// rules.
import { expect, test } from 'bun:test';
import { existsSync, readFileSync } from 'node:fs';

import type { RichTextDocument, RichTextSpec } from '../dist/index.js';
import { outline, Person } from './lib.ts';

interface Case {
  readonly name: string;
  readonly field: string;
  /** The value of x-rich-text, when the field lists blocks. */
  readonly spec?: RichTextSpec;
  readonly snapshot: string;
  readonly doc: RichTextDocument;
}

// RICHTEXT_TREES names the file of another checkout.
const file = process.env['RICHTEXT_TREES'] ?? new URL('../../../engine/testdata/richtext/tree.json', import.meta.url).pathname;

if (existsSync(file)) {
  for (const one of JSON.parse(readFileSync(file, 'utf8')) as Case[]) {
    test(`tree.json: ${one.name}`, () => {
      const snapshot = Uint8Array.from(atob(one.snapshot), char => char.charCodeAt(0));
      const person = new Person('reader', snapshot, { field: one.field, spec: one.spec });
      // The core leaves an attribute out where an editor has its default.
      const doc = person.binding.schema.nodeFromJSON(one.doc);
      doc.check();
      expect(outline(person.binding.toJSON(), true)).toBe(outline(doc, true));
      expect(person.sent).toBe(0);
    });
  }
} else {
  test.skip(`tree.json is not at ${file}`, () => {});
}
