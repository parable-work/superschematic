// The ProseMirror schema of a RichText field (#1348): the standard blocks
// and marks and the field's own blocks. Every block that holds blocks takes
// any number of them, none included, because two valid edits can merge into
// a document that a stricter rule would refuse, and the editor would then
// drop the block.
//
// parseDOM takes in only what the rules in spec.ts take, so pasted HTML
// brings in no unknown node, attribute or unsafe url. toDOM writes no url
// the rules refuse either, whatever a document holds.

import { Schema, type DOMOutputSpec, type MarkSpec, type Node as ProseNode, type NodeSpec, type TagParseRule } from 'prosemirror-model';

import {
  ATOMS,
  BlockRules,
  EXPANDING_MARKS,
  ID_ATTRIBUTE,
  MARKS,
  isSafeUrl,
  record,
  takeAttrs,
  takeRequired,
  type AttrRule,
  type CustomBlockSpec,
  type RichTextSpec,
} from './spec.js';
import { HEADER_COLUMN, HEADER_ROW, readGrid, readHeaders } from './table-html.js';

type AttrRules = Readonly<Record<string, AttrRule>>;

function attributes(rules: AttrRules, optional = true): NonNullable<NodeSpec['attrs']> {
  const out: Record<string, { default?: unknown; validate: (value: unknown) => void }> = {};
  for (const [name, rule] of Object.entries(rules)) {
    out[name] = {
      ...(optional || !rule.required ? { default: rule.default ?? null } : {}),
      validate: value => {
        if (value !== null && value !== undefined && !rule.accepts(value)) throw new RangeError(`richtext: ${name} does not take this value`);
      },
    };
  }
  return out;
}

const idAttribute = {
  default: null,
  validate: (value: unknown): void => {
    if (value !== null && (typeof value !== 'string' || value.length === 0 || value.length > 64)) throw new RangeError('richtext: a block id is a string of 1 to 64 characters');
  },
};

const idOf = (node: ProseNode): Record<string, string> => (typeof node.attrs['id'] === 'string' ? { [ID_ATTRIBUTE]: node.attrs['id'] } : {});

/** A parse rule whose attributes pass the block's rules, or that does not match when they do not hold together. */
function parse(tag: string, rules: AttrRules, read: (dom: HTMLElement) => Readonly<Record<string, unknown>> | false = () => ({}), more: Partial<TagParseRule> = {}): TagParseRule {
  return {
    tag,
    ...more,
    getAttrs: dom => {
      const given = read(dom);
      if (given === false) return false;
      const attrs = takeAttrs(rules, name => given[name]);
      for (const [name, rule] of Object.entries(rules)) if (rule.required && !(name in attrs)) return false;
      const id = dom.getAttribute(ID_ATTRIBUTE);
      return { ...attrs, ...(id && id.length <= 64 ? { id } : {}) };
    },
  };
}

/** Where a block that draws a button beside its content keeps the content. */
const body = (dom: Node): HTMLElement => (dom as HTMLElement).querySelector<HTMLElement>(':scope > div') ?? (dom as HTMLElement);

function number(value: string | null): number | null {
  return value !== null && /^-?\d+$/.test(value) ? Number(value) : null;
}

