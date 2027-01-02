//! Adapter for the editor's typed blocks. The schema runtime derives the
//! same text and references from the JSON stored by a row.

use superschematic_schema_runtime::richtext_core::derive::{self, Document, Part};

use crate::model::{Block, Doc, Inline, MarkKey, Piece};
use crate::vocab::Spec;

fn visit_runs(runs: &[Inline], emit: &mut dyn FnMut(Part<'_>)) {
    for run in runs {
        match &run.piece {
            Piece::Text(text) => emit(Part::Text(text)),
            Piece::Atom { kind, attrs } => emit(Part::Atom(kind, Some(attrs))),
        }
        if let Some(attrs) = run.marks.get(&MarkKey::RowLink) {
            emit(Part::RowLink(Some(attrs)));
        }
    }
}

impl Document for Block {
    fn visit(&self, emit: &mut dyn FnMut(Part<'_>)) {
        emit(Part::Block(&self.kind, Some(&self.attrs)));
        visit_runs(self.runs(), emit);
    }
}

impl Document for Doc {
    fn visit(&self, emit: &mut dyn FnMut(Part<'_>)) {
        self.walk(&mut |block| block.visit(emit));
    }
}

/// The text of a text block's runs.
pub fn text_of_runs(runs: &[Inline]) -> String {
    struct Runs<'a>(&'a [Inline]);
    impl Document for Runs<'_> {
        fn visit(&self, emit: &mut dyn FnMut(Part<'_>)) {
            emit(Part::Block("paragraph", None));
            visit_runs(self.0, emit);
        }
    }
    derive::text(&Runs(runs))
}

/// A block's own text, excluding nested blocks.
pub fn text_of_block(block: &Block) -> String {
    derive::text(block)
}

/// The document's text, one nonempty block per line.
pub fn text(doc: &Doc) -> String {
    derive::text(doc)
}

/// The rows the document names, as distinct pairs in table and key order.
pub fn references(doc: &Doc, spec: &Spec) -> Vec<(String, String)> {
    derive::references(doc, Some(spec))
}
