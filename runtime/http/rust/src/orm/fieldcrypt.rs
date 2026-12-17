//! The envelopes and blind indexes of a DB table's `Encrypted<T>` fields
//! (D85, #661), which the repositories seal on write and open on read, byte
//! for byte as the Go ORM does through `runtime/schema/go/fieldcrypt` and the
//! TypeScript repositories through `fieldcrypt.ts` / `fieldcrypt-web.ts`: a
//! test of each reads one set of vectors
//! (`runtime/schema/testdata/fieldcrypt_parity.json`).
//!
//! A string value is sealed with AES-256-GCM under the keyring's current key,
//! with a random 12-byte nonce, and stored as
//!
//! ```text
//! v1:<key id>:<nonce>:<ciphertext and tag>
//! ```
//!
//! A typed (non-string) value is serialized as canonical JSON and stored as
//!
//! ```text
//! v2:<key id>:<type tag>:<nonce>:<ciphertext and tag>
//! ```
//!
//! the nonce and ciphertext in unpadded base64url. The additional data binds
//! it to its cell (the table type, the field, and the row's key as text, plus
//! the type tag for v2), so a ciphertext copied to another row, column, or
//! type does not open.
//!
//! A `@blindIndex` field stores a deterministic keyed digest:
//!
//! ```text
//! b1:<key id>:<hmac-sha256 in unpadded base64url>
//! ```
//!
//! derived via HKDF-SHA256 per `(table, field)` from each key in the keyring.

use std::fmt;

use aws_lc_rs::aead::{Aad, LessSafeKey, Nonce, UnboundKey, AES_256_GCM};
use aws_lc_rs::digest::{digest, SHA256};
use aws_lc_rs::hmac;
use aws_lc_rs::rand::{SecureRandom, SystemRandom};
use base64::engine::general_purpose::{STANDARD, STANDARD_NO_PAD, URL_SAFE_NO_PAD};
use base64::Engine;
use serde_json::Value;

use super::{FieldCell, FieldKeys};

/// The v1 string envelope's version, its first part.
pub const VERSION: &str = "v1";

/// The v2 typed envelope's version, its first part (#661).
pub const VERSION_TYPED: &str = "v2";

/// The b1 blind index token's version, its first part (#661).
pub const BLIND_INDEX_VERSION: &str = "b1";

/// The length of a key in bytes, AES-256's.
pub const KEY_SIZE: usize = 32;

/// The length of a nonce in bytes, GCM's standard one.
pub const NONCE_SIZE: usize = 12;

const BLIND_INDEX_SALT: &[u8] = b"superschematic field blind-index v1";
const BLIND_INDEX_INFO_PREFIX: &str = "superschematic blind-index key\0";

/// Why a seal or an open failed, as the Go and TypeScript runtimes name
/// it.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Reason {
    /// A key secret that is not one or more 32-byte keys in base64,
    /// separated by commas.
    BadKeys,
    /// An envelope sealed under a key the keyring does not hold: a wrong
    /// key secret, or an old key rotated out too soon.
    UnknownKey,
    /// An envelope that does not open under its key for its cell: changed,
    /// or copied from another row or column.
    Decrypt,
    /// A value that is no envelope.
    Malformed,
    /// A typed envelope whose type tag does not match the field's declared type (#661).
    TypeMismatch,
    /// A value the system could not seal: it gave no randomness for a
    /// nonce.
    Seal,
}

impl Reason {
    /// The reason as the parity vectors name it.
    pub fn as_str(self) -> &'static str {
        match self {
            Reason::BadKeys => "bad-keys",
            Reason::UnknownKey => "unknown-key",
            Reason::Decrypt => "decrypt",
            Reason::Malformed => "malformed",
            Reason::TypeMismatch => "type-mismatch",
            Reason::Seal => "seal",
        }
    }

    fn text(self) -> &'static str {
        match self {
            Reason::BadKeys => {
                "the field keys are not one or more 32-byte keys in base64, separated by commas"
            }
            Reason::UnknownKey => "no field key has the envelope's key id",
            Reason::Decrypt => "the envelope does not open for its row and column",
            Reason::Malformed => "the value is no field envelope",
            Reason::TypeMismatch => "the envelope's type tag does not match the field's type",
            Reason::Seal => "the value could not be sealed",
        }
    }
}

