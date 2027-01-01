//! Zero-allocation fast-path scalar validators and temporal parsers matching
//! `superschematic-schema-runtime` and `superscalar` semantics.

use std::net::IpAddr;
use std::str::FromStr;

use superschematic_schema_runtime::{code_points, ValidationError};

use crate::plan::{ScalarKind, TemporalFormat, ValueConstraints};

const BASE62_UUID_DIGITS: &[u8; 62] =
    b"0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz";

/// Parses a UUID from either its 36-character hyphenated hexadecimal form
/// (`8-4-4-4-12`, either case) or its 1-to-22 character base62 wire form.
pub fn parse_uuid_u128(text: &str) -> Option<u128> {
    if text.len() == 36 {
        let bytes = text.as_bytes();
        let mut acc = 0_u128;
        for (i, &b) in bytes.iter().enumerate() {
            match i {
                8 | 13 | 18 | 23 => {
                    if b != b'-' {
                        return None;
                    }
                }
                _ => {
                    let nibble = match b {
                        b'0'..=b'9' => b - b'0',
                        b'a'..=b'f' => b - b'a' + 10,
                        b'A'..=b'F' => b - b'A' + 10,
                        _ => return None,
                    };
                    acc = (acc << 4) | u128::from(nibble);
                }
            }
        }
        return Some(acc);
    }
    if text.is_empty() || text.len() > 22 {
        return None;
    }
    text.bytes().try_fold(0_u128, |n, byte| {
        let digit = BASE62_UUID_DIGITS.iter().position(|c| *c == byte)?;
        n.checked_mul(62)?.checked_add(digit as u128)
    })
}

/// Validates a string value against a scalar's semantic fast-path rules and
/// field-level `@validate` constraints.
pub fn validate_string_scalar(
    kind: ScalarKind,
    text: &str,
    ascii_hint: bool,
    constraints: &ValueConstraints,
    out_errors: &mut Vec<ValidationError>,
) {
    let char_len = || {
        if ascii_hint {
            text.len()
        } else {
            code_points(text)
        }
    };

    // Scalar-level length, pattern, and reserved words first (matching
    // rustgen/templates/validators.tmpl).
    let mut scalar_failed = false;
    if let Some(min_len) = constraints.scalar_min_length {
        if char_len() < min_len {
            out_errors.push(ValidationError::new(
                "minLength",
                format!("must be at least {min_len} characters"),
            ));
            scalar_failed = true;
        }
    }
    if let Some(max_len) = constraints.scalar_max_length {
        if char_len() > max_len {
            out_errors.push(ValidationError::new(
                "maxLength",
                format!("must be at most {max_len} characters"),
            ));
            scalar_failed = true;
        }
    }
    if let Some((_, ref re_opt)) = constraints.scalar_pattern {
        let matched = re_opt.as_ref().is_some_and(|re| re.is_match(text));
        if !matched {
            out_errors.push(ValidationError::new("pattern", "invalid format"));
            scalar_failed = true;
        }
    }
    if !constraints.reserved_words.is_empty() && matches_reserved(text, constraints) {
        out_errors.push(ValidationError::new(
            "reservedWord",
            "contains reserved word",
        ));
        scalar_failed = true;
    }

    // Semantic scalar format check runs only when scalar rules above passed
    // (one failing value, one error — matching validators.tmpl).
    if !scalar_failed && !text.is_empty() {
        check_semantic_format(kind, text, out_errors);
    }

    // Field-level `@validate` rules.
    if let Some(min_len) = constraints.min_length {
        if char_len() < min_len {
            out_errors.push(ValidationError::new(
                "minLength",
                format!("must be at least {min_len} characters"),
            ));
        }
    }
    if let Some(max_len) = constraints.max_length {
        if char_len() > max_len {
            out_errors.push(ValidationError::new(
                "maxLength",
                format!("must be at most {max_len} characters"),
            ));
        }
    }
    if let Some((_, ref re_opt)) = constraints.field_pattern {
        let matched = re_opt.as_ref().is_some_and(|re| re.is_match(text));
        if !matched {
            out_errors.push(ValidationError::new("pattern", "invalid format"));
        }
    }
    if constraints.precision.is_some() || constraints.scale.is_some() {
        if let Some((whole, frac)) = decimal_digits(text) {
            if let Some(max_whole) = constraints.precision {
                if whole > max_whole {
                    out_errors.push(ValidationError::new(
                        "precision",
                        format!("must have at most {max_whole} digits before the decimal point"),
                    ));
                }
            }
            if let Some(max_frac) = constraints.scale {
                if frac > max_frac {
                    out_errors.push(ValidationError::new(
                        "scale",
                        format!("must have at most {max_frac} digits after the decimal point"),
                    ));
                }
            }
        }
    }
}

