//! Best-effort measurements from a single Rust check's pod.
//! A task can influence the daemon. These counters are placement hints only.

use super::{
    execution_has_attestation, CheckClaim, Duration, ExecutionView, ResolvedTaskSpec, WorkerContext,
};

// Run the installed tools in a separate execution, outside the repository.
// Keep cache locations and all other daemon output out of the event stream.
// sccache 0.21 emits empty per-language counts when no daemon is running.
const PROBE: &str = r#"
[ -z "${SCCACHE_SERVER_UDS-}${SCCACHE_SERVER_PORT-}" ] || exit 1
cache_counts() {
    stats=$(/usr/local/bin/sccache --show-stats --stats-format=json) || return 1
    printf '%s\n' "$stats" | /usr/bin/jq -ce 'def rust: .counts | select(type=="object") | if has("Rust") then .Rust else 0 end | select(type=="number"); .stats | [(.cache_hits | rust), (.cache_misses | rust)]'
}

scratch_bytes() {
    [ -d /tmp ] && [ ! -L /tmp ] || return 1
    # gVisor can label a disk-backed emptyDir as tmpfs. Check for a
    # distinct mount without inferring the backing medium from that label.
    /usr/bin/awk '
        $5 == "/" { roots++; root = $3 }
        $5 == "/tmp" {
            mounts++; device = $3
            for (i = 7; i <= NF; i++) if ($i == "-") { fs = $(i + 1); break }
        }
        END { exit !(roots == 1 && mounts == 1 && root != device &&
                     fs != "" && fs !~ /^(devtmpfs|ramfs)$/) }
    ' /proc/self/mountinfo || return 1
    usage=$(/usr/bin/timeout -s KILL 0.5s /usr/bin/du -sx -B1 -- /tmp) || return 1
    bytes=${usage%%[[:space:]]*}
    case "$bytes" in ''|*[!0-9]*) return 1 ;; esac
    printf '%s' "$bytes"
}

counts=$(cache_counts 2>/dev/null) || counts='[0,0]'
if bytes=$(scratch_bytes 2>/dev/null); then
    printf '{"counts":%s,"scratch_bytes":%s}\n' "$counts" "$bytes"
else
    printf '%s\n' "$counts"
fi
"#;

pub(super) struct RustCache {
    pub hits: u32,
    pub misses: u32,
    pub scratch_bytes: Option<u64>,
}

impl RustCache {
    fn parse(output: &str) -> Option<Self> {
        #[derive(serde::Deserialize)]
        #[serde(untagged, deny_unknown_fields)]
        enum Reading {
            Counts([u32; 2]),
            WithScratch {
                counts: [u32; 2],
                scratch_bytes: u64,
            },
        }
        let ([hits, misses], scratch_bytes) = match serde_json::from_str(output).ok()? {
            Reading::Counts(counts) => (counts, None),
            Reading::WithScratch {
                counts,
                scratch_bytes,
            } => (counts, Some(scratch_bytes)),
        };
        (hits.checked_add(misses)? > 0 || scratch_bytes.is_some()).then_some(Self {
            hits,
            misses,
            scratch_bytes,
        })
    }
}

