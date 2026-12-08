package ormgen

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/sqlgen"
	"github.com/parable-work/superschematic/internal/generator/tsgen"
	"github.com/parable-work/superschematic/internal/sqlmigrate"
	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
)

// TestReadParityOfGoAndTypeScriptOnPostgres runs readParityScript, the
// reads of fixture-finances-db (D90), through both ORMs on the Postgres at
// SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL, and requires the same
// statements, call by call, as TestTableParityOfGoAndTypeScriptOnPostgres
// does: a filter through a to-one relation and one two relations deep, a
// relation's filter of no member, anyOf and an anyOf with a branch of no
// condition, beside a search and in an UpdateMany; select; the dashboard's
// page with its relations included, nested, the one-to-many @hasMany
// include, and a to-one include on GetOne and FindOne; and the
// TransactionListRow projection's GetOne, FindOne, FindMany and FindPage,
// filtered on joined columns, and its next page; and allOf (D99), two OR
// groups ANDed, after an anyOf branch of no condition and in an
// UpdateMany, and on the projection beside its searchText. Each call's include in
// TypeScript names what its Go Fields select, each relation's columns and
// the nested relations.
func TestReadParityOfGoAndTypeScriptOnPostgres(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping compile check in -short mode")
	}
	if os.Getenv("SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL") == "" {
		t.Skip("set SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL to run the Go and TypeScript repositories against one Postgres")
	}
	runTableParity(t, financesFixture, readParityScript, readParityORMTest, "TestReadParity", nil)
}

// readParityScript is the TypeScript side: the reads, recorded as
// tableParityScript records its calls.
const readParityScript = `import { readFileSync, writeFileSync } from 'node:fs';
import pg from 'pg';
import type { OrmPool, OrmQueryable } from '@superschematic/http-runtime/postgres';
import { createOrm } from '@TYPES@/orm';

const [createSQL, out] = process.argv.slice(2);
const dsn = process.env.SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL!;
const schema = 'read_parity_ts_' + process.pid + '_' + Date.now();
const admin = new pg.Client({ connectionString: dsn });
await admin.connect();
await admin.query('CREATE SCHEMA ' + schema);
const base = new pg.Pool({ connectionString: dsn, options: '-c search_path=' + schema + ',public' });
try {
  await base.query(readFileSync(createSQL!, 'utf8'));
  const calls: { name: string; statements: string[] }[] = [];
  const record = (q: OrmQueryable): OrmQueryable => ({
    query(config) {
      calls[calls.length - 1]!.statements.push(config.text);
      return q.query(config as never) as never;
    },
  });
  const pool: OrmPool = {
    ...record(base as unknown as OrmQueryable),
    async connect() {
      const client = await base.connect();
      return { ...record(client as unknown as OrmQueryable), release: (err?: Error | boolean) => client.release(err) };
    },
  };
  const call = async <T>(name: string, fn: () => Promise<T>): Promise<T> => {
    calls.push({ name, statements: [] });
    return fn();
  };
  const orm = createOrm(pool, 'TKbHsHDO6x9RCjbs5c2u4');
  const day = (d: number) => new Date(Date.UTC(2026, 0, d, 12));
  const n = (s: string) => s as never;

  const ann = await call('createAnn', () => orm.user.createOne({ email: 'ann@example.com', name: n('Ann'), createdAt: day(1) }));
  const bank = await call('createBank', () => orm.provider.createOne({ name: n('First Bank'), slug: n('first-bank') }));
  const shop = await call('createShop', () => orm.business.createOne({ name: n('Shop'), slug: n('shop') }));
  const checking = await call('createChecking', () => orm.account.createOne({ name: n('Checking'), slug: n('checking'), providerId: bank.id, ownerId: ann.id }));
  const food = await call('createFood', () => orm.category.createOne({ name: n('Food'), slug: n('food'), color: '#00aa00' }));
  const dining = await call('createDining', () => orm.category.createOne({ name: n('Dining'), slug: n('dining'), color: '#00aa00', parentId: food.id }));
  const groceries = await call('createGroceries', () => orm.category.createOne({ name: n('Groceries'), slug: n('groceries'), color: '#00aa00', parentId: food.id }));
  const beans = await call('createBeans', () =>
    orm.lineItem.createOne({ date: day(5), name: 'Coffee beans', amount: n(-1250), accountId: checking.id, categoryId: groceries.id, businessId: shop.id, userId: ann.id, createdAt: day(5) })
  );
  await call('createDinner', () =>
    orm.lineItem.createOne({ date: day(8), name: 'Dinner and coffee', amount: n(-2000), accountId: checking.id, categoryId: dining.id, businessId: shop.id, userId: ann.id, createdAt: day(8) })
  );
  await call('createSalary', () => orm.lineItem.createOne({ date: day(9), name: 'Salary', amount: n(10000), accountId: checking.id, userId: ann.id, createdAt: day(9) }));

  const either = [{ categoryId: { in: [food.id] } }, { category: { parentId: { in: [food.id] } } }];
  await call('findThroughCategory', () => orm.lineItem.findMany({ category: { parentId: { in: [food.id] } } }, { select: ['id', 'name'], orderBy: [{ field: 'date' }] }));
  await call('findThroughParent', () => orm.lineItem.findMany({ category: { parent: { name: { eq: n('Food') } } }, amount: { lt: n(0) } }, { select: ['id', 'name'] }));
  await call('findWithCategory', () => orm.lineItem.findOne({ category: {} }, { select: ['id', 'name'] }));
  await call('findEither', () => orm.lineItem.findMany({ anyOf: either, searchText: 'coffee', userId: { eq: ann.id } }, { select: ['id', 'name'], limit: 10 }));
  await call('findEitherOrAll', () => orm.lineItem.findMany({ anyOf: [{ categoryId: { in: [food.id] } }, {}], amount: { lt: n(0) } }, { select: ['id'] }));
  await call('updateThroughCategory', () => orm.lineItem.updateMany({ anyOf: either, category: { name: { eq: n('Dining') } } }, { description: 'out' }));
  const coffee = [{ name: { ilike: 'coffee' } }, { description: { ilike: 'coffee' } }];
  await call('findBothGroups', () => orm.lineItem.findMany({ allOf: [{ anyOf: either }, { anyOf: coffee }], userId: { eq: ann.id } }, { select: ['id', 'name'], limit: 10 }));
  await call('findAllOfAfterAll', () =>
    orm.lineItem.findMany({ amount: { lt: n(0) }, allOf: [{ anyOf: [{ categoryId: { in: [food.id] } }, {}] }, { anyOf: coffee }] }, { select: ['id'] })
  );
  await call('updateBothGroups', () => orm.lineItem.updateMany({ allOf: [{ anyOf: either }, { anyOf: coffee }] }, { description: 'coffee, checked' }));
  const page = await call('pageDashboard', () =>
    orm.lineItem.findPage(
      { date: { gte: day(1), lt: day(31) }, anyOf: either, businessId: { eq: shop.id }, amount: { between: [n(-5000), n(0)] }, searchText: 'coffee' },
      {
        select: ['id', 'date', 'name', 'description', 'amount'],
        include: {
          account: { select: ['id', 'name'], include: { provider: { select: ['id', 'name'] } } },
          category: { select: ['id', 'name', 'color'], include: { parent: { select: ['id', 'name'] } } },
          business: { select: ['id', 'name'] },
          user: { select: ['id', 'name'] },
        },
        sort: { field: 'date', desc: true },
        limit: 1,
      }
    )
  );
  await call('pageDashboardAfter', () =>
    orm.lineItem.findPage(
      { anyOf: either },
      { select: ['id', 'name'], include: { category: { select: ['id', 'name'] } }, sort: { field: 'date', desc: true }, limit: 1, after: page.next }
    )
  );
  await call('getWithCategory', () => orm.lineItem.getOne(beans.id, { select: ['id'], include: { category: { select: ['id', 'name'] } } }));
  await call('findOneWithAccount', () => orm.lineItem.findOne({ name: { eq: 'Salary' } }, { select: ['id', 'name'], include: { account: { select: ['id', 'name'] } } }));
  await call('getAccountLines', () => orm.account.getOne(checking.id, { select: ['id'], include: { lineItems: { select: ['id', 'name'] } } }));
  await call('findAccountsLines', () => orm.account.findMany(null, { select: ['id', 'name'], include: { lineItems: { select: ['id', 'name'] } } }));
  await call('deleteDining', () => orm.category.deleteOne(dining.id));
  await call('findThroughDeleted', () => orm.lineItem.findMany({ category: { name: { eq: n('Dining') } } }, { select: ['id'] }));

  const listed = await call('pageList', () =>
    orm.transactionListRow.findPage(
      { anyOf: [{ categoryId: { in: [food.id] } }, { parentCategoryId: { in: [food.id] } }], providerName: { eq: n('First Bank') }, amount: { lt: n(0) } },
      { sort: { field: 'date', desc: true }, limit: 1 }
    )
  );
  await call('pageListAfter', () => orm.transactionListRow.findPage({ businessName: { isNull: false } }, { sort: { field: 'date', desc: true }, limit: 1, after: listed.next }));
  await call('pageListByKey', () => orm.transactionListRow.findPage(null, { limit: 2 }));
  await call('getListed', () => orm.transactionListRow.getOne(beans.id));
  await call('findListed', () => orm.transactionListRow.findOne({ userName: { ilike: 'an' } }, { orderBy: [{ field: 'amount', desc: true }] }));
  await call('findManyListed', () => orm.transactionListRow.findMany({ categoryName: { isNull: true } }, { orderBy: [{ field: 'date' }], limit: 5, offset: 0 }));
  await call('findListedSearch', () =>
    orm.transactionListRow.findMany(
      { searchText: 'coffee beans', allOf: [{ anyOf: [{ categoryId: { in: [food.id] } }, { parentCategoryId: { in: [food.id] } }] }, { amount: { lt: n(0) } }] },
      { orderBy: [{ field: 'date' }], limit: 5 }
    )
  );
  await call('pageListedSearch', () => orm.transactionListRow.findPage({ searchText: 'coffee' }, { sort: { field: 'date', desc: true }, limit: 1 }));
  writeFileSync(out!, JSON.stringify(calls, null, 2));
} finally {
  await base.end();
  await admin.query('DROP SCHEMA ' + schema + ' CASCADE');
  await admin.end();
}
`

