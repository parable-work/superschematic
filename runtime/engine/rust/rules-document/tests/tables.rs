//! Tables in a draft that several people edit at once (#1348): each replica
//! reads the same table, what is read is one, no word typed is lost but with
//! what somebody deleted, and a write touches what differs and no more.

mod support;

use std::collections::HashSet;
use std::time::Instant;

use loro::{ExportMode, LoroDoc, LoroText, LoroTree, TreeID, TreeParentId};
use serde_json::json;
use superschematic_rules_document::model::push_text;
use superschematic_rules_document::{check, markdown, tree, Block, Body, Doc, Marks, Spec};
use support::{draft, spec, Rng};

fn read(doc: &LoroDoc, spec: &Spec) -> Doc {
    tree::read(&doc.get_tree("body"), spec)
}

fn write(doc: &LoroDoc, page: &Doc, spec: &Spec) {
    tree::write(&doc.get_tree("body"), page, spec).expect("the write runs");
    doc.commit();
}

fn cell(words: &str) -> Block {
    let mut runs = Vec::new();
    push_text(&mut runs, words, &Marks::new());
    Block::new("tableCell", Body::Text(runs))
}

fn row(words: &[&str]) -> Block {
    let cells = words.iter().map(|words| cell(words)).collect();
    Block::new("tableRow", Body::Blocks(cells))
}

fn column() -> Block {
    Block::new("tableColumn", Body::Nothing)
}

fn table(rows: &[&[&str]]) -> Block {
    let mut parts: Vec<Block> = rows[0].iter().map(|_| column()).collect();
    parts.extend(rows.iter().map(|words| row(words)));
    Block::new("table", Body::Blocks(parts))
}

fn held(block: &mut Block) -> &mut Vec<Block> {
    match &mut block.body {
        Body::Blocks(blocks) => blocks,
        other => panic!("it holds no blocks: {other:?}"),
    }
}

fn wide(table: &Block) -> usize {
    let columns = table.children().iter();
    columns.filter(|part| part.kind == "tableColumn").count()
}

fn words(block: &Block) -> String {
    let mut out = String::new();
    block.walk(&mut |block| {
        for run in block.runs() {
            out.push_str(match &run.piece {
                superschematic_rules_document::Piece::Text(text) => text,
                superschematic_rules_document::Piece::Atom { .. } => "\n",
            });
        }
        out.push('\n');
    });
    out
}

fn all_words(page: &Doc) -> String {
    page.blocks.iter().map(words).collect()
}

fn node(block: &Block) -> TreeID {
    let id = block.id.as_deref().expect("it has an id");
    TreeID::try_from(id).expect("a node's id")
}

fn text_of(tree: &LoroTree, id: TreeID) -> LoroText {
    let data = tree.get_meta(id).expect("the node's data");
    match data.get("text") {
        Some(loro::ValueOrContainer::Container(loro::Container::Text(text))) => text,
        _ => panic!("every node has its text"),
    }
}

/// How a page's lines stand, for a failure's message.
fn outline(page: &Doc) -> String {
    serde_json::to_string_pretty(&page.to_json()).expect("JSON")
}

/// What a person did to a table's row, column or whole, and had seen in it:
/// words that may be gone with it.
#[derive(Default)]
struct Deleted(HashSet<String>);

impl Deleted {
    fn seen(&mut self, block: &Block) {
        let words = words(block);
        self.0.extend(words.split_whitespace().map(str::to_owned));
    }
}

