// Drafts written node by node, for the trees no editor of ours would write.
import { LoroDoc, LoroText, type LoroTreeNode } from 'loro-crdt';

export interface Raw {
  readonly type?: unknown;
  readonly gone?: unknown;
  readonly text?: string | ((text: LoroText) => void);
  readonly attrs?: Record<string, unknown>;
  readonly kids?: readonly Raw[];
  /** What a cell calls this column by. */
  readonly name?: string;
  /** The column a cell is of, by its name. What names none is written as it is. */
  readonly column?: unknown;
}

export function draft(...blocks: Raw[]): LoroDoc {
  const doc = new LoroDoc();
  doc.configDefaultTextStyle({ expand: 'none' });
  const tree = doc.getTree('body');
  const names = new Map<unknown, string>();
  const cells: [LoroTreeNode, unknown][] = [];
  const add = (raw: Raw, parent?: LoroTreeNode): void => {
    const node = parent ? parent.createNode() : tree.createNode();
    if (raw.type !== undefined) node.data.set('type', raw.type as never);
    if (raw.gone !== undefined) node.data.set('gone', raw.gone as never);
    if (raw.name !== undefined) names.set(raw.name, node.id);
    if (raw.column !== undefined) cells.push([node, raw.column]);
    for (const [name, value] of Object.entries(raw.attrs ?? {})) node.data.set(`a:${name}`, value as never);
    if (raw.text !== undefined) {
      const text = node.data.setContainer('text', new LoroText());
      if (typeof raw.text === 'string') text.insert(0, raw.text);
      else raw.text(text);
    }
    for (const kid of raw.kids ?? []) add(kid, node);
  };
  blocks.forEach(raw => add(raw));
  for (const [node, column] of cells) node.data.set('column', (names.get(column) ?? column) as never);
  doc.commit();
  return doc;
}

export const para = (text: string, ...kids: Raw[]): Raw => ({ type: 'paragraph', text, kids });
export const marked =
  (insert: string, ...marks: [number, number, string, unknown][]) =>
  (text: LoroText): void => {
    text.insert(0, insert);
    for (const [start, end, key, value] of marks) text.mark({ start, end }, key, value as never);
  };

export const table = (...kids: Raw[]): Raw => ({ type: 'table', kids });
export const col = (name: string, more: Raw = {}): Raw => ({ type: 'tableColumn', name, text: '', ...more });
export const row = (...kids: Raw[]): Raw => ({ type: 'tableRow', text: '', kids });
export const cell = (column: unknown, text = '', more: Raw = {}): Raw => ({ type: 'tableCell', column, text, ...more });
