// The wiki's page: the tree of pages, the one that is open with its editor,
// the pages that link to it, its comments and its versions, whom it is for,
// and the trash. ?as=bob is Bob. With no name nobody is signed in, and the page
// shows what a link opens (#link=...) or a public page (#<its id>).
import '@superschematic/richtext/style.css';
import 'prosemirror-view/style/prosemirror.css';
import { commentRanges } from '@superschematic/richtext';
import { parseIdentityUUID } from 'superscalar/scalars';
import { people, personOf } from '../../server/people.ts';
import { addCard, commentOn, linkTo, mention, openPage, resolveThread, type OpenPage } from './editor.ts';
import { refusal } from './refusals.ts';
import { SharePanel } from './share.ts';
import { showTrash } from './trash.ts';
import { PageTree } from './tree.ts';
import { Versions, renderVersion } from './versions.ts';
import { openLink, showVisit, type Opened } from './visit.ts';
import { Wiki, type Version } from './wiki.ts';

const person = people.find(one => one.name.toLowerCase() === new URLSearchParams(location.search).get('as'));
let wiki = new Wiki(location.origin, person);
const at = <T extends HTMLElement>(id: string) => document.getElementById(id) as T;

let open: OpenPage | undefined;
let openId: string | undefined;
let versions: Versions | undefined;
let sharing: SharePanel | undefined;

const say = (words: string) => void (at('said').textContent = words);
const ask = (question: string) => confirm(question);

// A link's token leaves the address bar before anything else, so that nobody
// copies it from there or finds it in the history.
const token = new URLSearchParams(location.hash.slice(1)).get('link');
let opened: Opened | undefined;
if (token) {
  history.replaceState(null, '', location.pathname + location.search);
  try {
    opened = await openLink(location.origin, token, person);
    wiki = opened.wiki;
  } catch (error) {
    say(refusal(error));
  }
}

const tree = new PageTree({
  wiki,
  place: at('pages'),
  onOpen: id => void show(id),
  onAdded: id => void show(id).then(() => at<HTMLInputElement>('title').select()),
  onGone: leave,
  onChange: () => void around(),
  say,
  ask,
});

/** An element with its text and children, none of it read as HTML. */
function element(tag: string, ...children: (Node | string)[]): HTMLElement {
  const made = document.createElement(tag);
  made.append(...children);
  return made;
}

function pageLink(id: string, title: string): HTMLElement {
  const link = element('a', title) as HTMLAnchorElement;
  link.href = `#${id}`;
  if (id === openId) link.setAttribute('aria-current', 'page');
  link.onclick = event => {
    event.preventDefault();
    void show(id);
  };
  return link;
}

/** Shows the open page, the trash, or neither. */
function view(shown?: 'page' | 'trash'): void {
  for (const part of document.querySelectorAll<HTMLElement>('main, aside')) part.hidden = shown !== 'page';
  document.querySelector('section')!.hidden = shown !== 'trash';
}

/** What names other pages: the tree, the pages above the title and the lists to link from. */
async function around(): Promise<void> {
  const id = openId;
  void mentionedIn();
  // A page deleted this moment is in none; its editor tells of it.
  const [pages, above] = await Promise.all([wiki.pages(), id ? wiki.above(id).catch(() => []) : []]);
  if (id !== openId) return;
  at('above').replaceChildren(...above.map(page => element('li', pageLink(page.id, page.title))));
  for (const [id, label] of [['link', 'Link to…'], ['card', 'Page card…']] as const) {
    at(id).replaceChildren(new Option(label, ''), ...pages.map(page => new Option(page.title, page.id)));
  }
  if (id) await tree.show(id, above.map(page => page.id));
  else await tree.refresh();
}

let shows = 0;

