//! The proleptic Gregorian date of a day since the Unix epoch, for the times
//! the log writes, the dates and timestamps a queue's claim reads (D65), a
//! provider's and a confirmation's times, the identity store's timestamps and
//! the repositories' calendar: the one copy of Howard Hinnant's algorithms in
//! this crate, for any day before or after the epoch (year 0 is 1 BC).

use std::time::{Duration, SystemTime, UNIX_EPOCH};

/// The year, month (1 to 12) and day (1 to 31) of `days` since 1970-01-01:
/// Howard Hinnant's `civil_from_days`.
pub(crate) fn from_days(days: i64) -> (i64, i64, i64) {
    let z = days + 719_468;
    let era = z.div_euclid(146_097);
    let doe = z.rem_euclid(146_097);
    let yoe = (doe - doe / 1460 + doe / 36_524 - doe / 146_096) / 365;
    let doy = doe - (365 * yoe + yoe / 4 - yoe / 100);
    let mp = (5 * doy + 2) / 153;
    let day = doy - (153 * mp + 2) / 5 + 1;
    let month = if mp < 10 { mp + 3 } else { mp - 9 };
    let year = yoe + era * 400 + i64::from(month <= 2);
    (year, month, day)
}

/// The days since 1970-01-01 of a proleptic Gregorian date: Howard
/// Hinnant's `days_from_civil`.
pub(crate) fn to_days(year: i64, month: i64, day: i64) -> i64 {
    let year = if month <= 2 { year - 1 } else { year };
    let era = year.div_euclid(400);
    let yoe = year.rem_euclid(400);
    let mp = if month > 2 { month - 3 } else { month + 9 };
    let doy = (153 * mp + 2) / 5 + day - 1;
    let doe = yoe * 365 + yoe / 4 - yoe / 100 + doy;
    era * 146_097 + doe - 719_468
}

/// Calendar date and wall clock in UTC. The hour, minute and second of a
/// pre-epoch instant belong to the previous day, hence Euclidean division.
pub(crate) fn parts(seconds: i128) -> ((i64, i64, i64), (i64, i64, i64)) {
    // Even a u64 of seconds fits in an i64 of days.
    let days = seconds.div_euclid(86_400) as i64;
    let rest = seconds.rem_euclid(86_400) as i64;
    (from_days(days), (rest / 3600, rest % 3600 / 60, rest % 60))
}

/// The Unix second of a valid date and clock time. The RFC 3339 reader
/// handles a leap second separately. An HTTP date never accepts one.
pub(crate) fn utc_seconds(
    year: i64,
    month: i64,
    day: i64,
    hour: i64,
    minute: i64,
    second: i64,
) -> Option<i64> {
    if !(1..=12).contains(&month)
        || !(1..=31).contains(&day)
        || hour > 23
        || minute > 59
        || second > 59
    {
        return None;
    }
    let days = to_days(year, month, day);
    if from_days(days) != (year, month, day) {
        return None;
    }
    Some(days * 86_400 + hour * 3600 + minute * 60 + second)
}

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

pub(crate) enum Precision {
    Seconds,
    Millis,
    Micros,
}

/// UTC text of the number of `precision` units since the Unix epoch.
/// The wide input also holds the MCP clock's unsigned seconds and millis.
pub(crate) fn format_rfc3339(unix: i128, precision: Precision) -> String {
    match precision {
        Precision::Seconds => format_timestamp(unix, "", true),
        Precision::Millis => format_timestamp(
            unix.div_euclid(1_000),
            format_args!(".{:03}", unix.rem_euclid(1_000)),
            true,
        ),
        Precision::Micros => format_timestamp(
            unix.div_euclid(1_000_000),
            format_args!(".{:06}", unix.rem_euclid(1_000_000)),
            true,
        ),
    }
}

/// The variable-width forms keep or trim their own fraction (including
/// its dot). A Postgres timestamp without a zone omits the Z.
pub(crate) fn format_timestamp(
    seconds: i128,
    fraction: impl std::fmt::Display,
    zone: bool,
) -> String {
    let ((year, month, day), (hour, minute, second)) = parts(seconds);
    let zone = if zone { "Z" } else { "" };
    format!("{year:04}-{month:02}-{day:02}T{hour:02}:{minute:02}:{second:02}{fraction}{zone}")
}

/// Millisecond wire timestamps in logs, providers, agent activity and
/// moderation clamp times before the Unix epoch to the epoch.
pub(crate) fn wire_millis(time: SystemTime) -> String {
    format_rfc3339(unix_millis(time).max(0).into(), Precision::Millis)
}

/// The wire grammar and the database spellings each caller can receive.
/// All accept T/t, Z/z and a colon-separated offset. Only the database
/// spellings permit a space in place of T.
#[derive(Clone, Copy, PartialEq, Eq)]
pub(crate) enum Syntax {
    Rfc3339,
    /// ORM and SQLite queue rows also permit +HHMM.
    Column,
    /// Audit accepts Postgres's +HH but always requires a zone.
    Audit,
    /// Identity stores accept both short forms and a missing zone (UTC).
    #[cfg(feature = "identity")]
    Identity,
}

