// What a RichText document is made of (#1348): the standard blocks and
// marks, the rules of their attributes, and a project's own blocks as the
// field's JSON Schema lists them under x-rich-text. The schema, the reader
// of the draft's tree, the writer and the renderer all go by this file, so
// they agree on what a block takes. It imports nothing.

/** A mark of a text node, as the document's JSON writes it. */
export interface RichTextMark {
  readonly type: string;
  readonly attrs?: Readonly<Record<string, unknown>>;
}

/** A node of a document: a block, text, or an inline atom such as a mention. */
export interface RichTextNode {
  readonly type: string;
  readonly attrs?: Readonly<Record<string, unknown>>;
  readonly content?: readonly RichTextNode[];
  readonly marks?: readonly RichTextMark[];
  readonly text?: string;
}

/** A document: the value of a RichText field, which is ProseMirror's JSON. */
export interface RichTextDocument extends RichTextNode {
  readonly type: 'doc';
}

/** A block of the project's own, as x-rich-text lists it. */
export interface CustomBlockSpec {
  /** The class's name, which is the block's type. */
  readonly name: string;
  /** Whether the block holds blocks or nothing. */
  readonly content: 'none' | 'blocks';
  /** The JSON Schema of the block's attributes, an object. */
  readonly attrs?: JsonSchema;
  /** The attributes that hold the key of a row, and the row's table. */
  readonly refs?: readonly { readonly attr: string; readonly table: string }[];
}

/** The value of x-rich-text in a RichText field's JSON Schema. */
export interface RichTextSpec {
  readonly blocks?: readonly CustomBlockSpec[];
}

/** The part of JSON Schema a block's attributes are checked against. */
export type JsonSchema = boolean | { readonly [keyword: string]: unknown };

/** What a block holds: inline content, blocks, the items of a list, a table's columns and rows, a row's cells, or nothing. */
export type ContentKind = 'text' | 'blocks' | 'items' | 'table' | 'row' | 'none';

/** The rule of one attribute: what it takes, and what stands in for a value it refuses. */
export interface AttrRule {
  readonly accepts: (value: unknown) => boolean;
  readonly default?: unknown;
  readonly required?: boolean;
}

/** A block's rules. */
export interface BlockRule {
  readonly content: ContentKind;
  readonly attrs: Readonly<Record<string, AttrRule>>;
  /** The item a list holds. */
  readonly item?: string;
  /** The block is an item, which stands only in its list. Outside it, it gives way to its blocks. */
  readonly isItem?: boolean;
  /** The block is a part of a table, and shows nothing but its text anywhere else. */
  readonly isPart?: boolean;
  /** The block is a project's own. */
  readonly custom?: CustomBlockSpec;
}

/** The attribute of the DOM that carries a block's id, so a block that is cut and pasted is the same block. */
export const ID_ATTRIBUTE = 'data-block-id';

/** The character that stands for an inline atom in a block's text. */
export const ATOM = '\uFFFC';

/** Text excludes bare atom placeholders, NUL and lone surrogate halves. */
export const UNSHOWN = /[\uFFFC\0\ud800-\udfff]/gu;

const storable = (text: string): boolean => !/[\0\ud800-\udfff]/u.test(text);
const string = (min: number, max: number) => (value: unknown): boolean =>
  typeof value === 'string' && storable(value) && value.length >= min && (value.length <= max || codePoints(value) <= max);
const boolean = (value: unknown): boolean => typeof value === 'boolean';
const oneOf = (...values: readonly string[]) => (value: unknown): boolean => typeof value === 'string' && values.includes(value);
const integer = (min: number, max: number) => (value: unknown): boolean =>
  typeof value === 'number' && Number.isInteger(value) && value >= min && value <= max;

/** How many Unicode code points a string has, which is how the contract counts. */
export function codePoints(text: string): number {
  let n = 0;
  for (let i = 0; i < text.length; i++) {
    const unit = text.charCodeAt(i);
    if (unit >= 0xd800 && unit < 0xdc00 && i + 1 < text.length) {
      const next = text.charCodeAt(i + 1);
      if (next >= 0xdc00 && next < 0xe000) i++;
    }
    n++;
  }
  return n;
}

/**
 * Whether a link's href or an image's src is one a document may hold: http,
 * https, a path that starts with one slash, and for a link mailto and a
 * fragment too. A browser takes tabs, line breaks and leading control
 * characters out of a url before it reads the scheme, so they are taken out
 * here first, and it reads a backslash as a slash, so /\host is no path.
 */
