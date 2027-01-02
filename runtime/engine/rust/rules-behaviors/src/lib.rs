//! The behaviors ported onto the pure core (D103): each one a
//! [`superschematic_rules::Behavior`] that reads and writes only logical
//! names, its owned fields and its sub-tables, and does no I/O. A host's
//! core is a [`superschematic_rules::Core`] built with the ones the project
//! composes.
//!
//! Each behavior reads its declaration in place, from the copy `make
//! behaviors` writes into this crate (`declarations`) of the file the
//! compiler registers, so the compiler and the core read one declaration
//! (D103, #587). The core
//! runs no JSON Schema, so a behavior holds its config and its operations'
//! parameters to the declaration's schemas in its own code, in the words
//! the engine gave, which its tests hold to the file.
//!
//! Ported so far: [`Workflow`], in step 1 of D103's order of the work, and
//! [`Timers`] and [`Reactions`], in step 3: Timers' deadlines a table keeps
//! in a sub-table and arms through the core, and both hear their row's
//! writes, whoever makes them, from the table's change queue, Reactions the
//! writes of the rows that point at its row too. Workflow's transitions name
//! who makes them, and a move to the state a row is in may answer as no
//! change, in step 1 of D104's ([`subjects`] is how a field names a
//! subject). Constants, StateRules and [`Approvals`], in step 2 of
//! D104's order of the work, each with its upgrade: fields that move one
//! way, who may change a frozen field, and gates whose sign-offs a change
//! of chosen fields consumes and that pin the version their signer read.
//! [`Lease`] and [`Retries`], in step 2 of D104's order of the work: a
//! table's lease with its fencing token, presented as the command's
//! precondition, its expiry a deadline; and retries that wait between
//! attempts, give up after a while, cap the attempts in a window and count
//! per value of a field.
//! [`Presence`] and [`Budget`], in the same step, each with its upgrade: a
//! heartbeat whose deadline follows the row's state, its miss a deadline
//! that expires the principal's leases through Lease's own expire; and
//! budgets that keep periods, count a rolling window and take the usage a
//! provider reports.
//! [`Seats`] and [`Reconcile`], in step 3 of D104's order of the work, the
//! first behaviors only the core implements: named seats on a row, which a
//! Workflow transition's and a StateRules state's `by` name as
//! `seat:<name>`; and the state a row's provider last reported, which moves
//! its Workflow there along the transitions it allows.
//! [`Schedules`], the rest of step 3 for now: named schedules on a row,
//! each a run after a delay, at an interval or on a cron line in a time
//! zone, its next run a deadline whose fire emits the event `run`, which the
//! table's event queue carries to the project's handler, and whose outcome
//! a report records and tries again; [`calendar`] reads its cron lines and
//! time zones, on jiff and the IANA database it bundles alone.
//! [`Pool`], the last of step 3: a table's rows the members of a pool, each
//! open, near its limit or out until a time, among which `pick`, an
//! operation of the table as a whole run as a command without a row,
//! chooses one; an out member opens only through a check with room made
//! after its time, rechecked through the event `recheck` the project's
//! handler answers; and a member whose Budget has no room counts as out,
//! read through [`capacity`], the first contract between behaviors, which a
//! declaration names and the core resolves by declarations. Lease's
//! `expireHolder` runs as a command without a row too.
//! [`Rollups`] and [`Dependencies`], the first of step 4's waves of D103
//! after D104's: values derived from the rows that point at a row through a
//! relation, the rows a `HasMany` lists, whose `all` or `any` may gate a
//! transition; and blockers between rows that hold up a table's Workflow,
//! kept in a sub-table of the dependent's. Both compute at a read through
//! reads of other rows ([`superschematic_rules::Action::Read`]): Rollups'
//! values and Dependencies' blocked.
//! [`Numbering`] and [`Revisions`], the next wave of D103's step 4: a
//! number per row printed by a format and counted per scope in a table
//! the use keeps for the table as a whole; and the history of a row's own
//! fields with a review step whose approval writes them through an
//! update's rules.
//! [`Comments`], the wave after: a conversation on each row, its messages,
//! edits and reactions sub-tables of the row, every write of it beside the
//! row (D77's primitive 1,
//! [`superschematic_rules::OperationDecl::beside`]), so it moves no
//! version of the row and asks no other behavior's guard.
//! [`Derived`] and [`Provenance`], the wave after it (D73): own fields a
//! model outside the core fills, pulled and settled by a deriver through
//! operations of the table as a whole and written through an update the
//! core attributes ([`superschematic_rules::Cx::update_attributed`]); and
//! who set each own field last and through what, with a review a Workflow
//! state may require.
//! [`Stock`], [`Holds`], [`Calendar`] and [`Payments`], the last wave of
//! step 4 (D70): units a supply counts and time it opens, which a claim
//! holds, commits, releases and returns as its Workflow moves, and what a
//! row owes and the payments and refunds that settle it. Stock and
//! Calendar meet Holds through [`supply`], the second contract, the first
//! an operation answers: Holds asks each supply `checkHold` through its
//! answer hook and calls its `holdFor`, `commitFor`, `releaseFor` and
//! `returnFor` on the supply's row, each write taking the supply row's
//! lock ([`supply::lock_key`]). [`currency`] holds a config's ISO 4217
//! code to the table superscalar's `Finance.Currency` keeps.
//! [`Blueprint`], the one behavior D149 ports though it holds no state once
//! its rows exist: a template of steps whose rows a create makes in another
//! table, each through that table's own create in the command's change set
//! ([`superschematic_rules::Cx::create_row`]), blocked after its steps
//! through the child table's Dependencies.
//! [`Aliased`], D147's: a name on each row with the names it was also
//! known by, unique across the table's names and aliases together, kept in
//! a shared table keyed by the name's normalized form, which a create gives
//! the behavior (the declaration's `fromCreate`) and a removed alias or a
//! delete frees ([`superschematic_rules::Cx::delete_shared`]).
//! [`Declarative`], D103's step 5: a behavior with no Rust of its own,
//! whose declaration file states its rules in a fixed vocabulary this
//! crate interprets (conditions in the ORM's filter grammar with the
//! caller as an operand, Constants' and StateRules' field rules, guards,
//! an operation's effects, reactions and fields derived from a sub-table),
//! one value per file a host hands its core ([`core_declaring`]).
//! Constants and StateRules are two (step 5's question, D104): the core
//! runs each from its registered declaration, whose `rules` hand the
//! vocabulary's field rules ([`Constants`], [`StateRules`]) the use's
//! config.
//! [`Ordered`] (#1316): a table's rows in an order a person sets, each
//! row's position an order key on a field, with a key between any two.
//!
//! [`Tree`] (#1360): a table's rows as a tree by a relation of the table to
//! itself, with no cycle, a delete that takes the rows below along, a
//! restore that brings them back and a purge.
//!
//! [`Formulas`] (#1312, #1313): own fields a host's function computes from
//! other own fields of the row, each stale while the hash of its function
//! and inputs differs from the one it was settled under, kept in dependency
//! order and settled a row at a time.
//! The engine's behaviors, which these replace, went with the engine
//! (D103, #587).
//!
//! A host builds its core with [`core`], as it passed the engine's
//! `behaviors::core()`, and adds its own behaviors:
//!
//! ```
//! use serde_json::json;
//! use superschematic_rules::{Action, Caller, Command, Outcome, Step, TypeSpec, UseSpec};
//!
//! let core = superschematic_rules_behaviors::core();
//! let order = TypeSpec::new("Order").with(UseSpec::on_type(
//!     "Workflow",
//!     json!({
//!         "states": ["draft", "open"],
//!         "transitions": [{ "from": "draft", "to": "open" }]
//!     }),
//! ));
//! let define = Command::new(Caller::new("alice", ["schemas"]), 1_000_000, Action::Define);
//! let step = core.run(&order, &define, &Default::default());
//! assert!(matches!(step, Step::Done(Outcome::Changed(_))));
//! ```

