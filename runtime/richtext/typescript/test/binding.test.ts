// Comments, cursors, custom blocks and a draft that is replaced (#1348).
import { expect, test } from 'bun:test';
import { undo } from 'prosemirror-history';
import { setBlockType } from 'prosemirror-commands';
import { NodeSelection } from 'prosemirror-state';
import { LoroDoc, LoroText } from 'loro-crdt';

import { cursorsKey } from '../dist/cursors.js';
import { addColumnBefore, commentRanges, type Phrase, type RichTextOptions, type RichTextSpec } from '../dist/index.js';
import { block, h, outline, p, people, Person, plain, sync, table, text, type Json } from './lib.ts';
import { check } from './random.ts';

const comment = (thread: string): { type: string; attrs: Record<string, unknown> } => ({ type: 'comment', attrs: { thread } });

/** What the server's annotate does: a mark over code points, when the text still reads the quote. */
function annotate(doc: LoroDoc, thread: string, phrase: { from: { block: string; offset: number }; to: { block: string; offset: number }; quote: string }): void {
  const text = doc.getTree('body').getNodeByID(phrase.from.block as never)!.data.get('text') as LoroText;
  const all = [...text.toString()];
  expect(all.slice(phrase.from.offset, phrase.to.offset).join('')).toBe(phrase.quote);
  const unit = (offset: number): number => all.slice(0, offset).join('').length;
  text.mark({ start: unit(phrase.from.offset), end: unit(phrase.to.offset) }, `comment:${thread}`, {});
  doc.commit();
}

test('a selected phrase reads as annotate takes it, in code points', () => {
  const [ann, bob] = people(['ann', 'bob'], [p('intro 🚀 the quick brown fox'), p('second')]) as [Person, Person];
  expect(ann.binding.selectedPhrase()).toBeUndefined();
  ann.select(ann.at('quick'), ann.at('brown', true));
  const phrase = ann.binding.selectedPhrase()!;
  const id = ann.state.doc.child(0).attrs['id'];
  expect(phrase).toEqual({ from: { block: id, offset: 12 }, to: { block: id, offset: 23 }, quote: 'quick brown' });
  annotate(ann.doc, 't1', phrase);
  sync([ann, bob]);
  expect(commentRanges(bob.state.doc)).toEqual([{ thread: 't1', from: bob.at('quick'), to: bob.at('brown', true), text: 'quick brown' }]);
});

test('a phrase over blocks, atoms and block edges', () => {
  const mention: Json = { type: 'mention', attrs: { table: 'Page', key: 'k' } };
  const [ann] = people(['ann'], [p('one ', mention, ' two'), p('three'), p()]) as [Person];
  const [first, second] = ann.state.doc.content.content.map(node => node.attrs['id'] as string) as [string, string];
  ann.select(ann.at(' two'), ann.at('three') + 3);
  expect(ann.binding.selectedPhrase()).toEqual({ from: { block: first, offset: 5 }, to: { block: second, offset: 3 }, quote: ' two\nthr' });
  // From the end of the first line, and to the start of the last.
  ann.select(ann.at(' two', true), ann.state.doc.content.size - 1);
  expect(ann.binding.selectedPhrase()).toEqual({ from: { block: second, offset: 0 }, to: { block: second, offset: 5 }, quote: 'three' });
  ann.view.dispatch(ann.state.tr.setSelection(NodeSelection.create(ann.state.doc, 0)));
  expect(ann.binding.selectedPhrase()).toBeUndefined();
});

