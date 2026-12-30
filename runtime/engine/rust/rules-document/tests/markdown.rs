//! The text form (#1348): any document reads back from what it is written
//! as, Markdown means what CommonMark says it does, and no text is too odd to
//! read.

mod support;

use std::time::{Duration, Instant};

use serde_json::{json, Value};
use superschematic_rules_document::{check, markdown, Block, Doc, MarkKey, Piece};
use support::{spec, Rng};

fn read(text: &str) -> Value {
    let doc = markdown::parse(text, &spec()).to_json();
    doc.get("content").cloned().unwrap_or(json!([]))
}

fn text(text: &str) -> Value {
    json!({ "type": "text", "text": text })
}

fn para(words: &str) -> Value {
    json!({ "type": "paragraph", "content": [text(words)] })
}

// with_ids gives every block an id, some with signs Markdown would read.
fn with_ids(blocks: &mut [Block], rng: &mut Rng, next: &mut usize) {
    for block in blocks {
        *next += 1;
        let odd = *rng.pick(&["@7", "@9", " --> x", "&amp;", "-- <b>", "\n"]);
        block.id = Some(format!("{next}{odd}"));
        if let superschematic_rules_document::Body::Blocks(children) = &mut block.body {
            with_ids(children, rng, next);
        }
    }
}

#[test]
fn any_document_reads_back_from_its_text_form() {
    let spec = spec();
    for seed in 1..6_000 {
        let mut rng = Rng(seed * 7_919);
        let mut doc = support::doc(&mut rng);
        assert_eq!(check(&doc.to_json(), &spec), [], "seed {seed}");
        // The text form of these comes next.
        let mut later = false;
        doc.walk(&mut |block| later |= matches!(block.kind.as_str(), "table" | "columns"));
        if later {
            continue;
        }
        let written = markdown::render(&doc, false, &spec);
        let back = markdown::parse(&written, &spec);
        assert!(
            back.same(&doc, &spec),
            "seed {seed}\n{written}\nwant {}\ngot  {}",
            doc.to_json(),
            back.to_json()
        );
        // What is read is written the same again.
        assert_eq!(
            markdown::render(&back, false, &spec),
            written,
            "seed {seed}"
        );
        with_ids(&mut doc.blocks, &mut rng, &mut 0);
        let written = markdown::render(&doc, true, &spec);
        let back = markdown::parse(&written, &spec);
        assert!(back.same(&doc, &spec), "seed {seed}\n{written}");
        let ids = |doc: &Doc| {
            let mut ids = Vec::new();
            doc.walk(&mut |block| ids.push(block.id.clone()));
            ids
        };
        assert_eq!(ids(&back), ids(&doc), "seed {seed}\n{written}");
    }
}

#[test]
fn a_document_is_written_as_people_write_one() {
    let doc = json!({ "type": "doc", "content": [
        { "type": "heading", "attrs": { "level": 2 }, "content": [text("Plan")] },
        { "type": "paragraph", "content": [
            text("Ship "),
            { "type": "text", "text": "snake_case", "marks": [{ "type": "code" }] },
            text(" by "),
            { "type": "text", "text": "Friday", "marks": [{ "type": "bold" }] },
            text(", see "),
            { "type": "text", "text": "the page", "marks": [
                { "type": "link", "attrs": { "href": "/pages/1" } }
            ] },
            text(" for AT&T & snake_case.")
        ] },
        { "type": "taskList", "content": [
            { "type": "taskItem", "attrs": { "checked": true }, "content": [para("one")] },
            { "type": "taskItem", "content": [para("two"), { "type": "bulletList", "content": [
                { "type": "listItem", "content": [para("deeper")] }
            ] }] }
        ] },
        { "type": "callout", "attrs": { "icon": "💡" }, "content": [para("Mind this.")] },
        { "type": "InvoiceCard", "attrs": { "count": 2, "invoice": "inv_1" } },
        { "type": "codeBlock", "attrs": { "language": "rust" }, "content": [text("fn a() {}\n\nb")] }
    ] });
    let spec = spec();
    let written = markdown::render(&Doc::of_json(&doc, &spec), false, &spec);
    let want = "\
## Plan

Ship `snake_case` by **Friday**, see [the page](/pages/1) for AT&T & snake_case.

- [x] one
- [ ] two
  - deeper

<callout icon=\"💡\">
Mind this.
</callout>

<InvoiceCard invoice=\"inv_1\" count={2} />

```rust
fn a() {}

b
```
";
    assert_eq!(written, want);
}

