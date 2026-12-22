// Real views in a DOM (#1348): what the clipboard brings in, clicks, and
// Tiptap over the same binding.
import './dom.ts';

import { afterEach, expect, test } from 'bun:test';
import { Editor } from '@tiptap/core';
import { EditorState, TextSelection } from 'prosemirror-state';
import { EditorView } from 'prosemirror-view';
import { LoroDoc } from 'loro-crdt';

import { bindRichText, type RichTextBinding, type RichTextSpec } from '../dist/index.js';
import { richTextExtensions } from '../dist/tiptap.js';
import { block, outline, p, people, plain, text, type Json } from './lib.ts';

const open: { destroy(): void }[] = [];
afterEach(() => {
  for (const one of open.splice(0)) one.destroy();
});

const spec: RichTextSpec = {
  blocks: [{ name: 'InvoiceCard', content: 'none', attrs: { type: 'object', properties: { invoice: { type: 'string', minLength: 1 } }, required: ['invoice'], additionalProperties: false } }],
};

function draftOf(blocks: Json[]): LoroDoc {
  const doc = new LoroDoc();
  doc.import(people(['seed'], blocks, spec)[0]!.doc.export({ mode: 'snapshot' }));
  return doc;
}

function view(blocks: Json[], doc = draftOf(blocks)): { view: EditorView; binding: RichTextBinding } {
  const binding = bindRichText({ doc, field: 'body', spec });
  const place = document.createElement('div');
  document.body.append(place);
  const made = new EditorView(place, { state: EditorState.create({ doc: binding.document(), plugins: binding.plugins() }) });
  open.push(made);
  return { view: made, binding };
}

const paste = (html: string): string => {
  const one = view([p()]);
  one.view.pasteHTML(html);
  expect(outline(one.binding.document(), true)).toBe(outline(one.view.state.doc, true));
  return outline(one.view.state.doc).slice(4, -1);
};

test('pasted HTML keeps what a document can hold', () => {
  expect(paste('<h2>a</h2><p>b <strong>c</strong> <a href="https://a.example" onclick="x()">d</a></p>')).toBe(
    'heading{"level":2}("a") paragraph("b " "c"<bold> " " "d"<link{"href":"https://a.example","title":null}>)',
  );
  expect(paste('<ul><li>a</li><li><p>b</p><ul><li>c</li></ul></li></ul>')).toBe(
    'bulletList(listItem(paragraph("a")) listItem(paragraph("b") bulletList(listItem(paragraph("c")))))',
  );
  expect(paste('<pre><code class="language-ts">a\n  b</code></pre>')).toBe('codeBlock{"language":"ts"}("a\\n  b")');
  expect(paste('<img src="https://a.example/a.png" alt="a" onerror="x()"><hr>')).toBe('image{"src":"https://a.example/a.png","alt":"a"}() horizontalRule()');
});

