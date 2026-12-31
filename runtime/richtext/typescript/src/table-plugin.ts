// What an editor needs for the tables in it, whatever keys it has (#1348):
// a selection over cells, what is pasted or dropped in a cell, how a header
// and an aligned column look, and a grid that stays whole. The document's
// schema allows a row that is too short, since two people's edits may leave
// one, so any edit that would is made good right after it.

import { Fragment, type Node as ProseNode, type Slice } from 'prosemirror-model';
import { NodeSelection, Plugin, PluginKey, TextSelection, type EditorState, type Transaction } from 'prosemirror-state';
import { AttrStep } from 'prosemirror-transform';
import { Decoration, DecorationSet, type EditorView } from 'prosemirror-view';

import { CellSelection, TableSpan, areaOf, tableSelection } from './cells.js';
import { findBlock, redraw } from './draw.js';
import { cellAround, cellsOf, columnCount, inlineOf, isBlank, isFull, isTable, linePos, mend, partsOf, rejoin, rowCount, type Area } from './grid.js';
import { MOST_COLUMNS, equalShare } from './spec.js';
import { LineStep } from './steps.js';
import { clipboardSerializer } from './table-html.js';

const lookKey = new PluginKey<DecorationSet>('superschematic-richtext-tables');

/** `isDraw` says a transaction shows what somebody else did, which is the draft's to say and nothing to mend. */
export function tablePlugin(isDraw: (tr: Transaction) => boolean): Plugin<DecorationSet> {
  /** Whether an input method has just begun to write over cells. */
  let composed = false;
  return new Plugin<DecorationSet>({
    key: lookKey,
    state: {
      init: (_, { doc }) => DecorationSet.create(doc, looks(doc, 0, doc.content.size).flatMap(one => one.look)),
      apply(tr, shown) {
        if (!tr.docChanged) return shown;
        const range = changedRange([tr]);
        let next = shown.map(tr.mapping, tr.doc);
        if (range === undefined) return next;
        for (const { from, to, look } of looks(tr.doc, range.from, range.to)) {
          next = next.remove(next.find(from, to).filter(one => one.from >= from && one.to <= to)).add(tr.doc, look);
        }
        return next;
      },
    },
    appendTransaction(transactions, before, state) {
      const { tr } = state;
      if (transactions.some(one => one.docChanged && !isDraw(one))) mendTables(tr, before.doc, transactions);
      const selection = tableSelection(tr.selection);
      if (selection) tr.setSelection(selection);
      return tr.docChanged || selection ? tr : null;
    },
    props: {
      decorations(state) {
        const { selection } = state;
        const shown = lookKey.getState(state)!;
        if (!(selection instanceof CellSelection)) return shown;
        return shown.add(
          state.doc,
          cellsOf(selection.area).map(({ node, pos }) => Decoration.node(pos, pos + node.nodeSize, { class: 'richtext-selected-cell' })),
        );
      },
      createSelectionBetween: (_, $anchor, $head) => tableSelection(TextSelection.between($anchor, $head)) ?? null,
      handlePaste: (view, _, slice) => put(view, view.state.tr, slice),
      handleDrop(view, event, slice, moved) {
        const at = view.posAtCoords({ left: event.clientX, top: event.clientY });
        if (!at || !cellAround(view.state.doc.resolve(at.pos))) return false;
        const { tr } = view.state;
        if (moved) tr.deleteSelection();
        const pos = tr.mapping.map(at.pos);
        // What was dragged held the cell it was dropped on.
        if (!cellAround(tr.doc.resolve(pos))) return true;
        return put(view, tr.setSelection(TextSelection.create(tr.doc, pos)), slice);
      },
      // A table two people emptied between them has no place for a cursor.
      handleClick(view, _, event) {
        const dom = (event.target as Element | null)?.closest?.('div[data-type="table"]');
        const pos = dom && view.dom.contains(dom) ? view.posAtDOM(dom, 0) - 1 : -1;
        const node = pos < 0 ? null : view.state.doc.nodeAt(pos);
        if (!isTable(node) || node.childCount > 0) return false;
        view.dispatch(view.state.tr.setSelection(NodeSelection.create(view.state.doc, pos)));
        return true;
      },
      handleDOMEvents: {
        // An input method writes over the selection in the page itself, and
        // would take the cells' elements out with the text.
        compositionstart(view) {
          const { selection, tr } = view.state;
          if (selection instanceof CellSelection) selection.fill(tr, Fragment.empty);
          else if (selection instanceof TableSpan) selection.replace(tr);
          if (tr.docChanged) view.dispatch(tr);
          composed = selection !== view.state.selection;
          return false;
        },
        // Chromium counts where the cursor goes from the text there was
        // before the cells were emptied, and so puts it some cells on.
        input(view) {
          if (!composed) return false;
          composed = false;
          const { node, offset } = view.domAtPos(view.state.selection.from);
          const text = node.childNodes[offset];
          const cursor = (view.root as Document).getSelection();
          if (text?.nodeType === 3 && cursor && cursor.focusNode !== text) cursor.collapse(text, text.nodeValue!.length);
          return false;
        },
      },
      clipboardSerializer: {
        serializeFragment: (content: Fragment, options?: { document?: Document }, target?: HTMLElement | DocumentFragment) => {
          const schema = content.firstChild?.type.schema;
          return schema ? clipboardSerializer(schema).serializeFragment(content, options, target) : (options?.document ?? document).createDocumentFragment();
        },
      } as never,
      clipboardTextSerializer: slice => (holdsTable(slice.content) ? plain(slice.content) : ''),
    },
  });
}

