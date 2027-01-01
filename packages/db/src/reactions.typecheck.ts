// Type-level checks of Reactions<T, C> (D103). Nothing imports this file:
// `bun run typecheck`, which `make ts` runs, checks it, and fails on an
// expected error (@ts-expect-error) that no longer errors.
import type { Reactions, Relation, Workflow } from "./index";

// The carrier imposes no members: a table implements it with its own
// fields alone, and its first type argument is the table itself. An
// allTerminal or anyTerminal rule names the linking table and its relation
// field, which points at this table.
export abstract class Project implements Reactions<Project, {
  rules: [
    { when: { allTerminal: { schema: "Task"; link: "project"; outcomes: ["success"] } }; then: { transition: "done" } },
    { when: { anyTerminal: { schema: "Task"; link: "project"; outcomes: ["failure"] } }; then: { transition: "failed" } }
  ];
}> {
  id: string;
  name: string;
  status: Workflow<{ states: ["active", "done", "failed"]; transitions: [{ from: "active"; to: "done" }, { from: "active"; to: "failed" }] }>;
}

// A changes rule names a field of the table, and a then's link one of its
// relations.
export abstract class Task implements Reactions<Task, {
  rules: [
    { when: { enters: "doing" }; then: { link: "project"; transition: "active" } },
    { when: { changes: { field: "priority"; to: "urgent" } }; then: { transition: "doing" } }
  ];
}> {
  id: string;
  priority?: string;
  project: Relation<Project>;
  status: Workflow<{ states: ["todo", "doing"]; transitions: [{ from: "todo"; to: "doing" }] }>;
}

// A then sets own fields of the row, or of the row its link points at
// (#818): each to a string, a number, a boolean, null or a field of the row
// the rule heard, which is the row itself for an enters or a changes rule
// and a row of the linking table for an allTerminal or an anyTerminal rule.
export abstract class Sprint implements Reactions<Sprint, {
  rules: [
    { when: { anyTerminal: { schema: "Card"; link: "sprint"; outcomes: ["failure"] } }; then: { set: { headline: { field: "title" }; open: false } } }
  ];
}> {
  id: string;
  headline?: string;
  open: boolean;
  status: Workflow<{ states: ["running", "closed"]; transitions: [{ from: "running"; to: "closed" }] }>;
}
export abstract class Card implements Reactions<Card, {
  rules: [
    { when: { enters: "done" }; then: { set: { assignee: null; points: 0; note: { field: "title" } } } },
    { when: { enters: "doing" }; then: { link: "sprint"; set: { headline: { field: "title" }; open: true } } },
    { when: { changes: { field: "points" } }; then: { link: "sprint"; transition: "closed" } }
  ];
}> {
  id: string;
  title: string;
  note?: string;
  points?: number;
  assignee?: string;
  sprint: Relation<Sprint>;
  status: Workflow<{ states: ["doing", "done"]; transitions: [{ from: "doing"; to: "done" }] }>;
}

// A then may move and set as one step (#1253), the row or the row its link
// points at, whose own fields the set names.
export abstract class Step implements Reactions<Step, {
  rules: [
    { when: { changes: { field: "log"; to: "go" } }; then: { transition: "failed"; set: { log: null; cause: { field: "log" } } } },
    { when: { enters: "failed" }; then: { link: "sprint"; transition: "closed"; set: { headline: { field: "cause" }; open: false } } }
  ];
}> {
  id: string;
  log?: string;
  cause?: string;
  sprint: Relation<Sprint>;
  status: Workflow<{ states: ["running", "failed"]; transitions: [{ from: "running"; to: "failed" }] }>;
}

// A then with each sets the fields of the rows of another table whose
// relation points at the row, the unfinished ones alone with unfinished;
// next sets a relation to the row that follows the one it points at, by a
// field within another of the table it points at (#818).
export abstract class Cycle implements Reactions<Cycle, {
  rules: [
    { when: { enters: "completed" }; then: { each: { schema: "Issue"; link: "cycle"; unfinished: true }; set: { cycle: { next: { by: "startsAt"; within: "team" } }; carried: true } } }
  ];
}> {
  id: string;
  startsAt: string;
  team: string;
  status: Workflow<{ states: ["active", "completed"]; transitions: [{ from: "active"; to: "completed" }] }>;
}
export abstract class Issue implements Reactions<Issue, {
  rules: [
    { when: { enters: "doing" }; then: { set: { cycle: { next: { by: "startsAt"; within: "team" } } } } }
  ];
}> {
  id: string;
  carried?: boolean;
  cycle?: Relation<Cycle>;
  status: Workflow<{ states: ["todo", "doing"]; transitions: [{ from: "todo"; to: "doing" }] }>;
}

// { literal } gives a field any value, a time, a UUID or a JSON value among
// them, and { key: true } the key of the row the rule heard (#818).
export abstract class Ticket implements Reactions<Ticket, {
  rules: [
    { when: { enters: "done" }; then: { set: { closedAt: { literal: "2026-01-01T00:00:00Z" }; meta: { literal: { by: "rule" } }; parent: { key: true } } } }
  ];
}> {
  id: string;
  closedAt?: string;
  meta?: unknown;
  parent?: Relation<Ticket>;
  status: Workflow<{ states: ["open", "done"]; transitions: [{ from: "open"; to: "done" }] }>;
}
// @ts-expect-error a key is { key: true }
type KeyIsTrue = Reactions<Ticket, { rules: [{ when: { enters: "done" }; then: { set: { parent: { key: false } } } }] }>;

