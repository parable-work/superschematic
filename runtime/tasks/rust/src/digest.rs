use std::collections::BTreeSet;
use std::fs::{self, File, Metadata};
use std::io::Read;
use std::path::{Path, PathBuf};

use sha2::{Digest, Sha256};

use crate::canonical::{hex_encode, sha256_hex};
use crate::error::Error;
use crate::model::{
    is_valid_hex_digest, is_valid_image_digest, is_valid_name, AWAIT_BY_CONTENT, AWAIT_BY_KEY,
};
use crate::pattern::{check_pattern, covers, literal_prefix};

/// One resolved upstream output supplied to [`complete_key`]: either a content
/// digest (`by == AWAIT_BY_CONTENT`) or a completed upstream task key
/// (`by == AWAIT_BY_KEY`).
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct AwaitedValue {
    pub task: String,
    pub output: String,
    pub by: String,
    pub value: String,
}

/// Turns a pending task's `pre_key` and the resolved values of its awaited
/// upstream outputs into the task's final input key.
///
/// The result is independent of `awaited`'s order and domain-separated from
/// direct task keys via the leading `"pre "` line. Matches Go's
/// `tasks.CompleteKey`.
pub fn complete_key(pre_key: &str, awaited: &[AwaitedValue]) -> Result<String, Error> {
    if !is_valid_hex_digest(pre_key) {
        return Err(Error::invalid(format!(
            "complete key: preKey {pre_key:?} is not a 64-character lowercase hex digest"
        )));
    }
    if awaited.is_empty() {
        return Err(Error::invalid(
            "complete key: at least one awaited value is required",
        ));
    }
    let mut seen: BTreeSet<(&str, &str)> = BTreeSet::new();
    let mut lines: Vec<String> = Vec::with_capacity(awaited.len());
    for (i, a) in awaited.iter().enumerate() {
        if !is_valid_name(&a.task) {
            return Err(Error::invalid(format!(
                "complete key: awaited[{i}] has invalid task name {:?}",
                a.task
            )));
        }
        if !is_valid_name(&a.output) {
            return Err(Error::invalid(format!(
                "complete key: awaited[{i}] has invalid output name {:?}",
                a.output
            )));
        }
        if !seen.insert((a.task.as_str(), a.output.as_str())) {
            return Err(Error::invalid(format!(
                "complete key: duplicate awaited output {}.{}",
                a.task, a.output
            )));
        }
        if a.value.is_empty() || a.value.contains(['\r', '\n']) {
            return Err(Error::invalid(format!(
                "complete key: awaited {}.{} value must be non-empty and single-line",
                a.task, a.output
            )));
        }
        match a.by.as_str() {
            AWAIT_BY_CONTENT => {
                lines.push(format!("content {} {} {}", a.task, a.output, a.value));
            }
            AWAIT_BY_KEY => {
                if !is_valid_hex_digest(&a.value) {
                    return Err(Error::invalid(format!(
                        "complete key: awaited {}.{} key value {:?} is not a 64-character lowercase hex digest",
                        a.task, a.output, a.value
                    )));
                }
                lines.push(format!("use {} {} {}", a.task, a.output, a.value));
            }
            other => {
                return Err(Error::invalid(format!(
                    "complete key: awaited {}.{} has unknown kind {other:?}",
                    a.task, a.output
                )));
            }
        }
    }
    lines.sort();
    let mut payload = String::from("superschematic-task-key\npre ");
    payload.push_str(pre_key);
    payload.push('\n');
    for line in &lines {
        payload.push_str(line);
        payload.push('\n');
    }
    Ok(sha256_hex(payload.as_bytes()))
}

/// Returns the lowercase hex SHA-256 digest of `value`'s UTF-8 bytes.
/// Matches Go's `tasks.DigestValue`.
pub fn digest_value(value: &str) -> String {
    sha256_hex(value.as_bytes())
}

/// Trims surrounding whitespace from an OCI image digest, validates it as
/// `sha256:<64 lowercase hex>`, and returns the canonical digest.
/// Matches Go's `tasks.DigestImage`.
pub fn digest_image(digest: &str) -> Result<String, Error> {
    let trimmed = digest.trim();
    if !is_valid_image_digest(trimmed) {
        return Err(Error::invalid(format!(
            "digest image: {digest:?} does not match ^sha256:[0-9a-f]{{64}}$"
        )));
    }
    Ok(trimmed.to_string())
}

