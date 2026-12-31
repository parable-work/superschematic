// Keeps an editor and the tree of blocks in a RichText field's draft in step
// (#1348). An edit in the editor is written to the Loro document as the
// smallest edit and committed at once, so a collaborative session's
// subscribeLocalUpdates sends it. A change that comes in from the Loro
// document is drawn, and drawing writes nothing.

import type { Node as ProseNode, ResolvedPos, Schema } from 'prosemirror-model';
import { history } from 'prosemirror-history';
import { keymap } from 'prosemirror-keymap';
import { baseKeymap } from 'prosemirror-commands';
import { NodeSelection, Plugin, PluginKey, type EditorState, type Transaction } from 'prosemirror-state';
import type { EditorView } from 'prosemirror-view';
import { Cursor, type LoroDoc, type LoroEventBatch } from 'loro-crdt';

import { phraseBetween, type Phrase } from './comments.js';
import { CellSelection } from './cells.js';
import { Cursors, type CursorPlace, type PresenceEvent, type RemoteCursor, type RichTextUser, type SendPresence } from './cursors.js';
import { drawTransaction, readCursor } from './draw.js';
import { columnCount } from './grid.js';
import { fromRaw, readText, toRaw } from './inline.js';
import { clickPlugin, richTextKeys } from './keys.js';
import { shortcutPlugin } from './shortcuts.js';
import { pastePlugin } from './paste.js';
import { richTextSchema } from './schema.js';
import { BlockRules, EXPANDING_MARKS, type RichTextDocument, type RichTextSpec } from './spec.js';
import { IdStep, type IdAt } from './steps.js';
import { tablePlugin } from './table-plugin.js';
import { BlockTree, type TreeBlock } from './tree.js';
import { Writer } from './write.js';

export interface RichTextOptions {
  /** The draft's Loro document: `session.doc`, once the session has connected. */
  readonly doc: LoroDoc;
  /** The RichText field's name, which names its tree in the document. */
  readonly field: string;
  /** The value of x-rich-text in the field's JSON Schema, which lists the project's blocks. */
  readonly spec?: RichTextSpec | null;
  /** Who is typing, as the others see them beside the cursor. */
  readonly user?: RichTextUser;
  /** Sends this editor's cursor to the others: `state => session.sendPresence(state)`. */
  readonly sendPresence?: SendPresence;
}

export interface RichTextPluginOptions {
  /** Undo and redo of one's own edits. Default true. */
  readonly history?: boolean;
  /** The keys of lists, marks, line breaks and undo, and ProseMirror's base keymap. Default true. */
  readonly keys?: boolean;
  /** Markdown typed at the start of a line or around a phrase becomes the block or mark it stands for. Default true. */
  readonly shortcuts?: boolean;
}

export const richTextKey = new PluginKey('superschematic-richtext');

const DRAW = 'draw';
let bindings = 0;

/** An editor's side of one RichText field's draft. */
export class RichTextBinding {
  readonly field: string;
  readonly rules: BlockRules;
  private readonly cursors: Cursors;
  private readonly origin = `richtext:${++bindings}`;
  private loro: LoroDoc;
  private editorSchema: Schema;
  private tree: BlockTree;
  private writer: Writer;
  private unsubscribe: (() => void) | undefined;
  private view: EditorView | undefined;
  /** The document the tree held when the editor last showed it. */
  private synced: ProseNode | undefined;
  private busy = false;
  private stale = false;
  /** Some block waits for its id until an input method is done. */
  private held = false;
  private closed = false;
  /** How often every block was looked at, for the tests: the smallest write should do. */
  private repairs = 0;

  constructor(options: RichTextOptions) {
    this.field = options.field;
    this.rules = new BlockRules(options.spec);
    this.editorSchema = richTextSchema(options.spec);
    this.loro = options.doc;
    [this.tree, this.writer] = this.open();
    this.cursors = new Cursors(
      { field: this.field, place: (state, pos) => this.place(state, pos), positions: (doc, places) => this.positions(doc, places) },
      options.user,
      options.sendPresence,
    );
  }

