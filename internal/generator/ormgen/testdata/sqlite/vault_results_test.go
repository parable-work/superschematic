package orm

// The Go repositories of fixture-vault-db on a SQLite file, whose
// Encrypted<T> fields they seal and open as on Postgres (D85, D180): one
// script of creates, reads, updates, upserts, a rotation and its
// Reencrypt, and the refusals of no key and a wrong one, each answer a
// plaintext, a status, a count or a refusal by kind, and the same answers
// on Postgres when SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL is set. What the
// file holds is the envelope, never the plaintext.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	types "example.com/schemas/types/go/fixture-vault-db"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/parable-work/superschematic/runtime/schema/go/fieldcrypt"
	_ "modernc.org/sqlite"
)

// The parity vectors' keys (runtime/schema/testdata/fieldcrypt_parity.json).
const (
	vaultOld = "ZWZnaGlqa2xtbm9wcXJzdHV2d3h5ent8fX5/gIGCg4Q="
	vaultNew = "AQIDBAUGBwgJCgsMDQ4PEBESExQVFhcYGRobHB0eHyA="
)

type vaultCall struct {
	name   string
	answer any
}

// vaultAnswer is what a call answered: its value, or its refusal by kind.
func vaultAnswer(value any, err error) any {
	var write *EncryptedWriteError
	switch {
	case err == nil:
		return value
	case errors.Is(err, fieldcrypt.ErrNoKeys):
		return "no keys"
	case errors.Is(err, fieldcrypt.ErrUnknownKey):
		return "unknown key"
	case errors.Is(err, fieldcrypt.ErrDecrypt):
		return "does not decrypt"
	case errors.As(err, &write):
		return "encrypted write: " + write.Write + " " + write.Field
	case errors.Is(err, ErrNotFound):
		return "not found"
	case errors.Is(err, ErrNoUserInContext):
		return "no user"
	}
	return "error: " + err.Error()
}

// vaultFixture is what the script runs on: the database of either dialect
// opened with a key secret, "" for none, and what a column of a row holds.
type vaultFixture struct {
	open   func(secret string) DatabaseInterface
	stored func(ctx context.Context, table, column, id string) (*string, error)
}

