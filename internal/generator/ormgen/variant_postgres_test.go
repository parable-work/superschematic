package ormgen

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/loader"
	ir "github.com/parable-work/superschematic/ir"
)

// variantFixture is the fixture whose Step holds a variant field (D149).
const variantFixture = "fixture-variant-field-db"

// TestVariantFieldOnPostgres generates the ORM module of
// fixture-variant-field-db, then builds, vets and tests it. Its generated
// test, against the Postgres at SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL (it
// skips without the database), writes steps through the repository and
// reads each back with its result as the member its kind names, through
// GetOne, a selection of fields and FindMany, and a note with none; a step
// whose result its kind names no member for is refused by Validate and by
// the column's CHECK, ck_step_result.
func TestVariantFieldOnPostgres(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping compile check in -short mode")
	}
	ormDir := generateORMModule(t, variantFixture)
	if err := os.WriteFile(filepath.Join(ormDir, "variant_test.go"), []byte(variantORMTest), 0o644); err != nil {
		t.Fatalf("write variant test: %v", err)
	}
	out := runORMModule(t, ormDir)
	if os.Getenv("SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL") != "" && !strings.Contains(out, "--- PASS: TestVariantFieldOnPostgres") {
		t.Fatalf("the generated ORM did not run TestVariantFieldOnPostgres:\n%s", out)
	}
}

var variantORMTest = `package orm

import (
	"context"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	types "example.com/schemas/types/go/fixture-variant-field-db"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestVariantFieldOnPostgres(t *testing.T) {` + strings.Replace(pageTestSetup, "PREFIX", "variant_orm", 1) + `
	ctx = WithUserID(ctx, types.NewUUID())
	notes := "fine"

	verify, err := db.Step.CreateOne(ctx, &types.Step{Title: "lint", Kind: types.StepKind_Verify, Result: types.VerifyResult{Passed: true}})
	if err != nil {
		t.Fatalf("create a verify step: %v", err)
	}
	review, err := db.Step.CreateOne(ctx, &types.Step{Title: "read", Kind: types.StepKind_Review, Result: types.ReviewResult{Verdict: types.Verdict_Approved, Notes: notes}})
	if err != nil {
		t.Fatalf("create a review step: %v", err)
	}
	note, err := db.Step.CreateOne(ctx, &types.Step{Title: "aside", Kind: types.StepKind_Note})
	if err != nil {
		t.Fatalf("create a note: %v", err)
	}

	// Each read decodes the member the row's kind names.
	check := func(label string, row *types.Step) {
		t.Helper()
		switch row.Kind {
		case types.StepKind_Verify:
			if result, ok := row.Result.(types.VerifyResult); !ok || !result.Passed {
				t.Errorf("%s: a verify step's result = %#v, want its VerifyResult", label, row.Result)
			}
		case types.StepKind_Review:
			if result, ok := row.Result.(types.ReviewResult); !ok || result.Verdict != types.Verdict_Approved {
				t.Errorf("%s: a review step's result = %#v, want its ReviewResult", label, row.Result)
			}
		case types.StepKind_Note:
			if row.Result != nil {
				t.Errorf("%s: a note's result = %#v, want none", label, row.Result)
			}
		}
		if errs := row.Validate(); errs.HasErrors() {
			t.Errorf("%s: the row read back is invalid: %v", label, errs)
		}
	}
	for _, step := range []*types.Step{verify, review, note} {
		row, err := db.Step.GetOne(ctx, *step.Id, nil)
		if err != nil {
			t.Fatalf("get %s: %v", step.Title, err)
		}
		check("GetOne "+step.Title, row)
		row, err = db.Step.GetOne(ctx, *step.Id, &StepGetOptions{Fields: StepFields{Result: true, Kind: true}})
		if err != nil {
			t.Fatalf("get %s's result and kind: %v", step.Title, err)
		}
		check("a selection of "+step.Title, row)
	}
	rows, _, err := db.Step.FindMany(ctx, nil, &StepFindOptions{Fields: StepFields{Id: true, Title: true, Kind: true, Result: true}})
	if err != nil {
		t.Fatalf("list the steps: %v", err)
	}
	if len(rows) != 3 {
		t.Fatalf("listed %d steps, want 3", len(rows))
	}
	for _, row := range rows {
		check("FindMany "+row.Title, row)
	}

	// A result its kind names no member for is refused by the column's
	// CHECK; Validate refuses it first.
	stray := &types.Step{Title: "stray", Kind: types.StepKind_Note, Result: types.VerifyResult{Passed: true}}
	if errs := stray.Validate(); !errs.HasErrors() {
		t.Errorf("Validate passes a note with a result")
	}
	_, err = db.Step.CreateOne(ctx, stray)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "23514" || pgErr.ConstraintName != "ck_step_result" {
		t.Errorf("a note with a result: got %v, want check_violation on ck_step_result", err)
	}
	_ = fmt.Sprint
	_ = time.Now
}
`

