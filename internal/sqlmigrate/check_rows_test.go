package sqlmigrate

import (
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	scalars "github.com/parable-work/superscalar/go"
	"github.com/parable-work/superschematic/internal/generator/sqlgen"
	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	ir "github.com/parable-work/superschematic/ir"
)

// checksFixture is the fixture whose Grant is held to a @check of each kind
// of field.
var checksFixture = filepath.Join(sqlgenFixtures, "fixture-checks-db")

// checkVectors is testdata/check_vectors.json: what every evaluator of a
// @check answers.
type checkVectors struct {
	Kinds map[string]ir.CheckKind `json:"kinds"`
	Cases []struct {
		Say   string                     `json:"say"`
		Check json.RawMessage            `json:"check"`
		Value map[string]json.RawMessage `json:"value"`
		Holds bool                       `json:"holds"`
	} `json:"cases"`
}

// vectorColumns are the column of each kind of field, per dialect.
var vectorColumns = map[Dialect]map[ir.CheckKind]string{
	Postgres: {
		ir.CheckText: "TEXT", ir.CheckWhole: "BIGINT", ir.CheckDecimal: "NUMERIC", ir.CheckFloat: "DOUBLE PRECISION",
		ir.CheckTime: "TIMESTAMPTZ", ir.CheckDay: "DATE", ir.CheckBool: "BOOLEAN", ir.CheckID: "UUID",
		ir.CheckPresence: "TEXT[]", ir.CheckJSON: "JSONB",
	},
	SQLite: {
		ir.CheckText: "TEXT", ir.CheckWhole: "INTEGER", ir.CheckDecimal: "NUMERIC", ir.CheckFloat: "REAL",
		ir.CheckTime: "TEXT", ir.CheckDay: "TEXT", ir.CheckBool: "INTEGER", ir.CheckID: "TEXT",
		ir.CheckPresence: "TEXT", ir.CheckJSON: "TEXT",
	},
}

// storedText is a JSON value as the generated repositories store it, or nil
// for no value. A Generic.JSON's null is a value.
func storedText(t *testing.T, dialect Dialect, kind ir.CheckKind, raw json.RawMessage) *string {
	t.Helper()
	if kind == ir.CheckJSON {
		return text(string(raw))
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		t.Fatal(err)
	}
	switch value := value.(type) {
	case nil:
		return nil
	case bool:
		if dialect == SQLite {
			return text(map[bool]string{true: "1", false: "0"}[value])
		}
		return text(fmt.Sprint(value))
	case json.Number:
		return text(value.String())
	case string:
		if kind == ir.CheckID {
			id, err := scalars.ParseUUID(value)
			if err != nil {
				t.Fatal(err)
			}
			return text(id.ToUUID().String())
		}
		return text(value)
	}
	if dialect == SQLite {
		return text(string(raw))
	}
	return text("{}") // an empty list
}

