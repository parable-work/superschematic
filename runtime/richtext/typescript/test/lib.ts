// Editors without a browser: what a ProseMirror view does for the plugins,
// and no more. Several of them, each over a Loro document of its own, are
// the people of a page. test/dom.test.ts and test/browser run real views.
import { LoroDoc, type LoroEventBatch } from 'loro-crdt';
import type { Node as ProseNode } from 'prosemirror-model';
import { EditorState, TextSelection, type Command, type Plugin, type Transaction } from 'prosemirror-state';
import type { EditorView } from 'prosemirror-view';

import { bindRichText, type RichTextBinding, type RichTextNode, type RichTextOptions, type RichTextSpec } from '../dist/index.js';

export type Json = RichTextNode;

export class HeadlessView {
  state: EditorState;
  composing = false;
  isDestroyed = false;
  editable = true;
  dragging = null;
  private readonly views: { update?: (view: EditorView, before: EditorState) => void; destroy?: () => void }[];

  constructor(state: EditorState) {
    this.state = state;
    this.views = state.plugins.flatMap((plugin: Plugin) => (plugin.spec.view ? [plugin.spec.view(this as unknown as EditorView)] : []));
  }

  dispatch(tr: Transaction): void {
    const before = this.state;
    this.state = before.apply(tr);
    for (const view of this.views) view.update?.(this as unknown as EditorView, before);
  }

  endOfTextblock(direction: string): boolean {
    const { $head } = this.state.selection;
    // A line ends where the text has a break.
    const { parent, parentOffset } = $head;
    if (direction === 'up') return !parent.textBetween(0, parentOffset, '', '\n').includes('\n');
    if (direction === 'down') return !parent.textBetween(parentOffset, parent.content.size, '', '\n').includes('\n');
    return ['backward', 'left'].includes(direction) ? $head.parentOffset === 0 : $head.parentOffset === $head.parent.content.size;
  }

  hasFocus(): boolean {
    return true;
  }

  destroy(): void {
    this.isDestroyed = true;
    for (const view of this.views) view.destroy?.();
  }
}

export class Person {
  readonly doc: LoroDoc;
  readonly binding: RichTextBinding;
  readonly view: HeadlessView;
  /** The updates this person's edits made, which nothing but an edit may add to. */
  sent = 0;
  events: LoroEventBatch[] = [];

  constructor(
    readonly name: string,
    snapshot?: Uint8Array,
    options: Partial<RichTextOptions> = {},
    peer?: bigint,
  ) {
    this.doc = new LoroDoc();
    if (peer !== undefined) this.doc.setPeerId(peer);
    if (snapshot) this.doc.import(snapshot);
    this.binding = bindRichText({ doc: this.doc, field: 'body', ...options });
    this.view = new HeadlessView(EditorState.create({ doc: this.binding.document(), plugins: this.binding.plugins() }));
    this.listen(this.doc);
  }

  listen(doc: LoroDoc): void {
    doc.subscribeLocalUpdates(() => {
      this.sent++;
    });
  }

  get state(): EditorState {
    return this.view.state;
  }

  run(command: Command): boolean {
    return command(this.state, tr => this.view.dispatch(tr), this.view as unknown as EditorView);
  }

  /** The position of a text in the document, at its start or its end. */
  at(text: string, end = false): number {
    let found = -1;
    this.state.doc.descendants((node, pos) => {
      if (found < 0 && node.isText && node.text!.includes(text)) found = pos + node.text!.indexOf(text) + (end ? text.length : 0);
    });
    if (found < 0) throw new Error(`${text} is not in ${this.state.doc.toString()}`);
    return found;
  }

  select(from: number, to = from): void {
    this.view.dispatch(this.state.tr.setSelection(TextSelection.create(this.state.doc, from, to)));
  }

  /** Types one character at a time, as a keyboard does. */
  type(text: string, at?: number): void {
    if (at !== undefined) this.select(at);
    for (const char of text) this.view.dispatch(this.state.tr.insertText(char));
  }

