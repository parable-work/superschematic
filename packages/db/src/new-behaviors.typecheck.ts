// The wrappers add no required members to the classes that compose them.
// `bun run typecheck` checks each usage and each expected failure.
import type {
  Checklist, ChecklistOn, Evidence, EvidenceOn, ServiceClock, ServiceClockOn, Workflow,
} from "./index";

export abstract class Source implements Evidence<Source, {}> {
  id: string;
  text: string;
}

export abstract class Decision
  implements
    Evidence<Decision, {
      schemas: ["Source"];
      gatedStates: ["published"];
      reviewPermission: "docs.review";
    }>,
    Checklist<Decision, {
      items: { proofread: { permission: "docs.edit"; resetOn: ["body"] } };
      gates: { published: ["proofread"] };
      frozenIn: ["published"];
    }>,
    ServiceClock<Decision, {
      active: ["draft"];
      paused: ["waiting"];
      stopped: ["published"];
      timeZone: "America/New_York";
      hours: { mon: [["09:00", "17:00"]]; tue: [["09:00", "12:00"], ["13:00", "17:00"]] };
      holidays: ["2027-01-01"];
      calendarVersion: "winter";
      targetMs: 7200000;
      warningMs: 3600000;
    }>
{
  id: string;
  body: string;
  status: Workflow<{
    states: ["draft", "waiting", "published"];
    transitions: [
      { from: "draft"; to: "waiting" },
      { from: "waiting"; to: "draft" },
      { from: "draft"; to: "published" }
    ];
  }>;
}

// @ts-expect-error A review needs the reviewer's permission.
type IncompleteReview = Evidence<Decision, { schemas: ["Source"]; gatedStates: ["published"] }>;
// @ts-expect-error A source has no gate or Workflow selection of its own.
const sourceWithStatus: EvidenceOn = { status: "status" };
// @ts-expect-error A reset must refer to a field of the decision.
type MissingInput = Checklist<Decision, { items: { proofread: { resetOn: ["notes"] } }; gates: { published: ["proofread"] } }>;
// @ts-expect-error Each state lists its required items.
const badGate: ChecklistOn<Decision> = { items: { proofread: {} }, gates: { published: "proofread" } };
// @ts-expect-error A clock must identify its calendar version.
type NoCalendarVersion = ServiceClock<Decision, { active: ["draft"]; stopped: ["published"]; timeZone: "UTC"; hours: {}; targetMs: 1000 }>;
// @ts-expect-error Opening hours are pairs of local clock times.
const badHours: ServiceClockOn["hours"] = { mon: [["09:00"]] };

export type Refused = IncompleteReview | MissingInput | NoCalendarVersion;
