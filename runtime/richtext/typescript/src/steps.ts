// The edits of a table's rows and columns, and of what is put into a
// document empty (#1348), as ProseMirror steps of their own. A column is a
// node and a cell in every row, and a row a cell for every column. As plain
// replacements an undo would take out the cells there were when the edit was
// made, whatever rows others have added since, and with them what others
// wrote. These steps say which line they are about and find its cells in the
// table there is, so a row is never left short, and one that puts in empty
// cells is undone only while they are still empty.

import { Fragment, Slice, type Node as ProseNode, type Schema } from 'prosemirror-model';
import { Step, StepMap, StepResult, type MapResult, type Mappable } from 'prosemirror-transform';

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

/** A line's node or a cell of it, by the range of the step's map it is in and its place there. The key of the line itself is empty. */
interface Piece {
  readonly key: string;
  readonly range: number;
  readonly start: number;
  readonly size: number;
}
const LINE_ITSELF = '';

/** What a step replaced: the ranges of its map, and the pieces of the line it took out and put in. */
class Replaced {
  readonly ranges: number[] = [];
  readonly removed: Piece[] = [];
  readonly inserted: Piece[] = [];
}

/**
 * The map of a step. A step of the history in a line that moved goes along
 * with it: to ProseMirror the line would be deleted, and another put in.
 *
 * History knows a position in a line that was deleted by its distance from
 * the start, and looks there again when an undo has brought the line back.
 * By then a row may have another column, or a column another row, so this
 * looks for the cell instead.
 */
class LineMap extends StepMap {
  constructor(
    private readonly own: Replaced,
    /** What the step replaced that this one takes back. */
    private readonly undoes: Replaced | undefined,
  ) {
    super(own.ranges);
  }

  private at({ range, start }: Piece): number {
    const { ranges } = this.own;
    let pos = ranges[range * 3]! + start;
    for (let i = 0; i < range; i++) pos += ranges[i * 3 + 2]! - ranges[i * 3 + 1]!;
    return pos;
  }

  /** `map` stays ProseMirror's: a set of decorations needs what it maps to stay in order. */
  override mapResult(pos: number, assoc = 1): MapResult {
    const { ranges, removed, inserted } = this.own;
    const moved = inserted.length === 0 ? undefined : removed.find(({ range, start, size }) => {
      const offset = pos - ranges[range * 3]!;
      return start === 0 && (offset > 0 || (offset === 0 && assoc > 0)) && (offset < size || (offset === size && assoc < 0));
    });
    const to = moved && inserted.find(({ key }) => key === moved.key);
    return moved && to ? StepMap.empty.mapResult(this.at(to) + pos - ranges[moved.range * 3]!) : super.mapResult(pos, assoc);
  }

  /** The position that stands for one the undone step deleted, which ProseMirror writes as a range and an offset in it. */
  recover(value: number): number {
    const range = value & 0xffff;
    const offset = (value - range) / 0x10000;
    const { inserted } = this.own;
    const was = this.undoes?.removed.filter(piece => piece.range === range) ?? [];
    const cell = was.find(({ key, start, size }) => key !== LINE_ITSELF && start <= offset && offset < start + size);
    const line = inserted.find(({ key }) => key === LINE_ITSELF)!;
    if (cell === undefined) return this.at(line) + (offset === 0 ? 0 : line.size);
    const same = inserted.find(({ key }) => key === cell.key);
    if (same) return this.at(same) + Math.min(offset - cell.start, same.size);
    // Somebody deleted the cell since. An undo of typing in it takes out
    // nothing, wherever that is, as long as text may stand there.
    const other = inserted.find(({ key }) => key !== LINE_ITSELF);
    return this.at(other ?? line) + (other ? 1 : 0);
  }
}

/**
 * Makes one change to a list of siblings that starts at a position, and
 * notes what of the document it replaces. `pieces` says what a sibling is of
 * the line.
 */
function changed(list: readonly ProseNode[], start: number, change: Change, out: Replaced, pieces: (node: ProseNode) => Omit<Piece, 'range'>[]): ProseNode[] {
  const node = change.node ?? list[change.remove!]!;
  const posOf = (index: number): number => list.slice(0, index).reduce((at, one) => at + one.nodeSize, start);
  const parts: [number, number, number][] = [];
  if (change.insert !== undefined) parts.push([posOf(change.insert), 0, node.nodeSize]);
  if (change.remove !== undefined) parts.push([posOf(change.remove), node.nodeSize, 0]);
  for (const part of parts.sort((a, b) => a[0] - b[0] || a[1] - b[1])) {
    const range = out.ranges.length / 3;
    out.ranges.push(...part);
    (part[1] > 0 ? out.removed : out.inserted).push(...pieces(node).map(piece => ({ ...piece, range })));
  }
  const now: ProseNode[] = [];
  for (let i = 0; i <= list.length; i++) {
    if (i === change.insert) now.push(node);
    if (i < list.length && i !== change.remove) now.push(list[i]!);
  }
  return now;
}

/** A row or a column of a table put in, taken out or moved. */
export class LineStep extends Step {
  private stepMap = StepMap.empty;
  private replaced: Replaced | undefined;