// writeCheckCases writes a case for each vector: a table with a column of
// each kind, held to the vector's check, and the row its value is. It
// returns how many the dialect can hold.
func writeCheckCases(t *testing.T, dialect Dialect, dir string) int {
	t.Helper()
	raw, err := os.ReadFile("../../testdata/check_vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	var vectors checkVectors
	if err := json.Unmarshal(raw, &vectors); err != nil {
		t.Fatal(err)
	}
	quote := sqlutil.QuoteIdentifier
	if dialect == SQLite {
		quote = qs
	}
	written := 0
	for i, c := range vectors.Cases {
		check := ir.CheckDef{Name: "vector", Kinds: vectors.Kinds}
		if err := json.Unmarshal(c.Check, &check); err != nil {
			t.Fatal(err)
		}
		row, err := sqlutil.RowCheckOf(&check, func(field string) (string, string, bool, bool) {
			return field, vectorColumns[Postgres][vectors.Kinds[field]], true, true
		})
		if err != nil {
			t.Fatal(err)
		}
		spec := sqlutil.Check{Row: row}
		predicate := spec.Expression(quote)
		if dialect == SQLite {
			if len(row.Decimals()) > 0 {
				continue
			}
			predicate = spec.SQLiteExpression(quote)
		}
		written++
		table := fmt.Sprintf("case_%d", i)
		var columns []string
		casts := map[string]string{}
		for _, name := range slices.Sorted(maps.Keys(vectors.Kinds)) {
			column := vectorColumns[dialect][vectors.Kinds[name]]
			columns = append(columns, "  "+quote(name)+" "+column)
			casts[name] = column
		}
		values := map[string]*string{}
		for name, value := range c.Value {
			values[name] = storedText(t, dialect, vectors.Kinds[name], value)
		}
		// A row that must be refused beside the vector's own, so that every
		// case shows that its constraint stands.
		columns = append(columns, "  id TEXT", "  stands INTEGER NOT NULL DEFAULT 1", "  CONSTRAINT ck_"+table+"_vector CHECK (stands = 1 AND ("+predicate+"))")
		at := filepath.Join(dir, fmt.Sprintf("%02d", i))
		writeFile(t, filepath.Join(at, "create.sql"), []byte("CREATE TABLE "+table+" (\n"+strings.Join(columns, ",\n")+"\n);\n"))
		writeFile(t, filepath.Join(at, "drop.sql"), []byte("DROP TABLE "+table+";\n"))
		writeJSON(t, filepath.Join(at, "rows.json"), map[string]any{
			"table": table, "casts": casts, "constraint": "ck_" + table + "_vector",
			"insert": map[string]string{"id": "'a row'"},
			"rows": []map[string]any{
				{"name": c.Say, "values": values, "ok": c.Holds},
				{"name": "a row that never stands", "values": map[string]*string{"stands": text("0")}, "ok": false},
			},
		})
	}
	return written
}

// TestCheckVectorsOnSQLite and TestCheckVectorsOnPostgres insert the value
// of each vector into a table held to its check: the database takes the
// value when the validators do, and refuses it with the check's name when
// they do.
func TestCheckVectorsOnSQLite(t *testing.T) {
	if testing.Short() {
		t.Skip("-short: builds the SQLite checks")
	}
	cases := t.TempDir()
	if n := writeCheckCases(t, SQLite, cases); n < 40 {
		t.Fatalf("SQLite holds %d of the vectors", n)
	}
	writePlannedCase(t, filepath.Join(cases, "planned"))
	runRows(t, "sqliteconverge", "CGO_ENABLED=0", "SQLITECONVERGE_ROWS="+cases)
}

// writePlannedCase writes the case of a table as a plan creates it, with
// the checks its class declares.
func writePlannedCase(t *testing.T, at string) {
	t.Helper()
	model, err := BuildModel(planCase{base: checksFixture}.load(t, nil), sqlgen.Options{SchemaName: "fixture-checks-db"}, SQLite)
	if err != nil {
		t.Fatal(err)
	}
	create, err := CreateSQL(model)
	if err != nil {
		t.Fatal(err)
	}
	requester, approver := "00000000-0000-4000-8000-0000000000a1", "00000000-0000-4000-8000-0000000000a2"
	for _, id := range []string{requester, approver} {
		create += "INSERT INTO member (id, email) VALUES ('" + id + "', '" + id + "@example.com');\n"
	}
	writeFile(t, filepath.Join(at, "create.sql"), []byte(create))
	writeJSON(t, filepath.Join(at, "rows.json"), map[string]any{
		"table": "grant", "named": "ck_grant_second_person",
		"insert": map[string]string{"requester_id": "'" + requester + "'", "member_id": "'" + requester + "'", "created_for": "'2025-01-01T00:00:00.000Z'"},
		"rows": []map[string]any{
			{"name": "somebody else approves", "values": map[string]*string{"approver_id": text(approver)}, "ok": true},
			{"name": "nobody approved yet", "values": map[string]*string{"approver_id": nil}, "ok": true},
			{"name": "their own approval", "values": map[string]*string{"approver_id": text(requester)}, "ok": false},
		},
	})
}

func TestCheckVectorsOnPostgres(t *testing.T) {
	dsn := os.Getenv("SUPERSCHEMATIC_SQLGEN_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set SUPERSCHEMATIC_SQLGEN_TEST_DATABASE_URL to hold the vectors on Postgres")
	}
	cases := t.TempDir()
	writeCheckCases(t, Postgres, cases)
	runRows(t, "pgconverge", "PGCONVERGE_DATABASE_URL="+dsn, "PGCONVERGE_ROWS="+cases)
}

