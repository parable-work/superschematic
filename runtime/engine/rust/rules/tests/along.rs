//! A restore, a purge and the rows a delete, a restore or a purge takes
//! along (#1360), through the core's public API with two toy behaviors: Nest
//! keeps a type's rows in a tree by their `parentId` and has each of the
//! three take what is below, and Watch vetoes, reads and emits on every row
//! one of them reaches.

use std::collections::{BTreeMap, BTreeSet};

use serde_json::{json, Map, Value};

use superschematic_rules::{
    Action, Along, AlongOf, AlongRow, Answer, Behavior, Caller, Change, ChangeSet, Command,
    ConfigError, ConfigTarget, Core, Cursor, Cx, DeadlineChange, DeadlineRef, Declaration,
    GuardRequest, Hook, KeyedRow, LinkedRows, LockKey, Outcome, ReadRequest, Refusal, Row,
    RowChange, RowRef, RowWrite, SchemaIssue, Source, SubRow, TypeSpec, UseSpec, ValidationIssue,
    ValidationRequest, Veto, View, Walk, WriteKind,
};

const NOW: i64 = 1_000_000;
const DEPTH: u32 = 64;

// ---- the toy behaviors ----

// Nest: a delete takes every live row below and marks each with the key of
// the command's row, a restore brings back the rows so marked and frees the
// row from a parent that is not live, and a purge takes every deleted row
// below, `atOnce` at most and the farthest first.
struct Nest;

fn page(config: &Value) -> usize {
    config
        .get("page")
        .and_then(Value::as_u64)
        .map_or(500, |page| page as usize)
}

fn below(cx: &Cx<'_, Value>, walk: Walk) -> Hook<Vec<KeyedRow>> {
    let key = cx.key().unwrap_or_default();
    let limit = page(cx.config());
    let mut rows: Vec<KeyedRow> = Vec::new();
    loop {
        let after = rows
            .last()
            .map(|row| Cursor::new(row.depth.unwrap_or_default(), &row.key));
        let read = cx.read_below("Page", "parentId", key, DEPTH, limit, after, walk)?;
        rows.extend(read.rows.iter().cloned());
        if !read.more {
            return Ok(rows);
        }
    }
}

impl Behavior for Nest {
    type Config = Value;

    fn declaration(&self) -> Declaration {
        Declaration::new("Nest")
            .field("takenWith")
            .purges("purge")
            .operation("lookUp", false)
    }

    fn parse_config(&self, raw: &Value, _: &ConfigTarget<'_>) -> Result<Value, ConfigError> {
        Ok(raw.clone())
    }

    fn along(&self, cx: &Cx<'_, Value>, what: AlongOf) -> Hook<Along> {
        cx.lock("Nest/Page")?;
        let key = cx.key().unwrap_or_default();
        let mut along = Along::default();
        match what {
            AlongOf::Delete => {
                along.rows = below(cx, Walk::default())?
                    .into_iter()
                    .map(|below| AlongRow::new(below.key, below.row).with("takenWith", key))
                    .collect();
            }
            AlongOf::Restore => {
                let root = cx
                    .get("takenWith")
                    .and_then(|root| root.as_str().map(str::to_owned))
                    .unwrap_or_else(|| key.to_owned());
                along.rows = below(cx, Walk::deleted())?
                    .into_iter()
                    .filter(|below| {
                        below.row.owned("Nest", "takenWith") == Some(&json!(root.clone()))
                    })
                    .map(|below| AlongRow::new(below.key, below.row).with("takenWith", Value::Null))
                    .collect();
                along.set.insert("takenWith".into(), Value::Null);
                if let Some(parent) = cx.own_field("parentId") {
                    let parent = parent.as_str().unwrap_or_default();
                    if cx.row_of("Page", parent)?.is_none() {
                        along.patch.insert("parentId".into(), Value::Null);
                    }
                }
            }
            AlongOf::Purge => {
                let mut rows = below(cx, Walk::deleted())?;
                let most = cx
                    .config()
                    .get("atOnce")
                    .and_then(Value::as_u64)
                    .map_or(usize::MAX, |most| most as usize);
                if rows.len() > most {
                    rows = rows.split_off(rows.len() - most);
                    along.stays = true;
                    cx.arm("purge", cx.now(), Value::Null)?;
                }
                along.rows = rows
                    .into_iter()
                    .map(|below| AlongRow::new(below.key, below.row))
                    .collect();
            }
            _ => {}
        }
        // What a use may not ask for, by the config's name for it.
        match cx.config().get("wrong").and_then(Value::as_str) {
            Some("own") => along.rows.push(AlongRow::new(
                key,
                cx.row_of("Page", key)?.unwrap_or_default(),
            )),
            Some("field") => {
                along.set.insert("elsewhere".into(), json!(1));
            }
            Some("patch") => {
                along.patch.insert("title".into(), json!("x"));
            }
            Some("stays") => along.stays = true,
            Some("set") => {
                along.set.insert("takenWith".into(), json!("x"));
            }
            _ => {}
        }
        Ok(along)
    }

