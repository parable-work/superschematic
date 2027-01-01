// Check each table or field wrapper against its registered configSchema.
// A concrete table exercises both own-field and relation-key narrowing.
import type { BehaviorConfigSchemas } from "@superschematic/schema";
import type { Equal, Matches } from "../../schema/src/behavior-config-match.typecheck";
import type * as DB from "./index";

type Row = { value: string; owner: DB.Relation<{ id: string; rank: number }> };

// ir.ExpandTransitionLists expands each pair of state lists into transitions
// before the registry checks them. Preserve every other member as written.
type State<T> = T extends readonly (infer S)[] ? S : T;
type ExpandedTransition<T> = { [K in keyof T]: K extends "from" | "to" ? State<T[K]> : T[K] };
type ExpandedWorkflow = Omit<DB.WorkflowConfig, "transitions"> & {
  readonly transitions: readonly ExpandedTransition<DB.WorkflowConfig["transitions"][number]>[];
};

type TableConfigs = {
  Aliased: DB.AliasedConfig;
  Approvals: DB.ApprovalsOn<Row>;
  Blueprint: DB.BlueprintOn<Row>;
  Budget: DB.BudgetOn<Row>;
  Calendar: DB.CalendarOn<Row>;
  Checklist: DB.ChecklistOn<Row>;
  Collaborative: DB.CollaborativeOn<Row>;
  Comments: DB.CommentsOn;
  Constants: DB.ConstantsOn<Row>;
  Dependencies: DB.DependenciesOn<Row>;
  Derived: DB.DerivedOn<Row>;
  EffectiveDates: DB.EffectiveDatesOn;
  Evidence: DB.EvidenceOn;
  ExternalAction: DB.ExternalActionOn;
  Formulas: DB.FormulasOn<Row, "set", "prior">;
  Holds: DB.HoldsOn<Row>;
  Lease: DB.LeaseOn<Row>;
  Moderation: DB.ModerationOn<Row>;
  Numbering: DB.NumberingConfig;
  Ordered: DB.OrderedConfig;
  Payments: DB.PaymentsOn<Row>;
  Pool: DB.PoolOn<Row>;
  Presence: DB.PresenceOn<Row>;
  Provenance: DB.ProvenanceOn<Row>;
  Reactions: DB.ReactionsOn<Row>;
  Reconcile: DB.ReconcileConfig;
  Recurrence: DB.RecurrenceOn<Row>;
  Retries: DB.RetriesOn<Row>;
  Revisions: DB.RevisionsOn;
  Rollups: DB.RollupsOn<Row>;
  Schedules: DB.SchedulesOn<Row>;
  Seats: DB.SeatsOn<Row>;
  ServiceClock: DB.ServiceClockOn;
  StateRules: DB.StateRulesOn<Row>;
  Stock: DB.StockOn<Row>;
  Timers: DB.TimersOn<Row>;
  Tree: DB.TreeOn<Row>;
  Waitlist: DB.WaitlistOn<Row>;
  Workflow: ExpandedWorkflow;
};

// On a table, Assignment is a Seats bundle with its own settings.
declare function holds<T extends true>(): void;
holds<Equal<keyof TableConfigs, Exclude<keyof BehaviorConfigSchemas, "Assignment">>>();

// Members reserved for General schemas or unsupported by table wrappers.
type LeftOut = {
  Blueprint: "from";
  Comments: "anchorPermission" | "composeTimeoutMs" | "deliverPermission" | "deliveryRetentionMs" | "maxAttempts" | "maxDrafts" | "retryBackoffMs";
  Reactions: "rules[].when.holds" | "rules[].when.revised";
  Timers: "sweepMs";
};

type TableChecks = {
  [Name in keyof TableConfigs]: Matches<TableConfigs[Name], BehaviorConfigSchemas[Name], Name extends keyof LeftOut ? LeftOut[Name] : never>;
};

declare function checkTables<T extends Record<keyof TableConfigs, true>>(): void;
checkTables<TableChecks>();

// Narrowing a dictionary to a table's field names still checks the entries.
type FormulaFields = Pick<BehaviorConfigSchemas["Formulas"], "fields">;
type WithoutRevision = { fields: { value?: Omit<DB.FormulaFieldOn<Row>, "revision"> } };
holds<Matches<WithoutRevision, FormulaFields, `fields.${string}.revision`>>();
// @ts-expect-error the optional revision is missing without an explicit exception
holds<Matches<WithoutRevision, FormulaFields>>();
