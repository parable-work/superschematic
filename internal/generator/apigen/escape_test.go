package apigen

import "testing"

// TestQueryDefaultLiteralRefusesCode (#1223): an int, float or bool query
// parameter default is written as the literal it is, and one that is no
// number or boolean of its kind is refused rather than written as code.
func TestQueryDefaultLiteralRefusesCode(t *testing.T) {
	for _, c := range []struct {
		kind, value string
		ok          bool
	}{
		{"int", "10", true},
		{"int", "-3", true},
		{"int", "1); panic(\"x\"", false},
		{"int", "0x10", false},
		{"float", "2.5", true},
		{"float", "-1e3", true},
		{"float", "NaN", false},
		{"float", "Inf", false},
		{"bool", "true", true},
		{"bool", "false", true},
		{"bool", "true || panic", false},
		{"bool", "1", false},
	} {
		got, err := goDefaultLiteral(c.kind, &c.value)
		if c.ok && (err != nil || got != c.value) {
			t.Errorf("goDefaultLiteral(%s, %q) = %q, %v; want the value", c.kind, c.value, got, err)
		}
		if !c.ok && err == nil {
			t.Errorf("goDefaultLiteral(%s, %q) = %q; want a refusal", c.kind, c.value, got)
		}
	}
}

// TestTemplateTextHelpers: goQuote and commentText read a string or the
// string a *string points to.
func TestTemplateTextHelpers(t *testing.T) {
	text := "a \"b\"\nc"
	if got := goQuote(&text); got != `"a \"b\"\nc"` {
		t.Errorf("goQuote = %s", got)
	}
	if got := commentText(text); got != `a "b" c` {
		t.Errorf("commentText = %q", got)
	}
	if got := goQuote((*string)(nil)); got != `""` {
		t.Errorf("goQuote(nil) = %s", got)
	}
}
