import { expect, test } from 'bun:test';
import { setBlockType, splitBlock } from 'prosemirror-commands';
import { redo, undo, undoDepth } from 'prosemirror-history';

import * as rich from '../dist/index.js';
import { block, grid, outline, p, people, plain, sync, table, type Person } from './lib.ts';
import { check } from './random.ts';

test('undo takes back one own edits, and leaves the other person alone', () => {
  const all = people(['ann', 'bob'], [p('one two'), p('z')]);
  const [ann, bob] = all as [Person, Person];
  ann.type(' ANN', ann.at('one', true));
  sync(all);
  bob.type(' BOB', bob.at('two', true));
  sync(all);
  ann.select(2);
  ann.run(setBlockType(ann.binding.schema.nodes['heading']!, { level: 2 }));
  sync(all);
  expect(outline(bob.state.doc)).toBe('doc(heading{"level":2}("one ANN two BOB") paragraph("z"))');
  while (undoDepth(ann.state) > 0) ann.run(undo);
  sync(all);
  for (const one of all) {
    expect(outline(one.state.doc)).toBe('doc(paragraph("one two BOB") paragraph("z"))');
    check(one, one.name);
  }
  expect(undoDepth(bob.state)).toBeGreaterThan(0);
  expect(ann.run(undo)).toBe(false);
  while (ann.run(redo));
  sync(all);
  expect(outline(bob.state.doc)).toBe('doc(heading{"level":2}("one ANN two BOB") paragraph("z"))');
});

test('undo of a split joins the lines, and the block keeps its id', () => {
  const all = people(['ann', 'bob'], [p('one two')]);
  const [ann, bob] = all as [Person, Person];
  const id = ann.state.doc.child(0).attrs['id'];
  ann.select(ann.at('one', true));
  ann.run(splitBlock);
  sync(all);
  expect(plain(bob.state.doc)).toBe('one\n two');
  bob.type('BOB ', bob.at('one'));
  sync(all);
  ann.run(undo);
  sync(all);
  expect(plain(bob.state.doc)).toBe('BOB one two');
  expect(ann.state.doc.child(0).attrs['id']).toBe(id);
  all.forEach(one => check(one, one.name));
});

test('undo of a deleted block brings back the block itself, and what was typed in it meanwhile', () => {
  const all = people(['ann', 'bob'], [p('one'), p('two')]);
  const [ann, bob] = all as [Person, Person];
  const id = ann.state.doc.child(0).attrs['id'];
  ann.cut('one');
  bob.type(' BOB', bob.at('one', true));
  sync(all);
  ann.run(undo);
  sync(all);
  expect(ann.state.doc.child(0).attrs['id']).toBe(id);
  for (const word of ['one', 'BOB', 'two']) expect(plain(bob.state.doc).split(word).length).toBe(2);
  all.forEach(one => check(one, one.name));
});

test('undo of a deletion the server has purged since makes the blocks anew', () => {
  const all = people(['ann', 'server'], [p('one'), block('blockquote', p('two'), p('three')), p('end')]);
  const [ann, server] = all as [Person, Person];
  const ids = (person: Person): unknown[] => {
    const found: unknown[] = [];
    person.state.doc.descendants(node => void (node.isBlock && found.push(node.attrs['id'])));
    return found;
  };
  const before = ids(ann);
  ann.view.dispatch(ann.state.tr.delete(0, ann.state.doc.child(0).nodeSize + ann.state.doc.child(1).nodeSize));
  sync(all);
  const tree = server.doc.getTree('body');
  for (const node of tree.getNodes({ withDeleted: false }).reverse()) if (node.data.get('gone')) tree.delete(node.id);
  server.doc.commit();
  sync(all);
  expect(ann.binding.doc.getTree('body').getNodes({ withDeleted: false }).length).toBe(1);
  // Undone, done again and undone: what is undone goes to a block there is.
  for (const command of [undo, redo, undo]) ann.run(command);
  sync(all);
  for (const one of all) {
    expect(outline(one.state.doc)).toBe('doc(paragraph("one") blockquote(paragraph("two") paragraph("three")) paragraph("end"))');
    check(one, one.name);
  }
  expect(ids(server)).toEqual(ids(ann));
  expect(ids(ann).filter(id => before.includes(id))).toEqual([before.at(-1)]);
});

