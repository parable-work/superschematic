//! Ordered, a table's rows in an order a person sets (#1316): a sheet's
//! rows, a board's cards, a playlist's tracks. A table carries it on a
//! field, `rank: Ordered<{ within? }>`, whose column holds the row's
//! position, an order key (D103's field form).
//!
//! Ordered is held to D103's test of a behavior and passes it. Its state is
//! its own: each row's position, and the lowest and the highest position
//! each group has given. Its rules say how that state changes: a create
//! takes the position after its group's last, a move takes one between two
//! neighbors, and nothing else writes a position (the core refuses an own
//! write of a field anchor's field). It recurs: wherever a person drags a
//! row. It is not a sort: a list sorts by a field's value, and no field's
//! value says where a person put a row.
//!
//! A position is an order key, the version graph's (D137,
//! [`crate::order_keys`]): a string that sorts by its bytes, with a key
//! between any two, so a move writes one row and never renumbers the rows
//! after it, and a table that later joins a version graph keeps its order.
//! A row put at an end takes a step past it, so the keys of rows appended
//! one after another stay five characters or fewer; a row put between two
//! takes the key halfway, a character more about every six moves into one
//! place.
//!
//! With `within`, an own field or a to-one relation of the table, the rows
//! are ordered within each of its values: a sheet's rows among themselves.
//! The rows whose field holds none are a group too. A row whose `within`
//! moves goes to the end of the group it joins, unless a move placed it
//! there in the same command (Tree's moveTo, #1360).
//!
//! A row restored after a soft delete (#1360) keeps its position, which
//! nothing gave another row while it was away, since a placement goes past
//! the ends its group ever gave or between two rows it holds. `arrange` and
//! a move between two rows may have given it since, and then the row takes
//! the key just after the row that holds it. Restored into another group, it
//! goes to that group's end.
//!
//! The operations of a row: `moveBefore` and `moveAfter` another row of its
//! group, `moveToStart` and `moveToEnd`. A move beside a row that would
//! leave the row where it is writes nothing, and so does a move to an end
//! by the row that holds the end its group last gave. `arrange`, of the
//! table, takes every row of one group in the order wanted and gives new
//! positions to the fewest: the longest run already in order keeps its
//! own. It places each row through `place`, a row operation that is its
//! own alone.
//!
//! The ends are the use's shared table `ends` (D103's step 4), one row per
//! group: `scope`, `*` for the whole table, `-` for the rows whose `within`
//! holds none, else `=` and the value; `first` and `last`, the lowest and
//! the highest position the group has given, which a delete leaves where
//! they were; and `moves`, how many placements it has made. Every placement
//! reads its group's row and writes it held to the version it read,
//! inserting it when there is none, so two placements in one group at once
//! never take one position: the second's write finds the row moved, and the
//! host runs it again from fresh state, as Numbering's counts do. A create
//! and a move to an end read that row alone. A move beside a row reads the
//! row named and its neighbor on the side the row moves to, one row the
//! host finds in the position's order (`ReadRequest::Neighbor`), and not
//! the group. `arrange` reads its group, a page at a time.
//!
//! configChange: Ordered can be added to a table with rows, which have no
//! position until a move or `arrange` gives them one, and a list reads them
//! last. It can be removed. While the table has rows `within` stays: the
//! positions were given within its groups, and two rows of two groups may
//! hold one.
//!
//! A write around the core (raw SQL of the position's column or the ends)
//! runs none of these rules.

use serde_json::{json, Map, Value};
use superschematic_rules::{
    key_of, Behavior, Change, Code, ConfigCx, ConfigError, ConfigTarget, Cx, Declaration,
    GuardRequest, Hook, Refusal, SchemaIssue, Veto, View,
};

use crate::declared;
use crate::order_keys::{self, is_order_key, keys, rearrange};
use crate::schema::{self, Issues};
use crate::subjects::{holds_uuid, row_key};

/// The behavior's name, as its declaration has it.
pub const NAME: &str = "Ordered";

/// Ordered's declaration, read in place: the copy `make behaviors` writes
/// of the one the compiler registers.
pub const DECLARATION: &str = include_str!("../declarations/Ordered.behavior.json");

/// The value field: the row's position, an order key.
pub const POSITION: &str = "position";

/// The shared table of each group's ends.
pub const ENDS: &str = "ends";

