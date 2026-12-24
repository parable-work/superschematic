package ormgen

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/goldentest"
	"github.com/parable-work/superschematic/registry"
)

// TestPlBuildShareGolden writes the ORMs of the databases that share rows
// (#1360, #1348) and compares the files that hold who reads what: the
// audiences with their public rows and links, and the share descriptor. The
// repositories beside them say nothing of either. Regenerate with:
// go test ./internal/generator/ormgen -run TestPlBuildShareGolden -update
func TestPlBuildShareGolden(t *testing.T) {
	for _, service := range []string{"fixture-share-db", "fixture-share-plain-db"} {
		t.Run(service, func(t *testing.T) {
			out, kept := t.TempDir(), t.TempDir()
			output := generateFixture(t, service, func(o *Options) {
				o.SQLite, o.Registry = true, registry.New(naming.Default())
			})
			if err := WriteORM(output, out); err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{"access.go", "access_sqlite.go", "crosstable.go", "rowrefs.go", "share.go"} {
				data, err := os.ReadFile(filepath.Join(out, name))
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(kept, name), data, 0o644); err != nil {
					t.Fatal(err)
				}
			}
			goldentest.Tree(t, kept, filepath.Join("testdata", "golden", service))
		})
	}
}
