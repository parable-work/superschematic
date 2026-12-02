package generator

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/stack"
	ir "github.com/parable-work/superschematic/ir"
)

func TestCheckWorkersSkipsNotifierHandledBehaviorEvents(t *testing.T) {
	notifierDB := ir.NewSchema("comments-db", ir.SchemaKindDB)
	notifierDB.Types["NoticeWork"] = &ir.TypeDef{Name: "NoticeWork", Notifier: &ir.NotifierDef{Part: ir.NotifierDispatch}}
	plainDB := ir.NewSchema("comments-db", ir.SchemaKindDB)

	makeRun := func(t *testing.T, db *ir.Schema) (run, []*ir.ResolvedDeployable, []stack.Service) {
		t.Helper()
		repoRoot := t.TempDir()
		r := run{
			Options: Options{
				RepositoryRoot: repoRoot,
				OutputRoot:     filepath.Join(repoRoot, "dist"),
				Naming:         naming.Default(),
				LoadDependency: func(name string) (*ir.Schema, error) {
					if name == "comments-db" {
						return db, nil
					}
					return nil, nil
				},
			},
		}
		impl, _, err := r.implementation("comments-api")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(impl.Dir, 0o755); err != nil {
			t.Fatal(err)
		}
		// Implementation deliberately declares NO NewWorkers.
		if err := os.WriteFile(filepath.Join(impl.Dir, "impl.go"), []byte("package commentsapi\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		workers := []*ir.ResolvedDeployable{{
			Name:     "comments-api-ticket-events",
			Kind:     "worker",
			Language: APILanguageGo,
			Worker:   &ir.ResolvedWorker{API: "comments-api", Name: "TicketEvents", Queue: "TicketEvent"},
		}}
		services := []stack.Service{{
			Name:         "comments-api",
			Kind:         ir.SchemaKindAPI,
			Dependencies: []ir.ServiceRef{{Name: "comments-db", Kind: ir.SchemaKindDB}},
			Workers: []ir.Worker{{
				Name:           "TicketEvents",
				Queue:          "TicketEvent",
				BehaviorWorker: &ir.BehaviorWorkerConfig{Type: "Ticket"},
				Events: []ir.BehaviorWorkerEvent{
					{Use: "Comments", Member: "comments", Behavior: "Comments", Kind: "mentioned", Method: "TicketEventsCommentsMentioned", Event: "TicketCommentsMentionedEvent"},
				},
			}},
		}}
		return r, workers, services
	}

	t.Run("accepts API without NewWorkers when notifier handles all events", func(t *testing.T) {
		r, workers, services := makeRun(t, notifierDB)
		if err := r.checkWorkers("app-stack", workers, services, nil, nil, nil); err != nil {
			t.Fatalf("checkWorkers refused notifier-only behavior worker: %v", err)
		}
	})

	t.Run("refuses API without NewWorkers when database declares no notifier", func(t *testing.T) {
		r, workers, services := makeRun(t, plainDB)
		err := r.checkWorkers("app-stack", workers, services, nil, nil, nil)
		if err == nil || !strings.Contains(err.Error(), "NewWorkers") {
			t.Fatalf("checkWorkers without notifier = %v, want NewWorkers refusal", err)
		}
	})
}