// TestCheckPlans: a @check a table gains goes in contract, NOT VALID and
// then validated, since the servers of the previous version write without
// it; another condition drops the old one in expand and adds the new one in
// contract; a check the table loses goes in expand; and another message, the
// same condition written another way, or a column of any JSON value under the
// kind an earlier build gave it (#1260), is no step.
func TestCheckPlans(t *testing.T) {
	change := func(edit func(td *ir.TypeDef)) func(*ir.Schema) {
		return func(s *ir.Schema) { edit(s.Types["Grant"]) }
	}
	without := change(func(td *ir.TypeDef) {
		td.Checks = slices.DeleteFunc(td.Checks, func(c *ir.CheckDef) bool { return c.Name == "window" })
	})
	find := func(td *ir.TypeDef, name string) *ir.CheckDef {
		return td.Checks[slices.IndexFunc(td.Checks, func(c *ir.CheckDef) bool { return c.Name == name })]
	}
	orEqual := change(func(td *ir.TypeDef) {
		test := find(td, "window").Require.Fields["endsAt"]
		test.Gte, test.Gt = test.Gt, nil
	})
	reworded := change(func(td *ir.TypeDef) {
		window := find(td, "window")
		window.Message = "The end comes after the start."
		// between 1 and 500 as two tests.
		seats := find(td, "seat_count").Require.AnyOf[1].Fields["seats"]
		seats.Gte, seats.Lte, seats.Between = seats.Between[0], seats.Between[1], nil
	})
	earlier := change(func(td *ir.TypeDef) { find(td, "proof").Kinds["extra"] = ir.CheckJSON })
	sooner := change(func(td *ir.TypeDef) {
		find(td, "proof").When.Fields["createdFor"].Gte.Literal = "2025-01-01T00:00:00Z"
	})
	for _, dialect := range []Dialect{Postgres, SQLite} {
		t.Run(string(dialect), func(t *testing.T) {
			build := func(change func(*ir.Schema)) *Model {
				t.Helper()
				model, err := BuildModel(planCase{base: checksFixture}.load(t, change), sqlgen.Options{SchemaName: "fixture-checks-db"}, dialect)
				if err != nil {
					t.Fatal(err)
				}
				return model
			}
			steps := func(from, to *Model) string {
				t.Helper()
				plan, err := Diff(from, to, Options{})
				if err != nil {
					t.Fatal(err)
				}
				var out []string
				for _, step := range plan.Steps {
					line := string(step.Phase) + " " + step.Op + " " + step.Subject
					for _, h := range step.Hazards {
						line += " [" + string(h.Class) + ": " + h.Reason + "]"
					}
					out = append(out, line)
				}
				return strings.Join(out, "\n")
			}
			hazard := "[data-dependent: The @check window of grant gets a CHECK in the database: validating ck_grant_window fails when a row of grant holds values its @check refuses, ends_at, starts_at among them.]"
			want := map[Dialect]struct{ added, replaced, dropped []string }{
				Postgres: {
					added:    []string{"contract addCheck table/grant/constraint/ck_grant_window", "contract validateCheck table/grant/constraint/ck_grant_window " + hazard},
					replaced: []string{"expand replaceCheck table/grant/constraint/ck_grant_window", "contract replaceCheck table/grant/constraint/ck_grant_window", hazard},
					dropped:  []string{"expand dropCheck table/grant/constraint/ck_grant_window"},
				},
				// SQLite keeps a check in its table's definition, so the
				// table is rebuilt to change it (D83).
				SQLite: {added: []string{hazard}, replaced: []string{hazard}, dropped: []string{"table/grant"}},
			}[dialect]
			for _, tc := range []struct {
				say      string
				from, to *Model
				want     []string
			}{
				{"a check the table gains", build(without), build(nil), want.added},
				{"another condition", build(nil), build(orEqual), want.replaced},
				{"a check the table loses", build(nil), build(without), want.dropped},
			} {
				got := steps(tc.from, tc.to)
				for _, line := range tc.want {
					if !strings.Contains(got, line) {
						t.Errorf("%s: the plan lacks %q:\n%s", tc.say, line, got)
					}
				}
			}
			if got := steps(build(nil), build(reworded)); got != "" {
				t.Errorf("another message, and the same condition written another way, plan\n%s", got)
			}
			if got := steps(build(earlier), build(nil)); got != "" {
				t.Errorf("the model of an earlier build plans\n%s", got)
			}
			if dialect == Postgres {
				// The check between the phases takes what either version takes.
				if got := steps(build(earlier), build(sooner)); !strings.Contains(got, "expand replaceCheck table/grant/constraint/ck_grant_proof") {
					t.Errorf("another condition beside the model of an earlier build plans\n%s", got)
				}
			}
		})
	}
}

