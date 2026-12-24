// Package treetest runs one scenario of a tree with a trash (#1360) over the
// servers superschematic generates: Tree and Ordered on a table with a soft
// delete, its routes, and its behavior worker. The Go, Rust and TypeScript
// servers run the same steps on Postgres and SQLite and must answer each the
// same, so a difference between two hosts is a failure of the one that is
// wrong and not a second expectation.
//
// A test builds an API and compiles the small server Source writes for its
// language; Run starts it twice over one database, so that two requests are
// on two connections of two processes, on SQLite too.
package treetest

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"text/template"
	"time"
)

// DatabaseEnv names the Postgres the scenario runs on, in a schema and as a
// role of its own.
const DatabaseEnv = "SUPERSCHEMATIC_RULES_TEST_DATABASE_URL"

//go:embed testdata/*.tmpl
var sources embed.FS

// API is a generated API the scenario runs over.
type API struct {
	// API and DB are the services' names.
	API, DB string
	SQLite  bool
	// Workers are the API's @behaviorWorker classes.
	Workers []string
	// Tables are the trees the API serves.
	Tables []Table
}

// Table is one of the API's trees.
type Table struct {
	// Name is the table's SQL name, which its behaviors' routes are under
	// too, and Plural the path of its own routes.
	Name, Plural string
	// Levels says that an audience with levels keeps its rows, Tenant that
	// they belong to a tenant, and Versioned that it keeps its history.
	Levels, Tenant, Versioned bool
}

// Servers and Versioned are the fixtures' APIs.
func Servers(sqlite bool) API {
	return API{
		API: "fixture-pt-servers-api", DB: "fixture-pt-servers-db", SQLite: sqlite,
		Workers: []string{"PageTimers", "SectionTimers"},
		Tables:  []Table{{Name: "page", Plural: "pages", Levels: true}, {Name: "section", Plural: "sections", Tenant: true}},
	}
}

// Versioned is the API of the tree that keeps its history, on Postgres.
func Versioned() API {
	return API{
		API: "fixture-pt-servers-versioned-api", DB: "fixture-pt-servers-versioned-db",
		Workers: []string{"ChapterTimers"},
		Tables:  []Table{{Name: "chapter", Plural: "chapters", Versioned: true}},
	}
}

// Revisions is the API of the table whose history a person can use, which
// RunRevisions runs its scenario over.
func Revisions(sqlite bool) API {
	return API{
		API: "fixture-pv-core-api", DB: "fixture-pv-core-db", SQLite: sqlite,
		Workers: []string{"MemoTimers"},
	}
}

// Tenants reports whether a request to the API names its tenant.
func (a API) Tenants() bool {
	for _, table := range a.Tables {
		if table.Tenant {
			return true
		}
	}
	return false
}

// Source is the server of a in the language extension names: go, rs or ts.
func Source(t testing.TB, a API, extension string) string {
	t.Helper()
	name := "server." + extension + ".tmpl"
	parsed, err := template.New(name).Funcs(template.FuncMap{
		"lower": func(name string) string { return strings.ToLower(name[:1]) + name[1:] },
		"snake": func(name string) string {
			var out strings.Builder
			for i, c := range name {
				if i > 0 && c >= 'A' && c <= 'Z' {
					out.WriteByte('_')
				}
				out.WriteString(strings.ToLower(string(c)))
			}
			return out.String()
		},
	}).ParseFS(sources, "testdata/"+name)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := parsed.Execute(&out, a); err != nil {
		t.Fatal(err)
	}
	return out.String()
}

// The two tenants of the scenario, by host. An API with no tenants reads no
// host.
const (
	hostOne = "one.test"
	hostTwo = "two.test"
	idOne   = "00000000-0000-4000-8000-0000000000e1"
	idTwo   = "00000000-0000-4000-8000-0000000000e2"
)

// server is the running pair of processes.
type server struct {
	api  API
	urls [2]string
}

