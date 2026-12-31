// Where the other people in a document are (#1348): each one's cursor and
// selection, drawn from Loro cursors the session's presence signal carries.
// A Loro cursor names a character, not a number, so it stays with its text
// while others type. Nothing here is written to the draft.

import type { Node as ProseNode } from 'prosemirror-model';
import { Plugin, PluginKey, type EditorState } from 'prosemirror-state';
import { Decoration, DecorationSet, type EditorView } from 'prosemirror-view';

import { areaBetween } from './cells.js';
import { readCursor } from './draw.js';
import { cellsOf } from './grid.js';

/** Who is typing, as the others see them. */
export interface RichTextUser {
  readonly name?: string;
  /** A hex color, such as #7c3aed. One is made from the client's id when there is none. */
  readonly color?: string;
}

/** A place in the draft: a block, and in its text a Loro cursor in base64. */
export interface CursorPlace {
  readonly block: string;
  readonly at?: string;
}

/** What one editor says of itself, under richText in the presence signal's state. */
export interface CursorState {
  readonly field: string;
  readonly user?: RichTextUser;
  /** Both ends of the selection. Left out when the editor has closed. */
  readonly anchor?: CursorPlace;
  readonly head?: CursorPlace;
}

/** The presence event of a collaborative session, of which this reads the client and the state. */
export interface PresenceEvent {
  readonly clientId: string;
  readonly state?: Readonly<Record<string, unknown>>;
}

/** Sends a presence state to the others: `state => session.sendPresence(state)`. */
export type SendPresence = (state: Record<string, unknown>) => unknown;

/** Another person's cursor in this document. */
export interface RemoteCursor {
  readonly clientId: string;
  readonly user: { readonly name: string; readonly color: string };
}

/** What the plugin asks of the binding: a position as a place in the draft, and back. */
export interface Places {
  readonly field: string;
  place(state: EditorState, pos: number): CursorPlace | undefined;
  positions(doc: ProseNode, places: readonly CursorPlace[]): (number | undefined)[];
}

interface Peer extends RemoteCursor {
  readonly anchor: CursorPlace;
  readonly head: CursorPlace;
  readonly seen: number;
}

/** A cursor as it is drawn, by its positions in the editor. */
interface Drawn {
  readonly peer: Peer;
  readonly anchor: number;
  readonly head: number;
}

interface Cursoring {
  readonly at: readonly Drawn[];
  readonly shown: DecorationSet;
}

export const cursorsKey = new PluginKey<Cursoring>('superschematic-richtext-cursors');

/** The session sends one presence signal in 100 ms and refuses the rest, so this asks a little less often. */
const SEND_EVERY = 120;
/** A cursor that does not move is told again, for those who opened the page since. */
const SEND_AGAIN = 10_000;
/** A person not heard from in this long has gone. */
const FORGET = 30_000;
/** How often a refused signal is tried again before the next move. */
const TRIES = 5;

/** The other people's cursors, and the sending of one's own. */
export class Cursors {
  private readonly peers = new Map<string, Peer>();
  private readonly listeners = new Set<() => void>();
  private view: EditorView | undefined;
  private timer: ReturnType<typeof setTimeout> | undefined;
  private beat: ReturnType<typeof setInterval> | undefined;
  private lastSent = 0;
  private lastState = '';

  constructor(
    private readonly places: Places,
    private readonly user: RichTextUser | undefined,
    private readonly send: SendPresence | undefined,
  ) {}

  /** Everyone else with a cursor in this document. */
  list(): RemoteCursor[] {
    return [...this.peers.values()].map(({ clientId, user }) => ({ clientId, user }));
  }

  subscribe(listener: () => void): () => void {
    this.listeners.add(listener);
    return () => this.listeners.delete(listener);
  }

