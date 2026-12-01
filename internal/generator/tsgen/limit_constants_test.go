package tsgen

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/loader"
	ir "github.com/parable-work/superschematic/ir"
)

// limitsOn is a naming file with typescript.limit_constants = "on".
var limitsOn = naming.Naming{TypeScript: naming.TypeScriptConfig{LimitConstants: naming.TypeScriptOn}}

// limitSchemas loads fixture-db and fixture-api, which imports Tenant from
// it, and gives Tenant's fields Validate<> limits, as typegen's test of the
// Go constants does: name's maxLength is looser than its scalar's and its
// minLength tighter, email's is the only one, and seatCount has a
// fractional maximum. listTenants gets a number and a text argument with
// bounds beside its list bounds.
func limitSchemas(t *testing.T) (db, api *ir.Schema) {
	t.Helper()
	db, err := loader.LoadService(filepath.Join(fixturesDir, "fixture-db"))
	if err != nil {
		t.Fatal(err)
	}
	api, err = loader.LoadService(filepath.Join(fixturesDir, "fixture-api"))
	if err != nil {
		t.Fatal(err)
	}
	intp := func(v int) *int { return &v }
	floatp := func(v float64) *float64 { return &v }
	for _, field := range db.Types["Tenant"].Fields {
		switch field.Name {
		case "name":
			field.ValidateMaxLength, field.ValidateMinLength = intp(100000), intp(3)
		case "email":
			field.ValidateMaxLength = intp(64)
		case "seatCount":
			field.ValidateMin, field.ValidateMax = floatp(1), floatp(2.5)
		}
	}
	// fixture-api names Tenant only in @source; an import of it gives the
	// alias.
	api.Imports = append(api.Imports, ir.Import{Package: "@schemas/fixture-db", Types: []string{"Tenant"}})
	for _, set := range api.OperationSets {
		if set.Name != "TenantQueries" {
			continue
		}
		for _, op := range set.Operations {
			if op.Name != "listTenants" {
				continue
			}
			op.Arguments = append(op.Arguments,
				&ir.ArgumentDef{Name: "limit", TypeRef: ir.TypeRef{Name: "number"}, IsQuery: true, ValueRules: ir.ValueRules{ValidateMin: floatp(1), ValidateMax: floatp(1000)}},
				&ir.ArgumentDef{Name: "search", TypeRef: ir.TypeRef{Name: "string"}, IsQuery: true, ValueRules: ir.ValueRules{ValidateMaxLength: intp(64)}},
				&ir.ArgumentDef{Name: "cursor", TypeRef: ir.TypeRef{Name: "string"}, IsQuery: true},
			)
			return db, api
		}
	}
	t.Fatal("fixture-api has no TenantQueries.listTenants")
	return nil, nil
}

