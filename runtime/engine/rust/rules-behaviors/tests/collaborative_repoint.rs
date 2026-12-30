//! A row that becomes another (D147) in the documents of a Collaborative row
//! that name it (#1348): the draft's and the row's own, while its editors go
//! on. What they typed and have not committed stays theirs to commit, every
//! copy of the draft comes to the same document, and a guard that keeps the
//! row as it is keeps no merge from happening.

mod support;

use base64::engine::general_purpose::STANDARD as BASE64;
use base64::Engine as _;
use loro::{ExportMode, LoroDoc, LoroValue, TreeID, ValueOrContainer, VersionVector};
use serde_json::{json, Value};
use superschematic_rules::{Action, Caller, ChangeSet, FieldSpec, RowWrite, TypeSpec, UseSpec};
use superschematic_rules_behaviors::core;
use superschematic_rules_document::{derive, tree, Body, Doc, Spec};
use support::{caller, changed, Host, START};

const PAGE: &str = "p1";
const FROM: &str = "0f8fad5b-d9cb-469f-a165-70867728950e";
const FROM_BASE62: &str = "TMXp8QPR6yGvKuV2GZQ10";
const INTO: &str = "00000000-0000-0000-0000-00000000003e";
const INTO_BASE62: &str = "10";
const OTHER: &str = "6ba7b810-9dad-11d1-80b4-00c04fd430c8";

fn schema() -> Value {
    let one = |attr: &str| json!({ "attr": attr, "table": "Topic" });
    let key = json!({ "type": ["string", "null"] });
    json!({
        "type": ["object", "null"],
        "x-collaborative-kind": "document",
        "x-rich-text": { "blocks": [{
            "name": "TopicCard",
            "content": "blocks",
            "attrs": { "type": "object", "properties": { "topic": key, "beside": key, "note": key } },
            "refs": [one("topic"), one("beside")]
        }] }
    })
}

fn spec() -> Spec {
    Spec::of_schema(&schema(), |_, _| true)
}

fn page_type(config: Value) -> TypeSpec {
    let mut title = FieldSpec::new("title", "string");
    title.schema = Some(json!({ "type": "string", "x-collaborative-kind": "text" }));
    let document = |name: &str| {
        let mut field = FieldSpec::new(name, "RichText");
        field.schema = Some(schema());
        field
    };
    let mut config = support::object(config);
    config.insert("fields".into(), json!(["title", "body", "aside"]));
    let flow = json!({
        "states": ["open", "archived"],
        "transitions": [{"from": "open", "to": "archived"}, {"from": "archived", "to": "open"}]
    });
    TypeSpec::new("Page")
        .with_field(title)
        .with_field(document("body"))
        .with_field(document("aside"))
        .with(UseSpec::on_type("Collaborative", Value::Object(config)))
        .with(UseSpec::on_type(
            "StateRules",
            json!({ "states": { "archived": { "frozen": ["body", "aside"] } } }),
        ))
        .with(UseSpec::on_field("status", "Workflow", flow))
}

fn text(words: &str) -> Value {
    json!({ "type": "text", "text": words })
}

fn link(words: &str, table: &str, key: &str) -> Value {
    json!({
        "type": "text",
        "marks": [{ "type": "rowLink", "attrs": { "table": table, "key": key } }],
        "text": words
    })
}

fn mention(table: &str, key: &str) -> Value {
    json!({ "type": "mention", "attrs": { "table": table, "key": key } })
}

fn node(kind: &str, content: &[Value]) -> Value {
    json!({ "type": kind, "content": content })
}

fn para(content: &[Value]) -> Value {
    node("paragraph", content)
}

fn card(attrs: Value, content: &[Value]) -> Value {
    json!({ "type": "TopicCard", "attrs": attrs, "content": content })
}

fn doc_of(content: &[Value]) -> Value {
    json!({ "type": "doc", "attrs": { "version": 1 }, "content": content })
}

/// A page, its host and the signals open editors got.
struct Page {
    host: Host,
    now: i64,
    signals: Vec<Value>,
}