// readParityORMTest is the Go side: the same calls through the Go ORM over
// a pool whose tracer records each statement.
const readParityORMTest = `package orm

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	types "example.com/schemas/types/go/fixture-finances-db"
)

type parityCall struct {
	Name       string   ` + "`json:\"name\"`" + `
	Statements []string ` + "`json:\"statements\"`" + `
}

type recorder struct {
	mu    sync.Mutex
	calls []parityCall
}

func (r *recorder) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.calls) > 0 {
		r.calls[len(r.calls)-1].Statements = append(r.calls[len(r.calls)-1].Statements, data.SQL)
	}
	return ctx
}

func (r *recorder) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func (r *recorder) call(name string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, parityCall{Name: name})
}

func TestReadParity(t *testing.T) {
	dsn := os.Getenv("SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL")
	out := os.Getenv("TABLE_PARITY_OUT")
	if dsn == "" || out == "" {
		t.Skip("set SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL and TABLE_PARITY_OUT to run the parity script")
	}
	createSQL, err := os.ReadFile("testdata/create.sql")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	base, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer base.Close()
	schema := fmt.Sprintf("read_parity_go_%d", time.Now().UnixNano())
	if _, err := base.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = base.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE") }()
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = schema + ",public"
	rec := &recorder{}
	cfg.ConnConfig.Tracer = rec
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, string(createSQL)); err != nil {
		pool.Close()
		t.Fatal(err)
	}
	db, err := ConnectWithPool(pool)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	alice, err := types.ParseIdentityUUID("TKbHsHDO6x9RCjbs5c2u4")
	if err != nil {
		t.Fatal(err)
	}
	ctx = WithUserID(ctx, alice)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", rec.calls[len(rec.calls)-1].Name, err)
		}
	}
	day := func(d int) types.TemporalDateTime {
		return types.TemporalDateTime(time.Date(2026, 1, d, 12, 0, 0, 0, time.UTC))
	}
	str := func(s string) *string { return &s }
	i64 := func(n int64) *int64 { return &n }
	no := false
	yes := true
	_ = yes

	rec.call("createAnn")
	ann, err := db.User.CreateOne(ctx, &types.User{Email: "ann@example.com", Name: "Ann", CreatedAt: day(1)})
	must(err)
	rec.call("createBank")
	bank, err := db.Provider.CreateOne(ctx, &types.Provider{Name: "First Bank", Slug: "first-bank"})
	must(err)
	rec.call("createShop")
	shop, err := db.Business.CreateOne(ctx, &types.Business{Name: "Shop", Slug: "shop"})
	must(err)
	rec.call("createChecking")
	checking, err := db.Account.CreateOne(ctx, &types.Account{Name: "Checking", Slug: "checking", Provider: types.Provider{Id: bank.Id}, Owner: &types.User{Id: ann.Id}})
	must(err)
	rec.call("createFood")
	food, err := db.Category.CreateOne(ctx, &types.Category{Name: "Food", Slug: "food", Color: "#00aa00"})
	must(err)
	rec.call("createDining")
	dining, err := db.Category.CreateOne(ctx, &types.Category{Name: "Dining", Slug: "dining", Color: "#00aa00", Parent: &types.Category{Id: food.Id}})
	must(err)
	rec.call("createGroceries")
	groceries, err := db.Category.CreateOne(ctx, &types.Category{Name: "Groceries", Slug: "groceries", Color: "#00aa00", Parent: &types.Category{Id: food.Id}})
	must(err)
	rec.call("createBeans")
	beans, err := db.LineItem.CreateOne(ctx, &types.LineItem{Date: day(5), Name: "Coffee beans", Amount: -1250, Account: types.Account{Id: checking.Id}, Category: &types.Category{Id: groceries.Id}, Business: &types.Business{Id: shop.Id}, User: &types.User{Id: ann.Id}, CreatedAt: day(5)})
	must(err)
	rec.call("createDinner")
	_, err = db.LineItem.CreateOne(ctx, &types.LineItem{Date: day(8), Name: "Dinner and coffee", Amount: -2000, Account: types.Account{Id: checking.Id}, Category: &types.Category{Id: dining.Id}, Business: &types.Business{Id: shop.Id}, User: &types.User{Id: ann.Id}, CreatedAt: day(8)})
	must(err)
	rec.call("createSalary")
	_, err = db.LineItem.CreateOne(ctx, &types.LineItem{Date: day(9), Name: "Salary", Amount: 10000, Account: types.Account{Id: checking.Id}, User: &types.User{Id: ann.Id}, CreatedAt: day(9)})
	must(err)

	inFood := &UUIDFilter{In: []types.IdentityUUID{*food.Id}}
	either := []LineItemFilter{{CategoryID: inFood}, {Category: &CategoryFilter{ParentID: inFood}}}
	idName := LineItemFields{Id: true, Name: true}
	rec.call("findThroughCategory")
	_, _, err = db.LineItem.FindMany(ctx, &LineItemFilter{Category: &CategoryFilter{ParentID: inFood}}, &LineItemFindOptions{Fields: idName, OrderBy: []LineItemOrderBy{{Field: LineItemOrderByDate}}})
	must(err)
	rec.call("findThroughParent")
	_, _, err = db.LineItem.FindMany(ctx, &LineItemFilter{Amount: &Int64Filter{Lt: i64(0)}, Category: &CategoryFilter{Parent: &CategoryFilter{Name: &StringFilter{Eq: str("Food")}}}}, &LineItemFindOptions{Fields: idName})
	must(err)
	rec.call("findWithCategory")
	_, err = db.LineItem.FindOne(ctx, &LineItemFilter{Category: &CategoryFilter{}}, &LineItemFindOptions{Fields: idName})
	must(err)
	rec.call("findEither")
	coffee := "coffee"
	_, _, err = db.LineItem.FindMany(ctx, &LineItemFilter{AnyOf: either, SearchText: &coffee, UserID: &UUIDFilter{Eq: ann.Id}}, &LineItemFindOptions{Fields: idName, Limit: 10})
	must(err)
	rec.call("findEitherOrAll")
	_, _, err = db.LineItem.FindMany(ctx, &LineItemFilter{AnyOf: []LineItemFilter{{CategoryID: inFood}, {}}, Amount: &Int64Filter{Lt: i64(0)}}, &LineItemFindOptions{Fields: LineItemFields{Id: true}})
	must(err)
	rec.call("updateThroughCategory")
	out2 := "out"
	_, err = db.LineItem.UpdateMany(ctx, &LineItemFilter{AnyOf: either, Category: &CategoryFilter{Name: &StringFilter{Eq: str("Dining")}}}, &LineItemUpdate{Description: &out2})
	must(err)
	coffeeText := &StringFilter{ILike: str("coffee")}
	both := []LineItemFilter{{AnyOf: either}, {AnyOf: []LineItemFilter{{Name: coffeeText}, {Description: coffeeText}}}}
	rec.call("findBothGroups")
	_, _, err = db.LineItem.FindMany(ctx, &LineItemFilter{AllOf: both, UserID: &UUIDFilter{Eq: ann.Id}}, &LineItemFindOptions{Fields: idName, Limit: 10})
	must(err)
	rec.call("findAllOfAfterAll")
	_, _, err = db.LineItem.FindMany(ctx, &LineItemFilter{Amount: &Int64Filter{Lt: i64(0)}, AllOf: []LineItemFilter{{AnyOf: []LineItemFilter{{CategoryID: inFood}, {}}}, both[1]}}, &LineItemFindOptions{Fields: LineItemFields{Id: true}})
	must(err)
	rec.call("updateBothGroups")
	_, err = db.LineItem.UpdateMany(ctx, &LineItemFilter{AllOf: both}, &LineItemUpdate{Description: str("coffee, checked")})
	must(err)
	rec.call("pageDashboard")
	start, end := time.Time(day(1)), time.Time(day(31))
	page, err := db.LineItem.FindPage(ctx, &LineItemFilter{
		Date:       &DateTimeFilter{Gte: &start, Lt: &end},
		AnyOf:      either,
		BusinessID: &UUIDFilter{Eq: shop.Id},
		Amount:     &Int64Filter{Between: &Int64Range{Min: -5000, Max: 0}},
		SearchText: &coffee,
	}, &LineItemPageOptions{
		Fields: LineItemFields{
			Id: true, Date: true, Name: true, Description: true, Amount: true,
			AccountNested:  AccountFields{Id: true, Name: true, ProviderNested: ProviderFields{Id: true, Name: true}},
			CategoryNested: CategoryFields{Id: true, Name: true, Color: true, ParentNested: &CategoryFields{Id: true, Name: true}},
			BusinessNested: BusinessFields{Id: true, Name: true},
			UserNested:     UserFields{Id: true, Name: true},
		},
		Sort:  LineItemSort{Field: LineItemSortByDate, Desc: true},
		Limit: 1,
	})
	must(err)
	rec.call("pageDashboardAfter")
	_, err = db.LineItem.FindPage(ctx, &LineItemFilter{AnyOf: either}, &LineItemPageOptions{
		Fields: LineItemFields{Id: true, Name: true, CategoryNested: CategoryFields{Id: true, Name: true}},
		Sort:   LineItemSort{Field: LineItemSortByDate, Desc: true}, Limit: 1, After: page.Next,
	})
	must(err)
	rec.call("getWithCategory")
	_, err = db.LineItem.GetOne(ctx, *beans.Id, &LineItemGetOptions{Fields: LineItemFields{Id: true, CategoryNested: CategoryFields{Id: true, Name: true}}})
	must(err)
	rec.call("findOneWithAccount")
	_, err = db.LineItem.FindOne(ctx, &LineItemFilter{Name: &StringFilter{Eq: str("Salary")}}, &LineItemFindOptions{Fields: LineItemFields{Id: true, Name: true, AccountNested: AccountFields{Id: true, Name: true}}})
	must(err)
	rec.call("getAccountLines")
	_, err = db.Account.GetOne(ctx, *checking.Id, &AccountGetOptions{Fields: AccountFields{Id: true, LineItemsNested: &LineItemFields{Id: true, Name: true}}})
	must(err)
	rec.call("findAccountsLines")
	_, _, err = db.Account.FindMany(ctx, nil, &AccountFindOptions{Fields: AccountFields{Id: true, Name: true, LineItemsNested: &LineItemFields{Id: true, Name: true}}})
	must(err)
	rec.call("deleteDining")
	must(db.Category.DeleteOne(ctx, *dining.Id))
	rec.call("findThroughDeleted")
	_, _, err = db.LineItem.FindMany(ctx, &LineItemFilter{Category: &CategoryFilter{Name: &StringFilter{Eq: str("Dining")}}}, &LineItemFindOptions{Fields: LineItemFields{Id: true}})
	must(err)

	listEither := []TransactionListRowFilter{{CategoryId: inFood}, {ParentCategoryId: inFood}}
	rec.call("pageList")
	listed, err := db.TransactionListRow().FindPage(ctx, &TransactionListRowFilter{AnyOf: listEither, ProviderName: &StringFilter{Eq: str("First Bank")}, Amount: &Int64Filter{Lt: i64(0)}},
		&TransactionListRowPageOptions{Sort: TransactionListRowSort{Field: TransactionListRowSortByDate, Desc: true}, Limit: 1})
	must(err)
	rec.call("pageListAfter")
	_, err = db.TransactionListRow().FindPage(ctx, &TransactionListRowFilter{BusinessName: &StringFilter{IsNull: &no}},
		&TransactionListRowPageOptions{Sort: TransactionListRowSort{Field: TransactionListRowSortByDate, Desc: true}, Limit: 1, After: listed.Next})
	must(err)
	rec.call("pageListByKey")
	_, err = db.TransactionListRow().FindPage(ctx, nil, &TransactionListRowPageOptions{Limit: 2})
	must(err)
	rec.call("getListed")
	_, err = db.TransactionListRow().GetOne(ctx, *beans.Id)
	must(err)
	rec.call("findListed")
	_, err = db.TransactionListRow().FindOne(ctx, &TransactionListRowFilter{UserName: &StringFilter{ILike: str("an")}}, &TransactionListRowFindOptions{OrderBy: []TransactionListRowOrderBy{{Field: TransactionListRowOrderByAmount, Desc: true}}})
	must(err)
	rec.call("findManyListed")
	_, _, err = db.TransactionListRow().FindMany(ctx, &TransactionListRowFilter{CategoryName: &StringFilter{IsNull: &yes}}, &TransactionListRowFindOptions{OrderBy: []TransactionListRowOrderBy{{Field: TransactionListRowOrderByDate}}, Limit: 5})
	must(err)
	rec.call("findListedSearch")
	_, _, err = db.TransactionListRow().FindMany(ctx, &TransactionListRowFilter{SearchText: str("coffee beans"), AllOf: []TransactionListRowFilter{{AnyOf: listEither}, {Amount: &Int64Filter{Lt: i64(0)}}}},
		&TransactionListRowFindOptions{OrderBy: []TransactionListRowOrderBy{{Field: TransactionListRowOrderByDate}}, Limit: 5})
	must(err)
	rec.call("pageListedSearch")
	_, err = db.TransactionListRow().FindPage(ctx, &TransactionListRowFilter{SearchText: str("coffee")}, &TransactionListRowPageOptions{Sort: TransactionListRowSort{Field: TransactionListRowSortByDate, Desc: true}, Limit: 1})
	must(err)

	data, err := json.MarshalIndent(rec.calls, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(out, data, 0o644); err != nil {
		t.Fatal(err)
	}
}
`