    fn operation(&self, cx: &Cx<'_, Value>, _: &str, _: &Value) -> Hook<Value> {
        let key = cx.key().unwrap_or_default();
        let keys = |rows: &LinkedRows| {
            rows.rows
                .iter()
                .map(|row| json!([row.key, row.depth]))
                .collect::<Vec<_>>()
        };
        if cx.config().get("wrong").is_some() {
            cx.read_below(
                "Page",
                "parentId",
                key,
                2,
                10,
                None,
                Walk {
                    write: true,
                    ..Walk::default()
                },
            )?;
        }
        Ok(json!({
            "above": keys(cx.read_above("Page", "parentId", key, DEPTH, false)?),
            "readable": keys(cx.read_above("Page", "parentId", key, DEPTH, true)?),
            "writable": keys(cx.read_below("Page", "parentId", key, DEPTH, 10, None, Walk::writable())?),
            "deleted": cx.row_deleted("Page", "d1")?.is_some(),
            "live": cx.row_deleted("Page", key)?.is_some(),
            "mine": cx.row_of_to_write("Page", key)?.is_some(),
        }))
    }

    fn after_change(&self, cx: &Cx<'_, Value>, change: &Change<'_>) -> Hook<()> {
        // The row the caller deleted alone goes for good later: one taken
        // along reads the mark the delete's stamp writes.
        if *change == Change::Delete && cx.get("takenWith").is_none() {
            cx.arm("purge", cx.now() + 30, Value::Null)?;
        }
        Ok(())
    }
}

// Watch: a guard that reads the row's notes and vetoes a delete or a restore
// of a row that is `kept`, a validation that refuses an empty title, and an
// event for each change a row hears. Its config's `writes` has its
// after-change hook write to the row, and `also` has it read a row of its
// own there.
struct Watch;

impl Behavior for Watch {
    type Config = Value;

    fn declaration(&self) -> Declaration {
        Declaration::new("Watch")
            .field("seen")
            .table("notes")
            .arms_deadlines()
            .operation("touch", true)
            .event("heard")
            .veto("kept")
            .preconditions()
    }

    fn parse_config(&self, raw: &Value, _: &ConfigTarget<'_>) -> Result<Value, ConfigError> {
        Ok(raw.clone())
    }

    fn check_precondition(&self, _: &Value, entry: &Value) -> Vec<SchemaIssue> {
        match entry.get("token") {
            Some(token) if token.is_i64() => Vec::new(),
            _ => vec![SchemaIssue::new("/token", "must be integer")],
        }
    }

    fn guard(&self, view: &View<'_, Value>, request: &GuardRequest<'_>) -> Hook<Option<Veto>> {
        let title = match request {
            GuardRequest::Delete => view.own_field("title"),
            GuardRequest::Restore { after, .. } => after.get("title").cloned(),
            _ => return Ok(None),
        };
        if view.config().get("tokens").is_some()
            && view
                .precondition()
                .and_then(|entry| entry.get("token"))
                .is_none()
        {
            return Ok(Some(Veto::new(format!(
                "{} is asked with no token",
                title.unwrap_or_default()
            ))));
        }
        if view
            .sub_rows("notes")?
            .iter()
            .any(|note| note.key == "kept")
        {
            return Ok(Some(Veto::new("it is kept").with_code("kept")));
        }
        Ok(None)
    }

    fn validate(
        &self,
        _: &View<'_, Value>,
        request: &ValidationRequest<'_>,
    ) -> Hook<Vec<ValidationIssue>> {
        let ValidationRequest::Update { after, .. } = request else {
            return Ok(Vec::new());
        };
        Ok(match after.get("title") {
            Some(Value::String(title)) if title.is_empty() => {
                vec![ValidationIssue::new("title", "minLength", "title is empty")]
            }
            _ => Vec::new(),
        })
    }

    fn operation(&self, cx: &Cx<'_, Value>, _: &str, _: &Value) -> Hook<Value> {
        cx.set("seen", true)?;
        Ok(Value::Null)
    }

