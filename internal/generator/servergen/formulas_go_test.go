package servergen_test

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator"
	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/servergen"
	"github.com/parable-work/superschematic/internal/loader/schemaconfig"
	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
	"github.com/parable-work/superschematic/registry"
	"github.com/parable-work/superschematic/stack/stacktest"
)

// The Go Formulas fixture (#1314): fixture-formulas-api built as a Go API
// over fixture-formulas-db, and formulas-server-go-stack, which serves it
// from its default server on the local target.
const (
	formulasGoStackRoot = "testdata/behaviors/go/services"
	formulasGoStack     = "formulas-server-go-stack"
	// formulasGoGoldenRoot holds the server's files as the output root lays
	// them out.
	formulasGoGoldenRoot = "testdata/golden/behaviors/go-formulas-server"
)

// formulasGoOrder is the order a build-all builds the fixture in.
var formulasGoOrder = []string{formulasServerDB, formulasServerAPI, formulasGoStack}

// loadFormulasGoFixture loads the fixture with the core registry and
// stacktest's fake target, the database's DB service listing dialects in
// order: the server's connection follows the first. Its sources are
// JavaScript, as the Rust server's are: the Go evaluator removes no types.
func loadFormulasGoFixture(t *testing.T, dialects ...any) fixture {
	t.Helper()
	reg, err := generator.Assemble(registry.DefaultNaming(), &stacktest.Extension{})
	if err != nil {
		t.Fatal(err)
	}
	f := fixture{reg: reg, schemas: map[string]*ir.Schema{}, configs: map[string]*schemaconfig.SchemaConfig{}}
	for _, name := range formulasGoOrder {
		root := tsBehaviorsServicesRoot
		if name == formulasGoStack {
			root = formulasGoStackRoot
		}
		schema, cfg, err := loader.LoadServiceWithConfig(filepath.Join(root, name), loader.WithRegistry(reg))
		if err != nil {
			t.Fatalf("load %s: %v", name, err)
		}
		f.schemas[name], f.configs[name] = schema, cfg
	}
	formulasRustSources(t, f.schemas[formulasServerDB])
	enabled := map[string]any{"enabled": true}
	f.configs[formulasServerDB].Outputs = map[string]any{
		"types": map[string]any{"go": enabled},
		"sql":   map[string]any{"dialects": dialects},
	}
	f.configs[formulasServerAPI].Outputs = map[string]any{
		"types": map[string]any{"go": enabled},
		"api":   map[string]any{"enabled": true, "language": "GO"},
	}
	// A public Go API's implementation brings its own end-user
	// authentication; the other languages' always do.
	f.configs[formulasServerAPI].Public = true
	return f
}

// formulasGoFakePaths is fakePaths with the modules a server of behaviors
// and of formulas' sources requires, as this repository's naming file
// places them.
func formulasGoFakePaths(repoRoot string) naming.LocalPaths {
	paths := fakePaths(repoRoot)
	paths.RulesGo = filepath.Join(repoRoot, "runtime", "rules", "go")
	paths.FormulasGo = filepath.Join(repoRoot, "runtime", "formulas", "go")
	return paths
}

