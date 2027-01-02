// A RichText field's document (#1348): its types, the check every write is
// held to, and the plain text and the references read out of it. The Go
// (ir/richtext), Rust (richtext.rs) and Python (richtext.py) runtimes have
// the same, and runtime/schema/testdata/richtext holds the cases all four
// run. This file imports nothing: tsgen copies it into each generated types
// package whose schema has a RichText field.

/**
 * The project's own blocks a field may hold, by the name of the class that
 * declares each: the type of its attributes, and whether it holds blocks.
 */
export type RichTextCustomBlocks = Record<string, { attrs: object; content: 'none' | 'blocks' }>;

/** The attribute every block may carry: its id, unique in the document. */
export interface RichTextBlockId {
  id?: string | null;
}

export interface RichTextBold {
  type: 'bold';
}
export interface RichTextItalic {
  type: 'italic';
}
export interface RichTextUnderline {
  type: 'underline';
}
export interface RichTextStrike {
  type: 'strike';
}
export interface RichTextCode {
  type: 'code';
}
export interface RichTextLink {
  type: 'link';
  attrs: { href: string; title?: string | null };
}
/** A link to a row, shown as the text it marks. */
export interface RichTextRowLink {
  type: 'rowLink';
  attrs: { table: string; key: string };
}
/** The text a comment thread is about. A text may carry several. */
export interface RichTextComment {
  type: 'comment';
  attrs: { thread: string };
}
export type RichTextMark =
  | RichTextBold
  | RichTextItalic
  | RichTextUnderline
  | RichTextStrike
  | RichTextCode
  | RichTextLink
  | RichTextRowLink
  | RichTextComment;

export interface RichTextText {
  type: 'text';
  text: string;
  marks?: RichTextMark[] | null;
}
export interface RichTextHardBreak {
  type: 'hardBreak';
  marks?: RichTextMark[] | null;
}
/** A row named in the text. Its title is read when it is shown. */
export interface RichTextMention {
  type: 'mention';
  attrs: { table: string; key: string };
  marks?: RichTextMark[] | null;
}
export type RichTextInline = RichTextText | RichTextHardBreak | RichTextMention;

export interface RichTextParagraph {
  type: 'paragraph';
  attrs?: RichTextBlockId | null;
  content?: RichTextInline[] | null;
}
export interface RichTextHeading {
  type: 'heading';
  attrs?: (RichTextBlockId & { level?: 1 | 2 | 3 | 4 | 5 | 6 | null }) | null;
  content?: RichTextInline[] | null;
}
export interface RichTextCodeBlock {
  type: 'codeBlock';
  attrs?: (RichTextBlockId & { language?: string | null }) | null;
  /** Text with no marks but comment. */
  content?: RichTextText[] | null;
}
export interface RichTextBlockquote<Blocks extends RichTextCustomBlocks = {}> {
  type: 'blockquote';
  attrs?: RichTextBlockId | null;
  content?: RichTextBlock<Blocks>[] | null;
}
export interface RichTextCallout<Blocks extends RichTextCustomBlocks = {}> {
  type: 'callout';
  attrs?: (RichTextBlockId & { icon?: string | null }) | null;
  content?: RichTextBlock<Blocks>[] | null;
}
/** The first block is what a closed toggle shows. */
export interface RichTextToggle<Blocks extends RichTextCustomBlocks = {}> {
  type: 'toggle';
  attrs?: (RichTextBlockId & { open?: boolean | null }) | null;
  content?: RichTextBlock<Blocks>[] | null;
}
export interface RichTextListItem<Blocks extends RichTextCustomBlocks = {}> {
  type: 'listItem';
  attrs?: RichTextBlockId | null;
  content?: RichTextBlock<Blocks>[] | null;
}
export interface RichTextTaskItem<Blocks extends RichTextCustomBlocks = {}> {
  type: 'taskItem';
  attrs?: (RichTextBlockId & { checked?: boolean | null }) | null;
  content?: RichTextBlock<Blocks>[] | null;
}
export interface RichTextBulletList<Blocks extends RichTextCustomBlocks = {}> {
  type: 'bulletList';
  attrs?: RichTextBlockId | null;
  content?: RichTextListItem<Blocks>[] | null;
}
export interface RichTextOrderedList<Blocks extends RichTextCustomBlocks = {}> {
  type: 'orderedList';
  attrs?: (RichTextBlockId & { start?: number | null }) | null;
  content?: RichTextListItem<Blocks>[] | null;
}
export interface RichTextTaskList<Blocks extends RichTextCustomBlocks = {}> {
  type: 'taskList';
  attrs?: RichTextBlockId | null;
  content?: RichTextTaskItem<Blocks>[] | null;
}
export interface RichTextHorizontalRule {
  type: 'horizontalRule';
  attrs?: RichTextBlockId | null;
}
/** An image by its url or by an attachment's id, exactly one of them. */
export interface RichTextImage {
  type: 'image';
  attrs: RichTextBlockId & { alt?: string | null; title?: string | null } & (
      | { src: string; attachment?: null }
      | { attachment: string; src?: null }
    );
}
export interface RichTextFile {
  type: 'file';
  attrs: RichTextBlockId & { attachment: string; name?: string | null };
}

