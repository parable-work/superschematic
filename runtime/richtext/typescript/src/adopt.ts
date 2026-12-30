// Another editor's document as one a RichText field takes (#1348): the JSON
// of a Tiptap or ProseMirror editor, and the draft loro-prosemirror keeps.
// Each such editor has a schema of its own, so nothing here refuses: a name
// is read in either spelling, what a document has no block for gives what it
// holds, and what no rule takes is left out. The text always stays. It needs
// no DOM, no editor and, but for its types, no Loro, so a script that moves
// a table's rows may run it anywhere.
//
// The nodes are read in one pass and put in place in a second (`Placing`),
// which holds the document to its bounds: 32 blocks deep, 20000 nodes, and
// an id only once.

import type { LoroMap } from 'loro-crdt';

import {
  BlockRules,
  atomRules,
  codePoints,
  isSafeUrl,
  markRules,
  record,
  sameJson,
  takeRequired,
  type AttrRule,
  type RichTextDocument,
  type RichTextMark,
  type RichTextNode,
  type RichTextSpec,
} from './spec.js';

/** A field's own blocks: the value of `x-rich-text`, or the JSON Schema that holds it. */
export type AdoptSpec = RichTextSpec | { readonly 'x-rich-text'?: RichTextSpec };

const MAX_DEPTH = 32;
const MAX_NODES = 20000;
const MAX_COLUMNS = 64;
/** How deep the other editor's nodes are read one by one. What is deeper is read as text. */
const MAX_READ = 200;

// The other names of a node and of a mark, in small letters with no _ or -,
// so `bullet_list` and `bulletList` are one name.
const NODES = names({
  paragraph: ['paragraph', 'detailssummary'],
  heading: ['heading'],
  codeBlock: ['codeblock', 'fence'],
  blockquote: ['blockquote', 'quote'],
  callout: ['callout'],
  toggle: ['toggle', 'details'],
  bulletList: ['bulletlist', 'unorderedlist'],
  orderedList: ['orderedlist', 'numberedlist'],
  taskList: ['tasklist', 'todolist', 'checklist'],
  listItem: ['listitem'],
  taskItem: ['taskitem', 'todoitem', 'checklistitem'],
  horizontalRule: ['horizontalrule', 'hr', 'divider'],
  image: ['image', 'img'],
  file: ['file'],
  table: ['table'],
  tableColumn: ['tablecolumn'],
  tableRow: ['tablerow'],
  tableCell: ['tablecell'],
  tableHeader: ['tableheader', 'tableheadercell'],
  columns: ['columns', 'columnlist'],
  column: ['column'],
  text: ['text'],
  hardBreak: ['hardbreak', 'br', 'linebreak'],
  mention: ['mention'],
  emoji: ['emoji'],
});
const MARKS = names({
  bold: ['bold', 'strong', 'b'],
  italic: ['italic', 'em', 'i', 'emphasis'],
  underline: ['underline', 'u'],
  strike: ['strike', 'strikethrough', 's', 'del'],
  code: ['code', 'inlinecode'],
  link: ['link', 'a'],
  rowLink: ['rowlink'],
  comment: ['comment'],
});

const MARK_ORDER = [...new Set(MARKS.values())];

function names(spellings: Record<string, readonly string[]>): ReadonlyMap<string, string> {
  return new Map(Object.entries(spellings).flatMap(([name, all]) => all.map(one => [one, name] as const)));
}

const spelled = (name: string): string => name.toLowerCase().replace(/[_-]/g, '');

const INLINE: ReadonlySet<string> = new Set(['text', 'hardBreak', 'mention', 'emoji']);
/** The attributes that hold words a reader saw: of a node that holds others, and of one that holds nothing. */
const TITLES = ['title', 'label', 'summary', 'caption'] as const;
const WORDS = ['text', 'label', 'alt', 'title', 'caption', 'latex', 'value', 'name'] as const;
const ADDRESSES = ['href', 'src', 'url'] as const;

const whole =
  (least: number, most: number) =>
  (value: unknown): boolean =>
    typeof value === 'number' && Number.isInteger(value) && value >= least && value <= most;

// What a table's columns and a column of a page take. The spec of the other
// blocks is spec.ts's.
const WIDTH: AttrRule = { accepts: whole(1, 100) };
const COLUMN_WIDTH: AttrRule = { accepts: whole(1, 10000) };
const ALIGN: AttrRule = { accepts: value => value === 'left' || value === 'center' || value === 'right' };
const FLAG: AttrRule = { accepts: value => typeof value === 'boolean' };

type Attrs = Record<string, unknown>;

