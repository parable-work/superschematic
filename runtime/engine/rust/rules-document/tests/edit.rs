//! The edits an operation makes (#1348): each by a block's id, a heading or
//! words, on a document that keeps the ids of what stays.

mod support;

use serde_json::json;
use superschematic_rules_document::edit::{Edit, Place, Point, Refusal};
use superschematic_rules_document::{check, markdown, Block, Body, Doc, Spec};
use support::{spec, Rng};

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

const TABLE: &str = "\
<!-- id: p -->
over

<!-- id: t -->
<table columns={[\"c1\",\"c2\"]} rows={[\"r1\",\"r2\",\"r3\"]}>
| a | b |
| --- | ---: |
| 1 | 2 |
| 3 | 4 |
</table>

<!-- id: u -->
<table columns={[\"d1\",\"d2\"]} rows={[\"s1\"]}>
| x | y |
| --- | --- |
</table>
";

// on_table makes edits to the page of two tables, whose cells are named by
// their row and their column, and answers its lines and the ids of its parts.
fn on_table(edits: Vec<Edit>) -> Result<(String, String), Refusal> {
    let spec = spec();
    let mut doc = markdown::parse(TABLE, &spec);
    for table in &mut doc.blocks[1..] {
        let Body::Blocks(parts) = &mut table.body else {
            panic!("a table has parts");
        };
        let ids: Vec<String> = parts.iter().filter_map(|part| part.id.clone()).collect();
        for part in parts {
            let row = part.id.clone().expect("each part has an id");
            if let Body::Blocks(cells) = &mut part.body {
                for (cell, column) in cells.iter_mut().zip(&ids) {
                    cell.id = Some(format!("{row}{column}"));
                }
            }
        }
    }
    for edit in edits {
        doc.apply(edit, &spec)?;
    }
    assert_eq!(check(&doc.to_json(), &spec), []);
    let mut parts = Vec::new();
    doc.walk(&mut |block| {
        if !["p", "t", "u"].contains(&block.id.as_deref().unwrap_or_default()) {
            parts.push(block.id.clone().unwrap_or("-".into()));
        }
    });
    Ok((markdown::render(&doc, false, &spec), parts.join(" ")))
}

fn replace(block: &str, with: &str) -> Vec<Edit> {
    vec![Edit::Replace {
        block: block.into(),
        with: blocks(with, &spec()),
    }]
}

fn delete(block: &str) -> Vec<Edit> {
    vec![Edit::Delete {
        block: block.into(),
    }]
}

fn moved(block: &str, place: Place) -> Vec<Edit> {
    vec![Edit::Move {
        block: block.into(),
        place,
    }]
}

const OTHER: &str = "\n| x | y |\n| --- | --- |\n";
const PARTS: &str = "c1 c2 r1 r1c1 r1c2 r2 r2c1 r2c2 r3 r3c1 r3c2 d1 d2 s1 s1d1 s1d2";

#[test]
fn rows_and_columns_go_into_a_table() {
    let same = on_table(Vec::new()).expect("made");
    assert_eq!(same.1, PARTS);
    let rows = "| 5 | 6 |\n| - | - |\n| 7 |";
    let (text, parts) = on_table(insert(rows, Place::After("r2".into()))).expect("made");
    let want = "\
over

| a | b |
| --- | ---: |
| 1 | 2 |
| 5 | 6 |
| 7 |  |
| 3 | 4 |
";
    assert_eq!(text, format!("{want}{OTHER}"));
    let new = PARTS.replace("r2c2 ", "r2c2 - - - - - - ");
    assert_eq!(parts, new);
    let (text, _) = on_table(insert(rows, Place::Into("t".into()))).expect("made");
    assert!(text.contains("| 3 | 4 |\n| 5 | 6 |\n| 7 |  |\n"), "{text}");
    let (text, _) = on_table(insert("|0|\n|-|", Place::Before("r1".into()))).expect("made");
    assert!(
        text.contains("\n| 0 |  |\n| --- | ---: |\n| a | b |\n"),
        "{text}"
    );

    let columns = "| c | d |\n|:-:|---|\n| 5 | 6 |";
    let (text, parts) = on_table(insert(columns, Place::Before("c2".into()))).expect("made");
    let want = "\
over

| a | c | d | b |
| --- | :---: | --- | ---: |
| 1 | 5 | 6 | 2 |
| 3 |  |  | 4 |
";
    assert_eq!(text, format!("{want}{OTHER}"));
    let new = "c1 - - c2 r1 r1c1 - - r1c2 r2 r2c1 - - r2c2 r3 r3c1 - - r3c2 d1 d2 s1 s1d1 s1d2";
    assert_eq!(parts, new);
}

#[test]
fn rows_columns_and_cells_are_replaced_and_deleted() {
    let (text, parts) = on_table(replace("r2", "| 8 | 9 |\n|-|-|\n| 10 |")).expect("made");
    assert!(text.contains("| 8 | 9 |\n| 10 |  |\n| 3 | 4 |\n"), "{text}");
    // What stands for the row that was is it.
    assert_eq!(parts, PARTS.replace("r3 ", "- - - r3 "));
    let (text, parts) = on_table(replace("c1", "| z |\n|:-|\n| 0 |")).expect("made");
    let want = "| z | b |\n| :--- | ---: |\n| 0 | 2 |\n|  | 4 |\n";
    assert!(text.contains(want), "{text}");
    assert_eq!(parts, PARTS);

    for none in [replace("r2", ""), delete("r2")] {
        let (text, parts) = on_table(none).expect("made");
        assert!(text.contains("| ---: |\n| 3 | 4 |\n"), "{text}");
        assert_eq!(parts, PARTS.replace("r2 r2c1 r2c2 ", ""));
    }
    let (text, parts) = on_table(delete("c1")).expect("made");
    assert!(text.contains("| b |\n| ---: |\n| 2 |\n| 4 |\n\n"), "{text}");
    assert_eq!(parts, "c2 r1 r1c2 r2 r2c2 r3 r3c2 d1 d2 s1 s1d1 s1d2");
    // The last row takes the table, and so does the last column.
    for all in [
        delete("s1"),
        [delete("d1"), delete("d2")].concat(),
        replace("s1", "<table></table>"),
    ] {
        let (text, _) = on_table(all).expect("made");
        assert!(text.ends_with("| 3 | 4 |\n"), "{text}");
    }

    let (text, parts) = on_table(replace("r2c1", "# x *y*\n\nz\n\n```\n1\n2\n```")).expect("made");
    assert!(text.contains("| x *y*<br>z<br>1<br>2 | 2 |\n"), "{text}");
    assert_eq!(parts, PARTS);
    for none in [replace("r2c1", ""), delete("r2c1")] {
        let (text, parts) = on_table(none).expect("made");
        assert!(text.contains("|  | 2 |\n"), "{text}");
        assert_eq!(parts, PARTS);
    }
    // Words in a cell, by the words, as anywhere.
    let words = Edit::ReplaceText {
        text: "3".into(),
        with: "x|y".into(),
        block: Some("t".into()),
    };
    let (text, _) = on_table(vec![words]).expect("made");
    assert!(text.contains("| x\\|y | 4 |\n"), "{text}");
}

#[test]
fn rows_and_columns_move() {
    let lines = |edits| on_table(edits).map(|(text, _)| text);
    let up = lines(moved("r3", Place::Before("r1".into()))).expect("made");
    assert!(
        up.contains("| 3 | 4 |\n| --- | ---: |\n| a | b |\n| 1 | 2 |\n"),
        "{up}"
    );
    let last = lines(moved("r1", Place::Into("t".into()))).expect("made");
    assert!(last.contains("| 3 | 4 |\n| a | b |\n"), "{last}");
    let down = lines(moved("r1", Place::After("r2".into()))).expect("made");
    assert!(
        down.contains("| 1 | 2 |\n| --- | ---: |\n| a | b |\n"),
        "{down}"
    );
    let (text, parts) = on_table(moved("c2", Place::Before("c1".into()))).expect("made");
    assert!(
        text.contains("| b | a |\n| ---: | --- |\n| 2 | 1 |\n| 4 | 3 |\n"),
        "{text}"
    );
    assert!(
        parts.starts_with("c2 c1 r1 r1c2 r1c1 r2 r2c2 r2c1 "),
        "{parts}"
    );
    // To another table that is as wide, which takes the one it empties along.
    let (text, parts) = on_table(moved("s1", Place::After("r1".into()))).expect("made");
    assert!(
        text.ends_with("| x | y |\n| 1 | 2 |\n| 3 | 4 |\n"),
        "{text}"
    );
    assert_eq!(
        parts,
        "c1 c2 r1 r1c1 r1c2 s1 s1d1 s1d2 r2 r2c1 r2c2 r3 r3c1 r3c2"
    );
}

#[test]
fn what_would_break_a_table_is_refused() {
    let refused = |edits: Vec<Edit>| match on_table(edits) {
        Err(Refusal::BreaksTable(words)) => words,
        other => panic!("not refused: {other:?}"),
    };
    let two = "| 1 | 2 |\n|-|-|";
    let three = "| 1 | 2 | 3 |\n|-|-|-|";
    let long = "| 1 |\n|-|\n| 2 |\n| 3 |\n| 4 |";
    let row = |place: Place| {
        let mut table = blocks(two, &spec());
        let rows = table.remove(0).children()[2..].to_vec();
        Edit::Insert {
            blocks: rows,
            place,
        }
    };
    for (edits, says) in [
        (
            insert("a", Place::After("r1".into())),
            "a paragraph is no row",
        ),
        (
            insert("a", Place::Into("t".into())),
            "a paragraph is no row",
        ),
        (insert("a", Place::Before("c1".into())), "beside a column"),
        (
            insert(two, Place::Before("r1c1".into())),
            "r1c1 is a tableCell",
        ),
        (insert(two, Place::Into("r1".into())), "r1 is a tableRow"),
        (insert(three, Place::Into("t".into())), "3 cells"),
        (insert(long, Place::After("c1".into())), "4 rows"),
        (replace("r1", three), "3 cells"),
        (replace("r1", "a"), "a paragraph is no row"),
        (replace("c1", long), "4 rows"),
        (replace("c1", "a"), "beside a column"),
        (replace("r1c1", "- a"), "holds text, and no bulletList"),
        (replace("r1c1", two), "holds text, and no table"),
        (vec![row(Place::End)], "tableRow stands in a table alone"),
        (vec![row(Place::Before("p".into()))], "tableRow stands"),
        (vec![row(Place::After("c1".into()))], "beside a column"),
        (
            moved("p", Place::After("r1".into())),
            "p is no part of a table",
        ),
        (
            moved("p", Place::Into("t".into())),
            "p is no part of a table",
        ),
        (moved("r1", Place::End), "tableRow stands in a table alone"),
        (moved("r1", Place::After("p".into())), "tableRow stands"),
        (moved("r1", Place::After("c1".into())), "tableRow stands"),
        (moved("c1", Place::After("r1".into())), "tableColumn stands"),
        (
            moved("c1", Place::After("d1".into())),
            "within its own table",
        ),
        (moved("r1c1", Place::After("r2".into())), "a cell stays"),
        (
            [delete("d1"), moved("s1", Place::Into("t".into()))].concat(),
            "a row of 1 cells",
        ),
    ] {
        let words = refused(edits);
        assert!(words.contains(says), "{words:?} says {says:?}");
    }
    // Rows of no cells are not filled past what a document holds.
    let row = Block::new("tableRow", Body::Blocks(Vec::new()));
    let many = Edit::Insert {
        blocks: vec![row; 10_001],
        place: Place::Into("t".into()),
    };
    assert!(refused(vec![many]).contains("20000 blocks"));
    assert_eq!(
        on_table(moved("r1", Place::After("r1".into()))),
        Err(Refusal::IntoItself("r1".into()))
    );
}

#[test]
fn columns_take_columns_as_a_list_takes_items() {
    let spec = spec();
    let page = "\
<!-- id: s -->
<columns>
<!-- id: a -->
<column width={30}>
<!-- id: a1 -->
one
</column>

<!-- id: b -->
<column>
<!-- id: b1 -->
two
</column>
</columns>

<!-- id: p -->
three
";
    let edited = |edits: Vec<Edit>| {
        let mut doc = markdown::parse(page, &spec);
        for edit in edits {
            doc.apply(edit, &spec).expect("made");
        }
        assert_eq!(check(&doc.to_json(), &spec), []);
        let mut kinds = Vec::new();
        doc.walk(&mut |block| {
            let id = block.id.as_deref().unwrap_or("-");
            kinds.push(format!("{} {id}", block.kind));
        });
        kinds.join(", ")
    };
    // Any block is a column of its own, a list whole.
    assert_eq!(
        edited(insert("x\n\n- y\n- z", Place::Before("b".into()))),
        "columns s, column a, paragraph a1, column -, paragraph -, column -, bulletList -, \
         listItem -, paragraph -, listItem -, paragraph -, column b, paragraph b1, paragraph p"
    );
    assert_eq!(
        edited(insert("<column>x</column>", Place::Into("s".into()))),
        "columns s, column a, paragraph a1, column b, paragraph b1, column -, paragraph -, \
         paragraph p"
    );
    // One that goes elsewhere is in columns there, and the last takes them.
    assert_eq!(
        edited([moved("a", Place::End), delete("b")].concat()),
        "paragraph p, columns -, column a, paragraph a1"
    );
    assert_eq!(
        edited(moved("p", Place::Into("s".into()))),
        "columns s, column a, paragraph a1, column b, paragraph b1, column -, paragraph p"
    );
    assert_eq!(
        edited(replace("b", "<column>x</column><column>y</column>")),
        "columns s, column a, paragraph a1, column b, paragraph b1, column -, paragraph -, \
         paragraph p"
    );
}

#[test]
fn any_edit_of_a_table_leaves_a_table() {
    let spec = spec();
    let mut made = 0;
    for seed in 1..3_000 {
        let mut rng = Rng(seed);
        let mut doc = Doc {
            blocks: vec![support::table(&mut rng), support::table(&mut rng)],
        };
        doc.blocks.push(support::block(&mut rng, 1));
        let mut next = 0;
        name(&mut doc.blocks, &mut next);
        for _ in 0..6 {
            let id = |rng: &mut Rng| rng.below(next + 1).to_string();
            let content = match rng.below(4) {
                0 => support::blocks(&mut rng, 1, 2),
                1 => vec![support::table(&mut rng)],
                2 => {
                    let wide = rng.below(4);
                    vec![support::row(&mut rng, wide)]
                }
                _ => Vec::new(),
            };
            let place = match rng.below(3) {
                0 => Place::Before(id(&mut rng)),
                1 => Place::After(id(&mut rng)),
                _ => Place::Into(id(&mut rng)),
            };
            let block = id(&mut rng);
            let edit = match rng.below(5) {
                0 => Edit::Insert {
                    blocks: content,
                    place,
                },
                1 => Edit::Replace {
                    block,
                    with: content,
                },
                2 => Edit::Delete { block },
                3 => Edit::Move { block, place },
                _ => Edit::SetDocument {
                    blocks: [content, doc.blocks.clone()].concat(),
                },
            };
            let mut edited = doc.clone();
            if edited.apply(edit.clone(), &spec).is_ok() {
                let problems = check(&edited.to_json(), &spec);
                assert_eq!(problems, [], "seed {seed}: {edit:?}");
                doc = edited;
                made += 1;
            }
        }
    }
    assert!(made > 3_000, "{made} edits were made");
}

fn name(blocks: &mut [Block], next: &mut usize) {
    for block in blocks {
        *next += 1;
        block.id = Some(next.to_string());
        if let Body::Blocks(children) = &mut block.body {
            name(children, next);
        }
    }
}
