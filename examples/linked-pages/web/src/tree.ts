// The sidebar's tree of pages. It lists the pages inside a page when that page
// is opened, and it moves, copies and deletes them. A person drags a page
// before, after or onto another, or uses the keys; see `key` below.
import type { IdentityUUID } from '@schemas/wiki-api-types';
import { refusal } from './refusals.ts';
import type { TreePage, Wiki } from './wiki.ts';

export interface PageTreeOptions {
  readonly wiki: Wiki;
  /** The list to draw the tree in. */
  readonly place: HTMLElement;
  /** A page was chosen. */
  readonly onOpen: (id: string) => void;
  /** A page was made, for the person to name. */
  readonly onAdded: (id: string) => void;
  /** The open page was deleted, by itself or with a page it was in. */
  readonly onGone: () => void;
  /** The tree has changed, so what else shows it is out of date. */
  readonly onChange?: () => void;
  /** Tells the person what happened, or why it did not. */
  readonly say: (words: string) => void;
  readonly ask: (question: string) => boolean;
}

/** Where a page goes: inside a page, or at the top, next to one there or at the end. */
export interface Place {
  readonly parent: string | null;
  readonly before?: string;
  readonly after?: string;
}

export class PageTree {
  /** The page that is open, which the tree marks. */
  current: string | undefined;
  /** The pages inside each opened page, and those at the top under null. */
  private inside = new Map<string | null, TreePage[]>();
  private readonly opened = new Set<string>();
  /** The one page that Tab reaches; the arrow keys go on from it. */
  private focused: string | undefined;
  private dragged: string | undefined;
  private loading: Promise<void> | undefined;

  constructor(private readonly options: PageTreeOptions) {
    const { place } = options;
    place.setAttribute('role', 'tree');
    place.onclick = event => void this.click(event);
    place.onkeydown = event => void this.key(event);
    place.ondragstart = event => this.drag(event);
    place.ondragover = event => this.dragOver(event);
    place.ondragleave = () => this.mark();
    place.ondragend = () => {
      this.dragged = undefined;
      this.mark();
    };
    place.ondrop = event => void this.drop(event);
  }

  /** Reads the top and each opened page again, and draws the tree. */
  refresh(): Promise<void> {
    const loading: Promise<void> = Promise.all([null, ...this.opened].map(async parent => [parent, await this.options.wiki.pagesIn(parent)] as const)).then(read => {
      // A later refresh has asked for more than this one, so it draws.
      if (loading !== this.loading) return this.loading;
      this.inside = new Map(read);
      for (const id of this.opened) if (!this.page(id)) this.opened.delete(id);
      this.draw();
    });
    return (this.loading = loading);
  }

  /** Marks the page that is open, and opens the pages it is in. */
  async show(id: string, above: readonly string[]): Promise<void> {
    if (id !== this.current) this.focused = id;
    this.current = id;
    for (const page of above) this.opened.add(page);
    await this.refresh();
  }

  focus(id: string | undefined): void {
    if (id) this.focused = id;
    this.draw();
    this.item(this.focused)?.focus();
  }

  /** Makes a page inside another, or at the top. */
  async add(parent: string | null): Promise<void> {
    await this.attempt(async () => {
      const { id } = await this.options.wiki.sdk.pages.createPage({ title: 'New page', parentId: parent as IdentityUUID | null });
      this.options.onAdded(id);
    });
  }

  async move(id: string, place: Place): Promise<void> {
    if (id === place.before || id === place.after) return;
    await this.attempt(async () => {
      await this.options.wiki.sdk.page.tree.moveTo(id, place);
      if (place.parent) this.opened.add(place.parent);
      await this.refresh();
      this.focus(id);
      this.options.onChange?.();
    });
  }

  /** Copies a page, with the pages inside it when deep, below itself. */
  async duplicate(id: string, deep: boolean): Promise<void> {
    await this.attempt(async () => {
      const copy = await this.options.wiki.sdk.page.tree.copy(id, { after: id, deep });
      this.options.onOpen(copy.id);
      this.options.say(copy.copied > 1 ? `Duplicated ${count(copy.copied)}.` : 'Duplicated the page.');
    });
  }

