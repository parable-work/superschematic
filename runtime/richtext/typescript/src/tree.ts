// The tree of blocks a draft keeps for a RichText field (#1348), mirrored in
// JavaScript so that reading it costs what changed: the Loro document tells
// of a change by event, the mirror takes it, and only the blocks on the way
// from the change to the root are read again.
//
// Reading never fails and never writes. A block found where it does not
// belong is wrapped or lifted, never dropped, by the rules the core reads
// the same tree by (runtime/engine/testdata/richtext/tree.json holds the
// cases both run).

import { Fragment, type Node as ProseNode, type Schema } from 'prosemirror-model';
import { LoroText, isContainer, type LoroDoc, type LoroEventBatch, type LoroTree, type TreeID } from 'loro-crdt';

import { readText, toContent } from './inline.js';
import { takeAttrs, type BlockRule, type BlockRules } from './spec.js';

const ATTR = 'a:';

/** One node of the tree, as the draft holds it. */
export interface TreeBlock {
  readonly id: TreeID;
  parent: TreeBlock | undefined;
  readonly children: TreeBlock[];
  type: unknown;
  gone: boolean;
  /** The attributes as they are stored, under their own names. */
  readonly attrs: Map<string, unknown>;
  text: LoroText | undefined;
  /** What the block shows, and what its children show with it. Undefined until it is read again. */
  shown: readonly ProseNode[] | undefined;
}

/** What a block is in the editor: the type, attributes and rule it is shown by. */
export interface Shown {
  readonly type: string;
  readonly rule: BlockRule;
  readonly attrs: Record<string, unknown>;
}

const PARAGRAPH = 'paragraph';

export class BlockTree {
  readonly tree: LoroTree;
  /** The blocks at the top of the document. */
  readonly roots: TreeBlock[] = [];
  private readonly blocks = new Map<TreeID, TreeBlock>();
  private document: ProseNode | undefined;

  constructor(
    readonly doc: LoroDoc,
    readonly field: string,
    readonly rules: BlockRules,
    readonly schema: Schema,
  ) {
    this.tree = doc.getTree(field);
    this.load();
  }

  get(id: string | null | undefined): TreeBlock | undefined {
    return id ? this.blocks.get(id as TreeID) : undefined;
  }

  /** The children of a block, or the roots. */
  childrenOf(block: TreeBlock | undefined): TreeBlock[] {
    return block ? block.children : this.roots;
  }

  /** Reads the whole tree from the Loro document, which happens once. */
  private load(): void {
    interface Shallow {
      readonly id: TreeID;
      readonly children: readonly Shallow[];
    }
    const add = (nodes: readonly Shallow[], parent: TreeBlock | undefined): void => {
      for (const node of nodes) {
        const block = this.add(node.id, parent, this.childrenOf(parent).length);
        this.readData(block);
        add(node.children, block);
      }
    };
    add(this.tree.getShallowValue() as unknown as readonly Shallow[], undefined);
  }

  private readData(block: TreeBlock): void {
    const data = this.tree.getNodeByID(block.id)?.data;
    if (data === undefined) return;
    block.type = data.get('type');
    block.gone = data.get('gone') === true;
    block.attrs.clear();
    for (const key of data.keys()) if (key.startsWith(ATTR)) this.setAttr(block, key, data.get(key));
    const text = data.get('text');
    block.text = text instanceof LoroText ? text : undefined;
  }

  private setAttr(block: TreeBlock, key: string, value: unknown): void {
    const plain = isContainer(value as never) ? (value as { toJSON(): unknown }).toJSON() : value;
    if (plain === null || plain === undefined) block.attrs.delete(key.slice(ATTR.length));
    else block.attrs.set(key.slice(ATTR.length), plain);
  }

  // The mirror's own changes. The writer calls them beside the same change
  // to the Loro tree.

  add(id: TreeID, parent: TreeBlock | undefined, index: number): TreeBlock {
    const block: TreeBlock = { id, parent, children: [], type: undefined, gone: false, attrs: new Map(), text: undefined, shown: undefined };
    this.childrenOf(parent).splice(index, 0, block);
    this.blocks.set(id, block);
    this.changed(parent);
    return block;
  }

  move(block: TreeBlock, parent: TreeBlock | undefined, index: number): void {
    this.detach(block);
    block.parent = parent;
    this.childrenOf(parent).splice(index, 0, block);
    this.changed(parent);
  }

  private detach(block: TreeBlock): void {
    const siblings = this.childrenOf(block.parent);
    const at = siblings.indexOf(block);
    if (at >= 0) siblings.splice(at, 1);
    this.changed(block.parent);
  }

  private drop(block: TreeBlock): void {
    this.detach(block);
    const forget = (gone: TreeBlock): void => {
      if (this.blocks.get(gone.id) === gone) this.blocks.delete(gone.id);
      gone.children.forEach(forget);
    };
    forget(block);
  }

