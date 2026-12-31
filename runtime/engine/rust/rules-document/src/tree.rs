//! A document in a draft: a movable tree of blocks (#1348).
//!
//! Each block is a node for life. Its data map holds its `type`, each
//! attribute under `a:<name>`, and its `text`, a `LoroText` made with the
//! node so that two people never make it at once. A block that leaves the
//! page is marked `gone` and emptied, and its node stays, so what another
//! person adds to it meanwhile still shows.
//!
//! Reading takes any tree and writes nothing: a block found where it does not
//! belong is wrapped or lifted, never dropped. The browser's package reads by
//! the same rules, which `runtime/engine/testdata/richtext/tree.json` records
//! for both.
//!
//! A table's columns and rows are nodes under it, and its cells nodes under
//! their rows, each naming its column. So two people may add rows and columns,
//! move them and type at once: a cell nobody has made yet shows empty, two
//! made for one place show as one, and a row or a column deleted while
//! somebody typed in it stays.
//!
//! Writing is the smallest edit that makes the tree read as a
//! document: it compares with what is shown, so what a reader leaves out (an
//! attribute of a later version) is left as it is.

use std::collections::{BTreeMap, HashMap, HashSet};

use loro::{
    Container, ExpandType, LoroDoc, LoroMap, LoroResult, LoroText, LoroTree, LoroValue,
    StyleConfig, StyleConfigMap, TextDelta, TreeID, TreeParentId, ValueOrContainer,
};
use serde_json::{Map, Value};

use crate::check::shown_attrs;
use crate::diff;
use crate::model::{self, Block, Body, Doc, Inline, MarkKey, Marks, Piece};
use crate::vocab::{self, Holds, Spec, ATOM, MAX_COLUMNS};

pub(crate) const TYPE: &str = "type";
pub(crate) const TEXT: &str = "text";
const GONE: &str = "gone";
/// The id of a cell's column, which no reader shows.
const COLUMN: &str = "column";
pub(crate) const ATTR: &str = "a:";
pub(crate) const ATOM_MARK: &str = "atom";

/// How deep in the tree a block is still shown inside its parent. A valid
/// document is half as deep; below it a hostile tree's blocks show one after
/// another, so nothing walks as deep as an update can nest them.
const DEEPEST: usize = 64;

/// How many lists and maps deep a value of the draft is read: past it is
/// null. No attribute or mark goes as deep, and an update can nest a value as
/// deep as it has bytes.
const DEEPEST_VALUE: usize = 32;

/// A value of the draft as JSON.
pub fn from_loro(value: &LoroValue) -> Value {
    json_of(value, 0)
}

fn json_of(value: &LoroValue, depth: usize) -> Value {
    let json = match value {
        LoroValue::List(_) | LoroValue::Map(_) if depth == DEEPEST_VALUE => Value::Null,
        LoroValue::Null | LoroValue::Container(_) | LoroValue::Binary(_) => Value::Null,
        LoroValue::Bool(flag) => Value::Bool(*flag),
        LoroValue::I64(whole) => Value::from(*whole),
        LoroValue::Double(float) => {
            serde_json::Number::from_f64(*float).map_or(Value::Null, Value::Number)
        }
        LoroValue::String(text) => Value::from(text.as_str()),
        LoroValue::List(items) => {
            Value::Array(items.iter().map(|item| json_of(item, depth + 1)).collect())
        }
        LoroValue::Map(members) => {
            let sorted: BTreeMap<&String, &LoroValue> = members.iter().collect();
            Value::Object(
                sorted
                    .into_iter()
                    .map(|(name, value)| (name.clone(), json_of(value, depth + 1)))
                    .collect(),
            )
        }
    };
    // A browser writes every number as a double.
    match json {
        Value::Number(_) => model::canonical(&json),
        other => other,
    }
}

/// A JSON value as the draft holds it.
pub fn to_loro(value: &Value) -> LoroValue {
    match value {
        Value::Null => LoroValue::Null,
        Value::Bool(flag) => LoroValue::Bool(*flag),
        Value::Number(number) => match number.as_i64().or_else(|| vocab::whole(value)) {
            Some(whole) => LoroValue::I64(whole),
            None => LoroValue::Double(number.as_f64().unwrap_or(0.0)),
        },
        Value::String(text) => LoroValue::from(text.as_str()),
        Value::Array(items) => LoroValue::from(items.iter().map(to_loro).collect::<Vec<_>>()),
        Value::Object(members) => LoroValue::from(
            members
                .iter()
                .map(|(name, value)| (name.clone(), to_loro(value)))
                .collect::<HashMap<_, _>>(),
        ),
    }
}

/// Tells a draft how each mark grows when someone types at its edge: bold,
/// italic, underline and strike take the letters typed after them, and no
/// other mark does. A draft that is written to needs it first.
pub fn style(doc: &LoroDoc) {
    let mut styles = StyleConfigMap::new();
    for (mark, expand) in [
        ("bold", ExpandType::After),
        ("italic", ExpandType::After),
        ("underline", ExpandType::After),
        ("strike", ExpandType::After),
        ("code", ExpandType::None),
        ("link", ExpandType::None),
        ("rowLink", ExpandType::None),
        ("comment", ExpandType::None),
        (ATOM_MARK, ExpandType::None),
    ] {
        styles.insert(mark.into(), StyleConfig { expand });
    }
    doc.config_text_style(styles);
}

/// A run of a node's text as the draft holds it, every mark with it.
struct Run {
    text: String,
    marks: BTreeMap<String, Value>,
}

/// A node as the draft holds it.
#[derive(Default)]
struct Node {
    kind: String,
    gone: bool,
    attrs: Map<String, Value>,
    text: Vec<Run>,
    column: Option<String>,
    parent: Option<TreeID>,
    children: Vec<TreeID>,
}

/// A table as it is shown: the columns and the rows that stay, and in each
/// row the cells that name one of those columns, by the column's place and
/// then in tree order.
struct Grid {
    columns: Vec<TreeID>,
    places: HashMap<String, usize>,
    rows: Vec<(TreeID, Vec<(usize, TreeID)>)>,
}

// by_place is a row's cells, those at one place together.
fn by_place(row: &[(usize, TreeID)]) -> Vec<(usize, Vec<TreeID>)> {
    row.chunk_by(|a, b| a.0 == b.0)
        .map(|same| (same[0].0, same.iter().map(|(_, cell)| *cell).collect()))
        .collect()
}

/// One character of a block's text as it is shown.
#[derive(Clone, Debug, PartialEq)]
enum Unit {
    Char(char),
    Atom(Piece),
}

