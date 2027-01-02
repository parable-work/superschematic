package buildcache

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/parable-work/superschematic/internal/buildplan"
	"github.com/parable-work/superschematic/internal/generator/naming"
	ir "github.com/parable-work/superschematic/ir"
)

// TestReachesListsTheServicesAKeyCovers: a service reaches those its config
// and its schema's references name, and what those reach, and a stack whose
// workflow builds the services root the other stacks too.
func TestReachesListsTheServicesAKeyCovers(t *testing.T) {
	tree := newReferenceTree(t)
	byName := map[string]buildplan.Service{}
	for _, service := range tree.services {
		byName[service.Name] = service
	}
	require.NoError(t, WriteSchemaReferences(tree.schemasRoot, "stack", []ir.ServiceRef{{Name: "shop-api", Kind: ir.SchemaKindAPI}}, nil))
	require.NoError(t, WriteSchemaReferences(tree.schemasRoot, "other", []ir.ServiceRef{{Name: "orders", Kind: ir.SchemaKindAPI}}, nil))
	reaches := func(name string) []string {
		return NewInputHasher(tree.services, Config{SchemasRoot: tree.schemasRoot}, naming.Naming{}).Reaches(byName[name])
	}
	assert.Equal(t, []string{"shop-db"}, reaches("shop-db"))
	assert.Equal(t, []string{"billing", "shop-api", "shop-db"}, reaches("shop-api"))
	assert.Equal(t, []string{"billing", "shop-api", "shop-db", "stack"}, reaches("stack"))

	for _, name := range []string{"stack", "other"} {
		byName[name].Config.Kind = ir.SchemaKindStack
	}
	assert.Equal(t, []string{"billing", "shop-api", "shop-db", "stack"}, reaches("stack"))
	byName["stack"].Config.Outputs = map[string]any{"ci": map[string]any{}}
	assert.Equal(t, []string{"billing", "orders", "other", "shop-api", "shop-db", "stack"}, reaches("stack"))
}

// TestOutsideFilesVisitsWhatAKeyReadsBesideTheServices: the sources a
// service's documents import, and its providers' packages without what a
// build or an install writes there.
func TestOutsideFilesVisitsWhatAKeyReadsBesideTheServices(t *testing.T) {
	tree := newReferenceTree(t)
	relay := filepath.Join(tree.repo, "providers", "sms-relay")
	vault := filepath.Join(tree.schemasRoot, "node_modules", "@example", "vault")
	shared := filepath.Join(tree.schemasRoot, "shared", "format.ts")
	for _, path := range []string{
		shared,
		filepath.Join(relay, "package.json"),
		filepath.Join(relay, "src", "index.ts"),
		filepath.Join(relay, "dist", "index.js"),
		filepath.Join(vault, "package.json"),
		filepath.Join(vault, "dist", "index.js"),
		filepath.Join(vault, "node_modules", "dep", "index.js"),
	} {
		writeFile(t, path, "{}")
	}
	for _, service := range tree.services {
		if service.Name == "orders" {
			service.Config.Providers = []string{"../../../providers/sms-relay", "@example/vault", "@example/missing"}
			require.NoError(t, WriteAuthoringImports(tree.schemasRoot, "orders", service.Dir, []string{shared}, true))
		}
	}
	visited := func(name string) []string {
		var files []string
		NewInputHasher(tree.services, Config{SchemasRoot: tree.schemasRoot}, naming.Naming{}).OutsideFiles(name, func(path string, _ os.FileInfo) {
			files = append(files, path)
		})
		return files
	}
	real := func(path string) string {
		resolved, err := filepath.EvalSymlinks(path)
		require.NoError(t, err)
		return resolved
	}
	assert.Equal(t, []string{
		shared,
		real(filepath.Join(relay, "package.json")),
		real(filepath.Join(relay, "src", "index.ts")),
		real(filepath.Join(vault, "dist", "index.js")),
		real(filepath.Join(vault, "package.json")),
	}, visited("orders"))
	assert.Empty(t, visited("shop-api"))
}

// TestSharedInputsAreWhatEveryKeyCovers: an edit to one of the files every
// service reads changes the digest SharedInputs gives of it and no other, and
// a hasher holds the digests its keys cover.
func TestSharedInputsAreWhatEveryKeyCovers(t *testing.T) {
	tree := newReferenceTree(t)
	names := naming.Naming{}
	names.Cache.Inputs = []string{"perms.json", "deploy/regions.json"}
	paths := []string{
		filepath.Join(tree.repo, "perms.json"),
		filepath.Join(tree.repo, "deploy", "regions.json"),
		filepath.Join(tree.schemasRoot, "package.json"),
		filepath.Join(tree.schemasRoot, "bun.lock"),
	}
	before := SharedInputs(tree.schemasRoot, names)
	assert.Len(t, before, len(paths))
	hasher := NewInputHasher(tree.services, Config{SchemasRoot: tree.schemasRoot}, names)
	hash := hasher.HashAll(tree.services)["orders"]
	for _, path := range paths {
		writeFile(t, path, `{"edited": true}`)
		after := SharedInputs(tree.schemasRoot, names)
		for _, other := range paths {
			assert.Equal(t, other != path, before[other] == after[other], "%s after an edit to %s", other, path)
		}
		edited := NewInputHasher(tree.services, Config{SchemasRoot: tree.schemasRoot}, names)
		assert.Equal(t, after, edited.SharedInputs())
		next := edited.HashAll(tree.services)["orders"]
		assert.NotEqual(t, hash, next, path)
		before, hash = after, next
	}
}
