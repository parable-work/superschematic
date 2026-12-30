// The edits of a table, and of blocks side by side, as ProseMirror commands
// (#1348). Each is written to the draft as the row, the column or the block
// it is about, so two people may each make one at once. They answer false
// where they have no place: a row's in no table, a table's in a cell.

import { Fragment, Slice, type Node as ProseNode, type ResolvedPos } from 'prosemirror-model';
import { NodeSelection, Selection, TextSelection, type Command, type EditorState, type Transaction } from 'prosemirror-state';
import { ReplaceAroundStep } from 'prosemirror-transform';
import type { EditorView } from 'prosemirror-view';

import { CellSelection, TableSpan, areaOf } from './cells.js';
import { blankTable, cellAround, cellsOf, columnCount, isBlank, isTable, linePos, partsOf, rowCount, type Area, type CellAt } from './grid.js';
import { BLOCKS, MOST_COLUMNS } from './spec.js';
import { BlankStep, LineStep, type Axis } from './steps.js';

/** The most rows a table is made with, and blocks side by side. More rows come one by one. */
const MOST_ROWS = 1000;
const MOST_SIDE = 12;

const within = (value: number, most: number): boolean => Number.isInteger(value) && value >= 1 && value <= most;

/** A command for the cells the selection is in or covers. */
const inTable =
  (edit: (tr: Transaction, area: Area, state: EditorState) => boolean): Command =>
  (state, dispatch) => {
    const area = areaOf(state.selection);
    if (area === undefined) return false;
    const { tr } = state;
    if (!edit(tr, area, state)) return false;
    dispatch?.(tr.scrollIntoView());
    return true;
  };

// A table.

export interface TableSize {
  /** Default 3. */
  readonly rows?: number;
  /** Default 3, at most 64. */
  readonly columns?: number;
  /** The first row's cells are headers. Default true. */
  readonly headerRow?: boolean;
}

/** Puts an empty table in the place of an empty paragraph, or after the block the selection is in. */
export function insertTable({ rows = 3, columns = 3, headerRow = true }: TableSize = {}): Command {
  return (state, dispatch) => {
    if (!within(rows, MOST_ROWS) || !within(columns, MOST_COLUMNS)) return false;
    return insertBlock(state, dispatch, blankTable(state.schema, rows, columns, { headerRow }));
  };
}

/** Puts a block with nothing in it where a new block goes, and the cursor in it. */
function insertBlock(state: EditorState, dispatch: ((tr: Transaction) => void) | undefined, block: ProseNode): boolean {
  const { selection, tr } = state;
  const { $to } = selection;
  if (areaOf(selection) !== undefined && !(selection instanceof NodeSelection)) return false;
  if (selection instanceof TableSpan) return false;
  const blank = selection.empty && $to.parent.type.name === 'paragraph' && $to.parent.content.size === 0;
  const depth = $to.parent.inlineContent ? $to.depth : undefined;
  const from = depth === undefined ? $to.pos : blank ? $to.before(depth) : $to.after(depth);
  const to = depth === undefined ? $to.pos : $to.after(depth);
  const $from = state.doc.resolve(from);
  if (!$from.parent.canReplaceWith($from.index(), state.doc.resolve(to).index(), block.type)) return false;
  if (!dispatch) return true;
  tr.step(new BlankStep(from, to, Fragment.from(block)));
  dispatch(tr.setSelection(Selection.near(tr.doc.resolve(from + 1))).scrollIntoView());
  return true;
}

/** Deletes the table the selection is in. */
export const deleteTable: Command = inTable((tr, area) => removeTable(tr, area));

function removeTable(tr: Transaction, { table, pos }: Area): boolean {
  const { parent } = tr.doc.resolve(pos);
  const end = pos + table.nodeSize;
  // A quote or a page that held nothing else has a line to go on in.
  if (parent.childCount === 1) tr.replaceWith(pos, end, tr.doc.type.schema.node('paragraph')).setSelection(TextSelection.create(tr.doc, pos + 1));
  else tr.delete(pos, end).setSelection(Selection.near(tr.doc.resolve(pos), pos === tr.doc.resolve(pos).start() ? 1 : -1));
  return true;
}

