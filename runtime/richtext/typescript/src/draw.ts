// What someone else changed, drawn into the editor as the smallest
// replacement (#1348). A draw writes nothing to the draft. It steps around
// what stayed, so the cursor, the selection and an input method's
// composition stay where they are, and ProseMirror's own mapping carries the
// undo history and every decoration across.

import { Fragment, Slice, type Node as ProseNode } from 'prosemirror-model';
import { NodeSelection, Selection, TextSelection, type EditorState, type Transaction } from 'prosemirror-state';
import { AddMarkStep, RemoveMarkStep, ReplaceAroundStep, ReplaceStep } from 'prosemirror-transform';
import type { EditorView } from 'prosemirror-view';

import { CellSelection } from './cells.js';
import { diffText, longestIncreasing, mapPosition } from './diff.js';
import { columnCount, isFull, isTable } from './grid.js';
import { ATOM } from './spec.js';

/** How the blocks in the editor are known. */
export interface Ids {
  /** The id of a block, which the editor may know and the block not carry yet. */
  readonly of: (node: ProseNode) => string | undefined;
  /** Leaves out ids that blocks do not carry yet, since writing one draws its block again. */
  readonly hold: boolean;
}

const CARRIED: Ids = { of: node => (typeof node.attrs['id'] === 'string' ? node.attrs['id'] : undefined), hold: false };

/** Makes a block at a position another with the same id, by the steps that come from one to the other. */
export function redraw(tr: Transaction, pos: number, old: ProseNode, next: ProseNode): void {
  new Drawing(tr, CARRIED).blocks(old, next, pos + 1);
}

/**
 * Takes the browser's own cursor into the editor. An arrow key moves it a
 * little before the browser says so, and a draw in between would put it back
 * where it was: the key would be lost, and what is typed next would go to
 * the old place. A word being composed holds the cursor by itself.
 * ProseMirror has this step and no name for it in its types.
 */
export function readCursor(view: EditorView): void {
  const { domObserver } = view as unknown as { readonly domObserver?: { flush(): void } };
  if (!view.composing) domObserver?.flush();
}

/**
 * A transaction that shows `next` in the editor, or undefined when it shows
 * it already. The selection stays with the text it was in, also when that
 * text's block was moved or wrapped.
 */
export function drawTransaction(state: EditorState, next: ProseNode, ids: Ids = CARRIED): Transaction | undefined {
  if (state.doc === next || state.doc.content.findDiffStart(next.content) === null) return undefined;
  const { tr } = state;
  new Drawing(tr, ids).blocks(tr.doc, next, 0);
  if (!tr.docChanged) return undefined;
  keepSelection(state, tr);
  // A change of the document clears the marks chosen for the next
  // character. This change is someone else's.
  if (state.storedMarks) tr.setStoredMarks(state.storedMarks);
  return tr.setMeta('addToHistory', false);
}

/** A child that stays: its place in the old parent, and in the new. */
interface Pair {
  readonly i: number;
  readonly j: number;
}

/** The children that stay: so many at the start, so many at the end, and some of those between, in order. */
interface Staying {
  readonly head: number;
  readonly between: readonly Pair[];
  readonly tail: number;
}

/** The steps from one document to another, added to a transaction. */
class Drawing {
  constructor(
    private readonly tr: Transaction,
    private readonly ids: Ids,
  ) {}

  /** What makes two blocks the same one: the id, or for a wrapper the reader made, what is in it. */
  private keyOf(node: ProseNode): string {
    const id = this.ids.of(node);
    if (id !== undefined) return id;
    const { firstChild } = node;
    return `${node.type.name}>${firstChild !== null && !node.isTextblock ? this.keyOf(firstChild) : ''}`;
  }

  /** Whether a node can become the other by its type and attributes and its content's own changes. */
  private pairs(old: ProseNode, next: ProseNode): boolean {
    if (this.keyOf(old) !== this.keyOf(next)) return false;
    if (old.type === next.type) return true;
    // The marks and atoms one kind of block takes may be more than another's.
    return old.type.spec.content === next.type.spec.content && old.type.markSet === next.type.markSet && !old.isLeaf && !next.isLeaf;
  }

