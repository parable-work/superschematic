# Hand-written scenarios

Cases of the core's behaviors that the engine recorded none of, written by
hand in the recorded format (`../../scenarios/README.md`), which
`superschematic-rules-testkit` reads and replays as it replays the engine's
recordings. D103 makes the recordings the specification; a behavior's
upgrade that the engine does not run (D104) gets its cases here, since no
engine answered them. These files are never re-recorded: no recorder
writes them, and `test/corpus.test.ts` does not list them.

- `core-workflow-principals.json` (D104, step 1): who makes a Workflow
  transition (`by`, and the `overridePermission` past it), a move to the
  state a row is in answered as no change (`repeat: "unchanged"`), and the
  state a caller read (`from`), which an engine type refuses; and a state
  a transition leaves that has an outcome (`finished`, D113), a row
  leaving it and entering it again, with its define refusals, which an
  engine type refuses too.
- `core-freezes-and-sign-offs.json` (D104, step 2): Constants' fields that
  move one way (`oneWay`: booleans, numbers and date-times, up and down,
  the permission past it, a value cleared and a create), who may change a
  field a StateRules state freezes (`by`), and Approvals' gates whose
  sign-offs a change of chosen fields consumes (`resetOn`) and that pin the
  version their signer read (`pinned`, and a `version` on a gate that is
  not pinned), with each one's define refusals. An engine type refuses each.