pub const MOVE_BEFORE: &str = "moveBefore";
pub const MOVE_AFTER: &str = "moveAfter";
pub const MOVE_TO_START: &str = "moveToStart";
pub const MOVE_TO_END: &str = "moveToEnd";
/// The row operation `arrange` places each row through.
pub const PLACE: &str = "place";
pub const ARRANGE: &str = "arrange";

/// The scope key of the whole table's group.
pub const WHOLE: &str = "*";

/// The scope key of the rows whose `within` holds none.
pub const NONE: &str = "-";

/// The most rows one `arrange` takes.
pub const MAX_ARRANGE: usize = 10_000;

/// What the configSchema holds `within` to.
const WITHIN_PATTERN: &str = "^[A-Za-z][A-Za-z0-9_]{0,63}$";

/// The longest id a parameter names a row by.
const MAX_ID_LENGTH: usize = 256;

/// Ordered's config, parsed.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct OrderedConfig {
    /// What the rows are ordered within, as the config names it: an own
    /// field or a to-one relation. One order for the table when `None`.
    pub within: Option<String>,
    /// The own field that holds it: the relation's key field for a
    /// relation.
    pub within_field: Option<String>,
    /// Whether it holds a UUID, which a caller may write in either form.
    pub within_uuid: bool,
    /// Whether the table's Tree has its rows under the same relation: a row
    /// its restore takes along comes back with the row its group is under,
    /// so the group holds no live row its position could meet (#1360).
    pub under_tree: bool,
}

impl OrderedConfig {
    /// Parses and checks a config as a type gives it: as the declaration's
    /// configSchema holds it, then `within` against the type's own fields
    /// and to-one relations.
    pub fn parse(raw: &Value, target: &ConfigTarget<'_>) -> Result<OrderedConfig, ConfigError> {
        let issues = config_issues(raw);
        if !issues.is_empty() {
            return Err(ConfigError::Schema(issues.into_issues()));
        }
        let within = raw.get("within").and_then(Value::as_str).map(str::to_owned);
        let within_field = match &within {
            Some(named) => Some(within_field(target, named)?),
            None => None,
        };
        let within_uuid = within_field.as_ref().is_some_and(|name| {
            let mut fields = target.fields().iter();
            fields.any(|field| field.name == *name && holds_uuid(&field.type_name))
        });
        let under_tree = within.is_some()
            && target.uses().iter().any(|entry| {
                entry.behavior == crate::tree::NAME
                    && entry
                        .config_or_empty()
                        .get("parent")
                        .and_then(Value::as_str)
                        == within.as_deref()
            });
        Ok(OrderedConfig {
            within,
            within_field,
            within_uuid,
            under_tree,
        })
    }
}

// within_field is the own field a config's within names: a to-one
// relation's key field by the relation's name, or an own field by its own.
fn within_field(target: &ConfigTarget<'_>, named: &str) -> Result<String, ConfigError> {
    let fields = target.fields();
    if let Some(field) = fields.iter().find(|field| {
        field
            .relation
            .as_ref()
            .is_some_and(|relation| relation.name == named)
    }) {
        return Ok(field.name.clone());
    }
    if fields.iter().any(|field| field.name == named) {
        return Ok(named.to_owned());
    }
    Err(format!(
        "within {named} is no own field and no to-one relation of {}, so its rows have no group to be ordered in",
        target.type_name()
    )
    .into())
}

/// Ordered: a table's rows in an order a person sets, a position each, a
/// key between any two.
#[derive(Clone, Copy, Debug, Default)]
pub struct Ordered;

impl Behavior for Ordered {
    type Config = OrderedConfig;

    // The declaration file names the value field, position, and the shared
    // table ends (D103's step 4).
    fn declaration(&self) -> Declaration {
        declared::declaration(DECLARATION)
    }

    fn parse_config(
        &self,
        raw: &Value,
        target: &ConfigTarget<'_>,
    ) -> Result<OrderedConfig, ConfigError> {
        OrderedConfig::parse(raw, target)
    }

