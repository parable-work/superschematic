//! Zero-DOM streaming JSON byte scanner.
//!
//! Operates directly on `&[u8]` with a byte offset cursor. Unescaped JSON keys
//! and strings are returned as zero-copy slices into the input buffer, and
//! `Generic.JSON` / unknown fields are scanned via raw byte spans without
//! allocating a `serde_json::Value` DOM.

use std::str;

/// Compact value kind tag returned when peeking at the next JSON token.
#[repr(u8)]
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum JsonKind {
    Null = 0,
    Bool = 1,
    Number = 2,
    String = 3,
    Array = 4,
    Object = 5,
    Invalid = 255,
}

/// Result of reading a JSON string token without allocating when unescaped.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct StringSpan<'a> {
    /// Raw interior bytes between the opening and closing `"` quotes.
    pub raw: &'a [u8],
    /// True if the raw slice contains any `\` escape sequence.
    pub escaped: bool,
    /// True if all bytes are ASCII (`< 0x80`). When `!escaped && ascii`, byte
    /// length equals Unicode code-point length and `raw` is already UTF-8.
    pub ascii: bool,
}

/// Result of reading a JSON number token without allocating.
#[derive(Debug, Clone, Copy, PartialEq)]
pub enum ParsedNumber {
    I64(i64),
    F64(f64),
}

/// Error returned when a byte buffer is not valid RFC 8259 JSON.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct ScanError {
    pub offset: usize,
    pub message: &'static str,
}

impl std::fmt::Display for ScanError {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        write!(
            f,
            "JSON scan error at byte {}: {}",
            self.offset, self.message
        )
    }
}

impl std::error::Error for ScanError {}

/// Stateful byte cursor over a UTF-8 JSON slice.
#[derive(Debug, Clone, Copy)]
pub struct JsonCursor<'a> {
    input: &'a [u8],
    pos: usize,
}

impl<'a> JsonCursor<'a> {
    #[inline]
    pub const fn new(input: &'a [u8]) -> Self {
        Self { input, pos: 0 }
    }

    #[inline]
    pub const fn from_pos(input: &'a [u8], pos: usize) -> Self {
        Self { input, pos }
    }

    #[inline]
    pub const fn pos(&self) -> usize {
        self.pos
    }

