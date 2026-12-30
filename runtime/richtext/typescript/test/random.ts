// Random edits by several people on one page, each check failing with the
// seed that makes it again.
import { baseKeymap, joinBackward, lift, setBlockType, splitBlock, toggleMark, wrapIn } from 'prosemirror-commands';
import { redo, undo } from 'prosemirror-history';
import { liftListItem, sinkListItem, splitListItem, wrapInList } from 'prosemirror-schema-list';
import { NodeSelection, TextSelection } from 'prosemirror-state';
import type { NodeType } from 'prosemirror-model';

import { BlockTree } from '../dist/tree.js';
import { block, h, outline, p, people, plain, random, sync, text, type Json, type Person } from './lib.ts';

const item = (...content: Json[]): Json => block('listItem', ...content);
export const PAGE: Json[] = [
  h(1, 'Head'),
  p('alpha beta gamma'),
  block('callout', p('call one'), p('call two')),
  block('toggle', p('title'), p('body')),
  block('bulletList', item(p('x1')), item(p('x2')), item(p('x3'))),
  block('taskList', block('taskItem', p('t1')), block('taskItem', p('t2'))),
  block('codeBlock', 'let a = 1;'),
  p(text('bold', 'bold'), ' and ', text('linked', { type: 'link', attrs: { href: 'https://a.example' } })),
  p('last line'),
];

export type Mix = 'text' | 'blocks' | 'all';

/** What the binding holds beside what the Loro document says when it is read afresh. */
export function check(person: Person, note: string): void {
  const binding = person.binding as unknown as { tree: BlockTree };
  const fresh = new BlockTree(person.doc, 'body', person.binding.rules, person.binding.schema);
  const shape = (tree: BlockTree): string => {
    const line = (one: (typeof tree.roots)[number]): string =>
      `${one.id} ${JSON.stringify(one.type)} ${one.gone} ${JSON.stringify([...one.attrs].sort())} ${one.column} ${one.text?.id}[${one.children.map(line).join(',')}]`;
    return tree.roots.map(line).join('\n');
  };
  if (shape(fresh) !== shape(binding.tree)) throw new Error(`${note}: the mirror differs\n${shape(fresh)}\n--\n${shape(binding.tree)}`);
  const says = fresh.read().childCount ? outline(fresh.read(), true) : 'doc(paragraph())';
  const shows = outline(person.state.doc, true);
  if (says !== shows) throw new Error(`${note}: the editor differs\n tree   ${says}\n editor ${shows}`);
  person.state.doc.check();
}

/** One random edit. Gives the character it typed, if it typed one. */
export function edit(person: Person, rnd: (below: number) => number, mix: Mix, next: () => string): string | undefined {
  const { nodes, marks } = person.binding.schema as unknown as { nodes: Record<string, NodeType>; marks: Record<string, any> };
  const spots: { start: number; size: number }[] = [];
  person.state.doc.descendants((node, pos) => {
    if (node.isTextblock) spots.push({ start: pos + 1, size: node.content.size });
  });
  const spot = spots[rnd(spots.length)];
  if (!spot) return undefined;
  const at = spot.start + rnd(spot.size + 1);
  person.select(at);
  const kind = rnd(mix === 'text' ? 6 : mix === 'blocks' ? 16 : 24);
  const item = nodes[rnd(2) ? 'listItem' : 'taskItem']!;
  const { state } = person;
  if (kind < 5) {
    const char = next();
    person.view.dispatch(state.tr.insertText(char));
    return char;
  }
  switch (kind) {
    case 5:
      person.select(spot.start, spot.start + spot.size);
      person.run(toggleMark([marks.bold, marks.italic, marks.code, marks.link][rnd(4)], { href: '/x' }));
      return;
    case 6:
      person.run(splitBlock);
      return;
    case 7:
      person.run(setBlockType(nodes.heading!, { level: 1 + rnd(3) }));
      return;
    case 8:
      person.run(setBlockType(rnd(3) ? nodes.paragraph! : nodes.codeBlock!));
      return;
    case 9:
      person.run(wrapIn(nodes[['blockquote', 'callout', 'toggle'][rnd(3)]!]!));
      return;
    case 10:
      person.run(lift);
      return;
    case 11:
      person.run(joinBackward);
      return;
    case 12:
      person.run(wrapInList(nodes[['bulletList', 'orderedList', 'taskList'][rnd(3)]!]!));
      return;
    case 13:
      person.run(rnd(2) ? liftListItem(item) : sinkListItem(item));
      return;
    case 14:
      person.select(spot.start + (rnd(2) ? 0 : spot.size));
      person.run((state, dispatch, view) => splitListItem(item)(state, dispatch) || baseKeymap['Enter']!(state, dispatch, view));
      return;
    case 15: {
      // A block dragged somewhere else.
      const $at = state.doc.resolve(at);
      const depth = 1 + rnd($at.depth);
      const node = $at.node(depth);
      if (node.type.name.endsWith('Item')) return;
      const tr = state.tr.delete($at.before(depth), $at.after(depth));
      const places = [0, tr.doc.content.size];
      tr.doc.descendants((inner, pos) => {
        if (!inner.isTextblock && !inner.isLeaf && !inner.type.name.endsWith('List')) places.push(pos + 1, pos + inner.nodeSize - 1);
      });
      person.view.dispatch(tr.insert(places[rnd(places.length)]!, node));
      return;
    }
    // From here on an edit may take text away, or double it.
    case 16:
      person.run(rnd(2) ? undo : redo);
      return;
    case 17: {
      const other = spots[rnd(spots.length)]!;
      const [from, to] = [at, other.start + rnd(other.size + 1)].sort((a, b) => a - b) as [number, number];
      person.view.dispatch(person.state.tr.setSelection(TextSelection.create(person.state.doc, from, to)).deleteSelection());
      return;
    }
    case 18: {
      const $at = state.doc.resolve(at);
      const depth = 1 + rnd($at.depth);
      person.view.dispatch(state.tr.delete($at.before(depth), $at.after(depth)));
      return;
    }
    case 19: {
      // A copy of a block, id and all, beside or before it.
      const $at = state.doc.resolve(at);
      person.view.dispatch(state.tr.insert(rnd(2) ? $at.before(1) : rnd(2) ? 0 : $at.after(1), $at.node(1)));
      return;
    }
    case 20: {
      const node = [nodes.horizontalRule!.create(), nodes.image!.create({ src: '/a.png', alt: 'a' }), nodes.file!.create({ attachment: 'f1' })][rnd(3)]!;
      person.view.dispatch(state.tr.replaceSelectionWith(node));
      return;
    }
    case 21:
      if (state.selection.$from.parent.type.name === 'codeBlock') return;
      person.view.dispatch(state.tr.replaceSelectionWith(rnd(2) ? nodes.hardBreak!.create() : nodes.mention!.create({ table: 'Page', key: `k${rnd(3)}` })));
      return;
    case 22: {
      // A list becomes another kind of list, or a block another block.
      const $at = state.doc.resolve(at);
      const pos = $at.before(1);
      const node = $at.node(1);
      const type = { bulletList: 'orderedList', orderedList: 'bulletList', callout: 'toggle', toggle: 'blockquote', blockquote: 'callout' }[node.type.name];
      if (type) person.view.dispatch(state.tr.setNodeMarkup(pos, nodes[type]!, rnd(2) ? { id: node.attrs.id } : null));
      else if (node.type.name === 'taskList') person.view.dispatch(state.tr.setNodeAttribute(pos + 1, 'checked', !node.firstChild!.attrs.checked));
      return;
    }
    case 23: {
      const $at = state.doc.resolve(at);
      person.view.dispatch(state.tr.setSelection(NodeSelection.create(state.doc, $at.before(1))));
      person.view.dispatch(person.state.tr.deleteSelection());
      return;
    }
  }
}

