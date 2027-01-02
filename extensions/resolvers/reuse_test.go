package resolvers_test

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/extensions/resolvers"
	"github.com/parable-work/superschematic/generator"
	"github.com/parable-work/superschematic/registry"
)

func TestPlanResolversOnlyReuseFileFacts(t *testing.T) {
	reg, err := generator.Assemble(registry.DefaultNaming(), resolvers.Extension{})
	if err != nil {
		t.Fatal(err)
	}
	rust := cargoFiles()
	rust["schemas/superschematic.toml"] = ""
	rust["crates/model/src/lib.rs"] = `const DATA: &str = include_str!("../../../schemas/dist/sql/data");`
	goTree := goFiles()
	goTree["go/lib/lib.go"] = "package lib\n//go:embed templates/*.html\nvar pages string\n"
	goTree["go/lib/templates/main.html"] = "home"
	for _, tc := range []struct {
		kind                     string
		files                    map[string]string
		dirs                     []string
		manifest, source, broken string
	}{
		{resolvers.JSPackage, jsFiles(), []string{"web/shop", "packages/unrelated", "packages/ui", "web/shop"}, "packages/ui/package.json", "tsconfig.base.json", "{"},
		{resolvers.RustCrate, rust, []string{"crates/unrelated", "crates/api", "crates/model"}, "crates/model/Cargo.toml", "crates/model/src/lib.rs", "[package\n"},
		{resolvers.GoModule, goTree, []string{"go/tools", "go/api", "go/lib"}, "go/lib/go.mod", "go/lib/lib.go", "module broken\nrequire (\n"},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			spec, ok := reg.TaskResolver(tc.kind)
			if !ok || spec.ForPlan == nil {
				t.Fatal("missing plan resolver")
			}
			tree := newCommit(tc.files)
			resolve := spec.ForPlan()
			var req registry.TaskResolveRequest
			for _, dir := range tc.dirs {
				req = registry.TaskResolveRequest{Tree: tree, Task: dir, Spec: json.RawMessage(`{"dir":"` + dir + `"}`)}
				got, err := resolve(req)
				if err != nil {
					t.Fatal(err)
				}
				independent := req
				independent.Tree = newCommit(tc.files)
				direct, err := spec.Resolve(independent)
				if err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(got, direct) {
					t.Fatalf("%s reused another unit's closure: got %+v, want %+v", dir, got, direct)
				}
			}
			for _, path := range []string{tc.manifest, tc.source} {
				count := 0
				for _, p := range tree.read {
					if p == path {
						count++
					}
				}
				if count != 1 {
					t.Errorf("shared %s read %d times", path, count)
				}
			}

			// A fresh plan for the same paths must still reject a bad manifest.
			tc.files[tc.manifest] = tc.broken
			req.Tree = newCommit(tc.files)
			_, want := spec.Resolve(req)
			if want == nil || !strings.Contains(want.Error(), tc.manifest) {
				t.Fatalf("expected malformed manifest error, got %v", want)
			}
			if _, err := spec.ForPlan()(req); err == nil || err.Error() != want.Error() {
				t.Fatalf("fresh plan: got %v, want %v", err, want)
			}
		})
	}
}

func TestPlanWorkspaceAndImageReuse(t *testing.T) {
	reg, err := generator.Assemble(registry.DefaultNaming(), resolvers.Extension{})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, kind string
		files      map[string]string
		inputs     []string
		once       []string
	}{
		{
			"pnpm", resolvers.JSPackage, map[string]string{
				"pnpm-workspace.yaml": "packages:\n  - 'pkg/*'\n",
				"pkg/a/package.json":  `{"name":"a","dependencies":{"b":"workspace:*"}}`,
				"pkg/b/package.json":  `{"name":"b"}`,
				"pkg/c/package.json":  `{"name":"c","dependencies":{"unknown":"workspace:*"}}`,
			},
			[]string{`{"dir":"pkg/a"}`, `{"dir":"pkg/b","workspace":"."}`, `{"dir":"pkg/c"}`},
			[]string{"pnpm-workspace.yaml", "pkg/a/package.json", "pkg/b/package.json", "pkg/c/package.json"},
		},
		{
			"generated workspace", resolvers.JSPackage, map[string]string{
				"dist/bun.lock":  `{"workspaces":{"../a":{"name":"a"},"../b":{"name":"b"}}}`,
				"a/package.json": `{"name":"a","dependencies":{"b":"workspace:*"}}`,
				"b/package.json": `{"name":"b"}`,
			},
			[]string{`{"dir":"a","workspace":"dist"}`, `{"dir":"b","workspace":"dist"}`, `{"dir":"a"}`},
			[]string{"dist/bun.lock", "a/package.json", "b/package.json"},
		},
		{
			"image", resolvers.Image, map[string]string{
				"Dockerfile":       "FROM scratch\nCOPY . /src\n",
				"Other.Dockerfile": "FROM scratch\nCOPY src /src\n",
				"a/.dockerignore":  "excluded\n",
				"a/src/main":       "", "a/excluded": "",
				"b/src/main": "", "b/excluded": "",
			},
			[]string{`{"dockerfile":"Dockerfile","context":"a"}`, `{"dockerfile":"Other.Dockerfile","context":"a"}`, `{"dockerfile":"Dockerfile","context":"b"}`},
			[]string{"Dockerfile", "Other.Dockerfile", "a/.dockerignore"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec, ok := reg.TaskResolver(tc.kind)
			if !ok || spec.ForPlan == nil {
				t.Fatal("missing plan resolver")
			}
			resolve := spec.ForPlan()
			tree := newCommit(tc.files)
			for _, input := range tc.inputs {
				req := registry.TaskResolveRequest{Tree: tree, Spec: json.RawMessage(input)}
				got, gotErr := resolve(req)
				req.Tree = newCommit(tc.files)
				want, wantErr := spec.Resolve(req)
				if !reflect.DeepEqual(got, want) || (gotErr == nil) != (wantErr == nil) || gotErr != nil && gotErr.Error() != wantErr.Error() {
					t.Errorf("%s: got %+v (%v), want %+v (%v)", input, got, gotErr, want, wantErr)
				}
			}
			reads := map[string]int{}
			for _, name := range tree.read {
				reads[name]++
			}
			for _, name := range tc.once {
				if reads[name] != 1 {
					t.Errorf("%s read %d times, want once", name, reads[name])
				}
			}
		})
	}
}
