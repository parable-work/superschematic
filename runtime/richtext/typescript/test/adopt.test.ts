// Another editor's document as one a RichText field takes (#1348). Whatever
// goes in, the validator every write is held to finds nothing wrong with
// what comes out, and every word that went in is there.
import { readFileSync } from 'node:fs';
import { expect, test } from 'bun:test';
import { LoroDoc, LoroList, LoroMap, LoroText } from 'loro-crdt';
import { ROOT_DOC_KEY, updateLoroToPmState } from 'loro-prosemirror';
import { Schema } from 'prosemirror-model';
import { EditorState } from 'prosemirror-state';

import { checkRichText, type RichTextProblem } from '../../../schema/typescript/src/runtime/richtext/richtext.ts';
import { fromLoroProseMirror, fromProseMirror } from '../dist/adopt.js';
import type { RichTextNode, RichTextSpec } from '../dist/index.js';
import { random } from './lib.ts';

type Json = RichTextNode;

const SPEC: RichTextSpec = {
  blocks: [
    {
      name: 'InvoiceCard',
      content: 'none',
      attrs: {
        type: 'object',
        additionalProperties: false,
        required: ['invoice'],
        properties: { invoice: { type: 'string', minLength: 1, maxLength: 36 }, note: { type: ['string', 'null'], maxLength: 20 }, tags: { type: 'array', items: { type: 'string' } } },
      },
      refs: [{ attr: 'invoice', table: 'Invoice' }],
    },
    {
      name: 'Panel',
      content: 'blocks',
      attrs: { type: 'object', additionalProperties: false, required: ['tone'], properties: { tone: { type: 'string', enum: ['info', 'warning'], default: 'info' } } },
    },
  ],
};

const TABLES = new Set(['table', 'tableColumn', 'tableRow', 'tableCell', 'columns', 'column']);
/** Whether the validator of this checkout knows tables and columns yet. */
const knowsTables = checkRichText({ type: 'doc', content: [{ type: 'table' }, { type: 'columns' }] }).length === 0;

/** What is wrong with a table or a page's columns, by the rules of their shape. */
function shape(node: Json, holder: string, out: string[]): void {
  const { type, content = [], attrs = {} } = node;
  const kinds = content.map(one => one.type);
  const only = (...names: string[]): void => {
    for (const name of Object.keys(attrs)) if (name !== 'id' && !names.includes(name)) out.push(`${type} has ${name}`);
  };
  const whole = (value: unknown, most: number): boolean => value === undefined || (Number.isInteger(value) && (value as number) >= 1 && (value as number) <= most);
  switch (type) {
    case 'table': {
      only('headerRow', 'headerColumn');
      const columns = kinds.filter(kind => kind === 'tableColumn').length;
      const rows = content.slice(columns);
      if (content.length > 0 && (columns < 1 || columns > 64 || rows.length < 1)) out.push(`a table of ${columns} columns and ${rows.length} rows`);
      if (kinds.slice(0, columns).some(kind => kind !== 'tableColumn') || rows.some(row => row.type !== 'tableRow')) out.push(`a table holds ${kinds}`);
      for (const row of rows) if ((row.content ?? []).length !== columns) out.push(`a row of ${(row.content ?? []).length} cells in ${columns} columns`);
      for (const name of ['headerRow', 'headerColumn']) if (!['boolean', 'undefined'].includes(typeof attrs[name])) out.push(`${name} is ${attrs[name]}`);
      break;
    }
    case 'tableColumn':
      only('align', 'width');
      if (holder !== 'table' || content.length > 0) out.push('a tableColumn out of place');
      if (![undefined, 'left', 'center', 'right'].includes(attrs['align'] as string)) out.push(`align is ${attrs['align']}`);
      if (!whole(attrs['width'], 10000)) out.push(`width is ${attrs['width']}`);
      break;
    case 'tableRow':
      only();
      if (holder !== 'table' || kinds.some(kind => kind !== 'tableCell')) out.push('a tableRow out of place');
      break;
    case 'tableCell':
      only();
      if (holder !== 'tableRow' || kinds.some(kind => !['text', 'hardBreak', 'mention'].includes(kind))) out.push(`a tableCell holds ${kinds}`);
      break;
    case 'columns':
      only();
      if (kinds.some(kind => kind !== 'column')) out.push(`columns hold ${kinds}`);
      break;
    case 'column':
      only('width');
      if (holder !== 'columns') out.push('a column out of place');
      if (!whole(attrs['width'], 100)) out.push(`width is ${attrs['width']}`);
      break;
  }
  for (const one of content) shape(one, type, out);
}