#[test]
fn the_ways_people_and_agents_write_it_are_read() {
    // Everything on one line, and content that is indented in its tag.
    let callout = json!([{ "type": "callout", "attrs": { "icon": "!" }, "content": [para("a")] }]);
    for written in [
        "<callout icon=\"!\">a</callout>",
        "<callout icon='!'>\na\n</callout>",
        "<callout icon=\"!\">\n\n    a\n\n</callout>",
        "<callout icon=\"!\">\n  a</callout>",
        "<callout icon=\"!\">\r\na\r\n</callout>\r\n",
        "<callout icon=\"!\">a",
    ] {
        assert_eq!(read(written), callout, "{written:?}");
    }
    // A tag closes the list and the paragraph in it.
    let list = json!({ "type": "bulletList", "content": [
        { "type": "listItem", "content": [para("a")] }
    ] });
    assert_eq!(
        read("<toggle open>\n- a\n</toggle>\nb"),
        json!([{ "type": "toggle", "attrs": { "open": true }, "content": [list] }, para("b")])
    );
    // A number and a flag in quotes.
    assert_eq!(
        read("<InvoiceCard invoice=\"1\" count=\"2\" shown=\"false\"></InvoiceCard>"),
        json!([{ "type": "InvoiceCard", "attrs": { "invoice": "1", "count": 2, "shown": false } }])
    );
    // A box beside a plain item makes two lists.
    let kinds = |text: &str| -> Vec<String> {
        let read = read(text);
        let blocks = read.as_array().cloned().unwrap_or_default();
        let kind = |block: &Value| block["type"].as_str().unwrap_or_default().to_owned();
        blocks.iter().map(kind).collect()
    };
    assert_eq!(
        kinds("- [ ] a\n- b\n- [x] c"),
        ["taskList", "bulletList", "taskList"]
    );
    // An image in a sentence is a block of its own.
    assert_eq!(
        read("see ![a *b*](/x.png \"t\") there"),
        json!([
            para("see"),
            { "type": "image", "attrs": { "src": "/x.png", "title": "t", "alt": "a b" } },
            para("there")
        ])
    );
    // An id before an item, where a person would write it.
    assert_eq!(
        read("- a\n<!-- id: 5@1 -->\n- b"),
        json!([{ "type": "bulletList", "content": [
            { "type": "listItem", "content": [para("a")] },
            { "type": "listItem", "attrs": { "id": "5@1" }, "content": [para("b")] }
        ] }])
    );
    // A tag this form has none of, and an address no document holds.
    assert_eq!(
        read("<div onclick=\"x\">a</div>"),
        json!([para("<div onclick=\"x\">a</div>")])
    );
    assert_eq!(read("[a](javascript:alert(1)) b"), json!([para("a b")]));
    assert_eq!(read("![a](data:image/png;base64,xx)"), json!([para("a")]));
}

// The oracle: CommonMark as `pulldown-cmark` reads it, as this crate's JSON.
mod oracle {
    use pulldown_cmark::{CodeBlockKind, Event, HeadingLevel, Options, Parser, Tag, TagEnd};
    use serde_json::{json, Value};

    struct Node {
        value: Value,
        content: Vec<Value>,
    }

    fn node(value: Value) -> Node {
        Node {
            value,
            content: Vec::new(),
        }
    }