function standardNodes(rules: BlockRules): Record<string, NodeSpec> {
  const attrs = (type: string): AttrRules => rules.get(type)!.attrs;
  const block = (type: string, spec: NodeSpec): NodeSpec => ({ group: 'block', ...spec, attrs: { id: idAttribute, ...attributes(attrs(type)) } });
  const list = (dom: HTMLElement): boolean => dom.getAttribute('data-type') === 'taskList';
  return {
    paragraph: block('paragraph', {
      content: 'inline*',
      parseDOM: [parse('p', attrs('paragraph'))],
      toDOM: node => ['p', idOf(node), 0],
    }),
    heading: block('heading', {
      content: 'inline*',
      defining: true,
      parseDOM: [1, 2, 3, 4, 5, 6].map(level => parse(`h${level}`, attrs('heading'), () => ({ level }))),
      toDOM: node => [`h${Number(node.attrs['level'])}`, idOf(node), 0],
    }),
    codeBlock: block('codeBlock', {
      content: 'text*',
      marks: 'comment',
      code: true,
      defining: true,
      parseDOM: [
        parse(
          'pre',
          attrs('codeBlock'),
          dom => ({ language: dom.getAttribute('data-language') ?? /(?:^|\s)language-(\S+)/.exec(dom.querySelector('code')?.className ?? '')?.[1] }),
          { preserveWhitespace: 'full' },
        ),
      ],
      toDOM: node => ['pre', { ...idOf(node), ...(node.attrs['language'] ? { 'data-language': String(node.attrs['language']) } : {}) }, ['code', 0]],
    }),
    blockquote: block('blockquote', {
      content: 'block*',
      defining: true,
      parseDOM: [parse('blockquote', attrs('blockquote'))],
      toDOM: node => ['blockquote', idOf(node), 0],
    }),
    callout: block('callout', {
      content: 'block*',
      defining: true,
      parseDOM: [parse('div[data-type="callout"]', attrs('callout'), dom => ({ icon: dom.getAttribute('data-icon') }))],
      toDOM: node => ['div', { 'data-type': 'callout', ...idOf(node), ...(node.attrs['icon'] ? { 'data-icon': String(node.attrs['icon']) } : {}) }, 0],
    }),
    toggle: block('toggle', {
      content: 'block*',
      defining: true,
      parseDOM: [
        parse(
          'div[data-type="toggle"]',
          attrs('toggle'),
          dom => ({ open: dom.hasAttribute('data-open') ? dom.getAttribute('data-open') === 'true' : undefined }),
          { contentElement: body },
        ),
        parse('details', attrs('toggle'), dom => ({ open: dom.hasAttribute('open') })),
      ],
      toDOM: node => {
        const { open } = node.attrs;
        return [
          'div',
          { 'data-type': 'toggle', ...idOf(node), ...(typeof open === 'boolean' ? { 'data-open': String(open) } : {}) },
          ['span', { 'data-toggle-button': '', role: 'button', 'aria-expanded': String(open === true), contenteditable: 'false' }],
          ['div', 0],
        ];
      },
    }),
    bulletList: block('bulletList', {
      group: 'block list',
      content: 'listItem*',
      parseDOM: [parse('ul', attrs('bulletList'), dom => (list(dom) ? false : {}))],
      toDOM: node => ['ul', idOf(node), 0],
    }),
    orderedList: block('orderedList', {
      group: 'block list',
      content: 'listItem*',
      parseDOM: [parse('ol', attrs('orderedList'), dom => ({ start: number(dom.getAttribute('start')) }))],
      toDOM: node => ['ol', { ...idOf(node), ...(node.attrs['start'] === 1 ? {} : { start: Number(node.attrs['start']) }) }, 0],
    }),
    taskList: block('taskList', {
      group: 'block list',
      content: 'taskItem*',
      parseDOM: [parse('ul[data-type="taskList"]', attrs('taskList'), () => ({}), { priority: 60 })],
      toDOM: node => ['ul', { 'data-type': 'taskList', ...idOf(node) }, 0],
    }),
    listItem: {
      ...block('listItem', { content: 'block*', defining: true, parseDOM: [parse('li', attrs('listItem'))], toDOM: node => ['li', idOf(node), 0] }),
      group: undefined,
    },
    taskItem: {
      ...block('taskItem', {
        content: 'block*',
        defining: true,
        parseDOM: [
          parse('li[data-type="taskItem"]', attrs('taskItem'), dom => ({ checked: dom.getAttribute('data-checked') === 'true' }), {
            priority: 60,
            contentElement: body,
          }),
        ],
        toDOM: node => {
          const checked = node.attrs['checked'] === true;
          return [
            'li',
            { 'data-type': 'taskItem', 'data-checked': String(checked), ...idOf(node) },
            ['span', { 'data-task-box': '', role: 'checkbox', 'aria-checked': String(checked), contenteditable: 'false' }],
            ['div', 0],
          ];
        },
      }),
      group: undefined,
    },
    horizontalRule: block('horizontalRule', { parseDOM: [parse('hr', attrs('horizontalRule'))], toDOM: node => ['hr', idOf(node)] }),
    image: block('image', {
      draggable: true,
      parseDOM: [
        parse('img', attrs('image'), dom => {
          const attachment = dom.getAttribute('data-attachment');
          const src = dom.getAttribute('src');
          if (!attachment && !isSafeUrl(src, 'src')) return false;
          return { ...(attachment ? { attachment } : { src }), alt: dom.getAttribute('alt'), title: dom.getAttribute('title') };
        }),
      ],
      toDOM: node => {
        const { src, attachment, alt, title } = node.attrs;
        return [
          'img',
          {
            ...idOf(node),
            ...(attachment ? { 'data-attachment': String(attachment) } : isSafeUrl(src, 'src') ? { src } : {}),
            ...(alt ? { alt: String(alt) } : {}),
            ...(title ? { title: String(title) } : {}),
          },
        ];
      },
    }),
    file: block('file', {
      draggable: true,
      parseDOM: [
        parse('div[data-type="file"]', attrs('file'), dom =>
          dom.getAttribute('data-attachment') ? { attachment: dom.getAttribute('data-attachment'), name: dom.getAttribute('data-name') } : false,
        ),
      ],
      toDOM: node => {
        const name = String(node.attrs['name'] ?? '');
        return ['div', { 'data-type': 'file', ...idOf(node), 'data-attachment': String(node.attrs['attachment'] ?? ''), 'data-name': name }, name];
      },
    }),
    columns: block('columns', {
      content: 'column*',
      isolating: true,
      parseDOM: [parse('div[data-type="columns"]', attrs('columns'))],
      toDOM: node => ['div', { 'data-type': 'columns', ...idOf(node) }, 0],
    }),
    column: {
      ...block('column', {
        content: 'block*',
        // Backspace at the start of one does not join it to the one before.
        isolating: true,
        parseDOM: [parse('div[data-type="column"]', attrs('column'), dom => ({ width: number(dom.getAttribute('data-width')) }))],
        toDOM: node => {
          const width = node.attrs['width'] as number | null;
          return ['div', { 'data-type': 'column', ...idOf(node), ...(width ? { 'data-width': String(width), style: `--richtext-share: ${width}` } : {}) }, 0];
        },
      }),
      group: undefined,
    },
    ...tableNodes(attrs),
  };
}

