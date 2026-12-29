// The wiki end to end: the generated server over a SQLite file, and its people
// in the web page's own editor and panels, each with the generated SDK.
import './dom.ts';
import { Database } from 'bun:sqlite';
import { afterAll, beforeAll, expect, test } from 'bun:test';
import { mkdtempSync, rmSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { commentRanges } from '@superschematic/richtext';
import { parseIdentityUUID } from 'superscalar/scalars';
import { people } from '../server/people.ts';
import { startWiki, type Wiki as Server } from '../server/server.ts';
import { addCard, commentOn, linkTo, mention, openPage, resolveThread, type OpenPage } from '../web/src/editor.ts';
import { refusal } from '../web/src/refusals.ts';
import { SharePanel, type Level } from '../web/src/share.ts';
import { showTrash } from '../web/src/trash.ts';
import { PageTree } from '../web/src/tree.ts';
import { Versions, renderVersion } from '../web/src/versions.ts';
import { openLink, showVisit } from '../web/src/visit.ts';
import { Wiki } from '../web/src/wiki.ts';

const folder = mkdtempSync(join(tmpdir(), 'linked-pages-'));
const file = join(folder, 'wiki.db');
let server: Server;
let ann: Wiki;
let bob: Wiki;
/** A guest: somebody from outside. */
let cara: Wiki;

beforeAll(async () => {
  server = await startWiki({ file, port: 0 });
  [ann, bob, cara] = people.map(person => new Wiki(server.url, person)) as [Wiki, Wiki, Wiki];
});
afterAll(async () => {
  await server.stop();
  rmSync(folder, { recursive: true });
});

const paragraph = (text: string) => ({ type: 'paragraph', content: [{ type: 'text', text }] });
/** For everyone who signs in to read and write. A page made with nothing said is its writer's alone. */
const everyones = { audience: 'everyone', audienceEveryone: 'edit' };
const newPage = async (title: string, ...lines: string[]) =>
  (await ann.sdk.pages.createPage({ title, body: { type: 'doc', content: lines.map(paragraph) } as never, ...everyones })).id;
const open = (wiki: Wiki, id: string) => openPage({ wiki, id, place: document.createElement('div') });
const commented = (page: OpenPage) => commentRanges(page.editor.state.doc);
const text = (page: OpenPage) => page.editor.getText({ blockSeparator: '\n' });

async function until(what: string, holds: () => boolean | Promise<boolean>, ms = 5000): Promise<void> {
  for (const end = Date.now() + ms; Date.now() < end; await Bun.sleep(20)) if (await holds()) return;
  throw new Error(`waited ${ms} ms for ${what}`);
}

/** Selects words of the page, or puts the cursor after them. */
function select(page: OpenPage, words: string, where: 'over' | 'after' = 'over'): void {
  let at = -1;
  page.editor.state.doc.descendants((node, pos) => {
    if (at < 0 && node.text?.includes(words)) at = pos + node.text.indexOf(words);
  });
  expect(at).toBeGreaterThan(0);
  page.editor.commands.setTextSelection({ from: where === 'over' ? at : at + words.length, to: at + words.length });
}

test('two people write one page', async () => {
  const id = await newPage('Plan', 'We ship on', 'Nobody has');
  const [anns, bobs] = await Promise.all([open(ann, id), open(bob, id)]);
  select(anns, 'We ship on', 'after');
  select(bobs, 'Nobody has', 'after');
  for (const letter of ' Monday.') anns.editor.commands.insertContent({ type: 'text', text: letter });
  for (const letter of ' tested it.') bobs.editor.commands.insertContent({ type: 'text', text: letter });

  const both = 'We ship on Monday.\nNobody has tested it.';
  await until('both editors reading the same', () => text(anns) === both && text(bobs) === both);
  await until('the row holding it', async () => JSON.stringify((await ann.sdk.pages.getPage(id)).body).includes('tested it.'));
  await until("Bob seeing Ann's cursor", () => {
    anns.editor.commands.focus();
    select(anns, 'Monday', 'over');
    return bobs.binding.people().some(person => person.user.name === 'Ann');
  });
  anns.close();
  bobs.close();
});

test('a link, a mention and a card name another page', async () => {
  const id = await newPage('Launch', 'Read the checklist first.');
  const checklist = await newPage('Checklist', 'Nothing yet.');
  const page = await open(ann, id);
  select(page, 'the checklist');
  linkTo(page, checklist);
  select(page, 'first.', 'after');
  linkTo(page, checklist);
  addCard(page, checklist, 'Everything on it is needed.');
  await until('the server having it all', () => page.session.getState().queuedUpdates === 0);
  page.close();

  const { body } = await bob.sdk.pages.getPage(id);
  expect(body!.content).toMatchObject([
    {
      type: 'paragraph',
      content: [
        { type: 'text', text: 'Read ' },
        { type: 'text', text: 'the checklist', marks: [{ type: 'rowLink', attrs: { table: 'Page', key: checklist } }] },
        { type: 'text', text: ' first.' },
        { type: 'mention', attrs: { table: 'Page', key: checklist } },
      ],
    },
    { type: 'PageCard', attrs: { page: checklist, note: 'Everything on it is needed.' } },
  ]);
});

test('a page lists the pages that link to it', async () => {
  const from = await newPage('Roadmap', 'After ');
  const to = await newPage('Milestones', 'One.');
  const page = await open(ann, from);
  select(page, 'After ', 'after');
  linkTo(page, to);
  await until('the backlink', async () => (await bob.backlinks(to)).length > 0, 2000).finally(() => page.close());
  expect(await bob.backlinks(to)).toEqual([{ id: from, title: 'Roadmap' }]);
});

test('a comment hangs on the words it is about', async () => {
  const id = await newPage('Budget', 'It costs ten thousand in all.');
  const [anns, bobs] = await Promise.all([open(ann, id), open(bob, id)]);
  select(bobs, 'ten thousand');
  const thread = await commentOn(bobs, 'Is that with tax?');
  await until('Ann seeing the mark', () => commented(anns).length > 0);
  expect(commented(anns)).toMatchObject([{ thread, text: 'ten thousand' }]);

  // The words are written on around it, and the comment stays on them.
  select(anns, 'It costs', 'after');
  anns.editor.commands.insertContent({ type: 'text', text: ' about' });
  await until('Bob reading it', () => text(bobs) === 'It costs about ten thousand in all.');
  expect(commented(bobs)).toMatchObject([{ thread, text: 'ten thousand' }]);

  const { items } = await ann.sdk.page.comments.listMessages(id, {});
  expect(items).toMatchObject([{ author: people[1]!.id, body: 'Is that with tax?' }]);
  await resolveThread(bobs, thread!);
  await until('the mark going', () => commented(anns).length === 0 && commented(bobs).length === 0);
  anns.close();
  bobs.close();
});

test('a search finds a page by its title', async () => {
  const id = await newPage('Zanzibar', 'Spices.');
  await until('the page indexed', async () => (await bob.search('zanzibar')).length > 0);
  expect(await bob.search('zanz*')).toMatchObject([{ key: id, title: 'Zanzibar' }]);
});

test('a search finds a page by its body', async () => {
  const id = await newPage('Harbour', 'Bring a periscope.');
  await until('the page indexed', async () => (await bob.search('periscope')).length > 0, 2000);
  expect(await bob.search('periscope')).toMatchObject([{ key: id, title: 'Harbour', snippet: [{ text: 'Bring a ' }, { text: 'periscope', match: true }, { text: '.' }] }]);
});

/** A page with others inside it: { Plan: { Goals: {}, Risks: {} } }. Answers the ids by title. */
interface Outline {
  readonly [title: string]: Outline;
}
async function outline(pages: Outline, parent?: string, ids: Record<string, string> = {}): Promise<Record<string, string>> {
  for (const [title, inside] of Object.entries(pages)) {
    ids[title] = (await ann.sdk.pages.createPage({ title, parentId: parent as never, ...(parent ? {} : everyones) })).id;
    await outline(inside, ids[title], ids);
  }
  return ids;
}
const titles = async (parent: string) => (await bob.pagesIn(parent)).map(page => page.title);
const inTrash = async (title: string) => (await bob.trash()).some(page => page.title === title);

/** The sidebar of a person, with what it said and asked. */
function sidebar(wiki: Wiki, agree = true) {
  const place = document.body.appendChild(document.createElement('ul'));
  const said: string[] = [];
  const opened: string[] = [];
  let gone = 0;
  const say = (words: string) => void (words && said.push(words));
  const ask = (question: string) => (say(question), agree);
  const open = (id: string) => void opened.push(id);
  const tree = new PageTree({ wiki, place, onOpen: open, onAdded: open, onGone: () => void gone++, say, ask });
  const item = (title: string) => [...place.querySelectorAll('li')].find(one => one.getAttribute('aria-label') === title);
  /** The pages inside one as the sidebar shows them. */
  const inside = (title: string) => [...(item(title)?.querySelectorAll(':scope > ul > li') ?? [])].map(one => one.getAttribute('aria-label'));
  const focused = () => document.activeElement?.getAttribute('aria-label');
  const press = (key: string, altKey = false) => document.activeElement!.dispatchEvent(new KeyboardEvent('keydown', { key, altKey, bubbles: true, cancelable: true }));
  return { tree, place, said, opened, item, inside, focused, press, gone: () => gone };
}

test('the sidebar lists the pages inside a page once it is opened', async () => {
  const ids = await outline({ Handbook: { Holidays: { Forms: {} }, Expenses: {} } });
  const { tree, item, inside, focused, press, opened } = sidebar(ann);
  await tree.refresh();
  expect(item('Handbook')!.getAttribute('aria-expanded')).toBe('false');
  expect(item('Holidays')).toBeUndefined();

  tree.focus(ids['Handbook']);
  press('ArrowRight');
  await until('the page opened', () => inside('Handbook').length > 0);
  expect(inside('Handbook')).toEqual(['Holidays', 'Expenses']);
  expect(item('Holidays')!.getAttribute('aria-level')).toBe('2');
  press('ArrowRight');
  press('ArrowDown');
  expect(focused()).toBe('Expenses');
  // Only a page with pages inside can be opened.
  expect(item('Holidays')!.getAttribute('aria-expanded')).toBe('false');
  expect(item('Expenses')!.hasAttribute('aria-expanded')).toBe(false);
  press('ArrowRight');
  expect(focused()).toBe('Expenses');
  press('Enter');
  expect(opened).toEqual([ids['Expenses']!]);
  press('h');
  expect(focused()).not.toBe('Expenses');
  tree.focus(ids['Expenses']);
  press('ArrowLeft');
  expect(focused()).toBe('Handbook');

  // A page opened by a link is shown where it is.
  const above = await ann.above(ids['Forms']!);
  expect(above.map(page => page.title)).toEqual(['Handbook', 'Holidays']);
  await tree.show(ids['Forms']!, above.map(page => page.id));
  expect(inside('Holidays')).toEqual(['Forms']);
  expect(item('Forms')!.getAttribute('aria-current')).toBe('page');
});

test('a page is moved by the keys, and keeps the focus', async () => {
  const ids = await outline({ Kitchen: { Bread: {}, Soup: {}, Salad: {} } });
  const { tree, inside, focused, press, said } = sidebar(ann);
  await tree.show(ids['Kitchen']!, [ids['Kitchen']!]);
  tree.focus(ids['Salad']);
  press('ArrowUp', true);
  await until('Salad above Soup', () => inside('Kitchen').join() === 'Bread,Salad,Soup');
  expect(focused()).toBe('Salad');
  press('ArrowRight', true);
  await until('Salad in Bread', () => inside('Bread').join() === 'Salad');
  expect(focused()).toBe('Salad');
  expect(await titles(ids['Kitchen']!)).toEqual(['Bread', 'Soup']);
  press('ArrowLeft', true);
  await until('Salad out again', () => inside('Kitchen').join() === 'Bread,Salad,Soup');
  tree.focus(ids['Bread']);
  press('ArrowLeft', true);
  await until('Bread at the top', async () => (await ann.pagesIn(null)).some(page => page.title === 'Bread'));
  // It was for whoever Kitchen is for. At the top it is its writer's alone.
  expect((await bob.pagesIn(null)).some(page => page.title === 'Bread')).toBe(false);
  expect(said).toEqual([]);
});

test('a page is dragged before, after and onto another', async () => {
  const ids = await outline({ Garden: { Beans: {}, Peas: {}, Roses: {} } });
  const { tree, item, inside, said } = sidebar(ann);
  await tree.show(ids['Garden']!, [ids['Garden']!]);
  /** Drags a page to a part of another's row, 0 its top edge and 1 its bottom one. */
  const drag = (from: string, to: string, down: number) => {
    const row = item(to)!.querySelector<HTMLElement>('.row')!;
    row.getBoundingClientRect = () => ({ top: 100, height: 20 }) as DOMRect;
    const send = (type: string, target: Element) => target.dispatchEvent(Object.assign(new Event(type, { bubbles: true, cancelable: true }), { clientY: 100 + down * 20 }));
    send('dragstart', item(from)!.querySelector('.row')!);
    send('dragover', row);
    const shown = row.dataset['drop'];
    send('drop', row);
    return shown;
  };
  expect(drag('Roses', 'Beans', 0.1)).toBe('before');
  await until('Roses first', () => inside('Garden').join() === 'Roses,Beans,Peas');
  expect(drag('Roses', 'Peas', 0.9)).toBe('after');
  await until('Roses last', () => inside('Garden').join() === 'Beans,Peas,Roses');
  expect(drag('Peas', 'Beans', 0.5)).toBe('inside');
  await until('Peas in Beans', () => inside('Beans').join() === 'Peas');
  expect(await titles(ids['Beans']!)).toEqual(['Peas']);

  // Onto a page inside it is refused, in words.
  expect(said).toEqual([]);
  drag('Beans', 'Peas', 0.5);
  await until('the refusal', () => said.length > 0);
  expect(said).toEqual(['A page cannot go inside itself, or inside a page that is in it.']);
  expect(inside('Garden')).toEqual(['Beans', 'Roses']);
});

test('two people moving pages at once close no cycle', async () => {
  const ids = await outline({ Chicken: {}, Egg: {} });
  const [chicken, egg] = [ids['Chicken']!, ids['Egg']!];
  for (let round = 0; round < 5; round++) {
    const moves = await Promise.allSettled([ann.sdk.page.tree.moveTo(chicken, { parent: egg }), bob.sdk.page.tree.moveTo(egg, { parent: chicken })]);
    const refused = moves.flatMap(move => (move.status === 'rejected' ? [refusal(move.reason)] : []));
    expect(refused).toEqual(['A page cannot go inside itself, or inside a page that is in it.']);
    const depths = await Promise.all([ann.above(chicken), ann.above(egg)]);
    expect(depths.map(above => above.length).sort()).toEqual([0, 1]);
    for (const id of [chicken, egg]) await ann.sdk.page.tree.moveTo(id, { parent: null });
  }
});

/** The versions panel of a page, and what it asked and said. */
function panel(wiki: Wiki, id: string, names: (string | null)[] = []) {
  const place = document.createElement('ul');
  const said: string[] = [];
  const looked: number[] = [];
  const versions = new Versions({ wiki, id, place, onOpen: version => void looked.push(version.number), say: words => void said.push(words), askName: () => names.shift() ?? null });
  const rows = () => [...place.querySelectorAll('small')].map(row => row.textContent);
  return { versions, place, said, looked, rows };
}
const numbers = async (id: string) => (await ann.versions(id)).items.map(version => version.number);

test('what people write in one sitting is one version', async () => {
  const id = await newPage('Minutes', 'Present:');
  const [anns, bobs] = await Promise.all([open(ann, id), open(bob, id)]);
  select(anns, 'Present:', 'after');
  for (const letter of ' Ann') anns.editor.commands.insertContent({ type: 'text', text: letter });
  await until('Bob reading it', () => text(bobs) === 'Present: Ann');
  select(bobs, 'Ann', 'after');
  for (const letter of ', Bob') bobs.editor.commands.insertContent({ type: 'text', text: letter });
  await until('the row holding it', async () => JSON.stringify((await ann.sdk.pages.getPage(id)).body).includes('Ann, Bob'));
  anns.close();
  bobs.close();

  const { items, next } = await ann.versions(id);
  expect(items.map(version => [version.number, version.by])).toEqual([[1, ['Ann', 'Bob']]]);
  expect(next).toBeNull();
  const { versions, rows } = panel(ann, id);
  await versions.refresh();
  expect(rows()).toEqual(['Ann, Bob']);
});

test('a version is named, looked at and restored', async () => {
  const other = await newPage('Sources', 'Books.');
  const id = await newPage('Essay', 'The first draft.');
  const { versions, place, said, looked } = panel(ann, id, ['  Sent to Bob  ']);
  await versions.refresh();
  place.querySelector<HTMLElement>('[aria-label="Name version 1"]')!.click();
  await until('the name', () => place.textContent!.includes('Sent to Bob'));

  // A named version takes no more changes, so the next one makes another.
  const page = await open(bob, id);
  select(page, 'first draft', 'over');
  page.editor.commands.insertContent({ type: 'text', text: 'second <b>draft</b>' });
  select(page, '</b>.', 'after');
  linkTo(page, other);
  await until('the version', async () => (await numbers(id)).join() === '2,1');
  await versions.refresh();
  place.querySelector<HTMLElement>('[aria-label="Look at version 1"]')!.click();
  expect(looked).toEqual([1]);
  expect(await renderVersion(ann, id, 1)).toEqual({ title: 'Essay', body: '<p>The first draft.</p>' });
  const { body } = await renderVersion(ann, id, 2);
  expect(body).toContain('second &#60;b&#62;draft&#60;/b&#62;.');
  expect(body).toContain(`href="#${other}"`);
  expect(body).toContain('Sources');

  // Bob has the page open, and sees the words come back.
  await versions.restore((await ann.versions(id)).items[1]!);
  await until('the first draft back', () => text(page) === 'The first draft.');
  page.close();
  expect((await ann.versions(id)).items.map(version => [version.number, version.name, version.restoredFrom])).toEqual([[3, undefined, 1], [2, undefined, undefined], [1, 'Sent to Bob', undefined]]);
  await versions.restore((await ann.versions(id)).items[2]!);
  expect(said).toEqual([expect.stringMatching(/^The text is as it was on /), 'The text is already like that.']);
  expect(await numbers(id)).toEqual([3, 2, 1]);
});

test('older versions come a page at a time', async () => {
  const id = await newPage('Log', 'Day 0.');
  for (let day = 1; day <= 31; day++) {
    await ann.sdk.page.revisions.nameRevision(id, { revision: day, name: `Day ${day}` });
    await ann.sdk.pages.updatePage(id, { title: `Log ${day}` });
  }
  const { versions, place, rows } = panel(ann, id);
  await versions.refresh();
  expect(rows()).toHaveLength(30);
  place.querySelector<HTMLElement>('[aria-label="Older versions"]')!.click();
  await until('the rest', () => rows().length === 32);
  expect(place.querySelector('[aria-label="Older versions"]')).toBeNull();
});

test('a page is deleted with those inside it, and restored with them', async () => {
  const ids = await outline({ Trip: { Flights: {}, Hotels: { Booking: {} }, Museums: {} }, Tools: {} });
  await ann.sdk.pages.deletePage(ids['Museums']!);

  const { tree, said, focused, gone, item } = sidebar(ann);
  await tree.show(ids['Booking']!, [ids['Trip']!, ids['Hotels']!]);
  tree.focus(ids['Trip']);
  await tree.remove(ids['Trip']!);
  expect(said).toEqual(['Move “Trip” and 3 pages inside it to the trash? You can restore from the trash for 30 days.', '“Trip” is in the trash.']);
  expect(gone()).toBe(1);
  expect(item('Trip')).toBeUndefined();
  expect(focused()).toBe('Tools');
  // What went along is not listed; what was deleted before is.
  expect((await bob.trash()).slice(0, 2).map(page => [page.title, page.by])).toEqual([['Trip', 'Ann'], ['Museums', 'Ann']]);

  const place = document.createElement('ul');
  const restored: string[] = [];
  const say = (words: string) => void said.push(words);
  const show = () => showTrash({ wiki: ann, place, onRestored: id => void restored.push(id), say });
  const restore = async (title: string) => {
    await show();
    place.querySelector<HTMLElement>(`[aria-label="Restore ${title}"]`)!.click();
    await until(`${title} back`, () => restored.includes(ids[title]!));
  };
  // Museums was in Trip, which is in the trash, so it goes to the top.
  await restore('Museums');
  expect(await ann.above(ids['Museums']!)).toEqual([]);
  await restore('Trip');
  expect(await titles(ids['Trip']!)).toEqual(['Flights', 'Hotels']);
  expect(await titles(ids['Hotels']!)).toEqual(['Booking']);
  expect(await inTrash('Trip')).toBe(false);
});

test('a page deleted earlier stays in the trash', async () => {
  const ids = await outline({ Album: { Summer: {}, Winter: {} } });
  await ann.sdk.pages.deletePage(ids['Summer']!);
  await ann.sdk.pages.deletePage(ids['Album']!);
  await ann.sdk.pages.restorePage(ids['Album']!, {});
  expect(await titles(ids['Album']!)).toEqual(['Winter']);
  expect(await inTrash('Summer')).toBe(true);
  await ann.sdk.pages.restorePage(ids['Summer']!, {});
  expect(await titles(ids['Album']!)).toEqual(['Summer', 'Winter']);
});

test('a page is deleted only when the person agrees', async () => {
  const ids = await outline({ Keepsake: {} });
  const { tree, said, item } = sidebar(ann, false);
  await tree.refresh();
  await tree.remove(ids['Keepsake']!);
  expect(said).toEqual(['Move “Keepsake” to the trash? You can restore from the trash for 30 days.']);
  expect(item('Keepsake')).toBeDefined();
});

test('a person who has a deleted page open is told', async () => {
  const id = await newPage('Fleeting', 'Not for long.');
  let told = 0;
  const page: OpenPage = await openPage({
    wiki: bob,
    id,
    place: document.createElement('div'),
    onGone: () => {
      told++;
      page.close();
    },
  });
  await ann.sdk.pages.deletePage(id);
  await until('Bob told', () => told > 0);
  expect(told).toBe(1);
});

test('the search and the backlinks leave out what is deleted', async () => {
  const to = await newPage('Lighthouse', 'A light.');
  const { Coast: coast } = await outline({ Coast: {} });
  const link = { type: 'text', text: 'the marmalade lamp', marks: [{ type: 'rowLink', attrs: { table: 'Page', key: to } }] };
  await ann.sdk.pages.createPage({ title: 'Walks', parentId: coast as never, body: { type: 'doc', content: [{ type: 'paragraph', content: [link] }] } as never });
  const found = async () => [(await bob.search('marmalade')).map(hit => hit.title), (await bob.backlinks(to)).map(page => page.title)].flat().join();
  await until('the page found', async () => (await found()) === 'Walks,Walks');
  await ann.sdk.pages.deletePage(coast!);
  await until('it left out', async () => (await found()) === '');
  await ann.sdk.pages.restorePage(coast!, {});
  await until('it found again', async () => (await found()) === 'Walks,Walks');
});

test('a link inside what is duplicated names the copy', async () => {
  const { Recipe: recipe, Sauce: sauce } = await outline({ Recipe: { Sauce: {} } });
  const outside = await newPage('Shop', 'Open.');
  const card = (page: string) => ({ type: 'PageCard', attrs: { page } });
  await ann.sdk.pages.createPage({ title: 'Steps', parentId: recipe as never, body: { type: 'doc', content: [card(sauce!), card(outside)] } as never });
  const { tree, opened, said } = sidebar(ann);
  await tree.refresh();
  await tree.duplicate(recipe!, true);
  // A copy at the top is for whoever made it, until they share it.
  expect(await bob.pagesIn(opened[0]!)).toEqual([]);
  const copies = await ann.pagesIn(opened[0]!);
  expect(copies.map(page => page.title)).toEqual(['Sauce', 'Steps']);
  expect(said).toEqual(['Duplicated 3 pages.']);
  const { body } = await ann.sdk.pages.getPage(copies[1]!.id);
  expect(body!.content).toMatchObject([card(copies[0]!.id), card(outside)]);

  await tree.duplicate(recipe!, false);
  expect(await ann.pagesIn(opened[1]!)).toEqual([]);
});

test('the trash is emptied after 30 days', async () => {
  const { Attic: attic } = await outline({ Attic: { Box: {} } });
  const before = Date.now();
  await ann.sdk.pages.deletePage(attic!);
  // The worker empties it when the message of its deadline is due, so the
  // test brings that forward. The versions' own deadlines are 90 days off.
  const db = new Database(file);
  const [due] = db
    .query<{ due_at: string }, [string]>(`SELECT due_at FROM page_deadline_queue WHERE due_at < ? ORDER BY due_at DESC`)
    .all(new Date(before + 31 * 86_400_000).toISOString());
  const days = (new Date(due!.due_at).getTime() - before) / 86_400_000;
  expect(days).toBeCloseTo(30, 2);
  expect(await inTrash('Attic')).toBe(true);
  db.run(`UPDATE page_deadline_queue SET due_at = ? WHERE due_at = ?`, [new Date(before - 1000).toISOString(), due!.due_at]);
  const rows = () => db.query<{ rows: number }, []>(`SELECT count(*) AS rows FROM page WHERE title IN ('Attic', 'Box')`).get()!.rows;
  expect(rows()).toBe(2);
  await until('the pages gone for good', () => rows() === 0);
  expect(await inTrash('Attic')).toBe(false);
  db.close();
});

const [, bobId, caraId] = people.map(person => String(parseIdentityUUID(person.id))) as [string, string, string];
/** A page of Ann's that is for nobody else until it is shared. */
const annsPage = async (title: string, text = 'Words.', parent?: string) =>
  (await ann.sdk.pages.createPage({ title, parentId: parent as never, body: { type: 'doc', content: [paragraph(text)] } as never })).id;
const reads = (wiki: Wiki, id: string) => wiki.sdk.pages.getPage(id).then(() => true, () => false);
/** What the wiki says when it refuses something, by its code. */
const refused = (asked: Promise<unknown>) => asked.then(() => 'done', error => error.code ?? String(error));
const link = async (id: string, level: Level) => (await ann.sdk.pageSharing.create(id, { level: level as never })).token;

/** The Share panel of a page as a person has it. */
async function sharePanel(wiki: Wiki, id: string) {
  const place = document.body.appendChild(document.createElement('div'));
  const said: string[] = [];
  let changes = 0;
  const panel = new SharePanel({ wiki, id, place, onChange: () => void changes++, say: words => void (words && said.push(words)) });
  await panel.refresh();
  const labelled = <T extends HTMLElement>(label: string) => [...place.querySelectorAll<T>('[aria-label]')].find(one => one.getAttribute('aria-label')!.startsWith(label))!;
  const done = async (act: () => void) => {
    const before = changes;
    act();
    await until('the panel to be done', () => changes > before);
  };
  const pick = (label: string, value: string) =>
    done(() => {
      const select = labelled<HTMLSelectElement>(label);
      select.value = value;
      select.dispatchEvent(new Event('change'));
    });
  const press = (label: string) => done(() => labelled(label).click());
  const share = (audience: string) => {
    labelled<HTMLSelectElement>('Who this page is for').value = audience;
    return press('Change who this page is for');
  };
  return { panel, place, said, labelled, pick, press, share };
}

test('a page is its writer\'s alone until they share it', async () => {
  const id = await annsPage('Diary', 'A marzipan secret.');
  const shown = await newPage('Shelf', 'Books.');
  const page = await open(ann, id);
  select(page, 'secret.', 'after');
  linkTo(page, shown);
  await until('the backlink', async () => (await ann.backlinks(shown)).length > 0).finally(() => page.close());
  await until('the page indexed', async () => (await ann.search('marzipan')).length > 0);

  expect(await refused(bob.sdk.pages.getPage(id))).toBe('not_found');
  expect((await bob.pages()).some(one => one.id === id)).toBe(false);
  expect((await bob.pagesIn(null)).some(one => one.id === id)).toBe(false);
  expect(await bob.search('marzipan')).toEqual([]);
  expect(await bob.backlinks(shown)).toEqual([]);

  await ann.sdk.pages.sharePage(id, { audience: 'named', audienceNamed: [bobId] as never });
  expect((await bob.pagesIn(null)).some(one => one.id === id)).toBe(true);
  expect((await bob.search('marzipan')).map(hit => hit.key)).toEqual([id]);
  expect((await bob.backlinks(shown)).map(one => one.id)).toEqual([id]);
  // Bob may read it, and neither write it nor see whom else it is for.
  expect(await bob.sdk.pageLinks.access(id)).toEqual({ level: 'read' as never, shares: false });
  expect(await ann.sdk.pageLinks.access(id)).toEqual({ level: 'edit' as never, shares: true });
  expect(await refused(bob.sdk.pages.updatePage(id, { title: 'Mine' }))).toBe('forbidden');
  expect(await refused(bob.sdk.pages.getAudience(id))).toBe('not_found');
});

test('a page inside a private one is shared by itself', async () => {
  const folder = await annsPage('Salaries');
  const inside = await annsPage('Bands', 'One to five.', folder);
  await ann.sdk.pages.sharePage(inside, { audienceNamed: [bobId] as never });
  expect(await reads(bob, folder)).toBe(false);
  // It stands at the top of Bob's tree, since the page above it is not for Bob.
  expect((await bob.pagesIn(null)).map(one => one.id)).toContain(inside);
  expect((await ann.pagesIn(null)).map(one => one.id)).not.toContain(inside);
  expect(await bob.above(inside)).toEqual([]);
  // Whoever is let into the folder is let into the page.
  await ann.sdk.pages.sharePage(folder, { audienceNamed: [caraId] as never });
  expect(await reads(cara, inside)).toBe(true);
});

test('a link to read opens one page with nobody signed in', async () => {
  const id = await annsPage('Invitation', 'Come at eight.');
  const other = await annsPage('Guest list');
  const token = await link(id, 'read');
  const { wiki, page, level } = await openLink(server.url, token);
  expect([page, level]).toEqual([id, 'read']);
  expect((await wiki.sdk.pages.listPages()).items.filter(one => one.id === id || one.id === other).map(one => one.id)).toEqual([id]);
  expect(await reads(wiki, other)).toBe(false);

  const place = document.createElement('div');
  await showVisit(place, wiki, id, level);
  expect(place.querySelector('h1')!.textContent).toBe('Invitation');
  expect(place.textContent).toContain('Come at eight.');
  expect(place.querySelector('form')).toBeNull();
  expect(await refused(wiki.sdk.page.comments.post(id, { body: 'Hello' }))).toBe('forbidden');
  for (const asked of [wiki.sdk.pages.updatePage(id, { title: 'Mine' }), wiki.sdk.pages.getAudience(id), wiki.sdk.pageSharing.list(id), wiki.sdk.pages.listDeletedPages()]) {
    expect(await refused(asked)).toBe('unauthorized');
  }
  await showVisit(place, wiki, other, level);
  expect(place.textContent).toBe('That page is gone, or is not for you. Someone may have deleted it or taken it back.');
});

test('a link to comment lets whoever has it comment', async () => {
  const id = await annsPage('Draft', 'What do you think?');
  const { wiki, level } = await openLink(server.url, await link(id, 'comment'));
  const place = document.createElement('div');
  await showVisit(place, wiki, id, level);
  place.querySelector('input')!.value = 'I like it.';
  place.querySelector('form')!.dispatchEvent(new Event('submit', { cancelable: true }));
  await until('the comment', () => place.querySelector('li') !== null);
  expect(place.querySelector('li')!.textContent).toBe('Someone with a link: I like it.');
  expect((await ann.sdk.page.comments.listMessages(id, {})).items.map(message => message.body)).toEqual(['I like it.']);
});

test('a link to edit asks for a sign-in, and is accepted once', async () => {
  const id = await annsPage('Agenda', 'First,');
  const token = await link(id, 'edit');
  expect(await refused(openLink(server.url, token))).toBe('sign_in_required');
  expect(await reads(bob, id)).toBe(false);
  expect(await openLink(server.url, token, people[1])).toMatchObject({ page: id, level: 'edit' });
  const page = await open(bob, id);
  select(page, 'First,', 'after');
  page.editor.commands.insertContent({ type: 'text', text: ' coffee.' });
  await until('the row holding it', async () => JSON.stringify((await ann.sdk.pages.getPage(id)).body).includes('coffee.'));
  page.close();
  // Bob is on the page's own list now, so the link's end takes nothing from Bob.
  const [made] = await ann.sdk.pageSharing.list(id);
  await ann.sdk.pageSharing.revoke(id, made!.id);
  expect(await reads(bob, id)).toBe(true);
  expect(await refused(openLink(server.url, token, people[2]))).toBe('link_ended');
});

test('a guest sees the pages that name them, and none that is for everyone', async () => {
  const id = await newPage('All hands', 'On Friday.');
  expect(await reads(bob, id)).toBe(true);
  expect(await reads(cara, id)).toBe(false);
  await ann.sdk.pages.sharePage(id, { audienceNamed: [caraId] as never });
  expect(await reads(cara, id)).toBe(true);
  expect((await cara.pages()).map(one => one.id)).toContain(id);
  expect(await refused(cara.sdk.pages.updatePage(id, { title: 'Mine' }))).toBe('forbidden');
});

test('a public page opens for nobody signed in', async () => {
  const id = await annsPage('Opening hours', 'Nine to five.');
  const nobody = new Wiki(server.url);
  expect(await refused(nobody.sdk.site.readPage(id as never))).toBe('not_found');
  await ann.sdk.pages.sharePage(id, { audience: 'public' });
  const place = document.createElement('div');
  await showVisit(place, nobody, id);
  expect(place.textContent).toBe('Opening hoursNine to five.');
  expect(await reads(cara, id)).toBe(true);
  // Everything else still asks who it is.
  expect(await refused(nobody.sdk.pages.getPage(id))).toBe('unauthorized');
});

test('the writer hears that a person they mention cannot read the page', async () => {
  const id = await annsPage('Handover', 'Ask');
  await ann.sdk.pages.sharePage(id, { audienceNamed: [bobId] as never });
  let told = 0;
  const page = await openPage({ wiki: ann, id, place: document.createElement('div'), onUnread: () => void told++ });
  select(page, 'Ask', 'after');
  mention(page, bobId);
  mention(page, caraId);
  await until('Ann told', () => told > 0);
  page.close();
  expect((await ann.mentions(id))!.filter(one => !one.reads).map(one => one.id)).toEqual([caraId]);
  // Whoever may not edit the page is not told whom it mentions.
  expect(await bob.mentions(id)).toBeUndefined();

  await until("Bob's notice", async () => (await bob.mentionedIn()).length > 0);
  expect(await bob.mentionedIn()).toEqual([{ id, title: 'Handover' }]);
  expect(await cara.mentionedIn()).toEqual([]);

  // Ann shares it from where the page said so.
  const { panel } = await sharePanel(ann, id);
  const place = document.createElement('ul');
  panel.showUnread(place, [caraId]);
  expect(place.textContent).toBe('Cara cannot read this page. Let Cara read it');
  place.querySelector('button')!.click();
  await until('Cara reading it', () => reads(cara, id));
  expect((await ann.mentions(id))!.every(one => one.reads)).toBe(true);
});

test('the panel shares a page', async () => {
  const id = await annsPage('Party');
  const { place, said, labelled, pick, press, share } = await sharePanel(ann, id);
  const audience = () => labelled<HTMLSelectElement>('Who this page is for');
  expect(audience().value).toBe('named');
  // A page at the top is in no other whose people it could be for.
  expect([...audience().querySelectorAll('option')].map(option => option.value)).toEqual(['private', 'named', 'read', 'comment', 'edit', 'public']);

  await pick('What Bob may do', 'comment');
  expect(labelled<HTMLSelectElement>('What Bob may do').value).toBe('comment');
  expect(await reads(bob, id)).toBe(true);
  await pick('What Bob may do', '');
  expect(await reads(bob, id)).toBe(false);
  await share('edit');
  await bob.sdk.pages.updatePage(id, { title: 'Garden party' });

  // The link is shown once, with its token where a browser sends it to no server.
  await press('Make a link');
  const [address, token] = labelled<HTMLInputElement>('The new link').value.split('#link=');
  expect(address).toBe(`${server.url}/`);
  expect((await openLink(server.url, token!)).page).toBe(id);
  await press('End the link');
  expect(place.querySelector('#made')).toBeNull();
  expect(labelled('End the link')).toBeUndefined();
  expect(await refused(openLink(server.url, token!))).toBe('link_ended');
  expect(said).toEqual([]);
});

test('a page made private is closed to its people and its links', async () => {
  const id = await annsPage('Surprise');
  const { place, labelled, pick, press, share } = await sharePanel(ann, id);
  await pick('What Bob may do', 'edit');
  await press('Make a link');
  const token = labelled<HTMLInputElement>('The new link').value.split('#link=')[1]!;
  await share('private');
  expect(await reads(bob, id)).toBe(false);
  expect(await refused(openLink(server.url, token))).toBe('link_ended');
  expect(labelled('End the link')).toBeUndefined();
  // Naming Cara opens the page to her, and brings nobody back.
  await pick('What Cara may do', 'read');
  expect([await reads(cara, id), await reads(bob, id)]).toEqual([true, false]);
  expect(await refused(openLink(server.url, token))).toBe('link_ended');
  expect(place.querySelector<HTMLSelectElement>('select')!.value).toBe('named');
});

test('only its writer shares a page', async () => {
  const id = await newPage('Rota', 'Bob, then Ann.');
  const { panel, place } = await sharePanel(bob, id);
  expect(place.textContent).toBe('Only the person who made this page can share it.');
  const unread = document.createElement('ul');
  panel.showUnread(unread, [caraId]);
  expect(unread.textContent).toBe('Cara cannot read this page. Ask its writer to share it.');
});
