// The Share panel of a page: whom it is for, what each person may do with it,
// and its links. Only a page's writer shares it, so anybody else is told so.
import type { PageAudience, RowShareLevel, RowShareLink, SharePageInput } from '@schemas/wiki-api-types';
import { parseIdentityUUID } from 'superscalar/scalars';
import { people } from '../../server/people.ts';
import { refusal } from './refusals.ts';
import type { Wiki } from './wiki.ts';

export type Level = 'read' | 'comment' | 'edit';

/** The list that names whoever holds each level. A list may hold ids of links beside those of people. */
const lists = { read: 'audienceNamed', comment: 'audienceComment', edit: 'audienceEdit' } as const;
const levels = Object.keys(lists) as Level[];
const named = (page: PageAudience, level: Level) => page[lists[level]] ?? [];

/** Whom a page may be for, beside its writer and the people and links it names. */
const choices: Record<string, { words: string; set: SharePageInput }> = {
  inherit: { words: 'Whoever the page it is in is for', set: { audience: 'inherit' } },
  // Nobody is left on a list, so opening the page later starts from nobody.
  private: { words: 'You alone', set: { audience: 'private', audienceNamed: [], audienceComment: [], audienceEdit: [] } },
  named: { words: 'You and the people below', set: { audience: 'named' } },
  read: { words: 'Everyone who signs in may read', set: { audience: 'everyone', audienceEveryone: 'read' } },
  comment: { words: 'Everyone who signs in may comment', set: { audience: 'everyone', audienceEveryone: 'comment' } },
  edit: { words: 'Everyone who signs in may edit', set: { audience: 'everyone', audienceEveryone: 'edit' } },
  public: { words: 'Anyone may read, signed in or not', set: { audience: 'public', audienceEveryone: 'read' } },
};

export interface SharePanelOptions {
  readonly wiki: Wiki;
  /** The page to share. */
  readonly id: string;
  readonly place: HTMLElement;
  /** Whom the page is for has changed. */
  readonly onChange?: () => void;
  readonly say: (words: string) => void;
}

export class SharePanel {
  /** Whom the page is for, once read. Nobody but its writer reads it. */
  private page: PageAudience | undefined;
  private links: RowShareLink[] = [];
  /** The address of the link just made. The server keeps a hash of its token, so nothing can show it again. */
  private made: string | undefined;

  constructor(private readonly options: SharePanelOptions) {}

  async refresh(): Promise<void> {
    const { wiki, id } = this.options;
    try {
      const { shares } = await wiki.sdk.pageLinks.access(id);
      [this.page, this.links] = shares ? await Promise.all([wiki.sdk.pages.getAudience(id), wiki.sdk.pageSharing.list(id)]) : [undefined, []];
    } catch {
      // The page was deleted meanwhile, or is for this person no longer.
      this.page = undefined;
    }
    this.draw();
  }

  /** Says whom the page is for. */
  async choose(choice: string): Promise<void> {
    await this.run(async () => {
      await this.options.wiki.sdk.pages.sharePage(this.options.id, choices[choice]!.set);
      // A private page opens to no link. One that is still there would open it once the page is shared again.
      if (choice === 'private') for (const link of this.open()) await this.options.wiki.sdk.pageSharing.revoke(this.options.id, link.id);
    });
  }

  /** Lets a person do as much as a level with the page, or takes them off it. */
  async let(person: string, level?: Level): Promise<void> {
    await this.run(async () => {
      const { pages } = this.options.wiki.sdk;
      // Read now, since a link or a person may have come onto a list since it was drawn.
      const page = await pages.getAudience(this.options.id);
      const who = parseIdentityUUID(person)!;
      const without = (list: Level) => named(page, list).filter(id => id !== who);
      const set = Object.fromEntries(levels.map(list => [lists[list], list === level ? [...without(list), who] : without(list)]));
      await pages.sharePage(this.options.id, { ...set, ...(page.audience === 'private' ? { audience: 'named' } : {}) });
    });
  }

  /** Makes a link, which opens the page to whoever has it. */
  async link(level: Level): Promise<void> {
    await this.run(async () => {
      const { token } = await this.options.wiki.sdk.pageSharing.create(this.options.id, { level: level as RowShareLevel });
      // After the #, where a browser sends it to no server.
      this.made = `${this.options.wiki.url}/#link=${token}`;
    });
    this.options.place.querySelector<HTMLInputElement>('#made')?.select();
  }

  async end(link: string): Promise<void> {
    await this.run(async () => {
      await this.options.wiki.sdk.pageSharing.revoke(this.options.id, link);
      this.made = undefined;
    });
  }

