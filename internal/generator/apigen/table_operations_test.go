package apigen_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/apigen/sessionauth"
	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/loader/verify"
	ir "github.com/parable-work/superschematic/ir"
)

// The table operations fixture (D106): fixture-tracker-api serves the
// tables of fixture-tracker-db, its one DB dependency, from methods marked
// @tableOperation, beside one operation the project writes,
// Teams.summarizeTeam.
var trackerFixtures = behaviorFixtures{"fixture-tracker-api", "fixture-tracker-db"}

// TestTableOperationEndpoints: an operation marked @tableOperation is an
// endpoint as any other for the documents, with the loader's record
// (D106), and the Go server's view leaves it out of what the project
// implements: the namespaces, the interface, the scaffolds and the
// implementation scaffold hold summarizeTeam alone, the router mounts the
// rest on handlers over the ORM, and tables.go is modelled from them.
func TestTableOperationEndpoints(t *testing.T) {
	api, db := loadFixturePair(t, trackerFixtures)
	output := generatePairAPI(t, trackerFixtures, api, db)

	var kinds []string
	for _, ep := range output.Endpoints {
		if to := ep.TableOperation(); to != nil {
			kinds = append(kinds, ep.Method+" "+ep.Path+" "+to.Kind+" "+to.Type+" "+ep.TableFunc())
		}
	}
	want := []string{
		"DELETE /api/issues/{id} delete Issue tableIssuesDeleteIssue",
		"GET /api/issues/{id} read Issue tableIssuesGetIssue",
		"PATCH /api/issues/{id} update Issue tableIssuesUpdateIssue",
		"DELETE /api/issues/{id}/watch remove Issue tableWatchingUnwatchIssue",
		"PUT /api/issues/{id}/watch add Issue tableWatchingWatchIssue",
		"DELETE /api/issues/{id}/watchers/{member} remove Issue tableWatchingRemoveIssueWatcher",
		"PUT /api/issues/{id}/watchers/{member} add Issue tableWatchingAddIssueWatcher",
		"GET /api/issues/{issueId}/comments list Comment tableCommentsListComments",
		"POST /api/issues/{issueId}/comments create Comment tableCommentsCreateComment",
		"DELETE /api/issues/{issueId}/comments/{id} delete Comment tableCommentsDeleteComment",
		"POST /api/issues/{issueId}/notes create Note tableNotesCreateNote",
		"POST /api/labels create Label tableLabelsCreateLabel",
		"GET /api/labels/{id} read Label tableLabelsGetLabel",
		"POST /api/labels/{id}/merge/{into} merge Label tableLabelsMergeLabel",
		"GET /api/members list Member tableMembersListMembers",
		"POST /api/members create Member tableMembersCreateMember",
		"GET /api/notes list Note tableNotesListNotes",
		"DELETE /api/notes/{id} delete Note tableNotesDeleteNote",
		"GET /api/notes/{id} read Note tableNotesGetNote",
		"PATCH /api/notes/{id} update Note tableNotesUpdateNote",
		"GET /api/public/issues/{id} read Issue tableIssuesGetIssueForGuest",
		"GET /api/teams list Team tableTeamsListTeams",
		"POST /api/teams create Team tableTeamsCreateTeam",
		"GET /api/teams/{id} read Team tableTeamsGetTeam",
		"GET /api/teams/{teamId}/issues list Issue tableIssuesListIssues",
		"POST /api/teams/{teamId}/issues create Issue tableIssuesCreateIssue",
		"POST /api/teams/{teamId}/watching/issues create Issue tableWatchingCreateWatchedIssue",
		"GET /api/watching/comments list Comment tableWatchingListWatchedComments",
		"GET /api/watching/issues list Issue tableWatchingListWatchedIssues",
		"GET /api/watching/issues/{id} read Issue tableWatchingGetWatchedIssue",
		"PATCH /api/watching/issues/{id} update Issue tableWatchingUpdateWatchedIssue",
	}
	if !slices.Equal(kinds, want) {
		t.Fatalf("table endpoints =\n%s\nwant\n%s", strings.Join(kinds, "\n"), strings.Join(want, "\n"))
	}
	if !output.HasTableEndpoints() || !output.TakesDatabase() || output.HasBehaviorEndpoints() {
		t.Fatalf("HasTableEndpoints %t, TakesDatabase %t, HasBehaviorEndpoints %t", output.HasTableEndpoints(), output.TakesDatabase(), output.HasBehaviorEndpoints())
	}
	// Deps hold the database's ORM and its Go types, which tables.go reads
	// and writes the rows of; none of its tables composes a behavior.
	if deps := output.Deps; deps.Database != trackerFixtures.db || deps.ORMModule != "example.com/schemas/orm/fixture-tracker-db" || deps.Rules ||
		deps.DatabaseTypes != "example.com/schemas/types/go/fixture-tracker-db" || deps.DatabaseTypesAlias != "fixturetrackerdb" {
		t.Fatalf("Deps = %+v", deps)
	}
	if !slices.Contains(output.IndirectModules, output.Deps.DatabaseTypes) {
		t.Errorf("go.mod does not reach %s: %v", output.Deps.DatabaseTypes, output.IndirectModules)
	}
	// Each documents itself (D111): a title and a tool from its method,
	// which the OpenAPI document and the tool documents then carry; the
	// operation the project writes declares neither.
	for _, ep := range output.Endpoints {
		switch ep.Name {
		case "listIssues":
			if ep.Docs == nil || ep.Docs.Title != "List issues" || ep.Docs.Capability != "issues.list-issues" || ep.MCP == nil || ep.MCP.Hidden || ep.MCP.Handle != "list_issues" || ep.MCP.Name != "List issues" || ep.MCP.Invocation.Value != "auto" {
				t.Errorf("listIssues: docs %+v, mcp %+v", ep.Docs, ep.MCP)
			}
		case "summarizeTeam":
			if ep.Docs != nil || ep.MCP != nil {
				t.Errorf("summarizeTeam, which the project writes: docs %+v, mcp %+v", ep.Docs, ep.MCP)
			}
		}
	}
	if !strings.Contains(output.OpenAPISpecRaw, `"summary": "List issues"`) || !strings.Contains(output.OpenAPISpecRaw, `"summary": "Delete note"`) {
		t.Error("the OpenAPI document lacks the table operations' summaries")
	}
	// The documents hold every operation.
	if len(output.Endpoints) != len(want)+1 || !strings.Contains(output.OpenAPISpecRaw, `"/api/teams/{teamId}/issues"`) || !strings.Contains(output.PermissionCatalogJSON, "issues.write") {
		t.Errorf("the output holds %d endpoints", len(output.Endpoints))
	}

	view, err := apigen.ImplementedOutput(output)
	if err != nil {
		t.Fatal(err)
	}
	// tables.go serves every table operation, mergeLabel's (D147) among
	// them, so the implemented view holds teams (summarizeTeam) alone.
	served := len(want)
	var implNames []string
	for _, ep := range view.Endpoints {
		implNames = append(implNames, ep.Name)
	}
	if !slices.Equal(view.Namespaces, []string{"teams"}) || !slices.Equal(implNames, []string{"summarizeTeam"}) || len(view.TableEndpoints) != served {
		t.Fatalf("the implemented view has namespaces %v, endpoints %v and %d table endpoints, want [teams], [summarizeTeam] and %d", view.Namespaces, implNames, len(view.TableEndpoints), served)
	}
	if len(view.HandlerEndpoints()) != len(want)+1 || len(view.RoutedEndpoints()) != len(want)+1 {
		t.Errorf("the router has %d handlers and %d routes, want %d of each", len(view.HandlerEndpoints()), len(view.RoutedEndpoints()), len(want)+1)
	}
	// The router's flags count the table operations' routes; the
	// interface's imports only what the project implements.
	if !view.HasAuth || !view.HasPermissionEndpoints || !view.RoutesNeedPaging() || !view.RoutesNeedFilters() || view.HasPagedEndpoints() || view.HasFilteredEndpoints {
		t.Errorf("flags: HasAuth %t, HasPermissionEndpoints %t, RoutesNeedPaging %t, RoutesNeedFilters %t, HasPagedEndpoints %t, HasFilteredEndpoints %t",
			view.HasAuth, view.HasPermissionEndpoints, view.RoutesNeedPaging(), view.RoutesNeedFilters(), view.HasPagedEndpoints(), view.HasFilteredEndpoints)
	}
	tables := view.Tables
	if tables == nil || tables.Database != trackerFixtures.db || len(tables.Handlers) != served || len(tables.Filters) != 2 {
		t.Fatalf("Tables = %+v", tables)
	}
	var views, rows []string
	for _, v := range tables.Views {
		views = append(views, v.Func+" "+v.RowType)
	}
	for _, r := range tables.Rows {
		rows = append(rows, r.Var)
	}
	if !slices.Equal(views, []string{"asCommentView fixturetrackerdb.Comment", "asIssueGuestView fixturetrackerdb.Issue", "asIssueView fixturetrackerdb.Issue", "asLabelView fixturetrackerdb.Label", "asMemberView fixturetrackerdb.Member", "asNoteView fixturetrackerdb.Note", "asTeamView fixturetrackerdb.Team", "asWatchedIssueView fixturetrackerdb.Issue"}) ||
		!slices.Equal(rows, []string{"rowsOfComment", "rowsOfIssue", "rowsOfLabel", "rowsOfMember", "rowsOfNote", "rowsOfTeam"}) {
		t.Errorf("views %v, rows %v", views, rows)
	}
	// The output Generate returned is as it was.
	if output.Tables != nil || output.TableEndpoints != nil || len(output.Endpoints) != len(want)+1 {
		t.Error("ImplementedOutput changed the output it was given")
	}

	// What the project implements, in each file written for it.
	outDir := t.TempDir()
	if err := apigen.WriteAPI(output, outDir); err != nil {
		t.Fatalf("write api: %v", err)
	}
	if _, err := apigen.WriteScaffolds(output, filepath.Join(outDir, "scaffolds")); err != nil {
		t.Fatalf("write scaffolds: %v", err)
	}
	if _, err := apigen.WriteImplementationScaffold(output, filepath.Join(outDir, "impl")); err != nil {
		t.Fatalf("write implementation scaffold: %v", err)
	}
	read := func(name string) string {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(outDir, name))
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	methods := func(source, receiver string) []string {
		var names []string
		for _, line := range strings.Split(source, "\n") {
			line = strings.TrimSpace(line)
			if name, _, ok := strings.Cut(strings.TrimPrefix(line, receiver), "(ctx context.Context"); ok && strings.HasPrefix(line, receiver) {
				names = append(names, name)
			}
		}
		return names
	}
	interfaces := read("interfaces.go")
	if got := methods(interfaces, ""); !slices.Equal(got, []string{"SummarizeTeam"}) || strings.Count(interfaces, "Implementation interface {") != 1 || strings.Contains(interfaces, "Filter struct") {
		t.Errorf("interfaces.go declares the methods %v:\n%s", got, interfaces)
	}
	implSource := read("impl/implementation.go")
	if got := methods(implSource, "func (impl *Teams) "); !slices.Equal(got, []string{"SummarizeTeam"}) || strings.Contains(implSource, "Issues") {
		t.Errorf("the implementation scaffold declares the Teams methods %v", got)
	}
	if got := methods(implSource, "func (impl *Labels) "); len(got) > 0 {
		t.Errorf("the implementation scaffold declares the Labels methods %v", got)
	}
	var scaffolds []string
	if err := filepath.WalkDir(filepath.Join(outDir, "scaffolds"), func(path string, entry os.DirEntry, err error) error {
		if err == nil && !entry.IsDir() && strings.HasSuffix(path, ".go") {
			rel, _ := filepath.Rel(filepath.Join(outDir, "scaffolds"), path)
			scaffolds = append(scaffolds, filepath.ToSlash(rel))
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	slices.Sort(scaffolds)
	if !slices.Contains(scaffolds, "teams/summarize_team.go") || slices.ContainsFunc(scaffolds, func(name string) bool {
		return strings.HasPrefix(name, "issues/") || strings.HasPrefix(name, "members/") || strings.HasPrefix(name, "comments/") || strings.HasPrefix(name, "labels/") || strings.Contains(name, "list_teams") || strings.Contains(name, "create_team") || strings.Contains(name, "get_team")
	}) {
		t.Errorf("the scaffolds are %v, want summarizeTeam's alone", scaffolds)
	}
	routes := read("routes.go")
	for _, want := range []string{
		"func createIssuesUpdateIssueHandler(db orm.DatabaseInterface) gohttp.HandlerFunc {",
		"result, err := tableIssuesUpdateIssue(r.Context(), db, Id, &input, rawInput)",
		"result, err := tableIssuesListIssues(r.Context(), db, TeamId, Q, filters, page)",
		"respondTableError(w, r, err)",
		"Handler: createIssuesGetIssueForGuestHandler(cfg.DB),",
		// A route that requires a caller and no permission, in an API
		// whose Config takes no auth middleware, checks for one itself.
		"Handler: requireTableCaller(createTeamsListTeamsHandler(cfg.DB)),",
		"Handler: createTeamsCreateTeamHandler(cfg.DB),",
		"Handler: createTeamsSummarizeTeamHandler(cfg.Implementations.Teams),",
		"Handler: createLabelsMergeLabelHandler(cfg.DB),",
		"result, err := tableLabelsMergeLabel(r.Context(), db, Id, Into)",
		`return fmt.Errorf("Config.DB is required: it serves the table operations of fixture-tracker-api (D106)")`,
	} {
		if !strings.Contains(routes, want) {
			t.Errorf("routes.go holds no %q", want)
		}
	}
	if strings.Contains(routes, "impl.ListIssues") || strings.Contains(routes, "cfg.Implementations.Issues") {
		t.Error("routes.go calls an implementation of a table operation")
	}
}

// TestWriteAPIGoldenTableOperations generates the Go API module of
// fixture-tracker-api and holds the files the table operations change to
// their golden copies (D106): tables.go, the handlers; the routes, mounted
// on them; the interfaces and the implementation scaffold, which hold
// summarizeTeam alone; deps.go; and go.mod, which requires pgx, whose
// refusals tables.go reads. Regenerate with:
// go test ./internal/generator/apigen -run TestWriteAPIGoldenTableOperations -update
func TestWriteAPIGoldenTableOperations(t *testing.T) {
	api, db := loadFixturePair(t, trackerFixtures)
	output := generatePairAPI(t, trackerFixtures, api, db)
	paths := naming.LocalPaths{
		ScalarGo:        "/repo/third_party/superscalar/go",
		SchemaIR:        "/repo/ir",
		SchemaRuntimeGo: "/repo/runtime/schema/go",
		HTTPRuntimeGo:   "/repo/runtime/http/go",
	}
	if err := apigen.SetReplacePaths(output, paths, "/repo/schemas/dist/api/"+trackerFixtures.api); err != nil {
		t.Fatalf("set replace paths: %v", err)
	}
	outDir := t.TempDir()
	if err := apigen.WriteAPI(output, outDir); err != nil {
		t.Fatalf("write api: %v", err)
	}
	if _, err := apigen.WriteImplementationScaffold(output, filepath.Join(outDir, "impl")); err != nil {
		t.Fatalf("write implementation scaffold: %v", err)
	}
	checkGoldenFiles(t, outDir, filepath.Join("testdata", "golden", trackerFixtures.api), []string{
		"go.mod", "tables.go", "routes.go", "interfaces.go", "deps.go", "impl/implementation.go",
	})
}

// TestTableOperationsAPICompiles generates fixture-tracker-db's Go types
// and ORM and fixture-tracker-api's Go types and API module, with its
// scaffolds and its implementation scaffold, into a temporary tree shaped
// as the dist, wired to the checkout's runtime modules, and builds and vets
// the API module: tables.go fills each view from the ORM's row, and each
// row and update from a body, with the types typegen and ormgen declare.
// The generator package's TestTableOperationsGoServerServesItsTables runs
// the module against Postgres.
func TestTableOperationsAPICompiles(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping compile check in -short mode")
	}
	api, db := loadFixturePair(t, trackerFixtures)
	// A filter may name the member the path's parent holds: the parent
	// holds beside it, not under it.
	filter := tableOperation(t, api, "listIssues").Filter
	filter.Fields = append(filter.Fields, &ir.FilterField{Name: "teamId", Kind: ir.FilterKindUUID, Operators: ir.FilterOperators(ir.FilterKindUUID, false), TypeRef: &ir.TypeRef{Name: "Identity.UUID"}})
	apiDir, output := writeFixtureModulesWith(t, trackerFixtures, api, db, nil)
	if _, err := apigen.WriteScaffolds(output, filepath.Join(apiDir, "scaffolds")); err != nil {
		t.Fatal(err)
	}
	if _, err := apigen.WriteImplementationScaffold(output, filepath.Join(apiDir, "impl")); err != nil {
		t.Fatal(err)
	}
	buildGoModule(t, apiDir)
	filtered, err := os.ReadFile(filepath.Join(apiDir, "tables.go"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"where := &orm.IssueFilter{TeamID: &orm.UUIDFilter{Eq: &TeamId}}",
		"where.AllOf = append(where.AllOf, orm.IssueFilter{TeamID: &orm.UUIDFilter{Eq: filter.Eq, Ne: filter.Ne, In: filter.In, NotIn: filter.NotIn}})",
		"where.AssigneeID = &orm.UUIDFilter{Eq: filter.Eq, Ne: filter.Ne, In: filter.In, NotIn: filter.NotIn, IsNull: filter.IsNull}",
	} {
		if !strings.Contains(string(filtered), want) {
			t.Errorf("tables.go holds no %q", want)
		}
	}

	// An API that only reads its tables, with no filter, search or sort,
	// holds none of what a write and a filter need, and builds too.
	api, db = loadFixturePair(t, trackerFixtures)
	api.OperationSets = slices.DeleteFunc(api.OperationSets, func(set *ir.OperationSet) bool { return set.Name != "Teams" })
	teams := api.OperationSets[0]
	teams.Operations = slices.DeleteFunc(teams.Operations, func(op *ir.FieldDef) bool { return op.Name == "createTeam" })
	apiDir, _ = writeFixtureModulesWith(t, trackerFixtures, api, db, nil)
	buildGoModule(t, apiDir)
	tables, err := os.ReadFile(filepath.Join(apiDir, "tables.go"))
	if err != nil {
		t.Fatal(err)
	}
	for _, absent := range []string{"pgconn", "tableWriteError", "tableDeleteError", "tableMembers", "tableText", "filterparse"} {
		if strings.Contains(string(tables), absent) {
			t.Errorf("tables.go of an API that only reads holds %s", absent)
		}
	}
}

// TestTableOperationsBesideUnservedOnesCompile builds and vets
// fixture-tracker-api with table operations the Go server serves beside
// ones it does not yet (D106): Issue holds a list IssueView shows, so
// every operation of IssueView is the implementation's, with its filter's
// type and its page, in the interface, the scaffolds and the
// implementation scaffold, while the guest's view of the same table and
// the other tables are served from tables.go, Notes's filtered list among
// them. An API none of whose table
// operations is served builds too, with no tables.go and no database in
// its Config.
func TestTableOperationsBesideUnservedOnesCompile(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping compile check in -short mode")
	}
	build := func(t *testing.T, api, db *ir.Schema) string {
		t.Helper()
		apiDir, output := writeFixtureModulesWith(t, trackerFixtures, api, db, nil)
		if _, err := apigen.WriteScaffolds(output, filepath.Join(apiDir, "scaffolds")); err != nil {
			t.Fatal(err)
		}
		if _, err := apigen.WriteImplementationScaffold(output, filepath.Join(apiDir, "impl")); err != nil {
			t.Fatal(err)
		}
		buildGoModule(t, apiDir)
		return apiDir
	}
	read := func(t *testing.T, dir, name string) string {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}

	api, db := loadFixturePair(t, trackerFixtures)
	withUnservedField(api, db)
	apiDir := build(t, api, db)
	interfaces, tables, impl := read(t, apiDir, "interfaces.go"), read(t, apiDir, "tables.go"), read(t, apiDir, "impl/implementation.go")
	for _, want := range []string{
		"ListIssues(ctx context.Context, teamId types.IdentityUUID, q *string, filter IssuesListIssuesFilter, page paging.Request) (paging.Page[types.IssueView], error)",
		"UpdateIssue(ctx context.Context, id types.IdentityUUID, input *types.UpdateIssueInput) (*types.IssueView, error)",
		"type IssuesListIssuesFilter struct {",
	} {
		if !strings.Contains(interfaces, want) {
			t.Errorf("interfaces.go holds no %q", want)
		}
	}
	// Notes's list is served from tables.go and filters (D108), so its
	// filter's type and filterparse stay there. What only Issues's filter
	// needs does not: its type, the ordered and text kinds, and contains.
	for _, want := range []string{
		"func tableIssuesGetIssueForGuest(", "func asIssueGuestView(row *fixturetrackerdb.Issue) types.IssueGuestView", "func tableCommentsCreateComment(", "func tableTeamsListTeams(",
		"func tableNotesListNotes(", "type NotesListNotesFilter struct {",
	} {
		if !strings.Contains(tables, want) {
			t.Errorf("tables.go holds no %q", want)
		}
	}
	for _, absent := range []string{"asIssueView", "tableIssuesListIssues", "IssuesListIssuesFilter", "filterparse.Ordered", "filterparse.Text", "tableContains"} {
		if strings.Contains(tables, absent) {
			t.Errorf("tables.go holds %s, of an operation the implementation serves", absent)
		}
	}
	if !strings.Contains(impl, "func (impl *Issues) ListIssues(") || strings.Contains(impl, "GetIssueForGuest") {
		t.Errorf("the implementation scaffold:\n%s", impl)
	}
	if _, err := os.Stat(filepath.Join(apiDir, "scaffolds", "issues", "update_issue.go")); err != nil {
		t.Errorf("no scaffold of updateIssue: %v", err)
	}

	api, db = loadFixturePair(t, trackerFixtures)
	withEveryViewUnserved(api, db)
	apiDir = build(t, api, db)
	if _, err := os.Stat(filepath.Join(apiDir, "tables.go")); err == nil {
		t.Error("an API that serves no table operation holds tables.go")
	}
	if mod := read(t, apiDir, "go.mod"); strings.Contains(read(t, apiDir, "routes.go"), "cfg.DB") {
		t.Errorf("an API that serves no table operation takes the database:\n%s", mod)
	}
}

// buildGoModule runs go mod tidy, go build and go vet in a generated
// module.
func buildGoModule(t *testing.T, dir string) {
	t.Helper()
	for _, args := range [][]string{{"mod", "tidy"}, {"build", "./..."}, {"vet", "./..."}} {
		cmd := exec.Command("go", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("go %s in the generated API module: %v\n%s", strings.Join(args, " "), err, out)
		}
	}
}

// tableOperation finds an operation of the API by its name.
func tableOperation(t *testing.T, api *ir.Schema, name string) *ir.FieldDef {
	t.Helper()
	for _, set := range api.OperationSets {
		for _, op := range set.Operations {
			if op.Name == name {
				return op
			}
		}
	}
	t.Fatalf("the API has no operation %s", name)
	return nil
}

// withEveryViewUnserved holds the key of every @source view of
// fixture-tracker-api that shows one under a reveal permission, so the Go
// handlers, which mask a revealed member that holds text alone, leave
// every table operation to the implementation (D156).
func withEveryViewUnserved(api, _ *ir.Schema) {
	for _, def := range api.Types {
		if def.Source == nil {
			continue
		}
		for _, field := range def.Fields {
			if field.Name == "id" {
				field.RevealPermission = "tracker.reveal"
			}
		}
	}
}

// withUnservedField holds fixture-tracker-api's IssueView's priority, a
// number, under a reveal permission: the Go handlers mask a revealed
// member that holds text alone, so they leave the view's operations to the
// implementation so far (D156). A @computed field was the example until
// the Go server served one (#1008).
func withUnservedField(api, _ *ir.Schema) {
	for _, field := range api.Types["IssueView"].Fields {
		if field.Name == "priority" {
			field.RevealPermission = "issues.reveal"
		}
	}
}

// TestATableOperationTheGoServerDoesNotServeYetStaysImplemented: a table
// operation the loader filled and the Go handlers cannot serve yet -- a view
// that reveals a member that is no text, or a create that leaves a column to
// a default no Go literal writes -- is no error (D106's last rule): it stays an
// operation the project implements, in the interface, the scaffold and the
// routes, with no handler in tables.go, and UnservedTableOperations names it
// and says why, for the build's warning. The table operations beside it are
// served as before.
func TestATableOperationTheGoServerDoesNotServeYetStaysImplemented(t *testing.T) {
	const (
		revealed = "its result IssueView reveals priority under issues.reveal, and the Go server masks a revealed field that holds text alone so far (D156)"
		owner    = "a create of Issue leaves ownerId to its default, 00000000-0000-4000-8000-000000000000, which the Go server cannot write as a value of Identity.UUID"
	)
	for name, tc := range map[string]struct {
		edit func(api, db *ir.Schema)
		want []apigen.UnservedTableOperation
		// methods are the implementation's, by its interface, and served
		// how many operations tables.go serves.
		methods []string
		served  int
	}{
		"a view that reveals a number": {
			withUnservedField,
			[]apigen.UnservedTableOperation{
				{Operation: "Issues.deleteIssue", Reason: revealed}, {Operation: "Issues.getIssue", Reason: revealed}, {Operation: "Issues.updateIssue", Reason: revealed},
				{Operation: "Issues.listIssues", Reason: revealed}, {Operation: "Issues.createIssue", Reason: revealed},
			},
			[]string{"DeleteIssue", "GetIssue", "UpdateIssue", "ListIssues", "CreateIssue", "SummarizeTeam"}, 26,
		},
		"a default no literal writes": {
			func(_, db *ir.Schema) {
				zero := "00000000-0000-4000-8000-000000000000"
				db.Types["Issue"].Fields = append(db.Types["Issue"].Fields, &ir.FieldDef{Name: "ownerId", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true, Default: &zero})
			},
			[]apigen.UnservedTableOperation{{Operation: "Issues.createIssue", Reason: owner}, {Operation: "Watching.createWatchedIssue", Reason: owner}},
			[]string{"CreateIssue", "CreateWatchedIssue", "SummarizeTeam"}, 29,
		},
		"every operation": {withEveryViewUnserved, nil, nil, 0},
	} {
		t.Run(name, func(t *testing.T) {
			api, db := loadFixturePair(t, trackerFixtures)
			tc.edit(api, db)
			output := generatePairAPI(t, trackerFixtures, api, db)
			unserved, err := apigen.UnservedTableOperations(output)
			if err != nil {
				t.Fatal(err)
			}
			if tc.want != nil && !slices.Equal(unserved, tc.want) {
				t.Errorf("UnservedTableOperations =\n%+v\nwant\n%+v", unserved, tc.want)
			}
			if tc.want == nil && len(unserved) != 31 {
				t.Errorf("UnservedTableOperations lists %d operations, want all 31", len(unserved))
			}
			if got := len(output.ServedTableEndpoints()); got != tc.served || output.HasTableEndpoints() != (tc.served > 0) || output.TakesDatabase() != (tc.served > 0) {
				t.Errorf("the output serves %d table operations (HasTableEndpoints %t), want %d", got, output.HasTableEndpoints(), tc.served)
			}

			view, err := apigen.ImplementedOutput(output)
			if err != nil {
				t.Fatal(err)
			}
			if len(view.TableEndpoints) != tc.served || len(view.Endpoints) != 32-tc.served || (view.Tables != nil) != (tc.served > 0) {
				t.Fatalf("the implemented view has %d table endpoints and %d endpoints, want %d and %d", len(view.TableEndpoints), len(view.Endpoints), tc.served, 32-tc.served)
			}
			for _, ep := range view.Endpoints {
				if (ep.TableOperation() != nil) != ep.TableByHand || ep.ServedTable() != nil {
					t.Errorf("%s: TableByHand %t, ServedTable %v", ep.Name, ep.TableByHand, ep.ServedTable())
				}
			}
			if view.HasTableEndpoints() != (tc.served > 0) {
				t.Errorf("the view's HasTableEndpoints = %t", view.HasTableEndpoints())
			}
			// The output every other writer reads is as it was.
			if len(output.Endpoints) != 32 || output.Tables != nil || slices.ContainsFunc(output.Endpoints, func(ep apigen.EndpointInfo) bool { return ep.TableByHand }) {
				t.Error("ImplementedOutput changed the output it was given")
			}

			outDir := t.TempDir()
			if err := apigen.WriteAPI(output, outDir); err != nil {
				t.Fatalf("write api: %v", err)
			}
			interfaces, err := os.ReadFile(filepath.Join(outDir, "interfaces.go"))
			if err != nil {
				t.Fatal(err)
			}
			routes, err := os.ReadFile(filepath.Join(outDir, "routes.go"))
			if err != nil {
				t.Fatal(err)
			}
			tables, err := os.ReadFile(filepath.Join(outDir, "tables.go"))
			if (err == nil) != (tc.served > 0) {
				t.Fatalf("tables.go: %v, with %d served operations", err, tc.served)
			}
			for _, method := range tc.methods {
				if !strings.Contains(string(interfaces), "\t"+method+"(ctx context.Context") {
					t.Errorf("interfaces.go has no method %s", method)
				}
				if method == "SummarizeTeam" {
					continue
				}
				if !strings.Contains(string(routes), "impl."+method+"(") || !strings.Contains(string(routes), "Handler(impl IssuesImplementation) gohttp.HandlerFunc {") {
					t.Errorf("routes.go does not call the implementation's %s", method)
				}
				if strings.Contains(string(tables), "func tableIssues"+method+"(") || strings.Contains(string(routes), "tableIssues"+method+"(") {
					t.Errorf("tables.go serves %s, which the implementation does", method)
				}
			}
			if tc.methods != nil && strings.Count(string(interfaces), "(ctx context.Context") != len(tc.methods) {
				t.Errorf("interfaces.go declares other methods than %v:\n%s", tc.methods, interfaces)
			}
			if tc.served == 0 && (strings.Contains(string(routes), "cfg.DB") || strings.Contains(string(routes), "requireTableCaller")) {
				t.Error("routes.go of an API that serves no table operation takes the database")
			}
		})
	}
}

// TestATableOperationTheLoaderDidNotFillIsAnError: IR the loader did not
// fill is an error of the Go server's writers that names the operation
// (D106), and of UnservedTableOperations; the output every other writer
// reads is generated all the same.
func TestATableOperationTheLoaderDidNotFillIsAnError(t *testing.T) {
	for name, tc := range map[string]struct {
		edit func(api, db *ir.Schema)
		want string
	}{
		"no kind": {
			func(api, _ *ir.Schema) { tableOperation(t, api, "getIssue").TableOperation.Kind = "" },
			"operation Issues.getIssue: its @tableOperation has no kind, table and database; the loader fills them",
		},
		"the decorator's empty record": {
			func(api, _ *ir.Schema) { tableOperation(t, api, "createTeam").TableOperation = &ir.TableOperation{} },
			"operation Teams.createTeam: its @tableOperation has no kind, table and database; the loader fills them",
		},
		"a kind that is none": {
			func(api, _ *ir.Schema) { tableOperation(t, api, "getIssue").TableOperation.Kind = "replace" },
			"operation Issues.getIssue: its @tableOperation has no kind, table and database",
		},
		"a table the database lacks": {
			func(api, _ *ir.Schema) { tableOperation(t, api, "getIssue").TableOperation.Type = "Ticket" },
			"operation Issues.getIssue: its @tableOperation names Ticket, which is no table or keyed projection of fixture-tracker-db with a repository",
		},
		"a read with no key": {
			func(api, _ *ir.Schema) { tableOperation(t, api, "getIssue").TableOperation.Key = "" },
			"operation Issues.getIssue: path parameter id names neither the key of Issue nor the key of one of its relations",
		},
		"a parent that is no relation": {
			func(api, _ *ir.Schema) {
				tableOperation(t, api, "listIssues").TableOperation.Parents = []ir.TableOperationParent{{Param: "teamId", Relation: "squad"}}
			},
			"operation Issues.listIssues: its @tableOperation holds the row to squad by {teamId}, which is no key of a relation of Issue",
		},
		"a path parameter the record leaves out": {
			func(api, _ *ir.Schema) { tableOperation(t, api, "createIssue").TableOperation.Parents = nil },
			"operation Issues.createIssue: path parameter teamId names neither the key of Issue nor the key of one of its relations",
		},
		"a list that does not page": {
			func(api, _ *ir.Schema) { tableOperation(t, api, "listTeams").Page = nil },
			"operation Teams.listTeams: a generated list is a @paginated GET",
		},
		"a result with a field no column holds": {
			func(api, _ *ir.Schema) {
				api.Types["TeamView"].Fields = append(api.Types["TeamView"].Fields, &ir.FieldDef{Name: "size", TypeRef: ir.TypeRef{Name: "number"}, Required: true})
			},
			"its result TeamView holds size, which no column of Team holds",
		},
		"a body that requires a member of an update": {
			func(api, _ *ir.Schema) { api.Types["UpdateIssueInput"].Fields[0].Required = true },
			"operation Issues.updateIssue: its body UpdateIssueInput requires title; an update's members are all optional",
		},
		"a body that sets an audit field": {
			func(api, _ *ir.Schema) {
				api.Types["CreateIssueInput"].Fields = append(api.Types["CreateIssueInput"].Fields, &ir.FieldDef{Name: "createdBy", TypeRef: ir.TypeRef{Name: "Identity.UUID"}})
			},
			"operation Issues.createIssue: its body CreateIssueInput sets createdBy, which is no column of Issue a caller may set",
		},
		"a start state on a non-create": {
			func(api, _ *ir.Schema) {
				tableOperation(t, api, "updateIssue").TableOperation.Starts = []string{"status"}
			},
			"operation Issues.updateIssue: its @tableOperation names start states on a update; the loader fills them on a create alone (D109)",
		},
		"a start state that is no Workflow field": {
			func(api, _ *ir.Schema) {
				api.Types["CreateIssueInput"].Fields = append(api.Types["CreateIssueInput"].Fields, &ir.FieldDef{Name: "status", TypeRef: ir.TypeRef{Name: "string"}})
				tableOperation(t, api, "createIssue").TableOperation.Starts = []string{"status"}
			},
			"operation Issues.createIssue: its @tableOperation names status in starts, which is no Workflow field of Issue (D109)",
		},
		"a start state the body does not hold": {
			func(api, _ *ir.Schema) {
				tableOperation(t, api, "createIssue").TableOperation.Starts = []string{"status"}
			},
			"operation Issues.createIssue: its @tableOperation starts status, which its body CreateIssueInput does not hold (D109)",
		},
	} {
		t.Run(name, func(t *testing.T) {
			api, db := loadFixturePair(t, trackerFixtures)
			tc.edit(api, db)
			output := generatePairAPI(t, trackerFixtures, api, db)
			_, err := apigen.ImplementedOutput(output)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("ImplementedOutput = %v, want %q", err, tc.want)
			}
			if err := apigen.WriteAPI(output, t.TempDir()); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("WriteAPI = %v, want %q", err, tc.want)
			}
			if _, err := apigen.UnservedTableOperations(output); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("UnservedTableOperations = %v, want %q", err, tc.want)
			}
		})
	}

	// Without the database's schema the Go server cannot model its rows.
	api, _ := loadFixturePair(t, trackerFixtures)
	output, err := apigen.Generate(api, apigen.Options{
		Provider:    sessionauth.Provider{},
		SchemaName:  trackerFixtures.api,
		ModulePath:  "example.com/schemas/api/" + trackerFixtures.api,
		TypesModule: "example.com/schemas/types/go/" + trackerFixtures.api,
	})
	if err != nil {
		t.Fatal(err)
	}
	const want = "its @tableOperation reads and writes a table of fixture-tracker-db, whose schema the generator was not given (Options.Dependencies)"
	if _, err := apigen.ImplementedOutput(output); err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("ImplementedOutput without the database = %v, want %q", err, want)
	}
}