// start runs command twice over a database of ddl's.
func start(t *testing.T, a API, ddl string, command func() *exec.Cmd) *server {
	t.Helper()
	env := []string{"TENANTS=" + hostOne + "=" + idOne + "," + hostTwo + "=" + idTwo}
	var random [6]byte
	if _, err := rand.Read(random[:]); err != nil {
		t.Fatal(err)
	}
	schema := "treetest_" + hex.EncodeToString(random[:])
	if a.SQLite {
		env = append(env, "SQLITE_FILE="+filepath.Join(t.TempDir(), "tree.sqlite"))
	} else {
		dsn, err := url.Parse(os.Getenv(DatabaseEnv))
		if err != nil {
			t.Fatal(err)
		}
		query := dsn.Query()
		query.Set("options", "-csearch_path="+schema+",public")
		dsn.RawQuery = strings.ReplaceAll(query.Encode(), "+", "%20")
		env = append(env, "ADMIN_DSN="+dsn.String())
		// The servers' own role is no superuser, which row-level security
		// would not hold.
		dsn.User = url.UserPassword(schema, "treetest")
		env = append(env, "APP_DSN="+dsn.String())
	}
	s := &server{api: a}
	for i := range s.urls {
		cmd := command()
		cmd.Env = append(cmd.Environ(), env...)
		out, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		var logged lockedBuffer
		cmd.Stderr = &logged
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
			if t.Failed() {
				t.Logf("server %d logged:\n%s", i, logged.tail())
			}
		})
		lines := bufio.NewScanner(out)
		for s.urls[i] == "" {
			if !lines.Scan() {
				_ = cmd.Wait()
				t.Fatalf("server %d ended before it listened:\n%s", i, logged.tail())
			}
			var port int
			if _, err := fmt.Sscanf(lines.Text(), "port %d", &port); err == nil {
				s.urls[i] = fmt.Sprintf("http://127.0.0.1:%d", port)
			}
		}
		go func() {
			for lines.Scan() {
				_, _ = fmt.Fprintln(&logged, lines.Text())
			}
		}()
	}
	if !a.SQLite {
		s.exec(t, "CREATE SCHEMA "+schema)
		s.exec(t, "CREATE ROLE "+schema+" LOGIN PASSWORD 'treetest' NOSUPERUSER NOBYPASSRLS")
		t.Cleanup(func() {
			s.exec(t, "DROP OWNED BY "+schema)
			s.exec(t, "DROP SCHEMA "+schema+" CASCADE")
			s.exec(t, "DROP ROLE "+schema)
		})
	}
	s.exec(t, ddl)
	if !a.SQLite {
		s.exec(t, "GRANT USAGE ON SCHEMA "+schema+" TO "+schema)
		s.exec(t, "GRANT ALL ON ALL TABLES IN SCHEMA "+schema+" TO "+schema)
		s.exec(t, "GRANT ALL ON ALL SEQUENCES IN SCHEMA "+schema+" TO "+schema)
	}
	if a.Tenants() {
		s.exec(t, fmt.Sprintf("INSERT INTO workspace (id, host) VALUES ('%s', '%s'), ('%s', '%s')", idOne, hostOne, idTwo, hostTwo))
	}
	for i := range s.urls {
		s.control(t, i, "/_start", nil)
	}
	return s
}

// lockedBuffer holds what a server writes as the test reads it.
type lockedBuffer struct {
	mu   sync.Mutex
	held bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.held.Write(p)
}

func (b *lockedBuffer) tail() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	text := b.held.String()
	return text[max(0, len(text)-8000):]
}

var client = &http.Client{Timeout: 5 * time.Minute}

// control sends a server the driver's own request, and is its answer.
func (s *server) control(t testing.TB, i int, path string, body any) []string {
	t.Helper()
	data, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	response, err := client.Post(s.urls[i]+path, "application/json", bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = response.Body.Close() }()
	answer, _ := io.ReadAll(response.Body)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("%s %s: %s", path, data[:min(len(data), 2000)], answer)
	}
	var rows []string
	if err := json.Unmarshal(answer, &rows); err != nil {
		t.Fatalf("%s: %v: %s", path, err, answer)
	}
	return rows
}

