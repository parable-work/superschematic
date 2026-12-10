//! Reactions, rules that move Workflow statuses and set fields after a write
//! commits (D16, amended; D56; #818), ported onto the pure core (D103) from
//! the engine's, which is gone (D103, #587): a task that starts moves its
//! project to active, a project whose tasks are all done is done, one whose
//! task fails is failed, a ticket marked urgent escalates, a task that is
//! done clears its assignee, and a cycle that completes hands its
//! unfinished issues to the next cycle of its team.
//!
//! Reactions is a behavior by D103's test. It has no state of its own: no
//! field, no sub-table and no operation, and the one deadline it arms goes
//! on with a rule's rows another command (#818); what it moves is
//! Workflow's, and only through Workflow's `transition` ([`Cx::call`] on
//! the row, [`Cx::call_on`] on another), whose guards run, and what it sets
//! is the row's own fields, and only through an update of the row
//! ([`Cx::update_on`], #818), whose validation and guards run. It has rules
//! over how that state changes: each rule is one `when` and one `then`, and
//! acts only where it can. And it recurs: a project done when its tasks
//! are, a run failed when a step fails, an escalation when a field moves.
//!
//! A rule is one `when` and one `then`:
//!
//! - `enters S`: the write moved the row's status into `S`: a create or an
//!   insert that leaves it there, or an update that left it in another
//!   state, or in `S` entered at another time (`enteredAt` moved).
//! - `changes { field, to?, from? }`: the write moved the value of `field`,
//!   to `to` and from `from` when they are given. An insert moves a field
//!   from absent, which `from` never names; a delete moves nothing. On a
//!   table `field` names a field of the table by its name: an own field, a
//!   to-one relation (`project`, which hears the key its column holds), or
//!   a field a behavior is anchored on (`status`, which hears the behavior's
//!   value field). The engine's qualified form is taken too, a use's id, a
//!   dot and a field its behavior declares, with a member path after it
//!   (`Workflow.status`, `Lease.ended.reason`), the use the longest id that
//!   prefixes it, which the recorded scenarios write.
//! - `allTerminal { schema, link, outcomes? }`: a write of a row of
//!   `schema` whose to-one relation `link` points at this row, now, after
//!   the write or before it, left every row of `schema` that points here in
//!   a terminal state of its own Workflow, at least one, with an outcome
//!   the list holds when there is one. The rows are read a page at a time
//!   ([`View::read_linked`]) as the host has them.
//! - `anyTerminal { schema, link, outcomes }`: a write of a row of `schema`
//!   that points here through `link` entered a terminal state whose outcome
//!   the list holds, or moved the link here while the row is in one.
//! - `then { transition, link? }`: move the row, or the row its to-one
//!   relation `link` points at, to the state.
//! - `then { set, link? }` (#818): set own fields of the row, or of the row
//!   `link` points at, each named as a changes rule names one (an own field
//!   by its name, a to-one relation by its name, which sets the key its
//!   column holds), in one update of that row ([`Cx::update_on`]): its
//!   validation, every use's guard and its after-change hooks meet it as
//!   they meet a caller's update, so Revisions records it, and the row's
//!   change queue carries it, so the row's own rules hear it. A value is a
//!   string, a number, a boolean, null, which clears the field, `{ "field":
//!   name }`, the value an own field of the row whose write the rule heard
//!   holds when the rule runs (the row itself for enters and changes, the
//!   linking row for allTerminal and anyTerminal), null when it holds none,
//!   or `{ "next": { by, within } }` on a to-one relation: the row of the
//!   relation's type that follows the one it points at now by the field
//!   `by`, among the rows whose field `within` holds what that one's holds,
//!   null when none follows. `{ "literal": value }` is any value: a
//!   date-time's ISO 8601 text, which a field of instants holds as its
//!   epoch milliseconds, a wall date-time's text, which it holds in its
//!   canonical form, a UUID's hyphenated text, which a UUID field holds in
//!   base62, or a JSON value as it is. `{ "key": true }` is the key of the
//!   row whose write the rule heard, which a to-one relation to its type
//!   holds when it points at it. The operand's form is the declarative
//!   vocabulary's ([`crate::declarative`]), so an object is never a bare
//!   literal. A then holds a transition or a set, never both: two rules with
//!   one `when` do both, in config order.
//! - `then { each: { schema, link, unfinished? }, set }` (#818): set own
//!   fields of each row of `schema` whose to-one relation `link` points at
//!   the row, read a page at a time ([`View::read_linked`]), only those
//!   whose status has no outcome when `unfinished` (as allTerminal reads
//!   one, a state finished names counting), each in an update of its own. A
//!   command writes [`EACH_LIMIT`] rows at most: with more to do, the rule
//!   arms a deadline on the row, due at once ([`Cx::arm`]), whose command
//!   goes on from the last key it wrote, so a rule that reaches more rows
//!   finishes over several commands. A then with each sets, and names no
//!   link.
//!
//! `next` orders the rows by `by` and then by key, so of two rows with one
//! `by` the one with the lower key comes first: the next row is the first
//! after the current one in that order. A number orders as a number, a
//! string, a date-time's epoch milliseconds among them, by code point; a
//! row whose `by` holds no value, or a value of another kind, never
//! follows. A current row whose `by` or `within` holds no value, or a
//! relation that points at no row, has none.
//!
//! For `allTerminal` and `anyTerminal`, a state the linking type's Workflow
//! names in `finished` counts as a terminal state does, with the outcome
//! `finished` names (D113): a task that is done and may be reopened closes
//! its project. A row that leaves such a state moves nothing by itself, and
//! one that enters it again is heard again.
//!
//! A rule acts only where it can: a target already in the state, with no
//! transition to it from where it is, or whose guards veto the transition
//! is left as it is, and so is a target that is gone, an enters rule on the
//! row itself once the row has moved on from the state, and a changes rule
//! with `to` on the row itself once the field holds another value. A set is
//! left alike: its target gone, a guard's veto of the update, the row moved
//! on from an enters rule's state or a changes rule's value, and a `{ field
//! }` of a linking row that is gone. A set that leaves the fields as they
//! are writes nothing. None of them refuses the write it heard. A move or
//! an update refused for anything else (a transition's permission the
//! worker lacks, `forbidden`; an update the row's validation refuses)
//! refuses the change command, which fails its message (D68), and a target
//! without Workflow, a linking type without one, a state its Workflow
//! lacks, or a field the target or the heard row lacks is a defect. A
//! rule with each acts on each row alike, and goes on from the last key it
//! wrote only while the rule still holds: the row in the state an enters
//! rule heard, the field holding what a changes rule's `to` names.
//!
//! What changed from the engine, and why. The engine's runner handed it
//! each committed event of the log after the commit; on a table every
//! write of a row, whoever makes it, reaches it from the table's change
//! queue, which the API's worker runs after the commit (D103), so it reads
//! what moved from the write's images, the row before and after it, never
//! an event's patch, and a raw SQL write sets a rule off as any write does.
//! It hears its own row's writes ([`Behavior::heard`], `Heard::Own`) and,
//! for allTerminal and anyTerminal, the writes of the rows that point at it
//! ([`Behavior::listens`], `Heard::Linked`), which the core reaches through
//! the linking table's to-one relation: the engine's Links link is that
//! relation on a table. The runner's principal is the worker's caller. A
//! chain of moves and sets has no depth limit: the config's cycle checks
//! bound a row's own rules, and each move and each set is a write its
//! table's queue hears. A failure fails one message, where the engine
//! halted the subscription.
//! `holds` (Rollups), `revised` (Revisions and Branches), a link that holds
//! a list of targets, the value store, and a field a behavior computes at a
//! read (`Timers.deadlines`), which no column holds and no write carries,
//! wait for later steps, and the core refuses a rule that names them.
//!
//! The config is checked at define, first as the declaration's configSchema
//! holds it, each issue at its path in the schema loader's words
//! ([`ConfigError::Schema`]), then each rule held to the type, its own
//! fields, its relations and its Workflow, in the engine's words where they
//! apply ([`ConfigError::Rule`]): the Workflow `status` names, each field a
//! changes rule names, the Workflow each rule that reads the status reads,
//! its states and transitions, a terminal rule on the type itself against
//! its own relation, a then's link against the type's to-one relations, a
//! set on the row itself and a `{ field }` of it against the type's own
//! fields, a `{ next }` on the row itself against its to-one relations, a
//! then with each that moves or names a link, and the cycles of its rules
//! on the row itself: the states its
//! moves go round, and the rules whose sets and moves set one another off
//! in a circle (a set of a field sets off each changes rule on it whose
//! `to` is absent or the value set, or any when the value is a `{ field
//! }`, a `{ next }` or a `{ key }`; a move sets off the enters rule of its
//! state and each such changes rule on the status). The core runs no JSON Schema, so the schema's
//! checks are written here, held to the declaration file by this crate's
//! tests. What reads another type (the linking type's relation, Workflow
//! and fields, a then's target's Workflow and fields) is the build's to
//! check and the run's, since a type's define check sees its own spec
//! alone (each's type and link, a `{ next }`'s by and within on another
//! type), and so is what the spec does not say of a field: its key, its
//! audit fields, whether it is optional and what a value of it is.
//!
//! configChange: rules hold no state, so any change is allowed, and
//! Reactions may be added to and removed from a type with rows.

use std::cmp::Ordering;
use std::collections::{BTreeMap, HashSet};

use serde_json::{json, Map, Value};
use superschematic_rules::{
    key_of, Anchor, Behavior, Code, ConfigCx, ConfigError, ConfigTarget, Cx, Declaration,
    FieldSpec, Heard, Hook, Listen, RowChange, RowImage, Stop, TypeSpec, UseSpec, WriteKind,
};

use crate::declared;
use crate::schema::{self, Issues};
use crate::workflow::{self, state_outcome, WorkflowOutcome};

/// The behavior's name, as its declaration has it.
pub const NAME: &str = "Reactions";

/// Reactions' declaration, read in place: the copy `make behaviors` writes of
/// the one the compiler registers, what a host describes the behavior with.
pub const DECLARATION: &str = include_str!("../declarations/Reactions.behavior.json");

// The members the configSchema's closed objects take.
const CONFIG_KEYS: [&str; 2] = ["rules", "status"];
const RULE_KEYS: [&str; 2] = ["then", "when"];
const THEN_KEYS: [&str; 4] = ["each", "link", "set", "transition"];
const EACH_KEYS: [&str; 3] = ["link", "schema", "unfinished"];
const FIELD_VALUE_KEYS: [&str; 1] = ["field"];
const NEXT_VALUE_KEYS: [&str; 1] = ["next"];
const LITERAL_VALUE_KEYS: [&str; 1] = ["literal"];
const KEY_VALUE_KEYS: [&str; 1] = ["key"];
const NEXT_KEYS: [&str; 2] = ["by", "within"];
const WHEN_KEYS: [&str; 6] = [
    "allTerminal",
    "anyTerminal",
    "changes",
    "enters",
    "holds",
    "revised",
];
const TERMINAL_KEYS: [&str; 3] = ["link", "outcomes", "schema"];
const CHANGES_KEYS: [&str; 3] = ["field", "from", "to"];
const REVISED_KEYS: [&str; 1] = ["link"];

// The patterns and bounds the configSchema holds names to.
const LINK_PATTERN: &str = "^[a-z][A-Za-z0-9]{0,63}$";
const SCHEMA_PATTERN: &str = "^[A-Za-z][A-Za-z0-9_-]{0,127}$";
const FIELD_PATTERN: &str = r"^[^.]+(\.[^.]+)*$";
const FIELD_MAX_LENGTH: usize = 512;
const RULES_MAX_ITEMS: usize = 64;
const SET_MAX_PROPERTIES: usize = 64;

// The types of a set's bare literal, as the configSchema lists them; `{
// literal }` takes any value.
const SET_LITERAL_TYPES: &str = "string,number,boolean,null";

/// The rows of `each` one command writes at most (#818): a rule that
/// reaches more arms its deadline, due at once, and its command goes on
/// from the last key written.
pub const EACH_LIMIT: usize = 200;

// The deadline a rule with each arms on the row to go on with its rows, by
// the rule's number: one of each rule's own.
const EACH_DEADLINE: &str = "each-";

// The outcomes, in the order the configSchema's enum lists them.
const OUTCOMES: [&str; 3] = ["success", "failure", "neutral"];

