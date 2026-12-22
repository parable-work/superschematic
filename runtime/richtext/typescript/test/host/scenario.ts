// The editor against a generated server (#1348): what the servers of
// fixture-rich-host-api, in every language and on each dialect, are held to.
// internal/generator's TestRichHost tests start one and run this with Bun.
//
//   RICH_HOST_BASE  the server's address
//   RICH_HOST_SDK   the generated SDK's index.ts
//
// The server takes any bearer token as the caller's id. Its database refuses
// a body that holds the word "forbidden", with a check the schema knows
// nothing of.
import assert from 'node:assert/strict';
import { undo } from 'prosemirror-history';
import { LoroDoc } from 'loro-crdt';
import { EditorState, TextSelection } from 'prosemirror-state';

import { bindRichText, commentRanges, type RichTextBinding } from '../../dist/index.js';
import { HeadlessView, outline, plain } from '../lib.js';

const base = process.env['RICH_HOST_BASE']!;
const api = await import(process.env['RICH_HOST_SDK']!);

const ADA = '11111111-1111-4111-8111-111111111111'; // wrote the page
const ED = '22222222-2222-4222-8222-222222222222'; // may edit
const CAM = '33333333-3333-4333-8333-333333333333'; // may comment
const RAE = '44444444-4444-4444-8444-444444444444'; // may read
const SAM = '55555555-5555-4555-8555-555555555555'; // may not see it

const sdkOf = (token: string) => new api.FixtureRichHostApiSDK({ baseUrl: base, auth: { token } });
const sdk = { ada: sdkOf(ADA), ed: sdkOf(ED), cam: sdkOf(CAM), rae: sdkOf(RAE), sam: sdkOf(SAM) };
const draft = (who: keyof typeof sdk) => sdk[who].hostPage.collaborative;

let pages = 0;
const paragraph = (value: string) => ({ type: 'paragraph', content: [{ type: 'text', text: value }] });
const newPage = (title: string, ...lines: string[]) =>
  sdk.ada.hostPages.createHostPage({
    title: `${title} ${++pages}`,
    ...(lines.length ? { body: { type: 'doc', content: lines.map(paragraph) } } : {}),
    audience: 'named',
    audienceNamed: [RAE],
    audienceComment: [CAM],
    audienceEdit: [ED],
  });
const lines = (document: any): string[] =>
  (document?.content ?? []).map((node: any) => (node.content ?? []).map((child: any) => child.text ?? '').join(''));
const row = async (id: string) => sdk.ada.hostPages.getHostPage(id);

async function until(what: string, holds: () => boolean | Promise<boolean>): Promise<void> {
  for (const end = Date.now() + 10_000; Date.now() < end; ) {
    if (await holds()) return;
    await new Promise(resolve => setTimeout(resolve, 20));
  }
  assert.fail(`${what} did not happen in ten seconds`);
}

/** The call is refused with the status, and says each of the words. */
async function refused(status: number, call: Promise<unknown>, ...words: string[]): Promise<void> {
  const error: any = await call.then(
    value => assert.fail(`was answered ${JSON.stringify(value)}, not refused with ${status}`),
    (reason: unknown) => reason,
  );
  const said = JSON.stringify(error.response ?? error.message);
  assert.equal(error.statusCode, status, `${error.message} ${said}`);
  for (const word of words) assert.ok(said.includes(word), `the refusal has no ${word}: ${said}`);
}

/** A person with the page open: a session of the SDK and an editor on it. */
class Writer {
  binding!: RichTextBinding;
  view!: HeadlessView;
  resets: string[] = [];
  /** Signals of these names are lost on their way to this person. */
  lose = (_signal: { name: string; data: any }): boolean => false;
  readonly session: any;

  constructor(who: keyof typeof sdk, id: string) {
    const transport = api.bindCollaborativeRow(draft(who), id);
    this.session = api.createCollaborativeSession(
      {
        ...transport,
        subscribeDraft: (options: any) =>
          transport.subscribeDraft({ ...options, onSignal: (signal: any) => (this.lose(signal) ? undefined : options.onSignal(signal)) }),
      },
      {
        createDoc: () => new LoroDoc(),
        onPresence: (event: any) => this.binding?.receivePresence(event),
        onReset: ({ reason, doc }: any) => {
          this.resets.push(reason);
          this.binding.rebind(doc);
        },
      },
    );
  }

