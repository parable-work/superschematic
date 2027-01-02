package notify

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/parable-work/superschematic/runtime/http/go/tenancy"
	"github.com/parable-work/superschematic/runtime/schema/go/notifications"
	"github.com/parable-work/superschematic/runtime/schema/go/orchestration"
	"github.com/parable-work/superschematic/runtime/schema/go/rowrefs"
)

type postgresStoreHost struct {
	notifications.Host
	conn *pgx.Conn
}

func (h postgresStoreHost) Query(ctx context.Context, sql string, args ...any) ([]notifications.Row, error) {
	rows, err := h.conn.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (notifications.Row, error) {
		return pgx.RowToMap(r)
	})
}

func (h postgresStoreHost) Exec(ctx context.Context, sql string, args ...any) (int64, error) {
	tag, err := h.conn.Exec(ctx, sql, args...)
	return tag.RowsAffected(), err
}

func TestTenantStoreParity(t *testing.T) {
	t.Run("sqlite", func(t *testing.T) {
		h := newSQLiteWakeHost(t)
		if _, err := h.db.Exec(`CREATE TEMP TABLE scoped_notice(
			id TEXT, tenant_id TEXT NOT NULL, state TEXT, payload TEXT, sent TEXT,
			quiet TEXT DEFAULT '01:00:00.1234', wall TEXT DEFAULT '2026-03-04T01:02:03.123',
			PRIMARY KEY (tenant_id, id))`); err != nil {
			t.Fatal(err)
		}
		testTenantStore(t, h)
	})
	t.Run("postgres", func(t *testing.T) {
		dsn := os.Getenv("SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL")
		if dsn == "" || testing.Short() {
			t.Skip("set SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL to test the store on Postgres")
		}
		ctx := context.Background()
		conn, err := pgx.Connect(ctx, dsn)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = conn.Close(ctx) }()
		if _, err := conn.Exec(ctx, `CREATE TEMP TABLE scoped_notice(
			id UUID, tenant_id UUID NOT NULL, state TEXT, payload JSONB, sent TIMESTAMPTZ,
			quiet TIME DEFAULT '01:00:00.1234', wall TIMESTAMP DEFAULT '2026-03-04T01:02:03.123',
			PRIMARY KEY (tenant_id, id))`); err != nil {
			t.Fatal(err)
		}
		testTenantStore(t, postgresStoreHost{conn: conn})
	})
}

func testTenantStore(t *testing.T, h notifications.Host) {
	t.Helper()
	n := &Notifier{}
	tbl := TableOf(notifications.Part{
		Type: "Notice", Table: "scoped_notice", Tenant: `"tenant_id"`,
		Columns: map[string]notifications.Column{
			"id": {Name: `"id"`, UUID: true}, "state": {Name: `"state"`},
			"quiet": {Name: `"quiet"`}, "wall": {Name: `"wall"`},
			"payload": {Name: `"payload"`, SQLite: notifications.SQLiteJSON},
			"sent":    {Name: `"sent"`, SQLite: notifications.SQLiteTime},
		},
	})
	id := rowrefs.UUIDFromDB("10000000-0000-4000-8000-000000000001")
	inTenant := func(id string) context.Context {
		tc, err := tenancy.RestoreForWorker(id)
		if err != nil {
			t.Fatal(err)
		}
		return tenancy.WithContext(context.Background(), tc)
	}
	home := inTenant("10000000-0000-4000-8000-000000000002")
	away := inTenant("10000000-0000-4000-8000-000000000003")
	for _, ctx := range []context.Context{home, away} {
		r, err := n.insert(ctx, h, tbl, map[string]any{"id": id, "payload": map[string]any{"key": "value"}})
		if err != nil || r.Str("id") != id || r.Object("payload")["key"] != "value" {
			t.Fatalf("insert returned %v: %v", r, err)
		}
		if r.Str("quiet") != "01:00:00.1234" || r.Wall("wall") != "2026-03-04T01:02:03.123" {
			t.Fatalf("time of day and wall timestamp: %v", r)
		}
	}
	// Same row key in two tenants. Reusing w must not retain a previous scope.
	w := tbl.Where().In("id", id).Ne("state", "skipped").Null("sent")
	when := time.Date(2026, 3, 4, 1, 2, 3, 123000000, time.UTC)
	claim := func() []orchestration.Row {
		rows, err := orchestration.UpdateReturning(tenancy.WithSystemBypass(home), h, w, map[string]any{"sent": when})
		if err != nil {
			t.Fatal(err)
		}
		return rows
	}
	if got := claim(); len(got) != 1 || got[0].Str("id") != id || got[0].Time("sent") == nil || !when.Equal(*got[0].Time("sent")) {
		t.Fatalf("conditional update returned %v", got)
	}
	if got := claim(); len(got) != 0 {
		t.Fatalf("repeat update returned %v", got)
	}
	if err := n.update(home, h, tbl, id, map[string]any{"state": "skipped"}); err != nil {
		t.Fatal(err)
	}
	if r, err := n.findOne(away, h, w, ""); err != nil || r == nil || !r.IsNull("state") || !r.IsNull("sent") {
		t.Fatalf("other tenant: %v, %v", r, err)
	}
	if r, err := n.byID(home, h, tbl, id); err != nil || r.Str("state") != "skipped" {
		t.Fatalf("home tenant: %v, %v", r, err)
	}
	if rows, err := n.find(tenancy.WithSystemBypass(context.Background()), h, tbl.Where(), "", 0); err != nil || len(rows) != 2 {
		t.Fatalf("system: %v, %v", rows, err)
	}
}

func TestNotifierWallTimeKeepsLocalClock(t *testing.T) {
	r := row{"when": time.Date(2026, 3, 4, 1, 2, 3, 123000000, time.FixedZone("local", -5*3600))}
	if got := r.Wall("when"); got != "2026-03-04T01:02:03.123" {
		t.Errorf("wall time: %s", got)
	}
}
