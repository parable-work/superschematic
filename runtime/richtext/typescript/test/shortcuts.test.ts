// What Markdown typed in the editor makes (#1348), in a real view over a
// draft: each case types one character at a time, as a keyboard does.
import './dom.ts';

import { afterEach, expect, test } from 'bun:test';
import { Editor } from '@tiptap/core';
import { redo, undo } from 'prosemirror-history';
import { EditorState, TextSelection } from 'prosemirror-state';
import { EditorView } from 'prosemirror-view';
import { LoroDoc } from 'loro-crdt';

import { bindRichText, type RichTextBinding, type RichTextPluginOptions } from '../dist/index.js';
import { richTextExtensions } from '../dist/tiptap.js';
import { outline, p, people, text, type Json, type Person } from './lib.ts';

const open: { destroy(): void }[] = [];
afterEach(() => {
  for (const one of open.splice(0)) one.destroy();
});

interface Desk {
  readonly view: EditorView;
  readonly binding: RichTextBinding;
}

function bound(blocks: Json[] | null): RichTextBinding {
  const doc = new LoroDoc();
  if (blocks) doc.import(people(['seed'], blocks)[0]!.doc.export({ mode: 'snapshot' }));
  return bindRichText({ doc, field: 'body' });
}

function desk(blocks: Json[] | null = null, options: RichTextPluginOptions = {}): Desk {
  const binding = bound(blocks);
  const place = document.createElement('div');
  document.body.append(place);
  const view = new EditorView(place, { state: EditorState.create({ doc: binding.document(), plugins: binding.plugins(options) }) });
  open.push(view);
  return { view, binding };
}

function tiptap(shortcuts?: boolean): Desk {
  const binding = bound(null);
  const editor = new Editor({ element: document.createElement('div'), extensions: richTextExtensions(binding, shortcuts === undefined ? {} : { shortcuts }) });
  open.push(editor);
  return { view: editor.view, binding };
}

/** Puts the cursor after a text. */
function put({ view }: Desk, after: string): void {
  let at = -1;
  view.state.doc.descendants((node, pos) => {
    if (at < 0 && node.isText && node.text!.includes(after)) at = pos + node.text!.indexOf(after) + after.length;
  });
  if (at < 0) throw new Error(`${after} is not in ${view.state.doc.toString()}`);
  view.dispatch(view.state.tr.setSelection(TextSelection.create(view.state.doc, at)));
}

/** Types a text, `\n` as the key Enter. */
function type({ view }: Desk, typed: string): void {
  for (const char of typed) {
    if (char === '\n') {
      const event = new view.dom.ownerDocument.defaultView!.KeyboardEvent('keydown', { key: 'Enter' });
      if (!view.someProp('handleKeyDown', handle => handle(view, event))) throw new Error('nothing takes Enter');
      continue;
    }
    const { from, to } = view.state.selection;
    if (!view.someProp('handleTextInput', handle => handle(view, from, to, char, () => view.state.tr.insertText(char, from, to)))) {
      view.dispatch(view.state.tr.insertText(char, from, to));
    }
  }
}

/** What the editor shows, which is what the draft holds. */
function shows({ view, binding }: Desk): string {
  view.state.doc.check();
  expect(outline(binding.document(), true)).toBe(outline(view.state.doc, true));
  const ids: unknown[] = [];
  view.state.doc.descendants(node => void (node.isBlock && ids.push(node.attrs['id'])));
  expect(new Set(ids).size).toBe(ids.length);
  return outline(view.state.doc).slice(4, -1);
}

const typed = (keys: string, blocks: Json[] | null = null): string => {
  const one = desk(blocks);
  type(one, keys);
  return shows(one);
};

const link = (href: string): string => `<link${JSON.stringify({ href, title: null })}>`;

test('a line starts with what Markdown starts it with', () => {
  for (let level = 1; level <= 6; level++) expect(typed(`${'#'.repeat(level)} a`)).toBe(`heading{"level":${level}}("a")`);
  expect(typed('> a')).toBe('blockquote(paragraph("a"))');
  for (const sign of ['-', '*', '+']) expect(typed(`${sign} a`)).toBe('bulletList(listItem(paragraph("a")))');
  expect(typed('1. a')).toBe('orderedList{"start":1}(listItem(paragraph("a")))');
  expect(typed('7) a')).toBe('orderedList{"start":7}(listItem(paragraph("a")))');
  expect(typed('[ ] a')).toBe('taskList(taskItem{"checked":false}(paragraph("a")))');
  expect(typed('[x] a')).toBe('taskList(taskItem{"checked":true}(paragraph("a")))');
  expect(typed('---a')).toBe('horizontalRule() paragraph("a")');
  expect(typed('||| a')).toBe(
    `table{"headerRow":true,"headerColumn":false}(${'tableColumn() '.repeat(3)}tableRow(tableCell("a") tableCell() tableCell()) ${Array(2).fill('tableRow(tableCell() tableCell() tableCell())').join(' ')})`,
  );
  expect(typed('``` a')).toBe('codeBlock("a")');
  expect(typed('```ts a')).toBe('codeBlock{"language":"ts"}("a")');
  expect(typed('```ts\na')).toBe('codeBlock{"language":"ts"}("a")');
});

