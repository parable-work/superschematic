package workerd_test

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/parable-work/superschematic/stack/workerdconfig"
)

// TestWorkerdClusterTwoNodeFailover boots TWO real `workerd serve
// --experimental --cluster-addr ...` instances backed by a local in-process
// S3-compatible object store with conditional writes (If-None-Match / If-Match),
// verifying:
//  1. Node 1 increments MemoryStoreObject SQLite DO counter to 1 and writes a D1 row.
//  2. Node 2 routes to the cluster owner, reads the D1 row, and increments counter to 2.
//  3. Node 1 is gracefully stopped via SIGTERM (hands off Durable Objects / flushes to S3).
//  4. Node 2 takes over Durable Object ownership, reads the persisted D1 row,
//     and increments the MemoryStoreObject counter to 3.
func TestWorkerdClusterTwoNodeFailover(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping 2-node clustered workerd failover test in -short mode")
	}
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	workerdBin := filepath.Join(repoRoot, "runtime", "http", "typescript", "test", "workerd", "node_modules", ".bin", "workerd")
	if _, err := os.Stat(workerdBin); err != nil {
		if p, lookErr := exec.LookPath("workerd"); lookErr == nil {
			workerdBin = p
		} else {
			t.Skipf("workerd not available: %v", err)
		}
	}

	// Start local S3-compatible server supporting conditional writes (If-None-Match / If-Match).
	s3Server := httptest.NewServer(newMockS3())
	defer s3Server.Close()

	tmp := t.TempDir()
	// Write embedded MemoryStoreObject + cluster test worker + wrangler.jsonc.
	if err := os.WriteFile(filepath.Join(tmp, "memorystore-object.js"), []byte(workerdconfig.MemoryStoreObjectScript), 0o644); err != nil {
		t.Fatal(err)
	}
	indexJS := `export { MemoryStoreObject } from './memorystore-object.js';
export default {
  async fetch(request, env) {
    const url = new URL(request.url);
    if (url.pathname === '/healthz') {
      return new Response('ok');
    }
    if (url.pathname === '/write') {
      const val = url.searchParams.get('val') ?? 'v1';
      await env.DB.prepare('CREATE TABLE IF NOT EXISTS items (id TEXT PRIMARY KEY, val TEXT)').run();
      await env.DB.prepare('INSERT OR REPLACE INTO items (id, val) VALUES (?, ?)').bind('k1', val).run();
      const stub = env.CACHE.get(env.CACHE.idFromName('cluster-counter'));
      const inc = await (await stub.fetch('http://ms/increment', {
        method: 'POST',
        body: JSON.stringify({ key: 'hits', ttlMs: 60000 }),
      })).json();
      const row = await env.DB.prepare("SELECT val FROM items WHERE id = 'k1'").first();
      return new Response(JSON.stringify({ counter: inc.value, row }), {
        headers: { 'content-type': 'application/json' },
      });
    }
    if (url.pathname === '/read') {
      const stub = env.CACHE.get(env.CACHE.idFromName('cluster-counter'));
      const cnt = await (await stub.fetch('http://ms/count', {
        method: 'POST',
        body: JSON.stringify({ key: 'hits' }),
      })).json();
      const row = await env.DB.prepare("SELECT val FROM items WHERE id = 'k1'").first();
      return new Response(JSON.stringify({ counter: cnt.value, row }), {
        headers: { 'content-type': 'application/json' },
      });
    }
    return new Response('not found', { status: 404 });
  },
};
`
	if err := os.WriteFile(filepath.Join(tmp, "index.js"), []byte(indexJS), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := workerdconfig.Config{
		Name:              "cluster-test",
		Main:              "index.js",
		NoBundle:          true,
		CompatibilityDate: "2026-12-01",
		D1Databases: []workerdconfig.D1Database{{
			Binding:      "DB",
			DatabaseName: "cluster-db",
			DatabaseID:   "cluster-test-db",
		}},
		DurableObjects: &workerdconfig.DurableObjects{
			Bindings: []workerdconfig.DurableObjectBinding{{
				Name:      "CACHE",
				ClassName: "MemoryStoreObject",
			}},
		},
		Migrations: []workerdconfig.Migration{{
			Tag:              "v1",
			NewSqliteClasses: []string{"MemoryStoreObject"},
		}},
	}
	cfgBytes, err := cfg.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(tmp, "wrangler.jsonc")
	if err := os.WriteFile(cfgPath, cfgBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	freePort := func() int {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		p := l.Addr().(*net.TCPAddr).Port
		_ = l.Close()
		return p
	}

	clusterKey := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	startNode := func(name string) (httpPort, clusterPort int, cmd *exec.Cmd, logs *syncBuffer) {
		httpPort = freePort()
		clusterPort = freePort()
		dataDir := filepath.Join(tmp, "data-"+name)
		logs = &syncBuffer{}
		c := exec.Command(workerdBin, "serve", "--experimental",
			"--socket-addr", fmt.Sprintf("http=127.0.0.1:%d", httpPort),
			"--cluster-addr", fmt.Sprintf("127.0.0.1:%d", clusterPort),
			"--cluster-advertise", fmt.Sprintf("127.0.0.1:%d", clusterPort),
			"--data-dir", dataDir,
			cfgPath)
		c.Dir = tmp
		c.Env = append(os.Environ(),
			"WORKERD_CLUSTER_KEY="+clusterKey,
			"WORKERD_CLUSTER_BUCKET=s3://cluster-bucket/state",
			"AWS_ENDPOINT_URL="+s3Server.URL,
			"AWS_REGION=us-east-1",
			"AWS_ACCESS_KEY_ID=test",
			"AWS_SECRET_ACCESS_KEY=test",
		)
		c.Stdout = logs
		c.Stderr = logs
		if err := c.Start(); err != nil {
			t.Fatalf("start %s: %v", name, err)
		}
		return httpPort, clusterPort, c, logs
	}

	waitReady := func(name string, clusterPort int, logs *syncBuffer) {
		t.Helper()
		deadline := time.Now().Add(15 * time.Second)
		for time.Now().Before(deadline) {
			resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/ready", clusterPort))
			if err == nil {
				_ = resp.Body.Close()
				if resp.StatusCode == 200 {
					return
				}
			}
			time.Sleep(100 * time.Millisecond)
		}
		t.Fatalf("%s did not become ready on cluster port %d\nlogs:\n%s", name, clusterPort, logs.String())
	}

	getJSON := func(url string, logs1, logs2 *syncBuffer) map[string]any {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("GET %s: %v\nnode1:\n%s\nnode2:\n%s", url, err, logs1.String(), logs2.String())
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Fatalf("GET %s status=%d body=%s\nnode1:\n%s\nnode2:\n%s", url, resp.StatusCode, string(body), logs1.String(), logs2.String())
		}
		var out map[string]any
		if err := json.Unmarshal(body, &out); err != nil {
			t.Fatalf("decode %s: %v (%s)", url, err, string(body))
		}
		return out
	}

	http1, cl1, cmd1, logs1 := startNode("node1")
	defer func() {
		if cmd1.Process != nil {
			_ = cmd1.Process.Kill()
			_ = cmd1.Wait()
		}
	}()
	waitReady("node1", cl1, logs1)

	http2, cl2, cmd2, logs2 := startNode("node2")
	defer func() {
		if cmd2.Process != nil {
			_ = cmd2.Process.Kill()
			_ = cmd2.Wait()
		}
	}()
	waitReady("node2", cl2, logs2)

	// 1. Write D1 + increment MemoryStoreObject on Node 1 -> counter=1.
	r1 := getJSON(fmt.Sprintf("http://127.0.0.1:%d/write?val=from-node-1", http1), logs1, logs2)
	if r1["counter"] != float64(1) {
		t.Fatalf("node1 write counter = %v; want 1", r1["counter"])
	}

	// 2. Read + increment via Node 2 -> sees D1 state and increments shared DO to counter=2!
	r2 := getJSON(fmt.Sprintf("http://127.0.0.1:%d/read", http2), logs1, logs2)
	row2, _ := r2["row"].(map[string]any)
	if r2["counter"] != float64(1) || row2["val"] != "from-node-1" {
		t.Fatalf("node2 read = %v; want counter=1, val=from-node-1", r2)
	}
	r2w := getJSON(fmt.Sprintf("http://127.0.0.1:%d/write?val=from-node-2", http2), logs1, logs2)
	if r2w["counter"] != float64(2) {
		t.Fatalf("node2 write counter = %v; want 2", r2w["counter"])
	}

	// 3. Gracefully stop Node 1 (SIGTERM) so Durable Objects fail over cleanly to Node 2!
	_ = cmd1.Process.Signal(syscall.SIGTERM)
	done1 := make(chan error, 1)
	go func() { done1 <- cmd1.Wait() }()
	select {
	case <-done1:
	case <-time.After(10 * time.Second):
		_ = cmd1.Process.Kill()
		<-done1
	}

	// 4. Node 2 continues serving the failed-over MemoryStoreObject DO (counter=3) and D1!
	r3 := getJSON(fmt.Sprintf("http://127.0.0.1:%d/write?val=after-failover", http2), logs1, logs2)
	row3, _ := r3["row"].(map[string]any)
	if r3["counter"] != float64(3) || row3["val"] != "after-failover" {
		t.Fatalf("node2 post-failover = %v; want counter=3, val=after-failover", r3)
	}
}