// exec runs SQL as the database's own role.
func (s *server) exec(t testing.TB, sql string) {
	t.Helper()
	s.control(t, 0, "/_sql", map[string]any{"sql": sql, "read": false})
}

// read is the first column of what SQL answers, each value as text.
func (s *server) read(t testing.TB, sql string) []string {
	t.Helper()
	return s.control(t, 0, "/_sql", map[string]any{"sql": sql, "read": true})
}

// count is the number SQL answers.
func (s *server) count(t testing.TB, from string) string {
	t.Helper()
	return s.read(t, "SELECT CAST(count(*) AS TEXT) FROM "+from)[0]
}

// answer is what a route answered.
type answer struct {
	asked  string
	status int
	text   string
	body   struct {
		Data    json.RawMessage `json:"data"`
		Code    string          `json:"code"`
		Detail  string          `json:"detail"`
		Details struct {
			VetoCode string `json:"vetoCode"`
		} `json:"details"`
	}
}

// refusal is the answer's status and its code, a veto's own code.
func (a answer) refusal() string {
	code := a.body.Code
	if a.body.Details.VetoCode != "" {
		code = a.body.Details.VetoCode
	}
	return fmt.Sprintf("%d %s", a.status, code)
}

// request is one of a caller's requests.
type request struct {
	// on is the server that takes it, the first unless said otherwise.
	on           int
	as           *caller
	method, path string
	body         any
}

// caller is who asks, at the host of a tenant.
type caller struct{ id, host string }

func (s *server) send(r request) (answer, error) {
	out := answer{asked: r.method + " " + r.path}
	var body io.Reader
	if r.body != nil {
		data, err := json.Marshal(r.body)
		if err != nil {
			return out, err
		}
		out.asked += " " + string(data)
		body = bytes.NewReader(data)
	}
	asked, err := http.NewRequest(r.method, s.urls[r.on]+"/api/"+r.path, body)
	if err != nil {
		return out, err
	}
	if body != nil {
		asked.Header.Set("Content-Type", "application/json")
	}
	// The MCP endpoint wants both.
	asked.Header.Set("Accept", "application/json, text/event-stream")
	asked.Host = r.as.host
	asked.Header.Set("Authorization", "Bearer "+base62(r.as.id)+"~")
	response, err := client.Do(asked)
	if err != nil {
		return out, err
	}
	defer func() { _ = response.Body.Close() }()
	text, err := io.ReadAll(response.Body)
	if err != nil {
		return out, err
	}
	text = bytes.TrimPrefix(text, []byte("event: message\ndata: "))
	out.status, out.text = response.StatusCode, string(text)
	if err := json.Unmarshal(text, &out.body); err != nil {
		return out, fmt.Errorf("%s: %d %s: %w", out.asked, out.status, text, err)
	}
	return out, nil
}

const digits = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"

// base62 is a UUID's text as the routes write it.
func base62(uuid string) string {
	number, ok := new(big.Int).SetString(strings.ReplaceAll(uuid, "-", ""), 16)
	if !ok {
		panic("no UUID: " + uuid)
	}
	var out []byte
	for rest, digit := new(big.Int), new(big.Int); number.Sign() > 0; number = rest {
		rest.QuoRem(number, big.NewInt(62), digit)
		out = append([]byte{digits[digit.Int64()]}, out...)
	}
	return string(out)
}

// uuid is the UUID a route's id is, as the database's text of it.
func uuid(id string) string {
	number := new(big.Int)
	for _, c := range id {
		number.Mul(number, big.NewInt(62)).Add(number, big.NewInt(int64(strings.IndexRune(digits, c))))
	}
	h := fmt.Sprintf("%032x", number)
	return h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}
