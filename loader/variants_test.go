package loader

import (
	"reflect"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/loader/schemafile"
	"github.com/parable-work/superschematic/internal/loader/tsreader"
	"github.com/parable-work/superschematic/internal/loader/verify"
	ir "github.com/parable-work/superschematic/ir"
)

const (
	variantFieldDBFixture  = "../internal/loader/tsreader/testdata/services/fixture-variant-field-db"
	variantFieldAPIFixture = "../internal/loader/tsreader/testdata/services/fixture-variant-field-api"
)

// TestVariantFieldFixtures loads the fixture pair whose Step holds a
// discriminated-union field (D149): the DB's StepResult is a union by
// kind, a member for each of two of its values, and the API's views name
// it beside their own kind.
func TestVariantFieldFixtures(t *testing.T) {
	db, err := LoadService(variantFieldDBFixture)
	if err != nil {
		t.Fatalf("load %s: %v", variantFieldDBFixture, err)
	}
	u := db.Unions["StepResult"]
	if u == nil {
		t.Fatalf("StepResult is not a union: %v", db.Unions)
	}
	if u.By != "kind" || !reflect.DeepEqual(u.Types, []string{"VerifyResult", "ReviewResult"}) ||
		!reflect.DeepEqual(u.Arms, map[string]string{"verify": "VerifyResult", "review": "ReviewResult"}) {
		t.Fatalf("StepResult = %+v", u)
	}
	if _, err := LoadService(variantFieldAPIFixture); err != nil {
		t.Fatalf("load %s: %v", variantFieldAPIFixture, err)
	}
}

// variantDoc is a General document whose Step holds a result of the variant
// union StepResult beside its kind, with fields and unions to replace.
func variantDoc(stepFields, extra string) string {
	if stepFields == "" {
		stepFields = `{"name": "kind", "typeRef": {"name": "StepKind"}, "required": true},
				{"name": "result", "typeRef": {"name": "StepResult"}}`
	}
	return `{
	"enums": {
		"StepKind": {"name": "StepKind", "values": [{"name": "Verify", "serializedAs": "verify"}, {"name": "Note", "serializedAs": "note"}]}
	},
	"unions": {
		"StepResult": {"name": "StepResult", "types": ["VerifyResult"], "by": "kind", "arms": {"verify": "VerifyResult"}}
	},
	"types": {
		"VerifyResult": {"name": "VerifyResult", "role": "EmbeddedStruct", "fields": [{"name": "passed", "typeRef": {"name": "boolean"}, "required": true}]},
		"Step": {"name": "Step", "role": "EmbeddedStruct", "fields": [
				` + stepFields + `
		]}
	}` + extra + `
}`
}

// TestVariantFieldDataForm reads a variant union from the data form, and
// refuses each way a variant field breaks D149's rules.
func TestVariantFieldDataForm(t *testing.T) {
	load := func(t *testing.T, doc string) error {
		t.Helper()
		dir := writeService(t, map[string]string{"schema.config.json": minimalConfig, "src/step.schema.json": doc})
		_, err := LoadService(dir)
		return err
	}
	t.Run("valid", func(t *testing.T) {
		dir := writeService(t, map[string]string{"schema.config.json": minimalConfig, "src/step.schema.json": variantDoc("", "")})
		schema, err := LoadService(dir)
		if err != nil {
			t.Fatal(err)
		}
		if got := schema.Unions["StepResult"]; got.By != "kind" || got.Arms["verify"] != "VerifyResult" {
			t.Fatalf("StepResult = %+v", got)
		}
	})
	for _, tc := range []struct{ name, doc, want string }{
		{
			name: "list",
			doc: variantDoc(`{"name": "kind", "typeRef": {"name": "StepKind"}, "required": true},
				{"name": "result", "typeRef": {"name": "StepResult", "isArray": true}}`, ""),
			want: "is a single value, not a list or a map",
		},
		{
			name: "no sibling",
			doc:  variantDoc(`{"name": "result", "typeRef": {"name": "StepResult"}}`, ""),
			want: "which Step has none of",
		},
		{
			name: "sibling a number",
			doc: variantDoc(`{"name": "kind", "typeRef": {"name": "number"}},
				{"name": "result", "typeRef": {"name": "StepResult"}}`, ""),
			want: "must be a string or an enum",
		},
		{
			name: "arm no member of the enum",
			doc: strings.Replace(variantDoc("", ""), `"arms": {"verify": "VerifyResult"}`,
				`"arms": {"verify": "VerifyResult", "review": "VerifyResult"}`, 1),
			want: `arm "review" is no value`,
		},
		{
			name: "member named by no arm",
			doc: strings.Replace(variantDoc("", ""), `"types": ["VerifyResult"]`,
				`"types": ["VerifyResult", "Step"]`, 1),
			want: "is named by no arm",
		},
		{
			name: "arms without by",
			doc:  strings.Replace(variantDoc("", ""), `"by": "kind", `, "", 1),
			want: "has arms and no by",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := load(t, tc.doc)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want one that says %q", err, tc.want)
			}
		})
	}
}

