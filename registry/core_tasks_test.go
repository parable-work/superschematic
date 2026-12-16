package registry

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	ir "github.com/parable-work/superschematic/ir"
)

const (
	taskTestImage   = "sha256:6a1f0c5d2b7e4f8093a1c6d5e4b3a29187f6e5d4c3b2a1908f7e6d5c4b3a2918"
	taskTestService = "postgres@sha256:0b1c2d3e4f5061728394a5b6c7d8e9f00b1c2d3e4f5061728394a5b6c7d8e9f0"
)

// tasksRegistry is a registry with a path resolver and a section, forge,
// whose Verify holds each task to a tier the file declares.
func tasksRegistry(t *testing.T) *Registry {
	t.Helper()
	reg := New(naming.Naming{})
	if err := reg.RegisterTaskResolver(TaskResolverSpec{
		Kind: ir.TaskPathInput, Spec: PathInputSpec(),
		Resolve: func(TaskResolveRequest) (TaskResolution, error) { return TaskResolution{}, nil },
	}); err != nil {
		t.Fatal(err)
	}
	if err := reg.RegisterTaskResolver(TaskResolverSpec{
		Kind:    "all",
		Resolve: func(TaskResolveRequest) (TaskResolution, error) { return TaskResolution{}, nil },
	}); err != nil {
		t.Fatal(err)
	}
	if err := reg.RegisterTaskSection(TaskSectionSpec{
		Name: "forge",
		File: json.RawMessage(`{"type":"object","required":["tiers"],"additionalProperties":false,"properties":{"tiers":{"type":"array","items":{"type":"string"}}}}`),
		Task: json.RawMessage(`{"type":"object","required":["tier"],"additionalProperties":false,"properties":{"tier":{"type":"string"}}}`),
		Verify: func(req TaskSectionRequest, r VerifyReporter) {
			var file struct {
				Tiers []string `json:"tiers"`
			}
			_ = json.Unmarshal(req.File, &file)
			for _, name := range req.Names {
				var part struct {
					Tier string `json:"tier"`
				}
				if raw, ok := req.Tasks[name]; ok {
					_ = json.Unmarshal(raw, &part)
				}
				found := false
				for _, tier := range file.Tiers {
					found = found || tier == part.Tier
				}
				if !found {
					r.Errorf("", "section forge: task %s runs in tier %q, which the file does not declare", name, part.Tier)
				}
			}
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := reg.RegisterTaskSection(TaskSectionSpec{Name: "labels", Task: json.RawMessage(`{"type":"object"}`)}); err != nil {
		t.Fatal(err)
	}
	return reg
}

// TestVerifyTasks: the Tasks kind's rules over an assembled schema, which
// hold for every form.
func TestVerifyTasks(t *testing.T) {
	spec, _ := tasksRegistry(t).Kind(string(ir.SchemaKindTasks))
	no := false
	path := func(p string) ir.TaskInput {
		return ir.TaskInput{Kind: ir.TaskPathInput, Spec: map[string]any{"paths": []any{p}}}
	}
	tier := func(name string) map[string]map[string]any {
		return map[string]map[string]any{"forge": {"tier": name}}
	}
	valid := func() *ir.Schema {
		s := ir.NewSchema("repo-tasks", ir.SchemaKindTasks)
		s.Types["Repo"] = &ir.TypeDef{Name: "Repo", Tasks: &ir.TasksDecl{
			Image: taskTestImage, Platform: "linux/amd64",
			Sections: map[string]map[string]any{"forge": {"tiers": []any{"pr", "nightly"}}},
		}}
		s.Types["SchemaBuild"] = &ir.TypeDef{Name: "SchemaBuild", Task: &ir.TaskDecl{
			Run:    []string{"superschematic", "build-all"},
			Inputs: []ir.TaskInput{path("schemas"), {Kind: "all"}},
			Outputs: []ir.TaskOutput{
				{Name: "generated", Paths: []string{"schemas/dist"}, KeyBy: ir.TaskOutputKeyByContent},
				{Name: "image", Kind: ir.TaskOutputImage, KeyBy: ir.TaskOutputKeyByContent},
				{Name: "digest", Kind: ir.TaskOutputValue, KeyBy: ir.TaskOutputKeyByContent},
				{Name: "report", Paths: []string{"schemas/report.txt"}, KeyBy: ir.TaskOutputKeyByKey},
			},
			Sections: tier("pr"),
		}}
		s.Types["Lint"] = &ir.TypeDef{Name: "Lint", Task: &ir.TaskDecl{Run: []string{"golangci-lint", "run"}, Inputs: []ir.TaskInput{path("go")}, Sections: tier("pr")}}
		s.Types["GoTest"] = &ir.TypeDef{Name: "GoTest", Task: &ir.TaskDecl{
			Name:     "test",
			Run:      []string{"go", "test", "./..."},
			Uses:     []ir.TaskUse{{Task: "SchemaBuild", Output: "generated"}},
			After:    []string{"Lint"},
			Services: []ir.TaskService{{Name: "postgres", Image: taskTestService}},
			Env:      map[string]string{"CGO_ENABLED": "1"},
			Sections: map[string]map[string]any{"forge": {"tier": "pr"}, "labels": {"team": "shop"}},
		}}
		// A task that is not hermetic needs no image, and may use one
		// that is not hermetic either.
		s.Types["Deploy"] = &ir.TypeDef{Name: "Deploy", Task: &ir.TaskDecl{Run: []string{"deploy.sh"}, Hermetic: &no, Outputs: []ir.TaskOutput{{Name: "url", Kind: ir.TaskOutputValue, KeyBy: ir.TaskOutputKeyByKey}}, Sections: tier("nightly")}}
		s.Types["Smoke"] = &ir.TypeDef{Name: "Smoke", Task: &ir.TaskDecl{
			Run: []string{"smoke.sh"}, Hermetic: &no,
			Uses: []ir.TaskUse{{Task: "Deploy", Output: "url"}, {Task: "SchemaBuild", Output: "image"}}, After: []string{"GoTest"}, Sections: tier("nightly"),
		}}
		return s
	}
	var f findings
	spec.Verify(valid(), &f)
	if len(f.errs) > 0 {
		t.Fatalf("a valid schema: %v", f.errs)
	}
	// A schema with no @tasks class, whose tasks are none of them
	// hermetic, needs no image.
	bare := ir.NewSchema("repo-tasks", ir.SchemaKindTasks)
	bare.Types["Lint"] = &ir.TypeDef{Name: "Lint", Task: &ir.TaskDecl{Run: []string{"lint"}, Hermetic: &no}}
	spec.Verify(bare, &f)
	if len(f.errs) > 0 {
		t.Fatalf("a schema of one task that is not hermetic: %v", f.errs)
	}

	task := func(s *ir.Schema, class string) *ir.TaskDecl { return s.Types[class].Task }
	for _, tc := range []struct {
		name   string
		change func(*ir.Schema)
		want   string
	}{
		{"a class that declares nothing", func(s *ir.Schema) { s.Types["Plain"] = &ir.TypeDef{Name: "Plain"} }, "class Plain declares nothing; every class of a Tasks schema is an @task class, or the one @tasks class"},
		{"a class with both declarations", func(s *ir.Schema) { s.Types["Repo"].Task = &ir.TaskDecl{Run: []string{"true"}} }, "class Repo is both an @tasks and an @task class"},
		{"two @tasks classes", func(s *ir.Schema) { s.Types["Other"] = &ir.TypeDef{Name: "Other", Tasks: &ir.TasksDecl{}} }, "declares 2 @tasks classes (Other, Repo)"},
		{"a class with fields", func(s *ir.Schema) { s.Types["Lint"].Fields = []*ir.FieldDef{{Name: "level"}} }, "class Lint has fields or a parent"},
		{"an enum", func(s *ir.Schema) { s.Enums["Tier"] = &ir.EnumDef{Name: "Tier"} }, "whose schema declares only tasks (enum Tier)"},
		{"a tag for the file's image", func(s *ir.Schema) { s.Types["Repo"].Tasks.Image = "ubuntu:24.04" }, `@tasks image is "ubuntu:24.04"; an image is named by its digest`},
		{"a platform that is no platform", func(s *ir.Schema) { s.Types["Repo"].Tasks.Platform = "amd64" }, `@tasks platform is "amd64"`},
		{"a name that is no name", func(s *ir.Schema) { task(s, "Lint").Name = "Go Lint" }, "task Go Lint (class Lint): its name is lowercase words joined by hyphens"},
		{"two tasks of one name", func(s *ir.Schema) { task(s, "Lint").Name = "test" }, "task test (class Lint) and class GoTest are both named test"},
		{"no command", func(s *ir.Schema) { task(s, "Lint").Run = nil }, "task lint (class Lint): run is empty"},
		{"an input kind no resolver registers", func(s *ir.Schema) { task(s, "Lint").Inputs = []ir.TaskInput{{Kind: "cargo"}} }, `inputs[0]: input kind "cargo" has no resolver (registered: [all path])`},
		{"a spec the resolver's schema refuses", func(s *ir.Schema) {
			task(s, "Lint").Inputs = []ir.TaskInput{{Kind: ir.TaskPathInput, Spec: map[string]any{"path": "go"}}}
		}, `inputs[0]: input kind "path" spec:`},
		{"a spec for a kind that takes none", func(s *ir.Schema) {
			task(s, "Lint").Inputs = []ir.TaskInput{{Kind: "all", Spec: map[string]any{"deep": true}}}
		}, `inputs[0]: input kind "all" takes no spec`},
		{"an output named twice", func(s *ir.Schema) {
			task(s, "SchemaBuild").Outputs = append(task(s, "SchemaBuild").Outputs, ir.TaskOutput{Name: "image", Kind: ir.TaskOutputValue})
		}, "output image is declared twice"},
		{"an output of paths with none", func(s *ir.Schema) { task(s, "SchemaBuild").Outputs[0].Paths = nil }, "output generated names no paths"},
		{"an output whose path leaves the repository", func(s *ir.Schema) { task(s, "SchemaBuild").Outputs[0].Paths = []string{"../dist"} }, `output generated: path "../dist" leaves the repository`},
		{"an image output with paths", func(s *ir.Schema) { task(s, "SchemaBuild").Outputs[1].Paths = []string{"out"} }, "output image is of kind image and names paths"},
		{"an output of no kind", func(s *ir.Schema) { task(s, "SchemaBuild").Outputs[1].Kind = "tarball" }, `output image is of kind "tarball"; an output is paths, image or value`},
		{"an output with unknown keyBy", func(s *ir.Schema) { task(s, "SchemaBuild").Outputs[0].KeyBy = "hash" }, `output generated has keyBy "hash"; keyBy is key or content`},
		{"a content-keyed output on a task that is not hermetic", func(s *ir.Schema) { task(s, "Deploy").Outputs[0].KeyBy = ir.TaskOutputKeyByContent }, `output url sets keyBy "content" on a task that is not hermetic`},
		{"a service container by tag", func(s *ir.Schema) { task(s, "GoTest").Services[0].Image = "postgres:16" }, `service container postgres runs image "postgres:16"; an image is named by its digest`},
		{"a service container named twice", func(s *ir.Schema) {
			task(s, "GoTest").Services = append(task(s, "GoTest").Services, ir.TaskService{Name: "postgres", Image: taskTestService})
		}, "service container postgres is declared twice"},
		{"an env name that is no name", func(s *ir.Schema) { task(s, "GoTest").Env = map[string]string{"2FAST": "1"} }, `env names the variable "2FAST"`},
		{"a task's image by tag", func(s *ir.Schema) { task(s, "Lint").Image = "golang:1.27" }, `task lint (class Lint): image is "golang:1.27"; an image is named by its digest`},
		{"a hermetic task with no image", func(s *ir.Schema) { s.Types["Repo"].Tasks.Image = "" }, "task lint (class Lint): is hermetic and has no image"},
		{"a hermetic task with no platform", func(s *ir.Schema) { s.Types["Repo"].Tasks.Platform = "" }, "task lint (class Lint): is hermetic and has no platform"},
		{"a use of no task", func(s *ir.Schema) { task(s, "GoTest").Uses[0].Task = "Repo" }, "uses output generated of Repo, which is no task of this schema"},
		{"a use of an output its task does not declare", func(s *ir.Schema) { task(s, "GoTest").Uses[0].Output = "sdk" }, "uses output sdk of task schema-build, which declares no such output (declared: generated, image, digest, report)"},
		{"a use of its own output", func(s *ir.Schema) {
			task(s, "SchemaBuild").Uses = []ir.TaskUse{{Task: "SchemaBuild", Output: "generated"}}
		}, "task schema-build (class SchemaBuild): uses its own output generated"},
		{"a use written twice", func(s *ir.Schema) { task(s, "GoTest").Uses = append(task(s, "GoTest").Uses, task(s, "GoTest").Uses[0]) }, "uses output generated of task schema-build twice"},
		{"a hermetic task that uses one that is not", func(s *ir.Schema) {
			task(s, "GoTest").Uses = append(task(s, "GoTest").Uses, ir.TaskUse{Task: "Deploy", Output: "url"})
		}, "task test (class GoTest): is hermetic and uses output url of task deploy, which is not; the key of test would not decide what it read"},
		{"an after of no task", func(s *ir.Schema) { task(s, "GoTest").After = []string{"Vet"} }, "comes after Vet, which is no task of this schema"},
		{"an after of itself", func(s *ir.Schema) { task(s, "Lint").After = []string{"Lint"} }, "task lint (class Lint): comes after itself"},
		{"a cycle through uses and after", func(s *ir.Schema) { task(s, "SchemaBuild").After = []string{"GoTest"} }, "the tasks schema-build -> test -> schema-build form a cycle through uses and after"},
		{"a section nothing registers", func(s *ir.Schema) { task(s, "Lint").Sections = map[string]map[string]any{"jenkins": {"node": "big"}} }, `section "jenkins" is not registered (registered: [forge labels])`},
		{"a task's part its schema refuses", func(s *ir.Schema) { task(s, "Lint").Sections = map[string]map[string]any{"forge": {"tier": 3}} }, `task lint (class Lint): section "forge":`},
		{"a file part its schema refuses", func(s *ir.Schema) { s.Types["Repo"].Tasks.Sections["forge"] = map[string]any{"tiers": "pr"} }, `@tasks: section "forge":`},
		{"a file part of a section that has none", func(s *ir.Schema) { s.Types["Repo"].Tasks.Sections["labels"] = map[string]any{"team": "shop"} }, `@tasks: section "labels" has no part for the file`},
		{"what a schema cannot say, the section's Verify does", func(s *ir.Schema) { task(s, "Lint").Sections = tier("weekly") }, `section forge: task lint runs in tier "weekly", which the file does not declare`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := valid()
			tc.change(s)
			var f findings
			spec.Verify(s, &f)
			for _, err := range f.errs {
				if strings.Contains(err, tc.want) {
					return
				}
			}
			t.Fatalf("want an error holding %q, got %v", tc.want, f.errs)
		})
	}
}

func TestRegisterTaskSeams(t *testing.T) {
	reg := tasksRegistry(t)
	resolve := func(TaskResolveRequest) (TaskResolution, error) { return TaskResolution{}, nil }
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"a resolver registered twice", reg.RegisterTaskResolver(TaskResolverSpec{Kind: "path", Resolve: resolve}), `task resolver "path" is already registered`},
		{"a resolver with no Resolve", reg.RegisterTaskResolver(TaskResolverSpec{Kind: "cargo"}), `task resolver "cargo" has no Resolve function`},
		{"a resolver whose kind is no name", reg.RegisterTaskResolver(TaskResolverSpec{Kind: "Go Module", Resolve: resolve}), "must be lowercase words joined by hyphens"},
		{"a resolver whose schema does not compile", reg.RegisterTaskResolver(TaskResolverSpec{Kind: "cargo", Spec: json.RawMessage(`{"type": 3}`), Resolve: resolve}), `task resolver "cargo" Spec:`},
		{"a section registered twice", reg.RegisterTaskSection(TaskSectionSpec{Name: "forge", Task: json.RawMessage(`{}`)}), `task section "forge" is already registered`},
		{"a section with neither part", reg.RegisterTaskSection(TaskSectionSpec{Name: "empty"}), `task section "empty" has neither a File nor a Task schema`},
		{"a section whose schema does not compile", reg.RegisterTaskSection(TaskSectionSpec{Name: "broken", File: json.RawMessage(`{"type": 3}`)}), `task section "broken" file schema:`},
	} {
		if tc.err == nil || !strings.Contains(tc.err.Error(), tc.want) {
			t.Errorf("%s: want an error holding %q, got %v", tc.name, tc.want, tc.err)
		}
	}
	if got := reg.TaskResolvers(); strings.Join(got, ",") != "all,path" {
		t.Errorf("resolvers: %v", got)
	}
	if got := reg.TaskSections(); strings.Join(got, ",") != "forge,labels" {
		t.Errorf("sections: %v", got)
	}
}

