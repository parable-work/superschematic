---
title: Simulate Behavior changes
description: Run a sequence of commands in memory, inspect a veto, and compare the same callers and clock under two Behavior configurations.
sidebar:
  order: 4.71
---

Would a shorter lease let a second worker acquire the job? Save both
workers' commands, including their times, in a scenario. Run it on the
reference Rust host, then change the lease length and compare outcomes.

## Run the examples

From a repository checkout, build the CLI and simulator. If you already
have the CLI, `make simulator` builds just the Rust runner.

```sh
make cli simulator
fixtures=runtime/engine/rust/rules-testkit/examples
bin/superschematic simulate "$fixtures/lease.json" --explain
bin/superschematic simulate "$fixtures/lease.json" --against "$fixtures/lease-shorter.json"
```

The first run exits 0. Alice takes a three-second lease at 1,000 ms.
At 3,500 ms Bob receives `held_by_another`. The worker expires Alice's
lease at 4,000 ms.

The comparison exits **1** because the second configuration changes the
outcomes. With a two-second lease Alice's deadline falls at 3,000 ms.
Bob's acquire succeeds, and the worker finds nothing due at 4,000 ms.
Inspect `differences` in the JSON report for the affected steps.

Try the other scenarios with the same runner.

```sh
bin/superschematic simulate "$fixtures/timers.json" --against "$fixtures/timers-later.json"
bin/superschematic simulate examples/engine-jobs/claim.json --explain
```

In the first case a comment emits a mention event while the original
response deadline stays armed. Changing the delay changes when Workflow
escalates the ticket. In the second, a [declarative Behavior](/superschematic/reference/declarative-behaviors/)
acquires a lease, transitions a job and reserves budget in one operation.
The scenario checks that a budget veto leaves the job queued with no new
deadline.

The same examples directory contains more scenarios. Each file
includes the expected results, so a change in behavior fails the run.

| Scenario | What to watch |
| --- | --- |
| [`service-clock.json`](/superschematic/guides/service-clock/) | A pause, holiday and daylight saving weekend move the breach time. |
| [`checklist.json`](/superschematic/guides/checklist/) | An edit invalidates QA while the release notes stay checked. |
| `checklist-timer.json` | A timer changes the named Workflow state and invalidates a check on that field. |
| [`evidence.json`](/superschematic/guides/evidence/) | Publication requires another review after a cited source changes. |
| [`reminders.json`](/superschematic/reference/declarative-behaviors/#typed-events-and-deadlines) | A command can replace a reminder or cancel delivery. |
| [`waitlist.json`](/superschematic/guides/waitlist/) | The first offer expires and the second customer accepts the released unit. |
| [`effective-dates.json`](/superschematic/guides/effective-dates/) | A correction changes the current price while the original version stays readable. |
| [`formulas.json`](/superschematic/guides/formulas/) | A chain of formulas settles in one call and stops where a value did not move. |
| [`ordered.json`](/superschematic/guides/ordered/) | A move writes one row, and an arrange writes the fewest. |
| [`external-action.json`](/superschematic/guides/external-action/) | A worker confirms a lost acknowledgment by checking the provider. |

## Write a scenario

Save the following as `job.json` and run `superschematic simulate job.json`.
A scenario uses the core's JSON types. Each entry in `types` is a
`TypeSpec`, with the Behavior uses in the order the core checks them.
Use `fields` for the type's own field definitions when a rule needs them.
For custom Behaviors, put the complete declaration documents in an
optional top-level `declarations` array.

```json
{
  "types": [
    { "name": "Job", "uses": [{ "behavior": "Lease", "config": { "ttlMs": 3000 } }] }
  ],
  "callers": {
    "alice": { "subject": "worker-1" },
    "bob": { "subject": "worker-2", "permissions": [] }
  },
  "steps": [
    {
      "type": "Job", "caller": "alice", "now": 0,
      "action": { "kind": "create", "id": "j1" }
    },
    {
      "type": "Job", "caller": "alice", "now": 1000,
      "action": { "kind": "operation", "key": "j1", "useId": "Lease", "operation": "acquire" },
      "expect": { "result": { "token": 1, "expiresAt": 4000 } }
    },
    {
      "type": "Job", "caller": "bob", "now": 3500,
      "action": { "kind": "operation", "key": "j1", "useId": "Lease", "operation": "acquire" },
      "expect": { "refusal": { "details": { "vetoCode": "held_by_another" } }, "rows": [] }
    }
  ]
}
```

Each step names an entry in `callers` and supplies `now` in epoch
milliseconds. Times may stay the same or increase. For a use on a type,
`useId` is the Behavior's name. For a use with `"anchor": { "field": "status" }`,
`useId` is `status`. Put operation arguments in `action.params` and
preconditions on the step, for example `"preconditions": { "Lease": { "token": 1 } }`.

| Action kind | What to supply |
| --- | --- |
| `create` | Optional `id`, `own` fields and `params` by use ID |
| `update` | Row `key` and a merge `patch` or `listOps` |
| `delete`, `read` | Row `key` |
| `operation` | Row `key`, `useId`, `operation` and optional `params` |
| `tableOperation` | `useId`, `operation` and optional `params` |
| `signal` | Row `key`, `useId`, signal `name` and optional `data` |
| `runDue`, `runChanges` | Only the action kind. Omit the step's `type` and `preconditions` |

Moving the clock alone runs no background work. A step such as
`{"caller":"bob","now":4000,"action":{"kind":"runDue"}}` runs the host's
due deadlines in order. `runChanges` processes the queued row changes,
up to 1,024 per step. Both return a `commands` list with an `outcome`
per command. `pendingChanges` gives the remaining queue length. On a
`runChanges` command, `queuedBy` points to the one-based index of the
earlier command in the batch that queued it. A null value marks a change
already pending at the start of this step. If the batch hits its limit
with more work pending, the step fails unless it explicitly expects
`"limitReached": true`. Follow `queuedBy` back through the batch to
investigate a reaction loop.

## Check the report

The runner writes a JSON report to standard output. Each numbered
entry in `steps` includes its input and `outcome`. Look at `row` for the
target row after the command, `result` for its return value or computed
read fields, and `rows`, `subRows`, `deadlines` and `events` for committed
effects. A veto includes `refusal.details` with the Behavior, action,
reason and any veto code and details. Add `--explain` to see the caller
and, for a typed command, the configured uses and previous row. Successful
typed commands also show the locks the host held. For a declarative
operation, `rulePath` points to its rules in the input and `rules` shows
the operation as declared.

Omitting `expect` requires success. A refusal must be explicit, including
inside `commands`. Objects in `expect` check just the listed keys,
recursively. Arrays check length and order, and scalar values must
match exactly. An absent field differs from a JSON null. Failed
expectations appear in `failures` and later steps still run.

A file passed to `--against` supplies a replacement `types` array and
optionally a replacement `declarations` array. Both runs start empty and
use the original callers, steps and times. Expectations check the original
run. `differences` gives the `before` and `after` outcomes of changed
steps. Configuration and diagnostic details alone do not count as changes.

The runner exits 0 when all checks pass, 1 for any failed expectation
or changed outcome, and 2 for invalid input. You can also run
`bin/superschematic-simulate` directly with the same arguments.

Each run defines and publishes its types in a fresh `MemoryHost`. It
executes the core's Behavior rules without connecting to a database or
delivering events. Application authorization, storage constraints and
migration of existing data remain outside this check.
