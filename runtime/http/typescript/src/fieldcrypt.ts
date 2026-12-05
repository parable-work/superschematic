import { createCipheriv, createDecipheriv, createHash, createHmac, randomBytes, randomUUID } from 'node:crypto';
import { revealed, type Revealable } from './secret.js';
import { FieldEncryptionError } from './fieldcrypt-error.js';
import {
  FIELD_BLIND_INDEX_VERSION,
  FIELD_ENVELOPE_TYPED_VERSION,
  FIELD_ENVELOPE_VERSION,
  canonicalJson,
  isFieldKeyring,
  isValidTypeTag,
  type FieldCell,
  type FieldKeyringLike,
  type FieldKeys,
  type OpenedEnvelope,
} from './fieldcrypt-web.js';

export { FieldEncryptionError, type FieldEncryptionReason } from './fieldcrypt-error.js';
export {
  FIELD_BLIND_INDEX_VERSION,
  FIELD_ENVELOPE_TYPED_VERSION,
  FIELD_ENVELOPE_VERSION,
  canonicalJson,
  isFieldKeyring,
  isValidTypeTag,
  type FieldCell,
  type FieldKeyringLike,
  type FieldKeys,
  type OpenedEnvelope,
} from './fieldcrypt-web.js';

/*
The envelopes and blind indexes of a DB table's Encrypted<T> fields
(D85, #661), which the repositories seal on write and open on read, byte
for byte as the Go ORM does through runtime/schema/go/fieldcrypt and the
Rust ORM through orm::fieldcrypt: a test of each reads one set of vectors
(runtime/schema/testdata/fieldcrypt_parity.json).
*/

const KEY_SIZE = 32;
const NONCE_SIZE = 12;
const TAG_SIZE = 16;

const BLIND_INDEX_SALT = Buffer.from('superschematic field blind-index v1', 'utf8');
const BLIND_INDEX_INFO_PREFIX = 'superschematic blind-index key\0';

function additionalData(cell: FieldCell): Buffer {
  return Buffer.from(`superschematic field ${FIELD_ENVELOPE_VERSION}\0${cell.table}\0${cell.field}\0${cell.row}`, 'utf8');
}

function additionalDataTyped(cell: FieldCell, typeTag: string): Buffer {
  return Buffer.from(`superschematic field ${FIELD_ENVELOPE_TYPED_VERSION}\0${cell.table}\0${cell.field}\0${cell.row}\0${typeTag}`, 'utf8');
}

/** The id of a 32-byte key: the first 8 hex digits of a SHA-256 over it. */
export function fieldKeyId(raw: Uint8Array): string {
  return createHash('sha256').update(Buffer.from('superschematic field key\0', 'utf8')).update(raw).digest('hex').slice(0, 8);
}

const BASE64_KEY = /^[A-Za-z0-9+/]{43}(=)?$/u;
const BASE64URL = /^[A-Za-z0-9_-]*$/u;

function decodeKey(text: string, n: number): Buffer {
  if (text === '') throw new FieldEncryptionError('bad-keys', undefined, `key ${n} is empty`);
  if (!BASE64_KEY.test(text)) throw new FieldEncryptionError('bad-keys', undefined, `key ${n} is not 32 bytes in base64`);
  const raw = Buffer.from(text, 'base64');
  if (raw.length !== KEY_SIZE || raw.toString('base64').replace(/=+$/u, '') !== text.replace(/=+$/u, '')) {
    throw new FieldEncryptionError('bad-keys', undefined, `key ${n} is not 32 bytes in base64`);
  }
  return raw;
}

function decodeBase64Url(text: string): Buffer | undefined {
  if (!BASE64URL.test(text) || text.length % 4 === 1) return undefined;
  const raw = Buffer.from(text, 'base64url');
  return raw.toString('base64url') === text ? raw : undefined;
}

function blindIndexToken(id: string, prk: Buffer, table: string, field: string, payload: Buffer): string {
  const info = Buffer.concat([Buffer.from(`${BLIND_INDEX_INFO_PREFIX}${table}\0${field}`, 'utf8'), Buffer.from([0x01])]);
  const subkey = createHmac('sha256', prk).update(info).digest();
  const mac = createHmac('sha256', subkey).update(payload).digest();
  return `${FIELD_BLIND_INDEX_VERSION}:${id}:${mac.toString('base64url')}`;
}

/**
 * The keys a DB service's key secret names: the first seals, and each
 * opens the envelopes sealed under it. Build it with parseFieldKeys.
 */