/** A document with its tables and columns as lists of the same depth and size, for a validator that knows neither. */
function withoutTables(node: Json): Json {
  const content = node.content?.map(withoutTables);
  if (!TABLES.has(node.type)) return { ...node, ...(content ? { content } : {}) };
  const id = node.attrs?.['id'];
  const type = { table: 'bulletList', columns: 'bulletList', tableCell: 'paragraph' }[node.type] ?? 'listItem';
  return { type, ...(id === undefined ? {} : { attrs: { id } }), ...(content ? { content } : {}) };
}

function problems(document: Json, spec?: RichTextSpec): (RichTextProblem | string)[] {
  const schema = { type: ['object', 'null'], 'x-rich-text': spec ?? { blocks: [] } } as Parameters<typeof checkRichText>[1];
  const shapes: string[] = [];
  shape(document, '', shapes);
  return [...shapes, ...checkRichText(knowsTables ? document : withoutTables(document), schema)];
}

/** The document of an editor's nodes, held to the validator. */
function adopt(json: unknown, spec?: RichTextSpec): readonly Json[] {
  const document = fromProseMirror(json, spec);
  expect(problems(document, spec)).toEqual([]);
  // What is a document already stays as it is.
  expect(fromProseMirror(document, spec)).toEqual(document);
  return document.content!;
}

const doc = (...content: unknown[]) => ({ type: 'doc', content });
const text = (words: string, ...marks: (string | object)[]) => ({
  type: 'text',
  text: words,
  ...(marks.length > 0 ? { marks: marks.map(mark => (typeof mark === 'string' ? { type: mark } : mark)) } : {}),
});
const of = (type: string, ...content: unknown[]) => ({ type, content: content.map(one => (typeof one === 'string' ? text(one) : one)) });
const p = (...content: unknown[]) => of('paragraph', ...content);
const br = { type: 'hardBreak' };
const link = (href: string, more: object = {}) => ({ type: 'link', attrs: { href, ...more } });
const same = (value: unknown) => value as Json[];

test('the names of either spelling', () => {
  const camel = doc(
    { type: 'heading', attrs: { level: 2, textAlign: 'left' }, content: [text('Terms')] },
    p(text('strong', 'bold'), text(' and '), text('slanted', 'italic'), br, text('code', 'code')),
    of('bulletList', of('listItem', p('one'), of('orderedList', of('listItem', p('two'))))),
    of('blockquote', p('said')),
    { type: 'codeBlock', attrs: { language: 'ts' }, content: [text('let a;\nlet b;')] },
    { type: 'horizontalRule' },
    { type: 'image', attrs: { src: 'https://example.com/a.png', alt: 'A', title: null } },
  );
  const snake = doc(
    { type: 'heading', attrs: { level: 2 }, content: [text('Terms')] },
    p(text('strong', 'strong'), text(' and '), text('slanted', 'em'), { type: 'hard_break' }, text('code', 'code')),
    of('bullet_list', of('list_item', p('one'), { type: 'ordered_list', attrs: { order: 1 }, content: [of('list_item', p('two'))] })),
    of('blockquote', p('said')),
    { type: 'code_block', attrs: { params: 'ts' }, content: [text('let a;\nlet b;')] },
    { type: 'horizontal_rule' },
    { type: 'image', attrs: { src: 'https://example.com/a.png', alt: 'A', title: null } },
  );
  const { attrs: _, ...list } = { attrs: {}, ...of('orderedList', of('listItem', p('two'))) };
  const want = (ordered: object) => [
    { type: 'heading', attrs: { level: 2 }, content: [text('Terms')] },
    p(text('strong', 'bold'), text(' and '), text('slanted', 'italic'), br, text('code', 'code')),
    of('bulletList', of('listItem', p('one'), ordered)),
    of('blockquote', p('said')),
    { type: 'codeBlock', attrs: { language: 'ts' }, content: [text('let a;\nlet b;')] },
    { type: 'horizontalRule' },
    { type: 'image', attrs: { src: 'https://example.com/a.png', alt: 'A' } },
  ];
  expect(adopt(camel)).toEqual(same(want(list)));
  expect(adopt(snake)).toEqual(same(want({ ...list, attrs: { start: 1 } })));
});

