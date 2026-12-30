// Tables in real views (#1348): what HTML from elsewhere becomes, what the
// clipboard gets, how the cells look, and Tiptap's commands.
import './dom.ts';

import { afterEach, expect, test } from 'bun:test';
import { Editor } from '@tiptap/core';
import { EditorState, NodeSelection, TextSelection } from 'prosemirror-state';
import { EditorView } from 'prosemirror-view';
import { LoroDoc } from 'loro-crdt';

import { bindRichText, CellSelection, type RichTextBinding } from '../dist/index.js';
import { richTextExtensions } from '../dist/tiptap.js';
import { block, grid, outline, p, people, table, text, type Json } from './lib.ts';

const open: { destroy(): void }[] = [];
afterEach(() => {
  for (const one of open.splice(0)) one.destroy();
});

function draftOf(blocks: Json[]): LoroDoc {
  const doc = new LoroDoc();
  doc.import(people(['seed'], blocks)[0]!.doc.export({ mode: 'snapshot' }));
  return doc;
}

interface Open {
  readonly view: EditorView;
  readonly binding: RichTextBinding;
}
function view(...blocks: Json[]): Open {
  const binding = bindRichText({ doc: draftOf(blocks), field: 'body' });
  const place = document.createElement('div');
  document.body.append(place);
  const made = new EditorView(place, { state: EditorState.create({ doc: binding.document(), plugins: binding.plugins() }) });
  open.push(made);
  return { view: made, binding };
}
function check({ view: one, binding }: Open): string {
  expect(outline(binding.document(), true)).toBe(outline(one.state.doc, true));
  one.state.doc.check();
  return outline(one.state.doc).slice(4, -1);
}
const find = (one: EditorView, value: string, end = false): number => {
  let found = -1;
  one.state.doc.descendants((node, pos) => {
    if (found < 0 && node.isText && node.text!.includes(value)) found = pos + node.text!.indexOf(value) + (end ? value.length : 0);
  });
  return found;
};
const select = (one: EditorView, from: number, to = from): void => one.dispatch(one.state.tr.setSelection(TextSelection.create(one.state.doc, from, to)));

/** The table some HTML becomes on an empty page: its flags and columns, and its texts. */
function read(html: string): [string, string] {
  const one = view(p());
  one.view.pasteHTML(html);
  const shows = check(one);
  const { firstChild } = one.view.state.doc;
  const columns = firstChild!.content.content.filter(node => node.type.name === 'tableColumn').map(node => `${node.attrs['align'] ?? '-'}${node.attrs['width'] ?? ''}`);
  const { headerRow, headerColumn } = firstChild!.attrs;
  return [`${firstChild!.type.name}${headerRow ? ' row' : ''}${headerColumn ? ' column' : ''} ${columns.join(' ')}`.trim(), shows.startsWith('table') ? grid(one.view.state.doc) : shows];
}

test('tables from elsewhere', () => {
  expect(read('<table><thead><tr><th>a</th><th>b</th></tr></thead><tbody><tr><td>c</td><td>d</td></tr></tbody></table>')).toEqual(['table row - -', 'a|b\nc|d']);
  expect(read('<table><tr><td>a</td><td>b</td></tr><tr><td>c</td></tr></table>')).toEqual(['table - -', 'a|b\nc|']);
  expect(read('<table><tr><td></td><th>x</th></tr><tr><th>y</th><td>1</td></tr></table>')).toEqual(['table row column - -', '|x\ny|1']);
  expect(read('<table><tr><th>y</th><td>1</td></tr><tr><th>z</th><td>2</td></tr></table>')).toEqual(['table column - -', 'y|1\nz|2']);
  expect(read('<table><caption>t</caption><tr><th>only</th></tr></table>')).toEqual(['table row -', 'only']);
});

