//! The edits an operation makes to a document by a block's id, a heading or
//! its words (#1348), and the marks of a comment. Each is made to a document
//! read from a draft, which the tree's writer then turns into the smallest
//! edit of the draft; a block that stays keeps its id throughout.

use std::collections::HashSet;

use serde_json::Map;

use crate::adopt::adopt;
use crate::derive;
use crate::diff;
use crate::model::{self, Block, Body, Doc, Inline, MarkKey, Marks, Piece};
use crate::vocab::{self, Holds, Spec};

/// Where a block goes.
#[derive(Clone, Debug, PartialEq)]
pub enum Place {
    Start,
    End,
    Before(String),
    After(String),
    /// Last in a block that holds blocks.
    Into(String),
}

/// One edit.
#[derive(Clone, Debug, PartialEq)]
pub enum Edit {
    Insert {
        blocks: Vec<Block>,
        place: Place,
    },
    Replace {
        block: String,
        with: Vec<Block>,
    },
    /// The blocks from a heading, named by its words or its id, to the next
    /// of its level or above.
    ReplaceSection {
        heading: String,
        with: Vec<Block>,
    },
    ReplaceText {
        text: String,
        with: String,
        block: Option<String>,
    },
    Delete {
        block: String,
    },
    Move {
        block: String,
        place: Place,
    },
    SetDocument {
        blocks: Vec<Block>,
    },
}

/// Why an edit cannot be made.
#[derive(Clone, Debug, PartialEq, Eq)]
pub enum Refusal {
    /// The document has no block of this id.
    NoBlock(String),
    /// A block that holds no blocks takes none.
    HoldsNone(String),
    /// A block cannot go beside or into itself.
    IntoItself(String),
    /// No heading, or no text, says this.
    NoText(String),
    /// More than one does.
    ManyTexts(String, usize),
    /// The words a comment is about are not there any more.
    QuoteChanged,
}

/// A place in a block's text, in Unicode code points of the text its draft
/// holds: an atom, a line break or a mention, is one. The browser package
/// makes them (`comments.ts`).
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Point {
    pub block: String,
    pub offset: usize,
}

type Path = Vec<usize>;

fn find(blocks: &[Block], wanted: &impl Fn(&Block) -> bool) -> Option<Path> {
    for (at, block) in blocks.iter().enumerate() {
        if wanted(block) {
            return Some(vec![at]);
        }
        if let Some(mut path) = find(block.children(), wanted) {
            path.insert(0, at);
            return Some(path);
        }
    }
    None
}

impl Doc {
    fn path(&self, id: &str) -> Result<Path, Refusal> {
        find(&self.blocks, &|block| block.id.as_deref() == Some(id))
            .ok_or_else(|| Refusal::NoBlock(id.to_owned()))
    }

    fn at(&self, path: &[usize]) -> Option<&Block> {
        let (last, parents) = path.split_last()?;
        let siblings = parents
            .iter()
            .try_fold(self.blocks.as_slice(), |blocks, at| {
                blocks.get(*at).map(Block::children)
            })?;
        siblings.get(*last)
    }

    // list is a parent's blocks, and its type; the document's for no parent.
    fn list(&mut self, parent: &[usize]) -> Option<(&mut Vec<Block>, Option<&str>)> {
        let mut blocks = &mut self.blocks;
        let mut kind = None;
        for at in parent {
            let block = blocks.get_mut(*at)?;
            kind = Some(block.kind.as_str());
            let Body::Blocks(children) = &mut block.body else {
                return None;
            };
            blocks = children;
        }
        Some((blocks, kind))
    }