  async open(): Promise<this> {
    await this.session.connect();
    this.binding = bindRichText({ doc: this.session.doc, field: 'body', user: { name: 'someone' }, sendPresence: state => this.session.sendPresence(state) });
    this.view = new HeadlessView(EditorState.create({ doc: this.binding.document(), plugins: this.binding.plugins() }));
    return this;
  }

  get text(): string {
    return plain(this.view.state.doc);
  }

  /** Types at the end of the line that holds the text. */
  type(value: string, after: string): void {
    let at = -1;
    this.view.state.doc.descendants((node, pos) => {
      if (node.isText && node.text!.includes(after)) at = pos + node.text!.indexOf(after) + after.length;
    });
    assert.ok(at >= 0, `${after} is not in ${this.text}`);
    this.view.dispatch(this.view.state.tr.setSelection(TextSelection.create(this.view.state.doc, at)));
    for (const char of value) this.view.dispatch(this.view.state.tr.insertText(char));
  }

  sent = () => until('the last edit reaching the server', () => this.session.getState().queuedUpdates === 0);

  close(): void {
    this.view.destroy();
    this.binding.destroy();
    this.session.disconnect();
  }
}

/** The signals of a page's draft, as a reader of it hears them. */
async function listen(who: keyof typeof sdk, id: string) {
  const heard: { name: string; data: any }[] = [];
  const controller = new AbortController();
  const stream = draft(who).subscribeDraft(id, { signal: controller.signal, onSignal: (signal: any) => void (signal.ephemeral || heard.push({ name: signal.name, data: signal.data })) });
  let frames = 0;
  void (async () => {
    try {
      for await (const _ of stream) frames++;
    } catch (error) {
      if (!controller.signal.aborted) throw error;
    }
  })();
  await until('the stream opening', () => frames > 0);
  return {
    heard,
    take: async (...names: string[]) => {
      await until(`the signals ${names} (heard ${heard.map(signal => signal.name)})`, () => heard.length >= names.length);
      const taken = heard.splice(0, names.length);
      assert.deepEqual(taken.map(signal => signal.name), names);
      return taken.map(signal => signal.data);
    },
    close: () => controller.abort(),
  };
}

