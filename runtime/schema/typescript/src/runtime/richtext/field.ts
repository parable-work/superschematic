// A RichText field of a schema the runtime reads (#1348): its blocks, and
// the check validateType holds a value of it to.
import type { FieldDef } from '../validation/types';
import { translatePattern } from '../validation/pattern';
import { checkRichText, richTextMessages, type RichTextSpec } from './richtext';

type RichText = NonNullable<FieldDef['richText']>;
type Json = Record<string, unknown>;

const isObject = (value: unknown): value is Json => typeof value === 'object' && value !== null && !Array.isArray(value);
const text = (value: unknown): string => (typeof value === 'string' ? value : '');

/** Reads the blocks of the x-rich-text keyword, or of the IR's specs. */
export function readRichText(blocks: unknown): RichText {
  return {
    blocks: (Array.isArray(blocks) ? blocks : []).filter(isObject).map((block) => ({
      name: text(block.name),
      content: block.content === 'blocks' ? 'blocks' : 'none',
      attrs: isObject(block.attrs) ? block.attrs : {},
      refs: (Array.isArray(block.refs) ? block.refs : [])
        .filter(isObject)
        .map((ref) => ({ attr: text(ref.attr), table: text(ref.table) })),
    })),
  };
}

const specs = new WeakMap<RichText, RichTextSpec>();

/** The messages of a document's problems, none for one the field may hold. */
export function richTextFieldMessages(richText: RichText, value: unknown): string[] {
  let spec = specs.get(richText);
  if (spec === undefined) {
    spec = { type: 'object', 'x-rich-text': inJavaScript(richText) as RichText };
    specs.set(richText, spec);
  }
  return richTextMessages(checkRichText(value, spec));
}

/** The keyword with each pattern in JavaScript's dialect, as the check reads it. */
function inJavaScript(value: unknown): unknown {
  if (Array.isArray(value)) return value.map(inJavaScript);
  if (!isObject(value)) return value;
  return Object.fromEntries(
    Object.entries(value).map(([name, member]) => [
      name,
      name === 'pattern' && typeof member === 'string' ? translatePattern(member).source : inJavaScript(member),
    ])
  );
}
