// What the binding costs on a long page (#1348): the time an edit takes in
// the plugins beyond what ProseMirror and its history take for the same one,
// and the time to draw another person's edit. bun run bench [blocks]
import { performance } from 'node:perf_hooks';
import { splitBlock, setBlockType } from 'prosemirror-commands';
import { history } from 'prosemirror-history';
import { EditorState, TextSelection } from 'prosemirror-state';
import { LoroDoc } from 'loro-crdt';

import { bindRichText } from '../dist/index.js';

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

const first = new LoroDoc();
const binding = bindRichText({ doc: first, field: 'body', sendPresence: () => true });
const { schema } = binding;
const a = open(EditorState.create({ doc: binding.document(), plugins: binding.plugins() }));
const words = i => `Paragraph ${i} with a sentence of ordinary length in it, as people write them.`;
const page = Array.from({ length: blocks }, (_, i) =>
  i % 10 === 9
    ? schema.node('bulletList', null, [schema.node('listItem', null, [schema.node('paragraph', null, schema.text(words(i)))])])
    : schema.node(i % 25 === 0 ? 'heading' : 'paragraph', null, schema.text(words(i), i % 3 === 0 ? [schema.mark('bold')] : [])),
);
let from = performance.now();
a.view.dispatch(a.view.state.tr.replaceWith(0, a.view.state.doc.content.size, page));
console.log(`${blocks} blocks written in ${(performance.now() - from).toFixed(0)} ms`);

const second = new LoroDoc();
second.import(first.export({ mode: 'snapshot' }));
from = performance.now();
const other = bindRichText({ doc: second, field: 'body' });
const b = open(EditorState.create({ doc: other.document(), plugins: other.plugins() }));
console.log(`${blocks} blocks opened in ${(performance.now() - from).toFixed(0)} ms`);

// The same page with ProseMirror's own work alone.
const bare = open(EditorState.create({ doc: a.view.state.doc, plugins: [history()] }));

const spots = [];
a.view.state.doc.descendants((node, pos) => {
  if (node.isTextblock) spots.push(pos + 1);
});
const middle = spots[Math.floor(spots.length / 2)] + 20;
const edits = {
  'a keystroke': view => view.dispatch(view.state.tr.insertText('x')),
  Enter: view => splitBlock(view.state, view.dispatch),
  'a heading': view => setBlockType(schema.nodes.heading, { level: 1 + (view.state.selection.$head.parent.attrs.level ?? 0) % 6 })(view.state, view.dispatch),
};

function time(view, edit, count, after) {
  view.dispatch(view.state.tr.setSelection(TextSelection.create(view.state.doc, middle)));
  const took = [];
  for (let i = 0; i < count; i++) {
    const start = performance.now();
    edit(view);
    took.push(performance.now() - start);
    after?.();
  }
  took.sort((x, y) => x - y);
  return { middle: took[Math.floor(count / 2)], most: took[Math.floor(count * 0.95)] };
}

const ms = value => `${value.toFixed(2)} ms`;
for (const [name, edit] of Object.entries(edits)) {
  const draws = [];
  let version = second.version();
  const alone = time(bare.view, edit, 200);
  const bound = time(a.view, edit, 200, () => {
    const update = first.export({ mode: 'update', from: version });
    const start = performance.now();
    second.import(update);
    draws.push(performance.now() - start);
    version = second.version();
  });
  draws.sort((x, y) => x - y);
  console.log(
    `${name}: ${ms(bound.middle - alone.middle)} for the binding (95th ${ms(bound.most)} with ProseMirror's own ${ms(alone.middle)}); received and drawn in ${ms(draws[100])} (95th ${ms(draws[190])})`,
  );
}
if (JSON.stringify(a.view.state.doc) !== JSON.stringify(b.view.state.doc)) throw new Error('the editors differ');
for (const one of [a, b, bare]) one.close();
