//! A RichText field's document under Collaborative (#1348): people who edit
//! one page at once, an agent beside them, and ordinary writes of the row.
//! Whoever writes, every copy of the draft comes to the same document, the
//! row holds one its rules take, and no character anybody typed is lost.

mod support;

use std::collections::BTreeSet;

use base64::engine::general_purpose::STANDARD as BASE64;
use base64::Engine as _;
use loro::{Container, ExportMode, LoroDoc, LoroText, TreeID, ValueOrContainer, VersionVector};
use serde_json::{json, Value};
use superschematic_rules::{Action, Caller, ChangeSet, FieldSpec, TypeSpec, UseSpec};
use superschematic_rules_behaviors::core;
use superschematic_rules_document::edit::{Edit, Place};
use superschematic_rules_document::model::push_text;
use superschematic_rules_document::{
    check, derive, markdown, tree, Block, Body, Doc, MarkKey, Marks, Piece, Spec,
};
use support::{caller, changed, result, veto_of, Host};

const PAGE: &str = "p1";

fn body_schema() -> Value {
    json!({
        "type": ["object", "null"],
        "x-collaborative-kind": "document",
        "x-rich-text": { "blocks": [] }
    })
}

fn spec() -> Spec {
    Spec::of_schema(&body_schema(), |_, _| true)
}

fn page_type(config: Value) -> TypeSpec {
    let mut title = FieldSpec::new("title", "string");
    title.schema =
        Some(json!({ "type": "string", "maxLength": 40, "x-collaborative-kind": "text" }));
    let mut body = FieldSpec::new("body", "RichText");
    body.schema = Some(body_schema());
    let mut config = support::object(config);
    config
        .entry("fields")
        .or_insert_with(|| json!(["title", "body"]));
    config
        .entry("maxUpdatesPerMinute")
        .or_insert_with(|| json!(60000));
    TypeSpec::new("Page")
        .with_field(title)
        .with_field(body)
        .with(UseSpec::on_type("Collaborative", Value::Object(config)))
}

fn ann() -> Caller {
    caller("ann", &[])
}

fn para(text: &str) -> Value {
    json!({ "type": "paragraph", "content": [{ "type": "text", "text": text }] })
}

fn heading(level: i64, text: &str) -> Value {
    json!({ "type": "heading", "attrs": { "level": level }, "content": [{ "type": "text", "text": text }] })
}

fn holder(kind: &str, content: &[Value]) -> Value {
    json!({ "type": kind, "content": content })
}

fn list(items: &[&str]) -> Value {
    let items: Vec<Value> = items
        .iter()
        .map(|text| holder("listItem", &[para(text)]))
        .collect();
    holder("bulletList", &items)
}

fn table(rows: &[&[&str]]) -> Value {
    let columns = rows[0].iter().map(|_| json!({ "type": "tableColumn" }));
    let cell = |text: &&str| match *text {
        "" => json!({ "type": "tableCell" }),
        text => holder("tableCell", &[json!({ "type": "text", "text": text })]),
    };
    let rows = rows.iter().map(|row| {
        let cells: Vec<Value> = row.iter().map(cell).collect();
        holder("tableRow", &cells)
    });
    holder("table", &columns.chain(rows).collect::<Vec<_>>())
}

fn side_by_side(columns: &[Value]) -> Value {
    let column = |block: &Value| holder("column", std::slice::from_ref(block));
    holder("columns", &columns.iter().map(column).collect::<Vec<_>>())
}

fn doc_of(content: &[Value]) -> Value {
    json!({ "type": "doc", "attrs": { "version": 1 }, "content": content })
}

/// A page and its host.
struct Page {
    host: Host,
    now: i64,
    /// Whether the last change set held an update of the draft.
    signals: Vec<Value>,
}

impl Page {
    fn new(config: Value, body: Value) -> Self {
        let mut host = Host::new(core(), page_type(config));
        changed(host.create(&ann(), PAGE, json!({ "title": "Page", "body": body })));
        Page {
            host,
            now: support::START,
            signals: Vec::new(),
        }
    }

    fn heard(&mut self, changes: &ChangeSet) {
        let updates = changes
            .signals
            .iter()
            .filter(|signal| signal.name == "draftUpdate");
        self.signals
            .extend(updates.map(|signal| signal.data.clone()));
    }

    fn op(&mut self, who: &str, name: &str, params: Value) -> Value {
        self.now += 1;
        let outcome = self.host.invoke_at(
            &caller(who, &[]),
            self.now,
            PAGE,
            "Collaborative",
            name,
            params,
        );
        if let superschematic_rules::Outcome::Changed(changes) = &outcome {
            self.heard(changes);
        }
        result(outcome)
    }

    fn refused(&mut self, name: &str, params: Value) -> (String, String) {
        self.now += 1;
        let outcome = self
            .host
            .invoke_at(&ann(), self.now, PAGE, "Collaborative", name, params);
        let refusal = outcome.clone().into_result().expect_err("refused");
        (veto_of(outcome).0, refusal.message)
    }

    fn edit(&mut self, edits: Value) -> Value {
        self.op(
            "agent",
            "editDocument",
            json!({ "field": "body", "edits": edits }),
        )
    }

    fn markdown(&mut self) -> String {
        let read = json!({ "field": "body", "format": "markdown" });
        let read = self.op("ann", "readDocument", read);
        read["markdown"].as_str().expect("the text").to_owned()
    }

    fn draft(&mut self) -> Value {
        self.op("ann", "readDocument", json!({ "field": "body" }))["document"].clone()
    }

    fn row(&self) -> &Value {
        self.host.row(PAGE).own.get("body").unwrap_or(&Value::Null)
    }

    // ids of the page's blocks whose text is one of these.
    fn id(&mut self, text: &str) -> String {
        let doc = Doc::of_json(&self.draft(), &spec());
        id_of(&doc, text)
    }

    // The row's own fields written as an ordinary update writes them.
    fn update(&mut self, patch: Value) {
        self.now += 1;
        let changes = changed(self.host.run(
            &caller("agent", &[]),
            self.now,
            Action::Update {
                key: PAGE.into(),
                patch: support::object(patch),
                list_ops: Default::default(),
            },
        ));
        self.heard(&changes);
    }
}

fn id_of(doc: &Doc, text: &str) -> String {
    let mut found = None;
    doc.walk(&mut |block| {
        if matches!(block.body, Body::Text(_)) && derive::text_of_block(block) == text {
            found = block.id.clone();
        }
    });
    found.unwrap_or_else(|| panic!("no block says {text}"))
}

