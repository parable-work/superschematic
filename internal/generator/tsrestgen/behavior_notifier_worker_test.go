package tsrestgen

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	ir "github.com/parable-work/superschematic/ir"
)

func TestTSBehaviorWorkerNotifierAutoWiring(t *testing.T) {
	n := naming.Default()
	commentsEvents := []ir.BehaviorWorkerEvent{
		{Use: "Comments", Member: "comments", Behavior: "Comments", Kind: "mentioned", Method: "TicketEventsCommentsMentioned", Event: "TicketCommentsMentionedEvent", Payload: "TicketCommentsMentionedPayload"},
		{Use: "Comments", Member: "comments", Behavior: "Comments", Kind: "replied", Method: "TicketEventsCommentsReplied", Event: "TicketCommentsRepliedEvent", Payload: "TicketCommentsRepliedPayload"},
	}
	scheduleEvent := ir.BehaviorWorkerEvent{
		Use: "Schedules", Member: "schedules", Behavior: "Schedules", Kind: "run", Method: "TicketEventsSchedulesRun", Event: "TicketSchedulesRunEvent", Payload: "TicketSchedulesRunPayload",
	}

	makeOut := func(notifier, sqlite bool, events []ir.BehaviorWorkerEvent) *APIOutput {
		out := &APIOutput{
			SchemaName:     "fixture-comments-api",
			PackageName:    n.NpmAPIPackage("fixture-comments-api"),
			TypesPackage:   n.NpmTypesPackage("fixture-comments-api"),
			RuntimePackage: n.HTTPRuntimeNpmPackage,
			Workers: []WorkerInfo{{
				Name:        "TicketEvents",
				Queue:       "TicketEvent",
				Concurrency: 2,
				Behavior: &apigen.BehaviorWorkerInfo{
					Table:      "Ticket",
					Queues:     []string{"TicketEvent"},
					EventQueue: "TicketEvent",
					Events:     events,
					Subject:    "fixture-comments-api/TicketEvents",
				},
			}},
		}
		dialect := "postgres"
		if sqlite {
			dialect = "sqlite"
		}
		deps := DepsInfo{
			Database:             "fixture-comments-db",
			Dialect:              dialect,
			DatabaseTypesPackage: n.NpmTypesPackage("fixture-comments-db"),
			ORM:                  "FixtureCommentsDbOrm",
		}
		if notifier {
			deps.Notifier = &DepsNotifier{Dispatch: "NoticeWork"}
		}
		if err := out.SetDeps(deps); err != nil {
			t.Fatalf("SetDeps: %v", err)
		}
		return out
	}

	t.Run("notifier-only Postgres forwards to notifier and omits Workers", func(t *testing.T) {
		out := makeOut(true, false, commentsEvents)
		if out.HasWorkers() || !out.HasNotifierBehaviorEvents() {
			t.Fatalf("HasWorkers=%v HasNotifierBehaviorEvents=%v", out.HasWorkers(), out.HasNotifierBehaviorEvents())
		}
		dir := t.TempDir()
		if err := WriteAPI(out, dir); err != nil {
			t.Fatal(err)
		}
		bw, err := os.ReadFile(filepath.Join(dir, "behavior-workers.ts"))
		if err != nil {
			t.Fatal(err)
		}
		text := string(bw)
		for _, want := range []string{
			"import { postgresQueue, workerQueueOf, type CoreCaller, type Notifier } from '@superschematic/http-runtime/postgres';",
			"export function ticketEventsQueues(pool: Pool, orm: FixtureCommentsDbOrm, notifier: Notifier, logger?: Logger, telemetry?: WorkerTelemetry): WorkerQueue[]",
			"await notifier.fromBehaviorEvent(tx, 'Ticket', 'comments', {",
		} {
			if !strings.Contains(text, want) {
				t.Errorf("behavior-workers.ts missing %q:\n%s", want, text)
			}
		}
		if strings.Contains(text, "workers: Workers") {
			t.Errorf("notifier-only behavior-workers.ts should not require Workers:\n%s", text)
		}
		deps, err := os.ReadFile(filepath.Join(dir, "deps.ts"))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(deps), "interface Workers") {
			t.Errorf("notifier-only deps.ts should not declare Workers:\n%s", deps)
		}
	})

	t.Run("notifier-only SQLite imports Notifier from d1", func(t *testing.T) {
		out := makeOut(true, true, commentsEvents)
		dir := t.TempDir()
		if err := WriteAPI(out, dir); err != nil {
			t.Fatal(err)
		}
		bw, err := os.ReadFile(filepath.Join(dir, "behavior-workers.ts"))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(bw), "import { claimsOver, workerQueueOf, type CoreCaller, type Notifier, type SqlDatabase } from '@superschematic/http-runtime/d1';") {
			t.Errorf("SQLite behavior-workers.ts missing d1 Notifier import:\n%s", bw)
		}
	})

	t.Run("mixed events keep only Schedules on Workers", func(t *testing.T) {
		out := makeOut(true, false, append(append([]ir.BehaviorWorkerEvent{}, commentsEvents...), scheduleEvent))
		dir := t.TempDir()
		if err := WriteAPI(out, dir); err != nil {
			t.Fatal(err)
		}
		bw, err := os.ReadFile(filepath.Join(dir, "behavior-workers.ts"))
		if err != nil {
			t.Fatal(err)
		}
		text := string(bw)
		if !strings.Contains(text, "workers: Workers, notifier: Notifier,") {
			t.Errorf("mixed behavior-workers.ts should take both workers and notifier:\n%s", text)
		}
		if !strings.Contains(text, "await notifier.fromBehaviorEvent(") || !strings.Contains(text, "return workers.ticketEventsSchedulesRun(") {
			t.Errorf("mixed behavior-workers.ts should dispatch both notifier and workers:\n%s", text)
		}
		deps, err := os.ReadFile(filepath.Join(dir, "deps.ts"))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(deps), "ticketEventsSchedulesRun(") || strings.Contains(string(deps), "ticketEventsCommentsMentioned") {
			t.Errorf("mixed deps.ts Workers methods mismatch:\n%s", deps)
		}
	})
}
