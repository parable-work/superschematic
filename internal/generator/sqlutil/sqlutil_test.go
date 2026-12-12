package sqlutil

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestQuoteIdentifier(t *testing.T) {
	cases := map[string]string{
		"tenant":     "tenant",
		"user":       `"user"`,
		"order":      `"order"`,
		"created_at": "created_at",
		"Name":       `"Name"`,
		"with space": `"with space"`,
		"table":      `"table"`,
		"id":         "id",
		// A double quote in a name is doubled, so the name stays inside
		// its quotes (#1223).
		`a"b`:           `"a""b"`,
		"x\" OR 1=1 --": `"x"" OR 1=1 --"`,
	}
	for in, want := range cases {
		if got := QuoteIdentifier(in); got != want {
			t.Errorf("QuoteIdentifier(%q) = %q, want %q", in, got, want)
		}
		if got := Unquote(QuoteIdentifier(in)); got != in {
			t.Errorf("Unquote(QuoteIdentifier(%q)) = %q", in, got)
		}
	}
}

// TestQuoteIdentifierAlways: every name is quoted, its own double quotes
// doubled (#1223).
func TestQuoteIdentifierAlways(t *testing.T) {
	for in, want := range map[string]string{"tenant": `"tenant"`, "Name": `"Name"`, `a"b`: `"a""b"`} {
		if got := QuoteIdentifierAlways(in); got != want {
			t.Errorf("QuoteIdentifierAlways(%q) = %q, want %q", in, got, want)
		}
		if got := Unquote(QuoteIdentifierAlways(in)); got != in {
			t.Errorf("Unquote(QuoteIdentifierAlways(%q)) = %q", in, got)
		}
	}
}

// TestCheckOverrideName: @table and @column take letters, digits and
// underscores, not starting with a digit, of at most 63 bytes (D85).
func TestCheckOverrideName(t *testing.T) {
	for _, ok := range []string{"lineItem", "_x", "a1", strings.Repeat("a", PostgresIdentifierLimit)} {
		if err := CheckOverrideName(ok); err != nil {
			t.Errorf("CheckOverrideName(%q) = %v", ok, err)
		}
	}
	for _, bad := range []string{"", "1a", "line item", `a"b`, "a`b", "a-b", strings.Repeat("a", PostgresIdentifierLimit+1)} {
		if err := CheckOverrideName(bad); err == nil {
			t.Errorf("CheckOverrideName(%q) = nil, want a refusal", bad)
		}
	}
}

// formatVerbs extracts the sequence of %s / %d verbs in statement, ignoring %%.
func formatVerbs(statement string) string {
	var verbs strings.Builder
	for i := 0; i < len(statement); i++ {
		if statement[i] != '%' {
			continue
		}
		if i+1 < len(statement) {
			if statement[i+1] != '%' {
				verbs.WriteByte(statement[i+1])
			}
			i++
		}
	}
	return verbs.String()
}

