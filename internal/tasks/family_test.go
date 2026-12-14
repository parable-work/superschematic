package tasks

import (
	"encoding/json"
	"path"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/parable-work/superschematic/registry"
	"github.com/parable-work/superschematic/tasks"
)

// familyTestRegistry returns a registry with the core resolvers (path, schema)
// plus three test resolvers exercising extension-like unit discovery:
//   - "fake-pkg": directory units with manifest names (reading name from pkg.json),
//     nested directory tracking, and optional generated paths from deps.txt.
//   - "fake-image": file-based Dockerfile units.
//   - "no-file": directory units with empty File (to test {unit.file} refusal).
func familyTestRegistry(t *testing.T, unitCalls map[string]int) *registry.Registry {
	t.Helper()
	reg := testRegistry(t)
	bump := func(kind string) {
		if unitCalls != nil {
			unitCalls[kind]++
		}
	}

	require.NoError(t, reg.RegisterTaskResolver(registry.TaskResolverSpec{
		Kind: "fake-pkg",
		Spec: json.RawMessage(`{"type":"object","required":["dir"],"additionalProperties":false,"properties":{"dir":{"type":"string","minLength":1}}}`),
		Resolve: func(req registry.TaskResolveRequest) (registry.TaskResolution, error) {
			var spec struct {
				Dir string `json:"dir"`
			}
			if err := json.Unmarshal(req.Spec, &spec); err != nil {
				return registry.TaskResolution{}, err
			}
			dir := spec.Dir
			if dir == "." {
				dir = ""
			}
			var out registry.TaskResolution
			for _, entry := range under(req.Tree.Entries(), dir) {
				out.Paths = append(out.Paths, entry.Path)
			}
			depsFile := path.Join(dir, "deps.txt")
			if _, ok := req.Tree.Entry(depsFile); ok {
				data, err := req.Tree.Read(depsFile)
				if err != nil {
					return registry.TaskResolution{}, err
				}
				for _, line := range strings.Fields(string(data)) {
					if tracked := match(req.Tree, line); len(tracked) > 0 {
						out.Paths = append(out.Paths, tracked...)
					} else {
						out.Generated = append(out.Generated, registry.TaskGeneratedPath{Path: line, From: depsFile})
					}
				}
			}
			return out, nil
		},
		UnitsSpec: json.RawMessage(`{"type":"object","additionalProperties":false,"properties":{"root":{"type":"string","minLength":1}}}`),
		Units: func(req registry.TaskUnitsRequest) ([]registry.TaskUnit, error) {
			bump("fake-pkg")
			var spec struct {
				Root string `json:"root"`
			}
			if len(req.Spec) > 0 {
				if err := json.Unmarshal(req.Spec, &spec); err != nil {
					return nil, err
				}
			}
			type found struct {
				dir, file, name string
			}
			var items []found
			for _, entry := range under(req.Tree.Entries(), spec.Root) {
				if path.Base(entry.Path) != "pkg.json" {
					continue
				}
				dir := path.Dir(entry.Path)
				if dir == "." {
					dir = ""
				}
				data, err := req.Tree.Read(entry.Path)
				if err != nil {
					return nil, err
				}
				var pkg struct {
					Name string `json:"name"`
				}
				if err := json.Unmarshal(data, &pkg); err != nil {
					return nil, err
				}
				items = append(items, found{dir: dir, file: entry.Path, name: pkg.Name})
			}
			var units []registry.TaskUnit
			for _, item := range items {
				var nested []string
				for _, other := range items {
					if other.dir == item.dir {
						continue
					}
					if item.dir == "" || strings.HasPrefix(other.dir, item.dir+"/") {
						nested = append(nested, other.dir)
					}
				}
				dirArg := item.dir
				if dirArg == "" {
					dirArg = "."
				}
				uSpec, err := tasks.Canonical(map[string]any{"dir": dirArg})
				if err != nil {
					return nil, err
				}
				units = append(units, registry.TaskUnit{
					Name:   item.name,
					Dir:    item.dir,
					File:   item.file,
					Root:   spec.Root,
					Nested: nested,
					Spec:   uSpec,
				})
			}
			return units, nil
		},
	}))

	require.NoError(t, reg.RegisterTaskResolver(registry.TaskResolverSpec{
		Kind: "fake-image",
		Spec: json.RawMessage(`{"type":"object","required":["dockerfile"],"additionalProperties":false,"properties":{"dockerfile":{"type":"string","minLength":1}}}`),
		Resolve: func(req registry.TaskResolveRequest) (registry.TaskResolution, error) {
			var spec struct {
				Dockerfile string `json:"dockerfile"`
			}
			if err := json.Unmarshal(req.Spec, &spec); err != nil {
				return registry.TaskResolution{}, err
			}
			return registry.TaskResolution{Paths: []string{spec.Dockerfile}}, nil
		},
		UnitsSpec: json.RawMessage(`{"type":"object","required":["paths"],"additionalProperties":false,"properties":{"paths":{"type":"array","minItems":1,"items":{"type":"string","minLength":1}}}}`),
		Units: func(req registry.TaskUnitsRequest) ([]registry.TaskUnit, error) {
			bump("fake-image")
			var spec struct {
				Paths []string `json:"paths"`
			}
			if err := json.Unmarshal(req.Spec, &spec); err != nil {
				return nil, err
			}
			root := ""
			if len(spec.Paths) == 1 {
				root = tasks.LiteralPrefix(spec.Paths[0])
			}
			var units []registry.TaskUnit
			for _, entry := range req.Tree.Entries() {
				if !coveredByAny(spec.Paths, entry.Path) {
					continue
				}
				base := path.Base(entry.Path)
				if !strings.Contains(strings.ToLower(base), "dockerfile") {
					continue
				}
				dir := path.Dir(entry.Path)
				if dir == "." {
					dir = ""
				}
				uSpec, err := tasks.Canonical(map[string]any{"dockerfile": entry.Path})
				if err != nil {
					return nil, err
				}
				units = append(units, registry.TaskUnit{
					Dir:       dir,
					File:      entry.Path,
					FileBased: true,
					Root:      root,
					Spec:      uSpec,
				})
			}
			return units, nil
		},
	}))

	require.NoError(t, reg.RegisterTaskResolver(registry.TaskResolverSpec{
		Kind: "no-file",
		Spec: json.RawMessage(`{"type":"object","required":["dir"],"additionalProperties":false,"properties":{"dir":{"type":"string","minLength":1}}}`),
		Resolve: func(req registry.TaskResolveRequest) (registry.TaskResolution, error) {
			var spec struct {
				Dir string `json:"dir"`
			}
			if err := json.Unmarshal(req.Spec, &spec); err != nil {
				return registry.TaskResolution{}, err
			}
			var paths []string
			for _, e := range under(req.Tree.Entries(), spec.Dir) {
				paths = append(paths, e.Path)
			}
			return registry.TaskResolution{Paths: paths}, nil
		},
		Units: func(req registry.TaskUnitsRequest) ([]registry.TaskUnit, error) {
			return []registry.TaskUnit{{
				Name: "alpha",
				Dir:  "go",
				Spec: json.RawMessage(`{"dir":"go"}`),
			}}, nil
		},
	}))

	return reg
}

func TestExpandFamilyUnitsFiltersAndHolds(t *testing.T) {
	f := func(s string) MemoryFile { return MemoryFile{Data: []byte(s)} }
	files := map[string]MemoryFile{
		"pkgs/parent/pkg.json":            f(`{"name":"@acme/parent_pkg"}`),
		"pkgs/parent/main.go":             f("package parent\n"),
		"pkgs/parent/child/pkg.json":      f(`{"name":"@acme/child_pkg"}`),
		"pkgs/parent/child/child_test.go": f("package child\n"),
		"pkgs/legacy/pkg.json":            f(`{"name":"legacy"}`),
		"pkgs/legacy/legacy_test.go":      f("package legacy\n"),
		"pkgs/solo/pkg.json":              f(`{"name":"solo"}`),
		"pkgs/solo/unit_test.go":          f("package solo\n"),
	}
	reg := familyTestRegistry(t, nil)
	tree := MemoryTree(FormatSHA1, files)

	// holds excludes parent (its nested child has *_test.go, not parent itself),
	// exclude drops legacy, leaving child-pkg and solo.
	units, err := ExpandFamilyUnits(reg, tree, "test", tasks.FamilyOver{
		Kind:    "fake-pkg",
		Spec:    json.RawMessage(`{"root":"pkgs"}`),
		Include: []string{"pkgs/**"},
		Exclude: []string{"pkgs/legacy"},
		Holds:   []string{"**/*_test.go"},
	}, nil, nil)
	require.NoError(t, err)
	require.Len(t, units, 2)
	require.Equal(t, "child-pkg", units[0].Unit)
	require.Equal(t, "test-child-pkg", units[0].Member)
	require.Equal(t, "pkgs/parent/child", units[0].Dir)
	require.Equal(t, "solo", units[1].Unit)
	require.Equal(t, "test-solo", units[1].Member)

	// Zero matched units without allowEmpty is refused.
	_, err = ExpandFamilyUnits(reg, tree, "test", tasks.FamilyOver{
		Kind:  "fake-pkg",
		Spec:  json.RawMessage(`{"root":"pkgs"}`),
		Holds: []string{"**/*.rs"},
	}, nil, nil)
	require.ErrorContains(t, err, `family test: over "fake-pkg" matched no units; set allowEmpty: true`)

	// Zero matched units with allowEmpty succeeds.
	empty, err := ExpandFamilyUnits(reg, tree, "test", tasks.FamilyOver{
		Kind:       "fake-pkg",
		Spec:       json.RawMessage(`{"root":"pkgs"}`),
		Holds:      []string{"**/*.rs"},
		AllowEmpty: true,
	}, nil, nil)
	require.NoError(t, err)
	require.Empty(t, empty)
}