test('what is no document', () => {
  for (const none of [null, undefined, {}, [], '', { type: 'doc' }, { type: 'doc', content: null }, 'x'.repeat(0)]) expect(adopt(none)).toEqual([]);
  expect(adopt('A line.')).toEqual(same([p('A line.')]));
  expect(adopt([p('one'), 'two'])).toEqual(same([p('one'), p('two')]));
  expect(adopt(p('alone'))).toEqual(same([p('alone')]));
  expect(fromProseMirror({ ...doc(p('v')), attrs: { version: 1, other: 2 } })).toEqual({ type: 'doc', attrs: { version: 1 }, content: same([p('v')]) } as never);
});

test('marks and attributes a document does not take', () => {
  const marked = p(
    text('a', { type: 'textStyle', attrs: { color: 'red' } }, 'highlight', 'strong', 'bold'),
    text('b', link('javascript:alert(1)')),
    text('c', link('java\nscript:alert(1)')),
    text('d', link('http:')),
    text('e', link('/terms', { target: '_blank', rel: 'noopener', class: null })),
    text('f', { type: 'comment', attrs: { thread: 't1' } }, { type: 'comment', attrs: { thread: 't2' } }, { type: 'comment', attrs: { thread: 't1' } }, { type: 'comment', attrs: { commentId: 'x' } }),
    text('g\0h\ud800'),
  );
  expect(adopt(doc({ ...marked, attrs: { textAlign: 'center', id: 'p1', class: 'lead' } }))).toEqual(
    same([
      {
        type: 'paragraph',
        attrs: { id: 'p1' },
        content: [
          text('a', 'bold'),
          text('bcd'),
          text('e', link('/terms')),
          text('f', { type: 'comment', attrs: { thread: 't1' } }, { type: 'comment', attrs: { thread: 't2' } }),
          text('gh\ufffd'),
        ],
      },
    ]),
  );
  // An id is one block's, and a level one of six.
  expect(adopt(doc({ ...p('a'), attrs: { id: 'x' } }, { ...p('b'), attrs: { id: 'x' } }, { ...p('c'), attrs: { id: 'y'.repeat(65) } }))).toEqual(
    same([{ ...p('a'), attrs: { id: 'x' } }, p('b'), p('c')]),
  );
  expect(adopt(doc({ type: 'heading', attrs: { level: 9 }, content: [text('deep')] }, { type: 'heading', attrs: { level: 'x' }, content: [text('none')] }))).toEqual(
    same([{ type: 'heading', attrs: { level: 6 }, content: [text('deep')] }, of('heading', 'none')]),
  );
  // Code takes no mark but a comment, and no line break.
  expect(adopt(doc(of('codeBlock', text('a', 'bold'), br, text('b', { type: 'comment', attrs: { thread: 't' } }))))).toEqual(
    same([of('codeBlock', text('a\n'), text('b', { type: 'comment', attrs: { thread: 't' } }))]),
  );
});

