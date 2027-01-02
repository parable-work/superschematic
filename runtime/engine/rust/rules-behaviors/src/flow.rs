//! Shared Workflow selection and configuration reads. A config can name
//! a Workflow by its use id, or rely on the type having exactly one.
//! Timers and Reactions require a Workflow only at rules that read one.
//!
//! Reconcile reads a Workflow's transitions as paths (D104): the fewest
//! transitions from a state to another ([`path`]) and every state a state
//! reaches ([`reachable`]).

use std::collections::VecDeque;

use serde_json::Value;
use superschematic_rules::{ConfigError, ConfigTarget, TypeSpec, UseSpec};

use crate::workflow;

/// Resolve the use once. Only a caller that actually reads the status
/// needs to refuse a missing or ambiguous choice.
#[derive(Debug)]
pub(crate) enum Status<'a> {
    None,
    Of(&'a UseSpec),
    Several(String),
}

fn workflows(uses: &[UseSpec]) -> impl Iterator<Item = &UseSpec> {
    uses.iter().filter(|entry| entry.behavior == workflow::NAME)
}

fn ids<'a>(entries: impl Iterator<Item = &'a UseSpec>) -> String {
    let ids: Vec<_> = entries.map(UseSpec::id).collect();
    if ids.is_empty() {
        "none".to_owned()
    } else {
        ids.join(", ")
    }
}

impl<'a> Status<'a> {
    pub fn of(uses: &'a [UseSpec]) -> Self {
        Self::matching(uses, None)
    }

    /// ServiceClock requires uniqueness even for an explicit name.
    pub fn matching(uses: &'a [UseSpec], named: Option<&str>) -> Self {
        let mut matches = workflows(uses).filter(|entry| named.is_none_or(|id| entry.id() == id));
        let Some(first) = matches.next() else {
            return Self::None;
        };
        match matches.next() {
            None => Self::Of(first),
            Some(second) => Self::Several(ids([first, second].into_iter().chain(matches))),
        }
    }

    /// An explicit status must resolve even when no rule reads it.
    pub fn named(uses: &'a [UseSpec], named: Option<&str>) -> Result<Self, ConfigError> {
        let Some(named) = named else {
            return Ok(Self::of(uses));
        };
        workflows(uses)
            .find(|entry| entry.id() == named)
            .map(Self::Of)
            .ok_or_else(|| {
                format!(
                    "status \"{named}\" is not a Workflow of the type (its Workflows: {})",
                    ids(workflows(uses))
                )
                .into()
            })
    }

    pub fn entry(&self) -> Option<&'a UseSpec> {
        match self {
            Self::Of(entry) => Some(*entry),
            _ => None,
        }
    }

    /// Keep caller-specific diagnostics lazy, including runtime defects.
    pub fn require<E>(
        &self,
        missing: impl FnOnce() -> E,
        several: impl FnOnce(&str) -> E,
    ) -> Result<&'a UseSpec, E> {
        match self {
            Self::None => Err(missing()),
            Self::Of(entry) => Ok(*entry),
            Self::Several(ids) => Err(several(ids)),
        }
    }

    pub fn reads(&self, at: &str) -> Result<&'a UseSpec, ConfigError> {
        self.require(
            || format!("{at} reads the status of Workflow, which the type does not list").into(),
            |ids| format!("{at} reads the status of Workflow, and the type has several ({ids}): status names the field whose Workflow it reads").into(),
        )
    }
}

/// A linked table with zero or several Workflows has no single status.
pub(crate) fn one_workflow(spec: &TypeSpec) -> Option<(String, Value)> {
    let entry = Status::of(&spec.uses).entry()?;
    Some((entry.id().to_owned(), entry.config_or_empty()))
}

/// A view of a Workflow config before Workflow's own validation. The
/// usual reader defaults an absent initial state to the empty string.
/// Timers and Holds distinguish absence, and Reactions also checks
/// transitions with only one endpoint.
#[derive(Clone, Debug, PartialEq, Eq)]
pub(crate) struct Flow<I = String, T = String> {
    pub use_id: String,
    pub states: Vec<String>,
    pub initial: I,
    pub transitions: Vec<(T, T)>,
}

