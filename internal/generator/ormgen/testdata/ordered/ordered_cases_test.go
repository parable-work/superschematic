package orm

// fixture-ordered-db's tables through the generated repositories (#1316),
// on each dialect: ordered_postgres_test.go and ordered_sqlite_test.go open
// the database and run these cases over the repositories' interfaces. A
// create lands at the end of its group; the moves and arrange place a row;
// and a page that names no sort reads the rows in the order a person set,
// as a list with no sort reads in development and runtime mode: by what
// within holds, then by position, then by key, a row with no value of a
// term after those that hold one. A page that names a sort reads as it did.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sort"
	"testing"

	types "example.com/schemas/types/go/fixture-ordered-db"
	"github.com/google/uuid"
)

// orderedTables is what the cases run through: one dialect's repositories,
// and a write past them.
type orderedTables struct {
	sheets SheetRepositoryInterface
	rows   RowRepositoryInterface
	views  ViewRepositoryInterface
	tasks  TaskRepositoryInterface
	// includes is a dialect whose repositories read a few rows of each
	// parent in one statement, Postgres.
	includes bool
	// exec writes past the repositories. Its placeholders are $1, $2, ...
	// and a key binds as its hyphenated text.
	exec func(ctx context.Context, query string, args ...any) error
}

// orderedCases are the cases runOrderedCases runs, by name, which the
// generator's test holds the module's output to.
var orderedCases = []string{
	"a create lands at the end of its sheet",
	"a move and an arrange place a row through the repository",
	"a list with no sort pages through both sheets in the order set",
	"a list with a sort reads as it did",
	"a page key whose row is gone is ErrPageKey in the table's order",
	"tasks page by their lane, bytewise, those of no lane last",
	"views page in the one order of the table, those with no position last",
}

