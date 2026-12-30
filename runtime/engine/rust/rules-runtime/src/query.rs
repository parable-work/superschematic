//! The handler's reads in SQL (D117): a list's page, a unique key's holders
//! and the rows a delete reaches, each one query over the type's table, so
//! runtime mode reads the rows it answers and not every row of the type.
//!
//! Each answer is the handler's own over every row ([`superschematic_rules_handler::filter`]):
//! a field's value compared as its kind compares it (an instant by its
//! time, a UUID by its value, a number by its value, text by code point),
//! `ne` and `notIn` keeping a row whose field holds no value and every
//! other comparison leaving it out, a value that compares to nothing of
//! the field's kind matching nothing, a sort with no value last in either
//! direction and the key breaking ties in the first term's direction, and a
//! page after a cursor's sort values and key. A soft-deletable table's rows
//! are its live ones alone, a relation's target's too.
//!
//! A read made for a reader answers the rows whose audience admits it, of
//! the table and of each one its filter reaches ([`admits`], D156): the
//! condition is in the statement, so a page is full, and a group counts no
//! row the reader may not read.
//!
//! On Postgres each column is compared as its kind's type (`numeric`,
//! `timestamptz`, `uuid`, `boolean`, `jsonb`, and text under the `C`
//! collation, which orders by code point), with each parameter cast to it.
//! On SQLite a column holds what the store wrote, an instant as its
//! `toISOString` text and a UUID as its lowercase hyphenated text, both of
//! which order as their values do; text compares by `BINARY`, and `ilike`
//! and a JSON value's equality are the handler's own, as functions the
//! connection registers ([`ILIKE`], [`JSON_SAME`]).

use std::collections::BTreeMap;

use serde_json::{Map, Value};
use superschematic_rules::{Cursor, Refusal, Side};
use superschematic_rules_adapter::Convert;
use superschematic_rules_handler::aggregate::{self, Bucket, Group, Op, Plan};
use superschematic_rules_handler::audience::{self, Need, Reader, Unwritten};
use superschematic_rules_handler::document::{kind_of_ir, Kind, Model};
use superschematic_rules_handler::filter::{self, Cond, Order, Place, Sort};
use superschematic_rules_handler::values::{instant_of, iso_of, uuid_of};

use crate::db::{placeholder, quote};
use crate::record::{Served, Types};
use crate::values::{element_from_column, hyphenate, internal, own_to_column, Dialect};

/// The SQLite function a filter's `ilike` calls: whether its first argument
/// holds the second anywhere, as the handler's `ilike` reads the pattern.
pub(crate) const ILIKE: &str = "superschematic_ilike";

/// The SQLite function a JSON field's equality calls: whether two JSON
/// texts are one value as the handler compares them.
pub(crate) const JSON_SAME: &str = "superschematic_json_same";

/// The SQLite function an aggregate's bucket calls (#1318): the day, the
/// week or the month (its second argument) a date-time, read in the zone
/// its third argument names, or with no zone named a date, falls in, as
/// the handler's `bucket_of` reads it.
pub(crate) const BUCKET: &str = "superschematic_bucket";

/// A statement being written: its text's parameters, in order.
pub(crate) struct Statement {
    dialect: Dialect,
    pub(crate) params: Vec<Value>,
    aliases: usize,
}

const TRUE: &str = "(1 = 1)";
const FALSE: &str = "(1 = 0)";

/// A column of a row a statement reads, as its kind compares it.
#[derive(Clone)]
struct Operand {
    /// The column, qualified by its table's alias; `None` for a field the
    /// table holds no column of, which holds no value.
    column: Option<String>,
    kind: Kind,
}

impl Statement {
    pub(crate) fn new(dialect: Dialect) -> Self {
        Statement {
            dialect,
            params: Vec::new(),
            aliases: 0,
        }
    }

    pub(crate) fn alias(&mut self) -> String {
        let alias = format!("t{}", self.aliases);
        self.aliases += 1;
        alias
    }

    /// A text parameter, as it is.
    pub(crate) fn text(&mut self, value: impl Into<String>) -> String {
        self.bind(&Kind::Text, Value::String(value.into()))
    }

    /// A key of a kind in its column form, as the table's index compares
    /// it.
    pub(crate) fn key(&mut self, kind: &Kind, value: Value) -> String {
        if *kind == Kind::Uuid {
            return self.bind(kind, value);
        }
        self.params.push(value);
        placeholder(self.dialect, self.params.len())
    }

    /// A parameter of a value in its column form, cast to its kind's type
    /// on Postgres.
    fn bind(&mut self, kind: &Kind, value: Value) -> String {
        self.params.push(value);
        let at = placeholder(self.dialect, self.params.len());
        match self.dialect {
            Dialect::Sqlite => at,
            Dialect::Postgres => format!("{at}::{}", pg_type(kind)),
        }
    }

    /// A column as its kind compares and sorts it.
    fn typed(&self, kind: &Kind, column: &str) -> String {
        match self.dialect {
            Dialect::Sqlite => match kind {
                Kind::Text | Kind::Enum(_) | Kind::Date => format!("{column} COLLATE BINARY"),
                _ => column.to_owned(),
            },
            Dialect::Postgres => match kind {
                Kind::Text | Kind::Enum(_) | Kind::Date => {
                    format!("({column})::text COLLATE \"C\"")
                }
                kind => format!("({column})::{}", pg_type(kind)),
            },
        }
    }

    /// A column as an index over it orders it (#1316): text on Postgres
    /// under the `C` collation with no cast, which a column laid out so
    /// (an Ordered position) and its index already are, so the index
    /// answers a comparison and an order by this; any other as its kind
    /// compares it ([`Statement::typed`]).
    fn in_order(&self, kind: &Kind, column: &str) -> String {
        match (self.dialect, kind) {
            (Dialect::Postgres, Kind::Text) => format!("{column} COLLATE \"C\""),
            _ => self.typed(kind, column),
        }
    }

    /// Whether an operand equals a value in its column form.
    fn equals(&mut self, operand: &Operand, column: &str, value: Value) -> String {
        if operand.kind == Kind::Json && self.dialect == Dialect::Sqlite {
            let bound = self.bind(&operand.kind, value);
            return format!("{JSON_SAME}({column}, {bound})");
        }
        let bound = self.bind(&operand.kind, value);
        format!("{} = {bound}", self.typed(&operand.kind, column))
    }

    /// Whether a column holds a value as a unique index over it compares
    /// one (#1315): on Postgres the column as it is and the parameter read
    /// as the column's own type, so the index answers the read. A cast of
    /// the column, which [`Statement::equals`] writes so that every column
    /// of a kind compares one way, would leave the index unused and scan
    /// the table. A whole number is bound as one, which an integer column
    /// reads. SQLite's columns compare as they are stored either way.
    fn held(&mut self, operand: &Operand, column: &str, value: Value) -> String {
        if self.dialect == Dialect::Sqlite || operand.kind == Kind::Json {
            return self.equals(operand, column, value);
        }
        let value = match (&operand.kind, &value) {
            (Kind::Integer, Value::Number(number)) if !number.is_i64() && !number.is_u64() => {
                number
                    .as_f64()
                    .filter(|whole| whole.fract() == 0.0)
                    .map_or(value.clone(), |whole| Value::from(whole as i64))
            }
            _ => value,
        };
        self.params.push(value);
        format!(
            "{column} = {}",
            placeholder(self.dialect, self.params.len())
        )
    }
}

