// The renderer (#1348). What it gives is parsed as a browser parses it, and
// nothing in it may run, load from elsewhere or name a row the reader may
// not see, whatever the document says.
import { expect, test } from 'bun:test';
import { Window } from 'happy-dom';

import { html, referencedRows, renderRichText, safeUrl, type RenderOptions } from '../dist/render.js';
import { random } from './lib.ts';

const doc = (...content: unknown[]): unknown => ({ type: 'doc', content });
const text = (value: unknown, ...marks: unknown[]): unknown => ({ type: 'text', text: value, marks: marks.map(mark => (typeof mark === 'string' ? { type: mark } : mark)) });
const p = (...content: unknown[]): unknown => ({ type: 'paragraph', content });
const link = (href: unknown, title?: unknown): unknown => ({ type: 'link', attrs: { href, title } });
const mention = (key: string): unknown => ({ type: 'mention', attrs: { table: 'Page', key } });
const rowLink = (key: string): unknown => ({ type: 'rowLink', attrs: { table: 'Page', key } });
const row: RenderOptions['row'] = ({ table, key }) => (key === 'secret' ? null : { title: `<${table} ${key}>`, url: `/pages/${key}` });

test('the standard blocks and marks', () => {
  const shown = renderRichText(
    doc(
      { type: 'heading', attrs: { level: 2 }, content: [text('a & <b>')] },
      p(text('b', 'bold'), text('c', 'bold', link('https://a.example')), text('d', link('https://a.example')), { type: 'hardBreak' }, text('e', 'code')),
      { type: 'codeBlock', attrs: { language: 'ts' }, content: [text('x\n<y>', 'bold')] },
      { type: 'orderedList', attrs: { start: 3 }, content: [{ type: 'listItem', content: [p(text('f'))] }] },
      { type: 'taskList', content: [{ type: 'taskItem', attrs: { checked: true }, content: [p(text('g'))] }] },
      { type: 'toggle', content: [p(text('h')), p(text('i'))] },
      { type: 'callout', attrs: { icon: 'info' }, content: [p()] },
      { type: 'blockquote', content: [{ type: 'horizontalRule' }] },
      { type: 'image', attrs: { src: '/a.png', alt: '"j"' } },
      { type: 'file', attrs: { attachment: 'att', name: 'k.pdf' } },
    ),
    { attachment: id => `/files/${id}` },
  );
  const rel = ' rel="noopener noreferrer nofollow"';
  expect(shown).toBe(
    [
      '<h2>a &#38; &#60;b&#62;</h2>',
      `<p><strong>b</strong><a href="https://a.example"${rel}><strong>c</strong>d</a><br><code>e</code></p>`,
      '<pre><code class="language-ts">x\n&#60;y&#62;</code></pre>',
      '<ol start="3"><li><p>f</p></li></ol>',
      '<ul data-type="taskList"><li data-type="taskItem" data-checked="true"><input type="checkbox" disabled checked><div><p>g</p></div></li></ul>',
      '<details><summary>h</summary><p>i</p></details>',
      '<div data-type="callout" data-icon="info"><p></p></div>',
      '<blockquote><hr></blockquote>',
      '<img src="/a.png" alt="&#34;j&#34;">',
      `<p data-type="file"><a href="/files/att"${rel}>k.pdf</a></p>`,
    ].join(''),
  );
});

test('mentions and row links show what the reader may see, and nothing of the rest', () => {
  const page = doc(p(mention('k1'), text(' and '), mention('secret'), text('here', rowLink('k1')), text('there', rowLink('secret'))));
  expect(renderRichText(page, { row, unavailable: 'a page' })).toBe(
    '<p><a data-type="mention" href="/pages/k1">&#60;Page k1&#62;</a> and <span data-type="mention" data-unavailable>a page</span>' +
      '<a href="/pages/k1" title="&#60;Page k1&#62;">here</a>there</p>',
  );
  expect(renderRichText(page, { row })).not.toContain('secret');
  expect(renderRichText(page)).not.toMatch(/secret|k1|Page/);
  expect(renderRichText(doc(p(mention('k'))), { row: () => ({ title: 'a', url: 'javascript:x()' }) })).toBe('<p><span data-type="mention">a</span></p>');
});

