//! A batch (#1317): several writes of rows as one act, all of them or
//! none. A paste of cells, a fill-down and an undo of either are one act to
//! a person, and each is a list of creates, updates, upserts, deletes, restores and
//! operations of rows, of one type or several.
//!
//! Each item is the request it would be alone, run as that request: its own
//! access question, validation, guards and version. The first one refused
//! refuses the batch, and its refusal names it: the item's own refusal, its
//! message led by the item, with the item's index beside its details
//! (`item`). A batch that is not refused answers each item's result in
//! order (`results`), and its unit is the items' units one after another,
//! so a store applies them in the batch's order in one transaction, and the
//! events and the change queue's messages they write commit with them.
//!
//! An item runs with a context of its own: the batch's caller and time, a
//! request id that is the batch's and the item's index (`<request>#<index>`,
//! so a key a behavior makes from it is the item's alone), and a UUID drawn
//! from the batch's by the index, the key of a create that names none.
//!
//! The handler is pure, so the items of one run read the same answers: the
//! state before the batch. An item may not read what an item before it
//! wrote, since it would read it as it was. Such a batch is refused when it
//! runs whole, which is how a store that applies one unit a request runs it
//! (Cloudflare D1, which has no transaction a request holds open). A host
//! whose store holds a transaction open runs the items one at a time
//! instead, each a batch of one that says where it stands (`offset`, of
//! `total`), and applies each item's unit before the next reads
//! ([`crate::serve`]), so an item reads what the ones before it wrote.

use serde_json::{json, Map, Value};
use superschematic_rules::Refusal;

use crate::handler::{refused, Context, Done, Handler, HandlerStep, Request};
use crate::store::{Fresh, StoreAnswers, StoreRead, StoreWrite, Unit};
use crate::values::uuid_of;

/// The most items a batch holds.
pub const MAX_BATCH_ITEMS: usize = 1000;

impl Handler<'_> {
    /// Runs the items of a batch, or of one window of it, over the store's
    /// answers so far.
    pub(crate) fn batch(
        &self,
        items: &[Request],
        offset: usize,
        total: Option<usize>,
        context: &Context,
        answers: &StoreAnswers,
    ) -> HandlerStep {
        if let Err(refusal) = self.admit_caller(&context.caller) {
            return refused(refusal);
        }
        let end = offset.saturating_add(items.len());
        let total = total.unwrap_or(end);
        if total > MAX_BATCH_ITEMS {
            return refused(Refusal::invalid_argument(format!(
                "batch: {total} items, and a batch holds at most {MAX_BATCH_ITEMS}"
            )));
        }
        if end > total {
            return refused(Refusal::invalid_argument(format!(
                "batch: items {offset} to {end} of a batch of {total}"
            )));
        }
        for (at, item) in items.iter().enumerate() {
            if !writes_rows(item) {
                return refused(named(
                    Refusal::invalid_argument(
                        "a batch's item is a create, an update, an upsert, a delete, a restore or an operation of a row",
                    ),
                    offset + at,
                    item,
                ));
            }
        }
        // What the items after one that ran may read: the answers that none
        // of the items before them wrote over. Copied only once an item has
        // written and another follows.
        let mut unwritten: Option<StoreAnswers> = None;
        let mut results = Vec::with_capacity(items.len());
        let mut unit = Unit::default();
        let mut need: Vec<StoreRead> = Vec::new();
        for (at, item) in items.iter().enumerate() {
            let index = offset + at;
            let seen = unwritten.as_ref().unwrap_or(answers);
            match self.run_one(item, &item_context(context, index), seen) {
                HandlerStep::Read(reads) => {
                    // Once an item waits, the ones after it run only for
                    // the reads they ask: what they come to waits for it.
                    if need.is_empty() {
                        if let Some(read) = reads.iter().find(|read| written(read, &unit.writes)) {
                            return refused(named(read_after_write(read), index, item));
                        }
                    }
                    for read in reads {
                        if !need.contains(&read) {
                            need.push(read);
                        }
                    }
                }
                HandlerStep::Done(_) if !need.is_empty() => {}
                HandlerStep::Done(Done {
                    response: Err(refusal),
                    ..
                }) => return refused(named(refusal, index, item)),
                HandlerStep::Done(Done {
                    response: Ok(result),
                    unit: wrote,
                }) => {
                    results.push(result);
                    if at + 1 < items.len() && !wrote.writes.is_empty() {
                        unwritten
                            .get_or_insert_with(|| answers.clone())
                            .reads
                            .retain(|(read, _)| !written(read, &wrote.writes));
                    }
                    unit.writes.extend(wrote.writes);
                    unit.signals.extend(wrote.signals);
                    unit.fresh
                        .extend(wrote.fresh.into_iter().map(|fresh| Fresh {
                            at: format!("/results/{at}{}", fresh.at),
                            ..fresh
                        }));
                }
            }
        }
        if !need.is_empty() {
            return HandlerStep::Read(need);
        }
        HandlerStep::Done(Done {
            response: Ok(json!({"results": results})),
            unit,
        })
    }
}