  /** The Loro document the editor is bound to now. */
  get doc(): LoroDoc {
    return this.loro;
  }

  /** The schema of the field, the editor's own once one is attached. */
  get schema(): Schema {
    return this.editorSchema;
  }

  /** The document the draft holds, as an editor shows it: one empty paragraph when there is no block. */
  document(): ProseNode {
    const doc = this.tree.read();
    if (doc.childCount > 0) return doc;
    // Nobody wrote this paragraph, and it has no id. The first to type makes
    // it a block; two at once make two, and neither loses a word.
    return this.editorSchema.topNodeType.create(null, this.editorSchema.nodes['paragraph']!.create());
  }

  /** The document the draft holds, as ProseMirror's JSON: each block has its id, and a null stands for an attribute it has not. */
  toJSON(): RichTextDocument {
    return this.tree.read().toJSON() as RichTextDocument;
  }

  /** Every plugin an editor over ProseMirror needs. An editor over Tiptap takes the extensions in ./tiptap. */
  plugins(options: RichTextPluginOptions = {}): Plugin[] {
    return [
      this.syncPlugin(),
      this.cursors.plugin(tr => tr.getMeta(richTextKey) === DRAW),
      tablePlugin(tr => tr.getMeta(richTextKey) === DRAW),
      pastePlugin(() => this.rules),
      clickPlugin(),
      ...(options.shortcuts === false ? [] : [shortcutPlugin()]),
      ...(options.history === false ? [] : [history()]),
      ...(options.keys === false ? [] : [keymap(richTextKeys(this.editorSchema)), keymap(baseKeymap)]),
    ];
  }

  /**
   * Binds the editor to another Loro document, as when a collaborative
   * session has reset: `onReset: ({ doc }) => binding.rebind(doc)`. The
   * editor draws what differs. Edits the server refused are gone.
   */
  rebind(doc: LoroDoc): void {
    if (this.closed) throw new Error('richtext: the binding is closed');
    this.unsubscribe?.();
    this.loro = doc;
    this.held = false;
    [this.tree, this.writer] = this.open();
    this.show();
    this.cursors.clear();
  }

  /** Lets go of the Loro document. The editor's view is the caller's to destroy. */
  destroy(): void {
    this.closed = true;
    this.unsubscribe?.();
    this.unsubscribe = undefined;
  }

  /** Takes another editor's presence: `onPresence: event => binding.receivePresence(event)`. */
  receivePresence(event: PresenceEvent): void {
    this.cursors.receive(event);
  }

  /** The other people with a cursor in this document. */
  people(): RemoteCursor[] {
    return this.cursors.list();
  }

  /** Runs a listener whenever someone's cursor comes, moves or goes. Returns what stops it. */
  onPeople(listener: () => void): () => void {
    return this.cursors.subscribe(listener);
  }

  /**
   * The selected phrase, as the annotate operation takes it, or undefined
   * when no text is selected. A phrase goes from one place to another, so
   * cells selected in a table are one only within a row, or as whole rows.
   */
  selectedPhrase(state: EditorState | undefined = this.view?.state): Phrase | undefined {
    if (state === undefined || state.selection instanceof NodeSelection) return undefined;
    const { ranges } = state.selection;
    if (state.selection instanceof CellSelection) {
      const { table, top, bottom, left, right } = state.selection.area;
      if (top !== bottom && right - left + 1 < columnCount(table)) return undefined;
    }
    return phraseBetween(state.doc, ranges[0]!.$from.pos, ranges.at(-1)!.$to.pos, at => this.owner(at)?.id);
  }

  private open(): [BlockTree, Writer] {
    // The same rules everywhere a text of this document is edited: typing at
    // the end of bold goes on in bold, and at the end of a link does not.
    this.loro.configDefaultTextStyle({ expand: 'none' });
    this.loro.configTextStyle(Object.fromEntries(['atom', 'link', 'rowLink', 'code', 'comment', ...EXPANDING_MARKS].map(name => [name, { expand: EXPANDING_MARKS.includes(name) ? 'after' : 'none' }])));
    const tree = new BlockTree(this.loro, this.field, this.rules, this.editorSchema);
    tree.tree.enableFractionalIndex(0);
    this.unsubscribe = this.loro.subscribe(batch => this.receive(batch));
    return [tree, new Writer(tree, () => this.view?.state.selection.head)];
  }

