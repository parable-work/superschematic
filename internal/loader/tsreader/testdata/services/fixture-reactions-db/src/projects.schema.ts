import { Identity, Temporal } from "superscalar";
import { AutoGenerate, Reactions, Relation, Workflow, key } from "@superschematic/db";
import { cycleFlow, issueFlow, projectFlow, taskFlow } from "./flows";

// A project (D103): its status is a Workflow, which its tasks move. It is
// done once every task is done with success, and failed once one fails. The
// rules hear Task's writes through task.project, whoever makes them. Its
// headline is the title of the task that last started, which that task's
// rule sets (#818), and the set stamps its updatedAt, as a repository's
// update would.
export abstract class Project implements Reactions<Project, {
  rules: [
    { when: { allTerminal: { schema: "Task"; link: "project"; outcomes: ["success"] } }; then: { transition: "done" } },
    { when: { anyTerminal: { schema: "Task"; link: "project"; outcomes: ["failure"] } }; then: { transition: "failed" } }
  ];
}> {
  @key
  id: AutoGenerate<Identity.UUID>;
  name: string;
  headline?: string;
  updatedAt: Temporal.DateTime;
  status: Workflow<typeof projectFlow>;
}

// A task of a project (D103): a task that starts moves its project to
// active, and one marked urgent starts. A task that starts gives its
// project its title as the headline, an update of the project, and one
// that is done clears its own priority, an update of itself (#818).
export abstract class Task implements Reactions<Task, {
  rules: [
    { when: { enters: "doing" }; then: { link: "project"; transition: "active" } },
    { when: { changes: { field: "priority"; to: "urgent" } }; then: { transition: "doing" } },
    { when: { enters: "doing" }; then: { link: "project"; set: { headline: { field: "title" } } } },
    { when: { enters: "done" }; then: { set: { priority: null } } }
  ];
}> {
  @key
  id: AutoGenerate<Identity.UUID>;
  title: string;
  priority?: string;
  project: Relation<Project>;
  status: Workflow<typeof taskFlow>;
}

// A cycle of a team (#818): a cycle that completes hands each of its
// unfinished issues to the next cycle of its team by start, each an update
// of the issue, and marks it carried over. A cycle with more than 200 such
// issues hands them over 200 a command, from a deadline on the cycle that
// goes on from the last issue.
export abstract class Cycle implements Reactions<Cycle, {
  rules: [
    {
      when: { enters: "completed" };
      then: {
        each: { schema: "Issue"; link: "cycle"; unfinished: true };
        set: { cycle: { next: { by: "startsAt"; within: "team" } }; carried: true };
      };
    }
  ];
}> {
  @key
  id: AutoGenerate<Identity.UUID>;
  name: string;
  team: string;
  startsAt: Temporal.DateTime;
  status: Workflow<typeof cycleFlow>;
}

// An issue in a cycle, or in none (#818). One that is done or dropped has
// an outcome, and stays in its cycle when the cycle completes.
export abstract class Issue {
  @key
  id: AutoGenerate<Identity.UUID>;
  title: string;
  carried?: boolean;
  cycle?: Relation<Cycle>;
  status: Workflow<typeof issueFlow>;
}