/** A node of the other editor, read as far as every use of it needs. */
interface Read {
  /** The document's name for it, or undefined for one it has none for. */
  readonly name: string | undefined;
  /** The field's own block of exactly this name. */
  readonly custom: boolean;
  readonly type: string;
  readonly attrs: Attrs;
  readonly marks: readonly RichTextMark[];
  readonly content: readonly unknown[];
  readonly text: string;
}

/** What a node becomes: inline content, a block, or an item that has no list yet. */
type Piece = { readonly inline: RichTextNode } | { readonly block: RichTextNode } | { readonly item: Item };

interface Item {
  readonly task: boolean;
  readonly attrs: Attrs;
  readonly content: RichTextNode[];
}

interface Cell {
  readonly header: boolean;
  readonly attrs: Attrs;
  readonly content: RichTextNode[];
}

/**
 * Makes a document of the JSON of a Tiptap or ProseMirror editor, one that
 * `checkRichText` finds nothing wrong with for the field's `spec`. It never
 * fails, and no text is lost.
 *
 * - Names are read in either spelling: `bulletList` and `bullet_list`,
 *   `bold` and `strong`, `table`, `tableHeader` and `table_header`.
 * - A node the document has no block for gives what it holds. One that holds
 *   nothing gives the words of its label, title or value, as a link when it
 *   has an address.
 * - A mark and an attribute the document does not take are left out: a
 *   color, the alignment of a paragraph, a link to an address that is not
 *   http, https, mailto or a path.
 * - An image stands between paragraphs. One whose address a document cannot
 *   hold, such as `data:`, leaves its alt text.
 * - A list holds items alone, and a table as many cells in each row as it
 *   has columns: `colspan` and `rowspan` are filled out with empty cells,
 *   and the blocks in a cell become its lines.
 * - A mention without a `table` and a `key` is the text it showed.
 */
export function fromProseMirror(json: unknown, spec?: AdoptSpec | null): RichTextDocument {
  const adopting = new Adopting(new BlockRules(blocksOf(spec)));
  const root = record(json);
  const isDoc = root?.['type'] === 'doc';
  const nodes = Array.isArray(json) ? json : isDoc ? children(root) : json === null || json === undefined ? [] : [json];
  const content = new Placing().document(adopting.blocks(nodes, 0));
  const version = isDoc && record(root['attrs'])?.['version'] === 1;
  return { type: 'doc', ...(version ? { attrs: { version: 1 } } : {}), content };
}

/**
 * Makes a document of a draft `loro-prosemirror` keeps, as `fromProseMirror`
 * does of an editor's JSON. `map` is the draft's root, `doc.getMap('doc')`
 * unless the editor named another container. Each node there is a map of
 * `nodeName`, `attributes` and `children`, and each run of text a LoroText
 * whose marks are its attributes.
 */
export function fromLoroProseMirror(map: LoroMap, spec?: AdoptSpec | null): RichTextDocument {
  return fromProseMirror(loroNode(map), spec);
}

/** What loro-crdt's containers have, by shape: a page may hold two copies of the package, whose classes differ. */
interface Container {
  readonly get?: (key: string) => unknown;
  readonly toArray?: () => unknown[];
  readonly toDelta?: () => readonly { readonly insert?: unknown; readonly attributes?: Readonly<Record<string, unknown>> }[];
  readonly toJSON?: () => unknown;
}

const container = (value: unknown): Container => (typeof value === 'object' && value !== null ? (value as Container) : {});

function loroNode(value: unknown): unknown {
  const node = container(value);
  if (typeof node.toDelta === 'function') {
    return node.toDelta().map(run => ({
      type: 'text',
      text: run.insert,
      marks: Object.entries(run.attributes ?? {}).flatMap(([type, attrs]) =>
        // A mark that was taken off is null, one with no attributes {} or true.
        attrs === null || attrs === undefined || attrs === false ? [] : [{ type, attrs: record(attrs) ?? {} }],
      ),
    }));
  }
  if (typeof node.get !== 'function') return value;
  const attributes = container(node.get('attributes'));
  const list = container(node.get('children'));
  return {
    type: node.get('nodeName'),
    attrs: typeof attributes.toJSON === 'function' ? attributes.toJSON() : undefined,
    content: typeof list.toArray === 'function' ? list.toArray().flatMap(loroNode) : [],
  };
}

function blocksOf(spec: AdoptSpec | null | undefined): RichTextSpec | undefined {
  if (spec === null || spec === undefined) return undefined;
  return 'x-rich-text' in spec ? spec['x-rich-text'] : (spec as RichTextSpec);
}

/** Text a database can hold: no NUL, and no half of a surrogate pair. */
const storable = (text: string): string => text.replace(/\0/g, '').replace(/[\ud800-\udfff]/gu, '\ufffd');

