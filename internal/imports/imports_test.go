package imports

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	ir "github.com/parable-work/superschematic/ir"
)

func writeUpstreamFixture(t *testing.T, root string) string {
	t.Helper()
	schemasRoot := filepath.Join(root, "schemas")
	servicesRoot := filepath.Join(schemasRoot, "services")

	mustWrite := func(rel, content string) {
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	mustWrite("schemas/superschematic.toml", `
go_module_root = "example.com/upstream/schemas"
npm_scope = "@upstream"
rust_crate_prefix = "upstream-"

[tasks.sections.forge]
file = "task-sections/forge/section.schema.json"
task = "task-sections/forge/task.schema.json"
`)
	mustWrite("schemas/task-sections/forge/section.schema.json", `{
  "type": "object",
  "required": ["queue"],
  "additionalProperties": false,
  "properties": { "queue": { "type": "string", "minLength": 1 } }
}`)
	mustWrite("schemas/task-sections/forge/task.schema.json", `{
  "type": "object",
  "required": ["tier"],
  "additionalProperties": false,
  "properties": { "tier": { "enum": ["pr", "rc"] } }
}`)

	// DB service (YAML form so tests need no external node_modules).
	mustWrite("schemas/services/up-db/schema.config.yaml", `
name: up-db
kind: DB
outputs:
  types:
    go: { enabled: true }
`)
	mustWrite("schemas/services/up-db/src/items.schema.yaml", `
name: up-db
kind: DB
scalars:
  Identity.UUID:
    name: Identity.UUID
    languagePrimitive: string
types:
  Item:
    name: Item
    role: DBTable
    fields:
      - name: id
        typeRef: { name: Identity.UUID }
        required: true
        key: true
      - name: title
        typeRef: { name: string }
        required: true
`)

	// API service depending on up-db with @envVars and a Secret.
	mustWrite("schemas/services/up-api/schema.config.yaml", `
name: up-api
kind: API
dependencies:
  - name: up-db
    kind: DB
outputs:
  types:
    go: { enabled: true }
    typescript: { enabled: true }
  api:
    enabled: true
    language: GO
  sdk:
    go: { enabled: true }
    typescript: { enabled: true }
`)
	mustWrite("schemas/services/up-api/src/api.schema.yaml", `
name: up-api
kind: API
scalars:
  Identity.UUID:
    name: Identity.UUID
    languagePrimitive: string
types:
  UpApiConfig:
    name: UpApiConfig
    role: EmbeddedStruct
    envVars: true
    fields:
      - name: UP_REGION
        typeRef: { name: string }
        required: true
        default: "us-east1"
      - name: UP_SECRET_TOKEN
        typeRef: { name: string }
        required: true
        secret: true
  ItemView:
    name: ItemView
    role: APIView
    fields:
      - name: id
        typeRef: { name: Identity.UUID }
        required: true
      - name: title
        typeRef: { name: string }
        required: true
operationSets:
  - name: ItemsAPI
    operations:
      - name: getItem
        typeRef: { name: ItemView }
        required: true
        httpMethod: GET
        restPath: "items/{id}"
        public: true
        arguments:
          - name: id
            typeRef: { name: Identity.UUID }
            required: true
`)
	return servicesRoot
}

func TestExportAndBundleRoundTrip(t *testing.T) {
	upDir := t.TempDir()
	servicesRoot := writeUpstreamFixture(t, upDir)

	sampleDigest := "sha256:" + strings.Repeat("a", 64)
	agentDigest := "sha256:" + strings.Repeat("b", 64)
	b, err := Export(ExportOptions{
		ServicesRoot:      servicesRoot,
		Repo:              "https://github.com/example/upstream.git",
		Rev:               "1234567890abcdef1234567890abcdef12345678",
		Tag:               "v1.0.0",
		IncludeMigrations: true,
		Artifacts: map[string]map[string]BundleArtifact{
			"up-api": {
				"server": {
					Image:   "us-east1-docker.pkg.dev/example/up/up-api@" + sampleDigest,
					Command: []string{"/usr/local/bin/up-api"},
				},
			},
		},
		Images: map[string]string{
			"agent": "us-east1-docker.pkg.dev/example/up/agent@" + agentDigest,
		},
	})
	if err != nil {
		t.Fatalf("Export failed: %v", err)
	}
	if b.Source.NpmScope != "@upstream" {
		t.Fatalf("npmScope = %q, want @upstream", b.Source.NpmScope)
	}
	if b.Source.DerivedFields.Field(ir.EdgeSQL, "up-db") != "UP_DB_DATABASE" {
		t.Fatalf("derived SQL field = %q, want UP_DB_DATABASE", b.Source.DerivedFields.Field(ir.EdgeSQL, "up-db"))
	}
	if _, ok := b.Services["up-db"]; !ok {
		t.Fatal("missing up-db in exported bundle")
	}
	if _, ok := b.Services["up-api"]; !ok {
		t.Fatal("missing up-api in exported bundle")
	}
	if len(b.Services["up-db"].Migrations["postgres"]) == 0 {
		t.Fatal("expected embedded postgres migrations for up-db")
	}
	if _, ok := b.TaskSections["forge"]; !ok {
		t.Fatal("missing exported task section forge")
	}
	if !strings.Contains(b.TypeScript["up-api/types.d.ts"], "export abstract class UpApiConfig") {
		t.Fatalf("expected UpApiConfig in types.d.ts, got:\n%s", b.TypeScript["up-api/types.d.ts"])
	}

	// Dir round-trip.
	outDir := filepath.Join(t.TempDir(), "bundle-dir")
	if err := WriteBundleDir(outDir, b); err != nil {
		t.Fatalf("WriteBundleDir: %v", err)
	}
	gotDir, err := ReadBundle(outDir)
	if err != nil {
		t.Fatalf("ReadBundle(dir): %v", err)
	}
	d1, _ := ContentDigest(b)
	d2, _ := ContentDigest(gotDir)
	if d1 != d2 {
		t.Fatalf("dir round-trip digest mismatch: %s vs %s", d1, d2)
	}

	// Tar.gz round-trip.
	tarPath := filepath.Join(t.TempDir(), "bundle.tar.gz")
	if err := WriteBundleTarGz(tarPath, b); err != nil {
		t.Fatalf("WriteBundleTarGz: %v", err)
	}
	gotTar, err := ReadBundle(tarPath)
	if err != nil {
		t.Fatalf("ReadBundle(tar.gz): %v", err)
	}
	d3, _ := ContentDigest(gotTar)
	if d1 != d3 {
		t.Fatalf("tar.gz round-trip digest mismatch: %s vs %s", d1, d3)
	}
}

// mockOCIRegistry implements the OCI Distribution v1.1 endpoints with bearer auth.
type mockOCIRegistry struct {
	mu        sync.Mutex
	blobs     map[string][]byte
	manifests map[string][]byte
	uploads   map[string]bool
	token     string
	tamper    bool
}

func newMockOCIRegistry(t *testing.T) (*mockOCIRegistry, *httptest.Server) {
	t.Helper()
	m := &mockOCIRegistry{
		blobs:     map[string][]byte{},
		manifests: map[string][]byte{},
		uploads:   map[string]bool{},
		token:     "test-oci-token",
	}
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			_ = json.NewEncoder(w).Encode(map[string]string{"token": m.token})
			return
		}
		if r.Header.Get("Authorization") != "Bearer "+m.token {
			w.Header().Set("Www-Authenticate", `Bearer realm="`+srv.URL+`/token",service="mock"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.URL.Path == "/v2/" {
			w.WriteHeader(http.StatusOK)
			return
		}
		parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/v2/"), "/")
		m.mu.Lock()
		defer m.mu.Unlock()
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/blobs/uploads/"):
			id := "upload-1"
			m.uploads[id] = true
			w.Header().Set("Location", r.URL.Path+id)
			w.WriteHeader(http.StatusAccepted)
		case r.Method == http.MethodPut && strings.Contains(r.URL.Path, "/blobs/uploads/"):
			digest := r.URL.Query().Get("digest")
			data, _ := io.ReadAll(r.Body)
			m.blobs[digest] = data
			w.Header().Set("Docker-Content-Digest", digest)
			w.WriteHeader(http.StatusCreated)
		case r.Method == http.MethodGet && len(parts) >= 3 && parts[len(parts)-2] == "blobs":
			digest := parts[len(parts)-1]
			data, ok := m.blobs[digest]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			if m.tamper && len(data) > 2 {
				corrupted := append([]byte(nil), data...)
				corrupted[0] ^= 0xff
				data = corrupted
			}
			_, _ = w.Write(data)
		case r.Method == http.MethodPut && len(parts) >= 3 && parts[len(parts)-2] == "manifests":
			ref := parts[len(parts)-1]
			data, _ := io.ReadAll(r.Body)
			sum := sha256.Sum256(data)
			digest := "sha256:" + hex.EncodeToString(sum[:])
			m.manifests[ref] = data
			m.manifests[digest] = data
			w.Header().Set("Docker-Content-Digest", digest)
			w.WriteHeader(http.StatusCreated)
		case r.Method == http.MethodGet && len(parts) >= 3 && parts[len(parts)-2] == "manifests":
			ref := parts[len(parts)-1]
			data, ok := m.manifests[ref]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", ociManifestMediaType)
			_, _ = w.Write(data)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return m, srv
}

func TestOCIPushPullAndLockfileResolve(t *testing.T) {
	upDir := t.TempDir()
	servicesRoot := writeUpstreamFixture(t, upDir)
	bundle, err := Export(ExportOptions{ServicesRoot: servicesRoot, Tag: "v0.1.0"})
	if err != nil {
		t.Fatalf("Export: %v", err)
	}

	reg, srv := newMockOCIRegistry(t)
	host := strings.TrimPrefix(srv.URL, "http://")
	ociRef := "oci://" + host + "/acme-org/schemas/upstream"

	manifestDigest, err := PushOCI(context.Background(), ociRef, "v0.1.0", bundle, OCIOptions{
		HTTPClient:    srv.Client(),
		AllowInsecure: true,
	})
	if err != nil {
		t.Fatalf("PushOCI: %v", err)
	}
	if !strings.HasPrefix(manifestDigest, "sha256:") {
		t.Fatalf("unexpected manifest digest %q", manifestDigest)
	}

	// Resolve via OCI + sync + materialize + check.
	consumerRoot := filepath.Join(t.TempDir(), "schemas")
	if err := os.MkdirAll(consumerRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	tomlContent := `
go_module_root = "example.com/consumer/schemas"
npm_scope = "@consumer"

[imports.upstream]
oci = "` + ociRef + `"
tag = "v0.1.0"

[tasks.sections.forge]
from = "upstream"
`
	if err := os.WriteFile(filepath.Join(consumerRoot, naming.FileName), []byte(tomlContent), 0o644); err != nil {
		t.Fatal(err)
	}
	names, err := naming.Load(consumerRoot)
	if err != nil {
		t.Fatalf("naming.Load: %v", err)
	}

	cacheRoot := filepath.Join(t.TempDir(), "cache")
	resolved, lock, err := ResolveAll(context.Background(), ResolveOptions{
		SchemasRoot:      consumerRoot,
		Naming:           names,
		CacheRoot:        cacheRoot,
		Sync:             true,
		Materialize:      true,
		HTTPClient:       srv.Client(),
		AllowInsecureOCI: true,
	})
	if err != nil {
		t.Fatalf("ResolveAll(sync): %v", err)
	}
	if lock.Imports["upstream"].Digest != manifestDigest {
		t.Fatalf("lock digest = %q, want %q", lock.Imports["upstream"].Digest, manifestDigest)
	}

	// Verify materialized TypeScript sentinel includes `import: "upstream"`.
	sentinelPath := filepath.Join(MaterializedDir(consumerRoot, "upstream"), "services", "up-api", "src", "service.generated.ts")
	sentinelBytes, err := os.ReadFile(sentinelPath)
	if err != nil {
		t.Fatalf("read materialized sentinel: %v", err)
	}
	if !strings.Contains(string(sentinelBytes), `import: "upstream"`) {
		t.Fatalf("materialized sentinel missing import alias:\n%s", string(sentinelBytes))
	}

	// Verify task section injection from imported bundle.
	if err := ApplyTaskSections(&names, resolved); err != nil {
		t.Fatalf("ApplyTaskSections: %v", err)
	}
	fileSchema, taskSchema, loaded := names.Tasks.Sections["forge"].Schemas()
	if !loaded || len(fileSchema) == 0 || len(taskSchema) == 0 {
		t.Fatalf("expected loaded task section schemas, got loaded=%v file=%d task=%d", loaded, len(fileSchema), len(taskSchema))
	}

	// Verify --check succeeds when lockfile matches.
	if _, _, err := ResolveAll(context.Background(), ResolveOptions{
		SchemasRoot:      consumerRoot,
		Naming:           names,
		CacheRoot:        cacheRoot,
		Check:            true,
		HTTPClient:       srv.Client(),
		AllowInsecureOCI: true,
	}); err != nil {
		t.Fatalf("ResolveAll(check) failed: %v", err)
	}

	// Verify tampered blob fails digest verification on cold cache.
	reg.tamper = true
	if _, _, err := PullOCI(context.Background(), ociRef, manifestDigest, OCIOptions{
		HTTPClient:    srv.Client(),
		AllowInsecure: true,
	}); err == nil || !strings.Contains(err.Error(), "digest mismatch") {
		t.Fatalf("expected blob digest mismatch error, got: %v", err)
	}
}

func TestGitImportAndLocalOverride(t *testing.T) {
	// Create a real local git repository with the upstream fixture.
	gitDir := t.TempDir()
	writeUpstreamFixture(t, gitDir)
	runGit := func(args ...string) string {
		cmd := exec.Command("git", args...)
		cmd.Dir = gitDir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, string(out))
		}
		return strings.TrimSpace(string(out))
	}
	runGit("init", "--quiet")
	runGit("add", ".")
	runGit("commit", "--quiet", "-m", "initial")
	rev := runGit("rev-parse", "HEAD")

	consumerRoot := filepath.Join(t.TempDir(), "schemas")
	if err := os.MkdirAll(consumerRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	tomlContent := `
[imports.upstream]
git = "file://` + filepath.ToSlash(gitDir) + `"
rev = "` + rev + `"
schemas = "schemas"
`
	if err := os.WriteFile(filepath.Join(consumerRoot, naming.FileName), []byte(tomlContent), 0o644); err != nil {
		t.Fatal(err)
	}
	names, err := naming.Load(consumerRoot)
	if err != nil {
		t.Fatalf("naming.Load: %v", err)
	}
	cacheRoot := filepath.Join(t.TempDir(), "cache")
	resolved, lock, err := ResolveAll(context.Background(), ResolveOptions{
		SchemasRoot: consumerRoot,
		Naming:      names,
		CacheRoot:   cacheRoot,
		Sync:        true,
		Materialize: true,
	})
	if err != nil {
		t.Fatalf("ResolveAll(git): %v", err)
	}
	if lock.Imports["upstream"].Kind != "git" || lock.Imports["upstream"].Rev != rev {
		t.Fatalf("unexpected git lock entry: %+v", lock.Imports["upstream"])
	}
	if _, ok := resolved["upstream"].Bundle.Services["up-api"]; !ok {
		t.Fatal("missing up-api from git import")
	}

	// Verify SUPERSCHEMATIC_IMPORT_UPSTREAM local override takes precedence without failing lock check.
	overrideDir := t.TempDir()
	writeUpstreamFixture(t, overrideDir)
	t.Setenv("SUPERSCHEMATIC_IMPORT_UPSTREAM", filepath.Join(overrideDir, "schemas"))
	ovNames, err := naming.Load(consumerRoot)
	if err != nil {
		t.Fatalf("naming.Load with env override: %v", err)
	}
	if ovNames.Imports["upstream"].Kind() != "path" {
		t.Fatalf("expected env override to switch import to path, got %+v", ovNames.Imports["upstream"])
	}
	ovResolved, _, err := ResolveAll(context.Background(), ResolveOptions{
		SchemasRoot: consumerRoot,
		Naming:      ovNames,
		CacheRoot:   cacheRoot,
		Check:       true,
	})
	if err != nil {
		t.Fatalf("ResolveAll with local override failed: %v", err)
	}
	if !ovResolved["upstream"].Overridden {
		t.Fatal("expected Overridden=true for env-overridden import")
	}
}

// TestResolveAllGoesOnPastAnImportThatDoesNotResolve: with Unresolved set,
// each import that does not resolve is reported to it and the others
// resolve, and what an earlier resolution wrote of the one that does not
// stays mapped. Without it the first error ends the resolution.
func TestResolveAllGoesOnPastAnImportThatDoesNotResolve(t *testing.T) {
	root := t.TempDir()
	first, second := filepath.Join(root, "first"), filepath.Join(root, "second")
	writeUpstreamFixture(t, first)
	writeUpstreamFixture(t, second)
	secondNaming := filepath.Join(second, "schemas", naming.FileName)
	data, err := os.ReadFile(secondNaming)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(secondNaming, []byte(strings.Replace(string(data), `"@upstream"`, `"@second"`, 1)), 0o644); err != nil {
		t.Fatal(err)
	}
	schemasRoot := filepath.Join(root, "consumer", "schemas")
	names := naming.Default()
	names.Imports = map[string]naming.ImportConfig{
		"first":  {Path: filepath.Join(first, "schemas")},
		"second": {Path: filepath.Join(second, "schemas")},
	}
	failed := map[string]error{}
	opts := ResolveOptions{SchemasRoot: schemasRoot, Naming: names, Materialize: true, Unresolved: func(alias string, err error) { failed[alias] = err }}
	resolved, _, err := ResolveAll(context.Background(), opts)
	if err != nil || len(resolved) != 2 || len(failed) != 0 {
		t.Fatalf("resolved %v, failed %v, err %v", resolved, failed, err)
	}
	mapped, err := os.ReadFile(ImportsTSConfigPath(schemasRoot))
	if err != nil {
		t.Fatal(err)
	}

	if err := os.RemoveAll(first); err != nil {
		t.Fatal(err)
	}
	resolved, _, err = ResolveAll(context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}
	if resolved["second"] == nil || len(resolved) != 1 {
		t.Fatalf("resolved %v, want second alone", resolved)
	}
	if len(failed) != 1 || failed["first"] == nil || !strings.HasPrefix(failed["first"].Error(), `import "first": path `) {
		t.Fatalf("failed %v, want first alone", failed)
	}
	if after, err := os.ReadFile(ImportsTSConfigPath(schemasRoot)); err != nil || string(after) != string(mapped) {
		t.Fatalf("imports tsconfig is now (err %v):\n%s\nwant:\n%s", err, after, mapped)
	}

	opts.Unresolved = nil
	if _, _, err := ResolveAll(context.Background(), opts); err == nil || !strings.HasPrefix(err.Error(), `import "first": path `) {
		t.Fatalf("without Unresolved, err = %v", err)
	}
}
