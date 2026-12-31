// Two editors on one page, each over a draft of its own (#1348): Ann's over
// ProseMirror alone, Bob's over Tiptap. While the line is up each gets the
// other's edits and cursor at once. run.mjs types in them.
import { Editor } from '@tiptap/core';
import { EditorState, TextSelection } from 'prosemirror-state';
import { EditorView } from 'prosemirror-view';
import { LoroDoc } from 'loro-crdt';

import * as rich from '../../dist/index.js';
import { bindRichText, type RichTextBinding } from '../../dist/index.js';
import { richTextExtensions } from '../../dist/tiptap.js';
import { grid, outline, plain, type Json } from '../lib.ts';

type Command = 'addRowAfter' | 'addColumnAfter' | 'moveRowUp' | 'moveColumnRight' | 'toggleHeaderColumn' | 'insertColumns';

interface Desk {
  readonly doc: LoroDoc;
  readonly binding: RichTextBinding;
  readonly view: EditorView;
  readonly close: () => void;
  /** Runs a command by its name, Bob's as Tiptap has it. */
  readonly run: (command: Command, given: unknown) => boolean;
  /** How often this person's draft was written to. */
  sent: number;
}

let desks: Record<string, Desk> = {};
let up = true;
/** What each last said of its cursor. */
let told: Record<string, Record<string, object>> = {};
let clipboard = new DataTransfer();

function exchange(): void {
  const all = Object.values(desks);
  for (const to of all) for (const from of all) if (from !== to) to.doc.import(from.doc.export({ mode: 'update', from: to.doc.version() }));
}

