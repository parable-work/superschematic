//! The core's operations over trees of canonical rows, called natively.
//!
//! The descriptor is checked at engine construction. Each immutable tree
//! keeps its parsed rows and the result of the core's structural checks.

use std::collections::BTreeMap;
use std::sync::{Arc, OnceLock};

use serde::{Deserialize, Deserializer, Serialize};
use serde_json::{json, Value};
use superschematic_versiongraph::{self as graph, Op};
pub use superschematic_versiongraph::{Resolution, Take};

use crate::Error;

/// A tree of canonical rows by kind. A kind with no rows is absent, so the
/// kinds are in name order.
pub type Tree = BTreeMap<String, Vec<Value>>;

/// A problem in a tree that compose reports and validate lists: `code` is
/// `absent_parent`, `duplicate_entity_key`, `singleton`, `parent_cycle` or
/// `order_out_of_range`, and `entity_key` is `None` for a finding about a
/// whole kind.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct Finding {
    pub code: String,
    pub kind: String,
    #[serde(rename = "entityKey", default, skip_serializing_if = "Option::is_none")]
    pub entity_key: Option<String>,
    pub message: String,
}

/// One unit both sides of a merge changed differently: a column
/// (`/<column>`), an entry of a keyed or JSON Schema column, a group of
/// columns (`/<group>`), or the whole entity (path `""`), for an edit
/// against a delete and for two edits of an entity whose kind is one unit.
/// `base`, `ours` and `theirs` are the unit's canonical values, `None` where
/// the unit is absent on that side: a group's is the object of its columns,
/// the whole entity's its row. `columns` lists the columns of a group, or of
/// an entity that is one unit, that ours and theirs hold differently. The
/// authors are each side's author column.
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct Conflict {
    pub kind: String,
    #[serde(rename = "entityKey")]
    pub entity_key: String,
    pub path: String,
    #[serde(
        default,
        deserialize_with = "present",
        skip_serializing_if = "Option::is_none"
    )]
    pub base: Option<Value>,
    #[serde(
        default,
        deserialize_with = "present",
        skip_serializing_if = "Option::is_none"
    )]
    pub ours: Option<Value>,
    #[serde(
        default,
        deserialize_with = "present",
        skip_serializing_if = "Option::is_none"
    )]
    pub theirs: Option<Value>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub columns: Option<Vec<String>>,
    #[serde(
        rename = "oursAuthor",
        default,
        deserialize_with = "present",
        skip_serializing_if = "Option::is_none"
    )]
    pub ours_author: Option<Value>,
    #[serde(
        rename = "theirsAuthor",
        default,
        deserialize_with = "present",
        skip_serializing_if = "Option::is_none"
    )]
    pub theirs_author: Option<Value>,
}

/// Which input an entity's merged result came from: `side` is `ours`
/// (nothing to write onto ours), `theirs`, `merged` or `conflict`, and
/// `deleted` is true when the result is a delete.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct Outcome {
    pub kind: String,
    #[serde(rename = "entityKey")]
    pub entity_key: String,
    pub side: String,
    #[serde(default, skip_serializing_if = "std::ops::Not::not")]
    pub deleted: bool,
}

/// One entity two trees differ on: `operation` is `ADD`, `UPDATE` or
/// `DELETE`, and `row` is the later tree's row (its tombstone for a
/// `DELETE`, when it has one).
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct Change {
    pub kind: String,
    #[serde(rename = "entityKey")]
    pub entity_key: String,
    pub operation: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub row: Option<Value>,
}

/// A merge's result: the merged tree, the conflicts left, and every entity's
/// outcome.
#[derive(Debug)]
pub(crate) struct MergeOutput {
    pub merged: PreparedTree,
    pub conflicts: Vec<Conflict>,
    pub entities: Vec<Outcome>,
}

/// `"value": null` is a value (JSON null); only a missing member is `None`.
fn present<'de, D: Deserializer<'de>>(deserializer: D) -> Result<Option<Value>, D::Error> {
    Value::deserialize(deserializer).map(Some)
}