  /** Puts a page and the pages inside it in the trash, once the person agrees. */
  async remove(id: string): Promise<void> {
    await this.attempt(async () => {
      const { wiki, ask, say, onGone, onChange } = this.options;
      const title = await wiki.title(id);
      const below = await wiki.sdk.page.tree.subtree(id, { limit: 1000 });
      const along = below.rows.length ? ` and ${below.next ? 'more than ' : ''}${count(below.rows.length)} inside it` : '';
      if (!ask(`Move “${title}”${along} to the trash? You can restore from the trash for 30 days.`)) return;
      const next = this.nextTo(id);
      await wiki.sdk.pages.deletePage(id);
      if (this.current === id || below.rows.some(row => row.id === this.current)) {
        this.current = undefined;
        onGone();
      }
      await this.refresh();
      this.focus(next);
      say(`“${title}” is in the trash.`);
      onChange?.();
    });
  }

  /** Runs what the person asked for. When the wiki refuses it, says why and draws what is there. */
  private async attempt(run: () => Promise<void>): Promise<void> {
    this.options.say('');
    try {
      await run();
    } catch (error) {
      this.options.say(refusal(error));
      await this.refresh();
    }
  }

  // What is drawn.

  private draw(): void {
    const { place } = this.options;
    const had = place.contains(document.activeElement);
    const shown = this.shown();
    if (!this.focused || !shown.includes(this.focused)) this.focused = this.current && shown.includes(this.current) ? this.current : shown[0];
    place.replaceChildren(...this.items(null, 1));
    // The item that had the focus is a new element now.
    if (had) this.item(this.focused)?.focus();
  }

  private items(parent: string | null, level: number): HTMLElement[] {
    return (this.inside.get(parent) ?? []).map(page => {
      const inside = this.opened.has(page.id) ? this.items(page.id, level + 1) : undefined;
      const item = document.createElement('li');
      item.dataset['page'] = page.id;
      item.tabIndex = page.id === this.focused ? 0 : -1;
      item.setAttribute('role', 'treeitem');
      item.setAttribute('aria-label', page.title);
      item.setAttribute('aria-level', String(level));
      if (page.id === this.current) item.setAttribute('aria-current', 'page');
      // Whether a page has pages inside is known once it has been opened.
      if (inside?.length !== 0) item.setAttribute('aria-expanded', String(inside !== undefined));

      const row = document.createElement('div');
      row.className = 'row';
      row.draggable = true;
      row.append(part('twisty', ''), part('name', page.title), part('add', '+', 'New page inside'));
      item.append(row);
      if (inside?.length) {
        const group = document.createElement('ul');
        group.setAttribute('role', 'group');
        group.append(...inside);
        item.append(group);
      }
      return item;
    });
  }

  private item(id: string | undefined): HTMLElement | undefined {
    return [...this.options.place.querySelectorAll('li')].find(item => item.dataset['page'] === id);
  }

  private page(id: string): TreePage | undefined {
    return [...this.inside.values()].flat().find(page => page.id === id);
  }

  /** The pages on the screen, from the top down. */
  private shown(parent: string | null = null): string[] {
    return (this.inside.get(parent) ?? []).flatMap(({ id }) => [id, ...(this.opened.has(id) ? this.shown(id) : [])]);
  }

  /** The page to go to when one is gone: the next beside it, the one before it, or the one it was in. */
  private nextTo(id: string): string | undefined {
    const { parent, beside, at } = this.position(id);
    return (beside[at + 1] ?? beside[at - 1])?.id ?? parent ?? undefined;
  }

  private position(id: string) {
    const parent = this.page(id)?.parentId ?? null;
    const beside = this.inside.get(parent) ?? [];
    return { parent, beside, at: beside.findIndex(page => page.id === id) };
  }

  // The mouse.

  private async click(event: MouseEvent): Promise<void> {
    const id = pageAt(event);
    if (!id) return;
    const { classList } = event.target as HTMLElement;
    if (classList.contains('add')) return this.add(id);
    if (classList.contains('twisty')) return this.toggle(id);
    this.focused = id;
    this.options.onOpen(id);
  }

  private async toggle(id: string, open = !this.opened.has(id)): Promise<void> {
    if (open) this.opened.add(id);
    else this.opened.delete(id);
    this.focused = id;
    await this.refresh();
  }

  private drag(event: DragEvent): void {
    this.dragged = pageAt(event);
    // Firefox starts no drag that carries nothing.
    event.dataTransfer?.setData('text/plain', this.page(this.dragged ?? '')?.title ?? '');
  }

  private dragOver(event: DragEvent): void {
    if (!this.dragged || !pageAt(event)) return;
    event.preventDefault();
    this.mark(event);
  }

