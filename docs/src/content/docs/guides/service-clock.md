---
title: Count staffed time with ServiceClock
description: Pause a ticket's response clock during customer waits, account for holidays and time zones, and send one warning and one breach event per cycle.
---

A ticket arrives at 16:30 on Friday, March 6, 2026 in New York. Support
owes the customer two staffed hours. The team works weekdays from 09:00
to 17:00 and takes Monday off. Friday contributes 30 minutes. The
remaining 90 minutes put the deadline at **10:30 on Tuesday**, even
though daylight saving time starts over the weekend.

If the agent waits for the customer from 09:00 to 09:30 on Tuesday,
the deadline moves to **11:00**. A wait over the weekend costs no staffed
minutes. The clock follows the ticket's Workflow, so the transition to
`waiting` and the pause commit together.

## Add a clock to a table

```ts
import { Identity } from "superscalar";
import { AutoGenerate, ServiceClock, Workflow, key } from "@superschematic/db";

export abstract class Ticket implements ServiceClock<Ticket, {
  active: ["open"];
  paused: ["waiting"];
  stopped: ["resolved"];
  targetMs: 7200000;
  warningMs: 3600000;
  timeZone: "America/New_York";
  calendarVersion: "east-1";
  hours: {
    mon: [["09:00", "17:00"]];
    tue: [["09:00", "17:00"]];
    wed: [["09:00", "17:00"]];
    thu: [["09:00", "17:00"]];
    fri: [["09:00", "17:00"]];
  };
  holidays: ["2026-03-09"];
  permission: "ticket.clock";
}> {
  @key
  id: AutoGenerate<Identity.UUID>;
  status: Workflow<{
    states: ["open", "waiting", "resolved"];
    transitions: [
      { from: "open"; to: "waiting" },
      { from: "waiting"; to: "open" },
      { from: "open"; to: "resolved" },
      { from: "resolved"; to: "open" }
    ];
  }>;
}
```

Assign every Workflow state to exactly one phase. If the table has
several Workflows, set `status` to the field name of the one to follow.

| Phase | Effect |
| --- | --- |
| `active` | Count staffed milliseconds. Moving between active states keeps the same clock. |
| `paused` | Keep elapsed time and cancel pending deadlines. Resuming spends only the remaining staffed time. |
| `stopped` | Freeze the completed cycle. Leaving this phase starts a new cycle with zero elapsed time and new thresholds. |

The first cycle starts at one. A ticket created in a stopped state shows
cycle zero until it leaves that state. Adding ServiceClock to a table
doesn't infer elapsed time from past transitions. Existing tickets show
cycle zero until the clock processes a write in an active or paused state.

Each cycle stores its target, optional warning, calendar version, weekly
hours, holidays and time zone. Editing the calendar or thresholds takes
effect on the next cycle, including when the current cycle is paused.
Choose a new `calendarVersion` for each revision so event handlers can
identify the policy. Changing the Workflow binding or assigning states
to different phases requires an empty table.

Use the same local time intervals as Calendar. You can split a shift
around a lunch break, for example `[["09:00", "12:00"], ["13:00", "17:00"]]`.
Each interval includes its opening and excludes its closing. Use `24:00`
for midnight at the end of a day. An omitted day and a holiday are
closed. An hour skipped in spring contributes no time. Both passes
through a repeated hour in fall count.

## Read and notify

Call `getServiceClock` with empty parameters. The optional `permission`
controls this read. The Workflow's own transition rules control who can
pause, resume or close the clock. A read returns the cycle, phase
(`state`), `calendarVersion`, `targetMs`, `elapsedMs`, `warned` and
`breached`. Times such as `activeSince`, `warningAt` and `dueAt` are epoch
milliseconds. A read never emits events.

Set `warningMs` to the staffed time elapsed **since the cycle began** at
which to warn. It must be positive and less than `targetMs`. Run the
Behavior worker and route `ServiceClock.warning` and
`ServiceClock.breach` through [event sinks](/superschematic/reference/event-sinks/).
The payload carries `cycle`, `calendarVersion`, `thresholdMs`, the instant
the threshold was reached (`dueAt`) and the command time (`firedAt`).

The clock records each event at most once per cycle. If the worker is
late, a transition that closes the ticket still records any thresholds
already reached, warning first. Delivery can retry. Deduplicate
notifications by ticket ID, cycle and event kind. Reaching the target
leaves the Workflow state unchanged.

The clock runs on while a row is soft-deleted, and tells nothing. A
restore arms the warning and the breach again, and one already reached is
told once, at once.

## Replay the example

From the repository root, run the fixture against the in-memory host.

```sh
make simulator
superschematic simulate runtime/engine/rust/rules-testkit/examples/service-clock.json --explain
```

The scenario checks both original deadlines, pauses at 09:00, resumes at
09:30 and checks the warning at 10:00 and the breach at 11:00. A second
worker pass finds no due work.
