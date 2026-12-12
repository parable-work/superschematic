package tsrestgen

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/apigen/sessionauth"
	"github.com/parable-work/superschematic/internal/testpaths"
	"github.com/parable-work/superschematic/loader"
)

// hostilePath is an operation's @restPath holding every character that
// ends or changes a TypeScript string literal or comment written without
// escaping (#1223): quotes, a backslash, line terminators, a tab, the close
// of a block comment, a backquote and a substitution.
const hostilePath = "q\"b\\n\nr\rt\tls ps c*/bt`s${x}s'p\"\"\"e"

// TestHostileRoutePathIsEscaped: an operation's route path is free text
// (@restPath); the operation table's path is a string literal that reads
// back to it, the manual route's doc comment and the scaffold's header
// comment keep it inside them, and router.ts and the scaffold parse as
// TypeScript (#1223).
func TestHostileRoutePathIsEscaped(t *testing.T) {
	schema, err := loader.LoadService(filepath.Join(fixturesDir, "fixture-mcp"))
	if err != nil {
		t.Fatalf("load fixture-mcp: %v", err)
	}
	for _, set := range schema.OperationSets {
		for _, op := range set.Operations {
			switch op.Name {
			case "getOrder":
				op.RestPath = hostilePath
			case "deleteOrder":
				op.RestPath = hostilePath + "-manual"
				op.ManualRouteRegistration = true
			}
		}
	}
	apiOutput, err := apigen.Generate(schema, apigen.Options{Provider: sessionauth.Provider{}, SchemaName: "fixture-mcp", Clock: fixedClock})
	if err != nil {
		t.Fatalf("apigen.Generate: %v", err)
	}
	output, err := Generate(schema, apiOutput, Options{SchemaName: "fixture-mcp", Clock: fixedClock})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	dir := t.TempDir()
	if err := WriteAPI(output, dir); err != nil {
		t.Fatalf("WriteAPI: %v", err)
	}
	router, err := os.ReadFile(filepath.Join(dir, "router.ts"))
	if err != nil {
		t.Fatal(err)
	}

	paths := regexp.MustCompile(`(?m)^    path: (.*),$`).FindAllStringSubmatch(string(router), -1)
	found := 0
	for _, m := range paths {
		var path string
		literal := m[1]
		if strings.HasPrefix(literal, "'") {
			// A single-quoted literal reads as JSON once its quotes are
			// swapped: tsutil.Quote escapes only the single quote.
			literal = `"` + strings.ReplaceAll(strings.ReplaceAll(literal[1:len(literal)-1], `\'`, `'`), `"`, `\"`) + `"`
		}
		if err := json.Unmarshal([]byte(literal), &path); err != nil {
			t.Errorf("operation table path %s does not read as a string: %v", m[1], err)
			continue
		}
		if strings.Contains(path, hostilePath) {
			found++
		}
	}
	if found != 2 {
		t.Errorf("the operation table holds the hostile path %d times, want 2:\n%v", found, paths)
	}
	for _, line := range strings.Split(string(router), "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "/**") && strings.Contains(trimmed, "c*/bt") {
			t.Errorf("router.ts ends a doc comment early: %s", line)
		}
	}
	if !strings.Contains(string(router), "c*\\/bt") {
		t.Errorf("router.ts does not name the manual route's path with its */ escaped")
	}

	scaffolds := t.TempDir()
	if _, err := WriteScaffolds(output, scaffolds); err != nil {
		t.Fatalf("WriteScaffolds: %v", err)
	}
	scaffold, err := os.ReadFile(filepath.Join(scaffolds, "order", "get-order.ts"))
	if err != nil {
		t.Fatal(err)
	}
	header, _, _ := strings.Cut(string(scaffold), "\n")
	if !strings.HasPrefix(header, "// ") || !strings.Contains(header, "c*/bt`s${x}") || strings.ContainsAny(header, "\r  ") {
		t.Errorf("the scaffold's header comment does not hold the whole path on its line: %q", header)
	}

	bunPath, err := exec.LookPath("bun")
	if err != nil {
		testpaths.RequireOrSkipTS(t, "bun not available: "+err.Error())
	}
	parse := filepath.Join(t.TempDir(), "parse.ts")
	script := `const transpiler = new Bun.Transpiler({ loader: 'ts' });
for (const file of process.argv.slice(2)) {
  transpiler.transformSync(await Bun.file(file).text());
}
`
	if err := os.WriteFile(parse, []byte(script), 0o644); err != nil {
		t.Fatal(err)
	}
	run := exec.Command(bunPath, "run", parse, filepath.Join(dir, "router.ts"), filepath.Join(scaffolds, "order", "get-order.ts"))
	if out, err := run.CombinedOutput(); err != nil {
		t.Fatalf("router.ts or the scaffold does not parse: %v\n%s", err, out)
	}
}
