//! PostgreSQL connection settings shared by generated servers and the rules engine.
//!
//! The `postgres` feature contains just the connection string parser.
//! The `postgres-tls` feature also builds the rustls connector.
//! The client reads `disable`,
//! `prefer` (its default) and `require` itself, and refuses `verify-ca` and
//! `verify-full`, so those are read as `require` with the TLS verifying
//! what they ask.
//!
//! - `disable`: no TLS.
//! - `prefer` (the default): TLS when the server offers it, the
//!   certificate not checked.
//! - `require`: TLS, the certificate not checked.
//! - `verify-ca`: TLS, the certificate signed by a root the system trusts.
//! - `verify-full`: that, and the certificate for the host connected to.
//!
//! As libpq reads them, `prefer` and `require` check nothing of the
//! certificate. A server that offers TLS and fails its handshake fails the
//! connection under `prefer` too, where libpq would try again without TLS.

#[cfg(feature = "postgres-tls")]
mod tls;
#[cfg(feature = "postgres-tls")]
pub use tls::{tls, tls_for, Tls, TlsError};

/// How much of the server's certificate a connection string's TLS checks.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Verify {
    /// Nothing: `disable`, `prefer` and `require`, and a string that names
    /// no `sslmode`.
    Nothing,
    /// That the system's roots sign it: `verify-ca`.
    Chain,
    /// That the system's roots sign it for the host: `verify-full`.
    Host,
}

/// The connection string with a `verify-ca` or `verify-full` `sslmode`
/// read as `require`, which tokio-postgres reads, and what the TLS
/// verifies. A string tokio-postgres will refuse is left as it is, for it
/// to refuse.
pub fn read_ssl_mode(url: &str) -> (String, Verify) {
    let rewritten = if url.starts_with("postgres://") || url.starts_with("postgresql://") {
        rewrite_url_ssl_mode(url)
    } else {
        rewrite_pairs_ssl_mode(url)
    };
    let Some((url, mode)) = rewritten else {
        return (url.to_string(), Verify::Nothing);
    };
    let verify = match mode.as_deref() {
        Some("verify-full") => Verify::Host,
        Some("verify-ca") => Verify::Chain,
        _ => Verify::Nothing,
    };
    (url, verify)
}

fn is_verify(mode: &str) -> bool {
    matches!(mode, "verify-ca" | "verify-full")
}

/// A URL's query with its `sslmode` rewritten, and the last `sslmode`,
/// which tokio-postgres reads.
fn rewrite_url_ssl_mode(url: &str) -> Option<(String, Option<String>)> {
    let Some((base, query)) = url.split_once('?') else {
        return Some((url.to_string(), None));
    };
    let mut mode = None;
    let mut pairs = Vec::new();
    for pair in query.split('&') {
        let (key, value) = pair.split_once('=').unwrap_or((pair, ""));
        if percent_decode(key)? == "sslmode" {
            let value = percent_decode(value)?;
            if is_verify(&value) {
                pairs.push("sslmode=require".to_string());
                mode = Some(value);
                continue;
            }
            mode = Some(value);
        }
        pairs.push(pair.to_string());
    }
    Some((format!("{base}?{}", pairs.join("&")), mode))
}

fn percent_decode(text: &str) -> Option<String> {
    let bytes = text.as_bytes();
    let mut out = Vec::with_capacity(bytes.len());
    let mut i = 0;
    while i < bytes.len() {
        if bytes[i] == b'%' {
            let hex = text.get(i + 1..i + 3)?;
            // A URL escape is two hex digits. from_str_radix also accepts a sign.
            if !hex.as_bytes().iter().all(u8::is_ascii_hexdigit) {
                return None;
            }
            out.push(u8::from_str_radix(hex, 16).ok()?);
            i += 3;
        } else {
            out.push(bytes[i]);
            i += 1;
        }
    }
    String::from_utf8(out).ok()
}

/// A string of `key=value` pairs with its `sslmode` rewritten, read as
/// tokio-postgres reads one: whitespace between pairs and around `=`, and
/// a value quoted in `'` or bare, `\` escaping the character after it.
fn rewrite_pairs_ssl_mode(text: &str) -> Option<(String, Option<String>)> {
    let chars: Vec<char> = text.chars().collect();
    let mut out = String::with_capacity(text.len());
    let mut mode = None;
    let mut i = 0;
    loop {
        let start = i;
        while i < chars.len() && chars[i].is_whitespace() {
            i += 1;
        }
        out.extend(&chars[start..i]);
        if i == chars.len() {
            break;
        }
        let pair_start = i;
        let key_start = i;
        while i < chars.len() && chars[i] != '=' && !chars[i].is_whitespace() {
            i += 1;
        }
        let key: String = chars[key_start..i].iter().collect();
        while i < chars.len() && chars[i].is_whitespace() {
            i += 1;
        }
        if chars.get(i) != Some(&'=') {
            return None;
        }
        i += 1;
        while i < chars.len() && chars[i].is_whitespace() {
            i += 1;
        }
        let mut value = String::new();
        if chars.get(i) == Some(&'\'') {
            i += 1;
            loop {
                match chars.get(i) {
                    None => return None,
                    Some('\'') => {
                        i += 1;
                        break;
                    }
                    Some('\\') => {
                        value.push(*chars.get(i + 1)?);
                        i += 2;
                    }
                    Some(c) => {
                        value.push(*c);
                        i += 1;
                    }
                }
            }
        } else {
            while let Some(&c) = chars.get(i) {
                if c.is_whitespace() {
                    break;
                }
                if c == '\\' {
                    value.push(*chars.get(i + 1)?);
                    i += 2;
                } else {
                    value.push(c);
                    i += 1;
                }
            }
        }
        if key == "sslmode" && is_verify(&value) {
            out.push_str("sslmode=require");
        } else {
            out.extend(&chars[pair_start..i]);
        }
        if key == "sslmode" {
            mode = Some(value);
        }
    }
    Some((out, mode))
}
