//! How a message's values cross to Postgres and back, as node-postgres moves
//! them for the TypeScript queue client: each parameter goes as text, which
//! Postgres reads by the type it gives the parameter, and each column of a
//! claimed row comes back as the JSON value a message's type reads.
//!
//! A value goes as its JSON text for a JSON column, as a Postgres array
//! literal for a list, and otherwise as itself: a string as it is, a number
//! or a boolean as JSON writes it. A string for a `UUID` column is read as
//! superscalar's `Identity.UUID` reads one, base62 or hyphenated, since a
//! Rust type's `Identity.UUID` serializes as base62, and goes hyphenated.
//! A location, `{lat, lon}`, goes to a `POINT` column as `(lon,lat)`: x is
//! the longitude and y the latitude. A duration's text (`1h30m0s`,
//! `-1.5s`, `250us`) goes to an `INTERVAL` column as its whole
//! microseconds, `[-]H:MM:SS.ffffff`, so its sign holds for the whole and a
//! nanosecond remainder is truncated toward zero, as the Go ORM's
//! `time.Duration` goes through pgx.
//!
//! A column comes back by its type: a boolean, an integer or a float as a
//! JSON number or boolean; a `NUMERIC` as the number its digits write; text
//! (`TEXT`, `VARCHAR`, `CITEXT`, an enum) as a string; a `UUID` hyphenated;
//! a `TIMESTAMPTZ` in RFC 3339 in UTC, as superscalar's `DateTime` writes
//! it (`2026-10-14T12:00:00.5Z`); a `DATE` as `YYYY-MM-DD` and a `TIME` as
//! `HH:MM:SS` with its fraction, as Postgres writes them; an `INET` as
//! Postgres writes it; a `POINT` as the location `{lat, lon}`; an
//! `INTERVAL` as its duration's text in the scalar core's canonical form,
//! a day 24 hours and a month 30 days, as pgx reads one; `JSON` and `JSONB`
//! as the value they hold; and an array as a list of its elements, `NULL`
//! as null. Any other type is refused, naming it.

use std::error::Error;
use std::fmt::Write as _;
use std::net::{Ipv4Addr, Ipv6Addr};

use bytes::BytesMut;
use serde_json::Value;
use tokio_postgres::types::{to_sql_checked, Format, FromSql, IsNull, Kind, ToSql, Type};

use super::canonical_decimal;
use super::duration::{format_duration, parse_duration};
use crate::uuid62::parse_uuid;

type BoxError = Box<dyn Error + Sync + Send>;

/// The microseconds from 1970-01-01 to 2000-01-01, Postgres's epoch.
const POSTGRES_EPOCH_MICROS: i64 = 946_684_800_000_000;

/// The days from 1970-01-01 to 2000-01-01.
const POSTGRES_EPOCH_DAYS: i64 = 10_957;

/// A parameter sent as text, which Postgres reads by the type it gives the
/// parameter; `None` is NULL.
#[derive(Clone, Debug, PartialEq, Eq)]
pub(crate) struct Text(pub(crate) Option<String>);

impl Text {
    pub(crate) fn of(value: impl ToString) -> Self {
        Self(Some(value.to_string()))
    }
}

impl ToSql for Text {
    fn to_sql(&self, _ty: &Type, out: &mut BytesMut) -> Result<IsNull, BoxError> {
        match &self.0 {
            None => Ok(IsNull::Yes),
            Some(text) => {
                out.extend_from_slice(text.as_bytes());
                Ok(IsNull::No)
            }
        }
    }

    fn accepts(_ty: &Type) -> bool {
        true
    }

    fn encode_format(&self, _ty: &Type) -> Format {
        Format::Text
    }

    to_sql_checked!();
}

/// Whether a column of `ty` holds JSON.
pub(crate) fn is_json(ty: &Type) -> bool {
    match ty.kind() {
        Kind::Domain(base) => is_json(base),
        _ => *ty == Type::JSON || *ty == Type::JSONB,
    }
}

/// The text of `value` for a parameter of `ty`, or `None` for null: its
/// JSON text when `json` says the column holds JSON, or `ty` is a JSON
/// type.
pub(crate) fn param_text(value: &Value, ty: &Type, json: bool) -> Result<Option<String>, String> {
    param_text_for(value, ty, json, false, false)
}

/// Like [`param_text`], with queue field marks for canonical `NUMERIC`
/// decimals (`numeric`) and pgvector `vector(n)` values (`vector`).
pub(crate) fn param_text_for(
    value: &Value,
    ty: &Type,
    json: bool,
    numeric_field: bool,
    vector_field: bool,
) -> Result<Option<String>, String> {
    if value.is_null() {
        return Ok(None);
    }
    if json || is_json(ty) {
        return serde_json::to_string(value)
            .map(Some)
            .map_err(|err| err.to_string());
    }
    match ty.kind() {
        Kind::Array(element) => {
            array_literal(value, element, numeric_field, vector_field).map(Some)
        }
        Kind::Domain(base) => param_text_for(value, base, false, numeric_field, vector_field),
        _ if *ty == Type::POINT => point_text(value).map(Some),
        _ if *ty == Type::INTERVAL => interval_text(value).map(Some),
        _ if vector_field || is_pgvector(ty) => vector_text(value).map(Some),
        _ if numeric_field => decimal_param_text(value).map(Some),
        _ => Ok(Some(scalar_text(value, ty))),
    }
}

/// A finite decimal value as canonical plain decimal text for a `NUMERIC` parameter.
fn decimal_param_text(value: &Value) -> Result<String, String> {
    match value {
        Value::String(text) => canonical_decimal(text),
        Value::Number(number) => canonical_decimal(&number.to_string()),
        other => Err(format!("{other} is no decimal")),
    }
}

/// A list of finite numbers in pgvector's text form, `[0.5,-1]`.
pub(crate) fn vector_text(value: &Value) -> Result<String, String> {
    let Value::Array(elements) = value else {
        return Err(format!("{value} is no vector, a list of numbers"));
    };
    let mut parts = Vec::with_capacity(elements.len());
    for elem in elements {
        let Some(n) = elem.as_f64().filter(|n| n.is_finite()) else {
            return Err(format!("{value} is no vector, a list of finite numbers"));
        };
        parts.push(n.to_string());
    }
    Ok(format!("[{}]", parts.join(",")))
}

