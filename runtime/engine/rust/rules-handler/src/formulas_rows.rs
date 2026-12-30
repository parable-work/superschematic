//! What a publish holds of the rows a Formulas reads beyond its own by a
//! lookup, by the row before and by a set's conditions (#1315), beside
//! what [`crate::publish`] holds of paths and sets, in the words of the
//! schema loader's checks of a build
//! (`internal/loader/verify/behaviors_formulas.go`).

use std::collections::BTreeMap;

use serde_json::{Map, Value};
use superschematic_rules::civil;

use crate::document::{Field, Kind, Model};

/// The models a publish holds the formulas to, by type name.
pub(crate) type Models<'m> = BTreeMap<&'m str, &'m Model>;

const SECRET: &str = "secret: a secret is in no operation's result";

/// Where the row is that a formula reads a field of (#1315).
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum FormulaRow {
    /// It is the formula's own.
    Own,
    /// Relations lead there: a path's row, a set's, and one a set's
    /// conditions reach.
    Linked,
    /// What the own row holds picks it: a lookup's row and the row before,
    /// which are of no table that keeps an audience.
    Picked,
}

/// One field a formula reads.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct FormulaRead {
    /// The type of the row that holds it.
    pub type_name: String,
    pub field: String,
    pub row: FormulaRow,
}

/// Every field a formula field of `model` reads by its Formulas config, on
/// its own row and beyond it: each input, the relation each path passes,
/// what a lookup finds its row by, and of a set's rows the link, what the
/// set folds or hands and what its conditions test. A relation or a type
/// that is not there reads nothing.
pub fn formula_reads(
    models: &BTreeMap<String, Model>,
    model: &Model,
    config: &Value,
    field: &str,
) -> Vec<FormulaRead> {
    let mut reads = Vec::new();
    let mut read = |type_name: &str, field: &str, row: FormulaRow| {
        reads.push(FormulaRead {
            type_name: type_name.to_owned(),
            field: field.to_owned(),
            row,
        });
    };
    let Some(entry) = config.get("fields").and_then(|fields| fields.get(field)) else {
        return reads;
    };
    // A path from a row, whose first relation is a field of that row.
    let path =
        |from: &Model, of: FormulaRow, path: &str, read: &mut dyn FnMut(&str, &str, FormulaRow)| {
            let mut segments = path.split('.').peekable();
            let (mut at, mut row) = (from, of);
            while let Some(segment) = segments.next() {
                if segments.peek().is_none() {
                    read(&at.name, segment, row);
                    return;
                }
                let Some(relation) = at.relation(segment) else {
                    return;
                };
                read(&at.name, &relation.name, row);
                let target = relation.relation.as_ref().map(|to| to.target.as_str());
                let Some(next) = target.and_then(|target| models.get(target)) else {
                    return;
                };
                (at, row) = (next, FormulaRow::Linked);
            }
        };
    for input in crate::publish::formula_from(entry) {
        if let Some((found, field)) = row_of(config, input) {
            match found {
                Row::Before => read(&model.name, field, FormulaRow::Picked),
                Row::Lookup(lookup) => {
                    read(schema_of(lookup), field, FormulaRow::Picked);
                    for (theirs, ours) in members(lookup, "key") {
                        read(schema_of(lookup), theirs, FormulaRow::Picked);
                        if let Some(ours) = ours.as_str() {
                            read(&model.name, ours, FormulaRow::Own);
                        }
                    }
                }
            }
        } else if input.contains('.') {
            path(model, FormulaRow::Own, input, &mut read);
        } else if let Some(set) = config.get("sets").and_then(|sets| sets.get(input)) {
            let Some(linking) = models.get(schema_of(set)) else {
                continue;
            };
            let link = set.get("link").and_then(Value::as_str);
            if let Some(link) = link.and_then(|link| linking.relation(link)) {
                read(&linking.name, &link.name, FormulaRow::Linked);
            }
            for field in crate::publish::set_reads(set) {
                read(&linking.name, field, FormulaRow::Linked);
            }
            let tested = conditions(set).flat_map(|held| held.keys());
            for member in tested.filter(|member| member.contains('.')) {
                path(linking, FormulaRow::Linked, member, &mut read);
            }
        } else {
            read(&model.name, input, FormulaRow::Own);
        }
    }
    reads
}

