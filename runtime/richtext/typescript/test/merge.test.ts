// Two people edit one page without each other's edits, then get them. The
// cases the design was chosen on (#1348): each lost a word, or doubled one,
// under a tree that ProseMirror's own Yjs binding or a plain nested map
// would keep.
import { expect, test } from 'bun:test';
import type { Node as ProseNode } from 'prosemirror-model';
import { joinBackward, lift, setBlockType, splitBlock, toggleMark, wrapIn } from 'prosemirror-commands';
import { wrapInList } from 'prosemirror-schema-list';
import type { Transaction } from 'prosemirror-state';
import { Step } from 'prosemirror-transform';

import { IdStep, type IdAt } from '../dist/steps.js';
import { block, h, outline, p, people, plain, sync, text, type Json, type Person } from './lib.ts';
import { check } from './random.ts';

const callout = (...content: Json[]): Json => block('callout', ...content);
const item = (...content: Json[]): Json => block('listItem', ...content);
const list = (...content: Json[]): Json => block('bulletList', ...content);
const type = (what: string, after: string) => (one: Person) => one.type(what, one.at(after, true));
const cut = (what: string) => (one: Person) => void one.cut(what);
const run =
  (where: string, command: (one: Person) => Parameters<Person['run']>[0], end = false) =>
  (one: Person): void => {
    one.select(one.at(where, end));
    expect(one.run(command(one))).toBe(true);
  };
const node = (one: Person, name: string) => one.binding.schema.nodes[name]!;
const heading = run('one', one => setBlockType(node(one, 'heading'), { level: 2 }));
const wrap = (name: string) => run('one', one => wrapIn(node(one, name)));
const toEnd = (what: string) => (one: Person) => {
  // As a drag does it: out of its place and into another at once.
  const $at = one.state.doc.resolve(one.at(what));
  const tr = one.state.tr.delete($at.before(), $at.after());
  one.view.dispatch(tr.insert(tr.doc.content.size, $at.parent));
};

interface Case {
  readonly page: Json[] | null;
  readonly ann: (one: Person) => void;
  readonly bob: (one: Person) => void;
  readonly shows: string;
}

