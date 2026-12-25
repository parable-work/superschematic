package tsrestgen

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/sqlgen"
	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	"github.com/parable-work/superschematic/internal/loader/erasure"
	"github.com/parable-work/superschematic/internal/pgtest"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
	"github.com/parable-work/superschematic/registry"
)

// TestPlTsErasesInvitations runs the TypeScript erasure executor over
// fixture-share-db with its people an @erasureRoot (#926): the invitations a
// person accepted and those to the address they sign in with go, by the two
// ways the plan reaches the one table, with the mentions of them (#1360,
// #1348). The executor's store is Postgres's.
func TestPlTsErasesInvitations(t *testing.T) {
	dsn := os.Getenv("SUPERSCHEMATIC_RULES_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set SUPERSCHEMATIC_RULES_TEST_DATABASE_URL to run on Postgres")
	}
	bun, err := exec.LookPath("bun")
	if err != nil {
		t.Skip("bun is not installed")
	}
	schema, err := loader.LoadService(filepath.Join(fixturesDir, plTsShareDB), loader.WithRegistry(registry.New(naming.Default())))
	if err != nil {
		t.Fatal(err)
	}
	schema.Types["Person"].ErasureRoot = &ir.ErasureRootDef{Approval: "required"}
	for name, part := range map[string]string{"ErasureRequest": ir.ErasurePartRequests, "ErasureManifest": ir.ErasurePartManifests, "ErasureLease": ir.ErasurePartServingLeases} {
		schema.Types[name] = &ir.TypeDef{Name: name, Role: ir.RoleDBTable, Erasure: &ir.ErasureDef{Part: part}}
	}
	schema.Types["ErasureWork"] = &ir.TypeDef{Name: "ErasureWork", Role: ir.RoleEmbeddedStruct, Queue: &ir.QueueDef{}, Erasure: &ir.ErasureDef{Part: ir.ErasurePartWork}}
	erasure.Expand(schema)
	if err := erasure.BuildGraphs(schema); err != nil {
		t.Fatal(err)
	}
	erased, err := sqlutil.ErasureOf(schema, []*ir.ErasureOperation{{Op: ir.ErasureOpSubmit, Database: schema.Name, Root: "Person"}})
	if err != nil {
		t.Fatal(err)
	}
	var plan []string
	invitations := 0
	for _, table := range erased.Roots[0].Tables {
		plan = append(plan, ErasureTableLiteral(table))
		if table.Type == "Invitation" {
			invitations++
		}
	}
	if invitations != 2 {
		t.Fatalf("the plan reaches the invitations %d times, want twice", invitations)
	}
	dir := t.TempDir()
	module := fmt.Sprintf("export const tables = { requests: %q, manifests: %q, servingLeases: %q };\nexport const plan = [\n%s\n];\n",
		erased.Requests, erased.Manifests, erased.ServingLeases, strings.Join(plan, ",\n"))
	if err := os.WriteFile(filepath.Join(dir, "plan.ts"), []byte(module), 0o644); err != nil {
		t.Fatal(err)
	}
	ddl, err := sqlgen.Generate(schema, sqlgen.Options{SchemaName: plTsShareDB})
	if err != nil {
		t.Fatal(err)
	}
	if err := sqlgen.WriteDDL(ddl, dir); err != nil {
		t.Fatal(err)
	}
	pgtest.WriteCreateSQL(t, filepath.Join(dir, "create.sql"), filepath.Join(dir, "postgres.sql"))
	runtime, err := filepath.Abs("../../../runtime/http/typescript")
	if err != nil {
		t.Fatal(err)
	}
	test, err := filepath.Abs("testdata/pl_ts_erasure_runtime.test.ts")
	if err != nil {
		t.Fatal(err)
	}
	run := exec.Command(bun, "test", test, "--timeout=120000")
	run.Dir = runtime
	run.Env = append(os.Environ(), "FIXTURES="+dir, "RUNTIME="+runtime, "ERASURE_DATABASE_URL="+dsn)
	if out, err := run.CombinedOutput(); err != nil {
		t.Fatalf("pl_ts_erasure_runtime.test.ts failed: %v\n%s", err, out)
	}
}