/// A person with the page open: a copy of the draft, what of it the server
/// has not got, and what the server said since.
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
        let editor = Editor {
            name: name.to_owned(),
            sent: VersionVector::default(),
            heard: page.signals.len(),
            doc,
        };
        editor.import(&draft["snapshot"]);
        Editor {
            sent: editor.doc.oplog_vv(),
            ..editor
        }
    }

    fn import(&self, bytes: &Value) {
        let bytes = BASE64
            .decode(bytes.as_str().expect("bytes"))
            .expect("base64");
        let status = self.doc.import(&bytes).expect("it imports");
        assert_eq!(status.pending, None, "{} misses an edit", self.name);
    }

    fn read(&self) -> Doc {
        tree::read(&self.doc.get_tree("body"), &spec())
    }

    // write is what an editor's document view makes of a change: the
    // smallest edit of the tree.
    fn write(&self, change: impl FnOnce(&mut Doc)) {
        let mut doc = self.read();
        change(&mut doc);
        tree::write(&self.doc.get_tree("body"), &doc, &spec()).expect("written");
        self.doc.commit();
    }

    fn text(&self, id: &str) -> LoroText {
        let id = TreeID::try_from(id).expect("an id");
        let data = self.doc.get_tree("body").get_meta(id).expect("a block");
        match data.get("text") {
            Some(ValueOrContainer::Container(Container::Text(text))) => text,
            other => panic!("every block has its text: {other:?}"),
        }
    }

    fn type_at(&self, id: &str, at: usize, typed: &str) {
        self.text(id).insert(at, typed).expect("typed");
        self.doc.commit();
    }

    // type_after types after some words of the page.
    fn type_after(&self, words: &str, typed: &str) {
        let doc = self.read();
        let mut place = None;
        doc.walk(&mut |block| {
            if let (Body::Text(_), None) = (&block.body, &place) {
                let text = derive::text_of_block(block);
                if let Some(at) = text.find(words) {
                    let at = text[..at + words.len()].chars().count();
                    place = Some((block.id.clone().expect("an id"), at));
                }
            }
        });
        let (id, at) = place.unwrap_or_else(|| panic!("nothing says {words}"));
        self.type_at(&id, at, typed);
    }

    fn has_edits(&self) -> bool {
        self.doc.oplog_vv() != self.sent
    }

    fn send(&mut self, page: &mut Page) -> Option<Value> {
        self.has_edits().then(|| {
            let update = self
                .doc
                .export(ExportMode::updates(&self.sent))
                .expect("the update");
            self.sent = self.doc.oplog_vv();
            let update = json!({ "update": BASE64.encode(update), "clientId": self.name });
            page.op(&self.name, "applyUpdate", update)
        })
    }

    // hear takes what the server said since, as the generated client does.
    fn hear(&mut self, page: &mut Page) {
        let mut missed = false;
        for signal in &page.signals[self.heard..] {
            match signal.get("update") {
                _ if signal["clientId"] == json!(self.name) => {}
                Some(update) => self.import(update),
                None => missed = true,
            }
        }
        self.heard = page.signals.len();
        if missed {
            let draft = page.op(&self.name, "readDraft", json!({}));
            self.import(&draft["snapshot"]);
        }
        // What came from elsewhere is not this editor's to send.
        let mut sent = self.doc.oplog_vv();
        let own = self.doc.peer_id();
        match self.sent.get(&own) {
            Some(counter) => sent.insert(own, *counter),
            None => sent.remove(&own),
        };
        self.sent = sent;
    }
}

fn sync(page: &mut Page, editors: &mut [Editor]) {
    for editor in editors.iter_mut() {
        editor.send(page);
    }
    for editor in editors.iter_mut() {
        editor.hear(page);
    }
}

// settled is what must hold once everybody has everything: one document, in
// every copy, the draft and the row, that the field's rules take. A row that
// an ordinary write left without ids has them from the next commit.
fn settled(page: &mut Page, editors: &[Editor], what: &str) -> Doc {
    let row = page.row().clone();
    assert_eq!(check(&row, &spec()), Vec::new(), "{what}: the row");
    let shown = Doc::of_json(&page.draft(), &spec());
    let row = Doc::of_json(&row, &spec());
    assert!(row.same(&shown, &spec()), "{what}: {row:?}\n{shown:?}");
    for editor in editors {
        assert_eq!(editor.read(), shown, "{what}: {}", editor.name);
    }
    shown
}

#[test]
fn an_edit_reaches_the_row_and_a_block_keeps_its_id_through_every_write() {
    let mut page = Page::new(json!({}), doc_of(&[para("one"), para("two")]));
    let (one, two) = (page.id("one"), page.id("two"));
    let ann = Editor::open(&mut page, "ann", 1);
    let mut editors = [ann];
    editors[0].type_after("one", "!");
    sync(&mut page, &mut editors);
    let row = settled(&mut page, &editors, "after a keystroke").to_json();
    assert_eq!(row["content"][0]["attrs"]["id"], json!(one));
    assert_eq!(derive::text(&Doc::of_json(&row, &spec())), "one!\ntwo");

    // An ordinary update that names no id is the smallest edit too, and
    // reaches an open editor as an update of the draft.
    let before = page.signals.len();
    page.update(json!({ "body": doc_of(&[para("zero"), para("one!"), para("two?")]) }));
    assert_eq!(page.signals.len(), before + 1);
    let signal = page.signals[before].clone();
    assert_eq!(
        (&signal["committed"], &signal["pending"]),
        (&json!(true), &json!(false))
    );
    assert_eq!(signal["author"], "agent");
    assert!(signal["update"].is_string(), "{signal}");
    editors[0].hear(&mut page);
    let doc = editors[0].read();
    assert_eq!(id_of(&doc, "one!"), one);
    assert_eq!(id_of(&doc, "two?"), two);
    assert_eq!(page.id("two?"), two);

    // A write of another field reaches them as well (#1360), and leaves the
    // document as it is.
    let before = page.signals.len();
    page.update(json!({ "title": "Renamed" }));
    assert_eq!(page.signals.len(), before + 1);
    editors[0].hear(&mut page);
    assert_eq!(editors[0].doc.get_text("title").to_string(), "Renamed");
    assert_eq!(editors[0].read(), doc);
    editors[0].type_after("two?", " Yes");
    sync(&mut page, &mut editors);
    settled(&mut page, &editors, "after the title's change");

    // Discarding goes back to the row's document, its blocks' ids with it.
    let bob = Editor::open(&mut page, "bob", 2);
    let from = bob.doc.oplog_vv();
    bob.type_after("one!", " more");
    let update = bob.doc.export(ExportMode::updates(&from)).unwrap();
    let off = json!({ "commit": false, "update": BASE64.encode(update) });
    assert_eq!(page.op("bob", "applyUpdate", off)["pending"], true);
    assert_eq!(page.id("one! more"), one);
    page.op("bob", "discardDraft", json!({}));
    assert_eq!(page.id("one!"), one);
}

#[test]
fn an_empty_field_takes_a_first_block_and_can_be_emptied() {
    let mut page = Page::new(json!({}), Value::Null);
    assert_eq!(page.draft(), Value::Null);
    assert_eq!(page.markdown(), "");
    let made = page.edit(json!([{ "insert": para("first"), "at": "end" }]));
    assert_eq!(made["committed"], true);
    assert_eq!(made["blocks"], json!([page.id("first")]));
    assert_eq!(derive::text(&Doc::of_json(page.row(), &spec())), "first");
    let id = page.id("first");
    // The last block leaves, and the field, null before, is null again. The
    // row's update is a merge patch, which must take the old blocks away.
    page.edit(json!([{ "delete": id }]));
    assert_eq!(page.draft(), Value::Null);
    assert_eq!(page.row(), &Value::Null);

    let mut page = Page::new(json!({}), doc_of(&[para("only")]));
    let id = page.id("only");
    page.edit(json!([{ "delete": id }]));
    assert_eq!(page.row(), &doc_of(&[]));
    assert_eq!(page.draft(), doc_of(&[]));
}

#[test]
fn an_ordinary_write_of_a_document_that_breaks_its_rules_is_refused() {
    let mut page = Page::new(json!({}), Value::Null);
    let wrong = doc_of(&[
        para("fine"),
        json!({ "type": "heading", "attrs": { "level": 9 } }),
    ]);
    let refusal = page
        .host
        .update(&ann(), PAGE, json!({ "body": wrong }))
        .into_result()
        .expect_err("refused");
    assert_eq!(refusal.code.as_str(), "invalid_instance");
    let issues = &refusal.details.expect("details")["issues"];
    assert_eq!(issues[0]["path"], "body.content[1].attrs.level", "{issues}");
    assert_eq!(issues[0]["rule"], "bad_attr");
}