/// What an input names when it is no field, set or path of relations.
pub(crate) enum Row<'c> {
    /// A lookup of the config, by its entry.
    Lookup(&'c Value),
    /// The row before.
    Before,
}

fn members<'c>(config: &'c Value, member: &str) -> impl Iterator<Item = (&'c String, &'c Value)> {
    config
        .get(member)
        .and_then(Value::as_object)
        .into_iter()
        .flatten()
}

/// The lookup or the row before an input names (`price.unit`), with the
/// field it reads there; None for any other input.
pub(crate) fn row_of<'c, 'i>(config: &'c Value, input: &'i str) -> Option<(Row<'c>, &'i str)> {
    let (head, field) = input.split_once('.')?;
    if let Some((_, lookup)) = members(config, "lookups").find(|(name, _)| *name == head) {
        return Some((Row::Lookup(lookup), field));
    }
    members(config, "before")
        .any(|(name, _)| name == head)
        .then_some((Row::Before, field))
}

/// The type a lookup reads.
pub(crate) fn schema_of(entry: &Value) -> &str {
    entry
        .get("schema")
        .and_then(Value::as_str)
        .unwrap_or_default()
}

/// A set's where and its or, in that order.
pub(crate) fn conditions(set: &Value) -> impl Iterator<Item = &Map<String, Value>> {
    set.get("where")
        .and_then(Value::as_object)
        .into_iter()
        .chain(
            set.get("or")
                .and_then(Value::as_array)
                .into_iter()
                .flatten()
                .filter_map(Value::as_object),
        )
}

fn unreadable(model: &Model, field: &str) -> bool {
    model.field(field).is_some_and(|field| field.secret)
}

/// Refuses a `before` of a type that declares `@audience`, and a secret
/// field read of the row before.
pub(crate) fn before_problem(model: &Model, config: &Value) -> Option<String> {
    for (name, entry) in members(config, "fields") {
        for input in crate::publish::formula_from(entry) {
            if let Some((Row::Before, field)) = row_of(config, input) {
                if unreadable(model, field) {
                    return Some(format!("fields: {name} reads {input}, which is {SECRET}"));
                }
            }
        }
    }
    let (first, _) = members(config, "before").next()?;
    model.audience.as_ref()?;
    Some(format!(
        "before: {first} reads the row before of {}, which declares @audience: a caller places its row beside one it may not see, and reads that row's values",
        model.name
    ))
}

/// What a lookup of `model` may not read: a type that declares `@audience`,
/// a key that is no whole unique key of the type or not of the types of the
/// fields it is taken from, and a field that is not there or is secret. A
/// lookup whose type has no published version finds no row, and is checked
/// when it has one.
pub(crate) fn lookup_problem(models: &Models<'_>, model: &Model, config: &Value) -> Option<String> {
    for (name, entry) in members(config, "lookups") {
        let Some(found) = models.get(schema_of(entry)) else {
            continue;
        };
        if found.audience.is_some() {
            return Some(format!(
                "lookups: {name}: {} declares @audience, and the key a lookup reads by is a caller's own to write: it would read the values of a row it may not see",
                found.name
            ));
        }
        let key: Vec<(&str, &str)> = members(entry, "key")
            .filter_map(|(theirs, ours)| Some((theirs.as_str(), ours.as_str()?)))
            .collect();
        let whole = |fields: &[String]| {
            fields.len() == key.len()
                && fields
                    .iter()
                    .all(|field| key.iter().any(|(theirs, _)| theirs == field))
        };
        let by_key = whole(std::slice::from_ref(&found.key.name));
        if !by_key
            && !found.uniques.iter().any(|unique| {
                unique.predicate.is_none() && !unique.expression && whole(&unique.fields)
            })
        {
            let named: Vec<&str> = key.iter().map(|(theirs, _)| *theirs).collect();
            return Some(format!(
                "lookups: {name}: {} is no unique key of {}: a lookup names every field of its key, or of one unique key with no condition and no expression, so it finds one row",
                named.join(", "),
                found.name
            ));
        }
        for (theirs, ours) in key {
            if let Some(why) = key_problem(name, model, found, by_key, theirs, ours) {
                return Some(why);
            }
        }
        for (reading, from) in members(config, "fields") {
            for input in crate::publish::formula_from(from) {
                let Some((Row::Lookup(of), field)) = row_of(config, input) else {
                    continue;
                };
                if !std::ptr::eq(of, entry) {
                    continue;
                }
                if found.field(field).is_none() {
                    return Some(format!(
                        "fields: {reading} reads {input}: {} has no field {field}",
                        found.name
                    ));
                }
                if unreadable(found, field) {
                    return Some(format!(
                        "fields: {reading} reads {input}, which is {SECRET}"
                    ));
                }
            }
        }
    }
    None
}

