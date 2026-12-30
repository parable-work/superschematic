// What a person selects in a table (#1348). A stretch of text that starts in
// one cell and ends in another stands for the rectangle between them, and
// one that starts outside a table and ends in it for the table as a whole.
// So nothing a selection is replaced or deleted by cuts a row in two.

import { Fragment, Slice, type Node as ProseNode, type ResolvedPos } from 'prosemirror-model';
import { NodeSelection, Selection, SelectionRange, TextSelection, type SelectionBookmark, type Transaction } from 'prosemirror-state';
import type { Mappable } from 'prosemirror-transform';

import { cellAround, cellsOf, columnCount, inlineOf, isTable, partsOf, rowCount, type Area } from './grid.js';

/** The rectangle of cells between two positions, or undefined when they are not in one table. */
export function areaBetween($anchor: ResolvedPos, $head: ResolvedPos): Area | undefined {
  const [a, b] = [cellAround($anchor), cellAround($head)];
  if (a === undefined || b === undefined || a.pos !== b.pos) return undefined;
  return {
    table: a.table,
    pos: a.pos,
    top: Math.min(a.top, b.top),
    bottom: Math.max(a.top, b.top),
    left: Math.min(a.left, b.left),
    right: Math.max(a.left, b.left),
  };
}

/** The cells a selection is in or covers, or undefined when it is not in one table. */
export function areaOf(selection: Selection): Area | undefined {
  if (selection instanceof CellSelection) return selection.area;
  if (selection instanceof NodeSelection && isTable(selection.node) && selection.node.childCount > 0) {
    const { node: table, from: pos } = selection;
    return { table, pos, top: 0, left: 0, bottom: rowCount(table) - 1, right: columnCount(table) - 1 };
  }
  return areaBetween(selection.$anchor, selection.$head);
}

/** A rectangle of cells. Its ends are where the pointer or the keys left them in the text. */
export class CellSelection extends Selection {
  constructor(
    $anchor: ResolvedPos,
    $head: ResolvedPos,
    readonly area: Area,
  ) {
    const { doc } = $anchor;
    super(
      $anchor,
      $head,
      cellsOf(area).map(({ node, pos }) => new SelectionRange(doc.resolve(pos + 1), doc.resolve(pos + 1 + node.content.size))),
    );
    // The cells are drawn as selected, not the text between the two ends.
    this.visible = false;
  }

  /** The cells between two positions in a table, or the nearest selection when they are in none. */
  static between($anchor: ResolvedPos, $head: ResolvedPos): Selection {
    const area = areaBetween($anchor, $head);
    if (area !== undefined) return new CellSelection($anchor, $head, area);
    return $anchor.parent.inlineContent && $head.parent.inlineContent ? new TextSelection($anchor, $head) : Selection.near($head);
  }

  static create(doc: ProseNode, anchor: number, head = anchor): Selection {
    return CellSelection.between(doc.resolve(anchor), doc.resolve(head));
  }

  /** Cells are selected, whether or not they hold anything. */
  override get empty(): boolean {
    return false;
  }

  map(doc: ProseNode, mapping: Mappable): Selection {
    return CellSelection.create(doc, mapping.map(this.anchor), mapping.map(this.head));
  }

  /** The cells as a table of their own. */
  override content(): Slice {
    const { table, top, bottom, left, right } = this.area;
    const { columns, rows } = partsOf(table);
    const fresh = (node: ProseNode, content?: Fragment): ProseNode => node.type.create({ ...node.attrs, id: null }, content);
    const { headerRow, headerColumn } = table.attrs;
    const cells = table.type.create({ headerRow: headerRow === true && top === 0, headerColumn: headerColumn === true && left === 0 }, [
      ...columns.slice(left, right + 1).map(column => fresh(column)),
      ...rows.slice(top, bottom + 1).map(row => fresh(row, Fragment.fromArray(row.content.content.slice(left, right + 1).map(cell => fresh(cell, cell.content))))),
    ]);
    return new Slice(Fragment.from(cells), 0, 0);
  }

  /** Empties the cells, and puts what the content says into the first. Cells that were only emptied stay selected. */
  override replace(tr: Transaction, content: Slice = Slice.empty): void {
    const inline = inlineOf(content.content, tr.doc.type.schema);
    const last = this.fill(tr, inline);
    if (inline.size === 0) tr.setSelection(CellSelection.create(tr.doc, tr.selection.from, last));
  }

  override replaceWith(tr: Transaction, node: ProseNode): void {
    if (node.isInline || node.isTextblock) this.fill(tr, node.isInline ? Fragment.from(node) : inlineOf(Fragment.from(node), node.type.schema));
    // A cell has no place for a block. It goes after the table.
    else tr.insert(this.area.pos + this.area.table.nodeSize, node);
  }