    /// Makes one edit. A refused one leaves the document half made, so its
    /// caller keeps the one before it.
    pub fn apply(&mut self, edit: Edit, spec: &Spec) -> Result<(), Refusal> {
        match edit {
            Edit::Insert { mut blocks, place } => {
                forget_ids(&mut blocks, &HashSet::new());
                self.insert(blocks, &place, spec)
            }
            Edit::Replace { block, with } => {
                let path = self.path(&block)?;
                self.splice(&path, 1, with, spec);
                Ok(())
            }
            Edit::ReplaceSection { heading, with } => self.section(&heading, with, spec),
            Edit::ReplaceText { text, with, block } => {
                self.replace_text(&text, &with, block.as_deref())
            }
            Edit::Delete { block } => {
                let path = self.path(&block)?;
                self.take(&path);
                Ok(())
            }
            Edit::Move { block, place } => {
                let path = self.path(&block)?;
                let beside = match &place {
                    Place::Before(id) | Place::After(id) | Place::Into(id) => Some(id),
                    Place::Start | Place::End => None,
                };
                if let Some(id) = beside {
                    if self.path(id)?.starts_with(&path) {
                        return Err(Refusal::IntoItself(block));
                    }
                }
                // A block of no type keeps its place until it stands in the
                // new one, and goes with the list it was the last item of.
                let (at, parent) = path.split_last().map_or((0, &[][..]), |(at, up)| (*at, up));
                let gap = Block::new("", Body::Nothing);
                let moved = self
                    .list(parent)
                    .and_then(|(list, _)| list.get_mut(at))
                    .map(|block| std::mem::replace(block, gap));
                self.insert(moved.into_iter().collect(), &place, spec)?;
                if let Some(gap) = find(&self.blocks, &|block| block.kind.is_empty()) {
                    self.take(&gap);
                }
                Ok(())
            }
            Edit::SetDocument { mut blocks } => {
                adopt(&self.blocks, &mut blocks, spec);
                self.blocks = fitted(None, blocks);
                Ok(())
            }
        }
    }

    fn insert(&mut self, blocks: Vec<Block>, place: &Place, spec: &Spec) -> Result<(), Refusal> {
        let (parent, at) = match place {
            Place::Start => (Vec::new(), 0),
            Place::End => (Vec::new(), usize::MAX),
            Place::Before(id) | Place::After(id) => {
                let mut path = self.path(id)?;
                let at = path.pop().unwrap_or_default();
                (path, at + usize::from(matches!(place, Place::After(_))))
            }
            Place::Into(id) => {
                let path = self.path(id)?;
                let kind = self.at(&path).map_or("", |block| block.kind.as_str());
                if !spec.holds(kind).is_some_and(Holds::blocks) {
                    return Err(Refusal::HoldsNone(id.clone()));
                }
                (path, usize::MAX)
            }
        };
        if let Some((list, kind)) = self.list(&parent) {
            let blocks = fitted(kind.map(str::to_owned).as_deref(), blocks);
            let at = at.min(list.len());
            list.splice(at..at, blocks);
        }
        Ok(())
    }

    // splice puts blocks in the place of some of a list. Those that name no
    // id take the ones of the blocks they stand for.
    fn splice(&mut self, first: &[usize], count: usize, mut with: Vec<Block>, spec: &Spec) {
        let Some((at, parent)) = first.split_last() else {
            return;
        };
        let Some((list, kind)) = self.list(parent) else {
            return;
        };
        let end = (*at + count).min(list.len());
        let mut known = HashSet::new();
        for block in &list[*at..end] {
            block.walk(&mut |block| known.extend(block.id.clone()));
        }
        forget_ids(&mut with, &known);
        let kind = kind.map(str::to_owned);
        let mut with = fitted(kind.as_deref(), with);
        adopt(&list[*at..end], &mut with, spec);
        list.splice(*at..end, with);
        if list.is_empty() && kind.as_deref().is_some_and(is_list) {
            self.take(parent);
        }
    }

    // take takes a block out, and the list it was the last item of.
    fn take(&mut self, path: &[usize]) {
        let Some((at, parent)) = path.split_last() else {
            return;
        };
        let Some((list, kind)) = self.list(parent) else {
            return;
        };
        if *at < list.len() {
            list.remove(*at);
        }
        if list.is_empty() && kind.is_some_and(is_list) {
            self.take(parent);
        }
    }