func TestTaskDecoratorArgsKeyBy(t *testing.T) {
	reg := New(naming.Naming{})
	spec, ok := reg.Decorator("task", TargetType)
	if !ok {
		t.Fatal("core @task decorator not registered")
	}

	validArg := map[string]any{
		"run": []any{"build"},
		"outputs": []any{
			map[string]any{"name": "generated", "paths": []any{"dist"}, "keyBy": "content"},
			map[string]any{"name": "image", "kind": "image", "keyBy": "content"},
			map[string]any{"name": "version", "kind": "value", "keyBy": "key"},
			map[string]any{"name": "logs", "paths": []any{"logs"}},
		},
	}
	if err := spec.ValidateArgs([]any{validArg}); err != nil {
		t.Fatalf("ValidateArgs(valid keyBy): %v", err)
	}
	td := &ir.TypeDef{Name: "Build"}
	if err := spec.Apply(Node{Type: td}, []any{validArg}, Site{}); err != nil {
		t.Fatalf("Apply(valid keyBy): %v", err)
	}
	if td.Task == nil || len(td.Task.Outputs) != 4 {
		t.Fatalf("unexpected task outputs: %+v", td.Task)
	}
	wantKeyBy := []ir.TaskOutputKeyBy{
		ir.TaskOutputKeyByContent,
		ir.TaskOutputKeyByContent,
		ir.TaskOutputKeyByKey,
		"",
	}
	for i, want := range wantKeyBy {
		if got := td.Task.Outputs[i].KeyBy; got != want {
			t.Errorf("outputs[%d].KeyBy = %q, want %q", i, got, want)
		}
	}

	invalidArg := map[string]any{
		"run": []any{"build"},
		"outputs": []any{
			map[string]any{"name": "generated", "paths": []any{"dist"}, "keyBy": "hash"},
		},
	}
	if err := spec.ValidateArgs([]any{invalidArg}); err == nil {
		t.Fatal("ValidateArgs accepted unknown keyBy value \"hash\"")
	}
}

