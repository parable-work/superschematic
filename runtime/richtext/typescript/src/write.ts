// An edit in the editor, written to the draft's tree as the smallest edit
// (#1348). Nothing is deleted: a block that leaves the document is emptied
// and marked gone, so what another person adds to it meanwhile still shows,
// and one that comes back loses the mark.
//
// The work is in proportion to what changed. ProseMirror's documents share
// the nodes an edit did not touch, so walking the old one beside the new,
// past the children that are the same object, leads straight to the change.
// Typing, and a change of a block's type or attributes, is written to the
// blocks it is in and nothing else. An edit that adds, removes or moves
// blocks sets right the lists of blocks it touches: each block shown there
// becomes a child of the one it is shown in.

import type { Fragment, Node as ProseNode } from 'prosemirror-model';
import { LoroText, type TreeID } from 'loro-crdt';

import { longestIncreasing } from './diff.js';
import { clearText, present, readContent, writeText } from './inline.js';
import { UNSHOWN, sameJson, type BlockRule } from './spec.js';
import type { BlockTree, TreeBlock } from './tree.js';

/** What a push leaves the editor to do. */
export interface Pushed {
  /** The blocks that have an id now and do not carry it, by their position in the new document. */
  readonly ids: readonly { readonly pos: number; readonly id: TreeID }[];
  /** The editor may show what the tree does not: blocks moved, or something was refused. */
  readonly check: boolean;
  /** The draft did not take something the editor shows: an attribute its rules refuse, or a stray U+FFFC. */
  readonly refused: boolean;
}

/** A block whose own content or attributes changed where it stands. */
interface Edit {
  readonly block: TreeBlock;
  readonly before: ProseNode;
  readonly node: ProseNode;
  readonly pos: number;
  /** The paragraph is the text of a block that holds blocks, not a block of the tree. */
  readonly stray: boolean;
}

/** A block the new document has in a list being set right. */
interface Want {
  readonly node: ProseNode;
  readonly pos: number;
  /** Its block in the tree, once it has one. */
  block: TreeBlock | undefined;
  /** The same block in the old document. */
  before: ProseNode | undefined;
  level: Level | undefined;
}

/** The part of a list of blocks being set right, between two that stay. */
interface Level {
  readonly wants: Want[];
  /** The parent's children the part stands between, undefined at an end. */
  readonly after: TreeBlock | undefined;
  readonly until: TreeBlock | undefined;
  /** The paragraph that shows the parent's own text stays, before the part. */
  readonly keepsStray: boolean;
}

export class Writer {
  /**
   * The ids of blocks that do not carry theirs yet. Writing an attribute
   * draws the block again, which would end an input method's composition in
   * it, so the id waits here until the composition is over.
   */
  private readonly pending = new WeakMap<ProseNode, TreeID>();
  private edits: Edit[] = [];
  private refused = false;
  private whole = false;

  // One structural push's state.
  private was = new Map<TreeID, ProseNode>();
  private now = new Set<TreeID>();
  private claimed = new Set<TreeID>();
  /** The old blocks collect went into child by child beside the new one, so it noted nothing of the children that stayed. */
  private entered = new Map<ProseNode, ProseNode>();

  constructor(
    private readonly tree: BlockTree,
    private readonly caret: () => number | undefined,
  ) {}

  /** The id of a block in the editor, if it is one of the tree's. */
  idOf(node: ProseNode): TreeID | undefined {
    return this.tree.get(node.attrs['id'] as string | null)?.id ?? this.pending.get(node);
  }

  /** Holds a block's id until it can be written into the editor. */
  hold(node: ProseNode, id: TreeID): void {
    this.pending.set(node, id);
  }

