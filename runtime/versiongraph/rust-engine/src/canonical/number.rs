//! The integer, number, decimal and vector rules.

use std::sync::LazyLock;

use regex::Regex;
use serde_json::Value;

use super::describe;

static INTEGER_PATTERN: LazyLock<Regex> =
    LazyLock::new(|| Regex::new(r"^-?(0|[1-9][0-9]*)$").expect("integer pattern"));
static NUMBER_PATTERN: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(r"^(-?)(0|[1-9][0-9]*)(?:\.([0-9]+))?(?:[eE]([+-]?[0-9]+))?$")
        .expect("number pattern")
});
static DECIMAL_PATTERN: LazyLock<Regex> =
    LazyLock::new(|| Regex::new(r"^([+-]?)([0-9]+)(?:\.([0-9]+))?$").expect("decimal pattern"));

/// Keeps an integer's digits exactly, however wide: an optional minus and no
/// leading zeros. A fraction or an exponent is refused. -0 needs no rule:
/// `serde_json` reads it as the integer 0, which writes `0`.
pub(super) fn integer_rule(value: &Value) -> Result<String, String> {
    let Value::Number(n) = value else {
        return Err(format!("{} is not an integer", describe(value)));
    };
    let text = n.to_string();
    if !INTEGER_PATTERN.is_match(&text) {
        return Err(format!("{} is not an integer", describe(value)));
    }
    Ok(text)
}

/// Writes a number's exact decimal value in the layout ECMAScript's
/// `Number::toString` uses: plain digits while the decimal point falls
/// within 21 digits of the first and no more than 6 zeros follow it, else
/// one digit, a fraction and an exponent with its sign (`1e+21`, `1.5e-7`).
/// Trailing zeros go (`1.50` is `1.5`), and -0 is 0; the digits are never
/// rounded.
pub(super) fn number_rule(value: &Value) -> Result<String, String> {
    let Value::Number(n) = value else {
        return Err(format!("{} is not a number", describe(value)));
    };
    let text = n.to_string();
    let Some(m) = NUMBER_PATTERN.captures(&text) else {
        return Err(format!("{text:?} is not a JSON number"));
    };
    let negative = &m[1] == "-";
    let whole = &m[2];
    let fraction = m.get(3).map_or("", |f| f.as_str());
    let exponent: i64 = match m.get(4) {
        None => 0,
        Some(e) => e
            .as_str()
            .parse::<i32>()
            .map_err(|_| format!("the exponent of {text} is out of range"))?
            .into(),
    };
    // The value is 0.digits * 10^point.
    let digits = format!("{whole}{fraction}");
    let mut point = whole.len() as i64 + exponent;
    let trimmed = digits.trim_start_matches('0');
    point -= (digits.len() - trimmed.len()) as i64;
    let digits = trimmed.trim_end_matches('0');
    if digits.is_empty() {
        return Ok("0".to_owned());
    }
    let sign = if negative { "-" } else { "" };
    let k = digits.len() as i64;
    if k <= point && point <= 21 {
        return Ok(format!(
            "{sign}{digits}{}",
            "0".repeat((point - k) as usize)
        ));
    }
    if 0 < point && point <= 21 {
        let (before, after) = digits.split_at(point as usize);
        return Ok(format!("{sign}{before}.{after}"));
    }
    if -6 < point && point <= 0 {
        return Ok(format!("{sign}0.{}{digits}", "0".repeat((-point) as usize)));
    }
    let e = point - 1;
    let exponent_sign = if e < 0 { "-" } else { "+" };
    let mut mantissa = digits[..1].to_owned();
    if k > 1 {
        mantissa.push('.');
        mantissa.push_str(&digits[1..]);
    }
    Ok(format!("{sign}{mantissa}e{exponent_sign}{}", e.abs()))
}

/// Bounds the exponent of a number the decimal rule writes out: the digits a
/// NUMERIC holds before its point, more than it holds after.
const MAX_DECIMAL_EXPONENT: usize = 131_072;

/// Writes an exact decimal in plain notation as a JSON string: an optional `-`
/// (never `+`, never `-0`), no leading zeros except a single `0`, and no
/// trailing fraction zeros. Reads a JSON string (the schema runtime's form) in
/// plain notation, or a JSON number: `to_jsonb` of `NUMERIC`, which has no
/// exponent, or the constant of an epoch step, which may have one (#1254).
pub(super) fn decimal_rule(value: &Value) -> Result<String, String> {
    let (text, pattern) = match value {
        Value::String(s) => (s.clone(), &DECIMAL_PATTERN),
        Value::Number(n) => (n.to_string(), &NUMBER_PATTERN),
        _ => return Err(format!("{} is not a decimal", describe(value))),
    };
    let Some(m) = pattern.captures(&text) else {
        return Err(format!("{text:?} is not a decimal"));
    };
    let negative = &m[1] == "-";
    let mut whole = m[2].to_owned();
    let mut frac = m.get(3).map_or("", |f| f.as_str()).to_owned();
    // Only the number pattern has an exponent.
    if let Some(exponent) = m.get(4) {
        let places: i32 = exponent.as_str().parse().unwrap_or(i32::MAX);
        if places.unsigned_abs() as usize > MAX_DECIMAL_EXPONENT {
            return Err(format!("the exponent of {text} is out of range"));
        }
        move_point(&mut whole, &mut frac, places);
    }
    let whole = whole.trim_start_matches('0');
    let whole = if whole.is_empty() { "0" } else { whole };
    let frac = frac.trim_end_matches('0');
    if whole == "0" && frac.is_empty() {
        return Ok("\"0\"".to_owned());
    }
    let sign = if negative { "-" } else { "" };
    if frac.is_empty() {
        return Ok(format!("\"{sign}{whole}\""));
    }
    Ok(format!("\"{sign}{whole}.{frac}\""))
}

/// Moves the point of `whole.frac` by `places` digits, to the right when
/// `places` is positive, writing a 0 where the digits run out.
fn move_point(whole: &mut String, frac: &mut String, places: i32) {
    let distance = places.unsigned_abs() as usize;
    if places >= 0 {
        frac.push_str(&"0".repeat(distance.saturating_sub(frac.len())));
        whole.extend(frac.drain(..distance));
    } else {
        whole.insert_str(0, &"0".repeat(distance.saturating_sub(whole.len())));
        frac.insert_str(0, &whole.split_off(whole.len() - distance));
    }
}

/// Writes a vector of finite numbers in the schema runtime's JSON array form
/// (`[0.5,-1,2]`), each element formatted by [`number_rule`]. Reads a JSON
/// array of numbers or pgvector's text string (`"[0.5,-1,2]"`).
pub(super) fn vector_rule(value: &Value) -> Result<String, String> {
    let decoded_string: Value;
    let items = match value {
        Value::Array(list) => list,
        Value::String(s) => {
            decoded_string =
                serde_json::from_str(s).map_err(|_| format!("{s:?} is not a vector"))?;
            match &decoded_string {
                Value::Array(list) => list,
                _ => return Err(format!("{s:?} is not a vector")),
            }
        }
        _ => return Err(format!("{} is not a vector", describe(value))),
    };
    let mut out = String::from("[");
    for (i, item) in items.iter().enumerate() {
        if i > 0 {
            out.push(',');
        }
        let num = number_rule(item).map_err(|e| format!("element {i}: {e}"))?;
        out.push_str(&num);
    }
    out.push(']');
    Ok(out)
}