    #[inline]
    pub const fn input(&self) -> &'a [u8] {
        self.input
    }

    #[inline]
    pub fn skip_ws(&mut self) {
        let bytes = self.input;
        let mut i = self.pos;
        while i < bytes.len() {
            match bytes[i] {
                b' ' | b'\t' | b'\n' | b'\r' => i += 1,
                _ => break,
            }
        }
        self.pos = i;
    }

    #[inline]
    pub fn peek_byte(&mut self) -> Option<u8> {
        self.skip_ws();
        self.input.get(self.pos).copied()
    }

    #[inline]
    pub fn peek_kind(&mut self) -> JsonKind {
        match self.peek_byte() {
            Some(b'n') => JsonKind::Null,
            Some(b't' | b'f') => JsonKind::Bool,
            Some(b'-' | b'0'..=b'9') => JsonKind::Number,
            Some(b'"') => JsonKind::String,
            Some(b'[') => JsonKind::Array,
            Some(b'{') => JsonKind::Object,
            _ => JsonKind::Invalid,
        }
    }

    /// Consumes a literal byte after skipping whitespace.
    #[inline]
    pub fn expect_byte(&mut self, expected: u8) -> Result<(), ScanError> {
        self.skip_ws();
        if self.input.get(self.pos) == Some(&expected) {
            self.pos += 1;
            Ok(())
        } else {
            Err(ScanError {
                offset: self.pos,
                message: "unexpected token",
            })
        }
    }

    /// Reads the `null` literal.
    #[inline]
    pub fn read_null(&mut self) -> Result<(), ScanError> {
        self.skip_ws();
        if self.input.get(self.pos..self.pos + 4) == Some(b"null") {
            self.pos += 4;
            Ok(())
        } else {
            Err(ScanError {
                offset: self.pos,
                message: "expected null",
            })
        }
    }

    /// Reads a JSON boolean literal (`true` or `false`).
    #[inline]
    pub fn read_bool(&mut self) -> Result<bool, ScanError> {
        self.skip_ws();
        if self.input.get(self.pos..self.pos + 4) == Some(b"true") {
            self.pos += 4;
            Ok(true)
        } else if self.input.get(self.pos..self.pos + 5) == Some(b"false") {
            self.pos += 5;
            Ok(false)
        } else {
            Err(ScanError {
                offset: self.pos,
                message: "expected boolean",
            })
        }
    }

    /// Scans a JSON string token and returns its raw interior bytes and flags.
    #[inline]
    pub fn read_string_span(&mut self) -> Result<StringSpan<'a>, ScanError> {
        self.skip_ws();
        let bytes = self.input;
        if bytes.get(self.pos) != Some(&b'"') {
            return Err(ScanError {
                offset: self.pos,
                message: "expected opening quote",
            });
        }
        let start = self.pos + 1;
        let mut i = start;
        let mut escaped = false;
        let mut ascii = true;
        while i < bytes.len() {
            let b = bytes[i];
            if b == b'"' {
                let raw = &bytes[start..i];
                self.pos = i + 1;
                if !ascii && str::from_utf8(raw).is_err() {
                    return Err(ScanError {
                        offset: start,
                        message: "invalid UTF-8 in string",
                    });
                }
                return Ok(StringSpan {
                    raw,
                    escaped,
                    ascii,
                });
            }
            if b == b'\\' {
                escaped = true;
                i += 1;
                if i >= bytes.len() {
                    return Err(ScanError {
                        offset: i,
                        message: "unterminated escape sequence",
                    });
                }
                let esc = bytes[i];
                match esc {
                    b'"' | b'\\' | b'/' | b'b' | b'f' | b'n' | b'r' | b't' => i += 1,
                    b'u' => {
                        if i + 4 >= bytes.len() {
                            return Err(ScanError {
                                offset: i,
                                message: "truncated unicode escape",
                            });
                        }
                        if !bytes[i + 1..i + 5].iter().all(u8::is_ascii_hexdigit) {
                            return Err(ScanError {
                                offset: i + 1,
                                message: "invalid hex digit in unicode escape",
                            });
                        }
                        ascii = false;
                        i += 5;
                    }
                    _ => {
                        return Err(ScanError {
                            offset: i,
                            message: "invalid escape character",
                        });
                    }
                }
                continue;
            }
            if b < 0x20 {
                return Err(ScanError {
                    offset: i,
                    message: "unescaped control character in string",
                });
            }
            if b >= 0x80 {
                ascii = false;
            }
            i += 1;
        }
        Err(ScanError {
            offset: self.pos,
            message: "unterminated string",
        })
    }

    /// Reads a JSON string, borrowing directly from `input` when unescaped and
    /// writing into `scratch` only when backslash escapes are present.
    #[inline]
    pub fn read_str<'b>(&mut self, scratch: &'b mut Vec<u8>) -> Result<&'b str, ScanError>
    where
        'a: 'b,
    {
        let span = self.read_string_span()?;
        decode_string_span(span, scratch)
    }

    /// Reads the raw slice of a JSON number token without allocating.
    #[inline]
    pub fn read_number_raw(&mut self) -> Result<&'a [u8], ScanError> {
        self.skip_ws();
        let bytes = self.input;
        let start = self.pos;
        let mut i = start;
        if i >= bytes.len() {
            return Err(ScanError {
                offset: i,
                message: "expected number",
            });
        }
        if bytes[i] == b'-' {
            i += 1;
        }
        if i >= bytes.len() {
            return Err(ScanError {
                offset: i,
                message: "invalid number",
            });
        }
        if bytes[i] == b'0' {
            i += 1;
        } else if bytes[i].is_ascii_digit() {
            while i < bytes.len() && bytes[i].is_ascii_digit() {
                i += 1;
            }
        } else {
            return Err(ScanError {
                offset: i,
                message: "invalid number",
            });
        }
        if i < bytes.len() && bytes[i] == b'.' {
            i += 1;
            let frac_start = i;
            while i < bytes.len() && bytes[i].is_ascii_digit() {
                i += 1;
            }
            if i == frac_start {
                return Err(ScanError {
                    offset: i,
                    message: "missing fractional digits",
                });
            }
        }
        if i < bytes.len() && matches!(bytes[i], b'e' | b'E') {
            i += 1;
            if i < bytes.len() && matches!(bytes[i], b'+' | b'-') {
                i += 1;
            }
            let exp_start = i;
            while i < bytes.len() && bytes[i].is_ascii_digit() {
                i += 1;
            }
            if i == exp_start {
                return Err(ScanError {
                    offset: i,
                    message: "missing exponent digits",
                });
            }
        }
        self.pos = i;
        Ok(&bytes[start..i])
    }

    /// Parses a JSON number as an exact `i64` (accepting integral float forms
    /// such as `1.0` and `1e2` to match `superschematic-schema-runtime`).
    #[inline]
    pub fn read_integer(&mut self) -> Result<Option<i64>, ScanError> {
        let raw = self.read_number_raw()?;
        Ok(parse_integer_bytes(raw))
    }

    /// Parses a JSON number as a finite `f64`.
    #[inline]
    pub fn read_f64(&mut self) -> Result<Option<f64>, ScanError> {
        let raw = self.read_number_raw()?;
        Ok(parse_f64_bytes(raw))
    }

    /// Reads either an exact `i64` or finite `f64`.
    #[inline]
    pub fn read_number(&mut self) -> Result<Option<ParsedNumber>, ScanError> {
        let raw = self.read_number_raw()?;
        if let Some(v) = parse_fast_i64(raw) {
            return Ok(Some(ParsedNumber::I64(v)));
        }
        Ok(parse_f64_bytes(raw).map(ParsedNumber::F64))
    }

    /// Advances past the next key of an open JSON object (handling leading
    /// commas and closing `}`).
    ///
    /// Returns:
    /// - `Ok(None)` when `}` is consumed (object finished).
    /// - `Ok(Some(span))` after consuming `"key"` and `:`, leaving the cursor
    ///   positioned at the field's value.
    #[inline]
    pub fn next_object_key(&mut self, first: bool) -> Result<Option<StringSpan<'a>>, ScanError> {
        self.skip_ws();
        match self.input.get(self.pos) {
            Some(b'}') => {
                self.pos += 1;
                return Ok(None);
            }
            Some(b',') if !first => {
                self.pos += 1;
            }
            Some(_) if first => {}
            _ => {
                return Err(ScanError {
                    offset: self.pos,
                    message: "expected ',' or '}' in object",
                });
            }
        }
        let key = self.read_string_span()?;
        self.expect_byte(b':')?;
        Ok(Some(key))
    }

    /// Advances to the next element of an open JSON array, returning `Ok(false)`
    /// after consuming `]`.
    #[inline]
    pub fn next_array_item(&mut self, first: bool) -> Result<bool, ScanError> {
        self.skip_ws();
        match self.input.get(self.pos) {
            Some(b']') => {
                self.pos += 1;
                Ok(false)
            }
            Some(b',') if !first => {
                self.pos += 1;
                Ok(true)
            }
            Some(_) if first => Ok(true),
            _ => Err(ScanError {
                offset: self.pos,
                message: "expected ',' or ']' in array",
            }),
        }
    }

    /// Skips any valid JSON value without allocating and returns its exact
    /// byte slice inside `input`.
    pub fn skip_value(&mut self) -> Result<&'a [u8], ScanError> {
        self.skip_ws();
        let start = self.pos;
        self.skip_value_inner(0)?;
        Ok(&self.input[start..self.pos])
    }

    fn skip_value_inner(&mut self, depth: usize) -> Result<(), ScanError> {
        const MAX_DEPTH: usize = 256;
        if depth > MAX_DEPTH {
            return Err(ScanError {
                offset: self.pos,
                message: "JSON nesting depth exceeded",
            });
        }
        self.skip_ws();
        match self.input.get(self.pos) {
            Some(b'n') => self.read_null(),
            Some(b't' | b'f') => self.read_bool().map(|_| ()),
            Some(b'"') => self.read_string_span().map(|_| ()),
            Some(b'-' | b'0'..=b'9') => self.read_number_raw().map(|_| ()),
            Some(b'[') => {
                self.pos += 1;
                let mut first = true;
                while self.next_array_item(first)? {
                    first = false;
                    self.skip_value_inner(depth + 1)?;
                }
                Ok(())
            }
            Some(b'{') => {
                self.pos += 1;
                let mut first = true;
                while self.next_object_key(first)?.is_some() {
                    first = false;
                    self.skip_value_inner(depth + 1)?;
                }
                Ok(())
            }
            _ => Err(ScanError {
                offset: self.pos,
                message: "invalid JSON value",
            }),
        }
    }

    /// Verifies that only whitespace remains in the input slice.
    #[inline]
    pub fn expect_eof(&mut self) -> Result<(), ScanError> {
        self.skip_ws();
        if self.pos == self.input.len() {
            Ok(())
        } else {
            Err(ScanError {
                offset: self.pos,
                message: "trailing bytes after JSON value",
            })
        }
    }
}