/// The rows an allTerminal or anyTerminal rule hears: those of `schema`
/// whose to-one relation `link` points at this row.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct ReactionsTerminal {
    pub schema: String,
    pub link: String,
    /// The outcomes a terminal state, or a state its Workflow's finished
    /// names (D113), must have to count; every outcome when `None`, which
    /// only allTerminal allows.
    pub outcomes: Option<Vec<WorkflowOutcome>>,
}

/// A move of a field a changes rule hears: to `to` and from `from`, when
/// they are given.
#[derive(Clone, Debug, PartialEq)]
pub struct ReactionsChanges {
    /// The field as the rule names it: a field of the table by its name, or
    /// the engine's qualified form.
    pub field: String,
    pub to: Option<Value>,
    pub from: Option<Value>,
}

/// What sets a rule off.
#[derive(Clone, Debug, PartialEq)]
pub enum ReactionsWhen {
    Enters(String),
    Changes(ReactionsChanges),
    AllTerminal(ReactionsTerminal),
    AnyTerminal(ReactionsTerminal),
}

impl ReactionsWhen {
    /// The rows an allTerminal or anyTerminal rule hears, with the rule's
    /// form; `None` for the other forms.
    pub fn terminal(&self) -> Option<(&'static str, &ReactionsTerminal)> {
        match self {
            ReactionsWhen::AllTerminal(terminal) => Some(("allTerminal", terminal)),
            ReactionsWhen::AnyTerminal(terminal) => Some(("anyTerminal", terminal)),
            _ => None,
        }
    }
}

/// What a set gives a field (#818): a literal, null among them, which
/// clears it, the value an own field of the row the rule heard holds, that
/// row's key, or the row that follows the one a relation points at.
#[derive(Clone, Debug, PartialEq)]
pub enum ReactionsValue {
    /// A string, a number, a boolean or null, or any value `{ "literal":
    /// value }` gives: a date-time's text, which a field of instants holds
    /// as its epoch milliseconds, a UUID's hyphenated text, which a UUID
    /// field holds in base62, or a JSON value ([`literal_of`]).
    Literal(Value),
    /// An own field of the heard row, as the rule names it: an own field or
    /// a to-one relation, whose key it gives.
    Field(String),
    /// The key of the heard row, `{ "key": true }`: what a to-one relation
    /// to its type holds when it points at it.
    Key,
    /// The key of the row of the relation's type that follows the one the
    /// relation points at now, null when none follows.
    Next(ReactionsNext),
}

/// The row that follows another (#818): by the field `by` of the
/// relation's type, then by key, among the rows whose field `within`
/// holds what the current one's holds. Each names an own field of that
/// type, a to-one relation by its name.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct ReactionsNext {
    pub by: String,
    pub within: String,
}

/// The rows of another type a then sets (#818): those of `schema` whose
/// to-one relation `link` points at the row, only those whose status has
/// no outcome when `unfinished`.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct ReactionsEach {
    pub schema: String,
    pub link: String,
    pub unfinished: bool,
}

/// One field a then sets (#818), as the rule names it (an own field of the
/// target or a to-one relation of it), and its value.
#[derive(Clone, Debug, PartialEq)]
pub struct ReactionsSet {
    pub field: String,
    pub value: ReactionsValue,
}

/// What a then does to its target: move it to a state, or set own fields of
/// it (#818), in the config's key order.
#[derive(Clone, Debug, PartialEq)]
pub enum ReactionsEffect {
    Transition(String),
    Set(Vec<ReactionsSet>),
}

/// What a rule does, to the row, to the row its to-one relation `link`
/// points at, or to the rows of another type `each` names.
#[derive(Clone, Debug, PartialEq)]
pub struct ReactionsThen {
    pub effect: ReactionsEffect,
    pub link: Option<String>,
    /// The rows of another type a set writes, each in an update of its own
    /// (#818); `None` for the row or the row `link` points at.
    pub each: Option<ReactionsEach>,
}

impl ReactionsThen {
    /// The state it moves its target to; `None` for a then that sets.
    pub fn transition(&self) -> Option<&str> {
        match &self.effect {
            ReactionsEffect::Transition(state) => Some(state),
            ReactionsEffect::Set(_) => None,
        }
    }
}

/// One rule of a Reactions config.
#[derive(Clone, Debug, PartialEq)]
pub struct ReactionsRule {
    pub when: ReactionsWhen,
    pub then: ReactionsThen,
}

/// A field a changes rule names, resolved: an own field (`use_id` `None`,
/// `field` its spec name: `projectId` for the relation `project`) or a
/// use's declared field, with a member path below it.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct ReactionsField {
    pub use_id: Option<String>,
    pub field: String,
    /// The members below the field's value the rule reads, outermost first;
    /// none for the value itself.
    pub members: Vec<String>,
}

/// Reactions' config, parsed: the rules, the Workflow they read, and each
/// field a changes rule names, resolved.
#[derive(Clone, Debug, Default, PartialEq)]
pub struct ReactionsConfig {
    pub rules: Vec<ReactionsRule>,
    /// The id of the Workflow use the rules read and move on the type: the
    /// config's status, or the type's one Workflow; `None` when no rule
    /// reads one.
    pub status: Option<String>,
    /// Each field a changes rule names, by the name the rule gives it.
    pub fields: Vec<(String, ReactionsField)>,
}

impl ReactionsConfig {
    /// Parses and checks a config as a type gives it: as the declaration's
    /// configSchema holds it, each issue at its path in the schema loader's
    /// words, then each rule held to the type, its fields, its relations
    /// and its Workflow, a rule's reason in the engine's words where they
    /// apply, which the core prefixes with the type and the behavior.
    pub fn parse(raw: &Value, target: &ConfigTarget<'_>) -> Result<ReactionsConfig, ConfigError> {
        let issues = config_issues(raw);
        if !issues.is_empty() {
            return Err(ConfigError::Schema(issues.into_issues()));
        }
        let spec = Spec::of(target);
        let status = spec.status(raw.get("status").and_then(Value::as_str))?;
        let read: Vec<Read> = raw
            .get("rules")
            .and_then(Value::as_array)
            .into_iter()
            .flatten()
            .map(rule_of)
            .collect();
        let rules: Vec<(usize, &ReactionsRule)> = read
            .iter()
            .enumerate()
            .filter_map(|(index, read)| match read {
                Read::Rule(rule) => Some((index + 1, rule.as_ref())),
                _ => None,
            })
            .collect();
        let fields = fields_of(&rules, &spec)?;
        for (index, read) in read.iter().enumerate() {
            let n = index + 1;
            match read {
                Read::Holds(name) => return Err(format!(
                    "rule {n}: when.holds names rollup {name}: a rule that hears a rollup waits for Rollups on the core (D103's order of the work, step 4)"
                ).into()),
                Read::Revised(link) => return Err(format!(
                    "rule {n}: when.revised names link {link}: a rule that hears a revision or a release waits for Revisions and Branches on the core (D103's order of the work, step 4)"
                ).into()),
                Read::Rule(_) => {}
            }
        }
        for (n, rule) in &rules {
            for place in places(rule) {
                match &status {
                    Status::Of(_) => {}
                    Status::None => {
                        return Err(format!(
                            "rule {n}: {place} reads the status of Workflow, which the type does not list"
                        )
                        .into())
                    }
                    Status::Several(ids) => return Err(format!(
                        "rule {n}: {place} reads the status of Workflow, and the type has several ({ids}): status names the field whose Workflow it reads"
                    )
                    .into()),
                }
            }
        }
        check_rules(&rules, &fields, &spec, &status)?;
        let reads_status = rules.iter().any(|(_, rule)| !places(rule).is_empty());
        Ok(ReactionsConfig {
            rules: rules.into_iter().map(|(_, rule)| rule.clone()).collect(),
            status: match status {
                Status::Of(entry) if reads_status => Some(entry.id().to_owned()),
                _ => None,
            },
            fields,
        })
    }

    /// The field a changes rule names, as the config resolved it.
    pub fn field(&self, name: &str) -> Option<&ReactionsField> {
        self.fields
            .iter()
            .find(|(known, _)| known == name)
            .map(|(_, field)| field)
    }
}

/// Reactions: rules that move Workflow statuses after a write commits.
#[derive(Clone, Copy, Debug, Default)]
pub struct Reactions;

impl Behavior for Reactions {
    type Config = ReactionsConfig;

    // The declaration file says it hears its row's writes (D103).
    fn declaration(&self) -> Declaration {
        declared::declaration(DECLARATION)
    }

    fn parse_config(
        &self,
        raw: &Value,
        target: &ConfigTarget<'_>,
    ) -> Result<ReactionsConfig, ConfigError> {
        ReactionsConfig::parse(raw, target)
    }

    // Rules hold no state: any change is allowed, and Reactions joins and
    // leaves a type with rows.
    fn config_change(
        &self,
        _cx: &ConfigCx<'_>,
        _before: Option<&ReactionsConfig>,
        _after: Option<&ReactionsConfig>,
    ) -> Hook<Option<String>> {
        Ok(None)
    }

    // An allTerminal or anyTerminal rule hears the writes of the rows of
    // its schema through its link, each once, in rule order.
    fn listens(&self, config: &ReactionsConfig) -> Vec<Listen> {
        let mut listens: Vec<Listen> = Vec::new();
        for (_, terminal) in config.rules.iter().filter_map(|rule| rule.when.terminal()) {
            let listen = Listen::new(&terminal.schema, &terminal.link);
            if !listens.contains(&listen) {
                listens.push(listen);
            }
        }
        listens
    }

    // A write of the row runs its enters and changes rules; a write of a
    // row that points here runs the allTerminal and anyTerminal rules over
    // its type and link, each in config order.
    fn heard(&self, cx: &Cx<'_, ReactionsConfig>, heard: &Heard<'_>) -> Hook<()> {
        match heard {
            Heard::Own { change } => own(cx, change),
            Heard::Linked {
                type_name,
                key,
                link,
                change,
                ..
            } => linked(cx, type_name, key, link, change),
            _ => Ok(()),
        }
    }

    // A rule with each goes on with its rows from the last key it wrote
    // (#818), while it still holds; a deadline whose rule the config no
    // longer holds does nothing.
    fn deadline(&self, cx: &Cx<'_, ReactionsConfig>, name: &str, payload: &Value) -> Hook<()> {
        let n = payload
            .get("rule")
            .and_then(Value::as_u64)
            .and_then(|n| usize::try_from(n).ok())
            .unwrap_or_default();
        let Some(rule) = n.checked_sub(1).and_then(|at| cx.config().rules.get(at)) else {
            return Ok(());
        };
        let (Some(each), ReactionsEffect::Set(sets)) = (&rule.then.each, &rule.then.effect) else {
            return Ok(());
        };
        if name != each_deadline(n) {
            return Ok(());
        }
        let after = payload.get("after").and_then(Value::as_str);
        let heard = payload.get("heard");
        let listened = match (
            heard
                .and_then(|heard| heard.get("type"))
                .and_then(Value::as_str),
            heard
                .and_then(|heard| heard.get("key"))
                .and_then(Value::as_str),
        ) {
            (Some(type_name), Some(key)) => Listened::Linked { type_name, key },
            _ => Listened::Own,
        };
        let from = match &rule.when {
            ReactionsWhen::Enters(state) => Some(state.as_str()),
            ReactionsWhen::Changes(changes) => {
                let config = cx.config();
                if let (Some(field), Some(to)) = (config.field(&changes.field), &changes.to) {
                    if !equal(now_of(cx, field).as_ref(), Some(to)) {
                        return Ok(());
                    }
                }
                None
            }
            _ => None,
        };
        set_each(cx, n, each, sets, from, &listened, after)
    }
}

// each_deadline is the deadline rule n arms to go on with its rows.
fn each_deadline(n: usize) -> String {
    format!("{EACH_DEADLINE}{n}")
}

