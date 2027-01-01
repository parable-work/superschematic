package codegen

import (
	"embed"
	"strings"
	"testing"
	"text/template"
)

//go:embed templates/*.tmpl
var sharedTemplatesFS embed.FS

func TestSharedTemplateDefinitions(t *testing.T) {
	g := NewFileGenerator(sharedTemplatesFS, template.FuncMap{
		"wrap": func(s string) string { return "[" + s + "]" },
	})
	for range 8 {
		for _, name := range []string{"first", "second"} {
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				tmpl, err := g.template(name + ".tmpl")
				if err != nil {
					t.Fatal(err)
				}
				var out strings.Builder
				if err := tmpl.Execute(&out, "ok"); err != nil {
					t.Fatal(err)
				}
				if got := out.String(); got != name+" [OK]" {
					t.Errorf("unexpected output %q", got)
				}
				other, err := g.template("first.tmpl")
				if err != nil {
					t.Fatal(err)
				}
				if tmpl.Lookup("shared").Tree != other.Lookup("shared").Tree {
					t.Error("the partial was parsed more than once")
				}
			})
		}
	}
	if _, err := g.template("collision.tmpl"); err == nil || !strings.Contains(err.Error(), `"shared" defined in both collision.tmpl and _partials.tmpl`) {
		t.Fatalf("expected conflicting definitions, got %v", err)
	}
}

func TestPartialParseFailureNamesSource(t *testing.T) {
	// The shared definition uses wrap, which this generator does not register.
	g := NewFileGenerator(sharedTemplatesFS, nil)
	if _, err := g.template("first.tmpl"); err == nil || !strings.Contains(err.Error(), "_partials.tmpl") || !strings.Contains(err.Error(), "wrap") {
		t.Fatalf("expected a partial parse error, got %v", err)
	}
}
