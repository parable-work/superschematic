package mcp_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"

	"github.com/parable-work/superschematic/runtime/http/go/mcp"
	"github.com/parable-work/superschematic/runtime/http/go/sqlitefile"
	"github.com/parable-work/superschematic/runtime/http/go/tenancy"
	"github.com/parable-work/superschematic/runtime/schema/go/access"
	"github.com/parable-work/superschematic/runtime/schema/go/notifications"
)

// The durable event set, the bridge and the deliveries worker on event
// tables tenancy scopes (#1166): each table has the tenant column
// tenancy.defaultScoped gives it, and on Postgres the row-level security
// sqlgen writes, forced, read and written as a role that is no superuser,
// so a statement that names no tenant is refused as it is on a deployed
// database. Two tenants' occurrences, cursors, subscriptions and
// deliveries stay apart.

const (
	alphaTenant = "00000000-0000-4000-8000-0000000000a1"
	betaTenant  = "00000000-0000-4000-8000-0000000000b2"
)

// tenantEventTables are the event tables with their tenant columns.
var tenantEventTables = mcp.EventTables{
	Log:                "mcp_event_log",
	Subscriptions:      "mcp_event_subscription",
	SubscriptionType:   "McpEventSubscription",
	Deliveries:         "mcp_event_delivery_queue",
	LogTenant:          "tenant_id",
	SubscriptionTenant: "tenant_id",
	DeliveryTenant:     "tenant_id",
}

// tenantScopedDDL is ddl with a tenant column on each event table.
func tenantScopedDDL(ddl, column string) string {
	for _, table := range []string{"mcp_event_log", "mcp_event_subscription", "mcp_event_delivery_queue", "mcp_task", "mcp_task_work_queue"} {
		for _, head := range []string{"CREATE TABLE " + table + " (\n", `CREATE TABLE "` + table + `" (` + "\n"} {
			ddl = strings.Replace(ddl, head, head+"  "+column+",\n", 1)
		}
	}
	return ddl
}

// tenantDatabase is a database whose event tables tenancy scopes, and
// admin, a handle that reads every tenant's rows.
type tenantDatabase struct {
	sqlDatabase
	admin *sql.DB
}

func tenantSQLite(t *testing.T) tenantDatabase {
	t.Helper()
	path := filepath.Join(t.TempDir(), "mcp.sqlite")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	open := func(t *testing.T) *sql.DB {
		t.Helper()
		db, err := sqlitefile.OpenFile(path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })
		return db
	}
	admin := open(t)
	if _, err := admin.Exec(tenantScopedDDL(sqliteMCPDDL, `"tenant_id" TEXT NOT NULL`)); err != nil {
		t.Fatal(err)
	}
	return tenantDatabase{sqlDatabase: sqlDatabase{name: "sqlite", dialect: mcp.SQLite, open: open}, admin: admin}
}

