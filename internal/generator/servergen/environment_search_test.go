package servergen_test

import (
	"go/format"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/envgen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/rustapigen"
	"github.com/parable-work/superschematic/internal/generator/rustrestgen"
	"github.com/parable-work/superschematic/internal/generator/servergen"
	"github.com/parable-work/superschematic/internal/generator/tsrestgen"
	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
)

func TestGoEnvironmentSearchWiring(t *testing.T) {
	repoRoot := testpaths.TempDir(t)
	newInput := func(envSearch *servergen.EnvironmentSearchInput) servergen.Input {
		in := goWiringInput(repoRoot)
		in.Modules = append(in.Modules, servergen.Module{
			Path: naming.Default().SchemaRuntimeGoModule,
			Dir:  filepath.Join(repoRoot, "runtime", "schema", "go"),
		})
		o := in.APIs[0].Output
		o.Deps.Wiring.SearchEnvironment = true
		o.Workers = append(o.Workers, apigen.WorkerInfo{
			Name:        "Index",
			Queue:       "SearchIndexing",
			Concurrency: 2,
			Runtime:     apigen.RuntimeSearch,
		})
		in.EnvironmentSearch = envSearch
		return in
	}

	t.Run("separate search database server and worker", func(t *testing.T) {
		env := &servergen.EnvironmentSearchInput{
			Database: "search-db",
			Sources:  []string{"fixture-workflow-db", "west-db"},
		}
		in := newInput(env)
		in.Dir = filepath.Join(repoRoot, "dist", "server", "app", "server")
		s, err := servergen.Plan(in)
		if err != nil {
			t.Fatal(err)
		}
		if len(s.Databases) != 2 {
			t.Fatalf("expected 2 databases (fixture-workflow-db + search-db), got %d", len(s.Databases))
		}
		if err := servergen.Write(s, in.Dir); err != nil {
			t.Fatal(err)
		}
		mainBytes, err := os.ReadFile(filepath.Join(in.Dir, servergen.MainFile))
		if err != nil {
			t.Fatal(err)
		}
		if formatted, err := format.Source(mainBytes); err != nil || string(formatted) != string(mainBytes) {
			t.Errorf("server main.go is not gofmt-clean: err=%v\n%s", err, mainBytes)
		}
		mainText := string(mainBytes)
		for _, want := range []string{
			`stackconfig.LoadDatabaseFrom("SEARCH_DB_DATABASE", os.Getenv)`,
			`crosstable.EnvironmentIndex{Host: searchDb.CrossTables()}`,
			`crosstable.StaticSource(fixtureworkflowdborm.CrossTableDefinitions())`,
			`crosstable.StaticSource(westdborm.CrossTableDefinitions())`,
			`.EnvironmentSearch = crosstable.EnvironmentSearchRoutesOptions{`,
		} {
			if !strings.Contains(mainText, want) {
				t.Errorf("Go server main.go missing %q:\n%s", want, mainText)
			}
		}

		// Worker copies fixture-workflow-db into search-db.
		workerIn := newInput(env)
		workerIn.Server = "workflow-index"
		workerIn.Dir = filepath.Join(repoRoot, "dist", "server", "app", "worker")
		workerIn.Worker = &servergen.WorkerInput{Name: "Index"}
		w, err := servergen.Plan(workerIn)
		if err != nil {
			t.Fatal(err)
		}
		if err := servergen.Write(w, workerIn.Dir); err != nil {
			t.Fatal(err)
		}
		wBytes, err := os.ReadFile(filepath.Join(workerIn.Dir, servergen.MainFile))
		if err != nil {
			t.Fatal(err)
		}
		if formatted, err := format.Source(wBytes); err != nil || string(formatted) != string(wBytes) {
			t.Errorf("worker main.go is not gofmt-clean: err=%v\n%s", err, wBytes)
		}
		wText := string(wBytes)
		for _, want := range []string{
			`stackconfig.LoadDatabaseFrom("SEARCH_DB_DATABASE", os.Getenv)`,
			`.EnvironmentCopy = crosstable.EnvironmentCopy{`,
			`Database: "fixture-workflow-db"`,
			`crosstable.EnvironmentIndex{Host: searchDb.CrossTables()}`,
		} {
			if !strings.Contains(wText, want) {
				t.Errorf("Go search worker main.go missing %q:\n%s", want, wText)
			}
		}
	})

	t.Run("deduplicates when search database is API database", func(t *testing.T) {
		in := newInput(&servergen.EnvironmentSearchInput{
			Database: "fixture-workflow-db",
			Sources:  []string{"fixture-workflow-db"},
		})
		in.Dir = filepath.Join(repoRoot, "dist", "server", "app", "same-db")
		s, err := servergen.Plan(in)
		if err != nil {
			t.Fatal(err)
		}
		if len(s.Databases) != 1 {
			t.Fatalf("expected 1 deduplicated database, got %d", len(s.Databases))
		}
		if err := servergen.Write(s, in.Dir); err != nil {
			t.Fatal(err)
		}
		mainBytes, err := os.ReadFile(filepath.Join(in.Dir, servergen.MainFile))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(mainBytes), "stackconfig.LoadDatabaseFrom(") {
			t.Errorf("deduplicated search DB should reuse API DB without LoadDatabase:\n%s", mainBytes)
		}
	})
}

