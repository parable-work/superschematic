# Tasks runner

`superschematic-tasks-runner` is an optional CI runner service for
[Tasks](../../docs/src/content/docs/guides/tasks.md). It claims checks from a
forge, runs `tasks plan` and the planned tasks, restores and captures task
outputs, and reports plans and results back to the forge.

It is a standalone Rust crate and binary. The `superschematic` binary does
not link it, and nothing in the compiler depends on it. This repository
holds no forge and no pod backend: both sides are HTTP contracts the runner
calls, defined as superschematic schemas under [`schemas/`](schemas/). A
forge or a compute backend that serves those contracts is yours to run.

| Path | What it is |
| --- | --- |
| [`rust/`](rust/) | The crate `superschematic-tasks-runner`: a library and the `superschematic-tasks-runner` binary |
| [`rust/Dockerfile`](rust/Dockerfile) | A multi-stage image of the binary |
| [`schemas/services/tasks-forge-api/`](schemas/services/tasks-forge-api/) | The forge contract: runner registration, claims, leases, plans, reports, outputs and check logs |
| [`schemas/services/tasks-sandbox-api/`](schemas/services/tasks-sandbox-api/) | The compute backend contract: capabilities, templates, pods, executions, files and streaming transfers |
| [`schemas/services/tasks-runner/`](schemas/services/tasks-runner/) | The runner's own environment variables (`TASKS_RUNNER_*`) and its status document |
| [`schemas/services/tasks-common/`](schemas/services/tasks-common/) | Sidecar mount and resource types both contracts share |

## Where it sits

A Tasks service's build writes a task file, committed at
`outputs.tasks.install`, and `superschematic tasks plan` keys each task of
a commit. The core leaves who runs a task, where and when to the forge. The
`github` renderer (`outputs.tasks.ci.github`) answers that with a GitHub
Actions workflow. This runner answers it for a forge that serves
`tasks-forge-api`. The two are independent: the runner reads no workflow and
the renderer knows nothing of the runner.

The runner reads the committed task file (`--task-file`, `ci/tasks.json`
unless given) and runs the plan command itself:

```sh
<plan-bin> tasks plan <sha> --file <task-file>
```

`--plan-bin` is `superschematic` unless given. It must be a binary that
links the resolvers the task file's inputs name, and it must be present
where the plan runs: in the pod's image under `--executor sandbox`, on the
host under `--executor host`. The runner passes no `--base`.

The runner decodes the task file and the plan with the
[`superschematic-tasks`](../tasks/rust/) crate and computes output digests
with its `digest_paths`, `digest_value` and `digest_image`, so its digests
are the ones the guide's [Outputs](../../docs/src/content/docs/guides/tasks.md#outputs)
section defines.

A task command hands values over the way the GitHub workflow does:
`$TASK_OUTPUTS/<output>` for a value or image output it writes, and
`$TASK_USES/<task>/<output>` for one it reads.

## Build

The crate depends on SDK and type crates generated from `schemas/`. They are
written to `schemas/dist/`, which is not committed, so generate them first
from a checkout with `third_party/superscalar`:

```sh
make cli
./bin/superschematic build-all runtime/tasks-runner/schemas/services
cd runtime/tasks-runner/rust
cargo build --release --bin superschematic-tasks-runner
```

The crate pins Rust `1.99.0` and has a `[workspace]` of its own. CI runs
`cargo fmt --check`, `cargo clippy --all-targets -- -D warnings` and
`cargo test` after the same `build-all`, in `make rust` and in the `acme`
job of `.github/workflows/ci.yml`. The tests run the runner
against mock forge, pod and object-store servers, and the host executor
against real local git repositories.

The image builds from the repository root, after `build-all`:

```sh
docker build -f runtime/tasks-runner/rust/Dockerfile -t superschematic-tasks-runner:local .
```

It is `debian:bookworm-slim` with `git`, `tar`, `gzip`, `ca-certificates`
and `libssl3`, runs as UID and GID `65532`, and sets
`TASKS_RUNNER_OUTPUT_STORE=/var/lib/tasks-runner` and
`TASKS_RUNNER_LISTEN_ADDR=0.0.0.0:8080`. It holds no plan binary, which
`--executor sandbox` does not need on the runner: there the plan runs in
a pod.

## Run

```sh
# Pods from a sandbox backend (the default executor)
superschematic-tasks-runner \
  --forge-url https://forge.internal --forge-token "$FORGE_TOKEN" \
  --pods-url https://pods.internal --pods-token "$PODS_TOKEN" \
  --output-store-url gs://acme-ci-outputs/tasks \
  --listen-addr 0.0.0.0:8080

# Native host workspaces, for a darwin/arm64 machine with a pinned toolchain
superschematic-tasks-runner --executor host \
  --forge-url https://forge.internal \
  --platform darwin/arm64 \
  --toolchain-digest sha256:<64 hex> \
  --host-workdir /var/tmp/tasks-runner

# Drain what is claimable now, then exit
superschematic-tasks-runner --forge-url ... --pods-url ... --once
```

`superschematic-tasks-runner --help` prints every flag.

