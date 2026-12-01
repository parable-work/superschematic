package buildcache

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestServiceOutputsWriteReadAndPrune(t *testing.T) {
	outRoot := t.TempDir()
	goTypes := filepath.Join(outRoot, "types", "go", "shop-api")
	tsTypes := filepath.Join(outRoot, "types", "typescript", "shop-api")
	goSDK := filepath.Join(outRoot, "sdk", "go", "shop-api")
	tsSDK := filepath.Join(outRoot, "sdk", "typescript", "shop-api")
	apiDir := filepath.Join(outRoot, "api", "shop-api")
	unowned := filepath.Join(outRoot, "types", "typescript", "manual")

	for _, dir := range []string{goTypes, tsTypes, goSDK, tsSDK, apiDir, unowned} {
		writeFile(t, filepath.Join(dir, "marker.txt"), "content")
	}

	require.NoError(t, WriteServiceOutputs(outRoot, "shop-api", []string{tsTypes, goTypes, apiDir, tsSDK, goSDK}))
	got, err := ReadServiceOutputs(outRoot, "shop-api")
	require.NoError(t, err)
	assert.Equal(t, []string{
		"api/shop-api",
		"sdk/go/shop-api",
		"sdk/typescript/shop-api",
		"types/go/shop-api",
		"types/typescript/shop-api",
	}, got)

	// Dropping Go outputs prunes only the recorded Go directories and leaves
	// kept outputs and unowned directories untouched.
	pruned, err := PruneStaleOutputs(outRoot, "shop-api", []string{tsTypes, tsSDK, apiDir})
	require.NoError(t, err)
	assert.Equal(t, []string{"sdk/go/shop-api", "types/go/shop-api"}, pruned)
	assert.NoDirExists(t, goTypes)
	assert.NoDirExists(t, goSDK)
	assert.DirExists(t, tsTypes)
	assert.DirExists(t, tsSDK)
	assert.DirExists(t, apiDir)
	assert.DirExists(t, unowned)

	// Re-pruning before updating the record does not report already-removed dirs.
	prunedAgain, err := PruneStaleOutputs(outRoot, "shop-api", []string{tsTypes, tsSDK, apiDir})
	require.NoError(t, err)
	assert.Empty(t, prunedAgain)

	// Recording zero outputs removes the record file.
	require.NoError(t, WriteServiceOutputs(outRoot, "shop-api", nil))
	got, err = ReadServiceOutputs(outRoot, "shop-api")
	require.NoError(t, err)
	assert.Nil(t, got)
	assert.NoFileExists(t, serviceOutputsPath(outRoot, "shop-api"))
}

func TestPruneStaleOutputsRejectsPathTraversalAndSymlinkEscape(t *testing.T) {
	t.Run("relative escape in record", func(t *testing.T) {
		base := t.TempDir()
		outRoot := filepath.Join(base, "dist")
		outside := filepath.Join(base, "keep")
		writeFile(t, filepath.Join(outside, "precious.txt"), "do not delete")
		writeFile(t, serviceOutputsPath(outRoot, "evil"), `{"outputs":["../keep"]}`+"\n")

		_, err := PruneStaleOutputs(outRoot, "evil", nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "invalid recorded output directory")
		assert.FileExists(t, filepath.Join(outside, "precious.txt"))
	})

	t.Run("absolute path in record", func(t *testing.T) {
		base := t.TempDir()
		outRoot := filepath.Join(base, "dist")
		outside := filepath.Join(base, "keep")
		writeFile(t, filepath.Join(outside, "precious.txt"), "do not delete")
		writeFile(t, serviceOutputsPath(outRoot, "evil"), `{"outputs":[`+`"`+filepath.ToSlash(outside)+`"`+`]}`+"\n")

		_, err := PruneStaleOutputs(outRoot, "evil", nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "invalid recorded output directory")
		assert.FileExists(t, filepath.Join(outside, "precious.txt"))
	})

	t.Run("dot metadata directory in record", func(t *testing.T) {
		outRoot := t.TempDir()
		writeFile(t, filepath.Join(outRoot, ".build-stamps", "svc"), "abc")
		writeFile(t, serviceOutputsPath(outRoot, "evil"), `{"outputs":[".build-stamps"]}`+"\n")

		_, err := PruneStaleOutputs(outRoot, "evil", nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "invalid recorded output directory")
		assert.FileExists(t, filepath.Join(outRoot, ".build-stamps", "svc"))
	})

	t.Run("ancestor symlink escaping output root", func(t *testing.T) {
		base := t.TempDir()
		outRoot := filepath.Join(base, "dist")
		outside := filepath.Join(base, "outside")
		writeFile(t, filepath.Join(outside, "svc", "precious.txt"), "do not delete")
		require.NoError(t, os.MkdirAll(filepath.Join(outRoot, "types"), 0o755))
		require.NoError(t, os.Symlink(outside, filepath.Join(outRoot, "types", "go")))
		writeFile(t, serviceOutputsPath(outRoot, "svc"), `{"outputs":["types/go/svc"]}`+"\n")

		_, err := PruneStaleOutputs(outRoot, "svc", nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "escapes output root")
		assert.FileExists(t, filepath.Join(outside, "svc", "precious.txt"))
	})

	t.Run("leaf symlink removes link without touching target", func(t *testing.T) {
		base := t.TempDir()
		outRoot := filepath.Join(base, "dist")
		outside := filepath.Join(base, "outside")
		writeFile(t, filepath.Join(outside, "precious.txt"), "do not delete")
		require.NoError(t, os.MkdirAll(filepath.Join(outRoot, "types", "go"), 0o755))
		link := filepath.Join(outRoot, "types", "go", "svc")
		require.NoError(t, os.Symlink(outside, link))
		writeFile(t, serviceOutputsPath(outRoot, "svc"), `{"outputs":["types/go/svc"]}`+"\n")

		pruned, err := PruneStaleOutputs(outRoot, "svc", nil)
		require.NoError(t, err)
		assert.Equal(t, []string{"types/go/svc"}, pruned)
		_, lerr := os.Lstat(link)
		assert.True(t, os.IsNotExist(lerr))
		assert.FileExists(t, filepath.Join(outside, "precious.txt"))
	})

	t.Run("invalid service name refused", func(t *testing.T) {
		outRoot := t.TempDir()
		_, err := ReadServiceOutputs(outRoot, "../escape")
		require.Error(t, err)
		assert.Error(t, WriteServiceOutputs(outRoot, "../escape", nil))
	})
}
