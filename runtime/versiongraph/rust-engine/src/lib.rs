//! The Rust engine of the version graph (D17, D19): every graph operation,
//! written once over a storage adapter and the core, which it calls
//! natively.
//!
//! The engine reads and writes canonical rows only: JSON objects keyed by
//! column name, whose values are each column's canonical JSON
//! (`runtime/versiongraph/README.md`). A storage adapter normalizes what its
//! database returns ([`canonical`]); a typed facade, such as the one the
//! Rust types generator writes per graph, turns typed values into canonical
//! rows and back.
//!
//! A primary line (a ref with no parent) takes writes only from
//! [`Engine::merge`]: work happens on a change set, which
//! [`Engine::rebase`] catches up with its parent's head and a merge brings
//! back. A root's release pointer names one tagged commit, which
//! [`Engine::release`] moves and [`Engine::released`] reads. A commit is
//! snapshotted, its full pin set stored, when it is tagged, released, or
//! [`Options::snapshot_every`] commits past the nearest snapshot on its
//! chain, and a read stops at the nearest snapshot. [`Engine::history`]
//! lists the commits a ref wrote, and [`Engine::entity_history`] the
//! commits of a root's primary line that changed one entity (D138), each
//! with what it did and the entity's row as of it, from the commits'
//! patches and the row versions they pin. [`Engine::branch`] starts a
//! change set at its parent's head, and [`Engine::branch_at`] at an older
//! commit of its root. [`Engine::sweep`] and [`Engine::run_sweeper`] are
//! the graph's maintenance.
//!
//! A kind whose descriptor names a `releasedTable` keeps the rows of each
//! root's released tree in that table (D139): a release rewrites them in
//! its transaction, from the diff between the tree released before and the
//! new one ([`storage::Tx::write_released`]).
//!
//! A kind whose order column is a string holds order keys (D137).
//! [`Engine::arrange`] puts one parent's children in the order wanted and
//! writes new keys for the fewest rows it can, and [`order_keys`] makes
//! keys between two others, for a row a save places itself.
//!
//! A save, a commit and a merge may name the time they are written at
//! (#1043), for an import of history made in another system:
//! [`Engine::save_with`] takes it in its [`SaveOptions`], and
//! [`Engine::commit`] and [`Engine::merge`] in their [`CommitOptions`],
//! each with the permissions its caller holds. An engine takes a time only
//! when it has an import permission ([`Engine::with_import_permission`])
//! that those permissions cover, else the write is
//! [`Error::ImportForbidden`]; a time that is no date-time with an offset,
//! is in the future ([`Engine::with_clock`]), or is before the commit the
//! write follows is [`Error::InvalidTime`]. A write that names no time is
//! at its storage's clock, as every write was.
//!
//! The engine's operations are `async`: each runs in one transaction of its
//! [`Storage`]. [`Engine::on`] runs them over a storage the caller lends
//! instead, which may borrow a transaction the caller holds, and
//! [`Engine::run_on`] runs one so synchronously, polling it once with
//! [`ready`]: over a storage whose futures are always ready, an operation
//! awaits nothing else. [`Engine::unbound`] is an engine with no storage of
//! its own, for a host that lends one to every operation. [`postgres`] is
//! the Postgres adapter, with a default client
//! over tokio-postgres (the `tokio-postgres` feature, on by default), and
//! [`sqlite`] the SQLite adapter (D32), which keeps every graph in one fixed
//! layout of tables, with a default client over rusqlite (the `rusqlite`
//! feature, off by default). [`fixed`] is that layout in either dialect,
//! SQLite or Postgres without a trigger (D58), with [`fixed::HostClient`],
//! which runs it in a synchronous transaction a host holds.
//!
//! ```no_run
//! # async fn example() -> Result<(), superschematic_versiongraph_engine::Error> {
//! use std::sync::Arc;
//! use superschematic_versiongraph_engine::{postgres, Engine, Error, Options};
//!
//! let descriptor = std::fs::read_to_string("versiongraph/recipe.json").map_err(Error::storage)?;
//! let (client, connection) =
//!     tokio_postgres::connect("postgres://localhost/app", tokio_postgres::NoTls)
//!         .await
//!         .map_err(Error::storage)?;
//! tokio::spawn(connection);
//! let adapter = Arc::new(postgres::Adapter::new(&descriptor, postgres::Options::default())?);
//! let storage = Arc::new(adapter.storage(postgres::TokioPostgres::new(client)));
//! let engine = Engine::new(&descriptor, storage, Options { schema_epoch: 1, ..Options::default() })?;
//! let main = engine.create_primary("Cook", "Bread", "main").await?;
//! # Ok(())
//! # }
//! ```

pub mod canonical;
mod core;
mod engine;
mod error;
pub mod facade;
pub mod fixed;
pub mod postgres;
pub mod sqlite;
pub mod storage;
mod sweep;

pub use crate::core::{order_keys, Change, Conflict, Finding, Resolution, Take, Tree};
pub use crate::engine::{
    ready, CommitOptions, CommitResult, Edits, Engine, EngineOn, EntityChange, KindEdits,
    MergeResult, Options, ReleasedResult, SaveOptions, SaveResult, TreeResult,
    DEFAULT_SNAPSHOT_EVERY, DEFAULT_WALK_CEILING,
};
pub use crate::error::Error;
pub use crate::storage::{Commit, Ref, Release, Storage};
pub use crate::sweep::{SweepOptions, SweepReport, DEFAULT_DISCARD_GRACE};