/// Decodes a [`StringSpan`] into `&str`, borrowing directly when unescaped and
/// unescaping into `scratch` otherwise.
#[inline]
pub fn decode_string_span<'a, 'b>(
    span: StringSpan<'a>,
    scratch: &'b mut Vec<u8>,
) -> Result<&'b str, ScanError>
where
    'a: 'b,
{
    if !span.escaped {
        return str::from_utf8(span.raw).map_err(|_| ScanError {
            offset: 0,
            message: "invalid UTF-8",
        });
    }
    scratch.clear();
    scratch.reserve(span.raw.len());
    let bytes = span.raw;
    let mut i = 0;
    while i < bytes.len() {
        let b = bytes[i];
        if b != b'\\' {
            scratch.push(b);
            i += 1;
            continue;
        }
        i += 1;
        if i >= bytes.len() {
            return Err(ScanError {
                offset: i,
                message: "unterminated escape",
            });
        }
        match bytes[i] {
            b'"' => {
                scratch.push(b'"');
                i += 1;
            }
            b'\\' => {
                scratch.push(b'\\');
                i += 1;
            }
            b'/' => {
                scratch.push(b'/');
                i += 1;
            }
            b'b' => {
                scratch.push(0x08);
                i += 1;
            }
            b'f' => {
                scratch.push(0x0C);
                i += 1;
            }
            b'n' => {
                scratch.push(b'\n');
                i += 1;
            }
            b'r' => {
                scratch.push(b'\r');
                i += 1;
            }
            b't' => {
                scratch.push(b'\t');
                i += 1;
            }
            b'u' => {
                let code = parse_hex4(&bytes[i + 1..i + 5]).ok_or(ScanError {
                    offset: i,
                    message: "invalid unicode escape",
                })?;
                i += 5;
                let ch = if (0xD800..=0xDBFF).contains(&code) {
                    if bytes.get(i..i + 2) != Some(b"\\u") || i + 6 > bytes.len() {
                        return Err(ScanError {
                            offset: i,
                            message: "unpaired high surrogate",
                        });
                    }
                    let low = parse_hex4(&bytes[i + 2..i + 6]).ok_or(ScanError {
                        offset: i + 2,
                        message: "invalid low surrogate escape",
                    })?;
                    if !(0xDC00..=0xDFFF).contains(&low) {
                        return Err(ScanError {
                            offset: i + 2,
                            message: "invalid low surrogate range",
                        });
                    }
                    i += 6;
                    let combined =
                        0x1_0000 + (((u32::from(code) - 0xD800) << 10) | (u32::from(low) - 0xDC00));
                    char::from_u32(combined).ok_or(ScanError {
                        offset: i,
                        message: "invalid surrogate code point",
                    })?
                } else if (0xDC00..=0xDFFF).contains(&code) {
                    return Err(ScanError {
                        offset: i,
                        message: "unexpected low surrogate",
                    });
                } else {
                    char::from_u32(u32::from(code)).ok_or(ScanError {
                        offset: i,
                        message: "invalid code point",
                    })?
                };
                let mut utf8 = [0_u8; 4];
                scratch.extend_from_slice(ch.encode_utf8(&mut utf8).as_bytes());
            }
            _ => {
                return Err(ScanError {
                    offset: i,
                    message: "invalid escape sequence",
                });
            }
        }
    }
    str::from_utf8(scratch.as_slice()).map_err(|_| ScanError {
        offset: 0,
        message: "invalid UTF-8 after unescaping",
    })
}

