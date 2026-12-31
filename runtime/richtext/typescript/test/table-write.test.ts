// What an edit of a table writes to the draft, and how the edits of two
// people merge (#1348). The commands are in tables.test.ts.
import { expect, test } from 'bun:test';
import type { LoroText } from 'loro-crdt';
import type { Node as ProseNode } from 'prosemirror-model';

import { cell, col, draft, para, row, table, type Raw } from './draft.ts';
import { block, outline, p, people, Person, plain, sync, text, type Json } from './lib.ts';
import { check } from './random.ts';

const grid = (...rows: string[][]): Json => block('table', ...rows[0]!.map(() => block('tableColumn')), ...rows.map(cells => block('tableRow', ...cells.map(one => block('tableCell', ...(one ? [one] : []))))));
const T = 'table{"headerRow":false,"headerColumn":false}';
const repairs = (person: Person): number => (person.binding as unknown as { repairs: number }).repairs;

/** The tree as it is stored, a line a block, with short names for the ids. */
function stored(person: Person): string {
  interface Shallow {
    readonly id: string;
    readonly children: readonly Shallow[];
  }
  const tree = person.doc.getTree('body');
  const names = new Map<string, string>();
  const name = (id: string): string => names.get(id) ?? (names.set(id, `#${names.size}`), names.get(id)!);
  const lines: string[] = [];
  const walk = (nodes: readonly Shallow[], indent: string): void => {
    for (const { id, children } of nodes) {
      const data = tree.getNodeByID(id as never)!.data.toJSON() as Record<string, unknown>;
      name(id);
      lines.push(`${indent}${name(id)} ${data['type']}${data['gone'] ? ' gone' : ''}${data['column'] ? ` ${name(data['column'] as string)}` : ''} ${JSON.stringify(data['text'])}`);
      walk(children, `${indent}  `);
    }
  };
  walk(tree.getShallowValue() as unknown as Shallow[], '');
  return lines.join('\n');
}

const open = (...blocks: Raw[]): Person => new Person('one', draft(...blocks).export({ mode: 'snapshot' }));

/** The table in a document and the position before it. */
function tableOf(person: Person): { node: ProseNode; pos: number } {
  let found: { node: ProseNode; pos: number } | undefined;
  person.state.doc.descendants((node, pos) => {
    if (node.type.name === 'table') found ??= { node, pos };
    return found === undefined;
  });
  return found!;
}

/** Puts another table in the place of the first, as one edit. */
function become(person: Person, change: (columns: ProseNode[], rows: ProseNode[]) => (ProseNode | ProseNode[])[]): void {
  const { node, pos } = tableOf(person);
  const parts = node.content.content;
  const columns = parts.filter(one => one.type.name === 'tableColumn');
  const next = change(columns, parts.slice(columns.length)).flat();
  person.view.dispatch(person.state.tr.replaceWith(pos + 1, pos + node.nodeSize - 1, next));
}
const makes = (person: Person) => {
  const { schema } = person.binding;
  return {
    column: (): ProseNode => schema.node('tableColumn'),
    cell: (value = ''): ProseNode => schema.node('tableCell', null, value ? schema.text(value) : undefined),
    row: (...values: string[]): ProseNode => schema.node('tableRow', null, values.map(value => schema.node('tableCell', null, value ? schema.text(value) : undefined))),
    with: (one: ProseNode, change: (cells: ProseNode[]) => ProseNode[]): ProseNode => one.copy(schema.node('tableRow', null, change([...one.content.content])).content),
  };
};
function settle(all: Person[]): string {
  const sent = all.map(one => one.sent);
  sync(all);
  sync(all);
  all.forEach((one, i) => {
    expect(one.sent).toBe(sent[i]!);
    check(one, one.name);
  });
  const shown = new Set(all.map(one => outline(one.state.doc, true)));
  expect(shown.size).toBe(1);
  return outline(all[0]!.state.doc);
}

test('a table written, and a letter in one cell', () => {
  const [one] = people(['one'], [grid(['a', ''], ['c', 'd'])]) as [Person];
  const before = stored(one);
  expect(before).toBe(
    ['#0 table ""', '  #1 tableColumn ""', '  #2 tableColumn ""', '  #3 tableRow ""', '    #4 tableCell #1 "a"', '    #5 tableCell #2 ""', '  #6 tableRow ""', '    #7 tableCell #1 "c"', '    #8 tableCell #2 "d"'].join('\n'),
  );
  one.type('x', one.at('d', true));
  check(one, 'typed');
  expect(stored(one)).toBe(before.replace('"d"', '"dx"'));
  expect(one.sent).toBe(1);
});

