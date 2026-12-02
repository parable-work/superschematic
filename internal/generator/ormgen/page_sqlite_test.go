package ormgen

import "testing"

// TestMultiFieldFindPageOnSQLite generates the SQLite ORM module for
// fixture-db and runs multi-field FindPage keyset pagination against a real
// SQLite database: mixed ASC/DESC directions, nullable columns with NULLS LAST,
// id tie-breaks, missing cursor ErrPageKey, and duplicate-field refusal.
func TestMultiFieldFindPageOnSQLite(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping SQLite compile and run check in -short mode")
	}
	runSQLiteModuleTest(t, "fixture-db", multiFieldPageSQLiteTest, "TestMultiFieldFindPageOnSQLite")
}

const multiFieldPageSQLiteTest = `package orm

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	types "example.com/schemas/types/go/fixture-db"
	_ "modernc.org/sqlite"
)

func TestMultiFieldFindPageOnSQLite(t *testing.T) {
	ctx := context.Background()
	rawDB, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "page.db"))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer rawDB.Close()
	rawDB.SetMaxOpenConns(1)

	ddl, err := os.ReadFile(filepath.Join("testdata", "sqlite.sql"))
	if err != nil {
		t.Fatalf("read sqlite ddl: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, string(ddl)); err != nil {
		t.Fatalf("apply ddl: %v", err)
	}

	db, err := OpenSQLite(ctx, rawDB)
	if err != nil {
		t.Fatalf("open sqlite orm: %v", err)
	}
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	ts := func(hours int) time.Time { return base.Add(time.Duration(hours) * time.Hour) }

	// Seed 6 rows with seatCount ties and nullable updatedAt values:
	//   - seatCount=10: Alpha (updatedAt=h2, id=...1), Beta (updatedAt=h1, id=...2),
	//                   Gamma (updatedAt=NULL, id=...3), Delta (updatedAt=NULL, id=...4)
	//   - seatCount=5:  Epsilon (updatedAt=h3, id=...5), Zeta (updatedAt=NULL, id=...6)
	rows := []struct {
		id        string
		name      string
		slug      string
		email     string
		seats     float64
		updatedAt *time.Time
	}{
		{"00000000-0000-4000-8000-000000000001", "Alpha", "alpha", "alpha@example.com", 10, ptrTime(ts(2))},
		{"00000000-0000-4000-8000-000000000002", "Beta", "beta", "beta@example.com", 10, ptrTime(ts(1))},
		{"00000000-0000-4000-8000-000000000003", "Gamma", "gamma", "gamma@example.com", 10, nil},
		{"00000000-0000-4000-8000-000000000004", "Delta", "delta", "delta@example.com", 10, nil},
		{"00000000-0000-4000-8000-000000000005", "Epsilon", "epsilon", "epsilon@example.com", 5, ptrTime(ts(3))},
		{"00000000-0000-4000-8000-000000000006", "Zeta", "zeta", "zeta@example.com", 5, nil},
	}
	for _, r := range rows {
		_, err := rawDB.ExecContext(ctx,
			"INSERT INTO tenant (id, name, slug, email, status, is_active, seat_count, metadata, created_at, updated_at) VALUES (?, ?, ?, ?, 'active', 1, ?, '{}', ?, ?)",
			r.id, r.name, r.slug, r.email, r.seats, base.Format(time.RFC3339Nano), formatNullableTime(r.updatedAt),
		)
		if err != nil {
			t.Fatalf("insert %s: %v", r.name, err)
		}
	}

	walk := func(opts TenantPageOptions) string {
		t.Helper()
		var pages []string
		var after *TenantPageKey
		for len(pages) < 12 {
			req := opts
			req.Fields = TenantFields{Name: true}
			req.After = after
			page, err := db.Tenant.FindPage(ctx, nil, &req)
			if err != nil {
				t.Fatalf("FindPage after %+v: %v", after, err)
			}
			names := make([]string, len(page.Rows))
			for i, row := range page.Rows {
				names[i] = string(row.Name)
			}
			pages = append(pages, "["+strings.Join(names, " ")+"]")
			if page.Next == nil {
				return strings.Join(pages, " ")
			}
			raw, err := json.Marshal(page.Next)
			if err != nil {
				t.Fatalf("marshal next: %v", err)
			}
			after = &TenantPageKey{}
			if err := json.Unmarshal(raw, after); err != nil {
				t.Fatalf("unmarshal next: %v", err)
			}
		}
		t.Fatalf("exceeded page cap: %v", pages)
		return ""
	}

	// -seatCount,updatedAt (DESC then ASC NULLS LAST, final tie-break by id ASC):
	// seatCount=10: Beta (h1), Alpha (h2), Gamma (NULL, id 3), Delta (NULL, id 4)
	// seatCount=5:  Epsilon (h3), Zeta (NULL, id 6)
	parsed, err := ParseTenantSort("-seatCount,updatedAt")
	if err != nil {
		t.Fatalf("ParseTenantSort: %v", err)
	}
	wantOne := "[Beta] [Alpha] [Gamma] [Delta] [Epsilon] [Zeta]"
	if got := walk(TenantPageOptions{Sort: parsed, Limit: 1}); got != wantOne {
		t.Errorf("ParseTenantSort(-seatCount,updatedAt) limit=1:\ngot  %s\nwant %s", got, wantOne)
	}
	wantTwo := "[Beta Alpha] [Gamma Delta] [Epsilon Zeta]"
	if got := walk(TenantPageOptions{
		Sorts: []TenantSort{{Field: "seatCount", Desc: true}, {Field: "updatedAt", Desc: false}},
		Limit: 2,
	}); got != wantTwo {
		t.Errorf("Sorts(-seatCount,updatedAt) limit=2:\ngot  %s\nwant %s", got, wantTwo)
	}

	// -seatCount,-updatedAt (DESC then DESC NULLS LAST, final tie-break by id DESC because last term is DESC):
	// seatCount=10: Alpha (h2), Beta (h1), Delta (NULL, id 4), Gamma (NULL, id 3)
	// seatCount=5:  Epsilon (h3), Zeta (NULL, id 6)
	wantDesc := "[Alpha] [Beta] [Delta] [Gamma] [Epsilon] [Zeta]"
	if got := walk(TenantPageOptions{
		Sorts: []TenantSort{{Field: "seatCount", Desc: true}, {Field: "updatedAt", Desc: true}},
		Limit: 1,
	}); got != wantDesc {
		t.Errorf("Sorts(-seatCount,-updatedAt) limit=1:\ngot  %s\nwant %s", got, wantDesc)
	}

	// Missing cursor row returns ErrPageKey.
	if _, err := db.Tenant.FindPage(ctx, nil, &TenantPageOptions{
		Fields: TenantFields{Name: true},
		Sorts:  []TenantSort{{Field: "seatCount", Desc: true}, {Field: "updatedAt", Desc: false}},
		After:  &TenantPageKey{Id: types.NewUUID()},
		Limit:  2,
	}); !errors.Is(err, ErrPageKey) {
		t.Errorf("missing cursor err = %v, want ErrPageKey", err)
	}

	// Duplicate sort fields are refused before any SQL runs.
	if _, err := ParseTenantSort("seatCount,-seatCount"); err == nil {
		t.Error("ParseTenantSort(seatCount,-seatCount) succeeded, want error")
	}
	if _, err := db.Tenant.FindPage(ctx, nil, &TenantPageOptions{
		Fields: TenantFields{Name: true},
		Sorts:  []TenantSort{{Field: "seatCount"}, {Field: "seatCount", Desc: true}},
		Limit:  2,
	}); err == nil {
		t.Error("FindPage with duplicate Sorts succeeded, want error")
	}
}

func ptrTime(t time.Time) *time.Time { return &t }

func formatNullableTime(t *time.Time) any {
	if t == nil {
		return nil
	}
	return t.Format(time.RFC3339Nano)
}
`
