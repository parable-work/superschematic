package ormutil

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

type testTx struct {
	pgx.Tx
	log                    []string
	commitErr, rollbackErr error
}

func (tx *testTx) begin(context.Context) (pgx.Tx, error) {
	tx.log = append(tx.log, "begin")
	return tx, nil
}
func (tx *testTx) Commit(context.Context) error {
	tx.log = append(tx.log, "commit")
	return tx.commitErr
}
func (tx *testTx) Rollback(context.Context) error {
	tx.log = append(tx.log, "rollback")
	return tx.rollbackErr
}
func (tx *testTx) Exec(_ context.Context, text string, _ ...any) (pgconn.CommandTag, error) {
	tx.log = append(tx.log, text)
	return pgconn.CommandTag{}, nil
}

func TestTransactionLifecycle(t *testing.T) {
	fail := errors.New("failure")
	for _, tc := range []struct {
		name                string
		setup, work, commit error
		want                []string
	}{
		{"success", nil, nil, nil, []string{"begin", "setup", "hold", "work", "commit", "signals", "first", "second", "release"}},
		{"setup failure", fail, nil, nil, []string{"begin", "setup", "rollback"}},
		{"callback failure", nil, fail, nil, []string{"begin", "setup", "hold", "work", "rollback", "release"}},
		{"commit failure", nil, nil, fail, []string{"begin", "setup", "hold", "work", "commit", "release"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tx := &testTx{commitErr: tc.commit}
			mark := func(action string) { tx.log = append(tx.log, action) }
			var commit Commit
			commit.Add(func(context.Context) { mark("first") })
			commit.Add(func(context.Context) { mark("second") })
			err := Transaction(t.Context(), tx.begin, TxHooks{
				Commit: &commit, Report: func() { mark("signals") },
				Setup: func(context.Context, pgx.Tx) error { mark("setup"); return tc.setup },
				Hold:  func(pgx.Tx) func() { mark("hold"); return func() { mark("release") } },
			}, func(pgx.Tx) error { mark("work"); return tc.work })
			if !slices.Equal(tx.log, tc.want) || (tc.name == "success" && err != nil) || (tc.name != "success" && !errors.Is(err, fail)) {
				t.Fatalf("%v, error %v", tx.log, err)
			}
		})
	}
}

func TestRollbackCauseAndSavepoint(t *testing.T) {
	fail := errors.New("lost connection")
	tx := &testTx{rollbackErr: fail}
	err := Transaction(t.Context(), tx.begin, TxHooks{}, func(pgx.Tx) error { return fmt.Errorf("callback: %w", context.Canceled) })
	if !errors.Is(err, fail) || !errors.Is(err, context.Canceled) {
		t.Fatalf("lost cause: %v", err)
	}
	tx.log = nil
	err = Savepoint(t.Context(), tx, "save", "rollback to", "release", func() { tx.log = append(tx.log, "discard signals") }, func() error { return fail })
	if !errors.Is(err, fail) || !slices.Equal(tx.log, []string{"save", "rollback to", "discard signals", "release"}) {
		t.Fatalf("%v, error %v", tx.log, err)
	}
}

func TestHydrationIsLocalToEachORM(t *testing.T) {
	var first, second HydrationGuard
	first.SetRelationHydrationObserver(func(e RelationHydrationGuardEvent) {
		if e.Reason != RelationHydrationCycle {
			t.Errorf("unexpected event %v", e)
		}
	})
	ctx, ok := first.Enter(t.Context(), "Item", "child", "Item", true)
	if !ok {
		t.Fatal("first expansion blocked")
	}
	if _, ok := second.Enter(ctx, "Item", "child", "Item", true); !ok {
		t.Fatal("another ORM saw the first path")
	}
	if _, ok := first.Enter(ctx, "Item", "child", "Item", true); ok {
		t.Fatal("cycle was not detected")
	}
}

func TestBatchAndUpsert(t *testing.T) {
	rows := [][]BatchInsertCell{
		{{Column: "k", Set: true, Value: 1}, {Column: "x"}, {Column: "unused"}},
		{{Column: "k"}, {Column: "x", Set: true, Value: "a"}, {Column: "unused"}},
	}
	columns, tuples, values := BuildBatchInsert(rows)
	if !slices.Equal(columns, []string{"k", "x"}) || !slices.Equal(tuples, []string{"($1, DEFAULT)", "(DEFAULT, $2)"}) || !reflect.DeepEqual(values, []any{1, "a"}) {
		t.Fatalf("%v %v %v", columns, tuples, values)
	}
	if _, ok := UpsertCellValues(rows[0], columns); ok {
		t.Fatal("default matched a key")
	}
	var assignment = UpdateAssignments{Mode: ConflictUpdate, Values: values}
	assignment.Set("x = $%d", "x", "$%d", "a")
	if where := UpsertWhere("live", assignment.CompareCurrent, assignment.CompareNext, true); where != " WHERE live AND (x) IS DISTINCT FROM ($3)" {
		t.Fatalf("where = %q", where)
	}
	key, ok := UpsertKeyText(UpsertKeyValue(time.Unix(0, 1001), false))
	if !ok || key != `"1970-01-01T00:00:00.000001Z"` {
		t.Fatalf("key = %q", key)
	}
	matcher := NewUpsertMatcher([]string{key, "", key}, []bool{true, false, true})
	if matcher.Take(key, true) != 0 || matcher.Take("other", true) != 1 || matcher.Take(key, true) != 2 || matcher.Take(key, true) != -1 {
		t.Fatal("input assignment changed")
	}
}
