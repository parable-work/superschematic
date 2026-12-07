package apigen_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/apigen/sessionauth"
	ir "github.com/parable-work/superschematic/ir"
)

// markListTenantsDelta makes listTenants a delta subscription (#927) whose
// cursor is the row's userCount.
func markListTenantsDelta(schema *ir.Schema) {
	minInterval := 0
	for _, set := range schema.OperationSets {
		for _, op := range set.Operations {
			if op.Name == "listTenants" {
				op.Subscribable = &ir.SubscribableConfig{
					Watches:       []string{"Tenant"},
					Mode:          ir.SubscribableModeDelta,
					CursorField:   "userCount",
					MinIntervalMs: &minInterval,
					ResolvedWatches: []ir.SubscriptionWatch{
						{Table: "Tenant", SQLTable: "tenant"},
					},
				}
			}
		}
	}
}

// TestSubscribableGoDeltaAndMultiplexLive runs a generated Go server's delta
// route and its multiplexed socket: the backfill's items and eose, a change's
// item and gone, a resume by ?cursor=, the frames' shape (subId the
// operation's name, no type member), and the socket answering at its
// configured path through the route's middleware.
func TestSubscribableGoDeltaAndMultiplexLive(t *testing.T) {
	apiDir := buildFixtureAPIWithSubscriptions(t, sessionauth.Provider{},
		&apigen.SubscriptionsConfig{SSE: true, MultiplexWebSocket: "/api/subscriptions"},
		markGetTenantSubscribable, markListTenantsDelta)

	if err := os.WriteFile(filepath.Join(apiDir, "subscribable_delta_live_test.go"), []byte(deltaLiveTestSrc), 0o600); err != nil {
		t.Fatalf("write live test: %v", err)
	}
	cmd := exec.Command("go", "test", "-race", "-count=1", "-v", "-run", "TestGeneratedDeltaRouteAndMultiplexSocket", "./...")
	cmd.Dir = apiDir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("generated Go delta route test failed: %v\n%s", err, out)
	}
}

