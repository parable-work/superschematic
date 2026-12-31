//! A document in a draft's tree (#1348): what is written reads back, a write
//! touches what differs and no more, and a block keeps its id.

mod support;

use loro::{ExportMode, LoroDoc};
use serde_json::{json, Value};
use superschematic_rules_document::{check, tree, Block, Body, Doc, Spec};
use support::{draft, spec, Rng};

fn written(doc: &LoroDoc, want: &Value, spec: &Spec) -> Value {
    let mut want = Doc::of_json(want, spec);
    let body = doc.get_tree("body");
    want.adopt(&tree::read(&body, spec), spec);
    tree::write(&body, &want, spec).expect("the write runs");
    doc.commit();
    read(doc, spec)
}

fn read(doc: &LoroDoc, spec: &Spec) -> Value {
    tree::read(&doc.get_tree("body"), spec).to_json()
}

fn para(text: &str) -> Value {
    json!({ "type": "paragraph", "content": [{ "type": "text", "text": text }] })
}

fn page(content: Vec<Value>) -> Value {
    json!({ "type": "doc", "content": content })
}

fn id_at(doc: &Value, at: &str) -> String {
    doc.pointer(at)
        .and_then(|node| node.pointer("/attrs/id"))
        .and_then(Value::as_str)
        .unwrap_or_else(|| panic!("no id at {at} of {doc}"))
        .to_owned()
}

// How many operations the draft holds: what a write that changes nothing
// leaves alone.
fn size(doc: &LoroDoc) -> usize {
    doc.len_ops()
}

#[test]
fn any_document_reads_back_as_it_was_written_and_any_other_after_it() {
    let spec = spec();
    for seed in 1..400 {
        let mut rng = Rng(seed);
        let doc = draft(seed);
        for round in 0..4 {
            let body = doc.get_tree("body");
            let have = tree::read(&body, &spec);
            let mut want = support::doc(&mut rng);
            // Half of the rounds keep a part of what is there, moved about.
            if round % 2 == 1 {
                for block in &have.blocks {
                    if rng.one_in(2) {
                        let at = rng.below(want.blocks.len() + 1);
                        want.blocks.insert(at, block.clone());
                    }
                }
            }
            assert_eq!(check(&want.to_json(), &spec), [], "seed {seed}");
            let plain = want.clone();
            want.adopt(&have, &spec);
            assert!(want.same(&plain, &spec), "seed {seed}: adopting changed it");
            tree::write(&body, &want, &spec).expect("the write runs");
            doc.commit();
            let got = tree::read(&body, &spec);
            assert!(
                got.same(&want, &spec),
                "seed {seed} round {round}\nwant {}\ngot  {}",
                want.to_json(),
                got.to_json()
            );
            assert_eq!(check(&got.to_json(), &spec), [], "seed {seed}");
            // Written again, with its ids or without them, it is no edit.
            let before = size(&doc);
            tree::write(&body, &got, &spec).expect("the write runs");
            let mut bare = plain.clone();
            bare.adopt(&got, &spec);
            tree::write(&body, &bare, &spec).expect("the write runs");
            doc.commit();
            assert_eq!(size(&doc), before, "seed {seed} round {round}");
        }
    }
}

#[test]
fn a_block_keeps_its_id_through_a_change_of_type_a_wrap_and_a_move() {
    let spec = spec();
    let doc = draft(1);
    let first = written(
        &doc,
        &page(vec![para("one two"), para("mid"), para("z")]),
        &spec,
    );
    let id = id_at(&first, "/content/0");

    // A script sends the page back with no ids: the first line a heading.
    let heading = json!({ "type": "heading", "attrs": { "level": 2 },
        "content": [{ "type": "text", "text": "one two" }] });
    let second = written(&doc, &page(vec![heading, para("mid"), para("z")]), &spec);
    assert_eq!(id_at(&second, "/content/0"), id);
    assert_eq!(second.pointer("/content/0/type"), Some(&json!("heading")));

    // In a quote.
    let quote = json!({ "type": "blockquote", "content": [second["content"][0]] });
    let third = written(&doc, &page(vec![quote, para("mid"), para("z")]), &spec);
    assert_eq!(id_at(&third, "/content/0/content/0"), id);

    // At the end of the page.
    let moved = third["content"][0]["content"][0].clone();
    let fourth = written(&doc, &page(vec![para("mid"), para("z"), moved]), &spec);
    assert_eq!(id_at(&fourth, "/content/2"), id);
    assert_eq!(id_at(&fourth, "/content/0"), id_at(&first, "/content/1"));
}

