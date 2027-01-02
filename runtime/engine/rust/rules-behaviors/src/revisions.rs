//! Revisions, the history of a row's own fields with an optional review
//! step (D16), ported from the engine's `revisions.rs` with its rules and
//! words. A create records revision 1, and every change of the own fields
//! the next, in the change's own command: an update, and an operation that
//! writes them with [`Cx::update`], an approval among them. A revision
//! holds the own fields as the change left them, never a behavior's field.
//! `listRevisions` reads them a page at a time, oldest or newest first, and
//! `getRevision` one by its number; neither writes. Each reads the rows it
//! answers and no more, and a change reads the latest revision alone, by its
//! key, so a long history costs a write nothing.
//!
//! With `fold: { quietMinutes }` a change goes into the latest revision, in
//! place of a new one, while less than that went by since the last change to
//! it and less than an hour since its first (#1360): its `data` becomes the
//! row's own fields, its `updatedAt` the time, and its `editors` gains the
//! caller. The number stays. So a page typed in for ten minutes keeps one
//! revision and not one a pause. A revision folds no more once it is closed:
//! named, the base of a proposal, the one an approval names, or made by an
//! approval or a restore, so what a person named, reviewed or put back is
//! what stays. Without `fold` a revision's data never changes.
//!
//! `nameRevision` gives a revision a name or takes it away, which leaves it
//! closed. `restoreRevision` puts back the own fields a revision holds, with
//! [`Cx::update`], so an update's validation and every guard run, and the
//! hooks of the table's other behaviors hear it (Collaborative edits its
//! draft by the difference). It records a revision of its own with the number
//! it came from. The fields a host marks [`FieldSpec::unrestored`] stay: who
//! may read the row and where it sits are changed by sharing and by a move,
//! under their own rules, and one of them asked for by name is refused
//! (`not_restorable`).
//!
//! With `keep: { days }` a revision with no name is deleted so long after the
//! next one replaced it, by the deadline `expire`. Its own age would not do: a
//! page nobody touched for a year and then edits would lose the text it had
//! until that edit. When a revision was replaced is the `createdAt` of the
//! next number. When keep has deleted that one too, this one's days are over
//! with it, for it was replaced earlier, and its own last change stands in.
//! There is one deadline a row, armed at the end of its oldest revision with
//! no name when a revision is recorded, a name is taken away or the row is
//! restored from a soft delete, which cleared it. The latest revision stays,
//! and so does one a proposal of the row has as its `base` or its `revision`,
//! or cites. A run deletes [`EXPIRES_MOST`] at most and arms itself again.
//!
//! With `review: { permission }` in its config, a change can go through a
//! reviewer. `propose` keeps a JSON merge patch of the own fields as a
//! pending proposal, after holding it to an update's validation
//! ([`Cx::validate_update`]) and to changing the row; nothing else changes.
//! `approve` applies a pending proposal's patch with [`Cx::update`], so an
//! update's validation and every use's guard run, and records the revision
//! it makes with the proposal's number; `reject` settles it with an
//! optional reason. approve and reject need the review permission, which
//! the guard asks the deployment's matcher about; who may propose is the
//! host's access policy's call. `listProposals` is read-only. A patch
//! applies to the row as it is at approval, not as it was proposed: `base`
//! records the revision it was made against, so a reviewer sees the row
//! moved since. Without review the four refuse (`no_review`), and approve
//! and reject refuse a proposal that is not pending (`not_pending`). With
//! review, `pendingProposals`, computed at a read, counts the proposals
//! still pending; without it the field is absent.
//!
//! A proposal may cite evidence: rows, each at one of its revisions or at
//! none, which propose checks as the run reads them (the type exists, so
//! does the row, and a cited revision is one the row, whose type composes
//! Revisions, has) and keeps as given. Evidence is no reference: a later
//! change or delete of a row cited leaves the proposal as it was proposed. A
//! revision of another row that its next change may still fold into is
//! refused (`revision_open`): what was cited would change under the reviewer,
//! and a use writes another row only through an operation its caller may call,
//! which none here is for one who may only read that row.
//! Whether the proposer may read a type it cites is the host's access
//! policy's, which the core does not hold.
//!
//! A field the host marks [`superschematic_rules::FieldSpec::secret`] is in no
//! answer. A revision keeps its value, so a restore puts it back, and a
//! proposal the one it would write, so an approval writes it; `data` and
//! `patch` are answered without it, and a proposal names the secret fields it
//! changes in `secrets`, so that its reviewer knows of them.
//!
//! The state is the use's: the owned field `revision`, the latest number,
//! absent before the first; and two sub-tables of the row, `revisions` and
//! `proposals`, each keyed by its number in ten digits, zero-padded, so the
//! key's order is theirs. Numbers are per row, 1, 2, 3, .... A delete of
//! the row deletes both, as the host deletes every sub-table row of a
//! deleted row.
//!
//! Revisions is held to D103's test of a behavior. Its review step passes
//! it: proposals are state of its own, and its rules say how that state
//! changes (a proposal is pending until a reviewer who holds the
//! permission approves it, which applies it through every rule an update
//! meets, or rejects it, and a settled one stays settled), and review
//! recurs (a document's, a policy's, a price list's). Its revision log
//! alone is a storage shape: a snapshot of the own fields after each
//! change, with who and when, is what `@versioned`'s history table keeps
//! (on Postgres), and listing it is a query. The core keeps the log here
//! because an approval records the revision it made and a proposal its
//! base, and the build's `@versioned` is not on SQLite or D1; the fold the
//! port's report recommends is Revisions' review over `@versioned`'s
//! history where both exist.
//!
//! configChange: review, fold and keep may be added, removed or changed. A
//! row of a table that gains keep deletes its first revisions after the next
//! one it records, which arms the deadline. Revisions can be added to a table
//! that has rows: each one's history starts at its next change. It cannot be
//! removed from one: the revisions and proposals its rows have would stay
//! behind with nothing to delete them.

use std::collections::{BTreeMap, BTreeSet};

use serde_json::{Map, Value};
use superschematic_rules::{
    diff_patch, merge_patch, Answer, Behavior, Change, Condition, ConfigCx, ConfigError,
    ConfigTarget, Cx, Declaration, FieldSpec, GuardRequest, Hook, ReadRequest, Refusal, Row,
    SchemaIssue, Stop, SubRow, SubRowsPage, UseSpec, Veto, View,
};

use crate::asked::Asked;
use crate::declared;
use crate::paging::{
    page, page_in, page_request, page_request_in, Page, PageRequest, NEWEST_FIRST, OLDEST_FIRST,
};
use crate::schema::{self, Issues};
use crate::values;

/// The behavior's name, as its declaration has it.
pub const NAME: &str = "Revisions";

/// Revisions' declaration, read in place: the copy `make behaviors` writes of
/// the one the compiler registers.
pub const DECLARATION: &str = include_str!("../declarations/Revisions.behavior.json");

/// The owned field that holds the row's latest revision.
pub const REVISION: &str = "revision";
/// The computed field that counts the pending proposals.
pub const PENDING_PROPOSALS: &str = "pendingProposals";
/// The sub-table of the row's revisions.
pub const REVISIONS: &str = "revisions";
/// The sub-table of the row's proposals.
pub const PROPOSALS: &str = "proposals";

const LIST_REVISIONS: &str = "listRevisions";
const GET_REVISION: &str = "getRevision";
const NAME_REVISION: &str = "nameRevision";
const RESTORE_REVISION: &str = "restoreRevision";
/// The operation that proposes a patch for review.
pub const PROPOSE: &str = "propose";
const APPROVE: &str = "approve";
const REJECT: &str = "reject";
const LIST_PROPOSALS: &str = "listProposals";

