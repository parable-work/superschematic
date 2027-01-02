//! Fractional order keys shared by the version graph and Ordered (D137).
//!
//! An order key is one or more characters of `0-9A-Za-z`, compared by its
//! bytes. Read as the digits of a base 62 fraction (`0` is 0, `z` is 61),
//! a key that is numerically below another is below it by its bytes too, so
//! the keys made here are fractions strictly between their bounds' values.
//! They never end in `0`. Two keys with one value (`A` and `A0`) have no
//! such fraction between them.

use std::cmp::Ordering;

const ALPHABET: &[u8; 62] = b"0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz";
const BASE: u64 = 62;

/// Whether `key` is an order key: one or more characters of `0-9A-Za-z`.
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

/// The next fraction at a fixed precision, or `None` at the upper end.
/// Pass a valid order key and a positive number of places.
pub fn step_above(key: &str, places: usize) -> Option<String> {
    // One more digit in front holds the carry, as in `keys`.
    let mut bottom = vec![0];
    bottom.extend(floor(&digits(key), places));
    let stepped = add(&bottom, &[1]);
    (stepped[0] == 0).then(|| render(&stepped[1..]))
}

/// The previous fraction at a fixed precision, or `None` at the lower end.
/// Pass a valid order key and a positive number of places.
pub fn step_below(key: &str, places: usize) -> Option<String> {
    let value = digits(key);
    let cut = floor(&value, places);
    // A longer key already lies above its prefix. For an exact value
    // subtract one unit, leaving zero itself outside the open interval.
    let below = if value.len() > places {
        cut
    } else if at_least(&cut, 2) {
        let mut step = vec![0; places];
        step[places - 1] = 1;
        subtract(&cut, &step)
    } else {
        return None;
    };
    at_least(&below, 1).then(|| render(&below))
}

/// Mark a longest strictly increasing subsequence, ignoring unranked
/// rows. The caller supplies the rank, including any tie breaker. Patience
/// sorting keeps the lowest tail of each length and its predecessor.
pub fn longest_run<K: Ord>(ranks: impl ExactSizeIterator<Item = Option<K>>) -> Vec<bool> {
    let mut tails: Vec<(K, usize)> = Vec::new();
    let mut previous = vec![None; ranks.len()];
    for (i, rank) in ranks.enumerate() {
        let Some(rank) = rank else { continue };
        let at = tails.partition_point(|(tail, _)| *tail < rank);
        previous[i] = at.checked_sub(1).map(|before| tails[before].1);
        if at == tails.len() {
            tails.push((rank, i));
        } else {
            tails[at] = (rank, i);
        }
    }
    let mut kept = vec![false; previous.len()];
    let mut next = tails.last().map(|tail| tail.1);
    while let Some(i) = next {
        kept[i] = true;
        next = previous[i];
    }
    kept
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn an_end_step_carries_and_borrows_across_digits() {
        assert_eq!(step_above("Az", 2).as_deref(), Some("B"));
        assert_eq!(step_below("B", 2).as_deref(), Some("Az"));
        assert_eq!(step_below("AB1", 2).as_deref(), Some("AB"));
        assert_eq!(step_below("010", 2), None);
        assert_eq!(step_below("001", 2), None);
        assert_eq!(step_above("zz1", 2), None);
    }

    #[test]
    fn only_the_graph_breaks_ties_by_entity_key() {
        let keys = [Some("A"), None, Some("A"), Some("B")];
        assert_eq!(longest_run(keys.into_iter()), [false, false, true, true]);
        let ranked = keys
            .into_iter()
            .enumerate()
            .map(|(i, key)| key.map(|k| (k, i)));
        assert_eq!(longest_run(ranked), [true, false, true, true]);
    }
}