mod ajv;
pub mod aliased;
pub mod approvals;
mod asked;
pub mod blueprint;
pub mod budget;
pub mod calendar;
pub mod capacity;
pub mod checklist;
pub mod collaborative;
pub mod comments;
mod computed;
pub mod constants;
pub mod currency;
pub mod declarative;
#[cfg(all(feature = "jit", not(target_arch = "wasm32")))]
mod declarative_jit;
mod declared;
pub use declared::declaration as declaration_from_json;
pub mod dependencies;
pub mod derived;
pub mod document;
pub mod effective_dates;
pub mod evidence;
pub mod external_action;
mod flow;
pub mod formulas;
pub mod holds;
pub mod lease;
mod linked;
pub mod moderation;
mod moves;
pub mod numbering;
pub mod order_keys;
pub mod ordered;
mod overrides;
mod paging;
pub mod payments;
mod periods;
pub mod pool;
pub mod presence;
pub mod provenance;
pub mod reactions;
pub mod reconcile;
pub mod recurrence;
pub mod retries;
pub mod revisions;
mod richtext;
pub mod rollups;
pub mod schedules;
mod schema;
pub mod seats;
pub mod service_clock;
pub mod staterules;
pub mod stock;
pub mod subjects;
pub mod supply;
pub mod timers;
pub mod tree;
mod values;
pub mod waitlist;
pub mod workflow;

