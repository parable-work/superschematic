package sdkgen

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestSDKCallsTheViewOfAUseThatComputesAtARead: the TypeScript SDK of
// fixture-steps-api and its tool documents follow the view a
// @behaviorOperations set serves for a use with no per-reader field
// (#1008), as they follow Comments' (TestCommentsSDKGolden): Batch's
// rollups and Step's dependencies each get view under the use's member, a
// GET of the row's key that sends no body, and a tool of its name.
func TestSDKCallsTheViewOfAUseThatComputesAtARead(t *testing.T) {
	_, _, apiOutput, parseable := loadBehaviorAPI(t, "fixture-steps-api", "fixture-steps-db")
	outDir := t.TempDir()
	sdkOutput, err := Generate(apiOutput, parseable, nestedArraysClock)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if err := WriteSDKWithTools(sdkOutput, apiOutput, outDir, nestedArraysClock); err != nil {
		t.Fatalf("WriteSDKWithTools: %v", err)
	}
	for file, wants := range map[string][]string{
		filepath.Join("namespaces", "batch.ts"): {
			"public readonly rollups: BatchRollupsOperations;",
			"): Promise<BatchRollupsViewResult> {",
			"const result = await this.client.get<BatchRollupsViewResult>(",
			"`/api/batch/${encodeURIComponent(id)}/rollups/view`",
		},
		filepath.Join("namespaces", "step.ts"): {
			"): Promise<StepDependenciesViewResult> {",
			"const result = await this.client.get<StepDependenciesViewResult>(",
			"`/api/step/${encodeURIComponent(id)}/dependencies/view`",
		},
		filepath.Join("tools", "anthropic.json"): {
			`"name": "batch.rollups.view"`,
			`"description": "Reads what rollups computes at a read of the Batch row, as the caller."`,
			`"name": "step.dependencies.view"`,
		},
	} {
		source, err := os.ReadFile(filepath.Join(outDir, file))
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range wants {
			if !strings.Contains(string(source), want) {
				t.Errorf("%s lacks %q", file, want)
			}
		}
	}
}
