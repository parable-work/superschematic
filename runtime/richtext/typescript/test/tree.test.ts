// Trees no editor would write, as a merge or a hostile client leaves them
// (#1348). Reading each one gives a document and writes nothing, and an
// edit afterwards leaves the editor and the draft saying the same.
import { expect, test } from 'bun:test';
import { LoroDoc, LoroMap, LoroText, type LoroTreeNode } from 'loro-crdt';

import { cell, col, draft, marked, para, row, table, type Raw } from './draft.ts';
import { outline, Person, plain, type Json } from './lib.ts';
import { check } from './random.ts';

const T = (headerRow = false, headerColumn = false): string => `table${JSON.stringify({ headerRow, headerColumn })}`;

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
  'columns side by side': [
    [{ type: 'columns', kids: [{ type: 'column', attrs: { width: 30 }, kids: [para('a')] }, { type: 'column', attrs: { width: 101 }, kids: [para('b')] }] }],
    'doc(columns(column{"width":30}(paragraph("a")) column(paragraph("b"))))',
  ],
  'a paragraph and a list item straight in columns': [
    [{ type: 'columns', kids: [para('a'), { type: 'listItem', kids: [para('b')] }] }],
    'doc(columns(column(paragraph("a")) column(paragraph("b"))))',
  ],
  'a column in no columns, and one in a list': [
    [{ type: 'column', kids: [para('a')] }, { type: 'bulletList', kids: [{ type: 'column', kids: [para('b'), para('c')] }] }],
    'doc(paragraph("a") bulletList(listItem(paragraph("b")) listItem(paragraph("c"))))',
  ],
  'columns with nothing in them': [[{ type: 'columns' }, { type: 'columns', kids: [{ type: 'column' }] }], 'doc(columns() columns(column()))'],
  'a table': [
    [
      {
        ...table(col('x', { attrs: { align: 'right', width: 80 } }), col('y', { attrs: { align: 'top', width: 0 } }), row(cell('y', 'b'), cell('x', 'a')), row(cell('x', 'c'), cell('y'))),
        attrs: { headerRow: true, headerColumn: 1 },
      },
    ],
    `doc(${T(true)}(tableColumn{"align":"right","width":80}() tableColumn() tableRow(tableCell("a") tableCell("b")) tableRow(tableCell("c") tableCell())))`,
  ],
  'columns after the rows': [[table(row(cell('x', 'a')), col('x'))], `doc(${T()}(tableColumn() tableRow(tableCell("a"))))`],
  'a table with nothing in it': [[table()], `doc(${T()}())`],
  'a table with no row': [[table(col('x'))], `doc(${T()}())`],
  'a table with no column': [[table(row(cell('x', 'a')), row())], `doc(${T()}() paragraph("a"))`],
  'a missing cell': [[table(col('x'), col('y'), row(cell('x', 'a')))], `doc(${T()}(tableColumn() tableColumn() tableRow(tableCell("a") tableCell())))`],
  'two cells at one place': [
    [table(col('x'), row(cell('x', 'a'), cell('x'), cell('x', 'b'), cell('x', 'c', { gone: true })))],
    `doc(${T()}(tableColumn() tableRow(tableCell("a" hardBreak() "b" hardBreak() "c"))))`,
  ],
  'a row that is gone': [[table(col('x'), row(cell('x', 'a')), { ...row(cell('x')), gone: true })], `doc(${T()}(tableColumn() tableRow(tableCell("a"))))`],
  'a row and a column that are gone, with new text': [
    [table(col('x'), col('y', { gone: true, attrs: { align: 'center' } }), col('z', { gone: true }), row(cell('x', 'a'), cell('y'), cell('z')), { ...row(cell('x'), cell('y', 'b', { gone: true })), gone: true })],
    `doc(${T()}(tableColumn() tableColumn{"align":"center"}() tableRow(tableCell("a") tableCell()) tableRow(tableCell() tableCell("b"))))`,
  ],
  'every row gone': [[table(col('x'), { ...row(cell('x')), gone: true })], `doc(${T()}())`],
  'a cell of no column': [
    [table(col('x'), row(cell('x', 'a'), cell('w', 'b'), cell(7, 'c'), cell('w')))],
    `doc(${T()}(tableColumn() tableRow(tableCell("a"))) paragraph("b") paragraph("c"))`,
  ],
  'a cell of another table': [
    [table(col('x'), row(cell('x', 'a'))), table(col('y'), row(cell('x', 'b'), cell('y')))],
    `doc(${T()}(tableColumn() tableRow(tableCell("a"))) ${T()}(tableColumn() tableRow(tableCell())) paragraph("b"))`,
  ],
  'blocks and text where a table has none': [
    [
      {
        ...table(
          para('before'),
          col('x', { text: 'own', kids: [para('in a column')] }),
          { ...row(para('in a row'), cell('x', 'a', { kids: [para('in a cell')] }), { type: 'listItem', kids: [para('item')] }), text: 'row' },
          cell('x', 'loose'),
        ),
        text: 'table',
      },
      para('after'),
    ],
    `doc(${T()}(tableColumn() tableRow(tableCell("a"))) ${['table', 'before', 'own', 'in a column', 'row', 'in a row', 'in a cell', 'item', 'loose', 'after'].map(text => `paragraph("${text}")`).join(' ')})`,
  ],
  'a table that is gone, with text in it': [
    [{ ...table(col('x', { text: 'own' }), row(cell('x', 'a'), cell('x'), cell('x', 'b'))), gone: true }],
    'doc(paragraph("own") paragraph("a") paragraph("b"))',
  ],
  'parts of a table outside of one': [
    [cell('x', 'a'), cell('x'), row(cell('x', 'b'), para('c')), col('x', { text: 'd' }), { type: 'callout', kids: [cell('x', 'e')] }],
    'doc(paragraph("a") paragraph("b") paragraph("c") paragraph("d") callout(paragraph("e")))',
  ],
  'more columns than a table shows': [
    [table(...Array.from({ length: 66 }, (_, i) => col(`c${i}`)), row(...Array.from({ length: 66 }, (_, i) => cell(`c${i}`, i > 62 && i !== 64 ? `n${i}` : ''))))],
    `doc(${T()}(${Array(64).fill('tableColumn()').join(' ')} tableRow(${Array(63).fill('tableCell()').join(' ')} tableCell("n63"))) paragraph("n65"))`,
  ],
  'a table in a list and in a cell': [
    [{ type: 'bulletList', kids: [table(col('x'), row(cell('x', 'a', { kids: [table(col('y'), row(cell('y', 'b')))] })))] }],
    `doc(bulletList(listItem(${T()}(tableColumn() tableRow(tableCell("a")))) listItem(${T()}(tableColumn() tableRow(tableCell("b"))))))`,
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

const card = (attrs: Record<string, unknown>): Raw => ({ type: 'Card', attrs });
const cards = {
  blocks: [{ name: 'Card', content: 'none', attrs: { type: 'object', properties: { extra: { type: 'object' }, rate: { type: 'number' } }, additionalProperties: false } }],
} as const;

test('a value a database cannot hold is none, where the schema says nothing of it too', () => {
  const doc = draft(card({ extra: { a: ['b\0'] } }), card({ extra: { a: ['b'] } }));
  const one = new Person('one', doc.export({ mode: 'snapshot' }), { spec: cards });
  expect(outline(one.state.doc)).toBe('doc(Card() Card{"extra":{"a":["b"]}}())');
});

test('an attribute that is no JSON reads as the core reads it', () => {
  // A list in a map and so on, the outermost at depth 0.
  const deep = (levels: number): unknown => {
    let value: unknown = 1;
    for (let i = levels - 1; i >= 0; i--) value = i % 2 ? [value] : { a: value };
    return value;
  };
  const doc = draft(card({ extra: new Uint8Array([1, 2]) }), card({ extra: { a: new Uint8Array([1, 2]) }, rate: Infinity }), card({ extra: deep(32) }), card({ extra: deep(33) }), { type: 'codeBlock' }, card({}));
  const [code, last] = doc.getTree('body').roots().slice(-2);
  code!.data.setContainer('a:language', new LoroText()).insert(0, 'rust');
  last!.data.setContainer('a:extra', new LoroMap()).set('a', 1);
  doc.commit();
  const one = new Person('one', doc.export({ mode: 'snapshot' }), { spec: cards });
  const shown = JSON.stringify(deep(32));
  const read = `doc(Card() Card{"extra":{"a":null}}() Card{"extra":${shown}}() Card{"extra":${shown.replace('1', 'null')}}() codeBlock() Card())`;
  expect(outline(one.state.doc)).toBe(read);
  // Someone writes in the containers, and no more shows.
  (code!.data.get('a:language') as LoroText).insert(4, 'y');
  (last!.data.get('a:extra') as LoroMap).set('b', 1);
  doc.commit();
  one.doc.import(doc.export({ mode: 'update', from: one.doc.version() }));
  check(one, 'after the containers changed');
  expect(outline(one.state.doc)).toBe(read);
  expect(one.sent).toBe(0);
});

test('the text of an item outside its list is on the page once, whatever is written beside it', () => {
  const item = (text: string, ...kids: Raw[]): Raw => ({ type: 'listItem', text, kids });
  const page = [item('a', item('b')), para('c'), { type: 'callout', kids: [para('d', item('e')), para('f')] }, para('g')];
  const one = new Person('one', draft(...page).export({ mode: 'snapshot' }));
  const { schema } = one.binding;
  one.type('!', one.at('b', true));
  one.view.dispatch(one.state.tr.insertText('?', one.at('g', true)).insert(0, schema.node('paragraph', null, schema.text('new'))));
  check(one, 'beside it');
  const [first, last] = ['paragraph("new") paragraph("a") paragraph("b!") paragraph("c")', 'paragraph("g?")'];
  expect(outline(one.state.doc)).toBe(`doc(${first} callout(paragraph("d") paragraph("e") paragraph("f")) ${last})`);
  // A list goes with all it shows.
  const at = one.at('d') - 2;
  one.view.dispatch(one.state.tr.delete(at, at + one.state.doc.child(4).nodeSize));
  check(one, 'a list that goes');
  expect(outline(one.state.doc)).toBe(`doc(${first} ${last})`);
});

test('the own text of a block is there once after every block was looked at', () => {
  const rows = [row(cell('x', 'c'), cell('y', 'd')), row(cell('x'), cell('y', 'e'))];
  const one = new Person('one', draft({ type: 'callout', text: 'a', kids: [para('b')] }, table(col('x'), col('y'), ...rows)).export({ mode: 'snapshot' }));
  // An empty cell above itself is what the smallest write does not cover.
  const { doc, schema, tr } = one.state;
  const grid = doc.child(1).toJSON() as Json;
  const [, , above, below] = grid.content!;
  (above!.content as Json[])[0] = below!.content![0]!;
  one.view.dispatch(tr.replaceWith(doc.child(0).nodeSize, doc.content.size, schema.nodeFromJSON(grid)));
  check(one, 'copied');
  expect((one.binding as unknown as { repairs: number }).repairs).toBe(1);
  expect(outline(one.state.doc)).toBe(`doc(callout(paragraph("a") paragraph("b")) ${T()}(tableColumn() tableColumn() tableRow(tableCell() tableCell("d")) tableRow(tableCell() tableCell("e"))))`);
});

test('a cell outside a table whose text is deleted is an empty paragraph', () => {
  const one = new Person('one', draft(cell('x', 'a'), para('b'), { type: 'callout', kids: [cell('x', 'c')] }).export({ mode: 'snapshot' }));
  one.view.dispatch(one.state.tr.delete(one.at('a'), one.at('a', true)));
  one.view.dispatch(one.state.tr.delete(one.at('c'), one.at('c', true)).insert(0, one.binding.schema.node('paragraph', null, one.binding.schema.text('new'))));
  check(one, 'emptied');
  expect(outline(one.state.doc)).toBe('doc(paragraph("new") paragraph() paragraph("b") callout(paragraph()))');
});

test('a copy of a table takes no row that stays for its text', () => {
  const gone = { gone: true };
  const one = new Person('one', draft(table(col('x'), col('y', gone), { ...row(cell('x', 'a', gone), cell('y', 'b', gone)), ...gone }, row(cell('x', 'c')))).export({ mode: 'snapshot' }));
  const ids = outline(one.state.doc, true);
  one.view.dispatch(one.state.tr.insert(one.state.doc.content.size, one.state.doc.child(0)));
  check(one, 'copied');
  expect(plain(one.state.doc).split('\n')).toEqual(['a', 'b', 'c', '', 'a', 'b', 'c', '']);
  expect(outline(one.state.doc, true)).toStartWith(ids.slice(0, -1));
});

test('a paragraph that shows the own text of a block stays as an empty one when its text goes', () => {
  const quote = (text: string, ...kids: Raw[]): Raw => ({ type: 'blockquote', text, kids });
  const one = new Person('one', draft(quote('a', para('b')), quote('c')).export({ mode: 'snapshot' }));
  for (const text of ['a', 'c']) one.view.dispatch(one.state.tr.delete(one.at(text), one.at(text, true)));
  check(one, 'emptied');
  expect(outline(one.state.doc)).toBe('doc(blockquote(paragraph() paragraph("b")) blockquote(paragraph()))');
});
