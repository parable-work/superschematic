package sqlgen

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// unqualifiedBuiltIn is a call of a built-in a queue-writing trigger
// function makes, or a cast to a built-in type it names, that names no
// schema: what a schema of the function's search_path could shadow.
var unqualifiedBuiltIn = regexp.MustCompile(`(^|[^.\w"])(jsonb_build_object|gen_random_uuid|clock_timestamp|now|floor|make_interval|to_jsonb|jsonb_build_array)\(|::(text|jsonb|timestamptz)\b|(^|[^.\w])timestamptz\s*:=`)

// The trigger functions that write a queue with their owner's rights (the
// change trigger's, a relative recurrence's and @enqueueOnChange's, D103)
// name every built-in they call as pg_catalog's (#587): their search_path
// is the schemas the DDL is applied in, and a function or type of one of
// those, created by whoever may create there, must not stand in for the
// built-in. Every such function of the goldens' create.sql is held to it.
func TestQueueTriggerFunctionsNamePgCatalogsBuiltIns(t *testing.T) {
	files, err := filepath.Glob(filepath.Join("testdata", "golden", "*", "create.sql"))
	if err != nil {
		t.Fatal(err)
	}
	functions := 0
	for _, file := range files {
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		for _, body := range strings.Split(string(data), "EXECUTE $fn$")[1:] {
			body, _, _ = strings.Cut(body, "SET search_path")
			functions++
			for _, line := range strings.Split(body, "\n") {
				if m := unqualifiedBuiltIn.FindString(line); m != "" {
					t.Errorf("%s: a definer function names %q with no schema:\n%s", file, m, line)
				}
			}
		}
	}
	if functions < 10 {
		t.Errorf("the goldens hold %d definer functions, want the change, relative and enqueue triggers' among them", functions)
	}
}
