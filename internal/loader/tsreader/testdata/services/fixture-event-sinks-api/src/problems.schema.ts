import { Generic, Identity } from "superscalar";
import { auth, behaviorOperations, behaviorWorker } from "@superschematic/api";
import { Problem } from "@schemas/fixture-schedules-db";

// A problem's wake-ups and status operations (D104), for any signed-in
// caller: the core decides who may set a wake-up (problems.schedule) and when
// it runs.
@behaviorOperations(Problem)
@auth
export abstract class ProblemActions {}

// What the host sink wake is handed when a wake-up of a problem runs
// (#1096): the problem, the schedule and which run of it, its kind, when it
// fired and when it runs next, the event's id, which a host tells a repeat
// by, and where it came from.
export abstract class ProblemWoke {
  problem: Identity.UUID;
  schedule: string;
  run: Generic.Int64;
  kind: string;
  firedAt: Generic.Int64;
  nextAt?: Generic.Int64;
  event: string;
  source: string;
}

// Runs Problem's wake-ups as they fall due and the writes of its rows its
// Schedules hears, and takes the events its wake-ups emit with no handler of
// the project's (#1096): each run is reported told through the operation
// ProblemActions.schedulesReportRun, as the worker, and then handed to the
// host sink wake, in the transaction that completes the event. The host sink
// is written first and runs second: an event's operations run before its
// host sinks. The worker fixture-event-sinks-api-problem-wake-ups.
@behaviorWorker(Problem, {
  permissions: ["problems.schedule"],
  sinks: [
    {
      use: "Schedules",
      kind: "run",
      host: "wake",
      payload: ProblemWoke,
      map: {
        problem: "event.key",
        schedule: "payload.name",
        run: "payload.run",
        kind: "payload.kind",
        firedAt: "payload.firedAt",
        nextAt: "payload.nextAt",
        event: "event.id"
      },
      constants: { source: "schedules" }
    },
    {
      use: "Schedules",
      kind: "run",
      operation: "ProblemActions.schedulesReportRun",
      map: { id: "event.key", name: "payload.name", run: "payload.run", attempt: "payload.attempt" },
      constants: { outcome: "told" }
    }
  ]
})
export abstract class ProblemWakeUps {}