  /**
   * Writes what made `after` of `before`. The caller commits. With `whole`
   * every block is looked at, changed or not.
   */
  push(before: ProseNode, after: ProseNode, whole = false): Pushed {
    this.edits = [];
    this.refused = false;
    this.whole = whole;
    if (!whole && this.pair(before.content, after.content, 0, undefined)) {
      for (const edit of this.edits) this.write(edit);
      return { ids: [], check: this.refused, refused: this.refused };
    }
    this.was = new Map();
    this.now = new Set();
    this.claimed = new Set();
    this.entered = new Map([[before, after]]);
    this.collect(before.content, after.content);
    const level = this.build(undefined, before, after, 0);
    this.place(undefined, level);
    for (const id of this.was.keys()) if (!this.claimed.has(id)) this.leave(this.tree.get(id)!);
    const ids: { pos: number; id: TreeID }[] = [];
    listIds(level, ids);
    return { ids, check: true, refused: this.refused };
  }

  // Edits in place.

  /** Pairs two lists of blocks, one to one. False when the blocks themselves differ. */
  private pair(before: Fragment, after: Fragment, pos: number, stray: TreeBlock | undefined): boolean {
    if (before === after) return true;
    const { head, tail } = common(before, after);
    const count = after.childCount - head - tail;
    if (before.childCount - head - tail !== count) return false;
    let at = pos;
    for (let i = 0; i < head; i++) at += after.child(i).nodeSize;
    for (let i = head; i < head + count; i++) {
      if (!this.pairBlock(before.child(i), after.child(i), at, i === 0 ? stray : undefined)) return false;
      at += after.child(i).nodeSize;
    }
    return true;
  }

  private pairBlock(before: ProseNode, node: ProseNode, pos: number, stray: TreeBlock | undefined): boolean {
    if (before === node) return true;
    const rule = this.ruleOf(node);
    const id = this.idOf(before);
    if (id === undefined) {
      // A paragraph that shows its parent's own text, or an item the reader
      // made around a block that was in none: neither is in the tree.
      if (this.idOf(node) !== undefined || !node.sameMarkup(before)) return false;
      if (rule.content !== 'text') return this.pair(before.content, node.content, pos + 1, stray);
      if (stray === undefined) return false;
      this.edits.push({ block: stray, before, node, pos, stray: true });
      return true;
    }
    if (this.idOf(node) !== id) {
      if (before.attrs['id'] !== null || node.attrs['id'] !== null || before.type !== node.type) return false;
      this.pending.set(node, id);
    }
    const from = this.ruleOf(before);
    if (from.content !== rule.content || from.item !== rule.item) return false;
    const block = this.tree.get(id)!;
    this.edits.push({ block, before, node, pos, stray: false });
    if (rule.content === 'text' || rule.content === 'none') return true;
    return this.pair(before.content, node.content, pos + 1, this.showsStray(block, before) ? block : undefined);
  }

  private write({ block, before, node, pos, stray }: Edit): void {
    if (stray) {
      if (before.content !== node.content) this.writeContent(block, node, pos);
      this.tree.changed(block);
      return;
    }
    const attributes = !node.sameMarkup(before) || block.gone;
    if (attributes) this.writeMarkup(block, node);
    if (this.ruleOf(node).content === 'text' && this.reads(before, node)) this.writeContent(block, node, pos);
    this.tree.changed(block);
    if (!this.refused && this.ruleOf(node).content === 'text' && node.attrs['id'] === block.id) this.tree.prime(block, node);
  }

  // Lists of blocks set right.

  /** Notes the ids of every block in what changed, in the old document and in the new. */
  private collect(before: Fragment, after: Fragment): void {
    const { head, tail } = this.common(before, after);
    const old = new Map<TreeID, ProseNode>();
    for (let i = head; i < before.childCount - tail; i++) {
      const id = this.idOf(before.child(i));
      if (id !== undefined && !old.has(id)) old.set(id, before.child(i));
      else this.note(before.child(i), node => this.noteWas(node));
    }
    for (let i = head; i < after.childCount - tail; i++) {
      const node = after.child(i);
      const id = this.idOf(node);
      const same = id === undefined || this.now.has(id) ? undefined : old.get(id);
      if (same === undefined) {
        this.note(node, inner => this.noteNow(inner));
        continue;
      }
      old.delete(id!);
      this.was.set(id!, same);
      this.now.add(id!);
      if (same === node && !this.whole) continue;
      if (same.isTextblock || node.isTextblock) {
        this.note(same, inner => this.noteWas(inner));
        this.note(node, inner => this.noteNow(inner));
      } else {
        this.entered.set(same, node);
        this.collect(same.content, node.content);
      }
    }
    for (const node of old.values()) this.note(node, inner => this.noteWas(inner));
  }