// TestFormulasGoServerGolden (#1314): the Go server of an API whose database
// gives a Formulas field its source starts the formula evaluator before it
// opens a database, and gives it, with who settles, to the rules module; its
// go.mod requires the two; and its Dockerfile's context holds the
// evaluator's module, for which it builds nothing. A naming file that places
// superscalar in a checkout and the evaluator's module nowhere writes the
// server no Dockerfile, and says why. Regenerate with:
//
//	go test ./internal/generator/servergen -run TestFormulasGoServerGolden -update
func TestFormulasGoServerGolden(t *testing.T) {
	repoRoot := t.TempDir()
	f := loadFormulasGoFixture(t, "postgres")
	f.build(t, repoRoot, formulasGoFakePaths(repoRoot), formulasGoOrder...)
	dir := servergen.ServerDir(filepath.Join(repoRoot, "schemas", "dist"), formulasGoStack, formulasServerAPI)
	files := map[string]string{}
	for _, file := range []string{servergen.MainFile, servergen.ModFile, servergen.DockerFile, servergen.DockerIgnoreFile} {
		files[filepath.Join("server", formulasGoStack, formulasServerAPI, file)] = filepath.Join(dir, file)
	}
	compareGoldens(t, formulasGoGoldenRoot, files)

	read := func(file string) string {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(dir, file))
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	main := read(servergen.MainFile)
	starts := strings.Index(main, "\tevaluator, err := formulas.New()\n")
	settles := strings.Index(main, "\trules.SettleFormulasWith(evaluator, \"fixture-formulas-api/Formulas\")\n")
	opens := strings.Index(main, ".ConnectWithPool(")
	if starts < 0 || settles < starts || opens < settles {
		t.Errorf("main.go starts the evaluator at %d, settles with it at %d and opens the database at %d, want them in that order:\n%s", starts, settles, opens, main)
	}
	mod := read(servergen.ModFile)
	for _, want := range []string{
		"\tgithub.com/parable-work/superschematic/runtime/formulas/go v0.0.0-00010101000000-000000000000\n",
		"\tgithub.com/parable-work/superschematic/runtime/rules/go v0.0.0-00010101000000-000000000000\n",
		"\tgithub.com/parable-work/superschematic/runtime/formulas/go => ",
	} {
		if !strings.Contains(mod, want) {
			t.Errorf("go.mod has no %q:\n%s", want, mod)
		}
	}
	if ignore := strings.Split(read(servergen.DockerIgnoreFile), "\n"); !slices.Contains(ignore, "!runtime/formulas/go") {
		t.Errorf("the build context holds no module of the evaluator:\n%s", strings.Join(ignore, "\n"))
	}
	// The implementation's module settles nothing itself.
	impl, err := os.ReadFile(filepath.Join(naming.Default().GoImplementationDir(repoRoot, formulasServerAPI), servergen.ModFile))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(impl), "formulas/go") {
		t.Errorf("the implementation's go.mod names the evaluator:\n%s", impl)
	}

	bare := t.TempDir()
	paths := formulasGoFakePaths(bare)
	paths.FormulasGo = ""
	f = loadFormulasGoFixture(t, "postgres")
	var log strings.Builder
	for _, name := range formulasGoOrder {
		opts := f.options(bare, paths)
		opts.Log = &log
		if _, err := generator.Run(f.schemas[name], f.configs[name], opts); err != nil {
			t.Fatalf("build %s: %v", name, err)
		}
	}
	if _, err := os.Stat(filepath.Join(servergen.ServerDir(filepath.Join(bare, "schemas", "dist"), formulasGoStack, formulasServerAPI), servergen.DockerFile)); err == nil {
		t.Errorf("a server with no [paths] formulas_go has a Dockerfile")
	}
	if want := "server " + formulasServerAPI + ": no Dockerfile, since a database the entrypoint connects to has a Formulas field that gives its source (#1314), which the entrypoint settles with the formula evaluator, and the naming file's [paths] formulas_go, the evaluator's Go module, is unset"; !strings.Contains(log.String(), want) {
		t.Errorf("the build did not say %q:\n%s", want, log.String())
	}
}

// TestFormulasGoServerLeavesOtherServersAlone (#1314): a server whose
// database gives no formula its source starts no evaluator and does not
// require its module, whatever the naming file's [paths] hold.
func TestFormulasGoServerLeavesOtherServersAlone(t *testing.T) {
	written := func(paths func(string) naming.LocalPaths) map[string]string {
		repoRoot := t.TempDir()
		f := loadFormulasGoFixture(t, "postgres")
		formulasGoNamesFunctions(t, f.schemas[formulasServerDB])
		f.build(t, repoRoot, paths(repoRoot), formulasGoOrder...)
		dir := servergen.ServerDir(filepath.Join(repoRoot, "schemas", "dist"), formulasGoStack, formulasServerAPI)
		files := map[string]string{}
		for _, file := range []string{servergen.MainFile, servergen.ModFile, servergen.DockerFile, servergen.DockerIgnoreFile} {
			data, err := os.ReadFile(filepath.Join(dir, file))
			if err != nil {
				t.Fatal(err)
			}
			files[file] = string(data)
		}
		return files
	}
	with := written(formulasGoFakePaths)
	without := written(func(repoRoot string) naming.LocalPaths {
		paths := formulasGoFakePaths(repoRoot)
		paths.FormulasGo = ""
		return paths
	})
	for file, data := range with {
		for _, unwanted := range []string{"valuator", "formulas/go"} {
			if strings.Contains(data, unwanted) {
				t.Errorf("%s of a server with no formula source names %s:\n%s", file, unwanted, data)
			}
		}
		if data != without[file] {
			t.Errorf("%s of a server with no formula source differs with [paths] formulas_go set:\n%s", file, data)
		}
	}
}