  /** A block changed: it and all it stands in are read again. */
  changed(block: TreeBlock | undefined): void {
    this.document = undefined;
    for (let at = block; at !== undefined; at = at.parent) at.shown = undefined;
  }

  /** Takes a change the Loro document tells of. False when none of it is this field's. */
  apply(batch: LoroEventBatch): boolean {
    let any = false;
    const added: TreeBlock[] = [];
    for (const event of batch.events) {
      if (event.path[0] !== this.field) continue;
      if (event.diff.type === 'tree' && event.target === this.tree.id) {
        any = true;
        for (const item of event.diff.diff) {
          const block = this.blocks.get(item.target);
          if (item.action === 'delete') {
            if (block) this.drop(block);
          } else if (item.action === 'move' && block) this.move(block, this.get(item.parent), item.index);
          else {
            if (block) this.drop(block);
            added.push(this.add(item.target, this.get(item.parent), item.index));
          }
        }
        continue;
      }
      const block = this.get(String(event.path[1]));
      if (block === undefined) continue;
      if (event.diff.type === 'map' && event.path.length === 2) {
        any = true;
        for (const [key, value] of Object.entries(event.diff.updated)) {
          if (key === 'type') block.type = value;
          else if (key === 'gone') block.gone = value === true;
          else if (key === 'text') block.text = value instanceof LoroText ? value : undefined;
          else if (key.startsWith(ATTR)) this.setAttr(block, key, value);
        }
        this.changed(block);
      } else if (event.path.length > 2) {
        any = true;
        // An attribute kept in a container is no layout of ours, but it reads.
        if (String(event.path[2]).startsWith(ATTR)) this.readData(block);
        this.changed(block);
      }
    }
    for (const block of added) if (this.blocks.get(block.id) === block) this.readData(block);
    return any;
  }

  /** What a block is shown as, whatever the draft says it is. */
  shownAs(block: TreeBlock): Shown {
    const rule = block.gone ? undefined : this.rules.get(block.type);
    if (rule === undefined) return { type: PARAGRAPH, rule: this.rules.get(PARAGRAPH)!, attrs: {} };
    return { type: block.type as string, rule, attrs: takeAttrs(rule.attrs, name => block.attrs.get(name)) };
  }

  /** The text of a block that is not shown as text, which shows as a paragraph of its own. */
  strayText(block: TreeBlock): boolean {
    return block.text !== undefined && block.text.length > 0;
  }

  /** The document the tree shows. An empty one has no block. */
  read(): ProseNode {
    if (this.document === undefined) {
      const blocks = fit(this.schema, undefined, this.roots.length === 1 ? this.show(this.roots[0]!) : this.roots.flatMap(root => this.show(root)));
      this.document = this.schema.topNodeType.create(null, Fragment.fromArray(blocks));
    }
    return this.document;
  }

  /** Keeps the editor's own node as what a block shows, so the next read compares equal at a glance. */
  prime(block: TreeBlock, node: ProseNode): void {
    if (block.children.length === 0) block.shown = [node];
  }

  private show(block: TreeBlock): readonly ProseNode[] {
    if (block.shown === undefined) block.shown = this.build(block);
    return block.shown;
  }

  private build(block: TreeBlock): ProseNode[] {
    const { type, rule, attrs } = this.shownAs(block);
    const kids = block.children.length === 0 ? [] : block.children.flatMap(child => this.show(child));
    const node = (content?: Fragment): ProseNode => this.schema.node(type, { ...attrs, id: block.id }, content);
    if (rule.content === 'text') {
      const content = toContent(this.schema, readText(block.text, type === 'codeBlock'));
      if (block.gone && content.size === 0) return kids;
      return [node(content), ...kids];
    }
    if (rule.content === 'none') return [node(), ...kids];
    if (this.strayText(block)) {
      const content = toContent(this.schema, readText(block.text, false));
      if (content.size > 0) kids.unshift(this.schema.node(PARAGRAPH, null, content));
    }
    return [node(Fragment.fromArray(fit(this.schema, rule.item, kids)))];
  }
}

const isItem = (node: ProseNode): boolean => node.type.name === 'listItem' || node.type.name === 'taskItem';
const blocksOf = (node: ProseNode): readonly ProseNode[] => node.content.content;

/**
 * Makes blocks fit where they stand: in a list each is an item, wrapped in
 * one when it is not, and anywhere else an item gives way to its content.
 */
function fit(schema: Schema, item: string | undefined, blocks: readonly ProseNode[]): readonly ProseNode[] {
  if (item === undefined) return blocks.some(isItem) ? blocks.flatMap(block => (isItem(block) ? blocksOf(block) : [block])) : blocks;
  if (blocks.every(block => block.type.name === item)) return blocks;
  const wrap = (block: ProseNode): ProseNode => schema.node(item, null, block);
  return blocks.flatMap(block => (block.type.name === item ? [block] : isItem(block) ? blocksOf(block).map(wrap) : [wrap(block)]));
}
