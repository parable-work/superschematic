/*
What a committed transaction's behaviors signaled, delivered to the host once
the transaction has committed (D77 primitive 2, #697).

A behavior command may emit signals (for example Collaborative's draftUpdate,
draftCommitted, draftDiscarded, and ephemeral presence). Signals are stored
nowhere in SQL: they must never be published before COMMIT (which would race
the database state) or for a rolled-back transaction or savepoint. The
repositories collect signals per savepoint frame while the transaction runs
and deliver them via OrmOptions.onBehaviorSignals once COMMIT succeeds.
*/

/** One behavior signal a committed transaction emitted (D77, #697). */
export interface BehaviorSignal {
  /** Unquoted SQL table name of the row the signal is about. */
  readonly table: string;
  /**
   * Primary key of the row the signal is about, as a change notice holds it
   * (#1078): a UUID key hyphenated, as a stream's watch compares it.
   */
  readonly key: unknown;
  /** Behavior use id that declared the signal. */
  readonly useId: string;
  /** Signal name (e.g. 'draftUpdate', 'draftCommitted', 'draftDiscarded', 'presence'). */
  readonly name: string;
  /** Structured JSON payload (at most 4096 bytes of compact JSON). */
  readonly data: unknown;
  /** True for ephemeral signals (like presence) that require no DB re-query on subscribers. */
  readonly ephemeral?: boolean;
}

/**
 * Called once after a transaction commits (and its connection returns to the
 * pool) with every signal emitted during that transaction. Not called when no
 * signals were emitted or when the transaction rolled back.
 */
export type BehaviorSignalHook = (signals: readonly BehaviorSignal[]) => void | Promise<void>;

/**
 * Collects behavior signals within one transaction, keeping one frame per open
 * savepoint so rolled-back savepoints drop their signals cleanly.
 */
export class BehaviorSignalCollector {
  private frames: BehaviorSignal[][] = [[]];

  /** Records signals emitted by one command in the active savepoint frame. */
  add(signals: readonly BehaviorSignal[]): void {
    if (signals.length === 0) return;
    this.frames[this.frames.length - 1]!.push(...signals);
  }

  /** Opens a nested savepoint frame. */
  begin(): void {
    this.frames.push([]);
  }

  /** Merges the top savepoint frame into the enclosing frame on RELEASE SAVEPOINT. */
  release(): void {
    if (this.frames.length <= 1) return;
    const top = this.frames.pop()!;
    this.frames[this.frames.length - 1]!.push(...top);
  }

  /** Drops the top savepoint frame on ROLLBACK TO SAVEPOINT. */
  discard(): void {
    if (this.frames.length <= 1) {
      this.frames[0] = [];
      return;
    }
    this.frames.pop();
  }

  /** Takes and clears all collected signals once the transaction commits. */
  take(): BehaviorSignal[] {
    const out: BehaviorSignal[] = [];
    for (const frame of this.frames) {
      out.push(...frame);
    }
    this.frames = [[]];
    return out;
  }
}

/**
 * Delivers committed behavior signals to hook. Errors thrown or rejected by the
 * hook are logged and swallowed: the transaction has already committed.
 */
export async function reportBehaviorSignals(
  hook: BehaviorSignalHook,
  signals: readonly BehaviorSignal[],
  warn: (message: string, detail: unknown) => void = (m, d) => console.warn(m, d)
): Promise<void> {
  if (signals.length === 0) return;
  try {
    await hook(signals);
  } catch (error) {
    warn('onBehaviorSignals failed: the write has committed', { error });
  }
}
