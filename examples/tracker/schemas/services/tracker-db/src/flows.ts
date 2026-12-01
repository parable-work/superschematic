// The Workflow configs of the tracker's tables, read by the schema with
// typeof.

// An issue's status. The five open states move freely among each other, as
// a board's columns do, each may close as done, canceled or duplicate, and
// a closed issue reopens. A state a transition leaves is not terminal, so
// finished names each closed state's outcome, which the rules that close a
// parent and complete a project read.
export const issueFlow = {
  states: ["triage", "backlog", "todo", "in_progress", "in_review", "done", "canceled", "duplicate"],
  initial: "backlog",
  transitions: [
    { from: ["triage", "backlog", "todo", "in_progress", "in_review"], to: ["triage", "backlog", "todo", "in_progress", "in_review"] },
    { from: ["triage", "backlog", "todo", "in_progress", "in_review"], to: ["done", "canceled", "duplicate"], permission: "issues.close" },
    { from: ["done", "canceled", "duplicate"], to: ["backlog", "todo"] },
  ],
  finished: { done: "success", canceled: "neutral", duplicate: "neutral" },
  repeat: "unchanged",
} as const;

// A project's status. Completing and canceling need planning.write, which
// the core checks beside the route's own guard.
export const projectFlow = {
  states: ["backlog", "planned", "started", "paused", "completed", "canceled"],
  initial: "backlog",
  transitions: [
    { from: ["backlog", "planned", "started", "paused"], to: ["backlog", "planned", "started", "paused"] },
    { from: ["backlog", "planned", "started", "paused"], to: ["completed", "canceled"], permission: "planning.write" },
    { from: ["completed", "canceled"], to: "started" },
  ],
  finished: { completed: "success", canceled: "neutral" },
  repeat: "unchanged",
} as const;

// A cycle's status, which its Timers move at its start and its end.
export const cycleFlow = {
  states: ["upcoming", "active", "completed"],
  initial: "upcoming",
  transitions: [
    { from: "upcoming", to: "active" },
    { from: "active", to: "completed" },
  ],
  outcomes: { completed: "success" },
  repeat: "unchanged",
} as const;