// TestLimitConstantsHoldTheDeclaredBounds: with typescript.limit_constants
// = "on", types/types.ts holds each type's declared limits at their
// effective bounds, the importing package aliases them, and each operation
// whose arguments declare limits has its own constant. Without the key the
// types hold no limit constant, though the fields declare limits.
func TestLimitConstantsHoldTheDeclaredBounds(t *testing.T) {
	db, api := limitSchemas(t)
	scalar := db.Scalars["Identity.Name"]
	if scalar == nil || scalar.MaxLength == 0 || scalar.MaxLength >= 100000 {
		t.Fatalf("Identity.Name has no maxLength to merge with: %+v", scalar)
	}
	offDB, _ := writePackage(t, db, "fixture-db", nil, naming.Naming{})
	offAPI, _ := writePackage(t, api, "fixture-api", map[string]*ir.Schema{"fixture-db": db}, naming.Naming{})
	for name, source := range map[string]string{"fixture-db": offDB("types/types.ts"), "fixture-api": offAPI("types/types.ts")} {
		if strings.Contains(source, "Limits") {
			t.Errorf("%s types/types.ts holds a limit constant with the option off:\n%s", name, source)
		}
	}
	readDB, _ := writePackage(t, db, "fixture-db", nil, limitsOn)
	readAPI, _ := writePackage(t, api, "fixture-api", map[string]*ir.Schema{"fixture-db": db}, limitsOn)

	dbTypes := readDB("types/types.ts")
	for _, want := range []string{
		"export interface FieldLimits {\n  readonly minLength?: number;\n  readonly maxLength?: number;\n  readonly min?: number;\n  readonly max?: number;\n  readonly listMin?: number;\n  readonly listMax?: number;\n}",
		// name's maxLength is its scalar's, the tighter one; email and
		// seatCount hold their own.
		fmt.Sprintf("export const TenantLimits = {\n  name: { minLength: 3, maxLength: %d },\n  email: { maxLength: 64 },\n  seatCount: { min: 1, max: 2.5 },\n} as const satisfies { readonly [K in keyof Tenant]?: FieldLimits };", scalar.MaxLength),
	} {
		if !strings.Contains(dbTypes, want) {
			t.Errorf("fixture-db types/types.ts lacks:\n%s\ngot:\n%s", want, dbTypes)
		}
	}
	// A type without a declared limit has no constant: TenantUser's name
	// takes its bound from its scalar alone.
	if strings.Contains(dbTypes, "TenantUserLimits") || strings.Count(dbTypes, "Limits = {") != 1 {
		t.Errorf("fixture-db types/types.ts holds a constant for a type that declares no limit:\n%s", dbTypes)
	}
	if strings.Contains(dbTypes, "ArgumentLimits") {
		t.Errorf("fixture-db declares no operation, yet has argument limits:\n%s", dbTypes)
	}

	apiTypes := readAPI("types/types.ts")
	for _, want := range []string{
		"export interface FieldLimits {",
		"export type Tenant = fixturedb.Tenant;\nexport const TenantLimits = fixturedb.TenantLimits;",
		// The constant is named from the router's handler stem,
		// TenantListTenants. cursor declares no limit and has no entry.
		"export const TenantListTenantsArgumentLimits = {\n  ids: { listMin: 1, listMax: 100 },\n  statuses: { listMin: 0, listMax: 10 },\n  limit: { min: 1, max: 1000 },\n  search: { maxLength: 64 },\n} as const satisfies { readonly [argument: string]: FieldLimits };",
	} {
		if !strings.Contains(apiTypes, want) {
			t.Errorf("fixture-api types/types.ts lacks:\n%s\ngot:\n%s", want, apiTypes)
		}
	}
	if index := readAPI("types/index.ts"); !strings.Contains(index, "export * from './types';") {
		t.Errorf("fixture-api types/index.ts does not export the constants:\n%s", index)
	}
}

// TestArgumentLimitsAloneWriteTheTypesModule: a schema whose only
// declarations are operations still gets types/types.ts, for the limits of
// their arguments, and types/index.ts exports it.
func TestArgumentLimitsAloneWriteTheTypesModule(t *testing.T) {
	maxValue := 50.0
	schema := ir.NewSchema("pager", ir.SchemaKindGeneral)
	schema.OperationSets = []*ir.OperationSet{{Name: "ReportQueries", Operations: []*ir.FieldDef{{
		Name:      "roster",
		TypeRef:   ir.TypeRef{Name: "string"},
		Arguments: []*ir.ArgumentDef{{Name: "limit", TypeRef: ir.TypeRef{Name: "number"}, ValueRules: ir.ValueRules{ValidateMax: &maxValue}}},
	}}}}
	_, exists := writePackage(t, schema, "pager", nil, naming.Naming{})
	if exists("types/types.ts") {
		t.Fatal("a schema without a type has types/types.ts with the option off")
	}
	read, _ := writePackage(t, schema, "pager", nil, limitsOn)
	if source := read("types/types.ts"); !strings.Contains(source, "export const ReportRosterArgumentLimits = {\n  limit: { max: 50 },\n} as const satisfies { readonly [argument: string]: FieldLimits };") || !strings.Contains(source, "export interface FieldLimits {") {
		t.Errorf("types/types.ts:\n%s", source)
	}
	if index := read("types/index.ts"); !strings.Contains(index, "export * from './types';") {
		t.Errorf("types/index.ts does not export the constants:\n%s", index)
	}
}