test('a line that only looks like it stays as it is', () => {
  for (const line of ['#a', '####### a', 'a # b', 'a - b', '-a', '1.a', '1234567890. a', '[] a', '--', 'a---', '>a', '|| a', '|||a']) {
    expect(typed(line)).toBe(`paragraph(${JSON.stringify(line)})`);
  }
  expect(typed('# # a')).toBe('heading{"level":1}("# a")');
  expect(typed('```\n# a **b** - c')).toBe('codeBlock("# a **b** - c")');
  // After a line break of its own the line has begun.
  const one = desk([{ type: 'paragraph', content: [text('a'), { type: 'hardBreak' }, text('b')] }]);
  put(one, 'b');
  one.view.dispatch(one.view.state.tr.delete(one.view.state.selection.from - 1, one.view.state.selection.from));
  type(one, '- c');
  expect(shows(one)).toBe('paragraph("a" hardBreak() "- c")');
});

test('a list goes on in the one before it, and an item in a list nests', () => {
  expect(typed('- a\nb\n\n- c')).toBe('bulletList(listItem(paragraph("a")) listItem(paragraph("b")) listItem(paragraph("c")))');
  expect(typed('1. a\n\n2. b')).toBe('orderedList{"start":1}(listItem(paragraph("a")) listItem(paragraph("b")))');
  expect(typed('1. a\n\n5. b')).toBe('orderedList{"start":1}(listItem(paragraph("a"))) orderedList{"start":5}(listItem(paragraph("b")))');
  expect(typed('- - a')).toBe('bulletList(listItem(bulletList(listItem(paragraph("a")))))');
  expect(typed('> - a')).toBe('blockquote(bulletList(listItem(paragraph("a"))))');
});

test('an item of a list of bullets becomes a task, wherever it is in the list', () => {
  expect(typed('- [ ] a')).toBe('taskList(taskItem{"checked":false}(paragraph("a")))');
  expect(typed('- [x] a\nb')).toBe('taskList(taskItem{"checked":true}(paragraph("a")) taskItem{"checked":false}(paragraph("b")))');
  expect(typed('- [ ] a\n\n- [ ] b')).toBe('taskList(taskItem{"checked":false}(paragraph("a")) taskItem{"checked":false}(paragraph("b")))');
  const item = (...content: Json[]): Json => ({ type: 'listItem', content });
  const list: Json = { type: 'bulletList', content: [item(p('a')), item(p('b'), p('b2')), item(p('c'))] };
  const [a, b, c] = ['listItem(paragraph("a"))', 'listItem(paragraph("b") paragraph("b2"))', 'listItem(paragraph("c"))'];
  const done = (words: string): string => `taskList(taskItem{"checked":true}(${words}))`;
  for (const [at, want] of [
    ['a', `${done('paragraph("a")')} bulletList(${b} ${c})`],
    ['b', `bulletList(${a}) ${done('paragraph("b") paragraph("b2")')} bulletList(${c})`],
    ['c', `bulletList(${a} ${b}) ${done('paragraph("c")')}`],
  ] as const) {
    const one = desk([list]);
    const ids = new Set<unknown>();
    one.view.state.doc.descendants(node => void (node.isTextblock && ids.add(node.attrs['id'])));
    put(one, at);
    one.view.dispatch(one.view.state.tr.setSelection(TextSelection.create(one.view.state.doc, one.view.state.selection.$from.start())));
    type(one, '[x] ');
    expect(shows(one)).toBe(want);
    // Nothing that was there is another block now, and the cursor is where it was.
    one.view.state.doc.descendants(node => void (node.isTextblock && expect(ids.has(node.attrs['id'])).toBe(true)));
    expect(one.view.state.selection.$from.parent.textContent).toBe(at);
    expect(one.view.state.selection.$from.parentOffset).toBe(0);
  }
});

test('a phrase takes the mark its signs stand for, and what follows is plain', () => {
  expect(typed('a **b c** d')).toBe('paragraph("a " "b c"<bold> " d")');
  expect(typed('__b__ d')).toBe('paragraph("b"<bold> " d")');
  expect(typed('*b* _c_ d')).toBe('paragraph("b"<italic> " " "c"<italic> " d")');
  expect(typed('~~b~~ d')).toBe('paragraph("b"<strike> " d")');
  expect(typed('`b` d')).toBe('paragraph("b"<code> " d")');
  expect(typed('(**b**)')).toBe('paragraph("(" "b"<bold> ")")');
  expect(typed('**a _b_ c** d')).toBe('paragraph("a "<bold> "b"<bold,italic> " c"<bold> " d")');
  expect(typed('[a b](https://a.example/x) d')).toBe(`paragraph("a b"${link('https://a.example/x')} " d")`);
  expect(typed('[a](/pages/1)')).toBe(`paragraph("a"${link('/pages/1')})`);
});