    pub fn read(text: &str) -> Value {
        let options = Options::ENABLE_TASKLISTS | Options::ENABLE_STRIKETHROUGH;
        let mut open = vec![node(json!({ "type": "doc" }))];
        let mut marks: Vec<Value> = Vec::new();
        for event in Parser::new_ext(text, options) {
            let mark = |kind: &str| json!({ "type": kind });
            match event {
                Event::Start(tag) => match tag {
                    Tag::Paragraph => open.push(node(json!({ "type": "paragraph" }))),
                    Tag::Heading { level, .. } => {
                        let level = match level {
                            HeadingLevel::H1 => 1,
                            HeadingLevel::H2 => 2,
                            HeadingLevel::H3 => 3,
                            HeadingLevel::H4 => 4,
                            HeadingLevel::H5 => 5,
                            HeadingLevel::H6 => 6,
                        };
                        open.push(node(
                            json!({ "type": "heading", "attrs": { "level": level } }),
                        ));
                    }
                    Tag::BlockQuote(_) => open.push(node(json!({ "type": "blockquote" }))),
                    Tag::CodeBlock(CodeBlockKind::Fenced(info)) if !info.is_empty() => {
                        let first = info.split_whitespace().next().unwrap_or_default();
                        open.push(node(
                            json!({ "type": "codeBlock", "attrs": { "language": first } }),
                        ));
                    }
                    Tag::CodeBlock(_) => open.push(node(json!({ "type": "codeBlock" }))),
                    Tag::List(None) => open.push(node(json!({ "type": "bulletList" }))),
                    Tag::List(Some(start)) => {
                        open.push(node(
                            json!({ "type": "orderedList", "attrs": { "start": start } }),
                        ));
                    }
                    Tag::Item => open.push(node(json!({ "type": "listItem" }))),
                    Tag::Emphasis => marks.push(mark("italic")),
                    Tag::Strong => marks.push(mark("bold")),
                    Tag::Strikethrough => marks.push(mark("strike")),
                    Tag::Link { dest_url, .. } => marks
                        .push(json!({ "type": "link", "attrs": { "href": dest_url.to_string() } })),
                    _ => {}
                },
                Event::End(end) => match end {
                    TagEnd::Emphasis | TagEnd::Strong | TagEnd::Strikethrough | TagEnd::Link => {
                        marks.pop();
                    }
                    TagEnd::HtmlBlock | TagEnd::Image => {}
                    _ => {
                        let mut done = open.pop().expect("a block to close");
                        done.value["content"] = Value::Array(done.content);
                        open.last_mut()
                            .expect("the document")
                            .content
                            .push(done.value);
                    }
                },
                Event::Text(text) => push(&mut open, &text, &marks),
                Event::Code(text) => {
                    let mut marks = marks.clone();
                    marks.push(mark("code"));
                    push(&mut open, &text, &marks);
                }
                Event::SoftBreak => push(&mut open, " ", &marks),
                Event::HardBreak => {
                    let value = json!({ "type": "hardBreak", "marks": marks });
                    open.last_mut().expect("a block").content.push(value);
                }
                Event::Rule => {
                    let rule = json!({ "type": "horizontalRule" });
                    open.last_mut().expect("a block").content.push(rule);
                }
                Event::TaskListMarker(_) => push(&mut open, "[?]", &marks),
                Event::Html(text) | Event::InlineHtml(text) => push(&mut open, &text, &marks),
                _ => {}
            }
        }
        let doc = open.pop().expect("the document");
        json!({ "type": "doc", "content": doc.content })
    }

    fn push(open: &mut [Node], text: &str, marks: &[Value]) {
        let last = open.last_mut().expect("a block");
        // A tight item's text stands in no paragraph.
        let text = json!({ "type": "text", "text": text, "marks": marks });
        last.content.push(text);
    }
}

