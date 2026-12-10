use crate::error::Error;

/// Refuses a path that is not a valid repository-relative path: empty,
/// absolute, containing a backslash, not in shortest form, or leaving/naming
/// the entire repository. Matches Go's `tasks.CheckPath`.
pub fn check_path(p: &str) -> Result<(), Error> {
    if p.is_empty() {
        return Err(Error::invalid("is empty"));
    }
    if p.contains('\\') {
        return Err(Error::invalid(format!(
            "{p:?} holds a backslash; a path is slash-separated"
        )));
    }
    if p.starts_with('/') {
        return Err(Error::invalid(format!(
            "{p:?} is absolute; a path starts at the repository root"
        )));
    }
    let cleaned = path_clean(p);
    if cleaned != p {
        return Err(Error::invalid(format!(
            "{p:?} is not in its shortest form, which is {cleaned:?}"
        )));
    }
    if p == "." || p == ".." || p.starts_with("../") {
        return Err(Error::invalid(format!(
            "{p:?} leaves the repository or names all of it; name the directories the task reads or writes"
        )));
    }
    Ok(())
}

/// Refuses a pattern that is not a valid repository path or whose segments
/// contain malformed glob syntax. Matches Go's `tasks.CheckPattern`.
pub fn check_pattern(pattern: &str) -> Result<(), Error> {
    check_path(pattern)?;
    for segment in pattern.split('/') {
        if segment == "**" {
            continue;
        }
        if segment.contains("**") {
            return Err(Error::invalid(format!(
                "{pattern:?} holds ** inside a segment; ** stands for whole segments, as a/**/b"
            )));
        }
        if let Err(err) = match_segment(segment, "") {
            return Err(Error::invalid(format!(
                "{pattern:?}: segment {segment:?} is no pattern: {err}"
            )));
        }
    }
    Ok(())
}

/// Reports whether `pattern` covers `name`: it matches `name`, or matches a
/// directory above `name`. Matches Go's `tasks.Covers`.
pub fn covers(pattern: &str, name: &str) -> bool {
    let p: Vec<&str> = pattern.split('/').collect();
    let n: Vec<&str> = name.split('/').collect();
    match_segments(&p, &n, false)
}

/// Reports whether `pattern` matches `name` exactly, segment by segment,
/// without treating a directory prefix as covering nested paths. Matches Go's
/// `tasks.MatchExact`.
pub fn match_exact(pattern: &str, name: &str) -> bool {
    let p: Vec<&str> = pattern.split('/').collect();
    let n: Vec<&str> = name.split('/').collect();
    match_segments(&p, &n, true)
}

/// Reports whether a pattern holds a wildcard (`*`, `?`, or `[`).
pub fn has_wildcard(pattern: &str) -> bool {
    pattern.contains(['*', '?', '['])
}

/// Returns the pattern's leading segments that hold no wildcard, joined by `/`.
/// Returns `""` if the first segment holds a wildcard.
pub fn literal_prefix(pattern: &str) -> String {
    let segments: Vec<&str> = pattern.split('/').collect();
    let mut n = 0;
    while n < segments.len() && !has_wildcard(segments[n]) {
        n += 1;
    }
    segments[..n].join("/")
}

/// Reports whether a path matched by `pattern` may lie at or under `dir`.
/// Matches Go's `tasks.MayWriteUnder`.
pub fn may_write_under(pattern: &str, dir: &str) -> bool {
    let mut p = pattern.split('/');
    let mut d = dir.split('/');
    while let (Some(ps), Some(ds)) = (p.next(), d.next()) {
        if ps == "**" {
            return true;
        }
        if !matches!(match_segment(ps, ds), Ok(true)) {
            return false;
        }
    }
    true
}

fn match_segments(mut pattern: &[&str], mut name: &[&str], exact: bool) -> bool {
    while !pattern.is_empty() {
        if pattern[0] == "**" {
            let rest = &pattern[1..];
            if rest.is_empty() {
                return true;
            }
            for skip in 0..=name.len() {
                if match_segments(rest, &name[skip..], exact) {
                    return true;
                }
            }
            return false;
        }
        if name.is_empty() {
            return false;
        }
        if !matches!(match_segment(pattern[0], name[0]), Ok(true)) {
            return false;
        }
        pattern = &pattern[1..];
        name = &name[1..];
    }
    if exact {
        name.is_empty()
    } else {
        true
    }
}

/// Matches a single path segment using Go's `path.Match` semantics (`*`, `?`,
/// `[a-z]`, `[^a-z]`, `\x` escapes, returning `Err` on malformed syntax).
pub(crate) fn match_segment(pattern: &str, name: &str) -> Result<bool, &'static str> {
    let mut pat = pattern;
    let mut s = name;
    while !pat.is_empty() {
        let (star, chunk, rest) = scan_chunk(pat);
        if star && chunk.is_empty() {
            return Ok(!s.contains('/'));
        }
        let (matched_rest, ok) = match_chunk(chunk, s)?;
        if ok && (matched_rest.is_empty() || !rest.is_empty()) {
            pat = rest;
            s = matched_rest;
            continue;
        }
        if star {
            for (idx, ch) in s.char_indices() {
                if ch == '/' {
                    break;
                }
                let next_s = &s[idx + ch.len_utf8()..];
                let (t, ok) = match_chunk(chunk, next_s)?;
                if ok {
                    if rest.is_empty() && !t.is_empty() {
                        continue;
                    }
                    pat = rest;
                    s = t;
                    break;
                }
            }
            if pat == rest {
                continue;
            }
        }
        // Validate remaining chunks for bad syntax even when match fails,
        // matching Go's path.Match behavior.
        let mut check_pat = rest;
        while !check_pat.is_empty() {
            let (_, ch_chunk, ch_rest) = scan_chunk(check_pat);
            let _ = match_chunk(ch_chunk, "")?;
            check_pat = ch_rest;
        }
        return Ok(false);
    }
    Ok(s.is_empty())
}

