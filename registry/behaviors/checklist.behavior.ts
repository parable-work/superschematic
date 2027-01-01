// The compiler derives the Checklist declaration from this class.
import { Temporal } from "superscalar";
import { declaresBehavior, subTable, type Integer, type JsonSchema, type Names } from "@superschematic/db";
import type { Named } from "./refinements";

type Name = JsonSchema<string, { pattern: "^[A-Za-z][A-Za-z0-9_-]{0,63}$" }>;
type RequiredItems = JsonSchema<Name[], { minItems: 1; maxItems: 64; uniqueItems: true }>;

interface Item {
  /** Permission to record or withdraw this check. */
  permission?: Named;
  /** Editing one of these own fields invalidates this item. */
  resetOn?: JsonSchema<Names<string, "field">[], { maxItems: 64; uniqueItems: true }>;
}

interface ChecklistConfig {
  /** Named requirements, each with its own permission and reset rules. */
  items: JsonSchema<Record<Name, Item>, { minProperties: 1; maxProperties: 64 }>;
  /** States and the checks required to enter each of them. */
  gates: JsonSchema<Record<Name, RequiredItems>, { minProperties: 1 }>;
  /** Workflow field, required when the table has several. */
  status?: Names<string, "workflow">;
  /** States where checks and the fields they cover cannot change. */
  frozenIn?: JsonSchema<Names<string, "state">[], { uniqueItems: true }>;
}

interface RecordCheck {
  /** The name of a configured item. */
  item: Name;
  /** False withdraws completion. */
  complete: boolean;
  /** Evidence or the reason for withdrawal. */
  evidence: JsonSchema<string, { minLength: 1; maxLength: 2048 }>;
}

interface Check {
  item: string;
  complete: boolean;
  evidence: string;
  actor: string;
  changedAt: Integer;
  invalidatedAt?: Integer;
}

interface Summary {
  /** Latest record for each item that has been checked. */
  checks: Check[];
  /** Outstanding requirements by destination state. */
  missing: Record<string, string[]>;
}

enum ChecklistVeto {
  /** Required checks are missing, withdrawn or invalidated. */
  checks_missing,
  /** This state freezes checks and their underlying fields. */
  checks_closed,
}

/** Records evidence for a set of requirements and guards Workflow transitions. */
@declaresBehavior({ requires: ["Workflow"], vetoes: ChecklistVeto })
export abstract class Checklist<C extends ChecklistConfig> {
  /**
   * Records the caller, time and evidence for one item, replacing its previous record.
   * @writes
   * @checks items.*.permission
   */
  abstract recordCheck(params: RecordCheck): Summary;

  /** Lists the current checks and the items still needed to enter each gated state. */
  abstract getChecklist(): Summary;

  /** Latest evidence per requirement. */
  @subTable({ key: "item" })
  static checks = class {
    item: string;
    complete: boolean;
    evidence: string;
    actor: string;
    changedAt: Temporal.DateTime;
    invalidatedAt?: Temporal.DateTime;
    /** Digest of the own fields covered by this check, never returned to callers. */
    inputs: string;
  };
}
