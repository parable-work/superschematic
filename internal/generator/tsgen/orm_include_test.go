package tsgen

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/sqlgen"
	"github.com/parable-work/superschematic/internal/loader"
	"github.com/parable-work/superschematic/internal/registry"
	"github.com/parable-work/superschematic/internal/sqlmigrate"
)

// includeCheck is a file of fixture-finances-db's package that tsc checks
// (D90): a read's rows hold what its options select and include, each
// relation typed by its kind, one, one or null, or a list, and nested
// includes typed in turn; a filter reaches through a relation and ORs
// filters; findMany's total is undefined under count: false (D89), and a
// number otherwise; and a relation, a member or an option the table does
// not have is refused. allOf takes the table's filters, nested in anyOf
// and in itself, and the projection's allOf and searchText its own (D99);
// a member of another table's filter in allOf is refused, and so is
// searchText on a table without search fields.
const includeCheck = `import type { FixtureFinancesDbOrm, LineItemFilter, LineItemPageKey, LineItemRow, LineItemSortField, TransactionListRow } from './orm';

declare const orm: FixtureFinancesDbOrm;
declare const ids: readonly string[];
declare const sortField: LineItemSortField;
declare const desc: boolean | undefined;
declare const after: LineItemPageKey | null;

// A read that selects and includes nothing reads the row type, as before.
export async function plain(): Promise<LineItemRow[]> {
  const one: LineItemRow = await orm.lineItem.getOne(ids[0] as never);
  const page = await orm.lineItem.findPage({ userId: { eq: one.userId as never } }, { sort: { field: sortField, desc }, after, limit: 10 });
  const kept: LineItemRow[] = page.rows;
  return orm.transaction(async tx => {
    const { rows } = await tx.lineItem.findMany({ accountId: { eq: one.accountId } }, { limit: 1000, orderBy: [{ field: 'date', desc: true }] });
    return [...kept, ...rows];
  });
}

export async function dashboard(): Promise<void> {
  const page = await orm.lineItem.findPage(
    {
      date: { gte: new Date('2026-01-01'), lt: new Date('2026-02-01') },
      anyOf: [{ categoryId: { in: ids as never } }, { category: { parentId: { in: ids as never } } }],
      amount: { between: ['-100' as never, '0' as never] },
      searchText: 'coffee',
    },
    {
      include: { account: { include: { provider: true } }, category: { include: { parent: true } }, business: true, user: true, notes: true },
      sort: { field: 'date', desc: true },
      limit: 50,
    }
  );
  const row = page.rows[0]!;
  // Account is required and keeps no deleted rows: one row.
  const provider: string = row.account.provider.name;
  // A category may be unset, or soft-deleted: one or null.
  const parent: string | undefined = row.category?.parent?.name;
  const color: string | undefined = row.category?.color;
  const business: string | undefined = row.business?.name;
  const notes: string[] = row.notes.map(note => note.content);
  // @ts-expect-error A category may be null.
  const unchecked: string = row.category.color;
  // @ts-expect-error The account's relations load only when included.
  void row.account.business;
  void [provider, parent, color, business, notes, unchecked, page.next];

  const picked = await orm.lineItem.findMany({ business: { slug: { eq: 'shop' as never } } }, { select: ['id', 'date', 'amount'], limit: 10 });
  const first = picked.rows[0]!;
  const kept: [string, Date] = [first.id, first.date];
  // @ts-expect-error select leaves name out of the row.
  void first.name;
  void kept;

  const one = await orm.account.getOne(ids[0] as never, { include: { lineItems: { select: ['id', 'amount'] } } });
  const amounts: unknown[] = one.lineItems.map(line => line.amount);
  // @ts-expect-error The line items' select leaves name out.
  void one.lineItems[0]!.name;
  void amounts;

  const children = await orm.category.findOne({ slug: { eq: 'food' as never } }, { include: { categories: true, lineItemsBySubCategory: true } });
  void children?.categories.length;
  void children?.lineItemsBySubCategory.length;

  // @ts-expect-error LineItem has no relation vendor.
  await orm.lineItem.findMany(null, { include: { category: true, vendor: true } });
  // @ts-expect-error select names LineItem's members.
  await orm.lineItem.findMany(null, { select: ['vendor'] });
  // @ts-expect-error A misspelled option is refused.
  await orm.lineItem.findMany(null, { limt: 10 });

  // count: false (D89) beside an include: total is undefined, and a read
  // that counts has a number.
  const uncounted = await orm.lineItem.findMany(null, { count: false, include: { category: true } });
  const none: undefined = uncounted.total;
  const categoryName: string | undefined = uncounted.rows[0]?.category?.name;
  const counted: number = (await orm.lineItem.findMany(null, { include: { account: true } })).total;
  // @ts-expect-error A read without its count has no total to add to.
  const sum: number = uncounted.total + 1;
  void [none, categoryName, counted, sum];

  const flat = await orm.transactionListRow.findPage(
    { parentCategoryId: { in: ids as never }, accountName: { ilike: 'card' }, anyOf: [{ categoryName: { eq: 'Food' as never } }, { businessId: { isNull: false } }] },
    { sort: { field: 'date', desc: true }, limit: 25 }
  );
  const listed: TransactionListRow[] = flat.rows;
  const providerName: string = listed[0]!.providerName;
  const parentName: string | null = listed[0]!.parentCategoryName;
  void [providerName, parentName, flat.next];

  // allOf (D99): two OR groups ANDed, and nested both ways.
  const food: LineItemFilter[] = [{ categoryId: { in: ids as never } }, { category: { parentId: { in: ids as never } } }];
  const both: LineItemFilter = { allOf: [{ anyOf: food }, { anyOf: [{ name: { ilike: 'coffee' } }, { description: { ilike: 'coffee' } }] }] };
  await orm.lineItem.findPage({ ...both, searchText: 'coffee' }, { sort: { field: 'date', desc: true }, limit: 50 });
  await orm.lineItem.findMany({ anyOf: [both, { allOf: [{ allOf: [both] }, { amount: { lt: '0' as never } }] }] }, { count: false });
  await orm.lineItem.updateMany({ allOf: [both] }, { description: 'checked' });
  await orm.note.deleteMany({ allOf: [{ lineItem: both }, { content: { ilike: 'office' } }] });
  // @ts-expect-error allOf takes LineItem's filters, which have no slug.
  await orm.lineItem.findMany({ allOf: [{ slug: { eq: 'food' } }] });
  // @ts-expect-error Category has no search fields, so its filter has no searchText.
  await orm.category.findMany({ searchText: 'food' });

  // #664: per-include includeDeleted, and one-to-many orderBy and limit.
  const withOpts = await orm.account.findMany(null, {
    include: {
      owner: { includeDeleted: true },
      lineItems: { select: ['id', 'amount'], includeDeleted: true, orderBy: [{ field: 'amount', desc: true }], limit: 2 },
    },
    count: false,
  });
  void withOpts.rows[0]?.owner?.name;
  void withOpts.rows[0]?.lineItems[0]?.amount;
  await orm.account.getOne(ids[0] as never, { includeDeleted: true });
  // @ts-expect-error To-one include does not accept limit.
  await orm.lineItem.findMany(null, { include: { category: { limit: 1 } } });
  // @ts-expect-error To-one include does not accept orderBy.
  await orm.lineItem.findMany(null, { include: { category: { orderBy: [{ field: 'name' }] } } });

  // #664: sort through to-one relations (1-hop and 2-hop).
  await orm.lineItem.findMany(null, {
    orderBy: [{ field: 'category.name' }, { field: 'category.parent.name', desc: true }, { field: 'amount', desc: true }],
    count: false,
  });
  await orm.lineItem.findOne(null, { orderBy: [{ field: 'account.provider.name' }] });
  // @ts-expect-error Unknown leaf column on relation order path.
  await orm.lineItem.findMany(null, { orderBy: [{ field: 'category.bogus' }] });
  // @ts-expect-error Cannot sort through a one-to-many relation.
  await orm.lineItem.findMany(null, { orderBy: [{ field: 'notes.content' }] });
  const searched = await orm.transactionListRow.findMany(
    { searchText: 'coffee', allOf: [{ anyOf: [{ categoryId: { in: ids as never } }, { parentCategoryId: { in: ids as never } }] }, { amount: { lt: '0' as never } }] },
    { select: ['id', 'name'] }
  );
  const searchedName: string = searched.rows[0]!.name;
  void searchedName;
  // @ts-expect-error The projection's allOf takes its own filters, which have no category.
  await orm.transactionListRow.findMany({ allOf: [{ category: { parentId: { in: ids as never } } }] });
}
`