// tenantPostgres is a schema of the Postgres the environment names whose
// event tables have forced row-level security, opened as a role that is
// no superuser.
func tenantPostgres(t *testing.T) (tenantDatabase, bool) {
	t.Helper()
	dsn := os.Getenv("SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL")
	if dsn == "" {
		return tenantDatabase{}, false
	}
	admin, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = admin.Close() })
	seq := schemaSeq.Add(1)
	schema := fmt.Sprintf("mcp_tenant_%d_%d", time.Now().UnixNano(), seq)
	role := schema + "_app"
	ddl := tenantScopedDDL(postgresMCPDDL, "tenant_id UUID NOT NULL")
	for _, table := range []string{"mcp_event_log", "mcp_event_subscription", "mcp_event_delivery_queue", "mcp_task", "mcp_task_work_queue"} {
		ddl += fmt.Sprintf(`
ALTER TABLE %[1]s ENABLE ROW LEVEL SECURITY;
ALTER TABLE %[1]s FORCE ROW LEVEL SECURITY;
CREATE POLICY "%[1]s_tenant_isolation" ON %[1]s
  USING (current_setting('app.tenant_bypass', true) = 'on' OR "tenant_id" = NULLIF(current_setting('app.tenant_id', true), '')::uuid);
`, table)
	}
	setup := []string{
		"CREATE SCHEMA " + schema,
		"SET search_path TO " + schema,
		ddl,
		"CREATE ROLE " + role + " NOSUPERUSER NOBYPASSRLS",
		"GRANT USAGE ON SCHEMA " + schema + " TO " + role,
		"GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA " + schema + " TO " + role,
	}
	conn, err := admin.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range setup {
		if _, err := conn.ExecContext(context.Background(), stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	_ = conn.Close()
	t.Cleanup(func() {
		_, _ = admin.Exec("DROP SCHEMA " + schema + " CASCADE")
		_, _ = admin.Exec("DROP OWNED BY " + role)
		_, _ = admin.Exec("DROP ROLE " + role)
	})
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.RuntimeParams["search_path"] = schema
	appCfg := cfg.Copy()
	appCfg.RuntimeParams["role"] = role
	open := func(t *testing.T) *sql.DB {
		t.Helper()
		db := stdlib.OpenDB(*appCfg.Copy())
		t.Cleanup(func() { _ = db.Close() })
		return db
	}
	adminDB := stdlib.OpenDB(*cfg.Copy())
	t.Cleanup(func() { _ = adminDB.Close() })
	return tenantDatabase{sqlDatabase: sqlDatabase{name: "postgres", dialect: mcp.Postgres, open: open, connConfig: appCfg}, admin: adminDB}, true
}

// eachTenantDatabase runs fn on SQLite, and on Postgres when the
// environment names one.
func eachTenantDatabase(t *testing.T, fn func(t *testing.T, d tenantDatabase)) {
	t.Run("sqlite", func(t *testing.T) { fn(t, tenantSQLite(t)) })
	t.Run("postgres", func(t *testing.T) {
		d, ok := tenantPostgres(t)
		if !ok {
			t.Skip("set SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL to run the tenant's event tables on Postgres")
		}
		fn(t, d)
	})
}

// inTenant is ctx in the tenant id, as the tenant middleware or a worker
// puts it there.
func inTenant(ctx context.Context, id string) context.Context {
	return tenancy.WithContext(ctx, tenancy.NewForTest(id, ""))
}

// tenantsOf are the tenants of table's rows, in order, as admin reads
// them.
func tenantsOf(t *testing.T, d tenantDatabase, table, order string) []string {
	t.Helper()
	rows, err := d.admin.Query("SELECT CAST(tenant_id AS TEXT) FROM " + table + " ORDER BY " + order)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var tenant string
		if err := rows.Scan(&tenant); err != nil {
			t.Fatal(err)
		}
		out = append(out, tenant)
	}
	return out
}