export class FieldKeyring implements FieldKeyringLike {
  readonly #keys: ReadonlyMap<string, Buffer>;
  readonly #bidxPRKs: ReadonlyMap<string, Buffer>;
  readonly #current: string;

  private constructor(keys: ReadonlyMap<string, Buffer>, prks: ReadonlyMap<string, Buffer>, current: string) {
    this.#keys = keys;
    this.#bidxPRKs = prks;
    this.#current = current;
  }

  /** Reads a key secret: one or more 32-byte keys in base64, with or without padding, separated by commas, the first the current one. */
  static parse(secret: string): FieldKeyring {
    const keys = new Map<string, Buffer>();
    const prks = new Map<string, Buffer>();
    let current = '';
    secret.split(',').forEach((part, i) => {
      const raw = decodeKey(part.trim(), i + 1);
      const id = fieldKeyId(raw);
      if (keys.has(id)) throw new FieldEncryptionError('bad-keys', undefined, `key ${i + 1} repeats the key id ${id}`);
      keys.set(id, raw);
      prks.set(id, createHmac('sha256', BLIND_INDEX_SALT).update(raw).digest());
      if (current === '') current = id;
    });
    return new FieldKeyring(keys, prks, current);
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

  /** Encrypts plaintext for cell under the current key (v1); nonce is for tests alone. */
  seal(cell: FieldCell, plaintext: string, nonce: Uint8Array = randomBytes(NONCE_SIZE)): string {
    const cipher = createCipheriv('aes-256-gcm', this.#keys.get(this.#current)!, nonce, { authTagLength: TAG_SIZE });
    cipher.setAAD(additionalData(cell));
    const sealed = Buffer.concat([cipher.update(plaintext, 'utf8'), cipher.final(), cipher.getAuthTag()]);
    return `${FIELD_ENVELOPE_VERSION}:${this.#current}:${Buffer.from(nonce).toString('base64url')}:${sealed.toString('base64url')}`;
  }

  /** Decrypts the v1 envelope of cell, under the key its id names. */
  open(cell: FieldCell, envelope: string): string {
    const parts = envelope.split(':');
    if (parts.length !== 4 || parts[0] !== FIELD_ENVELOPE_VERSION) throw new FieldEncryptionError('malformed', cell);
    const nonce = decodeBase64Url(parts[2]!);
    const sealed = decodeBase64Url(parts[3]!);
    if (!nonce || nonce.length !== NONCE_SIZE || !sealed) throw new FieldEncryptionError('malformed', cell);
    const key = this.#keys.get(parts[1]!);
    if (!key) throw new FieldEncryptionError('unknown-key', cell);
    if (sealed.length < TAG_SIZE) throw new FieldEncryptionError('decrypt', cell);
    try {
      const decipher = createDecipheriv('aes-256-gcm', key, nonce, { authTagLength: TAG_SIZE });
      decipher.setAAD(additionalData(cell));
      decipher.setAuthTag(sealed.subarray(sealed.length - TAG_SIZE));
      return Buffer.concat([decipher.update(sealed.subarray(0, sealed.length - TAG_SIZE)), decipher.final()]).toString('utf8');
    } catch {
      throw new FieldEncryptionError('decrypt', cell);
    }
  }

  /** Encrypts a canonical JSON payload tagged with typeTag for cell under the current key (v2); nonce is for tests alone. */
  sealValue(cell: FieldCell, typeTag: string, payload: string, nonce: Uint8Array = randomBytes(NONCE_SIZE)): string {
    if (!isValidTypeTag(typeTag)) throw new FieldEncryptionError('malformed', cell);
    const cipher = createCipheriv('aes-256-gcm', this.#keys.get(this.#current)!, nonce, { authTagLength: TAG_SIZE });
    cipher.setAAD(additionalDataTyped(cell, typeTag));
    const sealed = Buffer.concat([cipher.update(payload, 'utf8'), cipher.final(), cipher.getAuthTag()]);
    return `${FIELD_ENVELOPE_TYPED_VERSION}:${this.#current}:${typeTag}:${Buffer.from(nonce).toString('base64url')}:${sealed.toString('base64url')}`;
  }

  /** Decrypts a v2 typed envelope of cell, verifying its typeTag matches expectedTypeTag. */
  openValue(cell: FieldCell, expectedTypeTag: string, envelope: string): string {
    if (!isValidTypeTag(expectedTypeTag)) throw new FieldEncryptionError('malformed', cell);
    const parts = envelope.split(':');
    if (parts.length !== 5 || parts[0] !== FIELD_ENVELOPE_TYPED_VERSION || !isValidTypeTag(parts[2]!)) {
      throw new FieldEncryptionError('malformed', cell);
    }
    const nonce = decodeBase64Url(parts[3]!);
    const sealed = decodeBase64Url(parts[4]!);
    if (!nonce || nonce.length !== NONCE_SIZE || !sealed) throw new FieldEncryptionError('malformed', cell);
    if (parts[2] !== expectedTypeTag) throw new FieldEncryptionError('type-mismatch', cell);
    const key = this.#keys.get(parts[1]!);
    if (!key) throw new FieldEncryptionError('unknown-key', cell);
    if (sealed.length < TAG_SIZE) throw new FieldEncryptionError('decrypt', cell);
    try {
      const decipher = createDecipheriv('aes-256-gcm', key, nonce, { authTagLength: TAG_SIZE });
      decipher.setAAD(additionalDataTyped(cell, expectedTypeTag));
      decipher.setAuthTag(sealed.subarray(sealed.length - TAG_SIZE));
      return Buffer.concat([decipher.update(sealed.subarray(0, sealed.length - TAG_SIZE)), decipher.final()]).toString('utf8');
    } catch {
      throw new FieldEncryptionError('decrypt', cell);
    }
  }

  /** Decrypts either a v1 string envelope or a v2 typed envelope. */
  openAny(cell: FieldCell, envelope: string): OpenedEnvelope {
    if (envelope.startsWith(`${FIELD_ENVELOPE_VERSION}:`)) {
      return { payload: this.open(cell, envelope), typeTag: '' };
    }
    if (envelope.startsWith(`${FIELD_ENVELOPE_TYPED_VERSION}:`)) {
      const parts = envelope.split(':');
      if (parts.length !== 5 || !isValidTypeTag(parts[2]!)) throw new FieldEncryptionError('malformed', cell);
      return { payload: this.openValue(cell, parts[2]!, envelope), typeTag: parts[2]! };
    }
    throw new FieldEncryptionError('malformed', cell);
  }

  /** Computes the blind index token for a string field under the current key. */
  blindIndex(table: string, field: string, value: string): string {
    return blindIndexToken(this.#current, this.#bidxPRKs.get(this.#current)!, table, field, Buffer.from(value, 'utf8'));
  }

  /** Computes the blind index tokens for a string field across every key in the keyring. */
  blindIndexAll(table: string, field: string, value: string): string[] {
    const payload = Buffer.from(value, 'utf8');
    const out: string[] = [];
    for (const [id, prk] of this.#bidxPRKs) {
      out.push(blindIndexToken(id, prk, table, field, payload));
    }
    return out;
  }

  /** Computes the blind index token for a typed field under the current key. */
  blindIndexValue(table: string, field: string, typeTag: string, payload: string): string {
    if (!isValidTypeTag(typeTag)) throw new FieldEncryptionError('malformed', { table, field });
    return blindIndexToken(this.#current, this.#bidxPRKs.get(this.#current)!, table, field, Buffer.from(`${typeTag}\0${payload}`, 'utf8'));
  }

  /** Computes the blind index tokens for a typed field across every key in the keyring. */
  blindIndexValueAll(table: string, field: string, typeTag: string, payload: string): string[] {
    if (!isValidTypeTag(typeTag)) throw new FieldEncryptionError('malformed', { table, field });
    const bytes = Buffer.from(`${typeTag}\0${payload}`, 'utf8');
    const out: string[] = [];
    for (const [id, prk] of this.#bidxPRKs) {
      out.push(blindIndexToken(id, prk, table, field, bytes));
    }
    return out;
  }
}

/** Reads keys into a keyring; FieldEncryptionError('bad-keys') for a malformed secret. */
export function parseFieldKeys(keys: string | Revealable<string> | FieldKeyring): FieldKeyring;
export function parseFieldKeys(keys: FieldKeys): FieldKeyringLike;
export function parseFieldKeys(keys: FieldKeys): FieldKeyringLike {
  if (keys instanceof FieldKeyring) return keys;
  if (isFieldKeyring(keys)) return keys;
  return FieldKeyring.parse(revealed(keys));
}

/** A random version 4 UUID, hyphenated: the key the repositories give a row of a table with an encrypted field when its create leaves the key unset. */
export function newRowKey(): string {
  return randomUUID();
}