    fn after_change(&self, cx: &Cx<'_, Value>, change: &Change<'_>) -> Hook<()> {
        let mut heard = json!({"kind": change.kind(), "title": cx.own_field("title")});
        if let Change::Restore { before } = change {
            heard["before"] = json!(before.get("title"));
        }
        if cx.config().get("also").is_some() {
            heard["notes"] = json!(cx
                .read_sub_rows("Page", cx.key().unwrap_or_default(), "Watch", "notes")?
                .len());
        }
        cx.emit("heard", heard)?;
        match cx.config().get("writes").and_then(Value::as_str) {
            Some("set") => cx.set("seen", true),
            Some("note") => cx.insert_row("notes", "n1", Map::new()),
            Some("arm") => cx.arm("later", cx.now(), Value::Null),
            Some("call") => cx
                .call_on("Page", "p2", "Watch", "touch", &json!({}))
                .map(|_| ()),
            _ => Ok(()),
        }
    }
}

// ---- the host ----

// Rows in memory, the soft-deleted ones apart, every read and lock in order,
// and how many rounds the core ran.
#[derive(Clone, Default)]
struct Pages {
    live: BTreeMap<String, Row>,
    deleted: BTreeMap<String, Row>,
    notes: BTreeMap<String, Vec<SubRow>>,
    hidden: BTreeSet<String>,
    log: Vec<String>,
    // A row another writer puts under a parent once the first lock is held.
    late: Option<(String, Row)>,
}

fn row(own: Value, owned: Value, version: i64) -> Row {
    serde_json::from_value(json!({"own": own, "owned": owned, "version": version})).expect("a row")
}

impl Pages {
    fn page(mut self, key: &str, parent: Option<&str>) -> Self {
        self.live.insert(
            key.into(),
            row(json!({"title": key, "parentId": parent}), json!({}), 1),
        );
        self
    }

    fn trashed(mut self, key: &str, parent: Option<&str>, with: Option<&str>) -> Self {
        self.deleted.insert(
            key.into(),
            row(
                json!({"title": key, "parentId": parent}),
                json!({"Nest": {"takenWith": with}}),
                4,
            ),
        );
        self
    }

    fn kept(mut self, key: &str) -> Self {
        self.notes
            .insert(key.into(), vec![SubRow::new("kept", Map::new())]);
        self
    }

    fn walk(&self, rows: &BTreeMap<String, Row>, from: &str, depth: u32) -> Vec<KeyedRow> {
        let mut seen = BTreeSet::from([from.to_owned()]);
        let mut level = vec![from.to_owned()];
        let mut found = Vec::new();
        for at in 1..=depth {
            let mut next = Vec::new();
            for (key, row) in rows {
                let parent = row.own.get("parentId").and_then(Value::as_str);
                if parent.is_some_and(|parent| level.iter().any(|key| key == parent))
                    && seen.insert(key.clone())
                {
                    next.push(key.clone());
                    found.push(KeyedRow::new(key, row.clone()).at_depth(at));
                }
            }
            level = next;
        }
        found
    }
}

impl Source for Pages {
    fn answer(&mut self, request: &ReadRequest) -> Result<Answer, Refusal> {
        self.log
            .push(serde_json::to_string(request).unwrap_or_default());
        match request {
            ReadRequest::Row {
                key,
                as_caller,
                deleted,
                ..
            } => {
                let rows = if *deleted { &self.deleted } else { &self.live };
                let seen = !as_caller || !self.hidden.contains(key);
                Ok(Answer::Row(rows.get(key).filter(|_| seen).cloned()))
            }
            ReadRequest::SubRows { key, .. } => Ok(Answer::SubRows(
                self.notes.get(key).cloned().unwrap_or_default(),
            )),
            ReadRequest::Above {
                key,
                depth,
                as_caller,
                ..
            } => {
                let mut rows = Vec::new();
                let mut at = key.clone();
                for depth in 1..=*depth {
                    let parent = self
                        .live
                        .get(&at)
                        .and_then(|row| row.own.get("parentId"))
                        .and_then(Value::as_str);
                    let Some((parent, row)) =
                        parent.and_then(|parent| Some((parent, self.live.get(parent)?)))
                    else {
                        break;
                    };
                    if !as_caller || !self.hidden.contains(parent) {
                        rows.push(KeyedRow::new(parent, row.clone()).at_depth(depth));
                    }
                    at = parent.to_owned();
                }
                Ok(Answer::Linked(LinkedRows { rows, more: false }))
            }
            ReadRequest::Below {
                key,
                depth,
                after,
                limit,
                as_caller,
                deleted,
                ..
            } => {
                let of = if *deleted { &self.deleted } else { &self.live };
                let mut rows = self.walk(of, key, *depth);
                rows.retain(|row| {
                    let at = Cursor::new(row.depth.unwrap_or_default(), &row.key);
                    after.as_ref().is_none_or(|after| at > *after)
                        && (!as_caller || !self.hidden.contains(&row.key))
                });
                let more = rows.len() > *limit;
                rows.truncate(*limit);
                Ok(Answer::Linked(LinkedRows { rows, more }))
            }
            other => Err(Refusal::internal(format!("an unexpected read: {other:?}"))),
        }
    }