// TestAPlanStopsBeforeACheckThatARowBreaks: a constraint of Postgres holds a row
// in every write, also one that changes another column, before it is validated.
// So the plan looks for a row that breaks a new or a narrower check first, and
// stops with the table as it was. It does the same when a server writes the row
// right after the look and the validation finds it.
func TestAPlanStopsBeforeACheckThatARowBreaks(t *testing.T) {
	const (
		customer = "a0000000-0000-4000-8000-000000000001"
		order    = "b0000000-0000-4000-8000-000000000001"
		orders   = "INSERT INTO customer (id, name, email, created_at) VALUES ('" + customer + "', 'Ada', 'ada@example.com', now());\n" +
			"INSERT INTO \"order\" (id, code, customer_id, total, placed_at) VALUES ('" + order + "', 'first', '" + customer + "', 1, now());\n"
	)
	for name, tc := range map[string]struct{ table, constraint, old, other, read, repair, refused, before string }{
		"declare-check": {
			table: "order_line", constraint: "ck_order_line_no_more_than_sent",
			old:   "INSERT INTO order_line (order_id, sku, quantity, returned) VALUES ('" + order + "', 'cup', 1, 5)",
			other: "UPDATE order_line SET sku = 'mug';\nSELECT sku, returned FROM order_line", read: "mug|5",
			repair: "UPDATE order_line SET returned = 1", refused: "UPDATE order_line SET returned = 5",
			before: "",
		},
		"narrow-enum-check": {
			table: "order", constraint: "ck_order_status",
			old:   `UPDATE "order" SET status = 'cancelled'`,
			other: `UPDATE "order" SET code = 'second'` + ";\n" + `SELECT code, status FROM "order"`, read: "second|cancelled",
			repair: `UPDATE "order" SET status = 'placed'`, refused: `UPDATE "order" SET status = 'cancelled'`,
			before: "validated: true",
		},
	} {
		t.Run(name, func(t *testing.T) {
			pc := planCaseNamed(t, name, Postgres)
			from, _ := pc.models(t)
			create, err := CreateSQL(from)
			if err != nil {
				t.Fatal(err)
			}
			var steps []*Step
			for _, step := range pc.plan(t).Steps {
				// An enum that loses a member has a step without a statement.
				if len(step.Statements) > 0 {
					steps = append(steps, step)
				}
			}
			if len(steps) != 2 || len(steps[0].Statements) != 2 || len(steps[1].Statements) != 1 {
				t.Fatalf("the plan has the steps %+v, want one that looks and adds the check, and one that validates it", steps)
			}
			look, add, validate := steps[0].Statements[0], steps[0].Statements[1], steps[1].Statements[0]
			type script struct{ sql, want string }
			found := "check constraint " + tc.constraint + " of " + tc.table + " is violated by some row"
			breaks := `violates check constraint "` + tc.constraint + `"`
			stands := "SELECT 'validated: ' || convalidated FROM pg_constraint WHERE conname = '" + tc.constraint + "'"
			scripts := []script{
				{orders + tc.old, ""},
				{look + ";\n" + add, found}, {tc.other, tc.read}, {stands, tc.before},
				{tc.repair, ""}, {look, ""}, {tc.refused, ""}, {add, ""}, {tc.other, breaks},
				{validate, found}, {tc.other, tc.read}, {stands, tc.before},
			}
			// The next run stops at the look while the row is there.
			for _, statement := range steps[1].Recovery {
				if statement == look {
					scripts = append(scripts, script{look, found}, script{stands, tc.before}, script{tc.repair, ""})
					break
				}
				scripts = append(scripts, script{statement, ""})
			}
			// The one after goes on, also when the constraint is there already.
			for range 2 {
				for _, statement := range append(steps[1].Recovery, validate) {
					scripts = append(scripts, script{statement, ""})
				}
				scripts = append(scripts, script{tc.refused, breaks}, script{stands, "validated: true"})
			}
			texts := make([]string, len(scripts))
			for i, script := range scripts {
				texts[i] = script.sql
			}
			for i, answer := range plBuildScripts(t, Postgres, create, texts) {
				if want := scripts[i].want; answer != want && (want == "" || !strings.HasPrefix(answer, "ERROR") || !strings.Contains(answer, want)) {
					t.Fatalf("%s\nanswered %s\nwant %s", texts[i], answer, want)
				}
			}
		})
	}
}

