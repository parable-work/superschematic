//! Which blocks of a document written without ids are which blocks of the
//! draft (#1348). An agent's Markdown and a script's JSON name no block, and
//! a block that is only taken for a new one loses what another person types
//! into it meanwhile. A block is found by equal content first, beside its
//! neighbours and then anywhere, and after that by its kind, in order,
//! between the blocks found.

use std::collections::{HashMap, HashSet, VecDeque};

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
// is like any other, and stands for none in particular.
fn text_digest(block: &Block, spec: &Spec) -> Option<u64> {
    (!block.runs().is_empty()).then(|| block.digest(spec))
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
                self.level(found.children(), children);
            }
        }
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
