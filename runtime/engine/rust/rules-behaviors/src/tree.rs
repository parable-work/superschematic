//! Tree, a table's rows as a tree (#1360): pages under pages, folders in
//! folders, a chart of accounts. `implements Tree<Page, { parent, order?,
//! label?, maxDepth?, maxRows?, trash? }>`, on the type, over a to-one
//! relation of the table to itself.
//!
//! Tree is held to D103's test of a behavior and passes it. Its rules span
//! rows and hold whoever writes: no write closes a cycle, a live row's parent
//! is live, a delete takes the rows below along and a restore brings back the
//! ones its delete took. Its state is its own: the mark on a row in the trash
//! that names the row whose delete took it, and the deadline that purges. It
//! recurs wherever rows nest. It does not order the rows: that is Ordered's,
//! whose `within` is the parent, and Tree calls its operations.
//!
//! # The invariant
//!
//! A live row's parent is live, and no walk up from a row meets it again.
//! Every write that could break it takes locks first, so two at once see each
//! other: `Tree/<Type>/moves`, by a move and a restore, so two moves that
//! would close a cycle together run in turn; and `Tree/<Type>/<key>`, by a
//! create, a move or a restore under the row of that key, and by a delete for
//! each row it deletes, so no row is put under one that goes away. A create
//! takes no `moves`: a new row is above nothing. The core reads again what it
//! read before a lock, so a delete that finds a new row below after it has
//! its locks takes that row's too, until none is new.
//!
//! What a walk costs: a create or a move under a parent asks the host for the
//! rows above that parent, in one read, whatever the depth, and a create at
//! the top asks nothing. A move that puts the row further down than it was
//! reads the rows below it too, to hold them to `maxDepth`; any other move
//! puts none of them deeper. A create does not wait for a move of a row above
//! it, so the two together may leave a row past `maxDepth` by what the move
//! added.
//!
//! # Moves
//!
//! `moveTo` changes the parent and the position in one write, and an ordinary
//! update of the parent stays allowed: one guard holds both. `moveTo` asks
//! too that its caller may write the new parent, since a row put under it is
//! a change of what it holds; a repository holds an update's parent already.
//!
//! # The trash
//!
//! On a table with a soft delete, each row a delete takes along is marked
//! `deletedWith` the key of the row the caller deleted, so a restore of that
//! row brings back these and leaves a row somebody deleted before where it
//! is. A row taken along can be restored by itself: it brings back the rows
//! below it with the same mark. A restored row whose parent is not live comes
//! back at the top. With `trash`, a deleted row, not one taken along, arms the
//! deadline `purge`, which deletes it for good with every deleted row below
//! it, at most `maxRows` at a time, the deepest first. On a table without a
//! soft delete the rows a delete takes are gone.
//!
//! A delete that would take a row its caller may not edit is refused, and
//! says so without naming the row: taking it would put another person's row
//! in the trash, and the cost is that the caller learns one is there. A
//! restore that would bring such a row back is refused alike. A row in the
//! trash has the audience it had, one it inherits from a row deleted with it
//! too, so whoever may delete rows together may restore them.
//!
//! # A copy
//!
//! `copy` makes new rows through the table's own create, so every use
//! initializes each afresh and every guard is asked. The key, what a write
//! stamps, the audience and unique fields are left out
//! ([`superschematic_rules::FieldSpec::uncopied`]), and an own field that
//! names the row's owner holds the caller
//! ([`superschematic_rules::FieldSpec::owner`]). It only reads the rows it
//! copies: it writes beside its row, and new rows alone
//! ([`superschematic_rules::OperationDecl::creates`]).
//! In a document (a RichText field) a reference to a row of the copied part
//! names its copy, and comment marks go, since their threads stay behind. A
//! row its caller may not read is left out with everything below it.
//!
//! configChange: Tree can be added to a table with rows, and removed. While
//! the table has rows `parent` stays, since the rows' place is in it; the
//! rest may change. Rows deleted before `trash` was set have no deadline and
//! stay until they are restored.
//!
//! A write around the core (raw SQL of the parent's column) runs none of
//! these rules. A cycle it leaves ends every walk.

use std::collections::{BTreeMap, BTreeSet, HashMap};
use std::sync::OnceLock;

use serde_json::{json, Map, Value};
use superschematic_rules::{
    key_of, Along, AlongOf, AlongRow, Behavior, Change, ConfigCx, ConfigError, ConfigTarget,
    Cursor, Cx, Declaration, GuardRequest, Hook, KeyedRow, Refusal, SchemaIssue, Stop, Veto, View,
    Walk,
};
use superschematic_rules_document::{Block, Body, Doc, Inline, MarkKey, Piece, Spec};

use crate::blueprint::child_key;
use crate::subjects::{holds_uuid, row_key};
use crate::{ajv, declared, ordered, richtext};

/// The behavior's name, as its declaration has it.
pub const NAME: &str = "Tree";

/// Tree's declaration, read in place: the copy `make behaviors` writes of
/// the one the compiler registers.
pub const DECLARATION: &str = include_str!("../declarations/Tree.behavior.json");

/// The field that names, on a deleted row, the row whose delete took it.
pub const DELETED_WITH: &str = "deletedWith";