    // See the module's header: it joins and leaves a table with rows, and
    // within stays while there are rows.
    fn config_change(
        &self,
        cx: &ConfigCx<'_>,
        before: Option<&OrderedConfig>,
        after: Option<&OrderedConfig>,
    ) -> Hook<Option<String>> {
        let (Some(before), Some(after)) = (before, after) else {
            return Ok(None);
        };
        if before.within == after.within || !cx.has_rows()? {
            return Ok(None);
        }
        let named = |config: &OrderedConfig| {
            config
                .within
                .as_ref()
                .map_or_else(|| "the whole table".to_owned(), |within| within.clone())
        };
        Ok(Some(format!(
            "the instances hold positions within {}, which stays while there are instances: within {} two of them may hold one position",
            named(before),
            named(after)
        )))
    }

    fn check_params(
        &self,
        _config: &OrderedConfig,
        operation: &str,
        params: &Value,
    ) -> Vec<SchemaIssue> {
        params_issues(operation, params).into_issues()
    }

    // place is arrange's own: a caller moves a row with the moves.
    fn guard(
        &self,
        view: &View<'_, OrderedConfig>,
        request: &GuardRequest<'_>,
    ) -> Hook<Option<Veto>> {
        let GuardRequest::Operation {
            use_id,
            operation: PLACE,
            caller,
            caller_type,
            ..
        } = request
        else {
            return Ok(None);
        };
        if *use_id != view.use_id() {
            return Ok(None);
        }
        if *caller == Some(view.use_id()) && *caller_type == Some(view.type_name()) {
            return Ok(None);
        }
        Err(Refusal::invalid_argument(format!(
            "{PLACE} is {ARRANGE}'s own: move a row with {MOVE_BEFORE}, {MOVE_AFTER}, {MOVE_TO_START} or {MOVE_TO_END}"
        ))
        .into())
    }

    // A create goes to the end of its group.
    fn initialize(&self, cx: &Cx<'_, OrderedConfig>, _params: &Value) -> Hook<()> {
        let group = Group::of(cx.config(), &cx.own());
        let position = to_end(cx, &group)?;
        cx.set(POSITION, position.as_str())
    }

    fn operation(&self, cx: &Cx<'_, OrderedConfig>, name: &str, params: &Value) -> Hook<Value> {
        match name {
            MOVE_BEFORE => beside(cx, params, Side::Before),
            MOVE_AFTER => beside(cx, params, Side::After),
            MOVE_TO_START => to_an_end(cx, Side::Before),
            MOVE_TO_END => to_an_end(cx, Side::After),
            PLACE => {
                let position = params
                    .get("position")
                    .and_then(Value::as_str)
                    .unwrap_or_default();
                cx.set(POSITION, position)?;
                Ok(json!({ "position": position }))
            }
            ARRANGE => arrange(cx, params),
            _ => Err(cx.defect(format!("it declares no operation {name}"))),
        }
    }

    // A row whose within moved joins another group, at its end, unless a
    // move of the same command placed it there. A restored row keeps its
    // place where it can.
    fn after_change(&self, cx: &Cx<'_, OrderedConfig>, change: &Change<'_>) -> Hook<()> {
        let restored = matches!(change, Change::Restore { .. });
        let before = match change {
            Change::Update { before, .. } | Change::Restore { before } => before,
            Change::Operation {
                before: Some(before),
                ..
            } => before,
            _ => return Ok(()),
        };
        let group = Group::of(cx.config(), &cx.own());
        if Group::of(cx.config(), before).scope == group.scope {
            return if restored {
                settle_back(cx, &group)
            } else {
                Ok(())
            };
        }
        // A row the command creates holds a position from its create, in the
        // group it was made in.
        if !restored && cx.version().is_some() && cx.wrote(POSITION) {
            return Ok(());
        }
        let position = to_end(cx, &group)?;
        cx.set(POSITION, position.as_str())
    }
}

// Whether the row's group is not the one the host has it in: the command
// moved its within, so the position it holds is of the group it left, and
// says nothing of its place in this one.
fn joined_in_this_run(cx: &Cx<'_, OrderedConfig>, group: &Group) -> Hook<bool> {
    if cx.config().within_field.is_none() || cx.version().is_none() {
        return Ok(false);
    }
    let held = cx.read_row(cx.type_name(), cx.key().unwrap_or_default())?;
    Ok(held.is_some_and(|row| Group::of(cx.config(), &row.own).scope != group.scope))
}