| Exit status | When |
| --- | --- |
| `0` | `--once` drained the queue, or a `SIGINT` or `SIGTERM` drain finished |
| `1` | Bootstrap failed, a claim failed permanently or in `--once` mode, or a worker panicked. Checks in flight finish first |
| `2` | A flag or an environment variable is invalid, or the configuration is incomplete |

## A check's life

**Bootstrap.** The runner creates `blobs`, `plans`, `git` and `tmp` under
`--output-store`. Under `--executor sandbox` it reads the backend's
capabilities (the first profile's ID becomes the sandbox name it reports)
and uses `--pods-template-id`, or creates a template named
`tasks-runner-<name>` from `--pods-image-ref`, reusing an existing one when
the backend answers `409`. Under `--executor host` it creates the host work
root. It then registers with the forge, sending its name, trust class,
labels, platform, cores and memory.

**Claiming.** The runner claims checks until it holds `--max-concurrency`
of them or has no free cores or memory left, sending its labels and its free
`cores` and `memoryGb` with each claim. A claim's `cores` and `memoryGb`
(1 each when absent, capped at what is free) are held until the check
finishes. It polls every `--poll-interval-ms` while idle.

The runner renews its presence every 15 seconds while polling, waiting for
claim responses and draining. A renewal times out after five seconds.
The runner logs the consecutive failure count and the next recovery.
A failed renewal leaves active checks running. Each check's lease is renewed every
15 seconds from the claim until just before its report, through pod
provisioning, readiness, staging, the command and output capture.

**The plan check.** A claimed check named `plan` stages the commit, runs the
plan command and validates its output. It translates the plan into the
forge's `SubmittedPlan`, in `order`, with each task's work hash,
`baseWorkHash` when present, key state (`inputKey`, or `preKey` for
a pending task, or neither for a non-hermetic one), input digests, image or
toolchain, platform, `uses` with each output's `keyBy`, and the runner
section's fields (below). Before reporting the plan it saves the raw JSON
under the commit's SHA in the output store. A failed write stops submission
because expanded tasks will need the saved plan.

**A task check.** Any other check stages the commit, decodes the task file,
and takes the task's `run`, `env` and `outputs` from the plan stored for the
commit when it has the task (expanded family and multi-platform members),
and from the task file when the plan or its entry is absent. A storage or
decoding error fails the check. The executable must be nonempty. Later
arguments can be empty strings. The runner restores the claim's `uses`, runs the
command with `SOURCE_DATE_EPOCH=0` and the task's `env`, streams its log to
the forge, and on a pass captures every declared output. The result is
`passed` for exit status 0, `failed` for another exit status, and `errored`
when the command did not exit (a timeout, a cancellation, a lost pod). The
timeout is the claim's `timeoutSeconds`, at least one second on both
executors and 1800 seconds when absent.

**Errors.** A transient error during a terminal plan or check report can
mean that the response was lost after the forge accepted the result. The
runner sends the same report and lease token once more after 250 ms or a
numeric `Retry-After` of at most ten seconds. It skips longer delays and
limits the second request to 20 seconds. If that fails, it logs an
unconfirmed outcome and leaves recovery to the forge lease. It never
sends a conflicting result for that attempt.

When pod creation, staging, restoring, capturing or a definitive report
validation fails for a check, the runner removes any created pod or workspace, reports
the check `errored` with `runner error: <message>` as its summary, logs a
warning, releases the check's cores and memory, and stays alive to claim
subsequent checks. A task command that exits non-zero is reported `failed`
and the runner goes on. In daemon mode, network errors and HTTP 408, 429
or 5xx responses delay the next claim poll. Backoff grows from 250 ms to
30 seconds. It respects the configured poll interval up to 30 seconds and
a numeric `Retry-After` up to five minutes. Active checks and heartbeats
continue. Bootstrap failures, permanent claim failures, any claim failure
with `--once`, and worker panics remain fatal (exit status `1`).

**Drain.** On `SIGINT` or `SIGTERM` the runner turns `/readyz` to `503`
and stops sending new claim requests. It waits for a pending claim response
because the forge may already have granted a lease. It finishes all assigned
checks, removes their pods, stops renewing presence and exits `0` on success.

## Executors

### `--executor sandbox` (the default)

Each check runs in a pod of the `tasks-sandbox-api` backend at `--pods-url`.

- **Template.** A claim whose `imageDigest` has an `--image-map` entry runs
  from a template made for that digest (named
  `tasks-runner-<name>-<12 hex>`, created once and cached). Any other claim
  runs from the default template.
- **The pod.** The runner creates it with an `Idempotency-Key` of
  `check-<id>-<nonce>`. Transport retries share a key. A new claim gets a
  fresh random nonce so it cannot reopen a terminated pod. The runner
  sends the template, `--pods-trust-class`, `--workspace-dir` as its
  working directory, and `context` and `labels` naming the repository, check
  and task. It adds `baseId` (`--pods-base-id`), `cacheMounts`
  (`--cache-mount`), the claim's `services`, and `credentialBindings`. Each
  policy reference the claim names becomes a binding with
  `deliveryMode: "proxy"` and `sourceKind: "identity_ref"`.
  The runner sends each positive claim value in `resources`. It converts
  `cores` to `vcpuMillis` (1,000 per core) and `memoryGb` to `memoryMib`
  (1,024 per GiB). Missing or nonpositive values leave that resource to
  the backend. The runner omits `resources` when neither value is positive.
  When the backend answers `400` naming unknown fields, the runner drops the
  fields it names (or every optional field, when it names none) and tries
  again with another idempotency key, up to three more times.
- **Task resource hints.** A sandbox task can read `TASK_CPU_CORES` and
  `TASK_MEMORY_MIB` to tune its concurrency and memory use. These are the
  positive claim values in the accepted pod request. They are advisory
  and do not guarantee capacity. Explicit task environment values take
  precedence. The runner skips missing values and skips both hints if a
  compatibility retry drops `resources`. These hints only apply to the
  task command. They do not affect planning, host execution or cache keys.
- **Connection failures.** A keyed pod create, command start or inline
  file write retries a transient connection failure only before the client
  sends the request. The five waits are 500 ms, 1.5 s, 3 s, 5 s and 6 s
  plus up to 20% jitter each. They share the original 120-second request
  timeout. Retries preserve the body and any key and trace headers.
  Use the final Pods URL. These operations reject redirects because the
  first server could have accepted the request. A lost reply, response
  timeout or `5xx` ends the attempt. The SDK still handles `429` and
  `Retry-After` for pod creation and command starts with three retries.
- **Readiness.** The runner waits until the pod's `state` is `running` and
  its `readiness.commands_ready` is true, for up to
  `--pod-ready-timeout-secs`, and fails on `failed`, `terminated`, `errored`
  or `lost`. If the last readiness read still returns HTTP `408`, `502`,
  `503` or `504` after the retries below, the runner can replace the pod
  once before checkout. It skips replacement for claims with service
  containers because those commands may already have started.
  The runner deletes the first pod, waits for `terminated` or HTTP `404`
  and renews the check lease. It creates a replacement with a separate
  idempotency key and confirms the lease again after readiness. Both pods
  share the original readiness deadline, worker slot and check report.
  An in-flight create can finish after that deadline so the runner can
  delete the returned pod without starting a command. A rejected lease,
  unconfirmed cleanup or another readiness failure ends the attempt.
- **Commands.** Checkout, restore, the task and output packing are separate
  shell executions in the workspace directory. Execution polls start at
  150 ms and back off to at most two seconds, bounded by the live log flush
  interval when streaming. A status change or cursor advance resets the wait.
  The runner allows five seconds beyond the command timeout to receive a
  terminal status. Retries share that deadline. The final log read has a
  separate five-second budget and cannot change a known command result.
  `get_pod`, `get_execution`,
  log reads and `delete_pod` use the same five waits on `408`, `5xx` and
  transport errors. When an event stream breaks, the runner retries
  the log read from the last complete cursor. If the backend marks an
  execution `lost`, the runner reports the check as `errored` and includes
  the execution ID in the task summary. The command may have run. The
  runner never starts it again to recover the stream.
- **Files.** A file up to `--inline-file-limit-bytes` (1 MiB unless given)
  goes through `/files` as base64. A larger one streams through
  `/transfers` with a SHA-256 check, and falls back to `/files` when the
  backend answers `404`, `405` or `501`. The sandbox token is sent only to
  transfer URLs of the backend's own origin.
- **Rate limits.** Inline reads, writes, transfer creation and transfer
  completion each have a separate cooldown shared across checks in this
  runner. After a `429` one caller tries the operation when the wait ends.
  The other callers wait for that request to finish. The runner accepts
  `Retry-After` in seconds or as an HTTP date, with the SDK's five-minute
  cap. A `429` without a usable delay pauses the operation for one second.
  Each call gets at most six retries at this layer. Inline reads and keyed
  transfer creation and completion can use five of them for transport
  errors, `408` or `5xx`. Once sent, an inline write can retry only after
  a `429`, which the backend returns before writing the file. Streaming
  content keeps its three retries and respects `Retry-After` on transient
  responses.
- **Retry diagnostics.** The runner logs `pods_rpc` on retries, waits for
  shared cooldowns of at least 100 ms and calls of at least 5 s. Each
  line includes the operation, success flag, retry count, backoff time,
  cooldown queue time and total elapsed time in milliseconds. Operations
  ending in `_send` measure the connection retries inside one HTTP send.
  The enclosing file operation includes this time. Do not add the two
  durations. SDK-managed rate-limit retries stay within the SDK.
- **Warm bases.** With `--pods-base-id` the checkout keeps an existing
  `repo` directory and checks the commit out in it, so unchanged files keep
  their mtimes.
- **Cleanup.** The pod is deleted after every check, passed or not.

The pod's image needs `sh`, `git`, `tar` and `gzip`, `bash` for a paths
output that names a glob, and the plan binary for a plan check.

### `--executor host`

Each check runs directly on the runner's machine, for native platforms
such as `darwin/arm64` whose tasks name a `toolchain` digest rather than an
image. `--pods-url` is not needed.

- **What it refuses.** Before staging anything, the runner reports the check
  `errored` when the claim names an image, sidecar `services`, credential
  bindings, a `platform` other than `--platform`, or a `toolchain` other
  than `--toolchain-digest` (or any toolchain when no digest is
  configured), logs a warning, releases the check's resources, and keeps
  claiming subsequent checks.
- **Workspace.** Each check gets its own directory under `--host-workdir`
  (`<output-store>/work` unless given) holding `repo`, `.task-outputs`,
  `.task-uses` and `tmp`, removed when the check ends.
- **Environment.** The command starts with the runner's environment cleared,
  then the variables of a fixed allow list (`PATH`, `HOME`, locale, Xcode,
  Rust, Go, proxy and certificate variables among them; see
  `DEFAULT_HOST_ENV_ALLOWLIST` in [`host_exec.rs`](rust/src/host_exec.rs))
  and those `--host-env-allow` names, then `TMPDIR`, `SOURCE_DATE_EPOCH=0`,
  `TASK_OUTPUTS`, `TASK_USES` and git's `safe.directory`, then the task's
  `env`. `TASKS_RUNNER_*` tokens are not passed.
- **Processes.** The command runs as its argument list, with no shell, in
  `repo`, in a process group of its own. On timeout the group gets
  `SIGTERM` and, 2 seconds later, `SIGKILL`. Standard output and standard
  error are read through one pipe, so the log keeps their order, and the
  last 256 KiB are kept for the summary.
- **Outputs.** A paths output's files are found in Rust with the same rules
  as `digest_paths` and archived with `tar --null -T` and
  `COPYFILE_DISABLE=1`.

The host needs `git`, `tar` and the plan binary on the `PATH` the command
gets.

## Getting the commit into the workspace

`--git-mode bundle` (the default) fetches on the runner's machine. The
runner keeps a bare mirror per repository at
`<output-store>/git/<repository>.git` and fetches the claim's `sha` from
`gitCloneUrl`, falling back to all branches and tags when the server will
not serve a commit by its SHA. The forge token goes on those fetches as an
`Authorization: Bearer` header and is redacted from errors. Under
`--executor sandbox` the runner writes a git bundle of the commit (and the
base, below), uploads it, and checks the commit out in the pod with no
network access from the pod. Under `--executor host` it fetches from the
mirror into the check's workspace. Mirror operations are serialized per
repository.

After Pods accepts a sandbox, the runner prepares the bundle while it
waits for readiness. It waits for both steps before upload. The runner
can tell Git it already has the claim's pinned base commit. This can
reduce fetch traffic when no local branch points to that commit. The
bundle still contains the full history for offline checkout. Concurrent
checks for the same bundle share one build.

In bundle mode, Git can check out large worktrees in parallel. The runner
sets one checkout worker per whole CPU in the request that Pods accepted,
up to four workers. Without a CPU allocation the runner requests one worker.
This setting applies only to the checkout command. It leaves the task's
Git configuration unchanged.

Each pod gets its own transfer for a large `.repo.bundle` (mode `0600`).
The runner sends the bytes once and waits for Pods to confirm the upload.
Other checks can ask Pods to copy that original transfer by sending its ID
in `X-Reuse-Transfer` on the completion request. Pods authorizes
each copy. A missing source (HTTP 404) triggers a normal upload with a
separate completion key. Other errors stop the check.

Each Pods client remembers up to 64 original transfer IDs in memory.
A copy requires the same pipeline run ID, repository, commit, bundle
SHA-256 and byte count. The runner uses normal uploads for checks without
a run ID, inline writes and unrelated files.

`--git-mode clone` has the pod clone `gitCloneUrl` itself, with no
credentials, so the pod needs network access to a URL it can read.

Either way the checkout ends by checking that `HEAD` is the claim's `sha`.
When the claim names `baseSha` or `baseRef`, the base commit is put at
`refs/remotes/origin/<baseRef>` (`main` when only `baseSha` is given), so a
task can run `git diff origin/<baseRef>...HEAD` without the network.

## Outputs and the output store

On a pass the runner captures each output the task declares:

| Output | Captured from | Reported `value` | Reported `contentDigest` |
| --- | --- | --- | --- |
| paths | the matching files under `repo`, as a `.tar.gz`. A pattern that matches nothing is skipped; none matching fails the check | `blob:<sha256 of the archive>` | `digest_paths` over the unpacked files |
| value | the file `$TASK_OUTPUTS/<output>`, trailing newlines trimmed | the value | `digest_value` |
| image | the file `$TASK_OUTPUTS/<output>` | the canonical `sha256:` digest | the same digest |

The sandbox runner can pack consecutive `paths` outputs with one
shell command. It runs one tar process at a time, in declaration order.
It starts a new command before a batch would exceed 12 outputs or
16 KiB of shell text. A larger command for one output runs alone if
it fits the sandbox limit of 16,384 characters. Otherwise the runner
reports the output name and fails the check. A value or image ends the
batch. Each batch shares one execution timeout. A packing error stops
the check. Each output keeps its own archive, digest and upload.
The runner treats the sizes in the command log as hints. If the number
of hints differs from the number of archives, the runner discards all
the hints for that batch. An output can include a symlink. A path that
traverses a symlink fails the check.

A paths archive is stored in the output store as `blobs/<sha256>.tar.gz`.
A plan is stored as `plans/<sha>.json`. Before a task's command, each
`blob:` value in the claim's `uses` is fetched (each distinct blob once, up
to 8 at a time) and unpacked into `repo`. Any other value is written to
`$TASK_USES/<task>/<output>` with a trailing newline.

