/** Shared binary encodings for Node, browsers, and Workers. */

const CHUNK_SIZE = 0x8000;

/** Standard base64, with padding. Bound each spread even for large files. */
export function base64(bytes: Uint8Array): string {
  const chunks: string[] = [];
  for (let i = 0; i < bytes.length; i += CHUNK_SIZE) {
    chunks.push(String.fromCharCode(...bytes.subarray(i, i + CHUNK_SIZE)));
  }
  return btoa(chunks.join(''));
}

/** Standard base64 with atob's padding and whitespace rules. Throws on invalid input. */
export function decodeBase64(text: string): Uint8Array<ArrayBuffer> {
  const binary = atob(text);
  const bytes = new Uint8Array(binary.length);
  for (let i = 0; i < binary.length; i++) bytes[i] = binary.charCodeAt(i);
  return bytes;
}

/**
 * Canonical standard base64, with its padding either present or omitted.
 * Reject mixed alphabets, whitespace, partial padding and nonzero tail bits.
 */
export function decodeCanonicalBase64(text: string): Uint8Array<ArrayBuffer> | undefined {
  if (!/^[A-Za-z0-9+/]*={0,2}$/u.test(text) || text.length % 4 === 1) return undefined;
  if (text.endsWith('=') && text.length % 4 !== 0) return undefined;
  const padded = text + '='.repeat((4 - text.length % 4) % 4);
  const bytes = decodeBase64(padded);
  return base64(bytes) === padded ? bytes : undefined;
}

/** Unpadded URL-safe base64. */
export function base64url(bytes: Uint8Array): string {
  return base64(bytes).replaceAll('+', '-').replaceAll('/', '_').replace(/=+$/u, '');
}

/** Legacy keys and envelopes accept either alphabet and optional padding. */
export function decodeBase64Any(text: string): Uint8Array<ArrayBuffer> {
  return decodeBase64(text.replaceAll('-', '+').replaceAll('_', '/') + '='.repeat((4 - text.length % 4) % 4));
}

/** Accept only unpadded URL-safe characters. Ignore unused bits in the final digit. */
export function decodeBase64url(text: string): Uint8Array<ArrayBuffer> | undefined {
  if (!/^[A-Za-z0-9_-]*$/u.test(text) || text.length % 4 === 1) return undefined;
  return decodeBase64Any(text);
}

/** Require the unique spelling emitted by base64url, including zero unused bits. */
export function decodeCanonicalBase64url(text: string): Uint8Array<ArrayBuffer> | undefined {
  const bytes = decodeBase64url(text);
  return bytes && base64url(bytes) === text ? bytes : undefined;
}

const HEX = Array.from({ length: 256 }, (_, byte) => byte.toString(16).padStart(2, '0'));

/** Lowercase hexadecimal, two characters per byte. */
export function hex(bytes: Uint8Array | ArrayBuffer): string {
  return Array.from(bytes instanceof Uint8Array ? bytes : new Uint8Array(bytes), byte => HEX[byte]).join('');
}

/** A sequence of complete hex pairs, accepting either case and no prefix. */
export function decodeHex(text: string): Uint8Array<ArrayBuffer> | undefined {
  if (text.length % 2 !== 0 || !/^[0-9a-fA-F]*$/u.test(text)) return undefined;
  const bytes = new Uint8Array(text.length / 2);
  for (let i = 0; i < bytes.length; i++) bytes[i] = Number.parseInt(text.slice(i * 2, i * 2 + 2), 16);
  return bytes;
}

const utf8 = new TextEncoder();

/** Compare UTF-8 strings or bytes through the longer input, without stopping
 * at a differing byte. JavaScript engines cannot guarantee constant timing.
 */
export function timingSafeEqual(a: string | Uint8Array, b: string | Uint8Array): boolean {
  const left = typeof a === 'string' ? utf8.encode(a) : a;
  const right = typeof b === 'string' ? utf8.encode(b) : b;
  let diff = Number(left.length !== right.length);
  const length = Math.max(left.length, right.length);
  for (let i = 0; i < length; i++) diff |= (left[i] ?? 0) ^ (right[i] ?? 0);
  return diff === 0;
}

// The independent rules handler also uses this predicate. Its contract
// copies formula-evaluation.ts as a standalone, dependency-free module.
export { isObject } from './formula-evaluation.js';
