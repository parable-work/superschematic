// The commands and the keys of a table and of blocks side by side (#1348),
// each held to what the draft says after it and to a grid that is whole.
import { expect, test } from 'bun:test';
import { baseKeymap, chainCommands, toggleMark } from 'prosemirror-commands';
import { Fragment, Slice, type Node as ProseNode } from 'prosemirror-model';
import { NodeSelection, TextSelection, type Command } from 'prosemirror-state';

import * as rich from '../dist/index.js';
import { CellSelection, richTextKeys } from '../dist/index.js';
import { block, grid, outline, p, people, plain, sync, table, text, type Json, type Person } from './lib.ts';
import { check } from './random.ts';

const page = (...blocks: Json[]): Person => people(['one'], blocks)[0]!;
const abc = (): Person => page(p('top'), table(['a', 'b', 'c'], ['d', 'e', 'f'], ['g', 'h', 'i']), p('end'));

function full(one: Person): void {
  one.state.doc.descendants(node => {
    if (node.type.name !== 'table') return !node.isTextblock;
    const columns = node.content.content.filter(part => part.type.name === 'tableColumn').length;
    node.forEach((part, _, i) => {
      expect(part.type.name).toBe(i < columns ? 'tableColumn' : 'tableRow');
      if (i >= columns) expect(part.childCount).toBe(columns);
    });
    return false;
  });
}

/** Runs a command, and holds the page to the draft. */
function run(one: Person, command: Command, does = true): void {
  // Asked without a dispatch, a command says whether it has a place.
  expect(command(one.state, undefined, one.view as never)).toBe(does);
  expect(one.run(command)).toBe(does);
  check(one, 'after a command');
  full(one);
}
function press(one: Person, key: string): boolean {
  const keys = richTextKeys(one.binding.schema);
  const base = (baseKeymap as Record<string, Command>)[key];
  const command = keys[key] && base ? chainCommands(keys[key], base) : (keys[key] ?? base)!;
  const did = one.run(command);
  check(one, key);
  full(one);
  return did;
}
/** Selects from one text to another, as the pointer does. */
function drag(one: Person, from: string, to: string): void {
  one.select(one.at(from), one.at(to, true));
}
const cursor = (one: Person): string => {
  const { $from, empty } = one.state.selection;
  expect(empty).toBe(true);
  return `${$from.parent.type.name}:${$from.parent.textBetween(0, $from.parentOffset)}|${$from.parent.textBetween(0, $from.parent.content.size).slice($from.parentOffset)}`;
};
const at = (one: Person, value: string, end = false): Person => (one.select(one.at(value, end)), one);

test('a table is put in the place of an empty line, or after the block', () => {
  const one = page(p('a'), p());
  one.select(one.state.doc.content.size - 1);
  run(one, rich.insertTable({ rows: 2, columns: 2 }));
  expect(outline(one.state.doc)).toBe(
    'doc(paragraph("a") table{"headerRow":true,"headerColumn":false}(tableColumn() tableColumn() tableRow(tableCell() tableCell()) tableRow(tableCell() tableCell())))',
  );
  one.type('x');
  expect(grid(one.state.doc)).toBe('x|\n|');
  run(one, rich.insertTable(), false);
  at(one, 'a');
  run(one, rich.insertTable({ headerRow: false }));
  expect(one.state.doc.childCount).toBe(3);
  expect(one.state.doc.child(1).childCount).toBe(6);
  expect(one.state.doc.child(1).attrs['headerRow']).toBe(false);
  for (const size of [{ rows: 0 }, { columns: 65 }, { rows: 1.5 }]) expect(rich.insertTable(size)(at(one, 'a').state)).toBe(false);
});

test('a table after a block in a list and after an image', () => {
  const one = page(block('bulletList', block('listItem', p('a'))), { type: 'image', attrs: { src: '/a.png' } });
  at(one, 'a');
  run(one, rich.insertTable({ rows: 1, columns: 1 }));
  expect(outline(one.state.doc)).toContain('listItem(paragraph("a") table');
  one.view.dispatch(one.state.tr.setSelection(NodeSelection.create(one.state.doc, one.state.doc.content.size - 1)));
  run(one, rich.insertTable({ rows: 1, columns: 1 }));
  expect(one.state.doc.child(2).type.name).toBe('table');
});

