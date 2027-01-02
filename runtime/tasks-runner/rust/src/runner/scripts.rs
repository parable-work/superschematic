//! Shell scripts executed inside a sandbox.
use super::normalize_base_ref;
use super::{path_batch, ARCHIVE_SIZE_MARKER, RESTORE_MAX_CONCURRENCY};
use std::collections::BTreeMap;
use superschematic_tasks::has_wildcard;

pub(super) fn build_clone_checkout_script(
    clone_url: &str,
    sha: &str,
    base_ref: Option<&str>,
    base_sha: Option<&str>,
    warm_base: bool,
) -> String {
    let url_q = shell_quote(clone_url);
    let sha_q = shell_quote(sha);
    let base_branch = normalize_base_ref(base_ref);
    let base_sha = base_sha.map(str::trim).filter(|s| !s.is_empty());
    let base_snippet = if let Some(bsha) = base_sha {
        let branch = base_branch.as_deref().unwrap_or("main");
        let bsha_q = shell_quote(bsha);
        let target_ref_q = shell_quote(&format!("refs/remotes/origin/{branch}"));
        format!(
            "; if ! git cat-file -e {bsha_q}'^{{commit}}' 2>/dev/null; then \
               git fetch -q --no-tags {url_q} {bsha_q}; \
             fi; \
             git update-ref {target_ref_q} {bsha_q}"
        )
    } else if let Some(branch) = base_branch.as_deref() {
        let refspec_q = shell_quote(&format!(
            "+refs/heads/{branch}:refs/remotes/origin/{branch}"
        ));
        format!("; git fetch -q --no-tags {url_q} {refspec_q} || true")
    } else {
        String::new()
    };

    if warm_base {
        format!(
            "set -e; export GIT_CONFIG_COUNT=1 GIT_CONFIG_KEY_0=safe.directory GIT_CONFIG_VALUE_0='*'; \
             WS=\"$PWD\"; \
             if [ ! -d \"$WS/repo/.git\" ]; then git clone {url_q} \"$WS/repo\"; fi; \
             cd \"$WS/repo\"; \
             if ! git checkout -q --detach {sha_q} 2>/dev/null; then \
               git fetch -q --no-tags {url_q} {sha_q} && git checkout -q --detach FETCH_HEAD; \
             fi; \
             actual=$(git rev-parse HEAD); \
             [ \"$actual\" = {sha_q} ]{base_snippet}"
        )
    } else {
        format!(
            "set -e; export GIT_CONFIG_COUNT=1 GIT_CONFIG_KEY_0=safe.directory GIT_CONFIG_VALUE_0='*'; \
             WS=\"$PWD\"; rm -rf \"$WS/repo\"; git clone {url_q} \"$WS/repo\"; cd \"$WS/repo\"; \
             if ! git checkout --detach {sha_q} 2>/dev/null; then \
               git fetch --depth 1 origin {sha_q} && git checkout --detach FETCH_HEAD; \
             fi; \
             actual=$(git rev-parse HEAD); \
             [ \"$actual\" = {sha_q} ]{base_snippet}"
        )
    }
}

pub(super) fn build_bundle_checkout_script(
    ref_name: &str,
    sha: &str,
    base_bundle_ref: Option<(&str, &str)>,
    warm_base: bool,
    checkout_workers: i64,
) -> String {
    let ref_q = shell_quote(ref_name);
    let sha_q = shell_quote(sha);
    let base_fetch = match base_bundle_ref {
        Some((bundle_ref, branch)) => {
            let refspec = shell_quote(&format!("+{bundle_ref}:refs/remotes/origin/{branch}"));
            format!("git -C \"$WS/repo\" fetch -q --no-tags \"$WS/.repo.bundle\" {refspec}; ")
        }
        None => String::new(),
    };
    let init = if warm_base {
        r#"if [ ! -d "$WS/repo/.git" ]; then git init -q "$WS/repo"; fi"#
    } else {
        r#"rm -rf "$WS/repo"; git init -q "$WS/repo""#
    };
    format!(
        "set -e; export GIT_CONFIG_COUNT=1 GIT_CONFIG_KEY_0=safe.directory GIT_CONFIG_VALUE_0='*'; \
         WS=\"$PWD\"; {init}; \
         git -C \"$WS/repo\" fetch -q --no-tags \"$WS/.repo.bundle\" {ref_q}; \
         git -C \"$WS/repo\" -c checkout.workers={checkout_workers} checkout -q --detach FETCH_HEAD; \
         {base_fetch}rm -f \"$WS/.repo.bundle\"; \
         cd \"$WS/repo\"; \
         actual=$(git rev-parse HEAD); \
         [ \"$actual\" = {sha_q} ]"
    )
}

