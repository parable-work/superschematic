package ormgen

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestTenantBatchesOnPostgres(t *testing.T) {
	if testing.Short() || os.Getenv("SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL") == "" {
		t.Skip("requires the generated ORM and Postgres")
	}
	ormDir := generateORMModuleOf(t, loadTenancyORMTestSchema(t), "tenant-orm-db")
	if err := os.WriteFile(filepath.Join(ormDir, "tenant_batch_test.go"), []byte(tenantBatchORMTest), 0o644); err != nil {
		t.Fatal(err)
	}
	if out := runORMModule(t, ormDir); !strings.Contains(out, "--- PASS: TestTenantBatches") {
		t.Fatalf("generated tenancy test did not pass:\n%s", out)
	}
}

// Force reuse of one connection, including after a failed read. A superuser
// can bypass RLS, so also check the settings directly in and after a batch.
var tenantBatchORMTest = `package orm

import (
	"context"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	types "example.com/schemas/types/go/tenant-orm-db"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/parable-work/superschematic/runtime/http/go/tenancy"
)

type tenantTrace struct{ batches, batched, standalone int }

func (s *tenantTrace) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	s.standalone++
	return ctx
}
func (*tenantTrace) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}
func (s *tenantTrace) TraceBatchStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceBatchStartData) context.Context {
	s.batches++
	s.batched += data.Batch.Len()
	return ctx
}
func (*tenantTrace) TraceBatchEnd(context.Context, *pgx.Conn, pgx.TraceBatchEndData)     {}
func (*tenantTrace) TraceBatchQuery(context.Context, *pgx.Conn, pgx.TraceBatchQueryData) {}

func TestTenantBatches(t *testing.T) {` + strings.NewReplacer(
	"PREFIX", "ormgen_tenant_batch",
	"ctx := context.Background()", "ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second); defer cancel()",
	"pool, err := pgxpool.NewWithConfig", "trace := &tenantTrace{}; cfg.MaxConns = 1; cfg.ConnConfig.Tracer = trace; pool, err := pgxpool.NewWithConfig",
).Replace(pageTestSetup) + `
	create := func(name string) (tenancy.Context, *types.Document) {
		t.Helper()
		host := name + ".example.test"
		ws, err := db.Workspace.CreateOne(ctx, &types.Workspace{Name: name, Host: host})
		if err != nil {
			t.Fatal(err)
		}
		tc := tenancy.NewForTest(ws.Id.ToUUID().String(), host)
		doc, err := db.Document.CreateOne(WithTenant(ctx, tc), &types.Document{Title: name, Slug: name})
		if err != nil {
			t.Fatal(err)
		}
		return tc, doc
	}
	a, docA := create("a")
	b, docB := create("b")
	alpha, beta := WithTenant(ctx, a), WithTenant(ctx, b)
	bypass := tenancy.WithSystemBypass(ctx)
	if _, err := db.Document.GetOne(ctx, docA.Id, nil); !errors.Is(err, ErrNoTenantInContext) {
		t.Fatalf("missing tenant: %v", err)
	}

	*trace = tenantTrace{}
	if got, err := db.Document.GetOne(alpha, docA.Id, nil); err != nil || got.Title != "a" {
		t.Fatalf("get: %+v, %v", got, err)
	}
	if _, err := db.Document.GetOne(beta, docA.Id, nil); !errors.Is(err, ErrNotFound) {
		t.Fatalf("other tenant: %v", err)
	}
	if got, err := db.InTenant(b).GetDocumentRepository().FindOne(ctx, nil, nil); err != nil || got.Id != docB.Id {
		t.Fatalf("bound tenant: %+v, %v", got, err)
	}
	if rows, err := db.Document.GetManyByIDs(alpha, []types.IdentityUUID{docA.Id, docB.Id}); err != nil || len(rows) != 1 || rows[docA.Id] == nil {
		t.Fatalf("by IDs: %+v, %v", rows, err)
	}
	fields := DocumentFields{Id: true}
	if rows, _, err := db.Document.FindMany(bypass, nil, &DocumentFindOptions{Fields: fields, SkipCount: true}); err != nil || len(rows) != 2 {
		t.Fatalf("system read: %+v, %v", rows, err)
	}
	if page, err := db.Document.FindPage(beta, nil, &DocumentPageOptions{Fields: fields}); err != nil || len(page.Rows) != 1 || page.Rows[0].Id != docB.Id {
		t.Fatalf("page: %+v, %v", page, err)
	}
	if *trace != (tenantTrace{batches: 6, batched: 12}) {
		t.Fatalf("six reads should each batch setting + query: %+v", trace)
	}

	const settings = "SELECT coalesce(current_setting('app.tenant_id', true), ''), coalesce(current_setting('app.tenant_bypass', true), '')"
	clean := func() {
		t.Helper()
		var id, system string
		if err := pool.QueryRow(ctx, settings).Scan(&id, &system); err != nil || id != "" || system != "" {
			t.Fatalf("connection retained tenant=%q bypass=%q, err=%v", id, system, err)
		}
	}
	clean()
	for _, c := range []struct {
		ctx        context.Context
		id, system string
	}{{alpha, a.TenantID(), ""}, {bypass, "", "on"}, {beta, b.TenantID(), ""}} {
		rows, err := db.queryTenant(c.ctx, settings)
		if err != nil {
			t.Fatal(err)
		}
		var id, system string
		ok := rows.Next() && rows.Scan(&id, &system) == nil
		rows.Close()
		if !ok || rows.Err() != nil || id != c.id || system != c.system {
			t.Fatalf("in batch tenant=%q bypass=%q, err=%v", id, system, rows.Err())
		}
		clean()
		rows, err = db.queryTenant(c.ctx, "SELECT 1 / n FROM generate_series(0,1) n")
		if err == nil {
			rows.Close()
			err = rows.Err()
		}
		if err == nil {
			t.Fatal("expected division by zero")
		}
		clean()
	}
}
`