fn check_semantic_format(kind: ScalarKind, text: &str, out_errors: &mut Vec<ValidationError>) {
    match kind {
        ScalarKind::Uuid => {
            if !is_valid_uuid(text) {
                out_errors.push(ValidationError::new("pattern", "invalid Identity.UUID"));
            }
        }
        ScalarKind::Email => {
            if !is_valid_email(text) {
                out_errors.push(ValidationError::new("format", "invalid Contact.Email"));
            }
        }
        ScalarKind::Url => {
            if !is_valid_url(text) {
                out_errors.push(ValidationError::new("format", "invalid Network.URL"));
            }
        }
        ScalarKind::IpAddress => {
            if IpAddr::from_str(text).is_err() {
                out_errors.push(ValidationError::new("format", "invalid Network.IpAddress"));
            }
        }
        ScalarKind::DateTime(TemporalFormat::Iso8601) => {
            if parse_iso8601_micros(text).is_none() {
                out_errors.push(ValidationError::new("parse", "invalid Temporal.DateTime"));
            }
        }
        ScalarKind::Date => {
            if parse_iso_date_days(text).is_none() {
                out_errors.push(ValidationError::new("parse", "invalid Temporal.Date"));
            }
        }
        ScalarKind::Decimal if decimal_digits(text).is_none() => {
            out_errors.push(ValidationError::new("parse", "invalid Generic.Decimal"));
        }
        _ => {}
    }
}

fn matches_reserved(text: &str, constraints: &ValueConstraints) -> bool {
    if constraints.reserved_case_insensitive {
        let lower = text.to_lowercase();
        constraints.reserved_words.iter().any(|word| {
            let w = word.to_lowercase();
            if constraints.reserved_match_partial {
                lower.contains(&w)
            } else {
                lower == w
            }
        })
    } else {
        constraints.reserved_words.iter().any(|word| {
            if constraints.reserved_match_partial {
                text.contains(word.as_str())
            } else {
                text == word
            }
        })
    }
}

/// Validates a canonical hyphenated UUID (`xxxxxxxx-xxxx-xxxx-xxxx-xxxxxxxxxxxx`),
/// 32-hex compact UUID, or 1-to-22 character base62 wire UUID.
#[inline]
pub fn is_valid_uuid(text: &str) -> bool {
    if text.len() == 32 {
        return text.as_bytes().iter().all(u8::is_ascii_hexdigit);
    }
    parse_uuid_u128(text).is_some()
}

/// Fast zero-allocation structural email check (`local@domain.tld`).
#[inline]
pub fn is_valid_email(text: &str) -> bool {
    let bytes = text.as_bytes();
    if bytes.len() < 3 || bytes.len() > 255 {
        return false;
    }
    let Some(at) = bytes.iter().position(|&c| c == b'@') else {
        return false;
    };
    if at == 0 || at > 64 || at + 1 >= bytes.len() {
        return false;
    }
    let local = &bytes[..at];
    let domain = &bytes[at + 1..];
    if domain.contains(&b'@')
        || domain.first() == Some(&b'.')
        || domain.last() == Some(&b'.')
        || !domain.contains(&b'.')
    {
        return false;
    }
    if local.first() == Some(&b'.') || local.last() == Some(&b'.') {
        return false;
    }
    let mut prev_dot = false;
    for &c in local {
        if c == b'.' {
            if prev_dot {
                return false;
            }
            prev_dot = true;
        } else {
            prev_dot = false;
            if c <= 0x20 || c >= 0x7f || matches!(c, b',' | b';' | b':' | b'<' | b'>' | b'"') {
                return false;
            }
        }
    }
    domain.split(|&c| c == b'.').all(|label| {
        !label.is_empty()
            && label.len() <= 63
            && label[0] != b'-'
            && label[label.len() - 1] != b'-'
            && label
                .iter()
                .all(|&c| c.is_ascii_alphanumeric() || c == b'-')
    })
}

