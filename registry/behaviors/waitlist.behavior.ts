// The compiler derives the Waitlist declaration and event schemas from this class.
import { Generic, Temporal } from "superscalar";
import { declaresBehavior, subTable, type Integer, type JsonSchema, type Names } from "@superschematic/db";

type Name = JsonSchema<string, { minLength: 1 }>;

interface WaitlistConfig {
  /** Own field containing the subject who may join and respond to this claim. */
  claimant: Names<Name, "field">;
  /** Entering this Workflow state takes the one unit specified by Holds. */
  offered: Name;
  /** Entering this state commits the held unit. */
  accepted: Name;
  /** Withdrawal, decline and expiry move here. Holds releases any reservation. */
  released: Name;
  /** Lifetime of each offer, in milliseconds. */
  offerMs: JsonSchema<Integer, { minimum: 1; maximum: 31536000000 }>;
  /** Permission to offer a unit to the oldest waiting claim. */
  offerPermission: Name;
}

interface WaitlistResult {
  /** The current state of this claim. */
  state: "new" | "waiting" | "offered" | "accepted" | "withdrawn" | "declined" | "expired";
  /** Stable ticket number for this resource, starting at one. */
  position?: Integer;
  /** An offer is valid strictly before this instant in epoch milliseconds. */
  expiresAt?: Integer;
}

enum WaitlistVeto {
  /** The claim is in the wrong state for this operation. */
  waitlist_state,
  /** This claimant already has an active request for this resource. */
  waitlist_duplicate,
  /** An earlier request is still waiting. */
  waitlist_order,
  /** The claimant, resource and state are managed by the waitlist. */
  waitlist_protected,
  /** The offer has reached its expiry time. */
  offer_expired,
  /** This claim needs a linked Stock resource without backorders. */
  waitlist_resource,
}

/** Allocates one interchangeable unit of Stock per claim in FIFO order through Holds. */
@declaresBehavior({ requires: ["Workflow", "Holds"], armsDeadlines: true, vetoes: WaitlistVeto })
export abstract class Waitlist<C extends WaitlistConfig> {
  /** The current state of this claim. */
  state: string;
  /** The stable ticket number assigned when this claim first joined or reserved. */
  position: Generic.Int64;
  /** When the outstanding offer expires. */
  expiresAt: Temporal.DateTime;

  /**
   * Tries to reserve a unit directly when no claim is waiting.
   * @writes
   */
  abstract reserve(): WaitlistResult;

  /**
   * Adds a claim to the end of its resource's queue.
   * @writes
   */
  abstract join(): WaitlistResult;

  /**
   * Removes a waiting claim or gives up an outstanding offer.
   * @writes
   */
  abstract withdraw(): WaitlistResult;

  /**
   * Offers the oldest waiting claim one unit, reserving it until expiry.
   * @writes
   * @checks offerPermission
   */
  abstract offer(): WaitlistResult;

  /**
   * Commits the reservation before it expires.
   * @writes
   */
  abstract accept(): WaitlistResult;

  /**
   * Releases an offer and requests promotion of the next claim.
   * @writes
   */
  abstract decline(): WaitlistResult;

  /**
   * Returns the state, stable position and any expiry for the claimant or promoter.
   * @checks offerPermission
   */
  abstract getWaitlist(): WaitlistResult;

  /**
   * Requests an offer for the head claim. The worker may retry after replenishment.
   * @event
   */
  abstract promotionRequested(payload: {
    /** The waiting claim to invoke offer on. */
    claim: string;
    /** Its ticket number. */
    position: Integer;
  }): void;

  /**
   * A real unit has been reserved for this claim.
   * @event
   */
  abstract offered(payload: {
    position: Integer;
    expiresAt: Integer;
  }): void;

  /** A monotonically increasing ticket counter and the two ends of the waiting queue. */
  @subTable({ key: "scope", shared: true })
  static queues = class {
    scope: string;
    last: Generic.Int64;
    head?: string;
    tail?: string;
  };

  /** One active claim per resource and claimant. Offered claims retain their membership. */
  @subTable({ key: "membership", shared: true })
  static entries = class {
    membership: string;
    claim: string;
    position: Generic.Int64;
    previous?: string;
    following?: string;
  };
}
