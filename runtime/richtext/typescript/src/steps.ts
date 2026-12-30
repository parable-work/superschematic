// The edits of a table's rows and columns, and of what is put into a
// document empty (#1348), as ProseMirror steps of their own. A column is a
// node and a cell in every row, and a row a cell for every column. As plain
// replacements an undo would take out the cells there were when the edit was
// made, whatever rows others have added since, and with them what others
// wrote. These steps say which line they are about and find its cells in the
// table there is, so a row is never left short, and one that puts in empty
// cells is undone only while they are still empty.

import { Fragment, Slice, type Node as ProseNode, type Schema } from 'prosemirror-model';
import { Step, StepMap, StepResult, type Mappable } from 'prosemirror-transform';

import { blankCell, columnCount, isBlank, isFull, isTable } from './grid.js';
import { MOST_COLUMNS } from './spec.js';

export type Axis = 'row' | 'column';

/** A row or a column by itself: its node, and its cells by what each is known by on the other axis. */
interface Line {
  readonly node: ProseNode;
  readonly cells: readonly { readonly key: string; readonly cell: ProseNode }[];
}

type Edit =
  | { readonly kind: 'insert'; readonly pos: number; readonly line: Line }
  /** `blank` refuses to take out a line that holds text. */
  | { readonly kind: 'remove'; readonly pos: number; readonly blank: boolean }
  | { readonly kind: 'move'; readonly pos: number; readonly to: number };

/** What a row is known by to a column's cells, and a column to a row's. */
const keyOf = (node: ProseNode, index: number): string => (typeof node.attrs['id'] === 'string' ? node.attrs['id'] : `#${index}`);

/** One sibling put in, taken out or moved in a list, by its place in the list as it was. */
interface Change {
  readonly remove?: number;
  readonly insert?: number;
  readonly node?: ProseNode;
}

/** Makes one change to a list of siblings that starts at a position, and notes what of the document it replaces. */
function changed(list: readonly ProseNode[], start: number, change: Change, ranges: number[]): ProseNode[] {
  const node = change.node ?? list[change.remove!]!;
  const posOf = (index: number): number => list.slice(0, index).reduce((at, one) => at + one.nodeSize, start);
  const parts: [number, number, number][] = [];
  if (change.insert !== undefined) parts.push([posOf(change.insert), 0, node.nodeSize]);
  if (change.remove !== undefined) parts.push([posOf(change.remove), node.nodeSize, 0]);
  ranges.push(...parts.sort((a, b) => a[0] - b[0] || a[1] - b[1]).flat());
  const out: ProseNode[] = [];
  for (let i = 0; i <= list.length; i++) {
    if (i === change.insert) out.push(node);
    if (i < list.length && i !== change.remove) out.push(list[i]!);
  }
  return out;
}

/** A row or a column of a table put in, taken out or moved. */
export class LineStep extends Step {
  private stepMap = StepMap.empty;

  constructor(
    readonly axis: Axis,
    readonly edit: Edit,
  ) {
    super();
  }

  /** Puts in an empty line before the one at `pos`, a position between two lines of the table. */
  static insert(axis: Axis, pos: number, schema: Schema): LineStep {
    return new LineStep(axis, { kind: 'insert', pos, line: { node: schema.node(axis === 'row' ? 'tableRow' : 'tableColumn'), cells: [] } });
  }

  /** Takes out the line after `pos`, with what is in it. */
  static remove(axis: Axis, pos: number): LineStep {
    return new LineStep(axis, { kind: 'remove', pos, blank: false });
  }

  /** Moves the line after `pos` to `to`, a position between two lines. */
  static move(axis: Axis, pos: number, to: number): LineStep {
    return new LineStep(axis, { kind: 'move', pos, to });
  }

  /** The table a position between its lines is in, and the place of the position among the axis's lines. */
  private find(doc: ProseNode, pos: number): { table: ProseNode; start: number; index: number; columns: number } | undefined {
    if (pos < 0 || pos > doc.content.size) return undefined;
    const $pos = doc.resolve(pos);
    if (!isTable($pos.parent) || $pos.textOffset > 0) return undefined;
    const columns = columnCount($pos.parent);
    // The place between the last column and the first row is of both.
    const index = this.axis === 'column' ? Math.min($pos.index(), columns) : Math.max(0, $pos.index() - columns);
    return { table: $pos.parent, start: $pos.start(), index, columns };
  }

