// The tree of blocks a draft keeps for a RichText field (#1348), mirrored in
// JavaScript so that reading it costs what changed: the Loro document tells
// of a change by event, the mirror takes it, and only the blocks on the way
// from the change to the root are read again.
//
// Reading never fails and never writes. A block found where it does not
// belong is wrapped or lifted, never dropped, by the rules the core reads
// the same tree by (runtime/engine/testdata/richtext/tree.json holds the
// cases both run).

import { Fragment, type Node as ProseNode, type Schema } from 'prosemirror-model';
import { LoroText, isContainer, type LoroDoc, type LoroEventBatch, type LoroTree, type TreeID } from 'loro-crdt';

import { joinLines } from './grid.js';
import { readText, toContent } from './inline.js';
import { BLOCKS, MOST_COLUMNS, takeAttrs, type BlockRule, type BlockRules } from './spec.js';

const ATTR = 'a:';

/**
 * How deep in the tree a block is still shown inside its parent, the core's
 * number. Below it the blocks of a hostile tree show one after another, so
 * nothing here or in the editor walks as deep as an update can nest them.
 */
const DEEPEST = 64;

/** How many lists and maps deep a value of the draft is read, the core's number. */
const DEEPEST_VALUE = 32;

/** One node of the tree, as the draft holds it. */
export interface TreeBlock {
  readonly id: TreeID;
  parent: TreeBlock | undefined;
  readonly children: TreeBlock[];
  type: unknown;
  gone: boolean;
  /** The attributes as they are stored, under their own names. */
  readonly attrs: Map<string, unknown>;
  /** The column a table's cell is of, by the id of the column's node. */
  column: string | undefined;
  text: LoroText | undefined;
  /** What the block shows, and what its children show with it. Undefined until it is read again. */
  shown: readonly ProseNode[] | undefined;
  /** How deep in the tree it was read, and how many levels it is itself: where it stands matters only near the deepest. */
  depth: number;
  height: number;
  /** A cell as it shows in its row, whatever other cells stand at its place. */
  cell: ProseNode | undefined;
  /** A row's cells by the column they name, and the row as it was drawn for a table's columns. */
  row: RowRead | undefined;
  /** The columns a table shows, the same list while they are the same. Undefined for what shows as no table. */
  columns: readonly string[] | undefined;
}

interface RowRead {
  readonly cells: ReadonlyMap<string, readonly TreeBlock[]>;
  /** The columns the row holds text for, under any name a cell gives. */
  readonly texted: ReadonlySet<string>;
  drawn: { readonly columns: readonly string[]; readonly node: ProseNode; readonly strays: readonly ProseNode[] } | undefined;
}

/** What a block is in the editor: the type, attributes and rule it is shown by. */
export interface Shown {
  readonly type: string;
  readonly rule: BlockRule;
  readonly attrs: Record<string, unknown>;
}

const PARAGRAPH = 'paragraph';

export class BlockTree {
  readonly tree: LoroTree;
  /** The blocks at the top of the document. */
  readonly roots: TreeBlock[] = [];
  private readonly blocks = new Map<TreeID, TreeBlock>();
  private document: ProseNode | undefined;

  constructor(
    readonly doc: LoroDoc,
    readonly field: string,
    readonly rules: BlockRules,
    readonly schema: Schema,
  ) {
    this.tree = doc.getTree(field);
    this.load();
  }

  get(id: string | null | undefined): TreeBlock | undefined {
    return id ? this.blocks.get(id as TreeID) : undefined;
  }

  /** The children of a block, or the roots. */
  childrenOf(block: TreeBlock | undefined): TreeBlock[] {
    return block ? block.children : this.roots;
  }

  /** Reads the whole tree from the Loro document, which happens once. */
  private load(): void {
    interface Shallow {
      readonly id: TreeID;
      readonly children: readonly Shallow[];
    }
    const open: { readonly nodes: readonly Shallow[]; readonly parent: TreeBlock | undefined }[] = [
      { nodes: this.tree.getShallowValue() as unknown as readonly Shallow[], parent: undefined },
    ];
    for (let next = open.pop(); next !== undefined; next = open.pop()) {
      for (const node of next.nodes) {
        const block = this.block(node.id, next.parent);
        this.childrenOf(next.parent).push(block);
        this.readData(block);
        if (node.children.length > 0) open.push({ nodes: node.children, parent: block });
      }
    }
  }