// own runs the rules a write of the row sets off: an enters rule whose state
// the write moved the status into, and a changes rule whose field it moved.
fn own(cx: &Cx<'_, ReactionsConfig>, change: &RowChange) -> Hook<()> {
    let config = cx.config();
    for (at, rule) in config.rules.iter().enumerate() {
        let n = at + 1;
        match &rule.when {
            ReactionsWhen::Enters(state) => {
                let Some(status) = &config.status else {
                    continue;
                };
                if entered(change, status) != Some(state.as_str()) {
                    continue;
                }
                // On the row itself, it acts only while the row is still in
                // the state it entered.
                let from = rule.then.link.is_none().then_some(state.as_str());
                apply(cx, n, &rule.then, from, &Listened::Own)?;
            }
            ReactionsWhen::Changes(changes) => {
                let Some(field) = config.field(&changes.field) else {
                    continue;
                };
                if !changes_fired(change, changes, field) {
                    continue;
                }
                // As an enters rule does, one on the row itself acts only
                // while the field still holds what it moved to.
                if let (None, Some(to)) = (&rule.then.link, &changes.to) {
                    if !equal(now_of(cx, field).as_ref(), Some(to)) {
                        continue;
                    }
                }
                apply(cx, n, &rule.then, None, &Listened::Own)?;
            }
            _ => {}
        }
    }
    Ok(())
}

// The row whose write a rule heard, which a set's `{ field }` reads: the
// row the rule runs on, or a row of another type that points at it.
enum Listened<'a> {
    Own,
    Linked { type_name: &'a str, key: &'a str },
}

// linked runs the allTerminal and anyTerminal rules over a type and link a
// write of one of its rows that points, or pointed, at the row sets off.
fn linked(
    cx: &Cx<'_, ReactionsConfig>,
    type_name: &str,
    key: &str,
    link: &str,
    change: &RowChange,
) -> Hook<()> {
    let config = cx.config();
    for (at, rule) in config.rules.iter().enumerate() {
        let Some((form, terminal)) = rule.when.terminal() else {
            continue;
        };
        if terminal.schema != type_name || terminal.link != link {
            continue;
        }
        let linking = Linking::of(cx, form, terminal)?;
        let Some(linking) = linking else {
            continue;
        };
        let fired = if form == "anyTerminal" {
            any_terminal(cx, &linking, terminal, change)
        } else {
            all_terminal(cx, &linking, terminal)?
        };
        if fired {
            apply(
                cx,
                at + 1,
                &rule.then,
                None,
                &Listened::Linked { type_name, key },
            )?;
        }
    }
    Ok(())
}

// The type of the rows a terminal rule hears, as the run reads it: the own
// field its link's key is held in, and its one Workflow's use id and config.
struct Linking {
    field: String,
    use_id: String,
    flow: Value,
}

impl Linking {
    // of reads the linking type's spec: None for a type no spec names or
    // one with no such relation, which the core reaches no row through. A
    // type with no Workflow, or several, is a defect.
    fn of(
        cx: &Cx<'_, ReactionsConfig>,
        form: &str,
        terminal: &ReactionsTerminal,
    ) -> Hook<Option<Linking>> {
        let Some(spec) = cx.read_spec(&terminal.schema)? else {
            return Ok(None);
        };
        let Some(field) = spec.relation(&terminal.link) else {
            return Ok(None);
        };
        let workflows = workflows_of(spec);
        let entry = match workflows.as_slice() {
            [entry] => *entry,
            [] => {
                return Err(cx.defect(format!(
                    "{form} names {}, which does not compose Workflow, so its rows have no terminal state",
                    terminal.schema
                )))
            }
            _ => {
                return Err(cx.defect(format!(
                    "{form} names {}, which has several Workflows ({}); a rule reads a linking type's one Workflow",
                    terminal.schema,
                    ids_of(&workflows)
                )))
            }
        };
        Ok(Some(Linking {
            field: field.name.clone(),
            use_id: entry.id().to_owned(),
            flow: entry.config_or_empty(),
        }))
    }
}

// all_terminal reports whether every row of the rule's schema that points at
// the row through its link is in a terminal state of its Workflow, or one
// its finished names (D113), with an outcome the rule counts, and there is
// at least one: read a page at a time as the host has them.
fn all_terminal(
    cx: &Cx<'_, ReactionsConfig>,
    linking: &Linking,
    terminal: &ReactionsTerminal,
) -> Hook<bool> {
    let key = cx.key().unwrap_or_default().to_owned();
    let mut after: Option<String> = None;
    let mut any = false;
    loop {
        let page = cx.read_linked(&terminal.schema, &linking.field, &key, after.as_deref())?;
        for row in &page.rows {
            let status = workflow::status_of(&row.row, &linking.use_id);
            if !counts(&linking.flow, status, terminal.outcomes.as_deref()) {
                return Ok(false);
            }
            any = true;
        }
        if !page.more {
            return Ok(any);
        }
        after = page.rows.last().map(|row| row.key.clone());
    }
}

// any_terminal reports whether a write of a row of the rule's schema that
// points at the row now entered a terminal state, or one its Workflow's
// finished names (D113), whose outcome the rule lists, or moved the link
// here while its status is one. A link's key is read as a command names a
// row (key_of), so a number key matches its text.
fn any_terminal(
    cx: &Cx<'_, ReactionsConfig>,
    linking: &Linking,
    terminal: &ReactionsTerminal,
    change: &RowChange,
) -> bool {
    let Some(after) = &change.after else {
        return false;
    };
    let key = cx.key().unwrap_or_default();
    if after.own_field(&linking.field).and_then(key_of).as_deref() != Some(key) {
        return false;
    }
    let outcomes = terminal.outcomes.as_deref();
    if let Some(state) = entered(change, &linking.use_id) {
        return counts(&linking.flow, Some(state), outcomes);
    }
    let was = change
        .before
        .as_ref()
        .and_then(|before| before.own_field(&linking.field))
        .and_then(key_of);
    if was.as_deref() == Some(key) {
        return false;
    }
    let status = after
        .owned(&linking.use_id, workflow::STATUS)
        .and_then(Value::as_str);
    counts(&linking.flow, status, outcomes)
}

// counts reports whether a status is a terminal state, or a state finished
// names (D113), whose outcome the list holds; every such state counts when
// there is no list.
fn counts(flow: &Value, status: Option<&str>, outcomes: Option<&[WorkflowOutcome]>) -> bool {
    status
        .and_then(|status| state_outcome(flow, status))
        .is_some_and(|outcome| outcomes.is_none_or(|listed| listed.contains(&outcome)))
}

// entered reads the state a write moved a Workflow's status into: the
// status after it, when there was none before, another one, or the same one
// entered at another time.
fn entered<'c>(change: &'c RowChange, use_id: &str) -> Option<&'c str> {
    let after = change.after.as_ref()?;
    let status = after.owned(use_id, workflow::STATUS)?.as_str()?;
    match &change.before {
        None => Some(status),
        Some(before) => {
            let moved = before
                .owned(use_id, workflow::STATUS)
                .and_then(Value::as_str)
                != Some(status)
                || before.owned(use_id, workflow::ENTERED_AT)
                    != after.owned(use_id, workflow::ENTERED_AT);
            moved.then_some(status)
        }
    }
}

// changes_fired reports whether a write moved a changes rule's field: to
// `to` and from `from`, when the rule gives them. An insert moves it from
// absent, which from never names; a delete moves nothing.
fn changes_fired(change: &RowChange, changes: &ReactionsChanges, field: &ReactionsField) -> bool {
    let after = value_of(change.after.as_ref(), field);
    match change.write {
        WriteKind::Insert => {
            after.is_some() && changes.from.is_none() && wanted(after, changes.to.as_ref())
        }
        WriteKind::Update => {
            let before = value_of(change.before.as_ref(), field);
            !equal(before, after)
                && wanted(after, changes.to.as_ref())
                && wanted(before, changes.from.as_ref())
        }
        _ => false,
    }
}

// value_of reads a changes rule's field of an image, and the member path
// below it: None where it has no value.
fn value_of<'i>(image: Option<&'i RowImage>, field: &ReactionsField) -> Option<&'i Value> {
    let image = image?;
    let value = match &field.use_id {
        None => image.own_field(&field.field),
        Some(use_id) => image.owned(use_id, &field.field),
    };
    member_of(value, &field.members)
}

// now_of reads a changes rule's field of the row as the run has it.
fn now_of(cx: &Cx<'_, ReactionsConfig>, field: &ReactionsField) -> Option<Value> {
    let value = match &field.use_id {
        None => cx.own_field(&field.field),
        Some(use_id) => cx.get_of(use_id, &field.field),
    };
    member_of(value.as_ref(), &field.members).cloned()
}

// member_of reads a member path below a value: the value itself for none,
// None where a step is not an object or lacks the member.
fn member_of<'v>(value: Option<&'v Value>, members: &[String]) -> Option<&'v Value> {
    let mut at = value?;
    for member in members {
        at = at.as_object()?.get(member)?;
    }
    Some(at)
}

// equal compares two values that may be absent as the engine's jsonEqual
// does: objects by member, arrays in order, numbers by value; absent equals
// only absent.
fn equal(a: Option<&Value>, b: Option<&Value>) -> bool {
    match (a, b) {
        (None, None) => true,
        (Some(a), Some(b)) => json_equal(a, b),
        _ => false,
    }
}

fn json_equal(a: &Value, b: &Value) -> bool {
    match (a, b) {
        (Value::Number(a), Value::Number(b)) => match (a.as_f64(), b.as_f64()) {
            (Some(a), Some(b)) => a == b,
            _ => a == b,
        },
        (Value::Array(a), Value::Array(b)) => {
            a.len() == b.len() && a.iter().zip(b).all(|(a, b)| json_equal(a, b))
        }
        (Value::Object(a), Value::Object(b)) => {
            a.len() == b.len()
                && a.iter()
                    .all(|(key, a)| b.get(key).is_some_and(|b| json_equal(a, b)))
        }
        _ => a == b,
    }
}

// wanted reports whether a value is the one a rule names, any value when it
// names none.
fn wanted(value: Option<&Value>, wanted: Option<&Value>) -> bool {
    wanted.is_none() || equal(value, wanted)
}

// apply does what a rule's then says, where it can: a move of its target, a
// set of its target's fields, or a set of the fields of each row of another
// type that points at the row. `n` is the rule's number; `from`, for an
// enters rule on the row itself, is the state the row must still be in;
// `listened` is the row whose write the rule heard.
fn apply(
    cx: &Cx<'_, ReactionsConfig>,
    n: usize,
    then: &ReactionsThen,
    from: Option<&str>,
    listened: &Listened<'_>,
) -> Hook<()> {
    match (&then.effect, &then.each) {
        (ReactionsEffect::Transition(to), _) => move_to(cx, then.link.as_deref(), to, from),
        (ReactionsEffect::Set(sets), Some(each)) => {
            set_each(cx, n, each, sets, from, listened, None)
        }
        (ReactionsEffect::Set(sets), None) => set(cx, then.link.as_deref(), sets, from, listened),
    }
}

// still_in reports whether the row is still in the state an enters rule on
// it heard, or no state is named.
fn still_in(cx: &Cx<'_, ReactionsConfig>, from: Option<&str>) -> bool {
    let Some(from) = from else {
        return true;
    };
    let status = cx
        .config()
        .status
        .as_deref()
        .and_then(|use_id| cx.get_of(use_id, workflow::STATUS));
    status.as_ref().and_then(Value::as_str) == Some(from)
}

// The row whose write a rule heard, as a set's `{ field }` reads it: its
// type's spec and its own fields as the run has them; `None` for a linking
// row that is gone.
type HeardRow<'r> = Option<(&'r TypeSpec, String, Map<String, Value>)>;

// heard_of reads the row whose write a rule heard: its spec, its key and
// its own fields.
fn heard_of<'r>(cx: &Cx<'r, ReactionsConfig>, listened: &Listened<'_>) -> Hook<HeardRow<'r>> {
    Ok(match listened {
        Listened::Own => cx
            .read_spec(cx.type_name())?
            .map(|spec| (spec, cx.key().unwrap_or_default().to_owned(), cx.own())),
        Listened::Linked { type_name, key } => match cx.row_of(type_name, key)? {
            Some(row) => cx
                .read_spec(type_name)?
                .map(|spec| (spec, (*key).to_owned(), row.own)),
            None => None,
        },
    })
}