const cases: Record<string, () => Promise<void>> = {
  async 'two people type on one page'() {
    const page = await newPage('Typing', 'one', 'two');
    const [ada, ed] = [await new Writer('ada', page.id).open(), await new Writer('ed', page.id).open()];
    assert.equal(ada.text, 'one\ntwo');
    ada.type(' and a half', 'one');
    ed.type(' and more', 'two');
    await until('both pages reading the same', () => ada.text === 'one and a half\ntwo and more' && ed.text === ada.text);
    await ada.sent();
    await ed.sent();
    assert.deepEqual(lines((await row(page.id)).body), ['one and a half', 'two and more']);
    // Both blocks were there before, and keep the ids the page was made with.
    assert.equal(outline(ada.view.state.doc, true), outline(ed.view.state.doc, true));
    ada.close();
    ed.close();
  },

  async 'a page made with no body is written in'() {
    const page = await newPage('Empty');
    assert.equal(page.body ?? null, null);
    const read = await draft('ada').readDocument(page.id, { field: 'body' });
    assert.equal(read.document ?? null, null);
    // A Go server leaves out an optional text that is empty, whatever the operation.
    assert.equal((await draft('ada').readDocument(page.id, { field: 'body', format: 'markdown' })).markdown ?? '', '');
    const ada = await new Writer('ada', page.id).open();
    for (const char of 'first') ada.view.dispatch(ada.view.state.tr.insertText(char));
    await ada.sent();
    assert.deepEqual(lines((await row(page.id)).body), ['first']);
    ada.close();
  },

  async 'readDocument and editDocument, in JSON and Markdown, while the page is open'() {
    const page = await newPage('Agent', 'one', 'two');
    const open = await new Writer('ada', page.id).open();
    const read = await draft('ed').readDocument(page.id, { field: 'body' });
    assert.deepEqual(lines(read.document), ['one', 'two']);
    const [one, two] = read.document.content.map((node: any) => node.attrs.id);
    assert.ok(one && two && one !== two);

    const edited = await draft('ed').editDocument(page.id, {
      field: 'body',
      expectedSeq: read.draftSeq,
      edits: [
        { after: one, insert: { type: 'HostInvoiceCard', attrs: { invoice: 'i1' } } },
        { in: two, replaceText: 'two', with: 'second' },
      ],
    });
    assert.deepEqual([edited.changed, edited.committed, edited.pending, edited.blocks.length], [true, true, false, 1]);
    await until('the open page showing the edit', () => open.text.includes('second'));
    assert.deepEqual(
      (await row(page.id)).body.content.map((node: any) => node.type),
      ['paragraph', 'HostInvoiceCard', 'paragraph'],
    );

    const markdown = await draft('rae').readDocument(page.id, { field: 'body', format: 'markdown', ids: true });
    assert.match(markdown.markdown, /second/);
    assert.ok(markdown.markdown.includes(two), markdown.markdown);
    assert.equal(markdown.document ?? null, null);
    await draft('ed').editDocument(page.id, { field: 'body', format: 'markdown', edits: [{ at: 'end', insert: '## Next\n\n- a\n- **b**' }] });
    await until('the open page showing the Markdown', () => open.text.endsWith('Next\na\nb'));
    // What the caller wrote with a stale seq is refused, and so is a document the field may not hold.
    await refused(409, draft('ed').editDocument(page.id, { field: 'body', expectedSeq: read.draftSeq, edits: [{ delete: one }] }), 'seq_mismatch');
    await refused(409, draft('ed').editDocument(page.id, { field: 'body', edits: [{ at: 'end', insert: { type: 'nope' } }] }), 'invalid_content');
    open.type('!', 'second');
    await open.sent();
    assert.match(JSON.stringify((await row(page.id)).body), /second!/);
    open.close();
  },

  async 'a caller who may comment and not edit'() {
    const page = await newPage('Comment', 'a phrase to discuss');
    const open = await new Writer('ada', page.id).open();
    const signals = await listen('rae', page.id);
    const cam = await new Writer('cam', page.id).open();
    cam.view.dispatch(cam.view.state.tr.setSelection(TextSelection.create(cam.view.state.doc, 3, 9)));
    const phrase = cam.binding.selectedPhrase()!;
    assert.equal(phrase.quote, 'phrase');
    const marked = await draft('cam').annotate(page.id, { field: 'body', thread: 't1', ...phrase });
    assert.deepEqual([marked.changed, marked.committed], [true, true]);
    await signals.take('draftUpdate', 'draftCommitted');
    for (const person of [open, cam]) {
      await until('the open page showing the comment', () => commentRanges(person.view.state.doc).length === 1);
      assert.deepEqual(
        commentRanges(person.view.state.doc).map(({ thread, text }) => [thread, text]),
        [['t1', 'phrase']],
      );
    }
    assert.match(JSON.stringify((await row(page.id)).body), /"thread":"t1"/);

    await refused(409, draft('cam').annotate(page.id, { field: 'body', thread: 't2', ...phrase, quote: 'other' }), 'quote_changed');
    await refused(403, draft('cam').editDocument(page.id, { field: 'body', edits: [{ at: 'end', insert: paragraph('no') }] }));
    await refused(403, draft('cam').discardDraft(page.id));
    await refused(403, draft('rae').annotate(page.id, { field: 'body', thread: 't3', ...phrase }));
    await refused(404, draft('sam').readDocument(page.id, { field: 'body' }));
    await refused(404, draft('sam').annotate(page.id, { field: 'body', thread: 't3', ...phrase }));

    // What the commenter types all the same is refused, and leaves the editor.
    cam.type(' mine', 'discuss');
    await until('the refused edit leaving the page', () => cam.resets.includes('forbidden') && cam.text === 'a phrase to discuss');
    assert.equal(open.text, 'a phrase to discuss');

    const removed = await draft('cam').removeAnnotation(page.id, { field: 'body', thread: 't1' });
    assert.equal(removed.changed, true);
    await until('the comment leaving the page', () => commentRanges(open.view.state.doc).length === 0);
    signals.close();
    open.close();
    cam.close();
  },

  async 'a page that lost a signal reads what it missed'() {
    const page = await newPage('Lost', 'one', 'two');
    const [ada, ed] = [await new Writer('ada', page.id).open(), await new Writer('ed', page.id).open()];
    let lost = 0;
    ed.lose = signal => signal.name === 'draftUpdate' && lost++ === 0;
    ada.type('123', 'one');
    await ada.sent();
    await until('the page that lost it catching up', () => ed.text === 'one123\ntwo');
    assert.ok(lost >= 1);
    // The same when nothing that follows builds on what was lost.
    lost = 0;
    ada.type('4', 'one123');
    await ada.sent();
    ed.type('!', 'two');
    await until('both pages reading the same', () => ed.text === 'one1234\ntwo!' && ada.text === ed.text);
    ada.close();
    ed.close();
  },

  async 'an ordinary update reaches the people who have the page open'() {
    const page = await newPage('Update', 'one', 'two', 'three');
    const open = await new Writer('ed', page.id).open();
    const before = (await draft('ada').readDocument(page.id, { field: 'body' })).document;
    const next = { type: 'doc', content: [before.content[0], paragraph('between'), before.content[1], before.content[2]] };
    const updated = await sdk.ada.hostPages.updateHostPage(page.id, { title: `Renamed ${++pages}`, body: next });
    assert.deepEqual(lines(updated.body), ['one', 'between', 'two', 'three']);
    await until('the open page showing the update', () => open.text === 'one\nbetween\ntwo\nthree');
    assert.equal(open.session.doc.getText('title').toString(), updated.title);
    const after = (await draft('ada').readDocument(page.id, { field: 'body' })).document;
    assert.deepEqual([after.content[0].attrs.id, after.content[2].attrs.id], [before.content[0].attrs.id, before.content[1].attrs.id]);
    open.type('!', 'three');
    await open.sent();
    assert.deepEqual(lines((await row(page.id)).body), ['one', 'between', 'two', 'three!']);
    open.close();
  },

  async 'a document the field may not hold is refused'() {
    const page = await newPage('Refused', 'fine');
    const bad = { type: 'doc', content: [{ type: 'heading', attrs: { level: 9 } }, { type: 'nope' }] };
    // The SDK refuses it before it sends it, and the server when it is sent.
    await assert.rejects(sdk.ada.hostPages.updateHostPage(page.id, { body: bad }), /Validation failed/);
    await refused(400, send('POST', '/api/host-pages', ADA, { title: 'Bad', body: bad, audience: 'private' }), '/content/0/attrs/level: bad_attr', '/content/1: unknown_type');
    await refused(400, send('PATCH', `/api/host-pages/${page.id}`, ADA, { body: bad }), '/content/0/attrs/level: bad_attr');
    assert.deepEqual(lines((await row(page.id)).body), ['fine']);
    // A caller can not reach the host's own parameters.
    await refused(400, send('POST', `/api/host-page/${page.id}/collaborative/edit-document`, ED, {
      field: 'body',
      edits: [{ at: 'end', insert: paragraph('x') }],
      _deferCommitReason: { code: 'mine', message: 'mine' },
    }));
  },

  async 'an edit the database refuses to commit stays in the draft'() {
    const page = await newPage('Held', 'fine', 'words');
    const signals = await listen('rae', page.id);
    const edited = await draft('ed').editDocument(page.id, { field: 'body', edits: [{ at: 'end', insert: paragraph('forbidden') }] });
    assert.deepEqual([edited.changed, edited.committed, edited.pending], [true, false, true]);
    assert.deepEqual(edited.pendingReasons.map((reason: any) => reason.code), ['db_constraint']);
    const [update] = await signals.take('draftUpdate');
    assert.deepEqual([update.pending, update.committed], [true, false]);
    assert.deepEqual(lines((await row(page.id)).body), ['fine', 'words']);
    const read = await draft('ada').readDocument(page.id, { field: 'body' });
    assert.deepEqual([lines(read.document), read.pending], [['fine', 'words', 'forbidden'], true]);
    // An explicit commit says so too.
    await refused(422, draft('ed').commit(page.id, {}), 'invalid_draft', 'db_constraint');
    // Once the word is gone the draft commits.
    const mended = await draft('ed').editDocument(page.id, { field: 'body', edits: [{ replaceText: 'forbidden', with: 'allowed' }] });
    assert.deepEqual([mended.committed, mended.pending, mended.pendingReasons], [true, false, []]);
    assert.deepEqual(lines((await row(page.id)).body), ['fine', 'words', 'allowed']);

    const [first] = read.document.content;
    const marked = await draft('cam').annotate(page.id, {
      field: 'body', thread: 'forbidden', quote: 'fine', from: { block: first.attrs.id, offset: 0 }, to: { block: first.attrs.id, offset: 4 },
    });
    assert.deepEqual([marked.changed, marked.committed, marked.pending, marked.pendingReasons[0]?.code], [true, false, true, 'db_constraint']);
    assert.doesNotMatch(JSON.stringify((await row(page.id)).body), /forbidden/);
    signals.close();
  },

  async 'what a person types stays when the database refuses it'() {
    const taken = await newPage('Taken', 'x');
    const page = await newPage('Free', 'text');
    const open = await new Writer('ed', page.id).open();
    const other = await new Writer('ada', page.id).open();
    const title = open.session.doc.getText('title');
    title.update(taken.title);
    open.session.doc.commit();
    await open.sent();
    assert.deepEqual([open.session.getState().pending, open.session.getState().pendingReasons[0]?.code], [true, 'db_constraint']);
    open.type(' typed', 'text');
    await open.sent();
    await until('the other page showing it', () => other.text === 'text typed' && other.session.doc.getText('title').toString() === taken.title);
    assert.deepEqual(open.resets, []);
    assert.deepEqual([(await row(page.id)).title, lines((await row(page.id)).body)], [page.title, ['text']]);
    title.update(`${taken.title} too`);
    open.session.doc.commit();
    await open.sent();
    assert.equal(open.session.getState().pending, false);
    assert.deepEqual([(await row(page.id)).title, lines((await row(page.id)).body)], [`${taken.title} too`, ['text typed']]);
    open.close();
    other.close();
  },

  async 'a discarded draft goes back to the row, on every page open'() {
    const page = await newPage('Discard', 'kept');
    const open = await new Writer('ada', page.id).open();
    const signals = await listen('rae', page.id);
    await draft('ed').editDocument(page.id, { field: 'body', edits: [{ at: 'end', insert: paragraph('forbidden') }] });
    await until('the open page showing the draft', () => open.text === 'kept\nforbidden');
    await draft('ed').discardDraft(page.id);
    await signals.take('draftUpdate', 'draftDiscarded');
    await until('the open page starting over', () => open.resets.length > 0);
    assert.deepEqual([open.text, ...open.resets], ['kept', 'draft_discarded']);
    open.type(' and edited', 'kept');
    await open.sent();
    assert.deepEqual(lines((await row(page.id)).body), ['kept and edited']);
    await signals.take('draftUpdate', 'draftCommitted');
    signals.close();
    open.close();
  },

  async 'undo of a deletion the server has since purged'() {
    const page = await newPage('Purged', 'gone', 'count 0');
    const [ada, ed] = [await new Writer('ada', page.id).open(), await new Writer('ed', page.id).open()];
    const block = ada.view.state.doc.child(0);
    ada.view.dispatch(ada.view.state.tr.delete(0, block.nodeSize));
    await ada.sent();
    // The history is cut every hundred commits, and a cut deletes the blocks
    // that had left before the one before it. The last edit here is the
    // two hundredth commit, so nothing after the purge tells of it.
    for (let i = 1; i <= 199; i++) {
      await draft('ed').editDocument(page.id, { field: 'body', edits: [{ replaceText: `count ${i - 1}`, with: `count ${i}` }] });
    }
    const server = new LoroDoc();
    server.import(api.decodeBase64((await draft('ada').readDraft(page.id, { includeSnapshot: true })).snapshot));
    const kept = (doc: LoroDoc) => doc.getTree('body').getNodes({ withDeleted: false }).length;
    assert.equal(kept(server), 1);
    await until('the open pages letting go of the block', () => [ada, ed].every(one => one.text === 'count 199' && kept(one.session.doc) === 1));
    assert.ok(undo(ada.view.state, tr => ada.view.dispatch(tr)));
    assert.equal(ada.text, 'gone\ncount 199');
    assert.notEqual(ada.view.state.doc.child(0).attrs['id'], block.attrs['id']);
    await ada.sent();
    await until('the other page showing it', () => ed.text === ada.text);
    assert.deepEqual(lines((await row(page.id)).body), ['gone', 'count 199']);
    assert.deepEqual([...ada.resets, ...ed.resets], []);
    ada.close();
    ed.close();
  },

  async 'cursors reach the other person'() {
    const page = await newPage('Cursors', 'here');
    const [ada, ed] = [await new Writer('ada', page.id).open(), await new Writer('ed', page.id).open()];
    let at = 0;
    // Until the stream of the one who came last is open, a signal is lost.
    await until('the cursor arriving', () => {
      ada.view.dispatch(ada.view.state.tr.setSelection(TextSelection.create(ada.view.state.doc, 1 + (at++ % 4))));
      return ed.binding.people().length === 1;
    });
    await until('the answer to it', () => ada.binding.people().length === 1);
    ada.close();
    ed.close();
  },

  async 'an agent reads and edits the document over MCP'() {
    const page = await newPage('Tools', 'one');
    const tools = (await mcp(ED, 'tools/list', {})).tools.map((tool: any) => tool.name);
    const named = (words: string) => tools.find((name: string) => name.endsWith(words)) ?? assert.fail(`no tool ${words} in ${tools}`);
    const read = await tool(ED, named('collaborative_read_document'), { id: page.id, field: 'body', format: 'markdown', ids: true });
    assert.match(read.markdown, /one/);
    const edited = await tool(ED, named('collaborative_edit_document'), {
      id: page.id, field: 'body', format: 'markdown', edits: [{ at: 'end', insert: 'two **bold**' }],
    });
    assert.equal(edited.committed, true);
    assert.deepEqual(lines((await row(page.id)).body), ['one', 'two bold']);
    const denied = await mcp(CAM, 'tools/call', {
      name: named('collaborative_edit_document'), arguments: { id: page.id, field: 'body', edits: [{ at: 'end', insert: paragraph('no') }] },
    });
    assert.equal(denied.isError, true, JSON.stringify(denied));
    assert.deepEqual(lines((await row(page.id)).body), ['one', 'two bold']);
  },
};