  private readData(block: TreeBlock): void {
    const data = this.tree.getNodeByID(block.id)?.data;
    if (data === undefined) return;
    block.type = data.get('type');
    block.gone = data.get('gone') === true;
    block.column = nameIn(data.get('column'));
    block.attrs.clear();
    for (const key of data.keys()) if (key.startsWith(ATTR)) this.setAttr(block, key, data.get(key));
    const text = data.get('text');
    block.text = text instanceof LoroText ? text : undefined;
  }

  private setAttr(block: TreeBlock, key: string, value: unknown): void {
    const json = jsonOf(value);
    if (json === null || json === undefined) block.attrs.delete(key.slice(ATTR.length));
    else block.attrs.set(key.slice(ATTR.length), json);
  }

  // The mirror's own changes. The writer calls them beside the same change
  // to the Loro tree.

  add(id: TreeID, parent: TreeBlock | undefined, index: number): TreeBlock {
    const block = this.block(id, parent);
    this.childrenOf(parent).splice(index, 0, block);
    this.changed(parent);
    return block;
  }

  private block(id: TreeID, parent: TreeBlock | undefined): TreeBlock {
    const block: TreeBlock = {
      id,
      parent,
      children: [],
      type: undefined,
      gone: false,
      attrs: new Map(),
      column: undefined,
      text: undefined,
      shown: undefined,
      depth: 0,
      height: 1,
      cell: undefined,
      row: undefined,
      columns: undefined,
    };
    this.blocks.set(id, block);
    return block;
  }

  move(block: TreeBlock, parent: TreeBlock | undefined, index: number): void {
    this.detach(block);
    block.parent = parent;
    this.childrenOf(parent).splice(index, 0, block);
    this.changed(parent);
  }

  private detach(block: TreeBlock): void {
    const siblings = this.childrenOf(block.parent);
    const at = siblings.indexOf(block);
    if (at >= 0) siblings.splice(at, 1);
    this.changed(block.parent);
  }

  private drop(block: TreeBlock): void {
    this.detach(block);
    const gone = [block];
    for (let next = gone.pop(); next !== undefined; next = gone.pop()) {
      if (this.blocks.get(next.id) === next) this.blocks.delete(next.id);
      gone.push(...next.children);
    }
  }

  /** A block changed: it and all it stands in are read again. */
  changed(block: TreeBlock | undefined): void {
    this.document = undefined;
    for (let at = block; at !== undefined; at = at.parent) at.shown = at.cell = at.row = undefined;
  }

  /** Takes a change the Loro document tells of. False when none of it is this field's. */
  apply(batch: LoroEventBatch): boolean {
    let any = false;
    const added: TreeBlock[] = [];
    for (const event of batch.events) {
      if (event.path[0] !== this.field) continue;
      if (event.diff.type === 'tree' && event.target === this.tree.id) {
        any = true;
        for (const item of event.diff.diff) {
          const block = this.blocks.get(item.target);
          if (item.action === 'delete') {
            if (block) this.drop(block);
          } else if (item.action === 'move' && block) this.move(block, this.get(item.parent), item.index);
          else {
            if (block) this.drop(block);
            added.push(this.add(item.target, this.get(item.parent), item.index));
          }
        }
        continue;
      }
      const block = this.get(String(event.path[1]));
      if (block === undefined) continue;
      if (event.diff.type === 'map' && event.path.length === 2) {
        any = true;
        for (const [key, value] of Object.entries(event.diff.updated)) {
          if (key === 'type') block.type = value;
          else if (key === 'gone') block.gone = value === true;
          else if (key === 'column') block.column = nameIn(value);
          else if (key === 'text') block.text = value instanceof LoroText ? value : undefined;
          else if (key.startsWith(ATTR)) this.setAttr(block, key, value);
        }
        this.changed(block);
      } else if (event.path.length > 2) {
        any = true;
        this.changed(block);
      }
    }
    for (const block of added) if (this.blocks.get(block.id) === block) this.readData(block);
    return any;
  }

  /** What a block is shown as, whatever the draft says it is. */
  shownAs(block: TreeBlock): Shown {
    const rule = this.rules.get(block.type);
    // Text keeps a row or a column that is gone in its table, as what it is.
    if (rule === undefined || (block.gone && !(rule.isPart && this.inTable(block)))) return { type: PARAGRAPH, rule: this.rules.get(PARAGRAPH)!, attrs: {} };
    return { type: block.type as string, rule, attrs: takeAttrs(rule.attrs, name => block.attrs.get(name)) };
  }

