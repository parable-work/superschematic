package ormutil

import (
	"errors"
	"strings"
	"testing"
)

func TestReadRelated(t *testing.T) {
	key := func(row *int) (any, error) { return *row, nil }
	r := Relation{Table: "item", Key: "item.id", Where: " WHERE item.tenant = $1", Terms: []string{"item.created DESC"}}
	for _, scenario := range []string{"exact", "continued", "missing", "repeated", "failed"} {
		t.Run(scenario, func(t *testing.T) {
			calls := 0
			failed := errors.New("read failed")
			rows, err := ReadRelated(r, []any{"tenant"}, func(where, order string, args []any, limit int) ([]*int, error) {
				calls++
				if calls > 2 {
					t.Fatal("paging loop")
				}
				if order != " ORDER BY item.created DESC, item.id ASC" || limit != RelationPageSize+1 {
					t.Fatalf("order=%q limit=%d", order, limit)
				}
				if calls == 2 {
					if strings.Count(where, r.Where) != 2 || !strings.Contains(where, "item.id = $2") || len(args) != 2 || args[0] != "tenant" || args[1] != RelationPageSize-1 {
						t.Fatalf("cursor did not keep the scope of the first page: %q, %v", where, args)
					}
					switch scenario {
					case "missing":
						return nil, nil
					case "continued":
						last := RelationPageSize
						return []*int{&last}, nil
					case "failed":
						return nil, failed
					}
				}
				if scenario == "exact" {
					limit--
				}
				page := make([]*int, limit)
				for i := range page {
					page[i] = &i
				}
				return page, nil
			}, key)
			switch scenario {
			case "exact":
				if err != nil || len(rows) != RelationPageSize || calls != 1 {
					t.Fatalf("rows=%d err=%v calls=%d", len(rows), err, calls)
				}
			case "continued":
				if err != nil || len(rows) != RelationPageSize+1 || *rows[len(rows)-1] != RelationPageSize {
					t.Fatalf("rows=%d err=%v", len(rows), err)
				}
			default:
				if err == nil || rows != nil || (scenario == "failed" && !errors.Is(err, failed)) {
					t.Fatalf("partial reads must fail: rows=%d err=%v", len(rows), err)
				}
			}
		})
	}
}