test('images in a line of text', () => {
  const image = (src: string, alt?: string) => ({ type: 'image', attrs: { src, ...(alt === undefined ? {} : { alt }) } });
  const a = image('https://example.com/a.png', 'A');
  expect(adopt(doc({ ...p('before ', a, ' after'), attrs: { id: 'x' } }, p(a), of('heading', a, 'Title'), p(a, ' ', a)))).toEqual(
    same([{ ...p('before '), attrs: { id: 'x' } }, a, p(' after'), a, a, of('heading', 'Title'), a, a]),
  );
  // An address a document cannot hold leaves the words.
  expect(adopt(doc(image('data:image/png;base64,AAAA', 'A chart'), image('blob:x'), p('see ', image('data:x', 'a chart'), '.')))).toEqual(same([p('A chart'), p('see a chart.')]));
  expect(adopt(doc({ type: 'image', attrs: { attachment: 'f1', alt: 'kept' } }, { type: 'image', attrs: { src: '/a.png', attachment: 'f1' } }))).toEqual(
    same([
      { type: 'image', attrs: { attachment: 'f1', alt: 'kept' } },
      { type: 'image', attrs: { src: '/a.png' } },
    ]),
  );
  expect(adopt(doc(image('/a:', '\u{1f600}'.repeat(1001))))).toEqual(same([image('/a:', '\u{1f600}'.repeat(1000))]));
});

test('lists nested wrongly', () => {
  const li = (...content: unknown[]) => of('listItem', ...content);
  // A list right in a list belongs to the item before it.
  expect(adopt(doc(of('bulletList', li(p('one')), of('bulletList', li(p('under one'))), li(p('two')))))).toEqual(
    same([of('bulletList', li(p('one'), of('bulletList', li(p('under one')))), li(p('two')))]),
  );
  expect(adopt(doc(of('ul', li(p('x'))), of('bulletList', of('orderedList', li(p('first'))))))).toEqual(
    same([of('bulletList', li(p('x'))), of('bulletList', li(of('orderedList', li(p('first')))))]),
  );
  // What is no item becomes one, and an item with no list gets one.
  expect(adopt(doc(of('bulletList', 'words', text(' more', 'bold'), p('a line'), li('bare')), li(p('lost')), li(p('too')), p('end')))).toEqual(
    same([of('bulletList', li(p('words', text(' more', 'bold'))), li(p('a line')), li(p('bare'))), of('bulletList', li(p('lost')), li(p('too'))), p('end')]),
  );
  // Boxes make a task list, by either way of writing them.
  const task = (checked: boolean | null, words: string) => ({ type: 'list_item', attrs: { checked }, content: [p(words)] });
  const done = (checked: boolean, words: string) => ({ type: 'taskItem', attrs: { checked }, content: [p(words)] });
  expect(adopt(doc({ type: 'bullet_list', attrs: { id: 'l' }, content: [task(null, 'plain'), task(true, 'done'), task(false, 'open'), task(null, 'plain again')] }))).toEqual(
    same([
      { ...of('bulletList', li(p('plain'))), attrs: { id: 'l' } },
      of('taskList', done(true, 'done'), done(false, 'open')),
      of('bulletList', li(p('plain again'))),
    ]),
  );
  expect(adopt(doc(of('taskList', { type: 'taskItem', attrs: { checked: true }, content: [p('a')] }, li(p('b'))), of('orderedList', task(true, 'c'))))).toEqual(
    same([of('taskList', done(true, 'a'), of('taskItem', p('b'))), of('orderedList', li(p('c')))]),
  );
});

test('nodes a document has no block for', () => {
  expect(
    adopt(
      doc(
        of('details', of('detailsSummary', 'More'), of('detailsContent', p('hidden'), p('words'))),
        { type: 'accordion', attrs: { title: 'Questions' }, content: [p('answer')] },
        of('section', 'bare ', of('footnote', 'note'), ' words'),
        { type: 'youtube', attrs: { src: 'https://example.com/v/1', width: 640 } },
        { type: 'blockMath', attrs: { latex: 'x^2' } },
        p('so ', { type: 'inlineMath', attrs: { latex: 'y' } }, ' ', { type: 'emoji', attrs: { name: 'smile' } }, ' ', { type: 'mention', attrs: { id: 'u1', label: 'Ann' } }, ' ', {
          type: 'mention',
          attrs: { table: 'Page', key: 'p1', label: 'x' },
        }),
        { type: 'spacer', attrs: { height: 3 } },
      ),
    ),
  ).toEqual(
    same([
      of('toggle', p('More'), p('hidden'), p('words')),
      p('Questions'),
      p('answer'),
      p('bare note words'),
      p(text('https://example.com/v/1', link('https://example.com/v/1'))),
      p('x^2'),
      p('so y :smile: @Ann ', { type: 'mention', attrs: { table: 'Page', key: 'p1' } }),
    ]),
  );
});