// formulasGoNamesFunctions gives each formula of the database a function's
// name in place of its source.
func formulasGoNamesFunctions(t *testing.T, db *ir.Schema) {
	t.Helper()
	for _, table := range []string{"Line", "Stay"} {
		refs := db.Types[table].Behaviors
		i := slices.IndexFunc(refs, func(ref ir.BehaviorRef) bool { return ref.Name == ir.FormulasBehavior })
		if i < 0 {
			t.Fatalf("%s composes no Formulas", table)
		}
		var config map[string]any
		if err := json.Unmarshal(refs[i].Config, &config); err != nil {
			t.Fatal(err)
		}
		for name, field := range config["fields"].(map[string]any) {
			delete(field.(map[string]any), "source")
			field.(map[string]any)["function"] = strings.ToLower(table) + "s." + name
		}
		named, err := json.Marshal(config)
		if err != nil {
			t.Fatal(err)
		}
		refs[i].Config = named
	}
}

// formulasGoServes builds the fixture on dialects with this checkout's
// modules, an implementation that takes the caller from the bearer token,
// vets the server, runs it on the database environment names, and reads its
// lines over HTTP as the TypeScript and the Rust server's tests do
// (formulasServerSettles).
func formulasGoServes(t *testing.T, dialects []any, environment func(t *testing.T, dir, out string) string) {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping compile check in -short mode")
	}
	repoRoot := testpaths.TempDir(t)
	f := loadFormulasGoFixture(t, dialects...)
	f.build(t, repoRoot, testpaths.Local(t), formulasGoOrder...)
	formulasGoAuthenticates(t, repoRoot, formulasServerAPI)
	formulasGoImplementsStays(t, repoRoot)
	out := filepath.Join(repoRoot, "schemas", "dist")
	dir := servergen.ServerDir(out, formulasGoStack, formulasServerAPI)
	binary := formulasGoBuild(t, dir)
	formulasServerSettles(t, start(t, binary, "FIXTURE_FORMULAS_DB_DATABASE_URL="+environment(t, dir, out)))
}

// formulasGoAuthenticates makes the scaffolded implementation of api take
// its caller from the bearer token: its subject, and the permission the
// one named host holds, which Line's Formulas config names.
func formulasGoAuthenticates(t *testing.T, repoRoot, api string) {
	t.Helper()
	imports := "\tapi \"example.com/schemas/api/" + api + "\"\n"
	moderationImplementation(t, filepath.Join(naming.Default().GoImplementationDir(repoRoot, api), "implementation.go"),
		"\t\"net/http\"\n", "\t\"net/http\"\n\t\"strings\"\n",
		imports, imports+"\t\"github.com/parable-work/superschematic/runtime/http/go/session\"\n\t\"github.com/parable-work/superschematic/runtime/schema/go/access\"\n",
		"\t\t\tapi.RespondError(w, r, http.StatusUnauthorized, \"Authentication required\")\n", `			subject, sent := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
			if !sent {
				api.RespondError(w, r, http.StatusUnauthorized, "Authentication required")
				return
			}
			ctx := session.ContextWithCaller(r.Context(), session.Caller{Subject: subject, Kind: access.KindUser})
			if subject == "host" {
				ctx = session.ContextWithRoles(ctx, []session.Role{{Name: "host", Permissions: []string{"lines.compute"}}})
			}
			next.ServeHTTP(w, r.WithContext(ctx))
`)
}

