// A table read from HTML and written to it (#1348). The HTML of a web page,
// a spreadsheet or a word processor has cells over several rows and columns,
// blocks in its cells, and says that a cell is a header or stands to the
// right cell by cell. A document has a full grid, a line of text in each
// cell, and says it once for the table and for each column.

import { DOMParser, DOMSerializer, Fragment, type Node as ProseNode, type Schema } from 'prosemirror-model';

import { blankCell, columnCount, inlineOf, joinLines } from './grid.js';
import { ID_ATTRIBUTE, MOST_COLUMNS, validId } from './spec.js';

/** The attributes of a table's element that say it is one of ours. */
export const HEADER_ROW = 'data-header-row';
export const HEADER_COLUMN = 'data-header-column';

/** The attributes of a table read from HTML. */
export type TableHeaders = { readonly headerRow: boolean; readonly headerColumn: boolean };

/** The rows of a table's element that have a cell, without those of a table inside it. */
function rowsIn(table: HTMLElement): HTMLElement[][] {
  return Array.from(table.querySelectorAll<HTMLElement>('tr'))
    .filter(row => row.closest('table') === table)
    .map(row => Array.from(row.children).filter((cell): cell is HTMLElement => /^t[dh]$/i.test(cell.nodeName)))
    .filter(cells => cells.length > 0);
}

/** The cells by their place, null where one of another place reaches over. */
function layOut(rows: readonly (readonly HTMLElement[])[]): (HTMLElement | null | undefined)[][] {
  const grid: (HTMLElement | null | undefined)[][] = rows.map(() => []);
  const span = (cell: HTMLElement, name: string, most: number): number => {
    const given = cell.getAttribute(name) ?? '';
    if (!/^\d+$/.test(given)) return 1;
    return Math.min(most, name === 'rowspan' && Number(given) === 0 ? most : Math.max(1, Number(given)));
  };
  rows.forEach((cells, y) => {
    let x = 0;
    for (const cell of cells) {
      while (grid[y]![x] !== undefined) x++;
      const across = span(cell, 'colspan', MOST_COLUMNS);
      const down = span(cell, 'rowspan', rows.length - y);
      for (let i = 0; i < down; i++) for (let j = 0; j < across; j++) grid[y + i]![x + j] ??= i + j === 0 ? cell : null;
      x += across;
    }
  });
  return grid;
}

/** The side a cell's text stands at, by the cell's own word or that of the one block in it. */
function alignOf(cell: HTMLElement): string | undefined {
  for (const dom of [cell, cell.children.length === 1 ? (cell.firstElementChild as HTMLElement) : undefined]) {
    const align = dom?.style?.textAlign || dom?.getAttribute('align') || '';
    if (/^(left|center|right)$/i.test(align)) return align.toLowerCase();
  }
  return undefined;
}

const idIn = (dom: Element | null | undefined): { id?: string } => {
  const id = dom?.getAttribute(ID_ATTRIBUTE);
  return id && validId(id) ? { id } : {};
};

const idOf = (node: ProseNode): Record<string, string> => (typeof node.attrs['id'] === 'string' ? { [ID_ATTRIBUTE]: node.attrs['id'] } : {});

const isOurs = (table: HTMLElement): boolean => table.hasAttribute(HEADER_ROW);

/** Which cells of a table's element are headers, or undefined when it has no row and is none of ours. */
export function readHeaders(table: HTMLElement): TableHeaders | undefined {
  if (isOurs(table)) return { headerRow: table.getAttribute(HEADER_ROW) === 'true', headerColumn: table.getAttribute(HEADER_COLUMN) === 'true' };
  const [first, ...others] = layOut(rowsIn(table));
  if (first === undefined) return undefined;
  const isHeader = (cell: HTMLElement | null | undefined): boolean => cell === null || cell?.nodeName.toLowerCase() === 'th';
  // The corner says nothing: it is a header of either kind.
  const headerRow = (first.length > 1 ? first.slice(1) : first).every(isHeader);
  const side = headerRow ? others : [first, ...others];
  return { headerRow, headerColumn: first.length > 1 && side.length > 0 && side.every(cells => isHeader(cells[0])) };
}