#[test]
fn a_line_added_above_leaves_every_other_block_alone() {
    let spec = spec();
    let doc = draft(1);
    let lines: Vec<Value> = (0..50).map(|i| para(&format!("line {i}"))).collect();
    let before = written(&doc, &page(lines.clone()), &spec);
    let ops = size(&doc);
    let mut with = vec![para("new")];
    with.extend(lines);
    let after = written(&doc, &page(with), &spec);
    assert_eq!(id_at(&after, "/content/1"), id_at(&before, "/content/0"));
    // A node, its type, its text's container, and three letters.
    assert_eq!(size(&doc) - ops, 6);
}

#[test]
fn a_write_moves_as_few_blocks_as_the_new_order_needs() {
    let spec = spec();
    let doc = draft(1);
    let lines: Vec<Value> = (0..20).map(|i| para(&format!("line {i}"))).collect();
    let before = written(&doc, &page(lines), &spec);
    let ops = size(&doc);
    let mut content = before["content"].as_array().expect("a list").clone();
    let first = content.remove(0);
    content.push(first);
    let after = written(&doc, &page(content.clone()), &spec);
    assert_eq!(after["content"], Value::Array(content));
    assert_eq!(size(&doc) - ops, 1);
}

#[test]
fn what_a_reader_leaves_out_a_write_leaves_alone() {
    let spec = spec();
    let doc = draft(1);
    let first = written(&doc, &page(vec![para("one"), para("two")]), &spec);
    let body = doc.get_tree("body");
    // A later version's block, its attribute and its mark.
    let node = body.roots()[0];
    let data = body.get_meta(node).expect("the node's data");
    data.insert("type", "board").expect("set");
    data.insert("a:gap", 4).expect("set");
    doc.commit();
    let read_now = read(&doc, &spec);
    assert_eq!(read_now, first);
    let mut content = first["content"].as_array().expect("a list").clone();
    content[0]["content"][0]["text"] = json!("one!");
    content[1]["content"][0]["text"] = json!("two!");
    let after = written(&doc, &page(content.clone()), &spec);
    assert_eq!(after["content"], Value::Array(content));
    let kept = data.get("type").and_then(|v| v.into_value().ok());
    assert_eq!(kept, Some("board".into()));
    assert!(data.get("a:gap").is_some());
}

#[test]
fn a_block_written_back_is_the_one_that_left() {
    let spec = spec();
    let doc = draft(1);
    let first = written(&doc, &page(vec![para("one"), para("two")]), &spec);
    let id = id_at(&first, "/content/1");
    written(&doc, &page(vec![first["content"][0].clone()]), &spec);
    assert_eq!(doc.get_tree("body").nodes().len(), 2, "its node stays");
    let back = written(&doc, &first, &spec);
    assert_eq!(back, first);
    assert_eq!(id_at(&back, "/content/1"), id);
}

#[test]
fn a_purge_takes_the_empty_blocks_that_left_and_nothing_else() {
    let spec = spec();
    let doc = draft(1);
    let quote = json!({ "type": "blockquote", "content": [para("a"), para("b")] });
    let first = written(&doc, &page(vec![para("one"), quote, para("two")]), &spec);
    let kept = written(&doc, &page(vec![para("one")]), &spec);
    // Someone typed into a block that left.
    let two = loro::TreeID::try_from(id_at(&first, "/content/2").as_str()).expect("an id");
    let body = doc.get_tree("body");
    let data = body.get_meta(two).expect("the node's data");
    let Some(loro::ValueOrContainer::Container(loro::Container::Text(text))) = data.get("text")
    else {
        panic!("every node has its text");
    };
    text.insert(0, "kept").expect("typed");
    doc.commit();
    let gone = tree::gone(&body);
    assert_eq!(gone.len(), 4);
    let none = std::collections::HashSet::new();
    assert_eq!(
        tree::purge(&body, &none, 100).expect("the purge runs"),
        0,
        "a block that has only just left stays"
    );
    assert_eq!(
        tree::purge(&body, &gone, 2).expect("the purge runs"),
        2,
        "at most what it is told"
    );
    assert_eq!(tree::purge(&body, &gone, 100).expect("the purge runs"), 1);
    doc.commit();
    let shown = read(&doc, &spec);
    assert_eq!(shown["content"][0], kept["content"][0]);
    assert_eq!(
        shown.pointer("/content/1/content/0/text"),
        Some(&json!("kept"))
    );
    // A cut at the version before leaves a snapshot that reads the same.
    let cut = doc
        .export(ExportMode::shallow_snapshot(&doc.oplog_frontiers()))
        .expect("a snapshot");
    let other = draft(2);
    other.import(&cut).expect("it loads");
    assert_eq!(read(&other, &spec), shown);
}

