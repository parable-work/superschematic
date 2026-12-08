package buildcache

import (
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/parable-work/superschematic/internal/buildplan"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/loader/schemaconfig"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

func writeFile(t *testing.T, path string, contents string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(contents), 0o644))
}

func TestTreeDigestDeterministicAndSkipsArtifacts(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "a.txt"), "one")
	writeFile(t, filepath.Join(root, "sub", "b.txt"), "two")

	first := TreeDigest(root)
	assert.Equal(t, first, TreeDigest(root))

	writeFile(t, filepath.Join(root, "node_modules", "dep.js"), "junk")
	writeFile(t, filepath.Join(root, "dist", "out.js"), "junk")
	assert.Equal(t, first, TreeDigest(root))

	writeFile(t, filepath.Join(root, "a.txt"), "changed")
	assert.NotEqual(t, first, TreeDigest(root))
}

func TestStoreRestoreRoundTrip(t *testing.T) {
	base := t.TempDir()
	repoA := filepath.Join(base, "repo-a")
	repoB := filepath.Join(base, "repo-b")
	cacheRoot := filepath.Join(base, "cache")
	rel := filepath.ToSlash(filepath.Join("schemas", "dist", "types", "typescript", "demo"))
	out := filepath.Join(repoA, filepath.FromSlash(rel))

	writeFile(t, filepath.Join(out, "src", "index.ts"), "export const x = 1;")
	writeFile(t, filepath.Join(out, "node_modules", "dep", "index.js"), "module.exports=1")
	writeFile(t, filepath.Join(out, "Cargo.toml"), "[package]")
	writeFile(t, filepath.Join(out, "target", "debug", "junk.o"), "binary")
	require.NoError(t, os.Symlink(filepath.Join(repoA, "vendor", "scalars"), filepath.Join(out, "node_modules", "linked-pkg")))
	require.NoError(t, os.Symlink("../dep/index.js", filepath.Join(out, "node_modules", "rel-link")))

	require.NoError(t, StoreEntry(cacheRoot, "schemas", "demo", stringsOf("f", 64), repoA, []string{rel}, "", ""))
	entry := FindEntry(cacheRoot, "schemas", "demo", stringsOf("f", 64))
	require.NotEmpty(t, entry)
	assert.NoDirExists(t, filepath.Join(entry, "outputs", "0", "target"))
	assert.True(t, sameInode(t, filepath.Join(out, "node_modules", "dep", "index.js"), filepath.Join(entry, "outputs", "0", "node_modules", "dep", "index.js")))

	_, err := RestoreEntry(entry, repoB)
	require.NoError(t, err)
	restored := filepath.Join(repoB, filepath.FromSlash(rel))
	assert.Equal(t, "export const x = 1;", mustRead(t, filepath.Join(restored, "src", "index.ts")))
	assert.Equal(t, filepath.Join(repoB, "vendor", "scalars"), mustReadlink(t, filepath.Join(restored, "node_modules", "linked-pkg")))
	assert.Equal(t, "../dep/index.js", mustReadlink(t, filepath.Join(restored, "node_modules", "rel-link")))
	assert.NoDirExists(t, filepath.Join(restored, "target"))
}