test("a project's own blocks", () => {
  const card = { type: 'InvoiceCard', attrs: { invoice: 'i1', note: 'x'.repeat(21), color: 'red', id: 'c' } };
  const nodes = doc(card, { type: 'InvoiceCard', attrs: { note: 'no invoice', label: 'Card' } }, { type: 'Panel', attrs: { tone: 'loud' }, content: [text('inside')] });
  const want = same([{ type: 'InvoiceCard', attrs: { id: 'c', invoice: 'i1' } }, p('Card'), { type: 'Panel', attrs: { tone: 'info' }, content: [p('inside')] }]);
  expect(adopt(nodes, SPEC)).toEqual(want);
  // The field's JSON Schema does as well as what its x-rich-text holds.
  const schema = { type: 'object', 'x-rich-text': SPEC } as NonNullable<Parameters<typeof checkRichText>[1]>;
  expect(fromProseMirror(nodes, schema).content).toEqual(want);
  expect(adopt(nodes)).toEqual(same([p('Card'), p('inside')]));
});

test('tables', () => {
  const cell = (words: string, attrs?: object) => ({ type: 'tableCell', ...(attrs ? { attrs } : {}), content: [p(words)] });
  const head = (words: string, attrs?: object) => ({ ...cell(words, attrs), type: 'tableHeader' });
  const row = (...cells: unknown[]) => of('tableRow', ...cells);
  const c = (...content: unknown[]) => (content.length > 0 ? of('tableCell', ...content) : { type: 'tableCell' });
  const column = (attrs?: object) => ({ type: 'tableColumn', ...(attrs ? { attrs } : {}) });

  expect(
    adopt(
      doc(
        of(
          'table',
          row(head('Item', { colspan: 1, rowspan: 1, colwidth: [120] }), head('Price', { align: 'right', colwidth: null })),
          row(cell('Tea'), cell('3', { align: 'right' })),
        ),
      ),
    ),
  ).toEqual(same([{ type: 'table', attrs: { headerRow: true }, content: [column({ width: 120 }), column({ align: 'right' }), row(c('Item'), c('Price')), row(c('Tea'), c('3'))] }]));

  // Spans are filled out, and a short row too; a first column of headers is one.
  expect(
    adopt(doc(of('table', row(head('a', { rowspan: 2 }), cell('b', { colspan: 2, colwidth: [10, 20.4] })), row(cell('c')), row(head('d'))))),
  ).toEqual(
    same([{ type: 'table', attrs: { headerColumn: true }, content: [column(), column({ width: 10 }), column({ width: 20 }), row(c('a'), c('b'), c()), row(c(), c('c'), c()), row(c('d'), c(), c())] }]),
  );

  // A cell's blocks are its lines. A caption stands before the table.
  const full = {
    type: 'table_cell',
    content: [
      p('one'),
      of('bullet_list', of('list_item', p('two')), of('list_item', p('three'))),
      of('code_block', 'x\ny'),
      { type: 'image', attrs: { src: 'https://example.com/a.png', alt: 'chart' } },
      { type: 'horizontal_rule' },
    ],
  };
  expect(adopt(doc(of('table', of('tableCaption', 'Prices'), of('tableBody', of('table_row', full, 'loose')))))).toEqual(
    same([
      p('Prices'),
      of('table', column(), column(), row(c('one', br, 'two', br, 'three', br, text('x', 'code'), br, text('y', 'code'), br, text('chart', link('https://example.com/a.png'))), c('loose'))),
    ]),
  );
  expect(adopt(doc(of('table'), of('table', of('tableRow')), of('tableRow', cell('alone'))))).toEqual(same([{ type: 'table' }, of('table', column(), row(c())), p('alone')]));

  // 64 columns at most: the rest is in the last cell.
  const [wide] = adopt(doc(of('table', row(...Array.from({ length: 70 }, (_, i) => cell(`c${i}`))))));
  expect(wide!.content!.length).toBe(65);
  expect(wide!.content![64]!.content![63]).toEqual(same([c('c63', br, 'c64', br, 'c65', br, 'c66', br, 'c67', br, 'c68', br, 'c69')])[0]!);

  // The document's own table, and a page's columns, come back as they are.
  adopt(doc({ type: 'table', attrs: { id: 't', headerRow: false }, content: [column({ align: 'center' }), column({ width: 80 }), row(c('a'), c(br)), row(c(), c('b'))] }));
  expect(adopt(doc(of('columns', { type: 'column', attrs: { width: 40 }, content: [p('left')] }, p('stray'), { type: 'column', attrs: { width: 0.5 }, content: [p('right')] }), of('column', p('alone'))))).toEqual(
    same([of('columns', { type: 'column', attrs: { width: 40 }, content: [p('left')] }, of('column', p('stray')), of('column', p('right'))), p('alone')]),
  );
});