// TestIncludeAndSelectTypeTheRows type-checks fixture-finances-db's
// package with includeCheck (D90). It skips without bun unless
// SUPERSCHEMATIC_REQUIRE_TS_CHECKS says the gate must run.
func TestIncludeAndSelectTypeTheRows(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping compile check in -short mode")
	}
	schema, err := loader.LoadService(filepath.Join(fixturesDir, "fixture-finances-db"))
	if err != nil {
		t.Fatal(err)
	}
	buildTSPackages(t, []tsPackageCase{{name: "fixture-finances-db", schema: schema, extra: map[string]string{"include.check.ts": includeCheck}}})
}

const manyToManyIncludeCheck = `import type { FixtureMergeSqliteDbOrm, LabelRow } from './orm';

declare const orm: FixtureMergeSqliteDbOrm;
declare const id: string;

export async function manyToManyTypes(): Promise<void> {
  const board = await orm.board.getOne(id as never, { include: { labels: true } });
  const labels: LabelRow[] = board.labels;
  const picked = await orm.board.findMany(
    { labels: { name: { eq: 'urgent' } } },
    { select: ['id', 'title'], include: { labels: { select: ['id', 'name'] } } }
  );
  const firstLabelName: string | undefined = picked.rows[0]?.labels[0]?.name;
  // @ts-expect-error select leaves parentId out of the included label rows.
  void picked.rows[0]?.labels[0]?.parentId;
  void [labels, firstLabelName];
}
`