    fn section(&mut self, heading: &str, with: Vec<Block>, spec: &Spec) -> Result<(), Refusal> {
        let words = heading.trim_start_matches('#').trim();
        let named = |block: &Block| block.id.as_deref() == Some(heading);
        let says =
            |block: &Block| block.kind == "heading" && derive::text_of_block(block).trim() == words;
        let path = match find(&self.blocks, &named) {
            Some(path) => path,
            None => {
                let mut count = 0;
                self.walk(&mut |block| count += usize::from(says(block)));
                if count > 1 {
                    return Err(Refusal::ManyTexts(heading.to_owned(), count));
                }
                find(&self.blocks, &says).ok_or_else(|| Refusal::NoText(heading.to_owned()))?
            }
        };
        let level = |block: &Block| {
            let is = block.kind == "heading";
            is.then(|| block.attr("level", spec).as_ref().and_then(vocab::whole))
                .flatten()
        };
        let Some(top) = self.at(&path).and_then(level) else {
            return Err(Refusal::NoText(heading.to_owned()));
        };
        let ends = |block: &Block| level(block).is_some_and(|level| level <= top);
        // Content that starts with a heading of its own takes the place of
        // the heading too.
        let whole = with.first().is_some_and(ends);
        let (at, parent) = path.split_last().map_or((0, &[][..]), |(at, up)| (*at, up));
        let after = self.list(parent).map_or(0, |(list, _)| {
            let rest = &list[at + 1..];
            rest.iter().position(ends).unwrap_or(rest.len())
        });
        let mut first = path.clone();
        if let (false, Some(last)) = (whole, first.last_mut()) {
            *last += 1;
        }
        self.splice(&first, after + usize::from(whole), with, spec);
        Ok(())
    }

    fn replace_text(&mut self, text: &str, with: &str, only: Option<&str>) -> Result<(), Refusal> {
        let within = match only {
            Some(id) => Some(self.path(id)?),
            None => None,
        };
        let wanted: Vec<char> = text.chars().collect();
        let mut hits: Vec<(Path, usize)> = Vec::new();
        texts(&self.blocks, &mut Vec::new(), &mut |path, block| {
            if within
                .as_ref()
                .is_some_and(|within| !path.starts_with(within))
            {
                return;
            }
            let shown: Vec<Option<char>> = units(block.runs())
                .iter()
                .map(|(unit, _)| unit.shows())
                .collect();
            hits.extend(
                places(&shown, &wanted)
                    .into_iter()
                    .map(|at| (path.to_vec(), at)),
            );
        });
        let (path, at) = match hits.as_slice() {
            [hit] => hit.clone(),
            [] => return Err(Refusal::NoText(text.to_owned())),
            many => return Err(Refusal::ManyTexts(text.to_owned(), many.len())),
        };
        let Some((at_block, parent)) = path.split_last() else {
            return Ok(());
        };
        let Some(block) = self
            .list(parent)
            .and_then(|(list, _)| list.get_mut(*at_block))
        else {
            return Ok(());
        };
        let code = block.kind == "codeBlock";
        let units = units(block.runs());
        let new: Vec<Unit> = with
            .chars()
            .filter(|c| vocab::shows(*c))
            .map(|c| match c {
                '\n' if !code => Unit::Atom(line_break()),
                c => Unit::Char(c),
            })
            .collect();
        let old: Vec<Unit> = units[at..at + wanted.len()]
            .iter()
            .map(|(unit, _)| unit.clone())
            .collect();
        let word = |unit: &Unit| matches!(unit, Unit::Char(c) if c.is_alphanumeric());
        // What stays keeps its marks, and what is new takes those of the
        // words it is written over.
        let mut out: Vec<(Unit, &Marks)> = units[..at].to_vec();
        let mut from = 0;
        for change in diff::text_changes(&old, &new, word) {
            out.extend(units[at + from..at + change.old.start].iter().cloned());
            let over = at + change.old.start.min(wanted.len() - 1);
            let marks = units[over].1;
            out.extend(new[change.new].iter().map(|unit| (unit.clone(), marks)));
            from = change.old.end;
        }
        out.extend(units[at + from..].iter().cloned());
        let runs = runs_of(out);
        block.body = Body::Text(runs);
        Ok(())
    }

    // text_path is the path of a block's text: the block, or, for one that
    // holds blocks, the paragraph its own text is shown as, which has no id.
    fn text_path(&self, id: &str) -> Result<Path, Refusal> {
        let mut path = self.path(id)?;
        let stray = self
            .at(&path)
            .and_then(|block| block.children().first())
            .is_some_and(|first| first.id.is_none() && matches!(first.body, Body::Text(_)));
        if stray {
            path.push(0);
        }
        Ok(path)
    }

