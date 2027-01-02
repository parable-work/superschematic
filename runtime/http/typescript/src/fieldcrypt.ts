import { createCipheriv, createDecipheriv, createHash, createHmac, randomBytes, randomUUID } from 'node:crypto';
import { revealed, type Revealable } from './secret.js';
import {
  TAG_SIZE,
  Keyring,
  isFieldKeyring,
  keyId,
  type Aead,
  type FieldKeyringLike,
  type FieldKeys,
} from './fieldcrypt-core.js';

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
} from './fieldcrypt-core.js';

/*
The envelopes and blind indexes of a DB table's Encrypted<T> fields
(D85, #661), which the repositories seal on write and open on read, byte
for byte as the Go ORM does through runtime/schema/go/fieldcrypt and the
Rust ORM through orm::fieldcrypt: a test of each reads one set of vectors
(runtime/schema/testdata/fieldcrypt_parity.json).
*/

const backend: Aead<'sync'> = {
  sha256: (prefix, raw) => createHash('sha256').update(prefix).update(raw).digest(),
  hmac: (key, data) => createHmac('sha256', key).update(data).digest(),
  random: size => randomBytes(size),
  seal(key, iv, aad, plaintext) {
    const cipher = createCipheriv('aes-256-gcm', key, iv, { authTagLength: TAG_SIZE });
    cipher.setAAD(aad);
    return Buffer.concat([cipher.update(plaintext), cipher.final(), cipher.getAuthTag()]);
  },
  open(key, iv, aad, sealed) {
    const decipher = createDecipheriv('aes-256-gcm', key, iv, { authTagLength: TAG_SIZE });
    decipher.setAAD(aad);
    decipher.setAuthTag(sealed.subarray(sealed.length - TAG_SIZE));
    return Buffer.concat([decipher.update(sealed.subarray(0, sealed.length - TAG_SIZE)), decipher.final()]);
  },
  run(start, fail) {
    try {
      const { bytes, finish } = start();
      return finish(bytes);
    } catch (error) {
      return fail(error);
    }
  },
};

/** The id of a 32-byte key: the first 8 hex digits of a SHA-256 over it. */
export function fieldKeyId(raw: Uint8Array): string {
  return keyId(backend, raw);
}

/**
 * The keys a DB service's key secret names: the first seals, and each
 * opens the envelopes sealed under it. Build it with parseFieldKeys.
 */
export class FieldKeyring extends Keyring<'sync'> {
  private constructor(secret: string) {
    super(secret, backend);
  }

  /** Reads comma-separated base64 keys, first one current. */
  static parse(secret: string): FieldKeyring {
    return new FieldKeyring(secret);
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