const manyToManySQLiteRuntimeTest = `import { expect, test } from 'bun:test';
import { mkdtempSync, readFileSync, rmSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { Database } from 'bun:sqlite';
import { openSqlite } from '@superschematic/http-runtime/sqlite';
import { uuidToDb } from '@superschematic/http-runtime/postgres';
import { createOrm } from './orm-sqlite';

test('@manyToMany include and filter work on SQLite with soft-delete filtering', async () => {
  const dir = mkdtempSync(join(tmpdir(), 'ts-orm-m2m-sqlite-'));
  const file = join(dir, 'm2m.db');
  const ddl = new Database(file, { create: true });
  ddl.exec(readFileSync('./create.sqlite.sql', 'utf8'));
  ddl.close();
  const db = openSqlite(file);
  try {
    const orm = createOrm(db, 'TKbHsHDO6x9RCjbs5c2u4');

    const boardA = await orm.board.createOne({ title: 'Alpha' });
    const boardB = await orm.board.createOne({ title: 'Beta' });
    const boardC = await orm.board.createOne({ title: 'Empty' });
    const urgent = await orm.label.createOne({ name: 'urgent' });
    const backlog = await orm.label.createOne({ name: 'backlog' });
    const gone = await orm.label.createOne({ name: 'gone' });

    await db.prepare('INSERT INTO board_label (board_id, label_id) VALUES (?1, ?2), (?1, ?3), (?4, ?2), (?4, ?5)')
      .bind(uuidToDb(boardA.id), uuidToDb(urgent.id), uuidToDb(backlog.id), uuidToDb(boardB.id), uuidToDb(gone.id))
      .run();
    await orm.label.deleteOne(gone.id);

    const gotA = await orm.board.getOne(boardA.id, { select: ['id', 'title'], include: { labels: { select: ['id', 'name'] } } });
    expect(gotA.labels.map(l => l.name).sort()).toEqual(['backlog', 'urgent']);

    const gotB = await orm.board.getOne(boardB.id, { include: { labels: true } });
    expect(gotB.labels.map(l => l.name)).toEqual(['urgent']);

    const gotC = await orm.board.getOne(boardC.id, { include: { labels: true } });
    expect(gotC.labels).toEqual([]);

    const all = await orm.board.findMany(null, {
      select: ['id', 'title'],
      include: { labels: { select: ['id', 'name'] } },
      orderBy: [{ field: 'title' }],
    });
    expect(all.rows.map(b => b.title + ':' + b.labels.map(l => l.name).sort().join('+'))).toEqual([
      'Alpha:backlog+urgent',
      'Beta:urgent',
      'Empty:',
    ]);

    const byUrgent = await orm.board.findMany({ labels: { name: { eq: 'urgent' } } }, { orderBy: [{ field: 'title' }] });
    expect(byUrgent.rows.map(b => b.title)).toEqual(['Alpha', 'Beta']);

    const byGone = await orm.board.findMany({ labels: { name: { eq: 'gone' } } });
    expect(byGone.rows).toEqual([]);
  } finally {
    db.close();
    rmSync(dir, { recursive: true, force: true });
  }
});
`

// TestManyToManyIncludeAndFilterTypeCheckAndSQLite type-checks @manyToMany
// include and filter types on fixture-merge-db and executes them against live
// SQLite (D107).
func TestManyToManyIncludeAndFilterTypeCheckAndSQLite(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping compile and runtime check in -short mode")
	}
	const fixture = "fixture-merge-sqlite-db"
	reg := registry.New(naming.Default())
	schema, err := loader.LoadService(filepath.Join(fixturesDir, fixture), loader.WithRegistry(reg))
	if err != nil {
		t.Fatalf("load %s: %v", fixture, err)
	}
	model, err := sqlmigrate.BuildModel(schema, sqlgen.Options{SchemaName: fixture}, sqlmigrate.SQLite)
	if err != nil {
		t.Fatalf("SQLite model: %v", err)
	}
	sqliteDDL, err := sqlmigrate.CreateSQL(model)
	if err != nil {
		t.Fatal(err)
	}
	typesRoot, bunPath := buildTSPackages(t, []tsPackageCase{{
		name:     fixture,
		schema:   schema,
		registry: reg,
		sqlite:   true,
		extra: map[string]string{
			"many_to_many.check.ts": manyToManyIncludeCheck,
		},
	}})
	dir := filepath.Join(typesRoot, fixture)
	if err := os.WriteFile(filepath.Join(dir, "create.sqlite.sql"), []byte(sqliteDDL), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "many_to_many_sqlite.test.ts"), []byte(manyToManySQLiteRuntimeTest), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(bunPath, "test", "./many_to_many_sqlite.test.ts")
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("bun test many_to_many_sqlite.test.ts failed: %v\n%s", err, out)
	}
}