/// The Postgres type a kind's values compare as.
fn pg_type(kind: &Kind) -> &'static str {
    match kind {
        Kind::Number | Kind::Integer => "numeric",
        Kind::Bool => "boolean",
        Kind::Uuid => "uuid",
        Kind::DateTime => "timestamptz",
        Kind::Json | Kind::Object(_) => "jsonb",
        Kind::Text | Kind::Enum(_) | Kind::Date => "text",
    }
}

/// A value a filter, a cursor or a write gives, in the column form it
/// compares as for a field of a kind; `None` for one that compares to no
/// value of the kind, as the handler's comparison finds none: an instant
/// from its text or its epoch milliseconds, a UUID from either form, and a
/// number, a boolean or a text only from one.
fn comparable(kind: &Kind, value: &Value, dialect: Dialect) -> Option<Value> {
    match kind {
        Kind::Uuid => value
            .as_str()
            .and_then(uuid_of)
            .map(|n| Value::String(hyphenate(n))),
        Kind::DateTime => instant_of(value).and_then(iso_of).map(Value::String),
        Kind::Number | Kind::Integer => value.is_number().then(|| value.clone()),
        Kind::Bool => match (dialect, value) {
            (Dialect::Sqlite, Value::Bool(flag)) => Some(Value::from(i64::from(*flag))),
            (Dialect::Postgres, Value::Bool(_)) => Some(value.clone()),
            _ => None,
        },
        Kind::Text | Kind::Enum(_) | Kind::Date => value.is_string().then(|| value.clone()),
        // A JSON value is bound as its text, which SQLite's function and
        // Postgres's jsonb read.
        Kind::Json => Some(Value::String(value.to_string())),
        Kind::Object(_) => None,
    }
}

/// The column of a place of a served type's row, under an alias.
fn operand(served: &Served, alias: &str, place: &Place, kind: &Kind) -> Operand {
    let column = match place {
        Place::Key => Some(served.table.key.column.clone()),
        Place::Own(name) => served
            .own
            .iter()
            .find(|(field, _)| field.name == *name)
            .map(|(_, column)| column.column.clone()),
        Place::Owned(use_id, name) => served
            .table
            .uses
            .iter()
            .find(|used| used.id == *use_id)
            .and_then(|used| used.fields.iter().find(|field| field.name == *name))
            .map(|field| field.column.column.clone()),
    };
    Operand {
        column: column.map(|column| format!("{alias}.{}", quote(&column))),
        kind: kind.clone(),
    }
}

/// The condition a soft-deletable table's live rows meet, under an alias.
pub(crate) fn live(served: &Served, alias: &str) -> Option<String> {
    served
        .table
        .live
        .as_ref()
        .map(|live| format!("{alias}.{} IS NULL", quote(&live.column)))
}

/// The condition the rows a delete kept meet, under an alias (#1360).
/// `None` for a table whose rows a delete removes.
fn kept(served: &Served, alias: &str) -> Option<String> {
    served
        .table
        .live
        .as_ref()
        .map(|live| format!("{alias}.{} IS NOT NULL", quote(&live.column)))
}

/// The condition of the rows a reader may read, under an alias, as a
/// compiled repository writes it (`audienceConditions`): the resolved
/// audience is no value, where that is the reader's to read
/// ([`Reader::open`]), or lists one of the reader's ids, and an agent run's
/// row lets an agent in. A reader no part admits is held to no row, never
/// to no condition. `None` for a read held to no one and for a table whose
/// rows no audience holds the reader to.
pub(crate) fn admits(
    statement: &mut Statement,
    served: &Served,
    alias: &str,
    reader: Option<&Reader>,
) -> Result<Option<String>, Refusal> {
    admits_to(statement, served, alias, reader, &Need::Read)
}

/// The condition of the rows a reader reaches as `need` asks, as the
/// handler's `audience::reach` holds one row: every list the need compares
/// admits the reader, and a need to write is no agent run's on a row that
/// only lets one read (#1360).
pub(crate) fn admits_to(
    statement: &mut Statement,
    served: &Served,
    alias: &str,
    reader: Option<&Reader>,
    need: &Need,
) -> Result<Option<String>, Refusal> {
    let Some(reader) = reader.filter(|_| audience::holds(&served.model, reader)) else {
        return Ok(None);
    };
    // A share link with nobody signed in has no row of a table no link
    // opens (#1360).
    let Some(audience) = served
        .model
        .audience
        .as_ref()
        .filter(|audience| !reader.shut_out(audience.opens()))
    else {
        return Ok(Some(FALSE.to_owned()));
    };
    let column = |name: &str| {
        served
            .own
            .iter()
            .find(|(field, _)| field.name == name)
            .map(|(_, column)| format!("{alias}.{}", quote(&column.column)))
            .ok_or_else(|| {
                internal(format!(
                    "{} has no column of its audience's {name}",
                    served.table.type_name
                ))
            })
    };
    let opens = audience.opens();
    let ids: Vec<String> = reader
        .ids_on(opens)
        .into_iter()
        .map(|id| statement.bind(&Kind::Uuid, Value::String(id)))
        .collect();
    let ids = ids.join(", ");
    let mut conditions = Vec::new();
    for list in audience.lists(need) {
        let open = reader.open(opens, list == audience::EFFECTIVE_AUDIENCE);
        let list = column(&list)?;
        let named = match statement.dialect {
            Dialect::Postgres => format!("{list} && ARRAY[{ids}]"),
            Dialect::Sqlite => format!(
                "EXISTS (SELECT 1 FROM json_each({list}) AS named WHERE named.value IN ({ids}))"
            ),
        };
        conditions.push(match (ids.is_empty(), open) {
            (true, true) => format!("{list} IS NULL"),
            (true, false) => FALSE.to_owned(),
            (false, true) => format!("({list} IS NULL OR {named})"),
            (false, false) => named,
        });
    }
    // A list that says who reads a row, and no more who may change it, lets
    // nobody write (#1325).
    match audience.unwritten() {
        _ if !need.writes() => {}
        Unwritten::None => {}
        Unwritten::Inheriting => conditions.push(format!(
            "{} <> '{}'",
            column(audience::AUDIENCE)?,
            audience::INHERIT
        )),
        Unwritten::Every => conditions.push(FALSE.to_owned()),
    }
    if reader.agent {
        let agents = column(audience::EFFECTIVE_AGENTS)?;
        conditions.push(if need.writes() {
            format!("{agents} = '{}'", audience::AGENT_ACCESSES[0])
        } else {
            format!("{agents} <> 'none'")
        });
    }
    Ok(Some(if conditions.len() == 1 {
        conditions.remove(0)
    } else {
        all(conditions)
    }))
}

