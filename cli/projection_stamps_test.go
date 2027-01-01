package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/parable-work/superschematic/internal/buildcache"
	"github.com/parable-work/superschematic/internal/generator"
)

// TestCheckAndBuildHoldAProjectionToItsBuiltMigration is J2's acceptance
// through the commands (D102): an unbuilt stamp checks clean and the
// build records it in projections.lock; a changed doc comment, which
// changes the view's COMMENT in the up file but not the model the queries
// lock holds, fails check and build under the same stamp, naming the
// next one, while the queries lock still holds; build --rewrite-migration
// records it again; and the next stamp checks and builds.
func TestCheckAndBuildHoldAProjectionToItsBuiltMigration(t *testing.T) {
	serviceDir := prepareQueriesService(t)
	_, stderr, err := runCommand(t, "check", serviceDir)
	require.NoError(t, err, stderr)
	lockPath := filepath.Join(serviceDir, generator.ProjectionsLockFile)
	_, err = os.Stat(lockPath)
	require.True(t, os.IsNotExist(err), "check wrote %s", generator.ProjectionsLockFile)

	stdout, stderr, err := runCommand(t, "build", serviceDir)
	require.NoError(t, err, stderr)
	assert.Contains(t, stdout, "recorded the migration stamps built in")
	lock, err := generator.ReadProjectionsLock(lockPath)
	require.NoError(t, err)
	require.Len(t, lock.Migrations, 1)
	assert.Equal(t, "20261027000000", lock.Migrations[0].Migration)
	assert.Equal(t, "LineListEntry", lock.Migrations[0].Projection)

	c, err := newChecker(&app{}, "", serviceDir)
	require.NoError(t, err)
	_, ok := c.snapshot()[lockPath]
	assert.True(t, ok, "check --watch stamps %s", generator.ProjectionsLockFile)

	editService(t, serviceDir, "src/line-list.projection.schema.ts", "// A line with its account's and its category's names, flat", "// A line with the names of its account and its category, flat")
	stdout, _, err = runCommand(t, "check", serviceDir)
	require.Error(t, err)
	assert.Contains(t, stdout, "projections.lock: error: projection LineListEntry changed under its migration stamp 20261027000000, which projections.lock records as built")
	assert.Contains(t, stdout, `give it a new stamp, migration: "20261027000001"`)
	assert.NotContains(t, stdout, "changed since it was verified", "a doc comment is no query to verify again")

	_, _, err = runCommand(t, "build", serviceDir)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--rewrite-migration 20261027000000")
	_, _, err = runCommand(t, "build", "--with-deps", "--rewrite-migration", "20261027000000", serviceDir)
	require.EqualError(t, err, "--rewrite-migration rewrites a DB service's projection migrations and cannot be combined with --with-deps; build the DB service alone")

	_, stderr, err = runCommand(t, "build", "--rewrite-migration", "20261027000000", serviceDir)
	require.NoError(t, err, stderr)
	_, stderr, err = runCommand(t, "check", serviceDir)
	require.NoError(t, err, stderr)

	editService(t, serviceDir, "src/line-list.projection.schema.ts", "its category, flat", "its category, flat and plain")
	editService(t, serviceDir, "src/line-list.projection.schema.ts", `migration: "20261027000000"`, `migration: "20261027000001"`)
	_, stderr, err = runCommand(t, "check", serviceDir)
	require.NoError(t, err, stderr)
	_, stderr, err = runCommand(t, "build", serviceDir)
	require.NoError(t, err, stderr)
	lock, err = generator.ReadProjectionsLock(lockPath)
	require.NoError(t, err)
	require.Len(t, lock.Migrations, 2)
	assert.Equal(t, []string{"20261027000000", "20261027000001"}, []string{lock.Migrations[0].Migration, lock.Migrations[1].Migration})
}

