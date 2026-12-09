// Collaborative's class (D103, #697): the build derives
// collaborative.behavior.json from it (make behaviors), which the behaviors'
// core reads.
import { Generic, Temporal } from "superscalar";
import { declaresBehavior, subTable, type Integer, type JsonSchema, type Names } from "@superschematic/db";

/** A string that is not empty. */
type Named = JsonSchema<string, { minLength: 1 }>;

interface CollaborativeHistoryConfig {
  /** Record committed collaborative changes in the truncated history sub-table. */
  enabled?: boolean;
  /** Maximum number of history entries retained per row; 100 when absent. */
  maxEntries?: JsonSchema<Integer, { minimum: 1; maximum: 10000 }>;
}

interface CollaborativeConfig {
  /** Own fields of the table edited collaboratively as one Loro CRDT document. */
  fields: JsonSchema<Names<Named, "field">[], { minItems: 1; uniqueItems: true }>;
  /** Automatically commit the merged draft to the row in one transaction whenever it validates; true when absent. */
  autoCommit?: boolean;
  /** Maximum serialized CRDT document size in bytes; 1048576 (1 MiB) when absent. */
  maxDocumentBytes?: JsonSchema<Integer, { minimum: 1024; maximum: 67108864 }>;
  /** Maximum single update payload size in bytes; 262144 (256 KiB) when absent. */
  maxUpdateBytes?: JsonSchema<Integer, { minimum: 64; maximum: 16777216 }>;
  /** Maximum number of updates one editor may apply per minute; 600 when absent. */
  maxUpdatesPerMinute?: JsonSchema<Integer, { minimum: 1; maximum: 60000 }>;
  /** Number of pending updates before compacting the update log into the snapshot; 64 when absent. */
  compactAfterUpdates?: JsonSchema<Integer, { minimum: 1; maximum: 10000 }>;
  /** Number of commits before compaction truncates history to a shallow snapshot (0 disables shallow truncation); 100 when absent. */
  shallowAfterCommits?: JsonSchema<Integer, { minimum: 0; maximum: 100000 }>;
  /** Optional truncated history sub-table of collaborative commits. */
  history?: CollaborativeHistoryConfig;
}

interface PendingReason {
  /** Field name associated with the validation or commit failure, when scoped to one field. */
  field?: string;
  /** Machine-readable reason code (e.g. schema keyword, behavior veto code, or database constraint). */
  code: string;
  /** Human-readable explanation of why the merged draft could not commit. */
  message: string;
}

interface ApplyUpdateParams {
  /** Base64-encoded Loro binary update or snapshot delta produced by a client document. */
  update: JsonSchema<string, { minLength: 1 }>;
  /** Optional client/session tag echoed on the draftUpdate signal for local-echo deduplication. */
  clientId?: JsonSchema<string, { minLength: 1; maxLength: 128 }>;
  /** Override autoCommit for this call: true attempts to commit immediately; false appends to the draft without committing. */
  commit?: boolean;
}

interface ApplyUpdateResult {
  /** Monotonic draft sequence number assigned to this update. */
  seq: Integer;
  /** Draft sequence number at the most recent commit. */
  committedSeq: Integer;
  /** True when this call committed the merged draft to the row. */
  committed: boolean;
  /** True when uncommitted edits remain in the draft. */
  pending: boolean;
  /** Validation or commit-refusal reasons holding the draft back; empty when clean. */
  pendingReasons: PendingReason[];
  /** Current merged values of the collaborative fields. */
  values: object;
  /** Subjects of editors who contributed to the current draft or commit. */
  contributors: string[];
  /** Subject of the last editor who applied an update. */
  lastEditor: string;
  /** True when the snapshot was compacted during this call. */
  compacted: boolean;
}

interface ReadDraftParams {
  /** Return incremental updates with seq greater than sinceSeq instead of only the full snapshot. */
  sinceSeq?: JsonSchema<Integer, { minimum: 0 }>;
  /** Include the base64-encoded Loro snapshot; true when absent or when sinceSeq predates compaction. */
  includeSnapshot?: boolean;
}

interface DraftUpdateEntry {
  /** Monotonic draft sequence number. */
  seq: Integer;
  /** Base64-encoded Loro binary update payload. */
  data: string;
  /** Subject of the caller who applied this update. */
  author: string;
  /** Optional client/session tag supplied with the update. */
  clientId?: string;
  /** When the update was applied, in epoch milliseconds. */
  createdAt: Integer;
}