impl<I, T> Flow<I, T> {
    pub fn has_state(&self, state: &str) -> bool {
        self.states.iter().any(|known| known == state)
    }

    /// Whether a check against the states refuses a state: the flow reads
    /// states, and the state is none of them.
    pub fn lacks(&self, state: &str) -> bool {
        !self.states.is_empty() && !self.has_state(state)
    }

    /// The states, as a refusal lists them.
    pub fn listed(&self) -> String {
        self.states.join(", ")
    }
}

/// Whether a transition of a Workflow's, by its `from` and `to`, leads
/// from one state to another.
pub(crate) fn leads(transitions: &[(String, String)], from: &str, to: &str) -> bool {
    transitions
        .iter()
        .any(|(source, target)| source == from && target == to)
}

/// The states after `from` along the fewest transitions that lead to `to`
/// (D104): breadth first, each state's transitions in the config's order,
/// so of two paths of one length the one whose first differing step the
/// config lists first; `Some(vec![])` when `from` is `to`, `None` when no
/// transitions lead there.
pub(crate) fn path(transitions: &[(String, String)], from: &str, to: &str) -> Option<Vec<String>> {
    if from == to {
        return Some(Vec::new());
    }
    // Each state reached, with the index of the one it was reached from.
    let mut reached: Vec<(&str, Option<usize>)> = vec![(from, None)];
    let mut queue: VecDeque<usize> = VecDeque::from([0]);
    while let Some(at) = queue.pop_front() {
        let state = reached[at].0;
        for (_, target) in transitions.iter().filter(|(source, _)| source == state) {
            if reached.iter().any(|(known, _)| known == target) {
                continue;
            }
            reached.push((target, Some(at)));
            if target == to {
                let mut steps = Vec::new();
                let mut back = Some(reached.len() - 1);
                while let Some(index) = back {
                    let (state, parent) = reached[index];
                    if parent.is_some() {
                        steps.push(state.to_owned());
                    }
                    back = parent;
                }
                steps.reverse();
                return Some(steps);
            }
            queue.push_back(reached.len() - 1);
        }
    }
    None
}

/// Every state the transitions lead to from a state, itself included,
/// breadth first from it.
pub(crate) fn reachable(transitions: &[(String, String)], from: &str) -> Vec<String> {
    let mut reached: Vec<String> = vec![from.to_owned()];
    let mut next = 0;
    while next < reached.len() {
        let state = reached[next].clone();
        next += 1;
        for (_, target) in transitions.iter().filter(|(source, _)| *source == state) {
            if !reached.contains(target) {
                reached.push(target.clone());
            }
        }
    }
    reached
}

/// The Workflow the config's `status` names, or the type's one Workflow.
pub(crate) fn flow_of(target: &ConfigTarget<'_>, named: Option<&str>) -> Result<Flow, ConfigError> {
    Ok(from_entry(
        Status::named(target.uses(), named)?.reads("it")?,
    ))
}

/// A field or gate that requires a Workflow names itself in the missing
/// case. An ambiguous choice has the same diagnostic as `flow_of`.
pub(crate) fn required_by(
    target: &ConfigTarget<'_>,
    missing: impl FnOnce() -> ConfigError,
) -> Result<Flow, ConfigError> {
    match Status::of(target.uses()) {
        Status::None => Err(missing()),
        status => Ok(from_entry(status.reads("it")?)),
    }
}

fn from_entry(entry: &UseSpec) -> Flow {
    let raw = entry.config.as_ref().unwrap_or(&Value::Null);
    let states = strict_states(raw).unwrap_or_default();
    let flow = read(entry.id(), raw, states);
    Flow {
        use_id: flow.use_id,
        states: flow.states,
        initial: flow.initial.unwrap_or_default(),
        transitions: flow.transitions,
    }
}

/// Readers that keep the string states even if another state is malformed.
pub(crate) fn state_strings(raw: &Value) -> Option<Vec<String>> {
    Some(
        raw.get("states")?
            .as_array()?
            .iter()
            .filter_map(Value::as_str)
            .map(str::to_owned)
            .collect(),
    )
}

fn strict_states(raw: &Value) -> Option<Vec<String>> {
    raw.get("states")?
        .as_array()?
        .iter()
        .map(|s| s.as_str().map(str::to_owned))
        .collect()
}