  set(...blocks: Json[]): void {
    const doc = this.binding.schema.nodeFromJSON({ type: 'doc', content: blocks });
    this.view.dispatch(this.state.tr.replaceWith(0, this.state.doc.content.size, doc.content));
  }

  /** The block a text is in, taken out of the document. */
  cut(text: string): ProseNode {
    const $at = this.state.doc.resolve(this.at(text));
    const node = $at.parent;
    this.view.dispatch(this.state.tr.delete($at.before(), $at.after()));
    return node;
  }
}

let peers = 1000n;

export function people(names: string[], blocks: Json[] | null, spec?: RichTextSpec): Person[] {
  const seed = new Person('seed', undefined, { spec }, peers++);
  if (blocks) seed.set(...blocks);
  const snapshot = seed.doc.export({ mode: 'snapshot' });
  seed.view.destroy();
  return names.map(name => new Person(name, snapshot, { spec }, peers++));
}

/** Everyone gets everyone's edits. */
export function sync(all: Person[]): void {
  for (const to of all) {
    const updates = all.filter(from => from !== to).map(from => from.doc.export({ mode: 'update', from: to.doc.version() }));
    to.doc.importBatch(updates);
  }
}

export const text = (value: string, ...marks: (string | { type: string; attrs: Record<string, unknown> })[]): Json => ({
  type: 'text',
  text: value,
  ...(marks.length ? { marks: marks.map(mark => (typeof mark === 'string' ? { type: mark } : mark)) } : {}),
});
export const block = (type: string, ...content: (Json | string)[]): Json => ({
  type,
  ...(content.length ? { content: content.map(one => (typeof one === 'string' ? text(one) : one)) } : {}),
});
export const p = (...content: (Json | string)[]): Json => block('paragraph', ...content);
/** A table of cells that each hold a text, the first row its header. */
export const table = (...rows: string[][]): Json => ({
  ...block(
    'table',
    ...rows[0]!.map(() => block('tableColumn')),
    ...rows.map(cells => block('tableRow', ...cells.map(value => block('tableCell', ...(value ? [value] : []))))),
  ),
  attrs: { headerRow: true },
});
export const h = (level: number, ...content: (Json | string)[]): Json => ({ ...block('heading', ...content), attrs: { level } });

/** A document without its ids and empty attributes, as a line. */
export function outline(node: ProseNode | Json, ids = false): string {
  const json = ('toJSON' in node ? (node as ProseNode).toJSON() : node) as Json;
  const attrs = Object.entries(json.attrs ?? {}).filter(([name, value]) => value !== null && (ids || name !== 'id'));
  const marks = (json.marks ?? []).map(mark => mark.type + (mark.attrs && Object.keys(mark.attrs).length ? JSON.stringify(mark.attrs) : '')).join(',');
  const shown = attrs.length ? JSON.stringify(Object.fromEntries(attrs)) : '';
  if (json.type === 'text') return JSON.stringify(json.text) + (marks ? `<${marks}>` : '');
  return `${json.type}${shown}${marks ? `<${marks}>` : ''}(${(json.content ?? []).map(child => outline(child, ids)).join(' ')})`;
}

/** The texts of the tables in a document, a line a row and a bar between the cells. A break in a cell is a slash. */
export function grid(node: ProseNode): string {
  const out: string[] = [];
  node.descendants(one => {
    if (one.type.name === 'tableRow') out.push(one.content.content.map(cell => cell.textBetween(0, cell.content.size, '', leaf => (leaf.type.name === 'hardBreak' ? '/' : '@'))).join('|'));
    return !one.isTextblock;
  });
  return out.join('\n');
}

export function plain(node: ProseNode): string {
  return node.textBetween(0, node.content.size, '\n');
}

/** A small random source, so a failure can be run again. */
export function random(seed: number): (below: number) => number {
  let state = seed >>> 0 || 1;
  return below => {
    state = (Math.imul(state, 1103515245) + 12345) & 0x7fffffff;
    return (state >>> 8) % below;
  };
}