/// The batch a caller's items make, as the route and the MCP tool take
/// them: a list of objects, each a `kind` and a `type` with what the
/// request of that kind takes over HTTP.
///
/// | kind | members |
/// |------|---------|
/// | `create` | `data`, the row's own fields; `id`, its key, when `data` names none; `behaviors`, each use's create parameters by its id |
/// | `update` | `id`; `patch`, a merge patch of the row's own fields |
/// | `upsert` | `key`, the fields of one unique key; `data`, the row's other fields; `behaviors`, for a row it creates |
/// | `delete` | `id` |
/// | `restore` | `id`; `patch`, own fields the restored row takes (#1360) |
/// | `operation` | `id`; `operation`, by its name alone or as `<use>.<operation>`; `params` |
///
/// An update, a delete, a restore and an operation take `expectedVersion`, the
/// version the row is held to, and `preconditions`, each use's entry by
/// its id.
pub fn request_of(items: &Value) -> Result<Request, Refusal> {
    let Value::Array(given) = items else {
        return Err(Refusal::invalid_argument(
            "batch: items is a list of creates, updates, upserts, deletes, restores and operations",
        ));
    };
    if given.len() > MAX_BATCH_ITEMS {
        return Err(Refusal::invalid_argument(format!(
            "batch: {} items, and a batch holds at most {MAX_BATCH_ITEMS}",
            given.len()
        )));
    }
    let items = given
        .iter()
        .enumerate()
        .map(|(index, item)| {
            item_of(item).map_err(|message| {
                let mut details = Map::new();
                details.insert("item".into(), Value::from(index));
                Refusal {
                    details: Some(Box::new(details)),
                    ..Refusal::invalid_argument(format!("batch item {index}: {message}"))
                }
            })
        })
        .collect::<Result<Vec<Request>, Refusal>>()?;
    Ok(Request::Batch {
        items,
        offset: 0,
        total: None,
    })
}