struct Shown {
    unit: Unit,
    /// Its place in the text the draft holds, which may hold more.
    at: usize,
    run: usize,
}

fn runs_of(text: &LoroText) -> Vec<Run> {
    text.to_delta()
        .into_iter()
        .filter_map(|delta| match delta {
            TextDelta::Insert { insert, attributes } => Some(Run {
                text: insert,
                marks: attributes
                    .into_iter()
                    .flatten()
                    .map(|(key, value)| (key.to_string(), from_loro(&value)))
                    .filter(|(_, value)| !value.is_null())
                    .collect(),
            }),
            _ => None,
        })
        .collect()
}

impl Run {
    // marks_shown is the marks a text of this kind shows of the run's.
    fn marks_shown(&self, holds: Holds) -> Marks {
        self.marks
            .iter()
            .filter_map(|(key, attrs)| MarkKey::of_loro(key, attrs))
            .filter(|(key, _)| holds != Holds::Code || matches!(key, MarkKey::Comment(_)))
            .collect()
    }

    // atom_shown is the atom the run's own character stands for; `None` when
    // it stands for none, or for one this vocabulary has not.
    fn atom_shown(&self, holds: Holds) -> Option<Unit> {
        let value = self.marks.get(ATOM_MARK)?;
        let kind = value.get("type").and_then(Value::as_str)?;
        let piece = model::atom(kind, value.get("attrs").unwrap_or(&Value::Null))?;
        if holds != Holds::Code {
            return Some(Unit::Atom(piece));
        }
        // Code holds no atom: a line break there is its newline.
        (kind == "hardBreak").then_some(Unit::Char('\n'))
    }
}

// shown_units is a text's characters as a block of this kind shows them, and
// each run's marks.
fn shown_units(text: &[Run], holds: Holds) -> (Vec<Shown>, Vec<Marks>) {
    let mut units = Vec::new();
    let mut at = 0;
    for (run, held) in text.iter().enumerate() {
        let atom = held.atom_shown(holds);
        for c in held.text.chars() {
            let unit = match (c, &atom) {
                (ATOM, Some(atom)) => Some(atom.clone()),
                (c, _) if !vocab::shows(c) => None,
                (c, _) => Some(Unit::Char(c)),
            };
            units.extend(unit.map(|unit| Shown { unit, at, run }));
            at += 1;
        }
    }
    let marks = text.iter().map(|run| run.marks_shown(holds)).collect();
    (units, marks)
}

fn shown_runs(text: &[Run], holds: Holds) -> Vec<Inline> {
    let mut out = Vec::new();
    for run in text {
        let marks = run.marks_shown(holds);
        if !run.text.contains(ATOM) {
            model::push_text(&mut out, &run.text, &marks);
            continue;
        }
        let atom = run.atom_shown(holds);
        let mut buffer = [0; 4];
        for c in run.text.chars() {
            match &atom {
                Some(Unit::Atom(piece)) if c == ATOM => out.push(Inline {
                    piece: piece.clone(),
                    marks: marks.clone(),
                }),
                Some(Unit::Char(shown)) if c == ATOM => {
                    model::push_text(&mut out, shown.encode_utf8(&mut buffer), &marks);
                }
                _ => model::push_text(&mut out, c.encode_utf8(&mut buffer), &marks),
            }
        }
    }
    out
}

// says is whether a text shows anything, without making what it shows.
fn says(text: &[Run]) -> bool {
    text.iter().any(|run| {
        run.text.chars().any(vocab::shows)
            || run.text.contains(ATOM) && run.atom_shown(Holds::Inline).is_some()
    })
}

/// A field's tree, read once.
struct Tree {
    nodes: HashMap<TreeID, Node>,
    roots: Vec<TreeID>,
}

impl Tree {
    fn load(tree: &LoroTree) -> Self {
        let listed = tree.get_nodes(false);
        let mut nodes: HashMap<TreeID, Node> = HashMap::with_capacity(listed.len());
        let mut roots: Vec<(usize, TreeID)> = Vec::new();
        let mut children: HashMap<TreeID, Vec<(usize, TreeID)>> = HashMap::new();
        for listed in &listed {
            match listed.parent {
                TreeParentId::Node(parent) => children
                    .entry(parent)
                    .or_default()
                    .push((listed.index, listed.id)),
                _ => roots.push((listed.index, listed.id)),
            }
            let data = tree.get_meta(listed.id).map(|data| Node::load(&data));
            let node = Node {
                parent: listed.parent.tree_id(),
                ..data.unwrap_or_default()
            };
            nodes.insert(listed.id, node);
        }
        let in_order = |mut listed: Vec<(usize, TreeID)>| -> Vec<TreeID> {
            listed.sort_by_key(|(index, _)| *index);
            listed.into_iter().map(|(_, id)| id).collect()
        };
        for (parent, listed) in children {
            if let Some(node) = nodes.get_mut(&parent) {
                node.children = in_order(listed);
            }
        }
        Tree {
            nodes,
            roots: in_order(roots),
        }
    }

    fn doc(&self, spec: &Spec) -> Doc {
        let mut blocks = Vec::new();
        for root in &self.roots {
            self.show(*root, spec, 1, &mut blocks);
        }
        Doc {
            blocks: fit(None, blocks),
        }
    }

    // show adds what a node shows where it stands: one block, or several, or
    // none.
    fn show(&self, id: TreeID, spec: &Spec, depth: usize, out: &mut Vec<Block>) {
        if self.is_table(id) && depth + 2 <= DEEPEST {
            return self.table(id, spec, depth, out);
        }
        if depth <= DEEPEST {
            let mut inside = Vec::new();
            for child in self.children(id) {
                self.show(*child, spec, depth + 1, &mut inside);
            }
            return self.place(id, spec, inside, out);
        }
        let mut open = vec![id];
        while let Some(id) = open.pop() {
            self.place(id, spec, Vec::new(), out);
            open.extend(self.children(id).iter().rev());
        }
    }

    fn is_table(&self, id: TreeID) -> bool {
        let node = self.nodes.get(&id);
        node.is_some_and(|node| node.kind == "table" && !node.gone)
    }