test('rows', () => {
  const one = at(abc(), 'e');
  run(one, rich.addRowBefore);
  expect(grid(one.state.doc)).toBe('a|b|c\n||\nd|e|f\ng|h|i');
  run(one, rich.addRowAfter);
  expect(grid(one.state.doc)).toBe('a|b|c\n||\nd|e|f\n||\ng|h|i');
  expect(cursor(one)).toBe('tableCell:|e');
  run(one, rich.moveRowDown);
  expect(grid(one.state.doc)).toBe('a|b|c\n||\n||\nd|e|f\ng|h|i');
  expect(cursor(one)).toBe('tableCell:|e');
  run(one, rich.moveRowDown);
  run(one, rich.moveRowDown, false);
  run(one, rich.moveRowUp);
  expect(grid(one.state.doc)).toBe('a|b|c\n||\n||\nd|e|f\ng|h|i');
  run(one, rich.deleteRow);
  expect(grid(one.state.doc)).toBe('a|b|c\n||\n||\ng|h|i');
  expect(cursor(one)).toBe('tableCell:h|');
  drag(one, 'b', 'h');
  run(one, rich.deleteRow);
  expect(outline(one.state.doc)).toBe('doc(paragraph("top") paragraph("end"))');
  expect(cursor(one)).toBe('paragraph:top|');
  run(one, rich.addRowAfter, false);
});

test('columns', () => {
  const one = at(abc(), 'e');
  run(one, rich.addColumnBefore);
  run(one, rich.addColumnAfter);
  expect(grid(one.state.doc)).toBe('a||b||c\nd||e||f\ng||h||i');
  run(one, rich.moveColumnRight);
  expect(grid(one.state.doc)).toBe('a|||b|c\nd|||e|f\ng|||h|i');
  expect(cursor(one)).toBe('tableCell:|e');
  run(one, rich.moveColumnRight);
  run(one, rich.moveColumnRight, false);
  run(one, rich.moveColumnLeft);
  run(one, rich.deleteColumn);
  expect(grid(one.state.doc)).toBe('a|||c\nd|||f\ng|||i');
  expect(cursor(one)).toBe('tableCell:f|');
  drag(one, 'd', 'f');
  run(one, rich.deleteColumn);
  expect(outline(one.state.doc)).toBe('doc(paragraph("top") paragraph("end"))');
});

test('several rows and columns at once', () => {
  const one = abc();
  drag(one, 'b', 'e');
  run(one, rich.moveRowDown);
  expect(grid(one.state.doc)).toBe('g|h|i\na|b|c\nd|e|f');
  expect(one.state.selection).toBeInstanceOf(CellSelection);
  run(one, rich.moveRowDown, false);
  drag(one, 'd', 'e');
  run(one, rich.moveColumnRight);
  expect(grid(one.state.doc)).toBe('i|g|h\nc|a|b\nf|d|e');
  run(one, rich.deleteColumn);
  expect(grid(one.state.doc)).toBe('i\nc\nf');
  drag(one, 'i', 'c');
  run(one, rich.deleteRow);
  expect(grid(one.state.doc)).toBe('f');
});

test('no more than 64 columns', () => {
  const one = page(table(Array.from({ length: 64 }, (_, i) => `n${i};`)), p('x'));
  at(one, 'n5;');
  run(one, rich.addColumnAfter, false);
  run(one, rich.deleteColumn);
  run(one, rich.addColumnBefore);
  run(one, rich.addColumnBefore, false);
});

test('headers, sides and widths', () => {
  const one = at(abc(), 'e');
  const said = (): string => outline(one.state.doc).split('tableRow')[0]!;
  run(one, rich.toggleHeaderRow);
  run(one, rich.toggleHeaderColumn);
  expect(said()).toContain('table{"headerRow":false,"headerColumn":true}');
  run(one, rich.setColumnAlign('right'));
  run(one, rich.setColumnWidth(120));
  expect(said()).toContain('(tableColumn() tableColumn{"align":"right","width":120}() tableColumn()');
  drag(one, 'a', 'b');
  run(one, rich.setColumnAlign(null));
  run(one, rich.setColumnWidth(80));
  expect(said()).toContain('(tableColumn{"width":80}() tableColumn{"width":80}() tableColumn()');
  run(one, rich.setColumnWidth(0), false);
  run(one, rich.setColumnWidth(1.5), false);
  run(one, rich.setColumnAlign('top' as never), false);
  run(at(one, 'top'), rich.setColumnAlign('left'), false);
});

