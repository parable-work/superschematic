// The browser and the standalone schema checker both consume the vocabulary.
import { expect, test } from 'bun:test';

import {
  checkRichText,
  isRichTextUrl,
  RICH_TEXT_MAX_COLUMNS,
  RICH_TEXT_MAX_DEPTH,
  RICH_TEXT_MAX_NODES,
} from '../../../schema/typescript/src/runtime/richtext/richtext.ts';
import { fromProseMirror } from '../dist/adopt.js';
import { richTextSchema } from '../dist/index.js';
import { BLOCKS, BlockRules, MAX_DEPTH, MAX_ID, MAX_NODES, MOST_COLUMNS, isSafeUrl, takeRequired } from '../dist/spec.js';

test('the editor and the validator agree on limits and on ids measured in Unicode code points', () => {
  expect([MAX_DEPTH, MAX_NODES, MOST_COLUMNS]).toEqual([RICH_TEXT_MAX_DEPTH, RICH_TEXT_MAX_NODES, RICH_TEXT_MAX_COLUMNS]);
  const schema = richTextSchema();
  const full = '\u{1f600}'.repeat(MAX_ID);
  for (const [id, accepted] of [[full, true], [full + 'x', false], ['a\ud800', false], ['\udfff', false], ['a\0', false]] as const) {
    const block = { type: 'paragraph', attrs: { id } };
    const doc = { type: 'doc', content: [block] };
    expect(checkRichText(doc).length === 0).toBe(accepted);
    const read = () => schema.nodeFromJSON(doc).check();
    if (accepted) expect(read).not.toThrow();
    else expect(read).toThrow();
  }
});

test('files require attachments even when only the browser rules run', () => {
  const rules = BLOCKS.file!.attrs;
  for (const attachment of [undefined, null, '', 'x\ud800', 'x'.repeat(256), '\u{1f600}'.repeat(255)]) {
    const attrs = { attachment };
    const file = { type: 'file', attrs };
    const valid = checkRichText({ type: 'doc', content: [file] }).length === 0;
    expect(takeRequired(rules, attrs) !== undefined).toBe(valid);
  }
  const adopted = fromProseMirror([{ type: 'file', attrs: { name: 'kept' } }]);
  expect(adopted.content?.some(node => node.type === 'file')).toBe(false);
  expect(checkRichText(adopted)).toEqual([]);
});

test('custom attributes and URLs reject lone surrogate halves but allow paired ones', () => {
  const blocks = [{ name: 'Panel', content: 'none', attrs: { properties: { labels: { type: 'array', items: { type: 'string' } } } } }] as const;
  const rule = new BlockRules({ blocks }).get('Panel')!.attrs.labels!;
  for (const value of ['\ud800', 'x\udc00', '\u{1f600}']) {
    const panel = { type: 'Panel', attrs: { labels: [value] } };
    const issues = checkRichText({ type: 'doc', content: [panel] }, { 'x-rich-text': { blocks } });
    expect(rule.accepts([value])).toBe(issues.length === 0);
  }
  for (const value of ['/\ud800', '/\u{1f600}', 'HTTPS://example.test', 'mailto:a@example.test', '#anchor', '/\\other', 'java\nscript:x']) {
    expect(isSafeUrl(value, 'href')).toBe(isRichTextUrl(value, true));
    expect(isSafeUrl(value, 'src')).toBe(isRichTextUrl(value, false));
  }
});