test('comments are left out unless they are asked for', () => {
  const page = doc(p(text('a', { type: 'comment', attrs: { thread: 't"1' } })));
  expect(renderRichText(page)).toBe('<p>a</p>');
  expect(renderRichText(page, { comments: true })).toBe('<p><span data-comment="t&#34;1">a</span></p>');
});

const spec = {
  blocks: [
    { name: 'InvoiceCard', content: 'none', attrs: { type: 'object', properties: { invoice: { type: 'string' } } }, refs: [{ attr: 'invoice', table: 'Invoice' }] },
    { name: 'Columns', content: 'blocks' },
  ],
} as const;

test("a project's blocks are written by its own renderers", () => {
  const page = doc({ type: 'InvoiceCard', attrs: { invoice: '<i>', onclick: 'x()' } }, { type: 'Columns', content: [p(text('a'))] });
  const blocks: RenderOptions['blocks'] = {
    InvoiceCard: ({ attrs }) => html`<a href="${safeUrl(attrs['url'])}">${attrs['invoice']}${attrs['onclick']}</a>`,
    Columns: ({ content }) => html`<section>${content}${[1, html`<br>`]}${null}</section>`,
  };
  expect(renderRichText(page, { spec, blocks })).toBe('<a href="#">&#60;i&#62;</a><section><p>a</p>1<br></section>');
  // With no renderer, and with one that gives a string.
  expect(renderRichText(page, { spec })).toBe('<div data-block="InvoiceCard"></div><div data-block="Columns"><p>a</p></div>');
  expect(renderRichText(page, { spec, blocks: { InvoiceCard: () => '<script>' as never } })).toStartWith('&#60;script&#62;');
  // With no spec it is a block nobody knows, and its words still show.
  expect(renderRichText(page)).toBe('<p>a</p>');
});

test('the rows a document names, each once', () => {
  const page = doc(p(mention('b'), mention('a'), text('x', rowLink('b')), text('y', rowLink('c'))), { type: 'InvoiceCard', attrs: { invoice: 'i' } }, { type: 'Columns', content: [p(mention('d'))] });
  expect(referencedRows(page, spec)).toEqual([
    { table: 'Invoice', key: 'i' },
    ...['a', 'b', 'c', 'd'].map(key => ({ table: 'Page', key })),
  ]);
  expect(referencedRows(null)).toEqual([]);
});

const grid = (attrs: unknown, columns: unknown[], ...rows: unknown[][]): unknown => ({
  type: 'table',
  attrs,
  content: [...columns.map(given => ({ type: 'tableColumn', attrs: given })), ...rows.map(cells => ({ type: 'tableRow', content: cells.map(cell => ({ type: 'tableCell', content: cell === '' ? [] : [text(cell)] })) }))],
});

test('a table', () => {
  expect(renderRichText(doc(grid({ headerRow: true }, [{ width: 120 }, { align: 'right' }], ['a', '<b>'], ['c', ''])))).toBe(
    '<table><colgroup><col style="width:120px"><col></colgroup><thead><tr><th scope="col">a</th><th scope="col" style="text-align:right">&#60;b&#62;</th></tr></thead>' +
      '<tbody><tr><td>c</td><td style="text-align:right"></td></tr></tbody></table>',
  );
  expect(renderRichText(doc(grid({ headerRow: true, headerColumn: true }, [{}, {}], ['a', 'b'], ['c', 'd'])))).toBe(
    '<table><thead><tr><th scope="col">a</th><th scope="col">b</th></tr></thead><tbody><tr><th scope="row">c</th><td>d</td></tr></tbody></table>',
  );
  expect(renderRichText(doc(grid({ headerRow: true }, [{}], ['a'])))).toBe('<table><thead><tr><th scope="col">a</th></tr></thead></table>');
  expect(renderRichText(doc(grid({}, [{}], ['a'])))).toBe('<table><tbody><tr><td>a</td></tr></tbody></table>');
  expect(renderRichText(doc({ type: 'table' }))).toBe('');
  const cell = { type: 'tableCell', content: [text('a', 'bold'), { type: 'hardBreak' }, mention('k1')] };
  expect(renderRichText(doc({ type: 'table', content: [{ type: 'tableColumn' }, { type: 'tableRow', content: [cell] }] }), { row })).toBe(
    '<table><tbody><tr><td><strong>a</strong><br><a data-type="mention" href="/pages/k1">&#60;Page k1&#62;</a></td></tr></tbody></table>',
  );
});