fn scan_chunk(mut pattern: &str) -> (bool, &str, &str) {
    let mut star = false;
    while let Some(rest) = pattern.strip_prefix('*') {
        pattern = rest;
        star = true;
    }
    let mut in_range = false;
    let bytes = pattern.as_bytes();
    let mut i = 0;
    while i < bytes.len() {
        match bytes[i] {
            b'\\' => {
                if i + 1 < bytes.len() {
                    i += 1;
                }
            }
            b'[' => in_range = true,
            b']' => in_range = false,
            b'*' if !in_range => break,
            _ => {}
        }
        i += 1;
    }
    (star, &pattern[..i], &pattern[i..])
}

fn match_chunk<'a>(mut chunk: &str, mut s: &'a str) -> Result<(&'a str, bool), &'static str> {
    let mut failed = false;
    while !chunk.is_empty() {
        if !failed && s.is_empty() {
            failed = true;
        }
        let mut chars = chunk.chars();
        let c = chars.next().expect("non-empty chunk");
        match c {
            '[' => {
                let mut r = '\0';
                if !failed {
                    let mut s_chars = s.chars();
                    r = s_chars.next().expect("non-empty s");
                    s = s_chars.as_str();
                }
                chunk = chars.as_str();
                let negated = if let Some(rest) = chunk.strip_prefix('^') {
                    chunk = rest;
                    true
                } else {
                    false
                };
                let mut matched = false;
                let mut nrange = 0usize;
                loop {
                    if !chunk.is_empty() && chunk.starts_with(']') && nrange > 0 {
                        chunk = &chunk[1..];
                        break;
                    }
                    let (lo, rest) = get_esc(chunk)?;
                    chunk = rest;
                    let hi = if let Some(after_dash) = chunk.strip_prefix('-') {
                        let (hi_c, rest2) = get_esc(after_dash)?;
                        chunk = rest2;
                        hi_c
                    } else {
                        lo
                    };
                    if lo <= r && r <= hi {
                        matched = true;
                    }
                    nrange += 1;
                }
                if matched == negated {
                    failed = true;
                }
            }
            '?' => {
                if !failed {
                    let mut s_chars = s.chars();
                    if s_chars.next() == Some('/') {
                        failed = true;
                    } else {
                        s = s_chars.as_str();
                    }
                }
                chunk = chars.as_str();
            }
            '\\' => {
                chunk = chars.as_str();
                if chunk.is_empty() {
                    return Err("syntax error in pattern");
                }
                let mut esc_chars = chunk.chars();
                let esc = esc_chars.next().expect("non-empty");
                chunk = esc_chars.as_str();
                if !failed {
                    let mut s_chars = s.chars();
                    if s_chars.next() != Some(esc) {
                        failed = true;
                    } else {
                        s = s_chars.as_str();
                    }
                }
            }
            _ => {
                chunk = chars.as_str();
                if !failed {
                    let mut s_chars = s.chars();
                    if s_chars.next() != Some(c) {
                        failed = true;
                    } else {
                        s = s_chars.as_str();
                    }
                }
            }
        }
    }
    if failed {
        return Ok(("", false));
    }
    Ok((s, true))
}

fn get_esc(chunk: &str) -> Result<(char, &str), &'static str> {
    if chunk.is_empty() || chunk.starts_with('-') || chunk.starts_with(']') {
        return Err("syntax error in pattern");
    }
    let mut chars = chunk.chars();
    let first = chars.next().expect("non-empty");
    if first == '\\' {
        let rest = chars.as_str();
        if rest.is_empty() {
            return Err("syntax error in pattern");
        }
        let mut r_chars = rest.chars();
        let esc = r_chars.next().expect("non-empty");
        return Ok((esc, r_chars.as_str()));
    }
    Ok((first, chars.as_str()))
}

/// Implements Go's `path.Clean` over slash-separated paths.
fn path_clean(p: &str) -> String {
    if p.is_empty() {
        return ".".to_string();
    }
    let rooted = p.starts_with('/');
    let mut parts: Vec<&str> = Vec::new();
    for seg in p.split('/') {
        match seg {
            "" | "." => {}
            ".." => {
                if let Some(&last) = parts.last() {
                    if last != ".." {
                        parts.pop();
                        continue;
                    }
                }
                if !rooted {
                    parts.push("..");
                }
            }
            other => parts.push(other),
        }
    }
    if rooted {
        format!("/{}", parts.join("/"))
    } else if parts.is_empty() {
        ".".to_string()
    } else {
        parts.join("/")
    }
}