  /** Whether a part of a table stands in a table that is there. */
  private inTable(block: TreeBlock): boolean {
    const table = block.type === 'tableCell' && block.parent?.type === 'tableRow' ? block.parent.parent : block.parent;
    return table !== undefined && !table.gone && table.type === 'table';
  }

  /** The text of a block that is not shown as text, which shows as a paragraph of its own. */
  strayText(block: TreeBlock): boolean {
    return block.text !== undefined && block.text.length > 0;
  }

  /** The document the tree shows. An empty one has no block. */
  read(): ProseNode {
    if (this.document === undefined) {
      const blocks = fit(this.schema, undefined, this.roots.flatMap(root => this.show(root, 1)));
      this.document = this.schema.topNodeType.create(null, Fragment.fromArray(blocks));
    }
    return this.document;
  }

  /** Keeps the editor's own node as what a block shows, so the next read compares equal at a glance. */
  prime(block: TreeBlock, node: ProseNode): void {
    if (block.children.length > 0 || block.depth === 0) return;
    if (node.type.name === 'tableCell') block.cell = node;
    else block.shown = [node];
  }

  private show(block: TreeBlock, depth: number): readonly ProseNode[] {
    const stands = this.stands(block, depth);
    if (block.shown !== undefined && stands) return block.shown;
    block.depth = depth;
    const columns = block.columns;
    block.columns = undefined;
    if (depth > DEEPEST) return (block.shown = this.flat(block));
    if (!block.gone && block.type === 'table' && depth + 2 <= DEEPEST) return (block.shown = this.table(block, columns, depth, stands));
    const kids = block.children.length === 0 ? [] : block.children.flatMap(child => this.show(child, depth + 1));
    block.height = heightOf(block);
    return (block.shown = this.build(block, kids));
  }

  /** Whether what a block was read as at one depth holds at another. */
  private stands(block: TreeBlock, depth: number): boolean {
    return block.depth === depth || (depth + block.height - 1 <= DEEPEST && block.depth + block.height - 1 <= DEEPEST);
  }

  /**
   * A table as a grid: its columns, and a cell of every row for each of
   * them. A row or a column someone deleted stays while a cell of it holds
   * text, so what another person typed in it meanwhile keeps its place.
   * What has no place in the grid shows after the table.
   */
  private table(table: TreeBlock, before: readonly string[] | undefined, depth: number, stands: boolean): ProseNode[] {
    const texted = new Set<string>();
    for (const row of table.children) if (row.type === 'tableRow') for (const column of this.rowOf(row).texted) texted.add(column);
    const columns = table.children.filter(child => child.type === 'tableColumn' && (!child.gone || texted.has(child.id))).slice(0, MOST_COLUMNS);
    const same = before?.length === columns.length && columns.every((column, i) => before[i] === column.id);
    const named = (table.columns = same ? before : columns.map(column => column.id));

    const rows: ProseNode[] = [];
    const strays = this.ownText(table);
    for (const child of table.children) {
      if (child.type === 'tableRow') {
        const drawn = this.drawRow(child, named, depth + 1, stands);
        if (!child.gone || this.rowOf(child).texted.size > 0) rows.push(drawn.node);
        strays.push(...drawn.strays);
      } else if (child.type === 'tableColumn') {
        child.depth = depth + 1;
        strays.push(...this.ownText(child), ...child.children.flatMap(inner => this.show(inner, depth + 2)));
        child.height = heightOf(child);
      } else strays.push(...this.show(child, depth + 1));
    }
    table.height = Math.max(3, heightOf(table));
    const node = this.schema.node(
      'table',
      { ...this.shownAs(table).attrs, id: table.id },
      columns.length === 0 || rows.length === 0
        ? undefined
        : [...columns.map(column => this.schema.node('tableColumn', { ...this.shownAs(column).attrs, id: column.id })), ...rows],
    );
    return [node, ...strays];
  }

  /** A row's cells by their column, read once until one of them changes. */
  private rowOf(row: TreeBlock): RowRead {
    if (row.row !== undefined) return row.row;
    const cells = new Map<string, TreeBlock[]>();
    const texted = new Set<string>();
    for (const cell of row.children) {
      if (cell.type !== 'tableCell') continue;
      const column = cell.column ?? '';
      const here = cells.get(column);
      if (here) here.push(cell);
      else cells.set(column, [cell]);
      if (this.cellOf(cell).content.size > 0) texted.add(column);
    }
    return (row.row = { cells, texted, drawn: undefined });
  }