pub use aliased::{Aliased, AliasedConfig, Normalize};
pub use approvals::{Approvals, ApprovalsConfig, ApprovalsGate};
pub use blueprint::{Blueprint, BlueprintConfig, BlueprintStep, BlueprintWhen};
pub use budget::{Budget, BudgetConfig, BudgetMeter, BudgetReset, BudgetScope, INTEGER_SEGMENTS};
pub use calendar::{Calendar, CalendarConfig};
pub use checklist::{Checklist, ChecklistConfig};
pub use collaborative::{Collaborative, CollaborativeConfig, CollaborativeHistoryConfig};
pub use comments::{Comments, CommentsConfig};
pub use constants::{
    Constants, ConstantsConfig, ConstantsOneWay, OneWayDirection, OneWayKind, ONE_WAY_BOOLEANS,
    ONE_WAY_NUMBERS,
};
pub use declarative::{is_declarative, Declarative, DeclarativeConfig};
pub use dependencies::{BlockerRecord, Dependencies, DependenciesConfig};
pub use derived::{Derived, DerivedConfig, DerivedField, DerivedInput};
pub use effective_dates::{EffectiveDates, EffectiveDatesConfig};
pub use evidence::{Evidence, EvidenceConfig};
pub use external_action::{ExternalAction, ExternalActionConfig};
pub use formulas::{FormulaField, Formulas, FormulasConfig};
pub use holds::{Holds, HoldsConfig};
pub use lease::{Lease, LeaseConfig, HOLD_TYPES};
pub use moderation::{Moderation, ModerationConfig};
pub use moves::StatusMove;
pub use numbering::{Numbering, NumberingConfig};
pub use ordered::{Ordered, OrderedConfig};
pub use payments::{Payments, PaymentsConfig};
pub use pool::{Pool, PoolConfig};
pub use presence::{Presence, PresenceConfig};
pub use provenance::{Provenance, ProvenanceConfig, ProvenanceReview};
pub use reactions::{
    Reactions, ReactionsChanges, ReactionsConfig, ReactionsEffect, ReactionsField, ReactionsRule,
    ReactionsSet, ReactionsTerminal, ReactionsThen, ReactionsValue, ReactionsWhen,
};
pub use reconcile::{Reconcile, ReconcileConfig};
pub use recurrence::{Recurrence, RecurrenceConfig};
pub use retries::{
    Retries, RetriesConfig, RetriesKeepBest, RetriesWindow, RetryBackoff, RetryClass, LIMITS_TYPES,
};
pub use revisions::{Revisions, RevisionsConfig, RevisionsReview};
pub use rollups::{RollupFunction, RollupSpec, Rollups, RollupsConfig, MAX_ROLLUP_READ};
pub use schedules::{Schedules, SchedulesConfig, SchedulesKind, SchedulesRetry};
pub use seats::{SeatRef, Seats, SeatsConfig, SeatsOnFull, SeatsSeat};
pub use service_clock::{ServiceClock, ServiceClockConfig};
pub use staterules::{StateRule, StateRules, StateRulesConfig};
pub use stock::{Stock, StockConfig};
pub use timers::{
    deadlines_field, parse_date_time, Timers, TimersConfig, TimersDeadline, TimersStart,
    TimersThen, TimersUntil,
};
pub use tree::{Tree, TreeConfig};
pub use waitlist::{Waitlist, WaitlistConfig};
pub use workflow::{
    entered_at_of, is_terminal_state, state_outcome, status_of, Workflow, WorkflowConfig,
    WorkflowOutcome, WorkflowRepeat, WorkflowTransition,
};

use superschematic_rules::Core;

/// The behaviors [`core`] registers, in its order: the engine's order
/// (`behaviors::NAMES`) of the ones ported so far, then the ones only the
/// core implements (D104), then those D103's step 4 ports in its later
/// waves, in the order they were ported.
pub const NAMES: [&str; 39] = [
    workflow::NAME,
    reactions::NAME,
    constants::NAME,
    staterules::NAME,
    approvals::NAME,
    timers::NAME,
    lease::NAME,
    presence::NAME,
    budget::NAME,
    retries::NAME,
    seats::NAME,
    reconcile::NAME,
    schedules::NAME,
    pool::NAME,
    rollups::NAME,
    dependencies::NAME,
    numbering::NAME,
    revisions::NAME,
    comments::NAME,
    derived::NAME,
    provenance::NAME,
    stock::NAME,
    holds::NAME,
    calendar::behavior::NAME,
    payments::NAME,
    recurrence::behavior::NAME,
    blueprint::NAME,
    aliased::NAME,
    moderation::NAME,
    collaborative::NAME,
    service_clock::NAME,
    checklist::NAME,
    evidence::NAME,
    waitlist::NAME,
    effective_dates::NAME,
    external_action::NAME,
    formulas::NAME,
    ordered::NAME,
    tree::NAME,
];