func TestExpandFamilyUnitsNamingModesAndCollisions(t *testing.T) {
	f := func(s string) MemoryFile { return MemoryFile{Data: []byte(s)} }
	reg := familyTestRegistry(t, nil)

	t.Run("manifest naming normalizes scope and underscores", func(t *testing.T) {
		tree := MemoryTree(FormatSHA1, map[string]MemoryFile{
			"pkgs/a/pkg.json": f(`{"name":"@acme/shop_api"}`),
			"pkgs/b/pkg.json": f(`{"name":"core_lib"}`),
		})
		units, err := ExpandFamilyUnits(reg, tree, "build", tasks.FamilyOver{
			Kind: "fake-pkg",
			Spec: json.RawMessage(`{"root":"pkgs"}`),
			Name: tasks.FamilyNameManifest,
		}, nil, nil)
		require.NoError(t, err)
		require.Equal(t, []string{"core-lib", "shop-api"}, []string{units[0].Unit, units[1].Unit})
	})

	t.Run("manifest naming refuses unit without manifest name", func(t *testing.T) {
		tree := MemoryTree(FormatSHA1, map[string]MemoryFile{
			"pkgs/a/pkg.json": f(`{}`),
		})
		_, err := ExpandFamilyUnits(reg, tree, "build", tasks.FamilyOver{
			Kind: "fake-pkg",
			Spec: json.RawMessage(`{"root":"pkgs"}`),
			Name: tasks.FamilyNameManifest,
		}, nil, nil)
		require.ErrorContains(t, err, `unit at "pkgs/a" has no manifest name for over.name "manifest"`)
	})

	t.Run("dir naming derives relative to root and refuses root unit", func(t *testing.T) {
		tree := MemoryTree(FormatSHA1, map[string]MemoryFile{
			"pkgs/team/api_srv/pkg.json": f(`{"name":"ignored"}`),
		})
		units, err := ExpandFamilyUnits(reg, tree, "build", tasks.FamilyOver{
			Kind: "fake-pkg",
			Spec: json.RawMessage(`{"root":"pkgs"}`),
			Name: tasks.FamilyNameDir,
		}, nil, nil)
		require.NoError(t, err)
		require.Equal(t, "team-api-srv", units[0].Unit)

		// Root unit cannot use name: "dir".
		rootTree := MemoryTree(FormatSHA1, map[string]MemoryFile{
			"pkg.json": f(`{"name":"root-app"}`),
		})
		_, err = ExpandFamilyUnits(reg, rootTree, "build", tasks.FamilyOver{
			Kind: "fake-pkg",
			Name: tasks.FamilyNameDir,
		}, nil, nil)
		require.ErrorContains(t, err, `root unit "." cannot use name "dir"`)

		// Same root unit succeeds under name: "manifest".
		units, err = ExpandFamilyUnits(reg, rootTree, "build", tasks.FamilyOver{
			Kind: "fake-pkg",
			Name: tasks.FamilyNameManifest,
		}, nil, nil)
		require.NoError(t, err)
		require.Equal(t, "root-app", units[0].Unit)
		require.Equal(t, "", units[0].Dir)
	})

	t.Run("file-based Dockerfile naming", func(t *testing.T) {
		tree := MemoryTree(FormatSHA1, map[string]MemoryFile{
			"docker/api.Dockerfile":          f("FROM scratch\n"),
			"docker/Dockerfile.worker_svc":   f("FROM scratch\n"),
			"docker/billing/Dockerfile":      f("FROM scratch\n"),
			"docker/billing/job.dockerfile":  f("FROM scratch\n"),
			"docker/tools/dockerfile.helper": f("FROM scratch\n"),
		})
		units, err := ExpandFamilyUnits(reg, tree, "img", tasks.FamilyOver{
			Kind: "fake-image",
			Spec: json.RawMessage(`{"paths":["docker/**"]}`),
		}, nil, nil)
		require.NoError(t, err)
		got := make([]string, len(units))
		for i, u := range units {
			got[i] = u.Unit
		}
		require.Equal(t, []string{"api", "billing", "billing-job", "tools-helper", "worker-svc"}, got)

		// Root Dockerfile has no dir name and is refused.
		rootTree := MemoryTree(FormatSHA1, map[string]MemoryFile{
			"Dockerfile": f("FROM scratch\n"),
		})
		_, err = ExpandFamilyUnits(reg, rootTree, "img", tasks.FamilyOver{
			Kind: "fake-image",
			Spec: json.RawMessage(`{"paths":["**"]}`),
		}, nil, nil)
		require.ErrorContains(t, err, `root Dockerfile "Dockerfile" has no directory name`)
	})

	t.Run("duplicate unit name collision refused naming both locations", func(t *testing.T) {
		tree := MemoryTree(FormatSHA1, map[string]MemoryFile{
			"pkgs/a/pkg.json": f(`{"name":"@team1/api"}`),
			"pkgs/b/pkg.json": f(`{"name":"@team2/api"}`),
		})
		_, err := ExpandFamilyUnits(reg, tree, "build", tasks.FamilyOver{
			Kind: "fake-pkg",
			Spec: json.RawMessage(`{"root":"pkgs"}`),
		}, nil, nil)
		require.ErrorContains(t, err, `duplicate unit name "api"`)
		require.ErrorContains(t, err, "pkgs/a")
		require.ErrorContains(t, err, "pkgs/b")
	})

	t.Run("member vs task and member vs other family collisions refused", func(t *testing.T) {
		tree := MemoryTree(FormatSHA1, map[string]MemoryFile{
			"python/bar-baz/pyproject.toml": f(""),
			"python/baz/pyproject.toml":     f(""),
		})

		// Member collides with hand-written task.
		file1 := &tasks.File{
			Version:  tasks.FileVersion,
			Image:    testImage,
			Platform: "linux/amd64",
			Tasks: map[string]tasks.Task{
				"foo-baz": {Run: []string{"true"}, Hermetic: true},
			},
			Families: map[string]tasks.Family{
				"foo": {
					Over:     tasks.FamilyOver{Kind: tasks.InputPath, Spec: json.RawMessage(`{"paths":["python/*"],"marker":"pyproject.toml"}`)},
					Run:      []string{"true"},
					Hermetic: true,
				},
			},
		}
		_, err := Plan(PlanInput{Registry: reg, File: file1, Tree: tree, Format: FormatSHA1, Commit: commitA})
		require.ErrorContains(t, err, "family foo: expanded task foo-baz collides with task foo-baz")

		// Member of family "foo" (unit "bar-baz") collides with member of family "foo-bar" (unit "baz").
		file2 := &tasks.File{
			Version:  tasks.FileVersion,
			Image:    testImage,
			Platform: "linux/amd64",
			Tasks:    map[string]tasks.Task{},
			Families: map[string]tasks.Family{
				"foo": {
					Over:     tasks.FamilyOver{Kind: tasks.InputPath, Spec: json.RawMessage(`{"paths":["python/*"],"marker":"pyproject.toml"}`), Include: []string{"python/bar-baz"}},
					Run:      []string{"true"},
					Hermetic: true,
				},
				"foo-bar": {
					Over:     tasks.FamilyOver{Kind: tasks.InputPath, Spec: json.RawMessage(`{"paths":["python/*"],"marker":"pyproject.toml"}`), Include: []string{"python/baz"}},
					Run:      []string{"true"},
					Hermetic: true,
				},
			},
		}
		_, err = Plan(PlanInput{Registry: reg, File: file2, Tree: tree, Format: FormatSHA1, Commit: commitA})
		require.ErrorContains(t, err, "expanded task foo-bar-baz collides with expanded task foo-bar-baz from family foo")

		// Member of family "foo" (unit "baz") collides with declared task family "foo-baz".
		file3 := &tasks.File{
			Version:  tasks.FileVersion,
			Image:    testImage,
			Platform: "linux/amd64",
			Tasks:    map[string]tasks.Task{},
			Families: map[string]tasks.Family{
				"foo": {
					Over:     tasks.FamilyOver{Kind: tasks.InputPath, Spec: json.RawMessage(`{"paths":["python/*"],"marker":"pyproject.toml"}`), Include: []string{"python/baz"}},
					Run:      []string{"true"},
					Hermetic: true,
				},
				"foo-baz": {
					Over:     tasks.FamilyOver{Kind: tasks.InputPath, Spec: json.RawMessage(`{"paths":["python/*"],"marker":"pyproject.toml"}`), Include: []string{"python/bar-baz"}},
					Run:      []string{"true"},
					Hermetic: true,
				},
			},
		}
		_, err = Plan(PlanInput{Registry: reg, File: file3, Tree: tree, Format: FormatSHA1, Commit: commitA})
		require.ErrorContains(t, err, "family foo: expanded task foo-baz collides with task family foo-baz")
	})
}

func TestFamilyPlaceholders(t *testing.T) {
	f := func(s string) MemoryFile { return MemoryFile{Data: []byte(s)} }
	reg := familyTestRegistry(t, nil)

	t.Run("substitutes placeholders while preserving shell vars and JSON braces", func(t *testing.T) {
		tree := MemoryTree(FormatSHA1, map[string]MemoryFile{
			"pkg.json": f(`{"name":"root-app"}`),
			"main.go":  f("package main\n"),
		})
		file := &tasks.File{
			Version:  tasks.FileVersion,
			Image:    testImage,
			Platform: "linux/amd64",
			Tasks:    map[string]tasks.Task{},
			Families: map[string]tasks.Family{
				"build": {
					Over: tasks.FamilyOver{Kind: "fake-pkg", Name: tasks.FamilyNameManifest},
					Run:  []string{"sh", "-c", `echo "${HOME}" '{"a":1}' {unit} {unit.dir} {unit.file}`},
					Env: map[string]string{
						"UNIT": "{unit}",
						"DIR":  "{unit.dir}",
						"FILE": "{unit.file}",
						"RAW":  "${KEEP_ME}",
					},
					Outputs: []tasks.Output{
						{Name: "dist", Kind: tasks.OutputPaths, Paths: []string{"{unit.dir}/out/{unit}"}},
					},
					Hermetic: true,
				},
			},
		}
		plan, err := Plan(PlanInput{Registry: reg, File: file, Tree: tree, Format: FormatSHA1, Commit: commitA})
		require.NoError(t, err)
		pt := plan.Tasks["build-root-app"]
		require.Equal(t, "build", pt.Family)
		require.Equal(t, "root-app", pt.Unit)
		require.Equal(t, ".", pt.UnitDir)
		require.Equal(t, "pkg.json", pt.UnitFile)
		require.Equal(t, []string{"sh", "-c", `echo "${HOME}" '{"a":1}' root-app . pkg.json`}, pt.Run)
		require.Equal(t, map[string]string{
			"UNIT": "root-app",
			"DIR":  ".",
			"FILE": "pkg.json",
			"RAW":  "${KEEP_ME}",
		}, pt.Env)
		require.Equal(t, []tasks.Output{{Name: "dist", Kind: tasks.OutputPaths, Paths: []string{"out/root-app"}}}, pt.Outputs)

		raw, err := plan.Encode()
		require.NoError(t, err)
		_, err = tasks.DecodePlan(raw)
		require.NoError(t, err)
	})

	t.Run("unknown placeholder refused", func(t *testing.T) {
		tree := MemoryTree(FormatSHA1, map[string]MemoryFile{"pkgs/a/pkg.json": f(`{"name":"a"}`)})
		file := &tasks.File{
			Version: tasks.FileVersion, Image: testImage, Platform: "linux/amd64",
			Tasks: map[string]tasks.Task{},
			Families: map[string]tasks.Family{
				"build": {
					Over:     tasks.FamilyOver{Kind: "fake-pkg"},
					Run:      []string{"echo", "{crate}"},
					Hermetic: true,
				},
			},
		}
		_, err := Plan(PlanInput{Registry: reg, File: file, Tree: tree, Format: FormatSHA1, Commit: commitA})
		require.ErrorContains(t, err, `unknown placeholder "{crate}"`)
	})

	t.Run("unit.file refused when unit has no file", func(t *testing.T) {
		tree := MemoryTree(FormatSHA1, testFiles())
		file := &tasks.File{
			Version: tasks.FileVersion, Image: testImage, Platform: "linux/amd64",
			Tasks: map[string]tasks.Task{},
			Families: map[string]tasks.Family{
				"check": {
					Over:     tasks.FamilyOver{Kind: "no-file"},
					Run:      []string{"cat", "{unit.file}"},
					Hermetic: true,
				},
			},
		}
		_, err := Plan(PlanInput{Registry: reg, File: file, Tree: tree, Format: FormatSHA1, Commit: commitA})
		require.ErrorContains(t, err, `placeholder "{unit.file}" requires a unit file`)
	})

	t.Run("expanded output path fails CheckPattern when it cleans to dot or escapes repo", func(t *testing.T) {
		tree := MemoryTree(FormatSHA1, map[string]MemoryFile{"pkg.json": f(`{"name":"root-app"}`)})
		for _, badPath := range []string{"{unit.dir}", "{unit.dir}/../escape"} {
			file := &tasks.File{
				Version: tasks.FileVersion, Image: testImage, Platform: "linux/amd64",
				Tasks: map[string]tasks.Task{},
				Families: map[string]tasks.Family{
					"build": {
						Over:     tasks.FamilyOver{Kind: "fake-pkg", Name: tasks.FamilyNameManifest},
						Run:      []string{"true"},
						Outputs:  []tasks.Output{{Name: "out", Kind: tasks.OutputPaths, Paths: []string{badPath}}},
						Hermetic: true,
					},
				},
			}
			_, err := Plan(PlanInput{Registry: reg, File: file, Tree: tree, Format: FormatSHA1, Commit: commitA})
			require.ErrorContains(t, err, "leaves the repository or names all of it", badPath)
		}
	})
}

