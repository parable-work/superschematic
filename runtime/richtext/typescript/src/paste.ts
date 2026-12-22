// What comes in through the clipboard (#1348). The schema's parse rules take
// only known nodes, attributes and safe urls. ProseMirror also reads the
// nodes around a copied piece from an attribute of the HTML, which any page
// can write, so every node and mark that comes in is held to the rules here
// once more. A block's id and a comment come in only with what was copied or
// cut from this editor: a cut block that is pasted is the same block, and a
// copied one is not.

import { Fragment, Slice, type Mark, type Node as ProseNode } from 'prosemirror-model';
import { Plugin } from 'prosemirror-state';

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
        return slice;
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

/** A piece of a document with every attribute and mark held to the rules. */
export function cleanSlice(slice: Slice, rules: BlockRules, keeps: Keeps): Slice {
  const marks = (node: ProseNode): readonly Mark[] =>
    node.marks.flatMap(mark => {
      const attrs = takeRequired(markRules(mark.type.name) ?? {}, mark.attrs);
      if (attrs === undefined || (mark.type.name === 'comment' && !keeps.comment(String(attrs['thread'])))) return [];
      return [mark.type.create(attrs)];
    });
  const clean = (node: ProseNode): ProseNode[] => {
    if (node.isText) return [node.mark(marks(node))];
    if (node.isInline) {
      const attrs = takeRequired(atomRules(node.type.name) ?? {}, node.attrs);
      return attrs === undefined ? [] : [node.type.create(attrs, null, marks(node))];
    }
    const { id } = node.attrs;
    const attrs = takeAttrs(rules.get(node.type.name)?.attrs ?? {}, name => node.attrs[name]);
    return [node.type.create({ ...attrs, id: typeof id === 'string' && keeps.id(id) ? id : null }, cleanAll(node.content))];
  };
  const cleanAll = (content: Fragment): Fragment => Fragment.fromArray(content.content.flatMap(clean));
  return new Slice(cleanAll(slice.content), slice.openStart, slice.openEnd);
}