// Its rows and columns.

const addLine = (axis: Axis, after: boolean): Command =>
  inTable((tr, { table, pos, top, bottom, left, right }) => {
    if (axis === 'column' && columnCount(table) >= MOST_COLUMNS) return false;
    const index = axis === 'row' ? (after ? bottom + 1 : top) : after ? right + 1 : left;
    tr.step(LineStep.insert(axis, linePos(table, pos, axis, index), tr.doc.type.schema));
    return true;
  });

const deleteLines = (axis: Axis): Command =>
  inTable((tr, area) => {
    const { table, pos } = area;
    const [first, last, count] = axis === 'row' ? [area.top, area.bottom, rowCount(table)] : [area.left, area.right, columnCount(table)];
    if (last - first + 1 === count) return removeTable(tr, area);
    for (let i = last; i >= first; i--) tr.step(LineStep.remove(axis, linePos(table, pos, axis, i)));
    const now = tr.doc.nodeAt(pos)!;
    const [row, column] = axis === 'row' ? [Math.min(first, rowCount(now) - 1), area.left] : [area.top, Math.min(first, columnCount(now) - 1)];
    toCell(tr, { table: now, pos, top: row, bottom: row, left: column, right: column });
    return true;
  });

/** Moves the lines the selection covers by one. The line they pass is what moves, so the cursor stays in them. */
const moveLines = (axis: Axis, by: -1 | 1): Command =>
  inTable((tr, { table, pos, top, bottom, left, right }) => {
    const [first, last, count] = axis === 'row' ? [top, bottom, rowCount(table)] : [left, right, columnCount(table)];
    const passed = by < 0 ? first - 1 : last + 1;
    if (passed < 0 || passed >= count) return false;
    tr.step(LineStep.move(axis, linePos(table, pos, axis, passed), linePos(table, pos, axis, by < 0 ? last + 1 : first)));
    return true;
  });

/** Adds an empty row above the selected cells. */
export const addRowBefore: Command = addLine('row', false);
/** Adds an empty row below the selected cells. */
export const addRowAfter: Command = addLine('row', true);
/** Adds an empty column to the left of the selected cells. A table has at most 64. */
export const addColumnBefore: Command = addLine('column', false);
/** Adds an empty column to the right of the selected cells. A table has at most 64. */
export const addColumnAfter: Command = addLine('column', true);
/** Deletes the rows of the selected cells, and with the last one the table. */
export const deleteRow: Command = deleteLines('row');
/** Deletes the columns of the selected cells, and with the last one the table. */
export const deleteColumn: Command = deleteLines('column');
export const moveRowUp: Command = moveLines('row', -1);
export const moveRowDown: Command = moveLines('row', 1);
export const moveColumnLeft: Command = moveLines('column', -1);
export const moveColumnRight: Command = moveLines('column', 1);

const toggle = (name: 'headerRow' | 'headerColumn'): Command =>
  inTable((tr, { table, pos }) => {
    tr.setNodeAttribute(pos, name, table.attrs[name] !== true);
    return true;
  });

/** Makes the first row's cells headers, or cells like the others again. */
export const toggleHeaderRow: Command = toggle('headerRow');
/** Makes each row's first cell a header, or a cell like the others again. */
export const toggleHeaderColumn: Command = toggle('headerColumn');

const setColumns = (name: 'align' | 'width', value: unknown): Command =>
  inTable((tr, { table, pos, left, right }) => {
    if (value !== null && !BLOCKS['tableColumn']!.attrs[name]!.accepts(value)) return false;
    for (let i = left; i <= right; i++) if (table.child(i).attrs[name] !== value) tr.setNodeAttribute(linePos(table, pos, 'column', i), name, value);
    return true;
  });

/** The side the text of the selected cells' columns stands at. Null leaves it to the page. */
export const setColumnAlign = (align: 'left' | 'center' | 'right' | null): Command => setColumns('align', align);
/** The width of the selected cells' columns in pixels, from 1 to 10000. Null leaves it to the page. */
export const setColumnWidth = (width: number | null): Command => setColumns('width', width);