func manyToManyTestSchema(t *testing.T) *ir.Schema {
	t.Helper()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "schema.config.json"), []byte(`{"name":"m2m-db","kind":"DB","outputs":{}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	const doc = `{
  "name": "m2m-db",
  "kind": "DB",
  "scalars": {
    "Identity.UUID": {"name": "Identity.UUID", "languagePrimitive": "string"},
    "Temporal.DateTime": {"name": "Temporal.DateTime", "languagePrimitive": "string"}
  },
  "types": {
    "Board": {
      "name": "Board",
      "role": "DBTable",
      "fields": [
        {"name": "id", "typeRef": {"name": "Identity.UUID"}, "required": true, "key": true, "autoGenerated": true},
        {"name": "title", "typeRef": {"name": "string"}, "required": true},
        {"name": "labels", "typeRef": {"name": "Label", "isArray": true}, "manyToMany": true},
        {"name": "tags", "typeRef": {"name": "Tag", "isArray": true}, "manyToMany": true}
      ]
    },
    "Label": {
      "name": "Label",
      "role": "DBTable",
      "fields": [
        {"name": "id", "typeRef": {"name": "Identity.UUID"}, "required": true, "key": true, "autoGenerated": true},
        {"name": "name", "typeRef": {"name": "string"}, "required": true},
        {"name": "deletedAt", "typeRef": {"name": "Temporal.DateTime"}}
      ]
    },
    "Tag": {
      "name": "Tag",
      "role": "DBTable",
      "fields": [
        {"name": "id", "typeRef": {"name": "Identity.UUID"}, "required": true, "key": true, "autoGenerated": true},
        {"name": "slug", "typeRef": {"name": "string"}, "required": true}
      ]
    }
  }
}`
	if err := os.WriteFile(filepath.Join(dir, "src", "m2m.schema.json"), []byte(doc), 0o644); err != nil {
		t.Fatal(err)
	}
	schema, err := loader.LoadService(dir)
	if err != nil {
		t.Fatalf("load m2m schema: %v", err)
	}
	return schema
}

// TestManyToManyReadParityOfGoAndTypeScriptOnPostgres verifies that the Go
// and TypeScript ORMs run identical SQL statements and return identical
// results for @manyToMany join-table reads (include/hydrate, filter-through,
// soft-delete exclusion, shared targets, and empty lists) on live Postgres.
func TestManyToManyReadParityOfGoAndTypeScriptOnPostgres(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping compile check in -short mode")
	}
	if os.Getenv("SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL") == "" {
		t.Skip("set SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL to run the Go and TypeScript repositories against one Postgres")
	}
	bun, err := exec.LookPath("bun")
	if err != nil {
		testpaths.RequireOrSkipTS(t, "bun not available: "+err.Error())
	}
	paths := testpaths.Local(t)
	testpaths.BuildHTTPRuntime(t, bun, paths)

	const service = "m2m-db"
	schema := manyToManyTestSchema(t)
	ormDir := generateORMModuleOf(t, schema, service)
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	typesDir := filepath.Join(root, "types", "typescript", service)
	output, err := tsgen.Generate(schema, tsgen.Options{SchemaName: service, Clock: codegen.FixedClock(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))})
	if err != nil {
		t.Fatalf("generate typescript types: %v", err)
	}
	if err := tsgen.SetScalarLibSpec(output, paths, typesDir); err != nil {
		t.Fatal(err)
	}
	if err := tsgen.WriteTypes(output, typesDir); err != nil {
		t.Fatal(err)
	}
	if err := (tsgen.WorkspaceRoot{OutputRoot: root, Paths: paths}).Write(); err != nil {
		t.Fatal(err)
	}
	install := exec.Command(bun, "install")
	install.Dir = root
	if out, err := install.CombinedOutput(); err != nil {
		testpaths.RequireOrSkipTS(t, "bun install failed: "+err.Error()+"\n"+string(out))
	}
	script := strings.ReplaceAll(manyToManyParityScript, "@TYPES@", naming.Default().NpmTypesPackage(service))
	createSQL := filepath.Join(ormDir, "testdata", "create.sql")
	if err := os.WriteFile(filepath.Join(typesDir, "parity.ts"), []byte(script), 0o644); err != nil {
		t.Fatal(err)
	}
	tsOut := filepath.Join(root, "statements.ts.json")
	run := exec.Command(bun, "parity.ts", createSQL, tsOut)
	run.Dir = typesDir
	if out, err := run.CombinedOutput(); err != nil {
		t.Fatalf("the TypeScript side failed: %v\n%s", err, out)
	}

	goOut := filepath.Join(root, "statements.go.json")
	t.Setenv("TABLE_PARITY_OUT", goOut)
	if err := os.WriteFile(filepath.Join(ormDir, "m2m_parity_test.go"), []byte(manyToManyParityGoTest), 0o644); err != nil {
		t.Fatal(err)
	}
	if out := runORMModule(t, ormDir); !strings.Contains(out, "--- PASS: TestManyToManyReadParity ") {
		t.Fatalf("the Go side did not pass:\n%s", out)
	}

	read := func(path string) []parityCall {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var calls []parityCall
		if err := json.Unmarshal(data, &calls); err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		return calls
	}
	tsCalls, goCalls := read(tsOut), read(goOut)
	if len(tsCalls) != len(goCalls) {
		t.Fatalf("call count mismatch: ts=%d go=%d", len(tsCalls), len(goCalls))
	}
	for i := range tsCalls {
		if tsCalls[i].Name != goCalls[i].Name {
			t.Fatalf("call %d name mismatch: ts=%q go=%q", i, tsCalls[i].Name, goCalls[i].Name)
		}
		if !slices.Equal(tsCalls[i].Statements, goCalls[i].Statements) {
			t.Errorf("call %s SQL differs:\n  TS: %q\n  Go: %q", tsCalls[i].Name, tsCalls[i].Statements, goCalls[i].Statements)
		}
	}
}

const manyToManyParityScript = `import { readFileSync, writeFileSync } from 'node:fs';
import pg from 'pg';
import type { OrmPool, OrmQueryable } from '@superschematic/http-runtime/postgres';
import { uuidToDb } from '@superschematic/http-runtime/postgres';
import { createOrm } from '@TYPES@/orm';

const [createSQL, out] = process.argv.slice(2);
const dsn = process.env.SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL!;
const schema = 'm2m_parity_ts_' + process.pid + '_' + Date.now();
const admin = new pg.Client({ connectionString: dsn });
await admin.connect();
await admin.query('CREATE SCHEMA ' + schema);
const base = new pg.Pool({ connectionString: dsn, options: '-c search_path=' + schema + ',public' });
try {
  await base.query(readFileSync(createSQL!, 'utf8'));
  const calls: { name: string; statements: string[] }[] = [];
  const record = (q: OrmQueryable): OrmQueryable => ({
    query(config) {
      calls[calls.length - 1]!.statements.push(config.text);
      return q.query(config as never) as never;
    },
  });
  const pool: OrmPool = {
    ...record(base as unknown as OrmQueryable),
    async connect() {
      const client = await base.connect();
      return { ...record(client as unknown as OrmQueryable), release: (err?: Error | boolean) => client.release(err) };
    },
  };
  const call = async <T>(name: string, fn: () => Promise<T>): Promise<T> => {
    calls.push({ name, statements: [] });
    return fn();
  };
  const orm = createOrm(pool, 'TKbHsHDO6x9RCjbs5c2u4');

  const boardA = await call('createBoardA', () => orm.board.createOne({ title: 'Alpha' }));
  const boardB = await call('createBoardB', () => orm.board.createOne({ title: 'Beta' }));
  const boardC = await call('createBoardC', () => orm.board.createOne({ title: 'Empty' }));
  const urgent = await call('createUrgent', () => orm.label.createOne({ name: 'urgent' }));
  const backlog = await call('createBacklog', () => orm.label.createOne({ name: 'backlog' }));
  const gone = await call('createGone', () => orm.label.createOne({ name: 'gone' }));

  await base.query(
    'INSERT INTO board_label (board_id, label_id) VALUES ($1, $2), ($1, $3), ($4, $2), ($4, $5)',
    [uuidToDb(boardA.id), uuidToDb(urgent.id), uuidToDb(backlog.id), uuidToDb(boardB.id), uuidToDb(gone.id)]
  );
  await call('deleteGone', () => orm.label.deleteOne(gone.id));

  const gotA = await call('getBoardA', () => orm.board.getOne(boardA.id, { select: ['id', 'title'], include: { labels: { select: ['id', 'name'] } } }));
  if (gotA.labels.map(l => l.name).sort().join(',') !== 'backlog,urgent') {
    throw new Error('getBoardA labels = ' + JSON.stringify(gotA.labels));
  }
  const gotB = await call('getBoardB', () => orm.board.getOne(boardB.id, { select: ['id', 'title'], include: { labels: { select: ['id', 'name'] } } }));
  if (gotB.labels.map(l => l.name).join(',') !== 'urgent') {
    throw new Error('getBoardB labels = ' + JSON.stringify(gotB.labels));
  }
  const gotC = await call('getBoardC', () => orm.board.getOne(boardC.id, { select: ['id', 'title'], include: { labels: { select: ['id', 'name'] } } }));
  if (gotC.labels.length !== 0) {
    throw new Error('getBoardC labels = ' + JSON.stringify(gotC.labels));
  }

  const foundOne = await call('findOneBoardA', () => orm.board.findOne({ title: { eq: 'Alpha' } }, { select: ['id', 'title'], include: { labels: { select: ['id', 'name'] } } }));
  if (!foundOne || foundOne.labels.length !== 2) {
    throw new Error('findOneBoardA = ' + JSON.stringify(foundOne));
  }

  const all = await call('findManyBoards', () => orm.board.findMany(null, { select: ['id', 'title'], include: { labels: { select: ['id', 'name'] } }, orderBy: [{ field: 'title' }] }));
  const summary = all.rows.map(b => b.title + ':' + b.labels.map(l => l.name).sort().join('+')).join(';');
  if (summary !== 'Alpha:backlog+urgent;Beta:urgent;Empty:') {
    throw new Error('findManyBoards summary = ' + summary);
  }

  const byUrgent = await call('filterByUrgent', () => orm.board.findMany({ labels: { name: { eq: 'urgent' } } }, { select: ['id', 'title'], orderBy: [{ field: 'title' }] }));
  if (byUrgent.rows.map(b => b.title).join(',') !== 'Alpha,Beta') {
    throw new Error('filterByUrgent = ' + JSON.stringify(byUrgent.rows));
  }
  const byGone = await call('filterByGone', () => orm.board.findMany({ labels: { name: { eq: 'gone' } } }, { select: ['id', 'title'] }));
  if (byGone.rows.length !== 0) {
    throw new Error('filterByGone = ' + JSON.stringify(byGone.rows));
  }

  const page = await call('pageBoards', () => orm.board.findPage(null, { select: ['id', 'title'], include: { labels: { select: ['id', 'name'] } }, sort: { field: 'title' }, limit: 2 }));
  if (page.rows.length !== 2 || page.rows[0]!.labels.length !== 2 || page.rows[1]!.labels.length !== 1) {
    throw new Error('pageBoards = ' + JSON.stringify(page.rows));
  }

  writeFileSync(out!, JSON.stringify(calls, null, 2));
} finally {
  await base.end();
  await admin.query('DROP SCHEMA ' + schema + ' CASCADE');
  await admin.end();
}
`

const manyToManyParityGoTest = `package orm

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	types "example.com/schemas/types/go/m2m-db"
)

