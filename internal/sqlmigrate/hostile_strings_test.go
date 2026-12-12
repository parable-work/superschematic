package sqlmigrate

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/sqlgen"
	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	ir "github.com/parable-work/superschematic/ir"
)

// hostileText holds what ends or reinterprets a literal or a comment in
// some language the generators write (#1223): quotes of each kind, a
// backslash, line breaks, a tab, the line and paragraph separators, a block
// comment's end, a backquote, a template substitution, a dollar quote, a
// statement's end and a line comment's start.
const hostileText = "q\" sq' tq\"\"\" b\\ n\n r\r t\t ls\u2028 ps\u2029 cc*/ bt` tl${x} dq$$ dt$guard$ semi; dash-- x"

// hostileSchema is one table whose free-form strings each hold text: its
// enum's wire value, which a default, a CHECK, a @stateMachine's guard and
// an @enqueueOnChange condition write as literals, a pattern, and the
// descriptions COMMENT ON writes.
func hostileSchema(text string) *ir.Schema {
	s := ir.NewSchema("hostile-db", ir.SchemaKindDB)
	stage := "open " + text
	note := "note " + text
	s.Enums["Stage"] = &ir.EnumDef{Name: "Stage", Description: "enum " + text, Values: []ir.EnumValueDef{
		{Name: "Open", SerializedAs: stage, Description: text},
		{Name: "Done", SerializedAs: "done"},
	}}
	s.Scalars["Identity.UUID"] = &ir.ScalarDef{Name: "Identity.UUID", LanguagePrimitive: ir.LanguageString, TypeMappings: map[string]string{"sql": "UUID"}}
	s.Types["Task"] = &ir.TypeDef{Name: "Task", Role: ir.RoleDBTable, Versioned: true, Description: "type " + text, Comment: "comment " + text, Fields: []*ir.FieldDef{
		{Name: "id", TypeRef: ir.TypeRef{Name: "string"}, Required: true, Key: true, Description: "id " + text},
		{Name: "stage", TypeRef: ir.TypeRef{Name: "Stage"}, Required: true, Default: &stage, Description: "stage " + text},
		{Name: "stages", TypeRef: ir.TypeRef{Name: "Stage", IsArray: true}},
		{Name: "note", TypeRef: ir.TypeRef{Name: "string"}, Required: true, Default: &note},
		{Name: "code", TypeRef: ir.TypeRef{Name: "string"}, ValueRules: ir.ValueRules{ValidatePattern: `^[a-z '"\\]*$`}},
	}, StateMachines: []*ir.StateMachine{{
		Field:       "stage",
		Transitions: []*ir.StateTransition{{From: stage, To: []string{"done"}}},
		Terminal:    []string{"done"},
	}}, EnqueueOnChange: []*ir.EnqueueOnChange{{
		Queue:   "TaskNoted",
		On:      []string{ir.EnqueueOnUpdate},
		When:    []*ir.EnqueueCondition{{Field: "note", Equals: note}, {Field: "stage", In: []any{stage, "done"}}},
		Message: map[string]string{"title": "note"},
	}}}
	s.Types["TaskNoted"] = &ir.TypeDef{Name: "TaskNoted", Role: ir.RoleEmbeddedStruct, Queue: &ir.QueueDef{}, Fields: []*ir.FieldDef{
		{Name: "title", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
	}}
	return s
}

// hostileScripts are the scripts the hostile schema's service writes:
// sqlgen's create.sql and drop.sql, and the Postgres and SQLite plans from
// an empty database.
func hostileScripts(t *testing.T, text string) map[string]string {
	t.Helper()
	out, err := sqlgen.Generate(hostileSchema(text), sqlgen.Options{SchemaName: "hostile-db"})
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := sqlgen.WriteDDL(out, dir); err != nil {
		t.Fatal(err)
	}
	scripts := map[string]string{}
	for _, name := range []string{"create.sql", "drop.sql"} {
		b, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		scripts[name] = string(b)
	}
	for _, d := range []Dialect{Postgres, SQLite} {
		model, err := BuildModel(hostileSchema(text), sqlgen.Options{SchemaName: "hostile-db"}, d)
		if err != nil {
			t.Fatalf("%s: %v", d, err)
		}
		scripts[string(d)+" plan"] = sqliteCreateSQL(t, model)
	}
	return scripts
}

// TestHostileStringsStayInTheirSQLLiterals: every script of a schema whose
// strings hold hostileText splits into as many statements as the scripts of
// the same schema with plain text, so no string ended its literal, its
// dollar-quoted body or its comment early; and each string is written
// whole, as one literal, with no indent put into its line breaks, and a
// trigger function whose body holds $$ is quoted with another tag (#1223).
func TestHostileStringsStayInTheirSQLLiterals(t *testing.T) {
	plain := hostileScripts(t, "plain text")
	for name, script := range hostileScripts(t, hostileText) {
		statements, err := sqlutil.SplitStatements(script)
		if err != nil {
			t.Fatalf("%s does not split: %v\n%s", name, err, script)
		}
		want, err := sqlutil.SplitStatements(plain[name])
		if err != nil {
			t.Fatal(err)
		}
		if len(statements) != len(want) {
			t.Errorf("%s has %d statements, and with plain strings %d:\n%s", name, len(statements), len(want), script)
		}
		if name == "drop.sql" {
			continue
		}
		for _, literal := range []string{"open " + hostileText, "note " + hostileText} {
			if !strings.Contains(script, sqlutil.QuoteLiteral(literal)) {
				t.Errorf("%s does not write %q as one literal:\n%s", name, literal, script)
			}
		}
	}
	create := hostileScripts(t, hostileText)["create.sql"]
	for _, want := range []string{
		"COMMENT ON TABLE task IS " + sqlutil.QuoteLiteral("type "+hostileText),
		"task_stage_transition_guard() RETURNS trigger AS $guard1$\n",
		"task_enqueue_task_noted() RETURNS trigger AS $guard1$\n",
		"  IF NEW.note OPERATOR(pg_catalog.=) " + sqlutil.QuoteLiteral("note "+hostileText) + " AND ",
		"\n$guard1$ LANGUAGE plpgsql",
	} {
		if !strings.Contains(create, want) {
			t.Errorf("create.sql lacks %q:\n%s", want, create)
		}
	}
}

// hostileRows are the rows TestHostileStringsOnSQLite and
// TestHostileStringsOnPostgres insert into task: the enum's CHECK takes the
// wire value whole, a row that leaves the stage to its default, and done;
// and refuses the wire value with any of its characters missing.
func hostileRows(pattern bool) map[string]any {
	stage := "open " + hostileText
	row := func(name, id string, stage *string, ok bool) map[string]any {
		values := map[string]*string{"id": text(id)}
		if stage != nil {
			values["stage"] = stage
		}
		return map[string]any{"name": name, "values": values, "ok": ok}
	}
	if pattern {
		code := func(name, id, code string, ok bool) map[string]any {
			return map[string]any{"name": name, "values": map[string]*string{"id": text(id), "code": text(code)}, "ok": ok}
		}
		return map[string]any{"table": "task", "insert": map[string]string{}, "constraint": "ck_task_code", "rows": []map[string]any{
			code("a code the pattern takes", "a", `it's a "quoted" \ code`, true),
			code("a code with a character the pattern refuses", "b", "Code", false),
		}}
	}
	rows := []map[string]any{
		row("the hostile wire value", "a", text(stage), true),
		row("the default", "b", nil, true),
		row("done", "c", text("done"), true),
	}
	for i, cut := range []string{`"`, `'`, `\`, "\n", "\r", "\t", "\u2028", "$$", ";", "--"} {
		row := row("the wire value without "+cut, string(rune('d'+i)), text(strings.Replace(stage, cut, "", 1)), false)
		rows = append(rows, row)
	}
	return map[string]any{"table": "task", "insert": map[string]string{}, "constraint": "ck_task_stage", "rows": rows}
}

// TestHostileStringsOnSQLite runs hostileRows on SQLite, from the hostile
// schema's sqlite/create.sql, which SQLite parses whole.
// testdata/sqliteconverge's TestRows holds the checks.
func TestHostileStringsOnSQLite(t *testing.T) {
	if testing.Short() {
		t.Skip("-short: builds the SQLite checks")
	}
	cases := t.TempDir()
	writeFile(t, filepath.Join(cases, "enum", "create.sql"), []byte(sqliteCreateSQL(t, sqliteModel(t, "hostile-db", hostileSchema(hostileText)))))
	writeJSON(t, filepath.Join(cases, "enum", "rows.json"), hostileRows(false))
	runRows(t, "sqliteconverge", "CGO_ENABLED=0", "SQLITECONVERGE_ROWS="+cases)
}

// TestHostileStringsOnPostgres runs hostileRows on a real Postgres, from
// the hostile schema's create.sql, which Postgres parses whole, its
// triggers' bodies among it, and its drop.sql. testdata/pgconverge's
// TestRows holds the checks. Set SUPERSCHEMATIC_SQLGEN_TEST_DATABASE_URL as
// for TestConvergenceOnPostgres.
func TestHostileStringsOnPostgres(t *testing.T) {
	dsn := os.Getenv("SUPERSCHEMATIC_SQLGEN_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set SUPERSCHEMATIC_SQLGEN_TEST_DATABASE_URL to run the hostile strings on Postgres")
	}
	out, err := sqlgen.Generate(hostileSchema(hostileText), sqlgen.Options{SchemaName: "hostile-db"})
	if err != nil {
		t.Fatal(err)
	}
	cases := t.TempDir()
	for name, pattern := range map[string]bool{"enum": false, "pattern": true} {
		dir := filepath.Join(cases, name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := sqlgen.WriteDDL(out, dir); err != nil {
			t.Fatal(err)
		}
		writeJSON(t, filepath.Join(dir, "rows.json"), hostileRows(pattern))
	}
	runRows(t, "pgconverge", "PGCONVERGE_DATABASE_URL="+dsn, "PGCONVERGE_ROWS="+cases)
}
