package tsgen

import "testing"

// orderedCheck is the file tsc checks fixture-ordered-db's repositories
// against (#1316): a findPage names no sort and reads its rows in the
// table's order; the operations of rank, a move on the row whose key it
// takes and arrange on the table; a position string | null on a row; and
// the position the behavior's, which no create sets.
const orderedCheck = `import type { FixtureOrderedDbOrm, RowRow } from './orm';

export async function inOrder(orm: FixtureOrderedDbOrm, id: RowRow['id'], other: RowRow['id']): Promise<RowRow[]> {
  const moved = await orm.row.rank.moveBefore(id, { id: other });
  const position: string = moved.position;
  void position;
  const arranged = await orm.row.rank.arrange({ ids: [id, other], within: null });
  void arranged.moved;
  return (await orm.row.findPage(null, { limit: 2 })).rows;
}

export const position = (row: RowRow): string | null => row.rank;

// @ts-expect-error The position is the behavior's: no create sets it.
export const placed = (orm: FixtureOrderedDbOrm, sheetId: RowRow['sheetId']) => orm.row.createOne({ sheetId, title: 'x', rank: 'a' });
`

// orderedSQLiteCheck is orderedCheck over the ./orm-sqlite entry's
// repositories.
const orderedSQLiteCheck = `import { createOrm } from './orm-sqlite';
import type { SqlDatabase } from '@superschematic/http-runtime/d1';
import type { IdentityUUID } from './types';

export async function inOrder(db: SqlDatabase, id: IdentityUUID, other: IdentityUUID): Promise<string[]> {
  const orm = createOrm(db);
  await orm.row.rank.moveBefore(id, { id: other });
  return (await orm.row.findPage(null, { limit: 2 })).rows.map(row => row.title);
}
`

// orderedRun is the Ordered tables' end-to-end test (#1316) on either
// dialect.
var orderedRun = featureRun{
	fixture:     "fixture-ordered-db",
	test:        "ordered.test.ts",
	check:       map[string]string{"ordered.check.ts": orderedCheck},
	sqliteCheck: map[string]string{"ordered.check.ts": orderedSQLiteCheck},
	cases: []string{
		"a create lands at the end of its sheet",
		"a move and an arrange place a row through the repository",
		"a list with no sort pages through both sheets in the order set",
		"a list with a sort reads as it did",
		"a page key whose row is gone names no place in the table's order",
		"tasks page by their lane, bytewise, those of no lane last",
		"views page in the one order of the table, those with no position last",
	},
}

// TestOrderedTablesEndToEnd generates fixture-ordered-db's TypeScript
// package, type-checks it against orderedCheck, and runs
// testdata/orm/ordered.test.ts in it with bun over the generated create.sql
// in a schema of its own at SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL
// (#1316): a create lands at the end of its sheet; a move and an arrange
// place a row through the repository; and a findPage that names no sort
// reads the rows, a page at a time, in the order a person set, as a list
// with no sort reads in development and runtime mode, where one that names
// a sort reads as it did. It skips without the database.
func TestOrderedTablesEndToEnd(t *testing.T) {
	runFeature(t, orderedRun, false)
}

// TestOrderedTablesEndToEndOnSQLite runs it on a SQLite file the
// database's SQLite create.sql made, over the ./orm-sqlite entry's
// repositories.
func TestOrderedTablesEndToEndOnSQLite(t *testing.T) {
	runFeature(t, orderedRun, true)
}