// item_of reads one item of a batch as the request it is, or says what it
// lacks.
fn item_of(item: &Value) -> Result<Request, String> {
    let Value::Object(item) = item else {
        return Err("an item is an object with a kind and a type".to_owned());
    };
    let member = |name: &str| item.get(name).filter(|value| !value.is_null());
    let text = |name: &str| match member(name) {
        Some(Value::String(text)) if !text.is_empty() => Ok(text.clone()),
        Some(_) => Err(format!("{name} is a string")),
        None => Err(format!("{name} is required")),
    };
    let object = |name: &str| match member(name) {
        Some(Value::Object(object)) => Ok(object.clone()),
        Some(_) => Err(format!("{name} is an object")),
        None => Ok(Map::new()),
    };
    let expected_version = || match member("expectedVersion") {
        Some(version) => version
            .as_i64()
            .map(Some)
            .ok_or_else(|| "expectedVersion is a whole number".to_owned()),
        None => Ok(None),
    };
    let kind = text("kind")?;
    let allowed: &[&str] = match kind.as_str() {
        "create" => &["kind", "type", "id", "data", "behaviors"],
        "update" | "restore" => &[
            "kind",
            "type",
            "id",
            "patch",
            "expectedVersion",
            "preconditions",
        ],
        "upsert" => &["kind", "type", "key", "data", "behaviors"],
        "delete" => &["kind", "type", "id", "expectedVersion", "preconditions"],
        "operation" => &[
            "kind",
            "type",
            "id",
            "use",
            "operation",
            "params",
            "expectedVersion",
            "preconditions",
        ],
        other => {
            return Err(format!(
                "kind is create, update, upsert, delete, restore or operation, not {other}"
            ))
        }
    };
    if let Some(unknown) = item.keys().find(|key| !allowed.contains(&key.as_str())) {
        let a = if matches!(kind.as_str(), "update" | "upsert" | "operation") {
            "an"
        } else {
            "a"
        };
        return Err(format!("{a} {kind} has no \"{unknown}\""));
    }
    let type_name = text("type")?;
    Ok(match kind.as_str() {
        "create" => {
            if member("data").is_none() {
                return Err("data is required".to_owned());
            }
            let mut data = object("data")?;
            if member("id").is_some() {
                let id = text("id")?;
                data.entry("id").or_insert(Value::String(id));
            }
            Request::Create {
                type_name,
                data,
                params: object("behaviors")?,
            }
        }
        "update" => {
            if member("patch").is_none() {
                return Err("patch is required".to_owned());
            }
            Request::Update {
                type_name,
                id: text("id")?,
                patch: object("patch")?,
                preconditions: object("preconditions")?,
                expected_version: expected_version()?,
            }
        }
        "upsert" => {
            if member("key").is_none() {
                return Err("key is required".to_owned());
            }
            Request::Upsert {
                type_name,
                key: object("key")?,
                data: object("data")?,
                params: object("behaviors")?,
            }
        }
        "delete" => Request::Delete {
            type_name,
            id: text("id")?,
            preconditions: object("preconditions")?,
            expected_version: expected_version()?,
        },
        "restore" => Request::Restore {
            type_name,
            id: text("id")?,
            patch: object("patch")?,
            preconditions: object("preconditions")?,
            expected_version: expected_version()?,
        },
        _ => {
            let named = text("operation")?;
            let (use_id, operation) = match (member("use"), named.rsplit_once('.')) {
                (Some(_), _) => (text("use")?, named),
                (None, Some((use_id, operation))) => (use_id.to_owned(), operation.to_owned()),
                (None, None) => (String::new(), named),
            };
            Request::Operation {
                type_name,
                id: text("id")?,
                use_id,
                operation,
                params: member("params").cloned().unwrap_or(Value::Null),
                preconditions: object("preconditions")?,
                expected_version: expected_version()?,
            }
        }
    })
}

/// Whether a request is one a batch holds: a write of a row, or an
/// operation of one.
fn writes_rows(request: &Request) -> bool {
    matches!(
        request,
        Request::Create { .. }
            | Request::Update { .. }
            | Request::Upsert { .. }
            | Request::Delete { .. }
            | Request::Restore { .. }
            | Request::Operation { .. }
    )
}

/// The context an item runs with: the batch's, with a request id and a
/// UUID of the item's own.
fn item_context(context: &Context, index: usize) -> Context {
    Context {
        request: format!("{}#{index}", context.request),
        id: item_id(context.id, index),
        ..context.clone()
    }
}

