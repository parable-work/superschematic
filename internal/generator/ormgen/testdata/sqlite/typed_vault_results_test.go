package orm

// The Go repositories of typed-vault-db on a SQLite file, whose typed
// Encrypted<T> fields they seal under v2 envelopes and whose @blindIndex
// fields they look up by their companion columns' tokens, as on Postgres
// (#661, D180): one script of creates, a read of each typed value, lookups
// by eq, in, isNull, through Not, AnyOf and a relation, an update, a null,
// an upsert, a rotation before and after Reencrypt reseals the tokens, and
// a lookup without the keys, each answer the rows' labels or a refusal by
// kind, and the same answers on Postgres when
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

	types "example.com/schemas/types/go/typed-vault-db"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/parable-work/superschematic/runtime/schema/go/fieldcrypt"
	_ "modernc.org/sqlite"
)

// The parity vectors' keys (runtime/schema/testdata/fieldcrypt_parity.json).
const (
	typedOld = "ZWZnaGlqa2xtbm9wcXJzdHV2d3h5ent8fX5/gIGCg4Q="
	typedNew = "AQIDBAUGBwgJCgsMDQ4PEBESExQVFhcYGRobHB0eHyA="
)

type typedCall struct {
	name   string
	answer any
}

// typedAnswer is what a call answered: its value, or its refusal by kind.
func typedAnswer(value any, err error) any {
	var write *EncryptedWriteError
	switch {
	case err == nil:
		return value
	case errors.Is(err, fieldcrypt.ErrNoKeys):
		return "no keys"
	case errors.Is(err, fieldcrypt.ErrUnknownKey):
		return "unknown key"
	case errors.As(err, &write):
		return "encrypted write: " + write.Write + " " + write.Field
	case errors.Is(err, ErrNotFound):
		return "not found"
	}
	return "error: " + err.Error()
}

// typedFixture is what the script runs on: the database of either dialect
// opened with a key secret, "" for none, and what a column of a row holds.
type typedFixture struct {
	open   func(secret string) DatabaseInterface
	stored func(ctx context.Context, column, id string) (*string, error)
}