fn decode<T: for<'de> Deserialize<'de>>(op: Op, value: Value) -> Result<T, Error> {
    serde_json::from_value(value)
        .map_err(|e| Error::Invalid(format!("decode the {} result: {e}", op.name())))
}

/// The engine retains the original rows to index their storage columns.
/// Parse lazily so a refusal names the first operation's actual input side.
#[derive(Debug, Default)]
pub(crate) struct PreparedTree {
    rows: Tree,
    parsed: OnceLock<Result<graph::Tree, graph::Error>>,
    checked: OnceLock<Result<(), graph::Error>>,
}

impl From<Tree> for PreparedTree {
    fn from(rows: Tree) -> Self {
        Self {
            rows,
            ..Self::default()
        }
    }
}

impl PreparedTree {
    pub fn rows(&self) -> &Tree {
        &self.rows
    }

    pub fn into_rows(self) -> Tree {
        self.rows
    }

    fn parse(&self, graph: &graph::Graph, side: &str) -> Result<&graph::Tree, Error> {
        let result = self.parsed.get_or_init(|| {
            let rows = self
                .rows
                .iter()
                .map(|(kind, rows)| (kind.clone(), Value::Array(rows.clone())))
                .collect();
            graph::parse(graph, side, Value::Object(rows))
        });
        Ok(result.as_ref().map_err(Clone::clone)?)
    }

    /// Validate reports duplicate keys and out-of-range orders as findings.
    /// The other operations reject them, once per immutable tree.
    fn checked(&self, graph: &graph::Graph, side: &str) -> Result<&graph::Tree, Error> {
        let tree = self.parse(graph, side)?;
        self.checked
            .get_or_init(|| graph::check(graph, side, tree))
            .as_ref()
            .map_err(Clone::clone)?;
        Ok(tree)
    }
}

/// A tree the core returned, without the kinds that have no rows.
pub(crate) fn decode_tree(value: Value) -> Result<Tree, Error> {
    let Value::Object(members) = value else {
        return Err(Error::Invalid("decode tree: not an object".to_owned()));
    };
    let mut tree = Tree::new();
    for (kind, rows) in members {
        let Value::Array(rows) = rows else {
            return Err(Error::Invalid(format!("decode tree: {kind} is not a list")));
        };
        if !rows.is_empty() {
            tree.insert(kind, rows);
        }
    }
    Ok(tree)
}

/// The core over one descriptor, shared by the engine's storage bindings.
#[derive(Debug, Clone)]
pub(crate) struct Core {
    pub descriptor: Arc<Value>,
    graph: Arc<graph::Graph>,
}

impl Core {
    pub fn new(descriptor: Value) -> Result<Self, Error> {
        let graph = graph::Graph::from_value(descriptor.clone())?;
        Ok(Self {
            descriptor: Arc::new(descriptor),
            graph: Arc::new(graph),
        })
    }

    pub fn compose(
        &self,
        base: &PreparedTree,
        overlay: &PreparedTree,
    ) -> Result<(PreparedTree, Vec<Finding>), Error> {
        let mut out = graph::compose(
            &self.graph,
            base.checked(&self.graph, "base")?,
            overlay.checked(&self.graph, "overlay")?,
        );
        let tree = decode_tree(out["tree"].take())?;
        let findings = decode(Op::Compose, out["findings"].take())?;
        Ok((tree.into(), findings))
    }

    pub fn merge(
        &self,
        base: &PreparedTree,
        ours: &PreparedTree,
        theirs: &PreparedTree,
        resolutions: Vec<Resolution>,
    ) -> Result<MergeOutput, Error> {
        let mut out = graph::merge(
            &self.graph,
            base.checked(&self.graph, "base")?,
            ours.checked(&self.graph, "ours")?,
            theirs.checked(&self.graph, "theirs")?,
            resolutions,
        )?;
        Ok(MergeOutput {
            merged: decode_tree(out["merged"].take())?.into(),
            conflicts: decode(Op::Merge, out["conflicts"].take())?,
            entities: decode(Op::Merge, out["entities"].take())?,
        })
    }