    // grid is what of a table is shown. A row or a column that left stays
    // while a cell of it holds text, which somebody typed meanwhile; whether
    // a cell itself left says nothing.
    fn grid(&self, table: TreeID) -> Grid {
        let parts = |kind: &'static str| {
            let children = self.children(table).iter().copied();
            children.filter_map(move |id| {
                Some((id, self.nodes.get(&id)?)).filter(|(_, node)| node.kind == kind)
            })
        };
        let all: Vec<(TreeID, &Node)> = parts("tableColumn").collect();
        let names = all.iter().enumerate();
        let names: HashMap<String, usize> =
            names.map(|(at, (id, _))| (id.to_string(), at)).collect();
        let mut holds_text = vec![false; all.len()];
        let mut rows = Vec::new();
        for (id, row) in parts("tableRow") {
            let mut stays = !row.gone;
            let mut cells = Vec::new();
            for cell in &row.children {
                let Some(node) = self.nodes.get(cell).filter(|node| node.kind == "tableCell")
                else {
                    continue;
                };
                let says = says(&node.text);
                stays |= says;
                if let Some(at) = node.column.as_ref().and_then(|name| names.get(name)) {
                    holds_text[*at] |= says;
                    cells.push((*at, *cell));
                }
            }
            if stays {
                rows.push((id, cells));
            }
        }
        let mut columns = Vec::new();
        let mut places = HashMap::new();
        let mut place = vec![None; all.len()];
        for (at, (id, column)) in all.iter().enumerate() {
            if (!column.gone || holds_text[at]) && columns.len() < MAX_COLUMNS {
                place[at] = Some(columns.len());
                places.insert(id.to_string(), columns.len());
                columns.push(*id);
            }
        }
        for (_, cells) in &mut rows {
            *cells = cells
                .iter()
                .filter_map(|(at, cell)| Some((place[*at]?, *cell)))
                .collect();
            cells.sort_by_key(|(at, _)| *at);
        }
        Grid {
            columns,
            places,
            rows,
        }
    }

    // first is the cell that several at one place show as: the first that is
    // not gone, or the first.
    fn first(&self, cells: &[TreeID]) -> Option<TreeID> {
        let stays = |cell: &&TreeID| self.nodes.get(*cell).is_some_and(|node| !node.gone);
        cells.iter().find(stays).or(cells.first()).copied()
    }

    // said is what several cells at one place say: each that says anything, a
    // line each. Two people who type in a cell nobody has made yet make one
    // each.
    fn said(&self, cells: impl IntoIterator<Item = TreeID>) -> Vec<Inline> {
        let mut out = Vec::new();
        for cell in cells {
            let runs = self.words(cell);
            if !runs.is_empty() && !out.is_empty() {
                out.push(model::line_break());
            }
            out.extend(runs);
        }
        out
    }

    // words is a node's own text as a paragraph or a cell shows it.
    fn words(&self, id: TreeID) -> Vec<Inline> {
        let node = self.nodes.get(&id);
        node.map_or(Vec::new(), |node| shown_runs(&node.text, Holds::Inline))
    }

    // table adds a table and, after it, what stands in it and has no place in
    // one.
    fn table(&self, id: TreeID, spec: &Spec, depth: usize, out: &mut Vec<Block>) {
        let grid = self.grid(id);
        let shown = |id: TreeID, kind: &str, body: Body| {
            let attrs = self
                .nodes
                .get(&id)
                .map(|node| shown_attrs(kind, &node.attrs, spec));
            Block {
                id: Some(id.to_string()),
                kind: kind.to_owned(),
                attrs: attrs.unwrap_or_default(),
                body,
            }
        };
        let mut parts = Vec::new();
        if !grid.columns.is_empty() && !grid.rows.is_empty() {
            let columns = grid.columns.iter();
            parts.extend(columns.map(|column| shown(*column, "tableColumn", Body::Nothing)));
            for (row, cells) in &grid.rows {
                // A cell nobody has made is empty, and has no id.
                let empty = || Block::new("tableCell", Body::Text(Vec::new()));
                let mut line: Vec<Block> = grid.columns.iter().map(|_| empty()).collect();
                for (at, cells) in by_place(cells) {
                    line[at].id = self.first(&cells).map(|cell| cell.to_string());
                    line[at].body = Body::Text(self.said(cells));
                }
                parts.push(shown(*row, "tableRow", Body::Blocks(line)));
            }
        }
        out.push(shown(id, "table", Body::Blocks(parts)));
        let loose = |id: TreeID| {
            let runs = self.words(id);
            (!runs.is_empty()).then(|| Block::paragraph(runs))
        };
        out.extend(loose(id));
        for child in self.children(id) {
            let kind = self.nodes.get(child).map_or("", |node| node.kind.as_str());
            if !matches!(kind, "tableColumn" | "tableRow") {
                self.show(*child, spec, depth + 1, out);
                continue;
            }
            out.extend(loose(*child));
            for inner in self.children(*child) {
                let node = self.nodes.get(inner);
                let column = node.and_then(|node| node.column.as_ref());
                let placed = kind == "tableRow"
                    && node.is_some_and(|node| node.kind == "tableCell")
                    && column.is_some_and(|column| grid.places.contains_key(column));
                if !placed {
                    self.show(*inner, spec, depth + 2, out);
                    continue;
                }
                for under in self.children(*inner) {
                    self.show(*under, spec, depth + 3, out);
                }
            }
        }
    }

    // spills says whether a table shows text of its own after itself, or of
    // its rows and columns, which have none to show.
    fn spills(&self, table: TreeID) -> bool {
        let parts = self.children(table).iter().filter(|id| {
            let node = self.nodes.get(id);
            node.is_some_and(|node| matches!(node.kind.as_str(), "tableColumn" | "tableRow"))
        });
        let mut nodes = parts.chain([&table]).filter_map(|id| self.nodes.get(id));
        nodes.any(|node| says(&node.text))
    }

    // shown_in_tables is the rows, the columns and the cells the tables show.
    fn shown_in_tables(&self) -> HashSet<TreeID> {
        let mut shown = HashSet::new();
        for id in self.nodes.keys().filter(|id| self.is_table(**id)) {
            let grid = self.grid(*id);
            shown.extend(grid.columns);
            for (row, cells) in grid.rows {
                shown.insert(row);
                let places = by_place(&cells).into_iter();
                shown.extend(places.filter_map(|(_, cells)| self.first(&cells)));
            }
        }
        shown
    }

    // has_left says whether a node left before a time, or is a part of a
    // table that was in one that had.
    fn has_left(&self, id: TreeID, long: &HashSet<TreeID>) -> bool {
        let gone =
            |id: TreeID| long.contains(&id) && self.nodes.get(&id).is_some_and(|node| node.gone);
        let up = |id: TreeID| self.nodes.get(&id).and_then(|node| node.parent);
        if gone(id) {
            return true;
        }
        let Some(node) = self.nodes.get(&id) else {
            return false;
        };
        let over = up(id);
        match node.kind.as_str() {
            "tableColumn" | "tableRow" => over.is_some_and(gone),
            "tableCell" => {
                // A column that is no node any more was deleted before.
                let column = node.column.as_deref().and_then(tree_id);
                let no_column = |id: TreeID| gone(id) || !self.nodes.contains_key(&id);
                over.is_some_and(gone)
                    || over.and_then(up).is_some_and(gone)
                    || column.is_some_and(no_column)
            }
            _ => false,
        }
    }

    // above is each node's nearest block over it that a document wants.
    fn above(&self, wanted: &HashSet<TreeID>) -> HashMap<TreeID, TreeID> {
        let mut above = HashMap::new();
        let mut open: Vec<(TreeID, Option<TreeID>)> =
            self.roots.iter().map(|root| (*root, None)).collect();
        while let Some((id, over)) = open.pop() {
            above.extend(over.map(|over| (id, over)));
            let over = if wanted.contains(&id) { Some(id) } else { over };
            open.extend(self.children(id).iter().map(|child| (*child, over)));
        }
        above
    }

    // lifted is the items outside a list that have a text of their own, each
    // with the block whose list shows it. The text shows as a paragraph with
    // no id, so a list that is laid out anew has a new block for it.
    fn lifted(
        &self,
        shown: &HashMap<TreeID, &Block>,
        spec: &Spec,
    ) -> Vec<(TreeID, Option<TreeID>)> {
        let items = self.nodes.iter().filter(|(id, node)| {
            !node.gone && vocab::is_item(&node.kind) && !shown.contains_key(*id) && says(&node.text)
        });
        let mut items: Vec<TreeID> = items.map(|(id, _)| *id).collect();
        if items.is_empty() {
            return Vec::new();
        }
        items.sort();
        let lists = shown.iter().filter(|(_, block)| {
            let holds = spec.holds(&block.kind);
            matches!(holds, Some(Holds::Blocks | Holds::Items(_)))
        });
        let above = self.above(&lists.map(|(id, _)| *id).collect());
        let over = |id: TreeID| (id, above.get(&id).copied());
        items.into_iter().map(over).collect()
    }

    fn children(&self, id: TreeID) -> &[TreeID] {
        self.nodes.get(&id).map_or(&[], |node| &node.children)
    }

    fn place(&self, id: TreeID, spec: &Spec, inside: Vec<Block>, out: &mut Vec<Block>) {
        let Some(node) = self.nodes.get(&id) else {
            return out.extend(inside);
        };
        // Its text as a paragraph, which has the block's id when it is all
        // the block shows as.
        let paragraph = |named: bool| {
            let mut block = Block::paragraph(shown_runs(&node.text, Holds::Inline));
            block.id = named.then(|| id.to_string());
            block
        };
        let empty = |block: &Block| block.runs().is_empty();
        // A table nested too deep shows as one that left does, and so do a
        // part of a table outside one: by what is written in it alone.
        if node.gone || node.kind == "table" || vocab::is_part(&node.kind) {
            out.extend(Some(paragraph(true)).filter(|block| !empty(block)));
            return out.extend(inside);
        }
        let Some(holds) = spec.holds(&node.kind) else {
            out.push(paragraph(true));
            return out.extend(inside);
        };
        let mut block = Block {
            id: Some(id.to_string()),
            kind: node.kind.clone(),
            attrs: shown_attrs(&node.kind, &node.attrs, spec),
            body: Body::Nothing,
        };
        match holds {
            Holds::Inline | Holds::Code => {
                block.body = Body::Text(shown_runs(&node.text, holds));
                out.push(block);
                out.extend(inside);
            }
            // A table and its parts are shown before this.
            Holds::Nothing | Holds::Table | Holds::Cells => {
                out.push(block);
                out.extend(Some(paragraph(false)).filter(|block| !empty(block)));
                out.extend(inside);
            }
            Holds::Blocks | Holds::Items(_) => {
                let mut held: Vec<Block> = Some(paragraph(false))
                    .filter(|block| !empty(block))
                    .into_iter()
                    .collect();
                held.extend(inside);
                let item = match holds {
                    Holds::Items(item) => Some(item),
                    _ => None,
                };
                block.body = Body::Blocks(fit(item, held));
                out.push(block);
            }
        }
    }
}