/// One edit of a page by a person who sees it, `word` what they type.
fn edit(rng: &mut Rng, page: &mut Doc, word: &str, typed: &mut Vec<String>, gone: &mut Deleted) {
    let tables: Vec<usize> = (0..page.blocks.len())
        .filter(|at| page.blocks[*at].kind == "table")
        .collect();
    if tables.is_empty() || rng.one_in(25) {
        let at = rng.below(page.blocks.len() + 1);
        page.blocks.insert(at, table(&[&[word, ""], &["", ""]]));
        typed.push(word.to_owned());
        return;
    }
    let chosen = tables[rng.below(tables.len())];
    if rng.one_in(30) {
        gone.seen(&page.blocks[chosen]);
        page.blocks.remove(chosen);
        return;
    }
    let block = &mut page.blocks[chosen];
    let wide = wide(block);
    let parts = held(block);
    let rows = parts.len() - wide;
    if rows == 0 {
        *parts = held(&mut table(&[&[word, ""]])).clone();
        typed.push(word.to_owned());
        return;
    }
    let mut row_at = wide + rng.below(rows);
    let mut column_at = rng.below(wide);
    // Two people type in the same cell that nobody has made yet more often
    // than chance has it.
    let missing = |(at, row): (usize, &Block)| {
        let cell = row.children().iter().position(|cell| cell.id.is_none());
        cell.map(|cell| (at, cell))
    };
    let missing = parts.iter().enumerate().find_map(missing);
    let act = match missing.filter(|_| rng.one_in(2)) {
        Some(at) => {
            (row_at, column_at) = at;
            11
        }
        None => rng.below(12),
    };
    match act {
        // A row, with words in one cell or none.
        0 | 1 => {
            let mut new = row(&vec![""; wide]);
            if rng.one_in(2) {
                held(&mut new)[column_at] = cell(word);
                typed.push(word.to_owned());
            }
            let at = wide + rng.below(rows + 1);
            parts.insert(at, new);
        }
        2 | 3 => {
            let at = rng.below(wide + 1);
            for (row, part) in parts[wide..].iter_mut().enumerate() {
                let words = if row + wide == row_at { word } else { "" };
                held(part).insert(at, cell(words));
            }
            typed.push(word.to_owned());
            parts.insert(at, column());
        }
        4 if rows > 1 => {
            gone.seen(&parts[row_at]);
            parts.remove(row_at);
        }
        5 if wide > 1 => {
            for part in &mut parts[wide..] {
                gone.seen(&held(part).remove(column_at));
            }
            parts.remove(column_at);
        }
        6 => {
            let moved = parts.remove(row_at);
            parts.insert(wide + rng.below(rows), moved);
        }
        7 => {
            let to = rng.below(wide);
            let moved = parts.remove(column_at);
            parts.insert(to, moved);
            for part in &mut parts[wide..] {
                let moved = held(part).remove(column_at);
                held(part).insert(to, moved);
            }
        }
        _ => {
            let Body::Text(runs) = &mut held(&mut parts[row_at])[column_at].body else {
                panic!("a cell holds text");
            };
            push_text(runs, &format!(" {word} "), &Marks::new());
            typed.push(word.to_owned());
        }
    }
}

#[test]
fn several_people_edit_tables_at_once() {
    let spec = spec();
    for seed in 1..150_u64 {
        let mut rng = Rng(seed);
        let count = 2 + rng.below(3);
        let people: Vec<LoroDoc> = (0..count)
            .map(|at| draft(seed * 10 + at as u64 + 1))
            .collect();
        let start = Doc {
            blocks: vec![table(&[&["start", ""], &["", "end"]])],
        };
        write(&people[0], &start, &spec);
        let first = people[0].export(ExportMode::Snapshot).expect("a snapshot");
        for doc in &people[1..] {
            doc.import(&first).expect("it loads");
        }
        let mut typed = vec!["start".to_owned(), "end".to_owned()];
        let mut gone = Deleted::default();
        let mut pages = vec![Vec::new(); count];
        for step in 0..30 {
            let at = rng.below(count);
            let doc = &people[at];
            if rng.one_in(3) {
                // One receives what another has, which writes nothing.
                let other = &people[rng.below(count)];
                let since = doc.oplog_vv();
                let news = other.export(ExportMode::updates(&since)).expect("updates");
                doc.import(&news).expect("it loads");
            } else {
                let mut page = read(doc, &spec);
                pages[at].push(page.clone());
                if rng.one_in(12) {
                    // An undo: the page as it was, what left it by its id.
                    page.blocks.iter().for_each(|block| gone.seen(block));
                    page = rng.pick(&pages[at]).clone();
                } else {
                    let word = format!("w{step}");
                    edit(&mut rng, &mut page, &word, &mut typed, &mut gone);
                }

                write(doc, &page, &spec);
                let now = read(doc, &spec);
                assert!(
                    now.same(&page, &spec),
                    "seed {seed} step {step}\nwant {}\ngot {}",
                    outline(&page),
                    outline(&now)
                );
            }
            let now = read(doc, &spec);
            assert_eq!(check(&now.to_json(), &spec), [], "seed {seed} step {step}");
            // Written back as it was read, it is no edit: whatever cells are
            // missing or doubled.
            let before = doc.oplog_vv();
            write(doc, &now, &spec);
            assert_eq!(doc.oplog_vv(), before, "seed {seed} step {step}");
        }
        for doc in &people {
            for other in &people {
                let since = doc.oplog_vv();
                let news = other.export(ExportMode::updates(&since)).expect("updates");
                doc.import(&news).expect("it loads");
            }
        }
        let shown = read(&people[0], &spec);
        for doc in &people[1..] {
            assert_eq!(read(doc, &spec), shown, "seed {seed}");
        }
        assert_eq!(check(&shown.to_json(), &spec), [], "seed {seed}");
        let words: HashSet<String> = all_words(&shown)
            .split_whitespace()
            .map(str::to_owned)
            .collect();
        for word in typed.iter().filter(|word| !gone.0.contains(*word)) {
            assert!(
                words.contains(word),
                "seed {seed}: {word} is lost\n{}",
                outline(&shown)
            );
        }
        // A cut of the history changes nothing that is shown, and has an end.
        let doc = &people[0];
        let body = doc.get_tree("body");
        let purge = || {
            let long = tree::gone(&body);
            let purged = tree::purge(&body, &long, 10_000).expect("the purge runs");
            doc.commit();
            purged
        };
        let left: Vec<usize> = (0..4).map(|_| purge()).collect();
        assert_eq!(left[3], 0, "seed {seed}");
        assert_eq!(read(doc, &spec), shown, "seed {seed}: a purge showed");
    }
}

