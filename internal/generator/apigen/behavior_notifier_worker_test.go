package apigen_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	ir "github.com/parable-work/superschematic/ir"
)

func TestBehaviorWorkerNotifierAutoWiring(t *testing.T) {
	api, db := loadFixturePair(t, commentsFixtures)
	newOutput := func(notifier bool, events []ir.BehaviorWorkerEvent) *apigen.APIOutput {
		out := generatePairAPI(t, commentsFixtures, api, db)
		out.Workers = []apigen.WorkerInfo{{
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
		}}
		deps := out.Deps
		deps.DatabaseTypes = "example.com/schemas/types/go/fixture-comments-db"
		deps.DatabaseTypesAlias = "fixturecommentsdb"
		if notifier {
			deps.Wiring = &apigen.DepsWiring{Notifier: "NoticeWork"}
		} else {
			deps.Wiring = nil
		}
		if err := out.SetDeps(deps); err != nil {
			t.Fatalf("SetDeps: %v", err)
		}
		return out
	}

	commentsEvents := []ir.BehaviorWorkerEvent{
		{Use: "Comments", Member: "comments", Behavior: "Comments", Kind: "mentioned", Method: "TicketEventsCommentsMentioned", Event: "TicketCommentsMentionedEvent", Payload: "TicketCommentsMentionedPayload"},
		{Use: "Comments", Member: "comments", Behavior: "Comments", Kind: "replied", Method: "TicketEventsCommentsReplied", Event: "TicketCommentsRepliedEvent", Payload: "TicketCommentsRepliedPayload"},
	}
	scheduleEvent := ir.BehaviorWorkerEvent{
		Use: "Schedules", Member: "schedules", Behavior: "Schedules", Kind: "run", Method: "TicketEventsSchedulesRun", Event: "TicketSchedulesRunEvent", Payload: "TicketSchedulesRunPayload",
	}

	t.Run("notifier-only Comments events omit Workers boilerplate and forward to notifier", func(t *testing.T) {
		out := newOutput(true, commentsEvents)
		bw := out.Workers[0].Behavior
		if !bw.Notifies() || bw.NeedsWorkers() || !out.HasNotifierWorkerEvents() || out.HasWorkerEvents() || !out.HasAnyWorkerEvents() {
			t.Fatalf("unexpected flags: Notifies=%v NeedsWorkers=%v HasNotifierWorkerEvents=%v HasWorkerEvents=%v HasAnyWorkerEvents=%v",
				bw.Notifies(), bw.NeedsWorkers(), out.HasNotifierWorkerEvents(), out.HasWorkerEvents(), out.HasAnyWorkerEvents())
		}
		dir := t.TempDir()
		if err := apigen.WriteAPI(out, dir); err != nil {
			t.Fatalf("WriteAPI: %v", err)
		}
		behaviors, err := os.ReadFile(filepath.Join(dir, "behaviors.go"))
		if err != nil {
			t.Fatal(err)
		}
		text := string(behaviors)
		for _, want := range []string{
			`"github.com/parable-work/superschematic/runtime/http/go/notify"`,
			`func TicketEventsQueues(db *orm.Database, notifier *notify.Notifier, logger *zap.Logger)`,
			`notifier.FromBehaviorEvent(ctx, tx, "Ticket", "comments", notify.BehaviorEvent{`,
		} {
			if !strings.Contains(text, want) {
				t.Errorf("behaviors.go missing %q:\n%s", want, text)
			}
		}
		if strings.Contains(text, "workers Workers") {
			t.Errorf("notifier-only behaviors.go should not require Workers:\n%s", text)
		}
		depsFile, err := os.ReadFile(filepath.Join(dir, "deps.go"))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(depsFile), "type Workers interface") {
			t.Errorf("notifier-only deps.go should not declare Workers:\n%s", depsFile)
		}
	})

	t.Run("mixed Comments and Schedules events keep only Schedules on Workers", func(t *testing.T) {
		out := newOutput(true, append(append([]ir.BehaviorWorkerEvent{}, commentsEvents...), scheduleEvent))
		bw := out.Workers[0].Behavior
		if !bw.Notifies() || !bw.NeedsWorkers() {
			t.Fatalf("unexpected flags: Notifies=%v NeedsWorkers=%v", bw.Notifies(), bw.NeedsWorkers())
		}
		dir := t.TempDir()
		if err := apigen.WriteAPI(out, dir); err != nil {
			t.Fatalf("WriteAPI: %v", err)
		}
		behaviors, err := os.ReadFile(filepath.Join(dir, "behaviors.go"))
		if err != nil {
			t.Fatal(err)
		}
		text := string(behaviors)
		for _, want := range []string{
			`func TicketEventsQueues(db *orm.Database, workers Workers, notifier *notify.Notifier, logger *zap.Logger)`,
			`notifier.FromBehaviorEvent(ctx, tx, "Ticket", "comments"`,
			`workers.TicketEventsSchedulesRun(ctx, tx, event)`,
		} {
			if !strings.Contains(text, want) {
				t.Errorf("behaviors.go missing %q:\n%s", want, text)
			}
		}
		depsFile, err := os.ReadFile(filepath.Join(dir, "deps.go"))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(depsFile), "TicketEventsSchedulesRun(") {
			t.Errorf("mixed deps.go missing TicketEventsSchedulesRun:\n%s", depsFile)
		}
		if strings.Contains(string(depsFile), "TicketEventsCommentsMentioned") {
			t.Errorf("mixed deps.go should not list notifier-handled Comments method:\n%s", depsFile)
		}
	})

	t.Run("without database notifier Comments events stay on Workers", func(t *testing.T) {
		out := newOutput(false, commentsEvents)
		bw := out.Workers[0].Behavior
		if bw.Notifies() || !bw.NeedsWorkers() {
			t.Fatalf("unexpected flags: Notifies=%v NeedsWorkers=%v", bw.Notifies(), bw.NeedsWorkers())
		}
		dir := t.TempDir()
		if err := apigen.WriteAPI(out, dir); err != nil {
			t.Fatalf("WriteAPI: %v", err)
		}
		depsFile, err := os.ReadFile(filepath.Join(dir, "deps.go"))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(depsFile), "TicketEventsCommentsMentioned(") {
			t.Errorf("without notifier deps.go should list TicketEventsCommentsMentioned:\n%s", depsFile)
		}
	})
}