type syncBuffer struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// mockS3 is a minimal in-memory S3-compatible HTTP handler supporting
// conditional writes (If-None-Match: *, If-Match: <etag>), ListObjectsV2,
// GET, HEAD, PUT, and DELETE for testing workerd bucket-backed clustering.
type mockS3 struct {
	mu      sync.Mutex
	objects map[string]s3Object
}

type s3Object struct {
	data    []byte
	etag    string
	modTime time.Time
}

func newMockS3() *mockS3 {
	return &mockS3{objects: map[string]s3Object{}}
}

func (s *mockS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Path-style S3: /<bucket>/<key> or /<bucket>
	trimmed := strings.TrimPrefix(r.URL.Path, "/")
	_, key, hasKey := strings.Cut(trimmed, "/")

	s.mu.Lock()
	defer s.mu.Unlock()

	if r.Method == http.MethodGet && (!hasKey || key == "") {
		prefix := r.URL.Query().Get("prefix")
		var keys []string
		for k := range s.objects {
			if strings.HasPrefix(k, prefix) {
				keys = append(keys, k)
			}
		}
		slices.Sort(keys)
		type s3Item struct {
			Key          string `xml:"Key"`
			LastModified string `xml:"LastModified"`
			ETag         string `xml:"ETag"`
			Size         int    `xml:"Size"`
		}
		type listResult struct {
			XMLName     xml.Name `xml:"ListBucketResult"`
			Xmlns       string   `xml:"xmlns,attr"`
			IsTruncated bool     `xml:"IsTruncated"`
			Contents    []s3Item `xml:"Contents"`
		}
		res := listResult{Xmlns: "http://s3.amazonaws.com/doc/2006-03-01/"}
		for _, k := range keys {
			obj := s.objects[k]
			res.Contents = append(res.Contents, s3Item{
				Key:          k,
				LastModified: obj.modTime.UTC().Format(time.RFC3339),
				ETag:         obj.etag,
				Size:         len(obj.data),
			})
		}
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(http.StatusOK)
		_ = xml.NewEncoder(w).Encode(res)
		return
	}

	switch r.Method {
	case http.MethodHead, http.MethodGet:
		obj, ok := s.objects[key]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("ETag", obj.etag)
		w.Header().Set("Content-Length", fmt.Sprintf("%d", len(obj.data)))
		w.Header().Set("Last-Modified", obj.modTime.UTC().Format(http.TimeFormat))
		w.WriteHeader(http.StatusOK)
		if r.Method == http.MethodGet {
			_, _ = w.Write(obj.data)
		}
	case http.MethodPut:
		existing, exists := s.objects[key]
		if r.Header.Get("If-None-Match") == "*" && exists {
			w.WriteHeader(http.StatusPreconditionFailed)
			return
		}
		if want := r.Header.Get("If-Match"); want != "" {
			if !exists || strings.Trim(want, `"`) != strings.Trim(existing.etag, `"`) {
				w.WriteHeader(http.StatusPreconditionFailed)
				return
			}
		}
		data, err := io.ReadAll(r.Body)
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		sum := md5.Sum(data)
		etag := `"` + hex.EncodeToString(sum[:]) + `"`
		s.objects[key] = s3Object{data: data, etag: etag, modTime: time.Now()}
		w.Header().Set("ETag", etag)
		w.WriteHeader(http.StatusOK)
	case http.MethodDelete:
		if want := r.Header.Get("If-Match"); want != "" {
			existing, exists := s.objects[key]
			if !exists || strings.Trim(want, `"`) != strings.Trim(existing.etag, `"`) {
				w.WriteHeader(http.StatusPreconditionFailed)
				return
			}
		}
		delete(s.objects, key)
		w.WriteHeader(http.StatusNoContent)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}
