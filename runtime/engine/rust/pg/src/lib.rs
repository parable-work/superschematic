//! The rules crates' one Postgres layer: what a server's error means to
//! the caller ([`classify`]), and how a connection string's `sslmode` is
//! read and honoured ([`read_ssl_mode`], and with the `tls` feature
//! [`tls`]).
//!
//! Runtime mode (`superschematic-rules-runtime`), development mode
//! (`superschematic-rules-dev`) and the behaviors' adapter
//! (`superschematic-rules-adapter`) each map an error to their own type
//! from the class here, so a SQLSTATE means one thing in every crate. The
//! HTTP runtime and the engine use the same connection settings and TLS
//! connector from `superschematic-schema-runtime`.

mod classify;

pub use classify::{class_of, classify, Class};
pub use superschematic_schema_runtime::postgres::{read_ssl_mode, Verify};
#[cfg(feature = "tls")]
pub use superschematic_schema_runtime::postgres::{tls, tls_for, Tls, TlsError};