#[test]
fn a_tree_nested_past_all_sense_shows_every_block() {
    let spec = spec();
    let doc = draft(1);
    let body = doc.get_tree("body");
    body.enable_fractional_index(0);
    let mut parent = None;
    for _ in 0..5_000 {
        let node = body.create(parent).expect("a node");
        let data = body.get_meta(node).expect("its data");
        data.insert("type", "blockquote").expect("set");
        parent = Some(node);
    }
    let last = body.get_meta(parent.expect("a node")).expect("its data");
    let text = last
        .insert_container("text", loro::LoroText::new())
        .expect("its text");
    text.insert(0, "deep").expect("typed");
    doc.commit();
    let shown = tree::read(&body, &spec);
    let mut count = 0;
    shown.walk(&mut |block| count += usize::from(block.kind == "blockquote"));
    assert_eq!(count, 5_000);
    assert_eq!(superschematic_rules_document::derive::text(&shown), "deep");
    let codes: Vec<&str> = check(&shown.to_json(), &spec)
        .iter()
        .map(|problem| problem.code.as_str())
        .collect();
    assert_eq!(codes, ["too_deep"]);
    // And a write over it runs.
    let want = Doc {
        blocks: vec![Block::new("paragraph", Body::Text(Vec::new()))],
    };
    tree::write(&body, &want, &spec).expect("the write runs");
    assert!(tree::read(&body, &spec).same(&want, &spec));
}

#[test]
fn a_value_nested_as_deep_as_an_update_can_be_read_on_a_small_stack() {
    let deep = |depth: usize| {
        (0..depth).fold(loro::LoroValue::Null, |held, _| {
            loro::LoroValue::from(vec![held])
        })
    };
    let author = std::thread::Builder::new().stack_size(512 << 20);
    let update = author.spawn(move || {
        let doc = draft(1);
        let body = doc.get_tree("body");
        let node = body.create(None).expect("a node");
        let data = body.get_meta(node).expect("its data");
        data.insert("type", "paragraph").expect("set");
        data.insert("a:x", deep(130_000)).expect("set");
        let text = data
            .insert_container("text", loro::LoroText::new())
            .expect("its text");
        text.insert(0, "words").expect("typed");
        text.mark(0..5, "bold", deep(120_000)).expect("marked");
        doc.commit();
        doc.export(ExportMode::all_updates()).expect("an update")
    });
    let update = update.expect("a thread").join().expect("it ends");
    let reader = std::thread::Builder::new().stack_size(1 << 20);
    let shown = reader.spawn(move || {
        let doc = draft(2);
        doc.import(&update).expect("it loads");
        read(&doc, &spec())
    });
    let shown = shown.expect("a thread").join().expect("it ends");
    assert_eq!(
        shown.pointer("/content/0/content/0/text"),
        Some(&json!("words"))
    );
}

