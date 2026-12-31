package sqlmigrate

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/sqlgen"
	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	"github.com/parable-work/superschematic/internal/pgtest"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
)

// TestConvergenceOnPostgres applies plans to a real Postgres and checks
// that they converge (D27, Testing): for each plan case (A, B), create.sql
// of A, then rows seeded into it, then the plan from A to B, leaves the
// same catalog as create.sql of B, and the seeded rows are still there
// unless a step deleted them; for each plan case with contract steps,
// create.sql of A, the rows and the plan's expand steps leave the catalog
// of the plan from an empty database to the plan's expandedModel (D27,
// amended); for every fixture, the plan from an empty database leaves the
// same catalog as its create.sql, and the primary key and unique
// constraints have the names the model gives them; and the runner's
// vectors, applied in order, a plan the next one supersedes up to its
// contract, leave the catalog of their last version's create.sql.
//
// The checks live in testdata/pgconverge, a module of its own, so the
// Postgres driver stays out of this module. Set
// SUPERSCHEMATIC_SQLGEN_TEST_DATABASE_URL to a URL whose role may create
// databases; the test creates and drops its own.
func TestConvergenceOnPostgres(t *testing.T) {
	dsn := os.Getenv("SUPERSCHEMATIC_SQLGEN_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set SUPERSCHEMATIC_SQLGEN_TEST_DATABASE_URL to apply the plans to Postgres")
	}
	cases := t.TempDir()
	for _, pc := range planCases {
		if pc.noConverge != "" {
			t.Logf("%s: not applied: %s", pc.name, pc.noConverge)
			continue
		}
		if plan := writePlanCase(t, filepath.Join(cases, pc.name), pc); plan.Expanded != "" {
			fromSchema, _, fromOpts, _ := pc.versions(t)
			writeExpandedCase(t, filepath.Join(cases, "expanded-"+pc.name), pc, plan, createSQL(t, fromSchema, fromOpts), postgresSeeds)
		}
	}
	for _, dir := range modelFixtures {
		if dir == vectorsFixture {
			continue
		}
		schema, err := loader.LoadService(dir)
		if err != nil {
			t.Fatal(err)
		}
		writeEmptyCase(t, filepath.Join(cases, "empty-"+filepath.Base(dir)), schema, sqlgen.Options{SchemaName: filepath.Base(dir)})
	}
	writeEmptyCase(t, filepath.Join(cases, "empty-names"), namesSchema(), sqlgen.Options{SchemaName: "names"})
	// The runner's vectors, each case's plans one after another.
	for name, run := range planVectors(t) {
		if run.dialect != Postgres {
			continue
		}
		dir := filepath.Join(cases, "vectors-"+name)
		for i := range run.plans {
			writeJSON(t, filepath.Join(dir, fmt.Sprintf("plan-%02d.json", i+1)), run.applied(i))
		}
		writeFile(t, filepath.Join(dir, "to.sql"), []byte(createSQL(t, run.schema, sqlgen.Options{SchemaName: "ledger-db"})))
	}

	module := t.TempDir()
	if err := os.CopyFS(module, os.DirFS(filepath.Join("testdata", "pgconverge"))); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("go", "test", "-count=1", "-v", "-run", "^TestConvergence$", "./...")
	cmd.Dir = module
	cmd.Env = append(os.Environ(), "GOFLAGS=-mod=readonly", "PGCONVERGE_DATABASE_URL="+dsn, "PGCONVERGE_CASES="+cases)
	out, err := cmd.CombinedOutput()
	t.Logf("pgconverge:\n%s", out)
	if err != nil {
		t.Fatalf("pgconverge failed: %v", err)
	}
	if !strings.Contains(string(out), "--- PASS: TestConvergence") {
		t.Fatal("pgconverge did not run TestConvergence")
	}
}

