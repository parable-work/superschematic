package sqlmigrate

import (
	"fmt"
	"strings"
	"testing"
)

// TestErasureFenceReachesEveryTable: a fenced root refuses writes to every
// table whose rows its purge deletes, however many hops from it, and leaves
// another root's rows, and the rows it keeps, alone (#926).
func TestErasureFenceReachesEveryTable(t *testing.T) {
	create, err := CreateSQL(plBuildShareModel(t, "fixture-erasure-db", Postgres, nil))
	if err != nil {
		t.Fatal(err)
	}
	id := func(kind string, n int) string { return fmt.Sprintf("%s0000000-0000-4000-8000-%012d", kind, n) }
	task := func(n, project int) string {
		return fmt.Sprintf("INSERT INTO task (task_id, project_id, title) VALUES ('%s', '%s', 't');", id("c", n), id("b", project))
	}
	var seed strings.Builder
	for n := 1; n <= 2; n++ {
		fmt.Fprintf(&seed, "INSERT INTO workspace (id, name) VALUES ('%s', 'w');\n", id("a", n))
		fmt.Fprintf(&seed, "INSERT INTO project (id, workspace_id, name) VALUES ('%s', '%s', 'p');\n%s\n", id("b", n), id("a", n), task(n, n))
	}
	fmt.Fprintf(&seed, "INSERT INTO erasure_request (id, root_type, root_id, stage) VALUES ('%s', 'Workspace', '%s', 'fenced');\nSELECT 1;", id("d", 1), id("a", 1))
	const refused = "root_fenced"
	cases := []struct{ sql, want string }{
		{seed.String(), "1"},
		{fmt.Sprintf("UPDATE project SET name = 'x' WHERE id = '%s';", id("b", 1)), refused},
		{task(3, 1), refused},
		{fmt.Sprintf("UPDATE task SET title = 'x' WHERE task_id = '%s';", id("c", 1)), refused},
		{fmt.Sprintf("DELETE FROM task WHERE task_id = '%s';", id("c", 1)), refused},
		{task(4, 2) + fmt.Sprintf("\nUPDATE task SET title = 'x' WHERE project_id = '%s';\nSELECT count(*) FROM task WHERE title = 'x';", id("b", 2)), "2"},
		{fmt.Sprintf("INSERT INTO receipt (id, workspace_id, total) VALUES ('%s', '%s', 1);\nSELECT count(*) FROM receipt;", id("e", 1), id("a", 1)), "1"},
		{fmt.Sprintf("BEGIN;\nSET LOCAL app.erasure_bypass = 'on';\nDELETE FROM task WHERE task_id = '%s';\nCOMMIT;\nSELECT count(*) FROM task;", id("c", 1)), "2"},
	}
	scripts := make([]string, len(cases))
	for i, c := range cases {
		scripts[i] = c.sql
	}
	for i, answer := range plBuildScripts(t, Postgres, create, scripts) {
		if want := cases[i].want; answer != want && (want != refused || !strings.Contains(answer, refused)) {
			t.Errorf("%s\nanswered %s\nwant %s", cases[i].sql, answer, want)
		}
	}
}
