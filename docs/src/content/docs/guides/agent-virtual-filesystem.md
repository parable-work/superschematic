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
result (`{ exitCode, stdout, stderr, truncated, durationMs, untrusted }`) as the
tool message. `untrusted` is `true` when anything the command ran read
untrusted content ([below](#untrusted-output)); pass the result to the model
marked untrusted then.

## Workspace layout

Every `VfsSession` mounts `/README.md`, `/skills/`, `/ops/` and `/tmp/`; the
other areas appear when their option is given:

| Path | Mode | Contents |
| --- | --- | --- |
| `/README.md` | read-only | Workspace summary, authorized operation count, CLI cheatsheet, extra commands, and `/data` index. |
| `/context/` | read-only | With `context`: the run's task, targets, run metadata, budget and app documents ([below](#context-and-artifacts)). |
| `/artifacts/` | read-only, lazy | With `artifacts`: the run's attachments and their extracted text, always untrusted ([below](#context-and-artifacts)). |
| `/skills/` | read-only | `INDEX.md`, optional `instructions.md` (populated from `toolSet.instructions`), and any caller-supplied skill documents. |
| `/ops/` | read-only | Auto-generated catalog of the caller's authorized operations: `INDEX.tsv`, `<area>/INDEX.md`, and `<area>/<handle>.md`. |
| `/data/` | read-only, lazy | In `full` mode: live JSON and JSONL snapshots backed by `toolSet.call(...)`, fetched on first read and cached per session. |
| `/memory/` | read-only, lazy | With `memory`: the agent's durable memory ([below](#a-checklist-memory-and-prompt-style)). |
| `/scripts/` | read-only, lazy | With `scripts`: durable, versioned TypeScript scripts persisted across runs ([below](#typescript-code-mode-and-persistent-scripts)). |
| `/tmp/` | read-write | Per-session in-memory scratchpad for intermediate scripts, filtered outputs and spill files. |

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
  generated TypeScript router's `mcpBridge`) is available. When the tool's
  `_meta` carries `superschematic/limits` or `superschematic/boundaries`
  ([MCP tools](/superschematic/reference/mcp-tools/)), the page adds a
  `**Limits:**` line (rate limit per minute and its key, timeout, max body
  bytes, task TTL and poll interval) and a `**Boundaries:**` line (autonomy
  class and mode, whether a person confirms, the ownership check, and the
  required permissions).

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
- `--fields a,b.c` (or `--select`) keeps only those fields, dotted paths
  included, of an object, of each item of an array, or of each item of a
  list envelope (`items`, `data`, `results`, `records` or `rows`); `--count`
  prints `{ "count": n }`, with `total` when the envelope has one; and
  `--compact` prints an array or envelope as JSONL, one item per line. Each
  flag is the `api` command's only when the operation has no parameter of
  that name.

## Extra commands

`commands` registers more commands beside `api`, each a
`VfsVirtualCommand`: a `name` (letters, digits, `_` and `-`, starting with a letter or digit; not `api`,
not `todo` with a checklist, and not another command's), an optional
`description` and `usage` that the README, the `bash` tool's description and
`systemPrompt()` list, and `execute(args, ctx)`, which gets the arguments
and, in `ctx`, the piped `stdin`, `markUntrusted()`, `spillOutput(...)`, and
`readFile`, `listTmpFiles` and `writeTmpFile` over the workspace. A command
declared `untrusted: true`, or one that returns `untrusted: true` or calls
`markUntrusted()`, marks the `exec()` it runs in untrusted. A command that
throws exits 1 with its message on `stderr`. `vfs.metrics().commandCalls`
records each call.

`./vfs` has two ready-made commands, both `untrusted`:

- `createWebSearchCommand({ provider })` (`web-search` unless `name` is
  set) runs a `SearchProvider`'s `search` and prints the results as JSON, or
  JSONL with `--compact`. It takes `--limit` (5 unless `defaultLimit`, at
  most `maxLimit`, 25 unless set), `--domains a,b` (held to
  `allowedDomains` when given, which is the default domains then) and
  `--recency day|week|month|year`; `enableInternet: false` refuses it.
- `createFetchTextCommand()` (`fetch-text`) fetches one or more `http` or
  `https` URLs, given as arguments or on stdin, and prints the page's
  readable text (`--raw` for the body as it came, `--json` for
  `{ url, status, contentType, text, untrusted: true }`). It refuses
  loopback, private and metadata addresses on the first URL and on every
  redirect (5 unless `maxRedirects`), reads at most `maxBytes` (128,000
  unless set; `--max-bytes` may lower it), and gives up after `timeoutMs`
  (15,000 unless set). `allowedHosts` and `blockedHosts` narrow it, and
  `enableInternet: false` refuses every fetch.

So one call can search, fetch and filter:

```bash
web-search "refund policy" | jq -r '.[0].url' | xargs fetch-text | grep -i days
```

`@superschematic/http-runtime/node-script` adds `createNodeScriptVfsCommand`,
a `node` command that runs a script in a real `node --permission`
subprocess ([Agent runs](/superschematic/guides/agent-runs/#isolated-scripts)).
It uses `node:*` modules, so a Workers bundle cannot hold it.

## Context and artifacts

`context` mounts `/context/`, read-only, with a file for each part given:

| Option | File |
| --- | --- |
| `task`, `userRequest` | `/context/task.md`; with both, the task under `# Task` and the request under `## User Request` |
| `targets` | `/context/targets.json`, the run's target rows (`{ table, key, title? }`) |
| `run` | `/context/run.json`, the run's metadata (`runId`, `agent`, `channel`, `timezone`, `limits`, and anything else given) |
| `budget` | `/context/budget.json` |
| `app` | `/context/app/<name>.json` for each key, its name reduced to letters, digits, `.`, `_` and `-` |

`systemPrompt()` begins with a `[TASK_CONTEXT]` section, the task's first
280 characters, when there is a task. With `untrustedTask: true`, reading
`/context/task.md` marks the `exec()` untrusted.

`budget` is a snapshot object, or a function the mount calls on every read
of `/context/budget.json` (and its `stat`), so `cat /context/budget.json`
answers the run's live `elapsedSeconds`, `maxSeconds`, `remainingSeconds`,
`turnsUsed`, `maxTurns`, `remainingTurns`, `inputTokens`, `outputTokens` and
`pacing`, whatever the function returns. The session's caller supplies it;
the Pi runner's workspace mounts no budget.

`artifacts: { list, loadText }` mounts `/artifacts/`, read-only and lazy:
nothing runs when the session starts. `list()` answers the attachments the
caller may read, and is called once, at the first read; `loadText(id, page?)`
answers an attachment's extracted text, for an id `list()` answered only,
and is cached per session.

- `/artifacts/INDEX.tsv`: `id`, `filename`, `media_type`, `page_count`, `bytes`.
- `/artifacts/<id>/meta.json`: the attachment's metadata, always with
  `"untrusted": true`.
- `/artifacts/<id>/text.txt`: its whole extracted text.
- `/artifacts/<id>/pages/001.txt`: one page, from `loadText`'s `pages` or
  from `--- Page N ---` markers in its `text`.

Every read under `/artifacts/`, a cached re-read too, marks the `exec()`
untrusted, and `vfs.metrics().artifactReads` records it.

## A checklist, memory, and prompt style

`checklist: true` adds `/tmp/todo.json` and a `todo` command the model keeps
its plan in, with the hidden `_Stop` and `_PostCompact` lifecycle hooks
that remind it of open items (#941). `memory: { store, scope }` mounts an
agent's [durable memory](/superschematic/guides/agent-runs/#durable-memory)
read-only at `/memory/`: `INDEX.tsv`, `core.md`, and each cold entry as
`/memory/<slug>.md`, read when first opened (#942).

For frontier models that need environment facts without prescriptive
turn-batching rules, pass `promptStyle: 'minimal'` on `createVfsSession` or
`vfs.systemPrompt({ promptStyle: 'minimal' })`. Minimal mode emits
`[ENVIRONMENT_NOTES]` (the `just-bash` `jq` caveat, `api` shaping flags,
HTTP `428` confirmation handling, and grounding) instead of
`[FAST_EXECUTION_RULES]`. `'standard'` is the default.

## Large output and spill files

`exec()` returns at most `maxOutputChars` characters (24,000 unless set) of
stdout and stderr together; stderr keeps at most 4,000. A longer stdout is
cut in the middle (`truncationMode: 'middle'`, the head and the tail) or at
the end (`'prefix'`), and the whole output is written to `/tmp/_out/<seq>.txt`,
whose path the cut names, so the model can `grep` what was cut (#940).

With `maxInlineChars` set, a stdout longer than it is written instead to
`/tmp/out-<seq>.json` when it is JSON, or `/tmp/out-<seq>.txt`, and the
model gets a preview: the bytes and lines, then the array's length and a
sample item, the object's keys, or the first lines, with the path and
`jq`, `grep`, `head` and `wc` hints. `vfs.spillOutput(content)` does the
same for an app's own large values.

Spill files of both kinds share one ring: at most `maxSpillFiles` (8 unless
set; `0` turns spilling off), each at most `maxSpillBytes` (2 MiB unless
set), and at most `maxTmpBytes` (6 MiB unless set) together, the oldest
removed first.

`vfs.exportTmpSnapshot()` answers the small files of `/tmp/` for a
checkpoint: each at most 32,768 bytes and 128 KiB in all unless set, never a
spill file (unless `includeSpills`), a file whose name looks like a secret
(`token`, `secret`, `password`, `credential`, `key`, `.env` and the like),
a file under `/tmp/untrusted/` (or `/tmp/_untrusted/`), or a spill file an
untrusted `exec()` wrote. `vfs.restoreTmpSnapshot(files)` writes them back, and
refuses a path outside `/tmp/` or one with `..`.

## Untrusted output

An `exec()` is untrusted when anything it ran read untrusted content: an
`api` call of a tool whose `_meta.untrusted` is `true` or whose result says
`untrusted: true`, a read under `/artifacts/`, a read of `/context/task.md`
with `untrustedTask`, or an untrusted command. Its result and its
`bashCalls` record say `untrusted: true`, and the spill files it wrote are
kept out of snapshots. Commands run one at a time, so the mark belongs to
one call. `vfs.markUntrusted()` marks the running call from outside.

## Security boundaries and limits

- **Fail-closed authorization:** Every `/data` binding checks whether its
  backing tool is present in the caller's `toolSet.list()` before mounting.
  Unauthorized files never appear in `ls /data`, `cat` fails with `ENOENT`, and
  `api <handle>` refuses with exit code 1.
- **Read-only mounts:** Writes anywhere but `/tmp` (`/`, `/skills`, `/ops`,
  `/data`, `/context`, `/artifacts`, `/memory`) fail with `EROFS`.
- **Resource bounds:** `just-bash` enforces `executionLimits`:
  `maxCommandCount` (150 unless set), `maxLoopIterations` (5,000),
  `maxCallDepth` (25), `maxExecutionTimeMs` (12,000) and `maxInputBytes`
  (2 MiB).
- **Telemetry:** Call `vfs.metrics()` after a turn to inspect every
  `bashCalls`, `apiCalls`, `commandCalls`, `dataReads` and `artifactReads`
  record (command, exit code, duration, bytes, row counts and whether it was
  untrusted).

## TypeScript Code Mode and persistent scripts

Passing `codeMode: { executor }` to `createVfsSession` expands the workspace so
models can author, edit, and execute TypeScript files inside a capability-isolated
sandbox with live access to authorized `api.<handle>(params)` operations and
VFS files — reducing multi-turn MCP round trips for pagination, joins, and
batch mutations:

```ts
import { createVfsSession, createMemoryScriptStore } from '@superschematic/http-runtime/vfs';
import { createQuickJsCodeExecutor } from '@superschematic/http-runtime/vfs-codemode';

const vfs = await createVfsSession({
  toolSet,
  codeMode: {
    executor: createQuickJsCodeExecutor(),
    maxApiCalls: 50,
    maxWriteCalls: 20,
    maxConcurrentApiCalls: 6,
  },
  // Optional durable cross-run /scripts/ library backed by @agents("memory").
  scripts: {
    store: createMemoryScriptStore(memoryStore),
    scope: { agentId: 'reconciler', scopeKey: 'org-1' },
  },
});

// Hand vfs.tools (bash, read_file, write_file, edit_file, run_ts, and
// save_script/delete_script when scripts is set) to the model, and dispatch
// each call via vfs.callTool(name, input).
// Always call await vfs.close() when the session finishes.
```

- **Lazy TypeScript declarations:** Code Mode projects `/ops/runtime.d.ts`,
  `/ops/api.d.ts`, and per-area `/ops/<area>/types.d.ts` from each authorized
  tool's `inputSchema` and `outputSchema`/OpenAPI response shape so models
  inspect only the types they need.
- **Pluggable compilation & execution:** Core `./vfs` stays free of `node:*`
  imports via `VfsTsCompiler` (built-in portable line-preserving TypeScript
  stripper + relative `/tmp/` & `/scripts/` import bundler) and
  `VfsCodeExecutor`. `@superschematic/http-runtime/vfs-codemode` provides
  QuickJS-WASM executors (`createQuickJsCodeExecutor` on Node/Bun worker threads
  and `createPortableQuickJsCodeExecutor` for Cloudflare Workers; both
  `secretWallSafe: true`, safe on `credentialed` and `browser` profiles).
  `@superschematic/http-runtime/node-script` also exports an optional
  `createNodeIpcCodeExecutor` (`node --permission` + IPC, subject to
  `bash_secret_wall`).
- **Standard file & execution tools + `ts` CLI:** `vfs.tools` exposes
  `read_file`, `write_file`, `edit_file`, and `run_ts` alongside `bash` (which
  also registers a composable `ts` virtual command for shell pipelines).
- **Mutating calls, HTTP `428` aborts, and tainting:** Scripts may call
  mutating `api.*` operations subject to `maxApiCalls`, `maxWriteCalls`, and
  `maxConcurrentApiCalls`. Any HTTP `428` confirmation/approval immediately
  aborts the VM (uncatchable by `try/catch`), exits with code `2`, and returns
  both the RFC 9457 problem JSON and a `mutations` receipt of every write that
  already completed. Reading `/artifacts/`, untrusted `/context/task.md`, or
  untrusted tools taints both the `run_ts` result and any `/tmp/` files written
  during that script run.
- **Persistent `/scripts/` across runs and jobs:** `scripts` mounts a lazy
  read-only `/scripts/` library (`INDEX.tsv`, `<slug>.ts`, `<slug>.meta.json`)
  and exposes `save_script` / `delete_script` (compiling before saving and
  enforcing optimistic `_version` CAS). `createMemoryScriptStore` adapts any
  `AgentMemoryStore` (`@agents("memory")`) with zero schema migrations while
  hiding reserved `scripts/*` entries from `/memory/INDEX.tsv`.

## In an agent run

A TypeScript agent whose `toolSurface` is `vfs` or `hybrid` runs its
sandbox's model on this workspace: the Pi runner builds the session over
the run's MCP tools, bridges allowed local sandbox tools (such as `browser`,
`fetch`, and `http_request`) into `/ops/sandbox/` and `api.<tool>(...)`
through the exact same `/gate` pre/post checks, credential sealing,
`/tmp/browser/` scratch persistence, and untrusted taint propagation, mounts
`/context/` and (when allowed) `/artifacts/`, and adds `web-search`,
`fetch-text`, `node`, and — with `limits.vfs.codeMode` — TypeScript Code Mode
(supporting timeouts up to `300_000` ms and per-script budgets up to `2_000`
API calls / `1_000` write calls) and durable `/scripts/`
([Agent runs](/superschematic/guides/agent-runs/#the-runs-tool-surface)).

See [MCP tools](/superschematic/reference/mcp-tools/) and
[Agent runs](/superschematic/guides/agent-runs/) for how schemas declare `@mcp`
operations, `outputs.api.mcpInstructions`, permissions, and confirmation
policies.