/// The operations of the review step.
const REVIEW_OPERATIONS: [&str; 4] = [PROPOSE, APPROVE, REJECT, LIST_PROPOSALS];

/// The states a proposal is in.
const STATES: [&str; 3] = ["pending", "approved", "rejected"];

// The paramsSchema's bounds.
const MAX_LIMIT: i64 = 500;
const MAX_TEXT: usize = 10_000;
const MAX_EVIDENCE: usize = 64;
const NUMBER_WIDTH: usize = 10;
const MAX_NAME: usize = 200;
const MAX_FIELDS: usize = 500;
const MAX_FIELD_NAME: usize = 128;

const MINUTE_MS: i64 = 60_000;
const DAY_MS: i64 = 86_400_000;
/// How long after its first change a revision takes one more: an hour, so
/// that a page written in all day keeps the day's steps.
const FOLDS_FOR_MS: i64 = 60 * MINUTE_MS;

/// The deadline that deletes the revisions whose days are over.
const EXPIRE: &str = "expire";
/// How many revisions one run of the deadline deletes.
pub const EXPIRES_MOST: usize = 200;

/// The behavior whose fields a restore puts back when it names none.
const COLLABORATIVE: &str = "Collaborative";

/// The review step of a Revisions config.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct RevisionsReview {
    /// The permission a caller needs to approve or reject a proposal.
    pub permission: String,
}

/// Revisions' config.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct RevisionsConfig {
    /// Turns on the review step: propose, approve, reject and
    /// listProposals.
    pub review: Option<RevisionsReview>,
    /// `fold.quietMinutes`: how many minutes without a change end a
    /// revision; `None` for a revision a change.
    pub quiet_minutes: Option<i64>,
    /// `keep.days`: how many days a revision with no name stays; `None` for
    /// one that stays.
    pub keep_days: Option<i64>,
    /// The type's own fields that are secret, whose values a revision keeps
    /// and no operation answers.
    pub secrets: Vec<String>,
}

impl RevisionsConfig {
    /// Reads a config held to the declaration's configSchema, in its words.
    pub fn parse(raw: &Value) -> Result<RevisionsConfig, ConfigError> {
        let issues = config_issues(raw);
        if !issues.is_empty() {
            return Err(ConfigError::Schema(issues.into_issues()));
        }
        let review = raw
            .get("review")
            .and_then(|review| review.get("permission"))
            .and_then(Value::as_str)
            .map(|permission| RevisionsReview {
                permission: permission.to_owned(),
            });
        let number = |of: &str, member: &str| raw.get(of)?.get(member).and_then(whole);
        Ok(RevisionsConfig {
            review,
            quiet_minutes: number("fold", "quietMinutes"),
            keep_days: number("keep", "days"),
            secrets: Vec::new(),
        })
    }

    // shown is what a caller is answered of own fields a revision or a
    // proposal holds: every one that is not secret.
    fn shown(&self, held: &Value) -> Value {
        match held {
            Value::Object(held) => held
                .iter()
                .filter(|(name, _)| !self.secrets.contains(name))
                .map(|(name, value)| (name.clone(), value.clone()))
                .collect(),
            _ => held.clone(),
        }
    }
}

/// Revisions: the history of a row's own fields, with an optional review
/// step.
#[derive(Clone, Copy, Debug, Default)]
pub struct Revisions;

impl Behavior for Revisions {
    type Config = RevisionsConfig;

    // The declaration file names the owned field revision, the computed
    // pendingProposals and the sub-tables revisions and proposals.
    fn declaration(&self) -> Declaration {
        declared::declaration(DECLARATION)
    }

    fn parse_config(
        &self,
        raw: &Value,
        target: &ConfigTarget<'_>,
    ) -> Result<RevisionsConfig, ConfigError> {
        let secrets = target
            .fields()
            .iter()
            .filter(|field| field.secret)
            .map(|field| field.name.clone())
            .collect();
        Ok(RevisionsConfig {
            secrets,
            ..RevisionsConfig::parse(raw)?
        })
    }

    // See the module's header: removed from a table with rows, its history
    // would stay behind.
    fn config_change(
        &self,
        cx: &ConfigCx<'_>,
        before: Option<&RevisionsConfig>,
        after: Option<&RevisionsConfig>,
    ) -> Hook<Option<String>> {
        if before.is_none() || after.is_some() || !cx.has_rows()? {
            return Ok(None);
        }
        Ok(Some(
            "the revisions and proposals its instances have would stay behind with nothing to delete them"
                .to_owned(),
        ))
    }

    fn check_params(
        &self,
        _config: &RevisionsConfig,
        operation: &str,
        params: &Value,
    ) -> Vec<SchemaIssue> {
        params_issues(operation, params).into_issues()
    }

    // The review step's operations need review in the config, and approve
    // and reject the review permission, whoever calls them.
    fn guard(
        &self,
        view: &View<'_, RevisionsConfig>,
        request: &GuardRequest<'_>,
    ) -> Hook<Option<Veto>> {
        let GuardRequest::Operation {
            use_id, operation, ..
        } = request
        else {
            return Ok(None);
        };
        if *use_id != view.use_id() || !REVIEW_OPERATIONS.contains(operation) {
            return Ok(None);
        }
        let Some(review) = &view.config().review else {
            return Ok(Some(
                Veto::new(format!(
                    "{} has no review step: its Revisions config sets no review",
                    view.type_name()
                ))
                .with_code("no_review"),
            ));
        };
        if matches!(*operation, APPROVE | REJECT) && !view.can(&review.permission)? {
            return Err(view.forbidden(format!(
                "{} may not {operation} a proposal on {}: it needs permission {}",
                view.caller().subject,
                row(view),
                review.permission
            )));
        }
        Ok(None)
    }

    fn operation(&self, cx: &Cx<'_, RevisionsConfig>, name: &str, params: &Value) -> Hook<Value> {
        match name {
            LIST_REVISIONS => list_revisions(cx, params),
            GET_REVISION => get_revision(cx, params),
            NAME_REVISION => name_revision(cx, params),
            RESTORE_REVISION => restore_revision(cx, params),
            PROPOSE => propose(cx, params),
            APPROVE => approve(cx, params),
            REJECT => reject(cx, params),
            LIST_PROPOSALS => list_proposals(cx, params),
            _ => Err(cx.defect(format!("{name} is not an operation of Revisions"))),
        }
    }

    // A create records revision 1, and each change of the own fields the
    // next, or with fold goes into the latest: an update that changed them,
    // and an operation that wrote them with update(), unless the operation
    // recorded the revision itself (an approval, by its proposal, and a
    // restore of a revision). A change of nothing records none, so the
    // restore of a deleted row records one for its patch alone (#1360).
    fn after_change(&self, cx: &Cx<'_, RevisionsConfig>, change: &Change<'_>) -> Hook<()> {
        match change {
            Change::Create => {
                record(cx, Made::default())?;
            }
            Change::Update { before, .. } => {
                if cx.own() != **before {
                    keep_change(cx)?;
                }
            }
            Change::Restore { before } => {
                if cx.own() != **before {
                    keep_change(cx)?;
                }
                // The delete cleared the row's deadline.
                arm_expiry(cx, None)?;
            }
            Change::Operation {
                before: Some(before),
                ..
            } => {
                let own = cx.own();
                if own == **before {
                    return Ok(());
                }
                let recorded = revision_row(cx, latest(cx), true)?.is_some_and(|latest| {
                    values::equal(latest.value(DATA), Some(&Value::Object(own.clone())))
                });
                if !recorded {
                    keep_change(cx)?;
                }
            }
            _ => {}
        }
        Ok(())
    }