/// The UUID of an item: the batch's for its first, and one drawn from it by
/// the index for each after, a version 4 UUID as the batch's is. The same
/// batch run again draws the same ones.
fn item_id(id: u128, index: usize) -> u128 {
    if index == 0 {
        return id;
    }
    // SplitMix64's finalizer, over each half with the index.
    fn mix(mut z: u64) -> u64 {
        z = (z ^ (z >> 30)).wrapping_mul(0xBF58_476D_1CE4_E5B9);
        z = (z ^ (z >> 27)).wrapping_mul(0x94D0_49BB_1331_11EB);
        z ^ (z >> 31)
    }
    let step = (index as u64).wrapping_mul(0x9E37_79B9_7F4A_7C15);
    let high = mix(((id >> 64) as u64) ^ step);
    let low = mix((id as u64) ^ high ^ step.rotate_left(32));
    let drawn = (u128::from(high) << 64) | u128::from(low);
    // The version (4) and the variant (RFC 9562's) in their bits.
    (drawn & !(0xF << 76) & !(0x3 << 62)) | (0x4 << 76) | (0x2 << 62)
}

/// What an item is, for the refusal that names it: its kind, its type and
/// its row.
fn described(item: &Request) -> String {
    match item {
        Request::Create { type_name, .. } => format!("create {type_name}"),
        Request::Update { type_name, id, .. } => format!("update {type_name} {id}"),
        Request::Upsert { type_name, .. } => format!("upsert {type_name}"),
        Request::Delete { type_name, id, .. } => format!("delete {type_name} {id}"),
        Request::Restore { type_name, id, .. } => format!("restore {type_name} {id}"),
        Request::Operation {
            type_name,
            id,
            operation,
            ..
        } => format!("{operation} {type_name} {id}"),
        other => serde_json::to_value(other)
            .ok()
            .and_then(|value| value.get("kind").and_then(Value::as_str).map(str::to_owned))
            .unwrap_or_default(),
    }
}

/// An item's refusal as the batch's: its code, status and class, its
/// message led by the item, and the item's index beside its details.
fn named(refusal: Refusal, index: usize, item: &Request) -> Refusal {
    let mut details = refusal.details.as_deref().cloned().unwrap_or_else(Map::new);
    details.insert("item".into(), Value::from(index));
    Refusal {
        message: format!(
            "batch item {index} ({}): {}",
            described(item),
            refusal.message
        ),
        details: Some(Box::new(details)),
        ..refusal
    }
}

fn read_after_write(read: &StoreRead) -> Refusal {
    Refusal::invalid_argument(format!(
        "it reads what an item before it writes ({}), and this store applies a batch as one unit, so each item reads the rows as they were before the batch: send it in a batch of its own",
        shown(read)
    ))
}

// shown is a read for a refusal's message: what it reads, in a few words.
fn shown(read: &StoreRead) -> String {
    match read {
        StoreRead::Live => "the live versions".to_owned(),
        StoreRead::Draft { type_name } => format!("the draft of {type_name}"),
        StoreRead::Row { type_name, id } | StoreRead::Deleted { type_name, id } => {
            format!("{type_name} {id}")
        }
        StoreRead::Rows { type_name }
        | StoreRead::Page { type_name, .. }
        | StoreRead::Holders { type_name, .. }
        | StoreRead::Reached { type_name, .. }
        | StoreRead::Linked { type_name, .. }
        | StoreRead::Holding { type_name, .. }
        | StoreRead::Matching { type_name, .. }
        | StoreRead::Neighbor { type_name, .. }
        | StoreRead::Above { type_name, .. }
        | StoreRead::Below { type_name, .. }
        | StoreRead::Groups { type_name, .. } => format!("rows of {type_name}"),
        StoreRead::SubRows {
            type_name,
            id,
            use_id,
            ..
        } => format!("what {use_id} keeps of {type_name} {id}"),
        StoreRead::TableSubRows {
            type_name, use_id, ..
        }
        | StoreRead::SharedRow {
            type_name, use_id, ..
        } => format!("what {use_id} keeps of {type_name}"),
        StoreRead::Armed {
            type_name,
            id,
            use_id,
            name,
        } => format!("the deadline {name} of {use_id} on {type_name} {id}"),
    }
}

