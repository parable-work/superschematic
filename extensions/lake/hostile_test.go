package lake

import (
	"strconv"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/rustutil"
	"github.com/parable-work/superschematic/internal/generator/tsutil"
)

// TestLakeFilesQuoteTheirPaths: a manifest path and a query endpoint that
// hold quotes, a backslash, line breaks, the line and paragraph separators,
// a backquote and a template substitution are each one TypeScript or Rust
// string literal, written by that language's quoting, on one line (#1223).
func TestLakeFilesQuoteTheirPaths(t *testing.T) {
	hostile := "/q\" sq' b\\ n\n r\r t\t ls\u2028 ps\u2029 cc*/ bt` tl${x}"
	manifest := Manifest{ProtocolVersion: "1", Service: "svc", QueryEndpoint: hostile + "/query"}
	cfg := Config{ManifestPath: hostile + "/manifest"}

	ts := string(renderTypeScriptLakeFile(manifest, cfg, "@superschematic/http"))
	rs := string(renderRustLakeFile(manifest, cfg))
	for _, want := range []string{
		"export const LAKE_MANIFEST_PATH = " + tsutil.QuoteDouble(cfg.ManifestPath) + ";\n",
		"export const LAKE_QUERY_PATH = " + tsutil.QuoteDouble(manifest.QueryEndpoint) + ";\n",
	} {
		if !strings.Contains(ts, want) {
			t.Errorf("the TypeScript lake file lacks %q:\n%s", want, ts)
		}
	}
	for _, want := range []string{
		"pub const LAKE_MANIFEST_PATH: &str = " + rustutil.Quote(cfg.ManifestPath) + ";\n",
		"pub const LAKE_QUERY_PATH: &str = " + rustutil.Quote(manifest.QueryEndpoint) + ";\n",
	} {
		if !strings.Contains(rs, want) {
			t.Errorf("the Rust lake file lacks %q:\n%s", want, rs)
		}
	}
	// Each literal stays on its line (a Rust string holds the separators
	// as they are, and a TypeScript one escapes them), and the TypeScript
	// one reads back as the path it was written from.
	if strings.ContainsAny(ts, "\r\u2028\u2029") || strings.Contains(rs, "\r") {
		t.Errorf("a lake file holds a raw line break:\n%q\n%q", ts, rs)
	}
	if got, err := strconv.Unquote(tsutil.QuoteDouble(cfg.ManifestPath)); err != nil || got != cfg.ManifestPath {
		t.Errorf("the TypeScript manifest path reads back as %q, %v", got, err)
	}
}
