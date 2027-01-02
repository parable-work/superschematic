//! The fields a read of a row computes (D103, D104's step 4), beyond the
//! row's own fields and its uses' owned ones: what a get and a list show
//! for each use whose declaration names a field it gives no type, a field
//! no row holds. The core's read command ([`superschematic_rules::Action::Read`])
//! gives both kinds, as a table adapter serves them (#587):
//!
//! - the fields a use computes from the row and its own sub-tables at the
//!   read's time ([`superschematic_rules::Behavior::read_fields_at`]):
//!   Timers' `deadlines`, Revisions' `pendingProposals`, Lease's `active`;
//! - the fields a use computes through reads of other rows
//!   ([`superschematic_rules::Behavior::read_view`]): Rollups' `values`
//!   over the rows that point at the row, Dependencies' `blocked` over its
//!   blockers' statuses.
//!
//! Each is named as the use's other fields are ([`owned_field_name`]): a
//! field anchor's name then the field's (`blockersBlocked`), a type
//! anchor's the behavior's storage key then the field's
//! (`rollupsValues`). A read computes them as the caller, at the
//! request's time, and writes nothing.

use serde_json::{Map, Value};
use superschematic_rules::{Action, Command, Refusal};

use crate::bridge::{Bridge, Held, Ran};
use crate::document::{owned_field_name, Model, Use};
use crate::handler::{holds, Context, Handler, Live, Reads};
use crate::store::StoredRow;

impl Handler<'_> {
    /// The uses of a type whose declarations name a field computed at a
    /// read, in list order.
    fn computing<'m>(&self, model: &'m Model) -> Vec<&'m Use> {
        model
            .uses
            .iter()
            .filter(|used| {
                self.declarations()
                    .get(&used.spec.behavior)
                    .is_some_and(|declared| !declared.computed.is_empty())
            })
            .collect()
    }

    /// Each row's computed fields, by the name a response gives each, in
    /// the rows' order; `Ok(None)` while the store has not answered the
    /// reads they need. A type whose uses compute nothing asks for nothing.
    pub(crate) fn views(
        &self,
        live: &Live,
        model: &Model,
        rows: &[&StoredRow],
        context: &Context,
        reads: &mut Reads<'_>,
    ) -> Result<Option<Vec<Map<String, Value>>>, Refusal> {
        let computing = self.computing(model);
        if computing.is_empty() || rows.is_empty() {
            return Ok(Some(vec![Map::new(); rows.len()]));
        }
        let fallback;
        let spec = match live.specs.get(&model.name) {
            Some(spec) => spec,
            None => {
                fallback = model.spec();
                &fallback
            }
        };
        let readable = |schema: &str| {
            self.allows_in(
                context.namespace(),
                &context.caller,
                crate::access::Action::Read,
                schema,
            )
        };
        let reader = live.reader(&context.caller);
        let bridge = Bridge {
            core: self.core(),
            specs: &live.specs,
            hearing: &live.hearing,
            own: None,
            readable: Some(&readable),
            reading: self.reading(),
            keeps: &live.keeps,
            namespace: context.namespace(),
            holds: holds(live, reader.as_ref(), Held::AsCaller),
        };
        let effective = bridge.effective_spec(spec);
        let bound = self.core().bind_reads(&effective)?;
        let page = rows.iter().map(|row| (row.id.as_str(), *row)).collect();
        let mut out = Vec::with_capacity(rows.len());
        for row in rows {
            let command = Command::new(
                context.caller.clone(),
                context.now,
                Action::Read {
                    key: row.id.clone(),
                },
            )
            .with_request(context.request.clone())
            .with_namespace(context.namespace());
            let read = match bridge.run_with_rows(spec, &command, reads.answers, &page, |answers| {
                bound.run(&command, answers)
            }) {
                Ran::Read(need) => {
                    for read in need {
                        reads.ask(read);
                    }
                    continue;
                }
                Ran::Refused(refusal) => return Err(refusal),
                Ran::Changed(changed) => changed.changes.result.clone(),
            };
            let mut fields = Map::new();
            for used in &computing {
                let Some(Value::Object(computed)) = read.get(used.id()) else {
                    continue;
                };
                for (name, value) in computed {
                    if value.is_null() {
                        continue;
                    }
                    let field =
                        owned_field_name(used.spec.field(), &used.spec.behavior, name, false);
                    fields.insert(field, value.clone());
                }
            }
            out.push(fields);
        }
        if reads.waiting() || out.len() != rows.len() {
            return Ok(None);
        }
        Ok(Some(out))
    }
}