// TestVariantProjectionAndVersionedHistory verifies two variant-field codegen
// paths on fixture-variant-field-db (D149):
//  1. A @projection selecting a variant column (declared before its
//     discriminator sibling, and also through a nullable left join) emits
//     VariantByFunc + two-argument JSONUnionDecoder in projections.go and
//     decodes each arm cleanly.
//  2. Marking Step @versioned emits two-pass decodeStepHistoryData, which
//     decodes verify, review and note history snapshots (and refuses an
//     armless value) without Postgres and round-trips GetHistory / GetVersion
//     when SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL is set.
func TestVariantProjectionAndVersionedHistory(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping compile check in -short mode")
	}
	schema, err := loader.LoadService(filepath.Join(fixturesDir, variantFixture))
	if err != nil {
		t.Fatalf("load %s: %v", variantFixture, err)
	}
	schema.Types["Step"].Versioned = true
	schema.Types["StepSummary"] = &ir.TypeDef{
		Name: "StepSummary",
		Role: ir.RoleProjection,
		Projection: &ir.ProjectionDef{
			Name:      "step_summary",
			Source:    "Step",
			Migration: "20261202100000",
		},
		Fields: []*ir.FieldDef{
			{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true},
			// Declare result BEFORE kind to verify two-pass projectionPostCopy.
			{Name: "result", TypeRef: ir.TypeRef{Name: "StepResult"}},
			{Name: "kind", TypeRef: ir.TypeRef{Name: "StepKind"}, Required: true},
			{Name: "title", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
		},
	}
	schema.Types["OptionalStepSummary"] = &ir.TypeDef{
		Name: "OptionalStepSummary",
		Role: ir.RoleProjection,
		Projection: &ir.ProjectionDef{
			Name:      "optional_step_summary",
			Source:    "Step",
			Migration: "20261202100001",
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
			{Name: "result", TypeRef: ir.TypeRef{Name: "StepResult"}, ProjectedFrom: "other.result"},
			{Name: "kind", TypeRef: ir.TypeRef{Name: "StepKind"}, ProjectedFrom: "other.kind"},
		},
	}

	ormDir := generateORMModuleOf(t, schema, variantFixture)

	projSrc, err := os.ReadFile(filepath.Join(ormDir, "projections.go"))
	if err != nil {
		t.Fatalf("read projections.go: %v", err)
	}
	for _, want := range []string{
		"func stepSummaryResultVariantBy(entity *StepSummary) string",
		"func decodeStepSummaryResultJSONUnion(raw []byte, by string) (types.StepResult, error)",
		"decodeStepSummaryResultJSONUnion(tempResult, stepSummaryResultVariantBy(result))",
		"func optionalStepSummaryResultVariantBy(entity *OptionalStepSummary) string",
		"decodeOptionalStepSummaryResultJSONUnion(tempResult, optionalStepSummaryResultVariantBy(result))",
	} {
		if !strings.Contains(string(projSrc), want) {
			t.Errorf("projections.go missing %q", want)
		}
	}

	if err := os.WriteFile(filepath.Join(ormDir, "variant_projection_history_test.go"), []byte(variantProjectionHistoryORMTest), 0o644); err != nil {
		t.Fatalf("write variant projection/history test: %v", err)
	}
	out := runORMModule(t, ormDir)
	for _, want := range []string{
		"--- PASS: TestDecodeStepHistoryDataVariants",
		"--- PASS: TestProjectionVariantDecoders",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("generated ORM did not pass %s:\n%s", want, out)
		}
	}
	if os.Getenv("SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL") != "" && !strings.Contains(out, "--- PASS: TestVariantProjectionAndHistoryOnPostgres") {
		t.Fatalf("generated ORM did not run TestVariantProjectionAndHistoryOnPostgres:\n%s", out)
	}
}

