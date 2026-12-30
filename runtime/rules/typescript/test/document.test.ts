// A RichText field's document and its text form (#1348) through the wasm32
// module: every case of runtime/engine/testdata/richtext/markdown.json read
// and written, as Rust and Go hold their cores to the same file, and what a
// value that is no document is refused with. Both entries, the one Bun and
// Node load and the one Workers do, answer the same.
import { describe, expect, test } from 'bun:test';
import { readFileSync } from 'node:fs';
import { initSync, RulesError, WASM_FILE, type DocumentNode, type DocumentSpec } from '../dist/index.js';

interface Case {
  readonly name: string;
  readonly spec: DocumentSpec;
  readonly markdown: string;
  readonly ids?: boolean;
  readonly doc: DocumentNode;
  readonly written?: string;
}

const cases = JSON.parse(readFileSync(new URL('../../../engine/testdata/richtext/markdown.json', import.meta.url), 'utf8')) as Case[];
const core = initSync();

/** What a call threw, as an error document's code and message. */
function refusal(call: () => unknown): { code: string; message: string } {
  try {
    call();
  } catch (error) {
    if (error instanceof RulesError) return { code: error.code, message: error.message };
    throw error;
  }
  throw new Error('the call was not refused');
}

describe('every recorded text form', () => {
  test('there are as many as the file had when this was written', () => {
    expect(cases.length).toBeGreaterThanOrEqual(40);
  });
  for (const c of cases) {
    test(c.name, () => {
      expect(core.documentFromMarkdown(c.markdown, c.spec)).toEqual(c.doc);
      expect(core.documentToMarkdown(c.doc, c.spec, { ids: c.ids ?? false })).toBe(c.written ?? c.markdown);
    });
  }
});

test('a field with no spec takes the standard blocks alone', () => {
  const read = core.documentFromMarkdown('<InvoiceCard invoice="1" />\n\n- [x] done\n');
  expect(read.content?.map(block => block.type)).toEqual(['paragraph', 'taskList']);
  expect(core.documentToMarkdown(read)).toBe('\\<InvoiceCard invoice="1" />\n\n- [x] done\n');
  expect(core.documentFromMarkdown('a', null)).toEqual(core.documentFromMarkdown('a'));
});

test('any text reads as a document, one no database holds among them', () => {
  for (const text of ['', 'a\0b', 'a \ud800 b', '\\', '</callout>', `${'> '.repeat(200)}a`]) {
    const read = core.documentFromMarkdown(text);
    expect(read.type).toBe('doc');
    expect(JSON.stringify(read)).not.toMatch(/\\u0000|\\ud800/);
  }
  expect(core.documentFromMarkdown('a \ud800 b').content?.[0]?.content?.[0]?.text).toBe('a \ufffd b');
  expect(core.documentFromMarkdown('🚀').content?.[0]?.content?.[0]?.text).toBe('🚀');
});

test('a value that is no document is refused with each problem, as richTextProblems names it', () => {
  const wrong = { type: 'doc', content: [{ type: 'heading', attrs: { level: 9 } }, { type: 'Card' }] };
  expect(refusal(() => core.documentToMarkdown(wrong))).toEqual({
    code: 'invalid_input',
    message: 'document: the value is no document of the field: /content/0/attrs/level: bad_attr; /content/1: unknown_type',
  });
  const spec: DocumentSpec = { type: ['object', 'null'], 'x-rich-text': { blocks: [] } };
  for (const value of [null, '# a', 12, { type: 'page' }]) {
    expect(refusal(() => core.documentToMarkdown(value as unknown as object, spec))).toEqual({
      code: 'invalid_input',
      message: 'document: the value is no document of the field: not_a_document',
    });
  }
});

test('the Workers entry has the same two', async () => {
  // The entry imports the module file, which Bun loads as a path.
  const built = await Bun.build({
    entrypoints: [new URL('../dist/workerd.js', import.meta.url).pathname],
    target: 'browser',
    plugins: [{
      name: 'no-default-module',
      setup(build) {
        build.onLoad({ filter: /\.wasm$/ }, () => ({ contents: 'export default undefined;', loader: 'js' }));
      },
    }],
  });
  const text = await built.outputs[0]!.text();
  const entry = (await import(`data:text/javascript;base64,${Buffer.from(text).toString('base64')}`)) as typeof import('../dist/workerd.js');
  const workers = entry.initSync(readFileSync(new URL(`../dist/${WASM_FILE}`, import.meta.url)));
  const read = workers.documentFromMarkdown('a **b**\n');
  expect(read).toEqual(core.documentFromMarkdown('a **b**\n'));
  expect(workers.documentToMarkdown(read, undefined, { ids: true })).toBe('a **b**\n');
});