    pub fn diff(&self, from: &PreparedTree, to: &PreparedTree) -> Result<Vec<Change>, Error> {
        let mut out = graph::diff(
            &self.graph,
            from.checked(&self.graph, "from")?,
            to.checked(&self.graph, "to")?,
        );
        decode(Op::Diff, out["changes"].take())
    }

    pub fn content_hash(&self, tree: &PreparedTree) -> Result<String, Error> {
        let mut out = graph::content_hash(&self.graph, tree.checked(&self.graph, "tree")?);
        decode(Op::ContentHash, out["contentHash"].take())
    }

    pub fn validate(&self, tree: &PreparedTree) -> Result<Vec<Finding>, Error> {
        let mut out = graph::validate(&self.graph, tree.parse(&self.graph, "tree")?);
        decode(Op::Validate, out["findings"].take())
    }

    pub fn arrange(
        &self,
        tree: &PreparedTree,
        kind: &str,
        parent: Option<&str>,
        keys: &[String],
    ) -> Result<Vec<Value>, Error> {
        let mut out = graph::arrange(
            &self.graph,
            tree.checked(&self.graph, "tree")?,
            &json!(kind),
            Some(&json!(parent)),
            &json!(keys),
        )?;
        decode(Op::Arrange, out["rows"].take())
    }

    pub fn steps(&self, epochs: Value, to: i64) -> Result<Vec<graph::Step>, Error> {
        graph::epoch_range(&json!(to), &json!(to))?;
        Ok(graph::parse_steps(&self.graph, epochs, to)?)
    }

    pub fn upgrade(
        &self,
        steps: &[graph::Step],
        from: i64,
        to: i64,
        tree: Tree,
    ) -> Result<PreparedTree, Error> {
        let (from, to) = graph::epoch_range(&json!(from), &json!(to))?;
        let rows = tree
            .into_iter()
            .map(|(kind, rows)| (kind, Value::Array(rows)))
            .collect();
        let (tree, rendered) =
            graph::upgrade_tree(&self.graph, steps, from, to, Value::Object(rows))?;
        Ok(PreparedTree {
            rows: decode_tree(rendered)?,
            parsed: OnceLock::from(Ok(tree)),
            checked: OnceLock::from(Ok(())),
        })
    }
}

/// `count` order keys that sort strictly between `before` and `after`, the
/// start and the end when absent or empty, as the other languages take an
/// empty bound: evenly spread, each as short as it can be (D137). The core
/// makes them, so every language makes the same keys.
pub fn order_keys(
    before: Option<&str>,
    after: Option<&str>,
    count: usize,
) -> Result<Vec<String>, Error> {
    let before = before.filter(|bound| !bound.is_empty());
    let after = after.filter(|bound| !bound.is_empty());
    let mut out = graph::order_keys(serde_json::Map::from_iter([
        ("before".to_owned(), json!(before)),
        ("after".to_owned(), json!(after)),
        ("count".to_owned(), json!(count)),
    ]))?;
    decode(Op::OrderKeys, out["keys"].take())
}

#[cfg(test)]
mod tests {
    use super::*;

    fn fixture() -> Core {
        let descriptor = serde_json::from_str(include_str!("../../testdata/fixture/recipe.json"))
            .expect("recipe descriptor");
        Core::new(descriptor).expect("checked graph")
    }

    fn step(position: i64) -> Value {
        json!({"entity_key": "Mix", "position": position, "instruction": "Mix", "timings": {}})
    }