// written is how many operations a write takes.
fn written(doc: &LoroDoc, page: &Doc, spec: &Spec) -> usize {
    let before = doc.len_ops();
    write(doc, page, spec);
    assert!(read(doc, spec).same(page, spec), "{}", outline(page));
    doc.len_ops() - before
}

fn one_table(rows: &[&[&str]], spec: &Spec) -> (LoroDoc, Doc) {
    let doc = draft(1);
    let blocks = vec![table(rows)];
    write(&doc, &Doc { blocks }, spec);
    let page = read(&doc, spec);
    (doc, page)
}

#[test]
fn an_edit_of_a_table_touches_what_it_changes() {
    let spec = spec();
    let (doc, mut page) = one_table(&[&["a", "b", "c"], &["d", "e", "f"], &["", "", ""]], &spec);
    let parts = held(&mut page.blocks[0]);
    held(&mut parts[4])[1] = Block {
        id: held(&mut parts[4])[1].id.clone(),
        ..cell("e!!")
    };
    assert_eq!(
        written(&doc, &page, &spec),
        2,
        "two letters typed in a cell"
    );

    let parts = held(&mut page.blocks[0]);
    let row = parts.remove(3);
    parts.push(row);
    assert_eq!(written(&doc, &page, &spec), 1, "a row that moves");

    let parts = held(&mut page.blocks[0]);
    let first = parts.remove(0);
    parts.insert(2, first);
    for row in &mut parts[3..] {
        let first = held(row).remove(0);
        held(row).push(first);
    }
    assert_eq!(written(&doc, &page, &spec), 1, "a column that moves");

    let parts = held(&mut page.blocks[0]);
    parts[1].attrs.insert("align".into(), json!("right"));
    assert_eq!(written(&doc, &page, &spec), 1, "a column's alignment");

    // A column takes a node, its type and its text, and so does each of its
    // three cells, which names it too.
    let parts = held(&mut page.blocks[0]);
    parts.insert(1, column());
    for row in &mut parts[4..] {
        held(row).insert(1, cell(""));
    }
    assert_eq!(written(&doc, &page, &spec), 3 + 3 * 4, "a new column");

    // Its cells are emptied, of five letters, and each marked as it is.
    page = read(&doc, &spec);
    let parts = held(&mut page.blocks[0]);
    let gone = parts.remove(4);
    let cells = gone.children().iter();
    let full = cells.filter(|cell| !cell.runs().is_empty()).count();
    assert_eq!(full, 3);
    assert_eq!(written(&doc, &page, &spec), 1 + 4 + 5, "a row deleted");
}

