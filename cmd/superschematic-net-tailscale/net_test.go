package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestLoadConfigAndValidate(t *testing.T) {
	raw := `{"hostname":"shop-prod-main-api","tags":["tag:ss-shop-prod-main-api"],"forwards":[{"listen":"127.0.0.1:18000","target":"mac-mini:8090"}]}`
	cfg, err := LoadConfig("", func(k string) string {
		if k == "SUPERSCHEMATIC_NET_CONFIG" {
			return raw
		}
		return ""
	})
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.HealthAddr != DefaultHealthAddr || cfg.AuthMode != AuthModeOAuth || cfg.StateDir != DefaultStateDir {
		t.Fatalf("unexpected defaults: %+v", cfg)
	}

	// Duplicate listen must fail.
	bad := Config{
		Hostname:   "h",
		HealthAddr: DefaultHealthAddr,
		AuthMode:   AuthModeOAuth,
		Forwards: []ForwardSpec{
			{Listen: "127.0.0.1:18000", Target: "a:1"},
			{Listen: "127.0.0.1:18000", Target: "b:2"},
		},
	}
	if err := bad.Validate(); err == nil || !strings.Contains(err.Error(), "duplicate") {
		t.Fatalf("expected duplicate listen error, got %v", err)
	}

	// gcp-wif without clientId must fail.
	badWIF := Config{Hostname: "h", HealthAddr: DefaultHealthAddr, AuthMode: AuthModeGCPWIF}
	if err := badWIF.Validate(); err == nil {
		t.Fatal("expected gcp-wif validation error")
	}
}

func TestResolveAuthKeyOAuth(t *testing.T) {
	cfg := Config{Hostname: "h", AuthMode: AuthModeOAuth, Tags: []string{"tag:ss-main"}}

	got, err := ResolveAuthKey(context.Background(), cfg, func(string) string { return "tskey-client-abc-123" }, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(got, "tskey-client-abc-123?") || !strings.Contains(got, "ephemeral=true") || !strings.Contains(got, "preauthorized=true") || !strings.Contains(got, "tags=tag%3Ass-main") {
		t.Fatalf("formatted oauth authkey = %q", got)
	}

	// Pre-minted auth keys pass through unchanged.
	raw, err := ResolveAuthKey(context.Background(), cfg, func(string) string { return "tskey-auth-xyz" }, nil)
	if err != nil || raw != "tskey-auth-xyz" {
		t.Fatalf("got %q, %v; want tskey-auth-xyz", raw, err)
	}
}

func TestResolveAuthKeyGCPWIF(t *testing.T) {
	metaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Metadata-Flavor") != "Google" {
			http.Error(w, "missing header", http.StatusForbidden)
			return
		}
		_, _ = w.Write([]byte("fake-gcp-oidc-jwt"))
	}))
	defer metaSrv.Close()

	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/oauth/token-exchange":
			if err := r.ParseForm(); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			if r.Form.Get("client_id") != "fed-client-1" || r.Form.Get("jwt") != "fake-gcp-oidc-jwt" {
				http.Error(w, "bad exchange form", http.StatusUnauthorized)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]string{"access_token": "ts-short-token"})
		case "/api/v2/tailnet/T123/keys":
			if r.Header.Get("Authorization") != "Bearer ts-short-token" {
				http.Error(w, "bad auth", http.StatusUnauthorized)
				return
			}
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]string{"key": "tskey-auth-ephemeral-1"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer apiSrv.Close()

	cfg := Config{
		Hostname: "shop-prod-main-api",
		Tags:     []string{"tag:ss-shop-prod-main-api"},
		AuthMode: AuthModeGCPWIF,
		WIF: &WIFConfig{
			ClientID:         "fed-client-1",
			Tailnet:          "T123",
			MetadataEndpoint: metaSrv.URL,
			APIBase:          apiSrv.URL,
		},
	}
	cfg.applyDefaults()
	key, err := ResolveAuthKey(context.Background(), cfg, func(string) string { return "" }, apiSrv.Client())
	if err != nil {
		t.Fatalf("ResolveAuthKey(gcp-wif): %v", err)
	}
	if key != "tskey-auth-ephemeral-1" {
		t.Fatalf("key = %q, want tskey-auth-ephemeral-1", key)
	}
}

