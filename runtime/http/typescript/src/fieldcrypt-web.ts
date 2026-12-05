import { FieldEncryptionError } from './fieldcrypt-error.js';
import { revealed, type Revealable } from './secret.js';
import { Sha256, hex, hmacSha256 } from './sha256.js';

export { FieldEncryptionError, type FieldEncryptionReason } from './fieldcrypt-error.js';

/*
Worker-compatible AES-256-GCM + SHA-256 + HKDF-HMAC-SHA256 envelopes and
blind indexes for a DB table's Encrypted<T> fields (D85, D182, #661): byte
for byte identical to fieldcrypt.ts, runtime/schema/go/fieldcrypt, and
runtime/http/rust orm::fieldcrypt (runtime/schema/testdata/fieldcrypt_parity.json),
using WebCrypto (crypto.subtle + crypto.getRandomValues) and the synchronous
pure-JS Sha256/hmacSha256 so Cloudflare Workers and browsers bundle it with
zero node: imports.
*/

/** The v1 string envelope's version, its first part. */
export const FIELD_ENVELOPE_VERSION = 'v1';

/** The v2 typed value envelope's version, its first part (#661). */
export const FIELD_ENVELOPE_TYPED_VERSION = 'v2';

/** The b1 blind index token's version, its first part (#661). */
export const FIELD_BLIND_INDEX_VERSION = 'b1';

const KEY_SIZE = 32;
const NONCE_SIZE = 12;
const TAG_SIZE = 16;

const encoder = new TextEncoder();
const decoder = new TextDecoder();
const KEY_ID_PREFIX = encoder.encode('superschematic field key\0');
const BLIND_INDEX_SALT = encoder.encode('superschematic field blind-index v1');
const BLIND_INDEX_INFO_PREFIX = 'superschematic blind-index key\0';
const VALID_TYPE_TAG = /^[A-Za-z0-9._-]+$/u;

/** What an envelope is bound to: the table type and field, as the schema names them, and the row's key as text. */
export interface FieldCell {
  readonly table: string;
  readonly field: string;
  readonly row: string;
}

/** Result of opening an envelope of either v1 (typeTag === '') or v2. */
export interface OpenedEnvelope {
  readonly payload: string;
  readonly typeTag: string;
}

/**
 * A keyring that seals and opens Encrypted<T> envelopes (D85, #661) and
 * derives blind indexes: either the synchronous node:crypto FieldKeyring
 * (./fieldcrypt) or the async WebCrypto WebFieldKeyring (./fieldcrypt-web).
 */