    /// Marks the words between two places as what a comment's thread is
    /// about, when they are still the words quoted. The quote is the text
    /// the range derives to: a line break is a new line, a mention nothing,
    /// and each text block from the one end to the other has a line, one
    /// with no text an empty line. A range over a mention alone has an
    /// empty quote.
    pub fn annotate(
        &mut self,
        thread: &str,
        from: &Point,
        to: &Point,
        quote: &str,
    ) -> Result<(), Refusal> {
        let (first, last) = (self.text_path(&from.block)?, self.text_path(&to.block)?);
        let mut said: Vec<String> = Vec::new();
        let mut paths: Vec<(Path, usize, usize)> = Vec::new();
        texts(&self.blocks, &mut Vec::new(), &mut |path, block| {
            if path < first.as_slice() || path > last.as_slice() {
                return;
            }
            let units = units(block.runs());
            let end = if path == last { to.offset } else { usize::MAX };
            let end = end.min(units.len());
            let start = if path == first { from.offset } else { 0 };
            let within = units.get(start..end).unwrap_or(&[]);
            said.push(within.iter().filter_map(|(unit, _)| unit.shows()).collect());
            if !within.is_empty() {
                paths.push((path.to_vec(), start, end));
            }
        });
        if paths.is_empty() || said.join("\n") != quote {
            return Err(Refusal::QuoteChanged);
        }
        for (path, start, end) in paths {
            let Some((at, parent)) = path.split_last() else {
                continue;
            };
            let block = self.list(parent).and_then(|(list, _)| list.get_mut(*at));
            let Some(block) = block else {
                continue;
            };
            let mut runs = Vec::new();
            for (place, (unit, marks)) in units(block.runs()).into_iter().enumerate() {
                let mut marks = marks.clone();
                if (start..end).contains(&place) {
                    marks.insert(MarkKey::Comment(thread.to_owned()), Map::new());
                }
                push_unit(&mut runs, unit, &marks);
            }
            block.body = Body::Text(runs);
        }
        Ok(())
    }

    /// Takes a thread's marks away, and answers whether there were any.
    pub fn remove_annotation(&mut self, thread: &str) -> bool {
        fn within(blocks: &mut [Block], key: &MarkKey) -> bool {
            let mut any = false;
            for block in blocks {
                match &mut block.body {
                    Body::Text(runs) if runs.iter().any(|run| run.marks.contains_key(key)) => {
                        any = true;
                        let mut out = Vec::new();
                        for mut run in std::mem::take(runs) {
                            run.marks.remove(key);
                            match &run.piece {
                                Piece::Text(text) => model::push_text(&mut out, text, &run.marks),
                                Piece::Atom { .. } => out.push(run),
                            }
                        }
                        *runs = out;
                    }
                    Body::Blocks(children) => any |= within(children, key),
                    _ => {}
                }
            }
            any
        }
        within(&mut self.blocks, &MarkKey::Comment(thread.to_owned()))
    }
}

fn is_list(kind: &str) -> bool {
    matches!(kind, "bulletList" | "orderedList" | "taskList")
}

// forget_ids leaves a block the id of one it stands in the place of, and no
// other: an id is one block's.
fn forget_ids(blocks: &mut [Block], known: &HashSet<String>) {
    for block in blocks {
        block.id = block.id.take().filter(|id| known.contains(id));
        if let Body::Blocks(children) = &mut block.body {
            forget_ids(children, known);
        }
    }
}

// fitted is blocks as a parent takes them: a list takes the items of the
// lists among them, and any other block as an item; no other parent takes an
// item but in a list.
fn fitted(parent: Option<&str>, blocks: Vec<Block>) -> Vec<Block> {
    let item = match parent {
        Some("taskList") => Some("taskItem"),
        Some(kind) if is_list(kind) => Some("listItem"),
        _ => None,
    };
    let mut out: Vec<Block> = Vec::new();
    for block in blocks {
        match item {
            Some(item) => {
                let as_item = |mut block: Block| {
                    if block.kind != item {
                        block.attrs.clear();
                        item.clone_into(&mut block.kind);
                    }
                    block
                };
                if vocab::is_item(&block.kind) {
                    out.push(as_item(block));
                } else if is_list(&block.kind) {
                    if let Body::Blocks(items) = block.body {
                        out.extend(items.into_iter().map(as_item));
                    }
                } else {
                    out.push(Block::new(item, Body::Blocks(vec![block])));
                }
            }
            None if vocab::is_item(&block.kind) => {
                let list = match block.kind.as_str() {
                    "taskItem" => "taskList",
                    _ => "bulletList",
                };
                match out.last_mut() {
                    Some(Block {
                        id: None,
                        kind,
                        body: Body::Blocks(items),
                        ..
                    }) if kind == list => items.push(block),
                    _ => out.push(Block::new(list, Body::Blocks(vec![block]))),
                }
            }
            None => out.push(block),
        }
    }
    out
}