  /** A cell by itself. */
  private cellOf(cell: TreeBlock): ProseNode {
    return (cell.cell ??= this.schema.node('tableCell', { id: cell.id }, toContent(this.schema, readText(cell.text, false))));
  }

  /** A row for a table's columns, and what of it has no place there. */
  private drawRow(row: TreeBlock, columns: readonly string[], depth: number, stands: boolean): NonNullable<RowRead['drawn']> {
    const read = this.rowOf(row);
    if (read.drawn?.columns === columns && stands) return read.drawn;
    row.depth = depth;
    const cells = columns.map(column => {
      const here = read.cells.get(column);
      // The cell of a row and a column that were added at once. Nobody made
      // it, and it is made when somebody types in it.
      if (here === undefined) return this.schema.node('tableCell');
      const first = this.cellOf(here.find(cell => !cell.gone) ?? here[0]!);
      if (here.length === 1) return first;
      // Two people who typed in such a cell at once made one each.
      const lines = here.map(cell => this.cellOf(cell).content).filter(content => content.size > 0);
      return lines.length === 1 && lines[0] === first.content ? first : first.copy(joinLines(lines, this.schema));
    });
    const strays = this.ownText(row);
    for (const child of row.children) {
      if (child.type !== 'tableCell' || (this.cellOf(child).content.size > 0 && !columns.includes(child.column ?? ''))) strays.push(...this.show(child, depth + 1));
      else {
        child.depth = depth + 1;
        strays.push(...child.children.flatMap(inner => this.show(inner, depth + 2)));
        child.height = heightOf(child);
      }
    }
    row.height = heightOf(row);
    return (read.drawn = { columns, node: this.schema.node('tableRow', { id: row.id }, cells), strays });
  }

  // What the writer asks of a table.

  /** The cells of a row and a column, by the column's id. */
  cellsAt(row: TreeBlock, column: string | undefined): readonly TreeBlock[] {
    return row.children.filter(cell => cell.type === 'tableCell' && cell.column === column);
  }

  /** Whether a cell of a row or a column holds text, which shows it though it is gone. */
  holdsText(line: TreeBlock): boolean {
    if (line.type === 'tableRow') return this.rowOf(line).texted.size > 0;
    return line.parent !== undefined && line.parent.children.some(row => row.type === 'tableRow' && this.rowOf(row).texted.has(line.id));
  }

  /** Whether a table shows text of its own after it, or of its rows and columns, which have none to show. */
  spills(table: TreeBlock): boolean {
    return this.strayText(table) || table.children.some(part => (part.type === 'tableColumn' || part.type === 'tableRow') && this.strayText(part));
  }

  /**
   * The items a parent's list shows by their content, being no items of it,
   * that have a text of their own. It shows as a paragraph that is no block
   * of the tree.
   */
  lifted(parent: TreeBlock | undefined): TreeBlock[] {
    const out: TreeBlock[] = [];
    const open: (readonly [readonly TreeBlock[], string | undefined])[] = [[this.childrenOf(parent), parent && this.shownAs(parent).rule.item]];
    for (let list = open.pop(); list !== undefined; list = open.pop()) {
      const [blocks, item] = list;
      for (const block of blocks) {
        const rule = block.gone ? undefined : this.rules.get(block.type);
        const lifts = rule?.isItem === true && block.type !== item;
        if (!lifts && (rule?.content === 'blocks' || rule?.content === 'items')) continue;
        if (lifts && this.strayText(block)) out.push(block);
        if (block.children.length > 0) open.push([block.children, lifts ? undefined : item]);
      }
    }
    return out;
  }

  /** Whether a block is nowhere in the document: it left, or the table it is in hides it. */
  isAway(block: TreeBlock): boolean {
    return this.isHidden(block) || (block.gone && !this.strayText(block) && !this.isKept(block));
  }

  /** Whether a part that is gone shows in its table all the same: a row or a column for its text, a cell for its place. */
  private isKept(block: TreeBlock): boolean {
    if (this.rules.get(block.type)?.isPart !== true || !this.inTable(block)) return false;
    const row = block.parent!;
    if (block.type !== 'tableCell') return this.holdsText(block);
    if (row.type !== 'tableRow' || (row.gone && !this.holdsText(row)) || !row.parent?.columns?.includes(block.column ?? '')) return false;
    const here = this.cellsAt(row, block.column);
    return (here.find(cell => !cell.gone) ?? here[0]) === block;
  }