const deltaLiveTestSrc = `package fixtureapi

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	orm "example.com/schemas/orm/fixture-db"
	types "example.com/schemas/types/go/fixture-api"
	"github.com/go-chi/chi/v5"
	runtimemiddleware "github.com/parable-work/superschematic/runtime/http/go/middleware"
	"github.com/parable-work/superschematic/runtime/http/go/session"
	"github.com/parable-work/superschematic/runtime/http/go/subscribe"
	"go.uber.org/zap"
)

type deltaStubDB struct{ orm.DatabaseInterface }

type deltaStubDecryptor struct{ runtimemiddleware.PayloadDecryptor }

type deltaStubSession struct{}

func (deltaStubSession) CurrentTenant(context.Context) (*types.TenantView, error) {
	return nil, nil
}

// deltaTenants serves listTenants from rows the test changes.
type deltaTenants struct {
	mu   sync.Mutex
	rows map[string]float64
}

func (s *deltaTenants) set(rows map[string]float64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rows = rows
}

func (s *deltaTenants) CustomHandler(context.Context) (*types.TenantView, error) { return nil, nil }
func (s *deltaTenants) ListTenants(context.Context, []types.IdentityUUID, []types.TenantListStatus) ([]types.TenantView, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ids := make([]string, 0, len(s.rows))
	for id := range s.rows {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	out := make([]types.TenantView, 0, len(ids))
	for _, id := range ids {
		uid, err := types.ParseIdentityUUID(id)
		if err != nil {
			return nil, err
		}
		out = append(out, types.TenantView{Id: uid, Name: types.IdentityName("T " + id[:1]), UserCount: s.rows[id]})
	}
	return out, nil
}
func (s *deltaTenants) CreateTenant(context.Context, *types.CreateTenantInput) (*types.TenantView, error) {
	return nil, nil
}
func (s *deltaTenants) UpdateSecret(context.Context, types.IdentityUUID, string) (*types.TenantView, error) {
	return nil, nil
}
func (s *deltaTenants) GetTenant(_ context.Context, id types.IdentityUUID, _ bool) (*types.TenantView, error) {
	return &types.TenantView{Id: id, Name: "T", UserCount: 1}, nil
}

type deltaFrame struct {
	id    string
	event string
	data  map[string]any
}

func readDeltaFrame(t *testing.T, r *bufio.Reader) deltaFrame {
	t.Helper()
	var f deltaFrame
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			t.Fatalf("read SSE frame: %v", err)
		}
		line = strings.TrimRight(line, "\r\n")
		switch {
		case line == "":
			if f.event != "" {
				return f
			}
		case strings.HasPrefix(line, "id: "):
			f.id = strings.TrimPrefix(line, "id: ")
		case strings.HasPrefix(line, "event: "):
			f.event = strings.TrimPrefix(line, "event: ")
		case strings.HasPrefix(line, "data: "):
			if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &f.data); err != nil {
				t.Fatalf("frame data %q: %v", line, err)
			}
		}
	}
}

func wantFrame(t *testing.T, f deltaFrame, event, rowID string) {
	t.Helper()
	if f.event != event {
		t.Fatalf("frame = %+v, want event %s", f, event)
	}
	if _, has := f.data["type"]; has {
		t.Fatalf("frame %+v carries a type member; the event line names it", f)
	}
	if f.data["subId"] != "listTenants" {
		t.Fatalf("frame %+v: subId = %v, want listTenants", f, f.data["subId"])
	}
	switch event {
	case "item":
		row, _ := f.data["data"].(map[string]any)
		if row["id"] != rowID {
			t.Fatalf("item %+v: row id = %v, want %s", f, row["id"], rowID)
		}
	case "gone":
		if f.data["id"] != rowID {
			t.Fatalf("gone %+v: id = %v, want %s", f, f.data["id"], rowID)
		}
		if len(f.data) != 3 {
			t.Fatalf("gone %+v carries more than subId, cursor and id", f)
		}
	}
	if event != "closed" && event != "reset" && f.id != f.data["cursor"] {
		t.Fatalf("frame %+v: id %q is not its cursor", f, f.id)
	}
}

// wireID is a UUID as the API writes it.
func wireID(t *testing.T, id string) string {
	t.Helper()
	uid, err := types.ParseIdentityUUID(id)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(uid)
	if err != nil {
		t.Fatal(err)
	}
	var out string
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestGeneratedDeltaRouteAndMultiplexSocket(t *testing.T) {
	const a = "aaaaaaaa-1111-4111-8111-111111111111"
	const b = "bbbbbbbb-1111-4111-8111-111111111111"
	aw, bw := wireID(t, a), wireID(t, b)
	impl := &deltaTenants{rows: map[string]float64{a: 3, b: 5}}
	hub := subscribe.NewHub()
	defer hub.Close()

	router := chi.NewRouter()
	err := RegisterRoutes(router, Config{
		DB:     &deltaStubDB{},
		Logger: zap.NewNop(),
		AuthMiddleware: func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				ctx := session.ContextWithPrincipalID(r.Context(), "user-1")
				ctx = session.ContextWithRoles(ctx, []session.Role{
					{Name: "reader", Permissions: []string{"tenants.read"}},
				})
				next.ServeHTTP(w, r.WithContext(ctx))
			})
		},
		PayloadDecryptor: deltaStubDecryptor{},
		Subscriptions:    hub,
		Implementations: Implementations{
			Session: deltaStubSession{},
			Tenant:  impl,
		},
	})
	if err != nil {
		t.Fatalf("RegisterRoutes: %v", err)
	}
	srv := httptest.NewServer(router)
	defer srv.Close()

	open := func(ctx context.Context, query string) *bufio.Reader {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/api/tenants?ids="+a+query, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Accept", "text/event-stream")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("SSE open: %v", err)
		}
		t.Cleanup(func() { _ = resp.Body.Close() })
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("SSE status = %d", resp.StatusCode)
		}
		return bufio.NewReader(resp.Body)
	}

	// 1. Backfill: an item per row in cursor order, then eose at the last cursor.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	stream := open(ctx, "")
	first := readDeltaFrame(t, stream)
	wantFrame(t, first, "item", aw)
	if first.id != "00000000000000000003|"+aw {
		t.Fatalf("first cursor = %q", first.id)
	}
	wantFrame(t, readDeltaFrame(t, stream), "item", bw)
	eose := readDeltaFrame(t, stream)
	wantFrame(t, eose, "eose", "")
	if eose.id != "00000000000000000005|"+bw {
		t.Fatalf("eose cursor = %q", eose.id)
	}

	// 2. A change: the changed row's item, then gone for the row that left.
	impl.set(map[string]float64{b: 7})
	hub.Notify(subscribe.Notice{Table: "tenant", Key: b})
	wantFrame(t, readDeltaFrame(t, stream), "item", bw)
	wantFrame(t, readDeltaFrame(t, stream), "gone", aw)

	// 3. A resume by ?cursor= sends only the rows after it.
	resumed := open(ctx, "&cursor="+eose.id)
	wantFrame(t, readDeltaFrame(t, resumed), "item", bw)
	wantFrame(t, readDeltaFrame(t, resumed), "eose", "")

	// 4. The multiplexed socket answers at its configured path, through the
	// request log's writer, and runs listTenants through the router.
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + MultiplexWebSocketPath
	conn, err := subscribe.DialWebSocket(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("dial %s: %v", wsURL, err)
	}
	defer conn.Close()
	if err := conn.WriteText(` + "`" + `["SUB","s1","listTenants",{"ids":"` + "`" + ` + a + ` + "`" + `"}]` + "`" + `); err != nil {
		t.Fatalf("SUB: %v", err)
	}
	readWS := func() map[string]any {
		t.Helper()
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		text, err := conn.ReadText()
		if err != nil {
			t.Fatalf("read socket: %v", err)
		}
		var frame map[string]any
		if err := json.Unmarshal([]byte(text), &frame); err != nil {
			t.Fatalf("socket frame %q: %v", text, err)
		}
		return frame
	}
	item := readWS()
	if item["type"] != "item" || item["subId"] != "s1" {
		t.Fatalf("socket frame = %v, want s1's item", item)
	}
	if row, _ := item["data"].(map[string]any); row["id"] != bw {
		t.Fatalf("socket item = %v, want row %s", item, b)
	}
	if end := readWS(); end["type"] != "eose" {
		t.Fatalf("socket frame = %v, want eose", end)
	}
	impl.set(map[string]float64{b: 9})
	hub.Notify(subscribe.Notice{Table: "tenant", Key: b})
	if changed := readWS(); changed["type"] != "item" || changed["cursor"] != "00000000000000000009|"+bw {
		t.Fatalf("socket frame = %v, want the changed row's item", changed)
	}
}
`