// tight puts the text a tight item holds in the paragraph this crate reads.
fn tight(node: &mut Value) {
    let item = node["type"] == "listItem";
    let Some(content) = node.get_mut("content").and_then(Value::as_array_mut) else {
        return;
    };
    if item {
        let mut out: Vec<Value> = Vec::new();
        let mut words: Vec<Value> = Vec::new();
        for child in std::mem::take(content) {
            if child["type"] == "text" || child["type"] == "hardBreak" {
                words.push(child);
                continue;
            }
            if !words.is_empty() {
                out.push(json!({ "type": "paragraph", "content": std::mem::take(&mut words) }));
            }
            out.push(child);
        }
        if !words.is_empty() {
            out.push(json!({ "type": "paragraph", "content": words }));
        }
        *content = out;
    }
    if node["type"] == "codeBlock" {
        // The oracle ends code with its last line's end.
        if let Some(last) = node["content"]
            .as_array_mut()
            .and_then(|runs| runs.last_mut())
        {
            let bare = last["text"].as_str().unwrap_or_default();
            last["text"] = json!(bare.strip_suffix('\n').unwrap_or(bare));
        }
        return;
    }
    if let Some(content) = node.get_mut("content").and_then(Value::as_array_mut) {
        content.iter_mut().for_each(tight);
    }
}

#[test]
fn markdown_means_what_commonmark_says() {
    let spec = spec();
    const PARTS: [&str; 46] = [
        "a",
        "b",
        "word",
        " ",
        " ",
        " ",
        "  ",
        "\n",
        "\n",
        "\n",
        "\n\n",
        "\n\n",
        "*",
        "**",
        "***",
        "_",
        "__",
        " ~~b~~ ",
        "`",
        "``",
        "- ",
        "- ",
        "+ ",
        "* ",
        "1. ",
        "2) ",
        "> ",
        "> ",
        "# ",
        "## ",
        "    ",
        "  ",
        "```\n",
        "~~~\n",
        "---\n",
        "===\n",
        "[",
        "](/u)",
        "](/u \"t\")",
        "\\",
        "\\*",
        "&amp;",
        "&#42;",
        ".",
        "é",
        "<https://a.example/>",
    ];
    let mut same = 0;
    let mut bad = 0;
    for seed in 1..60_000_u64 {
        let mut rng = Rng(seed * 104_729);
        let count = 1 + rng.below(14);
        let mut text: String = (0..count).map(|_| *rng.pick(&PARTS)).collect();
        text.push('\n');
        // Where the oracle, or the way its events are read here, is not
        // CommonMark: it keeps a line's indent inside code that goes over the
        // line's end (`bare`), and an empty link leaves no paragraph. It also
        // strikes words out from inside a word, so `~~` stands apart here.
        if text.contains("[](") {
            continue;
        }
        let mut want = oracle::read(&text);
        tight(&mut want);
        let mut want = Doc::of_json(&want, &spec);
        let mut got = markdown::parse(&text, &spec);
        // The oracle's links are given without their titles.
        fn bare(blocks: &mut [Block]) {
            for block in blocks {
                match &mut block.body {
                    superschematic_rules_document::Body::Text(runs) => {
                        for run in runs {
                            for attrs in run.marks.values_mut() {
                                attrs.remove("title");
                            }
                            if let Piece::Text(text) = &mut run.piece {
                                let coded = run.marks.contains_key(&MarkKey::Code);
                                while coded && text.contains("  ") {
                                    *text = text.replace("  ", " ");
                                }
                                if coded {
                                    *text = format!("`{}", text.trim());
                                }
                            }
                        }
                    }
                    superschematic_rules_document::Body::Blocks(children) => bare(children),
                    superschematic_rules_document::Body::Nothing => {}
                }
            }
        }
        bare(&mut got.blocks);
        bare(&mut want.blocks);
        let got = Doc::of_json(&got.to_json(), &spec);
        if got.same(&want, &spec) {
            same += 1;
            continue;
        }
        eprintln!(
            "seed {seed} {text:?}\nwant {}\ngot  {}",
            want.to_json(),
            got.to_json()
        );
        bad += 1;
    }
    assert_eq!(bad, 0, "{same} are the same");
}

