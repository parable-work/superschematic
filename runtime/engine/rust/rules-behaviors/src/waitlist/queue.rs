//! Shared rows implement a doubly linked FIFO. Joining, withdrawing and
//! promoting touch a constant number of rows, independent of queue length.
//! A membership survives promotion until the offer is resolved. Every
//! write checks the resource's queue version, including a direct reserve
//! that saw an empty queue, so a racing join makes it retry.

use serde_json::{json, Map, Value};
use sha2::{Digest, Sha256};
use superschematic_rules::{Cx, Hook, Refusal, SharedRow, Veto};

use super::{resource_error, subjects, supply, WaitlistConfig, POSITION, STATE};

type Claim<'a> = Cx<'a, WaitlistConfig>;
const QUEUES: &str = "queues";
const ENTRIES: &str = "entries";

// Fixed-size database keys, even when a principal's name is long.
// Serializing a tuple keeps boundaries unambiguous for text identities.
fn index(parts: [&str; 2]) -> String {
    let digest = Sha256::digest(json!(parts).to_string().as_bytes());
    digest.iter().map(|b| format!("{b:02x}")).collect()
}

fn identity(cx: &Claim<'_>, field: &str, kind: &str) -> Hook<String> {
    let value = cx.own_field(field);
    let key = value
        .as_ref()
        .and_then(Value::as_str)
        .filter(|key| !key.is_empty())
        .ok_or_else(|| cx.veto(resource_error()))?;
    if kind == "string" {
        return Ok(key.to_owned());
    }
    subjects::uuid_value(key)
        .map(subjects::uuid_wire)
        .ok_or_else(|| cx.veto(resource_error()))
}

fn link(entry: &SharedRow, field: &str) -> Option<String> {
    entry
        .value(field)
        .and_then(Value::as_str)
        .map(str::to_owned)
}

fn read(cx: &Claim<'_>, key: &str) -> Hook<SharedRow> {
    cx.shared_row(ENTRIES, key)?
        .ok_or_else(|| cx.defect("a waitlist entry is missing"))
}

fn set_link(cx: &Claim<'_>, key: &str, field: &str, target: Option<&str>) -> Hook<()> {
    let entry = read(cx, key)?;
    cx.update_shared(
        ENTRIES,
        key,
        entry.version,
        Map::from_iter([(field.to_owned(), json!(target))]),
    )
}

fn order() -> Veto {
    Veto::new("an earlier claim is still waiting for this resource").with_code("waitlist_order")
}

pub(super) struct Queue {
    scope: String,
    membership: String,
    version: Option<i64>,
    last: i64,
    head: Option<String>,
    tail: Option<String>,
}

impl Queue {
    pub(super) fn open(cx: &Claim<'_>) -> Hook<Self> {
        let config = cx.config();
        let resource = identity(cx, &config.resource, &config.resource_type)?;
        let claimant = identity(cx, &config.claimant, &config.claimant_type)?;
        let scope = index([&config.schema, &resource]);
        let membership = index([&scope, &claimant]);
        cx.lock(format!("Waitlist/{}/{scope}", cx.type_name()))?;
        let held = cx.shared_row(QUEUES, &scope)?;
        let row = held.as_ref();
        Ok(Self {
            scope,
            membership,
            version: row.map(|row| row.version),
            last: row
                .and_then(|row| row.value("last"))
                .and_then(supply::integer)
                .unwrap_or(0),
            head: row.and_then(|row| link(row, "head")),
            tail: row.and_then(|row| link(row, "tail")),
        })
    }