// TestLimitConstantCollisionIsRefused: a limit constant that takes the name
// of a type, or of another limit constant, fails the build, as does a
// schema's own FieldLimits. With the option off each schema generates.
func TestLimitConstantCollisionIsRefused(t *testing.T) {
	maxValue := 9.0
	limited := func(name string) *ir.TypeDef {
		return &ir.TypeDef{Name: name, Role: ir.RoleEmbeddedStruct, Fields: []*ir.FieldDef{
			{Name: "limit", TypeRef: ir.TypeRef{Name: "number"}, ValueRules: ir.ValueRules{ValidateMax: &maxValue}},
		}}
	}
	plain := func(name string) *ir.TypeDef {
		return &ir.TypeDef{Name: name, Role: ir.RoleEmbeddedStruct, Fields: []*ir.FieldDef{{Name: "note", TypeRef: ir.TypeRef{Name: "string"}}}}
	}
	roster := []*ir.OperationSet{{Name: "ReportQueries", Operations: []*ir.FieldDef{{
		Name:      "roster",
		TypeRef:   ir.TypeRef{Name: "string"},
		Arguments: []*ir.ArgumentDef{{Name: "limit", TypeRef: ir.TypeRef{Name: "number"}, ValueRules: ir.ValueRules{ValidateMax: &maxValue}}},
	}}}}
	for _, tc := range []struct {
		name       string
		types      []*ir.TypeDef
		operations []*ir.OperationSet
		wants      []string
	}{
		{"a type named as another type's limits", []*ir.TypeDef{limited("Order"), plain("OrderLimits")}, nil, []string{"OrderLimits, the limits of type Order, collides with type OrderLimits"}},
		{"a type named as an operation's limits", []*ir.TypeDef{plain("ReportRosterArgumentLimits")}, roster, []string{"ReportRosterArgumentLimits, the limits of operation roster, collides with type ReportRosterArgumentLimits"}},
		{"a type's limits named as an operation's", []*ir.TypeDef{limited("ReportRosterArgument")}, roster, []string{"ReportRosterArgumentLimits, the limits of operation roster, collides with the limits of type ReportRosterArgument"}},
		{"a type named FieldLimits", []*ir.TypeDef{limited("Order"), plain("FieldLimits")}, nil, []string{"FieldLimits, the type of a field's limits, collides with type FieldLimits"}},
	} {
		schema := ir.NewSchema("collide", ir.SchemaKindGeneral)
		for _, typeDef := range tc.types {
			schema.Types[typeDef.Name] = typeDef
		}
		schema.OperationSets = tc.operations
		opts := Options{SchemaName: "collide", Clock: codegen.FixedClock(time.Unix(0, 0).UTC())}
		if _, err := Generate(schema, opts); err != nil {
			t.Errorf("%s: with the option off: %v", tc.name, err)
		}
		opts.Naming = limitsOn
		_, err := Generate(schema, opts)
		for _, want := range tc.wants {
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("%s: err = %v, want it to hold %q", tc.name, err, want)
			}
		}
	}
}

// TestLimitConstantsAreTheBoundsTheValidatorChecks type-checks fixture-db
// and fixture-api with typescript.limit_constants = "on" (tsc) and runs a
// test in each under bun: in the package that owns Tenant, a value at each
// bound of TenantLimits validates and one past it does not; in the package
// that aliases Tenant, the alias is the owner's constant and the argument
// limits hold the declared bounds.
func TestLimitConstantsAreTheBoundsTheValidatorChecks(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping generated-package check in -short mode")
	}
	db, api := limitSchemas(t)
	scalar := db.Scalars["Identity.Name"]
	if scalar == nil || scalar.MaxLength == 0 {
		t.Fatalf("Identity.Name has no maxLength to merge with: %+v", scalar)
	}
	typesRoot, bunPath := buildTSPackages(t, []tsPackageCase{
		{name: "fixture-db", schema: db, naming: limitsOn},
		{name: "fixture-api", schema: api, deps: map[string]*ir.Schema{"fixture-db": db}, naming: limitsOn},
	})
	if t.Failed() {
		return
	}
	tests := map[string]string{
		"fixture-db":  strings.ReplaceAll(limitsOwnerTest, "SCALAR_MAX_LENGTH", fmt.Sprint(scalar.MaxLength)),
		"fixture-api": strings.ReplaceAll(limitsAliasTest, "OWNER_PACKAGE", naming.Default().NpmTypesPackage("fixture-db")),
	}
	for _, name := range []string{"fixture-db", "fixture-api"} {
		dir := filepath.Join(typesRoot, name)
		// Staged after tsc ran, which does not know bun:test.
		staged := filepath.Join(dir, "limits.test.ts")
		if err := os.WriteFile(staged, []byte(tests[name]), 0o644); err != nil {
			t.Fatal(err)
		}
		run := exec.Command(bunPath, "test", staged)
		run.Dir = dir
		out, err := run.CombinedOutput()
		if err != nil {
			t.Fatalf("%s limits.test.ts failed: %v\n%s", name, err, out)
		}
		if !strings.Contains(string(out), " 0 fail") {
			t.Fatalf("unexpected bun test summary for %s:\n%s", name, out)
		}
	}
}

