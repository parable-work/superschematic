/** Compare Unicode code points without allocating arrays of characters.
 * This matches UTF-8 byte order for valid text, including supplementary
 * characters that sort before U+E000 in JavaScript's UTF-16 order.
 */
export function compareCodePoints(a: string, b: string): number {
  const end = Math.min(a.length, b.length);
  for (let i = 0; i < end;) {
    const x = a.codePointAt(i)!;
    const y = b.codePointAt(i)!;
    if (x !== y) return x - y;
    i += x > 0xffff ? 2 : 1;
  }
  return a.length - b.length;
}
