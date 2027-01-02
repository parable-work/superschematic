import { base64url, decodeCanonicalBase64, decodeCanonicalBase64url, hex } from './encoding.js';
import { FieldEncryptionError } from './fieldcrypt-error.js';
import type { Revealable } from './secret.js';

export { fieldJson as canonicalJson } from './canonicaljson.js';

/** The v1 string envelope's version, its first part. */
export const FIELD_ENVELOPE_VERSION = 'v1';

/** The v2 typed value envelope's version, its first part (#661). */
export const FIELD_ENVELOPE_TYPED_VERSION = 'v2';

/** The b1 blind index token's version, its first part (#661). */
export const FIELD_BLIND_INDEX_VERSION = 'b1';

const KEY_SIZE = 32;
const NONCE_SIZE = 12;
export const TAG_SIZE = 16;

const encoder = new TextEncoder();
// A leading U+FEFF is part of a field's value, not a file marker.
const decoder = new TextDecoder('utf-8', { ignoreBOM: true });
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
  return typeof tag === 'string' && VALID_TYPE_TAG.test(tag);
}

type Bytes = Uint8Array<ArrayBuffer>;
type Envelope = 'v1' | { typeTag: string };
type Mode = 'sync' | 'async';
type Result<M extends Mode, T> = M extends 'sync' ? T : Promise<T>;

export interface Hashes {
  sha256(prefix: Uint8Array, raw: Uint8Array): Uint8Array;
  hmac(key: Uint8Array, data: Uint8Array): Uint8Array;
}

/** Run validation inside the backend's sync or async boundary. Even
 * malformed input must reject the WebCrypto promise, never throw early. */
export interface Aead<M extends Mode> extends Hashes {
  random(size: number): Bytes;
  seal(key: Bytes, iv: Bytes, aad: Bytes, plaintext: Bytes): Result<M, Uint8Array>;
  open(key: Bytes, iv: Bytes, aad: Bytes, sealed: Bytes): Result<M, Uint8Array>;
  run<T>(start: () => { bytes: Result<M, Uint8Array>; finish(bytes: Uint8Array): T }, fail: (error: unknown) => never): Result<M, T>;
}

function additionalData(cell: FieldCell, typeTag: string): Bytes {
  const version = typeTag ? FIELD_ENVELOPE_TYPED_VERSION : FIELD_ENVELOPE_VERSION;
  const tag = typeTag ? `\0${typeTag}` : '';
  return encoder.encode(`superschematic field ${version}\0${cell.table}\0${cell.field}\0${cell.row}${tag}`);
}

/** The id of a 32-byte key: the first 8 hex digits of its domain-separated digest. */
export function keyId(hashes: Hashes, raw: Uint8Array): string {
  return hex(hashes.sha256(KEY_ID_PREFIX, raw)).slice(0, 8);
}

function decodeKey(text: string, n: number): Bytes {
  if (text === '') throw new FieldEncryptionError('bad-keys', undefined, `key ${n} is empty`);
  const raw = text.length === 43 || text.length === 44 ? decodeCanonicalBase64(text) : undefined;
  if (!raw || raw.length !== KEY_SIZE) {
    throw new FieldEncryptionError('bad-keys', undefined, `key ${n} is not 32 bytes in base64`);
  }
  return raw;
}

/** Wire format, key selection, and blind indexes shared by both entry points. */
export abstract class Keyring<M extends Mode> implements FieldKeyringLike {
  readonly #aead: Aead<M>;
  readonly #keys = new Map<string, Bytes>();
  readonly #bidxPRKs = new Map<string, Uint8Array>();
  readonly #current: string;