  /** Takes a presence event. One that is not about this field is left alone. */
  receive(event: PresenceEvent): void {
    const state = parse(event.state?.['richText']);
    if (state === undefined || state.field !== this.places.field) return;
    const known = this.peers.has(event.clientId);
    if (state.anchor === undefined || state.head === undefined) {
      if (known) this.forget([event.clientId]);
      return;
    }
    this.peers.set(event.clientId, {
      clientId: event.clientId,
      user: { name: state.user?.name ?? '', color: state.user?.color ?? colorOf(event.clientId) },
      anchor: state.anchor,
      head: state.head,
      seen: Date.now(),
    });
    // Someone who just came has not heard of this cursor yet.
    if (!known) this.schedule(true);
    this.redraw();
  }

  /** Drops every cursor, as when the draft is replaced and the places name nothing in it. */
  clear(): void {
    this.forget([...this.peers.keys()]);
    this.schedule(true);
  }

  private forget(clients: readonly string[]): void {
    if (clients.length === 0) return;
    for (const client of clients) this.peers.delete(client);
    this.redraw();
  }

  private redraw(): void {
    for (const listener of this.listeners) listener();
    this.draw();
  }

  /**
   * Draws the cursors where they are now. A cursor put in or moved beside the
   * word an input method is composing ends the composition, and the browser
   * then writes the word twice, so it waits until the word is done.
   */
  draw(): void {
    const { view } = this;
    if (!view || view.isDestroyed || view.composing) return;
    readCursor(view);
    view.dispatch(view.state.tr.setMeta(cursorsKey, true).setMeta('addToHistory', false));
  }

  plugin(isDraw: (tr: EditorState['tr']) => boolean): Plugin {
    return new Plugin<Cursoring>({
      key: cursorsKey,
      state: {
        init: () => ({ at: [], shown: DecorationSet.empty }),
        apply: (tr, now, _, { doc }) => {
          const composing = this.view?.composing === true;
          if (tr.getMeta(cursorsKey) || (this.peers.size > 0 && isDraw(tr) && !composing)) return decorate(doc, this.where(doc));
          if (!tr.docChanged || now.at.length === 0) return now;
          // What is typed where another person's cursor stands goes after it.
          const at = now.at.map(({ peer, anchor, head }) => ({ peer, anchor: tr.mapping.map(anchor, -1), head: tr.mapping.map(head, -1) }));
          return composing ? { at, shown: now.shown.map(tr.mapping, doc) } : decorate(doc, at);
        },
      },
      props: {
        decorations: state => cursorsKey.getState(state)?.shown,
      },
      view: view => {
        this.view = view;
        this.beat = setInterval(() => {
          const now = Date.now();
          this.forget([...this.peers.values()].filter(peer => now - peer.seen > FORGET).map(peer => peer.clientId));
          if (this.view?.hasFocus()) this.schedule(true);
        }, SEND_AGAIN);
        return {
          update: (current, before) => {
            if (!current.state.selection.eq(before.selection) || current.state.doc !== before.doc) this.schedule(false);
          },
          destroy: () => {
            clearInterval(this.beat);
            clearTimeout(this.timer);
            this.timer = undefined;
            this.view = undefined;
            if (this.lastState !== '') void this.deliver({ field: this.places.field });
            this.lastState = '';
          },
        };
      },
    });
  }

  private schedule(again: boolean): void {
    if (again) this.lastState = '';
    if (this.send === undefined || this.view === undefined || this.timer !== undefined) return;
    this.later(Math.max(0, this.lastSent + SEND_EVERY - Date.now()), 0);
  }

  private later(delay: number, tries: number): void {
    this.timer = setTimeout(() => {
      this.timer = undefined;
      void this.tell(tries);
    }, delay);
  }

  private async tell(tries: number): Promise<void> {
    const state = this.view?.state;
    if (state === undefined) return;
    const anchor = this.places.place(state, state.selection.anchor);
    const head = this.places.place(state, state.selection.head);
    if (anchor === undefined || head === undefined) return;
    const cursor: CursorState = { field: this.places.field, ...(this.user ? { user: this.user } : {}), anchor, head };
    const text = JSON.stringify(cursor);
    if (text === this.lastState) return;
    this.lastSent = Date.now();
    this.lastState = text;
    const sent = await this.deliver(cursor);
    if (sent === false && this.lastState === text) {
      this.lastState = '';
      if (tries < TRIES && this.view !== undefined && this.timer === undefined) this.later(SEND_EVERY, tries + 1);
    }
  }

