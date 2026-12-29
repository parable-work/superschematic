// A page for whoever is not signed in: one that a link opens, or a public
// one. It is read as it is, with no editor, and with its comments when a link
// opens it.
import { personOf, type Person } from '../../server/people.ts';
import { refusal } from './refusals.ts';
import type { Level } from './share.ts';
import { renderBody } from './versions.ts';
import { Wiki } from './wiki.ts';

/** What a link opened: the wiki as whoever holds it sees it, the page, and what they may do there. */
export interface Opened {
  readonly wiki: Wiki;
  readonly page: string;
  readonly level: Level;
}

/** Opens a link. A person who is signed in stays who they are, and one with a link to edit is on the page's list from then on. */
export async function openLink(url: string, token: string, person?: Person): Promise<Opened> {
  if (!person) {
    const wiki = new Wiki(url, undefined, token);
    const { targetId, level } = await wiki.sdk.pageSharing.opened();
    return { wiki, page: targetId, level: level as Level };
  }
  const { targetId, level } = await new Wiki(url, person).sdk.pageSharing.accept({ token });
  return { wiki: new Wiki(url, person, level === 'edit' ? undefined : token), page: targetId, level: level as Level };
}

/** Draws a page to read. level is what the link that opened it lets its holder do, if a link did. */
export async function showVisit(place: HTMLElement, wiki: Wiki, id: string, level?: Level): Promise<void> {
  const title = document.createElement('h1');
  const body = document.createElement('div');
  try {
    const page = await wiki.sdk.site.readPage(id as never);
    title.textContent = page.title;
    // renderRichText escapes every value, so this is the page's own HTML and nothing a person wrote as such.
    body.innerHTML = await renderBody(wiki, page.body);
  } catch (error) {
    body.textContent = refusal(error);
    level = undefined;
  }
  place.replaceChildren(title, body);
  if (level) place.append(await comments(wiki, id, level, () => showVisit(place, wiki, id, level)));
}

async function comments(wiki: Wiki, id: string, level: Level, again: () => Promise<void>): Promise<HTMLElement> {
  const part = document.createElement('section');
  const heading = document.createElement('h2');
  heading.textContent = 'Comments';
  const list = document.createElement('ul');
  for (const message of (await wiki.sdk.page.comments.listMessages(id, {})).items) {
    const item = document.createElement('li');
    item.textContent = `${personOf(message.author)?.name ?? 'Someone with a link'}: ${message.body}`;
    list.append(item);
  }
  part.append(heading, list);
  if (level === 'read') return part;

  const form = document.createElement('form');
  form.innerHTML = '<input name="body" required aria-label="Your comment" /> <button>Comment</button> <p role="status"></p>';
  form.onsubmit = async event => {
    event.preventDefault();
    try {
      await wiki.sdk.page.comments.post(id, { body: form.querySelector('input')!.value });
      await again();
    } catch (error) {
      form.querySelector('p')!.textContent = refusal(error);
    }
  };
  part.append(form);
  return part;
}