    fn lock(&mut self, key: &LockKey) -> Result<(), Refusal> {
        self.log.push(format!("lock {}", key.as_str()));
        if let Some((key, row)) = self.late.take() {
            self.live.insert(key, row);
        }
        Ok(())
    }
}

fn core() -> Core {
    Core::new().with(Nest).with(Watch)
}

fn spec(nest: Value, watch: Value) -> TypeSpec {
    TypeSpec::new("Page")
        .with(UseSpec::on_type("Nest", nest))
        .with(UseSpec::on_type("Watch", watch))
}

fn plain() -> TypeSpec {
    spec(json!({}), json!({}))
}

fn command(action: Action) -> Command {
    Command::new(Caller::new("alice", ["pages"]), NOW, action).with_request("r1")
}

fn delete(key: &str) -> Command {
    command(Action::Delete { key: key.into() })
}

fn restore(key: &str, patch: Value) -> Command {
    command(Action::Restore {
        key: key.into(),
        patch: patch.as_object().cloned().unwrap_or_default(),
    })
}

fn purge(key: &str) -> Command {
    command(Action::Deadline {
        key: key.into(),
        use_id: "Nest".into(),
        name: "purge".into(),
        at: NOW,
        payload: Value::Null,
    })
}

fn changed(outcome: Outcome) -> ChangeSet {
    match outcome {
        Outcome::Changed(changes) => *changes,
        Outcome::Refused(refusal) => panic!("refused: {}", refusal.error_json()),
    }
}

fn refused(outcome: Outcome) -> Refusal {
    match outcome {
        Outcome::Refused(refusal) => refusal,
        Outcome::Changed(changes) => panic!("changed: {changes:?}"),
    }
}

fn written(changes: &ChangeSet) -> Value {
    serde_json::to_value(&changes.rows).expect("row writes")
}

fn heard(changes: &ChangeSet) -> Vec<(String, String)> {
    changes
        .events
        .iter()
        .map(|event| {
            (
                event.row.key.clone().unwrap_or_default(),
                event.payload["kind"]
                    .as_str()
                    .unwrap_or_default()
                    .to_owned(),
            )
        })
        .collect()
}

fn of(rows: &[(&str, &str)]) -> Vec<(String, String)> {
    rows.iter()
        .map(|(key, kind)| ((*key).to_owned(), (*kind).to_owned()))
        .collect()
}

// p1 > p2 > p4, p1 > p3, and p9 beside them.
fn tree() -> Pages {
    Pages::default()
        .page("p1", None)
        .page("p2", Some("p1"))
        .page("p3", Some("p1"))
        .page("p4", Some("p2"))
        .page("p9", None)
}

// ---- a delete ----

#[test]
fn a_delete_writes_the_rows_it_takes_farthest_first_and_its_own_last() {
    let changes = changed(core().drive(&plain(), &delete("p1"), &mut tree()));
    assert_eq!(
        written(&changes),
        json!([
            {"kind": "delete", "type": "Page", "key": "p4", "expectedVersion": 1, "owned": {"Nest": {"takenWith": "p1"}}},
            {"kind": "delete", "type": "Page", "key": "p3", "expectedVersion": 1, "owned": {"Nest": {"takenWith": "p1"}}},
            {"kind": "delete", "type": "Page", "key": "p2", "expectedVersion": 1, "owned": {"Nest": {"takenWith": "p1"}}},
            {"kind": "delete", "type": "Page", "key": "p1", "expectedVersion": 1},
        ])
    );
    // The hooks run on the command's row, then on each row it took, nearest
    // first, and the deadline that purges is armed on the deleted row.
    assert_eq!(
        heard(&changes),
        of(&[
            ("p1", "delete"),
            ("p2", "delete"),
            ("p3", "delete"),
            ("p4", "delete")
        ])
    );
    assert_eq!(
        changes.deadlines,
        [DeadlineChange::Arm {
            row: RowRef::new("Page", Some("p1")),
            use_id: "Nest".into(),
            name: "purge".into(),
            at: NOW + 30,
            payload: Value::Null,
        }]
    );
    // A delete that takes nothing along writes its row as it always did.
    let alone = changed(core().drive(&plain(), &delete("p9"), &mut tree()));
    assert_eq!(
        written(&alone),
        json!([{"kind": "delete", "type": "Page", "key": "p9", "expectedVersion": 1}])
    );
}