var variantProjectionHistoryORMTest = `package orm

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	types "example.com/schemas/types/go/fixture-variant-field-db"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestDecodeStepHistoryDataVariants(t *testing.T) {
	// Place result before kind in JSON to confirm two-pass decoding.
	verifyRaw := []byte(` + "`" + `{
		"id": "00000000-0000-0000-0000-000000000001",
		"title": "lint",
		"result": {"passed": true, "checks": [{"name": "fmt", "ok": true}]},
		"kind": "verify"
	}` + "`" + `)
	got, err := decodeStepHistoryData(verifyRaw)
	if err != nil {
		t.Fatalf("decode verify history: %v", err)
	}
	vr, ok := got.Result.(types.VerifyResult)
	if !ok || !vr.Passed || len(vr.Checks) != 1 || vr.Checks[0].Name != "fmt" || !vr.Checks[0].Ok {
		t.Fatalf("verify history result = %#v", got.Result)
	}

	reviewRaw := []byte(` + "`" + `{
		"id": "00000000-0000-0000-0000-000000000002",
		"title": "review",
		"result": {"verdict": "approved", "notes": "looks good"},
		"kind": "review"
	}` + "`" + `)
	got, err = decodeStepHistoryData(reviewRaw)
	if err != nil {
		t.Fatalf("decode review history: %v", err)
	}
	rr, ok := got.Result.(types.ReviewResult)
	if !ok || rr.Verdict != types.Verdict_Approved || rr.Notes != "looks good" {
		t.Fatalf("review history result = %#v", got.Result)
	}

	noteRaw := []byte(` + "`" + `{
		"id": "00000000-0000-0000-0000-000000000003",
		"title": "aside",
		"kind": "note",
		"result": null
	}` + "`" + `)
	got, err = decodeStepHistoryData(noteRaw)
	if err != nil {
		t.Fatalf("decode note history: %v", err)
	}
	if got.Result != nil {
		t.Fatalf("note history result = %#v, want nil", got.Result)
	}

	// A stored value on an armless discriminator decodes as a stray value
	// that Validate reports with rule "variant".
	badRaw := []byte(` + "`" + `{
		"id": "00000000-0000-0000-0000-000000000004",
		"title": "bad",
		"kind": "note",
		"result": {"passed": true}
	}` + "`" + `)
	bad, err := decodeStepHistoryData(badRaw)
	if err != nil {
		t.Fatalf("decode armless history: %v", err)
	}
	if bad.Result == nil {
		t.Fatal("armless history result was nil, want stray value")
	}
	errs := bad.Validate()
	if !errs.HasErrors() || !strings.Contains(fmt.Sprintf("%v", errs), "result") {
		t.Fatalf("armless history Validate() = %v, want variant error on result", errs)
	}
}

func TestProjectionVariantDecoders(t *testing.T) {
	summary := &StepSummary{Kind: types.StepKind_Verify}
	by := stepSummaryResultVariantBy(summary)
	if by != "verify" {
		t.Fatalf("stepSummaryResultVariantBy = %q, want verify", by)
	}
	decoded, err := decodeStepSummaryResultJSONUnion([]byte(` + "`" + `{"passed": true}` + "`" + `), by)
	if err != nil {
		t.Fatalf("decode projection verify result: %v", err)
	}
	if vr, ok := decoded.(types.VerifyResult); !ok || !vr.Passed {
		t.Fatalf("decoded = %#v, want VerifyResult{Passed: true}", decoded)
	}

	nilOpt := &OptionalStepSummary{}
	if got := optionalStepSummaryResultVariantBy(nilOpt); got != "" {
		t.Fatalf("optionalStepSummaryResultVariantBy(nil) = %q, want empty", got)
	}
	k := types.StepKind_Review
	setOpt := &OptionalStepSummary{Kind: &k}
	if got := optionalStepSummaryResultVariantBy(setOpt); got != "review" {
		t.Fatalf("optionalStepSummaryResultVariantBy(review) = %q, want review", got)
	}
}

func TestVariantProjectionAndHistoryOnPostgres(t *testing.T) {` + strings.Replace(pageTestSetup, "PREFIX", "variant_ver_proj", 1) + `
	ctx = WithUserID(ctx, types.NewUUID())
	if _, err := pool.Exec(ctx, "CREATE VIEW step_summary AS SELECT id, result, kind, title FROM step"); err != nil {
		t.Fatalf("create step_summary view: %v", err)
	}

	step, err := db.Step.CreateOne(ctx, &types.Step{
		Title:  "check",
		Kind:   types.StepKind_Verify,
		Result: types.VerifyResult{Passed: false},
	})
	if err != nil {
		t.Fatalf("create step: %v", err)
	}
	updatedResult := types.StepResult(types.VerifyResult{Passed: true})
	if _, err := db.Step.UpdateOne(ctx, *step.Id, &StepUpdate{Result: &updatedResult}); err != nil {
		t.Fatalf("update step: %v", err)
	}

	history, err := db.Step.ListVersions(ctx, *step.Id, nil)
	if err != nil {
		t.Fatalf("ListVersions: %v", err)
	}
	if len(history) != 2 {
		t.Fatalf("history len = %d, want 2", len(history))
	}
	v1, ok := history[0].Value.Result.(types.VerifyResult)
	if !ok || v1.Passed {
		t.Fatalf("history[0] result = %#v, want VerifyResult{Passed: false}", history[0].Value.Result)
	}
	v2, ok := history[1].Value.Result.(types.VerifyResult)
	if !ok || !v2.Passed {
		t.Fatalf("history[1] result = %#v, want VerifyResult{Passed: true}", history[1].Value.Result)
	}

	proj, err := db.StepSummary().GetOne(ctx, *step.Id)
	if err != nil {
		t.Fatalf("StepSummary.GetOne: %v", err)
	}
	if proj == nil {
		t.Fatal("StepSummary.GetOne returned nil")
	}
	pr, ok := proj.Result.(types.VerifyResult)
	if !ok || !pr.Passed || proj.Kind != types.StepKind_Verify {
		t.Fatalf("projection = %#v, want VerifyResult{Passed: true}", proj)
	}
	_ = fmt.Sprint
	_ = time.Now
}
`
