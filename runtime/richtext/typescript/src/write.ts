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
//
// A table's columns and rows are such a list. Its cells are not: a cell's
// place comes from the row it is in and the column it names, so an edit
// makes, moves or empties the cells it changed and lays out none.

import type { Fragment, Node as ProseNode } from 'prosemirror-model';
import { LoroText, type TreeID } from 'loro-crdt';

import { longestIncreasing } from './diff.js';
import { columnCount, isBlank, partsOf } from './grid.js';
import { clearText, present, readContent, writeText } from './inline.js';
import { MOST_COLUMNS, UNSHOWN, sameJson, type BlockRule } from './spec.js';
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
  /** The blocks of a row's cells, by the cell's place. */
  cells: (TreeBlock | undefined)[] | undefined;
}

/** A block of the old document that no block of the new one has, by its place in its list. */
interface Free {
  readonly index: number;
  readonly block: TreeBlock;
  readonly node: ProseNode;
}

/** The part of a list of blocks being set right, between two that stay. */
interface Level {
  readonly wants: Want[];
  /** How many of the list's blocks come before the part. */
  readonly head: number;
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
  /** The blocks this push made. */
  private made = new Set<TreeBlock>();
  /** The items whose own text shows in a list that is laid out anew, or that goes. */
  private lifted: TreeBlock[] = [];
  /** The tables it set right, each by its columns and rows. */
  private lines: TreeBlock[] = [];
  private ids: { pos: number; id: TreeID }[] = [];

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
    this.claimed = new Set();
    if (!whole && this.pair(before.content, after.content, 0, undefined)) {
      for (const edit of this.edits) this.write(edit);
      return { ids: [], check: this.refused, refused: this.refused };
    }
    this.was = new Map();
    this.now = new Set();
    this.entered = new Map([[before, after]]);
    this.made = new Set();
    this.lifted = [];
    this.lines = [];
    this.ids = [];
    this.collect(before.content, after.content);
    const level = this.build(undefined, before, after, 0);
    for (const [id, node] of this.was) if (!this.claimed.has(id) && this.holdsBlocks(node)) this.lifted.push(...this.tree.lifted(this.tree.get(id)));
    this.place(undefined, level);
    for (const id of this.was.keys()) if (!this.claimed.has(id)) this.leave(this.tree.get(id)!);
    for (const item of this.lifted) if (!this.claimed.has(item.id)) this.clear(item);
    for (const line of this.lines) this.uphold(line);
    listIds(level, this.ids);
    return { ids: this.ids, check: true, refused: this.refused };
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
      // It shows for its text alone, so an empty one is a block by itself.
      if (stray === undefined || node.content.size === 0) return false;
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
    const rule = this.ruleOf(node);
    // Text keeps a part of a table that is gone where it is, gone or not.
    if (!node.sameMarkup(before) || (block.gone && !rule.isPart) || this.isAdrift(block, node)) this.writeMarkup(block, node, !rule.isPart);
    if (rule.content === 'text' && this.reads(before, node)) {
      if (rule.isPart) this.writeCell(block, node, pos);
      else this.writeContent(block, node, pos);
    }
    this.tree.changed(block);
    if (!this.refused && rule.content === 'text' && node.attrs['id'] === block.id) this.tree.prime(block, node);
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
        (stray && head === 0) ||
        this.changesOwnText(before, stray && head === 0 ? 1 : head, before.childCount - tail) ||
        // A row and a column added at once may stand in either order.
        (from && until && node.type.name === 'table' && parent!.children.indexOf(from) > parent!.children.indexOf(until));
      if (tangled) {
        // All of it is noted now, so what stayed is kept block by block.
        const noteAll = (inner: ProseNode): void => {
          this.noteWas(inner);
          this.entered.delete(inner);
        };
        for (let i = 0; i < before.childCount; i++) this.note(before.child(i), noteAll);
        for (let i = 0; i < after.childCount; i++) this.note(after.child(i), node => this.noteNow(node));
        head = tail = 0;
        from = until = null;
      }
    }
    if (before && head === 0 && tail === 0) this.lifted.push(...this.tree.lifted(parent));
    const wants: Want[] = [];
    const entered = old !== undefined && this.entered.get(old) === node;
    let at = pos;
    after.forEach((child, _, i) => {
      if (i >= head && i < after.childCount - tail) wants.push({ node: child, pos: at, block: this.claim(child), before: undefined, level: undefined, cells: undefined });
      else if (!entered) this.keep(child);
      at += child.nodeSize;
    });
    if (old) this.adopt(old, node, head, old.childCount - tail, wants);
    for (const want of wants) want.before = want.block && this.was.get(want.block.id);
    // A block that stays has first claim on what was in it, before a copy.
    for (const want of [...wants.filter(one => one.before), ...wants.filter(one => !one.before)]) {
      const content = this.ruleOf(want.node).content;
      // A row from another table is as it was, but its cells name the columns
      // of that one.
      const elsewhere = content === 'row' && want.block !== undefined && want.block.parent !== parent;
      if (want.before === want.node && !this.whole && !elsewhere) this.keep(want.node);
      else if (content === 'row') want.cells = this.claimCells(want.before, want.node);
      else if (content === 'text' || content === 'none') {
        if (want.before && this.holdsBlocks(want.before)) this.lifted.push(...this.tree.lifted(want.block));
      } else {
        const from = want.before && this.holdsBlocks(want.before) ? want.before : undefined;
        want.level = this.build(want.block, from, want.node, want.pos + 1);
      }
    }
    if (node.type.name === 'table') this.adoptCells(old, node, wants, head);
    return { wants, head, after: from ?? undefined, until: until ?? undefined, keepsStray: stray && head > 0 };
  }

  /**
   * Whether what changed holds a paragraph that is the own text of a block
   * that has none to show, such as a table two people's edits left with
   * some. The text gets a block of its own, and leaves the one it was in.
   */
  private changesOwnText(before: Fragment, from: number, to: number): boolean {
    for (let i = from; i < to; i++) if (before.child(i).isTextblock && this.idOf(before.child(i)) === undefined) return true;
    return false;
  }

  /** The block of the tree a node in the editor is, if it is still free to be it. */
  private claim(node: ProseNode): TreeBlock | undefined {
    const block = this.tree.get(this.idOf(node));
    if (block === undefined || this.claimed.has(block.id)) return undefined;
    // An id outside what changed is a copy's, unless its block left the
    // document before and now comes back, or the table it is in hid it.
    if (!this.was.has(block.id) && !this.tree.isAway(block)) return undefined;
    this.claimed.add(block.id);
    return block;
  }

  /**
   * Gives a block with no id the place of one that went: first of one with
   * equal content, then in order by kind between the blocks that match. A
   * command that makes a paragraph a heading may drop the id, and it is
   * still the same block. A column has the content of its first cell, and a
   * row that of the cells whose columns were there before.
   */
  private adopt(old: ProseNode, node: ProseNode, head: number, to: number, wants: readonly Want[]): void {
    const before = old.content;
    for (let i = 0; i + 1 < wants.length; i++) {
      // Enter at the start of a line leaves the line's id on the empty half.
      const [first, second] = [wants[i]!, wants[i + 1]!];
      const was = first.block && this.was.get(first.block.id);
      if (!was || second.block || !isBlank(first.node) || isBlank(was)) continue;
      if (this.kindOf(second.node) !== this.kindOf(was) || !second.node.content.eq(was.content)) continue;
      second.block = first.block;
      first.block = undefined;
    }
    if (!wants.some(want => want.block === undefined)) return;
    const free: Free[] = [];
    const place = new Map<TreeID, number>();
    for (let i = head; i < to; i++) {
      const block = this.tree.get(this.idOf(before.child(i)));
      if (block === undefined) continue;
      if (!place.has(block.id)) place.set(block.id, i);
      if (!this.claimed.has(block.id) && !this.now.has(block.id)) free.push({ index: i, block, node: before.child(i) });
    }
    if (free.length === 0) return;
    if (old.type.name !== 'table' || node.type.name !== 'table') return this.fill(wants, free, place, plain);

    const [was, now] = [partsOf(old), partsOf(node)];
    const columns = new Map([...was.columns.map((column, i) => [column, was.rows[0]?.child(i)] as const), ...now.columns.map((column, i) => [column, now.rows[0]?.child(i)] as const)]);
    const isRow = (one: { readonly node: ProseNode }): boolean => one.node.type.name === 'tableRow';
    this.fill(wants.filter(want => !isRow(want)), free.filter(one => !isRow(one)), place, column => plain(columns.get(column) ?? column));
    const at = new Map(was.columns.map((column, i) => [this.idOf(column), i]));
    const blocks = this.blocksOf(node, wants, head);
    const pairs = now.columns.flatMap((_, i) => {
      const from = at.get(blocks[i]?.id);
      return from === undefined ? [] : [[from, i] as const];
    });
    const there = new Set(was.rows);
    this.fill(wants.filter(isRow), free.filter(isRow), place, row => pairs.map(([from, i]) => plain(row.child(there.has(row) ? from : i))).join());
  }

  /** Gives each run of wanted blocks that have none those that went between the blocks on its two sides. */
  private fill(wants: readonly Want[], free: readonly Free[], place: ReadonlyMap<TreeID, number>, says: (node: ProseNode) => string): void {
    const placeOf = (want: Want | undefined, none: number): number => (want ? (place.get(want.block!.id) ?? none) : none);
    let start = 0;
    while (start < wants.length) {
      let end = start;
      while (end < wants.length && wants[end]!.block === undefined) end++;
      const gap = wants.slice(start, end);
      const [low, high] = [placeOf(wants[start - 1], -1), placeOf(wants[end], Infinity)];
      start = end + 1;
      const here = gap.length === 0 ? [] : free.filter(one => one.index > low && one.index < high && !this.claimed.has(one.block.id));
      if (here.length === 0) continue;
      const take = (want: Want, one: Free): void => {
        want.block = one.block;
        this.claimed.add(one.block.id);
      };
      const equal = groupBy(here, one => says(one.node));
      const matched: { readonly at: number; readonly index: number }[] = [];
      gap.forEach((want, at) => {
        const same = equal.get(says(want.node)) ?? [];
        // Of several that are equal, such as rows, the next after the last
        // that was matched: the ones below one that went stay where they are.
        const last = matched.at(-1)?.index ?? low;
        const [one] = same.splice(Math.max(0, same.findIndex(({ index }) => index > last)), 1);
        if (one === undefined) return;
        take(want, one);
        // An empty block says nothing of the ones beside it.
        if (!isBlank(want.node)) matched.push({ at, index: one.index });
      });
      const rising = longestIncreasing(matched.map(one => one.index));
      const fixed = matched.filter((_, i) => rising.has(i));
      const kinds = groupBy(here, one => this.kindOf(one.node));
      let after = low;
      gap.forEach((want, at) => {
        if (fixed[0]?.at === at) after = fixed.shift()!.index;
        if (want.block !== undefined) return;
        const same = kinds.get(this.kindOf(want.node)) ?? [];
        while (same.length > 0 && (same[0]!.index <= after || this.claimed.has(same[0]!.block.id))) same.shift();
        const one = same[0];
        if (one === undefined || one.index >= (fixed[0]?.index ?? high)) return;
        take(want, one);
        after = one.index;
      });
    }
  }

  // The cells of a table.

  /** The blocks of a row's cells, where the cells say which they are. */
  private claimCells(before: ProseNode | undefined, row: ProseNode): (TreeBlock | undefined)[] {
    const old = before?.type === row.type ? before : undefined;
    const { head, tail } = old ? this.common(old.content, row.content) : { head: 0, tail: 0 };
    const entered = old !== undefined && this.entered.get(old) === row;
    return row.content.content.map((cell, i) => {
      if (i >= head && i < row.childCount - tail) return this.claim(cell);
      if (!entered) this.keep(cell);
      return this.tree.get(this.idOf(cell));
    });
  }

  /** Gives a cell with no id the block of the one that stood in its row and column, if that one went. */
  private adoptCells(old: ProseNode | undefined, table: ProseNode, wants: readonly Want[], head: number): void {
    if (old === undefined) return;
    const columns = this.blocksOf(table, wants, head);
    const places = new Map(partsOf(old).columns.map((column, i) => [this.idOf(column), i]));
    for (const { before, cells } of wants) {
      if (cells === undefined || before === undefined) continue;
      cells.forEach((block, i) => {
        if (block !== undefined) return;
        const place = places.get(columns[i]?.id);
        const cell = place !== undefined && place < before.childCount ? this.tree.get(this.idOf(before.child(place))) : undefined;
        if (cell === undefined || !this.was.has(cell.id) || this.claimed.has(cell.id) || this.now.has(cell.id)) return;
        this.claimed.add(cell.id);
        cells[i] = cell;
      });
    }
  }

  /** The block of each child of a node whose list is being set right. */
  private blocksOf(node: ProseNode, wants: readonly Want[], head: number): (TreeBlock | undefined)[] {
    return node.content.content.map((child, i) => (i >= head && i < head + wants.length ? wants[i - head]!.block : this.tree.get(this.idOf(child))));
  }

  /** Makes the cells of a table what they are to be, once its columns and rows are. */
  private placeCells(old: ProseNode | undefined, table: ProseNode, pos: number, { wants, head }: Level): void {
    const blocks = this.blocksOf(table, wants, head) as TreeBlock[];
    const { columns, rows } = partsOf(table);
    const named = blocks.slice(0, columns.length);
    this.lines.push(...blocks);
    // A row is as it was unless it changed, or a column did under it.
    const before = old && partsOf(old).columns;
    const same = before?.length === named.length && named.every((column, i) => this.idOf(before[i]!) === column.id);
    let at = pos + 1 + columns.reduce((size, column) => size + column.nodeSize, 0);
    const todo: { readonly block: TreeBlock; readonly row: ProseNode; readonly at: number; readonly cells: (TreeBlock | undefined)[] }[] = [];
    rows.forEach((row, i) => {
      const want = wants[columns.length + i - head];
      const cells = want?.cells ?? (same ? undefined : row.content.content.map(cell => this.tree.get(this.idOf(cell))));
      if (cells) todo.push({ block: blocks[columns.length + i]!, row, at: at + 1, cells });
      at += row.nodeSize;
    });
    // A cell that waits for its turn to move is no double of one that has.
    for (const { cells } of todo) for (const cell of cells) if (cell) this.claimed.add(cell.id);
    const left: { readonly row: TreeBlock; readonly column: TreeBlock; readonly pos: number }[] = [];
    for (const { block, row, at: start, cells } of todo) {
      let place = start;
      row.forEach((cell, _, i) => {
        const column = named[i];
        if (column !== undefined) {
          const is = this.placeCell(block, column, cells[i], cell, place);
          if (is === undefined) left.push({ row: block, column, pos: place });
          else if (cell.attrs['id'] !== is.id) this.ids.push({ pos: place, id: is.id });
        }
        place += cell.nodeSize;
      });
    }
    // An empty cell may stand where one that went was, and then shows as it.
    for (const { row, column, pos } of left) {
      // One the document has elsewhere is still to move there.
      const here = this.tree.cellsAt(row, column.id).filter(cell => !this.claimed.has(cell.id));
      const id = (here.find(cell => !cell.gone) ?? here[0])?.id;
      if (id !== undefined) this.ids.push({ pos, id });
    }
  }

  private placeCell(row: TreeBlock, column: TreeBlock, block: TreeBlock | undefined, node: ProseNode, pos: number): TreeBlock | undefined {
    if (block === undefined) {
      // A reader made this cell up, and until it says something it is
      // nobody's to write.
      if (node.content.size === 0 && !this.made.has(row) && !this.made.has(column)) return undefined;
      const made = this.create(row, row.children.length, node, pos);
      this.name(made, column);
      return made;
    }
    const before = this.was.get(block.id) ?? (this.now.has(block.id) ? undefined : node);
    const moves = block.parent !== row || block.column !== column.id;
    const doubles = moves ? this.doublesOf(block) : [];
    if (block.parent !== row) {
      this.tree.tree.move(block.id, row.id, row.children.length);
      this.tree.move(block, row, row.children.length);
    }
    this.name(block, column);
    // A paragraph can become a cell, with the id it had.
    const other = block.type !== node.type.name;
    if (other) this.writeMarkup(block, node);
    if (before === undefined) this.comeBack(block);
    // Of a text two people wrote at one place, this block has only a part.
    if (before === undefined || other || doubles.length > 0 || !before.content.eq(node.content)) this.writeCell(block, node, pos);
    for (const double of doubles) this.empty(double);
    return block;
  }

  private name(cell: TreeBlock, column: TreeBlock): void {
    if (cell.column === column.id) return;
    cell.column = column.id;
    this.tree.tree.getNodeByID(cell.id)!.data.set('column', column.id);
    this.tree.changed(cell);
  }

  /** Writes all a cell shows to one block, whatever others stand at its place. */
  private writeCell(block: TreeBlock, node: ProseNode, pos: number): void {
    if (node.content.size > 0) this.comeBack(block);
    this.writeContent(block, node, pos);
    for (const double of this.doublesOf(block)) this.empty(double);
    this.uphold(block.parent);
    this.uphold(this.tree.get(block.column));
  }

  /** The other cells of a cell's row and column, which show as one with it, but for one the document has elsewhere. */
  private doublesOf(cell: TreeBlock): TreeBlock[] {
    if (cell.type !== 'tableCell' || cell.parent?.type !== 'tableRow' || !cell.parent.parent?.columns?.includes(cell.column ?? '')) return [];
    return this.tree.cellsAt(cell.parent, cell.column).filter(other => other !== cell && !this.claimed.has(other.id));
  }

  /**
   * A row or a column someone deleted shows for as long as it holds text.
   * One this editor shows and has taken the last text out of is here to
   * stay, so it is not gone any more.
   */
  private uphold(line: TreeBlock | undefined): void {
    if (line?.gone && this.tree.rules.get(line.type)?.isPart && !this.tree.holdsText(line)) this.comeBack(line);
  }

  private comeBack(block: TreeBlock): void {
    if (!block.gone) return;
    block.gone = false;
    this.tree.tree.getNodeByID(block.id)!.data.delete('gone');
    this.tree.changed(block);
  }

  // Lists of blocks, written.

  /** Makes a part of a parent's children what it is to be, moving as few as it can. */
  private place(parent: TreeBlock | undefined, level: Level, before?: ProseNode, node?: ProseNode): void {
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
    // A table's own children have none to give.
    const empty = parent?.type === 'table' && node ? this.unhidden(parent, before, node, parts) : siblings.slice(start + 1, Math.max(stop, start + 1)).filter(block => !block.gone && !parts.has(block) && !this.was.has(block.id));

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
        // A divider's own text, or a table's, which shows after it, is now
        // a block's, and so is that of a block whose list is laid out anew.
        const { content } = this.ruleOf(want.node);
        const laid = content === 'none' || (want.level !== undefined && !want.level.keepsStray);
        const stray = content === 'table' ? this.tree.spills(want.block) : laid && this.tree.strayText(want.block);
        if (want.before !== want.node || stray) this.rewrite(want.block, want);
      }
      if (!want.level) continue;
      this.place(want.block, want.level, want.before, want.node);
      if (want.node.type.name === 'table') this.placeCells(want.before, want.node, want.pos, want.level);
      // What was before it here may be in it now.
      cursor = siblings.lastIndexOf(want.block, cursor);
    }
    for (const block of empty) this.leave(block);
  }

  /**
   * The rows and columns of a table that would show beside the ones it is to
   * have, though they did not before: columns without a row, rows without a
   * column, and the columns past the last a table may show, once there are
   * fewer. What is typed in the cells of those shows after the table.
   */
  private unhidden(table: TreeBlock, before: ProseNode | undefined, node: ProseNode, parts: ReadonlySet<TreeBlock | undefined>): TreeBlock[] {
    if (node.childCount === 0) return [];
    const had = before?.type.name === 'table' ? before.content.content : [];
    const full = columnCount(node) >= MOST_COLUMNS;
    if (had.length > 0 && full) return [];
    const shown = new Set(had.map(part => this.idOf(part)));
    return table.children.filter(
      block =>
        (block.type === 'tableColumn' || (block.type === 'tableRow' && had.length === 0)) &&
        !parts.has(block) &&
        !shown.has(block.id) &&
        !this.claimed.has(block.id) &&
        (!block.gone || (had.length === 0 && this.tree.holdsText(block))),
    );
  }

  private create(parent: TreeBlock | undefined, index: number, node: ProseNode, pos: number): TreeBlock {
    const id = this.tree.tree.createNode(parent?.id, index).id;
    const block = this.tree.add(id, parent, index);
    this.claimed.add(id);
    this.made.add(block);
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
    const rule = this.ruleOf(node);
    // A row that shows though it is gone holds what someone typed in it.
    const back = !(rule.isPart && before !== undefined);
    if (before === undefined || (block.gone && back) || !node.sameMarkup(before) || this.isAdrift(block, node)) this.writeMarkup(block, node, back);
    if (rule.content === 'text') {
      if (before === undefined || this.reads(before, node)) this.writeContent(block, node, want.pos);
    } else if (rule.content === 'table') {
      // The paragraph after the table that shows a text of its own, or of
      // its rows and columns, is a block by itself in this list.
      for (const part of [block, ...block.children]) if (part === block || part.type === 'tableColumn' || part.type === 'tableRow') this.clear(part);
    } else if (rule.isPart) {
      if (this.whole) this.clear(block);
    } else if (!want.level?.keepsStray) clearText(block.text);
    this.tree.changed(block);
  }

  // One block.

  /** Writes a block's type and attributes where they differ from what it shows. One that comes `back` is not gone any more. */
  private writeMarkup(block: TreeBlock, node: ProseNode, back = true): void {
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
    if (back) this.comeBack(block);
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

  /** A block that left the document, and with a cell every other at its place, whose text would show in its stead. */
  private leave(block: TreeBlock): void {
    const doubles = this.doublesOf(block);
    this.empty(block);
    for (const double of doubles) this.empty(double);
  }

  private clear(block: TreeBlock): void {
    if (!this.tree.strayText(block)) return;
    clearText(block.text);
    this.tree.changed(block);
  }

  /** Emptied and marked, never deleted. */
  private empty(block: TreeBlock): void {
    clearText(block.text);
    if (!block.gone) {
      block.gone = true;
      this.tree.tree.getNodeByID(block.id)!.data.set('gone', true);
    }
    this.tree.changed(block);
  }

  // Questions.

  /**
   * Whether a paragraph is a part of a table outside of one, whose last text
   * went. It shows for its text alone, so it is made the paragraph it is
   * shown as.
   */
  private isAdrift(block: TreeBlock, node: ProseNode): boolean {
    return node.content.size === 0 && this.ruleOf(node).content === 'text' && this.tree.shownAs(block).type !== node.type.name;
  }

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
    return content === 'blocks' || content === 'items' || content === 'table';
  }

  /** Which blocks can take each other's place: text for text, a list for a list of the same items. */
  private kindOf(node: ProseNode): string {
    const rule = this.ruleOf(node);
    if (rule.content === 'none') return node.type.name;
    return rule.isItem ? 'item' : `${rule.content}:${rule.item ?? ''}`;
  }

  /** Whether the first block a parent shows is its own text, which is no block of the tree. */
  private showsStray(parent: TreeBlock, shown: ProseNode | Fragment): boolean {
    // A table's shows after it, and is a block of the list the table is in.
    if (!this.tree.strayText(parent) || parent.type === 'table' || parent.type === 'tableRow') return false;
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

function listIds(level: Level, out: { pos: number; id: TreeID }[]): void {
  for (const want of level.wants) {
    if (want.node.attrs['id'] !== want.block!.id) out.push({ pos: want.pos, id: want.block!.id });
    if (want.level) listIds(want.level, out);
  }
}

/** What is in a block, without the ids. */
const plain = (node: ProseNode): string => JSON.stringify([node.type.name, node.content.toJSON()], (key, value: unknown) => (key === 'id' ? undefined : value));

function groupBy<T>(list: readonly T[], key: (one: T) => string): Map<string, T[]> {
  const out = new Map<string, T[]>();
  for (const one of list) {
    const group = out.get(key(one));
    if (group) group.push(one);
    else out.set(key(one), [one]);
  }
  return out;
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