/// The deadline that deletes a row in the trash for good.
pub const PURGE: &str = "purge";

pub const MOVE_TO: &str = "moveTo";
pub const ANCESTORS: &str = "ancestors";
pub const SUBTREE: &str = "subtree";
pub const COPY: &str = "copy";

pub const CYCLE: &str = "cycle";
pub const TOO_DEEP: &str = "too_deep";
pub const OUT_OF_REACH: &str = "out_of_reach";
pub const TOO_MANY: &str = "too_many";
pub const PARENT_DELETED: &str = "parent_deleted";

/// The levels a tree may have when the config names no number, and the most
/// it may name.
pub const MAX_DEPTH: usize = 64;
pub const MOST_DEPTH: usize = 256;

/// The rows a delete, a copy or one purge takes when the config names no
/// number.
pub const MAX_ROWS: usize = 1000;

/// The rows `subtree` answers when its caller names no number.
const SUBTREE_ROWS: usize = 100;

/// The rows one read of a walk that reads to its end asks for.
const PAGE: usize = 1000;

/// More levels than a walk of the trash meets: rows deleted under a config
/// that let the tree be deeper are purged too.
const EVERY_LEVEL: u32 = 1_000_000;

const DAY_MS: i64 = 86_400_000;

fn file() -> &'static Value {
    static FILE: OnceLock<Value> = OnceLock::new();
    FILE.get_or_init(|| ajv::file(DECLARATION))
}

/// Tree's config, parsed.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct TreeConfig {
    /// The relation that holds a row's parent, as the config names it.
    pub parent: String,
    /// The own field that holds the parent's key.
    pub parent_field: String,
    /// Whether its keys are UUIDs, which a caller may write in either form.
    pub parent_uuid: bool,
    /// The id of the table's Ordered use, whose `within` is the parent.
    pub order: Option<String>,
    /// The own field `ancestors` and `subtree` answer beside an id.
    pub label: Option<String>,
    /// How many levels the tree may have, the top one counted.
    pub max_depth: usize,
    pub max_rows: usize,
    /// The days a deleted row stays in the trash; for good when `None`.
    pub purge_after_days: Option<i64>,
}

impl TreeConfig {
    /// Parses and checks a config as a type gives it: as the declaration's
    /// configSchema holds it, then the fields it names against the type's
    /// own fields and uses.
    pub fn parse(raw: &Value, target: &ConfigTarget<'_>) -> Result<TreeConfig, ConfigError> {
        let issues = ajv::config_issues(file(), raw);
        if !issues.is_empty() {
            return Err(ConfigError::Schema(issues));
        }
        let text = |name: &str| raw.get(name).and_then(Value::as_str).map(str::to_owned);
        let count = |name: &str, or: usize| {
            raw.get(name)
                .and_then(Value::as_u64)
                .map_or(or, |count| count as usize)
        };
        let type_name = target.type_name();
        let parent = text("parent").unwrap_or_default();
        let (parent_field, parent_uuid) = target
            .fields()
            .iter()
            .find(|field| {
                field.relation.as_ref().is_some_and(|relation| {
                    relation.name == parent && relation.type_name == type_name
                })
            })
            .map(|field| (field.name.clone(), holds_uuid(&field.type_name)))
            .ok_or_else(|| {
                format!(
                    "parent {parent} is no to-one relation of {type_name} to itself, so its rows have no tree"
                )
            })?;
        let label = text("label");
        if let Some(label) = &label {
            if !target.fields().iter().any(|field| field.name == *label) {
                return Err(format!("label {label} is no own field of {type_name}").into());
            }
        }
        let order = text("order");
        if let Some(order) = &order {
            let ordered = target
                .uses()
                .iter()
                .find(|entry| entry.behavior == ordered::NAME && entry.id() == order);
            let Some(ordered) = ordered else {
                return Err(format!("order {order} is no Ordered field of {type_name}").into());
            };
            let config = ordered.config_or_empty();
            let within = config.get("within").and_then(Value::as_str);
            if within != Some(parent.as_str()) && within != Some(parent_field.as_str()) {
                return Err(format!(
                    "order {order} is ordered within {}, not within {parent}: the rows under one parent have no order of their own",
                    within.unwrap_or("the whole table")
                )
                .into());
            }
        }
        Ok(TreeConfig {
            parent,
            parent_field,
            parent_uuid,
            order,
            label,
            max_depth: count("maxDepth", MAX_DEPTH),
            max_rows: count("maxRows", MAX_ROWS),
            purge_after_days: raw.pointer("/trash/purgeAfterDays").and_then(Value::as_i64),
        })
    }

    // parent_of is the key of the parent a row's own fields hold.
    fn parent_of(&self, own: &Map<String, Value>) -> Option<String> {
        self.key_named(own.get(&self.parent_field)?)
    }

    // key_named is the key of the row a value names, as the host has it.
    fn key_named(&self, value: &Value) -> Option<String> {
        key_of(value).map(|key| row_key(self.parent_uuid, key))
    }

    fn label_of(&self, own: &Map<String, Value>) -> Option<Value> {
        let label = own.get(self.label.as_ref()?)?;
        label.is_string().then(|| label.clone())
    }
}

