//! What a host that runs Formulas' sources does with a row (#1314), for the
//! Rust hosts of the core: development and runtime mode's request handler,
//! and the adapter a generated server runs on. The core itself runs no
//! function. A row's `pending` lists its stale formula fields with their
//! inputs, and its `settle` takes the values back; a field that gives its
//! source, one JavaScript function of an object of its inputs, is computed
//! by the host's evaluator, which is a [`FormulaRunner`] here, so nothing in
//! this crate depends on one (`superschematic-formulas` is one).
//!
//! It is the same work, in the same order, as the TypeScript hosts'
//! (`@superschematic/rules-handler`'s formulas.ts).

use serde_json::{Map, Value};

use crate::command::Caller;

/// The behavior whose fields a host with an evaluator computes. A type
/// composes it once and on no field, so its use's id is its name.
pub const FORMULAS: &str = "Formulas";

/// Why a source gave no value.
#[derive(Clone, Debug, PartialEq, Eq)]
pub enum FormulaError {
    /// What the source did, with the class a settle keeps. The same source
    /// and inputs fail the same way again.
    Failed { class: String, message: String },
    /// What the host lacked. It says nothing of the source, so nothing is
    /// settled with it and the field stays stale.
    Host(String),
}

/// Runs a formula's source. Both calls answer at once, so a host runs them
/// inside the transaction of the write that left a row stale.
pub trait FormulaRunner: Send + Sync {
    /// Whether a row can be computed with the source: it compiles, and it
    /// is one function. A define asks it.
    ///
    /// # Errors
    ///
    /// Why it is not, or that the host could not say.
    fn check(&self, source: &str) -> Result<(), FormulaError>;

    /// The value the source's function gives for an object of its inputs,
    /// null when it gives none.
    ///
    /// # Errors
    ///
    /// Why it gave none.
    fn evaluate(&self, source: &str, inputs: &Map<String, Value>) -> Result<Value, FormulaError>;
}

/// What settle takes of a row: the values computed, and the fields whose
/// function failed.
#[derive(Clone, Debug, Default, PartialEq)]
pub struct Computed {
    pub values: Map<String, Value>,
    pub errors: Map<String, Value>,
}

/// What an answer of pending, or one row of an answer of staleFormulas,
/// lists: the basis a settle gives back and the items.
#[derive(Clone, Debug, PartialEq)]
pub struct Pending {
    pub basis: String,
    pub items: Vec<Value>,
}

impl Pending {
    /// What an answer lists; `None` when it is no such answer.
    pub fn of(answer: &Value) -> Option<Pending> {
        Some(Pending {
            basis: answer.get("basis")?.as_str()?.to_owned(),
            items: answer.get("items")?.as_array()?.clone(),
        })
    }

    /// Computes the items in the order pending lists them, which is
    /// dependency order: each source is called with its inputs, and a value
    /// computed here is what a later field that awaits it reads. A field
    /// whose function is named and not given is left to the host's own
    /// code, and so is every field that awaits it, or awaits one this pass
    /// does not compute (a field of the row before). A field with an input
    /// that gave no value (a failed field, a set past its bound) is left to
    /// settle, which fails it with the input it read: the row is settled for
    /// it alone, with no value and no error given. `None` when there is
    /// nothing to settle.
    pub fn compute(&self, runner: &dyn FormulaRunner) -> Option<Computed> {
        let mut computed = Computed::default();
        // Whether a settle is owed for a field the core fails itself.
        let mut owed = false;
        for item in &self.items {
            let names = |member: &str| -> Vec<&str> {
                item.get(member)
                    .and_then(Value::as_array)
                    .map(|names| names.iter().filter_map(Value::as_str).collect())
                    .unwrap_or_default()
            };
            let awaits = names("awaits");
            if !names("failed").is_empty() {
                owed |= awaits.is_empty();
                continue;
            }
            let (Some(field), Some(source)) = (
                item.get("field").and_then(Value::as_str),
                item.get("source").and_then(Value::as_str),
            ) else {
                continue;
            };
            if awaits
                .iter()
                .any(|name| !computed.values.contains_key(*name))
            {
                continue;
            }
            let mut inputs = item
                .get("inputs")
                .and_then(Value::as_object)
                .cloned()
                .unwrap_or_default();
            for name in awaits {
                match computed.values.get(name) {
                    // A field that holds no value is no member of the inputs.
                    None | Some(Value::Null) => {
                        inputs.shift_remove(name);
                    }
                    Some(value) => {
                        inputs.insert(name.to_owned(), value.clone());
                    }
                }
            }
            match runner.evaluate(source, &inputs) {
                Ok(value) => {
                    computed.values.insert(field.to_owned(), value);
                }
                Err(FormulaError::Failed { class, message }) => {
                    let mut error = Map::new();
                    error.insert("class".into(), Value::from(class));
                    error.insert("message".into(), Value::from(message));
                    computed
                        .errors
                        .insert(field.to_owned(), Value::Object(error));
                }
                Err(FormulaError::Host(_)) => {}
            }
        }
        let nothing = !owed && computed.values.is_empty() && computed.errors.is_empty();
        (!nothing).then_some(computed)
    }