/** Blocks side by side, each column a list of them. */
export interface RichTextColumns<Blocks extends RichTextCustomBlocks = {}> {
  type: 'columns';
  attrs?: RichTextBlockId | null;
  content?: RichTextColumn<Blocks>[] | null;
}
/** Its width is its share beside the other columns' shares, 1 to 100; an equal one when absent. */
export interface RichTextColumn<Blocks extends RichTextCustomBlocks = {}> {
  type: 'column';
  attrs?: (RichTextBlockId & { width?: number | null }) | null;
  content?: RichTextBlock<Blocks>[] | null;
}
/**
 * A table: its columns, at most 64, and then its rows, or nothing at all.
 * headerRow makes the cells of the first row headers, and headerColumn the
 * first cell of each row; absent is false.
 */
export interface RichTextTable {
  type: 'table';
  attrs?: (RichTextBlockId & { headerRow?: boolean | null; headerColumn?: boolean | null }) | null;
  content?: (RichTextTableColumn | RichTextTableRow)[] | null;
}
/** A column of a table: how its cells are aligned, and its width in pixels, 1 to 10000. */
export interface RichTextTableColumn {
  type: 'tableColumn';
  attrs?: (RichTextBlockId & { align?: 'left' | 'center' | 'right' | null; width?: number | null }) | null;
}
/** A row of a table: a cell for each of the table's columns, in their order. */
export interface RichTextTableRow {
  type: 'tableRow';
  attrs?: RichTextBlockId | null;
  content?: RichTextTableCell[] | null;
}
export interface RichTextTableCell {
  type: 'tableCell';
  attrs?: RichTextBlockId | null;
  content?: RichTextInline[] | null;
}

/** One of the project's own blocks: its class's name, and its fields. */
export type RichTextCustomBlock<Blocks extends RichTextCustomBlocks> = {
  [Name in keyof Blocks & string]: {
    type: Name;
    attrs: Blocks[Name]['attrs'] & RichTextBlockId;
    content?: (Blocks[Name]['content'] extends 'blocks' ? RichTextBlock<Blocks>[] : []) | null;
  };
}[keyof Blocks & string];

export type RichTextBlock<Blocks extends RichTextCustomBlocks = {}> =
  | RichTextParagraph
  | RichTextHeading
  | RichTextCodeBlock
  | RichTextBlockquote<Blocks>
  | RichTextCallout<Blocks>
  | RichTextToggle<Blocks>
  | RichTextBulletList<Blocks>
  | RichTextOrderedList<Blocks>
  | RichTextTaskList<Blocks>
  | RichTextHorizontalRule
  | RichTextImage
  | RichTextFile
  | RichTextColumns<Blocks>
  | RichTextTable
  | RichTextCustomBlock<Blocks>;

/** Any node of a document below its root. */
export type RichTextNode<Blocks extends RichTextCustomBlocks = {}> =
  | RichTextBlock<Blocks>
  | RichTextListItem<Blocks>
  | RichTextTaskItem<Blocks>
  | RichTextColumn<Blocks>
  | RichTextTableColumn
  | RichTextTableRow
  | RichTextTableCell
  | RichTextInline;

/**
 * A document, as ProseMirror writes it in JSON. No document is null; one
 * with no content is an empty one.
 */
