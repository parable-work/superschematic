// Real key presses in a real browser (#1348), for what no DOM in JavaScript
// has: the browser's own selection and editing, and an input method.
//
//   bun run test:browser
//
// It is not in `bun run test`, which needs no browser. It takes the Chromium
// that RICHTEXT_BROWSER names, or one Playwright has installed.
import assert from 'node:assert/strict';
import { execFileSync } from 'node:child_process';
import { existsSync, readFileSync, readdirSync } from 'node:fs';
import { homedir } from 'node:os';
import { join } from 'node:path';
import { chromium } from 'playwright-core';

function findBrowser() {
  if (process.env.RICHTEXT_BROWSER) return process.env.RICHTEXT_BROWSER;
  const home = process.env.PLAYWRIGHT_BROWSERS_PATH ?? join(homedir(), process.platform === 'darwin' ? 'Library/Caches/ms-playwright' : '.cache/ms-playwright');
  const inside = [
    'chrome-headless-shell-mac-arm64/chrome-headless-shell',
    'chrome-headless-shell-mac-x64/chrome-headless-shell',
    'chrome-headless-shell-linux64/chrome-headless-shell',
    'chrome-linux/headless_shell',
    'chrome-linux64/chrome',
    'chrome-linux/chrome',
  ];
  const installed = existsSync(home) ? readdirSync(home).filter(name => name.startsWith('chromium')).sort().reverse() : [];
  return installed.flatMap(name => inside.map(path => join(home, name, path))).find(existsSync);
}

const executablePath = findBrowser();
if (executablePath === undefined) {
  console.error('No Chromium found. Name one in RICHTEXT_BROWSER, or run: bunx playwright-core install chromium-headless-shell');
  process.exit(1);
}

const script = execFileSync('bun', [new URL('./bundle.ts', import.meta.url).pathname], { maxBuffer: 1 << 28 }).toString();
const css = readFileSync(new URL('../../style.css', import.meta.url), 'utf8');
const browser = await chromium.launch({ executablePath });
const tab = await browser.newPage();
const errors = [];
tab.on('pageerror', error => errors.push(error.stack ?? String(error)));
tab.on('console', message => message.type() === 'error' && errors.push(message.text()));
await tab.route('**/*', route => {
  const { pathname } = new URL(route.request().url());
  if (pathname === '/page.js') return route.fulfill({ contentType: 'text/javascript', body: script });
  if (pathname === '/') return route.fulfill({ contentType: 'text/html', body: `<!doctype html><meta charset="utf-8"><style>${css}</style><body></body><script type="module" src="/page.js"></script>` });
  return route.fulfill({ status: 404, body: '' });
});
await tab.goto('http://localhost/');
await tab.waitForFunction(() => 'page' in globalThis);
const cdp = await tab.context().newCDPSession(tab);

const mod = process.platform === 'darwin' ? 'Meta' : 'Control';
const on = (method, ...args) => tab.evaluate(([name, given]) => globalThis.page[name](...given), [method, args]);
const press = async (...keys) => {
  for (const key of keys) await tab.keyboard.press(key);
};
const type = text => tab.keyboard.type(text);
const rest = (ms = 30) => tab.waitForTimeout(ms);
/** One state of an input method's composition, and its end. */
const compose = text => cdp.send('Input.imeSetComposition', { text, selectionStart: text.length, selectionEnd: text.length });
const commit = text => cdp.send('Input.insertText', { text });

const text = (value, ...marks) => ({ type: 'text', text: value, ...(marks.length ? { marks } : {}) });
const p = value => ({ type: 'paragraph', ...(value ? { content: [text(value)] } : {}) });

async function settled(shows) {
  await rest(80);
  assert.deepEqual(await on('problems'), []);
  assert.deepEqual(errors.splice(0), []);
  if (shows !== undefined) assert.equal(await on('shows', 'ann'), shows);
}

