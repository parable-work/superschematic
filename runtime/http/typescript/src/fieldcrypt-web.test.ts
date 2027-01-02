import { describe, expect, test } from 'bun:test';
import { readFileSync } from 'node:fs';
import { fileURLToPath } from 'node:url';
import { FieldKeyring } from './fieldcrypt';
import {
  FieldEncryptionError,
  WebFieldKeyring,
  canonicalJson,
  fieldKeyId,
  isFieldKeyring,
  newRowKey,
  parseWebFieldKeys,
} from './fieldcrypt-web';
import { parseFieldKeys as parseD1FieldKeys } from './d1';
import { SecretValue } from './secret';

/*
The Encrypted<T> envelopes (D85) the Go runtime writes (`go test
./fieldcrypt -run TestParityVectors -update` in runtime/schema/go), held
to WebFieldKeyring (WebCrypto AES-256-GCM + synchronous Sha256, zero node:
imports), and cross-checked with FieldKeyring (node:crypto).
*/

const VECTORS = fileURLToPath(new URL('../../../schema/testdata/fieldcrypt_parity.json', import.meta.url));

interface Vectors {
  readonly keyrings: { keyring: string; ids?: string[]; error?: string }[];
  readonly seals: { name: string; keyring: string; table: string; field: string; row: string; plaintext: string; nonce: string; envelope: string }[];
  readonly opens: { name: string; keyring: string | null; table: string; field: string; row: string; envelope: string; plaintext?: string; error?: string }[];
  readonly typedSeals: {
    name: string;
    keyring: string;
    table: string;
    field: string;
    row: string;
    typeTag: string;
    payload: string;
    nonce: string;
    envelope: string;
  }[];
  readonly typedOpens: {
    name: string;
    keyring: string | null;
    table: string;
    field: string;
    row: string;
    expectedTypeTag: string;
    envelope: string;
    payload?: string;
    error?: string;
  }[];
  readonly blindIndexes: {
    name: string;
    keyring: string;
    table: string;
    field: string;
    typeTag?: string;
    input?: string;
    value: string;
    current: string;
    all: string[];
  }[];
}

const vectors = JSON.parse(readFileSync(VECTORS, 'utf8')) as Vectors;

async function reasonOf(fn: () => unknown): Promise<string> {
  try {
    await fn();
    return '';
  } catch (error) {
    if (error instanceof FieldEncryptionError) return error.reason;
    throw error;
  }
}

describe('WebFieldKeyring envelopes match Go and node:crypto byte for byte (D85, D182)', () => {
  for (const k of vectors.keyrings) {
    test(`keyring ${JSON.stringify(k.keyring)}`, async () => {
      expect(await reasonOf(() => WebFieldKeyring.parse(k.keyring))).toBe(k.error ?? '');
      if (k.error) return;
      const ring = WebFieldKeyring.parse(k.keyring);
      expect(ring.currentId).toBe(k.ids![0]!);
      const ids = k.keyring.split(',').map(part => fieldKeyId(Buffer.from(part.trim(), 'base64')));
      expect(ids).toEqual(k.ids!);
    });
  }

  for (const s of vectors.seals) {
    test(`seal: ${s.name}`, async () => {
      const ring = WebFieldKeyring.parse(s.keyring);
      const cell = { table: s.table, field: s.field, row: s.row };
      expect(await ring.seal(cell, s.plaintext, Buffer.from(s.nonce, 'base64url'))).toBe(s.envelope);
      expect(await ring.open(cell, s.envelope)).toBe(s.plaintext);
    });
  }

  for (const o of vectors.opens) {
    test(`open: ${o.name}`, async () => {
      const cell = { table: o.table, field: o.field, row: o.row };
      if (o.keyring === null) {
        expect(o.error).toBe('no-keys');
        return;
      }
      const ring = WebFieldKeyring.parse(o.keyring);
      if (o.error) {
        expect(await reasonOf(() => ring.open(cell, o.envelope))).toBe(o.error);
      } else {
        expect(await ring.open(cell, o.envelope)).toBe(o.plaintext!);
      }
    });
  }

  for (const s of vectors.typedSeals) {
    test(`typed seal: ${s.name}`, async () => {
      const ring = WebFieldKeyring.parse(s.keyring);
      const cell = { table: s.table, field: s.field, row: s.row };
      expect(await ring.sealValue(cell, s.typeTag, s.payload, Buffer.from(s.nonce, 'base64url'))).toBe(s.envelope);
      expect(await ring.openValue(cell, s.typeTag, s.envelope)).toBe(s.payload);
      expect(await ring.openAny(cell, s.envelope)).toEqual({ payload: s.payload, typeTag: s.typeTag });
    });
  }

  for (const o of vectors.typedOpens) {
    test(`typed open: ${o.name}`, async () => {
      const cell = { table: o.table, field: o.field, row: o.row };
      if (o.keyring === null) {
        expect(o.error).toBe('no-keys');
        return;
      }
      const ring = WebFieldKeyring.parse(o.keyring);
      if (o.error) {
        expect(await reasonOf(() => ring.openValue(cell, o.expectedTypeTag, o.envelope))).toBe(o.error);
      } else {
        expect(await ring.openValue(cell, o.expectedTypeTag, o.envelope)).toBe(o.payload!);
      }
    });
  }

  for (const b of vectors.blindIndexes) {
    test(`blind index: ${b.name}`, () => {
      const ring = WebFieldKeyring.parse(b.keyring);
      if (b.input !== undefined) expect(canonicalJson(JSON.parse(b.input))).toBe(b.value);
      const current = b.typeTag ? ring.blindIndexValue(b.table, b.field, b.typeTag, b.value) : ring.blindIndex(b.table, b.field, b.value);
      const all = b.typeTag ? ring.blindIndexValueAll(b.table, b.field, b.typeTag, b.value) : ring.blindIndexAll(b.table, b.field, b.value);
      expect(current).toBe(b.current);
      expect(all).toEqual(b.all);
      expect(ring.isCurrentBlindIndex(current)).toBe(true);
    });
  }
});