// settle_back keeps a restored row at its position in the group it was in,
// unless a live row took the position while it was away: then it takes the
// key just after that row. The group's ends widen to hold it, which arrange
// may have drawn in.
fn settle_back(cx: &Cx<'_, OrderedConfig>, group: &Group) -> Hook<()> {
    let Some(held) = position_of(cx) else {
        return Ok(());
    };
    if cx.config().under_tree && cx.taken_along() {
        return Ok(());
    }
    let own_key = cx.key().unwrap_or_default();
    // The key that follows a position directly is the position and a 0, so
    // the nearest row before that one holds the position or a lower one.
    let next = format!("{held}0");
    let found = neighbor_of(cx, group, &next, Side::Before, own_key);
    let ends = ends(cx, group);
    let (found, (first, last)) = (found?, ends?);
    if found.as_deref() == Some(held.as_str()) {
        let after = neighbor_of(cx, group, &held, Side::After, own_key)?;
        let position = between(cx, Some(&held), after.as_deref())?;
        note(cx, group, &[position.as_str()], false)?;
        return cx.set(POSITION, position.as_str());
    }
    let inside = first.is_some_and(|first| first <= held) && last.is_some_and(|last| held <= last);
    if inside {
        return Ok(());
    }
    note(cx, group, &[held.as_str()], false)
}

// A group of rows ordered among themselves: its key in the ends, and what
// its rows' own fields hold, which a read of them asks by.
struct Group {
    scope: String,
    equal: Map<String, Value>,
}

impl Group {
    fn of(config: &OrderedConfig, own: &Map<String, Value>) -> Group {
        match &config.within_field {
            None => Group::whole(),
            Some(field) => Group::holding(config, field, own.get(field)),
        }
    }

    fn whole() -> Group {
        Group {
            scope: WHOLE.to_owned(),
            equal: Map::new(),
        }
    }

    // The group of the rows whose field holds a value, or none.
    fn holding(config: &OrderedConfig, field: &str, value: Option<&Value>) -> Group {
        let value = value.filter(|value| !value.is_null()).map(|value| {
            let uuid = value.as_str().filter(|_| config.within_uuid);
            uuid.map_or_else(|| value.clone(), |key| row_key(true, key.to_owned()).into())
        });
        let scope = match &value {
            None => NONE.to_owned(),
            Some(value) => format!("={}", key_of(value).unwrap_or_else(|| value.to_string())),
        };
        let equal = [(field.to_owned(), value.unwrap_or(Value::Null))]
            .into_iter()
            .collect();
        Group { scope, equal }
    }
}

#[derive(Clone, Copy, PartialEq, Eq)]
enum Side {
    Before,
    After,
}

// A row's key and the position it holds.
type Placed = (String, Option<String>);

// The rows of a group as the host holds them, each with its position, in
// key order, a page at a time: at most `most`, and whether there were more.
fn rows_of(cx: &Cx<'_, OrderedConfig>, group: &Group, most: usize) -> Hook<(Vec<Placed>, bool)> {
    let (type_name, use_id) = (cx.type_name(), cx.use_id());
    let mut out = Vec::new();
    let mut after: Option<String> = None;
    loop {
        let page = cx.read_rows(type_name, &group.equal, &[], after.as_deref())?;
        for candidate in &page.rows {
            if out.len() == most {
                return Ok((out, true));
            }
            let position = candidate
                .row
                .owned(use_id, POSITION)
                .and_then(Value::as_str)
                .filter(|position| is_order_key(position))
                .map(str::to_owned);
            out.push((candidate.key.clone(), position));
        }
        match (page.more, page.rows.last()) {
            (true, Some(last)) => after = Some(last.key.clone()),
            _ => return Ok((out, false)),
        }
    }
}

// The lowest and the highest position a group's rows hold, the row of the
// command aside: what a group with no ends row yet is read for.
fn held_ends(cx: &Cx<'_, OrderedConfig>, group: &Group) -> Hook<(Option<String>, Option<String>)> {
    let own = cx.key();
    let (rows, _) = rows_of(cx, group, usize::MAX)?;
    let positions = || {
        rows.iter()
            .filter(|(key, _)| Some(key.as_str()) != own)
            .filter_map(|(_, position)| position.clone())
    };
    Ok((positions().min(), positions().max()))
}

