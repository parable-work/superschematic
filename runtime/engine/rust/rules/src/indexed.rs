//! The wire order is the order a host answered in. Keep request positions
//! alongside that list so lookup never clones a request or its JSON fields.

use std::borrow::Cow;
use std::collections::HashMap;
use std::fmt;
use std::hash::{BuildHasher, Hash};
use std::ops::{Deref, DerefMut};
use std::sync::OnceLock;

use serde::{Deserialize, Serialize};

use crate::reads::{Answered, ReadRequest};

// The short lists in a single-row operation need no allocation for a map.
const INDEX_AT: usize = 8;

// Each hash normally has one position. Keep duplicates (including on the
// wire) and collisions in insertion order. A hash alone never answers a read.
struct Positions {
    first: usize,
    more: Vec<usize>,
}

#[derive(Default)]
struct Index(HashMap<u64, Positions>);

impl Index {
    fn add<K: Hash>(&mut self, request: &K, at: usize) {
        self.0
            .entry(self.0.hasher().hash_one(request))
            .and_modify(|positions| positions.more.push(at))
            .or_insert_with(|| Positions {
                first: at,
                more: Vec::new(),
            });
    }
}

/// A request log with a lazy, non-serialized lookup index. Use
/// `reads: vec![...].into()` in Rust struct literals. The wire value
/// remains an array. Borrowing the vector mutably drops the index, so
/// direct edits, even replacements of the same length, are safe.
#[derive(Serialize, Deserialize)]
#[serde(transparent)]
pub struct IndexedReads<T> {
    values: Vec<T>,
    #[serde(skip)]
    index: OnceLock<Index>,
}

impl<T> IndexedReads<T> {
    fn position<K: Hash + Eq>(
        &self,
        request: &K,
        key: fn(&T) -> &K,
        eligible: impl Fn(&T) -> bool,
    ) -> Option<usize> {
        let matches = |entry: &T| key(entry) == request && eligible(entry);
        if self.values.len() < INDEX_AT {
            return self.values.iter().position(matches);
        }
        let index = self.index.get_or_init(|| {
            let mut index = Index::default();
            for (at, entry) in self.values.iter().enumerate() {
                index.add(key(entry), at);
            }
            index
        });
        let positions = index.0.get(&index.0.hasher().hash_one(request))?;
        std::iter::once(positions.first)
            .chain(positions.more.iter().copied())
            .find(|&at| matches(&self.values[at]))
    }

    fn append_indexed<K: Hash>(&mut self, entry: T, key: fn(&T) -> &K) {
        if let Some(index) = self.index.get_mut() {
            index.add(key(&entry), self.values.len());
        }
        self.values.push(entry);
    }
}

impl IndexedReads<Answered> {
    pub(crate) fn record(&mut self, entry: Answered) {
        let key: fn(&Answered) -> &ReadRequest = |known| &known.request;
        if let Some(at) = self.position(&entry.request, key, |_| true) {
            // Keep the original request, including its JSON member order.
            self.values[at].answer = entry.answer;
            self.values[at].held = entry.held;
        } else {
            self.append_indexed(entry, key);
        }
    }

    pub(crate) fn held(&self, request: &ReadRequest, locks: usize) -> Option<&Answered> {
        let at = self.position(request, |known| &known.request, |known| known.held >= locks)?;
        Some(&self.values[at])
    }
}

impl<K: Hash + Eq, V> IndexedReads<(K, V)> {
    /// Records an answer in place of the first for the same request.
    pub fn record(&mut self, request: K, answer: V) {
        if let Some(at) = self.position(&request, |(key, _)| key, |_| true) {
            self.values[at].1 = answer;
        } else {
            self.append_indexed((request, answer), |(key, _)| key);
        }
    }

    /// The first answer to the request, in recording order.
    pub fn answer_to(&self, request: &K) -> Option<&V> {
        let at = self.position(request, |(key, _)| key, |_| true)?;
        Some(&self.values[at].1)
    }
}

impl<T: Eq + Hash + Clone> IndexedReads<T> {
    /// Keep just the first occurrence of each pending request, in order.
    pub fn push_unique(&mut self, request: T) {
        self.insert_request(Cow::Owned(request));
    }

    pub(crate) fn ask(&mut self, request: &T) {
        self.insert_request(Cow::Borrowed(request));
    }

