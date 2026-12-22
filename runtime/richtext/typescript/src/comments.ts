// What a comment hangs on (#1348). A comment on a phrase is a mark over it
// that holds its thread's id, and the server puts it there (the annotate
// operation), so a person who may comment and not edit can add one. This
// reads the phrase a person has selected as annotate takes it, and lists
// the phrases that carry a thread, for an interface to show.

import type { Node as ProseNode, ResolvedPos } from 'prosemirror-model';

import { codePoints } from './spec.js';

/** A place in a block's text. The offset counts Unicode code points, an atom one. */
export interface TextPlace {
  readonly block: string;
  readonly offset: number;
}

/** What annotate takes beside the field and the thread. */
export interface Phrase {
  readonly from: TextPlace;
  readonly to: TextPlace;
  /** The text between, which the server compares with what stands there. */
  readonly quote: string;
}

/** A stretch of the document under a comment, by its positions in the editor. */
export interface CommentRange {
  readonly thread: string;
  readonly from: number;
  readonly to: number;
  readonly text: string;
}

/** The text between two positions, as the document's plain text reads: a line break a newline, a mention nothing. */
function textBetween(doc: ProseNode, from: number, to: number): string {
  return doc.textBetween(from, to, '\n', node => (node.type.name === 'hardBreak' ? '\n' : ''));
}

/**
 * Two positions as annotate takes them, or undefined when there is nothing
 * between them to comment on or one is in no block's text. `idOf` gives the
 * id of the block a position is in.
 */
export function phraseBetween(doc: ProseNode, from: number, to: number, idOf: (at: ResolvedPos) => string | undefined): Phrase | undefined {
  // An end at a block's edge is of the next block's text or the last one's.
  let first: number | undefined;
  let last: number | undefined;
  doc.nodesBetween(from, to, (node, pos) => {
    if (!node.isTextblock) return true;
    const start = Math.max(from, pos + 1);
    const end = Math.min(to, pos + 1 + node.content.size);
    if (end > start) {
      first ??= start;
      last = end;
    }
    return false;
  });
  if (first === undefined || last === undefined) return undefined;
  const place = (pos: number): TextPlace | undefined => {
    const at = doc.resolve(pos);
    const block = idOf(at);
    return block === undefined ? undefined : { block, offset: codePoints(at.parent.textBetween(0, at.parentOffset, '', '\uFFFC')) };
  };
  const [start, end] = [place(first), place(last)];
  if (start === undefined || end === undefined) return undefined;
  return { from: start, to: end, quote: textBetween(doc, first, last) };
}

/** Every stretch of a document under a comment, in document order. A thread over two blocks has two. */
export function commentRanges(doc: ProseNode): CommentRange[] {
  const out: { thread: string; from: number; to: number; text: string }[] = [];
  doc.descendants((block, pos) => {
    if (!block.isTextblock) return true;
    const open = new Map<string, (typeof out)[number]>();
    block.forEach((node, offset) => {
      const from = pos + 1 + offset;
      const threads = new Set<string>();
      for (const mark of node.marks) if (mark.type.name === 'comment') threads.add(String(mark.attrs['thread']));
      for (const thread of open.keys()) if (!threads.has(thread)) open.delete(thread);
      for (const thread of threads) {
        let range = open.get(thread);
        if (range === undefined) {
          range = { thread, from, to: from, text: '' };
          open.set(thread, range);
          out.push(range);
        }
        range.to = from + node.nodeSize;
        range.text = textBetween(doc, range.from, range.to);
      }
    });
    return false;
  });
  return out;
}
