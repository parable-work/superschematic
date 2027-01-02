//! The rules crates share PostgreSQL bindings ([`Text`], [`inferred`]),
//! a binary column decoder ([`Cell`]) and prepared statements tied to
//! one client ([`Cached`]). The `sync` feature supports owned sessions.
//!
//! This layer also defines what a server's error means to
//! the caller ([`classify`]), and how a connection string's `sslmode` is
//! read and honoured ([`read_ssl_mode`], and with the `tls` feature
//! [`tls`]).
//!
//! Runtime mode (`superschematic-rules-runtime`), development mode
//! (`superschematic-rules-dev`) and the behaviors' adapter
//! (`superschematic-rules-adapter`) each map an error to their own type
//! from the class here, so a SQLSTATE means one thing in every crate. The
//! HTTP runtime (`runtime/http/rust/src/postgres.rs`), a published crate
//! that cannot depend on this one, reads `sslmode` the same way.

mod classify;
mod session;
mod sslmode;
#[cfg(feature = "tls")]
mod tls;
mod values;

pub use classify::{class_of, classify, Class};
pub use session::Cached;
pub use sslmode::{read_ssl_mode, Verify};
#[cfg(feature = "tls")]
pub use tls::{tls, tls_for, Tls, TlsError};
pub use values::{bound, inferred, Cell, Parameter, Text};