  private note(node: ProseNode, visit: (node: ProseNode) => void): void {
    visit(node);
    if (!node.isTextblock) node.forEach(child => this.note(child, visit));
  }

  private noteWas(node: ProseNode): void {
    const id = this.idOf(node);
    if (id !== undefined && !this.was.has(id)) this.was.set(id, node);
  }

  private noteNow(node: ProseNode): void {
    const id = this.idOf(node);
    if (id !== undefined) this.now.add(id);
  }

  /** Keeps all of a block that did not change. */
  private keep(node: ProseNode): void {
    this.note(node, inner => {
      const id = this.idOf(inner);
      if (id !== undefined && this.was.has(id)) this.claimed.add(id);
    });
  }

  /** What a list of blocks is to be, and which block of the tree each one is. */
  private build(parent: TreeBlock | undefined, old: ProseNode | undefined, node: ProseNode, pos: number): Level {
    const before = old?.content;
    const after = node.content;
    let { head, tail } = before ? this.common(before, after) : { head: 0, tail: 0 };
    const stray = parent !== undefined && before !== undefined && this.showsStray(parent, before);
    let from = head > 0 ? this.anchor(after.child(head - 1), parent) : null;
    let until = tail > 0 ? this.anchor(after.child(after.childCount - tail), parent) : null;
    if (before && (head > 0 || tail > 0)) {
      // A block can show in one place and hang in the tree under another: a
      // child of a block that left, or of a paragraph. When what stays on
      // the two sides hangs under one block, or under a block of the part
      // itself, nothing can be put between, so the whole list is set right.
      const strayFirst = stray && head > 0;
      const tangled =
        (from === undefined && !(strayFirst && head === 1)) ||
        until === undefined ||
        (from !== null && from === until) ||
        (until !== null && this.isAmong(until, after, head, after.childCount - tail)) ||
        (stray && head === 0);
      if (tangled) {
        for (let i = 0; i < before.childCount; i++) this.note(before.child(i), node => this.noteWas(node));
        for (let i = 0; i < after.childCount; i++) this.note(after.child(i), node => this.noteNow(node));
        head = tail = 0;
        from = until = null;
      }
    }
    const wants: Want[] = [];
    const entered = old !== undefined && this.entered.get(old) === node;
    let at = pos;
    after.forEach((child, _, i) => {
      if (i >= head && i < after.childCount - tail) wants.push({ node: child, pos: at, block: this.claim(child), before: undefined, level: undefined });
      else if (!entered) this.keep(child);
      at += child.nodeSize;
    });
    if (before) this.adopt(before, head, before.childCount - tail, wants);
    for (const want of wants) want.before = want.block && this.was.get(want.block.id);
    // A block that stays has first claim on what was in it, before a copy.
    for (const want of [...wants.filter(one => one.before), ...wants.filter(one => !one.before)]) {
      const content = this.ruleOf(want.node).content;
      if (want.before === want.node && !this.whole) this.keep(want.node);
      else if (content !== 'text' && content !== 'none') {
        const from = want.before && this.holdsBlocks(want.before) ? want.before : undefined;
        want.level = this.build(want.block, from, want.node, want.pos + 1);
      }
    }
    return { wants, after: from ?? undefined, until: until ?? undefined, keepsStray: stray && head > 0 };
  }

  /** The block of the tree a node in the editor is, if it is still free to be it. */
  private claim(node: ProseNode): TreeBlock | undefined {
    const block = this.tree.get(this.idOf(node));
    if (block === undefined || this.claimed.has(block.id)) return undefined;
    // An id outside what changed is a copy's, unless its block left the
    // document before and now comes back.
    if (!this.was.has(block.id) && !(block.gone && !this.tree.strayText(block))) return undefined;
    this.claimed.add(block.id);
    return block;
  }