// formulasGoStays is what a project writes for the operations of Stay, whose
// view holds an object, a map and a list of lists: the Go server leaves such
// a table operation to the implementation (D106).
const formulasGoStays = `package fixtureformulasapi

import (
	"context"

	orm "example.com/schemas/orm/fixture-formulas-db"
	types "example.com/schemas/types/go/fixture-formulas-api"
	db "example.com/schemas/types/go/fixture-formulas-db"
)

func (impl *Stays) create(ctx context.Context, input *types.CreateStayInput) (*types.StayView, error) {
	return stayView(impl.deps.DB.GetStayRepository().CreateOne(ctx, &orm.StayCreate{
		CheckIn: input.CheckIn, Nights: input.Nights, Rate: input.Rate,
		Guest: db.StayGuest{Name: input.Guest.Name, Tags: input.Guest.Tags},
		Beds:  input.Beds, Extras: input.Extras,
	}))
}

func (impl *Stays) get(ctx context.Context, id types.IdentityUUID) (*types.StayView, error) {
	return stayView(impl.deps.DB.GetStayRepository().GetOne(ctx, id, nil))
}

func (impl *Stays) update(ctx context.Context, id types.IdentityUUID, input *types.UpdateStayInput) (*types.StayView, error) {
	return stayView(impl.deps.DB.GetStayRepository().UpdateOne(ctx, id, &orm.StayUpdate{Nights: &input.Nights}))
}

func stayView(row *db.Stay, err error) (*types.StayView, error) {
	if err != nil {
		return nil, err
	}
	return &types.StayView{
		Id: *row.Id, CheckIn: row.CheckIn, Nights: row.Nights, Rate: row.Rate,
		Guest: types.StayGuest{Name: row.Guest.Name, Tags: row.Guest.Tags},
		Beds:  row.Beds, Extras: row.Extras,
		CheckOut: row.CheckOut, Price: row.Price, Deposit: row.Deposit, Summary: row.Summary,
	}, nil
}
`

// formulasGoImplementsStays writes formulasGoStays into the scaffolded
// implementation, whose methods answer 501.
func formulasGoImplementsStays(t *testing.T, repoRoot string) {
	t.Helper()
	dir := naming.Default().GoImplementationDir(repoRoot, formulasServerAPI)
	moderationImplementation(t, filepath.Join(dir, "implementation.go"),
		"return nil, api.NotImplementedError(\"Stays.CreateStay\")", "return impl.create(ctx, input)",
		"return nil, api.NotImplementedError(\"Stays.GetStay\")", "return impl.get(ctx, id)",
		"return nil, api.NotImplementedError(\"Stays.UpdateStay\")", "return impl.update(ctx, id, input)")
	if err := os.WriteFile(filepath.Join(dir, "stays.go"), []byte(formulasGoStays), 0o644); err != nil {
		t.Fatal(err)
	}
}

// formulasGoBuild builds the entrypoint at dir as its Dockerfile and stack
// dev do, from the go.mod the build wrote, vets it, and returns its binary.
func formulasGoBuild(t *testing.T, dir string) string {
	t.Helper()
	binary := filepath.Join(t.TempDir(), filepath.Base(dir))
	goCommand(t, dir, "build", "-mod=mod", "-o", binary, ".")
	goCommand(t, dir, "vet", "-mod=mod", ".")
	return binary
}

// TestFormulasGoServerSettlesOnSQLite (#1314): the generated Go server over
// a SQLite file settles a line's sources with its evaluator, each settle in
// the write's transaction (formulasServerSettles).
func TestFormulasGoServerSettlesOnSQLite(t *testing.T) {
	formulasGoServes(t, []any{"sqlite", "postgres"}, func(t *testing.T, dir, out string) string {
		t.Helper()
		return formulasGoSQLite(t, dir, filepath.Join(generator.SQLDir(out, formulasServerDB), generator.SQLiteSubdir, "create.sql"))
	})
}

