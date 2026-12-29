package sqlutil

import (
	"encoding/json"
	"testing"

	ir "github.com/parable-work/superschematic/ir"
)

// TestOrTakesWhatEitherCheckTakes: while a @check changes, the database takes a
// row that the check of either version takes, and no other. Where the
// conditions show that one of the two takes all that the other does, it is that
// one, so a check that gets wider needs one step and no look at the rows.
func TestOrTakesWhatEitherCheckTakes(t *testing.T) {
	columns := []string{"a", "b", "c", "d"}
	read := func(text string) (*RowCheck, string) {
		var def ir.CheckDef
		if err := json.Unmarshal([]byte(text), &def); err != nil {
			t.Fatal(err)
		}
		check := &RowCheck{When: def.When, Require: def.Require, Columns: map[string]RowCheckColumn{}}
		for _, column := range def.Reads() {
			check.Columns[column] = RowCheckColumn{Kind: ir.CheckWhole}
		}
		return check, Check{Row: check}.Expression(func(name string) string { return name })
	}
	holds := func(check *RowCheck, row int) bool {
		def := &ir.CheckDef{When: check.When, Require: check.Require, Kinds: map[string]ir.CheckKind{}}
		for column, how := range check.Columns {
			def.Kinds[column] = how.Kind
		}
		return def.Holds(func(field string) (any, bool) {
			for i, column := range columns {
				if column == field {
					return row >> i & 1, true
				}
			}
			return nil, false
		})
	}
	for _, tc := range []struct{ say, before, after, between string }{
		{"one more way", `{"require": {"anyOf": [{"a": 1}, {"b": 1}]}}`, `{"require": {"anyOf": [{"b": 1}, {"c": 1}, {"a": 1}]}}`, "after"},
		{"one way less", `{"require": {"anyOf": [{"a": 1}, {"b": 1}]}}`, `{"require": {"b": 1}}`, "before"},
		{"a way that asks more", `{"require": {"anyOf": [{"a": 1}, {"b": 1}]}}`, `{"require": {"anyOf": [{"a": 1, "c": 1}, {"b": 1}]}}`, "before"},
		{"one term less", `{"require": {"a": 1, "b": 1}}`, `{"require": {"a": 1}}`, "after"},
		{"of fewer rows", `{"when": {"a": 1}, "require": {"b": 1}}`, `{"when": {"a": 1, "c": 1}, "require": {"b": 1}}`, "after"},
		{"no longer of every row", `{"require": {"b": 1}}`, `{"when": {"c": 1}, "require": {"b": 1}}`, "after"},
		{"of every row", `{"when": {"c": 1}, "require": {"b": 1}}`, `{"require": {"b": 1}}`, "before"},
		{"another field", `{"require": {"a": 1}}`, `{"require": {"b": 1}}`, "(a = 1 OR b = 1)"},
		{"one of two other fields", `{"require": {"a": 1}}`, `{"require": {"anyOf": [{"b": 1}, {"c": 1}]}}`, "(a = 1 OR b = 1 OR c = 1)"},
		{"ways inside a way", `{"require": {"anyOf": [{"anyOf": [{"a": 1}, {"b": 1}]}, {"c": 1}]}}`, `{"require": {"anyOf": [{"a": 1}, {"b": 1}]}}`, "before"},
		{"a way beside a term", `{"require": {"a": 1, "anyOf": [{"b": 1}, {"c": 1}]}}`, `{"require": {"b": 1}}`, "((a = 1 AND (b = 1 OR c = 1)) OR b = 1)"},
		{"of other rows", `{"when": {"a": 1}, "require": {"b": 1}}`, `{"when": {"c": 1}, "require": {"b": 1}}`, "NOT (a = 1 AND c = 1) OR ((b = 1 OR b = 1))"},
		{"of other rows something else", `{"when": {"a": 1}, "require": {"b": 1}}`, `{"when": {"c": 1}, "require": {"d": 1}}`, "NOT (a = 1 AND c = 1) OR ((b = 1 OR d = 1))"},
	} {
		before, beforeText := read(tc.before)
		after, afterText := read(tc.after)
		want := map[string]string{"before": beforeText, "after": afterText}[tc.between]
		if want == "" {
			want = tc.between
		}
		never := func(string) bool { return false }
		between, back := before.Or(after, never), after.Or(before, never)
		// A plan that is made again between the phases finds the same check.
		for _, check := range []*RowCheck{between, between.Or(after, never), before.Or(between, never)} {
			if got := (Check{Row: check}).Expression(func(name string) string { return name }); got != want {
				t.Errorf("%s: between %s and %s stands\n%s, want\n%s", tc.say, beforeText, afterText, got, want)
			}
		}
		for row := range 1 << len(columns) {
			if either := holds(before, row) || holds(after, row); holds(between, row) != either || holds(back, row) != either {
				t.Errorf("%s: of the row %04b one version says %v, and the check between them something else", tc.say, row, either)
			}
		}
	}
}