// From cell to cell.

/** Puts the cursor at the end of an area's first cell. */
function toCell(tr: Transaction, area: Area): void {
  const [cell] = cellsOf(area);
  tr.setSelection(TextSelection.create(tr.doc, cell!.pos + 1 + cell!.node.content.size));
}

/** The one cell the cursor is in, or the one the pointer or the keys last selected. */
const headCell = (state: EditorState): Area | undefined => (state.selection instanceof NodeSelection ? undefined : areaOf(state.selection) && cellAround(state.selection.$head));

/** A command that goes on from the cell the cursor is in. */
const fromCell =
  (go: (tr: Transaction, cell: Area) => void): Command =>
  (state, dispatch) => {
    const cell = headCell(state);
    if (cell === undefined) return false;
    if (dispatch) {
      const { tr } = state;
      go(tr, cell);
      dispatch(tr.scrollIntoView());
    }
    return true;
  };

/** Goes to the next cell, from a row's last to the next row's first. The last cell of all gets a row after it. */
export const goToNextCell: Command = fromCell((tr, { table, pos, top, left }) => {
  const right = left + 1 < columnCount(table) ? left + 1 : 0;
  const row = right > 0 ? top : top + 1;
  if (row === rowCount(table)) tr.step(LineStep.insert('row', linePos(table, pos, 'row', row), tr.doc.type.schema));
  toCell(tr, { table: tr.doc.nodeAt(pos)!, pos, top: row, bottom: row, left: right, right });
});

/** Goes to the cell before, from a row's first to the row above's last. */
export const goToPreviousCell: Command = fromCell((tr, { table, pos, top, left }) => {
  if (top === 0 && left === 0) return;
  const column = left > 0 ? left - 1 : columnCount(table) - 1;
  const row = left > 0 ? top : top - 1;
  toCell(tr, { table, pos, top: row, bottom: row, left: column, right: column });
});

/** Goes to the cell below, and from the last row to a paragraph after the table. */
export const goToCellBelow: Command = fromCell((tr, { table, pos, top, left }) => {
  if (top + 1 < rowCount(table)) toCell(tr, { table, pos, top: top + 1, bottom: top + 1, left, right: left });
  else toLine(tr, pos + table.nodeSize, tr.doc.resolve(pos + table.nodeSize).nodeAfter, 1);
});

/** Puts the cursor in the paragraph beside a table, and makes one where there is none. */
function toLine(tr: Transaction, at: number, beside: ProseNode | null, dir: 1 | -1): void {
  if (beside?.type.name !== 'paragraph') {
    tr.step(BlankStep.insert(at, tr.doc.type.schema.node('paragraph')));
    tr.setSelection(TextSelection.create(tr.doc, at + 1));
  } else tr.setSelection(Selection.near(tr.doc.resolve(at), dir));
}

/** The place across the page where the cursor is, for an arrow up or down to keep to. */
function leftOf(view: EditorView | undefined, pos: number): number | undefined {
  return typeof view?.coordsAtPos === 'function' ? view.coordsAtPos(pos).left : undefined;
}

/** A cursor in the first or the last line of the text at `start`, below or above where it was. */
function inLine(doc: ProseNode, view: EditorView | undefined, start: number, dir: 1 | -1, left: number | undefined): Selection {
  const end = start + doc.resolve(start).parent.content.size;
  let pos = dir > 0 ? start : end;
  if (view && left !== undefined) {
    const line = view.coordsAtPos(pos);
    const dom = view.domAtPos(start).node;
    const { left: from, right: to } = (dom instanceof Element ? dom : dom.parentElement!).getBoundingClientRect();
    const found = view.posAtCoords({ left: Math.max(from + 1, Math.min(left, to - 1)), top: (line.top + line.bottom) / 2 });
    if (found) pos = Math.max(start, Math.min(found.pos, end));
  }
  return TextSelection.create(doc, pos);
}

