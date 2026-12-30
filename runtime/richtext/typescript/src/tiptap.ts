// The same editor over Tiptap (#1348): the schema's nodes and marks as
// Tiptap extensions, and the binding's plugins as one more. They take the
// place of StarterKit, whose blocks refuse to be empty.

import { Extension, Mark, Node, type AnyExtension, type CommandProps } from '@tiptap/core';
import { redo, undo } from 'prosemirror-history';
import { keymap } from 'prosemirror-keymap';
import type { AttributeSpec, DOMOutputSpec, MarkSpec, NodeSpec } from 'prosemirror-model';
import type { Command } from 'prosemirror-state';

import type { RichTextBinding } from './binding.js';
import { richTextKeys } from './keys.js';
import { richTextSpecs } from './schema.js';
import * as tables from './tables.js';

export interface RichTextExtensionOptions {
  /** Undo and redo of one's own edits, as keys and as the commands undo and redo. Default true. */
  readonly history?: boolean;
  /** Markdown typed at the start of a line or around a phrase becomes the block or mark it stands for. Default true. */
  readonly shortcuts?: boolean;
}

declare module '@tiptap/core' {
  interface Commands<ReturnType> {
    richText: {
      /** Takes back one's own last edit. */
      undo: () => ReturnType;
      /** Makes the edit undo took back again. */
      redo: () => ReturnType;
      /** Puts an empty table in the place of an empty paragraph, or after the block the selection is in. */
      insertTable: (size?: tables.TableSize) => ReturnType;
      /** Adds an empty row above the selected cells. */
      addRowBefore: () => ReturnType;
      /** Adds an empty row below the selected cells. */
      addRowAfter: () => ReturnType;
      /** Adds an empty column to the left of the selected cells. */
      addColumnBefore: () => ReturnType;
      /** Adds an empty column to the right of the selected cells. */
      addColumnAfter: () => ReturnType;
      /** Deletes the rows of the selected cells. */
      deleteRow: () => ReturnType;
      /** Deletes the columns of the selected cells. */
      deleteColumn: () => ReturnType;
      /** Deletes the table the selection is in. */
      deleteTable: () => ReturnType;
      moveRowUp: () => ReturnType;
      moveRowDown: () => ReturnType;
      moveColumnLeft: () => ReturnType;
      moveColumnRight: () => ReturnType;
      /** Makes the first row's cells headers, or cells like the others again. */
      toggleHeaderRow: () => ReturnType;
      /** Makes each row's first cell a header, or a cell like the others again. */
      toggleHeaderColumn: () => ReturnType;
      /** Goes to the next cell. The last one gets a row after it. */
      goToNextCell: () => ReturnType;
      goToPreviousCell: () => ReturnType;
      /** Goes to the cell below, and from the last row to a paragraph after the table. */
      goToCellBelow: () => ReturnType;
      /** Adds an empty column beside the one the cursor is in, for blocks side by side. */
      addSideColumn: () => ReturnType;
      /** Takes the column the cursor is in away, and keeps its blocks in the one beside it. */
      removeSideColumn: () => ReturnType;
      /** Makes blocks side by side blocks one after another again. */
      unwrapColumns: () => ReturnType;
      /** The side the text of the selected cells' columns stands at. Null leaves it to the page. */
      setColumnAlign: (align: 'left' | 'center' | 'right' | null) => ReturnType;
      /** The width of the selected cells' columns in pixels. Null leaves it to the page. */
      setColumnWidth: (width: number | null) => ReturnType;
      /** Puts empty columns side by side, two unless it says how many. */
      insertColumns: (count?: number) => ReturnType;
    };
  }
}

/** An attribute whose value the parse rule reads. Tiptap would read it from the HTML once more, by its name. */
function attribute(name: string, spec: AttributeSpec): Record<string, unknown> {
  return {
    ...('default' in spec ? { default: spec.default } : { isRequired: true }),
    ...(spec.validate ? { validate: spec.validate } : {}),
    parseHTML: () => null,
    rendered: false,
    // Half of a block that was split is a block of its own.
    keepOnSplit: name !== 'id',
  };
}

const attributes = (spec: NodeSpec | MarkSpec): Record<string, Record<string, unknown>> =>
  Object.fromEntries(Object.entries(spec.attrs ?? {}).map(([name, one]) => [name, attribute(name, one)]));