// fit is a list of blocks as their parent takes them. An item outside its own
// list shows its content in its place; any other block straight inside a list
// is wrapped in an item, which has no id.
fn fit(item: Option<&str>, blocks: Vec<Block>) -> Vec<Block> {
    let fits = |block: &Block| match item {
        Some(item) => block.kind == item,
        None => !vocab::is_item(&block.kind),
    };
    if blocks.iter().all(fits) {
        return blocks;
    }
    let wrapped = |block: Block| match item {
        Some(item) => Block::new(item, Body::Blocks(vec![block])),
        None => block,
    };
    let mut out = Vec::new();
    for block in blocks {
        if fits(&block) {
            out.push(block);
        } else if !vocab::is_item(&block.kind) {
            out.push(wrapped(block));
        } else if let Body::Blocks(held) = block.body {
            // An item's content was fitted to the item, so it holds none.
            out.extend(held.into_iter().map(wrapped));
        }
    }
    out
}

impl Node {
    fn load(data: &LoroMap) -> Self {
        let mut node = Node::default();
        data.for_each(|key, value| match (key, value) {
            (TEXT, ValueOrContainer::Container(Container::Text(text))) => {
                node.text = runs_of(&text);
            }
            (TYPE, ValueOrContainer::Value(LoroValue::String(kind))) => {
                node.kind = kind.as_str().to_owned();
            }
            (GONE, ValueOrContainer::Value(LoroValue::Bool(gone))) => node.gone = gone,
            (COLUMN, ValueOrContainer::Value(LoroValue::String(column))) => {
                node.column = Some(column.as_str().to_owned());
            }
            (key, ValueOrContainer::Value(value)) => {
                if let (Some(name), false) = (key.strip_prefix(ATTR), value.is_null()) {
                    node.attrs.insert(name.to_owned(), from_loro(&value));
                }
            }
            _ => {}
        });
        node
    }
}

/// What a field's tree reads as.
pub fn read(tree: &LoroTree, spec: &Spec) -> Doc {
    Tree::load(tree).doc(spec)
}

/// Whether anyone wrote the field's tree at all, blocks that left it
/// included.
pub fn is_untouched(tree: &LoroTree) -> bool {
    tree.nodes().is_empty()
}