interface ReadDraftResult {
  /** Latest draft sequence number. */
  draftSeq: Integer;
  /** Draft sequence number at the most recent commit. */
  committedSeq: Integer;
  /** True when uncommitted edits remain in the draft. */
  pending: boolean;
  /** Validation or commit-refusal reasons holding the draft back; empty when clean. */
  pendingReasons: PendingReason[];
  /** Subject of the last editor who applied an update; absent before the first update. */
  lastEditor?: string;
  /** Current merged values of the collaborative fields. */
  values: object;
  /** Subjects of editors who contributed to the current draft. */
  contributors: string[];
  /** Base64-encoded Loro snapshot covering the draft when included. */
  snapshot?: string;
  /** Base64-encoded Loro version vector of the current draft. */
  versionVector?: string;
  /** True when the stored snapshot is a shallow snapshot truncated at a past commit frontier. */
  shallow: boolean;
  /** Incremental updates after sinceSeq when available without a snapshot reset. */
  updates?: DraftUpdateEntry[];
}

interface CommitParams {
  /** Optional optimistic draftSeq guard: refuses with seq_mismatch if the draft moved since the caller read it. */
  expectedSeq?: JsonSchema<Integer, { minimum: 0 }>;
}

interface CommitResult {
  /** True when the draft was committed (or was already committed with no pending changes). */
  committed: boolean;
  /** Draft sequence number committed. */
  seq: Integer;
  /** Draft sequence number at the most recent commit. */
  committedSeq: Integer;
  /** Committed values of the collaborative fields. */
  values: object;
  /** Subjects of editors who contributed to the committed batch. */
  contributors: string[];
  /** Subject of the last editor in the committed batch (recorded as updatedBy). */
  lastEditor?: string;
  /** True when the snapshot was compacted during commit. */
  compacted: boolean;
}

interface DiscardDraftParams {}

interface DiscardDraftResult {
  /** True when the draft was reset to the row's committed collaborative field values. */
  discarded: boolean;
  /** Current draft sequence number after discard. */
  seq: Integer;
  /** Base64-encoded Loro snapshot rebuilt from the row's committed values. */
  snapshot: string;
  /** Committed values of the collaborative fields. */
  values: object;
}

interface ListHistoryParams {
  /** At most this many history entries; 50 when absent. */
  limit?: JsonSchema<Integer, { minimum: 1; maximum: 500 }>;
  /** Cursor returned by the previous page. */
  cursor?: string;
}

interface ListHistoryResult {
  items: {
    /** Monotonic commit entry number. */
    entry: Integer;
    /** Draft sequence number committed. */
    seq: Integer;
    /** Collaborative field values written by this commit. */
    values: object;
    /** Subjects of editors who contributed updates to this commit. */
    contributors: string[];
    /** Subject of the last editor in this commit batch. */
    lastEditor: string;
    /** Subject of the caller who triggered this commit. */
    committedBy: string;
    /** When this commit was recorded, in epoch milliseconds. */
    committedAt: Integer;
  }[];
  /** Cursor of the next page; null after the last. */
  next: string | null;
}

interface DraftUpdateSignal {
  /** Sequence number of the applied update. */
  seq: Integer;
  /** Subject of the editor who submitted the update. */
  author: string;
  /** Optional client/session tag echoed for local-echo deduplication. */
  clientId?: string;
  /** Raw byte length of the binary Loro update. */
  bytes: Integer;
  /** Inline base64 Loro update when small enough to fit in a signal; absent for larger updates so subscribers fetch via readDraft(sinceSeq). */
  update?: string;
  /** True when uncommitted edits remain in the draft. */
  pending: boolean;
  /** True when this update triggered an auto-commit. */
  committed: boolean;
  /** Validation reasons holding the draft back; empty when valid. */
  pendingReasons: PendingReason[];
}

interface DraftCommittedSignal {
  /** Draft sequence number committed. */
  seq: Integer;
  /** Subject of the caller who triggered the commit. */
  committedBy: string;
  /** Subject of the last editor in the committed batch. */
  lastEditor: string;
  /** Subjects of editors who contributed to this commit. */
  contributors: string[];
}

