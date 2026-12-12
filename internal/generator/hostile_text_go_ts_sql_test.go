package generator

import (
	"bytes"
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	"github.com/parable-work/superschematic/internal/loader/schemaconfig"
	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
)

// hostileGoBuildGaps are generated Go modules the Go check leaves out, with
// why: a gap of the generator that no schema text causes, which the same
// fixture shows unmutated.
var hostileGoBuildGaps = map[string]string{
	"api/fixture-env-python": "its config.go calls types.ParseGenericProbability, which the types module does not declare",
}

// hostileSQLTables are the @table names hostileSQLNames gives the DB
// tables, in order: reserved words and mixed case, which every statement
// must quote, and nothing else a schema may hold (verify refuses any name
// that is not an identifier, #1223). A table past the list takes "Mixed"
// and its type's name.
var hostileSQLTables = []string{"order", "User", "select", "Group", "table", "From", "where"}

// hostileSQLNames gives schema's DB tables, base classes aside, the names of hostileSQLTables
// and their fields @column names of "Q" and the field's name, mixed case,
// in place of the free text hostilize writes there, which verify would
// refuse; and drops each NUL from the enum wire values and defaults of a
// DB schema, which verify refuses too (no PostgreSQL text holds one).
func hostileSQLNames(schema *ir.Schema) {
	i := 0
	bases := codegen.BaseTypeNames(schema)
	for _, name := range sortedKeys(schema.Types) {
		td := schema.Types[name]
		if td.Role != ir.RoleDBTable || td.JsonField || bases[name] {
			// hostilize names a base class's table too, which has none.
			td.SQLName = ""
			continue
		}
		td.SQLName = "Mixed" + td.Name
		if i < len(hostileSQLTables) {
			td.SQLName = hostileSQLTables[i]
		}
		i++
		for _, fd := range td.Fields {
			if fd != nil && !fd.TypeRef.IsArray {
				fd.SQLName = "Q" + fd.Name
			}
		}
	}
	if schema.Kind != ir.SchemaKindDB {
		return
	}
	for _, e := range schema.Enums {
		for i := range e.Values {
			e.Values[i].SerializedAs = strings.ReplaceAll(e.Values[i].SerializedAs, "\x00", "")
		}
	}
	for _, td := range schema.Types {
		for _, fd := range td.Fields {
			if fd != nil && fd.Default != nil {
				*fd.Default = strings.ReplaceAll(*fd.Default, "\x00", "")
			}
		}
	}
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}

// TestGoTypeScriptAndSQLCarryHostileSchemaText generates, from the
// fixtures TestRustAndPythonCarryHostileSchemaText mutates (hostilizeSchema),
// mutated the same way, the Go types, ORM, SDK and API, the TypeScript
// types, SDK and API, and the SQL of the database, once with a Go API and
// once with a TypeScript one, and checks each language holds the text
// (#1223): every generated Go module builds (go vet), every TypeScript
// file parses (Bun's transpiler), and the SQLite DDL applies to SQLite.
// The text must come back as itself: each enum wire value is a string
// literal of the service's Go types and a value of its TypeScript enums,
// each hostile default a literal of its Go types or API,
// each hostile @rest path a literal of its Go API and SDK, and each table
// and column of the DDL is named as @table and @column name it. The table
// and column names are those a schema may hold that need quoting
// (hostileSQLNames). It runs outside -short; the TypeScript and SQLite
// checks skip without bun or sqlite3.
func TestGoTypeScriptAndSQLCarryHostileSchemaText(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the hostile-text builds in -short mode")
	}
	for _, api := range []string{APILanguageGo, APILanguageTypeScript} {
		t.Run(strings.ToLower(api), func(t *testing.T) {
			root := testpaths.TempDir(t)
			schemas := generateHostileGoTypeScriptSQL(t, root, api)
			checkHostileTypeScript(t, root, schemas)
			if api == APILanguageGo {
				checkHostileGo(t, root, schemas)
				checkHostileSQLite(t, root, schemas)
			}
		})
	}
}

