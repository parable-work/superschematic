package tsgen

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/checktest"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
)

// checksDriver judges each value with the generated validators.
const checksDriver = `import { readFileSync, writeFileSync } from 'node:fs';
import { validatePart, validateRow } from './validators';

type Judge = (value: never) => true | object;
const values = JSON.parse(readFileSync(process.env.CHECK_VALUES as string, 'utf8')) as never[];
const reported = (judge: Judge) =>
  values.map((value) => {
    const errors = judge(value);
    return errors === true ? [] : Object.entries(errors).flatMap(([key, list]) => (list as { validator: string }[]).map((error) => key + ': ' + error.validator)).sort();
  });
writeFileSync(process.env.CHECK_REPORT as string, JSON.stringify({ Row: reported(validateRow as Judge), Part: reported(validatePart as Judge) }));
`

// TestGeneratedChecksAnswerAsTheVectors runs the generated validators on
// each value of testdata/check_vectors.json with every check of it.
func TestGeneratedChecksAnswerAsTheVectors(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping generated-validator check in -short mode")
	}
	typesRoot, bunPath := buildTSPackages(t, []tsPackageCase{{name: checktest.Service, schema: checktest.Schema(t)}})
	if t.Failed() {
		return
	}
	compareChecks(t, bunPath, filepath.Join(typesRoot, checktest.Service))
}

func compareChecks(t *testing.T, bunPath, dir string) {
	t.Helper()
	values, report := filepath.Join(t.TempDir(), "values.json"), filepath.Join(t.TempDir(), "report.json")
	for path, text := range map[string]string{values: checktest.Values(t), filepath.Join(dir, "checks.driver.ts"): checksDriver} {
		if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	run := exec.Command(bunPath, "checks.driver.ts")
	run.Dir = dir
	run.Env = append(os.Environ(), "CHECK_VALUES="+values, "CHECK_REPORT="+report)
	if out, err := run.CombinedOutput(); err != nil {
		t.Fatalf("the driver failed: %v\n%s", err, out)
	}
	got, err := os.ReadFile(report)
	if err != nil {
		t.Fatal(err)
	}
	checktest.Compare(t, got)
}

// grantDriver judges values of a table's type, whose relations hold the
// related row, and of the input made of it.
const grantDriver = `import { validateGrant } from './validators';

const ada = { id: '7d9f2c1a-0b3e-4f55-8c1d-2e3f4a5b6c7d', email: 'ada@example.com' };
const ben = { id: '7d9f2c1a-0b3e-4f55-8c1d-2e3f4a5b6c7e', email: 'ben@example.com' };
const grant = { scope: 'personal', requester: ada, approver: ben, member: ada, createdFor: new Date('2025-06-01T00:00:00Z') };
for (const [say, change] of Object.entries({
  'as it should be': {},
  'approved by the one who asks': { approver: ada },
  'nobody approved it': { approver: null },
  'it ends first': { startsAt: new Date('2026-01-02T00:00:00Z'), endsAt: new Date('2026-01-01T00:00:00Z') },
  'one of three': { closedAt: new Date('2026-01-01T00:00:00Z') },
  'an end that is no time': { startsAt: new Date('2026-01-02T00:00:00Z'), endsAt: new Date('never') },
  'its note says nothing': { note: {} },
  'tags and a null, which its column stores as no value': { createdFor: new Date('2026-02-01T00:00:00Z'), tags: [], extra: null },
  'tags and more to say': { createdFor: new Date('2026-02-01T00:00:00Z'), tags: [], extra: 0 },
})) {
  console.log(say + ': ' + JSON.stringify(validateGrant({ ...grant, ...change } as never)));
}
`

// TestGeneratedChecksOfATable: a relation compares by the id of the row it
// holds, a check waits until each field it reads holds by itself, and the
// checks of a nested object stand under its field.
func TestGeneratedChecksOfATable(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping generated-validator check in -short mode")
	}
	schema, err := loader.LoadService(filepath.Join(fixturesDir, "fixture-checks-db"))
	if err != nil {
		t.Fatal(err)
	}
	typesRoot, bunPath := buildTSPackages(t, []tsPackageCase{{name: "fixture-checks-db", schema: schema}})
	if t.Failed() {
		return
	}
	dir := filepath.Join(typesRoot, "fixture-checks-db")
	if err := os.WriteFile(filepath.Join(dir, "grant.driver.ts"), []byte(grantDriver), 0o644); err != nil {
		t.Fatal(err)
	}
	run := exec.Command(bunPath, "grant.driver.ts")
	run.Dir = dir
	out, err := run.CombinedOutput()
	if err != nil {
		t.Fatalf("the driver failed: %v\n%s", err, out)
	}
	want := []string{
		`as it should be: true`,
		`approved by the one who asks: {"approver":[{"validator":"second_person","message":"Nobody approves their own access."}]}`,
		`nobody approved it: true`,
		`it ends first: {"endsAt":[{"validator":"window","message":"It has to end after it starts."}]}`,
		`one of three: {"closeReason":[{"validator":"closing","message":"Say why, when and who when you close it."}],"closedAt":[{"validator":"closing","message":"Say why, when and who when you close it."}],"closedByEmail":[{"validator":"closing","message":"Say why, when and who when you close it."}]}`,
		`an end that is no time: {"endsAt":[{"validator":"type","message":"expected a date-time string"}]}`,
		`its note says nothing: {"note":{"link":[{"validator":"said_or_linked","message":"Write a note or link one."}],"text":[{"validator":"said_or_linked","message":"Write a note or link one."}]}}`,
		`tags and a null, which its column stores as no value: true`,
		`tags and more to say: {"extra":[{"validator":"proof","message":"Choose one: a token, more to say, or tags."}],"tags":[{"validator":"proof","message":"Choose one: a token, more to say, or tags."}],"token":[{"validator":"proof","message":"Choose one: a token, more to say, or tags."}]}`,
	}
	got := strings.Split(strings.TrimSpace(string(out)), "\n")
	for i, line := range want {
		if i >= len(got) || got[i] != line {
			t.Errorf("line %d is\n  %s\nwant\n  %s", i, append(got, make([]string, len(want))...)[i], line)
		}
	}
}

// A package with no @check has no file that judges one.
func TestChecksFileOnlyWithChecks(t *testing.T) {
	schema := ir.NewSchema("plain", ir.SchemaKindGeneral)
	schema.Types["Plain"] = &ir.TypeDef{Name: "Plain", Role: ir.RoleEmbeddedStruct, Fields: []*ir.FieldDef{{Name: "label", TypeRef: ir.TypeRef{Name: "string"}}}}
	output, err := Generate(schema, Options{SchemaName: "plain"})
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := WriteTypes(output, dir); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "validators", "checks.ts")); !os.IsNotExist(err) {
		t.Errorf("validators/checks.ts of a package with no check: %v", err)
	}
}