func runOrderedCases(t *testing.T, ctx context.Context, tables orderedTables) {
	sheet := func(t *testing.T, name string) types.Sheet {
		t.Helper()
		created, err := tables.sheets.CreateOne(ctx, &types.Sheet{Name: name})
		if err != nil {
			t.Fatalf("create the sheet %s: %v", name, err)
		}
		return *created
	}
	row := func(t *testing.T, of types.Sheet, title string) *types.Row {
		t.Helper()
		created, err := tables.rows.CreateOne(ctx, &RowCreate{Sheet: of, Title: title})
		if err != nil {
			t.Fatalf("create the row %s: %v", title, err)
		}
		if created.Rank == "" {
			t.Fatalf("the row %s was created with no position", title)
		}
		return created
	}
	// A row made before the table composed Ordered: no position.
	unplaced := func(t *testing.T, of types.Sheet, title string) {
		t.Helper()
		if err := tables.exec(ctx, `INSERT INTO "row" (id, sheet_id, title) VALUES ($1, $2, $3)`, uuid.NewString(), of.Id.ToUUID().String(), title); err != nil {
			t.Fatalf("insert the row %s past the repository: %v", title, err)
		}
	}
	// The rows filter finds, read a page at a time with no sort.
	paged := func(t *testing.T, filter *RowFilter, limit int) []*types.Row {
		t.Helper()
		var out []*types.Row
		options := &RowPageOptions{Fields: RowFields{}.All(), Limit: limit}
		for pages := 0; ; pages++ {
			page, err := tables.rows.FindPage(ctx, filter, options)
			if err != nil {
				t.Fatalf("page %d: %v", pages, err)
			}
			if len(page.Rows) > limit || pages > 50 {
				t.Fatalf("page %d holds %d rows of a limit of %d", pages, len(page.Rows), limit)
			}
			out = append(out, page.Rows...)
			if page.Next == nil {
				return out
			}
			options.After = page.Next
		}
	}
	titles := func(rows []*types.Row) []string {
		out := make([]string, len(rows))
		for i, r := range rows {
			out[i] = r.Title
		}
		return out
	}
	of := func(s types.Sheet) *RowFilter { return &RowFilter{SheetID: &UUIDFilter{Eq: s.Id}} }
	wantTitles := func(t *testing.T, what string, got []*types.Row, want ...string) {
		t.Helper()
		if !slices.Equal(titles(got), want) {
			t.Fatalf("%s: the rows read %v, want %v", what, titles(got), want)
		}
	}

	one, two := sheet(t, "One"), sheet(t, "Two")
	var a1, a2, a3 *types.Row

	t.Run(orderedCases[0], func(t *testing.T) {
		a1 = row(t, one, "a1")
		b1 := row(t, two, "b1")
		a2 = row(t, one, "a2")
		b2 := row(t, two, "b2")
		a3 = row(t, one, "a3")
		if !(a1.Rank < a2.Rank && a2.Rank < a3.Rank) || !(b1.Rank < b2.Rank) {
			t.Fatalf("the positions are %q %q %q and %q %q, want each sheet's rising", a1.Rank, a2.Rank, a3.Rank, b1.Rank, b2.Rank)
		}
		wantTitles(t, "sheet one", paged(t, of(one), 2), "a1", "a2", "a3")
		wantTitles(t, "sheet two", paged(t, of(two), 2), "b1", "b2")
	})

	t.Run(orderedCases[1], func(t *testing.T) {
		rank := tables.rows.Rank()
		if _, err := rank.MoveBefore(ctx, *a3.Id, RowRankMoveBeforeParams{Id: a1.Id.String()}); err != nil {
			t.Fatalf("moveBefore: %v", err)
		}
		wantTitles(t, "after moveBefore", paged(t, of(one), 2), "a3", "a1", "a2")
		if _, err := rank.MoveAfter(ctx, *a3.Id, RowRankMoveAfterParams{Id: a2.Id.String()}); err != nil {
			t.Fatalf("moveAfter: %v", err)
		}
		wantTitles(t, "after moveAfter", paged(t, of(one), 2), "a1", "a2", "a3")
		if _, err := rank.MoveToStart(ctx, *a2.Id, nil); err != nil {
			t.Fatalf("moveToStart: %v", err)
		}
		wantTitles(t, "after moveToStart", paged(t, of(one), 2), "a2", "a1", "a3")
		if _, err := rank.MoveToEnd(ctx, *a2.Id, nil); err != nil {
			t.Fatalf("moveToEnd: %v", err)
		}
		wantTitles(t, "after moveToEnd", paged(t, of(one), 2), "a1", "a3", "a2")
		within, err := json.Marshal(one.Id.String())
		if err != nil {
			t.Fatal(err)
		}
		arranged, err := rank.Arrange(ctx, RowRankArrangeParams{Ids: []string{a2.Id.String(), a1.Id.String(), a3.Id.String()}, Within: within})
		if err != nil {
			t.Fatalf("arrange: %v", err)
		}
		if len(arranged.Moved) != 1 || arranged.Moved[0].Id != a2.Id.String() {
			t.Fatalf("arrange moved %+v, want the one row a2", arranged.Moved)
		}
		wantTitles(t, "after arrange", paged(t, of(one), 2), "a2", "a1", "a3")
		wantTitles(t, "sheet two, which no move touched", paged(t, of(two), 2), "b1", "b2")
	})

	t.Run(orderedCases[2], func(t *testing.T) {
		// Two rows of each sheet with no position: they read after the
		// sheet's placed rows, by key among themselves.
		unplaced(t, one, "a-old")
		unplaced(t, one, "a-old")
		unplaced(t, two, "b-old")
		all, _, err := tables.rows.FindMany(ctx, nil, &RowFindOptions{Fields: RowFields{}.All(), Limit: 100})
		if err != nil {
			t.Fatalf("read every row: %v", err)
		}
		if len(all) != 8 {
			t.Fatalf("the table holds %d rows, want 8", len(all))
		}
		// The handler's order (ordered_sort and Order::compare): the
		// sheet's key, then the position, a row with none last, then the
		// row's key.
		sort.SliceStable(all, func(i, j int) bool {
			x, y := all[i], all[j]
			xs, ys := x.Sheet.Id.ToUUID(), y.Sheet.Id.ToUUID()
			if by := bytes.Compare(xs[:], ys[:]); by != 0 {
				return by < 0
			}
			if (x.Rank == "") != (y.Rank == "") {
				return y.Rank == ""
			}
			if x.Rank != y.Rank {
				return x.Rank < y.Rank
			}
			xk, yk := x.Id.ToUUID(), y.Id.ToUUID()
			return bytes.Compare(xk[:], yk[:]) < 0
		})
		first, second := []string{"a2", "a1", "a3", "a-old", "a-old"}, []string{"b1", "b2", "b-old"}
		oneBytes, twoBytes := one.Id.ToUUID(), two.Id.ToUUID()
		want := append(slices.Clone(first), second...)
		if bytes.Compare(oneBytes[:], twoBytes[:]) > 0 {
			want = append(slices.Clone(second), first...)
		}
		if !slices.Equal(titles(all), want) {
			t.Fatalf("the rows in the handler's order are %v, want %v", titles(all), want)
		}
		for _, limit := range []int{1, 2, 3, 100} {
			got := paged(t, nil, limit)
			if len(got) != len(all) {
				t.Fatalf("pages of %d read %d rows %v, want %d", limit, len(got), titles(got), len(all))
			}
			for i := range got {
				if *got[i].Id != *all[i].Id {
					t.Fatalf("pages of %d read %v, want %v: row %d differs", limit, titles(got), titles(all), i)
				}
			}
		}
		// A read of the sheets that includes three rows of each, and
		// names no order for them, takes each sheet's first three of the
		// order set: the placed rows before any with no position.
		if tables.includes {
			sheets, _, err := tables.sheets.FindMany(ctx, nil, &SheetFindOptions{
				Fields:    SheetFields{Id: true, Name: true, RowsNested: &RowFields{Title: true}, RowsLimit: 3},
				OrderBy:   []SheetOrderBy{{Field: SheetOrderByName}},
				SkipCount: true,
			})
			if err != nil {
				t.Fatalf("read the sheets with three rows of each: %v", err)
			}
			var got []string
			for _, s := range sheets {
				for _, r := range s.Rows {
					got = append(got, s.Name+":"+r.Title)
				}
			}
			if want := []string{"One:a2", "One:a1", "One:a3", "Two:b1", "Two:b2", "Two:b-old"}; !slices.Equal(got, want) {
				t.Fatalf("three rows of each sheet read %v, want %v", got, want)
			}
		}
		// Descending with no field named is the same order from its other
		// end, a row with no position still after those with one.
		page, err := tables.rows.FindPage(ctx, of(one), &RowPageOptions{Fields: RowFields{}.All(), Sort: RowSort{Desc: true}})
		if err != nil {
			t.Fatalf("the table's order, descending: %v", err)
		}
		if got := titles(page.Rows); !slices.Equal(got[:3], []string{"a3", "a1", "a2"}) || got[3] != "a-old" || got[4] != "a-old" {
			t.Fatalf("the table's order, descending, reads %v", got)
		}
	})

	t.Run(orderedCases[3], func(t *testing.T) {
		byTitle, err := tables.rows.FindPage(ctx, nil, &RowPageOptions{Fields: RowFields{}.All(), Sort: RowSort{Field: RowSortByTitle}})
		if err != nil {
			t.Fatalf("sort by title: %v", err)
		}
		if got := titles(byTitle.Rows); !sort.StringsAreSorted(got) || len(got) != 8 {
			t.Fatalf("a sort by title reads %v", got)
		}
		byKey, err := tables.rows.FindPage(ctx, nil, &RowPageOptions{Fields: RowFields{}.All(), Sort: RowSort{Field: RowSortById}, Limit: 3})
		if err != nil {
			t.Fatalf("sort by id: %v", err)
		}
		next, err := tables.rows.FindPage(ctx, nil, &RowPageOptions{Fields: RowFields{}.All(), Sort: RowSort{Field: RowSortById}, Limit: 100, After: byKey.Next})
		if err != nil {
			t.Fatalf("sort by id, the next page: %v", err)
		}
		keys := append(byKey.Rows, next.Rows...)
		if len(keys) != 8 {
			t.Fatalf("a sort by id reads %d rows, want 8", len(keys))
		}
		for i := 1; i < len(keys); i++ {
			x, y := keys[i-1].Id.ToUUID(), keys[i].Id.ToUUID()
			if bytes.Compare(x[:], y[:]) >= 0 {
				t.Fatalf("a sort by id reads %v, not in key order", titles(keys))
			}
		}
	})

	t.Run(orderedCases[4], func(t *testing.T) {
		three := sheet(t, "Three")
		gone := row(t, three, "c1")
		row(t, three, "c2")
		if err := tables.rows.DeleteOne(ctx, *gone.Id); err != nil {
			t.Fatalf("delete: %v", err)
		}
		_, err := tables.rows.FindPage(ctx, of(three), &RowPageOptions{Fields: RowFields{}.All(), After: &RowPageKey{Id: *gone.Id}})
		if !errors.Is(err, ErrPageKey) {
			t.Fatalf("a page after a deleted row: %v, want ErrPageKey", err)
		}
	})

	t.Run(orderedCases[5], func(t *testing.T) {
		for _, task := range [][2]string{{"t1", "b"}, {"t2", ""}, {"t3", "B"}, {"t4", "b"}, {"t5", "a"}, {"t6", ""}, {"t7", "B"}} {
			created, err := tables.tasks.CreateOne(ctx, &TaskCreate{Title: task[0], Lane: task[1]})
			if err != nil {
				t.Fatalf("create the task %s: %v", task[0], err)
			}
			if created.Rank == "" {
				t.Fatalf("the task %s was created with no position", task[0])
			}
			if version := created.Id[6] >> 4; version != 7 {
				t.Fatalf("the task %s has a version %d UUID as its key, want version 7", task[0], version)
			}
		}
		// Code points order B before a and b, where a language's collation
		// orders a first; the tasks of no lane are a group, read last.
		want := []string{"t3", "t7", "t5", "t1", "t4", "t2", "t6"}
		for _, limit := range []int{2, 3, 100} {
			var got []string
			options := &TaskPageOptions{Fields: TaskFields{}.All(), Limit: limit}
			for pages := 0; pages < 20; pages++ {
				page, err := tables.tasks.FindPage(ctx, nil, options)
				if err != nil {
					t.Fatalf("a page of tasks: %v", err)
				}
				for _, task := range page.Rows {
					got = append(got, task.Title)
				}
				if page.Next == nil {
					break
				}
				options.After = &TaskPageKey{Id: page.Next.Id}
			}
			if !slices.Equal(got, want) {
				t.Fatalf("pages of %d tasks read %v, want %v", limit, got, want)
			}
		}
	})

	t.Run(orderedCases[6], func(t *testing.T) {
		for _, name := range []string{"v1", "v2", "v3"} {
			if _, err := tables.views.CreateOne(ctx, &ViewCreate{Name: name}); err != nil {
				t.Fatalf("create the view %s: %v", name, err)
			}
		}
		if err := tables.exec(ctx, `INSERT INTO "view" (id, "name") VALUES ($1, $2)`, uuid.NewString(), "v-old"); err != nil {
			t.Fatalf("insert a view past the repository: %v", err)
		}
		found, err := tables.views.FindOne(ctx, &ViewFilter{Name: &StringFilter{Eq: ptrTo("v3")}}, &ViewFindOptions{Fields: ViewFields{}.All()})
		if err != nil {
			t.Fatalf("find v3: %v", err)
		}
		if _, err := tables.views.Rank().MoveToStart(ctx, *found.Id, nil); err != nil {
			t.Fatalf("moveToStart: %v", err)
		}
		want := []string{"v3", "v1", "v2", "v-old"}
		for _, limit := range []int{1, 2, 100} {
			var got []string
			options := &ViewPageOptions{Fields: ViewFields{}.All(), Limit: limit}
			for pages := 0; pages < 20; pages++ {
				page, err := tables.views.FindPage(ctx, nil, options)
				if err != nil {
					t.Fatalf("a page of views: %v", err)
				}
				for _, view := range page.Rows {
					got = append(got, view.Name)
				}
				if page.Next == nil {
					break
				}
				options.After = &ViewPageKey{Id: page.Next.Id}
			}
			if !slices.Equal(got, want) {
				t.Fatalf("pages of %d views read %v, want %v", limit, got, want)
			}
		}
	})
}

func ptrTo[T any](value T) *T { return &value }