pub(crate) fn initial<'a>(raw: &'a Value, states: &'a [String]) -> Option<&'a str> {
    raw.get("initial")
        .and_then(Value::as_str)
        .or_else(|| states.first().map(String::as_str))
}

fn endpoints(edge: &Value) -> (Option<&str>, Option<&str>) {
    (
        edge.get("from").and_then(Value::as_str),
        edge.get("to").and_then(Value::as_str),
    )
}

fn read(use_id: &str, raw: &Value, states: Vec<String>) -> Flow<Option<String>> {
    let initial = initial(raw, &states).map(str::to_owned);
    let transitions = raw
        .get("transitions")
        .and_then(Value::as_array)
        .into_iter()
        .flatten()
        .map(endpoints)
        .filter_map(|(from, to)| Some((from?.to_owned(), to?.to_owned())))
        .collect();
    Flow {
        use_id: use_id.to_owned(),
        states,
        initial,
        transitions,
    }
}

impl Flow<Option<String>> {
    /// Holds checks the available states even without transitions.
    pub fn partial(entry: &UseSpec) -> Option<Self> {
        let raw = entry.config.as_ref()?;
        Some(read(entry.id(), raw, state_strings(raw)?))
    }

    /// Timers checks deadlines only against a list of string states and
    /// a list of transitions. Other shapes are Workflow's to refuse.
    pub fn complete(entry: &UseSpec) -> Option<Self> {
        let raw = entry.config.as_ref()?;
        raw.get("transitions")?.as_array()?;
        Some(read(entry.id(), raw, strict_states(raw)?))
    }
}

pub(crate) type ReactionFlow = Flow<(), Option<String>>;

impl ReactionFlow {
    /// A reaction can test just the destination of a transition.
    pub fn for_rules(entry: &UseSpec) -> Option<Self> {
        let raw = entry.config.as_ref()?;
        let states = raw
            .get("states")?
            .as_array()?
            .iter()
            .map(state_text)
            .collect();
        let transitions = raw
            .get("transitions")?
            .as_array()?
            .iter()
            .map(endpoints)
            .map(|(from, to)| (from.map(str::to_owned), to.map(str::to_owned)))
            .collect();
        Some(Flow {
            use_id: entry.id().to_owned(),
            states,
            initial: (),
            transitions,
        })
    }
}

