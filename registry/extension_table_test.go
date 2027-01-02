package registry

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

func TestExtensionTableOrder(t *testing.T) {
	var limit int
	var labels []string
	d := ExtensionTable{Name: "sample"}
	d.PositiveInt("limit", &limit)
	d.Strings("labels", &labels, func(labels []string) error {
		if len(labels) == 0 {
			return fmt.Errorf("at least one label is required")
		}
		return nil
	})
	for _, tc := range []struct {
		input map[string]any
		want  string
	}{
		{map[string]any{"zzz": false, "aaa": true, "limit": 0}, `[extension.sample] unknown key "aaa" (known: limit, labels)`},
		{map[string]any{"limit": 0, "labels": []any{"one", 42}, "zzz": 0}, "[extension.sample] labels[1] must be a string, got int"},
		{map[string]any{"limit": 0, "labels": []string{}}, "at least one label is required"},
	} {
		if err := d.Decode(tc.input); err == nil || err.Error() != tc.want {
			t.Errorf("Decode(%v) returned %v, want %s", tc.input, err, tc.want)
		}
	}
}

func TestExtensionTableValues(t *testing.T) {
	var a, b string
	var names []string
	enabled := true
	raw := []string{"one", "two"}
	d := ExtensionTable{Name: "sample"}
	d.String("raw", &a)
	d.TrimmedString("trim", &b)
	d.Strings("names", &names)
	d.Bool("enabled", &enabled)
	if err := d.Decode(map[string]any{"raw": " a ", "trim": " b ", "names": raw}); err != nil {
		t.Fatal(err)
	}
	raw[1] = "changed"
	if a != " a " || b != "b" || !enabled || !slices.Equal(names, []string{"one", "two"}) {
		t.Fatalf("values %q, %q, %v, %q", a, b, enabled, names)
	}
	if err := d.Decode(map[string]any{"enabled": false, "names": []any{"three"}}); err != nil || enabled || !slices.Equal(names, []string{"three"}) {
		t.Fatalf("decoded %v, %q, %v", enabled, names, err)
	}
}

func TestExtensionTableIntegers(t *testing.T) {
	var limit, offset int
	d := ExtensionTable{Name: "sample"}
	d.PositiveInt("limit", &limit)
	d.NonNegativeInt("offset", &offset)
	for _, v := range []any{2, int64(2), float64(2)} {
		if err := d.Decode(map[string]any{"limit": v, "offset": 0}); err != nil || limit != 2 || offset != 0 {
			t.Fatalf("input %T(%v) returned %d, %d, %v", v, v, limit, offset, err)
		}
	}
	for _, tc := range []struct {
		key  string
		val  any
		want string
	}{
		{"limit", 0, "positive"},
		{"offset", -1, "non-negative"},
		{"limit", 1.5, "integer, got 1.5"},
		{"offset", "1", "integer, got string"},
	} {
		if err := d.Decode(map[string]any{tc.key: tc.val}); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s = %v yielded %v, want %q", tc.key, tc.val, err, tc.want)
		}
	}
}
