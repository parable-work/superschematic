// EffectiveDates' class. The build derives effectivedates.behavior.json from it.
import { Generic } from "superscalar";
import { declaresBehavior, subTable, type JsonSchema } from "@superschematic/db";

type Named = JsonSchema<string, { minLength: 1 }>;
type BusinessDate = JsonSchema<string, { pattern: "^[0-9]{4}-[0-9]{2}-[0-9]{2}$" }>;
type EffectiveValue = JsonSchema<unknown, { type: ["number", "string", "boolean", "object"] }>;

interface EffectiveDatesConfig {
  /** The kind of value this row's intervals carry. Use integer for minor currency units. */
  valueType: "integer" | "number" | "string" | "boolean" | "object";
  /** Permission to schedule, supersede or cancel an interval. */
  writePermission: Named;
  /** Permission to resolve dates and retrieve old versions. Omit for public reads. */
  readPermission?: Named;
}

interface ScheduleParams {
  /** First business date on which the value applies. */
  from: BusinessDate;
  /** First business date on which the value no longer applies. Omit for an open end. */
  until?: BusinessDate;
  /** Value matching the configured valueType. */
  value: EffectiveValue;
}

interface SupersedeParams {
  /** Active version to replace, in whole or in part. */
  version: Named;
  /** First business date of the replacement. */
  from: BusinessDate;
  /** Exclusive end of the replacement. Defaults to the original end. */
  until?: BusinessDate;
  /** New value matching the configured valueType. */
  value: EffectiveValue;
}

interface VersionParams {
  /** Exact version returned by an earlier write or resolution. */
  version: Named;
}

interface EffectiveInterval {
  /** An immutable identifier within this business key. */
  version: string;
  /** Inclusive start date. */
  from: string;
  /** Exclusive end date, omitted if open. */
  until?: string;
  /** The value originally scheduled for this interval. */
  value: EffectiveValue;
}

interface SupersedeResult {
  /** The replacement interval. */
  interval: EffectiveInterval;
  /** New versions of the untouched prefix and suffix, in date order. */
  retained: string[];
}

interface Resolution {
  /** Whether a matching interval exists. */
  found: boolean;
  /** The immutable snapshot to keep with the consuming record. */
  interval?: EffectiveInterval;
  /** Whether this version is still part of the current schedule. */
  active?: boolean;
}

enum EffectiveDatesVeto {
  /** The date is invalid or the end is not after the start. */
  invalid_interval,
  /** An interval already covers part of this range. */
  interval_overlap,
  /** The requested interval is absent or has already been retired. */
  inactive_version,
  /** The replacement extends outside the version being corrected. */
  outside_interval,
  /** The value does not match the configured type. */
  invalid_value,
}

/**
 * One business key per row, with non-overlapping, half-open date ranges.
 * Corrections retain the original version for records that already used it.
 */
@declaresBehavior({ vetoes: EffectiveDatesVeto })
export abstract class EffectiveDates<C extends EffectiveDatesConfig> {
  /**
   * Adds an interval in an uncovered range.
   * @writes
   * @checks writePermission
   */
  abstract schedule(params: ScheduleParams): EffectiveInterval;

  /**
   * Replaces part or all of an active version while preserving its history.
   * @writes
   * @checks writePermission
   */
  abstract supersede(params: SupersedeParams): SupersedeResult;

  /**
   * Retires a version, leaving a gap in the schedule.
   * @writes
   * @checks writePermission
   */
  abstract cancel(params: VersionParams): VersionParams;

  /**
   * Resolves the currently applicable version for a business date.
   * @checks readPermission
   */
  abstract resolveAt(params: { date: BusinessDate }): Resolution;

  /**
   * Looks up the original interval even after correction or cancellation.
   * @checks readPermission
   */
  abstract getEffectiveVersion(params: VersionParams): Resolution;

  /** History for one business key. Only active versions take part in date resolution. */
  @subTable({ key: "version" })
  static intervals = class {
    /** Immutable version identifier. */
    version: string;
    /** Inclusive business date. */
    validFrom: string;
    /** Exclusive business date if any. */
    validUntil: string;
    /** The scheduled scalar or structured value. */
    payload: Generic.JSON;
    /** False after superseding or cancelling this version. */
    active: boolean;
  };
}