/** The cell of a row that is below or above a place across the page. */
function nearest(view: EditorView | undefined, cells: readonly CellAt[], left: number | undefined): CellAt {
  const away = ({ pos }: CellAt): number => {
    const { left: from, right: to } = (view!.nodeDOM(pos) as Element).getBoundingClientRect();
    return Math.max(from - left!, left! - to, 0);
  };
  return left === undefined ? cells[0]! : cells.reduce((best, cell) => (away(cell) < away(best) ? cell : best));
}

/**
 * An arrow up or down on a cell's first or last line goes to the cell above
 * or below. A browser takes the lines of a page one after another, and goes
 * to the cell beside. From the text around a table it goes into the nearest
 * cell, and out of a table to the text beyond, where a table at the end of a
 * page gets a paragraph.
 */
const upDown =
  (dir: 1 | -1): Command =>
  (state, dispatch, view) => {
    const { selection, doc } = state;
    if (selection instanceof CellSelection) return intoText(dir)(state, dispatch, view);
    if (!(selection instanceof TextSelection) || !selection.empty) return false;
    const { $head } = selection;
    const here = cellAround($head);
    if (view && !view.endOfTextblock(dir < 0 ? 'up' : 'down', state)) return false;
    const row = here && here.top + dir;
    if (here && row! >= 0 && row! < rowCount(here.table)) {
      const [cell] = cellsOf({ ...here, top: row!, bottom: row! });
      dispatch?.(state.tr.setSelection(inLine(doc, view, cell!.pos + 1, dir, leftOf(view, $head.pos))).scrollIntoView());
      return true;
    }
    if (here === undefined && !$head.parent.inlineContent) return false;
    const [from, to] = here ? [here.pos, here.pos + here.table.nodeSize] : [$head.before(), $head.after()];
    const next = Selection.findFrom(doc.resolve(dir < 0 ? from : to), dir);
    const cell = next instanceof TextSelection ? cellAround(next.$from) : undefined;
    if (here === undefined && cell === undefined) return false;
    if (!dispatch) return true;
    const { tr } = state;
    if (next === null) toLine(tr, dir < 0 ? from : to, null, dir);
    else if (next instanceof NodeSelection) tr.setSelection(next);
    else {
      const left = leftOf(view, $head.pos);
      const start = cell ? nearest(view, cellsOf({ ...cell, left: 0, right: columnCount(cell.table) - 1 }), left).pos + 1 : next.$from.start();
      tr.setSelection(inLine(doc, view, start, dir, left));
    }
    dispatch(tr.scrollIntoView());
    return true;
  };

/** An arrow on selected cells puts the cursor in the last one selected. */
const intoText =
  (dir: 1 | -1): Command =>
  (state, dispatch) => {
    if (!(state.selection instanceof CellSelection)) return false;
    const [at] = cellsOf(cellAround(state.selection.$head)!);
    dispatch?.(state.tr.setSelection(TextSelection.create(state.doc, at!.pos + 1 + (dir > 0 ? at!.node.content.size : 0))).scrollIntoView());
    return true;
  };

/** An arrow to the side out of a table with no text beyond makes a paragraph there. Elsewhere the browser moves the cursor. */
const leftRight =
  (dir: 1 | -1): Command =>
  (state, dispatch, view) => {
    const { selection, doc } = state;
    if (selection instanceof CellSelection) return intoText(dir)(state, dispatch, view);
    if (!(selection instanceof TextSelection) || !selection.empty) return false;
    const cell = cellAround(selection.$head);
    if (cell === undefined || (view && !view.endOfTextblock(dir < 0 ? 'left' : 'right', state))) return false;
    const { table, pos, top, left } = cell;
    if (dir < 0 ? top > 0 || left > 0 : top < rowCount(table) - 1 || left < columnCount(table) - 1) return false;
    const at = dir < 0 ? pos : pos + table.nodeSize;
    const next = Selection.findFrom(doc.resolve(at), dir);
    if (next instanceof TextSelection) return false;
    if (dispatch) {
      const { tr } = state;
      if (next === null) toLine(tr, at, null, dir);
      else tr.setSelection(next);
      dispatch(tr.scrollIntoView());
    }
    return true;
  };