// listTree is a commit's entries by path, for the tree helpers.
type listTree []TaskTreeEntry

func (l listTree) Entries() []TaskTreeEntry { return l }
func (l listTree) Entry(path string) (TaskTreeEntry, bool) {
	for _, entry := range l {
		if entry.Path == path {
			return entry, true
		}
	}
	return TaskTreeEntry{}, false
}
func (l listTree) Read(string) ([]byte, error) { return nil, nil }

// TestTaskTreeHelpers: a resolver reads a tree by directory and by
// pattern, and neither reads a sibling whose name starts the same way.
func TestTaskTreeHelpers(t *testing.T) {
	var tree listTree
	for _, path := range []string{"go.mod", "go/api/main.go", "go/api/sub/x.go", "go/apiv2/main.go", "go/lib/lib.go", "golang/x.go", "web/app.ts"} {
		tree = append(tree, TaskTreeEntry{Path: path})
	}
	paths := func(entries []TaskTreeEntry) string {
		var out []string
		for _, entry := range entries {
			out = append(out, entry.Path)
		}
		return strings.Join(out, ",")
	}
	for dir, want := range map[string]string{
		"go/api":  "go/api/main.go,go/api/sub/x.go",
		"go":      "go/api/main.go,go/api/sub/x.go,go/apiv2/main.go,go/lib/lib.go",
		"go.mod":  "go.mod",
		"missing": "",
		"":        "go.mod,go/api/main.go,go/api/sub/x.go,go/apiv2/main.go,go/lib/lib.go,golang/x.go,web/app.ts",
	} {
		if got := paths(TaskEntriesUnder(tree, dir)); got != want {
			t.Errorf("TaskEntriesUnder(%q) = %s, want %s", dir, got, want)
		}
	}
	for pattern, want := range map[string]string{
		"go/api":       "go/api/main.go,go/api/sub/x.go",
		"go/*/main.go": "go/api/main.go,go/apiv2/main.go",
		"**/*.go":      "go/api/main.go,go/api/sub/x.go,go/apiv2/main.go,go/lib/lib.go,golang/x.go",
		"web/*.go":     "",
	} {
		if got := strings.Join(MatchTaskPaths(tree, pattern), ","); got != want {
			t.Errorf("MatchTaskPaths(%q) = %s, want %s", pattern, got, want)
		}
	}
}

