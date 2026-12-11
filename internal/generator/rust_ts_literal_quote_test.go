package generator

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/rustutil"
	"github.com/parable-work/superschematic/internal/generator/tsutil"
)

// Go's strconv.Quote writes Go: \a, \v, \x7f,   and \U0001xxxx escapes
// that Rust refuses to compile (it reads \u{…} alone) and that JavaScript
// reads as other text (\a is "a"). A string a schema supplies, a default,
// a union tag, an enum value or a key, reaches the generated Rust and
// TypeScript through rustutil.Quote and tsutil.QuoteDouble instead, which
// write the same literal as strconv.Quote for printable text.
func TestRustAndTypeScriptLiteralsAreNotGoQuoted(t *testing.T) {
	for _, plain := range []string{"", "draft", `a "quoted" \ path`, "line\nnext\ttab", "café ünïcode"} {
		if got, want := rustutil.Quote(plain), strconv.Quote(plain); got != want {
			t.Errorf("rustutil.Quote(%q) = %s, want strconv.Quote's %s", plain, got, want)
		}
		if got, want := tsutil.QuoteDouble(plain), strconv.Quote(plain); got != want {
			t.Errorf("tsutil.QuoteDouble(%q) = %s, want strconv.Quote's %s", plain, got, want)
		}
	}
	tricky := "bell\a nbsp  zwsp​"
	if got, want := rustutil.Quote(tricky), "\"bell\\u{7} nbsp  zwsp​\""; got != want {
		t.Errorf("rustutil.Quote(%q) = %s, want %s", tricky, got, want)
	}
	if got, want := tsutil.QuoteDouble(tricky), "\"bell\\u0007 nbsp  zwsp​\""; got != want {
		t.Errorf("tsutil.QuoteDouble(%q) = %s, want %s", tricky, got, want)
	}

	// The packages that write only Rust quote no literal with strconv.
	for _, dir := range []string{"rustgen", "rustrestgen", "rustsdkgen"} {
		files, err := filepath.Glob(filepath.Join(dir, "*.go"))
		if err != nil {
			t.Fatal(err)
		}
		for _, file := range files {
			if strings.HasSuffix(file, "_test.go") {
				continue
			}
			data, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			for i, line := range strings.Split(string(data), "\n") {
				if strings.Contains(line, "strconv.Quote(") {
					t.Errorf("%s:%d quotes with strconv.Quote; write a Rust literal with rustutil.Quote", file, i+1)
				}
			}
		}
	}
}