impl WorkerContext {
    pub(super) async fn rust_cache(
        &self,
        pod_id: &str,
        epoch: Option<i64>,
        claim: &CheckClaim,
        spec: &ResolvedTaskSpec,
        task: &ExecutionView,
    ) -> Option<RustCache> {
        let epoch = epoch?;
        // One task per pod. Skip snapshots, sidecars and custom endpoints
        // where counters could span several checks or processes.
        if !spec.rust_inputs
            || !execution_has_attestation(task)
            || task.oom_killed == Some(true)
            || self.config.pods_base_id.is_some()
            || claim.services.as_ref().is_some_and(|s| !s.is_empty())
            || !claim
                .platform
                .as_ref()
                .unwrap_or(&self.config.platform)
                .starts_with("linux/")
            || spec.env.contains_key("SCCACHE_SERVER_UDS")
            || spec.env.contains_key("SCCACHE_SERVER_PORT")
        {
            return None;
        }

        // Pods counts queue time against the command timeout. Allow it the
        // full probe budget and cap retries, polling and logs at the caller.
        const TIMEOUT_SECS: u32 = 2;
        let probe = self.exec_and_wait(
            pod_id,
            PROBE,
            &self.config.workspace_dir,
            TIMEOUT_SECS.into(),
            Some(epoch),
            None,
        );
        let (status, output) =
            tokio::time::timeout(Duration::from_secs(TIMEOUT_SECS.into()), probe)
                .await
                .ok()?
                .ok()?;
        if status.id == task.id
            || status.pod_id.as_deref().is_some_and(|id| id != pod_id)
            || status.state != "exited"
            || status.exit_code != Some(0)
            || status.oom_killed == Some(true)
            || !execution_has_attestation(&status)
        {
            return None;
        }
        RustCache::parse(&output)
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[cfg(target_os = "linux")]
    #[test]
    fn scratch_requires_a_distinct_mount_and_never_emits_paths() {
        use std::process::Command;
        let dir = tempfile::tempdir().unwrap();
        let tmp = dir.path().join("scratch");
        std::fs::create_dir(&tmp).unwrap();
        std::fs::write(tmp.join("private-file"), [1; 8192]).unwrap();
        let script = PROBE
            .replace("/tmp", "scratch")
            .replace("/proc/self/mountinfo", "mounts")
            .replace("/usr/local/bin/sccache", "./absent");
        let read = |mounts: &str| {
            std::fs::write(
                dir.path().join("mounts"),
                format!("1 0 8:1 / / rw - ext4 disk rw\n{mounts}"),
            )
            .unwrap();
            let output = Command::new("sh")
                .arg("-c")
                .arg(&script)
                .current_dir(dir.path())
                .env_remove("SCCACHE_SERVER_UDS")
                .env_remove("SCCACHE_SERVER_PORT")
                .output()
                .unwrap();
            assert!(output.status.success() && output.stderr.is_empty());
            let stdout = String::from_utf8(output.stdout).unwrap();
            assert!(!stdout.contains("private-file"));
            RustCache::parse(&stdout)
        };
        let disk = "2 1 8:2 / scratch rw shared:10 - ext4 scratchdisk rw\n";
        let used = read(disk).unwrap().scratch_bytes.unwrap();
        assert!(used > 0);
        // A GKE gVisor sandbox reports this label for a private emptyDir.
        let gvisor = "2 1 0:37 / scratch rw - tmpfs tmpfs rw\n";
        assert_eq!(read(gvisor).unwrap().scratch_bytes, Some(used));
        assert!(read(&gvisor.replace("0:37", "8:1")).is_none());
        assert!(read(&format!("{disk}{gvisor}")).is_none());
        assert!(read("").is_none());
        assert!(read(&disk.replace("ext4", "devtmpfs")).is_none());
        assert!(read(&disk.replace("8:2", "8:1")).is_none());
        assert!(read(&disk.repeat(2)).is_none());
        std::fs::rename(&tmp, dir.path().join("other")).unwrap();
        std::os::unix::fs::symlink("other", tmp).unwrap();
        assert!(read(disk).is_none());
    }

    #[test]
    fn accepts_only_a_single_nonempty_pair_of_bounded_counts() {
        for malformed in [
            "",
            "[]",
            "[0,0]",
            "[1]",
            "[1,0,3]",
            "[0,-1]",
            "[1.5,0]",
            "[1,null]",
            "[\"2\",1]",
            "[4294967296,0]",
            "[4294967295,1]",
            "[2,3]\n[3,1]",
            "info [2,3]",
        ] {
            assert!(RustCache::parse(malformed).is_none(), "{malformed:?}");
        }
        assert_eq!(RustCache::parse("[0,12]\n").unwrap().misses, 12);
        assert_eq!(RustCache::parse("[12,0]\n").unwrap().hits, 12);
    }
}
