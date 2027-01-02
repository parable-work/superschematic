import { describe, expect, test } from 'bun:test';
import { Buffer } from 'node:buffer';
import { parseAes256Key } from './agent-actions';
import { parseEd25519PublicKey } from './audit';
import {
  base64,
  base64url,
  decodeBase64,
  decodeBase64Any,
  decodeBase64url,
  decodeCanonicalBase64,
  decodeCanonicalBase64url,
  decodeHex,
  hex,
  isObject,
  timingSafeEqual,
} from './encoding';
import { parseFieldKeys } from './fieldcrypt';
import { parseWebFieldKeys } from './fieldcrypt-web';
import { decodeCursor, encodeCursor } from './page';
import { HttpProblem } from './problem';
import { hex as shaHex } from './sha256';

describe('portable encodings', () => {
  test('standard and URL encodings match Node across chunk boundaries and views', () => {
    const bytes = Uint8Array.from({ length: 1024 * 1024 + 4 }, (_, i) => i % 256);
    for (const length of [0, 1, 2, 3, 32767, 32768, 32769, 1024 * 1024 + 1]) {
      const view = bytes.subarray(3, 3 + length);
      const reference = Buffer.from(view);
      expect(base64(view)).toBe(reference.toString('base64'));
      expect(base64url(view)).toBe(reference.toString('base64url'));
      expect(decodeBase64(base64(view))).toEqual(view);
      expect(decodeCanonicalBase64url(base64url(view))).toEqual(view);
    }
  });

  test('standard, legacy mixed and unpadded URL alphabets stay distinct', () => {
    const bytes = Uint8Array.of(251, 255);
    expect(decodeBase64(' +/8=\n')).toEqual(bytes);
    expect(decodeBase64Any('-/8')).toEqual(bytes);
    expect(decodeBase64Any('+_8=')).toEqual(bytes);
    expect(decodeBase64url('-_8')).toEqual(bytes);
    expect(() => decodeBase64('!')).toThrow();
    expect(() => decodeBase64Any('!')).toThrow();
    for (const invalid of ['A', 'abcde', 'A A', 'AA\n', 'AA=', 'AA==', '+/8', '-/8', '+_8', '\u00e9A']) {
      expect(decodeBase64url(invalid)).toBeUndefined();
      expect(decodeCanonicalBase64url(invalid)).toBeUndefined();
    }
  });

  test('canonical standard base64 allows exact padding or none', () => {
    for (const raw of ['', 'AA==', 'AAE=', 'AQID', '+/8=']) {
      const expected = decodeBase64(raw);
      expect(decodeCanonicalBase64(raw)).toEqual(expected);
      expect(decodeCanonicalBase64(raw.replaceAll('=', ''))).toEqual(expected);
    }
    for (const invalid of ['A', 'AA=', 'AB', 'AAH=', 'AB==', 'AAA==', 'AAAA=', '-_8', ' A A ', 'AA\n', '!']) {
      expect(decodeCanonicalBase64(invalid)).toBeUndefined();
    }
  });

  test('object checks keep records and exclude null, arrays and primitives', () => {
    expect(isObject(Object.create(null))).toBe(true);
    expect(isObject({})).toBe(true);
    for (const value of [null, undefined, [], 0, true, '', () => undefined]) expect(isObject(value)).toBe(false);
  });

  test('only the canonical URL decoder requires unused bits to be zero', () => {
    for (const [canonical, other] of [['AA', 'AB'], ['AAA', 'AAB']]) {
      expect(decodeBase64url(other)).toEqual(decodeCanonicalBase64url(canonical));
      expect(decodeCanonicalBase64url(other)).toBeUndefined();
    }
    expect(encodeCursor(1)).toBe('MQ');
    expect(decodeCursor('MQ')).toBe(1);
    expect(() => decodeCursor('MR')).toThrow(HttpProblem);
  });

  test('legacy key parsers allow either alphabet and hex, field keys require canonical standard base64', () => {
    const bytes = new Uint8Array(32).fill(255);
    for (const parse of [parseAes256Key, parseEd25519PublicKey]) {
      for (const text of [base64(bytes), base64url(bytes), 'Ff'.repeat(32)]) expect(parse(text)).toEqual(bytes);
    }
    const raw = 'A'.repeat(43);
    const other = 'A'.repeat(42) + 'B';
    expect(parseAes256Key(other)).toEqual(new Uint8Array(32));
    for (const parse of [parseFieldKeys, parseWebFieldKeys]) {
      expect(() => parse(raw)).not.toThrow();
      expect(() => parse(raw + '=')).not.toThrow();
      expect(() => parse(other)).toThrow('key 1 is not 32 bytes in base64');
      expect(() => parse(base64url(bytes))).toThrow('key 1 is not 32 bytes in base64');
    }
  });

  test('hex keeps the sha256 export, case and byte boundaries', () => {
    const bytes = Uint8Array.of(0, 15, 16, 171, 255);
    expect(hex(bytes)).toBe('000f10abff');
    expect(shaHex(bytes.buffer)).toBe(hex(bytes));
    expect(hex(bytes.subarray(1, 4))).toBe('0f10ab');
    expect(decodeHex('000F10AbfF')).toEqual(bytes);
    expect(decodeHex('')).toEqual(new Uint8Array());
    for (const invalid of ['a', '0x00', '0g', '-a', ' a', 'aa\nb', '\uff10a']) {
      expect(decodeHex(invalid)).toBeUndefined();
    }
  });

  test('comparison considers every byte, length and UTF-8 encoding', () => {
    expect(timingSafeEqual('', new Uint8Array())).toBe(true);
    expect(timingSafeEqual('\u00e9', Uint8Array.of(0xc3, 0xa9))).toBe(true);
    expect(timingSafeEqual('ab', 'bb')).toBe(false);
    expect(timingSafeEqual('ab', 'ac')).toBe(false);
    expect(timingSafeEqual('a\0', 'a')).toBe(false);
    expect(timingSafeEqual(new Uint8Array(), new Uint8Array(256))).toBe(false);
  });
});