// TestListUpdateClausesParity verifies Postgres/SQLite parity across AllClauses
// (names, order, CheckFormat, format verb signatures) and the 7 UUID[] list-update
// clauses added for #814.
func TestListUpdateClausesParity(t *testing.T) {
	pg := PostgresClauses()
	sq := SQLiteClauses()
	pgAll := pg.AllClauses()
	sqAll := sq.AllClauses()
	if len(pgAll) != len(sqAll) {
		t.Fatalf("AllClauses length mismatch: postgres=%d sqlite=%d", len(pgAll), len(sqAll))
	}

	pgByName := make(map[string]string, len(pgAll))
	sqByName := make(map[string]string, len(sqAll))
	for i := range pgAll {
		p, s := pgAll[i], sqAll[i]
		if p.Name != s.Name {
			t.Fatalf("AllClauses[%d] name mismatch: postgres=%q sqlite=%q", i, p.Name, s.Name)
		}
		if err := CheckFormat(p.Name, p.SQL); err != nil {
			t.Errorf("postgres CheckFormat(%s): %v", p.Name, err)
		}
		if err := CheckFormat(s.Name, s.SQL); err != nil {
			t.Errorf("sqlite CheckFormat(%s): %v", s.Name, err)
		}
		if p.SQL == "" {
			t.Errorf("postgres clause %s is empty", p.Name)
		}
		if s.Name != "default" && s.SQL == "" {
			t.Errorf("sqlite clause %s is empty", s.Name)
		}
		if strings.Contains(s.SQL, "$") || strings.Contains(s.SQL, "ILIKE") {
			t.Errorf("sqlite clause %s contains postgres-only syntax: %q", s.Name, s.SQL)
		}
		if pv, sv := formatVerbs(p.SQL), formatVerbs(s.SQL); pv != sv {
			t.Errorf("clause %s format verbs mismatch: postgres=%q sqlite=%q", p.Name, pv, sv)
		}
		pgByName[p.Name] = p.SQL
		sqByName[s.Name] = s.SQL
	}

	wantVerbs := []struct {
		name  string
		verbs string
	}{
		{"listAddSet", "ssds"},
		{"listAddChanged", "ds"},
		{"listAddWithinMax", "sdsd"},
		{"listRemoveSet", "ssd"},
		{"listRemoveChanged", "sd"},
		{"listPatchSet", "ssdds"},
		{"listPatchWithinMax", "ssddsd"},
	}
	var gotOrder []string
	for _, c := range pgAll {
		for _, w := range wantVerbs {
			if c.Name == w.name {
				gotOrder = append(gotOrder, c.Name)
			}
		}
	}
	wantOrder := []string{
		"listAddSet", "listAddChanged", "listAddWithinMax",
		"listRemoveSet", "listRemoveChanged",
		"listPatchSet", "listPatchWithinMax",
	}
	if !slices.Equal(gotOrder, wantOrder) {
		t.Fatalf("list-update clause order in AllClauses = %v, want %v", gotOrder, wantOrder)
	}
	for _, w := range wantVerbs {
		if got := formatVerbs(pgByName[w.name]); got != w.verbs {
			t.Errorf("postgres %s verbs = %q, want %q", w.name, got, w.verbs)
		}
		if got := formatVerbs(sqByName[w.name]); got != w.verbs {
			t.Errorf("sqlite %s verbs = %q, want %q", w.name, got, w.verbs)
		}
	}

	// Assignment clauses must begin with "%s = " so Assigns recognizes them for @fenced columns.
	for dialect, c := range map[string]Clauses{"postgres": pg, "sqlite": sq} {
		for name, clause := range map[string]string{
			"listAddSet":    c.ListAddSet,
			"listRemoveSet": c.ListRemoveSet,
			"listPatchSet":  c.ListPatchSet,
		} {
			if !strings.HasPrefix(clause, "%s"+AssignmentInfix) {
				t.Errorf("%s %s = %q does not begin with %q", dialect, name, clause, "%s"+AssignmentInfix)
			}
		}
	}

	// Formatting every Postgres list-update clause with its documented arguments produces valid SQL with no format errors.
	col := "assignees"
	formattedPG := map[string]string{
		"listAddSet":         fmt.Sprintf(pg.ListAddSet, col, col, 1, col),
		"listAddChanged":     fmt.Sprintf(pg.ListAddChanged, 1, col),
		"listAddWithinMax":   fmt.Sprintf(pg.ListAddWithinMax, col, 1, col, 2),
		"listRemoveSet":      fmt.Sprintf(pg.ListRemoveSet, col, col, 1),
		"listRemoveChanged":  fmt.Sprintf(pg.ListRemoveChanged, col, 1),
		"listPatchSet":       fmt.Sprintf(pg.ListPatchSet, col, col, 1, 2, col),
		"listPatchWithinMax": fmt.Sprintf(pg.ListPatchWithinMax, col, col, 1, 2, col, 3),
	}
	for name, sqlText := range formattedPG {
		if strings.Contains(sqlText, "%!") {
			t.Errorf("postgres %s formatting error: %q", name, sqlText)
		}
		if !strings.Contains(sqlText, "$1") {
			t.Errorf("postgres %s missing $1: %q", name, sqlText)
		}
	}
	if !Assigns(formattedPG["listAddSet"], col) || !Assigns(formattedPG["listRemoveSet"], col) || !Assigns(formattedPG["listPatchSet"], col) {
		t.Errorf("Assigns failed to detect column %q on formatted list-set clauses", col)
	}
}