/** Shift and an arrow, over cells that are selected: one row or column more or less, and past the edge the whole table. */
const extend =
  (dir: 1 | -1, across: boolean): Command =>
  (state, dispatch) => {
    const { selection, doc } = state;
    if (!(selection instanceof CellSelection || selection instanceof TableSpan)) return false;
    const { $anchor, $head } = selection;
    const cell = cellAround($head);
    if (cell === undefined) return false;
    const { table, pos, top, left } = cell;
    const [row, column] = across ? [top, left + dir] : [top + dir, left];
    const inside = selection instanceof CellSelection;
    let next: Selection | null = null;
    if (inside && row >= 0 && row < rowCount(table) && column >= 0 && column < columnCount(table)) {
      const [to] = cellsOf({ table, pos, top: row, bottom: row, left: column, right: column });
      next = CellSelection.create(doc, $anchor.pos, to!.pos + 1);
    } else if (!inside || !across) {
      const beyond = Selection.findFrom(doc.resolve(dir < 0 ? pos : pos + table.nodeSize), dir, true);
      next = beyond && new TextSelection($anchor, dir < 0 ? beyond.$to : beyond.$from);
    }
    if (next) dispatch?.(state.tr.setSelection(next).scrollIntoView());
    return true;
  };

/** Backspace at a cell's start joins it to nothing. In an empty table's first cell, and with all of one selected, the table goes. */
const backspace: Command = (state, dispatch) => {
  const { selection } = state;
  const area = selection instanceof NodeSelection ? undefined : areaOf(selection);
  if (area === undefined) return false;
  const { table, pos, top, left, bottom, right } = area;
  const all = selection instanceof CellSelection;
  if (!all && (!selection.empty || selection.$from.parentOffset > 0)) return false;
  const whole = top === 0 && left === 0 && (!all || (bottom === rowCount(table) - 1 && right === columnCount(table) - 1));
  if (whole && isBlank(table)) {
    if (dispatch) {
      const { tr } = state;
      tr.step(new BlankStep(pos, pos + table.nodeSize, Fragment.from(state.schema.node('paragraph'))));
      dispatch(tr.setSelection(TextSelection.create(tr.doc, pos + 1)).scrollIntoView());
    }
    return true;
  }
  if (!all) return true;
  dispatch?.(state.tr.deleteSelection().scrollIntoView());
  return true;
};

/** Delete at a cell's end joins nothing to it. */
const forwardDelete: Command = (state, dispatch, view) => {
  const { selection } = state;
  if (selection instanceof CellSelection) return backspace(state, dispatch, view);
  return selection instanceof TextSelection && selection.empty && cellAround(selection.$from) !== undefined && selection.$from.parentOffset === selection.$from.parent.content.size;
};

/** The keys of a table. Outside of one only an arrow up or down into it does something. */
export const tableKeys: Readonly<Record<string, Command>> = {
  Tab: goToNextCell,
  'Shift-Tab': goToPreviousCell,
  Enter: goToCellBelow,
  'Shift-Enter': state => state.selection instanceof CellSelection,
  Backspace: backspace,
  'Mod-Backspace': backspace,
  'Shift-Backspace': backspace,
  Delete: forwardDelete,
  'Mod-Delete': forwardDelete,
  ArrowUp: upDown(-1),
  ArrowDown: upDown(1),
  ArrowLeft: leftRight(-1),
  ArrowRight: leftRight(1),
  'Shift-ArrowUp': extend(-1, false),
  'Shift-ArrowDown': extend(1, false),
  'Shift-ArrowLeft': extend(-1, true),
  'Shift-ArrowRight': extend(1, true),
};

// Blocks side by side.