/// Tree: a table's rows under one another, with no cycle, and a trash that
/// keeps what one delete took together.
#[derive(Clone, Copy, Debug, Default)]
pub struct Tree;

impl Behavior for Tree {
    type Config = TreeConfig;

    fn declaration(&self) -> Declaration {
        declared::declaration(DECLARATION)
    }

    fn parse_config(
        &self,
        raw: &Value,
        target: &ConfigTarget<'_>,
    ) -> Result<TreeConfig, ConfigError> {
        TreeConfig::parse(raw, target)
    }

    // See the module's header: it joins and leaves a table with rows, and
    // parent stays while there are rows.
    fn config_change(
        &self,
        cx: &ConfigCx<'_>,
        before: Option<&TreeConfig>,
        after: Option<&TreeConfig>,
    ) -> Hook<Option<String>> {
        let (Some(before), Some(after)) = (before, after) else {
            return Ok(None);
        };
        if before.parent_field == after.parent_field || !cx.has_rows()? {
            return Ok(None);
        }
        Ok(Some(format!(
            "the instances are a tree by {}, which stays while there are instances: by {} they are another tree, which nothing has held to have no cycle",
            before.parent, after.parent
        )))
    }

    fn check_params(
        &self,
        _config: &TreeConfig,
        operation: &str,
        params: &Value,
    ) -> Vec<SchemaIssue> {
        ajv::params_issues(file(), operation, params)
    }

    // One guard holds every write of a parent: a create's, an update's,
    // moveTo's own among them, and the one a restore's caller names. What a
    // delete and a restore take is along's.
    fn guard(&self, view: &View<'_, TreeConfig>, request: &GuardRequest<'_>) -> Hook<Option<Veto>> {
        let config = view.config();
        match request {
            GuardRequest::Create { own, .. } => match config.parent_of(own) {
                Some(parent) => place(view, &parent, false),
                None => Ok(None),
            },
            GuardRequest::Update { after, .. } => {
                let parent = config.parent_of(after);
                if parent == config.parent_of(&view.own()) {
                    return Ok(None);
                }
                match parent {
                    Some(parent) => place(view, &parent, true),
                    None => {
                        view.lock(moves_lock(view))?;
                        Ok(None)
                    }
                }
            }
            GuardRequest::Restore { patch, after } if patch.contains_key(&config.parent_field) => {
                match config.parent_of(after) {
                    Some(parent) => match chain(view, &parent)? {
                        Chain::Live(_) => Ok(None),
                        Chain::Meets => Ok(Some(cycle(view, &parent))),
                        Chain::Gone => gone(view, &parent).map(Some),
                    },
                    None => Ok(None),
                }
            }
            _ => Ok(None),
        }
    }

    fn operation(&self, cx: &Cx<'_, TreeConfig>, name: &str, params: &Value) -> Hook<Value> {
        match name {
            MOVE_TO => move_to(cx, params),
            ANCESTORS => ancestors(cx),
            SUBTREE => subtree(cx, params),
            COPY => copy(cx, params),
            _ => Err(cx.defect(format!("it declares no operation {name}"))),
        }
    }

    fn along(&self, cx: &Cx<'_, TreeConfig>, what: AlongOf) -> Hook<Along> {
        match what {
            AlongOf::Delete => delete(cx),
            AlongOf::Restore => restore(cx),
            AlongOf::Purge => purge(cx),
            _ => Ok(Along::default()),
        }
    }

    // The row the caller deleted goes for good after its days in the trash.
    // One taken along goes with it.
    fn after_change(&self, cx: &Cx<'_, TreeConfig>, change: &Change<'_>) -> Hook<()> {
        if let (Change::Delete, Some(days)) = (change, cx.config().purge_after_days) {
            if cx.get(DELETED_WITH).is_none() {
                cx.arm(PURGE, cx.now() + days * DAY_MS, Value::Null)?;
            }
        }
        Ok(())
    }
}

// ---- asking for several things at once ----

// Asked goes on past the answers the host has not given, so that all a hook
// asks for is asked in one round, and gives back the first of them.
#[derive(Default)]
struct Asked(Option<Stop>);

impl Asked {
    fn take<T>(&mut self, answer: Hook<T>) -> Hook<Option<T>> {
        match answer {
            Ok(value) => Ok(Some(value)),
            Err(stop) if stop.is_waiting() => {
                self.0.get_or_insert(stop);
                Ok(None)
            }
            Err(stop) => Err(stop),
        }
    }

    fn done(&mut self) -> Hook<()> {
        self.0.take().map_or(Ok(()), Err)
    }
}

fn moves_lock(view: &View<'_, TreeConfig>) -> String {
    format!("{NAME}/{}/moves", view.type_name())
}

fn row_lock(view: &View<'_, TreeConfig>, key: &str) -> String {
    format!("{NAME}/{}/{key}", view.type_name())
}

// ---- a row's place ----

// What is above a place under a parent.
enum Chain {
    // The parent is live: how many levels lead down to it, itself counted.
    Live(usize),
    // The walk up from the parent meets the row itself, or a row twice.
    Meets,
    // The parent is not a live row.
    Gone,
}