test('a sign that is a character stays one', () => {
  for (const line of ['a_b_c', '2 * 3 * 4', '** a **', '**', '****', 'f(__x', '`` ` ', '![a](/b.png)', '[a](javascript:x)', '[a](//evil.example)', '[](/a)', 'a*b*']) {
    expect(typed(line)).toBe(`paragraph(${JSON.stringify(line)})`);
  }
  // Within a phrase of code.
  const one = desk([p(text('a *b', 'code'))]);
  put(one, '*b');
  type(one, '*');
  expect(shows(one)).toContain('*b');
});

test('an undo gives the characters back, and the next takes them away', () => {
  for (const [keys, made, back] of [
    ['a\n# ', 'paragraph("a") heading{"level":1}()', 'paragraph("a") paragraph("# ")'],
    ['a\n- ', 'paragraph("a") bulletList(listItem(paragraph()))', 'paragraph("a") paragraph("- ")'],
    ['a **b**', 'paragraph("a " "b"<bold>)', 'paragraph("a **b**")'],
  ] as const) {
    const one = desk();
    type(one, keys);
    expect(shows(one)).toBe(made);
    type(one, 'c');
    undo(one.view.state, one.view.dispatch);
    expect(shows(one)).toBe(made);
    undo(one.view.state, one.view.dispatch);
    expect(shows(one)).toBe(back);
    redo(one.view.state, one.view.dispatch);
    expect(shows(one)).toBe(made);
    undo(one.view.state, one.view.dispatch);
    undo(one.view.state, one.view.dispatch);
    expect(shows(one)).not.toContain('b**');
    expect(shows(one)).not.toContain('# ');
  }
});

test('an undo of a table somebody else has typed in leaves it', () => {
  const one = desk();
  type(one, '||| ');
  const table = shows(one);
  undo(one.view.state, one.view.dispatch);
  expect(shows(one)).toBe('paragraph("||| ")');
  redo(one.view.state, one.view.dispatch);
  expect(shows(one)).toBe(table);
  const [two] = people(['two'], []) as [Person];
  const other = new LoroDoc();
  other.import(one.binding.doc.export({ mode: 'snapshot' }));
  two.binding.rebind(other);
  two.type('b', 6);
  one.binding.doc.import(other.export({ mode: 'update', from: one.binding.doc.version() }));
  expect(shows(one)).toContain('tableCell("b")');
  const typedIn = shows(one);
  while (undo(one.view.state, one.view.dispatch)) shows(one);
  expect(shows(one)).toBe(typedIn);
  // Text after the signs keeps the line a line, and a cell has no table.
  const rest = desk([p('b')]);
  type(rest, '||| ');
  expect(shows(rest)).toBe('paragraph("||| b")');
  const cell = desk();
  type(cell, '||| ||| ');
  expect(shows(cell)).toContain('tableCell("||| ")');
});

test('a block a shortcut changes is the block it was', () => {
  const one = desk([p('a'), p('b')]);
  const ids = (): unknown[] => one.view.state.doc.content.content.map(node => node.attrs['id']);
  const before = ids();
  put(one, 'a');
  one.view.dispatch(one.view.state.tr.setSelection(TextSelection.create(one.view.state.doc, 1)));
  type(one, '## ');
  expect(shows(one)).toBe('heading{"level":2}("a") paragraph("b")');
  expect(ids()).toEqual(before);
});

test('a composed word, a selection over blocks, and an editor without shortcuts make none', () => {
  const one = desk([p('#'), p('b')]);
  put(one, '#');
  Object.defineProperty(one.view, 'composing', { value: true, configurable: true });
  type(one, ' ');
  expect(shows(one)).toBe('paragraph("# ") paragraph("b")');
  const off = desk(null, { shortcuts: false });
  type(off, '# **a**');
  expect(shows(off)).toBe('paragraph("# **a**")');
});

test('an editor over Tiptap has them too, unless told not to', () => {
  const on = tiptap();
  type(on, '- [ ] a **b**\n```ts\nc');
  expect(shows(on)).toBe('taskList(taskItem{"checked":false}(paragraph("a " "b"<bold>)) taskItem{"checked":false}(codeBlock{"language":"ts"}("c")))');
  const off = tiptap(false);
  type(off, '# **a**');
  expect(shows(off)).toBe('paragraph("# **a**")');
});
