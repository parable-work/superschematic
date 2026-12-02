import { FieldEncryptionError } from './fieldcrypt-error.js';
import { revealed, type Revealable } from './secret.js';
import { Sha256, hex } from './sha256.js';

export { FieldEncryptionError, type FieldEncryptionReason } from './fieldcrypt-error.js';

/*
Worker-compatible AES-256-GCM + SHA-256 envelopes for a DB table's
Encrypted<T> fields (D85, D182): byte for byte identical to fieldcrypt.ts
and runtime/schema/go/fieldcrypt (runtime/schema/testdata/fieldcrypt_parity.json),
using WebCrypto (crypto.subtle + crypto.getRandomValues) and the synchronous
pure-JS Sha256 so Cloudflare Workers and browsers bundle it with zero node:
imports.
*/

/** The envelope's version, its first part. */
export const FIELD_ENVELOPE_VERSION = 'v1';

const KEY_SIZE = 32;
const NONCE_SIZE = 12;
const TAG_SIZE = 16;

const encoder = new TextEncoder();
const decoder = new TextDecoder();
const KEY_ID_PREFIX = encoder.encode('superschematic field key\0');

/** What an envelope is bound to: the table type and field, as the schema names them, and the row's key as text. */
export interface FieldCell {
  readonly table: string;
  readonly field: string;
  readonly row: string;
}

/**
 * A keyring that seals and opens Encrypted<T> envelopes (D85): either the
 * synchronous node:crypto FieldKeyring (./fieldcrypt) or the async WebCrypto
 * WebFieldKeyring (./fieldcrypt-web).
 */
export interface FieldKeyringLike {
  readonly currentId: string;
  readonly currentPrefix: string;
  isCurrent(envelope: string): boolean;
  seal(cell: FieldCell, plaintext: string, nonce?: Uint8Array): string | Promise<string>;
  open(cell: FieldCell, envelope: string): string | Promise<string>;
}

/** The keyring of a key secret: its text, a SecretValue of it (an env config's), or a keyring already read. */
export type FieldKeys = string | Revealable<string> | FieldKeyringLike;

/** Whether value is already a FieldKeyringLike (FieldKeyring or WebFieldKeyring). */
export function isFieldKeyring(value: unknown): value is FieldKeyringLike {
  if (typeof value !== 'object' || value === null) return false;
  const candidate = value as Partial<FieldKeyringLike>;
  return (
    typeof candidate.currentId === 'string' &&
    typeof candidate.currentPrefix === 'string' &&
    typeof candidate.isCurrent === 'function' &&
    typeof candidate.seal === 'function' &&
    typeof candidate.open === 'function'
  );
}

function additionalData(cell: FieldCell): Uint8Array<ArrayBuffer> {
  return encoder.encode(`superschematic field ${FIELD_ENVELOPE_VERSION}\0${cell.table}\0${cell.field}\0${cell.row}`);
}

/** The id of a 32-byte key: the first 8 hex digits of a SHA-256 over it. */
export function fieldKeyId(raw: Uint8Array): string {
  return hex(new Sha256().update(KEY_ID_PREFIX).update(raw).digest()).slice(0, 8);
}

const BASE64_KEY = /^[A-Za-z0-9+/]{43}(=)?$/u;
const BASE64URL = /^[A-Za-z0-9_-]*$/u;

function encodeBase64(bytes: Uint8Array): string {
  const chunks: string[] = [];
  for (let i = 0; i < bytes.length; i += 0x8000) {
    chunks.push(String.fromCharCode(...bytes.subarray(i, i + 0x8000)));
  }
  return btoa(chunks.join(''));
}

function decodeBase64(text: string): Uint8Array<ArrayBuffer> {
  const padded = text.length % 4 === 0 ? text : text + '='.repeat(4 - (text.length % 4));
  const binary = atob(padded);
  const out = new Uint8Array(binary.length);
  for (let i = 0; i < binary.length; i++) out[i] = binary.charCodeAt(i);
  return out;
}