/// Whether the row a queue's message names is one a reader may read, as an
/// expression of the message's row; `None` for a table with no audience.
/// The parameters it binds are the statement's first.
pub(crate) fn readable(
    served: &Served,
    dialect: Dialect,
    row_key: &str,
    reader: &Reader,
) -> Result<Option<(String, Vec<Value>)>, Refusal> {
    let mut statement = Statement::new(dialect);
    let alias = statement.alias();
    let Some(admits) = admits(&mut statement, served, &alias, Some(reader))? else {
        return Ok(None);
    };
    let mut conditions = vec![format!(
        "{alias}.{} = {row_key}",
        quote(&served.table.key.column)
    )];
    conditions.extend(live(served, &alias));
    conditions.push(admits);
    Ok(Some((
        format!(
            "EXISTS (SELECT 1 FROM {} AS {alias} WHERE {})",
            quote(&served.table.table),
            conditions.join(" AND ")
        ),
        statement.params,
    )))
}

/// A key a queue's message holds as text, as its table's key column
/// compares it.
pub(crate) fn as_key(dialect: Dialect, kind: &Kind, column: &str) -> String {
    match (dialect, kind) {
        (Dialect::Postgres, kind) => format!("({column})::{}", pg_type(kind)),
        (Dialect::Sqlite, Kind::Number | Kind::Integer) => format!("CAST({column} AS NUMERIC)"),
        (Dialect::Sqlite, _) => column.to_owned(),
    }
}

fn all(conditions: Vec<String>) -> String {
    if conditions.is_empty() {
        TRUE.to_owned()
    } else {
        format!("({})", conditions.join(" AND "))
    }
}

/// A list's filter as one statement's conditions.
struct Filtering<'t> {
    types: &'t Types,
    /// Who reads: a row a relation names counts for a filter only when its
    /// audience admits them.
    reader: Option<&'t Reader>,
}

impl Filtering<'_> {
    fn conds(
        &self,
        statement: &mut Statement,
        served: &Served,
        alias: &str,
        conds: &[Cond],
    ) -> Result<String, Refusal> {
        let mut out = Vec::with_capacity(conds.len());
        for cond in conds {
            out.push(self.cond(statement, served, alias, cond)?);
        }
        Ok(all(out))
    }

    fn cond(
        &self,
        statement: &mut Statement,
        served: &Served,
        alias: &str,
        cond: &Cond,
    ) -> Result<String, Refusal> {
        let dialect = statement.dialect;
        Ok(match cond {
            Cond::Compare {
                place,
                kind,
                op,
                value,
            } => {
                let operand = operand(served, alias, place, kind);
                let held = comparable(kind, value, dialect);
                match (op.as_str(), &operand.column, held) {
                    // NULL compares as nothing, and ne keeps it (D112).
                    ("ne", None, _) | ("ne", _, None) => TRUE.to_owned(),
                    ("ne", Some(column), Some(value)) => {
                        let equal = statement.equals(&operand, column, value);
                        format!("({column} IS NULL OR NOT ({equal}))")
                    }
                    (_, None, _) | (_, _, None) => FALSE.to_owned(),
                    ("eq", Some(column), Some(value)) => {
                        format!("({})", statement.equals(&operand, column, value))
                    }
                    ("ilike", Some(column), Some(value)) => {
                        let bound = statement.bind(kind, value);
                        match dialect {
                            Dialect::Sqlite => format!("({ILIKE}({column}, {bound}) = 1)"),
                            Dialect::Postgres => {
                                format!("(({column})::text ILIKE ('%' || {bound} || '%'))")
                            }
                        }
                    }
                    (op, Some(column), Some(value)) => {
                        let sign = match op {
                            "gt" => ">",
                            "gte" => ">=",
                            "lt" => "<",
                            "lte" => "<=",
                            other => {
                                return Err(internal(format!(
                                "the filter compiled an operation the store takes none of: {other}"
                            )))
                            }
                        };
                        let bound = statement.bind(kind, value);
                        format!("({} {sign} {bound})", statement.typed(kind, column))
                    }
                }
            }
            Cond::Among {
                place,
                kind,
                values,
                negate,
            } => {
                let operand = operand(served, alias, place, kind);
                let held: Vec<Value> = values
                    .iter()
                    .filter_map(|value| comparable(kind, value, dialect))
                    .collect();
                match (&operand.column, held.is_empty(), negate) {
                    (None, _, false) | (_, true, false) => FALSE.to_owned(),
                    (None, _, true) | (_, true, true) => TRUE.to_owned(),
                    (Some(column), false, negate) => {
                        let any: Vec<String> = held
                            .into_iter()
                            .map(|value| statement.equals(&operand, column, value))
                            .collect();
                        let any = format!("({})", any.join(" OR "));
                        if *negate {
                            format!("({column} IS NULL OR NOT {any})")
                        } else {
                            any
                        }
                    }
                }
            }
            Cond::Null { place, null } => {
                let operand = operand(served, alias, place, &Kind::Json);
                match (place, &operand.column) {
                    (Place::Key, _) => if *null { FALSE } else { TRUE }.to_owned(),
                    (_, None) => if *null { TRUE } else { FALSE }.to_owned(),
                    (_, Some(column)) if *null => format!("({column} IS NULL)"),
                    (_, Some(column)) => format!("({column} IS NOT NULL)"),
                }
            }
            Cond::Through {
                member,
                target,
                conds,
            } => {
                let Some(column) = served
                    .own
                    .iter()
                    .find(|(field, _)| field.name == *member)
                    .map(|(_, column)| format!("{alias}.{}", quote(&column.column)))
                else {
                    return Ok(FALSE.to_owned());
                };
                let reached = self.types.get(target)?;
                let inner = statement.alias();
                let mut conditions = vec![format!(
                    "{inner}.{} = {column}",
                    quote(&reached.table.key.column)
                )];
                conditions.extend(live(reached, &inner));
                conditions.extend(admits(statement, reached, &inner, self.reader)?);
                conditions.push(self.conds(statement, reached, &inner, conds)?);
                format!(
                    "EXISTS (SELECT 1 FROM {} AS {inner} WHERE {})",
                    quote(&reached.table.table),
                    conditions.join(" AND ")
                )
            }
            Cond::AnyOf(branches) => {
                let mut any = Vec::with_capacity(branches.len());
                for branch in branches {
                    any.push(self.conds(statement, served, alias, branch)?);
                }
                if any.is_empty() {
                    TRUE.to_owned()
                } else {
                    format!("({})", any.join(" OR "))
                }
            }
        })
    }
}

/// One term of a sort, as a statement orders and pages by it: its column
/// as its kind sorts it, or `NULL` for a field no column holds, and
/// whether it descends.
struct Term {
    expr: String,
    kind: Kind,
    desc: bool,
}

