package apigen_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/apigen/sessionauth"
)

// TestSubscribableGoMultiplexCallerLive runs a generated Go server's
// multiplexed socket under its auth middleware (#696): a SUB without a
// caller is refused and the socket closes; a SUB with one runs as that
// caller, so a watch narrowed by the caller hears the caller's changes; a
// caller whose token was revoked, and a token that names another caller,
// end the socket at the next run.
func TestSubscribableGoMultiplexCallerLive(t *testing.T) {
	apiDir := buildFixtureAPIWithSubscriptions(t, sessionauth.Provider{},
		&apigen.SubscriptionsConfig{SSE: true, MultiplexWebSocket: "/api/subscriptions"},
		markGetTenantSubscribable, markListTenantsDelta)

	if err := os.WriteFile(filepath.Join(apiDir, "subscribable_multiplex_auth_live_test.go"), []byte(multiplexAuthLiveTestSrc), 0o600); err != nil {
		t.Fatalf("write live test: %v", err)
	}
	cmd := exec.Command("go", "test", "-race", "-count=1", "-v", "-run", "TestGeneratedMultiplexSocketCaller", "./...")
	cmd.Dir = apiDir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("generated Go multiplex caller test failed: %v\n%s", err, out)
	}
}

const multiplexAuthLiveTestSrc = `package fixtureapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	orm "example.com/schemas/orm/fixture-db"
	types "example.com/schemas/types/go/fixture-api"
	"github.com/go-chi/chi/v5"
	runtimemiddleware "github.com/parable-work/superschematic/runtime/http/go/middleware"
	"github.com/parable-work/superschematic/runtime/http/go/response"
	"github.com/parable-work/superschematic/runtime/http/go/session"
	"github.com/parable-work/superschematic/runtime/http/go/subscribe"
	"go.uber.org/zap"
)

type muxAuthStubDB struct{ orm.DatabaseInterface }

type muxAuthStubDecryptor struct{ runtimemiddleware.PayloadDecryptor }

type muxAuthStubSession struct{}

func (muxAuthStubSession) CurrentTenant(context.Context) (*types.TenantView, error) {
	return nil, nil
}

// muxAuthTenants serves listTenants a row whose user count the test changes.
type muxAuthTenants struct {
	mu    sync.Mutex
	count float64
}

func (s *muxAuthTenants) set(count float64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.count = count
}

const muxAuthRow = "aaaaaaaa-1111-4111-8111-111111111111"

func (s *muxAuthTenants) CustomHandler(context.Context) (*types.TenantView, error) { return nil, nil }
func (s *muxAuthTenants) ListTenants(context.Context, []types.IdentityUUID, []types.TenantListStatus) ([]types.TenantView, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	uid, err := types.ParseIdentityUUID(muxAuthRow)
	if err != nil {
		return nil, err
	}
	return []types.TenantView{{Id: uid, Name: "T", UserCount: s.count}}, nil
}
func (s *muxAuthTenants) CreateTenant(context.Context, *types.CreateTenantInput) (*types.TenantView, error) {
	return nil, nil
}
func (s *muxAuthTenants) UpdateSecret(context.Context, types.IdentityUUID, string) (*types.TenantView, error) {
	return nil, nil
}
func (s *muxAuthTenants) GetTenant(_ context.Context, id types.IdentityUUID, _ bool) (*types.TenantView, error) {
	return &types.TenantView{Id: id, Name: "T", UserCount: 1}, nil
}

// muxAuthTokens maps a Bearer token to its caller's subject.
type muxAuthTokens struct {
	mu       sync.Mutex
	subjects map[string]string
}

func (s *muxAuthTokens) set(token, subject string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if subject == "" {
		delete(s.subjects, token)
		return
	}
	s.subjects[token] = subject
}

func (s *muxAuthTokens) middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		s.mu.Lock()
		subject, ok := s.subjects[token]
		s.mu.Unlock()
		if !ok {
			response.Error(w, http.StatusUnauthorized, "Sign in", "unauthorized")
			return
		}
		ctx := session.ContextWithPrincipalID(r.Context(), subject)
		ctx = session.ContextWithRoles(ctx, []session.Role{
			{Name: "reader", Permissions: []string{"tenants.read"}},
		})
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

type muxSocket struct {
	t    *testing.T
	conn *subscribe.WSConn
}

func dialMux(t *testing.T, ctx context.Context, url, token string) *muxSocket {
	t.Helper()
	header := http.Header{}
	if token != "" {
		header.Set("Authorization", "Bearer "+token)
	}
	conn, err := subscribe.DialWebSocket(ctx, url, header)
	if err != nil {
		t.Fatalf("dial %s: %v", url, err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return &muxSocket{t: t, conn: conn}
}

func (s *muxSocket) send(frame string) {
	s.t.Helper()
	if err := s.conn.WriteText(frame); err != nil {
		s.t.Fatalf("send %s: %v", frame, err)
	}
}

// read returns the next frame, or nil when the socket closed.
func (s *muxSocket) read() map[string]any {
	s.t.Helper()
	_ = s.conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	text, err := s.conn.ReadText()
	if err != nil {
		if strings.Contains(err.Error(), "timeout") {
			s.t.Fatalf("read socket: %v", err)
		}
		return nil
	}
	var frame map[string]any
	if err := json.Unmarshal([]byte(text), &frame); err != nil {
		s.t.Fatalf("socket frame %q: %v", text, err)
	}
	return frame
}

func (s *muxSocket) want(typ, subID string) map[string]any {
	s.t.Helper()
	f := s.read()
	if f == nil || f["type"] != typ || f["subId"] != subID {
		s.t.Fatalf("socket frame = %v, want %s of %s", f, typ, subID)
	}
	return f
}

// quiet reads no frame for a while.
func (s *muxSocket) quiet() {
	s.t.Helper()
	_ = s.conn.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
	text, err := s.conn.ReadText()
	if err == nil {
		s.t.Fatalf("socket sent %s, want nothing", text)
	}
	if !strings.Contains(err.Error(), "timeout") {
		s.t.Fatalf("read socket: %v", err)
	}
}

// wantClosedSocket reads the refusal of subID, then the end of the socket.
func (s *muxSocket) wantClosedSocket(subID, message string) {
	s.t.Helper()
	f := s.want("closed", subID)
	if f["code"] != "unauthorized" || f["status"] != float64(http.StatusUnauthorized) {
		s.t.Fatalf("closed frame = %v, want unauthorized 401", f)
	}
	if message != "" && f["message"] != message {
		s.t.Fatalf("closed frame = %v, want message %q", f, message)
	}
	if next := s.read(); next != nil {
		s.t.Fatalf("socket stays open after its caller was refused: %v", next)
	}
}

func TestGeneratedMultiplexSocketCaller(t *testing.T) {
	// listTenants hears a change of a tenant row only when the row's
	// owner_id is its caller: a watch narrowed by the caller, as a row
	// rule narrows one.
	for i := range subscribableTenantListTenantsHandlerConfig.Watches {
		subscribableTenantListTenantsHandlerConfig.Watches[i].By = []subscribe.WatchFilter{{Column: "owner_id"}}
	}
	impl := &muxAuthTenants{count: 3}
	tokens := &muxAuthTokens{subjects: map[string]string{"t1": "user-1", "t2": "user-2"}}
	hub := subscribe.NewHub()
	defer hub.Close()

	router := chi.NewRouter()
	err := RegisterRoutes(router, Config{
		DB:               &muxAuthStubDB{},
		Logger:           zap.NewNop(),
		AuthMiddleware:   tokens.middleware,
		PayloadDecryptor: muxAuthStubDecryptor{},
		Subscriptions:    hub,
		Implementations: Implementations{
			Session: muxAuthStubSession{},
			Tenant:  impl,
		},
	})
	if err != nil {
		t.Fatalf("RegisterRoutes: %v", err)
	}
	srv := httptest.NewServer(router)
	defer srv.Close()
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + MultiplexWebSocketPath
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	ownedBy := func(subject string) subscribe.Notice {
		return subscribe.Notice{Table: "tenant", Key: muxAuthRow, By: map[string]*string{"owner_id": &subject}}
	}
	const sub = ` + "`" + `["SUB","s1","listTenants",{"ids":"` + "`" + ` + muxAuthRow + ` + "`" + `"}]` + "`" + `

	// 1. A SUB without a caller is refused, and the socket closes.
	anon := dialMux(t, ctx, wsURL, "")
	anon.send(sub)
	anon.wantClosedSocket("s1", "")

	// 2. A SUB with a caller runs as that caller: its backfill, then the
	// change of a row the caller owns, which a watch narrowed by the
	// caller hears. Another caller's change is not heard.
	one := dialMux(t, ctx, wsURL, "t1")
	one.send(sub)
	one.want("item", "s1")
	one.want("eose", "s1")
	impl.set(4)
	hub.Notify(ownedBy("user-2"))
	one.quiet()
	hub.Notify(ownedBy("user-1"))
	if item := one.want("item", "s1"); !strings.HasPrefix(item["cursor"].(string), "00000000000000000004|") {
		t.Fatalf("changed item = %v", item)
	}

	// 3. The caller's token is revoked: the next run refuses it, and the
	// socket closes.
	tokens.set("t1", "")
	impl.set(5)
	hub.Notify(ownedBy("user-1"))
	one.wantClosedSocket("s1", "")

	// 4. The socket's token comes to name another caller: the next run
	// ends the socket, whose subscriptions were the first caller's.
	two := dialMux(t, ctx, wsURL, "t2")
	two.send(sub)
	two.want("item", "s1")
	two.want("eose", "s1")
	tokens.set("t2", "user-3")
	impl.set(6)
	hub.Notify(ownedBy("user-2"))
	two.wantClosedSocket("s1", "The subscription's caller changed")
}
`
