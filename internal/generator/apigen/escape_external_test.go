package apigen_test

import (
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/apigen/sessionauth"
	"github.com/parable-work/superschematic/internal/generator/naming"
	ir "github.com/parable-work/superschematic/ir"
)

// hostileDefault is a query parameter default that would end its literal
// and run code if a route wrote it raw (#1223).
const hostileDefault = "a \"b\" \\ `c`\n\tfunc init() { panic(\"injected\") }\r\u2028${x} %s"

// hostilePermission is a permission that would do the same.
const hostilePermission = "notes.read\")\n\tpanic(\"injected\""

// escapeSchema is an API whose GET takes a query parameter of typ with def
// as its default and requires hostilePermission.
func escapeSchema(def, typ string) *ir.Schema {
	return &ir.Schema{
		Name: "escape-api",
		Kind: ir.SchemaKindAPI,
		OperationSets: []*ir.OperationSet{{
			Name: "Notes",
			Operations: []*ir.FieldDef{{
				Name:        "search",
				TypeRef:     ir.TypeRef{Name: "string"},
				Required:    true,
				HTTPMethod:  "GET",
				RestPath:    "/search",
				Auth:        true,
				Permissions: []string{hostilePermission},
				Arguments: []*ir.ArgumentDef{
					{Name: "q", TypeRef: ir.TypeRef{Name: typ}, Required: true, IsQuery: true, Default: &def},
				},
			}},
		}},
	}
}

func escapeOptions() apigen.Options {
	return apigen.Options{
		Naming:     naming.Default(),
		ModulePath: naming.Default().GoAPIModule("escape-api"),
		Provider:   sessionauth.Provider{},
	}
}

// parseGoFiles parses every .go file under dir and reports a file that
// does not parse, or that holds a line of a hostile string outside its
// literal or comment.
func parseGoFiles(t *testing.T, dir string) {
	t.Helper()
	err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") {
			return err
		}
		src, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if _, err := parser.ParseFile(token.NewFileSet(), path, src, parser.AllErrors); err != nil {
			t.Errorf("%s does not parse: %v", path, err)
		}
		if strings.Contains(string(src), "\n\tfunc init()") || strings.Contains(string(src), "\n\tpanic(") {
			t.Errorf("%s holds a line of a hostile string outside its literal or comment", path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// TestHostileQueryDefaultAndPermissionStayQuoted: a text query
// parameter's default is a %q literal in routes.go, the permission a
// route requires is a %q literal, and the scaffold's comment keeps both on
// their comment lines; every file parses.
func TestHostileQueryDefaultAndPermissionStayQuoted(t *testing.T) {
	out, err := apigen.Generate(escapeSchema(hostileDefault, "string"), escapeOptions())
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	dir := t.TempDir()
	if err := apigen.WriteAPI(out, dir); err != nil {
		t.Fatalf("WriteAPI: %v", err)
	}
	routes, err := os.ReadFile(filepath.Join(dir, "routes.go"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"parseStringQueryParam(r, \"q\", " + strconv.Quote(hostileDefault) + ")",
		strconv.Quote(hostilePermission),
	} {
		if !strings.Contains(string(routes), want) {
			t.Errorf("routes.go lacks %s", want)
		}
	}
	parseGoFiles(t, dir)
	scaffolds := t.TempDir()
	if _, err := apigen.WriteScaffolds(out, scaffolds); err != nil {
		t.Fatalf("WriteScaffolds: %v", err)
	}
	parseGoFiles(t, scaffolds)
}

// TestCodeAsANumberQueryDefaultIsRefused: a number query parameter whose
// default is code is refused, not written into routes.go.
func TestCodeAsANumberQueryDefaultIsRefused(t *testing.T) {
	out, err := apigen.Generate(escapeSchema("1); panic(\"x\"", "number"), escapeOptions())
	if err == nil {
		err = apigen.WriteAPI(out, t.TempDir())
	}
	if err == nil {
		t.Fatal("a number default that is code was written into routes.go")
	}
	if !strings.Contains(err.Error(), "is no float") {
		t.Errorf("refused with %v, want the default named", err)
	}
}