/// The declaration file of each behavior [`core`] registers, in its order:
/// the text the compiler registers and each behavior reads in place, which
/// a binding hands its host whole (D103), each field's column type, the
/// value field, the sub-tables, whether it arms deadlines and whether it
/// hears its row's writes with the rest.
pub const DECLARATIONS: [&str; 39] = [
    workflow::DECLARATION,
    reactions::DECLARATION,
    constants::DECLARATION,
    staterules::DECLARATION,
    approvals::DECLARATION,
    timers::DECLARATION,
    lease::DECLARATION,
    presence::DECLARATION,
    budget::DECLARATION,
    retries::DECLARATION,
    seats::DECLARATION,
    reconcile::DECLARATION,
    schedules::DECLARATION,
    pool::DECLARATION,
    rollups::DECLARATION,
    dependencies::DECLARATION,
    numbering::DECLARATION,
    revisions::DECLARATION,
    comments::DECLARATION,
    derived::DECLARATION,
    provenance::DECLARATION,
    stock::DECLARATION,
    holds::DECLARATION,
    calendar::behavior::DECLARATION,
    payments::DECLARATION,
    recurrence::behavior::DECLARATION,
    blueprint::DECLARATION,
    aliased::DECLARATION,
    moderation::DECLARATION,
    collaborative::DECLARATION,
    service_clock::DECLARATION,
    checklist::DECLARATION,
    evidence::DECLARATION,
    waitlist::DECLARATION,
    effective_dates::DECLARATION,
    external_action::DECLARATION,
    formulas::DECLARATION,
    ordered::DECLARATION,
    tree::DECLARATION,
];

/// The contracts between behaviors the core defines (D104), each a name a
/// declaration's `contracts` may give: what one behavior asks of the uses
/// that implement it, resolved by their declarations.
pub const CONTRACTS: [&str; 2] = [capacity::NAME, supply::NAME];

/// A core with every behavior ported so far, in the engine's order, and
/// the default permission matcher: what a host runs, extended with its own
/// behaviors (`.with(..)`) and a deployment's matcher (`.with_matcher(..)`).
pub fn core() -> Core {
    Core::new()
        .with(Workflow)
        .with(Reactions)
        .with(registered(constants::DECLARATION))
        .with(registered(staterules::DECLARATION))
        .with(Approvals)
        .with(Timers)
        .with(Lease)
        .with(Presence)
        .with(Budget)
        .with(Retries)
        .with(Seats)
        .with(Reconcile)
        .with(Schedules)
        .with(Pool)
        .with(Rollups)
        .with(Dependencies)
        .with(Numbering)
        .with(Revisions)
        .with(Comments)
        .with(Derived)
        .with(Provenance)
        .with(Stock)
        .with(Holds)
        .with(Calendar)
        .with(Payments)
        .with(Recurrence)
        .with(Blueprint)
        .with(Aliased)
        .with(Moderation)
        .with(Collaborative)
        .with(ServiceClock)
        .with(Checklist)
        .with(Evidence)
        .with(Waitlist)
        .with(EffectiveDates)
        .with(ExternalAction)
        .with(Formulas)
        .with(Ordered)
        .with(Tree)
}

#[cfg(all(
    target_arch = "wasm32",
    not(target_os = "emscripten"),
    not(target_os = "wasi")
))]
fn pure_wasm_getrandom(dest: &mut [u8]) -> Result<(), getrandom::Error> {
    static COUNTER: std::sync::atomic::AtomicU64 = std::sync::atomic::AtomicU64::new(1);
    let mut offset = 0;
    while offset < dest.len() {
        let bytes = COUNTER
            .fetch_add(1, std::sync::atomic::Ordering::Relaxed)
            .to_le_bytes();
        let take = (dest.len() - offset).min(bytes.len());
        dest[offset..offset + take].copy_from_slice(&bytes[..take]);
        offset += take;
    }
    Ok(())
}

#[cfg(all(
    target_arch = "wasm32",
    not(target_os = "emscripten"),
    not(target_os = "wasi")
))]
getrandom::register_custom_getrandom!(pure_wasm_getrandom);