function encodeBase64Url(bytes: Uint8Array): string {
  return encodeBase64(bytes).replace(/\+/gu, '-').replace(/\//gu, '_').replace(/=+$/u, '');
}

function decodeBase64Url(text: string): Uint8Array<ArrayBuffer> | undefined {
  if (!BASE64URL.test(text) || text.length % 4 === 1) return undefined;
  const standard = text.replace(/-/gu, '+').replace(/_/gu, '/');
  try {
    const raw = decodeBase64(standard);
    return encodeBase64Url(raw) === text ? raw : undefined;
  } catch {
    return undefined;
  }
}

function decodeKey(text: string, n: number): Uint8Array<ArrayBuffer> {
  if (text === '') throw new FieldEncryptionError('bad-keys', undefined, `key ${n} is empty`);
  if (!BASE64_KEY.test(text)) throw new FieldEncryptionError('bad-keys', undefined, `key ${n} is not 32 bytes in base64`);
  const raw = decodeBase64(text);
  if (raw.length !== KEY_SIZE || encodeBase64(raw).replace(/=+$/u, '') !== text.replace(/=+$/u, '')) {
    throw new FieldEncryptionError('bad-keys', undefined, `key ${n} is not 32 bytes in base64`);
  }
  return raw;
}

/**
 * The keys a DB service's key secret names, backed by WebCrypto AES-256-GCM
 * (zero node: imports): the first seals, and each opens the envelopes sealed
 * under it. Build it with parseWebFieldKeys or WebFieldKeyring.parse.
 */
export class WebFieldKeyring implements FieldKeyringLike {
  readonly #rawKeys: ReadonlyMap<string, Uint8Array<ArrayBuffer>>;
  readonly #cryptoKeys = new Map<string, Promise<CryptoKey>>();
  readonly #current: string;

  private constructor(keys: ReadonlyMap<string, Uint8Array<ArrayBuffer>>, current: string) {
    this.#rawKeys = keys;
    this.#current = current;
  }

  /** Reads a key secret: one or more 32-byte keys in base64, with or without padding, separated by commas, the first the current one. */
  static parse(secret: string): WebFieldKeyring {
    const keys = new Map<string, Uint8Array<ArrayBuffer>>();
    let current = '';
    secret.split(',').forEach((part, i) => {
      const raw = decodeKey(part.trim(), i + 1);
      const id = fieldKeyId(raw);
      if (keys.has(id)) throw new FieldEncryptionError('bad-keys', undefined, `key ${i + 1} repeats the key id ${id}`);
      keys.set(id, raw);
      if (current === '') current = id;
    });
    return new WebFieldKeyring(keys, current);
  }

  /** The id of the key that seals. */
  get currentId(): string {
    return this.#current;
  }

  /** The start of every envelope the current key seals, as a LIKE pattern. */
  get currentPrefix(): string {
    return `${FIELD_ENVELOPE_VERSION}:${this.#current}:%`;
  }

  /** Whether envelope was sealed under the current key. */
  isCurrent(envelope: string): boolean {
    return envelope.startsWith(`${FIELD_ENVELOPE_VERSION}:${this.#current}:`);
  }

  #cryptoKey(id: string): Promise<CryptoKey> {
    let key = this.#cryptoKeys.get(id);
    if (key === undefined) {
      const raw = this.#rawKeys.get(id)!;
      key = crypto.subtle.importKey('raw', raw, { name: 'AES-GCM' }, false, ['encrypt', 'decrypt']);
      this.#cryptoKeys.set(id, key);
    }
    return key;
  }

  /** Encrypts plaintext for cell under the current key; nonce is for tests alone. */
  async seal(cell: FieldCell, plaintext: string, nonce?: Uint8Array): Promise<string> {
    const iv = nonce === undefined ? crypto.getRandomValues(new Uint8Array(NONCE_SIZE)) : new Uint8Array(nonce);
    if (iv.length !== NONCE_SIZE) throw new FieldEncryptionError('malformed', cell);
    const key = await this.#cryptoKey(this.#current);
    const sealed = new Uint8Array(
      await crypto.subtle.encrypt(
        { name: 'AES-GCM', iv, additionalData: additionalData(cell), tagLength: TAG_SIZE * 8 },
        key,
        encoder.encode(plaintext)
      )
    );
    return `${FIELD_ENVELOPE_VERSION}:${this.#current}:${encodeBase64Url(iv)}:${encodeBase64Url(sealed)}`;
  }

  /** Decrypts the envelope of cell, under the key its id names. */
  async open(cell: FieldCell, envelope: string): Promise<string> {
    const parts = envelope.split(':');
    if (parts.length !== 4 || parts[0] !== FIELD_ENVELOPE_VERSION) throw new FieldEncryptionError('malformed', cell);
    const nonce = decodeBase64Url(parts[2]!);
    const sealed = decodeBase64Url(parts[3]!);
    if (!nonce || nonce.length !== NONCE_SIZE || !sealed) throw new FieldEncryptionError('malformed', cell);
    if (!this.#rawKeys.has(parts[1]!)) throw new FieldEncryptionError('unknown-key', cell);
    if (sealed.length < TAG_SIZE) throw new FieldEncryptionError('decrypt', cell);
    try {
      const key = await this.#cryptoKey(parts[1]!);
      const plain = await crypto.subtle.decrypt(
        { name: 'AES-GCM', iv: nonce, additionalData: additionalData(cell), tagLength: TAG_SIZE * 8 },
        key,
        sealed
      );
      return decoder.decode(plain);
    } catch {
      throw new FieldEncryptionError('decrypt', cell);
    }
  }
}

/** Reads keys into a WebCrypto keyring; FieldEncryptionError('bad-keys') for a malformed secret. */
export function parseWebFieldKeys(keys: string | Revealable<string> | WebFieldKeyring): WebFieldKeyring;
export function parseWebFieldKeys(keys: FieldKeys): FieldKeyringLike;
export function parseWebFieldKeys(keys: FieldKeys): FieldKeyringLike {
  if (keys instanceof WebFieldKeyring) return keys;
  if (isFieldKeyring(keys)) return keys;
  return WebFieldKeyring.parse(revealed(keys));
}

/** A random version 4 UUID, hyphenated: the key the repositories give a row of a table with an encrypted field when its create leaves the key unset. */
export function newRowKey(): string {
  return crypto.randomUUID();
}