/// A location, `{lat, lon}`, as the text of a `POINT`, `(x,y)`: x is the
/// longitude and y the latitude, each written as Rust writes the `f64`,
/// which reads back as the same number.
fn point_text(value: &Value) -> Result<String, String> {
    let coordinate = |name: &str| value.get(name).and_then(Value::as_f64);
    match (coordinate("lat"), coordinate("lon")) {
        (Some(lat), Some(lon)) => Ok(format!("({lon},{lat})")),
        _ => Err(format!("{value} is no location, {{lat, lon}}")),
    }
}

/// A duration's text as the text of an `INTERVAL` of its whole
/// microseconds, `[-]H:MM:SS.ffffff`, the remainder truncated toward zero.
/// Postgres gives the sign of this form to the whole time, where it would
/// give the sign of `-1h2m` to its hours alone.
fn interval_text(value: &Value) -> Result<String, String> {
    let Value::String(text) = value else {
        return Err(format!("{value} is no duration"));
    };
    let micros = parse_duration(text)? / 1_000;
    let whole = micros.unsigned_abs();
    let seconds = whole / 1_000_000;
    let fraction = whole % 1_000_000;
    let mut out = format!(
        "{}{}:{:02}:{:02}",
        if micros < 0 { "-" } else { "" },
        seconds / 3600,
        seconds / 60 % 60,
        seconds % 60
    );
    if fraction != 0 {
        let _ = write!(out, ".{fraction:06}");
    }
    Ok(out)
}

/// An `INTERVAL` in its binary form, microseconds, days and months, as its
/// nanoseconds: a day is 24 hours and a month 30 days, as pgx reads one
/// into a `time.Duration`.
fn interval_nanos(raw: &[u8]) -> Result<i128, BoxError> {
    let [m0, m1, m2, m3, m4, m5, m6, m7, d0, d1, d2, d3, n0, n1, n2, n3] = raw else {
        return Err("an INTERVAL of the wrong length".into());
    };
    let micros = i64::from_be_bytes([*m0, *m1, *m2, *m3, *m4, *m5, *m6, *m7]);
    let days = i32::from_be_bytes([*d0, *d1, *d2, *d3]);
    let months = i32::from_be_bytes([*n0, *n1, *n2, *n3]);
    const MICROS_PER_DAY: i128 = 86_400_000_000;
    let total = i128::from(micros)
        + i128::from(days) * MICROS_PER_DAY
        + i128::from(months) * 30 * MICROS_PER_DAY;
    Ok(total * 1_000)
}

/// A value of a column that is no list and holds no JSON, as text.
fn scalar_text(value: &Value, ty: &Type) -> String {
    match value {
        Value::String(text) if *ty == Type::UUID => {
            parse_uuid(text).map_or_else(|| text.clone(), |uuid| uuid.hyphenated().to_string())
        }
        Value::String(text) => text.clone(),
        // A number, a boolean, or a list or object, which Postgres reads
        // or refuses as its JSON text.
        other => other.to_string(),
    }
}

/// A list as a one-dimensional Postgres array literal of `element`s: each
/// element quoted, a quote or backslash in it escaped, and null `NULL`.
fn array_literal(
    value: &Value,
    element: &Type,
    numeric_field: bool,
    vector_field: bool,
) -> Result<String, String> {
    let Value::Array(items) = value else {
        return Err(format!("{value} is no list, which the column holds"));
    };
    let mut out = String::from("{");
    for (i, item) in items.iter().enumerate() {
        if i > 0 {
            out.push(',');
        }
        let Some(text) = param_text_for(item, element, false, numeric_field, vector_field)? else {
            out.push_str("NULL");
            continue;
        };
        out.push('"');
        for c in text.chars() {
            if c == '"' || c == '\\' {
                out.push('\\');
            }
            out.push(c);
        }
        out.push('"');
    }
    out.push('}');
    Ok(out)
}

/// A column of a claimed row as the JSON value it holds; see the module's
/// documentation. A NULL is read as `Option<Column>`'s `None`.
#[derive(Clone, Debug, PartialEq)]
pub(crate) struct Column(pub(crate) Value);

impl<'a> FromSql<'a> for Column {
    fn from_sql(ty: &Type, raw: &'a [u8]) -> Result<Self, BoxError> {
        decode(ty, raw).map(Column)
    }

    fn accepts(_ty: &Type) -> bool {
        true
    }
}

/// A `NUMERIC` (or `NUMERIC[]`) column decoded as canonical decimal string
/// text (`Generic.Decimal`), matching `orm::postgres` rather than decoding
/// `NUMERIC` as a JSON number.
#[derive(Clone, Debug, PartialEq)]
pub(crate) struct DecimalColumn(pub(crate) Value);

impl<'a> FromSql<'a> for DecimalColumn {
    fn from_sql(ty: &Type, raw: &'a [u8]) -> Result<Self, BoxError> {
        decode_decimal(ty, raw).map(DecimalColumn)
    }

    fn accepts(_ty: &Type) -> bool {
        true
    }
}

fn decode_decimal(ty: &Type, raw: &[u8]) -> Result<Value, BoxError> {
    match ty.kind() {
        Kind::Array(_) => {
            let elements = Vec::<Option<DecimalColumn>>::from_sql(ty, raw)?;
            return Ok(Value::Array(
                elements
                    .into_iter()
                    .map(|element| element.map_or(Value::Null, |DecimalColumn(value)| value))
                    .collect(),
            ));
        }
        Kind::Domain(base) => return decode_decimal(base, raw),
        _ => {}
    }
    if *ty == Type::NUMERIC {
        let text = numeric(raw)?;
        return canonical_decimal(&text)
            .map(Value::String)
            .map_err(Into::into);
    }
    decode(ty, raw)
}

/// Whether a column's type is one of pgvector's dense vectors,
/// `vector(n)` or `halfvec(n)` (`@halfvec`), which cross as the same text,
/// `[0.5,-1]`.
pub(crate) fn is_pgvector(ty: &Type) -> bool {
    matches!(ty.name(), "vector" | "halfvec")
}

