//! UUIDs in the wire and database forms shared by the rules hosts (D79).

/// The IR types whose wire form is base62 and whose column holds a UUID.
pub const UUID_TYPES: [&str; 2] = ["Identity.UUID", "Identity.UserID"];

const BASE62: &[u8; 62] = b"0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz";

/// A UUID in the scalar's wire form, unpadded base62 with `0` for zero.
pub fn base62(mut n: u128) -> String {
    let mut digits = Vec::new();
    loop {
        digits.push(BASE62[(n % 62) as usize]);
        n /= 62;
        if n == 0 {
            break;
        }
    }
    digits.reverse();
    String::from_utf8(digits).unwrap_or_default()
}

/// A UUID in a column's lowercase 8-4-4-4-12 hexadecimal form.
pub fn hyphenate(n: u128) -> String {
    let hex = format!("{n:032x}");
    format!(
        "{}-{}-{}-{}-{}",
        &hex[..8],
        &hex[8..12],
        &hex[12..16],
        &hex[16..20],
        &hex[20..]
    )
}

/// A UUID's value from its hyphenated form (36 characters, `8-4-4-4-12`
/// hexadecimal digits of either case) or its base62 form (1 to 22
/// characters, case-sensitive, at most 2^128 - 1), as the adapters read a
/// UUID; `None` for any other text.
pub fn uuid_of(text: &str) -> Option<u128> {
    if text.len() == 36 {
        return hyphenated_value(text);
    }
    if text.is_empty() || text.len() > 22 {
        return None;
    }
    text.bytes().try_fold(0u128, |n, byte| {
        let digit = BASE62.iter().position(|c| *c == byte)?;
        n.checked_mul(62)?.checked_add(digit as u128)
    })
}

/// Reads only the 36-character hyphenated form. This also distinguishes
/// UUID references from arbitrary text keys such as `7` and `07`.
pub fn hyphenated_value(text: &str) -> Option<u128> {
    if text.len() != 36 {
        return None;
    }
    let hyphenated = text.bytes().enumerate().all(|(i, byte)| match i {
        8 | 13 | 18 | 23 => byte == b'-',
        _ => byte.is_ascii_hexdigit(),
    });
    if !hyphenated {
        return None;
    }
    u128::from_str_radix(&text.replace('-', ""), 16).ok()
}
