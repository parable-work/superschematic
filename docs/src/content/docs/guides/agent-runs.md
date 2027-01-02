---
title: Agent runs
description: Keep agents as rows, start each run in a fresh sandbox with a token its task bounds, set what an agent may do on its own per operation, and stop it with budgets and switches.
sidebar:
  order: 5.695
---

An agent is a row. Something starts a run of it: a route, an assignment, a
schedule, a person, or a message from a party. The dispatcher gives the run
a fresh sandbox instance and a token that reaches the run's rows and
nothing else. Each operation the agent calls passes its autonomy policy,
which may say to ask a person first. Budgets meter what runs spend, and a
stop switch ends every run in flight.

| Built | Not built yet |
| --- | --- |
| `@agents("<part>")` on the orchestration's tables, which the build fills, on Postgres, SQLite and D1 | Rust and Go on D1 |
| run requests on a queue from routes, assignments, schedules, principals and inbound messages | |
| a local-process sandbox and a model stub, which the examples run on; an app writes the provider of its container runtime and its model API ([set up your own provider](/superschematic/guides/runtime-providers/#set-up-your-own-provider)) | |
| the run's token as a grant per target row, acting for its principal, its paths narrowed to a party's grant | a live run on Workers (`smoke.sh Cloudflare` is the maintainer's) |
| autonomy per agent and operation or class, approvals bound to their parameters' hash, `@autonomy` in the generated MCP tools | |
| an inbound message's trust: a sender entered by hand asks before every write, and a channel kind below `standard` trust narrows a verified sender to entered (#612) | |
| budgets per agent and in total, warnings, pauses; stop switches | |
| asking in a row's thread, with a follow-up row at the deadline | |
| redacted transcripts in a bucket; credentials that stay in the sandbox | |
| a generated TypeScript, Go or Rust server that builds the dispatcher into its `Deps`, mounts its routes and runs its queues, over Postgres or a database that lists `sqlite` first (#702, #717, #725) | |
| `@autonomy` on an API's routes and MCP tools in TypeScript, Go and Rust (#612, #622, #660) | |
| the API's own MCP tools in a run, through the generated router (`attachMcp`, [below](#the-apis-tools-in-a-run)) | the same wired by a generated Go or Rust server |
| secure action links (`@agents("actions")`), steering a run in flight, durable memory (`@agents("memory")`) and the activity feed, in TypeScript, Go and Rust (#766, #942, #943) | |
| `message_user` and a reply that resumes the run (#864), bounded sub-agents (#792) and warm holds, in TypeScript | the same in Go and Rust |
| a sandbox runner over the Pi SDK (`@superschematic/http-runtime/pi-runner`), capability profiles and sizes (#766) | |
| product and platform planes (#770) | |
| the Go runtime's `agents` package and `providers.RunAgentInstance`, on Postgres and SQLite | |
| the Rust runtime's `orm::agents` and `run_agent_instance`, on Postgres and SQLite | |

[D158](https://github.com/parable-work/superschematic/issues/607) and [D183](https://github.com/parable-work/superschematic/issues/612)
record the design and what is left. `examples/agent-orchestration` is
the worked example this page quotes.

## Declare the tables

The orchestration keeps its state in classes the database declares, one
per part. The build adds each part's fields the class does not declare,
so a class may add its own and compose behaviors over them.

```ts
@versioned @agents("definitions") export abstract class Agent {}

@agents("runs")
@references<AgentRun>({})
export abstract class AgentRun
  implements
    Lease<AgentRun, { onExpiry: { transition: "failed"; from: ["running", "waiting"] } }>,
    Retries<AgentRun, { classes: { sandbox: { attempts: 2; backoff: { firstMs: 1000; maxMs: 60000 } } }; totalAttempts: 3; exhaustedState: "failed" }>
{
  @key id: AutoGenerate<Identity.UUID>;
  status: Workflow<{ states: ["queued", "running", "waiting", "done", "failed", "cancelled"]; transitions: [...] }>;
}

@queue() @agents("requests") export abstract class AgentRunRequest {}
@agents("policies") export abstract class AutonomyPolicy {}
@agents("approvals") @event<AgentApproval>({ kind: "approval.requested", urgency: "urgent" })
export abstract class AgentApproval {}
@agents("controls") export abstract class AgentControl implements Budget<AgentControl, { ... }> { ... }
```

| Part | What a row is |
| --- | --- |
| `definitions` | An agent: name, purpose, instructions, the role it acts with, tools, credential references, model, provider slots, limits. `@versioned`, so a run records the version it ran. |
| `runs` | A run: its trigger, definition version, scope, reads, writes, messages, approvals, cost, outcome, credential uses and transcript. |
| `requests` | A message of the dispatcher's queue: a run request, a watch of a running instance, an ask's deadline. |
| `policies` | `auto`, `tell` or `ask`, per agent (or every agent) and per operation or class. |
| `approvals` | What an ask holds: the operation, the exact parameters and their hash, who may decide, and who did on which channel. |
| `controls` | One row per agent and one for every agent: the stop switch, and a budget limit a Budget meter reads. |
| `actions` | Optional. A secure action link a run asked for: its block spec, its target row, its state and what was submitted ([action links](#action-links)). |
| `memory` | Optional. An agent's durable memory: a `core` entry and named `cold` entries per agent and scope ([durable memory](#durable-memory)). |

The first six parts are required; `actions` and `memory` are optional.
The orchestration runs on Postgres, SQLite and D1. An API
over such a database uses the `agents` runtime feature, so an environment
that sets no sandbox slot or no model slot is refused
([runtime providers](/superschematic/guides/runtime-providers/#features-that-need-a-provider)).
The examples set them to `examples/runtime-providers`' stubs, the
local-process sandbox and the model stub. An environment that runs real
agents names a sandbox over a container runtime and a model provider over
a model API, which the app writes
([set up your own provider](/superschematic/guides/runtime-providers/#set-up-your-own-provider)).

## Start a run

A run request is a message of the requests queue. `agents.request(tx, {...})`
puts one in the caller's transaction.

| Trigger | How it arrives |
| --- | --- |
| `route` | A notifier route whose recipients name `{ agent: "reviewer" }` ([route it](/superschematic/guides/notifications/#route-it)). The run is about the event's record. |
| `assigned` | The app assigns a row and requests a run about it. A paused agent's row goes back to its queue (`onReturn`). |
| `schedule` | A Schedules run or a Recurrence event, through a route or the app's Workers method. |
| `principal` | A person asks, naming whom the run acts for. |
| `reply` | A reply no keyword reads, which a notifier given `interpret: { agent }` hands over ([a reply an agent reads](/superschematic/guides/notifications/#a-reply-an-agent-reads), #602). The run acts for the sender, about the notice's record, and answers through `notifier.replyTool`. |
| `inbound` | A party's message ([outside parties](/superschematic/guides/parties/#act-on-a-run-request), D157): `createInbound` puts `{ trigger: "inbound", party, message, grant }` on the `@runRequests` queue, and `inbound.runWorker(pool, m => agents.handle(m))` hands it over as it is. It names no agent; the definition whose `inbound` is set takes it. Its scope is the grant's target, the party's row and the message's. |

A run's principal may not request a run: only the dispatcher starts one.
An agent that hands work on asks a principal, whose request starts the
next run.

The dispatcher is a `@worker` of the requests queue. A generated
TypeScript server builds it into the API's `Deps` (`deps.agents`) when the
API's database declares the orchestration; see [Wire the
dispatcher](#wire-the-dispatcher). It claims a request,
writes the run, takes the run's Lease, mints the token and starts a
sandbox instance with the definition, the token, the agent routes' URL and
the credential references. A watch message polls the instance until it
ends; then the dispatcher revokes the token, meters the instance's cost,
writes the transcript and records the outcome. On Workers the queue drains
at each Cron firing, and a message due within the minute wakes it.

## The run's token

The token is a grant (D156,
[per-record access](/superschematic/guides/api-routes/#per-record-access))
per target row, held by the run, whose role is the agent's. The agent
routes' authenticator resolves it to a principal of kind `agent`:

- its permissions are the role's, narrowed to those whom it acts for holds;
- it reaches its target rows and the rows its role's `reaches` name;
- acting for a party, it reaches through only the paths the party's grant
  of the same target reaches too: the role's `TaskNote:task` reaches a
  task's notes only when the party's grant's role names it as well, and
  from the party's row and its message's it reaches those rows alone;
- each row's audience and agent access (`followRole`, `readOnly`, `none`)
  holds, as for any agent run.

A run an inbound message started records the message's trust on the run
(`trust`) and in the token's claims. `verified` is a message from an
identity a code verified; `entered` is one from an identity entered by
hand, and so is a message the dispatcher cannot read. An `entered`
sender's run reads as its policy says, and every other operation asks,
whatever a policy row says, as a money movement always does.

The run also records the message's channel (`input.channel`, its `via`),
and its trust narrows to the channel kind's row of the notifier's
`channelTrust` table (#612): a `verified` sender on a kind whose level is
`low`, or that has no row, runs as `entered`; `standard` and `high` keep
it `verified`. The rule is the same in TypeScript, Go and Rust.

The token ends when the run does. A tool runs as this principal, so no
tool widens the run's scope. Search across tables, through its `search`
tool, finds only rows within it.

A run's tool calls reach the behaviors' core as a route's caller does. A
project with its own `permissionMatcher` gives `createAgents` the same
matcher, with the permission names its API's catalog lists as
`behaviorPermissions`. A stack's server does this when the implementation
exports `permissionMatcher`, unless `createAgentOptions` names its own. The run then holds, for the core, each of those
names the matcher grants it, and no other. Without a matcher the core
checks the run's own permissions by its dotted rule. The same matcher
decides the administration's checks: who may pause, define or budget an
agent, decide an approval or steer a run. A Go stack's server hands
its dispatcher the implementation's `PermissionMatcher` for these checks
after `New` (`Agents.SetPermissionMatcher`), and a Rust one the rule of
the implementation's authenticator when it overrides `permits`
(`has_own_matcher`), which `Wired::wrap_authenticator` wraps; a matcher
the wiring names itself (`agents.Options.PermissionMatcher`, or
`with_permission_matcher` in `Wire::agents`) wins (#587).

Only the dispatcher resolves a run's token. `grantAuthenticator`, the
authenticator of an app's parties, answers it 401: as its grant's holder
the run would hold the role's every permission, narrowed to no one and
held to no autonomy. An app that serves both parties and runs mounts
`agents.authenticator(inner)` alone, which resolves a running run's token
as the run, any other grant's as its holder, an ended run's as a 401, and
hands every other request to `inner`:

```ts
buildRouter(implementations, {
  orm,
  authenticate: agents.authenticator(authenticate),
  accessLog: accessLogOf(orm),
});
```

The generated server puts `grantAuthenticator({ orm, inner, runTokens:
'inner' })` in front of the implementation's authenticator for a database
with grants: a party's token runs as the party, and a run's token goes on
to the implementation's, which resolves it where it is
`deps.agents.authenticator(...)` and refuses it otherwise.

## Autonomy

Each tool call passes the run's policy. The most specific row wins: the
agent and the operation, then the agent and the class, then every agent.
With no row, the operation's own mode holds, then its class's default.

| Class | Default |
| --- | --- |
| `read` | `auto` |
| `internalWrite` | `auto` |
| `messageParty` | `ask` |
| `moneyMovement` | `ask`, and nothing else |

An API operation says its class with `@autonomy("moneyMovement")`. The
build refuses `@autonomy("moneyMovement", "auto")`, and `setPolicy`
refuses a row that lets money move on its own. The generated MCP tool
records carry each operation's `@autonomy`, so `agents.mcpGate`, the
endpoint's call gate, holds a run's call to the operation's class; an
operation with none is an internal write.

`ask` writes an approval with the exact parameters and their SHA-256, and
raises `approval.requested` on it as urgent. A route sends it to the
people who hold its permission (`agents.approve` unless the row says). The
call answers `428 approval_required`, and the sandbox tries it again.
"approve 12" on any channel, or `agents.approve`, decides it; the same
call then runs once. A call with any other parameter finds no approval of
its hash, supersedes the open ones, and asks again.

A policy row's `confirmation` says how a person may confirm an ask in
TypeScript (#912): `confirmationMode` `ephemeral_link`, the default for a
money movement, takes an [action link](#action-links) (a reply that
tries answers `409 ephemeral_link_required` with the link), and
`conversational` lets a reply in the thread confirm it, within
`maxConversationalAmountCents`, `requireRefundable` and `minChannelTrust`
(`high` unless set). A reply that does not say which approval it confirms
answers `409 ambiguous_confirmation` with the candidates.

A message to a party is class `messageParty`, so it asks by default. With
`createAgents({ inbound })`, a run writes to a party with the
`message_party` tool, which sends through D157's `inbound.send`. Pass
`approve: request => agents.sendApproval(request)` to `createInbound`: a
run's send that asks is held `awaitingApproval`, the approval holds its
message, and approving it releases the message; denying it refuses it.

## Wire the dispatcher

A TypeScript API whose database declares the orchestration holds the
dispatcher in its `Deps`. The generated entrypoint builds `deps.agents`
with `createAgents` over `deps.orm` and the requests queue, with the
providers its config names (`deps.providers`, D159), the notifier
(`deps.notifier`, D153) and the inbound path (`deps.inbound`, D157) it
builds too, and the rest of its options from the implementation's
`createAgentOptions`, which override them:

```ts
export const createAgentOptions: AgentOptionsConstructor = deps => ({
  endpoint: deps.config.AGENT_ENDPOINT ?? 'http://localhost:8080/api/agents',
  tools,
  search: true,
});
```

| What the generated server does | Where |
| --- | --- |
| builds `deps.agents` with `withRuntime`, the API package's `runtime.ts`, after the notifier and the inbound path | every entrypoint that builds `Deps`: `main.ts`, `fetch.ts`, and each worker's `main.ts` and `drain.ts` |
| routes a route's `{ agent }` recipient to the dispatcher, decides "approve 12" and "deny 12" with its reply actions, and gives the inbound path its `sendApproval` hook | the notifier and the inbound path it builds |
| mounts `deps.agents.routes({ authenticate })` at the endpoint's path, with the approvals' approve and deny as the caller the API's authenticator establishes | the server |
| mounts `deps.agents.actionRoutes(...)`, the [action links](#action-links), at `/a/<id>` (`createRuntimeOptions`' `actionRoutes.prefix` moves them) | the server |
| passes `agents.mcpGate` as the MCP endpoint's call gate, and gives the dispatcher the API's tools with `deps.agents.attachMcp(mcpBridge(router))` ([below](#the-apis-tools-in-a-run)) | a server that serves the API's MCP endpoint, and a `@worker({ mcp: true })` |
| hands each message to `agents.handle` | a `@worker` of the requests queue, and of the `@runRequests` queue (D157) |
| prunes the transcripts past their retention with the queue | the requests queue's worker |

The implementation's `Workers` has no method for a worker of either
queue. An authenticator that takes a run's token on the API's own routes
is `deps.agents.authenticator(inner)`; such a route holds an agent's call
to its run's autonomy with `deps.agents.gate`, as `examples/agent-orchestration`'s
`payInvoice` does.

## Budgets and stop switches

Each turn's usage counts on the agent's control row, whose Budget meter's
scope is every agent's budget. At the row's `warnAt` percent the
dispatcher raises `agent.budgetWarning`. At the agent's cap the agent
pauses and its runs are cancelled. At every agent's cap a scheduled run is
refused, and a person's run waits for an `agents.overBudget` approval.

`agents.pause(principal, agent)` pauses one agent; `pause(principal, null)`
pauses every one. Each run in flight is cancelled through its sandbox
provider and its token revoked.

## Each turn

The sandbox instance posts each turn's tool results to the agent routes'
`turn`, and the dispatcher completes the turn with the agent's model
provider over the run's whole transcript: the task, each earlier
completion as an assistant message with the tool calls it made
(`toolCalls`), and each tool result after the call it answers. A provider
that keeps its own record of a turn, such as a model API's reasoning
blocks and their signatures, returns it as the completion's `providerState`. The
dispatcher keeps it with the completion and passes it back on that
assistant message, unchanged, in every later turn, so the provider can
rebuild its API's conversation as that API requires. It is the one part of
the transcript kept unredacted while the run lives; a read of the
transcript, and the transcript in the bucket, hold it redacted.

When the transcript holds a compaction, a summary of the turns before it,
a turn sends the summary as `[Compacted earlier conversation summary]`
and only what came after it. In TypeScript the run's first task comes
first, as `[Original task]`, so the run keeps its goal past a compaction,
and a turn's tool results that answer the last completion's tool calls go
right after it, ahead of anything else the turn brings in (#1007).

In TypeScript an image or document block in a turn's content is kept in
the dispatcher's `bucket` (or its `transcripts` store when it has no
bucket) under `agent-runs/<run>/media/<uuid>.<ext>`, and the transcript
holds a `document_ref` with its `objectKey` in its place (#1111). With
neither, the `document_ref` names the block's media type and size alone,
and its bytes are not kept.

### Effort, pacing, and live resource signals

An `@agents("definitions")` row (or its `limits` object) may declare two
optional hints in place of prompt-level effort boosters:

| Field | Values | Effect |
| --- | --- | --- |
| `effort` | `"low" \| "medium" \| "high" \| "max"` | Forwarded on `ModelTurn.effort` (`max_tokens` / `maxTokens` from `limits.maxTokens` is forwarded alongside it) so the model provider calibrates reasoning depth directly. |
| `pacing` | `"fast" \| "balanced" \| "thorough"` | Surfaced on `ModelTurn.resources.pacing` and in the turn's `<run-resources>` block so the model knows whether to finish promptly or use available time and turns. |

On every turn, the TypeScript, Go and Rust dispatchers populate
`ModelTurn.resources` (and return `resources` on the `/turn` response) with
the run's live `elapsedSeconds`, `maxSeconds`, `remainingSeconds`,
`turnsUsed`, `maxTurns`, `remainingTurns`, `inputTokens`, `outputTokens`,
and `pacing`. When `pacing` is set or `limits.resourceSignalPrompt: true`
is enabled (set `limits.resourceSignalPrompt: false` to disable), the
dispatcher appends a factual `<run-resources>` block at the tail of the
current turn's messages without persisting it to the transcript or altering
`definition.instructions`. When a TypeScript run spawns a child via
`spawn_subagent`, the parent's remaining wall-clock deadline clamps the
child's `maxSeconds` and is returned as `parentRemainingSeconds`.

## Credentials and outside content

A definition names credential references, never values. The sandbox
instance resolves each with `useCredential` into the request or the field
that needs it, and tells the agent routes the reference, the provider, the
target and the time. The run records that; no value reaches the run row,
the transcript, a log or the model.

A tool marked `untrusted`, such as a fetch of a web page, and a party's
inbound message reach the model marked untrusted, and the run counts them.
An untrusted tool call counts once: the gate or the MCP tool that runs it
counts it, and the turn that takes its result in counts only a result no
earlier step counted, such as one from a tool the runner ran itself.

## The API's tools in a run

A run can call the API's own MCP tools, each through its route as the
run's principal, held to the run's autonomy (#766). The generated
TypeScript server does this itself when the API uses the orchestration
and serves its MCP endpoint: it builds the router, then calls
`deps.agents.attachMcp(mcpBridge(router))`, so the dispatcher lists the
tools in process and calls them through `app.fetch`. A `@worker` whose
handler needs the same tools says `@worker({ queue, mcp: true })`; the
build refuses it when the API has no agents or no MCP endpoint.

The definition's `tools` names which of them a run may call: an exact
name, a `*` pattern (`tasks.*`) or a `!` exclusion (`!tasks.delete`).
When a run may call more than 40 tools, the turn sends the hand-written
ones and a `search_tools` tool, which finds the rest when the model asks
(`toolDiscovery` sets the threshold, or `false` turns it off).
`agents.userMcpTools(principal)` answers the same tool set for a person,
as the [agent virtual filesystem](/superschematic/guides/agent-virtual-filesystem/)
uses it.

A TypeScript dispatcher given a `search` slot (`searchSlot`, or the first
search slot configured) also offers `web_search` and `places_search`,
reads whose results reach the model marked untrusted.

## Talk to the user, steer a run

In TypeScript a run that acts for a person writes to them with
`message_user`, on the user channels the dispatcher is given
(`defaultUserChannels`), and with `expectReply: true` waits for the
answer: the run suspends, and the person's reply on the same thread
resumes it. A sandbox that hits `428 approval_required` can suspend the
same way (`suspendOnApproval`): it checkpoints, revokes its token and
exits with the run `waiting`, and a fresh instance resumes once the
approval is decided. In TypeScript a suspended run may first stay warm
for `limits.warmHoldSeconds` (at most `maxWarmHoldSeconds`, 600 unless
set) before it is suspended cold.

A person may steer a run in flight: `agents.steer(principal, run, {
message })`, or `POST <endpoint>/runs/<id>/steer` with `{ message }`,
adds a message the running instance reads at its next step, with no
restart. It takes `agents.steer` or `agents.approve`, or being the run's
requester or whom it acts for; an agent run may not steer, and a run that
ended answers 409. A party's steering message reaches the model marked
untrusted.

## Action links

A run that needs a person to pick, upload, approve or enter something
asks for an action link with `request_action` (#766). The link is
`/a/<id>`, a page the generated TypeScript server mounts; the person
signs in to open it. Its spec is declarative blocks (`approval`,
`record_preview`, `credential_picker`, `account_picker`, `file_upload`,
`text`, `select`, `date`, `boolean`, `sealed`, `payment_card`), never
HTML. The page checks that the person may read the run's target row and
each block's permission, and answers 410 once the action is submitted,
cancelled or past its TTL (`actions.defaultTtlSeconds`, 900 unless set).

A `sealed` or `payment_card` block's value never reaches the run: it is
held encrypted, one use only, and the run gets an `ephemeral://`
reference it can hand to the credential broker or the browser's fill.

A database that declares `@agents("actions")` keeps the actions as rows,
so every replica finds them; without it they live in the process's
memory.

## Sub-agents

A TypeScript run may hand bounded work to other agents (#792). The
definition opts in with `canDelegateTo`, the agents it may start,
`maxSubagentDepth` and `maxSubagentsPerRun`, both 0 by default, which
turns delegation off. The run then has two tools: `spawn_subagent` starts
a child run of a listed agent with a task and, optionally, targets within
its own scope, and `await_subagents` waits for children to end and
answers a short summary of each.

A child never holds more than its parent: its permissions are the
parent's narrowed again, its targets a subset of the parent's, and an
`entered` parent's child is `entered`. Its usage counts on its ancestors'
budgets, cancelling a run cancels its children, and each run records
`parentRunId`, `rootRunId` and `depth`. Only the dispatcher starts a
child; `agents.request` still refuses an agent caller (`403
agents_cannot_request`).

## Durable memory

A database that declares `@agents("memory")` gives every run memory that
outlives it (#942): one `core` entry, which the run's first turn is given, and
named `cold` entries (`billing/refund-rules`) the run reads when it needs
them. Entries are kept per agent and scope: the run's `input.scopeKey`,
the principal's `scopeKey` claim, or `global` (`memory.scopeKey` decides
it otherwise). The run's tools are `memory_list`, `memory_get`,
`memory_set`, `memory_patch` and `memory_delete`; a write names the
version it read and answers 409 when it changed, and `memory_delete`
asks by default. A core entry holds at most 65,535 bytes and a cold one
262,144. When the core entry cannot be read, the turn goes on without it
and the run may not overwrite it. TypeScript, Go and Rust serve it.

## Sandbox profiles and the Pi runner

A definition's `limits` may name a `capabilityProfile`, which bounds the
sandbox's own tools: `mcp-only` (the API's tools alone), `readonly`,
`coding` (`bash`, files), `browser` or `credentialed`; a `size`, `lite`,
`standard-1` or `standard-2`, which sets the instance's memory and CPU
limits; and `enableInternet`, which `browser` and `credentialed` turn on
by default. A sandbox's local tools pass the run's autonomy too, through
the agent routes' `gate`, and a `bash`-capable instance never holds a
credential's value: the broker fills it from outside.

`@superschematic/http-runtime/pi-runner` (`runPiAgentInstance`) runs a
run's instance on the Pi coding agent SDK, whose packages are optional
peers of the runtime. Its model turns still go through the agent routes'
`turn`, so the token is the only secret in the container.
`@superschematic/http-runtime/sandbox-tools` has a fetch and a browser
tool that refuse loopback, private and metadata addresses. The read-only
`fetch` answers an HTML page's readable text, without its scripts, styles
and markup, unless the call says `raw: true`, and at most 32,768
characters of it unless `maxResponseBytes` is set (#1007); `http_request`
answers at most 262,144. The browser tool connects to a remote Chromium
over CDP when given `cdpUrl` (with `cdpHeaders`), and falls back to a
local headless Chromium when that fails within `cdpTimeoutMs` (10,000
unless set) (#1111).

### The run's tool surface

In TypeScript a definition's `limits.toolSurface` (or `createAgents`'s
`toolSurface`, the default for every agent) says how a Pi runner instance
hands the API's tools to the model (#1021). Another value is refused
when the agent is defined (`400 invalid_tool_surface`).

| `toolSurface` | The model sees |
| --- | --- |
| `mcp` (the default) | each MCP tool the run may call, as its own tool |
| `vfs` | no MCP tool of its own: one `bash` tool over an [agent virtual filesystem](/superschematic/guides/agent-virtual-filesystem/), whose `api` command calls them |
| `hybrid` | the workspace's `bash`, and as their own tools only the run's interactive tools: `propose_approval`, `request_action`, `message_user`, `report_to_coordinator`, `browser` and `await_subagents` unless `limits.vfs.hybridDirectTools` names others |

The sandbox's own tools are offered as before. The workspace's tool is
`vfs_bash` when the instance also has a real `bash`. Lazy tool discovery
(`search_tools`) is off for `vfs` and `hybrid`, since `/ops/` lists every
tool. The runner mounts `/context/` with the run's task, targets and
metadata, and `/artifacts/` over the targets' attachments when the run may
call `list_attachments` and `read_attachment`. It adds `web-search` when
the run may call `web_search` and the internet is not turned off,
`fetch-text` when `enableInternet` is on and `limits.vfs.enableFetchText`
is not `false`, and `node` with [isolated scripts](#isolated-scripts).
`limits.vfs` may also set `mode`, `maxInlineChars`, `maxTmpBytes`,
`maxOutputChars`, `checklist`, and `codeMode` (`true` or `{ maxApiCalls, maxWriteCalls, maxConcurrentApiCalls, timeoutMs, memoryLimitMb, enableScripts }`),
and `runPiAgentInstance` takes `vfs`
(with its own `commands`, `skills`, `contextApp`, `codeMode`, `codeExecutor`, `tsCompiler`, and `scripts`) and `toolSurface`
over the definition's. When `codeMode` is enabled, the workspace defaults to a
QuickJS-WASM capability sandbox (`@superschematic/http-runtime/vfs-codemode`,
safe even on `credentialed` and `browser` profiles), exposes `read_file`,
`write_file`, `edit_file`, and `run_ts` (prefixed `vfs_*` when host coding
write tools collide), and mounts durable cross-run `/scripts/` backed by
`script_list`/`script_get`/`script_save`/`script_delete` (with automatic HTTP
`428` human-approval escalation on `script_save`/`script_delete` whenever the
run has touched untrusted data or `entered` trust).

The workspace's prompt reaches the turn as a `virtual-workspace` section
of at most 16,384 characters, after the definition's instructions. Browser
snapshots and extracted text are also written under `/tmp/browser/`, the
inline result cut at 12,000 characters, and every assistant turn and tool
call is appended to `/tmp/history.jsonl` (512 KiB, the oldest lines
dropped first), so the model can `grep` them after a compaction (#1111).
A run that suspends keeps its small `/tmp/` files in its checkpoint
(`vfsTmpFiles`) and a fresh instance restores them. The session's
`vfs.metrics()` is kept on the run (`input._vfsMetrics`), and the
[activity feed](#the-activity-feed) shows an `api <handle>` call as the
same card as the tool's direct call.

### Isolated scripts

`limits.enableNodeScript: true` (or `createAgents`'s `enableNodeScript`)
gives a TypeScript run on the `readonly` or `coding` profile a
`run_script` tool and, in a workspace, a `node` command (#1021). Each runs
a JavaScript or TypeScript script in a fresh `node --permission`
subprocess (`@superschematic/http-runtime/node-script`):

- it reads only its working directory, a fresh copy of the workspace's
  `/tmp/` files but those whose names look like secrets (`VFS_TMP_DIR`), and a read-only directory of the `/data/`
  files it names (`node --data /data/<file>`, `VFS_DATA_DIR`), and writes
  only the working directory, whose new and changed files go back to
  `/tmp/`;
- its environment holds none of the instance's variables, it may start no
  process, and a preload refuses network calls;
- it runs for 8 seconds unless set (250 ms to 30 s), with a heap of
  128 MiB (16 to 512) and 256 KiB of stdout and of stderr each (1 KiB to
  2 MiB), and its process group is killed at the timeout.

The secret wall holds for it as for `bash`: defining such an agent on
the `credentialed` or `browser` profile is refused (`400
bash_secret_wall`), as is a run of one, and so is an agent with script
execution that holds credentials without an out-of-process broker. A
`tools` entry `!run_script` takes the tool away.

## The activity feed

`GET <endpoint>/runs/<id>/activity` reads a run as cards, a verb, an
object and an outcome each, built from its transcript (#943); with
`Accept: text/event-stream` it answers `upsert` and `state` events. It
takes one of the agents' administration permissions, being the run's
requester, or a place among a coordinated run's participants, and each
row a card names is read as the viewer, so a row the viewer cannot read
is a restricted record. A [Topcoat console](/superschematic/guides/topcoat/)
shows it on a run's page. TypeScript, Go and Rust serve the route.

### Unattended harness issue reporting

Unattended runs (`trigger` in `route`, `schedule`, `assigned`, `inbound`, or
`executionMode: "remote-body"`, or any run with
`limits.reportHarnessIssues: true`; disable with `false`) automatically receive
a `report_harness_issue` tool. The agent can report environment or task defects
(`missing_context`, `broken_tool`, `credential_error`, `undersized_limit`,
`unclear_goal`, `schema_mismatch`, `other`) with a `summary`, optional `tool`,
and optional `evidence` without blocking on human approval. Reports are
redacted, capped at 20 per run, persisted on the run, emitted to
`onHarnessIssue` (`OnHarnessIssue` in Go, `with_on_harness_issue` in Rust),
and readable via `GET <endpoint>/runs/<id>/harness-issues` by the run's
requester or a holder of `agents.approve`, `agents.define`, `agents.pause`,
`agents.autonomy` or `agents.budgets` (TypeScript, Go and Rust; agent
principals receive `403`).

## Product and platform planes

A dispatcher runs in one plane (`plane`, `Plane` in Go, `with_plane` in
Rust; `product` unless set) (#770). A product dispatcher strips every
`platform.*` permission from a run's principal, refuses to define an agent
of the platform plane or one whose `tools` names a `builder.` or
`platform.` tool, and answers such a tool's call `403
plane_escalation_forbidden`. A bare `*` permission never grants a
`platform.*` one.

A platform dispatcher runs the builder agents that change the app
itself. It strips production deploy secrets (`CLOUDFLARE_API_TOKEN`,
`PROD_*` keys and the like, plus `blockedPlatformSecretNames`) from every
sandbox it starts. `@superschematic/http-runtime/builder`'s
`createBuilderControlPlane` serves the builder's operations: its checks,
a migration analysis, a preview deploy, and a deploy approval pinned to
the branch, the commit and the migration hash. `platform.develop` lets an
agent work; `platform.deploy` and `platform.rollback` take a person
(`human_admin_required` for an agent). `builderRoutes` mounts them under
`/api/builder`, its MCP endpoint at `/api/builder/mcp`. The CLI's side is
[`builder mcp`](/superschematic/reference/cli/#builder-mcp) and
[`migrate analyze`](/superschematic/reference/cli/#migrate-analyze-service-dir).

## Administer agents

| Permission | What it allows |
| --- | --- |
| `agents.define` | Define and edit agents |
| `agents.credentials` | Change an agent's credential references |
| `agents.autonomy` | Write autonomy policies |
| `agents.budgets` | Set budgets; approve a run past every agent's cap |
| `agents.pause` | Pause and resume |
| `agents.approve` | Decide an approval, unless its policy names another |
| `agents.steer` | Steer a run someone else asked for |
| `agents.ifcAdmin` | Declassify a payload no reader holds ([information-flow control](/superschematic/guides/agent-ifc/)) |

A transcript is kept 30 days after its run ends (`transcriptRetentionDays`);
`prune` deletes it from the bucket. The run row stays.

## On SQLite and D1

A database that lists `sqlite` keeps the orchestration's tables as
Postgres does (D189). The definitions are `@versioned`, and SQLite keeps
their history by row triggers, so a run's `definitionVersion` names a
version the history holds. The runs' Lease and Retries and the controls'
Budget run through the behaviors' core in the repository's transaction,
as on SQLite every behavior does (D186). `createAgents` comes from the
runtime's `./d1` entry too, over the `./orm/sqlite` entry's repositories,
and `agents.workerQueue(db)` claims its requests over a `SqlDatabase`.

A generated server over a database that lists `sqlite` first builds its
dispatcher from the runtime's `./d1` entry, and its workers claim over
the `SqlDatabase` (#702). The TypeScript, Go and Rust repositories serve
a `@versioned` table, the definitions among them, on SQLite; the loader
refuses one beside the types of any other language (D189, #618).

## In Go

The Go HTTP runtime's `agents` package is the same dispatcher, on
Postgres (D192), with D183's trust and narrowed paths. The generated Go
ORM of a database with the `@agents` tables and the notifier writes
`orchestration.go`: the orchestration's tables by part with their columns,
each table's behaviors' uses, and the requests queue, and
`Database.Orchestration()`, the host the dispatcher runs through. A table
that composes behaviors (the runs' Lease, Retries and Workflow, the
controls' Budget) or is `@versioned` (the definitions) is written through
its repository, and its behaviors' operations run through the core; the
policies and approvals by statements over their columns. The dispatcher
is built first, then given the notifier and the inbound path, which take
its reply actions, its requests and its send approval:

```go
host := db.Orchestration()
dispatcher, err := agents.New(host, agents.Options{
	Endpoint:    "https://app.example.test/api/agents",
	Providers:   deps.Providers,
	Tools:       tools,
	Search:      &crosstable.SearchOptions{},
	Transcripts: transcripts,
})
notifier, err := notify.New(host, notify.Options{Providers: deps.Providers, Agents: dispatcher, Replies: map[string]map[string]notify.ReplyAction{"approval.requested": dispatcher.ReplyActions()}})
dispatcher.SetNotifier(notifier)
in, err := inbound.New(host, inbound.Options{Notifier: notifier, Providers: deps.Providers, Approve: dispatcher})
dispatcher.SetInbound(in)

// The agent routes, under the endpoint's path.
mux.Handle("/api/agents/", dispatcher.Routes(agents.RoutesOptions{}))
// The requests queue's worker, and the run requests queue's.
runs, err := in.RunQueue(dispatcher.HandleRunRequest)
err = worker.RunAll(ctx, []worker.Queue{dispatcher.WorkerQueue(), runs}, options)
```

A tool of the app is an `agents.Tool`: its class, its mode, the
permission it needs, and its `Run`, which a `ToolContext` is given, a
context that acts as the run's principal (`Ctx`) in a transaction of the
database (`Tx`, the ORM's `TxInterface`). `ToolContext.Run` carries run
metadata. If a tool previously read `Run["transcript"]`, call
`tc.ReadTranscript()` during the tool's `Run` instead. It reads the redacted
entries in the same transaction, so other tools skip that read.
The run's principal
(`PrincipalOf`) carries the run, the agent, the definition's version and
the trust beside the permissions, as Go's `access.Principal` holds none of
them. Each call to the agent routes runs its work to its end whether or
not the instance stays, so a run a call cancels is not left half done. A
run's token on the app's own routes goes through `Authenticator`, in place
of `session.GrantAuthenticator`, which refuses one: the route runs as the
run's principal, narrowed as above, and each call is held to the run's
autonomy first, so an entered sender's write answers 428 until someone
approves it. The
sandbox's side is `providers.RunAgentInstance`. An operation's
`@autonomy` holds an agent run's calls of the API's MCP tools (#621): the
Go API's MCP endpoint (#660) takes the dispatcher's `MCPCallGate` as its
call gate, which a stack's server passes, so a run's call of a tool asks
by the tool's `@autonomy` until an approval of its exact parameters is
approved, runs once, and asks again for any changed parameter.
`Authenticator` leaves the endpoint's own request, and a call's request to
the tool's route, to that gate.

On SQLite the Go runtime runs the same dispatcher (#618), as the
TypeScript one does (D189). `(*SQLiteDatabase).Orchestration()` is its
host over the SQLite file, and the runtime writes its statements over the
orchestration's tables in SQLite's words
([Go on SQLite](/superschematic/guides/database-tables/#go-on-sqlite)). A
run's Lease, Retries and status run through the behaviors' core in the
SQLite repository's transaction, the definitions keep their rows and
version there, which a run records, and `WorkerQueue()` claims the requests
on SQLite. The Go repository reads no definition's history on SQLite, as
the TypeScript one reads none.

### The generated Go server

A stack's Go server wires all of the above itself (D190, D192, D187). The
API package of an API whose database hosts the notifier, has a calendar
source or a `@searchable` table, or keeps grants, holds `wiring.go`:

| What | What it does |
| --- | --- |
| `Wiring` | The options of the notifier, the inbound path, the dispatcher, its routes and authenticator, the calendar's and search's routes, and the indexing. The implementation's `NewWiring(deps Deps) (Wiring, error)` answers them, and a member left zero takes the wiring's default. |
| `Wire(deps, db, wiring)` | Builds `Deps.Agents`, `Deps.Notifier` and `Deps.Inbound` in the order above, giving each `Deps.Providers` and `Deps.Logger`, the notifier the dispatcher's requests and its `approve` and `deny`, and the inbound path the dispatcher's send approval. A member `Deps` already holds is kept. |
| `Authenticator(deps, db, wiring, inner)` | The API's auth step, its identity's middleware or its `AuthMiddleware`, behind the dispatcher's `Authenticator` and so `session.GrantAuthenticator`. |
| `Routes(deps, db, wiring, auth)` | The inbox (`GET /api/inbox`, `POST /api/inbox/{id}/read` and `/ack`) and the calendar and search behind `auth`; the relays' callbacks (`POST /webhooks/{slot}/inbound` and `/status`), a calendar feed's fetch and the agent routes outside it; the approvals' routes behind it. |
| `<Worker>Queue(deps, db, wiring)` | The queue of a `@worker` of the dispatch queue, the requests queue, the `@runRequests` queue or a `@searchable` declaration's queue: the notifier's, the dispatcher's, the inbound path's run requests, or `crosstable.IndexSearch` over each message. The `Workers` interface has no method for it. |

The server's `main.go` asks `NewWiring`, calls `Wire`, establishes every
route's caller with `Authenticator` and serves `Routes` beside the API's
router. A job and a worker build the same `Deps`, and a worker of one of
those queues runs its `<Worker>Queue` and calls no `NewWorkers`. The
scaffolded implementation's `NewWiring` names the endpoint, which an app
reads from its config:

```go
func NewWiring(deps api.Deps) (api.Wiring, error) {
	return api.Wiring{
		Agents:   agents.Options{Endpoint: deps.Config.AgentEndpoint, Tools: tools},
		Notifier: notify.Options{Replies: replies},
	}, nil
}
```

An app that builds a part itself puts it in `Deps` before `Wire` runs, or
mounts routes of its own beside the generated ones. Over a database that
lists `sqlite` first the generated server wires the same parts over the
SQLite file (#717): `Wire`, `Authenticator`, `Routes` and each
`<Worker>Queue` take an `*orm.SQLiteDatabase`, and a worker claims its
queue on the file, which has no drain slots or next due time (D145).

`Authenticator` holds a run's call of any route of the API to the run's
autonomy by the route's operation: the generated wiring maps each route
to its operation and its `@autonomy` (`AuthenticatorOptions.OperationOf`,
#612).

## In Rust

The Rust HTTP runtime's `orm::agents` is the same dispatcher, on Postgres
(D193). The Postgres definition of a generated Rust types crate carries
each table's `@agents` part, so `Agents::new` finds the definitions, the
runs, the policies, the approvals and the controls by itself, and the
crate re-exports the module. The notifier takes the dispatcher's reply
actions and its requests queue, so it is built after the dispatcher, and
the dispatcher is given the notifier and the inbound path once they are:

```rust
use superschematic_http_runtime::orm::agents::{AgentTool, Agents, OperationClass};

let requests = QueueDefinition::parse(queues::AGENT_RUN_REQUEST_QUEUE)?;
let agents = Agents::new(orm::postgres::tables(pool.clone()), requests.clone(), "http://localhost:8080/api/agents")?
    .with_providers(deps.providers.clone())
    .with_tool("read_task", AgentTool::new("Reads a task.", schema, OperationClass::Read, Arc::new(ReadTask)))
    .with_search(SearchOptions::default());
let [(approve, approve_action), (deny, deny_action)] = agents.reply_actions();
let notifier = Notifier::new(orm::postgres::tables(pool.clone()), dispatch)?
    .with_reply("approval.requested", approve, approve_action)
    .with_reply("approval.requested", deny, deny_action)
    .with_agents(requests);
let inbound = Inbound::new(orm::postgres::tables(pool.clone()), notifier.clone(), runs)?
    .with_approval(agents.send_approval());
agents.set_notifier(notifier.clone());
agents.set_inbound(inbound.clone());

// The agent routes, ahead of the API's router, and the MCP endpoint's gate.
let router = agents.routes(Some(authenticator.clone())).merge(api_router);
let mcp = EndpointOptions::default().with_call_gate(agents.mcp_gate());
// The requests queue's worker.
run_worker(agents.worker_queue(), move |message| { let agents = agents.clone(); async move { Ok(agents.handle(message).await?) } }, options, shutdown).await?;
```

A tool of the app is an `AgentToolRun`, given the repositories of a
transaction that act as the run's principal. A run's token resolves
through `principal_of`, or `authenticator(inner)` on the API's own routes.
The MCP tool records of a generated Rust router carry each operation's
`@autonomy`, which `mcp_gate` holds an agent run's call to once it is the
router's MCP endpoint's call gate. The API's own routes hold a run's
call the same way through `route_gate()`, which a generated router checks
by each route's `@autonomy` (`RouterOptions.route_gate`, #622); a request
the MCP endpoint already gated is not gated twice. A generated Rust server builds the
dispatcher into its `Deps`, then the notifier and the inbound path, which
take its reply actions, its queue and its send approval, mounts the agent
routes, passes `mcp_gate` as its MCP endpoint's call gate and `route_gate`
as its router's, and runs a
`@worker` of the requests queue or of the `@runRequests` queue through
`handle` (#622); the implementation names the endpoint and adds its tools
in `Wire::agent_endpoint` and `Wire::agents` ([the generated Rust server's
wiring](/superschematic/guides/api-routes/#the-generated-rust-servers-wiring)). The sandbox's side is
`providers::run_agent_instance`, under the runtime's `http-client`
feature. The agent routes run each call's work in a task of its own, so a
run cancelled while its turn runs, by a pause or a budget's cap, does not
leave the work half done when its connection closes.

On SQLite (#618) `Agents::new` takes `orm::sqlite::tables(database)`, as
the notifier and the inbound path do. A run's token is a grant the SQLite
grants' authenticator admits for the dispatcher alone, as the Postgres one
does; a run's Lease, Retries and status run through the behaviors' core
in a transaction of the file; the definitions keep their rows and
`_version`, which a run records, and their history is the SQLite DDL's
triggers'; the `search` tool reads the FTS5 index (D186); and
`worker_queue()` claims the requests on the file. A tool of the app, an
`AgentToolRun`, and an `AskThread`, a `FollowUp` and an `OnReturn` are
given `orm::store::TxRepositories`, the repositories of the transaction on
either dialect, whose statements answer at once on SQLite. A generated
Rust server over a database that lists `sqlite` first builds the
dispatcher over the file, and its requests' worker claims there (#725).

## Execution modes: ACP and zero-backchannel remote bodies (#930)

`@agents("definitions")` and `@agents("runs")` carry optional execution mode
and lifecycle fields:

| Field | Type | Purpose |
| --- | --- | --- |
| `executionMode` | `"turn-loop" \| "acp-session" \| "remote-body"` | Selects the execution topology; defaults to `"turn-loop"` (D158). |
| `idleShutdownSeconds` | `Generic.Int64` | Inactivity timeout in seconds before an ACP session or remote body self-reaps cleanly. |
| `maxLifetimeSeconds` | `Generic.Int64` | Hard substrate-level TTL backstop (e.g. Kubernetes `activeDeadlineSeconds`). Mandatory for `"remote-body"` mode and refused when unset or non-positive. |
| `singleInstance` | `boolean` | When true, concurrent launches for the same `agentId` converge to a single live remote body. |

### ACP stdio bridge (`acp-session`)

To run off-the-shelf ACP-compliant coding or work agents (`claude-code-acp`,
`goose acp`, custom Rust/TS agents) against the API's generated `POST /api/mcp`
endpoint with `@autonomy` gates intact, use the ACP stdio bridge runner:

- TypeScript: `@superschematic/http-runtime/acp` (`runAcpSession`)
- Go: `runtime/http/go/providers` (`RunACPSession`)
- Rust: `superschematic_http_runtime::providers` (`run_acp_session`)

The bridge performs explicit `initialize` protocol negotiation (fail-closed),
opens `session/new` wired to `POST /api/mcp` with the run's scoped grant bearer
token, streams `session/update` tool calls and results into redacted transcript
entries, forwards `session/cancel` with synthetic cancelled `toolResult` frames
for any in-flight tool calls (preserving resumable session history), enforces
strict process-group containment (`detached` / `Setpgid` / `setsid` + `killpg`
SIGKILL on every exit path), and caps captured stdout/stderr to `maxOutputBytes`.

### Zero-backchannel remote bodies (`remote-body`)

For long-lived conversational or branch-scoped agents running on Kubernetes,
VMs, or remote hosts without maintaining an inbound substrate control plane:

- Configure a `remote-launcher` provider (`RemoteAgentLauncher`) via `@providers`.
- Dispatch performs a single idempotent one-way `launch(spec)` handoff: the
  dispatcher never polls `status()`, never calls a substrate `cancel()` RPC,
  and never persists raw bootstrap secrets in DB rows or provider state.
- Availability flows through `Presence` heartbeats (an abrupt kill clears
  availability within `ttlMs`), graceful shutdown flows through `Lease`
  directives (`stop`) plus immediate server-side grant revocation, and an
  independent inactivity timer self-reaps after `idleShutdownSeconds` backed by
  the mandatory substrate `maxLifetimeSeconds` TTL.
- Use `runRemoteBodyTether` (TS), `RunRemoteBodyTether` (Go), or
  `run_remote_body_tether` (Rust) inside the remote body process to run the
  Presence + Lease + idle self-reap loop.