#[inline]
fn parse_hex4(bytes: &[u8]) -> Option<u16> {
    if bytes.len() != 4 {
        return None;
    }
    let mut val = 0_u16;
    for &b in bytes {
        let d = match b {
            b'0'..=b'9' => u16::from(b - b'0'),
            b'a'..=b'f' => u16::from(b - b'a' + 10),
            b'A'..=b'F' => u16::from(b - b'A' + 10),
            _ => return None,
        };
        val = (val << 4) | d;
    }
    Some(val)
}

/// Fast zero-alloc signed decimal integer parser for plain integer literals.
#[inline]
pub fn parse_fast_i64(raw: &[u8]) -> Option<i64> {
    if raw.is_empty() {
        return None;
    }
    let (neg, digits) = if raw[0] == b'-' {
        (true, &raw[1..])
    } else {
        (false, raw)
    };
    if digits.is_empty() || digits.len() > 19 {
        return None;
    }
    let mut acc: u64 = 0;
    for &b in digits {
        if !b.is_ascii_digit() {
            return None;
        }
        acc = acc.checked_mul(10)?.checked_add(u64::from(b - b'0'))?;
    }
    if neg {
        if acc == (i64::MAX as u64) + 1 {
            Some(i64::MIN)
        } else if acc <= i64::MAX as u64 {
            Some(-(acc as i64))
        } else {
            None
        }
    } else if acc <= i64::MAX as u64 {
        Some(acc as i64)
    } else {
        None
    }
}