  apply(doc: ProseNode): StepResult {
    this.stepMap = StepMap.empty;
    const { axis, edit } = this;
    const found = this.find(doc, edit.pos);
    if (found === undefined || !isFull(found.table)) return StepResult.fail('No table there');
    const { table, start, index, columns } = found;
    const lines = table.content.content;
    const count = axis === 'column' ? columns : lines.length - columns;
    if (edit.kind === 'insert' && axis === 'column' && count >= MOST_COLUMNS) return StepResult.fail('The table has as many columns as it may');
    if (edit.kind !== 'insert' && index >= count) return StepResult.fail(`No ${axis} there`);
    const target = edit.kind === 'move' ? this.find(doc, edit.to) : found;
    if (target?.table !== table) return StepResult.fail('A line moves in its table');
    if (edit.kind === 'remove' && edit.blank && !this.isBlank(table, columns, index)) return StepResult.fail(`The ${axis} holds text`);

    const change: Change = {
      ...(edit.kind === 'insert' ? {} : { remove: index }),
      ...(edit.kind === 'remove' ? {} : { insert: target.index }),
    };
    const ranges: number[] = [];
    let content: ProseNode[];
    if (axis === 'row') {
      const shift = (at: number | undefined): number | undefined => (at === undefined ? undefined : at + columns);
      content = changed(
        lines,
        start,
        {
          ...(change.remove === undefined ? {} : { remove: shift(change.remove) }),
          ...(change.insert === undefined ? {} : { insert: shift(change.insert) }),
          ...(edit.kind === 'insert' ? { node: this.row(edit.line, lines.slice(0, columns)) } : {}),
        },
        ranges,
      );
    } else {
      const cells = edit.kind === 'insert' ? new Map(edit.line.cells.map(({ key, cell }) => [key, cell])) : undefined;
      content = changed(lines.slice(0, columns), start, { ...change, ...(edit.kind === 'insert' ? { node: edit.line.node } : {}) }, ranges);
      let at = lines.slice(0, columns).reduce((sum, one) => sum + one.nodeSize, start);
      for (const [i, row] of lines.slice(columns).entries()) {
        const cell = cells && (cells.get(keyOf(row, i)) ?? blankCell(doc.type.schema));
        content.push(row.copy(Fragment.fromArray(changed(row.content.content, at + 1, { ...change, ...(cell ? { node: cell } : {}) }, ranges))));
        at += row.nodeSize;
      }
    }
    const result = StepResult.fromReplace(doc, start, start + table.content.size, new Slice(Fragment.fromArray(content), 0, 0));
    if (result.doc) this.stepMap = new StepMap(ranges);
    return result;
  }

  private isBlank(table: ProseNode, columns: number, index: number): boolean {
    if (this.axis === 'row') return isBlank(table.child(columns + index));
    for (let i = columns; i < table.childCount; i++) if (table.child(i).child(index).content.size > 0) return false;
    return true;
  }

  /** A row with a cell for each column there is now. */
  private row(line: Line, columns: readonly ProseNode[]): ProseNode {
    const cells = new Map(line.cells.map(({ key, cell }) => [key, cell]));
    return line.node.copy(Fragment.fromArray(columns.map((column, i) => cells.get(keyOf(column, i)) ?? blankCell(column.type.schema))));
  }

  /** What the step last replaced. Which cells that is, only the document says. */
  override getMap(): StepMap {
    return this.stepMap;
  }