/// One character of a text, or an atom.
#[derive(Clone, Debug, PartialEq)]
enum Unit {
    Char(char),
    Atom(Piece),
}

impl Unit {
    // shows is the character a unit is in the derived text.
    fn shows(&self) -> Option<char> {
        match self {
            Unit::Char(c) => Some(*c),
            Unit::Atom(Piece::Atom { kind, .. }) if kind == "hardBreak" => Some('\n'),
            Unit::Atom(_) => None,
        }
    }
}

fn line_break() -> Piece {
    Piece::Atom {
        kind: "hardBreak".into(),
        attrs: Map::new(),
    }
}

fn units(runs: &[Inline]) -> Vec<(Unit, &Marks)> {
    let mut out = Vec::new();
    for run in runs {
        match &run.piece {
            Piece::Text(text) => out.extend(text.chars().map(|c| (Unit::Char(c), &run.marks))),
            atom => out.push((Unit::Atom(atom.clone()), &run.marks)),
        }
    }
    out
}

// places is each place a text stands in another, overlapping ones too, read
// once over (Knuth, Morris and Pratt): both may be long and repeat a letter.
fn places(text: &[Option<char>], wanted: &[char]) -> Vec<usize> {
    // For each start of the wanted text, how much of it also ends there.
    let mut back = vec![0; wanted.len()];
    let mut held = 0;
    for at in 1..wanted.len() {
        while held > 0 && wanted[at] != wanted[held] {
            held = back[held - 1];
        }
        held += usize::from(wanted[at] == wanted[held]);
        back[at] = held;
    }
    let mut out = Vec::new();
    held = 0;
    for (at, c) in text.iter().enumerate() {
        while held > 0 && (held == wanted.len() || *c != Some(wanted[held])) {
            held = back[held - 1];
        }
        held += usize::from(wanted.first().is_some() && *c == Some(wanted[held]));
        if held > 0 && held == wanted.len() {
            out.push(at + 1 - held);
        }
    }
    out
}

fn push_unit(runs: &mut Vec<Inline>, unit: Unit, marks: &Marks) {
    match unit {
        Unit::Char(c) => model::push_text(runs, c.encode_utf8(&mut [0; 4]), marks),
        Unit::Atom(piece) => runs.push(Inline {
            piece,
            marks: marks.clone(),
        }),
    }
}

fn runs_of(units: Vec<(Unit, &Marks)>) -> Vec<Inline> {
    let mut runs = Vec::new();
    for (unit, marks) in units {
        push_unit(&mut runs, unit, marks);
    }
    runs
}

// texts visits every text block with its path, in document order.
fn texts(blocks: &[Block], path: &mut Path, visit: &mut impl FnMut(&[usize], &Block)) {
    for (at, block) in blocks.iter().enumerate() {
        path.push(at);
        if matches!(block.body, Body::Text(_)) {
            visit(path, block);
        }
        texts(block.children(), path, visit);
        path.pop();
    }
}

#[cfg(test)]
mod tests {
    use super::places;

    #[test]
    fn a_text_is_found_at_every_place_it_stands() {
        // Every text of up to seven letters, with a mention among them, and
        // every wanted one of up to four.
        let words = |most: u32, letters: &[Option<char>]| {
            let mut all = vec![Vec::new()];
            let mut last = all.clone();
            for _ in 0..most {
                last = last
                    .iter()
                    .flat_map(|word: &Vec<Option<char>>| {
                        letters.iter().map(move |c| [&word[..], &[*c]].concat())
                    })
                    .collect();
                all.extend(last.iter().cloned());
            }
            all
        };
        let wanted = words(4, &[Some('a'), Some('b')]);
        for text in words(7, &[Some('a'), Some('b'), None]) {
            for wanted in &wanted {
                let each = 0..(text.len() + 1).saturating_sub(wanted.len().max(1));
                let want: Vec<usize> = each
                    .filter(|&at| !wanted.is_empty() && text[at..].starts_with(wanted))
                    .collect();
                let wanted: Vec<char> = wanted.iter().copied().flatten().collect();
                assert_eq!(places(&text, &wanted), want, "{wanted:?} in {text:?}");
            }
        }
    }
}