// TestVectorPlansOnPostgres applies the vector plan cases (D84), which the
// convergence Postgres cannot (noPgvector), to the Postgres with pgvector
// that pgtest.VectorDatabaseURL names, as TestConvergenceOnPostgres applies
// the others: each from create.sql of the previous version, with its rows,
// to create.sql of the new one; and fixture-vectors-db's plan from an empty
// database.
func TestVectorPlansOnPostgres(t *testing.T) {
	dsn := pgtest.VectorDatabaseURL(t)
	cases := t.TempDir()
	applied := 0
	for _, pc := range planCases {
		if pc.noConverge != noPgvector {
			continue
		}
		if plan := writePlanCase(t, filepath.Join(cases, pc.name), pc); plan.Expanded != "" {
			fromSchema, _, fromOpts, _ := pc.versions(t)
			writeExpandedCase(t, filepath.Join(cases, "expanded-"+pc.name), pc, plan, createSQL(t, fromSchema, fromOpts), postgresSeeds)
		}
		applied++
	}
	if applied == 0 {
		t.Fatal("no plan case is a vector case")
	}
	schema, err := loader.LoadService(vectorsFixture)
	if err != nil {
		t.Fatal(err)
	}
	writeEmptyCase(t, filepath.Join(cases, "empty-"+filepath.Base(vectorsFixture)), schema, sqlgen.Options{SchemaName: filepath.Base(vectorsFixture)})
	module := t.TempDir()
	if err := os.CopyFS(module, os.DirFS(filepath.Join("testdata", "pgconverge"))); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("go", "test", "-count=1", "-v", "-run", "^TestConvergence$", "./...")
	cmd.Dir = module
	cmd.Env = append(os.Environ(), "GOFLAGS=-mod=readonly", "PGCONVERGE_DATABASE_URL="+dsn, "PGCONVERGE_CASES="+cases)
	out, err := cmd.CombinedOutput()
	t.Logf("pgconverge:\n%s", out)
	if err != nil {
		t.Fatalf("pgconverge failed: %v", err)
	}
	if !strings.Contains(string(out), "--- PASS: TestConvergence") {
		t.Fatal("pgconverge did not run TestConvergence")
	}
}

// createSQL renders create.sql for a schema, or "" when it has no tables.
func createSQL(t *testing.T, schema *ir.Schema, opts sqlgen.Options) string {
	t.Helper()
	out, err := sqlgen.Generate(schema, opts)
	if err != nil {
		t.Fatal(err)
	}
	if out == nil {
		return ""
	}
	dir := t.TempDir()
	if err := sqlgen.WriteDDL(out, dir); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(dir, "create.sql"))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func writeFile(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func writeJSON(t *testing.T, path string, v any) {
	t.Helper()
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, path, b)
}

// writePlanCase writes one plan case for pgconverge: both create.sql files,
// the plan, and, unless the plan fails on any row, rows to seed and the
// checks that they survive. It returns the plan.
func writePlanCase(t *testing.T, dir string, pc planCase) *Plan {
	fromSchema, toSchema, fromOpts, toOpts := pc.versions(t)
	plan := pc.plan(t)
	writeJSON(t, filepath.Join(dir, "plan.json"), plan)
	writeFile(t, filepath.Join(dir, "to.sql"), []byte(createSQL(t, toSchema, toOpts)))
	if pc.fromEmpty {
		return plan
	}
	writeFile(t, filepath.Join(dir, "from.sql"), []byte(createSQL(t, fromSchema, fromOpts)))
	if pc.noSeed != "" {
		t.Logf("%s: no rows seeded: %s", pc.name, pc.noSeed)
		return plan
	}
	from, to := pc.models(t)
	r, err := resolveRenames(from, to, pc.renames)
	if err != nil {
		t.Fatal(err)
	}
	seed, checks := seedRows(t, from, to, r, postgresSeeds)
	t.Logf("%s: %d rows seeded, %d checks", pc.name, strings.Count(seed, "INSERT"), len(checks))
	writeFile(t, filepath.Join(dir, "seed.sql"), []byte(seed))
	writeJSON(t, filepath.Join(dir, "checks.json"), checks)
	writeExtraRows(t, dir, pc.rows)
	return plan
}

// writeEmptyCase writes the plan from an empty database to a schema's
// model, with the names of its primary key and unique constraints.
func writeEmptyCase(t *testing.T, dir string, schema *ir.Schema, opts sqlgen.Options) {
	model, err := BuildModel(schema, opts, Postgres)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := Diff(nil, model, Options{})
	if err != nil {
		t.Fatal(err)
	}
	writeJSON(t, filepath.Join(dir, "plan.json"), plan)
	writeFile(t, filepath.Join(dir, "to.sql"), []byte(createSQL(t, schema, opts)))
	type name struct {
		Table string `json:"table"`
		Name  string `json:"name"`
	}
	var names []name
	for _, table := range model.Tables {
		if table.PrimaryKey != nil {
			names = append(names, name{table.Name, table.PrimaryKey.Name})
		}
		for _, u := range table.Uniques {
			names = append(names, name{table.Name, u.Name})
		}
	}
	writeJSON(t, filepath.Join(dir, "constraints.json"), names)
}

