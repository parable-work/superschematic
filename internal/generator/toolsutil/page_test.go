package toolsutil

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	ir "github.com/parable-work/superschematic/ir"
)

// A paged endpoint's tool (D60) takes cursor and limit beside its own
// arguments, both optional and bounded as the OpenAPI document bounds
// them; it returns the page, {items, next}; and its description says how
// to ask for the next page. An endpoint that does not page is unchanged.
func TestPagedToolParametersReturnsAndDescription(t *testing.T) {
	page := &apigen.PageInfo{DefaultLimit: 2, MaxLimit: 5, Operation: "Catalog.listItems"}
	query := []ToolQueryArg{{Name: "inStock", Type: "boolean"}}
	scalars := map[string]apigen.ScalarJSONSchemaInfo{"boolean": {Type: "boolean"}}

	unpaged := BuildParametersSchema(nil, query, false, "", nil, nil, nil, nil, false, scalars, byName, apigen.DefaultToolKeys(), nil, nil, nil)
	paged := BuildParametersSchema(nil, query, false, "", nil, nil, nil, nil, false, scalars, byName, apigen.DefaultToolKeys(), page, nil, nil)
	if len(unpaged.Properties) != 1 || len(paged.Properties) != 3 || len(paged.Required) != 0 {
		t.Fatalf("parameters: unpaged %v, paged %v (required %v)", unpaged.Properties, paged.Properties, paged.Required)
	}
	encoded, err := json.Marshal(paged.Properties)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"cursor":{"type":"string","description":"The ` + "`next`" + ` of the previous page; absent for the first page.","pattern":"^[A-Za-z0-9_-]+$","minLength":1,"maxLength":1024},` +
		`"inStock":{"type":"boolean"},` +
		`"limit":{"type":"integer","description":"The most items the page holds: 1 to 5, 2 when absent.","minimum":1,"maximum":5}}`
	if string(encoded) != want {
		t.Fatalf("paged properties =\n%s\nwant\n%s", encoded, want)
	}

	returns, err := json.Marshal(BuildEndpointReturnSchema("ItemView", 1, page, scalars))
	if err != nil {
		t.Fatal(err)
	}
	wantReturns := `{"type":"object","description":"A page of ItemView","properties":{` +
		`"items":{"type":"array","description":"Array of ItemView","items":{"type":"object","description":"ItemView object"}},` +
		`"next":{"description":"The cursor of the next page, to send as cursor; null after the last page.","type":["string","null"]}},` +
		`"required":["items","next"]}`
	if string(returns) != wantReturns {
		t.Fatalf("paged returns =\n%s\nwant\n%s", returns, wantReturns)
	}
	if got, want := BuildEndpointReturnSchema("ItemView", 1, nil, scalars), BuildReturnSchemaAtDepth("ItemView", 1, scalars); !jsonEqual(t, got, want) {
		t.Fatalf("unpaged returns = %+v, want %+v", got, want)
	}

	if got := PagedDescription("The items.", page); got != "The items. "+PageSentence {
		t.Fatalf("paged description = %q", got)
	}
	if got := PagedDescription("The items.", nil); got != "The items." {
		t.Fatalf("unpaged description = %q", got)
	}
}

// A model reads what a tool's input is refused for before it calls it: the
// sentence of each check of the input, each closed with a period.
func TestCheckedDescription(t *testing.T) {
	checks := []string{"A grant ends after it starts", "Say why it has no end."}
	want := "Asks for access. A grant ends after it starts. Say why it has no end."
	if got := CheckedDescription("Asks for access.", checks); got != want {
		t.Errorf("CheckedDescription = %q, want %q", got, want)
	}
	if got := CheckedDescription("Asks for access.", nil); got != "Asks for access." {
		t.Errorf("CheckedDescription without a check = %q", got)
	}
	page := &apigen.PageInfo{}
	if got := ToolDescription("Asks for access.", "ask", &ir.OperationDocs{}, true, checks, page, nil); got != want+" "+PageSentence {
		t.Errorf("ToolDescription = %q, want the checks before the page's sentence", got)
	}
}

// A sorted page's tool (D60, amended) takes its sort as a string of its
// values, as the OpenAPI document lists them, with a description that
// names the default and the sort key's mark; its description asks for the
// same sort with each next. A rename of the sort key reaches the property,
// and an empty key leaves the mark out but keeps the values.
func TestSortedToolParametersAndDescription(t *testing.T) {
	sort := &apigen.SortParam{Fields: []string{"name", "sku"}, Values: []string{"name", "-name", "sku", "-sku"}, Default: "name"}
	page := &apigen.PageInfo{
		DefaultLimit: 2, MaxLimit: 5, Operation: "Catalog.listItems",
		Sort: &apigen.PageSort{Param: "sort", Fields: sort.Fields, Default: sort.Default},
	}
	query := []ToolQueryArg{{Name: "inStock", Type: "boolean"}, {Name: "sort", Type: "string", Sort: sort}}
	scalars := map[string]apigen.ScalarJSONSchemaInfo{"boolean": {Type: "boolean"}, "string": {Type: "string", Description: "A string value"}}

	encode := func(keys apigen.ToolKeys) string {
		t.Helper()
		schema := BuildParametersSchema(nil, query, false, "", nil, nil, nil, nil, false, scalars, byName, keys, page, nil, nil)
		if len(schema.Required) != 0 {
			t.Fatalf("required = %v", schema.Required)
		}
		if holding := schema.Holds(); !holding.Sort || holding.Search || holding.Reference {
			t.Fatalf("holds %+v", holding)
		}
		encoded, err := json.Marshal(schema.Properties["sort"])
		if err != nil {
			t.Fatal(err)
		}
		return string(encoded)
	}
	description := SortDescription(sort)
	shape := `"type":"string","description":"` + description + `","pattern":"^-?(?:name|sku)(?:,-?(?:name|sku))*$"}`
	if got, want := encode(apigen.DefaultToolKeys()), `{"x-superschematic-sort":true,`+shape; got != want {
		t.Fatalf("sort =\n%s\nwant\n%s", got, want)
	}
	if got, want := encode(apigen.ToolKeys{Sort: "x-vendor-sort"}), `{"x-vendor-sort":true,`+shape; got != want {
		t.Fatalf("renamed sort =\n%s\nwant\n%s", got, want)
	}
	if got, want := encode(apigen.ToolKeys{}), `{`+shape; got != want {
		t.Fatalf("unkeyed sort =\n%s\nwant\n%s", got, want)
	}

	// An unpaged sort without default emits pattern + x-superschematic-sort without page parameters.
	unpagedSort := &apigen.SortParam{Fields: []string{"name", "sku"}, Values: []string{"name", "-name", "sku", "-sku"}, Unpaged: true}
	unpagedSchema := BuildParametersSchema(nil, []ToolQueryArg{{Name: "sort", Type: "string", Sort: unpagedSort}}, false, "", nil, nil, nil, nil, false, scalars, byName, apigen.DefaultToolKeys(), nil, nil, nil)
	if _, hasCursor := unpagedSchema.Properties["cursor"]; hasCursor {
		t.Fatalf("unpaged sorted tool should not emit cursor")
	}
	if !unpagedSchema.Holds().Sort {
		t.Fatalf("unpaged sorted tool did not mark sort")
	}
	unpagedEncoded, err := json.Marshal(unpagedSchema.Properties["sort"])
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(unpagedEncoded), "when left out") || !strings.Contains(string(unpagedEncoded), `"pattern":"^-?(?:name|sku)(?:,-?(?:name|sku))*$"`) {
		t.Fatalf("unpaged sort = %s", unpagedEncoded)
	}

	want := "The items. Pages: pass the result's `next` back as `cursor`, with the same `sort`, for the next page; `next` is null after the last."
	if got := PagedDescription("The items.", page); got != want || got != "The items. "+SortedPageSentence("sort") {
		t.Fatalf("sorted description = %q", got)
	}
	page.Sort.Param = "order_by"
	if got := PagedDescription("", page); got != SortedPageSentence("orderBy") {
		t.Fatalf("a sort named order_by = %q", got)
	}
}

func jsonEqual(t *testing.T, a, b any) bool {
	t.Helper()
	x, err := json.Marshal(a)
	if err != nil {
		t.Fatal(err)
	}
	y, err := json.Marshal(b)
	if err != nil {
		t.Fatal(err)
	}
	return string(x) == string(y)
}

// A filtered operation's tool description (D106) names the fields its
// filter compares, under the filter's tool parameter, after the page's
// sentence, and asks a paged one for the same filter with each cursor.
func TestFilteredDescription(t *testing.T) {
	filter := &apigen.FilterInfo{Argument: "part_filter", Fields: []apigen.FilterFieldInfo{{Name: "id"}, {Name: "retiredOn"}}}
	const sentence = "Filters: `partFilter` keeps the items its members match, a member per field (id, retiredOn), each a value or an object of operators"
	if got := FilterSentence(filter); got != sentence+"." {
		t.Errorf("sentence = %q", got)
	}
	if got := PagedFilterSentence(filter); got != sentence+"; pass the same `partFilter` with each `cursor`." {
		t.Errorf("paged sentence = %q", got)
	}
	page := &apigen.PageInfo{DefaultLimit: 2, MaxLimit: 5}
	for _, test := range []struct {
		description string
		filter      *apigen.FilterInfo
		page        *apigen.PageInfo
		want        string
	}{
		{"The parts.", nil, page, "The parts."},
		{"The parts. ", filter, nil, "The parts. " + FilterSentence(filter)},
		{"", filter, nil, FilterSentence(filter)},
		{PagedDescription("The parts.", page), filter, page, "The parts. " + PageSentence + " " + PagedFilterSentence(filter)},
	} {
		if got := FilteredDescription(test.description, test.filter, test.page); got != test.want {
			t.Errorf("FilteredDescription(%q) = %q, want %q", test.description, got, test.want)
		}
	}
}