/** An attribute's value with its texts storable; undefined for what no block takes, an object or an infinity. */
function plain(value: unknown): unknown {
  if (typeof value === 'string') return storable(value);
  if (typeof value === 'number') return Number.isFinite(value) ? value : undefined;
  if (typeof value === 'boolean') return value;
  if (!Array.isArray(value)) return undefined;
  const items = value.map(plain);
  return items.includes(undefined) ? undefined : items;
}

const children = (node: Attrs | undefined): readonly unknown[] => (Array.isArray(node?.['content']) ? node['content'] : []);

const words = (value: unknown): string => (typeof value === 'string' || typeof value === 'number' ? storable(String(value)) : '');

/** The start of a text, as long as a document's rule for it allows. */
const cut = (value: string, most: number): string => (codePoints(value) <= most ? value : [...value].slice(0, most).join(''));

/** An address a document may hold. */
const address = (value: unknown, use: 'href' | 'src'): string | undefined => {
  const url = plain(value);
  return isSafeUrl(url, use) ? url : undefined;
};

const text = (content: string, marks: readonly RichTextMark[] = []): RichTextNode[] =>
  content === '' ? [] : [{ type: 'text', text: content, ...(marks.length > 0 ? { marks } : {}) }];

const node = (type: string, attrs: Attrs, content: readonly RichTextNode[] = []): RichTextNode => ({
  type,
  ...(Object.keys(attrs).length > 0 ? { attrs } : {}),
  ...(content.length > 0 ? { content } : {}),
});

/** Reads the other editor's nodes. */
class Adopting {
  constructor(private readonly rules: BlockRules) {}

  /** What stands where a document holds blocks: each run of text a paragraph, each run of items a list. */
  blocks(nodes: readonly unknown[], depth: number): RichTextNode[] {
    return this.placed(this.pieces(nodes, false, depth));
  }

  private placed(pieces: readonly Piece[]): RichTextNode[] {
    const out: RichTextNode[] = [];
    for (let i = 0; i < pieces.length; ) {
      const piece = pieces[i]!;
      if ('block' in piece) {
        out.push(piece.block);
        i++;
      } else if ('inline' in piece) {
        const [run, end] = runOf(pieces, i, one => ('inline' in one ? one.inline : undefined));
        if (run.some(shows)) out.push(node('paragraph', {}, joined(run)));
        i = end;
      } else {
        const [run, end] = runOf(pieces, i, one => ('item' in one ? one.item : undefined));
        add(out, lists('bulletList', {}, run));
        i = end;
      }
    }
    return out;
  }

  /** What each node becomes. Among words, a node with no block of its own is words too. */
  private pieces(nodes: readonly unknown[], among: boolean, depth: number): Piece[] {
    if (depth > MAX_READ) return text(deepText(nodes)).map(inline => ({ inline }));
    const inText = among || nodes.some(one => isInline(this.read(one)));
    const out: Piece[] = [];
    for (const one of nodes) for (const piece of this.piecesOf(this.read(one), inText, depth)) out.push(piece);
    return out;
  }

  private read(value: unknown): Read {
    const given = typeof value === 'string' ? { type: 'text', text: value } : (record(value) ?? {});
    const type = typeof given['type'] === 'string' ? given['type'] : '';
    const custom = this.rules.get(type)?.custom !== undefined;
    const own = words(given['text']);
    // Text with no type, or with one of another editor's, is text.
    const name = custom ? type : (NODES.get(spelled(type)) ?? (own !== '' ? 'text' : undefined));
    return {
      type,
      custom,
      name,
      attrs: record(given['attrs']) ?? {},
      marks: marksOf(given['marks']),
      content: own !== '' && name !== 'text' ? [own, ...children(given)] : children(given),
      text: own,
    };
  }