#[test]
fn a_cell_with_the_id_of_the_paragraph_below_takes_nothing_from_it() {
    let spec = spec();
    let doc = draft(1);
    let below = Block::new("paragraph", cell("below").body);
    let blocks = vec![table(&[&["a", "b"]]), below];
    write(&doc, &Doc { blocks }, &spec);
    let mut page = read(&doc, &spec);
    let id = page.blocks[1].id.clone();
    held(&mut held(&mut page.blocks[0])[2])[0].id = id.clone();
    write(&doc, &page, &spec);
    let after = read(&doc, &spec);
    assert_eq!(all_words(&after), all_words(&page));
    assert_eq!(after.blocks[1].id, id);
}

#[test]
fn a_cell_with_the_id_of_what_an_item_a_reader_made_holds_takes_nothing_from_it() {
    let spec = spec();
    let doc = draft(1);
    let paragraph = |words: &str| Block::new("paragraph", cell(words).body);
    let first = Block::new("listItem", Body::Blocks(vec![table(&[&["a", "b"]])]));
    let other = Block::new("listItem", Body::Blocks(vec![paragraph("other")]));
    let list = Block::new("bulletList", Body::Blocks(vec![first, other]));
    let blocks = vec![list, paragraph("below")];
    write(&doc, &Doc { blocks }, &spec);
    // Somebody's edit leaves the paragraph in the list, and in no item.
    let page = read(&doc, &spec);
    let list = node(&page.blocks[0]);
    let below = node(&page.blocks[1]);
    let tree = doc.get_tree("body");
    tree.mov(below, TreeParentId::Node(list)).expect("it moves");
    doc.commit();
    let mut page = read(&doc, &spec);
    let items = held(&mut page.blocks[0]);
    assert_eq!((items[2].id.as_ref(), items[2].children().len()), (None, 1));
    let id = items[2].children()[0].id.clone();
    held(&mut held(&mut held(&mut items[0])[0])[2])[0].id = id.clone();
    write(&doc, &page, &spec);
    let after = read(&doc, &spec);
    assert_eq!(all_words(&after), all_words(&page));
    assert_eq!(after.blocks[0].children()[2].children()[0].id, id);
}

#[test]
fn a_cell_with_the_id_of_a_column_says_what_it_does_whatever_the_column_said() {
    let spec = spec();
    for says in ["", "typed", "typed on", "other"] {
        let (doc, page) = one_table(&[&["a", "b"]], &spec);
        let column = node(&page.blocks[0].children()[0]);
        let typed = text_of(&doc.get_tree("body"), column);
        typed.insert(0, "typed").expect("typed");
        doc.commit();
        let mut page = read(&doc, &spec);
        assert_eq!(all_words(&page), "\n\n\n\na\nb\ntyped\n");
        let parts = held(&mut page.blocks[0]);
        let id = parts[0].id.take();
        held(&mut parts[2])[1] = Block { id, ..cell(says) };
        write(&doc, &page, &spec);
        let after = read(&doc, &spec);
        assert!(after.same(&page, &spec), "{says}: {}", outline(&after));
    }
}

#[test]
fn what_a_table_or_a_row_says_itself_is_there_once_when_the_table_becomes_another_block() {
    let spec = spec();
    for (kind, says) in [
        ("callout", 0),
        ("columns", 0),
        ("callout", 1),
        ("columns", 1),
    ] {
        let (doc, page) = one_table(&[&["a"]], &spec);
        let tree = doc.get_tree("body");
        let table = &page.blocks[0];
        let parts = table.children();
        // One that was a paragraph holds its text yet, and with no column the
        // table shows nothing.
        let typed = text_of(&tree, node([table, &parts[1]][says]));
        typed.insert(0, "typed").expect("typed");
        tree.delete(node(&parts[0])).expect("deleted");
        doc.commit();
        let mut page = read(&doc, &spec);
        assert!(page.blocks[0].children().is_empty());
        assert!(all_words(&page).contains("typed"));
        page.blocks[0].kind = kind.into();
        page.blocks[0].attrs.clear();
        write(&doc, &page, &spec);
        let after = read(&doc, &spec);
        assert!(after.same(&page, &spec), "{}", outline(&after));
    }
}

