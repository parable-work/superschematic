// What comes in through the clipboard (#1348). The schema's parse rules take
// only known nodes, attributes and safe urls. ProseMirror also reads the
// nodes around a copied piece from an attribute of the HTML, which any page
// can write, so every node and mark that comes in is held to the rules here
// once more. A block's id and a comment come in only with what was copied or
// cut from this editor: a cut block that is pasted is the same block, and a
// copied one is not.

import { Fragment, Slice, type Mark, type Node as ProseNode } from 'prosemirror-model';
import { Plugin } from 'prosemirror-state';

import { inlineOf, isFull, isTable, mend } from './grid.js';
import { atomRules, markRules, takeAttrs, takeRequired, type BlockRules } from './spec.js';

export function pastePlugin(rules: () => BlockRules): Plugin {
  /** The ids and threads in the last piece taken from this editor. */
  let copied = new Set<string>();
  return new Plugin({
    props: {
      transformCopied(slice) {
        copied = new Set();
        slice.content.descendants(node => {
          if (typeof node.attrs['id'] === 'string') copied.add(`id:${node.attrs['id']}`);
          for (const mark of node.marks) if (mark.type.name === 'comment') copied.add(`comment:${mark.attrs['thread']}`);
        });
        return withoutTable(slice);
      },
      transformPasted(slice, view) {
        // A comment on a phrase that is still there is not on its copy.
        const here = new Set<string>();
        if (!view.dragging?.move) {
          view.state.doc.descendants(node => {
            for (const mark of node.marks) if (mark.type.name === 'comment') here.add(String(mark.attrs['thread']));
          });
        }
        return cleanSlice(slice, rules(), {
          id: id => copied.has(`id:${id}`),
          comment: thread => copied.has(`comment:${thread}`) && !here.has(thread),
        });
      },
    },
  });
}

interface Keeps {
  readonly id: (id: string) => boolean;
  readonly comment: (thread: string) => boolean;
}

/** Text of one cell is text. ProseMirror takes the table around it along, short of all its other cells. */
function withoutTable(slice: Slice): Slice {
  let { content } = slice;
  for (let depth = 0; depth < Math.min(slice.openStart, slice.openEnd) && content.childCount === 1; depth++) {
    const node = content.firstChild!;
    if (node.type.name === 'tableCell') return new Slice(Fragment.from(node.type.schema.node('paragraph', null, node.content)), 1, 1);
    ({ content } = node);
  }
  return slice;
}

/** A piece of a document with every attribute and mark held to the rules, and every table in it a full grid. */
export function cleanSlice(slice: Slice, rules: BlockRules, keeps: Keeps): Slice {
  const marks = (node: ProseNode): readonly Mark[] =>
    node.marks.flatMap(mark => {
      const attrs = takeRequired(markRules(mark.type.name) ?? {}, mark.attrs);
      if (attrs === undefined || (mark.type.name === 'comment' && !keeps.comment(String(attrs['thread'])))) return [];
      return [mark.type.create(attrs)];
    });
  const clean = (node: ProseNode, parent?: string): ProseNode[] => {
    if (node.isText) return [node.mark(marks(node))];
    if (node.isInline) {
      const attrs = takeRequired(atomRules(node.type.name) ?? {}, node.attrs);
      return attrs === undefined ? [] : [node.type.create(attrs, null, marks(node))];
    }
    const type = node.type.name;
    const { id } = node.attrs;
    const attrs = { ...takeAttrs(rules.get(type)?.attrs ?? {}, name => node.attrs[name]), id: typeof id === 'string' && keeps.id(id) ? id : null };
    const kids = cleanAll(node.content, type);
    const { schema } = node.type;
    const made = (content: Fragment): ProseNode => node.type.create(attrs, content);
    if (type === 'tableCell') {
      const inline = inlineOf(kids, schema);
      if (parent === 'tableRow') return [made(inline)];
      return inline.size > 0 ? [schema.node('paragraph', null, inline)] : [];
    }
    if (type === 'tableRow') {
      if (parent !== 'table') return cleanAll(node.content).content.slice();
      return [made(Fragment.fromArray(kids.content.map(kid => (kid.type.name === 'tableCell' ? kid : schema.node('tableCell', null, inlineOf(Fragment.from(kid), schema))))))];
    }
    if (type === 'tableColumn') return parent === 'table' ? [made(Fragment.empty)] : [];
    if (!isTable(node)) return [made(kids)];
    const [columns, rows] = ['tableColumn', 'tableRow'].map(name => kids.content.filter(kid => kid.type.name === name));
    const table = made(Fragment.fromArray([...columns!, ...rows!]));
    const full = isFull(table) ? table : mend(table, undefined);
    return [...(full ? [full] : []), ...kids.content.filter(kid => !columns!.includes(kid) && !rows!.includes(kid))];
  };
  const cleanAll = (content: Fragment, parent?: string): Fragment => Fragment.fromArray(content.content.flatMap(node => clean(node, parent)));
  const content = cleanAll(slice.content);
  return new Slice(content, openDepth(content, slice.openStart, 'firstChild'), openDepth(content, slice.openEnd, 'lastChild'));
}

/** How deep a piece is open at an end. A table in it is whole. */
function openDepth(content: Fragment, open: number, end: 'firstChild' | 'lastChild'): number {
  let depth = 0;
  for (let node = content[end]; depth < open && node !== null && !node.isLeaf && !isTable(node); node = node[end]) depth++;
  return depth;
}
