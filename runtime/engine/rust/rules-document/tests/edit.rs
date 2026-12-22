//! The edits an operation makes (#1348): each by a block's id, a heading or
//! words, on a document that keeps the ids of what stays.

mod support;

use serde_json::json;
use superschematic_rules_document::edit::{Edit, Place, Point, Refusal};
use superschematic_rules_document::{check, markdown, Block, Doc, Spec};
use support::spec;

const PAGE: &str = "\
<!-- id: h1 -->
# Plan

<!-- id: p1 -->
Ship **it** on Friday.

<!-- id: h2 -->
## Risks

<!-- id: p2 -->
None yet.

<!-- id: l -->
- <!-- id: i1 -->
  <!-- id: a -->
  one
- <!-- id: i2 -->
  <!-- id: b -->
  two

<!-- id: h3 -->
## Next

<!-- id: q -->
> <!-- id: c -->
> quoted
";

fn blocks(text: &str, spec: &Spec) -> Vec<Block> {
    markdown::parse_blocks(text, spec)
}

fn edited(edits: Vec<Edit>) -> Result<Doc, Refusal> {
    let spec = spec();
    let mut doc = markdown::parse(PAGE, &spec);
    for edit in edits {
        doc.apply(edit, &spec)?;
    }
    assert_eq!(check(&doc.to_json(), &spec), []);
    Ok(doc)
}

fn text(doc: &Doc) -> String {
    markdown::render(doc, false, &spec())
}

fn ids(doc: &Doc) -> Vec<String> {
    let mut ids = Vec::new();
    doc.walk(&mut |block| ids.push(block.id.clone().unwrap_or("new".into())));
    ids
}

fn insert(text: &str, place: Place) -> Vec<Edit> {
    vec![Edit::Insert {
        blocks: blocks(text, &spec()),
        place,
    }]
}

#[test]
fn a_block_goes_where_it_is_told() {
    let doc = edited(insert("a\n\nb", Place::After("p1".into()))).expect("made");
    assert_eq!(ids(&doc)[..5], ["h1", "p1", "new", "new", "h2"]);
    let doc = edited(insert("a", Place::Start)).expect("made");
    assert_eq!(ids(&doc)[..2], ["new", "h1"]);
    let doc = edited(insert("a", Place::Into("q".into()))).expect("made");
    assert!(text(&doc).ends_with("> quoted\n>\n> a\n"));
    // A list takes the items of a list, and a block as one.
    let doc = edited(insert("- x\n- y", Place::Before("i2".into()))).expect("made");
    assert!(text(&doc).contains("- one\n- x\n- y\n- two\n"));
    let doc = edited(insert("x", Place::Into("l".into()))).expect("made");
    assert!(text(&doc).contains("- one\n- two\n- x\n"));
    // An id in what is inserted is another block's.
    let doc = edited(insert("<!-- id: p1 -->\nx", Place::End)).expect("made");
    assert_eq!(ids(&doc).last().map(String::as_str), Some("new"));
    assert_eq!(
        edited(insert("a", Place::After("no".into()))),
        Err(Refusal::NoBlock("no".into()))
    );
    assert_eq!(
        edited(insert("a", Place::Into("p1".into()))),
        Err(Refusal::HoldsNone("p1".into()))
    );
}

#[test]
fn a_block_and_a_section_are_replaced_and_what_stays_keeps_its_id() {
    let replace = |block: &str, with: &str| Edit::Replace {
        block: block.into(),
        with: blocks(with, &spec()),
    };
    let doc = edited(vec![replace("p1", "Ship on Monday.")]).expect("made");
    assert_eq!(ids(&doc)[..3], ["h1", "p1", "h2"]);
    let doc = edited(vec![replace("i1", "- one\n- one and a half")]).expect("made");
    assert!(text(&doc).contains("- one\n- one and a half\n- two\n"));
    let section = |heading: &str, with: &str| Edit::ReplaceSection {
        heading: heading.into(),
        with: blocks(with, &spec()),
    };
    // The heading stays when the content has none of its own.
    for heading in ["Risks", "## Risks", "h2"] {
        let doc = edited(vec![section(heading, "One.\n\n### Detail")]).expect("made");
        assert_eq!(ids(&doc), ["h1", "p1", "h2", "p2", "new", "h3", "q", "c"]);
        assert!(text(&doc).contains("## Risks\n\nOne.\n\n### Detail\n\n## Next"));
    }
    let doc = edited(vec![section("Risks", "## Dangers\n\nOne.")]).expect("made");
    assert!(text(&doc).contains("Friday.\n\n## Dangers\n\nOne.\n\n## Next"));
    assert_eq!(ids(&doc)[2], "h2");
    assert_eq!(
        edited(vec![section("Nope", "x")]),
        Err(Refusal::NoText("Nope".into()))
    );
    let twice = vec![
        Edit::Insert {
            blocks: blocks("# Risks", &spec()),
            place: Place::End,
        },
        section("Risks", "x"),
    ];
    assert_eq!(edited(twice), Err(Refusal::ManyTexts("Risks".into(), 2)));
    let doc = edited(vec![Edit::SetDocument {
        blocks: blocks("# Plan\n\nShip **it** on Friday.\n\nnew", &spec()),
    }])
    .expect("made");
    assert_eq!(ids(&doc)[..2], ["h1", "p1"]);
}