/**
 * A table, whose columns are nodes as its rows are. No column, row or cell is
 * selected by itself, so none can be deleted out of the grid, and a cursor
 * stands only in the text of a cell. That a cell is a header, and the side
 * its text stands at, are the table's and the column's to say: look.ts
 * writes them on the cells.
 */
function tableNodes(attrs: (type: string) => AttrRules): Record<string, NodeSpec> {
  const part = (type: string, spec: NodeSpec): NodeSpec => ({ selectable: false, ...spec, attrs: { id: idAttribute, ...attributes(attrs(type)) } });
  return {
    table: part('table', {
      group: 'block',
      content: 'tableColumn* tableRow*',
      isolating: true,
      selectable: true,
      // The columns, rows and cells have no rule of their own: only the
      // whole element says what grid they are.
      parseDOM: [parse('table', attrs('table'), dom => readHeaders(dom) ?? false, { getContent: (dom, schema) => readGrid(dom as HTMLElement, schema) })],
      // The element around it scrolls a table too wide for the page.
      toDOM: node => [
        'div',
        { 'data-type': 'table' },
        ['table', { ...idOf(node), [HEADER_ROW]: String(node.attrs['headerRow'] === true), [HEADER_COLUMN]: String(node.attrs['headerColumn'] === true) }, 0],
      ],
    }),
    tableColumn: part('tableColumn', {
      toDOM: node => {
        const { align, width } = node.attrs;
        return ['col', { ...idOf(node), ...(align ? { 'data-align': String(align) } : {}), ...(width ? { 'data-width': String(width), style: `width: ${Number(width)}px` } : {}) }];
      },
    }),
    tableRow: part('tableRow', { content: 'tableCell*', toDOM: node => ['tr', idOf(node), 0] }),
    tableCell: part('tableCell', {
      content: 'inline*',
      isolating: true,
      toDOM: node => ['td', idOf(node), 0],
    }),
  };
}

function customNode(spec: CustomBlockSpec, rules: AttrRules): NodeSpec {
  return {
    group: 'block',
    ...(spec.content === 'blocks' ? { content: 'block*', defining: true } : { draggable: true }),
    attrs: { id: idAttribute, ...attributes(rules) },
    parseDOM: [
      parse(`div[data-block="${spec.name}"]`, rules, dom => {
        try {
          return record(JSON.parse(dom.getAttribute('data-attrs') ?? '{}')) ?? false;
        } catch {
          return false;
        }
      }),
    ],
    toDOM: (node): DOMOutputSpec => {
      const { id: _, ...attrs } = node.attrs;
      const dom = { 'data-block': spec.name, 'data-attrs': JSON.stringify(attrs), ...idOf(node) };
      return spec.content === 'blocks' ? ['div', dom, 0] : ['div', dom, spec.name];
    },
  };
}