interface Range {
  readonly from: number;
  readonly to: number;
}

/** The stretch of a document that some transactions changed, or undefined when they changed no more than ids and the text of single blocks. */
function changedRange(transactions: readonly Transaction[]): Range | undefined {
  let range: Range | undefined;
  let blocks = false;
  const add = (from: number, to: number): void => {
    range = range ? { from: Math.min(range.from, from), to: Math.max(range.to, to) } : { from, to };
  };
  for (const tr of transactions) {
    tr.steps.forEach((step, i) => {
      const map = tr.mapping.maps[i]!;
      if (range) range = { from: map.map(range.from, -1), to: map.map(range.to, 1) };
      map.forEach((from, to, start, end) => {
        add(start, end);
        // Taking a cell out from its middle to the next one's ends in one text too.
        blocks ||= !inOneText(tr.docs[i]!, from, to) || !inOneText(tr.docs[i + 1] ?? tr.doc, start, end);
      });
      if (step instanceof AttrStep && step.attr !== 'id') {
        add(step.pos, step.pos + 1);
        blocks = true;
      }
    });
  }
  return blocks ? range : undefined;
}

function inOneText(doc: ProseNode, from: number, to: number): boolean {
  const $from = doc.resolve(from);
  return $from.parent.inlineContent && $from.sameParent(doc.resolve(to));
}

/** The nodes of some types that a stretch of a document touches. */
function touched(doc: ProseNode, from: number, to: number, types: readonly string[]): { readonly node: ProseNode; readonly pos: number }[] {
  const out: { node: ProseNode; pos: number }[] = [];
  doc.nodesBetween(Math.max(0, from - 1), Math.min(doc.content.size, to + 1), (node, pos) => {
    if (types.includes(node.type.name)) out.push({ node, pos });
    return !node.isTextblock && !isTable(node);
  });
  return out;
}

/** Makes the grid of every table full again that an edit left short, long or with nothing in it. */
function mendTables(tr: Transaction, before: ProseNode, transactions: readonly Transaction[]): void {
  const range = changedRange(transactions);
  if (range === undefined) return;
  const tables = touched(tr.doc, range.from, range.to, ['table']);
  for (let i = tables.length - 1; i > 0; i--) {
    const [first, second] = [tables[i - 1]!, tables[i]!];
    const whole = rejoin(first.node, second.node);
    if (whole === undefined || !tr.doc.resolve(first.pos).sameParent(tr.doc.resolve(second.pos))) continue;
    // What was put between the two goes after the table.
    tr.delete(second.pos, second.pos + second.node.nodeSize);
    redraw(tr, first.pos, first.node, whole);
    tables[i - 1] = { ...first, node: whole };
  }
  for (const { node, pos } of touched(tr.doc, range.from, range.to, ['table']).reverse()) {
    if (isFull(node)) continue;
    const id = node.attrs['id'] as string | null;
    const was = id === null ? undefined : findBlock(before, id);
    const old = was === undefined ? null : before.nodeAt(was);
    const next = mend(node, isTable(old) ? old : undefined);
    if (next === undefined) tr.delete(pos, pos + node.nodeSize);
    else redraw(tr, pos, node, next);
  }
}

// How it looks.

interface Look {
  readonly from: number;
  readonly to: number;
  readonly look: Decoration[];
}

/** What the elements of a table's cells and of blocks side by side say beyond their nodes. */
function looks(doc: ProseNode, from: number, to: number): Look[] {
  return touched(doc, from, to, ['table', 'columns']).map(({ node, pos }) => ({
    from: pos,
    to: pos + node.nodeSize,
    look: isTable(node) ? cellLooks(node, pos) : shares(node, pos),
  }));
}