  /**
   * Gives a block with no id the place of one that went: first of one with
   * equal content, then in order by kind between the blocks that match. A
   * command that makes a paragraph a heading may drop the id, and it is
   * still the same block.
   */
  private adopt(before: Fragment, from: number, to: number, wants: Want[]): void {
    for (let i = 0; i + 1 < wants.length; i++) {
      // Enter at the start of a line leaves the line's id on the empty half.
      const [first, second] = [wants[i]!, wants[i + 1]!];
      const old = first.block && this.was.get(first.block.id);
      if (!old || second.block || !isBlank(first.node) || isBlank(old)) continue;
      if (this.kindOf(second.node) !== this.kindOf(old) || !second.node.content.eq(old.content)) continue;
      second.block = first.block;
      first.block = undefined;
    }
    if (!wants.some(want => want.block === undefined)) return;
    const free: { readonly index: number; readonly block: TreeBlock; readonly node: ProseNode }[] = [];
    const place = new Map<TreeID, number>();
    for (let i = from; i < to; i++) {
      const block = this.tree.get(this.idOf(before.child(i)));
      if (block === undefined) continue;
      if (!place.has(block.id)) place.set(block.id, i);
      if (!this.claimed.has(block.id) && !this.now.has(block.id)) free.push({ index: i, block, node: before.child(i) });
    }
    if (free.length === 0) return;
    let start = 0;
    while (start < wants.length) {
      let end = start;
      while (end < wants.length && wants[end]!.block === undefined) end++;
      const low = start > 0 ? (place.get(wants[start - 1]!.block!.id) ?? -1) : -1;
      const high = end < wants.length ? (place.get(wants[end]!.block!.id) ?? Infinity) : Infinity;
      const gap = wants.slice(start, end);
      const here = free.filter(one => one.index > low && one.index < high && !this.claimed.has(one.block.id));
      const take = (want: Want, one: (typeof free)[number]): void => {
        want.block = one.block;
        this.claimed.add(one.block.id);
        here.splice(here.indexOf(one), 1);
      };
      if (gap.length * here.length <= 10_000) {
        for (const want of gap) {
          const equal = here.find(one => one.node.type === want.node.type && one.node.content.eq(want.node.content));
          if (equal) take(want, equal);
        }
      }
      let next = 0;
      for (const want of gap) {
        if (want.block !== undefined) continue;
        const found = here.findIndex((one, i) => i >= next && this.kindOf(one.node) === this.kindOf(want.node));
        if (found < 0) continue;
        take(want, here[found]!);
        next = found;
      }
      start = end + 1;
    }
  }

  /** Makes a part of a parent's children what it is to be, moving as few as it can. */
  private place(parent: TreeBlock | undefined, level: Level): void {
    const siblings = this.tree.childrenOf(parent);
    const start = level.after ? siblings.indexOf(level.after) : -1;
    const stop = level.until ? siblings.indexOf(level.until) : siblings.length;
    const places = level.wants.length > 8 ? new Map(siblings.map((block, i) => [block, i])) : undefined;
    const direct = level.wants.flatMap(want => {
      if (want.block === undefined || want.block.parent !== parent) return [];
      const index = places ? places.get(want.block)! : siblings.indexOf(want.block);
      return index > start && index < stop ? [{ want, index }] : [];
    });
    const rising = longestIncreasing(direct.map(one => one.index));
    const stays = new Set(direct.filter((_, i) => rising.has(i)).map(one => one.want));
    const parts = new Set(level.wants.map(want => want.block));
    // A block that shows nothing of its own, such as an item of another
    // kind of list whose content was lifted out of it, has now given its
    // content away.
    const empty = siblings.slice(start + 1, Math.max(stop, start + 1)).filter(block => !block.gone && !parts.has(block) && !this.was.has(block.id));

    let cursor = start;
    for (const want of level.wants) {
      if (want.block === undefined) want.block = this.create(parent, ++cursor, want.node, want.pos);
      else {
        if (stays.has(want)) cursor = siblings.indexOf(want.block, cursor + 1);
        else {
          const index = want.block.parent === parent ? siblings.indexOf(want.block) : -1;
          if (index < 0 || index > cursor) cursor++;
          this.tree.tree.move(want.block.id, parent?.id, cursor);
          this.tree.move(want.block, parent, cursor);
        }
        // A divider's own text, which shows after it, is now a block's.
        const stray = this.ruleOf(want.node).content === 'none' && this.tree.strayText(want.block);
        if (want.before !== want.node || stray) this.rewrite(want.block, want);
      }
      if (want.level) this.place(want.block, want.level);
    }
    for (const block of empty) this.leave(block);
  }

