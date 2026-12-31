package rustgen

import (
	_ "embed"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/loader"
)

//go:embed testdata/orm/links.rs
var linksTest string

// TestLinksOnSQLiteAndPostgres generates the Rust types of fixture-links-db
// with both dialects' repositories and runs one script through each, over the
// DDL the build writes for it: a write that names nothing is refused, the
// fields that a link holds equal on both rows cannot part, a merge moves both
// sides of them or is refused before it writes, and a delete does what onDelete
// says.
//
// It needs cargo and the Postgres at
// SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL, which it skips without, and runs
// outside -short.
func TestLinksOnSQLiteAndPostgres(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the repositories' links in -short mode")
	}
	if os.Getenv("SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL") == "" {
		t.Skip("set SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL to run the repositories' links on SQLite and on Postgres")
	}
	cargo, err := exec.LookPath("cargo")
	if err != nil {
		t.Skip("cargo not found, skipping the repositories' links")
	}
	out := string(runRepositoriesOnBoth(t, cargo, "fixture-links-db", "links", linksTest))
	for _, dialect := range []string{"SQLite", "Postgres"} {
		if !strings.Contains(out, "the script ran on "+dialect) {
			t.Fatalf("the script did not run on %s:\n%s", dialect, out)
		}
	}
}

// TestAPlainIDIsAsRequiredAsItsField: a struct holds a plain ID that a foreign
// key holds (ForeignKey) as it holds any value, and no Option where the field
// is required, as a relation's row is, which a read may leave out.
func TestAPlainIDIsAsRequiredAsItsField(t *testing.T) {
	schema, err := loader.LoadService(filepath.Join(fixturesDir, "fixture-links-db"))
	if err != nil {
		t.Fatal(err)
	}
	output, err := Generate(schema, Options{SchemaName: "fixture-links-db", Clock: codegen.FixedClock(time.Unix(0, 0).UTC())})
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := WriteTypes(output, dir); err != nil {
		t.Fatal(err)
	}
	types, err := os.ReadFile(filepath.Join(dir, "src", "types.rs"))
	if err != nil {
		t.Fatal(err)
	}
	_, comment, _ := strings.Cut(string(types), "pub struct Comment {")
	comment, _, _ = strings.Cut(comment, "\n}")
	for _, line := range []string{"pub author: IdentityUserID,", "pub reply_to: Option<IdentityUUID>,", "pub reviewer: Option<ContactEmail>,"} {
		if !strings.Contains(comment, line) {
			t.Errorf("the struct lacks %q:\n%s", line, comment)
		}
	}
	if !strings.Contains(comment, "Option<Box<Photo>>") && !strings.Contains(comment, "photo: Option<") {
		t.Errorf("the photo a read may leave out is no Option:\n%s", comment)
	}
}
