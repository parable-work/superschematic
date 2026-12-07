package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	migrate "github.com/parable-work/superschematic/runtime/migrate/go"
	"github.com/parable-work/superschematic/runtime/migrate/go/internal/testdb"
)

// The read documents the console of a stack writes (#700) for a shop's
// orders, their history and their queue, checked in as goldens beside the
// create.sql of the model they run on (internal/console/testdata/golden).

// consoleGolden is the path of a golden of the console in dialect.
func consoleGolden(dialect migrate.Dialect, name string) string {
	return filepath.Join(repoRoot, "internal", "console", "testdata", "golden", string(dialect), name)
}

// consoleRows are four orders, three with a note, each with a card number:
// every masked value holds SECRET, which no read may print.
const consoleRows = `INSERT INTO "order" (id, total, status, paid, card_number, note) VALUES
  ('aaaaaaaa-0000-4000-8000-000000000001', 5, 'placed', TRUE, 'SECRET-CARD-1', NULL),
  ('aaaaaaaa-0000-4000-8000-000000000002', 20, 'shipped', TRUE, 'SECRET-CARD-2', 'SECRET-NOTE-2'),
  ('aaaaaaaa-0000-4000-8000-000000000003', 30, 'placed', FALSE, 'SECRET-CARD-3', 'SECRET-NOTE-3'),
  ('aaaaaaaa-0000-4000-8000-000000000004', 40, 'cancelled', NULL, 'SECRET-CARD-4', 'SECRET-NOTE-4')`

// consoleMessages are the queue's messages: two waiting, one claimed and
// one dead.
const consoleMessages = `INSERT INTO order_placed_queue (id, order_id, state, attempts, last_error) VALUES
  ('bbbbbbbb-0000-4000-8000-000000000001', 'aaaaaaaa-0000-4000-8000-000000000001', 'ready', 0, NULL),
  ('bbbbbbbb-0000-4000-8000-000000000002', 'aaaaaaaa-0000-4000-8000-000000000002', 'ready', 0, NULL),
  ('bbbbbbbb-0000-4000-8000-000000000003', 'aaaaaaaa-0000-4000-8000-000000000003', 'claimed', 1, NULL),
  ('bbbbbbbb-0000-4000-8000-000000000004', 'aaaaaaaa-0000-4000-8000-000000000004', 'dead', 3, 'boom')`

// consoleRead runs the golden read document name on dbURL and returns
// what it read, and fails the test when the output holds a masked value.
func consoleRead(t *testing.T, dialect migrate.Dialect, dbURL, name string) migrate.ReadResult {
	t.Helper()
	doc, err := os.ReadFile(consoleGolden(dialect, name+".json"))
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), name+".json")
	if err := os.WriteFile(path, doc, 0o644); err != nil {
		t.Fatal(err)
	}
	out := invoke(t, nil, "read", "--read", path, "--database-url", dbURL).expect(t, exitOK)
	if strings.Contains(out.stdout, "SECRET") {
		t.Errorf("%s printed a masked value: %s", name, out.stdout)
	}
	var result migrate.ReadResult
	if err := json.Unmarshal([]byte(out.stdout), &result); err != nil {
		t.Fatal(err)
	}
	return result
}

// rowsOf is each row of result as its values' JSON, the arrays it reads
// joined, and the total.
func rowsOf(t *testing.T, result migrate.ReadResult) ([]string, int64) {
	t.Helper()
	var rows []string
	for _, raw := range result.Rows {
		var chunks [][]json.RawMessage
		if err := json.Unmarshal(raw, &chunks); err != nil {
			t.Fatal(err)
		}
		var values []string
		for _, chunk := range chunks {
			for _, v := range chunk {
				values = append(values, string(v))
			}
		}
		rows = append(rows, strings.Join(values, " "))
	}
	var total int64 = -1
	if result.Total != nil {
		total = *result.Total
	}
	return rows, total
}

// TestReadConsoleDocuments runs the console's read documents on the shop's
// tables, on SQLite and on Postgres: a page of the orders over 10 with a
// note, the largest first; the orders of two statuses that are paid and
// whose status is like a pattern; the history, whose row image keeps no
// masked key; the queue's counts in each state; and its dead messages. No
// read prints a card number or a note, which the statements read only
// the presence of.
func TestReadConsoleDocuments(t *testing.T) {
	for _, backend := range []testdb.Backend{testdb.SQLite, testdb.Postgres} {
		t.Run(string(backend), func(t *testing.T) {
			dialect := backend.Dialect()
			dbURL := testdb.New(t, backend)
			create, err := os.ReadFile(consoleGolden(dialect, "create.sql"))
			if err != nil {
				t.Fatal(err)
			}
			testdb.Exec(t, dbURL, string(create), consoleRows, consoleMessages)
			// SQLite holds a boolean as 0 or 1 and writes a REAL with its
			// point; Postgres reads a BIGINT as its text, which a JSON number
			// would round.
			yes, no, version, real := "true", "false", `"1"`, ""
			if dialect == migrate.SQLite {
				yes, no, version, real = "1", "0", "1", ".0"
			}

			rows, total := rowsOf(t, consoleRead(t, dialect, dbURL, "order-rows"))
			want := `"aaaaaaaa-0000-4000-8000-000000000003" 30` + real + ` "placed" ` + no + " " + yes + " " + yes + " " + version
			if total != 3 || len(rows) != 1 || rows[0] != want {
				t.Errorf("order-rows: %d %q; want 3 [%s]", total, rows, want)
			}

			rows, total = rowsOf(t, consoleRead(t, dialect, dbURL, "order-in"))
			if total != 2 || len(rows) != 2 || !strings.HasPrefix(rows[0], `"aaaaaaaa-0000-4000-8000-000000000001" 5`+real+` "placed" `+yes+" "+yes+" "+no) ||
				!strings.HasPrefix(rows[1], `"aaaaaaaa-0000-4000-8000-000000000002" 20`+real+` "shipped" `+yes+" "+yes+" "+yes) {
				t.Errorf("order-in: %d %q", total, rows)
			}

			rows, total = rowsOf(t, consoleRead(t, dialect, dbURL, "order-history"))
			if total != 4 || len(rows) != 4 {
				t.Fatalf("order-history: %d %q", total, rows)
			}
			for _, row := range rows {
				if !strings.Contains(row, `"status"`) || strings.Contains(row, "card_number") || strings.Contains(row, `"note"`) {
					t.Errorf("order-history row %s: want its row image without the masked keys", row)
				}
			}

			rows, total = rowsOf(t, consoleRead(t, dialect, dbURL, "queue-counts"))
			if total != -1 || len(rows) != 1 || rows[0] != "2 1 0 1" {
				t.Errorf("queue-counts: %d %q; want ready 2, claimed 1, done 0, dead 1", total, rows)
			}

			rows, total = rowsOf(t, consoleRead(t, dialect, dbURL, "queue-dead"))
			if total != 1 || len(rows) != 1 || !strings.HasPrefix(rows[0], `"bbbbbbbb-0000-4000-8000-000000000004" "aaaaaaaa-0000-4000-8000-000000000004" "dead" 3 `) ||
				!strings.Contains(rows[0], `"boom"`) {
				t.Errorf("queue-dead: %d %q", total, rows)
			}
		})
	}
}
