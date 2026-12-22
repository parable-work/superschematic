//! The small pieces of the text form: a tag and its attributes, a character
//! reference, and the escapes that keep both out of plain text.

use serde_json::{Map, Value};

/// A tag as it is written: `<name a="b" c={1} d>`.
pub(super) struct Tag<'t> {
    pub name: &'t str,
    pub attrs: Map<String, Value>,
    /// Written `<name />`.
    pub closed: bool,
    /// How many bytes it is.
    pub len: usize,
}

fn name_len(text: &str) -> usize {
    let mut chars = text.char_indices();
    match chars.next() {
        Some((_, first)) if first.is_ascii_alphabetic() => {}
        _ => return 0,
    }
    chars
        .find(|(_, c)| !(c.is_ascii_alphanumeric() || matches!(c, '-' | '_')))
        .map_or(text.len(), |(at, _)| at)
}

/// The tag a text starts with, whole and on one line; `None` when it starts
/// with none.
pub(super) fn open(text: &str) -> Option<Tag<'_>> {
    let body = text.strip_prefix('<')?;
    let name = &body[..name_len(body)];
    if name.is_empty() {
        return None;
    }
    let mut rest = &body[name.len()..];
    let mut attrs = Map::new();
    loop {
        let spaced = rest.trim_start_matches([' ', '\t']);
        if let Some(after) = spaced.strip_prefix("/>") {
            return Some(Tag {
                name,
                attrs,
                closed: true,
                len: text.len() - after.len(),
            });
        }
        if let Some(after) = spaced.strip_prefix('>') {
            return Some(Tag {
                name,
                attrs,
                closed: false,
                len: text.len() - after.len(),
            });
        }
        if spaced.len() == rest.len() {
            return None;
        }
        let attr = &spaced[..name_len(spaced)];
        if attr.is_empty() {
            return None;
        }
        rest = &spaced[attr.len()..];
        let value = match rest.strip_prefix('=') {
            None => Value::Bool(true),
            Some(given) => {
                let (value, after) = attr_value(given)?;
                rest = after;
                value
            }
        };
        if attrs.insert(attr.to_owned(), value).is_some() {
            return None;
        }
    }
}

fn attr_value(text: &str) -> Option<(Value, &str)> {
    if let Some(json) = text.strip_prefix('{') {
        let mut read = serde_json::Deserializer::from_str(json).into_iter::<Value>();
        let value = read.next()?.ok()?;
        let after = json[read.byte_offset()..].trim_start_matches(' ');
        return Some((value, after.strip_prefix('}')?));
    }
    let quote = text.chars().next().filter(|c| matches!(c, '"' | '\''))?;
    let inner = &text[1..];
    let end = inner.find([quote, '\n'])?;
    let after = inner[end..].strip_prefix(quote)?;
    Some((Value::from(unescaped(&inner[..end], false)), after))
}

/// The closing tag a text starts with: its name, and how many bytes it is.
pub(super) fn close(text: &str) -> Option<(&str, usize)> {
    let body = text.strip_prefix("</")?;
    let name = &body[..name_len(body)];
    let after = body[name.len()..]
        .trim_start_matches(' ')
        .strip_prefix('>')?;
    (!name.is_empty()).then_some((name, text.len() - after.len()))
}

/// The id a text starts with, `<!-- id: … -->`, and how many bytes it is.
pub(super) fn id(text: &str) -> Option<(String, usize)> {
    let body = text.strip_prefix("<!--")?.trim_start_matches(' ');
    let body = body.strip_prefix("id:")?;
    let end = body.find("-->")?;
    let id = unescaped(body[..end].trim_matches([' ', '\t']), false);
    let known = !id.is_empty() && !body[..end].contains('\n');
    known.then(|| (id, text.len() - (body.len() - end - 3)))
}

