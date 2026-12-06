// fixture-workflow-named-api's generated Go server end to end (#817), run
// by TestWorkflowNamedGoServer: the routes of an Issue whose status is a
// Workflow bound to its team's named states, each a TeamState in one
// category, served over the ORM of fixture-workflow-named-db with a test
// authenticator in front of them and called through the generated Go SDK.
// Each case runs on a SQLite file with the build's SQLite DDL applied and,
// when WORKFLOW_NAMED_TEST_DATABASE_URL is set, on Postgres in a schema of
// its own with create.sql applied, holding both answers equal. The cases
// are the ones the TypeScript repositories are held to (tsgen's
// workflow-named.test.ts) for a create and a transition that names a
// state: createIssue hands the named state its body names to the
// behaviors' core as it is, and the server answers the core's refusals.
package fixtureworkflownamedapi_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	chimiddleware "github.com/go-chi/chi/v5/middleware"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/parable-work/superschematic/runtime/http/go/session"
	"go.uber.org/zap"
	_ "modernc.org/sqlite"

	api "example.com/schemas/api/fixture-workflow-named-api"
	orm "example.com/schemas/orm/fixture-workflow-named-db"
	sdk "example.com/schemas/sdk/go/fixture-workflow-named-api"
	types "example.com/schemas/types/go/fixture-workflow-named-api"
)

func must[T any](value T, err error) T {
	if err != nil {
		panic(err)
	}
	return value
}

// authenticate is the test's authenticator, in place of the auth an API
// with an authDb wires: Authorization: Bearer <subject>[:<permission>[,...]]
// puts that subject on the request, holding those permissions, as an
// identity middleware puts its principal and roles; no header, no caller.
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

// openSQLite is the ORM over a SQLite file of the test's own, holding the
// build's SQLite DDL.
func openSQLite(t *testing.T) orm.DatabaseInterface {
	t.Helper()
	ctx := context.Background()
	ddl := must(os.ReadFile("testdata/sqlite.sql"))
	raw := must(sql.Open("sqlite", orm.SQLiteDSN(filepath.Join(t.TempDir(), "workflow_named.sqlite"))))
	if _, err := raw.ExecContext(ctx, string(ddl)); err != nil {
		t.Fatalf("apply the SQLite DDL: %v", err)
	}
	db := must(orm.OpenSQLite(ctx, raw))
	t.Cleanup(db.Close)
	return db
}