// TestAChangedCheckTakesWhatEitherVersionTakes: between the phases of a plan the
// servers of both versions write. A row that either version's @check takes is
// written, and one that neither takes is refused, also by a write that no
// validator can judge whole.
func TestAChangedCheckTakesWhatEitherVersionTakes(t *testing.T) {
	const (
		customer = "a0000000-0000-4000-8000-000000000001"
		order    = "b0000000-0000-4000-8000-000000000001"
		refused  = "ck_order_line_no_more_than_sent"
		expand   = "the steps of expand"
		contract = "the steps of contract"
	)
	line := func(n int, column string, sent, returned int) string {
		return fmt.Sprintf("INSERT INTO order_line (id, order_id, sku, %s, returned) VALUES ('c0000000-0000-4000-8000-%012d', '%s', 'cup', %d, %d);", column, n, order, sent, returned)
	}
	type write struct{ sql, want string }
	for name, writes := range map[string][]write{
		// Before: returned is at most quantity. After: it is 0 to 8.
		"change-declared-check": {
			{expand, ""},
			{line(2, "quantity", 20, 9), ""},
			{line(3, "quantity", 2, 4), ""},
			{line(4, "quantity", 2, 9), refused},
			{"UPDATE order_line SET quantity = 3 WHERE returned = 9;", refused},
			{contract, refused},
			{"SELECT count(*) FROM order_line;", "3"},
			{"UPDATE order_line SET returned = 8 WHERE returned = 9;", ""},
			{contract, ""},
			{line(5, "quantity", 20, 9), refused},
			{line(6, "quantity", 2, 4), ""},
		},
		// Before: returned is at most quantity. After: it is at most sent, and
		// quantity goes. Each version leaves the other's column null.
		"change-declared-check-to-a-new-column": {
			{expand, ""},
			{line(2, "quantity", 9, 7), ""},
			{line(3, "quantity", 2, 7), refused},
			{line(4, "sent", 9, 7), ""},
			{line(5, "sent", 2, 7), refused},
			{"UPDATE order_line SET sent = quantity WHERE sent IS NULL;", ""},
			{contract, ""},
			{line(6, "sent", 9, 7), ""},
			{line(7, "sent", 2, 7), refused},
		},
		// Before: returned is at most quantity, or the line is a sample. After: no
		// sample is taken, and a line may have no quantity, which the check refuses.
		"narrow-declared-check-of-an-optional-column": {
			{expand, ""},
			{line(2, "quantity", 9, 7), ""},
			{strings.Replace(line(3, "quantity", 2, 7), "'cup'", "'sample'", 1), ""},
			{line(4, "quantity", 2, 7), refused},
			{strings.Replace(line(5, "quantity", 0, 7), ", 0, 7)", ", NULL, 7)", 1), refused},
			{contract, refused},
			{"UPDATE order_line SET quantity = 7 WHERE sku = 'sample';", ""},
			{contract, ""},
			{strings.Replace(line(6, "quantity", 2, 7), "'cup'", "'sample'", 1), refused},
		},
	} {
		for _, dialect := range []Dialect{Postgres, SQLite} {
			t.Run(name+"/"+string(dialect), func(t *testing.T) {
				pc := planCaseNamed(t, name, dialect)
				from, _ := pc.models(t)
				create, err := CreateSQL(from)
				if err != nil {
					t.Fatal(err)
				}
				steps := map[string]string{}
				for _, step := range pc.plan(t).Steps {
					sql := strings.Join(step.Statements, ";\n") + ";\n"
					if dialect == SQLite {
						sql = "BEGIN;\n" + sql + "COMMIT;\n"
					}
					steps["the steps of "+string(step.Phase)] += sql
				}
				scripts := []string{"INSERT INTO customer (id, name, email, created_at) VALUES ('" + customer + "', 'Ada', 'ada@example.com', '2026-01-01T00:00:00.000Z');\n" +
					"INSERT INTO \"order\" (id, code, customer_id, total, placed_at) VALUES ('" + order + "', 'first', '" + customer + "', 1, '2026-01-01T00:00:00.000Z');\n" +
					line(1, "quantity", 9, 1)}
				for _, write := range writes {
					scripts = append(scripts, cmp.Or(steps[write.sql], write.sql))
				}
				for i, answer := range plBuildScripts(t, dialect, create, scripts) {
					want := ""
					if i > 0 {
						want = writes[i-1].want
					}
					if want != refused && answer != want || want == refused && (!strings.HasPrefix(answer, "ERROR") || !strings.Contains(answer, want)) {
						t.Fatalf("%s\nanswered %s\nwant %s", scripts[i], answer, want)
					}
				}
			})
		}
	}
}

