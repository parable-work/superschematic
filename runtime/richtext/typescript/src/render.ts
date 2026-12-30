// A document to HTML, with no DOM and nothing to install (#1348): for a
// published page, an email or a server's first paint. What comes out is safe
// whatever goes in. Every tag and attribute name is written here, every
// value is escaped, every url is held to the rules a document's is, also one
// the caller's own hooks give, and a node or mark that is not known gives
// its text and no more. A document holds no titles of the rows it names, so
// the caller says what each one shows, or that the reader may not see it.

import { BlockRules, MOST_COLUMNS, atomRules, equalShare, isSafeUrl, markRules, record, takeAttrs, takeRequired, type BlockRule, type RichTextNode, type RichTextSpec } from './spec.js';

/** HTML that is safe to put in a page: what `html` makes. */
export class SafeHtml {
  /** @internal */
  constructor(private readonly text: string) {}

  toString(): string {
    return this.text;
  }
}

function escape(value: string): string {
  return value.replace(/[&<>"'`]/g, char => `&#${char.charCodeAt(0)};`).replace(/\u0000/g, '');
}

/**
 * HTML from a template, each value in it escaped, for a project's own
 * blocks. A value that is SafeHtml goes in as it is, a list one by one, and
 * null, undefined and false as nothing. A value belongs in text or in a
 * quoted attribute. A url in an attribute goes through `safeUrl`.
 */
export function html(strings: TemplateStringsArray, ...values: unknown[]): SafeHtml {
  const write = (value: unknown): string => {
    if (value === null || value === undefined || value === false) return '';
    if (value instanceof SafeHtml) return value.toString();
    if (Array.isArray(value)) return value.map(write).join('');
    return escape(String(value));
  };
  return new SafeHtml(strings.reduce((out, string, i) => out + write(values[i - 1]) + string));
}

/** The url, when a document may link to it, and otherwise a link to nowhere. */
export function safeUrl(url: unknown): string {
  return isSafeUrl(url, 'href') ? url : '#';
}

/** A row a document names. */
export interface RowReference {
  readonly table: string;
  readonly key: string;
}

/** What a row shows where a document names it. */
export interface ResolvedRow {
  readonly title: string;
  readonly url?: string;
}

/** A project's own block, as its renderer takes it. */
export interface CustomBlock {
  readonly attrs: Readonly<Record<string, unknown>>;
  /** The blocks in it. */
  readonly content: SafeHtml;
}

export interface RenderOptions {
  /** The value of x-rich-text in the field's JSON Schema, which lists the project's blocks. */
  readonly spec?: RichTextSpec | null;
  /**
   * The title and address of a row a mention or a row link names, or null
   * when the reader may not see it. A mention of such a row then shows
   * `unavailable`, and a row link its text alone. Neither gives away the
   * row's key.
   */
  readonly row?: (row: RowReference) => ResolvedRow | null | undefined;
  /** The address an image's or a file's attachment is read at. */
  readonly attachment?: (id: string) => string | null | undefined;
  /** How each of the project's blocks is written. One with no renderer shows its content. */
  readonly blocks?: Readonly<Record<string, (block: CustomBlock) => SafeHtml>>;
  /** What stands for a mention of a row the reader may not see. Default nothing. */
  readonly unavailable?: string;
  /** Marks the phrases under a comment with their thread's id. Default false: a published page says nothing of them. */
  readonly comments?: boolean;
}

/** Past this depth, which no valid document has, nothing is written. */
const MAX_DEPTH = 100;
const LINK = ' rel="noopener noreferrer nofollow"';

/** Renders a document, the value of a RichText field, to HTML. Null, and what is no document, is empty. */
export function renderRichText(doc: unknown, options: RenderOptions = {}): string {
  const root = record(doc);
  if (root === undefined || root['type'] !== 'doc') return '';
  return new Renderer(options).blocks(root, 0);
}

/**
 * The rows a document names, by its mentions, its row links and the fields
 * of the project's blocks, each once, in order of table and key. Read them
 * together first, and `row` can answer from what came back.
 */
export function referencedRows(doc: unknown, spec?: RichTextSpec | null): RowReference[] {
  const rules = new BlockRules(spec);
  const found = new Map<string, RowReference>();
  const add = (table: unknown, key: unknown): void => {
    if (typeof table === 'string' && typeof key === 'string') found.set(JSON.stringify([table, key]), { table, key });
  };
  const visit = (value: unknown, depth: number): void => {
    const node = record(value);
    if (node === undefined || depth > MAX_DEPTH) return;
    const attrs = record(node['attrs']) ?? {};
    if (node['type'] === 'mention') add(attrs['table'], attrs['key']);
    for (const mark of list(node['marks'])) {
      const { type, attrs: row } = record(mark) ?? {};
      if (type === 'rowLink') add(record(row)?.['table'], record(row)?.['key']);
    }
    for (const { attr, table } of rules.get(node['type'])?.custom?.refs ?? []) add(table, attrs[attr]);
    for (const child of list(node['content'])) visit(child, depth + 1);
  };
  visit(doc, 0);
  const order = (a: string, b: string): number => (a < b ? -1 : a > b ? 1 : 0);
  return [...found.values()].sort((a, b) => order(a.table, b.table) || order(a.key, b.key));
}

function list(value: unknown): readonly unknown[] {
  return Array.isArray(value) ? value : [];
}

/** The outermost mark first, so a link that is partly bold stays one link. */
const MARK_TAGS = ['link', 'rowLink', 'bold', 'italic', 'underline', 'strike', 'code', 'comment'];

class Renderer {
  private readonly rules: BlockRules;

  constructor(private readonly options: RenderOptions) {
    this.rules = new BlockRules(options.spec);
  }

  /** The blocks in a node. An item outside its list gives its content, and in a list anything else is an item. */
  blocks(node: Record<string, unknown>, depth: number, item?: string): string {
    if (depth > MAX_DEPTH) return '';
    let out = '';
    for (const value of list(node['content'])) {
      const child = record(value);
      if (child === undefined) continue;
      const isItem = this.rules.get(child['type'])?.isItem === true;
      if (item === undefined) out += isItem ? this.blocks(child, depth + 1) : this.block(child, depth + 1);
      else if (isItem) out += this.item(item, item === child['type'] ? child : {}, this.blocks(child, depth + 1));
      else out += this.item(item, {}, this.block(child, depth + 1));
    }
    return out;
  }

  private item(type: string, node: Record<string, unknown>, content: string): string {
    if (type === 'listItem') return `<li>${content}</li>`;
    if (type === 'column') {
      const width = this.width(node);
      return `<div data-type="column"${width === undefined ? '' : ` style="--richtext-share:${width}"`}>${content}</div>`;
    }
    const checked = record(node['attrs'])?.['checked'] === true;
    return `<li data-type="taskItem" data-checked="${checked}"><input type="checkbox" disabled${checked ? ' checked' : ''}><div>${content}</div></li>`;
  }

  private block(node: Record<string, unknown>, depth: number): string {
    const type = node['type'];
    const rule = this.rules.get(type);
    // A block of a newer version, or of another project: its words are still
    // the reader's to read.
    if (rule === undefined) return list(node['content']).some(child => this.isInline(child)) ? `<p>${this.inline(node)}</p>` : this.blocks(node, depth);
    const attrs = this.attrs(rule, node);
    if (rule.custom) return this.custom(rule, attrs, node, depth);
    switch (type) {
      case 'paragraph':
        return `<p>${this.inline(node)}</p>`;
      case 'heading':
        return `<h${attrs['level']}>${this.inline(node)}</h${attrs['level']}>`;
      case 'codeBlock': {
        const language = attrs['language'] ? ` class="language-${escape(String(attrs['language']).replace(/\s+/g, '-'))}"` : '';
        return `<pre><code${language}>${this.inline(node, true)}</code></pre>`;
      }
      case 'blockquote':
        return `<blockquote>${this.blocks(node, depth)}</blockquote>`;
      case 'callout':
        return `<div data-type="callout"${attribute('data-icon', attrs['icon'])}>${this.blocks(node, depth)}</div>`;
      case 'toggle':
        return this.toggle(node, attrs['open'] === true, depth);
      case 'bulletList':
        return `<ul>${this.blocks(node, depth, 'listItem')}</ul>`;
      case 'orderedList':
        return `<ol${attrs['start'] === 1 ? '' : attribute('start', attrs['start'])}>${this.blocks(node, depth, 'listItem')}</ol>`;
      case 'taskList':
        return `<ul data-type="taskList">${this.blocks(node, depth, 'taskItem')}</ul>`;
      case 'columns': {
        const equal = equalShare(list(node['content']).map(child => this.width(record(child) ?? {})));
        return `<div data-type="columns"${equal === undefined ? '' : ` style="--richtext-equal:${equal}"`}>${this.blocks(node, depth, 'column')}</div>`;
      }
      case 'table':
        return this.table(node, attrs, depth);
      case 'tableCell': {
        // A cell with no table around it is a line of text.
        const text = this.inline(node);
        return text === '' ? '' : `<p>${text}</p>`;
      }
      case 'horizontalRule':
        return '<hr>';
      case 'image': {
        const src = attrs['attachment'] ? this.attachment(attrs['attachment']) : attrs['src'];
        const alt = String(attrs['alt'] ?? '');
        if (!isSafeUrl(src, 'src')) return alt === '' ? '' : `<p>${escape(alt)}</p>`;
        return `<img src="${escape(src)}" alt="${escape(alt)}"${attribute('title', attrs['title'])}>`;
      }
      case 'file': {
        const href = this.attachment(attrs['attachment']);
        const name = escape(String(attrs['name'] ?? ''));
        return `<p data-type="file">${isSafeUrl(href, 'href') ? `<a href="${escape(href)}"${LINK}>${name}</a>` : name}</p>`;
      }
      default:
        return this.blocks(node, depth);
    }
  }

  private attrs(rule: BlockRule, node: Record<string, unknown>): Record<string, unknown> {
    const given = record(node['attrs']) ?? {};
    return takeAttrs(rule.attrs, name => (Object.prototype.hasOwnProperty.call(given, name) ? given[name] : undefined));
  }

  /** The share of the width a column asks for. */
  private width(node: Record<string, unknown>): unknown {
    return node['type'] === 'column' ? this.attrs(this.rules.get('column')!, node)['width'] : undefined;
  }

  /** A table, its header row in a head of its own. A row a document has too short or too long is made to fit, and what is no part of a table goes after it. */
  private table(node: Record<string, unknown>, attrs: Record<string, unknown>, depth: number): string {
    const strays: unknown[] = [];
    const parts = (from: Record<string, unknown>, ...types: string[]): Record<string, unknown>[] =>
      list(from['content']).flatMap(value => {
        const child = record(value);
        if (child !== undefined && types.includes(child['type'] as string)) return [child];
        strays.push(value);
        return [];
      });
    const all = parts(node, 'tableColumn', 'tableRow');
    const columns = all.filter(part => part['type'] === 'tableColumn').map(column => this.attrs(this.rules.get('tableColumn')!, column));
    const rows = all.filter(part => part['type'] === 'tableRow').map(row => parts(row, 'tableCell').map(cell => this.inline(cell)));
    const count = Math.min(MOST_COLUMNS, rows.reduce((most, row) => Math.max(most, row.length), columns.length));
    let out = '';
    if (count > 0 && rows.length > 0) {
      const lines = rows.map((row, y) => {
        const cells = Array.from({ length: count }, (_, x) => {
          const text = x === count - 1 ? row.slice(x).filter((cell, i) => i === 0 || cell !== '').join('<br>') : (row[x] ?? '');
          const scope = attrs['headerRow'] === true && y === 0 ? 'col' : attrs['headerColumn'] === true && x === 0 ? 'row' : undefined;
          const align = attribute('style', columns[x]?.['align'] && `text-align:${columns[x]['align']}`);
          return scope === undefined ? `<td${align}>${text}</td>` : `<th scope="${scope}"${align}>${text}</th>`;
        });
        return `<tr>${cells.join('')}</tr>`;
      });
      const cols = columns.slice(0, count).map(({ width }) => `<col${attribute('style', width && `width:${width}px`)}>`);
      const head = attrs['headerRow'] === true ? 1 : 0;
      out = [
        '<table>',
        columns.some(column => column['width'] !== undefined) ? `<colgroup>${cols.join('')}</colgroup>` : '',
        head > 0 ? `<thead>${lines[0]}</thead>` : '',
        lines.length > head ? `<tbody>${lines.slice(head).join('')}</tbody>` : '',
        '</table>',
      ].join('');
    }
    return out + this.blocks({ content: strays }, depth);
  }

  private toggle(node: Record<string, unknown>, open: boolean, depth: number): string {
    const [first, ...rest] = list(node['content']);
    const title = record(first);
    // A paragraph is not allowed in a summary, and its text is.
    const summary = title === undefined ? '' : title['type'] === 'paragraph' ? this.inline(title) : this.blocks({ content: [title] }, depth);
    return `<details${open ? ' open' : ''}><summary>${summary}</summary>${this.blocks({ content: rest }, depth)}</details>`;
  }

  private custom(rule: BlockRule, attrs: Record<string, unknown>, node: Record<string, unknown>, depth: number): string {
    const name = rule.custom!.name;
    const content = new SafeHtml(rule.content === 'blocks' ? this.blocks(node, depth) : '');
    const blocks = this.options.blocks ?? {};
    const render = Object.prototype.hasOwnProperty.call(blocks, name) ? blocks[name] : undefined;
    if (render === undefined) return `<div data-block="${escape(name)}">${content.toString()}</div>`;
    const out: unknown = render({ attrs, content });
    // A plain string from a hook is text, never markup.
    return out instanceof SafeHtml ? out.toString() : escape(String(out ?? ''));
  }

  private attachment(id: unknown): unknown {
    return typeof id === 'string' ? this.options.attachment?.(id) : undefined;
  }

  private isInline(value: unknown): boolean {
    const type = record(value)?.['type'];
    return type === 'text' || atomRules(type) !== undefined;
  }

  private inline(node: Record<string, unknown>, code = false): string {
    let out = '';
    let open: { readonly start: string; readonly end: string }[] = [];
    for (const value of list(node['content'])) {
      const child = record(value);
      if (child === undefined) continue;
      const content = this.leaf(child, code);
      if (content === '') continue;
      const tags = this.marks(child, code);
      let same = 0;
      while (same < open.length && same < tags.length && open[same]!.start === tags[same]!.start) same++;
      for (const tag of open.slice(same).reverse()) out += tag.end;
      for (const tag of tags.slice(same)) out += tag.start;
      out += content;
      open = tags;
    }
    for (const tag of [...open].reverse()) out += tag.end;
    return out;
  }

  private leaf(node: Record<string, unknown>, code: boolean): string {
    if (node['type'] === 'text') return typeof node['text'] === 'string' ? escape(node['text']) : '';
    const rules = atomRules(node['type']);
    const attrs = rules && takeRequired(rules, node['attrs']);
    if (attrs === undefined) return '';
    if (node['type'] === 'hardBreak') return code ? '\n' : '<br>';
    if (code) return '';
    const row = this.options.row?.({ table: attrs['table'] as string, key: attrs['key'] as string });
    if (!row) return `<span data-type="mention" data-unavailable>${escape(this.options.unavailable ?? '')}</span>`;
    const title = escape(String(row.title));
    return isSafeUrl(row.url, 'href') ? `<a data-type="mention" href="${escape(row.url)}">${title}</a>` : `<span data-type="mention">${title}</span>`;
  }

  private marks(node: Record<string, unknown>, code: boolean): { start: string; end: string }[] {
    const given = list(node['marks']).flatMap(value => {
      const type = record(value)?.['type'];
      const rules = markRules(type);
      if (rules === undefined || (code && type !== 'comment')) return [];
      const attrs = takeRequired(rules, record(value)!['attrs']);
      return attrs === undefined ? [] : [{ type: type as string, attrs }];
    });
    const out: { start: string; end: string }[] = [];
    // One link in another is no HTML, and a mention is a link already.
    let linked = node['type'] === 'mention';
    for (const type of MARK_TAGS) {
      for (const { attrs } of given.filter(mark => mark.type === type)) {
        if (type === 'link' || type === 'rowLink') {
          const row = type === 'rowLink' ? this.options.row?.({ table: attrs['table'] as string, key: attrs['key'] as string }) : undefined;
          const href = type === 'link' ? attrs['href'] : row?.url;
          if (linked || !isSafeUrl(href, 'href')) continue;
          linked = true;
          out.push({ start: `<a href="${escape(href)}"${attribute('title', type === 'link' ? attrs['title'] : row?.title)}${type === 'link' ? LINK : ''}>`, end: '</a>' });
        } else if (type === 'comment') {
          if (this.options.comments) out.push({ start: `<span data-comment="${escape(String(attrs['thread']))}">`, end: '</span>' });
        } else {
          const tag = { bold: 'strong', italic: 'em', underline: 'u', strike: 's', code: 'code' }[type]!;
          if (!out.some(one => one.start === `<${tag}>`)) out.push({ start: `<${tag}>`, end: `</${tag}>` });
        }
      }
    }
    return out;
  }
}

function attribute(name: string, value: unknown): string {
  return value === undefined || value === null || value === '' ? '' : ` ${name}="${escape(String(value))}"`;
}

export type { RichTextNode, RichTextSpec };
