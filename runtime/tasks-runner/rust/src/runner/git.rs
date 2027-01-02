//! Host-side Git helpers shared by the bundle cache and native checkout.
use super::Error;
use std::path::PathBuf;
use std::process::Command;

pub(crate) fn normalize_base_ref(raw: Option<&str>) -> Option<String> {
    let trimmed = raw?.trim();
    if trimmed.is_empty() {
        return None;
    }
    let stripped = trimmed
        .strip_prefix("refs/heads/")
        .or_else(|| trimmed.strip_prefix("refs/remotes/origin/"))
        .or_else(|| trimmed.strip_prefix("origin/"))
        .unwrap_or(trimmed);
    if stripped.is_empty() {
        None
    } else {
        Some(stripped.to_string())
    }
}

pub(crate) const MIRROR_LATEST_REF: &str = "refs/ci-mirror/latest";
const MIRROR_BASE_REF: &str = "refs/ci-mirror/base";

pub(crate) fn ensure_commit_in_mirror_with_depth(
    mirror_str: &str,
    auth_args: &[String],
    clone_url: &str,
    sha: &str,
    base_sha: Option<&str>,
    shallow: bool,
) -> Result<(), Error> {
    ensure_commit_in_mirror_inner(
        mirror_str,
        auth_args,
        clone_url,
        sha,
        base_sha,
        shallow,
        shallow.then_some(MIRROR_LATEST_REF),
    )
}

fn ensure_commit_in_mirror_inner(
    mirror_str: &str,
    auth_args: &[String],
    clone_url: &str,
    sha: &str,
    base_sha: Option<&str>,
    shallow: bool,
    record_ref: Option<&str>,
) -> Result<(), Error> {
    let check_commit = |id: &str| {
        run_host_git_vec(&[
            "-C".into(),
            mirror_str.into(),
            "cat-file".into(),
            "-e".into(),
            format!("{id}^{{commit}}"),
        ])
    };
    let record_tip = |id: &str| {
        if let Some(target_ref) = record_ref {
            let _ = run_host_git_vec(&[
                "-C".into(),
                mirror_str.into(),
                "update-ref".into(),
                target_ref.into(),
                id.into(),
            ]);
        }
    };
    if check_commit(sha).is_ok() {
        record_tip(sha);
        return Ok(());
    }

    let has_latest = check_commit(MIRROR_LATEST_REF).is_ok();
    let has_saved_base = check_commit(MIRROR_BASE_REF).is_ok();
    let fetch = |tips: &[&str]| {
        let mut args: Vec<String> = vec!["-C".into(), mirror_str.into()];
        args.extend(auth_args.iter().cloned());
        args.extend(["fetch".into(), "-q".into(), "--no-tags".into()]);
        if shallow {
            args.push("--depth=1".into());
        }
        for tip in tips {
            args.push(format!("--negotiation-tip={tip}"));
        }
        args.extend([clone_url.into(), sha.into()]);
        run_host_git_vec(&args)
    };
    // A direct SHA fetch leaves no branch after we remove the bundle refs.
    // Give Git the claim's local, immutable base and the mirror's saved
    // commits so subsequent runs transfer only incremental deltas.
    let mut tips: Vec<&str> = Vec::new();
    if let Some(base) = base_sha.filter(|s| {
        matches!(s.len(), 40 | 64)
            && s.bytes().all(|c| c.is_ascii_hexdigit())
            && check_commit(s).is_ok()
    }) {
        tips.push(base);
    }
    if has_latest {
        tips.push(MIRROR_LATEST_REF);
    }
    if has_saved_base {
        tips.push(MIRROR_BASE_REF);
    }
    // Preserve the plain SHA fetch for older clients and servers.
    if fetch(&tips).is_err() && (tips.is_empty() || fetch(&[]).is_err()) {
        let mut fallback_args: Vec<String> = vec!["-C".into(), mirror_str.into()];
        fallback_args.extend(auth_args.iter().cloned());
        fallback_args.extend(["fetch".into(), "-q".into(), "--no-tags".into()]);
        if shallow {
            fallback_args.push("--depth=1".into());
        }
        fallback_args.extend([
            clone_url.into(),
            "+refs/heads/*:refs/heads/*".into(),
            "+refs/tags/*:refs/tags/*".into(),
        ]);
        run_host_git_vec(&fallback_args)?;
    }

    check_commit(sha)?;
    record_tip(sha);
    Ok(())
}

pub(crate) fn resolve_base_commit_in_mirror_with_depth(
    mirror_str: &str,
    auth_args: &[String],
    clone_url: &str,
    base_ref: Option<&str>,
    base_sha: Option<&str>,
    shallow: bool,
) -> Option<String> {
    if let Some(bsha) = base_sha {
        if ensure_commit_in_mirror_inner(
            mirror_str,
            auth_args,
            clone_url,
            bsha,
            None,
            shallow,
            shallow.then_some(MIRROR_BASE_REF),
        )
        .is_ok()
        {
            return Some(bsha.to_string());
        }
        return None;
    }
    let branch = base_ref?;
    let refspec = format!("+refs/heads/{branch}:refs/heads/{branch}");
    let mut fetch_args: Vec<String> = vec!["-C".into(), mirror_str.into()];
    fetch_args.extend(auth_args.iter().cloned());
    fetch_args.extend(["fetch".into(), "-q".into(), "--no-tags".into()]);
    if shallow {
        fetch_args.push("--depth=1".into());
    }
    fetch_args.extend([clone_url.into(), refspec]);
    let _ = run_host_git_vec(&fetch_args);

    let output = Command::new("git")
        .args([
            "-C",
            mirror_str,
            "rev-parse",
            "--verify",
            &format!("refs/heads/{branch}^{{commit}}"),
        ])
        .output()
        .ok()?;
    if !output.status.success() {
        return None;
    }
    let sha = String::from_utf8_lossy(&output.stdout).trim().to_string();
    if sha.is_empty() {
        None
    } else {
        Some(sha)
    }
}

pub(crate) fn run_host_git(
    args: &[&str],
    target_dir: Option<&PathBuf>,
    create_dir: bool,
) -> Result<(), Error> {
    let mut cmd = Command::new("git");
    cmd.args(args);
    if let Some(dir) = target_dir {
        if create_dir {
            cmd.arg(dir);
        }
    }
    let output = cmd.output()?;
    if !output.status.success() {
        let stderr = String::from_utf8_lossy(&output.stderr);
        return Err(Error::Execution(format!(
            "host git {:?} failed (status {:?}): {}",
            args,
            output.status.code(),
            stderr.trim()
        )));
    }
    Ok(())
}

pub(crate) fn run_host_git_vec(args: &[String]) -> Result<(), Error> {
    let output = Command::new("git").args(args).output()?;
    if !output.status.success() {
        let stderr = String::from_utf8_lossy(&output.stderr);
        // Never leak Authorization headers if an auth-bearing command fails.
        let safe_args: Vec<&str> = args
            .iter()
            .map(|a| {
                if a.starts_with("http.extraHeader=") {
                    "http.extraHeader=<redacted>"
                } else {
                    a.as_str()
                }
            })
            .collect();
        return Err(Error::Execution(format!(
            "host git {safe_args:?} failed (status {:?}): {}",
            output.status.code(),
            stderr.trim()
        )));
    }
    Ok(())
}