// set writes a rule's fields on its target, where it can (#818): the row,
// or the row its to-one relation points at, in one update of that row,
// which its validation, guards and after-change hooks meet as a caller's.
// A target that is gone, a row that moved on from the state an enters rule
// on it heard, a `{ field }` of a heard row that is gone, and an update a
// guard vetoes leave the target as it is.
fn set(
    cx: &Cx<'_, ReactionsConfig>,
    link: Option<&str>,
    sets: &[ReactionsSet],
    from: Option<&str>,
    listened: &Listened<'_>,
) -> Hook<()> {
    let (type_name, key) = match link {
        None => {
            if !still_in(cx, from) {
                return Ok(());
            }
            (
                cx.type_name().to_owned(),
                cx.key().unwrap_or_default().to_owned(),
            )
        }
        Some(link) => {
            let Some((field, target)) = relation_of(cx, link)? else {
                return Ok(());
            };
            let Some(key) = cx.own_field(&field).as_ref().and_then(key_of) else {
                return Ok(());
            };
            (target, key)
        }
    };
    let Some(spec) = cx.read_spec(&type_name)? else {
        return Ok(());
    };
    let heard = heard_of(cx, listened)?;
    set_one(cx, spec, &key, sets, &heard, &mut Nexts::default())
}

// set_each writes a rule's fields on each row of another type whose to-one
// relation points at the row (#818), each in an update of its own, after
// the key `after` when given: only those whose status has no outcome when
// the rule says unfinished, [`EACH_LIMIT`] at most. With more to do it arms
// the rule's deadline on the row, due at once, which goes on from the last
// key written. A row that moved on from the state an enters rule on it
// heard sets nothing; each row is left as [`set`] leaves its target.
fn set_each(
    cx: &Cx<'_, ReactionsConfig>,
    n: usize,
    each: &ReactionsEach,
    sets: &[ReactionsSet],
    from: Option<&str>,
    listened: &Listened<'_>,
    after: Option<&str>,
) -> Hook<()> {
    if !still_in(cx, from) {
        return Ok(());
    }
    let Some(spec) = cx.read_spec(&each.schema)? else {
        return Ok(());
    };
    let Some(field) = spec.relation(&each.link) else {
        return Ok(());
    };
    let flow = if each.unfinished {
        let workflows = workflows_of(spec);
        match workflows.as_slice() {
            [entry] => Some((entry.id().to_owned(), entry.config_or_empty())),
            [] => {
                return Err(cx.defect(format!(
                    "then.each names {} with unfinished, and {} does not compose Workflow, so its rows have no status",
                    each.schema, each.schema
                )))
            }
            _ => {
                return Err(cx.defect(format!(
                    "then.each names {} with unfinished, and {} has several Workflows ({}); a rule reads a type's one Workflow",
                    each.schema,
                    each.schema,
                    ids_of(&workflows)
                )))
            }
        }
    } else {
        None
    };
    let key = cx.key().unwrap_or_default().to_owned();
    let mut after = after.map(str::to_owned);
    let mut targets: Vec<String> = Vec::new();
    let mut more = false;
    'pages: loop {
        let page = cx.read_linked(&each.schema, &field.name, &key, after.as_deref())?;
        for row in &page.rows {
            if let Some((use_id, flow)) = &flow {
                if counts(flow, workflow::status_of(&row.row, use_id), None) {
                    continue;
                }
            }
            if targets.len() == EACH_LIMIT {
                more = true;
                break 'pages;
            }
            targets.push(row.key.clone());
        }
        match (page.more, page.rows.last()) {
            (true, Some(last)) => after = Some(last.key.clone()),
            _ => break,
        }
    }
    let heard = heard_of(cx, listened)?;
    let mut nexts = Nexts::default();
    // A row whose update waits on the host goes on to the next, so one
    // round answers every row's next read (Stop::is_waiting); the wait is
    // returned at the end, over a refusal after it.
    let mut waiting: Option<Stop> = None;
    for target in &targets {
        match set_one(cx, spec, target, sets, &heard, &mut nexts) {
            Ok(()) => {}
            Err(stop) if stop.is_waiting() => {
                waiting.get_or_insert(stop);
            }
            Err(_) if waiting.is_some() => {}
            Err(stop) => return Err(stop),
        }
    }
    if let Some(stop) = waiting {
        return Err(stop);
    }
    if more {
        let mut payload = json!({ "rule": n, "after": targets.last() });
        if let Listened::Linked { type_name, key } = listened {
            payload["heard"] = json!({ "type": type_name, "key": key });
        }
        cx.arm(&each_deadline(n), cx.now(), payload)?;
    }
    Ok(())
}

// set_one writes a rule's fields on one row of a type, where it can, in one
// update of that row: the row gone, a `{ field }` of a heard row that is
// gone, and a guard's veto leave it as it is.
fn set_one(
    cx: &Cx<'_, ReactionsConfig>,
    spec: &TypeSpec,
    key: &str,
    sets: &[ReactionsSet],
    heard: &HeardRow<'_>,
    nexts: &mut Nexts,
) -> Hook<()> {
    let type_name = spec.name.as_str();
    let Some(row) = cx.row_of(type_name, key)? else {
        return Ok(());
    };
    let mut patch = Map::new();
    for one in sets {
        let Some(field) = named_field(&spec.fields, &one.field) else {
            return Err(cx.defect(format!(
                "a rule sets {} of {type_name} {key}, which is not a field of {type_name} ({})",
                one.field,
                listed(&own_names(&spec.fields))
            )));
        };
        let value = match &one.value {
            ReactionsValue::Literal(value) => match literal_of(field, value) {
                Some(value) => value,
                None => {
                    return Err(cx.defect(format!(
                        "a rule sets {} of {type_name} {key} to {value}, which is no {} value",
                        one.field, field.type_name
                    )))
                }
            },
            ReactionsValue::Key => {
                let Some((_, heard_key, _)) = heard else {
                    return Ok(());
                };
                Value::String(heard_key.clone())
            }
            ReactionsValue::Field(name) => {
                let Some((heard_spec, _, own)) = heard else {
                    return Ok(());
                };
                let Some(read) = named_field(&heard_spec.fields, name) else {
                    return Err(cx.defect(format!(
                        "a rule sets {} of {type_name} {key} to field {name} of {}, which has no such field ({})",
                        one.field,
                        heard_spec.name,
                        listed(&own_names(&heard_spec.fields))
                    )));
                };
                own.get(&read.name).cloned().unwrap_or(Value::Null)
            }
            ReactionsValue::Next(next) => {
                let Some(relation) = &field.relation else {
                    return Err(cx.defect(format!(
                        "a rule sets {} of {type_name} {key} to the next row, and {} is no to-one relation of {type_name}",
                        one.field, one.field
                    )));
                };
                let current = row.own.get(&field.name).cloned().unwrap_or(Value::Null);
                next_of(cx, &relation.type_name, &current, next, nexts)?
            }
        };
        patch.insert(field.name.clone(), value);
    }
    match cx.update_on(type_name, key, &Value::Object(patch)) {
        Ok(_) => Ok(()),
        // A guard's refusal leaves the target as it is.
        Err(stop)
            if stop
                .refusal()
                .is_some_and(|refusal| refusal.code == Code::Vetoed) =>
        {
            Ok(())
        }
        Err(stop) => Err(stop),
    }
}

// The next rows a run found, by the type and the current row's key, so the
// rows of one each that point at one row read its type once.
type Nexts = BTreeMap<(String, String), Value>;

// next_of is the key of the row of a type that follows the current one, as
// a relation holds a key (a number for a number), or null when none does:
// the first after it by `by` and then by key among the rows whose `within`
// holds what its own holds, read a page at a time ([`View::read_rows`]). A
// current row that is gone, or whose by or within holds no value, has none.
fn next_of(
    cx: &Cx<'_, ReactionsConfig>,
    type_name: &str,
    current: &Value,
    next: &ReactionsNext,
    nexts: &mut Nexts,
) -> Hook<Value> {
    let Some(key) = key_of(current) else {
        return Ok(Value::Null);
    };
    let at = (type_name.to_owned(), key.clone());
    if let Some(found) = nexts.get(&at) {
        return Ok(found.clone());
    }
    let Some(spec) = cx.read_spec(type_name)? else {
        return Ok(Value::Null);
    };
    let named = |name: &str, member: &str| -> Hook<String> {
        match named_field(&spec.fields, name) {
            Some(field) => Ok(field.name.clone()),
            None => Err(cx.defect(format!(
                "next.{member} names {name}, which is not a field of {type_name} ({})",
                listed(&own_names(&spec.fields))
            ))),
        }
    };
    let by = named(&next.by, "by")?;
    let within = named(&next.within, "within")?;
    let Some(row) = cx.row_of(type_name, &key)? else {
        return Ok(Value::Null);
    };
    let (Some(from), Some(shared)) = (
        row.own.get(&by).filter(|value| !value.is_null()),
        row.own.get(&within).filter(|value| !value.is_null()),
    ) else {
        nexts.insert(at, Value::Null);
        return Ok(Value::Null);
    };
    let equal: Map<String, Value> = [(within, shared.clone())].into_iter().collect();
    let mut best: Option<(Value, String)> = None;
    let mut after: Option<String> = None;
    loop {
        let page = cx.read_rows(type_name, &equal, &[], after.as_deref())?;
        for candidate in &page.rows {
            let Some(value) = candidate.row.own.get(&by) else {
                continue;
            };
            if !follows((value, &candidate.key), (from, &key)) {
                continue;
            }
            let better = best
                .as_ref()
                .is_none_or(|(held, held_key)| follows((held, held_key), (value, &candidate.key)));
            if better {
                best = Some((value.clone(), candidate.key.clone()));
            }
        }
        match (page.more, page.rows.last()) {
            (true, Some(last)) => after = Some(last.key.clone()),
            _ => break,
        }
    }
    let found = best.map_or(Value::Null, |(_, found)| key_like(&found, current));
    nexts.insert(at, found.clone());
    Ok(found)
}

// follows reports whether a row, by its value of by and its key, comes
// after another in next's order: by value, then by key. Values of two kinds,
// or of a kind with no order, never follow.
fn follows(row: (&Value, &str), other: (&Value, &str)) -> bool {
    let by = match (row.0, other.0) {
        (Value::Number(a), Value::Number(b)) => match (a.as_f64(), b.as_f64()) {
            (Some(a), Some(b)) => a.partial_cmp(&b),
            _ => None,
        },
        (Value::String(a), Value::String(b)) => Some(a.cmp(b)),
        _ => None,
    };
    match by {
        Some(Ordering::Greater) => true,
        Some(Ordering::Equal) => row.1 > other.1,
        _ => false,
    }
}

// key_like is a row's key as a relation that holds `like` holds one: a
// number where it holds a number and the key is one, else its text.
fn key_like(key: &str, like: &Value) -> Value {
    if like.is_number() {
        if let Ok(number) = key.parse::<i64>() {
            return Value::from(number);
        }
    }
    Value::String(key.to_owned())
}

// named_field is the own field of a type a rule names: an own field by its
// name, or a to-one relation by its name, whose field holds its key.
fn named_field<'s>(fields: &'s [FieldSpec], name: &str) -> Option<&'s FieldSpec> {
    fields
        .iter()
        .find(|field| field.relation.is_none() && field.name == name)
        .or_else(|| {
            fields.iter().find(|field| {
                field
                    .relation
                    .as_ref()
                    .is_some_and(|relation| relation.name == name)
            })
        })
}

// own_names lists a type's own fields as a rule names them: a relation by
// its name.
fn own_names(fields: &[FieldSpec]) -> Vec<&str> {
    fields
        .iter()
        .map(|field| {
            field
                .relation
                .as_ref()
                .map_or(field.name.as_str(), |relation| relation.name.as_str())
        })
        .collect()
}