/// Computes the canonical content digest over every non-directory entry under
/// `root` whose slash-separated relative path is covered by at least one
/// pattern in `patterns`. Matches Go's `tasks.DigestPaths`.
///
/// Symlinks are never followed: a matching symlink is hashed by its link
/// target with mode `120000`. Regular files are hashed by their bytes with
/// mode `100755` when the user execute bit is set and `100644` otherwise.
/// Empty directories emit no entry. Special files (FIFOs, sockets, devices)
/// and pattern lists matching no files are refused.
pub fn digest_paths<P: AsRef<Path>, S: AsRef<str>>(
    root: P,
    patterns: &[S],
) -> Result<String, Error> {
    Ok(digest_paths_with_matches(root, patterns)?.0)
}

/// Computes [`digest_paths`] and the sorted, unique relative paths it hashed
/// in one walk. Use this to build an archive manifest for the same output.
pub fn digest_paths_with_matches<P: AsRef<Path>, S: AsRef<str>>(
    root: P,
    patterns: &[S],
) -> Result<(String, Vec<String>), Error> {
    let root = root.as_ref();
    let mut lines = Vec::new();
    let paths = visit_matches(root, patterns, "digest paths", |rel, path, meta| {
        let (mode, sum) = if meta.is_symlink() {
            let target = fs::read_link(path)
                .map_err(|err| Error::invalid(format!("digest paths: {rel:?}: {err}")))?;
            ("120000", sha256_hex(os_str_bytes(target.as_os_str())))
        } else {
            let mode = if is_user_executable(meta) {
                "100755"
            } else {
                "100644"
            };
            let sum = hash_file(path)
                .map_err(|err| Error::invalid(format!("digest paths: {rel:?}: {err}")))?;
            (mode, sum)
        };
        lines.push(format!("{mode} {rel} {sum}"));
        Ok(())
    })?;
    if lines.is_empty() {
        let pats: Vec<&str> = patterns.iter().map(AsRef::as_ref).collect();
        return Err(Error::invalid(format!(
            "digest paths: patterns {pats:?} matched no files under {:?}",
            root
        )));
    }
    lines.sort();
    let mut hasher = Sha256::new();
    for line in &lines {
        hasher.update(line.as_bytes());
        hasher.update(b"\n");
    }
    Ok((hex_encode(&hasher.finalize()), paths))
}

/// Lists the regular files and symlinks [`digest_paths`] would hash without
/// reading their contents. Returns sorted, unique, slash-separated relative
/// paths. An empty match is valid here, for callers with optional outputs.
pub fn matched_paths<P: AsRef<Path>, S: AsRef<str>>(
    root: P,
    patterns: &[S],
) -> Result<Vec<String>, Error> {
    visit_matches(
        root.as_ref(),
        patterns,
        "collect output paths",
        |_, _, _| Ok(()),
    )
}

// Visit entries with their original path and no-follow metadata so hashing
// never needs to reconstruct a path or re-walk a literal prefix.
fn visit_matches<S: AsRef<str>>(
    root: &Path,
    patterns: &[S],
    context: &str,
    mut visit: impl FnMut(&str, &Path, &Metadata) -> Result<(), Error>,
) -> Result<Vec<String>, Error> {
    if patterns.is_empty() {
        return Err(Error::invalid(format!(
            "{context}: at least one pattern is required"
        )));
    }
    let pats: Vec<&str> = patterns.iter().map(AsRef::as_ref).collect();
    for &p in &pats {
        check_pattern(p)
            .map_err(|err| Error::invalid(format!("{context}: pattern {p:?}: {err}")))?;
    }
    if root.as_os_str().is_empty() {
        return Err(Error::invalid(format!(
            "{context}: root directory is empty"
        )));
    }
    let root_meta =
        fs::metadata(root).map_err(|err| Error::invalid(format!("{context}: {err}")))?;
    if !root_meta.is_dir() {
        return Err(Error::invalid(format!(
            "{context}: {:?} is not a directory",
            root
        )));
    }

    let mut seen = BTreeSet::new();
    let mut record = |rel: &str, path: &Path, meta: &Metadata| {
        if !pats.iter().any(|p| covers(p, rel)) || !seen.insert(rel.to_owned()) {
            return Ok(());
        }
        if !meta.is_file() && !meta.is_symlink() {
            return Err(Error::invalid(format!(
                "{context}: {rel:?} has unsupported file mode"
            )));
        }
        visit(rel, path, meta)
    };
    for prefix in start_prefixes(&pats) {
        if prefix.is_empty() {
            walk_no_follow(root, "", &mut record)?;
        } else if let Some((path, meta)) = resolve_no_follow(root, &prefix, context)? {
            if meta.is_dir() {
                walk_no_follow(&path, &prefix, &mut record)?;
            } else {
                record(&prefix, &path, &meta)?;
            }
        }
    }
    Ok(seen.into_iter().collect())
}

