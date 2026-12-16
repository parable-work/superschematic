//! Send consecutive paths outputs in one sandbox execution. The pod still
//! packs separate archives in declaration order, with one gzip process at a
//! time. Each archive retains its own digest, transfer and cache entry.

use std::collections::VecDeque;

use superschematic_tasks::{Output, OUTPUT_PATHS};

use super::{build_pack_paths_script, Error, ARCHIVE_SIZE_MARKER};

// Bound the request by StartExecutionInput.shell's character limit.
// Count bytes conservatively for batches and characters for a single output.
pub(super) const BATCH_BYTES: usize = 16 * 1024;
const BATCH_OUTPUTS: usize = 12;

/// The caller starts a batch only at a paths output. Stop at other kinds
/// so value/image reads and errors keep their original order.
pub(super) fn build_batch(outputs: &[Output]) -> Result<(String, usize), Error> {
    let mut script = String::from("set -e;");
    let mut count = 0;
    for decl in outputs.iter().take(BATCH_OUTPUTS) {
        // Never overwrite an archive the runner has yet to download.
        if !matches!(decl.kind.as_str(), OUTPUT_PATHS | "")
            || outputs[..count].iter().any(|prev| prev.name == decl.name)
        {
            break;
        }
        let command = build_pack_paths_script(&format!(".out-{}.tar.gz", decl.name), &decl.paths);
        // A subshell isolates cd, the positional arguments and tar failures.
        let step = format!(" ({command});");
        if script.len() + step.len() > BATCH_BYTES {
            if count == 0 {
                if command.chars().count() > BATCH_BYTES {
                    return Err(Error::Execution(format!(
                        "cannot pack output {:?}: command exceeds the sandbox limit of {BATCH_BYTES} characters",
                        decl.name
                    )));
                }
                return Ok((command, 1));
            }
            break;
        }
        script.push_str(&step);
        count += 1;
    }
    Ok((script, count))
}