const tests = {
  async 'typing, Enter and Backspace across blocks'() {
    for (const [name, other] of [
      ['ann', 'bob'],
      ['bob', 'ann'],
    ]) {
      await on('open', [p('one two'), p('three')]);
      await rest();
      await on('put', name, 'one');
      await type('X');
      await settled('doc(paragraph("oneX two") paragraph("three"))');
      await press('Enter');
      await type('Y');
      await settled('doc(paragraph("oneX") paragraph("Y two") paragraph("three"))');
      await on('put', name, 'Y', 'start');
      await press('Backspace');
      await settled('doc(paragraph("oneXY two") paragraph("three"))');
      await on('put', name, 'three', 'start');
      await press('Backspace', 'Backspace');
      await settled('doc(paragraph("oneXY twthree"))');
      // A selection over two blocks, typed over.
      await press('Enter');
      await on('put', name, 'oneXY');
      await press('Shift+ArrowDown');
      await type('Z');
      await settled();
      assert.equal((await on('text', name)).split('\n').length, 1);
      assert.equal(await on('sent', other), 0);
    }
  },

  async 'a list by keys'() {
    await on('open', [{ type: 'bulletList', content: [{ type: 'listItem', content: [p('a')] }] }, p('z')]);
    await rest();
    for (const name of ['ann', 'bob']) {
      await on('put', name, 'a');
      await press('Enter');
      await type('b');
      await press('Tab');
      await settled('doc(bulletList(listItem(paragraph("a") bulletList(listItem(paragraph("b"))))) paragraph("z"))');
      await press('Shift+Tab', 'Enter');
      // Enter in an empty item leaves the list.
      await press('Enter');
      await type('c');
      await settled('doc(bulletList(listItem(paragraph("a")) listItem(paragraph("b"))) paragraph("c") paragraph("z"))');
      for (let i = 0; i < 12 && !(await on('shows', name)).startsWith('doc(bulletList(listItem(paragraph("a"))) paragraph("z")'); i++) await press(`${mod}+z`);
      await settled('doc(bulletList(listItem(paragraph("a"))) paragraph("z"))');
    }
  },

  async 'a selection and a cursor stay where they are while the other types'() {
    await on('open', [p('one two three'), p('four')]);
    await rest();
    await on('put', 'bob', 'two', 'over');
    await rest(200);
    assert.equal(await on('selected'), 'two');
    const sent = await on('sent', 'bob');
    await on('line', false);
    await on('put', 'ann', 'one', 'start');
    await type('A ');
    await on('put', 'ann', 'A', 'start');
    await press('Enter');
    await tab.locator('#ann p').first().click();
    await type('ANN');
    await on('put', 'bob', 'two', 'over');
    await on('line', true);
    await settled('doc(paragraph("ANN") paragraph("A one two three") paragraph("four"))');
    assert.equal(await on('selected'), 'two');
    assert.equal(await on('sent', 'bob'), sent);
    await type('2');
    await settled('doc(paragraph("ANN") paragraph("A one 2 three") paragraph("four"))');
    await rest(200);
    assert.equal(await tab.locator('#ann .richtext-cursor').getAttribute('data-name'), 'bob');
  },

  async 'undo by keys takes back only one own edits'() {
    await on('open', [p('one'), p('two')]);
    await rest();
    await on('put', 'ann', 'one');
    await type(' ANN');
    await on('put', 'bob', 'two');
    await type(' BOB');
    await on('put', 'ann', ' ANN');
    await press(`${mod}+z`);
    await settled('doc(paragraph("one") paragraph("two BOB"))');
    await press(`${mod}+Shift+z`);
    await settled('doc(paragraph("one ANN") paragraph("two BOB"))');
    await on('put', 'bob', 'one', 'over');
    await press(`${mod}+b`);
    await settled('doc(paragraph("one"<bold> " ANN") paragraph("two BOB"))');
    await press(`${mod}+z`);
    await press(`${mod}+z`);
    await settled('doc(paragraph("one ANN") paragraph("two"))');
  },

  async 'Markdown shortcuts, and undo of one'() {
    for (const [name, other] of [
      ['ann', 'bob'],
      ['bob', 'ann'],
    ]) {
      await on('open', null);
      await rest();
      await on('focus', name);
      await type('## a *b*!');
      await press('Enter');
      await type('- [ ] one');
      await press('Enter');
      await type('two');
      await press('Enter', 'Enter');
      await type('```ts');
      await press('Enter');
      await type('- x');
      await settled(
        'doc(heading{"level":2}("a " "b"<italic> "!") taskList(taskItem{"checked":false}(paragraph("one")) taskItem{"checked":false}(paragraph("two"))) codeBlock{"language":"ts"}("- x"))',
      );
      assert.equal(await on('sent', other), 0);
      await on('open', [p('z')]);
      await rest();
      await on('put', name, 'z', 'start');
      await type('> ');
      await settled('doc(blockquote(paragraph("z")))');
      await press(`${mod}+z`);
      await settled('doc(paragraph("> z"))');
      await press(`${mod}+z`);
      await settled('doc(paragraph("z"))');
    }
  },

  async 'an input method, while the other types in the same line and around it'() {
    for (const [name, other] of [
      ['ann', 'bob'],
      ['bob', 'ann'],
    ]) {
      await on('open', [p('one two'), p('three')]);
      await rest();
      await on('put', name, 'one');
      await compose('k');
      await compose('か');
      assert.equal(await on('composing', name), true);
      // What the other person writes comes in the middle of it, on both
      // sides of the word and in another line. Right beside the word it
      // would end the composition, as in any editor over ProseMirror.
      await on('remote', other, 'one', 'start', 'A');
      await compose('かn');
      await on('remote', other, 'two', 'end', 'B');
      await compose('かん');
      await on('remote', other, 'three', 'start', 'C');
      await compose('かんじ');
      await commit('漢字');
      await settled('doc(paragraph("Aone漢字 twoB") paragraph("Cthree"))');
      assert.equal(await on('before'), 'Aone漢字');
      await type('!');
      await settled('doc(paragraph("Aone漢字! twoB") paragraph("Cthree"))');
    }
  },

  async 'an input method in a new block, on a blank page and over a selection'() {
    for (const name of ['ann', 'bob']) {
      await on('open', null);
      await rest();
      await on('focus', name);
      await compose('に');
      await compose('にほ');
      await commit('日本');
      await settled('doc(paragraph("日本"))');
      await press('Enter');
      await compose('ご');
      await commit('語');
      await settled('doc(paragraph("日本") paragraph("語"))');
      await on('put', name, '日本', 'over');
      await compose('え');
      await commit('絵');
      await settled('doc(paragraph("絵") paragraph("語"))');
      // One that is given up.
      await compose('x');
      await compose('');
      await settled('doc(paragraph("絵") paragraph("語"))');
    }
  },

  async 'a paste with a style sheet, and a click on a task'() {
    await on('open', [p()]);
    await rest();
    await on('focus', 'ann');
    await on('paste', 'ann', '<style>.x { font-weight: bold } p { position: fixed }</style><p><span class="x">a</span><a href="javascript:x()">b</a></p><ul data-type="taskList"><li data-type="taskItem">c</li></ul>');
    await settled();
    assert.match(await on('shows', 'bob'), /^doc\(paragraph\("a"<bold> "b"\) taskList\(taskItem\{"checked":false\}/);
    await tab.locator('#bob [data-task-box]').click();
    await settled();
    assert.match(await on('shows', 'ann'), /taskItem\{"checked":true\}/);
  },
};

let failed = 0;
for (const [name, run] of Object.entries(tests)) {
  if (process.argv[2] && !name.includes(process.argv[2])) continue;
  try {
    await run();
    console.log(`ok    ${name}`);
  } catch (error) {
    failed++;
    errors.length = 0;
    console.log(`FAIL  ${name}\n${error.stack}`);
  }
}
await browser.close();
if (failed > 0) process.exit(1);
