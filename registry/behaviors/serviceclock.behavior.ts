// ServiceClock's class (D103). The build derives serviceclock.behavior.json
// from it (make behaviors), which the compiler and rules core read.
import { Generic, Temporal } from "superscalar";
import { declaresBehavior, subTable, type Integer, type JsonSchema, type Names } from "@superschematic/db";

type Named = JsonSchema<string, { minLength: 1 }>;
type WallTime = JsonSchema<string, { pattern: "^(([01][0-9]|2[0-3]):[0-5][0-9]|24:00)$" }>;
type Hours = JsonSchema<([WallTime, WallTime])[], { maxItems: 12 }>;
type States = JsonSchema<Names<Named, "state">[], { minItems: 1; uniqueItems: true }>;

interface ServiceClockConfig {
  /** The Workflow field to follow, required when the table has several. */
  status?: Names<Named, "workflow">;
  /** States that count staffed time. */
  active: States;
  /** States that pause the clock without losing elapsed time. */
  paused?: States;
  /** States that close a cycle. Leaving these starts a new cycle. */
  stopped: States;
  /** Staffed milliseconds from the start of a cycle to breach. */
  targetMs: JsonSchema<Integer, { minimum: 1; maximum: 31536000000 }>;
  /** Staffed milliseconds from the start to warning, less than targetMs. */
  warningMs?: JsonSchema<Integer, { minimum: 1; maximum: 31535999999 }>;
  /** Label for the calendar pinned to a cycle when it starts. */
  calendarVersion: Named;
  /** IANA time zone for the weekly hours and holiday dates. */
  timeZone: Named;
  /** Local [open, close) intervals, as in Calendar. Omitted days are closed. */
  hours: {
    mon?: Hours;
    tue?: Hours;
    wed?: Hours;
    thu?: Hours;
    fri?: Hours;
    sat?: Hours;
    sun?: Hours;
  };
  /** Whole local dates off, in YYYY-MM-DD form. */
  holidays?: JsonSchema<JsonSchema<string, { pattern: "^[0-9]{4}-[0-9]{2}-[0-9]{2}$" }>[], { maxItems: 366; uniqueItems: true }>;
  /** Permission to read the clock. Any caller may read it when omitted. */
  permission?: Named;
}

interface ServiceClockResult {
  /** Cycle number from one, zero before the first cycle starts. */
  cycle: Integer;
  /** How the Workflow currently treats time. */
  state: "active" | "paused" | "stopped";
  /** Staffed milliseconds consumed as of the command time. */
  elapsedMs: Integer;
  /** Calendar that applies to this cycle. */
  calendarVersion: string;
  /** Staffed milliseconds allowed for this cycle. */
  targetMs: Integer;
  /** When this active interval started, in epoch milliseconds. */
  activeSince?: Integer;
  /** Warning time in epoch milliseconds, while scheduled or once reached. */
  warningAt?: Integer;
  /** Breach time in epoch milliseconds, while scheduled or once reached. */
  dueAt?: Integer;
  /** Whether this cycle has emitted its warning. */
  warned: boolean;
  /** Whether this cycle has emitted its breach. */
  breached: boolean;
}

interface ServiceClockEvent {
  /** Cycle number from one. */
  cycle: Integer;
  /** Calendar pinned when this cycle began. */
  calendarVersion: string;
  /** Staffed milliseconds from the cycle start to this threshold. */
  thresholdMs: Integer;
  /** Instant the threshold was reached, in epoch milliseconds. */
  dueAt: Integer;
  /** Command time of the emission, in epoch milliseconds. */
  firedAt: Integer;
}

/**
 * Counts staffed time in the active states of a Workflow. Pauses retain
 * elapsed time. Reopening starts a fresh cycle under the current calendar.
 * Each threshold emits one event per cycle, even if its delivery is late.
 */
@declaresBehavior({ requires: ["Workflow"], armsDeadlines: true, hearsChanges: true })
export abstract class ServiceClock<C extends ServiceClockConfig> {
  /**
   * Returns elapsed staffed time, pending thresholds and the current cycle.
   * @checks permission
   */
  abstract getServiceClock(): ServiceClockResult;

  /**
   * The warning threshold was reached in this cycle.
   * @event
   */
  abstract warning(payload: ServiceClockEvent): void;

  /**
   * The target was reached in this cycle.
   * @event
   */
  abstract breach(payload: ServiceClockEvent): void;

  /** The current cycle of this row, keyed by the constant current. */
  @subTable({ key: "name" })
  static clocks = class {
    /** The singleton key. */
    name: string;
    /** Number of the cycle, incremented on reopening. */
    cycle: Generic.Int64;
    /** Active, paused or stopped. */
    state: string;
    /** Calendar, thresholds and version as of this cycle's start. */
    policy: Generic.JSON;
    /** Staffed milliseconds from completed active intervals. */
    elapsedMs: Generic.Int64;
    /** Start of the current active interval. */
    activeSince: Temporal.DateTime;
    /** Warning time, while scheduled or once reached. */
    warningAt: Temporal.DateTime;
    /** Breach time, while scheduled or once reached. */
    dueAt: Temporal.DateTime;
    /** Whether the warning was emitted for this cycle. */
    warned: boolean;
    /** Whether the breach was emitted for this cycle. */
    breached: boolean;
  };
}