    fn insert_request(&mut self, request: Cow<'_, T>) {
        if self
            .position(request.as_ref(), |read| read, |_| true)
            .is_none()
        {
            self.append_indexed(request.into_owned(), |read| read);
        }
    }
}

impl<T> Default for IndexedReads<T> {
    fn default() -> Self {
        Vec::new().into()
    }
}

impl<T> From<Vec<T>> for IndexedReads<T> {
    fn from(values: Vec<T>) -> Self {
        Self {
            values,
            index: OnceLock::new(),
        }
    }
}

impl<T> From<IndexedReads<T>> for Vec<T> {
    fn from(reads: IndexedReads<T>) -> Self {
        reads.values
    }
}

impl<T> FromIterator<T> for IndexedReads<T> {
    fn from_iter<I: IntoIterator<Item = T>>(iter: I) -> Self {
        Vec::from_iter(iter).into()
    }
}

impl<T: Clone> Clone for IndexedReads<T> {
    fn clone(&self) -> Self {
        self.values.clone().into()
    }
}

impl<T: fmt::Debug> fmt::Debug for IndexedReads<T> {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        self.values.fmt(f)
    }
}

impl<T: PartialEq> PartialEq for IndexedReads<T> {
    fn eq(&self, other: &Self) -> bool {
        self.values == other.values
    }
}

impl<T> Deref for IndexedReads<T> {
    type Target = Vec<T>;

    fn deref(&self) -> &Self::Target {
        &self.values
    }
}

impl<T> DerefMut for IndexedReads<T> {
    fn deref_mut(&mut self) -> &mut Self::Target {
        self.index.take();
        &mut self.values
    }
}

impl<T> IntoIterator for IndexedReads<T> {
    type Item = T;
    type IntoIter = std::vec::IntoIter<T>;

    fn into_iter(self) -> Self::IntoIter {
        self.values.into_iter()
    }
}

impl<'a, T> IntoIterator for &'a IndexedReads<T> {
    type Item = &'a T;
    type IntoIter = std::slice::Iter<'a, T>;

    fn into_iter(self) -> Self::IntoIter {
        self.iter()
    }
}

impl<'a, T> IntoIterator for &'a mut IndexedReads<T> {
    type Item = &'a mut T;
    type IntoIter = std::slice::IterMut<'a, T>;

    fn into_iter(self) -> Self::IntoIter {
        self.iter_mut()
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::hash::Hasher;
    use std::sync::atomic::{AtomicUsize, Ordering};

    #[test]
    fn lookup_checks_only_candidates_and_resolves_collisions() {
        // Each hash covers two unequal requests. Count the actual structural
        // comparisons, independent of processor speed or build profile.
        static CHECKS: AtomicUsize = AtomicUsize::new(0);
        struct Key(usize);
        impl PartialEq for Key {
            fn eq(&self, other: &Self) -> bool {
                CHECKS.fetch_add(1, Ordering::Relaxed);
                self.0 == other.0
            }
        }
        impl Eq for Key {}
        impl Hash for Key {
            fn hash<H: Hasher>(&self, state: &mut H) {
                (self.0 / 2).hash(state);
            }
        }
        const ROWS: usize = 1024;
        let mut reads: IndexedReads<(Key, usize)> = IndexedReads::default();
        for i in 0..ROWS {
            reads.record(Key(i), i);
        }
        for i in (0..ROWS).rev() {
            assert_eq!(reads.answer_to(&Key(i)), Some(&i));
            reads.record(Key(i), i + 1);
            assert_eq!(reads.answer_to(&Key(i)), Some(&(i + 1)));
        }
        assert_eq!(reads.len(), ROWS);
        assert!(CHECKS.load(Ordering::Relaxed) < ROWS * 8);
    }

    #[test]
    fn missing_reads_keep_the_first_request_order() {
        let mut reads = IndexedReads::default();
        let expected: Vec<_> = (0..100)
            .map(|i| ReadRequest::row("Item", i.to_string()))
            .collect();
        for read in &expected {
            reads.ask(read);
        }
        for read in expected.iter().rev() {
            reads.push_unique(read.clone());
            reads.ask(read);
        }
        assert_eq!(&*reads, &expected);
    }
}