test('Tab and Shift-Tab go from cell to cell, and the last cell gets a row', () => {
  const one = at(abc(), 'c');
  press(one, 'Tab');
  expect(cursor(one)).toBe('tableCell:d|');
  press(one, 'Shift-Tab');
  expect(cursor(one)).toBe('tableCell:c|');
  at(one, 'i');
  press(one, 'Tab');
  one.type('new');
  expect(grid(one.state.doc)).toBe('a|b|c\nd|e|f\ng|h|i\nnew||');
  at(one, 'a');
  expect(press(one, 'Shift-Tab')).toBe(true);
  expect(cursor(one)).toBe('tableCell:|a');
  // In a list the keys are the table's, not the item's.
  const two = page(block('bulletList', block('listItem', p('x')), block('listItem', p('y'), table(['a', 'b']))));
  at(two, 'a');
  press(two, 'Tab');
  expect(cursor(two)).toBe('tableCell:b|');
});

test('Enter goes to the cell below, and from the last row out of the table', () => {
  const one = at(abc(), 'b');
  press(one, 'Enter');
  press(one, 'Enter');
  expect(cursor(one)).toBe('tableCell:h|');
  const { doc } = one.state;
  press(one, 'Enter');
  expect(cursor(one)).toBe('paragraph:|end');
  expect(one.state.doc).toBe(doc);
  const two = at(page(table(['a'])), 'a');
  press(two, 'Enter');
  two.type('after');
  expect(outline(two.state.doc)).toMatch(/\)\) paragraph\("after"\)\)$/);
});

test('Shift-Enter is a line break', () => {
  const one = at(abc(), 'e', true);
  press(one, 'Shift-Enter');
  one.type('2');
  expect(grid(one.state.doc)).toBe('a|b|c\nd|e/2|f\ng|h|i');
});

test('Backspace and Delete at the edge of a cell join nothing', () => {
  const one = at(abc(), 'e');
  const { doc } = one.state;
  expect(press(one, 'Backspace')).toBe(true);
  at(one, 'e', true);
  expect(press(one, 'Delete')).toBe(true);
  at(one, 'a');
  expect(press(one, 'Backspace')).toBe(true);
  expect(one.state.doc).toBe(doc);
  // Within the text the browser deletes, and the key is not taken from it.
  at(one, 'e', true);
  expect(press(one, 'Backspace')).toBe(false);
});

test('Backspace takes an empty table away', () => {
  const one = page(p('top'), table(['', ''], ['', '']), p('end'));
  one.select(one.at('top', true) + 6);
  expect(cursor(one)).toBe('tableCell:|');
  press(one, 'Backspace');
  expect(outline(one.state.doc)).toBe('doc(paragraph("top") paragraph() paragraph("end"))');
  expect(cursor(one)).toBe('paragraph:|');
  one.run(rich.undo);
  check(one, 'undone');
  expect(grid(one.state.doc)).toBe('|\n|');
});

test('Backspace after a table and Delete before one', () => {
  const one = at(abc(), 'end');
  press(one, 'Backspace');
  expect(one.state.selection).toBeInstanceOf(NodeSelection);
  press(one, 'Backspace');
  expect(outline(one.state.doc)).toBe('doc(paragraph("top") paragraph("end"))');
  const two = at(abc(), 'top', true);
  press(two, 'Delete');
  expect(two.state.selection).toBeInstanceOf(NodeSelection);
  const three = page(table(['a']), p());
  three.select(three.state.doc.content.size - 1);
  press(three, 'Backspace');
  expect(three.state.selection).toBeInstanceOf(NodeSelection);
  expect(three.state.doc.childCount).toBe(1);
});