// TestTableOperationsOverATableOfBehaviorsCompile serves fixture-workflow-db's
// Order, whose status is a Workflow, through table operations added to
// fixture-workflow-api beside its behavior operations, as the loader fills
// them, and builds and vets the API module (D106, D103): a create fills
// the ORM's OrderCreate, which leaves the status to the core; every
// operation runs as the caller the core checks; and a refusal of the
// core's is answered as a behavior operation's is.
func TestTableOperationsOverATableOfBehaviorsCompile(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping compile check in -short mode")
	}
	withTables := func(t *testing.T) (*ir.Schema, *ir.Schema) {
		t.Helper()
		api, db := loadBehaviorFixtures(t)
		source := &ir.SourceRef{Target: behaviorDB + ".Order"}
		uuid, text, at := ir.TypeRef{Name: "Identity.UUID"}, ir.TypeRef{Name: "string"}, ir.TypeRef{Name: "Temporal.DateTime"}
		// The views hold a scalar the API did not import until now.
		api.Scalars[at.Name] = db.Scalars[at.Name]
		api.Types["OrderRow"] = &ir.TypeDef{Name: "OrderRow", Role: ir.RoleAPIView, Source: source, Fields: []*ir.FieldDef{
			{Name: "id", TypeRef: uuid, Required: true}, {Name: "title", TypeRef: text, Required: true}, {Name: "placedAt", TypeRef: at},
		}}
		api.Types["CreateOrderInput"] = &ir.TypeDef{Name: "CreateOrderInput", Role: ir.RoleAPIView, Source: source, Fields: []*ir.FieldDef{
			{Name: "title", TypeRef: text, Required: true}, {Name: "placedAt", TypeRef: at},
		}}
		api.Types["UpdateOrderInput"] = &ir.TypeDef{Name: "UpdateOrderInput", Role: ir.RoleAPIView, Source: source, Fields: []*ir.FieldDef{
			{Name: "title", TypeRef: text}, {Name: "placedAt", TypeRef: at},
		}}
		id := &ir.ArgumentDef{Name: "id", TypeRef: uuid, Required: true}
		body := func(name string) *ir.ArgumentDef {
			return &ir.ArgumentDef{Name: "input", TypeRef: ir.TypeRef{Name: name}, Required: true}
		}
		row := ir.TypeRef{Name: "OrderRow"}
		api.OperationSets = append(api.OperationSets, &ir.OperationSet{Name: "OrderRows", Operations: []*ir.FieldDef{
			{Name: "listOrderRows", TypeRef: ir.TypeRef{Name: "OrderRow", IsArray: true}, Required: true, Auth: true, HTTPMethod: "GET", RestPath: "order-rows", Page: &ir.OperationPage{DefaultLimit: 20, MaxLimit: 100}, TableOperation: &ir.TableOperation{}},
			{Name: "getOrderRow", TypeRef: row, Required: true, Auth: true, HTTPMethod: "GET", RestPath: "order-rows/{id}", Arguments: []*ir.ArgumentDef{id}, TableOperation: &ir.TableOperation{}},
			{Name: "createOrderRow", TypeRef: row, Required: true, Auth: true, HTTPMethod: "POST", RestPath: "order-rows", Arguments: []*ir.ArgumentDef{body("CreateOrderInput")}, TableOperation: &ir.TableOperation{}},
			{Name: "updateOrderRow", TypeRef: row, Required: true, Auth: true, HTTPMethod: "PATCH", RestPath: "order-rows/{id}", Arguments: []*ir.ArgumentDef{id, body("UpdateOrderInput")}, TableOperation: &ir.TableOperation{}},
			{Name: "deleteOrderRow", TypeRef: row, Required: true, Auth: true, HTTPMethod: "DELETE", RestPath: "order-rows/{id}", Arguments: []*ir.ArgumentDef{id}, TableOperation: &ir.TableOperation{}},
		}})
		if result := verify.CheckTableOperations(api, verify.Input{Database: db}); len(result.Errors) > 0 {
			t.Fatalf("the loader refuses the table operations: %v", result.Errors)
		}
		return api, db
	}

	api, db := withTables(t)
	apiDir := writeBehaviorModules(t, api, db)
	buildGoModule(t, apiDir)
	tables, err := os.ReadFile(filepath.Join(apiDir, "tables.go"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"row := &orm.OrderCreate{}",
		"ctx = orm.WithBehaviorCaller(callerContext(ctx), behaviorCaller(ctx))",
		"if _, refused := rules.AsRefusal(err); refused {",
		"respondBehaviorError(w, r, err)",
	} {
		if !strings.Contains(string(tables), want) {
			t.Errorf("tables.go holds no %q", want)
		}
	}
	// behaviors.go declares the behaviors' caller once.
	if strings.Contains(string(tables), "func behaviorCaller(") {
		t.Error("tables.go declares behaviorCaller beside behaviors.go")
	}

	// Without a behavior operation, tables.go holds the caller and the
	// refusal's answer itself.
	api, db = withTables(t)
	api.OperationSets = slices.DeleteFunc(api.OperationSets, func(set *ir.OperationSet) bool { return set.IsBehaviorOperations() })
	apiDir = writeBehaviorModules(t, api, db)
	buildGoModule(t, apiDir)
	if tables, err = os.ReadFile(filepath.Join(apiDir, "tables.go")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(apiDir, "behaviors.go")); err == nil {
		t.Error("an API without a behavior operation holds behaviors.go")
	}
	for _, want := range []string{"func behaviorCaller(ctx context.Context) rules.Caller {", "if refusal, ok := rules.AsRefusal(err); ok && refusal.Status >= 400"} {
		if !strings.Contains(string(tables), want) {
			t.Errorf("tables.go holds no %q", want)
		}
	}
}

