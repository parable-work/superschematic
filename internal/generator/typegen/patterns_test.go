package typegen

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/loader"
)

// patternsSchemaJSON holds a pattern rule in each place types.go checks
// one: a scalar's own (Identity.Slug), a duration's text, and a field's on a
// value, an optional value, a list, a list of lists, a map and an API
// input. code, backup, codes, grid and named share one pattern. ahead's is a
// lookahead, which ECMAScript compiles and Go's regexp does not.
const patternsSchemaJSON = `{
  "scalars": {
    "Identity.Slug": { "name": "Identity.Slug", "languagePrimitive": "string" },
    "Temporal.Duration": { "name": "Temporal.Duration", "languagePrimitive": "string" }
  },
  "types": {
    "Part": {
      "name": "Part",
      "role": "EmbeddedStruct",
      "fields": [
        { "name": "code", "typeRef": { "name": "string" }, "required": true, "validatePattern": "^[a-z]{2}\\d+\"?$" },
        { "name": "backup", "typeRef": { "name": "string" }, "validatePattern": "^[a-z]{2}\\d+\"?$" },
        { "name": "codes", "typeRef": { "name": "string", "isArray": true }, "validatePattern": "^[a-z]{2}\\d+\"?$" },
        { "name": "grid", "typeRef": { "name": "string", "isArray": true, "isArrayOfArrays": true }, "validatePattern": "^[a-z]{2}\\d+\"?$" },
        { "name": "named", "typeRef": { "name": "string", "isMap": true }, "validatePattern": "^[a-z]{2}\\d+\"?$" },
        { "name": "slug", "typeRef": { "name": "Identity.Slug" } },
        { "name": "wait", "typeRef": { "name": "Temporal.Duration" } }
      ]
    },
    "PartInput": {
      "name": "PartInput",
      "role": "APIInput",
      "fields": [
        { "name": "code", "typeRef": { "name": "string" }, "validatePattern": "^[a-z]{2}\\d+\"?$" }
      ]
    },
    "Ahead": {
      "name": "Ahead",
      "role": "EmbeddedStruct",
      "fields": [
        { "name": "ahead", "typeRef": { "name": "string" }, "required": true, "validatePattern": "^(?=a)a+$" }
      ]
    }
  }
}`

// TestGeneratedPatternsCompileOnce runs patternsModuleTest, under the race
// detector, in a module generated from patternsSchemaJSON: each pattern
// check gives its verdict, one whose pattern Go's regexp cannot compile
// fails without a panic, checks that start together share the compiled
// pattern, and a check after the first compiles nothing.
func TestGeneratedPatternsCompileOnce(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "schema.config.json"), []byte(`{"name": "patterns", "kind": "General", "outputs": {"types": {"go": {"enabled": true}}}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "src", "part.schema.json"), []byte(patternsSchemaJSON), 0o644); err != nil {
		t.Fatal(err)
	}
	schema, err := loader.LoadService(dir)
	if err != nil {
		t.Fatal(err)
	}
	output, err := Generate(schema, Options{
		SchemaName: "patterns",
		ModulePath: "example.com/schemas/types/go/patterns",
		Clock:      codegen.FixedClock(time.Unix(0, 0).UTC()),
	})
	if err != nil {
		t.Fatal(err)
	}
	// The shared pattern, the lookahead, the slug's and the duration's.
	if got := output.ValidationPatterns(); len(got) != 4 {
		t.Errorf("ValidationPatterns() = %q, want 4", got)
	}
	runGeneratedModuleTest(t, output, "patterns", patternsModuleTest, "-race")
}

const patternsModuleTest = `package types

import (
	"encoding/json"
	"reflect"
	"sync"
	"testing"
)

const validPart = ` + "`" + `{"code": "ab1", "backup": "cd2\"", "codes": ["ef3"], "grid": [["gh4"]], "named": {"a": "ij5"}, "slug": "a-b", "wait": "1m"}` + "`" + `
const invalidPart = ` + "`" + `{"code": "1", "backup": "x", "codes": ["ef3", "x"], "grid": [["gh4", "x"]], "named": {"a": "x"}, "slug": "a--b", "wait": "+1m"}` + "`" + `

func validators(t testing.TB, payload string, into interface{ Validate() ValidationErrors }) map[string]string {
	t.Helper()
	if err := json.Unmarshal([]byte(payload), into); err != nil {
		t.Errorf("decode %s: %v", payload, err)
		return nil
	}
	got := map[string]string{}
	errs := into.Validate()
	for path := range errs {
		for _, e := range errs.GetFieldErrors(path) {
			got[path] += e.Validator
		}
	}
	return got
}

var wantInvalid = map[string]string{
	"code": "pattern", "backup": "pattern", "codes[1]": "pattern", "grid[0][1]": "pattern",
	"named[a]": "pattern", "slug": "pattern", "wait": "pattern",
}

// It runs first, so its goroutines make the first check of each pattern.
func TestConcurrentFirstChecks(t *testing.T) {
	start := make(chan struct{})
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			<-start
			if got := validators(t, validPart, &Part{}); len(got) != 0 {
				t.Errorf("valid part: %v", got)
			}
			if got := validators(t, invalidPart, &Part{}); !reflect.DeepEqual(got, wantInvalid) {
				t.Errorf("invalid part: %v, want %v", got, wantInvalid)
			}
			if got := validators(t, ` + "`" + `{"ahead": "aa"}` + "`" + `, &Ahead{}); got["ahead"] != "pattern" {
				t.Errorf("a pattern regexp cannot compile: %v, want a pattern error", got)
			}
		})
	}
	close(start)
	wg.Wait()
}

func TestInputPattern(t *testing.T) {
	if got := validators(t, ` + "`" + `{"code": "ab1"}` + "`" + `, &PartInput{}); len(got) != 0 {
		t.Errorf("valid input: %v", got)
	}
	if got := validators(t, ` + "`" + `{"code": "ab"}` + "`" + `, &PartInput{}); got["code"] != "pattern" {
		t.Errorf("invalid input: %v, want a pattern error", got)
	}
}

// A pattern that does not compile fails each check, not the first alone.
func TestAPatternRegexpCannotCompileFailsEveryCheck(t *testing.T) {
	for range 3 {
		if got := validators(t, ` + "`" + `{"ahead": "aa"}` + "`" + `, &Ahead{}); got["ahead"] != "pattern" {
			t.Errorf("Validate = %v, want a pattern error", got)
		}
	}
}

// Compiling the pattern allocates tens of times; matching it does not.
func TestALaterCheckCompilesNothing(t *testing.T) {
	part := &Part{Code: "ab1"}
	if allocs := testing.AllocsPerRun(100, func() {
		if part.Validate().HasErrors() {
			t.Error("a valid part was refused")
		}
	}); allocs > 10 {
		t.Errorf("Validate allocates %v times after the first check", allocs)
	}
}
`