// generateHostileGoTypeScriptSQL runs each fixture, mutated, into root,
// with the Go and TypeScript types and SDKs, the database's SQL for SQLite
// and Postgres, and an API in language api. It returns the mutated
// schemas by service. A service is loaded and mutated once, so the
// schema an API reads as a dependency is the one its database's run wrote.
func generateHostileGoTypeScriptSQL(t *testing.T, root, api string) map[string]*ir.Schema {
	t.Helper()
	clock := codegen.FixedClock(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))
	languages := map[string]any{
		"go":         map[string]any{"enabled": true},
		"typescript": map[string]any{"enabled": true},
	}
	schemas := map[string]*ir.Schema{}
	configs := map[string]*schemaconfig.SchemaConfig{}
	load := func(service string) (*ir.Schema, error) {
		if schema, ok := schemas[service]; ok {
			return schema, nil
		}
		schema, cfg, err := loader.LoadServiceWithConfig(filepath.Join(tsFixtures, service))
		if err != nil {
			return nil, err
		}
		hostilizeSchema(schema)
		hostileSQLNames(schema)
		cfg.Outputs = map[string]any{"types": languages}
		if schema.Kind == ir.SchemaKindDB {
			cfg.Outputs["sql"] = map[string]any{"dialects": []any{"sqlite", "postgres"}}
		}
		if len(schema.OperationSets) > 0 {
			cfg.Outputs["sdk"] = languages
			cfg.Outputs["api"] = map[string]any{"enabled": true, "language": api}
			manualEncryptedOperations(schema)
		}
		schemas[service], configs[service] = schema, cfg
		return schema, nil
	}
	// fixture-db is fixture-api's database, whose ORM the Go API imports.
	for _, service := range []string{"fixture-db", "fixture-general", "fixture-api", "fixture-env-python", "fixture-mcp", "fixture-tracker-db", "fixture-tracker-api"} {
		schema, err := load(service)
		if err != nil {
			t.Fatalf("load %s: %v", service, err)
		}
		if _, err := Run(schema, configs[service], Options{
			OutputRoot: root, Naming: naming.Default(), Paths: testpaths.Local(t), Clock: clock,
			LoadDependency: load,
			DependencyConfig: func(name string) (*schemaconfig.SchemaConfig, bool) {
				if _, err := load(name); err != nil {
					return nil, false
				}
				return configs[name], true
			},
		}); err != nil {
			t.Errorf("run %s: %v", service, err)
		}
	}
	return schemas
}

// wireValues are the wire values of schema's enums.
func wireValues(schema *ir.Schema) []string {
	var values []string
	for _, name := range sortedKeys(schema.Enums) {
		for _, v := range schema.Enums[name].Values {
			values = append(values, v.Serialized())
		}
	}
	return values
}

// hostileDefaults are the defaults of schema's fields and operations'
// arguments that hold hostile text (hostilizeSchema).
func hostileDefaults(schema *ir.Schema) []string {
	var values []string
	add := func(def *string) {
		if def != nil && strings.Contains(*def, hostileSentinel) {
			values = append(values, *def)
		}
	}
	for _, name := range sortedKeys(schema.Types) {
		for _, fd := range schema.Types[name].Fields {
			if fd != nil {
				add(fd.Default)
			}
		}
	}
	for _, set := range schema.OperationSets {
		for _, op := range set.Operations {
			for _, arg := range op.Arguments {
				if arg != nil {
					add(arg.Default)
				}
			}
		}
	}
	return values
}

// hostileRestPaths reports whether schema declares a @rest path, to which
// hostilize adds hostilePathSegment.
func hostileRestPaths(schema *ir.Schema) bool {
	for _, set := range schema.OperationSets {
		for _, op := range set.Operations {
			if op != nil && strings.Contains(op.RestPath, hostilePathSegment) {
				return true
			}
		}
	}
	return false
}