fn number(kind: &Kind) -> bool {
    matches!(kind, Kind::Number | Kind::Integer)
}

fn key_problem(
    name: &str,
    model: &Model,
    found: &Model,
    by_key: bool,
    theirs: &str,
    ours: &str,
) -> Option<String> {
    let held = model.field(ours)?;
    let (kind, type_name, list) = if by_key {
        if number(&found.key.kind) {
            return Some(format!(
                "lookups: {name}: {}'s key {theirs} holds {}, and a lookup by a table's key takes a text one",
                found.name,
                crate::publish::type_words(&found.key.type_name)
            ));
        }
        (&found.key.kind, found.key.type_name.as_str(), false)
    } else {
        let field = found.field(theirs)?;
        (&field.kind, field.type_name.as_str(), field.list)
    };
    for (on, field) in [(found, theirs), (model, ours)] {
        if unreadable(on, field) {
            return Some(format!(
                "lookups: {name} finds its row by {}'s {field}, which is {SECRET}",
                on.name
            ));
        }
    }
    let no_key = |kind: &Kind| {
        matches!(
            kind,
            Kind::Json | Kind::Object(_) | Kind::DateTime | Kind::Date
        )
    };
    if list || held.list || no_key(kind) || no_key(&held.kind) {
        return Some(format!(
            "lookups: {name} takes its key's {theirs} from {ours}: a key holds a string, a number, a boolean, an enum's value or an id, and no list, map, JSON or time"
        ));
    }
    let same = type_name == held.type_name || (number(kind) && number(&held.kind));
    (!same).then(|| {
        format!(
            "lookups: {name} takes its key's {theirs}, which holds a {type_name}, from {ours}, which holds a {}",
            held.type_name
        )
    })
}

/// What a set's where or or may not hold: a member that names no own field
/// of the set's type and no field of the row one to-one relation of it
/// reaches, a secret one, one that holds no value a test compares, and a
/// test whose operand is of another kind.
pub(crate) fn conditions_problem(
    models: &Models<'_>,
    linking: &Model,
    name: &str,
    set: &Value,
) -> Option<String> {
    for condition in conditions(set) {
        for (member, given) in condition {
            if let Some(why) = member_problem(models, linking, name, member, given) {
                return Some(why);
            }
        }
    }
    None
}