/// A pgvector `vector(n)` in its text form (`[0.5,-1]`) or binary form
/// (`u16 dim`, `u16 unused == 0`, `dim` big-endian `f32` values) as a JSON
/// array of finite numbers. With `half`, a `halfvec(n)`, whose binary form
/// holds big-endian half-precision values (`f16`) in place of the `f32`s.
pub(crate) fn decode_vector(raw: &[u8], half: bool) -> Result<Value, BoxError> {
    vector_numbers(raw, half)?
        .into_iter()
        .map(float)
        .collect::<Result<Vec<_>, _>>()
        .map(Value::Array)
}

/// The finite numbers of a pgvector value, text or binary; `half` reads
/// the binary form as a `halfvec`'s.
pub(crate) fn vector_numbers(raw: &[u8], half: bool) -> Result<Vec<f64>, BoxError> {
    if let Ok(text) = std::str::from_utf8(raw) {
        let trimmed = text.trim();
        if let Some(inner) = trimmed.strip_prefix('[').and_then(|s| s.strip_suffix(']')) {
            let inner = inner.trim();
            if inner.is_empty() {
                return Ok(Vec::new());
            }
            let mut out = Vec::new();
            for part in inner.split(',') {
                let n: f64 = part.trim().parse()?;
                if !n.is_finite() {
                    return Err(format!("{text:?} is no vector, a list of finite numbers").into());
                }
                out.push(n);
            }
            return Ok(out);
        }
    }
    let width = if half { 2 } else { 4 };
    if raw.len() >= 4 {
        let dim = usize::from(u16::from_be_bytes([raw[0], raw[1]]));
        let unused = u16::from_be_bytes([raw[2], raw[3]]);
        if unused == 0 && raw.len() == 4 + dim * width {
            let mut out = Vec::with_capacity(dim);
            for chunk in raw[4..].chunks_exact(width) {
                let n = if half {
                    half_to_f64(u16::from_be_bytes([chunk[0], chunk[1]]))
                } else {
                    f64::from(f32::from_be_bytes([chunk[0], chunk[1], chunk[2], chunk[3]]))
                };
                if !n.is_finite() {
                    return Err("a pgvector value holding a number that is not finite".into());
                }
                out.push(n);
            }
            return Ok(out);
        }
    }
    Err("a column of a vector type holding no pgvector value".into())
}

/// An IEEE 754 half-precision number's bits as the `f64` it is exactly.
pub(crate) fn half_to_f64(bits: u16) -> f64 {
    let sign = if bits & 0x8000 == 0 { 1.0 } else { -1.0 };
    let exponent = i32::from((bits >> 10) & 0x1f);
    let fraction = f64::from(bits & 0x03ff);
    match exponent {
        0 => sign * fraction * 2f64.powi(-24),
        0x1f if fraction == 0.0 => sign * f64::INFINITY,
        0x1f => f64::NAN,
        _ => sign * (1.0 + fraction / 1024.0) * 2f64.powi(exponent - 15),
    }
}

fn decode(ty: &Type, raw: &[u8]) -> Result<Value, BoxError> {
    match ty.kind() {
        Kind::Array(_) => {
            let elements = Vec::<Option<Column>>::from_sql(ty, raw)?;
            return Ok(Value::Array(
                elements
                    .into_iter()
                    .map(|element| element.map_or(Value::Null, |Column(value)| value))
                    .collect(),
            ));
        }
        Kind::Domain(base) => return decode(base, raw),
        Kind::Enum(_) => return Ok(Value::from(std::str::from_utf8(raw)?)),
        _ => {}
    }
    if ty.name() == "citext" {
        return Ok(Value::from(std::str::from_utf8(raw)?));
    }
    if is_pgvector(ty) {
        return decode_vector(raw, ty.name() == "halfvec");
    }
    if let Some(value) = decode_number(ty, raw)? {
        return Ok(value);
    }
    Ok(match *ty {
        Type::TEXT | Type::VARCHAR | Type::BPCHAR | Type::NAME | Type::UNKNOWN => {
            Value::from(String::from_sql(ty, raw)?)
        }
        Type::UUID => Value::from(uuid::Uuid::from_sql(ty, raw)?.hyphenated().to_string()),
        Type::TIMESTAMPTZ => Value::from(timestamp(i64::from_sql(&Type::INT8, raw)?, true)),
        Type::TIMESTAMP => Value::from(timestamp(i64::from_sql(&Type::INT8, raw)?, false)),
        Type::DATE => Value::from(date(i32::from_sql(&Type::INT4, raw)?)),
        Type::TIME => Value::from(time(i64::from_sql(&Type::INT8, raw)?)),
        Type::JSON => serde_json::from_slice(raw)?,
        Type::JSONB => match raw.split_first() {
            Some((1, text)) => serde_json::from_slice(text)?,
            _ => return Err("a JSONB value of a version other than 1".into()),
        },
        Type::INET | Type::CIDR => Value::from(inet(raw, *ty == Type::CIDR)?),
        Type::POINT => point(raw)?,
        Type::INTERVAL => Value::from(format_duration(interval_nanos(raw)?)),
        _ => {
            return Err(format!(
                "a column of type {}, which the Rust queue client does not read",
                ty.name()
            )
            .into())
        }
    })
}

/// A boolean or a number column as its JSON value, or `None` for a column
/// of another type.
fn decode_number(ty: &Type, raw: &[u8]) -> Result<Option<Value>, BoxError> {
    Ok(Some(match *ty {
        Type::BOOL => Value::from(bool::from_sql(ty, raw)?),
        Type::INT2 => Value::from(i16::from_sql(ty, raw)?),
        Type::INT4 => Value::from(i32::from_sql(ty, raw)?),
        Type::INT8 => Value::from(i64::from_sql(ty, raw)?),
        Type::FLOAT4 => float(f64::from(f32::from_sql(ty, raw)?))?,
        Type::FLOAT8 => float(f64::from_sql(ty, raw)?)?,
        Type::NUMERIC => serde_json::from_str(&numeric(raw)?)
            .map_err(|_| "a NUMERIC that is not a number, which JSON cannot hold")?,
        _ => return Ok(None),
    }))
}

