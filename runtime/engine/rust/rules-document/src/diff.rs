//! The least change between two lists: Myers' algorithm, held to a number of
//! differences past which the middle counts as replaced, so no two values
//! cost more than their length times that number.

/// The most differences followed. Its square is the memory of the search.
const MOST: usize = 1000;

/// The pairs of places that match, rising in both lists.
pub fn matches<T: PartialEq>(a: &[T], b: &[T]) -> Vec<(usize, usize)> {
    let head = a.iter().zip(b).take_while(|(x, y)| x == y).count();
    let (rest_a, rest_b) = (&a[head..], &b[head..]);
    let tail = rest_a
        .iter()
        .rev()
        .zip(rest_b.iter().rev())
        .take_while(|(x, y)| x == y)
        .count();
    let (mid_a, mid_b) = (
        &rest_a[..rest_a.len() - tail],
        &rest_b[..rest_b.len() - tail],
    );
    let mut pairs: Vec<(usize, usize)> = (0..head).map(|i| (i, i)).collect();
    pairs.extend(
        middle(mid_a, mid_b)
            .into_iter()
            .map(|(i, j)| (i + head, j + head)),
    );
    pairs.extend((0..tail).map(|i| (a.len() - tail + i, b.len() - tail + i)));
    pairs
}

fn middle<T: PartialEq>(a: &[T], b: &[T]) -> Vec<(usize, usize)> {
    if a.is_empty() || b.is_empty() {
        return Vec::new();
    }
    let (n, m) = (a.len() as isize, b.len() as isize);
    let most = MOST.min(a.len() + b.len()) as isize;
    // furthest[k + most] is how far along `a` the path on diagonal k got.
    let mut furthest = vec![0_isize; (2 * most + 3) as usize];
    let at = |k: isize| (k + most + 1) as usize;
    let mut trace: Vec<Vec<isize>> = Vec::new();
    let mut end = None;
    'search: for d in 0..=most {
        trace.push(furthest[at(-d)..=at(d)].to_vec());
        for k in (-d..=d).step_by(2) {
            let down = k == -d || (k != d && furthest[at(k - 1)] < furthest[at(k + 1)]);
            let mut x = if down {
                furthest[at(k + 1)]
            } else {
                furthest[at(k - 1)] + 1
            };
            let mut y = x - k;
            while x < n && y < m && a[x as usize] == b[y as usize] {
                x += 1;
                y += 1;
            }
            furthest[at(k)] = x;
            if x >= n && y >= m {
                end = Some(d);
                break 'search;
            }
        }
    }
    let Some(last) = end else {
        return Vec::new();
    };
    let mut pairs = Vec::new();
    let (mut x, mut y) = (n, m);
    for d in (0..=last).rev() {
        // The row before step d holds diagonals -d..=d as they were then.
        let row = &trace[d as usize];
        let before = |k: isize| row[(k + d) as usize];
        let k = x - y;
        let (from_x, from_y) = if d == 0 {
            (0, 0)
        } else {
            let down = k == -d || (k != d && before(k - 1) < before(k + 1));
            let from_k = if down { k + 1 } else { k - 1 };
            (before(from_k), before(from_k) - from_k)
        };
        while x > from_x && y > from_y && a[(x - 1) as usize] == b[(y - 1) as usize] {
            x -= 1;
            y -= 1;
            pairs.push((x as usize, y as usize));
        }
        (x, y) = (from_x, from_y);
    }
    pairs.reverse();
    pairs
}

/// One change: the places of the old list that go, and those of the new one
/// that stand there instead.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Change {
    pub old: std::ops::Range<usize>,
    pub new: std::ops::Range<usize>,
}

/// The changes that make the old list the new one, by its matches.
pub fn changes(pairs: &[(usize, usize)], old: usize, new: usize) -> Vec<Change> {
    let mut out = Vec::new();
    let (mut i, mut j) = (0, 0);
    for &(x, y) in pairs.iter().chain([&(old, new)]) {
        if x > i || y > j {
            out.push(Change {
                old: i..x,
                new: j..y,
            });
        }
        (i, j) = (x + 1, y + 1);
    }
    out
}

