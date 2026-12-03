import { Generic, Identity } from "superscalar";
import { Nullable } from "@superschematic/schema";
import { AutoGenerate, Constants, Relation, Workflow, key } from "@superschematic/db";

// The categories every team's named states fall in: the states of an
// issue's Workflow, which every rule reads (#817).
export enum TeamStateCategory {
  Backlog = "backlog",
  Todo = "todo",
  InProgress = "in_progress",
  Done = "done",
  Canceled = "canceled"
}

// A team, which names its own states.
export abstract class Team {
  @key
  id: AutoGenerate<Identity.UUID>;
  name: string;
}

// A named state of one team ("Ready for QA"), in one category. Its
// category is frozen, so a named state an issue is in never moves to
// another category.
export abstract class TeamState implements Constants<TeamState, { fields: ["category"] }> {
  @key
  id: AutoGenerate<Identity.UUID>;
  name: string;
  category: TeamStateCategory;
  position: Generic.Int64;
  team: Relation<Team>;
}

// An issue of a team, whose status is a Workflow bound to its team's named
// states (#817): a transition to a named state moves the status to its
// category and sets state in the same command.
export abstract class Issue {
  @key
  id: AutoGenerate<Identity.UUID>;
  title: string;
  team: Relation<Team>;
  status: Workflow<{
    states: ["backlog", "todo", "in_progress", "done", "canceled"];
    transitions: [
      { from: "backlog"; to: "todo" },
      { from: "todo"; to: "in_progress"; permission: "issues.start" },
      { from: "in_progress"; to: "todo" },
      { from: "in_progress"; to: "done" },
      { from: "todo"; to: "canceled" },
      { from: "backlog"; to: "canceled" }
    ];
    named: { field: "state"; category: "category"; within: "team"; order: "position" };
  }>;
  state: Nullable<Relation<TeamState, { onDelete: "RESTRICT" }>>;
}
