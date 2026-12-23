import { expect, test } from 'bun:test';
import { setBlockType, splitBlock } from 'prosemirror-commands';
import { redo, undo, undoDepth } from 'prosemirror-history';

import { block, outline, p, people, plain, sync, type Person } from './lib.ts';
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