/// Fast structural URL check (`http://...` or `https://...`).
#[inline]
pub fn is_valid_url(text: &str) -> bool {
    let Some(rest) = text
        .strip_prefix("https://")
        .or_else(|| text.strip_prefix("http://"))
    else {
        return false;
    };
    let host = rest.split(['/', '?', '#']).next().unwrap_or("");
    !host.is_empty() && !text.bytes().any(|b| b <= 0x20 || b == 0x7f)
}

/// Counts canonical digits before and after the decimal point matching
/// `runtime/schema/rust/src/rules.rs:decimal_digits`.
#[inline]
pub fn decimal_digits(text: &str) -> Option<(usize, usize)> {
    let trimmed = text.trim();
    let unsigned = trimmed.strip_prefix(['+', '-']).unwrap_or(trimmed);
    let (whole, fraction) = match unsigned.split_once('.') {
        Some((w, f)) if !f.is_empty() => (w, f),
        Some(_) => return None,
        None => (unsigned, ""),
    };
    if whole.is_empty()
        || !whole.bytes().all(|b| b.is_ascii_digit())
        || !fraction.bytes().all(|b| b.is_ascii_digit())
    {
        return None;
    }
    Some((
        whole.trim_start_matches('0').len(),
        fraction.trim_end_matches('0').len(),
    ))
}

/// Parses `YYYY-MM-DD` into days since 1970-01-01 (Apache Arrow `Date32`).
#[inline]
pub fn parse_iso_date_days(text: &str) -> Option<i32> {
    let b = text.as_bytes();
    if b.len() != 10 || b[4] != b'-' || b[7] != b'-' {
        return None;
    }
    let year = parse_u32_fixed(&b[0..4])? as i32;
    let month = parse_u32_fixed(&b[5..7])?;
    let day = parse_u32_fixed(&b[8..10])?;
    if !(1..=12).contains(&month) || day == 0 || day > days_in_month(year, month) {
        return None;
    }
    Some(days_from_civil(year, month, day))
}

/// Parses RFC 3339 / ISO-8601 `YYYY-MM-DD[T| ]HH:MM:SS[.fff...][Z|±HH:MM]` into
/// UTC microseconds since the Unix epoch (Apache Arrow `Timestamp(Microsecond, "UTC")`).
#[inline]
pub fn parse_iso8601_micros(text: &str) -> Option<i64> {
    let b = text.as_bytes();
    if b.len() < 19 {
        return None;
    }
    if b[4] != b'-'
        || b[7] != b'-'
        || !matches!(b[10], b'T' | b't' | b' ')
        || b[13] != b':'
        || b[16] != b':'
    {
        return None;
    }
    let year = parse_u32_fixed(&b[0..4])? as i32;
    let month = parse_u32_fixed(&b[5..7])?;
    let day = parse_u32_fixed(&b[8..10])?;
    let hour = parse_u32_fixed(&b[11..13])?;
    let minute = parse_u32_fixed(&b[14..16])?;
    let second = parse_u32_fixed(&b[17..19])?;

    if !(1..=12).contains(&month)
        || day == 0
        || day > days_in_month(year, month)
        || hour > 23
        || minute > 59
        || second > 60
    {
        return None;
    }

    let mut i = 19;
    let mut micros: i64 = 0;
    if i < b.len() && b[i] == b'.' {
        i += 1;
        let frac_start = i;
        let mut scale: i64 = 100_000;
        while i < b.len() && b[i].is_ascii_digit() {
            if scale > 0 {
                micros += i64::from(b[i] - b'0') * scale;
                scale /= 10;
            }
            i += 1;
        }
        if i == frac_start {
            return None;
        }
    }

    let tz_offset_secs: i64 = if i == b.len() {
        0
    } else {
        match b[i] {
            b'Z' | b'z' if i + 1 == b.len() => 0,
            b'+' | b'-' => {
                let sign: i64 = if b[i] == b'+' { 1 } else { -1 };
                let rest = &b[i + 1..];
                let (off_h, off_m) = if rest.len() == 5 && rest[2] == b':' {
                    (parse_u32_fixed(&rest[0..2])?, parse_u32_fixed(&rest[3..5])?)
                } else if rest.len() == 4 {
                    (parse_u32_fixed(&rest[0..2])?, parse_u32_fixed(&rest[2..4])?)
                } else {
                    return None;
                };
                if off_h > 23 || off_m > 59 {
                    return None;
                }
                sign * (i64::from(off_h) * 3600 + i64::from(off_m) * 60)
            }
            _ => return None,
        }
    };

    let days = i64::from(days_from_civil(year, month, day));
    let secs = days
        .checked_mul(86_400)?
        .checked_add(i64::from(hour) * 3600 + i64::from(minute) * 60 + i64::from(second))?
        .checked_sub(tz_offset_secs)?;
    secs.checked_mul(1_000_000)?.checked_add(micros)
}

