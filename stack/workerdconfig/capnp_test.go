package workerdconfig

import "testing"

// TestCapnpQuote: a backslash, a double quote and every ASCII control
// character are escaped as Cap'n Proto reads them, never with \u, which its
// parser refuses, and anything else is written as it is (#1223).
func TestCapnpQuote(t *testing.T) {
	for in, want := range map[string]string{
		"plain":                     `"plain"`,
		`q" b\`:                     `"q\" b\\"`,
		"n\n r\r t\t":               `"n\n r\r t\t"`,
		"nul\x00 esc\x1b del\x7f":   `"nul\x00 esc\x1b del\x7f"`,
		"ls  ps  é":                 "\"ls  ps  é\"",
		`<b>&amp; ${x} ` + "`" + ``: "\"<b>&amp; ${x} `\"",
		`{"json": "a\"b"}`:          `"{\"json\": \"a\\\"b\"}"`,
	} {
		if got := CapnpQuote(in); got != want {
			t.Errorf("CapnpQuote(%q) = %s, want %s", in, got, want)
		}
	}
}