// TestSQLiteListUpdateClausesExecution executes every SQLite list-update clause
// (ListAddSet, ListAddChanged, ListAddWithinMax, ListRemoveSet, ListRemoveChanged,
// ListPatchSet, ListPatchWithinMax) against a real in-memory SQLite table using
// bound ?1/?2/?3 parameters.
func TestSQLiteListUpdateClausesExecution(t *testing.T) {
	sqlite3Bin, err := exec.LookPath("sqlite3")
	if err != nil {
		t.Skip("sqlite3 not found")
	}

	const (
		u1 = "00000000-0000-4000-8000-000000000001"
		u2 = "00000000-0000-4000-8000-000000000002"
		u3 = "00000000-0000-4000-8000-000000000003"
		u4 = "00000000-0000-4000-8000-000000000004"
		u5 = "00000000-0000-4000-8000-000000000005"
	)

	c := SQLiteClauses()
	col := "assignees"

	jsonArray := func(ids ...string) string {
		if ids == nil {
			ids = []string{}
		}
		b, err := json.Marshal(ids)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	sqlTextParam := func(idx int, jsonVal string) string {
		return fmt.Sprintf(".param set ?%d '%s'", idx, strings.ReplaceAll(jsonVal, "'", "''"))
	}
	sqlIntParam := func(idx int, v int) string {
		return fmt.Sprintf(".param set ?%d %d", idx, v)
	}
	runScript := func(t *testing.T, script string) []string {
		t.Helper()
		file := filepath.Join(t.TempDir(), "test.sql")
		if err := os.WriteFile(file, []byte(script), 0o644); err != nil {
			t.Fatal(err)
		}
		out, err := exec.Command(sqlite3Bin, "-bail", "-list", "-noheader", "-separator", "|", ":memory:", ".read "+file).CombinedOutput()
		if err != nil {
			t.Fatalf("sqlite3 failed: %v\nscript:\n%s\noutput:\n%s", err, script, out)
		}
		trimmed := strings.TrimRight(string(out), "\r\n")
		if trimmed == "" {
			return nil
		}
		return strings.Split(trimmed, "\n")
	}

	addSet1 := fmt.Sprintf(c.ListAddSet, col, col, 1, col)
	addChanged1 := fmt.Sprintf(c.ListAddChanged, 1, col)
	addWithinMax12 := fmt.Sprintf(c.ListAddWithinMax, col, 1, col, 2)
	removeSet1 := fmt.Sprintf(c.ListRemoveSet, col, col, 1)
	removeChanged1 := fmt.Sprintf(c.ListRemoveChanged, col, 1)
	patchSet12 := fmt.Sprintf(c.ListPatchSet, col, col, 1, 2, col)
	patchWithinMax123 := fmt.Sprintf(c.ListPatchWithinMax, col, col, 1, 2, col, 3)

	t.Run("null_initial_add_one", func(t *testing.T) {
		script := strings.Join([]string{
			`CREATE TABLE task (id TEXT PRIMARY KEY, assignees TEXT);`,
			`INSERT INTO task VALUES ('r1', NULL);`,
			`.param init`,
			sqlTextParam(1, jsonArray(u1)),
			sqlIntParam(2, 1),
			fmt.Sprintf(`SELECT 'guards', %s, %s FROM task WHERE id = 'r1';`, addChanged1, addWithinMax12),
			sqlIntParam(2, 0),
			fmt.Sprintf(`SELECT 'max0', %s FROM task WHERE id = 'r1';`, addWithinMax12),
			sqlIntParam(2, 1),
			fmt.Sprintf(`UPDATE task SET %s WHERE id = 'r1' AND %s AND %s;`, addSet1, addChanged1, addWithinMax12),
			`SELECT 'after', changes(), typeof(assignees), assignees FROM task WHERE id = 'r1';`,
		}, "\n")
		got := runScript(t, script)
		want := []string{
			"guards|1|1",
			"max0|0",
			"after|1|text|" + jsonArray(u1),
		}
		if !slices.Equal(got, want) {
			t.Fatalf("got %v, want %v", got, want)
		}
	})

	t.Run("null_initial_add_multiple", func(t *testing.T) {
		script := strings.Join([]string{
			`CREATE TABLE task (id TEXT PRIMARY KEY, assignees TEXT);`,
			`INSERT INTO task VALUES ('r1', NULL);`,
			`.param init`,
			sqlTextParam(1, jsonArray(u3, u1, u2)),
			sqlIntParam(2, 2),
			fmt.Sprintf(`SELECT 'max2', %s, %s FROM task WHERE id = 'r1';`, addChanged1, addWithinMax12),
			sqlIntParam(2, 3),
			fmt.Sprintf(`UPDATE task SET %s WHERE id = 'r1' AND %s AND %s;`, addSet1, addChanged1, addWithinMax12),
			`SELECT 'after', changes(), typeof(assignees), assignees FROM task WHERE id = 'r1';`,
		}, "\n")
		got := runScript(t, script)
		want := []string{
			"max2|1|0",
			"after|1|text|" + jsonArray(u3, u1, u2),
		}
		if !slices.Equal(got, want) {
			t.Fatalf("got %v, want %v", got, want)
		}
	})

	t.Run("null_initial_remove_noop", func(t *testing.T) {
		script := strings.Join([]string{
			`CREATE TABLE task (id TEXT PRIMARY KEY, assignees TEXT);`,
			`INSERT INTO task VALUES ('r1', NULL);`,
			`.param init`,
			sqlTextParam(1, jsonArray(u1)),
			fmt.Sprintf(`SELECT 'changed', %s FROM task WHERE id = 'r1';`, removeChanged1),
			fmt.Sprintf(`UPDATE task SET %s WHERE id = 'r1' AND %s;`, removeSet1, removeChanged1),
			`SELECT 'guarded', changes(), typeof(assignees), COALESCE(assignees, '<NULL>') FROM task WHERE id = 'r1';`,
			fmt.Sprintf(`UPDATE task SET %s WHERE id = 'r1';`, removeSet1),
			`SELECT 'unguarded', changes(), typeof(assignees), assignees FROM task WHERE id = 'r1';`,
		}, "\n")
		got := runScript(t, script)
		want := []string{
			"changed|0",
			"guarded|0|null|<NULL>",
			"unguarded|1|text|[]",
		}
		if !slices.Equal(got, want) {
			t.Fatalf("got %v, want %v", got, want)
		}
	})

	t.Run("existing_idempotent_readd_and_mixed_add_order", func(t *testing.T) {
		script := strings.Join([]string{
			`CREATE TABLE task (id TEXT PRIMARY KEY, assignees TEXT);`,
			fmt.Sprintf(`INSERT INTO task VALUES ('r1', '%s');`, jsonArray(u2, u1)),
			`.param init`,
			// Idempotent re-add of existing id(s).
			sqlTextParam(1, jsonArray(u1)),
			fmt.Sprintf(`SELECT 'readd1', %s FROM task WHERE id = 'r1';`, addChanged1),
			sqlTextParam(1, jsonArray(u1, u2)),
			fmt.Sprintf(`SELECT 'readd2', %s FROM task WHERE id = 'r1';`, addChanged1),
			fmt.Sprintf(`UPDATE task SET %s WHERE id = 'r1' AND %s;`, addSet1, addChanged1),
			`SELECT 'after_readd_guarded', changes(), assignees FROM task WHERE id = 'r1';`,
			// Even unguarded ListAddSet does not duplicate or reorder existing items.
			fmt.Sprintf(`UPDATE task SET %s WHERE id = 'r1';`, addSet1),
			`SELECT 'after_readd_unguarded', assignees FROM task WHERE id = 'r1';`,
			// Add mix of existing + new: preserves existing order, appends only new in order.
			sqlTextParam(1, jsonArray(u1, u4, u2, u3)),
			fmt.Sprintf(`SELECT 'mixed_changed', %s FROM task WHERE id = 'r1';`, addChanged1),
			fmt.Sprintf(`UPDATE task SET %s WHERE id = 'r1' AND %s;`, addSet1, addChanged1),
			`SELECT 'after_mixed', changes(), assignees FROM task WHERE id = 'r1';`,
		}, "\n")
		got := runScript(t, script)
		want := []string{
			"readd1|0",
			"readd2|0",
			"after_readd_guarded|0|" + jsonArray(u2, u1),
			"after_readd_unguarded|" + jsonArray(u2, u1),
			"mixed_changed|1",
			"after_mixed|1|" + jsonArray(u2, u1, u4, u3),
		}
		if !slices.Equal(got, want) {
			t.Fatalf("got %v, want %v", got, want)
		}
	})

	t.Run("existing_add_within_max_boundary", func(t *testing.T) {
		script := strings.Join([]string{
			`CREATE TABLE task (id TEXT PRIMARY KEY, assignees TEXT);`,
			fmt.Sprintf(`INSERT INTO task VALUES ('r1', '%s');`, jsonArray(u1, u2)),
			`.param init`,
			sqlIntParam(2, 2),
			// At max=2: existing id is within max (2 + 0 <= 2), new id exceeds max (2 + 1 <= 2 is false).
			sqlTextParam(1, jsonArray(u1)),
			fmt.Sprintf(`SELECT 'at_max_existing', %s, %s FROM task WHERE id = 'r1';`, addWithinMax12, addChanged1),
			sqlTextParam(1, jsonArray(u3)),
			fmt.Sprintf(`SELECT 'at_max_new', %s, %s FROM task WHERE id = 'r1';`, addWithinMax12, addChanged1),
			fmt.Sprintf(`UPDATE task SET %s WHERE id = 'r1' AND %s;`, addSet1, addWithinMax12),
			`SELECT 'after_blocked', changes(), assignees FROM task WHERE id = 'r1';`,
			// Mixed existing + 1 new: exceeds max=2 (2 + 1 = 3), fits max=3 (2 + 1 = 3).
			sqlTextParam(1, jsonArray(u2, u3)),
			fmt.Sprintf(`SELECT 'mixed_max2', %s FROM task WHERE id = 'r1';`, addWithinMax12),
			sqlIntParam(2, 3),
			fmt.Sprintf(`SELECT 'mixed_max3', %s FROM task WHERE id = 'r1';`, addWithinMax12),
			fmt.Sprintf(`UPDATE task SET %s WHERE id = 'r1' AND %s;`, addSet1, addWithinMax12),
			`SELECT 'after_allowed', changes(), assignees FROM task WHERE id = 'r1';`,
		}, "\n")
		got := runScript(t, script)
		want := []string{
			"at_max_existing|1|0",
			"at_max_new|0|1",
			"after_blocked|0|" + jsonArray(u1, u2),
			"mixed_max2|0",
			"mixed_max3|1",
			"after_allowed|1|" + jsonArray(u1, u2, u3),
		}
		if !slices.Equal(got, want) {
			t.Fatalf("got %v, want %v", got, want)
		}
	})

	t.Run("remove_existing_absent_and_last_element", func(t *testing.T) {
		script := strings.Join([]string{
			`CREATE TABLE task (id TEXT PRIMARY KEY, assignees TEXT);`,
			fmt.Sprintf(`INSERT INTO task VALUES ('r1', '%s');`, jsonArray(u1, u2, u3)),
			`.param init`,
			// Remove absent id -> ListRemoveChanged is false.
			sqlTextParam(1, jsonArray(u4)),
			fmt.Sprintf(`SELECT 'absent', %s FROM task WHERE id = 'r1';`, removeChanged1),
			fmt.Sprintf(`UPDATE task SET %s WHERE id = 'r1' AND %s;`, removeSet1, removeChanged1),
			`SELECT 'after_absent', changes(), assignees FROM task WHERE id = 'r1';`,
			// Remove middle existing + absent -> ListRemoveChanged is true, preserves remaining order.
			sqlTextParam(1, jsonArray(u2, u5)),
			fmt.Sprintf(`SELECT 'middle', %s FROM task WHERE id = 'r1';`, removeChanged1),
			fmt.Sprintf(`UPDATE task SET %s WHERE id = 'r1' AND %s;`, removeSet1, removeChanged1),
			`SELECT 'after_middle', changes(), assignees FROM task WHERE id = 'r1';`,
			// Remove remaining elements -> empty JSON array '[]' (text, NOT NULL).
			sqlTextParam(1, jsonArray(u1, u3)),
			fmt.Sprintf(`SELECT 'last', %s FROM task WHERE id = 'r1';`, removeChanged1),
			fmt.Sprintf(`UPDATE task SET %s WHERE id = 'r1' AND %s;`, removeSet1, removeChanged1),
			`SELECT 'after_last', changes(), typeof(assignees), assignees FROM task WHERE id = 'r1';`,
		}, "\n")
		got := runScript(t, script)
		want := []string{
			"absent|0",
			"after_absent|0|" + jsonArray(u1, u2, u3),
			"middle|1",
			"after_middle|1|" + jsonArray(u1, u3),
			"last|1",
			"after_last|1|text|[]",
		}
		if !slices.Equal(got, want) {
			t.Fatalf("got %v, want %v", got, want)
		}
	})

	t.Run("patch_combined_disjoint_and_within_max_at_boundary", func(t *testing.T) {
		script := strings.Join([]string{
			`CREATE TABLE task (id TEXT PRIMARY KEY, assignees TEXT);`,
			fmt.Sprintf(`INSERT INTO task VALUES ('r1', '%s');`, jsonArray(u1, u2)),
			`.param init`,
			sqlIntParam(3, 2),
			// At max=2: remove 1 present (u1) + add 1 new (u3) -> 2 - 1 + 1 = 2 <= 2 (TRUE).
			sqlTextParam(1, jsonArray(u1)),
			sqlTextParam(2, jsonArray(u3)),
			fmt.Sprintf(`SELECT 'swap_at_max', %s FROM task WHERE id = 'r1';`, patchWithinMax123),
			fmt.Sprintf(`UPDATE task SET %s WHERE id = 'r1' AND %s;`, patchSet12, patchWithinMax123),
			`SELECT 'after_swap', changes(), assignees FROM task WHERE id = 'r1';`,
			// At max=2: remove 1 ABSENT (u5) + add 1 new (u4) -> 2 - 0 + 1 = 3 <= 2 (FALSE).
			sqlTextParam(1, jsonArray(u5)),
			sqlTextParam(2, jsonArray(u4)),
			fmt.Sprintf(`SELECT 'absent_remove_new_add', %s FROM task WHERE id = 'r1';`, patchWithinMax123),
			fmt.Sprintf(`UPDATE task SET %s WHERE id = 'r1' AND %s;`, patchSet12, patchWithinMax123),
			`SELECT 'after_blocked1', changes(), assignees FROM task WHERE id = 'r1';`,
			// At max=2: remove 1 present (u2) + add [existing u3, new u4] (disjoint from remove) -> 2 - 1 + 1 = 2 <= 2 (TRUE), no dup of u3.
			sqlTextParam(1, jsonArray(u2)),
			sqlTextParam(2, jsonArray(u3, u4)),
			fmt.Sprintf(`SELECT 'remove1_add_existing_and_new', %s FROM task WHERE id = 'r1';`, patchWithinMax123),
			fmt.Sprintf(`UPDATE task SET %s WHERE id = 'r1' AND %s;`, patchSet12, patchWithinMax123),
			`SELECT 'after_dedup_swap', changes(), assignees FROM task WHERE id = 'r1';`,
			// At max=2: remove 1 present (u3) + add 2 new (u1, u5) -> 2 - 1 + 2 = 3 <= 2 (FALSE).
			sqlTextParam(1, jsonArray(u3)),
			sqlTextParam(2, jsonArray(u1, u5)),
			fmt.Sprintf(`SELECT 'remove1_add2_over_max', %s FROM task WHERE id = 'r1';`, patchWithinMax123),
			fmt.Sprintf(`UPDATE task SET %s WHERE id = 'r1' AND %s;`, patchSet12, patchWithinMax123),
			`SELECT 'after_blocked2', changes(), assignees FROM task WHERE id = 'r1';`,
		}, "\n")
		got := runScript(t, script)
		want := []string{
			"swap_at_max|1",
			"after_swap|1|" + jsonArray(u2, u3),
			"absent_remove_new_add|0",
			"after_blocked1|0|" + jsonArray(u2, u3),
			"remove1_add_existing_and_new|1",
			"after_dedup_swap|1|" + jsonArray(u3, u4),
			"remove1_add2_over_max|0",
			"after_blocked2|0|" + jsonArray(u3, u4),
		}
		if !slices.Equal(got, want) {
			t.Fatalf("got %v, want %v", got, want)
		}
	})

	t.Run("patch_from_null_and_to_empty", func(t *testing.T) {
		script := strings.Join([]string{
			`CREATE TABLE task (id TEXT PRIMARY KEY, assignees TEXT);`,
			`INSERT INTO task VALUES ('r1', NULL);`,
			`.param init`,
			sqlTextParam(1, jsonArray(u1)),
			sqlTextParam(2, jsonArray(u2, u3)),
			sqlIntParam(3, 2),
			fmt.Sprintf(`SELECT 'from_null', %s FROM task WHERE id = 'r1';`, patchWithinMax123),
			fmt.Sprintf(`UPDATE task SET %s WHERE id = 'r1' AND %s;`, patchSet12, patchWithinMax123),
			`SELECT 'after_from_null', typeof(assignees), assignees FROM task WHERE id = 'r1';`,
			// Patch removing all elements with empty add -> '[]' (text, NOT NULL).
			sqlTextParam(1, jsonArray(u2, u3)),
			sqlTextParam(2, jsonArray()),
			fmt.Sprintf(`SELECT 'to_empty', %s FROM task WHERE id = 'r1';`, patchWithinMax123),
			fmt.Sprintf(`UPDATE task SET %s WHERE id = 'r1' AND %s;`, patchSet12, patchWithinMax123),
			`SELECT 'after_to_empty', typeof(assignees), assignees FROM task WHERE id = 'r1';`,
		}, "\n")
		got := runScript(t, script)
		want := []string{
			"from_null|1",
			"after_from_null|text|" + jsonArray(u2, u3),
			"to_empty|1",
			"after_to_empty|text|[]",
		}
		if !slices.Equal(got, want) {
			t.Fatalf("got %v, want %v", got, want)
		}
	})

	t.Run("multi_row_correlated_update", func(t *testing.T) {
		script := strings.Join([]string{
			`CREATE TABLE task (id TEXT PRIMARY KEY, assignees TEXT);`,
			fmt.Sprintf(`INSERT INTO task VALUES ('r1', '%s');`, jsonArray(u1)),
			fmt.Sprintf(`INSERT INTO task VALUES ('r2', '%s');`, jsonArray(u2)),
			`INSERT INTO task VALUES ('r3', NULL);`,
			`.param init`,
			sqlTextParam(1, jsonArray(u1, u3)),
			fmt.Sprintf(`UPDATE task SET %s WHERE %s;`, addSet1, addChanged1),
			`SELECT id, assignees FROM task ORDER BY id;`,
		}, "\n")
		got := runScript(t, script)
		want := []string{
			"r1|" + jsonArray(u1, u3),
			"r2|" + jsonArray(u2, u1, u3),
			"r3|" + jsonArray(u1, u3),
		}
		if !slices.Equal(got, want) {
			t.Fatalf("got %v, want %v", got, want)
		}
	})
}