func typedScript(t *testing.T, f typedFixture) []typedCall {
	t.Helper()
	ctx := context.Background()
	var calls []typedCall
	record := func(name string, value any, err error) {
		calls = append(calls, typedCall{name: name, answer: typedAnswer(value, err)})
	}
	rotated, err := fieldcrypt.ParseKeys(typedNew + "," + typedOld)
	if err != nil {
		t.Fatal(err)
	}
	old, err := fieldcrypt.ParseKeys(typedOld)
	if err != nil {
		t.Fatal(err)
	}
	db := f.open(typedOld)
	records := db.GetVaultRecordRepository()
	labels := func(db DatabaseInterface, filter *VaultRecordFilter) (any, error) {
		rows, _, err := db.GetVaultRecordRepository().FindMany(ctx, filter, &VaultRecordFindOptions{Fields: VaultRecordFields{Label: true}, Limit: 10})
		if err != nil {
			return nil, err
		}
		out := []string{}
		for _, row := range rows {
			out = append(out, row.Label)
		}
		sort.Strings(out)
		return out, nil
	}
	summary := func(row *types.VaultRecord) string {
		home, at := "nil", "nil"
		if row.Home != nil {
			home = row.Home.Street + "/" + row.Home.Zip
		}
		if row.VerifiedAt != nil {
			at = time.Time(*row.VerifiedAt).UTC().Format(time.RFC3339Nano)
		}
		return fmt.Sprintf("%s ssn=%s salary=%v verified=%v tags=%v home=%s at=%s alt=%q", row.Label, row.Ssn, row.Salary, row.Verified, row.Tags, home, at, row.AltCode)
	}
	held := func(column string, id *types.IdentityUUID) string {
		t.Helper()
		value, err := f.stored(ctx, column, id.ToUUID().String())
		if err != nil {
			t.Fatalf("read %s: %v", column, err)
		}
		switch {
		case value == nil:
			return "NULL"
		case rotated.Current(*value):
			return "envelope of the new key: " + strings.SplitN(*value, ":", 2)[0]
		case old.Current(*value):
			return "envelope of the old key: " + strings.SplitN(*value, ":", 2)[0]
		case rotated.IsCurrentBlindIndex(*value):
			return "token of the new key"
		case strings.HasPrefix(*value, "b1:"):
			return "token of the old key"
		}
		return "other: " + *value
	}

	when := types.TemporalDateTime(time.Date(2026, 6, 15, 12, 30, 0, 0, time.UTC))
	alice, err := records.CreateOne(ctx, &types.VaultRecord{
		Label: "alice", Ssn: "123-45-6789", Salary: 185000.5, Verified: true,
		Tags: []string{"vip", "founder"}, Home: &types.Address{Street: "123 Main St", Zip: "94107"}, VerifiedAt: &when, AltCode: "ALT-1",
	})
	if err != nil {
		t.Fatalf("create alice: %v", err)
	}
	record("the created row", summary(alice), nil)
	created, err := records.CreateMany(ctx, []*types.VaultRecord{
		{Label: "bob", Ssn: "987-65-4321", Salary: 90000, Tags: []string{}},
		{Label: "carol", Ssn: "111-22-3333", Salary: 90000, Tags: []string{"x"}},
	})
	if err != nil {
		t.Fatalf("create bob and carol: %v", err)
	}
	bob, carol := created[0], created[1]
	record("the rows CreateMany made", []string{summary(bob), summary(carol)}, nil)
	for _, column := range []string{"ssn", "ssn_bidx", "salary", "salary_bidx", "verified", "tags", "home", "verified_at", "alt_code", "alt_code_bidx"} {
		record("the file holds alice's "+column, held(column, alice.Id), nil)
	}
	record("the file holds bob's alt_code", held("alt_code", bob.Id), nil)
	record("the file holds bob's alt_code_bidx", held("alt_code_bidx", bob.Id), nil)
	got, err := records.GetOne(ctx, *alice.Id, nil)
	if err == nil {
		record("get alice", summary(got), nil)
	} else {
		record("get alice", nil, err)
	}

	// The lookups compare tokens, under every key of the keyring.
	ssn := func(value string) *BlindIndexFilter[string] { return &BlindIndexFilter[string]{Eq: &value} }
	found, err := labels(db, &VaultRecordFilter{Ssn: ssn("123-45-6789")})
	record("look up alice's ssn", found, err)
	found, err = labels(db, &VaultRecordFilter{Salary: &BlindIndexFilter[float64]{In: []float64{90000, 1}}})
	record("look up the salaries in 90000 and 1", found, err)
	found, err = labels(db, &VaultRecordFilter{Salary: &BlindIndexFilter[float64]{Eq: ptrOf(185000.5)}})
	record("look up the salary 185000.5", found, err)
	found, err = labels(db, &VaultRecordFilter{AltCode: &BlindIndexFilter[string]{IsNull: ptrOf(true)}})
	record("look up the rows with no alt code", found, err)
	found, err = labels(db, &VaultRecordFilter{AltCode: &BlindIndexFilter[string]{IsNull: ptrOf(false)}})
	record("look up the rows with an alt code", found, err)
	found, err = labels(db, &VaultRecordFilter{AltCode: ssn("ALT-1")})
	record("look up the alt code ALT-1", found, err)
	found, err = labels(db, &VaultRecordFilter{Not: &VaultRecordFilter{Ssn: ssn("123-45-6789")}})
	record("look up every ssn but alice's", found, err)
	found, err = labels(db, &VaultRecordFilter{AnyOf: []VaultRecordFilter{{Ssn: ssn("123-45-6789")}, {Ssn: ssn("987-65-4321")}}})
	record("look up alice's or bob's ssn", found, err)
	found, err = labels(db, &VaultRecordFilter{Ssn: ssn("000-00-0000")})
	record("look up an ssn no row holds", found, err)
	_, err = labels(f.open(""), &VaultRecordFilter{Ssn: ssn("123-45-6789")})
	record("look up an ssn with no keys", nil, err)
	_, err = f.open("").GetVaultRecordRepository().FindOne(ctx, &VaultRecordFilter{Ssn: ssn("123-45-6789")}, &VaultRecordFindOptions{Fields: VaultRecordFields{Label: true}})
	record("find one by an ssn with no keys", nil, err)
	n, err := f.open("").GetVaultRecordRepository().DeleteMany(ctx, &VaultRecordFilter{Ssn: ssn("123-45-6789")})
	record("delete by an ssn with no keys", n, err)
	found, err = labels(db, nil)
	record("every row after the refused delete", found, err)
	page, err := records.FindPage(ctx, &VaultRecordFilter{Salary: &BlindIndexFilter[float64]{Eq: ptrOf(90000.0)}}, &VaultRecordPageOptions{Fields: VaultRecordFields{Label: true}, Sort: VaultRecordSort{Field: VaultRecordSortByLabel}})
	if err == nil {
		var held []string
		for _, row := range page.Rows {
			held = append(held, row.Label)
		}
		record("page the salary 90000", held, nil)
	} else {
		record("page the salary 90000", nil, err)
	}

	// Through a relation, the keyring travels with the filter.
	if _, err := db.GetAuditNoteRepository().CreateOne(ctx, &types.AuditNote{Record: types.VaultRecord{Id: alice.Id}, Memo: "checked alice"}); err != nil {
		t.Fatalf("create the note: %v", err)
	}
	notes, _, err := db.GetAuditNoteRepository().FindMany(ctx, &AuditNoteFilter{Record: &VaultRecordFilter{Ssn: ssn("123-45-6789")}}, &AuditNoteFindOptions{Fields: AuditNoteFields{Memo: true}})
	if err == nil {
		var memos []string
		for _, note := range notes {
			memos = append(memos, note.Memo)
		}
		record("the notes of the row with alice's ssn", memos, nil)
	} else {
		record("the notes of the row with alice's ssn", nil, err)
	}

	// An update seals and indexes what it sets, and a null clears both.
	n, err = records.UpdateMany(ctx, &VaultRecordFilter{Ssn: ssn("987-65-4321")}, &VaultRecordUpdate{Label: ptrOf("bob")})
	record("UpdateMany by bob's ssn", n, err)
	n, err = records.UpdateMany(ctx, nil, &VaultRecordUpdate{Salary: ptrOf(1.0)})
	record("UpdateMany of an encrypted field", n, err)
	if _, err := records.UpdateOne(ctx, *bob.Id, &VaultRecordUpdate{Salary: ptrOf(95000.0)}); err != nil {
		t.Fatalf("update bob: %v", err)
	}
	found, err = labels(db, &VaultRecordFilter{Salary: &BlindIndexFilter[float64]{Eq: ptrOf(90000.0)}})
	record("look up the salary 90000 after bob's raise", found, err)
	found, err = labels(db, &VaultRecordFilter{Salary: &BlindIndexFilter[float64]{Eq: ptrOf(95000.0)}})
	record("look up the salary 95000", found, err)
	cleared, err := records.UpdateOne(ctx, *alice.Id, &VaultRecordUpdate{AltCodeSetNull: true})
	if err == nil {
		record("clear alice's alt code", cleared.AltCode, nil)
	} else {
		record("clear alice's alt code", nil, err)
	}
	record("the file holds alice's alt_code_bidx after the null", held("alt_code_bidx", alice.Id), nil)
	found, err = labels(db, &VaultRecordFilter{AltCode: &BlindIndexFilter[string]{IsNull: ptrOf(true)}})
	record("look up the rows with no alt code after the null", found, err)

	// An upsert that finds its row reseals and reindexes what it sets under
	// that row's key (D89).
	upserted, err := records.UpsertOneResult(ctx, &types.VaultRecord{Id: alice.Id, Label: "alice", Ssn: "ignored", Tags: []string{}}, VaultRecordUniqueById, &VaultRecordUpdate{Ssn: ptrOf("123-00-0000")}, nil)
	if err == nil {
		record("upsert alice's ssn", []string{string(upserted.Status), upserted.Row.Ssn}, nil)
	} else {
		record("upsert alice's ssn", nil, err)
	}
	found, err = labels(db, &VaultRecordFilter{Ssn: ssn("123-00-0000")})
	record("look up alice's new ssn", found, err)
	found, err = labels(db, &VaultRecordFilter{Ssn: ssn("123-45-6789")})
	record("look up alice's old ssn", found, err)

	// A rotation: the old key's tokens still match, Reencrypt reseals the
	// envelopes and the tokens, and the new key alone then finds and opens
	// every row.
	next := f.open(typedNew + "," + typedOld)
	found, err = labels(next, &VaultRecordFilter{Ssn: ssn("111-22-3333")})
	record("look up carol's ssn after the rotation", found, err)
	resealed, err := next.GetVaultRecordRepository().Reencrypt(ctx, 2)
	record("reencrypt", resealed, err)
	record("the file holds carol's ssn after reencrypt", held("ssn", carol.Id), nil)
	record("the file holds carol's ssn_bidx after reencrypt", held("ssn_bidx", carol.Id), nil)
	record("the file holds carol's salary after reencrypt", held("salary", carol.Id), nil)
	record("the file holds carol's salary_bidx after reencrypt", held("salary_bidx", carol.Id), nil)
	resealed, err = next.GetVaultRecordRepository().Reencrypt(ctx, 0)
	record("reencrypt again", resealed, err)
	alone := f.open(typedNew)
	found, err = labels(alone, &VaultRecordFilter{Ssn: ssn("111-22-3333")})
	record("look up carol's ssn with the new key alone", found, err)
	found, err = labels(alone, &VaultRecordFilter{Salary: &BlindIndexFilter[float64]{In: []float64{90000, 95000}}})
	record("look up the salaries with the new key alone", found, err)
	got, err = alone.GetVaultRecordRepository().GetOne(ctx, *alice.Id, nil)
	if err == nil {
		record("get alice with the new key alone", summary(got), nil)
	} else {
		record("get alice with the new key alone", nil, err)
	}
	_, err = f.open(typedOld).GetVaultRecordRepository().GetOne(ctx, *alice.Id, nil)
	record("get alice with the old key alone", nil, err)
	return calls
}