- `core-retries-waits.json` (D104, step 2): Retries' attempts that wait
  (a class's `backoff`, and `retryInto`, `then`, `giveUpAfterMs`, `window`
  and `keyField`; `then`'s move armed again at a status's entry, held by
  another principal's active lease and by the window), Lease's acquire
  while a row backs off, and Lease's
  fencing token presented as the command's precondition on a table
  (`token_required`, `token_stale`), its expiry a deadline; with each one's
  define refusals. An engine type refuses each.
- `core-periods-and-presence.json` (D104, step 2): Budget's meters that
  start again at each period (`reset`: hourly, daily, weekly, monthly and
  `{ everyMs }`, in UTC), count a rolling window (`window: "rolling"`) and
  take the usage a provider reports (`observe`, `observePermission`), with
  setLimit refused for a meter whose limit an own field holds; and
  Presence's `ttlByState`, the deadline a beat and a transition arm by the
  row's state, its miss falling due as a deadline; with each one's define
  refusals. An engine type refuses each.
- `core-seats.json` (D104, step 3): Seats' seats, takes and leaves, a full
  seat refused and displaced, a field's subject seated and an update of the
  field held to the seat's `max`, and `by` naming a seat on a Workflow
  transition and a StateRules state, with `overridePermission`; with each
  one's define refusals.
- `core-reconcile.json` (D104, step 3): Reconcile's observations and the
  fewest transitions they move a Workflow field along, an older one, drift
  on a refused step and with no path, other uses' guards holding each
  step, the stale deadline to unreachable and back, and each one's define
  refusals. Its Workflow and Reconcile are anchored on fields (`field`).
  No engine implements either.
- `core-schedules.json` (D104, step 3): Schedules' named schedules on a
  row: setSchedule after a delay, at an interval and on a cron line in a
  time zone, bounded by minMs and maxMs and held to max, a repeat answered
  unchanged and a live name replaced, a replace and a finished name set
  again counting the name's runs on; a due one firing once on the runner,
  its event run, an overdue every at the next point of its grid and an
  after finishing; a cron line's spring gap, its first minute among it,
  and autumn fold in America/New_York and Europe/London, and a schedule
  set just before the repeated hour; pause, resume past its time and
  cancel; reportRun's outcomes, an older run, no_run, the retry outcome
  trying a run again as its next attempt, an after revived for it, and a
  late report of an earlier attempt or of a replaced schedule's run;
  endOn through a transition and through a raw write of the status its
  change queue carries; max, the finished schedules beyond it pruned, and a
  new version's narrower config; with each one's define refusals. No
  engine implements Schedules.
- `core-pool.json` (D104, step 3): Pool's members, each open, near its
  limit or out until a time: `pick`, an operation of the table as a whole,
  through each tier (the open members `prefer` keeps, then its near ones,
  then the other open and near ones, by `order` and then the key), with
  `match`, `prefer` and `exclude`, a null member of `match` the members
  whose field holds no value, and with none open, its `until`;
  `markOut` with and without `until`, the later kept and a repeat answered
  unchanged; `reportRoom` before and after `outUntil`, with and without
  room, near and back; the recheck's deadline at `outUntil`, its fire's
  event `recheck` and its arming again every `recheckAfterMs`; a member
  whose Budget meter has no room counted out through the contract Capacity
  until its period rolls over or a provider's figure lapses; each refusal;
  and each one's define refusals. No engine implements Pool. A call of the
  table as a whole is the engine's `instances.invokeSchema` (`args: [type,
  operation, params]`), which the replayer runs as a command without a row
  on the one use whose behavior declares the operation on the table, and
  a transcript writes as a `command` step that names no row.
- `core-recurrence.json` (#601): Recurrence on a table: a weekly calendar
  rule in America/New_York planned to the horizon across the change of
  the clocks, a due date moved off a holiday of the row's calendar (a row
  of another type the plan reads); the open, remind, due, overdue and
  plan deadlines on the runner, each fire's events (`opened`, `reminded`,
  `due`, `missed`), a late fire raising a due and a miss together;
  `complete` with `completedBy` and its repeat, `skip`, `moveOne` and
  `listOccurrences`, with the permissions and vetoes; an afterDone
  recurrence dated from a missed due and from a late completion, and a
  rule change that keeps the open occurrence; a relative recurrence read
  through its relation, planned when the horizon reaches it, dated again
  by `setRecurrence` with the rule it holds after the target's date moves,
  and planning nothing once the relation is cleared; the define
  refusals; and (#729) a holiday calendar whose weekday rows close Friday
  and Saturday in place of weekendDays, and a create that gives the row
  its recurrence, refused without managePermission and for a rule that is
  no RRULE. No engine implements Recurrence.
- `core-comments-beside.json` (D103, step 4): Comments on a table, every
  write beside the row (D77's primitive 1): a post that moves no version of
  the row and asks no other behavior's guard, so another principal posts
  while one holds the row's lease and its holder posts with no token, a
  precondition presented to a post refused, a moderator's edit of another's
  message and what it replaced; code blocks held to their lines and their
  path, the config's kinds and its longest body, an attachment block, a
  retry by clientId, the edit window; and the config members a table's
  Comments waits for, refused at define. The engine's recordings
  (`core-comments.json`) hold the rest of batch 1.
- `core-aliased.json` (D147): Aliased's names on a table, anchored on a
  field whose value a create gives (`fromCreate`): a name another row
  holds, as its name or an alias, in its normalized form (`lower`, or
  `slug`), refused in a create, a rename and an addAlias with that row's
  key; rename keeping the old name as an alias; addAlias and removeAlias,
  a removed alias taken by another row; `resolve`, a call of the table as
  a whole; a delete that frees the row's names; and the define refusals.
  No engine implements Aliased.
- `core-bundles.json` (D103, step 5): the core's bundles, each a table
  whose uses are the parts the loader expands the bundle into, which
  `loader`'s `TestBundleScenariosAreTheLoadersParts` holds the
  defines to. Reservation: a booking's hold of its room's time as it
  enters held, Payments holding booked until it is paid, the commit, a
  second hold of the time unavailable, the Timers deadline that expires a
  hold and lets the time go, and a cancellation. Barrier: Rollups' gate,
  which holds a caller without the release permission until every agent
  is ready, and its exemptions, which let the deadline's release at the
  timeout and a go-ahead by the permission's holder through before then;
  a release once every agent is ready; and a cancelled rollout's
  deadline skipped. Mailbox: the
  sender's moves by `createdBy`, the taker's permission and lease, the
  token presented with the move to taken, StateRules' freeze, the
  lease's expiry back to queued and a send. Assignment: one seat of one
  subject, a take refused while it is full, `seat:assignee` on the
  Workflow, and an assign of another. No engine implements a bundle.
- `core-workflow-named.json` (#817): a Workflow bound to a table of named
  states (`named`): an Issue's status and its relation `state` to a
  TeamState, each a named state of one team whose `category` is one of the
  Workflow's states. A transition to a named state moves the status to its
  category, under the transition's permission, and sets the relation in
  the same command; a move between two named states of one category sets
  the relation alone, asking no permission and leaving the status and when
  it was entered; `to` alone takes the category's first named state by
  `order`, or none; another team's named state, a key no named state has
  and a `to` that is not the state's category are refused; and a create
  may name a named state of the initial state's category, and one that
  names a named state of another category is refused
  (`named_state_not_initial`), whether or not a transition leads there. The
  relations are the engine's Links, which the replay reads as a table's
  relations. No engine implements named states.
- `core-reactions-set.json` (#818): a Reactions rule's
  `then.set`: own fields of the row itself set to a literal, to null and
  to a field of the row, the row's own rule hearing that write from its
  change queue, and a set that leaves the fields as they are writing
  nothing; fields of the row a `link` points at set with fields of the row
  the rule heard, in the change command of that row, the target's own rule
  hearing the write, and a StateRules state that freezes a field vetoing
  the update, which leaves the target and lets the rule's other set stand;
  an anyTerminal rule setting a field to one of the linking row it heard;
  a `then` that moves and sets as one step (#1253), on the row itself and
  through a `link`, into a state that requires one of the fields and
  freezes another, and a target whose move a guard vetoes, or with no
  transition to the state, keeping its fields;
  a completed cycle handing each of its unfinished issues to the next
  cycle of its team by week (`each` with `unfinished`, `{ next }`), each an
  update of its own, and the last cycle handing them to none; and the
  define refusals, a `then` that neither moves nor sets, a `then` with
  `each` that moves and a `{ next }` of a field that is no relation among
  them. The relations are the engine's
  Links, which the replay reads as a table's relations. No engine ran a
  set.
- `core-declarative.json` (D103, step 5): the declarative vocabulary over
  test.Votes, a behavior whose declaration states its rules and which no
  Rust implements (`../declarations/test.Votes.behavior.json`): a vote that
  upserts the caller's row of a sub-table, its parameter held to the
  config's maxScore; fields derived from the rows as a count, a sum, an
  average, a highest, a lowest and a filtered count; guards over the row,
  the Workflow's status and the caller; a counter; an operation's move;
  two reactions heard from the change queue; the field rules Constants
  and StateRules have; and the define refusals. Its `declarations` lists
  the declaration files, from this directory, which the replay hands the
  core and the transcript holds whole. The acme example keeps acme.Rating's
  cases the same way (`examples/acme-schematic/testdata/rules/acme-rating.json`),
  whose transcript is `../acme-rating.transcript.json`.

- `core-fulfillment.json` combines a price change on a business date,
  an expiring offer for the only unit in stock and a shipment whose
  acknowledgment is lost. The second claimant accepts the unit and
  the worker confirms the shipment by its original provider key.
- `core-timers-write.json` (#813): Timers' write start, a deadline due
  afterMs after the last command that wrote the row: the create, an
  update and a transition each starting it again, an idle row moved by
  its fire, which starts it nothing again, nor does the fire's move heard
  from the change queue, while the next write does; a raw write of the
  status heard behind the creates' own changes, starting it from the
  write's time; Timers' own snooze and reset keeping theirs; and a
  message of Comments, a write beside the row, starting nothing. The
  engine had no write start.
- `core-formulas.json` (#1312, #1313): Formulas' computed fields: a new
  row stale down its chain, `pending`'s items in dependency order with what
  each awaits and the basis, a `settle` that takes the chain in one call, a
  value for a field that awaits another skipped, a caller's write of a
  formula field refused, a basis that moved vetoed, a field whose input
  settled to the value it held left fresh, a failed function failing the
  field that reads it, `staleFormulas`, an operation of the type as a
  whole, a page at a time and with `all`, a list filtered on `hasStale`,
  the permission, and each define refusal. An override (#1319): a write
  over an `overridable` field held and named in `overridden`, a `settle`
  skipping it, what reads it computed from the written value, a write of
  no value, `recompute` giving the field back, and a write over a field
  not marked refused. Inputs beyond the row (#1315): a path through a
  to-one relation, a folded set, a set handed as rows and a set whose
  `where` holds `ne` and `gt` beside a bare equality; a line's write that
  crosses a test, heard by the order it points at when the runner runs
  the line's change, and one that stays on its side; a row a path
  reaches, judged at the next read; a deleted line; an order with no
  customer and no lines; and the define refusals of a `where`'s tests. A
  set past its bound is not here: reaching it takes 1,001 rows. A lookup
  (#1315): a row of another type found by its unique key, no key and no
  row read as none, and the row's create, write, move to another key and
  delete heard by the rows that hold the key. The row before (#1315): a
  running total over an Ordered field, in its order and within its group,
  a row that waits left out of `staleFormulas`, a settle, a move and a
  delete heard by the row after, and an error passed on. A set's `or`, a
  `where`'s path through a to-one relation, and its tests of a date and
  of a date-time (#1315). Each with its define refusals. No engine
  implements Formulas.
- `core-ordered.json` (#1316): Ordered's position on a table's field: a
  create at the end of its group, each value of `within` a group and the
  rows that hold none another; `moveBefore`, `moveAfter`, `moveToStart`
  and `moveToEnd`, each writing the one row, and a move that leaves its
  row where it is, which writes nothing; a move refused beside a row of
  another group, beside the row itself and beside no row; a caller's
  write of the position, in an update and in a create, and its `place`,
  refused; `arrange`, an operation of the type as a whole, giving new
  positions to the fewest rows and none to rows in the order they have,
  held to a group, every row of it and no other; an update that changes
  `within`, which puts the row at the end of the group it joins; a delete,
  which leaves its group's ends; a table with no `within`, one order;
  `within` held while the table has rows; and each define refusal. No
  engine implements Ordered.
- `core-tree.json` (#1360): Tree on a type whose link `parent` points at the
  type itself: rows made under one another in Ordered's order; `moveTo`
  under a row below it refused, beside a row of the new parent, last, and
  where the row already is, which writes nothing; `ancestors`, and `subtree`
  a page at a time and one level down; `copy` with what is below and to the
  top beside a row; a move under no row, beside a row of another parent and
  beside two; a delete that takes the rows below along; `maxDepth` and
  `maxRows`, and a type with no order and no label; and each define refusal.
  A type here keeps no deleted row, so a restore, a purge and the trash are
  in `rules-behaviors/tests/tree.rs`. No engine implements Tree.
- `core-revisions-fold.json` (#1360): Revisions' `fold` and `keep`: changes
  that follow each other in one revision, with each who made them, and what
  ends it (a pause, a name, a proposal, an approval, a restore);
  `nameRevision`, the same name again and none; `listRevisions` from either
  end, of the named ones and without data; `restoreRevision` of a whole
  revision, of one field and of what the row already holds; evidence that
  names a revision another row still writes, refused; and the deadline of
  `keep`, which deletes a revision whose days are over and never the latest,
  a named one or one a proposal of the row cites. The fields a restore
  leaves alone are in `rules-behaviors/tests/revisions.rs`. No engine
  implements either.
- `core-leased-rows.json` (#1260): who works on a leased row: a seat of
  Seats with `acquireOnly`, which keeps the row's lease for the subjects
  seated in it while it seats anyone, a `fromField`'s among them, and lets
  anyone acquire while it is empty; and Lease's `exemptCallers`, which lets
  Retries' `then` move a row another principal holds while that principal's
  lease stays as it was, and holds another caller's move; the named state a
  transition writes passing with it there and under `exempt`, while an update
  by the same caller is held; and each define refusal. No engine implements
  either.

Constants and StateRules are declarative behaviors of the core itself
(step 5's question): their registered declarations state rules that read
the use's config, and the files that compose them replay on the core that
runs them from those declarations.

A step's answer holds what the replayer compares: a record's id, `data`
and `behaviors`, an operation's result, an event's kind and change, and a
refusal whole (its class, code, message and details), in the core's words.
What only the engine's store answers (sequence numbers, versions,
timestamps, the schema document a define echoes back) is left out. A
behavior entry that names a `field` (`{ "name": "Reconcile", "field":
"observed", "config": { ... } }`, the IR's `BehaviorRef.field`) is a use
anchored on that field, whose owned fields a record holds under the
field's name (`behaviors.observed`); one without is anchored on the type.
A write of such a field is the core's to refuse, by its rule `owned`,
and the replayer hands the core a write whose refusal names that rule
alone; any other write a store's own-field validation refuses is left
out.
A step may carry `events`, the events its command, or every command a
`runner.runDue` ran, wrote about rows, in order, each `{ schema, id, use,
kind, at, payload }` (D104). The replayer compares them for every step of
every file, the recordings' too; a step without the member wrote none.
A test behavior a file composes is the test kit's fixture
(`runtime/engine/rust/rules-testkit/src/fixtures.rs`), registered for the file by its name.

`runtime/engine/rust/rules-testkit/tests/workflow_principals_scenarios.rs`,
`runtime/engine/rust/rules-testkit/tests/freezes_and_sign_offs_scenarios.rs`,
`runtime/engine/rust/rules-testkit/tests/retries_waits_scenarios.rs`,
`runtime/engine/rust/rules-testkit/tests/periods_and_presence_scenarios.rs`,
`runtime/engine/rust/rules-testkit/tests/seats_scenarios.rs`,
`runtime/engine/rust/rules-testkit/tests/leased_rows_scenarios.rs`,
`runtime/engine/rust/rules-testkit/tests/reconcile_scenarios.rs`,
`runtime/engine/rust/rules-testkit/tests/schedules_scenarios.rs`,
`runtime/engine/rust/rules-testkit/tests/pool_scenarios.rs`,
`runtime/engine/rust/rules-testkit/tests/recurrence_scenarios.rs`,
`runtime/engine/rust/rules-testkit/tests/aliased_scenarios.rs`,
`runtime/engine/rust/rules-testkit/tests/bundles_scenarios.rs`,
`runtime/engine/rust/rules-testkit/tests/declarative_scenarios.rs`,
`runtime/engine/rust/rules-testkit/tests/timers_write_scenarios.rs`,
`runtime/engine/rust/rules-testkit/tests/reactions_set_scenarios.rs`,
`runtime/engine/rust/rules-testkit/tests/formulas_scenarios.rs`,
`runtime/engine/rust/rules-testkit/tests/ordered_scenarios.rs` and
`runtime/engine/rust/rules-testkit/tests/comments_scenarios.rs` replay each file on
the reference host, and `runtime/engine/rust/rules-testkit/tests/transcript.rs` writes each
one's transcript to `../<name>.transcript.json` with
`hand_written_transcript`, which also holds each command's row version
after the step (`expect.version`), so an adapter holds a command that
writes nothing to leaving the row's `_version` where it was, and a raw
write to moving it on by one, as `@optimistic`'s trigger does; and each
command's events (`expect.events`), which an adapter reads back from its
event queues after the step. Rewrite the transcript after changing a file:

```
UPDATE_TRANSCRIPTS=1 cargo test -p superschematic-rules-testkit --test transcript
```