/// The changes between two runs of units, found word by word and then
/// narrowed: a word changed in one letter changes that letter alone, and two
/// sentences that share stray letters are not woven together.
pub fn text_changes<T: PartialEq>(
    old: &[T],
    new: &[T],
    letter: impl Fn(&T) -> bool,
) -> Vec<Change> {
    let words = |units: &[T]| {
        let mut starts = Vec::new();
        for (i, unit) in units.iter().enumerate() {
            if i == 0 || !(letter(unit) && letter(&units[i - 1])) {
                starts.push(i);
            }
        }
        starts.push(units.len());
        starts
    };
    let (old_words, new_words) = (words(old), words(new));
    let old_slices: Vec<&[T]> = old_words.windows(2).map(|at| &old[at[0]..at[1]]).collect();
    let new_slices: Vec<&[T]> = new_words.windows(2).map(|at| &new[at[0]..at[1]]).collect();
    let pairs = matches(&old_slices, &new_slices);
    changes(&pairs, old_slices.len(), new_slices.len())
        .into_iter()
        .filter_map(|change| {
            let mut from = old_words[change.old.start]..old_words[change.old.end];
            let mut to = new_words[change.new.start]..new_words[change.new.end];
            while !from.is_empty() && !to.is_empty() && old[from.start] == new[to.start] {
                from.start += 1;
                to.start += 1;
            }
            while !from.is_empty() && !to.is_empty() && old[from.end - 1] == new[to.end - 1] {
                from.end -= 1;
                to.end -= 1;
            }
            (!from.is_empty() || !to.is_empty()).then_some(Change { old: from, new: to })
        })
        .collect()
}

/// The places of the longest rising run of a list, which a reorder leaves
/// where they are.
pub fn rising(values: &[usize]) -> Vec<usize> {
    let mut tails: Vec<usize> = Vec::new();
    let mut before: Vec<Option<usize>> = vec![None; values.len()];
    for (i, value) in values.iter().enumerate() {
        let at = tails.partition_point(|&t| values[t] < *value);
        before[i] = at.checked_sub(1).map(|p| tails[p]);
        if at == tails.len() {
            tails.push(i);
        } else {
            tails[at] = i;
        }
    }
    let mut out = Vec::new();
    let mut next = tails.last().copied();
    while let Some(i) = next {
        out.push(i);
        next = before[i];
    }
    out.reverse();
    out
}

#[cfg(test)]
mod tests {
    use super::*;

    fn applied(old: &str, new: &str) -> (String, usize) {
        let a: Vec<char> = old.chars().collect();
        let b: Vec<char> = new.chars().collect();
        let found = text_changes(&a, &b, |c| c.is_alphanumeric());
        let mut out = a.clone();
        let mut touched = 0;
        for change in found.iter().rev() {
            touched += change.old.len() + change.new.len();
            out.splice(change.old.clone(), b[change.new.clone()].iter().copied());
        }
        (out.into_iter().collect(), touched)
    }

    #[test]
    fn changes_make_the_new_text_and_touch_little() {
        for (old, new, most) in [
            ("", "", 0),
            ("", "abc", 3),
            ("abc", "", 3),
            ("Merging is hard.", "Merging is hard but tested.", 11),
            ("one two three", "one 2 three", 4),
            ("colour", "color", 1),
            ("a b c d", "a c b d", 4),
            ("🚀 go", "🚀🚀 go", 1),
        ] {
            let (got, touched) = applied(old, new);
            assert_eq!(got, new, "{old:?}");
            assert!(touched <= most, "{old:?} -> {new:?} touched {touched}");
        }
    }

    #[test]
    fn every_pair_of_short_lists_comes_out_as_the_new_one() {
        // Every list of up to five of two letters, against every other.
        let lists: Vec<Vec<char>> = (0..=5_u32)
            .flat_map(|len| {
                (0..2_u32.pow(len)).map(move |bits| {
                    (0..len)
                        .map(|i| if bits >> i & 1 == 1 { 'a' } else { ' ' })
                        .collect()
                })
            })
            .collect();
        for a in &lists {
            for b in &lists {
                let pairs = matches(a, b);
                assert!(pairs.windows(2).all(|p| p[0].0 < p[1].0 && p[0].1 < p[1].1));
                assert!(pairs.iter().all(|&(i, j)| a[i] == b[j]), "{a:?} {b:?}");
                let (old, new): (String, String) = (a.iter().collect(), b.iter().collect());
                assert_eq!(applied(&old, &new).0, new);
            }
        }
    }

    #[test]
    fn lists_with_nothing_in_common_cost_no_search() {
        let a: Vec<usize> = (0..20_000).collect();
        let b: Vec<usize> = (20_000..40_000).collect();
        assert!(matches(&a, &b).is_empty());
    }

    #[test]
    fn the_longest_rising_run_stays() {
        assert_eq!(rising(&[]), Vec::<usize>::new());
        assert_eq!(rising(&[0, 1, 2]), vec![0, 1, 2]);
        assert_eq!(rising(&[1, 2, 3, 0]), vec![0, 1, 2]);
        assert_eq!(rising(&[3, 0, 1, 2]), vec![1, 2, 3]);
    }
}