func TestForwarderTCPProxyAndHalfClose(t *testing.T) {
	// Echo server that reads until client half-closes (EOF), then responds and closes.
	echoLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = echoLn.Close() }()
	go func() {
		for {
			c, err := echoLn.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer func() { _ = conn.Close() }()
				data, _ := io.ReadAll(conn)
				_, _ = conn.Write(append([]byte("echo:"), data...))
			}(c)
		}
	}()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var dialer net.Dialer
	fwd, err := StartForwarders(ctx, []ForwardSpec{{
		Listen: "127.0.0.1:0",
		Target: "mac-mini:8090",
	}}, func(ctx context.Context, network, address string) (net.Conn, error) {
		if address != "mac-mini:8090" {
			t.Errorf("dial target = %q, want mac-mini:8090", address)
		}
		return dialer.DialContext(ctx, network, echoLn.Addr().String())
	}, func(string, ...any) {})
	if err != nil {
		t.Fatalf("StartForwarders: %v", err)
	}
	defer func() { _ = fwd.Close() }()

	conn, err := net.DialTimeout("tcp", fwd.Addrs()[0], 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	tcpConn := conn.(*net.TCPConn)
	if _, err := tcpConn.Write([]byte("hello-imessage")); err != nil {
		t.Fatal(err)
	}
	if err := tcpConn.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(tcpConn)
	_ = tcpConn.Close()
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "echo:hello-imessage" {
		t.Fatalf("got %q, want %q", got, "echo:hello-imessage")
	}
}

func TestInboundProxyAndHealthReadyz(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("backend:" + r.URL.Path))
	}))
	defer backend.Close()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	backendHost := strings.TrimPrefix(backend.URL, "http://")
	proxy, err := StartInboundProxy(ln, backendHost, func(string, ...any) {})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = proxy.Shutdown(context.Background()) }()

	resp, err := http.Get("http://" + ln.Addr().String() + "/hooks/imessage")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != "backend:/hooks/imessage" {
		t.Fatalf("inbound response = %d %q", resp.StatusCode, body)
	}

	// Test /readyz gating.
	var ready atomic.Bool
	hLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	hAddr := hLn.Addr().String()
	_ = hLn.Close()
	srv, err := startHealthServer(hAddr, &ready)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = srv.Shutdown(context.Background()) }()

	r1, err := http.Get("http://" + hAddr + "/readyz")
	if err != nil {
		t.Fatal(err)
	}
	_ = r1.Body.Close()
	if r1.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("before ready: status = %d, want 503", r1.StatusCode)
	}
	ready.Store(true)
	r2, err := http.Get("http://" + hAddr + "/readyz")
	if err != nil {
		t.Fatal(err)
	}
	_ = r2.Body.Close()
	if r2.StatusCode != http.StatusOK {
		t.Fatalf("after ready: status = %d, want 200", r2.StatusCode)
	}
}

func TestRunExecExitCodeAndOutput(t *testing.T) {
	var out, errBuf bytes.Buffer
	code := RunExec(context.Background(), []string{"/bin/sh", "-c", "printf 'hi-from-app'; exit 42"}, strings.NewReader(""), &out, &errBuf)
	if code != 42 {
		t.Fatalf("exit code = %d, want 42 (stderr=%q)", code, errBuf.String())
	}
	if out.String() != "hi-from-app" {
		t.Fatalf("stdout = %q, want hi-from-app", out.String())
	}
}

func TestRunExecCancelledContextDoesNotSignalChild(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	// The signal channel owns forwarding. A cancelled context alone
	// should let the child finish and report its own exit status.
	if code := RunExec(ctx, []string{"/bin/sh", "-c", "exit 42"}, nil, io.Discard, io.Discard); code != 42 {
		t.Fatalf("exit code = %d, want 42", code)
	}
}

func TestLoadConfigWIFClientIDFromEnv(t *testing.T) {
	cfgJSON := `{"hostname":"shop-prod-api","tags":["tag:ss-api"],"authMode":"gcp-wif","wif":{"tailnet":"T123"}}`
	env := map[string]string{
		"SUPERSCHEMATIC_NET_CONFIG": cfgJSON,
		EnvWIFClientID:              "kFedClient123",
	}
	cfg, err := LoadConfig("", func(k string) string { return env[k] })
	if err != nil {
		t.Fatalf("LoadConfig with %s: %v", EnvWIFClientID, err)
	}
	if cfg.WIF == nil || cfg.WIF.ClientID != "kFedClient123" || cfg.WIF.Audience != DefaultWIFAud || cfg.WIF.Tailnet != "T123" {
		t.Fatalf("unexpected WIF config: %+v", cfg.WIF)
	}
	if code := run([]string{"version"}); code != 0 {
		t.Fatalf("run(version) = %d, want 0", code)
	}
}