// TestBuildAllCacheRestoresProjectionsLock verifies that a shared build
// cache carries projections.lock across checkouts (D102, #678): a second
// checkout lacking projections.lock restores from cache and immediately
// receives projections.lock matching the first checkout, a subsequent
// cached build-all in either checkout is up to date without rebuilding,
// and editing a projection under the same stamp fails check, build, and
// build-all --cache.
func TestBuildAllCacheRestoresProjectionsLock(t *testing.T) {
	assert.Equal(t, generator.ProjectionsLockFile, buildcache.ProjectionsLockFile)

	cacheRoot := t.TempDir()
	serviceA := prepareQueriesService(t)
	servicesRootA := filepath.Dir(serviceA)
	lockPathA := filepath.Join(serviceA, generator.ProjectionsLockFile)

	serviceB := prepareQueriesService(t)
	servicesRootB := filepath.Dir(serviceB)
	lockPathB := filepath.Join(serviceB, generator.ProjectionsLockFile)

	assert.NoFileExists(t, lockPathA)
	assert.NoFileExists(t, lockPathB)

	// First checkout builds and populates the shared cache, writing projections.lock.
	stdout, stderr, err := runCommand(t, "build-all", servicesRootA, "--cache", "--cache-root", cacheRoot)
	require.NoError(t, err, stderr)
	assert.Contains(t, stdout, "OK: fixture-queries-db (built, cached)")
	lockBytesA, err := os.ReadFile(lockPathA)
	require.NoError(t, err, "first checkout build-all wrote no %s", generator.ProjectionsLockFile)

	// A second cached build-all in the first checkout is immediately up to date.
	stdout, stderr, err = runCommand(t, "build-all", servicesRootA, "--cache", "--cache-root", cacheRoot)
	require.NoError(t, err, stderr)
	assert.Contains(t, stdout, "OK: fixture-queries-db (up to date)")
	assert.NotContains(t, stdout, "(built")
	assert.NotContains(t, stdout, "(restored from cache)")

	// Second checkout lacks projections.lock initially; cache restore writes it immediately.
	assert.NoFileExists(t, lockPathB)
	stdout, stderr, err = runCommand(t, "build-all", servicesRootB, "--cache", "--cache-root", cacheRoot)
	require.NoError(t, err, stderr)
	assert.Contains(t, stdout, "OK: fixture-queries-db (restored from cache)")
	assert.NotContains(t, stdout, "(built")
	lockBytesB, err := os.ReadFile(lockPathB)
	require.NoError(t, err, "cache-restored checkout did not receive %s", generator.ProjectionsLockFile)
	assert.Equal(t, string(lockBytesA), string(lockBytesB))

	// A second cached build-all in the cache-restored checkout is up to date
	// (no surprise cache miss or broken stamp now that projections.lock is on disk).
	stdout, stderr, err = runCommand(t, "build-all", servicesRootB, "--cache", "--cache-root", cacheRoot)
	require.NoError(t, err, stderr)
	assert.Contains(t, stdout, "OK: fixture-queries-db (up to date)")
	assert.NotContains(t, stdout, "(built")
	assert.NotContains(t, stdout, "(restored from cache)")

	// Editing the projection under the same stamp in the second checkout now
	// fails check, build, and build-all --cache because projections.lock is in place.
	editService(t, serviceB, "src/line-list.projection.schema.ts", "// A line with its account's and its category's names, flat", "// A line with the names of its account and its category, flat")
	stdout, _, err = runCommand(t, "check", serviceB)
	require.Error(t, err)
	assert.Contains(t, stdout, "projections.lock: error: projection LineListEntry changed under its migration stamp 20261027000000, which projections.lock records as built")
	assert.Contains(t, stdout, `give it a new stamp, migration: "20261027000001"`)

	_, _, err = runCommand(t, "build", serviceB)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--rewrite-migration 20261027000000")

	_, _, err = runCommand(t, "build-all", servicesRootB, "--cache", "--cache-root", cacheRoot)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--rewrite-migration 20261027000000")
}

// TestBuildAllCacheBackfillPreservesProjectionsLockAndDetectsManualEdit
// verifies that:
//   - an uncached build-all followed by build-all --cache backfills the
//     cache entry with projections.lock without rebuilding;
//   - removing dist and restoring from the backfilled entry preserves
//     projections.lock;
//   - manually editing projections.lock changes the service tree digest so
//     build-all --cache misses the cache and runs checkProjectionStamps.
func TestBuildAllCacheBackfillPreservesProjectionsLockAndDetectsManualEdit(t *testing.T) {
	cacheRoot := t.TempDir()
	serviceDir := prepareQueriesService(t)
	servicesRoot := filepath.Dir(serviceDir)
	schemasRoot := filepath.Dir(servicesRoot)
	lockPath := filepath.Join(serviceDir, generator.ProjectionsLockFile)

	// Uncached build-all writes projections.lock and a post-write stamp.
	stdout, stderr, err := runCommand(t, "build-all", servicesRoot)
	require.NoError(t, err, stderr)
	assert.Contains(t, stdout, "OK: fixture-queries-db (built)")
	lockBytes, err := os.ReadFile(lockPath)
	require.NoError(t, err)

	// Running build-all --cache immediately backfills the cache without rebuilding.
	stdout, stderr, err = runCommand(t, "build-all", servicesRoot, "--cache", "--cache-root", cacheRoot)
	require.NoError(t, err, stderr)
	assert.Contains(t, stdout, "OK: fixture-queries-db (up to date, cache backfilled)")
	assert.NotContains(t, stdout, "(built")

	// Confirm the backfilled cache entry staged projections.lock.
	stamp := buildcache.ReadStamp(filepath.Join(schemasRoot, "dist"), "fixture-queries-db")
	require.NotEmpty(t, stamp)
	entry := buildcache.FindEntry(cacheRoot, "schemas", "fixture-queries-db", stamp)
	require.NotEmpty(t, entry)
	stagedLock, err := os.ReadFile(filepath.Join(entry, buildcache.ProjectionsLockFile))
	require.NoError(t, err, "backfilled cache entry did not stage %s", buildcache.ProjectionsLockFile)
	assert.Equal(t, string(lockBytes), string(stagedLock))

	// Removing dist and restoring from the backfilled entry succeeds and preserves projections.lock.
	require.NoError(t, os.RemoveAll(filepath.Join(schemasRoot, "dist")))
	stdout, stderr, err = runCommand(t, "build-all", servicesRoot, "--cache", "--cache-root", cacheRoot)
	require.NoError(t, err, stderr)
	assert.Contains(t, stdout, "OK: fixture-queries-db (restored from cache)")
	restoredLock, err := os.ReadFile(lockPath)
	require.NoError(t, err)
	assert.Equal(t, string(lockBytes), string(restoredLock))

	// Manually tampering with projections.lock must invalidate the cache key
	// so checkProjectionStamps runs and rejects the mismatch.
	tampered := strings.Replace(string(lockBytes), `"sha256:`, `"sha256:0000`, 1)
	require.NotEqual(t, string(lockBytes), tampered)
	require.NoError(t, os.WriteFile(lockPath, []byte(tampered), 0o644))

	stdout, _, err = runCommand(t, "build-all", servicesRoot, "--cache", "--cache-root", cacheRoot)
	require.Error(t, err)
	assert.NotContains(t, stdout, "(restored from cache)")
	assert.NotContains(t, stdout, "(up to date")
	assert.Contains(t, err.Error(), "which projections.lock records as built")
}