/// A seal's or an open's failure: its reason and, for a key secret, which
/// key. It never carries a value or a key.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct FieldEncryptionError {
    /// Why it failed.
    pub reason: Reason,
    detail: String,
}

impl FieldEncryptionError {
    fn new(reason: Reason) -> Self {
        Self {
            reason,
            detail: String::new(),
        }
    }

    fn bad_keys(detail: String) -> Self {
        Self {
            reason: Reason::BadKeys,
            detail,
        }
    }
}

impl fmt::Display for FieldEncryptionError {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str(self.reason.text())?;
        if !self.detail.is_empty() {
            write!(f, ": {}", self.detail)?;
        }
        Ok(())
    }
}

impl std::error::Error for FieldEncryptionError {}

/// The id of a 32-byte key: the first 8 hex digits of a SHA-256 over it.
pub fn field_key_id(raw: &[u8]) -> String {
    let mut input = b"superschematic field key\0".to_vec();
    input.extend_from_slice(raw);
    let sum = digest(&SHA256, &input);
    sum.as_ref()[..4]
        .iter()
        .map(|byte| format!("{byte:02x}"))
        .collect()
}

/// Whether `tag` is a valid v2 envelope type tag.
pub fn is_valid_type_tag(tag: &str) -> bool {
    !tag.is_empty()
        && tag
            .bytes()
            .all(|b| b.is_ascii_alphanumeric() || matches!(b, b'.' | b'_' | b'-'))
}

/// Serializes `value` to compact canonical JSON with sorted object keys,
/// matching Go and TypeScript byte for byte (#661).
pub fn canonical_json(value: &Value) -> Result<String, String> {
    let mut out = String::new();
    write_canonical_json(&mut out, value)?;
    Ok(out)
}

fn write_canonical_json(out: &mut String, value: &Value) -> Result<(), String> {
    match value {
        Value::Null => out.push_str("null"),
        Value::Bool(b) => out.push_str(if *b { "true" } else { "false" }),
        Value::Number(n) => {
            if let Some(i) = n.as_i64() {
                out.push_str(&i.to_string());
            } else if let Some(u) = n.as_u64() {
                out.push_str(&u.to_string());
            } else if let Some(f) = n.as_f64() {
                if !f.is_finite() {
                    return Err("canonical_json: non-finite number".to_owned());
                }
                if f == 0.0 {
                    out.push('0');
                } else if f.fract() == 0.0 && f.abs() < 9007199254740992.0 {
                    out.push_str(&(f as i64).to_string());
                } else {
                    out.push_str(&serde_json::to_string(n).map_err(|e| e.to_string())?);
                }
            } else {
                out.push_str(&n.to_string());
            }
        }
        Value::String(s) => {
            out.push_str(&serde_json::to_string(s).map_err(|e| e.to_string())?);
        }
        Value::Array(items) => {
            out.push('[');
            for (i, item) in items.iter().enumerate() {
                if i > 0 {
                    out.push(',');
                }
                write_canonical_json(out, item)?;
            }
            out.push(']');
        }
        Value::Object(map) => {
            let mut keys: Vec<&String> = map.keys().collect();
            keys.sort();
            out.push('{');
            for (i, key) in keys.iter().enumerate() {
                if i > 0 {
                    out.push(',');
                }
                out.push_str(&serde_json::to_string(key).map_err(|e| e.to_string())?);
                out.push(':');
                write_canonical_json(out, &map[*key])?;
            }
            out.push('}');
        }
    }
    Ok(())
}

fn additional_data(cell: FieldCell<'_>) -> Vec<u8> {
    format!(
        "superschematic field {VERSION}\0{}\0{}\0{}",
        cell.table, cell.field, cell.row
    )
    .into_bytes()
}

fn additional_data_typed(cell: FieldCell<'_>, type_tag: &str) -> Vec<u8> {
    format!(
        "superschematic field {VERSION_TYPED}\0{}\0{}\0{}\0{type_tag}",
        cell.table, cell.field, cell.row
    )
    .into_bytes()
}