export interface RichTextDocument<Blocks extends RichTextCustomBlocks = {}> {
  type: 'doc';
  attrs?: { version?: typeof VERSION | null } | null;
  content?: RichTextBlock<Blocks>[] | null;
}

/** What is wrong with a document, at a JSON Pointer into it. */
export interface RichTextProblem {
  path: string;
  code: RichTextProblemCode;
}

export type RichTextProblemCode =
  | 'not_a_document'
  | 'unknown_version'
  | 'unknown_type'
  | 'wrong_place'
  | 'unknown_attr'
  | 'bad_attr'
  | 'unknown_mark'
  | 'duplicate_mark'
  | 'duplicate_id'
  | 'bad_url'
  | 'bad_table'
  | 'empty_text'
  | 'too_deep'
  | 'too_large';

/**
 * The problems as a refusal of the field lists them, each its path and
 * code. Past the first twenty it says how many are left.
 */
export function richTextMessages(problems: readonly RichTextProblem[]): string[] {
  const messages = problems.slice(0, 20).map(({ path, code }) => (path === '' ? code : `${path}: ${code}`));
  if (problems.length > messages.length) messages.push(`and ${problems.length - messages.length} more`);
  return messages;
}

/** One of a field's own blocks, as the x-rich-text keyword lists it. */
export interface RichTextBlockSpec {
  name: string;
  content: 'none' | 'blocks';
  attrs: Record<string, unknown>;
  refs?: readonly { attr: string; table: string }[];
}

/** A RichText field's JSON Schema, as the build writes it. */
export interface RichTextSpec {
  type?: string | readonly string[];
  'x-rich-text'?: { blocks?: readonly RichTextBlockSpec[] };
}

/** A row a document points at. */
export interface RichTextRef {
  table: string;
  key: string;
}

type Json = Record<string, unknown>;
type Rule = (value: unknown) => RichTextProblemCode | null;
type Attrs = Record<string, { required?: boolean; rule: Rule }>;
/** What a node holds: a table its columns and then its rows, and the last four the block of that name. */
type Content = 'none' | 'inline' | 'code' | 'blocks' | 'table' | 'listItem' | 'taskItem' | 'column' | 'tableCell';
type NodeRule = { content: Content; attrs: Attrs };
/** A table as its children are read: its columns, null for one refused itself, and whether a row was read. */
type TableShape = { columns: number | null; rows: boolean };

const isObject = (value: unknown): value is Json => typeof value === 'object' && value !== null && !Array.isArray(value);
const codePoints = (text: string): number => {
  let count = 0;
  for (const _ of text) count += 1;
  return count;
};
/** Whether a database can hold text: Postgres has no NUL, and no half of a surrogate pair. */
const storable = (text: string): boolean => !/[\0\ud800-\udfff]/u.test(text);
const string =
  (least: number, most: number): Rule =>
  (value) =>
    typeof value === 'string' && codePoints(value) >= least && codePoints(value) <= most && storable(value) ? null : 'bad_attr';
const oneOf =
  (...texts: string[]): Rule =>
  (value) =>
    typeof value === 'string' && texts.includes(value) ? null : 'bad_attr';
const boolean: Rule = (value) => (typeof value === 'boolean' ? null : 'bad_attr');
const integer =
  (least: number, most: number): Rule =>
  (value) =>
    typeof value === 'number' && Number.isInteger(value) && value >= least && value <= most ? null : 'bad_attr';
const url =
  (link: boolean): Rule =>
  (value) => {
    if (typeof value !== 'string') return 'bad_attr';
    return isRichTextUrl(value, link) ? null : 'bad_url';
  };

/**
 * Whether a document may hold text as a url: http, https, a path from the
 * site's root and, for a link, mailto and a place in the page. A browser
 * reads a scheme with the control characters taken out, in any case, and
 * reads a backslash as a slash, so this does too. None holds a NUL or half
 * of a surrogate pair, which no text of a document may.
 */
