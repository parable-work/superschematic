//! Order keys, as the version graph makes them (D137,
//! `runtime/versiongraph/rust/src/order.rs`): strings that sort between two
//! others, which Ordered (#1316) gives a table's rows so that a table that
//! later joins a version graph keeps its order.
//!
//! An order key is one or more characters of `0-9A-Za-z`, compared by its
//! bytes. Read as the digits of a base 62 fraction (`0` is 0, `z` is 61),
//! a key that is numerically below another is below it by its bytes too, so
//! the keys made here are fractions strictly between their bounds' values.
//! They never end in `0`. Two keys with one value (`A` and `A0`) have no
//! such fraction between them.
//!
//! `keys` is the version graph's, line for line, and the tests hold it to
//! the version graph's own vectors (`runtime/versiongraph/testdata/vectors/
//! order_keys_*.json`), so the two make one key from one pair of bounds.
//! `rearrange` is its `arrange` over a list of keys rather than a tree's
//! rows.
//!
//! `after` and `before` are Ordered's own: the key a row put at an end
//! takes. A key halfway to the end would halve what is left each time, a
//! character more every six rows, so a table that only ever appends would
//! hold keys as long as a sixth of its rows. They step instead: one unit
//! of [`STEP_DIGITS`] digits past the end, so the keys of rows appended one
//! after another stay that short for hundreds of millions of rows, and
//! only then fall back to the halfway key.

use std::cmp::Ordering;
use std::collections::BTreeSet;

const ALPHABET: &[u8; 62] = b"0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz";
const BASE: u64 = 62;

/// Whether a string is an order key: one or more characters of
/// `0-9A-Za-z`.
pub fn is_order_key(key: &str) -> bool {
    !key.is_empty() && key.bytes().all(|b| b.is_ascii_alphanumeric())
}

/// A key's digits, without trailing zeros: its value as a fraction.
fn digits(key: &str) -> Vec<u32> {
    let mut digits: Vec<u32> = key
        .bytes()
        .map(|b| match b {
            b'0'..=b'9' => u32::from(b - b'0'),
            b'A'..=b'Z' => u32::from(b - b'A') + 10,
            _ => u32::from(b - b'a') + 36,
        })
        .collect();
    while digits.last() == Some(&0) {
        digits.pop();
    }
    digits
}

/// `value` cut to `length` digits, zeros added where it is shorter.
fn floor(value: &[u32], length: usize) -> Vec<u32> {
    let mut out: Vec<u32> = value.iter().copied().take(length).collect();
    out.resize(length, 0);
    out
}

/// `a + b`, both big-endian base 62, as wide as `a`. The caller knows the
/// sum fits.
fn add(a: &[u32], b: &[u32]) -> Vec<u32> {
    let mut out = a.to_vec();
    let mut carry = 0;
    let mut addend = b.iter().rev();
    for digit in out.iter_mut().rev() {
        let sum = *digit + addend.next().copied().unwrap_or(0) + carry;
        *digit = sum % BASE as u32;
        carry = sum / BASE as u32;
    }
    out
}

/// `a - b`, both big-endian base 62 of one width, where `a >= b`.
fn subtract(a: &[u32], b: &[u32]) -> Vec<u32> {
    let mut out = a.to_vec();
    let mut borrow = 0;
    for (digit, less) in out.iter_mut().rev().zip(b.iter().rev()) {
        let take = less + borrow;
        if *digit >= take {
            *digit -= take;
            borrow = 0;
        } else {
            *digit = *digit + BASE as u32 - take;
            borrow = 1;
        }
    }
    out
}

/// `floor(a * by / over)`, with `by <= over`, as wide as `a`.
fn scale(a: &[u32], by: u64, over: u64) -> Vec<u32> {
    let mut product = vec![0u64; a.len()];
    let mut carry = 0u64;
    for (slot, digit) in product.iter_mut().rev().zip(a.iter().rev()) {
        let value = u64::from(*digit) * by + carry;
        *slot = value % BASE;
        carry = value / BASE;
    }
    // The carry out of the top digit is below `by`, and so below `over`: it
    // is the division's first remainder.
    let mut remainder = carry;
    let mut out = Vec::with_capacity(a.len());
    for digit in product {
        let value = remainder * BASE + digit;
        out.push((value / over) as u32);
        remainder = value % over;
    }
    out
}

/// Whether a big-endian base 62 number is at least `least`.
fn at_least(value: &[u32], least: u64) -> bool {
    let mut total = 0u64;
    for digit in value {
        total = total.saturating_mul(BASE).saturating_add(u64::from(*digit));
        if total >= least {
            return true;
        }
    }
    total >= least
}