  private async deliver(cursor: CursorState): Promise<unknown> {
    try {
      return await this.send?.({ richText: cursor });
    } catch {
      return false;
    }
  }

  /** Where everyone is in a document the draft holds. */
  private where(doc: ProseNode): Drawn[] {
    const peers = [...this.peers.values()];
    const at = this.places.positions(
      doc,
      peers.flatMap(peer => [peer.anchor, peer.head]),
    );
    return peers.flatMap((peer, i) => {
      const [anchor, head] = [at[2 * i], at[2 * i + 1]];
      return anchor === undefined || head === undefined ? [] : [{ peer, anchor, head }];
    });
  }
}

function decorate(doc: ProseNode, at: readonly Drawn[]): Cursoring {
  const out: Decoration[] = [];
  for (const { peer, anchor, head } of at) {
    const { name, color } = peer.user;
    const style = `--richtext-user: ${color}`;
    // From cell to cell a person has selected the rectangle between them.
    const area = anchor === head || doc.resolve(anchor).sameParent(doc.resolve(head)) ? undefined : areaBetween(doc.resolve(anchor), doc.resolve(head));
    if (area) out.push(...cellsOf(area).map(({ node, pos }) => Decoration.node(pos, pos + node.nodeSize, { class: 'richtext-selection', style })));
    else if (anchor !== head) out.push(Decoration.inline(Math.min(anchor, head), Math.max(anchor, head), { class: 'richtext-selection', style }));
    if (doc.resolve(head).parent.inlineContent) {
      // On the far side of this person's own cursor: a browser composes no
      // word right behind an element.
      out.push(Decoration.widget(head, () => caret(name, color), { key: `${peer.clientId}:${color}:${name}`, side: 1, ignoreSelection: true, marks: [] }));
    } else {
      const node = doc.nodeAt(head);
      if (node) out.push(Decoration.node(head, head + node.nodeSize, { class: 'richtext-selected', style }));
    }
  }
  return { at, shown: DecorationSet.create(doc, out) };
}

function caret(name: string, color: string): HTMLElement {
  const dom = document.createElement('span');
  dom.className = 'richtext-cursor';
  dom.style.setProperty('--richtext-user', color);
  // The style sheet writes the name. As text of the element it would be text
  // in the line, and Chromium ends a composition beside it.
  if (name !== '') dom.dataset['name'] = name;
  return dom;
}

const HEX = /^#(?:[0-9a-f]{3,4}|[0-9a-f]{6}|[0-9a-f]{8})$/i;

/**
 * Reads what another editor says of itself, and takes nothing it does not
 * know: the state comes from another person's browser, and its color goes
 * into a style.
 */
function parse(value: unknown): CursorState | undefined {
  if (typeof value !== 'object' || value === null) return undefined;
  const { field, user, anchor, head } = value as Record<string, unknown>;
  if (typeof field !== 'string') return undefined;
  const { name, color } = (typeof user === 'object' && user !== null ? user : {}) as Record<string, unknown>;
  const place = (given: unknown): CursorPlace | undefined => {
    const { block, at } = (typeof given === 'object' && given !== null ? given : {}) as Record<string, unknown>;
    if (typeof block !== 'string') return undefined;
    return { block, ...(typeof at === 'string' ? { at } : {}) };
  };
  const [from, to] = [place(anchor), place(head)];
  return {
    field,
    user: {
      ...(typeof name === 'string' ? { name: name.slice(0, 64) } : {}),
      ...(typeof color === 'string' && HEX.test(color) ? { color } : {}),
    },
    ...(from && to ? { anchor: from, head: to } : {}),
  };
}

const COLORS = ['#2563eb', '#db2777', '#059669', '#d97706', '#7c3aed', '#dc2626', '#0891b2', '#65a30d'];

function colorOf(clientId: string): string {
  let hash = 0;
  for (let i = 0; i < clientId.length; i++) hash = (hash * 31 + clientId.charCodeAt(i)) >>> 0;
  return COLORS[hash % COLORS.length]!;
}