  /** Says which people the page mentions may not read it. The page's own writer can let them from here. */
  showUnread(place: HTMLElement, ids: readonly string[]): void {
    const rows = people
      .filter(({ id }) => ids.includes(parseIdentityUUID(id)!))
      .map(({ id, name }) => make('li', `${name} cannot read this page. `, this.page ? button(`Let ${name} read it`, `Let ${name} read it`, () => this.let(id, 'read')) : 'Ask its writer to share it.'));
    place.replaceChildren(...rows);
  }

  private async run(act: () => Promise<unknown>): Promise<void> {
    this.options.say('');
    try {
      await act();
    } catch (error) {
      this.options.say(refusal(error));
    }
    await this.refresh();
    this.options.onChange?.();
  }

  /** The links that open the page now. */
  private open(): RowShareLink[] {
    return this.links.filter(link => !link.revokedAt && !(link.endsAt && new Date(link.endsAt) <= new Date()));
  }

  private draw(): void {
    const { place, wiki } = this.options;
    const had = place.contains(document.activeElement) ? document.activeElement?.getAttribute('aria-label') : undefined;
    const { page } = this;
    if (!page) return place.replaceChildren(make('p', 'Only the person who made this page can share it.'));

    const rows = people
      .filter(person => person.id !== wiki.person?.id)
      .map(({ id, name, guest }) => {
        const holds = [...levels].reverse().find(level => named(page, level).includes(parseIdentityUUID(id)!));
        const options = { '': 'Not named', read: 'May read', comment: 'May comment', edit: 'May edit' };
        return make('li', guest ? `${name} (guest)` : name, choice(`What ${name} may do`, options, holds ?? '', level => this.let(id, (level || undefined) as Level | undefined)));
      });

    // The arrow keys step through a choice, so this one waits for its button: on the way they may pass “You alone” or “Anyone”.
    const audience = choice('Who this page is for', this.offered(page), chosen(page));
    const level = choice('What the link lets people do', { read: 'Read', comment: 'Read and comment', edit: 'Edit, once they sign in' }, 'read');
    const links = this.open().map(link =>
      make('li', `${{ read: 'Reads', comment: 'Comments', edit: 'Edits' }[link.level]}, made ${new Date(link.createdAt).toLocaleString()}`, button('End', `End the link made ${new Date(link.createdAt).toLocaleString()}`, () => this.end(link.id)))
    );
    place.replaceChildren(
      make('h2', 'Who this page is for'),
      make('div', audience, button('Change', 'Change who this page is for', () => this.choose(audience.value))),
      make('ul', ...rows),
      make('h2', 'Links'),
      make('div', level, button('Make a link', 'Make a link', () => this.link(level.value as Level))),
      ...(this.made ? [make('p', 'Copy the link now. It is not shown again.'), address(this.made)] : []),
      make('ul', ...links)
    );
    // What had the focus is a new element now, or is gone with its link.
    if (had) ([...place.querySelectorAll<HTMLElement>('[aria-label]')].find(one => one.getAttribute('aria-label') === had) ?? place.querySelector('select'))?.focus();
  }

  /** The choices for a page: one at the top is in no other. */
  private offered({ parentId }: PageAudience): Record<string, string> {
    return Object.fromEntries(Object.entries(choices).flatMap(([name, { words }]) => (name === 'inherit' && !parentId ? [] : [[name, words]])));
  }
}

function chosen({ audience, audienceEveryone, parentId }: PageAudience): string {
  if (audience === 'everyone') return audienceEveryone;
  return audience === 'inherit' && !parentId ? 'named' : audience;
}

function make(tag: string, ...children: (Node | string)[]): HTMLElement {
  const made = document.createElement(tag);
  made.append(...children);
  return made;
}

function button(words: string, label: string, act: () => Promise<void>): HTMLButtonElement {
  const made = make('button', words) as HTMLButtonElement;
  made.setAttribute('aria-label', label);
  made.onclick = () => void act();
  return made;
}

function choice(label: string, options: Record<string, string>, value: string, act?: (value: string) => Promise<void>): HTMLSelectElement {
  const made = document.createElement('select');
  made.setAttribute('aria-label', label);
  for (const [name, words] of Object.entries(options)) {
    const option = document.createElement('option');
    option.value = name;
    option.textContent = words;
    made.append(option);
  }
  made.value = value;
  if (act) made.onchange = () => void act(made.value);
  return made;
}

function address(value: string): HTMLInputElement {
  const made = document.createElement('input');
  Object.assign(made, { id: 'made', readOnly: true, value });
  made.setAttribute('aria-label', 'The new link');
  return made;
}