/// The spelling of a state in a Reactions or Rollups refusal.
pub(crate) fn state_text(state: &Value) -> String {
    match state {
        Value::String(state) => state.clone(),
        other => other.to_string(),
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::json;

    #[test]
    fn implicit_named_and_optional_status_use_only_workflows_in_declaration_order() {
        let spec = TypeSpec::new("Ticket").with(UseSpec::on_field("owner", "Identity", None));
        let target = ConfigTarget::new(&spec, 0);
        assert_eq!(one_workflow(&spec), None);
        assert_eq!(
            flow_of(&target, None).unwrap_err().to_string(),
            "it reads the status of Workflow, which the type does not list"
        );
        assert_eq!(
            flow_of(&target, Some("owner")).unwrap_err().to_string(),
            "status \"owner\" is not a Workflow of the type (its Workflows: none)"
        );

        let raw = json!({"states":["new","ready"],"initial":"ready","transitions":[]});
        let spec = spec.with(UseSpec::on_field("stage", workflow::NAME, raw.clone()));
        assert_eq!(one_workflow(&spec), Some(("stage".into(), raw)));
        let spec = spec.with(UseSpec::on_type(workflow::NAME, None));
        let target = ConfigTarget::new(&spec, 0);
        assert_eq!(one_workflow(&spec), None);
        assert_eq!(
            flow_of(&target, Some("owner")).unwrap_err().to_string(),
            "status \"owner\" is not a Workflow of the type (its Workflows: stage, Workflow)"
        );
        assert_eq!(
            flow_of(&target, None).unwrap_err().to_string(),
            "it reads the status of Workflow, and the type has several (stage, Workflow): status names the field whose Workflow it reads"
        );
        let flow = flow_of(&target, Some("stage")).unwrap();
        assert_eq!(flow.use_id, "stage");
        assert_eq!(flow.initial, "ready");
        assert_eq!(flow_of(&target, Some(workflow::NAME)).unwrap().initial, "");
    }

    #[test]
    fn the_clock_requires_a_unique_match_even_in_a_partial_spec() {
        let uses = [
            UseSpec::on_field("stage", workflow::NAME, None),
            UseSpec::on_field("stage", workflow::NAME, None),
        ];
        assert!(matches!(
            Status::matching(&uses, Some("stage")),
            Status::Several(_)
        ));
        assert!(matches!(
            Status::matching(&uses, Some("other")),
            Status::None
        ));
        assert!(std::ptr::eq(
            Status::named(&uses, Some("stage"))
                .unwrap()
                .entry()
                .unwrap(),
            &uses[0]
        ));
    }

    #[test]
    fn each_reader_preserves_the_checks_it_can_make_before_workflow_validation() {
        let raw = json!({"states":[0,"ready"], "transitions":[{"to":"ready"}]});
        let spec = TypeSpec::new("Ticket").with(UseSpec::on_type(workflow::NAME, raw));
        let entry = &spec.uses[0];
        let strict = flow_of(&ConfigTarget::new(&spec, 0), None).unwrap();
        assert!(strict.states.is_empty() && strict.transitions.is_empty());
        assert!(Flow::complete(entry).is_none());
        let partial = Flow::partial(entry).unwrap();
        assert_eq!(partial.states, ["ready"]);
        assert_eq!(partial.initial.as_deref(), Some("ready"));
        assert!(partial.transitions.is_empty());
        let rules = ReactionFlow::for_rules(entry).unwrap();
        assert_eq!(rules.states, ["0", "ready"]);
        assert_eq!(rules.transitions, [(None, Some("ready".into()))]);

        let empty = UseSpec::on_type(workflow::NAME, json!({"states":[]}));
        assert_eq!(Flow::partial(&empty).unwrap().initial, None);
        assert!(Flow::complete(&empty).is_none());
        assert!(ReactionFlow::for_rules(&empty).is_none());
    }

    fn edges(pairs: &[(&str, &str)]) -> Vec<(String, String)> {
        pairs
            .iter()
            .map(|(from, to)| ((*from).to_owned(), (*to).to_owned()))
            .collect()
    }

    fn states(names: &[&str]) -> Option<Vec<String>> {
        Some(names.iter().map(|name| (*name).to_owned()).collect())
    }

    #[test]
    fn a_path_is_the_fewest_transitions_its_tie_broken_by_the_configs_order() {
        let diamond = edges(&[
            ("draft", "left"),
            ("draft", "right"),
            ("left", "done"),
            ("right", "done"),
            ("done", "draft"),
        ]);
        assert_eq!(path(&diamond, "draft", "done"), states(&["left", "done"]));
        assert_eq!(path(&diamond, "done", "right"), states(&["draft", "right"]));
        assert_eq!(path(&diamond, "left", "left"), states(&[]));
        // Listed the other way, the other path is the first.
        let swapped = edges(&[
            ("draft", "right"),
            ("draft", "left"),
            ("left", "done"),
            ("right", "done"),
        ]);
        assert_eq!(path(&swapped, "draft", "done"), states(&["right", "done"]));
        // A shorter path wins over one the config lists first.
        let short = edges(&[("a", "b"), ("b", "c"), ("c", "d"), ("a", "d")]);
        assert_eq!(path(&short, "a", "d"), states(&["d"]));
    }

    #[test]
    fn no_path_leads_out_of_a_terminal_state_and_a_cycle_ends() {
        let flow = edges(&[
            ("pending", "running"),
            ("running", "pending"),
            ("running", "failed"),
        ]);
        assert_eq!(path(&flow, "failed", "running"), None);
        assert_eq!(path(&flow, "pending", "lost"), None);
        assert_eq!(
            path(&flow, "pending", "failed"),
            states(&["running", "failed"])
        );
        assert_eq!(
            reachable(&flow, "pending"),
            ["pending", "running", "failed"]
        );
        assert_eq!(reachable(&flow, "failed"), ["failed"]);
        assert_eq!(reachable(&[], "lost"), ["lost"]);
    }
}