    fn deadline(&self, cx: &Cx<'_, RevisionsConfig>, name: &str, _payload: &Value) -> Hook<()> {
        if name == EXPIRE {
            expire(cx)?;
        }
        Ok(())
    }

    // pendingProposals counts the proposals still pending, with review in
    // the config; without it the field is absent, as there are none to
    // count.
    fn read_fields(
        &self,
        config: &RevisionsConfig,
        _row: &Row,
        tables: &BTreeMap<String, Vec<SubRow>>,
    ) -> Map<String, Value> {
        let mut fields = Map::new();
        if config.review.is_some() {
            let pending = tables.get(PROPOSALS).map_or(0, |rows| {
                rows.iter()
                    .filter(|row| row.value("state").and_then(Value::as_str) == Some("pending"))
                    .count()
            });
            fields.insert(PENDING_PROPOSALS.into(), Value::from(pending));
        }
        fields
    }
}

// latest is the row's latest revision number, 0 before its first.
fn latest(view: &View<'_, RevisionsConfig>) -> i64 {
    view.get(REVISION)
        .and_then(|revision| whole(&revision))
        .unwrap_or(0)
}

// The member of a revision that holds the own fields.
const DATA: &str = "data";

// numbered is the condition that a row of a sub-table is the one of a
// number: its key, which every store finds by its index.
fn numbered(key_field: &str, number: i64) -> SubRowsPage {
    SubRowsPage {
        limit: Some(1),
        ..SubRowsPage::new()
    }
    .meeting(Condition::new().test(key_field, "eq", Value::from(key_of(number))))
}

// unnamed is the condition that a revision has no name.
fn unnamed() -> Condition {
    Condition::new().test("name", "isNull", Value::Bool(true))
}

// revision_row reads one revision by its number, with the own fields it
// holds or without; none for a number the row has no revision of.
fn revision_row(view: &View<'_, RevisionsConfig>, number: i64, data: bool) -> Hook<Option<SubRow>> {
    if number < 1 {
        return Ok(None);
    }
    let page = numbered("revision", number);
    let page = if data { page } else { page.without([DATA]) };
    Ok(view.sub_rows_page(REVISIONS, &page)?.into_iter().next())
}

// last_change is when the last change of a revision was made.
fn last_change(row: &SubRow) -> i64 {
    row.value("updatedAt")
        .or_else(|| row.value("createdAt"))
        .and_then(whole)
        .unwrap_or(0)
}

// is_closed is whether no change may go into a revision, whenever it comes.
fn is_closed(row: &SubRow) -> bool {
    row.value("closed") == Some(&Value::Bool(true))
        || row.value("name").is_some()
        || row.value("proposal").is_some()
}

// folds is whether a change made now goes into a revision.
fn folds(row: &SubRow, quiet_minutes: i64, now: i64) -> bool {
    let made = row.value("createdAt").and_then(whole).unwrap_or(0);
    !is_closed(row)
        && now - last_change(row) < quiet_minutes * MINUTE_MS
        && now - made < FOLDS_FOR_MS
}

// keep_change records a change of the own fields: in the latest revision
// when it takes one more, and as the next one otherwise.
fn keep_change(cx: &Cx<'_, RevisionsConfig>) -> Hook<()> {
    if let Some(quiet_minutes) = cx.config().quiet_minutes {
        if let Some(row) = revision_row(cx, latest(cx), false)? {
            if folds(&row, quiet_minutes, cx.now()) {
                return fold(cx, &row);
            }
        }
    }
    record(cx, Made::default()).map(|_| ())
}

// fold makes the row's own fields the ones a revision holds.
fn fold(cx: &Cx<'_, RevisionsConfig>, row: &SubRow) -> Hook<()> {
    let caller = Value::from(cx.caller().subject.as_str());
    let mut editors = match row.value("editors") {
        Some(Value::Array(editors)) => editors.clone(),
        _ => row.value("createdBy").cloned().into_iter().collect(),
    };
    if !editors.contains(&caller) {
        editors.push(caller);
    }
    let mut values = Map::new();
    values.insert(DATA.into(), Value::Object(cx.own()));
    values.insert("updatedAt".into(), Value::from(cx.now()));
    values.insert("editors".into(), Value::Array(editors));
    cx.update_row(REVISIONS, &row.key, values)
}

// close keeps the revision of a number as it is from now on. Without fold
// no change goes into one, so there is nothing to say.
fn close(cx: &Cx<'_, RevisionsConfig>, number: i64) -> Hook<()> {
    if cx.config().quiet_minutes.is_none() {
        return Ok(());
    }
    if let Some(row) = revision_row(cx, number, false)?.filter(|row| !is_closed(row)) {
        let closed = Map::from_iter([("closed".to_owned(), Value::Bool(true))]);
        cx.update_row(REVISIONS, &row.key, closed)?;
    }
    Ok(())
}

// What made a revision, when it is no plain change: the proposal whose
// approval did, or the revision a restore put back. No later change goes
// into either.
#[derive(Clone, Copy, Default)]
struct Made {
    proposal: Option<i64>,
    restored_from: Option<i64>,
}

// record keeps the row's own fields as its next revision, with what made
// it.
fn record(cx: &Cx<'_, RevisionsConfig>, made: Made) -> Hook<i64> {
    let revision = latest(cx) + 1;
    let mut values = Map::new();
    values.insert("data".into(), Value::Object(cx.own()));
    values.insert(
        "createdBy".into(),
        Value::from(cx.caller().subject.as_str()),
    );
    values.insert("createdAt".into(), Value::from(cx.now()));
    if let Some(proposal) = made.proposal {
        values.insert("proposal".into(), Value::from(proposal));
    }
    if let Some(from) = made.restored_from {
        values.insert("closed".into(), Value::Bool(true));
        values.insert("restoredFrom".into(), Value::from(from));
    }
    cx.insert_row(REVISIONS, &key_of(revision), values)?;
    cx.set(REVISION, revision)?;
    arm_expiry(cx, None)?;
    Ok(revision)
}

// arm_expiry arms the deadline that deletes the row's old revisions, at the
// end of the oldest that has no name, when the config keeps them for some
// days. The latest never goes, so a row with no other needs none. unnaming
// is a revision whose name the run is about to take away: the read by the
// name comes before that write, or it would be of every revision (#1360).
fn arm_expiry(cx: &Cx<'_, RevisionsConfig>, unnaming: Option<&SubRow>) -> Hook<()> {
    let Some(days) = cx.config().keep_days else {
        return Ok(());
    };
    let mut rows = cx.sub_rows_page(REVISIONS, &unnamed_page(2))?;
    rows.extend(unnaming.cloned());
    rows.sort_by(|one, other| one.key.cmp(&other.key));
    let Some(oldest) = rows
        .first()
        .filter(|row| number_of(row) != Some(latest(cx)))
    else {
        return Ok(());
    };
    let end = replaced_at(cx, oldest, rows.get(1))? + days * DAY_MS;
    // One whose days are over is about to go, or a proposal holds it. Held,
    // it would have every change arm a run that deletes nothing, so the
    // deadline is for the first that is not. Past so many proposals the run
    // is left to find that out, and not the change.
    if end <= cx.now() && unnaming.is_none() {
        if let Some(held) = held_by_proposals(cx, Some(EXPIRES_MOST))? {
            let ending = ending(cx, days, &held, 0)?;
            return match ending.next {
                Some(at) => cx.arm(EXPIRE, at, Value::Null),
                None => Ok(()),
            };
        }
    }
    cx.arm(EXPIRE, end, Value::Null)
}