// note writes a group's ends row with the positions a placement gave: held
// to the version it was read at, or inserted, so two placements in one
// group never run past each other. exact replaces the ends (arrange);
// otherwise they only widen.
fn note(cx: &Cx<'_, OrderedConfig>, group: &Group, given: &[&str], exact: bool) -> Hook<()> {
    let held = cx.shared_row(ENDS, &group.scope)?;
    let text = |field: &str| {
        held.as_ref()
            .and_then(|row| row.value(field))
            .and_then(Value::as_str)
            .filter(|_| !exact)
            .map(str::to_owned)
    };
    let lowest = given.iter().copied().min();
    let highest = given.iter().copied().max();
    let first = match (text("first"), lowest) {
        (Some(first), Some(lowest)) if lowest < first.as_str() => Some(lowest.to_owned()),
        (Some(first), _) => Some(first),
        (None, lowest) => lowest.map(str::to_owned),
    };
    let last = match (text("last"), highest) {
        (Some(last), Some(highest)) if highest > last.as_str() => Some(highest.to_owned()),
        (Some(last), _) => Some(last),
        (None, highest) => highest.map(str::to_owned),
    };
    let moves = held
        .as_ref()
        .and_then(|row| row.value("moves"))
        .and_then(Value::as_i64)
        .unwrap_or(0);
    let mut values = Map::new();
    values.insert("first".into(), first.map_or(Value::Null, Value::from));
    values.insert("last".into(), last.map_or(Value::Null, Value::from));
    values.insert("moves".into(), Value::from(moves + 1));
    match held {
        Some(row) => cx.update_shared(ENDS, &group.scope, row.version, values),
        None => cx.insert_shared(ENDS, &group.scope, values),
    }
}

// The ends a placement at an end reads: the group's ends row, or its rows
// where it has none yet.
fn ends(cx: &Cx<'_, OrderedConfig>, group: &Group) -> Hook<(Option<String>, Option<String>)> {
    let Some(row) = cx.shared_row(ENDS, &group.scope)? else {
        return held_ends(cx, group);
    };
    let text = |field: &str| row.value(field).and_then(Value::as_str).map(str::to_owned);
    Ok((text("first"), text("last")))
}

// to_end takes the position after a group's last and notes it.
fn to_end(cx: &Cx<'_, OrderedConfig>, group: &Group) -> Hook<String> {
    let (_, last) = ends(cx, group)?;
    let position = past(cx, Side::After, last.as_deref())?;
    note(cx, group, &[position.as_str()], false)?;
    Ok(position)
}

// The key between two positions, or a conflict where none lies between
// them, which only positions written around the core leave.
fn between(cx: &Cx<'_, OrderedConfig>, before: Option<&str>, after: Option<&str>) -> Hook<String> {
    match keys(before, after, 1).and_then(|mut made| made.pop()) {
        Some(position) => Ok(position),
        None => Err(Refusal::new(
            Code::Conflict,
            format!(
                "no position lies between {} and {}: {ARRANGE} the {} rows to give them positions apart",
                before.unwrap_or("the start"),
                after.unwrap_or("the end"),
                cx.type_name()
            ),
        )
        .into()),
    }
}

// The key past a group's end: a step beyond it, so the rows put at an end
// one after another hold short keys ([`order_keys::after`]).
fn past(cx: &Cx<'_, OrderedConfig>, side: Side, end: Option<&str>) -> Hook<String> {
    let made = match side {
        Side::Before => order_keys::before(end),
        Side::After => order_keys::after(end),
    };
    match (made, side) {
        (Some(position), _) => Ok(position),
        (None, Side::Before) => between(cx, None, end),
        (None, Side::After) => between(cx, end, None),
    }
}

fn position_of(view: &View<'_, OrderedConfig>) -> Option<String> {
    view.get(POSITION)
        .and_then(|position| position.as_str().map(str::to_owned))
        .filter(|position| is_order_key(position))
}

// moveToStart and moveToEnd: the position past the group's end, unless the
// row holds that end already.
fn to_an_end(cx: &Cx<'_, OrderedConfig>, side: Side) -> Hook<Value> {
    let group = Group::of(cx.config(), &cx.own());
    let (first, last) = ends(cx, &group)?;
    let held = position_of(cx);
    let end = if side == Side::Before { &first } else { &last };
    if held.is_some() && held == *end && !joined_in_this_run(cx, &group)? {
        cx.unchanged()?;
        return Ok(json!({ "position": held }));
    }
    let position = past(cx, side, end.as_deref())?;
    note(cx, &group, &[position.as_str()], false)?;
    cx.set(POSITION, position.as_str())?;
    Ok(json!({ "position": position }))
}