#[test]
fn a_veto_from_a_row_taken_along_refuses_the_delete_and_does_not_name_the_row() {
    let refusal = refused(core().drive(&plain(), &delete("p1"), &mut tree().kept("p4")));
    assert_eq!(refusal.class, "BehaviorVetoError");
    assert_eq!(
        refusal.message,
        "behavior Watch vetoes delete of Page: it is kept"
    );
    assert_eq!(
        Value::Object(*refusal.details.expect("details")),
        json!({"behavior": "Watch", "action": "delete", "reason": "it is kept", "vetoCode": "kept"})
    );
    // The command's own row is the caller's to name.
    let refusal = refused(core().drive(&plain(), &delete("p1"), &mut tree().kept("p1")));
    assert_eq!(
        refusal.message,
        "behavior Watch vetoes delete of Page p1: it is kept"
    );
}

#[test]
fn a_thousand_rows_cost_the_rounds_of_a_few() {
    let mut rounds = Vec::new();
    for (count, page) in [(3, 500), (1000, 500), (1000, 1000)] {
        let mut pages = Pages::default().page("p", None);
        for n in 0..count {
            // Ten a level.
            let parent = if n < 10 {
                "p".to_owned()
            } else {
                format!("p{:04}", n - 10)
            };
            pages = pages.page(&format!("p{n:04}"), Some(&parent));
        }
        let spec = spec(json!({"page": page}), json!({"also": true}));
        let command = delete("p");
        let core = core();
        let mut answers = superschematic_rules::Answers::new();
        let mut asked = 0;
        let changes = loop {
            asked += 1;
            match core.run(&spec, &command, &answers) {
                superschematic_rules::Step::Read(requests) => {
                    for request in requests {
                        let answer = pages.answer(&request).expect("an answer");
                        answers.answer(request, answer);
                    }
                }
                superschematic_rules::Step::Lock(keys) => {
                    for key in keys {
                        answers.hold(key);
                    }
                }
                superschematic_rules::Step::Done(outcome) => break changed(outcome),
            }
        };
        assert_eq!(changes.rows.len(), count.min(640) + 1, "64 levels of ten");
        rounds.push(asked);
    }
    // One more page of the walk is one more round, and no row costs one.
    assert_eq!(rounds[1], rounds[0] + 1, "{rounds:?}");
    assert_eq!(rounds[2], rounds[0], "{rounds:?}");
    assert!(rounds[1] <= 10, "{rounds:?}");
}

#[test]
fn the_first_row_in_order_refuses_even_when_it_waited() {
    // p2's notes and p4's are asked for in one round; both refuse, and the
    // caller is told of the nearer.
    let mut pages = tree().kept("p2").kept("p4");
    let refusal = refused(core().drive(&plain(), &delete("p1"), &mut pages));
    assert_eq!(
        refusal.message,
        "behavior Watch vetoes delete of Page: it is kept"
    );
    let notes: Vec<&String> = pages
        .log
        .iter()
        .filter(|read| read.contains("subRows"))
        .collect();
    let first = notes
        .iter()
        .position(|read| read.contains("\"p2\""))
        .expect("p2's notes");
    assert!(notes[first + 1].contains("\"p3\""), "{notes:?}");
    assert!(notes[first + 2].contains("\"p4\""), "{notes:?}");
}

#[test]
fn a_walk_made_before_a_lock_is_asked_for_again_under_it() {
    let mut pages = tree();
    pages.late = Some(("p5".into(), row(json!({"parentId": "p4"}), json!({}), 1)));
    // `early` asks for the walk before the lock, as a first pass over the
    // rows to lock does.
    struct Early;
    impl Behavior for Early {
        type Config = Value;
        fn declaration(&self) -> Declaration {
            Declaration::new("Early")
        }
        fn parse_config(&self, raw: &Value, _: &ConfigTarget<'_>) -> Result<Value, ConfigError> {
            Ok(raw.clone())
        }
        fn along(&self, cx: &Cx<'_, Value>, _: AlongOf) -> Hook<Along> {
            let rows = below(cx, Walk::default())?;
            cx.lock("Early")?;
            Ok(Along {
                rows: rows
                    .into_iter()
                    .map(|below| AlongRow::new(below.key, below.row))
                    .collect(),
                ..Along::default()
            })
        }
    }
    let spec = TypeSpec::new("Page").with(UseSpec::on_type("Early", json!({})));
    let changes = changed(
        Core::new()
            .with(Early)
            .drive(&spec, &delete("p1"), &mut pages),
    );
    let keys: Vec<_> = changes.rows.iter().filter_map(RowWrite::key).collect();
    assert_eq!(keys, ["p5", "p4", "p3", "p2", "p1"]);
    let walks = pages.log.iter().filter(|read| read.contains("below"));
    assert_eq!(walks.count(), 2, "{:?}", pages.log);
}