#[test]
fn a_cell_nobody_made_is_made_when_somebody_types_in_it() {
    let spec = spec();
    let (ann, page) = one_table(&[&["a"], &["b"]], &spec);
    let bob = draft(2);
    let all = ann.export(ExportMode::Snapshot).expect("a snapshot");
    bob.import(&all).expect("it loads");
    // One adds a column while the other adds a row.
    let mut wider = page.clone();
    let parts = held(&mut wider.blocks[0]);
    parts.insert(1, column());
    parts[2..]
        .iter_mut()
        .for_each(|row| held(row).push(cell("")));
    write(&ann, &wider, &spec);
    let mut longer = page;
    held(&mut longer.blocks[0]).push(row(&["c"]));
    write(&bob, &longer, &spec);
    let news = |from: &LoroDoc, to: &LoroDoc| {
        let since = to.oplog_vv();
        let news = from.export(ExportMode::updates(&since)).expect("updates");
        to.import(&news).expect("it loads");
    };
    news(&ann, &bob);
    news(&bob, &ann);
    let mut page = read(&ann, &spec);
    assert_eq!(page.blocks[0].children()[4].children()[1].id, None);
    // Another edit does not make it.
    held(&mut held(&mut page.blocks[0])[4])[0].body = cell("cc").body;
    assert_eq!(written(&ann, &page, &spec), 1);
    news(&ann, &bob);
    // Both type in it at once, and it holds what both typed.
    for (doc, words) in [(&ann, "one"), (&bob, "two")] {
        let mut page = read(doc, &spec);
        held(&mut held(&mut page.blocks[0])[4])[1].body = cell(words).body;
        assert_eq!(written(doc, &page, &spec), 4 + 3);
    }
    news(&ann, &bob);
    news(&bob, &ann);
    let page = read(&ann, &spec);
    assert_eq!(read(&bob, &spec), page);
    let both = &page.blocks[0].children()[4].children()[1];
    assert_eq!(words(both), "one\ntwo\n");
    // Typing on makes one cell of the two.
    let mut next = page.clone();
    held(&mut held(&mut next.blocks[0])[4])[1].body = cell("one, two").body;
    write(&bob, &next, &spec);
    let page = read(&bob, &spec);
    assert!(page.same(&next, &spec));
    held(&mut held(&mut next.blocks[0])[4])[1].body = cell("").body;
    write(&bob, &next, &spec);
    assert!(read(&bob, &spec).same(&next, &spec));
}

#[test]
fn a_column_past_the_last_a_table_shows_does_not_take_the_place_of_one_that_goes() {
    let spec = spec();
    let (ann, page) = one_table(&[&["a"; 62]], &spec);
    let bob = draft(2);
    let all = ann.export(ExportMode::Snapshot).expect("a snapshot");
    bob.import(&all).expect("it loads");
    // Two people fill the table at once, and it has four columns too many.
    for (doc, words) in [(&ann, "ann"), (&bob, "bob")] {
        let mut page = page.clone();
        let parts = held(&mut page.blocks[0]);
        for _ in 0..2 {
            parts.insert(62, column());
        }
        held(&mut parts[64]).extend([cell(words), cell(words)]);
        write(doc, &page, &spec);
    }
    let news = bob.export(ExportMode::all_updates()).expect("updates");
    ann.import(&news).expect("it loads");
    let mut page = read(&ann, &spec);
    assert_eq!((wide(&page.blocks[0]), page.blocks.len()), (64, 3));

    let parts = held(&mut page.blocks[0]);
    parts.remove(0);
    held(&mut parts[63]).remove(0);
    write(&ann, &page, &spec);
    let after = read(&ann, &spec);
    assert!(after.same(&page, &spec), "{}", outline(&after));
    // What was typed in the two too many stays below the table.
    assert_eq!((wide(&after.blocks[0]), after.blocks.len()), (63, 3));

    // A table that shows nothing, for it has no row, hides them all.
    let tree = ann.get_tree("body");
    let id = node(&after.blocks[0]);
    for _ in 0..70 {
        let column = tree.create(TreeParentId::Node(id)).expect("a node");
        let data = tree.get_meta(column).expect("its data");
        data.insert("type", "tableColumn").expect("set");
    }
    let row = node(&after.blocks[0].children()[63]);
    tree.delete(row).expect("deleted");
    ann.commit();
    let mut page = read(&ann, &spec);
    assert!(page.blocks[0].children().is_empty());
    page.blocks[0].body = table(&[&["b"]]).body;
    write(&ann, &page, &spec);
    assert!(read(&ann, &spec).same(&page, &spec));
}

