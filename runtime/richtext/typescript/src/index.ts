// The browser half of a RichText field (#1348). The README has the whole of
// it in one example.

export { bindRichText, RichTextBinding, richTextKey, type RichTextOptions, type RichTextPluginOptions } from './binding.js';
export { commentRanges, type CommentRange, type Phrase, type TextPlace } from './comments.js';
export type { CursorPlace, CursorState, PresenceEvent, RemoteCursor, RichTextUser, SendPresence } from './cursors.js';
export { richTextKeys } from './keys.js';
export { richTextSchema, richTextSpecs } from './schema.js';
export {
  isSafeUrl,
  type CustomBlockSpec,
  type JsonSchema,
  type RichTextDocument,
  type RichTextMark,
  type RichTextNode,
  type RichTextSpec,
} from './spec.js';
export { redo, undo } from 'prosemirror-history';