/// A rendered row with its computed fields merged in.
pub(crate) fn with_view(mut rendered: Value, view: Map<String, Value>) -> Value {
    if let Value::Object(fields) = &mut rendered {
        // The version stays last, as a response writes it.
        let version = fields.shift_remove("_version");
        fields.extend(view);
        if let Some(version) = version {
            fields.insert("_version".to_owned(), version);
        }
    }
    rendered
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::{document, Declarations, StoreAnswers};
    use serde_json::json;
    use std::sync::atomic::{AtomicUsize, Ordering};
    use std::sync::Arc;
    use superschematic_rules::{
        Behavior, Caller, ConfigError, ConfigTarget, Core, Declaration, Hook, View,
    };

    struct Probe(Arc<AtomicUsize>);

    impl Behavior for Probe {
        type Config = Value;

        fn declaration(&self) -> Declaration {
            Declaration::new("Probe").computed("label")
        }

        fn parse_config(&self, raw: &Value, _: &ConfigTarget<'_>) -> Result<Value, ConfigError> {
            self.0.fetch_add(1, Ordering::Relaxed);
            Ok(raw["version"].clone())
        }

        fn read_view(&self, view: &View<'_, Value>) -> Hook<Map<String, Value>> {
            let label = json!([view.config(), view.key(), view.own()["title"]]);
            Ok(Map::from_iter([("label".to_owned(), label)]))
        }
    }

    #[test]
    fn a_page_binds_once_and_keeps_each_rows_own_inputs() {
        let parses = Arc::new(AtomicUsize::new(0));
        let core = Core::new().with(Probe(parses.clone()));
        let declarations =
            Declarations::from_files([r#"{"name":"Probe","fields":[{"name":"label"}]}"#]).unwrap();
        let handler = Handler::new(&core, &declarations);
        let context = Context::new(Caller::new("admin", ["edit"]), 1, "list", 1);
        let rows: Vec<_> = (0..32)
            .map(|i| StoredRow {
                id: format!("o{i}"),
                data: Map::from_iter([("title".to_owned(), json!(format!("Order {i}")))]),
                ..StoredRow::default()
            })
            .collect();
        let page: Vec<_> = rows.iter().collect();
        let mut live = Live::default();
        for version in [1, 2] {
            let model = document::read(
                &json!({
                    "name": "Order",
                    "fields": [{"name":"title","typeRef":{"name":"string"}}],
                    "behaviors": [{"name": "Probe","config":{"version":version}}]
                }),
                &declarations,
            )
            .unwrap();
            live.specs.insert(model.name.clone(), model.spec());
            live.models.insert(model.name.clone(), model.clone());
            let mut reads = Reads {
                answers: &StoreAnswers::new(),
                need: Default::default(),
            };
            let empty = handler
                .views(&live, &model, &[], &context, &mut reads)
                .unwrap()
                .unwrap();
            assert!(empty.is_empty());
            assert_eq!(parses.load(Ordering::Relaxed), version - 1);
            let fields = handler
                .views(&live, &model, &page, &context, &mut reads)
                .unwrap()
                .unwrap();
            assert_eq!(parses.load(Ordering::Relaxed), version);
            assert_eq!(fields.len(), rows.len());
            assert!(reads.need.is_empty());
            for (i, computed) in fields.iter().enumerate() {
                assert_eq!(
                    computed["probeLabel"],
                    json!([version, format!("o{i}"), format!("Order {i}")])
                );
            }
        }
    }
}