test('arrows at the edge of a table with nothing beyond make a line there', () => {
  for (const [key, spot, end, first] of [
    ['ArrowUp', 'b', false, true],
    ['ArrowLeft', 'a', false, true],
    ['ArrowDown', 'h', true, false],
    ['ArrowRight', 'i', true, false],
  ] as const) {
    const one = page(table(['a', 'b', 'c'], ['d', 'e', 'f'], ['g', 'h', 'i']));
    at(one, spot, end);
    expect(press(one, key)).toBe(true);
    expect(cursor(one)).toBe('paragraph:|');
    expect(one.state.doc.child(first ? 0 : 1).type.name).toBe('paragraph');
    // To a line that is there the browser goes itself, but for up and down.
    const two = at(abc(), spot, end);
    const sideways = key === 'ArrowLeft' || key === 'ArrowRight';
    expect(press(two, key)).toBe(!sideways);
    if (!sideways) expect(cursor(two)).toBe(first ? 'paragraph:top|' : 'paragraph:|end');
    expect(two.state.doc.childCount).toBe(3);
  }
  const three = at(page(table(['a', 'b'])), 'a', true);
  expect(press(three, 'ArrowRight')).toBe(false);
  const four = at(page(table(['a']), block('horizontalRule')), 'a', true);
  press(four, 'ArrowDown');
  expect((four.state.selection as NodeSelection).node.type.name).toBe('horizontalRule');
});

test('arrows up and down keep to a column, and go into a table and out of it', () => {
  const one = at(abc(), 'top', true);
  const path = (key: string): string => (press(one, key), cursor(one).replace(/^\w+:/, ''));
  expect(['a', 'd', 'g', 'end'].map(() => path('ArrowDown'))).toEqual(['|a', '|d', '|g', '|end']);
  expect(path('ArrowUp')).toBe('g|');
  at(one, 'f');
  expect(path('ArrowUp')).toBe('c|');
  at(one, 'f');
  expect(path('ArrowDown')).toBe('|i');
  // Between lines of text it is the browser's.
  const two = at(page(p('a'), p('b')), 'a', true);
  expect(press(two, 'ArrowDown')).toBe(false);
});

test('a selection from cell to cell is of the cells', () => {
  const one = abc();
  drag(one, 'b', 'f');
  expect(one.state.selection).toBeInstanceOf(CellSelection);
  expect(grid(one.state.selection.content().content.firstChild!.type.schema.topNodeType.create(null, one.state.selection.content().content))).toBe('b|c\ne|f');
  press(one, 'Backspace');
  expect(grid(one.state.doc)).toBe('a||\nd||\ng|h|i');
  expect(one.state.selection).toBeInstanceOf(CellSelection);
  one.type('x');
  expect(grid(one.state.doc)).toBe('a|x|\nd||\ng|h|i');
  one.run(rich.undo);
  one.run(rich.undo);
  check(one, 'undone');
  expect(grid(one.state.doc)).toBe('a|b|c\nd|e|f\ng|h|i');
  // From a later cell to an earlier one, and over a text already there.
  one.select(one.at('i'), one.at('e'));
  one.type('yz');
  check(one, 'typed');
  expect(grid(one.state.doc)).toBe('a|b|c\nd|yz|\ng||');
  drag(one, 'a', 'g');
  one.run(toggleMark(one.binding.schema.marks['bold']!));
  check(one, 'bold');
  expect(outline(one.state.doc).match(/<bold>/g)).toHaveLength(3);
  drag(one, 'a', 'g');
  press(one, 'Tab');
  expect(cursor(one)).toBe('tableCell:|');
});

test('all cells emptied, a second Backspace takes the table', () => {
  const one = abc();
  drag(one, 'a', 'i');
  press(one, 'Backspace');
  expect(grid(one.state.doc)).toBe('||\n||\n||');
  press(one, 'Delete');
  expect(outline(one.state.doc)).toBe('doc(paragraph("top") paragraph() paragraph("end"))');
});

test('Shift and an arrow take a row or a column more, and past the edge the table', () => {
  const one = abc();
  drag(one, 'e', 'f');
  press(one, 'Shift-ArrowDown');
  const cells = (): string => (one.state.selection as unknown as { ranges: readonly { $from: { parent: ProseNode } }[] }).ranges.map(range => range.$from.parent.textContent).join('');
  expect(cells()).toBe('efhi');
  press(one, 'Shift-ArrowLeft');
  expect(cells()).toBe('eh');
  press(one, 'Shift-ArrowUp');
  press(one, 'Shift-ArrowUp');
  expect(cells()).toBe('be');
  press(one, 'Shift-ArrowUp');
  expect(one.state.selection).toBeInstanceOf(TextSelection);
  one.type('x');
  check(one, 'typed');
  expect(outline(one.state.doc)).toBe('doc(paragraph("topx") paragraph("end"))');
});