/// A `POINT` in its binary form, x then y, as the location it holds,
/// `{lat: y, lon: x}`.
fn point(raw: &[u8]) -> Result<Value, BoxError> {
    if raw.len() != 16 {
        return Err("a POINT of the wrong length".into());
    }
    let lon = f64::from_sql(&Type::FLOAT8, &raw[..8])?;
    let lat = f64::from_sql(&Type::FLOAT8, &raw[8..])?;
    let mut location = serde_json::Map::new();
    location.insert("lat".into(), float(lat)?);
    location.insert("lon".into(), float(lon)?);
    Ok(Value::Object(location))
}

/// A float as a JSON number; JSON has no NaN or infinity.
fn float(value: f64) -> Result<Value, BoxError> {
    serde_json::Number::from_f64(value)
        .map(Value::Number)
        .ok_or_else(|| format!("{value}, which JSON cannot hold").into())
}

/// A `NUMERIC` in its binary form, written as Postgres writes it: its
/// digits, with its scale's places after the point.
pub(crate) fn numeric(raw: &[u8]) -> Result<String, BoxError> {
    let word = |i: usize| -> Result<u16, BoxError> {
        raw.get(i..i + 2)
            .map(|b| u16::from_be_bytes([b[0], b[1]]))
            .ok_or_else(|| "a NUMERIC cut short".into())
    };
    let ndigits = usize::from(word(0)?);
    let weight = i32::from(i16::from_be_bytes(word(2)?.to_be_bytes()));
    let sign = word(4)?;
    let scale = usize::from(word(6)?);
    let negative = match sign {
        0x0000 => false,
        0x4000 => true,
        0xC000 => return Ok("NaN".to_string()),
        0xD000 => return Ok("Infinity".to_string()),
        0xF000 => return Ok("-Infinity".to_string()),
        _ => return Err(format!("a NUMERIC of sign {sign:#x}").into()),
    };
    let mut digits = Vec::with_capacity(ndigits);
    for i in 0..ndigits {
        digits.push(word(8 + 2 * i)?);
    }
    // The base-10000 digit at position i, where 0 is the one the weight
    // counts from; a position outside the digits is zero.
    let digit = |i: i32| {
        usize::try_from(i)
            .ok()
            .and_then(|i| digits.get(i).copied())
            .unwrap_or(0)
    };
    let mut out = String::new();
    if negative {
        out.push('-');
    }
    if weight < 0 {
        out.push('0');
    } else {
        for i in 0..=weight {
            let d = digit(i);
            let _ = if i == 0 {
                write!(out, "{d}")
            } else {
                write!(out, "{d:04}")
            };
        }
    }
    if scale > 0 {
        let mut fraction = String::new();
        let mut i = weight + 1;
        while fraction.len() < scale {
            let _ = write!(fraction, "{:04}", digit(i));
            i += 1;
        }
        fraction.truncate(scale);
        out.push('.');
        out.push_str(&fraction);
    }
    Ok(out)
}

/// A timestamp, microseconds since 2000-01-01, in RFC 3339 as Go's
/// `RFC3339Nano` writes it and superscalar's `DateTime` serializes it:
/// the fraction without its trailing zeros, none when it is zero, and `Z`
/// in UTC when `zone`; a timestamp without a zone has none.
pub(crate) fn timestamp(micros: i64, zone: bool) -> String {
    match micros {
        i64::MAX => return "infinity".to_string(),
        i64::MIN => return "-infinity".to_string(),
        _ => {}
    }
    let unix = micros.saturating_add(POSTGRES_EPOCH_MICROS);
    let seconds = unix.div_euclid(1_000_000);
    let (year, month, day) = crate::civil::from_days(seconds.div_euclid(86_400));
    let of_day = seconds.rem_euclid(86_400);
    format!(
        "{year:04}-{month:02}-{day:02}T{:02}:{:02}:{:02}{}{}",
        of_day / 3600,
        of_day % 3600 / 60,
        of_day % 60,
        fraction(unix.rem_euclid(1_000_000)),
        if zone { "Z" } else { "" }
    )
}

/// A date, days since 2000-01-01, as `YYYY-MM-DD`.
pub(crate) fn date(days: i32) -> String {
    match days {
        i32::MAX => return "infinity".to_string(),
        i32::MIN => return "-infinity".to_string(),
        _ => {}
    }
    let (year, month, day) = crate::civil::from_days(i64::from(days) + POSTGRES_EPOCH_DAYS);
    format!("{year:04}-{month:02}-{day:02}")
}

/// A time of day, microseconds since midnight, as Postgres writes it:
/// `HH:MM:SS`, and the fraction without its trailing zeros.
pub(crate) fn time(micros: i64) -> String {
    let seconds = micros.div_euclid(1_000_000);
    format!(
        "{:02}:{:02}:{:02}{}",
        seconds / 3600,
        seconds % 3600 / 60,
        seconds % 60,
        fraction(micros.rem_euclid(1_000_000))
    )
}

/// Microseconds as a second's fraction: `.5` for 500000, nothing for 0.
fn fraction(micros: i64) -> String {
    if micros == 0 {
        return String::new();
    }
    let digits = format!(".{micros:06}");
    digits.trim_end_matches('0').to_string()
}