// TestVariantFieldAPIRefusals: an operation's result and an argument are
// never of a variant union, whose member only a sibling field names.
func TestVariantFieldAPIRefusals(t *testing.T) {
	config := `{"name": "temp-api", "kind": "API", "outputs": {}}`
	for _, tc := range []struct{ name, op, want string }{
		{
			name: "result",
			op:   `{"name": "lastResult", "httpMethod": "GET", "typeRef": {"name": "StepResult"}}`,
			want: "answers the variant union StepResult",
		},
		{
			name: "argument",
			op:   `{"name": "record", "httpMethod": "POST", "typeRef": {"name": "boolean"}, "arguments": [{"name": "result", "typeRef": {"name": "StepResult"}, "required": true}]}`,
			want: "argument result is of the variant union StepResult",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc := strings.ReplaceAll(variantDoc("", `,
	"operationSets": [{"name": "Steps", "operations": [`+tc.op+`]}]`), `"EmbeddedStruct"`, `"APIView"`)
			dir := writeService(t, map[string]string{"schema.config.json": config, "src/step.schema.json": doc})
			_, err := LoadService(dir)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want one that says %q", err, tc.want)
			}
		})
	}
}

// TestVariantFieldDependencyVerification verifies that a dependency's variant
// union is checked at load time (via verify.Input.ExternalUnions) instead of
// deferring to code generation (D149).
func TestVariantFieldDependencyVerification(t *testing.T) {
	_, in, err := tsreader.LoadService(variantFieldAPIFixture)
	if err != nil {
		t.Fatalf("tsreader.LoadService(%s): %v", variantFieldAPIFixture, err)
	}
	ext := in.ExternalUnions["StepResult"]
	if ext == nil {
		t.Fatalf("ExternalUnions missing StepResult: %+v", in.ExternalUnions)
	}
	if ext.By != "kind" || !reflect.DeepEqual(ext.Types, []string{"VerifyResult", "ReviewResult"}) ||
		!reflect.DeepEqual(ext.Arms, map[string]string{"verify": "VerifyResult", "review": "ReviewResult"}) {
		t.Fatalf("ExternalUnions[StepResult] = %+v", ext)
	}

	tsconfig := viewTSConfig(t)
	apiConfig := `import { defineConfig, SchemaKind } from "@superschematic/schema-config";
import { FixtureVariantFieldDb } from "@schemas/fixture-variant-field-db";
export default defineConfig({
  name: "temp-variant-api",
  kind: SchemaKind.API,
  dependencies: [FixtureVariantFieldDb],
  outputs: {},
});
`
	for _, tc := range []struct {
		name string
		src  string
		want string
	}{
		{
			name: "missing sibling",
			src: `import { Nullable } from "@superschematic/schema";
import { StepResult } from "@schemas/fixture-variant-field-db";
export abstract class BrokenStepView {
  result: Nullable<StepResult>;
}
`,
			want: "which BrokenStepView has none of",
		},
		{
			name: "list of variant",
			src: `import { StepKind, StepResult } from "@schemas/fixture-variant-field-db";
export abstract class BrokenStepView {
  kind: StepKind;
  results: StepResult[];
}
`,
			want: "is a single value, not a list or a map",
		},
		{
			name: "enum missing arm",
			src: `import { Nullable } from "@superschematic/schema";
import { StepResult } from "@schemas/fixture-variant-field-db";
export enum NarrowKind {
  Verify = "verify",
}
export abstract class BrokenStepView {
  kind: NarrowKind;
  result: Nullable<StepResult>;
}
`,
			want: `arm "review" is no value`,
		},
		{
			name: "operation result",
			src: `import { Authenticated, HttpMethod, rest } from "@superschematic/api";
import { StepResult } from "@schemas/fixture-variant-field-db";
export class Steps extends Authenticated {
  @rest(HttpMethod.GET, "steps/last")
  lastResult(): StepResult {
    throw new Error("schema declaration only");
  }
}
`,
			want: "answers the variant union StepResult",
		},
		{
			name: "operation argument",
			src: `import { Authenticated, HttpMethod, rest } from "@superschematic/api";
import { StepResult } from "@schemas/fixture-variant-field-db";
export class Steps extends Authenticated {
  @rest(HttpMethod.POST, "steps/record")
  record(result: StepResult): boolean {
    throw new Error("schema declaration only");
  }
}
`,
			want: "argument result is of the variant union StepResult",
		},
	} {
		t.Run("ts/"+tc.name, func(t *testing.T) {
			dir := writeService(t, map[string]string{
				"tsconfig.json":       tsconfig,
				"schema.config.ts":    apiConfig,
				"src/steps.schema.ts": tc.src,
			})
			_, err := LoadService(dir)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want one that says %q", err, tc.want)
			}
		})
	}

	t.Run("LoadDocuments with dependency variant union", func(t *testing.T) {
		db, err := LoadService(variantFieldDBFixture)
		if err != nil {
			t.Fatalf("load db: %v", err)
		}
		doc, err := schemafile.Decode([]byte(`{
			"name": "temp-api",
			"kind": "API",
			"imports": [{"package": "@schemas/fixture-variant-field-db", "types": ["StepResult"]}],
			"types": {
				"BrokenStepView": {
					"name": "BrokenStepView",
					"role": "APIView",
					"fields": [{"name": "result", "typeRef": {"name": "StepResult"}}]
				}
			}
		}`), "steps.schema.json")
		if err != nil {
			t.Fatalf("decode: %v", err)
		}
		_, err = LoadDocument(doc, "steps.schema.json", WithDependencies(map[string]*ir.Schema{"fixture-variant-field-db": db}))
		if err == nil || !strings.Contains(err.Error(), "which BrokenStepView has none of") {
			t.Fatalf("err = %v, want missing sibling error", err)
		}
	})
}