/// The character reference a text starts with (`&amp;`, `&#32;`, `&#x20;`),
/// and how many bytes it is. Of HTML's two thousand names it knows the ones
/// people write; any other stays as it is.
pub(super) fn entity(text: &str) -> Option<(char, usize)> {
    let body = text.strip_prefix('&')?;
    let end = body.bytes().take(12).position(|b| b == b';')?;
    let name = &body[..end];
    let found = if let Some(number) = name.strip_prefix('#') {
        let digits = |text: &str, radix: u32| {
            let all = !text.is_empty() && text.chars().all(|c| c.is_digit(radix));
            all.then(|| u32::from_str_radix(text, radix).ok()).flatten()
        };
        let code = match number.strip_prefix(['x', 'X']) {
            Some(hex) => digits(hex, 16)?,
            None => digits(number, 10)?,
        };
        char::from_u32(code)?
    } else {
        match name {
            "amp" => '&',
            "lt" => '<',
            "gt" => '>',
            "quot" => '"',
            "apos" => '\'',
            "nbsp" => '\u{a0}',
            "copy" => '©',
            "reg" => '®',
            "trade" => '™',
            "hellip" => '…',
            "ndash" => '–',
            "mdash" => '—',
            "lsquo" => '‘',
            "rsquo" => '’',
            "ldquo" => '“',
            "rdquo" => '”',
            "laquo" => '«',
            "raquo" => '»',
            "bull" => '•',
            "middot" => '·',
            "deg" => '°',
            "times" => '×',
            "divide" => '÷',
            "plusmn" => '±',
            "rarr" => '→',
            "larr" => '←',
            "euro" => '€',
            "pound" => '£',
            "sect" => '§',
            "para" => '¶',
            _ => return None,
        }
    };
    Some((found, end + 2))
}

/// Whether a text starts with what any reader of Markdown takes for a
/// character reference, one this module knows or not.
pub(super) fn looks_like_entity(text: &str) -> bool {
    let Some(body) = text.strip_prefix('&') else {
        return false;
    };
    let end = body.bytes().take(40).position(|b| b == b';');
    end.is_some_and(|end| {
        end > 0
            && body[..end]
                .bytes()
                .enumerate()
                .all(|(i, b)| b.is_ascii_alphanumeric() || i == 0 && b == b'#')
    })
}

/// A text with its character references read, and with `escapes` its
/// backslashes.
pub(super) fn unescaped(text: &str, escapes: bool) -> String {
    let mut out = String::with_capacity(text.len());
    let mut rest = text;
    while let Some(at) = rest.find(['&', '\\']) {
        out.push_str(&rest[..at]);
        rest = &rest[at..];
        if let Some((c, len)) = entity(rest) {
            out.push(c);
            rest = &rest[len..];
            continue;
        }
        let mut chars = rest.chars();
        let first = chars.next().unwrap_or_default();
        match chars.next() {
            Some(next) if escapes && first == '\\' && next.is_ascii_punctuation() => {
                out.push(next);
                rest = &rest[2..];
            }
            _ => {
                out.push(first);
                rest = &rest[1..];
            }
        }
    }
    out.push_str(rest);
    out
}

/// Writes a character as a reference.
pub(super) fn push_reference(out: &mut String, c: char) {
    out.push_str("&#");
    out.push_str(&u32::from(c).to_string());
    out.push(';');
}

/// A tag as it is written, its attributes in the order given: text in
/// quotes, a true by its name alone, and any other value as JSON in braces.
pub(super) fn written<'a>(
    name: &str,
    attrs: impl IntoIterator<Item = (&'a String, &'a Value)>,
    closed: bool,
) -> String {
    let mut out = format!("<{name}");
    for (name, value) in attrs {
        out.push(' ');
        out.push_str(name);
        match value {
            Value::Bool(true) => {}
            Value::String(text) => {
                out.push_str("=\"");
                for (at, c) in text.char_indices() {
                    match c {
                        '"' => out.push_str("&quot;"),
                        '\n' | '\r' => push_reference(&mut out, c),
                        '&' if looks_like_entity(&text[at..]) => out.push_str("&amp;"),
                        c => out.push(c),
                    }
                }
                out.push('"');
            }
            other => {
                out.push_str("={");
                out.push_str(&other.to_string());
                out.push('}');
            }
        }
    }
    out.push_str(if closed { " />" } else { ">" });
    out
}