// chain walks up from a parent. A row the run created (a copy's, or another
// behavior's children) is in no host yet, so the walk goes over those a row
// at a time, and asks the host for all that is above the first it holds.
fn chain(view: &View<'_, TreeConfig>, parent: &str) -> Hook<Chain> {
    let config = view.config();
    let type_name = view.type_name();
    let mut met: BTreeSet<String> = view.key().map(str::to_owned).into_iter().collect();
    let mut levels = 0;
    let mut at = parent.to_owned();
    loop {
        if !met.insert(at.clone()) {
            return Ok(Chain::Meets);
        }
        levels += 1;
        let mut asked = Asked::default();
        let row = asked.take(view.row_of(type_name, &at))?;
        if let Some(Some(row)) = row.as_ref().filter(|row| is_new(row.as_ref())) {
            match config.parent_of(&row.own) {
                Some(next) => at = next,
                None => return Ok(Chain::Live(levels)),
            }
            continue;
        }
        let above = asked.take(view.read_above(
            type_name,
            &config.parent_field,
            &at,
            config.max_depth as u32,
            false,
        ))?;
        asked.done()?;
        if row.flatten().is_none() {
            return Ok(Chain::Gone);
        }
        for row in above.iter().flat_map(|above| &above.rows) {
            if !met.insert(row.key.clone()) {
                return Ok(Chain::Meets);
            }
            levels += 1;
        }
        return Ok(Chain::Live(levels));
    }
}

// A row the run created has no version yet.
fn is_new(row: Option<&superschematic_rules::Row>) -> bool {
    row.is_some_and(|row| row.version == 0)
}

fn cycle(view: &View<'_, TreeConfig>, parent: &str) -> Veto {
    let type_name = view.type_name();
    Veto::new(format!(
        "{type_name} {parent} is the row itself or below it: a row cannot be under itself"
    ))
    .with_code(CYCLE)
}

fn too_deep(view: &View<'_, TreeConfig>) -> Veto {
    let most = view.config().max_depth;
    Veto::new(format!(
        "it would be more than {most} levels deep, the most a tree of {} has",
        view.type_name()
    ))
    .with_code(TOO_DEEP)
    .with_details(Map::from_iter([("maxDepth".to_owned(), json!(most))]))
}

// gone is the answer for a parent that is not a live row: a veto for one in
// the trash, and not_found for none at all.
fn gone(view: &View<'_, TreeConfig>, parent: &str) -> Hook<Veto> {
    let type_name = view.type_name();
    if view.row_deleted(type_name, parent)?.is_none() {
        return Err(not_found(type_name, parent));
    }
    Ok(Veto::new(format!(
        "{type_name} {parent} is deleted: restore it first, or name another parent"
    ))
    .with_code(PARENT_DELETED))
}

fn not_found(type_name: &str, key: &str) -> Stop {
    Refusal::not_found(format!("{type_name} {key} not found")).into()
}

// place holds a row to a place under a parent, under its locks: a live
// parent, no cycle, and no more levels than the tree may have, for the rows
// below a row that moves too.
fn place(view: &View<'_, TreeConfig>, parent: &str, moves: bool) -> Hook<Option<Veto>> {
    if view.key() == Some(parent) {
        return Ok(Some(cycle(view, parent)));
    }
    let config = view.config();
    let type_name = view.type_name();
    let mut asked = Asked::default();
    // No other command knows a row this one created, so none is locked out
    // from under it.
    let found = asked.take(view.row_of(type_name, parent))?.flatten();
    if !is_new(found.as_ref()) {
        asked.take(view.lock(row_lock(view, parent)))?;
    }
    if moves {
        asked.take(view.lock(moves_lock(view)))?;
    }
    let above = asked.take(chain(view, parent))?;
    let own = view.key().filter(|_| moves);
    let held = match own {
        Some(key) => asked.take(view.read_above(
            type_name,
            &config.parent_field,
            key,
            config.max_depth as u32,
            false,
        ))?,
        None => None,
    };
    asked.done()?;
    let level = match above {
        Some(Chain::Live(levels)) => levels + 1,
        Some(Chain::Meets) => return Ok(Some(cycle(view, parent))),
        _ => return gone(view, parent).map(Some),
    };
    if level > config.max_depth {
        return Ok(Some(too_deep(view)));
    }
    // A row that goes no further down takes none of the rows below it down.
    if let (Some(key), Some(held)) = (own, held) {
        if level > held.rows.len() + 1 && !below_fits(view, key, config.max_depth - level)? {
            return Ok(Some(too_deep(view)));
        }
    }
    Ok(None)
}

// below_fits is whether no live row is more than `room` levels below a row.
// The walk is the nearest first, so the last row of a page is its farthest.
fn below_fits(view: &View<'_, TreeConfig>, key: &str, room: usize) -> Hook<bool> {
    let mut after = None;
    loop {
        let page = view.read_below(
            view.type_name(),
            &view.config().parent_field,
            key,
            room as u32 + 1,
            PAGE,
            after,
            Walk::default(),
        )?;
        let Some(last) = page.rows.last() else {
            return Ok(true);
        };
        if depth_of(last) > room {
            return Ok(false);
        }
        if !page.more {
            return Ok(true);
        }
        after = Some(Cursor::new(depth_of(last) as u32, &last.key));
    }
}