// move_to moves a rule's target to its state, where it can: the row,
// through the Workflow the config reads, or the row its to-one relation
// points at, through that type's one Workflow. `from`, for an enters rule
// on the row itself, is the state the row must still be in.
fn move_to(
    cx: &Cx<'_, ReactionsConfig>,
    link: Option<&str>,
    to: &str,
    from: Option<&str>,
) -> Hook<()> {
    let (type_name, key, use_id, flow) = match link {
        None => {
            let Some(use_id) = &cx.config().status else {
                return Err(cx.defect("a then reached its move with no Workflow to move"));
            };
            let spec = cx.read_spec(cx.type_name())?;
            let flow = spec
                .and_then(|spec| spec.use_of(use_id))
                .map_or(Value::Null, |(_, entry)| entry.config_or_empty());
            (
                cx.type_name().to_owned(),
                cx.key().unwrap_or_default().to_owned(),
                use_id.clone(),
                flow,
            )
        }
        Some(link) => {
            let Some((field, target)) = relation_of(cx, link)? else {
                return Ok(());
            };
            let Some(key) = cx.own_field(&field).as_ref().and_then(key_of) else {
                return Ok(());
            };
            let Some(spec) = cx.read_spec(&target)? else {
                return Ok(());
            };
            let workflows = workflows_of(spec);
            let entry = match workflows.as_slice() {
                [entry] => *entry,
                [] => {
                    return Err(cx.defect(format!(
                        "a rule moves {target} {key} to {to}, but {target} does not compose Workflow"
                    )))
                }
                _ => {
                    return Err(cx.defect(format!(
                        "a rule moves {target} {key} to {to}, and {target} has several Workflows ({}); a rule moves a type's one Workflow",
                        ids_of(&workflows)
                    )))
                }
            };
            (target, key, entry.id().to_owned(), entry.config_or_empty())
        }
    };
    let states = strings(flow.get("states"));
    if !states.iter().any(|state| state == to) {
        return Err(cx.defect(format!(
            "a rule moves {type_name} {key} to {to}, which is not a state of {type_name}'s Workflow ({})",
            states.join(", ")
        )));
    }
    let Some(row) = cx.row_of(&type_name, &key)? else {
        return Ok(());
    };
    let Some(status) = workflow::status_of(&row, &use_id) else {
        return Ok(());
    };
    if status == to || from.is_some_and(|from| status != from) {
        return Ok(());
    }
    let allowed = flow
        .get("transitions")
        .and_then(Value::as_array)
        .into_iter()
        .flatten()
        .any(|edge| {
            edge.get("from").and_then(Value::as_str) == Some(status)
                && edge.get("to").and_then(Value::as_str) == Some(to)
        });
    if !allowed {
        return Ok(());
    }
    let params = json!({ "to": to });
    let moved = if link.is_none() {
        cx.call(&use_id, workflow::TRANSITION, &params)
    } else {
        cx.call_on(&type_name, &key, &use_id, workflow::TRANSITION, &params)
    };
    match moved {
        Ok(_) => Ok(()),
        // A guard's refusal leaves the target as it is.
        Err(stop)
            if stop
                .refusal()
                .is_some_and(|refusal| refusal.code == Code::Vetoed) =>
        {
            Ok(())
        }
        Err(stop) => Err(stop),
    }
}

// relation_of reads a to-one relation of the row's type: the own field that
// holds its target's key, and the type it points at.
fn relation_of(cx: &Cx<'_, ReactionsConfig>, link: &str) -> Hook<Option<(String, String)>> {
    let Some(spec) = cx.read_spec(cx.type_name())? else {
        return Ok(None);
    };
    Ok(spec.relation(link).and_then(|field| {
        field
            .relation
            .as_ref()
            .map(|relation| (field.name.clone(), relation.type_name.clone()))
    }))
}

// workflows_of lists a type's Workflow uses, in list order.
fn workflows_of(spec: &TypeSpec) -> Vec<&UseSpec> {
    spec.uses
        .iter()
        .filter(|entry| entry.behavior == workflow::NAME)
        .collect()
}

fn ids_of(uses: &[&UseSpec]) -> String {
    let ids: Vec<&str> = uses.iter().map(|entry| entry.id()).collect();
    listed(&ids)
}

// listed joins names for a message, `none` for none.
fn listed(names: &[&str]) -> String {
    if names.is_empty() {
        "none".to_owned()
    } else {
        names.join(", ")
    }
}

// strings reads a list of strings, as JavaScript's join writes each.
fn strings(value: Option<&Value>) -> Vec<String> {
    value
        .and_then(Value::as_array)
        .into_iter()
        .flatten()
        .map(text_of)
        .collect()
}

// text_of reads a config's value as JavaScript's join writes it.
fn text_of(value: &Value) -> String {
    match value {
        Value::String(text) => text.clone(),
        other => serde_json::to_string(other).unwrap_or_default(),
    }
}

// ---- the config's rules ----

// A rule as the configSchema let it through: one the core runs, or a holds
// or revised rule, which waits for a later step.
enum Read {
    Rule(Box<ReactionsRule>),
    Holds(String),
    Revised(String),
}

fn text(value: &Value, key: &str) -> String {
    value
        .get(key)
        .and_then(Value::as_str)
        .unwrap_or_default()
        .to_owned()
}

// outcomes_of reads a list of outcomes the configSchema let through.
fn outcomes_of(value: Option<&Value>) -> Option<Vec<WorkflowOutcome>> {
    value.map(|outcomes| {
        outcomes
            .as_array()
            .into_iter()
            .flatten()
            .filter_map(Value::as_str)
            .filter_map(WorkflowOutcome::parse)
            .collect()
    })
}

// rule_of reads one rule the configSchema let through.
fn rule_of(raw: &Value) -> Read {
    let when = raw.get("when").cloned().unwrap_or(Value::Null);
    let terminal = |value: &Value| ReactionsTerminal {
        schema: text(value, "schema"),
        link: text(value, "link"),
        outcomes: outcomes_of(value.get("outcomes")),
    };
    let when = if let Some(state) = when.get("enters") {
        ReactionsWhen::Enters(text_of(state))
    } else if let Some(changes) = when.get("changes") {
        ReactionsWhen::Changes(ReactionsChanges {
            field: text(changes, "field"),
            to: changes.get("to").cloned(),
            from: changes.get("from").cloned(),
        })
    } else if let Some(all) = when.get("allTerminal") {
        ReactionsWhen::AllTerminal(terminal(all))
    } else if let Some(any) = when.get("anyTerminal") {
        ReactionsWhen::AnyTerminal(terminal(any))
    } else if let Some(rollup) = when.get("holds") {
        return Read::Holds(text_of(rollup));
    } else {
        return Read::Revised(
            when.get("revised")
                .map(|revised| text(revised, "link"))
                .unwrap_or_default(),
        );
    };
    let then = raw.get("then").cloned().unwrap_or(Value::Null);
    let effect = match then.get("set").and_then(Value::as_object) {
        Some(set) => ReactionsEffect::Set(
            set.iter()
                .map(|(field, value)| ReactionsSet {
                    field: field.clone(),
                    value: value_of_set(value),
                })
                .collect(),
        ),
        None => ReactionsEffect::Transition(text(&then, "transition")),
    };
    Read::Rule(Box::new(ReactionsRule {
        when,
        then: ReactionsThen {
            effect,
            link: then.get("link").and_then(Value::as_str).map(str::to_owned),
            each: then.get("each").map(|each| ReactionsEach {
                schema: text(each, "schema"),
                link: text(each, "link"),
                unfinished: each.get("unfinished") == Some(&Value::Bool(true)),
            }),
        },
    }))
}

// value_of_set reads a set's value the configSchema let through: `{ field
// }`, `{ next }`, `{ literal }`, `{ key: true }`, or a literal.
fn value_of_set(value: &Value) -> ReactionsValue {
    if let Some(name) = value.get("field").and_then(Value::as_str) {
        return ReactionsValue::Field(name.to_owned());
    }
    if let Some(literal) = value.get("literal") {
        return ReactionsValue::Literal(literal.clone());
    }
    if value.get("key") == Some(&Value::Bool(true)) {
        return ReactionsValue::Key;
    }
    match value.get("next") {
        Some(next) => ReactionsValue::Next(ReactionsNext {
            by: text(next, "by"),
            within: text(next, "within"),
        }),
        None => ReactionsValue::Literal(value.clone()),
    }
}

// literal_of is a literal as the core holds a value of the field it sets
// (#818): a date-time's text, on a field of instants, as its epoch
// milliseconds, as Timers reads one ([`crate::timers::parse_date_time`]);
// a wall date-time's text as its canonical text; a UUID's hyphenated text,
// on a UUID field, as its base62 wire form; any other value as it is.
// `None` for a text a field of instants or a wall date-time reads no time
// from, which the build refuses.
fn literal_of(field: &FieldSpec, value: &Value) -> Option<Value> {
    let Value::String(text) = value else {
        return Some(value.clone());
    };
    if field.date_time {
        return crate::timers::parse_date_time(text).map(Value::from);
    }
    match field.type_name.as_str() {
        "Temporal.LocalDateTime" => superschematic_rules::civil::wall_text(text).map(Value::String),
        "Identity.UUID" | "Identity.UserID" => {
            Some(Value::String(crate::subjects::canonical_subject(text)))
        }
        _ => Some(value.clone()),
    }
}

// places lists where a rule reads the status of the Workflow the config
// reads: an enters rule, and a then with no link that moves the row.
fn places(rule: &ReactionsRule) -> Vec<&'static str> {
    let mut places = Vec::new();
    if matches!(rule.when, ReactionsWhen::Enters(_)) {
        places.push("when.enters");
    }
    if rule.then.link.is_none() && rule.then.transition().is_some() {
        places.push("then");
    }
    places
}

/// The Workflow the rules read, as the config's `status` and the type's uses
/// resolve it.
enum Status<'a> {
    /// The type lists no Workflow.
    None,
    /// The Workflow use the config names, or the type's one.
    Of(&'a UseSpec),
    /// The type lists several, by id, and the config names none.
    Several(String),
}

// The type a config is held to: its name, its own fields, its relations, its
// uses and the declarations of their behaviors.
struct Spec<'a> {
    name: &'a str,
    fields: &'a [FieldSpec],
    uses: &'a [UseSpec],
    target: ConfigTarget<'a>,
}

impl<'a> Spec<'a> {
    fn of(target: &ConfigTarget<'a>) -> Self {
        Spec {
            name: target.type_name(),
            fields: target.fields(),
            uses: target.uses(),
            target: *target,
        }
    }

    // status resolves the Workflow the rules read: the one status names, or
    // the type's one.
    fn status(&self, named: Option<&str>) -> Result<Status<'a>, ConfigError> {
        let workflows: Vec<&'a UseSpec> = self
            .uses
            .iter()
            .filter(|entry| entry.behavior == workflow::NAME)
            .collect();
        match named {
            Some(named) => match workflows.iter().find(|entry| entry.id() == named) {
                Some(entry) => Ok(Status::Of(entry)),
                None => Err(format!(
                    "status \"{named}\" is not a Workflow of the type (its Workflows: {})",
                    ids_of(&workflows)
                )
                .into()),
            },
            None => Ok(match workflows.as_slice() {
                [] => Status::None,
                [entry] => Status::Of(entry),
                _ => Status::Several(ids_of(&workflows)),
            }),
        }
    }

    // names lists the fields a changes rule names on the type: its own as a
    // rule names them, a relation by its name, then the field anchors.
    fn names(&self) -> Vec<&'a str> {
        let mut names: Vec<&str> = self
            .fields
            .iter()
            .map(|field| {
                field
                    .relation
                    .as_ref()
                    .map_or(field.name.as_str(), |relation| relation.name.as_str())
            })
            .collect();
        names.extend(self.uses.iter().filter_map(UseSpec::field));
        names
    }

    // relation is the type a to-one relation of the type points at, by the
    // relation's name.
    fn relation(&self, name: &str) -> Option<&'a str> {
        self.fields.iter().find_map(|field| {
            field
                .relation
                .as_ref()
                .filter(|relation| relation.name == name)
                .map(|relation| relation.type_name.as_str())
        })
    }

    // relation_names lists the names of the type's to-one relations, in
    // field order.
    fn relation_names(&self) -> Vec<&'a str> {
        self.fields
            .iter()
            .filter_map(|field| field.relation.as_ref())
            .map(|relation| relation.name.as_str())
            .collect()
    }
}