/** The columns a position is in: the innermost, the position before them, and which of them it is in. */
function sideOf($pos: ResolvedPos): { readonly columns: ProseNode; readonly pos: number; readonly index: number } | undefined {
  for (let depth = $pos.depth; depth > 0; depth--) {
    if ($pos.node(depth).type.name === 'columns' && $pos.depth > depth) return { columns: $pos.node(depth), pos: $pos.before(depth), index: $pos.index(depth) };
  }
  return undefined;
}

const columnPos = (columns: ProseNode, pos: number, index: number): number => columns.content.content.slice(0, index).reduce((at, column) => at + column.nodeSize, pos + 1);

/** Puts `count` empty columns side by side in the place of an empty paragraph, or after the block the selection is in. */
export function insertColumns(count = 2): Command {
  return (state, dispatch) => {
    if (!within(count, MOST_SIDE) || count < 2) return false;
    const { schema } = state;
    const column = (): ProseNode => schema.node('column', null, schema.node('paragraph'));
    return insertBlock(state, dispatch, schema.node('columns', null, Array.from({ length: count }, column)));
  };
}

/** Adds an empty column after the one the cursor is in. */
export const addSideColumn: Command = (state, dispatch) => {
  const side = sideOf(state.selection.$from);
  if (side === undefined || side.columns.childCount >= MOST_SIDE) return false;
  if (dispatch) {
    const { schema, tr } = state;
    const at = columnPos(side.columns, side.pos, side.index + 1);
    tr.step(BlankStep.insert(at, schema.node('column', null, schema.node('paragraph'))));
    dispatch(tr.setSelection(TextSelection.create(tr.doc, at + 2)).scrollIntoView());
  }
  return true;
};

/** Takes the column the cursor is in away. Its blocks go to the end of the one before, or the start of the one after. */
export const removeSideColumn: Command = (state, dispatch) => {
  const side = sideOf(state.selection.$from);
  if (side === undefined) return false;
  if (dispatch) {
    const { tr } = state;
    const { columns, pos, index } = side;
    const column = columns.child(index);
    const at = columnPos(columns, pos, index);
    if (columns.childCount > 1) {
      if (isBlank(column)) tr.delete(at, at + column.nodeSize);
      else if (index > 0) tr.join(at);
      else {
        const next = columns.child(1);
        tr.join(at + column.nodeSize).setNodeAttribute(at, 'width', next.attrs['width']);
      }
    }
    if (tr.doc.nodeAt(pos)!.childCount === 1) lay(tr, pos);
    dispatch(tr.scrollIntoView());
  }
  return true;
};

/** Makes blocks side by side blocks one after another again, the first column's first. */
export const unwrapColumns: Command = (state, dispatch) => {
  const side = sideOf(state.selection.$from) ?? (state.selection instanceof NodeSelection && state.selection.node.type.name === 'columns' ? { columns: state.selection.node, pos: state.selection.from } : undefined);
  if (side === undefined) return false;
  if (dispatch) {
    const { tr } = state;
    lay(tr, side.pos);
    dispatch(tr.scrollIntoView());
  }
  return true;
};

/** Takes the columns at a position away from around their blocks. A column with nothing in it leaves no empty line, but for the one the cursor is in. */
function lay(tr: Transaction, pos: number): void {
  const head = tr.selection.$head.pos;
  const each = (visit: (column: ProseNode, at: number) => void): void => {
    const { content } = tr.doc.nodeAt(pos)!;
    let at = pos + 1 + content.size;
    for (const column of [...content.content].reverse()) visit(column, (at -= column.nodeSize));
  };
  each((column, at) => {
    const here = head > at && head < at + column.nodeSize;
    if (isBlank(column) && !here && tr.doc.nodeAt(pos)!.childCount > 1) tr.delete(at, at + column.nodeSize);
  });
  each((_, at) => {
    if (at > pos + 1) tr.join(at);
  });
  const columns = tr.doc.nodeAt(pos)!;
  const end = pos + columns.nodeSize;
  if (columns.childCount === 1 && columns.child(0).childCount > 0) tr.step(new ReplaceAroundStep(pos, end, pos + 2, end - 2, Slice.empty, 0, true));
  else if (columns.childCount <= 1) tr.delete(pos, end);
}