  private piecesOf(read: Read, inText: boolean, depth: number): Piece[] {
    const { name, attrs, marks, content } = read;
    const inner = depth + 1;
    const inline = (nodes: readonly RichTextNode[]): Piece[] => nodes.map(one => ({ inline: one }));
    const blocks = (nodes: readonly RichTextNode[]): Piece[] => nodes.map(block => ({ block }));
    const below = (): RichTextNode[] => this.blocks(content, inner);
    if (read.custom) {
      const taken = this.take(read.type, attrs);
      if (taken === undefined) return this.unknown(read, inText, inner);
      const holds = this.rules.get(read.type)?.content === 'blocks';
      return blocks(holds ? [node(read.type, taken, below())] : [node(read.type, taken), ...below()]);
    }
    switch (name) {
      case 'text':
        return [...inline(text(read.text, marks)), ...this.pieces(content, true, inner)];
      case 'hardBreak':
        return [...inline([{ type: 'hardBreak', ...(marks.length > 0 ? { marks } : {}) }]), ...this.pieces(content, true, inner)];
      case 'mention': {
        const row = takeRequired(atomRules('mention')!, plainAttrs(attrs));
        const shown = words(attrs['label']) || words(attrs['id']);
        const sign = words(attrs['mentionSuggestionChar']) || '@';
        const own =
          row === undefined
            ? text(shown === '' || shown.startsWith(sign) ? shown : sign + shown, marks)
            : [{ type: 'mention', attrs: row, ...(marks.length > 0 ? { marks } : {}) }];
        return [...inline(own), ...this.pieces(content, true, inner)];
      }
      case 'emoji': {
        const shown = words(attrs['emoji']) || (words(attrs['name']) && `:${words(attrs['name'])}:`);
        return [...inline(text(shown, marks)), ...this.pieces(content, true, inner)];
      }
      case 'paragraph':
      case 'heading':
        return blocks(this.textBlock(name, this.take(name, attrs) ?? {}, this.pieces(content, true, inner)));
      case 'codeBlock': {
        const code = linesOf(this.placed(this.pieces(content, false, inner))).flatMap(one => {
          const comments = (one.marks ?? []).filter(mark => mark.type === 'comment');
          return text(one.type === 'hardBreak' ? '\n' : (one.text ?? shownAs(one)), comments);
        });
        return blocks([node(name, this.take(name, attrs) ?? {}, joined(code))]);
      }
      case 'blockquote':
      case 'callout':
      case 'toggle':
        return blocks([node(name, this.take(name, attrs) ?? {}, below())]);
      case 'bulletList':
      case 'orderedList':
      case 'taskList':
        return blocks(lists(name, this.take(name, attrs) ?? {}, this.items(content, name === 'taskList', inner)));
      case 'listItem':
      case 'taskItem':
        return [{ item: this.item(read, inner) }];
      case 'horizontalRule':
        return blocks([node(name, this.take(name, attrs) ?? {}), ...below()]);
      case 'image':
      case 'file': {
        const taken = this.take(name, attrs);
        if (taken === undefined) return this.unknown(read, inText, inner);
        return blocks([node(name, taken), ...below()]);
      }
      case 'table':
        return blocks(this.table(read, inner));
      case 'columns':
        return blocks([node('columns', idOf(attrs), this.columns(content, inner))]);
      default:
        // Also a part of a table with no table, and a column with no
        // columns: they hold what a document may.
        return this.unknown(read, inText, inner);
    }
  }

  /** A node the document has no place for: what it holds, and what a reader saw of it. */
  private unknown(read: Read, inText: boolean, depth: number): Piece[] {
    const { attrs, content, marks } = read;
    const said = (content.length > 0 ? TITLES : WORDS).map(name => words(attrs[name])).find(one => one.trim() !== '') ?? '';
    const href = content.length > 0 ? undefined : ADDRESSES.map(name => address(attrs[name], 'href')).find(one => one !== undefined);
    const linked = href === undefined || marks.some(mark => mark.type === 'link') ? marks : ordered([...marks, { type: 'link', attrs: { href } }]);
    const own = text(said || (href ?? ''), linked);
    if (inText) return [...own.map(inline => ({ inline })), ...this.pieces(content, true, depth)];
    const blocks = [...(own.length > 0 ? [node('paragraph', {}, own)] : []), ...this.blocks(content, depth)];
    return blocks.map(block => ({ block }));
  }

  /**
   * A block's attributes by the document's rules, and undefined when one it
   * cannot do without is missing. What the other editor calls by another
   * name is read by that name too.
   */
  private take(type: string, given: Attrs): Attrs | undefined {
    const attrs = plainAttrs(given);
    const out: Attrs = idOf(attrs);
    switch (type) {
      case 'heading': {
        const level = Number(attrs['level']);
        if (Number.isInteger(level)) out['level'] = Math.min(Math.max(level, 1), 6);
        return out;
      }
      case 'image': {
        const src = address(attrs['src'], 'src');
        if (src !== undefined) out['src'] = src;
        else if (this.accepts(type, 'attachment', attrs['attachment'])) out['attachment'] = attrs['attachment'];
        else return undefined;
        for (const name of ['alt', 'title']) if (typeof attrs[name] === 'string') out[name] = cut(attrs[name], 1000);
        return out;
      }
      case 'file':
        if (!this.accepts(type, 'attachment', attrs['attachment'])) return undefined;
        if (typeof attrs['name'] === 'string') attrs['name'] = cut(attrs['name'], 255);
        break;
      case 'orderedList':
        attrs['start'] ??= attrs['order'];
        break;
      case 'codeBlock':
        attrs['language'] ??= words(attrs['params']).trim().split(/\s/)[0] || undefined;
        break;
    }
    for (const [name, rule] of Object.entries(this.rules.get(type)?.attrs ?? {})) {
      const value = attrs[name];
      if (value !== undefined && rule.accepts(value)) out[name] = value;
      else if (rule.required && rule.default !== undefined) out[name] = rule.default;
      else if (rule.required) return undefined;
    }
    return out;
  }

