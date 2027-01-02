package servergen

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
)

// checkD1MigrateRunsOneBatch checks that the D1 admin hook of a running
// bundle, at baseURL, runs a request's statements in one transaction on the
// database of binding: a request that fails keeps none of its statements, so
// the same migration can be sent again, and PRAGMA defer_foreign_keys, which
// starts each step of a SQLite plan that rebuilds a table or drops tables
// that reference one another, lasts to the last statement.
func checkD1MigrateRunsOneBatch(t *testing.T, baseURL, token, binding string) {
	t.Helper()
	send := func(token, body string) (int, string) {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, baseURL+"/__superschematic/admin/d1-migrate", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		answer, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		return resp.StatusCode, string(answer)
	}

	migrate := func(statements ...string) (int, string) {
		t.Helper()
		body, err := json.Marshal(map[string]any{"binding": binding, "statements": statements})
		if err != nil {
			t.Fatal(err)
		}
		return send(token, string(body))
	}

	if status, _ := send("wrong-token", "{"); status != http.StatusNotFound {
		t.Errorf("bad token returned %d, want 404 before parsing", status)
	}
	for _, invalid := range []string{
		"{", "null", `{"statements":[]}`,
		`{"binding":"missing","statements":"SELECT 1"}`,
		`{"binding":"missing","statements":["SELECT 1",null]}`,
	} {
		if status, _ := send(token, invalid); status != http.StatusBadRequest {
			t.Errorf("invalid request %q returned %d, want 400", invalid, status)
		}
	}
	if status, _ := send(token, `{"binding":"missing","statements":[]}`); status != http.StatusNotFound {
		t.Errorf("unknown binding returned %d, want 404", status)
	}
	if status, body := migrate(" ", "\n"); status != http.StatusOK || !strings.Contains(body, `"applied":0`) {
		t.Errorf("blank statements returned %d %s, want zero applied", status, body)
	}

	// The second statement fails, so the first must not stay: the table is
	// then made by a statement that fails on a table that exists.
	const create = "CREATE TABLE batch_kept (id TEXT PRIMARY KEY)"
	if status, body := migrate(create, "INSERT INTO batch_missing (id) VALUES ('a')"); status == http.StatusOK {
		t.Errorf("a migration with a statement that fails answers %d %s", status, body)
	}
	if status, body := migrate(create); status != http.StatusOK {
		t.Errorf("a failed migration kept a statement: sending it again answers %d %s", status, body)
	}

	// A plan drops tables that reference one another in one step.
	if status, body := migrate(
		"CREATE TABLE batch_left (id TEXT PRIMARY KEY, other TEXT REFERENCES batch_right (id))",
		"CREATE TABLE batch_right (id TEXT PRIMARY KEY, other TEXT REFERENCES batch_left (id))",
		"INSERT INTO batch_left (id) VALUES ('l')",
		"INSERT INTO batch_right (id, other) VALUES ('r', 'l')",
		"UPDATE batch_left SET other = 'r'",
	); status != http.StatusOK {
		t.Fatalf("make two tables that reference one another: %d %s", status, body)
	}
	if status, body := migrate("PRAGMA defer_foreign_keys = ON", "DROP TABLE batch_left", "DROP TABLE batch_right"); status != http.StatusOK {
		t.Errorf("drop two tables that reference one another, as a plan does: %d %s", status, body)
	}
}