/** Opens a page in place of the one shown. One asked for while another loads takes its place. */
async function show(id: string): Promise<void> {
  const turn = ++shows;
  say('');
  try {
    const page = await wiki.sdk.pages.getPage(id);
    if (turn !== shows) return;
    open?.close();
    open = undefined;
    // Only somebody who may edit the page is told whom it mentions.
    const mentions = await wiki.mentions(id);
    const next = await openPage({
      wiki,
      id,
      place: at('body'),
      editable: mentions !== undefined,
      onOpen: other => void show(other),
      onChange: () => {
        if (open?.id !== id) return;
        void comments();
        written();
      },
      onUnread: () => void unread(),
      onGone: () => void (open?.id === id && gone()),
    });
    if (turn !== shows) return next.close();
    open = next;
    at<HTMLInputElement>('title').value = page.title;
    at<HTMLInputElement>('title').readOnly = mentions === undefined;
    for (const part of document.querySelectorAll<HTMLElement>('[data-edits]')) part.hidden = mentions === undefined;
  } catch (error) {
    if (turn !== shows) return;
    // A page that is still open stays, with the words beside it.
    if (!open) leave();
    say(refusal(error));
    return tree.refresh();
  }
  openId = id;
  history.replaceState(null, '', `#${id}`);
  versions = new Versions({ wiki, id, place: at('versions'), onOpen: version => void look(version), say, askName: now => prompt('Name this version', now) });
  sharing = new SharePanel({ wiki, id, place: at('sharing'), onChange: () => void unread(), say });
  lookAway();
  view('page');
  await Promise.all([around(), links(), comments(true), versions.refresh(), sharing.refresh().then(unread)]);
}

/** Closes the open page. */
function leave(): void {
  open?.close();
  open = openId = versions = sharing = tree.current = undefined;
  history.replaceState(null, '', location.pathname + location.search);
  view();
}

/** The open page was deleted, by whoever did. */
function gone(): void {
  leave();
  say('This page was deleted, or is no longer for you. A deleted page is in the trash.');
  void around();
}

async function trash(): Promise<void> {
  shows++;
  leave();
  say('');
  await showTrash({ wiki, place: at('deleted'), onRestored: id => void show(id).then(() => tree.focus(id)), say });
  view('trash');
  await around();
}

async function links(): Promise<void> {
  const from = await wiki.backlinks(openId!);
  at('backlinks').replaceChildren(...from.map(page => element('li', pageLink(page.id, page.title))));
}

/** Shows which people the page mentions may not read it. */
async function unread(): Promise<void> {
  const id = openId;
  const mentions = id ? await wiki.mentions(id) : undefined;
  if (id === openId) sharing?.showUnread(at('unread'), (mentions ?? []).flatMap(one => (one.reads ? [] : [one.id])));
}

async function mentionedIn(): Promise<void> {
  const pages = await wiki.mentionedIn();
  at('mentioned').replaceChildren(...pages.map(page => element('li', pageLink(page.id, page.title))));
}

let writing: ReturnType<typeof setTimeout> | undefined;

/** Reads the versions again once people stop writing for a moment. */
function written(): void {
  clearTimeout(writing);
  writing = setTimeout(() => void versions?.refresh(), 1500);
}

/** Shows the page as a version has it, in place of the editor. */
async function look(version: Version): Promise<void> {
  const id = openId!;
  const { title, body } = await renderVersion(wiki, id, version.number);
  if (id !== openId) return;
  at('version-of').textContent = `${version.name ?? 'The page'} as it was on ${version.at.toLocaleString()}. Written by ${version.by.join(', ')}.`;
  at('version-title').textContent = title;
  // renderRichText escapes every value, so this is the page's own HTML and nothing a person wrote as such.
  at('version-body').innerHTML = body;
  at('restore').onclick = async () => {
    await versions?.restore(version);
    lookAway();
  };
  for (const [part, hidden] of [['version', false], ['title', true], ['tools', true], ['body', true]] as const) at(part).hidden = hidden;
}

/** Shows the page as it is, to write in. */
function lookAway(): void {
  for (const [part, hidden] of [['version', true], ['title', false], ['tools', false], ['body', false]] as const) at(part).hidden = hidden;
}

let threads: readonly { id: number; author: string; body: string; resolved?: unknown }[] = [];

