// The inline content of a block (#1348), between the three forms it has: a
// LoroText's delta in the draft, a ProseMirror fragment in the editor, and
// the one both are compared in, a string with the marks of each stretch.
// An inline atom is one U+FFFC character in all but the fragment.

import { Fragment, Mark, type Node as ProseNode, type Schema } from 'prosemirror-model';
import type { Delta, LoroText } from 'loro-crdt';

import { diffText } from './diff.js';
import { ATOM, UNSHOWN, atomRules, markRules, sameJson, takeRequired, record } from './spec.js';

/** Marks by the key the draft keeps each under: the mark's type, or comment:<thread>. */
type Marks = Readonly<Record<string, unknown>>;

interface Run {
  readonly length: number;
  readonly marks: Marks;
  /** Set on a run of one character that stands for an atom. */
  readonly atom?: { readonly type: string; readonly attrs: Record<string, unknown> };
}

/** A block's inline content as text and the marks over it. */
export interface Inline {
  readonly text: string;
  readonly runs: readonly Run[];
  /**
   * Where each character stands in the LoroText, when some of it is not
   * shown: an atom this package does not know, or a U+FFFC that is none.
   */
  readonly at?: readonly number[];
}

const COMMENT = 'comment:';
const NO_MARKS: Marks = {};
const EMPTY: Inline = { text: '', runs: [] };

/** The key a mark is kept under in a LoroText. */
function markKey(mark: Mark): string {
  return mark.type.name === 'comment' ? COMMENT + String(mark.attrs['thread']) : mark.type.name;
}

/** The attributes that have a value. A null is no value. */
export function present(attrs: Readonly<Record<string, unknown>>): Record<string, unknown> {
  const out: Record<string, unknown> = {};
  for (const [name, value] of Object.entries(attrs)) if (value !== null && value !== undefined) out[name] = value;
  return out;
}

/** What a LoroText shows. In code, comments are the only marks and a line break is its character. */
export function readText(text: LoroText | undefined, code: boolean): Inline {
  if (text === undefined || text.length === 0) return EMPTY;
  return fromDelta(text.toDelta(), code);
}

function fromDelta(delta: readonly Delta<string>[], code: boolean): Inline {
  let shown = '';
  const runs: Run[] = [];
  const at: number[] = [];
  let raw = 0;
  let hidden = false;
  const add = (piece: string, run: Omit<Run, 'length'>): void => {
    shown += piece;
    runs.push({ length: piece.length, ...run });
    for (let i = 0; i < piece.length; i++) at.push(raw++);
  };
  for (const { insert, attributes } of delta) {
    if (insert === undefined) continue;
    const marks = shownMarks(attributes, code);
    const given = record(attributes?.['atom']);
    const rules = given && atomRules(given['type']);
    const attrs = rules && takeRequired(rules, given['attrs']);
    for (const piece of insert.split(/([\uFFFC\0])/)) {
      if (piece === '') continue;
      if (piece !== ATOM && piece !== '\0') add(piece, { marks });
      else if (piece === '\0') {
        hidden = true;
        raw++;
      }
      else if (attrs !== undefined && code && given!['type'] === 'hardBreak') add('\n', { marks });
      else if (attrs !== undefined && !code) add(ATOM, { marks, atom: { type: given!['type'] as string, attrs } });
      else {
        hidden = true;
        raw++;
      }
    }
  }
  return { text: shown, runs, ...(hidden ? { at } : {}) };
}

function shownMarks(attributes: Readonly<Record<string, unknown>> | undefined, code: boolean): Marks {
  if (attributes === undefined) return NO_MARKS;
  let out: Record<string, unknown> | undefined;
  for (const [key, value] of Object.entries(attributes)) {
    if (value === null || value === undefined) continue;
    const comment = key.startsWith(COMMENT);
    const rules = key === 'comment' ? undefined : markRules(comment ? 'comment' : key);
    if (rules === undefined || (code && !comment)) continue;
    const attrs = takeRequired(rules, comment ? { thread: key.slice(COMMENT.length) } : value);
    if (attrs !== undefined) (out ??= {})[key] = comment ? {} : attrs;
  }
  return out ?? NO_MARKS;
}

/** The inline content of a block in the editor. A U+FFFC or a NUL typed or pasted as text is dropped. */
export function readContent(content: Fragment): Inline {
  let text = '';
  const runs: Run[] = [];
  content.forEach(node => {
    const marks: Record<string, unknown> = {};
    for (const mark of node.marks) marks[markKey(mark)] = mark.type.name === 'comment' ? {} : present(mark.attrs);
    if (node.isText) {
      const piece = node.text!.replace(UNSHOWN, '');
      if (piece === '') return;
      text += piece;
      runs.push({ length: piece.length, marks });
    } else {
      text += ATOM;
      runs.push({ length: 1, marks, atom: { type: node.type.name, attrs: present(node.attrs) } });
    }
  });
  return { text, runs };
}