// TestFamilyMemberMatchesHandWrittenTaskKey proves a family member produces the
// EXACT same WorkHash and Key as an equivalent hand-written task.
func TestFamilyMemberMatchesHandWrittenTaskKey(t *testing.T) {
	files := testFiles()
	files["python/billing/pyproject.toml"] = MemoryFile{Data: []byte("[project]\nname = \"billing\"\n")}
	files["python/billing/app.py"] = MemoryFile{Data: []byte("print('hi')\n")}
	reg := testRegistry(t)
	tree := MemoryTree(FormatSHA1, files)

	handWritten := &tasks.File{
		Version:  tasks.FileVersion,
		Image:    testImage,
		Platform: "linux/amd64",
		Tasks: map[string]tasks.Task{
			"schema-build-shop-api": {
				Run: []string{"superschematic", "build", "schemas/services/shop-api"},
				Inputs: []tasks.Input{
					{Kind: tasks.InputPath, Spec: json.RawMessage(`{"paths":["go.mod"]}`)},
					{Kind: tasks.InputSchema, Spec: json.RawMessage(`{"root":"schemas","service":"shop-api"}`)},
				},
				Outputs:  []tasks.Output{{Name: "generated", Kind: tasks.OutputPaths, Paths: []string{"schemas/dist/shop-api"}}},
				Env:      map[string]string{"SVC": "shop-api", "DIR": "schemas/services/shop-api"},
				Hermetic: true,
			},
			"py-test-billing": {
				Run: []string{"pytest", "python/billing"},
				Inputs: []tasks.Input{
					{Kind: tasks.InputPath, Spec: json.RawMessage(`{"paths":["go.mod"]}`)},
					{Kind: tasks.InputPath, Spec: json.RawMessage(`{"paths":["python/billing"]}`)},
				},
				Uses:     []tasks.Use{{Task: "schema-build-shop-api", Output: "generated"}},
				Hermetic: true,
			},
		},
	}

	asFamilies := &tasks.File{
		Version:  tasks.FileVersion,
		Image:    testImage,
		Platform: "linux/amd64",
		Tasks:    map[string]tasks.Task{},
		Families: map[string]tasks.Family{
			"schema-build": {
				Over: tasks.FamilyOver{
					Kind:    tasks.InputSchema,
					Spec:    json.RawMessage(`{"root":"schemas"}`),
					Include: []string{"schemas/services/shop-api"},
				},
				Run:      []string{"superschematic", "build", "{unit.dir}"},
				Inputs:   []tasks.Input{{Kind: tasks.InputPath, Spec: json.RawMessage(`{"paths":["go.mod"]}`)}},
				Outputs:  []tasks.Output{{Name: "generated", Kind: tasks.OutputPaths, Paths: []string{"schemas/dist/{unit}"}}},
				Env:      map[string]string{"SVC": "{unit}", "DIR": "{unit.dir}"},
				Hermetic: true,
			},
			"py-test": {
				Over: tasks.FamilyOver{
					Kind: tasks.InputPath,
					Spec: json.RawMessage(`{"paths":["python/*"],"marker":"pyproject.toml"}`),
				},
				Run:      []string{"pytest", "{unit.dir}"},
				Inputs:   []tasks.Input{{Kind: tasks.InputPath, Spec: json.RawMessage(`{"paths":["go.mod"]}`)}},
				Uses:     []tasks.Use{{Family: "schema-build", Output: "generated"}},
				Hermetic: true,
			},
		},
	}

	handPlan, err := Plan(PlanInput{Registry: reg, File: handWritten, Tree: tree, Format: FormatSHA1, Commit: commitA})
	require.NoError(t, err)
	famPlan, err := Plan(PlanInput{Registry: reg, File: asFamilies, Tree: tree, Format: FormatSHA1, Commit: commitA})
	require.NoError(t, err)

	for _, name := range []string{"schema-build-shop-api", "py-test-billing"} {
		require.Equal(t, handPlan.Tasks[name].WorkHash, famPlan.Tasks[name].WorkHash, name+" WorkHash must match")
		require.Equal(t, *handPlan.Tasks[name].Key, *famPlan.Tasks[name].Key, name+" Key must match")
		require.Equal(t, handPlan.Tasks[name].Inputs, famPlan.Tasks[name].Inputs, name+" Inputs must match")
		// Hand-written task omits family fields; family member populates them.
		require.Empty(t, handPlan.Tasks[name].Family)
		require.Empty(t, handPlan.Tasks[name].Run)
		require.NotEmpty(t, famPlan.Tasks[name].Family)
		require.NotEmpty(t, famPlan.Tasks[name].Unit)
		require.NotEmpty(t, famPlan.Tasks[name].UnitDir)
		require.NotEmpty(t, famPlan.Tasks[name].Run)
	}
}

func TestFamilyEdgesByUnitAndWholeFamily(t *testing.T) {
	f := func(s string) MemoryFile { return MemoryFile{Data: []byte(s)} }
	files := map[string]MemoryFile{
		"pkgs/a/pkg.json":    f(`{"name":"alpha"}`),
		"pkgs/a/a_test.go":   f("package a\n"),
		"pkgs/b/pkg.json":    f(`{"name":"beta"}`),
		"pkgs/b/main.go":     f("package b\n"),
		"scripts/release.sh": f("#!/bin/sh\n"),
	}
	reg := familyTestRegistry(t, nil)
	tree := MemoryTree(FormatSHA1, files)

	// build has [alpha, beta]; test has only [alpha] (due to holds).
	// verify uses test by: "unit" with optional: true -> alpha gets edge, beta gets none.
	file := &tasks.File{
		Version:  tasks.FileVersion,
		Image:    testImage,
		Platform: "linux/amd64",
		Tasks: map[string]tasks.Task{
			"release": {
				Run:      []string{"scripts/release.sh"},
				Inputs:   []tasks.Input{{Kind: tasks.InputPath, Spec: json.RawMessage(`{"paths":["scripts/release.sh"]}`)}},
				Uses:     []tasks.Use{{Family: "build", Output: "bin"}},
				After:    []string{"verify"},
				Hermetic: true,
			},
		},
		Families: map[string]tasks.Family{
			"build": {
				Over:     tasks.FamilyOver{Kind: "fake-pkg", Spec: json.RawMessage(`{"root":"pkgs"}`)},
				Run:      []string{"build", "{unit}"},
				Outputs:  []tasks.Output{{Name: "bin", Kind: tasks.OutputPaths, Paths: []string{"dist/{unit}"}}},
				Hermetic: true,
			},
			"test": {
				Over:     tasks.FamilyOver{Kind: "fake-pkg", Spec: json.RawMessage(`{"root":"pkgs"}`), Holds: []string{"**/*_test.go"}},
				Run:      []string{"test", "{unit}"},
				Uses:     []tasks.Use{{Family: "build", Output: "bin", By: tasks.EdgeByUnit}},
				Outputs:  []tasks.Output{{Name: "report", Kind: tasks.OutputValue}},
				Hermetic: true,
			},
			"verify": {
				Over:     tasks.FamilyOver{Kind: "fake-pkg", Spec: json.RawMessage(`{"root":"pkgs"}`)},
				Run:      []string{"verify", "{unit}"},
				Uses:     []tasks.Use{{Family: "test", Output: "report", By: tasks.EdgeByUnit, Optional: true}},
				After:    []tasks.FamilyAfter{{Family: "test", By: tasks.EdgeByUnit, Optional: true}},
				Hermetic: true,
			},
		},
	}

	plan, err := Plan(PlanInput{Registry: reg, File: file, Tree: tree, Format: FormatSHA1, Commit: commitA})
	require.NoError(t, err)
	require.Equal(t, []tasks.Use{{Task: "build-alpha", Output: "bin"}}, plan.Tasks["test-alpha"].Uses)
	require.Equal(t, []tasks.Use{{Task: "test-alpha", Output: "report"}}, plan.Tasks["verify-alpha"].Uses)
	require.Equal(t, []string{"test-alpha"}, plan.Tasks["verify-alpha"].After)
	require.Empty(t, plan.Tasks["verify-beta"].Uses)
	require.Empty(t, plan.Tasks["verify-beta"].After)
	require.Equal(t, []tasks.Use{
		{Task: "build-alpha", Output: "bin"},
		{Task: "build-beta", Output: "bin"},
	}, plan.Tasks["release"].Uses)
	require.Equal(t, []string{"verify-alpha", "verify-beta"}, plan.Tasks["release"].After)

	// Without optional: true, verify-beta fails because test has no unit "beta".
	strictUses := file.Families["verify"]
	strictUses.Uses = []tasks.Use{{Family: "test", Output: "report", By: tasks.EdgeByUnit}}
	file.Families["verify"] = strictUses
	_, err = Plan(PlanInput{Registry: reg, File: file, Tree: tree, Format: FormatSHA1, Commit: commitA})
	require.ErrorContains(t, err, `member verify-beta uses output report of family test by unit, which has no unit "beta"`)

	// Same for non-optional after by: "unit".
	strictUses.Uses = nil
	strictUses.After = []tasks.FamilyAfter{{Family: "test", By: tasks.EdgeByUnit}}
	file.Families["verify"] = strictUses
	_, err = Plan(PlanInput{Registry: reg, File: file, Tree: tree, Format: FormatSHA1, Commit: commitA})
	require.ErrorContains(t, err, `member verify-beta comes after family test by unit, which has no unit "beta"`)
}