impl Page {
    fn new(config: Value, body: Value, aside: Value) -> Self {
        let mut host = Host::new(core(), page_type(config));
        let own = json!({ "title": FROM, "body": body, "aside": aside });
        changed(host.create(&caller("ann", &[]), PAGE, own));
        Page {
            host,
            now: START,
            signals: Vec::new(),
        }
    }

    fn try_op(&mut self, who: &Caller, use_id: &str, name: &str, params: Value) -> ChangeSet {
        self.now += 1;
        let action = Action::Operation {
            key: PAGE.into(),
            use_id: use_id.into(),
            operation: name.into(),
            params,
        };
        let changes = changed(self.host.run(who, self.now, action));
        self.signals.extend(
            changes
                .signals
                .iter()
                .filter(|signal| signal.name == "draftUpdate")
                .map(|signal| signal.data.clone()),
        );
        changes
    }

    fn op(&mut self, who: &str, name: &str, params: Value) -> Value {
        self.try_op(&caller(who, &[]), "Collaborative", name, params)
            .result
    }

    fn repoint(&mut self, table: &str, from: &str, into: &str) -> Value {
        let params = json!({ "table": table, "from": from, "into": into });
        self.op("mia", "repointLinks", params)
    }

    fn go(&mut self, to: &str) {
        let who = caller("ann", &[]);
        self.try_op(&who, "status", "transition", json!({ "to": to }));
    }

    fn row(&self, field: &str) -> Value {
        let own = &self.host.row(PAGE).own;
        own.get(field).cloned().unwrap_or(Value::Null)
    }

    fn draft(&mut self, field: &str) -> Value {
        self.op("ann", "readDocument", json!({ "field": field }))["document"].clone()
    }

    fn named(&mut self, field: &str) -> (Vec<String>, Vec<String>) {
        let draft = self.draft(field);
        (names(&self.row(field)), names(&draft))
    }
}

// names is each row a document names, as `Table key`, in their order.
fn names(value: &Value) -> Vec<String> {
    derive::references(&Doc::of_json(value, &spec()), &spec())
        .into_iter()
        .map(|(table, key)| format!("{table} {key}"))
        .collect()
}

/// A person with the page open.
struct Editor {
    name: String,
    doc: LoroDoc,
    sent: VersionVector,
    heard: usize,
}

impl Editor {
    fn open(page: &mut Page, name: &str, peer: u64) -> Self {
        let doc = LoroDoc::new();
        tree::style(&doc);
        doc.set_peer_id(peer).expect("a peer");
        let draft = page.op(name, "readDraft", json!({}));
        let snapshot = BASE64.decode(draft["snapshot"].as_str().expect("bytes"));
        doc.import(&snapshot.expect("base64")).expect("it imports");
        Editor {
            name: name.to_owned(),
            sent: doc.oplog_vv(),
            heard: page.signals.len(),
            doc,
        }
    }

    fn read(&self, field: &str) -> Doc {
        tree::read(&self.doc.get_tree(field), &spec())
    }

    // write is what an editor's view makes of a change of the document.
    fn write(&self, field: &str, change: impl FnOnce(&mut Doc)) {
        let mut doc = self.read(field);
        change(&mut doc);
        tree::write(&self.doc.get_tree(field), &doc, &spec()).expect("written");
        self.doc.commit();
    }

    // types adds a paragraph at the end.
    fn types(&self, field: &str, content: &[Value]) {
        let typed = Doc::of_json(&doc_of(&[para(content)]), &spec());
        self.write(field, |doc| doc.blocks.extend(typed.blocks));
    }

    fn send(&mut self, page: &mut Page) -> Value {
        let update = self.doc.export(ExportMode::updates(&self.sent));
        let update = BASE64.encode(update.expect("the update"));
        self.sent = self.doc.oplog_vv();
        let params = json!({ "update": update, "clientId": self.name });
        page.op(&self.name, "applyUpdate", params)
    }

    fn hear(&mut self, page: &Page) {
        for signal in &page.signals[self.heard..] {
            if signal["clientId"] != json!(self.name) {
                let update = signal["update"].as_str().expect("a small update");
                let status = self.doc.import(&BASE64.decode(update).expect("base64"));
                assert_eq!(status.expect("it imports").pending, None);
            }
        }
        self.heard = page.signals.len();
    }
}

