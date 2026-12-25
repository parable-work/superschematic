package generator

import "testing"

// TestPlGoAudienceWorkerInTenants holds a parent that is no longer shared
// to its queued rows in a database with tenants (#1360, #734): the worker
// resolves them, though its message names no tenant and row-level security
// holds its role. Before, it resolved none, and they stayed open.
func TestPlGoAudienceWorkerInTenants(t *testing.T) {
	plGoORMTest(t, "fixture-pl-go-audience-tenant-db", "TestAudienceWorker", plGoAudienceWorkerTest)
}

const plGoAudienceWorkerTest = `package orm

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/parable-work/superschematic/runtime/http/go/tenancy"
	"github.com/parable-work/superschematic/runtime/schema/go/access"
)

func TestAudienceWorker(t *testing.T) {
	db, exec := openMentions(t)
	if os.Getenv("PLGO_DIALECT") != "sqlite" {
		// The server connects as a role the row policies hold.
		role := fmt.Sprintf("plgo_worker_%d", time.Now().UnixNano())
		exec("CREATE ROLE " + role + " LOGIN PASSWORD 'worker'")
		t.Cleanup(func() { exec("DROP OWNED BY " + role + "; DROP ROLE " + role) })
		exec("GRANT USAGE ON SCHEMA " + openedSchema + " TO " + role)
		exec("GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA " + openedSchema + " TO " + role)
		exec("GRANT USAGE ON ALL SEQUENCES IN SCHEMA " + openedSchema + " TO " + role)
		cfg, err := pgxpool.ParseConfig(os.Getenv("SUPERSCHEMATIC_RULES_TEST_DATABASE_URL"))
		if err != nil {
			t.Fatal(err)
		}
		cfg.ConnConfig.User, cfg.ConnConfig.Password = role, "worker"
		cfg.ConnConfig.RuntimeParams["search_path"] = openedSchema + ",public"
		pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
		if err != nil {
			t.Fatal(err)
		}
		held, err := ConnectWithPool(pool)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(held.Close)
		db = held
	}
	const tenant, owner, folder = "10000000-0000-4000-8000-000000000001", "20000000-0000-4000-8000-000000000001", "40000000-0000-4000-8000-000000000001"
	exec("INSERT INTO workspace (id, host) VALUES ('" + tenant + "', 'home.test')")
	exec(fmt.Sprintf("INSERT INTO folder (tenant_id, id, name, owner, audience) VALUES ('%s', '%s', 'f', '%s', 'everyone')", tenant, folder, owner))
	exec(fmt.Sprintf("INSERT INTO page (tenant_id, id, folder_id, title, owner, audience) VALUES ('%s', '50000000-0000-4000-8000-000000000001', '%s', 'p', '%s', 'inherit')", tenant, folder, owner))
	tc, err := tenancy.RestoreForWorker(tenant)
	if err != nil {
		t.Fatal(err)
	}
	reads := func(want int, when string) {
		t.Helper()
		ctx := WithPrincipal(tenancy.WithContext(context.Background(), tc), access.Principal{Subject: "20000000-0000-4000-8000-000000000002", Kind: access.KindUser})
		if _, n, err := db.GetPageRepository().FindMany(ctx, nil, &PageFindOptions{Fields: PageFields{Id: true}}); err != nil || n != want {
			t.Errorf("%s a stranger reads %d pages, want %d: %v", when, n, want, err)
		}
	}
	reads(1, "in everyone's folder")
	exec("UPDATE folder SET audience = 'private' WHERE id = '" + folder + "'")
	resolver := db.(interface {
		ResolveAudience(ctx context.Context, childTable, parentKey string) (int64, error)
	})
	if n, err := resolver.ResolveAudience(context.Background(), "Page", folder); err != nil || n != 1 {
		t.Errorf("the worker resolves %d pages, want 1: %v", n, err)
	}
	reads(0, "in the private folder, once the worker ran,")
}
`