func tenantStore(t *testing.T, d tenantDatabase, opts mcp.SQLEventStoreOptions) *mcp.SQLEventStore {
	t.Helper()
	opts.Dialect, opts.Tables, opts.Definitions = d.dialect, tenantEventTables, bridgeDefs
	opts.SealSecret = func(row, secret string) (string, error) { return "sealed:" + row + ":" + secret, nil }
	opts.WebhookPolicy = &mcp.WebhookPolicy{AllowCIDRs: []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")}, AllowHTTP: true}
	store, err := mcp.NewSQLEventStore(d.open(t), opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	return store
}

// TestSQLEventStoreKeepsEachTenantsEvents: an occurrence is written in
// its publish's tenant and seq counts per tenant, so each tenant's
// cursor starts at 1; a poll and a stream read only the caller's
// tenant's occurrences; a subscription is the subscriber's tenant's, and
// is unsubscribed only there; and a call with no tenant is refused.
func TestSQLEventStoreKeepsEachTenantsEvents(t *testing.T) {
	eachTenantDatabase(t, func(t *testing.T, d tenantDatabase) {
		store := tenantStore(t, d, mcp.SQLEventStoreOptions{StreamPoll: 20 * time.Millisecond})
		alpha := inTenant(caller("ada", access.KindUser, "tasks.read"), alphaTenant)
		beta := inTenant(caller("ada", access.KindUser, "tasks.read"), betaTenant)
		publish := func(ctx context.Context, n string) string {
			t.Helper()
			o, err := store.Publish(ctx, mcp.PublishRequest{Name: "task.changed", Data: map[string]any{"n": n}})
			if err != nil {
				t.Fatal(err)
			}
			return o.Cursor
		}
		cursors := []string{publish(alpha, "a1"), publish(beta, "b1"), publish(alpha, "a2")}
		if want := []string{"1", "1", "2"}; !slices.Equal(cursors, want) {
			t.Errorf("cursors = %v, want %v: seq counts each tenant's occurrences", cursors, want)
		}
		if got, want := tenantsOf(t, d, "mcp_event_log", "tenant_id, seq"), []string{alphaTenant, alphaTenant, betaTenant}; !slices.Equal(got, want) {
			t.Errorf("the log's tenants = %v, want %v", got, want)
		}

		polled := func(ctx context.Context, from *string) ([]string, string) {
			t.Helper()
			poll, err := store.Poll(ctx, "ada", mcp.EventPollRequest{Name: "task.changed", Cursor: from})
			if err != nil {
				t.Fatal(err)
			}
			var out []string
			for _, o := range poll.Events {
				out = append(out, fmt.Sprint(o.Data.(map[string]any)["n"])+"@"+o.Cursor)
			}
			return out, poll.Cursor
		}
		zero := "0"
		if got, _ := polled(alpha, &zero); !slices.Equal(got, []string{"a1@1", "a2@2"}) {
			t.Errorf("alpha polled %v, want its own two", got)
		}
		if got, _ := polled(beta, &zero); !slices.Equal(got, []string{"b1@1"}) {
			t.Errorf("beta polled %v, want its own one", got)
		}
		if _, cursor := polled(alpha, nil); cursor != "2" {
			t.Errorf("alpha's cursor now = %s, want 2", cursor)
		}
		if _, cursor := polled(beta, nil); cursor != "1" {
			t.Errorf("beta's cursor now = %s, want 1", cursor)
		}

		streamCtx, stop := context.WithTimeout(beta, 2*time.Second)
		defer stop()
		var streamed []string
		_, err := store.Stream(streamCtx, "ada", mcp.EventStreamRequest{Name: "task.changed", Cursor: &zero}, func(o mcp.EventOccurrence) error {
			streamed = append(streamed, fmt.Sprint(o.Data.(map[string]any)["n"]))
			if len(streamed) == 1 {
				// Another tenant's occurrence wakes the stream, which
				// reads nothing of it.
				publish(alpha, "a3")
				publish(beta, "b2")
			}
			if len(streamed) == 2 {
				stop()
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(streamed, []string{"b1", "b2"}) {
			t.Errorf("beta streamed %v, want b1 and b2", streamed)
		}

		subscribe := func(ctx context.Context) string {
			t.Helper()
			res, err := store.Subscribe(ctx, "ada", mcp.EventSubscribeRequest{Name: "task.changed", CallbackURL: "http://127.0.0.1:9/hook", Secret: "0123456789abcdef0123"})
			if err != nil {
				t.Fatal(err)
			}
			return res.SubscriptionID
		}
		alphaSub, betaSub := subscribe(alpha), subscribe(beta)
		if got := tenantsOf(t, d, "mcp_event_subscription", "tenant_id"); !slices.Equal(got, []string{alphaTenant, betaTenant}) {
			t.Errorf("the subscriptions' tenants = %v, want one of each", got)
		}
		if res, err := store.Unsubscribe(alpha, "ada", betaSub); err != nil || res.Unsubscribed {
			t.Errorf("alpha unsubscribed beta's subscription: %+v, %v", res, err)
		}
		if res, err := store.Unsubscribe(alpha, "ada", alphaSub); err != nil || !res.Unsubscribed {
			t.Errorf("alpha's unsubscribe of its own = %+v, %v", res, err)
		}
		if got := tenantsOf(t, d, "mcp_event_subscription", "tenant_id"); !slices.Equal(got, []string{betaTenant}) {
			t.Errorf("the subscriptions' tenants = %v, want beta's alone", got)
		}

		none := caller("ada", access.KindUser, "tasks.read")
		if _, err := store.Publish(none, mcp.PublishRequest{Name: "task.changed", Data: map[string]any{"n": "x"}}); !errors.Is(err, mcp.ErrNoTenant) {
			t.Errorf("a publish with no tenant = %v, want ErrNoTenant", err)
		}
		if _, err := store.Poll(none, "ada", mcp.EventPollRequest{Name: "task.changed", Cursor: &zero}); !errors.Is(err, mcp.ErrNoTenant) {
			t.Errorf("a poll with no tenant = %v, want ErrNoTenant", err)
		}
		if _, err := store.Subscribe(none, "ada", mcp.EventSubscribeRequest{Name: "task.changed", CallbackURL: "http://127.0.0.1:9/hook", Secret: "0123456789abcdef0123"}); !errors.Is(err, mcp.ErrNoTenant) {
			t.Errorf("a subscribe with no tenant = %v, want ErrNoTenant", err)
		}
	})
}

// TestEventBridgeDeliversInTheEventsTenant: a database event routed in
// a tenant is logged in that tenant and fans out only to that tenant's
// subscriptions, though the same person subscribed in both; its delivery
// is the tenant's, and the deliveries worker, in the tenant it restored,
// POSTs it to that subscriber's URL alone; a route with no tenant is
// refused.
func TestEventBridgeDeliversInTheEventsTenant(t *testing.T) {
	eachTenantDatabase(t, func(t *testing.T, d tenantDatabase) {
		db := d.open(t)
		host := &bridgeHost{
			db: db, sqlite: d.dialect == mcp.SQLite,
			tasks:   map[string]map[string]any{"t1": {"id": "t1", "state": "open"}},
			readers: map[string][]string{"t1": {"ada"}},
			perms:   map[string][]string{"ada": {"tasks.read"}},
		}
		store := tenantStore(t, d, mcp.SQLEventStoreOptions{})
		alphaHook, betaHook := newReceiver(t, 204), newReceiver(t, 204)
		subscribe := func(ctx context.Context, url string) string {
			t.Helper()
			res, err := store.Subscribe(ctx, "ada", mcp.EventSubscribeRequest{Name: "task.changed", CallbackURL: url + "/hook", Secret: "0123456789abcdef0123"})
			if err != nil {
				t.Fatal(err)
			}
			return res.SubscriptionID
		}
		alpha := inTenant(caller("ada", access.KindUser, "tasks.read"), alphaTenant)
		beta := inTenant(caller("ada", access.KindUser, "tasks.read"), betaTenant)
		alphaSub := subscribe(alpha, alphaHook.server.URL)
		subscribe(beta, betaHook.server.URL)

		bridge, err := mcp.NewEventBridge(mcp.EventBridgeOptions{
			Tables:      tenantEventTables,
			Definitions: bridgeDefs,
			Sources:     []mcp.EventSource{{Name: "task.changed", Table: "Task", Kind: "changed"}},
			Access:      bridgeAccess,
			UserRoles:   true,
		})
		if err != nil {
			t.Fatal(err)
		}
		route := func(ctx context.Context, id string) error {
			return host.Transaction(ctx, func(h notifications.Host) error {
				return bridge.Bridge(ctx, h, mcp.BridgedEvent{ID: id, Table: "Task", Key: "t1", Kind: "changed"})
			})
		}
		// The notifier routes a tenant's event in the tenant it restored
		// from the message.
		if err := route(inTenant(context.Background(), alphaTenant), "e1"); err != nil {
			t.Fatal(err)
		}
		if err := route(context.Background(), "e2"); !errors.Is(err, mcp.ErrNoTenant) {
			t.Errorf("a route with no tenant = %v, want ErrNoTenant", err)
		}
		if got := tenantsOf(t, d, "mcp_event_log", "seq"); !slices.Equal(got, []string{alphaTenant}) {
			t.Errorf("the log's tenants = %v, want alpha's one occurrence", got)
		}
		rows, err := d.admin.Query("SELECT CAST(id AS TEXT), CAST(subscription_id AS TEXT), CAST(tenant_id AS TEXT) FROM mcp_event_delivery_queue")
		if err != nil {
			t.Fatal(err)
		}
		var delivery, to, tenant string
		n := 0
		for rows.Next() {
			n++
			if err := rows.Scan(&delivery, &to, &tenant); err != nil {
				t.Fatal(err)
			}
		}
		_ = rows.Close()
		if n != 1 || to != rowID(alphaSub) || tenant != alphaTenant {
			t.Fatalf("deliveries: %d, the last to %s in %s; want one to alpha's subscription %s in alpha", n, to, tenant, rowID(alphaSub))
		}

		deliveries, err := mcp.NewWebhookDeliveries(db, mcp.WebhookDeliveryOptions{
			Dialect:    d.dialect,
			Tables:     tenantEventTables,
			OpenSecret: func(_, sealed string) (string, error) { return sealed[strings.LastIndex(sealed, ":")+1:], nil },
			Policy:     mcp.WebhookPolicy{AllowCIDRs: []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")}, AllowHTTP: true},
		})
		if err != nil {
			t.Fatal(err)
		}
		// In beta, alpha's delivery is not there.
		if err := deliveries.Deliver(inTenant(context.Background(), betaTenant), delivery); err != nil {
			t.Fatal(err)
		}
		if err := deliveries.Deliver(context.Background(), delivery); !errors.Is(err, mcp.ErrNoTenant) {
			t.Errorf("a delivery with no tenant = %v, want ErrNoTenant", err)
		}
		if err := deliveries.Deliver(inTenant(context.Background(), alphaTenant), delivery); err != nil {
			t.Fatal(err)
		}
		if a, b := alphaHook.hits.Load(), betaHook.hits.Load(); a != 1 || b != 0 {
			t.Errorf("POSTs: alpha's URL %d, beta's %d; want one to alpha's alone", a, b)
		}
		var lastSeq int64
		if err := d.admin.QueryRow("SELECT last_seq FROM mcp_event_subscription WHERE CAST(tenant_id AS TEXT) = '" + alphaTenant + "'").Scan(&lastSeq); err != nil || lastSeq != 1 {
			t.Errorf("alpha's subscription's lastSeq = %d (%v), want 1", lastSeq, err)
		}
	})
}
