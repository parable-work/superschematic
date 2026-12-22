// The smallest edit between two texts (#1348). A write to a block's LoroText
// and a draw of someone else's edit both change only what differs, so what
// another person types beside it, and the cursor, stay where they are.

/** One change: a[from, to) becomes b[start, end). */
export interface Change {
  readonly from: number;
  readonly to: number;
  readonly start: number;
  readonly end: number;
}

const isHigh = (text: string, at: number): boolean => at >= 0 && at < text.length && text.charCodeAt(at) >= 0xd800 && text.charCodeAt(at) < 0xdc00;
const isLow = (text: string, at: number): boolean => at >= 0 && at < text.length && text.charCodeAt(at) >= 0xdc00 && text.charCodeAt(at) < 0xe000;
/** Whether a position falls inside a surrogate pair, which no edit may split. */
const splits = (text: string, at: number): boolean => isLow(text, at) && isHigh(text, at - 1);

/** Past this many pairs of words, what lies between the common ends is one change. */
const MAX_PAIRS = 40_000;

/**
 * The changes that make b of a, in order. `caret` is where the cursor stands
 * in b: of the places a repeated character may have been typed at or deleted
 * from, the one beside the cursor is taken.
 */
export function diffText(a: string, b: string, caret?: number): Change[] {
  if (a === b) return [];
  const shorter = Math.min(a.length, b.length);
  let head = 0;
  while (head < shorter && a.charCodeAt(head) === b.charCodeAt(head)) head++;
  let tail = 0;
  while (tail < shorter && a.charCodeAt(a.length - 1 - tail) === b.charCodeAt(b.length - 1 - tail)) tail++;
  if (head + tail > shorter) {
    // One text is the other with a piece put in or taken out, and the piece
    // may start anywhere from `first` to `head`.
    const first = shorter - tail;
    const inserted = b.length - shorter;
    const wanted = caret === undefined ? head : caret - inserted;
    head = Math.max(first, Math.min(head, wanted));
    tail = shorter - head;
  }
  while (head > 0 && (splits(a, head) || splits(b, head))) head--;
  while (tail > 0 && (splits(a, a.length - tail) || splits(b, b.length - tail))) tail--;
  const whole: Change = { from: head, to: a.length - tail, start: head, end: b.length - tail };
  if (whole.from === whole.to || whole.start === whole.end) return [whole];
  return diffWords(a, b, whole);
}

/** Splits a range of a text into words, runs of white space and single other characters. */
function words(text: string, from: number, to: number): string[] {
  return text.slice(from, to).match(/[\p{L}\p{N}\p{M}_]+|\s+|[^\p{L}\p{N}\p{M}_\s]/gu) ?? [];
}

/** The changes inside a range both texts differ in, word by word: two edits of one paragraph stay two. */
function diffWords(a: string, b: string, whole: Change): Change[] {
  const left = words(a, whole.from, whole.to);
  const right = words(b, whole.start, whole.end);
  if (left.length * right.length > MAX_PAIRS || left.length === 1 || right.length === 1) return [whole];
  const width = right.length + 1;
  const best = new Uint16Array((left.length + 1) * width);
  for (let i = left.length - 1; i >= 0; i--) {
    for (let j = right.length - 1; j >= 0; j--) {
      best[i * width + j] =
        left[i] === right[j] ? best[(i + 1) * width + j + 1]! + 1 : Math.max(best[(i + 1) * width + j]!, best[i * width + j + 1]!);
    }
  }
  const out: Change[] = [];
  let i = 0;
  let j = 0;
  let from = whole.from;
  let start = whole.start;
  let to = from;
  let end = start;
  const close = (): void => {
    if (to > from || end > start) out.push({ from, to, start, end });
  };
  while (i < left.length || j < right.length) {
    if (i < left.length && j < right.length && left[i] === right[j]) {
      close();
      from = to += left[i++]!.length;
      start = end += right[j++]!.length;
    } else if (j >= right.length || (i < left.length && best[(i + 1) * width + j]! >= best[i * width + j + 1]!)) to += left[i++]!.length;
    else end += right[j++]!.length;
  }
  close();
  return out;
}

/** Where a position of a stands in b. At a change's edge, `side` says which end of it. */
export function mapPosition(changes: readonly Change[], at: number, side: -1 | 1 = -1): number {
  let shift = 0;
  for (const change of changes) {
    if (at < change.from || (at === change.from && side < 0)) break;
    if (at < change.to) return Math.min(change.end, change.start + (at - change.from));
    shift = change.end - change.to;
  }
  return at + shift;
}

/**
 * Which of a list's numbers form its longest increasing run, by index: the
 * blocks that keep their place while the rest move around them.
 */
export function longestIncreasing(values: readonly number[]): Set<number> {
  const tails: number[] = [];
  const before = new Array<number>(values.length).fill(-1);
  values.forEach((value, i) => {
    let low = 0;
    let high = tails.length;
    while (low < high) {
      const mid = (low + high) >> 1;
      if (values[tails[mid]!]! < value) low = mid + 1;
      else high = mid;
    }
    if (low > 0) before[i] = tails[low - 1]!;
    tails[low] = i;
  });
  const out = new Set<number>();
  for (let i = tails.at(-1) ?? -1; i >= 0; i = before[i]!) out.add(i);
  return out;
}