// moveBefore and moveAfter: the position between the row named and its
// neighbor on the side the row moves to, unless the row is there already.
fn beside(cx: &Cx<'_, OrderedConfig>, params: &Value, side: Side) -> Hook<Value> {
    let operation = if side == Side::Before {
        MOVE_BEFORE
    } else {
        MOVE_AFTER
    };
    let (type_name, own_key) = (cx.type_name(), cx.key().unwrap_or_default());
    let id = params.get("id").and_then(Value::as_str).unwrap_or_default();
    if id == own_key {
        return Err(Refusal::invalid_argument(format!(
            "{operation}: {type_name} {id} is the row itself"
        ))
        .into());
    }
    let Some(target) = cx.row_of(type_name, id)? else {
        return Err(Refusal::not_found(format!("{type_name} {id} not found")).into());
    };
    let config = cx.config();
    let group = Group::of(config, &cx.own());
    if let (Some(field), Some(within)) = (&config.within_field, &config.within) {
        if Group::holding(config, field, target.own.get(field)).scope != group.scope {
            return Err(Refusal::invalid_argument(format!(
                "{operation}: {type_name} {id} is of another {within}: rows are ordered within one"
            ))
            .into());
        }
    }
    let Some(beside) = target
        .owned(cx.use_id(), POSITION)
        .and_then(Value::as_str)
        .filter(|position| is_order_key(position))
    else {
        return Err(Refusal::new(
            Code::Conflict,
            format!(
                "{operation}: {type_name} {id} has no position yet: {ARRANGE} gives every row of its group one"
            ),
        )
        .into());
    };
    let neighbor = neighbor_of(cx, &group, beside, side, own_key)?;
    let neighbor = neighbor.as_deref();
    let (low, high) = match side {
        Side::Before => (neighbor, Some(beside)),
        Side::After => (Some(beside), neighbor),
    };
    let held = position_of(cx).filter(|held| {
        low.is_none_or(|low| low < held.as_str()) && high.is_none_or(|high| held.as_str() < high)
    });
    let joined = joined_in_this_run(cx, &group)?;
    if let (Some(held), false) = (&held, joined) {
        cx.unchanged()?;
        return Ok(json!({ "position": held }));
    }
    let position = between(cx, low, high)?;
    note(cx, &group, &[position.as_str()], false)?;
    cx.set(POSITION, position.as_str())?;
    Ok(json!({ "position": position }))
}

// The position of the neighbor of a position, on one side, among the
// group's rows other than the row that moves: one row the host reads in the
// position's order, where the group's rows were read for it before (#1316).
// A row that holds what is no order key (a write around the core) is no
// neighbor, as it was none among the group's rows, so the read goes on past
// it. A row the host answers that is not on the side asked would place the
// row wrongly, and is refused.
fn neighbor_of(
    cx: &Cx<'_, OrderedConfig>,
    group: &Group,
    beside: &str,
    side: Side,
    own_key: &str,
) -> Hook<Option<String>> {
    let (type_name, use_id) = (cx.type_name(), cx.use_id());
    let toward = match side {
        Side::Before => superschematic_rules::Side::Before,
        Side::After => superschematic_rules::Side::After,
    };
    let mut from = beside.to_owned();
    loop {
        let found = cx.read_neighbor(
            type_name,
            use_id,
            POSITION,
            &group.equal,
            &Value::String(from.clone()),
            toward,
            &[own_key],
        )?;
        let Some(found) = found else {
            return Ok(None);
        };
        let held = found.row.owned(use_id, POSITION).and_then(Value::as_str);
        let past = held.is_some_and(|held| match side {
            Side::Before => held < from.as_str(),
            Side::After => held > from.as_str(),
        });
        let Some(held) = held.filter(|_| past && found.key != own_key) else {
            return Err(Refusal::internal(format!(
                "{type_name} {}: the row read as the neighbor of position {from} is not on that side of it",
                found.key
            ))
            .into());
        };
        if is_order_key(held) {
            return Ok(Some(held.to_owned()));
        }
        from = held.to_owned();
    }
}