// Every place that names the row, in every document of the draft, in either
// form of its key; and none that names another row, or a row of another
// table, or only says the key.
#[test]
fn every_place_that_names_the_row_names_the_one_it_became() {
    let body = |mine: &str, base62: &str| {
        doc_of(&[
            json!({
                "type": "heading",
                "attrs": { "level": 2 },
                "content": [text("On "), link("it", "Topic", mine), text(FROM)]
            }),
            node(
                "bulletList",
                &[node(
                    "listItem",
                    &[
                        para(&[link("one", "Topic", base62), link("two", "Topic", OTHER)]),
                        node("blockquote", &[para(&[mention("Topic", mine)])]),
                    ],
                )],
            ),
            para(&[mention("Person", FROM), link("theirs", "Person", FROM)]),
            card(
                json!({ "topic": mine, "beside": base62, "note": FROM }),
                &[para(&[link("in a card", "Topic", mine)])],
            ),
            card(json!({ "topic": OTHER }), &[para(&[text("another")])]),
        ])
    };
    let bold = |key: &str| {
        let mut bold = link("bold", "Topic", key);
        bold["marks"]
            .as_array_mut()
            .expect("marks")
            .insert(0, json!({ "type": "bold" }));
        doc_of(&[para(&[bold, link(" and plain", "Topic", key)])])
    };
    let mut page = Page::new(json!({}), body(FROM, FROM_BASE62), bold(FROM));
    // What the row holds has the ids of the draft's blocks once it commits.
    let without_ids = |value: &Value| {
        let mut doc = Doc::of_json(value, &spec());
        let as_it_was = doc.blocks.clone();
        doc.adopt(&Doc { blocks: as_it_was }, &spec());
        doc
    };
    let mut ann = Editor::open(&mut page, "ann", 7);
    let before = ann.read("body");

    let done = page.repoint("Topic", FROM, INTO);
    assert_eq!(
        done,
        json!({
            "seq": 1, "committedSeq": 1, "committed": true, "pending": false,
            "pendingReasons": [], "changed": true
        })
    );
    // The row's JSON has its keys written and nothing else.
    assert_eq!(page.row("body"), body(INTO, INTO_BASE62));
    assert_eq!(page.row("aside"), bold(INTO));
    assert_eq!(page.row("title"), json!(FROM));
    for field in ["body", "aside"] {
        let draft = Doc::of_json(&page.draft(field), &spec());
        let row = without_ids(&page.row(field));
        assert!(draft.same(&row, &spec()), "{field}: {draft:?}\n{row:?}");
    }
    // An open editor gets it, and every block is the one it was.
    ann.hear(&page);
    let ids = |doc: &Doc| {
        let mut ids = Vec::new();
        doc.walk(&mut |block| ids.push(block.id.clone()));
        ids
    };
    assert_eq!(ids(&ann.read("body")), ids(&before));
    assert_eq!(ann.read("body"), Doc::of_json(&page.draft("body"), &spec()));

    // It is the merge's edit and nobody's typing.
    assert_eq!(
        page.host.row(PAGE).owned["Collaborative"]["lastEditor"],
        "mia"
    );
    let contributors = page.host.sub_rows(PAGE, "Collaborative", "contributors");
    assert!(contributors.is_empty(), "{contributors:?}");
}

// A row whose documents name neither the row nor its table is not written,
// and one that names it twice over is written once.
#[test]
fn a_row_that_names_it_nowhere_is_left_alone() {
    let named = doc_of(&[para(&[link("it", "Topic", FROM)])]);
    let mut page = Page::new(json!({}), named, Value::Null);
    let before = page.host.row(PAGE).clone();
    for (table, from) in [("Person", FROM), ("Topic", OTHER), ("Topic", INTO)] {
        let params = json!({ "table": table, "from": from, "into": INTO });
        let who = caller("mia", &[]);
        let changes = page.try_op(&who, "Collaborative", "repointLinks", params);
        assert_eq!(changes.result["changed"], false, "{table} {from}");
        assert_eq!(changes.result["committed"], true);
        assert!(changes.rows.is_empty() && changes.sub_rows.is_empty());
        assert!(changes.signals.is_empty());
    }
    assert_eq!(page.host.row(PAGE).version, before.version);
    assert_eq!(page.repoint("Topic", FROM, INTO)["changed"], true);
    assert_eq!(page.repoint("Topic", FROM, INTO)["changed"], false);
}

