package rustrestgen

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	ir "github.com/parable-work/superschematic/ir"
)

func TestRustBehaviorWorkerNotifierAutoWiring(t *testing.T) {
	n := naming.Default()
	commentsEvents := []ir.BehaviorWorkerEvent{
		{Use: "Comments", Member: "comments", Behavior: "Comments", Kind: "mentioned", Method: "TicketEventsCommentsMentioned", Event: "TicketCommentsMentionedEvent", Payload: "TicketCommentsMentionedPayload"},
		{Use: "Comments", Member: "comments", Behavior: "Comments", Kind: "replied", Method: "TicketEventsCommentsReplied", Event: "TicketCommentsRepliedEvent", Payload: "TicketCommentsRepliedPayload"},
	}
	scheduleEvent := ir.BehaviorWorkerEvent{
		Use: "Schedules", Member: "schedules", Behavior: "Schedules", Kind: "run", Method: "TicketEventsSchedulesRun", Event: "TicketSchedulesRunEvent", Payload: "TicketSchedulesRunPayload",
	}

	makeOut := func(notifier, sqlite bool, events []ir.BehaviorWorkerEvent) *APIOutput {
		dbSchema := ir.NewSchema("fixture-comments-db", ir.SchemaKindDB)
		if notifier {
			dbSchema.Types["NoticeWork"] = &ir.TypeDef{Name: "NoticeWork", Notifier: &ir.NotifierDef{Part: ir.NotifierDispatch}}
		}
		out := &APIOutput{
			SchemaName:        "fixture-comments-api",
			CrateName:         n.RustAPICrate("fixture-comments-api"),
			TypesCrate:        n.RustTypesCrate("fixture-comments-api"),
			RuntimeCrate:      n.HTTPRuntimeRustCrate,
			RuntimeCrateIdent: strings.ReplaceAll(n.HTTPRuntimeRustCrate, "-", "_"),
			databases:         map[string]*ir.Schema{"fixture-comments-db": dbSchema},
			BehaviorWorkers: []WorkerInfo{{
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
				BehaviorQueues: []BehaviorQueue{{
					Kind:    ir.BehaviorQueueEvents,
					Queue:   "TicketEvent",
					Const:   "TICKET_EVENT_QUEUE",
					Func:    "ticket_events_events",
					Handler: "ticket_events_handle_event",
				}},
			}},
		}
		deps := DepsInfo{
			Database:           "fixture-comments-db",
			DatabaseTypesCrate: n.RustTypesCrate("fixture-comments-db"),
			DatabaseTypesPath:  "../../types/rust/fixture-comments-db",
			SQLite:             sqlite,
			Behaviors: &DepsBehaviors{
				Layout:        `{"types":{"Ticket":{"table":"ticket"}}}`,
				AdapterPath:   "../../../runtime/engine/rust/rules-adapter",
				BehaviorsPath: "../../../runtime/engine/rust/rules-behaviors",
			},
		}
		if err := out.SetDeps(deps); err != nil {
			t.Fatalf("SetDeps: %v", err)
		}
		return out
	}

	checkRustfmt := func(t *testing.T, path string) {
		t.Helper()
		rustfmt, err := exec.LookPath("rustfmt")
		if err != nil {
			return
		}
		cmd := exec.Command(rustfmt, "--edition", "2021", "--check", path)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Errorf("rustfmt --check %s failed: %v\n%s", path, err, out)
		}
	}

	for _, sqlite := range []bool{false, true} {
		dialect := "postgres"
		if sqlite {
			dialect = "sqlite"
		}
		t.Run("notifier-only_"+dialect, func(t *testing.T) {
			out := makeOut(true, sqlite, commentsEvents)
			if out.HasWorkers() || out.HasUserEvents() || !out.HasNotifierEvents() {
				t.Fatalf("HasWorkers=%v HasUserEvents=%v HasNotifierEvents=%v", out.HasWorkers(), out.HasUserEvents(), out.HasNotifierEvents())
			}
			dir := t.TempDir()
			if err := WriteAPI(out, dir); err != nil {
				t.Fatal(err)
			}
			behaviorsPath := filepath.Join(dir, "src", "behaviors.rs")
			raw, err := os.ReadFile(behaviorsPath)
			if err != nil {
				t.Fatal(err)
			}
			text := string(raw)
			wantCall := "from_behavior_event("
			if sqlite {
				wantCall = "from_behavior_event_sqlite("
			}
			if !strings.Contains(text, wantCall) {
				t.Errorf("behaviors.rs (%s) missing %q:\n%s", dialect, wantCall, text)
			}
			if strings.Contains(text, "pub struct EventRun") || strings.Contains(text, "dyn crate::Workers") {
				t.Errorf("notifier-only behaviors.rs (%s) should omit EventRun and Workers:\n%s", dialect, text)
			}
			checkRustfmt(t, behaviorsPath)
		})

		t.Run("mixed_"+dialect, func(t *testing.T) {
			out := makeOut(true, sqlite, append(append([]ir.BehaviorWorkerEvent{}, commentsEvents...), scheduleEvent))
			if !out.HasWorkers() || !out.HasUserEvents() || !out.HasNotifierEvents() {
				t.Fatalf("HasWorkers=%v HasUserEvents=%v HasNotifierEvents=%v", out.HasWorkers(), out.HasUserEvents(), out.HasNotifierEvents())
			}
			dir := t.TempDir()
			if err := WriteAPI(out, dir); err != nil {
				t.Fatal(err)
			}
			behaviorsPath := filepath.Join(dir, "src", "behaviors.rs")
			raw, err := os.ReadFile(behaviorsPath)
			if err != nil {
				t.Fatal(err)
			}
			text := string(raw)
			if !strings.Contains(text, "workers.ticket_events_schedules_run(") {
				t.Errorf("mixed behaviors.rs (%s) missing schedules worker call:\n%s", dialect, text)
			}
			if strings.Contains(text, "ticket_events_comments_mentioned") {
				t.Errorf("mixed behaviors.rs (%s) should not call Workers for Comments:\n%s", dialect, text)
			}
			checkRustfmt(t, behaviorsPath)
		})
	}
}