async function send(method: string, path: string, token: string, body: unknown): Promise<any> {
  const response = await fetch(base + path, {
    method,
    headers: { authorization: `Bearer ${token}`, 'content-type': 'application/json', accept: 'application/json, text/event-stream' },
    body: JSON.stringify(body),
  });
  const answer = await response.text();
  if (!response.ok) throw Object.assign(new Error(`${path}: ${response.status} ${answer}`), { statusCode: response.status, response: answer });
  const frame = answer.split('\n').find(line => line.startsWith('data: '));
  return JSON.parse(frame ? frame.slice('data: '.length) : answer);
}

async function mcp(token: string, method: string, params: unknown): Promise<any> {
  const answer = await send('POST', '/api/mcp', token, { jsonrpc: '2.0', id: 1, method, params });
  assert.ok(answer.result, JSON.stringify(answer));
  return answer.result;
}

async function tool(token: string, name: string, args: unknown): Promise<any> {
  const result = await mcp(token, 'tools/call', { name, arguments: args });
  assert.ok(!result.isError, JSON.stringify(result));
  return result.structuredContent ?? JSON.parse(result.content[0].text);
}

let failed = 0;
const only = process.env['RICH_HOST_CASE'];
for (const [name, run] of Object.entries(cases)) {
  if (only && !name.includes(only)) continue;
  try {
    await run();
    console.log(`ok: ${name}`);
  } catch (error) {
    failed++;
    console.log(`FAILED: ${name}\n${error instanceof Error ? error.stack : String(error)}`);
  }
}
process.exit(failed ? 1 : 0);
