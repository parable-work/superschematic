package buildcache

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/parable-work/superschematic/internal/buildplan"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/loader/schemaconfig"
	ir "github.com/parable-work/superschematic/ir"
)

func TestStoreRestorePreservesProjectionsLock(t *testing.T) {
	base := t.TempDir()
	repoA := filepath.Join(base, "repo-a")
	repoB := filepath.Join(base, "repo-b")
	cacheRoot := filepath.Join(base, "cache")

	outRel := filepath.ToSlash(filepath.Join("schemas", "dist", "sql", "ledger-db"))
	writeFile(t, filepath.Join(repoA, filepath.FromSlash(outRel), "create.sql"), "CREATE TABLE t (id INT);")

	// Use a service directory name different from the service name to verify
	// the manifest records the actual repo-relative service path.
	serviceDirA := filepath.Join(repoA, "schemas", "services", "ledger-db-dir")
	lockContent := "{\n  \"version\": 1,\n  \"migrations\": [\n    {\n      \"migration\": \"20261027000000\",\n      \"projection\": \"LineListEntry\",\n      \"hash\": \"sha256:abcd\"\n    }\n  ]\n}\n"
	lockPathA := filepath.Join(serviceDirA, ProjectionsLockFile)
	writeFile(t, lockPathA, lockContent)

	// Confirm projections.lock stays included in TreeDigest(service.Dir).
	beforeEdit := TreeDigest(serviceDirA)
	writeFile(t, lockPathA, lockContent+" ")
	assert.NotEqual(t, beforeEdit, TreeDigest(serviceDirA), "editing projections.lock must change TreeDigest")
	writeFile(t, lockPathA, lockContent)

	inputHash := stringsOf("1", 64)
	require.NoError(t, StoreEntry(cacheRoot, "schemas", "ledger-db", inputHash, filepath.Join(repoA, "schemas"), []string{outRel}, beforeEdit, serviceDirA))

	entry := FindEntry(cacheRoot, "schemas", "ledger-db", inputHash)
	require.NotEmpty(t, entry)
	assert.FileExists(t, filepath.Join(entry, ProjectionsLockFile))

	var m manifest
	require.NoError(t, json.Unmarshal([]byte(mustRead(t, filepath.Join(entry, "manifest.json"))), &m))
	require.NotNil(t, m.ProjectionsLock)
	assert.Equal(t, "schemas/services/ledger-db-dir/projections.lock", m.ProjectionsLock.Rel)
	assert.Len(t, m.ProjectionsLock.SHA256, 64)

	lockPathB := filepath.Join(repoB, "schemas", "services", "ledger-db-dir", ProjectionsLockFile)
	assert.NoFileExists(t, lockPathB)

	restored, err := RestoreEntry(entry, filepath.Join(repoB, "schemas"))
	require.NoError(t, err)
	assert.Equal(t, []string{outRel}, restored)
	assert.Equal(t, "CREATE TABLE t (id INT);", mustRead(t, filepath.Join(repoB, filepath.FromSlash(outRel), "create.sql")))
	assert.Equal(t, lockContent, mustRead(t, lockPathB))
	info, err := os.Stat(lockPathB)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o644), info.Mode().Perm())
}