fn depth_of(row: &KeyedRow) -> usize {
    row.depth.unwrap_or_default() as usize
}

// ---- moveTo ----

// The row a move or a copy is put beside, and the Ordered operation that
// puts it there.
fn beside<'p>(
    cx: &Cx<'_, TreeConfig>,
    operation: &str,
    params: &'p Value,
) -> Hook<Option<(&'static str, &'p str)>> {
    let named = |name: &str| params.get(name).and_then(Value::as_str);
    let found = match (named("before"), named("after")) {
        (Some(_), Some(_)) => {
            return Err(Refusal::invalid_argument(format!(
                "{operation}: it takes before or after, not both"
            ))
            .into())
        }
        (Some(id), None) => Some((ordered::MOVE_BEFORE, id)),
        (None, Some(id)) => Some((ordered::MOVE_AFTER, id)),
        (None, None) => None,
    };
    if found.is_some() && cx.config().order.is_none() {
        return Err(Refusal::invalid_argument(format!(
            "{operation}: {}'s Tree names no order, so its rows have no place among the rows of their parent",
            cx.type_name()
        ))
        .into());
    }
    Ok(found)
}

// reach refuses a new parent the caller may not write. One it may not read is
// not found, live or deleted, as a read of it answers.
fn reach(cx: &Cx<'_, TreeConfig>, parent: &str) -> Hook<()> {
    let type_name = cx.type_name();
    let mut asked = Asked::default();
    let writable = asked.take(cx.row_of_to_write(type_name, parent))?;
    let readable = asked.take(cx.row_of_as_caller(type_name, parent))?;
    asked.done()?;
    if writable.flatten().is_some() {
        return Ok(());
    }
    if readable.flatten().is_none() {
        return Err(not_found(type_name, parent));
    }
    Err(cx.veto(
        Veto::new(format!(
            "the caller may read {type_name} {parent} and not edit it, so it may put no row under it"
        ))
        .with_code(OUT_OF_REACH),
    ))
}

fn move_to(cx: &Cx<'_, TreeConfig>, params: &Value) -> Hook<Value> {
    let config = cx.config();
    let beside = beside(cx, MOVE_TO, params)?;
    let parent = params
        .get("parent")
        .and_then(|parent| config.key_named(parent));
    let parent = parent.as_deref();
    let moves = config.parent_of(&cx.own()).as_deref() != parent;
    let order = config.order.as_deref();
    let position = || order.and_then(|order| cx.get_of(order, ordered::POSITION));
    let before = position();
    if moves {
        let mut asked = Asked::default();
        if let Some(parent) = parent {
            asked.take(reach(cx, parent))?;
        }
        let patch = [(config.parent_field.clone(), json!(parent))];
        asked.take(cx.update(&Value::Object(patch.into_iter().collect())))?;
        asked.done()?;
    }
    if let Some(order) = order {
        match beside {
            Some((operation, id)) => {
                cx.call(order, operation, &json!({ "id": id }))?;
            }
            None if moves => {
                cx.call(order, ordered::MOVE_TO_END, &json!({}))?;
            }
            None => {}
        }
    }
    let after = position();
    if !moves && before == after {
        cx.unchanged()?;
    }
    let mut result = json!({ "parent": parent });
    if let Some(position) = after {
        result["position"] = position;
    }
    Ok(result)
}

// ---- reading the tree ----

fn listed(config: &TreeConfig, row: &KeyedRow) -> Value {
    let mut out = json!({ "id": row.key });
    if let Some(label) = config.label_of(&row.row.own) {
        out["label"] = label;
    }
    out
}

fn ancestors(cx: &Cx<'_, TreeConfig>) -> Hook<Value> {
    let config = cx.config();
    let key = cx.key().unwrap_or_default();
    let above = cx.read_above(
        cx.type_name(),
        &config.parent_field,
        key,
        MOST_DEPTH as u32,
        true,
    )?;
    let mut met = BTreeSet::from([key]);
    let mut rows: Vec<Value> = above
        .rows
        .iter()
        .take_while(|row| met.insert(&row.key))
        .map(|row| listed(config, row))
        .collect();
    rows.reverse();
    Ok(json!({ "ancestors": rows }))
}