When sandbox checks in one runner pool need the same archive at the same
time, the runner downloads and verifies it once per repository and SHA-256.
Each check still uploads the archive to its own Pod and extracts archives
in claim order. The last uploader releases the temporary file. A later
check fetches the archive again. The host executor continues to use private
workspace files.

A missing archive or failed digest check fails the checks waiting for that
download. If the downloader is cancelled, a waiter can start a fresh
download. The runner never retries a command as part of this recovery.

To measure this path after building the schemas, run the following from
`runtime/tasks-runner/rust`. The loopback benchmark uses twelve checks,
one 128 KiB archive and two object-store slots with a 40 ms delay per read.
It reports the number of HTTP reads, bytes downloaded and total runner time.

```sh
cargo test --locked --test restore_base_credentials benchmark_sandbox_restore_fanout -- --ignored --nocapture
```

| `--output-store-url` | Store |
| --- | --- |
| none | the local directory `--output-store` |
| `file://<path>` | a local directory |
| `http://` or `https://` | `PUT` and `GET` under the URL, with `--output-store-token` as a Bearer token when given |
| `gs://<bucket>[/<prefix>]` | `https://storage.googleapis.com/<bucket>[/<prefix>]`, with `--output-store-token` when given, and otherwise an OAuth token from the GCE metadata server (`--gcs-metadata-url` overrides its URL), cached until 60 seconds before it expires |