// fields_of holds the fields changes rules name to the type and returns each
// resolved: a field of the table by its name (an own field, a relation, a
// field anchor), or the engine's qualified form, the longest of the type's
// use ids that prefixes it, a dot, a field its behavior declares, and the
// members below. It refuses a field the behavior computes at a read, which
// no column holds and no write carries, and Workflow's enteredAt, which
// every move of the status moves.
fn fields_of(
    rules: &[(usize, &ReactionsRule)],
    spec: &Spec<'_>,
) -> Result<Vec<(String, ReactionsField)>, ConfigError> {
    let mut fields: Vec<(String, ReactionsField)> = Vec::new();
    for (n, rule) in rules {
        let ReactionsWhen::Changes(changes) = &rule.when else {
            continue;
        };
        let at = format!("rule {n}: when.changes");
        let name = changes.field.as_str();
        let resolved = if name.contains('.') {
            qualified(&at, name, spec)?
        } else if let Some(field) = named_field(spec.fields, name) {
            ReactionsField {
                use_id: None,
                field: field.name.clone(),
                members: Vec::new(),
            }
        } else if let Some(entry) = spec.uses.iter().find(|entry| entry.field() == Some(name)) {
            let value = spec
                .target
                .declaration(&entry.behavior)
                .and_then(|declaration| declaration.value.clone())
                .unwrap_or_default();
            ReactionsField {
                use_id: Some(entry.id().to_owned()),
                field: value,
                members: Vec::new(),
            }
        } else {
            return Err(format!(
                "{at} names {name}, which is not a field of {} ({})",
                spec.name,
                listed(&spec.names())
            )
            .into());
        };
        if !fields.iter().any(|(known, _)| known == name) {
            fields.push((name.to_owned(), resolved));
        }
    }
    Ok(fields)
}

// qualified resolves the engine's qualified form of a changes rule's field:
// a use's id, a dot, a field its behavior declares, and members below it.
fn qualified(at: &str, name: &str, spec: &Spec<'_>) -> Result<ReactionsField, ConfigError> {
    let entry = spec
        .uses
        .iter()
        .filter(|entry| {
            let id = entry.id();
            name.len() > id.len() && name.starts_with(id) && name.as_bytes()[id.len()] == b'.'
        })
        .max_by_key(|entry| entry.id().len());
    let Some(entry) = entry else {
        let ids: Vec<&str> = spec.uses.iter().map(UseSpec::id).collect();
        return Err(format!(
            "{at} names {name}, which is not a field of a behavior the type lists ({})",
            listed(&ids)
        )
        .into());
    };
    let behavior = entry.behavior.as_str();
    let mut path = name[entry.id().len() + 1..].split('.');
    let field = path.next().unwrap_or_default().to_owned();
    let members: Vec<String> = path.map(str::to_owned).collect();
    let declared: Vec<&str> = spec
        .target
        .declaration(behavior)
        .map(|declaration| declaration.fields.iter().map(String::as_str).collect())
        .unwrap_or_default();
    if !declared.contains(&field.as_str()) {
        return Err(format!(
            "{at} names {name}, but {behavior} declares no field {field} ({})",
            listed(&declared)
        )
        .into());
    }
    if spec
        .target
        .declaration(behavior)
        .is_some_and(|declaration| declaration.is_computed(&field))
    {
        return Err(format!(
            "{at} names {name}, which {behavior} computes at a read and no column holds, so a write of the row does not carry it: a rule on it waits for a later step (D103)"
        )
        .into());
    }
    if behavior == workflow::NAME && field == workflow::ENTERED_AT {
        let status = match &entry.anchor {
            Anchor::Type => format!("{}.{}", entry.id(), workflow::STATUS),
            Anchor::Field(field) => field.clone(),
        };
        return Err(format!(
            "{at} names {name}, which every move of the status moves; a rule on {status} hears those"
        )
        .into());
    }
    Ok(ReactionsField {
        use_id: Some(entry.id().to_owned()),
        field,
        members,
    })
}

// A Workflow config as the type holds it, when it has the shape Workflow
// takes; one of another shape is Workflow's to refuse.
struct Flow {
    states: Vec<String>,
    transitions: Vec<(Option<String>, Option<String>)>,
}

fn flow_of(entry: &UseSpec) -> Option<Flow> {
    let config = entry.config_or_empty();
    let states = config.get("states").filter(|states| states.is_array())?;
    let transitions = config.get("transitions")?.as_array()?;
    Some(Flow {
        states: strings(Some(states)),
        transitions: transitions
            .iter()
            .map(|edge| {
                (
                    edge.get("from").and_then(Value::as_str).map(str::to_owned),
                    edge.get("to").and_then(Value::as_str).map(str::to_owned),
                )
            })
            .collect(),
    })
}

// check_rules holds the rules to the type's Workflow, relations and own
// fields, in the engine's words, and refuses the cycles of the rules on the
// row itself: the states its moves go round, and the rules whose sets set
// one another off in a circle.
fn check_rules(
    rules: &[(usize, &ReactionsRule)],
    fields: &[(String, ReactionsField)],
    spec: &Spec<'_>,
    status: &Status<'_>,
) -> Result<(), ConfigError> {
    let status_use = match status {
        Status::Of(entry) => Some(*entry),
        _ => None,
    };
    let flow = status_use.and_then(flow_of);
    let not_state = |flow: &Flow, state: &str| {
        format!(
            "\"{state}\" is not a state of the type's Workflow ({})",
            flow.states.join(", ")
        )
    };
    let mut moves: Vec<(String, String)> = Vec::new();
    let mut selves: Vec<Own<'_>> = Vec::new();
    for (n, rule) in rules {
        let at = format!("rule {n}");
        if let (ReactionsWhen::Enters(state), Some(flow)) = (&rule.when, &flow) {
            if !flow.states.contains(state) {
                return Err(format!("{at}: when.enters {}", not_state(flow, state)).into());
            }
        }
        // A changes rule on a Workflow's status names states, as an enters
        // rule does, of the Workflow whose status it is.
        let on_status = match &rule.when {
            ReactionsWhen::Changes(changes) => fields
                .iter()
                .find(|(known, _)| *known == changes.field)
                .and_then(|(_, field)| status_field(spec, field))
                .map(|entry| (changes, entry)),
            _ => None,
        };
        if let Some((changes, entry)) = on_status {
            if let Some(own) = flow_of(entry) {
                for (key, state) in [("to", changes.to.as_ref()), ("from", changes.from.as_ref())] {
                    match state {
                        Some(Value::String(state)) if !own.states.contains(state) => {
                            return Err(format!(
                                "{at}: when.changes.{key} {}",
                                not_state(&own, state)
                            )
                            .into());
                        }
                        Some(Value::String(_)) | None => {}
                        Some(other) => {
                            return Err(format!(
                                "{at}: when.changes.{key} {} is not a state of the type's Workflow ({})",
                                serde_json::to_string(other).unwrap_or_default(),
                                own.states.join(", ")
                            )
                            .into());
                        }
                    }
                }
            }
        }
        if let Some((form, terminal)) = rule.when.terminal() {
            if terminal.schema == spec.name && spec.relation(&terminal.link) != Some(spec.name) {
                return Err(format!(
                    "{at}: when.{form} names link {} of {}, which has no such link to {}",
                    terminal.link, spec.name, spec.name
                )
                .into());
            }
        }
        if let Some(link) = &rule.then.link {
            if spec.relation(link).is_none() {
                return Err(format!(
                    "{at}: then.link {link} is not a to-one relation of {} ({})",
                    spec.name,
                    listed(&spec.relation_names())
                )
                .into());
            }
        }
        // A then with each sets the fields of the rows it names, which no
        // link names too; on the type itself, its link is one to the type.
        if let Some(each) = &rule.then.each {
            if rule.then.transition().is_some() {
                return Err(format!(
                    "{at}: then.each names the rows a set writes, and the then moves: a then with each sets their fields"
                )
                .into());
            }
            if let Some(link) = &rule.then.link {
                return Err(format!(
                    "{at}: then.each and then.link {link} each name the rows a then writes: a then names one"
                )
                .into());
            }
            if each.schema == spec.name && spec.relation(&each.link) != Some(spec.name) {
                return Err(format!(
                    "{at}: then.each names link {} of {}, which has no such link to {}",
                    each.link, spec.name, spec.name
                )
                .into());
            }
        }
        let on_row = rule.then.link.is_none() && rule.then.each.is_none();
        // A set on the row itself names the type's own fields, and so does
        // a { field } of the row an enters or a changes rule heard, which
        // is the row itself; a field anchor's field is its behavior's. A
        // { next } on the row itself sets a to-one relation of it, and on
        // one to the type itself, by and within name its own fields.
        if let ReactionsEffect::Set(sets) = &rule.then.effect {
            let anchored = |name: &str| spec.uses.iter().find(|entry| entry.field() == Some(name));
            for one in sets {
                let name = one.field.as_str();
                if on_row {
                    if let Some(entry) = anchored(name) {
                        return Err(format!(
                            "{at}: then.set names {name}, which is behavior {}'s field: only its operations change it",
                            entry.behavior
                        )
                        .into());
                    }
                    if named_field(spec.fields, name).is_none() {
                        return Err(format!(
                            "{at}: then.set names {name}, which is not a field of {} ({})",
                            spec.name,
                            listed(&own_names(spec.fields))
                        )
                        .into());
                    }
                }
                if let ReactionsValue::Next(next) = &one.value {
                    if on_row {
                        next_issue(&at, name, next, spec)?;
                    }
                    continue;
                }
                let ReactionsValue::Field(read) = &one.value else {
                    continue;
                };
                if rule.when.terminal().is_some() {
                    continue;
                }
                if let Some(entry) = anchored(read) {
                    return Err(format!(
                        "{at}: then.set.{name} reads field {read}, which is behavior {}'s field: a set reads an own field of the instance the rule heard",
                        entry.behavior
                    )
                    .into());
                }
                if named_field(spec.fields, read).is_none() {
                    return Err(format!(
                        "{at}: then.set.{name} reads field {read}, which is not a field of {} ({})",
                        spec.name,
                        listed(&own_names(spec.fields))
                    )
                    .into());
                }
            }
        }
        if !on_row {
            continue;
        }
        // What a rule on the row itself hears of the row, for the circles
        // its sets and moves make.
        let on_own_status = on_status
            .filter(|(_, entry)| status_use.is_some_and(|status| status.id() == entry.id()));
        let hears = match &rule.when {
            ReactionsWhen::Enters(state) => Hears::Status(Some(state.as_str())),
            ReactionsWhen::Changes(changes) => match on_own_status {
                Some(_) => Hears::Status(changes.to.as_ref().and_then(Value::as_str)),
                None => fields
                    .iter()
                    .find(|(known, _)| *known == changes.field)
                    .filter(|(_, field)| field.use_id.is_none())
                    .map_or(Hears::Nothing, |(_, field)| {
                        Hears::Field(field.field.as_str(), changes.to.as_ref())
                    }),
            },
            _ => Hears::Nothing,
        };
        selves.push(Own {
            n: *n,
            hears,
            effect: &rule.then.effect,
        });
        let Some(to) = rule.then.transition() else {
            continue;
        };
        let Some(flow) = &flow else {
            continue;
        };
        if !flow.states.iter().any(|state| state == to) {
            return Err(format!("{at}: then.transition {}", not_state(flow, to)).into());
        }
        // An enters rule, and a changes rule on the status with to, acts
        // only while the row is still in that state.
        let from = match &rule.when {
            ReactionsWhen::Enters(state) => Some(state.as_str()),
            _ => on_own_status
                .and_then(|(changes, _)| changes.to.as_ref())
                .and_then(Value::as_str),
        };
        let leads = |from: Option<&str>, into: &str| {
            flow.transitions.iter().any(|(source, target)| {
                from.is_none_or(|from| source.as_deref() == Some(from))
                    && target.as_deref() == Some(into)
            })
        };
        if let Some(from) = from {
            if !leads(Some(from), to) {
                return Err(format!(
                    "{at}: no transition of the type's Workflow leads from {from} to {to}, so the rule could never move the instance"
                )
                .into());
            }
            moves.push((from.to_owned(), to.to_owned()));
        } else if !leads(None, to) {
            return Err(format!(
                "{at}: no transition of the type's Workflow leads to {to}, so the rule could never move the instance"
            )
            .into());
        } else if on_own_status.is_some() {
            // Without to it hears every move of the status, so it moves the
            // row on from each state a transition to its state leaves.
            for (source, target) in &flow.transitions {
                if target.as_deref() == Some(to) {
                    moves.push((source.clone().unwrap_or_default(), to.to_owned()));
                }
            }
        }
    }
    if let Some(found) = cycle(&moves) {
        return Err(format!(
            "its rules on the instance itself move it round the states {} for ever",
            found.join(", ")
        )
        .into());
    }
    if let Some(found) = circle(&selves, spec.fields) {
        let rules: Vec<String> = found.iter().map(|n| format!("rule {n}")).collect();
        return Err(format!(
            "its rules on the instance itself set one another off for ever: {}",
            rules.join(", ")
        )
        .into());
    }
    Ok(())
}