/** The columns and rows of a table's element, a full grid. */
export function readGrid(table: HTMLElement, schema: Schema): Fragment {
  const ours = isOurs(table);
  const rows = rowsIn(table);
  if (rows.length === 0) return Fragment.empty;
  const grid = layOut(rows);
  const width = Math.min(MOST_COLUMNS, Math.max(...grid.map(cells => cells.length)));

  const cols = Array.from(table.querySelectorAll('col')).filter(col => col.closest('table') === table);
  const column = (x: number): ProseNode => {
    if (ours) {
      const [align, width] = [cols[x]?.getAttribute('data-align') ?? '', cols[x]?.getAttribute('data-width') ?? ''];
      const wide = /^\d{1,5}$/.test(width) ? Number(width) : 0;
      return schema.node('tableColumn', {
        ...idIn(cols[x]),
        ...(/^(left|center|right)$/.test(align) ? { align } : {}),
        ...(wide >= 1 && wide <= 10_000 ? { width: wide } : {}),
      });
    }
    // Every cell says it, or the column does not. Left is what no word says too.
    const said = new Set(grid.flatMap(cells => (cells[x] ? [alignOf(cells[x])] : [])));
    const [align] = said;
    return schema.node('tableColumn', said.size === 1 && align !== undefined && align !== 'left' ? { align } : null);
  };

  const parser = DOMParser.fromSchema(schema);
  const inline = (cell: HTMLElement): Fragment => {
    const content = inlineOf(parser.parseSlice(cell, { preserveWhitespace: ours }).content, schema);
    // A browser holds an empty cell open with a line break.
    return !ours && cell.lastChild?.nodeName === 'BR' && content.lastChild?.type.name === 'hardBreak' ? content.cut(0, content.size - 1) : content;
  };
  const lines = grid.map((cells, y) => {
    const row = Array.from({ length: width }, (_, x) => (cells[x] ? schema.node('tableCell', idIn(cells[x]), inline(cells[x])) : blankCell(schema)));
    // A document's table ends at so many columns. What stands past them is
    // still somebody's words.
    const past = cells.slice(width).flatMap(cell => (cell ? [inline(cell)] : [])).filter(line => line.size > 0);
    const last = row.at(-1)!;
    if (past.length > 0) row[width - 1] = last.copy(joinLines(last.content.size > 0 ? [last.content, ...past] : past, schema));
    return schema.node('tableRow', idIn(rows[y]![0]!.parentElement), row);
  });
  return Fragment.fromArray([...Array.from({ length: width }, (_, x) => column(x)), ...lines]);
}

/**
 * What the clipboard is given: the schema's HTML, and for a table one that
 * other programs read too, its header cells and each cell's side written on
 * the cells themselves.
 */
export function clipboardSerializer(schema: Schema): DOMSerializer {
  const known = serializers.get(schema);
  if (known) return known;
  const { nodes, marks } = DOMSerializer.fromSchema(schema);
  const made: DOMSerializer = new DOMSerializer(
    {
      ...nodes,
      table: table => {
        const count = columnCount(table);
        const { headerRow, headerColumn } = table.attrs;
        const columns = table.content.content.slice(0, count);
        const rows = table.content.content.slice(count).map((row, y) => [
          'tr',
          idOf(row),
          ...row.content.content.map((cell, x) => {
            const align = columns[x]?.attrs['align'] as string | undefined;
            const header = (headerRow === true && y === 0) || (headerColumn === true && x === 0);
            const dom = document.createElement(header ? 'th' : 'td');
            for (const [name, value] of Object.entries(idOf(cell))) dom.setAttribute(name, value);
            if (align) dom.style.textAlign = align;
            return made.serializeFragment(cell.content, {}, dom);
          }),
        ]);
        return [
          'table',
          { ...idOf(table), [HEADER_ROW]: String(headerRow === true), [HEADER_COLUMN]: String(headerColumn === true) },
          ['colgroup', ...columns.map(column => nodes['tableColumn']!(column))],
          ['tbody', ...rows],
        ];
      },
    },
    marks,
  );
  serializers.set(schema, made);
  return made;
}

const serializers = new WeakMap<Schema, DOMSerializer>();