fn member_problem(
    models: &Models<'_>,
    linking: &Model,
    name: &str,
    member: &str,
    given: &Value,
) -> Option<String> {
    let (on, field) = match member.split_once('.') {
        None => (linking, member),
        Some((relation, leaf)) => {
            if leaf.contains('.') || relation.is_empty() || leaf.is_empty() {
                return Some(format!(
                    "sets: {name}: where's {member} is no field of the row one to-one relation of {} reaches (<relation>.<field>)",
                    linking.name
                ));
            }
            let Some(target) = linking
                .relation(relation)
                .and_then(|field| field.relation.as_ref())
            else {
                return Some(format!(
                    "sets: {name}: where's {member}: {relation} is not a to-one relation of {} (its relations: {})",
                    linking.name,
                    crate::publish::relation_names(linking)
                ));
            };
            let Some(on) = models.get(target.target.as_str()) else {
                return Some(format!(
                    "sets: {name}: where's {member}: {} has no published version",
                    target.target
                ));
            };
            if on.field(leaf).is_none_or(|read| read.list) {
                return Some(format!(
                    "sets: {name}: where's {member}: {} has no field {leaf} a set reads",
                    on.name
                ));
            }
            if unreadable(on, leaf) {
                return Some(format!(
                    "sets: {name} reads {}'s {leaf}, which is {SECRET}",
                    on.name
                ));
            }
            (*on, leaf)
        }
    };
    let read = on.field(field)?;
    if !matches!(
        read.kind,
        Kind::Text
            | Kind::Number
            | Kind::Integer
            | Kind::Bool
            | Kind::Enum(_)
            | Kind::Date
            | Kind::DateTime
    ) {
        return Some(format!(
            "sets: {name}: where holds a string, a number, a boolean, a date or a date-time, and {}'s {field} holds {}",
            on.name,
            crate::publish::held_words(read)
        ));
    }
    // A bare value is an eq, and no object.
    let bare: Map<String, Value>;
    let tests = match given.as_object() {
        Some(tests) => tests,
        None => {
            bare = [("eq".to_owned(), given.clone())].into_iter().collect();
            &bare
        }
    };
    if matches!(read.kind, Kind::Date | Kind::DateTime) {
        return moments_problem(on, name, read, tests);
    }
    // A test that orders (#1315) is held to a field it can compare and to an
    // operand of the field's kind: the core orders two numbers, two strings,
    // two days and two instants, and nothing else.
    for test in ["gt", "gte", "lt", "lte"] {
        let Some(operand) = tests.get(test) else {
            continue;
        };
        let fits = match read.kind {
            Kind::Text => operand.is_string(),
            Kind::Number | Kind::Integer => operand.is_number(),
            _ => {
                return Some(format!(
                    "sets: {name}: where's {test} orders a number, a string, a date or a date-time field, and {}'s {field} holds {}",
                    on.name,
                    crate::publish::held_words(read)
                ));
            }
        };
        if !fits {
            return Some(format!(
                "sets: {name}: where's {test} orders {}'s {field}, which holds {}, against {operand}",
                on.name,
                crate::publish::held_words(read)
            ));
        }
    }
    None
}

// moments_problem is the first operand of a date's or a date-time's tests
// that is not the text of one.
fn moments_problem(
    on: &Model,
    name: &str,
    read: &Field,
    tests: &Map<String, Value>,
) -> Option<String> {
    let (kind, fits): (&str, fn(&str) -> bool) = if read.kind == Kind::Date {
        (
            "a date, whose operands are the text of one (2026-01-31)",
            is_date,
        )
    } else {
        (
            "a date-time, whose operands are the text of one with its zone (2026-01-31T09:00:00Z)",
            is_instant,
        )
    };
    for test in ["eq", "ne", "gt", "gte", "lt", "lte", "in"] {
        let Some(operand) = tests.get(test) else {
            continue;
        };
        let operands = match operand.as_array() {
            Some(operands) if test == "in" => operands.as_slice(),
            _ => std::slice::from_ref(operand),
        };
        if let Some(one) = operands.iter().find(|one| !one.as_str().is_some_and(fits)) {
            return Some(format!(
                "sets: {name}: where's {test} tests {}'s {}, {kind}, against {one}",
                on.name, read.name
            ));
        }
    }
    None
}

// is_date says whether a text is YYYY-MM-DD, of a day there is.
fn is_date(text: &str) -> bool {
    text.len() == 10
        && !text.starts_with(['+', '-'])
        && civil::ms_of(&format!("{text}T00:00:00Z")).is_some()
}

// is_instant says whether a text is RFC 3339 as the schema loader reads it:
// a date, a T, a time with its seconds and a zone.
fn is_instant(text: &str) -> bool {
    let bytes = text.as_bytes();
    let zoned =
        text.ends_with('Z') || (bytes.len() > 19 && matches!(bytes[bytes.len() - 6], b'+' | b'-'));
    text.is_ascii()
        && bytes.len() >= 20
        && bytes[4] == b'-'
        && bytes[10] == b'T'
        && bytes[16] == b':'
        && !text.contains(',')
        && zoned
        && civil::ms_of(text).is_some()
}

#[cfg(test)]
mod tests {
    use std::collections::BTreeMap;

    use serde_json::json;

    use super::FormulaRow::{Linked, Own, Picked};
    use super::{formula_reads, is_date, is_instant, FormulaRead};
    use crate::declarations::Declarations;

