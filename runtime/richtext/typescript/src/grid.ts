// A table as a grid (#1348): its columns, its rows, and the cell of each
// pair. In the document the columns come first and each row holds one cell
// for each of them, by its place. Nothing here knows of an editor.

import { Fragment, type Node as ProseNode, type ResolvedPos, type Schema } from 'prosemirror-model';

import { MOST_COLUMNS } from './spec.js';

/** The rows and columns a selection covers in a table, each counted from zero, the last ones included. */
export interface Area {
  readonly table: ProseNode;
  /** The position before the table. */
  readonly pos: number;
  readonly top: number;
  readonly bottom: number;
  readonly left: number;
  readonly right: number;
}

/** A cell and the position before it. */
export interface CellAt {
  readonly node: ProseNode;
  readonly pos: number;
  readonly row: number;
  readonly column: number;
}

export function isTable(node: ProseNode): boolean;
export function isTable(node: ProseNode | null | undefined): node is ProseNode;
export function isTable(node: ProseNode | null | undefined): boolean {
  return node?.type.name === 'table';
}

/** How many columns a table has. */
export function columnCount(table: ProseNode): number {
  let count = 0;
  while (count < table.childCount && table.child(count).type.name === 'tableColumn') count++;
  return count;
}

export const rowCount = (table: ProseNode): number => table.childCount - columnCount(table);

/** The columns and the rows of a table. */
export function partsOf(table: ProseNode): { readonly columns: readonly ProseNode[]; readonly rows: readonly ProseNode[] } {
  const count = columnCount(table);
  return { columns: table.content.content.slice(0, count), rows: table.content.content.slice(count) };
}

/** Whether every row has a cell for every column. A table with nothing in it is one, of no rows. */
export function isFull(table: ProseNode): boolean {
  if (table.childCount === 0) return true;
  const columns = columnCount(table);
  if (columns === 0 || columns > MOST_COLUMNS || columns === table.childCount) return false;
  for (let i = columns; i < table.childCount; i++) if (table.child(i).childCount !== columns) return false;
  return true;
}

/** The cell a position is in, as an area of one. */
export function cellAround($pos: ResolvedPos): Area | undefined {
  const { depth } = $pos;
  if (depth < 3 || $pos.parent.type.name !== 'tableCell') return undefined;
  const table = $pos.node(depth - 2);
  const row = $pos.index(depth - 2) - columnCount(table);
  const column = $pos.index(depth - 1);
  return { table, pos: $pos.before(depth - 2), top: row, bottom: row, left: column, right: column };
}

/** The cells of an area, row by row. */
export function cellsOf({ table, pos, top, bottom, left, right }: Area): CellAt[] {
  const out: CellAt[] = [];
  const columns = columnCount(table);
  let at = pos + 1;
  table.forEach((row, _, i) => {
    if (i - columns >= top && i - columns <= bottom) {
      let inner = at + 1;
      row.forEach((node, __, column) => {
        if (column >= left && column <= right) out.push({ node, pos: inner, row: i - columns, column });
        inner += node.nodeSize;
      });
    }
    at += row.nodeSize;
  });
  return out;
}

/** The position before a column or a row, or after the last one. */
export function linePos(table: ProseNode, pos: number, axis: 'column' | 'row', index: number): number {
  const last = axis === 'column' ? index : columnCount(table) + index;
  let at = pos + 1;
  for (let i = 0; i < last; i++) at += table.child(i).nodeSize;
  return at;
}

export const blankCell = (schema: Schema): ProseNode => schema.node('tableCell');

export const blankCells = (schema: Schema, count: number): ProseNode[] => Array.from({ length: count }, () => blankCell(schema));

/** A table of empty cells. */
export function blankTable(schema: Schema, rows: number, columns: number, attrs: Readonly<Record<string, unknown>> = {}): ProseNode {
  return schema.node('table', attrs, [
    ...Array.from({ length: columns }, () => schema.node('tableColumn')),
    ...Array.from({ length: rows }, () => schema.node('tableRow', null, blankCells(schema, columns))),
  ]);
}

/** Whether there is no text and no atom in a node: empty blocks are nothing. */
export function isBlank(node: ProseNode): boolean {
  if (node.isTextblock) return node.content.size === 0;
  if (node.isLeaf) return node.type.name === 'tableColumn';
  for (let i = 0; i < node.childCount; i++) if (!isBlank(node.child(i))) return false;
  return true;
}

/** Pieces of inline content one after another, a line break between each two. */
export function joinLines(lines: readonly Fragment[], schema: Schema): Fragment {
  // In one array: a draft may have thousands of cells at one place.
  return Fragment.fromArray(lines.flatMap((line, i) => (i === 0 ? line.content : [schema.node('hardBreak'), ...line.content])));
}

/**
 * What a piece of a document holds as the content of one cell: the text of
 * each block on a line of its own. What has no text, such as an image, has
 * no place in a cell.
 */