test('a table no validator takes is still a full grid, and loses no word', () => {
  expect(renderRichText(doc(grid({}, [{ align: 'top', width: -1 }], ['a'], ['b', 'c'], [])))).toBe(
    '<table><tbody><tr><td>a</td><td></td></tr><tr><td>b</td><td>c</td></tr><tr><td></td><td></td></tr></tbody></table>',
  );
  const odd = { type: 'table', content: [p(text('x')), { type: 'tableRow', content: [p(text('y')), { type: 'tableCell', content: [text('a')] }] }, null, 'z'] };
  expect(renderRichText(doc(odd))).toBe('<table><tbody><tr><td>a</td></tr></tbody></table><p>x</p><p>y</p>');
  expect(renderRichText(doc({ type: 'tableRow', content: [{ type: 'tableCell', content: [text('a')] }, { type: 'tableCell' }] }, { type: 'tableColumn' }))).toBe('<p>a</p>');
  // One long row does not make every other as long.
  const wide = renderRichText(doc(grid({}, [], Array.from({ length: 1000 }, (_, i) => `n${i};`), ...Array.from({ length: 1000 }, () => ['b']))));
  expect(wide.match(/<td>/g)).toHaveLength(64 * 1001);
  expect(wide).toContain('n998;<br>n999;');
});

test('blocks side by side', () => {
  const side = (...widths: unknown[]): unknown => ({ type: 'columns', content: widths.map((width, i) => ({ type: 'column', attrs: { width }, content: [p(text(String(i)))] })) });
  expect(renderRichText(doc(side(undefined, undefined)))).toBe('<div data-type="columns"><div data-type="column"><p>0</p></div><div data-type="column"><p>1</p></div></div>');
  expect(renderRichText(doc(side(40, undefined)))).toBe(
    '<div data-type="columns" style="--richtext-equal:50"><div data-type="column" style="--richtext-share:40"><p>0</p></div><div data-type="column"><p>1</p></div></div>',
  );
  expect(renderRichText(doc(side('1;x:url(//a)', 101)))).not.toContain('style');
  expect(renderRichText(doc({ type: 'column', content: [p(text('a'))] }, { type: 'columns', content: [p(text('b'))] }))).toBe('<p>a</p><div data-type="columns"><div data-type="column"><p>b</p></div></div>');
});

const window = new Window();
const ELEMENTS = /^(TABLE|COLGROUP|COL|THEAD|TBODY|TR|TH|TD|P|H[1-6]|PRE|CODE|BLOCKQUOTE|DIV|DETAILS|SUMMARY|UL|OL|LI|INPUT|HR|IMG|A|SPAN|BR|STRONG|EM|U|S)$/;
const ATTRIBUTES = /^(style|scope|class|data-type|data-icon|data-checked|data-block|data-unavailable|data-comment|start|type|disabled|checked|open|src|alt|title|href|rel)$/;

