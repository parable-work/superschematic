import type { RunCheckpoint } from './agents.js';
import type { PlainRepository } from './orm.js';

type Row = Record<string, unknown>;
type Reader = Pick<PlainRepository<Row>, 'findMany'>;

export interface ChildSettlement {
  settled: boolean;
  waitingFor?: 'approval' | 'action';
  approvalId?: string;
  actionId?: string;
}

interface ChildReaders {
  runs: Reader;
  approvals: Reader;
  checkpointOf: (row: Row) => RunCheckpoint | null;
  parentIdOf: (row: Row) => string | undefined;
}

interface AwaitedChildren {
  settled: boolean;
  children: { row: Row; info: ChildSettlement }[];
  error?: { kind: 'missing' | 'not_child'; id: string };
}

/**
 * Read a group once, preserving the requested order for validation and summaries.
 * A caller-supplied list must belong to the parent. A stored checkpoint has
 * already been checked and a child since removed cannot keep the parent asleep.
 */
export async function awaitedChildrenSettled(
  readers: ChildReaders,
  ids: readonly string[],
  parent?: Row
): Promise<AwaitedChildren> {
  const children: AwaitedChildren['children'] = [];
  if (!ids.length) return { settled: true, children };
  const input = parent?.input as Row | null;
  const tracked = new Set(Array.isArray(input?._spawnedSubagents) ? input._spawnedSubagents.map(String) : []);
  const { rows } = await readers.runs.findMany({ id: { in: ids } }, { limit: ids.length, count: false });
  const byId = new Map(rows.map(row => [String(row.id), row]));
  const waiting = new Map<string, ChildSettlement>();
  for (const id of ids) {
    const row = byId.get(id);
    if (!row) {
      if (parent) return { settled: false, children: [], error: { kind: 'missing', id } };
      continue;
    }
    if (parent && readers.parentIdOf(row) !== String(parent.id) && !tracked.has(id)) {
      return { settled: false, children: [], error: { kind: 'not_child', id } };
    }
    const info: ChildSettlement = { settled: ['done', 'failed', 'cancelled'].includes(String(row.status)) };
    if (row.status === 'waiting') {
      const cp = readers.checkpointOf(row);
      if (cp?.waitingFor === 'approval' || cp?.waitingFor === 'action') {
        info.settled = true;
        info.waitingFor = cp.waitingFor;
        info.approvalId = cp.approvalId;
        info.actionId = cp.actionId;
      } else {
        waiting.set(id, info);
      }
    }
    children.push({ row, info });
  }
  if (waiting.size) {
    // Multiple approvals can belong to one run. A limit of waiting.size
    // alone could hide another child's first pending approval.
    const filter = { run: { in: [...waiting.keys()] }, state: { eq: 'pending' } };
    const limit = Math.max(100, waiting.size);
    for (let offset = 0; waiting.size; offset += limit) {
      const page = await readers.approvals.findMany(filter, { limit, offset, count: false });
      for (const approval of page.rows) {
        const id = String(approval.run);
        const info = waiting.get(id);
        if (!info) continue;
        info.settled = true;
        info.waitingFor = 'approval';
        info.approvalId = String(approval.id);
        waiting.delete(id);
      }
      if (page.rows.length < limit || (page.total !== undefined && offset + limit >= page.total)) break;
    }
  }
  return { settled: children.every(child => child.info.settled), children };
}

export interface WakeOptions {
  approvalId?: string;
  actionId?: string;
  /** Commit the event that woke the run in the same row update. */
  input?: Row;
  /** A live instance exited while holding a warm checkpoint. */
  instanceExited?: boolean;
  /** A decision or steering arrived during a cold handoff. */
  resumeImmediately?: boolean;
}

type WakeMode = 'woken_warm' | 'enqueued_cold' | 'noop';

/** Compute the row change and the queue decision together, before either is applied. */
export function wakeTransition(
  run: Row,
  checkpoint: RunCheckpoint | null,
  now: () => Date,
  options: WakeOptions
): { mode: WakeMode; update?: Row } {
  const input = { ...(run.input as Row | null), ...options.input };
  const unchanged = (): { mode: WakeMode; update?: Row } =>
    options.input ? { mode: 'noop', update: { input } } : { mode: 'noop' };
  if (run.status !== 'waiting' && !(options.resumeImmediately && run.status === 'running')) return unchanged();
  if (!checkpoint) return options.resumeImmediately ? { mode: 'enqueued_cold' } : unchanged();
  if (options.approvalId && checkpoint.approvalId && checkpoint.approvalId !== options.approvalId) return unchanged();
  if (options.actionId && checkpoint.actionId && checkpoint.actionId !== options.actionId) return unchanged();

  if (options.instanceExited) {
    if (!checkpoint.warm) return unchanged();
    const { warmUntil: _drop, ...rest } = checkpoint;
    const wake = Boolean(checkpoint.wakePending);
    input._checkpoint = { ...rest, warm: false, suspended: !wake, wakePending: false };
    return { mode: wake ? 'enqueued_cold' : 'noop', update: { instance: null, input } };
  }
  if (!options.resumeImmediately && checkpoint.warm && run.instance &&
    (!checkpoint.warmUntil || new Date(checkpoint.warmUntil).getTime() > now().getTime())) {
    input._checkpoint = { ...checkpoint, wakePending: true };
    return { mode: 'woken_warm', update: { input } };
  }
  if (options.resumeImmediately || checkpoint.suspended || checkpoint.warm) {
    input._checkpoint = { ...checkpoint, warm: false, suspended: false, wakePending: false };
    return { mode: 'enqueued_cold', update: { input } };
  }
  return unchanged();
}
