//! Which blocks of a document written without ids are which blocks of the
//! draft (#1348). An agent's Markdown and a script's JSON name no block, and
//! a block that is only taken for a new one loses what another person types
//! into it meanwhile. A block is found by equal content first, beside its
//! neighbours and then anywhere, and after that by its kind, in order,
//! between the blocks found. In a table the columns are found first, by what
//! stands at their head, then the rows by what they say in those columns,
//! and a cell is the one at its row and column: another that says the same
//! is another cell.

use std::collections::hash_map::DefaultHasher;
use std::collections::{HashMap, HashSet, VecDeque};
use std::hash::{Hash, Hasher};

use crate::derive;
use crate::diff;
use crate::model::{Block, Body, Doc};
use crate::vocab::Spec;

struct Adopter<'h> {
    spec: &'h Spec,
    by_id: HashMap<&'h str, &'h Block>,
    used: HashSet<String>,
    /// The digests of texts that stand in both documents, whose blocks no
    /// other block takes the place of.
    shared: HashSet<u64>,
}

/// Gives each block of `want` that names no id the id of the block of `have`
/// it stands for, if there is one.
pub fn adopt(have: &[Block], want: &mut [Block], spec: &Spec) {
    let mut by_id = HashMap::new();
    for block in have {
        block.walk(&mut |block| {
            if let Some(id) = &block.id {
                by_id.insert(id.as_str(), block);
            }
        });
    }
    let mut used = HashSet::new();
    let mut unnamed = false;
    let mut written = HashSet::new();
    for block in want.iter() {
        block.walk(&mut |block| match &block.id {
            Some(id) => {
                used.insert(id.clone());
            }
            None => {
                unnamed = true;
                written.extend(text_digest(block, spec));
            }
        });
    }
    if !unnamed {
        return;
    }
    let mut free: Vec<(u64, &str)> = Vec::new();
    for block in have {
        block.walk(&mut |block| {
            if let (Some(id), Some(digest)) = (&block.id, text_digest(block, spec)) {
                if !used.contains(id) && written.contains(&digest) {
                    free.push((digest, id));
                }
            }
        });
    }
    let mut adopter = Adopter {
        spec,
        by_id,
        used,
        shared: free.iter().map(|(digest, _)| *digest).collect(),
    };
    adopter.level(have, want);
    // What stands elsewhere now: a block moved into another, or out of one.
    let mut left: HashMap<u64, VecDeque<&str>> = HashMap::new();
    for (digest, id) in free {
        if !adopter.used.contains(id) {
            left.entry(digest).or_default().push_back(id);
        }
    }
    if left.is_empty() {
        return;
    }
    for block in want {
        elsewhere(block, &mut left, spec);
    }
}

/// Gives the parts of a table that name no id the ids of those of the table
/// it was, though both are the same block.
pub(crate) fn adopt_table(have: &Block, want: &mut Block, spec: &Spec) {
    let mut used = HashSet::new();
    want.walk(&mut |part| used.extend(part.id.clone()));
    let mut adopter = Adopter {
        spec,
        by_id: HashMap::new(),
        used,
        shared: HashSet::new(),
    };
    if let Body::Blocks(parts) = &mut want.body {
        adopter.table(have.children(), parts);
    }
}

fn elsewhere(block: &mut Block, left: &mut HashMap<u64, VecDeque<&str>>, spec: &Spec) {
    if block.id.is_none() {
        if let Some(digest) = text_digest(block, spec) {
            block.id = left
                .get_mut(&digest)
                .and_then(VecDeque::pop_front)
                .map(str::to_owned);
        }
    }
    if let Body::Blocks(children) = &mut block.body {
        for child in children {
            elsewhere(child, left, spec);
        }
    }
}

// text_digest is a text block's digest when it holds any text: an empty one
// is like any other, and stands for none in particular. Nor does a cell,
// whose place says which it is.
fn text_digest(block: &Block, spec: &Spec) -> Option<u64> {
    let says = !block.runs().is_empty() && block.kind != "tableCell";
    says.then(|| block.digest(spec))
}

