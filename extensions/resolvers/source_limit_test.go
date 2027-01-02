package resolvers_test

import (
	"encoding/json"
	"fmt"
	"slices"
	"testing"

	"github.com/parable-work/superschematic/extensions/resolvers"
	"github.com/parable-work/superschematic/generator"
	"github.com/parable-work/superschematic/registry"
)

type readFailure struct {
	*commit
	file string
	err  error
}

func (c readFailure) Read(name string) ([]byte, error) {
	if name == c.file {
		return nil, c.err
	}
	return c.commit.Read(name)
}

func TestSourceReadLimit(t *testing.T) {
	reg, err := generator.Assemble(registry.DefaultNaming(), resolvers.Extension{})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ kind, manifest, body, src string }{
		{resolvers.GoModule, "app/go.mod", "module example.com/app\n", "app/main.go"},
		{resolvers.RustCrate, "app/Cargo.toml", "[package]\nname = \"app\"\n", "app/src/lib.rs"},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			tree := newCommit(map[string]string{tc.manifest: tc.body, tc.src: "", "schemas/superschematic.toml": ""})
			resolver, ok := reg.TaskResolver(tc.kind)
			if !ok {
				t.Fatal("missing resolver")
			}
			run := func(file string, err error) (registry.TaskResolution, error) {
				return resolver.Resolve(registry.TaskResolveRequest{
					Tree: readFailure{tree, file, err}, Task: "task", Spec: json.RawMessage(`{"dir":"app"}`),
				})
			}
			over := func(file string) error {
				return fmt.Errorf("read: %w", &registry.TaskFileTooLargeError{Path: file, Size: 101, Limit: 100})
			}
			res, err := run(tc.src, over(tc.src))
			if err != nil || !slices.Contains(res.Paths, tc.src) {
				t.Fatalf("oversized source missing from inputs %v, %v", res.Paths, err)
			}
			if _, err := run(tc.src, fmt.Errorf("a resolver reads a corrupt file")); err == nil {
				t.Fatal("ignored an unrelated read error")
			}
			if _, err := run(tc.manifest, over(tc.manifest)); err == nil {
				t.Fatal("ignored an oversized manifest")
			}
		})
	}
}