test('a phrase in cells, which is one stretch of the table or none', () => {
  const [ann, bob] = people(['ann', 'bob'], [table(['a', 'bc', 'd'], ['e', '', 'f'], ['g', 'h', 'i'])]) as [Person, Person];
  const idOf = (text: string): string => ann.state.doc.resolve(ann.at(text)).parent.attrs['id'] as string;
  const phrase = (from: string, to: string): Phrase | undefined => {
    ann.select(ann.at(from), ann.at(to, true));
    return ann.binding.selectedPhrase();
  };
  expect(phrase('c', 'c')).toEqual({ from: { block: idOf('bc'), offset: 1 }, to: { block: idOf('bc'), offset: 2 }, quote: 'c' });
  expect(phrase('c', 'd')).toEqual({ from: { block: idOf('bc'), offset: 0 }, to: { block: idOf('d'), offset: 1 }, quote: 'bc\nd' });
  const rows = phrase('i', 'e')!;
  expect(rows).toEqual({ from: { block: idOf('e'), offset: 0 }, to: { block: idOf('i'), offset: 1 }, quote: 'e\n\nf\ng\nh\ni' });
  expect(phrase('bc', 'f')).toBeUndefined();
  annotate(ann.doc, 't1', phrase('c', 'c')!);
  sync([ann, bob]);
  expect(commentRanges(bob.state.doc)).toEqual([{ thread: 't1', from: bob.at('c'), to: bob.at('c', true), text: 'c' }]);
});

test('comments stay on their words', () => {
  const page = [p('the ', text('quick brown', comment('t1')), ' fox'), p('second')];
  const on = (one: Person): string => commentRanges(one.state.doc).map(range => `${range.thread}:${range.text}`).join(' ');
  const after = (act: (one: Person) => void): string => {
    const all = people(['ann', 'bob'], page);
    act(all[1]!);
    sync(all);
    expect(on(all[1]!)).toBe(on(all[0]!));
    return on(all[0]!);
  };
  expect(after(one => one.type('BEFORE ', 1))).toBe('t1:quick brown');
  expect(after(one => one.type('er', one.at('quick', true)))).toBe('t1:quicker brown');
  expect(after(one => one.type(' red', one.at('brown', true)))).toBe('t1:quick brown');
  expect(after(one => one.view.dispatch(one.state.tr.split(one.at('brown'))))).toBe('t1:quick  t1:brown');
  expect(
    after(one => {
      one.select(2);
      one.run(setBlockType(one.binding.schema.nodes['heading']!, { level: 2 }));
    }),
  ).toBe('t1:quick brown');
  expect(after(one => one.view.dispatch(one.state.tr.delete(one.at('quick'), one.at('brown', true))))).toBe('');
});

test('two threads on one phrase', () => {
  const [ann] = people(['ann'], [p('a', text('b', comment('t1')), text('c', comment('t1'), comment('t2')), text('d', comment('t2')))]) as [Person];
  expect(commentRanges(ann.state.doc).map(({ thread, text }) => [thread, text])).toEqual([
    ['t1', 'bc'],
    ['t2', 'cd'],
  ]);
});

const spec: RichTextSpec = {
  blocks: [
    {
      name: 'InvoiceCard',
      content: 'none',
      attrs: {
        type: 'object',
        properties: { invoice: { type: 'string', minLength: 1 }, size: { type: 'string', enum: ['small', 'large'], default: 'small' } },
        required: ['invoice'],
        additionalProperties: false,
      },
      refs: [{ attr: 'invoice', table: 'Invoice' }],
    },
    { name: 'Columns', content: 'blocks', attrs: { type: 'object', properties: { count: { type: 'integer', minimum: 1, maximum: 4 } } } },
  ],
};

test("a project's blocks", () => {
  const all = people(['ann', 'bob'], [p('a'), { type: 'Columns', attrs: { count: 2 }, content: [p('left'), p('right')] }], spec);
  const [ann, bob] = all as [Person, Person];
  const { InvoiceCard, Columns } = ann.binding.schema.nodes;
  ann.view.dispatch(ann.state.tr.insert(ann.state.doc.content.size, InvoiceCard!.create({ invoice: 'inv_1', size: 'large' })));
  bob.type(' BOB', bob.at('left', true));
  sync(all);
  expect(outline(bob.state.doc)).toBe(
    'doc(paragraph("a") Columns{"count":2}(paragraph("left BOB") paragraph("right")) InvoiceCard{"invoice":"inv_1","size":"large"}())',
  );
  // An attribute the block's schema refuses never gets into the draft.
  const pos = ann.state.doc.child(0).nodeSize;
  expect(() => ann.state.tr.setNodeMarkup(pos, Columns, { count: 9 })).toThrow('count does not take this value');
  ann.view.dispatch(ann.state.tr.setNodeAttribute(pos, 'count', 3));
  sync(all);
  all.forEach(one => check(one, one.name));
  expect(bob.binding.toJSON().content![1]!.attrs).toMatchObject({ count: 3 });
});