// limitsOwnerTest runs in the package that owns Tenant.
const limitsOwnerTest = `import { expect, test } from 'bun:test';
import { TenantLimits, type FieldLimits, type Tenant } from './types';
import { TenantLimits as fromRoot } from './index';
import { validateTenant } from './validators';

/** Whether validateTenant reports the field of a Tenant that holds it. */
function refuses(field: 'name' | 'email' | 'seatCount', value: unknown): boolean {
  const result = validateTenant({ [field]: value } as unknown as Tenant);
  return result !== true && field in result;
}

test('TenantLimits holds each declared limit', () => {
  const limits: { readonly [K in keyof Tenant]?: FieldLimits } = TenantLimits;
  expect(limits).toEqual({
    name: { minLength: 3, maxLength: SCALAR_MAX_LENGTH },
    email: { maxLength: 64 },
    seatCount: { min: 1, max: 2.5 },
  });
  expect(fromRoot).toBe(TenantLimits);
  // A literal type: the bound is known to the type checker.
  const emailMax: 64 = TenantLimits.email.maxLength;
  expect(emailMax).toBe(64);
});

test('each constant is the bound validateTenant checks', () => {
  expect(refuses('name', 'a'.repeat(TenantLimits.name.minLength))).toBe(false);
  expect(refuses('name', 'a'.repeat(TenantLimits.name.minLength - 1))).toBe(true);
  expect(refuses('name', 'a'.repeat(TenantLimits.name.maxLength))).toBe(false);
  expect(refuses('name', 'a'.repeat(TenantLimits.name.maxLength + 1))).toBe(true);
  // email's pattern asks for an @.
  expect(refuses('email', '@'.repeat(TenantLimits.email.maxLength))).toBe(false);
  expect(refuses('email', '@'.repeat(TenantLimits.email.maxLength + 1))).toBe(true);
  expect(refuses('seatCount', TenantLimits.seatCount.min)).toBe(false);
  expect(refuses('seatCount', TenantLimits.seatCount.min - 0.5)).toBe(true);
  expect(refuses('seatCount', TenantLimits.seatCount.max)).toBe(false);
  expect(refuses('seatCount', TenantLimits.seatCount.max + 0.5)).toBe(true);
});
`

// limitsAliasTest runs in the package that imports Tenant and declares
// listTenants.
const limitsAliasTest = `import { expect, test } from 'bun:test';
import { TenantLimits as owners } from 'OWNER_PACKAGE/types';
import { TenantLimits, TenantListTenantsArgumentLimits } from './types';

test('the alias is the owning package\'s constant', () => {
  expect(TenantLimits).toBe(owners);
  expect(TenantLimits.email.maxLength).toBe(64);
});

test('the argument limits hold the declared bounds', () => {
  expect(TenantListTenantsArgumentLimits).toEqual({
    ids: { listMin: 1, listMax: 100 },
    statuses: { listMin: 0, listMax: 10 },
    limit: { min: 1, max: 1000 },
    search: { maxLength: 64 },
  });
  const pageMax: 1000 = TenantListTenantsArgumentLimits.limit.max;
  expect(pageMax).toBe(1000);
});
`
