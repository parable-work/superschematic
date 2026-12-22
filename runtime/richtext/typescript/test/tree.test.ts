// Trees no editor would write, as a merge or a hostile client leaves them
// (#1348). Reading each one gives a document and writes nothing, and an
// edit afterwards leaves the editor and the draft saying the same.
import { expect, test } from 'bun:test';
import { LoroDoc, LoroMap, LoroText, type LoroTreeNode } from 'loro-crdt';

import { outline, Person, plain } from './lib.ts';
import { check } from './random.ts';

interface Raw {
  readonly type?: unknown;
  readonly gone?: unknown;
  readonly text?: string | ((text: LoroText) => void);
  readonly attrs?: Record<string, unknown>;
  readonly kids?: readonly Raw[];
}

function draft(...blocks: Raw[]): LoroDoc {
  const doc = new LoroDoc();
  doc.configDefaultTextStyle({ expand: 'none' });
  const tree = doc.getTree('body');
  const add = (raw: Raw, parent?: LoroTreeNode): void => {
    const node = parent ? parent.createNode() : tree.createNode();
    if (raw.type !== undefined) node.data.set('type', raw.type as never);
    if (raw.gone !== undefined) node.data.set('gone', raw.gone as never);
    for (const [name, value] of Object.entries(raw.attrs ?? {})) node.data.set(`a:${name}`, value as never);
    if (raw.text !== undefined) {
      const text = node.data.setContainer('text', new LoroText());
      if (typeof raw.text === 'string') text.insert(0, raw.text);
      else raw.text(text);
    }
    for (const kid of raw.kids ?? []) add(kid, node);
  };
  blocks.forEach(raw => add(raw));
  doc.commit();
  return doc;
}

const para = (text: string, ...kids: Raw[]): Raw => ({ type: 'paragraph', text, kids });
const marked = (insert: string, ...marks: [number, number, string, unknown][]) => (text: LoroText) => {
  text.insert(0, insert);
  for (const [start, end, key, value] of marks) text.mark({ start, end }, key, value as never);
};

const cases: Record<string, [Raw[], string]> = {
  'nothing': [[], 'doc(paragraph())'],
  'a block with no type, no text and no data': [[{}], 'doc(paragraph())'],
  'a type that is a number': [[{ type: 7, text: 'a' }], 'doc(paragraph("a"))'],
  'a type every object has': [[{ type: 'constructor', text: 'a' }, { type: '__proto__', text: 'b' }], 'doc(paragraph("a") paragraph("b"))'],
  'a block of a later version, with blocks in it': [[{ type: 'chart', text: 'a', kids: [para('b')] }], 'doc(paragraph("a") paragraph("b"))'],
  'blocks under a paragraph': [[para('a', para('b', para('c')))], 'doc(paragraph("a") paragraph("b") paragraph("c"))'],
  'text in a block that holds blocks': [[{ type: 'callout', text: 'a', kids: [para('b')] }], 'doc(callout(paragraph("a") paragraph("b")))'],
  'text in a list': [[{ type: 'bulletList', text: 'a' }], 'doc(bulletList(listItem(paragraph("a"))))'],
  'text and blocks in a divider': [[{ type: 'horizontalRule', text: 'a', kids: [para('b')] }], 'doc(horizontalRule() paragraph("a") paragraph("b"))'],
  'a paragraph straight in a list': [[{ type: 'taskList', kids: [para('a')] }], 'doc(taskList(taskItem{"checked":false}(paragraph("a"))))'],
  'the item of another list': [
    [{ type: 'bulletList', kids: [{ type: 'taskItem', kids: [para('a'), para('b')] }] }],
    'doc(bulletList(listItem(paragraph("a")) listItem(paragraph("b"))))',
  ],
  'an item in no list': [[{ type: 'listItem', kids: [para('a')] }], 'doc(paragraph("a"))'],
  'an item in an item': [
    [{ type: 'bulletList', kids: [{ type: 'listItem', kids: [{ type: 'listItem', kids: [para('a')] }] }] }],
    'doc(bulletList(listItem(paragraph("a"))))',
  ],
  'a block that is gone': [[{ type: 'heading', gone: true, text: '' }, para('a')], 'doc(paragraph("a"))'],
  'a block that is gone, with new text': [[{ type: 'heading', gone: true, text: 'a' }], 'doc(paragraph("a"))'],
  'a block that is gone, with a block that is not': [[{ type: 'callout', gone: true, kids: [para('a')] }], 'doc(paragraph("a"))'],
  'a gone that is no boolean': [[{ type: 'paragraph', gone: 'yes', text: 'a' }], 'doc(paragraph("a"))'],
  'attributes that are refused': [
    [
      { type: 'heading', text: 'a', attrs: { level: 9, onclick: 'x' } },
      { type: 'image', attrs: { src: 'javascript:alert(1)', alt: 'b' } },
      { type: 'orderedList', attrs: { start: 1.5 } },
    ],
    'doc(heading{"level":1}("a") image{"alt":"b"}() orderedList{"start":1}())',
  ],
  'marks that are refused': [
    [{ type: 'paragraph', text: marked('abcd', [0, 1, 'link', { href: 'javascript:alert(1)' }], [1, 2, 'glow', {}], [2, 3, 'rowLink', { table: 'T' }], [3, 4, 'comment', { thread: 't' }]) }],
    'doc(paragraph("abcd"))',
  ],
  'a bold that is true': [[{ type: 'paragraph', text: marked('ab', [0, 1, 'bold', true]) }], 'doc(paragraph("a"<bold> "b"))'],
  'atoms': [
    [
      {
        type: 'paragraph',
        text: marked(
          'a\uFFFC\uFFFC\uFFFC\uFFFCb',
          [1, 2, 'atom', { type: 'hardBreak' }],
          [2, 3, 'atom', { type: 'mention', attrs: { table: 'T', key: 'k' } }],
          [3, 4, 'atom', { type: 'video' }],
        ),
      },
    ],
    'doc(paragraph("a" hardBreak() mention{"table":"T","key":"k"}() "b"))',
  ],
  'a NUL': [
    [{ type: 'paragraph', text: marked('a\0b\0c', [0, 3, 'bold', {}]) }, { type: 'codeBlock', attrs: { language: 'a\0' }, text: '\0a\0' }],
    'doc(paragraph("ab"<bold> "c") codeBlock("a"))',
  ],
  'marks and atoms in code': [
    [
      {
        type: 'codeBlock',
        text: marked('a\uFFFC\uFFFCb', [0, 1, 'bold', {}], [1, 2, 'atom', { type: 'hardBreak' }], [2, 3, 'atom', { type: 'mention', attrs: { table: 'T', key: 'k' } }], [3, 4, 'comment:t', {}]),
      },
    ],
    'doc(codeBlock("a\\n" "b"<comment{"thread":"t"}>))',
  ],
};