interface DraftDiscardedSignal {
  /** Draft sequence number after discard. */
  seq: Integer;
  /** Subject of the caller who discarded the draft. */
  discardedBy: string;
}

interface PresenceSignal {
  /** Client/session identifier for this editor instance. */
  clientId: JsonSchema<string, { minLength: 1; maxLength: 128 }>;
  /** Optional base64-encoded Loro EphemeralStore update payload. */
  payload?: JsonSchema<string, { maxLength: 3000 }>;
  /** Optional structured cursor, selection, or typing state. */
  state?: object;
}

interface SendPresenceResult {
  /** True when the ephemeral presence signal was validated and emitted. */
  sent: boolean;
}

/** The codes Collaborative's refusals carry. */
enum CollaborativeVeto {
  /** applyUpdate received a payload that is not valid base64 or not a valid Loro binary update. */
  invalid_update,
  /** The update predates the row's compacted shallow snapshot root; the client must reset to the server snapshot. */
  stale_base,
  /** The update payload exceeds the configured maxUpdateBytes limit. */
  update_too_large,
  /** The merged CRDT document exceeds the configured maxDocumentBytes limit. */
  document_too_large,
  /** The caller exceeded the configured maxUpdatesPerMinute rate limit on this row. */
  rate_limited,
  /** commit refused because the merged draft fails schema or behavior validation; pendingReasons explains why. */
  invalid_draft,
  /** commit expected a different draftSeq than the row currently holds. */
  seq_mismatch,
  /** listHistory was called on a table whose Collaborative config does not enable history. */
  no_history,
}

/**
 * Collaborative CRDT editing over named fields of a table (#697): stores a
 * Loro CRDT draft document (snapshot + update log) in sub-tables of each row,
 * merges concurrent edits through the server, validates the merged draft
 * against the table's scalars and constraints before writing it to the row in
 * one transaction, streams updates and ephemeral presence as signals, and
 * optionally retains a truncated history of collaborative commits. The
 * behaviors' core alone implements it, on a table.
 */
@declaresBehavior({ vetoes: CollaborativeVeto })
export abstract class Collaborative<C extends CollaborativeConfig> {
  /** Monotonic sequence number of the latest CRDT update applied to this row's draft. */
  draftSeq: Generic.Int64;
  /** Draft sequence number at the most recent successful commit. */
  committedSeq: Generic.Int64;
  /** True when uncommitted edits remain in the draft or a commit is held back. */
  draftPending: boolean;
  /** Subject of the last editor who applied an update to the draft or commit. */
  lastEditor: string;
  /** Validation or commit-refusal reasons holding the current draft back. */
  pendingReasons: Generic.JSON;
  /** Number of collaborative commits recorded on this row. */
  commitsCount: Generic.Int64;

  /**
   * Applies a client's binary Loro CRDT update to the row's shared draft,
   * validates the merged collaborative fields, auto-commits to the row in one
   * transaction when valid and autoCommit is enabled, and emits the
   * draftUpdate signal.
   * @writes
   */
  abstract applyUpdate(params: ApplyUpdateParams): ApplyUpdateResult;

  /**
   * Reads the row's current collaborative draft: merged field values, pending
   * status and reasons, contributors, and the Loro snapshot and/or incremental
   * updates after sinceSeq.
   */
  abstract readDraft(params: ReadDraftParams): ReadDraftResult;

  /**
   * Reads or subscribes to the row's current collaborative draft snapshot and
   * live signal stream (draftUpdate, draftCommitted, draftDiscarded, presence).
   */
  abstract draft(): ReadDraftResult;

  /**
   * Validates the row's merged collaborative draft and commits it to the row
   * in one transaction, compacting the snapshot and optionally recording a
   * truncated history entry. Refuses with invalid_draft when validation fails.
   * @writes
   */
  abstract commit(params: CommitParams): CommitResult;

  /**
   * Discards uncommitted draft edits by resetting the Loro document snapshot
   * back to the row's currently committed collaborative field values and emits
   * the draftDiscarded signal.
   * @writes
   */
  abstract discardDraft(params: DiscardDraftParams): DiscardDraftResult;

  /**
   * Lists the row's truncated collaborative commit history, oldest first, one
   * page at a time. Requires history.enabled in the behavior config.
   */
  abstract listHistory(params: ListHistoryParams): ListHistoryResult;