export function isSafeUrl(value: unknown, use: 'href' | 'src'): value is string {
  if (typeof value !== 'string' || !storable(value)) return false;
  const url = value.replace(/[\u0000-\u001f\u007f]/g, '').replace(/^ +| +$/g, '');
  if (url.startsWith('/')) return !/^\/[/\\]/.test(url);
  if (url.startsWith('#')) return use === 'href';
  const colon = url.indexOf(':');
  if (colon < 0 || colon === url.length - 1) return false;
  const scheme = url.slice(0, colon).replace(/[A-Z]/g, letter => letter.toLowerCase());
  return urlSchemes.includes(scheme) || (use === 'href' && linkOnlySchemes.includes(scheme));
}

const url = (link: boolean) => (value: unknown): boolean => isSafeUrl(value, link ? 'href' : 'src');

// BEGIN GENERATED RICHTEXT
// Code generated by go run ./internal/tools/richtextvocab from runtime/schema/testdata/richtext/vocabulary.json. DO NOT EDIT.
const urlSchemes: readonly string[] = ['http', 'https'];
const linkOnlySchemes: readonly string[] = ['mailto'];
export const VERSION = 1;
export const MAX_DEPTH = 32;
export const MAX_NODES = 20000;
export const MOST_COLUMNS = 64;
export const MAX_ID = 64;
export const BLOCKS: Readonly<Record<string, BlockRule>> = {
  paragraph: { content: 'text', attrs: {} },
  heading: { content: 'text', attrs: { level: { accepts: integer(1, 6), default: 1 } } },
  codeBlock: { content: 'text', attrs: { language: { accepts: string(0, 64) } } },
  blockquote: { content: 'blocks', attrs: {} },
  callout: { content: 'blocks', attrs: { icon: { accepts: string(0, 64) } } },
  toggle: { content: 'blocks', attrs: { open: { accepts: boolean } } },
  bulletList: { content: 'items', item: 'listItem', attrs: {} },
  orderedList: { content: 'items', item: 'listItem', attrs: { start: { accepts: integer(Number.MIN_SAFE_INTEGER, Number.MAX_SAFE_INTEGER), default: 1 } } },
  taskList: { content: 'items', item: 'taskItem', attrs: {} },
  listItem: { content: 'blocks', isItem: true, attrs: {} },
  taskItem: { content: 'blocks', isItem: true, attrs: { checked: { accepts: boolean, default: false } } },
  horizontalRule: { content: 'none', attrs: {} },
  image: { content: 'none', attrs: { src: { accepts: url(false) }, attachment: { accepts: string(1, 255) }, alt: { accepts: string(0, 1000) }, title: { accepts: string(0, 1000) } } },
  file: { content: 'none', attrs: { attachment: { required: true, accepts: string(1, 255) }, name: { accepts: string(0, 255) } } },
  columns: { content: 'items', item: 'column', attrs: {} },
  column: { content: 'blocks', isItem: true, attrs: { width: { accepts: integer(1, 100) } } },
  table: { content: 'table', attrs: { headerRow: { accepts: boolean, default: false }, headerColumn: { accepts: boolean, default: false } } },
  tableColumn: { content: 'none', isPart: true, attrs: { align: { accepts: oneOf('left', 'center', 'right') }, width: { accepts: integer(1, 10000) } } },
  tableRow: { content: 'row', isPart: true, attrs: {} },
  tableCell: { content: 'text', isPart: true, attrs: {} },
};
export const ATOMS: Readonly<Record<string, Readonly<Record<string, AttrRule>>>> = {
  hardBreak: {},
  mention: { table: { required: true, accepts: string(1, 255) }, key: { required: true, accepts: string(1, 255) } },
};
export const MARKS: Readonly<Record<string, Readonly<Record<string, AttrRule>>>> = {
  bold: {},
  italic: {},
  underline: {},
  strike: {},
  code: {},
  link: { href: { required: true, accepts: url(true) }, title: { accepts: string(0, 1000) } },
  rowLink: { table: { required: true, accepts: string(1, 255) }, key: { required: true, accepts: string(1, 255) } },
  comment: { thread: { required: true, accepts: string(1, 64) } },
};
// END GENERATED RICHTEXT

/** A block id is a nonempty string bounded in Unicode code points. */
export const validId = string(1, MAX_ID);

/** The marks typing at their end extends; the rest stop where they were put. */
export const EXPANDING_MARKS: readonly string[] = ['bold', 'italic', 'underline', 'strike'];