  private accepts(type: string, name: string, value: unknown): boolean {
    return value !== undefined && (this.rules.get(type)?.attrs[name]?.accepts(value) ?? false);
  }

  /** A paragraph or a heading, in as many parts as the blocks in it, an image say, cut it into. */
  private textBlock(type: string, attrs: Attrs, pieces: readonly Piece[]): RichTextNode[] {
    if (pieces.every(piece => 'inline' in piece)) return [node(type, attrs, joined(pieces.map(piece => piece.inline)))];
    const { id: _, ...rest } = attrs;
    const inside = new Set(pieces.map(piece => ('block' in piece ? piece.block : undefined)));
    const out: RichTextNode[] = [];
    let first = true;
    for (const block of this.placed(pieces)) {
      // What is no block that was there is a run of words, or a list.
      if (block.type !== 'paragraph' || inside.has(block)) out.push(block);
      else if ((block.content ?? []).some(one => one.type !== 'hardBreak' && (one.type !== 'text' || one.text!.trim() !== ''))) {
        out.push(node(type, first ? attrs : rest, block.content));
        first = false;
      }
    }
    return out;
  }

  private item(read: Read, depth: number): Item {
    const { attrs } = read;
    const checked = [attrs['checked'], attrs['done']].find(value => typeof value === 'boolean');
    return {
      task: read.name === 'taskItem' || checked !== undefined,
      attrs: { ...idOf(attrs), ...(checked !== undefined ? { checked } : {}) },
      content: this.blocks(read.content, depth),
    };
  }

  /**
   * A list's items. A list right in a list, which some editors write for a
   * nested one, goes into the item before it; anything else that is no item
   * is an item of its own.
   */
  private items(nodes: readonly unknown[], task: boolean, depth: number): Item[] {
    if (depth > MAX_READ) return [{ task, attrs: {}, content: this.blocks(nodes, depth) }];
    const out: Item[] = [];
    let loose: unknown[] = [];
    const flush = (): void => {
      const content = loose.length > 0 ? this.blocks(loose, depth) : [];
      if (content.length > 0) out.push({ task, attrs: {}, content });
      loose = [];
    };
    for (const one of nodes) {
      const read = this.read(one);
      if (isInline(read)) {
        loose.push(one);
        continue;
      }
      flush();
      if (read.name === 'listItem' || read.name === 'taskItem') {
        out.push(this.item(read, depth));
      } else if (read.name === undefined && read.content.some(inner => ['listItem', 'taskItem'].includes(this.read(inner).name ?? ''))) {
        for (const item of this.items(read.content, task, depth + 1)) out.push(item);
      } else {
        const content = this.blocks([one], depth);
        const before = out[out.length - 1];
        if (before !== undefined && (read.name === 'bulletList' || read.name === 'orderedList' || read.name === 'taskList')) add(before.content, content);
        else if (content.length > 0) out.push({ task, attrs: {}, content });
      }
    }
    flush();
    return out;
  }

  private columns(nodes: readonly unknown[], depth: number): RichTextNode[] {
    const out: RichTextNode[] = [];
    let others: unknown[] = [];
    const flush = (): void => {
      const content = others.length > 0 ? this.blocks(others, depth) : [];
      if (content.length > 0) out.push(node('column', {}, content));
      others = [];
    };
    for (const one of nodes) {
      const read = this.read(one);
      if (read.name !== 'column') {
        others.push(one);
        continue;
      }
      flush();
      const width = read.attrs['width'];
      out.push(node('column', { ...idOf(read.attrs), ...(WIDTH.accepts(width) ? { width } : {}) }, this.blocks(read.content, depth + 1)));
    }
    flush();
    return out;
  }