// arrange: every row of one group in the order wanted, the fewest given a
// new position, each through place.
fn arrange(cx: &Cx<'_, OrderedConfig>, params: &Value) -> Hook<Value> {
    let config = cx.config();
    let type_name = cx.type_name();
    let group = match (&config.within_field, &config.within, params.get("within")) {
        (None, _, None) => Group::whole(),
        (None, _, Some(_)) => {
            return Err(Refusal::invalid_argument(format!(
                "{ARRANGE}: {type_name}'s rows are ordered in one group, so it takes no within"
            ))
            .into())
        }
        (Some(field), _, Some(value)) => Group::holding(config, field, Some(value)),
        (Some(_), within, None) => {
            return Err(Refusal::invalid_argument(format!(
                "{ARRANGE}: {type_name}'s rows are ordered within {}, so it takes within, the group to arrange (null for the rows that hold none)",
                within.as_deref().unwrap_or_default()
            ))
            .into())
        }
    };
    let ids: Vec<&str> = params
        .get("ids")
        .and_then(Value::as_array)
        .map(|ids| ids.iter().filter_map(Value::as_str).collect())
        .unwrap_or_default();
    let (rows, more) = rows_of(cx, &group, MAX_ARRANGE)?;
    if more {
        return Err(Refusal::invalid_argument(format!(
            "{ARRANGE}: the group holds more than {MAX_ARRANGE} rows of {type_name}, the most it takes: move its rows one at a time"
        ))
        .into());
    }
    let positions: Map<String, Value> = rows
        .iter()
        .map(|(key, position)| {
            (
                key.clone(),
                position.clone().map_or(Value::Null, Value::from),
            )
        })
        .collect();
    let mut seen = std::collections::BTreeSet::new();
    for id in &ids {
        if !positions.contains_key(*id) {
            return Err(Refusal::invalid_argument(format!(
                "{ARRANGE}: {type_name} {id} is no row of the group"
            ))
            .into());
        }
        if !seen.insert(*id) {
            return Err(Refusal::invalid_argument(format!(
                "{ARRANGE}: {type_name} {id} is listed more than once"
            ))
            .into());
        }
    }
    if let Some((missing, _)) = rows.iter().find(|(key, _)| !seen.contains(key.as_str())) {
        return Err(Refusal::invalid_argument(format!(
            "{ARRANGE}: the group's {type_name} {missing} is not listed; ids are every row of the group"
        ))
        .into());
    }
    let held: Vec<Option<&str>> = ids
        .iter()
        .map(|id| positions.get(*id).and_then(Value::as_str))
        .collect();
    let made = rearrange(&held);
    let now: Vec<&str> = held
        .iter()
        .zip(&made)
        .filter_map(|(held, made)| made.as_deref().or(*held))
        .collect();
    if made.iter().all(Option::is_none) {
        return Ok(json!({ "moved": [] }));
    }
    note(cx, &group, &now, true)?;
    let use_id = cx.use_id();
    let mut moved = Vec::new();
    for (id, position) in ids.iter().zip(&made) {
        let Some(position) = position else {
            continue;
        };
        cx.call_on(
            type_name,
            id,
            use_id,
            PLACE,
            &json!({ "position": position }),
        )?;
        moved.push(json!({ "id": id, "position": position }));
    }
    Ok(json!({ "moved": moved }))
}

// ---- the configSchema and the paramsSchemas, in ajv's words ----

fn config_issues(raw: &Value) -> Issues {
    let mut issues = Issues::default();
    let Some(config) = raw.as_object() else {
        issues.push("", "type", "must be object");
        return issues;
    };
    for key in config.keys().filter(|key| key.as_str() != "within") {
        issues.push(
            "",
            "additionalProperties",
            format!("unknown key {}", schema::quoted(key)),
        );
    }
    match config.get("within") {
        None => {}
        Some(Value::String(within)) => {
            if !is_within(within) {
                issues.push(
                    "/within",
                    "pattern",
                    format!("must match pattern \"{WITHIN_PATTERN}\""),
                );
            }
        }
        Some(_) => issues.push("/within", "type", "must be string"),
    }
    issues
}

// is_within holds a within's name to WITHIN_PATTERN: an ASCII letter, then
// at most 63 letters, digits and underscores.
fn is_within(within: &str) -> bool {
    let mut chars = within.chars();
    chars
        .next()
        .is_some_and(|first| first.is_ascii_alphabetic())
        && within.len() <= 64
        && chars.all(|c| c.is_ascii_alphanumeric() || c == '_')
}