/** Parses what the renderer gave, and refuses anything in it that is not the renderer's own. */
function safe(shown: string): void {
  const place = window.document.createElement('div');
  place.innerHTML = shown;
  for (const element of place.querySelectorAll('*')) {
    expect(element.tagName).toMatch(ELEMENTS);
    for (const { name, value } of element.attributes) {
      expect(name).toMatch(ATTRIBUTES);
      if (name === 'style') expect(value).toMatch(/^(text-align:(left|center|right)|width:\d+px|--richtext-(share|equal):[\d.]+)$/);
      if (name === 'href' || name === 'src') expect(value).toMatch(/^(https?:|mailto:|#|\/(?![/\\]))/i);
    }
  }
}

const URLS = ['javascript:alert(1)', ' javascript:alert(1)', 'java\tscript:alert(1)', '\u0001javascript:alert(1)', 'JAVASCRIPT:x', 'data:text/html,<script>', '//evil', '/\\evil', '\\\\evil', 'vbscript:x', '" onclick="x()', 'https://a.example/"><script>x()</script>', 7, null, {}, []];

test('hostile urls and texts', () => {
  for (const url of URLS) {
    safe(
      renderRichText(
        doc(
          p(text('a', link(url, url)), mention('k')),
          { type: 'image', attrs: { src: url, alt: url, title: url } },
          { type: 'image', attrs: { attachment: 'x' } },
          { type: 'file', attrs: { attachment: 'x', name: url } },
          { type: 'codeBlock', attrs: { language: url }, content: [text(url)] },
          { type: 'callout', attrs: { icon: url } },
        ),
        { row: () => ({ title: url as string, url: url as string }), attachment: () => url as string, comments: true },
      ),
    );
  }
});

test('what is no document, or a broken one, renders and never throws', () => {
  for (const odd of [undefined, null, 1, 'a', [], {}, { type: 'paragraph' }, { type: 'doc', content: 'x' }, { type: 'doc', content: [null, 1, 'a', [], {}] }]) expect(renderRichText(odd)).toBe('');
  expect(renderRichText(doc({ type: 'constructor', content: [text('a')] }, { type: '<script>', attrs: { x: 1 }, content: [p(text('b'))] }))).toBe('<p>a</p><p>b</p>');
  expect(renderRichText(doc(p({ type: 'text', text: { a: 1 } }, { type: 'text' }, { type: 'image' }), p(p(text('a')))))).toBe('<p></p><p></p>');
  expect(renderRichText(doc({ type: 'bulletList', content: [p(text('a')), { type: 'taskItem', content: [p(text('b'))] }] }, { type: 'listItem', content: [p(text('c'))] }))).toBe(
    '<ul><li><p>a</p></li><li><p>b</p></li></ul><p>c</p>',
  );
  let deep: unknown = p(text('a'));
  for (let i = 0; i < 100_000; i++) deep = { type: 'blockquote', content: [deep] };
  expect(renderRichText(doc(deep)).length).toBeLessThan(10_000);
  expect(referencedRows(doc(deep))).toEqual([]);
});

test('random documents of odd parts give safe HTML', () => {
  const types = ['paragraph', 'heading', 'codeBlock', 'blockquote', 'callout', 'toggle', 'bulletList', 'orderedList', 'taskList', 'listItem', 'taskItem', 'columns', 'column', 'table', 'table', 'tableColumn', 'tableRow', 'tableRow', 'tableCell', 'tableCell', 'horizontalRule', 'image', 'file', 'hardBreak', 'mention', 'text', 'doc', 'InvoiceCard', 'Columns', 'script', '__proto__', 5, null];
  const marks = ['bold', 'code', 'link', 'rowLink', 'comment', 'script', 'toString', 7];
  const values = [...URLS, 'right', 'center', 40, '<script>x()</script>', '\u0000', '\'"`<>&', true, false, 1, 3, 1e9, -1, 'ok', '/ok'];
  const names = ['level', 'language', 'icon', 'open', 'start', 'checked', 'src', 'attachment', 'alt', 'title', 'name', 'href', 'table', 'key', 'thread', 'invoice', 'onclick', 'style', 'width', 'align', 'headerRow', 'headerColumn'];
  for (let seed = 1; seed <= 400; seed++) {
    const rnd = random(seed * 31);
    const pick = <T>(from: readonly T[]): T => from[rnd(from.length)]!;
    const attrs = (): unknown => (rnd(8) === 0 ? pick(values) : Object.fromEntries(Array.from({ length: rnd(5) }, () => [pick(names), pick(values)])));
    const node = (depth: number): unknown =>
      rnd(30) === 0
        ? pick(values)
        : {
            type: pick(types),
            attrs: attrs(),
            text: pick(values),
            marks: rnd(3) ? [] : Array.from({ length: rnd(4) }, () => ({ type: pick(marks), attrs: attrs() })),
            content: depth > 4 ? [] : Array.from({ length: rnd(5) }, () => node(depth + 1)),
          };
    const page = doc(...Array.from({ length: 6 }, () => node(0)));
    safe(renderRichText(page, { spec, comments: true, row: () => ({ title: String(pick(values)), url: pick(values) as string }), attachment: () => pick(values) as string }));
    safe(renderRichText(page));
    referencedRows(page, spec);
  }
});
