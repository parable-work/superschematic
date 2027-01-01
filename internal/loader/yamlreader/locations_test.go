package yamlreader

import (
	"maps"
	"testing"
)

func TestReadLocations(t *testing.T) {
	for _, tc := range []struct {
		name string
		src  string
		want map[string][2]int
	}{
		{"standalone", `# Display label.
role: EmbeddedStruct
name: Label
fields:
  - typeRef: {name: string}
    name: text
`, map[string][2]int{"Label": {3, 1}, "Label.text": {6, 5}}},
		{"document", `types:
  Item:
    name: Item
    role: EmbeddedStruct
    fields:
      - name: title
        typeRef: {name: string}
operationSets:
  - name: Catalog
    operations:
      - typeRef: {name: Item}
        name: list
        httpMethod: GET
enums:
  Status:
    name: Status
    values:
      - name: Active
`, map[string][2]int{
			"Item": {2, 3}, "Item.title": {6, 9},
			"Catalog": {9, 5}, "Catalog.list": {12, 9},
			"Status": {15, 3}, "Status.Active": {18, 9},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := make(map[string][2]int)
			_, err := readWithLocations([]byte(tc.src), "input.schema.yaml", nil, func(path string, line, col int) {
				got[path] = [2]int{line, col}
			})
			if err != nil {
				t.Fatal(err)
			}
			if !maps.Equal(got, tc.want) {
				t.Errorf("locations = %v, want %v", got, tc.want)
			}
		})
	}
}
