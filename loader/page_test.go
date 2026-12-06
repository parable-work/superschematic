package loader

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	ir "github.com/parable-work/superschematic/ir"
	"go.yaml.in/yaml/v3"
)

// TestPageVerifyFindingsReachTheTypeScriptAuthor: the loader holds a
// @paginated operation of a TypeScript service to the page's rules (D60):
// a GET returning a list, no argument named as a page parameter, and no
// operation named as its SDK iterator; and a SortBy to a page, an item
// with an id, a defaultSort to a SortBy, and no RefersTo or Validate rule
// on a SortBy (D60, amended). A SearchQuery of a SortBy is TypeScript's
// own error, since a SortBy may be null and a SearchQuery's text is not.
func TestPageVerifyFindingsReachTheTypeScriptAuthor(t *testing.T) {
	_, err := LoadService(filepath.Join("..", "internal", "loader", "tsreader", "testdata", "services", "broken-paged-api"))
	if err == nil {
		t.Fatal("expected verification errors")
	}
	msg := err.Error()
	for _, want := range []string{
		"Catalog.searchItems: @paginated needs a GET operation, not POST",
		"Catalog.listItems: @paginated adds the query parameters cursor and limit, and an implementation takes them as page; the operation declares an argument named limit",
		"Catalog.listItemsAll: an SDK names listItemsAll the paged Catalog.listItems's iterator; rename one of them",
		"Catalog.firstItem: @paginated needs a list result, not Item",
		"Catalog.sortedItems: sort argument sort orders a list, and the operation is not a GET whose result is a list",
		"Catalog.pagedSortedItems: a sort breaks ties by id, and Item declares no id",
		"Catalog.orderedItems: @paginated defaultSort name orders a sort argument, and the operation declares none (SortBy)",
		"Catalog.referredTools: sort argument sort refers to Tool (RefersTo); a sort's value names a field of its item",
		"Catalog.validatedTools: sort argument sort has Validate's maxLength; a sort's values are its fields, which the sort checks itself",
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("error missing %q:\n%s", want, msg)
		}
	}
}

// TestPageLimitsAreCheckedInTheDataForms: a page's default above its
// maximum, which the JSON Schema cannot say, is refused in a data form as
// @paginated's Apply refuses it in TypeScript.
func TestPageLimitsAreCheckedInTheDataForms(t *testing.T) {
	dir := writeService(t, map[string]string{
		"schema.config.yaml": "name: catalog\nkind: API\noutputs: {}\n",
		"src/catalog.schema.yaml": `name: catalog
kind: API
operationSets:
  - name: Catalog
    operations:
      - name: listTags
        typeRef: { name: string, isArray: true }
        required: true
        page: { defaultLimit: 50, maxLimit: 10 }
        httpMethod: GET
        restPath: tags
`,
	})
	_, err := LoadService(dir)
	if err == nil || !strings.Contains(err.Error(), "Catalog.listTags: @paginated defaultLimit 50 is more than its maxLimit 10") {
		t.Fatalf("LoadService = %v", err)
	}
}