export interface Tally {
  pages: number;
  typed: number;
  lost: number;
  doubled: number;
  repaired: number;
}

/** Pages of random edits, synced after each edit or only at the end. */
export function run(options: { seed: number; pages: number; edits: number; online: boolean; mix: Mix; names?: string[] }): Tally {
  const tally: Tally = { pages: 0, typed: 0, lost: 0, doubled: 0, repaired: 0 };
  for (let page = 0; page < options.pages; page++) {
    const seed = options.seed + page;
    const rnd = random(seed * 7919);
    const all = people(options.names ?? ['a', 'b', 'c'], PAGE);
    const typed: string[] = [];
    const next = (): string => String.fromCodePoint(0x4e00 + typed.length);
    const settle = (note: string): void => {
      const sent = all.map(one => one.sent);
      sync(all);
      sync(all);
      all.forEach((one, i) => {
        if (one.sent !== sent[i]) throw new Error(`${note}: ${one.name} wrote on receipt`);
        check(one, `${note}: ${one.name} after a sync`);
      });
      const shown = new Set(all.map(one => outline(one.state.doc, true)));
      if (shown.size > 1) throw new Error(`${note}: the editors differ\n${[...shown].join('\n')}`);
    };
    for (let i = 0; i < options.edits; i++) {
      const person = all[rnd(all.length)]!;
      const before = outline(person.state.doc, true);
      const note = `seed ${seed}, edit ${i} by ${person.name}`;
      try {
        const char = edit(person, rnd, options.mix, next);
        if (char) typed.push(char);
        check(person, note);
      } catch (error) {
        throw new Error(`${note}, on ${before}: ${(error as Error).message}`, { cause: error });
      }
      if (options.online) settle(note);
    }
    settle(`seed ${seed}, at the end`);
    const shown = plain(all[0]!.state.doc);
    for (const char of typed) {
      const count = shown.split(char).length - 1;
      tally.typed++;
      if (count === 0) tally.lost++;
      if (count > 1) tally.doubled++;
    }
    tally.repaired += all.reduce((sum, one) => sum + (one.binding as unknown as { repairs: number }).repairs, 0);
    tally.pages++;
    for (const one of all) {
      one.view.destroy();
      one.binding.destroy();
      one.doc.free();
    }
  }
  return tally;
}

if (import.meta.main) {
  const [mix = 'blocks', mode = 'offline', pages = '50', seed = '1', edits = '24'] = process.argv.slice(2);
  console.log(mix, mode, JSON.stringify(run({ seed: Number(seed), pages: Number(pages), edits: Number(edits), online: mode === 'online', mix: mix as Mix })));
}