/// The 32 bytes of key `n` of a secret: base64 of the standard alphabet,
/// padded or not, with no stray bits, as the Go runtime reads it.
fn decode_key(text: &str, n: usize) -> Result<Vec<u8>, FieldEncryptionError> {
    if text.is_empty() {
        return Err(FieldEncryptionError::bad_keys(format!("key {n} is empty")));
    }
    let decoded = if text.ends_with('=') {
        STANDARD.decode(text)
    } else {
        STANDARD_NO_PAD.decode(text)
    };
    match decoded {
        Ok(raw) if raw.len() == KEY_SIZE => Ok(raw),
        Ok(raw) => Err(FieldEncryptionError::bad_keys(format!(
            "key {n} is {} bytes, not {KEY_SIZE}",
            raw.len()
        ))),
        Err(_) => Err(FieldEncryptionError::bad_keys(format!(
            "key {n} is not base64"
        ))),
    }
}

struct Key {
    id: String,
    aead: LessSafeKey,
    bidx_prk: hmac::Key,
}

impl Key {
    fn blind_index(&self, table: &str, field: &str, payload: &[u8]) -> String {
        let mut info =
            Vec::with_capacity(BLIND_INDEX_INFO_PREFIX.len() + table.len() + 1 + field.len() + 1);
        info.extend_from_slice(BLIND_INDEX_INFO_PREFIX.as_bytes());
        info.extend_from_slice(table.as_bytes());
        info.push(0);
        info.extend_from_slice(field.as_bytes());
        info.push(0x01);
        let subkey_tag = hmac::sign(&self.bidx_prk, &info);
        let subkey = hmac::Key::new(hmac::HMAC_SHA256, subkey_tag.as_ref());
        let mac = hmac::sign(&subkey, payload);
        format!(
            "{BLIND_INDEX_VERSION}:{}:{}",
            self.id,
            URL_SAFE_NO_PAD.encode(mac.as_ref())
        )
    }
}

/// The keys a DB service's key secret names: the first seals, and each
/// opens the envelopes sealed under it. It is the [`FieldKeys`] a server
/// opens its repositories with.
pub struct FieldKeyring {
    keys: Vec<Key>,
    random: SystemRandom,
}

impl fmt::Debug for FieldKeyring {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        // The ids alone: a keyring never prints a key.
        let ids: Vec<&str> = self.keys.iter().map(|key| key.id.as_str()).collect();
        f.debug_struct("FieldKeyring").field("keys", &ids).finish()
    }
}

impl FieldKeyring {
    /// Reads a key secret: one or more 32-byte keys in base64, with or
    /// without padding, separated by commas, the first the current one.
    pub fn parse(secret: &str) -> Result<Self, FieldEncryptionError> {
        let salt_key = hmac::Key::new(hmac::HMAC_SHA256, BLIND_INDEX_SALT);
        let mut keys: Vec<Key> = Vec::new();
        for (i, part) in secret.split(',').enumerate() {
            let n = i + 1;
            let raw = decode_key(part.trim(), n)?;
            let id = field_key_id(&raw);
            if keys.iter().any(|key| key.id == id) {
                return Err(FieldEncryptionError::bad_keys(format!(
                    "key {n} repeats the key id {id}"
                )));
            }
            let unbound = UnboundKey::new(&AES_256_GCM, &raw).map_err(|_| {
                FieldEncryptionError::bad_keys(format!("key {n} is no AES-256 key"))
            })?;
            let prk_tag = hmac::sign(&salt_key, &raw);
            let bidx_prk = hmac::Key::new(hmac::HMAC_SHA256, prk_tag.as_ref());
            keys.push(Key {
                id,
                aead: LessSafeKey::new(unbound),
                bidx_prk,
            });
        }
        Ok(Self {
            keys,
            random: SystemRandom::new(),
        })
    }

    fn current(&self) -> &Key {
        &self.keys[0]
    }

    /// The id of the key that seals.
    pub fn current_id(&self) -> &str {
        &self.current().id
    }

    /// The start of every v1 envelope the current key seals, as a LIKE
    /// pattern: the rows whose column does not match it hold an envelope
    /// of another key.
    pub fn current_prefix(&self) -> String {
        format!("{VERSION}:{}:%", self.current_id())
    }

    /// The start of every v2 typed envelope the current key seals, as a LIKE pattern (#661).
    pub fn current_value_prefix(&self) -> String {
        format!("{VERSION_TYPED}:{}:%", self.current_id())
    }