// TestBuildAllCacheRestoresProjectionsLockWithDependentService verifies
// that when a DB service writes projections.lock on its first build (and
// restores it from cache in a second checkout), a service depending on
// that DB also hits the cache in the second checkout and stays up to date
// on subsequent runs.
func TestBuildAllCacheRestoresProjectionsLockWithDependentService(t *testing.T) {
	addConsumer := func(servicesRoot string) {
		t.Helper()
		dir := filepath.Join(servicesRoot, "ledger-consumer")
		require.NoError(t, os.MkdirAll(filepath.Join(dir, "src"), 0o755))
		cfg := `{
  "name": "ledger-consumer",
  "kind": "General",
  "dependencies": [{ "name": "fixture-queries-db", "kind": "DB" }],
  "outputs": {
    "types": {
      "go": { "enabled": true }
    }
  }
}
`
		schema := `{
  "name": "ledger-consumer",
  "kind": "General",
  "types": {
    "Summary": {
      "name": "Summary",
      "role": "EmbeddedStruct",
      "fields": [
        { "name": "label", "typeRef": { "name": "string" }, "required": true }
      ]
    }
  }
}
`
		require.NoError(t, os.WriteFile(filepath.Join(dir, "schema.config.json"), []byte(cfg), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "src", "summary.schema.json"), []byte(schema), 0o644))
	}

	cacheRoot := t.TempDir()
	serviceA := prepareQueriesService(t)
	servicesRootA := filepath.Dir(serviceA)
	addConsumer(servicesRootA)

	serviceB := prepareQueriesService(t)
	servicesRootB := filepath.Dir(serviceB)
	addConsumer(servicesRootB)

	stdout, stderr, err := runCommand(t, "build-all", servicesRootA, "--parallel", "--cache", "--cache-root", cacheRoot)
	require.NoError(t, err, stderr)
	assert.Contains(t, stdout, "OK: fixture-queries-db (built, cached)")
	assert.Contains(t, stdout, "OK: ledger-consumer (built, cached)")

	stdout, stderr, err = runCommand(t, "build-all", servicesRootA, "--parallel", "--cache", "--cache-root", cacheRoot)
	require.NoError(t, err, stderr)
	assert.Contains(t, stdout, "OK: fixture-queries-db (up to date)")
	assert.Contains(t, stdout, "OK: ledger-consumer (up to date)")

	stdout, stderr, err = runCommand(t, "build-all", servicesRootB, "--parallel", "--cache", "--cache-root", cacheRoot)
	require.NoError(t, err, stderr)
	assert.Contains(t, stdout, "OK: fixture-queries-db (restored from cache)")
	assert.Contains(t, stdout, "OK: ledger-consumer (restored from cache)")
	assert.NotContains(t, stdout, "(built")
	assert.FileExists(t, filepath.Join(serviceB, generator.ProjectionsLockFile))

	stdout, stderr, err = runCommand(t, "build-all", servicesRootB, "--parallel", "--cache", "--cache-root", cacheRoot)
	require.NoError(t, err, stderr)
	assert.Contains(t, stdout, "OK: fixture-queries-db (up to date)")
	assert.Contains(t, stdout, "OK: ledger-consumer (up to date)")
}