#[test]
fn a_row_that_stays_for_its_words_outlives_them() {
    let spec = spec();
    let (doc, page) = one_table(&[&["a", "b"], &["c", ""]], &spec);
    let mut without = page.clone();
    let row = held(&mut without.blocks[0]).remove(3);
    write(&doc, &without, &spec);
    // Somebody typed in the row meanwhile.
    let tree = doc.get_tree("body");
    let typed = text_of(&tree, node(&row.children()[1]));
    typed.insert(0, "typed").expect("typed");
    doc.commit();
    let mut page = read(&doc, &spec);
    let row = page.blocks[0].children()[3].clone();
    assert_eq!(words(&row), "\n\ntyped\n");
    // Its column's other cells are written without a word on the row.
    held(&mut held(&mut page.blocks[0])[2])[1].body = cell("bb").body;
    assert_eq!(written(&doc, &page, &spec), 1);
    let left = |id| tree.get_meta(id).expect("its data").get("gone").is_some();
    assert!(left(node(&row)));
    // Somebody empties its cell, and it does not go: they did not delete it.
    held(&mut held(&mut page.blocks[0])[3])[1].body = cell("").body;
    write(&doc, &page, &spec);
    assert!(read(&doc, &spec).same(&page, &spec));
    assert!(!left(node(&row)));
}

/// A row costs a draft some forty bytes and shows a cell for each of its
/// table's columns, which is why a table shows no more than 64 of them.
// names is the id of each part of a page's one table, in order.
fn names(page: &Doc) -> Vec<Option<String>> {
    let mut names = Vec::new();
    page.walk(&mut |block| names.push(block.id.clone()));
    names
}

fn lines_of(page: &Doc) -> String {
    let mut page = page.clone();
    let spec = spec();
    page.blocks[0].id = None;
    markdown::render(&page, true, &spec)
}

fn nameless(block: &mut Block) {
    block.id = None;
    if let Body::Blocks(children) = &mut block.body {
        children.iter_mut().for_each(nameless);
    }
}

#[test]
fn a_table_written_without_ids_moves_no_cell_others_type_in() {
    let spec = spec();
    let (doc, page) = one_table(&[&["a", "b"], &["1", "2"], &["1", "2"]], &spec);
    let other = draft(2);
    other
        .import(&doc.export(ExportMode::Snapshot).expect("a snapshot"))
        .expect("it reads");

    // One person types in the last cell and in one of the first column, and
    // adds a row, while an agent writes the lines it read with a column and
    // a row more.
    let mut typed = page.clone();
    let parts = held(&mut typed.blocks[0]);
    let id = held(&mut parts[4])[1].id.clone();
    held(&mut parts[4])[1] = Block { id, ..cell("2nd") };
    let id = held(&mut parts[3])[0].id.clone();
    held(&mut parts[3])[0] = Block { id, ..cell("1st") };
    parts.push(row(&["x", "y"]));
    write(&other, &typed, &spec);

    let text = "| a | new | b |\n|-|-|-|\n| 1 | p | 2 |\n| 0 | 0 | 0 |\n| 1 | q | 2 |\n";
    let mut wanted = markdown::parse(text, &spec);
    wanted.blocks[0].attrs.clear();
    wanted.adopt(&page, &spec);
    write(&doc, &wanted, &spec);

    doc.import(&other.export(ExportMode::all_updates()).expect("updates"))
        .expect("they read");
    other
        .import(&doc.export(ExportMode::all_updates()).expect("updates"))
        .expect("they read");
    let read_by = |doc| markdown::render(&read(doc, &spec), false, &spec);
    assert_eq!(read_by(&doc), read_by(&other));
    let rows: Vec<String> = read_by(&doc)
        .lines()
        .filter(|line| line.starts_with('|') && !line.contains("---"))
        .map(str::to_owned)
        .collect();
    assert_eq!(
        rows,
        [
            "| a | new | b |",
            "| 1st | p | 2 |",
            "| 0 | 0 | 0 |",
            "| 1 | q | 2nd |",
            "| x |  | y |"
        ]
    );
}