  /** Draws one parent's children. */
  blocks(old: ProseNode, next: ProseNode, start: number): void {
    if (old.content === next.content) return;
    const stay = this.staying(old, next);
    this.draw(old, next, start, stay, isTable(old) && isTable(next) ? cellsStaying(old, next, stay) : undefined);
  }

  /** The children of the one that become children of the other, in order. */
  private staying(old: ProseNode, next: ProseNode): Staying {
    const most = Math.min(old.childCount, next.childCount);
    let head = 0;
    while (head < most && (old.child(head) === next.child(head) || this.pairs(old.child(head), next.child(head)))) head++;
    let tail = 0;
    while (tail < most - head && (old.child(old.childCount - 1 - tail) === next.child(next.childCount - 1 - tail) || this.pairs(old.child(old.childCount - 1 - tail), next.child(next.childCount - 1 - tail)))) tail++;

    // Of the blocks between the common ends that are in both, the longest run
    // in the same order stays, and the rest go and come.
    const before = new Map<string, number>();
    for (let i = head; i < old.childCount - tail; i++) if (!before.has(this.keyOf(old.child(i)))) before.set(this.keyOf(old.child(i)), i);
    const both: Pair[] = [];
    for (let j = head; j < next.childCount - tail; j++) {
      const i = before.get(this.keyOf(next.child(j)));
      if (i === undefined || !this.pairs(old.child(i), next.child(j))) continue;
      before.delete(this.keyOf(next.child(j)));
      both.push({ i, j });
    }
    const rising = longestIncreasing(both.map(one => one.i));
    return { head, between: both.filter((_, n) => rising.has(n)), tail };
  }

  /** Draws the children, from the last to the first, so the positions before a change still hold. */
  private draw(old: ProseNode, next: ProseNode, start: number, stay: Staying, cells?: Staying): void {
    const positions = [start];
    old.forEach(child => void positions.push(positions.at(-1)! + child.nodeSize));
    let i = old.childCount;
    let j = next.childCount;
    const kept = (oldIndex: number, nextIndex: number): void => {
      this.replace(old, next, positions, oldIndex + 1, i, nextIndex + 1, j);
      this.block(old.child(oldIndex), next.child(nextIndex), positions[oldIndex]!, cells);
      [i, j] = [oldIndex, nextIndex];
    };
    for (let n = 1; n <= stay.tail; n++) kept(old.childCount - n, next.childCount - n);
    for (let n = stay.between.length - 1; n >= 0; n--) kept(stay.between[n]!.i, stay.between[n]!.j);
    for (let n = stay.head - 1; n >= 0; n--) kept(n, n);
    this.replace(old, next, positions, 0, i, 0, j);
  }

  private block(old: ProseNode, next: ProseNode, pos: number, cells?: Staying): void {
    if (old === next) return;
    if (old.isTextblock) drawInline(this.tr, old, next, pos + 1);
    else if (cells !== undefined && old.type.name === 'tableRow') this.draw(old, next, pos + 1, cells);
    else if (!old.isLeaf) this.blocks(old, next, pos + 1);
    if (old.type === next.type) {
      for (const name of Object.keys(next.attrs)) {
        if (sameAttr(old.attrs[name], next.attrs[name]) || (name === 'id' && this.ids.hold)) continue;
        this.tr.setNodeAttribute(pos, name, next.attrs[name]);
      }
    } else {
      const end = pos + next.nodeSize;
      this.tr.step(new ReplaceAroundStep(pos, end, pos + 1, end - 1, new Slice(Fragment.from(next.copy()), 0, 0), 1, true));
    }
  }

  /** Puts next's children [start, end) where old's [from, to) were. */
  private replace(old: ProseNode, next: ProseNode, positions: readonly number[], from: number, to: number, start: number, end: number): void {
    if (from === to && start === end) return;
    if (to - from >= 1 && end - start === 1 && this.wrap(old, next.child(start), positions[from]!, from, to)) return;
    if (to - from === 1 && end - start >= 1 && this.unwrap(old.child(from), next, positions[from]!, start, end)) return;
    const nodes: ProseNode[] = [];
    for (let n = start; n < end; n++) nodes.push(next.child(n));
    // What goes and what comes are two steps. An undo of what went would
    // otherwise take what stands in its place, which is somebody else's.
    if (to > from) this.tr.step(new ReplaceStep(positions[from]!, positions[to]!, Slice.empty));
    if (nodes.length > 0) this.tr.step(new ReplaceStep(positions[from]!, positions[from]!, new Slice(Fragment.fromArray(nodes), 0, 0)));
  }