func TestRegisterAndCheckTaskUnits(t *testing.T) {
	reg := tasksRegistry(t)
	resolve := func(TaskResolveRequest) (TaskResolution, error) { return TaskResolution{}, nil }
	units := func(TaskUnitsRequest) ([]TaskUnit, error) { return nil, nil }

	// UnitsSpec without Units is refused.
	if err := reg.RegisterTaskResolver(TaskResolverSpec{
		Kind:      "bad-no-units",
		Resolve:   resolve,
		UnitsSpec: json.RawMessage(`{"type":"object"}`),
	}); err == nil || !strings.Contains(err.Error(), "UnitsSpec without a Units function") {
		t.Fatalf("UnitsSpec without Units = %v", err)
	}
	// Malformed UnitsSpec is refused.
	if err := reg.RegisterTaskResolver(TaskResolverSpec{
		Kind:      "bad-units-schema",
		Resolve:   resolve,
		UnitsSpec: json.RawMessage(`{"type": 3}`),
		Units:     units,
	}); err == nil || !strings.Contains(err.Error(), `task resolver "bad-units-schema" UnitsSpec:`) {
		t.Fatalf("malformed UnitsSpec = %v", err)
	}

	// Register three resolvers: no UnitsSpec, optional-only UnitsSpec, required-field UnitsSpec.
	if err := reg.RegisterTaskResolver(TaskResolverSpec{
		Kind:    "bare-units",
		Resolve: resolve,
		Units:   units,
	}); err != nil {
		t.Fatal(err)
	}
	if err := reg.RegisterTaskResolver(TaskResolverSpec{
		Kind:      "go-module",
		Resolve:   resolve,
		UnitsSpec: json.RawMessage(`{"type":"object","additionalProperties":false,"properties":{"root":{"type":"string","minLength":1}}}`),
		Units:     units,
	}); err != nil {
		t.Fatal(err)
	}
	if err := reg.RegisterTaskResolver(TaskResolverSpec{
		Kind:      "req-units",
		Resolve:   resolve,
		UnitsSpec: json.RawMessage(`{"type":"object","required":["pattern"],"additionalProperties":false,"properties":{"pattern":{"type":"string","minLength":1}}}`),
		Units:     units,
	}); err != nil {
		t.Fatal(err)
	}

	if got := strings.Join(reg.TaskUnitResolvers(), ","); got != "bare-units,go-module,req-units" {
		t.Errorf("TaskUnitResolvers() = %s, want bare-units,go-module,req-units", got)
	}

	// Valid checks.
	for _, tc := range []struct {
		name string
		kind string
		spec json.RawMessage
	}{
		{"bare-units nil spec", "bare-units", nil},
		{"bare-units null spec", "bare-units", json.RawMessage("null")},
		{"go-module omitted spec", "go-module", nil},
		{"go-module empty object spec", "go-module", json.RawMessage("{}")},
		{"go-module with root", "go-module", json.RawMessage(`{"root":"go"}`)},
		{"req-units with required pattern", "req-units", json.RawMessage(`{"pattern":"tools/*"}`)},
	} {
		if err := reg.CheckTaskUnits(tc.kind, tc.spec); err != nil {
			t.Errorf("%s: unexpected error: %v", tc.name, err)
		}
	}

	// Refusals.
	for _, tc := range []struct {
		name string
		kind string
		spec json.RawMessage
		want string
	}{
		{"unregistered kind", "cargo", nil, `unit kind "cargo" has no resolver`},
		{"resolver without Units", "path", nil, `resolver "path" does not support task family units (supported: [bare-units go-module req-units])`},
		{"non-empty spec when UnitsSpec is nil", "bare-units", json.RawMessage(`{"a":1}`), `unit kind "bare-units" takes no spec`},
		{"unknown property in optional UnitsSpec", "go-module", json.RawMessage(`{"dir":"go"}`), `unit kind "go-module" spec:`},
		{"omitted spec when required field exists", "req-units", nil, `unit kind "req-units" spec:`},
	} {
		err := reg.CheckTaskUnits(tc.kind, tc.spec)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: want error holding %q, got %v", tc.name, tc.want, err)
		}
	}
}

func TestTaskFamilyDecoratorArgsAndApply(t *testing.T) {
	reg := New(naming.Naming{})
	famSpec, ok := reg.Decorator("taskFamily", TargetType)
	if !ok {
		t.Fatal("core @taskFamily decorator not registered")
	}
	taskSpec, ok := reg.Decorator("task", TargetType)
	if !ok {
		t.Fatal("core @task decorator not registered")
	}

	// @taskFamily with string holds, uses (task + family), after (bare + object), unitSections.
	famArg := map[string]any{
		"name": "go-test",
		"over": map[string]any{
			"kind":       "go-module",
			"spec":       map[string]any{"root": "go"},
			"include":    []any{"go/*"},
			"exclude":    []any{"go/legacy"},
			"holds":      "**/*_test.go",
			"name":       "dir",
			"allowEmpty": true,
		},
		"run":    []any{"go", "test", "./{unit.dir}/..."},
		"inputs": []any{"go.work"},
		"uses": []any{
			map[string]any{"task": map[string]any{"class": "Prepare"}, "output": "deps"},
			map[string]any{"family": map[string]any{"class": "BuildFamily"}, "output": "bin", "by": "unit", "optional": true},
			map[string]any{"family": map[string]any{"class": "SchemaFamily"}, "output": "generated", "by": "covering"},
			map[string]any{"family": map[string]any{"class": "OtherSchemaFamily"}, "output": "generated", "by": "package"},
		},
		"after": []any{
			map[string]any{"class": "Lint"},
			map[string]any{"family": map[string]any{"class": "BuildFamily"}, "by": "unit", "optional": true},
		},
		"outputs":  []any{map[string]any{"name": "report", "paths": []any{"reports/{unit}.json"}, "keyBy": "content"}},
		"sections": map[string]any{"forge": map[string]any{"tier": "pr"}},
		"unitSections": map[string]any{
			"shop-api": map[string]any{"forge": map[string]any{"tier": "nightly"}},
		},
	}
	if err := famSpec.ValidateArgs([]any{famArg}); err != nil {
		t.Fatalf("ValidateArgs(valid @taskFamily): %v", err)
	}
	td := &ir.TypeDef{Name: "GoTest"}
	if err := famSpec.Apply(Node{Type: td}, []any{famArg}, Site{}); err != nil {
		t.Fatalf("Apply(valid @taskFamily): %v", err)
	}
	if td.TaskFamily == nil {
		t.Fatal("td.TaskFamily is nil")
	}
	if got := td.TaskFamily.Over.Holds; len(got) != 1 || got[0] != "**/*_test.go" {
		t.Errorf("over.holds = %v, want [**/*_test.go]", got)
	}
	if len(td.TaskFamily.Uses) != 4 || td.TaskFamily.Uses[3].By != "package" || td.TaskFamily.Uses[0].Task != "Prepare" || td.TaskFamily.Uses[1].Family != "BuildFamily" || !td.TaskFamily.Uses[1].Optional || td.TaskFamily.Uses[2].By != "covering" {
		t.Errorf("uses = %+v", td.TaskFamily.Uses)
	}
	if len(td.TaskFamily.After) != 2 || td.TaskFamily.After[0].Task != "Lint" || td.TaskFamily.After[1].Family != "BuildFamily" || td.TaskFamily.After[1].By != "unit" || !td.TaskFamily.After[1].Optional {
		t.Errorf("after = %+v", td.TaskFamily.After)
	}

	// Second decorator on same class is refused.
	if err := taskSpec.Apply(Node{Type: td}, []any{map[string]any{"run": []any{"true"}}}, Site{}); err == nil {
		t.Fatal("expected error applying @task on a @taskFamily class")
	}

	// over.holds as array normalizes cleanly.
	tdArr := &ir.TypeDef{Name: "ArrHolds"}
	arrArg := map[string]any{
		"over": map[string]any{"kind": "go-module", "holds": []any{"go.mod", "**/*_test.go"}},
		"run":  []any{"go", "test"},
	}
	if err := famSpec.ValidateArgs([]any{arrArg}); err != nil {
		t.Fatalf("ValidateArgs(array holds): %v", err)
	}
	if err := famSpec.Apply(Node{Type: tdArr}, []any{arrArg}, Site{}); err != nil {
		t.Fatalf("Apply(array holds): %v", err)
	}
	if got := strings.Join(tdArr.TaskFamily.Over.Holds, ","); got != "go.mod,**/*_test.go" {
		t.Errorf("array holds = %s", got)
	}

	// @task accepts { family, output, by: "covering" } and { task, output, by: "covering" }
	// and refuses by: "unit" / optional.
	taskValidFamUse := map[string]any{
		"run": []any{"deploy"},
		"uses": []any{
			map[string]any{"family": map[string]any{"class": "SchemaFamily"}, "output": "generated", "by": "covering"},
			map[string]any{"family": map[string]any{"class": "OtherSchemaFamily"}, "output": "generated", "by": "package"},
			map[string]any{"task": map[string]any{"class": "SchemaBuild"}, "output": "generated", "by": "covering"},
		},
	}
	if err := taskSpec.ValidateArgs([]any{taskValidFamUse}); err != nil {
		t.Fatalf("ValidateArgs(@task using covering): %v", err)
	}
	tdTask := &ir.TypeDef{Name: "Deploy"}
	if err := taskSpec.Apply(Node{Type: tdTask}, []any{taskValidFamUse}, Site{}); err != nil {
		t.Fatalf("Apply(@task using covering): %v", err)
	}
	if len(tdTask.Task.Uses) != 3 || tdTask.Task.Uses[1].By != "package" || tdTask.Task.Uses[0].Family != "SchemaFamily" || tdTask.Task.Uses[0].By != "covering" || tdTask.Task.Uses[2].Task != "SchemaBuild" || tdTask.Task.Uses[2].By != "covering" {
		t.Errorf("@task uses = %+v", tdTask.Task.Uses)
	}
	for name, bad := range map[string]map[string]any{
		"task uses by unit": {
			"run":  []any{"deploy"},
			"uses": []any{map[string]any{"family": map[string]any{"class": "SchemaFamily"}, "output": "generated", "by": "unit"}},
		},
		"task uses optional": {
			"run":  []any{"deploy"},
			"uses": []any{map[string]any{"family": map[string]any{"class": "SchemaFamily"}, "output": "generated", "optional": true}},
		},
	} {
		if err := taskSpec.ValidateArgs([]any{bad}); err == nil {
			t.Errorf("%s: expected ValidateArgs error", name)
		}
	}
}