// What an editor has typed and not committed waits as it did, while the
// row's own document has its keys written.
#[test]
fn edits_that_wait_go_on_waiting() {
    let body = |key: &str| doc_of(&[para(&[link("it", "Topic", key)])]);
    let mut page = Page::new(json!({ "autoCommit": false }), body(FROM), Value::Null);
    let mut ann = Editor::open(&mut page, "ann", 7);
    ann.types(
        "body",
        &[text("half a "), link("thought", "Topic", FROM_BASE62)],
    );
    ann.types("aside", &[mention("Topic", FROM)]);
    assert_eq!(ann.send(&mut page)["pending"], true);
    // A second person types while the merge happens.
    let mut bob = Editor::open(&mut page, "bob", 8);
    bob.types("body", &[text("meanwhile "), link("mine", "Topic", FROM)]);

    let done = page.repoint("Topic", FROM, INTO);
    assert_eq!(done["changed"], true);
    assert_eq!(done["pending"], true);
    assert_eq!(done["seq"], 2);
    assert_eq!(done["committedSeq"], 0);
    assert_eq!(page.row("body"), body(INTO));
    assert_eq!(page.row("aside"), Value::Null);
    let into = [format!("Topic {INTO}"), format!("Topic {INTO_BASE62}")];
    assert_eq!(page.named("body").1, [into[0].clone(), into[1].clone()]);
    assert_eq!(page.named("aside").1, [into[0].clone()]);

    // Everybody comes to one document. What was typed on a copy that had not
    // heard still names the row that is no more.
    bob.send(&mut page);
    ann.hear(&page);
    bob.hear(&page);
    let draft = Doc::of_json(&page.draft("body"), &spec());
    assert_eq!(ann.read("body"), draft);
    assert_eq!(bob.read("body"), draft);
    let said: Vec<String> = draft.blocks.iter().map(derive::text_of_block).collect();
    assert_eq!(said, ["it", "half a thought", "meanwhile mine"]);

    assert_eq!(page.op("ann", "commit", json!({}))["committed"], true);
    let committed = page.named("body");
    assert_eq!(committed.0, committed.1);
    assert!(committed.0.contains(&into[0]) && committed.0.contains(&into[1]));
}

// A link that stands only in the draft is written there, and the row, which
// has none, is not.
#[test]
fn a_link_the_row_does_not_have_yet_is_the_drafts_alone() {
    let plain = doc_of(&[para(&[text("plain")])]);
    let mut page = Page::new(json!({ "autoCommit": false }), plain.clone(), Value::Null);
    let mut ann = Editor::open(&mut page, "ann", 7);
    ann.types("body", &[link("it", "Topic", FROM)]);
    ann.send(&mut page);
    let params = json!({ "table": "Topic", "from": FROM, "into": INTO });
    let who = caller("mia", &[]);
    let changes = page.try_op(&who, "Collaborative", "repointLinks", params);
    for write in &changes.rows {
        if let RowWrite::Update { own, .. } = write {
            assert!(own.is_empty(), "{own:?}");
        }
    }
    assert_eq!(page.row("body"), plain);
    assert_eq!(page.named("body").1, [format!("Topic {INTO}")]);
}