  /**
   * Broadcasts an ephemeral cursor, selection, or Loro EphemeralStore presence
   * update to subscribers of this row without writing any database rows.
   * @writes
   */
  abstract sendPresence(params: PresenceSignal): SendPresenceResult;

  /**
   * Delivered to open streams on the row after applyUpdate commits, carrying
   * the sequence number, author, inline update (when small), and pending
   * validation state.
   * @signal operation
   */
  abstract draftUpdate(data: DraftUpdateSignal): void;

  /**
   * Delivered to open streams on the row when the merged draft commits to the
   * row.
   * @signal operation
   */
  abstract draftCommitted(data: DraftCommittedSignal): void;

  /**
   * Delivered to open streams on the row when an editor discards the draft so
   * connected clients reset to the committed state.
   * @signal operation
   */
  abstract draftDiscarded(data: DraftDiscardedSignal): void;

  /**
   * Ephemeral presence, cursor, selection, or Loro EphemeralStore awareness
   * payload sent by an active editor and kept nowhere.
   * @signal write
   */
  abstract presence(data: PresenceSignal): void;

  /**
   * Compacted Loro snapshot of the row's collaborative draft, keyed by slot
   * ("current"). Deleted when the row is deleted.
   */
  @subTable({ key: "slot" })
  static snapshots = class {
    /** Snapshot slot key ("current"). */
    slot: string;
    /** Base64-encoded Loro binary snapshot. */
    data: string;
    /** Base64-encoded Loro version vector at this snapshot. */
    versionVector: string;
    /** Draft sequence number covered by this snapshot. */
    seq: Generic.Int64;
    /** True when this snapshot is a shallow snapshot truncated at a past frontier. */
    shallow: boolean;
    /** Raw byte length of the snapshot. */
    bytes: Generic.Int64;
    /** When the snapshot was last updated, in epoch milliseconds. */
    updatedAt: Temporal.DateTime;
  };

  /**
   * Append-only log of Loro binary updates applied since the last snapshot
   * compaction, keyed by zero-padded sequence number. Deleted when the row is
   * deleted.
   */
  @subTable({ key: "seq" })
  static updates = class {
    /** Update sequence number, zero-padded to 10 digits so key order matches sequence order. */
    seq: string;
    /** Base64-encoded Loro binary update bytes. */
    data: string;
    /** Subject of the caller who applied this update. */
    author: string;
    /** Optional client/session tag for local-echo deduplication. */
    clientId?: string;
    /** Raw byte length of the binary update. */
    bytes: Generic.Int64;
    /** When the update was applied, in epoch milliseconds. */
    createdAt: Temporal.DateTime;
  };

  /**
   * Editors who have contributed updates to the row's current draft, plus
   * per-editor sliding-window rate-limit counters. Deleted when the row is
   * deleted.
   */
  @subTable({ key: "subject" })
  static contributors = class {
    /** Subject of the contributing editor. */
    subject: string;
    /** Number of updates this editor contributed to the current draft batch. */
    updatesCount: Generic.Int64;
    /** Latest draftSeq contributed by this editor. */
    lastUpdateSeq: Generic.Int64;
    /** When this editor last applied an update, in epoch milliseconds. */
    lastUpdateAt: Temporal.DateTime;
    /** Start of the current 60-second rate-limit window, in epoch milliseconds. */
    windowStartAt: Temporal.DateTime;
    /** Updates applied by this editor within the current 60-second window. */
    windowCount: Generic.Int64;
  };

  /**
   * Optional truncated history of committed collaborative changes, keyed by
   * zero-padded commit entry number, capped at history.maxEntries. Deleted
   * when the row is deleted.
   */
  @subTable({ key: "entry" })
  static history = class {
    /** Commit entry number, zero-padded to 10 digits so key order matches commit order. */
    entry: string;
    /** Draft sequence number committed. */
    seq: Generic.Int64;
    /** Collaborative field values written by this commit. */
    values: Generic.JSON;
    /** Array of contributor subjects for this commit. */
    contributors: Generic.JSON;
    /** Subject of the last editor in this commit batch. */
    lastEditor: string;
    /** Subject of the caller who triggered the commit. */
    committedBy: string;
    /** When this commit was recorded, in epoch milliseconds. */
    committedAt: Temporal.DateTime;
  };
}