/// Makes the tree read as a document, by the smallest edit. A block is the
/// one its id names; one with no id, or whose id the tree has not, is new:
/// a document written without ids adopts the draft's first ([`Doc::adopt`]).
pub fn write(tree: &LoroTree, want: &Doc, spec: &Spec) -> LoroResult<()> {
    let held = Tree::load(tree);
    let have = held.doc(spec);
    if have == *want {
        return Ok(());
    }
    tree.enable_fractional_index(0);
    let mut shown = HashMap::new();
    have.walk(&mut |block| {
        if let Some(id) = block.id.as_deref().and_then(tree_id) {
            shown.insert(id, block);
        }
    });
    let mut wanted = HashSet::new();
    want.walk(&mut |block| wanted.extend(block.id.as_deref().and_then(tree_id)));
    let mut writer = Writer {
        tree,
        spec,
        above: held.above(&wanted),
        lifted: held.lifted(&shown, spec),
        kept: HashSet::new(),
        cells: BTreeMap::new(),
        held,
        shown,
        wanted,
        seen: HashSet::new(),
        whole: HashSet::new(),
    };
    writer.find_cells();
    writer.list(None, Some(&have.blocks), &want.blocks)?;
    writer.leave_out()
}

fn tree_id(text: &str) -> Option<TreeID> {
    TreeID::try_from(text).ok()
}

// ids_in is the nodes a block and all in it name.
fn ids_in(block: &Block) -> HashSet<TreeID> {
    let mut ids = HashSet::new();
    block.walk(&mut |inner| ids.extend(inner.id.as_deref().and_then(tree_id)));
    ids
}

struct Writer<'w> {
    tree: &'w LoroTree,
    spec: &'w Spec,
    /// The tree as it stands: its shape moves as blocks do.
    held: Tree,
    /// Each block as it was shown before the write.
    shown: HashMap<TreeID, &'w Block>,
    /// The blocks the document names, from the start.
    wanted: HashSet<TreeID>,
    /// The blocks the document has, as they are written.
    seen: HashSet<TreeID>,
    /// The cells that stood at each place that was shown, by the place's row
    /// and column.
    cells: BTreeMap<(TreeID, TreeID), Vec<TreeID>>,
    /// The cells whose place still shows what it did, by its others too.
    whole: HashSet<TreeID>,
    /// Of each node under a block the document wants, the nearest such block
    /// before the write. Between the two are only nodes that have left or
    /// that no reader knows, which no write moves.
    above: HashMap<TreeID, TreeID>,
    /// The items that show a text of their own outside a list, each with the
    /// block whose list shows it.
    lifted: Vec<(TreeID, Option<TreeID>)>,
    /// The blocks whose lists stay as they are.
    kept: HashSet<Option<TreeID>>,
}

