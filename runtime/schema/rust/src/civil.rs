//! Shared UTC calendar arithmetic and timestamp grammars. This internal
//! interface is also used by the HTTP runtime's wire and database codecs.

use std::time::{Duration, SystemTime, UNIX_EPOCH};

/// The year, month (1 to 12) and day (1 to 31) of `days` since 1970-01-01:
/// Howard Hinnant's `civil_from_days`.
pub fn from_days(days: i64) -> (i64, i64, i64) {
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
pub fn to_days(year: i64, month: i64, day: i64) -> i64 {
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
pub fn parts(seconds: i128) -> ((i64, i64, i64), (i64, i64, i64)) {
    // Even a u64 of seconds fits in an i64 of days.
    let days = seconds.div_euclid(86_400) as i64;
    let rest = seconds.rem_euclid(86_400) as i64;
    (from_days(days), (rest / 3600, rest % 3600 / 60, rest % 60))
}

/// The Unix second of a valid date and clock time. The RFC 3339 reader
/// handles a leap second separately. An HTTP date never accepts one.
pub fn utc_seconds(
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

pub enum Precision {
    Seconds,
    Millis,
    Micros,
}

/// UTC text of the number of `precision` units since the Unix epoch.
/// The wide input also holds the MCP clock's unsigned seconds and millis.
pub fn format_rfc3339(unix: i128, precision: Precision) -> String {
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
pub fn format_timestamp(seconds: i128, fraction: impl std::fmt::Display, zone: bool) -> String {
    let ((year, month, day), (hour, minute, second)) = parts(seconds);
    let zone = if zone { "Z" } else { "" };
    format!("{year:04}-{month:02}-{day:02}T{hour:02}:{minute:02}:{second:02}{fraction}{zone}")
}

/// The wire grammar and the database spellings each caller can receive.
/// All accept T/t, Z/z and a colon-separated offset. Only the database
/// spellings permit a space in place of T.
#[derive(Clone, Copy, PartialEq, Eq)]
pub enum Syntax {
    Rfc3339,
    /// ORM and SQLite queue rows also permit +HHMM.
    Column,
    /// Audit accepts Postgres's +HH but always requires a zone.
    Audit,
    /// Identity stores accept both short forms and a missing zone (UTC).
    Identity,
}

/// Retain the original fraction for SQLite, including trailing zeros.
pub struct Timestamp<'a> {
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

    pub fn millis(&self) -> i64 {
        self.seconds * 1_000 + self.subsecond(3)
    }

    pub fn micros(&self) -> i64 {
        self.seconds * 1_000_000 + self.subsecond(6)
    }

    pub fn utc_text(&self) -> String {
        format_timestamp(self.seconds.into(), self.fraction, true)
    }

    pub fn system_time(&self) -> Option<SystemTime> {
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
pub fn parse_rfc3339(text: &str) -> Option<SystemTime> {
    let at = parse_timestamp(text, Syntax::Rfc3339)?;
    if at.seconds < 0 {
        return None;
    }
    at.system_time()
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
        Syntax::Identity if rest.is_empty() => return Some(0),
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

pub fn parse_timestamp(text: &str, syntax: Syntax) -> Option<Timestamp<'_>> {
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