// unnamed_page is the row's first revisions with no name, with what says
// when each ends.
fn unnamed_page(limit: usize) -> SubRowsPage {
    SubRowsPage {
        limit: Some(limit),
        ..SubRowsPage::new()
    }
    .meeting(unnamed())
    .without(NOT_FOR_EXPIRY)
}

// replaced_at is when the next revision was recorded, which is when a
// revision's days start (#1360). after is the row read next, which is that
// revision unless one with a name stands between, and then it is read by its
// key. One that is gone was replaced after this one and its days are over, so
// this one's are, and its own last change, which is earlier, says so.
fn replaced_at(
    view: &View<'_, RevisionsConfig>,
    row: &SubRow,
    after: Option<&SubRow>,
) -> Hook<i64> {
    let next = number_of(row).unwrap_or_default() + 1;
    let made = |row: &SubRow| row.value("createdAt").and_then(whole);
    let at = match after.filter(|after| number_of(after) == Some(next)) {
        Some(after) => made(after),
        None => revision_row(view, next, false)?.as_ref().and_then(made),
    };
    Ok(at.unwrap_or_else(|| last_change(row)))
}

// What a revision holds that says nothing of when it ends.
const NOT_FOR_EXPIRY: [&str; 6] = [
    DATA,
    "createdBy",
    "editors",
    "namedAt",
    "namedBy",
    "restoredFrom",
];

// expire deletes the revisions whose days are over, the oldest first, and
// arms itself at the end of the next one, or now when more are due than one
// run deletes.
fn expire(cx: &Cx<'_, RevisionsConfig>) -> Hook<()> {
    let Some(days) = cx.config().keep_days else {
        return Ok(());
    };
    let held = held_by_proposals(cx, None)?.unwrap_or_default();
    let ending = ending(cx, days, &held, EXPIRES_MOST)?;
    for key in &ending.due {
        cx.delete_row(REVISIONS, key)?;
    }
    if let Some(at) = ending.next {
        cx.arm(EXPIRE, at, Value::Null)?;
    }
    Ok(())
}

// The keys of the revisions whose days are over, and when the next one's are:
// now when more are over than were asked for, none when none is left that
// ever goes.
struct Ending {
    due: Vec<String>,
    next: Option<i64>,
}

// ending finds the first revisions whose days are over, at most so many. One
// a proposal holds is passed over, and it looks at the revisions with no name
// alone, so what it reads is what it finds, what the row's proposals hold and
// the revision after each.
fn ending(
    cx: &Cx<'_, RevisionsConfig>,
    days: i64,
    held: &BTreeSet<i64>,
    most: usize,
) -> Hook<Ending> {
    let current = latest(cx);
    let mut due: Vec<String> = Vec::new();
    // Those to find, the one after them and its next, or as many as are held.
    let limit = (most.max(held.len()) + 2).min(EXPIRES_MOST + 2);
    let mut page = unnamed_page(limit);
    loop {
        let rows = cx.sub_rows_page(REVISIONS, &page)?;
        for (i, row) in rows.iter().enumerate() {
            let number = number_of(row).unwrap_or_default();
            if number >= current {
                return Ok(Ending { due, next: None });
            }
            if held.contains(&number) {
                continue;
            }
            let end = replaced_at(cx, row, rows.get(i + 1))? + days * DAY_MS;
            if end > cx.now() {
                let next = Some(end);
                return Ok(Ending { due, next });
            }
            if due.len() == most {
                let next = Some(cx.now());
                return Ok(Ending { due, next });
            }
            due.push(row.key.clone());
        }
        match rows.last() {
            Some(last) if rows.len() == limit => page = page.after(&last.key),
            _ => return Ok(Ending { due, next: None }),
        }
    }
}

// held_by_proposals are the numbers of the revisions the row's proposals
// were made against, made or cite; none when the row has more proposals than
// the most to read.
fn held_by_proposals(
    cx: &Cx<'_, RevisionsConfig>,
    most: Option<usize>,
) -> Hook<Option<BTreeSet<i64>>> {
    let page = SubRowsPage {
        limit: most.map(|most| most + 1),
        ..SubRowsPage::new()
    }
    .without([
        "patch",
        "note",
        "reason",
        "state",
        "createdAt",
        "createdBy",
        "reviewedAt",
        "reviewedBy",
    ]);
    let proposals = cx.sub_rows_page(PROPOSALS, &page)?;
    if most.is_some_and(|most| proposals.len() > most) {
        return Ok(None);
    }
    let mut held = BTreeSet::new();
    for proposal in proposals {
        for member in ["base", "revision"] {
            held.extend(proposal.value(member).and_then(whole));
        }
        let cited = proposal.value("evidence").and_then(Value::as_array);
        for entry in cited.into_iter().flatten() {
            if is_own(cx, entry) {
                held.extend(entry.get("revision").and_then(whole));
            }
        }
    }
    Ok(Some(held))
}

// is_own is whether an entry of evidence cites the row the proposal is on.
fn is_own(view: &View<'_, RevisionsConfig>, entry: &Value) -> bool {
    entry.get("schema").and_then(Value::as_str) == Some(view.type_name())
        && entry.get("id").and_then(Value::as_str) == view.key()
}

// revision_of is a revision as the operations return it: revision, data
// when it was read, createdBy, createdAt, and each other member it has. Its
// data is without the secret fields, which a restore puts back all the same.
fn revision_of(config: &RevisionsConfig, row: &SubRow) -> Value {
    let mut out = Map::new();
    out.insert(
        "revision".into(),
        Value::from(number_of(row).unwrap_or_default()),
    );
    for member in [
        DATA,
        "createdBy",
        "createdAt",
        "updatedAt",
        "editors",
        "proposal",
        "name",
        "namedBy",
        "namedAt",
        "restoredFrom",
    ] {
        if let Some(value) = row.value(member) {
            let value = if member == DATA {
                config.shown(value)
            } else {
                value.clone()
            };
            out.insert(member.into(), value);
        }
    }
    Value::Object(out)
}

// proposal_of is a proposal as the operations return it, each member with
// no value left out, as the engine dropped an undefined member. Its patch is
// without the secret fields, and secrets names the ones it changes, so a
// reviewer knows of them.
fn proposal_of(config: &RevisionsConfig, row: &SubRow) -> Value {
    let mut out = Map::new();
    out.insert("id".into(), Value::from(number_of(row).unwrap_or_default()));
    for member in [
        "patch",
        "note",
        "evidence",
        "base",
        "state",
        "createdBy",
        "createdAt",
        "reviewedBy",
        "reviewedAt",
        "reason",
        "revision",
    ] {
        if let Some(value) = row.value(member) {
            let value = if member == "patch" {
                config.shown(value)
            } else {
                value.clone()
            };
            out.insert(member.into(), value);
        }
    }
    let changes = |name: &&String| {
        row.value("patch")
            .is_some_and(|patch| patch.get(name.as_str()).is_some())
    };
    let secrets: Vec<Value> = config
        .secrets
        .iter()
        .filter(changes)
        .map(|name| Value::from(name.as_str()))
        .collect();
    if !secrets.is_empty() {
        out.insert("secrets".into(), Value::Array(secrets));
    }
    Value::Object(out)
}