fn render(digits: &[u32]) -> String {
    let mut end = digits.len();
    while end > 0 && digits[end - 1] == 0 {
        end -= 1;
    }
    digits[..end]
        .iter()
        .map(|digit| char::from(ALPHABET[*digit as usize]))
        .collect()
}

/// `count` keys strictly between `before` and `after` (the start and the
/// end when absent), evenly spread, each as short as it can be: the keys
/// are the `count` fractions that divide the gap evenly among those of the
/// fewest digits that hold that many, less their trailing zeros. `None`
/// when no fraction lies between the bounds: `after` is not above `before`,
/// or is `before` followed by zeros.
pub fn keys(before: Option<&str>, after: Option<&str>, count: usize) -> Option<Vec<String>> {
    if count == 0 {
        return Some(Vec::new());
    }
    let low = before.map(digits).unwrap_or_default();
    let high = after.map(digits);
    if let Some(high) = &high {
        if low.cmp(high) != Ordering::Less {
            return None;
        }
    }
    let wanted = count as u64;
    let mut length = 1;
    loop {
        // One more digit in front holds the end, 1, and a carry.
        let mut bottom = vec![0];
        bottom.extend(floor(&low, length));
        let top = match &high {
            None => {
                let mut top = vec![0; length + 1];
                top[0] = 1;
                top
            }
            Some(high) => {
                let mut top = vec![0];
                top.extend(floor(high, length));
                if high.len() > length {
                    let one = [1];
                    top = add(&top, &one);
                }
                top
            }
        };
        let gap = subtract(&top, &bottom);
        if at_least(&gap, wanted + 1) {
            return Some(
                (1..=wanted)
                    .map(|i| render(&add(&bottom, &scale(&gap, i, wanted + 1))[1..]))
                    .collect(),
            );
        }
        length += 1;
    }
}

/// The digits a key at an end is stepped at: one unit of this many digits
/// past the end, 62^5 units between the start and the end.
pub const STEP_DIGITS: usize = 5;

/// The key a row put after `last` takes, the end's when there is none: one
/// step above `last` cut to [`STEP_DIGITS`] digits, and the key halfway to
/// the end where a step would pass it. `None` for a `last` no key lies
/// above, which no key is.
pub fn after(last: Option<&str>) -> Option<String> {
    let Some(last) = last else {
        return keys(None, None, 1)?.pop();
    };
    // One more digit in front holds the carry, as in `keys`.
    let mut bottom = vec![0];
    bottom.extend(floor(&digits(last), STEP_DIGITS));
    let stepped = add(&bottom, &[1]);
    if stepped[0] != 0 {
        return keys(Some(last), None, 1)?.pop();
    }
    Some(render(&stepped[1..]))
}

/// The key a row put before `first` takes: one step below a `first` of
/// [`STEP_DIGITS`] digits or fewer, a longer one cut to that many, and the
/// key halfway to the start where that would reach it. `None` for a `first`
/// no key lies below.
pub fn before(first: Option<&str>) -> Option<String> {
    let Some(first) = first else {
        return keys(None, None, 1)?.pop();
    };
    let value = digits(first);
    let cut = floor(&value, STEP_DIGITS);
    // A first longer than a step lies above itself cut to one; any other
    // has a step below it unless it is within a step of the start.
    let below = if value.len() > STEP_DIGITS {
        cut
    } else if at_least(&cut, 2) {
        let mut step = vec![0; STEP_DIGITS];
        step[STEP_DIGITS - 1] = 1;
        subtract(&cut, &step)
    } else {
        Vec::new()
    };
    if !at_least(&below, 1) {
        return keys(None, Some(first), 1)?.pop();
    }
    Some(render(&below))
}

/// The keys that put rows in the order they are listed in, writing the
/// fewest: `held` is each row's key now (`None` for a row with none), in
/// the order wanted, and the answer gives a new key for each row that
/// needs one and `None` for each that keeps its own. The longest run of
/// rows already in order keeps its keys; the rows between two kept ones
/// take keys between theirs, and where no key lies between those, the one
/// after gives its key up too. No new key is one a listed row holds now, so
/// the rows can be written one at a time, in any order, with no two
/// holding one key on the way: a unique index over the keys holds
/// throughout.
pub fn rearrange(held: &[Option<&str>]) -> Vec<Option<String>> {
    let taken: BTreeSet<&str> = held.iter().flatten().copied().collect();
    let mut kept = longest_run(held);
    let mut out: Vec<Option<String>> = vec![None; held.len()];
    let mut at = 0;
    while at < held.len() {
        if kept[at] {
            at += 1;
            continue;
        }
        let before = at
            .checked_sub(1)
            .and_then(|i| out[i].as_deref().or(held[i]));
        let mut end = at;
        let made = loop {
            while end < held.len() && !kept[end] {
                end += 1;
            }
            let after = (end < held.len()).then(|| held[end]).flatten();
            match free_keys(before, after, end - at, &taken) {
                Some(made) => break made,
                None => kept[end] = false,
            }
        };
        for (i, key) in (at..end).zip(made) {
            out[i] = Some(key);
        }
        at = end;
    }
    out
}

