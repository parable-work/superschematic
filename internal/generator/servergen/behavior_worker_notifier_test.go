package servergen_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/envgen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/rustrestgen"
	"github.com/parable-work/superschematic/internal/generator/servergen"
	"github.com/parable-work/superschematic/internal/generator/tsrestgen"
	ir "github.com/parable-work/superschematic/ir"
)

func TestGoBehaviorWorkerNotifierAutoWiringEntrypoint(t *testing.T) {
	n := naming.Default()
	commentsEvents := []ir.BehaviorWorkerEvent{
		{Use: "Comments", Member: "comments", Behavior: "Comments", Kind: "mentioned", Method: "TicketEventsCommentsMentioned", Event: "TicketCommentsMentionedEvent", Payload: "TicketCommentsMentionedPayload"},
	}
	scheduleEvent := ir.BehaviorWorkerEvent{
		Use: "Schedules", Member: "schedules", Behavior: "Schedules", Kind: "run", Method: "TicketEventsSchedulesRun", Event: "TicketSchedulesRunEvent", Payload: "TicketSchedulesRunPayload",
	}

	build := func(t *testing.T, events []ir.BehaviorWorkerEvent) string {
		t.Helper()
		repoRoot := t.TempDir()
		out := filepath.Join(repoRoot, "schemas", "dist")
		dir := servergen.ServerDir(out, "comments-stack", "fixture-comments-api-ticket-events")
		impl := "example.com/services/fixture-comments-api/go"
		api := &apigen.APIOutput{
			SchemaName:  "fixture-comments-api",
			ModulePath:  n.GoAPIModule("fixture-comments-api"),
			TypesModule: n.GoTypesModule("fixture-comments-api"),
			Naming:      n,
			Workers: []apigen.WorkerInfo{{
				Name:        "TicketEvents",
				Queue:       "TicketEvent",
				Concurrency: 2,
				Behavior: &apigen.BehaviorWorkerInfo{
					Table:       "Ticket",
					Queues:      []string{"TicketEvent"},
					EventQueue:  "TicketEvent",
					Events:      events,
					Subject:     "fixture-comments-api/TicketEvents",
					HasNotifier: true,
				},
			}},
			Deps: apigen.DepsInfo{
				Database:           "fixture-comments-db",
				ORMModule:          n.GoORMModule("fixture-comments-db"),
				DatabaseTypes:      n.GoTypesModule("fixture-comments-db"),
				DatabaseTypesAlias: "fixturecommentsdb",
				Rules:              true,
				Wiring:             &apigen.DepsWiring{Notifier: "NoticeWork"},
			},
			EnvConfig: &envgen.ConfigOutput{
				SchemaName: "fixture-comments-api",
				EnvConfig:  true,
				Derived:    []envgen.DerivedField{{Key: "FIXTURE_COMMENTS_DB_DATABASE", GoName: "FixtureCommentsDbDatabase", Kind: ir.EdgeSQL, Service: "fixture-comments-db"}},
			},
		}
		plan, err := servergen.Plan(servergen.Input{
			Stack:          "comments-stack",
			Server:         "fixture-comments-api-ticket-events",
			Dir:            dir,
			RepositoryRoot: repoRoot,
			Naming:         n,
			Worker:         &servergen.WorkerInput{Name: "TicketEvents", GraceSeconds: 8},
			APIs: []servergen.APIInput{{
				Output: api,
				Implementation: servergen.Implementation{
					Dir:       filepath.Join(repoRoot, "services", "fixture-comments-api", "go"),
					Import:    impl,
					Module:    impl,
					ModuleDir: filepath.Join(repoRoot, "services", "fixture-comments-api", "go"),
				},
			}},
			Modules: []servergen.Module{
				{Path: api.ModulePath, Dir: filepath.Join(out, "api", "fixture-comments-api"), Direct: true},
				{Path: api.TypesModule, Dir: filepath.Join(out, "types", "go", "fixture-comments-api")},
				{Path: n.GoTypesModule("fixture-comments-db"), Dir: filepath.Join(out, "types", "go", "fixture-comments-db")},
				{Path: api.Deps.ORMModule, Dir: filepath.Join(out, "orm", "fixture-comments-db"), Direct: true},
				{Path: n.HTTPRuntimeGoModule, Dir: filepath.Join(repoRoot, "runtime", "http", "go"), Direct: true},
				{Path: n.ScalarGoModule, Version: "v1.0.0", Dir: filepath.Join(repoRoot, "third_party", "superscalar", "go")},
				{Path: n.RulesGoModule, Dir: filepath.Join(repoRoot, "runtime", "rules", "go")},
				{Path: impl, Dir: filepath.Join(repoRoot, "services", "fixture-comments-api", "go"), Direct: true},
			},
		})
		if err != nil {
			t.Fatalf("Plan: %v", err)
		}
		if err := servergen.Write(plan, dir); err != nil {
			t.Fatalf("Write: %v", err)
		}
		raw, err := os.ReadFile(filepath.Join(dir, "main.go"))
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}

	t.Run("notifier-only omits NewWorkers and wires notifier", func(t *testing.T) {
		main := build(t, commentsEvents)
		if !strings.Contains(main, "queues := fixturecommentsapi.TicketEventsQueues(fixtureCommentsDb, fixtureCommentsApiDeps.Notifier, logger)") {
			t.Errorf("main.go missing notifier-only queues call:\n%s", main)
		}
		if !strings.Contains(main, "fixturecommentsapiimpl.NewWiring(fixtureCommentsApiDeps)") {
			t.Errorf("main.go missing NewWiring call:\n%s", main)
		}
		if strings.Contains(main, "NewWorkers(") {
			t.Errorf("notifier-only main.go should not call NewWorkers:\n%s", main)
		}
	})

	t.Run("mixed passes both workers and notifier", func(t *testing.T) {
		main := build(t, append(append([]ir.BehaviorWorkerEvent{}, commentsEvents...), scheduleEvent))
		for _, want := range []string{
			"workers, err := fixturecommentsapiimpl.NewWorkers(fixtureCommentsApiDeps)",
			"queues := fixturecommentsapi.TicketEventsQueues(fixtureCommentsDb, workers, fixtureCommentsApiDeps.Notifier, logger)",
		} {
			if !strings.Contains(main, want) {
				t.Errorf("mixed main.go missing %q:\n%s", want, main)
			}
		}
	})
}