for (const [name, [blocks, shows]] of Object.entries(cases)) {
  test(name, () => {
    const one = new Person('one', draft(...blocks).export({ mode: 'snapshot' }));
    expect(outline(one.state.doc)).toBe(shows);
    check(one, name);
    expect(one.sent).toBe(0);
    // Someone types in every text there is, then empties the page.
    const spots: number[] = [];
    one.state.doc.descendants((node, pos) => {
      if (node.isTextblock) spots.push(pos + 1);
    });
    spots.reverse().forEach((pos, i) => {
      one.type(String(i), pos);
      check(one, `${name}, typed ${i}`);
    });
    const typed = plain(one.state.doc);
    spots.forEach((_, i) => expect(typed).toContain(String(i)));
    one.view.dispatch(one.state.tr.insert(0, one.binding.schema.node('paragraph')));
    check(one, `${name}, with a block before it`);
    expect(plain(one.state.doc).trim()).toBe(typed.trim());
    one.view.dispatch(one.state.tr.delete(0, one.state.doc.content.size));
    check(one, `${name}, emptied`);
    expect(outline(one.binding.document())).toBe('doc(paragraph())');
  });
}

test('blocks nested deeper than any document show flat, and no walk runs out of stack', () => {
  const doc = new LoroDoc();
  const tree = doc.getTree('body');
  let node: LoroTreeNode | undefined;
  for (let i = 0; i < 3000; i++) {
    node = node ? node.createNode() : tree.createNode();
    node.data.set('type', 'blockquote');
  }
  const last = node!.createNode();
  last.data.set('type', 'paragraph');
  last.data.setContainer('text', new LoroText()).insert(0, 'deep');
  doc.commit();
  const one = new Person('one', doc.export({ mode: 'snapshot' }));
  let depth = 0;
  one.state.doc.descendants((_, pos) => {
    depth = Math.max(depth, one.state.doc.resolve(pos).depth);
  });
  // The first 64 stand in one another, the 64th holds the rest one after
  // another, and the letters are in the last of those.
  expect(depth).toBe(65);
  expect(plain(one.state.doc).trim()).toBe('deep');
  one.type('er', one.at('deep', true));
  expect(plain(one.binding.document()).trim()).toBe('deeper');
});

test('a draft with other data beside the field', () => {
  const doc = draft(para('a'));
  doc.getMap('row').set('title', 'x');
  doc.getTree('notes').createNode().data.setContainer('m', new LoroMap()).set('a', 1);
  doc.commit();
  const one = new Person('one', doc.export({ mode: 'snapshot' }));
  const before = one.state;
  one.doc.getMap('row').set('title', 'y');
  one.doc.commit();
  expect(one.state).toBe(before);
});