func TestVerifyTaskFamilies(t *testing.T) {
	var seenReq TaskSectionRequest
	var seenOnlyOnFile bool
	reg := tasksRegistry(t)
	if err := reg.RegisterTaskResolver(TaskResolverSpec{
		Kind:      "go-module",
		Spec:      json.RawMessage(`{"type":"object","required":["dir"],"additionalProperties":false,"properties":{"dir":{"type":"string","minLength":1}}}`),
		Resolve:   func(TaskResolveRequest) (TaskResolution, error) { return TaskResolution{}, nil },
		UnitsSpec: json.RawMessage(`{"type":"object","additionalProperties":false,"properties":{"root":{"type":"string","minLength":1}}}`),
		Units:     func(TaskUnitsRequest) ([]TaskUnit, error) { return nil, nil },
	}); err != nil {
		t.Fatal(err)
	}
	if err := reg.RegisterTaskSection(TaskSectionSpec{
		Name: "ci",
		File: json.RawMessage(`{"type":"object","additionalProperties":false,"properties":{"runner":{"type":"string"}}}`),
		Task: json.RawMessage(`{"type":"object","required":["tier"],"additionalProperties":false,"properties":{"tier":{"type":"string"},"timeout":{"type":"integer"}}}`),
		Verify: func(req TaskSectionRequest, r VerifyReporter) {
			seenReq = req
			if req.File != nil && len(req.Tasks) == 0 && len(req.Families) == 0 {
				seenOnlyOnFile = true
			}
		},
	}); err != nil {
		t.Fatal(err)
	}
	spec, _ := reg.Kind(string(ir.SchemaKindTasks))
	no := false

	valid := func() *ir.Schema {
		s := ir.NewSchema("repo-tasks", ir.SchemaKindTasks)
		s.Types["Repo"] = &ir.TypeDef{Name: "Repo", Tasks: &ir.TasksDecl{
			Image: taskTestImage, Platform: "linux/amd64",
			Sections: map[string]map[string]any{
				"forge": {"tiers": []any{"pr", "nightly"}},
				"ci":    {"runner": "ubuntu-24.04"},
			},
		}}
		s.Types["Lint"] = &ir.TypeDef{Name: "Lint", Task: &ir.TaskDecl{
			Run:      []string{"golangci-lint", "run"},
			Outputs:  []ir.TaskOutput{{Name: "report", Kind: ir.TaskOutputValue}},
			Sections: map[string]map[string]any{"forge": {"tier": "pr"}},
		}}
		s.Types["BuildFamily"] = &ir.TypeDef{Name: "BuildFamily", TaskFamily: &ir.TaskFamilyDecl{
			Over: ir.TaskFamilyOver{
				Kind:    "go-module",
				Spec:    map[string]any{"root": "go"},
				Include: []string{"go/*"},
				Exclude: []string{"go/legacy"},
				Holds:   []string{"**/*.go"},
				Name:    "dir",
			},
			Run: []string{"bash", "-c", "cd {unit.dir} && echo ${HOME} && go build -o ../../dist/{unit}"},
			Outputs: []ir.TaskOutput{
				{Name: "bin", Paths: []string{"dist/{unit}", "{unit.dir}/out"}, KeyBy: ir.TaskOutputKeyByContent},
				{Name: "digest", Kind: ir.TaskOutputValue},
			},
			Env:      map[string]string{"UNIT_NAME": "{unit}", "UNIT_DIR": "{unit.dir}", "UNIT_FILE": "{unit.file}"},
			Sections: map[string]map[string]any{"ci": {"tier": "pr"}},
			UnitSections: map[string]map[string]map[string]any{
				"shop-api": {"ci": {"timeout": 300}},
			},
		}}
		s.Types["TestFamily"] = &ir.TypeDef{Name: "TestFamily", TaskFamily: &ir.TaskFamilyDecl{
			Over: ir.TaskFamilyOver{Kind: "go-module"},
			Run:  []string{"go", "test", "./{unit.dir}/..."},
			Uses: []ir.TaskUse{
				{Task: "Lint", Output: "report"},
				{Family: "BuildFamily", Output: "bin", By: "unit", Optional: true},
			},
			After: []ir.TaskFamilyAfter{
				{Task: "Lint"},
				{Family: "BuildFamily", By: "unit", Optional: true},
			},
		}}
		s.Types["Release"] = &ir.TypeDef{Name: "Release", Task: &ir.TaskDecl{
			Run:      []string{"release.sh"},
			Uses:     []ir.TaskUse{{Family: "BuildFamily", Output: "bin", By: "covering"}},
			After:    []string{"TestFamily"},
			Sections: map[string]map[string]any{"forge": {"tier": "nightly"}},
		}}
		s.Types["UncheckedFamily"] = &ir.TypeDef{Name: "UncheckedFamily", TaskFamily: &ir.TaskFamilyDecl{
			Over:     ir.TaskFamilyOver{Kind: "go-module"},
			Run:      []string{"bench.sh", "{unit}"},
			Hermetic: &no,
			Outputs:  []ir.TaskOutput{{Name: "result", Kind: ir.TaskOutputValue}},
		}}
		return s
	}

	var f findings
	spec.Verify(valid(), &f)
	if len(f.errs) > 0 {
		t.Fatalf("valid family schema failed verification: %v", f.errs)
	}
	if seenReq.Decl == nil || len(seenReq.FamilyNames) != 3 || strings.Join(seenReq.FamilyNames, ",") != "build-family,test-family,unchecked-family" {
		t.Errorf("TaskSectionRequest families/Decl = %+v", seenReq)
	}
	if string(seenReq.Families["build-family"]) != `{"tier":"pr"}` {
		t.Errorf("TaskSectionRequest Families[build-family] = %s", seenReq.Families["build-family"])
	}
	var merged map[string]any
	if err := json.Unmarshal(seenReq.UnitSections["build-family"]["shop-api"], &merged); err != nil || merged["tier"] != "pr" || merged["timeout"] != float64(300) {
		t.Errorf("TaskSectionRequest merged UnitSections = %s (err=%v)", seenReq.UnitSections["build-family"]["shop-api"], err)
	}

	// Section appearing ONLY on @tasks still triggers Verify with Decl & FamilyNames.
	onlyFile := ir.NewSchema("file-sec", ir.SchemaKindTasks)
	onlyFile.Types["Repo"] = &ir.TypeDef{Name: "Repo", Tasks: &ir.TasksDecl{
		Image: taskTestImage, Platform: "linux/amd64",
		Sections: map[string]map[string]any{"ci": {"runner": "ubuntu-24.04"}},
	}}
	onlyFile.Types["Mods"] = &ir.TypeDef{Name: "Mods", TaskFamily: &ir.TaskFamilyDecl{
		Over: ir.TaskFamilyOver{Kind: "go-module"},
		Run:  []string{"go", "vet", "./{unit.dir}/..."},
	}}
	seenOnlyOnFile = false
	var fOnly findings
	spec.Verify(onlyFile, &fOnly)
	if len(fOnly.errs) > 0 || !seenOnlyOnFile || seenReq.Decl == nil || len(seenReq.FamilyNames) != 1 {
		t.Fatalf("section only on @tasks: errs=%v seenOnlyOnFile=%v familyNames=%v", fOnly.errs, seenOnlyOnFile, seenReq.FamilyNames)
	}

	fam := func(s *ir.Schema, class string) *ir.TaskFamilyDecl { return s.Types[class].TaskFamily }
	task := func(s *ir.Schema, class string) *ir.TaskDecl { return s.Types[class].Task }

	for _, tc := range []struct {
		name   string
		change func(*ir.Schema)
		want   string
	}{
		{"class with both @task and @taskFamily", func(s *ir.Schema) {
			s.Types["Lint"].TaskFamily = &ir.TaskFamilyDecl{Over: ir.TaskFamilyOver{Kind: "go-module"}, Run: []string{"true"}}
		}, "class Lint is both an @task and an @taskFamily class"},
		{"invalid family name", func(s *ir.Schema) { fam(s, "BuildFamily").Name = "Bad Name" }, "task family Bad Name (class BuildFamily): its name is lowercase words joined by hyphens"},
		{"family collides with task name", func(s *ir.Schema) { fam(s, "BuildFamily").Name = "lint" }, "task family lint (class BuildFamily) and task (class Lint) are both named lint"},
		{"two families share a name", func(s *ir.Schema) { fam(s, "TestFamily").Name = "build-family" }, "task family build-family (class TestFamily) and task family (class BuildFamily) are both named build-family"},
		{"over unknown kind", func(s *ir.Schema) { fam(s, "BuildFamily").Over.Kind = "cargo" }, `over: unit kind "cargo" has no resolver`},
		{"over resolver without Units", func(s *ir.Schema) { fam(s, "BuildFamily").Over.Kind = "path" }, `over: resolver "path" does not support task family units`},
		{"over invalid spec", func(s *ir.Schema) { fam(s, "BuildFamily").Over.Spec = map[string]any{"bad": true} }, `over: unit kind "go-module" spec:`},
		{"over invalid name mode", func(s *ir.Schema) { fam(s, "BuildFamily").Over.Name = "file" }, `over.name is "file"; name is "dir" or "manifest"`},
		{"over bad include pattern", func(s *ir.Schema) { fam(s, "BuildFamily").Over.Include = []string{"../escape"} }, "over.include[0]:"},
		{"over bad exclude pattern", func(s *ir.Schema) { fam(s, "BuildFamily").Over.Exclude = []string{"/abs"} }, "over.exclude[0]:"},
		{"over bad holds pattern", func(s *ir.Schema) { fam(s, "BuildFamily").Over.Holds = []string{"a/**b"} }, "over.holds[0]:"},
		{"unknown placeholder in run", func(s *ir.Schema) { fam(s, "BuildFamily").Run = []string{"cargo", "test", "{crate}"} }, `run[2]: unknown placeholder "{crate}"`},
		{"unknown placeholder in env", func(s *ir.Schema) { fam(s, "BuildFamily").Env = map[string]string{"FOO": "{foo}"} }, `env["FOO"]: unknown placeholder "{foo}"`},
		{"unknown placeholder in output path", func(s *ir.Schema) { fam(s, "BuildFamily").Outputs[0].Paths = []string{"dist/{crate}"} }, `output bin: path "dist/{crate}": unknown placeholder "{crate}"`},
		{"output path escaping repo with placeholder", func(s *ir.Schema) { fam(s, "BuildFamily").Outputs[0].Paths = []string{"../{unit}"} }, `output bin: path "../{unit}"`},
		{"output absolute path with placeholder", func(s *ir.Schema) { fam(s, "BuildFamily").Outputs[0].Paths = []string{"/abs/{unit}"} }, `output bin: path "/abs/{unit}"`},
		{"keyBy content on non-hermetic family", func(s *ir.Schema) { fam(s, "UncheckedFamily").Outputs[0].KeyBy = ir.TaskOutputKeyByContent }, `output result sets keyBy "content" on a task that is not hermetic`},
		{"task uses family with by unit", func(s *ir.Schema) { task(s, "Release").Uses[0].By = "unit" }, `a task may only use a family with no by or by: "covering"`},
		{"task uses task with by unit", func(s *ir.Schema) {
			task(s, "Release").Uses = []ir.TaskUse{{Task: "Lint", Output: "report", By: "unit"}}
		}, `a task use may only set by: "covering"`},
		{"task uses task covering on non-paths output", func(s *ir.Schema) {
			task(s, "Lint").Outputs = []ir.TaskOutput{{Name: "digest", Kind: ir.TaskOutputValue}}
			task(s, "Release").Uses = []ir.TaskUse{{Task: "Lint", Output: "digest", By: "covering"}}
		}, `by: "covering", which requires an output of kind paths`},
		{"task uses family with optional", func(s *ir.Schema) { task(s, "Release").Uses[0].Optional = true }, `optional is only valid on a family's by: "unit" use`},
		{"task uses family covering on value output", func(s *ir.Schema) { task(s, "Release").Uses[0].Output = "digest" }, `by: "covering", which requires an output of kind paths`},
		{"task uses family via task field", func(s *ir.Schema) { task(s, "Release").Uses = []ir.TaskUse{{Task: "BuildFamily", Output: "bin"}} }, "with task, which is a task family (use family instead)"},
		{"task uses task via family field", func(s *ir.Schema) { task(s, "Release").Uses = []ir.TaskUse{{Family: "Lint", Output: "report"}} }, "with family, which is a task (use task instead)"},
		{"hermetic task uses non-hermetic family", func(s *ir.Schema) {
			task(s, "Release").Uses = []ir.TaskUse{{Family: "UncheckedFamily", Output: "result"}}
		}, "is hermetic and uses output result of task family unchecked-family, which is not"},
		{"family self use", func(s *ir.Schema) { fam(s, "BuildFamily").Uses = []ir.TaskUse{{Family: "BuildFamily", Output: "bin"}} }, "uses its own output bin"},
		{"family optional use without by unit", func(s *ir.Schema) { fam(s, "TestFamily").Uses[1].By = "covering" }, `optional requires by: "unit"`},
		{"package use on non-schema family", func(s *ir.Schema) { task(s, "Release").Uses[0].By = "package" }, "requires a schema family with a content-keyed paths output"},
		{"family covering use on value output", func(s *ir.Schema) {
			fam(s, "TestFamily").Uses = []ir.TaskUse{{Family: "BuildFamily", Output: "digest", By: "covering"}}
		}, `by: "covering", which requires an output of kind paths`},
		{"hermetic family uses non-hermetic family", func(s *ir.Schema) {
			fam(s, "TestFamily").Uses = []ir.TaskUse{{Family: "UncheckedFamily", Output: "result"}}
		}, "is hermetic and uses output result of task family unchecked-family, which is not"},
		{"family after self", func(s *ir.Schema) { fam(s, "BuildFamily").After = []ir.TaskFamilyAfter{{Family: "BuildFamily"}} }, "comes after itself"},
		{"family after optional without by unit", func(s *ir.Schema) { fam(s, "TestFamily").After[1].By = "" }, `optional requires by: "unit"`},
		{"family after by covering", func(s *ir.Schema) { fam(s, "TestFamily").After[1].By = "covering" }, `after only supports by: "unit"`},
		{"family after by unit on task", func(s *ir.Schema) { fam(s, "TestFamily").After[0].By = "unit" }, `by: "unit" requires a task family`},
		{"family after family pointing to task", func(s *ir.Schema) { fam(s, "TestFamily").After = []ir.TaskFamilyAfter{{Family: "Lint"}} }, "comes after lint with family, which is a task"},
		{"family after duplicate", func(s *ir.Schema) {
			fam(s, "TestFamily").After = []ir.TaskFamilyAfter{{Task: "BuildFamily"}, {Family: "BuildFamily", By: "unit"}}
		}, "names build-family twice in after"},
		{"cycle between task and family", func(s *ir.Schema) {
			fam(s, "BuildFamily").After = []ir.TaskFamilyAfter{{Task: "Release"}}
		}, "form a cycle through uses and after"},
		{"cycle between two families", func(s *ir.Schema) {
			fam(s, "BuildFamily").After = []ir.TaskFamilyAfter{{Family: "TestFamily"}}
		}, "form a cycle through uses and after"},
		{"unitSections invalid unit name", func(s *ir.Schema) {
			fam(s, "BuildFamily").UnitSections = map[string]map[string]map[string]any{"Bad Unit": {"ci": {"timeout": 10}}}
		}, `unitSections names unit "Bad Unit"`},
		{"unitSections unregistered section", func(s *ir.Schema) {
			fam(s, "BuildFamily").UnitSections = map[string]map[string]map[string]any{"shop-api": {"jenkins": {"node": "big"}}}
		}, `unitSections["shop-api"]: section "jenkins" is not registered`},
		{"unitSections merged fails schema", func(s *ir.Schema) {
			fam(s, "BuildFamily").UnitSections = map[string]map[string]map[string]any{"shop-api": {"ci": {"timeout": "slow"}}}
		}, `unitSections["shop-api"]: section "ci":`},
		{"unitOverrides invalid unit name", func(s *ir.Schema) {
			fam(s, "BuildFamily").UnitOverrides = map[string]ir.TaskFamilyUnitOverride{"Bad Unit": {Run: []string{"go", "test"}}}
		}, `unitOverrides names unit "Bad Unit"`},
		{"unitOverrides empty run", func(s *ir.Schema) {
			fam(s, "BuildFamily").UnitOverrides = map[string]ir.TaskFamilyUnitOverride{"shop-api": {Run: []string{}}}
		}, `unitOverrides["shop-api"]: run is empty`},
		{"unitOverrides unknown placeholder", func(s *ir.Schema) {
			fam(s, "BuildFamily").UnitOverrides = map[string]ir.TaskFamilyUnitOverride{"shop-api": {Run: []string{"test", "{nope}"}}}
		}, `unitOverrides["shop-api"]: run[1]: unknown placeholder`},
		{"unitOverrides unknown uses target", func(s *ir.Schema) {
			fam(s, "BuildFamily").UnitOverrides = map[string]ir.TaskFamilyUnitOverride{"shop-api": {Uses: []ir.TaskUse{{Task: "Ghost", Output: "out"}}}}
		}, `unitOverrides["shop-api"]: uses output out of Ghost`},
		{"unitOverrides cycle through uses", func(s *ir.Schema) {
			fam(s, "BuildFamily").UnitOverrides = map[string]ir.TaskFamilyUnitOverride{"shop-api": {After: []ir.TaskFamilyAfter{{Task: "Release"}}}}
		}, "form a cycle through uses and after"},
		{"unitOverrides conflicts with unitSections", func(s *ir.Schema) {
			fam(s, "BuildFamily").UnitSections = map[string]map[string]map[string]any{"shop-api": {"ci": {"timeout": 10}}}
			fam(s, "BuildFamily").UnitOverrides = map[string]ir.TaskFamilyUnitOverride{"shop-api": {Sections: map[string]map[string]any{"ci": {"timeout": 20}}}}
		}, `unitOverrides["shop-api"]: sets sections in both unitSections and unitOverrides`},
		{"unitOverrides merged section fails schema", func(s *ir.Schema) {
			fam(s, "BuildFamily").UnitOverrides = map[string]ir.TaskFamilyUnitOverride{"shop-api": {Sections: map[string]map[string]any{"ci": {"timeout": "slow"}}}}
		}, `unitOverrides["shop-api"]: section "ci":`},
		{"task sets both image and toolchain", func(s *ir.Schema) {
			s.Types["Lint"].Task.Image = "sha256:6a1f0c5d2b7e4f8093a1c6d5e4b3a29187f6e5d4c3b2a1908f7e6d5c4b3a2918"
			s.Types["Lint"].Task.Toolchain = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
		}, "sets both image and toolchain"},
		{"tasks sets both image and toolchain", func(s *ir.Schema) {
			s.Types["Repo"].Tasks.Toolchain = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
		}, "@tasks sets both image and toolchain"},
		{"task toolchain bad digest", func(s *ir.Schema) {
			s.Types["Lint"].Task.Toolchain = "xcode-16"
		}, "toolchain is \"xcode-16\""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := valid()
			tc.change(s)
			var f findings
			spec.Verify(s, &f)
			for _, err := range f.errs {
				if strings.Contains(err, tc.want) {
					return
				}
			}
			t.Fatalf("want an error holding %q, got %v", tc.want, f.errs)
		})
	}
}

