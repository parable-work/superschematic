# k8s-remote-launcher

Reference zero-backchannel Kubernetes `RemoteAgentLauncher` provider (#930).

Enforces the full zero-backchannel remote-body launch contract:
- Fail-closed protocol negotiation (`protocolVersion === 1`).
- Digest-pinned container images (`<repo>@sha256:<64-hex>`); mutable tags are refused.
- Immutable per-attempt Kubernetes `Secret` (`immutable: true`) mounted via `envFrom.secretRef` (secrets never appear in Job args, env literals, or logs).
- `automountServiceAccountToken: false` on every launched Pod template.
- Hard substrate TTL backstop (`activeDeadlineSeconds = maxLifetimeSeconds`).
- Label-based single-instance convergence (`superschematic.dev/agent-id`) with automatic cleanup of losing attempt Secrets under concurrent launches.

Ships with an offline in-memory `KubeClient` and manifest builder so unit and integration tests run without a live Kubernetes cluster.