/// Retain the original fraction for SQLite, including trailing zeros.
pub(crate) struct Timestamp<'a> {
    seconds: i64,
    fraction: &'a str,
}

impl Timestamp<'_> {
    /// Truncate extra digits and pad short fractions without allocating.
    fn subsecond(&self, digits: usize) -> i64 {
        self.fraction
            .bytes()
            .skip(1)
            .chain(std::iter::repeat(b'0'))
            .take(digits)
            .fold(0, |n, b| n * 10 + i64::from(b - b'0'))
    }

    pub(crate) fn millis(&self) -> i64 {
        self.seconds * 1_000 + self.subsecond(3)
    }

    pub(crate) fn micros(&self) -> i64 {
        self.seconds * 1_000_000 + self.subsecond(6)
    }

    #[cfg(feature = "sqlite")]
    pub(crate) fn utc_text(&self) -> String {
        format_timestamp(self.seconds.into(), self.fraction, true)
    }

    fn system_time(&self) -> Option<SystemTime> {
        let duration = Duration::from_secs(self.seconds.unsigned_abs());
        let whole = if self.seconds < 0 {
            UNIX_EPOCH.checked_sub(duration)?
        } else {
            UNIX_EPOCH.checked_add(duration)?
        };
        whole.checked_add(Duration::from_nanos(self.subsecond(9) as u64))
    }
}

/// Reads an RFC 3339 wire timestamp, as Cloud Storage writes an object's
/// `updated`. This wire reader rejects pre-epoch times.
pub(crate) fn parse_rfc3339(text: &str) -> Option<SystemTime> {
    let at = parse_timestamp(text, Syntax::Rfc3339)?;
    if at.seconds < 0 {
        return None;
    }
    at.system_time()
}

#[cfg(any(feature = "postgres", feature = "sqlite"))]
pub(crate) fn column_millis(text: &str) -> Option<i64> {
    parse_timestamp(text, Syntax::Column).map(|at| at.millis())
}

#[cfg(feature = "identity")]
pub(crate) fn identity_time(text: &str) -> Option<SystemTime> {
    parse_timestamp(text, Syntax::Identity)?.system_time()
}

fn number(digits: &[u8]) -> Option<i64> {
    digits.iter().try_fold(0, |n, &digit| {
        digit
            .is_ascii_digit()
            .then(|| n * 10 + i64::from(digit - b'0'))
    })
}

fn offset(rest: &[u8], syntax: Syntax) -> Option<i64> {
    let (short, compact) = match syntax {
        Syntax::Rfc3339 => (false, false),
        Syntax::Column => (false, true),
        Syntax::Audit => (true, false),
        #[cfg(feature = "identity")]
        Syntax::Identity if rest.is_empty() => return Some(0),
        #[cfg(feature = "identity")]
        Syntax::Identity => (true, true),
    };
    let (sign, hours, minutes) = match rest {
        b"Z" | b"z" => return Some(0),
        [sign, h1, h2, b':', m1, m2] => (sign, [*h1, *h2], [*m1, *m2]),
        [sign, h1, h2, m1, m2] if compact => (sign, [*h1, *h2], [*m1, *m2]),
        [sign, h1, h2] if short => (sign, [*h1, *h2], [b'0'; 2]),
        _ => return None,
    };
    let (hours, minutes) = (number(&hours)?, number(&minutes)?);
    if hours > 23 || minutes > 59 {
        return None;
    }
    let seconds = hours * 3600 + minutes * 60;
    match sign {
        b'+' => Some(seconds),
        b'-' => Some(-seconds),
        _ => None,
    }
}

pub(crate) fn parse_timestamp(text: &str, syntax: Syntax) -> Option<Timestamp<'_>> {
    let b = text.as_bytes();
    if b.len() < 19 || b[4] != b'-' || b[7] != b'-' || b[13] != b':' || b[16] != b':' {
        return None;
    }
    match b[10] {
        b'T' | b't' => {}
        b' ' if syntax != Syntax::Rfc3339 => {}
        _ => return None,
    }
    let second = number(&b[17..19])?;
    // Keep the existing leap-second convention: :60 rolls into the next minute.
    let leap = i64::from(second == 60);
    let seconds = utc_seconds(
        number(&b[..4])?,
        number(&b[5..7])?,
        number(&b[8..10])?,
        number(&b[11..13])?,
        number(&b[14..16])?,
        second - leap,
    )? + leap;
    let mut rest = text.get(19..)?;
    let mut fraction = "";
    if let Some(after) = rest.strip_prefix('.') {
        let digits = after.bytes().take_while(u8::is_ascii_digit).count();
        if digits == 0 || (digits > 9 && !matches!(syntax, Syntax::Column | Syntax::Audit)) {
            return None;
        }
        (fraction, rest) = rest.split_at(digits + 1);
    }
    Some(Timestamp {
        seconds: seconds - offset(rest.as_bytes(), syntax)?,
        fraction,
    })
}

#[cfg(test)]
mod tests {
    use super::*;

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