func TestFamilyCoveringUsesAndContentKeyedPreKey(t *testing.T) {
	f := func(s string) MemoryFile { return MemoryFile{Data: []byte(s)} }
	files := testFiles()
	// Three packages:
	//   - svc-one depends on generated shop-db (no transitive schema deps)
	//   - svc-both depends on generated shop-api (which imports shop-db)
	//   - svc-none has no generated dependencies at all
	files["pkgs/svc-one/pkg.json"] = f(`{"name":"svc-one"}`)
	files["pkgs/svc-one/deps.txt"] = f("schemas/dist/types/go/shop-db\n")
	files["pkgs/svc-both/pkg.json"] = f(`{"name":"svc-both"}`)
	files["pkgs/svc-both/deps.txt"] = f("schemas/dist/types/go/shop-api\n")
	files["pkgs/svc-none/pkg.json"] = f(`{"name":"svc-none"}`)

	reg := familyTestRegistry(t, nil)
	tree := MemoryTree(FormatSHA1, files)

	file := &tasks.File{
		Version:  tasks.FileVersion,
		Image:    testImage,
		Platform: "linux/amd64",
		Tasks:    map[string]tasks.Task{},
		Families: map[string]tasks.Family{
			"schema-build": {
				Over: tasks.FamilyOver{Kind: tasks.InputSchema, Spec: json.RawMessage(`{"root":"schemas"}`)},
				Run:  []string{"superschematic", "build", "{unit.dir}"},
				Outputs: []tasks.Output{{
					Name:  "generated",
					Kind:  tasks.OutputPaths,
					Paths: []string{"schemas/dist/types/go/{unit}"},
					KeyBy: tasks.OutputKeyByContent,
				}},
				Hermetic: true,
			},
			"pkg-test": {
				Over:     tasks.FamilyOver{Kind: "fake-pkg", Spec: json.RawMessage(`{"root":"pkgs"}`)},
				Run:      []string{"test", "{unit.dir}"},
				Uses:     []tasks.Use{{Family: "schema-build", Output: "generated", By: tasks.EdgeByCovering}},
				Hermetic: true,
			},
		},
	}

	timings := &Timings{}
	plan, err := Plan(PlanInput{Registry: reg, File: file, Tree: tree, Format: FormatSHA1, Commit: commitA, Timings: timings})
	require.NoError(t, err)

	// svc-one awaits only schema-build-shop-db (by content).
	one := plan.Tasks["pkg-test-svc-one"]
	require.Nil(t, one.Key)
	require.NotNil(t, one.PreKey)
	require.Equal(t, []tasks.Use{{Task: "schema-build-shop-db", Output: "generated"}}, one.Uses)
	require.Equal(t, []tasks.Await{{Task: "schema-build-shop-db", Output: "generated", By: tasks.AwaitByContent}}, one.Awaits)

	// svc-both awaits both schema-build-shop-api and its transitive schema dep shop-db (excluding unrelated shop).
	both := plan.Tasks["pkg-test-svc-both"]
	require.Nil(t, both.Key)
	require.NotNil(t, both.PreKey)
	require.Equal(t, []tasks.Use{
		{Task: "schema-build-shop-api", Output: "generated"},
		{Task: "schema-build-shop-db", Output: "generated"},
	}, both.Uses)
	require.Equal(t, []tasks.Await{
		{Task: "schema-build-shop-api", Output: "generated", By: tasks.AwaitByContent},
		{Task: "schema-build-shop-db", Output: "generated", By: tasks.AwaitByContent},
	}, both.Awaits)

	// svc-none matched 0 covering members -> ready Key, no Uses, no Awaits!
	none := plan.Tasks["pkg-test-svc-none"]
	require.NotNil(t, none.Key)
	require.Nil(t, none.PreKey)
	require.Empty(t, none.Uses)
	require.Empty(t, none.Awaits)

	// Timings did not double-count fake-pkg inputs despite pre-resolving for covering.
	require.Equal(t, 3, timings.Kinds["fake-pkg"].Inputs)
	require.Equal(t, 3, timings.Kinds["fake-pkg"].Resolved)

	// Ambiguous covering (>1 member covers the same generated path) is refused.
	ambig := *file
	ambig.Families = map[string]tasks.Family{
		"schema-build": {
			Over: tasks.FamilyOver{Kind: tasks.InputSchema, Spec: json.RawMessage(`{"root":"schemas"}`)},
			Run:  []string{"superschematic", "build", "{unit.dir}"},
			Outputs: []tasks.Output{{
				Name:  "generated",
				Kind:  tasks.OutputPaths,
				Paths: []string{"schemas/dist/types/go"}, // every member claims the whole dir!
			}},
			Hermetic: true,
		},
		"pkg-test": file.Families["pkg-test"],
	}
	_, err = Plan(PlanInput{Registry: reg, File: &ambig, Tree: tree, Format: FormatSHA1, Commit: commitA})
	require.ErrorContains(t, err, "covered by output generated of multiple members of family schema-build")
	require.ErrorContains(t, err, "schema-build-shop-api")
	require.ErrorContains(t, err, "schema-build-shop-db")

	// Generated path covered by 0 members fails normal covered() check.
	files["pkgs/svc-none/deps.txt"] = f("schemas/dist/types/go/no-such-svc\n")
	_, err = Plan(PlanInput{Registry: reg, File: file, Tree: MemoryTree(FormatSHA1, files), Format: FormatSHA1, Commit: commitA})
	require.ErrorContains(t, err, "no-such-svc, which no tracked file of the commit holds and no task's output covers")
}

func TestPlanSingleTaskCoveringUses(t *testing.T) {
	f := func(s string) MemoryFile { return MemoryFile{Data: []byte(s)} }
	files := map[string]MemoryFile{
		"schemas/app/schema.config.ts": f("export default {};\n"),
		"pkgs/consumer/pkg.json":       f(`{"name":"consumer"}`),
		"pkgs/consumer/deps.txt":       f("schemas/dist/app/types\n"),
		"pkgs/independent/pkg.json":    f(`{"name":"independent"}`),
	}
	reg := familyTestRegistry(t, nil)
	tree := MemoryTree(FormatSHA1, files)

	// 1. @taskFamily using a single @task producer with by: "covering".
	fileWithFam := &tasks.File{
		Version:  tasks.FileVersion,
		Image:    testImage,
		Platform: "linux/amd64",
		Tasks: map[string]tasks.Task{
			"schema-build": {
				Run:    []string{"superschematic", "build-all", "schemas"},
				Inputs: []tasks.Input{{Kind: "path", Spec: json.RawMessage(`{"paths":["schemas/**"]}`)}},
				Outputs: []tasks.Output{{
					Name:  "generated",
					Kind:  tasks.OutputPaths,
					Paths: []string{"schemas/dist/**"},
					KeyBy: tasks.OutputKeyByContent,
				}},
				Hermetic: true,
			},
		},
		Families: map[string]tasks.Family{
			"pkg-test": {
				Over:     tasks.FamilyOver{Kind: "fake-pkg"},
				Run:      []string{"test", "{unit}"},
				Inputs:   []tasks.Input{{Kind: "fake-pkg", Spec: json.RawMessage(`{"dir":"{unit.dir}"}`)}},
				Uses:     []tasks.Use{{Task: "schema-build", Output: "generated", By: tasks.EdgeByCovering}},
				Hermetic: true,
			},
		},
	}

	plan, err := Plan(PlanInput{Registry: reg, File: fileWithFam, Tree: tree, Format: FormatSHA1, Commit: commitA})
	require.NoError(t, err)

	consumer := plan.Tasks["pkg-test-consumer"]
	require.Nil(t, consumer.Key)
	require.NotNil(t, consumer.PreKey)
	require.Equal(t, []tasks.Use{{Task: "schema-build", Output: "generated"}}, consumer.Uses)
	require.Equal(t, []tasks.Await{{Task: "schema-build", Output: "generated", By: tasks.AwaitByContent}}, consumer.Awaits)

	independent := plan.Tasks["pkg-test-independent"]
	require.NotNil(t, independent.Key)
	require.Nil(t, independent.PreKey)
	require.Empty(t, independent.Uses)
	require.Empty(t, independent.Awaits)

	// 2. Standalone @task consumers (no families in the file at all) using a
	// single @task producer with by: "covering".
	filePlain := &tasks.File{
		Version:  tasks.FileVersion,
		Image:    testImage,
		Platform: "linux/amd64",
		Tasks: map[string]tasks.Task{
			"schema-build": fileWithFam.Tasks["schema-build"],
			"app-consumer": {
				Run:      []string{"test", "consumer"},
				Inputs:   []tasks.Input{{Kind: "fake-pkg", Spec: json.RawMessage(`{"dir":"pkgs/consumer"}`)}},
				Uses:     []tasks.Use{{Task: "schema-build", Output: "generated", By: tasks.EdgeByCovering}},
				Hermetic: true,
			},
			"app-independent": {
				Run:      []string{"test", "independent"},
				Inputs:   []tasks.Input{{Kind: "fake-pkg", Spec: json.RawMessage(`{"dir":"pkgs/independent"}`)}},
				Uses:     []tasks.Use{{Task: "schema-build", Output: "generated", By: tasks.EdgeByCovering}},
				Hermetic: true,
			},
		},
	}

	plainPlan, err := Plan(PlanInput{Registry: reg, File: filePlain, Tree: tree, Format: FormatSHA1, Commit: commitA})
	require.NoError(t, err)
	require.Equal(t, []tasks.Use{{Task: "schema-build", Output: "generated"}}, plainPlan.Tasks["app-consumer"].Uses)
	require.Empty(t, plainPlan.Tasks["app-independent"].Uses)
	require.NotNil(t, plainPlan.Tasks["app-independent"].Key)
}

