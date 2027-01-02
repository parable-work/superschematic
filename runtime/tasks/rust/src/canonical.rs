use serde::Serialize;
use serde_json::Value;
use sha2::{Digest, Sha256};

use crate::error::Error;

/// Encodes `value` as canonical JSON: object keys sorted lexicographically at
/// every nesting level, compact (no whitespace between tokens), no HTML
/// escaping, and numbers serialized as written. Matches Go's `tasks.Canonical`.
pub fn canonical_json<T: Serialize>(value: &T) -> Result<Vec<u8>, Error> {
    let val = serde_json::to_value(value)?;
    canonical_json_value(&val)
}

/// Encodes a `serde_json::Value` as canonical JSON (sorted object keys even
/// when `serde_json/preserve_order` is enabled).
pub fn canonical_json_value(value: &Value) -> Result<Vec<u8>, Error> {
    let mut out = Vec::new();
    write_canonical(value, &mut out)?;
    Ok(out)
}

/// Encodes `value` as deterministic 2-space-indented JSON with sorted keys and
/// a trailing newline, matching Go's `File.Encode()` and `Plan.Encode()`.
pub fn encode_indented<T: Serialize>(value: &T) -> Result<Vec<u8>, Error> {
    let val = serde_json::to_value(value)?;
    let mut out = Vec::new();
    write_indented(&val, 0, &mut out)?;
    out.push(b'\n');
    Ok(out)
}

/// Return the lowercase hexadecimal SHA-256 digest of a byte slice.
pub fn sha256_hex(bytes: &[u8]) -> String {
    let digest = Sha256::digest(bytes);
    hex_encode(&digest)
}

/// Encode arbitrary bytes in lowercase hexadecimal, including leading zeroes.
pub fn hex_encode(bytes: &[u8]) -> String {
    const HEX: &[u8; 16] = b"0123456789abcdef";
    let mut out = String::with_capacity(bytes.len() * 2);
    for &b in bytes {
        out.push(HEX[(b >> 4) as usize] as char);
        out.push(HEX[(b & 0x0f) as usize] as char);
    }
    out
}

fn write_canonical(value: &Value, out: &mut Vec<u8>) -> Result<(), Error> {
    match value {
        Value::Null => out.extend_from_slice(b"null"),
        Value::Bool(true) => out.extend_from_slice(b"true"),
        Value::Bool(false) => out.extend_from_slice(b"false"),
        Value::Number(n) => serde_json::to_writer(&mut *out, n)?,
        Value::String(s) => serde_json::to_writer(&mut *out, s)?,
        Value::Array(items) => {
            out.push(b'[');
            for (i, item) in items.iter().enumerate() {
                if i > 0 {
                    out.push(b',');
                }
                write_canonical(item, out)?;
            }
            out.push(b']');
        }
        Value::Object(map) => {
            let mut entries: Vec<(&str, &Value)> =
                map.iter().map(|(k, v)| (k.as_str(), v)).collect();
            entries.sort_unstable_by(|a, b| a.0.cmp(b.0));
            out.push(b'{');
            for (i, (k, v)) in entries.into_iter().enumerate() {
                if i > 0 {
                    out.push(b',');
                }
                serde_json::to_writer(&mut *out, k)?;
                out.push(b':');
                write_canonical(v, out)?;
            }
            out.push(b'}');
        }
    }
    Ok(())
}

fn write_indented(value: &Value, depth: usize, out: &mut Vec<u8>) -> Result<(), Error> {
    match value {
        Value::Null => out.extend_from_slice(b"null"),
        Value::Bool(true) => out.extend_from_slice(b"true"),
        Value::Bool(false) => out.extend_from_slice(b"false"),
        Value::Number(n) => serde_json::to_writer(&mut *out, n)?,
        Value::String(s) => serde_json::to_writer(&mut *out, s)?,
        Value::Array(items) => {
            if items.is_empty() {
                out.extend_from_slice(b"[]");
                return Ok(());
            }
            out.extend_from_slice(b"[\n");
            for (i, item) in items.iter().enumerate() {
                write_spaces(depth + 1, out);
                write_indented(item, depth + 1, out)?;
                if i + 1 < items.len() {
                    out.push(b',');
                }
                out.push(b'\n');
            }
            write_spaces(depth, out);
            out.push(b']');
        }
        Value::Object(map) => {
            if map.is_empty() {
                out.extend_from_slice(b"{}");
                return Ok(());
            }
            let mut entries: Vec<(&str, &Value)> =
                map.iter().map(|(k, v)| (k.as_str(), v)).collect();
            entries.sort_unstable_by(|a, b| a.0.cmp(b.0));
            out.extend_from_slice(b"{\n");
            let total = entries.len();
            for (i, (k, v)) in entries.into_iter().enumerate() {
                write_spaces(depth + 1, out);
                serde_json::to_writer(&mut *out, k)?;
                out.extend_from_slice(b": ");
                write_indented(v, depth + 1, out)?;
                if i + 1 < total {
                    out.push(b',');
                }
                out.push(b'\n');
            }
            write_spaces(depth, out);
            out.push(b'}');
        }
    }
    Ok(())
}

fn write_spaces(depth: usize, out: &mut Vec<u8>) {
    for _ in 0..(depth * 2) {
        out.push(b' ');
    }
}

#[cfg(test)]
mod tests {
    #[test]
    fn digests_and_streaming_encoders_agree_on_binary_inputs() {
        use sha2::{Digest, Sha256};

        let input = [0, 1, 0x80, 0xff, 0x0a];
        assert_eq!(super::hex_encode(&input), "000180ff0a");
        let mut hash = Sha256::new();
        for part in input.chunks(2) {
            hash.update(part);
        }
        assert_eq!(
            super::sha256_hex(&input),
            super::hex_encode(&hash.finalize())
        );
        assert_eq!(super::sha256_hex("é".as_bytes()), crate::digest_value("é"));
    }
}