func ptrOf[T any](v T) *T { return &v }

func TestTypedVaultOnSQLiteAndPostgres(t *testing.T) {
	ctx := context.Background()
	sqliteDDL, err := os.ReadFile("testdata/sqlite.sql")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := sql.Open("sqlite", SQLiteDSN(filepath.Join(t.TempDir(), "typed.sqlite")))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = raw.Close() }()
	if _, err := raw.ExecContext(ctx, string(sqliteDDL)); err != nil {
		t.Fatalf("the SQLite DDL: %v", err)
	}
	onSQLite := typedScript(t, typedFixture{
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
			err := raw.QueryRowContext(ctx, fmt.Sprintf("SELECT %s FROM vault_record WHERE id = ?1", column), id).Scan(&held)
			return held, err
		},
	})
	for _, call := range onSQLite {
		t.Logf("%s: %#v", call.name, call.answer)
		if s, ok := call.answer.(string); ok && strings.HasPrefix(s, "error: ") {
			t.Errorf("%s on SQLite: %s", call.name, s)
		}
	}
	const aliceRow = `alice ssn=123-45-6789 salary=185000.5 verified=true tags=[vip founder] home=123 Main St/94107 at=2026-06-15T12:30:00Z alt="ALT-1"`
	want := map[string]any{
		"the created row":                                     aliceRow,
		"the rows CreateMany made":                            []string{`bob ssn=987-65-4321 salary=90000 verified=false tags=[] home=nil at=nil alt=""`, `carol ssn=111-22-3333 salary=90000 verified=false tags=[x] home=nil at=nil alt=""`},
		"the file holds alice's ssn":                          "envelope of the old key: v1",
		"the file holds alice's ssn_bidx":                     "token of the old key",
		"the file holds alice's salary":                       "envelope of the old key: v2",
		"the file holds alice's salary_bidx":                  "token of the old key",
		"the file holds alice's verified":                     "envelope of the old key: v2",
		"the file holds alice's tags":                         "envelope of the old key: v2",
		"the file holds alice's home":                         "envelope of the old key: v2",
		"the file holds alice's verified_at":                  "envelope of the old key: v2",
		"the file holds alice's alt_code":                     "envelope of the old key: v1",
		"the file holds alice's alt_code_bidx":                "token of the old key",
		"the file holds bob's alt_code":                       "NULL",
		"the file holds bob's alt_code_bidx":                  "NULL",
		"get alice":                                           aliceRow,
		"look up alice's ssn":                                 []string{"alice"},
		"look up the salaries in 90000 and 1":                 []string{"bob", "carol"},
		"look up the salary 185000.5":                         []string{"alice"},
		"look up the rows with no alt code":                   []string{"bob", "carol"},
		"look up the rows with an alt code":                   []string{"alice"},
		"look up the alt code ALT-1":                          []string{"alice"},
		"look up every ssn but alice's":                       []string{"bob", "carol"},
		"look up alice's or bob's ssn":                        []string{"alice", "bob"},
		"look up an ssn no row holds":                         []string{},
		"look up an ssn with no keys":                         "no keys",
		"find one by an ssn with no keys":                     "no keys",
		"delete by an ssn with no keys":                       "no keys",
		"every row after the refused delete":                  []string{"alice", "bob", "carol"},
		"page the salary 90000":                               []string{"bob", "carol"},
		"the notes of the row with alice's ssn":               []string{"checked alice"},
		"UpdateMany by bob's ssn":                             1,
		"UpdateMany of an encrypted field":                    "encrypted write: UpdateMany salary",
		"look up the salary 90000 after bob's raise":          []string{"carol"},
		"look up the salary 95000":                            []string{"bob"},
		"clear alice's alt code":                              "",
		"the file holds alice's alt_code_bidx after the null": "NULL",
		"look up the rows with no alt code after the null":    []string{"alice", "bob", "carol"},
		"upsert alice's ssn":                                  []string{"updated", "123-00-0000"},
		"look up alice's new ssn":                             []string{"alice"},
		"look up alice's old ssn":                             []string{},
		"look up carol's ssn after the rotation":              []string{"carol"},
		"reencrypt":                                           3,
		"the file holds carol's ssn after reencrypt":          "envelope of the new key: v1",
		"the file holds carol's ssn_bidx after reencrypt":     "token of the new key",
		"the file holds carol's salary after reencrypt":       "envelope of the new key: v2",
		"the file holds carol's salary_bidx after reencrypt":  "token of the new key",
		"reencrypt again":                                     0,
		"look up carol's ssn with the new key alone":          []string{"carol"},
		"look up the salaries with the new key alone":         []string{"bob", "carol"},
		"get alice with the new key alone":                    `alice ssn=123-00-0000 salary=185000.5 verified=true tags=[vip founder] home=123 Main St/94107 at=2026-06-15T12:30:00Z alt=""`,
		"get alice with the old key alone":                    "unknown key",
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
	schema := fmt.Sprintf("ormgen_sqlite_typed_vault_%d", time.Now().UnixNano())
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
	onPostgres := typedScript(t, typedFixture{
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
			err := pool.QueryRow(ctx, fmt.Sprintf("SELECT %s FROM vault_record WHERE id = $1", column), id).Scan(&held)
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