function node(name: string, spec: NodeSpec): AnyExtension {
  const { content, marks, group, inline, atom, selectable, draggable, code, defining, isolating, linebreakReplacement, parseDOM, toDOM, leafText } = spec;
  return Node.create({
    name,
    ...(name === 'doc' ? { topNode: true } : {}),
    // Tiptap makes the first block of the schema where it needs one.
    ...(name === 'paragraph' ? { priority: 1000 } : {}),
    ...present({ content, marks, group, inline, atom, selectable, draggable, code, defining, isolating, linebreakReplacement }),
    addAttributes: () => attributes(spec),
    ...(parseDOM ? { parseHTML: () => parseDOM as never } : {}),
    ...(toDOM ? { renderHTML: ({ node: one }: { node: Parameters<typeof toDOM>[0] }): DOMOutputSpec => toDOM(one) } : {}),
    ...(leafText ? { renderText: ({ node: one }: { node: Parameters<typeof leafText>[0] }) => leafText(one) } : {}),
  } as never);
}

function mark(name: string, spec: MarkSpec): AnyExtension {
  const { inclusive, excludes, code, parseDOM, toDOM } = spec;
  return Mark.create({
    name,
    ...present({ inclusive, excludes, code }),
    addAttributes: () => attributes(spec),
    parseHTML: () => (parseDOM ?? []) as never,
    renderHTML: ({ mark: one }: { mark: Parameters<NonNullable<typeof toDOM>>[0] }) => toDOM!(one, true),
  } as never);
}

type Made = Extract<{ [Name in keyof typeof tables]: (typeof tables)[Name] extends Command ? Name : never }[keyof typeof tables], string>;
const EDITS: readonly Made[] = [
  'addRowBefore',
  'addRowAfter',
  'addColumnBefore',
  'addColumnAfter',
  'deleteRow',
  'deleteColumn',
  'deleteTable',
  'moveRowUp',
  'moveRowDown',
  'moveColumnLeft',
  'moveColumnRight',
  'toggleHeaderRow',
  'toggleHeaderColumn',
  'goToNextCell',
  'goToPreviousCell',
  'goToCellBelow',
  'addSideColumn',
  'removeSideColumn',
  'unwrapColumns',
];

const command =
  (one: Command) =>
  ({ state, dispatch }: CommandProps): boolean =>
    one(state, dispatch);

/** The edits of a table and of blocks side by side, as Tiptap's commands. */
const tableCommands = {
  ...(Object.fromEntries(EDITS.map(name => [name, () => command(tables[name])])) as Record<Made, () => (props: CommandProps) => boolean>),
  insertTable: (size?: tables.TableSize) => command(tables.insertTable(size)),
  setColumnAlign: (align: 'left' | 'center' | 'right' | null) => command(tables.setColumnAlign(align)),
  setColumnWidth: (width: number | null) => command(tables.setColumnWidth(width)),
  insertColumns: (count?: number) => command(tables.insertColumns(count)),
};

function present(fields: Record<string, unknown>): Record<string, unknown> {
  return Object.fromEntries(Object.entries(fields).filter(([, value]) => value !== undefined));
}

/**
 * The extensions of a Tiptap editor bound to a RichText field's draft. The
 * editor opens on the draft's document, so it takes no `content`.
 *
 * Give the editor nothing that edits the document on its own, such as
 * TrailingNode or UniqueID, nor a second undo history.
 */
export function richTextExtensions(binding: RichTextBinding, options: RichTextExtensionOptions = {}): AnyExtension[] {
  const specs = richTextSpecs({ blocks: binding.rules.custom });
  const withHistory = options.history !== false;
  return [
    ...Object.entries(specs.nodes).map(([name, spec]) => node(name, spec)),
    ...Object.entries(specs.marks).map(([name, spec]) => mark(name, spec)),
    Extension.create({
      name: 'richText',
      // Its keys come before Tiptap's own for the same ones.
      priority: 1000,
      onBeforeCreate() {
        this.editor.options.content = binding.document().toJSON();
      },
      addCommands() {
        if (!withHistory) return tableCommands;
        return {
          ...tableCommands,
          undo:
            () =>
            ({ state, dispatch }) =>
              undo(state, dispatch),
          redo:
            () =>
            ({ state, dispatch }) =>
              redo(state, dispatch),
        };
      },
      addProseMirrorPlugins() {
        const { 'Mod-z': _undo, 'Mod-y': _redo, 'Shift-Mod-z': _again, ...keys } = richTextKeys(this.editor.schema);
        return [...binding.plugins({ history: withHistory, keys: false, shortcuts: options.shortcuts !== false }), keymap(withHistory ? richTextKeys(this.editor.schema) : keys)];
      },
      // Tiptap's own fields for a node leave these out.
      extendNodeSchema(extension) {
        const { leafText } = specs.nodes[extension.name] ?? {};
        return leafText ? { leafText } : {};
      },
    }),
  ];
}