fn list_revisions(cx: &Cx<'_, RevisionsConfig>, params: &Value) -> Hook<Value> {
    let says = |member: &str, absent: bool| {
        params
            .get(member)
            .and_then(Value::as_bool)
            .unwrap_or(absent)
    };
    let newest = says("newest", false);
    let order = if newest { NEWEST_FIRST } else { OLDEST_FIRST };
    let request = page_request_in(params, order)
        .map_err(|issue| params_refusal(cx, LIST_REVISIONS, issue))?;
    let mut asked = numbered_page(request, newest);
    if says("named", false) {
        asked = asked.meeting(Condition::new().test("name", "isNull", Value::Bool(false)));
    }
    if !says("data", true) {
        asked = asked.without([DATA]);
    }
    let rows = cx.sub_rows_page(REVISIONS, &asked)?;
    let found = page_in(rows, request.limit, order, |row| {
        number_of(row).unwrap_or_default()
    });
    Ok(Page {
        items: found
            .items
            .iter()
            .map(|row| revision_of(cx.config(), row))
            .collect(),
        next: found.next,
    }
    .into_json())
}

// numbered_page is the page of a sub-table keyed by number that a list
// operation asks for, and the row after it, which says whether more follow.
fn numbered_page(request: PageRequest, newest: bool) -> SubRowsPage {
    SubRowsPage {
        after: (request.after > 0).then(|| key_of(request.after)),
        descending: newest,
        limit: Some(usize::try_from(request.limit + 1).unwrap_or(usize::MAX)),
        ..SubRowsPage::new()
    }
}

// getRevision reads one revision; one the row has not reached is
// not_found.
fn get_revision(cx: &Cx<'_, RevisionsConfig>, params: &Value) -> Hook<Value> {
    Ok(revision_of(cx.config(), &the_revision(cx, params, true)?))
}

// the_revision is the revision an operation's parameters name; one the row
// has not reached, or no longer keeps, is not_found.
fn the_revision(view: &View<'_, RevisionsConfig>, params: &Value, data: bool) -> Hook<SubRow> {
    let revision = params.get("revision").and_then(whole).unwrap_or_default();
    if let Some(found) = revision_row(view, revision, data)? {
        return Ok(found);
    }
    let current = latest(view);
    Err(Refusal::not_found(if (1..=current).contains(&revision) {
        format!("{} no longer keeps revision {revision}", row(view))
    } else {
        format!(
            "{} has {}, not revision {revision}",
            row(view),
            if current == 0 {
                "no revision yet".to_owned()
            } else {
                format!("revisions 1 to {current}")
            }
        )
    })
    .into())
}

// nameRevision gives a revision a name, or with null takes it away. A
// revision once named stays closed: what a person marked is not written over.
fn name_revision(cx: &Cx<'_, RevisionsConfig>, params: &Value) -> Hook<Value> {
    let mut found = the_revision(cx, params, false)?;
    let name = params
        .get("name")
        .and_then(Value::as_str)
        .map(|name| Value::from(name.trim()));
    if found.value("name") == name.as_ref() {
        cx.unchanged()?;
        return Ok(revision_of(cx.config(), &found));
    }
    let mut values = Map::new();
    let named = name.is_some();
    let or_null = |value: Value| if named { value } else { Value::Null };
    values.insert("name".into(), name.clone().unwrap_or(Value::Null));
    values.insert(
        "namedBy".into(),
        or_null(Value::from(cx.caller().subject.as_str())),
    );
    values.insert("namedAt".into(), or_null(Value::from(cx.now())));
    values.insert("closed".into(), Value::Bool(true));
    if !named {
        arm_expiry(cx, Some(&found))?;
    }
    cx.update_row(REVISIONS, &found.key, values.clone())?;
    found.values.extend(values);
    Ok(revision_of(cx.config(), &found))
}

// restoreRevision writes the own fields a revision holds as an update an
// operation makes, and records the revision it makes. A restore that would
// change nothing makes none.
fn restore_revision(cx: &Cx<'_, RevisionsConfig>, params: &Value) -> Hook<Value> {
    let found = the_revision(cx, params, true)?;
    let empty = Map::new();
    let held = found
        .value(DATA)
        .and_then(Value::as_object)
        .unwrap_or(&empty);
    let own = cx.own();
    let mut patch = Map::new();
    for field in restored_fields(cx, params, held)? {
        let now = own.get(&field.name).filter(|value| !value.is_null());
        let then = held.get(&field.name).filter(|value| !value.is_null());
        match (now, then) {
            (Some(_), None) if !field.required => {
                patch.insert(field.name.clone(), Value::Null);
            }
            (_, Some(then)) if !values::equal(now, Some(then)) => {
                patch.insert(field.name.clone(), patch_to(now, then));
            }
            _ => {}
        }
    }
    let fields: Vec<Value> = patch
        .keys()
        .map(|name| Value::from(name.as_str()))
        .collect();
    let restored = !patch.is_empty() && cx.update(&Value::Object(patch))?;
    let revision = if restored {
        record(
            cx,
            Made {
                restored_from: number_of(&found),
                ..Made::default()
            },
        )?
    } else {
        cx.unchanged()?;
        latest(cx)
    };
    let mut out = Map::new();
    out.insert("restored".into(), Value::Bool(restored));
    out.insert("revision".into(), Value::from(revision));
    out.insert(
        "fields".into(),
        Value::Array(if restored { fields } else { Vec::new() }),
    );
    Ok(Value::Object(out))
}

// restored_fields are the own fields a restore writes: the ones it names,
// or the ones the table's Collaborative does, or every one a restore may
// write. A field the revision holds and the type no longer has is left out.
fn restored_fields(
    cx: &Cx<'_, RevisionsConfig>,
    params: &Value,
    held: &Map<String, Value>,
) -> Hook<Vec<FieldSpec>> {
    let Some(spec) = cx.read_spec(cx.type_name())? else {
        return Err(cx.defect("its own type has no spec"));
    };
    let Some(named) = params.get("fields").and_then(Value::as_array) else {
        let edited = spec
            .uses
            .iter()
            .find(|entry| entry.behavior == COLLABORATIVE)
            .and_then(|entry| entry.config.as_ref()?.get("fields")?.as_array().cloned());
        let takes = |field: &FieldSpec| {
            edited
                .as_ref()
                .is_none_or(|edited| edited.contains(&Value::from(field.name.as_str())))
        };
        return Ok(spec
            .fields
            .iter()
            .filter(|field| !field.unrestored && takes(field))
            .cloned()
            .collect());
    };
    let mut fields = Vec::new();
    for (index, name) in named.iter().enumerate() {
        let name = name.as_str().unwrap_or_default();
        match spec.field(name) {
            Some(field) if field.unrestored => {
                let details = Map::from_iter([("field".to_owned(), Value::from(name))]);
                return Err(cx.veto(
                    Veto::new(format!("a restore does not change {name} of {}", row(cx)))
                        .with_code("not_restorable")
                        .with_details(details),
                ));
            }
            Some(field) => fields.push(field.clone()),
            None if held.contains_key(name) => {}
            None => {
                return Err(params_refusal(
                    cx,
                    RESTORE_REVISION,
                    SchemaIssue::new(
                        format!("/fields/{index}"),
                        format!("{name} is not a field of {}", cx.type_name()),
                    ),
                ));
            }
        }
    }
    Ok(fields)
}

// patch_to is the merge patch that makes one value of a field another: an
// object's members that the other lacks are taken away, which a patch of the
// other alone would leave.
fn patch_to(now: Option<&Value>, then: &Value) -> Value {
    match (now, then) {
        (Some(Value::Object(now)), Value::Object(then)) => Value::Object(diff_patch(now, then)),
        _ => then.clone(),
    }
}