/// The statement of a list's page: at most `limit` of the type's rows the
/// filter keeps, in the sort's order, after the cursor. Its rows are the
/// table's columns, as a row read reads them. With `deleted` they are the
/// rows a delete kept in place of the live ones, but not one a Tree's delete
/// took along: the row it went with stands for it (#1360).
pub(crate) fn page(
    types: &Types,
    served: &Served,
    dialect: Dialect,
    (filter_given, sort, cursor, limit): (&Value, &[Sort], Option<&str>, usize),
    reader: Option<&Reader>,
    deleted: bool,
) -> Result<(String, Vec<Value>), Refusal> {
    let model = types.models.get(&served.table.type_name).ok_or_else(|| {
        internal(format!(
            "{} has no model the store serves",
            served.table.type_name
        ))
    })?;
    let conds = filter::compile(model, &types.models, filter_given)?;
    let order = filter::ordering(model, sort)?;
    let mut statement = Statement::new(dialect);
    let alias = statement.alias();
    let mut conditions: Vec<String> = if deleted {
        let taken = served
            .table
            .uses
            .iter()
            .filter(|used| used.behavior == "Tree")
            .flat_map(|used| &used.fields)
            .filter(|field| field.name == "deletedWith")
            .map(|field| format!("{alias}.{} IS NULL", quote(&field.column.column)));
        std::iter::once(kept(served, &alias).unwrap_or_else(|| FALSE.to_owned()))
            .chain(taken)
            .collect()
    } else {
        live(served, &alias).into_iter().collect()
    };
    conditions.extend(admits(&mut statement, served, &alias, reader)?);
    conditions.push(Filtering { types, reader }.conds(&mut statement, served, &alias, &conds)?);
    let terms: Vec<Term> = order
        .terms()
        .iter()
        .map(|(place, kind, desc)| Term {
            expr: operand(served, &alias, place, kind).column.map_or_else(
                || "NULL".to_owned(),
                |column| statement.typed(kind, &column),
            ),
            kind: kind.clone(),
            desc: *desc,
        })
        .collect();
    let key_kind = order.key_kind().clone();
    let key = statement.typed(
        &key_kind,
        &format!("{alias}.{}", quote(&served.table.key.column)),
    );
    if let Some(cursor) = cursor {
        conditions.push(after(
            &mut statement,
            &order,
            &terms,
            &key,
            cursor,
            &served.table.type_name,
        )?);
    }
    let mut orders: Vec<String> = terms
        .iter()
        .filter(|term| term.expr != "NULL")
        .map(|term| {
            format!(
                "{} {} NULLS LAST",
                term.expr,
                if term.desc { "DESC" } else { "ASC" }
            )
        })
        .collect();
    orders.push(format!(
        "{key} {}",
        if order.key_descends() { "DESC" } else { "ASC" }
    ));
    let sql = format!(
        "SELECT {alias}.* FROM {} AS {alias} WHERE {} ORDER BY {} LIMIT {limit}",
        quote(&served.table.table),
        conditions.join(" AND "),
        orders.join(", ")
    );
    Ok((sql, statement.params))
}

/// The condition of the rows after a cursor, in the sort's order: past it
/// in a term the rows before agree on, or agreeing on every term and past
/// its key. A term's value of none sorts last, so nothing is past it.
fn after(
    statement: &mut Statement,
    order: &Order,
    terms: &[Term],
    key: &str,
    cursor: &str,
    type_name: &str,
) -> Result<String, Refusal> {
    let (values, at) = order.read_cursor(cursor, type_name)?;
    let wrong = || {
        Refusal::invalid_argument(format!(
            "list of {type_name}: the cursor is not one this sort returned"
        ))
    };
    let dialect = statement.dialect;
    let mut held = Vec::with_capacity(values.len());
    for (term, value) in terms.iter().zip(values) {
        held.push(match value {
            None => None,
            Some(value) => Some(comparable(&term.kind, &value, dialect).ok_or_else(wrong)?),
        });
    }
    let key_value = comparable(order.key_kind(), &Value::String(at), dialect).ok_or_else(wrong)?;
    let mut any = Vec::new();
    let mut agree: Vec<String> = Vec::new();
    for (term, value) in terms.iter().zip(&held) {
        if let Some(value) = value {
            let bound = statement.bind(&term.kind, value.clone());
            let sign = if term.desc { "<" } else { ">" };
            let past = format!("({} {sign} {bound} OR {} IS NULL)", term.expr, term.expr);
            let mut here = agree.clone();
            here.push(past);
            any.push(all(here));
            let bound = statement.bind(&term.kind, value.clone());
            agree.push(format!("{} = {bound}", term.expr));
        } else {
            agree.push(format!("{} IS NULL", term.expr));
        }
    }
    let bound = statement.bind(order.key_kind(), key_value);
    let sign = if order.key_descends() { "<" } else { ">" };
    agree.push(format!("{key} {sign} {bound}"));
    any.push(all(agree));
    Ok(format!("({})", any.join(" OR ")))
}

/// Reports whether `ident` appears as a whole identifier in raw SQL `sql`.
fn mentions_ident(sql: &str, ident: &str) -> bool {
    if ident.is_empty() {
        return false;
    }
    let bytes = sql.as_bytes();
    let needle = ident.as_bytes();
    let is_word = |b: u8| b.is_ascii_alphanumeric() || b == b'_';
    let mut at = 0;
    while at + needle.len() <= bytes.len() {
        if let Some(pos) = sql[at..].find(ident) {
            let start = at + pos;
            let end = start + needle.len();
            let before_ok = start == 0 || !is_word(bytes[start - 1]);
            let after_ok = end == bytes.len() || !is_word(bytes[end]);
            if before_ok && after_ok {
                return true;
            }
            at = start + 1;
        } else {
            break;
        }
    }
    false
}

/// A statement that checks whether a candidate row's own fields satisfy a
/// partial unique index's raw SQL `where` predicate: returns one row if the
/// candidate matches, zero rows if the candidate is outside the partial index.
/// Returns `Ok(None)` when the predicate mentions a behavior-owned column
/// whose value is not in `row`, leaving full enforcement to the index.
pub(crate) fn candidate_matches(
    served: &Served,
    dialect: Dialect,
    predicate: &str,
    row: &Map<String, Value>,
) -> Result<Option<(String, Vec<Value>)>, Refusal> {
    let mentions_owned = served.table.uses.iter().any(|used| {
        used.fields
            .iter()
            .any(|field| mentions_ident(predicate, &field.column.column))
    });
    if mentions_owned {
        return Ok(None);
    }
    let target = quote(&served.table.table);
    let mut columns = Map::new();
    for (field, column) in &served.own {
        let value = row.get(&field.name).unwrap_or(&Value::Null);
        let what = format!("{}.{}", served.table.type_name, field.name);
        columns.insert(
            column.column.clone(),
            own_to_column(field, value, dialect, &what)?,
        );
    }
    match dialect {
        Dialect::Postgres => {
            let row_type = format!("(SELECT t FROM {target} AS t WHERE false)");
            let sql = format!(
                "SELECT 1 FROM jsonb_populate_record({row_type}, $1::jsonb) AS {target} WHERE ({predicate})"
            );
            Ok(Some((sql, vec![Value::Object(columns)])))
        }
        Dialect::Sqlite => {
            let mut params = Vec::new();
            let mut selects = Vec::new();
            selects.push(format!("NULL AS {}", quote(&served.table.key.column)));
            for (col, val) in &columns {
                params.push(val.clone());
                selects.push(format!("?{} AS {}", params.len(), quote(col)));
            }
            if let Some(live) = &served.table.live {
                if !columns.contains_key(&live.column) {
                    selects.push(format!("NULL AS {}", quote(&live.column)));
                }
            }
            if !served.table.version.is_empty() && !columns.contains_key(&served.table.version) {
                selects.push(format!("1 AS {}", quote(&served.table.version)));
            }
            let sql = format!(
                "SELECT 1 FROM (SELECT {}) AS {target} WHERE ({predicate})",
                selects.join(", ")
            );
            Ok(Some((sql, params)))
        }
    }
}