  private async drop(event: DragEvent): Promise<void> {
    const { dragged } = this;
    const id = pageAt(event);
    this.dragged = undefined;
    this.mark();
    if (!dragged || !id || dragged === id) return;
    event.preventDefault();
    const { parent } = this.position(id);
    const first = this.opened.has(id) ? this.inside.get(id)?.[0]?.id : undefined;
    switch (sideOf(event)) {
      case 'before':
        return this.move(dragged, { parent, before: id });
      case 'inside':
        return this.move(dragged, { parent: id });
      case 'after':
        // Below an opened page is above the first page inside it.
        return this.move(dragged, first ? { parent: id, before: first } : { parent, after: id });
    }
  }

  /** Shows where the dragged page would go. */
  private mark(event?: DragEvent): void {
    for (const row of this.options.place.querySelectorAll<HTMLElement>('[data-drop]')) delete row.dataset['drop'];
    const row = event && rowAt(event);
    if (row) row.dataset['drop'] = sideOf(event);
  }

  // The keys: those of every tree, Delete, and Alt with an arrow, which moves
  // the page up, down, into the page above it, or out of the page it is in.

  private async key(event: KeyboardEvent): Promise<void> {
    const id = this.focused;
    if (!id || event.ctrlKey || event.metaKey) return;
    const run = event.altKey ? this.moveBy(id, event.key) : this.step(id, event.key);
    if (!run) return;
    event.preventDefault();
    await run();
  }

  private moveBy(id: string, key: string): (() => Promise<void>) | undefined {
    const { parent, beside, at } = this.position(id);
    const above = beside[at - 1]?.id;
    const below = beside[at + 1]?.id;
    const to = (place: Place | undefined) => async () => {
      if (place) await this.move(id, place);
    };
    switch (key) {
      case 'ArrowUp':
        return to(above ? { parent, before: above } : undefined);
      case 'ArrowDown':
        return to(below ? { parent, after: below } : undefined);
      case 'ArrowRight':
        return to(above ? { parent: above } : undefined);
      case 'ArrowLeft':
        return to(parent ? { parent: this.position(parent).parent, after: parent } : undefined);
    }
    return undefined;
  }

  private step(id: string, key: string): (() => Promise<void>) | undefined {
    const shown = this.shown();
    const at = shown.indexOf(id);
    const go = (to: string | null | undefined) => async () => this.focus(to ?? undefined);
    const opened = this.opened.has(id);
    const first = opened ? this.inside.get(id)?.[0]?.id : undefined;
    switch (key) {
      case 'ArrowDown':
        return go(shown[at + 1]);
      case 'ArrowUp':
        return go(shown[at - 1]);
      case 'Home':
        return go(shown[0]);
      case 'End':
        return go(shown.at(-1));
      case 'ArrowRight':
        return opened ? go(first) : () => this.toggle(id, true);
      case 'ArrowLeft':
        return first ? () => this.toggle(id, false) : go(this.position(id).parent);
      case 'Enter':
      case ' ':
        return async () => this.options.onOpen(id);
      case 'Delete':
      case 'Backspace':
        return () => this.remove(id);
    }
    // A letter goes to the next page whose title starts with it.
    if (key.length !== 1) return undefined;
    const rest = [...shown.slice(at + 1), ...shown.slice(0, at)];
    return go(rest.find(other => this.page(other)?.title.toLowerCase().startsWith(key.toLowerCase())));
  }
}

const count = (pages: number): string => (pages === 1 ? '1 page' : `${pages} pages`);

/** A part of a row for the mouse alone: the keys and the page's own buttons do the same. */
function part(name: string, text: string, title = ''): HTMLElement {
  const made = document.createElement('span');
  made.className = name;
  made.textContent = text;
  made.title = title;
  made.setAttribute('aria-hidden', 'true');
  return made;
}

const rowAt = (event: Event): HTMLElement | null => (event.target as HTMLElement).closest<HTMLElement>('.row');
const pageAt = (event: Event): string | undefined => rowAt(event)?.closest('li')?.dataset['page'];

/** The upper and the lower quarter of a row are beside its page, and the rest is inside it. */
function sideOf(event: DragEvent): 'before' | 'inside' | 'after' {
  const { top, height } = rowAt(event)!.getBoundingClientRect();
  const down = (event.clientY - top) / height;
  return down < 0.25 ? 'before' : down > 0.75 ? 'after' : 'inside';
}
