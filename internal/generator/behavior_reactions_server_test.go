package generator

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/pgtest"
	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
)

// behaviorReactionsCases are the cases behaviorReactionsTest runs, by name:
// the end-to-end scenario every language's server and behavior workers of
// tables that implement Reactions are held to (D103), with the core's
// words.
var behaviorReactionsCases = []string{
	"a task that starts moves its project to active",
	"a project whose tasks are all done moves to done",
	"a task that is done, reopened and done again closes its project each time",
	"a task that fails moves its project to failed",
	"a raw SQL write of a task's status is heard and moves its project",
	"a raw SQL write of a task's priority to urgent starts it, which moves its project",
	"a then whose target has no transition to its state leaves the target as it is and completes the message",
	"a task that starts gives its project its title as the headline, an update the project's change queue hears",
	"a task that is done clears its priority",
	"a cycle that completes hands its unfinished issues to the next cycle of its team, 200 a command and the rest from a deadline",
	"in drain mode each worker takes a slot, drains what a raw write left, and stops of itself, and a command wakes the change queue of each row it writes",
}

// TestReactionsGoServerAndWorkerOnPostgres builds fixture-reactions-db and
// fixture-reactions-api as build-all does, then writes
// behaviorReactionsTest into the generated API module and runs it, after
// go vet: the generated Go server's Workflow operations of Project and Task
// (D103), called through the generated Go SDK with a test authenticator in
// front of the routes, and the queues of the generated behavior workers
// ProjectReactions and TaskReactions, each its table's change queue, and
// CycleReactions, Cycle's deadline and change queues, run in process with
// worker.RunAll on the Postgres behaviorServerDatabaseEnv
// names. A task's write, through the SDK or a raw SQL statement, is heard
// through Task's change queue, whose trigger create.sql holds, and its
// rules and Project's move the project when the worker runs it. A task's
// rule that sets a field (#818) updates the task itself, or its project in
// the task's change command, which the project's change queue hears. A
// cycle that completes hands its unfinished issues to the next cycle of its
// team (then.each and { next }), 200 a command and the rest from the
// deadline the command arms on the cycle. It then
// plans each worker's entrypoint over the generated modules and vets it.
// The module links the core's static archive, which scripts/rules-archive.sh
// stages; the test skips without it, without the database, and in -short
// mode.
func TestReactionsGoServerAndWorkerOnPostgres(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the generated Go server and workers of Reactions in -short mode")
	}
	if os.Getenv(behaviorServerDatabaseEnv) == "" {
		t.Skip("set " + behaviorServerDatabaseEnv + " to run the generated Go server and workers of Reactions against Postgres")
	}
	paths := testpaths.Local(t)
	archive := filepath.Join(paths.RulesGo, "lib", runtime.GOOS+"_"+runtime.GOARCH, "libsuperschematic_rules.a")
	if _, err := os.Stat(archive); err != nil {
		t.Skipf("the behaviors' core's archive is not staged at %s: run scripts/rules-archive.sh (make rules-archive)", archive)
	}
	outputRoot := t.TempDir()
	clock := codegen.FixedClock(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))
	loadDependency := func(name string) (*ir.Schema, error) {
		return loader.LoadService(filepath.Join(tsFixtures, name))
	}
	var apiSchema, dbSchema *ir.Schema
	for _, service := range []string{"fixture-reactions-db", "fixture-reactions-api"} {
		schema, cfg, err := loader.LoadServiceWithConfig(filepath.Join(tsFixtures, service))
		if err != nil {
			t.Fatalf("load %s: %v", service, err)
		}
		if _, err := Run(schema, cfg, Options{
			OutputRoot:     outputRoot,
			Paths:          paths,
			Naming:         naming.Default(),
			Clock:          clock,
			LoadDependency: loadDependency,
		}); err != nil {
			t.Fatalf("run %s: %v", service, err)
		}
		if service == "fixture-reactions-api" {
			apiSchema = schema
		} else {
			dbSchema = schema
		}
	}

	apiDir := APIDir(outputRoot, "fixture-reactions-api")
	if err := os.MkdirAll(filepath.Join(apiDir, "testdata"), 0o755); err != nil {
		t.Fatal(err)
	}
	pgtest.WriteCreateSQL(t, filepath.Join(SQLDir(outputRoot, "fixture-reactions-db"), "create.sql"), filepath.Join(apiDir, "testdata", "create.sql"))
	if err := os.WriteFile(filepath.Join(apiDir, "behavior_reactions_server_test.go"), []byte(behaviorReactionsTest), 0o644); err != nil {
		t.Fatal(err)
	}
	sdkModule := naming.Default().GoSDKModule("fixture-reactions-api")
	env := []string{"CGO_LDFLAGS=" + archiveLDFlags(t)}
	var out []byte
	for _, args := range [][]string{
		{"mod", "edit", "-require=" + sdkModule + "@v0.0.0-00010101000000-000000000000", "-replace=" + sdkModule + "=../../sdk/go/fixture-reactions-api"},
		{"mod", "tidy"},
		{"vet", "./..."},
		{"test", "-count=1", "-v", "./..."},
	} {
		cmd := exec.Command("go", args...)
		cmd.Dir = apiDir
		cmd.Env = append(cmd.Environ(), env...)
		var err error
		out, err = cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("go %s in the generated API module: %v\n%s", strings.Join(args, " "), err, out)
		}
	}
	t.Logf("generated API tests:\n%s", out)
	for _, name := range behaviorReactionsCases {
		if want := "--- PASS: TestReactions/" + strings.ReplaceAll(name, " ", "_") + " "; !strings.Contains(string(out), want) {
			t.Errorf("the generated module's test did not pass %q", name)
		}
	}

	for _, worker := range []string{"ProjectReactions", "TaskReactions", "CycleReactions"} {
		vetBehaviorWorkerEntrypoint(t, outputRoot, paths, apiSchema, dbSchema, env, "reactions-stack", worker)
	}
}

