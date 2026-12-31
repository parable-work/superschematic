// Markdown shortcuts (#1348): what a person types at the start of a line, or
// around a phrase, becomes what Markdown says it is. The signs are those the
// core reads (rules-document's markdown), so typing `- ` and pasting it into
// a Markdown edit make the same block. Only a table has one of its own,
// `||| `, since its Markdown takes two lines to know.
//
// A shortcut is an edit of its own, made after the character that ends it.
// So one undo gives the characters back and the next takes them away, as for
// any two edits. ProseMirror's input rules make one edit of both and undo it
// with a command of their own.

import { closeHistory } from 'prosemirror-history';
import type { Node as ProseNode, NodeType, ResolvedPos, Schema } from 'prosemirror-model';
import { Fragment, Slice } from 'prosemirror-model';
import { Plugin, Selection, TextSelection, type EditorState, type Transaction } from 'prosemirror-state';
import { ReplaceAroundStep, canJoin, findWrapping } from 'prosemirror-transform';
import type { EditorView } from 'prosemirror-view';

import { blankTable } from './grid.js';
import { ATOM, isSafeUrl } from './spec.js';
import { BlankStep } from './steps.js';

/** Makes the edit a shortcut asks for at the cursor, or null where the document has no place for it. */
type Edit = (tr: Transaction, $at: ResolvedPos) => Transaction | null;

/** How far back a phrase is looked for. */
const REACH = 1000;

/** What a line starts with. Each is matched to all of the line before the cursor. */
const LINES: readonly (readonly [RegExp, (found: RegExpExecArray, schema: Schema) => Edit])[] = [
  [/^(#{1,6}) $/, (found, { nodes }) => (tr, $at) => become(tr, $at, nodes['heading']!, { level: found[1]!.length })],
  [/^```([^\s`]{0,64}) $/, (found, { nodes }) => (tr, $at) => become(tr, $at, nodes['codeBlock']!, { language: found[1] || null })],
  [/^> $/, (_, { nodes }) => (tr, $at) => wrap(tr, $at, nodes['blockquote']!)],
  [/^[-*+] $/, (_, { nodes }) => (tr, $at) => wrap(tr, $at, nodes['bulletList']!, {}, () => true)],
  [
    /^(\d{1,9})[.)] $/,
    (found, { nodes }) =>
      (tr, $at) => {
        const start = Number(found[1]);
        return wrap(tr, $at, nodes['orderedList']!, { start }, list => Number(list.attrs['start']) + list.childCount === start);
      },
  ],
  [/^\[([ xX])\] $/, (found, schema) => (tr, $at) => task(tr, $at, schema, found[1] !== ' ')],
  [/^---$/, (_, { nodes }) => (tr, $at) => ($at.parent.content.size === 3 ? tr.delete($at.start(), $at.pos).insert($at.before(), nodes['horizontalRule']!.create()) : null)],
  [/^\|\|\| $/, () => table],
];

const FENCE = /^```([^\s`]{0,64})$/;