func vaultScript(t *testing.T, f vaultFixture) []vaultCall {
	t.Helper()
	ctx := context.Background()
	var calls []vaultCall
	record := func(name string, value any, err error) {
		calls = append(calls, vaultCall{name: name, answer: vaultAnswer(value, err)})
	}
	old, err := fieldcrypt.ParseKeys(vaultOld)
	if err != nil {
		t.Fatal(err)
	}
	rotated, err := fieldcrypt.ParseKeys(vaultNew + "," + vaultOld)
	if err != nil {
		t.Fatal(err)
	}
	db := f.open(vaultOld)
	items := db.GetPlaidItemRepository()
	text := func(id *types.IdentityUUID) string { return id.ToUUID().String() }
	envelope := func(table, column string, id *types.IdentityUUID) string {
		t.Helper()
		held, err := f.stored(ctx, table, column, text(id))
		if err != nil {
			t.Fatalf("read %s.%s: %v", table, column, err)
		}
		if held == nil {
			return "NULL"
		}
		return *held
	}
	// What the file holds of a cell: the envelope of the key that sealed
	// it, which holds no plaintext.
	sealedBy := func(table, column string, id *types.IdentityUUID, plain string) string {
		t.Helper()
		held := envelope(table, column, id)
		switch {
		case held == "NULL":
			return "NULL"
		case strings.Contains(held, plain):
			return "plaintext"
		case rotated.Current(held):
			return "new key"
		case old.Current(held):
			return "old key"
		}
		return "other: " + held
	}

	// A create seals each encrypted member under the row's key, which the
	// repository generates when the input names none.
	first, err := items.CreateOne(ctx, &types.PlaidItem{ItemId: "item-1", Institution: "First Bank", AccessToken: "access-1", WebhookSecret: "whsec-1"})
	if err != nil {
		t.Fatalf("create the first item: %v", err)
	}
	if version := first.Id[6] >> 4; version != 7 {
		t.Errorf("the key the repository made is a version %d UUID, want version 7", version)
	}
	record("the created item's plaintext", []string{first.AccessToken, first.WebhookSecret}, nil)
	record("the file holds the first item's access token", sealedBy("plaid_item", "access_token", first.Id, "access-1"), nil)
	record("the file holds the first item's webhook secret", sealedBy("plaid_item", "webhook_secret", first.Id, "whsec-1"), nil)
	many, err := items.CreateMany(ctx, []*types.PlaidItem{
		{ItemId: "item-2", Institution: "Second Bank", AccessToken: "access-2"},
		{ItemId: "item-3", Institution: "Third Bank", AccessToken: "access-3", WebhookSecret: "whsec-3"},
	})
	if err != nil {
		t.Fatalf("create the items: %v", err)
	}
	record("the items CreateMany made", []string{many[0].AccessToken, many[1].AccessToken, many[1].WebhookSecret}, nil)
	record("the file holds the second item's access token", sealedBy("plaid_item", "access_token", many[0].Id, "access-2"), nil)
	credentials := db.GetApiCredentialRepository()
	credential, err := credentials.CreateOne(ctx, &types.ApiCredential{Service: "voyage", Secret: "pa-voyage"})
	if err != nil {
		t.Fatalf("create the credential: %v", err)
	}
	record("the credential's secret", credential.Secret, nil)
	record("the file holds the credential's secret", sealedBy("api_credential", "secret", &credential.Id, "pa-voyage"), nil)

	// Every read opens them.
	got, err := items.GetOne(ctx, *first.Id, nil)
	if err == nil {
		record("get the first item", []string{got.AccessToken, got.WebhookSecret}, nil)
	} else {
		record("get the first item", nil, err)
	}
	byID, err := items.GetManyByIDs(ctx, []types.IdentityUUID{*first.Id, *many[0].Id})
	if err == nil {
		record("get the items by their keys", []string{byID[*first.Id].AccessToken, byID[*many[0].Id].AccessToken}, nil)
	} else {
		record("get the items by their keys", nil, err)
	}
	tokens := func(db DatabaseInterface, fields PlaidItemFields) (any, error) {
		rows, _, err := db.GetPlaidItemRepository().FindMany(ctx, nil, &PlaidItemFindOptions{Fields: fields, OrderBy: []PlaidItemOrderBy{{Field: PlaidItemOrderByItemId}}, Limit: 10})
		if err != nil {
			return nil, err
		}
		var out []string
		for _, row := range rows {
			out = append(out, row.ItemId+"="+row.AccessToken)
		}
		return out, nil
	}
	found, err := tokens(db, PlaidItemFields{}.All())
	record("find the items", found, err)
	page, err := items.FindPage(ctx, nil, &PlaidItemPageOptions{Fields: PlaidItemFields{AccessToken: true}, Sort: PlaidItemSort{Field: PlaidItemSortByItemId}, Limit: 2})
	if err == nil {
		var held []string
		for _, row := range page.Rows {
			held = append(held, row.AccessToken)
		}
		record("page the items", held, nil)
	} else {
		record("page the items", nil, err)
	}

	// Without the keys, or with another, a read that selects an encrypted
	// field is refused, and one that does not reads the rest.
	_, err = f.open("").GetPlaidItemRepository().GetOne(ctx, *first.Id, nil)
	record("get the first item with no keys", nil, err)
	_, err = f.open(vaultNew).GetPlaidItemRepository().GetOne(ctx, *first.Id, nil)
	record("get the first item with another key", nil, err)
	found, err = tokens(f.open(""), PlaidItemFields{ItemId: true})
	record("find the items' ids with no keys", found, err)

	// An update seals what it sets under the same row, and an empty value
	// clears the optional one.
	updated, err := items.UpdateOne(ctx, *first.Id, &PlaidItemUpdate{AccessToken: ptrOf("access-1b")})
	if err == nil {
		record("update the first item's access token", updated.AccessToken, nil)
	} else {
		record("update the first item's access token", nil, err)
	}
	got, err = items.GetOne(ctx, *first.Id, nil)
	if err == nil {
		record("the first item's access token, read back", got.AccessToken, nil)
	} else {
		record("the first item's access token, read back", nil, err)
	}
	cleared, err := items.UpdateOne(ctx, *many[1].Id, &PlaidItemUpdate{WebhookSecretSetNull: true})
	if err == nil {
		record("clear the third item's webhook secret", cleared.WebhookSecret, nil)
	} else {
		record("clear the third item's webhook secret", nil, err)
	}
	record("the file holds the third item's webhook secret", envelope("plaid_item", "webhook_secret", many[1].Id), nil)
	n, err := items.UpdateMany(ctx, nil, &PlaidItemUpdate{AccessToken: ptrOf("x")})
	record("UpdateMany of an encrypted field", n, err)
	n, err = items.UpdateMany(ctx, &PlaidItemFilter{ItemId: &StringFilter{Eq: ptrOf("item-2")}}, &PlaidItemUpdate{Institution: ptrOf("Second Bank, renamed")})
	record("UpdateMany of another field", n, err)

	// An upsert that finds its row sets its encrypted member by a second
	// statement, sealed under the key of the row it updated (D89).
	upserted, err := items.UpsertOneResult(ctx, &types.PlaidItem{ItemId: "item-1", Institution: "First Bank", AccessToken: "ignored"}, PlaidItemUniqueByItemId, &PlaidItemUpdate{AccessToken: ptrOf("access-1c")}, nil)
	if err == nil {
		record("upsert the first item", []any{string(upserted.Status), upserted.Row.ItemId, upserted.Row.AccessToken, *upserted.Row.Id == *first.Id}, nil)
	} else {
		record("upsert the first item", nil, err)
	}
	record("the file holds the upserted token", sealedBy("plaid_item", "access_token", first.Id, "access-1c"), nil)
	upserted, err = items.UpsertOneResult(ctx, &types.PlaidItem{ItemId: "item-1", Institution: "First Bank", AccessToken: "ignored"}, PlaidItemUniqueByItemId, &PlaidItemUpdate{AccessToken: ptrOf("access-1c")}, &UpsertOptions{OnlyIfChanged: true})
	if err == nil {
		record("upsert the first item's token again, only if changed", []any{string(upserted.Status), upserted.Row.AccessToken}, nil)
	} else {
		record("upsert the first item's token again, only if changed", nil, err)
	}
	// Without only if changed, an upsert that sets an encrypted field to
	// the value the row holds leaves its envelope as it is, and the row
	// unchanged when it sets no other field (D89).
	sealedBefore := envelope("plaid_item", "access_token", first.Id)
	upserted, err = items.UpsertOneResult(ctx, &types.PlaidItem{ItemId: "item-1", Institution: "First Bank", AccessToken: "ignored"}, PlaidItemUniqueByItemId, &PlaidItemUpdate{AccessToken: ptrOf("access-1c")}, nil)
	if err == nil {
		record("upsert the first item's token again", []any{string(upserted.Status), upserted.Row.AccessToken}, nil)
	} else {
		record("upsert the first item's token again", nil, err)
	}
	record("the upsert left the first item's envelope as it was", envelope("plaid_item", "access_token", first.Id) == sealedBefore, nil)
	upserted, err = items.UpsertOneResult(ctx, &types.PlaidItem{ItemId: "item-1", Institution: "First Bank", AccessToken: "ignored"}, PlaidItemUniqueByItemId, &PlaidItemUpdate{Institution: ptrOf("First Bank"), AccessToken: ptrOf("access-1c")}, nil)
	if err == nil {
		record("upsert the first item's institution and token", []any{string(upserted.Status), upserted.Row.Institution, upserted.Row.AccessToken}, nil)
	} else {
		record("upsert the first item's institution and token", nil, err)
	}
	record("the upsert of another field left the first item's envelope as it was", envelope("plaid_item", "access_token", first.Id) == sealedBefore, nil)
	upserted, err = items.UpsertOneResult(ctx, &types.PlaidItem{ItemId: "item-4", Institution: "Fourth Bank", AccessToken: "access-4"}, PlaidItemUniqueByItemId, &PlaidItemUpdate{AccessToken: ptrOf("ignored")}, nil)
	if err == nil {
		record("upsert a new item", []any{string(upserted.Status), upserted.Row.AccessToken}, nil)
	} else {
		record("upsert a new item", nil, err)
	}
	sync := func(token string) []*types.PlaidItem {
		return []*types.PlaidItem{
			{ItemId: "item-2", Institution: "Second Bank", AccessToken: token},
			{ItemId: "item-9", Institution: "Ninth Bank", AccessToken: "access-9"},
		}
	}
	results, err := items.UpsertMany(ctx, sync("access-2b"), PlaidItemUniqueByItemId, PlaidItemFields{AccessToken: true}, &UpsertOptions{OnlyIfChanged: true})
	if err == nil {
		var held []string
		for _, r := range results {
			held = append(held, string(r.Status)+" "+r.Row.ItemId+"="+r.Row.AccessToken)
		}
		record("upsert many", held, nil)
	} else {
		record("upsert many", nil, err)
	}
	record("the file holds the second item's resealed token", sealedBy("plaid_item", "access_token", many[0].Id, "access-2b"), nil)
	results, err = items.UpsertMany(ctx, sync("access-2b"), PlaidItemUniqueByItemId, PlaidItemFields{AccessToken: true}, &UpsertOptions{OnlyIfChanged: true})
	if err == nil {
		var held []string
		for _, r := range results {
			held = append(held, string(r.Status)+" "+r.Row.ItemId+"="+r.Row.AccessToken)
		}
		record("upsert many again, only if changed", held, nil)
	} else {
		record("upsert many again, only if changed", nil, err)
	}
	sealedBefore = envelope("plaid_item", "access_token", many[0].Id)
	results, err = items.UpsertMany(ctx, sync("access-2b"), PlaidItemUniqueByItemId, PlaidItemFields{AccessToken: true}, nil)
	if err == nil {
		var held []string
		for _, r := range results {
			held = append(held, string(r.Status)+" "+r.Row.ItemId+"="+r.Row.AccessToken)
		}
		record("upsert many again", held, nil)
	} else {
		record("upsert many again", nil, err)
	}
	record("upsert many left the second item's envelope as it was", envelope("plaid_item", "access_token", many[0].Id) == sealedBefore, nil)

	// A rotation puts the new key first and keeps the old one: every row
	// opens, a write seals under the new key, and Reencrypt reseals the
	// rest, after which the new key alone opens them all.
	next := f.open(vaultNew + "," + vaultOld)
	found, err = tokens(next, PlaidItemFields{}.All())
	record("find the items after the rotation", found, err)
	if _, err := next.GetPlaidItemRepository().UpdateOne(ctx, *many[1].Id, &PlaidItemUpdate{AccessToken: ptrOf("access-3b")}); err != nil {
		t.Fatalf("update after the rotation: %v", err)
	}
	record("the file holds the token written after the rotation", sealedBy("plaid_item", "access_token", many[1].Id, "access-3b"), nil)
	resealed, err := next.GetPlaidItemRepository().Reencrypt(ctx, 2)
	record("reencrypt the items", resealed, err)
	record("the file holds the first item's token after reencrypt", sealedBy("plaid_item", "access_token", first.Id, "access-1c"), nil)
	record("the file holds the first item's webhook secret after reencrypt", sealedBy("plaid_item", "webhook_secret", first.Id, "whsec-1"), nil)
	resealed, err = next.GetPlaidItemRepository().Reencrypt(ctx, 0)
	record("reencrypt the items again", resealed, err)
	resealed, err = next.GetApiCredentialRepository().Reencrypt(ctx, 0)
	record("reencrypt the credentials", resealed, err)
	found, err = tokens(f.open(vaultNew), PlaidItemFields{}.All())
	record("find the items with the new key alone", found, err)
	_, err = tokens(f.open(vaultOld), PlaidItemFields{}.All())
	record("find the items with the old key alone", nil, err)
	_, err = f.open("").GetPlaidItemRepository().Reencrypt(ctx, 0)
	record("reencrypt with no keys", nil, err)

	// A soft delete acts as a user, with or without a deletedBy to stamp.
	err = next.GetPlaidItemRepository().DeleteOne(ctx, *many[0].Id)
	record("delete the second item with no user", nil, err)
	n, err = next.GetPlaidItemRepository().DeleteMany(ctx, &PlaidItemFilter{ItemId: &StringFilter{Eq: ptrOf("item-2")}})
	record("delete the items with no user", n, err)
	user, err := types.ParseIdentityUUID("00000000-0000-4000-8000-0000000000a1")
	if err != nil {
		t.Fatal(err)
	}
	err = next.GetPlaidItemRepository().DeleteOne(WithUserID(ctx, user), *many[0].Id)
	record("delete the second item", nil, err)
	found, err = tokens(next, PlaidItemFields{}.All())
	record("find the items after the delete", found, err)
	return calls
}

