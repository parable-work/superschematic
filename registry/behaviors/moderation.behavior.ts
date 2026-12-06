// Moderation's class (D103, #931): the build derives moderation.behavior.json
// from it (make behaviors), which the behaviors' core reads.
import { Temporal } from "superscalar";
import { declaresBehavior, perReader, subTable, type Integer, type JsonSchema, type Names } from "@superschematic/db";

/** A string that is not empty. */
type Named = JsonSchema<string, { minLength: 1 }>;

interface ModerationConfig {
  /** The abuse-report reasons callers may submit, at least one and unique. */
  reasons: JsonSchema<Named[], { minItems: 1; uniqueItems: true }>;
  /** The permission a caller needs to remove or restore content and act on moderation reports. */
  moderatorPermission: Named;
  /** The permission a caller needs to escalate an item to platform safety; moderatorPermission when absent. */
  escalatePermission?: Named;
  /** The permission whose holder may restrict a peer moderator or owner; absent, no moderator may restrict another moderator or owner. */
  ownerPermission?: Named;
  /** The own field of the table masked with a sanitized tombstone on removal for non-moderators. */
  tombstoneField: Names<Named, "field">;
  /** The field of the table that holds the author principal subject to timeout or ban actions. */
  authorField: Named;
}

interface ReportParams {
  /** The abuse reason, one of the config's reasons. */
  reason: Named;
  /** Optional private context from the reporter; never exposed on user-readable views. */
  note?: JsonSchema<string, { maxLength: 2000 }>;
}

interface ReportResult {
  /** True when the open report was recorded. */
  reported: boolean;
  /** The accepted reason. */
  reason: string;
}

interface RemoveParams {
  /** Sanitized removal reason shown publicly on the tombstone. */
  reason: JsonSchema<string, { minLength: 1; maxLength: 500 }>;
  /** Optional report ids resolved by this removal. */
  reportIds?: Named[];
}

interface RemoveResult {
  /** True when the row is now removed. */
  removed: boolean;
  /** When the row was removed, in epoch milliseconds. */
  removedAt: Integer;
  /** The sanitized tombstone reason. */
  reason: string;
  /** How many open reports on the row were cleared. */
  clearedReports: Integer;
}

interface RestoreParams {
  /** Audit reason for restoring the removed row. */
  reason: JsonSchema<string, { minLength: 1; maxLength: 500 }>;
}

interface RestoreResult {
  /** True when the row was restored. */
  restored: boolean;
  /** The audit reason for restoring the row. */
  reason: string;
}

interface ReportedEvent {
  /** The report reason. */
  reason: string;
  /** When the report was recorded, in epoch milliseconds. */
  reportedAt: Integer;
}

interface RemovedEvent {
  /** The sanitized tombstone reason. */
  reason: string;
  /** When the row was removed, in epoch milliseconds. */
  removedAt: Integer;
}

interface RestoredEvent {
  /** The audit reason for restoring the row. */
  reason: string;
  /** When the row was restored, in epoch milliseconds. */
  restoredAt: Integer;
}

/** The codes Moderation's refusals carry. */
enum ModerationVeto {
  /** report gave a reason that is not in the config's reasons list. */
  invalid_reason,
  /** The caller already has an open report on this row. */
  duplicate_report,
  /** The caller lacks moderatorPermission (or is unauthenticated for report). */
  permission_denied,
  /** restore was called on a row that is not currently removed. */
  not_removed,
}

/**
 * Composable content moderation on a table's rows (#931): tracks removal state
 * and honest public tombstones (`moderation_removed_at`,
 * `moderation_tombstone_reason`, and internal `moderation_removed_by`),
 * deduplicates open reports per caller without leaking reporter identities on
 * reads, and gates content removal and restoration behind
 * `moderatorPermission`. The behaviors' core alone implements it, on a table.
 */
@declaresBehavior({ vetoes: ModerationVeto })
export abstract class Moderation<C extends ModerationConfig> {
  /** When the row was removed by a moderator, in epoch milliseconds; null when live or restored. */
  removedAt: Temporal.DateTime;
  /** Sanitized removal reason shown on public tombstones; null when live or restored. */
  tombstoneReason: string;
  /** Internal moderator subject who removed the row; never exposed to non-moderators. */
  removedBy: string;

  /**
   * Per-reader tombstone metadata computed at read time: null while the row is
   * live, `{ removed: true, reason }` for non-moderators once removed, and
   * additionally `removedAt` and `removedBy` for callers holding
   * `moderatorPermission`. Never exposes open reports or reporter identities.
   */
  @perReader tombstone: unknown;

  /**
   * Files an open abuse report on this row as the authenticated caller.
   * Validates the reason against the config's reasons and refuses duplicate
   * open reports from the same caller. Never exposes existing reports.
   * @writes
   */
  abstract report(params: ReportParams): ReportResult;

  /**
   * Removes the row, setting its tombstone timestamp, sanitized reason, and
   * internal actor, and clearing open reports on the row. Requires
   * `moderatorPermission`.
   * @writes
   * @checks moderatorPermission
   */
  abstract remove(params: RemoveParams): RemoveResult;

  /**
   * Restores a previously removed row, clearing its tombstone fields.
   * Requires `moderatorPermission`.
   * @writes
   * @checks moderatorPermission
   */
  abstract restore(params: RestoreParams): RestoreResult;

  /**
   * Emitted when a caller files an open report on the row.
   * @event
   */
  abstract reported(payload: ReportedEvent): void;

  /**
   * Emitted when a moderator removes the row.
   * @event
   */
  abstract removed(payload: RemovedEvent): void;

  /**
   * Emitted when a moderator restores a removed row.
   * @event
   */
  abstract restored(payload: RestoredEvent): void;

  /**
   * Private open reports on the row, keyed by reporter subject so one caller
   * cannot flood the queue with duplicate open reports. Never exposed on
   * ordinary reads.
   */
  @subTable({ key: "reporter" })
  static openReports = class {
    /** The subject of the caller who filed the open report. */
    reporter: string;
    /** The reported reason. */
    reason: string;
    /** Optional private context from the reporter. */
    note?: string;
    /** When the open report was filed, in epoch milliseconds. */
    reportedAt: Temporal.DateTime;
  };
}