impl Writer<'_> {
    fn find_cells(&mut self) {
        for (id, block) in &self.shown {
            if block.kind != "table" {
                continue;
            }
            let grid = self.held.grid(*id);
            for (row, cells) in &grid.rows {
                let places = by_place(cells).into_iter();
                self.cells
                    .extend(places.map(|(at, cells)| ((*row, grid.columns[at]), cells)));
            }
        }
    }

    // leave_out empties and marks what the document no longer has, in its
    // place.
    fn leave_out(&mut self) -> LoroResult<()> {
        let mut left: Vec<TreeID> = self.shown.keys().copied().collect();
        left.retain(|id| !self.seen.contains(id));
        left.sort();
        for id in left {
            self.leave_one(id)?;
            if self
                .shown
                .get(&id)
                .is_some_and(|block| block.kind == "table")
            {
                self.empty_parts(id)?;
            }
        }
        for (item, over) in std::mem::take(&mut self.lifted) {
            if !self.kept.contains(&over) && !self.seen.contains(&item) {
                self.empty(item)?;
            }
        }
        // A cell that left, moved or says something else now takes every cell
        // at its place along: a text nobody sees would show again, or keep
        // the row alive.
        for cells in std::mem::take(&mut self.cells).into_values() {
            let first = self.held.first(&cells);
            if first.is_some_and(|first| self.whole.contains(&first)) {
                continue;
            }
            for cell in cells {
                if Some(cell) != first && !self.seen.contains(&cell) {
                    self.leave_one(cell)?;
                }
            }
        }
        Ok(())
    }

    fn leave_one(&mut self, id: TreeID) -> LoroResult<()> {
        if !self.held.nodes.get(&id).is_some_and(|node| node.gone) {
            self.tree.get_meta(id)?.insert(GONE, true)?;
        }
        self.empty(id)
    }

    // empty_parts clears what is written in a table's columns and rows
    // themselves, which show it after the table.
    fn empty_parts(&mut self, table: TreeID) -> LoroResult<()> {
        for id in self.held.children(table).to_vec() {
            let node = self.held.nodes.get(&id);
            if node.is_some_and(|node| vocab::is_part(&node.kind)) {
                self.empty(id)?;
            }
        }
        Ok(())
    }

    // named is the node a block's id names, once in a document.
    fn named(&mut self, block: &Block) -> Option<TreeID> {
        let id = block.id.as_deref().and_then(tree_id)?;
        (self.held.nodes.contains_key(&id) && self.seen.insert(id)).then_some(id)
    }

    // stands says whether a block is under its parent and under no other
    // block the document has: one shown there from inside a block that left
    // would go along with that block, which the document may have elsewhere.
    // One whose own text shows after it does not when a write takes that text
    // from it, as it does from any table, and from a divider that becomes
    // another block: the text gets a block of its own.
    fn stands(&self, block: &Block, parent: Option<TreeID>) -> bool {
        match block.id.as_deref().and_then(tree_id) {
            Some(id) => {
                let shown = self.shown.get(&id);
                let becomes = shown
                    .is_some_and(|shown| shown.body == Body::Nothing && shown.kind != block.kind);
                let node = self.held.nodes.get(&id);
                self.above.get(&id).copied() == parent
                    && !(self.held.is_table(id) && self.held.spills(id))
                    && !(becomes && node.is_some_and(|node| says(&node.text)))
            }
            None => block
                .children()
                .iter()
                .all(|inner| self.stands(inner, parent)),
        }
    }

    // list makes a parent's blocks the ones the document gives it. A list
    // that shows the same blocks already is left as it is, however the tree
    // holds them; any other is laid out under its parent, block by block.
    fn list(
        &mut self,
        parent: Option<TreeID>,
        have: Option<&[Block]>,
        want: &[Block],
    ) -> LoroResult<()> {
        // Each has its id before what is in the others may take it, and so has
        // what is in one that has none, such as an item a reader made up.
        let ids: Vec<Option<TreeID>> = want.iter().map(|block| self.named(block)).collect();
        let stays = have.is_some_and(|have| {
            have.len() == want.len()
                && have
                    .iter()
                    .zip(want)
                    .zip(&ids)
                    .all(|((have, want), id)| match &have.id {
                        Some(_) => have.id == want.id && id.is_some(),
                        None => have == want && ids_in(want).is_disjoint(&self.seen),
                    })
        }) && want.iter().all(|block| self.stands(block, parent));
        if stays {
            self.kept.insert(parent);
            for block in want.iter().filter(|block| block.id.is_none()) {
                let inner = ids_in(block);
                self.whole.extend(&inner);
                self.seen.extend(inner);
            }
            for (block, id) in want.iter().zip(ids) {
                if let Some(id) = id {
                    self.block(id, block, false)?;
                }
            }
            return Ok(());
        }
        let ids = self.lay_out(parent, want, &ids)?;
        for (id, block) in ids.into_iter().zip(want) {
            self.block(id, block, true)?;
        }
        match parent {
            Some(parent) => self.empty(parent),
            None => Ok(()),
        }
    }

    // lay_out puts the blocks under their parent in order: a block moves only
    // when it stands under another parent or out of its order, and a new one
    // is made after the block before it.
    fn lay_out(
        &mut self,
        parent: Option<TreeID>,
        want: &[Block],
        ids: &[Option<TreeID>],
    ) -> LoroResult<Vec<TreeID>> {
        let under = parent.map_or(TreeParentId::Root, TreeParentId::Node);
        let mut now = std::mem::take(self.siblings(parent));
        let places: HashMap<TreeID, usize> =
            now.iter().enumerate().map(|(i, id)| (*id, i)).collect();
        let here: Vec<(TreeID, usize)> = ids
            .iter()
            .flatten()
            .filter_map(|id| Some((*id, *places.get(id)?)))
            .collect();
        let order: Vec<usize> = here.iter().map(|(_, place)| *place).collect();
        let stay: HashSet<TreeID> = diff::rising(&order).iter().map(|&i| here[i].0).collect();
        let mut out = Vec::with_capacity(want.len());
        let mut at = 0;
        for (block, id) in want.iter().zip(ids) {
            let id = match id {
                Some(id) if stay.contains(id) => {
                    while now.get(at).is_some_and(|other| other != id) {
                        at += 1;
                    }
                    *id
                }
                Some(id) => {
                    if places.contains_key(id) {
                        let from = now.iter().position(|other| other == id);
                        if let Some(from) = from {
                            now.remove(from);
                            at -= usize::from(from < at);
                        }
                    }
                    self.tree.mov_to(*id, under, at)?;
                    self.leave(*id, parent);
                    now.insert(at, *id);
                    *id
                }
                None => {
                    let id = self.tree.create_at(under, at)?;
                    self.start(id, parent, block)?;
                    now.insert(at, id);
                    id
                }
            };
            out.push(id);
            at += 1;
        }
        *self.siblings(parent) = now;
        Ok(out)
    }

    fn siblings(&mut self, parent: Option<TreeID>) -> &mut Vec<TreeID> {
        match parent {
            Some(parent) => &mut self.held.nodes.entry(parent).or_default().children,
            None => &mut self.held.roots,
        }
    }

    // leave takes a node out of the list it stood in, for another parent's.
    // The list being laid out is out of the tree meanwhile.
    fn leave(&mut self, id: TreeID, parent: Option<TreeID>) {
        let Some(node) = self.held.nodes.get_mut(&id) else {
            return;
        };
        let before = std::mem::replace(&mut node.parent, parent);
        let siblings = self.siblings(before);
        if let Some(at) = siblings.iter().position(|sibling| *sibling == id) {
            siblings.remove(at);
        }
    }

    // start gives a new node its type and its text, which every node has from
    // the start.
    fn start(&mut self, id: TreeID, parent: Option<TreeID>, block: &Block) -> LoroResult<()> {
        let data = self.tree.get_meta(id)?;
        data.insert(TYPE, block.kind.as_str())?;
        data.insert_container(TEXT, LoroText::new())?;
        self.seen.insert(id);
        self.held.nodes.insert(
            id,
            Node {
                kind: block.kind.clone(),
                parent,
                ..Node::default()
            },
        );
        Ok(())
    }

    // block makes a node read as a block. `laid` says its list was laid out
    // anew, so what a block that holds nothing showed after itself is a block
    // of the document's now.
    fn block(&mut self, id: TreeID, want: &Block, laid: bool) -> LoroResult<()> {
        let data = self.tree.get_meta(id)?;
        let shown = self.shown.get(&id).copied();
        let (gone, kind) = match self.held.nodes.get(&id) {
            Some(node) => (node.gone, node.kind.clone()),
            None => (false, String::new()),
        };
        // A block that left the page while someone typed in it shows as a
        // paragraph, and so does a cell outside a table; until it is made
        // more than that, it stays so.
        let shown_as = shown.map_or("", |block| block.kind.as_str());
        let plain = [shown_as, want.kind.as_str()] == ["paragraph"; 2] && !want.runs().is_empty();
        let stays = plain && (gone || kind == "table" || vocab::is_part(&kind));
        if !stays {
            if gone {
                data.delete(GONE)?;
            }
            let now = match self.spec.holds(&kind) {
                Some(_) => kind.as_str(),
                None => "paragraph",
            };
            if now != want.kind {
                data.insert(TYPE, want.kind.as_str())?;
            }
            self.attrs(id, want, &data)?;
        }
        if shown_as == "table" && want.kind != "table" {
            // What its rows and columns say themselves showed after it, and
            // would show in it now.
            self.empty_parts(id)?;
        }
        match (&want.body, self.spec.holds(&want.kind)) {
            (Body::Blocks(_), Some(Holds::Table)) => self.table(id, shown, want),
            (Body::Text(runs), Some(holds)) => self.text(id, holds, runs),
            (Body::Blocks(children), _) => {
                // A table's own text is no part of what it shows, so a list
                // is laid out anew, even an empty one.
                let have = shown.filter(|block| block.kind != "table");
                let have = have.and_then(|block| match &block.body {
                    Body::Blocks(children) => Some(children.as_slice()),
                    _ => None,
                });
                self.list(Some(id), have, children)
            }
            // What it said as a block of another type is no block's now.
            _ if laid || shown_as != want.kind => self.empty(id),
            _ => Ok(()),
        }
    }

    // table makes a node read as a table. Its columns and its rows are one
    // list, the columns first. Its cells are never laid out: a cell's place
    // is its row and the column it names, so a row or a column that moves is
    // one node's move.
    fn table(&mut self, id: TreeID, have: Option<&Block>, want: &Block) -> LoroResult<()> {
        let parts = want.children();
        let ids: Vec<Option<TreeID>> = parts.iter().map(|part| self.named(part)).collect();
        let have = have.filter(|have| have.kind == "table");
        let have = have.map_or(&[][..], Block::children);
        if !parts.is_empty() {
            self.leave_hidden(id, have, parts)?;
        }
        let stays = have.len() == parts.len()
            && have
                .iter()
                .zip(parts)
                .all(|(have, want)| have.id == want.id)
            && ids.iter().all(Option::is_some);
        let laid = match stays {
            true => ids.iter().flatten().copied().collect(),
            false => self.lay_out(Some(id), parts, &ids)?,
        };
        let mut columns = Vec::new();
        let mut rows = Vec::new();
        for ((part, laid), named) in parts.iter().zip(laid).zip(ids) {
            self.empty(laid)?;
            match part.kind.as_str() {
                "tableColumn" => columns.push((laid, named.is_none(), part)),
                _ => rows.push((laid, named.is_none(), part)),
            }
        }
        self.empty(id)?;
        self.empty_parts(id)?;
        let says = |cell: Option<&Block>| cell.is_some_and(|cell| !cell.runs().is_empty());
        for (at, (column, _, part)) in columns.iter().enumerate() {
            let typed = rows.iter().any(|(_, _, row)| says(row.children().get(at)));
            self.part(*column, part, typed)?;
        }
        for (row, new, part) in rows {
            let typed = part.children().iter().any(|cell| says(Some(cell)));
            self.part(row, part, typed)?;
            for (cell, (column, new_column, _)) in part.children().iter().zip(&columns) {
                self.cell(row, *column, new || *new_column, cell)?;
            }
        }
        Ok(())
    }

    // leave_hidden takes out the rows and columns of a table that would show
    // beside the ones the document wants, though it did not show them before:
    // columns without a row, rows without a column, and the columns past the
    // last a table may show, once there are fewer. What is typed in their
    // cells shows after the table, and the document has it there or not.
    fn leave_hidden(&mut self, id: TreeID, have: &[Block], want: &[Block]) -> LoroResult<()> {
        let is_column = |part: &&Block| part.kind == "tableColumn";
        let full = want.iter().filter(is_column).count() >= MAX_COLUMNS;
        let hides = |kind: &str| match kind {
            "tableColumn" => !full,
            "tableRow" => have.is_empty(),
            _ => false,
        };
        for part in self.held.children(id).to_vec() {
            let node = self.held.nodes.get(&part);
            let hidden = node.is_some_and(|node| !node.gone && hides(&node.kind));
            if hidden && !self.shown.contains_key(&part) && !self.wanted.contains(&part) {
                self.leave_one(part)?;
            }
        }
        Ok(())
    }

    // part gives a row or a column its type and its attributes. One that left
    // while someone typed in it stays as it is while a cell of it holds text.
    fn part(&mut self, id: TreeID, want: &Block, typed: bool) -> LoroResult<()> {
        let data = self.tree.get_meta(id)?;
        let shown = self.shown.get(&id);
        let stays = typed && shown.is_some_and(|shown| shown.kind == want.kind);
        let (gone, other) = match self.held.nodes.get(&id) {
            Some(node) => (node.gone, node.kind != want.kind),
            None => (false, false),
        };
        if gone && !stays {
            data.delete(GONE)?;
        }
        if other {
            data.insert(TYPE, want.kind.as_str())?;
        }
        self.attrs(id, want, &data)
    }

    // cell makes the cell at a row and a column of a table say what the
    // document does. `new` says the row or the column is made in this write,
    // whose cells are all made with it, so that two people who type in one of
    // them type in the same.
    fn cell(&mut self, row: TreeID, column: TreeID, new: bool, want: &Block) -> LoroResult<()> {
        let runs = want.runs();
        let there = self.cells.get(&(row, column)).cloned().unwrap_or_default();
        let first = self.held.first(&there);
        let mut named = self.named(want);
        if named.is_none() {
            let shown = first.filter(|first| !self.wanted.contains(first));
            let same = |id: &TreeID| self.shown.get(id).is_some_and(|cell| cell.runs() == runs);
            match shown {
                // One that a reader made up is no cell to write.
                None if runs.is_empty() && !new => return Ok(()),
                Some(shown) if same(&shown) => {
                    self.seen.insert(shown);
                    named = Some(shown);
                }
                _ => {}
            }
        }
        let last = self.siblings(Some(row)).len();
        let id = match named {
            Some(id) => id,
            None => {
                let id = self.tree.create_at(TreeParentId::Node(row), last)?;
                self.start(id, Some(row), want)?;
                self.siblings(Some(row)).push(id);
                id
            }
        };
        let (gone, other, parent, names) = match self.held.nodes.get(&id) {
            Some(node) => {
                let names = node.column.as_deref() == Some(&column.to_string());
                (node.gone, node.kind != want.kind, node.parent, names)
            }
            None => (false, false, None, false),
        };
        let data = self.tree.get_meta(id)?;
        if parent != Some(row) {
            self.tree.mov_to(id, TreeParentId::Node(row), last)?;
            self.leave(id, Some(row));
            self.siblings(Some(row)).push(id);
        }
        if !names {
            data.insert(COLUMN, column.to_string())?;
        }
        if other {
            data.insert(TYPE, want.kind.as_str())?;
        }
        // The cell that was shown here shows the others' text with its own.
        let shown = first == Some(id);
        if gone && !shown {
            data.delete(GONE)?;
        }
        let others = |cell: &TreeID| *cell == id || !self.wanted.contains(cell);
        let says = match shown {
            true => self.held.said(there.into_iter().filter(others)),
            false => self.held.words(id),
        };
        if says != runs {
            return self.text(id, Holds::Inline, runs);
        }
        if shown {
            self.whole.insert(id);
        }
        Ok(())
    }

    fn attrs(&mut self, id: TreeID, want: &Block, data: &LoroMap) -> LoroResult<()> {
        let none = Map::new();
        let stored = self.held.nodes.get(&id).map_or(&none, |node| &node.attrs);
        let shown = Block {
            id: None,
            kind: want.kind.clone(),
            attrs: shown_attrs(&want.kind, stored, self.spec),
            body: Body::Nothing,
        };
        for name in self.spec.attr_names(&want.kind) {
            if shown.attr(name, self.spec) == want.attr(name, self.spec) {
                continue;
            }
            let key = format!("{ATTR}{name}");
            match want.attrs.get(name) {
                Some(value) => data.insert(&key, to_loro(value))?,
                None => data.delete(&key)?,
            }
        }
        Ok(())
    }

    // empty clears a node's text, which its document shows elsewhere or not
    // at all. It is cleared as it is held too: a block may yet be written to
    // the node, such as a cell that names a column's id.
    fn empty(&mut self, id: TreeID) -> LoroResult<()> {
        let held = self.held.nodes.get_mut(&id);
        let held = held.map(|node| std::mem::take(&mut node.text));
        if held.is_none_or(|text| text.iter().all(|run| run.text.is_empty())) {
            return Ok(());
        }
        let text = text_of(&self.tree.get_meta(id)?)?;
        match text.len_unicode() {
            0 => Ok(()),
            len => text.delete(0, len),
        }
    }

    // text makes a block's text the runs the document gives it: the letters
    // by a diff, then the marks where they differ.
    fn text(&self, id: TreeID, holds: Holds, want: &[Inline]) -> LoroResult<()> {
        let held = self.held.nodes.get(&id).map_or(&[][..], |node| &node.text);
        if shown_runs(held, holds) == want {
            return Ok(());
        }
        let text = text_of(&self.tree.get_meta(id)?)?;
        let mut wanted: Vec<Unit> = Vec::new();
        let mut marks: Vec<&Marks> = Vec::new();
        for run in want {
            match &run.piece {
                Piece::Text(text) => wanted.extend(text.chars().map(Unit::Char)),
                atom => wanted.push(Unit::Atom(atom.clone())),
            }
            marks.resize(wanted.len(), &run.marks);
        }
        let (now, _) = shown_units(held, holds);
        letters(&text, &now, &wanted)?;
        let held = runs_of(&text);
        let (now, run_marks) = shown_units(&held, holds);
        if now.len() != wanted.len() {
            return Ok(());
        }
        let keys: std::collections::BTreeSet<&MarkKey> = run_marks
            .iter()
            .chain(want.iter().map(|run| &run.marks))
            .flat_map(BTreeMap::keys)
            .collect();
        for key in keys {
            let mut i = 0;
            while i < now.len() {
                let have = run_marks[now[i].run].get(key);
                let want = marks[i].get(key);
                if have == want {
                    i += 1;
                    continue;
                }
                let from = i;
                while i < now.len()
                    && marks[i].get(key) == want
                    && run_marks[now[i].run].get(key) != want
                {
                    i += 1;
                }
                let range = now[from].at..now[i - 1].at + 1;
                match want {
                    Some(attrs) => {
                        text.mark(range, &key.loro(), to_loro(&Value::Object(attrs.clone())))?;
                    }
                    None => text.unmark(range, &key.loro())?,
                }
            }
        }
        Ok(())
    }
}

