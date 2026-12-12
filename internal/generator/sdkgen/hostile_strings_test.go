package sdkgen

import (
	"bytes"
	"encoding/json"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"text/template"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/toolsutil"
	"github.com/parable-work/superschematic/internal/generator/tsutil"
	ir "github.com/parable-work/superschematic/ir"
)

// hostileText holds every character that ends or changes a TypeScript
// string literal, template literal or comment written without escaping
// (#1223).
const hostileText = "q\" b\\ n\n r\r t\t ls  ps  c*/ bt` sub${x} s' py\"\"\" end"

// hostileValues are free texts a schema or a config writes into the SDK:
// one per character that ends a literal, and one with all of them.
var hostileValues = []string{`a"b`, `a\b`, "a\nb", "a\rb", "a\tb", "a b", "a b", "a*/b", "a`b", "a${b}", "a'b", `a"""b`, hostileText}

// evalTS runs each TypeScript expression under bun and returns the string
// each evaluates to. It skips (or fails under
// SUPERSCHEMATIC_REQUIRE_TS_CHECKS=1) without bun.
func evalTS(t *testing.T, prelude string, exprs []string) []string {
	t.Helper()
	bunPath, err := exec.LookPath("bun")
	if err != nil {
		requireOrSkipTSTooling(t, "bun not available: "+err.Error())
	}
	script := prelude + "\nconst values: string[] = [\n" + strings.Join(exprs, ",\n") + ",\n];\nprocess.stdout.write(JSON.stringify(values));\n"
	file := filepath.Join(t.TempDir(), "eval.ts")
	if err := os.WriteFile(file, []byte(script), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(bunPath, "run", file).Output()
	if err != nil {
		t.Fatalf("bun run eval.ts: %v\n%s", err, script)
	}
	var values []string
	if err := json.Unmarshal(out, &values); err != nil {
		t.Fatalf("read bun's output %q: %v", out, err)
	}
	return values
}

// TestHostileRoutePathStaysInItsTemplateLiteral: a route's path is free
// text (@rest's), and the template literal convertPathToTS writes for it
// evaluates to the path with each {param} the value percent-encoded once,
// whatever the text holds: a backquote, a backslash or a ${ in it neither
// ends the literal nor starts a substitution (#1223).
func TestHostileRoutePathStaysInItsTemplateLiteral(t *testing.T) {
	const id = "v/1 x"
	var exprs []string
	for _, value := range hostileValues {
		exprs = append(exprs, "`"+convertPathToTS("/api/"+value+"/{id}", []apigen.Param{{Name: "id"}})+"`")
	}
	got := evalTS(t, "const id = "+tsutil.QuoteDouble(id)+";", exprs)
	for i, value := range hostileValues {
		if want := "/api/" + value + "/" + url.PathEscape(id); got[i] != want {
			t.Errorf("path %q evaluates to %q, want %q", value, got[i], want)
		}
	}
}

// TestHostileEnumValuesAreQuotedInToolTypes: a tool parameter's enum
// values are string literals of the union jsonSchemaToTSType writes, each
// reading back to the value, at the top, in a nested object and as a map's
// values (#1223).
func TestHostileEnumValuesAreQuotedInToolTypes(t *testing.T) {
	unions := []string{
		jsonSchemaToTSType(JSONSchemaProperty{Type: "string", Enum: hostileValues}),
		mapValueTSType(JSONSchemaProperty{Type: "string", Enum: hostileValues}),
	}
	nested := jsonSchemaToTSType(JSONSchemaProperty{Type: "object", Properties: map[string]toolsutil.JSONSchemaProperty{
		"kind": {Type: "string", Enum: hostileValues},
	}})
	unions = append(unions, strings.TrimSuffix(strings.TrimPrefix(nested, "{ kind?: "), " }"))
	for _, union := range unions {
		members := strings.Split(union, " | ")
		if len(members) != len(hostileValues) {
			t.Fatalf("the union %s has %d members, want %d", union, len(members), len(hostileValues))
		}
		got := evalTS(t, "", members)
		for i, value := range hostileValues {
			if got[i] != value {
				t.Errorf("member %s reads %q, want %q", members[i], got[i], value)
			}
		}
	}
}

// TestHostileMultiplexPathIsQuoted: the multiplexed WebSocket path is the
// API's config's free text; the subscription client's default is a string
// literal that reads back to it, and the doc comments that name it keep it
// inside them (#1223).
func TestHostileMultiplexPathIsQuoted(t *testing.T) {
	funcs := codegen.MergeTemplateFuncs(tsutil.BaseTemplateFuncs(), customTemplateFuncs())
	render := func(name string, data any) string {
		t.Helper()
		tmpl, err := template.New(name).Funcs(funcs).ParseFS(templatesFS, "templates/"+name)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		var buf bytes.Buffer
		if err := tmpl.ExecuteTemplate(&buf, name, data); err != nil {
			t.Fatalf("execute %s: %v", name, err)
		}
		return buf.String()
	}
	output := &SDKOutput{SchemaName: "hostile-api", SDKClassName: "HostileApiSDK", TypesPackage: "@schemas/hostile-api-types", HasSubscribableEndpoints: true, MultiplexWebSocketPath: hostileText}

	client := render("client.tmpl", output)
	m := regexp.MustCompile(`this\.path = options\.path \?\? (.*);\n`).FindStringSubmatch(client)
	if m == nil {
		t.Fatalf("client.ts sets no default path:\n%s", client)
	}
	if want := tsutil.Quote(hostileText); m[1] != want {
		t.Errorf("the default path is %s, want %s", m[1], want)
	}
	if got := evalTS(t, "", []string{m[1]}); got[0] != hostileText {
		t.Errorf("the default path reads %q, want %q", got[0], hostileText)
	}

	for _, name := range []string{"types.tmpl", "sdk.tmpl"} {
		text := render(name, output)
		if !strings.Contains(text, "c*\\/ bt") {
			t.Errorf("%s does not name the path with its */ escaped:\n%s", name, text)
		}
		for _, line := range strings.Split(text, "\n") {
			if trimmed := strings.TrimSpace(line); strings.HasPrefix(trimmed, "*") || strings.HasPrefix(trimmed, "/**") {
				if strings.Contains(trimmed, "c*/ bt") {
					t.Errorf("%s ends a doc comment early: %s", name, line)
				}
			}
		}
	}
}

// TestHostileToolDocumentsStayValid: an operation's route path (@restPath),
// title and description are free text; every JSON tool document still
// parses and holds the path as it is, and tools/index.ts parses as
// TypeScript (#1223).
func TestHostileToolDocumentsStayValid(t *testing.T) {
	outDir := writeMCPToolsWith(t, apigen.ToolInvocationPolicy{}, func(t *testing.T, schema *ir.Schema) {
		for _, set := range schema.OperationSets {
			for _, op := range set.Operations {
				if op.Name == "getOrder" {
					op.RestPath = hostileText
					op.Title = "Get " + hostileText
					op.Description = hostileText
				}
			}
		}
	})
	found := false
	for _, name := range []string{"schema.json", "mcp-audit.json", "mcp-binding.json", "openai.json", "anthropic.json"} {
		data := readRendered(t, outDir, filepath.Join("tools", name))
		var doc any
		if err := json.Unmarshal(data, &doc); err != nil {
			t.Errorf("tools/%s is not JSON: %v", name, err)
		}
		if name == "schema.json" {
			var schema struct {
				Tools []struct {
					HTTPPath string `json:"httpPath"`
				} `json:"tools"`
			}
			if err := json.Unmarshal(data, &schema); err != nil {
				t.Fatalf("read tools/schema.json: %v", err)
			}
			for _, tool := range schema.Tools {
				found = found || strings.HasSuffix(tool.HTTPPath, "/"+hostileText)
			}
		}
	}
	if !found {
		t.Errorf("tools/schema.json holds no tool at the path %q", hostileText)
	}

	bunPath, err := exec.LookPath("bun")
	if err != nil {
		requireOrSkipTSTooling(t, "bun not available: "+err.Error())
	}
	parse := filepath.Join(t.TempDir(), "parse.ts")
	script := "new Bun.Transpiler({ loader: 'ts' }).transformSync(await Bun.file(process.argv[2]).text());\n"
	if err := os.WriteFile(parse, []byte(script), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(bunPath, "run", parse, filepath.Join(outDir, "tools", "index.ts")).CombinedOutput(); err != nil {
		t.Fatalf("tools/index.ts does not parse: %v\n%s", err, out)
	}
}
