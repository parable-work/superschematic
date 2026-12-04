package ir

import (
	"reflect"
	"testing"
)

func TestTaskName(t *testing.T) {
	for class, want := range map[string]string{
		"Lint":        "lint",
		"SchemaBuild": "schema-build",
		"GoTest":      "go-test",
		"APIBuild":    "api-build",
		"E2e":         "e2e",
		"Build2Go":    "build2-go",
		"snake_case":  "snake-case",
	} {
		if got := TaskName(class, nil); got != want {
			t.Errorf("TaskName(%s) = %s, want %s", class, got, want)
		}
	}
	if got := TaskName("GoTest", &TaskDecl{Name: "test"}); got != "test" {
		t.Errorf("a declared name: %s", got)
	}
}

// TestTasksOf: the tasks come sorted by name, each edge's class read as
// its task's name, with the image, the platform and hermetic in effect.
func TestTasksOf(t *testing.T) {
	no := false
	s := NewSchema("repo-tasks", SchemaKindTasks)
	s.Types["Repo"] = &TypeDef{Name: "Repo", Tasks: &TasksDecl{
		Image: "sha256:default", Platform: "linux/amd64",
		Sections: map[string]map[string]any{"forge": {"tiers": []any{"pr"}}},
	}}
	s.Types["SchemaBuild"] = &TypeDef{Name: "SchemaBuild", Owner: "src/tasks.schema.ts", Task: &TaskDecl{
		Run: []string{"build"},
		Outputs: []TaskOutput{
			{Name: "generated", Paths: []string{"dist"}, KeyBy: TaskOutputKeyByContent},
			{Name: "image", Kind: TaskOutputImage},
			{Name: "version", Kind: TaskOutputValue, KeyBy: TaskOutputKeyByKey},
		},
	}}
	s.Types["GoTest"] = &TypeDef{Name: "GoTest", Task: &TaskDecl{
		Name: "test", Run: []string{"go", "test"},
		Uses: []TaskUse{{Task: "SchemaBuild", Output: "generated"}}, After: []string{"Lint", "Missing"},
		Image: "sha256:own", Platform: "linux/arm64",
	}}
	s.Types["Lint"] = &TypeDef{Name: "Lint", Task: &TaskDecl{Run: []string{"lint"}, Hermetic: &no}}

	got := TasksOf(s)
	if got.Service != "repo-tasks" || got.Image != "sha256:default" || got.Platform != "linux/amd64" || len(got.Sections) != 1 {
		t.Fatalf("defaults: %+v", got)
	}
	var names []string
	for _, task := range got.Tasks {
		names = append(names, task.Name)
	}
	if !reflect.DeepEqual(names, []string{"lint", "schema-build", "test"}) {
		t.Fatalf("names = %v", names)
	}
	lint, build, test := got.Task("lint"), got.Task("schema-build"), got.Task("test")
	if lint.Hermetic || !build.Hermetic || !test.Hermetic {
		t.Errorf("hermetic: lint %v, schema-build %v, test %v", lint.Hermetic, build.Hermetic, test.Hermetic)
	}
	if build.Image != "sha256:default" || build.OwnImage || build.Platform != "linux/amd64" || build.OwnPlatform {
		t.Errorf("a task takes the defaults: %+v", build)
	}
	if test.Image != "sha256:own" || !test.OwnImage || test.Platform != "linux/arm64" || !test.OwnPlatform {
		t.Errorf("a task's own image and platform: %+v", test)
	}
	if build.Class != "SchemaBuild" || build.File != "src/tasks.schema.ts" {
		t.Errorf("a task's class and file: %+v", build)
	}
	// An edge that names a class with no @task keeps the class's name,
	// for the kind's verification to name.
	if !reflect.DeepEqual(test.Uses, []TaskUse{{Task: "schema-build", Output: "generated"}}) || !reflect.DeepEqual(test.After, []string{"lint", "Missing"}) {
		t.Errorf("edges: uses %v, after %v", test.Uses, test.After)
	}
	if out, ok := build.Output("generated"); !ok || out.OutputKind() != TaskOutputPaths || out.KeyBy != TaskOutputKeyByContent || out.OutputKeyBy() != TaskOutputKeyByContent {
		t.Errorf("an output with paths and keyBy content: %+v, %v", out, ok)
	}
	if out, ok := build.Output("image"); !ok || out.OutputKind() != TaskOutputImage || out.KeyBy != "" || out.OutputKeyBy() != TaskOutputKeyByKey {
		t.Errorf("an image output with default keyBy: %+v, %v", out, ok)
	}
	if out, ok := build.Output("version"); !ok || out.OutputKind() != TaskOutputValue || out.KeyBy != TaskOutputKeyByKey || out.OutputKeyBy() != TaskOutputKeyByKey {
		t.Errorf("a value output with keyBy key: %+v, %v", out, ok)
	}
	if _, ok := build.Output("sdk"); ok || got.Task("deploy") != nil {
		t.Error("an output and a task the schema does not declare")
	}

	if TasksOf(NewSchema("empty", SchemaKindTasks)) != nil || TasksOf(nil) != nil {
		t.Error("a schema that declares no task has none")
	}
}