    #[test]
    fn a_formula_reads_its_inputs_and_what_leads_to_them() {
        let text = |name: &str| json!({"name": name, "typeRef": {"name": "string"}});
        let to = |name: &str, target: &str| json!({"name": name, "typeRef": {"name": target}, "relation": {"type": target}});
        let config = json!({
            "permission": "ledger.compute",
            "sets": {
                "lines": {"schema": "Line", "link": "entry", "fold": "sum", "field": "amount",
                    "where": {"kind": "sale", "product.category": "book"}, "or": [{"note": "a"}, {"note": "b"}]},
                "gone": {"schema": "Missing", "link": "entry", "fold": "count"}
            },
            "lookups": {"rate": {"schema": "Rate", "key": {"code": "currency"}}},
            "before": {"previous": "place"},
            "fields": {
                "total": {"from": ["note", "account.bank.name", "lines", "rate.unit", "previous.total"], "function": "f"},
                "other": {"from": ["gone", "account.missing.name", "currency"], "function": "f"}
            }
        });
        let models: BTreeMap<_, _> = [
            json!({"name": "Entry",
                "behaviors": [
                    {"name": "Formulas", "config": config},
                    {"name": "Ordered", "field": "place", "config": {}}
                ],
                "fields": [text("note"), text("currency"), text("total"), text("other"), to("account", "Account")]}),
            json!({"name": "Account", "fields": [text("name"), to("bank", "Bank")]}),
            json!({"name": "Bank", "fields": [text("name")]}),
            json!({"name": "Rate", "fields": [text("code"), text("unit")]}),
            json!({"name": "Product", "fields": [text("category")]}),
            json!({"name": "Line", "fields": [text("amount"), text("kind"), text("note"), to("entry", "Entry"), to("product", "Product")]}),
        ]
        .iter()
        .map(|document| {
            let model = crate::document::read(document, &Declarations::ported()).expect("a type");
            (model.name.clone(), model)
        })
        .collect();
        let reads = |field: &str| {
            let mut reads: Vec<_> = formula_reads(&models, &models["Entry"], &config, field)
                .into_iter()
                .map(
                    |FormulaRead {
                         type_name,
                         field,
                         row,
                     }| (format!("{type_name}.{field}"), row),
                )
                .collect();
            reads.dedup();
            reads
        };
        let named = |reads: &[(&str, super::FormulaRow)]| -> Vec<_> {
            reads
                .iter()
                .map(|(name, row)| ((*name).to_owned(), *row))
                .collect()
        };
        assert_eq!(
            reads("total"),
            named(&[
                ("Entry.note", Own),
                ("Entry.accountId", Own),
                ("Account.bankId", Linked),
                ("Bank.name", Linked),
                ("Line.entryId", Linked),
                ("Line.amount", Linked),
                ("Line.kind", Linked),
                ("Line.note", Linked),
                ("Line.productId", Linked),
                ("Product.category", Linked),
                ("Rate.unit", Picked),
                ("Rate.code", Picked),
                ("Entry.currency", Own),
                ("Entry.total", Picked),
            ])
        );
        // A set of a type that is not there reads no row, and a path ends at
        // the relation that is not there.
        assert_eq!(
            reads("other"),
            named(&[("Entry.accountId", Own), ("Entry.currency", Own)])
        );
        assert_eq!(reads("none"), []);
    }

    #[test]
    fn a_date_and_an_instant_are_read_as_the_loader_reads_them() {
        for text in ["2026-01-31", "2024-02-29"] {
            assert!(is_date(text), "{text}");
        }
        for text in [
            "2026-02-29",
            "2026-1-31",
            "2026-01-31T00:00:00Z",
            "",
            "-026-01-31",
        ] {
            assert!(!is_date(text), "{text}");
        }
        for text in [
            "2026-01-31T09:00:00Z",
            "2026-01-31T09:00:00.25Z",
            "2026-01-31T09:00:00+01:00",
        ] {
            assert!(is_instant(text), "{text}");
        }
        for text in [
            "2026-01-31T09:00:00",
            "2026-01-31 09:00:00Z",
            "2026-01-31T09:00Z",
            "2026-01-31",
            "2026-02-30T09:00:00Z",
            "",
        ] {
            assert!(!is_instant(text), "{text}");
        }
    }
}