// checkHostileGo vets every generated Go module under root, and reads the
// string literals of each service's Go types, API and SDK back.
func checkHostileGo(t *testing.T, root string, schemas map[string]*ir.Schema) {
	t.Helper()
	var modules []string
	if err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && d.Name() == "node_modules" {
			return filepath.SkipDir
		}
		if !d.IsDir() && d.Name() == "go.mod" {
			modules = append(modules, filepath.Dir(path))
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(modules) == 0 {
		t.Fatal("generated no Go module")
	}
	env := append(os.Environ(), "CGO_LDFLAGS="+archiveLDFlags(t))
	for _, dir := range modules {
		rel, _ := filepath.Rel(root, dir)
		if why, ok := hostileGoBuildGaps[filepath.ToSlash(rel)]; ok {
			t.Logf("not built: %s: %s", rel, why)
			continue
		}
		for _, args := range [][]string{{"mod", "tidy"}, {"vet", "./..."}} {
			cmd := exec.Command("go", args...)
			cmd.Dir, cmd.Env = dir, env
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Errorf("go %s in %s: %v\n%s", strings.Join(args, " "), rel, err, firstLines(string(out), 30))
				break
			}
		}
	}
	for service, schema := range schemas {
		literals := goStringLiterals(t, filepath.Join(root, "types", "go", service))
		for _, value := range wireValues(schema) {
			if !literals[value] {
				t.Errorf("types/go/%s holds no Go string literal of the wire value %q", service, value)
			}
		}
		for literal := range goStringLiterals(t, filepath.Join(root, "api", service)) {
			literals[literal] = true
		}
		for _, value := range hostileDefaults(schema) {
			if !literals[value] {
				t.Errorf("types/go/%s and api/%s hold no Go string literal of the default %q", service, service, value)
			}
		}
		if !hostileRestPaths(schema) {
			continue
		}
		for _, dir := range []string{filepath.Join("api", service), filepath.Join("sdk", "go", service)} {
			found := false
			for literal := range goStringLiterals(t, filepath.Join(root, dir)) {
				found = found || strings.Contains(literal, hostilePathSegment)
			}
			if !found {
				t.Errorf("%s holds no Go string literal of a route path that holds %q", dir, hostilePathSegment)
			}
		}
	}
}

// goStringLiterals is the value of every string literal of the Go files
// under dir.
func goStringLiterals(t *testing.T, dir string) map[string]bool {
	t.Helper()
	literals := map[string]bool{}
	if _, err := os.Stat(dir); os.IsNotExist(err) {
		return literals
	}
	fset := token.NewFileSet()
	if err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || filepath.Ext(path) != ".go" {
			return err
		}
		file, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		ast.Inspect(file, func(n ast.Node) bool {
			if lit, ok := n.(*ast.BasicLit); ok && lit.Kind == token.STRING {
				if value, err := strconv.Unquote(lit.Value); err == nil {
					literals[value] = true
				}
			}
			return true
		})
		return nil
	}); err != nil {
		t.Fatalf("read the Go literals under %s: %v", dir, err)
	}
	return literals
}

// hostileTypeScriptCheck parses each file it is given with Bun's
// transpiler, then imports each types/enums.ts module it is given after
// "--" and prints the values of its enums, by module, as JSON.
const hostileTypeScriptCheck = `const transpiler = new Bun.Transpiler({ loader: 'ts' });
const args = process.argv.slice(2);
const split = args.indexOf('--');
let failed = 0;
for (const path of args.slice(0, split)) {
  try {
    transpiler.scan(await Bun.file(path).text());
  } catch (error) {
    failed++;
    console.error(path + ': ' + String(error));
  }
}
const values = {};
for (const path of args.slice(split + 1)) {
  values[path] = [];
  for (const exported of Object.values(await import(path))) {
    if (exported && typeof exported === 'object') {
      values[path].push(...Object.values(exported).filter((value) => typeof value === 'string'));
    }
  }
}
console.log(JSON.stringify(values));
process.exit(failed ? 1 : 0);
`

