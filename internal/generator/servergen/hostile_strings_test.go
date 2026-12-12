package servergen

import (
	"bytes"
	"encoding/json"
	"testing"
)

// TestTypeScriptPackageJSONQuotesItsStrings: a TypeScript server's
// package.json writes its name and each dependency's name and spec as JSON
// strings whatever they hold, a quote, a backslash or a control character
// among them, which Go's %q would write as escapes JSON has not (#1223).
func TestTypeScriptPackageJSONQuotesItsStrings(t *testing.T) {
	const hostile = "q\" b\\ n\n r\r t\t bell\x07 del\x7f ls  c*/ s'"
	tmpl, err := templates()
	if err != nil {
		t.Fatal(err)
	}
	s := &TypeScriptServer{Stack: "shop", Name: "api", Package: "@schemas/" + hostile, Kind: "server",
		Dependencies:    []NpmDependency{{Name: "dep-" + hostile, Spec: "file:../" + hostile}},
		DevDependencies: []NpmDependency{{Name: "typescript", Spec: "^" + hostile}},
	}
	var buf bytes.Buffer
	if err := tmpl.ExecuteTemplate(&buf, "package.json.tmpl", s); err != nil {
		t.Fatalf("execute package.json.tmpl: %v", err)
	}
	var manifest struct {
		Name            string            `json:"name"`
		Dependencies    map[string]string `json:"dependencies"`
		DevDependencies map[string]string `json:"devDependencies"`
	}
	if err := json.Unmarshal(buf.Bytes(), &manifest); err != nil {
		t.Fatalf("package.json is not JSON: %v\n%s", err, buf.String())
	}
	if manifest.Name != s.Package || manifest.Dependencies["dep-"+hostile] != "file:../"+hostile || manifest.DevDependencies["typescript"] != "^"+hostile {
		t.Errorf("package.json reads %+v, want the server's strings as they are", manifest)
	}
}