test('a row added is one row and its cells, and a column a column and a cell in each row', () => {
  const [one] = people(['one'], [grid(['a', 'b'], ['c', 'd'])]) as [Person];
  const before = stored(one);
  become(one, (columns, rows) => [columns, rows[0]!, makes(one).row('', 'n'), rows[1]!]);
  check(one, 'a row');
  expect(stored(one)).toBe(
    before.replace('  #6 tableRow ""\n    #7 tableCell #1 "c"\n    #8 tableCell #2 "d"', '  #6 tableRow ""\n    #7 tableCell #1 ""\n    #8 tableCell #2 "n"\n  #9 tableRow ""\n    #10 tableCell #1 "c"\n    #11 tableCell #2 "d"'),
  );
  const make = makes(one);
  become(one, (columns, rows) => [columns[0]!, make.column(), columns[1]!, rows.map(row => make.with(row, ([a, b]) => [a!, make.cell('m'), b!]))]);
  check(one, 'a column');
  expect(stored(one)).toBe(
    [
      '#0 table ""',
      '  #1 tableColumn ""',
      '  #2 tableColumn ""',
      '  #3 tableColumn ""',
      ...['a b', ' n', 'c d'].flatMap((texts, i) => {
        const at = 4 + i * 4;
        const [left, right] = texts.split(' ');
        return [`  #${at} tableRow ""`, `    #${at + 1} tableCell #1 "${left}"`, `    #${at + 2} tableCell #3 "${right}"`, `    #${at + 3} tableCell #2 "m"`];
      }),
    ].join('\n'),
  );
  expect(repairs(one)).toBe(0);
});