    /// Whether `envelope` (v1 or v2) was sealed under the current key.
    pub fn is_current(&self, envelope: &str) -> bool {
        let check = |ver: &str| {
            envelope
                .strip_prefix(ver)
                .and_then(|rest| rest.strip_prefix(':'))
                .and_then(|rest| rest.strip_prefix(self.current_id()))
                .is_some_and(|rest| rest.starts_with(':'))
        };
        check(VERSION) || check(VERSION_TYPED)
    }

    /// Whether blind index `token` was derived under the current key (#661).
    pub fn is_current_blind_index(&self, token: &str) -> bool {
        token
            .strip_prefix(BLIND_INDEX_VERSION)
            .and_then(|rest| rest.strip_prefix(':'))
            .and_then(|rest| rest.strip_prefix(self.current_id()))
            .is_some_and(|rest| rest.starts_with(':'))
    }

    /// Encrypts `plaintext` for `cell` under the current key (v1), with a nonce
    /// of its own.
    pub fn seal(
        &self,
        cell: FieldCell<'_>,
        plaintext: &str,
    ) -> Result<String, FieldEncryptionError> {
        let mut nonce = [0_u8; NONCE_SIZE];
        self.random
            .fill(&mut nonce)
            .map_err(|_| FieldEncryptionError {
                reason: Reason::Seal,
                detail: "the system gave no randomness for a nonce".to_owned(),
            })?;
        self.seal_with_nonce(cell, plaintext, nonce)
    }

    /// Encrypts `plaintext` for `cell` under the current key (v1) with `nonce`.
    pub fn seal_with_nonce(
        &self,
        cell: FieldCell<'_>,
        plaintext: &str,
        nonce: [u8; NONCE_SIZE],
    ) -> Result<String, FieldEncryptionError> {
        let key = self.current();
        let mut sealed = plaintext.as_bytes().to_vec();
        key.aead
            .seal_in_place_append_tag(
                Nonce::assume_unique_for_key(nonce),
                Aad::from(additional_data(cell)),
                &mut sealed,
            )
            .map_err(|_| FieldEncryptionError::new(Reason::Seal))?;
        Ok(format!(
            "{VERSION}:{}:{}:{}",
            key.id,
            URL_SAFE_NO_PAD.encode(nonce),
            URL_SAFE_NO_PAD.encode(sealed)
        ))
    }

    /// Decrypts the v1 envelope of `cell`, under the key its id names.
    pub fn open(
        &self,
        cell: FieldCell<'_>,
        envelope: &str,
    ) -> Result<String, FieldEncryptionError> {
        let malformed = || FieldEncryptionError::new(Reason::Malformed);
        let parts: Vec<&str> = envelope.split(':').collect();
        let [version, id, nonce, sealed] = parts.as_slice() else {
            return Err(malformed());
        };
        if *version != VERSION {
            return Err(malformed());
        }
        let nonce: [u8; NONCE_SIZE] = URL_SAFE_NO_PAD
            .decode(nonce)
            .ok()
            .and_then(|nonce| nonce.try_into().ok())
            .ok_or_else(malformed)?;
        let mut sealed = URL_SAFE_NO_PAD.decode(sealed).map_err(|_| malformed())?;
        let key = self
            .keys
            .iter()
            .find(|key| key.id == *id)
            .ok_or_else(|| FieldEncryptionError::new(Reason::UnknownKey))?;
        let decrypt = || FieldEncryptionError::new(Reason::Decrypt);
        let plain = key
            .aead
            .open_in_place(
                Nonce::assume_unique_for_key(nonce),
                Aad::from(additional_data(cell)),
                &mut sealed,
            )
            .map_err(|_| decrypt())?;
        String::from_utf8(plain.to_vec()).map_err(|_| decrypt())
    }

    /// Encrypts canonical JSON `payload` tagged with `type_tag` as a v2 envelope (#661).
    pub fn seal_value(
        &self,
        cell: FieldCell<'_>,
        type_tag: &str,
        payload: &str,
    ) -> Result<String, FieldEncryptionError> {
        let mut nonce = [0_u8; NONCE_SIZE];
        self.random
            .fill(&mut nonce)
            .map_err(|_| FieldEncryptionError {
                reason: Reason::Seal,
                detail: "the system gave no randomness for a nonce".to_owned(),
            })?;
        self.seal_value_with_nonce(cell, type_tag, payload, nonce)
    }