/// Whether any of some writes changes what a read answers.
fn written(read: &StoreRead, writes: &[StoreWrite]) -> bool {
    writes.iter().any(|write| touches(read, write))
}

// same_row is whether two ids name one row: a UUID in either written form,
// anything else as text.
fn same_row(a: &str, b: &str) -> bool {
    a == b || matches!((uuid_of(a), uuid_of(b)), (Some(a), Some(b)) if a == b)
}

/// Whether a write changes what a read answers, erring toward yes: a read
/// across a type's rows is changed by any write of one of them.
fn touches(read: &StoreRead, write: &StoreWrite) -> bool {
    // The row a write of a row changes, a delete among them.
    let row = match write {
        StoreWrite::Insert { type_name, id, .. }
        | StoreWrite::Update { type_name, id, .. }
        | StoreWrite::Rewrite { type_name, id, .. }
        | StoreWrite::Delete { type_name, id, .. }
        | StoreWrite::Restore { type_name, id, .. }
        | StoreWrite::Purge { type_name, id, .. }
        | StoreWrite::Gone { type_name, id, .. } => Some((type_name.as_str(), id.as_str())),
        _ => None,
    };
    // The row a write drops what is kept of: its sub-table rows and its
    // deadlines.
    let dropped = match write {
        StoreWrite::Delete { type_name, id, .. }
        | StoreWrite::Purge { type_name, id, .. }
        | StoreWrite::Gone { type_name, id, .. } => Some((type_name.as_str(), id.as_str())),
        _ => None,
    };
    match read {
        StoreRead::Live => matches!(write, StoreWrite::PutVersion { .. }),
        StoreRead::Draft { type_name } => matches!(
            write,
            StoreWrite::PutDraft { type_name: written, .. }
                | StoreWrite::PutVersion { type_name: written, .. } if written == type_name
        ),
        StoreRead::Row { type_name, id } | StoreRead::Deleted { type_name, id } => {
            row.is_some_and(|(written, row)| written == type_name && same_row(row, id))
        }
        StoreRead::Rows { type_name }
        | StoreRead::Page { type_name, .. }
        | StoreRead::Holders { type_name, .. }
        | StoreRead::Reached { type_name, .. }
        | StoreRead::Linked { type_name, .. }
        | StoreRead::Holding { type_name, .. }
        | StoreRead::Matching { type_name, .. }
        | StoreRead::Neighbor { type_name, .. }
        | StoreRead::Above { type_name, .. }
        | StoreRead::Below { type_name, .. }
        | StoreRead::Groups { type_name, .. } => {
            row.is_some_and(|(written, _)| written == type_name)
        }
        StoreRead::SubRows {
            type_name,
            id,
            use_id,
            table,
        } => {
            dropped.is_some_and(|(written, row)| written == type_name && same_row(row, id))
                || match write {
                    StoreWrite::SubRow {
                        type_name: written,
                        id: row,
                        use_id: used,
                        table: kept,
                        ..
                    } => {
                        written == type_name && same_row(row, id) && used == use_id && kept == table
                    }
                    StoreWrite::DropUse {
                        type_name: written,
                        use_id: used,
                        ..
                    } => written == type_name && used == use_id,
                    _ => false,
                }
        }
        StoreRead::TableSubRows {
            type_name,
            use_id,
            table,
        } => {
            dropped.is_some_and(|(written, _)| written == type_name)
                || match write {
                    StoreWrite::SubRow {
                        type_name: written,
                        use_id: used,
                        table: kept,
                        ..
                    } => written == type_name && used == use_id && kept == table,
                    StoreWrite::DropUse {
                        type_name: written,
                        use_id: used,
                        ..
                    } => written == type_name && used == use_id,
                    _ => false,
                }
        }
        StoreRead::SharedRow {
            type_name,
            use_id,
            table,
            key,
        } => match write {
            StoreWrite::SharedRow {
                type_name: written,
                use_id: used,
                table: kept,
                key: held,
                ..
            } => written == type_name && used == use_id && kept == table && held == key,
            StoreWrite::DropUse {
                type_name: written,
                use_id: used,
                ..
            } => written == type_name && used == use_id,
            _ => false,
        },
        StoreRead::Armed {
            type_name,
            id,
            use_id,
            name,
        } => {
            dropped.is_some_and(|(written, row)| written == type_name && same_row(row, id))
                || match write {
                    StoreWrite::Arm {
                        type_name: written,
                        id: row,
                        use_id: used,
                        name: armed,
                        ..
                    }
                    | StoreWrite::Clear {
                        type_name: written,
                        id: row,
                        use_id: used,
                        name: armed,
                    }
                    | StoreWrite::Spend {
                        type_name: written,
                        id: row,
                        use_id: used,
                        name: armed,
                        ..
                    }
                    | StoreWrite::Release {
                        type_name: written,
                        id: row,
                        use_id: used,
                        name: armed,
                        ..
                    } => {
                        written == type_name && same_row(row, id) && used == use_id && armed == name
                    }
                    StoreWrite::ClearUse {
                        type_name: written,
                        use_id: used,
                    } => written == type_name && used == use_id,
                    _ => false,
                }
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn an_items_uuid_is_a_version_4_uuid_of_its_own() {
        let batch = 0x1234_5678_9abc_4def_8123_4567_89ab_cdef_u128;
        assert_eq!(item_id(batch, 0), batch);
        let mut seen = std::collections::BTreeSet::new();
        for index in 0..MAX_BATCH_ITEMS {
            let id = item_id(batch, index);
            assert_eq!((id >> 76) & 0xF, 4, "version of item {index}");
            assert_eq!((id >> 62) & 0x3, 2, "variant of item {index}");
            assert!(seen.insert(id), "item {index} drew an earlier item's");
            assert_eq!(id, item_id(batch, index), "a run again draws the same");
        }
    }

    #[test]
    fn a_write_touches_the_reads_it_changes() {
        let insert = StoreWrite::Insert {
            type_name: "Task".into(),
            id: "t1".into(),
            data: Map::new(),
            owned: Default::default(),
            by: None,
        };
        let row = |type_name: &str, id: &str| StoreRead::Row {
            type_name: type_name.into(),
            id: id.into(),
        };
        assert!(touches(&row("Task", "t1"), &insert));
        assert!(!touches(&row("Task", "t2"), &insert));
        assert!(!touches(&row("Note", "t1"), &insert));
        assert!(touches(
            &StoreRead::Rows {
                type_name: "Task".into()
            },
            &insert
        ));
        assert!(!touches(&StoreRead::Live, &insert));
        let delete = StoreWrite::Delete {
            type_name: "Task".into(),
            id: "t1".into(),
            expected: None,
            by: None,
            owned: Default::default(),
        };
        let kept = StoreRead::SubRows {
            type_name: "Task".into(),
            id: "t1".into(),
            use_id: "Comments".into(),
            table: "messages".into(),
        };
        assert!(touches(&kept, &delete));
        assert!(!touches(&kept, &insert));
        let armed = StoreRead::Armed {
            type_name: "Task".into(),
            id: "t1".into(),
            use_id: "Reminders".into(),
            name: "due".into(),
        };
        assert!(touches(&armed, &delete));
        assert!(touches(
            &armed,
            &StoreWrite::Arm {
                type_name: "Task".into(),
                id: "t1".into(),
                use_id: "Reminders".into(),
                name: "due".into(),
                at: 1,
                payload: Value::Null,
            }
        ));
    }
}