export function isRichTextUrl(text: string, link = true): boolean {
  if (!storable(text)) return false;
  let plain = '';
  for (const char of text) {
    const code = char.charCodeAt(0);
    if (code > 0x1f && code !== 0x7f) plain += char;
  }
  plain = plain.replace(/^ +| +$/g, '');
  if (plain.startsWith('/')) return plain[1] !== '/' && plain[1] !== '\\';
  if (plain.startsWith('#')) return link;
  const colon = plain.indexOf(':');
  if (colon < 0 || colon === plain.length - 1) return false;
  const scheme = plain.slice(0, colon).replace(/[A-Z]/g, (letter) => letter.toLowerCase());
  return urlSchemes.includes(scheme) || (link && linkOnlySchemes.includes(scheme));
}

// BEGIN GENERATED RICHTEXT
// Code generated by go run ./internal/tools/richtextvocab from runtime/schema/testdata/richtext/vocabulary.json. DO NOT EDIT.
const urlSchemes: readonly string[] = ['http', 'https'];
const linkOnlySchemes: readonly string[] = ['mailto'];
const VERSION = 1;
export const RICH_TEXT_MAX_DEPTH = 32;
export const RICH_TEXT_MAX_NODES = 20000;
export const RICH_TEXT_MAX_COLUMNS = 64;
const id = { rule: string(1, 64) };
const PARTS: readonly string[] = ['listItem', 'taskItem', 'column', 'tableColumn', 'tableRow', 'tableCell'];
const BLOCKS: Record<string, NodeRule> = {
  paragraph: { content: 'inline', attrs: {} },
  heading: { content: 'inline', attrs: { level: { rule: integer(1, 6) } } },
  codeBlock: { content: 'code', attrs: { language: { rule: string(0, 64) } } },
  blockquote: { content: 'blocks', attrs: {} },
  callout: { content: 'blocks', attrs: { icon: { rule: string(0, 64) } } },
  toggle: { content: 'blocks', attrs: { open: { rule: boolean } } },
  bulletList: { content: 'listItem', attrs: {} },
  orderedList: { content: 'listItem', attrs: { start: { rule: integer(Number.MIN_SAFE_INTEGER, Number.MAX_SAFE_INTEGER) } } },
  taskList: { content: 'taskItem', attrs: {} },
  listItem: { content: 'blocks', attrs: {} },
  taskItem: { content: 'blocks', attrs: { checked: { rule: boolean } } },
  horizontalRule: { content: 'none', attrs: {} },
  image: { content: 'none', attrs: { src: { rule: url(false) }, attachment: { rule: string(1, 255) }, alt: { rule: string(0, 1000) }, title: { rule: string(0, 1000) } } },
  file: { content: 'none', attrs: { attachment: { required: true, rule: string(1, 255) }, name: { rule: string(0, 255) } } },
  columns: { content: 'column', attrs: {} },
  column: { content: 'blocks', attrs: { width: { rule: integer(1, 100) } } },
  table: { content: 'table', attrs: { headerRow: { rule: boolean }, headerColumn: { rule: boolean } } },
  tableColumn: { content: 'none', attrs: { align: { rule: oneOf('left', 'center', 'right') }, width: { rule: integer(1, 10000) } } },
  tableRow: { content: 'tableCell', attrs: {} },
  tableCell: { content: 'inline', attrs: {} },
};
const INLINES: Record<string, NodeRule> = {
  text: { content: 'none', attrs: {} },
  hardBreak: { content: 'none', attrs: {} },
  mention: { content: 'none', attrs: { table: { required: true, rule: string(1, 255) }, key: { required: true, rule: string(1, 255) } } },
};
const MARKS: Record<string, Attrs> = {
  bold: {},
  italic: {},
  underline: {},
  strike: {},
  code: {},
  link: { href: { required: true, rule: url(true) }, title: { rule: string(0, 1000) } },
  rowLink: { table: { required: true, rule: string(1, 255) }, key: { required: true, rule: string(1, 255) } },
  comment: { thread: { required: true, rule: string(1, 64) } },
};
// END GENERATED RICHTEXT

const own = <T>(table: Record<string, T>, name: string): T | undefined =>
  Object.prototype.hasOwnProperty.call(table, name) ? table[name] : undefined;

// Names are in the order of their code points, which every language has.
const byCodePoint = (a: string, b: string): number => {
  const left = Array.from(a);
  const right = Array.from(b);
  for (let i = 0; i < left.length && i < right.length; i += 1) {
    const order = left[i].codePointAt(0)! - right[i].codePointAt(0)!;
    if (order !== 0) return order;
  }
  return left.length - right.length;
};
const pointer = (path: string, name: string): string => `${path}/${name.replace(/~/g, '~0').replace(/\//g, '~1')}`;

