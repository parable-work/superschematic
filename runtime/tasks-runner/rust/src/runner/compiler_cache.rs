//! Best-effort measurements from the check's private compiler daemon.
//! A task can influence the daemon. These counters are placement hints only.

use super::{
    execution_has_attestation, CheckClaim, Duration, ExecutionView, ResolvedTaskSpec, WorkerContext,
};

// Run the installed tools in a separate execution, outside the repository.
// Keep cache locations and all other daemon output out of the event stream.
// sccache 0.21 emits empty per-language counts when no daemon is running.
const PROBE: &str = r#"
[ -z "${SCCACHE_SERVER_UDS-}${SCCACHE_SERVER_PORT-}" ] || exit 1
stats=$(/usr/local/bin/sccache --show-stats --stats-format=json 2>/dev/null) || exit 1
printf '%s\n' "$stats" | /usr/bin/jq -ce 'def rust: .counts | select(type=="object") | if has("Rust") then .Rust else 0 end | select(type=="number"); .stats | [(.cache_hits | rust), (.cache_misses | rust)]' 2>/dev/null
"#;

pub(super) struct RustCache {
    pub hits: u32,
    pub misses: u32,
}

impl RustCache {
    fn parse(output: &str) -> Option<Self> {
        let [hits, misses] = serde_json::from_str::<[u32; 2]>(output).ok()?;
        (hits.checked_add(misses)? > 0).then_some(Self { hits, misses })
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