fn subtree(cx: &Cx<'_, TreeConfig>, params: &Value) -> Hook<Value> {
    let config = cx.config();
    let type_name = cx.type_name();
    let key = cx.key().unwrap_or_default();
    let count = |name: &str, or: usize| {
        params
            .get(name)
            .and_then(Value::as_u64)
            .map_or(or, |count| count as usize)
    };
    let after = match params.get("after").and_then(Value::as_str) {
        None => None,
        Some(after) => Some(cursor_of(after).ok_or_else(|| {
            Stop::from(Refusal::invalid_argument(format!(
                "{SUBTREE}: after is not the next of a page"
            )))
        })?),
    };
    let page = cx.read_below(
        type_name,
        &config.parent_field,
        key,
        count("depth", MOST_DEPTH) as u32,
        count("limit", SUBTREE_ROWS),
        after,
        Walk::readable(),
    )?;
    // The caller read the row itself and the rows of the page. Another parent
    // is on a page before, or is a row it may not read.
    let mut readable: BTreeMap<&str, bool> = page
        .rows
        .iter()
        .map(|row| (row.key.as_str(), true))
        .chain([(key, true)])
        .collect();
    let parents: Vec<Option<String>> = page
        .rows
        .iter()
        .map(|row| config.parent_of(&row.row.own))
        .collect();
    let mut asked = Asked::default();
    for parent in parents.iter().flatten() {
        if !readable.contains_key(parent.as_str()) {
            let found = asked.take(cx.row_of_as_caller(type_name, parent))?;
            readable.insert(parent, found.flatten().is_some());
        }
    }
    asked.done()?;
    let rows: Vec<Value> = page
        .rows
        .iter()
        .zip(&parents)
        .map(|(row, parent)| {
            let mut out = listed(config, row);
            out["depth"] = json!(depth_of(row));
            let position = config
                .order
                .as_ref()
                .and_then(|order| row.row.owned(order, ordered::POSITION));
            if let Some(position) = position.filter(|position| !position.is_null()) {
                out["position"] = position.clone();
            }
            if let Some(parent) = parent.as_deref().filter(|parent| readable[*parent]) {
                out["parent"] = json!(parent);
            }
            out
        })
        .collect();
    let mut result = json!({ "rows": rows });
    if let (true, Some(last)) = (page.more, page.rows.last()) {
        result["next"] = json!(format!("{}:{}", depth_of(last), last.key));
    }
    Ok(result)
}

fn cursor_of(after: &str) -> Option<Cursor> {
    let (depth, key) = after.split_once(':')?;
    let depth = depth.parse().ok()?;
    (!key.is_empty()).then(|| Cursor::new(depth, key))
}

// ---- the trash ----

fn too_many(cx: &Cx<'_, TreeConfig>, message: &str) -> Stop {
    let most = cx.config().max_rows;
    cx.veto(
        Veto::new(message)
            .with_code(TOO_MANY)
            .with_details(Map::from_iter([("maxRows".to_owned(), json!(most))])),
    )
}

// delete takes every live row below along, each under its lock. A walk of
// one row more than the most says there are too many, and reads as many
// levels, so no depth hides a row from it.
fn delete(cx: &Cx<'_, TreeConfig>) -> Hook<Along> {
    let config = cx.config();
    let type_name = cx.type_name();
    let key = cx.key().unwrap_or_default();
    let most = config.max_rows;
    let below = |walk| {
        cx.read_below(
            type_name,
            &config.parent_field,
            key,
            most as u32 + 1,
            most + 1,
            None,
            walk,
        )
    };
    let rows = &below(Walk::default())?.rows;
    if rows.len() > most {
        return Err(too_many(
            cx,
            &format!("more than {most} rows are below it, the most one delete takes: delete a part of them first"),
        ));
    }
    let mut asked = Asked::default();
    let keys: BTreeSet<&str> = rows
        .iter()
        .map(|row| row.key.as_str())
        .chain([key])
        .collect();
    for key in keys {
        asked.take(cx.lock(row_lock(cx, key)))?;
    }
    let writable = if rows.is_empty() {
        0
    } else {
        asked
            .take(below(Walk::writable()))?
            .map_or(0, |writable| writable.rows.len())
    };
    asked.done()?;
    if writable < rows.len() {
        return Err(cx.veto(
            Veto::new("it holds rows the caller may not edit, which its delete would take along")
                .with_code(OUT_OF_REACH),
        ));
    }
    let rows = rows
        .iter()
        .map(|row| AlongRow::new(&row.key, row.row.clone()).with(DELETED_WITH, key))
        .collect();
    Ok(Along {
        rows,
        ..Along::default()
    })
}

// deleted_below is every deleted row below the row that walk keeps, the
// nearest first.
fn deleted_below<'r>(cx: &Cx<'r, TreeConfig>, walk: Walk) -> Hook<Vec<&'r KeyedRow>> {
    let key = cx.key().unwrap_or_default();
    let mut rows: Vec<&KeyedRow> = Vec::new();
    loop {
        let after = rows
            .last()
            .map(|row| Cursor::new(depth_of(row) as u32, &row.key));
        let page = cx.read_below(
            cx.type_name(),
            &cx.config().parent_field,
            key,
            EVERY_LEVEL,
            PAGE,
            after,
            walk.of_deleted(),
        )?;
        rows.extend(&page.rows);
        if !page.more {
            return Ok(rows);
        }
    }
}

