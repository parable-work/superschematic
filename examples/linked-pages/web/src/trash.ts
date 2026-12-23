// The trash: the pages that were deleted, each once with the pages that went
// along, and a button that brings them back.
import { refusal } from './refusals.ts';
import type { Wiki } from './wiki.ts';

export interface TrashOptions {
  readonly wiki: Wiki;
  readonly place: HTMLElement;
  /** A page is back, where it was, or at the top when the page it was in is still in the trash. */
  readonly onRestored: (id: string) => void;
  readonly say: (words: string) => void;
}

export async function showTrash(options: TrashOptions): Promise<void> {
  const { wiki, place, onRestored, say } = options;
  const items = (await wiki.trash()).map(page => {
    const button = document.createElement('button');
    button.textContent = 'Restore';
    button.setAttribute('aria-label', `Restore ${page.title}`);
    button.onclick = async () => {
      try {
        await wiki.sdk.pages.restorePage(page.id, {});
        onRestored(page.id);
      } catch (error) {
        say(refusal(error));
        await showTrash(options);
      }
    };
    const title = document.createElement('strong');
    title.textContent = page.title;
    const item = document.createElement('li');
    item.append(title, ` deleted by ${page.by} on ${page.at.toLocaleString()} `, button);
    return item;
  });
  place.replaceChildren(...(items.length ? items : ['The trash is empty.']));
}