export interface FieldKeyringLike {
  readonly currentId: string;
  readonly currentPrefix: string;
  readonly currentValuePrefix?: string;
  isCurrent(envelope: string): boolean;
  isCurrentBlindIndex?(token: string): boolean;
  seal(cell: FieldCell, plaintext: string, nonce?: Uint8Array): string | Promise<string>;
  open(cell: FieldCell, envelope: string): string | Promise<string>;
  sealValue?(cell: FieldCell, typeTag: string, payload: string, nonce?: Uint8Array): string | Promise<string>;
  openValue?(cell: FieldCell, expectedTypeTag: string, envelope: string): string | Promise<string>;
  openAny?(cell: FieldCell, envelope: string): OpenedEnvelope | Promise<OpenedEnvelope>;
  blindIndex?(table: string, field: string, value: string): string;
  blindIndexAll?(table: string, field: string, value: string): string[];
  blindIndexValue?(table: string, field: string, typeTag: string, canonicalJson: string): string;
  blindIndexValueAll?(table: string, field: string, typeTag: string, canonicalJson: string): string[];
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

/** Whether tag is a valid v2 envelope type tag. */
export function isValidTypeTag(tag: string): boolean {
  return tag.length > 0 && VALID_TYPE_TAG.test(tag);
}

/** Canonical compact JSON with sorted object keys, matching Go and Rust (#661). */
export function canonicalJson(value: unknown): string {
  if (value === null) return 'null';
  if (typeof value === 'boolean') return value ? 'true' : 'false';
  if (typeof value === 'number') {
    if (!Number.isFinite(value)) throw new RangeError('canonicalJson: non-finite number');
    return Object.is(value, -0) ? '0' : JSON.stringify(value);
  }
  if (typeof value === 'string') return JSON.stringify(value);
  if (typeof value === 'bigint') return value.toString();
  if (value instanceof Date) return JSON.stringify(value.toISOString());
  if (Array.isArray(value)) {
    return `[${value.map(item => canonicalJson(item === undefined ? null : item)).join(',')}]`;
  }
  if (typeof value === 'object') {
    const obj = value as Record<string, unknown>;
    if (typeof (obj as { toJSON?: () => unknown }).toJSON === 'function') {
      return canonicalJson((obj as { toJSON: () => unknown }).toJSON());
    }
    const keys = Object.keys(obj)
      .filter(k => obj[k] !== undefined)
      .sort();
    return `{${keys.map(k => `${JSON.stringify(k)}:${canonicalJson(obj[k])}`).join(',')}}`;
  }
  throw new TypeError(`canonicalJson: unsupported value of type ${typeof value}`);
}

function additionalData(cell: FieldCell): Uint8Array<ArrayBuffer> {
  return encoder.encode(`superschematic field ${FIELD_ENVELOPE_VERSION}\0${cell.table}\0${cell.field}\0${cell.row}`);
}

function additionalDataTyped(cell: FieldCell, typeTag: string): Uint8Array<ArrayBuffer> {
  return encoder.encode(`superschematic field ${FIELD_ENVELOPE_TYPED_VERSION}\0${cell.table}\0${cell.field}\0${cell.row}\0${typeTag}`);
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

function blindIndexToken(id: string, prk: Uint8Array, table: string, field: string, payload: Uint8Array): string {
  const infoText = encoder.encode(`${BLIND_INDEX_INFO_PREFIX}${table}\0${field}`);
  const info = new Uint8Array(infoText.length + 1);
  info.set(infoText);
  info[infoText.length] = 0x01;
  const subkey = hmacSha256(prk, info);
  const mac = hmacSha256(subkey, payload);
  return `${FIELD_BLIND_INDEX_VERSION}:${id}:${encodeBase64Url(mac)}`;
}

/**
 * The keys a DB service's key secret names, backed by WebCrypto AES-256-GCM
 * and synchronous pure-JS SHA-256/HMAC-SHA256 (zero node: imports): the first
 * seals, and each opens the envelopes sealed under it. Build it with
 * parseWebFieldKeys or WebFieldKeyring.parse.
 */
export class WebFieldKeyring implements FieldKeyringLike {
  readonly #rawKeys: ReadonlyMap<string, Uint8Array<ArrayBuffer>>;
  readonly #bidxPRKs: ReadonlyMap<string, Uint8Array>;
  readonly #cryptoKeys = new Map<string, Promise<CryptoKey>>();
  readonly #current: string;

  private constructor(
    keys: ReadonlyMap<string, Uint8Array<ArrayBuffer>>,
    prks: ReadonlyMap<string, Uint8Array>,
    current: string
  ) {
    this.#rawKeys = keys;
    this.#bidxPRKs = prks;
    this.#current = current;
  }

  /** Reads a key secret: one or more 32-byte keys in base64, with or without padding, separated by commas, the first the current one. */
  static parse(secret: string): WebFieldKeyring {
    const keys = new Map<string, Uint8Array<ArrayBuffer>>();
    const prks = new Map<string, Uint8Array>();
    let current = '';
    secret.split(',').forEach((part, i) => {
      const raw = decodeKey(part.trim(), i + 1);
      const id = fieldKeyId(raw);
      if (keys.has(id)) throw new FieldEncryptionError('bad-keys', undefined, `key ${i + 1} repeats the key id ${id}`);
      keys.set(id, raw);
      prks.set(id, hmacSha256(BLIND_INDEX_SALT, raw));
      if (current === '') current = id;
    });
    return new WebFieldKeyring(keys, prks, current);
  }

  /** The id of the key that seals. */
  get currentId(): string {
    return this.#current;
  }

  /** The start of every v1 envelope the current key seals, as a LIKE pattern. */
  get currentPrefix(): string {
    return `${FIELD_ENVELOPE_VERSION}:${this.#current}:%`;
  }

  /** The start of every v2 typed envelope the current key seals, as a LIKE pattern. */
  get currentValuePrefix(): string {
    return `${FIELD_ENVELOPE_TYPED_VERSION}:${this.#current}:%`;
  }

  /** Whether envelope (v1 or v2) was sealed under the current key. */
  isCurrent(envelope: string): boolean {
    return (
      envelope.startsWith(`${FIELD_ENVELOPE_VERSION}:${this.#current}:`) ||
      envelope.startsWith(`${FIELD_ENVELOPE_TYPED_VERSION}:${this.#current}:`)
    );
  }

  /** Whether blind index token was derived under the current key. */
  isCurrentBlindIndex(token: string): boolean {
    return token.startsWith(`${FIELD_BLIND_INDEX_VERSION}:${this.#current}:`);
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

  /** Encrypts plaintext for cell under the current key (v1); nonce is for tests alone. */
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

  /** Decrypts the v1 envelope of cell, under the key its id names. */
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

  /** Encrypts a canonical JSON payload tagged with typeTag for cell under the current key (v2); nonce is for tests alone. */
  async sealValue(cell: FieldCell, typeTag: string, payload: string, nonce?: Uint8Array): Promise<string> {
    if (!isValidTypeTag(typeTag)) throw new FieldEncryptionError('malformed', cell);
    const iv = nonce === undefined ? crypto.getRandomValues(new Uint8Array(NONCE_SIZE)) : new Uint8Array(nonce);
    if (iv.length !== NONCE_SIZE) throw new FieldEncryptionError('malformed', cell);
    const key = await this.#cryptoKey(this.#current);
    const sealed = new Uint8Array(
      await crypto.subtle.encrypt(
        { name: 'AES-GCM', iv, additionalData: additionalDataTyped(cell, typeTag), tagLength: TAG_SIZE * 8 },
        key,
        encoder.encode(payload)
      )
    );
    return `${FIELD_ENVELOPE_TYPED_VERSION}:${this.#current}:${typeTag}:${encodeBase64Url(iv)}:${encodeBase64Url(sealed)}`;
  }

  /** Decrypts a v2 typed envelope of cell, verifying its typeTag matches expectedTypeTag. */
  async openValue(cell: FieldCell, expectedTypeTag: string, envelope: string): Promise<string> {
    if (!isValidTypeTag(expectedTypeTag)) throw new FieldEncryptionError('malformed', cell);
    const parts = envelope.split(':');
    if (parts.length !== 5 || parts[0] !== FIELD_ENVELOPE_TYPED_VERSION || !isValidTypeTag(parts[2]!)) {
      throw new FieldEncryptionError('malformed', cell);
    }
    const nonce = decodeBase64Url(parts[3]!);
    const sealed = decodeBase64Url(parts[4]!);
    if (!nonce || nonce.length !== NONCE_SIZE || !sealed) throw new FieldEncryptionError('malformed', cell);
    if (parts[2] !== expectedTypeTag) throw new FieldEncryptionError('type-mismatch', cell);
    if (!this.#rawKeys.has(parts[1]!)) throw new FieldEncryptionError('unknown-key', cell);
    if (sealed.length < TAG_SIZE) throw new FieldEncryptionError('decrypt', cell);
    try {
      const key = await this.#cryptoKey(parts[1]!);
      const plain = await crypto.subtle.decrypt(
        { name: 'AES-GCM', iv: nonce, additionalData: additionalDataTyped(cell, expectedTypeTag), tagLength: TAG_SIZE * 8 },
        key,
        sealed
      );
      return decoder.decode(plain);
    } catch {
      throw new FieldEncryptionError('decrypt', cell);
    }
  }

  /** Decrypts either a v1 string envelope or a v2 typed envelope. */
  async openAny(cell: FieldCell, envelope: string): Promise<OpenedEnvelope> {
    if (envelope.startsWith(`${FIELD_ENVELOPE_VERSION}:`)) {
      return { payload: await this.open(cell, envelope), typeTag: '' };
    }
    if (envelope.startsWith(`${FIELD_ENVELOPE_TYPED_VERSION}:`)) {
      const parts = envelope.split(':');
      if (parts.length !== 5 || !isValidTypeTag(parts[2]!)) throw new FieldEncryptionError('malformed', cell);
      return { payload: await this.openValue(cell, parts[2]!, envelope), typeTag: parts[2]! };
    }
    throw new FieldEncryptionError('malformed', cell);
  }

  /** Computes the blind index token for a string field under the current key. */
  blindIndex(table: string, field: string, value: string): string {
    return blindIndexToken(this.#current, this.#bidxPRKs.get(this.#current)!, table, field, encoder.encode(value));
  }

  /** Computes the blind index tokens for a string field across every key in the keyring. */
  blindIndexAll(table: string, field: string, value: string): string[] {
    const payload = encoder.encode(value);
    const out: string[] = [];
    for (const [id, prk] of this.#bidxPRKs) {
      out.push(blindIndexToken(id, prk, table, field, payload));
    }
    return out;
  }

  /** Computes the blind index token for a typed field under the current key. */
  blindIndexValue(table: string, field: string, typeTag: string, payload: string): string {
    if (!isValidTypeTag(typeTag)) throw new FieldEncryptionError('malformed', { table, field });
    return blindIndexToken(this.#current, this.#bidxPRKs.get(this.#current)!, table, field, encoder.encode(`${typeTag}\0${payload}`));
  }

  /** Computes the blind index tokens for a typed field across every key in the keyring. */
  blindIndexValueAll(table: string, field: string, typeTag: string, payload: string): string[] {
    if (!isValidTypeTag(typeTag)) throw new FieldEncryptionError('malformed', { table, field });
    const bytes = encoder.encode(`${typeTag}\0${payload}`);
    const out: string[] = [];
    for (const [id, prk] of this.#bidxPRKs) {
      out.push(blindIndexToken(id, prk, table, field, bytes));
    }
    return out;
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
