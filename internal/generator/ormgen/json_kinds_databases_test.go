package ormgen

import (
	"os"
	"strings"
	"testing"
)

// TestGeneratedJSONKindsOnBothDatabases generates the ORM module of
// fixture-json-kinds-db with its repositories on Postgres and on SQLite, and
// runs one script through each, over the DDL the build writes for it: a nil
// list or map is stored as its default or as empty, never as JSON's null, in a
// row and in a queue's message; the columns' defaults are the schema's; and the
// database refuses any other kind of JSON than a column's type says, whoever
// writes it. The Postgres half runs on the database
// SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL names, and is skipped without it.
func TestGeneratedJSONKindsOnBothDatabases(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping compile check in -short mode")
	}
	out := runSQLiteModuleTest(t, "fixture-json-kinds-db", jsonKindsORMTest, "TestJSONKinds")
	if os.Getenv("SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL") != "" && !strings.Contains(out, "--- PASS: TestJSONKinds/postgres") {
		t.Fatalf("the script did not run on Postgres:\n%s", out)
	}
}

var jsonKindsORMTest = `package orm

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	types "example.com/schemas/types/go/fixture-json-kinds-db"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	_ "modernc.org/sqlite"
)

// jsonKindsColumns are the parcel's JSON columns, whose text the script reads
// past the repository.
var jsonKindsColumns = []string{"tags", "stops", "grid", "marks", "steps", "labels", "address", "former", "notes", "payload", "extra", "rules", "limits", "seen"}

type jsonKindsDatabase struct {
	parcels ParcelRepositoryInterface
	depots  DepotRepositoryInterface
	// stored is the one parcel's columns as compact JSON text, "" for NULL.
	stored func() map[string]string
	// set writes value, a JSON text, to a column with SQL.
	set func(column, value string) error
	// defaults replaces the parcel by one that leaves its defaults to the
	// database.
	defaults func() error
	// send enqueues a message, and sent is what its columns hold.
	send func(msg *types.ParcelLeft) error
	sent func() [4]string
}

const jsonKindsInsert = "INSERT INTO parcel (tags, stops, grid, steps, labels, address, payload) VALUES ('[]', '[]', '[]', '[1]', '{}', '{}', '1')"

func jsonKindsText(t *testing.T, cells []sql.NullString) map[string]string {
	t.Helper()
	out := map[string]string{}
	for i, cell := range cells {
		if !cell.Valid {
			out[jsonKindsColumns[i]] = ""
			continue
		}
		var value any
		if err := json.Unmarshal([]byte(cell.String), &value); err != nil {
			t.Fatalf("%s holds %q: %v", jsonKindsColumns[i], cell.String, err)
		}
		text, _ := json.Marshal(value)
		out[jsonKindsColumns[i]] = string(text)
	}
	return out
}

func TestJSONKinds(t *testing.T) {
	cells := func() ([]sql.NullString, []any) {
		values := make([]sql.NullString, len(jsonKindsColumns))
		into := make([]any, len(values))
		for i := range values {
			into[i] = &values[i]
		}
		return values, into
	}
	t.Run("postgres", func(t *testing.T) {` + strings.Replace(pageTestSetup, "PREFIX", "json_kinds_orm", 1) + `
		jsonKindsScript(t, jsonKindsDatabase{db.Parcel, db.Depot,
			func() map[string]string {
				values, into := cells()
				if err := pool.QueryRow(ctx, "SELECT "+strings.Join(jsonKindsColumns, "::text, ")+"::text FROM parcel").Scan(into...); err != nil {
					t.Fatal(err)
				}
				return jsonKindsText(t, values)
			},
			func(column, value string) error {
				_, err := pool.Exec(ctx, "UPDATE parcel SET "+column+" = '"+value+"'::jsonb")
				return err
			},
			func() error {
				_, err := pool.Exec(ctx, "DELETE FROM parcel; "+jsonKindsInsert)
				return err
			},
			func(msg *types.ParcelLeft) error {
				return db.Transaction(ctx, func(tx TxInterface) error { return EnqueueParcelLeft(ctx, tx, msg) })
			},
			func() (held [4]string) {
				if err := pool.QueryRow(ctx, "SELECT stops::text, labels::text, signs::text, rules::text FROM parcel_left_queue").Scan(&held[0], &held[1], &held[2], &held[3]); err != nil {
					t.Fatal(err)
				}
				return held
			}})
	})
	t.Run("sqlite", func(t *testing.T) {
		ctx := context.Background()
		ddl, err := os.ReadFile("testdata/sqlite.sql")
		if err != nil {
			t.Fatal(err)
		}
		raw, err := sql.Open("sqlite", SQLiteDSN(filepath.Join(t.TempDir(), "json_kinds.sqlite")))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := raw.ExecContext(ctx, string(ddl)); err != nil {
			t.Fatal(err)
		}
		db, err := OpenSQLite(ctx, raw)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		jsonKindsScript(t, jsonKindsDatabase{db.Parcel, db.Depot,
			func() map[string]string {
				values, into := cells()
				if err := raw.QueryRowContext(ctx, "SELECT "+strings.Join(jsonKindsColumns, ", ")+" FROM parcel").Scan(into...); err != nil {
					t.Fatal(err)
				}
				return jsonKindsText(t, values)
			},
			func(column, value string) error {
				_, err := raw.ExecContext(ctx, "UPDATE parcel SET "+column+" = '"+value+"'")
				return err
			},
			func() error {
				_, err := raw.ExecContext(ctx, "DELETE FROM parcel; "+jsonKindsInsert)
				return err
			},
			func(msg *types.ParcelLeft) error { return EnqueueParcelLeftSQLite(ctx, raw, msg) },
			func() (held [4]string) {
				if err := raw.QueryRowContext(ctx, "SELECT stops, labels, signs, rules FROM parcel_left_queue").Scan(&held[0], &held[1], &held[2], &held[3]); err != nil {
					t.Fatal(err)
				}
				return held
			}})
	})
}

func jsonKindsScript(t *testing.T, db jsonKindsDatabase) {
	user, err := types.ParseIdentityUUID(uuid.NewString())
	if err != nil {
		t.Fatal(err)
	}
	ctx := WithUserID(context.Background(), user)
	holds := func(step string, want map[string]string) {
		t.Helper()
		got := db.stored()
		for column, value := range want {
			if got[column] != value {
				t.Errorf("%s: %s holds %q, want %q", step, column, got[column], value)
			}
		}
	}

	// Lists and maps that are nil, which a create does not set.
	home := types.Address{Street: "1 Main St", City: "Oslo"}
	parcel := &types.Parcel{Steps: []string{"pack"}, Address: home, Payload: types.GenericJSON("1")}
	row, err := db.parcels.CreateOne(ctx, parcel)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	holds("a create", map[string]string{
		"tags": "[]", "stops": "[]", "grid": "[]", "marks": "", "steps": ` + "`" + `["pack"]` + "`" + `, "labels": "{}",
		"address": ` + "`" + `{"city":"Oslo","street":"1 Main St"}` + "`" + `, "former": "", "notes": "", "payload": "1", "extra": "",
		"rules": ` + "`" + `["weigh","seal"]` + "`" + `, "limits": ` + "`" + `{"height":3,"weight":20}` + "`" + `, "seen": "[]",
	})
	if row.Tags == nil || row.Labels == nil || len(row.Tags) != 0 || len(row.Labels) != 0 || row.Marks != nil {
		t.Fatalf("the create returned %+v", row)
	}

	// An update sets a nil list or map to an empty one, an optional one too,
	// which SetNull alone sets to NULL.
	var none []string
	var noStops []types.Address
	var noGrid [][]float64
	var noLabels map[string]string
	empty := []string{}
	if _, err := db.parcels.UpdateOne(ctx, *row.Id, &ParcelUpdate{Tags: &none, Stops: &noStops, Grid: &noGrid, Marks: &none, Labels: &noLabels, Rules: &none, Seen: &empty}); err != nil {
		t.Fatalf("update: %v", err)
	}
	holds("an update to nil", map[string]string{"tags": "[]", "stops": "[]", "grid": "[]", "marks": "[]", "labels": "{}", "rules": "[]", "seen": "[]"})
	if _, err := db.parcels.UpdateOne(ctx, *row.Id, &ParcelUpdate{MarksSetNull: true}); err != nil {
		t.Fatalf("update to NULL: %v", err)
	}
	holds("an update to NULL", map[string]string{"marks": ""})

	// An empty list or map that a create sets stays empty, and one of many rows
	// takes its defaults as one row does.
	many, err := db.parcels.CreateMany(ctx, []*types.Parcel{
		{Steps: []string{"a"}, Address: home, Payload: types.GenericJSON("1"), Rules: []string{}, Limits: map[string]float64{}},
		{Steps: []string{"b"}, Address: home, Payload: types.GenericJSON("1")},
	})
	if err != nil {
		t.Fatalf("create many: %v", err)
	}
	if len(many[0].Rules) != 0 || len(many[0].Limits) != 0 || strings.Join(many[1].Rules, ",") != "weigh,seal" || many[1].Limits["weight"] != 20 {
		t.Errorf("the rows hold %v, %v and %v, %v", many[0].Rules, many[0].Limits, many[1].Rules, many[1].Limits)
	}

	// A scalar that is a map (Generic.StringMap) is stored and read as one.
	for name, tc := range map[string]struct{ given, want types.GenericStringMap }{
		"a nil one": {nil, types.GenericStringMap{}},
		"a full one": {types.GenericStringMap{"door": "left"}, types.GenericStringMap{"door": "left"}},
	} {
		depot, err := db.depots.CreateOne(ctx, &types.Depot{Signs: tc.given, Changes: []types.GenericJSON{}})
		if err != nil {
			t.Fatalf("create a depot with %s: %v", name, err)
		}
		if depot, err = db.depots.GetOne(ctx, *depot.Id, nil); err != nil || depot.Signs == nil || !maps.Equal(depot.Signs, tc.want) {
			t.Errorf("a depot with %s holds %#v, %v", name, depot, err)
			continue
		}
		var none types.GenericStringMap
		if depot, err = db.depots.UpdateOne(ctx, *depot.Id, &DepotUpdate{Signs: &none}); err != nil || depot.Signs == nil || len(depot.Signs) != 0 {
			t.Errorf("a depot with %s, updated to nil: %#v, %v", name, depot, err)
		}
	}

	// A row written with SQL takes the schema's defaults.
	if err := db.defaults(); err != nil {
		t.Fatalf("set the defaults: %v", err)
	}
	holds("the defaults", map[string]string{"rules": ` + "`" + `["weigh","seal"]` + "`" + `, "limits": ` + "`" + `{"height":3,"weight":20}` + "`" + `, "seen": "[]"})

	// The database holds each column to its kind, a list to its length.
	kinds := map[string]string{"list": "[]", "object": "{}", "null": "null", "text": ` + "`" + `"a"` + "`" + `, "number": "1", "boolean": "true"}
	for column, kind := range map[string]string{
		"tags": "list", "stops": "list", "grid": "list", "marks": "list", "rules": "list", "seen": "list",
		"labels": "object", "address": "object", "former": "object", "notes": "object", "limits": "object",
	} {
		for other, value := range kinds {
			if err := db.set(column, value); (err == nil) != (other == kind) {
				t.Errorf("%s takes a JSON %s: %v", column, other, err)
			}
		}
	}
	for value, takes := range map[string]bool{
		` + "`" + `["a"]` + "`" + `: true, ` + "`" + `["a","b","c"]` + "`" + `: true, "[]": false, ` + "`" + `["a","b","c","d"]` + "`" + `: false, "{}": false, "null": false, "1": false,
	} {
		err := db.set("steps", value)
		if (err == nil) != takes {
			t.Errorf("steps takes %s: %v", value, err)
		}
		if err != nil && !strings.Contains(strings.ToLower(err.Error()), "check constraint") {
			t.Errorf("steps refuses %s with %v, not by its check", value, err)
		}
	}
	for _, column := range []string{"payload", "extra"} {
		for other, value := range kinds {
			if err := db.set(column, value); err != nil {
				t.Errorf("%s refuses a JSON %s: %v", column, other, err)
			}
		}
	}

	// A message stores a nil list or map as a row does.
	if err := db.send(&types.ParcelLeft{ParcelId: user}); err != nil {
		t.Fatalf("send a message: %v", err)
	}
	if held := db.sent(); held != [4]string{"[]", "{}", "{}", ` + "`" + `["sign"]` + "`" + `} {
		t.Fatalf("the message holds %q", held)
	}

	// A list with a least length has no empty value, so a nil one is refused.
	parcel.Steps = nil
	if _, err := db.parcels.CreateOne(ctx, parcel); err == nil || !strings.Contains(strings.ToLower(err.Error()), "check constraint") {
		t.Fatalf("a create without the steps it needs: %v", err)
	}
}
`