/**
 * Whether value holds to a property of a block's attributes: the part of
 * JSON Schema the build writes for one. Its patterns are in JavaScript's
 * dialect.
 */
function matches(value: unknown, schema: Json): boolean {
  const types = Array.isArray(schema.type) ? (schema.type as unknown[]) : [schema.type];
  const type = types.find((name) => name !== 'null');
  if (Array.isArray(schema.enum) && !schema.enum.includes(value)) return false;
  if (typeof value === 'string') {
    if (type !== 'string' || !storable(value)) return false;
    const length = codePoints(value);
    if (typeof schema.minLength === 'number' && length < schema.minLength) return false;
    if (typeof schema.maxLength === 'number' && length > schema.maxLength) return false;
    return typeof schema.pattern !== 'string' || new RegExp(schema.pattern, 'u').test(value);
  }
  if (typeof value === 'number') {
    // JSON has no infinity, which 1e400 is read as: it would be stored as null.
    if (!Number.isFinite(value)) return false;
    if (type !== 'number' && !(type === 'integer' && Number.isInteger(value))) return false;
    if (typeof schema.minimum === 'number' && value < schema.minimum) return false;
    return typeof schema.maximum !== 'number' || value <= schema.maximum;
  }
  if (typeof value === 'boolean') return type === 'boolean';
  if (Array.isArray(value)) {
    if (type !== 'array') return false;
    if (typeof schema.minItems === 'number' && value.length < schema.minItems) return false;
    if (typeof schema.maxItems === 'number' && value.length > schema.maxItems) return false;
    return !isObject(schema.items) || value.every((item) => matches(item, schema.items as Json));
  }
  return false;
}

function customRules(spec: RichTextSpec | null | undefined): Record<string, NodeRule> {
  const rules: Record<string, NodeRule> = {};
  for (const block of spec?.['x-rich-text']?.blocks ?? []) {
    const required = Array.isArray(block.attrs.required) ? (block.attrs.required as string[]) : [];
    const attrs: Attrs = {};
    for (const [name, schema] of Object.entries(isObject(block.attrs.properties) ? block.attrs.properties : {})) {
      attrs[name] = {
        required: required.includes(name),
        rule: (value) => (matches(value, schema as Json) ? null : 'bad_attr'),
      };
    }
    rules[block.name] = { content: block.content === 'blocks' ? 'blocks' : 'none', attrs };
  }
  return rules;
}

class TooLarge extends Error {}

class Checker {
  readonly problems: RichTextProblem[] = [];
  private readonly ids = new Set<string>();
  private nodes = 0;

  constructor(private readonly custom: Record<string, NodeRule>) {}

  report(path: string, code: RichTextProblemCode): void {
    this.problems.push({ path, code });
  }

  members(node: Json, path: string, known: readonly string[]): void {
    for (const name of Object.keys(node).sort(byCodePoint)) {
      if (!known.includes(name) && node[name] !== null && node[name] !== undefined) {
        this.report(pointer(path, name), 'unknown_attr');
      }
    }
  }

  attrs(value: unknown, path: string, rules: Attrs, block: boolean, type: string): void {
    if (value !== null && value !== undefined && !isObject(value)) {
      this.report(path, 'not_a_document');
      return;
    }
    const given: Json = isObject(value) ? value : {};
    const present = (name: string): boolean => own(given, name) !== undefined && given[name] !== null;
    const names = new Set(Object.keys(given).filter(present));
    for (const [name, attr] of Object.entries(rules)) if (attr.required) names.add(name);
    if (type === 'image') names.add('src');
    for (const name of Array.from(names).sort(byCodePoint)) {
      const at = pointer(path, name);
      if (type === 'image' && name === 'src' && present('src') === present('attachment')) {
        this.report(at, 'bad_attr');
        continue;
      }
      if (!present(name)) {
        if (own(rules, name)?.required) this.report(at, 'bad_attr');
        continue;
      }
      const attr = block && name === 'id' ? id : own(rules, name);
      const code = attr ? attr.rule(given[name]) : 'unknown_attr';
      if (code !== null) {
        this.report(at, code);
      } else if (block && name === 'id') {
        if (this.ids.has(given.id as string)) this.report(at, 'duplicate_id');
        this.ids.add(given.id as string);
      }
    }
  }