test("the bounds of a document hold, and the text stays", () => {
  let deep: unknown = p('core');
  for (let i = 0; i < 40; i++) deep = of(i % 3 === 0 ? 'bulletList' : 'blockquote', i % 3 === 0 ? of('listItem', p(`l${i}`), deep) : deep);
  expect(said(adopt(doc(deep)))).toEqual([...Array.from({ length: 14 }, (_, i) => `l${39 - 3 * i}`), 'core']);

  let deeper: unknown = p('core');
  for (let i = 0; i < 5000; i++) deeper = of('blockquote', deeper, ...(i % 1000 === 0 ? [p(`q${i}`)] : []));
  expect(said(adopt(doc(deeper)))).toEqual(['core', 'q0', 'q1000', 'q2000', 'q3000', 'q4000']);

  const many = adopt(doc(...Array.from({ length: 15000 }, (_, i) => p(`p${i}`))));
  expect(many.length).toBe(10000);
  expect(said(many)).toEqual(Array.from({ length: 15000 }, (_, i) => `p${i}`));
  const rows = Array.from({ length: 300 }, (_, r) => of('tableRow', ...Array.from({ length: 70 }, (_, i) => of('tableCell', p(`r${r}c${i}`)))));
  expect(said(adopt(doc(p('before'), of('table', ...rows)))).length).toBe(1 + 300 * 70);
});

/** The words of nodes, in order. */
function said(nodes: readonly Json[]): string[] {
  let out = '';
  const walk = (node: Json): void => {
    if (node.type === 'text') out += node.text;
    node.content?.forEach(walk);
    if (node.type !== 'text') out += ' ';
  };
  nodes.forEach(walk);
  return out.split(/\s+/).filter(Boolean);
}