#[test]
fn a_draft_that_breaks_a_rule_waits_with_the_reason() {
    let mut page = Page::new(json!({}), doc_of(&[para("one")]));
    let mut ann = Editor::open(&mut page, "ann", 1);
    // Eighty images with no source: more reasons than a signal has room for.
    let body = ann.doc.get_tree("body");
    for _ in 0..80 {
        let node = body.create(None).expect("a node");
        let data = body.get_meta(node).expect("its data");
        data.insert("type", "image").expect("a type");
        data.insert_container("text", LoroText::new())
            .expect("text");
    }
    ann.doc.commit();
    let answer = ann.send(&mut page).expect("an update");
    assert_eq!(
        (&answer["committed"], &answer["pending"]),
        (&json!(false), &json!(true))
    );
    let reason = &answer["pendingReasons"][0];
    assert_eq!(
        (&reason["field"], &reason["code"]),
        (&json!("body"), &json!("bad_attr"))
    );
    assert!(
        reason["message"]
            .as_str()
            .unwrap()
            .starts_with("body.content[1]"),
        "{reason}"
    );
    assert_eq!(answer["pendingReasons"].as_array().unwrap().len(), 20);
    let signal = page.signals.last().expect("a signal");
    assert!(serde_json::to_vec(signal).unwrap().len() <= 4096);
    assert_eq!(derive::text(&Doc::of_json(page.row(), &spec())), "one");

    // A write of the title leaves the document's edits waiting.
    page.update(json!({ "title": "Renamed" }));
    let draft = page.op("ann", "readDraft", json!({}));
    assert_eq!(draft["pending"], true);
    assert_eq!(draft["pendingReasons"].as_array().unwrap().len(), 20);
    assert_eq!(draft["values"]["title"], "Renamed");

    // An agent's edit of it joins the draft, and one that mends it commits.
    let first = page.id("one");
    let edited = page.edit(json!([{ "replace": first, "with": para("two") }]));
    assert_eq!(edited["pending"], true);
    let mended = page.edit(json!([{ "setDocument": para("two") }]));
    assert_eq!(
        (&mended["committed"], &mended["pendingReasons"]),
        (&json!(true), &json!([]))
    );
    assert_eq!(derive::text(&Doc::of_json(page.row(), &spec())), "two");
}

#[test]
fn an_agent_edits_by_id_by_heading_by_words_and_in_markdown() {
    let mut page = Page::new(
        json!({}),
        doc_of(&[
            heading(1, "Plan"),
            para("Ship it on Monday."),
            heading(2, "Risks"),
            para("None."),
            heading(1, "Notes"),
        ]),
    );
    let monday = page.id("Ship it on Monday.");
    let answer = page.op(
        "agent",
        "editDocument",
        json!({ "field": "body", "format": "markdown", "expectedSeq": 0, "edits": [
            { "replaceText": "Monday", "with": "Friday", "in": monday },
            { "replaceSection": "Risks", "with": "- the **date**\n- the cost" },
            { "insert": "A last word.", "at": "end" },
        ]}),
    );
    assert_eq!(answer["committed"], true, "{answer}");
    assert_eq!(answer["blocks"].as_array().unwrap().len(), 2, "{answer}");
    assert_eq!(
        page.markdown(),
        "# Plan\n\nShip it on Friday.\n\n## Risks\n\n- the **date**\n- the cost\n\n# Notes\n\nA last word.\n"
    );
    assert_eq!(page.id("Ship it on Friday."), monday);
    let signal = page.signals.last().expect("a signal");
    assert_eq!(
        (&signal["author"], signal.get("clientId")),
        (&json!("agent"), None)
    );

    // An edit that changes nothing writes nothing.
    let seq = answer["seq"].clone();
    let same = page.edit(json!([{ "replaceText": "Friday", "with": "Friday" }]));
    assert_eq!((&same["changed"], &same["seq"]), (&json!(false), &seq));

    // All or none, each refusal by its code.
    let last = page.id("A last word.");
    for (edits, code, says) in [
        (
            json!([{ "delete": last }, { "delete": "9@9" }]),
            "block_not_found",
            "edits[1]: ",
        ),
        (
            json!([{ "replaceSection": "Nowhere", "with": [] }]),
            "text_not_found",
            "edits[0]: ",
        ),
        (
            json!([{ "replaceText": "the", "with": "a" }]),
            "text_not_unique",
            "edits[0]: 2 places",
        ),
        (
            json!([{ "move": last, "into": last }]),
            "invalid_edit",
            "edits[0]: ",
        ),
        (
            json!([{ "insert": para("x"), "into": last }]),
            "invalid_edit",
            "edits[0]: ",
        ),
        (
            json!([{ "insert": { "type": "nope" }, "at": "end" }]),
            "invalid_content",
            "edits[0]: insert",
        ),
    ] {
        let (found, message) =
            page.refused("editDocument", json!({ "field": "body", "edits": edits }));
        assert_eq!(found, code, "{message}");
        assert!(message.contains(says), "{message}");
    }
    let stale = json!({ "field": "body", "edits": [{ "delete": last }], "expectedSeq": 0 });
    assert_eq!(page.refused("editDocument", stale).0, "seq_mismatch");
    let title = json!({ "field": "title", "edits": [{ "delete": last }] });
    assert_eq!(
        page.refused("editDocument", title).0,
        "not_a_document_field"
    );
    assert!(page.markdown().ends_with("A last word.\n"));
}

#[test]
fn a_comment_does_not_commit_what_editors_hold_back() {
    let mut page = Page::new(json!({}), doc_of(&[para("one two")]));
    let id = page.id("one two");
    let editors = [Editor::open(&mut page, "ann", 1)];
    let base = editors[0].doc.oplog_vv();
    editors[0].type_after("two", " three");
    let update = editors[0]
        .doc
        .export(ExportMode::updates(&base))
        .expect("an update");
    let held = json!({ "commit": false, "update": BASE64.encode(update) });
    assert_eq!(page.op("ann", "applyUpdate", held)["pending"], true);
    let before = page.row().clone();
    let mark = json!({
        "field": "body", "thread": "t1", "quote": "one",
        "from": { "block": id, "offset": 0 }, "to": { "block": id, "offset": 3 },
    });
    let marked = page.op("bob", "annotate", mark);
    assert_eq!(
        (&marked["changed"], &marked["committed"]),
        (&json!(true), &json!(false))
    );
    let gone = json!({ "field": "body", "thread": "t1" });
    assert_eq!(page.op("bob", "removeAnnotation", gone)["committed"], false);
    assert_eq!(page.row(), &before);
    // An editor's own edit commits it all.
    let edit = json!({ "field": "body", "edits": [{ "replaceText": "one", "with": "1" }] });
    assert_eq!(page.op("ann", "editDocument", edit)["committed"], true);
    assert_eq!(page.id("1 two three"), id);
}

#[test]
fn a_comments_words_move_with_the_text_and_are_checked_when_marked() {
    let mut page = Page::new(json!({}), doc_of(&[para("née à Zürich"), para("two")]));
    let id = page.id("née à Zürich");
    let mut editors = [Editor::open(&mut page, "ann", 1)];
    editors[0].type_after("née", " hier");
    let params = json!({
        "field": "body", "thread": "t1", "quote": "Zürich",
        "from": { "block": id, "offset": 6 }, "to": { "block": id, "offset": 12 },
    });
    let marked = page.op("bob", "annotate", params.clone());
    assert_eq!(marked["committed"], true);
    sync(&mut page, &mut editors);
    let doc = settled(&mut page, &editors, "marked");
    let mut words = String::new();
    doc.walk(&mut |block| {
        for run in block.runs() {
            if let (Piece::Text(text), true) = (
                &run.piece,
                run.marks.contains_key(&MarkKey::Comment("t1".into())),
            ) {
                words.push_str(text);
            }
        }
    });
    assert_eq!(words, "Zürich");
    // The words moved on: the offsets name others now.
    assert_eq!(page.refused("annotate", params).0, "quote_changed");
    let gone = json!({ "field": "body", "thread": "t1" });
    assert_eq!(
        page.op("bob", "removeAnnotation", gone.clone())["changed"],
        true
    );
    assert_eq!(page.op("bob", "removeAnnotation", gone)["changed"], false);
    assert!(!page.row().to_string().contains("comment"));
}