// TestVariantFieldProjectionsAndTableOperations verifies projection and
// @tableOperation checks over variant fields (D149): projections selecting a
// variant column must expose its discriminator sibling from the same table
// alias; @tableOperation result and create views must include the sibling;
// and @tableOperation PATCH inputs may update unrelated fields only.
func TestVariantFieldProjectionsAndTableOperations(t *testing.T) {
	baseDB, err := LoadService(variantFieldDBFixture)
	if err != nil {
		t.Fatalf("load %s: %v", variantFieldDBFixture, err)
	}

	t.Run("projection/valid with sibling", func(t *testing.T) {
		db := copySchema(t, baseDB)
		db.Types["StepProjection"] = &ir.TypeDef{
			Name: "StepProjection",
			Role: ir.RoleProjection,
			Projection: &ir.ProjectionDef{
				Name:      "step_view",
				Source:    "Step",
				Migration: "20261202100000",
			},
			Fields: []*ir.FieldDef{
				{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true},
				{Name: "result", TypeRef: ir.TypeRef{Name: "StepResult"}},
				{Name: "kind", TypeRef: ir.TypeRef{Name: "StepKind"}, Required: true},
			},
		}
		if res := verify.Run(db, verify.Input{}); res.Err() != nil {
			t.Fatalf("expected valid projection, got: %v", res.Err())
		}
	})

	t.Run("projection/missing sibling", func(t *testing.T) {
		db := copySchema(t, baseDB)
		db.Types["BrokenStepProjection"] = &ir.TypeDef{
			Name: "BrokenStepProjection",
			Role: ir.RoleProjection,
			Projection: &ir.ProjectionDef{
				Name:      "broken_step_view",
				Source:    "Step",
				Migration: "20261202100001",
			},
			Fields: []*ir.FieldDef{
				{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true},
				{Name: "result", TypeRef: ir.TypeRef{Name: "StepResult"}},
			},
		}
		err := verify.Run(db, verify.Input{}).Err()
		if err == nil || !strings.Contains(err.Error(), "without its discriminator sibling base.kind") {
			t.Fatalf("err = %v, want missing discriminator sibling error", err)
		}
	})

	t.Run("projection/sibling from different table alias", func(t *testing.T) {
		db := copySchema(t, baseDB)
		db.Types["CrossAliasProjection"] = &ir.TypeDef{
			Name: "CrossAliasProjection",
			Role: ir.RoleProjection,
			Projection: &ir.ProjectionDef{
				Name:      "cross_alias_step_view",
				Source:    "Step",
				Migration: "20261202100002",
				Joins: []*ir.ProjectionJoin{
					{
						Kind:  "left",
						Type:  "Step",
						Alias: "other",
						On:    []*ir.ProjectionJoinKey{{Left: "other.id", Right: "base.id"}},
					},
				},
			},
			Fields: []*ir.FieldDef{
				{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true},
				{Name: "kind", TypeRef: ir.TypeRef{Name: "StepKind"}, Required: true, ProjectedFrom: "base.kind"},
				{Name: "result", TypeRef: ir.TypeRef{Name: "StepResult"}, ProjectedFrom: "other.result"},
			},
		}
		err := verify.Run(db, verify.Input{}).Err()
		if err == nil || !strings.Contains(err.Error(), "must project other.kind from the same table alias") {
			t.Fatalf("err = %v, want same-alias discriminator error", err)
		}
	})

	makeAPI := func(resultFields, bodyFields []*ir.FieldDef, method, path string) *ir.Schema {
		api := ir.NewSchema("step-table-ops-api", ir.SchemaKindAPI)
		api.Dependencies = []ir.ServiceRef{{Name: baseDB.Name, Kind: ir.SchemaKindDB}}
		api.Scalars["Identity.UUID"] = baseDB.Scalars["Identity.UUID"]
		api.Imports = []ir.Import{{Package: "@schemas/" + baseDB.Name, Types: []string{"StepKind", "StepResult"}}}
		api.Types["StepView"] = &ir.TypeDef{
			Name:   "StepView",
			Role:   ir.RoleAPIView,
			Source: &ir.SourceRef{Target: baseDB.Name + ".Step"},
			Fields: resultFields,
		}
		op := &ir.FieldDef{
			Name:           "op",
			HTTPMethod:     method,
			RestPath:       path,
			TypeRef:        ir.TypeRef{Name: "StepView"},
			Required:       true,
			TableOperation: &ir.TableOperation{},
		}
		if strings.Contains(path, "{id}") {
			op.Arguments = append(op.Arguments, &ir.ArgumentDef{
				Name:     "id",
				TypeRef:  ir.TypeRef{Name: "Identity.UUID"},
				Required: true,
			})
		}
		if bodyFields != nil {
			api.Inputs["StepBody"] = &ir.TypeDef{
				Name:   "StepBody",
				Role:   ir.RoleAPIInput,
				Source: &ir.SourceRef{Target: baseDB.Name + ".Step"},
				Fields: bodyFields,
			}
			op.Arguments = append(op.Arguments, &ir.ArgumentDef{
				Name:     "body",
				TypeRef:  ir.TypeRef{Name: "StepBody"},
				Required: true,
			})
		}
		api.OperationSets = []*ir.OperationSet{{Name: "Steps", Operations: []*ir.FieldDef{op}}}
		return api
	}

	validResult := []*ir.FieldDef{
		{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true},
		{Name: "title", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
		{Name: "kind", TypeRef: ir.TypeRef{Name: "StepKind"}, Required: true},
		{Name: "result", TypeRef: ir.TypeRef{Name: "StepResult"}},
	}

	t.Run("tableOperation/GET result with sibling passes", func(t *testing.T) {
		api := makeAPI(validResult, nil, "GET", "steps/{id}")
		if res := verify.CheckTableOperations(api, verify.Input{Database: baseDB}); res.Err() != nil {
			t.Fatalf("expected valid GET @tableOperation, got: %v", res.Err())
		}
	})

	t.Run("tableOperation/GET result without sibling refused", func(t *testing.T) {
		api := makeAPI([]*ir.FieldDef{
			{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true},
			{Name: "result", TypeRef: ir.TypeRef{Name: "StepResult"}},
		}, nil, "GET", "steps/{id}")
		err := verify.CheckTableOperations(api, verify.Input{Database: baseDB}).Err()
		if err == nil || !strings.Contains(err.Error(), "without its discriminator sibling kind") {
			t.Fatalf("err = %v, want missing discriminator sibling error", err)
		}
	})

	t.Run("tableOperation/POST create with sibling passes", func(t *testing.T) {
		api := makeAPI(validResult, []*ir.FieldDef{
			{Name: "title", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
			{Name: "kind", TypeRef: ir.TypeRef{Name: "StepKind"}, Required: true},
			{Name: "result", TypeRef: ir.TypeRef{Name: "StepResult"}},
		}, "POST", "steps")
		if res := verify.CheckTableOperations(api, verify.Input{Database: baseDB}); res.Err() != nil {
			t.Fatalf("expected valid POST @tableOperation, got: %v", res.Err())
		}
	})

	t.Run("tableOperation/POST create without sibling refused", func(t *testing.T) {
		api := makeAPI(validResult, []*ir.FieldDef{
			{Name: "title", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
			{Name: "result", TypeRef: ir.TypeRef{Name: "StepResult"}},
		}, "POST", "steps")
		err := verify.CheckTableOperations(api, verify.Input{Database: baseDB}).Err()
		if err == nil || !strings.Contains(err.Error(), "without its discriminator sibling kind") {
			t.Fatalf("err = %v, want missing discriminator sibling error", err)
		}
	})

	t.Run("tableOperation/PATCH unrelated field passes", func(t *testing.T) {
		api := makeAPI(validResult, []*ir.FieldDef{
			{Name: "title", TypeRef: ir.TypeRef{Name: "string"}},
		}, "PATCH", "steps/{id}")
		if res := verify.CheckTableOperations(api, verify.Input{Database: baseDB}); res.Err() != nil {
			t.Fatalf("expected valid PATCH @tableOperation on unrelated field, got: %v", res.Err())
		}
	})

	t.Run("tableOperation/PATCH variant field refused", func(t *testing.T) {
		api := makeAPI(validResult, []*ir.FieldDef{
			{Name: "kind", TypeRef: ir.TypeRef{Name: "StepKind"}},
			{Name: "result", TypeRef: ir.TypeRef{Name: "StepResult"}},
		}, "PATCH", "steps/{id}")
		err := verify.CheckTableOperations(api, verify.Input{Database: baseDB}).Err()
		if err == nil || !strings.Contains(err.Error(), "sets the variant field result") {
			t.Fatalf("err = %v, want PATCH variant refusal", err)
		}
	})

	t.Run("tableOperation/PATCH discriminator alone refused", func(t *testing.T) {
		api := makeAPI(validResult, []*ir.FieldDef{
			{Name: "kind", TypeRef: ir.TypeRef{Name: "StepKind"}},
		}, "PATCH", "steps/{id}")
		err := verify.CheckTableOperations(api, verify.Input{Database: baseDB}).Err()
		if err == nil || !strings.Contains(err.Error(), "the discriminator of Step's variant field result") {
			t.Fatalf("err = %v, want PATCH discriminator refusal", err)
		}
	})
}

func copySchema(t *testing.T, s *ir.Schema) *ir.Schema {
	t.Helper()
	out := *s
	out.Types = make(map[string]*ir.TypeDef, len(s.Types))
	for k, v := range s.Types {
		cp := *v
		out.Types[k] = &cp
	}
	return &out
}
