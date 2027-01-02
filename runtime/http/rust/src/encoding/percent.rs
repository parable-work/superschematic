//! URL and form components. Encode bytes in uppercase hex. Decode exactly once,
//! leaving UTF-8 and malformed escape handling to the protocol in use.

use super::hex;

fn encode(input: &str, keep: impl Fn(u8) -> bool, plus_for_space: bool) -> String {
    const HEX: &[u8; 16] = b"0123456789ABCDEF";
    let mut out = String::with_capacity(input.len());
    for byte in input.bytes() {
        if byte.is_ascii_alphanumeric() || keep(byte) {
            out.push(char::from(byte));
        } else if plus_for_space && byte == b' ' {
            out.push('+');
        } else {
            out.push('%');
            out.push(char::from(HEX[usize::from(byte >> 4)]));
            out.push(char::from(HEX[usize::from(byte & 15)]));
        }
    }
    out
}

/// RFC 3986 unreserved characters, for a single path segment or query field.
pub(crate) fn component(text: &str) -> String {
    encode(text, |b| b"-._~".contains(&b), false)
}

/// A whole RFC 3986 path, preserving slash separators for V4 signatures.
#[cfg(feature = "gcs")]
pub(crate) fn path(text: &str) -> String {
    encode(text, |b| b"-._~/".contains(&b), false)
}

/// JavaScript's `encodeURIComponent`, as used in tool paths.
pub(crate) fn js_component(text: &str) -> String {
    encode(text, |b| b"-_.!~*'()".contains(&b), false)
}

/// WHATWG `URLSearchParams`, with spaces written as `+`.
pub(crate) fn form(text: &str) -> String {
    encode(text, |b| b"*-._".contains(&b), true)
}

/// Keep every printable non-space ASCII byte of a URL in an HTTP header.
pub(crate) fn header_url(text: &str) -> String {
    encode(text, |b| b.is_ascii_graphic(), false)
}

/// RFC 8187's `attr-char` for `filename*`.
pub(crate) fn filename(text: &str) -> String {
    encode(text, |b| b"!#$&+-.^_`|~".contains(&b), false)
}

/// Decode a component strictly, including its UTF-8. A raw plus stays a plus.
pub(crate) fn decode_utf8(text: &str) -> Option<String> {
    String::from_utf8(decode(text.as_bytes(), Mode::Component)?).ok()
}

#[derive(Clone, Copy, PartialEq, Eq)]
pub(crate) enum Mode {
    Component,
    Form,
    #[cfg(feature = "identity")]
    Host,
    #[cfg(feature = "identity")]
    LossyForm,
    #[cfg(all(feature = "server", any(feature = "sqlite", feature = "postgres")))]
    OrmForm,
}

/// A strict form component preserves invalid UTF-8 so the caller can report
/// that separately. Lossy forms preserve malformed percent signs literally.
pub(crate) fn decode(input: &[u8], mode: Mode) -> Option<Vec<u8>> {
    let (plus_for_space, lossy, signed) = match mode {
        Mode::Component => (false, false, false),
        Mode::Form => (true, false, false),
        #[cfg(feature = "identity")]
        Mode::Host => (false, false, false),
        #[cfg(feature = "identity")]
        Mode::LossyForm => (true, true, false),
        // Calendar and search historically read pairs with from_str_radix,
        // which accepts a leading plus in a two-byte escape.
        #[cfg(all(feature = "server", any(feature = "sqlite", feature = "postgres")))]
        Mode::OrmForm => (true, true, true),
    };
    let mut out = Vec::with_capacity(input.len());
    let mut rest = input;
    while let Some((&byte, tail)) = rest.split_first() {
        rest = tail;
        if byte == b'%' {
            if let [high, low, after @ ..] = tail {
                let high = if signed && *high == b'+' { b'0' } else { *high };
                if let Some(decoded) = hex::pair(high, *low) {
                    #[cfg(feature = "identity")]
                    if mode == Mode::Host && decoded.is_ascii() && decoded != b'%' {
                        return None;
                    }
                    out.push(decoded);
                    rest = after;
                    continue;
                }
            }
            if !lossy {
                return None;
            }
        }
        #[cfg(feature = "identity")]
        if mode == Mode::Host
            && byte.is_ascii()
            && !(byte.is_ascii_alphanumeric() || b"!$&'()*+,;=:[]<>\"-_.~".contains(&byte))
        {
            return None;
        }
        out.push(if plus_for_space && byte == b'+' {
            b' '
        } else {
            byte
        });
    }
    Some(out)
}

/// OAuth parses form data with replacement for invalid UTF-8.
#[cfg(feature = "identity")]
pub(crate) fn form_decode(text: &str) -> String {
    String::from_utf8_lossy(&decode(text.as_bytes(), Mode::LossyForm).unwrap_or_default())
        .into_owned()
}

/// Preserve the calendar and search query dialect.
#[cfg(all(feature = "server", any(feature = "sqlite", feature = "postgres")))]
pub(crate) fn orm_form_decode(text: &str) -> String {
    String::from_utf8_lossy(&decode(text.as_bytes(), Mode::OrmForm).unwrap_or_default())
        .into_owned()
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn distinct_safe_sets_and_spaces() {
        let text = "a+/ ~*'()\u{e9}";
        assert_eq!(component(text), "a%2B%2F%20~%2A%27%28%29%C3%A9");
        #[cfg(feature = "gcs")]
        assert_eq!(path(text), "a%2B/%20~%2A%27%28%29%C3%A9");
        assert_eq!(form(text), "a%2B%2F+%7E*%27%28%29%C3%A9");
        assert_eq!(js_component(text), "a%2B%2F%20~*'()%C3%A9");
        assert_eq!(filename(text), "a+%2F%20~%2A%27%28%29%C3%A9");
        assert_eq!(header_url(text), "a+/%20~*'()%C3%A9");
    }

    #[test]
    fn strict_decoding_preserves_plus_and_checks_hex_before_utf8() {
        assert_eq!(decode_utf8("+%2b%25FF").as_deref(), Some("++%FF"));
        assert_eq!(decode(b"+%2B%ff", Mode::Form), Some(vec![b' ', b'+', 255]));
        for invalid in ["%", "%0", "%+1", "%zz", "%ff"] {
            assert_eq!(decode_utf8(invalid), None, "{invalid}");
        }
        #[cfg(feature = "identity")]
        assert_eq!(form_decode("%+1%zz%FF+"), "% 1%zz\u{fffd} ");
        #[cfg(all(feature = "server", any(feature = "sqlite", feature = "postgres")))]
        assert_eq!(orm_form_decode("%+1%zz%FF+"), "\u{1}%zz\u{fffd} ");
    }
}