const own = (object: object, key: string): boolean => Object.prototype.hasOwnProperty.call(object, key);

/** The attributes' rules of an inline atom, undefined for a type that is none. */
export function atomRules(type: unknown): Readonly<Record<string, AttrRule>> | undefined {
  return typeof type === 'string' && own(ATOMS, type) ? ATOMS[type] : undefined;
}

/** The attributes' rules of a mark, undefined for a type that is none. */
export function markRules(type: unknown): Readonly<Record<string, AttrRule>> | undefined {
  return typeof type === 'string' && own(MARKS, type) ? MARKS[type] : undefined;
}

/** The rules of a field's blocks: the standard ones, and the project's own. */
export class BlockRules {
  readonly custom: readonly CustomBlockSpec[];
  private readonly rules = new Map<string, BlockRule>(Object.entries(BLOCKS));

  constructor(spec?: RichTextSpec | null) {
    this.custom = spec?.blocks ?? [];
    for (const block of this.custom) {
      if (own(BLOCKS, block.name) || own(ATOMS, block.name) || block.name === 'doc' || block.name === 'text') {
        throw new Error(`richtext: a project's block cannot be named ${block.name}, which is a standard node`);
      }
      this.rules.set(block.name, customRule(block));
    }
  }

  /** The rule of a type, undefined for one this field does not know. */
  get(type: unknown): BlockRule | undefined {
    return typeof type === 'string' ? this.rules.get(type) : undefined;
  }

  names(): IterableIterator<string> {
    return this.rules.keys();
  }
}

/** Whether a database can hold every text in a value, including one outside the schema. */
function isStorable(value: unknown): boolean {
  if (typeof value === 'string') return storable(value);
  return typeof value !== 'object' || value === null || Object.values(value).every(isStorable);
}

function customRule(block: CustomBlockSpec): BlockRule {
  const schema = typeof block.attrs === 'object' ? block.attrs : {};
  const properties = record(schema['properties']) ?? {};
  const needed = Array.isArray(schema['required']) ? schema['required'] : [];
  const attrs: Record<string, AttrRule> = {};
  for (const [name, property] of Object.entries(properties)) {
    if (name === 'id') continue;
    const value = property as JsonSchema;
    attrs[name] = {
      accepts: candidate => isStorable(candidate) && matches(value, candidate, schema),
      ...(typeof value === 'object' && value['default'] !== undefined && value['default'] !== null ? { default: value['default'] } : {}),
      ...(needed.includes(name) ? { required: true } : {}),
    };
  }
  return { content: block.content === 'blocks' ? 'blocks' : 'none', attrs, custom: block };
}

/**
 * The attributes of a block as its rules take them: a name they do not have
 * is left out, and a value a rule refuses takes the rule's default, or is
 * left out when it has none. A null is no value.
 */
export function takeAttrs(rules: Readonly<Record<string, AttrRule>>, given: (name: string) => unknown): Record<string, unknown> {
  const out: Record<string, unknown> = {};
  for (const [name, rule] of Object.entries(rules)) {
    const value = given(name);
    if (value !== undefined && value !== null && rule.accepts(value)) out[name] = value;
    else if (rule.default !== undefined) out[name] = rule.default;
  }
  return out;
}

/** For blocks side by side, the share of the width one has that names none, or undefined where all are alike. */
export function equalShare(widths: readonly unknown[]): number | undefined {
  const given = widths.filter(width => typeof width === 'number').length;
  return given === 0 || given === widths.length ? undefined : Math.round(10_000 / widths.length) / 100;
}

/** An atom's or a mark's attributes, or undefined when one it requires is missing or refused. */
export function takeRequired(rules: Readonly<Record<string, AttrRule>>, given: unknown): Record<string, unknown> | undefined {
  const values = record(given) ?? {};
  const out = takeAttrs(rules, name => (own(values, name) ? values[name] : undefined));
  for (const [name, rule] of Object.entries(rules)) if (rule.required && !own(out, name)) return undefined;
  return out;
}

export function record(value: unknown): Record<string, unknown> | undefined {
  return typeof value === 'object' && value !== null && !Array.isArray(value) ? (value as Record<string, unknown>) : undefined;
}