// checkHostileTypeScript parses every generated TypeScript file under root
// and reads each service's enum values back from its types/enums.ts.
func checkHostileTypeScript(t *testing.T, root string, schemas map[string]*ir.Schema) {
	t.Helper()
	bun, err := exec.LookPath("bun")
	if err != nil {
		testpaths.RequireOrSkipTS(t, "bun not available for the TypeScript parse")
		return
	}
	var files []string
	if err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && d.Name() == "node_modules" {
			return filepath.SkipDir
		}
		if !d.IsDir() && strings.HasSuffix(path, ".ts") {
			files = append(files, path)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(files) == 0 {
		t.Fatal("generated no TypeScript file")
	}
	enums := map[string]string{}
	for service := range schemas {
		path := filepath.Join(root, "types", "typescript", service, "types", "enums.ts")
		if _, err := os.Stat(path); err == nil {
			enums[service] = path
		}
	}
	script := filepath.Join(t.TempDir(), "check.ts")
	if err := os.WriteFile(script, []byte(hostileTypeScriptCheck), 0o644); err != nil {
		t.Fatal(err)
	}
	args := append([]string{"run", script}, files...)
	args = append(args, "--")
	for _, path := range enums {
		args = append(args, path)
	}
	cmd := exec.Command(bun, args...)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Errorf("bun does not parse the generated TypeScript: %v\n%s", err, firstLines(stderr.String(), 40))
	}
	var values map[string][]string
	if err := json.Unmarshal(out, &values); err != nil {
		t.Fatalf("read the TypeScript enums' values: %v\n%s%s", err, out, stderr.String())
	}
	for service, path := range enums {
		for _, value := range wireValues(schemas[service]) {
			if !slices.Contains(values[path], value) {
				t.Errorf("types/typescript/%s/types/enums.ts has no enum value %q", service, value)
			}
		}
	}
}

// checkHostileSQLite applies each database's SQLite DDL to an empty
// SQLite file, and reads its tables and their columns back. The Postgres
// DDL is not applied, but it must hold what a PostgreSQL text holds: no
// NUL, and valid UTF-8.
func checkHostileSQLite(t *testing.T, root string, schemas map[string]*ir.Schema) {
	t.Helper()
	for service, schema := range schemas {
		if schema.Kind != ir.SchemaKindDB {
			continue
		}
		ddl, err := os.ReadFile(filepath.Join(root, "sql", service, "create.sql"))
		switch {
		case err != nil:
			t.Errorf("%s: %v", service, err)
		case bytes.IndexByte(ddl, 0) >= 0:
			t.Errorf("%s's Postgres DDL holds a NUL, which PostgreSQL refuses", service)
		case !utf8.Valid(ddl):
			t.Errorf("%s's Postgres DDL is not valid UTF-8, which PostgreSQL refuses", service)
		}
	}
	sqlite3, err := exec.LookPath("sqlite3")
	if err != nil {
		t.Log("sqlite3 not available: the SQLite DDL is not applied")
		return
	}
	for service, schema := range schemas {
		if schema.Kind != ir.SchemaKindDB {
			continue
		}
		ddl, err := os.ReadFile(filepath.Join(root, "sql", service, "sqlite", "create.sql"))
		if err != nil {
			t.Errorf("%s: %v", service, err)
			continue
		}
		db := filepath.Join(t.TempDir(), service+".db")
		apply := exec.Command(sqlite3, "-bail", db)
		apply.Stdin = strings.NewReader(string(ddl))
		if out, err := apply.CombinedOutput(); err != nil {
			t.Errorf("sqlite3 does not apply %s's DDL: %v\n%s", service, err, firstLines(string(out), 20))
			continue
		}
		out, err := exec.Command(sqlite3, "-json", db, "SELECT m.name AS tbl, p.name AS col FROM sqlite_master m JOIN pragma_table_info(m.name) p WHERE m.type = 'table'").Output()
		if err != nil {
			t.Errorf("read %s's tables: %v", service, err)
			continue
		}
		var rows []struct{ Tbl, Col string }
		if err := json.Unmarshal(out, &rows); err != nil {
			t.Fatalf("read %s's tables: %v\n%s", service, err, out)
		}
		columns := map[string]map[string]bool{}
		for _, row := range rows {
			if columns[row.Tbl] == nil {
				columns[row.Tbl] = map[string]bool{}
			}
			columns[row.Tbl][row.Col] = true
		}
		for _, name := range sortedKeys(schema.Types) {
			td := schema.Types[name]
			if td.SQLName == "" {
				continue
			}
			table := sqlutil.TableName(td)
			if columns[table] == nil {
				t.Errorf("%s: the SQLite DDL makes no table %q, %s's", service, table, td.Name)
				continue
			}
			for _, fd := range td.Fields {
				if fd == nil || fd.SQLName == "" || fd.TypeRef.IsArray || sqlutil.IsTableRelation(schema, fd) {
					continue
				}
				if column := sqlutil.ColumnNameIn(schema, fd); !columns[table][column] {
					t.Errorf("%s: table %q has no column %q, %s.%s's", service, table, column, td.Name, fd.Name)
				}
			}
		}
	}
}