fn propose(cx: &Cx<'_, RevisionsConfig>, params: &Value) -> Hook<Value> {
    let patch = params
        .get("patch")
        .cloned()
        .unwrap_or_else(|| Value::Object(Map::new()));
    cx.validate_update(&patch)?;
    let own = cx.own();
    let empty = Map::new();
    if merge_patch(&own, patch.as_object().unwrap_or(&empty)) == own {
        return Err(params_refusal(
            cx,
            PROPOSE,
            SchemaIssue::new(
                "/patch",
                format!("changes nothing: {} already has these fields", row(cx)),
            ),
        ));
    }
    let evidence = match params.get("evidence").and_then(Value::as_array) {
        Some(entries) => Some(evidence_of(cx, entries)?),
        None => None,
    };
    let last = SubRowsPage::last(1).without(["patch", "note", "evidence", "reason"]);
    let rows = cx.sub_rows_page(PROPOSALS, &last)?;
    let id = rows.first().and_then(number_of).unwrap_or(0) + 1;
    // What a reviewer compares the patch with stays as the proposer saw it.
    let base = latest(cx);
    close(cx, base)?;
    let mut values = Map::new();
    values.insert("patch".into(), patch);
    if let Some(note) = params.get("note").and_then(Value::as_str) {
        values.insert("note".into(), Value::from(note));
    }
    if let Some(evidence) = evidence {
        values.insert("evidence".into(), Value::Array(evidence));
    }
    if base > 0 {
        values.insert("base".into(), Value::from(base));
    }
    values.insert("state".into(), Value::from("pending"));
    values.insert(
        "createdBy".into(),
        Value::from(cx.caller().subject.as_str()),
    );
    values.insert("createdAt".into(), Value::from(cx.now()));
    cx.insert_row(PROPOSALS, &key_of(id), values.clone())?;
    Ok(proposal_of(cx.config(), &SubRow::new(key_of(id), values)))
}

// evidence_of checks the rows a proposal cites as the run reads them: each
// one's type and the row exist, and a cited revision is one the row, whose
// type composes Revisions, has. It returns the entries as they are kept.
fn evidence_of(cx: &Cx<'_, RevisionsConfig>, entries: &[Value]) -> Hook<Vec<Value>> {
    // Ask each entry up to its first missing answer. Unknown types need
    // no row, and only a revision that might fold or be gone needs history.
    let mut asked = Asked::default();
    let mut issues = Vec::new();
    let mut out = Vec::new();
    for (index, entry) in entries.iter().enumerate() {
        let at = format!("/evidence/{index}");
        let type_name = entry
            .get("schema")
            .and_then(Value::as_str)
            .unwrap_or_default();
        let id = entry.get("id").and_then(Value::as_str).unwrap_or_default();
        let revision = entry.get("revision").and_then(whole);
        let Some(spec) = asked.take(cx.read_spec(type_name))? else {
            continue;
        };
        let Some(spec) = spec else {
            issues.push(SchemaIssue::new(
                format!("{at}/schema"),
                format!("{type_name} is not a type of this database"),
            ));
            continue;
        };
        let Some(target) = asked.take(cx.row_of(type_name, id))? else {
            continue;
        };
        let Some(target) = target else {
            issues.push(SchemaIssue::new(
                format!("{at}/id"),
                format!("{type_name} {id} does not exist"),
            ));
            continue;
        };
        if let Some(revision) = revision {
            let Some(cited) = spec.uses.iter().find(|entry| entry.behavior == NAME) else {
                issues.push(SchemaIssue::new(
                    format!("{at}/revision"),
                    format!("{type_name} does not compose Revisions, so {type_name} {id} has no revision to cite"),
                ));
                continue;
            };
            let current = target
                .owned
                .get(cited.id())
                .and_then(|fields| fields.get(REVISION))
                .and_then(whole)
                .unwrap_or(0);
            if revision > current {
                issues.push(SchemaIssue::new(
                    format!("{at}/revision"),
                    if current == 0 {
                        format!("{type_name} {id} has no revision yet")
                    } else {
                        format!("{type_name} {id} has revisions 1 to {current}, not {revision}")
                    },
                ));
                continue;
            }
            let Some(issue) = asked.take(cited_revision(cx, entry, cited, revision, current))?
            else {
                continue;
            };
            if let Some(issue) = issue {
                issues.push(SchemaIssue::new(format!("{at}/revision"), issue));
                continue;
            }
        }
        let mut kept = Map::new();
        kept.insert("schema".into(), Value::from(type_name));
        kept.insert("id".into(), Value::from(id));
        if let Some(revision) = revision {
            kept.insert("revision".into(), Value::from(revision));
        }
        out.push(Value::Object(kept));
    }
    asked.done()?;
    if !issues.is_empty() {
        return Err(Refusal::operation_params(cx.behavior(), cx.use_id(), PROPOSE, issues).into());
    }
    Ok(out)
}

// cited_revision holds a cited revision, one the row has had, to what its
// config lets become of it: one its keep deleted is an issue, and one its
// next change may still go into is refused, but on the proposal's own row,
// whose latest revision propose closes.
fn cited_revision(
    cx: &Cx<'_, RevisionsConfig>,
    entry: &Value,
    cited: &UseSpec,
    revision: i64,
    current: i64,
) -> Hook<Option<String>> {
    let config = RevisionsConfig::parse(&cited.config_or_empty()).unwrap_or_default();
    let may_fold = config
        .quiet_minutes
        .filter(|_| revision == current && !is_own(cx, entry));
    let may_be_gone = config.keep_days.is_some() && revision < current;
    if may_fold.is_none() && !may_be_gone {
        return Ok(None);
    }
    let text = |member: &str| {
        entry
            .get(member)
            .and_then(Value::as_str)
            .unwrap_or_default()
    };
    let (type_name, id) = (text("schema"), text("id"));
    let page = numbered("revision", revision).without([DATA]);
    let asked = ReadRequest::sub_rows_page(type_name, id, cited.id(), REVISIONS, page.clone());
    let found = match cx.read(&asked)? {
        Answer::SubRows(rows) => page.of(Some("revision"), rows.clone()).into_iter().next(),
        _ => None,
    };
    let Some(found) = found else {
        return Ok(Some(format!(
            "{type_name} {id} no longer keeps revision {revision}"
        )));
    };
    if may_fold.is_some_and(|quiet_minutes| folds(&found, quiet_minutes, cx.now())) {
        let mut details = Map::new();
        details.insert("schema".into(), Value::from(type_name));
        details.insert("id".into(), Value::from(id));
        details.insert("revision".into(), Value::from(revision));
        return Err(cx.veto(
            Veto::new(format!(
                "revision {revision} of {type_name} {id} is still being written: name it, or cite it once it is done"
            ))
            .with_code("revision_open")
            .with_details(details),
        ));
    }
    Ok(None)
}

// pending is the proposal an approve or reject names, which must be one
// of the row's and pending.
fn pending(cx: &Cx<'_, RevisionsConfig>, operation: &str, id: i64) -> Hook<SubRow> {
    let rows = cx.sub_rows_page(PROPOSALS, &numbered("proposal", id))?;
    let Some(found) = rows.into_iter().next() else {
        return Err(params_refusal(
            cx,
            operation,
            SchemaIssue::new("/proposal", format!("{} has no proposal {id}", row(cx))),
        ));
    };
    let state = found
        .value("state")
        .and_then(Value::as_str)
        .unwrap_or_default()
        .to_owned();
    if state != "pending" {
        let mut details = Map::new();
        details.insert("proposal".into(), Value::from(id));
        details.insert("state".into(), Value::from(state.as_str()));
        return Err(cx.veto(
            Veto::new(format!("proposal {id} is {state}, not pending"))
                .with_code("not_pending")
                .with_details(details),
        ));
    }
    Ok(found)
}