Blobs are streamed to and from the store and checked against their
SHA-256 both ways. The mirrors and temporary files stay under
`--output-store` whatever the URL says.

A task check reads its upstream blobs, and an expanded member's command,
from the store. Runners that share a forge need a shared store
(`http(s)://` or `gs://`) unless one runner does all the work.

## The runner section

The runner reads one section of the task file and plan, `runner` unless
`--section` names another, and sends its fields with each planned task. The
core refuses a section no extension and no `[tasks.sections.<name>]` of the
naming file registers, so register one
([Sections](../../docs/src/content/docs/guides/tasks.md#sections-what-a-forge-owns))
before using it. Values merge in this order, a later one replacing an
earlier field: the file's section, the plan's, the task's in the file, the
task's in the plan (which carries a family member's merged sections).

| Field | Default | Meaning to the forge |
| --- | --- | --- |
| `runsOn` | `[--trust-class]` | the runner trust classes the task may run on; a string or a list |
| `labels` | `[]` | the labels the task needs |
| `cores` | `1` | cores the task claims |
| `memoryGb` | `1` | memory the task claims |
| `timeoutSeconds` | `1800` | the task's timeout |
| `tier` | `ci` | the task's tier |
| `services` | none | sidecar containers: `name`, `image`, and optional `command`, `env`, `ports`, `tmpfsMount`, `rootlessBuilder`, `privileged`, `runAsUser`, `runAsGroup`, `ephemeralMounts` (`mountPath`, `sizeLimitGib`) and `resources` |

Sidecars come from this section. The task's own `services` work field is
not sent to the forge.

## Logs and summaries

While a task's command runs, the runner appends its output to the check's
log with `POST /api/checks/{id}/log`: every second, and under
`--executor host` also when 16 KiB are waiting, in chunks of at most
64 KiB, with a byte offset so a retry does not duplicate text, and a last
`final: true` append before the report. A forge that answers `404`, `405`
or `501` gets no further appends, and an append that fails otherwise logs a
warning and does not fail the check. The plan command's output is not
streamed.

Both executors keep the last 256 KiB for a summary. The sandbox runner
buffers each poll until the response completes so a broken stream can be
retried from the last cursor. Larger pages use an anonymous temporary file
and are sent in chunks. An individual event line over 4 MiB is replaced
with an omission notice. If the forge stops accepting data and the pending
buffer fills, live forwarding stops to avoid a gap in offsets.

The report's summary is `state=<state> exit_code=<code>` followed by
`attestation=present|none` under `--executor sandbox` (whether the
execution carries a `jwt` or `pqc_jwt` attestation) or `executor=host`.

For a passed sandbox task, the runner can add scheduling hints after the
attestation field on the first line. The terminal response for the task
command supplies the following hints. The checkout, other commands and
task log text never supply these values.

- `rate_per_second` and `currency` give the execution's positive billing
  rate as a plain decimal and a three-letter uppercase currency code.
  The runner omits both fields if either value is missing or invalid.
  The rate alone does not give the total charge for the check.
- `memory_peak_bytes` gives the workload's peak memory use over the
  lifetime of its cgroup. It can include work before the task command.
- `cpu_usage_usec` and `elapsed_usec` give CPU time and wall time in
  microseconds for the task command. Both must be available.

The runner reads the memory and time values as positive integers from
the execution's attestation fields. Older backends can omit them.

The optional `compiler_cache_hits` and `compiler_cache_misses` fields give
Rust cache counts from a separate command in the same pod. The runner
recognizes a `rust-crate` input or a planned `Cargo.toml` unit. It probes
only a passed, attested Linux task with a known runtime epoch. It skips
pods with a base snapshot or services, custom sccache server endpoints
and tasks with a memory kill.

The probe uses `/usr/local/bin/sccache --show-stats --stats-format=json`
and `/usr/bin/jq` for the counts. It omits both fields when there is no
cache activity. The same probe can report `scratch_bytes` even without
cache activity. The value is the allocated space in the pod's private
`/tmp` at completion. It cannot establish peak use or the backing medium.
For example, gVisor can report a disk-backed Kubernetes `emptyDir` as
`tmpfs`. The probe accepts that label on a distinct mount. It skips
symlinks, ambiguous mounts and mounts on the root device.
The directory walk has a half-second limit. A zero means the walk found
no allocated blocks. A failed walk omits the field and leaves cache
counts available.

The probe starts after output collection. Its two-second deadline covers
queue time, command execution, retries and log collection. A failed or
unattested probe contributes no hints and leaves the result unchanged.
Only the task command supplies the check log.

Treat both measurements as advisory. The task can influence the daemon
and the files in its pod. An execution attestation does not certify the
measurements. Never use them to grant access or decide whether to reuse
a test result.

When a sandbox reports `oomKilled`, the runner puts `oom_killed=true`
immediately after the attestation field. A lost or timed-out execution
includes its ID and `outcome=unknown replay_suppressed=true`. A timeout
also includes `timeout_seconds`, the budget the runner sent for that
command. These diagnostics survive a failed final log read. The runner
does not infer a memory kill from exit code 137 or from text the task
prints.

The log tail includes 20 lines on a pass, and on a failure 60 lines within
8 KiB, starting `... (truncated; full log: <N> bytes)` when cut.

## Test reports

A task or task family may declare `testReports` (with `format: "junit"`,
workspace-relative `paths` or globs, and optional `minTests`, `minPassed`, and
`forbidSkipPatterns` regex assertions). After a task finishes under either
`--executor sandbox` or `--executor host`, the runner ingests the matching
JUnit XML files, appends a structured summary line
(`test_reports: total=... passed=... failed=... errors=... skipped=... duration_ms=... files=...`)
to the check summary, and marks a zero-exit check `failed` (with each
`test_report_violation:` line and no outputs uploaded) if any declared report
is missing, unreadable, or violates an assertion.

## Health and status

With `--listen-addr` the runner serves:

| Route | Answer |
| --- | --- |
| `GET /healthz` | `200` `{"status":"ok"}` |
| `GET /readyz` | `200` once registered and not draining; `503` before registration and while draining |
| `GET /status` | `RunnerServiceStatus`: runner ID, name, trust class, platform, executor, git mode, sandbox profile, template ID, `healthy`, `draining`, `inFlightChecks`, `processedChecks` |

## OpenTelemetry

The runner can export vendor-neutral OpenTelemetry traces and metrics over
OTLP/HTTP JSON (`/v1/traces` and `/v1/metrics`). Export is off by default and
makes no network requests when `OTEL_EXPORTER_OTLP_ENDPOINT` is unset. When
enabled, export runs in a bounded background task, flushes on shutdown, and
logs a warning on failure without failing any check.

### Telemetry environment variables

| Variable | Default | Meaning |
| --- | --- | --- |
| `OTEL_EXPORTER_OTLP_ENDPOINT` | unset (off) | Base OTLP/HTTP URL; `/v1/traces` and `/v1/metrics` are appended when absent |
| `OTEL_EXPORTER_OTLP_HEADERS` | none | Comma-separated `key=value` headers sent on OTLP requests (percent-decoded) |
| `OTEL_SERVICE_NAME` | `superschematic-tasks-runner` | `service.name` resource attribute |
| `OTEL_RESOURCE_ATTRIBUTES` | none | Comma-separated `key=value` resource attributes (percent-decoded) |
| `OTEL_EXPORTER_OTLP_METRICS_TEMPORALITY_PREFERENCE` | `delta` | `delta` or `cumulative` aggregation temporality for exported metrics |
| `TASKS_RUNNER_TASK_OTEL_ENDPOINT` | none | Optional OTLP endpoint injected into task executions as `OTEL_EXPORTER_OTLP_ENDPOINT` alongside `TRACEPARENT` |

### Spans and context propagation

When a claimed check carries a valid W3C `traceparent` (`CheckClaim.traceparent`),
the runner parents its root span to that context; otherwise it starts a fresh
trace root.

| Span | Parent | Key attributes |
| --- | --- | --- |
| `ci.plan` | `CheckClaim.traceparent` (when valid) | `ci.task.name`, `ci.task.tier`, `ci.check.id`, `ci.change.id`, `ci.sha`, `ci.runner.name`, `ci.runner.pool`, `ci.executor`, `ci.check.outcome`, `ci.check.reused` |
| `ci.check` | `CheckClaim.traceparent` (when valid) | Same as `ci.plan`, plus `ci.test.total`, `ci.test.passed`, `ci.test.failed`, `ci.test.errors`, `ci.test.skipped`, `ci.test.duration_ms` and `ci.test.assertion_passed` when the task declares `testReports` |
| `ci.pod.provision` | `ci.plan` / `ci.check` | Propagates `traceparent` HTTP header on `POST /api/v1/pods` |
| `ci.bundle.prepare` | `ci.plan` / `ci.check` | `ci.cache.hit` |
| `ci.bundle.fetch` | `ci.plan` / `ci.check` | `ci.cache.hit`, `ci.transfer.bytes`, `ci.bundle.reused` |
| `ci.outputs.restore` | `ci.check` | `ci.artifact.count`, `ci.transfer.bytes` |
| `ci.task.execute` | `ci.plan` / `ci.check` | Propagates `traceparent` HTTP header on `POST /api/v1/pods/{id}/executions` and injects `TRACEPARENT` (plus `OTEL_EXPORTER_OTLP_ENDPOINT` when `TASKS_RUNNER_TASK_OTEL_ENDPOINT` is set) into task processes under both `sandbox` and `host` executors |
| `ci.outputs.upload` | `ci.check` | `ci.artifact.count`, `ci.transfer.bytes` |
| `ci.check.report` | `ci.plan` / `ci.check` | Check or plan report RPC |

In sandbox bundle mode, `bundle.prepare` measures the local cache lookup,
any wait for a build, Git work, and hashing. It can overlap
`pod.provision`. The `bundle.fetch` phase now measures upload separately.
Each bundle log records the check ID, local cache hit (`hit`), bundle size
(`bytes`), preparation and upload times in seconds, and upload status.
Successful transfers also report whether Pods copied the bundle (`reused`)
and how many payload bytes the runner sent (`controller_bytes`). This count
excludes retries, failed transfers, encoding overhead and traffic from
object storage to the pod.

### Metrics

Metric labels stay low-cardinality and never carry per-check IDs, change IDs,
commit SHAs, task names, file paths, repository names, or individual runner names.

| Metric | Kind | Unit | Attributes |
| --- | --- | --- | --- |
| `ci.check.duration` | histogram | `s` | `ci.task.tier`, `ci.runner.pool`, `ci.executor`, `ci.check.outcome`, `ci.check.reused` |
| `ci.plan.duration` | histogram | `s` | `ci.runner.pool`, `ci.check.outcome` |
| `ci.phase.duration` | histogram | `s` | `ci.phase`, `ci.runner.pool`, `ci.cache.hit` |
| `ci.transfer.bytes` | counter | `By` | `ci.transfer.kind`, `ci.cache.hit` |
| `ci.checks.total` | counter | `1` | `ci.task.tier`, `ci.runner.pool`, `ci.check.outcome`, `ci.check.reused` |
| `superschematic.ci.test.cases` | counter | `{test}` | `outcome` (`passed`, `failed`, `error`, `skipped`), `format` (`junit`) |
| `superschematic.ci.test.duration` | histogram | `ms` | `format` (`junit`) |

`superschematic.ci.test.cases`, `superschematic.ci.test.duration`, and the
`ci.test.*` span attributes are recorded whenever a task declares `testReports`
and its report is evaluated, whether assertions pass or fail.

## Configuration

Every option but `--label` and `--once` also reads a `TASKS_RUNNER_*`
environment variable, and a flag overrides it. The list options
(`--cache-mount`, `--image-map`, `--host-env-allow`) add to the
comma-separated list in the environment. Environment values are checked
against the bounds and patterns of
[`config.schema.ts`](schemas/services/tasks-runner/src/config.schema.ts);
flags are checked as the table says. Tokens are redacted from the
configuration's `Debug` output.

| Flag | Environment | Default | Meaning |
| --- | --- | --- | --- |
| `--executor` | `TASKS_RUNNER_EXECUTOR` | `sandbox` | `sandbox` or `host` |
| `--forge-url` | `TASKS_RUNNER_FORGE_URL` | required | the forge's base URL |
| `--forge-token` | `TASKS_RUNNER_FORGE_TOKEN` | none | Bearer token for the forge and for host git fetches |
| `--pods-url` | `TASKS_RUNNER_PODS_URL` | required for `sandbox` | the compute backend's base URL |
| `--pods-token` | `TASKS_RUNNER_PODS_TOKEN` | none | Bearer token for the backend |
| `--pods-template-id` | `TASKS_RUNNER_PODS_TEMPLATE_ID` | created | an existing template |
| `--pods-base-id` | `TASKS_RUNNER_PODS_BASE_ID` | none | a warm copy-on-write base for every pod |
| `--pods-image-ref` | `TASKS_RUNNER_PODS_IMAGE_REF` | `local:shell` | the image of a created default template |
| `--pods-trust-class` | `TASKS_RUNNER_PODS_TRUST_CLASS` | `untrusted` | the pods' `trustClass` |
| `--cache-mount` | `TASKS_RUNNER_CACHE_MOUNTS` | none | `<name>=<source>:<mountPath>[:ro\|rw]`, read-only unless `:rw`; repeatable |
| `--image-map` | `TASKS_RUNNER_IMAGE_MAP` | none | `<digest>=<imageRef>`; repeatable |
| `--workspace-dir` | `TASKS_RUNNER_WORKSPACE_DIR` | `/workspace` | the pod's working directory |
| `--pod-ready-timeout-secs` | `TASKS_RUNNER_POD_READY_TIMEOUT_SECS` | `240` | how long to wait for a pod |
| `--inline-file-limit-bytes` | `TASKS_RUNNER_INLINE_FILE_LIMIT_BYTES` | `1048576` | the largest file sent through `/files` |
| `--toolchain-digest` | `TASKS_RUNNER_TOOLCHAIN_DIGEST` | none | the host's toolchain, `sha256:<64 hex>` |
| `--host-workdir` | `TASKS_RUNNER_HOST_WORKDIR` | `<output-store>/work` | the root of host workspaces |
| `--host-env-allow` | `TASKS_RUNNER_HOST_ENV_ALLOW` | none | another variable passed to host commands; repeatable |
| `--name` | `TASKS_RUNNER_NAME` | `tasks-runner-1` | the runner's name |
| `--trust-class` | `TASKS_RUNNER_TRUST_CLASS` | `untrusted-ci` | the trust class registered with the forge |
| `--platform` | `TASKS_RUNNER_PLATFORM` | this machine's, as `linux/amd64` or `darwin/arm64` | the platform registered with the forge |
| `--label` | none | none | a label registered and claimed with; repeatable |
| `--section` | `TASKS_RUNNER_SECTION` | `runner` | the task-file section read for runner metadata |
| `--task-file` | `TASKS_RUNNER_TASK_FILE` | `ci/tasks.json` | the task file, from the repository root |
| `--plan-bin` | `TASKS_RUNNER_PLAN_BIN` | `superschematic` | the plan command's binary |
| `--plan-image-digest` | `TASKS_RUNNER_PLAN_IMAGE_DIGEST` | none | the image digest reported for plan checks, and the digest of a created default template |
| `--output-store` | `TASKS_RUNNER_OUTPUT_STORE` | `<temp>/superschematic-tasks-runner` | the local directory for mirrors, temporary files and the local store |
| `--output-store-url` | `TASKS_RUNNER_OUTPUT_STORE_URL` | none | `file://`, `http(s)://` or `gs://` |
| `--output-store-token` | `TASKS_RUNNER_OUTPUT_STORE_TOKEN` | none | Bearer token for the store |
| `--gcs-metadata-url` | `TASKS_RUNNER_GCS_METADATA_URL` | the GCE metadata server | where `gs://` stores get a token |
| `--listen-addr` | `TASKS_RUNNER_LISTEN_ADDR` | none | address for the health routes |
| `--cores` | `TASKS_RUNNER_CORES` | `4` | cores advertised and shared among checks |
| `--memory-gb` | `TASKS_RUNNER_MEMORY_GB` | `8` | memory advertised and shared among checks |
| `--max-concurrency` | `TASKS_RUNNER_MAX_CONCURRENCY` | `4` | checks run at once |
| `--poll-interval-ms` | `TASKS_RUNNER_POLL_INTERVAL_MS` | `500` | the idle claim interval |
| `--git-mode` | `TASKS_RUNNER_GIT_MODE` | `bundle` | `bundle` or `clone` |
| `--once` | none | off | exit `0` when a claim returns nothing and no check is in flight |

`--cores`, `--memory-gb`, `--max-concurrency`, `--inline-file-limit-bytes`
and `--pod-ready-timeout-secs` must be at least 1, and `--toolchain-digest`
must be a canonical `sha256:` digest.

## The contracts

Both clients are SDKs generated from `schemas/`, so they call routes under
`/api/` and read the response envelope superschematic's generated servers
write. The runner calls these routes of the forge:

| Route | When |
| --- | --- |
| `POST /api/runners/register` | at bootstrap |
| `POST /api/runners/{id}/heartbeat` | every 15 seconds |
| `POST /api/runners/claim` | to claim a check; `null` when none |
| `POST /api/checks/{id}/heartbeat` | every 15 seconds while a check runs |
| `POST /api/checks/{id}/plan` | to report a plan check |
| `POST /api/checks/{id}/report` | to report a task check, or any check that errored |
| `POST /api/checks/{id}/log` | to append to a running check's log |

`tasks-forge-api` also declares `GET /api/runners`,
`POST /api/runners/{id}/retire`, `GET /api/checks/{id}/outputs` and
`GET /api/checks/{id}/log` for a forge's other clients; the runner does not
call them. The sandbox contract's routes are under `/api/v1/` and are listed
in [`operations.schema.ts`](schemas/services/tasks-sandbox-api/src/operations.schema.ts).