fn text_of(data: &LoroMap) -> LoroResult<LoroText> {
    match data.get(TEXT) {
        Some(ValueOrContainer::Container(Container::Text(text))) => Ok(text),
        _ => data.insert_container(TEXT, LoroText::new()),
    }
}

// letters makes a text's characters the ones given, from the last change to
// the first, so an earlier place stays where it was.
fn letters(text: &LoroText, now: &[Shown], want: &[Unit]) -> LoroResult<()> {
    let shown: Vec<Unit> = now.iter().map(|shown| shown.unit.clone()).collect();
    let word = |unit: &Unit| matches!(unit, Unit::Char(c) if c.is_alphanumeric());
    for change in diff::text_changes(&shown, want, word).iter().rev() {
        let at = match change.old.start.checked_sub(1) {
            _ if !change.old.is_empty() => now[change.old.start].at,
            Some(before) => now[before].at + 1,
            None => 0,
        };
        // What the text holds and does not show between them stays.
        let mut end = change.old.end;
        while end > change.old.start {
            let mut start = end - 1;
            while start > change.old.start && now[start - 1].at + 1 == now[start].at {
                start -= 1;
            }
            text.delete(now[start].at, end - start)?;
            end = start;
        }
        let units = &want[change.new.clone()];
        if units.is_empty() {
            continue;
        }
        let written: String = units
            .iter()
            .map(|unit| match unit {
                Unit::Char(c) => *c,
                Unit::Atom(_) => ATOM,
            })
            .collect();
        text.insert(at, &written)?;
        for (i, unit) in units.iter().enumerate() {
            if let Unit::Atom(Piece::Atom { kind, attrs }) = unit {
                let value = serde_json::json!({ "type": kind, "attrs": attrs });
                text.mark(at + i..at + i + 1, ATOM_MARK, to_loro(&value))?;
            }
        }
    }
    Ok(())
}