func TestVerifyTasksAcceptsHermeticToolchainWithoutImage(t *testing.T) {
	reg := tasksRegistry(t)
	spec, ok := reg.Kind(string(ir.SchemaKindTasks))
	if !ok {
		t.Fatal("Tasks kind not registered")
	}
	tcDigest := "sha256:1111111111111111111111111111111111111111111111111111111111111111"
	imgDigest := "sha256:6a1f0c5d2b7e4f8093a1c6d5e4b3a29187f6e5d4c3b2a1908f7e6d5c4b3a2918"
	schema := &ir.Schema{
		Name: "repo-tasks",
		Kind: ir.SchemaKindTasks,
		Types: map[string]*ir.TypeDef{
			"Repo": {
				Name:  "Repo",
				Owner: "src/tasks.schema.ts",
				Tasks: &ir.TasksDecl{Image: imgDigest, Platform: "linux/amd64"},
			},
			"DarwinCheck": {
				Name:  "DarwinCheck",
				Owner: "src/tasks.schema.ts",
				Task: &ir.TaskDecl{
					Run:       []string{"swift", "test"},
					Platform:  "darwin/arm64",
					Toolchain: tcDigest,
				},
			},
			"LinuxCheck": {
				Name:  "LinuxCheck",
				Owner: "src/tasks.schema.ts",
				Task:  &ir.TaskDecl{Run: []string{"go", "test", "./..."}},
			},
		},
	}
	var f findings
	spec.Verify(schema, &f)
	if len(f.errs) > 0 {
		t.Fatalf("unexpected verification errors: %v", f.errs)
	}
}

