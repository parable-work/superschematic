package writer

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/loader/verify"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
)

// TestEventSinksRoundTrip (#1096): an API whose @behaviorWorker declares
// event sinks is written in every format as the worker's sinks, the option
// of @behaviorWorker in TypeScript, a host sink's payload the class itself,
// and the worker's behaviorWorker.sinks in the data forms, without what the
// loader resolved them to; and read back over its database to the same
// expanded IR, the resolved sinks among it. So each frontend reads a sink
// to the same thing, and the verification pass takes it from each.
func TestEventSinksRoundTrip(t *testing.T) {
	db, err := loader.LoadService(tsFixtures + "/fixture-schedules-db")
	if err != nil {
		t.Fatalf("loading fixture: %v", err)
	}
	api, err := loader.LoadService(tsFixtures+"/fixture-event-sinks-api", loader.WithWarnings(func(*verify.Diagnostic) {}))
	if err != nil {
		t.Fatalf("loading fixture: %v", err)
	}
	worker := api.Worker("ProblemWakeUps")
	if worker == nil || len(worker.BehaviorWorker.Sinks) != 2 || len(worker.BoundSinks) != 2 {
		t.Fatalf("ProblemWakeUps = %+v", worker)
	}
	// The loader lists an event's operation before its host sink, whatever
	// order the schema wrote them in.
	if worker.BehaviorWorker.Sinks[0].Host != "wake" || worker.BoundSinks[0].Operation == nil || worker.BoundSinks[1].Host == nil {
		t.Errorf("declared %+v, bound %+v", worker.BehaviorWorker.Sinks, worker.BoundSinks)
	}
	want := normalizeIR(t, api)
	contains := map[Format][]string{
		FormatTS: {
			`sinks: [{ use: "Schedules", kind: "run", host: "wake", payload: ProblemWoke, map: { event: "event.id", firedAt: "payload.firedAt", kind: "payload.kind", nextAt: "payload.nextAt", problem: "event.key", run: "payload.run", schedule: "payload.name" }, constants: { source: "schedules" } }, { use: "Schedules", kind: "run", operation: "ProblemActions.schedulesReportRun", map: { attempt: "payload.attempt", id: "event.key", name: "payload.name", run: "payload.run" }, constants: { outcome: "told" } }]`,
		},
		FormatJSON: {`"sinks": [`, `"operation": "ProblemActions.schedulesReportRun"`, `"host": "wake"`, `"payload": "ProblemWoke"`, `"nextAt": "payload.nextAt"`, `"outcome": "told"`},
		FormatYAML: {"sinks:", "operation: ProblemActions.schedulesReportRun", "host: wake", "payload: ProblemWoke", "nextAt: payload.nextAt", "outcome: told"},
	}
	for _, format := range []Format{FormatTS, FormatJSON, FormatYAML} {
		t.Run(string(format), func(t *testing.T) {
			dir := t.TempDir()
			if _, err := WriteService(api, format, dir); err != nil {
				t.Fatalf("WriteService: %v", err)
			}
			cfg := fmt.Sprintf(`{"name": %q, "kind": "API", "dependencies": [{"name": "fixture-schedules-db", "kind": "DB"}], "outputs": {}}`+"\n", api.Name)
			if err := os.WriteFile(filepath.Join(dir, "schema.config.json"), []byte(cfg), 0o644); err != nil {
				t.Fatal(err)
			}
			if format == FormatTS {
				writeTSProject(t, dir, api)
			}
			source := writtenSource(t, api, format)
			for _, want := range contains[format] {
				if !strings.Contains(source, want) {
					t.Errorf("written %s lacks %q:\n%s", format, want, source)
				}
			}
			for _, added := range []string{"boundSinks", "schedulesSetSchedule", "ProblemSchedulesRunPayload", "ProblemEvent", "\"origin\""} {
				if strings.Contains(source, added) {
					t.Errorf("written %s carries the loader's %s:\n%s", format, added, source)
				}
			}
			reloaded, err := loader.LoadService(dir, loader.WithWarnings(func(*verify.Diagnostic) {}), loader.WithDependencyLoader(func(name string) (*ir.Schema, error) {
				if name != db.Name {
					return nil, fmt.Errorf("no service %s", name)
				}
				return db, nil
			}))
			if err != nil {
				dumpService(t, dir)
				t.Fatalf("reloading %s output: %v", format, err)
			}
			if got := normalizeIR(t, reloaded); got != want {
				t.Errorf("IR mismatch after writing %s\nwant:\n%s\ngot:\n%s", format, want, got)
			}
		})
	}
}
