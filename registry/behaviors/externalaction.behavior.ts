// The compiler and core derive ExternalAction's declaration from this class.
import { Generic } from "superscalar";
import { declaresBehavior, subTable, type Integer, type JsonSchema } from "@superschematic/db";

type Named = JsonSchema<string, { minLength: 1 }>;
type Reference = JsonSchema<string, { minLength: 1; maxLength: 256 }>;
type Recovery = "idempotent" | "query" | "manual";

interface ExternalActionConfig {
  /** Provider guarantee to use after an uncertain result. Pinned at request time. */
  recovery: Recovery;
  /** Lease duration for one send, in milliseconds. Defaults to 60000. */
  leaseMs?: JsonSchema<Integer, { minimum: 1000; maximum: 86400000 }>;
  /** Permission to create an intent. */
  requestPermission: Named;
  /** Permission to claim, report and recover as the adapter. */
  workerPermission: Named;
  /** Permission for an operator to resolve an uncertain outcome. */
  reviewPermission: Named;
}

interface Ticket {
  /** Stable idempotency key for the lifetime of the intent. */
  key: Named;
  /** Send number from one, unchanged until a retry is authorized. */
  attempt: JsonSchema<Integer, { minimum: 1; maximum: 16 }>;
}

interface Claim {
  key: string;
  attempt: Integer;
  /** Immutable provider request, up to 16 KiB of JSON. */
  request: object;
  /** End of this attempt's exclusive lease, in epoch milliseconds. */
  leaseUntil: Integer;
}

interface Report {
  key: Named;
  attempt: Integer;
  /** Failed means definitive failure. A timeout is unknown. */
  outcome: "succeeded" | "failed" | "unknown";
  reference?: Reference;
  /** Required for a definitive result. Up to 2 KiB of JSON. */
  receipt?: object;
}

interface Observation {
  key: Named;
  attempt: Integer;
  /** Absent means the provider confirmed it did not perform the action. */
  outcome: "succeeded" | "failed" | "absent";
  reference?: Reference;
  /** Evidence of the provider lookup, up to 2 KiB of JSON. */
  receipt: object;
}

interface Decision {
  key: Named;
  attempt: Integer;
  /** An explicit decision after investigating an uncertain result. */
  decision: "succeeded" | "failed" | "retry";
  reference?: Reference;
  /** The operator's reason or supporting evidence, up to 2 KiB of JSON. */
  receipt: object;
}

interface Status {
  state: "idle" | "pending" | "claimed" | "unknown" | "succeeded" | "failed";
  key?: string;
  attempt?: Integer;
  recovery?: Recovery;
  requestedAt?: Integer;
  requestedBy?: string;
  reference?: string;
  receipt?: object;
  /** Bounded history of claims, reports, expiries and recovery decisions. */
  history: {
    attempt: Integer;
    holder: string;
    claimedAt: Integer;
    leaseUntil: Integer;
    outcome?: "succeeded" | "failed" | "unknown";
    reportedAt?: Integer;
    expired?: boolean;
    reference?: string;
    receipt?: object;
    recovery?: {
      method: Recovery;
      decision: "succeeded" | "failed" | "retry";
      by: string;
      at: Integer;
      reference?: string;
      receipt?: object;
    };
  }[];
}

enum ExternalActionVeto {
  /** An intent with a different request already exists on this row. */
  intent_exists,
  /** The key, attempt, holder, lease or current state no longer matches. */
  stale_attempt,
  /** This recovery path is not permitted or the attempt limit has been reached. */
  recovery_required,
  /** An outstanding action must be resolved before deleting its row. */
  action_pending,
}

/**
 * One durable external request per row. A worker claims a send and reports
 * the result. An expired claim needs recovery, even if the worker crashed
 * before it could record the provider's acknowledgment.
 */
@declaresBehavior({ armsDeadlines: true, vetoes: ExternalActionVeto })
export abstract class ExternalAction<C extends ExternalActionConfig> {
  /**
   * Queues a new intent once. Repeating the same request returns its current status.
   * @writes
   * @checks requestPermission
   */
  abstract requestAction(params: { request: object }): Status;

  /**
   * Claims a pending send. Commit this operation before contacting the provider.
   * @writes
   * @checks workerPermission
   */
  abstract claimAction(params: Ticket): Claim;

  /**
   * Records the active holder's outcome before lease expiry.
   * @writes
   * @checks workerPermission
   */
  abstract reportAction(params: Report): Status;

  /**
   * Queues another send with the same key for an idempotent provider.
   * @writes
   * @checks workerPermission
   */
  abstract retryAction(params: Ticket): Status;

  /**
   * Records a provider lookup. Only confirmed absence permits another send.
   * @writes
   * @checks workerPermission
   */
  abstract reconcileAction(params: Observation): Status;

  /**
   * Records an operator decision. At most 16 sends can be authorized.
   * @writes
   * @checks reviewPermission
   */
  abstract resolveAction(params: Decision): Status;

  /**
   * Returns the status and history to a requester, worker or reviewer.
   * @checks requestPermission workerPermission reviewPermission
   */
  abstract getAction(): Status;

  /**
   * A send is ready to claim. The request stays on the row.
   * @event
   */
  abstract dispatch(payload: Ticket): void;

  /**
   * A report or lease expiry requires recovery. The final attempt requires review.
   * @event
   */
  abstract actionUnknown(payload: { key: string; attempt: Integer; recovery: Recovery }): void;

  /**
   * A definitive result was recorded. Read the receipt with getAction.
   * @event
   */
  abstract actionCompleted(payload: { key: string; attempt: Integer; outcome: "succeeded" | "failed" }): void;

  /** The intent and its bounded attempt history, keyed by current. */
  @subTable({ key: "name" })
  static actions = class {
    name: string;
    record: Generic.JSON;
  };
}
