---
title: Agent virtual filesystem
description: Project any caller-scoped MCP tool catalog into a read-only virtual filesystem and bash workspace so models explore operations, guides, and lazy data snapshots with a single tool.
sidebar:
  order: 5.698
---

As an API grows to dozens or hundreds of `@mcp` operations, binding every tool
schema directly into a model's prompt inflates step-0 tokens and slows down
long-tail tool discovery. `@superschematic/http-runtime/vfs` offers an
alternative surface over the exact same caller-scoped `McpToolSet`: one static
`bash` tool running inside an in-memory POSIX shell (`just-bash/browser`) where
operations, domain guides, and lazy read-only data snapshots appear as ordinary
files.

Every read in `/data` and every invocation of the virtual `api` command routes
through `McpToolSet.call(...)`, so RBAC permissions, row-level `@audience`,
`Grant` reach, validation, `@autonomy` gates, and HTTP `428` confirmations stay
authoritative and unchanged.

## Install the optional peer

`@superschematic/http-runtime/vfs` uses `just-bash` (its pure-TypeScript
`just-bash/browser` entry) as an optional peer dependency so servers that do
not import `./vfs` pay no bundle cost:

```bash
bun add just-bash
```

Because it runs in memory with no child processes or host filesystem access, it
works in Bun, Node.js, and Cloudflare Workers (with `nodejs_compat`).

## Quickstart