func ptrOf[T any](v T) *T { return &v }

func TestVaultOnSQLiteAndPostgres(t *testing.T) {
	ctx := context.Background()
	sqliteDDL, err := os.ReadFile("testdata/sqlite.sql")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := sql.Open("sqlite", SQLiteDSN(filepath.Join(t.TempDir(), "vault.sqlite")))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = raw.Close() }()
	if _, err := raw.ExecContext(ctx, string(sqliteDDL)); err != nil {
		t.Fatalf("the SQLite DDL: %v", err)
	}
	onSQLite := vaultScript(t, vaultFixture{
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
		stored: func(ctx context.Context, table, column, id string) (*string, error) {
			var held *string
			err := raw.QueryRowContext(ctx, fmt.Sprintf("SELECT %s FROM %s WHERE id = ?1", column, table), id).Scan(&held)
			return held, err
		},
	})
	for _, call := range onSQLite {
		t.Logf("%s: %#v", call.name, call.answer)
		if s, ok := call.answer.(string); ok && strings.HasPrefix(s, "error: ") {
			t.Errorf("%s on SQLite: %s", call.name, s)
		}
	}
	want := map[string]any{
		"the created item's plaintext":                                         []string{"access-1", "whsec-1"},
		"the file holds the first item's access token":                         "old key",
		"the file holds the first item's webhook secret":                       "old key",
		"the items CreateMany made":                                            []string{"access-2", "access-3", "whsec-3"},
		"the file holds the second item's access token":                        "old key",
		"the credential's secret":                                              "pa-voyage",
		"the file holds the credential's secret":                               "old key",
		"get the first item":                                                   []string{"access-1", "whsec-1"},
		"get the items by their keys":                                          []string{"access-1", "access-2"},
		"find the items":                                                       []string{"item-1=access-1", "item-2=access-2", "item-3=access-3"},
		"page the items":                                                       []string{"access-1", "access-2"},
		"get the first item with no keys":                                      "no keys",
		"get the first item with another key":                                  "unknown key",
		"find the items' ids with no keys":                                     []string{"item-1=", "item-2=", "item-3="},
		"update the first item's access token":                                 "access-1b",
		"the first item's access token, read back":                             "access-1b",
		"clear the third item's webhook secret":                                "",
		"the file holds the third item's webhook secret":                       "NULL",
		"UpdateMany of an encrypted field":                                     "encrypted write: UpdateMany accessToken",
		"UpdateMany of another field":                                          1,
		"upsert the first item":                                                []any{"updated", "item-1", "access-1c", true},
		"the file holds the upserted token":                                    "old key",
		"upsert the first item's token again, only if changed":                 []any{"unchanged", "access-1c"},
		"upsert the first item's token again":                                  []any{"unchanged", "access-1c"},
		"the upsert left the first item's envelope as it was":                  true,
		"upsert the first item's institution and token":                        []any{"updated", "First Bank", "access-1c"},
		"the upsert of another field left the first item's envelope as it was": true,
		"upsert a new item":                                                    []any{"inserted", "access-4"},
		"upsert many":                                                          []string{"updated item-2=access-2b", "inserted item-9=access-9"},
		"the file holds the second item's resealed token":                      "old key",
		"upsert many again, only if changed":                                   []string{"unchanged item-2=access-2b", "unchanged item-9=access-9"},
		"upsert many again":                                                    []string{"unchanged item-2=access-2b", "unchanged item-9=access-9"},
		"upsert many left the second item's envelope as it was":                true,
		"find the items after the rotation":                                    []string{"item-1=access-1c", "item-2=access-2b", "item-3=access-3", "item-4=access-4", "item-9=access-9"},
		"the file holds the token written after the rotation":                  "new key",
		"reencrypt the items":                                                  4,
		"the file holds the first item's token after reencrypt":                "new key",
		"the file holds the first item's webhook secret after reencrypt":       "new key",
		"reencrypt the items again":                                            0,
		"reencrypt the credentials":                                            1,
		"find the items with the new key alone":                                []string{"item-1=access-1c", "item-2=access-2b", "item-3=access-3b", "item-4=access-4", "item-9=access-9"},
		"find the items with the old key alone":                                "unknown key",
		"reencrypt with no keys":                                               "no keys",
		"delete the second item with no user":                                  "no user",
		"delete the items with no user":                                        "no user",
		"delete the second item":                                               nil,
		"find the items after the delete":                                      []string{"item-1=access-1c", "item-3=access-3b", "item-4=access-4", "item-9=access-9"},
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
	schema := fmt.Sprintf("ormgen_sqlite_vault_%d", time.Now().UnixNano())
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
	onPostgres := vaultScript(t, vaultFixture{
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
		stored: func(ctx context.Context, table, column, id string) (*string, error) {
			var held *string
			err := pool.QueryRow(ctx, fmt.Sprintf("SELECT %s FROM %s WHERE id = $1", column, table), id).Scan(&held)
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