// openPostgres is the ORM over a schema of the test's own, holding the
// build's create.sql, which it drops when the test ends.
func openPostgres(t *testing.T) orm.DatabaseInterface {
	t.Helper()
	target := os.Getenv("WORKFLOW_NAMED_TEST_DATABASE_URL")
	ctx := context.Background()
	admin := must(pgxpool.New(ctx, target))
	t.Cleanup(admin.Close)
	schema := fmt.Sprintf("workflow_named_go_%d", time.Now().UnixNano())
	must(admin.Exec(ctx, "CREATE SCHEMA "+schema))
	t.Cleanup(func() { _, _ = admin.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE") })
	cfg := must(pgxpool.ParseConfig(target))
	cfg.ConnConfig.RuntimeParams["search_path"] = schema + ",public"
	pool := must(pgxpool.NewWithConfig(ctx, cfg))
	t.Cleanup(pool.Close)
	if _, err := pool.Exec(ctx, string(must(os.ReadFile("testdata/create.sql")))); err != nil {
		t.Fatalf("apply create.sql: %v", err)
	}
	return must(orm.ConnectWithPool(pool))
}

// world is the generated routes over a database, two teams and their
// named states, and two callers: sam, who holds no permission, and kim,
// who holds issues.start, the one a move from todo to in_progress needs.
type world struct {
	t        *testing.T
	ctx      context.Context
	db       orm.DatabaseInterface
	sam, kim *sdk.FixtureWorkflowNamedApiSDK
	// teams and states are the keys of the teams and of their named
	// states, by name, in their wire form.
	teams, states map[string]string
}

func newWorld(t *testing.T, open func(*testing.T) orm.DatabaseInterface) *world {
	t.Helper()
	db := open(t)
	router := chi.NewRouter()
	router.Use(chimiddleware.RequestID)
	router.Use(authenticate)
	if err := api.RegisterRoutes(router, api.Config{DB: db, Logger: zap.NewNop()}); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(router)
	t.Cleanup(server.Close)
	as := func(token string) *sdk.FixtureWorkflowNamedApiSDK {
		client := must(sdk.New(sdk.SDKConfig{BaseURL: server.URL}))
		client.SetToken(token)
		return client
	}
	w := &world{t: t, ctx: context.Background(), db: db, sam: as("sam"), kim: as("kim:issues.start"), teams: map[string]string{}, states: map[string]string{}}
	for _, name := range []string{"core", "ops"} {
		team, err := w.sam.TeamsNamespace.CreateTeam(w.ctx, types.CreateTeamInput{Name: name})
		if err != nil {
			t.Fatalf("create the team %s: %v", name, err)
		}
		w.teams[name] = team.Id.String()
	}
	for _, state := range []struct {
		name, team string
		category   types.TeamStateCategory
		position   int64
	}{
		{"triage", "core", types.TeamStateCategory_Backlog, 1},
		{"todoLater", "core", types.TeamStateCategory_Todo, 2},
		{"todoFirst", "core", types.TeamStateCategory_Todo, 1},
		{"doing", "core", types.TeamStateCategory_InProgress, 1},
		{"review", "core", types.TeamStateCategory_InProgress, 2},
		{"opsTriage", "ops", types.TeamStateCategory_Backlog, 1},
	} {
		created, err := w.sam.TeamsNamespace.CreateTeamState(w.ctx, w.teams[state.team], types.CreateTeamStateInput{Name: state.name, Category: state.category, Position: types.GenericInt64(state.position)})
		if err != nil {
			t.Fatalf("create the named state %s: %v", state.name, err)
		}
		w.states[state.name] = created.Id.String()
	}
	return w
}

// in is the world as the case t sees it: its helpers fail t.
func (w *world) in(t *testing.T) *world {
	seen := *w
	seen.t = t
	return &seen
}

// label replaces the world's random keys with their names, so answers on
// SQLite and Postgres compare equal.
func (w *world) label(text string) string {
	var pairs []string
	for _, keys := range []map[string]string{w.teams, w.states} {
		for name, key := range keys {
			pairs = append(pairs, key, name)
			if id, err := types.ParseIdentityUUID(key); err == nil {
				pairs = append(pairs, id.ToUUID().String(), name)
			}
		}
	}
	return strings.NewReplacer(pairs...).Replace(text)
}

// state is a named state's key as a create's body takes it.
func (w *world) state(name string) *types.IdentityUUID {
	w.t.Helper()
	id := must(types.ParseIdentityUUID(w.states[name]))
	return &id
}

// named is the name of the named state a view or a result holds, "none"
// for none.
func (w *world) named(key string) string {
	if key == "" {
		return "none"
	}
	return w.label(key)
}

// shown is an issue as the API answers it: its status and its named state.
func (w *world) shown(view types.IssueView) string {
	state := ""
	if view.StateId != nil {
		state = view.StateId.String()
	}
	return view.Status + " " + w.named(state)
}

// stored is the issues titled title as their table holds them, read past
// the API: each one's status, named state and version.
func (w *world) stored(title string) []string {
	w.t.Helper()
	rows, _, err := w.db.GetIssueRepository().FindMany(orm.AsSystem(w.ctx), &orm.IssueFilter{Title: &orm.StringFilter{Eq: &title}}, &orm.IssueFindOptions{Fields: orm.IssueFields{}.All()})
	if err != nil {
		w.t.Fatalf("find the issues titled %q: %v", title, err)
	}
	out := []string{}
	for _, row := range rows {
		state := ""
		if row.State != nil && row.State.Id != nil {
			state = row.State.Id.String()
		}
		out = append(out, fmt.Sprintf("%s %s v%d", row.Status, w.named(state), row.Version))
	}
	return out
}

// refusal is a refused call as the server answered it: its HTTP status,
// its code, and the veto's code and details.
type refusal struct {
	Status      int            `json:"status"`
	Code        string         `json:"code"`
	Detail      string         `json:"detail"`
	VetoCode    any            `json:"vetoCode"`
	VetoDetails map[string]any `json:"vetoDetails"`
}

func (w *world) refused(what string, err error) refusal {
	w.t.Helper()
	var apiErr *sdk.APIError
	if !errors.As(err, &apiErr) {
		w.t.Fatalf("%s: %v, want the API's refusal", what, err)
	}
	out := refusal{Status: apiErr.StatusCode, Code: apiErr.Code, Detail: w.label(apiErr.Message), VetoCode: apiErr.Details["vetoCode"]}
	if details, ok := apiErr.Details["vetoDetails"].(map[string]any); ok {
		out.VetoDetails = map[string]any{}
		for name, value := range details {
			if text, isText := value.(string); isText {
				value = w.label(text)
			}
			out.VetoDetails[name] = value
		}
	}
	return out
}

// wantVetoed holds a refused call to the Workflow's veto: 409, the code
// vetoed, and the veto's code.
func (w *world) wantVetoed(what string, err error, vetoCode string) refusal {
	w.t.Helper()
	got := w.refused(what, err)
	if got.Status != http.StatusConflict || got.Code != "vetoed" || got.VetoCode != vetoCode {
		w.t.Fatalf("%s refused with %+v, want 409 vetoed, vetoCode %s", what, got, vetoCode)
	}
	return got
}

func workflowNamedCases(t *testing.T, open func(*testing.T) orm.DatabaseInterface) map[string]any {
	answers := map[string]any{}
	w := newWorld(t, open)
	core := w.teams["core"]
	state := func(name string) types.InputField[string] {
		return types.InputField[string]{Set: true, Value: w.states[name]}
	}

	t.Run("a create that names no state starts in the initial state with no named state", func(t *testing.T) {
		w := w.in(t)
		view, err := w.sam.IssuesNamespace.CreateIssue(w.ctx, core, types.CreateIssueInput{Title: "Plain"})
		if err != nil {
			t.Fatalf("create an issue: %v", err)
		}
		if view.Title != "Plain" || view.TeamId.String() != core || w.shown(view) != "backlog none" {
			t.Fatalf("the created issue = %+v, want Plain of core in backlog with no named state", view)
		}
		read, err := w.sam.IssuesNamespace.GetIssue(w.ctx, view.Id.String())
		if err != nil {
			t.Fatalf("read the issue: %v", err)
		}
		if w.shown(read) != "backlog none" {
			t.Fatalf("the issue read back = %+v", read)
		}
		// A create and nothing more: the first version of its row.
		stored := w.stored("Plain")
		if want := []string{"backlog none v1"}; !slices.Equal(stored, want) {
			t.Fatalf("the stored issue = %v, want %v", stored, want)
		}
		answers["plain"] = map[string]any{"created": w.shown(view), "read": w.shown(read), "stored": stored}
	})

	t.Run("a create that names a named state of the initial category starts in it", func(t *testing.T) {
		w := w.in(t)
		view, err := w.sam.IssuesNamespace.CreateIssue(w.ctx, core, types.CreateIssueInput{Title: "Sort it", StateId: w.state("triage")})
		if err != nil {
			t.Fatalf("create an issue in triage: %v", err)
		}
		if w.shown(view) != "backlog triage" {
			t.Fatalf("the created issue = %+v, want backlog in triage", view)
		}
		read, err := w.sam.IssuesNamespace.GetIssue(w.ctx, view.Id.String())
		if err != nil {
			t.Fatalf("read the issue: %v", err)
		}
		if w.shown(read) != "backlog triage" {
			t.Fatalf("the issue read back = %+v", read)
		}
		// The create set the relation itself: no transition followed it.
		stored := w.stored("Sort it")
		if want := []string{"backlog triage v1"}; !slices.Equal(stored, want) {
			t.Fatalf("the stored issue = %v, want %v", stored, want)
		}
		answers["initial"] = map[string]any{"created": w.shown(view), "read": w.shown(read), "stored": stored}
	})

	t.Run("a create that names another team's named state is refused as named_state_foreign", func(t *testing.T) {
		w := w.in(t)
		// opsTriage is of backlog, the initial state's category, so its
		// team alone refuses it.
		_, err := w.sam.IssuesNamespace.CreateIssue(w.ctx, core, types.CreateIssueInput{Title: "Borrow it", StateId: w.state("opsTriage")})
		got := w.wantVetoed("a create in another team's named state", err, "named_state_foreign")
		if want := map[string]any{"state": "opsTriage", "team": "core"}; !sameDetails(got.VetoDetails, want) {
			t.Fatalf("the veto's details = %v, want %v", got.VetoDetails, want)
		}
		if !strings.Contains(got.Detail, "TeamState opsTriage is a named state of team ops, not of Issue") {
			t.Fatalf("the refusal's detail = %q", got.Detail)
		}
		if stored := w.stored("Borrow it"); len(stored) != 0 {
			t.Fatalf("the refused create kept %v", stored)
		}
		answers["foreign"] = map[string]any{"status": got.Status, "code": got.Code, "vetoCode": got.VetoCode, "vetoDetails": got.VetoDetails}
	})

	t.Run("a create that names a named state of another category is refused as named_state_not_initial", func(t *testing.T) {
		w := w.in(t)
		// Another category is refused whether a transition from the
		// initial state leads to it (todo) or none does (in_progress), and
		// whatever the caller holds.
		var refusals []any
		for name, category := range map[string]string{"todoLater": "todo", "review": "in_progress"} {
			_, err := w.kim.IssuesNamespace.CreateIssue(w.ctx, core, types.CreateIssueInput{Title: "Rush it", StateId: w.state(name)})
			got := w.wantVetoed("a create in "+name, err, "named_state_not_initial")
			if want := map[string]any{"state": name, "category": category, "initial": "backlog"}; !sameDetails(got.VetoDetails, want) {
				t.Fatalf("the veto's details = %v, want %v", got.VetoDetails, want)
			}
			if want := "TeamState " + name + " is a named state of " + category + ", and Issue"; !strings.Contains(got.Detail, want) || !strings.Contains(got.Detail, "status starts in backlog: create it in a named state of backlog, then make the transition") {
				t.Fatalf("the refusal's detail = %q", got.Detail)
			}
			refusals = append(refusals, map[string]any{"status": got.Status, "code": got.Code, "vetoCode": got.VetoCode, "vetoDetails": got.VetoDetails})
		}
		if stored := w.stored("Rush it"); len(stored) != 0 {
			t.Fatalf("the refused creates kept %v", stored)
		}
		sort.Slice(refusals, func(i, j int) bool { return fmt.Sprint(refusals[i]) < fmt.Sprint(refusals[j]) })
		answers["not_initial"] = refusals
	})

	t.Run("a transition that names a state moves the status to its category and sets the relation", func(t *testing.T) {
		w := w.in(t)
		view, err := w.sam.IssuesNamespace.CreateIssue(w.ctx, core, types.CreateIssueInput{Title: "Fix it"})
		if err != nil {
			t.Fatalf("create an issue: %v", err)
		}
		id := view.Id.String()
		moved, err := w.sam.IssueNamespace.Status.Transition(w.ctx, id, types.IssueStatusTransitionInput{State: state("todoLater")})
		if err != nil {
			t.Fatalf("move the issue to todoLater: %v", err)
		}
		if moved.From != types.IssueStatusState_Backlog || moved.To != types.IssueStatusState_Todo || w.named(moved.State) != "todoLater" {
			t.Fatalf("the move to todoLater answered %+v, want backlog to todo in todoLater", moved)
		}
		read, err := w.sam.IssuesNamespace.GetIssue(w.ctx, id)
		if err != nil {
			t.Fatalf("read the issue: %v", err)
		}
		if w.shown(read) != "todo todoLater" {
			t.Fatalf("the issue read back = %+v, want todo in todoLater", read)
		}
		// The move meets the transition's permission: todo to in_progress
		// needs issues.start, which sam does not hold and kim does.
		_, err = w.sam.IssueNamespace.Status.Transition(w.ctx, id, types.IssueStatusTransitionInput{State: state("doing")})
		forbidden := w.refused("sam's move to doing", err)
		if forbidden.Status != http.StatusForbidden || forbidden.Code != "forbidden" {
			t.Fatalf("sam's move to doing refused with %+v, want 403 forbidden", forbidden)
		}
		started, err := w.kim.IssueNamespace.Status.Transition(w.ctx, id, types.IssueStatusTransitionInput{State: state("doing")})
		if err != nil {
			t.Fatalf("kim's move to doing: %v", err)
		}
		if started.From != types.IssueStatusState_Todo || started.To != types.IssueStatusState_InProgress || w.named(started.State) != "doing" {
			t.Fatalf("the move to doing answered %+v, want todo to in_progress in doing", started)
		}
		stored := w.stored("Fix it")
		if len(stored) != 1 || !strings.HasPrefix(stored[0], "in_progress doing ") {
			t.Fatalf("the stored issue = %v, want in_progress in doing", stored)
		}
		answers["transition"] = map[string]any{
			"moved":     fmt.Sprintf("%s %s %s", moved.From, moved.To, w.named(moved.State)),
			"read":      w.shown(read),
			"forbidden": []any{forbidden.Status, forbidden.Code},
			"started":   fmt.Sprintf("%s %s %s", started.From, started.To, w.named(started.State)),
			"stored":    stored,
		}
	})

	return answers
}

// sameDetails holds a veto's details to want, by their JSON.
func sameDetails(got, want map[string]any) bool {
	g, _ := json.Marshal(got)
	w, _ := json.Marshal(want)
	return string(g) == string(w)
}

// TestWorkflowNamed runs the cases on SQLite and, with a Postgres, on
// Postgres, and holds each case's answers on the two equal.
func TestWorkflowNamed(t *testing.T) {
	var answers [2]map[string]any
	t.Run("sqlite", func(t *testing.T) { answers[0] = workflowNamedCases(t, openSQLite) })
	if os.Getenv("WORKFLOW_NAMED_TEST_DATABASE_URL") == "" {
		t.Log("set WORKFLOW_NAMED_TEST_DATABASE_URL to run the same cases on Postgres")
		return
	}
	t.Run("postgres", func(t *testing.T) { answers[1] = workflowNamedCases(t, openPostgres) })
	compareAnswers(t, answers)
}

func compareAnswers(t *testing.T, answers [2]map[string]any) {
	t.Helper()
	names := make([]string, 0, len(answers[0]))
	for name := range answers[0] {
		names = append(names, name)
	}
	sort.Strings(names)
	if len(names) == 0 || len(answers[1]) != len(names) {
		t.Fatalf("the cases answered %d times on SQLite and %d on Postgres", len(names), len(answers[1]))
	}
	for _, name := range names {
		sqlite, _ := json.MarshalIndent(answers[0][name], "", " ")
		postgres, _ := json.MarshalIndent(answers[1][name], "", " ")
		if string(sqlite) != string(postgres) {
			t.Errorf("%s: SQLite and Postgres differ\nsqlite:   %s\npostgres: %s", name, sqlite, postgres)
		}
	}
	if !t.Failed() {
		t.Logf("SQLite and Postgres answered %d cases alike", len(names))
	}
}