test('any nodes at all make a document, with every word that was in them', () => {
  const NAMES = [
    'paragraph', 'heading', 'codeBlock', 'code_block', 'blockquote', 'callout', 'toggle', 'details', 'detailsSummary', 'bulletList', 'bullet_list', 'orderedList',
    'taskList', 'listItem', 'list_item', 'taskItem', 'horizontalRule', 'image', 'file', 'table', 'tableRow', 'table_row', 'tableCell', 'tableHeader', 'tableColumn', 'columns',
    'column', 'hardBreak', 'mention', 'emoji', 'tableBody', 'widget', 'InvoiceCard', 'Panel', 'doc', '', 'constructor', '__proto__',
  ]; // prettier-ignore
  const MARK_NAMES = ['bold', 'strong', 'em', 'link', 'comment', 'rowLink', 'code', 'highlight', 'toString'];
  const VALUES = [null, true, false, 0, 1, 2, 3, 7, 1.5, 1e400, -1, 'left', 'x', '', 'a'.repeat(70), 'https://example.com', '/x', '//x', 'javascript:x', 'http:', 'info', '\ud800', 'n\0', [1], ['a'], [null], {}, { a: 1 }, 't1'];
  const ATTRS = ['id', 'level', 'start', 'order', 'checked', 'open', 'src', 'href', 'attachment', 'alt', 'title', 'language', 'params', 'colspan', 'rowspan', 'colwidth', 'align', 'width', 'headerRow', 'headerColumn', 'thread', 'table', 'key', 'icon', 'name', 'invoice', 'tone', 'note', 'tags', 'version'];
  for (let seed = 1; seed <= 1000; seed++) {
    const rnd = random(seed);
    const words: string[] = [];
    const pick = <T>(of: readonly T[]): T => of[rnd(of.length)]!;
    const attrs = () => Object.fromEntries(Array.from({ length: rnd(5) }, () => [pick(ATTRS), pick(VALUES)]));
    const make = (depth: number): unknown => {
      const roll = rnd(20);
      if (roll === 0) return pick([null, 3, [], {}, true]);
      if (roll < 6 || depth > 5) {
        words.push(`w${words.length}w`);
        const marks = Array.from({ length: rnd(4) }, () => (rnd(8) === 0 ? pick(VALUES) : { type: pick(MARK_NAMES), attrs: rnd(4) === 0 ? pick(VALUES) : attrs() }));
        return { type: rnd(10) === 0 ? 'span' : 'text', text: `${words.at(-1)} `, marks };
      }
      return { type: pick(NAMES), attrs: rnd(5) === 0 ? pick(VALUES) : attrs(), marks: rnd(9) === 0 ? [{ type: 'bold' }] : undefined, content: Array.from({ length: rnd(5) }, () => make(depth + 1)) };
    };
    const json = doc(...Array.from({ length: 1 + rnd(4) }, () => make(0)));
    const document = fromProseMirror(json, SPEC);
    const wrong = problems(document, SPEC);
    if (wrong.length > 0) throw new Error(`seed ${seed}: ${JSON.stringify(wrong)} in ${JSON.stringify(document)} of ${JSON.stringify(json)}`);
    const held = said(document.content!).join(' ').match(/w\d+w/g) ?? [];
    const inOrder = !JSON.stringify(json).includes('"table"');
    if (JSON.stringify(inOrder ? held : held.sort()) !== JSON.stringify(inOrder ? words : words.sort())) throw new Error(`seed ${seed}: ${held} of ${words}`);
    if (JSON.stringify(fromProseMirror(document, SPEC)) !== JSON.stringify(document)) throw new Error(`seed ${seed}: a document does not stay as it is`);
  }
});

test('every document the validators take says the same', () => {
  const cases: { name: string; spec: { 'x-rich-text': RichTextSpec }; value: Json; problems: unknown[] }[] = JSON.parse(
    readFileSync(new URL('../../../schema/testdata/richtext/validate.json', import.meta.url), 'utf8'),
  );
  // Without what says nothing: a null, and content and marks of none.
  const bare = (value: unknown): unknown => {
    if (Array.isArray(value)) return value.map(bare);
    if (typeof value !== 'object' || value === null) return value;
    const members = Object.entries(value).filter(([, member]) => member !== null);
    return Object.fromEntries(
      members.map(([name, member]) => [name, bare(member)] as const).filter(([name, member]) => !['content', 'marks', 'attrs'].includes(name) || Object.keys(member as object).length > 0),
    );
  };
  let taken = 0;
  for (const { name, spec, value, problems: wrong } of cases) {
    const document = fromProseMirror(value, spec);
    expect([name, problems(document, spec['x-rich-text'])]).toEqual([name, []]);
    if (value === null || wrong.length > 0) continue;
    expect([name, bare(document)]).toEqual([name, bare(value)]);
    taken++;
  }
  expect(taken).toBeGreaterThan(15);
});