#[test]
fn a_hook_writes_nothing_on_a_row_the_command_deletes() {
    for (writes, wrote) in [
        ("set", "set(seen)"),
        ("note", "a write of sub-table notes"),
        ("arm", "arm(later)"),
    ] {
        let spec = spec(json!({}), json!({"writes": writes}));
        let refusal = refused(core().drive(&spec, &delete("p1"), &mut tree()));
        assert_eq!(
            refusal.message,
            format!(
                "behavior Watch: after_change of delete cannot write to the deleted row ({wrote})"
            )
        );
        let mut trash = Pages::default().trashed("p1", None, None);
        let refusal = refused(core().drive(&spec, &purge("p1"), &mut trash));
        assert_eq!(
            refusal.message,
            format!(
                "behavior Watch: after_change of purge cannot write to the deleted row ({wrote})"
            )
        );
    }
    // Nor through a call: a row taken along is deleted for every hook, the
    // command's own among them.
    let spec = spec(json!({}), json!({"writes": "call"}));
    let refusal = refused(core().drive(&spec, &delete("p1"), &mut tree()));
    assert_eq!(refusal.message, "Page p2 does not exist");
    // An operation of a soft-deleted row is refused as it always was.
    let touch = command(Action::Operation {
        key: "p1".into(),
        use_id: "Watch".into(),
        operation: "touch".into(),
        params: json!({}),
    });
    let mut trash = Pages::default().trashed("p1", None, None);
    let refusal = refused(core().drive(&plain(), &touch, &mut trash));
    assert_eq!(refusal.message, "Page p1 does not exist");
}

#[test]
fn a_use_takes_along_only_what_the_action_takes() {
    for (action, wrong, message) in [
        (
            delete("p1"),
            "own",
            "along(delete) takes other rows than the command's own, each by a non-empty key",
        ),
        (
            delete("p1"),
            "field",
            "along(delete): elsewhere is not a field it declares (takenWith)",
        ),
        (
            delete("p1"),
            "patch",
            "along(delete): only a restore patches the row's own fields",
        ),
        (
            delete("p1"),
            "stays",
            "along(delete): only a purge leaves the row",
        ),
        (
            restore("d1", json!({})),
            "stays",
            "along(restore): only a purge leaves the row",
        ),
        (
            purge("d1"),
            "set",
            "along(purge): a row deleted for good takes no field (takenWith)",
        ),
    ] {
        let spec = spec(json!({"wrong": wrong}), json!({}));
        let mut pages = tree().trashed("d1", None, None);
        let refusal = refused(core().drive(&spec, &action, &mut pages));
        assert_eq!(refusal.message, format!("behavior Nest: {message}"));
        assert_eq!(refusal.status, 500);
    }
}

// ---- a restore ----

// d1 > d2 > d3, all taken with d1's delete, and d4 under d2, deleted by
// itself before.
fn trash() -> Pages {
    Pages::default()
        .page("p1", None)
        .trashed("d1", Some("p1"), None)
        .trashed("d2", Some("d1"), Some("d1"))
        .trashed("d3", Some("d2"), Some("d1"))
        .trashed("d4", Some("d2"), None)
}