func TestTaskOutputKeyBy(t *testing.T) {
	for _, tc := range []struct {
		keyBy TaskOutputKeyBy
		want  TaskOutputKeyBy
	}{
		{"", TaskOutputKeyByKey},
		{TaskOutputKeyByKey, TaskOutputKeyByKey},
		{TaskOutputKeyByContent, TaskOutputKeyByContent},
		{"hash", "hash"},
	} {
		out := TaskOutput{Name: "out", KeyBy: tc.keyBy}
		if got := out.OutputKeyBy(); got != tc.want {
			t.Errorf("TaskOutput{KeyBy: %q}.OutputKeyBy() = %q, want %q", tc.keyBy, got, tc.want)
		}
	}
}

func TestTasksOfFamilies(t *testing.T) {
	no := false
	s := NewSchema("repo-tasks", SchemaKindTasks)
	s.Types["Repo"] = &TypeDef{Name: "Repo", Tasks: &TasksDecl{
		Image: "sha256:default", Platform: "linux/amd64",
	}}
	s.Types["Lint"] = &TypeDef{Name: "Lint", Task: &TaskDecl{
		Run:     []string{"lint"},
		Outputs: []TaskOutput{{Name: "report", Kind: TaskOutputValue}},
	}}
	s.Types["SchemaFamily"] = &TypeDef{Name: "SchemaFamily", Owner: "src/tasks.schema.ts", TaskFamily: &TaskFamilyDecl{
		Over:    TaskFamilyOver{Kind: "schema", Spec: map[string]any{"root": "schemas"}, Include: []string{"schemas/*"}},
		Run:     []string{"superschematic", "build", "{unit.dir}"},
		Outputs: []TaskOutput{{Name: "generated", Paths: []string{"dist/{unit}"}, KeyBy: TaskOutputKeyByContent}},
	}}
	s.Types["GoTestFamily"] = &TypeDef{Name: "GoTestFamily", TaskFamily: &TaskFamilyDecl{
		Name:     "go-test",
		Over:     TaskFamilyOver{Kind: "go-module", Holds: []string{"**/*_test.go"}, Name: "dir", AllowEmpty: true},
		Run:      []string{"go", "test", "./{unit.dir}/..."},
		Uses:     []TaskUse{{Task: "Lint", Output: "report"}, {Family: "SchemaFamily", Output: "generated", By: "covering"}, {Family: "SchemaFamily", Output: "generated", By: "unit", Optional: true}},
		After:    []TaskFamilyAfter{{Task: "Lint"}, {Task: "SchemaFamily"}, {Family: "SchemaFamily", By: "unit", Optional: true}, {Task: "Missing"}},
		Image:    "sha256:own",
		Platform: "linux/arm64",
		Hermetic: &no,
		UnitSections: map[string]map[string]map[string]any{
			"shop-api": {"forge": {"tier": "nightly"}},
		},
	}}
	s.Types["Deploy"] = &TypeDef{Name: "Deploy", Task: &TaskDecl{
		Run:   []string{"deploy.sh"},
		Uses:  []TaskUse{{Family: "SchemaFamily", Output: "generated", By: "covering"}},
		After: []string{"GoTestFamily", "Lint"},
	}}

	got := TasksOf(s)
	if got == nil {
		t.Fatal("TasksOf returned nil")
	}
	var familyNames []string
	for _, fam := range got.Families {
		familyNames = append(familyNames, fam.Name)
	}
	if !reflect.DeepEqual(familyNames, []string{"go-test", "schema-family"}) {
		t.Fatalf("family names = %v", familyNames)
	}
	sf := got.Family("schema-family")
	gt := got.Family("go-test")
	if sf == nil || gt == nil || got.Family("missing") != nil {
		t.Fatalf("Family lookup failed: sf=%v gt=%v", sf, gt)
	}
	if sf.Class != "SchemaFamily" || sf.File != "src/tasks.schema.ts" || !sf.Hermetic || sf.Image != "sha256:default" || sf.OwnImage || sf.Platform != "linux/amd64" || sf.OwnPlatform {
		t.Errorf("schema-family defaults: %+v", sf)
	}
	if gt.Hermetic || gt.Image != "sha256:own" || !gt.OwnImage || gt.Platform != "linux/arm64" || !gt.OwnPlatform {
		t.Errorf("go-test overrides: %+v", gt)
	}
	if out, ok := sf.Output("generated"); !ok || out.OutputKind() != TaskOutputPaths || out.KeyBy != TaskOutputKeyByContent {
		t.Errorf("schema-family output: %+v, %v", out, ok)
	}
	if _, ok := sf.Output("missing"); ok {
		t.Error("unexpected missing output on schema-family")
	}
	wantFamUses := []TaskUse{
		{Task: "lint", Output: "report"},
		{Family: "schema-family", Output: "generated", By: "covering"},
		{Family: "schema-family", Output: "generated", By: "unit", Optional: true},
	}
	if !reflect.DeepEqual(gt.Uses, wantFamUses) {
		t.Errorf("go-test Uses = %+v, want %+v", gt.Uses, wantFamUses)
	}
	wantFamAfter := []TaskFamilyAfter{
		{Task: "lint"},
		{Family: "schema-family"},
		{Family: "schema-family", By: "unit", Optional: true},
		{Task: "Missing"},
	}
	if !reflect.DeepEqual(gt.After, wantFamAfter) {
		t.Errorf("go-test After = %+v, want %+v", gt.After, wantFamAfter)
	}
	deploy := got.Task("deploy")
	if !reflect.DeepEqual(deploy.Uses, []TaskUse{{Family: "schema-family", Output: "generated", By: "covering"}}) {
		t.Errorf("deploy Uses = %+v", deploy.Uses)
	}
	if !reflect.DeepEqual(deploy.After, []string{"go-test", "lint"}) {
		t.Errorf("deploy After = %v", deploy.After)
	}

	// Schema with only a @taskFamily still yields non-nil TasksOf.
	onlyFam := NewSchema("only-fam", SchemaKindTasks)
	onlyFam.Types["Checks"] = &TypeDef{Name: "Checks", TaskFamily: &TaskFamilyDecl{
		Over: TaskFamilyOver{Kind: "go-module"},
		Run:  []string{"go", "vet", "./{unit.dir}/..."},
	}}
	if res := TasksOf(onlyFam); res == nil || len(res.Families) != 1 || res.Families[0].Name != "checks" {
		t.Fatalf("only-fam TasksOf = %+v", res)
	}
	var nilTasks *Tasks
	if nilTasks.Family("any") != nil {
		t.Error("nil Tasks.Family must return nil")
	}
}