  // From the draft to the editor.

  private receive(batch: LoroEventBatch): void {
    if (batch.origin === this.origin) return;
    if (!this.tree.apply(batch)) return;
    if (this.busy) {
      this.stale = true;
      return;
    }
    if (this.view) readCursor(this.view);
    this.show();
  }

  private show(): void {
    const { view } = this;
    if (view === undefined || view.isDestroyed) return;
    this.dispatch(view, drawTransaction(view.state, this.document(), { of: node => this.writer.idOf(node), hold: this.held && view.composing }));
    this.synced = view.state.doc;
  }

  private dispatch(view: EditorView, tr: Transaction | undefined): void {
    if (tr === undefined) return;
    const busy = this.busy;
    this.busy = true;
    try {
      view.dispatch(tr.setMeta(richTextKey, DRAW));
      // What another plugin added to the draw is not in the draft. It is
      // written with the person's next edit, never on receipt.
      this.synced = tr.doc;
    } finally {
      this.busy = busy;
    }
  }

  // From the editor to the draft.

  private syncPlugin(): Plugin {
    return new Plugin({
      key: richTextKey,
      view: view => {
        this.attach(view);
        return {
          update: (current, before) => this.changed(current, before),
          destroy: () => {
            if (this.view === view) this.view = undefined;
          },
        };
      },
      props: {
        handleDOMEvents: {
          compositionend: view => {
            // ProseMirror reads the composed text a little after this.
            setTimeout(() => this.release(view), 50);
            return false;
          },
        },
      },
    });
  }

  private attach(view: EditorView): void {
    if (this.view !== undefined && !this.view.isDestroyed) throw new Error('richtext: the binding has an editor already; make one binding for each');
    if (this.closed) throw new Error('richtext: the binding is closed');
    this.view = view;
    if (view.state.schema !== this.editorSchema) {
      this.editorSchema = view.state.schema;
      this.tree = new BlockTree(this.loro, this.field, this.rules, this.editorSchema);
      this.writer = new Writer(this.tree, () => this.view?.state.selection.head);
    }
    this.synced = undefined;
    if (view.state.doc.eq(this.document())) this.synced = view.state.doc;
    // The view is still being made. Until it shows the draft, nothing it
    // holds is written.
    else queueMicrotask(() => this.view === view && this.show());
  }

  private changed(view: EditorView, before: EditorState): void {
    if (this.busy || view.state.doc === before.doc || this.synced === undefined || this.closed) return;
    if (this.loro.isDetached()) {
      // The document is showing an old version, which takes no edit.
      this.show();
      return;
    }
    this.busy = true;
    try {
      // What the application changed and did not commit is its own commit.
      this.loro.commit();
      this.write(view, false);
    } finally {
      this.busy = false;
    }
    if (this.stale) {
      this.stale = false;
      this.show();
    }
  }

  private write(view: EditorView, whole: boolean): void {
    const { doc } = view.state;
    const { ids, check, refused } = this.writer.push(whole ? this.document() : this.synced!, doc, whole);
    this.loro.commit({ origin: this.origin });
    this.synced = doc;
    if (view.composing && ids.length > 0) {
      for (const { pos, id } of ids) this.writer.hold(doc.nodeAt(pos)!, id);
      this.held = true;
      return;
    }
    this.giveIds(view, ids);
    if (!check || this.held) return;
    const differs = drawTransaction(view.state, this.document());
    if (differs === undefined) return;
    // The edit was one the smallest write does not cover, such as a copy of
    // a block beside the block itself. Every block is looked at once.
    if (!whole && !refused && doc.childCount > 0) {
      this.repairs++;
      this.write(view, true);
    } else this.dispatch(view, differs);
  }

  private giveIds(view: EditorView, ids: readonly IdAt[]): void {
    if (ids.length === 0) return;
    const { tr, storedMarks } = view.state;
    tr.step(new IdStep(ids));
    if (storedMarks) tr.setStoredMarks(storedMarks);
    this.dispatch(view, tr.setMeta('addToHistory', false));
  }