// TestTableOperationsStartState serves fixture-workflow-view-api's placeOrder,
// a create whose body names the Workflow state its row starts in (D109): the
// Go server serves it from tables.go with no unserved warning, runs
// repo.Status().Transition inside the create's transaction when the body sets
// a state other than the initial one, re-reads via repo.GetOne when moved, and
// builds and vets cleanly.
func TestTableOperationsStartState(t *testing.T) {
	viewFixtures := behaviorFixtures{"fixture-workflow-view-api", behaviorDB}
	api, db := loadFixturePair(t, viewFixtures)
	output := generatePairAPI(t, viewFixtures, api, db)

	unserved, err := apigen.UnservedTableOperations(output)
	if err != nil {
		t.Fatal(err)
	}
	if len(unserved) != 0 {
		t.Fatalf("UnservedTableOperations = %+v, want none", unserved)
	}
	view, err := apigen.ImplementedOutput(output)
	if err != nil {
		t.Fatal(err)
	}
	if len(view.TableEndpoints) != 2 || view.TableEndpoints[0].Name != "listOrders" || view.TableEndpoints[1].Name != "placeOrder" {
		t.Fatalf("TableEndpoints = %+v, want listOrders and placeOrder", view.TableEndpoints)
	}
	if len(view.Endpoints) != 1 || view.Endpoints[0].Name != "getOrderView" {
		t.Fatalf("Endpoints = %+v, want getOrderView alone", view.Endpoints)
	}

	outDir := t.TempDir()
	if err := apigen.WriteAPI(output, outDir); err != nil {
		t.Fatalf("write api: %v", err)
	}
	tables, err := os.ReadFile(filepath.Join(outDir, "tables.go"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"func tableOrderViewsPlaceOrder(",
		"members, err := tableMembersOf(raw)",
		"row := &orm.OrderCreate{}",
		"created, err := repo.CreateOne(ctx, row)",
		"moved := false",
		`if members.set("status") && input.Status != string(created.Status) {`,
		"if _, err := repo.Status().Transition(ctx, *created.Id, orm.OrderStatusTransitionParams{To: orm.OrderStatusState(input.Status)}); err != nil {",
		"if moved {",
		"if created, err = repo.GetOne(ctx, *created.Id, nil); err != nil {",
		"view := asOrderView(created)",
	} {
		if !strings.Contains(string(tables), want) {
			t.Errorf("tables.go holds no %q\n%s", want, tables)
		}
	}
	if strings.Contains(string(tables), "row.Status =") {
		t.Errorf("tables.go copies owned start-state field status onto row:\n%s", tables)
	}

	if testing.Short() {
		return
	}
	apiDir, _ := writeFixtureModulesWith(t, viewFixtures, api, db, nil)
	buildGoModule(t, apiDir)
}

// TestTableOperationKindsCompleteness walks every kind in
// ir.TableOperationKinds and verifies apigen handles every one: either
// serving it in tables.go or explicitly leaving it to the implementation
// by name in UnservedTableOperations. Adding a new TableOperationKind
// without wiring it into apigen fails this test.
func TestTableOperationKindsCompleteness(t *testing.T) {
	api, db := loadFixturePair(t, trackerFixtures)
	// Add a PUT upsert (#679) and a restore (#1360) on Teams, the kinds the
	// fixture has none of.
	for _, set := range api.OperationSets {
		if set.Name == "Teams" {
			set.Operations = append(set.Operations, &ir.FieldDef{
				Name:       "putTeam",
				HTTPMethod: "PUT",
				RestPath:   "teams/{id}",
				Auth:       true,
				Required:   true,
				Arguments: []*ir.ArgumentDef{
					{Name: "id", Required: true, TypeRef: ir.TypeRef{Name: "Identity.UUID"}},
					{Name: "input", Required: true, TypeRef: ir.TypeRef{Name: "CreateTeamInput"}},
				},
				TypeRef: ir.TypeRef{Name: "TeamView"},
				TableOperation: &ir.TableOperation{
					Kind:     ir.TableOperationUpsert,
					Database: "fixture-tracker-db",
					Type:     "Team",
					Key:      "id",
					Input:    "CreateTeamInput",
				},
			}, &ir.FieldDef{
				Name:           "restoreTeam",
				HTTPMethod:     "POST",
				RestPath:       "teams/{id}/restore",
				Auth:           true,
				Required:       true,
				Arguments:      []*ir.ArgumentDef{{Name: "id", Required: true, TypeRef: ir.TypeRef{Name: "Identity.UUID"}}},
				TypeRef:        ir.TypeRef{Name: "TeamView"},
				TableOperation: &ir.TableOperation{Kind: ir.TableOperationRestore, Database: "fixture-tracker-db", Type: "Team", Key: "id"},
			})
		}
	}
	output := generatePairAPI(t, trackerFixtures, api, db)
	view, err := apigen.ImplementedOutput(output)
	if err != nil {
		t.Fatalf("ImplementedOutput: %v", err)
	}
	unservedOps, err := apigen.UnservedTableOperations(output)
	if err != nil {
		t.Fatalf("UnservedTableOperations: %v", err)
	}

	served := map[string]bool{}
	for _, h := range view.Tables.Handlers {
		served[h.Kind] = true
	}
	unservedReasons := map[string]string{}
	for _, u := range unservedOps {
		unservedReasons[u.Operation] = u.Reason
	}
	unservedKinds := map[string]string{}
	for _, ep := range view.Endpoints {
		if ep.TableByHand && ep.TableOperation() != nil {
			for op, reason := range unservedReasons {
				if strings.HasSuffix(op, "."+ep.Name) {
					unservedKinds[ep.TableOperation().Kind] = reason
				}
			}
		}
	}

	// Kinds apigen intentionally leaves to the implementation by name, with
	// a substring its unserved reason names.
	// None today: a merge (D147) is served over MergeInto.
	expectedUnserved := map[string]string{}

	for _, kind := range ir.TableOperationKinds {
		isServed := served[kind]
		wantReason, isExpectedUnserved := expectedUnserved[kind]
		switch {
		case isServed && isExpectedUnserved:
			t.Errorf("apigen: kind %q is served in tables.go and also listed in expectedUnserved", kind)
		case isServed:
			// Served by tables.go.
		case isExpectedUnserved:
			reason, ok := unservedKinds[kind]
			if !ok {
				t.Errorf("apigen: kind %q is expected unserved, but UnservedTableOperations did not report an operation of that kind: %+v", kind, unservedOps)
			} else if !strings.Contains(reason, wantReason) {
				t.Errorf("apigen: kind %q unserved reason = %q, want substring %q", kind, reason, wantReason)
			}
		default:
			t.Errorf("apigen: table operation kind %q (from ir.TableOperationKinds) is neither served nor explicitly left to the implementation", kind)
		}
	}
}

// TestANewRowNeedsTheMembersWithNoDefault: a create and an upsert refuse a
// body that holds no value for a member whose column needs one and has no
// default (#1260). One the body declares is written before the table's, in the
// column's type, and one that Go has no literal of is none. A column that is
// filled without the body is left to its default. TestNullsEndToEnd in the
// generator package asks a server.
func TestANewRowNeedsTheMembersWithNoDefault(t *testing.T) {
	api, db := loadFixturePair(t, trackerFixtures)
	none, now := "none", "now"
	filled := func(inBody bool) []*ir.FieldDef {
		return []*ir.FieldDef{
			{Name: "motto", TypeRef: ir.TypeRef{Name: "string"}, Required: !inBody, Default: map[bool]*string{false: &none}[inBody]},
			{Name: "foundedAt", TypeRef: ir.TypeRef{Name: "Temporal.DateTime"}, Required: !inBody, Default: map[bool]*string{false: &now}[inBody]},
		}
	}
	db.Types["Team"].Fields = append(append(db.Types["Team"].Fields, filled(false)...), &ir.FieldDef{Name: "deletedAt", TypeRef: ir.TypeRef{Name: "Temporal.DateTime"}})
	// declared are columns with a default, the table's or the body's own.
	declared := []struct {
		field         ir.FieldDef
		table, member string
		literal       string
	}{
		{ir.FieldDef{Name: "slogan", TypeRef: ir.TypeRef{Name: "string"}}, "", "fb", `"fb"`},
		{ir.FieldDef{Name: "shade", TypeRef: ir.TypeRef{Name: "string"}}, "light", "dark", `"dark"`},
		{ir.FieldDef{Name: "rank", TypeRef: ir.TypeRef{Name: "Generic.Int64"}}, "", "3", "3"},
		{ir.FieldDef{Name: "hue", TypeRef: ir.TypeRef{Name: "Generic.Int64"}}, "7", "", "7"},
		{ir.FieldDef{Name: "words", TypeRef: ir.TypeRef{Name: "string", IsArray: true}}, "", "[]", "[]string{}"},
		{ir.FieldDef{Name: "kinds", TypeRef: ir.TypeRef{Name: "string", IsArray: true}}, "[]", "", "[]string{}"},
		{ir.FieldDef{Name: "since", TypeRef: ir.TypeRef{Name: "Temporal.DateTime"}}, "", "2026-01-02T03:04:05Z", ""},
	}
	for _, of := range declared {
		column := of.field
		if column.Required = true; of.table != "" {
			column.Default = &of.table
		}
		db.Types["Team"].Fields = append(db.Types["Team"].Fields, &column)
	}
	for _, schema := range []*ir.Schema{api, db} {
		if schema.Scalars["Generic.Int64"] == nil {
			schema.Scalars["Generic.Int64"] = &ir.ScalarDef{Name: "Generic.Int64", LanguagePrimitive: "number", TypeMappings: map[string]string{"go": "int64", "sql": "BIGINT"}}
		}
	}
	input := api.Types["CreateTeamInput"]
	for _, field := range input.Fields {
		field.Required = false
	}
	input.Fields = append(input.Fields, filled(true)...)
	for _, of := range declared {
		member := of.field
		if of.member != "" {
			member.Default = &of.member
		}
		input.Fields = append(input.Fields, &member)
	}
	for _, set := range api.OperationSets {
		if set.Name == "Teams" {
			set.Operations = append(set.Operations, &ir.FieldDef{
				Name: "putTeam", HTTPMethod: "PUT", RestPath: "teams/{id}", Auth: true, Required: true,
				Arguments: []*ir.ArgumentDef{
					{Name: "id", Required: true, TypeRef: ir.TypeRef{Name: "Identity.UUID"}},
					{Name: "input", Required: true, TypeRef: ir.TypeRef{Name: "CreateTeamInput"}},
				},
				TypeRef:        ir.TypeRef{Name: "TeamView"},
				TableOperation: &ir.TableOperation{Kind: ir.TableOperationUpsert, Database: "fixture-tracker-db", Type: "Team", Key: "id", Input: "CreateTeamInput"},
			})
		}
	}
	dir := t.TempDir()
	if err := apigen.WriteAPI(generatePairAPI(t, trackerFixtures, api, db), dir); err != nil {
		t.Fatal(err)
	}
	tables, err := os.ReadFile(filepath.Join(dir, "tables.go"))
	if err != nil {
		t.Fatal(err)
	}
	refuse := func(lacks string, names ...string) string {
		return "\tfor _, name := range []string{" + strings.Join(names, ", ") + "} {\n\t\tif " + lacks + " {\n\t\t\trefusal.AddFieldError(name, \"required\", \"required field\")\n\t\t}\n\t}\n"
	}
	unset := "\trefusal := types.NewValidationErrors()\n" + refuse("!members.set(name)", `"key"`, `"name"`, `"since"`)
	const refused = "\tif refusal.HasErrors() {\n\t\treturn nil, &tableRefusal{errors: refusal}\n\t}\n"
	for _, of := range []struct{ operation, want string }{
		{"tableTeamsCreateTeam", unset + refused},
		{"tableTeamsPutTeam", unset + refuse("members.null(name)", `"motto"`, `"foundedAt"`, `"hue"`, `"kinds"`) + refused},
	} {
		_, body, _ := strings.Cut(string(tables), "func "+of.operation+"(")
		body, _, _ = strings.Cut(body, "\nfunc ")
		if !strings.Contains(body, of.want) {
			t.Errorf("%s in tables.go holds no\n%s\n%s", of.operation, of.want, body)
		}
		for _, column := range declared {
			assigned := "row." + codegen.ToPascalCase(column.field.Name) + " = "
			if want := assigned + column.literal + "\n"; column.literal != "" && !strings.Contains(body, want) {
				t.Errorf("%s in tables.go holds no %s\n%s", of.operation, want, body)
			}
		}
	}
	if testing.Short() {
		return
	}
	apiDir, _ := writeFixtureModulesWith(t, trackerFixtures, api, db, nil)
	buildGoModule(t, apiDir)
}

// TestTableOperationsFenceConflictAnswers409 verifies that tables.go carries
// each @fenced counter's trigger constraint name on tableRows and maps
// Postgres 23514 (and SQLite's mapped *pgconn.PgError) for that constraint to
// HTTP 409 conflict while leaving non-fence CHECK violations untouched (D119).
func TestTableOperationsFenceConflictAnswers409(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping compile check in -short mode")
	}
	api, db := loadFixturePair(t, trackerFixtures)
	zero := "0"
	team := db.Types["Team"]
	team.Fields = append(team.Fields, &ir.FieldDef{
		Name:     "revision",
		TypeRef:  ir.TypeRef{Name: "Generic.Int64"},
		Required: true,
		Default:  &zero,
	})
	team.Fences = []*ir.Fence{{Field: "revision", Covers: []string{"name"}}}
	if _, ok := db.Scalars["Generic.Int64"]; !ok {
		db.Scalars["Generic.Int64"] = &ir.ScalarDef{
			Name:              "Generic.Int64",
			LanguagePrimitive: "number",
			TypeMappings:      map[string]string{"go": "int64", "sql": "BIGINT"},
		}
	}

	apiDir, _ := writeFixtureModulesWith(t, trackerFixtures, api, db, nil)
	tables, err := os.ReadFile(filepath.Join(apiDir, "tables.go"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(tables), `"team_revision_fence": "revision"`) {
		t.Fatalf("tables.go missing team_revision_fence mapping:\n%s", string(tables))
	}

	fenceTest := `package fixturetrackerapi

import (
	"errors"
	"net/http"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

func TestFenceConflictMapsTo409(t *testing.T) {
	fenceErr := &pgconn.PgError{
		Code:           "23514",
		ConstraintName: "team_revision_fence",
		Message:        "team.revision is fenced: expected 1",
	}
	for name, mapped := range map[string]error{
		"write":  tableWriteError(fenceErr, rowsOfTeam),
		"delete": tableDeleteError(fenceErr, rowsOfTeam),
	} {
		var appErr *AppError
		if !errors.As(mapped, &appErr) {
			t.Fatalf("%s: mapped = %T (%v), want *AppError", name, mapped, mapped)
		}
		if appErr.HTTPStatus() != http.StatusConflict || appErr.ErrorCode != "conflict" {
			t.Fatalf("%s: status=%d code=%q, want 409 conflict", name, appErr.HTTPStatus(), appErr.ErrorCode)
		}
		if want := "Team revision conflicts with a concurrent write"; appErr.Message != want {
			t.Fatalf("%s: message=%q, want %q", name, appErr.Message, want)
		}
	}

	// Non-fence CHECK constraint stays unmapped (not turned into 409).
	otherCheck := &pgconn.PgError{
		Code:           "23514",
		ConstraintName: "team_other_check",
		Message:        "check constraint violated",
	}
	if got := tableWriteError(otherCheck, rowsOfTeam); got != otherCheck {
		t.Fatalf("non-fence CHECK mapped to %v, want original error", got)
	}
}
`
	if err := os.WriteFile(filepath.Join(apiDir, "fence_409_test.go"), []byte(fenceTest), 0o644); err != nil {
		t.Fatal(err)
	}
	buildGoModule(t, apiDir)
	cmd := exec.Command("go", "test", "-count=1", "-v", "-run", "^TestFenceConflictMapsTo409$", ".")
	cmd.Dir = apiDir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go test in generated API module failed: %v\n%s", err, out)
	}
}