test('a field that lists no block shows a custom one as its text and blocks', () => {
  const [ann] = people(['ann'], [{ type: 'Columns', content: [p('left')] }], spec) as [Person];
  const plainly = new Person('plain', ann.doc.export({ mode: 'snapshot' }));
  expect(outline(plainly.state.doc)).toBe('doc(paragraph() paragraph("left"))');
  expect(plainly.sent).toBe(0);
});

test('a draft that was replaced: the editor draws the new one, and undo still works', () => {
  const all = people(['ann', 'bob'], [p('one'), p('two')]);
  const [ann, bob] = all as [Person, Person];
  const keep = ann.state.doc.child(1);
  ann.type(' refused', ann.at('one', true));
  const doc = new LoroDoc();
  doc.import(bob.doc.export({ mode: 'snapshot' }));
  let sent = 0;
  doc.subscribeLocalUpdates(() => sent++);
  ann.binding.rebind(doc);
  expect(ann.binding.doc).toBe(doc);
  expect(plain(ann.state.doc)).toBe('one\ntwo');
  expect(ann.state.doc.child(1)).toBe(keep);
  expect(sent).toBe(0);
  ann.type('!', ann.at('two', true));
  expect(sent).toBeGreaterThan(0);
  bob.doc.import(doc.export({ mode: 'update' }));
  expect(plain(bob.state.doc)).toBe('one\ntwo!');
  ann.run(undo);
  expect(plain(ann.binding.document())).toBe(plain(ann.state.doc));
  // The old document is let go of.
  const before = ann.state.doc;
  sync([bob]);
  ann.doc.getTree('body').createNode();
  ann.doc.commit();
  expect(ann.state.doc).toBe(before);
});

test('a document that shows an old version takes no edit', () => {
  const [ann] = people(['ann'], [p('one')]) as [Person];
  const old = ann.doc.frontiers();
  ann.type('x');
  ann.doc.checkout(old);
  expect(plain(ann.state.doc)).toBe('one');
  ann.type('y');
  expect(plain(ann.state.doc)).toBe('one');
  ann.doc.checkoutToLatest();
  expect(plain(ann.state.doc)).toBe('xone');
});

test('one binding serves one editor at a time, and none once it is closed', () => {
  const [ann] = people(['ann'], [p('one')]) as [Person];
  expect(() => new (ann.view.constructor as new (state: unknown) => unknown)(ann.state)).toThrow('has an editor already');
  ann.view.destroy();
  new (ann.view.constructor as new (state: unknown) => unknown)(ann.state);
  ann.binding.destroy();
  expect(() => ann.binding.rebind(new LoroDoc())).toThrow('closed');
});

// Cursors.

const wait = (ms: number): Promise<void> => new Promise(done => setTimeout(done, ms));

interface Desk {
  readonly all: Person[];
  readonly told: Record<string, unknown>[];
}

/** Two people whose presence goes to each other, as a session's signal takes it: one in 100 ms, the rest refused. */
function desk(blocks: Json[], options: Partial<RichTextOptions> = {}): Desk {
  const seed = people(['seed'], blocks)[0]!;
  const snapshot = seed.doc.export({ mode: 'snapshot' });
  const all: Person[] = [];
  const told: Record<string, unknown>[] = [];
  for (const name of ['ann', 'bob']) {
    let last = 0;
    all.push(
      new Person(name, snapshot, {
        user: { name, color: '#7c3aed' },
        sendPresence: state => {
          if (Date.now() - last < 100) return Promise.resolve(false);
          last = Date.now();
          told.push(state);
          for (const one of all) if (one.name !== name) one.binding.receivePresence({ clientId: name, state: JSON.parse(JSON.stringify(state)) as Record<string, unknown> });
          return Promise.resolve(true);
        },
        ...options,
      }),
    );
  }
  return { all, told };
}

/** Where the cursors are drawn in someone's editor. */
function carets(one: Person): number[] {
  const out: number[] = [];
  for (const plugin of one.state.plugins) {
    const set = plugin.props.decorations?.call(plugin, one.state) as { find?: () => { from: number; to: number; type: { toDOM?: unknown } }[] } | undefined;
    for (const found of set?.find?.() ?? []) if (found.type.toDOM) out.push(found.from);
  }
  return out;
}