// The offsets are the draft's own text's, where a line break and a mention are
// one character each, as an open editor counts them.
#[test]
fn a_comments_offsets_are_the_drafts_and_its_quote_the_texts() {
    let mention = json!({ "type": "mention", "attrs": { "table": "Page", "key": "k" } });
    let line = json!({ "type": "paragraph", "content": [
        { "type": "text", "text": "🚀 " }, mention, { "type": "hardBreak" },
        { "type": "text", "text": "éa" }
    ] });
    let empty = json!({ "type": "paragraph" });
    let callout = json!({ "type": "callout", "attrs": { "icon": "i" }, "content": [para("in")] });
    let body = doc_of(&[line, empty, callout, para("end")]);
    let mut page = Page::new(json!({}), body);
    let mut editors = [Editor::open(&mut page, "ann", 1)];
    let row = page.draft();
    let id = |at: usize| row["content"][at]["attrs"]["id"].as_str().expect("an id");
    let held: Vec<char> = editors[0].text(id(0)).to_string().chars().collect();
    let from = held
        .iter()
        .position(|c| *c == '\u{fffc}')
        .expect("the mention");
    let to = held
        .iter()
        .position(|c| *c == 'a')
        .expect("the last letter");
    assert_eq!((from, to), (2, 5));
    let annotate = |thread: &str, from: Value, to: Value, quote: &str| json!({ "field": "body", "thread": thread, "from": from, "to": to, "quote": quote });
    let point = |block: &str, offset: usize| json!({ "block": block, "offset": offset });
    let one = annotate("t1", point(id(0), from), point(id(0), to), "\né");
    assert_eq!(page.op("bob", "annotate", one)["changed"], true);
    let over = annotate("t2", point(id(0), to), point(id(3), 1), "a\n\nin\ne");
    assert_eq!(page.op("bob", "annotate", over)["changed"], true);
    let alone = annotate("t3", point(id(0), from), point(id(0), from + 1), "");
    assert_eq!(page.op("bob", "annotate", alone)["changed"], true);
    sync(&mut page, &mut editors);
    settled(&mut page, &editors, "marked");

    // What somebody typed where a line was turned into a callout is the
    // callout's own text, and is named by its id.
    editors[0].type_at(id(2), 0, "stray");
    sync(&mut page, &mut editors);
    let stray = annotate("t4", point(id(2), 0), point(id(2), 5), "stray");
    assert_eq!(page.op("bob", "annotate", stray)["committed"], true);
    sync(&mut page, &mut editors);
    settled(&mut page, &editors, "marked");
    assert!(page
        .markdown()
        .contains("<comment thread=\"t4\">stray</comment>\n\n<comment thread=\"t2\">in"));
}

#[test]
fn an_agent_edits_a_table_by_its_rows_its_columns_and_its_cells() {
    let start = [
        para("over"),
        table(&[&["name", "age"], &["ann", "40"], &["bob", "50"]]),
        side_by_side(&[para("left"), para("right")]),
    ];
    let mut page = Page::new(json!({}), doc_of(&start));
    let part = |page: &mut Page, at: usize| -> String {
        let id = &page.draft()["content"][1]["content"][at]["attrs"]["id"];
        id.as_str().expect("an id").to_owned()
    };
    let (age, ann) = (part(&mut page, 1), part(&mut page, 3));
    let forty = page.id("40");
    let mut editors = [Editor::open(&mut page, "eve", 1)];
    editors[0].type_after("bob", "by");
    page.op(
        "agent",
        "editDocument",
        json!({ "field": "body", "format": "markdown", "edits": [
            { "insert": "| cid | 60 |\n| --- | --- |\n| dee |", "after": ann },
            { "insert": "| town |\n| :-: |\n| Rome |", "before": age },
            { "replace": forty, "with": "41\n\nor so" },
        ]}),
    );
    sync(&mut page, &mut editors);
    settled(&mut page, &editors, "after the agent's");
    let lines = |page: &mut Page| -> Vec<String> {
        let text = page.markdown();
        let lines = text.lines().filter(|line| line.starts_with('|'));
        lines.map(str::to_owned).collect()
    };
    let wanted = [
        "| name | town | age |",
        "| --- | :---: | --- |",
        "| ann | Rome | 41<br>or so |",
        "| cid |  | 60 |",
        "| dee |  |  |",
        "| bobby |  | 50 |",
    ];
    assert_eq!(lines(&mut page), wanted);

    // Rows and columns in JSON, by themselves.
    let row = |cells: usize| holder("tableRow", &vec![json!({ "type": "tableCell" }); cells]);
    let table = page.draft()["content"][1]["attrs"]["id"].clone();
    let left = page.draft()["content"][2]["content"][0]["attrs"]["id"].clone();
    page.edit(json!([
        { "insert": [row(3), row(1)], "into": table },
        { "delete": age },
        { "insert": holder("column", &[para("middle")]), "after": left },
    ]));
    assert_eq!(lines(&mut page)[6..], ["|  |  |", "|  |  |"]);
    let columns = &page.draft()["content"][2]["content"];
    assert_eq!(columns.as_array().map(Vec::len), Some(3));
}

#[test]
fn an_edit_that_would_break_a_table_is_refused_with_a_code_of_its_own() {
    let start = [table(&[&["name", "age"], &["ann", "40"]])];
    let mut page = Page::new(json!({}), doc_of(&start));
    let table = page.draft()["content"][0].clone();
    let ann = table["content"][3]["attrs"]["id"].clone();
    let table = table["attrs"]["id"].clone();
    let row = |cells: usize| holder("tableRow", &vec![json!({ "type": "tableCell" }); cells]);
    let bad = json!({ "type": "tableRow", "content": [para("x")] });
    for (edit, code, says) in [
        (
            json!({ "insert": row(3), "into": table }),
            "breaks_table",
            "edits[0]: a row of 3 cells does not go into a table of 2 columns",
        ),
        (
            json!({ "insert": para("x"), "after": ann }),
            "breaks_table",
            "edits[0]: a paragraph is no row",
        ),
        (
            json!({ "insert": row(2), "at": "end" }),
            "breaks_table",
            "edits[0]: a tableRow stands in a table alone",
        ),
        (
            json!({ "setDocument": row(2) }),
            "breaks_table",
            "edits[0]: a tableRow stands in a table alone",
        ),
        (
            json!({ "insert": bad, "into": table }),
            "invalid_content",
            "edits[0]: insert[0].content[0] does not belong",
        ),
    ] {
        let edit = json!({ "field": "body", "edits": [edit] });
        let (found, message) = page.refused("editDocument", edit);
        assert_eq!(found, code, "{message}");
        assert!(message.contains(says), "{message}");
    }
}

type Change = fn(&Editor);

fn delete(editor: &Editor, words: &str) {
    editor.write(|doc| {
        let block = id_of(doc, words);
        doc.apply(Edit::Delete { block }, &spec()).expect("deleted");
    });
}

// become turns the block that says some words into another kind.
fn turn(editor: &Editor, words: &str, kind: &str) {
    editor.write(|doc| {
        let id = id_of(doc, words);
        each(&mut doc.blocks, &mut |block| {
            if block.id.as_deref() == Some(&id) {
                block.kind = kind.to_owned();
            }
        });
    });
}

// wrap puts the block that says some words into a new one.
fn wrap(editor: &Editor, words: &str, kind: &str) {
    editor.write(|doc| {
        let id = id_of(doc, words);
        each(&mut doc.blocks, &mut |block| {
            if block.id.as_deref() == Some(&id) {
                let inner = block.clone();
                *block = Block::new(kind, Body::Blocks(vec![inner]));
            }
        });
    });
}

fn each(blocks: &mut [Block], visit: &mut impl FnMut(&mut Block)) {
    for block in blocks {
        if let Body::Blocks(children) = &mut block.body {
            each(children, visit);
        }
        visit(block);
    }
}

// split breaks the block that holds some text in two at a place, as Enter
// does: the block keeps what is before, and a new one after it the rest.
fn split(editor: &Editor, id: &str, at: usize) {
    editor.write(|doc| {
        let mut tail = None;
        each(&mut doc.blocks, &mut |block| {
            if block.id.as_deref() != Some(id) {
                return;
            }
            let mut rest = block.clone();
            rest.id = None;
            let text = derive::text_of_block(block);
            let (head, last): (String, String) = (
                text.chars().take(at).collect(),
                text.chars().skip(at).collect(),
            );
            block.body = Body::Text(plain(&head));
            rest.body = Body::Text(plain(&last));
            tail = Some(rest);
        });
        let blocks = tail.into_iter().collect();
        let place = Place::After(id.to_owned());
        doc.apply(Edit::Insert { blocks, place }, &spec())
            .expect("split");
    });
}

