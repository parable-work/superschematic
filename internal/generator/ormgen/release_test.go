package ormgen

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/goldentest"
	"github.com/parable-work/superschematic/internal/release"
)

// TestWriteORMReleaseGolden: in a project whose naming file has no
// [paths], the ORM module a release writes for a schema with a version
// graph requires the scalar library, schema IR, schema runtime and version-graph
// binding at the release's pins and replaces every version of each with
// its pin, so it resolves from the module proxy on its own (D47, amended).
// Regenerate with:
//
//	go test ./internal/generator/ormgen -run TestWriteORMReleaseGolden -update
func TestWriteORMReleaseGolden(t *testing.T) {
	output := generateFixture(t, "fixture-version-graph-db")
	rel := release.Release{Version: "1.2.3", ScalarGo: "v0.0.0-20260928143325-10cf493f485e"}
	outDir := t.TempDir()
	if err := SetReplacePaths(output, naming.LocalPaths{}, outDir); err != nil {
		t.Fatalf("set replace paths: %v", err)
	}
	SetReleasePins(output, output.Naming.ReleasePins(naming.LocalPaths{}, rel))
	if err := WriteORM(output, outDir); err != nil {
		t.Fatalf("write orm: %v", err)
	}

	got, err := os.ReadFile(filepath.Join(outDir, "go.mod"))
	if err != nil {
		t.Fatal(err)
	}
	golden := filepath.Join("testdata", "golden", "fixture-version-graph-db-release", "go.mod")
	if goldentest.Updating() {
		if err := os.MkdirAll(filepath.Dir(golden), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(golden, got, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatalf("read golden: %v (run with -update)", err)
	}
	if string(got) != string(want) {
		t.Errorf("go.mod differs from %s (run with -update to accept):\n%s", golden, got)
	}
}

// A schema with no optional features still uses the runtime helpers.
func TestPlainORMRequiresSchemaRuntime(t *testing.T) {
	for _, local := range []bool{true, false} {
		output := generateFixture(t, "fixture-db")
		paths := naming.LocalPaths{}
		root := t.TempDir()
		if local {
			paths.SchemaRuntimeGo = filepath.Join(root, "schema-runtime")
		}
		dir := filepath.Join(root, "orm")
		if err := SetReplacePaths(output, paths, dir); err != nil {
			t.Fatal(err)
		}
		SetReleasePins(output, output.Naming.ReleasePins(paths, release.Release{Version: "1.2.3"}))
		if err := WriteORM(output, dir); err != nil {
			t.Fatal(err)
		}
		raw, err := os.ReadFile(filepath.Join(dir, "go.mod"))
		if err != nil {
			t.Fatal(err)
		}
		module := output.Naming.SchemaRuntimeGoModule
		target := module + " v1.2.3"
		if local {
			target = "../schema-runtime"
		}
		text := string(raw)
		if !strings.Contains(text, "\n\t"+module+" v") || !strings.Contains(text, module+" => "+target) {
			t.Errorf("local=%t, want a direct requirement for %s and replacement %s in %s", local, module, target, text)
		}
	}
}
