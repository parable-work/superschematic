//! A RichText field's document (#1348), pure: values in, values out.
//!
//! - [`vocab`]: the blocks, atoms and marks, and each attribute's rule.
//! - [`check`]: what is wrong with a value, place by place.
//! - [`model`]: a document as the rest of the crate reads it.
//! - [`derive`]: its plain text, and the rows it names.
//! - [`tree`]: its tree in a `Collaborative` draft, read and written.
//! - [`adopt`]: which blocks of a document without ids are the draft's.
//! - [`edit`]: the edits an operation makes by a block, a heading or words.
//! - [`markdown`]: its text form, read and written.
//! - [`repoint`]: a row it names that became another.

pub mod adopt;
pub use superschematic_schema_runtime::richtext_core::{check, vocab};
pub mod derive;
mod diff;
pub mod edit;
pub mod markdown;
pub mod model;
pub mod repoint;
pub mod tree;

pub use check::{check, Code, Problem};
pub use model::{Block, Body, Doc, Inline, MarkKey, Marks, Piece};
pub use vocab::{SchemaCheck, Spec};