  /** A table, after the blocks that stood in it and are no part of it, a caption say. */
  private table(read: Read, depth: number): RichTextNode[] {
    const strays: RichTextNode[] = [];
    const columns: Attrs[] = [];
    const rows: { attrs: Attrs; cells: Cell[] }[] = [];
    const cellOf = (one: Read): Cell => ({
      header: one.name === 'tableHeader',
      attrs: one.attrs,
      content: linesOf(this.blocks(one.content, depth + 2)),
    });
    const collect = (nodes: readonly unknown[], level: number): void => {
      let loose: { attrs: Attrs; cells: Cell[] } | undefined;
      for (const one of nodes) {
        const part = this.read(one);
        if (part.name === 'tableCell' || part.name === 'tableHeader') {
          if (loose === undefined) rows.push((loose = { attrs: {}, cells: [] }));
          loose.cells.push(cellOf(part));
          continue;
        }
        loose = undefined;
        if (part.name === 'tableRow') {
          const cells = part.content.map(inner => {
            const cell = this.read(inner);
            const isCell = cell.name === 'tableCell' || cell.name === 'tableHeader';
            return isCell ? cellOf(cell) : { header: false, attrs: {}, content: linesOf(this.blocks([inner], depth + 2)) };
          });
          rows.push({ attrs: part.attrs, cells });
        } else if (part.name === 'tableColumn') {
          columns.push(part.attrs);
          add(strays, this.blocks(part.content, depth));
        } else if (part.name === undefined && part.content.length > 0 && level < 8) {
          // What HTML calls thead and tbody.
          collect(part.content, level + 1);
        } else {
          add(strays, this.blocks([one], depth));
        }
      }
    };
    collect(read.content, 0);

    const { grid, header } = gridOf(rows.map(row => row.cells));
    const width = Math.min(
      grid.reduce((most, row) => Math.max(most, row.length), Math.max(1, columns.length)),
      MAX_COLUMNS,
    );
    if (rows.length * (width + 1) > MAX_NODES) {
      for (const row of rows) for (const cell of row.cells) if (cell.content.some(shows)) strays.push(node('paragraph', {}, joined(cell.content)));
      return strays;
    }
    const attrs = idOf(read.attrs);
    for (const [name, found] of [
      ['headerRow', header.row],
      ['headerColumn', header.column],
    ] as const) {
      const given = read.attrs[name];
      if (FLAG.accepts(given)) attrs[name] = given;
      else if (found) attrs[name] = true;
    }
    if (rows.length === 0) return [...strays, node('table', attrs)];
    const content = [
      ...Array.from({ length: width }, (_, i) => node('tableColumn', columnAttrs(columns[i] ?? {}, grid.map(row => row[i])))),
      ...grid.map((row, r) =>
        node(
          'tableRow',
          idOf(rows[r]!.attrs),
          Array.from({ length: width }, (_, i) => {
            const cell = row[i];
            return cell?.starts ? node('tableCell', idOf(cell.of.attrs), joined(cell.of.content)) : node('tableCell', {});
          }),
        ),
      ),
    ];
    return [...strays, node('table', attrs, content)];
  }
}

function isInline(read: Read): boolean {
  return !read.custom && read.name !== undefined && INLINE.has(read.name);
}

/** The members of a run of pieces of one kind from `start`, and where it ends. */
function runOf<T>(pieces: readonly Piece[], start: number, of: (piece: Piece) => T | undefined): [T[], number] {
  const run: T[] = [];
  let i = start;
  for (; i < pieces.length; i++) {
    const one = of(pieces[i]!);
    if (one === undefined) break;
    run.push(one);
  }
  return [run, i];
}

const plainAttrs = (attrs: Attrs): Attrs => Object.fromEntries(Object.entries(attrs).map(([name, value]) => [name, plain(value)]));

/** A block's id, when it is one a document may hold. */
function idOf(attrs: Attrs): Attrs {
  const id = plain(attrs['id']);
  return typeof id === 'string' && id !== '' && codePoints(id) <= 64 ? { id } : {};
}

/** Marks in the order the server writes them. A draft has them in none. */
function ordered(marks: RichTextMark[]): RichTextMark[] {
  return marks.sort((a, b) => MARK_ORDER.indexOf(a.type) - MARK_ORDER.indexOf(b.type));
}

/** The marks a document takes, each once; a text may be under several comments. */
function marksOf(given: unknown): RichTextMark[] {
  const out: RichTextMark[] = [];
  const seen = new Set<string>();
  for (const one of Array.isArray(given) ? given : []) {
    const mark = typeof one === 'string' ? { type: one } : (record(one) ?? {});
    const type = typeof mark['type'] === 'string' ? MARKS.get(spelled(mark['type'])) : undefined;
    if (type === undefined) continue;
    const attrs = plainAttrs(record(mark['attrs']) ?? {});
    if (type === 'link') attrs['href'] = address(attrs['href'], 'href');
    const taken = takeRequired(markRules(type)!, attrs);
    const key = type === 'comment' ? `comment:${taken?.['thread']}` : type;
    if (taken === undefined || seen.has(key)) continue;
    seen.add(key);
    out.push({ type, ...(Object.keys(taken).length > 0 ? { attrs: taken } : {}) });
  }
  return ordered(out);
}

/** `push` of many: a call takes only so many arguments. */
function add<T>(to: T[], items: readonly T[]): void {
  for (const item of items) to.push(item);
}