// A row another behavior has frozen keeps its document. The draft has the new
// key and waits with the reason, and the row takes it when it may.
#[test]
fn a_frozen_row_keeps_its_document_and_the_draft_waits_with_the_reason() {
    let body = |key: &str| doc_of(&[para(&[link("it", "Topic", key)])]);
    let mut page = Page::new(json!({}), body(FROM), Value::Null);
    page.go("archived");
    let done = page.repoint("Topic", FROM, INTO);
    assert_eq!(done["changed"], true);
    assert_eq!(done["pending"], true);
    assert_eq!(done["committed"], false);
    assert_eq!(done["committedSeq"], 0);
    let reasons = done["pendingReasons"].as_array().expect("reasons").clone();
    assert_eq!(reasons.len(), 1, "{reasons:?}");
    assert_eq!(reasons[0]["code"], "vetoed", "{reasons:?}");
    assert_eq!(page.row("body"), body(FROM));
    assert_eq!(page.named("body").1, [format!("Topic {INTO}")]);

    // Asked again, the draft has nothing to change and the row still does:
    // the one reason stands once.
    let again = page.repoint("Topic", FROM, INTO);
    assert_eq!(again["pendingReasons"], done["pendingReasons"]);

    page.go("open");
    assert_eq!(page.op("ann", "commit", json!({}))["committed"], true);
    assert_eq!(page.named("body").0, [format!("Topic {INTO}")]);
}

// A host whose database refused the row's write runs the operation again with
// its reason, as it does an editor's edit.
#[test]
fn a_write_the_database_refuses_waits_in_the_draft() {
    let body = doc_of(&[para(&[link("it", "Topic", FROM)])]);
    let mut page = Page::new(json!({}), body.clone(), Value::Null);
    let done = page.op(
        "mia",
        "repointLinks",
        json!({
            "table": "Topic", "from": FROM, "into": INTO,
            "_deferCommitReason": { "code": "db_constraint", "message": "title is taken" }
        }),
    );
    assert_eq!(done["pending"], true);
    assert_eq!(
        done["pendingReasons"],
        json!([{ "code": "db_constraint", "message": "title is taken" }])
    );
    assert_eq!(page.row("body"), body);
    assert_eq!(page.named("body").1, [format!("Topic {INTO}")]);
}

// It is held to no editor's rate, and takes nobody's turn.
#[test]
fn it_is_held_to_no_rate() {
    let key = |n: usize| format!("topic {n}");
    let body = doc_of(&[para(&[link("it", "Topic", &key(0))])]);
    let mut page = Page::new(json!({ "maxUpdatesPerMinute": 1 }), body, Value::Null);
    for n in 0..5 {
        assert_eq!(page.repoint("Topic", &key(n), &key(n + 1))["changed"], true);
    }
    let edits = json!([{ "insert": para(&[text("mine")]), "at": "end" }]);
    let params = json!({ "field": "body", "edits": edits });
    assert_eq!(page.op("mia", "editDocument", params)["committed"], true);
}

// A block that left the document has its key written too: an undo brings it
// back.
#[test]
fn a_block_that_comes_back_names_the_row_that_stays() {
    let body = doc_of(&[
        para(&[text("one")]),
        card(json!({ "topic": FROM }), &[para(&[text("in it")])]),
    ]);
    let mut page = Page::new(json!({}), body, Value::Null);
    let mut ann = Editor::open(&mut page, "ann", 7);
    let id = ann.read("body").blocks[1].id.clone().expect("an id");
    ann.write("body", |doc| {
        doc.blocks.pop();
    });
    ann.send(&mut page);
    assert_eq!(page.repoint("Topic", FROM, INTO)["changed"], true);
    assert_eq!(names(&page.row("body")), Vec::<String>::new());
    ann.hear(&page);
    let id = TreeID::try_from(id.as_str()).expect("an id");
    let data = ann.doc.get_tree("body").get_meta(id).expect("the block");
    let Some(ValueOrContainer::Value(LoroValue::String(topic))) = data.get("a:topic") else {
        panic!("the block has its attribute");
    };
    assert_eq!(topic.as_str(), INTO);
    data.delete("gone").expect("back");
    ann.doc.commit();
    ann.send(&mut page);
    assert_eq!(names(&page.row("body")), [format!("Topic {INTO}")]);
    let row = Doc::of_json(&page.row("body"), &spec());
    assert!(matches!(&row.blocks[1].body, Body::Blocks(_)));
}