  /** Draws what waited for the end of a composition: the others' cursors, and the ids of blocks it made. */
  private release(view: EditorView): void {
    if (view.isDestroyed || view !== this.view || view.composing) return;
    this.cursors.draw();
    if (!this.held) return;
    this.held = false;
    this.show();
  }

  // Places in the draft.

  /** The block of the tree whose text a position is in. */
  private owner(at: ResolvedPos): TreeBlock | undefined {
    if (!at.parent.inlineContent) return undefined;
    for (let depth = at.depth; depth > 0; depth--) {
      const block = this.tree.get(this.writer.idOf(at.node(depth)));
      if (block !== undefined) return block;
      // A cell nobody has typed in is not in the tree yet. A block's own
      // text shows as the first paragraph in it.
      if (at.node(depth).type.name === 'tableCell' || at.index(depth - 1) !== 0) return undefined;
    }
    return undefined;
  }

  private place(state: EditorState, pos: number): CursorPlace | undefined {
    const at = state.doc.resolve(pos);
    if (!at.parent.inlineContent) {
      const id = at.nodeAfter && this.writer.idOf(at.nodeAfter);
      return id ? { block: id } : undefined;
    }
    const block = this.owner(at);
    if (block === undefined) return undefined;
    const { text } = block;
    if (text === undefined) return { block: block.id };
    const inline = readText(text, at.parent.type.name === 'codeBlock');
    const offset = Math.min(at.parentOffset, inline.text.length);
    // The cursor stands after the character before it, so text another
    // person types there does not carry it along.
    const before = offset - (/[\udc00-\udfff]/.test(inline.text.charAt(offset - 1)) ? 2 : 1);
    const cursor = before < 0 ? text.getCursor(0, -1) : text.getCursor(toRaw(inline, before, text.length), 1);
    return { block: block.id, ...(cursor ? { at: encode(cursor.encode()) } : {}) };
  }

  private positions(doc: ProseNode, places: readonly CursorPlace[]): (number | undefined)[] {
    const wanted = new Set(places.map(place => place.block));
    const found = new Map<string, { readonly node: ProseNode; readonly pos: number }>();
    if (wanted.size > 0) {
      doc.descendants((node, pos) => {
        if (node.isInline || found.size === wanted.size) return false;
        const id = this.writer.idOf(node);
        if (id !== undefined && wanted.has(id)) found.set(id, { node, pos });
        return !node.isTextblock;
      });
    }
    return places.map(place => {
      const at = found.get(place.block);
      const block = this.tree.get(place.block);
      if (at === undefined || block === undefined) return undefined;
      let { node, pos } = at;
      if (node.isLeaf || place.at === undefined) return pos;
      for (; !node.isTextblock; node = node.firstChild!) {
        if (node.firstChild === null) return pos;
        pos++;
      }
      return pos + 1 + Math.min(this.offsetOf(place.at, block, node.type.name === 'codeBlock'), node.content.size);
    });
  }

  private offsetOf(at: string, block: TreeBlock, code: boolean): number {
    try {
      const cursor = Cursor.decode(decode(at));
      if (cursor.containerId() !== block.text?.id) return 0;
      const found = this.loro.getCursorPos(cursor);
      if (found === undefined) return 0;
      const inline = readText(block.text, code);
      const offset = fromRaw(inline, found.offset);
      if (cursor.pos() === undefined || found.side !== 1) return offset;
      return offset + (/[\ud800-\udbff]/.test(inline.text.charAt(offset)) ? 2 : 1);
    } catch {
      // Another person's browser sent it. What does not read is no cursor.
      return 0;
    }
  }
}

/** Binds a RichText field's draft to an editor. */
export function bindRichText(options: RichTextOptions): RichTextBinding {
  return new RichTextBinding(options);
}

function encode(bytes: Uint8Array): string {
  return btoa(String.fromCharCode(...bytes));
}

function decode(text: string): Uint8Array {
  return Uint8Array.from(atob(text), char => char.charCodeAt(0));
}