const shows = (inline: RichTextNode): boolean => inline.type !== 'text' || inline.text !== '';

/** Inline content with texts of the same marks joined, as an editor writes it. */
function joined(content: readonly RichTextNode[]): RichTextNode[] {
  const out: RichTextNode[] = [];
  for (const one of content) {
    const last = out[out.length - 1];
    if (one.type === 'text' && last?.type === 'text' && sameJson(one.marks ?? [], last.marks ?? [])) {
      out[out.length - 1] = { ...last, text: last.text! + one.text! };
    } else out.push(one);
  }
  return out;
}

/** What a reader saw of an inline atom, where only text may stand. */
const shownAs = (inline: RichTextNode): string => (inline.type === 'mention' ? `@${String(inline.attrs?.['key'])}` : '');

/** Items as a list of `type`. Items with a box in a list of points are a task list, cut out where they stand. */
function lists(type: string, attrs: Attrs, items: readonly Item[]): RichTextNode[] {
  if (items.length === 0) return [node(type, attrs)];
  const { id: _, ...rest } = attrs;
  const out: RichTextNode[] = [];
  for (let i = 0; i < items.length; ) {
    const task = type === 'taskList' || (type === 'bulletList' && items[i]!.task);
    const run: RichTextNode[] = [];
    for (; i < items.length && (type !== 'bulletList' || items[i]!.task === task); i++) {
      const { checked, ...own } = items[i]!.attrs;
      run.push(node(task ? 'taskItem' : 'listItem', task && checked !== undefined ? { ...own, checked } : own, items[i]!.content));
    }
    out.push(node(task ? 'taskList' : type, out.length === 0 ? attrs : rest, run));
  }
  return out;
}

/**
 * Blocks as inline content, a line each, for a cell or a code block. An
 * image is its alt text, or its address, as a link to it.
 */
function linesOf(blocks: readonly RichTextNode[]): RichTextNode[] {
  const out: RichTextNode[] = [];
  const line = (content: readonly RichTextNode[]): void => {
    if (content.length === 0) return;
    if (out.length > 0) out.push({ type: 'hardBreak' });
    for (const one of content) out.push(one);
  };
  const walk = (block: RichTextNode): void => {
    const attrs = block.attrs ?? {};
    switch (block.type) {
      case 'paragraph':
      case 'heading':
      case 'tableCell':
        return line(block.content ?? []);
      case 'codeBlock': {
        const code = (block.content ?? []).flatMap(one =>
          one.text!.split('\n').flatMap((part, i) => [...(i > 0 ? [{ type: 'hardBreak' }] : []), ...text(part, [{ type: 'code' }, ...(one.marks ?? [])])]),
        );
        return line(code);
      }
      default: {
        const said = (block.content !== undefined ? TITLES : WORDS).map(name => words(attrs[name])).find(one => one !== '') ?? '';
        const href = address(attrs['src'], 'href');
        line(text(said || (href ?? ''), href === undefined ? [] : [{ type: 'link', attrs: { href } }]));
        return block.content?.forEach(walk);
      }
    }
  };
  blocks.forEach(walk);
  return out;
}

/** What stands at each place of a table: a cell where it starts, and a place it spans. */
interface Place {
  readonly of: Cell;
  readonly starts: boolean;
  /** Which of the columns it spans this one is. */
  readonly column: number;
}

/** The rows of cells with every spanned place filled, and the headers the cells make. */
function gridOf(rows: readonly (readonly Cell[])[]): { grid: (Place | undefined)[][]; header: { row: boolean; column: boolean } } {
  const grid: (Place | undefined)[][] = rows.map(() => []);
  const span = (value: unknown, most: number): number => Math.min(Math.max(whole(1, Number.MAX_SAFE_INTEGER)(value) ? (value as number) : 1, 1), most);
  rows.forEach((cells, r) => {
    const row = grid[r]!;
    let i = 0;
    for (const cell of cells) {
      while (row[i] !== undefined) i++;
      if (i >= MAX_COLUMNS) {
        // A table has 64 columns at most. What is past them is in the last.
        const into = row[MAX_COLUMNS - 1]!.of.content;
        if (into.length > 0 && cell.content.length > 0) into.push({ type: 'hardBreak' });
        add(into, cell.content);
        continue;
      }
      const down = span(cell.attrs['rowspan'], rows.length - r);
      const across = span(cell.attrs['colspan'], MAX_COLUMNS - i);
      for (let c = 0; c < across && row[i + c] === undefined; c++) {
        for (let d = 0; d < down; d++) grid[r + d]![i + c] = { of: cell, starts: c === 0 && d === 0, column: c };
      }
    }
  });
  const isHeader = (places: readonly (Place | undefined)[]): boolean => places.length > 0 && places.every(place => place?.of.header);
  const row = isHeader(grid[0] ?? []);
  return { grid, header: { row, column: isHeader(grid.map(places => places[0])) && !(row && grid.length === 1) } };
}

