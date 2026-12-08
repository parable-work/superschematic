package orm

// The Go repositories of fixture-workflow-db, whose Order composes a
// Workflow and here has typed Encrypted<T> and @blindIndex fields, on a
// SQLite file, as on Postgres (D85, D103, #661): the behaviors' core writes
// the envelopes and tokens each create, update, IfVersion update and
// upsert seals beside the row, a read opens them and a lookup by a token
// finds the row. Each call answers the rows' titles, a value, a status or
// a refusal by kind, and the same answers on Postgres when
// SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL is set.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	types "example.com/schemas/types/go/fixture-workflow-db"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/parable-work/superschematic/runtime/schema/go/fieldcrypt"
	_ "modernc.org/sqlite"
)

// The parity vectors' key (runtime/schema/testdata/fieldcrypt_parity.json).
const behaviorVaultKey = "ZWZnaGlqa2xtbm9wcXJzdHV2d3h5ent8fX5/gIGCg4Q="

type behaviorVaultCall struct {
	name   string
	answer any
}

// behaviorVaultAnswer is what a call answered: its value, or its refusal
// by kind.
func behaviorVaultAnswer(value any, err error) any {
	switch {
	case err == nil:
		return value
	case errors.Is(err, fieldcrypt.ErrNoKeys):
		return "no keys"
	case errors.Is(err, ErrVersionConflict):
		return "version conflict"
	case errors.Is(err, ErrNotFound):
		return "not found"
	}
	return "error: " + err.Error()
}

// behaviorVaultFixture is what the script runs on: the database of either
// dialect opened with a key secret, "" for none, and what a column of an
// order holds.
type behaviorVaultFixture struct {
	open   func(secret string) DatabaseInterface
	stored func(ctx context.Context, column, id string) (*string, error)
}

