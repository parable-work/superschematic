package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/imports"
	"github.com/parable-work/superschematic/internal/stack"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// strictConsumerExt simulates a consumer extension (such as a downstream
// distribution's ext) whose CheckSpec refuses any local schema that lacks a marker, proving
// that imported bundles bypass consumer extension checks cleanly.
type strictConsumerExt struct{}

func (strictConsumerExt) Name() string { return "strictconsumer" }

func (strictConsumerExt) Register(r *registry.Registry) error {
	return r.RegisterCheck(registry.CheckSpec{
		Name:      "consumer-only-policy",
		Extension: "strictconsumer",
		Verify: func(schema *ir.Schema, rep registry.VerifyReporter) {
			// Refuse any schema named up-api or up-db if it ever ran through
			// the consumer's loader checks.
			if strings.HasPrefix(schema.Name, "up-") {
				rep.Errorf("", "consumer-only-policy must never run on imported service %s", schema.Name)
			}
		},
	})
}

func TestCLIExportImportEndToEnd(t *testing.T) {
	// 1. Author an upstream repo with DB + API + task section and export a bundle via CLI.
	upRoot := t.TempDir()
	mustWrite := func(root, rel, content string) {
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	mustWrite(upRoot, "schemas/superschematic.toml", `
go_module_root = "example.com/upstream/schemas"
npm_scope = "@upstream"
rust_crate_prefix = "upstream-"

[tasks.sections.forge]
file = "task-sections/forge/section.schema.json"
task = "task-sections/forge/task.schema.json"
`)
	mustWrite(upRoot, "schemas/task-sections/forge/section.schema.json", `{
  "type": "object",
  "required": ["queue"],
  "additionalProperties": false,
  "properties": { "queue": { "type": "string", "minLength": 1 } }
}`)
	mustWrite(upRoot, "schemas/task-sections/forge/task.schema.json", `{
  "type": "object",
  "required": ["tier"],
  "additionalProperties": false,
  "properties": { "tier": { "enum": ["pr", "rc"] } }
}`)
	mustWrite(upRoot, "schemas/services/up-db/schema.config.yaml", `
name: up-db
kind: DB
outputs:
  types:
    go: { enabled: true }
`)
	mustWrite(upRoot, "schemas/services/up-db/src/items.schema.yaml", `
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
      - name: label
        typeRef: { name: string }
        required: true
`)
	mustWrite(upRoot, "schemas/services/up-api/schema.config.yaml", `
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
	mustWrite(upRoot, "schemas/services/up-api/src/api.schema.yaml", `
name: up-api
kind: API
scalars:
  Identity.UUID:
    name: Identity.UUID
    languagePrimitive: string
types:
  UpConfig:
    name: UpConfig
    role: EmbeddedStruct
    envVars: true
    fields:
      - name: UP_ENV
        typeRef: { name: string }
        required: true
        default: "dev"
  ItemDTO:
    name: ItemDTO
    role: APIView
    fields:
      - name: id
        typeRef: { name: Identity.UUID }
        required: true
      - name: label
        typeRef: { name: string }
        required: true
operationSets:
  - name: ItemsAPI
    operations:
      - name: getItem
        typeRef: { name: ItemDTO }
        required: true
        httpMethod: GET
        restPath: "items/{id}"
        public: true
        arguments:
          - name: id
            typeRef: { name: Identity.UUID }
            required: true
`)

	bundleTar := filepath.Join(t.TempDir(), "upstream-v1.tar.gz")
	runCmd := func(exts []registry.Extension, args ...string) string {
		cmd := New(Config{Name: "superschematic"}, exts...)
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetArgs(args)
		if err := cmd.Execute(); err != nil {
			t.Fatalf("command %v failed: %v\noutput:\n%s", args, err, out.String())
		}
		return out.String()
	}

	out := runCmd(nil, "export", filepath.Join(upRoot, "schemas", "services"), "--out", bundleTar, "--tag", "v1.0.0")
	if !strings.Contains(out, "2 services") {
		t.Fatalf("unexpected export output: %s", out)
	}

	// 2. Author a consumer repo with:
	//    - custom strictConsumerExt CheckSpec
	//    - custom [derived_fields] database = "DATABASE" (differs from upstream's "{SERVICE}_DATABASE")
	//    - [imports.upstream] pointing at the exported bundle tarball
	//    - [tasks.sections.forge] from = "upstream" (no local JSON Schema copy)
	//    - consumer-api calling imported up-api (triggers consumer-generated Go+TS SDK)
	//    - consumer-stack deploying imported up-api (verifies per-service DerivedFieldNames!)
	//    - consumer-tasks using imported forge task section
	consumerRoot := t.TempDir()
	if err := os.MkdirAll(filepath.Join(consumerRoot, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(consumerRoot, "ci"), 0o755); err != nil {
		t.Fatal(err)
	}
	mustWrite(consumerRoot, "schemas/superschematic.toml", `
go_module_root = "example.com/consumer/schemas"
npm_scope = "@consumer"

[derived_fields]
database = "DATABASE"

[imports.upstream]
path = "`+filepath.ToSlash(bundleTar)+`"

[tasks.sections.forge]
from = "upstream"
`)
	mustWrite(consumerRoot, "schemas/services/consumer-api/schema.config.yaml", `
name: consumer-api
kind: API
calls:
  - name: up-api
    kind: API
    import: upstream
outputs:
  types:
    go: { enabled: true }
    typescript: { enabled: true }
  api:
    enabled: true
    language: GO
`)
	mustWrite(consumerRoot, "schemas/services/consumer-api/src/api.schema.yaml", `
name: consumer-api
kind: API
types:
  PingView:
    name: PingView
    role: APIView
    fields:
      - name: ok
        typeRef: { name: boolean }
        required: true
operationSets:
  - name: PingAPI
    operations:
      - name: ping
        typeRef: { name: PingView }
        required: true
        httpMethod: GET
        restPath: "ping"
        public: true
`)
	mustWrite(consumerRoot, "schemas/services/consumer-stack/schema.config.yaml", `
name: consumer-stack
kind: Stack
outputs: {}
`)
	mustWrite(consumerRoot, "schemas/services/consumer-stack/src/stack.schema.yaml", `
name: consumer-stack
kind: Stack
types:
  App:
    name: App
    role: EmbeddedStruct
    stack:
      deploy:
        - name: up-api
          kind: API
          import: upstream
  Dev:
    name: Dev
    role: EmbeddedStruct
    environment:
      order: 1
      target: local
`)
	mustWrite(consumerRoot, "schemas/services/consumer-tasks/schema.config.yaml", `
name: consumer-tasks
kind: Tasks
outputs:
  tasks:
    install: ci/tasks.json
`)
	mustWrite(consumerRoot, "schemas/services/consumer-tasks/src/tasks.schema.yaml", `
name: consumer-tasks
kind: Tasks
types:
  Repo:
    name: Repo
    role: EmbeddedStruct
    tasks:
      image: "sha256:`+strings.Repeat("c", 64)+`"
      platform: "linux/amd64"
      sections:
        forge:
          queue: "default"
  UnitTests:
    name: UnitTests
    role: EmbeddedStruct
    task:
      run: ["echo", "ok"]
      sections:
        forge:
          tier: "pr"
`)

	exts := []registry.Extension{strictConsumerExt{}}

	// Sync lockfile & verify --check passes.
	runCmd(exts, "import", "sync", filepath.Join(consumerRoot, "schemas"))
	runCmd(exts, "import", "sync", "--check", filepath.Join(consumerRoot, "schemas"))

	// Build-all in consumer with strictConsumerExt active!
	runCmd(exts, "build-all", filepath.Join(consumerRoot, "schemas", "services"))

	// Assert Use Case 1: Stack resolved up-api with upstream's DerivedFieldNames (UP_DB_DATABASE),
	// NOT consumer's overridden "DATABASE"!
	envPath := stack.EnvironmentPath(filepath.Join(consumerRoot, "schemas", "dist"), "consumer-stack", "Dev")
	envData, err := os.ReadFile(envPath)
	if err != nil {
		t.Fatalf("read resolved environment.json: %v", err)
	}
	env, err := stack.Unmarshal(envData)
	if err != nil {
		t.Fatalf("unmarshal environment.json: %v", err)
	}
	foundSQLField := ""
	for _, edge := range env.Edges {
		if edge.Kind == ir.EdgeSQL && edge.From == "up-api" {
			foundSQLField = edge.Field
		}
	}
	if foundSQLField != "UP_DB_DATABASE" {
		t.Fatalf("up-api SQL derived field = %q, want UP_DB_DATABASE (upstream's derived_fields, not consumer's DATABASE)", foundSQLField)
	}
	// Verify servergen did NOT scaffold a local implementation for imported up-api.
	if _, err := os.Stat(filepath.Join(consumerRoot, "go", "up-api")); !os.IsNotExist(err) {
		t.Fatalf("servergen must not scaffold local implementation for imported up-api")
	}

	// Assert Use Case 2: Consumer-generated Go & TS SDKs + types exist for imported up-api
	// using the consumer's Go module root and npm scope.
	sdkGoModPath := filepath.Join(consumerRoot, "schemas", "dist", "sdk", "go", "up-api", "go.mod")
	sdkGoMod, err := os.ReadFile(sdkGoModPath)
	if err != nil {
		t.Fatalf("expected consumer-generated Go SDK for imported up-api at %s: %v", sdkGoModPath, err)
	}
	if !strings.Contains(string(sdkGoMod), "module example.com/consumer/schemas/sdk/go/up-api") {
		t.Fatalf("Go SDK should use consumer's go_module_root, got:\n%s", string(sdkGoMod))
	}
	sdkPkgPath := filepath.Join(consumerRoot, "schemas", "dist", "sdk", "typescript", "up-api", "package.json")
	sdkPkg, err := os.ReadFile(sdkPkgPath)
	if err != nil {
		t.Fatalf("expected consumer-generated TS SDK for imported up-api at %s: %v", sdkPkgPath, err)
	}
	if !strings.Contains(string(sdkPkg), `"@consumer/up-api-sdk"`) {
		t.Fatalf("TS SDK should use consumer's npm_scope, got:\n%s", string(sdkPkg))
	}

	// Assert Use Case 3: ci/tasks.json installed with validated imported forge section.
	tasksJSONPath := filepath.Join(consumerRoot, "ci", "tasks.json")
	tasksBytes, err := os.ReadFile(tasksJSONPath)
	if err != nil {
		t.Fatalf("expected ci/tasks.json installed from consumer-tasks: %v", err)
	}
	var parsedTasks map[string]any
	if err := json.Unmarshal(tasksBytes, &parsedTasks); err != nil {
		t.Fatalf("parse ci/tasks.json: %v", err)
	}
	if !strings.Contains(string(tasksBytes), `"queue": "default"`) || !strings.Contains(string(tasksBytes), `"tier": "pr"`) {
		t.Fatalf("expected imported forge section data in ci/tasks.json, got:\n%s", string(tasksBytes))
	}

	// Verify lockfile exists and lists upstream.
	lf, err := imports.ReadLockFile(filepath.Join(consumerRoot, "schemas"))
	if err != nil {
		t.Fatalf("ReadLockFile: %v", err)
	}
	if _, ok := lf.Imports["upstream"]; !ok {
		t.Fatal("missing upstream entry in superschematic.lock")
	}
}

func TestCLIExportImportTypeScriptAuthoringAndCache(t *testing.T) {
	// Resolve the superschematic repo root so consumer tsconfig maps @superschematic/*
	// and superscalar to this checkout's authoring packages.
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	ssRoot := filepath.Dir(wd)

	mustWrite := func(root, rel, content string) {
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	runCmd := func(args ...string) string {
		cmd := New(Config{Name: "superschematic"})
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetArgs(args)
		if err := cmd.Execute(); err != nil {
			t.Fatalf("command %v failed: %v\noutput:\n%s", args, err, out.String())
		}
		return out.String()
	}

	// 1. Export upstream bundle.
	upRoot := t.TempDir()
	mustWrite(upRoot, "schemas/superschematic.toml", `
go_module_root = "example.com/upstream/schemas"
npm_scope = "@upstream"
`)
	mustWrite(upRoot, "schemas/services/up-db/schema.config.yaml", `
name: up-db
kind: DB
outputs:
  types:
    go: { enabled: true }
`)
	mustWrite(upRoot, "schemas/services/up-db/src/items.schema.yaml", `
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
`)
	mustWrite(upRoot, "schemas/services/up-api/schema.config.yaml", `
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
`)
	mustWrite(upRoot, "schemas/services/up-api/src/api.schema.yaml", `
name: up-api
kind: API
scalars:
  Identity.UUID:
    name: Identity.UUID
    languagePrimitive: string
types:
  UpConfig:
    name: UpConfig
    role: EmbeddedStruct
    envVars: true
    fields:
      - name: UP_ENV
        typeRef: { name: string }
        required: true
        default: "dev"
  ItemDTO:
    name: ItemDTO
    role: APIView
    fields:
      - name: id
        typeRef: { name: Identity.UUID }
        required: true
operationSets:
  - name: ItemsAPI
    operations:
      - name: getItem
        typeRef: { name: ItemDTO }
        required: true
        httpMethod: GET
        restPath: "items/{id}"
        public: true
        arguments:
          - name: id
            typeRef: { name: Identity.UUID }
            required: true
`)
	bundleTar := filepath.Join(t.TempDir(), "upstream.tar.gz")
	runCmd("export", filepath.Join(upRoot, "schemas", "services"), "--out", bundleTar, "--tag", "v1.0.0")

	// 2. Consumer repo authoring in TypeScript using materialized @upstream/* sentinels & .d.ts!
	consumerRoot := t.TempDir()
	mustWrite(consumerRoot, "schemas/superschematic.toml", `
go_module_root = "example.com/consumer/schemas"
npm_scope = "@consumer"

[imports.upstream]
path = "`+filepath.ToSlash(bundleTar)+`"
`)
	mustWrite(consumerRoot, "schemas/tsconfig.base.json", `{
  "extends": "./.superschematic/imports/tsconfig.imports.json",
  "compilerOptions": {
    "target": "ES2022",
    "module": "ESNext",
    "moduleResolution": "Bundler",
    "lib": ["ES2022"],
    "strict": true,
    "strictPropertyInitialization": false,
    "experimentalDecorators": true,
    "emitDecoratorMetadata": false,
    "esModuleInterop": true,
    "skipLibCheck": true,
    "noEmit": true,
    "baseUrl": ".",
    "paths": {
      "@superschematic/*": ["`+filepath.ToSlash(filepath.Join(ssRoot, "packages"))+`/*/src/index.ts"],
      "superscalar": ["`+filepath.ToSlash(filepath.Join(ssRoot, "third_party", "superscalar", "bindings", "typescript", "src", "index.ts"))+`"],
      "@upstream/*": ["./.superschematic/imports/upstream/services/*/src/index.ts"]
    }
  }
}`)
	mustWrite(consumerRoot, "schemas/services/ts-stack/tsconfig.json", `{
  "extends": "../../tsconfig.base.json",
  "include": ["schema.config.ts", "src/**/*.ts"]
}`)
	mustWrite(consumerRoot, "schemas/services/ts-stack/schema.config.ts", `
import { defineConfig, SchemaKind } from "@superschematic/schema-config";

export default defineConfig({
  name: "ts-stack",
  kind: SchemaKind.Stack,
  outputs: {},
});
`)
	mustWrite(consumerRoot, "schemas/services/ts-stack/src/stack.schema.ts", `
import { environment, stack } from "@superschematic/stack";
import { UpApi } from "@upstream/up-api";

@stack({ deploy: [UpApi] })
export abstract class TsApp {}

@environment({
  target: "local",
  settings: [
    {
      of: UpApi,
      env: { UP_ENV: "staging" },
    },
  ],
})
export abstract class Dev {}
`)

	// Sync imports (writes .superschematic/imports/upstream/... + tsconfig.imports.json).
	runCmd("import", "sync", filepath.Join(consumerRoot, "schemas"))

	// Build-all twice with --cache enabled to verify TypeScript Corsa type-checking + caching.
	cacheDir := filepath.Join(t.TempDir(), "cache")
	runCmd("build-all", filepath.Join(consumerRoot, "schemas", "services"), "--cache", "--cache-root", cacheDir)
	runCmd("build-all", filepath.Join(consumerRoot, "schemas", "services"), "--cache", "--cache-root", cacheDir)

	envPath := stack.EnvironmentPath(filepath.Join(consumerRoot, "schemas", "dist"), "ts-stack", "Dev")
	envData, err := os.ReadFile(envPath)
	if err != nil {
		t.Fatalf("read environment.json: %v", err)
	}
	if !strings.Contains(string(envData), `"staging"`) {
		t.Fatalf("expected UP_ENV=staging in resolved environment.json, got:\n%s", string(envData))
	}
}

func TestBuildSkipsUnreferencedImports(t *testing.T) {
	root := t.TempDir()
	mustWrite := func(rel, content string) {
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(strings.TrimLeft(content, "\n")), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// Declare an unreachable OCI import and an import-backed task section,
	// while the only service in the build is a plain General schema that
	// references neither.
	mustWrite("schemas/superschematic.toml", `
go_module_root = "example.com/local/schemas"
npm_scope = "@local"

[imports.unreachable]
oci = "oci://127.0.0.1:1/does/not/exist"
tag = "latest"

[tasks.sections.forge]
from = "unreachable"
`)
	mustWrite("schemas/services/plain-types/schema.config.yaml", `
name: plain-types
kind: General
outputs:
  types:
    go: { enabled: true }
`)
	mustWrite("schemas/services/plain-types/src/types.schema.yaml", `
name: plain-types
kind: General
types:
  Item:
    name: Item
    role: EmbeddedStruct
    fields:
      - name: id
        typeRef: { name: string }
        required: true
`)

	for _, args := range [][]string{
		{"build", filepath.Join(root, "schemas", "services", "plain-types")},
		{"build-all", filepath.Join(root, "schemas", "services")},
		{"check", filepath.Join(root, "schemas", "services", "plain-types")},
		{"check", filepath.Join(root, "schemas", "services")},
	} {
		cmd := New(Config{Name: "superschematic"})
		var buf bytes.Buffer
		cmd.SetOut(&buf)
		cmd.SetErr(&buf)
		cmd.SetArgs(args)
		if err := cmd.Execute(); err != nil {
			t.Fatalf("superschematic %v failed unexpectedly (should not resolve unreferenced import): %v\noutput:\n%s", args, err, buf.String())
		}
	}
}