const page = {
  open(blocks: Json[] | null): void {
    for (const desk of Object.values(desks)) desk.close();
    document.body.replaceChildren();
    desks = {};
    told = {};
    up = true;
    const seed = new LoroDoc();
    if (blocks) {
      const binding = bindRichText({ doc: seed, field: 'body' });
      const view = new EditorView(null, { state: EditorState.create({ doc: binding.document(), plugins: binding.plugins() }) });
      view.dispatch(view.state.tr.replaceWith(0, view.state.doc.content.size, binding.schema.nodeFromJSON({ type: 'doc', content: blocks }).content));
      view.destroy();
    }
    const snapshot = seed.export({ mode: 'snapshot' });
    for (const name of ['ann', 'bob']) {
      const doc = new LoroDoc();
      doc.import(snapshot);
      const place = document.createElement('div');
      place.id = name;
      document.body.append(place);
      const binding = bindRichText({
        doc,
        field: 'body',
        user: { name },
        sendPresence: state => {
          if (!up) return false;
          told[name] = state as Record<string, object>;
          for (const [other, desk] of Object.entries(desks)) if (other !== name) desk.binding.receivePresence({ clientId: name, state });
          return true;
        },
      });
      let view: EditorView;
      let close: () => void;
      let run: Desk['run'];
      if (name === 'ann') {
        view = new EditorView(place, { state: EditorState.create({ doc: binding.document(), plugins: binding.plugins() }) });
        close = () => view.destroy();
        run = (command, given) => (command === 'insertColumns' ? rich.insertColumns(given as number) : rich[command])(view.state, view.dispatch, view);
      } else {
        const editor = new Editor({ element: place, extensions: richTextExtensions(binding) });
        view = editor.view;
        close = () => editor.destroy();
        run = (command, given) => (editor.commands[command] as (given?: unknown) => boolean)(given);
      }
      const desk: Desk = { doc, binding, view, close, run, sent: 0 };
      desks[name] = desk;
      doc.subscribeLocalUpdates(() => {
        desk.sent++;
        // As an update from the server comes: not in the middle of the edit.
        if (up) queueMicrotask(exchange);
      });
    }
  },
  line(is: boolean): void {
    up = is;
    if (is) exchange();
  },
  /** Puts someone's cursor at a text, or a selection over it. */
  put(name: string, text: string, where: 'start' | 'end' | 'over' = 'end'): void {
    const { view } = desks[name]!;
    let at = -1;
    view.state.doc.descendants((node, pos) => {
      if (at < 0 && node.isText && node.text!.includes(text)) at = pos + node.text!.indexOf(text);
    });
    if (at < 0) throw new Error(`${text} is not in ${name}'s editor`);
    const [from, to] = where === 'start' ? [at, at] : where === 'end' ? [at + text.length, at + text.length] : [at, at + text.length];
    view.focus();
    view.dispatch(view.state.tr.setSelection(TextSelection.create(view.state.doc, from, to)));
  },
  /** An edit of someone whose browser is elsewhere: it takes no focus from the one who types here. */
  remote(name: string, text: string, where: 'start' | 'end', insert: string): void {
    const { view } = desks[name]!;
    let at = -1;
    view.state.doc.descendants((node, pos) => {
      if (at < 0 && node.isText && node.text!.includes(text)) at = pos + node.text!.indexOf(text) + (where === 'end' ? text.length : 0);
    });
    if (at < 0) throw new Error(`${text} is not in ${name}'s editor`);
    view.dispatch(view.state.tr.insertText(insert, at));
  },
  /**
   * Moves the browser's own cursor behind a text, as an arrow key does, and
   * brings the other's cursor, or an edit of theirs, before the browser says
   * that it moved.
   */
  outrun(name: string, text: string, other: string, edit?: string): void {
    const { view, binding } = desks[name]!;
    const texts = document.createTreeWalker(view.dom, NodeFilter.SHOW_TEXT);
    while (texts.nextNode() && !texts.currentNode.textContent!.includes(text));
    getSelection()!.collapse(texts.currentNode, texts.currentNode.textContent!.indexOf(text) + text.length);
    // Under another name, for a cursor that is the same is not drawn again.
    if (edit === undefined) binding.receivePresence({ clientId: other, state: { richText: { ...told[other]!['richText'], user: { name: 'new' } } } });
    else page.remote(other, edit, 'end', '!');
  },
  run: (name: string, command: Command, given?: unknown): boolean => desks[name]!.run(command, given),
  /** The keys of the clipboard, whose events a browser under test gives no data. */
  clipboard(name: string, event: 'copy' | 'cut' | 'paste'): string {
    if (event !== 'paste') clipboard = new DataTransfer();
    const { dom } = desks[name]!.view;
    dom.dispatchEvent(new ClipboardEvent(event, { clipboardData: clipboard, bubbles: true, cancelable: true }));
    return clipboard.getData('text/plain');
  },
  focus: (name: string): void => desks[name]!.view.focus(),
  shows: (name: string): string => outline(desks[name]!.view.state.doc),
  grid: (name: string): string => grid(desks[name]!.view.state.doc),
  text: (name: string): string => plain(desks[name]!.view.state.doc),
  sent: (name: string): number => desks[name]!.sent,
  composing: (name: string): boolean => desks[name]!.view.composing,
  /** What the DOM's own selection covers, as the person sees it. */
  selected: (): string => String(getSelection()),
  /** The letters of the line before the DOM's cursor. */
  before(): string {
    const { focusNode, focusOffset } = getSelection()!;
    const line = document.createRange();
    line.setStart((focusNode instanceof Element ? focusNode : focusNode!.parentElement!).closest('p, td')!, 0);
    line.setEnd(focusNode!, focusOffset);
    return String(line);
  },
  paste: (name: string, html: string): void => void desks[name]!.view.pasteHTML(html),
  /** Whether every editor shows its draft, the DOM shows its editor, and all are the same. */
  problems(): string[] {
    const out: string[] = [];
    for (const [name, { view, binding }] of Object.entries(desks)) {
      const shows = outline(view.state.doc, true);
      if (shows !== outline(binding.document(), true)) out.push(`${name}'s draft differs\n  editor ${shows}\n  draft  ${outline(binding.document(), true)}`);
      if (shows !== outline(desks['ann']!.view.state.doc, true)) out.push(`${name}'s editor differs from ann's\n  ${shows}\n  ${outline(desks['ann']!.view.state.doc, true)}`);
      const dom = view.dom.cloneNode(true) as HTMLElement;
      for (const one of dom.querySelectorAll('.richtext-cursor')) one.remove();
      // A line break is a newline in the document's text and an element in the page's.
      const text = (all: string | null): string => all!.replaceAll('\n', '');
      if (text(dom.textContent) !== text(view.state.doc.textContent)) out.push(`${name}'s DOM differs\n  editor ${view.state.doc.textContent}\n  DOM    ${dom.textContent}`);
      const ids: unknown[] = [];
      // An empty cell nobody made, where one's row meets another's column, has no id.
      view.state.doc.descendants(node => void (node.isBlock && (node.type.name !== 'tableCell' || node.attrs['id'] !== null || node.childCount > 0) && ids.push(node.attrs['id'])));
      if (new Set(ids).size !== ids.length || (ids.includes(null) && binding.toJSON().content)) out.push(`${name}'s ids: ${ids.join(' ')}`);
    }
    return out;
  },
};
export type Page = typeof page;
(globalThis as unknown as { page: Page }).page = page;