// restore brings back the rows the same delete took, reached through rows
// that come back, each one the caller may edit, and puts the row at the top
// when its parent is not live. The rows the caller may edit are read before
// the rows there are: a purge takes no lock, and one that took the rows
// between the two reads would leave rows that seem out of reach.
fn restore(cx: &Cx<'_, TreeConfig>) -> Hook<Along> {
    let config = cx.config();
    let key = cx.key().unwrap_or_default();
    let mark = cx.get(DELETED_WITH);
    let root = mark.as_ref().and_then(Value::as_str).unwrap_or(key);
    let parent = config.parent_of(&cx.own());
    let mut asked = Asked::default();
    if let Some(parent) = &parent {
        asked.take(cx.lock(row_lock(cx, parent)))?;
    }
    asked.take(cx.lock(moves_lock(cx)))?;
    let above = match &parent {
        Some(parent) => asked.take(chain(cx, parent))?,
        None => None,
    };
    let writable = asked
        .take(deleted_below(cx, Walk::writable()))?
        .unwrap_or_default();
    let below = asked
        .take(deleted_below(cx, Walk::default()))?
        .unwrap_or_default();
    asked.done()?;

    let mut back = BTreeSet::from([key.to_owned()]);
    let mut height = 0;
    let mut along = Along::default();
    for row in below {
        let held = row.row.owned(cx.use_id(), DELETED_WITH);
        let under = config.parent_of(&row.row.own);
        if held.and_then(Value::as_str) == Some(root)
            && under.is_some_and(|under| back.contains(&under))
        {
            back.insert(row.key.clone());
            height = height.max(depth_of(row));
            along
                .rows
                .push(AlongRow::new(&row.key, row.row.clone()).with(DELETED_WITH, Value::Null));
        }
    }
    let writable: BTreeSet<&str> = writable.iter().map(|row| row.key.as_str()).collect();
    if along
        .rows
        .iter()
        .any(|row| !writable.contains(row.key.as_str()))
    {
        return Err(cx.veto(
            Veto::new(
                "its delete took rows the caller may not edit, which its restore would bring back",
            )
            .with_code(OUT_OF_REACH),
        ));
    }
    let levels = match (&parent, above) {
        (Some(parent), Some(Chain::Meets)) => return Err(cx.veto(cycle(cx, parent))),
        (Some(_), Some(Chain::Live(levels))) => levels,
        // The guard refused a parent the caller named that is not live, so
        // this one is the parent the row had.
        (Some(_), _) => {
            along.patch.insert(config.parent_field.clone(), Value::Null);
            0
        }
        (None, _) => 0,
    };
    if levels + 1 + height > config.max_depth {
        return Err(cx.veto(too_deep(cx)));
    }
    if mark.is_some() {
        along.set.insert(DELETED_WITH.to_owned(), Value::Null);
    }
    Ok(along)
}

// purge takes every deleted row below, whatever its mark, since each points
// at one that goes. More than the most: the deepest go now, which no row
// points at, and the row stays and comes due again at once.
fn purge(cx: &Cx<'_, TreeConfig>) -> Hook<Along> {
    let below = deleted_below(cx, Walk::default())?;
    let mut along = Along::default();
    let over = below.len().saturating_sub(cx.config().max_rows);
    if over > 0 {
        along.stays = true;
        cx.arm(PURGE, cx.now(), Value::Null)?;
    }
    along.rows = below[over..]
        .iter()
        .map(|row| AlongRow::new(&row.key, row.row.clone()))
        .collect();
    Ok(along)
}

// ---- copy ----

fn copy(cx: &Cx<'_, TreeConfig>, params: &Value) -> Hook<Value> {
    let config = cx.config();
    let type_name = cx.type_name();
    let key = cx.key().unwrap_or_default();
    let beside = beside(cx, COPY, params)?;
    let own = cx.own();
    let parent = match params.get("parent") {
        None => config.parent_of(&own),
        Some(parent) => config.key_named(parent),
    };
    let deep = params.get("deep") == Some(&Value::Bool(true));
    let mut asked = Asked::default();
    if let Some(parent) = &parent {
        asked.take(reach(cx, parent))?;
    }
    let below = if deep {
        let most = config.max_rows;
        asked
            .take(cx.read_below(
                type_name,
                &config.parent_field,
                key,
                most as u32,
                most,
                None,
                Walk::readable(),
            ))?
            .map(|below| below.rows.as_slice())
            .unwrap_or_default()
    } else {
        &[]
    };
    asked.done()?;
    if below.len() >= config.max_rows {
        return Err(too_many(
            cx,
            &format!(
                "the row and those below it are more than {} rows, the most one copy makes",
                config.max_rows
            ),
        ));
    }

    // Every row's copy has its key before the first is made, since a row may
    // name one that comes after it. A row under one that is not copied is
    // left out.
    let mut keys: HashMap<&str, String> = HashMap::new();
    keys.insert(key, child_key(&cx.new_key(COPY)?));
    let mut levels: Vec<Vec<&KeyedRow>> = Vec::new();
    for row in below {
        let under = config.parent_of(&row.row.own);
        if !under.is_some_and(|under| keys.contains_key(under.as_str())) {
            continue;
        }
        keys.insert(&row.key, child_key(&cx.new_key(COPY)?));
        let level = depth_of(row);
        levels.resize_with(levels.len().max(level), Vec::new);
        levels[level - 1].push(row);
    }
    let copies = Copies::new(cx, &keys)?;
    let made = &keys[key];
    cx.create_row(
        type_name,
        made,
        &copies.of(&own, parent.as_deref()),
        &Map::new(),
    )?;
    if let (Some(order), Some((operation, id))) = (&config.order, beside) {
        asked.take(cx.call_on(type_name, made, order, operation, &json!({ "id": id })))?;
    }
    // A level at a time, since a row is made under one that is there, and all
    // the rows of a level ask at once. Those of one parent are made in their
    // order, each at the end.
    for level in &mut levels {
        level.sort_by_cached_key(|row| {
            let position = config
                .order
                .as_ref()
                .and_then(|order| row.row.owned(order, ordered::POSITION))
                .and_then(Value::as_str)
                .map(str::to_owned);
            (position.is_none(), position, row.key.clone())
        });
        for row in level {
            let under = config.parent_of(&row.row.own).unwrap_or_default();
            let own = copies.of(&row.row.own, keys.get(under.as_str()).map(String::as_str));
            asked.take(cx.create_row(type_name, &keys[row.key.as_str()], &own, &Map::new()))?;
        }
        asked.done()?;
    }
    asked.done()?;
    Ok(json!({ "id": made, "copied": keys.len() }))
}