/// The statement of a unique key's holders: at most two live rows whose own
/// fields hold every one of the values, each compared as the unique index
/// over its column compares it ([`Statement::held`]), so the index answers
/// it, and matching `predicate` when given for a partial unique index;
/// `None` when a value compares to none of its kind, which no row holds.
pub(crate) fn holders(
    served: &Served,
    dialect: Dialect,
    values: &Map<String, Value>,
    predicate: Option<&str>,
    reader: Option<&Reader>,
) -> Result<Option<(String, Vec<Value>)>, Refusal> {
    let mut statement = Statement::new(dialect);
    let table = quote(&served.table.table);
    let mut conditions: Vec<String> = live(served, &table).into_iter().collect();
    conditions.extend(admits(&mut statement, served, &table, reader)?);
    for (name, value) in values {
        let Some((field, _)) = served.own.iter().find(|(field, _)| field.name == *name) else {
            return Err(internal(format!(
                "{} has no own field {name} a unique key holds",
                served.table.type_name
            )));
        };
        if field.list {
            return Ok(None);
        }
        let place = Place::Own(name.clone());
        let operand = operand(served, &table, &place, &field.kind);
        let (Some(column), Some(value)) = (
            operand.column.clone(),
            comparable(&field.kind, value, dialect),
        ) else {
            return Ok(None);
        };
        conditions.push(statement.held(&operand, &column, value));
    }
    if let Some(predicate) = predicate.filter(|predicate| !predicate.trim().is_empty()) {
        conditions.push(format!("({predicate})"));
    }
    let sql = format!(
        "SELECT {table}.* FROM {table} WHERE {} LIMIT 2",
        all(conditions)
    );
    Ok(Some((sql, statement.params)))
}

/// Adds an `after` key-cursor filter to `conditions` and returns the typed
/// key expression for `ORDER BY`. Returns `None` if `after` cannot compare
/// against the table's key kind (so no rows follow).
fn key_cursor(
    statement: &mut Statement,
    served: &Served,
    alias: &str,
    after: Option<&str>,
    conditions: &mut Vec<String>,
) -> Option<String> {
    let key_kind = &served.model.key.kind;
    let key_expr = statement.typed(
        key_kind,
        &format!("{alias}.{}", quote(&served.table.key.column)),
    );
    if let Some(after) = after {
        let bound_val = comparable(
            key_kind,
            &Value::String(after.to_owned()),
            statement.dialect,
        )?;
        let bound = statement.bind(key_kind, bound_val);
        conditions.push(format!("({key_expr} > {bound})"));
    }
    Some(key_expr)
}

/// The statement for `StoreRead::Linked`: at most `limit` live rows whose own
/// field `field` equals `key`, ordered by key after `after`.
#[allow(clippy::too_many_arguments)]
pub(crate) fn linked(
    served: &Served,
    field: &str,
    key: &str,
    after: Option<&str>,
    limit: usize,
    dialect: Dialect,
    reader: Option<&Reader>,
) -> Result<Option<(String, Vec<Value>)>, Refusal> {
    let Some((own_field, _)) = served.own.iter().find(|(f, _)| f.name == field) else {
        return Ok(None);
    };
    if own_field.list {
        return Ok(None);
    }
    let mut statement = Statement::new(dialect);
    let alias = statement.alias();
    let place = Place::Own(field.to_owned());
    let operand = operand(served, &alias, &place, &own_field.kind);
    let (Some(column), Some(value)) = (
        operand.column.clone(),
        comparable(&own_field.kind, &Value::String(key.to_owned()), dialect),
    ) else {
        return Ok(None);
    };
    let mut conditions: Vec<String> = live(served, &alias).into_iter().collect();
    conditions.extend(admits(&mut statement, served, &alias, reader)?);
    conditions.push(statement.equals(&operand, &column, value));
    let Some(key_expr) = key_cursor(&mut statement, served, &alias, after, &mut conditions) else {
        return Ok(None);
    };
    let sql = format!(
        "SELECT {alias}.* FROM {} AS {alias} WHERE {} ORDER BY {key_expr} ASC LIMIT {limit}",
        quote(&served.table.table),
        all(conditions)
    );
    Ok(Some((sql, statement.params)))
}

/// The columns a walk's statement reads beside the row's own: how far each
/// row is from the one the walk starts at.
pub(crate) const WALK_DEPTH: &str = "_walk_depth";

/// A walk of a type's rows (#1360), as `StoreRead::Above` and
/// `StoreRead::Below` name it.
pub(crate) struct Walk<'w> {
    pub field: &'w str,
    pub key: &'w str,
    pub depth: u32,
    pub reader: Option<&'w Reader>,
    /// A walk down, and what its page is; a walk up for `None`.
    pub below: Option<Below<'w>>,
}

pub(crate) struct Below<'w> {
    pub after: Option<&'w Cursor>,
    pub limit: usize,
    pub write: bool,
    pub deleted: bool,
}

/// The statement of a walk (#1360): one recursive query however deep it
/// goes. Each step joins the table on its key (above) or on the field
/// (below) and is held to the rows walked, live or deleted; whom the answer
/// is for is the answer's condition alone, so a row the reader may read
/// under one it may not is answered. A row's field names one row at most, so
/// each row below is reached once and a cycle comes back only through the
/// row the walk starts at, which it leaves out. Above, a cycle runs to the
/// depth, and the core finds it. `None` for a key no row has.
pub(crate) fn walk(
    served: &Served,
    walk: &Walk<'_>,
    dialect: Dialect,
) -> Result<Option<(String, Vec<Value>)>, Refusal> {
    let key_kind = served.model.key.kind.clone();
    let Some((own, column)) = served.own.iter().find(|(own, _)| own.name == walk.field) else {
        return Err(internal(format!(
            "{} has no own field {} to walk by",
            served.table.type_name, walk.field
        )));
    };
    let Some(start) = comparable(&key_kind, &Value::String(walk.key.to_owned()), dialect) else {
        return Ok(None);
    };
    let deleted = walk.below.as_ref().is_some_and(|below| below.deleted);
    if own.list || (deleted && served.table.live.is_none()) {
        return Ok(None);
    }
    let mut statement = Statement::new(dialect);
    let (first, next, row) = (statement.alias(), statement.alias(), statement.alias());
    let (rows, id, link) = (
        quote(&served.table.table),
        quote(&served.table.key.column),
        quote(&column.column),
    );
    let state = |alias: &str| {
        let state = if deleted {
            kept(served, alias)
        } else {
            live(served, alias)
        };
        state
            .map(|state| format!(" AND {state}"))
            .unwrap_or_default()
    };
    let place = |alias: &str, name: &str| Operand {
        column: Some(format!("{alias}.{name}")),
        kind: key_kind.clone(),
    };
    let depth = walk.depth;
    let of = if walk.below.is_some() { &link } else { &id };
    let from = statement.held(&place(&first, of), &format!("{first}.{of}"), start.clone());
    let key = statement.typed(&key_kind, &format!("{row}.{id}"));
    let mut conditions = vec![format!("w.{WALK_DEPTH} <= {depth}")];
    let (with, order) = if let Some(below) = &walk.below {
        let mut other = |alias: &str| {
            let is = statement.held(&place(alias, &id), &format!("{alias}.{id}"), start.clone());
            format!("NOT ({is})")
        };
        let (first_other, next_other) = (other(&first), other(&next));
        if let Some(after) = below.after {
            let Some(last) = comparable(&key_kind, &Value::String(after.key.clone()), dialect)
            else {
                return Ok(None);
            };
            let last = statement.bind(&key_kind, last);
            conditions.push(format!(
                "(w.{WALK_DEPTH} > {at} OR (w.{WALK_DEPTH} = {at} AND {key} > {last}))",
                at = after.depth
            ));
        }
        (
            format!(
                "SELECT {first}.{id}, 1 FROM {rows} AS {first} WHERE {from} AND {first_other}{} UNION ALL SELECT {next}.{id}, w.{WALK_DEPTH} + 1 FROM _walk AS w JOIN {rows} AS {next} ON {next}.{link} = w._walk_key WHERE w.{WALK_DEPTH} < {depth} AND {next_other}{}",
                state(&first),
                state(&next)
            ),
            format!("w.{WALK_DEPTH}, {key} LIMIT {}", below.limit),
        )
    } else {
        // The row the walk starts at may be deleted; each above it is live.
        (
            format!(
                "SELECT {first}.{link}, 1 FROM {rows} AS {first} WHERE {from} UNION ALL SELECT {next}.{link}, w.{WALK_DEPTH} + 1 FROM _walk AS w JOIN {rows} AS {next} ON {next}.{id} = w._walk_key WHERE w.{WALK_DEPTH} < {depth}{}",
                state(&next)
            ),
            format!("w.{WALK_DEPTH}"),
        )
    };
    let need = if walk.below.as_ref().is_some_and(|below| below.write) {
        Need::Write
    } else {
        Need::Read
    };
    conditions.extend(admits_to(&mut statement, served, &row, walk.reader, &need)?);
    let sql = format!(
        "WITH RECURSIVE _walk (_walk_key, {WALK_DEPTH}) AS ({with}) SELECT {row}.*, w.{WALK_DEPTH} AS {WALK_DEPTH} FROM _walk AS w JOIN {rows} AS {row} ON {row}.{id} = w._walk_key WHERE {}{} ORDER BY {order}",
        conditions.join(" AND "),
        state(&row)
    );
    Ok(Some((sql, statement.params)))
}