func behaviorVaultScript(t *testing.T, f behaviorVaultFixture) []behaviorVaultCall {
	t.Helper()
	ctx := context.Background()
	var calls []behaviorVaultCall
	record := func(name string, value any, err error) {
		calls = append(calls, behaviorVaultCall{name: name, answer: behaviorVaultAnswer(value, err)})
	}
	keys, err := fieldcrypt.ParseKeys(behaviorVaultKey)
	if err != nil {
		t.Fatal(err)
	}
	db := f.open(behaviorVaultKey)
	orders := db.GetOrderRepository()
	titles := func(db DatabaseInterface, filter *OrderFilter) (any, error) {
		rows, _, err := db.GetOrderRepository().FindMany(ctx, filter, &OrderFindOptions{Fields: OrderFields{Title: true}, Limit: 10})
		if err != nil {
			return nil, err
		}
		out := []string{}
		for _, row := range rows {
			out = append(out, row.Title)
		}
		sort.Strings(out)
		return out, nil
	}
	summary := func(row *types.Order) string {
		return fmt.Sprintf("%s code=%s status=%s salary=%v secret=%q tags=%q version=%d", row.Title, row.Code, row.Status, row.Salary, row.Secret, row.Tags, row.Version)
	}
	// What the file holds of a cell: an envelope or a token of the key, which
	// holds no plaintext.
	held := func(column string, id *types.IdentityUUID, plain string) string {
		t.Helper()
		value, err := f.stored(ctx, column, id.ToUUID().String())
		if err != nil {
			t.Fatalf("read %s: %v", column, err)
		}
		switch {
		case value == nil:
			return "NULL"
		case plain != "" && strings.Contains(*value, plain):
			return "plaintext"
		case keys.Current(*value):
			return "envelope: " + strings.SplitN(*value, ":", 2)[0]
		case keys.IsCurrentBlindIndex(*value):
			return "token"
		}
		return "other: " + *value
	}
	salary := func(value float64) *OrderFilter {
		return &OrderFilter{Salary: &BlindIndexFilter[float64]{Eq: &value}}
	}
	secret := func(value string) *OrderFilter {
		return &OrderFilter{Secret: &BlindIndexFilter[string]{Eq: &value}}
	}

	// A create through the core seals each encrypted field under the row's
	// key, which it generates, and writes its token beside it.
	desk, err := orders.CreateOne(ctx, &OrderCreate{Title: "desk", Code: "D-1", Salary: 1200.5, Secret: "s-desk", Tags: []string{"oak", "tall"}})
	if err != nil {
		t.Fatalf("create the desk: %v", err)
	}
	record("the created desk", summary(desk), nil)
	record("the file holds the desk's salary", held("salary", desk.Id, "1200.5"), nil)
	record("the file holds the desk's salary_bidx", held("salary_bidx", desk.Id, ""), nil)
	record("the file holds the desk's secret", held("secret", desk.Id, "s-desk"), nil)
	record("the file holds the desk's secret_bidx", held("secret_bidx", desk.Id, ""), nil)
	record("the file holds the desk's tags", held("tags", desk.Id, "oak"), nil)
	chair, err := orders.CreateOne(ctx, &OrderCreate{Title: "chair", Code: "C-1", Salary: 80})
	if err != nil {
		t.Fatalf("create the chair: %v", err)
	}
	record("the created chair", summary(chair), nil)
	record("the file holds the chair's secret", held("secret", chair.Id, ""), nil)
	record("the file holds the chair's tags", held("tags", chair.Id, ""), nil)

	got, err := orders.GetOne(ctx, *desk.Id, nil)
	if err == nil {
		record("get the desk", summary(got), nil)
	} else {
		record("get the desk", nil, err)
	}
	_, err = f.open("").GetOrderRepository().GetOne(ctx, *desk.Id, nil)
	record("get the desk with no keys", nil, err)
	found, err := titles(db, salary(1200.5))
	record("look up the salary 1200.5", found, err)
	found, err = titles(db, secret("s-desk"))
	record("look up the desk's secret", found, err)
	found, err = titles(db, &OrderFilter{Secret: &BlindIndexFilter[string]{IsNull: ptrOf(true)}})
	record("look up the orders with no secret", found, err)

	// An update through the core seals and indexes what it sets under the
	// row, and a null clears the token.
	updated, err := orders.UpdateOne(ctx, *desk.Id, &OrderUpdate{Salary: ptrOf(1500.0)})
	if err == nil {
		record("raise the desk's salary", summary(updated), nil)
	} else {
		record("raise the desk's salary", nil, err)
	}
	found, err = titles(db, salary(1500))
	record("look up the salary 1500", found, err)
	found, err = titles(db, salary(1200.5))
	record("look up the salary 1200.5 after the raise", found, err)
	_, err = orders.UpdateOneIfVersion(ctx, *desk.Id, 1, &OrderUpdate{Secret: ptrOf("s-stale")})
	record("a stale UpdateOneIfVersion of the desk's secret", nil, err)
	versioned, err := orders.UpdateOneIfVersion(ctx, *desk.Id, 2, &OrderUpdate{Secret: ptrOf("s-desk-2")})
	if err == nil {
		record("UpdateOneIfVersion of the desk's secret", summary(versioned), nil)
	} else {
		record("UpdateOneIfVersion of the desk's secret", nil, err)
	}
	found, err = titles(db, secret("s-desk-2"))
	record("look up the desk's new secret", found, err)
	found, err = titles(db, secret("s-desk"))
	record("look up the desk's old secret", found, err)
	cleared, err := orders.UpdateOne(ctx, *desk.Id, &OrderUpdate{SecretSetNull: true})
	if err == nil {
		record("clear the desk's secret", summary(cleared), nil)
	} else {
		record("clear the desk's secret", nil, err)
	}
	record("the file holds the desk's secret_bidx after the null", held("secret_bidx", desk.Id, ""), nil)
	found, err = titles(db, &OrderFilter{Secret: &BlindIndexFilter[string]{IsNull: ptrOf(true)}})
	record("look up the orders with no secret after the null", found, err)

	// An encrypted list is the envelope's text to the core, which it writes
	// as it is: no list it reads element by element (#609).
	retagged, err := orders.UpdateOne(ctx, *desk.Id, &OrderUpdate{Tags: &[]string{"walnut"}})
	if err == nil {
		record("retag the desk", summary(retagged), nil)
	} else {
		record("retag the desk", nil, err)
	}
	record("the file holds the desk's retagged tags", held("tags", desk.Id, "walnut"), nil)

	// An upsert that finds its row updates it through the core, sealed under
	// that row's key; one only if changed that holds its value already
	// leaves the row as it is; one that finds none inserts its row sealed.
	upserted, err := orders.UpsertOneResult(ctx, &OrderCreate{Title: "chair", Code: "C-1", Salary: 1}, OrderUniqueByCode, &OrderUpdate{Salary: ptrOf(90.0), Secret: ptrOf("s-chair")}, nil)
	if err == nil {
		record("upsert the chair's salary and secret", []string{string(upserted.Status), summary(upserted.Row)}, nil)
	} else {
		record("upsert the chair's salary and secret", nil, err)
	}
	found, err = titles(db, salary(90))
	record("look up the salary 90", found, err)
	found, err = titles(db, secret("s-chair"))
	record("look up the chair's secret", found, err)
	upserted, err = orders.UpsertOneResult(ctx, &OrderCreate{Title: "chair", Code: "C-1", Salary: 1}, OrderUniqueByCode, &OrderUpdate{Salary: ptrOf(90.0)}, &UpsertOptions{OnlyIfChanged: true})
	if err == nil {
		record("upsert the chair's salary again, only if changed", []string{string(upserted.Status), summary(upserted.Row)}, nil)
	} else {
		record("upsert the chair's salary again, only if changed", nil, err)
	}
	upserted, err = orders.UpsertOneResult(ctx, &OrderCreate{Title: "chair", Code: "C-1", Salary: 1}, OrderUniqueByCode, &OrderUpdate{Salary: ptrOf(95.0)}, &UpsertOptions{OnlyIfChanged: true})
	if err == nil {
		record("upsert the chair's new salary, only if changed", []string{string(upserted.Status), summary(upserted.Row)}, nil)
	} else {
		record("upsert the chair's new salary, only if changed", nil, err)
	}
	upserted, err = orders.UpsertOneResult(ctx, &OrderCreate{Title: "lamp", Code: "L-1", Salary: 40, Secret: "s-lamp"}, OrderUniqueByCode, &OrderUpdate{Salary: ptrOf(1.0)}, nil)
	if err != nil {
		t.Fatalf("upsert the lamp: %v", err)
	}
	record("upsert the lamp", []string{string(upserted.Status), summary(upserted.Row)}, nil)
	record("the file holds the lamp's secret", held("secret", upserted.Row.Id, "s-lamp"), nil)
	record("the file holds the lamp's secret_bidx", held("secret_bidx", upserted.Row.Id, ""), nil)
	found, err = titles(db, secret("s-lamp"))
	record("look up the lamp's secret", found, err)
	many, err := orders.UpsertMany(ctx, []*OrderCreate{
		{Title: "lamp", Code: "L-1", Salary: 45},
		{Title: "rug", Code: "R-1", Salary: 45, Secret: "s-rug"},
	}, OrderUniqueByCode, OrderFields{Salary: true}, nil)
	if err == nil {
		var out []string
		for _, r := range many {
			out = append(out, string(r.Status)+" "+summary(r.Row))
		}
		record("upsert many", out, nil)
	} else {
		record("upsert many", nil, err)
	}
	found, err = titles(db, salary(45))
	record("look up the salary 45", found, err)

	// A delete through the core.
	err = orders.DeleteOneIfVersion(ctx, *chair.Id, 1)
	record("a stale DeleteOneIfVersion of the chair", nil, err)
	err = orders.DeleteOne(ctx, *chair.Id)
	record("delete the chair", nil, err)
	found, err = titles(db, nil)
	record("every order after the delete", found, err)
	return calls
}