func TestTypeScriptBehaviorWorkerNotifierAutoWiringEntrypoint(t *testing.T) {
	n := naming.Default()
	commentsEvents := []ir.BehaviorWorkerEvent{
		{Use: "Comments", Member: "comments", Behavior: "Comments", Kind: "mentioned", Method: "TicketEventsCommentsMentioned", Event: "TicketCommentsMentionedEvent", Payload: "TicketCommentsMentionedPayload"},
	}
	scheduleEvent := ir.BehaviorWorkerEvent{
		Use: "Schedules", Member: "schedules", Behavior: "Schedules", Kind: "run", Method: "TicketEventsSchedulesRun", Event: "TicketSchedulesRunEvent", Payload: "TicketSchedulesRunPayload",
	}

	build := func(t *testing.T, events []ir.BehaviorWorkerEvent) (mainTS, drainTS string) {
		t.Helper()
		repoRoot := t.TempDir()
		out := filepath.Join(repoRoot, "schemas", "dist")
		dir := servergen.ServerDir(out, "comments-stack", "fixture-comments-api-ticket-events")
		api := &tsrestgen.APIOutput{
			SchemaName:     "fixture-comments-api",
			PackageName:    n.NpmAPIPackage("fixture-comments-api"),
			TypesPackage:   n.NpmTypesPackage("fixture-comments-api"),
			RuntimePackage: n.HTTPRuntimeNpmPackage,
			HasEnvConfig:   true,
			Workers: []tsrestgen.WorkerInfo{{
				Name:        "TicketEvents",
				Queue:       "TicketEvent",
				Concurrency: 2,
				Behavior: &apigen.BehaviorWorkerInfo{
					Table:       "Ticket",
					Queues:      []string{"TicketEvent"},
					EventQueue:  "TicketEvent",
					Events:      events,
					Subject:     "fixture-comments-api/TicketEvents",
					HasNotifier: true,
				},
			}},
		}
		if err := api.SetDeps(tsrestgen.DepsInfo{
			Database:             "fixture-comments-db",
			Dialect:              "postgres",
			DatabaseTypesPackage: n.NpmTypesPackage("fixture-comments-db"),
			ORM:                  "FixtureCommentsDbOrm",
			Notifier:             &tsrestgen.DepsNotifier{Dispatch: "NoticeWork"},
		}); err != nil {
			t.Fatalf("SetDeps: %v", err)
		}
		cfg := &envgen.ConfigOutput{
			SchemaName: "fixture-comments-api",
			EnvConfig:  true,
			Derived:    []envgen.DerivedField{{Key: "FIXTURE_COMMENTS_DB_DATABASE", GoName: "FixtureCommentsDbDatabase", Kind: ir.EdgeSQL, Service: "fixture-comments-db"}},
		}
		plan, err := servergen.PlanTypeScript(servergen.TypeScriptInput{
			Stack:          "comments-stack",
			Server:         "fixture-comments-api-ticket-events",
			Dir:            dir,
			RepositoryRoot: repoRoot,
			OutputRoot:     out,
			Naming:         n,
			Workers:        true,
			Worker:         &servergen.WorkerInput{Name: "TicketEvents", GraceSeconds: 8},
			APIs: []servergen.TypeScriptAPIInput{{
				Output: api,
				Config: cfg,
				Implementation: servergen.TypeScriptImplementation{
					Dir:     filepath.Join(repoRoot, "services", "fixture-comments-api", "ts"),
					Package: "@impl/fixture-comments-api",
				},
			}},
		})
		if err != nil {
			t.Fatalf("PlanTypeScript: %v", err)
		}
		if err := servergen.WriteTypeScript(plan, dir); err != nil {
			t.Fatalf("WriteTypeScript: %v", err)
		}
		rawMain, err := os.ReadFile(filepath.Join(dir, servergen.TypeScriptMainFile))
		if err != nil {
			t.Fatal(err)
		}
		rawDrain, err := os.ReadFile(filepath.Join(dir, servergen.TypeScriptDrainFile))
		if err != nil {
			t.Fatal(err)
		}
		return string(rawMain), string(rawDrain)
	}

	t.Run("notifier-only omits createWorkers in main.ts and drain.ts", func(t *testing.T) {
		mainTS, drainTS := build(t, commentsEvents)
		for name, src := range map[string]string{"main.ts": mainTS, "drain.ts": drainTS} {
			if !strings.Contains(src, "ticketEventsQueues(fixtureCommentsDbPool, orm, fixtureCommentsApiDeps.notifier, logger.child(") {
				t.Errorf("%s missing notifier-only queues call:\n%s", name, src)
			}
			if strings.Contains(src, "createWorkers(") {
				t.Errorf("notifier-only %s should not call createWorkers:\n%s", name, src)
			}
		}
	})

	t.Run("mixed passes both workers and notifier in main.ts and drain.ts", func(t *testing.T) {
		mainTS, drainTS := build(t, append(append([]ir.BehaviorWorkerEvent{}, commentsEvents...), scheduleEvent))
		for name, src := range map[string]string{"main.ts": mainTS, "drain.ts": drainTS} {
			if !strings.Contains(src, "createWorkers(fixtureCommentsApiDeps)") {
				t.Errorf("mixed %s missing createWorkers:\n%s", name, src)
			}
			if !strings.Contains(src, "ticketEventsQueues(fixtureCommentsDbPool, orm, workers, fixtureCommentsApiDeps.notifier, logger.child(") {
				t.Errorf("mixed %s missing workers+notifier queues call:\n%s", name, src)
			}
		}
	})
}

