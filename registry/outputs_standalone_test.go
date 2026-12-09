package registry

import (
	"strings"
	"testing"
)

// outputs.api.standalone (#1098) writes the standalone package of a
// TypeScript API: a TypeScript API reads it, an API in another language
// is refused, and an API without it, or a disabled one, has none.
func TestParseOutputsReadsStandaloneOnATypeScriptAPIAlone(t *testing.T) {
	enabled := map[string]any{"enabled": true}
	parse := func(api map[string]any, types string) (*Outputs, error) {
		return ParseOutputs(map[string]any{"api": api, "types": map[string]any{types: enabled}}, coreOutputRegistry(t))
	}
	outputs, err := parse(map[string]any{"enabled": true, "language": "TYPESCRIPT", "standalone": true}, "typescript")
	if err != nil {
		t.Fatal(err)
	}
	if !outputs.APIStandalone() {
		t.Errorf("outputs.api.standalone was not read: %+v", outputs.API)
	}
	for _, api := range []map[string]any{
		{"enabled": true, "language": "TYPESCRIPT"},
		{"enabled": true, "language": "TYPESCRIPT", "standalone": false},
	} {
		outputs, err := parse(api, "typescript")
		if err != nil {
			t.Fatal(err)
		}
		if outputs.APIStandalone() {
			t.Errorf("%v has a standalone package", api)
		}
	}
	if (&Outputs{}).APIStandalone() || (*Outputs)(nil).APIStandalone() {
		t.Error("no API has a standalone package")
	}
	for language, types := range map[string]string{"": "go", "GO": "go", "RUST": "rust"} {
		api := map[string]any{"enabled": true, "standalone": true}
		name := "GO"
		if language != "" {
			api["language"], name = language, language
		}
		_, err := parse(api, types)
		want := "outputs.api.standalone is set and outputs.api.language is " + name + ": the standalone bundle is the TypeScript API's package bundled for Node; set language to TYPESCRIPT, or remove standalone"
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("standalone on a %q API: error = %v, want %q", language, err, want)
		}
	}
	// A disabled API writes nothing, so its standalone is not checked.
	outputs, err = ParseOutputs(map[string]any{"api": map[string]any{"enabled": false, "standalone": true}}, coreOutputRegistry(t))
	if err != nil || outputs.APIStandalone() {
		t.Errorf("a disabled API with standalone: %+v, %v", outputs, err)
	}
}