/// The statement for `StoreRead::Holding`: at most `limit` live rows whose use
/// `use_id`'s owned field `field` equals `value`, ordered by key after `after`.
#[allow(clippy::too_many_arguments)]
pub(crate) fn holding(
    served: &Served,
    use_id: &str,
    field: &str,
    value: &Value,
    after: Option<&str>,
    limit: usize,
    dialect: Dialect,
    reader: Option<&Reader>,
) -> Result<Option<(String, Vec<Value>)>, Refusal> {
    if value.is_null() {
        return Ok(None);
    }
    let Some(owned) = served
        .table
        .uses
        .iter()
        .find(|used| used.id == use_id)
        .and_then(|used| used.fields.iter().find(|f| f.name == field))
    else {
        return Ok(None);
    };
    let kind = match owned.column.convert {
        Some(Convert::EpochMillis) => Kind::DateTime,
        Some(Convert::LocalDateTime) => Kind::Text,
        _ => kind_of_ir(&owned.column.type_name).unwrap_or(Kind::Text),
    };
    let mut statement = Statement::new(dialect);
    let alias = statement.alias();
    let place = Place::Owned(use_id.to_owned(), field.to_owned());
    let operand = operand(served, &alias, &place, &kind);
    let (Some(column), Some(bound_val)) =
        (operand.column.clone(), comparable(&kind, value, dialect))
    else {
        return Ok(None);
    };
    let mut conditions: Vec<String> = live(served, &alias).into_iter().collect();
    conditions.extend(admits(&mut statement, served, &alias, reader)?);
    conditions.push(statement.equals(&operand, &column, bound_val));
    let Some(key_expr) = key_cursor(&mut statement, served, &alias, after, &mut conditions) else {
        return Ok(None);
    };
    let sql = format!(
        "SELECT {alias}.* FROM {} AS {alias} WHERE {} ORDER BY {key_expr} ASC LIMIT {limit}",
        quote(&served.table.table),
        all(conditions)
    );
    Ok(Some((sql, statement.params)))
}

/// Adds to `conditions` that a row's own fields hold every value of
/// `equal`, a null as no value, each compared as its kind compares it:
/// what a read across a table's rows keeps ([`matching`], [`neighbor`]).
/// False when a value compares to none of its field's kind, or names a
/// field the table has no column of, which no row holds.
fn holds_equal(
    statement: &mut Statement,
    served: &Served,
    alias: &str,
    equal: &Map<String, Value>,
    conditions: &mut Vec<String>,
) -> Result<bool, Refusal> {
    for (name, value) in equal {
        let Some((field, col)) = served.own.iter().find(|(f, _)| f.name == *name) else {
            if value.is_null() {
                continue;
            }
            return Ok(false);
        };
        let qualified = format!("{alias}.{}", quote(&col.column));
        if value.is_null() {
            conditions.push(format!("({qualified} IS NULL)"));
            continue;
        }
        if field.list {
            let what = format!("{}.{name}", served.table.type_name);
            let encoded = own_to_column(field, value, statement.dialect, &what)?;
            let operand = Operand {
                column: Some(qualified.clone()),
                kind: Kind::Json,
            };
            let json_val = match encoded {
                Value::String(text) if statement.dialect == Dialect::Sqlite => Value::String(text),
                other => Value::String(other.to_string()),
            };
            conditions.push(statement.equals(&operand, &qualified, json_val));
            continue;
        }
        let place = Place::Own(name.clone());
        let operand = operand(served, alias, &place, &field.kind);
        let (Some(column), Some(bound_val)) = (
            operand.column.clone(),
            comparable(&field.kind, value, statement.dialect),
        ) else {
            return Ok(false);
        };
        conditions.push(statement.equals(&operand, &column, bound_val));
    }
    Ok(true)
}

/// The statement for `StoreRead::Matching`: at most `limit` live rows matching
/// every `(field, value)` equality in `equal`, ordered by key after `after`.
pub(crate) fn matching(
    served: &Served,
    equal: &Map<String, Value>,
    after: Option<&str>,
    limit: usize,
    dialect: Dialect,
    reader: Option<&Reader>,
) -> Result<Option<(String, Vec<Value>)>, Refusal> {
    let mut statement = Statement::new(dialect);
    let alias = statement.alias();
    let mut conditions: Vec<String> = live(served, &alias).into_iter().collect();
    conditions.extend(admits(&mut statement, served, &alias, reader)?);
    if !holds_equal(&mut statement, served, &alias, equal, &mut conditions)? {
        return Ok(None);
    }
    let Some(key_expr) = key_cursor(&mut statement, served, &alias, after, &mut conditions) else {
        return Ok(None);
    };
    let sql = format!(
        "SELECT {alias}.* FROM {} AS {alias} WHERE {} ORDER BY {key_expr} ASC LIMIT {limit}",
        quote(&served.table.table),
        all(conditions)
    );
    Ok(Some((sql, statement.params)))
}

