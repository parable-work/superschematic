//! The proleptic Gregorian calendar of days counted from 1970-01-01, and an
//! instant as JavaScript's `toISOString` writes it: the one copy the
//! behaviors, the handler and the adapters share. The core reads no clock;
//! these are pure functions of the numbers they take.
//!
//! Both directions are Howard Hinnant's algorithms over eras of 400 years
//! that start on 1 March, so a leap day is an era's last. They hold for
//! any day before or after the epoch: a year is astronomical (year 0 is
//! 1 BC, -1 is 2 BC), as JavaScript's `Date` counts years.

/// The milliseconds of a day.
const DAY_MS: i64 = 86_400_000;

/// The year, month (1 to 12) and day (1 to 31) a count of days from
/// 1970-01-01 falls on: Howard Hinnant's `civil_from_days`.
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

/// The count of days from 1970-01-01 to a date, its month 1 to 12: Howard
/// Hinnant's `days_from_civil`, the inverse of [`from_days`]. A day past its
/// month's last counts on into the next month.
pub fn to_days(year: i64, month: i64, day: i64) -> i64 {
    let year = if month <= 2 { year - 1 } else { year };
    let era = year.div_euclid(400);
    let yoe = year.rem_euclid(400);
    let mp = if month > 2 { month - 3 } else { month + 9 };
    let doy = (153 * mp + 2) / 5 + day - 1;
    let doe = yoe * 365 + yoe / 4 - yoe / 100 + doy;
    era * 146_097 + doe - 719_468
}

/// The ISO 8601 text of a time in epoch milliseconds, as JavaScript's
/// `toISOString` writes it (`2026-02-01T00:00:00.000Z`, a year past 9999 or
/// before 0 as a signed six-digit one): the form a row holds a date-time
/// in and a table's API gives one in; `None` past 8.64e15 ms either side of
/// the epoch, where `toISOString` throws.
pub fn iso_of(ms: i64) -> Option<String> {
    if ms.unsigned_abs() > 8_640_000_000_000_000 {
        return None;
    }
    let (year, month, day) = from_days(ms.div_euclid(DAY_MS));
    let of_day = ms.rem_euclid(DAY_MS);
    let year = match year {
        0..=9999 => format!("{year:04}"),
        _ if year < 0 => format!("-{:06}", -year),
        _ => format!("+{year:06}"),
    };
    Some(format!(
        "{year}-{month:02}-{day:02}T{:02}:{:02}:{:02}.{:03}Z",
        of_day / 3_600_000,
        of_day / 60_000 % 60,
        of_day / 1000 % 60,
        of_day % 1000
    ))
}

/// A wall date-time's canonical text (`Temporal.LocalDateTime`),
/// `2026-10-31T09:00:00`, of any text of one: a `T`, a `t` or a space
/// between the date and the time, the seconds or none, a fraction of up to
/// nine digits, and no zone or offset. The seconds are always written, a
/// fraction only when not zero. `None` for any other text.
pub fn wall_text(text: &str) -> Option<String> {
    let digits = |part: &str| !part.is_empty() && part.bytes().all(|b| b.is_ascii_digit());
    let sep = text.find(['T', 't', ' '])?;
    let (date, clock) = (&text[..sep], text.get(sep + 1..)?);
    let year = date.len().checked_sub(6).filter(|year| *year >= 4)?;
    let b = date.as_bytes();
    if !date.is_ascii()
        || !digits(&date[..year])
        || b[year] != b'-'
        || !digits(&date[year + 1..year + 3])
        || b[year + 3] != b'-'
        || !digits(&date[year + 4..])
    {
        return None;
    }
    let c = clock.as_bytes();
    if !clock.is_ascii()
        || c.len() < 5
        || !digits(&clock[..2])
        || c[2] != b':'
        || !digits(&clock[3..5])
    {
        return None;
    }
    let (mut seconds, mut fraction) = ("00", "");
    let rest = &clock[5..];
    if !rest.is_empty() {
        if rest.len() < 3 || !rest.starts_with(':') || !digits(&rest[1..3]) {
            return None;
        }
        seconds = &rest[1..3];
        let rest = &rest[3..];
        if !rest.is_empty() {
            if rest.len() < 2 || rest.len() > 10 || !rest.starts_with('.') || !digits(&rest[1..]) {
                return None;
            }
            fraction = rest[1..].trim_end_matches('0');
        }
    }
    let mut out = format!("{date}T{}:{seconds}", &clock[..5]);
    if !fraction.is_empty() {
        out.push('.');
        out.push_str(fraction);
    }
    Some(out)
}