test('cells over several rows and columns are filled out', () => {
  expect(read('<table><tr><td colspan="2">a</td><td>b</td></tr><tr><td rowspan="2">c</td><td>d</td><td>e</td></tr><tr><td>f</td><td>g</td></tr></table>')).toEqual([
    'table - - -',
    'a||b\nc|d|e\n|f|g',
  ]);
  expect(read('<table><tr><th colspan="2">a</th></tr><tr><td>b</td><td>c</td></tr></table>')).toEqual(['table row - -', 'a|\nb|c']);
  expect(read('<table><tr><td rowspan="0">a</td><td colspan="x">b</td></tr><tr><td rowspan="99">c</td></tr></table>')).toEqual(['table - -', 'a|b\n|c']);
  // A page that asks for a million columns gets as many as a table has.
  const [columns, texts] = read('<table><tr><td colspan="1000000">a</td><td>b</td></tr><tr><td>c</td></tr></table>');
  expect(columns.split(' ')).toHaveLength(65);
  expect(texts).toMatch(/^a\|+b\nc\|+$/);
});

test('blocks in a cell are its text, line by line', () => {
  expect(read('<table><tr><td><p>a</p><p><b>b</b></p><ul><li>c</li><li>d</li></ul></td><td>e<br>f<br></td></tr><tr><td><h2>g</h2></td><td><br></td></tr></table>')).toEqual([
    'table - -',
    'a/b/c/d|e/f\ng|',
  ]);
  expect(read('<table><tr><td>a<table><tr><td>b</td><td>c</td></tr></table></td><td>d</td></tr></table>')).toEqual(['table - -', 'a/b/c|d']);
  expect(read('<table>\n  <tr>\n    <td>\n      a\n      b\n    </td>\n    <td> </td>\n  </tr>\n</table>')).toEqual(['table - -', 'a b|']);
});

test('the side of a column that all its cells stand at', () => {
  expect(read('<table><tr><th style="text-align: right">a</th><th align="center">b</th><th>c</th></tr><tr><td style="text-align:right">1</td><td align="center">2</td><td align="right">3</td></tr></table>')).toEqual([
    'table row right center -',
    'a|b|c\n1|2|3',
  ]);
  // As a word processor has it, on the paragraph in the cell.
  expect(read('<table><tr><td><p align="right">a</p></td><td><p style="text-align:left">b</p></td></tr></table>')).toEqual(['table right -', 'a|b']);
});