func TestFamilyUnitSectionsMergeAndStaleOverride(t *testing.T) {
	reg := testRegistry(t)
	tree := MemoryTree(FormatSHA1, testFiles())

	file := &tasks.File{
		Version:  tasks.FileVersion,
		Image:    testImage,
		Platform: "linux/amd64",
		Tasks:    map[string]tasks.Task{},
		Families: map[string]tasks.Family{
			"schema-build": {
				Over:     tasks.FamilyOver{Kind: tasks.InputSchema, Spec: json.RawMessage(`{"root":"schemas"}`)},
				Run:      []string{"superschematic", "build", "{unit.dir}"},
				Hermetic: true,
				Sections: map[string]json.RawMessage{
					"forge":  json.RawMessage(`{"tier":"pr","timeoutSeconds":120}`),
					"github": json.RawMessage(`{"runsOn":"ubuntu-24.04"}`),
				},
				UnitSections: map[string]map[string]json.RawMessage{
					"shop-api": {
						"forge": json.RawMessage(`{"timeoutSeconds":600}`),
						"extra": json.RawMessage(`{"gpu":true}`),
					},
				},
			},
		},
	}

	plan, err := Plan(PlanInput{Registry: reg, File: file, Tree: tree, Format: FormatSHA1, Commit: commitA})
	require.NoError(t, err)
	require.JSONEq(t, `{"tier":"pr","timeoutSeconds":600}`, string(plan.Tasks["schema-build-shop-api"].Sections["forge"]))
	require.JSONEq(t, `{"runsOn":"ubuntu-24.04"}`, string(plan.Tasks["schema-build-shop-api"].Sections["github"]))
	require.JSONEq(t, `{"gpu":true}`, string(plan.Tasks["schema-build-shop-api"].Sections["extra"]))
	require.JSONEq(t, `{"tier":"pr","timeoutSeconds":120}`, string(plan.Tasks["schema-build-shop-db"].Sections["forge"]))
	require.NotContains(t, plan.Tasks["schema-build-shop-db"].Sections, "extra")

	// Stale unit override (unit not among expanded units) is refused.
	fam := file.Families["schema-build"]
	fam.UnitSections = map[string]map[string]json.RawMessage{
		"deleted-svc": {"forge": json.RawMessage(`{"timeoutSeconds":300}`)},
	}
	file.Families["schema-build"] = fam
	_, err = Plan(PlanInput{Registry: reg, File: file, Tree: tree, Format: FormatSHA1, Commit: commitA})
	require.ErrorContains(t, err, `family schema-build: unitSections names unit "deleted-svc", which is not among the expanded units`)
}

func TestFamilyBaseMigrationAndGracefulMovedWorkspace(t *testing.T) {
	reg := testRegistry(t)
	files := testFiles()
	tree := MemoryTree(FormatSHA1, files)

	handWrittenBase := &tasks.File{
		Version:  tasks.FileVersion,
		Image:    testImage,
		Platform: "linux/amd64",
		Tasks: map[string]tasks.Task{
			"schema-build-shop-api": {
				Run:      []string{"superschematic", "build", "schemas/services/shop-api"},
				Inputs:   []tasks.Input{{Kind: tasks.InputSchema, Spec: json.RawMessage(`{"root":"schemas","service":"shop-api"}`)}},
				Hermetic: true,
			},
		},
	}
	familyHead := &tasks.File{
		Version:  tasks.FileVersion,
		Image:    testImage,
		Platform: "linux/amd64",
		Tasks:    map[string]tasks.Task{},
		Families: map[string]tasks.Family{
			"schema-build": {
				Over:     tasks.FamilyOver{Kind: tasks.InputSchema, Spec: json.RawMessage(`{"root":"schemas"}`)},
				Run:      []string{"superschematic", "build", "{unit.dir}"},
				Hermetic: true,
			},
		},
	}

	// Migrating hand-written task to an identical family member keeps the exact key and empty BaseWorkHash.
	noBase, err := Plan(PlanInput{Registry: reg, File: familyHead, Tree: tree, Format: FormatSHA1, Commit: commitA})
	require.NoError(t, err)
	migrated, err := Plan(PlanInput{Registry: reg, File: familyHead, Tree: tree, Format: FormatSHA1, Commit: commitA, Base: commitB, BaseFile: handWrittenBase})
	require.NoError(t, err)
	require.Empty(t, migrated.Tasks["schema-build-shop-api"].BaseWorkHash)
	require.Equal(t, *noBase.Tasks["schema-build-shop-api"].Key, *migrated.Tasks["schema-build-shop-api"].Key)

	// Editing the family vs base sets BaseWorkHash and changes the key.
	editedHead := &tasks.File{
		Version:  tasks.FileVersion,
		Image:    testImage,
		Platform: "linux/amd64",
		Tasks:    map[string]tasks.Task{},
		Families: map[string]tasks.Family{
			"schema-build": {
				Over:     tasks.FamilyOver{Kind: tasks.InputSchema, Spec: json.RawMessage(`{"root":"schemas"}`)},
				Run:      []string{"superschematic", "build", "--strict", "{unit.dir}"},
				Hermetic: true,
			},
		},
	}
	editedNoBase, err := Plan(PlanInput{Registry: reg, File: editedHead, Tree: tree, Format: FormatSHA1, Commit: commitA})
	require.NoError(t, err)
	editedWithBase, err := Plan(PlanInput{Registry: reg, File: editedHead, Tree: tree, Format: FormatSHA1, Commit: commitA, Base: commitB, BaseFile: familyHead})
	require.NoError(t, err)
	require.Equal(t, noBase.Tasks["schema-build-shop-api"].WorkHash, editedWithBase.Tasks["schema-build-shop-api"].BaseWorkHash)
	require.NotEqual(t, *editedNoBase.Tasks["schema-build-shop-api"].Key, *editedWithBase.Tasks["schema-build-shop-api"].Key)

	// BaseFile pointing at a moved/deleted schemas root + stale unitSections does not abort --base.
	movedBase := &tasks.File{
		Version:  tasks.FileVersion,
		Image:    testImage,
		Platform: "linux/amd64",
		Tasks:    map[string]tasks.Task{},
		Families: map[string]tasks.Family{
			"schema-build": {
				Over:     tasks.FamilyOver{Kind: tasks.InputSchema, Spec: json.RawMessage(`{"root":"old-schemas"}`)},
				Run:      []string{"superschematic", "build", "{unit.dir}"},
				Hermetic: true,
				UnitSections: map[string]map[string]json.RawMessage{
					"gone": {"forge": json.RawMessage(`{"tier":"pr"}`)},
				},
			},
		},
	}
	graceful, err := Plan(PlanInput{Registry: reg, File: familyHead, Tree: tree, Format: FormatSHA1, Commit: commitA, Base: commitB, BaseFile: movedBase})
	require.NoError(t, err)
	require.Empty(t, graceful.Tasks["schema-build-shop-api"].BaseWorkHash)
	require.Equal(t, *noBase.Tasks["schema-build-shop-api"].Key, *graceful.Tasks["schema-build-shop-api"].Key)
}

func TestFamilyUnitsMemoizationAndTimings(t *testing.T) {
	calls := map[string]int{}
	reg := familyTestRegistry(t, calls)
	f := func(s string) MemoryFile { return MemoryFile{Data: []byte(s)} }
	tree := MemoryTree(FormatSHA1, map[string]MemoryFile{
		"pkgs/a/pkg.json": f(`{"name":"alpha"}`),
		"pkgs/b/pkg.json": f(`{"name":"beta"}`),
	})

	file := &tasks.File{
		Version:  tasks.FileVersion,
		Image:    testImage,
		Platform: "linux/amd64",
		Tasks:    map[string]tasks.Task{},
		Families: map[string]tasks.Family{
			"lint": {
				Over:     tasks.FamilyOver{Kind: "fake-pkg", Spec: json.RawMessage(`{"root":"pkgs"}`)},
				Run:      []string{"lint", "{unit.dir}"},
				Hermetic: true,
			},
			"test": {
				Over:     tasks.FamilyOver{Kind: "fake-pkg", Spec: json.RawMessage(`{"root": "pkgs"}`)},
				Run:      []string{"test", "{unit.dir}"},
				Hermetic: true,
			},
		},
	}
	timings := &Timings{}
	_, err := Plan(PlanInput{Registry: reg, File: file, Tree: tree, Format: FormatSHA1, Commit: commitA, Timings: timings})
	require.NoError(t, err)
	require.Equal(t, 1, calls["fake-pkg"], "Units must be called once for identical kind+spec")
	require.NotNil(t, timings.Units["fake-pkg"])
	require.Equal(t, 2, timings.Units["fake-pkg"].Families)
	require.Equal(t, 1, timings.Units["fake-pkg"].Resolved)
	require.Equal(t, 2, timings.Units["fake-pkg"].Units)
}

func TestFamilyExcludeExactAndRoot(t *testing.T) {
	f := func(s string) MemoryFile { return MemoryFile{Data: []byte(s)} }
	files := map[string]MemoryFile{
		"pkg.json":                 f(`{"name":"root"}`),
		"pkgs/parent/pkg.json":     f(`{"name":"parent"}`),
		"pkgs/parent/sub/pkg.json": f(`{"name":"parent-sub"}`),
		"pkgs/other/pkg.json":      f(`{"name":"other"}`),
	}
	reg := familyTestRegistry(t, nil)
	tree := MemoryTree(FormatSHA1, files)

	// Exact exclude drops pkgs/parent without dropping nested pkgs/parent/sub.
	units, err := ExpandFamilyUnits(reg, tree, "test", tasks.FamilyOver{
		Kind:    "fake-pkg",
		Exclude: []string{"pkgs/parent", "."},
	}, nil, nil)
	require.NoError(t, err)
	require.Len(t, units, 2)
	require.Equal(t, "other", units[0].Unit)
	require.Equal(t, "parent-sub", units[1].Unit)

	// Recursive exclude with /** drops both pkgs/parent and pkgs/parent/sub.
	units, err = ExpandFamilyUnits(reg, tree, "test", tasks.FamilyOver{
		Kind:    "fake-pkg",
		Exclude: []string{"pkgs/parent/**", "."},
	}, nil, nil)
	require.NoError(t, err)
	require.Len(t, units, 1)
	require.Equal(t, "other", units[0].Unit)

	// Exact include "." selects only the root unit.
	units, err = ExpandFamilyUnits(reg, tree, "test", tasks.FamilyOver{
		Kind:    "fake-pkg",
		Include: []string{"."},
	}, nil, nil)
	require.NoError(t, err)
	require.Len(t, units, 1)
	require.Equal(t, "root", units[0].Unit)
}