func TestVerifyTasksMultiPlatformAndProfiles(t *testing.T) {
	reg := tasksRegistry(t)
	spec, ok := reg.Kind(string(ir.SchemaKindTasks))
	if !ok {
		t.Fatal("Tasks kind not registered")
	}
	imgLinux := "sha256:6a1f0c5d2b7e4f8093a1c6d5e4b3a29187f6e5d4c3b2a1908f7e6d5c4b3a2918"
	imgArm := "sha256:7b2f0c5d2b7e4f8093a1c6d5e4b3a29187f6e5d4c3b2a1908f7e6d5c4b3a2919"
	tcDarwin := "sha256:1111111111111111111111111111111111111111111111111111111111111111"

	valid := func() *ir.Schema {
		return &ir.Schema{
			Name: "repo-tasks",
			Kind: ir.SchemaKindTasks,
			Types: map[string]*ir.TypeDef{
				"Repo": {
					Name:  "Repo",
					Owner: "src/tasks.schema.ts",
					Tasks: &ir.TasksDecl{
						Image:    imgLinux,
						Platform: "linux/amd64",
						Platforms: map[string]ir.TaskPlatformProfile{
							"linux/arm64":  {Image: imgArm},
							"darwin/arm64": {Toolchain: tcDarwin, Sections: map[string]map[string]any{"labels": {"os": "mac"}}},
						},
					},
				},
				"Build": {
					Name:  "Build",
					Owner: "src/tasks.schema.ts",
					Task: &ir.TaskDecl{
						Run:       []string{"build", "--target", "{platform}", "{platform.os}", "{platform.arch}"},
						Platforms: []string{"linux/amd64", "linux/arm64", "darwin/arm64"},
						Outputs: []ir.TaskOutput{
							{Name: "bin", Kind: ir.TaskOutputPaths, Paths: []string{"dist/{platform.os}-{platform.arch}/app"}},
						},
					},
				},
				"Test": {
					Name:  "Test",
					Owner: "src/tasks.schema.ts",
					Task: &ir.TaskDecl{
						Run:       []string{"test", "{platform}"},
						Platforms: []string{"linux/amd64", "darwin/arm64"},
						Uses:      []ir.TaskUse{{Task: "Build", Output: "bin"}},
					},
				},
				"Release": {
					Name:  "Release",
					Owner: "src/tasks.schema.ts",
					Task: &ir.TaskDecl{
						Run:  []string{"release"},
						Uses: []ir.TaskUse{{Task: "Build", Output: "bin", Platform: "darwin/arm64"}},
					},
				},
			},
		}
	}

	var f findings
	spec.Verify(valid(), &f)
	if len(f.errs) > 0 {
		t.Fatalf("valid multi-platform schema failed verification: %v", f.errs)
	}

	for _, tc := range []struct {
		name   string
		change func(*ir.Schema)
		want   string
	}{
		{"profile invalid platform key", func(s *ir.Schema) {
			s.Types["Repo"].Tasks.Platforms["macos"] = ir.TaskPlatformProfile{Toolchain: tcDarwin}
		}, `platforms names "macos"`},
		{"profile both image and toolchain", func(s *ir.Schema) {
			s.Types["Repo"].Tasks.Platforms["darwin/arm64"] = ir.TaskPlatformProfile{Image: imgLinux, Toolchain: tcDarwin}
		}, `platforms["darwin/arm64"] sets both image and toolchain`},
		{"profile invalid section", func(s *ir.Schema) {
			s.Types["Repo"].Tasks.Platforms["darwin/arm64"] = ir.TaskPlatformProfile{Toolchain: tcDarwin, Sections: map[string]map[string]any{"forge": {"tier": 42}}}
		}, `platforms["darwin/arm64"]: section "forge"`},
		{"task sets both platform and platforms", func(s *ir.Schema) {
			s.Types["Build"].Task.Platform = "linux/amd64"
		}, "sets both platform and platforms"},
		{"task platform lacks image and toolchain", func(s *ir.Schema) {
			s.Types["Repo"].Tasks.Image = ""
			s.Types["Build"].Task.Platforms = []string{"darwin/arm64", "linux/amd64"}
		}, "is hermetic on platform linux/amd64 and has no image or toolchain"},
		{"multi-platform task cannot use unit placeholder", func(s *ir.Schema) {
			s.Types["Build"].Task.Run = []string{"build", "{unit}"}
		}, `unknown placeholder "{unit}"`},
		{"cross-platform consumer missing target platform", func(s *ir.Schema) {
			s.Types["Build"].Task.Platforms = []string{"linux/amd64"}
		}, "on platform darwin/arm64, which build does not declare"},
		{"explicit platform not declared on target", func(s *ir.Schema) {
			s.Types["Release"].Task.Uses[0].Platform = "windows/amd64"
		}, `specifies platform "windows/amd64", which build does not declare`},
		{"explicit platform on single-platform target", func(s *ir.Schema) {
			s.Types["Single"] = &ir.TypeDef{
				Name:  "Single",
				Owner: "src/tasks.schema.ts",
				Task: &ir.TaskDecl{
					Run:     []string{"single"},
					Outputs: []ir.TaskOutput{{Name: "out", Kind: ir.TaskOutputValue}},
				},
			}
			s.Types["Release"].Task.Uses = []ir.TaskUse{{Task: "Single", Output: "out", Platform: "linux/amd64"}}
		}, "does not declare platforms"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := valid()
			tc.change(s)
			var f findings
			spec.Verify(s, &f)
			for _, err := range f.errs {
				if strings.Contains(err, tc.want) {
					return
				}
			}
			t.Fatalf("want error containing %q, got %v", tc.want, f.errs)
		})
	}
}

