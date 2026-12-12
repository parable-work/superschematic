package tasks

import (
	"encoding/json"
	"os"
	"reflect"
	"sort"
	"strings"
	"testing"
)

const testImage = "sha256:6a1f0c5d2b7e4f8093a1c6d5e4b3a29187f6e5d4c3b2a1908f7e6d5c4b3a2918"

func testFile() *File {
	return &File{
		Version:  FileVersion,
		Image:    testImage,
		Platform: "linux/amd64",
		Tasks: map[string]Task{
			"build": {
				Run:      []string{"make", "build"},
				Inputs:   []Input{{Kind: InputPath, Spec: json.RawMessage(`{"paths":["src"]}`)}},
				Outputs:  []Output{{Name: "bin", Kind: OutputPaths, Paths: []string{"bin"}}},
				Hermetic: true,
			},
			"test": {
				Run:      []string{"make", "test"},
				Uses:     []Use{{Task: "build", Output: "bin"}},
				After:    []string{"build"},
				Services: []Service{{Name: "postgres", Image: "postgres@" + testImage}},
				Env:      map[string]string{"B": "2", "A": "<1>"},
				Hermetic: true,
				Sections: map[string]json.RawMessage{"forge": json.RawMessage(`{"tier":"pr","b":1,"a":2}`)},
			},
		},
		Sections: map[string]json.RawMessage{"forge": json.RawMessage(`{"tiers":["pr"]}`)},
	}
}

// TestTheFileIsWrittenOneWay: keys sorted at every depth, a section's
// among them, a two-space indent, no HTML escaping and a trailing newline,
// so the same file gives the same bytes on every machine.
func TestTheFileIsWrittenOneWay(t *testing.T) {
	data, err := testFile().Encode()
	if err != nil {
		t.Fatal(err)
	}
	text := string(data)
	if !strings.HasSuffix(text, "}\n") || strings.HasSuffix(text, "\n\n") {
		t.Errorf("the file ends in one newline, got %q", text[len(text)-4:])
	}
	for _, want := range []string{
		"{\n  \"image\": ",
		"\"A\": \"<1>\",\n        \"B\": \"2\"",
		"\"a\": 2,\n          \"b\": 1,\n          \"tier\": \"pr\"",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("the file does not hold %q:\n%s", want, text)
		}
	}
	keys := regexpKeys(text)
	if !sort.StringsAreSorted(keys) {
		t.Errorf("the top-level keys are not sorted: %v", keys)
	}
	file, err := Decode(data)
	if err != nil {
		t.Fatal(err)
	}
	again, err := file.Encode()
	if err != nil {
		t.Fatal(err)
	}
	if string(again) != text {
		t.Errorf("a decoded file encodes to other bytes:\n%s\n%s", text, again)
	}
}

func regexpKeys(text string) []string {
	var keys []string
	for _, line := range strings.Split(text, "\n") {
		if strings.HasPrefix(line, "  \"") {
			keys = append(keys, strings.SplitN(strings.TrimPrefix(line, "  \""), "\"", 2)[0])
		}
	}
	return keys
}

// TestAReaderRefusesWhatItDoesNotKnow: a field this version does not hold
// and a version newer than it reads are refused, and named. The three
// open places take anything.
func TestAReaderRefusesWhatItDoesNotKnow(t *testing.T) {
	valid, err := testFile().Encode()
	if err != nil {
		t.Fatal(err)
	}
	edit := func(change func(doc map[string]any)) []byte {
		var doc map[string]any
		if err := json.Unmarshal(valid, &doc); err != nil {
			t.Fatal(err)
		}
		change(doc)
		data, err := json.Marshal(doc)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	task := func(doc map[string]any, name string) map[string]any {
		return doc["tasks"].(map[string]any)[name].(map[string]any)
	}
	for _, tc := range []struct {
		name   string
		change func(map[string]any)
		want   string
	}{
		{"a newer version", func(d map[string]any) { d["version"] = 3 }, "task file has version 3, and this reader reads up to version 2: update the reader before the file"},
		{"no version", func(d map[string]any) { delete(d, "version") }, "task file has no version"},
		{"an unknown field of the file", func(d map[string]any) { d["triggers"] = []any{} }, `unknown field "triggers"`},
		{"an unknown field of a task", func(d map[string]any) { task(d, "build")["tier"] = "pr" }, `unknown field "tier"`},
		{"an unknown field of an input", func(d map[string]any) {
			task(d, "build")["inputs"].([]any)[0].(map[string]any)["glob"] = "src/**"
		}, `unknown field "glob"`},
		{"a task with no command", func(d map[string]any) { task(d, "build")["run"] = []any{} }, "run"},
		{"a task that does not say whether it is hermetic", func(d map[string]any) { delete(task(d, "build"), "hermetic") }, "hermetic"},
		{"an image by tag", func(d map[string]any) { d["image"] = "ubuntu:24.04" }, "image"},
		{"a service container by tag", func(d map[string]any) {
			task(d, "test")["services"].([]any)[0].(map[string]any)["image"] = "postgres:16"
		}, "image"},
		{"a task name that is no name", func(d map[string]any) { d["tasks"].(map[string]any)["Build It"] = task(d, "build") }, "Build It"},
		{"an invalid output keyBy", func(d map[string]any) {
			task(d, "build")["outputs"].([]any)[0].(map[string]any)["keyBy"] = "digest"
		}, "keyBy"},
		{"version 1 with output keyBy content", func(d map[string]any) {
			d["version"] = 1
			task(d, "build")["outputs"].([]any)[0].(map[string]any)["keyBy"] = OutputKeyByContent
		}, "version 1"},
		{"version 1 with output keyBy key", func(d map[string]any) {
			d["version"] = 1
			task(d, "build")["outputs"].([]any)[0].(map[string]any)["keyBy"] = OutputKeyByKey
		}, "version 1"},
	} {
		_, err := Decode(edit(tc.change))
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: want an error holding %q, got %v", tc.name, tc.want, err)
		}
	}
	// Version 1 files without keyBy still decode.
	v1 := edit(func(d map[string]any) { d["version"] = 1 })
	if got, err := Decode(v1); err != nil {
		t.Errorf("version 1 task file without keyBy failed: %v", err)
	} else if got.Version != 1 {
		t.Errorf("version 1 decode got version %d", got.Version)
	}
	// Version 1 refusal names the task, output, and version 1.
	v1KeyBy := edit(func(d map[string]any) {
		d["version"] = 1
		task(d, "build")["outputs"].([]any)[0].(map[string]any)["keyBy"] = OutputKeyByContent
	})
	if _, err := Decode(v1KeyBy); err == nil {
		t.Error("expected version 1 with keyBy to fail")
	} else {
		for _, want := range []string{"version 1", "build", "bin"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("version 1 keyBy error %q does not contain %q", err.Error(), want)
			}
		}
	}
	// Version 2 accepts keyBy on outputs.
	v2KeyBy := edit(func(d map[string]any) {
		task(d, "build")["outputs"].([]any)[0].(map[string]any)["keyBy"] = OutputKeyByContent
	})
	if got, err := Decode(v2KeyBy); err != nil {
		t.Errorf("version 2 task file with keyBy failed: %v", err)
	} else if got.Tasks["build"].Outputs[0].KeyBy != OutputKeyByContent {
		t.Errorf("got keyBy %q, want %q", got.Tasks["build"].Outputs[0].KeyBy, OutputKeyByContent)
	}
	open := edit(func(d map[string]any) {
		d["sections"].(map[string]any)["another-forge"] = map[string]any{"anything": []any{1, "two"}}
		task(d, "build")["sections"] = map[string]any{"another-forge": map[string]any{"deep": map[string]any{"er": true}}}
		task(d, "build")["inputs"] = append(task(d, "build")["inputs"].([]any), map[string]any{"kind": "go-module", "spec": map[string]any{"dir": "go", "tags": []any{"x"}}})
	})
	if _, err := Decode(open); err != nil {
		t.Errorf("an input's spec, a section and a task's part of a section are open: %v", err)
	}
}

