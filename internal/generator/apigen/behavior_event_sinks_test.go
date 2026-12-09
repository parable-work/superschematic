package apigen_test

import (
	"testing"
)

// eventSinksFixtures are the fixtures of #1096's event sinks:
// fixture-event-sinks-api's behavior worker ProblemWakeUps declares sinks
// of the event run of fixture-schedules-db's Problem.
var eventSinksFixtures = behaviorFixtures{"fixture-event-sinks-api", "fixture-schedules-db"}

// TestGoAPIReadsNoEventSink: the Go API module reads no sink (#1096). A
// TypeScript worker runs an event's sinks; the Go generator leaves the
// declaration unread, so the module it generates for an API that declares
// sinks is the one it would generate without them: the worker's event is a
// method of Workers still, and nothing of it dispatches by a sink. A stack
// that runs such a worker in Go is refused where the stack is built
// (generator's checkEventSinkWorker).
func TestGoAPIReadsNoEventSink(t *testing.T) {
	api, db := loadFixturePair(t, eventSinksFixtures)
	if worker := api.Worker("ProblemWakeUps"); worker == nil || len(worker.BoundSinks) != 2 {
		t.Fatalf("ProblemWakeUps = %+v, want its two resolved sinks", worker)
	}
	output := generatePairAPI(t, eventSinksFixtures, api, db)
	if len(output.Workers) != 1 || output.Workers[0].Behavior == nil {
		t.Fatalf("workers = %+v, want the behavior worker ProblemWakeUps", output.Workers)
	}
	behavior := output.Workers[0].Behavior
	if behavior.DispatchesSinks || behavior.HasSinks() || behavior.HasHostSinks() || len(behavior.SinkEvents()) != 0 {
		t.Errorf("the Go worker dispatches sinks: DispatchesSinks %t, HasSinks %t, HasHostSinks %t", behavior.DispatchesSinks, behavior.HasSinks(), behavior.HasHostSinks())
	}
	if !behavior.NeedsWorkers() || !behavior.BuildsDeps() {
		t.Errorf("NeedsWorkers %t, BuildsDeps %t: the event is its Workers method's", behavior.NeedsWorkers(), behavior.BuildsDeps())
	}
	events := output.WorkerEvents()
	if len(events) != 1 || events[0].Use != "Schedules" || events[0].Kind != "run" || events[0].Method != "ProblemWakeUpsSchedulesRun" {
		t.Errorf("worker events = %+v, want the one run of Problem's Schedules", events)
	}
	if !output.HasWorkers() || !output.HasWorkerEvents() {
		t.Errorf("HasWorkers %t, HasWorkerEvents %t", output.HasWorkers(), output.HasWorkerEvents())
	}
}
