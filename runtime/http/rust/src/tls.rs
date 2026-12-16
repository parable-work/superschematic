//! The runtime's one TLS stack (the `http-client` feature): rustls on
//! aws-lc-rs, with the post-quantum key exchange preferred, for every HTTP
//! client it builds, the Redis memory store and the Postgres pool, as the
//! generated Rust SDKs use it. Nothing links OpenSSL, so a server runs on
//! a host without it.
//!
//! An HTTP client (reqwest's, and object_store's over it) verifies a
//! server's certificate against the platform's roots
//! (rustls-platform-verifier: the system's trust store on Linux, the OS
//! verifier on macOS and Windows), or against the roots a caller adds; a
//! Postgres connection against the system's roots, as its `sslmode` asks.

use std::sync::Once;

#[cfg(feature = "postgres")]
pub(crate) mod postgres;

/// Makes aws-lc-rs the process's rustls crypto provider, unless the
/// process installed one first. reqwest falls back to aws-lc-rs on its
/// own; the redis crate takes the process's provider, and rustls finds
/// none by itself when another crate of the build turns on its ring
/// provider too.
pub fn install_crypto_provider() {
    static INSTALL: Once = Once::new();
    INSTALL.call_once(|| {
        // An error is a provider already installed, which serves as well.
        let _ = rustls::crypto::aws_lc_rs::default_provider().install_default();
    });
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn the_process_has_a_provider_once_installed() {
        install_crypto_provider();
        install_crypto_provider();
        assert!(rustls::crypto::CryptoProvider::get_default().is_some());
    }
}