fn plain(text: &str) -> Vec<superschematic_rules_document::Inline> {
    let mut runs = Vec::new();
    push_text(&mut runs, text, &Marks::new());
    runs
}

fn mark(editor: &Editor, words: &str, from: usize, to: usize, key: &str, value: Value) {
    let id = id_of(&editor.read(), words);
    editor
        .text(&id)
        .mark(from..to, key, tree::to_loro(&value))
        .expect("marked");
    editor.doc.commit();
}

// The prototype's cases: two people change the same place before either has
// the other's edit.
#[test]
fn two_people_who_change_one_place_at_once_lose_nothing() {
    let callout = holder("callout", &[para("aaa"), para("bbb")]);
    let toggle = holder("toggle", &[para("TITLE"), para("aaa"), para("bbb")]);
    let cases: Vec<(&str, Value, Change, Change, &str)> = vec![
        (
            "type in two places in one paragraph",
            doc_of(&[para("one two three")]),
            |a| a.type_after("one", " ANN"),
            |b| b.type_after("three", " BOB"),
            "one ANN two three BOB\n",
        ),
        (
            "bold and link overlapping words",
            doc_of(&[para("one two three")]),
            |a| mark(a, "one two three", 0, 7, "bold", json!({})),
            |b| mark(b, "one two three", 4, 13, "link", json!({ "href": "/x" })),
            "**one [two](/x)**[ three](/x)\n",
        ),
        (
            "both type on a blank page",
            Value::Null,
            |a| a.write(|doc| doc.blocks = vec![Block::paragraph(plain("ANN"))]),
            |b| b.write(|doc| doc.blocks = vec![Block::paragraph(plain("BOB"))]),
            "ANN\n\nBOB\n",
        ),
        (
            "type while the other splits the line before it",
            doc_of(&[para("one two three")]),
            |a| a.type_after("three", " ANN"),
            |b| split(b, &id_of(&b.read(), "one two three"), 3),
            "one ANN\n\n&#32;two three\n",
        ),
        (
            "type while the other turns the line into a heading",
            doc_of(&[para("one two"), para("z")]),
            |a| a.type_after("one", " ANN"),
            |b| turn(b, "one two", "heading"),
            "# one ANN two\n\nz\n",
        ),
        (
            "both turn a line into a heading",
            doc_of(&[para("one two"), para("z")]),
            |a| turn(a, "one two", "heading"),
            |b| turn(b, "one two", "heading"),
            "# one two\n\nz\n",
        ),
        (
            "type while the other moves the block",
            doc_of(&[para("one two"), para("mid"), para("z")]),
            |a| a.type_after("one", " ANN"),
            |b| {
                b.write(|doc| {
                    let block = id_of(doc, "one two");
                    let place = Place::End;
                    doc.apply(Edit::Move { block, place }, &spec())
                        .expect("moved");
                });
            },
            "mid\n\nz\n\none ANN two\n",
        ),
        (
            "type while the other wraps it in a quote",
            doc_of(&[para("one two"), para("z")]),
            |a| a.type_after("one", " ANN"),
            |b| wrap(b, "one two", "blockquote"),
            "> one ANN two\n\nz\n",
        ),
        (
            "both delete one of a callout's two lines",
            doc_of(&[para("keep"), callout, para("end")]),
            |a| delete(a, "aaa"),
            |b| delete(b, "bbb"),
            "keep\n\n<callout>\n</callout>\n\nend\n",
        ),
        (
            "both delete one of the page's two lines",
            doc_of(&[para("aaa"), para("bbb")]),
            |a| delete(a, "aaa"),
            |b| delete(b, "bbb"),
            "",
        ),
        (
            "both delete one of a toggle's two lines",
            doc_of(&[para("keep"), toggle, para("end")]),
            |a| delete(a, "aaa"),
            |b| delete(b, "bbb"),
            "keep\n\n<toggle>\nTITLE\n</toggle>\n\nend\n",
        ),
        (
            "type in a list item the other deletes",
            doc_of(&[list(&["aaa", "bbb"]), para("end")]),
            |a| a.type_after("aaa", " ANN"),
            |b| {
                b.write(|doc| {
                    let Body::Blocks(items) = &mut doc.blocks[0].body else {
                        panic!("a list");
                    };
                    items.remove(0);
                });
            },
            "- &#32;ANN\n- bbb\n\nend\n",
        ),
    ];
    for (name, body, first, second, wanted) in cases {
        let mut page = Page::new(json!({}), body);
        let mut editors = [
            Editor::open(&mut page, "ann", 1),
            Editor::open(&mut page, "bob", 2),
        ];
        first(&editors[0]);
        second(&editors[1]);
        sync(&mut page, &mut editors);
        settled(&mut page, &editors, name);
        let shown = page.markdown();
        // Which of two new blocks comes first is Loro's to say.
        let mirrored = name.contains("blank") && shown == "BOB\n\nANN\n";
        assert!(shown == wanted || mirrored, "{name}:\n{shown}");
        // Somebody keeps working.
        editors[1].write(|doc| doc.blocks.push(Block::paragraph(plain("more"))));
        sync(&mut page, &mut editors);
        settled(&mut page, &editors, name);
    }
}

/// A small generator (xorshift*), seeded, so a failure repeats.
struct Rng(u64);

impl Rng {
    fn below(&mut self, most: usize) -> usize {
        self.0 ^= self.0 >> 12;
        self.0 ^= self.0 << 25;
        self.0 ^= self.0 >> 27;
        (self.0.wrapping_mul(0x2545_F491_4F6C_DD1D) >> 16) as usize % most.max(1)
    }
}

fn text_blocks(doc: &Doc) -> Vec<(String, usize)> {
    let mut found = Vec::new();
    doc.walk(&mut |block| {
        if let (Body::Text(_), Some(id)) = (&block.body, &block.id) {
            if block.kind != "tableCell" {
                found.push((id.clone(), derive::text_of_block(block).chars().count()));
            }
        }
    });
    found
}

fn tables(doc: &Doc) -> Vec<Block> {
    let mut found = Vec::new();
    doc.walk(&mut |block| {
        if block.kind == "table" {
            found.push(block.clone());
        }
    });
    found
}

// words_of is the text of some blocks of a table: a row, or the cells of a
// column.
fn words_of<'b>(blocks: impl IntoIterator<Item = &'b Block>) -> String {
    let mut words = String::new();
    for block in blocks {
        block.walk(&mut |block| words.push_str(&derive::text_of_block(block)));
    }
    words
}

// table_edit is one of a table: typing in a cell, mostly, and otherwise rows
// and columns that come, move and go. One goes only while it says nothing, so
// what others type in it meanwhile must stay.
fn table_edit(table: &Block, rng: &mut Rng, typed: &mut Typed) -> Edit {
    let id = |block: &Block| block.id.clone().expect("each part has an id");
    let (columns, rows): (Vec<&Block>, Vec<&Block>) = table
        .children()
        .iter()
        .partition(|part| part.kind == "tableColumn");
    if rows.is_empty() {
        return Edit::Replace {
            block: id(table),
            with: vec![Block::paragraph(plain(&typed.next()))],
        };
    }
    let (row, column) = (rng.below(rows.len()), rng.below(columns.len()));
    let beside = |rng: &mut Rng, part: &Block| match rng.below(2) {
        0 => Place::Before(id(part)),
        _ => Place::After(id(part)),
    };
    let new = |rows: &[&[&str]]| Doc::of_json(&doc_of(&[self::table(rows)]), &spec()).blocks;
    match rng.below(8) {
        0 => Edit::Insert {
            blocks: new(&[&[""]]),
            place: beside(rng, rows[row]),
        },
        1 => {
            let head = typed.next();
            let lines: [&[&str]; 2] = [&[&head], &[""]];
            Edit::Insert {
                blocks: new(&lines[..1 + rng.below(rows.len().min(2))]),
                place: beside(rng, columns[column]),
            }
        }
        2 | 3 if words_of([rows[row]]).is_empty() => Edit::Delete {
            block: id(rows[row]),
        },
        4 | 5 if words_of(rows.iter().map(|row| &row.children()[column])).is_empty() => {
            Edit::Delete {
                block: id(columns[column]),
            }
        }
        2 | 4 if rows.len() > 1 => Edit::Move {
            place: beside(rng, rows[(row + 1) % rows.len()]),
            block: id(rows[row]),
        },
        3 | 5 if columns.len() > 1 => Edit::Move {
            place: beside(rng, columns[(column + 1) % columns.len()]),
            block: id(columns[column]),
        },
        // The row said again with a word more, by itself or by its lines.
        _ => {
            let mut row = rows[row].clone();
            if let Body::Blocks(cells) = &mut row.body {
                if let Body::Text(runs) = &mut cells[column].body {
                    push_text(runs, &typed.next(), &Marks::new());
                }
            }
            let block = id(&row);
            if rng.below(2) == 0 {
                each(std::slice::from_mut(&mut row), &mut |block| block.id = None);
            }
            Edit::Replace {
                block,
                with: vec![row],
            }
        }
    }
}