describe('WebFieldKeyring interoperability and helpers', () => {
  const key1 = vectors.keyrings[0]!.keyring;
  const key2 = vectors.keyrings[1]!.keyring.split(',')[1]!.trim();

  test('interoperates with node:crypto FieldKeyring in both directions and across key rotation', async () => {
    const nodeRing = FieldKeyring.parse(key1);
    const webRing = WebFieldKeyring.parse(key1);
    const cell = { table: 'PlaidItem', field: 'accessToken', row: newRowKey() };

    const fromWeb = await webRing.seal(cell, 'secret-from-worker');
    expect(nodeRing.open(cell, fromWeb)).toBe('secret-from-worker');

    const fromNode = nodeRing.seal(cell, 'secret-from-bun');
    expect(await webRing.open(cell, fromNode)).toBe('secret-from-bun');

    // Rotate to key2 as current, keeping key1 for opening old envelopes.
    const rotatedWeb = parseWebFieldKeys(`${key2},${key1}`);
    const rotatedNode = FieldKeyring.parse(`${key2},${key1}`);
    expect(rotatedWeb.isCurrent(fromWeb)).toBe(false);
    expect(await rotatedWeb.open(cell, fromWeb)).toBe('secret-from-worker');
    const resealed = await rotatedWeb.seal(cell, await rotatedWeb.open(cell, fromWeb));
    expect(rotatedWeb.isCurrent(resealed)).toBe(true);
    expect(rotatedNode.open(cell, resealed)).toBe('secret-from-worker');
  });

  test('seals each value under a fresh random nonce and handles SecretValue and existing keyrings', async () => {
    const ring = parseD1FieldKeys(new SecretValue(key1));
    expect(ring).toBeInstanceOf(WebFieldKeyring);
    expect(isFieldKeyring(ring)).toBe(true);
    expect(parseWebFieldKeys(ring)).toBe(ring);

    const syncRing = FieldKeyring.parse(key1);
    expect(isFieldKeyring(syncRing)).toBe(true);
    expect(parseWebFieldKeys(syncRing)).toBe(syncRing);

    const cell = { table: 'PlaidItem', field: 'accessToken', row: newRowKey() };
    const a = await ring.seal(cell, 'secret');
    const b = await ring.seal(cell, 'secret');
    expect(a).not.toBe(b);
    expect(ring.isCurrent(a)).toBe(true);
    expect(a.startsWith(ring.currentPrefix.slice(0, -1))).toBe(true);
    expect(await ring.open(cell, b)).toBe('secret');
  });

  test('keeps sync errors and promise rejections distinct for malformed inputs', async () => {
    const cell = { table: 'Note', field: 'code', row: '1' };
    const node = FieldKeyring.parse(key1);
    const web = WebFieldKeyring.parse(key1);
    expect(() => node.open(cell, 'invalid')).toThrow(FieldEncryptionError);
    expect(() => node.seal(cell, 'x', new Uint8Array(11))).toThrow(FieldEncryptionError);
    await expect(web.open(cell, 'invalid')).rejects.toMatchObject({ reason: 'malformed' });
    await expect(web.seal(cell, 'x', new Uint8Array(11))).rejects.toMatchObject({ reason: 'malformed' });
    await expect(web.sealValue(cell, '', '42')).rejects.toMatchObject({ reason: 'malformed' });
    // A missing tag from a JavaScript caller must never select the v1 path.
    await expect(web.sealValue(cell, undefined!, '42')).rejects.toMatchObject({ reason: 'malformed' });
    const typed = node.sealValue(cell, 'number', '42');
    await expect(web.openValue(cell, 'other', typed)).rejects.toMatchObject({ reason: 'type-mismatch' });
    await expect(web.open(cell, typed)).rejects.toMatchObject({ reason: 'malformed' });
  });

  test('preserves field bytes including a leading U+FEFF in both directions', async () => {
    const cell = { table: 'Note', field: 'code', row: '1' };
    const node = FieldKeyring.parse(key1);
    const web = WebFieldKeyring.parse(key1);
    const text = '\ufeffcode';
    expect(await web.openAny(cell, node.seal(cell, text))).toEqual({ payload: text, typeTag: '' });
    expect(node.open(cell, await web.seal(cell, text))).toBe(text);
  });

  test('names the cell, never the value or the key, in its errors', async () => {
    const ring = parseWebFieldKeys(key1);
    let error: unknown;
    try {
      await ring.open({ table: 'PlaidItem', field: 'accessToken', row: 'r' }, 'access-sandbox-plain');
    } catch (e) {
      error = e;
    }
    expect(error).toBeInstanceOf(FieldEncryptionError);
    const e = error as FieldEncryptionError;
    expect([e.reason, e.table, e.field]).toEqual(['malformed', 'PlaidItem', 'accessToken']);
    expect(e.message).not.toContain('access-sandbox-plain');
    expect(await reasonOf(() => parseWebFieldKeys('not base64!'))).toBe('bad-keys');
    try {
      parseWebFieldKeys(`${key1},not base64!`);
    } catch (err) {
      expect((err as Error).message).not.toContain(key1);
    }
  });

  test('generates version 4 row keys', () => {
    expect(newRowKey()).toMatch(/^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/u);
  });
});