// formulasGoSQLite is the URL of a SQLite file made from the build's DDL by
// a program in the module at dir, an entrypoint's, which requires the
// driver.
func formulasGoSQLite(t *testing.T, dir, createSQL string) string {
	t.Helper()
	tool := filepath.Join(dir, "internal", "formulassqlite")
	if err := os.MkdirAll(tool, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tool, "main.go"), []byte(`package main

import (
	"database/sql"
	"os"

	_ "modernc.org/sqlite"
)

func main() {
	ddl, err := os.ReadFile(os.Args[2])
	if err != nil {
		panic(err)
	}
	db, err := sql.Open("sqlite", os.Args[1])
	if err != nil {
		panic(err)
	}
	if _, err := db.Exec(string(ddl)); err != nil {
		panic(err)
	}
	if err := db.Close(); err != nil {
		panic(err)
	}
}
`), 0o644); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "formulas.sqlite")
	goCommand(t, dir, "run", "-mod=mod", "./internal/formulassqlite", file, createSQL)
	return "sqlite:" + filepath.ToSlash(file)
}

// TestFormulasGoServerSettlesOnPostgres (#1314): the same over Postgres. It
// runs with SUPERSCHEMATIC_IDENTITY_TEST_DATABASE_URL (or the ORM's) set.
func TestFormulasGoServerSettlesOnPostgres(t *testing.T) {
	postgres := formulasGoPostgres(t)
	formulasGoServes(t, []any{"postgres"}, func(t *testing.T, dir, out string) string {
		t.Helper()
		return identitySchema(t, dir, postgres, filepath.Join(generator.SQLDir(out, formulasServerDB), "create.sql"))
	})
}

func formulasGoPostgres(t *testing.T) string {
	t.Helper()
	postgres := os.Getenv(identityDatabaseEnv)
	if postgres == "" {
		postgres = os.Getenv("SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL")
	}
	if postgres == "" {
		t.Skipf("set %s to run the Formulas Go server against Postgres", identityDatabaseEnv)
	}
	return postgres
}

// formulasGoJob is a job of fixture-formulas-api that writes a line through
// its Deps' repositories, as the system, and changes it: it fails unless
// each write answers the line with its sources computed.
const formulasGoJob = `	lines := j.deps.DB.GetLineRepository()
	ctx = orm.WithBehaviorCaller(ctx, rules.Caller{Subject: "fixture-formulas-api/SeedLines"})
	line, err := lines.CreateOne(ctx, &orm.LineCreate{Label: "seeded", Quantity: 2, UnitPrice: 10, TaxRate: 0.5})
	if err != nil {
		return err
	}
	if line.Subtotal != 20 || line.Total != 30 {
		return fmt.Errorf("the create answered subtotal %v and total %v, want 20 and 30", line.Subtotal, line.Total)
	}
	quantity := 3.0
	line, err = lines.UpdateOne(ctx, *line.Id, &orm.LineUpdate{Quantity: &quantity})
	if err != nil {
		return err
	}
	if line.Subtotal != 30 || line.Total != 45 {
		return fmt.Errorf("the update answered subtotal %v and total %v, want 30 and 45", line.Subtotal, line.Total)
	}
	return nil
`

// TestFormulasGoJobSettlesOnSQLite (#1314): a job is a process of its own,
// so its entrypoint starts an evaluator as the server's does, and what the
// job writes through its repositories is settled in the write's transaction.
func TestFormulasGoJobSettlesOnSQLite(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping compile check in -short mode")
	}
	repoRoot := testpaths.TempDir(t)
	f := loadFormulasGoFixture(t, "sqlite", "postgres")
	f.schemas[formulasServerAPI].Jobs = []*ir.Job{{Name: "SeedLines", Schedule: "0 * * * *"}}
	f.build(t, repoRoot, testpaths.Local(t), formulasGoOrder...)
	moderationImplementation(t, filepath.Join(naming.Default().GoImplementationDir(repoRoot, formulasServerAPI), "implementation.go"),
		"\t\"context\"\n", "\t\"context\"\n\t\"fmt\"\n",
		"\tapi \"example.com/schemas/api/fixture-formulas-api\"\n", `	api "example.com/schemas/api/fixture-formulas-api"
	orm "example.com/schemas/orm/fixture-formulas-db"
	rules "github.com/parable-work/superschematic/runtime/rules/go"
`,
		"\treturn api.NotImplementedError(\"job SeedLines\")\n", formulasGoJob)
	out := filepath.Join(repoRoot, "schemas", "dist")
	dir := servergen.ServerDir(out, formulasGoStack, formulasServerAPI+"-seed-lines")
	job := exec.Command(formulasGoBuild(t, dir))
	job.Env = append(os.Environ(), "FIXTURE_FORMULAS_DB_DATABASE_URL="+formulasGoSQLite(t, dir, filepath.Join(generator.SQLDir(out, formulasServerDB), generator.SQLiteSubdir, "create.sql")))
	if output, err := job.CombinedOutput(); err != nil {
		t.Fatalf("the job: %v\n%s", err, output)
	}
}