func TestHeldDatabaseGeneratesReachCheckedRunView(t *testing.T) {
	_, db, reg := audienceBehaviorsFixture.load(t)
	held := audienceBehaviorsFixture.generate(t, db)
	deps := behaviorDeps(behaviorLayout(t, db, reg))
	deps.Database = audienceBehaviorsFixture.db
	deps.DatabaseTypesCrate = naming.Default().RustTypesCrate(audienceBehaviorsFixture.db)
	deps.DatabaseTypesPath = "../../types/rust/" + audienceBehaviorsFixture.db
	if err := held.SetDeps(deps); err != nil {
		t.Fatalf("SetDeps: %v", err)
	}
	if !held.BehaviorsHeld() || !held.HasViewBehaviorOperations() {
		t.Fatalf("BehaviorsHeld=%v HasViewBehaviorOperations=%v", held.BehaviorsHeld(), held.HasViewBehaviorOperations())
	}
	dir := t.TempDir()
	if err := WriteAPI(held, dir); err != nil {
		t.Fatal(err)
	}
	behaviorsPath := filepath.Join(dir, "src", "behaviors.rs")
	raw, err := os.ReadFile(behaviorsPath)
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	if !strings.Contains(text, "pub(crate) async fn run_view<K, R>(") || !strings.Contains(text, "reach_row(&tx, ctx, type_name, &key, false).await") {
		t.Errorf("held behaviors.rs missing reach-checked run_view:\n%s", text)
	}
	if rustfmt, err := exec.LookPath("rustfmt"); err == nil {
		cmd := exec.Command(rustfmt, "--edition", "2021", "--check", behaviorsPath)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Errorf("rustfmt --check %s failed: %v\n%s", behaviorsPath, err, out)
		}
	}
}
