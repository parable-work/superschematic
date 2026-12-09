// Type test, checked by `bun run typecheck` (tsconfig.test.json) and never
// run: @behaviorWorker takes a class, the table, and an optional options
// object, and goes on a class with no members (D103).
import { behaviorWorker } from "@superschematic/api";
import type { BehaviorWorkerOptions, EventSink, EventSinkSource, HostEventSink, OperationEventSink } from "@superschematic/api";

declare abstract class Ticket {
  id: string;
}

@behaviorWorker(Ticket)
export abstract class TicketTimers {}

@behaviorWorker(Ticket, { concurrency: 2, grace: "30s", permissions: ["tickets.escalate"] })
export abstract class BusyTicketTimers {}

const options: BehaviorWorkerOptions = { concurrency: 1 };
@behaviorWorker(Ticket, options)
export abstract class OptionTicketTimers {}

// @ts-expect-error the table is a class, not its name
@behaviorWorker("Ticket")
export abstract class NamedByString {}

// @ts-expect-error a behavior worker runs the table's queues, which the build adds
@behaviorWorker(Ticket, { queue: "TicketDeadline" })
export abstract class NamesAQueue {}

// @ts-expect-error permissions is a list of strings
@behaviorWorker(Ticket, { permissions: "tickets.escalate" })
export abstract class OnePermission {}

export class Methods {
  // @ts-expect-error a class decorator, not a method's
  @behaviorWorker(Ticket)
  run(): void {}
}

// An event sink (#1096) is data: the event's use and kind, one target, and
// a mapping whose sources are event.key, event.at, event.id or one payload
// field by name, with constants the schema writes.
declare abstract class TicketWoke {
  ticket: string;
  schedule: string;
}

const operationSink: OperationEventSink = { use: "Schedules", kind: "run", operation: "TicketActions.statusTransition", map: { id: "event.key" }, constants: { to: "working" } };
const hostSink: HostEventSink = { use: "Schedules", kind: "run", host: "wake", payload: TicketWoke, map: { ticket: "event.key", schedule: "payload.name" } };
const sinks: readonly EventSink[] = [operationSink, hostSink];
const source: EventSinkSource = "event.id";
void [sinks, source];

@behaviorWorker(Ticket, { sinks: [operationSink, hostSink] })
export abstract class SunkTicketEvents {}

// @ts-expect-error a source is a string, not a function of the event
@behaviorWorker(Ticket, { sinks: [{ use: "Schedules", kind: "run", operation: "TicketActions.statusTransition", map: { id: (event: { key: string }) => event.key } }] })
export abstract class ClosureSource {}

// @ts-expect-error a source names the event or one payload field
@behaviorWorker(Ticket, { sinks: [{ use: "Schedules", kind: "run", operation: "TicketActions.statusTransition", map: { id: "row.id" } }] })
export abstract class UnknownSource {}

// @ts-expect-error a sink takes no handler
@behaviorWorker(Ticket, { sinks: [{ use: "Schedules", kind: "run", handle: async () => {} }] })
export abstract class InlineHandler {}

// @ts-expect-error a sink has one target, an operation or a host sink
@behaviorWorker(Ticket, { sinks: [{ use: "Schedules", kind: "run", operation: "TicketActions.statusTransition", host: "wake", payload: TicketWoke }] })
export abstract class TwoTargets {}

// @ts-expect-error a host sink's payload is a class, not its name
@behaviorWorker(Ticket, { sinks: [{ use: "Schedules", kind: "run", host: "wake", payload: "TicketWoke" }] })
export abstract class PayloadByName {}

// @ts-expect-error a constant is a string, a number or a boolean
@behaviorWorker(Ticket, { sinks: [{ use: "Schedules", kind: "run", operation: "TicketActions.statusTransition", constants: { to: ["working"] } }] })
export abstract class ListConstant {}