// free_keys is `count` keys between two bounds, in order, none of them
// taken: it asks for as many more as it met taken, and keeps the first
// `count` that are free. `None` where no key lies between the bounds.
fn free_keys(
    before: Option<&str>,
    after: Option<&str>,
    count: usize,
    taken: &BTreeSet<&str>,
) -> Option<Vec<String>> {
    let mut asked = count;
    loop {
        let mut free: Vec<String> = keys(before, after, asked)?
            .into_iter()
            .filter(|key| !taken.contains(key.as_str()))
            .collect();
        if free.len() >= count {
            free.truncate(count);
            return Some(free);
        }
        asked += count - free.len();
    }
}

// The rows of the longest run already in order: the longest subsequence of
// rows with a key that rises strictly. Of several it is the one a patience
// sort finds, whose last row is the lowest.
fn longest_run(held: &[Option<&str>]) -> Vec<bool> {
    let mut tails: Vec<usize> = Vec::new();
    let mut previous: Vec<Option<usize>> = vec![None; held.len()];
    for (i, key) in held.iter().enumerate() {
        let Some(key) = key.filter(|key| is_order_key(key)) else {
            continue;
        };
        let at = tails.partition_point(|&tail| held[tail].is_some_and(|tail| tail < key));
        previous[i] = at.checked_sub(1).map(|before| tails[before]);
        if at == tails.len() {
            tails.push(i);
        } else {
            tails[at] = i;
        }
    }
    let mut kept = vec![false; held.len()];
    let mut next = tails.last().copied();
    while let Some(i) = next {
        kept[i] = true;
        next = previous[i];
    }
    kept
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::Value;

    // The version graph's vectors of order_keys that make keys: each one's
    // bounds and count give its keys here too.
    #[test]
    fn keys_are_the_version_graphs() {
        let vectors = std::path::Path::new(env!("CARGO_MANIFEST_DIR"))
            .join("../../../versiongraph/testdata/vectors");
        let mut held = 0;
        for entry in std::fs::read_dir(&vectors).expect("the version graph's vectors") {
            let path = entry.expect("a vector").path();
            let name = path
                .file_name()
                .and_then(|name| name.to_str())
                .unwrap_or_default();
            if !name.starts_with("order_keys_") {
                continue;
            }
            let vector: Value =
                serde_json::from_slice(&std::fs::read(&path).expect("a vector's file"))
                    .expect("a vector's JSON");
            let Some(expected) = vector["expect"]["keys"].as_array() else {
                continue;
            };
            let input = &vector["input"];
            let made = keys(
                input["before"].as_str(),
                input["after"].as_str(),
                input["count"].as_u64().expect("a count") as usize,
            )
            .unwrap_or_else(|| panic!("{name}: no key"));
            let expected: Vec<&str> = expected.iter().filter_map(Value::as_str).collect();
            assert_eq!(made, expected, "{name}");
            held += 1;
        }
        assert!(held >= 8, "{held} vectors made keys");
    }

    #[test]
    fn keys_sort_strictly_between_their_bounds() {
        assert_eq!(keys(None, None, 1).unwrap(), ["V"]);
        assert_eq!(keys(Some("V"), Some("W"), 1).unwrap(), ["VV"]);
        assert_eq!(keys(Some("z"), None, 1).unwrap(), ["zV"]);
        assert_eq!(keys(Some("A"), Some("A"), 1), None);
        assert_eq!(keys(Some("A"), Some("A00"), 1), None);
        for (before, after) in [
            (None, None),
            (Some("A"), Some("A1")),
            (Some("zzz"), None),
            (None, Some("001")),
        ] {
            for count in [1, 2, 62, 500] {
                let made = keys(before, after, count).unwrap();
                let mut last = before.unwrap_or("").to_owned();
                for key in &made {
                    assert!(is_order_key(key) && !key.ends_with('0'));
                    assert!(*key > last, "{key} above {last}");
                    last = key.clone();
                }
                assert!(after.is_none_or(|after| last.as_str() < after));
            }
        }
    }

    fn arranged(held: &[Option<&str>]) -> Vec<String> {
        let made = rearrange(held);
        let now: Vec<String> = held
            .iter()
            .zip(&made)
            .map(|(held, made)| made.clone().or(held.map(str::to_owned)).expect("a key"))
            .collect();
        for pair in now.windows(2) {
            assert!(pair[0] < pair[1], "{now:?} rises");
        }
        now
    }

    #[test]
    fn keys_at_an_end_step_and_stay_short() {
        assert_eq!(after(None).as_deref(), Some("V"));
        assert_eq!(before(None).as_deref(), Some("V"));
        assert_eq!(after(Some("V")).as_deref(), Some("V0001"));
        assert_eq!(after(Some("V0001")).as_deref(), Some("V0002"));
        assert_eq!(after(Some("V000z")).as_deref(), Some("V001"));
        assert_eq!(before(Some("V")).as_deref(), Some("Uzzzz"));
        assert_eq!(before(Some("Uzzzz")).as_deref(), Some("Uzzzy"));
        // A key longer than a step is cut or raised to one first.
        assert_eq!(after(Some("V0001V")).as_deref(), Some("V0002"));
        assert_eq!(before(Some("V0001V")).as_deref(), Some("V0001"));
        // A hundred thousand appends and as many prepends stay in order
        // and no longer than a step.
        let (mut last, mut first) = ("V".to_owned(), "V".to_owned());
        for _ in 0..100_000 {
            let next = after(Some(&last)).expect("a key");
            assert!(next > last && next.len() <= STEP_DIGITS && !next.ends_with('0'));
            last = next;
            let next = before(Some(&first)).expect("a key");
            assert!(next < first && next.len() <= STEP_DIGITS && !next.ends_with('0'));
            first = next;
        }
        // Past the last step and the first, the halfway key.
        assert_eq!(
            after(Some("zzzzz")),
            keys(Some("zzzzz"), None, 1).unwrap().pop()
        );
        assert_eq!(after(Some("zzzzz")).as_deref(), Some("zzzzzV"));
        assert_eq!(
            before(Some("00001")),
            keys(None, Some("00001"), 1).unwrap().pop()
        );
        assert_eq!(before(Some("00001")).as_deref(), Some("00000V"));
        assert_eq!(before(Some("000001")).as_deref(), Some("000000V"));
    }

    #[test]
    fn a_rearrangement_takes_no_key_a_listed_row_holds() {
        // The rows wanted in this order hold V, s, k and x: the third is
        // out of place, and the middle key between s and x may be one a
        // listed row holds. Whatever it takes, no listed row holds it, so
        // no two rows hold one key whichever is written first.
        let held = [Some("V"), Some("s"), Some("k"), Some("x")];
        let made = rearrange(&held);
        let now: Vec<String> = held
            .iter()
            .zip(&made)
            .map(|(held, made)| made.clone().unwrap_or_else(|| held.unwrap().to_owned()))
            .collect();
        assert!(now.windows(2).all(|pair| pair[0] < pair[1]), "{now:?}");
        for key in made.iter().flatten() {
            assert!(!held.contains(&Some(key.as_str())), "{key} is held");
        }
        // A gap whose even split lands on held keys still fills.
        let crowded = [
            Some("k"),
            Some("V"),
            Some("c"),
            Some("s"),
            Some("o"),
            Some("x"),
        ];
        let made = rearrange(&crowded);
        let now: Vec<String> = crowded
            .iter()
            .zip(&made)
            .map(|(held, made)| made.clone().unwrap_or_else(|| held.unwrap().to_owned()))
            .collect();
        assert!(now.windows(2).all(|pair| pair[0] < pair[1]), "{now:?}");
        for key in made.iter().flatten() {
            assert!(!crowded.contains(&Some(key.as_str())), "{key} is held");
        }
    }

    #[test]
    fn a_rearrangement_writes_the_fewest_rows() {
        // In order already: nothing is written.
        assert_eq!(
            rearrange(&[Some("A"), Some("B"), Some("C")]),
            [None, None, None]
        );
        // One row moved to the end, the start and the middle.
        assert_eq!(
            rearrange(&[Some("B"), Some("C"), Some("A")]),
            [None, None, Some("b".to_owned())]
        );
        assert_eq!(
            rearrange(&[Some("C"), Some("A"), Some("B")])[1..],
            [None, None]
        );
        assert_eq!(
            rearrange(&[Some("A"), Some("C"), Some("B")])
                .iter()
                .flatten()
                .count(),
            1
        );
        // Rows with no key take one where they are listed.
        assert_eq!(arranged(&[None, Some("K"), None, None]).len(), 4);
        assert_eq!(arranged(&[None, None, None]), ["F", "V", "k"]);
        // No key lies between neighbors: the one after gives its own up.
        assert_eq!(arranged(&[Some("A"), Some("C"), Some("A0")]).len(), 3);
        assert_eq!(arranged(&[Some("B"), Some("B"), Some("A")]).len(), 3);
        // Reversed keeps one row.
        assert_eq!(
            rearrange(&[Some("C"), Some("B"), Some("A")])
                .iter()
                .flatten()
                .count(),
            2
        );
    }
}