  invert(doc: ProseNode): LineStep {
    const { axis, edit } = this;
    const { table, start, index, columns } = this.find(doc, edit.pos)!;
    const posOf = (at: number): number => {
      const last = axis === 'column' ? at : columns + at;
      return table.content.content.slice(0, last).reduce((sum, one) => sum + one.nodeSize, start);
    };
    if (edit.kind === 'insert') return new LineStep(axis, { kind: 'remove', pos: posOf(index), blank: edit.line.cells.every(({ cell }) => cell.content.size === 0) });
    const pos = posOf(index);
    const node = table.child(axis === 'column' ? index : columns + index);
    if (edit.kind === 'move') {
      const to = posOf(this.find(doc, edit.to)!.index);
      return new LineStep(axis, to <= pos ? { kind: 'move', pos: to, to: pos + node.nodeSize } : { kind: 'move', pos: to - node.nodeSize, to: pos });
    }
    const { content } = table.content;
    const line: Line =
      axis === 'column'
        ? { node, cells: content.slice(columns).map((row, i) => ({ key: keyOf(row, i), cell: row.child(index) })) }
        : { node: node.copy(Fragment.empty), cells: node.content.content.map((cell, i) => ({ key: keyOf(content[i]!, i), cell })) };
    return new LineStep(axis, { kind: 'insert', pos, line });
  }

  map(mapping: Mappable): LineStep | null {
    const { axis, edit } = this;
    const pos = mapping.mapResult(edit.pos, 1);
    if (edit.kind === 'insert') return pos.deletedAcross ? null : new LineStep(axis, { ...edit, pos: pos.pos });
    if (pos.deletedAfter) return null;
    if (edit.kind === 'remove') return new LineStep(axis, { ...edit, pos: pos.pos });
    const to = mapping.mapResult(edit.to, 1);
    return to.deletedAcross ? null : new LineStep(axis, { kind: 'move', pos: pos.pos, to: to.pos });
  }

  toJSON(): unknown {
    const { axis, edit } = this;
    const line = edit.kind === 'insert' && { node: edit.line.node.toJSON(), cells: edit.line.cells.map(({ key, cell }) => ({ key, cell: cell.toJSON() })) };
    return { stepType: LINE, axis, edit: { ...edit, ...(line ? { line } : {}) } };
  }

  static override fromJSON(schema: Schema, json: { axis: Axis; edit: Edit & { line?: { node: unknown; cells: { key: string; cell: unknown }[] } } }): LineStep {
    const { axis, edit } = json;
    if (edit.kind !== 'insert') return new LineStep(axis, edit);
    const { node, cells } = edit.line;
    return new LineStep(axis, { ...edit, line: { node: schema.nodeFromJSON(node), cells: cells.map(({ key, cell }) => ({ key, cell: schema.nodeFromJSON(cell) })) } });
  }
}

/** Blocks put in with no text in them. Its undo takes them out while there is none, and otherwise leaves them. */
export class BlankStep extends Step {
  constructor(
    readonly from: number,
    readonly to: number,
    readonly content: Fragment,
  ) {
    super();
  }

  static insert(pos: number, ...nodes: ProseNode[]): BlankStep {
    return new BlankStep(pos, pos, Fragment.fromArray(nodes));
  }

  apply(doc: ProseNode): StepResult {
    let text = false;
    // An empty block is no leaf: one that is says something, but for a column.
    if (this.to > this.from) doc.nodesBetween(this.from, Math.min(this.to, doc.content.size), node => void (text ||= node.isLeaf && node.type.name !== 'tableColumn'));
    return text ? StepResult.fail('The blocks hold text') : StepResult.fromReplace(doc, this.from, this.to, new Slice(this.content, 0, 0));
  }

  override getMap(): StepMap {
    return new StepMap([this.from, this.to - this.from, this.content.size]);
  }

  invert(doc: ProseNode): BlankStep {
    return new BlankStep(this.from, this.from + this.content.size, doc.slice(this.from, this.to).content);
  }

  map(mapping: Mappable): BlankStep | null {
    const [from, to] = [mapping.mapResult(this.from, 1), mapping.mapResult(this.to, -1)];
    return from.deletedAcross && to.deletedAcross ? null : new BlankStep(from.pos, Math.max(from.pos, to.pos), this.content);
  }

  toJSON(): unknown {
    return { stepType: BLANK, from: this.from, to: this.to, content: this.content.toJSON() as unknown };
  }

  static override fromJSON(schema: Schema, json: { from: number; to: number; content: unknown }): BlankStep {
    return new BlankStep(json.from, json.to, Fragment.fromJSON(schema, json.content));
  }
}

const LINE = 'richTextLine';
const BLANK = 'richTextBlank';
Step.jsonID(LINE, LineStep as never);
Step.jsonID(BLANK, BlankStep as never);