pub fn build_shallow_checkout_script(
    ref_name: &str,
    sha: &str,
    base_bundle_ref: Option<(&str, &str)>,
    warm_base: bool,
    checkout_workers: i64,
) -> String {
    let ref_q = shell_quote(ref_name);
    let sha_q = shell_quote(sha);
    let base_update = match base_bundle_ref {
        Some((bundle_ref, branch)) => {
            let target_ref_q = shell_quote(&format!("refs/remotes/origin/{branch}"));
            let src_ref_q = shell_quote(bundle_ref);
            format!(
                "git -C \"$WS/repo\" update-ref {target_ref_q} {src_ref_q}; \
                 git -C \"$WS/repo\" update-ref -d {src_ref_q} || true; "
            )
        }
        None => String::new(),
    };
    let prep = if warm_base {
        r#"rm -rf "$WS/repo/.git"; mkdir -p "$WS/repo/.git""#
    } else {
        r#"rm -rf "$WS/repo"; mkdir -p "$WS/repo/.git""#
    };
    format!(
        "set -e; export GIT_CONFIG_COUNT=1 GIT_CONFIG_KEY_0=safe.directory GIT_CONFIG_VALUE_0='*'; \
         WS=\"$PWD\"; {prep}; \
         tar -xf \"$WS/.repo.bundle\" -C \"$WS/repo/.git\"; \
         rm -f \"$WS/.repo.bundle\"; \
         git -C \"$WS/repo\" config core.bare false; \
         git -C \"$WS/repo\" -c checkout.workers={checkout_workers} checkout -f -q --detach {ref_q}; \
         git -C \"$WS/repo\" update-ref -d {ref_q} || true; \
         {base_update}cd \"$WS/repo\"; \
         actual=$(git rev-parse HEAD); \
         [ \"$actual\" = {sha_q} ]"
    )
}

/// Builds the shell script executed inside a pod to run a task's command with
/// its declared environment. Exports `SOURCE_DATE_EPOCH=0` by default for
/// reproducible build outputs before applying task-specific `env` overrides.
pub fn build_task_run_script(argv: &[String], env: &BTreeMap<String, String>) -> String {
    let mut parts = vec![
        String::from("set -e"),
        String::from(
            "export GIT_CONFIG_COUNT=1 GIT_CONFIG_KEY_0=safe.directory GIT_CONFIG_VALUE_0='*'",
        ),
        String::from("export SOURCE_DATE_EPOCH=0"),
        String::from("WS=\"$PWD\""),
        String::from("mkdir -p \"$WS/.task-outputs\" \"$WS/.task-uses\""),
        String::from("export TASK_OUTPUTS=\"$WS/.task-outputs\""),
        String::from("export TASK_USES=\"$WS/.task-uses\""),
        String::from("cd \"$WS/repo\""),
    ];
    for (k, v) in env {
        parts.push(format!("export {k}={}", shell_quote(v)));
    }
    let cmd = argv
        .iter()
        .map(|arg| shell_quote(arg))
        .collect::<Vec<_>>()
        .join(" ");
    parts.push(format!("exec {cmd}"));
    parts.join("; ")
}

/// Builds the shell script executed inside a pod to pack a declared `paths`
/// output into `remote_rel` (relative to `$WS`). Missing candidate paths or
/// unmatched globs are skipped. Empty matches and unsafe paths fail.
pub fn build_pack_paths_script(remote_rel: &str, paths: &[String]) -> String {
    if remote_rel.contains('/') || superschematic_tasks::check_path(remote_rel).is_err() {
        return "echo 'invalid output archive name' >&2; exit 1".to_string();
    }
    if paths
        .iter()
        .any(|p| superschematic_tasks::check_pattern(p).is_err())
    {
        return "echo 'invalid output pattern' >&2; exit 1".to_string();
    }
    let script = render_pack_script(remote_rel, paths, false);
    if script.len() <= path_batch::BATCH_BYTES {
        return script;
    }
    // Drop redundant quotes on long lists of simple relative paths before
    // rejecting a command that no longer fits after the safety checks.
    render_pack_script(remote_rel, paths, true)
}

