// The wiki's page: the list of pages, the one that is open with its editor,
// the pages that link to it and the comments on its words. ?as=bob is Bob.
import '@superschematic/richtext/style.css';
import 'prosemirror-view/style/prosemirror.css';
import { commentRanges } from '@superschematic/richtext';
import { people } from '../../server/people.ts';
import { addCard, commentOn, linkTo, openPage, resolveThread, type OpenPage } from './editor.ts';
import { Wiki } from './wiki.ts';

const person = people.find(one => one.name.toLowerCase() === new URLSearchParams(location.search).get('as')) ?? people[0]!;
const wiki = new Wiki(location.origin, person);
const at = <T extends HTMLElement>(id: string) => document.getElementById(id) as T;

let open: OpenPage | undefined;
let openId: string | undefined;

/** An element with its text and children, none of it read as HTML. */
function element(tag: string, ...children: (Node | string)[]): HTMLElement {
  const made = document.createElement(tag);
  made.append(...children);
  return made;
}

function pageLink(id: string, title: string): HTMLElement {
  const link = element('a', title);
  link.setAttribute('role', 'link');
  if (id === openId) link.setAttribute('aria-current', 'page');
  link.onclick = () => void show(id);
  return link;
}

async function list(): Promise<void> {
  const pages = await wiki.pages();
  at('pages').replaceChildren(...pages.map(page => element('li', pageLink(page.id, page.title))));
  for (const [id, label] of [['link', 'Link to…'], ['card', 'Page card…']] as const) {
    at(id).replaceChildren(new Option(label, ''), ...pages.map(page => new Option(page.title, page.id)));
  }
}

let shows = 0;

/** Opens a page in place of the one shown. One asked for while another loads takes its place. */
async function show(id: string): Promise<void> {
  const turn = ++shows;
  const page = await wiki.sdk.pages.getPage(id);
  if (turn !== shows) return;
  open?.close();
  const next = await openPage({ wiki, id, place: at('body'), onOpen: other => void show(other), onChange: () => void (open?.id === id && comments()) });
  if (turn !== shows) return next.close();
  open = next;
  openId = id;
  history.replaceState(null, '', `#${id}`);
  at<HTMLInputElement>('title').value = page.title;
  for (const part of document.querySelectorAll<HTMLElement>('main, aside')) part.hidden = false;
  await Promise.all([list(), links(), comments(true)]);
}

async function links(): Promise<void> {
  const from = await wiki.backlinks(openId!);
  at('backlinks').replaceChildren(...from.map(page => element('li', pageLink(page.id, page.title))));
}

let threads: readonly { id: number; author: string; body: string; resolved?: unknown }[] = [];

/** Shows each thread that hangs on words of the page. The mark of a new one comes with the draft. */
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
      const range = words.get(String(message.id));
      if (!range) return [];
      const quote = element('q', range.text);
      quote.onclick = () => page.editor.commands.setTextSelection(range);
      const done = element('button', 'Done');
      done.onclick = () => void resolveThread(page, String(message.id));
      const author = people.find(one => one.id === message.author)?.name ?? 'Someone';
      return [element('li', quote, `${author}: ${message.body} `, message.author === person.id ? done : '')];
    })
  );
}

at('who').textContent = `You are ${person.name}.`;
at('new').onclick = async () => {
  const { id } = await wiki.sdk.pages.createPage({ title: 'New page' });
  await show(id);
};
at<HTMLInputElement>('title').onchange = async event => {
  await wiki.sdk.pages.updatePage(openId!, { title: (event.target as HTMLInputElement).value });
  await list();
};
at<HTMLSelectElement>('link').onchange = event => pick(event, id => linkTo(open!, id));
at<HTMLSelectElement>('card').onchange = event => pick(event, id => addCard(open!, id));
function pick(event: Event, use: (id: string) => void): void {
  const select = event.target as HTMLSelectElement;
  if (select.value) use(select.value);
  select.value = '';
}
at('comment').onclick = async () => {
  const words = open!.binding.selectedPhrase();
  const body = words && prompt(`Comment on “${words.quote}”`);
  if (body) await commentOn(open!, body);
};
at<HTMLFormElement>('search').onsubmit = async event => {
  event.preventDefault();
  const q = String(new FormData(event.target as HTMLFormElement).get('q'));
  if (!q) return list();
  const hits = await wiki.search(q);
  at('pages').replaceChildren(
    ...hits.map(hit => element('li', pageLink(hit.key, hit.title), element('div', ...hit.snippet.map(part => (part.match ? element('mark', part.text) : part.text)))))
  );
};

await list();
if (location.hash) await show(location.hash.slice(1));