func TestFamilyUnitOverridesAndKeyEquivalence(t *testing.T) {
	f := func(s string) MemoryFile { return MemoryFile{Data: []byte(s)} }
	tree := MemoryTree(FormatSHA1, map[string]MemoryFile{
		"pkgs/alpha/pkg.json": f(`{"name":"alpha"}`),
		"pkgs/beta/pkg.json":  f(`{"name":"beta"}`),
		"extra/fixture.txt":   f("fixture\n"),
		"shared.txt":          f("shared\n"),
	})
	reg := familyTestRegistry(t, nil)

	familyFile := &tasks.File{
		Version:  tasks.FileVersion,
		Image:    testImage,
		Platform: "linux/amd64",
		Tasks: map[string]tasks.Task{
			"prep": {
				Run:      []string{"prep"},
				Inputs:   []tasks.Input{{Kind: tasks.InputPath, Spec: json.RawMessage(`{"paths":["shared.txt"]}`)}},
				Outputs:  []tasks.Output{{Name: "out", Kind: tasks.OutputPaths, Paths: []string{"dist/prep"}}},
				Hermetic: true,
			},
			"lint": {
				Run:      []string{"lint"},
				Inputs:   []tasks.Input{{Kind: tasks.InputPath, Spec: json.RawMessage(`{"paths":["shared.txt"]}`)}},
				Hermetic: true,
			},
		},
		Families: map[string]tasks.Family{
			"check": {
				Over:     tasks.FamilyOver{Kind: "fake-pkg", Spec: json.RawMessage(`{"root":"pkgs"}`)},
				Run:      []string{"check", "{unit.dir}"},
				Env:      map[string]string{"BASE": "1", "MODE": "default"},
				Hermetic: true,
				Sections: map[string]json.RawMessage{"ci": json.RawMessage(`{"tier":"pr","timeout":60}`)},
				UnitOverrides: map[string]tasks.FamilyUnitOverride{
					"alpha": {
						Run:      []string{"custom-check", "{unit}", "{unit.dir}"},
						Inputs:   []tasks.Input{{Kind: tasks.InputPath, Spec: json.RawMessage(`{"paths":["extra/fixture.txt"]}`)}},
						Uses:     []tasks.Use{{Task: "prep", Output: "out"}},
						After:    []tasks.FamilyAfter{{Task: "lint"}},
						Env:      map[string]string{"MODE": "special-{unit}", "EXTRA": "yes"},
						Sections: map[string]json.RawMessage{"ci": json.RawMessage(`{"timeout":180}`)},
					},
				},
			},
		},
	}

	famPlan, err := Plan(PlanInput{Registry: reg, File: familyFile, Tree: tree, Format: FormatSHA1, Commit: commitA})
	require.NoError(t, err)

	alpha := famPlan.Tasks["check-alpha"]
	require.Equal(t, []string{"custom-check", "alpha", "pkgs/alpha"}, alpha.Run)
	require.Equal(t, map[string]string{"BASE": "1", "EXTRA": "yes", "MODE": "special-alpha"}, alpha.Env)
	require.Equal(t, []tasks.Use{{Task: "prep", Output: "out"}}, alpha.Uses)
	require.Equal(t, []string{"lint"}, alpha.After)
	require.JSONEq(t, `{"tier":"pr","timeout":180}`, string(alpha.Sections["ci"]))

	beta := famPlan.Tasks["check-beta"]
	require.Equal(t, []string{"check", "pkgs/beta"}, beta.Run)
	require.Equal(t, map[string]string{"BASE": "1", "MODE": "default"}, beta.Env)
	require.Empty(t, beta.Uses)
	require.Empty(t, beta.After)

	// Key equivalence: check-alpha matches a hand-written @task with identical expanded fields.
	handFile := &tasks.File{
		Version:  tasks.FileVersion,
		Image:    testImage,
		Platform: "linux/amd64",
		Tasks: map[string]tasks.Task{
			"prep": familyFile.Tasks["prep"],
			"lint": familyFile.Tasks["lint"],
			"check-alpha": {
				Run: []string{"custom-check", "alpha", "pkgs/alpha"},
				Inputs: []tasks.Input{
					{Kind: "fake-pkg", Spec: json.RawMessage(`{"dir":"pkgs/alpha"}`)},
					{Kind: tasks.InputPath, Spec: json.RawMessage(`{"paths":["extra/fixture.txt"]}`)},
				},
				Uses:     []tasks.Use{{Task: "prep", Output: "out"}},
				After:    []string{"lint"},
				Env:      map[string]string{"BASE": "1", "EXTRA": "yes", "MODE": "special-alpha"},
				Hermetic: true,
			},
		},
	}
	handPlan, err := Plan(PlanInput{Registry: reg, File: handFile, Tree: tree, Format: FormatSHA1, Commit: commitA})
	require.NoError(t, err)
	require.Equal(t, handPlan.Tasks["check-alpha"].WorkHash, alpha.WorkHash)
	require.Equal(t, *handPlan.Tasks["check-alpha"].Key, *alpha.Key)

	// Stale unitOverrides key fails strict plan.
	staleFile := *familyFile
	staleFile.Families = map[string]tasks.Family{
		"check": {
			Over:     tasks.FamilyOver{Kind: "fake-pkg", Spec: json.RawMessage(`{"root":"pkgs"}`)},
			Run:      []string{"check", "{unit.dir}"},
			Hermetic: true,
			UnitOverrides: map[string]tasks.FamilyUnitOverride{
				"ghost": {Run: []string{"custom"}},
			},
		},
	}
	_, err = Plan(PlanInput{Registry: reg, File: &staleFile, Tree: tree, Format: FormatSHA1, Commit: commitA})
	require.ErrorContains(t, err, `unitOverrides names unit "ghost"`)
}

func TestMultiPlatformExpansionAndCrossPlatformWiring(t *testing.T) {
	f := func(s string) MemoryFile { return MemoryFile{Data: []byte(s)} }
	reg := familyTestRegistry(t, nil)
	tree := MemoryTree(FormatSHA1, map[string]MemoryFile{
		"pkgs/alpha/pkg.json": f(`{"name":"alpha"}`),
		"pkgs/alpha/a.txt":    f("alpha"),
		"shared.txt":          f("shared"),
	})

	imgLinux := "sha256:6a1f0c5d2b7e4f8093a1c6d5e4b3a29187f6e5d4c3b2a1908f7e6d5c4b3a2918"
	tcDarwin := "sha256:1111111111111111111111111111111111111111111111111111111111111111"

	file := &tasks.File{
		Version:  tasks.FileVersion,
		Image:    imgLinux,
		Platform: "linux/amd64",
		Platforms: map[string]tasks.PlatformProfile{
			"darwin/arm64": {
				Toolchain: tcDarwin,
				Sections:  map[string]json.RawMessage{"ci": json.RawMessage(`{"runner":"mac","timeout":30}`)},
			},
			"linux/amd64": {
				Image:    imgLinux,
				Sections: map[string]json.RawMessage{"ci": json.RawMessage(`{"runner":"linux","timeout":20}`)},
			},
		},
		Tasks: map[string]tasks.Task{
			"build": {
				Run:       []string{"build", "--target", "{platform}", "--os", "{platform.os}", "--arch", "{platform.arch}"},
				Inputs:    []tasks.Input{{Kind: tasks.InputPath, Spec: json.RawMessage(`{"paths":["shared.txt"]}`)}},
				Outputs:   []tasks.Output{{Name: "bin", Kind: tasks.OutputPaths, Paths: []string{"dist/{platform.os}-{platform.arch}/app"}}},
				Env:       map[string]string{"TARGET": "{platform}", "SHELL_VAR": "${HOME}"},
				Platforms: []string{"darwin/arm64", "linux/amd64"},
				Hermetic:  true,
				Sections:  map[string]json.RawMessage{"ci": json.RawMessage(`{"timeout":60}`)},
			},
			"test": {
				Run:       []string{"test", "{platform}"},
				Inputs:    []tasks.Input{{Kind: tasks.InputPath, Spec: json.RawMessage(`{"paths":["shared.txt"]}`)}},
				Uses:      []tasks.Use{{Task: "build", Output: "bin"}},
				Platforms: []string{"darwin/arm64", "linux/amd64"},
				Hermetic:  true,
			},
			"bundle-all": {
				Run:      []string{"bundle"},
				Inputs:   []tasks.Input{{Kind: tasks.InputPath, Spec: json.RawMessage(`{"paths":["shared.txt"]}`)}},
				Uses:     []tasks.Use{{Task: "build", Output: "bin"}},
				After:    []string{"test"},
				Hermetic: true,
			},
			"mac-sign": {
				Run:      []string{"codesign"},
				Inputs:   []tasks.Input{{Kind: tasks.InputPath, Spec: json.RawMessage(`{"paths":["shared.txt"]}`)}},
				Uses:     []tasks.Use{{Task: "build", Output: "bin", Platform: "darwin/arm64"}},
				Platform: "darwin/arm64",
				Hermetic: true,
			},
		},
		Families: map[string]tasks.Family{
			"pkg-build": {
				Over:      tasks.FamilyOver{Kind: "fake-pkg", Spec: json.RawMessage(`{"root":"pkgs"}`)},
				Run:       []string{"pkg-build", "{unit}", "{platform}"},
				Platforms: []string{"darwin/arm64", "linux/amd64"},
				Hermetic:  true,
			},
		},
	}

	plan, err := Plan(PlanInput{Registry: reg, File: file, Tree: tree, Format: FormatSHA1, Commit: commitA})
	require.NoError(t, err)

	// Multi-platform @task expansion, placeholders, profile resolution, and section merge.
	buildMac := plan.Tasks["build-darwin-arm64"]
	require.Equal(t, "build", buildMac.SourceTask)
	require.Equal(t, "darwin/arm64", buildMac.Platform)
	require.Empty(t, buildMac.Image)
	require.Equal(t, tcDarwin, buildMac.Toolchain)
	require.Equal(t, []string{"build", "--target", "darwin/arm64", "--os", "darwin", "--arch", "arm64"}, buildMac.Run)
	require.Equal(t, map[string]string{"TARGET": "darwin/arm64", "SHELL_VAR": "${HOME}"}, buildMac.Env)
	require.Equal(t, []string{"dist/darwin-arm64/app"}, buildMac.Outputs[0].Paths)
	require.JSONEq(t, `{"runner":"mac","timeout":60}`, string(buildMac.Sections["ci"]))
	require.NotNil(t, buildMac.Key)

	buildLinux := plan.Tasks["build-linux-amd64"]
	require.Equal(t, "build", buildLinux.SourceTask)
	require.Equal(t, "linux/amd64", buildLinux.Platform)
	require.Equal(t, imgLinux, buildLinux.Image)
	require.Empty(t, buildLinux.Toolchain)
	require.JSONEq(t, `{"runner":"linux","timeout":60}`, string(buildLinux.Sections["ci"]))
	require.NotNil(t, buildLinux.Key)
	require.NotEqual(t, *buildMac.Key, *buildLinux.Key)

	// N -> N wiring matches per platform.
	require.Equal(t, []tasks.Use{{Task: "build-darwin-arm64", Output: "bin"}}, plan.Tasks["test-darwin-arm64"].Uses)
	require.Equal(t, []tasks.Use{{Task: "build-linux-amd64", Output: "bin"}}, plan.Tasks["test-linux-amd64"].Uses)

	// 1 -> N wiring collects all platforms in sorted order; plain task omits SourceTask/Platform.
	bundle := plan.Tasks["bundle-all"]
	require.Empty(t, bundle.SourceTask)
	require.Empty(t, bundle.Platform)
	require.Equal(t, []tasks.Use{
		{Task: "build-darwin-arm64", Output: "bin"},
		{Task: "build-linux-amd64", Output: "bin"},
	}, bundle.Uses)
	require.Equal(t, []string{"test-darwin-arm64", "test-linux-amd64"}, bundle.After)

	// Explicit platform targeting wires only the requested platform.
	require.Equal(t, []tasks.Use{{Task: "build-darwin-arm64", Output: "bin"}}, plan.Tasks["mac-sign"].Uses)

	// Multi-platform @taskFamily expands to <family>-<unit>-<os>-<arch>.
	pkgMac := plan.Tasks["pkg-build-alpha-darwin-arm64"]
	require.Equal(t, "pkg-build", pkgMac.Family)
	require.Equal(t, "alpha", pkgMac.Unit)
	require.Equal(t, "darwin/arm64", pkgMac.Platform)
	require.Equal(t, tcDarwin, pkgMac.Toolchain)
	require.Equal(t, []string{"pkg-build", "alpha", "darwin/arm64"}, pkgMac.Run)

	pkgLinux := plan.Tasks["pkg-build-alpha-linux-amd64"]
	require.Equal(t, "linux/amd64", pkgLinux.Platform)
	require.Equal(t, imgLinux, pkgLinux.Image)
	require.Equal(t, []string{"pkg-build", "alpha", "linux/amd64"}, pkgLinux.Run)

	// Key equivalence: expanded build-darwin-arm64 matches a hand-written single-platform task.
	handFile := &tasks.File{
		Version:  tasks.FileVersion,
		Image:    imgLinux,
		Platform: "linux/amd64",
		Tasks: map[string]tasks.Task{
			"build-darwin-arm64": {
				Run:       []string{"build", "--target", "darwin/arm64", "--os", "darwin", "--arch", "arm64"},
				Inputs:    []tasks.Input{{Kind: tasks.InputPath, Spec: json.RawMessage(`{"paths":["shared.txt"]}`)}},
				Outputs:   []tasks.Output{{Name: "bin", Kind: tasks.OutputPaths, Paths: []string{"dist/darwin-arm64/app"}}},
				Env:       map[string]string{"TARGET": "darwin/arm64", "SHELL_VAR": "${HOME}"},
				Platform:  "darwin/arm64",
				Toolchain: tcDarwin,
				Hermetic:  true,
			},
		},
	}
	handPlan, err := Plan(PlanInput{Registry: reg, File: handFile, Tree: tree, Format: FormatSHA1, Commit: commitA})
	require.NoError(t, err)
	require.Equal(t, handPlan.Tasks["build-darwin-arm64"].WorkHash, buildMac.WorkHash)
	require.Equal(t, *handPlan.Tasks["build-darwin-arm64"].Key, *buildMac.Key)
}