test('no table brings in what a document cannot hold', () => {
  expect(read('<table onclick="x()"><tr><td><a href="javascript:x()">a</a><img src="x" onerror="x()"><script>x()</script></td></tr></table>')).toEqual(['table -', 'a']);
  expect(read('<table></table><p>a</p>')).toEqual(['paragraph', 'paragraph("a")']);
  const context = (value: unknown): string => JSON.stringify(value).replace(/"/g, '&quot;');
  for (const [open, around] of [
    ['1 1', ['table', null]],
    ['0 0', ['table', null, 'tableRow', null]],
    ['2 2', ['tableRow', null, 'tableCell', null]],
    ['1 1', ['table', null, 'tableColumn', null]],
    ['0 0', ['columns', null]],
    ['3 1', ['columns', null, 'column', { width: 'x' }, 'table', null]],
  ] as const) {
    const one = view(p());
    one.view.pasteHTML(`<p data-pm-slice="${open} ${context(around)}">a</p><p>b</p>`);
    const shows = check(one);
    expect(shows).toContain('"a"');
    expect(shows).toContain('"b"');
    one.view.state.doc.descendants(node => {
      if (node.type.name === 'table') expect(node.childCount === 0 || node.lastChild!.childCount > 0).toBe(true);
    });
  }
});

const page = (): Open =>
  view(
    p('top'),
    {
      ...table(['h1', 'h2', 'h3'], ['a', '', 'c'], ['d', 'e', 'f']),
      content: [
        { type: 'tableColumn', attrs: { align: 'right', width: 90 } },
        { type: 'tableColumn' },
        { type: 'tableColumn', attrs: { align: 'center' } },
        ...table(['h1', 'h2', 'h3'], ['a', '', 'c'], ['d', 'e', 'f']).content!.slice(3),
      ],
    },
    p('end'),
  );

test('a table copied and pasted is the same, and a cut one has its ids', () => {
  const from = page();
  const pos = from.view.state.doc.child(0).nodeSize;
  const before = check(from);
  from.view.dispatch(from.view.state.tr.setSelection(NodeSelection.create(from.view.state.doc, pos)));
  const { dom, text: plain } = from.view.serializeForClipboard(from.view.state.selection.content());
  const html = dom.innerHTML;
  expect(plain).toBe('h1\th2\th3\na\t\tc\nd\te\tf');
  expect(html).toContain('<colgroup>');
  expect(html).toMatch(/<th[^>]*style="text-align: right;?"[^>]*>h1<\/th>/);
  expect(html).toMatch(/<td[^>]*>e<\/td>/);
  const to = view(p());
  to.view.pasteHTML(html);
  expect(`paragraph("top") ${check(to)} paragraph("end")`).toBe(before);
  const ids = outline(from.view.state.doc.child(1), true);
  from.view.dispatch(from.view.state.tr.deleteSelection());
  from.view.dispatch(from.view.state.tr.insert(0, from.view.state.schema.node('paragraph')));
  select(from.view, 1);
  from.view.pasteHTML(html);
  check(from);
  expect(outline(from.view.state.doc.child(0), true)).toBe(ids);
});

test('cells copied into a page, a cell and another program', () => {
  const one = page();
  select(one.view, find(one.view, 'a'), find(one.view, 'e'));
  const { dom, text: plain } = one.view.serializeForClipboard(one.view.state.selection.content());
  expect(plain).toBe('a\t\nd\te');
  expect(dom.innerHTML).not.toContain('data-block-id');
  const html = dom.innerHTML;
  const to = view(p('x'), p());
  select(to.view, to.view.state.doc.content.size - 1);
  to.view.pasteHTML(html);
  expect(check(to)).toBe(
    'paragraph("x") table{"headerRow":false,"headerColumn":false}(tableColumn{"align":"right","width":90}() tableColumn() tableRow(tableCell("a") tableCell()) tableRow(tableCell("d") tableCell("e")))',
  );
  select(one.view, find(one.view, 'c'));
  one.view.pasteHTML(html);
  check(one);
  expect(grid(one.view.state.doc)).toBe('h1|h2|h3|\na||a|\nd|e|d|e');
  // What a spreadsheet gives, into a cell.
  select(one.view, find(one.view, 'h1'));
  one.view.pasteHTML('<meta charset="utf-8"><table><colgroup><col width="65"></colgroup><tr><td>1</td><td style="text-align:right">2</td></tr></table>');
  check(one);
  expect(grid(one.view.state.doc)).toBe('1|2|h3|\na||a|\nd|e|d|e');
});

test('text of a cell is copied as text, and text is pasted into one', () => {
  const one = page();
  select(one.view, find(one.view, 'top'), find(one.view, 'top', true));
  select(one.view, find(one.view, 'h2'), find(one.view, 'h2', true));
  const { dom } = one.view.serializeForClipboard(one.view.state.selection.content());
  expect(dom.innerHTML).not.toMatch(/<t[adr]/);
  const to = view(p('xy'));
  select(to.view, 2);
  to.view.pasteHTML(dom.innerHTML);
  expect(check(to)).toBe('paragraph("xh2y")');
  select(one.view, find(one.view, 'e', true));
  one.view.pasteText('1\n2');
  one.view.pasteHTML('<p>3</p><ul><li>4</li></ul>');
  check(one);
  expect(grid(one.view.state.doc)).toBe('h1|h2|h3\na||c\nd|e1/23/4|f');
});

test('headers and sides are written on the cells, and follow the edits', () => {
  const one = page();
  const cells = (): string[] =>
    Array.from(one.view.dom.querySelectorAll<HTMLElement>('td')).map(cell => `${cell.textContent} ${cell.getAttribute('role') ?? '-'} ${cell.style.textAlign || '-'}`);
  expect(cells()).toEqual(['h1 columnheader right', 'h2 columnheader -', 'h3 columnheader center', 'a - right', ' - -', 'c - center', 'd - right', 'e - -', 'f - center']);
  expect(one.view.dom.querySelector('col')!.style.width).toBe('90px');
  const { state } = one.view;
  const pos = state.doc.child(0).nodeSize;
  one.view.dispatch(state.tr.setNodeAttribute(pos, 'headerColumn', true).setNodeAttribute(pos, 'headerRow', false).setNodeAttribute(pos + 1, 'align', null));
  expect(cells()).toEqual(['h1 rowheader -', 'h2 - -', 'h3 - center', 'a rowheader -', ' - -', 'c - center', 'd rowheader -', 'e - -', 'f - center']);
  // Typing draws no other cell again.
  const others = Array.from(one.view.dom.querySelectorAll('td')).slice(1);
  select(one.view, find(one.view, 'h1', true));
  one.view.dispatch(one.view.state.tr.insertText('!'));
  expect(Array.from(one.view.dom.querySelectorAll('td')).slice(1)).toEqual(others);
  expect(cells()[0]).toBe('h1! rowheader -');
});

test('selected cells are marked, and an input method starts in the first', () => {
  const one = page();
  select(one.view, find(one.view, 'a'), find(one.view, 'e'));
  expect(one.view.state.selection).toBeInstanceOf(CellSelection);
  const marked = (): number => one.view.dom.querySelectorAll('td.richtext-selected-cell').length;
  expect(marked()).toBe(4);
  one.view.dom.dispatchEvent(new Event('compositionstart', { bubbles: true }));
  expect(marked()).toBe(0);
  expect(one.view.state.selection.empty).toBe(true);
  check(one);
  expect(grid(one.view.state.doc)).toBe('h1|h2|h3\n||c\n||f');
});

test('columns have their share of the width, and read back', () => {
  const side = block('columns', { ...block('column', p('a')), attrs: { width: 40 } }, block('column', p('b'), table(['c'])));
  const one = view(side, p('x'));
  const dom = one.view.dom.querySelector<HTMLElement>('[data-type="columns"]')!;
  expect(dom.getAttribute('style')).toContain('--richtext-equal: 50');
  expect(dom.children[0]!.getAttribute('style')).toContain('--richtext-share: 40');
  const { dom: html } = one.view.serializeForClipboard(one.view.state.doc.slice(0, one.view.state.doc.child(0).nodeSize));
  const to = view(p());
  to.view.pasteHTML(html.innerHTML);
  expect(check(to)).toBe(outline(one.view.state.doc.child(0)));
  // Text of one column is text elsewhere.
  select(one.view, find(one.view, 'a'), find(one.view, 'a', true));
  const { dom: letter } = one.view.serializeForClipboard(one.view.state.selection.content());
  const other = view(p('xy'));
  select(other.view, 2);
  other.view.pasteHTML(letter.innerHTML);
  expect(check(other)).toBe('paragraph("xay")');
});

test("Tiptap's commands", async () => {
  const binding = bindRichText({ doc: draftOf([p('a'), p()]), field: 'body' });
  const place = document.createElement('div');
  document.body.append(place);
  const editor = new Editor({ element: place, extensions: richTextExtensions(binding) });
  open.push(editor);
  await new Promise(done => setTimeout(done, 5));
  const shows = (): string => {
    expect(outline(binding.document(), true)).toBe(outline(editor.state.doc, true));
    return grid(editor.state.doc);
  };
  expect(editor.can().addRowAfter()).toBe(false);
  expect(editor.chain().setTextSelection(4).insertTable({ rows: 2, columns: 2 }).insertContent('x').run()).toBe(true);
  expect(shows()).toBe('x|\n|');
  expect(editor.can().addRowAfter()).toBe(true);
  editor.chain().addRowBefore().addColumnAfter().goToNextCell().insertContent('y').run();
  expect(shows()).toBe('||\nx|y|\n||');
  editor.chain().moveColumnLeft().moveRowUp().setColumnAlign('center').setColumnWidth(50).toggleHeaderColumn().run();
  expect(shows()).toBe('y|x|\n||\n||');
  expect(outline(editor.state.doc)).toContain('tableColumn{"align":"center","width":50}()');
  // Backspace in an empty cell at the top of a page leaves the cell a cell.
  editor.commands.setTextSelection(find(editor.view, 'y'));
  expect(editor.commands.keyboardShortcut('Backspace')).toBe(true);
  editor.chain().goToCellBelow().keyboardShortcut('Delete').run();
  expect(shows()).toBe('y|x|\n||\n||');
  editor.commands.deleteTable();
  expect(outline(editor.state.doc)).toBe('doc(paragraph("a"))');
  editor.commands.insertColumns();
  editor.commands.addSideColumn();
  expect(outline(editor.state.doc)).toBe('doc(paragraph("a") columns(column(paragraph()) column(paragraph()) column(paragraph())))');
  editor.chain().removeSideColumn().unwrapColumns().run();
  expect(outline(editor.state.doc)).toBe('doc(paragraph("a") paragraph())');
  shows();
});