test('pasted HTML brings in no unsafe url, unknown node or attribute', () => {
  for (const url of ['javascript:alert(1)', 'java\nscript:alert(1)', ' JaVaScRiPt:alert(1)', 'data:text/html,x', '//evil.example', '/\\evil.example', 'vbscript:x', 'file:///etc/passwd', '']) {
    const attr = url.replace(/&/g, '&amp;').replace(/"/g, '&quot;');
    expect(paste(`<p><a href="${attr}">a</a></p>`)).toBe('paragraph("a")');
    expect(paste(`<p>a</p><img src="${attr}">`)).toBe('paragraph("a")');
  }
  expect(paste('<script>x()</script><p style="position:fixed" class="x" id="y">a</p><iframe src="https://a.example"></iframe>')).toBe('paragraph("a")');
  expect(paste('<div data-block="InvoiceCard" data-attrs="{&quot;invoice&quot;:7}"></div><p>a</p>')).toBe('paragraph("a")');
  expect(paste('<div data-block="Unknown" data-attrs="{}">b</div>')).toBe('paragraph("b")');
});

test('the nodes ProseMirror reads around a pasted piece are held to the rules too', () => {
  const context = (value: unknown): string => JSON.stringify(value).replace(/"/g, '&quot;');
  const one = view([p()]);
  one.view.pasteHTML(`<p data-pm-slice="1 1 ${context(['callout', { icon: 7, id: 'x' }])}">a</p><p>b</p>`);
  one.view.state.doc.check();
  expect(plain(one.view.state.doc).trim()).toBe('a\nb');
  one.view.state.doc.descendants(node => {
    expect(node.attrs['icon'] ?? null).toBeNull();
    expect(node.attrs['id']).not.toBe('x');
  });
});

/** Copies a stretch of one editor as the clipboard has it. */
const copied = (from: EditorView, start: number, end: number): string => from.serializeForClipboard(from.state.doc.slice(start, end)).dom.innerHTML;

test('a block that is cut and pasted is the same block, and a copied one is not', () => {
  const { view: one, binding } = view([p('one'), p(text('two', { type: 'comment', attrs: { thread: 't1' } })), p('three')]);
  const ids = (): unknown[] => one.state.doc.content.content.map(node => node.attrs['id']);
  const [first, second, third] = ids();
  const from = one.state.doc.child(0).nodeSize;
  const html = copied(one, from, from + one.state.doc.child(1).nodeSize);
  one.dispatch(one.state.tr.setSelection(TextSelection.create(one.state.doc, one.state.doc.content.size - 1)));
  one.pasteHTML(html);
  // The copy: a new block, and no second place for the comment.
  expect(new Set(ids()).size).toBe(ids().length);
  expect(ids().slice(0, 3)).toEqual([first, second, third]);
  expect(outline(one.state.doc).split('comment').length).toBe(2);
  // Cut, and pasted at the start: the block itself, comment and all.
  one.dispatch(one.state.tr.delete(from, from + one.state.doc.child(1).nodeSize));
  one.dispatch(one.state.tr.insert(0, one.state.schema.node('paragraph')));
  one.dispatch(one.state.tr.setSelection(TextSelection.create(one.state.doc, 1)));
  const cut = html.replace(/data-pm-slice="[^"]*"/, 'data-pm-slice="0 0 []"');
  one.pasteHTML(cut);
  expect(ids()).toContain(second);
  expect(outline(one.state.doc)).toContain('"two"<comment{"thread":"t1"}>');
  expect(outline(binding.document(), true)).toBe(outline(one.state.doc, true));
});

test("another page's ids and comments do not come in", () => {
  const { view: one } = view([p('one')]);
  const taken = one.state.doc.child(0).attrs['id'] as string;
  one.dispatch(one.state.tr.setSelection(TextSelection.create(one.state.doc, 4)));
  one.pasteHTML(`<p data-block-id="${taken}">a</p><p data-block-id="99@99"><span data-comment="t9">b</span></p>`);
  expect(outline(one.state.doc)).not.toContain('comment');
  const ids = one.state.doc.content.content.map(node => node.attrs['id']);
  expect(new Set(ids).size).toBe(ids.length);
  expect(ids).not.toContain('99@99');
});

test('a click checks a task, and opens a toggle', () => {
  const { view: one, binding } = view([block('taskList', block('taskItem', p('a')), block('taskItem')), block('toggle', p('title'), p('body'))]);
  const press = (selector: string, nth = 0): void => {
    const target = one.dom.querySelectorAll(selector)[nth]!;
    target.dispatchEvent(new MouseEvent('mousedown', { bubbles: true, cancelable: true, button: 0 }));
  };
  press('[data-task-box]', 0);
  press('[data-task-box]', 1);
  press('[data-toggle-button]');
  expect(outline(binding.document())).toBe(
    'doc(taskList(taskItem{"checked":true}(paragraph("a")) taskItem{"checked":true}()) toggle{"open":true}(paragraph("title") paragraph("body")))',
  );
  press('[data-task-box]', 0);
  press('[data-toggle-button]');
  expect(outline(binding.document())).toContain('taskItem{"checked":false}(paragraph("a"))');
  expect(outline(binding.document())).toContain('toggle{"open":false}');
});

test('every block is drawn and read back the same', () => {
  const page: Json[] = [
    { type: 'heading', attrs: { level: 3 }, content: [text('a')] },
    { type: 'callout', attrs: { icon: 'i' }, content: [p('b')] },
    { type: 'toggle', attrs: { open: true }, content: [p('c'), p('d')] },
    { type: 'orderedList', attrs: { start: 4 }, content: [block('listItem', p('e'))] },
    block('taskList', { type: 'taskItem', attrs: { checked: true }, content: [p('f')] }),
    { type: 'codeBlock', attrs: { language: 'ts' }, content: [text('g\n h')] },
    { type: 'image', attrs: { attachment: 'att', alt: 'i' } },
    { type: 'file', attrs: { attachment: 'att', name: 'j.pdf' } },
    { type: 'InvoiceCard', attrs: { invoice: 'inv' } },
    p('k', { type: 'hardBreak' }, { type: 'mention', attrs: { table: 'T', key: 'k' } }, text('l', 'bold', 'italic', 'underline', 'strike', 'code'), text('m', { type: 'rowLink', attrs: { table: 'T', key: 'k' } })),
    block('blockquote', { type: 'horizontalRule' }),
  ];
  const { view: from } = view(page);
  const { view: to } = view([p()]);
  to.dispatch(to.state.tr.setSelection(TextSelection.create(to.state.doc, 1)));
  to.pasteHTML(copied(from, 0, from.state.doc.content.size));
  expect(outline(to.state.doc)).toBe(outline(from.state.doc));
});

// Tiptap.

const turn = (ms = 0): Promise<void> => new Promise(done => setTimeout(done, ms));

function tiptap(doc: LoroDoc): { editor: Editor; binding: RichTextBinding } {
  const binding = bindRichText({ doc, field: 'body', spec });
  const place = document.createElement('div');
  document.body.append(place);
  const editor = new Editor({ element: place, extensions: richTextExtensions(binding) });
  open.push(editor);
  return { editor, binding };
}

test('Tiptap edits the same draft as an editor over ProseMirror alone', async () => {
  const [bob] = people(['bob'], [p('one two'), p('three')], spec);
  const doc = new LoroDoc();
  doc.import(bob!.doc.export({ mode: 'snapshot' }));
  let sent = 0;
  doc.subscribeLocalUpdates(() => sent++);
  const { editor, binding } = tiptap(doc);
  await turn(5);
  const both = (): void => {
    bob!.doc.import(doc.export({ mode: 'update', from: bob!.doc.version() }));
    doc.import(bob!.doc.export({ mode: 'update', from: doc.version() }));
    expect(outline(editor.state.doc, true)).toBe(outline(bob!.state.doc, true));
    expect(outline(binding.document(), true)).toBe(outline(editor.state.doc, true));
  };
  expect(sent).toBe(0);
  both();
  const id = editor.state.doc.child(0).attrs['id'];
  editor.chain().setTextSelection(2).setNode('heading', { level: 2 }).run();
  expect(editor.state.doc.child(0).attrs['id']).toBe(id);
  bob!.type(' BOB', bob!.at('one', true));
  both();
  expect(outline(editor.state.doc)).toBe('doc(heading{"level":2}("one BOB two") paragraph("three"))');
  editor.chain().setTextSelection({ from: 1, to: 4 }).toggleMark('bold').run();
  editor.chain().setTextSelection(14).toggleList('bulletList', 'listItem').run();
  both();
  expect(outline(editor.state.doc)).toBe('doc(heading{"level":2}("one"<bold> " BOB two") bulletList(listItem(paragraph("three"))))');
  editor.chain().insertContentAt(editor.state.doc.content.size, { type: 'InvoiceCard', attrs: { invoice: 'inv' } }).run();
  both();
  editor.commands.undo();
  editor.commands.undo();
  editor.commands.undo();
  editor.commands.undo();
  both();
  expect(outline(editor.state.doc)).toBe('doc(paragraph("one BOB two") paragraph("three"))');
  editor.commands.redo();
  both();
  expect(outline(editor.state.doc)).toContain('heading');
  editor.chain().setTextSelection(3).splitBlock().run();
  both();
  expect(new Set(editor.state.doc.content.content.map(node => node.attrs['id'])).size).toBe(3);
});

test('Tiptap opens on a blank draft and writes nothing until someone types', async () => {
  const doc = new LoroDoc();
  let sent = 0;
  doc.subscribeLocalUpdates(() => sent++);
  const { editor, binding } = tiptap(doc);
  await turn(5);
  expect(outline(editor.state.doc, true)).toBe('doc(paragraph())');
  expect(sent).toBe(0);
  editor.commands.insertContent('a');
  expect(outline(binding.document())).toBe('doc(paragraph("a"))');
});

test('Tiptap pastes by the same rules', async () => {
  const { editor } = tiptap(draftOf([p()]));
  await turn(5);
  editor.view.pasteHTML('<h1>a</h1><p><a href="javascript:x()">b</a> <a href="/c" title="t">c</a></p><img src="data:x">');
  expect(outline(editor.state.doc)).toBe('doc(heading{"level":1}("a") paragraph("b " "c"<link{"href":"/c","title":"t"}>))');
});
