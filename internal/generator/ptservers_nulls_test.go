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

// TestPtServersRustNullsStayApart compiles and runs the Rust types of two
// APIs whose behavior operations take a parameter null is a value of
// (#1360): Tree's parent, and Calendar's timeZone and hours, any JSON. Absent,
// null and a value are written as they were read, by both parsers, and a
// value is still held to its rules.
func TestPtServersRustNullsStayApart(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the generated Rust types in -short mode")
	}
	if _, err := exec.LookPath("cargo"); err != nil {
		t.Skip("cargo not found, skipping the generated Rust types")
	}
	for api, test := range map[string]struct{ db, source string }{
		"fixture-pt-servers-api": {"fixture-pt-servers-db", ptServersNulls},
		"fixture-calendar-api":   {"fixture-calendar-db", ptServersNullsCalendar},
	} {
		t.Run(api, func(t *testing.T) {
			outputRoot := testpaths.TempDir(t)
			batchOpRun(t, test.db, api, outputRoot, func(_, config *schemaconfig.SchemaConfig) {
				config.Outputs["api"] = map[string]any{"enabled": true, "language": APILanguageRust}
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