// Every character typed is one of its own, so one that is lost is known.
struct Typed(u32);

impl Typed {
    fn next(&mut self) -> String {
        self.0 += 1;
        char::from_u32(0x4e00 + self.0)
            .expect("a character")
            .to_string()
    }

    fn missing(&self, text: &str) -> Vec<char> {
        let held: BTreeSet<char> = text.chars().collect();
        (1..=self.0)
            .filter_map(|n| char::from_u32(0x4e00 + n))
            .filter(|c| !held.contains(c))
            .collect()
    }
}

// one_edit is a person's: mostly typing, and otherwise what moves, splits,
// wraps and turns blocks, none of which takes a character away.
fn one_edit(editor: &Editor, rng: &mut Rng, typed: &mut Typed) {
    let doc = editor.read();
    let tables = tables(&doc);
    if !tables.is_empty() && rng.below(3) == 0 {
        let table = &tables[rng.below(tables.len())];
        let cells: Vec<&Block> = table.children().iter().flat_map(Block::children).collect();
        let named = cells.get(rng.below(cells.len().max(1)));
        if let (Some(Block { id: Some(id), .. }), 0) = (named, rng.below(2)) {
            let size = editor.text(id).len_unicode();
            editor.type_at(id, rng.below(size + 1), &typed.next());
            return;
        }
        let edit = table_edit(table, rng, typed);
        editor.write(|doc| doc.apply(edit, &spec()).expect("the table's edit"));
        return;
    }
    let places = text_blocks(&doc);
    if places.is_empty() {
        let first = typed.next();
        editor.write(|doc| doc.blocks.push(Block::paragraph(plain(&first))));
        return;
    }
    let (id, size) = places[rng.below(places.len())].clone();
    let at = rng.below(size + 1);
    let turned = |kind: &'static str| {
        editor.write(|doc| {
            each(&mut doc.blocks, &mut |block| {
                if block.id.as_deref() == Some(&id) {
                    block.kind = kind.to_owned();
                }
            });
        });
    };
    match rng.below(16) {
        0..=5 => editor.type_at(&id, at, &typed.next()),
        6 if size > 0 => {
            let text = editor.text(&id);
            let key = if rng.below(2) == 0 { "bold" } else { "italic" };
            text.mark(0..size, key, tree::to_loro(&json!({})))
                .expect("marked");
            editor.doc.commit();
        }
        7 | 8 => split(editor, &id, at),
        9 => turned("heading"),
        10 => turned("paragraph"),
        11 => editor.write(|doc| {
            each(&mut doc.blocks, &mut |block| {
                if block.id.as_deref() == Some(&id) {
                    let inner = block.clone();
                    *block = Block::new("blockquote", Body::Blocks(vec![inner]));
                }
            });
        }),
        // The block goes beside an empty one, or into the first table's place.
        12 => editor.write(|doc| {
            each(&mut doc.blocks, &mut |block| {
                if block.id.as_deref() == Some(&id) {
                    let inner = Block::new("column", Body::Blocks(vec![block.clone()]));
                    let other = Block::new("column", Body::Blocks(Vec::new()));
                    *block = Block::new("columns", Body::Blocks(vec![inner, other]));
                }
            });
        }),
        13 if !tables.is_empty() => editor.write(|doc| {
            let block = tables[0].id.clone().expect("an id");
            let place = match rng.below(2) {
                0 => Place::Before(id.clone()),
                _ => Place::After(id.clone()),
            };
            let moved = doc.apply(Edit::Move { block, place }, &spec());
            moved.expect("the table moved");
        }),
        // A block moves beside another, or into a new last place.
        _ => editor.write(|doc| {
            let (other, _) = places[rng.below(places.len())].clone();
            let place = match rng.below(3) {
                0 => Place::End,
                1 if other != id => Place::Before(other),
                _ if other != id => Place::After(other),
                _ => Place::Start,
            };
            doc.apply(
                Edit::Move {
                    block: id.clone(),
                    place,
                },
                &spec(),
            )
            .expect("moved");
        }),
    }
}

// agent_edit is an agent's: an edit by id, or the whole document written
// again from what it read, with its blocks' ids or without, through the
// operation or as an ordinary update of the row.
fn agent_edit(page: &mut Page, rng: &mut Rng, typed: &mut Typed) {
    let said = typed.next();
    let read = page.draft();
    let mut doc = Doc::of_json(&read, &spec());
    let places = text_blocks(&doc);
    let tables = tables(&doc);
    if !tables.is_empty() && rng.below(3) == 0 {
        let table = &tables[rng.below(tables.len())];
        let edit = table_edit(table, rng, typed);
        doc.apply(edit, &spec()).expect("the table's edit");
        if rng.below(2) == 0 {
            each(&mut doc.blocks, &mut |block| block.id = None);
        }
        let text = markdown::render(&doc, true, &spec());
        let edit =
            json!({ "field": "body", "format": "markdown", "edits": [{ "setDocument": text }] });
        page.op("agent", "editDocument", edit);
        page.edit(json!([{ "insert": para(&said), "at": "end" }]));
        return;
    }
    if rng.below(3) == 0 || places.is_empty() {
        let edit = match places.get(rng.below(places.len().max(1))) {
            Some((id, _)) => json!({ "insert": para(&said), "after": id }),
            None => json!({ "insert": para(&said), "at": "end" }),
        };
        assert_eq!(page.edit(json!([edit]))["committed"], true);
        return;
    }
    if rng.below(2) == 0 {
        let at = rng.below(doc.blocks.len() + 1);
        doc.blocks.insert(at, Block::paragraph(plain(&said)));
    } else {
        let (id, _) = &places[rng.below(places.len())];
        each(&mut doc.blocks, &mut |block| {
            if let (true, Body::Text(runs)) = (block.id.as_ref() == Some(id), &mut block.body) {
                push_text(runs, &said, &Marks::new());
            }
        });
    }
    if rng.below(2) == 0 {
        each(&mut doc.blocks, &mut |block| block.id = None);
    }
    let value = doc.to_json();
    if rng.below(2) == 0 {
        assert_eq!(
            page.edit(json!([{ "setDocument": value }]))["committed"],
            true
        );
    } else {
        page.update(json!({ "body": value }));
    }
}