  /** Whether a part stands in a table that shows none, for want of a row or of a column. */
  private isHidden(block: TreeBlock): boolean {
    const line = block.type === 'tableCell' ? block.parent : block;
    if (line?.type !== 'tableColumn' && line?.type !== 'tableRow') return false;
    const table = line.parent;
    return table?.type === 'table' && !table.gone && table.shown?.[0]?.type.name === 'table' && table.shown[0].childCount === 0;
  }

  /** A block below the deepest, and all that is in it, one after another. */
  private flat(top: TreeBlock): ProseNode[] {
    const out: ProseNode[] = [];
    const open = [top];
    for (let block = open.pop(); block !== undefined; block = open.pop()) {
      out.push(...this.build(block, []));
      for (let i = block.children.length - 1; i >= 0; i--) open.push(block.children[i]!);
    }
    return out;
  }

  private build(block: TreeBlock, kids: ProseNode[]): ProseNode[] {
    const { type, rule, attrs } = this.shownAs(block);
    // A part of a table outside of one, and a table deleted or too deep,
    // show no more than the text they hold.
    const adrift = block.gone || rule.isPart === true || rule.content === 'table';
    const shown = adrift ? PARAGRAPH : type;
    const node = (content?: Fragment): ProseNode => this.schema.node(shown, { ...(adrift ? {} : attrs), id: block.id }, content);
    if (rule.content === 'text' || adrift) {
      const content = toContent(this.schema, readText(block.text, shown === 'codeBlock'));
      if (adrift && content.size === 0) return kids;
      return [node(content), ...kids];
    }
    kids.unshift(...this.ownText(block));
    if (rule.content === 'none') return [node(), ...kids];
    return [node(Fragment.fromArray(fit(this.schema, rule.item, kids)))];
  }

  /** The text of a block that shows none, as a paragraph that is no block of the tree. */
  private ownText(block: TreeBlock): ProseNode[] {
    if (!this.strayText(block)) return [];
    const content = toContent(this.schema, readText(block.text, false));
    return content.size > 0 ? [this.schema.node(PARAGRAPH, null, content)] : [];
  }
}

/**
 * A value of the draft as JSON, as the core reads it. Bytes, a number JSON
 * has not and a container are no value, and nor is what lies deeper than any
 * attribute goes: an update can nest a value as deep as it has bytes.
 */
function jsonOf(value: unknown, depth = 0): unknown {
  if (typeof value === 'number') return Number.isFinite(value) ? value : null;
  if (typeof value !== 'object' || value === null) return value;
  if (depth === DEEPEST_VALUE || value instanceof Uint8Array || isContainer(value as never)) return null;
  if (Array.isArray(value)) return value.map(one => jsonOf(one, depth + 1));
  return Object.fromEntries(Object.entries(value).map(([name, one]) => [name, jsonOf(one, depth + 1)]));
}

const nameIn = (value: unknown): string | undefined => (typeof value === 'string' ? value : undefined);
const heightOf = (block: TreeBlock): number => 1 + block.children.reduce((most, child) => Math.max(most, child.height), 0);
const ITEMS: readonly string[] = Object.keys(BLOCKS).filter(name => BLOCKS[name]!.isItem);
const isItem = (node: ProseNode): boolean => ITEMS.includes(node.type.name);
const blocksOf = (node: ProseNode): readonly ProseNode[] => node.content.content;

/**
 * Makes blocks fit where they stand: in a list each is an item, wrapped in
 * one when it is not, and anywhere else an item gives way to its content.
 */
function fit(schema: Schema, item: string | undefined, blocks: readonly ProseNode[]): readonly ProseNode[] {
  if (item === undefined) return blocks.some(isItem) ? blocks.flatMap(block => (isItem(block) ? blocksOf(block) : [block])) : blocks;
  if (blocks.every(block => block.type.name === item)) return blocks;
  const wrap = (block: ProseNode): ProseNode => schema.node(item, null, block);
  return blocks.flatMap(block => (block.type.name === item ? [block] : isItem(block) ? blocksOf(block).map(wrap) : [wrap(block)]));
}