  marks(value: unknown, path: string, place: 'inline' | 'code' | 'none'): void {
    if (value === null || value === undefined) return;
    if (!Array.isArray(value)) {
      this.report(path, 'not_a_document');
      return;
    }
    const seen = new Set<string>();
    value.forEach((mark, i) => {
      const at = `${path}/${i}`;
      if (!isObject(mark) || typeof mark.type !== 'string') {
        this.report(at, 'not_a_document');
        return;
      }
      const rules = own(MARKS, mark.type);
      if (rules === undefined) {
        this.report(at, 'unknown_mark');
        return;
      }
      if (place === 'none' || (place === 'code' && mark.type !== 'comment')) {
        this.report(at, 'wrong_place');
        return;
      }
      const thread = mark.type === 'comment' && isObject(mark.attrs) ? mark.attrs.thread : undefined;
      const name = mark.type === 'comment' ? `comment:${typeof thread === 'string' ? thread : ''}` : mark.type;
      if (seen.has(name)) this.report(at, 'duplicate_mark');
      seen.add(name);
      this.members(mark, at, ['type', 'attrs']);
      this.attrs(mark.attrs, `${at}/attrs`, rules, false, mark.type);
    });
  }

  /** A table is empty, or has columns, no more than it may, and rows (#1348). */
  table(content: unknown, path: string): TableShape {
    const children = Array.isArray(content) ? content : [];
    const count = (type: string): number => children.filter((child) => isObject(child) && child.type === type).length;
    const columns = count('tableColumn');
    if (children.length > 0 && (columns === 0 || columns > RICH_TEXT_MAX_COLUMNS || count('tableRow') === 0)) {
      this.report(path, 'bad_table');
      return { columns: null, rows: false };
    }
    return { columns, rows: false };
  }

  /** The children of a node, table its shape when it is a table. */
  content(value: unknown, path: string, holds: Content, depth: number, table: TableShape | null = null): void {
    if (value === null || value === undefined) return;
    if (!Array.isArray(value)) {
      this.report(path, 'not_a_document');
      return;
    }
    value.forEach((node, i) => this.node(node, `${path}/${i}`, holds, depth, table));
  }

  node(node: unknown, path: string, holds: Content, depth: number, table: TableShape | null): void {
    this.nodes += 1;
    if (this.nodes > RICH_TEXT_MAX_NODES) {
      this.report(path, 'too_large');
      throw new TooLarge();
    }
    if (!isObject(node) || typeof node.type !== 'string') {
      this.report(path, 'not_a_document');
      return;
    }
    const type = node.type;
    const inline = own(INLINES, type);
    const rule = inline ?? own(BLOCKS, type) ?? own(this.custom, type);
    if (rule === undefined) {
      this.report(path, 'unknown_type');
      return;
    }
    const block = inline === undefined;
    if (block && depth > RICH_TEXT_MAX_DEPTH) {
      this.report(path, 'too_deep');
      return;
    }
    const allowed =
      holds === 'blocks'
        ? block && !PARTS.includes(type)
        : holds === 'inline'
          ? !block
          : holds === 'code'
            ? type === 'text'
            : holds === 'table'
              ? type === 'tableRow' || (type === 'tableColumn' && !table?.rows)
              : holds !== 'none' && type === holds;
    if (!allowed) this.report(path, 'wrong_place');
    // What a node that holds nothing holds is not read further, so nesting
    // that no rule about depth counts goes no deeper than one.
    if (holds === 'none') return;
    if (table !== null && type === 'tableRow') {
      table.rows = true;
      const cells = Array.isArray(node.content) ? node.content.length : 0;
      if (table.columns !== null && cells !== table.columns) this.report(path, 'bad_table');
    }
    const shape = type === 'table' ? this.table(node.content, path) : null;
    const text = type === 'text';
    this.members(node, path, text ? ['type', 'attrs', 'content', 'marks', 'text'] : ['type', 'attrs', 'content', 'marks']);
    if (text) {
      if (typeof node.text !== 'string' || !storable(node.text)) this.report(`${path}/text`, 'not_a_document');
      else if (node.text === '') this.report(`${path}/text`, 'empty_text');
    }
    this.attrs(node.attrs, `${path}/attrs`, rule.attrs, block, type);
    this.marks(node.marks, `${path}/marks`, block ? 'none' : holds === 'code' ? 'code' : 'inline');
    this.content(node.content, `${path}/content`, rule.content, block ? depth + 1 : depth, shape);
  }
}