// TestFormulasGoWorkersAndDeriversStartTheEvaluator (#1314): a behavior
// worker, whose deadlines and changes write rows, and a deriver, whose
// settles do, start the evaluator before they open the database, as a
// server does, and settle as their API. One over a database that gives no
// source starts none.
func TestFormulasGoWorkersAndDeriversStartTheEvaluator(t *testing.T) {
	plan := func(source string, entrypoint func(in *servergen.Input)) string {
		t.Helper()
		o := goTimersAPI()
		o.Deps.FormulaSource = source
		o.GoDerivers = []apigen.GoDeriver{{
			Name: "FillAll", Field: "FillAll", Interface: "FillAllDeriver", Subject: "fixture-timers-api/FillAll",
			Permissions: []string{"tickets.derive"}, Concurrency: 4, BatchSize: 50, Schemas: []string{"Ticket"},
		}}
		repoRoot := t.TempDir()
		in := servergen.Input{
			Stack: "timers-stack", Server: "fixture-timers-api-entrypoint", Dir: filepath.Join(repoRoot, "server"),
			APIs: []servergen.APIInput{{Output: o, Implementation: servergen.Implementation{
				Dir: filepath.Join(repoRoot, "impl"), Import: "example.com/impl", Module: "example.com/impl", ModuleDir: filepath.Join(repoRoot, "impl"),
			}}},
			Modules:        []servergen.Module{{Path: o.ModulePath, Dir: filepath.Join(repoRoot, "api"), Direct: true}},
			Naming:         naming.Default(),
			RepositoryRoot: repoRoot,
		}
		entrypoint(&in)
		s, err := servergen.Plan(in)
		if err != nil {
			t.Fatal(err)
		}
		if err := servergen.Write(s, in.Dir); err != nil {
			t.Fatal(err)
		}
		main, err := os.ReadFile(filepath.Join(in.Dir, servergen.MainFile))
		if err != nil {
			t.Fatal(err)
		}
		return string(main)
	}
	for name, entrypoint := range map[string]func(in *servergen.Input){
		"worker": func(in *servergen.Input) {
			in.Worker = &servergen.WorkerInput{Name: "TicketTimers", GraceSeconds: 8}
		},
		"deriver": func(in *servergen.Input) { in.Deriver = &servergen.DeriverInput{Name: "FillAll"} },
	} {
		t.Run(name, func(t *testing.T) {
			main := plan("Ticket.effort", entrypoint)
			starts := strings.Index(main, "\tevaluator, err := formulas.New()\n")
			settles := strings.Index(main, "\trules.SettleFormulasWith(evaluator, \"fixture-timers-api/Formulas\")\n")
			opens := strings.Index(main, ".ConnectWithPool(")
			if starts < 0 || settles < starts || opens < settles {
				t.Errorf("the %s starts the evaluator at %d, settles with it at %d and opens the database at %d, want them in that order:\n%s", name, starts, settles, opens, main)
			}
			// A deriver imports the rules module for its caller too.
			for _, module := range []string{"runtime/formulas/go", "runtime/rules/go"} {
				if got := strings.Count(main, "superschematic/"+module+"\"\n"); got != 1 {
					t.Errorf("the %s imports %s %d times, want once:\n%s", name, module, got, main)
				}
			}
			for _, unwanted := range []string{"valuator", "runtime/formulas"} {
				if other := plan("", entrypoint); strings.Contains(other, unwanted) {
					t.Errorf("a %s over no formula source names %s:\n%s", name, unwanted, other)
				}
			}
		})
	}
}
