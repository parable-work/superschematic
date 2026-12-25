// The wiki as one person sees it, or whoever holds a link: the generated SDK
// with their token, the titles of the pages, the pages inside one, the
// versions of one, the trash, the people a page mentions, and the search.
import { ApiError, WikiApiSDK } from '@schemas/wiki-api-sdk';
import { personOf, type Person } from '../../server/people.ts';

export interface TreePage {
  readonly id: string;
  readonly title: string;
  readonly parentId?: string | null;
  /** Whether there are pages inside it. */
  readonly holds?: boolean;
}

export interface DeletedPage {
  readonly id: string;
  readonly title: string;
  readonly at: Date;
  readonly by: string;
}

/** A page as it was after one person's or several people's writing. */
export interface Version {
  readonly number: number;
  /** When the last change in it was made. */
  readonly at: Date;
  /** Who wrote in it, the first writer first. */
  readonly by: readonly string[];
  readonly name?: string;
  /** The version it brought back. */
  readonly restoredFrom?: number;
}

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
    /** Who is signed in, if anybody is. */
    readonly person?: Person,
    /** The token of a link, which the SDK sends in a header of its own. */
    link?: string
  ) {
    this.sdk = new WikiApiSDK({ baseUrl: url, ...(person ? { auth: { token: person.token } } : {}), ...(link ? { shareLink: link } : {}) });
  }

  /** Every page this person may read, by title. */
  async pages(): Promise<TreePage[]> {
    const pages: TreePage[] = [];
    for await (const page of this.sdk.pages.listPagesAll()) {
      this.titles.set(page.id, page.title);
      pages.push(page);
    }
    return pages.sort((a, b) => a.title.localeCompare(b.title));
  }

  /** The pages inside a page, or those at the top, in the order people gave them. */
  async pagesIn(parent: string | null): Promise<TreePage[]> {
    const pages: TreePage[] = [];
    for await (const page of this.sdk.pages.listPagesAll({ where: { parentId: parent ?? { isNull: true } } })) {
      this.titles.set(page.id, page.title);
      pages.push(page);
    }
    if (parent === null) {
      // A page shared by itself stands at the top for whoever may not read the page it is in.
      const all = await this.pages();
      const ids = new Set(all.map(page => page.id));
      pages.push(...all.filter(page => page.parentId && !ids.has(page.parentId)));
    }
    // The pages one level further down say which of these have any.
    const holding = new Set<string>();
    for (let at = 0; at < pages.length; at += 50) {
      const ids = pages.slice(at, at + 50).map(page => page.id);
      for await (const page of this.sdk.pages.listPagesAll({ where: { parentId: { in: ids } } })) if (page.parentId) holding.add(page.parentId);
    }
    return pages.map(page => ({ ...page, holds: holding.has(page.id) }));
  }

  /** The pages a page is in, from the top down. */
  async above(id: string): Promise<TreePage[]> {
    const { ancestors } = await this.sdk.page.tree.ancestors(id);
    return ancestors.map(page => ({ id: page.id, title: page.label ?? '' }));
  }

  /** What was deleted, the last first. A page that went along with another is not listed. */
  async trash(): Promise<DeletedPage[]> {
    const pages = [];
    for await (const { id, title, deletedAt, deletedBy } of this.sdk.pages.listDeletedPagesAll()) {
      pages.push({ id, title, at: new Date(String(deletedAt)), by: personOf(deletedBy)?.name ?? 'someone' });
    }
    return pages;
  }

  /** A page's versions without their text, the last first, and what asks for those before them. */
  async versions(id: string, cursor?: string): Promise<{ items: Version[]; next: string | null }> {
    const { items, next } = await this.sdk.page.revisions.listRevisions(id, { newest: true, data: false, limit: 30, ...(cursor ? { cursor } : {}) });
    return {
      items: items.map(({ revision, createdAt, createdBy, updatedAt, editors, name, restoredFrom }) => ({
        number: revision,
        at: new Date(updatedAt ?? createdAt),
        by: (editors ?? [createdBy]).map(id => personOf(id)?.name ?? 'someone'),
        ...(name ? { name } : {}),
        ...(restoredFrom ? { restoredFrom } : {}),
      })),
      next: next ?? null,
    };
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
      return 'a page that is not here for you';
    }
  }

  /** The pages that link to a page, each once. */
  async backlinks(id: string): Promise<{ id: string; title: string }[]> {
    const { items } = await this.sdk.pageLinks.backlinks(id);
    const ids = new Set(items.filter(item => item.table === 'Page').map(item => item.key));
    return Promise.all([...ids].map(async key => ({ id: key, title: await this.title(key) })));
  }

  /** The people a page mentions, each with whether they may read it, or undefined for a person who may not edit the page. */
  async mentions(id: string): Promise<{ id: string; reads: boolean }[] | undefined> {
    try {
      return await this.sdk.pageLinks.mentions(id);
    } catch (error) {
      if (error instanceof ApiError && error.statusCode === 403) return undefined;
      throw error;
    }
  }

  /** The pages that mention this person, the last first. */
  async mentionedIn(): Promise<{ id: string; title: string }[]> {
    const notices = (await this.read('/api/inbox')) as { subjectKey: string }[];
    return Promise.all([...new Set(notices.map(notice => notice.subjectKey))].map(async id => ({ id, title: await this.title(id) })));
  }

  async search(q: string): Promise<Hit[]> {
    return ((await this.read(`/api/search?${new URLSearchParams({ q })}`)) as { data: { items: Hit[] } }).data.items;
  }

  /** Asks a route that is not in the SDK. */
  private async read(path: string): Promise<unknown> {
    const answer = await fetch(this.url + path, { headers: { authorization: `Bearer ${this.person?.token}` } });
    if (!answer.ok) throw new Error(`${path} answered ${answer.status}`);
    return answer.json();
  }
}