func TestRestoreLeavesExistingProjectionsLockUntouchedWhenEntryHasNone(t *testing.T) {
	base := t.TempDir()
	repoA := filepath.Join(base, "repo-a")
	repoB := filepath.Join(base, "repo-b")
	cacheRoot := filepath.Join(base, "cache")

	outRel := filepath.ToSlash(filepath.Join("schemas", "dist", "sql", "demo-db"))
	writeFile(t, filepath.Join(repoA, filepath.FromSlash(outRel), "create.sql"), "CREATE TABLE t (id INT);")

	// Case 1: older cache entry stored without serviceDir (no projections_lock in manifest).
	olderHash := stringsOf("2", 64)
	require.NoError(t, StoreEntry(cacheRoot, "schemas", "demo-db", olderHash, filepath.Join(repoA, "schemas"), []string{outRel}, "", ""))

	existingLock := filepath.Join(repoB, "schemas", "services", "demo-db", ProjectionsLockFile)
	const existingContent = "{\"version\": 1, \"migrations\": []}\n"
	writeFile(t, existingLock, existingContent)

	_, err := RestoreEntry(FindEntry(cacheRoot, "schemas", "demo-db", olderHash), filepath.Join(repoB, "schemas"))
	require.NoError(t, err)
	assert.Equal(t, existingContent, mustRead(t, existingLock), "entry without staged projections.lock must leave existing file untouched")

	// Case 2: service directory passed, but no projections.lock existed when stored.
	serviceDirA := filepath.Join(repoA, "schemas", "services", "demo-db")
	writeFile(t, filepath.Join(serviceDirA, "src", "demo.schema.ts"), "export class Demo {}")
	noLockHash := stringsOf("3", 64)
	require.NoError(t, StoreEntry(cacheRoot, "schemas", "demo-db", noLockHash, filepath.Join(repoA, "schemas"), []string{outRel}, TreeDigest(serviceDirA), serviceDirA))

	_, err = RestoreEntry(FindEntry(cacheRoot, "schemas", "demo-db", noLockHash), filepath.Join(repoB, "schemas"))
	require.NoError(t, err)
	assert.Equal(t, existingContent, mustRead(t, existingLock), "entry stored without projections.lock must leave existing file untouched")
}

func TestRestoreRejectsDamagedProjectionsLock(t *testing.T) {
	setupEntry := func(t *testing.T) (entry string, repoB string, outRel string) {
		t.Helper()
		base := t.TempDir()
		repoA := filepath.Join(base, "repo-a")
		repoB = filepath.Join(base, "repo-b")
		cacheRoot := filepath.Join(base, "cache")
		outRel = filepath.ToSlash(filepath.Join("schemas", "dist", "sql", "demo-db"))
		writeFile(t, filepath.Join(repoA, filepath.FromSlash(outRel), "create.sql"), "CREATE TABLE t (id INT);")
		serviceDirA := filepath.Join(repoA, "schemas", "services", "demo-db")
		writeFile(t, filepath.Join(serviceDirA, ProjectionsLockFile), "{\"version\":1,\"migrations\":[]}\n")
		hash := stringsOf("4", 64)
		require.NoError(t, StoreEntry(cacheRoot, "schemas", "demo-db", hash, filepath.Join(repoA, "schemas"), []string{outRel}, "", serviceDirA))
		entry = FindEntry(cacheRoot, "schemas", "demo-db", hash)
		require.NotEmpty(t, entry)
		return entry, repoB, outRel
	}

	t.Run("missing staged file", func(t *testing.T) {
		entry, repoB, outRel := setupEntry(t)
		require.NoError(t, os.Remove(filepath.Join(entry, ProjectionsLockFile)))

		_, err := RestoreEntry(entry, filepath.Join(repoB, "schemas"))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "damaged")
		assert.NoFileExists(t, filepath.Join(repoB, filepath.FromSlash(outRel), "create.sql"))
	})

	t.Run("digest mismatch", func(t *testing.T) {
		entry, repoB, outRel := setupEntry(t)
		writeFile(t, filepath.Join(entry, ProjectionsLockFile), "{\"version\":1,\"migrations\":[{\"migration\":\"tampered\"}]}\n")

		_, err := RestoreEntry(entry, filepath.Join(repoB, "schemas"))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "damaged")
		assert.NoFileExists(t, filepath.Join(repoB, filepath.FromSlash(outRel), "create.sql"))
	})

	t.Run("path traversal in manifest", func(t *testing.T) {
		entry, repoB, _ := setupEntry(t)
		manifestPath := filepath.Join(entry, "manifest.json")
		var m manifest
		require.NoError(t, json.Unmarshal([]byte(mustRead(t, manifestPath)), &m))
		m.ProjectionsLock.Rel = "../outside/projections.lock"
		data, err := json.MarshalIndent(m, "", "  ")
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(manifestPath, data, 0o644))

		_, err = RestoreEntry(entry, filepath.Join(repoB, "schemas"))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "damaged")
	})

	t.Run("non-lock filename in manifest", func(t *testing.T) {
		entry, repoB, _ := setupEntry(t)
		manifestPath := filepath.Join(entry, "manifest.json")
		var m manifest
		require.NoError(t, json.Unmarshal([]byte(mustRead(t, manifestPath)), &m))
		m.ProjectionsLock.Rel = "schemas/services/demo-db/schema.config.ts"
		data, err := json.MarshalIndent(m, "", "  ")
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(manifestPath, data, 0o644))

		_, err = RestoreEntry(entry, filepath.Join(repoB, "schemas"))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "damaged")
	})

	t.Run("symlink escape in destination", func(t *testing.T) {
		entry, repoB, _ := setupEntry(t)
		outside := t.TempDir()
		servicesDir := filepath.Join(repoB, "schemas", "services")
		require.NoError(t, os.MkdirAll(servicesDir, 0o755))
		require.NoError(t, os.Symlink(outside, filepath.Join(servicesDir, "demo-db")))

		_, err := RestoreEntry(entry, filepath.Join(repoB, "schemas"))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "escapes repository root")
		assert.NoFileExists(t, filepath.Join(outside, ProjectionsLockFile))
	})
}

