import { Sha256, hmacSha256 } from './sha256.js';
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
Worker-compatible AES-256-GCM + SHA-256 + HKDF-HMAC-SHA256 envelopes and
blind indexes for a DB table's Encrypted<T> fields (D85, D182, #661): byte
for byte identical to fieldcrypt.ts, runtime/schema/go/fieldcrypt, and
runtime/http/rust orm::fieldcrypt (runtime/schema/testdata/fieldcrypt_parity.json),
using WebCrypto (crypto.subtle + crypto.getRandomValues) and the synchronous
pure-JS Sha256/hmacSha256 so Cloudflare Workers and browsers bundle it with
zero node: imports.
*/

const hashes = {
  sha256: (prefix: Uint8Array, raw: Uint8Array) => new Sha256().update(prefix).update(raw).digest(),
  hmac: hmacSha256,
};

/** Import keys lazily and at most once per keyring. */
function backend(): Aead<'async'> {
  const keys = new Map<Uint8Array<ArrayBuffer>, Promise<CryptoKey>>();
  function cryptoKey(raw: Uint8Array<ArrayBuffer>): Promise<CryptoKey> {
    let key = keys.get(raw);
    if (key === undefined) {
      key = crypto.subtle.importKey('raw', raw, { name: 'AES-GCM' }, false, ['encrypt', 'decrypt']);
      keys.set(raw, key);
    }
    return key;
  }
  return {
    ...hashes,
    random: size => crypto.getRandomValues(new Uint8Array(size)),
    async seal(raw, iv, additionalData, plaintext) {
      const key = await cryptoKey(raw);
      return new Uint8Array(await crypto.subtle.encrypt({ name: 'AES-GCM', iv, additionalData, tagLength: TAG_SIZE * 8 }, key, plaintext));
    },
    async open(raw, iv, additionalData, sealed) {
      const key = await cryptoKey(raw);
      return new Uint8Array(await crypto.subtle.decrypt({ name: 'AES-GCM', iv, additionalData, tagLength: TAG_SIZE * 8 }, key, sealed));
    },
    async run(start, fail) {
      try {
        const { bytes, finish } = start();
        return finish(await bytes);
      } catch (error) {
        return fail(error);
      }
    },
  };
}

/** The id of a 32-byte key: the first 8 hex digits of a SHA-256 over it. */
export function fieldKeyId(raw: Uint8Array): string {
  return keyId(hashes, raw);
}

/**
 * The keys a DB service's key secret names, backed by WebCrypto AES-256-GCM
 * and synchronous pure-JS SHA-256/HMAC-SHA256 (zero node: imports): the first
 * seals, and each opens the envelopes sealed under it. Build it with
 * parseWebFieldKeys or WebFieldKeyring.parse.
 */
export class WebFieldKeyring extends Keyring<'async'> {
  private constructor(secret: string) {
    super(secret, backend());
  }

  /** Reads comma-separated base64 keys, first one current. */
  static parse(secret: string): WebFieldKeyring {
    return new WebFieldKeyring(secret);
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