// registered is a behavior of the core whose registered declaration states
// its rules (D103's step 5): Constants and StateRules, which the core runs
// as declarations, their rules the vocabulary's field rules. A file that
// does not read is a defect of this crate, which its tests catch.
fn registered(text: &str) -> Declarative {
    Declarative::from_text(text).unwrap_or_else(|reason| panic!("a core declaration: {reason}"))
}

/// The declarative behaviors (D103's step 5) of declaration files a host
/// hands the core, each parsed and its rules checked
/// ([`Declarative::from_document`]), in order. A file the vocabulary does
/// not read, one that names a behavior [`core`] registers, and two files
/// of one name that differ are refused with the reason; a file given twice
/// is one behavior.
pub fn declaratives(documents: &[serde_json::Value]) -> Result<Vec<Declarative>, String> {
    let mut out: Vec<Declarative> = Vec::new();
    for document in documents {
        let declared = Declarative::from_document(document)?;
        if NAMES.contains(&declared.name()) {
            return Err(format!(
                "behavior {}: the core implements it, and a declaration cannot replace it",
                declared.name()
            ));
        }
        match out.iter().find(|known| known.name() == declared.name()) {
            Some(known) if known.document() == declared.document() => continue,
            Some(_) => {
                return Err(format!(
                    "behavior {}: two declarations of it differ",
                    declared.name()
                ))
            }
            None => out.push(declared),
        }
    }
    Ok(out)
}

/// [`core`] with the declarative behaviors of declaration files a host
/// hands it ([`declaratives`]), after the core's own, in order: what a
/// host runs a project whose behaviors include declared ones on.
pub fn core_declaring(documents: &[serde_json::Value]) -> Result<Core, String> {
    let mut core = core();
    for declared in declaratives(documents)? {
        core.push(declared);
    }
    Ok(core)
}

#[cfg(test)]
mod tests {
    use super::*;

    /// core() registers what NAMES lists, in its order.
    #[test]
    fn core_registers_every_name_in_order() {
        assert_eq!(core().names(), NAMES);
    }

    /// DECLARATIONS holds each registered behavior's file, in NAMES' order.
    #[test]
    fn declarations_are_the_registered_behaviors_files() {
        let named: Vec<String> = DECLARATIONS
            .iter()
            .map(|text| {
                let file: serde_json::Value = serde_json::from_str(text).expect("a file parses");
                file["name"].as_str().unwrap_or_default().to_owned()
            })
            .collect();
        assert_eq!(named, NAMES);
    }

    /// Every contract a declaration names is one the core defines, and each
    /// behavior that implements one answers each of its queries.
    #[test]
    fn every_declarations_contracts_are_the_cores() {
        let core = core();
        let mut implementers = Vec::new();
        let mut suppliers = Vec::new();
        let mut askers = Vec::new();
        for name in NAMES {
            let declaration = core.declaration(name).expect("registered");
            for contract in declaration.contracts.iter().chain(&declaration.asks) {
                assert!(
                    CONTRACTS.contains(&contract.as_str()),
                    "{name} names contract {contract}"
                );
            }
            if declaration.implements(capacity::NAME) {
                implementers.push(name);
            }
            if declaration.implements(supply::NAME) {
                suppliers.push(name);
                // A supply serves the contract's writes as operations of
                // its rows and checkHold as one that only reads.
                for operation in [supply::HOLD_FOR, supply::COMMIT_FOR, supply::RELEASE_FOR] {
                    assert!(
                        declaration
                            .find_operation(operation)
                            .is_some_and(|declared| declared.writes),
                        "{name} serves {operation}"
                    );
                }
                assert!(declaration
                    .find_operation(supply::CHECK_HOLD)
                    .is_some_and(|declared| !declared.writes));
            }
            if declaration.asks_contract(supply::NAME) {
                askers.push(name);
            }
        }
        assert_eq!(implementers, [budget::NAME]);
        assert_eq!(suppliers, [stock::NAME, calendar::behavior::NAME]);
        assert_eq!(askers, [holds::NAME]);
        let config = BudgetConfig::default();
        let params = serde_json::json!({});
        let query =
            superschematic_rules::ContractQuery::new(capacity::NAME, capacity::HAS_ROOM, &params);
        use superschematic_rules::Behavior;
        assert_eq!(
            Budget.answer(
                &config,
                &query,
                &superschematic_rules::Row::default(),
                &Default::default(),
                0
            ),
            Some(serde_json::json!({"room": true}))
        );
    }
}
