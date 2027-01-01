// Type-level checks of Approvals<T, C> (D104). Nothing imports this file:
// `bun run typecheck`, which `make ts` runs, checks it, and fails on an
// expected error (@ts-expect-error) that no longer errors.
import { behavior } from "@superschematic/schema";
import type { Approvals, ApprovalsGateOn, ApprovalsOn, Workflow } from "./index";

// The carrier imposes no members: a table implements it with its own
// fields alone, and its first type argument is the table itself. Its
// proving gate keeps its sign-offs through every edit; its done gate's
// sign-offs name the version their signer read, and a change of the proof
// consumes them.
export abstract class Task implements Approvals<Task, {
  gates: {
    proving: { count: 1; permission: "tasks.review"; resetOn: [] };
    done: { count: 1; permission: "tasks.review"; resetOn: ["proof"]; pinned: true };
  };
}> {
  id: string;
  proof?: string;
  createdBy: string;
  status: Workflow<{ states: ["working", "proving", "done"]; transitions: [] }>;
  review: Workflow<{ states: ["pending", "reviewed"]; transitions: [] }>;
}

// status names the field whose Workflow the gates are of; a gate without
// resetOn follows resetOnChange.
const reviewGates: ApprovalsOn<Task> = { gates: { reviewed: { count: 2, permission: "tasks.review", excludeCreator: false } }, resetOnChange: false, status: "review" };
const agentGate: ApprovalsGateOn<Task> = { count: 1, permission: "tasks.review", callers: ["agent"], agentRole: true };
const pinnedGate: ApprovalsGateOn<Task> = { count: 1, permission: "tasks.review", pinned: true };

// resetOn lists the table's fields, pinned is a boolean, status names a
// field, and a gate keeps its count and permission.
// @ts-expect-error resetOn is a list of fields
type OneResetOn = Approvals<Task, { gates: { done: { count: 1; permission: "p"; resetOn: "proof" } } }>;
// @ts-expect-error a resetOn field is the table's
type NoSuchResetOn = Approvals<Task, { gates: { done: { count: 1; permission: "p"; resetOn: ["evidence"] } } }>;
// @ts-expect-error pinned is a boolean
type PinnedYes = Approvals<Task, { gates: { done: { count: 1; permission: "p"; pinned: "yes" } } }>;
// @ts-expect-error status names a field of the table
type NoSuchStatus = Approvals<Task, { gates: { done: { count: 1; permission: "p" } }; status: "phase" }>;
// @ts-expect-error a gate needs its permission
type NoPermission = Approvals<Task, { gates: { done: { count: 1 } } }>;

// D200: a gate written in the config names who counts, the proof, whom it
// excludes and when it applies; a gate that reads its requirements from
// rows names where, pins named fields and its own resetOn, and no
// requirement member.
export abstract class Change implements Approvals<Change, {
  gates: {
    ready: {
      from: ["open"];
      resetOn: [];
      pinOn: ["headSha"];
      requirementsFrom: { schema: "MergeRequirement"; link: "rule"; in: "rules" };
    };
    landed: {
      count: 1;
      permission: "changes.land";
      callers: ["person", "acting-for-person"];
      proof: "recent-sign-in";
      proofWithinMs: 600000;
      excludeCreatorPerson: true;
      excludeSubjectsIn: ["pushers"];
      recheckPermission: true;
      when: [{ field: "touchedPaths"; test: "every-matches"; values: ["**/*_test.go"]; negate: true }];
    };
  };
}> {
  id: string;
  headSha: string;
  rules?: string[];
  pushers?: string[];
  touchedPaths?: string[];
  createdBy: string;
  createdFor?: string;
  status: Workflow<{ states: ["open", "ready", "landed"]; transitions: [] }>;
}

const rowsGate: ApprovalsGateOn<Change> = { resetOn: [], requirementsFrom: { schema: "MergeRequirement", link: "rule", in: "rules" } };

// @ts-expect-error agentRole is a boolean
type InvalidAgentRole = Approvals<Change, { gates: { done: { count: 1; permission: "p"; agentRole: "yes" } } }>;
// @ts-expect-error a row supplies its own requirement, including agentRole
type RowsWithAgentRole = Approvals<Change, { gates: { ready: { agentRole: true; resetOn: []; requirementsFrom: { schema: "R"; link: "rule" } } } }>;
// @ts-expect-error a gate that reads rows names no count: each row holds its own
type RowsWithCount = Approvals<Change, { gates: { ready: { count: 1; resetOn: []; requirementsFrom: { schema: "R"; link: "rule" } } } }>;
// @ts-expect-error a gate that reads rows names its resetOn
type RowsWithoutResetOn = Approvals<Change, { gates: { ready: { requirementsFrom: { schema: "R"; link: "rule" } } } }>;
// @ts-expect-error in names a field of the table
type NoSuchIn = Approvals<Change, { gates: { ready: { resetOn: []; requirementsFrom: { schema: "R"; link: "rule"; in: "ruleList" } } } }>;
// @ts-expect-error pinOn names fields of the table
type NoSuchPin = Approvals<Change, { gates: { ready: { count: 1; permission: "p"; pinOn: ["sha"] } } }>;
// @ts-expect-error callers are person, acting-for-person and agent
type NoSuchCaller = Approvals<Change, { gates: { ready: { count: 1; permission: "p"; callers: ["robot"] } } }>;
// @ts-expect-error a condition names a field of the table
type NoSuchConditionField = Approvals<Change, { gates: { ready: { count: 1; permission: "p"; when: [{ field: "size"; test: "contains"; values: ["x"] }] } } }>;

// An engine type's @behavior("Approvals", ...) takes @superschematic/schema's
// config, which has none of resetOn, pinned and status.
// @ts-expect-error resetOn is a table's Approvals'
@behavior("Approvals", { gates: { a: { count: 1, permission: "p", resetOn: [] } } })
export abstract class EngineExpense {}
// @ts-expect-error pinned is a table's Approvals'
@behavior("Approvals", { gates: { a: { count: 1, permission: "p", pinned: true } } })
export abstract class EngineRelease {}
// @ts-expect-error status is a table's Approvals'
@behavior("Approvals", { gates: { a: { count: 1, permission: "p" } }, status: "s" })
export abstract class EngineDocument {}
@behavior("Approvals", { gates: { a: { count: 1, permission: "p", excludeCreator: false } }, resetOnChange: false })
export abstract class EngineMemo {}

export const checked: readonly unknown[] = [reviewGates, pinnedGate, rowsGate];
export type Refused =
  | OneResetOn
  | NoSuchResetOn
  | PinnedYes
  | NoSuchStatus
  | NoPermission
  | RowsWithCount
  | RowsWithoutResetOn
  | NoSuchIn
  | NoSuchPin
  | NoSuchCaller
  | NoSuchConditionField;