/** Whether two JSON values are the same, whatever the order of their members. */
export function sameJson(a: unknown, b: unknown): boolean {
  if (a === b) return true;
  if (typeof a !== 'object' || typeof b !== 'object' || a === null || b === null) return false;
  if (Array.isArray(a) || Array.isArray(b)) {
    return Array.isArray(a) && Array.isArray(b) && a.length === b.length && a.every((value, i) => sameJson(value, b[i]));
  }
  const left = a as Record<string, unknown>;
  const right = b as Record<string, unknown>;
  const keys = Object.keys(left);
  return keys.length === Object.keys(right).length && keys.every(key => own(right, key) && sameJson(left[key], right[key]));
}

/**
 * Whether a value matches a JSON Schema, by the keywords a generated
 * attribute schema uses. A keyword it does not know accepts: the server
 * holds a document to the whole schema, and this only keeps the editor from
 * showing what plainly is not the block's.
 */
export function matches(schema: JsonSchema, value: unknown, root: JsonSchema = schema, depth = 0): boolean {
  if (typeof value === 'string' && !storable(value)) return false;
  if (typeof schema === 'boolean') return schema;
  if (depth > 32) return false;
  const next = (inner: unknown, candidate: unknown): boolean => matches(inner as JsonSchema, candidate, root, depth + 1);
  const ref = schema['$ref'];
  if (typeof ref === 'string') {
    const target = resolveRef(root, ref);
    if (target !== undefined && !next(target, value)) return false;
  }
  const type = schema['type'];
  if (type !== undefined && !(Array.isArray(type) ? type : [type]).some(name => isType(name, value))) return false;
  if (Array.isArray(schema['enum']) && !schema['enum'].some(option => sameJson(option, value))) return false;
  if ('const' in schema && !sameJson(schema['const'], value)) return false;
  for (const [keyword, test] of [
    ['anyOf', 'some'],
    ['allOf', 'every'],
  ] as const) {
    const options = schema[keyword];
    if (Array.isArray(options) && !options[test](option => next(option, value))) return false;
  }
  if (Array.isArray(schema['oneOf']) && schema['oneOf'].filter(option => next(option, value)).length !== 1) return false;
  const bound = (keyword: string, holds: (limit: number) => boolean): boolean => {
    const limit = schema[keyword];
    return typeof limit !== 'number' || holds(limit);
  };
  if (typeof value === 'string') {
    if (!bound('minLength', n => codePoints(value) >= n) || !bound('maxLength', n => codePoints(value) <= n)) return false;
    if (typeof schema['pattern'] === 'string') {
      try {
        if (!new RegExp(schema['pattern'], 'u').test(value)) return false;
      } catch {
        // A pattern this engine cannot read is the server's to check.
      }
    }
  }
  if (typeof value === 'number') {
    if (!bound('minimum', n => value >= n) || !bound('maximum', n => value <= n)) return false;
    if (!bound('exclusiveMinimum', n => value > n) || !bound('exclusiveMaximum', n => value < n)) return false;
  }
  if (Array.isArray(value)) {
    if (!bound('minItems', n => value.length >= n) || !bound('maxItems', n => value.length <= n)) return false;
    if (schema['items'] !== undefined && !value.every(item => next(schema['items'], item))) return false;
  }
  const members = record(value);
  if (members !== undefined) {
    const properties = record(schema['properties']) ?? {};
    if (Array.isArray(schema['required']) && !schema['required'].every(name => typeof name === 'string' && own(members, name))) return false;
    for (const [name, member] of Object.entries(members)) {
      if (own(properties, name)) {
        if (!next(properties[name], member)) return false;
      } else if (schema['additionalProperties'] !== undefined && !next(schema['additionalProperties'], member)) return false;
    }
  }
  return true;
}

function isType(name: unknown, value: unknown): boolean {
  switch (name) {
    case 'string':
    case 'boolean':
      return typeof value === name;
    case 'number':
      return typeof value === 'number' && Number.isFinite(value);
    case 'integer':
      return Number.isInteger(value);
    case 'null':
      return value === null;
    case 'array':
      return Array.isArray(value);
    case 'object':
      return record(value) !== undefined;
    default:
      return false;
  }
}

function resolveRef(root: JsonSchema, ref: string): JsonSchema | undefined {
  if (!ref.startsWith('#')) return undefined;
  let at: unknown = root;
  for (const part of ref.slice(1).split('/').filter(Boolean)) {
    const name = part.replace(/~1/g, '/').replace(/~0/g, '~');
    const members = record(at);
    if (members === undefined || !own(members, name)) return undefined;
    at = members[name];
  }
  return at as JsonSchema;
}