fn walk_no_follow(
    dir_path: &Path,
    rel_prefix: &str,
    record: &mut impl FnMut(&str, &Path, &Metadata) -> Result<(), Error>,
) -> Result<(), Error> {
    let entries = fs::read_dir(dir_path)?;
    for entry_res in entries {
        let entry = entry_res?;
        let name = entry.file_name();
        let name_str = name.to_string_lossy();
        let rel = if rel_prefix.is_empty() {
            name_str.into_owned()
        } else {
            format!("{rel_prefix}/{name_str}")
        };
        let path = entry.path();
        let meta = fs::symlink_metadata(&path)?;
        let ft = meta.file_type();
        if ft.is_dir() {
            walk_no_follow(&path, &rel, record)?;
        } else {
            record(&rel, &path, &meta)?;
        }
    }
    Ok(())
}

/// Resolves `prefix` under `root` segment-by-segment without following any
/// symlink. Returns `None` if a segment does not exist or if an intermediate
/// segment is a symlink or non-directory.
fn resolve_no_follow(
    root: &Path,
    prefix: &str,
    context: &str,
) -> Result<Option<(PathBuf, Metadata)>, Error> {
    let parts: Vec<&str> = prefix.split('/').collect();
    let mut cur = root.to_path_buf();
    for (i, part) in parts.iter().enumerate() {
        cur.push(part);
        let meta = match fs::symlink_metadata(&cur) {
            Ok(m) => m,
            Err(err) if err.kind() == std::io::ErrorKind::NotFound => return Ok(None),
            Err(err) => return Err(Error::invalid(format!("{context}: {err}"))),
        };
        if i == parts.len() - 1 {
            return Ok(Some((cur, meta)));
        }
        let ft = meta.file_type();
        if ft.is_symlink() || !ft.is_dir() {
            return Ok(None);
        }
    }
    Ok(None)
}

fn start_prefixes(patterns: &[&str]) -> Vec<String> {
    let mut prefixes: Vec<String> = Vec::with_capacity(patterns.len());
    for &p in patterns {
        let lp = literal_prefix(p);
        if lp.is_empty() {
            return vec![String::new()];
        }
        prefixes.push(lp);
    }
    prefixes.sort();
    let mut minimal: Vec<String> = Vec::with_capacity(prefixes.len());
    for lp in prefixes {
        let covered = minimal.iter().any(|prev| {
            lp == *prev
                || (lp.len() > prev.len()
                    && lp.starts_with(prev.as_str())
                    && lp.as_bytes()[prev.len()] == b'/')
        });
        if !covered {
            minimal.push(lp);
        }
    }
    minimal
}

fn hash_file(path: &Path) -> Result<String, std::io::Error> {
    let mut f = File::open(path)?;
    let mut hasher = Sha256::new();
    let mut buf = [0u8; 32 * 1024];
    loop {
        let n = f.read(&mut buf)?;
        if n == 0 {
            break;
        }
        hasher.update(&buf[..n]);
    }
    Ok(hex_encode(&hasher.finalize()))
}

#[cfg(unix)]
fn is_user_executable(meta: &Metadata) -> bool {
    use std::os::unix::fs::PermissionsExt;
    meta.permissions().mode() & 0o100 != 0
}

#[cfg(not(unix))]
fn is_user_executable(_meta: &Metadata) -> bool {
    false
}

#[cfg(unix)]
fn os_str_bytes(s: &std::ffi::OsStr) -> &[u8] {
    use std::os::unix::ffi::OsStrExt;
    s.as_bytes()
}

#[cfg(not(unix))]
fn os_str_bytes(s: &std::ffi::OsStr) -> &[u8] {
    s.to_str().map(str::as_bytes).unwrap_or_default()
}
