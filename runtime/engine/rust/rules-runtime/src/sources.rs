//! The planner's type check of the sources a publish's formulas give
//! (#1314), reported as a source that does not compile is: a refusal of the
//! field, with why.

use serde_json::Value;
use superschematic_rules::formulas::FormulaRunner;
use superschematic_rules::{ConfigIssue, ConfigIssueKind, Core, Refusal};
use superschematic_rules_handler::{document, Declarations};

use crate::record::{self, Sources};

/// What a publish and its plan hold a source to beside the planner.
#[derive(Clone, Copy)]
pub(crate) struct Host<'a> {
    pub core: &'a Core,
    pub declarations: &'a Declarations,
    pub formulas: Option<&'a dyn FormulaRunner>,
}

/// One place the planner refuses, as its answer's `sources` lists it.
struct Refused<'a> {
    type_name: &'a str,
    field: &'a str,
    line: u64,
    column: u64,
    message: &'a str,
}

/// The refusal of the sources a planner's answer lists, or `None` when it
/// lists none that reads: the planner refused the documents for something
/// else, or it is one that checks no source.
///
/// This host's own check of the types they are of comes first, so a source
/// that does not compile, which the planner refuses too, is refused in the
/// evaluator's words, and one on a host with no evaluator for that. A source
/// is refused once either way.
pub(crate) fn refusal(answer: &Value, documents: &[Value], host: Host<'_>) -> Option<Refusal> {
    let found: Vec<Refused<'_>> = answer
        .get("sources")?
        .as_array()?
        .iter()
        .filter_map(|source| {
            Some(Refused {
                type_name: source.get("type")?.as_str()?,
                field: source.get("field")?.as_str()?,
                line: source.get("line")?.as_u64()?,
                column: source.get("column")?.as_u64()?,
                message: source.get("message")?.as_str()?,
            })
        })
        .collect();
    let checked = match host.formulas {
        Some(formulas) => Sources::Checked(formulas),
        None => Sources::Refused,
    };
    for (at, source) in found.iter().enumerate() {
        if found[..at]
            .iter()
            .any(|before| before.type_name == source.type_name)
        {
            continue;
        }
        let document = record::type_document(documents, source.type_name)?;
        if let Err(refusal) = record::define(document, host.core, host.declarations, checked) {
            return Some(refusal);
        }
    }
    let mut issues = Vec::with_capacity(found.len());
    for source in &found {
        let document = record::type_document(documents, source.type_name)?;
        let model = document::read(&document, host.declarations).ok()?;
        let used = model
            .uses
            .iter()
            .find(|used| used.spec.behavior == "Formulas")?;
        issues.push(ConfigIssue {
            use_id: used.id().to_owned(),
            index: used.index,
            behavior: used.spec.behavior.clone(),
            kind: ConfigIssueKind::Rule,
            path: "/config".to_owned(),
            message: format!(
                "type {}: behavior Formulas config: fields: {}'s source is refused: line {}, column {}: {}",
                source.type_name, source.field, source.line, source.column, source.message
            ),
        });
    }
    let first = found.first()?;
    Some(Refusal::invalid_config(first.type_name, issues))
}

#[cfg(test)]
mod tests {
    use serde_json::json;

    use super::*;

    /// A planner that checks no source answers its error alone, and the
    /// publish reports that; so does one whose list this host cannot read.
    #[test]
    fn an_answer_that_lists_no_source_is_the_planners_own_refusal() {
        let (core, declarations) = (
            superschematic_rules_behaviors::core(),
            Declarations::ported(),
        );
        let host = Host {
            core: &core,
            declarations: &declarations,
            formulas: None,
        };
        for answer in [
            json!({"version": 1, "error": "no"}),
            json!({"version": 1, "error": "no", "sources": []}),
            json!({"version": 1, "error": "no", "sources": [{"type": "Line"}]}),
            json!({"version": 1, "error": "no", "sources": [
                {"type": "Line", "field": "total", "line": 1, "column": 1, "message": "wrong"}
            ]}),
        ] {
            assert!(refusal(&answer, &[], host).is_none(), "{answer}");
        }
    }
}