    /// The params of the settle of what was computed.
    pub fn settle(&self, computed: Computed) -> Value {
        let mut params = Map::new();
        params.insert("basis".into(), Value::from(self.basis.clone()));
        params.insert("values".into(), Value::Object(computed.values));
        params.insert("errors".into(), Value::Object(computed.errors));
        Value::Object(params)
    }
}

/// The caller that settles a type's formulas: the host's, holding the
/// permission the type's Formulas config names, which pending and settle
/// ask for. `None` for a config that names none.
pub fn settling_caller(caller: &Caller, config: &Value) -> Option<Caller> {
    let permission = config.get("permission").and_then(Value::as_str)?;
    let mut caller = caller.clone();
    if !caller.permissions.iter().any(|held| held == permission) {
        caller.permissions.push(permission.to_owned());
    }
    Some(caller)
}

/// The sources a Formulas config gives, each with its field's name, in the
/// config's order.
pub fn sources_of(config: &Value) -> impl Iterator<Item = (&str, &str)> {
    config
        .get("fields")
        .and_then(Value::as_object)
        .into_iter()
        .flatten()
        .filter_map(|(field, entry)| Some((field.as_str(), entry.get("source")?.as_str()?)))
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::json;

    /// Doubles `n`, fails a source named "bad" and has no host for "gone".
    struct Double;

    impl FormulaRunner for Double {
        fn check(&self, _source: &str) -> Result<(), FormulaError> {
            Ok(())
        }

        fn evaluate(
            &self,
            source: &str,
            inputs: &Map<String, Value>,
        ) -> Result<Value, FormulaError> {
            match source {
                "bad" => Err(FormulaError::Failed {
                    class: "threw".into(),
                    message: "no".into(),
                }),
                "gone" => Err(FormulaError::Host("no memory".into())),
                "none" => Ok(Value::Null),
                _ => Ok(inputs
                    .get(source)
                    .and_then(Value::as_i64)
                    .map_or(Value::from("absent"), |n| Value::from(n * 2))),
            }
        }
    }

    fn item(field: &str, source: &str, inputs: Value, awaits: Value, failed: Value) -> Value {
        json!({"field": field, "source": source, "inputs": inputs, "awaits": awaits, "failed": failed})
    }

    fn compute(items: Vec<Value>) -> Option<Computed> {
        Pending {
            basis: "b".into(),
            items,
        }
        .compute(&Double)
    }

    #[test]
    fn a_chain_reads_what_was_computed_before_it() {
        let computed = compute(vec![
            item("a", "n", json!({"n": 2}), json!([]), json!([])),
            item("b", "a", json!({"a": 9}), json!(["a"]), json!([])),
            item("c", "none", json!({}), json!([]), json!([])),
            item("d", "c", json!({"c": 1}), json!(["c"]), json!([])),
        ])
        .expect("a settle");
        assert_eq!(
            Value::Object(computed.values),
            json!({"a": 4, "b": 8, "c": null, "d": "absent"})
        );
        assert!(computed.errors.is_empty());
    }

    #[test]
    fn a_field_that_waits_or_whose_host_failed_is_left() {
        assert_eq!(
            compute(vec![
                item(
                    "a",
                    "previous.a",
                    json!({}),
                    json!(["previous.a"]),
                    json!([])
                ),
                item("b", "gone", json!({}), json!([]), json!([])),
                item("c", "b", json!({}), json!(["b"]), json!([])),
                json!({"field": "d", "function": "f", "inputs": {}, "awaits": [], "failed": []}),
            ]),
            None
        );
    }

    #[test]
    fn a_failure_is_an_error_of_its_class_and_a_failed_input_owes_a_settle() {
        let computed = compute(vec![
            item("a", "bad", json!({}), json!([]), json!([])),
            item("b", "n", json!({}), json!([]), json!(["a"])),
        ])
        .expect("a settle");
        assert!(computed.values.is_empty());
        assert_eq!(
            Value::Object(computed.errors),
            json!({"a": {"class": "threw", "message": "no"}})
        );
        let owed = compute(vec![item("b", "n", json!({}), json!([]), json!(["a"]))]);
        assert_eq!(owed, Some(Computed::default()));
    }
}
