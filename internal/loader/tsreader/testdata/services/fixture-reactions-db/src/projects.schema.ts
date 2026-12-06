import { Identity } from "superscalar";
import { AutoGenerate, Reactions, Relation, Workflow, key } from "@superschematic/db";
import { projectFlow, taskFlow } from "./flows";

// A project (D103): its status is a Workflow, which its tasks move. It is
// done once every task is done with success, and failed once one fails. The
// rules hear Task's writes through task.project, whoever makes them. Its
// headline is the title of the task that last started, which that task's
// rule sets (#818).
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