type seedCheck struct {
	Name string `json:"name"`
	SQL  string `json:"sql"`
}

// seeds is how a dialect seeds rows: value is a literal for a column, or
// false for a column whose type it has none for, checked the literal of a
// column for a value that passes the column's check (D83), and same
// compares a column with a literal, true when both are null.
type seeds struct {
	value       func(col *Column, n, i int) (string, bool)
	checked     func(col *Column, raw string, number bool) string
	checkedList func(col *Column, items []string, number bool) string
	same        string
}

var postgresSeeds = seeds{
	value:   func(col *Column, n, i int) (string, bool) { return seedValue(col.Type, n, i) },
	checked: func(col *Column, raw string, _ bool) string { return literal(raw) + "::" + col.Type },
	checkedList: func(col *Column, items []string, number bool) string {
		if len(items) == 0 {
			return "'{}'::" + col.Type
		}
		if number {
			return literal("{"+strings.Join(items, ",")+"}") + "::" + col.Type
		}
		quoted := make([]string, len(items))
		for i, item := range items {
			esc := strings.ReplaceAll(strings.ReplaceAll(item, `\`, `\\`), `"`, `\"`)
			quoted[i] = `"` + esc + `"`
		}
		return literal("{"+strings.Join(quoted, ",")+"}") + "::" + col.Type
	},
	same: "IS NOT DISTINCT FROM",
}

// accessColumns are the columns an @audience adds, which a seeded row
// leaves to their defaults and to the triggers that resolve them.
var accessColumns = func() map[string]bool {
	columns := map[string]bool{}
	for _, field := range (&ir.AudienceDef{Levels: ir.AudienceLevels}).Fields() {
		columns[codegen.ToSnakeCase(field)] = true
	}
	return columns
}()

// checkedSeedValue returns a dialect literal for col that passes c, or false
// when c constrains nothing we need to synthesize.
func checkedSeedValue(col *Column, c *Check, dialect seeds) (string, bool) {
	if c == nil {
		return "", false
	}
	if c.JSON != "" {
		text := c.JSON.Empty()
		if c.ListMin != nil && *c.ListMin > 0 {
			text = "[1" + strings.Repeat(", 1", *c.ListMin-1) + "]"
		}
		return dialect.checked(col, text, false), true
	}
	if c.ListMin != nil || c.ListMax != nil || len(c.ElementsIn) > 0 {
		count := 0
		if c.ListMin != nil && *c.ListMin > 0 {
			count = *c.ListMin
		}
		isNum := col.Element == sqliteInteger || col.Element == sqliteReal || col.Element == sqliteNumeric ||
			(strings.HasSuffix(col.Type, "[]") && sqlutil.IsNumberType(col.Type))
		elem := "a"
		if len(c.ElementsIn) > 0 {
			elem = c.ElementsIn[0]
		} else if isNum {
			elem = "1"
		}
		items := make([]string, count)
		for i := range items {
			items[i] = elem
		}
		return dialect.checkedList(col, items, isNum), true
	}
	if raw, number, ok := checkedSeed(c); ok {
		return dialect.checked(col, raw, number), true
	}
	return "", false
}

// checkedSeed is the raw value of a column that passes c, whether it is a
// number, and whether c has one to give: an enum's first value, a number
// inside the bounds, text matching a pattern, or text as long as the bounds
// need.
func checkedSeed(c *Check) (string, bool, bool) {
	switch {
	case c == nil:
		return "", false, false
	case len(c.In) > 0:
		return c.In[0], false, true
	case c.Min != nil || c.Max != nil:
		for _, cand := range []float64{7, 0, 1} {
			if (c.Min == nil || cand >= *c.Min) && (c.Max == nil || cand <= *c.Max) {
				return strconv.FormatFloat(cand, 'f', -1, 64), true, true
			}
		}
		if c.Min != nil {
			return strconv.FormatFloat(*c.Min, 'f', -1, 64), true, true
		}
		return strconv.FormatFloat(*c.Max, 'f', -1, 64), true, true
	case c.Pattern != "":
		if re, err := regexp.Compile(c.Pattern); err == nil {
			cands := []string{"+1234567890", "UTC", "America/New_York", "0 * * * *", "ab", "abc", "AB-123", "USD", "US", "1.0.0", "2026", "2026-Q1", "a", "aa", "aaa", "#11223344"}
			if c.MinLength != nil && *c.MinLength > 0 {
				cands = append([]string{strings.Repeat("a", *c.MinLength)}, cands...)
			}
			for _, cand := range cands {
				if c.MinLength != nil && len(cand) < *c.MinLength {
					continue
				}
				if c.MaxLength != nil && len(cand) > *c.MaxLength {
					continue
				}
				if re.MatchString(cand) {
					return cand, false, true
				}
			}
		}
		if c.MinLength != nil {
			return strings.Repeat("a", *c.MinLength), false, true
		}
		return "", false, true
	case c.MinLength != nil:
		return strings.Repeat("a", *c.MinLength), false, true
	case c.MaxLength != nil:
		return "", false, true
	}
	return "", false, false
}

// seedRows inserts one row into every entity and join table of from, with
// a value in every column it can give one, and returns the checks that
// each row is still there after the plan, under the new names, with the
// values of the columns the plan keeps and does not retype, nor change a
// list's element of. A table that becomes versioned must have one history
// image per row.
func seedRows(t *testing.T, from, to *Model, r *renames, dialect seeds) (string, []seedCheck) {
	t.Helper()
	values := map[string]map[string]string{} // table -> literal of each column of its seeded row
	var order []*Table
	pending := map[string]*Table{}
	for _, table := range from.Tables {
		if table.Kind != TableHistory {
			pending[table.Name] = table
		}
	}
	for progress := true; progress; {
		progress = false
		names := make([]string, 0, len(pending))
		for name := range pending {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			table := pending[name]
			checkOf := func(column string) *Check {
				// The new model's check, which the plan holds the row to, else
				// the previous model's.
				if tt := tablesByName(to)[r.table(table.Name)]; tt != nil {
					for _, c := range tt.Checks {
						if c.Column == r.column(table.Name, column) {
							return c
						}
					}
				}
				for _, c := range table.Checks {
					if c.Column == column {
						return c
					}
				}
				return nil
			}
			linked := newlyLinked(table, to, r, values)
			row, ok := seedRow(table, len(order)+1, values, func(col *Column, n, i int) (string, bool) {
				if accessColumns[col.Name] {
					return "", false // its default, or what its trigger resolves
				}
				if v, ok := linked[col.Name]; ok {
					return v, true
				}
				if v, ok := checkedSeedValue(col, checkOf(col.Name), dialect); ok {
					return v, true
				}
				return dialect.value(col, n, i)
			})
			if !ok {
				continue
			}
			delete(pending, name)
			values[name] = row
			order = append(order, table)
			progress = true
		}
	}

	var sql strings.Builder
	var checks []seedCheck
	toTables := tablesByName(to)
	for _, table := range order {
		row := values[table.Name]
		var columns, literals []string
		for _, col := range table.Columns {
			if v, ok := row[col.Name]; ok {
				columns = append(columns, q(col.Name))
				literals = append(literals, v)
			}
		}
		fmt.Fprintf(&sql, "INSERT INTO %s (%s) VALUES (%s);\n", q(table.Name), strings.Join(columns, ", "), strings.Join(literals, ", "))

		tt := toTables[r.table(table.Name)]
		if tt == nil {
			continue
		}
		var conds []string
		for _, col := range table.Columns {
			v, ok := row[col.Name]
			newCol := columnNamed(tt, r.column(table.Name, col.Name))
			if !ok || newCol == nil || newCol.Type != col.Type || newCol.Element != col.Element {
				continue
			}
			column := q(newCol.Name)
			if col.Type == "JSON" {
				// Postgres compares no two values of this type.
				column, v = column+"::text", v+"::text"
			}
			conds = append(conds, fmt.Sprintf("%s %s %s", column, dialect.same, v))
		}
		checks = append(checks, seedCheck{
			Name: "row of " + table.Name + " survives",
			SQL:  fmt.Sprintf("SELECT count(*) = 1 FROM %s WHERE %s", q(tt.Name), strings.Join(conds, " AND ")),
		})
		if tt.History != "" && table.History == "" {
			key := q(tt.PrimaryKey.Columns[0])
			// One image of each row, whatever the plan's backfills wrote
			// before it, which moves no version the plan itself starts.
			started := ""
			if columnNamed(table, "_version") == nil {
				started = " AND t._version = 1"
			}
			checks = append(checks, seedCheck{
				Name: "history of " + tt.Name + " is seeded",
				SQL: fmt.Sprintf("SELECT count(*) > 0 AND count(*) = (SELECT count(*) FROM %[2]s) AND count(*) = (SELECT count(*) FROM %[1]s) FROM %[1]s h JOIN %[2]s t ON h.%[3]s = t.%[3]s AND h._version = t._version AND h.operation = 'INSERT'%[4]s",
					q(tt.History), q(tt.Name), key, started),
			})
			for _, col := range tt.HistoryExclude {
				checks = append(checks, seedCheck{
					Name: "history of " + tt.Name + " leaves out " + col,
					SQL:  fmt.Sprintf("SELECT bool_and(NOT (data ? %s)) FROM %s", literal(col), q(tt.History)),
				})
			}
		}
	}
	return sql.String(), checks
}

// newlyLinked are the values by which a row of table holds the foreign keys
// that the plan gives it to other tables, over columns that it has: those of
// the row they name, which the plan holds the seeded row to. seeded holds each
// table's row.
func newlyLinked(table *Table, to *Model, r *renames, seeded map[string]map[string]string) map[string]string {
	out := map[string]string{}
	tt := tablesByName(to)[r.table(table.Name)]
	if tt == nil {
		return out
	}
	for _, fk := range tt.ForeignKeys {
		target := r.prevTable(fk.RefTable)
		if target == table.Name {
			continue
		}
		for i, column := range fk.Columns {
			if v, ok := seeded[target][r.prevColumn(fk.RefTable, fk.RefColumns[i])]; ok {
				out[r.prevColumn(tt.Name, column)] = v
			}
		}
	}
	return out
}

// seedRow picks a value for every column of table it can: a column of a
// foreign key takes that of the seeded row of the table it references, which
// must be seeded first unless the column is nullable. seeded holds each
// table's row.
func seedRow(table *Table, n int, seeded map[string]map[string]string, value func(col *Column, n, i int) (string, bool)) (map[string]string, bool) {
	row := map[string]string{}
	type ref struct{ table, column string }
	refs := map[string]ref{}
	for _, fk := range table.ForeignKeys {
		for i, column := range fk.Columns {
			refs[column] = ref{fk.RefTable, fk.RefColumns[i]}
		}
	}
	for i, col := range table.Columns {
		if col.Generated != "" {
			continue
		}
		if ref, ok := refs[col.Name]; ok {
			if held, ok := seeded[ref.table][ref.column]; ok {
				row[col.Name] = held
			} else if !col.Nullable {
				return nil, false
			}
			continue
		}
		v, ok := value(col, n, i)
		if !ok {
			if !col.Nullable && col.Default == "" {
				return nil, false
			}
			continue
		}
		row[col.Name] = v
	}
	return row, true
}

// seedValue is a literal of a column type, or false for a type it has none
// for.
func seedValue(sqlType string, n, i int) (string, bool) {
	t := parsePGType(sqlType)
	var v string
	switch {
	case t.array:
		v = "{}"
	case t.base == "UUID":
		// Every UUID of a row is its key, so a foreign key added over a
		// UUID column references a row that exists.
		v = fmt.Sprintf("%08x-0000-4000-8000-000000000000", n)
	case isPGText(t.base):
		// A UUID's text, which a cast to UUID accepts.
		v = fmt.Sprintf("%08x-0000-4000-8000-%012x", n, i)
		if len(t.mods) > 0 && t.mods[0] < len(v) {
			v = v[:t.mods[0]]
		}
	case pgIntegerBytes[t.base] > 0, isPGFloat(t.base), t.base == "NUMERIC":
		v = "7"
	case t.base == "BOOLEAN":
		v = "true"
	case t.base == "TIMESTAMPTZ":
		v = "2026-01-02 03:04:05+00"
	case t.base == "TIMESTAMP":
		v = "2026-01-02 03:04:05"
	case t.base == "DATE":
		v = "2026-01-02"
	case t.base == "TIME":
		v = "03:04:05"
	case t.base == "INTERVAL":
		v = "1 day"
	case t.base == "JSONB", t.base == "JSON":
		v = `{"k": 1}`
	case t.base == "INET":
		v = "10.0.0.1"
	case t.base == "LTREE":
		v = "a.b"
	default:
		return "", false
	}
	return literal(v) + "::" + sqlType, true
}