// columns is how many of a table's parts are columns, which come first.
fn columns(parts: &[Block]) -> usize {
    let mut parts = parts.iter();
    let row = parts.position(|part| part.kind != "tableColumn");
    row.unwrap_or(parts.len())
}

// class is what a block may become and stay itself: a paragraph a heading, a
// list one of another kind.
fn class(block: &Block) -> &str {
    match block.kind.as_str() {
        "paragraph" | "heading" | "codeBlock" => "text",
        "bulletList" | "orderedList" | "taskList" => "list",
        "listItem" | "taskItem" => "item",
        other => other,
    }
}

impl Adopter<'_> {
    fn free(&self, block: &Block) -> bool {
        !block.id.as_ref().is_some_and(|id| self.used.contains(id))
    }

    fn level(&mut self, have: &[Block], want: &mut [Block]) {
        // Each block of `want`'s place in `have`.
        let mut found: Vec<Option<usize>> = vec![None; want.len()];
        let places: HashMap<&str, usize> = have
            .iter()
            .enumerate()
            .filter_map(|(i, block)| Some((block.id.as_deref()?, i)))
            .collect();
        for (i, block) in want.iter().enumerate() {
            found[i] = block.id.as_deref().and_then(|id| places.get(id).copied());
        }
        let open: Vec<usize> = (0..want.len()).filter(|&i| want[i].id.is_none()).collect();
        let free: Vec<usize> = (0..have.len()).filter(|&i| self.free(&have[i])).collect();
        let digests = |list: &[Block], at: &[usize]| -> Vec<u64> {
            at.iter().map(|&i| list[i].digest(self.spec)).collect()
        };
        for (i, j) in diff::matches(&digests(have, &free), &digests(want, &open)) {
            found[open[j]] = Some(free[i]);
        }
        self.by_kind(have, want, &mut found);
        for (block, place) in want.iter_mut().zip(found) {
            let mut stands_for = place.map(|i| &have[i]);
            if let Some(id) = &block.id {
                stands_for = self.by_id.get(id.as_str()).copied();
            } else if let Some(id) = stands_for.and_then(|found| found.id.as_ref()) {
                self.used.insert(id.clone());
                block.id = Some(id.clone());
            }
            if let (Some(found), Body::Blocks(children)) = (stands_for, &mut block.body) {
                match block.kind == "table" && found.kind == "table" {
                    true => self.table(found.children(), children),
                    false => self.level(found.children(), children),
                }
            }
        }
    }

    // table gives a table's parts the ids of the table's it stands for.
    fn table(&mut self, have: &[Block], want: &mut [Block]) {
        let (had_columns, had_rows) = have.split_at(columns(have));
        let (columns, rows) = want.split_at_mut(columns(want));
        let text = |row: Option<&Block>, at: usize| {
            let cell = row.and_then(|row| row.children().get(at));
            cell.map(|cell| derive::text_of_runs(cell.runs()))
        };
        let head = |rows: &[Block], count: usize| -> Vec<_> {
            (0..count).map(|at| text(rows.first(), at)).collect()
        };
        let (had, now) = (head(had_rows, had_columns.len()), head(rows, columns.len()));
        let columns_at = self.parts(had_columns, columns, &had, &now);
        let pairs: Vec<(usize, usize)> = columns_at
            .iter()
            .enumerate()
            .filter_map(|(at, had)| Some(((*had)?, at)))
            .collect();
        // A column that only stands where another did tells rows apart when it
        // says something that one said; if not, it is a new one in its place.
        let below = |rows: &[Block], at: usize| -> HashSet<String> {
            let rows = rows.iter().skip(1);
            rows.filter_map(|row| text(Some(row), at)).collect()
        };
        let telling: Vec<(usize, usize)> = pairs
            .iter()
            .filter(|(had_at, at)| {
                had[*had_at] == now[*at] || !below(had_rows, *had_at).is_disjoint(&below(rows, *at))
            })
            .copied()
            .collect();
        let said = |rows: &[Block], place: fn(&(usize, usize)) -> usize| -> Vec<u64> {
            let row = |row| {
                let mut hasher = DefaultHasher::new();
                let cells = telling.iter().map(place);
                cells.for_each(|at| text(Some(row), at).hash(&mut hasher));
                hasher.finish()
            };
            rows.iter().map(row).collect()
        };
        let (had, now) = (said(had_rows, |pair| pair.0), said(rows, |pair| pair.1));
        let rows_at = self.parts(had_rows, rows, &had, &now);
        for (row, had) in rows.iter_mut().zip(rows_at) {
            let (Some(had), Body::Blocks(cells)) = (had, &mut row.body) else {
                continue;
            };
            let had = had_rows[had].children();
            for (had_at, at) in &pairs {
                if let (Some(had), Some(cell)) = (had.get(*had_at), cells.get_mut(*at)) {
                    if cell.id.is_none() && self.free(had) {
                        cell.id.clone_from(&had.id);
                        self.used.extend(had.id.clone());
                    }
                }
            }
        }
    }

    // parts finds a table's columns, or its rows, among those it had: by id,
    // by what each says, and then in order between those found.
    fn parts<T: PartialEq>(
        &mut self,
        have: &[Block],
        want: &mut [Block],
        had: &[T],
        says: &[T],
    ) -> Vec<Option<usize>> {
        let ids = have.iter().enumerate();
        let ids: HashMap<&str, usize> = ids
            .filter_map(|(at, part)| Some((part.id.as_deref()?, at)))
            .collect();
        let named = |part: &Block| ids.get(part.id.as_deref()?).copied();
        let mut found: Vec<Option<usize>> = want.iter().map(named).collect();
        let open: Vec<usize> = (0..want.len()).filter(|&i| want[i].id.is_none()).collect();
        let free: Vec<usize> = (0..have.len()).filter(|&i| self.free(&have[i])).collect();
        let had: Vec<&T> = free.iter().map(|&i| &had[i]).collect();
        let says: Vec<&T> = open.iter().map(|&i| &says[i]).collect();
        for (i, j) in diff::matches(&had, &says) {
            found[open[j]] = Some(free[i]);
        }
        self.by_kind(have, want, &mut found);
        for (part, had) in want.iter_mut().zip(&found) {
            if let (None, Some(id)) = (&part.id, had.and_then(|had| have[had].id.clone())) {
                self.used.insert(id.clone());
                part.id = Some(id);
            }
        }
        found
    }

    // by_kind finds the blocks still open one of their class, in order, each
    // between the places its neighbours were found at.
    fn by_kind(&self, have: &[Block], want: &[Block], found: &mut [Option<usize>]) {
        let taken: HashSet<usize> = found.iter().flatten().copied().collect();
        let stands_elsewhere = |block: &Block| {
            text_digest(block, self.spec).is_some_and(|digest| self.shared.contains(&digest))
        };
        let mut next: Vec<usize> = vec![have.len(); want.len()];
        let mut upper = have.len();
        for i in (0..want.len()).rev() {
            next[i] = upper;
            upper = found[i].unwrap_or(upper);
        }
        // The places still open, by class: each is looked at once.
        let mut open: HashMap<&str, VecDeque<usize>> = HashMap::new();
        for (j, block) in have.iter().enumerate() {
            if !taken.contains(&j) && self.free(block) && !stands_elsewhere(block) {
                open.entry(class(block)).or_default().push_back(j);
            }
        }
        let mut from = 0;
        for i in 0..want.len() {
            if let Some(at) = found[i] {
                from = at + 1;
                continue;
            }
            if want[i].id.is_some() || stands_elsewhere(&want[i]) {
                continue;
            }
            let Some(places) = open.get_mut(class(&want[i])) else {
                continue;
            };
            while places.front().is_some_and(|&j| j < from) {
                places.pop_front();
            }
            if let Some(j) = places.front().copied().filter(|&j| j < next[i]) {
                places.pop_front();
                found[i] = Some(j);
                from = j + 1;
            }
        }
    }
}

impl Doc {
    /// Gives the blocks that name no id the ids of the blocks of another
    /// document they stand for.
    pub fn adopt(&mut self, have: &Doc, spec: &Spec) {
        adopt(&have.blocks, &mut self.blocks, spec);
    }
}
