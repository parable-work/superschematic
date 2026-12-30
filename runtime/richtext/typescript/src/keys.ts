// The keys and clicks a document needs beyond ProseMirror's base keymap
// (#1348): lists, tables, marks, line breaks, undo, a task's box and a
// toggle's button.

import { chainCommands, exitCode, toggleMark } from 'prosemirror-commands';
import { redo, undo } from 'prosemirror-history';
import { liftListItem, sinkListItem, splitListItem } from 'prosemirror-schema-list';
import { Plugin, type Command } from 'prosemirror-state';
import type { NodeType, Schema } from 'prosemirror-model';

import { tableKeys } from './tables.js';

/** Backspace at the start of an item's first block takes the item out of its list. */
const leaveList =
  (item: NodeType): Command =>
  (state, dispatch, view) => {
    const { $from, empty } = state.selection;
    if (!empty || $from.parentOffset > 0 || $from.depth < 2 || $from.node(-1).type !== item || $from.index(-1) !== 0) return false;
    return liftListItem(item)(state, dispatch, view);
  };

/** The keys of a document's schema, for prosemirror-keymap's `keymap`. */
export function richTextKeys(schema: Schema): Record<string, Command> {
  const { listItem, taskItem, hardBreak } = schema.nodes as Record<string, NodeType>;
  const { bold, italic, underline, strike, code } = schema.marks;
  const items = (make: (item: NodeType) => Command): Command => chainCommands(make(listItem!), make(taskItem!));
  const lineBreak: Command = chainCommands(exitCode, (state, dispatch) => {
    if (!state.selection.$from.parent.inlineContent) return false;
    dispatch?.(state.tr.replaceSelectionWith(hardBreak!.create()).scrollIntoView());
    return true;
  });
  const keys: Record<string, Command> = {
    Enter: chainCommands(splitListItem(listItem!), splitListItem(taskItem!, { checked: false })),
    Backspace: items(leaveList),
    Tab: items(sinkListItem),
    'Shift-Tab': items(liftListItem),
    'Shift-Enter': lineBreak,
    'Mod-b': toggleMark(bold!),
    'Mod-i': toggleMark(italic!),
    'Mod-u': toggleMark(underline!),
    'Mod-Shift-s': toggleMark(strike!),
    'Mod-e': toggleMark(code!),
    'Mod-z': undo,
    'Mod-y': redo,
    'Shift-Mod-z': redo,
  };
  // In a table a key is the table's first: a list around it has the same ones.
  for (const [key, command] of Object.entries(tableKeys)) keys[key] = keys[key] ? chainCommands(command, keys[key]) : command;
  return keys;
}

/** A click on a task's box checks it, and one on a toggle's button opens or closes it. */
export function clickPlugin(): Plugin {
  return new Plugin({
    props: {
      handleDOMEvents: {
        mousedown(view, event) {
          const target = event.target as Element | null;
          const button = target?.closest?.('[data-task-box], [data-toggle-button]');
          if (!button || !view.dom.contains(button) || !view.editable || event.button !== 0) return false;
          const $pos = view.state.doc.resolve(view.posAtDOM(button.nextElementSibling ?? button, 0));
          const name = button.hasAttribute('data-task-box') ? 'checked' : 'open';
          for (let depth = $pos.depth; depth > 0; depth--) {
            const node = $pos.node(depth);
            if (!(name in node.attrs)) continue;
            view.dispatch(view.state.tr.setNodeAttribute($pos.before(depth), name, node.attrs[name] !== true));
            event.preventDefault();
            return true;
          }
          return false;
        },
      },
    },
  });
}