// next_issue refuses a { next } a set on the row itself gives a field that
// is no to-one relation of the type, and, on one to the type itself, a by
// or a within that names no own field of it.
fn next_issue(
    at: &str,
    name: &str,
    next: &ReactionsNext,
    spec: &Spec<'_>,
) -> Result<(), ConfigError> {
    let Some(relation) = named_field(spec.fields, name).and_then(|field| field.relation.as_ref())
    else {
        return Err(format!(
            "{at}: then.set.{name} is {{ next }}, and {name} is not a to-one relation of {}: next follows the instance a relation points to",
            spec.name
        )
        .into());
    };
    if relation.type_name != spec.name {
        return Ok(());
    }
    for (member, field) in [("by", &next.by), ("within", &next.within)] {
        if named_field(spec.fields, field).is_none() {
            return Err(format!(
                "{at}: then.set.{name}.next.{member} names {field}, which is not a field of {} ({})",
                spec.name,
                listed(&own_names(spec.fields))
            )
            .into());
        }
    }
    Ok(())
}

// What a rule on the row itself hears of the row: a move of the status the
// config reads, into a state when it names one, or a move of an own field,
// to a value when it names one.
enum Hears<'a> {
    Nothing,
    Status(Option<&'a str>),
    Field(&'a str, Option<&'a Value>),
}

// A rule on the row itself, for the circles its rules make: its number,
// what it hears and what it does.
struct Own<'a> {
    n: usize,
    hears: Hears<'a>,
    effect: &'a ReactionsEffect,
}

// fires reports whether what one rule on the row itself does can set
// another off: a move into the state the other hears, or any state when it
// names none; a set of the field the other hears, to the value it names, to
// any value when it names none, or to a `{ field }`, a `{ next }` or a `{
// key }`, whose value no config knows. A set of null moves a field to no
// value, which no `to` names.
fn fires(from: &Own<'_>, to: &Own<'_>, fields: &[FieldSpec]) -> bool {
    match (from.effect, &to.hears) {
        (ReactionsEffect::Transition(state), Hears::Status(heard)) => {
            heard.is_none_or(|heard| heard == state)
        }
        (ReactionsEffect::Set(sets), Hears::Field(field, wanted)) => sets.iter().any(|one| {
            named_field(fields, &one.field).is_some_and(|named| named.name == *field)
                && match &one.value {
                    ReactionsValue::Field(_) | ReactionsValue::Next(_) | ReactionsValue::Key => {
                        true
                    }
                    ReactionsValue::Literal(Value::Null) => wanted.is_none(),
                    ReactionsValue::Literal(value) => {
                        wanted.is_none_or(|wanted| json_equal(wanted, value))
                    }
                }
        }),
        _ => false,
    }
}

// circle finds rules on the row itself that set one another off in a
// circle with a set in it (#818), from the first rule that sets: each
// rule's number, the first again at the end. A circle of moves alone is the
// states' to find ([`cycle`]), which knows a move into the state a row is
// in changes nothing.
fn circle(selves: &[Own<'_>], fields: &[FieldSpec]) -> Option<Vec<usize>> {
    fn visit(
        at: usize,
        goal: usize,
        selves: &[Own<'_>],
        fields: &[FieldSpec],
        path: &mut Vec<usize>,
        seen: &mut [bool],
    ) -> bool {
        for next in 0..selves.len() {
            if !fires(&selves[at], &selves[next], fields) {
                continue;
            }
            if next == goal {
                return true;
            }
            if seen[next] {
                continue;
            }
            seen[next] = true;
            path.push(next);
            if visit(next, goal, selves, fields, path, seen) {
                return true;
            }
            path.pop();
        }
        false
    }
    for start in 0..selves.len() {
        if !matches!(selves[start].effect, ReactionsEffect::Set(_)) {
            continue;
        }
        let mut path = vec![start];
        let mut seen = vec![false; selves.len()];
        seen[start] = true;
        if visit(start, start, selves, fields, &mut path, &mut seen) {
            let mut found: Vec<usize> = path.iter().map(|at| selves[*at].n).collect();
            found.push(selves[start].n);
            return Some(found);
        }
    }
    None
}

// status_field is the Workflow use whose status a changes rule's field is:
// a Workflow use's value field, with no member below it.
fn status_field<'a>(spec: &Spec<'a>, field: &ReactionsField) -> Option<&'a UseSpec> {
    let use_id = field.use_id.as_deref()?;
    if !field.members.is_empty() || field.field != workflow::STATUS {
        return None;
    }
    spec.uses
        .iter()
        .find(|entry| entry.id() == use_id && entry.behavior == workflow::NAME)
}

// cycle finds a cycle among the moves of rules on the row itself: from the
// state they fire on to the state they move to.
fn cycle(moves: &[(String, String)]) -> Option<Vec<String>> {
    let mut next: Vec<(&str, Vec<&str>)> = Vec::new();
    for (from, to) in moves {
        match next.iter_mut().find(|(state, _)| state == from) {
            Some((_, targets)) => targets.push(to),
            None => next.push((from, vec![to])),
        }
    }
    fn visit<'s>(
        state: &'s str,
        path: &mut Vec<&'s str>,
        next: &[(&'s str, Vec<&'s str>)],
        done: &mut HashSet<&'s str>,
    ) -> Option<Vec<String>> {
        if let Some(at) = path.iter().position(|known| *known == state) {
            let mut found: Vec<String> =
                path[at..].iter().map(|state| (*state).to_owned()).collect();
            found.push(state.to_owned());
            return Some(found);
        }
        if done.contains(state) {
            return None;
        }
        let targets = next
            .iter()
            .find(|(known, _)| *known == state)
            .map(|(_, targets)| targets.clone())
            .unwrap_or_default();
        for to in targets {
            path.push(state);
            let found = visit(to, path, next, done);
            path.pop();
            if found.is_some() {
                return found;
            }
        }
        done.insert(state);
        None
    }
    let mut done = HashSet::new();
    for (state, _) in &next {
        if let Some(found) = visit(state, &mut Vec::new(), &next, &mut done) {
            return Some(found);
        }
    }
    None
}

// ---- the configSchema, in ajv's words ----

// config_issues lists what a config breaks of the declaration's
// configSchema, in the schema loader's words.
fn config_issues(raw: &Value) -> Issues {
    let mut issues = Issues::default();
    let Some(config) = raw.as_object() else {
        issues.push("", "type", "must be object");
        return issues;
    };
    unknown_keys("", config, &CONFIG_KEYS, &mut issues);
    match config.get("rules") {
        None => issues.push("", "required", "must have required property 'rules'"),
        Some(rules) => rules_issues(rules, &mut issues),
    }
    if let Some(status) = config.get("status") {
        schema::text_issues("/status", status, &mut issues);
    }
    issues
}

fn rules_issues(rules: &Value, issues: &mut Issues) {
    let at = "/rules";
    let Some(items) = rules.as_array() else {
        issues.push(at, "type", "must be array");
        return;
    };
    if items.is_empty() {
        issues.push(at, "minItems", "must NOT have fewer than 1 items");
    }
    if items.len() > RULES_MAX_ITEMS {
        issues.push(
            at,
            "maxItems",
            format!("must NOT have more than {RULES_MAX_ITEMS} items"),
        );
    }
    for (i, rule) in items.iter().enumerate() {
        rule_issues(&format!("{at}/{i}"), rule, issues);
    }
}

fn rule_issues(at: &str, rule: &Value, issues: &mut Issues) {
    let Some(members) = rule.as_object() else {
        issues.push(at, "type", "must be object");
        return;
    };
    unknown_keys(at, members, &RULE_KEYS, issues);
    for key in ["then", "when"] {
        if !members.contains_key(key) {
            issues.push(
                at,
                "required",
                format!("must have required property '{key}'"),
            );
        }
    }
    if let Some(then) = members.get("then") {
        then_issues(&schema::member(at, "then"), then, issues);
    }
    if let Some(when) = members.get("when") {
        when_issues(&schema::member(at, "when"), when, issues);
    }
}

fn then_issues(at: &str, then: &Value, issues: &mut Issues) {
    const ONE_OF: &str = "must match exactly one schema in oneOf";
    let Some(members) = then.as_object() else {
        issues.push(at, "type", "must be object");
        // What is no object meets both branches of the oneOf, each a
        // required member of an object.
        issues.push(at, "oneOf", ONE_OF);
        return;
    };
    unknown_keys(at, members, &THEN_KEYS, issues);
    // A then holds a transition or a set, one of the two.
    match (members.get("transition"), members.get("set")) {
        (Some(_), None) | (None, Some(_)) => {}
        (Some(_), Some(_)) => issues.push(at, "oneOf", ONE_OF),
        (None, None) => {
            for key in ["set", "transition"] {
                issues.push(
                    at,
                    "required",
                    format!("must have required property '{key}'"),
                );
            }
            issues.push(at, "oneOf", ONE_OF);
        }
    }
    if let Some(transition) = members.get("transition") {
        schema::text_issues(&schema::member(at, "transition"), transition, issues);
    }
    if let Some(set) = members.get("set") {
        set_issues(&schema::member(at, "set"), set, issues);
    }
    if let Some(each) = members.get("each") {
        each_issues(&schema::member(at, "each"), each, issues);
    }
    if let Some(link) = members.get("link") {
        pattern_issues(
            &schema::member(at, "link"),
            link,
            LINK_PATTERN,
            None,
            issues,
        );
    }
}

// set_issues lists what a then's set breaks of `{ type: object,
// minProperties: 1, maxProperties: 64, additionalProperties: <a value> }`.
fn set_issues(at: &str, set: &Value, issues: &mut Issues) {
    let Some(members) = set.as_object() else {
        issues.push(at, "type", "must be object");
        return;
    };
    if members.is_empty() {
        issues.push(at, "minProperties", "must NOT have fewer than 1 properties");
    }
    if members.len() > SET_MAX_PROPERTIES {
        issues.push(
            at,
            "maxProperties",
            format!("must NOT have more than {SET_MAX_PROPERTIES} properties"),
        );
    }
    for (field, value) in members {
        set_value_issues(&schema::member(at, field), value, issues);
    }
}

// each_issues lists what a then's each breaks of `{ type: object,
// additionalProperties: false, required: [schema, link], properties: {
// schema, link, unfinished: boolean } }`.
fn each_issues(at: &str, each: &Value, issues: &mut Issues) {
    let Some(members) = each.as_object() else {
        issues.push(at, "type", "must be object");
        return;
    };
    unknown_keys(at, members, &EACH_KEYS, issues);
    for key in ["schema", "link"] {
        if !members.contains_key(key) {
            issues.push(
                at,
                "required",
                format!("must have required property '{key}'"),
            );
        }
    }
    if let Some(link) = members.get("link") {
        pattern_issues(
            &schema::member(at, "link"),
            link,
            LINK_PATTERN,
            None,
            issues,
        );
    }
    if let Some(name) = members.get("schema") {
        pattern_issues(
            &schema::member(at, "schema"),
            name,
            SCHEMA_PATTERN,
            None,
            issues,
        );
    }
    if let Some(unfinished) = members.get("unfinished") {
        if !unfinished.is_boolean() {
            issues.push(schema::member(at, "unfinished"), "type", "must be boolean");
        }
    }
}

// set_value_issues lists what a set's value breaks of its oneOf, as ajv
// reports it: nothing for a string, a number, a boolean, null, `{ field }`,
// `{ next: { by, within } }`, `{ literal }` or `{ key: true }`; else each
// branch's issues and the oneOf's own.
fn set_value_issues(at: &str, value: &Value, issues: &mut Issues) {
    let mut found = Issues::default();
    match value {
        Value::Object(members) => {
            let mut field = Issues::default();
            unknown_keys(at, members, &FIELD_VALUE_KEYS, &mut field);
            match members.get("field") {
                None => field.push(at, "required", "must have required property 'field'"),
                Some(name) => schema::text_issues(&schema::member(at, "field"), name, &mut field),
            }
            let mut next = Issues::default();
            unknown_keys(at, members, &NEXT_VALUE_KEYS, &mut next);
            match members.get("next") {
                None => next.push(at, "required", "must have required property 'next'"),
                Some(value) => next_issues(&schema::member(at, "next"), value, &mut next),
            }
            let mut literal = Issues::default();
            unknown_keys(at, members, &LITERAL_VALUE_KEYS, &mut literal);
            if !members.contains_key("literal") {
                literal.push(at, "required", "must have required property 'literal'");
            }
            let mut key = Issues::default();
            unknown_keys(at, members, &KEY_VALUE_KEYS, &mut key);
            match members.get("key") {
                None => key.push(at, "required", "must have required property 'key'"),
                Some(Value::Bool(true)) => {}
                Some(_) => key.push(
                    schema::member(at, "key"),
                    "const",
                    "must be equal to constant",
                ),
            }
            if field.is_empty() || next.is_empty() || literal.is_empty() || key.is_empty() {
                return;
            }
            found.extend(field);
            found.extend(next);
            found.extend(literal);
            found.extend(key);
        }
        Value::Array(_) => {
            for _ in 0..4 {
                found.push(at, "type", "must be object");
            }
        }
        _ => return,
    }
    found.push(at, "type", format!("must be {SET_LITERAL_TYPES}"));
    found.push(at, "oneOf", "must match exactly one schema in oneOf");
    issues.extend(found);
}