func TestTaskFamilyActions(t *testing.T) {
	reg := New(naming.Naming{})
	spec, ok := reg.Decorator("taskFamily", TargetType)
	if !ok {
		t.Fatal("missing @taskFamily")
	}
	resolver := TaskResolverSpec{
		Kind: "custom", Resolve: func(TaskResolveRequest) (TaskResolution, error) { return TaskResolution{}, nil },
		Actions: map[string]TaskAction{"test": {Run: []string{"check", "{unit.file}"}, InputPaths: []string{"tool.cfg"}}},
	}
	if err := reg.RegisterTaskResolver(resolver); err == nil {
		t.Fatal("registered actions without unit discovery")
	}
	resolver.Units = func(TaskUnitsRequest) ([]TaskUnit, error) { return nil, nil }
	resolver.Actions["invalid"] = TaskAction{}
	if err := reg.RegisterTaskResolver(resolver); err == nil {
		t.Fatal("registered an action without a command")
	}
	delete(resolver.Actions, "invalid")
	if err := reg.RegisterTaskResolver(resolver); err != nil {
		t.Fatal(err)
	}
	over := map[string]any{"kind": "custom"}
	for _, arg := range []map[string]any{
		{"over": over},
		{"over": over, "action": ""},
		{"over": over, "action": "test", "run": []any{"check"}},
	} {
		if err := spec.ValidateArgs([]any{arg}); err == nil {
			t.Errorf("accepted ambiguous or missing command: %v", arg)
		}
	}
	td := &ir.TypeDef{Name: "Check"}
	if err := spec.Apply(Node{Type: td}, []any{map[string]any{"over": over, "action": "vet"}}, Site{}); err == nil || !strings.Contains(err.Error(), `"custom" does not support action "vet"`) {
		t.Fatalf("unsupported action: %v", err)
	}
	args := []any{map[string]any{"over": over, "action": "test", "inputs": []any{"user.cfg"}, "unitOverrides": map[string]any{"one": map[string]any{"run": []any{"special"}}}}}
	if err := spec.ValidateArgs(args); err != nil {
		t.Fatal(err)
	}
	if err := spec.Apply(Node{Type: td}, args, Site{}); err != nil {
		t.Fatal(err)
	}
	fam := td.TaskFamily
	if strings.Join(fam.Run, " ") != "check {unit.file}" || len(fam.Inputs) != 2 || strings.Join(fam.UnitOverrides["one"].Run, " ") != "special" {
		t.Fatalf("action failed to compose with family inputs and overrides: %+v", fam)
	}
}