/** What a phrase ends with: the signs around it, and its words. A sign inside a word is a character of it. */
const PHRASES: readonly { readonly mark: string; readonly match: RegExp }[] = [
  { mark: 'code', match: /(?:^|[^`])(`([^`]+)`)$/u },
  { mark: 'bold', match: /(?:^|[^*\p{L}\p{N}])(\*\*([^*\s](?:[^*]*[^*\s])?)\*\*)$/u },
  { mark: 'bold', match: /(?:^|[^_\p{L}\p{N}])(__([^_\s](?:[^_]*[^_\s])?)__)$/u },
  { mark: 'strike', match: /(?:^|[^~\p{L}\p{N}])(~~([^~\s](?:[^~]*[^~\s])?)~~)$/u },
  { mark: 'italic', match: /(?:^|[^*\p{L}\p{N}])(\*([^*\s](?:[^*]*[^*\s])?)\*)$/u },
  { mark: 'italic', match: /(?:^|[^_\p{L}\p{N}])(_([^_\s](?:[^_]*[^_\s])?)_)$/u },
];
const LINK = /(?:^|[^!\\])(\[([^[\]]+)\]\(([^()\s]+)\))$/u;

/** The paragraph the cursor is in becomes a block of type, and keeps its id. */
function become(tr: Transaction, $at: ResolvedPos, type: NodeType, attrs: Record<string, unknown>): Transaction | null {
  const start = $at.start();
  if (!$at.node(-1).canReplaceWith($at.index(-1), $at.indexAfter(-1), type)) return null;
  return tr.delete(start, $at.pos).setBlockType(start, start, type, { ...attrs, id: $at.parent.attrs['id'] });
}

/** The paragraph goes into a block of type, or into the one before it when it goes on from there. */
function wrap(tr: Transaction, $at: ResolvedPos, type: NodeType, attrs: Record<string, unknown> = {}, goesOn?: (before: ProseNode) => boolean): Transaction | null {
  const at = $at.start();
  tr.delete(at, $at.pos);
  const range = tr.doc.resolve(at).blockRange();
  const around = range && findWrapping(range, type, attrs);
  if (!range || !around) return null;
  return joinBefore(tr.wrap(range, around), range.start, type, goesOn);
}

function joinBefore(tr: Transaction, at: number, type: NodeType, goesOn?: (before: ProseNode) => boolean): Transaction {
  const before = tr.doc.resolve(at).nodeBefore;
  return goesOn && before?.type === type && canJoin(tr.doc, at) && goesOn(before) ? tr.join(at) : tr;
}

/** The paragraph gives way to an empty table, when it says no more. */
function table(tr: Transaction, $at: ResolvedPos): Transaction | null {
  const [from, to] = [$at.before(), $at.start()];
  if ($at.parent.content.size !== $at.parentOffset || !$at.node(-1).canReplaceWith($at.index(-1), $at.indexAfter(-1), tr.doc.type.schema.nodes['table']!)) return null;
  tr.delete(to, $at.pos).step(new BlankStep(from, to + 1, Fragment.from(blankTable(tr.doc.type.schema, 3, 3, { headerRow: true }))));
  return tr.setSelection(Selection.near(tr.doc.resolve(from + 1)));
}

/** The paragraph becomes a task. In a list of bullets, which `- [ ] ` has made by now, its item does. */
function task(tr: Transaction, $at: ResolvedPos, { nodes }: Schema, checked: boolean): Transaction | null {
  const [taskList, taskItem] = [nodes['taskList']!, nodes['taskItem']!];
  const inList = $at.depth >= 3 && $at.node(-1).type === nodes['listItem'] && $at.index(-1) === 0 && $at.node(-2).type === nodes['bulletList'];
  if (!inList) {
    const made = wrap(tr, $at, taskList, {}, () => true);
    const $item = made?.doc.resolve(made.mapping.map($at.pos));
    return made && $item && checked ? made.setNodeAttribute($item.before(-1), 'checked', true) : made;
  }
  const [item, list, index] = [$at.node(-1), $at.node(-2), $at.index(-2)];
  const [first, last] = [index === 0, index === list.childCount - 1];
  const [from, to] = [$at.before(-1), $at.after(-1)];
  tr.delete($at.start(), $at.pos);
  const cut = $at.pos - $at.start();
  // The items on either side stay in lists of bullets, the second a new one.
  const content = [
    ...(first ? [] : [list.type.create(list.attrs)]),
    taskList.create(null, taskItem.create({ checked, id: item.attrs['id'] })),
    ...(last ? [] : [list.type.create()]),
  ];
  const slice = new Slice(Fragment.fromArray(content), first ? 0 : 1, last ? 0 : 1);
  const [start, end] = [from - (first ? 1 : 0), to - cut + (last ? 1 : 0)];
  tr.step(new ReplaceAroundStep(start, end, from + 1, to - cut - 1, slice, (first ? 0 : 1) + 2, true));
  return first ? joinBefore(tr, start, taskList, () => true) : tr;
}

/** The marked phrase before the cursor. Its signs go, and what is typed after it is plain. */
function phrase(schema: Schema, line: string): Edit | undefined {
  const around = (found: RegExpExecArray, open: number, words: number, name: string, attrs?: Record<string, unknown>): Edit => {
    const mark = schema.marks[name]!.create(attrs);
    return (tr, $at) => {
      const from = $at.pos - found[1]!.length;
      const code = schema.marks['code']!;
      // A sign in a phrase of code is a character of the code.
      if (tr.doc.rangeHasMark(from, from + open, code) || tr.doc.rangeHasMark(from + open + words, $at.pos, code)) return null;
      return tr
        .delete(from + open + words, $at.pos)
        .delete(from, from + open)
        .addMark(from, from + words, mark)
        .removeStoredMark(mark.type);
    };
  };
  for (const { mark, match } of PHRASES) {
    const found = match.exec(line);
    if (found) return around(found, (found[1]!.length - found[2]!.length) / 2, found[2]!.length, mark);
  }
  const found = LINK.exec(line);
  return found && isSafeUrl(found[3], 'href') ? around(found, 1, found[2]!.length, 'link', { href: found[3] }) : undefined;
}

/** What typing text at a place asks for, once the text is there. */
function shortcut($from: ResolvedPos, text: string): Edit | undefined {
  const { parent, parentOffset } = $from;
  if (!parent.inlineContent || parent.type.spec.code) return undefined;
  const before = parent.textBetween(Math.max(0, parentOffset - REACH), parentOffset, null, ATOM) + text;
  const { schema } = parent.type;
  if (parent.type === schema.nodes['paragraph'] && parentOffset + text.length === before.length) {
    for (const [match, edit] of LINES) {
      const found = match.exec(before);
      if (found) return edit(found, schema);
    }
  }
  return /[*_~`)]$/.test(before) ? phrase(schema, before) : undefined;
}

/** The transaction of a shortcut at the cursor, apart from the edits before it. */
function transaction(state: EditorState, edit: Edit): Transaction | null {
  const { $from, empty } = state.selection;
  return empty ? edit(closeHistory(state.tr), $from) : null;
}

export function shortcutPlugin(): Plugin {
  const make = (view: EditorView, edit: Edit): void => {
    const tr = transaction(view.state, edit);
    if (!tr) return;
    view.dispatch(tr.scrollIntoView());
    // What is typed next is an edit of its own too.
    view.dispatch(closeHistory(view.state.tr));
  };
  return new Plugin({
    props: {
      handleTextInput(view, from, to, text) {
        if (view.composing || !view.state.doc.resolve(from).sameParent(view.state.doc.resolve(to))) return false;
        const edit = shortcut(view.state.doc.resolve(from), text);
        if (!edit) return false;
        view.dispatch(view.state.tr.insertText(text, from, to).scrollIntoView());
        make(view, edit);
        return true;
      },
      // ``` and a language, and Enter.
      handleKeyDown(view, event) {
        const { selection } = view.state;
        if (event.key !== 'Enter' || event.shiftKey || event.ctrlKey || event.altKey || event.metaKey || view.composing) return false;
        if (!(selection instanceof TextSelection) || !selection.$cursor) return false;
        const { parent, parentOffset } = selection.$cursor;
        const { nodes } = parent.type.schema;
        if (parent.type !== nodes['paragraph'] || parentOffset !== parent.content.size) return false;
        const found = FENCE.exec(parent.textBetween(0, parentOffset, null, ATOM));
        if (!found) return false;
        make(view, (tr, $at) => become(tr, $at, nodes['codeBlock']!, { language: found[1] || null }));
        return true;
      },
      handleDOMEvents: {
        // A keyboard that composes every word gives no text input of its own.
        compositionend(view) {
          setTimeout(() => {
            const { selection } = view.state;
            if (view.isDestroyed || view.composing || !(selection instanceof TextSelection) || !selection.$cursor) return;
            const edit = shortcut(selection.$cursor, '');
            if (edit) make(view, edit);
          });
          return false;
        },
      },
    },
  });
}
