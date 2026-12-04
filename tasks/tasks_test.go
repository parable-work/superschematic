package tasks

import (
	"encoding/json"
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
	for _, tc := range []struct {
		schema []byte
		path   []string
		typ    reflect.Type
	}{
		{fileSchema, nil, reflect.TypeOf(File{})},
		{fileSchema, []string{"$defs", "task"}, reflect.TypeOf(Task{})},
		{fileSchema, []string{"$defs", "input"}, reflect.TypeOf(Input{})},
		{fileSchema, []string{"$defs", "use"}, reflect.TypeOf(Use{})},
		{fileSchema, []string{"$defs", "output"}, reflect.TypeOf(Output{})},
		{fileSchema, []string{"$defs", "service"}, reflect.TypeOf(Service{})},
		{planSchema, nil, reflect.TypeOf(Plan{})},
		{planSchema, []string{"$defs", "await"}, reflect.TypeOf(Await{})},
		{planSchema, []string{"$defs", "task"}, reflect.TypeOf(PlanTask{})},
		{planSchema, []string{"$defs", "task", "properties", "inputs", "items"}, reflect.TypeOf(PlanInput{})},
		{planSchema, []string{"$defs", "task", "properties", "uses", "items"}, reflect.TypeOf(Use{})},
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
		for _, name := range node["required"].([]any) {
			required = append(required, name.(string))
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