  constructor(
    readonly axis: Axis,
    readonly edit: Edit,
    /** For an undo, what the step replaced that it takes back. */
    private readonly undoes?: Replaced,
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
    const replaced = new Replaced();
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
        replaced,
        row => {
          let at = 1;
          const cells = row.content.content.map((cell, i) => ({ key: keyOf(lines[i]!, i), start: (at += cell.nodeSize) - cell.nodeSize, size: cell.nodeSize }));
          return [{ key: LINE_ITSELF, start: 0, size: row.nodeSize }, ...cells];
        },
      );
    } else {
      const stored = edit.kind === 'insert' ? new Map(edit.line.cells.map(({ key, cell }) => [key, cell])) : undefined;
      content = changed(lines.slice(0, columns), start, { ...change, ...(edit.kind === 'insert' ? { node: edit.line.node } : {}) }, replaced, ({ nodeSize }) => [{ key: LINE_ITSELF, start: 0, size: nodeSize }]);
      let at = lines.slice(0, columns).reduce((sum, one) => sum + one.nodeSize, start);
      for (const [i, row] of lines.slice(columns).entries()) {
        const cell = stored && (stored.get(keyOf(row, i)) ?? blankCell(doc.type.schema));
        const cells = changed(row.content.content, at + 1, { ...change, ...(cell ? { node: cell } : {}) }, replaced, ({ nodeSize }) => [{ key: keyOf(row, i), start: 0, size: nodeSize }]);
        content.push(row.copy(Fragment.fromArray(cells)));
        at += row.nodeSize;
      }
    }
    const result = StepResult.fromReplace(doc, start, start + table.content.size, new Slice(Fragment.fromArray(content), 0, 0));
    if (result.doc) this.stepMap = new LineMap((this.replaced = replaced), this.undoes);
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
    const { axis, edit, replaced } = this;
    const { table, start, index, columns } = this.find(doc, edit.pos)!;
    const posOf = (at: number): number => {
      const last = axis === 'column' ? at : columns + at;
      return table.content.content.slice(0, last).reduce((sum, one) => sum + one.nodeSize, start);
    };
    if (edit.kind === 'insert') return new LineStep(axis, { kind: 'remove', pos: posOf(index), blank: edit.line.cells.every(({ cell }) => cell.content.size === 0) }, replaced);
    const pos = posOf(index);
    const node = table.child(axis === 'column' ? index : columns + index);
    if (edit.kind === 'move') {
      const to = posOf(this.find(doc, edit.to)!.index);
      return new LineStep(axis, to <= pos ? { kind: 'move', pos: to, to: pos + node.nodeSize } : { kind: 'move', pos: to - node.nodeSize, to: pos }, replaced);
    }
    const { content } = table.content;
    const line: Line =
      axis === 'column'
        ? { node, cells: content.slice(columns).map((row, i) => ({ key: keyOf(row, i), cell: row.child(index) })) }
        : { node: node.copy(Fragment.empty), cells: node.content.content.map((cell, i) => ({ key: keyOf(content[i]!, i), cell })) };
    return new LineStep(axis, { kind: 'insert', pos, line }, replaced);
  }

  map(mapping: Mappable): LineStep | null {
    const { axis, edit, undoes } = this;
    const pos = mapping.mapResult(edit.pos, 1);
    if (edit.kind === 'insert') return pos.deletedAcross ? null : new LineStep(axis, { ...edit, pos: pos.pos }, undoes);
    if (pos.deletedAfter) return null;
    if (edit.kind === 'remove') return new LineStep(axis, { ...edit, pos: pos.pos }, undoes);
    const to = mapping.mapResult(edit.to, 1);
    return to.deletedAcross ? null : new LineStep(axis, { kind: 'move', pos: pos.pos, to: to.pos }, undoes);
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

/** The id of a block, by the position before it. */
export interface IdAt {
  readonly pos: number;
  readonly id: string | null;
}

/**
 * Gives many blocks their ids at once. A step for each would copy the list a
 * block is in every time, so a long page put in at once would take as many
 * copies of it as it has blocks.
 */
export class IdStep extends Step {
  /** In the order of their positions. */
  readonly ids: readonly IdAt[];

  constructor(ids: readonly IdAt[]) {
    super();
    this.ids = [...ids].sort((a, b) => a.pos - b.pos);
  }

  apply(doc: ProseNode): StepResult {
    const { ids } = this;
    let next = 0;
    const give = (parent: ProseNode, start: number): ProseNode => {
      let at = start;
      const content = parent.content.content.map(child => {
        const pos = at;
        at += child.nodeSize;
        const id = ids[next]?.pos === pos && !child.isText ? ids[next++]!.id : undefined;
        const inner = next < ids.length && ids[next]!.pos < at ? give(child, pos + 1) : child;
        return id === undefined ? inner : inner.type.create({ ...inner.attrs, id }, inner.content, inner.marks);
      });
      return parent.copy(Fragment.fromArray(content));
    };
    const given = give(doc, 0);
    return next === ids.length ? StepResult.ok(given) : StepResult.fail('No block there');
  }

  invert(doc: ProseNode): IdStep {
    return new IdStep(this.ids.map(({ pos }) => ({ pos, id: doc.nodeAt(pos)!.attrs['id'] as string | null })));
  }

  map(mapping: Mappable): IdStep | null {
    const ids = this.ids.flatMap(({ pos, id }) => {
      const to = mapping.mapResult(pos, 1);
      return to.deletedAfter ? [] : [{ pos: to.pos, id }];
    });
    return ids.length > 0 ? new IdStep(ids) : null;
  }

  toJSON(): unknown {
    return { stepType: IDS, ids: this.ids };
  }

  static override fromJSON(_: Schema, json: { ids: readonly IdAt[] }): IdStep {
    return new IdStep(json.ids);
  }
}

const LINE = 'richTextLine';
const BLANK = 'richTextBlank';
const IDS = 'richTextIds';
Step.jsonID(LINE, LineStep as never);
Step.jsonID(BLANK, BlankStep as never);
Step.jsonID(IDS, IdStep as never);