/// The days since 1970-01-01 for a calendar date written as `YYYY-MM-DD`.
/// A date has exactly four unsigned year digits and no time or zone.
pub fn date_of(text: &str) -> Option<i64> {
    if text.len() != 10 {
        return None;
    }
    let mut at = Cursor {
        text: text.as_bytes(),
        at: 0,
    };
    let year = i64::from(at.digits(4)?);
    at.month_day(year)
}

/// Epoch milliseconds from RFC 3339 text, with `T` or a space between the
/// date and the time, any number of fraction digits (past the third
/// dropped) and `Z`, an offset, or no zone, which is UTC: what
/// `toISOString` writes and what Postgres's `to_jsonb` of a timestamp
/// writes in any session time zone.
pub fn ms_of(text: &str) -> Option<i64> {
    let mut at = Cursor {
        text: text.as_bytes(),
        at: 0,
    };
    let sign = match at.peek() {
        Some(b'+') => {
            at.at += 1;
            1
        }
        Some(b'-') => {
            at.at += 1;
            -1
        }
        _ => 0,
    };
    let year = at.digits(if sign == 0 { 4 } else { 6 })? as i64 * if sign < 0 { -1 } else { 1 };
    let days = at.month_day(year)?;
    match at.next()? {
        b'T' | b't' | b' ' => {}
        _ => return None,
    }
    let hour = at.digits(2)? as i64;
    at.expect(b':')?;
    let minute = at.digits(2)? as i64;
    let mut second = 0;
    let mut fraction = 0;
    if at.peek() == Some(b':') {
        at.at += 1;
        second = at.digits(2)? as i64;
        if at.peek() == Some(b'.') || at.peek() == Some(b',') {
            at.at += 1;
            fraction = at.fraction()?;
        }
    }
    if hour > 23 || minute > 59 || second > 60 {
        return None;
    }
    let offset = at.offset()?;
    if at.at != at.text.len() {
        return None;
    }
    Some(days * DAY_MS + hour * 3_600_000 + minute * 60_000 + second * 1000 + fraction - offset)
}

struct Cursor<'a> {
    text: &'a [u8],
    at: usize,
}

impl Cursor<'_> {
    fn peek(&self) -> Option<u8> {
        self.text.get(self.at).copied()
    }

    fn next(&mut self) -> Option<u8> {
        let byte = self.peek()?;
        self.at += 1;
        Some(byte)
    }

    fn expect(&mut self, byte: u8) -> Option<()> {
        (self.next()? == byte).then_some(())
    }

    fn digits(&mut self, count: usize) -> Option<u32> {
        let mut n = 0;
        for _ in 0..count {
            let byte = self.next()?;
            if !byte.is_ascii_digit() {
                return None;
            }
            n = n * 10 + u32::from(byte - b'0');
        }
        Some(n)
    }

    /// Finish a date after its year, checking both parts before counting days.
    fn month_day(&mut self, year: i64) -> Option<i64> {
        self.expect(b'-')?;
        let month = self.digits(2)?;
        self.expect(b'-')?;
        let day = self.digits(2)?;
        if !(1..=12).contains(&month) || day < 1 || day > days_in_month(year, month) {
            return None;
        }
        Some(to_days(year, i64::from(month), i64::from(day)))
    }

    /// A fraction's milliseconds: its first three digits, the rest dropped.
    fn fraction(&mut self) -> Option<i64> {
        let start = self.at;
        let mut millis = 0;
        while let Some(byte) = self.peek().filter(u8::is_ascii_digit) {
            if self.at - start < 3 {
                millis = millis * 10 + i64::from(byte - b'0');
            }
            self.at += 1;
        }
        let read = self.at - start;
        if read == 0 {
            return None;
        }
        for _ in read..3 {
            millis *= 10;
        }
        Some(millis)
    }

    /// The zone's offset east of UTC in milliseconds: 0 for `Z` or none,
    /// else `±HH`, `±HHMM`, `±HH:MM` or `±HH:MM:SS`.
    fn offset(&mut self) -> Option<i64> {
        let sign = match self.peek() {
            None => return Some(0),
            Some(b'Z' | b'z') => {
                self.at += 1;
                return Some(0);
            }
            Some(b'+') => 1,
            Some(b'-') => -1,
            Some(_) => return None,
        };
        self.at += 1;
        let hours = i64::from(self.digits(2)?);
        let mut minutes = 0;
        let mut seconds = 0;
        if self.peek() == Some(b':') {
            self.at += 1;
        }
        if self.peek().is_some() {
            minutes = i64::from(self.digits(2)?);
            if self.peek() == Some(b':') {
                self.at += 1;
                seconds = i64::from(self.digits(2)?);
            }
        }
        Some(sign * (hours * 3_600_000 + minutes * 60_000 + seconds * 1000))
    }
}