  private create(parent: TreeBlock | undefined, index: number, node: ProseNode, pos: number): TreeBlock {
    const id = this.tree.tree.createNode(parent?.id, index).id;
    const block = this.tree.add(id, parent, index);
    this.claimed.add(id);
    const { data } = this.tree.tree.getNodeByID(id)!;
    block.type = node.type.name;
    data.set('type', node.type.name);
    // Every block has its text from the start, so two people never make it
    // at once, one losing what they typed.
    block.text = data.setContainer('text', new LoroText());
    for (const [name, value] of Object.entries(this.attrsOf(node))) {
      block.attrs.set(name, value);
      data.set(`a:${name}`, value as never);
    }
    if (this.ruleOf(node).content === 'text') this.writeContent(block, node, pos);
    return block;
  }

  private rewrite(block: TreeBlock, want: Want): void {
    const { node, before } = want;
    if (before === undefined || block.gone || !node.sameMarkup(before)) this.writeMarkup(block, node);
    if (this.ruleOf(node).content === 'text') {
      if (before === undefined || this.reads(before, node)) this.writeContent(block, node, want.pos);
    } else if (!want.level?.keepsStray) clearText(block.text);
    this.tree.changed(block);
  }

  // One block.

  /** Writes a block's type and attributes where they differ from what it shows. */
  private writeMarkup(block: TreeBlock, node: ProseNode): void {
    const { data } = this.tree.tree.getNodeByID(block.id)!;
    const want = this.attrsOf(node);
    const set = (name: string, value: unknown): void => {
      if (value === undefined) {
        if (!block.attrs.delete(name)) return;
        data.delete(`a:${name}`);
      } else {
        block.attrs.set(name, value);
        data.set(`a:${name}`, value as never);
      }
    };
    const shown = this.tree.shownAs(block);
    if (block.gone) {
      block.gone = false;
      data.delete('gone');
    }
    if (shown.type !== node.type.name || (block.type !== node.type.name && this.tree.rules.get(block.type) !== undefined)) {
      block.type = node.type.name;
      data.set('type', node.type.name);
      for (const name of [...block.attrs.keys()]) if (!(name in want)) set(name, undefined);
      for (const [name, value] of Object.entries(want)) if (!sameJson(block.attrs.get(name), value)) set(name, value);
    } else {
      for (const [name, rule] of Object.entries(shown.rule.attrs)) {
        if (!sameJson(want[name] ?? rule.default, shown.attrs[name])) set(name, want[name]);
      }
    }
    this.tree.changed(block);
  }

  /** The attributes of a node as the draft holds them. One the block's rules refuse is left out. */
  private attrsOf(node: ProseNode): Record<string, unknown> {
    const rules = this.ruleOf(node).attrs;
    const out: Record<string, unknown> = {};
    for (const [name, value] of Object.entries(present(node.attrs))) {
      if (name === 'id') continue;
      if (rules[name]?.accepts(value)) out[name] = value;
      else this.refused = true;
    }
    return out;
  }

