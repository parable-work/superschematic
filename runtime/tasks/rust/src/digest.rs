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
    if patterns.is_empty() {
        return Err(Error::invalid(
            "digest paths: at least one pattern is required",
        ));
    }
    let pats: Vec<&str> = patterns.iter().map(AsRef::as_ref).collect();
    for &p in &pats {
        if let Err(err) = check_pattern(p) {
            return Err(Error::invalid(format!(
                "digest paths: pattern {p:?}: {err}"
            )));
        }
    }
    let root = root.as_ref();
    if root.as_os_str().is_empty() {
        return Err(Error::invalid("digest paths: root directory is empty"));
    }
    let root_meta =
        fs::metadata(root).map_err(|err| Error::invalid(format!("digest paths: {err}")))?;
    if !root_meta.is_dir() {
        return Err(Error::invalid(format!(
            "digest paths: {:?} is not a directory",
            root
        )));
    }

    let mut seen: BTreeSet<String> = BTreeSet::new();
    let mut lines: Vec<String> = Vec::new();

    for prefix in start_prefixes(&pats) {
        let (start_path, start_meta) = if prefix.is_empty() {
            (root.to_path_buf(), root_meta.clone())
        } else {
            match resolve_no_follow(root, &prefix)? {
                Some((p, m)) => (p, m),
                None => continue,
            }
        };
        let ft = start_meta.file_type();
        if !ft.is_dir() {
            record_entry(
                &prefix,
                &start_path,
                &start_meta,
                &pats,
                &mut seen,
                &mut lines,
            )?;
            continue;
        }
        walk_no_follow(&start_path, &prefix, &pats, &mut seen, &mut lines)?;
    }

    if lines.is_empty() {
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
    Ok(hex_encode(&hasher.finalize()))
}

fn matches_any(patterns: &[&str], rel: &str) -> bool {
    patterns.iter().any(|p| covers(p, rel))
}

fn record_entry(
    rel: &str,
    full_path: &Path,
    meta: &Metadata,
    patterns: &[&str],
    seen: &mut BTreeSet<String>,
    lines: &mut Vec<String>,
) -> Result<(), Error> {
    if seen.contains(rel) || !matches_any(patterns, rel) {
        return Ok(());
    }
    seen.insert(rel.to_string());
    let ft = meta.file_type();
    if ft.is_file() {
        let mode_str = if is_user_executable(meta) {
            "100755"
        } else {
            "100644"
        };
        let sum = hash_file(full_path)
            .map_err(|err| Error::invalid(format!("digest paths: {rel:?}: {err}")))?;
        lines.push(format!("{mode_str} {rel} {sum}"));
        Ok(())
    } else if ft.is_symlink() {
        let target = fs::read_link(full_path)
            .map_err(|err| Error::invalid(format!("digest paths: {rel:?}: {err}")))?;
        let target_bytes = os_str_bytes(target.as_os_str());
        let sum = sha256_hex(target_bytes);
        lines.push(format!("120000 {rel} {sum}"));
        Ok(())
    } else {
        Err(Error::invalid(format!(
            "digest paths: {rel:?} has unsupported file mode"
        )))
    }
}

fn walk_no_follow(
    dir_path: &Path,
    rel_prefix: &str,
    patterns: &[&str],
    seen: &mut BTreeSet<String>,
    lines: &mut Vec<String>,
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
            walk_no_follow(&path, &rel, patterns, seen, lines)?;
        } else {
            record_entry(&rel, &path, &meta, patterns, seen, lines)?;
        }
    }
    Ok(())
}

/// Resolves `prefix` under `root` segment-by-segment without following any
/// symlink. Returns `None` if a segment does not exist or if an intermediate
/// segment is a symlink or non-directory.
fn resolve_no_follow(root: &Path, prefix: &str) -> Result<Option<(PathBuf, Metadata)>, Error> {
    let parts: Vec<&str> = prefix.split('/').collect();
    let mut cur = root.to_path_buf();
    for (i, part) in parts.iter().enumerate() {
        cur.push(part);
        let meta = match fs::symlink_metadata(&cur) {
            Ok(m) => m,
            Err(err) if err.kind() == std::io::ErrorKind::NotFound => return Ok(None),
            Err(err) => return Err(Error::invalid(format!("digest paths: {err}"))),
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