  /** Blocks someone put in a quote or a list item: the wrapper goes around them, and they stay. */
  private wrap(old: ProseNode, wrapper: ProseNode, pos: number, from: number, to: number): boolean {
    const chain = [wrapper];
    for (let at = wrapper; !at.isTextblock && at.childCount > 0; ) {
      if (at.childCount === to - from && every(at, 0, at.childCount, (child, n) => this.pairs(old.child(from + n), child))) {
        const inner = at.content;
        const size = inner.size;
        // First the blocks themselves, then the wrapper around them.
        this.blocks(old.copy(Fragment.fromArray(children(old, from, to))), at, pos);
        let shell = chain.at(-1)!.copy();
        for (const outer of chain.slice(0, -1).reverse()) shell = outer.copy(Fragment.from(shell));
        this.tr.step(new ReplaceAroundStep(pos, pos + size, pos, pos + size, new Slice(Fragment.from(shell), 0, 0), chain.length, true));
        return true;
      }
      if (at.childCount !== 1) return false;
      at = at.child(0);
      chain.push(at);
    }
    return false;
  }

  /** Blocks someone took out of a quote or a list item: the wrapper goes, and they stay. */
  private unwrap(wrapper: ProseNode, next: ProseNode, pos: number, start: number, end: number): boolean {
    let depth = 1;
    for (let at = wrapper; !at.isTextblock && at.childCount > 0; at = at.child(0), depth++) {
      if (at.childCount === end - start && every(at, 0, at.childCount, (child, n) => this.pairs(child, next.child(start + n)))) {
        const to = pos + wrapper.nodeSize;
        const lifted = next.copy(Fragment.fromArray(children(next, start, end)));
        this.tr.step(new ReplaceAroundStep(pos, to, pos + depth, to - depth, Slice.empty, 0, true));
        this.blocks(at, lifted, pos);
        return true;
      }
      if (at.childCount !== 1) return false;
    }
    return false;
  }
}

/**
 * The cells of a row that stay, which are those of the columns that do. A
 * cell nobody had made has no id, and is the same cell once it has one: the
 * cursor in it stays when somebody else is the first to type there.
 */
function cellsStaying(old: ProseNode, next: ProseNode, stay: Staying): Staying | undefined {
  if (!isFull(old) || !isFull(next)) return undefined;
  const columns = columnCount(old);
  return { head: Math.min(stay.head, columns), between: stay.between.filter(({ i }) => i < columns), tail: Math.max(0, columns - (old.childCount - stay.tail)) };
}

function sameAttr(a: unknown, b: unknown): boolean {
  return a === b || JSON.stringify(a) === JSON.stringify(b);
}

function children(node: ProseNode, from: number, to: number): ProseNode[] {
  return node.content.content.slice(from, to);
}

function every(node: ProseNode, from: number, to: number, test: (child: ProseNode, index: number) => boolean): boolean {
  for (let i = from; i < to; i++) if (!test(node.child(i), i - from)) return false;
  return true;
}

/** A block's text, an atom one character, and each character's node. */
function units(node: ProseNode): string {
  let out = '';
  node.forEach(child => {
    out += child.isText ? child.text! : ATOM;
  });
  return out;
}

function drawInline(tr: Transaction, old: ProseNode, next: ProseNode, start: number): void {
  if (old.content === next.content) return;
  const changes = diffText(units(old), units(next));
  let end = old.content.size;
  let nextEnd = next.content.size;
  for (const change of [...changes].reverse()) {
    drawMarks(tr, old, next, change.to, end, change.end - change.to, start);
    // Two steps, as for blocks. The new text comes first, so a cursor after
    // the old one stands after it.
    const [from, size] = [start + change.from, change.end - change.start];
    if (size > 0) tr.step(new ReplaceStep(from, from, new Slice(next.content.cut(change.start, change.end), 0, 0)));
    if (change.to > change.from) tr.step(new ReplaceStep(from + size, start + change.to + size, Slice.empty));
    end = change.from;
    nextEnd = change.start;
  }
  drawMarks(tr, old, next, 0, end, nextEnd - end, start);
}

