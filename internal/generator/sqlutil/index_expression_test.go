package sqlutil

import (
	"reflect"
	"strings"
	"testing"
)

func TestParseIndexExpression(t *testing.T) {
	for text, want := range map[string]IndexExpression{
		"lower(name)":     {Columns: []string{"name"}, Calls: []IndexCall{{"lower", 1}}},
		"name_fold(Name)": {Columns: []string{"name"}, Calls: []IndexCall{{"name_fold", 1}}},
		"(CAST(label_id AS text) || ':' || lower(code))": {Columns: []string{"label_id", "code"}, Calls: []IndexCall{{"lower", 1}}},
		"data->>'kind'":                    {Columns: []string{"data"}},
		"data -> 'a' ->> -1":               {Columns: []string{"data"}},
		"coalesce(a, b, 'it''s :: \"x\"')": {Columns: []string{"a", "b"}, Calls: []IndexCall{{"coalesce", 3}}},
		"TRUE":                             {},
		"iif(true, false, 0.5)":            {Calls: []IndexCall{{"iif", 3}}},
		"now()":                            {Calls: []IndexCall{{"now", 0}}},
		" ( ( name ) ) ":                   {Columns: []string{"name"}, Alone: true},
		"cast(name as TEXT)":               {Columns: []string{"name"}},
		"substr(lower(a), 1, length(a))":   {Columns: []string{"a"}, Calls: []IndexCall{{"substr", 3}, {"lower", 1}, {"length", 1}}},
	} {
		got, err := ParseIndexExpression(text)
		if err != nil || !reflect.DeepEqual(*got, want) {
			t.Errorf("%s: %+v, %v; want %+v", text, got, err, want)
		}
	}
}

func TestParseIndexExpressionRefusals(t *testing.T) {
	for text, want := range map[string]string{
		"":                             "holds its end at character 1, where a value should stand",
		"name::text":                   "holds :: at character 5; a cast is written CAST(value AS text)",
		`title COLLATE "C"`:            `holds " at character 15`,
		"title COLLATE nocase":         "holds COLLATE at character 7, where it should end or go on with",
		"ARRAY[a, b]":                  "holds [ at character 6",
		"a + 1":                        "holds + at character 3; its operators are ||, -> and ->>",
		"a - 1":                        "holds - at character 3",
		"a -1":                         "holds -1 at character 3, where it should end or go on with",
		"a > 1":                        "holds > at character 3",
		"a = b":                        "holds = at character 3",
		"(SELECT max(a) FROM t)":       "holds max at character 9, where a value in parentheses has )",
		"article.title":                "holds a name with a dot at character 1",
		"public.fold(title)":           "holds a name with a dot at character 1",
		"CAST(a AS varchar)":           "holds a cast to varchar at character 11",
		"CAST(a, text)":                "holds , at character 7, where CAST has AS text",
		"lower(a":                      "holds its end at character 8, where lower has a comma or its end",
		"lower(a,)":                    "holds ) at character 9, where a value should stand",
		"lower(a))":                    "holds ) at character 9, where it should end",
		"'a":                           "holds a text with no end at character 1",
		"E'a\\n'":                      "holds 'a\\n' at character 2, where it should end or go on with",
		"a -- the name":                "holds a comment at character 3",
		"a /* the name */":             "holds a comment at character 3",
		"lower(a); DROP TABLE article": "holds ; at character 9",
		"01":                           "holds a number in another form at character 1",
		"1e5":                          "holds a number in another form at character 1",
		"näme":                         "holds ä at character 2",
		"$1":                           "holds $ at character 1",
		strings.Repeat("(", 40) + "a":  "nests parentheses more than 32 deep",
	} {
		if _, err := ParseIndexExpression(text); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", text, err, want)
		}
	}
}

// A rename changes the columns the expression reads, and nothing else that
// has their name: a function, a text, the type of a cast.
func TestRenameInIndexExpression(t *testing.T) {
	rename := func(column string) string { return map[string]string{"name": "label", "text": "body"}[column] }
	same := func(column string) string {
		if to := rename(column); to != "" {
			return to
		}
		return column
	}
	for text, want := range map[string]string{
		"lower(name)": "lower(label)",
		"name(name, 'name') || CAST(text AS text)": "name(label, 'name') || CAST(body AS text)",
		"lower(NAME) || other":                     "lower(label) || other",
		"to_tsvector('simple'::regconfig, name)":   "to_tsvector('simple'::regconfig, name)",
		"":                                         "",
	} {
		if got := RenameInIndexExpression(text, same); got != want {
			t.Errorf("%s: %s, want %s", text, got, want)
		}
	}
}

func TestExpressionKeyInstead(t *testing.T) {
	for _, tc := range []struct {
		fields     []string
		expression string
		data       bool
		want       string
	}{
		{[]string{"label"}, "lower(label)", false, `[{ fields: ["label"], expression: "lower(label)" }], which makes the same index`},
		{[]string{"label"}, "lower(label)", true, `[{"fields":["label"],"expression":"lower(label)"}], which makes the same index`},
		{[]string{"id"}, "TRUE", false, `[{ fields: [], expression: "TRUE" }], which makes the same index`},
		{[]string{"id"}, "TRUE", true, `[{"fields":[],"expression":"TRUE"}], which makes the same index`},
		{[]string{"deletedAt"}, "deleted_at", false, `is only a column, which the key "deletedAt" says already; leave the expression out`},
		{[]string{"id"}, "deleted_at", false, `is only a column; write the field it belongs to as the index's key, and leave the expression out`},
		{[]string{"body"}, "body::text", false, "can be none: it holds :: at character 5"},
	} {
		if got := ExpressionKeyInstead(tc.fields, tc.expression, tc.data); !strings.Contains(got, tc.want) {
			t.Errorf("%s: %s, want %q", tc.expression, got, tc.want)
		}
	}
}