fn render_pack_script(remote_rel: &str, paths: &[String], compact: bool) -> String {
    let quote = |p: &String| {
        if compact
            && p.bytes()
                .all(|c| c.is_ascii_alphanumeric() || b"_-./".contains(&c))
        {
            p.clone()
        } else if has_wildcard(p) {
            shell_glob(p)
        } else {
            shell_quote(p)
        }
    };
    // A final symlink is itself an output. Tar must never walk through a
    // symlink on the way to a selected file, including a glob match.
    let check_parents = r#"parent=$p; while [ "${parent%/*}" != "$parent" ]; do parent=${parent%/*}; if [ -L "$parent" ]; then echo "symlink in output path: $p" >&2; exit 1; fi; done"#;
    let any_glob = paths.iter().any(|p| has_wildcard(p));
    let rel_q = shell_quote(remote_rel);
    // A task can leave hard links or symlinks at the archive destinations.
    // Unlink existing names so packing one output cannot overwrite another.
    let setup = format!(
        r#"set -e; WS="$PWD"; dest="$WS/"{rel_q}; if [ -e "$dest" ] || [ -L "$dest" ]; then rm -f -- "$dest"; fi; cd "$WS/repo""#
    );
    let size_suffix =
        format!("sz=$(wc -c < \"$dest\" | tr -d ' '); echo \"{ARCHIVE_SIZE_MARKER}$sz\"");
    let args = paths.iter().map(quote).collect::<Vec<_>>().join(" ");
    if any_glob {
        format!(
            "{setup}; bash -e -c {} _ \"$dest\"; {size_suffix}",
            shell_quote(&format!(
                "shopt -s nullglob dotglob; shopt -s globstar 2>/dev/null || true; existing=(); \
                 for p in {args}; do if [ -e \"$p\" ] || [ -L \"$p\" ]; then {check_parents}; existing+=(\"$p\"); fi; done; \
                 if [ \"${{#existing[@]}}\" -eq 0 ]; then echo \"no output paths matched\" >&2; exit 1; fi; \
                 tar -czf \"$1\" -- \"${{existing[@]}}\""
            ))
        )
    } else {
        format!(
            "{setup}; set -- {args}; found=0; \
             for p in \"$@\"; do if [ -e \"$p\" ] || [ -L \"$p\" ]; then {check_parents}; set -- \"$@\" \"$p\"; found=1; fi; shift; done; \
             if [ \"$found\" -eq 0 ]; then echo \"no output paths matched\" >&2; exit 1; fi; \
             tar -czf \"$dest\" -- \"$@\"; {size_suffix}"
        )
    }
}
pub(super) fn build_parallel_restore_script(remote_archives: &[String]) -> String {
    if remote_archives.len() <= 1 {
        let q = shell_quote(&remote_archives[0]);
        return format!(
            "set -e; WS=\"$PWD\"; tar -xzf \"$WS/\"{q} -C \"$WS/repo\" && rm -f \"$WS/\"{q}"
        );
    }
    // Extract each archive concurrently into an isolated per-archive staging
    // directory so parallel `tar` workers never race on `mkdir` of shared
    // parent paths (such as a shared `dist/...` tree under gVisor), then
    // merge into `$WS/repo` via hardlinks (falling back to copy when needed).
    // Uses a compact loop so tasks with 70+ upstream outputs stay well under
    // the sandbox 16 KiB shell-command limit.
    let mut args = String::new();
    for rel in remote_archives {
        args.push(' ');
        args.push_str(&shell_quote(rel));
    }
    format!(
        "set -e; WS=\"$PWD\"; S=\"$WS/.restore-tmp\"; rm -rf \"$S\"; mkdir -p \"$S\"; i=0; p=\"\"\n\
f(){{ mkdir -p \"$S/$1\" && tar -xzf \"$WS/$2\" -C \"$S/$1\" && rm -f \"$WS/$2\"; }}\n\
m(){{ for d in \"$S\"/*; do [ -d \"$d\" ] || continue; cp -alf \"$d/.\" \"$WS/repo/\" 2>/dev/null || cp -af \"$d/.\" \"$WS/repo/\"; rm -rf \"$d\"; done; }}\n\
w(){{ rc=0; for x in $p; do wait \"$x\" || rc=1; done; [ \"$rc\" -eq 0 ] || {{ rm -rf \"$S\"; exit \"$rc\"; }}; m; p=\"\"; }}\n\
for a in{args}; do f \"$i\" \"$a\" & p=\"$p $!\"; i=$((i+1)); if [ $((i % {RESTORE_MAX_CONCURRENCY})) -eq 0 ]; then w; fi; done\n\
w; rm -rf \"$S\"\n"
    )
}

/// POSIX single-quote shell escaping.
pub(crate) fn shell_quote(s: &str) -> String {
    if s.is_empty() {
        return "''".to_string();
    }
    let mut out = String::with_capacity(s.len() + 2);
    out.push('\'');
    for ch in s.chars() {
        if ch == '\'' {
            out.push_str("'\\''");
        } else {
            out.push(ch);
        }
    }
    out.push('\'');
    out
}

/// Escapes a repository-relative glob pattern for bash expansion while keeping
/// `*`, `?`, `[`, `]` unquoted.
pub(crate) fn shell_glob(pattern: &str) -> String {
    let mut out = String::with_capacity(pattern.len() + 4);
    let mut chunk = String::new();
    let flush = |chunk: &mut String, out: &mut String| {
        if !chunk.is_empty() {
            out.push_str(&shell_quote(chunk));
            chunk.clear();
        }
    };
    for ch in pattern.chars() {
        if matches!(ch, '*' | '?' | '[' | ']') {
            flush(&mut chunk, &mut out);
            out.push(ch);
        } else {
            chunk.push(ch);
        }
    }
    flush(&mut chunk, &mut out);
    out
}