test('a column and a row that move take no cell along', () => {
  const [one] = people(['one'], [grid(['a', 'b'], ['c', 'd'])]) as [Person];
  const cells = (): string => stored(one).split('\n').filter(line => line.includes('tableCell')).map(line => line.replace(/#\d+/g, '')).join();
  const before = cells();
  const make = makes(one);
  become(one, (columns, rows) => [[...columns].reverse(), rows.map(row => make.with(row, all => all.reverse()))]);
  check(one, 'a column');
  expect(outline(one.state.doc)).toBe(`doc(${T}(tableColumn() tableColumn() tableRow(tableCell("b") tableCell("a")) tableRow(tableCell("d") tableCell("c"))))`);
  expect(cells()).toBe(before);
  become(one, (columns, rows) => [columns, [...rows].reverse()]);
  check(one, 'a row');
  expect(outline(one.state.doc)).toBe(`doc(${T}(tableColumn() tableColumn() tableRow(tableCell("d") tableCell("c")) tableRow(tableCell("b") tableCell("a"))))`);
  expect(repairs(one)).toBe(0);
});

test('a column whose node changes place under rows that do not: the cells follow the grid', () => {
  const [one] = people(['one'], [grid(['a', 'b'], ['c', 'd'])]) as [Person];
  become(one, (columns, rows) => [[...columns].reverse(), rows]);
  check(one, 'swapped');
  expect(plain(one.state.doc).split('\n')).toEqual(['a', 'b', 'c', 'd']);
  expect(repairs(one)).toBe(0);
});

test('a cell taken to another row, and a cell without its id', () => {
  const [one] = people(['one'], [grid(['a', 'b'], ['c', 'd'])]) as [Person];
  const make = makes(one);
  become(one, (columns, [first, second]) => [columns, make.with(first!, ([, b]) => [make.cell(), b!]), make.with(second!, ([c]) => [c!, first!.child(0)])]);
  check(one, 'moved');
  expect(outline(one.state.doc)).toContain('tableRow(tableCell() tableCell("b")) tableRow(tableCell("c") tableCell("a"))');
  const ids = outline(one.state.doc, true);
  become(one, (columns, rows) => [columns, rows.map(row => make.with(row, all => all.map(one => make.cell(one.textContent))))]);
  check(one, 'no ids');
  expect(outline(one.state.doc, true)).toBe(ids);
  expect(repairs(one)).toBe(0);
});

test('a row deleted, emptied and marked with its cells, comes back as itself', () => {
  const [one] = people(['one'], [grid(['a'], ['b'])]) as [Person];
  const before = outline(one.state.doc, true);
  const { node } = tableOf(one);
  become(one, (columns, rows) => [columns, rows[0]!]);
  check(one, 'gone');
  expect(stored(one)).toContain('tableRow gone ""\n    #5 tableCell gone #1 ""');
  become(one, () => [node.content.content as ProseNode[]]);
  check(one, 'back');
  expect(outline(one.state.doc, true)).toBe(before);
  expect(stored(one)).not.toContain('gone');
});

test('a row and a column added at once leave a cell nobody made, which two people can type in', () => {
  const [one, two] = people(['one', 'two'], [grid(['a'])]) as [Person, Person];
  become(one, (columns, rows) => [columns, rows, makes(one).row('r')]);
  const make = makes(two);
  become(two, (columns, rows) => [columns, make.column(), rows.map(row => make.with(row, all => [...all, make.cell('c')]))]);
  expect(settle([one, two])).toBe(`doc(${T}(tableColumn() tableColumn() tableRow(tableCell("a") tableCell("c")) tableRow(tableCell("r") tableCell())))`);
  const corner = (person: Person): number => {
    let last = 0;
    person.state.doc.descendants((node, pos) => {
      if (node.type.name === 'tableCell') last = pos + 1;
    });
    return last;
  };
  // The cursor stands in it while another is the first to type there.
  one.select(corner(one));
  two.type('xy', corner(two));
  check(two, 'typed');
  expect(settle([one, two])).toContain('tableCell("xy")');
  expect(one.state.selection.$from.parent.textContent).toBe('xy');
  expect(one.state.selection.$from.parentOffset).toBe(0);

  const [three, four] = people(['three', 'four'], [grid(['a'])]) as [Person, Person];
  become(three, (columns, rows) => [columns, rows, makes(three).row('r')]);
  become(four, (columns, rows) => [columns, makes(four).column(), rows.map(row => makes(four).with(row, all => [...all, makes(four).cell('c')]))]);
  settle([three, four]);
  three.type('left', corner(three));
  four.type('right', corner(four));
  const both = settle([three, four]);
  expect(both).toMatch(/tableCell\("(left|right)" hardBreak\(\) "(left|right)"\)/);
  // The next to edit it writes it all to one cell.
  four.type('!', corner(four));
  expect(settle([three, four])).toMatch(/tableCell\("!(left|right)" hardBreak\(\) "(left|right)"\)/);
  expect(stored(four).split('\n').filter(line => line.includes('tableCell gone'))).toHaveLength(1);
  expect(repairs(three) + repairs(four)).toBe(0);
});

test('a row, a column and a table deleted under what another types', () => {
  const [one, two] = people(['one', 'two'], [grid(['a', 'b'], ['c', 'd'])]) as [Person, Person];
  become(one, (columns, rows) => [columns, rows[0]!]);
  two.type('new', two.at('d', true));
  expect(settle([one, two])).toBe(`doc(${T}(tableColumn() tableColumn() tableRow(tableCell("a") tableCell("b")) tableRow(tableCell() tableCell("new"))))`);
  const make = makes(one);
  become(one, (columns, rows) => [columns[0]!, rows.map(row => make.with(row, ([first]) => [first!]))]);
  two.type('er', two.at('new', true));
  expect(settle([one, two])).toBe(`doc(${T}(tableColumn() tableColumn() tableRow(tableCell("a") tableCell()) tableRow(tableCell() tableCell("er"))))`);
  // The row still shows once its text is taken out: the one who did it has the row.
  one.view.dispatch(one.state.tr.delete(one.at('er'), one.at('er', true)));
  expect(settle([one, two])).toBe(`doc(${T}(tableColumn() tableColumn() tableRow(tableCell("a") tableCell()) tableRow(tableCell() tableCell())))`);
  expect(repairs(one) + repairs(two)).toBe(0);
  const { node, pos } = tableOf(one);
  one.view.dispatch(one.state.tr.delete(pos, pos + node.nodeSize));
  two.type('kept', two.at('a', true));
  expect(settle([one, two])).toBe('doc(paragraph("kept"))');
});

test('a row moves while another types in it, and a column while a row is added', () => {
  const [one, two] = people(['one', 'two'], [grid(['a', 'b'], ['c', 'd'])]) as [Person, Person];
  become(one, (columns, rows) => [columns, [...rows].reverse()]);
  two.type('x', two.at('a', true));
  expect(settle([one, two])).toContain('tableRow(tableCell("c") tableCell("d")) tableRow(tableCell("ax") tableCell("b"))');
  const make = makes(one);
  become(one, (columns, rows) => [[...columns].reverse(), rows.map(row => make.with(row, all => all.reverse()))]);
  become(two, (columns, rows) => [columns, rows, makes(two).row('l', 'r')]);
  expect(settle([one, two])).toContain('tableRow(tableCell("d") tableCell("c")) tableRow(tableCell("b") tableCell("ax")) tableRow(tableCell("r") tableCell("l"))');
});

test('columns and rows that stand in the other order in the tree', () => {
  const one = open(table(row(cell('x', 'a')), row(cell('x', 'b')), row(cell('x', 'c')), row(cell('x', 'd')), col('x')));
  become(one, (columns, [a, b, c, d]) => [columns, a!, c!, b!, d!]);
  check(one, 'a row moved');
  expect(plain(one.state.doc).split('\n')).toEqual(['a', 'c', 'b', 'd']);
  const make = makes(one);
  become(one, (columns, rows) => [columns, make.column(), rows.map(row => make.with(row, all => [...all, make.cell(`${row.textContent}2`)]))]);
  check(one, 'a column added');
  expect(plain(one.state.doc).split('\n')).toEqual(['a', 'a2', 'c', 'c2', 'b', 'b2', 'd', 'd2']);
  expect(repairs(one)).toBe(0);
});

test('a table with a missing and a doubled cell, a gone row with text and a stray is not written to with another block', () => {
  const one = open(
    para('p'),
    { ...table(col('x', { gone: true, text: 'own' }), col('y'), row(cell('x', 'a'), cell('x', 'b')), { ...row(cell('y', 'c', { gone: true }), cell('w', 'd')), gone: true }), text: 'table' },
    para('q'),
  );
  const before = stored(one);
  one.type('1', one.at('p', true));
  one.view.dispatch(one.state.tr.split(one.at('q')));
  one.view.dispatch(one.state.tr.insert(0, one.binding.schema.node('heading', { level: 2 })));
  check(one, 'typed around it');
  expect(repairs(one)).toBe(0);
  const lines = (all: string): string[] => all.split('\n').filter(line => /table|own|a|b|c|d/.test(line) && !/paragraph|heading/.test(line)).map(line => line.replace(/#\d+/g, ''));
  expect(lines(stored(one))).toEqual(lines(before));
});

test('an edit of a table leaves alone the cells it does not touch', () => {
  const one = open(table(col('x', { gone: true }), col('y'), row(cell('x', 'a'), cell('x', 'b')), { ...row(cell('y', 'c', { gone: true })), gone: true }));
  const before = stored(one);
  become(one, (columns, rows) => [columns, rows, makes(one).row('', 'n')]);
  check(one, 'a row added');
  expect(stored(one).replace(/\n {2}#\d+ tableRow ""\n[^\n]*\n[^\n]*"n"/, '')).toBe(before);
  expect(repairs(one)).toBe(0);
});

test('a doubled cell leaves with all it shows, and moves with it', () => {
  const doubled = (): Person => open(table(col('x'), col('y'), row(cell('x', 'a'), cell('x', 'b'), cell('y', 'c')), row(cell('x', 'd'), cell('y', 'e'))));
  const one = doubled();
  become(one, (columns, rows) => [columns, rows[1]!]);
  check(one, 'deleted');
  expect(plain(one.state.doc).split('\n')).toEqual(['d', 'e']);
  const two = doubled();
  const make = makes(two);
  become(two, (columns, [first, second]) => [columns, make.with(first!, ([, c]) => [make.cell(), c!]), make.with(second!, ([d]) => [d!, first!.child(0)])]);
  check(two, 'moved');
  expect(outline(two.state.doc)).toContain('tableRow(tableCell() tableCell("c")) tableRow(tableCell("d") tableCell("a" hardBreak() "b"))');
  expect(repairs(one) + repairs(two)).toBe(0);
});

test('a row that comes from another table names the columns of its new one', () => {
  const [one, two] = people(['one', 'two'], [grid(['a', 'b'], ['c', 'd']), p('between'), grid(['e', 'f'], ['g', 'h'])]) as [Person, Person];
  const { schema } = one.binding;
  const [first, , last] = one.state.doc.content.content;
  const row = last!.child(3);
  const joined = first!.copy(schema.node('table', null, [...first!.content.content.slice(0, 3), row]).content);
  two.type('2', two.at('h', true));
  one.view.dispatch(one.state.tr.replaceWith(0, one.state.doc.content.size, joined));
  expect(settle([one, two])).toBe(`doc(${T}(tableColumn() tableColumn() tableRow(tableCell("a") tableCell("b")) tableRow(tableCell("g") tableCell("h2"))))`);
  expect(tableOf(two).node.child(3).child(1).attrs['id']).toBe(row.child(1).attrs['id']);
  expect(repairs(one) + repairs(two)).toBe(0);
});

test('a cell and a row copied, ids and all', () => {
  const [one] = people(['one'], [grid(['a', 'b'], ['c', 'd'])]) as [Person];
  become(one, (columns, rows) => [columns, rows, rows[0]!]);
  check(one, 'a row');
  expect(plain(one.state.doc).split('\n')).toEqual(['a', 'b', 'c', 'd', 'a', 'b']);
  const { node, pos } = tableOf(one);
  one.view.dispatch(one.state.tr.insert(pos, node));
  check(one, 'a table');
  expect(plain(one.state.doc).split('\n')).toEqual(['a', 'b', 'c', 'd', 'a', 'b', 'a', 'b', 'c', 'd', 'a', 'b']);
});

test('a paragraph and a cell take the place of each other, ids and all', () => {
  const [one] = people(['one'], [grid(['a', 'b'], ['c', '']), p('d')]) as [Person];
  const { schema } = one.binding;
  const [table, para] = one.state.doc.content.content as [ProseNode, ProseNode];
  const make = makes(one);
  const [a, b] = table.child(2).content.content as [ProseNode, ProseNode];
  const next = [make.with(table.child(2), () => [schema.node('tableCell', para.attrs, para.content), b]), make.with(table.child(3), ([c]) => [c!, make.cell()])];
  const { tr } = one.state;
  one.view.dispatch(tr.replaceWith(0, tr.doc.content.size, [table.copy(schema.node('table', null, [table.child(0), table.child(1), ...next]).content), schema.node('paragraph', a.attrs, a.content)]));
  check(one, 'swapped');
  expect(outline(one.state.doc)).toBe(`doc(${T}(tableColumn() tableColumn() tableRow(tableCell("d") tableCell("b")) tableRow(tableCell("c") tableCell())) paragraph("a"))`);
  expect(one.state.doc.child(0).child(2).child(0).attrs['id']).toBe(para.attrs['id']);
  expect(one.state.doc.child(1).attrs['id']).toBe(a.attrs['id']);
  expect(repairs(one)).toBe(0);
});

test('a paragraph becomes a cell of the table after it while one is made below', () => {
  const [one] = people(['one'], [p('a'), p('b'), grid(['', 'c'])]) as [Person];
  const { schema } = one.binding;
  const [a, b, table] = one.state.doc.content.content as [ProseNode, ProseNode, ProseNode];
  const row = makes(one).with(table.child(2), ([, c]) => [schema.node('tableCell', a.attrs, a.content), c!]);
  const next = table.copy(schema.node('table', null, [table.child(0), table.child(1), row]).content);
  one.view.dispatch(one.state.tr.replaceWith(0, one.state.doc.content.size, [b, next, schema.node('paragraph', null, schema.text('new'))]));
  check(one, 'moved');
  expect(outline(one.state.doc)).toBe(`doc(paragraph("b") ${T}(tableColumn() tableColumn() tableRow(tableCell("a") tableCell("c"))) paragraph("new"))`);
});

test('the place an empty cell moved from is not that cell', () => {
  const [one] = people(['one'], [grid(['a', 'b']), grid(['c', ''])]) as [Person];
  const make = makes(one);
  const [first, second] = one.state.doc.content.content as [ProseNode, ProseNode];
  const moved = second.child(2).child(1);
  const [above, below] = [make.with(first.child(2), ([a]) => [a!, moved]), make.with(second.child(2), ([c]) => [c!, make.cell()])];
  const swap = (table: ProseNode, row: ProseNode): ProseNode => table.copy(one.binding.schema.node('table', null, [table.child(0), table.child(1), row]).content);
  // Below first, so the cell has not moved yet when its old place is written.
  one.view.dispatch(one.state.tr.replaceWith(0, one.state.doc.content.size, [swap(second, below), swap(first, above)]));
  check(one, 'moved');
  expect(outline(one.state.doc)).toBe(`doc(${T}(tableColumn() tableColumn() tableRow(tableCell("c") tableCell())) ${T}(tableColumn() tableColumn() tableRow(tableCell("a") tableCell())))`);
  expect(one.state.doc.child(1).child(2).child(1).attrs['id']).toBe(moved.attrs['id']);
  expect(repairs(one)).toBe(0);
});

test('an edit on both sides of a block that is drawn from two places writes no block twice', () => {
  // A block two people nested in a paragraph shows after it. A list it is in
  // is laid out anew, and what stays in the callout beside it stays as it is.
  const one = open({ type: 'callout', text: '', kids: [para('a'), para('b')] }, para('x', para('q')));
  const { tr, schema } = one.state;
  tr.insertText('!', one.at('x', true));
  tr.insert(one.at('a', true) + 1, schema.node('paragraph', null, schema.text('new')));
  one.view.dispatch(tr);
  check(one, 'both');
  expect(outline(one.state.doc)).toBe('doc(callout(paragraph("a") paragraph("new") paragraph("b")) paragraph("x!") paragraph("q"))');
  expect(repairs(one)).toBe(0);
});

const goneIn = (person: Person, id: unknown): unknown => person.doc.getTree('body').getNodeByID(id as never)!.data.get('gone');

test('a row that stays for its words outlives them', () => {
  const [one, two] = people(['one', 'two'], [grid(['a', 'b'], ['c', ''])]) as [Person, Person];
  const row = tableOf(one).node.child(3).attrs['id'];
  become(one, (columns, rows) => [columns, rows[0]!]);
  two.type('typed', two.at('c', true) + 2);
  expect(settle([one, two])).toBe(`doc(${T}(tableColumn() tableColumn() tableRow(tableCell("a") tableCell("b")) tableRow(tableCell() tableCell("typed"))))`);
  // Its column's other cells are written without a word on the row.
  one.type('b', one.at('b', true));
  settle([one, two]);
  expect(goneIn(one, row)).toBe(true);
  // Somebody empties its cell, and it does not go: they did not delete it.
  one.view.dispatch(one.state.tr.delete(one.at('typed'), one.at('typed', true)));
  expect(settle([one, two])).toBe(`doc(${T}(tableColumn() tableColumn() tableRow(tableCell("a") tableCell("bb")) tableRow(tableCell() tableCell())))`);
  expect(goneIn(one, row)).toBeUndefined();
  expect(repairs(one) + repairs(two)).toBe(0);
});

test('what a table without a row or a column hides does not show beside what it gets', () => {
  // Two people each delete one of its two rows, and one of them takes that back.
  const [one, two] = people(['one', 'two'], [grid(['a', 'b'], ['c', 'd'])]) as [Person, Person];
  become(one, (columns, rows) => [columns, rows[1]!]);
  become(two, (columns, rows) => [columns, rows[0]!]);
  expect(settle([one, two])).toBe(`doc(${T}())`);
  become(one, () => [makes(one).column(), makes(one).row('new')]);
  expect(settle([one, two])).toBe(`doc(${T}(tableColumn() tableRow(tableCell("new"))))`);
  // Rows without a column, one of which holds words that show after the table.
  const three = open(table(row(cell('w', 'x')), row(), row(cell('w')), col('left', { gone: true })), para('p'));
  expect(outline(three.state.doc)).toBe(`doc(${T}() paragraph("x") paragraph("p"))`);
  become(three, () => [makes(three).column(), makes(three).row('y')]);
  check(three, 'rows');
  expect(outline(three.state.doc)).toBe(`doc(${T}(tableColumn() tableRow(tableCell("y"))) paragraph("x") paragraph("p"))`);
  // One the document names is the one it was.
  const four = open(table(col('x', { attrs: { align: 'right' } }), col('y')));
  const [x, y] = four.doc.getTree('body').getNodes()[0]!.children()!.map(node => node.id);
  const { schema } = four.binding;
  become(four, () => [schema.node('tableColumn', { id: x, align: 'right' }), makes(four).row('z')]);
  check(four, 'named');
  expect(tableOf(four).node.child(0).attrs['id']).toBe(x);
  expect(goneIn(four, y)).toBe(true);
  expect([one, two, three, four].map(repairs)).toEqual([0, 0, 0, 0]);
});

test('text of a table itself, or of its rows and columns, gets a block of its own when it is written to', () => {
  const adrift = (): Person => open(para('p'), { ...table(col('x', { text: 'column' }), { ...row(cell('x', 'a')), text: 'row' }), text: 'table' }, para('q'));
  const shows = (...lines: string[]): string => `doc(paragraph("p") ${T}(tableColumn() tableRow(tableCell("a"))) ${lines.map(line => (line ? `paragraph("${line}")` : 'paragraph()')).join(' ')} paragraph("q"))`;
  const edits: Record<string, [(one: Person) => void, string]> = {
    typed: [one => one.type('!', one.at('column', true)), shows('table', 'column!', 'row')],
    emptied: [one => one.view.dispatch(one.state.tr.delete(one.at('column'), one.at('column', true))), shows('table', '', 'row')],
    deleted: [one => void one.cut('column'), shows('table', 'row')],
    'a line after it': [one => one.view.dispatch(one.state.tr.insert(one.at('q') - 1, one.binding.schema.node('paragraph'))), shows('table', 'column', 'row', '')],
  };
  for (const [name, [edit, shown]] of Object.entries(edits)) {
    const one = adrift();
    expect(outline(one.state.doc)).toBe(shows('table', 'column', 'row'));
    edit(one);
    check(one, name);
    expect(outline(one.state.doc)).toBe(shown);
    one.state.doc.forEach(node => expect(node.attrs['id']).not.toBeNull());
    expect(stored(one).split('\n').filter(line => /table(Column|Row)? /.test(line)).every(line => line.endsWith('""'))).toBe(true);
    expect(repairs(one)).toBe(0);
  }
});

test('a cell whose column the server has deleted for good', () => {
  const [one, two] = people(['one', 'two'], [grid(['a', 'b'], ['c', 'd']), p('z')]) as [Person, Person];
  const { node } = tableOf(one);
  const [column, kept] = [node.child(0).attrs['id'], node.child(2).child(0).attrs['id']];
  const left = node.child(3).child(0).attrs['id'];
  become(one, (columns, rows) => [columns[1]!, ...rows.map(row => makes(one).with(row, cells => [cells[1]!]))]);
  settle([one, two]);
  // One of the column's cells is purged with it, the other is still there.
  one.doc.getTree('body').delete(left as never);
  one.doc.getTree('body').delete(column as never);
  one.doc.commit();
  expect(settle([one, two])).toBe(`doc(${T}(tableColumn() tableRow(tableCell("b")) tableRow(tableCell("d"))) paragraph("z"))`);
  two.type('1', two.at('b', true));
  become(two, (columns, rows) => [columns, makes(two).column(), ...rows.map((row, i) => makes(two).with(row, cells => [...cells, makes(two).cell(`n${i}`)]))]);
  expect(settle([one, two])).toBe(`doc(${T}(tableColumn() tableColumn() tableRow(tableCell("b1") tableCell("n0")) tableRow(tableCell("d") tableCell("n1"))) paragraph("z"))`);
  expect(goneIn(two, kept)).toBe(true);
  // Words somebody still types in it show after the table.
  (one.doc.getTree('body').getNodeByID(kept as never)!.data.get('text') as LoroText).insert(0, 'late');
  one.doc.commit();
  expect(settle([one, two])).toContain('paragraph("late") paragraph("z"))');
  become(two, (columns, rows) => [columns, rows[1]!]);
  settle([one, two]);
  expect(repairs(one) + repairs(two)).toBe(0);
});

test('columns side by side, written and merged as a list is', () => {
  const side = block('columns', { ...block('column', p('a')), attrs: { width: 30 } }, block('column', p('b')));
  const [one, two] = people(['one', 'two'], [side, p(text('z'))]) as [Person, Person];
  one.type('1', one.at('a', true));
  const $b = two.state.doc.resolve(two.at('b'));
  two.view.dispatch(two.state.tr.insert($b.after(-1), two.binding.schema.node('column', null, two.binding.schema.node('paragraph', null, two.binding.schema.text('c')))));
  expect(settle([one, two])).toBe('doc(columns(column{"width":30}(paragraph("a1")) column(paragraph("b")) column(paragraph("c"))) paragraph("z"))');
  expect(repairs(one) + repairs(two)).toBe(0);
});

/** Puts a page in the place of the one there is, as an application does that has it without ids. */
function replace(person: Person, change: (page: Json) => void): number {
  const page = JSON.parse(JSON.stringify(person.binding.toJSON(), (key, value: unknown) => (key === 'id' ? undefined : value))) as Json;
  change(page);
  const { doc } = person.state;
  const before = person.doc.opCount();
  person.view.dispatch(person.state.tr.replaceWith(0, doc.content.size, person.binding.schema.nodeFromJSON(page).content));
  check(person, 'replaced');
  return person.doc.opCount() - before;
}

test('a page put in without its ids takes the ones there were, while others type', () => {
  const rows = [['a', 'b', 'c'], ['d', '', 'f'], ['g', 'h', 'i'], ['', 'k', 'l']];
  const [one, two] = people(['one', 'two'], [p('top'), grid(...rows), block('blockquote', p('x'), p('y')), p('end')]) as [Person, Person];
  const parts = (page: Json): Json[] => page.content![1]!.content as Json[];
  expect(replace(one, () => {})).toBe(0);
  // A row and a quote's paragraph go, and a cell and a paragraph change.
  const ops = replace(one, page => {
    parts(page).splice(4, 1);
    parts(page)[3] = block('tableRow', block('tableCell', 'a'), block('tableCell', 'B'), block('tableCell', 'c'));
    (page.content![2]!.content as Json[]).splice(0, 1);
    (page.content as Json[])[3] = p('END');
  });
  // Five blocks marked and the three letters in them, and two words written anew.
  expect(ops).toBe(5 + 3 + 2 * 1 + 2 * 3);
  two.type('!', two.at('k', true));
  two.type('?', two.at('y', true));
  expect(settle([one, two])).toContain('tableRow(tableCell("a") tableCell("B") tableCell("c")) tableRow(tableCell("g") tableCell("h") tableCell("i")) tableRow(tableCell() tableCell("k!") tableCell("l"))) blockquote(paragraph("y?")) paragraph("END")');
  // A column in the middle.
  const wider = replace(one, page => {
    parts(page).splice(1, 0, block('tableColumn'));
    for (const row of parts(page).slice(4)) (row.content as Json[]).splice(1, 0, block('tableCell'));
  });
  // A node, its type, its text, and for a cell its column.
  expect(wider).toBe(3 + 3 * 4);
  two.type('?', two.at('k!', true));
  expect(settle([one, two])).toContain('tableRow(tableCell() tableCell() tableCell("k!?") tableCell("l")))');
});

test('a row less in a table of equal rows, without ids, moves none of the others', () => {
  const [one] = people(['one'], [grid(...Array.from({ length: 12 }, (_, i) => ['task', i % 3 ? 'open' : 'done']))]) as [Person];
  // The row and its two cells are marked, and eight letters go.
  expect(replace(one, page => void (page.content![0]!.content as Json[]).splice(4, 1))).toBe(3 + 8);
});

test('the columns past the last a table shows do not take the place of one that goes', () => {
  // Two people who fill a table at once leave more than it may have.
  const names = Array.from({ length: 67 }, (_, i) => `c${i}`);
  for (const typed of ['', 'typed']) {
    const one = open(table(...names.map(name => col(name)), row(...names.map((name, i) => cell(name, i < 64 ? 'x' : i === 66 ? typed : '')))), para('end'));
    const below = typed ? ' paragraph("typed")' : '';
    const wide = (): number => tableOf(one).node.childCount - 1;
    expect(wide()).toBe(64);
    become(one, (columns, rows) => [columns.slice(1), rows.map(each => makes(one).with(each, cells => cells.slice(1)))]);
    check(one, 'a column deleted');
    expect(wide()).toBe(63);
    expect(outline(one.state.doc)).toEndWith(`tableCell("x")))${below} paragraph("end"))`);
    if (!typed) expect(repairs(one)).toBe(0);
  }
});