const line = [p('one two three')];
const cases: Record<string, Case> = {
  'both type in one paragraph': { page: line, ann: type(' ANN', 'one'), bob: type(' BOB', 'three'), shows: 'doc(paragraph("one ANN two three BOB"))' },
  'both mark words that overlap': {
    page: line,
    ann: one => {
      one.select(1, 8);
      one.run(toggleMark(one.binding.schema.marks['bold']!));
    },
    bob: one => {
      one.select(5, 14);
      one.run(toggleMark(one.binding.schema.marks['link']!, { href: '/x' }));
    },
    shows: 'doc(paragraph("one "<bold> "two"<link{"href":"/x","title":null},bold> " three"<link{"href":"/x","title":null}>))',
  },
  'one types while the other splits the line before it': {
    page: line,
    ann: type(' ANN', 'three'),
    bob: run('one', () => splitBlock, true),
    shows: 'doc(paragraph("one ANN") paragraph(" two three"))',
  },
  'one types while the other makes the line a heading': {
    page: [p('one two'), p('z')],
    ann: type(' ANN', 'one'),
    bob: heading,
    shows: 'doc(heading{"level":2}("one ANN two") paragraph("z"))',
  },
  'both make the line a heading': { page: [p('one two')], ann: heading, bob: heading, shows: 'doc(heading{"level":2}("one two"))' },
  'one types while the other moves the block': {
    page: [p('one two'), p('mid'), p('z')],
    ann: type(' ANN', 'one'),
    bob: toEnd('one'),
    shows: 'doc(paragraph("mid") paragraph("z") paragraph("one ANN two"))',
  },
  'both move the block': {
    page: [p('one two'), p('mid'), p('z')],
    ann: toEnd('one'),
    bob: toEnd('one'),
    shows: 'doc(paragraph("mid") paragraph("z") paragraph("one two"))',
  },
  'one types while the other wraps it in a quote': {
    page: [p('one two'), p('z')],
    ann: type(' ANN', 'one'),
    bob: wrap('blockquote'),
    shows: 'doc(blockquote(paragraph("one ANN two")) paragraph("z"))',
  },
  'both delete a different last line of a callout': {
    page: [p('keep'), callout(p('aaa'), p('bbb')), p('end')],
    ann: cut('aaa'),
    bob: cut('bbb'),
    shows: 'doc(paragraph("keep") callout() paragraph("end"))',
  },
  'both delete a different last line of the page': { page: [p('aaa'), p('bbb')], ann: cut('aaa'), bob: cut('bbb'), shows: 'doc(paragraph())' },
  'one deletes a block while the other types in it': {
    page: [p('aaa'), p('end')],
    ann: cut('aaa'),
    bob: type(' BOB', 'aaa'),
    shows: 'doc(paragraph(" BOB") paragraph("end"))',
  },
  'one deletes a list item while the other adds to it': {
    page: [list(item(p('aaa')), item(p('bbb')))],
    ann: one => {
      const $at = one.state.doc.resolve(one.at('aaa'));
      one.view.dispatch(one.state.tr.delete($at.before(2), $at.after(2)));
    },
    bob: one => {
      const $at = one.state.doc.resolve(one.at('aaa'));
      one.view.dispatch(one.state.tr.insert($at.after(), node(one, 'paragraph').create(null, one.binding.schema.text('BOB'))));
    },
    shows: 'doc(bulletList(listItem(paragraph("BOB")) listItem(paragraph("bbb"))))',
  },
  'one lifts a line out of a callout while the other types in it': {
    page: [callout(p('one'), p('two'))],
    ann: run('one', () => lift),
    bob: type(' BOB', 'one'),
    shows: 'doc(paragraph("one BOB") callout(paragraph("two")))',
  },
  'one joins two lines while the other types in the second': {
    page: [p('one'), p('two')],
    ann: run('two', () => joinBackward),
    bob: type(' BOB', 'two'),
    // What Ann joined to the first line is in it, and what Bob typed stays
    // where it was typed.
    shows: 'doc(paragraph("onetwo") paragraph(" BOB"))',
  },
  'one makes a line a list while the other makes it a quote': {
    page: [p('one')],
    ann: run('one', one => wrapInList(node(one, 'bulletList'))),
    bob: wrap('blockquote'),
    shows: '',
  },
};

for (const [name, { page, ann, bob, shows }] of Object.entries(cases)) {
  test(name, () => {
    const all = people(['ann', 'bob'], page);
    const [a, b] = all as [Person, Person];
    ann(a);
    bob(b);
    sync(all);
    const sent = all.map(one => one.sent);
    expect(outline(b.state.doc, true)).toBe(outline(a.state.doc, true));
    if (shows) expect(outline(a.state.doc)).toBe(shows);
    all.forEach(one => check(one, name));
    // They go on working, and get each other's edits still.
    a.type('!', a.state.doc.content.size - 1);
    sync(all);
    expect(plain(b.state.doc)).toContain('!');
    expect(plain(b.state.doc)).toBe(plain(a.state.doc));
    expect(b.sent).toBe(sent[1]!);
  });
}

test('a line one makes a list and the other a quote is on the page once', () => {
  const all = people(['ann', 'bob'], [p('one')]);
  const { ann, bob } = cases['one makes a line a list while the other makes it a quote']!;
  ann(all[0]!);
  bob(all[1]!);
  sync(all);
  expect(plain(all[0]!.state.doc).split('one').length).toBe(2);
});

test('two type on a blank page, and both are there', () => {
  const all = people(['ann', 'bob'], null);
  all[0]!.type('ANN', 1);
  all[1]!.type('BOB', 1);
  sync(all);
  expect(plain(all[0]!.state.doc).split('\n').sort()).toEqual(['ANN', 'BOB']);
  expect(plain(all[1]!.state.doc)).toBe(plain(all[0]!.state.doc));
});

test('an empty document shows a paragraph nobody wrote', () => {
  const [one] = people(['ann'], null) as [Person];
  expect(outline(one.state.doc, true)).toBe('doc(paragraph())');
  expect(one.sent).toBe(0);
  expect(one.binding.toJSON()).toEqual({ type: 'doc' });
});