/** The ProseMirror content of what a block shows. */
export function toContent(schema: Schema, inline: Inline): Fragment {
  const nodes: ProseNode[] = [];
  let from = 0;
  for (const run of inline.runs) {
    const marks: Mark[] = [];
    for (const [key, attrs] of Object.entries(run.marks)) {
      const comment = key.startsWith(COMMENT);
      marks.push(schema.mark(comment ? 'comment' : key, comment ? { thread: key.slice(COMMENT.length) } : (attrs as Record<string, unknown>)));
    }
    const set = Mark.setFrom(marks);
    nodes.push(
      run.atom ? schema.node(run.atom.type, run.atom.attrs, undefined, set) : schema.text(inline.text.slice(from, from + run.length), set),
    );
    from += run.length;
  }
  return Fragment.fromArray(nodes);
}

/**
 * Brings a LoroText to `want`: its text by a diff, then the marks where they
 * differ. What the text holds and does not show stays. `caret` is where the
 * cursor stands in it.
 */
export function writeText(text: LoroText, want: Inline, code: boolean, caret?: number): void {
  let have = readText(text, code);
  const changes = diffText(have.text, want.text, caret);
  for (const change of [...changes].reverse()) {
    remove(text, have, change.from, change.to);
    if (change.end > change.start) insert(text, rawIndex(have, change.from, text.length), want, change.start, change.end);
  }
  if (changes.length > 0) have = readText(text, code);
  writeMarks(text, have, want);
}

/** Empties a LoroText. */
export function clearText(text: LoroText | undefined): void {
  if (text !== undefined && text.length > 0) text.delete(0, text.length);
}

/** Where a position of the shown text stands in the LoroText. */
export function toRaw(inline: Inline, offset: number, length: number): number {
  return rawIndex(inline, offset, length);
}

/** Where a position of the LoroText stands in the shown text. */
export function fromRaw(inline: Inline, raw: number): number {
  if (inline.at === undefined) return Math.min(raw, inline.text.length);
  const at = inline.at.findIndex(one => one >= raw);
  return at < 0 ? inline.text.length : at;
}

function rawIndex(have: Inline, at: number, end: number): number {
  return have.at === undefined ? at : (have.at[at] ?? end);
}

/** Puts a piece of the wanted text in, each atom marked at once, since without its mark it is a stray character. */
function insert(text: LoroText, index: number, want: Inline, from: number, to: number): void {
  text.insert(index, want.text.slice(from, to));
  let at = 0;
  for (const run of want.runs) {
    if (at >= to) break;
    if (run.atom !== undefined && at >= from) text.mark({ start: index + at - from, end: index + at - from + 1 }, 'atom', run.atom);
    at += run.length;
  }
}

function remove(text: LoroText, have: Inline, from: number, to: number): void {
  if (have.at === undefined) {
    if (to > from) text.delete(from, to - from);
    return;
  }
  for (let end = to; end > from; ) {
    let start = end - 1;
    while (start > from && have.at[start - 1] === have.at[start]! - 1) start--;
    text.delete(have.at[start]!, end - start);
    end = start;
  }
}

interface Stretch {
  readonly from: number;
  to: number;
  readonly value: unknown;
}

function writeMarks(text: LoroText, have: Inline, want: Inline): void {
  const open = new Map<string, Stretch>();
  const write = (key: string, stretch: Stretch): void => {
    const start = rawIndex(have, stretch.from, text.length);
    const end = rawIndex(have, stretch.to - 1, text.length) + 1;
    if (stretch.value === undefined) text.unmark({ start, end }, key);
    else text.mark({ start, end }, key, stretch.value as Record<string, unknown>);
  };
  let at = 0;
  let i = 0;
  let j = 0;
  let left = have.runs[0]?.length ?? 0;
  let right = want.runs[0]?.length ?? 0;
  while (i < have.runs.length && j < want.runs.length) {
    const length = Math.min(left, right);
    const is = have.runs[i]!;
    const should = want.runs[j]!;
    const differ = new Map<string, unknown>();
    for (const key of Object.keys(is.marks)) if (!(key in should.marks)) differ.set(key, undefined);
    for (const [key, value] of Object.entries(should.marks)) if (!(key in is.marks) || !sameJson(is.marks[key], value)) differ.set(key, value);
    if (!sameJson(is.atom, should.atom)) differ.set('atom', should.atom);
    for (const [key, stretch] of open) {
      if (stretch.to === at && differ.has(key) && sameJson(differ.get(key), stretch.value)) continue;
      write(key, stretch);
      open.delete(key);
    }
    for (const [key, value] of differ) {
      const stretch = open.get(key);
      if (stretch) stretch.to = at + length;
      else open.set(key, { from: at, to: at + length, value });
    }
    at += length;
    left -= length;
    right -= length;
    if (left === 0) left = have.runs[++i]?.length ?? 0;
    if (right === 0) right = want.runs[++j]?.length ?? 0;
  }
  for (const [key, stretch] of open) write(key, stretch);
}