/// The statement for `StoreRead::Neighbor` (#1316): the one live row whose
/// own fields hold `equal`'s values, whose key is none of `except` and
/// whose use `use_id`'s owned field `field` holds the nearest value
/// strictly on `side` of `value`, the lowest key first among rows that
/// hold one value. The field's column is compared and ordered as it is
/// stored ([`Statement::in_order`]), so an index on it answers the read in
/// one step from the value, and the table is not read for it. `None` when
/// the value compares to none of the field's kind, which no row is beside.
#[allow(clippy::too_many_arguments)]
pub(crate) fn neighbor(
    served: &Served,
    use_id: &str,
    field: &str,
    equal: &Map<String, Value>,
    value: &Value,
    side: Side,
    except: &[String],
    dialect: Dialect,
    reader: Option<&Reader>,
) -> Result<Option<(String, Vec<Value>)>, Refusal> {
    if value.is_null() {
        return Ok(None);
    }
    let Some(owned) = served
        .table
        .uses
        .iter()
        .find(|used| used.id == use_id)
        .and_then(|used| used.fields.iter().find(|f| f.name == field))
    else {
        return Ok(None);
    };
    let kind = match owned.column.convert {
        Some(Convert::EpochMillis) => Kind::DateTime,
        Some(Convert::LocalDateTime) => Kind::Text,
        _ => kind_of_ir(&owned.column.type_name).unwrap_or(Kind::Text),
    };
    let mut statement = Statement::new(dialect);
    let alias = statement.alias();
    let place = Place::Owned(use_id.to_owned(), field.to_owned());
    let operand = operand(served, &alias, &place, &kind);
    let (Some(column), Some(bound)) = (operand.column.clone(), comparable(&kind, value, dialect))
    else {
        return Ok(None);
    };
    let mut conditions: Vec<String> = live(served, &alias).into_iter().collect();
    conditions.extend(admits(&mut statement, served, &alias, reader)?);
    if !holds_equal(&mut statement, served, &alias, equal, &mut conditions)? {
        return Ok(None);
    }
    let held = statement.in_order(&kind, &column);
    let bound = statement.bind(&kind, bound);
    let (test, direction) = match side {
        Side::Before => ("<", "DESC"),
        Side::After => (">", "ASC"),
    };
    conditions.push(format!("({held} {test} {bound})"));
    let key_kind = &served.model.key.kind;
    let key_expr = statement.typed(
        key_kind,
        &format!("{alias}.{}", quote(&served.table.key.column)),
    );
    for key in except {
        // A key that compares to none of the key's kind names no row.
        if let Some(key) = comparable(key_kind, &Value::String(key.clone()), dialect) {
            let bound = statement.bind(key_kind, key);
            conditions.push(format!("({key_expr} <> {bound})"));
        }
    }
    let sql = format!(
        "SELECT {alias}.* FROM {} AS {alias} WHERE {} ORDER BY {held} {direction}, {key_expr} ASC LIMIT 1",
        quote(&served.table.table),
        all(conditions)
    );
    Ok(Some((sql, statement.params)))
}

/// The statement of the rows a delete of a row of `target` reaches through
/// a referrer's member: the referrer's live rows whose member holds the
/// row's key. `None` when the target's delete is a soft delete, an update
/// no foreign key hears.
pub(crate) fn reached(
    types: &Types,
    referrer: &Served,
    member: &str,
    target: &str,
    id: &str,
    dialect: Dialect,
) -> Result<Option<(String, Vec<Value>)>, Refusal> {
    let target = types.get(target)?;
    if target.table.live.is_some() {
        return Ok(None);
    }
    let mut statement = Statement::new(dialect);
    let alias = statement.alias();
    let place = Place::Own(member.to_owned());
    let kind = target.model.key.kind.clone();
    let operand = operand(referrer, &alias, &place, &kind);
    let Some(column) = operand.column.clone() else {
        return Err(internal(format!(
            "{} has no column of its relation {member}",
            referrer.table.type_name
        )));
    };
    let Some(key) = comparable(&kind, &Value::String(id.to_owned()), dialect) else {
        return Ok(None);
    };
    let mut conditions: Vec<String> = live(referrer, &alias).into_iter().collect();
    conditions.push(statement.equals(&operand, &column, key));
    let sql = format!(
        "SELECT {alias}.* FROM {} AS {alias} WHERE {}",
        quote(&referrer.table.table),
        all(conditions)
    );
    Ok(Some((sql, statement.params)))
}

/// A key or a measure of a field the table holds no column of: no value,
/// of the type its kind compares as.
fn absent(dialect: Dialect, kind: &Kind) -> String {
    match dialect {
        Dialect::Sqlite => "NULL".to_owned(),
        Dialect::Postgres => format!("CAST(NULL AS {})", pg_type(kind)),
    }
}

/// The bucket a date-time's or a date's column falls in, as its text: the
/// handler's own function on SQLite, and on Postgres the wall time in the
/// zone, truncated and written as the handler writes it.
fn bucketed(
    statement: &mut Statement,
    kind: &Kind,
    bucket: Bucket,
    column: &str,
    zone: &str,
) -> String {
    let instant = *kind == Kind::DateTime;
    match statement.dialect {
        Dialect::Sqlite => {
            let unit = statement.bind(&Kind::Text, Value::String(bucket.name().to_owned()));
            let zone = if instant { zone } else { "" };
            let zone = statement.bind(&Kind::Text, Value::String(zone.to_owned()));
            format!("{BUCKET}({column}, {unit}, {zone})")
        }
        Dialect::Postgres => {
            let wall = if instant {
                let zone = statement.bind(&Kind::Text, Value::String(zone.to_owned()));
                format!("(({column})::timestamptz AT TIME ZONE {zone})")
            } else {
                format!("(({column})::date)::timestamp")
            };
            let text = match bucket {
                Bucket::Day => format!("to_char({wall}, 'YYYY-MM-DD')"),
                Bucket::Week => format!("to_char(date_trunc('week', {wall}), 'YYYY-MM-DD')"),
                Bucket::Month => format!("to_char({wall}, 'YYYY-MM')"),
            };
            format!("({text})::text COLLATE \"C\"")
        }
    }
}