Pass any caller-scoped `McpToolSet` (from `deps.agents.userMcpTools(...)` or a
generated router's `mcpBridge(router)`) into `createVfsSession`:

```ts
import { createVfsSession } from '@superschematic/http-runtime/vfs';

const toolSet = await deps.agents.userMcpTools(principal, { readOnly: true });
if (!toolSet) throw new Error('MCP bridge is not attached');

const vfs = await createVfsSession({
  toolSet,
  // Auto-projects caller-authorized zero-required-arg read-only list_* and get_*
  // operations into lazy /data/*.jsonl and /data/*.json files.
  data: 'auto',
  // Optional modular guides mounted under /skills/<slug>.md.
  // toolSet.instructions (from outputs.api.mcpInstructions) is also mounted at
  // /skills/instructions.md automatically.
  skills: [
    {
      slug: 'orders',
      summary: 'Order lifecycle, status filters, and refund conventions',
      content: '# Orders Guide\n\nAll monetary fields are integer minor units.\n',
    },
  ],
});

// Hand vfs.bashTool and vfs.systemPrompt() to any ModelProvider.
const completion = await model.complete({
  messages: [
    { role: 'system', content: vfs.systemPrompt({ intro: 'You are an operations assistant.' }) },
    { role: 'user', content: 'Summarize open orders by customer.' },
  ],
  tools: [vfs.bashTool],
});
```

When the model invokes `bash`, execute `await vfs.exec(command)` and return the
result (`{ exitCode, stdout, stderr, truncated, durationMs }`) as the tool
message.

## Workspace layout

Every `VfsSession` mounts four top-level areas:

| Path | Mode | Contents |
| --- | --- | --- |
| `/README.md` | read-only | Workspace summary, authorized operation count, CLI cheatsheet, and `/data` index. |
| `/skills/` | read-only | `INDEX.md`, optional `instructions.md` (populated from `toolSet.instructions`), and any caller-supplied skill documents. |
| `/ops/` | read-only | Auto-generated catalog of the caller's authorized operations: `INDEX.tsv`, `<area>/INDEX.md`, and `<area>/<handle>.md`. |
| `/data/` | read-only, lazy | Optional live JSON and JSONL snapshots backed by `toolSet.call(...)`, fetched on first read and cached per session. |
| `/tmp/` | read-write | Per-session in-memory scratchpad for intermediate scripts or filtered outputs. |

### `/ops/` projection and response shapes

`projectMcpOps` projects only the tools returned by `toolSet.list()` for the
current caller:

- `/ops/INDEX.tsv` lists `handle`, `area`, `mode` (`read` | `ask` | `write`),
  `params` (compact parameter signature with `*` marking required parameters),
  `title`, and `summary`. A single `grep -i order /ops/INDEX.tsv` reveals both
  the handle and its required flags (`id*`, `start*,end*`).
- `/ops/<area>/<handle>.md` renders a compact man-page that strips boilerplate
  UUID descriptions, flattens `FilterBy` operator unions, and includes a
  `**Returns:**` response shape summary whenever `tool.outputSchema` or the
  API's OpenAPI document (`toolSet.openAPI`, attached automatically by a
  generated TypeScript router's `mcpBridge`) is available.

Operations are grouped by `_meta['superschematic/namespace']` or the router's
operation namespace (`orders.listOrders` -> `/ops/orders/`), falling back to
the handle's noun stem. Pass `areaOf` to customize grouping.

### `/data/` modes and custom bindings

`createVfsSession` supports two modes:

- **`mode: 'full'` (default):** mounts `/data/` alongside `/ops/` and `/skills/`.
  - `data: 'auto'` inspects caller-visible read-only tools
    (`annotations.readOnlyHint === true`) with zero required parameters,
    mounting `list_<name>` as lazy paginated `/data/<name>.jsonl` (clamping page
    sizes to each parameter's schema `maximum`) and `get_<name>` as lazy
    `/data/<name>.json`.
  - Pass `data: { auto: true, bindings: [...] }` to add custom snapshots,
    static context files, custom loaders, or dynamic regex-matched partitions
    such as `/data/events/YYYY-MM.jsonl`:

```ts
const vfs = await createVfsSession({
  toolSet,
  data: {
    auto: true,
    bindings: [
      {
        kind: 'pattern',
        pattern: /^\/events\/(\d{4}-\d{2})\.jsonl$/u,
        advertisedPath: '/data/events/YYYY-MM.jsonl',
        tool: 'list_events',
        format: 'jsonl',
        pagination: 'page',
        limitParam: 'pageSize',
        resolveArgs: match => ({
          start: `${match[1]}-01`,
          end: `${match[1]}-28`,
        }),
      },
    ],
  },
});
```

- **`mode: 'thin'` (or `data: false`):** omits `/data/` completely so the model
  works purely through `/skills/`, `/ops/`, and the `api` command.

Zero backing requests run at session creation time. Each `/data/` file executes
its backing `toolSet.call(...)` on first read and memoizes the output for the
rest of the session.

## The virtual `api` command

Inside the virtual shell, models invoke any authorized operation through `api`
(configurable via `commandName`):

```bash
api list order                                    # filter /ops/INDEX.tsv
api help get_order                                # print /ops/orders/get_order.md
api get_order --id ord_123 | jq .                 # POSIX flags (kebab-case or camelCase)
api list_events '{"start":"2026-04-01","end":"2026-04-30"}' | jq '.items | length'
echo '{"id":"ord_123"}' | api get_order           # JSON on stdin
```

- Boolean flags accept `--flag` (`true`) and `--no-flag` (`false`).
- Array flags accept comma-separated values (`--tags alpha,beta`) or JSON arrays.
- On CLI parse errors or HTTP `400`/`422` validation failures, `stderr` prints
  `Valid params (*=required): ...` directly so the model can correct flags
  without an extra `api help` round trip.
- On HTTP `428` (`confirmation_required` or `approval_required`), `api` exits
  with **exit code 2** and prints the structured RFC 9457 problem JSON
  (including `confirmationToken`) on `stdout` so the agent can ask the user for
  explicit confirmation before re-calling with `--confirmation-token <token>`.

## A checklist, live budget, and prompt style

`checklist: true` adds `/tmp/todo.json` and a `todo` command the model keeps
its plan in, with the hidden `_Stop` and `_PostCompact` lifecycle hooks
that remind it of open items (#941). `memory: { store, scope }` mounts an
agent's [durable memory](/superschematic/guides/agent-runs/#durable-memory)
read-only at `/memory/`: `INDEX.tsv`, `core.md`, and each cold entry as
`/memory/<slug>.md`, read when first opened (#942).

Pass `context: { budget: () => ({ elapsedSeconds, maxSeconds, remainingSeconds, turnsUsed, maxTurns, pacing }) }`
(or a static snapshot object) to mount `/context/budget.json` read-only. When
`budget` is a function, every read (`cat /context/budget.json`) evaluates the
provider fresh so the agent can check real elapsed time and remaining budget
before planning parallel work.

For frontier models that need environment facts without prescriptive
turn-batching rules, pass `promptStyle: 'minimal'` on `createVfsSession` or
`vfs.systemPrompt({ promptStyle: 'minimal' })`. Minimal mode emits
`[ENVIRONMENT_NOTES]` (the `just-bash` `jq` caveat, `api` shaping flags,
HTTP `428` confirmation handling, and grounding) instead of
`[FAST_EXECUTION_RULES]`.

## Security boundaries and limits

- **Fail-closed authorization:** Every `/data` binding checks whether its
  backing tool is present in the caller's `toolSet.list()` before mounting.
  Unauthorized files never appear in `ls /data`, `cat` fails with `ENOENT`, and
  `api <handle>` refuses with exit code 1.
- **Read-only mounts:** Writes to `/`, `/skills`, `/ops`, and `/data` fail with
  `EROFS`; only `/tmp` is writable during the session.
- **Resource bounds:** `just-bash` enforces `executionLimits` (command count,
  loop iterations, call depth, execution time, and input bytes), and `exec()`
  truncates oversized stdout/stderr cleanly (`maxOutputChars`, default `24_000`)
  so large payloads cannot exhaust a model's context window. Truncation keeps
  the head and the tail by default (`truncationMode: 'middle'`, or `'prefix'`),
  and the full output goes to a spill file, `/tmp/_out/<seq>.txt`, in a ring of
  `maxSpillFiles` (8 unless set, `0` turns it off) of at most `maxSpillBytes`
  each (2 MiB unless set), so the model can `grep` what was cut (#940).
- **Telemetry:** Call `vfs.metrics()` after a turn to inspect every `bashCalls`,
  `apiCalls`, and `dataReads` record (command, exit code, duration, bytes, and
  row counts).

See [MCP tools](/superschematic/reference/mcp-tools/) and
[Agent runs](/superschematic/guides/agent-runs/) for how schemas declare `@mcp`
operations, `outputs.api.mcpInstructions`, permissions, and confirmation
policies.
