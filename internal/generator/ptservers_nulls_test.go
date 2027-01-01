package generator

import (
	_ "embed"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/loader/schemaconfig"
	"github.com/parable-work/superschematic/internal/testpaths"
)

//go:embed testdata/pt_servers_nulls.rs
var ptServersNulls string

//go:embed testdata/pt_servers_nulls_calendar.rs
var ptServersNullsCalendar string

//go:embed testdata/pt_servers_nulls_pool.rs
var ptServersNullsPool string

//go:embed testdata/pt_servers_nulls_webhook.rs
var ptServersNullsWebhook string

//go:embed testdata/pt_servers_nulls_update.rs
var ptServersNullsUpdate string

// TestPtServersRustNullsStayApart compiles and runs the Rust types of five
// APIs whose bodies hold a member null is a value of (#1360, #1260): Tree's
// parent, Calendar's timeZone and hours, any JSON, a member of Pool's match,
// a webhook endpoint's description, and the columns an update clears, of
// every kind. Absent, null and a value are written as they were read, by
// both parsers, and a value is still held to its rules.
func TestPtServersRustNullsStayApart(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the generated Rust types in -short mode")
	}
	if _, err := exec.LookPath("cargo"); err != nil {
		t.Skip("cargo not found, skipping the generated Rust types")
	}
	for api, test := range map[string]struct{ db, source string }{
		"fixture-pt-servers-api":        {"fixture-pt-servers-db", ptServersNulls},
		"fixture-calendar-api":          {"fixture-calendar-db", ptServersNullsCalendar},
		"fixture-pool-api":              {"fixture-pool-db", ptServersNullsPool},
		"fixture-webhook-endpoints-api": {"fixture-webhook-endpoints-db", ptServersNullsWebhook},
		"fixture-nulls-api":             {"fixture-nulls-db", ptServersNullsUpdate},
	} {
		t.Run(api, func(t *testing.T) {
			outputRoot := testpaths.TempDir(t)
			runServed(t, outputRoot, test.db, api, func(_, config *schemaconfig.SchemaConfig) {
				// Webhook endpoints are sent the API's MCP events.
				config.Outputs["api"] = map[string]any{"enabled": true, "language": APILanguageRust, "mcp": api == "fixture-webhook-endpoints-api"}
				config.Outputs["types"] = map[string]any{"rust": map[string]any{"enabled": true}}
				delete(config.Outputs, "sdk")
			})
			crate := filepath.Join(outputRoot, "types", "rust", api)
			manifest, err := os.ReadFile(filepath.Join(crate, "Cargo.toml"))
			if err != nil {
				t.Fatal(err)
			}
			library := strings.ReplaceAll(naming.Default().RustTypesCrate(api), "-", "_")
			ptRoutesWrite(t, crate, map[string]string{
				"Cargo.toml":     string(manifest) + "\n[dev-dependencies]\nserde_json = \"1\"\n\n[workspace]\n",
				"tests/nulls.rs": strings.ReplaceAll(test.source, "types_crate", library),
			})
			target := os.Getenv("CARGO_TARGET_DIR")
			if target == "" {
				target = filepath.Join(outputRoot, "target")
			}
			env := []string{"CARGO_TARGET_DIR=" + target}
			ptServersCommand(t, crate, env, "cargo", "clippy", "--quiet", "--all-targets", "--", "-D", "warnings")
			ptServersCommand(t, crate, env, "cargo", "test", "--quiet")
		})
	}
}

// TestPtServersRustHostsFilterWrites: a Rust server's behavior routes give
// the core both of a caller's filters, on either database. With the read
// filter alone, a Tree's move and copy were refused as internal (#1360).
func TestPtServersRustHostsFilterWrites(t *testing.T) {
	for _, dialect := range []string{"postgres", "sqlite"} {
		api := APIDir(buildServed(t, "fixture-pt-servers-db", "fixture-pt-servers-api", dialect, APILanguageRust, ""), "fixture-pt-servers-api")
		source, err := os.ReadFile(filepath.Join(api, "src", "behaviors.rs"))
		if err != nil {
			t.Fatal(err)
		}
		reads, writes := strings.Count(string(source), ".with_read_filter("), strings.Count(string(source), ".with_write_filter(")
		if reads != 1 || writes != reads {
			t.Errorf("%s: behaviors.rs sets %d read filters and %d write filters, want one of each", dialect, reads, writes)
		}
	}
}