#[test]
fn a_block_that_left_comes_back_inside_the_one_it_held() {
    let spec = spec();
    let quote = |id: &str, content: Vec<Value>| json!({ "type": "blockquote", "attrs": { "id": id }, "content": content });
    let doc = draft(1);
    let body = doc.get_tree("body");
    let new = json!({ "type": "blockquote", "content": [
        { "type": "blockquote", "content": [para("b")] }, { "type": "blockquote", "content": [para("c")] }
    ] });
    let shown = written(&doc, &page(vec![new]), &spec);
    let id = |at: &str| id_at(&shown, at);
    let (a, b, c) = (
        id("/content/0"),
        id("/content/0/content/0"),
        id("/content/0/content/1"),
    );
    let left = loro::TreeID::try_from(a.as_str()).expect("an id");
    let data = body.get_meta(left).expect("its data");
    data.insert("gone", true).expect("set");
    doc.commit();
    // It shows what it held in its place: b and c.
    let now = read(&doc, &spec);
    assert_eq!(
        [id_at(&now, "/content/0"), id_at(&now, "/content/1")],
        [b.clone(), c.clone()]
    );
    let inner = |at: &str| now.pointer(at).expect("a block").clone();
    let (words_b, words_c) = (inner("/content/0/content/0"), inner("/content/1/content/0"));
    // The first list is as it was, and a is wanted inside b.
    let want = page(vec![
        quote(&b, vec![words_b, quote(&a, vec![para("a")])]),
        quote(&c, vec![words_c]),
    ]);
    let shown = written(&doc, &want, &spec);
    let ids = ["/content/0", "/content/0/content/1", "/content/1"].map(|at| id_at(&shown, at));
    assert_eq!(ids, [b, a, c]);
    assert_eq!(shown["content"].as_array().map(Vec::len), Some(2));
}

#[test]
fn text_a_divider_shows_after_itself_outlives_the_divider() {
    let spec = spec();
    for becomes in [
        json!({ "type": "callout", "content": [para("in it")] }),
        json!({ "type": "heading", "content": [{ "type": "text", "text": "in it" }] }),
        json!({ "type": "image", "attrs": { "src": "/a.png" } }),
    ] {
        let doc = draft(1);
        let quote = json!({ "type": "blockquote", "content": [para("typed")] });
        let first = written(&doc, &page(vec![quote, para("last")]), &spec);
        let id = id_at(&first, "/content/0/content/0");
        let node = loro::TreeID::try_from(id.as_str()).expect("an id");
        let data = doc.get_tree("body").get_meta(node).expect("its data");
        data.insert("type", "horizontalRule").expect("set");
        doc.commit();
        let mut want = read(&doc, &spec);
        assert_eq!(want.pointer("/content/0/content/1"), Some(&para("typed")));
        let mut other = becomes.clone();
        other["attrs"]["id"] = json!(id);
        want["content"][0]["content"][0] = other;
        let after = written(&doc, &want, &spec);
        let same = Doc::of_json(&after, &spec).same(&Doc::of_json(&want, &spec), &spec);
        assert!(same, "{becomes}: {after}");
    }
}

#[test]
fn text_an_item_shows_outside_its_list_is_there_once_after_a_write() {
    let spec = spec();
    let doc = draft(1);
    let body = doc.get_tree("body");
    let callout = json!({ "type": "callout", "content": [para("b"), para("c")] });
    let page_now = page(vec![para("a"), callout]);
    let first = written(&doc, &page_now, &spec);
    // Two paragraphs are items now, and stand in no list.
    for at in ["/content/0", "/content/1/content/0"] {
        let id = loro::TreeID::try_from(id_at(&first, at).as_str()).expect("an id");
        let data = body.get_meta(id).expect("its data");
        data.insert("type", "listItem").expect("set");
    }
    doc.commit();
    // A list that is laid out anew has a block for the text, and one that is
    // as it was has the item yet.
    let mut want = read(&doc, &spec);
    assert_eq!(want.pointer("/content/0"), Some(&para("a")));
    let list = |want: &mut Value, at: &str| {
        let list = want.pointer_mut(at).and_then(Value::as_array_mut);
        list.expect("a list").push(para("new"));
    };
    for at in ["/content/1/content", "/content"] {
        list(&mut want, at);
        let after = written(&doc, &want, &spec);
        let same = |have: &Value, want: &Value| {
            Doc::of_json(have, &spec).same(&Doc::of_json(want, &spec), &spec)
        };
        assert!(same(&after, &want), "{after}");
        want = after;
    }
    // A block that goes takes the text along.
    let mut want = read(&doc, &spec);
    let id = loro::TreeID::try_from(id_at(&want, "/content/1/content/0").as_str()).expect("an id");
    let data = body.get_meta(id).expect("its data");
    data.insert("type", "listItem").expect("set");
    doc.commit();
    want["content"].as_array_mut().expect("a list").remove(1);
    assert_eq!(written(&doc, &want, &spec), want);
}