// params_issues lists what an operation's parameters break of its closed
// paramsSchema, in the behavior registry's words.
fn params_issues(operation: &str, params: &Value) -> Issues {
    let mut issues = Issues::default();
    let Some(given) = params.as_object() else {
        issues.push("", "type", "must be object");
        return issues;
    };
    let allowed: &[&str] = match operation {
        MOVE_BEFORE | MOVE_AFTER => &["id"],
        PLACE => &["position"],
        ARRANGE => &["ids", "within"],
        _ => &[],
    };
    for key in given.keys().filter(|key| !allowed.contains(&key.as_str())) {
        issues.push(
            "",
            "additionalProperties",
            format!("must NOT have additional properties: {key}"),
        );
    }
    match operation {
        MOVE_BEFORE | MOVE_AFTER => match given.get("id") {
            None => issues.push("", "required", "must have required property 'id'"),
            Some(id) => id_issues("/id", id, &mut issues),
        },
        PLACE => match given.get("position") {
            None => issues.push("", "required", "must have required property 'position'"),
            Some(Value::String(position)) => {
                if !is_order_key(position) {
                    issues.push(
                        "/position",
                        "pattern",
                        "must match pattern \"^[0-9A-Za-z]+$\"",
                    );
                }
            }
            Some(_) => issues.push("/position", "type", "must be string"),
        },
        ARRANGE => match given.get("ids") {
            None => issues.push("", "required", "must have required property 'ids'"),
            Some(Value::Array(ids)) => {
                if ids.len() > MAX_ARRANGE {
                    issues.push(
                        "/ids",
                        "maxItems",
                        format!("must NOT have more than {MAX_ARRANGE} items"),
                    );
                }
                for (index, id) in ids.iter().enumerate() {
                    id_issues(&format!("/ids/{index}"), id, &mut issues);
                }
            }
            Some(_) => issues.push("/ids", "type", "must be array"),
        },
        _ => {}
    }
    issues
}

fn id_issues(at: &str, id: &Value, issues: &mut Issues) {
    match id {
        Value::String(id) => {
            if schema::length(id) < 1 {
                issues.push(at, "minLength", "must NOT have fewer than 1 characters");
            }
            if schema::length(id) > MAX_ID_LENGTH {
                issues.push(
                    at,
                    "maxLength",
                    format!("must NOT have more than {MAX_ID_LENGTH} characters"),
                );
            }
        }
        _ => issues.push(at, "type", "must be string"),
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn a_group_is_keyed_by_what_within_holds() {
        let config = OrderedConfig {
            within: None,
            within_field: None,
            within_uuid: false,
            under_tree: false,
        };
        assert_eq!(Group::whole().scope, "*");
        assert_eq!(Group::holding(&config, "sheet", None).scope, "-");
        assert_eq!(
            Group::holding(&config, "sheet", Some(&Value::Null)).scope,
            "-"
        );
        assert_eq!(
            Group::holding(&config, "sheet", Some(&json!("s1"))).scope,
            "=s1"
        );
        assert_eq!(
            Group::holding(&config, "sheet", Some(&json!(7))).scope,
            "=7"
        );
        assert_eq!(
            Group::holding(&config, "done", Some(&json!(true))).scope,
            "=true"
        );
        assert_eq!(
            Group::holding(&config, "sheet", Some(&json!("s1"))).equal,
            json!({"sheet": "s1"}).as_object().cloned().unwrap()
        );
        assert_eq!(
            Group::holding(&config, "sheet", None).equal,
            json!({"sheet": null}).as_object().cloned().unwrap()
        );
        // One UUID is one group whichever way it is written, and only where
        // the field holds UUIDs (#1360).
        let hyphenated = json!("00000000-0000-0000-0000-00000000003e");
        let text = Group::holding(&config, "sheet", Some(&hyphenated));
        assert_eq!(text.scope, "=00000000-0000-0000-0000-00000000003e");
        let config = OrderedConfig {
            within_uuid: true,
            ..config
        };
        let uuid = Group::holding(&config, "sheet", Some(&hyphenated));
        assert_eq!(uuid.scope, "=10");
        assert_eq!(uuid.equal["sheet"], json!("10"));
    }

    #[test]
    fn a_within_is_held_to_its_pattern() {
        for within in ["sheet", "sheetId", "sheet_id", "S"] {
            assert!(is_within(within), "{within}");
        }
        for within in ["", "1sheet", "sheet-id", "sheet.id", &"a".repeat(65)] {
            assert!(!is_within(within), "{within}");
        }
    }
}