func TestTypeScriptEnvironmentSearchWiring(t *testing.T) {
	newInput := func(workers bool, envSearch *servergen.EnvironmentSearchInput) servergen.TypeScriptInput {
		n := naming.Default()
		output := &tsrestgen.APIOutput{
			SchemaName:   "east-api",
			PackageName:  n.NpmAPIPackage("east-api"),
			HasEnvConfig: true,
			Deps: tsrestgen.DepsInfo{
				Database:             "east-db",
				DatabaseTypesPackage: n.NpmTypesPackage("east-db"),
				Routes: tsrestgen.DepsRoutes{
					Search:            true,
					SearchEnvironment: true,
				},
			},
			Workers: []tsrestgen.WorkerInfo{{
				Name:        "Index",
				Queue:       "SearchIndexing",
				Concurrency: 2,
				Runtime:     tsrestgen.WorkerSearch,
			}},
		}
		config := &envgen.ConfigOutput{
			SchemaName: "east-api",
			Derived: []envgen.DerivedField{{
				Key:     "EAST_DB_DATABASE",
				GoName:  "EastDbDatabase",
				Kind:    ir.EdgeSQL,
				Service: "east-db",
			}},
		}
		return servergen.TypeScriptInput{
			Stack:             "env-stack",
			Server:            "east-api",
			Dir:               t.TempDir(),
			Workers:           workers,
			EnvironmentSearch: envSearch,
			APIs: []servergen.TypeScriptAPIInput{{
				Output:         output,
				Routes:         &apigen.APIOutput{SchemaName: "east-api"},
				Config:         config,
				Implementation: servergen.TypeScriptImplementation{Package: "@schemas/east-api-impl"},
			}},
		}
	}

	t.Run("bun and workers server and search worker", func(t *testing.T) {
		env := &servergen.EnvironmentSearchInput{
			Database: "search-db",
			Sources:  []string{"east-db", "west-db"},
		}
		in := newInput(true, env)
		s, err := servergen.PlanTypeScript(in)
		if err != nil {
			t.Fatal(err)
		}
		if len(s.Databases) != 2 {
			t.Fatalf("expected 2 TS databases, got %d", len(s.Databases))
		}
		if err := servergen.WriteTypeScript(s, in.Dir); err != nil {
			t.Fatal(err)
		}
		for _, file := range []string{servergen.TypeScriptMainFile, servergen.TypeScriptFetchFile} {
			raw, err := os.ReadFile(filepath.Join(in.Dir, file))
			if err != nil {
				t.Fatalf("read %s: %v", file, err)
			}
			text := string(raw)
			for _, want := range []string{
				`environmentSearch as searchDbEnvironmentSearch`,
				`eastDbOrm`,
				`westDbOrm`,
				`'east-db': eastDbOrm`,
				`'west-db': westDbOrm`,
				`environmentSearch: environmentSearch`,
			} {
				if !strings.Contains(text, want) {
					t.Errorf("TS server %s missing %q:\n%s", file, want, text)
				}
			}
		}

		// Worker (Bun worker.ts + Workers drain.ts).
		wIn := newInput(true, env)
		wIn.Server = "east-api-index"
		wIn.Worker = &servergen.WorkerInput{Name: "Index"}
		w, err := servergen.PlanTypeScript(wIn)
		if err != nil {
			t.Fatal(err)
		}
		if err := servergen.WriteTypeScript(w, wIn.Dir); err != nil {
			t.Fatal(err)
		}
		for _, file := range []string{servergen.TypeScriptMainFile, servergen.TypeScriptDrainFile} {
			raw, err := os.ReadFile(filepath.Join(wIn.Dir, file))
			if err != nil {
				t.Fatalf("read worker %s: %v", file, err)
			}
			text := string(raw)
			for _, want := range []string{
				`environmentSearchCopy`,
				`database: 'east-db'`,
				`searchDbEnvironmentSearch`,
			} {
				if !strings.Contains(text, want) {
					t.Errorf("TS search worker %s missing %q:\n%s", file, want, text)
				}
			}
		}
	})

	t.Run("deduplicates when search database is API database", func(t *testing.T) {
		in := newInput(false, &servergen.EnvironmentSearchInput{
			Database: "east-db",
			Sources:  []string{"east-db"},
		})
		s, err := servergen.PlanTypeScript(in)
		if err != nil {
			t.Fatal(err)
		}
		if len(s.Databases) != 1 {
			t.Fatalf("expected 1 deduplicated TS database, got %d", len(s.Databases))
		}
	})
}