// TestTheRowsOfATableNameItsForeignKeysInEachForm: a route tells a refusal of
// its own foreign key from one of a row that names it by the constraint's name.
// SQLite keeps a long one, which Postgres cuts.
func TestTheRowsOfATableNameItsForeignKeysInEachForm(t *testing.T) {
	api, db := loadFixturePair(t, trackerFixtures)
	long := strings.Repeat("comment_", 7) + "log"
	db.Types["Comment"].SQLName = long
	view, err := apigen.ImplementedOutput(generatePairAPI(t, trackerFixtures, api, db))
	if err != nil {
		t.Fatal(err)
	}
	keys := map[string][]string{}
	for _, rows := range view.Tables.Rows {
		for _, column := range rows.Columns {
			keys[rows.Type+"."+column.Column] = column.Keys
		}
	}
	whole := "fk_" + long + "_issue_id"
	for column, want := range map[string][]string{
		"Comment.issue_id": {whole[:63], whole},
		"Issue.team_id":    {"fk_issue_team_id"},
		"Issue.title":      nil,
	} {
		if got := keys[column]; !slices.Equal(got, want) {
			t.Errorf("the foreign key of %s goes by %q, want %q", column, got, want)
		}
	}
}

// TestCheckViolationAnswersItsSentence holds what a generated API answers
// when the database refuses a row that breaks a @check: the validator's own
// errors, under the members a body sets the fields by, for a table operation
// and for an operation the implementation writes alike, and 409 for a table's
// delete, which has no body. An API whose database has no check holds none
// of it.
func TestCheckViolationAnswersItsSentence(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping compile check in -short mode")
	}
	api, db := loadFixturePair(t, trackerFixtures)
	plainDir, _ := writeFixtureModulesWith(t, trackerFixtures, api, db, nil)
	for _, name := range []string{"errors.go", "tables.go"} {
		plain, err := os.ReadFile(filepath.Join(plainDir, name))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(plain), "CheckViolation") {
			t.Fatalf("%s of an API whose database has no check asks for one:\n%s", name, plain)
		}
	}

	api, db = loadFixturePair(t, trackerFixtures)
	check, err := ir.CheckDefOf(map[string]any{
		"name":    "titled_for_team",
		"message": "An issue \"in progress\" has a title and a team",
		"require": map[string]any{
			"title": map[string]any{"isNull": false},
			"team":  map[string]any{"isNull": false},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	check.Kinds = map[string]ir.CheckKind{"title": ir.CheckText, "team": ir.CheckID}
	db.Types["Issue"].Checks = []*ir.CheckDef{check}
	apiDir, _ := writeFixtureModulesWith(t, trackerFixtures, api, db, nil)

	checkTest := `package fixturetrackerapi

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

func TestCheckRefusal(t *testing.T) {
	refused := &pgconn.PgError{Code: "23514", ConstraintName: "ck_issue_titled_for_team"}
	const sentence = "An issue \"in progress\" has a title and a team"
	failure := []map[string]string{{"validator": "titled_for_team", "message": sentence}}
	under := map[string][]map[string]string{"teamId": failure, "title": failure}
	for _, tc := range []struct {
		name   string
		err    error
		status int
		detail string
		errors any
	}{
		{"a table operation's write", tableWriteError(refused, rowsOfIssue), http.StatusBadRequest, "", under},
		{"an operation written by hand", fmt.Errorf("move the issue: %w", refused), http.StatusBadRequest, "", under},
		{"a failure that nobody expected", InternalError(fmt.Errorf("move the issue: %w", refused)), http.StatusBadRequest, "", under},
		{"a failure with a code of its own", InternalError(refused).WithCode("IS-001"), http.StatusInternalServerError, "", nil},
		{"an answer inside such a failure", InternalError(ForbiddenError(refused)), http.StatusInternalServerError, "", nil},
		{"a table's delete", tableDeleteError(refused, rowsOfIssue), http.StatusConflict, sentence, nil},
		{"an error with an answer of its own", ForbiddenError(refused), http.StatusForbidden, "", nil},
		{"another constraint", &pgconn.PgError{Code: "23514", ConstraintName: "ck_issue_other"}, http.StatusInternalServerError, "", nil},
	} {
		w := httptest.NewRecorder()
		RespondAppError(w, nil, tc.err)
		var body struct {
			Detail string
			Errors map[string][]map[string]string
		}
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatalf("%s: %v in %s", tc.name, err, w.Body)
		}
		want := "null"
		if tc.errors != nil {
			raw, err := json.Marshal(tc.errors)
			if err != nil {
				t.Fatal(err)
			}
			want = string(raw)
		}
		got, err := json.Marshal(body.Errors)
		if err != nil {
			t.Fatal(err)
		}
		if w.Code != tc.status || string(got) != want || tc.detail != "" && body.Detail != tc.detail {
			t.Errorf("%s: %d %s, want %d with the errors %s", tc.name, w.Code, w.Body, tc.status, want)
		}
	}
}
`
	if err := os.WriteFile(filepath.Join(apiDir, "check_test.go"), []byte(checkTest), 0o644); err != nil {
		t.Fatal(err)
	}
	buildGoModule(t, apiDir)
	cmd := exec.Command("go", "test", "-count=1", "-run", "^TestCheckRefusal$", ".")
	cmd.Dir = apiDir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go test in the generated API module: %v\n%s", err, out)
	}
}

// TestTableOperationsStateMachinePreWriteAnd409 verifies that tables.go emits
// pre-write @stateMachine transition checks for both required and nullable
// guarded fields on @tableOperation updates, returning 409 naming both states
// before repo.UpdateOne, and maps Postgres 23514 _transition_guard refusals to
// HTTP 409 conflict (D118, #686).
func TestTableOperationsStateMachinePreWriteAnd409(t *testing.T) {
	api, db := loadFixturePair(t, trackerFixtures)
	issue := db.Types["Issue"]
	// Make status required with a state machine, and add a nullable guarded review field.
	var statusEnum string
	for _, f := range issue.Fields {
		if f != nil && f.Name == "status" {
			statusEnum = f.TypeRef.Name
			break
		}
	}
	if statusEnum == "" || db.Enums[statusEnum] == nil || len(db.Enums[statusEnum].Values) < 2 {
		t.Fatalf("fixture Issue.status enum %q missing or too small", statusEnum)
	}
	vals := db.Enums[statusEnum].Values
	s0, s1 := vals[0].Serialized(), vals[1].Serialized()
	// Add a nullable enum field `review` on Issue and UpdateIssueInput to test
	// both required (status) and nullable (review) pre-write transition checks.
	issue.Fields = append(issue.Fields, &ir.FieldDef{
		Name:    "review",
		TypeRef: ir.TypeRef{Name: statusEnum},
	})
	if updateInput := api.Inputs["UpdateIssueInput"]; updateInput != nil {
		updateInput.Fields = append(updateInput.Fields, &ir.FieldDef{
			Name:    "review",
			TypeRef: ir.TypeRef{Name: statusEnum},
		})
	} else if updateType := api.Types["UpdateIssueInput"]; updateType != nil {
		updateType.Fields = append(updateType.Fields, &ir.FieldDef{
			Name:    "review",
			TypeRef: ir.TypeRef{Name: statusEnum},
		})
	}
	issue.StateMachines = []*ir.StateMachine{
		{
			Field:       "status",
			Terminal:    []string{s1},
			Transitions: []*ir.StateTransition{{From: s0, To: []string{s1}}},
		},
		{
			Field:       "review",
			FromNull:    []string{s0},
			Terminal:    []string{s1},
			Transitions: []*ir.StateTransition{{From: s0, To: []string{s1}, ToNull: true}},
		},
	}

	output := generatePairAPI(t, trackerFixtures, api, db)
	outDir := t.TempDir()
	if err := apigen.WriteAPI(output, outDir); err != nil {
		t.Fatalf("WriteAPI: %v", err)
	}
	tablesBytes, err := os.ReadFile(filepath.Join(outDir, "tables.go"))
	if err != nil {
		t.Fatal(err)
	}
	tables := string(tablesBytes)
	for _, want := range []string{
		`strings.HasSuffix(refused.ConstraintName, "_transition_guard")`,
		`return ConflictError(refused.Message, err).WithCode("conflict")`,
		`IssueCanTransitionStatus(row.Status, *update.Status)`,
		`"Issue.status cannot move from "+string(row.Status)+" to "+string(*update.Status)`,
		`IssueCanTransitionReview(row.Review, nil)`,
		`"Issue.review cannot move from "+tableStateName(row.Review)+" to null"`,
		`IssueCanTransitionReview(row.Review, update.Review)`,
		`"Issue.review cannot move from "+tableStateName(row.Review)+" to "+tableStateName(update.Review)`,
		`func tableStateName[T ~string](value *T) string`,
	} {
		if !strings.Contains(tables, want) {
			t.Errorf("tables.go missing %q", want)
		}
	}

	if testing.Short() {
		return
	}
	apiDir, _ := writeFixtureModulesWith(t, trackerFixtures, api, db, nil)
	stateGuardTest := `package fixturetrackerapi

import (
	"errors"
	"net/http"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

func TestStateGuardConflictMapsTo409(t *testing.T) {
	guardErr := &pgconn.PgError{
		Code:           "23514",
		ConstraintName: "issue_status_transition_guard",
		Message:        "issue.status is terminal at done: it cannot move to open",
	}
	mapped := tableWriteError(guardErr, rowsOfIssue)
	var appErr *AppError
	if !errors.As(mapped, &appErr) {
		t.Fatalf("mapped = %T (%v), want *AppError", mapped, mapped)
	}
	if appErr.HTTPStatus() != http.StatusConflict || appErr.ErrorCode != "conflict" {
		t.Fatalf("status=%d code=%q, want 409 conflict", appErr.HTTPStatus(), appErr.ErrorCode)
	}
	if appErr.Message != guardErr.Message {
		t.Fatalf("message=%q, want %q", appErr.Message, guardErr.Message)
	}

	// Column CHECK constraint stays unmapped.
	colCheck := &pgconn.PgError{
		Code:           "23514",
		ConstraintName: "ck_issue_status_values",
		Message:        "new row violates check constraint",
	}
	if got := tableWriteError(colCheck, rowsOfIssue); got != colCheck {
		t.Fatalf("column CHECK mapped to %v, want original error", got)
	}
}
`
	if err := os.WriteFile(filepath.Join(apiDir, "state_guard_409_test.go"), []byte(stateGuardTest), 0o644); err != nil {
		t.Fatal(err)
	}
	buildGoModule(t, apiDir)
	cmd := exec.Command("go", "test", "-count=1", "-v", "-run", "^TestStateGuardConflictMapsTo409$", ".")
	cmd.Dir = apiDir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go test in generated API module failed: %v\n%s", err, out)
	}
}

