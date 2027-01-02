//! The check a generated handler makes on the request path before it trusts
//! the path parameters axum captured from it.

/// Reports whether every `%` in `path` starts an escape of two hex digits
/// and the escapes decode to UTF-8, that is whether each path parameter
/// captured from it was decoded exactly once. axum decodes a capture once,
/// but keeps an escape it cannot decode (`%ZZ`) as text, so without this
/// check `%ZZ` and `%25ZZ` would reach the implementation as the same value.
pub fn path_is_percent_encoded(path: &str) -> bool {
    crate::encoding::percent::decode_utf8(path).is_some()
}

#[cfg(test)]
mod tests {
    use super::path_is_percent_encoded;

    #[test]
    fn a_path_whose_escapes_decode_to_utf8_is_percent_encoded() {
        for path in [
            "/api/items/plain",
            "/api/items/%25",
            "/api/items/a%2525b",
            "/api/items/x%2541y",
            "/api/items/caf%C3%A9",
            "/api/items/caf%c3%a9",
            "/api/items/a%2Fb",
        ] {
            assert!(path_is_percent_encoded(path), "{path}");
        }
    }

    #[test]
    fn a_bad_escape_or_bytes_that_are_not_utf8_are_not() {
        for path in [
            "/api/items/%",
            "/api/items/100%",
            "/api/items/%ZZ",
            "/api/items/a%2",
            "/api/items/%+1",
            "/api/items/%E9",
            "/api/items/%C3%28",
        ] {
            assert!(!path_is_percent_encoded(path), "{path}");
        }
    }
}