func TestRustBehaviorWorkerNotifierAutoWiringEntrypoint(t *testing.T) {
	n := naming.Default()
	commentsEvents := []ir.BehaviorWorkerEvent{
		{Use: "Comments", Member: "comments", Behavior: "Comments", Kind: "mentioned", Method: "TicketEventsCommentsMentioned", Event: "TicketCommentsMentionedEvent", Payload: "TicketCommentsMentionedPayload"},
	}
	scheduleEvent := ir.BehaviorWorkerEvent{
		Use: "Schedules", Member: "schedules", Behavior: "Schedules", Kind: "run", Method: "TicketEventsSchedulesRun", Event: "TicketSchedulesRunEvent", Payload: "TicketSchedulesRunPayload",
	}

	build := func(t *testing.T, sqlite bool, events []ir.BehaviorWorkerEvent) (string, string) {
		t.Helper()
		repoRoot := t.TempDir()
		outRoot := filepath.Join(repoRoot, "schemas", "dist")
		dir := servergen.ServerDir(outRoot, "comments-stack", "comments-api-ticket-events")
		api := &rustrestgen.APIOutput{
			SchemaName:        "comments-api",
			CrateName:         n.RustAPICrate("comments-api"),
			TypesCrate:        n.RustTypesCrate("comments-api"),
			RuntimeCrate:      n.HTTPRuntimeRustCrate,
			RuntimeCrateIdent: strings.ReplaceAll(n.HTTPRuntimeRustCrate, "-", "_"),
			HasEnvConfig:      true,
			BehaviorWorkers: []rustrestgen.WorkerInfo{{
				Name:        "TicketEvents",
				Queue:       "TicketEvent",
				Concurrency: 2,
				Behavior: &apigen.BehaviorWorkerInfo{
					Table:       "Ticket",
					Queues:      []string{"TicketEvent"},
					EventQueue:  "TicketEvent",
					Events:      events,
					Subject:     "comments-api/TicketEvents",
					HasNotifier: true,
				},
				BehaviorQueues: []rustrestgen.BehaviorQueue{{
					Kind:    ir.BehaviorQueueEvents,
					Queue:   "TicketEvent",
					Const:   "TICKET_EVENT_QUEUE",
					Func:    "ticket_events_events",
					Handler: "ticket_events_handle_event",
				}},
			}},
		}
		api.Deps = &rustrestgen.DepsInfo{
			Database:           "comments-db",
			DatabaseTypesCrate: n.RustTypesCrate("comments-db"),
			DatabaseTypesPath:  "../../types/rust/comments-db",
			SQLite:             sqlite,
			Wiring:             &rustrestgen.DepsWiring{SQLite: sqlite, Dispatch: "NoticeWork", DispatchConst: "NOTICE_WORK_QUEUE"},
			Behaviors: &rustrestgen.DepsBehaviors{
				Layout:        `{"types":{"Ticket":{"table":"ticket"}}}`,
				AdapterPath:   "../../../runtime/engine/rust/rules-adapter",
				BehaviorsPath: "../../../runtime/engine/rust/rules-behaviors",
			},
		}
		cfg := &envgen.ConfigOutput{
			SchemaName: "comments-api",
			EnvConfig:  true,
			Derived:    []envgen.DerivedField{{Key: "COMMENTS_DB_DATABASE", GoName: "CommentsDbDatabase", Kind: ir.EdgeSQL, Service: "comments-db"}},
		}
		plan, err := servergen.PlanRust(servergen.RustInput{
			Stack:          "comments-stack",
			Server:         "comments-api-ticket-events",
			Dir:            dir,
			RepositoryRoot: repoRoot,
			OutputRoot:     outRoot,
			Naming:         n,
			Paths:          rustFakePaths(repoRoot),
			Worker:         &servergen.WorkerInput{Name: "TicketEvents", GraceSeconds: 8},
			APIs: []servergen.RustAPIInput{{
				Output: api,
				Config: cfg,
				Dir:    filepath.Join(outRoot, "api", "comments-api"),
				Implementation: servergen.RustImplementation{
					Crate: "comments-api",
					Lib:   "comments_api",
					Dir:   filepath.Join(repoRoot, "services", "comments-api", "rust"),
				},
			}},
		})
		if err != nil {
			t.Fatalf("PlanRust: %v", err)
		}
		if err := servergen.WriteRust(plan, dir); err != nil {
			t.Fatalf("WriteRust: %v", err)
		}
		mainPath := filepath.Join(dir, filepath.FromSlash(servergen.RustMainFile))
		raw, err := os.ReadFile(mainPath)
		if err != nil {
			t.Fatal(err)
		}
		return string(raw), mainPath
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

	t.Run("postgres notifier-only omits create_workers and forwards notifier", func(t *testing.T) {
		main, path := build(t, false, commentsEvents)
		if strings.Contains(main, "create_workers(") {
			t.Errorf("notifier-only Postgres main.rs should not call create_workers:\n%s", main)
		}
		if !strings.Contains(main, "let notifier = comments_api_deps.notifier;") || !strings.Contains(main, "&notifier, claimed") {
			t.Errorf("notifier-only Postgres main.rs missing notifier forwarding:\n%s", main)
		}
		checkRustfmt(t, path)
	})

	t.Run("postgres mixed passes both workers and notifier", func(t *testing.T) {
		main, path := build(t, false, append(append([]ir.BehaviorWorkerEvent{}, commentsEvents...), scheduleEvent))
		if !strings.Contains(main, "create_workers(comments_api_deps)") {
			t.Errorf("mixed Postgres main.rs missing create_workers:\n%s", main)
		}
		if !strings.Contains(main, "notifier.clone()") || !strings.Contains(main, "&*workers, &notifier, claimed") {
			t.Errorf("mixed Postgres main.rs missing workers+notifier forwarding:\n%s", main)
		}
		checkRustfmt(t, path)
	})

	t.Run("sqlite notifier-only omits create_workers and passes notifier", func(t *testing.T) {
		main, path := build(t, true, commentsEvents)
		if strings.Contains(main, "create_workers(") {
			t.Errorf("notifier-only SQLite main.rs should not call create_workers:\n%s", main)
		}
		if !strings.Contains(main, "ticket_events_worker(comments_api_deps.notifier)?") {
			t.Errorf("notifier-only SQLite main.rs missing notifier-only worker call:\n%s", main)
		}
		checkRustfmt(t, path)
	})

	t.Run("sqlite mixed passes both workers and notifier", func(t *testing.T) {
		main, path := build(t, true, append(append([]ir.BehaviorWorkerEvent{}, commentsEvents...), scheduleEvent))
		if !strings.Contains(main, "create_workers(comments_api_deps)") {
			t.Errorf("mixed SQLite main.rs missing create_workers:\n%s", main)
		}
		if !strings.Contains(main, "ticket_events_worker(") || !strings.Contains(main, "comments_api_wired.notifier.clone()") {
			t.Errorf("mixed SQLite main.rs missing workers+notifier worker call:\n%s", main)
		}
		checkRustfmt(t, path)
	})
}