func TestCoveringOverSchemaFamilyIncludesTransitiveSchemaDeps(t *testing.T) {
	reg := testRegistry(t)
	require.NoError(t, reg.RegisterTaskResolver(registry.TaskResolverSpec{
		Kind: "fake-consumer",
		Spec: json.RawMessage(`{"type":"object","required":["path"],"additionalProperties":false,"properties":{"path":{"type":"string","minLength":1},"gen":{"type":"string"}}}`),
		Resolve: func(req registry.TaskResolveRequest) (registry.TaskResolution, error) {
			var spec struct {
				Path string `json:"path"`
				Gen  string `json:"gen"`
			}
			if err := json.Unmarshal(req.Spec, &spec); err != nil {
				return registry.TaskResolution{}, err
			}
			res := registry.TaskResolution{Paths: []string{spec.Path}}
			if spec.Gen != "" {
				res.Generated = []registry.TaskGeneratedPath{
					{Path: spec.Gen, From: spec.Path},
				}
			}
			return res, nil
		},
	}))

	files := map[string]MemoryFile{
		"schemas/superschematic.toml": {Data: []byte("npm_scope = \"@acme\"\n")},
		"schemas/tsconfig.base.json":  {Data: []byte(`{"compilerOptions":{"strict":true}}`)},
		"schemas/services/leaf/schema.config.ts": {
			Data: []byte(`export default { name: "leaf" };`),
		},
		"schemas/services/leaf/src/leaf.schema.ts": {
			Data: []byte(`export class Leaf { id: string; }`),
		},
		"schemas/services/base/schema.config.ts": {
			Data: []byte(`export default { name: "base", deps: ["leaf"] };`),
		},
		"schemas/services/base/src/base.schema.ts": {
			Data: []byte(`import { Leaf } from "@acme/leaf"; export class Base { leaf: Leaf; }`),
		},
		"schemas/services/mid/schema.config.ts": {
			Data: []byte(`export default { name: "mid", deps: ["base"] };`),
		},
		"schemas/services/mid/src/mid.schema.ts": {
			Data: []byte(`import { Base } from "@acme/base"; export class Mid { base: Base; }`),
		},
		"schemas/services/unrelated/schema.config.ts": {
			Data: []byte(`export default { name: "unrelated" };`),
		},
		"schemas/services/unrelated/src/unrelated.schema.ts": {
			Data: []byte(`export class Unrelated { ok: boolean; }`),
		},
		"crates/app/Cargo.toml":   {Data: []byte("[package]\nname = \"app\"\n")},
		"crates/plain/Cargo.toml": {Data: []byte("[package]\nname = \"plain\"\n")},
	}
	tree := MemoryTree(FormatSHA1, files)

	t.Run("single-platform schema family closes transitive schema deps", func(t *testing.T) {
		file := &tasks.File{
			Version:  tasks.FileVersion,
			Image:    testImage,
			Platform: "linux/amd64",
			Families: map[string]tasks.Family{
				"schema-build": {
					Over: tasks.FamilyOver{
						Kind: tasks.InputSchema,
						Spec: json.RawMessage(`{"root":"schemas"}`),
					},
					Run: []string{"superschematic", "build", "{unit.dir}"},
					Outputs: []tasks.Output{
						{
							Name:  "generated",
							Kind:  tasks.OutputPaths,
							Paths: []string{"schemas/dist/types/rust/{unit}"},
							KeyBy: tasks.OutputKeyByContent,
						},
					},
					Hermetic: true,
				},
			},
			Tasks: map[string]tasks.Task{
				"app-check": {
					Run: []string{"cargo", "check"},
					Inputs: []tasks.Input{{
						Kind: "fake-consumer",
						Spec: json.RawMessage(`{"path":"crates/app/Cargo.toml","gen":"schemas/dist/types/rust/mid"}`),
					}},
					Uses:     []tasks.Use{{Family: "schema-build", Output: "generated", By: tasks.EdgeByCovering}},
					Hermetic: true,
				},
				"plain-check": {
					Run: []string{"cargo", "check"},
					Inputs: []tasks.Input{{
						Kind: "fake-consumer",
						Spec: json.RawMessage(`{"path":"crates/plain/Cargo.toml"}`),
					}},
					Uses:     []tasks.Use{{Family: "schema-build", Output: "generated", By: tasks.EdgeByCovering}},
					Hermetic: true,
				},
			},
		}

		plan, err := Plan(PlanInput{Registry: reg, File: file, Tree: tree, Format: FormatSHA1, Commit: commitA})
		require.NoError(t, err)

		require.Equal(t, []tasks.Use{
			{Task: "schema-build-base", Output: "generated"},
			{Task: "schema-build-leaf", Output: "generated"},
			{Task: "schema-build-mid", Output: "generated"},
		}, plan.Tasks["app-check"].Uses)
		require.Empty(t, plan.Tasks["plain-check"].Uses)
	})

	t.Run("multi-platform schema family closes transitive deps on matching platform only", func(t *testing.T) {
		tcDarwin := "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
		file := &tasks.File{
			Version: tasks.FileVersion,
			Platforms: map[string]tasks.PlatformProfile{
				"linux/amd64":  {Image: testImage},
				"darwin/arm64": {Toolchain: tcDarwin},
			},
			Families: map[string]tasks.Family{
				"schema-build": {
					Over: tasks.FamilyOver{
						Kind: tasks.InputSchema,
						Spec: json.RawMessage(`{"root":"schemas"}`),
					},
					Platforms: []string{"darwin/arm64", "linux/amd64"},
					Run:       []string{"superschematic", "build", "{unit.dir}"},
					Outputs: []tasks.Output{
						{
							Name:  "generated",
							Kind:  tasks.OutputPaths,
							Paths: []string{"schemas/dist/types/rust/{unit}"},
							KeyBy: tasks.OutputKeyByContent,
						},
					},
					Hermetic: true,
				},
			},
			Tasks: map[string]tasks.Task{
				"app-check": {
					Run:       []string{"cargo", "check"},
					Platforms: []string{"darwin/arm64", "linux/amd64"},
					Inputs: []tasks.Input{{
						Kind: "fake-consumer",
						Spec: json.RawMessage(`{"path":"crates/app/Cargo.toml","gen":"schemas/dist/types/rust/mid"}`),
					}},
					Uses:     []tasks.Use{{Family: "schema-build", Output: "generated", By: tasks.EdgeByCovering}},
					Hermetic: true,
				},
				"linux-only": {
					Run:      []string{"cargo", "check"},
					Platform: "linux/amd64",
					Image:    testImage,
					Inputs: []tasks.Input{{
						Kind: "fake-consumer",
						Spec: json.RawMessage(`{"path":"crates/app/Cargo.toml","gen":"schemas/dist/types/rust/mid"}`),
					}},
					Uses:     []tasks.Use{{Family: "schema-build", Output: "generated", By: tasks.EdgeByCovering, Platform: "linux/amd64"}},
					Hermetic: true,
				},
			},
		}

		plan, err := Plan(PlanInput{Registry: reg, File: file, Tree: tree, Format: FormatSHA1, Commit: commitA})
		require.NoError(t, err)

		require.Equal(t, []tasks.Use{
			{Task: "schema-build-base-linux-amd64", Output: "generated"},
			{Task: "schema-build-leaf-linux-amd64", Output: "generated"},
			{Task: "schema-build-mid-linux-amd64", Output: "generated"},
		}, plan.Tasks["app-check-linux-amd64"].Uses)
		require.Equal(t, []tasks.Use{
			{Task: "schema-build-base-darwin-arm64", Output: "generated"},
			{Task: "schema-build-leaf-darwin-arm64", Output: "generated"},
			{Task: "schema-build-mid-darwin-arm64", Output: "generated"},
		}, plan.Tasks["app-check-darwin-arm64"].Uses)
		require.Equal(t, []tasks.Use{
			{Task: "schema-build-base-linux-amd64", Output: "generated"},
			{Task: "schema-build-leaf-linux-amd64", Output: "generated"},
			{Task: "schema-build-mid-linux-amd64", Output: "generated"},
		}, plan.Tasks["linux-only"].Uses)
	})

	t.Run("leaf schema enum literals matching peer service names do not collapse covering into a clique", func(t *testing.T) {
		cliqueFiles := map[string]MemoryFile{
			"schemas/superschematic.toml":                  {Data: []byte("npm_scope = \"@acme\"\n")},
			"schemas/tsconfig.base.json":                   {Data: []byte(`{"compilerOptions":{"strict":true}}`)},
			"schemas/services/enums/package.json":          {Data: []byte(`{"name":"@acme/enums"}`)},
			"schemas/services/enums/schema.config.ts":      {Data: []byte("export default defineConfig({ name: \"enums\", outputs: { api: { enabled: false } } });\n")},
			"schemas/services/enums/src/enums.schema.ts":   {Data: []byte("export enum Peer { API = 'api', WORKER = 'worker' }\n")},
			"schemas/services/api/package.json":            {Data: []byte(`{"name":"@acme/api"}`)},
			"schemas/services/api/schema.config.ts":        {Data: []byte("export default defineConfig({ name: \"api\" });\n")},
			"schemas/services/api/src/api.schema.ts":       {Data: []byte("import { Peer } from \"@acme/enums\"; export class Req { peer: Peer; }\n")},
			"schemas/services/worker/package.json":         {Data: []byte(`{"name":"@acme/worker"}`)},
			"schemas/services/worker/schema.config.ts":     {Data: []byte("export default defineConfig({ name: \"worker\" });\n")},
			"schemas/services/worker/src/worker.schema.ts": {Data: []byte("import { Peer } from \"@acme/enums\"; export class Job { peer: Peer; }\n")},
			"go/leaf-pkg/go.mod":                           {Data: []byte("module example.com/leaf\n")},
			"go/api-pkg/go.mod":                            {Data: []byte("module example.com/api\n")},
		}
		cliqueTree := MemoryTree(FormatSHA1, cliqueFiles)
		file := &tasks.File{
			Version:  tasks.FileVersion,
			Image:    testImage,
			Platform: "linux/amd64",
			Families: map[string]tasks.Family{
				"schema-build": {
					Over: tasks.FamilyOver{
						Kind: tasks.InputSchema,
						Spec: json.RawMessage(`{"root":"schemas"}`),
					},
					Run: []string{"superschematic", "build", "{unit.dir}"},
					Outputs: []tasks.Output{{
						Name:  "generated",
						Kind:  tasks.OutputPaths,
						Paths: []string{"schemas/dist/types/go/{unit}"},
						KeyBy: tasks.OutputKeyByContent,
					}},
					Hermetic: true,
				},
			},
			Tasks: map[string]tasks.Task{
				"leaf-consumer": {
					Run: []string{"go", "test", "./..."},
					Inputs: []tasks.Input{{
						Kind: "fake-consumer",
						Spec: json.RawMessage(`{"path":"go/leaf-pkg/go.mod","gen":"schemas/dist/types/go/enums"}`),
					}},
					Uses:     []tasks.Use{{Family: "schema-build", Output: "generated", By: tasks.EdgeByCovering}},
					Hermetic: true,
				},
				"api-consumer": {
					Run: []string{"go", "test", "./..."},
					Inputs: []tasks.Input{{
						Kind: "fake-consumer",
						Spec: json.RawMessage(`{"path":"go/api-pkg/go.mod","gen":"schemas/dist/types/go/api"}`),
					}},
					Uses:     []tasks.Use{{Family: "schema-build", Output: "generated", By: tasks.EdgeByCovering}},
					Hermetic: true,
				},
			},
		}

		plan, err := Plan(PlanInput{Registry: reg, File: file, Tree: cliqueTree, Format: FormatSHA1, Commit: commitA})
		require.NoError(t, err)

		require.Equal(t, []tasks.Use{
			{Task: "schema-build-enums", Output: "generated"},
		}, plan.Tasks["leaf-consumer"].Uses)
		require.Equal(t, []tasks.Use{
			{Task: "schema-build-api", Output: "generated"},
			{Task: "schema-build-enums", Output: "generated"},
		}, plan.Tasks["api-consumer"].Uses)
	})

	t.Run("sidecar deploy files importing a deploy carrier do not pull unrelated services into covering closure", func(t *testing.T) {
		deployFiles := map[string]MemoryFile{
			"schemas/superschematic.toml":                        {Data: []byte("npm_scope = \"@acme\"\n")},
			"schemas/tsconfig.base.json":                         {Data: []byte(`{"compilerOptions":{"strict":true}}`)},
			"schemas/services/svc-shared/package.json":           {Data: []byte(`{"name":"@acme/svc-shared"}`)},
			"schemas/services/svc-shared/schema.config.ts":       {Data: []byte("export default defineConfig({ name: \"svc-shared\", kind: SchemaKind.General });\n")},
			"schemas/services/svc-shared/src/shared.schema.ts":   {Data: []byte("export class SharedId { id: string; }\n")},
			"schemas/services/svc-a/package.json":                {Data: []byte(`{"name":"@acme/svc-a"}`)},
			"schemas/services/svc-a/tsconfig.json":               {Data: []byte(`{"extends":"../../tsconfig.base.json","include":["schema.config.ts","deploy.values.ts","src/**/*.ts"]}`)},
			"schemas/services/svc-a/schema.config.ts":            {Data: []byte("export default defineConfig({ name: \"svc-a\", kind: SchemaKind.API, dependencies: [service({ name: \"svc-shared\", kind: SchemaKind.General })] });\n")},
			"schemas/services/svc-a/src/a.schema.ts":             {Data: []byte("import { SharedId } from \"@acme/svc-shared\";\nexport class Record { ref: SharedId; }\n")},
			"schemas/services/svc-a/deploy.values.ts":            {Data: []byte("import { workloads } from \"../deploy-model/model\";\nimport type { Record } from \"./src/a.schema\";\nexport default { workloads, config: service({ name: \"svc-a\", kind: SchemaKind.API }) };\n")},
			"schemas/services/deploy-model/package.json":         {Data: []byte(`{"name":"@acme/deploy-model"}`)},
			"schemas/services/deploy-model/schema.config.ts":     {Data: []byte("export default defineConfig({ name: \"deploy-model\", kind: SchemaKind.General, outputs: {} });\n")},
			"schemas/services/deploy-model/argo.config.ts":       {Data: []byte("import { workloads } from \"./model\";\nexport default { workloads };\n")},
			"schemas/services/deploy-model/model/index.ts":       {Data: []byte("export * from \"./workloads\";\n")},
			"schemas/services/deploy-model/model/workloads.ts":   {Data: []byte("import unrelatedCfg from \"../../svc-unrelated/schema.config\";\nexport const workloads = [unrelatedCfg];\n")},
			"schemas/services/svc-unrelated/package.json":        {Data: []byte(`{"name":"@acme/svc-unrelated"}`)},
			"schemas/services/svc-unrelated/schema.config.ts":    {Data: []byte("export default defineConfig({ name: \"svc-unrelated\", kind: SchemaKind.API });\n")},
			"schemas/services/svc-unrelated/src/other.schema.ts": {Data: []byte("export class Unrelated { id: string; }\n")},
			"crates/app/Cargo.toml":                              {Data: []byte("[package]\nname = \"app\"\n")},
		}
		deployTree := MemoryTree(FormatSHA1, deployFiles)
		file := &tasks.File{
			Version:  tasks.FileVersion,
			Image:    testImage,
			Platform: "linux/amd64",
			Families: map[string]tasks.Family{
				"schema-build": {
					Over: tasks.FamilyOver{
						Kind: tasks.InputSchema,
						Spec: json.RawMessage(`{"root":"schemas"}`),
					},
					Run: []string{"superschematic", "build", "{unit.dir}"},
					Outputs: []tasks.Output{{
						Name:  "generated",
						Kind:  tasks.OutputPaths,
						Paths: []string{"schemas/dist/types/rust/{unit}", "schemas/dist/deploy/*/{unit}"},
						KeyBy: tasks.OutputKeyByContent,
					}},
					Hermetic: true,
				},
			},
			Tasks: map[string]tasks.Task{
				"app-check": {
					Run: []string{"cargo", "check"},
					Inputs: []tasks.Input{{
						Kind: "fake-consumer",
						Spec: json.RawMessage(`{"path":"crates/app/Cargo.toml","gen":"schemas/dist/types/rust/svc-a"}`),
					}},
					Uses:     []tasks.Use{{Family: "schema-build", Output: "generated", By: tasks.EdgeByCovering}},
					Hermetic: true,
				},
			},
		}

		plan, err := Plan(PlanInput{Registry: reg, File: file, Tree: deployTree, Format: FormatSHA1, Commit: commitA})
		require.NoError(t, err)

		require.Equal(t, []tasks.Use{
			{Task: "schema-build-svc-a", Output: "generated"},
			{Task: "schema-build-svc-shared", Output: "generated"},
		}, plan.Tasks["app-check"].Uses)
	})
}
