//! HTTP-specific time conversions. The timestamp grammar and Gregorian
//! arithmetic are shared with the audit reader.

use std::time::{SystemTime, UNIX_EPOCH};

pub(crate) use superschematic_schema_runtime::civil::*;

/// `t` as a V4 signature's `X-Goog-Date` writes it, in UTC to the second:
/// `20310301T123456Z`. A time before the epoch is the epoch.
#[cfg(feature = "gcs")]
pub(crate) fn basic_timestamp(t: SystemTime) -> String {
    let seconds = t.duration_since(UNIX_EPOCH).unwrap_or_default().as_secs();
    let ((year, month, day), (hour, minute, second)) = parts(seconds.into());
    format!("{year:04}{month:02}{day:02}T{hour:02}{minute:02}{second:02}Z")
}

/// Signed milliseconds, truncating a duration shorter than a millisecond
/// toward the epoch, as the ORM and identity service do.
pub(crate) fn unix_millis(t: SystemTime) -> i64 {
    match t.duration_since(UNIX_EPOCH) {
        Ok(after) => i64::try_from(after.as_millis()).unwrap_or(i64::MAX),
        Err(before) => -i64::try_from(before.duration().as_millis()).unwrap_or(i64::MAX),
    }
}

/// Millisecond wire timestamps in logs, providers, agent activity and
/// moderation clamp times before the Unix epoch to the epoch.
pub(crate) fn wire_millis(time: SystemTime) -> String {
    format_rfc3339(unix_millis(time).max(0).into(), Precision::Millis)
}

#[cfg(any(feature = "postgres", feature = "sqlite"))]
pub(crate) fn column_millis(text: &str) -> Option<i64> {
    parse_timestamp(text, Syntax::Column).map(|at| at.millis())
}

#[cfg(feature = "identity")]
pub(crate) fn identity_time(text: &str) -> Option<SystemTime> {
    parse_timestamp(text, Syntax::Identity)?.system_time()
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::time::Duration;

    #[test]
    fn a_day_is_its_gregorian_date() {
        assert_eq!(from_days(0), (1970, 1, 1));
        assert_eq!(from_days(10_957), (2000, 1, 1));
        assert_eq!(from_days(11_016), (2000, 2, 29));
        assert_eq!(from_days(-1), (1969, 12, 31));
        assert_eq!(from_days(20_740), (2026, 10, 14));
    }

    #[test]
    fn wire_times_require_a_complete_valid_timestamp() {
        assert_eq!(parse_rfc3339("1970-01-01t00:00:00z"), Some(UNIX_EPOCH));
        assert_eq!(
            parse_rfc3339("1970-01-01T00:30:00.001234567+00:30"),
            Some(UNIX_EPOCH + Duration::from_nanos(1_234_567))
        );
        for invalid in [
            "1969-12-31T23:59:59.999Z",
            "1970-01-01 00:00:00Z",
            "1970-01-01T00:00:00+01",
            "1970-01-01T00:00:00+0100",
            "1970-01-01T00:00:00.1234567890Z",
            "1970-01-01T00:00:00",
            "1970-02-29T00:00:00Z",
            "1970-01-01T00:00:00-01:60",
            "1970-01-01T00:00:00+24:00",
            "1970-01-01T00:00:00Zjunk",
            "1970-01-01T00:00:00+\u{20ac}00",
            "1970-01-01T00:00:0\u{20ac}Z",
        ] {
            assert_eq!(parse_rfc3339(invalid), None, "{invalid}");
        }
    }

    #[test]
    fn database_offsets_and_fractions_follow_the_column_grammar() {
        let column = |text| parse_timestamp(text, Syntax::Column).map(|at| at.millis());
        assert_eq!(column("1970-01-01 01:29:59.9999999999+0130"), Some(-1));
        assert_eq!(column("1970-01-01 01:30:00+01"), None);
        assert_eq!(column("1970-01-01 01:30:00"), None);
        let audit = |text| parse_timestamp(text, Syntax::Audit).map(|at| at.micros());
        assert_eq!(audit("1970-01-01 00:59:59.9999999999+01"), Some(-1));
        assert_eq!(audit("1970-01-01 01:30:00+0130"), None);
        assert_eq!(audit("1970-01-01 01:30:00"), None);
        assert_eq!(
            format_rfc3339(-1, Precision::Micros),
            "1969-12-31T23:59:59.999999Z"
        );
        assert_eq!(
            wire_millis(UNIX_EPOCH - Duration::from_secs(1)),
            "1970-01-01T00:00:00.000Z"
        );
    }

    #[cfg(feature = "gcs")]
    #[test]
    fn a_gcs_timestamp_reads_and_writes() {
        use std::time::{Duration, UNIX_EPOCH};
        for days in [-1, 0, 10_957, 11_016, 20_740, 22_339] {
            let (year, month, day) = from_days(days);
            assert_eq!(to_days(year, month, day), days);
        }
        let at = UNIX_EPOCH + Duration::from_secs(1_930_134_896);
        assert_eq!(basic_timestamp(at), "20310301T123456Z");
        assert_eq!(parse_rfc3339("2031-03-01T12:34:56Z"), Some(at));
        assert_eq!(
            parse_rfc3339("2031-03-01T12:34:56.25Z"),
            Some(at + Duration::from_millis(250))
        );
        assert_eq!(parse_rfc3339("2031-03-01T14:34:56+02:00"), Some(at));
        assert_eq!(parse_rfc3339("2031-03-01T11:04:56-01:30"), Some(at));
        for bad in [
            "",
            "2031-03-01",
            "2031-03-01T12:34:56",
            "2031-13-01T12:34:56Z",
            "2031-03-01T12:34:56.Z",
            "2031-03-01T12:34:56+0200",
        ] {
            assert_eq!(parse_rfc3339(bad), None, "{bad}");
        }
    }
}