/**
 * Every problem of value as a document of a field whose JSON Schema is
 * spec, in document order: a node's own first, then its attributes' by
 * name, its marks' and its content's. Null is no document, and a problem
 * only of a field that spec says takes none.
 */
export function checkRichText(value: unknown, spec?: RichTextSpec | null): RichTextProblem[] {
  if (value === null || value === undefined) {
    return spec?.type === 'object' ? [{ path: '', code: 'not_a_document' }] : [];
  }
  if (!isObject(value) || value.type !== 'doc') return [{ path: '', code: 'not_a_document' }];
  const checker = new Checker(customRules(spec));
  checker.members(value, '', ['type', 'attrs', 'content', 'marks']);
  if (value.attrs !== null && value.attrs !== undefined && !isObject(value.attrs)) {
    checker.report('/attrs', 'not_a_document');
  } else if (isObject(value.attrs)) {
    checker.members(value.attrs, '/attrs', ['version']);
    const version = value.attrs.version;
    if (version !== null && version !== undefined && version !== VERSION) checker.report('/attrs/version', 'unknown_version');
  }
  checker.marks(value.marks, '/marks', 'none');
  try {
    checker.content(value.content, '/content', 'blocks', 1);
  } catch (error) {
    if (!(error instanceof TooLarge)) throw error;
  }
  return checker.problems;
}

function* walk(node: unknown): Generator<Json> {
  if (!isObject(node)) return;
  yield node;
  if (Array.isArray(node.content)) for (const child of node.content) yield* walk(child);
}

/** The nodes that hold inline content, each a line of the plain text. */
const TEXT_BLOCKS: readonly unknown[] = ['paragraph', 'heading', 'codeBlock', 'tableCell'];

/**
 * A document's plain text: the text of each text block and of each cell of
 * a table, an image's alt and a file's name, a line each, empty ones left
 * out.
 */
export function richTextPlainText(value: unknown): string {
  const lines: string[] = [];
  for (const node of walk(value)) {
    const attrs = isObject(node.attrs) ? node.attrs : {};
    let line: unknown = '';
    if (TEXT_BLOCKS.includes(node.type)) {
      line = (Array.isArray(node.content) ? node.content : [])
        .filter(isObject)
        .map((child) => (child.type === 'hardBreak' ? '\n' : child.type === 'text' && typeof child.text === 'string' ? child.text : ''))
        .join('');
    } else if (node.type === 'image') {
      line = attrs.alt;
    } else if (node.type === 'file') {
      line = attrs.name;
    }
    if (typeof line === 'string' && line !== '') lines.push(line);
  }
  return lines.join('\n');
}

/**
 * The rows a document points at, each once, by table then key: its links to
 * rows, its mentions, and the references of the field's own blocks.
 */
export function richTextRefs(value: unknown, spec?: RichTextSpec | null): RichTextRef[] {
  const found = new Map<string, RichTextRef>();
  const add = (table: unknown, key: unknown): void => {
    if (typeof table === 'string' && typeof key === 'string' && table !== '' && key !== '') {
      found.set(JSON.stringify([table, key]), { table, key });
    }
  };
  const blocks = new Map((spec?.['x-rich-text']?.blocks ?? []).map((block) => [block.name, block]));
  for (const node of walk(value)) {
    const attrs = isObject(node.attrs) ? node.attrs : {};
    if (node.type === 'mention') add(attrs.table, attrs.key);
    for (const ref of blocks.get(String(node.type))?.refs ?? []) add(ref.table, attrs[ref.attr]);
    for (const mark of Array.isArray(node.marks) ? node.marks : []) {
      if (isObject(mark) && mark.type === 'rowLink' && isObject(mark.attrs)) add(mark.attrs.table, mark.attrs.key);
    }
  }
  return Array.from(found.values()).sort((a, b) => byCodePoint(a.table, b.table) || byCodePoint(a.key, b.key));
}