    #[test]
    fn native_operations_match_the_document_binding_and_reuse_parsed_rows() {
        let core = fixture();
        let wire = |op, mut input: Value| {
            input["descriptor"] = (*core.descriptor).clone();
            graph::run(op, &serde_json::to_vec(&input).expect("input")).expect("wire operation")
        };
        let empty = PreparedTree::default();
        let rows = json!({"step": [step(2)]});
        let overlay = PreparedTree::from(decode_tree(rows.clone()).expect("rows"));
        let (tree, findings) = core.compose(&empty, &overlay).expect("compose");
        let composed = wire(Op::Compose, json!({"base": {}, "overlay": rows}));
        assert_eq!(
            tree.rows(),
            &decode_tree(composed["tree"].clone()).expect("wire tree")
        );
        assert_eq!(json!(findings), composed["findings"]);
        assert_eq!(
            json!(core.validate(&tree).expect("validate")),
            wire(Op::Validate, json!({"tree": rows}))["findings"]
        );
        let parsed = tree.parsed.get().expect("validated tree");
        assert!(tree.checked.get().is_none());
        assert_eq!(
            json!(core.diff(&empty, &tree).expect("diff")),
            wire(Op::Diff, json!({"from": {}, "to": rows}))["changes"]
        );
        let checked = tree.checked.get().expect("checked for diff");
        assert_eq!(
            core.content_hash(&tree).expect("hash"),
            wire(Op::ContentHash, json!({"tree": rows}))["contentHash"]
        );
        assert!(std::ptr::eq(parsed, tree.parsed.get().expect("same parse")));
        assert!(std::ptr::eq(
            checked,
            tree.checked.get().expect("same check")
        ));
        let merged = core.merge(&empty, &empty, &tree, vec![]).expect("merge");
        let wire_merge = wire(Op::Merge, json!({"base": {}, "ours": {}, "theirs": rows}));
        assert_eq!(
            merged.merged.rows(),
            &decode_tree(wire_merge["merged"].clone()).expect("merged")
        );
        assert_eq!(json!(merged.conflicts), wire_merge["conflicts"]);
        assert_eq!(json!(merged.entities), wire_merge["entities"]);
    }

    #[test]
    fn upgrade_keeps_the_checked_tree_for_later_reads() {
        let core = fixture();
        let rows = Tree::from([(
            "step".to_owned(),
            vec![step(3), json!({"entity_key":"Bake", "position":1})],
        )]);
        let upgraded = core.upgrade(&[], 1, 1, rows).expect("upgrade");
        assert!(upgraded.parsed.get().is_some());
        assert!(upgraded.checked.get().is_some());
        assert_eq!(upgraded.rows()["step"][0]["entity_key"], "Bake");
        let replay = PreparedTree::from(upgraded.rows().clone());
        assert!(core.diff(&upgraded, &replay).expect("diff").is_empty());
    }

    #[test]
    fn validation_reports_findings_but_checks_name_the_refused_side() {
        let core = fixture();
        for rows in [vec![step(1), step(1)], vec![step(9_007_199_254_740_992)]] {
            let tree = PreparedTree::from(Tree::from([("step".to_owned(), rows)]));
            let findings = core.validate(&tree).expect("findings");
            assert_eq!(findings.len(), 1);
            let error = core
                .diff(&PreparedTree::default(), &tree)
                .expect_err("invalid to");
            let input = json!({"descriptor": &*core.descriptor, "from": {}, "to": tree.rows()});
            let wire = graph::run(Op::Diff, &serde_json::to_vec(&input).expect("input"))
                .expect_err("wire error");
            assert_eq!(findings[0].code, wire.code);
            assert!(matches!(error, Error::Core(actual) if actual == wire));
        }
    }

    /// The keys are the core's, as its vectors hold them: between the start
    /// and the end, past the last key, and between two neighbors. A refusal
    /// keeps the core's code.
    #[test]
    fn order_keys_are_the_cores() {
        assert_eq!(order_keys(None, None, 2).expect("keys"), ["K", "f"]);
        // An empty bound is no bound, as Go, TypeScript and Python read it.
        assert_eq!(order_keys(Some(""), Some(""), 2).expect("keys"), ["K", "f"]);
        assert_eq!(
            order_keys(Some(""), Some("W"), 1).expect("keys"),
            order_keys(None, Some("W"), 1).expect("keys")
        );
        assert_eq!(order_keys(Some("z"), None, 1).expect("keys"), ["zV"]);
        assert_eq!(order_keys(Some("V"), Some("W"), 1).expect("keys"), ["VV"]);
        assert!(order_keys(Some("V"), Some("W"), 0)
            .expect("keys")
            .is_empty());
        match order_keys(Some("W"), Some("V"), 1) {
            Err(error) => assert_eq!(error.code(), Some("no_order_key"), "{error}"),
            Ok(keys) => panic!("keys below their lower bound: {keys:?}"),
        }
    }
}