test('an edit writes no more than it changed', () => {
  const [one] = people(['ann'], [h(1, 'Head'), p('one two'), callout(p('in')), p(text('b', 'bold'))]) as [Person];
  const cost = (act: () => void): string[] => {
    const from = one.doc.version();
    act();
    const { changes } = one.doc.exportJsonUpdates(from);
    return changes.flatMap(change => change.ops.map(op => `${op.content.type}${'key' in op.content ? ` ${op.content.key}` : ''}`));
  };
  expect(cost(() => one.type('x', one.at('one')))).toEqual(['insert']);
  expect(cost(() => heading(one))).toEqual(['insert type', 'insert a:level']);
  expect(cost(() => toEnd('in')(one))).toEqual(['move']);
  expect(cost(() => wrap('blockquote')(one))).toEqual(['create', 'insert type', 'insert text', 'move']);
  expect(cost(() => one.view.dispatch(one.state.tr.setSelection(one.state.selection)))).toEqual([]);
});

test('the blocks of a page put in at once get their ids in one step', () => {
  const [one] = people(['one'], [p('a')]) as [Person];
  const { schema } = one.binding;
  const { dispatch } = one.view;
  let steps = 0;
  one.view.dispatch = (tr: Transaction): void => {
    steps += tr.steps.length;
    dispatch.call(one.view, tr);
  };
  const page = [p('b'), list(item(p('c')), item(p('d'), callout()))].map(block => schema.nodeFromJSON(block));
  one.view.dispatch(one.state.tr.replaceWith(0, one.state.doc.content.size, page));
  check(one, 'put in');
  expect(steps).toBe(2);

  const { doc } = one.state;
  const at: IdAt[] = [];
  doc.descendants((node, pos) => {
    if (!node.isText) at.push({ pos, id: `new ${at.length}` });
  });
  const step = new IdStep([...at].reverse());
  const given = step.apply(doc).doc!;
  given.check();
  expect(at.map(({ pos }) => given.nodeAt(pos)!.attrs['id'])).toEqual(at.map(({ id }) => id));
  expect(outline(given)).toBe(outline(doc));
  expect(step.invert(doc).apply(given).doc!.eq(doc)).toBe(true);
  const read = Step.fromJSON(schema, JSON.parse(JSON.stringify(step.toJSON())));
  expect(read.apply(doc).doc!.eq(given)).toBe(true);
  // It goes along with an edit before it, and leaves out what went.
  const { tr } = one.state;
  tr.delete(at[1]!.pos, at[1]!.pos + doc.nodeAt(at[1]!.pos)!.nodeSize).insert(0, schema.node('paragraph'));
  const { ids } = step.map(tr.mapping)!;
  expect(ids).toEqual([{ pos: at[0]!.pos + 2, id: 'new 0' }]);
  expect(new IdStep([{ pos: 1, id: 'x' }]).apply(doc).failed).toBeString();
});

test('a block goes into the list after it while one is made below', () => {
  const [one] = people(['one'], [p('a'), p('b'), list(item(p('c')))]) as [Person];
  const { doc, schema, tr } = one.state;
  const [a, b, held] = doc.content.content as [ProseNode, ProseNode, ProseNode];
  const taken = held.copy(schema.node('bulletList', null, [held.child(0).copy(held.child(0).content.addToEnd(a))]).content);
  one.view.dispatch(tr.replaceWith(0, doc.content.size, [b, taken, schema.node('paragraph', null, schema.text('new'))]));
  check(one, 'moved');
  expect(outline(one.state.doc)).toBe('doc(paragraph("b") bulletList(listItem(paragraph("c") paragraph("a"))) paragraph("new"))');
});

test('a block that goes and comes back is the same block', () => {
  const [one] = people(['ann'], [p('one'), p('two')]) as [Person];
  const ids = (): unknown[] => one.state.doc.content.content.map(node => node.attrs['id']);
  const before = ids();
  const node = one.cut('one');
  expect(ids()).toEqual([before[1]]);
  one.view.dispatch(one.state.tr.insert(0, node));
  expect(ids()).toEqual(before);
  expect(plain(one.state.doc)).toBe('one\ntwo');
});