func TestRestoreRejectsDamagedEntry(t *testing.T) {
	base := t.TempDir()
	repo := filepath.Join(base, "repo")
	cacheRoot := filepath.Join(base, "cache")
	rel := filepath.ToSlash(filepath.Join("schemas", "dist", "types", "go", "demo"))
	writeFile(t, filepath.Join(repo, filepath.FromSlash(rel), "types.go"), "package demo")

	require.NoError(t, StoreEntry(cacheRoot, "schemas", "demo", stringsOf("a", 64), repo, []string{rel}, "", ""))
	entry := FindEntry(cacheRoot, "schemas", "demo", stringsOf("a", 64))
	require.NotEmpty(t, entry)
	require.NoError(t, os.Remove(filepath.Join(entry, "outputs", "0", "types.go")))

	_, err := RestoreEntry(entry, filepath.Join(base, "other-repo"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "damaged")
}

func TestComputeInputHashesPropagatesDependencyChanges(t *testing.T) {
	repo := t.TempDir()
	writeFile(t, filepath.Join(repo, "vendor", "scalars", "permissions.yml"), "{}")
	writeFile(t, filepath.Join(repo, "schemas", "package.json"), "{}")
	writeFile(t, filepath.Join(repo, "schemas", "bun.lock"), "")

	baseDir := filepath.Join(repo, "schemas", "services", "base")
	leafDir := filepath.Join(repo, "schemas", "services", "leaf")
	otherDir := filepath.Join(repo, "schemas", "services", "other")
	writeFile(t, filepath.Join(baseDir, "src", "base.schema.ts"), "export class Base {}")
	writeFile(t, filepath.Join(leafDir, "src", "leaf.schema.ts"), "export class Leaf {}")
	writeFile(t, filepath.Join(otherDir, "src", "other.schema.ts"), "export class Other {}")

	services := []buildplan.Service{
		{Name: "base", Dir: baseDir, Config: &schemaconfig.SchemaConfig{Name: "base", Kind: ir.SchemaKindGeneral}},
		{Name: "other", Dir: otherDir, Config: &schemaconfig.SchemaConfig{Name: "other", Kind: ir.SchemaKindGeneral}},
		{
			Name: "leaf",
			Dir:  leafDir,
			Config: &schemaconfig.SchemaConfig{
				Name:         "leaf",
				Kind:         ir.SchemaKindGeneral,
				Dependencies: []schemaconfig.ServiceDependency{{Name: "base", Kind: ir.SchemaKindGeneral}},
			},
		},
	}

	before, err := ComputeInputHashes(services, repo, naming.Naming{})
	require.NoError(t, err)
	writeFile(t, filepath.Join(baseDir, "src", "base.schema.ts"), "export class Base2 {}")
	after, err := ComputeInputHashes(services, repo, naming.Naming{})
	require.NoError(t, err)

	assert.NotEqual(t, before["base"], after["base"])
	assert.NotEqual(t, before["leaf"], after["leaf"])
	assert.Equal(t, before["other"], after["other"])
}

// TestComputeInputHashesFollowAuthDBDependencies changes a dependency of an
// API's authDb that the API does not declare: the API go.mod requires the Go
// types modules the authDb's ORM reaches, so its key must change too.
func TestComputeInputHashesFollowAuthDBDependencies(t *testing.T) {
	repo := t.TempDir()
	writeFile(t, filepath.Join(repo, "schemas", "package.json"), "{}")
	writeFile(t, filepath.Join(repo, "schemas", "bun.lock"), "")

	commonDir := filepath.Join(repo, "schemas", "services", "common")
	dbDir := filepath.Join(repo, "schemas", "services", "db")
	apiDir := filepath.Join(repo, "schemas", "services", "api")
	writeFile(t, filepath.Join(commonDir, "src", "common.schema.ts"), "export type Address = {}")
	writeFile(t, filepath.Join(dbDir, "src", "db.schema.ts"), "export class Order {}")
	writeFile(t, filepath.Join(apiDir, "src", "api.schema.ts"), "export class Status {}")

	services := []buildplan.Service{
		{Name: "common", Dir: commonDir, Config: &schemaconfig.SchemaConfig{Name: "common", Kind: ir.SchemaKindGeneral}},
		{
			Name: "db",
			Dir:  dbDir,
			Config: &schemaconfig.SchemaConfig{
				Name:         "db",
				Kind:         ir.SchemaKindDB,
				Dependencies: []schemaconfig.ServiceDependency{{Name: "common", Kind: ir.SchemaKindGeneral}},
			},
		},
		{Name: "api", Dir: apiDir, Config: &schemaconfig.SchemaConfig{Name: "api", Kind: ir.SchemaKindAPI, Public: true, AuthDB: "db"}},
	}

	before, err := ComputeInputHashes(services, repo, naming.Naming{})
	require.NoError(t, err)
	writeFile(t, filepath.Join(commonDir, "src", "common.schema.ts"), "export type Address = { city: string }")
	after, err := ComputeInputHashes(services, repo, naming.Naming{})
	require.NoError(t, err)

	assert.NotEqual(t, before["db"], after["db"])
	assert.NotEqual(t, before["api"], after["api"])
}

// TestStackKeyIsItsCheckouts: a stack resolves each local environment for
// the checkout it builds in, so two checkouts of one tree share an API's
// key but not the stack's, and one checkout keeps its stack's key from
// build to build, through a link to it too.
func TestStackKeyIsItsCheckouts(t *testing.T) {
	checkout := func(repo string) []buildplan.Service {
		writeFile(t, filepath.Join(repo, "schemas", "package.json"), "{}")
		var services []buildplan.Service
		for name, kind := range map[string]ir.SchemaKind{"shop-api": ir.SchemaKindAPI, "shop-stack": ir.SchemaKindStack} {
			dir := filepath.Join(repo, "schemas", "services", name)
			writeFile(t, filepath.Join(dir, "src", name+".schema.ts"), "export class Service {}")
			services = append(services, buildplan.Service{Name: name, Dir: dir, Config: &schemaconfig.SchemaConfig{Name: name, Kind: kind}})
		}
		return services
	}
	one, two := t.TempDir(), t.TempDir()
	first, err := ComputeInputHashes(checkout(one), one, naming.Naming{})
	require.NoError(t, err)
	second, err := ComputeInputHashes(checkout(two), two, naming.Naming{})
	require.NoError(t, err)
	assert.Equal(t, first["shop-api"], second["shop-api"], "an API's entry serves every checkout")
	assert.NotEqual(t, first["shop-stack"], second["shop-stack"], "a stack's entry is its checkout's")

	again, err := ComputeInputHashes(checkout(one), one, naming.Naming{})
	require.NoError(t, err)
	assert.Equal(t, first["shop-stack"], again["shop-stack"])
	link := filepath.Join(t.TempDir(), "link")
	require.NoError(t, os.Symlink(one, link))
	linked, err := ComputeInputHashes(checkout(link), link, naming.Naming{})
	require.NoError(t, err)
	assert.Equal(t, first["shop-stack"], linked["shop-stack"], "a link to a checkout is that checkout")
}

// TestACIStacksKeyIsTheRootsStacks: the workflow of a stack with CI runs
// the binary the apps of every stack of the services root choose (D78),
// so a change to another stack, or to an API it deploys, which the
// references depfile its last build wrote names, changes the CI stack's
// key, and not the key of a stack without CI.
func TestACIStacksKeyIsTheRootsStacks(t *testing.T) {
	repo := t.TempDir()
	writeFile(t, filepath.Join(repo, "schemas", "package.json"), "{}")
	services := func() []buildplan.Service {
		var out []buildplan.Service
		for _, s := range []struct {
			name    string
			kind    ir.SchemaKind
			outputs map[string]any
		}{
			{"shop-stock", ir.SchemaKindAPI, nil},
			{"shop-stack", ir.SchemaKindStack, nil},
			{"storefront-stack", ir.SchemaKindStack, map[string]any{"ci": map[string]any{"github": map[string]any{}}}},
			{"wishlist-stack", ir.SchemaKindStack, nil},
		} {
			dir := filepath.Join(repo, "schemas", "services", s.name)
			out = append(out, buildplan.Service{Name: s.name, Dir: dir, Config: &schemaconfig.SchemaConfig{Name: s.name, Kind: s.kind, Outputs: s.outputs}})
		}
		return out
	}
	source := func(name, file string) string {
		return filepath.Join(repo, "schemas", "services", name, "src", file)
	}
	writeFile(t, source("shop-stock", "apps.schema.ts"), "export class Stock {}")
	writeFile(t, source("shop-stack", "stack.schema.ts"), "export class Shop {}")
	writeFile(t, source("storefront-stack", "stack.schema.ts"), "export class Storefront {}")
	writeFile(t, source("wishlist-stack", "stack.schema.ts"), "export class Wishlist {}")
	require.NoError(t, WriteSchemaReferences(filepath.Join(repo, "schemas"), "shop-stack", []ir.ServiceRef{{Name: "shop-stock", Kind: ir.SchemaKindAPI}}, nil))

	hashes := func() map[string]string {
		got, err := ComputeInputHashes(services(), repo, naming.Naming{})
		require.NoError(t, err)
		return got
	}
	before := hashes()
	writeFile(t, source("shop-stock", "apps.schema.ts"), "@app({ extensions: [\"topcoat\"] }) export class Backoffice {}")
	after := hashes()
	assert.NotEqual(t, before["storefront-stack"], after["storefront-stack"], "an app of another stack's API leaves the CI stack's key")
	assert.Equal(t, before["wishlist-stack"], after["wishlist-stack"], "a stack without CI keys on the root's other stacks")

	writeFile(t, source("wishlist-stack", "stack.schema.ts"), "export class Wishlist { other = 1 }")
	again := hashes()
	assert.NotEqual(t, after["storefront-stack"], again["storefront-stack"], "a change to another stack leaves the CI stack's key")
	assert.Equal(t, after["shop-stack"], again["shop-stack"], "a stack without CI keys on the root's other stacks")
}

// TestCallsJoinTheKey: a caller's generated Deps imports each callee's
// SDK, so a change to a callee changes the caller's key; two APIs that
// call each other hash without a cycle, and a callee's key does not follow
// its callers.
func TestCallsJoinTheKey(t *testing.T) {
	repo := t.TempDir()
	writeFile(t, filepath.Join(repo, "schemas", "package.json"), "{}")
	writeFile(t, filepath.Join(repo, "schemas", "bun.lock"), "")

	dir := func(name string) string { return filepath.Join(repo, "schemas", "services", name) }
	for _, name := range []string{"orders", "catalog", "audit"} {
		writeFile(t, filepath.Join(dir(name), "src", name+".schema.ts"), "export class "+name+" {}")
	}
	api := func(name string, calls ...string) buildplan.Service {
		cfg := &schemaconfig.SchemaConfig{Name: name, Kind: ir.SchemaKindAPI}
		for _, call := range calls {
			cfg.Calls = append(cfg.Calls, schemaconfig.ServiceDependency{Name: call, Kind: ir.SchemaKindAPI})
		}
		return buildplan.Service{Name: name, Dir: dir(name), Config: cfg}
	}
	// orders and catalog call each other; audit calls orders.
	services := []buildplan.Service{api("audit", "orders"), api("catalog", "orders"), api("orders", "catalog")}

	before, err := ComputeInputHashes(services, repo, naming.Naming{})
	require.NoError(t, err)
	writeFile(t, filepath.Join(dir("catalog"), "src", "catalog.schema.ts"), "export class catalog2 {}")
	after, err := ComputeInputHashes(services, repo, naming.Naming{})
	require.NoError(t, err)
	assert.NotEqual(t, before["catalog"], after["catalog"])
	assert.NotEqual(t, before["orders"], after["orders"], "orders calls catalog")
	assert.Equal(t, before["audit"], after["audit"], "audit calls orders, whose SDK does not change with catalog")

	hasher := NewInputHasher(services, repo, naming.Naming{})
	keys := hasher.HashAll(services)
	assert.Equal(t, keys["orders"], hasher.Recompute(services[2]), "Recompute after a build that wrote nothing agrees with HashAll")
}

func TestAuthoringImportsInvalidateInputHash(t *testing.T) {
	repo := t.TempDir()
	writeFile(t, filepath.Join(repo, "vendor", "scalars", "permissions.yml"), "{}")
	writeFile(t, filepath.Join(repo, "schemas", "package.json"), "{}")
	writeFile(t, filepath.Join(repo, "schemas", "bun.lock"), "")

	envDir := filepath.Join(repo, "schemas", "services", "env")
	modelDir := filepath.Join(repo, "schemas", "services", "model")
	writeFile(t, filepath.Join(envDir, "deploy.values.ts"), "export default {}")
	modelFile := filepath.Join(modelDir, "workloads.ts")
	writeFile(t, modelFile, "export const a = 1")
	ownFile := filepath.Join(envDir, "helper.ts")
	writeFile(t, ownFile, "export const b = 2")
	outsideFile := filepath.Join(repo, "packages", "deploy", "index.ts")
	writeFile(t, outsideFile, "export const c = 3")

	services := []buildplan.Service{
		{Name: "env", Dir: envDir, Config: &schemaconfig.SchemaConfig{Name: "env", Kind: ir.SchemaKindGeneral}},
	}
	schemasRoot := filepath.Join(repo, "schemas")

	// The depfile records only schemas files outside the service
	// directory: the service's own files and the tool are covered
	// by the service and toolchain digests.
	require.NoError(t, WriteAuthoringImports(schemasRoot, "env", envDir, []string{modelFile, ownFile, outsideFile}, true))
	assert.Equal(t, []string{"schemas/services/model/workloads.ts"}, ReadAuthoringImports(repo, "env"))

	before, err := ComputeInputHashes(services, repo, naming.Naming{})
	require.NoError(t, err)
	writeFile(t, modelFile, "export const a = 2")
	after, err := ComputeInputHashes(services, repo, naming.Naming{})
	require.NoError(t, err)
	assert.NotEqual(t, before["env"], after["env"], "editing a recorded authoring import must invalidate the hash")

	// A schema without deploy documents removes its stale depfile, and the
	// hash returns to the import-free form.
	require.NoError(t, WriteAuthoringImports(schemasRoot, "env", envDir, nil, false))
	assert.Nil(t, ReadAuthoringImports(repo, "env"))
	writeFile(t, modelFile, "export const a = 3")
	first, err := ComputeInputHashes(services, repo, naming.Naming{})
	require.NoError(t, err)
	writeFile(t, modelFile, "export const a = 4")
	second, err := ComputeInputHashes(services, repo, naming.Naming{})
	require.NoError(t, err)
	assert.Equal(t, first["env"], second["env"], "without a depfile, model edits must not affect the hash")
}

// TestComputeInputHashesFollowNaming: the resolved naming is part of the key,
// so a build under --naming X cannot reuse an entry built under the defaults.
// A zero Naming and an explicit Default() hash alike: a missing
// superschematic.toml and one that spells out the defaults are the same
// build.
func TestComputeInputHashesFollowNaming(t *testing.T) {
	repo := t.TempDir()
	svcDir := filepath.Join(repo, "schemas", "services", "svc")
	writeFile(t, filepath.Join(svcDir, "src", "svc.schema.ts"), "export class Svc {}")
	services := []buildplan.Service{
		{Name: "svc", Dir: svcDir, Config: &schemaconfig.SchemaConfig{Name: "svc", Kind: ir.SchemaKindGeneral}},
	}

	zero, err := ComputeInputHashes(services, repo, naming.Naming{})
	require.NoError(t, err)
	defaults, err := ComputeInputHashes(services, repo, naming.Default())
	require.NoError(t, err)
	assert.Equal(t, zero["svc"], defaults["svc"], "zero and explicit default naming must hash alike")

	acme, err := ComputeInputHashes(services, repo, naming.Naming{NpmScope: "@acme"})
	require.NoError(t, err)
	assert.NotEqual(t, zero["svc"], acme["svc"], "a different npm scope must change the key")

	tagged, err := ComputeInputHashes(services, repo, naming.Naming{ScalarJSDocTag: "scalar"})
	require.NoError(t, err)
	assert.NotEqual(t, zero["svc"], tagged["svc"], "a scalar JSDoc tag changes types.ts and must change the key")

	withExt, err := ComputeInputHashes(services, repo, naming.Naming{Extensions: map[string]map[string]any{"acme": {"k": "v"}}})
	require.NoError(t, err)
	assert.NotEqual(t, zero["svc"], withExt["svc"], "extension tables reach generators through the registry and must change the key")

	withCopy, err := ComputeInputHashes(services, repo, naming.Naming{Deps: naming.DepsConfig{Copy: "schemas/deps.json"}})
	require.NoError(t, err)
	assert.Equal(t, zero["svc"], withCopy["svc"], "[deps] copy is written after the build and must not change the key")
}

// TestTheKeyCoversTheNamingKeysItsKindReads: with the registry, a
// service's key covers the keys of the naming file a build of its kind
// reads (D203). An edit to a key its kind leaves out keeps the key; an
// edit to one it reads moves it, as it moves the key of every kind that
// reads it. A kind the registry cannot bound keys on the whole naming,
// as a hasher with no registry does, and the files [cache] inputs names
// enter every key whatever keys the kind reads.
func TestTheKeyCoversTheNamingKeysItsKindReads(t *testing.T) {
	repo := t.TempDir()
	service := func(name string, kind ir.SchemaKind) buildplan.Service {
		dir := filepath.Join(repo, "schemas", "services", name)
		writeFile(t, filepath.Join(dir, "src", name+".schema.yaml"), "name: "+name+"\n")
		return buildplan.Service{Name: name, Dir: dir, Config: &schemaconfig.SchemaConfig{Name: name, Kind: kind}}
	}
	services := []buildplan.Service{
		service("shop-db", ir.SchemaKindDB),
		service("shop-media", ir.SchemaKindBucket),
		service("shop-api", ir.SchemaKindAPI),
		service("shop-other", ir.SchemaKind("Other")),
	}
	reg := registry.New(naming.Default())
	hash := func(names naming.Naming, reg *registry.Registry) map[string]string {
		t.Helper()
		return NewInputHasher(services, repo, names).WithRegistry(reg).HashAll(services)
	}
	base := hash(naming.Default(), reg)

	edited := naming.Default()
	edited.GoAPI.ValidationErrorCode = "invalid"
	got := hash(edited, reg)
	assert.Equal(t, base["shop-db"], got["shop-db"], "a DB's build reads no [go_api]")
	assert.Equal(t, base["shop-media"], got["shop-media"], "a bucket's build reads no [go_api]")
	assert.NotEqual(t, base["shop-api"], got["shop-api"], "an API's build reads [go_api]")
	assert.NotEqual(t, base["shop-other"], got["shop-other"], "a kind the registry cannot bound reads every key")

	edited = naming.Default()
	edited.Cache.Root = filepath.Join(repo, "elsewhere")
	got = hash(edited, reg)
	for _, name := range []string{"shop-db", "shop-media", "shop-api"} {
		assert.Equal(t, base[name], got[name], "where the cache sits is no key a build of %s reads", name)
	}

	edited = naming.Default()
	edited.NpmScope = "@acme"
	got = hash(edited, reg)
	assert.NotEqual(t, base["shop-db"], got["shop-db"], "a DB's build reads npm_scope")
	assert.NotEqual(t, base["shop-api"], got["shop-api"], "an API's build reads npm_scope")
	assert.Equal(t, base["shop-media"], got["shop-media"], "a bucket's build reads no npm_scope")

	edited = naming.Default()
	edited.AuthProvider = "other"
	got = hash(edited, reg)
	assert.NotEqual(t, base["shop-media"], got["shop-media"], "every build reads auth_provider")

	edited = naming.Default()
	edited.GoAPI.ValidationErrorCode = "invalid"
	none, moved := hash(naming.Default(), nil), hash(edited, nil)
	assert.NotEqual(t, none["shop-db"], moved["shop-db"], "with no registry, every key enters every key")

	writeFile(t, filepath.Join(repo, "permissions.yml"), "roles: []\n")
	declared := naming.Default()
	declared.Cache.Inputs = []string{"permissions.yml"}
	before := hash(declared, reg)
	writeFile(t, filepath.Join(repo, "permissions.yml"), "roles: [admin]\n")
	after := hash(declared, reg)
	assert.NotEqual(t, before["shop-media"], after["shop-media"], "a file [cache] inputs names enters every key")
}

// [cache] inputs are the only way a file outside the schema tree reaches the
// key: with none declared, permissions.yml edits do not invalidate; with the
// path declared, they do, and so does declaring the path itself.
func TestComputeInputHashesFollowCacheInputs(t *testing.T) {
	repo := t.TempDir()
	perms := filepath.Join(repo, "vendor", "scalars", "permissions.yml")
	writeFile(t, perms, "a: 1")
	svcDir := filepath.Join(repo, "schemas", "services", "svc")
	writeFile(t, filepath.Join(svcDir, "src", "svc.schema.ts"), "export class Svc {}")
	services := []buildplan.Service{
		{Name: "svc", Dir: svcDir, Config: &schemaconfig.SchemaConfig{Name: "svc", Kind: ir.SchemaKindGeneral}},
	}
	declared := naming.Naming{Cache: naming.CacheConfig{Inputs: []string{"vendor/scalars/permissions.yml"}}}

	plain, err := ComputeInputHashes(services, repo, naming.Naming{})
	require.NoError(t, err)
	withInput, err := ComputeInputHashes(services, repo, declared)
	require.NoError(t, err)
	assert.NotEqual(t, plain["svc"], withInput["svc"], "declaring an input must change the key")

	writeFile(t, perms, "a: 2")
	plainAfter, err := ComputeInputHashes(services, repo, naming.Naming{})
	require.NoError(t, err)
	withInputAfter, err := ComputeInputHashes(services, repo, declared)
	require.NoError(t, err)
	assert.Equal(t, plain["svc"], plainAfter["svc"], "an undeclared file must not affect the key")
	assert.NotEqual(t, withInput["svc"], withInputAfter["svc"], "editing a declared input must invalidate the key")

	require.NoError(t, os.Remove(perms))
	missing, err := ComputeInputHashes(services, repo, declared)
	require.NoError(t, err)
	assert.NotEqual(t, withInputAfter["svc"], missing["svc"], "a missing declared input hashes as missing, not as its last contents")
}

// useExecutable makes path the running executable ToolDigest hashes, and
// clears any SetToolDigest pin, for the rest of the test.
func useExecutable(t *testing.T, path string) {
	t.Helper()
	savedExecutable, savedOverride := executable, toolDigestOverride
	t.Cleanup(func() {
		executable, toolDigestOverride = savedExecutable, savedOverride
		toolDigestOnce, toolDigestValue = sync.Once{}, ""
	})
	executable = func() (string, error) { return path, nil }
	toolDigestOverride = ""
	toolDigestOnce, toolDigestValue = sync.Once{}, ""
}

// TestSetToolDigestReplacesExecutableHash: a distribution that pins the tool
// digest shares keys across executables that differ byte for byte (two
// builds from different checkout paths); different digests never share; and
// without a pin the key follows the executable, as it always has.
func TestSetToolDigestReplacesExecutableHash(t *testing.T) {
	repo := t.TempDir()
	svcDir := filepath.Join(repo, "schemas", "services", "svc")
	writeFile(t, filepath.Join(svcDir, "src", "svc.schema.ts"), "export class Svc {}")
	services := []buildplan.Service{
		{Name: "svc", Dir: svcDir, Config: &schemaconfig.SchemaConfig{Name: "svc", Kind: ir.SchemaKindGeneral}},
	}
	exeA := filepath.Join(t.TempDir(), "checkout-a", "superschematic")
	exeB := filepath.Join(t.TempDir(), "checkout-b", "superschematic")
	writeFile(t, exeA, "binary built in checkout a")
	writeFile(t, exeB, "binary built in checkout b")

	key := func(exe, digest string) string {
		t.Helper()
		useExecutable(t, exe)
		SetToolDigest(digest)
		hashes, err := ComputeInputHashes(services, repo, naming.Naming{})
		require.NoError(t, err)
		return hashes["svc"]
	}

	sumA, err := fileSHA256(exeA)
	require.NoError(t, err)
	useExecutable(t, exeA)
	assert.Equal(t, sumA, ToolDigest(), "without a pin the tool digest is the executable's hash")
	SetToolDigest("sources-1")
	assert.Equal(t, "sources-1", ToolDigest())
	SetToolDigest("")
	assert.Equal(t, sumA, ToolDigest(), "an empty pin restores the executable's hash")

	assert.Equal(t, key(exeA, ""), key(exeA, ""), "the same executable keeps its keys")
	assert.NotEqual(t, key(exeA, ""), key(exeB, ""), "without a pin a different executable changes the key")
	assert.Equal(t, key(exeA, "sources-1"), key(exeB, "sources-1"), "the same pinned digest shares keys across executables")
	assert.NotEqual(t, key(exeA, "sources-1"), key(exeA, "sources-2"), "a different pinned digest changes the key")
	assert.NotEqual(t, key(exeA, "sources-1"), key(exeA, ""), "a pinned digest and the executable hash never share keys")

	// The pin replaces only the tool component: naming and inputs still
	// reach the key.
	useExecutable(t, exeA)
	SetToolDigest("sources-1")
	plain, err := ComputeInputHashes(services, repo, naming.Naming{})
	require.NoError(t, err)
	scoped, err := ComputeInputHashes(services, repo, naming.Naming{NpmScope: "@acme"})
	require.NoError(t, err)
	assert.NotEqual(t, plain["svc"], scoped["svc"], "naming still changes a pinned key")
	writeFile(t, filepath.Join(svcDir, "src", "svc.schema.ts"), "export class Svc2 {}")
	edited, err := ComputeInputHashes(services, repo, naming.Naming{})
	require.NoError(t, err)
	assert.NotEqual(t, plain["svc"], edited["svc"], "a schema edit still changes a pinned key")
}

func TestDefaultRootPrecedence(t *testing.T) {
	t.Setenv("SUPERSCHEMATIC_BUILD_CACHE_DIR", "")
	t.Setenv("XDG_CACHE_HOME", filepath.Join(t.TempDir(), "xdg"))

	xdg := DefaultRoot("")
	assert.Equal(t, filepath.Join(os.Getenv("XDG_CACHE_HOME"), "superschematic", "build", CacheFormat), xdg)

	configured := DefaultRoot("~/schema-cache")
	home, err := os.UserHomeDir()
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(home, "schema-cache", CacheFormat), configured, "[cache] root wins over XDG and expands ~")

	t.Setenv("SUPERSCHEMATIC_BUILD_CACHE_DIR", filepath.Join(t.TempDir(), "env"))
	assert.Equal(t, filepath.Join(os.Getenv("SUPERSCHEMATIC_BUILD_CACHE_DIR"), CacheFormat), DefaultRoot("~/schema-cache"), "the environment wins over [cache] root")
}

func stringsOf(value string, count int) string {
	result := ""
	for i := 0; i < count; i++ {
		result += value
	}
	return result
}

func mustRead(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	return string(data)
}

func mustReadlink(t *testing.T, path string) string {
	t.Helper()
	target, err := os.Readlink(path)
	require.NoError(t, err)
	return target
}

func sameInode(t *testing.T, a string, b string) bool {
	t.Helper()
	aInfo, err := os.Stat(a)
	require.NoError(t, err)
	bInfo, err := os.Stat(b)
	require.NoError(t, err)
	return os.SameFile(aInfo, bInfo)
}