#[test]
fn a_restore_patches_the_row_and_brings_back_what_its_delete_took() {
    // The farthest row is written first and the command's own last, as a
    // delete writes them.
    let changes = changed(core().drive(
        &plain(),
        &restore("d1", json!({"title": "Back"})),
        &mut trash(),
    ));
    assert_eq!(
        written(&changes),
        json!([
            {"kind": "restore", "type": "Page", "key": "d3", "expectedVersion": 4, "own": {}, "owned": {"Nest": {"takenWith": null}}},
            {"kind": "restore", "type": "Page", "key": "d2", "expectedVersion": 4, "own": {}, "owned": {"Nest": {"takenWith": null}}},
            {"kind": "restore", "type": "Page", "key": "d1", "expectedVersion": 4, "own": {"title": "Back"}, "owned": {"Nest": {"takenWith": null}}},
        ])
    );
    // Each hears the restore, with its own fields before the patch, and
    // loses the deadline that would purge it.
    let told: Vec<Value> = changes.events.iter().map(|e| e.payload.clone()).collect();
    assert_eq!(
        told,
        [
            json!({"kind": "restore", "title": "Back", "before": "d1"}),
            json!({"kind": "restore", "title": "d2", "before": "d2"}),
            json!({"kind": "restore", "title": "d3", "before": "d3"}),
        ]
    );
    let cleared: Vec<_> = changes
        .deadlines
        .iter()
        .map(|change| match change {
            DeadlineChange::Clear { row, name, .. } => {
                (row.key.clone().unwrap_or_default(), name.clone())
            }
            other => panic!("{other:?}"),
        })
        .collect();
    assert_eq!(
        cleared,
        of(&[("d1", "purge"), ("d2", "purge"), ("d3", "purge")])
    );

    // A hook may write to a row that comes back.
    let spec = spec(json!({}), json!({"writes": "set"}));
    let changes = changed(core().drive(&spec, &restore("d1", json!({})), &mut trash()));
    assert_eq!(changes.rows[1].owned("Watch", "seen"), Some(&json!(true)));
}

#[test]
fn a_use_patches_a_restored_row_after_its_caller() {
    // d2's parent is not live, so Nest clears it; the caller's own title
    // stays beside it.
    let changes = changed(core().drive(
        &plain(),
        &restore("d2", json!({"title": "Alone"})),
        &mut trash(),
    ));
    let Some(RowWrite::Restore { key, own, .. }) = changes.rows.last() else {
        panic!("{changes:?}");
    };
    assert_eq!(key, "d2");
    assert_eq!(
        Value::Object(own.clone()),
        json!({"title": "Alone", "parentId": null})
    );
}

#[test]
fn a_restore_is_validated_guarded_and_held_to_a_deleted_row() {
    // A live row and a row of no key are no deleted row.
    for key in ["p1", "none"] {
        let refusal = refused(core().drive(&plain(), &restore(key, json!({})), &mut trash()));
        assert_eq!(refusal.status, 404);
        assert_eq!(refusal.message, format!("Page {key} is not a deleted row"));
    }
    let refusal =
        refused(core().drive(&plain(), &restore("d1", json!({"title": ""})), &mut trash()));
    assert_eq!(refusal.class, "InstanceValidationError");
    // A field anchor's field is its behavior's, as in an update.
    let anchored = TypeSpec::new("Page").with(
        serde_json::from_value(
            json!({"behavior": "Slot", "anchor": {"field": "slot"}, "config": {}}),
        )
        .expect("a use"),
    );
    struct Slot;
    impl Behavior for Slot {
        type Config = ();
        fn declaration(&self) -> Declaration {
            Declaration::new("Slot").value("slot")
        }
        fn parse_config(&self, _: &Value, _: &ConfigTarget<'_>) -> Result<(), ConfigError> {
            Ok(())
        }
    }
    let refusal = refused(Core::new().with(Slot).drive(
        &anchored,
        &restore("d1", json!({"slot": 1})),
        &mut trash(),
    ));
    assert!(
        refusal.message.contains("slot is behavior Slot's field"),
        "{}",
        refusal.message
    );
    // The guard of a row brought back refuses the whole restore, unnamed.
    let refusal =
        refused(core().drive(&plain(), &restore("d1", json!({})), &mut trash().kept("d3")));
    assert_eq!(
        refusal.message,
        "behavior Watch vetoes restore of Page: it is kept"
    );
}

#[test]
fn a_restore_takes_the_preconditions_a_delete_takes() {
    let entry = |value: Value| value.as_object().cloned().unwrap_or_default();
    let spec = spec(json!({}), json!({"tokens": true}));
    let alone = || Pages::default().page("p1", None).trashed("d1", None, None);
    for (action, mut pages) in [(delete("p1"), alone()), (restore("d1", json!({})), alone())] {
        let presented = action
            .clone()
            .with_preconditions(entry(json!({"Watch": {"token": 3}})));
        changed(core().drive(&spec, &presented, &mut pages));
        let refusal = refused(core().drive(&spec, &action, &mut pages));
        assert!(
            refusal.message.ends_with("is asked with no token"),
            "{}",
            refusal.message
        );
        let wrong = action.with_preconditions(entry(json!({"Watch": {"token": "x"}})));
        let refusal = refused(core().drive(&spec, &wrong, &mut pages));
        assert_eq!(refusal.class, "PreconditionsError");
    }
    // They are the command's own row's: a row it takes along presents none.
    let presented =
        restore("d1", json!({})).with_preconditions(entry(json!({"Watch": {"token": 3}})));
    let refusal = refused(core().drive(&spec, &presented, &mut trash()));
    assert_eq!(
        refusal.message,
        "behavior Watch vetoes restore of Page: \"d2\" is asked with no token"
    );
    // A deadline that purges presents none, as no deadline does.
    let presented = purge("d1").with_preconditions(entry(json!({"Watch": {"token": 3}})));
    let refusal = refused(core().drive(&spec, &presented, &mut trash()));
    assert_eq!(refusal.class, "PreconditionsError");
}

