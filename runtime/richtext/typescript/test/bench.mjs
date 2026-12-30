// What the binding costs on a long page, and in a long table (#1348): the time an edit takes in
// the plugins beyond what ProseMirror and its history take for the same one,
// and the time to draw another person's edit. bun run bench [blocks]
import { performance } from 'node:perf_hooks';
import { splitBlock, setBlockType } from 'prosemirror-commands';
import { history } from 'prosemirror-history';
import { EditorState, TextSelection } from 'prosemirror-state';
import { LoroDoc } from 'loro-crdt';

import { addColumnAfter, addRowAfter, bindRichText, deleteColumn, deleteRow } from '../dist/index.js';

const blocks = Number(process.argv[2] ?? 3000);

function open(state) {
  const view = {
    state,
    composing: false,
    isDestroyed: false,
    hasFocus: () => true,
    dispatch(tr) {
      const before = view.state;
      view.state = before.apply(tr);
      for (const one of views) one.update?.(view, before);
    },
  };
  const views = state.plugins.flatMap(plugin => (plugin.spec.view ? [plugin.spec.view(view)] : []));
  return { view, close: () => views.forEach(one => one.destroy?.()) };
}

const ms = value => `${value.toFixed(2)} ms`;

/** Times each edit in the middle of a page that `write` makes. */
function bench(what, write, edits, count) {
  const first = new LoroDoc();
  const binding = bindRichText({ doc: first, field: 'body', sendPresence: () => true });
  const a = open(EditorState.create({ doc: binding.document(), plugins: binding.plugins() }));
  const page = write(binding.schema);
  let from = performance.now();
  a.view.dispatch(a.view.state.tr.replaceWith(0, a.view.state.doc.content.size, page));
  console.log(`${what} written in ${(performance.now() - from).toFixed(0)} ms`);

  const second = new LoroDoc();
  second.import(first.export({ mode: 'snapshot' }));
  from = performance.now();
  const other = bindRichText({ doc: second, field: 'body' });
  const b = open(EditorState.create({ doc: other.document(), plugins: other.plugins() }));
  console.log(`${what} opened in ${(performance.now() - from).toFixed(0)} ms`);

  // The same page with ProseMirror's own work alone.
  const bare = open(EditorState.create({ doc: a.view.state.doc, plugins: [history()] }));

  function time(view, edit, after) {
    const spots = [];
    view.state.doc.descendants((node, pos) => {
      if (node.isTextblock) spots.push(pos + 1);
    });
    view.dispatch(view.state.tr.setSelection(TextSelection.create(view.state.doc, spots[Math.floor(spots.length / 2)])));
    const took = [];
    for (let i = 0; i < count; i++) {
      const start = performance.now();
      edit(view, i);
      took.push(performance.now() - start);
      after?.();
    }
    took.sort((x, y) => x - y);
    return { middle: took[Math.floor(count / 2)], most: took[Math.floor(count * 0.95)] };
  }

  for (const [name, edit] of Object.entries(edits)) {
    const draws = [];
    let version = second.version();
    const alone = time(bare.view, edit);
    const bound = time(a.view, edit, () => {
      const update = first.export({ mode: 'update', from: version });
      const start = performance.now();
      second.import(update);
      draws.push(performance.now() - start);
      version = second.version();
    });
    draws.sort((x, y) => x - y);
    console.log(
      `${name}: ${ms(bound.middle - alone.middle)} for the binding (95th ${ms(bound.most)} with ProseMirror's own ${ms(alone.middle)}); received and drawn in ${ms(draws[Math.floor(count / 2)])} (95th ${ms(draws[Math.floor(count * 0.95)])})`,
    );
  }
  if (JSON.stringify(a.view.state.doc) !== JSON.stringify(b.view.state.doc)) throw new Error('the editors differ');
  for (const one of [a, b, bare]) one.close();
}

const words = i => `Paragraph ${i} with a sentence of ordinary length in it, as people write them.`;
const keystroke = view => view.dispatch(view.state.tr.insertText('x'));
const run = command => view => command(view.state, view.dispatch);

bench(
  `${blocks} blocks`,
  schema =>
    Array.from({ length: blocks }, (_, i) =>
      i % 10 === 9
        ? schema.node('bulletList', null, [schema.node('listItem', null, [schema.node('paragraph', null, schema.text(words(i)))])])
        : schema.node(i % 25 === 0 ? 'heading' : 'paragraph', null, schema.text(words(i), i % 3 === 0 ? [schema.mark('bold')] : [])),
    ),
  {
    'a keystroke': keystroke,
    Enter: run(splitBlock),
    'a heading': view => run(setBlockType(view.state.schema.nodes.heading, { level: 1 + (view.state.selection.$head.parent.attrs.level ?? 0) % 6 }))(view),
  },
  200,
);

const columns = 10;
const rows = Math.max(2, Math.floor(blocks / columns));
bench(
  `a table of ${rows} rows and ${columns} columns`,
  schema =>
    schema.node('table', { headerRow: true }, [
      ...Array.from({ length: columns }, () => schema.node('tableColumn')),
      ...Array.from({ length: rows }, (_, y) => schema.node('tableRow', null, Array.from({ length: columns }, (_, x) => schema.node('tableCell', null, schema.text(`Cell ${y} ${x}`))))),
    ]),
  {
    'a keystroke in a cell': keystroke,
    'a row added or deleted': (view, i) => run(i % 2 ? deleteRow : addRowAfter)(view),
    'a column added or deleted': (view, i) => run(i % 2 ? deleteColumn : addColumnAfter)(view),
  },
  60,
);
