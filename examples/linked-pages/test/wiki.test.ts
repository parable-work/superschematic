// The wiki end to end: the generated server over a SQLite file, and two
// people in the web page's own editor, each with the generated SDK.
import './dom.ts';
import { afterAll, beforeAll, expect, test } from 'bun:test';
import { mkdtempSync, rmSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { commentRanges } from '@superschematic/richtext';
import { people } from '../server/people.ts';
import { startWiki, type Wiki as Server } from '../server/server.ts';
import { addCard, commentOn, linkTo, openPage, resolveThread, type OpenPage } from '../web/src/editor.ts';
import { Wiki } from '../web/src/wiki.ts';

// Whether the build derives a page's references and its search text from its
// body (#1348). Until it does, the tests that need it are expected to fail,
// and one that passes fails the run: then set this to true.
const BODY_IS_LINKED_AND_SEARCHED = false;
const testOfDerived = BODY_IS_LINKED_AND_SEARCHED ? test : test.failing;

const folder = mkdtempSync(join(tmpdir(), 'linked-pages-'));
let server: Server;
let ann: Wiki;
let bob: Wiki;

beforeAll(async () => {
  server = await startWiki({ file: join(folder, 'wiki.db'), port: 0 });
  [ann, bob] = people.map(person => new Wiki(server.url, person)) as [Wiki, Wiki];
});
afterAll(async () => {
  await server.stop();
  rmSync(folder, { recursive: true });
});

const paragraph = (text: string) => ({ type: 'paragraph', content: [{ type: 'text', text }] });
const newPage = async (title: string, ...lines: string[]) =>
  (await ann.sdk.pages.createPage({ title, body: { type: 'doc', content: lines.map(paragraph) } as never })).id;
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

testOfDerived('a page lists the pages that link to it', async () => {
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

testOfDerived('a search finds a page by its body', async () => {
  const id = await newPage('Harbour', 'Bring a periscope.');
  await until('the page indexed', async () => (await bob.search('periscope')).length > 0, 2000);
  expect(await bob.search('periscope')).toMatchObject([{ key: id, title: 'Harbour', snippet: [{ text: 'Bring a ' }, { text: 'periscope', match: true }, { text: '.' }] }]);
});