fn is_leap(year: i64) -> bool {
    (year % 4 == 0 && year % 100 != 0) || year % 400 == 0
}

fn days_in_month(year: i64, month: u32) -> u32 {
    match month {
        2 if is_leap(year) => 29,
        2 => 28,
        4 | 6 | 9 | 11 => 30,
        _ => 31,
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn calendar_dates_require_unsigned_digits_and_a_real_day() {
        assert_eq!(date_of("1969-12-31"), Some(-1));
        assert_eq!(date_of("1970-01-01"), Some(0));
        assert_eq!(date_of("2000-02-29"), Some(to_days(2000, 2, 29)));
        assert_eq!(date_of("0000-02-29"), Some(to_days(0, 2, 29)));
        for invalid in [
            "+026-01-05",
            "2026-+1-05",
            "2026-01-+5",
            "2026-02-00",
            "2026-13-01",
            "1900-02-29",
            "2026-04-31",
            "2026-1-05",
            "2026-01-05Z",
            "2026-\u{e9}-05",
        ] {
            assert_eq!(date_of(invalid), None, "{invalid}");
        }
    }

    #[test]
    fn a_wall_date_time_is_its_canonical_text() {
        for (text, want) in [
            ("2026-10-31T09:00", Some("2026-10-31T09:00:00")),
            ("2026-10-31T09:00:00", Some("2026-10-31T09:00:00")),
            ("2026-10-31 09:00:30.250000", Some("2026-10-31T09:00:30.25")),
            ("2026-10-31t09:00:05.000", Some("2026-10-31T09:00:05")),
            ("12026-01-01T00:00", Some("12026-01-01T00:00:00")),
            ("2026-10-31T09:00:00Z", None),
            ("2026-10-31T09:00:00+01:00", None),
            ("2026-10-31T09:00:00.", None),
            ("2026-10-31T9:00", None),
            ("2026-10-31", None),
            ("soon", None),
            ("", None),
        ] {
            assert_eq!(wall_text(text).as_deref(), want, "{text}");
        }
    }

    #[test]
    fn a_day_is_its_gregorian_date_and_back() {
        for (days, date) in [
            (0, (1970, 1, 1)),
            (-1, (1969, 12, 31)),
            (10_957, (2000, 1, 1)),
            (11_016, (2000, 2, 29)),
            (11_017, (2000, 3, 1)),
            (20_740, (2026, 10, 14)),
            (47_541, (2100, 3, 1)),
            // Year 0, a leap year, and the year before it.
            (-719_468, (0, 3, 1)),
            (-719_469, (0, 2, 29)),
            (-719_528, (0, 1, 1)),
            (-719_529, (-1, 12, 31)),
        ] {
            assert_eq!(from_days(days), date, "{days}");
            assert_eq!(to_days(date.0, date.1, date.2), days, "{date:?}");
        }
        for days in [
            -100_000_000,
            -800_000,
            -1,
            0,
            1,
            20_000,
            2_000_000,
            100_000_000,
        ] {
            let (year, month, day) = from_days(days);
            assert_eq!(to_days(year, month, day), days, "{days}");
        }
        // A day past a month's last is the next month's.
        assert_eq!(to_days(2026, 2, 29), to_days(2026, 3, 1));
    }

    #[test]
    fn an_instant_is_written_as_javascripts_to_iso_string_writes_it() {
        // Each recorded from Node.js's Date.prototype.toISOString.
        for (ms, text) in [
            (0, Some("1970-01-01T00:00:00.000Z")),
            (1_000_000, Some("1970-01-01T00:16:40.000Z")),
            (1_767_225_600_000, Some("2026-01-01T00:00:00.000Z")),
            (1_769_904_000_123, Some("2026-02-01T00:00:00.123Z")),
            (951_782_400_000, Some("2000-02-29T00:00:00.000Z")),
            (-1, Some("1969-12-31T23:59:59.999Z")),
            (-62_167_219_200_000, Some("0000-01-01T00:00:00.000Z")),
            (-62_198_755_200_000, Some("-000001-01-01T00:00:00.000Z")),
            (253_402_300_800_000, Some("+010000-01-01T00:00:00.000Z")),
            (8_640_000_000_000_000, Some("+275760-09-13T00:00:00.000Z")),
            (-8_640_000_000_000_000, Some("-271821-04-20T00:00:00.000Z")),
            (8_640_000_000_000_001, None),
            (-8_640_000_000_000_001, None),
        ] {
            assert_eq!(iso_of(ms).as_deref(), text, "{ms}");
        }
    }
}