/** A column's alignment, when its cells agree on one, and the first width one has. */
function columnAttrs(given: Attrs, places: readonly (Place | undefined)[]): Attrs {
  const out = idOf(given);
  const cells = places.filter(place => place !== undefined);
  const aligns = new Set(cells.map(({ of }) => of.attrs['align'] ?? of.attrs['textAlign'] ?? undefined));
  const align = ALIGN.accepts(given['align']) ? given['align'] : aligns.size === 1 ? [...aligns][0] : undefined;
  if (ALIGN.accepts(align)) out['align'] = align;
  const widths = cells.map(({ of, column }) => (Array.isArray(of.attrs['colwidth']) ? of.attrs['colwidth'][column] : undefined));
  const width = [given['width'], ...widths].map(value => (typeof value === 'number' ? Math.round(value) : value)).find(COLUMN_WIDTH.accepts);
  if (width !== undefined) out['width'] = width;
  return out;
}

/** The text of nodes too deep to read one by one, with a line for each node that holds text. */
function deepText(nodes: readonly unknown[]): string {
  let out = '';
  const waiting = [...nodes].reverse();
  while (waiting.length > 0) {
    const one = waiting.pop();
    const own = typeof one === 'string' ? one : words(record(one)?.['text']);
    if (own !== '') out += storable(own);
    else if (out !== '' && !out.endsWith('\n')) out += '\n';
    const held = children(record(one));
    for (let i = held.length - 1; i >= 0; i--) waiting.push(held[i]);
  }
  return out.replace(/\n$/, '');
}

/** The blocks that hold blocks two levels down: a list's in its items, a page's columns' in each. */
const HOLDS_ITEMS: ReadonlySet<string> = new Set(['bulletList', 'orderedList', 'taskList', 'columns']);

/** Puts blocks in a document, within its bounds. */
class Placing {
  private readonly ids = new Set<string>();

  /**
   * The document's blocks. When there are more nodes than a document may
   * have, the blocks past them are one paragraph of their text.
   */
  document(blocks: readonly RichTextNode[]): RichTextNode[] {
    const placed = blocks.flatMap(block => this.fit(block, 1));
    const counts = placed.map(count);
    if (counts.reduce((sum, nodes) => sum + nodes, 0) <= MAX_NODES) return placed;
    let keep = 0;
    // Two nodes are kept for the paragraph and its text.
    for (let left = MAX_NODES - 2; counts[keep]! <= left; keep++) left -= counts[keep]!;
    const said = linesOf(placed.slice(keep))
      .map(one => (one.type === 'hardBreak' ? '\n' : (one.text ?? shownAs(one))))
      .join('');
    return [...placed.slice(0, keep), ...(said === '' ? [] : [node('paragraph', {}, text(said))])];
  }

  /** A block at a depth, or what it holds when that would be too deep in it. */
  private fit(block: RichTextNode, depth: number): RichTextNode[] {
    const { content } = block;
    if (content === undefined || content.every(one => one.type === 'text' || atomRules(one.type) !== undefined)) return [this.named(block)];
    const isTable = block.type === 'table';
    const deep = isTable || HOLDS_ITEMS.has(block.type) ? 2 : 1;
    if (depth + deep > MAX_DEPTH) {
      if (isTable) return this.fit(node('paragraph', {}, linesOf([block])), depth);
      const held = deep === 2 ? content.flatMap(item => item.content ?? []) : content;
      return held.flatMap(one => this.fit(one, depth));
    }
    const own = this.named(block);
    if (deep === 1) return [{ ...own, content: content.flatMap(one => this.fit(one, depth + 1)) }];
    const parts = content.map(part => {
      const named = this.named(part);
      if (part.content === undefined) return named;
      return { ...named, content: isTable ? part.content.map(cell => this.named(cell)) : part.content.flatMap(one => this.fit(one, depth + 2)) };
    });
    return [{ ...own, content: parts }];
  }

  /** The block, without its id when another block has it. */
  private named(block: RichTextNode): RichTextNode {
    const id = block.attrs?.['id'];
    if (typeof id !== 'string') return block;
    if (!this.ids.has(id)) {
      this.ids.add(id);
      return block;
    }
    const { id: _, ...attrs } = block.attrs!;
    return node(block.type, attrs, block.content);
  }
}

function count(block: RichTextNode): number {
  let nodes = 1;
  for (const one of block.content ?? []) nodes += count(one);
  return nodes;
}
