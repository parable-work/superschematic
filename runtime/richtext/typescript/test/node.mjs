// The built package under Node (#1348), as a server or a bundler loads it:
// each entry point by its name, and an edit from one draft to another.
import assert from 'node:assert/strict';
import { EditorState } from 'prosemirror-state';
import { LoroDoc } from 'loro-crdt';

import { fromLoroProseMirror, fromProseMirror } from '@superschematic/richtext/adopt';
import { bindRichText, commentRanges, richTextSchema } from '@superschematic/richtext';
import { html, renderRichText } from '@superschematic/richtext/render';
import { richTextExtensions } from '@superschematic/richtext/tiptap';

const docs = [new LoroDoc(), new LoroDoc()];
const [ann, bob] = docs.map(doc => {
  const binding = bindRichText({ doc, field: 'body' });
  const view = {
    state: EditorState.create({ doc: binding.document(), plugins: binding.plugins() }),
    composing: false,
    isDestroyed: false,
    dispatch(tr) {
      const before = view.state;
      view.state = before.apply(tr);
      for (const one of views) one.update?.(view, before);
    },
  };
  const views = view.state.plugins.flatMap(plugin => (plugin.spec.view ? [plugin.spec.view(view)] : []));
  return { binding, view, close: () => views.forEach(one => one.destroy?.()) };
});
ann.view.dispatch(ann.view.state.tr.insertText('hello', 1));
docs[1].import(docs[0].export({ mode: 'update' }));
assert.equal(bob.view.state.doc.textContent, 'hello');
assert.equal(renderRichText(bob.binding.toJSON()), '<p>hello</p>');
assert.equal(renderRichText(fromProseMirror({ type: 'doc', content: [{ type: 'list_item', content: [{ type: 'text', text: 'one' }] }] })), '<ul><li><p>one</p></li></ul>');
assert.deepEqual(fromLoroProseMirror(new LoroDoc().getMap('doc')), { type: 'doc', content: [] });
assert.deepEqual(commentRanges(bob.view.state.doc), []);
assert.equal(String(html`<b>${'<'}</b>`), '<b>&#60;</b>');
assert.ok(richTextSchema().nodes.taskItem);
assert.ok(richTextExtensions(ann.binding).length > 20);
ann.close();
bob.close();
console.log('node: ok');