// TestSortsAreCheckedInTheDataForms: a data form's sort argument meets the
// rules the TypeScript form's SortBy does (D60, amended), in YAML and in
// JSON: its page, its item's fields, its page's defaultSort, and no search,
// reference or Validate rule of its own.
func TestSortsAreCheckedInTheDataForms(t *testing.T) {
	schema := func(arguments, page string) string {
		return `name: catalog
kind: API
types:
  ItemView:
    name: ItemView
    role: EmbeddedStruct
    fields:
      - name: id
        typeRef: { name: string }
        required: true
      - name: name
        typeRef: { name: string }
        required: true
      - name: inStock
        typeRef: { name: boolean }
        required: true
operationSets:
  - name: Catalog
    operations:
      - name: listItems
        typeRef: { name: ItemView, isArray: true }
        required: true
        arguments:
` + arguments + page + `
        httpMethod: GET
        restPath: items
`
	}
	sort := func(fields string) string {
		return `          - name: sort
            typeRef: { name: string }
            isQuery: true
            sort: ` + fields + "\n"
	}
	for _, tc := range []struct {
		name, arguments, page, want string
	}{
		{"a defaultSort with a duplicate field", sort("[name, id]"), "        page: { defaultSort: \"name,-name\" }",
			"Catalog.listItems: @paginated defaultSort \"name,-name\" is one or more comma-separated field names"},
		{"a sort by a boolean", sort("[name, inStock]"), "        page: { defaultSort: name }",
			"Catalog.listItems: sort argument sort names ItemView.inStock, which holds boolean; a page is sorted by one text, number or time"},
		{"a defaultSort of another field", sort("[name]"), "        page: { defaultSort: -id }",
			"Catalog.listItems: @paginated defaultSort -id is not one of sort's values: name, -name"},
		{"a sort without a defaultSort", sort("[name]"), "        page: {}",
			"Catalog.listItems: sort argument sort needs @paginated's defaultSort, the order of a request that sends none"},
		{"a sort that is a search", sort("[name]") + "            search: true\n", "        page: { defaultSort: name }",
			"Catalog.listItems: sort argument sort is also a search (SearchQuery); a page's order and its search are two arguments"},
		{"a sort that refers to the items", sort("[name]") + "            references: { type: ItemView, options: listItems }\n", "        page: { defaultSort: name }",
			"Catalog.listItems: sort argument sort refers to ItemView (RefersTo); a sort's value names a field of its item"},
		{"a sort with Validate rules", sort("[name]") + "            validateMaxLength: 5\n            validatePattern: \"^-?name$\"\n", "        page: { defaultSort: name }",
			"Catalog.listItems: sort argument sort has Validate's maxLength, pattern; a sort's values are its fields, which the sort checks itself"},
	} {
		// Each form reads the same schema: YAML as written, and JSON
		// converted from it.
		for _, form := range []string{"yaml", "json"} {
			t.Run(tc.name+" in "+form, func(t *testing.T) {
				source := schema(tc.arguments, tc.page)
				if form == "json" {
					var doc any
					if err := yaml.Unmarshal([]byte(source), &doc); err != nil {
						t.Fatalf("read the YAML: %v", err)
					}
					data, err := json.Marshal(doc)
					if err != nil {
						t.Fatalf("write the JSON: %v", err)
					}
					source = string(data)
				}
				dir := writeService(t, map[string]string{
					"schema.config.yaml":         "name: catalog\nkind: API\noutputs: {}\n",
					"src/catalog.schema." + form: source,
				})
				_, err := LoadService(dir)
				if err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("LoadService = %v, want %q", err, tc.want)
				}
			})
		}
	}

	dir := writeService(t, map[string]string{
		"schema.config.yaml":      "name: catalog\nkind: API\noutputs: {}\n",
		"src/catalog.schema.yaml": schema(sort("[name, id]"), "        page: { defaultSort: \"-name,id\" }"),
	})
	loaded, err := LoadService(dir)
	if err != nil {
		t.Fatalf("a sort that verifies: %v", err)
	}
	op := loaded.OperationSets[0].Operations[0]
	if op.Page.DefaultSort != "-name,id" || ir.SortArgument(op) == nil || strings.Join(ir.SortArgument(op).Sort, ",") != "name,id" {
		t.Fatalf("loaded page %+v, sort %+v", op.Page, ir.SortArgument(op))
	}

	// An unpaged GET list with SortBy also verifies.
	unpagedDir := writeService(t, map[string]string{
		"schema.config.yaml":      "name: catalog\nkind: API\noutputs: {}\n",
		"src/catalog.schema.yaml": schema(sort("[name, id]"), ""),
	})
	unpagedLoaded, err := LoadService(unpagedDir)
	if err != nil {
		t.Fatalf("an unpaged sort that verifies: %v", err)
	}
	unpagedOp := unpagedLoaded.OperationSets[0].Operations[0]
	if unpagedOp.Page != nil || ir.SortArgument(unpagedOp) == nil || strings.Join(ir.SortArgument(unpagedOp).Sort, ",") != "name,id" {
		t.Fatalf("loaded unpaged page %+v, sort %+v", unpagedOp.Page, ir.SortArgument(unpagedOp))
	}
}
