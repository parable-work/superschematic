package ormgen

import (
	"fmt"
	"go/constant"
	"go/parser"
	"go/token"
	"strings"
	"testing"
	"text/template"
)

// TestQueryOrderErrorQuotesTheValues (#1223): a query's orderBy values are
// its enum's wire values, which the schema writes freely, and the error a
// query returns for another order names them inside an fmt.Errorf format.
// Each line of queries.tmpl that does writes them with goFormat, whose
// text is a Go literal that fmt prints back as the values, a % among them.
func TestQueryOrderErrorQuotesTheValues(t *testing.T) {
	src, err := templatesFS.ReadFile("templates/queries.tmpl")
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	for _, line := range strings.Split(string(src), "\n") {
		if strings.Contains(line, "orders by") {
			lines = append(lines, strings.TrimSpace(line))
		}
	}
	if len(lines) == 0 {
		t.Fatal("queries.tmpl names no order values")
	}
	values := "a \"b\", c\\d, 100% e\nf, `g`"
	for _, line := range lines {
		if !strings.Contains(line, "goFormat .Order.Values") {
			t.Errorf("queries.tmpl writes the order values raw: %s", line)
			continue
		}
		start := strings.Index(line, "fmt.Errorf(")
		end := strings.Index(line[start:], ", order)")
		if start < 0 || end < 0 {
			t.Fatalf("no fmt.Errorf(..., order) in %s", line)
		}
		tmpl := template.Must(template.New("line").Funcs(templateFuncs()).Parse(line[start+len("fmt.Errorf(") : start+end]))
		var b strings.Builder
		data := map[string]any{"Name": "categoryTotals", "Order": map[string]string{"Values": values}}
		if err := tmpl.Execute(&b, data); err != nil {
			t.Fatal(err)
		}
		if _, err := parser.ParseExpr(b.String()); err != nil {
			t.Fatalf("%s does not parse: %v", b.String(), err)
		}
		format := constant.StringVal(constant.MakeFromLiteral(b.String(), token.STRING, 0))
		if got, want := fmt.Sprintf(format, "x"), "query categoryTotals orders by "+values+", not \"x\""; got != want {
			t.Errorf("the error reads %q, want %q", got, want)
		}
	}
}

// TestGraphDescriptorIsAGoLiteral: the graph descriptor constant is
// written with goLiteral (goutil.RawString, whose tests read hostile text
// back), which holds a backquote the descriptor's JSON may carry.
func TestGraphDescriptorIsAGoLiteral(t *testing.T) {
	src, err := templatesFS.ReadFile("templates/versiongraph_graph.tmpl")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(src), "GraphDescriptor = {{ goLiteral .Descriptor }}") {
		t.Error("versiongraph_graph.tmpl writes the descriptor raw")
	}
}