function cellLooks(table: ProseNode, pos: number): Decoration[] {
  const { headerRow, headerColumn } = table.attrs;
  const aligns = partsOf(table).columns.map(column => column.attrs['align'] as string | null);
  if (headerRow !== true && headerColumn !== true && aligns.every(align => align === null)) return [];
  const all = { table, pos, top: 0, left: 0, bottom: rowCount(table), right: columnCount(table) };
  return cellsOf(all).flatMap(({ node, pos: at, row, column }) => {
    const role = headerRow === true && row === 0 ? 'columnheader' : headerColumn === true && column === 0 ? 'rowheader' : undefined;
    const align = aligns[column];
    if (role === undefined && !align) return [];
    return [Decoration.node(at, at + node.nodeSize, { ...(role ? { class: 'richtext-header', role } : {}), ...(align ? { style: `text-align: ${align}` } : {}) })];
  });
}

/** A column that has no width beside one that has takes an equal share of the whole. */
function shares(columns: ProseNode, pos: number): Decoration[] {
  const equal = equalShare(columns.content.content.map(column => column.attrs['width'] as number | null));
  return equal === undefined ? [] : [Decoration.node(pos, pos + columns.nodeSize, { style: `--richtext-equal: ${equal}` })];
}

// What comes in, and goes out.

/** Puts a piece of a document into the cells a transaction's selection is in. False when it is in none. */
function put(view: EditorView, tr: Transaction, slice: Slice): boolean {
  const { selection, doc } = tr;
  const area = selection instanceof NodeSelection ? undefined : areaOf(selection);
  if (area === undefined || slice.size === 0) return false;
  const cells = cellsIn(slice);
  if (cells) fillCells(tr, area, cells);
  else {
    const inline = inlineOf(slice.content, doc.type.schema);
    if (inline.size === 0) {
      // An image, say. It has a place after the table, and none in a cell.
      const blocks = slice.content.content.filter(node => !isBlank(node));
      if (blocks.length === 0) return true;
      tr.insert(area.pos + area.table.nodeSize, blocks);
    } else if (selection instanceof CellSelection) selection.fill(tr, inline);
    else {
      tr.replaceWith(selection.from, selection.to, inline);
      tr.setSelection(TextSelection.create(tr.doc, selection.from + inline.size));
    }
  }
  view.dispatch(tr.scrollIntoView().setMeta('paste', true).setMeta('uiEvent', 'paste'));
  return true;
}

/** The cells of a piece that is one table, row by row, but for a single cell, whose text is all there is to it. */
function cellsIn(slice: Slice): Fragment[][] | undefined {
  const [table, more] = slice.content.content.filter(node => !isBlank(node) || isTable(node));
  if (!isTable(table) || more !== undefined || table.childCount === 0 || !isFull(table)) return undefined;
  const { columns, rows } = partsOf(table);
  if (columns.length === 1 && rows.length === 1) return undefined;
  return rows.map(row => row.content.content.map(cell => cell.content));
}

/** Writes a rectangle of cells over those from an area's first on, with rows and columns more where the table ends too soon. */
function fillCells(tr: Transaction, { pos, top, left }: Area, cells: readonly (readonly Fragment[])[]): void {
  const { schema } = tr.doc.type;
  const table = (): ProseNode => tr.doc.nodeAt(pos)!;
  const bottom = top + cells.length - 1;
  const right = Math.min(MOST_COLUMNS, left + cells[0]!.length) - 1;
  while (rowCount(table()) <= bottom) tr.step(LineStep.insert('row', linePos(table(), pos, 'row', rowCount(table())), schema));
  while (columnCount(table()) <= right) tr.step(LineStep.insert('column', linePos(table(), pos, 'column', columnCount(table())), schema));
  for (const { node, pos: at, row, column } of cellsOf({ table: table(), pos, top, left, bottom, right }).reverse()) {
    const content = cells[row - top]![column - left]!;
    if (!content.eq(node.content)) tr.replaceWith(at + 1, at + 1 + node.content.size, content);
  }
  const now = cellsOf({ table: table(), pos, top, left, bottom, right });
  tr.setSelection(CellSelection.create(tr.doc, now[0]!.pos + 1, now.at(-1)!.pos + 1));
}

function holdsTable(content: Fragment): boolean {
  let found = false;
  content.descendants(node => {
    found ||= isTable(node);
    return !found && !node.isTextblock;
  });
  return found;
}

/** A piece as plain text, a table with a tab between its cells and a line for each row, as spreadsheets read one. */
function plain(content: Fragment): string {
  return content.content
    .map(node => {
      if (isTable(node)) return partsOf(node).rows.map(row => row.content.content.map(cell => cell.textBetween(0, cell.content.size, ' ', ' ')).join('\t')).join('\n');
      return holdsTable(node.content) ? plain(node.content) : node.textBetween(0, node.content.size, '\n\n');
    })
    .join('\n\n');
}