type parityCall struct {
	Name       string   ` + "`json:\"name\"`" + `
	Statements []string ` + "`json:\"statements\"`" + `
}

type recorder struct {
	mu    sync.Mutex
	calls []parityCall
}

func (r *recorder) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.calls) > 0 {
		r.calls[len(r.calls)-1].Statements = append(r.calls[len(r.calls)-1].Statements, data.SQL)
	}
	return ctx
}

func (r *recorder) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func (r *recorder) call(name string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, parityCall{Name: name})
}

func TestManyToManyReadParity(t *testing.T) {
	dsn := os.Getenv("SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL")
	out := os.Getenv("TABLE_PARITY_OUT")
	if dsn == "" || out == "" {
		t.Fatal("TABLE_PARITY_OUT and SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL must be set")
	}
	ctx := context.Background()
	schema := fmt.Sprintf("m2m_parity_go_%d", os.Getpid())
	admin, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close(ctx)
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	defer admin.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE")

	rec := &recorder{}
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = schema + ",public"
	cfg.ConnConfig.Tracer = rec
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	createSQL, err := os.ReadFile("testdata/create.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, string(createSQL)); err != nil {
		t.Fatal(err)
	}
	db, err := ConnectWithPool(pool)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	actor, err := types.ParseIdentityUUID("TKbHsHDO6x9RCjbs5c2u4")
	if err != nil {
		t.Fatal(err)
	}
	ctx = WithUserID(ctx, actor)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	str := func(s string) *string { return &s }

	rec.call("createBoardA")
	boardA, err := db.Board.CreateOne(ctx, &types.Board{Title: "Alpha"})
	must(err)
	rec.call("createBoardB")
	boardB, err := db.Board.CreateOne(ctx, &types.Board{Title: "Beta"})
	must(err)
	rec.call("createBoardC")
	boardC, err := db.Board.CreateOne(ctx, &types.Board{Title: "Empty"})
	must(err)
	rec.call("createUrgent")
	urgent, err := db.Label.CreateOne(ctx, &types.Label{Name: "urgent"})
	must(err)
	rec.call("createBacklog")
	backlog, err := db.Label.CreateOne(ctx, &types.Label{Name: "backlog"})
	must(err)
	rec.call("createGone")
	gone, err := db.Label.CreateOne(ctx, &types.Label{Name: "gone"})
	must(err)

	// Seed board_label outside recorded calls (same as TS harness).
	rec.mu.Lock()
	savedCalls := rec.calls
	rec.calls = nil
	rec.mu.Unlock()
	_, err = pool.Exec(ctx,
		"INSERT INTO board_label (board_id, label_id) VALUES ($1, $2), ($1, $3), ($4, $2), ($4, $5)",
		boardA.Id.ToUUID(), urgent.Id.ToUUID(), backlog.Id.ToUUID(), boardB.Id.ToUUID(), gone.Id.ToUUID(),
	)
	must(err)
	rec.mu.Lock()
	rec.calls = savedCalls
	rec.mu.Unlock()

	rec.call("deleteGone")
	must(db.Label.DeleteOne(ctx, *gone.Id))

	labelFields := &LabelFields{Id: true, Name: true}
	boardFields := BoardFields{Id: true, Title: true, LabelsNested: labelFields}
	namesOf := func(labels []types.Label) string {
		names := make([]string, len(labels))
		for i, l := range labels {
			names[i] = l.Name
		}
		slices.Sort(names)
		return strings.Join(names, ",")
	}

	rec.call("getBoardA")
	gotA, err := db.Board.GetOne(ctx, *boardA.Id, &BoardGetOptions{Fields: boardFields})
	must(err)
	if got := namesOf(gotA.Labels); got != "backlog,urgent" {
		t.Fatalf("getBoardA labels = %q, want backlog,urgent", got)
	}
	rec.call("getBoardB")
	gotB, err := db.Board.GetOne(ctx, *boardB.Id, &BoardGetOptions{Fields: boardFields})
	must(err)
	if got := namesOf(gotB.Labels); got != "urgent" {
		t.Fatalf("getBoardB labels = %q, want urgent", got)
	}
	rec.call("getBoardC")
	gotC, err := db.Board.GetOne(ctx, *boardC.Id, &BoardGetOptions{Fields: boardFields})
	must(err)
	if gotC.Labels == nil || len(gotC.Labels) != 0 {
		t.Fatalf("getBoardC labels = %#v, want empty non-nil slice", gotC.Labels)
	}

	rec.call("findOneBoardA")
	foundOne, err := db.Board.FindOne(ctx, &BoardFilter{Title: &StringFilter{Eq: str("Alpha")}}, &BoardFindOptions{Fields: boardFields})
	must(err)
	if foundOne == nil || len(foundOne.Labels) != 2 {
		t.Fatalf("findOneBoardA = %+v", foundOne)
	}

	rec.call("findManyBoards")
	all, _, err := db.Board.FindMany(ctx, nil, &BoardFindOptions{Fields: boardFields, OrderBy: []BoardOrderBy{{Field: BoardOrderByTitle}}})
	must(err)
	var parts []string
	for _, b := range all {
		parts = append(parts, b.Title+":"+strings.ReplaceAll(namesOf(b.Labels), ",", "+"))
	}
	if got := strings.Join(parts, ";"); got != "Alpha:backlog+urgent;Beta:urgent;Empty:" {
		t.Fatalf("findManyBoards summary = %q", got)
	}

	rec.call("filterByUrgent")
	byUrgent, _, err := db.Board.FindMany(ctx, &BoardFilter{Labels: &LabelFilter{Name: &StringFilter{Eq: str("urgent")}}}, &BoardFindOptions{Fields: BoardFields{Id: true, Title: true}, OrderBy: []BoardOrderBy{{Field: BoardOrderByTitle}}})
	must(err)
	if len(byUrgent) != 2 || byUrgent[0].Title != "Alpha" || byUrgent[1].Title != "Beta" {
		t.Fatalf("filterByUrgent = %+v", byUrgent)
	}

	rec.call("filterByGone")
	byGone, _, err := db.Board.FindMany(ctx, &BoardFilter{Labels: &LabelFilter{Name: &StringFilter{Eq: str("gone")}}}, &BoardFindOptions{Fields: BoardFields{Id: true, Title: true}})
	must(err)
	if len(byGone) != 0 {
		t.Fatalf("filterByGone = %+v, want empty", byGone)
	}

	rec.call("pageBoards")
	page, err := db.Board.FindPage(ctx, nil, &BoardPageOptions{Fields: boardFields, Sort: BoardSort{Field: BoardSortByTitle}, Limit: 2})
	must(err)
	if len(page.Rows) != 2 || len(page.Rows[0].Labels) != 2 || len(page.Rows[1].Labels) != 1 {
		t.Fatalf("pageBoards = %+v", page.Rows)
	}

	data, err := json.MarshalIndent(rec.calls, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(out, data, 0o644); err != nil {
		t.Fatal(err)
	}
}
`

// TestManyToManyGoOnSQLite exercises @manyToMany join-table hydration and
// filtering in the generated Go SQLite ORM against live SQLite.
func TestManyToManyGoOnSQLite(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping SQLite compile and runtime test in -short mode")
	}
	const service = "m2m-db"
	schema := manyToManyTestSchema(t)
	ormDir := generateORMModuleOf(t, schema, service, func(o *Options) { o.SQLite = true })
	model, err := sqlmigrate.BuildModel(schema, sqlgen.Options{SchemaName: service}, sqlmigrate.SQLite)
	if err != nil {
		t.Fatalf("SQLite model: %v", err)
	}
	ddl, err := sqlmigrate.CreateSQL(model)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ormDir, "testdata", "sqlite.sql"), []byte(ddl), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ormDir, "many_to_many_sqlite_test.go"), []byte(manyToManySQLiteGoTest), 0o644); err != nil {
		t.Fatal(err)
	}
	require := exec.Command("go", "mod", "edit", "-require=modernc.org/sqlite@"+sqliteDriverVersion)
	require.Dir = ormDir
	if out, err := require.CombinedOutput(); err != nil {
		t.Fatalf("go mod edit: %v\n%s", err, out)
	}
	tidyGeneratedModule(t, ormDir)
	cmd := exec.Command("go", "test", "-count=1", "-v", "-run", "^TestSQLiteManyToMany$", ".")
	cmd.Dir = ormDir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go test in generated SQLite ORM module: %v\n%s", err, out)
	}
}

