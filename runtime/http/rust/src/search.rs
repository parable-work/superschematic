//! What an implementation needs to answer a `SearchQuery` argument (D62),
//! the twin of the Go runtime's `search` package and the TypeScript
//! runtime's `search.ts`: the words of the search text, each word's `LIKE`
//! pattern, and the case folding an in-memory match compares by. The
//! vectors in `runtime/http/testdata/search_parity.json` hold the three
//! runtimes to the same answers.
//!
//! A search keeps the items whose searchable text contains each of its
//! words, case-insensitively; it filters and does not rank. Over SQL each
//! word is one condition, all of them ANDed: on Postgres
//! `search_text ILIKE $n ESCAPE '\'`, on SQLite
//! `search_text LIKE ?n ESCAPE '\'`, with `like_pattern(word)` as the
//! value. In memory, `matches(text, &terms(q))`.

/// How many words of a search count: the first eight.
pub const MAX_TERMS: usize = 8;

/// The words of a search text: its runs of characters that are not
/// Unicode `White_Space` (`char::is_whitespace`), the first [`MAX_TERMS`]
/// of them, as written. A blank text has none, and a search with none
/// keeps every item.
pub fn terms(text: &str) -> Vec<String> {
    text.split(char::is_whitespace)
        .filter(|word| !word.is_empty())
        .take(MAX_TERMS)
        .map(str::to_owned)
        .collect()
}

/// The `LIKE` pattern that matches a text containing `term`: the term with
/// `\`, `%` and `_` escaped by `\`, between two `%`. The query says
/// `ESCAPE '\'`, so a `%` or `_` a caller typed matches itself.
pub fn like_pattern(term: &str) -> String {
    let mut out = String::with_capacity(term.len() + 2);
    out.push('%');
    for c in term.chars() {
        if matches!(c, '\\' | '%' | '_') {
            out.push('\\');
        }
        out.push(c);
    }
    out.push('%');
    out
}

/// The text an in-memory search compares: each character's simple
/// lowercase mapping, one character for one, so `İ` is `i` and a final
/// `Σ` is `σ`. `char::to_lowercase` gives the full mapping, so each
/// character keeps the first character of its lowercase, and `str`'s own
/// `to_lowercase`, which applies the final sigma rule, is not used.
pub fn fold(text: &str) -> String {
    text.chars()
        .map(|c| c.to_lowercase().next().unwrap_or(c))
        .collect()
}

/// Whether a searchable text contains every term, by [`fold`]: what an
/// implementation that holds its items in memory keeps. No terms match
/// every text.
pub fn matches<S: AsRef<str>>(text: &str, terms: &[S]) -> bool {
    let folded = fold(text);
    terms
        .iter()
        .all(|term| folded.contains(fold(term.as_ref()).as_str()))
}

/// The SQLite FTS5 trigram virtual table name for a `@searchField` table's
/// `search_text` column (D62, #642).
pub fn search_text_fts_table(table: &str) -> String {
    format!("{table}_search_fts")
}

/// The FTS5 phrase-quoted `MATCH` query for `term` when SQLite's `trigram`
/// tokenizer can index it (at least 3 Unicode scalar values and no NUL byte),
/// or `None` when the caller must fall back to `LIKE`.
pub fn fts_trigram_query(term: &str) -> Option<String> {
    let mut chars = 0usize;
    for c in term.chars() {
        if c == '\0' {
            return None;
        }
        chars += 1;
    }
    if chars < 3 {
        return None;
    }
    let mut out = String::with_capacity(term.len() + 2);
    out.push('"');
    for c in term.chars() {
        if c == '"' {
            out.push('"');
        }
        out.push(c);
    }
    out.push('"');
    Some(out)
}

/// Reverses [`like_pattern`] (`%...%` with `\`, `%` and `_` escaped by `\`),
/// returning the original search term, or `None` when `pattern` is not a
/// [`like_pattern`] output.
pub fn unescape_like_pattern(pattern: &str) -> Option<String> {
    let bytes = pattern.as_bytes();
    if bytes.len() < 2 || bytes[0] != b'%' {
        return None;
    }
    let mut out = Vec::with_capacity(bytes.len() - 2);
    let mut i = 1;
    while i < bytes.len() {
        match bytes[i] {
            b'\\' => {
                if i + 1 >= bytes.len() {
                    return None;
                }
                i += 1;
                out.push(bytes[i]);
            }
            b'%' => {
                return if i == bytes.len() - 1 {
                    String::from_utf8(out).ok()
                } else {
                    None
                };
            }
            b'_' => return None,
            b => out.push(b),
        }
        i += 1;
    }
    None
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn rules() {
        assert_eq!(terms("  red\u{a0}anvil  "), ["red", "anvil"]);
        assert_eq!(terms("red\u{feff}anvil"), ["red\u{feff}anvil"]);
        assert!(terms(" \t\u{3000} ").is_empty());
        assert_eq!(terms("a b c d e f g h i").len(), MAX_TERMS);
        assert_eq!(like_pattern(r"50%_off\"), r"%50\%\_off\\%");
        assert_eq!(fold("İΣ"), "iσ");
        assert!(matches("Anvil, red", &terms("RED anvil")));
        assert!(!matches("500 off", &terms("50%")));
        assert!(matches::<&str>("anything", &[]));
    }

    #[test]
    fn trigram_fts_helpers() {
        assert_eq!(search_text_fts_table("product"), "product_search_fts");
        assert_eq!(fts_trigram_query(""), None);
        assert_eq!(fts_trigram_query("a"), None);
        assert_eq!(fts_trigram_query("go"), None);
        assert_eq!(fts_trigram_query("OR"), None);
        assert_eq!(fts_trigram_query("\u{1f528}\u{1f528}"), None);
        assert_eq!(fts_trigram_query("\u{1f44d}\u{1f3fd}"), None);
        assert_eq!(fts_trigram_query("a\0bc"), None);
        assert_eq!(fts_trigram_query("abc").as_deref(), Some("\"abc\""));
        assert_eq!(fts_trigram_query("AND").as_deref(), Some("\"AND\""));
        assert_eq!(fts_trigram_query("50%").as_deref(), Some("\"50%\""));
        assert_eq!(fts_trigram_query("a\"b").as_deref(), Some("\"a\"\"b\""));
        assert_eq!(
            fts_trigram_query("\u{1f528}\u{1f528}\u{1f528}").as_deref(),
            Some("\"\u{1f528}\u{1f528}\u{1f528}\"")
        );

        for term in [
            "",
            "a",
            "go",
            "anvil",
            "50%",
            "a_b",
            r"c:\tools",
            r"50%_off\",
            "end\\",
        ] {
            assert_eq!(
                unescape_like_pattern(&like_pattern(term)).as_deref(),
                Some(term)
            );
        }
        assert_eq!(unescape_like_pattern("anvil"), None);
        assert_eq!(unescape_like_pattern(r"%foo\%"), None);
        assert_eq!(unescape_like_pattern("%a%b%"), None);
        assert_eq!(unescape_like_pattern("%a_b%"), None);
    }
}