// behaviorReactionsTest runs in the generated module of
// fixture-reactions-api. It serves the generated routes over the ORM of
// fixture-reactions-db, on a schema of its own in the Postgres
// behaviorServerDatabaseEnv names, with a test authenticator in front of
// them, calls them through the generated Go SDK, and runs the generated
// workers' queues in process.
const behaviorReactionsTest = `package fixturereactionsapi_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	chimiddleware "github.com/go-chi/chi/v5/middleware"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/parable-work/superschematic/runtime/http/go/session"
	"github.com/parable-work/superschematic/runtime/http/go/worker"
	"go.uber.org/zap"

	api "example.com/schemas/api/fixture-reactions-api"
	orm "example.com/schemas/orm/fixture-reactions-db"
	sdk "example.com/schemas/sdk/go/fixture-reactions-api"
	types "example.com/schemas/types/go/fixture-reactions-api"
	dbtypes "example.com/schemas/types/go/fixture-reactions-db"
)

// authenticate is the test's authenticator, in place of the auth an API
// with an authDb wires: Authorization: Bearer <subject>[:<permission>[,...]]
// puts that subject on the request, holding those permissions.
func authenticate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); ok && token != "" {
			subject, held, _ := strings.Cut(token, ":")
			var permissions []string
			if held != "" {
				permissions = strings.Split(held, ",")
			}
			ctx := session.ContextWithPrincipalID(r.Context(), subject)
			ctx = session.ContextWithRoles(ctx, []session.Role{{Name: "test", Permissions: permissions}})
			r = r.WithContext(ctx)
		}
		next.ServeHTTP(w, r)
	})
}

// openDatabase is the ORM of fixture-reactions-db over a schema of its own,
// holding the build's create.sql, which it drops when the test ends, and
// its pool, which the test reads and writes the tables through.
func openDatabase(t *testing.T) (*orm.Database, *pgxpool.Pool) {
	t.Helper()
	url := os.Getenv("` + behaviorServerDatabaseEnv + `")
	if url == "" {
		t.Skip("set ` + behaviorServerDatabaseEnv + ` to run the generated Go server and workers of Reactions against Postgres")
	}
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(admin.Close)
	schema := fmt.Sprintf("behavior_reactions_go_%d", time.Now().UnixNano())
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = admin.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE") })
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = schema + ",public"
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	ddl, err := os.ReadFile("testdata/create.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, string(ddl)); err != nil {
		pool.Close()
		t.Fatalf("apply create.sql: %v", err)
	}
	db, err := orm.ConnectWithPool(pool)
	if err != nil {
		pool.Close()
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	return db, pool
}

func TestReactions(t *testing.T) {
	ctx := context.Background()
	db, pool := openDatabase(t)
	router := chi.NewRouter()
	router.Use(chimiddleware.RequestID)
	router.Use(authenticate)
	if err := api.RegisterRoutes(router, api.Config{DB: db, Logger: zap.NewNop()}); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(router)
	t.Cleanup(server.Close)
	ann, err := sdk.New(sdk.SDKConfig{BaseURL: server.URL})
	if err != nil {
		t.Fatal(err)
	}
	ann.SetToken("ann:projects.write,tasks.write,cycles.write")

	// project creates a planned project through the repository and returns
	// its key in its wire form and in its column's.
	project := func(t *testing.T, name string) (string, string) {
		t.Helper()
		row, err := db.GetProjectRepository().CreateOne(ctx, &orm.ProjectCreate{Name: name})
		if err != nil {
			t.Fatalf("create a project: %v", err)
		}
		return row.Id.String(), row.Id.ToUUID().String()
	}
	// task creates a todo task of the project of key through the
	// repository and returns its key in its wire form and in its column's.
	task := func(t *testing.T, title, key string) (string, string) {
		t.Helper()
		id, err := dbtypes.ParseIdentityUUID(key)
		if err != nil {
			t.Fatal(err)
		}
		row, err := db.GetTaskRepository().CreateOne(ctx, &orm.TaskCreate{Title: title, Project: dbtypes.Project{Id: &id}})
		if err != nil {
			t.Fatalf("create a task: %v", err)
		}
		return row.Id.String(), row.Id.ToUUID().String()
	}
	moveTask := func(t *testing.T, key string, to types.TaskStatusState) {
		t.Helper()
		if _, err := ann.TaskNamespace.Status.Transition(ctx, key, types.TaskStatusTransitionInput{To: to}); err != nil {
			t.Fatalf("move task %s to %s: %v", key, to, err)
		}
	}
	moveProject := func(t *testing.T, key string, to types.ProjectStatusState) {
		t.Helper()
		if _, err := ann.ProjectNamespace.Status.Transition(ctx, key, types.ProjectStatusTransitionInput{To: to}); err != nil {
			t.Fatalf("move project %s to %s: %v", key, to, err)
		}
	}
	status := func(t *testing.T, table, column string) string {
		t.Helper()
		var s string
		if err := pool.QueryRow(ctx, "SELECT status FROM "+table+" WHERE id = $1", column).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	// count is how many messages of the workers' queues meet where:
	// waiting those that wait to run or are running, dead those dead.
	count := func(t *testing.T, where string) int {
		t.Helper()
		var n int
		if err := pool.QueryRow(ctx, "SELECT (SELECT count(*) FROM project_change_queue WHERE "+where+") + (SELECT count(*) FROM task_change_queue WHERE "+where+") + (SELECT count(*) FROM cycle_change_queue WHERE "+where+") + (SELECT count(*) FROM cycle_deadline_queue WHERE "+where+")").Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	waiting := func(t *testing.T) int { return count(t, "state IN ('ready', 'claimed')") }
	dead := func(t *testing.T) int { return count(t, "state = 'dead'") }
	// drive runs the workers' queues in process, as their mains do, until
	// done holds or ten seconds pass, polling every 100 ms, and fails the
	// test when a message went dead.
	drive := func(t *testing.T, done func() bool) {
		t.Helper()
		queues := slices.Concat(api.ProjectReactionsQueues(db, zap.NewNop()), api.TaskReactionsQueues(db, zap.NewNop()), api.CycleReactionsQueues(db, zap.NewNop()))
		running, stop := context.WithCancel(ctx)
		stopped := make(chan error, 1)
		go func() {
			stopped <- worker.RunAll(running, queues, worker.Options{Concurrency: 2, Idle: 100 * time.Millisecond})
		}()
		deadline := time.Now().Add(10 * time.Second)
		for !done() && time.Now().Before(deadline) {
			time.Sleep(100 * time.Millisecond)
		}
		stop()
		if err := <-stopped; err != nil {
			t.Fatalf("the workers: %v", err)
		}
		if n := dead(t); n != 0 {
			t.Fatalf("%d change messages are dead", n)
		}
	}
	drained := func() bool { return waiting(t) == 0 }

	t.Run("a task that starts moves its project to active", func(t *testing.T) {
		p, pColumn := project(t, "One")
		k, _ := task(t, "Plan", p)
		moveTask(t, k, types.TaskStatusState_Doing)
		drive(t, func() bool { return status(t, "project", pColumn) == "active" })
		if got := status(t, "project", pColumn); got != "active" {
			t.Fatalf("the project is %s, want active", got)
		}
	})

	t.Run("a project whose tasks are all done moves to done", func(t *testing.T) {
		p, pColumn := project(t, "Two")
		moveProject(t, p, types.ProjectStatusState_Active)
		first, _ := task(t, "Build", p)
		second, _ := task(t, "Ship", p)
		moveTask(t, first, types.TaskStatusState_Doing)
		moveTask(t, second, types.TaskStatusState_Doing)
		moveTask(t, first, types.TaskStatusState_Done)
		drive(t, drained)
		if got := status(t, "project", pColumn); got != "active" {
			t.Fatalf("the project is %s with one task done, want active", got)
		}
		moveTask(t, second, types.TaskStatusState_Done)
		drive(t, func() bool { return status(t, "project", pColumn) == "done" })
		if got := status(t, "project", pColumn); got != "done" {
			t.Fatalf("the project is %s, want done", got)
		}
	})

	t.Run("a task that is done, reopened and done again closes its project each time", func(t *testing.T) {
		// Done is a state a transition leaves, which finished names (D113):
		// it counts as finished, so the project closes though each task may
		// be reopened.
		p, pColumn := project(t, "Refit")
		moveProject(t, p, types.ProjectStatusState_Active)
		first, _ := task(t, "Strip", p)
		second, _ := task(t, "Coat", p)
		// The tasks' enters doing rule moves the project by its link,
		// whatever state the task is in by then, so a message of it run
		// after the project closed would take the project up again. Each
		// step drains the queues before the next, and the workers stop only
		// once nothing waits.
		for _, k := range []string{first, second} {
			moveTask(t, k, types.TaskStatusState_Doing)
		}
		drive(t, drained)
		for _, k := range []string{first, second} {
			moveTask(t, k, types.TaskStatusState_Done)
		}
		is := func(want string) func() bool {
			return func() bool { return drained() && status(t, "project", pColumn) == want }
		}
		drive(t, is("done"))
		if got := status(t, "project", pColumn); got != "done" {
			t.Fatalf("the project is %s with every task done, want done", got)
		}
		// A reopened task moves nothing by itself.
		moveTask(t, second, types.TaskStatusState_Todo)
		drive(t, drained)
		if got := status(t, "project", pColumn); got != "done" {
			t.Fatalf("the project is %s with a task reopened, want done still", got)
		}
		// The task's own rule takes the project up when it starts again,
		// along the transition the project lists from done.
		moveTask(t, second, types.TaskStatusState_Doing)
		drive(t, is("active"))
		if got := status(t, "project", pColumn); got != "active" {
			t.Fatalf("the project is %s with the task started again, want active", got)
		}
		moveTask(t, second, types.TaskStatusState_Done)
		drive(t, is("done"))
		if got := status(t, "project", pColumn); got != "done" {
			t.Fatalf("the project is %s with the task done again, want done", got)
		}
	})

	t.Run("a task that fails moves its project to failed", func(t *testing.T) {
		p, pColumn := project(t, "Three")
		moveProject(t, p, types.ProjectStatusState_Active)
		k, _ := task(t, "Risk", p)
		moveTask(t, k, types.TaskStatusState_Doing)
		moveTask(t, k, types.TaskStatusState_Failed)
		drive(t, func() bool { return status(t, "project", pColumn) == "failed" })
		if got := status(t, "project", pColumn); got != "failed" {
			t.Fatalf("the project is %s, want failed", got)
		}
	})

	t.Run("a raw SQL write of a task's status is heard and moves its project", func(t *testing.T) {
		p, pColumn := project(t, "Four")
		_, kColumn := task(t, "Quiet", p)
		if _, err := pool.Exec(ctx, "UPDATE task SET status = 'doing', status_entered_at = now() WHERE id = $1", kColumn); err != nil {
			t.Fatal(err)
		}
		drive(t, func() bool { return status(t, "project", pColumn) == "active" })
		if got := status(t, "project", pColumn); got != "active" {
			t.Fatalf("the project is %s, want active", got)
		}
	})

	t.Run("a raw SQL write of a task's priority to urgent starts it, which moves its project", func(t *testing.T) {
		p, pColumn := project(t, "Urgent")
		_, kColumn := task(t, "Hurry", p)
		drive(t, drained)
		if _, err := pool.Exec(ctx, "UPDATE task SET priority = 'urgent' WHERE id = $1", kColumn); err != nil {
			t.Fatal(err)
		}
		drive(t, func() bool { return status(t, "project", pColumn) == "active" })
		if got := status(t, "task", kColumn); got != "doing" {
			t.Fatalf("the task is %s, want doing: its changes rule starts it", got)
		}
		if got := status(t, "project", pColumn); got != "active" {
			t.Fatalf("the project is %s, want active: the task's start, heard, moves it", got)
		}
	})

	t.Run("a then whose target has no transition to its state leaves the target as it is and completes the message", func(t *testing.T) {
		p, _ := project(t, "Five")
		k, kColumn := task(t, "Done", p)
		moveTask(t, k, types.TaskStatusState_Doing)
		moveTask(t, k, types.TaskStatusState_Done)
		drive(t, drained)
		if _, err := pool.Exec(ctx, "UPDATE task SET priority = 'urgent' WHERE id = $1", kColumn); err != nil {
			t.Fatal(err)
		}
		messages := func() int {
			var n int
			if err := pool.QueryRow(ctx, "SELECT count(*) FROM task_change_queue WHERE row_key = $1", kColumn).Scan(&n); err != nil {
				t.Fatal(err)
			}
			return n
		}
		if n := messages(); n != 1 {
			t.Fatalf("the raw write left %d messages of the task, want its one", n)
		}
		drive(t, func() bool { return messages() == 0 })
		if n := messages(); n != 0 {
			t.Fatalf("task_change_queue holds %d messages of the task, want none: the message completes", n)
		}
		if got := status(t, "task", kColumn); got != "done" {
			t.Fatalf("the task is %s, want still done", got)
		}
	})

	// text reads a text column of a row, "" when it holds no value.
	text := func(t *testing.T, table, name, column string) string {
		t.Helper()
		var s *string
		if err := pool.QueryRow(ctx, "SELECT "+name+" FROM "+table+" WHERE id = $1", column).Scan(&s); err != nil {
			t.Fatal(err)
		}
		if s == nil {
			return ""
		}
		return *s
	}

	t.Run("a task that starts gives its project its title as the headline, an update the project's change queue hears", func(t *testing.T) {
		var mu sync.Mutex
		var woken []string
		orm.OnEnqueue(func(queue string) {
			mu.Lock()
			defer mu.Unlock()
			woken = append(woken, queue)
		})
		defer orm.OnEnqueue(nil)
		p, pColumn := project(t, "Seven")
		// The project is active already, so the task's move of it is left
		// and its set (#818) is the one write of the project.
		moveProject(t, p, types.ProjectStatusState_Active)
		k, _ := task(t, "Kickoff", p)
		drive(t, drained)
		if got := text(t, "project", "headline", pColumn); got != "" {
			t.Fatalf("the project's headline is %q before a task starts, want none", got)
		}
		updatedAt := func() time.Time {
			t.Helper()
			var at time.Time
			if err := pool.QueryRow(ctx, "SELECT updated_at FROM project WHERE id = $1", pColumn).Scan(&at); err != nil {
				t.Fatal(err)
			}
			return at
		}
		before := updatedAt()
		mu.Lock()
		woken = nil
		mu.Unlock()
		moveTask(t, k, types.TaskStatusState_Doing)
		drive(t, func() bool { return text(t, "project", "headline", pColumn) == "Kickoff" && drained() })
		if got := text(t, "project", "headline", pColumn); got != "Kickoff" {
			t.Fatalf("the project's headline is %q, want the task's title", got)
		}
		// The set, the project's one write, stamps its updatedAt with the
		// database's clock, as a repository's update would.
		if after := updatedAt(); !after.After(before) {
			t.Fatalf("the project's updatedAt is %v after the set, want later than %v", after, before)
		}
		if got := status(t, "project", pColumn); got != "active" {
			t.Fatalf("the project is %s, want active still: a set moves no status", got)
		}
		// The set is an update of the project through the core, whose
		// write woke Project's change queue.
		mu.Lock()
		got := slices.Clone(woken)
		mu.Unlock()
		if !slices.Contains(got, "fixture-reactions-db/ProjectChange") {
			t.Fatalf("the workers' commands woke %v, want fixture-reactions-db/ProjectChange among them", got)
		}
	})

	t.Run("a task that is done clears its priority", func(t *testing.T) {
		p, _ := project(t, "Eight")
		k, kColumn := task(t, "Wrap", p)
		drive(t, drained)
		if _, err := pool.Exec(ctx, "UPDATE task SET priority = 'low' WHERE id = $1", kColumn); err != nil {
			t.Fatal(err)
		}
		moveTask(t, k, types.TaskStatusState_Doing)
		drive(t, drained)
		if got := text(t, "task", "priority", kColumn); got != "low" {
			t.Fatalf("the task's priority is %q while it is doing, want low", got)
		}
		moveTask(t, k, types.TaskStatusState_Done)
		drive(t, func() bool { return text(t, "task", "priority", kColumn) == "" && drained() })
		if got := text(t, "task", "priority", kColumn); got != "" {
			t.Fatalf("the task's priority is %q, want none: its rule clears it once it is done", got)
		}
		if got := status(t, "task", kColumn); got != "done" {
			t.Fatalf("the task is %s, want done still", got)
		}
	})

	t.Run("a cycle that completes hands its unfinished issues to the next cycle of its team, 200 a command and the rest from a deadline", func(t *testing.T) {
		var mu sync.Mutex
		var woken []string
		orm.OnEnqueue(func(queue string) {
			mu.Lock()
			defer mu.Unlock()
			woken = append(woken, queue)
		})
		defer orm.OnEnqueue(nil)
		// cycle creates a planned cycle of team starting on day of January
		// and returns its key in its wire form and in its column's.
		cycle := func(name, team string, day int) (string, string) {
			t.Helper()
			row, err := db.GetCycleRepository().CreateOne(ctx, &orm.CycleCreate{Name: name, Team: team, StartsAt: dbtypes.TemporalDateTime(time.Date(2026, 1, day, 0, 0, 0, 0, time.UTC))})
			if err != nil {
				t.Fatalf("create a cycle: %v", err)
			}
			return row.Id.String(), row.Id.ToUUID().String()
		}
		moveCycle := func(key string, to types.CycleStatusState) {
			t.Helper()
			if _, err := ann.CycleNamespace.Status.Transition(ctx, key, types.CycleStatusTransitionInput{To: to}); err != nil {
				t.Fatalf("move cycle %s to %s: %v", key, to, err)
			}
		}
		// The next cycle of core by start is Week 2, which starts before
		// Week 3 though it was made after it; edge's cycle is another team's.
		first, firstColumn := cycle("Week 1", "core", 1)
		_, laterColumn := cycle("Week 3", "core", 15)
		_, nextColumn := cycle("Week 2", "core", 8)
		_, edgeColumn := cycle("Edge 1", "edge", 2)
		// 210 issues of Week 1 by raw SQL: 205 unfinished (todo or doing), 3
		// done and 2 dropped, which have an outcome and stay.
		tag, err := pool.Exec(ctx, "INSERT INTO issue (title, cycle_id, status, status_entered_at) SELECT 'Issue ' || g, $1, CASE WHEN g <= 3 THEN 'done' WHEN g <= 5 THEN 'dropped' WHEN g % 2 = 0 THEN 'doing' ELSE 'todo' END, now() FROM generate_series(1, 210) g", firstColumn)
		if err != nil || tag.RowsAffected() != 210 {
			t.Fatalf("insert the issues: %v, %d rows", err, tag.RowsAffected())
		}
		// issues is how many issues a cycle holds and how many of them are
		// carried.
		issues := func(column string) [2]int {
			t.Helper()
			var n [2]int
			if err := pool.QueryRow(ctx, "SELECT count(*), count(*) FILTER (WHERE carried) FROM issue WHERE cycle_id = $1", column).Scan(&n[0], &n[1]); err != nil {
				t.Fatal(err)
			}
			return n
		}
		moveCycle(first, types.CycleStatusState_Active)
		drive(t, drained)
		if got := issues(nextColumn); got != [2]int{} {
			t.Fatalf("Week 2 holds %v issues while Week 1 is active, want none", got)
		}
		mu.Lock()
		woken = nil
		mu.Unlock()
		moveCycle(first, types.CycleStatusState_Completed)
		drive(t, func() bool { return issues(nextColumn)[0] == 205 && drained() })
		for _, want := range []struct {
			name, column string
			issues       [2]int
		}{{"Week 2", nextColumn, [2]int{205, 205}}, {"Week 1", firstColumn, [2]int{5, 0}}, {"Week 3", laterColumn, [2]int{}}, {"Edge 1", edgeColumn, [2]int{}}} {
			if got := issues(want.column); got != want.issues {
				t.Errorf("%s holds %d issues, %d carried; want %d, %d carried", want.name, got[0], got[1], want.issues[0], want.issues[1])
			}
		}
		// The change's command wrote 200 issues and armed the deadline
		// that wrote the other 5.
		mu.Lock()
		got := slices.Clone(woken)
		mu.Unlock()
		if !slices.Contains(got, "fixture-reactions-db/CycleDeadline") {
			t.Errorf("the workers' commands woke %v, want fixture-reactions-db/CycleDeadline among them", got)
		}
	})

	t.Run("in drain mode each worker takes a slot, drains what a raw write left, and stops of itself, and a command wakes the change queue of each row it writes", func(t *testing.T) {
		var mu sync.Mutex
		var woken []string
		orm.OnEnqueue(func(queue string) {
			mu.Lock()
			defer mu.Unlock()
			woken = append(woken, queue)
		})
		defer orm.OnEnqueue(nil)
		heard := func() []string {
			mu.Lock()
			defer mu.Unlock()
			out := slices.Clone(woken)
			woken = nil
			return out
		}
		p, pColumn := project(t, "Six")
		_, kColumn := task(t, "Tide", p)
		// A create through the core wakes the change queue of the row it
		// wrote, whose trigger writes the message (D145).
		if got := heard(); !slices.Contains(got, "fixture-reactions-db/TaskChange") {
			t.Fatalf("the creates woke %v, want fixture-reactions-db/TaskChange among them", got)
		}
		// mine is how many messages of this case's project and task wait.
		mine := func() int {
			var n int
			if err := pool.QueryRow(ctx, "SELECT (SELECT count(*) FROM project_change_queue WHERE row_key = $1 AND state IN ('ready', 'claimed')) + (SELECT count(*) FROM task_change_queue WHERE row_key = $2 AND state IN ('ready', 'claimed'))", pColumn, kColumn).Scan(&n); err != nil {
				t.Fatal(err)
			}
			return n
		}
		drive(t, func() bool { return mine() == 0 })
		heard()
		// A raw write wakes nothing: its trigger alone hears it.
		if _, err := pool.Exec(ctx, "UPDATE task SET status = 'doing', status_entered_at = now() WHERE id = $1", kColumn); err != nil {
			t.Fatal(err)
		}
		if got := heard(); len(got) != 0 {
			t.Fatalf("a raw write woke %v", got)
		}
		slots := func() int {
			var n int
			if err := pool.QueryRow(ctx, "SELECT count(*) FROM pg_locks WHERE locktype = 'advisory' AND granted AND classid::int IN (hashtext('superschematic.drain.project_change_queue'), hashtext('superschematic.drain.task_change_queue'))").Scan(&n); err != nil {
				t.Fatal(err)
			}
			return n
		}
		drain := &worker.Drain{Idle: 1500 * time.Millisecond}
		stopped := make(chan error, 2)
		for _, queues := range [][]worker.Queue{api.ProjectReactionsQueues(db, zap.NewNop()), api.TaskReactionsQueues(db, zap.NewNop())} {
			go func() {
				stopped <- worker.RunAll(ctx, queues, worker.Options{Concurrency: 2, Idle: 50 * time.Millisecond, Drain: drain})
			}()
		}
		held := 0
		for deadline := time.Now().Add(3 * time.Second); held < 2 && time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
			held = max(held, slots())
		}
		if held != 2 {
			t.Errorf("the two workers held %d slots, want one each", held)
		}
		for range 2 {
			select {
			case err := <-stopped:
				if err != nil {
					t.Fatalf("a worker in drain mode: %v", err)
				}
			case <-time.After(20 * time.Second):
				t.Fatal("a worker in drain mode did not stop of itself once its queues were idle")
			}
		}
		if got := status(t, "project", pColumn); got != "active" {
			t.Fatalf("the project is %s, want active: the raw write, drained, moves it", got)
		}
		if n := mine(); n != 0 {
			t.Fatalf("%d change messages of the case's rows wait after the workers drained", n)
		}
		if n := slots(); n != 0 {
			t.Fatalf("%d slots are held after the workers stopped", n)
		}
		// The task's change moved the project through the core, whose
		// write of the project woke Project's change queue, by its name
		// under its database (D145).
		if got := heard(); !slices.Contains(got, "fixture-reactions-db/ProjectChange") {
			t.Fatalf("the workers' commands woke %v, want fixture-reactions-db/ProjectChange among them", got)
		}
	})
}
`