const other = new Schema({
  nodes: {
    doc: { content: 'block+' },
    paragraph: { content: 'inline*', group: 'block', attrs: { textAlign: { default: null } } },
    heading: { content: 'inline*', group: 'block', attrs: { level: { default: 1 } } },
    bullet_list: { content: 'list_item+', group: 'block' },
    list_item: { content: 'paragraph block*' },
    table: { content: 'table_row+', group: 'block' },
    table_row: { content: '(table_cell | table_header)+' },
    table_cell: { content: 'block+', attrs: { colspan: { default: 1 }, rowspan: { default: 1 }, colwidth: { default: null } } },
    table_header: { content: 'block+', attrs: { colspan: { default: 1 }, rowspan: { default: 1 }, colwidth: { default: null } } },
    image: { inline: true, group: 'inline', attrs: { src: {}, alt: { default: null } } },
    text: { group: 'inline' },
  },
  marks: { strong: {}, em: {}, link: { attrs: { href: {}, title: { default: null } } }, highlight: { attrs: { color: {} } } },
});

/** What its plugin sets from the schema. */
const STYLES = Object.fromEntries(Object.keys(other.marks).map(mark => [mark, { expand: 'after' as const }]));

test('a draft loro-prosemirror wrote', () => {
  const content = [
    { type: 'heading', attrs: { level: 2 }, content: [text('Plan')] },
    p(text('Read '), text('the brief', 'strong', link('https://example.com/brief')), text(' now', { type: 'highlight', attrs: { color: 'red' } }), { type: 'image', attrs: { src: '/a.png', alt: 'a chart' } }, text('.')),
    of('bullet_list', of('list_item', p('one'), of('bullet_list', of('list_item', p('two'))))),
    of('table', of('table_row', of('table_header', p('Item')), of('table_header', p('Price'))), of('table_row', { type: 'table_cell', attrs: { colspan: 2 }, content: [p('Tea'), p('3')] })),
  ];
  const state = EditorState.create({ doc: other.nodeFromJSON(doc(...content)) });
  const draft = new LoroDoc();
  draft.configTextStyle(STYLES);
  updateLoroToPmState(draft as never, new Map(), state);
  // As another person's copy has it, through the bytes a server keeps.
  const copy = new LoroDoc();
  copy.import(draft.export({ mode: 'snapshot' }));
  const document = fromLoroProseMirror(copy.getMap(ROOT_DOC_KEY));
  expect(problems(document)).toEqual([]);
  expect(document).toEqual(fromProseMirror(state.doc.toJSON()));
  expect(document.content).toEqual(
    same([
      { type: 'heading', attrs: { level: 2 }, content: [text('Plan')] },
      p('Read ', text('the brief', 'bold', link('https://example.com/brief')), ' now'),
      { type: 'image', attrs: { src: '/a.png', alt: 'a chart' } },
      p('.'),
      of('bulletList', of('listItem', p('one'), of('bulletList', of('listItem', p('two'))))),
      {
        type: 'table',
        attrs: { headerRow: true },
        content: [
          { type: 'tableColumn' },
          { type: 'tableColumn' },
          of('tableRow', of('tableCell', 'Item'), of('tableCell', 'Price')),
          of('tableRow', of('tableCell', 'Tea', br, '3'), { type: 'tableCell' }),
        ],
      },
    ]),
  );
});

test('a draft of maps, lists and texts as the layout has them', () => {
  const draft = new LoroDoc();
  expect(fromLoroProseMirror(draft.getMap('doc'))).toEqual({ type: 'doc', content: [] });
  draft.configTextStyle(STYLES);
  const root = draft.getMap('doc');
  root.set('nodeName', 'doc');
  const paragraph = root.setContainer('children', new LoroList()).insertContainer(0, new LoroMap());
  paragraph.set('nodeName', 'paragraph');
  paragraph.setContainer('attributes', new LoroMap()).set('textAlign', 'center');
  const run = paragraph.setContainer('children', new LoroList()).insertContainer(0, new LoroText());
  run.applyDelta([{ insert: 'a' }, { insert: 'b', attributes: { em: {} } }, { insert: 'c', attributes: { link: { href: '/c' } } }]);
  expect(fromLoroProseMirror(root)).toEqual({ type: 'doc', content: same([p('a', text('b', 'italic'), text('c', link('/c')))]) });
});
