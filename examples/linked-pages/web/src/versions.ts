// The versions of a page: the last first, by day, each with who wrote in it.
// A person names one, looks at one as it was, and restores one.
import { html, referencedRows, renderRichText } from '@superschematic/richtext/render';
import { PageViewBodyRichText } from '@schemas/wiki-api-types/validators';
import { refusal } from './refusals.ts';
import type { Version, Wiki } from './wiki.ts';

export interface VersionsOptions {
  readonly wiki: Wiki;
  /** The page whose versions these are. */
  readonly id: string;
  readonly place: HTMLElement;
  /** A version was picked, to look at. */
  readonly onOpen: (version: Version) => void;
  readonly say: (words: string) => void;
  /** Asks for a version's name. Null leaves it as it is, and '' takes it away. */
  readonly askName: (now: string) => string | null;
}

export class Versions {
  private items: Version[] = [];
  private next: string | null = null;
  private turn = 0;

  constructor(private readonly options: VersionsOptions) {}

  /** Reads the latest versions again. Those a person paged to are closed. */
  async refresh(): Promise<void> {
    const turn = ++this.turn;
    const page = await this.options.wiki.versions(this.options.id);
    if (turn !== this.turn) return;
    this.items = page.items;
    this.next = page.next;
    this.draw();
  }

  /** Reads the versions before those shown. */
  async older(): Promise<void> {
    if (this.next === null) return;
    const turn = ++this.turn;
    const page = await this.options.wiki.versions(this.options.id, this.next);
    if (turn !== this.turn) return;
    this.items = [...this.items, ...page.items];
    this.next = page.next;
    this.draw();
  }

  async name(version: Version): Promise<void> {
    const name = this.options.askName(version.name ?? '');
    if (name === null) return;
    await this.run(() => this.options.wiki.sdk.page.revisions.nameRevision(this.options.id, { revision: version.number, name: name.trim() || null }));
  }

  /** Makes the page's text what it was. The version it had stays in the list. */
  async restore(version: Version): Promise<void> {
    await this.run(async () => {
      const { restored } = await this.options.wiki.sdk.page.revisions.restoreRevision(this.options.id, { revision: version.number });
      this.options.say(restored ? `The page is as it was on ${version.at.toLocaleString()}.` : 'The page already reads like that.');
    });
  }

  private async run(act: () => Promise<unknown>): Promise<void> {
    try {
      await act();
    } catch (error) {
      this.options.say(refusal(error));
    }
    await this.refresh();
  }

  private draw(): void {
    const days = new Map<string, HTMLElement[]>();
    for (const version of this.items) {
      const day = version.at.toLocaleDateString(undefined, { dateStyle: 'long' });
      days.set(day, [...(days.get(day) ?? []), this.row(version)]);
    }
    const shown: HTMLElement[] = [...days].map(([day, rows]) => {
      const heading = document.createElement('h3');
      heading.textContent = day;
      const list = document.createElement('ul');
      list.append(...rows);
      const item = document.createElement('li');
      item.append(heading, list);
      return item;
    });
    if (this.next !== null) {
      const item = document.createElement('li');
      item.append(button('Older versions', 'Older versions', () => void this.older()));
      shown.push(item);
    }
    this.options.place.replaceChildren(...shown);
  }

  private row(version: Version): HTMLElement {
    const time = version.at.toLocaleTimeString(undefined, { timeStyle: 'short' });
    const what = version.name ?? time;
    const who = document.createElement('small');
    who.textContent = [version.name ? time : '', version.by.join(', '), version.restoredFrom ? 'restored' : ''].filter(Boolean).join(' · ');
    const item = document.createElement('li');
    item.append(
      button(what, `Look at version ${version.number}`, () => this.options.onOpen(version)),
      who,
      button(version.name ? 'Rename' : 'Name', `Name version ${version.number}`, () => void this.name(version))
    );
    return item;
  }
}

function button(words: string, label: string, act: () => void): HTMLButtonElement {
  const made = document.createElement('button');
  made.textContent = words;
  made.setAttribute('aria-label', label);
  made.onclick = act;
  return made;
}

/** A page as a version has it, in HTML that is safe to show. Nobody writes in it, so it needs no editor. */
export async function renderVersion(wiki: Wiki, id: string, version: number): Promise<{ title: string; body: string }> {
  const { data } = await wiki.sdk.page.revisions.getRevision(id, { revision: version });
  const { title, body } = data as { title: string; body?: unknown };
  const spec = PageViewBodyRichText['x-rich-text'];
  // The version holds the ids of the pages it names, and each has the title it has today.
  const titles = new Map<string, string>();
  await Promise.all(referencedRows(body, spec).map(async ({ key }) => titles.set(key, await wiki.title(key))));
  return {
    title,
    body: renderRichText(body, {
      spec,
      row: ({ key }) => ({ title: titles.get(key) ?? '', url: `#${key}` }),
      blocks: { PageCard: ({ attrs }) => html`<div class="page-card"><strong>${titles.get(String(attrs['page']))}</strong>${attrs['note']}</div>` },
    }),
  };
}
