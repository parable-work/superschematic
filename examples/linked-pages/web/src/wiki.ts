// The wiki as one person sees it: the generated SDK with their token, the
// titles of the pages, and the search.
import { WikiApiSDK } from '@schemas/wiki-api-sdk';
import type { Person } from '../../server/people.ts';

export interface Hit {
  readonly key: string;
  readonly title: string;
  readonly snippet: readonly { readonly text: string; readonly match?: boolean }[];
}

export class Wiki {
  readonly sdk: WikiApiSDK;
  private readonly titles = new Map<string, string>();

  constructor(
    readonly url: string,
    readonly person: Person
  ) {
    this.sdk = new WikiApiSDK({ baseUrl: url, auth: { token: person.token } });
  }

  /** Every page's id and title, by title. */
  async pages(): Promise<{ id: string; title: string }[]> {
    const pages = [];
    for await (const page of this.sdk.pages.listPagesAll()) {
      this.titles.set(page.id, page.title);
      pages.push(page);
    }
    return pages.sort((a, b) => a.title.localeCompare(b.title));
  }

  /** A page's title, for a link that holds the page's id alone. */
  async title(id: string): Promise<string> {
    const known = this.titles.get(id);
    if (known !== undefined) return known;
    try {
      const { title } = await this.sdk.pages.getPage(id);
      this.titles.set(id, title);
      return title;
    } catch {
      return 'a page that is gone';
    }
  }

  /** The pages that link to a page, each once. */
  async backlinks(id: string): Promise<{ id: string; title: string }[]> {
    const { items } = await this.sdk.pageLinks.backlinks(id);
    const ids = new Set(items.filter(item => item.table === 'Page').map(item => item.key));
    return Promise.all([...ids].map(async key => ({ id: key, title: await this.title(key) })));
  }

  async search(q: string): Promise<Hit[]> {
    const answer = await fetch(`${this.url}/api/search?${new URLSearchParams({ q })}`, { headers: { authorization: `Bearer ${this.person.token}` } });
    if (!answer.ok) throw new Error(`the search answered ${answer.status}`);
    return ((await answer.json()) as { data: { items: Hit[] } }).data.items;
  }
}