  protected constructor(secret: string, aead: Aead<M>) {
    this.#aead = aead;
    const parts = secret.split(',');
    for (const [i, part] of parts.entries()) {
      const raw = decodeKey(part.trim(), i + 1);
      const id = keyId(aead, raw);
      if (this.#keys.has(id)) throw new FieldEncryptionError('bad-keys', undefined, `key ${i + 1} repeats the key id ${id}`);
      this.#keys.set(id, raw);
      this.#bidxPRKs.set(id, aead.hmac(BLIND_INDEX_SALT, raw));
    }
    this.#current = this.#keys.keys().next().value!;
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

  /** Encrypts plaintext for cell under the current key (v1). Nonce is for tests alone. */
  seal(cell: FieldCell, plaintext: string, nonce?: Uint8Array): Result<M, string> {
    return this.#seal(cell, 'v1', plaintext, nonce);
  }

  /** Encrypts a canonical JSON payload tagged with typeTag (v2). Nonce is for tests alone. */
  sealValue(cell: FieldCell, typeTag: string, payload: string, nonce?: Uint8Array): Result<M, string> {
    return this.#seal(cell, { typeTag }, payload, nonce);
  }

  #seal(cell: FieldCell, format: Envelope, payload: string, nonce?: Uint8Array): Result<M, string> {
    return this.#aead.run(() => {
      if (format !== 'v1' && !isValidTypeTag(format.typeTag)) throw new FieldEncryptionError('malformed', cell);
      const iv = nonce === undefined ? this.#aead.random(NONCE_SIZE) : new Uint8Array(nonce);
      if (iv.length !== NONCE_SIZE) throw new FieldEncryptionError('malformed', cell);
      const prefix = format === 'v1'
        ? `${FIELD_ENVELOPE_VERSION}:${this.#current}`
        : `${FIELD_ENVELOPE_TYPED_VERSION}:${this.#current}:${format.typeTag}`;
      const aad = additionalData(cell, format === 'v1' ? '' : format.typeTag);
      return {
        bytes: this.#aead.seal(this.#keys.get(this.#current)!, iv, aad, encoder.encode(payload)),
        finish: sealed => `${prefix}:${base64url(iv)}:${base64url(sealed)}`,
      };
    }, error => { throw error; });
  }

  /** Decrypts the v1 envelope of cell under the key its id names. */
  open(cell: FieldCell, envelope: string): Result<M, string> {
    return this.#open(cell, envelope, 'v1', payload => payload);
  }

  /** Decrypts a v2 typed envelope after checking its type tag. */
  openValue(cell: FieldCell, expectedTypeTag: string, envelope: string): Result<M, string> {
    return this.#open(cell, envelope, { typeTag: expectedTypeTag }, payload => payload);
  }

  /** Decrypts either a v1 string envelope or a v2 typed envelope. */
  openAny(cell: FieldCell, envelope: string): Result<M, OpenedEnvelope> {
    return this.#open(cell, envelope, 'any', (payload, typeTag) => ({ payload, typeTag }));
  }

  #open<T>(
    cell: FieldCell,
    envelope: string,
    expected: Envelope | 'any',
    finish: (payload: string, typeTag: string) => T,
  ): Result<M, T> {
    return this.#aead.run(() => {
      const parts = envelope.split(':');
      const typed = parts[0] === FIELD_ENVELOPE_TYPED_VERSION;
      const tag = typed ? parts[2]! : '';
      if (typed) {
        if (
          parts.length !== 5 ||
          expected === 'v1' ||
          !isValidTypeTag(tag) ||
          (typeof expected === 'object' && !isValidTypeTag(expected.typeTag))
        ) {
          throw new FieldEncryptionError('malformed', cell);
        }
      } else if (parts[0] !== FIELD_ENVELOPE_VERSION || parts.length !== 4 || typeof expected === 'object') {
        throw new FieldEncryptionError('malformed', cell);
      }
      const iv = decodeCanonicalBase64url(parts[parts.length - 2]!);
      const sealed = decodeCanonicalBase64url(parts[parts.length - 1]!);
      if (!iv || iv.length !== NONCE_SIZE || !sealed) throw new FieldEncryptionError('malformed', cell);
      if (typeof expected === 'object' && tag !== expected.typeTag) throw new FieldEncryptionError('type-mismatch', cell);
      const key = this.#keys.get(parts[1]!);
      if (!key) throw new FieldEncryptionError('unknown-key', cell);
      if (sealed.length < TAG_SIZE) throw new FieldEncryptionError('decrypt', cell);
      return {
        bytes: this.#aead.open(key, iv, additionalData(cell, tag), sealed),
        finish: plain => finish(decoder.decode(plain), tag),
      };
    }, error => {
      if (error instanceof FieldEncryptionError) throw error;
      throw new FieldEncryptionError('decrypt', cell);
    });
  }

  #token(id: string, prk: Uint8Array, table: string, field: string, payload: Uint8Array): string {
    const info = encoder.encode(`${BLIND_INDEX_INFO_PREFIX}${table}\0${field}\x01`);
    const subkey = this.#aead.hmac(prk, info);
    const mac = this.#aead.hmac(subkey, payload);
    return `${FIELD_BLIND_INDEX_VERSION}:${id}:${base64url(mac)}`;
  }

  /** Computes the blind index token for a string field under the current key. */
  blindIndex(table: string, field: string, value: string): string {
    return this.#token(this.#current, this.#bidxPRKs.get(this.#current)!, table, field, encoder.encode(value));
  }

  /** Computes the blind index tokens for a string field across every key in the keyring. */
  blindIndexAll(table: string, field: string, value: string): string[] {
    const payload = encoder.encode(value);
    const out: string[] = [];
    for (const [id, prk] of this.#bidxPRKs) {
      out.push(this.#token(id, prk, table, field, payload));
    }
    return out;
  }

  /** Computes the blind index token for a typed field under the current key. */
  blindIndexValue(table: string, field: string, typeTag: string, payload: string): string {
    if (!isValidTypeTag(typeTag)) throw new FieldEncryptionError('malformed', { table, field });
    return this.#token(this.#current, this.#bidxPRKs.get(this.#current)!, table, field, encoder.encode(`${typeTag}\0${payload}`));
  }

  /** Computes the blind index tokens for a typed field across every key in the keyring. */
  blindIndexValueAll(table: string, field: string, typeTag: string, payload: string): string[] {
    if (!isValidTypeTag(typeTag)) throw new FieldEncryptionError('malformed', { table, field });
    const bytes = encoder.encode(`${typeTag}\0${payload}`);
    const out: string[] = [];
    for (const [id, prk] of this.#bidxPRKs) {
      out.push(this.#token(id, prk, table, field, bytes));
    }
    return out;
  }
}
