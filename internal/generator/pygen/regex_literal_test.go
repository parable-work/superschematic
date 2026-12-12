package pygen

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	ir "github.com/parable-work/superschematic/ir"
)

// hostilePatterns are patterns a raw string r"..." cannot hold as they are:
// a quote after a backslash, a trailing backslash, a newline, a carriage
// return, a NUL and a tab, beside one it can.
var hostilePatterns = []string{
	`^\d+$`,
	`say \"hi\" "there"`,
	`ends with \`,
	"line\nbreak\r\x00\ttab     */ ` ${x} ' \"\"\"",
}

// TestPythonRegexLiteralValues: the literal pythonRegex writes is a Python
// string whose value is pythonRegexValue's, a raw string for a pattern it
// can hold, and python3 reads every one back as that value.
func TestPythonRegexLiteralValues(t *testing.T) {
	if got := pythonRegex(`^\d+$`); got != `r"^\d+$"` {
		t.Errorf("pythonRegex of a plain pattern = %s, want the raw string it has always been", got)
	}
	var literals, values []string
	for _, pattern := range hostilePatterns {
		literals = append(literals, pythonRegex(pattern))
		values = append(values, pythonRegexValue(pattern))
	}
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 unavailable")
	}
	script := "import ast, json, sys\nprint(json.dumps([ast.literal_eval(line) for line in sys.stdin.read().split('\\n')]))"
	command := exec.Command(python, "-W", "error", "-c", script)
	command.Stdin = strings.NewReader(strings.Join(literals, "\n"))
	out, err := command.Output()
	if err != nil {
		t.Fatalf("python3 reads the literals: %v\n%s", err, strings.Join(literals, "\n"))
	}
	var got []string
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatal(err)
	}
	for i := range values {
		if i >= len(got) || got[i] != values[i] {
			t.Errorf("literal %s reads as %q, want %q", literals[i], got, values[i])
		}
	}
	if values[1] != hostilePatterns[1] || values[3] != hostilePatterns[3] {
		t.Errorf("a pattern written as a plain literal changed its value: %q", values)
	}
}

// TestScalarPatternsWithAnyText imports a package whose scalars' patterns
// a raw string cannot hold under python3 -W error and checks each compiled
// pattern is the schema's.
func TestScalarPatternsWithAnyText(t *testing.T) {
	schema := ir.NewSchema("patterns", ir.SchemaKindGeneral)
	schema.Scalars["Text.Quoted"] = &ir.ScalarDef{Name: "Text.Quoted", LanguagePrimitive: ir.LanguageString, Pattern: hostilePatterns[1]}
	schema.Scalars["Text.Lines"] = &ir.ScalarDef{Name: "Text.Lines", LanguagePrimitive: ir.LanguageString, Pattern: "^a\nb\t$"}
	output, err := Generate(schema, Options{SchemaName: "patterns"})
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "patterns")
	if err := WriteTypes(output, dir); err != nil {
		t.Fatal(err)
	}
	if testing.Short() {
		t.Skip("skipping generated-package run in -short mode")
	}
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 unavailable")
	}
	if err := exec.Command(python, "-c", "import pydantic").Run(); err != nil {
		t.Skip("pydantic unavailable")
	}
	script := `
import importlib, sys
scalars = importlib.import_module(sys.argv[1] + ".scalars")
assert scalars._TextQuoted_pattern.pattern == sys.argv[2], repr(scalars._TextQuoted_pattern.pattern)
assert scalars._TextLines_pattern.pattern == sys.argv[3], repr(scalars._TextLines_pattern.pattern)
`
	command := exec.Command(python, "-B", "-W", "error", "-c", script, output.PythonModuleName, pythonPattern(hostilePatterns[1]), pythonPattern("^a\nb\t$"))
	command.Env = append(os.Environ(), "PYTHONPATH="+dir)
	if out, err := command.CombinedOutput(); err != nil {
		data, _ := os.ReadFile(filepath.Join(dir, output.PythonModuleName, "scalars.py"))
		t.Fatalf("generated package under -W error: %v\n%s\n%s", err, out, data)
	}
}