func TestRustEnvironmentSearchWiring(t *testing.T) {
	rustfmt, _ := exec.LookPath("rustfmt")
	repoRoot := testpaths.TempDir(t)
	n := naming.Default()

	newInput := func(envSearch *servergen.EnvironmentSearchInput) servergen.RustInput {
		apiOut := &rustrestgen.APIOutput{
			APIOutputBase: rustapigen.APIOutputBase{
				SchemaName: "east-api",
				CrateName:  n.RustAPICrate("east-api"),
			},
			HasEnvConfig: true,
			Deps: &rustrestgen.DepsInfo{
				Database:           "east-db",
				DatabaseTypesCrate: n.RustTypesCrate("east-db"),
				Wiring: &rustrestgen.DepsWiring{
					Search:            []rustrestgen.SearchQueue{{Queue: "SearchIndexing", Const: "SEARCH_INDEXING_QUEUE"}},
					SearchEnvironment: true,
				},
			},
			RuntimeWorkers: []rustrestgen.WorkerInfo{{
				Name:        "Index",
				Queue:       "SearchIndexing",
				QueueConst:  "SEARCH_INDEXING_QUEUE",
				Concurrency: 2,
				Runtime:     rustrestgen.RuntimeSearch,
			}},
		}
		cfg := &envgen.ConfigOutput{
			SchemaName: "east-api",
			Derived: []envgen.DerivedField{{
				Key:     "EAST_DB_DATABASE",
				GoName:  "EastDbDatabase",
				Kind:    ir.EdgeSQL,
				Service: "east-db",
			}},
		}
		outRoot := filepath.Join(repoRoot, "dist")
		return servergen.RustInput{
			Stack:              "env-stack",
			Server:             "east-api",
			Dir:                filepath.Join(outRoot, "server", "env-stack", "east-api"),
			OutputRoot:         outRoot,
			RepositoryRoot:     repoRoot,
			ImplementationRoot: repoRoot,
			Naming:             n,
			Paths: naming.LocalPaths{
				HTTPRuntimeRust: filepath.Join(repoRoot, "runtime", "http", "rust"),
			},
			DatabaseTypesDirs: map[string]string{
				"search-db": filepath.Join(outRoot, "types", "rust", "search-db"),
				"east-db":   filepath.Join(outRoot, "types", "rust", "east-db"),
				"west-db":   filepath.Join(outRoot, "types", "rust", "west-db"),
			},
			EnvironmentSearch: envSearch,
			APIs: []servergen.RustAPIInput{{
				Output: apiOut,
				Routes: &apigen.APIOutput{SchemaName: "east-api"},
				Config: cfg,
				Dir:    filepath.Join(outRoot, "api", "east-api"),
				Implementation: servergen.RustImplementation{
					Dir:   filepath.Join(repoRoot, "rust", "east-api"),
					Crate: "east-api-implementation",
					Lib:   "east_api_implementation",
				},
			}},
		}
	}

	t.Run("separate search database server and worker", func(t *testing.T) {
		env := &servergen.EnvironmentSearchInput{
			Database: "search-db",
			Sources:  []string{"east-db", "west-db"},
		}
		in := newInput(env)
		s, err := servergen.PlanRust(in)
		if err != nil {
			t.Fatal(err)
		}
		if len(s.Databases) != 2 {
			t.Fatalf("expected 2 Rust databases, got %d", len(s.Databases))
		}
		if err := servergen.WriteRust(s, in.Dir); err != nil {
			t.Fatal(err)
		}
		mainPath := filepath.Join(in.Dir, servergen.RustMainFile)
		mainBytes, err := os.ReadFile(mainPath)
		if err != nil {
			t.Fatal(err)
		}
		mainText := string(mainBytes)
		for _, want := range []string{
			`stackconfig::load_database("SEARCH_DB_DATABASE")`,
			`.with_environment_search(`,
			`"east-db"`,
			`"west-db"`,
			`search_db_types::orm::postgres::tables(search_db_pool.clone())`,
			`east_db_types::orm::postgres_definition()?`,
			`west_db_types::orm::postgres_definition()?`,
		} {
			if !strings.Contains(mainText, want) {
				t.Errorf("Rust server main.rs missing %q:\n%s", want, mainText)
			}
		}
		if rustfmt != "" {
			cmd := exec.Command(rustfmt, "--edition", "2021", "--check", mainPath)
			if raw, err := cmd.CombinedOutput(); err != nil {
				t.Errorf("rustfmt --check failed on Rust server main.rs: %v\n%s\n%s", err, raw, mainText)
			}
		}

		// Worker crate.
		wIn := newInput(env)
		wIn.Server = "east-api-index"
		wIn.Dir = filepath.Join(wIn.OutputRoot, "server", "env-stack", "east-api-index")
		wIn.Worker = &servergen.WorkerInput{Name: "Index"}
		w, err := servergen.PlanRust(wIn)
		if err != nil {
			t.Fatal(err)
		}
		if err := servergen.WriteRust(w, wIn.Dir); err != nil {
			t.Fatal(err)
		}
		wPath := filepath.Join(wIn.Dir, servergen.RustMainFile)
		wBytes, err := os.ReadFile(wPath)
		if err != nil {
			t.Fatal(err)
		}
		wText := string(wBytes)
		for _, want := range []string{
			`stackconfig::load_database("SEARCH_DB_DATABASE")`,
			`.with_environment_search(`,
			`search_db_types::orm::postgres::tables(search_db_pool.clone())`,
			`.run_search_indexing(`,
		} {
			if !strings.Contains(wText, want) {
				t.Errorf("Rust search worker main.rs missing %q:\n%s", want, wText)
			}
		}
		if rustfmt != "" {
			cmd := exec.Command(rustfmt, "--edition", "2021", "--check", wPath)
			if raw, err := cmd.CombinedOutput(); err != nil {
				t.Errorf("rustfmt --check failed on Rust search worker main.rs: %v\n%s\n%s", err, raw, wText)
			}
		}
	})

	t.Run("deduplicates when search database is API database", func(t *testing.T) {
		in := newInput(&servergen.EnvironmentSearchInput{
			Database: "east-db",
			Sources:  []string{"east-db"},
		})
		s, err := servergen.PlanRust(in)
		if err != nil {
			t.Fatal(err)
		}
		if len(s.Databases) != 1 {
			t.Fatalf("expected 1 deduplicated Rust database, got %d", len(s.Databases))
		}
		if err := servergen.WriteRust(s, in.Dir); err != nil {
			t.Fatal(err)
		}
		mainBytes, err := os.ReadFile(filepath.Join(in.Dir, servergen.RustMainFile))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(mainBytes), "stackconfig::load_database(") {
			t.Errorf("deduplicated search DB should reuse API DB pool:\n%s", mainBytes)
		}
	})
}
