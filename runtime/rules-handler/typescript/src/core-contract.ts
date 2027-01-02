// Generated from superschematic-rules by tests/contract_vectors.rs. DO NOT EDIT.
// UPDATE_RULES_CONTRACT=1 cargo test -p superschematic-rules --test contract_vectors
import type { JsonObject } from './contract.js';

/**
 * How the host authenticated a caller for one call (D200). The core
 * trusts the host's report as it trusts the subject.
 */
export interface Assurance {
  /**
   * When the caller's session last signed in, in epoch milliseconds.
   */
  signedInAt?: number;
  /**
   * Whether the caller proved user verification for this call: a
   * passkey assertion with the UV flag, over a challenge bound to the
   * request. It counts as a sign-in at the call's time.
   */
  userVerified?: boolean;
}

/**
 * Who makes the call: a subject and the permissions it holds. A service
 * standing in for an end user (D37) holds none, so a behavior that asks
 * whether it holds a permission is told no.
 */
export interface Caller {
  subject: string;
  permissions?: string[];
  /**
   * True when no end user came with the call: the principal is a
   * service's own.
   */
  standsIn?: boolean;
  /**
   * The subject the caller acts for (D77): an agent's principal acting
   * for a person, which Provenance records beside who wrote a field
   * (D73). `None` for a caller that acts for no one.
   */
  actingFor?: string;
  /**
   * What the caller is (D156): `user`, `party`, `agent` or `extension`,
   * or of a host whose rows an audience may open to people outside it
   * (#1360), `guest`, or `link`, a share link with nobody signed in.
   * `None` reads as a user, as every host's caller did before D200.
   */
  kind?: string;
  /**
   * What the subject it acts for is, in the words of `kind`. `None`
   * reads as a user: the engine's caller names the subject alone (D77).
   */
  actingForKind?: string;
  /**
   * The Agent whose run the caller is (D158, D200). Each run is a
   * principal of its own, so a rule that asks "the same Agent" reads
   * this. `None` for a caller that is no agent run, or whose host does
   * not say.
   */
  agent?: string;
  /**
   * The ids of the teams the caller belongs to, directly or through
   * another team (#735), as the host's authentication resolved them: an
   * audience that names a team admits its members (D156). Empty for a
   * host that resolves none.
   */
  teams?: string[];
  /**
   * How the host authenticated the caller for this call (D200), which an
   * Approvals requirement's proof reads. `None` when the host reports
   * nothing, which proves nothing.
   */
  assurance?: Assurance;
  /**
   * The channel kind the call came over (D157, #606): `sms`, `email` or
   * another a channel adapter names, for a reply or an inbound message
   * the host runs as its sender, which Comments records as a message's
   * `via`. `None` for a call over the host's own API, which names none.
   */
  channel?: string;
  /**
   * True when `permissions` are the answers of a matcher of the host's
   * own (D103): each permission the host asked its matcher about and
   * was granted, and no other. The core then holds the caller to those
   * names alone, by equality, and asks its own matcher nothing
   * ([`Caller::holds`]): a permission the host did not ask about is one
   * the caller does not hold, so the core never admits what the host's
   * matcher would refuse.
   */
  exactPermissions?: boolean;
}

/**
 * A refused command.
 */
export interface Refusal {
  code: string;
  /**
   * The HTTP status: the code's.
   */
  status: number;
  /**
   * The engine's class for the refusal: `EngineError`,
   * `BehaviorVetoError`, `SchemaDocumentError`, `InstanceValidationError`,
   * `OperationParamsError`, `CreateParamsError`, `PreconditionsError`,
   * `IncompatibleChangeError`, `BehaviorError`, or `Error` for an internal
   * failure.
   */
  class: string;
  message: string;
  /**
   * The class's members beyond the code and the message, as the
   * scenario corpus records them; `None` for a plain `EngineError`.
   * Boxed, so a result that may hold a refusal stays small.
   */
  details?: JsonObject;
}

/**
 * A write of a row the table's change trigger wrote to the outbox (D103):
 * what it did, when (epoch milliseconds, the database's clock), and the row
 * before it (none for an insert) and after it (none for a delete).
 */
export interface RowChange {
  write: string;
  at: number;
  before?: RowImage;
  after?: RowImage;
  /**
   * Where a command that ran the write before left off, as its result
   * gave it (`{ "resume": ... }`): a write that concerns more rows than
   * one command writes ([`crate::Behavior::concerns`]) is run again with
   * it, until a result gives none. Absent for the first command.
   */
  resume?: unknown;
}

/**
 * A row's fields as a write found or left them: its own fields by name and
 * its uses' owned fields by use id and declared name, a field with no
 * value absent.
 */
export interface RowImage {
  own?: JsonObject;
  owned?: Record<string, JsonObject>;
}

/**
 * One row of a use's shared table as the host read it
 * ([`ReadRequest::SharedRow`]): its key, its values by the declared field's
 * name, the key's field left out and a NULL column absent, and the version
 * its next write is held to, 1 when it was inserted and one more with each
 * update.
 */
export interface SharedRow {
  key: string;
  values: unknown;
  version: number;
}

/**
 * What happens to a row of a shared table. The list of kinds is open, so
 * a host matches it with a fallback arm.
 */
export type SharedRowChange =
  | { kind: 'insert'; values: JsonObject }
  | { kind: 'update'; expectedVersion: number; values: JsonObject }
  | { kind: 'delete'; expectedVersion: number };

/**
 * One sub-table row as the host read it: its key and its values by the
 * declared field's name, the key's field left out, a NULL column absent.
 */
export interface SubRow {
  key: string;
  values: unknown;
}

/**
 * What happens to a sub-table row. The list of kinds is open, so a host
 * matches it with a fallback arm.
 */
export type SubRowChange =
  | { kind: 'insert'; values: JsonObject }
  | { kind: 'update'; values: JsonObject }
  | { kind: 'delete' };