fn session(seed: u64, offline: bool, steps: usize) {
    let mut rng = Rng(seed.wrapping_mul(0x9E37_79B9_7F4A_7C15) | 1);
    let mut typed = Typed(0);
    let base = doc_of(&[
        heading(1, "Head"),
        para("alpha beta gamma"),
        holder("callout", &[para("call one"), para("call two")]),
        holder("toggle", &[para("title"), para("body")]),
        list(&["x1", "x2", "x3"]),
        table(&[&["a", "b", ""], &["", "e", ""], &["", "", ""]]),
        side_by_side(&[para("left"), table(&[&["", "k"]])]),
        para("last line"),
    ]);
    let config = json!({ "shallowAfterCommits": 0, "compactAfterUpdates": 5 });
    let mut page = Page::new(config, base);
    let mut editors: Vec<Editor> = ["ann", "bob", "cid"]
        .into_iter()
        .zip(1..)
        .map(|(name, peer)| Editor::open(&mut page, name, peer))
        .collect();
    let what = format!("seed {seed}, offline {offline}");
    for _ in 0..steps {
        let who = rng.below(editors.len());
        one_edit(&editors[who], &mut rng, &mut typed);
        if rng.below(5) == 0 {
            agent_edit(&mut page, &mut rng, &mut typed);
        }
        if !offline {
            sync(&mut page, &mut editors);
        } else if rng.below(4) == 0 {
            // One of them is back for a moment.
            let who = rng.below(editors.len());
            if let Some(answer) = editors[who].send(&mut page) {
                assert_eq!(answer["committed"], true, "{what}: {answer}");
            }
            editors[who].hear(&mut page);
        }
    }
    sync(&mut page, &mut editors);
    let doc = settled(&mut page, &editors, &what);
    let lost = typed.missing(&derive::text(&doc));
    assert!(lost.is_empty(), "{what}: {lost:?} of {} are lost", typed.0);
}

#[test]
fn three_people_and_an_agent_who_edit_at_random_converge_and_lose_nothing() {
    for seed in 1..=12 {
        session(seed, false, 30);
        session(seed, true, 40);
    }
}

#[test]
#[ignore = "minutes long; run by hand after a change of the tree's rules"]
fn a_long_run_of_random_sessions_converges_and_loses_nothing() {
    for seed in 1000..1400 {
        session(seed, false, 40);
        session(seed, true, 80);
    }
}

#[test]
fn a_cut_of_the_history_deletes_only_what_left_before_the_last_one() {
    let config = json!({ "shallowAfterCommits": 3, "maxDocumentBytes": 65536 });
    let mut page = Page::new(config, doc_of(&[para("one"), para("two"), para("three")]));
    let mut editors = [
        Editor::open(&mut page, "ann", 1),
        Editor::open(&mut page, "bob", 2),
    ];
    let two = page.id("two");
    delete(&editors[0], "two");
    let nodes = |editor: &Editor| editor.doc.get_tree("body").get_nodes(false).len();
    // The first cut starts the history: nothing is old yet.
    for n in 0..5 {
        sync(&mut page, &mut editors);
        editors[n % 2].type_after("one", "!");
        assert_eq!(nodes(&editors[0]), 3, "after {n}");
    }
    // The sixth commit is the second cut.
    sync(&mut page, &mut editors);
    assert_eq!((nodes(&editors[0]), nodes(&editors[1])), (2, 2));
    settled(&mut page, &editors, "after the cut");
    assert_eq!(page.markdown(), "one!!!!!\n\nthree\n");
    assert_eq!(
        page.refused(
            "editDocument",
            json!({
                "field": "body", "edits": [{ "delete": two }]
            })
        )
        .0,
        "block_not_found"
    );
    // Both go on from there, and somebody new too.
    editors[0].type_after("three", "?");
    let newer = Editor::open(&mut page, "cid", 3);
    newer.type_after("one", "+");
    let mut editors: Vec<Editor> = editors.into_iter().chain([newer]).collect();
    sync(&mut page, &mut editors);
    settled(&mut page, &editors, "after the next edits");
    assert_eq!(page.markdown(), "one+!!!!!\n\nthree?\n");
}

// An editor who never got the deletion would not see an update that builds on
// it, so the signal always holds it, whoever's blocks they are.
#[test]
fn the_blocks_a_cut_deletes_fit_the_signal_that_says_so() {
    let mut page = Page::new(
        json!({ "shallowAfterCommits": 40 }),
        doc_of(&[para("stays")]),
    );
    for n in 0..40 {
        let mut one = Editor::open(&mut page, "ann", (1 << 52) - 1 - n * 7919);
        one.write(|doc| doc.blocks.push(Block::paragraph(plain("goes"))));
        one.send(&mut page);
    }
    page.edit(json!([{ "setDocument": para("stays") }]));
    let mut editors = [Editor::open(&mut page, "bob", 3)];
    for _ in 0..90 {
        editors[0].type_after("stays", "!");
        sync(&mut page, &mut editors);
    }
    let purges: Vec<&Value> = page
        .signals
        .iter()
        .filter(|signal| signal["committed"] == true && signal["author"] == "bob")
        .filter(|signal| signal.get("clientId").is_none())
        .collect();
    assert_eq!(purges.len(), 1, "the second cut after they left");
    assert!(purges[0]["update"].is_string(), "{}", purges[0]);
    let left = editors[0].doc.get_tree("body").get_nodes(false).len();
    assert_eq!(left, 41 - 32);
    settled(&mut page, &editors, "after the cuts");
}

#[test]
fn a_row_older_than_its_draft_gives_everybody_the_same_blocks() {
    let mut page = Page::new(json!({}), doc_of(&[para("one"), para("two")]));
    // As a row Collaborative was added to later has none of its state.
    page.host.memory.sub_rows.clear();
    page.host
        .memory
        .rows
        .values_mut()
        .for_each(|row| row.owned.clear());
    let mut editors = [
        Editor::open(&mut page, "ann", 1),
        Editor::open(&mut page, "bob", 2),
    ];
    editors[0].type_after("one", " ANN");
    editors[1].type_after("two", " BOB");
    sync(&mut page, &mut editors);
    settled(&mut page, &editors, "after both");
    assert_eq!(page.markdown(), "one ANN\n\ntwo BOB\n");
}

#[test]
fn an_edit_built_on_a_draft_that_was_discarded_is_told_to_start_over() {
    let mut page = Page::new(json!({ "fields": ["title"] }), Value::Null);
    let open = |page: &mut Page, peer: u64| {
        let draft = page.op("ann", "readDraft", json!({}));
        let doc = LoroDoc::new();
        doc.set_peer_id(peer).unwrap();
        let bytes = BASE64.decode(draft["snapshot"].as_str().unwrap()).unwrap();
        doc.import(&bytes).unwrap();
        doc
    };
    let doc = open(&mut page, 1);
    let from = doc.oplog_vv();
    page.op("ann", "discardDraft", json!({}));
    doc.get_text("title").insert(0, "My ").unwrap();
    doc.commit();
    let update = BASE64.encode(doc.export(ExportMode::updates(&from)).unwrap());
    let refused = page.refused("applyUpdate", json!({ "update": update }));
    assert_eq!(refused.0, "stale_base");
}

// The rich text guide's order for a table whose editors hold drafts: the
// document is filled first and joins the fields later, so no draft is
// touched on the way.
#[test]
fn a_document_that_joins_the_fields_later_is_edited_from_the_rows_value() {
    let mut page = Page::new(
        json!({ "fields": ["title"], "autoCommit": false }),
        Value::Null,
    );
    let draft = page.op("ann", "readDraft", json!({}));
    let doc = LoroDoc::new();
    doc.import(&BASE64.decode(draft["snapshot"].as_str().unwrap()).unwrap())
        .unwrap();
    let from = doc.oplog_vv();
    doc.get_text("title").insert(0, "My ").unwrap();
    doc.commit();
    let update = BASE64.encode(doc.export(ExportMode::updates(&from)).unwrap());
    page.op("ann", "applyUpdate", json!({ "update": update }));
    page.update(json!({ "body": doc_of(&[para("filled")]) }));
    page.host.spec = page_type(json!({ "autoCommit": false }));
    assert_eq!(page.markdown(), "filled\n");
    let draft = page.op("ann", "readDraft", json!({}));
    assert_eq!(draft["values"]["title"], "My Page");
    assert_eq!(draft["pending"], true);
}

