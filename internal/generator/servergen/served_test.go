package servergen_test

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/profile"
)

// In each fixture one API serves requests, runs a job and runs a worker.
// Only the distinct APIs require preparation, once in each build.
func TestStackPreparesEachAPIOncePerBuild(t *testing.T) {
	for _, tc := range []struct {
		stack        string
		fixture      func(*testing.T) fixture
		paths        func(string) naming.LocalPaths
		dependencies []string
		apis         int
	}{
		{"shop-stack", func(t *testing.T) fixture { return loadFixture(t, servicesRoot) }, fakePaths, apis, 3},
		{"ts-stack", loadTypeScriptFixture, tsFakePaths, tsAPIs, 2},
		{rustStack, loadRustFixture, rustFakePaths, rustOrder[:len(rustOrder)-2], 3},
	} {
		t.Run(tc.stack, func(t *testing.T) {
			f, root := tc.fixture(t), t.TempDir()
			opts := f.options(root, tc.paths(root))
			f.build(t, root, opts.Paths, tc.dependencies...)
			for build := 1; build <= 2; build++ {
				var log bytes.Buffer
				opts.Profile = profile.New(tc.stack, &log)
				if _, err := generator.Run(f.schemas[tc.stack], f.configs[tc.stack], opts); err != nil {
					t.Fatal(err)
				}
				if got := strings.Count(log.String(), "phase=generator.output.api.prepare "); got != tc.apis {
					t.Fatalf("build %d prepared %d APIs, want %d\n%s", build, got, tc.apis, &log)
				}
			}
		})
	}
}

func TestStackReportsUnreadableProviderManifest(t *testing.T) {
	f, root := loadTypeScriptFixture(t), t.TempDir()
	opts := f.options(root, tsFakePaths(root))
	f.build(t, root, opts.Paths, tsAPIs...)
	// A directory cannot be read as providers.ts, even when running as root.
	bad := filepath.Join(opts.OutputRoot, "api", "another", "providers.ts")
	if err := os.MkdirAll(bad, 0o755); err != nil {
		t.Fatal(err)
	}
	const stack = "ts-stack"
	_, err := generator.Run(f.schemas[stack], f.configs[stack], opts)
	if err == nil || !strings.Contains(err.Error(), bad) || !strings.Contains(err.Error(), "discover workspace providers") {
		t.Fatalf("wanted the path and provider scan error, got %v", err)
	}
}
