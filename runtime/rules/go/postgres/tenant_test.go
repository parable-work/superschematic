package postgres_test

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"

	rules "github.com/parable-work/superschematic/runtime/rules/go"
	"github.com/parable-work/superschematic/runtime/rules/go/internal/rulestest"
	"github.com/parable-work/superschematic/runtime/rules/go/postgres"
)

const tenantA = "00000000-0000-0000-0000-000000000001"

type lockRecorder struct {
	recordingTx
	key string
}

func (r *lockRecorder) Exec(_ context.Context, _ string, args ...any) (pgconn.CommandTag, error) {
	r.key = args[0].(string)
	return pgconn.CommandTag{}, nil
}

func TestTenantAdvisoryLock(t *testing.T) {
	tx := &lockRecorder{}
	active := true
	store := postgres.NewTenantStore(tx, map[string]bool{"invoice": true}, func(context.Context) (string, bool, bool, error) {
		return tenantA, active, !active, nil
	})
	if err := store.Lock(t.Context(), "allocator"); err != nil || tx.key != tenantA+":allocator" {
		t.Fatalf("tenant lock = %q, %v", tx.key, err)
	}
	active = false
	if err := store.Lock(t.Context(), "allocator"); err != nil || tx.key != "allocator" {
		t.Fatalf("system lock = %q, %v", tx.key, err)
	}
}

func TestTenantStorePostgresIsolation(t *testing.T) {
	const tenantB = "00000000-0000-0000-0000-000000000002"
	db := rulestest.Postgres(t)
	db.Exec(t, `CREATE TABLE invoice (tenant_id UUID NOT NULL, id TEXT NOT NULL, PRIMARY KEY (tenant_id, id))`)
	withStore(t, db, func(ctx context.Context, _ rules.Store, rec *recordingTx, _ *rulestest.Tx) {
		tenant := tenantA
		store := postgres.NewTenantStore(rec, map[string]bool{"invoice": true}, func(context.Context) (string, bool, bool, error) {
			return tenant, true, false, nil
		})
		change := []rules.Statement{
			{Text: `NOT EXISTS (SELECT 1 FROM "invoice" WHERE id = $1)`, Values: []any{"first"}, Check: true},
			{Text: `INSERT INTO "invoice" ("id") VALUES ($1) ON CONFLICT ("id") DO NOTHING`, Values: []any{"first"}, Expect: 1},
		}
		for _, tenant = range []string{tenantA, tenantB} {
			if ok, err := store.Apply(ctx, change); err != nil || !ok {
				t.Fatalf("Apply: %v, %v", ok, err)
			}
			rows, err := store.Query(ctx, `SELECT tenant_id::text FROM "invoice" FOR UPDATE`)
			if err != nil || len(rows) != 1 || rows[0][0] != tenant {
				t.Fatalf("locked invoice = %v, %v", rows, err)
			}
		}
	})
}