#[test]
fn words_are_replaced_where_they_stand_once() {
    let replace = |text: &str, with: &str, block: Option<&str>| {
        edited(vec![Edit::ReplaceText {
            text: text.into(),
            with: with.into(),
            block: block.map(str::to_owned),
        }])
    };
    let doc = replace("Ship it on Friday", "Ship it all by Monday\nsharp", None).expect("made");
    assert!(text(&doc).contains("Ship **it** all by Monday\\\nsharp."));
    assert_eq!(ids(&doc)[1], "p1");
    assert_eq!(
        replace("nope", "x", None),
        Err(Refusal::NoText("nope".into()))
    );
    assert_eq!(replace("", "x", None), Err(Refusal::NoText(String::new())));
    assert!(matches!(
        replace("n", "x", None),
        Err(Refusal::ManyTexts(_, _))
    ));
    let doc = replace("two", "", Some("l")).expect("made");
    assert!(text(&doc).contains("- one\n- <p></p>\n"));
    assert_eq!(
        replace("quoted", "x", Some("l")),
        Err(Refusal::NoText("quoted".into()))
    );
}

#[test]
fn a_block_is_deleted_and_moved_with_the_list_it_empties() {
    let delete = |id: &str| Edit::Delete { block: id.into() };
    let doc = edited(vec![delete("i1"), delete("i2")]).expect("made");
    assert_eq!(ids(&doc), ["h1", "p1", "h2", "p2", "h3", "q", "c"]);
    let shift = |id: &str, place: Place| Edit::Move {
        block: id.into(),
        place,
    };
    let doc = edited(vec![shift("h2", Place::Into("q".into()))]).expect("made");
    assert!(ids(&doc).ends_with(&["h3", "q", "c", "h2"].map(str::to_owned)));
    // An item takes a list with it, and leaves none with nothing in it.
    let doc = edited(vec![
        shift("i1", Place::End),
        shift("i2", Place::After("i1".into())),
    ])
    .expect("made");
    assert!(text(&doc).ends_with("> quoted\n\n- one\n- two\n"));
    assert!(!ids(&doc).contains(&"l".to_owned()));
    let doc = edited(vec![shift("p1", Place::After("i1".into()))]).expect("made");
    assert!(text(&doc).contains("- one\n- Ship **it** on Friday.\n- two\n"));
    assert_eq!(
        edited(vec![shift("q", Place::After("c".into()))]),
        Err(Refusal::IntoItself("q".into()))
    );
}

#[test]
fn a_comment_marks_the_words_it_quotes() {
    let spec = spec();
    let point = |block: &str, offset: usize| Point {
        block: block.into(),
        offset,
    };
    let mut doc = markdown::parse(PAGE, &spec);
    let before = doc.clone();
    let (from, to) = (point("p1", 5), point("p1", 10));
    assert_eq!(
        doc.annotate("t1", &from, &to, "it off"),
        Err(Refusal::QuoteChanged)
    );
    doc.annotate("t1", &from, &to, "it on").expect("marked");
    assert!(text(&doc).contains("Ship <comment thread=\"t1\">**it** on</comment> Friday."));
    // Over two blocks, a line each.
    doc.annotate("t2", &point("p2", 5), &point("a", 2), "yet.\non")
        .expect("marked");
    assert!(text(&doc).contains("- <comment thread=\"t2\">on</comment>e\n"));
    assert_eq!(check(&doc.to_json(), &spec), []);
    assert!(doc.remove_annotation("t1") && doc.remove_annotation("t2"));
    assert!(!doc.remove_annotation("t2"));
    assert_eq!(doc, before);
    // An emoji, a line break and a mention count one each, and the quote has
    // the break as a new line and nothing for the mention.
    let mention = json!({ "type": "mention", "attrs": { "table": "Page", "key": "k" } });
    let inline = json!({ "type": "doc", "content": [
        { "type": "paragraph", "attrs": { "id": "p" }, "content": [
            { "type": "text", "text": "🚀" }, mention, { "type": "hardBreak" },
            { "type": "text", "text": "éa" }
        ] },
        { "type": "paragraph", "attrs": { "id": "none" } },
        { "type": "horizontalRule", "attrs": { "id": "r" } },
        { "type": "callout", "attrs": { "id": "c" }, "content": [
            { "type": "paragraph", "content": [{ "type": "text", "text": "stray" }] },
            { "type": "paragraph", "attrs": { "id": "q" }, "content": [{ "type": "text", "text": "end" }] }
        ] }
    ] });
    let whole = Doc::of_json(&inline, &spec);
    let mut doc = whole.clone();
    doc.annotate("t", &point("p", 1), &point("p", 4), "\né")
        .expect("marked");
    assert!(text(&doc).starts_with(
        "🚀<comment thread=\"t\"><mention table=\"Page\" key=\"k\" />\\\né</comment>a\n"
    ));
    for (from, to) in [(4, 1), (5, 9), (2, 2)] {
        let found = doc.annotate("t", &point("p", from), &point("p", to), "");
        assert_eq!(found, Err(Refusal::QuoteChanged));
    }
    // A mention alone has no words to quote.
    let mut doc = whole.clone();
    doc.annotate("t", &point("p", 1), &point("p", 2), "")
        .expect("marked");
    // Every text block between the ends has its line, an empty one too; a
    // rule has none. The text a callout holds itself goes by its id.
    let mut doc = whole.clone();
    doc.annotate("t", &point("p", 4), &point("q", 2), "a\n\nstray\nen")
        .expect("marked");
    let mut doc = whole;
    doc.annotate("t", &point("c", 2), &point("c", 5), "ray")
        .expect("marked");
    assert!(text(&doc).contains("st<comment thread=\"t\">ray</comment>"));
}
