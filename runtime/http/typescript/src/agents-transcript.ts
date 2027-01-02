import type { TranscriptEntry, TranscriptStore } from './agents.js';
import { canonicalJson } from './canonicaljson.js';

type Row = Record<string, any>;
interface Runs {
  findOne(filter: Row): Promise<Row | null>;
  updateOne(id: string, patch: Row): Promise<unknown>;
  updateMany?(filter: Row, patch: Row): Promise<number>;
}

/**
 * A run commits one immutable head in transcriptObject. A segment links only
 * to another segment of this run. A post finishes the last matching running
 * call in place, just as for an inline transcript. Old objects and archives
 * are still arrays. No object listing, mutable manifest or counter is needed.
 */
interface Change {
  readonly entries: readonly TranscriptEntry[];
  readonly post?: true;
}
interface Segment extends Change {
  readonly version: 1;
  readonly previous: string | null;
}

const root = (id: string) => `agent-runs/${encodeURIComponent(id)}`;
const livePrefix = (id: string) => `${root(id)}/live/`;

function isLive(id: string, key: string): boolean {
  const prefix = livePrefix(id);
  return key.startsWith(prefix) && /^[a-f0-9-]{36}\.json$/u.test(key.slice(prefix.length));
}

/** Fold once in chronological order. Index open calls both with and without a ref. */
function fold(changes: readonly Change[]): TranscriptEntry[] {
  const entries: TranscriptEntry[] = [];
  const approvals = new Set<string>();
  const running = new Map<string, number[]>();
  const track = (key: string) => {
    const indices = running.get(key) ?? [];
    indices.push(entries.length);
    running.set(key, indices);
  };
  for (const change of changes) {
    for (const entry of change.entries) {
      if (entry.kind === 'call') {
        const tool = JSON.stringify([entry.tool]);
        const match = entry.ref ? JSON.stringify([entry.tool, entry.ref]) : tool;
        if (change.post) {
          const indices = running.get(match);
          // A post via the other index may have already finished this call.
          while (indices?.length && entries[indices.at(-1)!]!.outcome !== 'running') indices.pop();
          if (indices?.length) {
            const i = indices.pop()!;
            entries[i] = { ...entries[i]!, outcome: entry.outcome };
            continue;
          }
        }
        if (entry.outcome === 'running') {
          track(tool);
          if (entry.ref) track(match);
        }
        if (entry.outcome === 'approval_required') {
          const key = entry.ref ? match : canonicalJson([entry.tool, null, entry.args]);
          if (approvals.has(key)) continue;
          approvals.add(key);
        }
      }
      entries.push(entry);
    }
  }
  return entries;
}

// Generated repositories arbitrate across processes with updateMany. Keep
// the fallback read/write pair together even on an in-memory adapter whose
// transaction callback provides no mutual exclusion.
const pending = new WeakMap<object, Map<string, Promise<void>>>();

async function transaction(db: any, id: string, atomic: boolean, commit: (tx: any) => Promise<void>): Promise<void> {
  if (atomic) return db.transaction(commit);
  const queue = pending.get(db) ?? new Map<string, Promise<void>>();
  pending.set(db, queue);
  const previous = queue.get(id) ?? Promise.resolve();
  const next = previous.catch(() => undefined).then(() => db.transaction(commit));
  queue.set(id, next);
  try {
    await next;
  } finally {
    if (queue.get(id) === next) queue.delete(id);
  }
}