/// The statement of an aggregate's page of groups (#1318): at most `limit`
/// of the groups of the type's rows the filter keeps, in their keys'
/// order, after the cursor. An inner query reads each row's keys (`k0`,
/// ...) and the fields its measures fold (`v0`, ...), each as its kind
/// compares it; the outer one groups by the keys and folds the measures
/// (`m0`, ...). A sum and a mean are doubles, as the handler's are.
pub(crate) fn groups(
    types: &Types,
    served: &Served,
    dialect: Dialect,
    plan: &Plan,
    (filter_given, cursor, limit): (&Value, Option<&str>, usize),
    reader: Option<&Reader>,
) -> Result<(String, Vec<Value>), Refusal> {
    let model = types.models.get(&served.table.type_name).ok_or_else(|| {
        internal(format!(
            "{} has no model the store serves",
            served.table.type_name
        ))
    })?;
    let conds = filter::compile(model, &types.models, filter_given)?;
    let mut statement = Statement::new(dialect);
    let alias = statement.alias();
    let mut conditions: Vec<String> = live(served, &alias).into_iter().collect();
    conditions.extend(admits(&mut statement, served, &alias, reader)?);
    conditions.push(Filtering { types, reader }.conds(&mut statement, served, &alias, &conds)?);
    let mut read: Vec<String> = Vec::new();
    let mut keys: Vec<(String, Kind)> = Vec::new();
    for (index, key) in plan.keys.iter().enumerate() {
        let compared = key.compared();
        let expr = match (
            operand(served, &alias, &key.place, &key.kind).column,
            key.bucket,
        ) {
            (None, _) => absent(dialect, &compared),
            (Some(column), None) => statement.typed(&key.kind, &column),
            (Some(column), Some(bucket)) => {
                bucketed(&mut statement, &key.kind, bucket, &column, plan.zone.name())
            }
        };
        read.push(format!("{expr} AS k{index}"));
        keys.push((format!("k{index}"), compared));
    }
    let mut folded: Vec<String> = keys.iter().map(|(name, _)| name.clone()).collect();
    for (index, fold) in plan.folds.iter().enumerate() {
        let Some((place, kind)) = &fold.over else {
            folded.push(format!("COUNT(*) AS m{index}"));
            continue;
        };
        let expr = match (operand(served, &alias, place, kind).column, fold.op) {
            (None, _) => absent(dialect, kind),
            (Some(column), Op::Sum | Op::Avg) => match dialect {
                Dialect::Sqlite => column,
                Dialect::Postgres => format!("({column})::double precision"),
            },
            (Some(column), _) => statement.typed(kind, &column),
        };
        read.push(format!("{expr} AS v{index}"));
        folded.push(match (fold.op, dialect) {
            (Op::Count, _) => format!("COUNT(v{index}) AS m{index}"),
            // SQLite's TOTAL is a double and 0 over no value, where its SUM
            // is an integer that overflows.
            (Op::Sum, Dialect::Sqlite) => format!("TOTAL(v{index}) AS m{index}"),
            (Op::Sum, Dialect::Postgres) => format!("COALESCE(SUM(v{index}), 0) AS m{index}"),
            (Op::Avg, _) => format!("AVG(v{index}) AS m{index}"),
            (Op::Min, _) => format!("MIN(v{index}) AS m{index}"),
            (Op::Max, _) => format!("MAX(v{index}) AS m{index}"),
        });
    }
    if read.is_empty() {
        read.push("1 AS one".to_owned());
    }
    let terms: Vec<(String, Kind)> = keys
        .iter()
        .map(|(name, kind)| (statement.typed(kind, name), kind.clone()))
        .collect();
    let after = match cursor {
        Some(cursor) => Some(groups_after(&mut statement, plan, &terms, cursor)?),
        None => None,
    };
    let mut sql = format!(
        "SELECT {} FROM (SELECT {} FROM {} AS {alias} WHERE {}) AS g",
        folded.join(", "),
        read.join(", "),
        quote(&served.table.table),
        conditions.join(" AND ")
    );
    if let Some(after) = after {
        sql.push_str(&format!(" WHERE {after}"));
    }
    if !keys.is_empty() {
        let by: Vec<&str> = keys.iter().map(|(name, _)| name.as_str()).collect();
        let orders: Vec<String> = terms
            .iter()
            .map(|(term, _)| format!("{term} ASC NULLS LAST"))
            .collect();
        sql.push_str(&format!(
            " GROUP BY {} ORDER BY {}",
            by.join(", "),
            orders.join(", ")
        ));
    }
    sql.push_str(&format!(" LIMIT {limit}"));
    Ok((sql, statement.params))
}

/// The condition of the groups after a cursor, in their keys' order: past
/// it in a key the keys before agree on. A key of no value sorts last, so
/// nothing is past it.
fn groups_after(
    statement: &mut Statement,
    plan: &Plan,
    terms: &[(String, Kind)],
    cursor: &str,
) -> Result<String, Refusal> {
    let values = plan.read_cursor(cursor)?;
    let dialect = statement.dialect;
    let mut any = Vec::new();
    let mut agree: Vec<String> = Vec::new();
    // The last key the cursor holds a value of: no key after it is past
    // the cursor, so none reads that the keys before it agree, and a
    // parameter bound for it would be one the statement does not use.
    let last = values.iter().rposition(|value| !value.is_null());
    for (index, ((term, kind), value)) in terms.iter().zip(&values).enumerate() {
        if last.is_none_or(|last| index > last) {
            break;
        }
        if value.is_null() {
            agree.push(format!("{term} IS NULL"));
            continue;
        }
        let held = comparable(kind, value, dialect).ok_or_else(|| {
            Refusal::invalid_argument(format!(
                "aggregate of {}: the cursor is not one this grouping returned",
                plan.type_name
            ))
        })?;
        let bound = statement.bind(kind, held.clone());
        let mut here = agree.clone();
        here.push(format!("({term} > {bound} OR {term} IS NULL)"));
        any.push(all(here));
        if Some(index) != last {
            let bound = statement.bind(kind, held);
            agree.push(format!("{term} = {bound}"));
        }
    }
    if any.is_empty() {
        return Ok(FALSE.to_owned());
    }
    Ok(format!("({})", any.join(" OR ")))
}

/// The groups a statement of [`groups`] read, as the handler holds them:
/// each key and each least or greatest value as its row's answer gives it,
/// and each sum and mean as the handler writes a number.
pub(crate) fn grouped(
    plan: &Plan,
    dialect: Dialect,
    rows: &[Map<String, Value>],
) -> Result<Vec<Group>, Refusal> {
    let what = format!("aggregate of {}", plan.type_name);
    let column = |row: &Map<String, Value>, name: String| -> Value {
        row.get(&name).cloned().unwrap_or(Value::Null)
    };
    let mut out = Vec::with_capacity(rows.len());
    for row in rows {
        let mut key = Vec::with_capacity(plan.keys.len());
        for (index, by) in plan.keys.iter().enumerate() {
            let value = column(row, format!("k{index}"));
            key.push(if value.is_null() || by.bucket.is_some() {
                value
            } else {
                element_from_column(&by.kind, &value, dialect, &what)?
            });
        }
        let mut measures = Vec::with_capacity(plan.folds.len());
        for (index, fold) in plan.folds.iter().enumerate() {
            let value = column(row, format!("m{index}"));
            measures.push(match (fold.op, &fold.over) {
                (Op::Count, _) => Value::from(value.as_i64().unwrap_or(0)),
                (Op::Sum | Op::Avg, _) => value.as_f64().map_or(Value::Null, aggregate::number),
                (_, Some((_, kind))) if !value.is_null() => {
                    element_from_column(kind, &value, dialect, &what)?
                }
                _ => Value::Null,
            });
        }
        out.push(Group { key, measures });
    }
    Ok(out)
}

/// The rows of a page in the sort's order, as the handler orders them,
/// whatever order the database returned them in.
pub(crate) fn sorted(
    model: &Model,
    sort: &[Sort],
    rows: Vec<superschematic_rules_handler::StoredRow>,
) -> Result<Vec<superschematic_rules_handler::StoredRow>, Refusal> {
    let order = filter::ordering(model, sort)?;
    let mut held: Vec<&superschematic_rules_handler::StoredRow> = rows.iter().collect();
    order.sort(&mut held);
    let at: BTreeMap<&str, usize> = held
        .iter()
        .enumerate()
        .map(|(i, row)| (row.id.as_str(), i))
        .collect();
    let mut out = rows.clone();
    out.sort_by_key(|row| at.get(row.id.as_str()).copied().unwrap_or(usize::MAX));
    Ok(out)
}