// ---- a purge ----

#[test]
fn a_purge_deletes_every_deleted_row_below_and_asks_no_guard() {
    let changes = changed(core().drive(&plain(), &purge("d1"), &mut trash().kept("d1").kept("d3")));
    assert_eq!(
        written(&changes),
        json!([
            {"kind": "purge", "type": "Page", "key": "d4", "expectedVersion": 4},
            {"kind": "purge", "type": "Page", "key": "d3", "expectedVersion": 4},
            {"kind": "purge", "type": "Page", "key": "d2", "expectedVersion": 4},
            {"kind": "purge", "type": "Page", "key": "d1", "expectedVersion": 4},
        ])
    );
    assert_eq!(
        heard(&changes),
        of(&[
            ("d1", "purge"),
            ("d2", "purge"),
            ("d3", "purge"),
            ("d4", "purge")
        ])
    );
    assert!(changes.deadlines.is_empty());
}

#[test]
fn a_purge_of_a_row_that_is_not_deleted_writes_nothing() {
    // Restored since, or gone: the message is spent on an empty change set.
    for key in ["p1", "none"] {
        let changes = changed(core().drive(&plain(), &purge(key), &mut trash()));
        assert_eq!(changes, ChangeSet::default());
    }
}

#[test]
fn a_purge_may_leave_its_row_for_another_time() {
    let spec = spec(json!({"atOnce": 2}), json!({}));
    let changes = changed(core().drive(&spec, &purge("d1"), &mut trash()));
    let keys: Vec<_> = changes.rows.iter().filter_map(RowWrite::key).collect();
    assert_eq!(keys, ["d4", "d3"]);
    assert_eq!(heard(&changes), of(&[("d3", "purge"), ("d4", "purge")]));
    assert_eq!(
        changes.deadlines,
        [DeadlineChange::Arm {
            row: RowRef::new("Page", Some("d1")),
            use_id: "Nest".into(),
            name: "purge".into(),
            at: NOW,
            payload: Value::Null,
        }]
    );
}

#[test]
fn a_row_found_gone_keeps_the_deadlines_that_purge_it() {
    let change = command(Action::Change {
        key: "d1".into(),
        change: RowChange {
            write: WriteKind::Delete,
            at: NOW,
            before: None,
            after: None,
            resume: None,
        },
    });
    let changes = changed(core().drive(&plain(), &change, &mut trash()));
    assert_eq!(
        changes.rows,
        [RowWrite::Gone {
            type_name: "Page".into(),
            key: "d1".into(),
            keeps: vec![DeadlineRef::new("Nest", "purge")],
        }]
    );
}

// ---- the reads ----

#[test]
fn a_view_walks_up_and_down_and_asks_what_the_caller_may_write() {
    let look = |key: &str| {
        command(Action::Operation {
            key: key.into(),
            use_id: "Nest".into(),
            operation: "lookUp".into(),
            params: json!({}),
        })
    };
    let mut pages = tree().trashed("d1", None, None);
    pages.hidden.insert("p2".into());
    let changes = changed(core().drive(&plain(), &look("p4"), &mut pages));
    assert_eq!(
        changes.result,
        json!({"above": [["p2", 1], ["p1", 2]], "readable": [["p1", 2]], "writable": [],
            "deleted": true, "live": false, "mine": true})
    );
    // A row the run reached is still asked about before it says the caller
    // may write it.
    let changes = changed(core().drive(&plain(), &look("p2"), &mut pages));
    assert_eq!(changes.result["mine"], json!(false));
    assert_eq!(changes.result["writable"], json!([["p4", 1]]));
    // A read of the rows a caller may write names whose they are.
    let spec = spec(json!({"wrong": "write"}), json!({}));
    let refusal = refused(core().drive(&spec, &look("p4"), &mut pages));
    assert_eq!(
        refusal.message,
        "behavior Nest: a read of the rows a caller may write asks as the caller"
    );
}