// TestTableOperationsRowRulesTextNonUUIDAndSeat verifies the #681 Go handler
// additions:
//   - text row rules (read/list/create, plain string, string scalar, dotted path)
//   - mixed UUID + text row rules (skips UUID branch when subject is not a UUID)
//   - create with non-Identity.UUID ID scalars (Identity.UserID and Identity.UserID[])
//   - seat:<name> row rules emitting *orm.<Type>SeatedIn(...)
//   - text-only APIs omit unused tableCallerID
func TestTableOperationsRowRulesTextNonUUIDAndSeat(t *testing.T) {
	// Part 1: tracker fixture modified with text row rule, mixed UUID+text rule,
	// dotted text path, and create over string, Contact.Email, Identity.UserID,
	// and Identity.UserID[].
	api, db := loadFixturePair(t, trackerFixtures)
	// Ensure Identity.UserID and Contact.Email are declared in db.Scalars.
	if db.Scalars["Identity.UserID"] == nil {
		db.Scalars["Identity.UserID"] = &ir.ScalarDef{
			Name:              "Identity.UserID",
			LanguagePrimitive: ir.LanguageString,
			Format:            "uuid",
			HasCustomParse:    true,
			TypeMappings:      map[string]string{"go": "UUID"},
		}
	}
	if db.Scalars["Contact.Email"] == nil {
		db.Scalars["Contact.Email"] = &ir.ScalarDef{
			Name:              "Contact.Email",
			LanguagePrimitive: ir.LanguageString,
			Format:            "email",
			HasCustomParse:    true,
		}
	}
	// Add handle (string), email (Contact.Email), accountId (Identity.UserID),
	// and followers (Identity.UserID[]) to Note.
	note := db.Types["Note"]
	note.Fields = append(note.Fields,
		&ir.FieldDef{Name: "handle", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
		&ir.FieldDef{Name: "email", TypeRef: ir.TypeRef{Name: "Contact.Email"}, Required: false},
		&ir.FieldDef{Name: "accountId", TypeRef: ir.TypeRef{Name: "Identity.UserID"}, Required: true},
		&ir.FieldDef{Name: "followers", TypeRef: ir.TypeRef{Name: "Identity.UserID", IsArray: true}, Required: false},
	)
	// Point Note operations at text, mixed UUID+text, dotted text, and non-UUID creates.
	tableOperation(t, api, "getNote").TableOperation.By = []string{"handle"}
	tableOperation(t, api, "listNotes").TableOperation.By = []string{"owner", "handle"}
	tableOperation(t, api, "updateNote").TableOperation.By = []string{"issue.title"}
	tableOperation(t, api, "createNote").TableOperation.By = []string{"handle", "email", "accountId", "followers"}

	out := generatePairAPI(t, trackerFixtures, api, db)
	unserved, err := apigen.UnservedTableOperations(out)
	if err != nil {
		t.Fatalf("UnservedTableOperations: %v", err)
	}
	for _, u := range unserved {
		if strings.HasPrefix(u.Operation, "Notes.") {
			t.Errorf("unexpected unserved Note operation: %+v", u)
		}
	}
	outDir := t.TempDir()
	if err := apigen.WriteAPI(out, outDir); err != nil {
		t.Fatalf("WriteAPI: %v", err)
	}
	tablesBytes, err := os.ReadFile(filepath.Join(outDir, "tables.go"))
	if err != nil {
		t.Fatal(err)
	}
	tables := string(tablesBytes)
	for _, want := range []string{
		`subject := runtimesession.GetPrincipalID(ctx)`,
		`{Handle: &orm.StringFilter{Eq: &subject}}`,
		`branches := []orm.NoteFilter{{Handle: &orm.StringFilter{Eq: &subject}}}`,
		`if caller, named := tableCallerID(ctx); named {`,
		`branches = append(branches, []orm.NoteFilter{{Owner: &orm.UUIDFilter{Eq: &caller}}}...)`,
		`{Issue: &orm.IssueFilter{Title: &orm.StringFilter{Eq: &subject}}}`,
		`callerEmail, err := fixturetrackerdb.ParseContactEmail(subject)`,
		`callerAccountId, err := fixturetrackerdb.ParseIdentityUserID(subject)`,
		`callerFollowers, err := fixturetrackerdb.ParseIdentityUserID(subject)`,
		`row.Followers = []fixturetrackerdb.IdentityUserID{callerFollowers}`,
	} {
		if !strings.Contains(tables, want) {
			t.Errorf("tables.go missing %q", want)
		}
	}
	if !testing.Short() {
		apiDir, _ := writeFixtureModulesWith(t, trackerFixtures, api, db, nil)
		buildGoModule(t, apiDir)
	}

	// Part 2: seat:<name> row rules on fixture-seats-db (and verify no unused
	// tableCallerID when an API only uses seat/text rules).
	seatsPair := behaviorFixtures{"fixture-seats-api", "fixture-seats-db"}
	seatsAPI, seatsDB := loadFixturePair(t, seatsPair)
	seatsAPI.Types["ProblemView"] = &ir.TypeDef{
		Name:   "ProblemView",
		Role:   ir.RoleAPIView,
		Source: &ir.SourceRef{Target: "fixture-seats-db.Problem"},
		Fields: []*ir.FieldDef{
			{Name: "id", Required: true, TypeRef: ir.TypeRef{Name: "Identity.UUID"}},
			{Name: "title", Required: true, TypeRef: ir.TypeRef{Name: "string"}},
		},
	}
	seatsAPI.OperationSets = append(seatsAPI.OperationSets, &ir.OperationSet{
		Name: "ProblemRows",
		Operations: []*ir.FieldDef{
			{
				Name:       "getProblemRow",
				HTTPMethod: "GET",
				RestPath:   "problem-rows/{id}",
				Auth:       true,
				Required:   true,
				Arguments:  []*ir.ArgumentDef{{Name: "id", Required: true, TypeRef: ir.TypeRef{Name: "Identity.UUID"}}},
				TypeRef:    ir.TypeRef{Name: "ProblemView"},
				TableOperation: &ir.TableOperation{
					Kind:     ir.TableOperationRead,
					Database: "fixture-seats-db",
					Type:     "Problem",
					Key:      "id",
					By:       []string{"seat:responsible"},
				},
			},
			{
				Name:       "listProblemRows",
				HTTPMethod: "GET",
				RestPath:   "problem-rows",
				Auth:       true,
				Required:   true,
				TypeRef:    ir.TypeRef{Name: "ProblemView", IsArray: true},
				Page:       &ir.OperationPage{DefaultLimit: 20, MaxLimit: 100},
				TableOperation: &ir.TableOperation{
					Kind:               ir.TableOperationList,
					Database:           "fixture-seats-db",
					Type:               "Problem",
					By:                 []string{"seat:accountable"},
					OverridePermission: "problems.admin",
				},
			},
		},
	})
	seatsOut := generatePairAPI(t, seatsPair, seatsAPI, seatsDB)
	seatsUnserved, err := apigen.UnservedTableOperations(seatsOut)
	if err != nil {
		t.Fatalf("seats UnservedTableOperations: %v", err)
	}
	if len(seatsUnserved) != 0 {
		t.Fatalf("seats UnservedTableOperations = %+v, want empty", seatsUnserved)
	}
	seatsDir := t.TempDir()
	if err := apigen.WriteAPI(seatsOut, seatsDir); err != nil {
		t.Fatalf("WriteAPI seats: %v", err)
	}
	seatsTablesBytes, err := os.ReadFile(filepath.Join(seatsDir, "tables.go"))
	if err != nil {
		t.Fatal(err)
	}
	seatsTables := string(seatsTablesBytes)
	for _, want := range []string{
		`*orm.ProblemSeatedIn("responsible", subject)`,
		`*orm.ProblemSeatedIn("accountable", subject)`,
		`if !tableLifted(ctx, "problems.admin") {`,
	} {
		if !strings.Contains(seatsTables, want) {
			t.Errorf("seats tables.go missing %q", want)
		}
	}
	if strings.Contains(seatsTables, "func tableCallerID(") {
		t.Errorf("seat-only tables.go should not emit unused tableCallerID")
	}
	if !testing.Short() {
		apiDir, _ := writeFixtureModulesWith(t, seatsPair, seatsAPI, seatsDB, nil)
		buildGoModule(t, apiDir)
	}
}

// TestGoTableOperationIssue679Features verifies the #679 Go table operation
// additions: PUT upsert, nested views via include (to-one and one-to-many),
// non-single view/input values (slices, maps, JSON scalars, embedded structs),
// keyed @projection read/list, non-UUID parent keys, and Date/DateTime/Decimal
// table keys.
func TestGoTableOperationIssue679Features(t *testing.T) {
	// Part 1: PUT upsert, nested views (to-one + one-to-many), non-single values
	// (slices, maps, JSON scalars, embedded structs), and keyed projection.
	api, db := loadFixturePair(t, trackerFixtures)

	// Embedded struct on both DB and API schemas.
	metaStruct := func() *ir.TypeDef {
		return &ir.TypeDef{
			Name:      "IssueMeta",
			Role:      ir.RoleEmbeddedStruct,
			JsonField: true,
			Fields: []*ir.FieldDef{
				{Name: "source", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
			},
		}
	}
	db.Types["IssueMeta"] = metaStruct()
	api.Types["IssueMeta"] = metaStruct()
	if db.Scalars["Generic.JSON"] == nil {
		db.Scalars["Generic.JSON"] = &ir.ScalarDef{Name: "Generic.JSON", LanguagePrimitive: ir.LanguageObject}
	}
	if api.Scalars["Generic.JSON"] == nil {
		api.Scalars["Generic.JSON"] = &ir.ScalarDef{Name: "Generic.JSON", LanguagePrimitive: ir.LanguageObject}
	}
	nonSingleFields := func() []*ir.FieldDef {
		return []*ir.FieldDef{
			{Name: "labels", TypeRef: ir.TypeRef{Name: "string", IsArray: true}},
			{Name: "tags", TypeRef: ir.TypeRef{Name: "string", IsMap: true}},
			{Name: "extra", TypeRef: ir.TypeRef{Name: "Generic.JSON"}},
			{Name: "meta", TypeRef: ir.TypeRef{Name: "IssueMeta"}, JsonField: true},
		}
	}
	db.Types["Issue"].Fields = append(db.Types["Issue"].Fields, nonSingleFields()...)
	api.Types["IssueView"].Fields = append(api.Types["IssueView"].Fields, nonSingleFields()...)
	api.Types["UpdateIssueInput"].Fields = append(api.Types["UpdateIssueInput"].Fields, nonSingleFields()...)

	// Issue already has @hasMany comments; add a nested view IssueDetailView
	// with to-one team + one-to-many comments.
	api.Types["IssueDetailView"] = &ir.TypeDef{
		Name:   "IssueDetailView",
		Role:   ir.RoleAPIView,
		Source: &ir.SourceRef{Target: "fixture-tracker-db.Issue"},
		Fields: []*ir.FieldDef{
			{Name: "id", Required: true, TypeRef: ir.TypeRef{Name: "Identity.UUID"}},
			{Name: "title", Required: true, TypeRef: ir.TypeRef{Name: "string"}},
			{Name: "team", Required: true, TypeRef: ir.TypeRef{Name: "TeamView"}},
			{Name: "comments", Required: true, TypeRef: ir.TypeRef{Name: "CommentView", IsArray: true}},
		},
	}

	// Add keyed @projection IssueSummary on db and read/list operations on api.
	db.Types["IssueSummary"] = &ir.TypeDef{
		Name:       "IssueSummary",
		Role:       ir.RoleProjection,
		Projection: &ir.ProjectionDef{Name: "issue_summary", Source: "Issue"},
		Fields: []*ir.FieldDef{
			{Name: "id", Key: true, Required: true, TypeRef: ir.TypeRef{Name: "Identity.UUID"}},
			{Name: "title", Required: true, TypeRef: ir.TypeRef{Name: "string"}},
		},
	}
	api.Types["IssueSummaryView"] = &ir.TypeDef{
		Name:   "IssueSummaryView",
		Role:   ir.RoleAPIView,
		Source: &ir.SourceRef{Target: "fixture-tracker-db.IssueSummary"},
		Fields: []*ir.FieldDef{
			{Name: "id", Required: true, TypeRef: ir.TypeRef{Name: "Identity.UUID"}},
			{Name: "title", Required: true, TypeRef: ir.TypeRef{Name: "string"}},
		},
	}

	for _, set := range api.OperationSets {
		switch set.Name {
		case "Teams":
			set.Operations = append(set.Operations, &ir.FieldDef{
				Name:       "putTeam",
				HTTPMethod: "PUT",
				RestPath:   "teams/{id}",
				Auth:       true,
				Required:   true,
				Arguments: []*ir.ArgumentDef{
					{Name: "id", Required: true, TypeRef: ir.TypeRef{Name: "Identity.UUID"}},
					{Name: "input", Required: true, TypeRef: ir.TypeRef{Name: "CreateTeamInput"}},
				},
				TypeRef: ir.TypeRef{Name: "TeamView"},
				TableOperation: &ir.TableOperation{
					Kind:     ir.TableOperationUpsert,
					Database: "fixture-tracker-db",
					Type:     "Team",
					Key:      "id",
					Input:    "CreateTeamInput",
				},
			})
		case "Issues":
			set.Operations = append(set.Operations,
				&ir.FieldDef{
					Name:       "getIssueDetail",
					HTTPMethod: "GET",
					RestPath:   "issues/{id}/detail",
					Auth:       true,
					Required:   true,
					Arguments:  []*ir.ArgumentDef{{Name: "id", Required: true, TypeRef: ir.TypeRef{Name: "Identity.UUID"}}},
					TypeRef:    ir.TypeRef{Name: "IssueDetailView"},
					TableOperation: &ir.TableOperation{
						Kind:     ir.TableOperationRead,
						Database: "fixture-tracker-db",
						Type:     "Issue",
						Key:      "id",
						Include: []ir.TableOperationInclude{
							{Field: "team", Type: "Team", View: "TeamView"},
							{Field: "comments", Type: "Comment", View: "CommentView", Many: true},
						},
					},
				},
				&ir.FieldDef{
					Name:       "getIssueSummary",
					HTTPMethod: "GET",
					RestPath:   "issue-summaries/{id}",
					Auth:       true,
					Required:   true,
					Arguments:  []*ir.ArgumentDef{{Name: "id", Required: true, TypeRef: ir.TypeRef{Name: "Identity.UUID"}}},
					TypeRef:    ir.TypeRef{Name: "IssueSummaryView"},
					TableOperation: &ir.TableOperation{
						Kind:       ir.TableOperationRead,
						Database:   "fixture-tracker-db",
						Type:       "IssueSummary",
						Projection: true,
						Key:        "id",
					},
				},
				&ir.FieldDef{
					Name:       "listIssueSummaries",
					HTTPMethod: "GET",
					RestPath:   "issue-summaries",
					Auth:       true,
					Required:   true,
					TypeRef:    ir.TypeRef{Name: "IssueSummaryView", IsArray: true},
					Page:       &ir.OperationPage{DefaultLimit: 20, MaxLimit: 100},
					TableOperation: &ir.TableOperation{
						Kind:       ir.TableOperationList,
						Database:   "fixture-tracker-db",
						Type:       "IssueSummary",
						Projection: true,
					},
				},
			)
		}
	}

	output := generatePairAPI(t, trackerFixtures, api, db)
	unserved, err := apigen.UnservedTableOperations(output)
	if err != nil {
		t.Fatalf("UnservedTableOperations: %v", err)
	}
	for _, u := range unserved {
		t.Errorf("unexpected unserved operation: %+v", u)
	}
	outDir := t.TempDir()
	if err := apigen.WriteAPI(output, outDir); err != nil {
		t.Fatalf("WriteAPI: %v", err)
	}
	tablesBytes, err := os.ReadFile(filepath.Join(outDir, "tables.go"))
	if err != nil {
		t.Fatal(err)
	}
	tables := string(tablesBytes)
	for _, want := range []string{
		`func tableConvert[T any](src any) T`,
		`tableConvert[types.IssueMeta]`,
		`tableConvert[fixturetrackerdb.IssueMeta]`,
		`repo.UpsertOne(ctx, row, orm.TeamUniqueById, update)`,
		`findFields.TeamNested = (orm.TeamFields{}).All()`,
		`findFields.CommentsNested = &findFieldsComments`,
		`view.Team = asTeamView(&row.Team)`,
		`view.Comments[i] = asCommentView(&row.Comments[i])`,
		`repo := orm.IssueSummaryIn(tx)`,
		`func asIssueSummaryView(row *orm.IssueSummary) types.IssueSummaryView`,
		`options := &orm.IssueSummaryPageOptions{Limit: page.Limit}`,
	} {
		if !strings.Contains(tables, want) {
			t.Errorf("tables.go missing %q", want)
		}
	}
	if !testing.Short() {
		apiDir, _ := writeFixtureModulesWith(t, trackerFixtures, api, db, nil)
		buildGoModule(t, apiDir)
	}

	// Part 2: Non-UUID parent key (string) and Date/DateTime/Decimal keys.
	api2, db2 := loadFixturePair(t, trackerFixtures)
	for _, s := range []struct {
		name string
		prim ir.LanguagePrimitive
		sql  string
	}{
		{"Temporal.Date", ir.LanguageString, "DATE"},
		{"Temporal.DateTime", ir.LanguageString, "TIMESTAMPTZ"},
		{"Numeric.Decimal", ir.LanguageString, "NUMERIC"},
	} {
		def := &ir.ScalarDef{Name: s.name, LanguagePrimitive: s.prim, TypeMappings: map[string]string{"sql": s.sql}}
		if db2.Scalars[s.name] == nil {
			db2.Scalars[s.name] = def
		}
		if api2.Scalars[s.name] == nil {
			api2.Scalars[s.name] = def
		}
	}
	db2.Types["Org"] = &ir.TypeDef{
		Name: "Org",
		Role: ir.RoleDBTable,
		Fields: []*ir.FieldDef{
			{Name: "slug", Key: true, Required: true, TypeRef: ir.TypeRef{Name: "string"}},
			{Name: "name", Required: true, TypeRef: ir.TypeRef{Name: "string"}},
		},
	}
	db2.Types["OrgDoc"] = &ir.TypeDef{
		Name: "OrgDoc",
		Role: ir.RoleDBTable,
		Fields: []*ir.FieldDef{
			{Name: "day", Key: true, Required: true, TypeRef: ir.TypeRef{Name: "Temporal.Date"}},
			{Name: "org", Required: true, TypeRef: ir.TypeRef{Name: "Org"}},
			{Name: "title", Required: true, TypeRef: ir.TypeRef{Name: "string"}},
		},
	}
	db2.Types["PricePoint"] = &ir.TypeDef{
		Name: "PricePoint",
		Role: ir.RoleDBTable,
		Fields: []*ir.FieldDef{
			{Name: "amount", Key: true, Required: true, TypeRef: ir.TypeRef{Name: "Numeric.Decimal"}},
			{Name: "label", Required: true, TypeRef: ir.TypeRef{Name: "string"}},
		},
	}
	db2.Types["TimeSlot"] = &ir.TypeDef{
		Name: "TimeSlot",
		Role: ir.RoleDBTable,
		Fields: []*ir.FieldDef{
			{Name: "at", Key: true, Required: true, TypeRef: ir.TypeRef{Name: "Temporal.DateTime"}},
			{Name: "label", Required: true, TypeRef: ir.TypeRef{Name: "string"}},
		},
	}
	api2.Types["OrgDocView"] = &ir.TypeDef{
		Name:   "OrgDocView",
		Role:   ir.RoleAPIView,
		Source: &ir.SourceRef{Target: "fixture-tracker-db.OrgDoc"},
		Fields: []*ir.FieldDef{
			{Name: "day", Required: true, TypeRef: ir.TypeRef{Name: "Temporal.Date"}},
			{Name: "orgId", Required: true, TypeRef: ir.TypeRef{Name: "string"}},
			{Name: "title", Required: true, TypeRef: ir.TypeRef{Name: "string"}},
		},
	}
	api2.Types["PricePointView"] = &ir.TypeDef{
		Name:   "PricePointView",
		Role:   ir.RoleAPIView,
		Source: &ir.SourceRef{Target: "fixture-tracker-db.PricePoint"},
		Fields: []*ir.FieldDef{
			{Name: "amount", Required: true, TypeRef: ir.TypeRef{Name: "Numeric.Decimal"}},
			{Name: "label", Required: true, TypeRef: ir.TypeRef{Name: "string"}},
		},
	}
	api2.Types["TimeSlotView"] = &ir.TypeDef{
		Name:   "TimeSlotView",
		Role:   ir.RoleAPIView,
		Source: &ir.SourceRef{Target: "fixture-tracker-db.TimeSlot"},
		Fields: []*ir.FieldDef{
			{Name: "at", Required: true, TypeRef: ir.TypeRef{Name: "Temporal.DateTime"}},
			{Name: "label", Required: true, TypeRef: ir.TypeRef{Name: "string"}},
		},
	}
	api2.OperationSets = append(api2.OperationSets, &ir.OperationSet{
		Name: "Keys",
		Operations: []*ir.FieldDef{
			{
				Name:       "getOrgDoc",
				HTTPMethod: "GET",
				RestPath:   "orgs/{orgId}/docs/{day}",
				Auth:       true,
				Required:   true,
				Arguments: []*ir.ArgumentDef{
					{Name: "orgId", Required: true, TypeRef: ir.TypeRef{Name: "string"}},
					{Name: "day", Required: true, TypeRef: ir.TypeRef{Name: "Temporal.Date"}},
				},
				TypeRef: ir.TypeRef{Name: "OrgDocView"},
				TableOperation: &ir.TableOperation{
					Kind:     ir.TableOperationRead,
					Database: "fixture-tracker-db",
					Type:     "OrgDoc",
					Key:      "day",
					Parents:  []ir.TableOperationParent{{Param: "orgId", Relation: "org"}},
				},
			},
			{
				Name:       "getPricePoint",
				HTTPMethod: "GET",
				RestPath:   "prices/{amount}",
				Auth:       true,
				Required:   true,
				Arguments:  []*ir.ArgumentDef{{Name: "amount", Required: true, TypeRef: ir.TypeRef{Name: "Numeric.Decimal"}}},
				TypeRef:    ir.TypeRef{Name: "PricePointView"},
				TableOperation: &ir.TableOperation{
					Kind:     ir.TableOperationRead,
					Database: "fixture-tracker-db",
					Type:     "PricePoint",
					Key:      "amount",
				},
			},
			{
				Name:       "getTimeSlot",
				HTTPMethod: "GET",
				RestPath:   "slots/{at}",
				Auth:       true,
				Required:   true,
				Arguments:  []*ir.ArgumentDef{{Name: "at", Required: true, TypeRef: ir.TypeRef{Name: "Temporal.DateTime"}}},
				TypeRef:    ir.TypeRef{Name: "TimeSlotView"},
				TableOperation: &ir.TableOperation{
					Kind:     ir.TableOperationRead,
					Database: "fixture-tracker-db",
					Type:     "TimeSlot",
					Key:      "at",
				},
			},
		},
	})
	output2 := generatePairAPI(t, trackerFixtures, api2, db2)
	unserved2, err := apigen.UnservedTableOperations(output2)
	if err != nil {
		t.Fatalf("UnservedTableOperations (keys): %v", err)
	}
	for _, u := range unserved2 {
		t.Errorf("unexpected unserved operation (keys): %+v", u)
	}
	outDir2 := t.TempDir()
	if err := apigen.WriteAPI(output2, outDir2); err != nil {
		t.Fatalf("WriteAPI (keys): %v", err)
	}
	tables2Bytes, err := os.ReadFile(filepath.Join(outDir2, "tables.go"))
	if err != nil {
		t.Fatal(err)
	}
	tables2 := string(tables2Bytes)
	for _, want := range []string{
		`OrgID: &orm.StringFilter{Eq: tableText(&OrgId)}`,
		`Day: &orm.DateFilter{Eq: tableText(&Day)}`,
		`Amount: &orm.DecimalFilter{Eq: tableText(&Amount)}`,
		`At: &orm.DateTimeFilter{Eq: tableTime(&At)}`,
	} {
		if !strings.Contains(tables2, want) {
			idx := strings.Index(tables2, "func tableKeys")
			excerpt := tables2
			if idx >= 0 {
				excerpt = tables2[idx:]
			}
			t.Fatalf("tables2.go missing %q\n%s", want, excerpt)
		}
	}
}
