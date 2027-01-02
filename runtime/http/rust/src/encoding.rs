//! Encodings shared by the HTTP runtime and its storage adapters.

pub(crate) mod hex;
pub(crate) mod percent;

/// SHA-256 of the concatenated bytes, without allocating a joined buffer.
pub(crate) fn sha256_hex_parts(parts: &[&[u8]]) -> String {
    use aws_lc_rs::digest;

    let mut context = digest::Context::new(&digest::SHA256);
    for part in parts {
        context.update(part);
    }
    hex::encode(context.finish().as_ref())
}

pub(crate) fn sha256_hex(input: impl AsRef<[u8]>) -> String {
    sha256_hex_parts(&[input.as_ref()])
}
