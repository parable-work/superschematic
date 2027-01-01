//! Timestamps as the identity runtime writes and reads them: RFC 3339 in
//! UTC on the wire, as Go's `time.Time` encodes one, and text to the
//! millisecond in a SQLite database, as the DDL's
//! `strftime('%Y-%m-%dT%H:%M:%fZ', 'now')` writes one.

use std::time::{SystemTime, UNIX_EPOCH};

use crate::civil;

/// Nanoseconds since the Unix epoch, negative before it.
fn unix_nanos(t: SystemTime) -> i128 {
    match t.duration_since(UNIX_EPOCH) {
        Ok(after) => i128::try_from(after.as_nanos()).unwrap_or(i128::MAX),
        Err(before) => -i128::try_from(before.duration().as_nanos()).unwrap_or(i128::MAX),
    }
}

/// `t` in RFC 3339 in UTC with as many fractional digits as it needs, as
/// Go's `time.Time` encodes a UTC time in JSON: `2026-10-22T12:00:00Z`,
/// `2026-10-22T12:00:00.5Z`.
pub fn format_rfc3339(t: SystemTime) -> String {
    let nanos = unix_nanos(t);
    let fraction = format!(".{:09}", nanos.rem_euclid(1_000_000_000));
    civil::format_timestamp(
        nanos.div_euclid(1_000_000_000),
        fraction.trim_end_matches('0').trim_end_matches('.'),
        true,
    )
}

/// `t` as a SQLite store writes it: UTC to the millisecond, truncated,
/// `YYYY-MM-DDTHH:MM:SS.sssZ`, so every value has one width and compares as
/// text in time order.
pub fn format_sqlite(t: SystemTime) -> String {
    civil::format_rfc3339(
        unix_nanos(t).div_euclid(1_000_000),
        civil::Precision::Millis,
    )
}

/// Reads a timestamp in any form a database returns one as text: RFC 3339
/// with `T` or a space between the date and the time, a fraction of up to
/// nine digits, and `Z`, an offset, or none (UTC).
pub fn parse_timestamp(text: &str) -> Option<SystemTime> {
    civil::identity_time(text)
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::time::Duration;

    #[test]
    fn a_time_round_trips_through_each_form() {
        let t = UNIX_EPOCH + Duration::new(1_791_460_800, 123_456_789);
        assert_eq!(format_rfc3339(t), "2026-10-08T12:00:00.123456789Z");
        assert_eq!(format_sqlite(t), "2026-10-08T12:00:00.123Z");
        assert_eq!(parse_timestamp("2026-10-08T12:00:00.123456789Z"), Some(t));
        assert_eq!(
            parse_timestamp("2026-10-08 14:00:00.123456789+02:00"),
            Some(t)
        );
        assert_eq!(
            format_rfc3339(UNIX_EPOCH + Duration::from_secs(1_791_460_800)),
            "2026-10-08T12:00:00Z"
        );
        assert_eq!(
            format_rfc3339(UNIX_EPOCH + Duration::from_millis(1_791_460_800_500)),
            "2026-10-08T12:00:00.5Z"
        );
        assert_eq!(format_rfc3339(UNIX_EPOCH), "1970-01-01T00:00:00Z");
        assert_eq!(
            parse_timestamp("2026-10-08T12:00:00"),
            Some(UNIX_EPOCH + Duration::from_secs(1_791_460_800))
        );
        let before = UNIX_EPOCH - Duration::from_nanos(1);
        for text in [
            "1969-12-31 23:59:59.999999999",
            "1970-01-01 00:59:59.999999999+01",
            "1970-01-01 01:29:59.999999999+0130",
        ] {
            assert_eq!(parse_timestamp(text), Some(before), "{text}");
        }
        assert_eq!(format_sqlite(before), "1969-12-31T23:59:59.999Z");
        assert_eq!(parse_timestamp("1970-01-01T00:00:00.1234567890Z"), None);
        assert_eq!(parse_timestamp("2026-10-08"), None);
        assert_eq!(parse_timestamp("2026-13-08T12:00:00Z"), None);
    }
}