/** Over text that did not change: the marks that did, and an atom that became another. */
function drawMarks(tr: Transaction, old: ProseNode, next: ProseNode, from: number, to: number, shift: number, start: number): void {
  let at = to;
  while (at > from) {
    const was = nodeBefore(old, at);
    const is = nodeBefore(next, at + shift);
    const low = Math.max(from, was.start, is.start - shift);
    if (!was.node.isText && !(was.node.type === is.node.type && sameAttr(was.node.attrs, is.node.attrs))) {
      tr.step(new ReplaceStep(start + low, start + at, new Slice(Fragment.from(is.node), 0, 0)));
    } else if (was.node.marks !== is.node.marks) {
      for (const mark of was.node.marks) if (!mark.isInSet(is.node.marks)) tr.step(new RemoveMarkStep(start + low, start + at, mark));
      for (const mark of is.node.marks) if (!mark.isInSet(was.node.marks)) tr.step(new AddMarkStep(start + low, start + at, mark));
    }
    at = low;
  }
}

function nodeBefore(parent: ProseNode, offset: number): { readonly node: ProseNode; readonly start: number } {
  const { node, offset: start } = parent.childBefore(offset);
  return { node: node!, start };
}

/**
 * The selection after a draw. Text another person puts exactly at the cursor
 * goes after it, so two people typing at the end of a line do not weave
 * their words together, and a selection does not grow at its edges.
 */
function keepSelection(state: EditorState, tr: Transaction): void {
  const { selection } = state;
  if (selection instanceof NodeSelection) {
    const id = selection.node.attrs['id'] as unknown;
    if (!tr.mapping.mapResult(selection.from).deletedAfter || typeof id !== 'string') return;
    const pos = findBlock(tr.doc, id);
    if (pos !== undefined && NodeSelection.isSelectable(tr.doc.nodeAt(pos)!)) tr.setSelection(NodeSelection.create(tr.doc, pos));
    return;
  }
  if (selection instanceof CellSelection) {
    // The rows of the table may have moved under it.
    tr.setSelection(CellSelection.create(tr.doc, keepPosition(state, tr, selection.anchor, -1), keepPosition(state, tr, selection.head, -1)));
    return;
  }
  if (!(selection instanceof TextSelection)) return;
  const forward = selection.anchor <= selection.head;
  const anchor = keepPosition(state, tr, selection.anchor, selection.empty || !forward ? -1 : 1);
  const head = selection.empty ? anchor : keepPosition(state, tr, selection.head, forward ? -1 : 1);
  const [$anchor, $head] = [tr.doc.resolve(anchor), tr.doc.resolve(head)];
  tr.setSelection($anchor.parent.inlineContent && $head.parent.inlineContent ? new TextSelection($anchor, $head) : Selection.near($head));
}

function keepPosition(state: EditorState, tr: Transaction, pos: number, side: -1 | 1): number {
  const mapped = tr.mapping.mapResult(pos, side);
  const $mapped = tr.doc.resolve(mapped.pos);
  const $old = state.doc.resolve(pos);
  const id = $old.parent.attrs['id'] as unknown;
  if ($mapped.parent.inlineContent && (typeof id !== 'string' || $mapped.parent.attrs['id'] === id)) return mapped.pos;
  // The block was taken out in one place and put in at another.
  const found = typeof id === 'string' ? findBlock(tr.doc, id) : undefined;
  const block = found === undefined ? null : tr.doc.nodeAt(found);
  if (found === undefined || !block?.isTextblock) return mapped.pos;
  return found + 1 + mapPosition(diffText(units($old.parent), units(block)), $old.parentOffset, side);
}

/** Where a block is, by its id. */
export function findBlock(doc: ProseNode, id: string): number | undefined {
  let found: number | undefined;
  doc.descendants((node, pos) => {
    if (found !== undefined || node.isInline) return false;
    if (node.attrs['id'] === id) found = pos;
    return found === undefined && !node.isTextblock;
  });
  return found;
}