test('a selection from outside a table into it is of all of it', () => {
  const one = abc();
  one.select(one.at('top') + 1, one.at('b'));
  expect(one.state.selection.to).toBe(one.at('i', true));
  press(one, 'Backspace');
  expect(outline(one.state.doc)).toBe('doc(paragraph("t") paragraph("end"))');
  expect(cursor(one)).toBe('paragraph:t|');
  const two = abc();
  two.select(two.at('h'), two.at('end') + 1);
  expect(two.state.selection.from).toBe(two.at('a'));
  two.type('x');
  check(two, 'typed');
  expect(outline(two.state.doc)).toBe('doc(paragraph("top") paragraph("xnd"))');
  const three = page(table(['a', 'b']), p('mid'), table(['c', 'd']), p('end'));
  three.select(three.at('b'), three.at('c'));
  three.type('x');
  check(three, 'typed');
  expect(outline(three.state.doc)).toBe('doc(paragraph("x") paragraph("end"))');
  three.run(rich.undo);
  check(three, 'undone');
  expect(grid(three.state.doc)).toBe('a|b\nc|d');
  // With Shift-ArrowUp it lets go of the table again.
  const four = abc();
  four.select(four.at('top') + 1, four.at('b'));
  press(four, 'Shift-ArrowUp');
  expect([four.state.selection.from, four.state.selection.to]).toEqual([four.at('top') + 1, four.at('top', true)]);
  press(four, 'Shift-ArrowUp');
});

test('an edit that would cut a row short leaves the grid whole', () => {
  const inside = (one: Person): number => one.at('a') - 5;
  // Each deletes a stretch of the document no selection of ours covers.
  const cuts: [string, (one: Person) => [number, number], string][] = [
    ['one cell', one => [one.at('e') - 1, one.at('e', true) + 1], 'a|b|c\nd||f\ng|h|i'],
    ['from a cell to another row', one => [one.at('e'), one.at('g', true)], 'a|b|c\nd||i/h'],
    ['from the text before to a cell', one => [one.at('top') + 1, one.at('e', true)], '||f\ng|h|i'],
    ['a column by itself', one => [inside(one) + 1, inside(one) + 2], 'a|c\nd|f\ng|i'],
    ['every column', one => [inside(one), inside(one) + 3], 'a|b|c\nd|e|f\ng|h|i'],
    ['every row', one => [inside(one) + 3, one.at('i', true) + 2], ''],
  ];
  for (const [name, range, shows] of cuts) {
    const one = abc();
    one.view.dispatch(one.state.tr.delete(...range(one)));
    check(one, name);
    full(one);
    expect([name, grid(one.state.doc)]).toEqual([name, shows]);
    one.run(rich.undo);
    check(one, `${name}, undone`);
    expect([name, grid(one.state.doc)]).toEqual([name, 'a|b|c\nd|e|f\ng|h|i']);
  }
});

test('a block put into a cell goes after the table, and a cell cut in two is one', () => {
  for (const [at, end] of [['e', false], ['e', true], ['a', false], ['i', true], ['i', false]] as const) {
    const one = abc();
    const ids = outline(one.state.doc.child(1), true);
    one.select(one.at(at, end));
    one.view.dispatch(one.state.tr.replaceSelectionWith(one.binding.schema.node('image', { src: '/a.png' })));
    check(one, at);
    full(one);
    expect(outline(one.state.doc.child(1), true)).toBe(ids);
    expect(one.state.doc.content.content.map(node => node.type.name)).toEqual(['paragraph', 'table', 'image', 'paragraph']);
    one.run(rich.undo);
    check(one, 'undone');
    expect(one.state.doc.childCount).toBe(3);
    expect(outline(one.state.doc.child(1), true)).toBe(ids);
  }
  // In the middle of a text, over a selection, and in a table of one cell.
  const two = page(table(['ab', 'c']), p());
  two.select(two.at('b'));
  two.view.dispatch(two.state.tr.replaceSelectionWith(two.binding.schema.node('horizontalRule')));
  check(two, 'middle');
  expect(outline(two.state.doc)).toMatch(/tableRow\(tableCell\("ab"\) tableCell\("c"\)\)\) horizontalRule\(\) paragraph\(\)\)$/);
  const three = page(table(['ab']));
  three.select(three.at('b'));
  three.view.dispatch(three.state.tr.replaceSelectionWith(three.binding.schema.node('horizontalRule')));
  check(three, 'one cell');
  expect(outline(three.state.doc)).toMatch(/tableRow\(tableCell\("ab"\)\)\) horizontalRule\(\)\)$/);
  const four = page(table(['ab', 'c'], ['d', 'e']));
  four.view.dispatch(four.state.tr.split(four.at('b')));
  check(four, 'split');
  expect(grid(four.state.doc)).toBe('a/b|c\nd|e');
});