/** Shows the page's threads, with the words one hangs on. The mark of a new one comes with the draft. */
async function comments(read = false): Promise<void> {
  const page = open!;
  const words = new Map<string, { from: number; to: number; text: string }>();
  for (const range of commentRanges(page.editor.state.doc)) if (!words.has(range.thread)) words.set(range.thread, range);
  if (read || [...words.keys()].some(thread => !threads.some(message => String(message.id) === thread))) {
    threads = (await wiki.sdk.page.comments.listMessages(openId!, {})).items;
    if (page !== open) return;
  }
  at('comments').replaceChildren(
    ...threads.flatMap(message => {
      if (message.resolved) return [];
      const range = words.get(String(message.id));
      // Whoever comments through a link comments on the page, not on words of it.
      const quote = range ? element('q', range.text) : '';
      if (range && quote) quote.onclick = () => page.editor.commands.setTextSelection(range);
      const done = element('button', 'Done');
      done.onclick = () => void resolveThread(page, String(message.id));
      const author = personOf(message.author);
      return [element('li', quote, `${author?.name ?? 'Someone with a link'}: ${message.body} `, author && author === person ? done : '')];
    })
  );
}

if (person) at('who').textContent = `You are ${person.name}${person.guest ? ', a guest' : ''}.`;
at('new').onclick = () => void tree.add(null);
at('trash').onclick = () => void trash();
at('add').onclick = () => void tree.add(openId!);
at('copy').onclick = () => void tree.duplicate(openId!, false);
at('copy-all').onclick = () => void tree.duplicate(openId!, true);
at('back').onclick = lookAway;
at('share').onclick = () => {
  const { hidden } = at('sharing');
  at('sharing').hidden = !hidden;
  at('share').setAttribute('aria-expanded', String(hidden));
  if (hidden) at('sharing').querySelector('select')?.focus();
};
at('delete').onclick = () => void tree.remove(openId!);
// What other people did meanwhile.
window.onfocus = () => void (person && tree.refresh());
at<HTMLInputElement>('title').onchange = async event => {
  await wiki.sdk.pages.updatePage(openId!, { title: (event.target as HTMLInputElement).value });
  await around();
};
at<HTMLSelectElement>('link').onchange = event => pick(event, id => linkTo(open!, id));
at<HTMLSelectElement>('card').onchange = event => pick(event, id => addCard(open!, id));
at<HTMLSelectElement>('mention').onchange = event => pick(event, id => mention(open!, id));
at('mention').replaceChildren(new Option('Mention…', ''), ...people.map(one => new Option(one.name, String(parseIdentityUUID(one.id)))));
function pick(event: Event, use: (id: string) => void): void {
  const select = event.target as HTMLSelectElement;
  if (select.value) use(select.value);
  select.value = '';
}
at('comment').onclick = async () => {
  const words = open!.binding.selectedPhrase();
  const body = words && prompt(`Comment on “${words.quote}”`);
  if (body) await commentOn(open!, body).catch(error => say(refusal(error)));
};
at<HTMLFormElement>('search').onsubmit = async event => {
  event.preventDefault();
  const q = String(new FormData(event.target as HTMLFormElement).get('q'));
  const hits = q ? await wiki.search(q) : [];
  at('pages').hidden = q !== '';
  at('hits').replaceChildren(
    ...hits.map(hit => element('li', pageLink(hit.key, hit.title), element('div', ...hit.snippet.map(part => (part.match ? element('mark', part.text) : part.text)))))
  );
};

/** Shows a page to whoever is not signed in: the one their link opens, or a public one by its id. */
async function visit(): Promise<void> {
  const id = opened?.page ?? location.hash.slice(1);
  at('visit').hidden = false;
  if (id) await showVisit(at('visit'), wiki, id, opened?.level);
  else at('visit').textContent = `${at('said').textContent} Open the wiki as ${people.map(one => `?as=${one.name.toLowerCase()}`).join(', ')}.`;
}

if (!person) {
  document.querySelector('nav')!.hidden = true;
  // A link in the page to another one, which is public or is not here for them.
  window.onhashchange = () => {
    if (opened) opened = { ...opened, page: location.hash.slice(1) };
    void visit();
  };
  await visit();
} else if (opened) await show(opened.page);
else if (location.hash) await show(location.hash.slice(1));
else await around();