    fn save(&self, cx: &Claim<'_>, notify: bool) -> Hook<()> {
        let fields = Map::from_iter([
            ("last".into(), json!(self.last)),
            ("head".into(), json!(self.head)),
            ("tail".into(), json!(self.tail)),
        ]);
        match self.version {
            None => cx.insert_shared(QUEUES, &self.scope, fields)?,
            Some(version) => cx.update_shared(QUEUES, &self.scope, version, fields)?,
        }
        if let Some(head) = self.head.as_deref().filter(|_| notify) {
            let next = read(cx, head)?;
            let position = next
                .value(POSITION)
                .and_then(supply::integer)
                .ok_or_else(|| cx.defect("the waiting claim has no ticket"))?;
            let claim =
                link(&next, "claim").ok_or_else(|| cx.defect("the waiting claim has no key"))?;
            cx.emit(
                "promotionRequested",
                json!({"claim":claim, "position":position}),
            )?;
        }
        Ok(())
    }

    // A direct reservation also acquires a membership, but has no waiting links.
    pub(super) fn join(mut self, cx: &Claim<'_>, waiting: bool) -> Hook<i64> {
        if cx.shared_row(ENTRIES, &self.membership)?.is_some() {
            return Err(cx.veto(
                Veto::new("this claimant already has an active request for this resource")
                    .with_code("waitlist_duplicate"),
            ));
        }
        if !waiting && self.head.is_some() {
            return Err(cx.veto(order()));
        }
        self.last = self
            .last
            .checked_add(1)
            .filter(|p| *p <= supply::MAX_SAFE_INTEGER)
            .ok_or_else(|| Refusal::invalid_argument("the waitlist ticket counter is exhausted"))?;
        let key = cx
            .key()
            .ok_or_else(|| cx.defect("waitlist operations require a keyed row"))?;
        let mut fields = Map::from_iter([
            ("claim".into(), json!(key)),
            (POSITION.into(), json!(self.last)),
        ]);
        let became_head = waiting && self.head.is_none();
        if waiting {
            if let Some(tail) = self.tail.as_deref() {
                set_link(cx, tail, "following", Some(&self.membership))?;
                fields.insert("previous".into(), json!(tail));
            } else {
                self.head = Some(self.membership.clone());
            }
            self.tail = Some(self.membership.clone());
        }
        cx.insert_shared(ENTRIES, &self.membership, fields)?;
        self.save(cx, became_head)?;
        Ok(self.last)
    }

    fn entry(&self, cx: &Claim<'_>) -> Hook<(SharedRow, i64)> {
        let entry = read(cx, &self.membership)?;
        let position = cx
            .get(POSITION)
            .as_ref()
            .and_then(supply::integer)
            .filter(|p| Some(*p) == entry.value(POSITION).and_then(supply::integer))
            .ok_or_else(|| cx.defect("the claim does not hold the current waitlist ticket"))?;
        Ok((entry, position))
    }

    fn unlink(&mut self, cx: &Claim<'_>, entry: &SharedRow) -> Hook<()> {
        let previous = link(entry, "previous");
        let following = link(entry, "following");
        if let Some(before) = &previous {
            set_link(cx, before, "following", following.as_deref())?;
        } else {
            self.head.clone_from(&following);
        }
        if let Some(after) = &following {
            set_link(cx, after, "previous", previous.as_deref())?;
        } else {
            self.tail = previous;
        }
        Ok(())
    }

    pub(super) fn promote(mut self, cx: &Claim<'_>) -> Hook<i64> {
        if self.head.as_ref() != Some(&self.membership) {
            return Err(cx.veto(order()));
        }
        let (entry, position) = self.entry(cx)?;
        self.unlink(cx, &entry)?;
        if entry.value("following").is_some() {
            cx.update_shared(
                ENTRIES,
                &self.membership,
                entry.version,
                Map::from_iter([("following".into(), Value::Null)]),
            )?;
        }
        self.save(cx, true)?;
        Ok(position)
    }

    pub(super) fn remove(mut self, cx: &Claim<'_>) -> Hook<()> {
        let (entry, _) = self.entry(cx)?;
        let waiting = cx.get(STATE) == Some(json!("waiting"));
        let notify = !waiting || self.head.as_ref() == Some(&self.membership);
        if waiting {
            self.unlink(cx, &entry)?;
        }
        cx.delete_shared(ENTRIES, &self.membership, entry.version)?;
        self.save(cx, notify)
    }
}