/// An `INET` or `CIDR` in its binary form, written as Postgres writes it:
/// the address, then the prefix length for a network, or a host address
/// with less than every bit.
fn inet(raw: &[u8], cidr: bool) -> Result<String, BoxError> {
    let [family, bits, _, len, address @ ..] = raw else {
        return Err("an INET cut short".into());
    };
    if address.len() != usize::from(*len) {
        return Err("an INET of the wrong length".into());
    }
    let (text, all) = match (family, address) {
        (2, &[a, b, c, d]) => (Ipv4Addr::new(a, b, c, d).to_string(), 32),
        (3, octets) if octets.len() == 16 => {
            let mut bytes = [0; 16];
            bytes.copy_from_slice(octets);
            (Ipv6Addr::from(bytes).to_string(), 128)
        }
        _ => return Err(format!("an INET of family {family}").into()),
    };
    Ok(if cidr || *bits != all {
        format!("{text}/{bits}")
    } else {
        text
    })
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::json;

    fn numeric_bytes(weight: i16, sign: u16, scale: u16, digits: &[u16]) -> Vec<u8> {
        let mut raw = Vec::new();
        raw.extend_from_slice(&u16::try_from(digits.len()).unwrap().to_be_bytes());
        raw.extend_from_slice(&weight.to_be_bytes());
        raw.extend_from_slice(&sign.to_be_bytes());
        raw.extend_from_slice(&scale.to_be_bytes());
        for d in digits {
            raw.extend_from_slice(&d.to_be_bytes());
        }
        raw
    }

    #[test]
    fn a_numeric_is_its_digits_to_its_scale() {
        let cases: [(i16, u16, u16, &[u16], &str); 8] = [
            (0, 0, 0, &[], "0"),
            (0, 0, 2, &[12, 3400], "12.34"),
            (1, 0x4000, 0, &[1, 2345], "-12345"),
            (-1, 0, 7, &[1, 2340], "0.0001234"),
            (-2, 0, 5, &[1000], "0.00001"),
            (2, 0, 1, &[1], "100000000.0"),
            (0, 0xC000, 0, &[], "NaN"),
            (0, 0xD000, 0, &[], "Infinity"),
        ];
        for (weight, sign, scale, digits, want) in cases {
            let raw = numeric_bytes(weight, sign, scale, digits);
            assert_eq!(numeric(&raw).unwrap(), want, "{digits:?} at {weight}");
        }
        assert!(numeric(&[0, 1]).is_err());
    }

    #[test]
    fn a_timestamp_is_rfc_3339_without_trailing_zeros() {
        // 2026-10-14T12:00:00Z, microseconds since 2000-01-01.
        let noon = (20_740 - 10_957) * 86_400 * 1_000_000 + 12 * 3600 * 1_000_000;
        assert_eq!(timestamp(noon, true), "2026-10-14T12:00:00Z");
        assert_eq!(timestamp(noon + 500_000, true), "2026-10-14T12:00:00.5Z");
        assert_eq!(
            timestamp(noon + 123_456, false),
            "2026-10-14T12:00:00.123456"
        );
        assert_eq!(timestamp(-1, true), "1999-12-31T23:59:59.999999Z");
        assert_eq!(timestamp(i64::MAX, true), "infinity");
        assert_eq!(date(0), "2000-01-01");
        assert_eq!(date(-1), "1999-12-31");
        assert_eq!(date(i32::MIN), "-infinity");
        assert_eq!(time(0), "00:00:00");
        assert_eq!(
            time(((13 * 60 + 5) * 60 + 9) * 1_000_000 + 10),
            "13:05:09.00001"
        );
    }

    #[test]
    fn an_inet_is_postgress_text() {
        assert_eq!(
            inet(&[2, 32, 0, 4, 10, 0, 0, 1], false).unwrap(),
            "10.0.0.1"
        );
        assert_eq!(
            inet(&[2, 8, 0, 4, 10, 0, 0, 0], false).unwrap(),
            "10.0.0.0/8"
        );
        assert_eq!(
            inet(&[2, 32, 1, 4, 10, 0, 0, 1], true).unwrap(),
            "10.0.0.1/32"
        );
        let mut v6 = vec![3, 128, 0, 16];
        v6.extend_from_slice(&Ipv6Addr::LOCALHOST.octets());
        assert_eq!(inet(&v6, false).unwrap(), "::1");
        assert!(inet(&[2, 32, 0, 4, 10], false).is_err());
    }

    #[test]
    fn a_parameter_is_its_text_for_its_column() {
        let text = |value: Value, ty: &Type, json: bool| param_text(&value, ty, json).unwrap();
        assert_eq!(text(json!(null), &Type::TEXT, false), None);
        assert_eq!(
            text(json!("a b"), &Type::TEXT, false).as_deref(),
            Some("a b")
        );
        assert_eq!(text(json!(42), &Type::INT8, false).as_deref(), Some("42"));
        assert_eq!(
            text(json!(0.5), &Type::FLOAT8, false).as_deref(),
            Some("0.5")
        );
        assert_eq!(
            text(json!(true), &Type::BOOL, false).as_deref(),
            Some("true")
        );
        assert_eq!(
            text(json!({"a": [1, "x"]}), &Type::JSONB, false).as_deref(),
            Some(r#"{"a":[1,"x"]}"#)
        );
        assert_eq!(
            text(json!("held"), &Type::TEXT, true).as_deref(),
            Some(r#""held""#),
            "a JSON column's string is its JSON text"
        );
        let uuid = uuid::Uuid::parse_str("123e4567-e89b-12d3-a456-426614174000").unwrap();
        let base62 = crate::uuid62::uuid_to_base62(uuid);
        assert_eq!(
            text(json!(base62), &Type::UUID, false).as_deref(),
            Some("123e4567-e89b-12d3-a456-426614174000")
        );
        assert_eq!(
            text(json!("not a uuid"), &Type::UUID, false).as_deref(),
            Some("not a uuid"),
            "Postgres refuses it"
        );
        assert_eq!(
            text(
                json!(["a", "b \"c\"", "back\\slash", "x,y", "{}", "NULL", "", null]),
                &Type::TEXT_ARRAY,
                false
            )
            .as_deref(),
            Some(r#"{"a","b \"c\"","back\\slash","x,y","{}","NULL","",NULL}"#)
        );
        assert_eq!(
            text(json!([base62]), &Type::UUID_ARRAY, false).as_deref(),
            Some(r#"{"123e4567-e89b-12d3-a456-426614174000"}"#)
        );
        assert_eq!(
            text(json!([]), &Type::INT8_ARRAY, false).as_deref(),
            Some("{}")
        );
        assert!(param_text(&json!("x"), &Type::TEXT_ARRAY, false).is_err());
    }

    #[test]
    fn a_column_is_the_json_its_type_holds() {
        let column = |ty: &Type, raw: &[u8]| decode(ty, raw).unwrap();
        assert_eq!(column(&Type::BOOL, &[1]), json!(true));
        assert_eq!(column(&Type::INT8, &7_i64.to_be_bytes()), json!(7));
        assert_eq!(column(&Type::FLOAT8, &0.25_f64.to_be_bytes()), json!(0.25));
        assert!(decode(&Type::FLOAT8, &f64::NAN.to_be_bytes()).is_err());
        assert_eq!(column(&Type::TEXT, b"hi"), json!("hi"));
        let citext = Type::new("citext".into(), 99_999, Kind::Simple, "public".into());
        assert_eq!(
            column(&citext, b"Ada@Example.com"),
            json!("Ada@Example.com")
        );
        let mood = Type::new(
            "mood".into(),
            99_998,
            Kind::Enum(vec!["sad".into(), "ok".into()]),
            "public".into(),
        );
        assert_eq!(column(&mood, b"ok"), json!("ok"));
        assert_eq!(column(&Type::JSON, br#"{"a":1}"#), json!({"a": 1}));
        assert_eq!(column(&Type::JSONB, b"\x01[1,2]"), json!([1, 2]));
        assert!(decode(&Type::JSONB, b"\x02[1,2]").is_err());
        let err = decode(&Type::BOX, &[0; 32]).unwrap_err().to_string();
        assert_eq!(
            err,
            "a column of type box, which the Rust queue client does not read"
        );
    }

    #[test]
    fn a_location_is_a_point_whose_x_is_the_longitude() {
        let text = |value: Value| param_text(&value, &Type::POINT, false);
        assert_eq!(
            text(json!({"lat": 37.7749, "lon": -122.4194}))
                .unwrap()
                .as_deref(),
            Some("(-122.4194,37.7749)")
        );
        assert_eq!(
            text(json!({"lat": 0, "lon": 1e-7})).unwrap().as_deref(),
            Some("(0.0000001,0)")
        );
        assert_eq!(
            text(json!({"lat": 1})).unwrap_err(),
            r#"{"lat":1} is no location, {lat, lon}"#
        );
        assert_eq!(
            text(json!("(1,2)")).unwrap_err(),
            r#""(1,2)" is no location, {lat, lon}"#
        );
        let mut raw = (-122.4194_f64).to_be_bytes().to_vec();
        raw.extend_from_slice(&37.7749_f64.to_be_bytes());
        assert_eq!(
            decode(&Type::POINT, &raw).unwrap(),
            json!({"lat": 37.7749, "lon": -122.4194})
        );
        assert!(decode(&Type::POINT, &raw[..8]).is_err());
    }

    #[test]
    fn a_durations_text_reads_as_its_nanoseconds_in_every_unit_the_scalar_takes() {
        for (text, nanos) in [
            ("0", 0),
            ("0s", 0),
            ("1h30m0s", 5_400_000_000_000),
            ("90m", 5_400_000_000_000),
            ("1.5s", 1_500_000_000),
            ("-1h2m3.5s", -3_723_500_000_000),
            ("+500ms", 500_000_000),
            ("250us", 250_000),
            ("250\u{00b5}s", 250_000),
            ("250\u{03bc}s", 250_000),
            ("1500ns", 1_500),
            (".5s", 500_000_000),
            ("2562047h47m16.854775807s", i128::from(i64::MAX)),
        ] {
            assert_eq!(parse_duration(text), Ok(nanos), "{text}");
        }
        for text in ["", "-", "1", "1d", "s", "1h-2m", "1.2.3s"] {
            assert_eq!(
                parse_duration(text),
                Err(format!("{text:?} is no duration")),
                "{text}"
            );
        }
    }

    #[test]
    fn a_duration_writes_the_interval_of_its_whole_microseconds() {
        let text = |value: &str| param_text(&json!(value), &Type::INTERVAL, false).unwrap();
        assert_eq!(text("1h30m0s").as_deref(), Some("1:30:00"));
        assert_eq!(text("26h0m0.000001s").as_deref(), Some("26:00:00.000001"));
        assert_eq!(text("-1h2m3.5s").as_deref(), Some("-1:02:03.500000"));
        assert_eq!(text("1500ns").as_deref(), Some("0:00:00.000001"));
        assert_eq!(text("-1500ns").as_deref(), Some("-0:00:00.000001"));
        assert_eq!(text("999ns").as_deref(), Some("0:00:00"));
        assert_eq!(
            param_text(&json!(90), &Type::INTERVAL, false).unwrap_err(),
            "90 is no duration"
        );
    }

    #[test]
    fn an_interval_reads_as_its_duration_a_day_24_hours_and_a_month_30_days() {
        let interval = |micros: i64, days: i32, months: i32| {
            let mut raw = micros.to_be_bytes().to_vec();
            raw.extend_from_slice(&days.to_be_bytes());
            raw.extend_from_slice(&months.to_be_bytes());
            decode(&Type::INTERVAL, &raw).unwrap()
        };
        let hour = 3_600_000_000;
        assert_eq!(interval(0, 0, 0), json!("0s"));
        assert_eq!(interval(90 * 60_000_000, 0, 0), json!("1h30m0s"));
        assert_eq!(interval(26 * hour + 1, 0, 0), json!("26h0m0.000001s"));
        assert_eq!(interval(-3_723_500_000, 0, 0), json!("-1h2m3.5s"));
        assert_eq!(interval(250, 0, 0), json!("250us"));
        assert_eq!(interval(-1, 0, 0), json!("-1us"));
        assert_eq!(interval(1_500_000, 0, 0), json!("1.5s"));
        assert_eq!(interval(90_000_000, 0, 0), json!("1m30s"));
        assert_eq!(interval(500_000, 0, 0), json!("500ms"));
        assert_eq!(interval(2 * hour, 1, 0), json!("26h0m0s"));
        assert_eq!(interval(2 * hour, -1, 0), json!("-22h0m0s"));
        assert_eq!(interval(-hour, 1, 1), json!("743h0m0s"));
        assert_eq!(interval(0, 0, 14), json!("10080h0m0s"));
        assert!(decode(&Type::INTERVAL, &[0; 12]).is_err());
        assert_eq!(format_duration(1_500), "1500ns");
    }

    fn array_bytes(element_ty: &Type, elements: &[Option<Vec<u8>>]) -> Vec<u8> {
        let mut raw = Vec::new();
        if elements.is_empty() {
            raw.extend_from_slice(&0_i32.to_be_bytes());
            raw.extend_from_slice(&0_i32.to_be_bytes());
            raw.extend_from_slice(&element_ty.oid().to_be_bytes());
            return raw;
        }
        let has_null = i32::from(elements.iter().any(Option::is_none));
        raw.extend_from_slice(&1_i32.to_be_bytes());
        raw.extend_from_slice(&has_null.to_be_bytes());
        raw.extend_from_slice(&element_ty.oid().to_be_bytes());
        raw.extend_from_slice(&i32::try_from(elements.len()).unwrap().to_be_bytes());
        raw.extend_from_slice(&1_i32.to_be_bytes());
        for element in elements {
            match element {
                None => raw.extend_from_slice(&(-1_i32).to_be_bytes()),
                Some(bytes) => {
                    raw.extend_from_slice(&i32::try_from(bytes.len()).unwrap().to_be_bytes());
                    raw.extend_from_slice(bytes);
                }
            }
        }
        raw
    }

    fn point_bytes(lat: f64, lon: f64) -> Vec<u8> {
        let mut raw = lon.to_be_bytes().to_vec();
        raw.extend_from_slice(&lat.to_be_bytes());
        raw
    }

    fn interval_bytes(micros: i64, days: i32, months: i32) -> Vec<u8> {
        let mut raw = micros.to_be_bytes().to_vec();
        raw.extend_from_slice(&days.to_be_bytes());
        raw.extend_from_slice(&months.to_be_bytes());
        raw
    }

    #[test]
    fn a_point_array_encodes_and_decodes_each_location() {
        assert_eq!(
            param_text(
                &json!([
                    {"lat": 37.7749, "lon": -122.4194},
                    {"lat": -33.8688, "lon": 151.2093},
                ]),
                &Type::POINT_ARRAY,
                false,
            )
            .unwrap()
            .as_deref(),
            Some(r#"{"(-122.4194,37.7749)","(151.2093,-33.8688)"}"#)
        );
        assert_eq!(
            param_text(
                &json!([{"lat": 0.0, "lon": 0.0}, null]),
                &Type::POINT_ARRAY,
                false,
            )
            .unwrap()
            .as_deref(),
            Some(r#"{"(0,0)",NULL}"#)
        );
        assert_eq!(
            param_text(&json!([]), &Type::POINT_ARRAY, false)
                .unwrap()
                .as_deref(),
            Some("{}")
        );
        assert!(param_text(&json!([{"lat": 1}]), &Type::POINT_ARRAY, false).is_err());
        assert!(param_text(&json!({"lat": 1, "lon": 2}), &Type::POINT_ARRAY, false).is_err());

        let raw = array_bytes(
            &Type::POINT,
            &[
                Some(point_bytes(37.7749, -122.4194)),
                None,
                Some(point_bytes(-33.8688, 151.2093)),
            ],
        );
        assert_eq!(
            decode(&Type::POINT_ARRAY, &raw).unwrap(),
            json!([
                {"lat": 37.7749, "lon": -122.4194},
                null,
                {"lat": -33.8688, "lon": 151.2093},
            ])
        );
        assert_eq!(
            decode(&Type::POINT_ARRAY, &array_bytes(&Type::POINT, &[])).unwrap(),
            json!([])
        );
        assert!(decode(
            &Type::POINT_ARRAY,
            &array_bytes(&Type::POINT, &[Some(vec![0; 8])])
        )
        .is_err());
    }

    #[test]
    fn an_interval_array_encodes_and_decodes_each_duration() {
        assert_eq!(
            param_text(
                &json!(["26h0m0.0000015s", "-1m30.25s", "90m", "-1500ns"]),
                &Type::INTERVAL_ARRAY,
                false,
            )
            .unwrap()
            .as_deref(),
            Some(r#"{"26:00:00.000001","-0:01:30.250000","1:30:00","-0:00:00.000001"}"#)
        );
        assert_eq!(
            param_text(&json!(["250us", null]), &Type::INTERVAL_ARRAY, false)
                .unwrap()
                .as_deref(),
            Some(r#"{"0:00:00.000250",NULL}"#)
        );
        assert_eq!(
            param_text(&json!([]), &Type::INTERVAL_ARRAY, false)
                .unwrap()
                .as_deref(),
            Some("{}")
        );
        assert!(param_text(&json!(["1 day"]), &Type::INTERVAL_ARRAY, false).is_err());
        assert!(param_text(&json!("1s"), &Type::INTERVAL_ARRAY, false).is_err());

        let hour = 3_600_000_000;
        let raw = array_bytes(
            &Type::INTERVAL,
            &[
                Some(interval_bytes(26 * hour + 1, 0, 0)),
                None,
                Some(interval_bytes(-hour, 1, 1)),
                Some(interval_bytes(250, 0, 0)),
            ],
        );
        assert_eq!(
            decode(&Type::INTERVAL_ARRAY, &raw).unwrap(),
            json!(["26h0m0.000001s", null, "743h0m0s", "250us"])
        );
        assert_eq!(
            decode(&Type::INTERVAL_ARRAY, &array_bytes(&Type::INTERVAL, &[])).unwrap(),
            json!([])
        );
        assert!(decode(
            &Type::INTERVAL_ARRAY,
            &array_bytes(&Type::INTERVAL, &[Some(vec![0; 12])])
        )
        .is_err());
    }

    fn vector_bytes(values: &[f32]) -> Vec<u8> {
        let mut raw = Vec::with_capacity(4 + values.len() * 4);
        raw.extend_from_slice(&u16::try_from(values.len()).unwrap().to_be_bytes());
        raw.extend_from_slice(&0_u16.to_be_bytes());
        for v in values {
            raw.extend_from_slice(&v.to_be_bytes());
        }
        raw
    }

    #[test]
    fn numeric_fields_decode_as_canonical_decimal_strings() {
        assert_eq!(
            param_text_for(&json!("007.50"), &Type::NUMERIC, false, true, false)
                .unwrap()
                .as_deref(),
            Some("7.5")
        );
        assert_eq!(
            param_text_for(
                &json!(["01.20", "-0.00", null]),
                &Type::NUMERIC_ARRAY,
                false,
                true,
                false
            )
            .unwrap()
            .as_deref(),
            Some(r#"{"1.2","0",NULL}"#)
        );
        assert!(param_text_for(&json!("NaN"), &Type::NUMERIC, false, true, false).is_err());

        let raw_12_30 = numeric_bytes(0, 0, 2, &[12, 3000]);
        let raw_neg_zero = numeric_bytes(0, 0x4000, 2, &[]);
        let raw_nan = numeric_bytes(0, 0xC000, 0, &[]);
        assert_eq!(
            decode_decimal(&Type::NUMERIC, &raw_12_30).unwrap(),
            json!("12.3")
        );
        assert_eq!(
            decode_decimal(&Type::NUMERIC, &raw_neg_zero).unwrap(),
            json!("0")
        );
        assert!(decode_decimal(&Type::NUMERIC, &raw_nan).is_err());

        let raw_arr = array_bytes(&Type::NUMERIC, &[Some(raw_12_30), None, Some(raw_neg_zero)]);
        assert_eq!(
            decode_decimal(&Type::NUMERIC_ARRAY, &raw_arr).unwrap(),
            json!(["12.3", null, "0"])
        );
    }

    #[test]
    fn vectors_and_vector_arrays_encode_and_decode_text_and_binary() {
        let vector_ty = Type::new("vector".into(), 99_901, Kind::Simple, "public".into());
        let vector_array_ty = Type::new(
            "_vector".into(),
            99_902,
            Kind::Array(vector_ty.clone()),
            "public".into(),
        );

        assert_eq!(
            param_text(&json!([0.5, -1, 2]), &vector_ty, false)
                .unwrap()
                .as_deref(),
            Some("[0.5,-1,2]")
        );
        assert_eq!(
            param_text(&json!([[0.5, -1], [1, 2]]), &vector_array_ty, false)
                .unwrap()
                .as_deref(),
            Some(r#"{"[0.5,-1]","[1,2]"}"#)
        );
        assert_eq!(
            param_text(&json!([]), &vector_array_ty, false)
                .unwrap()
                .as_deref(),
            Some("{}")
        );
        assert!(param_text(&json!("[0.5,-1]"), &vector_ty, false).is_err());
        assert!(param_text(&json!([0.5, "x"]), &vector_ty, false).is_err());

        // Text and binary pgvector decode.
        assert_eq!(
            decode(&vector_ty, b"[0.5,-1,2]").unwrap(),
            json!([0.5, -1.0, 2.0])
        );
        assert_eq!(decode(&vector_ty, b"[]").unwrap(), json!([]));
        assert_eq!(
            decode(&vector_ty, &vector_bytes(&[0.5, -1.0, 2.0])).unwrap(),
            json!([0.5, -1.0, 2.0])
        );
        assert!(decode(&vector_ty, &vector_bytes(&[f32::NAN])).is_err());
        assert!(decode(&vector_ty, &[0, 1, 0, 1, 0, 0, 0, 0]).is_err());

        // Binary _vector (vector(n)[]) array decode.
        let raw_arr = array_bytes(
            &vector_ty,
            &[
                Some(vector_bytes(&[0.5, -1.0])),
                None,
                Some(vector_bytes(&[1.0, 2.0])),
            ],
        );
        assert_eq!(
            decode(&vector_array_ty, &raw_arr).unwrap(),
            json!([[0.5, -1.0], null, [1.0, 2.0]])
        );
        assert_eq!(
            decode(&vector_array_ty, &array_bytes(&vector_ty, &[])).unwrap(),
            json!([])
        );
    }

    /// A halfvec(n)'s binary form: dimensions, an unused u16, then each
    /// number's half-precision bits, big-endian.
    fn halfvec_bytes(bits: &[u16]) -> Vec<u8> {
        let mut raw = Vec::with_capacity(4 + bits.len() * 2);
        raw.extend_from_slice(&u16::try_from(bits.len()).unwrap().to_be_bytes());
        raw.extend_from_slice(&0_u16.to_be_bytes());
        for b in bits {
            raw.extend_from_slice(&b.to_be_bytes());
        }
        raw
    }

    #[test]
    fn halfvecs_and_halfvec_arrays_encode_and_decode_text_and_binary() {
        let halfvec_ty = Type::new("halfvec".into(), 99_903, Kind::Simple, "public".into());
        let halfvec_array_ty = Type::new(
            "_halfvec".into(),
            99_904,
            Kind::Array(halfvec_ty.clone()),
            "public".into(),
        );

        // A halfvec's text is a vector's.
        assert_eq!(
            param_text(&json!([0.5, -1, 2]), &halfvec_ty, false)
                .unwrap()
                .as_deref(),
            Some("[0.5,-1,2]")
        );
        assert_eq!(
            param_text(&json!([[0.5, -1], [1, 2]]), &halfvec_array_ty, false)
                .unwrap()
                .as_deref(),
            Some(r#"{"[0.5,-1]","[1,2]"}"#)
        );
        assert_eq!(
            decode(&halfvec_ty, b"[0.5,-1,2]").unwrap(),
            json!([0.5, -1.0, 2.0])
        );

        // 0.5 is 0x3800, -1 is 0xbc00, 2 is 0x4000, 65504 (the largest)
        // is 0x7bff, and the smallest subnormal, 2^-24, is 0x0001.
        assert_eq!(
            decode(&halfvec_ty, &halfvec_bytes(&[0x3800, 0xbc00, 0x4000])).unwrap(),
            json!([0.5, -1.0, 2.0])
        );
        assert_eq!(
            decode(&halfvec_ty, &halfvec_bytes(&[0x7bff, 0x0001, 0x0000])).unwrap(),
            json!([65504.0, 2f64.powi(-24), 0.0])
        );
        // Infinity and NaN are no vector's numbers.
        assert!(decode(&halfvec_ty, &halfvec_bytes(&[0x7c00])).is_err());
        assert!(decode(&halfvec_ty, &halfvec_bytes(&[0x7e00])).is_err());
        // A vector's binary form is no halfvec's: its length does not fit.
        assert!(decode(&halfvec_ty, &vector_bytes(&[0.5, -1.0, 2.0])).is_err());

        let raw_arr = array_bytes(
            &halfvec_ty,
            &[
                Some(halfvec_bytes(&[0x3800, 0xbc00])),
                None,
                Some(halfvec_bytes(&[0x3c00, 0x4000])),
            ],
        );
        assert_eq!(
            decode(&halfvec_array_ty, &raw_arr).unwrap(),
            json!([[0.5, -1.0], null, [1.0, 2.0]])
        );
    }
}