/// The blocks that left the document.
pub fn gone(tree: &LoroTree) -> HashSet<TreeID> {
    let nodes = Tree::load(tree).nodes;
    let left = nodes.into_iter().filter(|(_, node)| node.gone);
    left.map(|(id, _)| id).collect()
}

/// Deletes blocks that left the document for good: gone, empty, and with no
/// block inside that stays. It takes those `long` names alone, which had left
/// by the time a draft's history starts at, so a block somebody just deleted
/// is still there for their undo. A part of a table goes with the row, the
/// column or the table it was in, gone itself or not: somebody who added a
/// column while the row left made a cell in it. What a table shows stays, for
/// somebody may be typing in it. It answers how many, at most `most`. Only
/// the server does this, when it cuts a draft's history: no edit based on a
/// time before the cut is taken after it (#1348).
pub fn purge(tree: &LoroTree, long: &HashSet<TreeID>, most: usize) -> LoroResult<usize> {
    let held = Tree::load(tree);
    let shown = held.shown_in_tables();
    // A parent is listed before what it holds, so the last come first.
    let mut deleted: HashSet<TreeID> = HashSet::new();
    let mut order: Vec<TreeID> = Vec::with_capacity(held.nodes.len());
    let mut open: Vec<TreeID> = held.roots.clone();
    while let Some(id) = open.pop() {
        order.push(id);
        open.extend(held.children(id));
    }
    for id in order.into_iter().rev() {
        if deleted.len() >= most {
            break;
        }
        let Some(node) = held.nodes.get(&id) else {
            continue;
        };
        let bare = node.text.iter().all(|run| run.text.is_empty())
            && node.children.iter().all(|child| deleted.contains(child));
        if bare && !shown.contains(&id) && held.has_left(id, long) {
            tree.delete(id)?;
            deleted.insert(id);
        }
    }
    Ok(deleted.len())
}
