package standalonegen

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestPackageJSONQuotesItsStrings: package.json's names and specs are JSON
// strings whatever they hold, a quote, a backslash or a control character
// among them, which Go's %q would write as escapes JSON has not (#1223).
func TestPackageJSONQuotesItsStrings(t *testing.T) {
	const hostile = "q\" b\\ n\n r\r t\t bell\x07 del\x7f ls  c*/ s'"
	p := &Package{Service: "hostile-api" + hostile, Package: "@schemas/" + hostile, APIPackage: "@schemas/hostile-api", Dependencies: []Dependency{{Name: "dep-" + hostile, Spec: "file:../" + hostile}}}
	files, err := p.Files()
	if err != nil {
		t.Fatalf("Files: %v", err)
	}
	var manifest struct {
		Name         string            `json:"name"`
		Description  string            `json:"description"`
		Dependencies map[string]string `json:"dependencies"`
	}
	if err := json.Unmarshal(files["package.json"], &manifest); err != nil {
		t.Fatalf("package.json is not JSON: %v\n%s", err, files["package.json"])
	}
	if !strings.Contains(manifest.Description, "the hostile-api"+hostile+" API") {
		t.Errorf("the description %q does not name the API as it is", manifest.Description)
	}
	if manifest.Name != p.Package {
		t.Errorf("name = %q, want %q", manifest.Name, p.Package)
	}
	if got := manifest.Dependencies["dep-"+hostile]; got != "file:../"+hostile {
		t.Errorf("the dependency's spec = %q, want %q", got, "file:../"+hostile)
	}
}