// approve applies a pending proposal's patch as an update an operation
// makes, so the update's validation and every guard run, records the
// revision it makes with the proposal, and settles it; a patch the row
// already has makes no revision, and the proposal names the latest, which
// takes no more changes from then on.
fn approve(cx: &Cx<'_, RevisionsConfig>, params: &Value) -> Hook<Value> {
    let id = params.get("proposal").and_then(whole).unwrap_or_default();
    let found = pending(cx, APPROVE, id)?;
    let patch = found
        .value("patch")
        .cloned()
        .unwrap_or_else(|| Value::Object(Map::new()));
    let revision = if cx.update(&patch)? {
        record(
            cx,
            Made {
                proposal: Some(id),
                ..Made::default()
            },
        )?
    } else {
        close(cx, latest(cx))?;
        latest(cx)
    };
    settle(
        cx,
        found,
        "approved",
        None,
        (revision > 0).then_some(revision),
    )
}

fn reject(cx: &Cx<'_, RevisionsConfig>, params: &Value) -> Hook<Value> {
    let id = params.get("proposal").and_then(whole).unwrap_or_default();
    let found = pending(cx, REJECT, id)?;
    let reason = params.get("reason").and_then(Value::as_str);
    settle(cx, found, "rejected", reason, None)
}

// settle records a reviewer's decision on a proposal and returns it.
fn settle(
    cx: &Cx<'_, RevisionsConfig>,
    found: SubRow,
    state: &str,
    reason: Option<&str>,
    revision: Option<i64>,
) -> Hook<Value> {
    let mut values = Map::new();
    values.insert("state".into(), Value::from(state));
    values.insert(
        "reviewedBy".into(),
        Value::from(cx.caller().subject.as_str()),
    );
    values.insert("reviewedAt".into(), Value::from(cx.now()));
    if let Some(reason) = reason {
        values.insert("reason".into(), Value::from(reason));
    }
    if let Some(revision) = revision {
        values.insert("revision".into(), Value::from(revision));
    }
    cx.update_row(PROPOSALS, &found.key, values.clone())?;
    let mut settled = found.values;
    settled.extend(values);
    Ok(proposal_of(cx.config(), &SubRow::new(found.key, settled)))
}

fn list_proposals(cx: &Cx<'_, RevisionsConfig>, params: &Value) -> Hook<Value> {
    let request =
        page_request(params).map_err(|issue| params_refusal(cx, LIST_PROPOSALS, issue))?;
    let only = params.get("state").and_then(Value::as_str);
    let mut asked = numbered_page(request, false);
    if let Some(state) = only {
        asked = asked.meeting(Condition::new().test("state", "eq", Value::from(state)));
    }
    let rows = cx.sub_rows_page(PROPOSALS, &asked)?;
    let found = page(rows, request.limit, |row| {
        number_of(row).unwrap_or_default()
    });
    Ok(Page {
        items: found
            .items
            .iter()
            .map(|row| proposal_of(cx.config(), row))
            .collect(),
        next: found.next,
    }
    .into_json())
}

fn params_refusal<C>(view: &View<'_, C>, operation: &str, issue: SchemaIssue) -> Stop {
    Refusal::operation_params(view.behavior(), view.use_id(), operation, vec![issue]).into()
}

// row names the row a message is about: its type and its key.
fn row<C>(view: &View<'_, C>) -> String {
    match view.key() {
        Some(key) => format!("{} {key}", view.type_name()),
        None => view.type_name().to_owned(),
    }
}

// number_of is a revision's or a proposal's number, from its key.
fn number_of(row: &SubRow) -> Option<i64> {
    row.key.parse().ok()
}

// key_of is a revision's or a proposal's key: its number in ten digits,
// zero-padded.
fn key_of(number: i64) -> String {
    format!("{number:0NUMBER_WIDTH$}")
}

// whole reads a whole number a schema let through: 2 or 2.0.
fn whole(value: &Value) -> Option<i64> {
    let number = value.as_number()?;
    if let Some(whole) = number.as_i64() {
        return Some(whole);
    }
    number
        .as_f64()
        .filter(|n| n.is_finite() && n.fract() == 0.0)
        .map(|n| n as i64)
}

// The configSchema, in the schema loader's words.
fn config_issues(raw: &Value) -> Issues {
    let mut issues = Issues::default();
    let Some(config) = raw.as_object() else {
        issues.push("", "type", "must be object");
        return issues;
    };
    let known = ["fold", "keep", "review"];
    for key in config.keys().filter(|key| !known.contains(&key.as_str())) {
        issues.push(
            "",
            "additionalProperties",
            format!("unknown key {}", schema::quoted(key)),
        );
    }
    for (of, member, most) in [("fold", "quietMinutes", 60), ("keep", "days", 3650)] {
        number_issues(config, of, member, most, &mut issues);
    }
    let Some(review) = config.get("review") else {
        return issues;
    };
    let Some(review) = review.as_object() else {
        issues.push("/review", "type", "must be object");
        return issues;
    };
    for key in review.keys().filter(|key| key.as_str() != "permission") {
        issues.push(
            "/review",
            "additionalProperties",
            format!("unknown key {}", schema::quoted(key)),
        );
    }
    match review.get("permission") {
        None => issues.push(
            "/review",
            "required",
            "must have required property 'permission'",
        ),
        Some(permission) => schema::text_issues("/review/permission", permission, &mut issues),
    }
    issues
}

// What a member of the config that is an object of one number, from 1 to a
// most, breaks of its schema.
fn number_issues(
    config: &Map<String, Value>,
    of: &str,
    member: &str,
    most: i64,
    issues: &mut Issues,
) {
    let at = format!("/{of}");
    let Some(given) = config.get(of) else {
        return;
    };
    let Some(given) = given.as_object() else {
        issues.push(at, "type", "must be object");
        return;
    };
    for key in given.keys().filter(|key| key.as_str() != member) {
        issues.push(
            at.clone(),
            "additionalProperties",
            format!("unknown key {}", schema::quoted(key)),
        );
    }
    match given.get(member) {
        None => issues.push(
            at,
            "required",
            format!("must have required property '{member}'"),
        ),
        Some(number) => schema::integer_issues(
            &format!("{at}/{member}"),
            number,
            Some(1),
            Some(most),
            issues,
        ),
    }
}