/// Size hints select inline or streaming transfer. If the log was truncated
/// or malformed, never assign one archive's size to a different archive.
pub(super) fn archive_sizes(logs: &str, count: usize) -> VecDeque<Option<u64>> {
    let hints: VecDeque<_> = logs
        .lines()
        .filter_map(|line| line.trim().strip_prefix(ARCHIVE_SIZE_MARKER))
        .map(|value| value.trim().parse::<u64>().ok())
        .collect();
    if hints.len() == count {
        hints
    } else {
        VecDeque::from(vec![None; count])
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::{fs, process::Command};
    use superschematic_tasks::{digest_paths, OUTPUT_IMAGE, OUTPUT_VALUE};

    fn paths(name: &str, files: &[&str]) -> Output {
        Output {
            name: name.into(),
            kind: OUTPUT_PATHS.into(),
            paths: files.iter().map(|p| (*p).to_string()).collect(),
            key_by: "content".into(),
        }
    }

    #[test]
    fn packs_overlapping_projections_as_separate_canonical_archives() {
        let ws = tempfile::tempdir().unwrap();
        let repo = ws.path().join("repo");
        fs::create_dir_all(repo.join("dist/pkg/src")).unwrap();
        fs::write(repo.join("dist/pkg/Cargo.toml"), "manifest").unwrap();
        fs::write(repo.join("dist/pkg/src/lib.rs"), "mod model;").unwrap();
        fs::write(repo.join("dist/pkg/src/model.rs"), "struct T;").unwrap();
        fs::write(repo.join("dist/it's $(false).json"), "data").unwrap();
        #[cfg(unix)]
        {
            use std::os::unix::fs::symlink;
            symlink("pkg/src/lib.rs", repo.join("dist/entry")).unwrap();
            // A stale destination must not make one archive overwrite the other.
            symlink(".out-full.tar.gz", ws.path().join(".out-thin.tar.gz")).unwrap();
        }
        let outputs = [
            paths("full", &["dist/p*", "missing"]),
            paths("thin", &["dist/pkg/Cargo.toml", "dist/pkg/src/lib.rs"]),
            paths("data", &["dist/it's $(false).json", "dist/entry"]),
        ];
        let (script, count) = build_batch(&outputs).unwrap();
        assert_eq!(count, outputs.len());
        let run = Command::new("sh")
            .current_dir(ws.path())
            .args(["-c", &script])
            .output()
            .unwrap();
        assert!(
            run.status.success(),
            "{}",
            String::from_utf8_lossy(&run.stderr)
        );
        let sizes = archive_sizes(&String::from_utf8_lossy(&run.stdout), count);
        for (decl, size) in outputs.iter().zip(sizes) {
            let archive = ws.path().join(format!(".out-{}.tar.gz", decl.name));
            assert_eq!(size, Some(fs::metadata(&archive).unwrap().len()));
            let expected = digest_paths(&repo, &decl.paths).unwrap();
            let actual =
                super::super::canonical_paths_digest_from_archive(&archive, &decl.paths, ws.path())
                    .unwrap();
            assert_eq!(expected, actual);
            let listed = Command::new("tar")
                .arg("-tzf")
                .arg(&archive)
                .output()
                .unwrap();
            assert!(listed.status.success());
            for file in String::from_utf8_lossy(&listed.stdout).lines() {
                assert!(
                    decl.paths
                        .iter()
                        .any(|p| superschematic_tasks::covers(p, file.trim_end_matches('/'))),
                    "{file}"
                );
            }
        }
    }

    #[test]
    fn failures_stop_packing_before_later_archives() {
        let ws = tempfile::tempdir().unwrap();
        let repo = ws.path().join("repo");
        fs::create_dir_all(&repo).unwrap();
        fs::write(repo.join("file"), "ok").unwrap();
        #[cfg(unix)]
        std::os::unix::fs::symlink("..", repo.join("outside")).unwrap();
        for missing in [
            "missing",
            "missing-*",
            "../repo/file",
            "outside/repo/file",
            "outside/repo/f*",
        ] {
            let outputs = [
                paths("first", &["file"]),
                paths("fail", &[missing]),
                paths("last", &["file"]),
            ];
            let (script, count) = build_batch(&outputs).unwrap();
            assert_eq!(count, 3);
            let run = Command::new("sh")
                .current_dir(ws.path())
                .args(["-c", &script])
                .output()
                .unwrap();
            assert!(!run.status.success(), "packed {missing}");
            assert!(ws.path().join(".out-first.tar.gz").is_file());
            assert!(!ws.path().join(".out-fail.tar.gz").exists());
            assert!(!ws.path().join(".out-last.tar.gz").exists());
        }
    }

    #[test]
    fn batches_respect_kinds_names_and_command_limits() {
        let mut outputs: Vec<_> = (0..BATCH_OUTPUTS + 2)
            .map(|i| paths(&format!("part-{i}"), &["dist"]))
            .collect();
        let (_, n) = build_batch(&outputs).unwrap();
        assert!(n > 1 && n <= BATCH_OUTPUTS);
        assert_eq!(build_batch(&outputs[n..]).unwrap().1, outputs.len() - n);
        for kind in [OUTPUT_IMAGE, OUTPUT_VALUE] {
            outputs[2].kind = kind.into();
            assert_eq!(build_batch(&outputs).unwrap().1, 2);
        }
        outputs[1] = outputs[0].clone();
        assert_eq!(build_batch(&outputs).unwrap().1, 1);
        let mut long = paths("z", &[]);
        long.paths = (0..162)
            .map(|i| format!("{}{:03}", "x".repeat(92), i))
            .collect();
        let (script, n) = build_batch(&[long.clone(), paths("more", &["extra"])]).unwrap();
        assert_eq!(n, 1);
        assert!(script.len() <= BATCH_BYTES);
        long.paths.extend(long.paths.clone());
        assert!(build_batch(&[long])
            .unwrap_err()
            .to_string()
            .contains("16384"));
    }

    #[test]
    fn missing_size_hints_cannot_shift_later_downloads() {
        let entry = format!("{ARCHIVE_SIZE_MARKER}128\n");
        assert_eq!(archive_sizes(&entry, 2), [None, None]);
        assert_eq!(archive_sizes(&entry.repeat(3), 2), [None, None]);
        let partial = format!("{ARCHIVE_SIZE_MARKER}invalid\n{entry}");
        assert_eq!(archive_sizes(&partial, 2), [None, Some(128)]);
    }
}
