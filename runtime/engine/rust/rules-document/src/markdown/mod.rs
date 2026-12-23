//! A document's text form (#1348): CommonMark with task lists and
//! strikethrough, and a tag for each thing Markdown has no words for. What
//! one renders the other reads back as the same document, ids aside.
//!
//! The parser is this crate's own. The tags are blocks that hold Markdown and
//! close the lists and paragraphs inside them, and marks that cross
//! emphasis; a CommonMark parser reads both as raw HTML and has no place to
//! add them, so one would need a second parser over its output. The tests
//! hold it to `pulldown-cmark` on the Markdown the two share.
//!
//! Tables, footnotes and HTML are left out: they read as the text they are.
//! A line break in a paragraph is a space, as Markdown has it.
//!
//! | Written | Stands for |
//! |---|---|
//! | `<callout icon="💡">`, `<toggle open>` | a block that holds Markdown, up to its closing tag |
//! | `<InvoiceCard invoice="inv_1" />` | a project's block; `a={2}` holds a value that is no text |
//! | `<image attachment="…" alt="…" />`, `<file attachment="…" name="…" />` | an upload |
//! | `<u>…</u>`, `<comment thread="…">…</comment>`, `<row-link table="…" key="…">…</row-link>` | a mark |
//! | `<mention table="…" key="…" />`, `<br>` | an atom, a line break |
//! | `<!-- id: … -->` | the id of the block after it, or of the item whose marker it follows |
//! | `<p></p>`, `<b>`, `<i>`, `<s>`, `<code>`, `<code-block>`, `<bullet-list>`, `<ordered-list start={0}>`, `<task-list>` | what Markdown's own signs cannot write in that place |

mod block;
mod inline;
mod render;
mod tag;

pub use block::{parse, parse_blocks};
pub use render::{render, render_blocks};