// TestTheWorkHashCoversTheWorkFields: after and the sections are outside
// it, and the image and the platform in effect are inside it.
func TestTheWorkHashCoversTheWorkFields(t *testing.T) {
	hash := func(change func(*File)) string {
		file := testFile()
		change(file)
		h, err := file.WorkHash("test")
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
	set := func(change func(*Task)) func(*File) {
		return func(f *File) {
			task := f.Tasks["test"]
			change(&task)
			f.Tasks["test"] = task
		}
	}
	base := hash(func(*File) {})
	for name, change := range map[string]func(*File){
		"after":           set(func(t *Task) { t.After = nil }),
		"a task section":  set(func(t *Task) { t.Sections = nil }),
		"a file section":  func(f *File) { f.Sections = nil },
		"another task":    func(f *File) { f.Tasks["lint"] = Task{Run: []string{"lint"}} },
		"its own default": set(func(t *Task) { t.Image = testImage }),
	} {
		if hash(change) != base {
			t.Errorf("%s changed the work hash", name)
		}
	}
	for name, change := range map[string]func(*File){
		"run":                 set(func(t *Task) { t.Run = []string{"make", "check"} }),
		"uses":                set(func(t *Task) { t.Uses = nil }),
		"env":                 set(func(t *Task) { t.Env["A"] = "2" }),
		"services":            set(func(t *Task) { t.Services = nil }),
		"hermetic":            set(func(t *Task) { t.Hermetic = false }),
		"outputs":             set(func(t *Task) { t.Outputs = []Output{{Name: "report", Kind: OutputValue}} }),
		"inputs":              set(func(t *Task) { t.Inputs = []Input{{Kind: InputPath, Spec: json.RawMessage(`{"paths":["go"]}`)}} }),
		"the file's image":    func(f *File) { f.Image = strings.Replace(testImage, "6a", "7b", 1) },
		"the file's platform": func(f *File) { f.Platform = "linux/arm64" },
		"its own platform":    set(func(t *Task) { t.Platform = "linux/arm64" }),
	} {
		if hash(change) == base {
			t.Errorf("%s did not change the work hash", name)
		}
	}
	// Toggling an output's keyBy to "content" changes the task's work hash.
	buildBase, err := testFile().WorkHash("build")
	if err != nil {
		t.Fatal(err)
	}
	buildContent := testFile()
	buildTask := buildContent.Tasks["build"]
	buildTask.Outputs = []Output{{Name: "bin", Kind: OutputPaths, Paths: []string{"bin"}, KeyBy: OutputKeyByContent}}
	buildContent.Tasks["build"] = buildTask
	buildContentHash, err := buildContent.WorkHash("build")
	if err != nil {
		t.Fatal(err)
	}
	if buildContentHash == buildBase {
		t.Error("setting output keyBy to content did not change the work hash")
	}
	// A spec's key order is not its content.
	a := hash(set(func(t *Task) { t.Inputs = []Input{{Kind: "x", Spec: json.RawMessage(`{"a":1,"b":2}`)}} }))
	b := hash(set(func(t *Task) { t.Inputs = []Input{{Kind: "x", Spec: json.RawMessage(`{ "b": 2, "a": 1 }`)}} }))
	if a != b {
		t.Error("the order of a spec's keys changed the work hash")
	}
	if _, err := testFile().WorkHash("deploy"); err == nil {
		t.Error("a work hash of no task")
	}
}

func TestCanonical(t *testing.T) {
	got, err := Canonical(map[string]any{"b": []any{1, "<&>"}, "a": json.RawMessage(`{"z": 1.50, "y": null}`)})
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"a":{"y":null,"z":1.50},"b":[1,"<&>"]}`; string(got) != want {
		t.Errorf("got %s, want %s", got, want)
	}
}

// TestTheSchemasHoldTheTypes: each JSON Schema names exactly the fields
// its Go type has, so the published schema and the type a Go reader
// decodes into cannot drift apart.
func TestTheSchemasHoldTheTypes(t *testing.T) {
	// Concrete plans narrow PlanTask.Uses to {task, output}; verify those
	// fields remain a subset of Use.
	type planUse struct {
		Task   string `json:"task"`
		Output string `json:"output"`
	}
	useFields := map[string]bool{}
	useType := reflect.TypeOf(Use{})
	for i := 0; i < useType.NumField(); i++ {
		name, _, _ := strings.Cut(useType.Field(i).Tag.Get("json"), ",")
		useFields[name] = true
	}
	planUseType := reflect.TypeOf(planUse{})
	for i := 0; i < planUseType.NumField(); i++ {
		name, _, _ := strings.Cut(planUseType.Field(i).Tag.Get("json"), ",")
		if !useFields[name] {
			t.Fatalf("planUse field %q is not a field of Use", name)
		}
	}

	for _, tc := range []struct {
		schema []byte
		path   []string
		typ    reflect.Type
	}{
		{fileSchema, nil, reflect.TypeOf(File{})},
		{fileSchema, []string{"$defs", "platformProfile"}, reflect.TypeOf(PlatformProfile{})},
		{fileSchema, []string{"$defs", "task"}, reflect.TypeOf(Task{})},
		{fileSchema, []string{"$defs", "family"}, reflect.TypeOf(Family{})},
		{fileSchema, []string{"$defs", "familyUnitOverride"}, reflect.TypeOf(FamilyUnitOverride{})},
		{fileSchema, []string{"$defs", "familyOver"}, reflect.TypeOf(FamilyOver{})},
		{fileSchema, []string{"$defs", "familyAfter"}, reflect.TypeOf(FamilyAfter{})},
		{fileSchema, []string{"$defs", "input"}, reflect.TypeOf(Input{})},
		{fileSchema, []string{"$defs", "use"}, reflect.TypeOf(Use{})},
		{fileSchema, []string{"$defs", "output"}, reflect.TypeOf(Output{})},
		{fileSchema, []string{"$defs", "service"}, reflect.TypeOf(Service{})},
		{planSchema, nil, reflect.TypeOf(Plan{})},
		{planSchema, []string{"$defs", "await"}, reflect.TypeOf(Await{})},
		{planSchema, []string{"$defs", "output"}, reflect.TypeOf(Output{})},
		{planSchema, []string{"$defs", "task"}, reflect.TypeOf(PlanTask{})},
		{planSchema, []string{"$defs", "task", "properties", "inputs", "items"}, reflect.TypeOf(PlanInput{})},
		{planSchema, []string{"$defs", "task", "properties", "uses", "items"}, planUseType},
	} {
		var node map[string]any
		if err := json.Unmarshal(tc.schema, &node); err != nil {
			t.Fatal(err)
		}
		for _, key := range tc.path {
			node = node[key].(map[string]any)
		}
		if node["additionalProperties"] != false {
			t.Errorf("%s at %v admits fields it does not name", tc.typ, tc.path)
		}
		var inSchema, inType, required, mustHave []string
		for name := range node["properties"].(map[string]any) {
			inSchema = append(inSchema, name)
		}
		if req, ok := node["required"].([]any); ok {
			for _, name := range req {
				required = append(required, name.(string))
			}
		}
		for i := 0; i < tc.typ.NumField(); i++ {
			name, options, _ := strings.Cut(tc.typ.Field(i).Tag.Get("json"), ",")
			inType = append(inType, name)
			if options != "omitempty" {
				mustHave = append(mustHave, name)
			}
		}
		for _, list := range [][]string{inSchema, inType, required, mustHave} {
			sort.Strings(list)
		}
		if !reflect.DeepEqual(inSchema, inType) {
			t.Errorf("%s at %v: the schema names %v and the type has %v", tc.typ, tc.path, inSchema, inType)
		}
		if !reflect.DeepEqual(required, mustHave) {
			t.Errorf("%s at %v: the schema requires %v and the type always writes %v", tc.typ, tc.path, required, mustHave)
		}
	}
}

func TestOutputKeyBy(t *testing.T) {
	if got := (Output{Name: "bin", Kind: OutputPaths}).OutputKeyBy(); got != OutputKeyByKey {
		t.Errorf("empty keyBy: got %q, want %q", got, OutputKeyByKey)
	}
	if got := (Output{Name: "bin", Kind: OutputPaths, KeyBy: OutputKeyByKey}).OutputKeyBy(); got != OutputKeyByKey {
		t.Errorf("explicit key: got %q, want %q", got, OutputKeyByKey)
	}
	if got := (Output{Name: "bin", Kind: OutputPaths, KeyBy: OutputKeyByContent}).OutputKeyBy(); got != OutputKeyByContent {
		t.Errorf("content: got %q, want %q", got, OutputKeyByContent)
	}
}

func TestAPlanIsReadAsAFileIs(t *testing.T) {
	key := strings.Repeat("ab", 32)
	preKey := strings.Repeat("cd", 32)
	plan := &Plan{
		Version: PlanVersion, KeyVersion: "3:sha1", Commit: strings.Repeat("1", 40), Order: []string{"build", "test", "smoke"},
		Tasks: map[string]PlanTask{
			"build": {WorkHash: key, Key: &key, Inputs: []PlanInput{{Kind: InputPath, Digest: key, Files: 3}}},
			"test": {
				WorkHash: key,
				PreKey:   &preKey,
				Awaits:   []Await{{Task: "build", Output: "bin", By: AwaitByContent}},
				Uses:     []Use{{Task: "build", Output: "bin"}},
			},
			"smoke": {WorkHash: key, After: []string{"build"}},
		},
	}
	data, err := plan.Encode()
	if err != nil {
		t.Fatal(err)
	}
	// Check the three mutually exclusive shapes in the encoded JSON.
	var rawDoc map[string]any
	if err := json.Unmarshal(data, &rawDoc); err != nil {
		t.Fatal(err)
	}
	rawTasks := rawDoc["tasks"].(map[string]any)
	buildRaw := rawTasks["build"].(map[string]any)
	if buildRaw["key"] != key {
		t.Errorf("ready task key = %v, want %q", buildRaw["key"], key)
	}
	if _, has := buildRaw["preKey"]; has {
		t.Errorf("ready task should omit preKey")
	}
	if _, has := buildRaw["awaits"]; has {
		t.Errorf("ready task should omit awaits")
	}
	testRaw := rawTasks["test"].(map[string]any)
	if _, has := testRaw["key"]; has {
		t.Errorf("pending task should omit key, got %v", testRaw["key"])
	}
	if testRaw["preKey"] != preKey {
		t.Errorf("pending task preKey = %v, want %q", testRaw["preKey"], preKey)
	}
	if len(testRaw["awaits"].([]any)) != 1 {
		t.Errorf("pending task awaits = %v", testRaw["awaits"])
	}
	smokeRaw := rawTasks["smoke"].(map[string]any)
	if v, has := smokeRaw["key"]; !has || v != nil {
		t.Errorf("non-hermetic task should emit key: null, got has=%v val=%v", has, v)
	}
	if _, has := smokeRaw["preKey"]; has {
		t.Errorf("non-hermetic task should omit preKey")
	}
	if _, has := smokeRaw["awaits"]; has {
		t.Errorf("non-hermetic task should omit awaits")
	}
	if !strings.Contains(string(data), "\"key\": null") {
		t.Errorf("a task with no key says so:\n%s", data)
	}

	got, err := DecodePlan(data)
	if err != nil {
		t.Fatal(err)
	}
	if got.Tasks["smoke"].Key != nil || got.Tasks["smoke"].PreKey != nil || len(got.Tasks["smoke"].Awaits) != 0 {
		t.Errorf("smoke: %+v", got.Tasks["smoke"])
	}
	if got.Tasks["build"].Key == nil || *got.Tasks["build"].Key != key || got.Tasks["build"].PreKey != nil {
		t.Errorf("build: %+v", got.Tasks["build"])
	}
	if got.Tasks["test"].Key != nil || got.Tasks["test"].PreKey == nil || *got.Tasks["test"].PreKey != preKey || len(got.Tasks["test"].Awaits) != 1 {
		t.Errorf("test: %+v", got.Tasks["test"])
	}
	if got.Tasks["test"].Awaits[0] != (Await{Task: "build", Output: "bin", By: AwaitByContent}) {
		t.Errorf("test await: %+v", got.Tasks["test"].Awaits[0])
	}

	// Version 3 is refused.
	newer := strings.Replace(string(data), "\"version\": 2", "\"version\": 3", 1)
	if _, err := DecodePlan([]byte(newer)); err == nil || !strings.Contains(err.Error(), "plan has version 3, and this reader reads up to version 2") {
		t.Errorf("a newer plan: %v", err)
	}
	// Unknown field is refused.
	unknown := strings.Replace(string(data), "\"order\"", "\"reuse\": {}, \"order\"", 1)
	if _, err := DecodePlan([]byte(unknown)); err == nil || !strings.Contains(err.Error(), `unknown field "reuse"`) {
		t.Errorf("an unknown field of a plan: %v", err)
	}
	// Version 1 plan with preKey/awaits is refused with a clear error naming task and version 1.
	v1Pending := strings.Replace(string(data), "\"version\": 2", "\"version\": 1", 1)
	if _, err := DecodePlan([]byte(v1Pending)); err == nil {
		t.Error("expected version 1 plan with preKey/awaits to fail")
	} else {
		for _, want := range []string{"version 1", "test"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("v1 pending plan error %q does not contain %q", err.Error(), want)
			}
		}
	}
	// Version 1 plan without preKey/awaits still decodes.
	v1Plan := &Plan{
		Version: 1, KeyVersion: "2:sha1", Commit: strings.Repeat("1", 40), Order: []string{"build", "smoke"},
		Tasks: map[string]PlanTask{
			"build": {WorkHash: key, Key: &key},
			"smoke": {WorkHash: key, After: []string{"build"}},
		},
	}
	v1Data, err := v1Plan.Encode()
	if err != nil {
		t.Fatal(err)
	}
	if gotV1, err := DecodePlan(v1Data); err != nil {
		t.Errorf("version 1 plan without preKey/awaits failed: %v", err)
	} else if gotV1.Version != 1 {
		t.Errorf("v1 decoded version = %d, want 1", gotV1.Version)
	}
}

func TestPlanTaskInvalidShapes(t *testing.T) {
	key := strings.Repeat("ab", 32)
	preKey := strings.Repeat("cd", 32)
	await := []Await{{Task: "build", Output: "bin", By: AwaitByContent}}

	// Invalid PlanTask values must fail MarshalJSON / Plan.Encode.
	for _, tc := range []struct {
		name string
		task PlanTask
	}{
		{"both key and preKey", PlanTask{WorkHash: key, Key: &key, PreKey: &preKey, Awaits: await}},
		{"both key and preKey without awaits", PlanTask{WorkHash: key, Key: &key, PreKey: &preKey}},
		{"pending without awaits", PlanTask{WorkHash: key, PreKey: &preKey}},
		{"pending with empty awaits", PlanTask{WorkHash: key, PreKey: &preKey, Awaits: []Await{}}},
		{"ready with awaits", PlanTask{WorkHash: key, Key: &key, Awaits: await}},
		{"non-hermetic with awaits", PlanTask{WorkHash: key, Awaits: await}},
	} {
		if _, err := json.Marshal(tc.task); err == nil {
			t.Errorf("%s: MarshalJSON unexpectedly succeeded", tc.name)
		}
		p := &Plan{
			Version: PlanVersion, KeyVersion: "3:sha1", Commit: strings.Repeat("1", 40),
			Order: []string{"t"}, Tasks: map[string]PlanTask{"t": tc.task},
		}
		if _, err := p.Encode(); err == nil {
			t.Errorf("%s: Plan.Encode unexpectedly succeeded", tc.name)
		}
	}

	// Invalid JSON task shapes must fail DecodePlan via schema validation.
	baseDoc := func(task map[string]any) []byte {
		doc := map[string]any{
			"version":    PlanVersion,
			"keyVersion": "3:sha1",
			"commit":     strings.Repeat("1", 40),
			"order":      []string{"t"},
			"tasks":      map[string]any{"t": task},
		}
		data, err := json.Marshal(doc)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	rawAwait := []map[string]any{{"task": "build", "output": "bin", "by": "content"}}
	for _, tc := range []struct {
		name string
		task map[string]any
	}{
		{"neither key nor preKey", map[string]any{"workHash": key}},
		{"both key and preKey with awaits", map[string]any{"workHash": key, "key": key, "preKey": preKey, "awaits": rawAwait}},
		{"key null and preKey with awaits", map[string]any{"workHash": key, "key": nil, "preKey": preKey, "awaits": rawAwait}},
		{"preKey without awaits", map[string]any{"workHash": key, "preKey": preKey}},
		{"preKey with empty awaits", map[string]any{"workHash": key, "preKey": preKey, "awaits": []any{}}},
		{"ready key with awaits", map[string]any{"workHash": key, "key": key, "awaits": rawAwait}},
		{"null key with awaits", map[string]any{"workHash": key, "key": nil, "awaits": rawAwait}},
		{"awaits alone", map[string]any{"workHash": key, "awaits": rawAwait}},
		{"invalid await by", map[string]any{"workHash": key, "preKey": preKey, "awaits": []map[string]any{{"task": "build", "output": "bin", "by": "digest"}}}},
		{"unknown await field", map[string]any{"workHash": key, "preKey": preKey, "awaits": []map[string]any{{"task": "build", "output": "bin", "by": "content", "extra": 1}}}},
	} {
		if _, err := DecodePlan(baseDoc(tc.task)); err == nil {
			t.Errorf("%s: DecodePlan unexpectedly succeeded", tc.name)
		}
	}
}

func TestTheSchemasAreTheirOwnCopies(t *testing.T) {
	a, b := FileSchema(), FileSchema()
	a[0] = 'x'
	if b[0] == 'x' || PlanSchema()[0] != '{' {
		t.Error("a caller's edit reached the package's schema")
	}
}

func TestTaskFamiliesFileEncodeDecodeAndHelpers(t *testing.T) {
	altImage := strings.Replace(testImage, "6a", "7b", 1)
	file := &File{
		Version:  FileVersion,
		Image:    testImage,
		Platform: "linux/amd64",
		Tasks: map[string]Task{
			"setup": {
				Run:      []string{"make", "setup"},
				Outputs:  []Output{{Name: "tools", Kind: OutputPaths, Paths: []string{"tools"}}},
				Hermetic: true,
			},
			"release": {
				Run: []string{"make", "release"},
				Uses: []Use{
					{Task: "setup", Output: "tools"},
					{Task: "setup", Output: "tools", By: EdgeByCovering},
					{Family: "go-build", Output: "bin"},
					{Family: "go-build", Output: "bin", By: EdgeByCovering},
				},
				Hermetic: true,
			},
		},
		Families: map[string]Family{
			"go-test": {
				Over: FamilyOver{
					Kind:       "go-module",
					Spec:       json.RawMessage(`{"z":1,"a":2}`),
					Include:    []string{"services/**"},
					Exclude:    []string{"services/legacy/**"},
					Holds:      []string{"go.mod"},
					Name:       FamilyNameManifest,
					AllowEmpty: true,
				},
				Run: []string{"go", "test", "./..."},
				Inputs: []Input{
					{Kind: InputPath, Spec: json.RawMessage(`{"paths":["{unitDir}/**"]}`)},
				},
				Uses: []Use{
					{Task: "setup", Output: "tools"},
					{Task: "setup", Output: "tools", By: EdgeByCovering},
					{Family: "go-build", Output: "bin"},
					{Family: "go-build", Output: "bin", By: EdgeByUnit},
					{Family: "go-build", Output: "bin", By: EdgeByUnit, Optional: true},
					{Family: "go-build", Output: "bin", By: EdgeByCovering},
				},
				After: []FamilyAfter{
					{Task: "setup"},
					{Family: "go-build"},
					{Family: "go-build", By: EdgeByUnit},
					{Family: "go-build", By: EdgeByUnit, Optional: true},
				},
				Outputs: []Output{
					{Name: "report", Kind: OutputValue, KeyBy: OutputKeyByContent},
				},
				Services: []Service{{Name: "postgres", Image: "postgres@" + testImage}},
				Env:      map[string]string{"Z": "1", "A": "2"},
				Image:    altImage,
				Platform: "linux/arm64",
				Hermetic: true,
				Sections: map[string]json.RawMessage{"forge": json.RawMessage(`{"b":1,"a":2}`)},
				UnitSections: map[string]map[string]json.RawMessage{
					"api": {"forge": json.RawMessage(`{"tier":"merge","z":true,"a":false}`)},
				},
			},
			"go-build": {
				Over: FamilyOver{
					Kind: "go-module",
					Name: FamilyNameDir,
				},
				Run:      []string{"go", "build", "./..."},
				Outputs:  []Output{{Name: "bin", Kind: OutputPaths, Paths: []string{"{unitDir}/bin"}}},
				Hermetic: true,
			},
		},
	}

	if got, want := file.FamilyNames(), []string{"go-build", "go-test"}; !reflect.DeepEqual(got, want) {
		t.Errorf("FamilyNames() = %v, want %v", got, want)
	}
	if got := file.ImageOfFamily("go-test"); got != altImage {
		t.Errorf("ImageOfFamily(go-test) = %q, want %q", got, altImage)
	}
	if got := file.ImageOfFamily("go-build"); got != testImage {
		t.Errorf("ImageOfFamily(go-build) = %q, want fallback %q", got, testImage)
	}
	if got := file.PlatformOfFamily("go-test"); got != "linux/arm64" {
		t.Errorf("PlatformOfFamily(go-test) = %q, want linux/arm64", got)
	}
	if got := file.PlatformOfFamily("go-build"); got != "linux/amd64" {
		t.Errorf("PlatformOfFamily(go-build) = %q, want fallback linux/amd64", got)
	}

	data, err := file.Encode()
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	decoded, err := Decode(data)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	again, err := decoded.Encode()
	if err != nil {
		t.Fatalf("re-Encode: %v", err)
	}
	if string(again) != string(data) {
		t.Errorf("round-trip encode mismatch:\n%s\nvs\n%s", data, again)
	}
	if !strings.Contains(string(data), "\"a\": false,\n            \"tier\": \"merge\",\n            \"z\": true") {
		t.Errorf("expected sorted unitSections payload keys:\n%s", data)
	}
}

func TestTaskFamiliesFileValidationAndV1Refusals(t *testing.T) {
	baseFamily := func() map[string]any {
		return map[string]any{
			"over":     map[string]any{"kind": "go-module"},
			"run":      []any{"go", "test", "./..."},
			"hermetic": true,
		}
	}
	makeDoc := func(edit func(map[string]any)) []byte {
		doc := map[string]any{
			"version": FileVersion,
			"tasks": map[string]any{
				"build": map[string]any{
					"run":      []any{"make", "build"},
					"hermetic": true,
				},
			},
			"families": map[string]any{
				"go-test": baseFamily(),
			},
		}
		edit(doc)
		data, err := json.Marshal(doc)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	fam := func(doc map[string]any) map[string]any {
		return doc["families"].(map[string]any)["go-test"].(map[string]any)
	}
	task := func(doc map[string]any) map[string]any {
		return doc["tasks"].(map[string]any)["build"].(map[string]any)
	}

	for _, tc := range []struct {
		name string
		edit func(map[string]any)
		want string
	}{
		// Use edge validation
		{"use neither task nor family", func(d map[string]any) {
			fam(d)["uses"] = []any{map[string]any{"output": "bin"}}
		}, "use"},
		{"use both task and family", func(d map[string]any) {
			fam(d)["uses"] = []any{map[string]any{"task": "build", "family": "go-build", "output": "bin"}}
		}, "use"},
		{"task use with by unit", func(d map[string]any) {
			task(d)["uses"] = []any{map[string]any{"task": "build", "output": "bin", "by": "unit"}}
		}, "use"},
		{"task use with optional", func(d map[string]any) {
			task(d)["uses"] = []any{map[string]any{"task": "build", "output": "bin", "optional": true}}
		}, "use"},
		{"family use optional without by", func(d map[string]any) {
			fam(d)["uses"] = []any{map[string]any{"family": "go-build", "output": "bin", "optional": true}}
		}, "use"},
		{"family use optional with covering", func(d map[string]any) {
			fam(d)["uses"] = []any{map[string]any{"family": "go-build", "output": "bin", "by": "covering", "optional": true}}
		}, "use"},
		{"family use invalid by", func(d map[string]any) {
			fam(d)["uses"] = []any{map[string]any{"family": "go-build", "output": "bin", "by": "all"}}
		}, "by"},
		{"use unknown field", func(d map[string]any) {
			fam(d)["uses"] = []any{map[string]any{"family": "go-build", "output": "bin", "extra": true}}
		}, `unknown field "extra"`},

		// FamilyAfter edge validation
		{"familyAfter empty", func(d map[string]any) {
			fam(d)["after"] = []any{map[string]any{}}
		}, "after"},
		{"familyAfter both task and family", func(d map[string]any) {
			fam(d)["after"] = []any{map[string]any{"task": "build", "family": "go-build"}}
		}, "after"},
		{"familyAfter task with by", func(d map[string]any) {
			fam(d)["after"] = []any{map[string]any{"task": "build", "by": "unit"}}
		}, "after"},
		{"familyAfter task with optional", func(d map[string]any) {
			fam(d)["after"] = []any{map[string]any{"task": "build", "optional": true}}
		}, "after"},
		{"familyAfter family with covering", func(d map[string]any) {
			fam(d)["after"] = []any{map[string]any{"family": "go-build", "by": "covering"}}
		}, "by"},
		{"familyAfter optional without by", func(d map[string]any) {
			fam(d)["after"] = []any{map[string]any{"family": "go-build", "optional": true}}
		}, "after"},
		{"familyAfter unknown field", func(d map[string]any) {
			fam(d)["after"] = []any{map[string]any{"task": "build", "extra": 1}}
		}, `unknown field "extra"`},

		// FamilyOver validation
		{"familyOver missing kind", func(d map[string]any) {
			fam(d)["over"] = map[string]any{}
		}, "kind"},
		{"familyOver invalid name", func(d map[string]any) {
			fam(d)["over"].(map[string]any)["name"] = "path"
		}, "name"},
		{"familyOver empty include entry", func(d map[string]any) {
			fam(d)["over"].(map[string]any)["include"] = []any{""}
		}, "include"},
		{"familyOver empty exclude entry", func(d map[string]any) {
			fam(d)["over"].(map[string]any)["exclude"] = []any{""}
		}, "exclude"},
		{"familyOver empty holds entry", func(d map[string]any) {
			fam(d)["over"].(map[string]any)["holds"] = []any{""}
		}, "holds"},
		{"familyOver unknown field", func(d map[string]any) {
			fam(d)["over"].(map[string]any)["extra"] = true
		}, `unknown field "extra"`},

		// Family object validation
		{"family missing over", func(d map[string]any) {
			delete(fam(d), "over")
		}, "over"},
		{"family empty run", func(d map[string]any) {
			fam(d)["run"] = []any{}
		}, "run"},
		{"family missing hermetic", func(d map[string]any) {
			delete(fam(d), "hermetic")
		}, "hermetic"},
		{"family invalid name", func(d map[string]any) {
			d["families"].(map[string]any)["Bad Name"] = baseFamily()
		}, "Bad Name"},
		{"family invalid unitSections unit name", func(d map[string]any) {
			fam(d)["unitSections"] = map[string]any{"Bad Unit": map[string]any{"forge": map[string]any{}}}
		}, "Bad Unit"},
		{"family invalid unitSections section name", func(d map[string]any) {
			fam(d)["unitSections"] = map[string]any{"api": map[string]any{"Bad Section": map[string]any{}}}
		}, "Bad Section"},
		{"family unknown field", func(d map[string]any) {
			fam(d)["extra"] = 1
		}, `unknown field "extra"`},

		// Version 1 refusals
		{"v1 with families", func(d map[string]any) {
			d["version"] = 1
		}, "version 1"},
		{"v1 with empty families object", func(d map[string]any) {
			d["version"] = 1
			d["families"] = map[string]any{}
		}, "version 1"},
		{"v1 task with family use", func(d map[string]any) {
			d["version"] = 1
			delete(d, "families")
			task(d)["uses"] = []any{map[string]any{"family": "go-build", "output": "bin"}}
		}, "version 1"},
		{"v1 task with use by", func(d map[string]any) {
			d["version"] = 1
			delete(d, "families")
			task(d)["uses"] = []any{map[string]any{"task": "build", "output": "bin", "by": "unit"}}
		}, "version 1"},
		{"v1 task with use optional", func(d map[string]any) {
			d["version"] = 1
			delete(d, "families")
			task(d)["uses"] = []any{map[string]any{"task": "build", "output": "bin", "optional": true}}
		}, "version 1"},
	} {
		_, err := Decode(makeDoc(tc.edit))
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: want error containing %q, got %v", tc.name, tc.want, err)
		}
	}
}

func TestPlanExpandedFamilyMembers(t *testing.T) {
	key := strings.Repeat("ab", 32)
	preKey := strings.Repeat("cd", 32)

	plan := &Plan{
		Version:    PlanVersion,
		KeyVersion: "3:sha1",
		Commit:     strings.Repeat("1", 40),
		Order:      []string{"regular", "go-build-api", "go-test-api", "go-smoke-api"},
		Tasks: map[string]PlanTask{
			"regular": {
				WorkHash: key,
				Key:      &key,
			},
			"go-build-api": {
				WorkHash: key,
				Key:      &key,
				Family:   "go-build",
				Unit:     "api",
				UnitDir:  "services/api",
				UnitFile: "services/api/go.mod",
				Run:      []string{"go", "build", "./..."},
				Env:      map[string]string{"Z": "1", "CGO_ENABLED": "0"},
				Outputs: []Output{
					{Name: "bin", Kind: OutputPaths, Paths: []string{"services/api/bin"}, KeyBy: OutputKeyByContent},
				},
			},
			"go-test-api": {
				WorkHash: key,
				PreKey:   &preKey,
				Awaits:   []Await{{Task: "go-build-api", Output: "bin", By: AwaitByContent}},
				Uses:     []Use{{Task: "go-build-api", Output: "bin"}},
				Family:   "go-test",
				Unit:     "api",
				UnitDir:  "services/api",
				Run:      []string{"go", "test", "./..."},
			},
			"go-smoke-api": {
				WorkHash: key,
				After:    []string{"go-test-api"},
				Family:   "go-smoke",
				Unit:     "api",
				UnitDir:  ".",
				Run:      []string{"./smoke.sh"},
			},
		},
	}

	data, err := plan.Encode()
	if err != nil {
		t.Fatalf("Plan.Encode: %v", err)
	}

	var rawDoc map[string]any
	if err := json.Unmarshal(data, &rawDoc); err != nil {
		t.Fatal(err)
	}
	rawTasks := rawDoc["tasks"].(map[string]any)

	// Regular task must omit all expanded-member fields.
	regularRaw := rawTasks["regular"].(map[string]any)
	for _, field := range []string{"family", "unit", "unitDir", "unitFile", "run", "env", "outputs"} {
		if _, has := regularRaw[field]; has {
			t.Errorf("regular task unexpectedly emitted %q", field)
		}
	}

	// Non-hermetic expanded family task emits key: null plus family fields.
	smokeRaw := rawTasks["go-smoke-api"].(map[string]any)
	if v, has := smokeRaw["key"]; !has || v != nil {
		t.Errorf("non-hermetic family task should emit key: null, got has=%v val=%v", has, v)
	}
	if smokeRaw["family"] != "go-smoke" || smokeRaw["unit"] != "api" || smokeRaw["unitDir"] != "." {
		t.Errorf("unexpected smoke family metadata: %v", smokeRaw)
	}

	// Pending expanded family task omits key and includes preKey, awaits, family fields.
	testRaw := rawTasks["go-test-api"].(map[string]any)
	if _, has := testRaw["key"]; has {
		t.Errorf("pending family task should omit key")
	}
	if testRaw["preKey"] != preKey || testRaw["family"] != "go-test" {
		t.Errorf("unexpected pending family task: %v", testRaw)
	}

	// Round-trip DecodePlan preserves everything.
	decoded, err := DecodePlan(data)
	if err != nil {
		t.Fatalf("DecodePlan: %v", err)
	}
	again, err := decoded.Encode()
	if err != nil {
		t.Fatalf("re-Encode: %v", err)
	}
	if string(again) != string(data) {
		t.Errorf("plan round-trip mismatch:\n%s\nvs\n%s", data, again)
	}
	gotBuild := decoded.Tasks["go-build-api"]
	if gotBuild.Family != "go-build" || gotBuild.Unit != "api" || gotBuild.UnitDir != "services/api" ||
		gotBuild.UnitFile != "services/api/go.mod" || len(gotBuild.Run) != 3 ||
		gotBuild.Env["CGO_ENABLED"] != "0" || len(gotBuild.Outputs) != 1 || gotBuild.Outputs[0].KeyBy != OutputKeyByContent {
		t.Errorf("decoded go-build-api mismatch: %+v", gotBuild)
	}

	// MarshalJSON refuses family without unit and unit without family.
	for _, tc := range []struct {
		name string
		task PlanTask
	}{
		{"family without unit", PlanTask{WorkHash: key, Key: &key, Family: "go-test", UnitDir: "a", Run: []string{"go"}}},
		{"unit without family", PlanTask{WorkHash: key, Key: &key, Unit: "api", UnitDir: "a", Run: []string{"go"}}},
	} {
		if _, err := json.Marshal(tc.task); err == nil {
			t.Errorf("%s: MarshalJSON unexpectedly succeeded", tc.name)
		}
	}

	// Schema validation and v1 refusals in DecodePlan.
	baseDoc := func(version int, task map[string]any) []byte {
		doc := map[string]any{
			"version":    version,
			"keyVersion": "3:sha1",
			"commit":     strings.Repeat("1", 40),
			"order":      []string{"t"},
			"tasks":      map[string]any{"t": task},
		}
		b, err := json.Marshal(doc)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}

	for _, tc := range []struct {
		name    string
		version int
		task    map[string]any
		want    string
	}{
		{"family missing unit", 2, map[string]any{"workHash": key, "key": key, "family": "f", "unitDir": "a", "run": []any{"go"}}, "unit"},
		{"family missing unitDir", 2, map[string]any{"workHash": key, "key": key, "family": "f", "unit": "u", "run": []any{"go"}}, "unitDir"},
		{"family missing run", 2, map[string]any{"workHash": key, "key": key, "family": "f", "unit": "u", "unitDir": "a"}, "run"},
		{"unit without family", 2, map[string]any{"workHash": key, "key": key, "unit": "u"}, "family"},
		{"unitDir without family", 2, map[string]any{"workHash": key, "key": key, "unitDir": "a"}, "family"},
		{"unitFile without family", 2, map[string]any{"workHash": key, "key": key, "unitFile": "a/go.mod"}, "family"},
		{"empty unitDir", 2, map[string]any{"workHash": key, "key": key, "family": "f", "unit": "u", "unitDir": "", "run": []any{"go"}}, "unitDir"},
		{"empty unitFile", 2, map[string]any{"workHash": key, "key": key, "family": "f", "unit": "u", "unitDir": "a", "unitFile": "", "run": []any{"go"}}, "unitFile"},
		{"empty run", 2, map[string]any{"workHash": key, "key": key, "family": "f", "unit": "u", "unitDir": "a", "run": []any{}}, "run"},
		{"invalid env key", 2, map[string]any{"workHash": key, "key": key, "family": "f", "unit": "u", "unitDir": "a", "run": []any{"go"}, "env": map[string]any{"1BAD": "x"}}, "1BAD"},
		{"invalid output keyBy", 2, map[string]any{"workHash": key, "key": key, "family": "f", "unit": "u", "unitDir": "a", "run": []any{"go"}, "outputs": []any{map[string]any{"name": "bin", "kind": "value", "keyBy": "digest"}}}, "keyBy"},
		{"concrete plan refuses family use", 2, map[string]any{"workHash": key, "key": key, "uses": []any{map[string]any{"family": "f", "output": "bin"}}}, "uses"},
		{"concrete plan refuses use by", 2, map[string]any{"workHash": key, "key": key, "uses": []any{map[string]any{"task": "b", "output": "bin", "by": "unit"}}}, "uses"},
		{"concrete plan refuses use optional", 2, map[string]any{"workHash": key, "key": key, "uses": []any{map[string]any{"task": "b", "output": "bin", "optional": true}}}, "uses"},

		// Version 1 plan refusals for every expanded-member field.
		{"v1 plan with family member", 1, map[string]any{"workHash": key, "key": key, "family": "f", "unit": "u", "unitDir": "a", "run": []any{"go"}}, "version 1"},
		{"v1 plan with unit", 1, map[string]any{"workHash": key, "key": key, "unit": "u"}, "version 1"},
		{"v1 plan with unitDir", 1, map[string]any{"workHash": key, "key": key, "unitDir": "a"}, "version 1"},
		{"v1 plan with unitFile", 1, map[string]any{"workHash": key, "key": key, "unitFile": "a/go.mod"}, "version 1"},
		{"v1 plan with run", 1, map[string]any{"workHash": key, "key": key, "run": []any{"go"}}, "version 1"},
		{"v1 plan with env", 1, map[string]any{"workHash": key, "key": key, "env": map[string]any{"A": "1"}}, "version 1"},
		{"v1 plan with outputs", 1, map[string]any{"workHash": key, "key": key, "outputs": []any{map[string]any{"name": "bin", "kind": "value"}}}, "version 1"},
	} {
		_, err := DecodePlan(baseDoc(tc.version, tc.task))
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: want error containing %q, got %v", tc.name, tc.want, err)
		}
		if tc.version == 1 && err != nil && !strings.Contains(err.Error(), `"t"`) {
			t.Errorf("%s: v1 error %q does not name task", tc.name, err.Error())
		}
	}
}

func TestToolchainDigestAndWorkHashCompatibility(t *testing.T) {
	imgA := "sha256:6a1f0c5d2b7e4f8093a1c6d5e4b3a29187f6e5d4c3b2a1908f7e6d5c4b3a2918"
	tcA := "sha256:1111111111111111111111111111111111111111111111111111111111111111"
	tcB := "sha256:2222222222222222222222222222222222222222222222222222222222222222"

	// A task with toolchain overrides the file's default image without inheriting it.
	f := &File{
		Version:  FileVersion,
		Image:    imgA,
		Platform: "linux/amd64",
		Tasks: map[string]Task{
			"linux-test":  {Run: []string{"go", "test"}, Hermetic: true},
			"darwin-test": {Run: []string{"go", "test"}, Platform: "darwin/arm64", Toolchain: tcA, Hermetic: true},
		},
	}
	encoded, err := f.Encode()
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	decoded, err := Decode(encoded)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if decoded.ImageOf("darwin-test") != "" || decoded.ToolchainOf("darwin-test") != tcA {
		t.Fatalf("darwin-test env = (image=%q, toolchain=%q)", decoded.ImageOf("darwin-test"), decoded.ToolchainOf("darwin-test"))
	}
	if decoded.ImageOf("linux-test") != imgA || decoded.ToolchainOf("linux-test") != "" {
		t.Fatalf("linux-test env = (image=%q, toolchain=%q)", decoded.ImageOf("linux-test"), decoded.ToolchainOf("linux-test"))
	}

	// Changing toolchain changes WorkHash.
	h1, err := decoded.WorkHash("darwin-test")
	if err != nil {
		t.Fatal(err)
	}
	decoded.Tasks["darwin-test"] = Task{Run: []string{"go", "test"}, Platform: "darwin/arm64", Toolchain: tcB, Hermetic: true}
	h2, err := decoded.WorkHash("darwin-test")
	if err != nil {
		t.Fatal(err)
	}
	if h1 == h2 {
		t.Fatalf("changing toolchain left WorkHash unchanged: %s", h1)
	}

	// Mutual exclusivity and v1 refusal in Decode.
	for _, bad := range []string{
		`{"version":2,"image":"` + imgA + `","toolchain":"` + tcA + `","tasks":{}}`,
		`{"version":2,"tasks":{"a":{"run":["true"],"hermetic":true,"image":"` + imgA + `","toolchain":"` + tcA + `"}}}`,
		`{"version":1,"toolchain":"` + tcA + `","tasks":{}}`,
	} {
		if _, err := Decode([]byte(bad)); err == nil {
			t.Errorf("Decode accepted invalid %s", bad)
		}
	}
}

func TestMultiPlatformProfilesAndPlanFields(t *testing.T) {
	imgLinux := "sha256:6a1f0c5d2b7e4f8093a1c6d5e4b3a29187f6e5d4c3b2a1908f7e6d5c4b3a2918"
	imgArm := "sha256:7b2f0c5d2b7e4f8093a1c6d5e4b3a29187f6e5d4c3b2a1908f7e6d5c4b3a2919"
	tcDarwin := "sha256:1111111111111111111111111111111111111111111111111111111111111111"

	if got := PlatformSlug("darwin/arm64"); got != "darwin-arm64" {
		t.Fatalf("PlatformSlug = %q", got)
	}
	osName, arch := SplitPlatform("linux/amd64")
	if osName != "linux" || arch != "amd64" {
		t.Fatalf("SplitPlatform = (%q, %q)", osName, arch)
	}

	f := &File{
		Version:  FileVersion,
		Image:    imgLinux,
		Platform: "linux/amd64",
		Platforms: map[string]PlatformProfile{
			"linux/arm64":  {Image: imgArm},
			"darwin/arm64": {Toolchain: tcDarwin, Sections: map[string]json.RawMessage{"github": json.RawMessage(`{"runsOn":"macos-15"}`)}},
		},
		Tasks: map[string]Task{
			"build": {
				Run:       []string{"build", "--target", "{platform}"},
				Platforms: []string{"darwin/arm64", "linux/amd64", "linux/arm64"},
				Outputs:   []Output{{Name: "bin", Kind: OutputPaths, Paths: []string{"dist/{platform.os}-{platform.arch}/app"}}},
				Hermetic:  true,
			},
			"package": {
				Run:      []string{"package"},
				Uses:     []Use{{Task: "build", Output: "bin", Platform: "darwin/arm64"}},
				Hermetic: true,
			},
			"single-darwin": {
				Run:      []string{"swift", "test"},
				Platform: "darwin/arm64",
				Hermetic: true,
			},
		},
	}
	encoded, err := f.Encode()
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	decoded, err := Decode(encoded)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if decoded.ImageOf("single-darwin") != "" || decoded.ToolchainOf("single-darwin") != tcDarwin {
		t.Fatalf("single-darwin env = (%q, %q), want (\"\", %q)", decoded.ImageOf("single-darwin"), decoded.ToolchainOf("single-darwin"), tcDarwin)
	}
	if img, tc := decoded.ResolveEnv("linux/arm64", "", ""); img != imgArm || tc != "" {
		t.Fatalf("ResolveEnv(linux/arm64) = (%q, %q)", img, tc)
	}
	if img, tc := decoded.ResolveEnv("linux/amd64", "", ""); img != imgLinux || tc != "" {
		t.Fatalf("ResolveEnv(linux/amd64) = (%q, %q)", img, tc)
	}
	if got := decoded.Tasks["package"].Uses[0].Platform; got != "darwin/arm64" {
		t.Fatalf("package use platform = %q", got)
	}

	// Mutual exclusivity and v1 refusals in Decode.
	for _, bad := range []string{
		`{"version":2,"platforms":{"darwin/arm64":{"image":"` + imgLinux + `","toolchain":"` + tcDarwin + `"}},"tasks":{}}`,
		`{"version":2,"tasks":{"a":{"run":["true"],"hermetic":true,"platform":"linux/amd64","platforms":["linux/amd64"]}}}`,
		`{"version":1,"platforms":{"darwin/arm64":{"toolchain":"` + tcDarwin + `"}},"tasks":{}}`,
		`{"version":1,"tasks":{"a":{"run":["true"],"hermetic":true,"platforms":["linux/amd64"]}}}`,
	} {
		if _, err := Decode([]byte(bad)); err == nil {
			t.Errorf("Decode accepted invalid %s", bad)
		}
	}

	// Plan encode/decode with multi-platform metadata fields.
	key := strings.Repeat("ab", 32)
	plan := &Plan{
		Version:    PlanVersion,
		KeyVersion: "3:sha1",
		Commit:     strings.Repeat("1", 40),
		Order:      []string{"build-darwin-arm64"},
		Tasks: map[string]PlanTask{
			"build-darwin-arm64": {
				WorkHash:   key,
				Key:        &key,
				SourceTask: "build",
				Platform:   "darwin/arm64",
				Toolchain:  tcDarwin,
				Run:        []string{"build", "--target", "darwin/arm64"},
			},
		},
	}
	pBytes, err := plan.Encode()
	if err != nil {
		t.Fatalf("plan.Encode: %v", err)
	}
	pDecoded, err := DecodePlan(pBytes)
	if err != nil {
		t.Fatalf("DecodePlan: %v", err)
	}
	pt := pDecoded.Tasks["build-darwin-arm64"]
	if pt.SourceTask != "build" || pt.Platform != "darwin/arm64" || pt.Toolchain != tcDarwin {
		t.Fatalf("decoded PlanTask = %+v", pt)
	}
	// Plan refuses both image and toolchain, and refuses v1 sourceTask/platform.
	for _, bad := range []string{
		`{"version":2,"keyVersion":"3:sha1","commit":"` + strings.Repeat("1", 40) + `","order":["a"],"tasks":{"a":{"workHash":"` + key + `","key":"` + key + `","image":"` + imgLinux + `","toolchain":"` + tcDarwin + `"}}}`,
		`{"version":1,"keyVersion":"3:sha1","commit":"` + strings.Repeat("1", 40) + `","order":["a"],"tasks":{"a":{"workHash":"` + key + `","key":"` + key + `","sourceTask":"build"}}}`,
	} {
		if _, err := DecodePlan([]byte(bad)); err == nil {
			t.Errorf("DecodePlan accepted invalid %s", bad)
		}
	}
}

// TestGoldenWorkHashVectors pins the canonical WorkHash of every task in
// internal/tasks/testdata/tasks.golden.json; runtime/tasks/rust/tests/parity.rs
// asserts the exact same four SHA-256 digests so Go and Rust stay byte-identical.
func TestGoldenWorkHashVectors(t *testing.T) {
	data, err := os.ReadFile("../internal/tasks/testdata/tasks.golden.json")
	if err != nil {
		t.Fatal(err)
	}
	f, err := Decode(data)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"lint":         "de01c0115184212e135b3746b2fc91f5180bc28b65af3228b72c42e0dfddd487",
		"schema-build": "5acce099389c00d300d527d9cca80bb5642b4aaa01062c9055e94ebf7e855231",
		"smoke":        "16163f1a724701f2a636d6bf473d25b9c0a461082eed11dd5e7ef6e2c3fd9c25",
		"test":         "6929dfc7b616d8e9354c48661053df7c0c642f793dcb4b6bfe9fc0a795a44921",
	}
	for name, expected := range want {
		got, err := f.WorkHash(name)
		if err != nil {
			t.Fatalf("WorkHash(%q): %v", name, err)
		}
		if got != expected {
			t.Errorf("WorkHash(%q) = %s, want %s", name, got, expected)
		}
	}
}

func TestServicePrivilegedRoundTripAndWorkHash(t *testing.T) {
	fFalse := &File{
		Version:  FileVersion,
		Image:    testImage,
		Platform: "linux/amd64",
		Tasks: map[string]Task{
			"integ": {
				Run:      []string{"go", "test", "./..."},
				Services: []Service{{Name: "dind", Image: "docker@" + testImage, Privileged: false}},
				Hermetic: true,
			},
		},
	}
	rawFalse, err := fFalse.Encode()
	if err != nil {
		t.Fatalf("Encode(false): %v", err)
	}
	if strings.Contains(string(rawFalse), "privileged") {
		t.Fatalf("Privileged=false should be omitted from JSON:\n%s", rawFalse)
	}
	hFalse, err := fFalse.WorkHash("integ")
	if err != nil {
		t.Fatalf("WorkHash(false): %v", err)
	}

	fTrue := &File{
		Version:  FileVersion,
		Image:    testImage,
		Platform: "linux/amd64",
		Tasks: map[string]Task{
			"integ": {
				Run:      []string{"go", "test", "./..."},
				Services: []Service{{Name: "dind", Image: "docker@" + testImage, Privileged: true}},
				Hermetic: true,
			},
		},
	}
	rawTrue, err := fTrue.Encode()
	if err != nil {
		t.Fatalf("Encode(true): %v", err)
	}
	if !strings.Contains(string(rawTrue), `"privileged": true`) {
		t.Fatalf("Privileged=true missing from JSON:\n%s", rawTrue)
	}
	decoded, err := Decode(rawTrue)
	if err != nil {
		t.Fatalf("Decode(true): %v", err)
	}
	if !decoded.Tasks["integ"].Services[0].Privileged {
		t.Fatalf("decoded Service.Privileged = false, want true")
	}
	hTrue, err := decoded.WorkHash("integ")
	if err != nil {
		t.Fatalf("WorkHash(true): %v", err)
	}
	if hTrue == hFalse {
		t.Fatalf("WorkHash unchanged when Privileged flipped to true: %s", hTrue)
	}
}

func TestServiceCommandRoundTripAndWorkHash(t *testing.T) {
	fEmpty := &File{
		Version:  FileVersion,
		Image:    testImage,
		Platform: "linux/amd64",
		Tasks: map[string]Task{
			"integ": {
				Run:      []string{"go", "test", "./..."},
				Services: []Service{{Name: "cache", Image: "redis@" + testImage}},
				Hermetic: true,
			},
		},
	}
	rawEmpty, err := fEmpty.Encode()
	if err != nil {
		t.Fatalf("Encode(empty): %v", err)
	}
	if strings.Contains(string(rawEmpty), "command") {
		t.Fatalf("empty Command should be omitted from JSON:\n%s", rawEmpty)
	}
	hEmpty, err := fEmpty.WorkHash("integ")
	if err != nil {
		t.Fatalf("WorkHash(empty): %v", err)
	}

	cmd := []string{"redis-server", "--save", "", "--appendonly", "no"}
	fCmd := &File{
		Version:  FileVersion,
		Image:    testImage,
		Platform: "linux/amd64",
		Tasks: map[string]Task{
			"integ": {
				Run:      []string{"go", "test", "./..."},
				Services: []Service{{Name: "cache", Image: "redis@" + testImage, Command: cmd}},
				Hermetic: true,
			},
		},
	}
	rawCmd, err := fCmd.Encode()
	if err != nil {
		t.Fatalf("Encode(command): %v", err)
	}
	if !strings.Contains(string(rawCmd), `"command"`) {
		t.Fatalf("Command missing from JSON:\n%s", rawCmd)
	}
	decoded, err := Decode(rawCmd)
	if err != nil {
		t.Fatalf("Decode(command): %v", err)
	}
	gotCmd := decoded.Tasks["integ"].Services[0].Command
	if len(gotCmd) != len(cmd) {
		t.Fatalf("decoded Service.Command = %v, want %v", gotCmd, cmd)
	}
	for i := range cmd {
		if gotCmd[i] != cmd[i] {
			t.Fatalf("decoded Service.Command[%d] = %q, want %q", i, gotCmd[i], cmd[i])
		}
	}
	hCmd, err := decoded.WorkHash("integ")
	if err != nil {
		t.Fatalf("WorkHash(command): %v", err)
	}
	if hCmd == hEmpty {
		t.Fatalf("WorkHash unchanged when Command added: %s", hCmd)
	}

	// Empty command array must be rejected by JSON schema (minItems: 1).
	emptyArrJSON := []byte(`{"version":2,"image":"` + testImage + `","platform":"linux/amd64","tasks":{"integ":{"run":["go","test"],"services":[{"name":"cache","image":"redis@` + testImage + `","command":[]}],"hermetic":true}}}`)
	if _, err := Decode(emptyArrJSON); err == nil {
		t.Fatalf("Decode accepted empty service command array; expected schema error")
	}
}

func TestTestReportsRoundTripAndWorkHash(t *testing.T) {
	fEmpty := &File{
		Version:  FileVersion,
		Image:    testImage,
		Platform: "linux/amd64",
		Tasks: map[string]Task{
			"unit": {
				Run:      []string{"go", "test", "./..."},
				Hermetic: true,
			},
		},
	}
	rawEmpty, err := fEmpty.Encode()
	if err != nil {
		t.Fatalf("Encode(empty): %v", err)
	}
	if strings.Contains(string(rawEmpty), "testReports") {
		t.Fatalf("omitted testReports must not appear in JSON:\n%s", rawEmpty)
	}
	hEmpty, err := fEmpty.WorkHash("unit")
	if err != nil {
		t.Fatalf("WorkHash(empty): %v", err)
	}

	fReports := &File{
		Version:  FileVersion,
		Image:    testImage,
		Platform: "linux/amd64",
		Tasks: map[string]Task{
			"unit": {
				Run: []string{"go", "test", "./..."},
				TestReports: []TestReport{
					{
						Format:             TestReportJUnit,
						Paths:              []string{"reports/junit.xml"},
						MinTests:           5,
						MinPassed:          4,
						ForbidSkipPatterns: []string{"no database", "credential missing"},
					},
				},
				Hermetic: true,
			},
		},
	}
	rawReports, err := fReports.Encode()
	if err != nil {
		t.Fatalf("Encode(reports): %v", err)
	}
	decoded, err := Decode(rawReports)
	if err != nil {
		t.Fatalf("Decode(reports): %v", err)
	}
	got := decoded.Tasks["unit"].TestReports
	if len(got) != 1 || got[0].Format != TestReportJUnit || got[0].MinTests != 5 || got[0].MinPassed != 4 || len(got[0].ForbidSkipPatterns) != 2 {
		t.Fatalf("decoded TestReports = %+v", got)
	}
	hReports, err := decoded.WorkHash("unit")
	if err != nil {
		t.Fatalf("WorkHash(reports): %v", err)
	}
	if hReports == hEmpty {
		t.Fatalf("WorkHash unchanged when TestReports added: %s", hReports)
	}

	// Version 1 rejects testReports on both File and Plan.
	v1Raw := strings.Replace(string(rawReports), `"version": 2`, `"version": 1`, 1)
	if _, err := Decode([]byte(v1Raw)); err == nil || !strings.Contains(err.Error(), "version 1") {
		t.Fatalf("v1 Decode(testReports) = %v, want version 1 error", err)
	}

	key := strings.Repeat("ab", 32)
	plan := &Plan{
		Version:    PlanVersion,
		KeyVersion: "4:sha256",
		Commit:     strings.Repeat("1", 40),
		Order:      []string{"go-test-api"},
		Tasks: map[string]PlanTask{
			"go-test-api": {
				WorkHash: hReports,
				Key:      &key,
				Family:   "go-test",
				Unit:     "api",
				UnitDir:  "services/api",
				Run:      []string{"go", "test", "./..."},
				TestReports: []TestReport{
					{Format: TestReportJUnit, Paths: []string{"reports/api/junit.xml"}, MinTests: 1},
				},
			},
		},
	}
	planBytes, err := plan.Encode()
	if err != nil {
		t.Fatalf("Plan.Encode: %v", err)
	}
	decodedPlan, err := DecodePlan(planBytes)
	if err != nil {
		t.Fatalf("DecodePlan: %v", err)
	}
	if len(decodedPlan.Tasks["go-test-api"].TestReports) != 1 {
		t.Fatalf("decoded PlanTask.TestReports = %+v", decodedPlan.Tasks["go-test-api"].TestReports)
	}
}
