// Type-level checks of behavior.ts against the behaviors' config schemas
// (behavior-config-schemas.ts, which go run ./internal/tools/behaviorconfigtypes
// writes from each declaration's configSchema). Nothing imports this file:
// `bun run typecheck`, which `make ts` runs, checks it, and fails when a
// behavior's configSchema moves and behavior.ts does not.
//
// behavior.ts is an engine type's form of each config, by hand: it names
// its parts, says in TypeScript what the schema says with if, prefixItems
// and the engine's checks, and leaves out what an engine type refuses. So
// for each behavior these hold:
//   - every config the type accepts, the schema accepts (sound);
//   - the type names no member the schema lacks, at any depth;
//   - the members of the schema the type leaves out, at any depth, are the
//     ones listed here: a table's alone, which the engine refuses on an
//     engine type (D104), or one an engine type does not read.
// A member a configSchema gains fails the last check until behavior.ts
// gives it or the list here names it.
import type {
  ApprovalsConfig,
  AssignmentConfig,
  BehaviorConfigs,
  BlueprintConfig,
  BudgetConfig,
  BudgetMeter,
  CalendarConfig,
  CommentsBlockKind,
  CommentsConfig,
  ConstantsConfig,
  DependenciesConfig,
  DerivedConfig,
  FormulasConfig,
  HoldsConfig,
  LeaseConfig,
  NumberingConfig,
  OrderedConfig,
  PaymentsConfig,
  PresenceConfig,
  ProvenanceConfig,
  ReactionsConfig,
  RetriesConfig,
  RevisionsConfig,
  RollupConfig,
  RollupsConfig,
  StateRule,
  StateRulesConfig,
  StockConfig,
  TimersConfig,
  WorkflowConfig,
  WorkflowOutcome,
} from "./behavior";
import type {
  ApprovalsConfigSchema,
  AssignmentConfigSchema,
  GeneralBehaviorConfigSchemas,
  BlueprintConfigSchema,
  BudgetConfigSchema,
  CalendarConfigSchema,
  CommentsConfigSchema,
  ConstantsConfigSchema,
  DependenciesConfigSchema,
  DerivedConfigSchema,
  FormulasConfigSchema,
  HoldsConfigSchema,
  LeaseConfigSchema,
  NumberingConfigSchema,
  OrderedConfigSchema,
  PaymentsConfigSchema,
  PresenceConfigSchema,
  ProvenanceConfigSchema,
  ReactionsConfigSchema,
  RetriesConfigSchema,
  RevisionsConfigSchema,
  RollupsConfigSchema,
  StateRulesConfigSchema,
  StockConfigSchema,
  TimersConfigSchema,
  WorkflowConfigSchema,
} from "./behavior-config-schemas";

import type { ElementOf, Equal, Matches } from "./behavior-config-match.typecheck";

declare function holds<T extends true>(): void;

// Every behavior BehaviorConfigs lists has a config schema, and every
// behavior an engine runs is listed.
holds<Equal<keyof BehaviorConfigs, keyof GeneralBehaviorConfigSchemas>>();

// An engine type's Workflow names no by, overridePermission, repeat,
// finished (D113) or named (#817).
holds<Matches<WorkflowConfig, WorkflowConfigSchema, "finished" | "named" | "overridePermission" | "repeat" | "transitions[].by">>();
holds<Equal<WorkflowOutcome, ElementOf<NonNullable<DependenciesConfigSchema["satisfiedBy"]>>>>();
// events is a table's alone (#713).
holds<Matches<CommentsConfig, CommentsConfigSchema, "events">>();
holds<Equal<CommentsBlockKind, ElementOf<NonNullable<CommentsConfigSchema["blocks"]>>>>();
holds<Matches<RevisionsConfig, RevisionsConfigSchema>>();
holds<Matches<DependenciesConfig, DependenciesConfigSchema>>();
// exemptions is a table's alone.
holds<Matches<RollupsConfig, RollupsConfigSchema, `rollups.${string}.exemptions`>>();
holds<Equal<RollupConfig["function"], RollupsConfigSchema["rollups"][string]["function"]>>();
// status names one of a table's Workflows; an engine type has one, and
// the engine does not read it. set writes a table's own fields, and each
// names the rows of another table it writes (#818), which the build holds
// to the tables.
holds<Matches<ReactionsConfig, ReactionsConfigSchema, "rules[].then.each" | "rules[].then.set" | "status">>();
holds<Matches<ConstantsConfig, ConstantsConfigSchema, "oneWay">>();
holds<Matches<StateRulesConfig, StateRulesConfigSchema, "status" | `states.${string}.by`>>();
holds<Equal<StateRule["frozen"], StateRulesConfigSchema["states"][string]["frozen"]>>();
holds<
  Matches<
    ApprovalsConfig,
    ApprovalsConfigSchema,
    | "status"
    | `gates.${string}.${
        | "agentRole"
        | "callers"
        | "excludeCreatorPerson"
        | "excludeSubjectsIn"
        | "floorFrom"
        | "pinOn"
        | "pinned"
        | "proof"
        | "proofWithinMs"
        | "receipts"
        | "recheckPermission"
        | "requirementsFrom"
        | "resetOn"
        | "when"}`
  >
