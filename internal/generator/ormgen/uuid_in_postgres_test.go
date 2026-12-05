package ormgen

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
)

// uuidInArray is the naming file that sets go.orm_uuid_in = "array".
var uuidInArray = naming.Naming{Go: naming.GoConfig{ORMUUIDIn: naming.GoORMUUIDInArray}}

// TestORMUUIDInChangesOnlyUUIDSets: with go.orm_uuid_in left out, or
// "placeholders" written out, findTotalSchema's query.go binds each id of a
// UUID filter's In and NotIn as a parameter of its own; under "array" the
// book id's and the shelf relation's In and NotIn bind one uuid[] parameter,
// and every other filter is as it was.
func TestORMUUIDInChangesOnlyUUIDSets(t *testing.T) {
	queryOf := func(n naming.Naming) string {
		t.Helper()
		output, err := Generate(loadFindTotalSchema(t), Options{SchemaName: findTotalService, ModulePath: "example.com/schemas/orm/" + findTotalService, TypesModule: "example.com/schemas/types/go/" + findTotalService, Naming: n})
		if err != nil {
			t.Fatal(err)
		}
		dir := t.TempDir()
		if err := WriteORM(output, dir); err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(filepath.Join(dir, "query.go"))
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	core := queryOf(naming.Naming{})
	if written := queryOf(naming.Naming{Go: naming.GoConfig{ORMUUIDIn: naming.GoORMUUIDInPlaceholders}}); written != core {
		t.Error(`go.orm_uuid_in = "placeholders" written out renders another query.go than the default`)
	}
	if strings.Contains(core, "::uuid[]") {
		t.Fatalf("the core's query.go binds a uuid[]:\n%s", core)
	}
	array := queryOf(uuidInArray)
	for _, want := range []string{
		"conditions = appendFilterArg(conditions, args, &paramNum, `book.id = ANY($%d::uuid[])`, uuidArrayText(f.Id.In))",
		"conditions = appendFilterArg(conditions, args, &paramNum, `(book.id = ANY($%d::uuid[])) IS NOT TRUE`, uuidArrayText(f.Id.NotIn))",
		"conditions = appendFilterArg(conditions, args, &paramNum, `book.shelf_id = ANY($%d::uuid[])`, uuidArrayText(f.ShelfID.In))",
		"conditions = appendFilterArg(conditions, args, &paramNum, `(book.shelf_id = ANY($%d::uuid[])) IS NOT TRUE`, uuidArrayText(f.ShelfID.NotIn))",
		"func uuidArrayText(",
	} {
		if !strings.Contains(array, want) {
			t.Errorf(`go.orm_uuid_in = "array": query.go lacks %q`, want)
		}
	}
	if strings.Contains(array, "for i, id := range f.Id.In") || strings.Contains(array, "for i, id := range f.ShelfID.NotIn") {
		t.Error(`go.orm_uuid_in = "array" still binds a UUID set's ids one by one`)
	}
	if !strings.Contains(array, "conditions = appendFilterIn(conditions, args, &paramNum, `book.title IN (%s)`, f.Title.In)") {
		t.Error(`go.orm_uuid_in = "array" changes a string filter's In`)
	}
}

// TestORMUUIDInArrayOnPostgres generates findTotalSchema's ORM under
// go.orm_uuid_in = "array" and runs uuidInORMTest in it against the
// Postgres at SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL: a UUID field's and a
// relation's In and NotIn over 200 ids each send one parameter and keep the
// rows the placeholders keep, and an empty list adds no condition, over
// the extended query protocol and the simple one, in which pgx sends each
// argument as text: the ids bind as their text, which the statement casts.
func TestORMUUIDInArrayOnPostgres(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the generated ORM's UUID sets in -short mode")
	}
	if os.Getenv("SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL") == "" {
		t.Skip("set SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL to run the generated ORM's UUID sets against Postgres")
	}
	// findTotalORMTest, whose helpers uuidInORMTest uses, reads with
	// go.orm_find_total = "with_total".
	both := uuidInArray
	both.Go.ORMFindTotal = naming.GoFindTotalWithTotal
	ormDir := generateORMModuleOf(t, loadFindTotalSchema(t), findTotalService, func(o *Options) { o.Naming = both })
	for name, content := range map[string]string{
		"find_total_test.go": findTotalORMTest,
		"uuid_in_test.go":    uuidInORMTest,
	} {
		if err := os.WriteFile(filepath.Join(ormDir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	out := runORMModule(t, ormDir)
	if !strings.Contains(out, "--- PASS: TestUUIDSetsBindOneParameter ") {
		t.Errorf("the generated ORM module did not pass TestUUIDSetsBindOneParameter:\n%s", out)
	}
}

// uuidInORMTest runs in the generated module beside findTotalORMTest, whose
// openFindTotal and statements it uses.
const uuidInORMTest = `package orm

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"

	types "example.com/schemas/types/go/find-total"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// absentIDs are n ids no row holds.
func absentIDs(t *testing.T, n int) []types.IdentityUUID {
	t.Helper()
	out := make([]types.IdentityUUID, n)
	for i := range out {
		if err := json.Unmarshal([]byte(fmt.Sprintf("\"00000000-0000-4000-8000-%012d\"", i)), &out[i]); err != nil {
			t.Fatal(err)
		}
	}
	return out
}

func TestUUIDSetsBindOneParameter(t *testing.T) {
	db, sent, ctx := openFindTotal(t, 3)
	books, _, err := db.Book.FindMany(ctx, nil, &BookFindOptions{Fields: BookFields{Id: true}})
	if err != nil || len(books) != 3 {
		t.Fatalf("FindMany = %d books, %v", len(books), err)
	}
	shelves, _, err := db.Shelf.FindMany(ctx, nil, &ShelfFindOptions{Fields: ShelfFields{Id: true}})
	if err != nil || len(shelves) != 1 {
		t.Fatalf("FindMany = %d shelves, %v", len(shelves), err)
	}
	shelf := *shelves[0].Id
	some := append(absentIDs(t, 197), *books[0].Id, *books[1].Id, *books[2].Id)
	// The same database over the simple query protocol, as a pool behind
	// PgBouncer or a test's fake server uses it.
	var schema string
	if err := db.QueryRow(ctx, "SELECT current_schema()").Scan(&schema); err != nil {
		t.Fatal(err)
	}
	cfg, err := pgxpool.ParseConfig(os.Getenv("SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = schema + ",public"
	cfg.ConnConfig.DefaultQueryExecMode = pgx.QueryExecModeSimpleProtocol
	simplePool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(simplePool.Close)
	simple, err := ConnectWithPool(simplePool)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		filter *BookFilter
		want   int
	}{
		{"id in", &BookFilter{Id: &UUIDFilter{In: some}}, 3},
		{"id not in", &BookFilter{Id: &UUIDFilter{NotIn: append(absentIDs(t, 199), *books[0].Id)}}, 2},
		{"shelf in", &BookFilter{ShelfID: &UUIDFilter{In: append(absentIDs(t, 199), shelf)}}, 3},
		{"shelf not in", &BookFilter{ShelfID: &UUIDFilter{NotIn: append(absentIDs(t, 199), shelf)}}, 0},
		{"empty in", &BookFilter{Id: &UUIDFilter{In: []types.IdentityUUID{}}}, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sent.reset()
			got, _, err := db.Book.FindMany(ctx, tc.filter, &BookFindOptions{Fields: BookFields{Id: true}})
			if err != nil {
				t.Fatal(err)
			}
			if len(got) != tc.want {
				t.Fatalf("FindMany = %d books, want %d", len(got), tc.want)
			}
			if got, _, err := simple.Book.FindMany(ctx, tc.filter, &BookFindOptions{Fields: BookFields{Id: true}}); err != nil || len(got) != tc.want {
				t.Fatalf("FindMany over the simple protocol = %d books, %v; want %d", len(got), err, tc.want)
			}
			sent.mu.Lock()
			defer sent.mu.Unlock()
			for _, sql := range sent.sent {
				if strings.Contains(sql, "$2") {
					t.Fatalf("a statement binds more than one parameter: %s", sql)
				}
			}
		})
	}
}
`