const manyToManySQLiteGoTest = `package orm

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	types "example.com/schemas/types/go/m2m-db"
	_ "modernc.org/sqlite"
)

func TestSQLiteManyToMany(t *testing.T) {
	raw, err := sql.Open("sqlite", SQLiteDSN(filepath.Join(t.TempDir(), "test.db")))
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	ddl, err := os.ReadFile(filepath.Join("testdata", "sqlite.sql"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(string(ddl)); err != nil {
		t.Fatal(err)
	}
	// A soft delete stamps its acting user, on SQLite as on Postgres.
	ctx := WithUserID(context.Background(), types.NewUUID())
	db, err := OpenSQLite(ctx, raw)
	if err != nil {
		t.Fatal(err)
	}
	str := func(s string) *string { return &s }

	boardA, err := db.Board.CreateOne(ctx, &types.Board{Title: "Alpha"})
	if err != nil {
		t.Fatal(err)
	}
	boardB, err := db.Board.CreateOne(ctx, &types.Board{Title: "Beta"})
	if err != nil {
		t.Fatal(err)
	}
	boardC, err := db.Board.CreateOne(ctx, &types.Board{Title: "Empty"})
	if err != nil {
		t.Fatal(err)
	}
	urgent, err := db.Label.CreateOne(ctx, &types.Label{Name: "urgent"})
	if err != nil {
		t.Fatal(err)
	}
	backlog, err := db.Label.CreateOne(ctx, &types.Label{Name: "backlog"})
	if err != nil {
		t.Fatal(err)
	}
	gone, err := db.Label.CreateOne(ctx, &types.Label{Name: "gone"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(
		"INSERT INTO board_label (board_id, label_id) VALUES (?1, ?2), (?1, ?3), (?4, ?2), (?4, ?5)",
		boardA.Id.ToUUID().String(), urgent.Id.ToUUID().String(), backlog.Id.ToUUID().String(),
		boardB.Id.ToUUID().String(), gone.Id.ToUUID().String(),
	); err != nil {
		t.Fatal(err)
	}
	if err := db.Label.DeleteOne(ctx, *gone.Id); err != nil {
		t.Fatal(err)
	}

	boardFields := BoardFields{Id: true, Title: true, LabelsNested: &LabelFields{Id: true, Name: true}}
	namesOf := func(labels []types.Label) string {
		names := make([]string, len(labels))
		for i, l := range labels {
			names[i] = l.Name
		}
		slices.Sort(names)
		return strings.Join(names, ",")
	}

	gotA, err := db.Board.GetOne(ctx, *boardA.Id, &BoardGetOptions{Fields: boardFields})
	if err != nil {
		t.Fatal(err)
	}
	if got := namesOf(gotA.Labels); got != "backlog,urgent" {
		t.Fatalf("GetOne boardA labels = %q, want backlog,urgent", got)
	}
	gotB, err := db.Board.GetOne(ctx, *boardB.Id, &BoardGetOptions{Fields: boardFields})
	if err != nil {
		t.Fatal(err)
	}
	if got := namesOf(gotB.Labels); got != "urgent" {
		t.Fatalf("GetOne boardB labels = %q, want urgent (soft-deleted gone excluded)", got)
	}
	gotC, err := db.Board.GetOne(ctx, *boardC.Id, &BoardGetOptions{Fields: boardFields})
	if err != nil {
		t.Fatal(err)
	}
	if gotC.Labels == nil || len(gotC.Labels) != 0 {
		t.Fatalf("GetOne boardC labels = %#v, want empty non-nil slice", gotC.Labels)
	}

	all, _, err := db.Board.FindMany(ctx, nil, &BoardFindOptions{Fields: boardFields, OrderBy: []BoardOrderBy{{Field: BoardOrderByTitle}}})
	if err != nil {
		t.Fatal(err)
	}
	var parts []string
	for _, b := range all {
		parts = append(parts, b.Title+":"+strings.ReplaceAll(namesOf(b.Labels), ",", "+"))
	}
	if got := strings.Join(parts, ";"); got != "Alpha:backlog+urgent;Beta:urgent;Empty:" {
		t.Fatalf("FindMany summary = %q", got)
	}

	byUrgent, _, err := db.Board.FindMany(ctx, &BoardFilter{Labels: &LabelFilter{Name: &StringFilter{Eq: str("urgent")}}}, &BoardFindOptions{Fields: BoardFields{Id: true, Title: true}, OrderBy: []BoardOrderBy{{Field: BoardOrderByTitle}}})
	if err != nil {
		t.Fatal(err)
	}
	if len(byUrgent) != 2 || byUrgent[0].Title != "Alpha" || byUrgent[1].Title != "Beta" {
		t.Fatalf("FindMany filter urgent = %+v", byUrgent)
	}
	byGone, _, err := db.Board.FindMany(ctx, &BoardFilter{Labels: &LabelFilter{Name: &StringFilter{Eq: str("gone")}}}, &BoardFindOptions{Fields: BoardFields{Id: true, Title: true}})
	if err != nil {
		t.Fatal(err)
	}
	if len(byGone) != 0 {
		t.Fatalf("FindMany filter gone = %+v, want empty", byGone)
	}
}
`