// A config read with typeof from a constant declared as const, which names
// the Workflow it reads by its field.
const shipmentReactions = {
  status: "delivery",
  rules: [{ when: { enters: "lost" }, then: { transition: "lost" } }],
} as const;
export abstract class Shipment implements Reactions<Shipment, typeof shipmentReactions> {
  id: string;
  delivery: Workflow<{ states: ["moving", "lost"]; transitions: [{ from: "moving"; to: "lost" }] }>;
}

// A changes rule's field, a then's link and the status name a field of the
// table.
// @ts-expect-error a changes rule names a field of the table
type NoSuchField = Reactions<Task, { rules: [{ when: { changes: { field: "colour" } }; then: { transition: "doing" } }] }>;
// @ts-expect-error a then's link names a field of the table
type NoSuchLink = Reactions<Task, { rules: [{ when: { enters: "doing" }; then: { link: "parent"; transition: "active" } }] }>;
// @ts-expect-error status names a field of the table
type NoSuchStatus = Reactions<Task, { rules: [{ when: { enters: "doing" }; then: { transition: "doing" } }]; status: "phase" }>;
// @ts-expect-error an anyTerminal rule lists its outcomes
type NoOutcomes = Reactions<Project, { rules: [{ when: { anyTerminal: { schema: "Task"; link: "project" } }; then: { transition: "failed" } }] }>;
// @ts-expect-error a then names its transition, its set or both
type NoTransition = Reactions<Task, { rules: [{ when: { enters: "doing" }; then: { link: "project" } }] }>;
// @ts-expect-error a set beside a transition names a field of its target too
type NoSuchSetBesideAMove = Reactions<Card, { rules: [{ when: { enters: "done" }; then: { link: "sprint"; transition: "closed"; set: { note: "x" } } }] }>;
// @ts-expect-error a transition beside a set is a state
type NoStateBesideASet = Reactions<Card, { rules: [{ when: { enters: "done" }; then: { transition: 1; set: { note: "x" } } }] }>;
// @ts-expect-error a set names a field of the table
type NoSuchSet = Reactions<Card, { rules: [{ when: { enters: "done" }; then: { set: { colour: "red" } } }] }>;
// @ts-expect-error a set through a link names a field of the table it points at
type NoSuchLinkedSet = Reactions<Card, { rules: [{ when: { enters: "doing" }; then: { link: "sprint"; set: { note: "x" } } }] }>;
// @ts-expect-error a set through a link names one of the table's relations
type NoSuchSetLink = Reactions<Card, { rules: [{ when: { enters: "doing" }; then: { link: "title"; set: { open: true } } }] }>;
// @ts-expect-error a field of the row an enters rule heard is the table's
type NoSuchHeard = Reactions<Card, { rules: [{ when: { enters: "done" }; then: { set: { note: { field: "headline" } } } }] }>;
// @ts-expect-error a value is a string, a number, a boolean, null, { field } or { next }
type NoSuchValue = Reactions<Card, { rules: [{ when: { enters: "done" }; then: { set: { note: ["x"] } } }] }>;
// @ts-expect-error each sets, and moves nothing
type EachMoves = Reactions<Sprint, { rules: [{ when: { enters: "closed" }; then: { each: { schema: "Card"; link: "sprint" }; transition: "closed" } }] }>;
// @ts-expect-error each sets, and moves nothing beside the set
type EachMovesAndSets = Reactions<Sprint, { rules: [{ when: { enters: "closed" }; then: { each: { schema: "Card"; link: "sprint" }; transition: "closed"; set: { note: "x" } } }] }>;
// @ts-expect-error each names its rows, and no link too
type EachAndLink = Reactions<Card, { rules: [{ when: { enters: "done" }; then: { each: { schema: "Card"; link: "sprint" }; link: "sprint"; set: { note: "x" } } }] }>;
// @ts-expect-error next names by and within
type NoWithin = Reactions<Card, { rules: [{ when: { enters: "done" }; then: { set: { sprint: { next: { by: "headline" } } } } }] }>;
// @ts-expect-error next names fields of the table the relation points at
type NoSuchNextField = Reactions<Card, { rules: [{ when: { enters: "done" }; then: { set: { sprint: { next: { by: "title"; within: "open" } } } } }] }>;
// @ts-expect-error next sets a relation
type NextOfAField = Reactions<Card, { rules: [{ when: { enters: "done" }; then: { set: { note: { next: { by: "headline"; within: "open" } } } } }] }>;

export type Refused =
  | NoSuchField
  | NoSuchLink
  | NoSuchStatus
  | NoOutcomes
  | NoTransition
  | NoSuchSetBesideAMove
  | NoStateBesideASet
  | NoSuchSet
  | NoSuchLinkedSet
  | NoSuchSetLink
  | NoSuchHeard
  | NoSuchValue
  | EachMoves
  | EachMovesAndSets
  | EachAndLink
  | NoWithin
  | NoSuchNextField
  | NextOfAField;
