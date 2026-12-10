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

// qualifiedOperator is an operator named as pg_catalog's, OPERATOR(pg_catalog.=).
var qualifiedOperator = regexp.MustCompile(`OPERATOR\(pg_catalog\.[^)\s]+\)`)

// stringLiteral is a SQL string literal, ” standing for a quote in it.
var stringLiteral = regexp.MustCompile(`'(?:[^']|'')*'`)

// assignments are what a line assigns rather than compares: an UPDATE's or
// a conflict's SET list to the line's end, a variable's :=, a named
// argument's =>, and a RAISE's USING ERRCODE =.
var assignments = regexp.MustCompile(`\bSET\b.*$|:=|=>|ERRCODE =`)

// unqualifiedOperator is an operator a line names with no schema.
var unqualifiedOperator = regexp.MustCompile(`<>|<=|>=|!=|\|\||[=<>*+/-]`)

// The trigger functions that write a queue, and the wake's, name every
// operator they apply as pg_catalog's too (#587): an operator resolves
// through the search_path as a function does, so one a schema of it
// holds, searched before pg_catalog when the DDL's session names
// pg_catalog after it, or a better match for the operands' types, would
// stand in for the built-in. IS DISTINCT FROM names no operator to qualify,
// and compares two values of one type, whose built-in equality is an exact
// match.
func TestQueueTriggerFunctionsNamePgCatalogsOperators(t *testing.T) {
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
			body, _, _ = strings.Cut(body, "$$ LANGUAGE")
			_, body, _ = strings.Cut(body, "$$")
			functions++
			for _, line := range strings.Split(body, "\n") {
				code, _, _ := strings.Cut(stringLiteral.ReplaceAllString(line, "''"), "--")
				code = assignments.ReplaceAllString(qualifiedOperator.ReplaceAllString(code, " "), " ")
				if m := unqualifiedOperator.FindString(code); m != "" {
					t.Errorf("%s: a queue trigger function names the operator %q with no schema:\n%s", file, m, line)
				}
			}
		}
	}
	if functions < 10 {
		t.Errorf("the goldens hold %d queue trigger functions, want the change, relative and enqueue triggers' among them", functions)
	}
}

// unqualifiedHistoryBuiltIn is a call of a built-in a versioned table's
// capture function makes that names no schema.
var unqualifiedHistoryBuiltIn = regexp.MustCompile(`(^|[^.\w"])(to_jsonb|jsonb_build_object|current_setting)\(`)

// A versioned table's capture function, which runs with its caller's
// rights, names the built-ins it records a row's image with as
// pg_catalog's too (#587): a schema of the writer's search_path must not
// change what the history holds. Every such function of the goldens'
// create.sql is held to it.
func TestHistoryCaptureFunctionsNamePgCatalogsBuiltIns(t *testing.T) {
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
		for _, body := range strings.Split(string(data), "_capture_history() RETURNS trigger AS $$")[1:] {
			body, _, _ = strings.Cut(body, "$$ LANGUAGE")
			functions++
			for _, line := range strings.Split(body, "\n") {
				if m := unqualifiedHistoryBuiltIn.FindString(line); m != "" {
					t.Errorf("%s: a capture function names %q with no schema:\n%s", file, m, line)
				}
			}
		}
	}
	if functions == 0 {
		t.Error("the goldens hold no capture function")
	}
}