const inlineNodes: Record<string, NodeSpec> = {
  hardBreak: {
    group: 'inline',
    inline: true,
    selectable: false,
    linebreakReplacement: true,
    parseDOM: [{ tag: 'br' }],
    toDOM: () => ['br'],
    leafText: () => '\n',
  },
  mention: {
    group: 'inline',
    inline: true,
    atom: true,
    attrs: attributes(ATOMS['mention']!, false),
    parseDOM: [
      {
        tag: 'span[data-type="mention"]',
        getAttrs: dom => takeRequired(ATOMS['mention']!, { table: dom.getAttribute('data-table'), key: dom.getAttribute('data-key') }) ?? false,
      },
    ],
    // What a mention says is its row's title, which the document does not
    // hold (#1348): a node view the project gives writes it.
    toDOM: node => ['span', { 'data-type': 'mention', 'data-table': String(node.attrs['table']), 'data-key': String(node.attrs['key']) }, '@'],
  },
};

const plain = (tags: string[], styles: { style: string; getAttrs?: (value: string) => false | null }[], tag: string): MarkSpec => ({
  parseDOM: [...tags.map(name => ({ tag: name })), ...styles],
  toDOM: () => [tag, 0],
});

const marks: Record<string, MarkSpec> = {
  link: {
    attrs: attributes(MARKS['link']!, false),
    parseDOM: [
      {
        tag: 'a[href]:not([data-type="rowLink"])',
        getAttrs: dom => takeRequired(MARKS['link']!, { href: dom.getAttribute('href'), title: dom.getAttribute('title') }) ?? false,
      },
    ],
    toDOM: mark => {
      const { href, title } = mark.attrs;
      return ['a', { ...(isSafeUrl(href, 'href') ? { href } : {}), ...(title ? { title: String(title) } : {}), rel: 'noopener noreferrer nofollow' }, 0];
    },
  },
  rowLink: {
    attrs: attributes(MARKS['rowLink']!, false),
    parseDOM: [
      {
        tag: 'a[data-type="rowLink"]',
        getAttrs: dom => takeRequired(MARKS['rowLink']!, { table: dom.getAttribute('data-table'), key: dom.getAttribute('data-key') }) ?? false,
      },
    ],
    toDOM: mark => ['a', { 'data-type': 'rowLink', 'data-table': String(mark.attrs['table']), 'data-key': String(mark.attrs['key']) }, 0],
  },
  bold: plain(['strong', 'b'], [{ style: 'font-weight', getAttrs: value => (/^(bold(er)?|[6-9]\d{2})$/.test(value) ? null : false) }], 'strong'),
  italic: plain(['em', 'i'], [{ style: 'font-style=italic' }], 'em'),
  underline: plain(['u'], [{ style: 'text-decoration=underline' }, { style: 'text-decoration-line=underline' }], 'u'),
  strike: plain(['s', 'del', 'strike'], [{ style: 'text-decoration=line-through' }, { style: 'text-decoration-line=line-through' }], 's'),
  code: { ...plain(['code'], [], 'code'), code: true },
  comment: {
    attrs: attributes(MARKS['comment']!, false),
    // Several threads may hang on one phrase.
    excludes: '',
    parseDOM: [{ tag: 'span[data-comment]', getAttrs: dom => takeRequired(MARKS['comment']!, { thread: dom.getAttribute('data-comment') }) ?? false }],
    toDOM: mark => ['span', { 'data-comment': String(mark.attrs['thread']) }, 0],
  },
};

/** The nodes and marks of a field, for a schema of your own or an editor over ProseMirror. */
export function richTextSpecs(spec?: RichTextSpec | null): { nodes: Record<string, NodeSpec>; marks: Record<string, MarkSpec> } {
  const rules = new BlockRules(spec);
  // An editor that needs a block makes the first one here, the paragraph.
  const nodes: Record<string, NodeSpec> = { doc: { content: 'block*' }, ...standardNodes(rules) };
  for (const block of rules.custom) nodes[block.name] = customNode(block, rules.get(block.name)!.attrs);
  Object.assign(nodes, inlineNodes, { text: { group: 'inline' } });
  const expanding = Object.fromEntries(
    Object.entries(marks).map(([name, mark]) => [name, EXPANDING_MARKS.includes(name) ? mark : { ...mark, inclusive: false }]),
  );
  return { nodes, marks: expanding };
}

/**
 * The ProseMirror schema of a RichText field. `spec` is the value of
 * x-rich-text in the field's JSON Schema, which lists the project's blocks.
 */
export function richTextSchema(spec?: RichTextSpec | null): Schema {
  const { nodes, marks: all } = richTextSpecs(spec);
  return new Schema({ nodes, marks: all, topNode: 'doc' });
}