  private writeContent(block: TreeBlock, node: ProseNode, pos: number): void {
    if (block.text === undefined) block.text = this.tree.tree.getNodeByID(block.id)!.data.setContainer('text', new LoroText());
    const caret = this.caret();
    const offset = caret === undefined ? undefined : caret - pos - 1;
    const inline = readContent(node.content);
    if (node.textContent.search(UNSHOWN) >= 0) this.refused = true;
    writeText(block.text, inline, node.type.name === 'codeBlock', offset !== undefined && offset >= 0 && offset <= node.content.size ? offset : undefined);
    this.tree.changed(block);
  }

  /** A block that left the document: emptied and marked, never deleted. */
  private leave(block: TreeBlock): void {
    clearText(block.text);
    if (!block.gone) {
      block.gone = true;
      this.tree.tree.getNodeByID(block.id)!.data.set('gone', true);
    }
    this.tree.changed(block);
  }

  // Questions.

  private common(before: Fragment, after: Fragment): { head: number; tail: number } {
    return this.whole ? { head: 0, tail: 0 } : common(before, after);
  }

  /** Whether a text block's content reads differently now. A block that was code hid its marks, which would come back. */
  private reads(before: ProseNode, node: ProseNode): boolean {
    return before.content !== node.content || before.type.spec.code !== node.type.spec.code;
  }

  private ruleOf(node: ProseNode): BlockRule {
    const rule = this.tree.rules.get(node.type.name);
    if (rule === undefined) throw new Error(`richtext: the editor's schema has a block the field does not: ${node.type.name}`);
    return rule;
  }

  private holdsBlocks(node: ProseNode): boolean {
    const { content } = this.ruleOf(node);
    return content === 'blocks' || content === 'items';
  }

  /** Which blocks can take each other's place: text for text, a list for a list of the same items. */
  private kindOf(node: ProseNode): string {
    const rule = this.ruleOf(node);
    if (rule.content === 'none') return node.type.name;
    return rule.isItem ? 'item' : `${rule.content}:${rule.item ?? ''}`;
  }

  /** Whether the first block a parent shows is its own text, which is no block of the tree. */
  private showsStray(parent: TreeBlock, shown: ProseNode | Fragment): boolean {
    if (!this.tree.strayText(parent)) return false;
    let first = shown.childCount > 0 ? shown.child(0) : null;
    while (first !== null && this.idOf(first) === undefined) {
      if (first.isTextblock) return true;
      first = first.firstChild;
    }
    return false;
  }

  /**
   * The child of `parent` that a block shown in it hangs under, or
   * undefined when there is none: a paragraph that is the parent's own text.
   */
  private anchor(node: ProseNode, parent: TreeBlock | undefined): TreeBlock | undefined {
    let inner: ProseNode | null = node;
    let id = this.idOf(node);
    while (id === undefined && inner !== null && !inner.isTextblock) {
      inner = inner.firstChild;
      if (inner !== null) id = this.idOf(inner);
    }
    let block = this.tree.get(id);
    while (block !== undefined && block.parent !== parent) block = block.parent;
    return block;
  }

  private isAmong(block: TreeBlock, content: Fragment, from: number, to: number): boolean {
    for (let i = from; i < to; i++) if (this.idOf(content.child(i)) === block.id) return true;
    return false;
  }
}

/** Whether a block holds no text and no atom, however many empty blocks are in it. */
function isBlank(node: ProseNode): boolean {
  if (node.isTextblock) return node.content.size === 0;
  let blank = !node.isLeaf;
  node.forEach(child => {
    blank &&= isBlank(child);
  });
  return blank;
}

function listIds(level: Level, out: { pos: number; id: TreeID }[]): void {
  for (const want of level.wants) {
    if (want.node.attrs['id'] !== want.block!.id) out.push({ pos: want.pos, id: want.block!.id });
    if (want.level) listIds(want.level, out);
  }
}

/** How many children two lists share, as the same objects, at each end. */
function common(before: Fragment, after: Fragment): { head: number; tail: number } {
  const most = Math.min(before.childCount, after.childCount);
  let head = 0;
  while (head < most && before.child(head) === after.child(head)) head++;
  let tail = 0;
  while (tail < most - head && before.child(before.childCount - 1 - tail) === after.child(after.childCount - 1 - tail)) tail++;
  return { head, tail };
}