// Copies makes the own fields of a row's copy.
struct Copies<'k> {
    type_name: &'k str,
    parent_field: &'k str,
    left_out: BTreeSet<&'k str>,
    // The own field that names the row's owner, and who makes the copy.
    owner: Option<&'k str>,
    caller: &'k str,
    documents: Vec<(&'k str, Spec)>,
    keys: &'k HashMap<&'k str, String>,
}

impl<'k> Copies<'k> {
    fn new(cx: &Cx<'k, TreeConfig>, keys: &'k HashMap<&'k str, String>) -> Hook<Copies<'k>> {
        let type_name = cx.type_name();
        let Some(spec) = cx.read_spec(type_name)? else {
            return Err(cx.defect("the type of its own row has no spec"));
        };
        Ok(Copies {
            type_name,
            parent_field: &cx.config().parent_field,
            left_out: spec
                .fields
                .iter()
                .filter(|field| field.uncopied)
                .map(|field| field.name.as_str())
                .collect(),
            owner: spec
                .fields
                .iter()
                .find(|field| field.owner)
                .map(|field| field.name.as_str()),
            caller: &cx.caller().subject,
            documents: spec
                .fields
                .iter()
                .filter_map(|field| {
                    let spec = richtext::spec_of(field.schema.as_ref()?)?;
                    Some((field.name.as_str(), spec))
                })
                .collect(),
            keys,
        })
    }

    fn of(&self, own: &Map<String, Value>, parent: Option<&str>) -> Map<String, Value> {
        let mut out: Map<String, Value> = own
            .iter()
            .filter(|(name, value)| !value.is_null() && !self.left_out.contains(name.as_str()))
            .map(|(name, value)| (name.clone(), value.clone()))
            .collect();
        for (name, spec) in &self.documents {
            if let Some(value) = out.get_mut(*name) {
                let mut doc = Doc::of_json(value, spec);
                doc.blocks
                    .iter_mut()
                    .for_each(|block| self.block(block, spec));
                *value = richtext::value_of(&doc);
            }
        }
        // The copy belongs to who makes it. A caller with no subject leaves
        // the field out, as its create of a row would.
        if let Some(owner) = self.owner {
            out.remove(owner);
            if !self.caller.is_empty() {
                out.insert(owner.to_owned(), Value::from(self.caller));
            }
        }
        match parent {
            Some(parent) => out.insert(self.parent_field.to_owned(), Value::from(parent)),
            None => out.remove(self.parent_field),
        };
        out
    }

    // renamed is the copy's key where a reference names a copied row.
    fn renamed(&self, table: Option<&str>, key: Option<&Value>) -> Option<Value> {
        if table != Some(self.type_name) {
            return None;
        }
        self.keys.get(key?.as_str()?).cloned().map(Value::from)
    }

    fn rename(&self, attrs: &mut Map<String, Value>) {
        let table = attrs.get("table").and_then(Value::as_str);
        if let Some(copy) = self.renamed(table, attrs.get("key")) {
            attrs.insert("key".to_owned(), copy);
        }
    }

    // block points a block's references at the copies: a card's own
    // attributes, and the mentions and row links of its text, whose comment
    // marks go.
    fn block(&self, block: &mut Block, spec: &Spec) {
        for (attr, table) in spec.custom(&block.kind).iter().flat_map(|c| &c.refs) {
            if let Some(copy) = self.renamed(Some(table), block.attrs.get(attr)) {
                block.attrs.insert(attr.clone(), copy);
            }
        }
        match &mut block.body {
            Body::Nothing => {}
            Body::Blocks(children) => children
                .iter_mut()
                .for_each(|child| self.block(child, spec)),
            Body::Text(runs) => {
                let mut out: Vec<Inline> = Vec::with_capacity(runs.len());
                for mut run in std::mem::take(runs) {
                    run.marks
                        .retain(|mark, _| !matches!(mark, MarkKey::Comment(_)));
                    if let Some(attrs) = run.marks.get_mut(&MarkKey::RowLink) {
                        self.rename(attrs);
                    }
                    match run.piece {
                        // Runs a comment alone kept apart are one again.
                        Piece::Text(text) => {
                            superschematic_rules_document::model::push_text(
                                &mut out, &text, &run.marks,
                            );
                        }
                        Piece::Atom { kind, mut attrs } => {
                            if kind == "mention" {
                                self.rename(&mut attrs);
                            }
                            out.push(Inline {
                                piece: Piece::Atom { kind, attrs },
                                marks: run.marks,
                            });
                        }
                    }
                }
                *runs = out;
            }
        }
    }
}