>();
holds<Matches<NumberingConfig, NumberingConfigSchema>>();
holds<Equal<NumberingConfig["reset"], NumberingConfigSchema["reset"]>>();
// As Reactions' status.
holds<Matches<TimersConfig, TimersConfigSchema, "status">>();
holds<Matches<DerivedConfig, DerivedConfigSchema>>();
holds<Matches<FormulasConfig, FormulasConfigSchema>>();
holds<Matches<OrderedConfig, OrderedConfigSchema>>();
holds<Matches<ProvenanceConfig, ProvenanceConfigSchema>>();
holds<Matches<LeaseConfig, LeaseConfigSchema, "status" | "exemptCallers">>();
holds<Matches<AssignmentConfig, AssignmentConfigSchema>>();
holds<Matches<PresenceConfig, PresenceConfigSchema, "status" | "ttlByState">>();
holds<Matches<BlueprintConfig, BlueprintConfigSchema>>();
holds<Matches<BudgetConfig, BudgetConfigSchema, "observePermission" | "status" | `meters.${string}.window`>>();
// An engine type's meter resets daily or never: hourly, weekly, monthly
// and { everyMs } are a table's.
holds<Equal<Exclude<NonNullable<BudgetConfigSchema["meters"][string]["reset"]>, BudgetMeter["reset"]>, "hourly" | "weekly" | "monthly" | { readonly everyMs: number }>>();
holds<
  Matches<
    RetriesConfig,
    RetriesConfigSchema,
    "giveUpAfterMs" | "keyField" | "retryInto" | "status" | "then" | "window" | `classes.${string}.backoff`
  >
>();
holds<Matches<StockConfig, StockConfigSchema>>();
holds<Matches<CalendarConfig, CalendarConfigSchema>>();
// As Reactions' status: a table's, the field of its Workflow.
holds<Matches<HoldsConfig, HoldsConfigSchema, "status">>();
holds<Matches<PaymentsConfig, PaymentsConfigSchema>>();
holds<Equal<PaymentsConfig["capture"], PaymentsConfigSchema["capture"]>>();
holds<Equal<PaymentsConfig["afterRelease"], PaymentsConfigSchema["afterRelease"]>>();
holds<Equal<PaymentsConfig["require"], PaymentsConfigSchema["require"]>>();

// The checks catch what they are for: a member the schema lacks, one the
// type leaves out unlisted, and a config the schema refuses.
// @ts-expect-error the schema has no such member
holds<Matches<WorkflowConfig & { readonly guard: string }, WorkflowConfigSchema, "finished" | "overridePermission" | "repeat" | "transitions[].by">>();
// @ts-expect-error states is required, and left out unlisted
holds<Matches<Omit<WorkflowConfig, "states">, WorkflowConfigSchema, "finished" | "overridePermission" | "repeat" | "transitions[].by">>();
// @ts-expect-error a number is not a list of states
holds<Matches<Omit<WorkflowConfig, "states"> & { readonly states: number }, WorkflowConfigSchema, "finished" | "overridePermission" | "repeat" | "transitions[].by">>();