    /// Encrypts canonical JSON `payload` tagged with `type_tag` with a caller-provided nonce (#661).
    pub fn seal_value_with_nonce(
        &self,
        cell: FieldCell<'_>,
        type_tag: &str,
        payload: &str,
        nonce: [u8; NONCE_SIZE],
    ) -> Result<String, FieldEncryptionError> {
        if !is_valid_type_tag(type_tag) {
            return Err(FieldEncryptionError::new(Reason::Malformed));
        }
        let key = self.current();
        let mut sealed = payload.as_bytes().to_vec();
        key.aead
            .seal_in_place_append_tag(
                Nonce::assume_unique_for_key(nonce),
                Aad::from(additional_data_typed(cell, type_tag)),
                &mut sealed,
            )
            .map_err(|_| FieldEncryptionError::new(Reason::Seal))?;
        Ok(format!(
            "{VERSION_TYPED}:{}:{type_tag}:{}:{}",
            key.id,
            URL_SAFE_NO_PAD.encode(nonce),
            URL_SAFE_NO_PAD.encode(sealed)
        ))
    }

    /// Decrypts a v2 typed envelope, verifying its type tag matches `expected_type_tag` (#661).
    pub fn open_value(
        &self,
        cell: FieldCell<'_>,
        expected_type_tag: &str,
        envelope: &str,
    ) -> Result<String, FieldEncryptionError> {
        let malformed = || FieldEncryptionError::new(Reason::Malformed);
        if !is_valid_type_tag(expected_type_tag) {
            return Err(malformed());
        }
        let parts: Vec<&str> = envelope.split(':').collect();
        let [version, id, tag, nonce, sealed] = parts.as_slice() else {
            return Err(malformed());
        };
        if *version != VERSION_TYPED || !is_valid_type_tag(tag) {
            return Err(malformed());
        }
        let nonce: [u8; NONCE_SIZE] = URL_SAFE_NO_PAD
            .decode(nonce)
            .ok()
            .and_then(|nonce| nonce.try_into().ok())
            .ok_or_else(malformed)?;
        let mut sealed = URL_SAFE_NO_PAD.decode(sealed).map_err(|_| malformed())?;
        if *tag != expected_type_tag {
            return Err(FieldEncryptionError::new(Reason::TypeMismatch));
        }
        let key = self
            .keys
            .iter()
            .find(|key| key.id == *id)
            .ok_or_else(|| FieldEncryptionError::new(Reason::UnknownKey))?;
        let decrypt = || FieldEncryptionError::new(Reason::Decrypt);
        let plain = key
            .aead
            .open_in_place(
                Nonce::assume_unique_for_key(nonce),
                Aad::from(additional_data_typed(cell, expected_type_tag)),
                &mut sealed,
            )
            .map_err(|_| decrypt())?;
        String::from_utf8(plain.to_vec()).map_err(|_| decrypt())
    }

    /// Decrypts either a v1 string envelope or a v2 typed envelope (#661).
    pub fn open_any(
        &self,
        cell: FieldCell<'_>,
        envelope: &str,
    ) -> Result<(String, String), FieldEncryptionError> {
        if envelope.starts_with(&format!("{VERSION}:")) {
            return self.open(cell, envelope).map(|p| (p, String::new()));
        }
        if envelope.starts_with(&format!("{VERSION_TYPED}:")) {
            let parts: Vec<&str> = envelope.split(':').collect();
            let [_, _, tag, _, _] = parts.as_slice() else {
                return Err(FieldEncryptionError::new(Reason::Malformed));
            };
            if !is_valid_type_tag(tag) {
                return Err(FieldEncryptionError::new(Reason::Malformed));
            }
            let payload = self.open_value(cell, tag, envelope)?;
            return Ok((payload, (*tag).to_owned()));
        }
        Err(FieldEncryptionError::new(Reason::Malformed))
    }

    /// Computes the blind index token for a string field under the current key (#661).
    pub fn blind_index(&self, table: &str, field: &str, value: &str) -> String {
        self.current().blind_index(table, field, value.as_bytes())
    }