// Another behavior's operation that writes the document (an approved
// proposal) brings the draft with it, as an ordinary update does.
#[test]
fn a_document_another_behaviors_operation_writes_reaches_the_draft() {
    let mut page = Page::new(json!({}), doc_of(&[para("one")]));
    page.host.spec = page_type(json!({})).with(UseSpec::on_type(
        "Revisions",
        json!({ "review": { "permission": "pages.review" } }),
    ));
    let one = page.id("one");
    let patch = json!({ "body": doc_of(&[para("one"), para("two")]) });
    let proposed = page.host.invoke(
        &ann(),
        PAGE,
        "Revisions",
        "propose",
        json!({ "patch": patch }),
    );
    let number = result(proposed)["id"].clone();
    let reviewer = caller("rae", &["pages.review"]);
    let approved = page.host.invoke(
        &reviewer,
        PAGE,
        "Revisions",
        "approve",
        json!({ "proposal": number }),
    );
    changed(approved);
    assert_eq!(page.markdown(), "one\n\ntwo\n");
    assert_eq!(page.id("one"), one);
}

// What a page of many blocks costs, by hand in a release build:
// cargo test --release -p superschematic-rules-behaviors --test
// collaborative_document -- --ignored --nocapture time
#[test]
#[ignore = "it prints times, which only a release build's mean something"]
fn the_time_an_edit_of_a_long_page_takes() {
    for blocks in [200, 1000, 3000] {
        let content: Vec<Value> = (0..blocks)
            .map(|n| match n % 10 {
                0 => heading(2, &format!("Section {n}")),
                5 => list(&["one", "two"]),
                _ => para(&format!(
                    "Paragraph {n} says a sentence or so of plain words."
                )),
            })
            .collect();
        let config = json!({ "maxDocumentBytes": 67108864, "shallowAfterCommits": 0 });
        let time = |what: &str, run: &mut dyn FnMut()| {
            let mut took: Vec<f64> = (0..5)
                .map(|_| {
                    let start = std::time::Instant::now();
                    run();
                    start.elapsed().as_secs_f64() * 1000.0
                })
                .collect();
            took.sort_by(f64::total_cmp);
            println!("{blocks} blocks, {what}: {:.1} ms", took[2]);
        };
        let mut created = Page::new(config.clone(), Value::Null);
        time("create", &mut || {
            created = Page::new(config.clone(), doc_of(&content));
        });
        let mut page = created;
        let mut ann = Editor::open(&mut page, "ann", 1);
        let (first, _) = text_blocks(&ann.read())[0].clone();
        time("a keystroke that commits", &mut || {
            ann.type_at(&first, 0, "x");
            assert_eq!(ann.send(&mut page).unwrap()["committed"], true);
            ann.hear(&mut page);
        });
        time("a block added by id", &mut || {
            page.edit(json!([{ "insert": para("new"), "after": first }]));
        });
        let mut round = 0;
        time(
            "the whole document set, one block changed, no ids",
            &mut || {
                round += 1;
                let mut changed = content.clone();
                changed[blocks / 2] = para(&format!("Round {round}"));
                page.edit(json!([{ "setDocument": changed }]));
            },
        );
        time("an ordinary update of the row", &mut || {
            round += 1;
            let mut changed = content.clone();
            changed[blocks / 2] = para(&format!("Round {round}"));
            page.update(json!({ "body": doc_of(&changed) }));
        });
        time("every block written anew", &mut || {
            round += 1;
            let changed: Vec<Value> = (0..blocks)
                .map(|n| para(&format!("{round} new {}", n * 7919 % 1000)))
                .collect();
            page.edit(json!([{ "setDocument": changed }]));
        });
        time("readDocument", &mut || {
            page.draft();
        });
    }
}

// ---- a version of the page put back (#1360) ----

/// A page that keeps its history in Revisions beside its draft.
fn page_with_history(body: Value) -> Page {
    let mut page = Page::new(json!({}), Value::Null);
    let spec = page_type(json!({})).with(UseSpec::on_type(
        "Revisions",
        json!({ "fold": { "quietMinutes": 5 } }),
    ));
    let audience = FieldSpec::new("audience", "string").unrestored();
    page.host = Host::new(core(), spec.with_field(audience));
    changed(page.host.create(
        &ann(),
        PAGE,
        json!({ "title": "Page", "body": body, "audience": "private" }),
    ));
    page
}

impl Page {
    fn revise(&mut self, who: &str, name: &str, params: Value) -> Value {
        self.now += 1;
        let outcome =
            self.host
                .invoke_at(&caller(who, &[]), self.now, PAGE, "Revisions", name, params);
        if let superschematic_rules::Outcome::Changed(changes) = &outcome {
            self.heard(changes);
        }
        result(outcome)
    }
}

/// A restore lands in the draft as the smallest edit that says the version:
/// every block it leaves keeps its id, and what another person is typing in a
/// block it does not touch stays, in their copy and on the page.
#[test]
fn a_restored_version_keeps_block_ids_and_what_others_are_typing() {
    let body = doc_of(&[para("The plan"), para("Its cost"), list(&["one", "two"])]);
    let mut page = page_with_history(body);
    let mut editors = [
        Editor::open(&mut page, "ann", 11),
        Editor::open(&mut page, "bob", 12),
    ];
    let ids: Vec<String> = ["The plan", "Its cost", "one", "two"]
        .iter()
        .map(|text| page.id(text))
        .collect();
    page.revise(
        "ann",
        "nameRevision",
        json!({ "revision": 1, "name": "Agreed" }),
    );

    // Somebody rewrites a paragraph, takes an item away and shares the page.
    editors[0].type_after("The plan", " nobody agreed to");
    sync(&mut page, &mut editors);
    let two = page.id("two");
    page.edit(json!([{ "delete": two }]));
    page.update(json!({ "audience": "everyone" }));
    sync(&mut page, &mut editors);

    // Bob is typing in the other paragraph, and has not sent it yet.
    editors[1].type_after("Its cost", ", in pounds");
    let done = page.revise("ann", "restoreRevision", json!({ "revision": 1 }));
    assert_eq!(done["restored"], json!(true));
    assert_eq!(done["fields"], json!(["body"]));
    sync(&mut page, &mut editors);

    let shown = settled(&mut page, &editors, "after the restore");
    for (text, id) in ["The plan", "Its cost, in pounds", "one"].iter().zip(&ids) {
        assert_eq!(&id_of(&shown, text), id, "{text}");
    }
    let text = page.markdown();
    assert!(text.contains("two") && !text.contains("nobody"), "{text}");
    // Who may read it is no part of a version.
    assert_eq!(page.host.row(PAGE).own["audience"], "everyone");

    // The restore is a version of its own, and what Bob typed is the next.
    let listed = page.revise(
        "ann",
        "listRevisions",
        json!({ "newest": true, "limit": 2, "data": false }),
    );
    let made: Vec<Value> = listed["items"]
        .as_array()
        .expect("items")
        .iter()
        .map(|item| json!([item["createdBy"], item["restoredFrom"]]))
        .collect();
    assert_eq!(made, [json!(["bob", null]), json!(["ann", 1])]);
}

/// A restore that changes the title beside the body reaches an open editor
/// whole, and what they type next commits (#1360).
#[test]
fn a_restore_of_a_plain_field_and_the_body_leaves_no_editor_behind() {
    let mut page = page_with_history(doc_of(&[para("The plan")]));
    let mut editors = [
        Editor::open(&mut page, "ann", 11),
        Editor::open(&mut page, "bob", 12),
    ];
    page.revise(
        "ann",
        "nameRevision",
        json!({ "revision": 1, "name": "Agreed" }),
    );
    page.update(json!({ "title": "Renamed", "body": doc_of(&[para("Another plan")]) }));
    sync(&mut page, &mut editors);
    let done = page.revise("ann", "restoreRevision", json!({ "revision": 1 }));
    assert_eq!(done["fields"], json!(["title", "body"]));
    sync(&mut page, &mut editors);
    for editor in &editors {
        assert_eq!(editor.doc.get_text("title").to_string(), "Page");
    }
    editors[1].type_after("The plan", ", again");
    let sent = editors[1].send(&mut page).expect("an edit");
    assert_eq!(sent["committed"], json!(true), "{sent}");
    sync(&mut page, &mut editors);
    settled(&mut page, &editors, "after the restore");
    assert_eq!(page.markdown().trim(), "The plan, again");
}