const paste = (one: Person, slice: Slice): boolean => {
  const done = one.state.plugins.some(plugin => plugin.props.handlePaste?.call(plugin, one.view as never, null as never, slice, null as never));
  if (!done) one.view.dispatch(one.state.tr.replaceSelection(slice));
  check(one, 'pasted');
  full(one);
  return done;
};
const slice = (one: Person, ...blocks: Json[]): Slice => new Slice(Fragment.fromArray(blocks.map(json => one.binding.schema.nodeFromJSON(json))), 0, 0);

test('blocks pasted into a cell are its text, and an image goes after the table', () => {
  const one = at(abc(), 'e', true);
  paste(one, slice(one, p('1'), block('bulletList', block('listItem', p(text('2', 'bold')))), block('codeBlock', '3\n4')));
  expect(grid(one.state.doc)).toBe('a|b|c\nd|e1/2/3/4|f\ng|h|i');
  one.type('!');
  expect(grid(one.state.doc)).toContain('4!');
  paste(one, slice(one, { type: 'image', attrs: { src: '/a.png' } }));
  expect(outline(one.state.doc)).toContain(')) image{"src":"/a.png"}() paragraph("end")');
});

test('cells pasted into a cell fill the cells from there on', () => {
  const one = at(abc(), 'e');
  paste(one, slice(one, table(['1', '2', '3'], ['4', '', '6'], ['7', '8', '9'])));
  expect(grid(one.state.doc)).toBe('a|b|c|\nd|1|2|3\ng|4||6\n|7|8|9');
  expect(one.state.selection).toBeInstanceOf(CellSelection);
  // One cell is its text.
  at(one, 'a', true);
  paste(one, slice(one, table(['z'])));
  expect(grid(one.state.doc)).toContain('az|b|c|');
  // Beside another block the table is text like the rest.
  at(one, 'g', true);
  paste(one, slice(one, p('x'), table(['y', 'z'])));
  expect(grid(one.state.doc)).toContain('gx/y/z|4');
  // Outside of a table it is a table.
  at(one, 'end', true);
  expect(paste(one, slice(one, table(['1', '2'])))).toBe(false);
  expect(outline(one.state.doc).match(/table\{/g)).toHaveLength(2);
});

test('more cells than a table may have columns', () => {
  const one = at(page(table(Array.from({ length: 63 }, (_, i) => `n${i};`))), 'n62;');
  paste(one, slice(one, table(['1', '2', '3'])));
  expect(grid(one.state.doc)).toEndWith('|1|2');
});

test('blocks side by side', () => {
  const one = page(p('a'), p());
  one.select(one.state.doc.content.size - 1);
  run(one, rich.insertColumns(3));
  one.type('x');
  expect(outline(one.state.doc)).toBe('doc(paragraph("a") columns(column(paragraph("x")) column(paragraph()) column(paragraph())))');
  run(one, rich.addSideColumn);
  one.type('y');
  expect(outline(one.state.doc)).toBe('doc(paragraph("a") columns(column(paragraph("x")) column(paragraph("y")) column(paragraph()) column(paragraph())))');
  run(one, rich.removeSideColumn);
  expect(outline(one.state.doc)).toBe('doc(paragraph("a") columns(column(paragraph("x") paragraph("y")) column(paragraph()) column(paragraph())))');
  expect(cursor(one)).toBe('paragraph:y|');
  one.select(one.state.doc.content.size - 3);
  run(one, rich.removeSideColumn);
  one.select(one.state.doc.content.size - 3);
  run(one, rich.removeSideColumn);
  expect(outline(one.state.doc)).toBe('doc(paragraph("a") paragraph("x") paragraph("y"))');
  run(one, rich.removeSideColumn, false);
  run(one, rich.unwrapColumns, false);
  for (const count of [1, 13, 2.5]) run(one, rich.insertColumns(count), false);
});

test('the first column taken away, and all of them', () => {
  const side = block('columns', { ...block('column', p('a')), attrs: { width: 20 } }, { ...block('column', p('b')), attrs: { width: 50 } }, block('column', p()), block('column', p('c'), p('d')));
  const one = at(page(side), 'a');
  run(one, rich.removeSideColumn);
  expect(outline(one.state.doc)).toBe('doc(columns(column{"width":50}(paragraph("a") paragraph("b")) column(paragraph()) column(paragraph("c") paragraph("d"))))');
  run(one, rich.unwrapColumns);
  expect(outline(one.state.doc)).toBe('doc(paragraph("a") paragraph("b") paragraph("c") paragraph("d"))');
  one.run(rich.undo);
  one.run(rich.undo);
  check(one, 'undone');
  expect(outline(one.state.doc)).toBe(`doc(${outline(side)})`);
  const two = page(block('columns', block('column', p()), block('column', p())));
  two.select(3);
  run(two, rich.unwrapColumns);
  expect(outline(two.state.doc)).toBe('doc(paragraph())');
});

test('Enter, Backspace and Tab in a column stay in it', () => {
  const one = page(block('columns', block('column', p('a')), block('column', p('b'))));
  at(one, 'b');
  press(one, 'Backspace');
  expect(outline(one.state.doc)).toBe('doc(columns(column(paragraph("a")) column(paragraph("b"))))');
  at(one, 'a', true);
  press(one, 'Enter');
  press(one, 'Enter');
  one.type('x');
  expect(outline(one.state.doc)).toBe('doc(columns(column(paragraph("a") paragraph() paragraph("x")) column(paragraph("b"))))');
});

test('undo takes back one\'s own rows and columns, whatever others added since', () => {
  const [one, two] = people(['one', 'two'], [table(['a', 'b'], ['c', 'd'])]) as [Person, Person];
  const both = (note: string): string => {
    sync([one, two]);
    sync([one, two]);
    for (const person of [one, two]) {
      check(person, note);
      full(person);
    }
    expect(outline(one.state.doc, true)).toBe(outline(two.state.doc, true));
    return grid(one.state.doc);
  };
  at(one, 'a');
  run(one, rich.addColumnAfter);
  at(two, 'c');
  run(two, rich.addRowAfter);
  expect(both('added')).toBe('a||b\nc||d\n||');
  one.run(rich.undo);
  expect(both('a column undone')).toBe('a|b\nc|d\n|');
  one.run(rich.redo);
  expect(both('and made again')).toBe('a||b\nc||d\n||');
  // A column another person types in is no longer only mine to take back.
  two.select(two.at('a', true) + 2);
  two.type('new');
  expect(both('typed')).toBe('a|new|b\nc||d\n||');
  one.run(rich.undo);
  expect(both('kept')).toBe('a|new|b\nc||d\n||');
  // A row deleted comes back with a cell for the column that came since.
  at(one, 'c');
  run(one, rich.deleteRow);
  at(two, 'b');
  run(two, rich.addColumnAfter);
  expect(both('deleted')).toBe('a|new|b|\n|||');
  one.run(rich.undo);
  expect(both('back')).toBe('a|new|b|\nc||d|\n|||');
  // A move goes back, and what was typed in the row stays.
  at(one, 'c');
  run(one, rich.moveRowUp);
  two.type('!', two.at('c', true));
  expect(both('moved')).toBe('c!||d|\na|new|b|\n|||');
  one.run(rich.undo);
  expect(both('moved back')).toBe('a|new|b|\nc!||d|\n|||');
});

test('undo of a table another person has typed in leaves it', () => {
  const [one, two] = people(['one', 'two'], [p('a'), p()]) as [Person, Person];
  one.select(one.state.doc.content.size - 1);
  run(one, rich.insertTable({ rows: 1, columns: 2 }));
  sync([one, two]);
  two.select(two.at('a', true) + 6);
  two.type('x');
  sync([one, two]);
  expect(grid(one.state.doc)).toBe('x|');
  one.run(rich.undo);
  check(one, 'undone');
  expect(grid(one.state.doc)).toBe('x|');
});