/// Converts a bare numeric epoch count according to `@temporalFormat`.
#[inline]
pub fn epoch_to_micros(raw: i64, format: TemporalFormat) -> Option<i64> {
    match format {
        TemporalFormat::UnixSeconds => raw.checked_mul(1_000_000),
        TemporalFormat::UnixMillis => raw.checked_mul(1_000),
        TemporalFormat::UnixMicros => Some(raw),
        TemporalFormat::UnixNanos => Some(raw / 1_000),
        TemporalFormat::Iso8601 => None,
    }
}

#[inline]
fn parse_u32_fixed(bytes: &[u8]) -> Option<u32> {
    let mut val = 0_u32;
    for &c in bytes {
        if !c.is_ascii_digit() {
            return None;
        }
        val = val * 10 + u32::from(c - b'0');
    }
    Some(val)
}

#[inline]
const fn is_leap_year(year: i32) -> bool {
    (year % 4 == 0 && year % 100 != 0) || (year % 400 == 0)
}

#[inline]
const fn days_in_month(year: i32, month: u32) -> u32 {
    match month {
        1 | 3 | 5 | 7 | 8 | 10 | 12 => 31,
        4 | 6 | 9 | 11 => 30,
        2 => {
            if is_leap_year(year) {
                29
            } else {
                28
            }
        }
        _ => 0,
    }
}

/// Howard Hinnant's civil-from-days inverse: days since 1970-01-01.
#[inline]
const fn days_from_civil(year: i32, month: u32, day: u32) -> i32 {
    let y = year - if month <= 2 { 1 } else { 0 };
    let era = if y >= 0 { y } else { y - 399 } / 400;
    let yoe = (y - era * 400) as u32;
    let m = month;
    let doy = (153 * (if m > 2 { m - 3 } else { m + 9 }) + 2) / 5 + day - 1;
    let doe = yoe * 365 + yoe / 4 - yoe / 100 + doy;
    era * 146_097 + (doe as i32) - 719_468
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn parses_dates_and_timestamps() {
        assert_eq!(parse_iso_date_days("1970-01-01"), Some(0));
        assert_eq!(parse_iso_date_days("2026-12-02"), Some(20_789));
        assert_eq!(parse_iso_date_days("2024-02-29"), Some(19_782));
        assert_eq!(parse_iso_date_days("2025-02-29"), None);

        assert_eq!(parse_iso8601_micros("1970-01-01T00:00:00Z"), Some(0));
        assert_eq!(
            parse_iso8601_micros("1970-01-01T00:00:01.250000Z"),
            Some(1_250_000)
        );
        assert_eq!(parse_iso8601_micros("1970-01-01T01:00:00+01:00"), Some(0));
        assert_eq!(parse_iso8601_micros("not-a-timestamp"), None);
    }

    #[test]
    fn validates_unpadded_base62_uuids_within_128_bits() {
        assert!(is_valid_uuid("0"));
        assert!(is_valid_uuid("7n42DGM5Tflk9n8mt7Fhc7")); // u128::MAX
        assert!(!is_valid_uuid("7n42DGM5Tflk9n8mt7Fhc8")); // 2^128
        assert!(!is_valid_uuid("00000000000000000000000"));
        assert!(!is_valid_uuid("a-b"));
        assert!(!is_valid_uuid(""));
    }

    #[test]
    fn validates_uuids_emails_and_ips() {
        assert!(is_valid_uuid("550e8400-e29b-41d4-a716-446655440000"));
        assert!(!is_valid_uuid("550e8400-e29b-41d4-a716-44665544000z"));
        assert!(is_valid_uuid("550e8400e29b41d4a716446655440000"));
        assert!(!is_valid_uuid("550e8400e29b41d4a71644665544000z"));
        assert!(is_valid_email("alice.smith+tag@example.com"));
        assert!(!is_valid_email("not-an-email"));
        assert!(!is_valid_email("a@.com"));
        assert!(is_valid_url("https://example.test/path?q=1"));
        assert!(!is_valid_url("ftp://example.test"));
    }
}
