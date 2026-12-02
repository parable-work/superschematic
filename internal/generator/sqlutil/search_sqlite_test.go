package sqlutil

import "testing"

func TestSearchTextFTSTable(t *testing.T) {
	if got := SearchTextFTSTable("product"); got != "product_search_fts" {
		t.Fatalf("SearchTextFTSTable(product) = %q", got)
	}
	if got := SearchTextFTSTable("lineItem"); got != "lineItem_search_fts" {
		t.Fatalf("SearchTextFTSTable(lineItem) = %q", got)
	}
}

func TestFTSTrigramQuery(t *testing.T) {
	cases := []struct {
		term string
		want string
		ok   bool
	}{
		{"", "", false},
		{"a", "", false},
		{"go", "", false},
		{"OR", "", false},
		{"%x", "", false},
		{"\U0001F528\U0001F528", "", false}, // 2 emoji code points
		{"\U0001F44D\U0001F3FD", "", false}, // thumbs-up + skin tone = 2 code points
		{"\u8D64\u3044", "", false},         // 2 CJK code points
		{"a\x00bc", "", false},              // NUL byte falls back to LIKE
		{"abc", `"abc"`, true},              // 3 ASCII chars
		{"AND", `"AND"`, true},              // FTS5 operator quoted
		{"50%", `"50%"`, true},              // LIKE wildcard literal
		{`a"b`, `"a""b"`, true},             // quote doubled
		{`"""`, `""""""""`, true},           // all quotes
		{"\U0001F528\U0001F528\U0001F528", "\"\U0001F528\U0001F528\U0001F528\"", true},
		{"\u8D64\u3044\u5E8A", "\"\u8D64\u3044\u5E8A\"", true},
	}
	for _, tc := range cases {
		got, ok := FTSTrigramQuery(tc.term)
		if ok != tc.ok || got != tc.want {
			t.Errorf("FTSTrigramQuery(%q) = (%q, %v), want (%q, %v)", tc.term, got, ok, tc.want, tc.ok)
		}
	}
}

func TestUnescapeLikePattern(t *testing.T) {
	cases := []struct {
		pattern string
		want    string
		ok      bool
	}{
		{"%anvil%", "anvil", true},
		{`%50\%%`, "50%", true},
		{`%a\_b%`, "a_b", true},
		{`%c:\\tools%`, `c:\tools`, true},
		{`%50\%\_off\\%`, `50%_off\`, true},
		{`%end\\%`, `end\`, true},
		{"%%", "", true},
		{`%\%%`, "%", true},
		{"%go%", "go", true},
		{"anvil", "", false},
		{"%foo", "", false},
		{`%foo\%`, "", false},
		{"%a%b%", "", false},
		{"%a_b%", "", false},
		{`%a\`, "", false},
	}
	for _, tc := range cases {
		got, ok := UnescapeLikePattern(tc.pattern)
		if ok != tc.ok || got != tc.want {
			t.Errorf("UnescapeLikePattern(%q) = (%q, %v), want (%q, %v)", tc.pattern, got, ok, tc.want, tc.ok)
		}
	}
}