export function inlineOf(content: Fragment, schema: Schema): Fragment {
  const lines: Fragment[] = [];
  let loose: ProseNode[] = [];
  const close = (): void => {
    if (loose.length > 0) lines.push(Fragment.fromArray(loose));
    loose = [];
  };
  const visit = (nodes: Fragment): void => {
    nodes.forEach(node => {
      if (node.isInline) {
        loose.push(node);
        return;
      }
      close();
      if (!node.isTextblock) visit(node.content);
      else if (!node.type.spec.code) lines.push(node.content);
      else for (const line of node.textContent.split('\n')) lines.push(line === '' ? Fragment.empty : Fragment.from(schema.text(line)));
    });
    close();
  };
  visit(content);
  while (lines[0]?.size === 0) lines.shift();
  while (lines.at(-1)?.size === 0) lines.pop();
  return joinLines(lines, schema);
}

/**
 * A table that an edit cut in two, as an image put into a cell does, in one
 * piece again, or undefined when these are two tables. The second part of
 * one that was cut has the id of the first, and no columns.
 */
export function rejoin(first: ProseNode, second: ProseNode): ProseNode | undefined {
  if (!isTable(first) || !isTable(second) || first.attrs['id'] === null || first.attrs['id'] !== second.attrs['id']) return undefined;
  if (columnCount(first) === 0 || columnCount(second) > 0 || second.childCount === 0) return undefined;
  const joined = (a: ProseNode, b: ProseNode): readonly ProseNode[] | undefined => (a.attrs['id'] !== null && a.attrs['id'] === b.attrs['id'] ? a.content.content.concat(b.content.content) : undefined);
  const [row, next] = [first.lastChild!, second.firstChild!];
  let seam = joined(row, next);
  if (seam !== undefined && row.childCount > 0 && next.childCount > 0) {
    const [cell, rest] = [row.lastChild!, next.firstChild!];
    if (cell.attrs['id'] !== null && cell.attrs['id'] === rest.attrs['id']) {
      seam = [...row.content.content.slice(0, -1), cell.copy(cell.content.append(rest.content)), ...next.content.content.slice(1)];
    }
  }
  const [above, below] = [first.content.content, second.content.content];
  return first.copy(Fragment.fromArray(seam === undefined ? [...above, ...below] : [...above.slice(0, -1), row.copy(Fragment.fromArray([...seam])), ...below.slice(1)]));
}

/** What a column, a row or a cell is known by: its id, or the node itself while it has none. */
const keyOf = (node: ProseNode): unknown => node.attrs['id'] ?? node;

/**
 * A table some edit left with a row too short or too long, as the full grid
 * it stands for, or undefined when no row or no column is left of it. `old`
 * is the table before the edit, which says what column each cell was of.
 */
export function mend(table: ProseNode, old: ProseNode | undefined): ProseNode | undefined {
  const { schema } = table.type;
  const before = old && partsOf(old);
  const { rows, columns: given } = partsOf(table);
  let columns = given.slice(0, MOST_COLUMNS);
  // An edit that starts before the table and ends in it takes the columns
  // along with the rows above. The rest of the table has them still.
  if (columns.length === 0 && before) columns = [...before.columns];
  if (columns.length === 0) {
    const most = Math.min(MOST_COLUMNS, Math.max(0, ...rows.map(row => row.childCount)));
    columns = Array.from({ length: most }, () => schema.node('tableColumn'));
  }
  if (rows.length === 0 || columns.length === 0) return table.childCount === 0 ? table : undefined;
  const places = new Map(columns.map((column, i) => [keyOf(column), i]));
  /** The place of the column each old cell was of, -1 when that column is gone. */
  const was = new Map<unknown, number>();
  for (const row of before?.rows ?? []) row.forEach((cell, _, i) => void was.set(keyOf(cell), places.get(keyOf(before!.columns[i]!)) ?? -1));
  const fixed = rows.map(row => {
    if (row.childCount === columns.length) return row;
    const cells = new Array<ProseNode | undefined>(columns.length).fill(undefined);
    const loose: ProseNode[] = [];
    row.forEach(cell => {
      const place = was.get(keyOf(cell));
      const there = place === undefined ? undefined : cells[place];
      // A cell cut in two is one cell, of two lines.
      if (there && cell.attrs['id'] !== null && there.attrs['id'] === cell.attrs['id']) cells[place!] = there.copy(joinLines([there.content, cell.content], schema));
      else if (place === undefined || (place >= 0 && cells[place] !== undefined)) loose.push(cell);
      else if (place >= 0) cells[place] = cell;
    });
    for (let i = 0; i < cells.length; i++) cells[i] ??= loose.shift() ?? blankCell(schema);
    // More cells than there are columns: what they say goes into the last.
    const lines = loose.map(cell => cell.content).filter(line => line.size > 0);
    const last = cells.at(-1)!;
    if (lines.length > 0) cells[cells.length - 1] = last.copy(joinLines(last.content.size > 0 ? [last.content, ...lines] : lines, schema));
    return row.copy(Fragment.fromArray(cells as ProseNode[]));
  });
  return table.copy(Fragment.fromArray([...columns, ...fixed]));
}