func ptrOf[T any](v T) *T { return &v }

func TestBehaviorVaultOnSQLiteAndPostgres(t *testing.T) {
	ctx := context.Background()
	sqliteDDL, err := os.ReadFile("testdata/sqlite.sql")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := sql.Open("sqlite", SQLiteDSN(filepath.Join(t.TempDir(), "behavior-vault.sqlite")))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = raw.Close() }()
	if _, err := raw.ExecContext(ctx, string(sqliteDDL)); err != nil {
		t.Fatalf("the SQLite DDL: %v", err)
	}
	onSQLite := behaviorVaultScript(t, behaviorVaultFixture{
		open: func(secret string) DatabaseInterface {
			var options []Option
			if secret != "" {
				options = append(options, WithFieldKeys(secret))
			}
			db, err := OpenSQLite(ctx, raw, options...)
			if err != nil {
				t.Fatal(err)
			}
			return db
		},
		stored: func(ctx context.Context, column, id string) (*string, error) {
			var held *string
			err := raw.QueryRowContext(ctx, fmt.Sprintf(`SELECT %s FROM "order" WHERE id = ?1`, column), id).Scan(&held)
			return held, err
		},
	})
	// What the file holds is the envelope or the token, never the
	// plaintext, and a lookup finds what each write indexed.
	want := map[string]any{
		"the file holds the desk's salary":                     "envelope: v2",
		"the file holds the desk's salary_bidx":                "token",
		"the file holds the desk's secret":                     "envelope: v1",
		"the file holds the desk's secret_bidx":                "token",
		"the file holds the desk's tags":                       "envelope: v2",
		"the file holds the chair's tags":                      "NULL",
		"the file holds the desk's retagged tags":              "envelope: v2",
		"retag the desk":                                       `desk code=D-1 status=draft salary=1500 secret="" tags=["walnut"] version=5`,
		"the file holds the chair's secret":                    "NULL",
		"get the desk with no keys":                            "no keys",
		"look up the salary 1200.5":                            []string{"desk"},
		"look up the desk's secret":                            []string{"desk"},
		"look up the orders with no secret":                    []string{"chair"},
		"look up the salary 1500":                              []string{"desk"},
		"look up the salary 1200.5 after the raise":            []string{},
		"a stale UpdateOneIfVersion of the desk's secret":      "version conflict",
		"look up the desk's new secret":                        []string{"desk"},
		"look up the desk's old secret":                        []string{},
		"the file holds the desk's secret_bidx after the null": "NULL",
		"look up the orders with no secret after the null":     []string{"chair", "desk"},
		"look up the salary 90":                                []string{"chair"},
		"look up the chair's secret":                           []string{"chair"},
		"the file holds the lamp's secret":                     "envelope: v1",
		"the file holds the lamp's secret_bidx":                "token",
		"look up the lamp's secret":                            []string{"lamp"},
		"look up the salary 45":                                []string{"lamp", "rug"},
		"a stale DeleteOneIfVersion of the chair":              "version conflict",
		"every order after the delete":                         []string{"desk", "lamp", "rug"},
	}
	for _, call := range onSQLite {
		if w, ok := want[call.name]; ok && !reflect.DeepEqual(call.answer, w) {
			t.Errorf("%s on SQLite: %#v, want %#v", call.name, call.answer, w)
		}
	}

	dsn := os.Getenv("SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL")
	if dsn == "" {
		t.Logf("SQLite answered %d calls; set SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL to hold them to Postgres", len(onSQLite))
		return
	}
	createSQL, err := os.ReadFile("testdata/create.sql")
	if err != nil {
		t.Fatal(err)
	}
	base, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer base.Close()
	schema := fmt.Sprintf("ormgen_sqlite_behavior_vault_%d", time.Now().UnixNano())
	if _, err := base.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = base.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE") }()
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = schema + ",public"
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if _, err := pool.Exec(ctx, string(createSQL)); err != nil {
		t.Fatalf("apply create.sql: %v", err)
	}
	onPostgres := behaviorVaultScript(t, behaviorVaultFixture{
		open: func(secret string) DatabaseInterface {
			var options []Option
			if secret != "" {
				options = append(options, WithFieldKeys(secret))
			}
			db, err := ConnectWithPool(pool, options...)
			if err != nil {
				t.Fatal(err)
			}
			return db
		},
		stored: func(ctx context.Context, column, id string) (*string, error) {
			var held *string
			err := pool.QueryRow(ctx, fmt.Sprintf(`SELECT %s::text FROM "order" WHERE id = $1`, column), id).Scan(&held)
			return held, err
		},
	})
	if len(onPostgres) != len(onSQLite) {
		t.Fatalf("Postgres answered %d calls and SQLite %d", len(onPostgres), len(onSQLite))
	}
	for i, pg := range onPostgres {
		if !reflect.DeepEqual(pg.answer, onSQLite[i].answer) {
			t.Errorf("%s: Postgres answered %#v and SQLite %#v", pg.name, pg.answer, onSQLite[i].answer)
		}
	}
	t.Logf("SQLite and Postgres answered %d calls alike", len(onSQLite))
}