func TestStoreRejectsServiceDirOutsideRepoRoot(t *testing.T) {
	base := t.TempDir()
	repo := filepath.Join(base, "repo")
	outsideService := filepath.Join(base, "outside-service")
	cacheRoot := filepath.Join(base, "cache")
	writeFile(t, filepath.Join(outsideService, ProjectionsLockFile), "{\"version\":1,\"migrations\":[]}\n")

	err := StoreEntry(cacheRoot, "schemas", "demo-db", stringsOf("5", 64), filepath.Join(repo, "schemas"), nil, "", outsideService)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "outside repository root")
}

func TestInputHasherRecomputeWithTreeAndUpdateTree(t *testing.T) {
	repo := t.TempDir()
	writeFile(t, filepath.Join(repo, "schemas", "package.json"), "{}")
	writeFile(t, filepath.Join(repo, "schemas", "bun.lock"), "")

	dbDir := filepath.Join(repo, "schemas", "services", "ledger-db")
	apiDir := filepath.Join(repo, "schemas", "services", "ledger-api")
	writeFile(t, filepath.Join(dbDir, "src", "ledger.schema.ts"), "export class Entry {}")
	writeFile(t, filepath.Join(apiDir, "src", "api.schema.ts"), "export class Api {}")

	services := []buildplan.Service{
		{Name: "ledger-db", Dir: dbDir, Config: &schemaconfig.SchemaConfig{Name: "ledger-db", Kind: ir.SchemaKindDB}},
		{
			Name: "ledger-api",
			Dir:  apiDir,
			Config: &schemaconfig.SchemaConfig{
				Name:         "ledger-api",
				Kind:         ir.SchemaKindAPI,
				Dependencies: []schemaconfig.ServiceDependency{{Name: "ledger-db", Kind: ir.SchemaKindDB}},
			},
		},
	}

	hasher := NewInputHasher(services, Config{SchemasRoot: filepath.Join(repo, "schemas")}, naming.Naming{})
	before := hasher.HashAll(services)

	// Simulate a build writing projections.lock inside ledger-db.
	writeFile(t, filepath.Join(dbDir, ProjectionsLockFile), "{\"version\":1,\"migrations\":[]}\n")
	postTree := TreeDigest(dbDir)
	require.NotEqual(t, hasher.Tree("ledger-db"), postTree)

	postDBHash := hasher.RecomputeWithTree(services[0], postTree)
	// RecomputeWithTree must not mutate the hasher.
	assert.Equal(t, before["ledger-db"], hasher.Recompute(services[0]))
	assert.NotEqual(t, before["ledger-db"], postDBHash)

	// After UpdateTree, the hasher's refreshed hashes match a fresh InputHasher.
	hasher.UpdateTree(services[0], postTree)
	updated := hasher.HashAll(services)
	fresh, err := ComputeInputHashes(services, repo, naming.Naming{})
	require.NoError(t, err)
	assert.Equal(t, fresh["ledger-db"], postDBHash)
	assert.Equal(t, fresh["ledger-db"], updated["ledger-db"])
	assert.Equal(t, fresh["ledger-api"], updated["ledger-api"])
	assert.Equal(t, fresh["ledger-api"], hasher.Recompute(services[1]))
}