// next_issues lists what a value's next breaks of `{ type: object,
// additionalProperties: false, required: [by, within], properties: { by,
// within } }`, each a non-empty string.
fn next_issues(at: &str, next: &Value, issues: &mut Issues) {
    let Some(members) = next.as_object() else {
        issues.push(at, "type", "must be object");
        return;
    };
    unknown_keys(at, members, &NEXT_KEYS, issues);
    for key in NEXT_KEYS {
        match members.get(key) {
            None => issues.push(
                at,
                "required",
                format!("must have required property '{key}'"),
            ),
            Some(value) => schema::text_issues(&schema::member(at, key), value, issues),
        }
    }
}

fn when_issues(at: &str, when: &Value, issues: &mut Issues) {
    let Some(members) = when.as_object() else {
        issues.push(at, "type", "must be object");
        return;
    };
    unknown_keys(at, members, &WHEN_KEYS, issues);
    if members.len() > 1 {
        issues.push(at, "maxProperties", "must NOT have more than 1 properties");
    }
    if members.is_empty() {
        issues.push(at, "minProperties", "must NOT have fewer than 1 properties");
    }
    for (key, value) in members {
        let here = schema::member(at, key);
        match key.as_str() {
            "allTerminal" => terminal_issues(&here, value, false, issues),
            "anyTerminal" => terminal_issues(&here, value, true, issues),
            "changes" => changes_issues(&here, value, issues),
            "enters" => schema::text_issues(&here, value, issues),
            "holds" => pattern_issues(&here, value, LINK_PATTERN, None, issues),
            "revised" => revised_issues(&here, value, issues),
            _ => {}
        }
    }
}

fn terminal_issues(at: &str, terminal: &Value, outcomes_required: bool, issues: &mut Issues) {
    let Some(members) = terminal.as_object() else {
        issues.push(at, "type", "must be object");
        return;
    };
    unknown_keys(at, members, &TERMINAL_KEYS, issues);
    let required: &[&str] = if outcomes_required {
        &["schema", "link", "outcomes"]
    } else {
        &["schema", "link"]
    };
    for key in required {
        if !members.contains_key(*key) {
            issues.push(
                at,
                "required",
                format!("must have required property '{key}'"),
            );
        }
    }
    if let Some(link) = members.get("link") {
        pattern_issues(
            &schema::member(at, "link"),
            link,
            LINK_PATTERN,
            None,
            issues,
        );
    }
    if let Some(name) = members.get("schema") {
        pattern_issues(
            &schema::member(at, "schema"),
            name,
            SCHEMA_PATTERN,
            None,
            issues,
        );
    }
    if let Some(outcomes) = members.get("outcomes") {
        outcome_list_issues(&schema::member(at, "outcomes"), outcomes, issues);
    }
}

// outcome_list_issues lists what a list of outcomes breaks of `{ type:
// array, minItems: 1, uniqueItems: true, items: { enum: [...] } }`.
fn outcome_list_issues(at: &str, value: &Value, issues: &mut Issues) {
    let Some(items) = value.as_array() else {
        issues.push(at, "type", "must be array");
        return;
    };
    if items.is_empty() {
        issues.push(at, "minItems", "must NOT have fewer than 1 items");
    }
    for (i, item) in items.iter().enumerate() {
        if !item.as_str().is_some_and(|text| OUTCOMES.contains(&text)) {
            issues.push(
                format!("{at}/{i}"),
                "enum",
                format!("must be one of {}", OUTCOMES.map(schema::quoted).join(", ")),
            );
        }
    }
    if let Some((j, i)) = duplicate(items) {
        issues.push(
            at,
            "uniqueItems",
            format!("must NOT have duplicate items (items ## {j} and {i} are identical)"),
        );
    }
}

// duplicate names two equal items of a list as ajv's uniqueItems does: the
// later and the earlier, from the first pair it meets reading from the end.
fn duplicate(items: &[Value]) -> Option<(usize, usize)> {
    for (i, item) in items.iter().enumerate().rev() {
        if let Some(j) = items[i + 1..].iter().position(|later| later == item) {
            return Some((i + 1 + j, i));
        }
    }
    None
}

fn changes_issues(at: &str, changes: &Value, issues: &mut Issues) {
    let Some(members) = changes.as_object() else {
        issues.push(at, "type", "must be object");
        return;
    };
    unknown_keys(at, members, &CHANGES_KEYS, issues);
    match members.get("field") {
        None => issues.push(at, "required", "must have required property 'field'"),
        Some(field) => pattern_issues(
            &schema::member(at, "field"),
            field,
            FIELD_PATTERN,
            Some(FIELD_MAX_LENGTH),
            issues,
        ),
    }
}

fn revised_issues(at: &str, revised: &Value, issues: &mut Issues) {
    let Some(members) = revised.as_object() else {
        issues.push(at, "type", "must be object");
        return;
    };
    unknown_keys(at, members, &REVISED_KEYS, issues);
    match members.get("link") {
        None => issues.push(at, "required", "must have required property 'link'"),
        Some(link) => pattern_issues(
            &schema::member(at, "link"),
            link,
            LINK_PATTERN,
            None,
            issues,
        ),
    }
}

// pattern_issues lists what a value breaks of `{ type: string, pattern }`
// with a maximum length when one is given.
fn pattern_issues(
    at: &str,
    value: &Value,
    pattern: &str,
    max_length: Option<usize>,
    issues: &mut Issues,
) {
    let Some(text) = value.as_str() else {
        issues.push(at, "type", "must be string");
        return;
    };
    if let Some(max) = max_length.filter(|max| schema::length(text) > *max) {
        issues.push(
            at,
            "maxLength",
            format!("must NOT have more than {max} characters"),
        );
    }
    let matches = match pattern {
        LINK_PATTERN => is_link(text),
        SCHEMA_PATTERN => is_schema(text),
        _ => is_field(text),
    };
    if !matches {
        issues.push(at, "pattern", format!("must match pattern \"{pattern}\""));
    }
}

// is_link matches LINK_PATTERN: a lowercase letter, then at most 63
// letters and digits, ASCII alone.
fn is_link(text: &str) -> bool {
    let mut chars = text.chars();
    chars.next().is_some_and(|first| first.is_ascii_lowercase())
        && text.chars().count() <= 64
        && chars.all(|c| c.is_ascii_alphanumeric())
}

// is_schema matches SCHEMA_PATTERN: a letter, then at most 127 letters,
// digits, underscores and hyphens, ASCII alone.
fn is_schema(text: &str) -> bool {
    let mut chars = text.chars();
    chars
        .next()
        .is_some_and(|first| first.is_ascii_alphabetic())
        && text.chars().count() <= 128
        && chars.all(|c| c.is_ascii_alphanumeric() || c == '_' || c == '-')
}

// is_field matches FIELD_PATTERN: dotted names, none of them empty.
fn is_field(text: &str) -> bool {
    !text.is_empty() && text.split('.').all(|part| !part.is_empty())
}

// unknown_keys lists the members a closed object does not take, in the
// schema loader's words.
fn unknown_keys(at: &str, members: &Map<String, Value>, known: &[&str], issues: &mut Issues) {
    for key in members.keys().filter(|key| !known.contains(&key.as_str())) {
        issues.push(
            at,
            "additionalProperties",
            format!("unknown key {}", schema::quoted(key)),
        );
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn the_patterns_match_as_the_schemas_do() {
        for (text, link, name, field) in [
            ("project", true, true, true),
            ("Project", false, true, true),
            ("a-b", false, true, true),
            ("2nd", false, false, true),
            ("", false, false, false),
            ("Workflow.status", false, false, true),
            ("a..b", false, false, false),
            (".a", false, false, false),
        ] {
            assert_eq!(is_link(text), link, "{text}");
            assert_eq!(is_schema(text), name, "{text}");
            assert_eq!(is_field(text), field, "{text}");
        }
        assert!(!is_link(&format!("a{}", "b".repeat(64))));
        assert!(is_link(&format!("a{}", "b".repeat(63))));
    }

    /// The checks of a then written by hand say what the crate's schema
    /// walker says of the declaration's then, issue for issue (#818).
    #[test]
    fn a_thens_checks_are_the_schema_walkers() {
        let file: Value = serde_json::from_str(DECLARATION).expect("the declaration parses");
        let schema = &file["configSchema"]["properties"]["rules"]["items"]["properties"]["then"];
        assert!(schema.is_object());
        let many: Map<String, Value> = (0..65).map(|i| (format!("f{i}"), json!(1))).collect();
        for then in [
            json!(5),
            json!({}),
            json!({"transition": "done"}),
            json!({"set": {"a": 1}}),
            json!({"transition": "done", "set": {"a": null}}),
            json!({"set": {}}),
            json!({"set": [1]}),
            json!({"set": {"a": [1]}}),
            json!({"set": {"a": {}}}),
            json!({"set": {"a": {"field": ""}}}),
            json!({"set": {"a": {"field": "b", "x": 1}}}),
            json!({"set": {"a": {"field": 1}}}),
            json!({"set": {"a": {"next": {"by": "startsAt"}}}}),
            json!({"set": {"a": {"next": {"by": "startsAt", "within": "team"}}}}),
            json!({"set": {"a": {"next": {"by": "", "within": 1, "x": 1}}}}),
            json!({"set": {"a": {"next": 5}}}),
            json!({"set": {"a": {"next": {"by": "b", "within": "c"}, "field": "d"}}}),
            json!({"each": {"schema": "Issue", "link": "cycle", "unfinished": true}, "set": {"a": 1}}),
            json!({"each": {"schema": "2nd", "link": "Cycle", "unfinished": "yes", "x": 1}, "set": {"a": 1}}),
            json!({"each": {}, "transition": "done"}),
            json!({"each": [], "set": {"a": 1}}),
            json!({"link": "Bad", "transition": "", "x": 1}),
            json!({"link": "project", "set": {"a": {"field": "b"}, "b": true, "c": 1.5, "d": "x", "e": null}}),
            json!({"set": many}),
        ] {
            let mut found = Issues::default();
            then_issues("", &then, &mut found);
            assert_eq!(
                found.into_issues(),
                crate::ajv::issues(schema, &then, crate::ajv::Words::Config),
                "{then}"
            );
        }
    }

    #[test]
    fn a_cycle_is_found_from_its_first_state() {
        let moves = |pairs: &[(&str, &str)]| -> Vec<(String, String)> {
            pairs
                .iter()
                .map(|(a, b)| ((*a).to_owned(), (*b).to_owned()))
                .collect()
        };
        assert_eq!(
            cycle(&moves(&[("open", "held"), ("held", "open")])),
            Some(vec![
                "open".to_owned(),
                "held".to_owned(),
                "open".to_owned()
            ])
        );
        assert_eq!(cycle(&moves(&[("a", "b"), ("b", "c")])), None);
    }

    #[test]
    fn values_compare_as_json_with_numbers_by_value() {
        assert!(json_equal(&json!(1), &json!(1.0)));
        assert!(json_equal(&json!({"a": [1, 2]}), &json!({"a": [1.0, 2]})));
        assert!(!json_equal(&json!([1, 2]), &json!([2, 1])));
        assert!(equal(None, None));
        assert!(!equal(None, Some(&Value::Null)));
        assert_eq!(
            duplicate(&[json!("a"), json!("b"), json!("a")]),
            Some((2, 0))
        );
    }
}