/// Parses an integer JSON number literal, accepting integral floats like `1.0`
/// and `1e2`.
#[inline]
pub fn parse_integer_bytes(raw: &[u8]) -> Option<i64> {
    if let Some(v) = parse_fast_i64(raw) {
        return Some(v);
    }
    let f = parse_f64_bytes(raw)?;
    if f.fract() == 0.0 && f >= i64::MIN as f64 && f < 9_223_372_036_854_775_808.0 {
        #[allow(clippy::cast_possible_truncation)]
        Some(f as i64)
    } else {
        None
    }
}

/// Parses a finite `f64` from raw JSON number bytes.
#[inline]
pub fn parse_f64_bytes(raw: &[u8]) -> Option<f64> {
    let text = str::from_utf8(raw).ok()?;
    text.parse::<f64>().ok().filter(|v| v.is_finite())
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn parses_objects_and_skips_nested_json_zero_dom() {
        let input = br#" {"id": 42, "meta": {"a": [1, true, "hi\"there"]}, "ok": true} "#;
        let mut cur = JsonCursor::new(input);
        cur.expect_byte(b'{').unwrap();
        let mut scratch = Vec::new();

        let k1 = cur.next_object_key(true).unwrap().unwrap();
        assert_eq!(decode_string_span(k1, &mut scratch).unwrap(), "id");
        assert_eq!(cur.read_integer().unwrap(), Some(42));

        let k2 = cur.next_object_key(false).unwrap().unwrap();
        assert_eq!(decode_string_span(k2, &mut scratch).unwrap(), "meta");
        let raw_meta = cur.skip_value().unwrap();
        assert_eq!(raw_meta, br#"{"a": [1, true, "hi\"there"]}"#);

        let k3 = cur.next_object_key(false).unwrap().unwrap();
        assert_eq!(decode_string_span(k3, &mut scratch).unwrap(), "ok");
        assert!(cur.read_bool().unwrap());

        assert!(cur.next_object_key(false).unwrap().is_none());
        cur.expect_eof().unwrap();
    }

    #[test]
    fn decodes_surrogate_pair_escapes() {
        let input = br#""a\uD83D\uDE00b""#;
        let mut cur = JsonCursor::new(input);
        let mut scratch = Vec::new();
        assert_eq!(cur.read_str(&mut scratch).unwrap(), "a😀b");
    }

    #[test]
    fn parses_integral_float_literals() {
        assert_eq!(parse_integer_bytes(b"1.0"), Some(1));
        assert_eq!(parse_integer_bytes(b"1e2"), Some(100));
        assert_eq!(parse_integer_bytes(b"1.25"), None);
        assert_eq!(parse_integer_bytes(b"-9223372036854775808"), Some(i64::MIN));
    }
}