// The operations' paramsSchemas, in the behavior registry's words.
fn params_issues(operation: &str, params: &Value) -> Issues {
    let mut issues = Issues::default();
    let Some(given) = params.as_object() else {
        issues.push("", "type", "must be object");
        return issues;
    };
    let (keys, required): (&[&str], &[&str]) = match operation {
        LIST_REVISIONS => (&["cursor", "data", "limit", "named", "newest"], &[]),
        GET_REVISION => (&["revision"], &["revision"]),
        NAME_REVISION => (&["name", "revision"], &["name", "revision"]),
        RESTORE_REVISION => (&["fields", "revision"], &["revision"]),
        PROPOSE => (&["evidence", "note", "patch"], &["patch"]),
        APPROVE => (&["proposal"], &["proposal"]),
        REJECT => (&["proposal", "reason"], &["proposal"]),
        LIST_PROPOSALS => (&["cursor", "limit", "state"], &[]),
        _ => return issues,
    };
    let extra: Vec<&String> = given
        .keys()
        .filter(|key| !keys.contains(&key.as_str()))
        .collect();
    for key in extra {
        issues.push(
            "",
            "additionalProperties",
            format!("must NOT have additional properties: {key}"),
        );
    }
    for required in required.iter().filter(|name| !given.contains_key(**name)) {
        issues.push(
            "",
            "required",
            format!("must have required property '{required}'"),
        );
    }
    // A member the operation does not take is refused for that alone.
    let member = |name: &str| given.get(name).filter(|_| keys.contains(&name));
    if let Some(limit) = member("limit") {
        schema::integer_issues("/limit", limit, Some(1), Some(MAX_LIMIT), &mut issues);
    }
    if member("cursor").is_some_and(|cursor| !cursor.is_string()) {
        issues.push("/cursor", "type", "must be string");
    }
    for name in ["data", "named", "newest"] {
        if let Some(value) = member(name) {
            schema::boolean_issues(&format!("/{name}"), value, &mut issues);
        }
    }
    match member("name") {
        Some(Value::String(name)) if name.trim().is_empty() => issues.push(
            "/name",
            "minLength",
            "must NOT have fewer than 1 characters",
        ),
        Some(Value::String(name)) if schema::length(name.trim()) > MAX_NAME => issues.push(
            "/name",
            "maxLength",
            format!("must NOT have more than {MAX_NAME} characters"),
        ),
        Some(Value::String(_) | Value::Null) | None => {}
        Some(_) => issues.push("/name", "type", "must be string,null"),
    }
    if let Some(fields) = member("fields") {
        fields_issues(fields, &mut issues);
    }
    for name in ["revision", "proposal"] {
        if let Some(value) = member(name) {
            schema::integer_issues(&format!("/{name}"), value, Some(1), None, &mut issues);
        }
    }
    for name in ["note", "reason"] {
        match member(name) {
            Some(Value::String(text)) if schema::length(text) > MAX_TEXT => issues.push(
                format!("/{name}"),
                "maxLength",
                format!("must NOT have more than {MAX_TEXT} characters"),
            ),
            Some(Value::String(_)) | None => {}
            Some(_) => issues.push(format!("/{name}"), "type", "must be string"),
        }
    }
    if let Some(state) = member("state") {
        match state.as_str() {
            Some(state) if STATES.contains(&state) => {}
            Some(_) => issues.push(
                "/state",
                "enum",
                "must be equal to one of the allowed values: \"pending\", \"approved\", \"rejected\"",
            ),
            None => issues.push("/state", "type", "must be string"),
        }
    }
    match member("patch") {
        Some(Value::Object(patch)) if patch.is_empty() => {
            issues.push(
                "/patch",
                "minProperties",
                "must NOT have fewer than 1 properties",
            );
        }
        Some(Value::Object(_)) | None => {}
        Some(_) => issues.push("/patch", "type", "must be object"),
    }
    if let Some(evidence) = member("evidence") {
        evidence_issues(evidence, &mut issues);
    }
    issues
}

// What the fields a restore names break of their schema: a list of 1 to 500
// distinct names.
fn fields_issues(fields: &Value, issues: &mut Issues) {
    let Some(names) = fields.as_array() else {
        issues.push("/fields", "type", "must be array");
        return;
    };
    if names.is_empty() {
        issues.push("/fields", "minItems", "must NOT have fewer than 1 items");
    }
    if names.len() > MAX_FIELDS {
        issues.push(
            "/fields",
            "maxItems",
            format!("must NOT have more than {MAX_FIELDS} items"),
        );
        return;
    }
    if let Some((j, i)) = schema::duplicate(names) {
        issues.push(
            "/fields",
            "uniqueItems",
            format!("must NOT have duplicate items (items ## {i} and {j} are identical)"),
        );
    }
    for (index, name) in names.iter().enumerate() {
        let at = format!("/fields/{index}");
        schema::text_issues(&at, name, issues);
        if name
            .as_str()
            .is_some_and(|name| schema::length(name) > MAX_FIELD_NAME)
        {
            issues.push(
                at,
                "maxLength",
                format!("must NOT have more than {MAX_FIELD_NAME} characters"),
            );
        }
    }
}

// What the evidence breaks of its schema: a list of 1 to 64 distinct
// entries, each `{ schema, id, revision? }`.
fn evidence_issues(evidence: &Value, issues: &mut Issues) {
    let Some(entries) = evidence.as_array() else {
        issues.push("/evidence", "type", "must be array");
        return;
    };
    if entries.is_empty() {
        issues.push("/evidence", "minItems", "must NOT have fewer than 1 items");
    }
    if entries.len() > MAX_EVIDENCE {
        issues.push(
            "/evidence",
            "maxItems",
            format!("must NOT have more than {MAX_EVIDENCE} items"),
        );
    }
    if let Some((j, i)) = schema::duplicate_value(entries) {
        issues.push(
            "/evidence",
            "uniqueItems",
            format!("must NOT have duplicate items (items ## {i} and {j} are identical)"),
        );
    }
    for (index, entry) in entries.iter().enumerate() {
        let at = format!("/evidence/{index}");
        let Some(entry) = entry.as_object() else {
            issues.push(at, "type", "must be object");
            continue;
        };
        for key in entry
            .keys()
            .filter(|key| !["id", "revision", "schema"].contains(&key.as_str()))
        {
            issues.push(
                at.clone(),
                "additionalProperties",
                format!("must NOT have additional properties: {key}"),
            );
        }
        for (member, max) in [("schema", 128usize), ("id", 256)] {
            match entry.get(member) {
                None => issues.push(
                    at.clone(),
                    "required",
                    format!("must have required property '{member}'"),
                ),
                Some(Value::String(text)) => {
                    if !pattern_holds(member, text, max) {
                        issues.push(
                            format!("{at}/{member}"),
                            "pattern",
                            format!("must match pattern \"{}\"", pattern_of(member)),
                        );
                    }
                }
                Some(_) => issues.push(format!("{at}/{member}"), "type", "must be string"),
            }
        }
        if let Some(revision) = entry.get("revision") {
            schema::integer_issues(&format!("{at}/revision"), revision, Some(1), None, issues);
        }
    }
}

fn pattern_of(member: &str) -> &'static str {
    if member == "schema" {
        "^[A-Za-z][A-Za-z0-9_-]{0,127}$"
    } else {
        "^[A-Za-z0-9][A-Za-z0-9._:-]{0,255}$"
    }
}

// pattern_holds is whether an evidence entry's schema or id matches its
// pattern: a letter (a letter or a digit for an id) and then at most
// `max - 1` more of the characters it allows.
fn pattern_holds(member: &str, text: &str, max: usize) -> bool {
    let mut chars = text.chars();
    let Some(first) = chars.next() else {
        return false;
    };
    let (first_ok, rest): (bool, fn(char) -> bool) = if member == "schema" {
        (first.is_ascii_alphabetic(), |c: char| {
            c.is_ascii_alphanumeric() || c == '_' || c == '-'
        })
    } else {
        (first.is_ascii_alphanumeric(), |c: char| {
            c.is_ascii_alphanumeric() || matches!(c, '.' | '_' | ':' | '-')
        })
    };
    first_ok && schema::length(text) <= max && chars.all(rest)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn a_revisions_key_is_its_number_in_ten_digits() {
        assert_eq!(key_of(1), "0000000001");
        assert_eq!(number_of(&SubRow::new("0000000042", Map::new())), Some(42));
    }

    #[test]
    fn an_evidence_entrys_schema_and_id_are_held_to_their_patterns() {
        assert!(pattern_holds("schema", "Note", 128));
        assert!(!pattern_holds("schema", "1Note", 128));
        assert!(pattern_holds("id", "n1:a.b-c_d", 256));
        assert!(!pattern_holds("id", "-n1", 256));
        assert!(!pattern_holds("id", "", 256));
    }
}