#[test]
fn no_text_is_too_odd_to_read() {
    let spec = spec();
    const PARTS: [&str; 40] = [
        "<callout>",
        "</callout>",
        "<callout icon=\"",
        "<toggle open>",
        "</toggle>",
        "<Panel>",
        "</Panel>",
        "<p>",
        "</p>",
        "<InvoiceCard invoice={",
        "} />",
        "<code-block>",
        "</code-block>",
        "<!-- id: ",
        " -->",
        "<comment thread=\"1\">",
        "</comment>",
        "<u>",
        "</u>",
        "<b>",
        "</b>",
        "<mention table=\"a\" key=\"b\"/>",
        "\n",
        "\n",
        "\n",
        " ",
        "\t",
        "- ",
        "- [ ] ",
        "1. ",
        "> ",
        "**",
        "![",
        "](/x)",
        "[",
        "`",
        "\\",
        "&#0;",
        "\u{fffc}🚀",
        "a",
    ];
    for seed in 1..30_000_u64 {
        let mut rng = Rng(seed * 15_485_863);
        let count = 1 + rng.below(24);
        let text: String = (0..count).map(|_| *rng.pick(&PARTS)).collect();
        let doc = markdown::parse(&text, &spec);
        // What is read may be refused, and is written and read the same.
        if check(&doc.to_json(), &spec).is_empty() {
            let written = markdown::render(&doc, true, &spec);
            let back = markdown::parse(&written, &spec);
            assert!(
                back.same(&doc, &spec),
                "seed {seed} {text:?}\n{written}\nwant {}\ngot  {}",
                doc.to_json(),
                back.to_json()
            );
        }
    }
}

#[test]
fn a_hostile_text_costs_what_its_length_does() {
    let spec = spec();
    let long = |part: &str, len: usize| part.repeat(len / part.len());
    let texts: Vec<String> = [
        "[",
        "![",
        "]",
        "*a ",
        "**a",
        "_a_ ",
        "a**b",
        "~~a",
        "`",
        "`a``",
        "<u>",
        "</u>",
        "<b><u>",
        "<comment thread=\"1\">",
        "[a](",
        "[a](<b",
        "[a](/b)",
        "[a]: /b\n",
        "> ",
        ">",
        "- ",
        "- a\n",
        "1. ",
        "<callout>",
        "<callout>\n",
        "</callout>",
        "<callout>a</callout>",
        "&",
        "&amp;",
        "\\",
        "<!-- id: ",
        "<InvoiceCard a={[",
        "<InvoiceCard a=\"",
        "\t",
        " ",
        "\n",
        "#",
        "a\n",
        "[a][b] ",
        "<u a='",
        "![a](/b)",
        "![<u>[a](/b)",
        "*_",
        "<!-- id: a -->\n",
        "```\n",
        "<p>",
        "a</callout>",
    ]
    .iter()
    .map(|part| long(part, 200_000))
    .chain([
        (0..9_000)
            .map(|i| format!("<comment thread=\"{i}\">a"))
            .collect(),
        format!("{}{}", long("<u>", 90_000), long("[a](/b)", 90_000)),
        format!("{}{}", long("![", 90_000), long("[a](/b)", 90_000)),
        format!("{}{}", long("[", 90_000), long("</u>", 90_000)),
        (1..600).map(|i| format!("{}a", "`".repeat(i))).collect(),
        format!("{}{}", long("*a_ ", 90_000), long("a* ", 90_000)),
        format!("{}a{}", long("*", 1_000_000), long("*", 1_000_000)),
        format!("{}![a](/b)", long("\\\n", 200_000)),
        format!("![a](/b){}c", long("\\\n", 200_000)),
        format!("{}![a](/b)", long("<br>", 200_000)),
    ])
    .collect();
    for text in &texts {
        let start = Instant::now();
        let doc = markdown::parse(text, &spec);
        let _ = check(&doc.to_json(), &spec);
        let took = start.elapsed();
        assert!(
            took < Duration::from_secs(4),
            "{:?}… took {took:?}",
            text.chars().take(30).collect::<String>()
        );
    }
}