test('a cursor is drawn for the other person and stays with its text', async () => {
  const { all, told } = desk([p('one two'), h(2, 'three')]);
  const [ann, bob] = all as [Person, Person];
  ann.select(ann.at('two'));
  for (let i = 0; i < 20; i++) ann.select(ann.at('two') + (i % 3));
  ann.select(ann.at('two', true));
  await wait(300);
  expect(told.length).toBeLessThan(6);
  expect(bob.binding.people()).toEqual([{ clientId: 'ann', user: { name: 'ann', color: '#7c3aed' } }]);
  expect(carets(bob)).toEqual([bob.at('two', true)]);
  bob.type('BOB ', 1);
  expect(carets(bob)).toEqual([bob.at('two', true)]);
  sync(all);
  expect(carets(bob)).toEqual([bob.at('two', true)]);
  // Text typed where the cursor stands goes after it.
  bob.type('!', bob.at('two', true));
  sync(all);
  expect(ann.state.selection.head).toBe(ann.at('two', true));
  expect(carets(bob)).toEqual([bob.at('two', true)]);
  // The ends of texts, an empty one and an emoji.
  ann.select(ann.at('three'));
  await wait(300);
  expect(carets(bob)).toEqual([bob.at('three')]);
  let heard = 0;
  bob.binding.onPeople(() => heard++);
  ann.view.destroy();
  await wait(20);
  expect(bob.binding.people()).toEqual([]);
  expect(heard).toBeGreaterThan(0);
  bob.view.destroy();
});

test('a cursor in a cell, and cells another person has selected', async () => {
  const { all } = desk([p('top'), table(['a', 'b'], ['c', 'd'])]);
  const [ann, bob] = all as [Person, Person];
  const selected = (): string => {
    const set = cursorsKey.getState(bob.state)!.shown.find().filter(one => one.to > one.from);
    return set.map(one => bob.state.doc.textBetween(one.from, one.to, '/')).join(' ');
  };
  ann.select(ann.at('c', true));
  await wait(300);
  expect(carets(bob)).toEqual([bob.at('c', true)]);
  ann.select(ann.at('a'), ann.at('c'));
  await wait(300);
  expect(selected()).toBe('a c');
  expect(carets(bob)).toEqual([bob.at('c')]);
  // A column another adds between two is not one of them, and one in it is.
  bob.select(bob.at('b'));
  bob.run(addColumnBefore);
  expect(selected()).toBe('a c');
  ann.select(ann.at('top') + 1, ann.at('b'));
  await wait(300);
  expect(selected()).toBe('op/a//b/c//d');
  for (const one of all) one.view.destroy();
});

test('a presence from a hostile browser draws nothing it should not', () => {
  const { all } = desk([p('one')], { sendPresence: undefined });
  const [, bob] = all as [Person, Person];
  const id = bob.state.doc.child(0).attrs['id'] as string;
  const receive = (richText: unknown): void => bob.binding.receivePresence({ clientId: 'x', state: { richText } });
  for (const odd of [null, 1, 'a', [], {}, { field: 'body' }, { field: 'body', anchor: 1, head: 2 }, { field: 'other', anchor: { block: id }, head: { block: id } }]) receive(odd);
  bob.binding.receivePresence({ clientId: 'x' });
  expect(bob.binding.people()).toEqual([]);
  for (const place of [{ block: 'nowhere' }, { block: id, at: '%%%' }, { block: id, at: btoa('nonsense') }, { block: id, at: 'A'.repeat(5000) }]) receive({ field: 'body', anchor: place, head: place });
  receive({ field: 'body', user: { name: 'a'.repeat(900), color: 'red; background: url(//evil)' }, anchor: { block: id }, head: { block: id, at: '%%%' } });
  const [peer] = bob.binding.people();
  expect(peer!.user.name.length).toBe(64);
  expect(peer!.user.color).toMatch(/^#[0-9a-f]{6}$/);
  expect(carets(bob).length).toBe(1);
  for (const one of all) one.view.destroy();
});