    /// Computes the blind index tokens for a string field across every key in the keyring (#661).
    pub fn blind_index_all(&self, table: &str, field: &str, value: &str) -> Vec<String> {
        let bytes = value.as_bytes();
        self.keys
            .iter()
            .map(|k| k.blind_index(table, field, bytes))
            .collect()
    }

    /// Computes the blind index token for a typed field under the current key (#661).
    pub fn blind_index_value(
        &self,
        table: &str,
        field: &str,
        type_tag: &str,
        payload: &str,
    ) -> Result<String, FieldEncryptionError> {
        if !is_valid_type_tag(type_tag) {
            return Err(FieldEncryptionError::new(Reason::Malformed));
        }
        let input = format!("{type_tag}\0{payload}");
        Ok(self.current().blind_index(table, field, input.as_bytes()))
    }

    /// Computes the blind index tokens for a typed field across every key in the keyring (#661).
    pub fn blind_index_value_all(
        &self,
        table: &str,
        field: &str,
        type_tag: &str,
        payload: &str,
    ) -> Result<Vec<String>, FieldEncryptionError> {
        if !is_valid_type_tag(type_tag) {
            return Err(FieldEncryptionError::new(Reason::Malformed));
        }
        let input = format!("{type_tag}\0{payload}");
        let bytes = input.as_bytes();
        Ok(self
            .keys
            .iter()
            .map(|k| k.blind_index(table, field, bytes))
            .collect())
    }
}

impl FieldKeys for FieldKeyring {
    fn seal(&self, cell: FieldCell<'_>, plaintext: &str) -> Result<String, String> {
        FieldKeyring::seal(self, cell, plaintext).map_err(|err| err.to_string())
    }

    fn open(&self, cell: FieldCell<'_>, envelope: &str) -> Result<String, String> {
        FieldKeyring::open(self, cell, envelope).map_err(|err| err.to_string())
    }

    fn current_prefix(&self) -> Option<String> {
        Some(FieldKeyring::current_prefix(self))
    }

    fn is_current(&self, envelope: &str) -> bool {
        FieldKeyring::is_current(self, envelope)
    }

    fn is_current_blind_index(&self, token: &str) -> bool {
        FieldKeyring::is_current_blind_index(self, token)
    }

    fn seal_value(
        &self,
        cell: FieldCell<'_>,
        type_tag: &str,
        payload: &str,
    ) -> Result<String, String> {
        FieldKeyring::seal_value(self, cell, type_tag, payload).map_err(|err| err.to_string())
    }

    fn open_value(
        &self,
        cell: FieldCell<'_>,
        expected_type_tag: &str,
        envelope: &str,
    ) -> Result<String, String> {
        FieldKeyring::open_value(self, cell, expected_type_tag, envelope)
            .map_err(|err| err.to_string())
    }

    fn open_any(&self, cell: FieldCell<'_>, envelope: &str) -> Result<(String, String), String> {
        FieldKeyring::open_any(self, cell, envelope).map_err(|err| err.to_string())
    }

    fn blind_index(&self, table: &str, field: &str, value: &str) -> Result<String, String> {
        Ok(FieldKeyring::blind_index(self, table, field, value))
    }

    fn blind_index_all(
        &self,
        table: &str,
        field: &str,
        value: &str,
    ) -> Result<Vec<String>, String> {
        Ok(FieldKeyring::blind_index_all(self, table, field, value))
    }

    fn blind_index_value(
        &self,
        table: &str,
        field: &str,
        type_tag: &str,
        payload: &str,
    ) -> Result<String, String> {
        FieldKeyring::blind_index_value(self, table, field, type_tag, payload)
            .map_err(|err| err.to_string())
    }

