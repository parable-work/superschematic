//! A UUID's base62 form, as superscalar's `Identity.UUID` writes it on the
//! wire, and its reading of a UUID in either form: what the identity store
//! moves a key with, and what a queue's message writes into a `UUID`
//! column (D65), since a Rust type's `Identity.UUID` serializes as base62.
//! A subscription's watch reads both forms too: a notice holds a UUID
//! column hyphenated, a request names it in base62 (#1078).

const BASE62: &[u8; 62] = b"0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz";

/// A UUID's base62 form, as superscalar's `Identity.UUID` writes it: the
/// 128-bit value in base62, most significant digit first, with no padding
/// (`0` for the nil UUID).
pub fn uuid_to_base62(uuid: uuid::Uuid) -> String {
    let mut number = uuid.as_u128();
    if number == 0 {
        return "0".to_owned();
    }
    let mut digits = Vec::new();
    while number > 0 {
        let digit = usize::try_from(number % 62).unwrap_or(0);
        digits.push(BASE62[digit]);
        number /= 62;
    }
    digits.reverse();
    String::from_utf8(digits).unwrap_or_default()
}

/// Reads a UUID as superscalar's `Identity.UUID` does: the hyphenated form
/// (36 characters), base62 (1 to 22 characters), or any other form the
/// uuid crate reads.
pub fn parse_uuid(text: &str) -> Option<uuid::Uuid> {
    if text.len() == 36 {
        if let Ok(uuid) = uuid::Uuid::parse_str(text) {
            return Some(uuid);
        }
    }
    if (1..=22).contains(&text.len()) {
        let mut number: u128 = 0;
        for c in text.bytes() {
            let digit = BASE62.iter().position(|d| *d == c)?;
            number = number
                .checked_mul(62)?
                .checked_add(u128::try_from(digit).ok()?)?;
        }
        return Some(uuid::Uuid::from_u128(number));
    }
    uuid::Uuid::parse_str(text).ok()
}

/// A new UUID of a key's version: 7 begins with the time in milliseconds
/// (RFC 9562), and any other is version 4, all random.
#[cfg(any(test, feature = "postgres", feature = "sqlite"))]
pub fn new_uuid(version: Option<u8>) -> uuid::Uuid {
    let random = uuid::Uuid::new_v4();
    if version != Some(7) {
        return random;
    }
    let now = std::time::SystemTime::now()
        .duration_since(std::time::UNIX_EPOCH)
        .unwrap_or_default();
    let mut rest = [0; 10];
    rest.copy_from_slice(&random.as_bytes()[6..]);
    let millis = u64::try_from(now.as_millis()).unwrap_or(0);
    uuid::Builder::from_unix_timestamp_millis(millis, &rest).into_uuid()
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn a_new_uuid_is_of_the_keys_version() {
        let millis = |uuid: uuid::Uuid| uuid.as_u128() >> 80;
        let now = || {
            std::time::SystemTime::now()
                .duration_since(std::time::UNIX_EPOCH)
                .unwrap()
                .as_millis()
        };
        assert_eq!(new_uuid(None).get_version_num(), 4);
        let before = now();
        let (a, b) = (new_uuid(Some(7)), new_uuid(Some(7)));
        for uuid in [a, b] {
            assert_eq!(uuid.get_version_num(), 7);
            assert_eq!(uuid.get_variant(), uuid::Variant::RFC4122);
            assert!((before..=now()).contains(&millis(uuid)), "{uuid}");
        }
        assert_ne!(a, b);
    }

    #[test]
    fn a_uuid_is_base62_on_the_wire() {
        let uuid = uuid::Uuid::parse_str("123e4567-e89b-12d3-a456-426614174000").unwrap();
        let base62 = uuid_to_base62(uuid);
        assert!(base62.len() <= 22, "{base62}");
        assert_eq!(parse_uuid(&base62), Some(uuid));
        assert_eq!(
            parse_uuid("123e4567-e89b-12d3-a456-426614174000"),
            Some(uuid)
        );
        assert_eq!(uuid_to_base62(uuid::Uuid::nil()), "0");
        assert_eq!(parse_uuid("not-a-key!"), None);
        assert_eq!(parse_uuid(""), None);
        assert_eq!(parse_uuid("zzzzzzzzzzzzzzzzzzzzzz"), None, "past 2^128");
    }
}