  /** Empties the cells but for the first, which gets the content and the cursor after it. Gives the start of the last. */
  fill(tr: Transaction, inline: Fragment): number {
    const steps = tr.steps.length;
    for (let i = this.ranges.length - 1; i >= 0; i--) {
      const { $from, $to } = this.ranges[i]!;
      if (i === 0 && inline.size > 0) tr.replaceWith($from.pos, $to.pos, inline);
      else if ($to.pos > $from.pos) tr.delete($from.pos, $to.pos);
    }
    const map = tr.mapping.slice(steps);
    tr.setSelection(TextSelection.create(tr.doc, map.map(this.from, -1) + inline.size));
    return map.map(this.ranges.at(-1)!.$from.pos, -1);
  }

  eq(other: Selection): boolean {
    return other instanceof CellSelection && other.anchor === this.anchor && other.head === this.head;
  }

  toJSON(): unknown {
    return { type: 'richTextCells', anchor: this.anchor, head: this.head };
  }

  static override fromJSON(doc: ProseNode, json: { anchor: number; head: number }): Selection {
    return CellSelection.create(doc, json.anchor, json.head);
  }

  override getBookmark(): SelectionBookmark {
    return new CellBookmark(this.anchor, this.head);
  }
}

class CellBookmark implements SelectionBookmark {
  constructor(
    private readonly anchor: number,
    private readonly head: number,
  ) {}

  map(mapping: Mappable): SelectionBookmark {
    return new CellBookmark(mapping.map(this.anchor), mapping.map(this.head));
  }

  resolve(doc: ProseNode): Selection {
    return CellSelection.create(doc, this.anchor, this.head);
  }
}

Selection.jsonID('richTextCells', CellSelection);

/** Text from outside a table to inside it, or from one table to another, with every table it touches as a whole. */
export class TableSpan extends TextSelection {
  /** From before a table the text starts in, to after one it ends in. */
  private get cover(): { readonly from: number; readonly to: number } {
    const [first, last] = [cellAround(this.$from), cellAround(this.$to)];
    return { from: first ? first.pos : this.from, to: last ? last.pos + last.table.nodeSize : this.to };
  }

  override content(): Slice {
    const { from, to } = this.cover;
    return this.$from.doc.slice(from, to, true);
  }

  override replace(tr: Transaction, content: Slice = Slice.empty): void {
    this.remove(tr);
    if (content.size > 0) tr.replaceSelection(content);
  }

  override replaceWith(tr: Transaction, node: ProseNode): void {
    this.remove(tr);
    tr.replaceSelectionWith(node, false);
  }

  /** Deletes it all, and leaves the cursor in the text on either side, or in a line of its own between two tables. */
  private remove(tr: Transaction): void {
    const { from, to } = this.cover;
    const [before, after] = [from === this.from, to === this.to];
    const steps = tr.steps.length;
    tr.delete(from, to);
    const at = tr.mapping.slice(steps).map(from, -1);
    if (before) tr.setSelection(TextSelection.create(tr.doc, at));
    else if (after) tr.setSelection(Selection.near(tr.doc.resolve(at), 1));
    else tr.insert(at, tr.doc.type.schema.node('paragraph')).setSelection(TextSelection.create(tr.doc, at + 1));
  }
}

/** The selection a stretch of text stands for where it touches a table, or undefined when it is what it says. */
export function tableSelection(selection: Selection): Selection | undefined {
  if (!(selection instanceof TextSelection) || selection.$from.sameParent(selection.$to)) return undefined;
  const { $anchor, $head } = selection;
  const area = areaBetween($anchor, $head);
  if (area !== undefined) return new CellSelection($anchor, $head, area);
  const [a, b] = [cellAround($anchor), cellAround($head)];
  if (a === undefined && b === undefined) return undefined;
  const forward = $anchor.pos < $head.pos;
  // An end in a table goes to the table's far edge.
  const edge = ($pos: ResolvedPos, cell: Area | undefined, last: boolean): ResolvedPos => {
    if (cell === undefined) return $pos;
    const { doc } = $pos;
    return last ? Selection.findFrom(doc.resolve(cell.pos + cell.table.nodeSize - 1), -1, true)!.$to : Selection.findFrom(doc.resolve(cell.pos + 1), 1, true)!.$from;
  };
  const span = new TableSpan(edge($anchor, a, !forward), edge($head, b, forward));
  return selection instanceof TableSpan && selection.eq(span) ? undefined : span;
}