test('drawing what others wrote is nothing to undo', () => {
  const all = people(['ann', 'bob'], [p('one')]);
  all[1]!.type('BOB');
  sync(all);
  expect(undoDepth(all[0]!.state)).toBe(0);
});

test('undo of text typed over leaves the words another person typed over it since', () => {
  const all = people(['ann', 'bob'], [p('one two')]);
  const [ann, bob] = all as [Person, Person];
  ann.select(ann.at('two'), ann.at('two', true));
  ann.type('ANN');
  sync(all);
  bob.select(bob.at('ANN'), bob.at('ANN', true));
  bob.type('BOB');
  sync(all);
  ann.run(undo);
  sync(all);
  expect(plain(bob.state.doc)).toContain('BOB');
  all.forEach(one => check(one, one.name));
});

/** Ann's edit, then Bob's of the same table, then Ann's undo and redo. */
function between(edit: (ann: Person) => void, other: (bob: Person) => void): string[] {
  const all = people(['ann', 'bob'], [p('top'), table(['a', 'b'], ['c', 'd'], ['e', 'f']), p('end')]);
  const [ann, bob] = all as [Person, Person];
  const shown = (): string => {
    sync(all);
    all.forEach(one => check(one, one.name));
    return grid(bob.state.doc);
  };
  edit(ann);
  sync(all);
  other(bob);
  const out = [shown()];
  while (undoDepth(ann.state) > 0) ann.run(undo);
  out.push(shown());
  while (ann.run(redo));
  out.push(shown());
  return out;
}

const at = (text: string, ...commands: Parameters<Person['run']>[0][]) => (one: Person): void => {
  one.select(one.at(text));
  commands.forEach(command => one.run(command));
};

test('undo of words in a cell finds the cell among the rows and columns others made and took out', () => {
  const type = (one: Person): void => one.type('ANN', one.at('d', true));
  expect(between(type, at('a', rich.addRowBefore, rich.addColumnBefore))).toEqual(['||\n|a|b\n|c|dANN\n|e|f', '||\n|a|b\n|c|d\n|e|f', '||\n|a|b\n|c|dANN\n|e|f']);
  expect(between(type, at('a', rich.deleteRow, rich.deleteColumn))).toEqual(['dANN\nf', 'd\nf', 'dANN\nf']);
});

test('undo of a row or a column moved or taken out keeps the rows and columns others made since', () => {
  expect(between(at('e', rich.moveRowUp), at('a', rich.addColumnAfter, rich.addRowAfter))).toEqual(['a||b\n||\ne||f\nc||d', 'a||b\n||\nc||d\ne||f', 'a||b\n||\ne||f\nc||d']);
  expect(between(at('c', rich.deleteRow), at('a', rich.addColumnAfter))).toEqual(['a||b\ne||f', 'a||b\nc||d\ne||f', 'a||b\ne||f']);
  expect(between(at('b', rich.deleteColumn), at('c', rich.addRowAfter))).toEqual(['a\nc\n\ne', 'a|b\nc|d\n|\ne|f', 'a\nc\n\ne']);
  // What another person wrote in the row meanwhile stayed, and stays beside it.
  const all = people(['ann', 'bob'], [table(['a', 'b'], ['c', 'd'])]);
  const [ann, bob] = all as [Person, Person];
  at('c', rich.deleteRow)(ann);
  bob.type('BOB', bob.at('d', true));
  sync(all);
  expect(grid(bob.state.doc)).toBe('a|b\n|BOB');
  ann.run(undo);
  sync(all);
  all.forEach(one => check(one, one.name));
  expect(grid(bob.state.doc)).toBe('a|b\n|BOB\nc|d');
});

test('undo of a row takes it out while it is empty, and not once another person wrote in it', () => {
  expect(between(at('a', rich.addRowAfter), at('e', rich.addRowAfter))).toEqual(['a|b\n|\nc|d\ne|f\n|', 'a|b\nc|d\ne|f\n|', 'a|b\n|\nc|d\ne|f\n|']);
  const all = people(['ann', 'bob'], [table(['a', 'b'])]);
  const [ann, bob] = all as [Person, Person];
  at('a', rich.addRowAfter)(ann);
  sync(all);
  bob.select(bob.at('b'));
  bob.run(rich.goToNextCell);
  bob.type('BOB');
  sync(all);
  ann.run(undo);
  sync(all);
  all.forEach(one => check(one, one.name));
  expect(grid(ann.state.doc)).toBe('a|b\nBOB|');
});