export function createTranscriptLog(
  store: TranscriptStore | undefined,
  threshold: number,
  runs: (db?: any) => Runs,
  redact: (entries: TranscriptEntry[]) => TranscriptEntry[]
) {
  const read = async (row: Row): Promise<{ entries: TranscriptEntry[]; keys: string[] }> => {
    if (!row.transcriptObject || !store || row.transcriptPrunedAt) return { entries: row.transcript ?? [], keys: [] };
    const keys = new Set<string>();
    const segments: Segment[] = [];
    let key: string | null = String(row.transcriptObject);
    while (key) {
      if (keys.has(key)) throw new Error('agent transcript: cyclic segment chain');
      keys.add(key);
      const object = await store.get(key) as { text?(): Promise<string>; body?: ReadableStream<Uint8Array> } | null;
      const text = object?.text ? await object.text() : object?.body ? await new Response(object.body).text() : '';
      if (!text) throw new Error('agent transcript: missing object');
      const value = JSON.parse(text) as Segment | TranscriptEntry[];
      if (Array.isArray(value)) {
        if (segments.length !== 0) throw new Error('agent transcript: invalid segment');
        return { entries: value, keys: [...keys] };
      }
      if (
        !isLive(row.id, key) || value?.version !== 1 || !Array.isArray(value.entries) ||
        (value.previous !== null && (typeof value.previous !== 'string' || !isLive(row.id, value.previous))) ||
        (value.post !== undefined && (value.post !== true || value.entries.length !== 1 || value.entries[0]?.kind !== 'call'))
      ) throw new Error('agent transcript: invalid segment');
      segments.push(value);
      key = value.previous;
    }
    return { entries: fold(segments.reverse()), keys: [...keys] };
  };

  // A concurrent archive, legacy migration or prune can retire a head
  // before a reader gets to it. Never fold a partial history or silently
  // replace a missing object with an empty transcript.
  const snapshot = async (row: Row) => {
    try {
      return await read(row);
    } catch (error) {
      const latest = await runs().findOne({ id: { eq: row.id } });
      if (latest && !latest.transcriptPrunedAt && latest.transcriptObject === row.transcriptObject) throw error;
      return undefined;
    }
  };

  const load = async (row: Row | null | undefined): Promise<TranscriptEntry[]> => {
    while (row) {
      const history = await snapshot(row);
      if (history) return history.entries;
      row = await runs().findOne({ id: { eq: row.id } });
    }
    return [];
  };

  const discard = async (key: string) => store?.delete(key).catch(() => undefined);

  // The generated repositories compare and update atomically. An older
  // adapter with only updateOne must serialize the short read/write transaction.
  const compareAndSet = async (repository: Runs, row: Row, patch: Row): Promise<boolean> => {
    const guard: Row = { id: row.id, status: row.status };
    for (const field of Object.keys(patch)) guard[field] = row[field] ?? null;
    if (repository.updateMany) {
      const filter = Object.fromEntries(Object.entries(guard).map(([k, value]) => [k, value == null ? { isNull: true } : { eq: value }]));
      return (await repository.updateMany(filter, patch)) === 1;
    }
    const current = await repository.findOne({ id: { eq: row.id } });
    if (!current || Object.keys(guard).some(k => canonicalJson(current[k]) !== canonicalJson(guard[k]))) return false;
    await repository.updateOne(row.id, patch);
    return true;
  };

  type Edit = { change: Change; update?: (row: Row) => Row } | { finish: (tx: any, snapshot: Row) => Promise<void> };

  /** Stage outside the transaction, then publish iff the run still has the
   * same transcript and counters. A loser discards only its private object. */
  const write = async (db: any, id: string, edit: Edit): Promise<boolean> => {
    for (let attempt = 0; attempt < 16; attempt++) {
      const found = await runs(db).findOne({ id: { eq: id } });
      if (!found || found.transcriptPrunedAt || ['done', 'cancelled', 'failed'].includes(found.status)) return false;
      const row = { ...found };
      const previous = row.transcriptObject as string | null;
      if (previous && !store) throw new Error('agent transcript: the configured store is missing');
      let retired: string[] = [];
      let staged: string | undefined;
      let body: Segment | TranscriptEntry[] | undefined;
      let inline: TranscriptEntry[] | null = null;
      if ('finish' in edit) {
        const history = await snapshot(row);
        if (!history) continue;
        retired = history.keys;
        const entries = redact(history.entries);
        if (store) {
          staged = `${root(row.id)}/archive/${crypto.randomUUID()}.json`;
          body = entries;
        } else inline = entries;
      } else if (store && previous && isLive(row.id, previous)) {
        // The common spilled path never fetches or rewrites earlier entries.
        staged = `${livePrefix(row.id)}${crypto.randomUUID()}.json`;
        body = { version: 1, previous, ...edit.change };
      } else {
        const history = await snapshot(row);
        if (!history) continue;
        const entries = fold([{ entries: history.entries }, edit.change]);
        if (store && (previous || entries.length >= threshold)) {
          retired = history.keys;
          staged = `${livePrefix(row.id)}${crypto.randomUUID()}.json`;
          body = { version: 1, previous: null, entries };
        } else inline = entries;
      }
      const patch: Row = {
        ...('change' in edit ? edit.update?.(row) : {}),
        transcript: inline,
        transcriptObject: staged ?? null,
      };
      let published = false;
      try {
        if (store && staged) await store.put(staged, JSON.stringify(body), { contentType: 'application/json' });
        await transaction(db, id, Boolean(runs(db).updateMany), async tx => {
          if (!await compareAndSet(runs(tx), row, patch)) return;
          if ('finish' in edit) await edit.finish(tx, row);
          published = true;
        });
      } finally {
        // After a successful callback a lost COMMIT acknowledgement means
        // the staged object may be live. Keep both histories in that case.
        if (!published && staged) await discard(staged);
      }
      if (published) {
        for (const key of retired) await discard(key);
        return true;
      }
    }
    throw new Error('agent transcript: too many concurrent writes');
  };

  const prune = async (row: Row): Promise<void> => {
    if (!store || !row.transcriptObject) return;
    const keys = isLive(row.id, row.transcriptObject) ? (await read(row)).keys : [row.transcriptObject];
    for (const key of keys.reverse()) await store.delete(key);
  };

  return { load, write, prune };
}
