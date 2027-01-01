//! What a runtime host with a formula evaluator computes again after a
//! publish (#1314): the rows of each type whose Formulas gives a source and
//! whose definition, or a formula of it, the publish moved. The publish
//! answers first. The types it left are worked off by the runner's passes
//! ([`Runtime::run_due_in`]), one page of [`RECALCULATE_PAGE`] rows a pass
//! before the queues, each row settled in a transaction of its own by the
//! type as it is live then.
//!
//! The types left are kept in the process that published. When it stops
//! before it is done, the rest of the rows keep the values they had until a
//! write of the row, or [`Runtime::recalculate`], settles them.

use std::collections::{BTreeMap, VecDeque};
use std::sync::Arc;

use serde_json::Value;
use superschematic_rules::formulas::{self, FormulaRunner, FORMULAS};
use superschematic_rules::{Code, Refusal};
use superschematic_rules_handler::{recalculate_page, Handler, Reading, Recalculated};

use crate::record::type_document;
use crate::Runtime;

/// The types publishes left to compute again, by namespace.
#[derive(Debug, Default)]
pub(crate) struct Recalculations(BTreeMap<String, VecDeque<Left>>);

/// A type under way, and where its next page starts.
#[derive(Debug)]
struct Left {
    type_name: String,
    cursor: Option<String>,
}

impl Recalculations {
    /// Move the queue with its store when a server takes it or returns it.
    #[cfg(feature = "server")]
    pub(crate) fn take_from(&mut self, from: &mut Self, namespace: &str) {
        if let Some((name, left)) = from.0.remove_entry(namespace) {
            self.0.insert(name, left);
        }
    }

    /// Takes in the types a publish moved, by its summary: the ones whose
    /// document changed and the ones a behavior named stale. One already
    /// under way starts over.
    pub fn published(&mut self, namespace: &str, summary: &Value, documents: &[Value]) {
        let named = |member: &str| {
            summary
                .get(member)
                .and_then(Value::as_array)
                .into_iter()
                .flatten()
        };
        let moved = named("changed")
            .chain(named("stale"))
            .filter_map(|entry| entry.as_str().or_else(|| entry.get("type")?.as_str()));
        let left = self.0.entry(namespace.to_owned()).or_default();
        for type_name in moved {
            if !gives_sources(documents, type_name) {
                continue;
            }
            match left.iter_mut().find(|left| left.type_name == type_name) {
                Some(left) => left.cursor = None,
                None => left.push_back(Left {
                    type_name: type_name.to_owned(),
                    cursor: None,
                }),
            }
        }
        if left.is_empty() {
            self.0.remove(namespace);
        }
    }
}

/// Whether a type of the documents has a formula that gives its source.
fn gives_sources(documents: &[Value], type_name: &str) -> bool {
    type_document(documents, type_name)
        .as_ref()
        .and_then(|document| document.get("types")?.get(type_name)?.get("behaviors"))
        .and_then(Value::as_array)
        .into_iter()
        .flatten()
        .filter(|used| used.get("name").is_some_and(|name| name == FORMULAS))
        .filter_map(|used| used.get("config"))
        .any(|config| formulas::sources_of(config).next().is_some())
}

impl Runtime {
    /// The host with an evaluator that runs a Formulas field's source
    /// (#1314), `superschematic-formulas`' Evaluator say. A publish takes a
    /// source the evaluator does not refuse, and a write settles the rows
    /// it leaves stale in its own transaction as the runner
    /// ([`Runtime::with_runner`]), which a settle gives the permission the
    /// type's config names. Once a publish moves a source, the runner's
    /// passes compute the type's rows again. Without an evaluator a publish
    /// that gives a source is refused, and a database that holds one is not
    /// served.
    pub fn with_formulas(mut self, evaluator: Arc<dyn FormulaRunner>) -> Self {
        self.formulas = Some(evaluator);
        self.store.evaluates = true;
        for store in self.namespaces.values_mut() {
            store.evaluates = true;
        }
        self
    }

    /// Whether rows of `namespace` are left to compute again after a
    /// publish of this host.
    pub fn is_recalculating(&self, namespace: &str) -> bool {
        self.recalculations
            .0
            .contains_key(self.effective_namespace(namespace))
    }

    /// Computes again every row of a type of `namespace` that holds a stale
    /// formula, a page of rows at a time and each row in a transaction of
    /// its own (#1314): how many rows and fields it settled. Nothing on a
    /// host with no evaluator, or for a type that composes no Formulas.
    pub fn recalculate(
        &mut self,
        namespace: &str,
        type_name: &str,
    ) -> Result<Recalculated, Refusal> {
        let mut done = Recalculated::default();
        while let Some(page) = self.recalculate_from(namespace, type_name, done.next.as_deref())? {
            done.rows += page.rows;
            done.settled += page.settled;
            done.failed += page.failed;
            done.wrote |= page.wrote;
            done.next = page.next;
            if done.next.is_none() {
                break;
            }
        }
        Ok(done)
    }

    /// One pass over what publishes left in a namespace: a page of the
    /// first type. A type whose describe or list is refused is given up,
    /// and one the database could not answer for (a plan in progress, a
    /// connection lost) is left for the next pass.
    pub(crate) fn recalculate_pass(&mut self, namespace: &str) {
        let namespace = self.effective_namespace(namespace).to_owned();
        let Some(left) = self.recalculations.0.get_mut(&namespace) else {
            return;
        };
        let Some(first) = left.pop_front() else {
            self.recalculations.0.remove(&namespace);
            return;
        };
        let next =
            match self.recalculate_from(&namespace, &first.type_name, first.cursor.as_deref()) {
                Ok(page) => page.and_then(|page| page.next).map(Some),
                Err(refusal) if matches!(refusal.code, Code::Busy | Code::Internal) => {
                    Some(first.cursor)
                }
                Err(_) => None,
            };
        let left = self.recalculations.0.entry(namespace.clone()).or_default();
        if let Some(cursor) = next {
            // To the back, so every type of the publish gets its turn.
            left.push_back(Left {
                type_name: first.type_name,
                cursor,
            });
        }
        if left.is_empty() {
            self.recalculations.0.remove(&namespace);
        }
    }

    fn recalculate_from(
        &mut self,
        namespace: &str,
        type_name: &str,
        cursor: Option<&str>,
    ) -> Result<Option<Recalculated>, Refusal> {
        let Some(formulas) = self.formulas.clone() else {
            return Ok(None);
        };
        let (core, declarations) = (self.core.clone(), self.declarations.clone());
        let (policy, runner) = (self.policy.clone(), self.runner.clone());
        let handler = Handler::new(&core, &declarations)
            .with_policy(&policy)
            .with_reading(Reading::Queries)
            .with_formulas(&*formulas, &runner);
        let now = (self.clock)();
        let Some(store) = self.store_for_mut(namespace, false)? else {
            return Ok(None);
        };
        let page = recalculate_page(&handler, store, now, type_name, cursor, &mut || {
            (
                uuid::Uuid::new_v4().to_string(),
                uuid::Uuid::new_v4().as_u128(),
            )
        })?;
        if let Some(page) = &page {
            self.announce(page.wrote, &page.signals);
        }
        Ok(page)
    }
}
