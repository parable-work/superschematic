package tsgen

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/parable-work/superschematic/loader"
)

// TestPlTsAudienceReadsAgree holds a projection's repository and declared
// queries that mark :audience to the rows the table's own repository reads,
// for each kind of caller (#1360): on tables with public rows, with share
// links, with both and with neither. TestPlTsAudienceTruthTable (tsrestgen)
// holds the table's repository to the contract. Queries are Postgres's.
func TestPlTsAudienceReadsAgree(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping compile check in -short mode")
	}
	if os.Getenv("SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL") == "" {
		t.Skip("set SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL to run the TypeScript repositories against Postgres")
	}
	const fixture = "fixture-audience-queries-db"
	for _, options := range []struct {
		name          string
		public, links bool
	}{{"neither", false, false}, {"public", true, false}, {"links", false, true}, {"both", true, true}} {
		t.Run(options.name, func(t *testing.T) {
			schema, err := loader.LoadService(filepath.Join(fixturesDir, fixture))
			if err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{"Folder", "Document"} {
				schema.Types[name].Audience.Public = options.public
				if options.links {
					schema.Types[name].Audience.Links = "ShareLink"
				}
			}
			root, bun := buildTSPackages(t, []tsPackageCase{{name: fixture, schema: schema}})
			dir := filepath.Join(root, fixture)
			files := map[string]string{"create.sql": createSQLOf(t, schema, fixture)}
			for _, name := range []string{"harness.ts", "pl_ts_audience_reads.test.ts"} {
				source, err := ormTests.ReadFile("testdata/orm/" + name)
				if err != nil {
					t.Fatal(err)
				}
				files[name] = string(source)
			}
			for name, text := range files {
				if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			run := exec.Command(bun, "test", "./pl_ts_audience_reads.test.ts", "--timeout=120000")
			run.Dir = dir
			flag := map[bool]string{true: "1", false: "0"}
			run.Env = append(os.Environ(), "PUBLIC="+flag[options.public], "LINKS="+flag[options.links])
			if out, err := run.CombinedOutput(); err != nil {
				t.Fatalf("the reads disagree: %v\n%s", err, out)
			}
		})
	}
}