// TestAPlanSeesTheRowsOfEveryTenant: the role that migrates may own a
// @tenantScoped table and see none of its rows, which the table's policy shows to
// a tenant alone. The plan finds a row that breaks a new @check all the same. The
// check names a text that holds dollar quotes, as the block that looks for the
// row does.
func TestAPlanSeesTheRowsOfEveryTenant(t *testing.T) {
	model := func(declare bool) *Model {
		s := multiTenantMigrateSchema(true)
		if declare {
			typeNamed(s, "Issue").Checks = []*ir.CheckDef{{
				Name: "no_price", Message: "A title is no price.", Kinds: map[string]ir.CheckKind{"title": ir.CheckText},
				Require: &ir.CheckCondition{Fields: map[string]*ir.CheckTest{"title": {Ne: &ir.CheckOperand{Literal: "$$"}}}},
			}}
		}
		m, err := BuildModel(s, sqlgen.Options{SchemaName: "saas-db"}, Postgres)
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	from := model(false)
	plan, err := Diff(from, model(true), Options{})
	if err != nil {
		t.Fatal(err)
	}
	create, err := CreateSQL(from)
	if err != nil {
		t.Fatal(err)
	}
	id := func(kind string) string { return kind + "0000000-0000-4000-8000-000000000001" }
	seed := fmt.Sprintf(`INSERT INTO "user" (id, email) VALUES ('%[2]s', 'ada@example.com');
INSERT INTO workspace (id, domain) VALUES ('%[1]s', 'w.example');
INSERT INTO project (tenant_id, id, slug, code, owner_id) VALUES ('%[1]s', '%[3]s', 'core', 'CORE', '%[2]s');
INSERT INTO issue (tenant_id, id, project_id, reporter_id, title) VALUES ('%[1]s', '%[4]s', '%[3]s', '%[2]s', '$$')`, id("a"), id("b"), id("c"), id("d"))
	// The last division undoes the script, whatever the step does.
	owner := "CREATE ROLE superschematic_migrates_alone NOSUPERUSER NOBYPASSRLS; ALTER TABLE issue OWNER TO superschematic_migrates_alone; SET ROLE superschematic_migrates_alone;\n"
	answers := plBuildScripts(t, Postgres, create, []string{
		seed,
		owner + "SELECT 1 / count(*) FROM issue",
		owner + strings.Join(plan.Steps[0].Statements, ";\n") + ";\nSELECT 1 / 0",
	})
	if answers[0] != "" || !strings.Contains(answers[1], "division by zero") {
		t.Fatalf("the role sees a row, or there is none: %q", answers[:2])
	}
	if want := "check constraint ck_issue_no_price of issue is violated by some row"; !strings.Contains(answers[2], want) {
		t.Errorf("the step answered %s\nwant %s", answers[2], want)
	}
}

// TestADatabaseFileKeepsTheNameOfACheck: a file built by hand may hold the
// check of a @check declaration under another name, or under none. The plan
// from it copies the table to name the check, since a route finds the
// declaration by the name SQLite says.
func TestADatabaseFileKeepsTheNameOfACheck(t *testing.T) {
	row, err := sqlutil.RowCheckOf(&ir.CheckDef{
		Name:    "returned",
		Kinds:   map[string]ir.CheckKind{"returned": ir.CheckWhole, "sent": ir.CheckWhole},
		Require: &ir.CheckCondition{Fields: map[string]*ir.CheckTest{"returned": {Lte: &ir.CheckOperand{Field: "sent"}}}},
	}, func(field string) (string, string, bool, bool) { return field, "BIGINT", false, true })
	if err != nil {
		t.Fatal(err)
	}
	check := &Check{Name: "ck_parcel_returned", Row: row}
	schema := &Model{Version: ModelVersion, Dialect: SQLite, Service: "parcels-db", Tables: []*Table{{
		Name: "parcel", Kind: TableEntity, Origin: "Parcel",
		Columns: []*Column{
			{Name: "id", Origin: "Parcel.id", Type: "TEXT"},
			{Name: "sent", Origin: "Parcel.sent", Type: "INTEGER"},
			{Name: "returned", Origin: "Parcel.returned", Type: "INTEGER"},
		},
		PrimaryKey: &Constraint{Name: "parcel_pkey", Columns: []string{"id"}},
		Checks:     []*Check{check},
	}}}
	for named, want := range map[string]string{
		`CONSTRAINT "ck_parcel_returned" `: "",
		`CONSTRAINT "ck_packet_returned" `: "expand copyTable table/parcel",
		"":                                 "expand copyTable table/parcel",
	} {
		db, err := ReadDatabase(&Inspection{Tables: []InspectedTable{{
			Name: "parcel", Kind: inspectedOrdinary,
			SQL: `CREATE TABLE "parcel" ("id" TEXT PRIMARY KEY NOT NULL, "sent" INTEGER NOT NULL, "returned" INTEGER NOT NULL, ` +
				named + "CHECK (" + check.spec().SQLiteExpression(qs) + "))",
			Columns: []InspectedColumn{
				{Name: "id", Type: "TEXT", NotNull: true, PrimaryKey: 1},
				{Name: "sent", Type: "INTEGER", NotNull: true},
				{Name: "returned", Type: "INTEGER", NotNull: true},
			},
		}}}, schema, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		plan, err := DiffDatabase(db, schema, Options{})
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, step := range plan.Steps {
			got = append(got, string(step.Phase)+" "+step.Op+" "+step.Subject)
			for _, h := range step.Hazards {
				if h.Class == HazardCopyTable && !strings.Contains(h.Reason, "SQLite's ALTER TABLE cannot name the @check returned ck_parcel_returned, so") {
					t.Errorf("%q: the copy's reason is %s", named, h.Reason)
				}
			}
		}
		if strings.Join(got, "\n") != want {
			t.Errorf("%q: the plan has the steps %q, want %q", named, got, want)
		}
	}
}
