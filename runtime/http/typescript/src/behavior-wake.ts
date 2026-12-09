/*
What a committed transaction left a behavior worker, told to the host once
the transaction has committed (#1095).

A table's behaviors keep their work in queues of the application's own
schema: its deadlines', its changes' and its events' (D103, D104). One
worker may drain many schemas of one database, and it learns which queue
has work two ways. The durable one is the database's wake table
(outputs.sql.behaviorWake), which a trigger of each queue table lowers in
the writer's own transaction, so it commits with the message and survives
a crash. The fast one is this hook: OrmOptions.onBehaviorWake is called
after COMMIT with the queues the transaction wrote messages to, so a host
can publish a hint (to Redis, to a bus in memory) that reaches the worker
at once. A hint sent before COMMIT would race the transaction, and one sent
for a transaction that rolled back would wake a worker for nothing, so the
repositories collect while the transaction runs and report only once it
has committed.

The hint is best effort and the table is the fallback: a hook that throws
is logged and the write stands, a process that dies between COMMIT and the
hook sends nothing, and a message written past the repositories' behavior
commands (a raw SQL write, a bulk write, a worker's release of a message)
is in the table and not in the hint.

It imports nothing, so the repositories' runtime (./orm) and the rules
adapter (./rules) both read it, on Postgres, SQLite and D1.
*/

/** What a behavior queue holds: a table's armed deadlines, the writes of its rows its behaviors hear, or the events its behaviors emit. */
export type BehaviorQueueKind = 'deadlines' | 'changes' | 'events';

/**
 * A message of a behavior queue the rules adapter wrote, or whose write it
 * caused, in a command's unit: what RulesHost.onQueued is told once the
 * unit has applied.
 */
export interface QueuedBehaviorMessage {
  /** The queue's table, unquoted, as the layout names it: ticket_deadline_queue. */
  readonly queue: string;
  /** The queue's name, its `@queue` class: TicketDeadline. */
  readonly name: string;
  readonly kind: BehaviorQueueKind;
  /**
   * When the message is due, in epoch milliseconds: the time a deadline
   * was armed to fall due at, which is the due_at its message holds.
   * Absent for a message due when it is written, a change's and an
   * event's, whose due_at is the database's clock at the write.
   */
  readonly dueAt?: number;
}

/** One queue a committed transaction wrote messages to (OrmOptions.onBehaviorWake). */
export interface BehaviorWake {
  /**
   * The schema the queue's table is in: the schema the ORM is bound to
   * (OrmOptions.schema). Absent for an ORM bound to none, which runs on
   * its connection's search_path and does not know it, and on SQLite.
   */
  readonly schema?: string;
  /** The queue's table, the wake table's queue_name: ticket_deadline_queue. */
  readonly queue: string;
  /** The queue's name, its `@queue` class: TicketDeadline. */
  readonly name: string;
  readonly kind: BehaviorQueueKind;
  /**
   * The earliest time a message the transaction wrote to the queue is
   * due, in epoch milliseconds: the earliest deadline it armed. Absent for
   * a queue of changes or of events, whose messages are due when they are
   * written, so due by the time the hook is called.
   */
  readonly dueAt?: number;
}

/**
 * Called once after a transaction of the repositories has committed and
 * its connection is back in the pool, with each behavior queue the
 * transaction wrote messages to, by queue table. It is not called for a
 * transaction that wrote none, that rolled back, or whose COMMIT failed.
 * The repositories await what it returns before the write's own promise
 * resolves, and a hook that throws or rejects is logged and nothing else:
 * the write has committed. A host that must not hold its caller returns
 * without awaiting its own work.
 */
export type BehaviorWakeHook = (wakes: readonly BehaviorWake[]) => void | Promise<void>;

/** The earlier of two messages of one queue: one due when written is as early as any. */
function earlier(a: QueuedBehaviorMessage, b: QueuedBehaviorMessage): QueuedBehaviorMessage {
  if (a.dueAt === undefined) return a;
  if (b.dueAt === undefined) return b;
  return b.dueAt < a.dueAt ? b : a;
}

/**
 * The behavior queues one transaction has written messages to, the
 * earliest due time of each. It keeps a frame per open savepoint: a
 * savepoint that is released hands its queues to the one around it, and
 * one that is rolled back takes its queues with it, as it takes its
 * messages.
 */
export class BehaviorWakeCollector {
  private readonly schema: string | undefined;
  /** The transaction's frame, then one per open savepoint, each by queue table. */
  private frames: Map<string, QueuedBehaviorMessage>[] = [new Map()];

  constructor(schema?: string) {
    this.schema = schema;
  }

  /** Notes messages written in the innermost open savepoint, or in the transaction. */
  add(messages: readonly QueuedBehaviorMessage[]): void {
    const frame = this.frames[this.frames.length - 1]!;
    for (const message of messages) {
      const held = frame.get(message.queue);
      frame.set(message.queue, held === undefined ? message : earlier(held, message));
    }
  }

  /** A savepoint opens. */
  begin(): void {
    this.frames.push(new Map());
  }

  /** The innermost savepoint is released: what it wrote is the transaction's, or the savepoint's around it. */
  release(): void {
    if (this.frames.length < 2) return;
    const frame = this.frames.pop()!;
    this.add([...frame.values()]);
  }

  /** The innermost savepoint is rolled back: what it wrote is gone. */
  discard(): void {
    if (this.frames.length < 2) return;
    this.frames.pop();
  }

  /**
   * Every queue collected so far, by queue table in its order, and none
   * left behind: what is taken is reported by whoever took it.
   */
  take(): BehaviorWake[] {
    const all = new Map<string, QueuedBehaviorMessage>();
    for (const frame of this.frames) {
      for (const message of frame.values()) {
        const held = all.get(message.queue);
        all.set(message.queue, held === undefined ? message : earlier(held, message));
      }
      frame.clear();
    }
    return [...all.values()]
      .sort((a, b) => (a.queue < b.queue ? -1 : a.queue > b.queue ? 1 : 0))
      .map(message => ({
        ...(this.schema !== undefined ? { schema: this.schema } : {}),
        queue: message.queue,
        name: message.name,
        kind: message.kind,
        ...(message.dueAt !== undefined ? { dueAt: message.dueAt } : {}),
      }));
  }
}

/** Receives a hook that failed; the write has committed whatever it says. */
export type BehaviorWakeWarn = (message: string, fields: Readonly<Record<string, unknown>>) => void;

const defaultWarn: BehaviorWakeWarn = (message, fields) => console.warn(JSON.stringify({ level: 'warn', msg: message, ...fields }));

/**
 * Calls hook with wakes and awaits it; nothing for no wakes. A hook that
 * throws or rejects is told to warn, a JSON line on the console unless
 * given, and never fails its caller: the transaction has committed.
 */
export async function reportBehaviorWakes(hook: BehaviorWakeHook, wakes: readonly BehaviorWake[], warn: BehaviorWakeWarn = defaultWarn): Promise<void> {
  if (wakes.length === 0) return;
  try {
    await hook(wakes);
  } catch (error) {
    try {
      warn('onBehaviorWake failed: the write has committed, and the wake table, where the database keeps one, holds its wakes', {
        error: error instanceof Error ? error.message : String(error),
        queues: wakes.map(wake => wake.queue),
        ...(wakes[0]?.schema !== undefined ? { schema: wakes[0].schema } : {}),
      });
    } catch {
      // A warn that fails is no failure of the write either.
    }
  }
}