#[test]
fn a_table_written_without_ids_is_the_one_it_was() {
    let spec = spec();
    for seed in 1..500 {
        let mut rng = Rng(seed);
        let (tall, across) = (2 + rng.below(4), 1 + rng.below(4));
        let mut next = 0;
        let mut word = || {
            next += 1;
            format!("w{next}")
        };
        let lines: Vec<Vec<String>> = (0..tall)
            .map(|_| (0..across).map(|_| word()).collect())
            .collect();
        let lines: Vec<Vec<&str>> = lines
            .iter()
            .map(|line| line.iter().map(String::as_str).collect())
            .collect();
        let lines: Vec<&[&str]> = lines.iter().map(Vec::as_slice).collect();
        let (_, page) = one_table(&lines, &spec);

        // Columns come and go, and rows below the first, or cells of theirs
        // say something else.
        let mut wanted = page.clone();
        let parts = held(&mut wanted.blocks[0]);
        for _ in 0..rng.below(3) {
            let columns = parts.iter().filter(|part| part.kind == "tableColumn");
            let count = columns.clone().count();
            // One stays, for without any there is nothing to tell rows by.
            let kept = columns.filter(|part| part.id.is_some()).count();
            let add = kept == 1 || rng.one_in(2);
            let at = rng.below(count + usize::from(add));
            if add {
                parts.insert(at, column());
            } else {
                parts.remove(at);
            }
            let rows = if add { count + 1 } else { count - 1 };
            for row in &mut parts[rows..] {
                if add {
                    held(row).insert(at, cell(&word()));
                } else {
                    held(row).remove(at);
                }
            }
        }
        let first = parts
            .iter()
            .filter(|part| part.kind == "tableColumn")
            .count()
            + 1;
        let across = first - 1;
        if rng.one_in(2) {
            for _ in 0..rng.below(3) {
                let at = first + rng.below(parts.len() - first + 1);
                if at < parts.len() && rng.one_in(2) {
                    parts.remove(at);
                } else {
                    let words: Vec<String> = (0..across).map(|_| word()).collect();
                    let words: Vec<&str> = words.iter().map(String::as_str).collect();
                    parts.insert(at, row(&words));
                }
            }
        } else {
            for part in &mut parts[first..] {
                let at = rng.below(across);
                let changed = &mut held(part)[at];
                *changed = Block {
                    id: changed.id.clone(),
                    ..cell(&word())
                };
            }
        }

        let mut bare = wanted.clone();
        bare.blocks.iter_mut().for_each(nameless);
        bare.adopt(&page, &spec);
        // What is new has taken the id of what went, or none: neither is
        // another's.
        let (got, want) = (names(&bare), names(&wanted));
        for (got, want) in got.iter().zip(&want) {
            if want.is_some() {
                let (had, wanted) = (lines_of(&page), lines_of(&wanted));
                assert_eq!(got, want, "seed {seed}:\n{had}\n{wanted}");
            }
        }
        let known: HashSet<&String> = got.iter().flatten().collect();
        assert_eq!(known.len(), got.iter().flatten().count(), "seed {seed}");
    }
}

#[test]
fn many_rows_of_one_cell_under_many_columns_read_in_time() {
    const ROWS: usize = 10_000;
    let spec = spec();
    let doc = draft(1);
    let tree = doc.get_tree("body");
    tree.enable_fractional_index(0);
    let start = |parent: TreeParentId, kind: &str| {
        let id = tree.create(parent).expect("a node");
        let data = tree.get_meta(id).expect("its data");
        data.insert("type", kind).expect("set");
        id
    };
    let table = start(TreeParentId::Root, "table");
    for _ in 0..63 {
        start(TreeParentId::Node(table), "tableColumn");
    }
    let column = start(TreeParentId::Node(table), "tableColumn").to_string();
    for _ in 0..ROWS {
        let row = start(TreeParentId::Node(table), "tableRow");
        let cell = start(TreeParentId::Node(row), "tableCell");
        let data = tree.get_meta(cell).expect("its data");
        data.insert("column", column.clone()).expect("set");
    }
    doc.commit();
    let from = Instant::now();
    let mut page = read(&doc, &spec);
    assert_eq!(page.blocks[0].children().len(), 64 + ROWS);
    page.blocks[0].attrs.insert("headerRow".into(), json!(true));
    assert_eq!(written(&doc, &page, &spec), 1);
    assert!(from.elapsed().as_secs() < 60, "{:?}", from.elapsed());
}