    fn blind_index_value_all(
        &self,
        table: &str,
        field: &str,
        type_tag: &str,
        payload: &str,
    ) -> Result<Vec<String>, String> {
        FieldKeyring::blind_index_value_all(self, table, field, type_tag, payload)
            .map_err(|err| err.to_string())
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde::Deserialize;

    const VECTORS: &str = include_str!("../../../../schema/testdata/fieldcrypt_parity.json");

    #[derive(Deserialize)]
    struct Vectors {
        keyrings: Vec<Keyring>,
        seals: Vec<Seal>,
        opens: Vec<Open>,
        #[serde(rename = "typedSeals")]
        typed_seals: Vec<TypedSeal>,
        #[serde(rename = "typedOpens")]
        typed_opens: Vec<TypedOpen>,
        #[serde(rename = "blindIndexes")]
        blind_indexes: Vec<BlindIndexVec>,
    }

    #[derive(Deserialize)]
    struct Keyring {
        keyring: String,
        #[serde(default)]
        ids: Vec<String>,
        error: Option<String>,
    }

    #[derive(Deserialize)]
    struct Seal {
        name: String,
        keyring: String,
        table: String,
        field: String,
        row: String,
        plaintext: String,
        nonce: String,
        envelope: String,
    }

    #[derive(Deserialize)]
    struct Open {
        name: String,
        keyring: Option<String>,
        table: String,
        field: String,
        row: String,
        envelope: String,
        plaintext: Option<String>,
        error: Option<String>,
    }

    #[derive(Deserialize)]
    struct TypedSeal {
        name: String,
        keyring: String,
        table: String,
        field: String,
        row: String,
        #[serde(rename = "typeTag")]
        type_tag: String,
        payload: String,
        nonce: String,
        envelope: String,
    }

    #[derive(Deserialize)]
    struct TypedOpen {
        name: String,
        keyring: Option<String>,
        table: String,
        field: String,
        row: String,
        #[serde(rename = "expectedTypeTag")]
        expected_type_tag: String,
        envelope: String,
        payload: Option<String>,
        error: Option<String>,
    }

    #[derive(Deserialize)]
    struct BlindIndexVec {
        name: String,
        keyring: String,
        table: String,
        field: String,
        #[serde(rename = "typeTag")]
        type_tag: Option<String>,
        value: String,
        current: String,
        all: Vec<String>,
    }

    fn vectors() -> Vectors {
        serde_json::from_str(VECTORS).expect("the parity vectors")
    }

    #[test]
    fn a_key_secret_reads_as_the_go_runtime_reads_it() {
        for k in vectors().keyrings {
            let parsed = FieldKeyring::parse(&k.keyring);
            match (&k.error, parsed) {
                (Some(reason), Err(err)) => {
                    assert_eq!(err.reason.as_str(), reason, "{:?}", k.keyring)
                }
                (Some(reason), Ok(_)) => panic!("{:?} read, and is {reason}", k.keyring),
                (None, Err(err)) => panic!("{:?}: {err}", k.keyring),
                (None, Ok(ring)) => {
                    let ids: Vec<&str> = ring.keys.iter().map(|key| key.id.as_str()).collect();
                    assert_eq!(ids, k.ids, "{:?}", k.keyring);
                    assert_eq!(ring.current_id(), k.ids[0]);
                }
            }
        }
    }

    #[test]
    fn a_seal_is_the_go_runtimes_byte_for_byte() {
        for s in vectors().seals {
            let ring = FieldKeyring::parse(&s.keyring).expect("the keyring");
            let cell = FieldCell {
                table: &s.table,
                field: &s.field,
                row: &s.row,
            };
            let nonce: [u8; NONCE_SIZE] = URL_SAFE_NO_PAD
                .decode(&s.nonce)
                .expect("the nonce")
                .try_into()
                .expect("a nonce of 12 bytes");
            let sealed = ring
                .seal_with_nonce(cell, &s.plaintext, nonce)
                .expect("seal");
            assert_eq!(sealed, s.envelope, "{}", s.name);
            assert_eq!(
                ring.open(cell, &s.envelope).expect("open"),
                s.plaintext,
                "{}",
                s.name
            );
        }
    }

    #[test]
    fn an_envelope_opens_or_is_refused_as_the_go_runtime_refuses_it() {
        for o in vectors().opens {
            let cell = FieldCell {
                table: &o.table,
                field: &o.field,
                row: &o.row,
            };
            let Some(keyring) = &o.keyring else {
                assert_eq!(o.error.as_deref(), Some("no-keys"), "{}", o.name);
                continue;
            };
            let ring = FieldKeyring::parse(keyring).expect("the keyring");
            match (o.error, ring.open(cell, &o.envelope)) {
                (Some(reason), Err(err)) => assert_eq!(err.reason.as_str(), reason, "{}", o.name),
                (Some(reason), Ok(_)) => panic!("{} opened, and is {reason}", o.name),
                (None, Err(err)) => panic!("{}: {err}", o.name),
                (None, Ok(plaintext)) => assert_eq!(Some(plaintext), o.plaintext, "{}", o.name),
            }
        }
    }

    #[test]
    fn typed_envelopes_and_blind_indexes_match_go_byte_for_byte() {
        let v = vectors();
        for s in v.typed_seals {
            let ring = FieldKeyring::parse(&s.keyring).expect("the keyring");
            let cell = FieldCell {
                table: &s.table,
                field: &s.field,
                row: &s.row,
            };
            let nonce: [u8; NONCE_SIZE] = URL_SAFE_NO_PAD
                .decode(&s.nonce)
                .expect("the nonce")
                .try_into()
                .expect("a nonce of 12 bytes");
            let sealed = ring
                .seal_value_with_nonce(cell, &s.type_tag, &s.payload, nonce)
                .expect("seal_value");
            assert_eq!(sealed, s.envelope, "{}", s.name);
            assert_eq!(
                ring.open_value(cell, &s.type_tag, &s.envelope)
                    .expect("open_value"),
                s.payload,
                "{}",
                s.name
            );
            assert_eq!(
                ring.open_any(cell, &s.envelope).expect("open_any"),
                (s.payload.clone(), s.type_tag.clone()),
                "{}",
                s.name
            );
        }
        for o in v.typed_opens {
            let cell = FieldCell {
                table: &o.table,
                field: &o.field,
                row: &o.row,
            };
            let Some(keyring) = &o.keyring else {
                assert_eq!(o.error.as_deref(), Some("no-keys"), "{}", o.name);
                continue;
            };
            let ring = FieldKeyring::parse(keyring).expect("the keyring");
            match (
                o.error,
                ring.open_value(cell, &o.expected_type_tag, &o.envelope),
            ) {
                (Some(reason), Err(err)) => assert_eq!(err.reason.as_str(), reason, "{}", o.name),
                (Some(reason), Ok(_)) => panic!("{} opened, and is {reason}", o.name),
                (None, Err(err)) => panic!("{}: {err}", o.name),
                (None, Ok(payload)) => assert_eq!(Some(payload), o.payload, "{}", o.name),
            }
        }
        for b in v.blind_indexes {
            let ring = FieldKeyring::parse(&b.keyring).expect("the keyring");
            let (cur, all) = match &b.type_tag {
                Some(tag) => (
                    ring.blind_index_value(&b.table, &b.field, tag, &b.value)
                        .expect("blind_index_value"),
                    ring.blind_index_value_all(&b.table, &b.field, tag, &b.value)
                        .expect("blind_index_value_all"),
                ),
                None => (
                    ring.blind_index(&b.table, &b.field, &b.value),
                    ring.blind_index_all(&b.table, &b.field, &b.value),
                ),
            };
            assert_eq!(cur, b.current, "{}", b.name);
            assert_eq!(all, b.all, "{}", b.name);
            assert!(ring.is_current_blind_index(&cur), "{}", b.name);
        }
    }

    #[test]
    fn a_keyring_seals_each_value_under_a_nonce_of_its_own() {
        let secret = &vectors().keyrings[0].keyring;
        let ring = FieldKeyring::parse(secret).expect("the keyring");
        let cell = FieldCell {
            table: "PlaidItem",
            field: "accessToken",
            row: "0b9c4d8e-5f1a-4c2b-9d3e-7a6b5c4d3e2f",
        };
        let a = ring.seal(cell, "secret").expect("seal");
        let b = ring.seal(cell, "secret").expect("seal");
        assert_ne!(a, b);
        assert!(ring.is_current(&a));
        assert!(a.starts_with(ring.current_prefix().trim_end_matches('%')));
        assert_eq!(ring.open(cell, &a).expect("open"), "secret");
        // A keyring never prints a key, and an error never a value.
        assert!(!format!("{ring:?}").contains(secret.as_str()));
        let other = FieldCell {
            row: "another",
            ..cell
        };
        let refused = ring.open(other, &a).expect_err("another row");
        assert!(!refused.to_string().contains("secret"));
    }
}
