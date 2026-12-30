package servergen

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/tsutil"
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
	s := &TypeScriptServer{Stack: "shop" + hostile, Name: "api" + hostile, Package: "@schemas/" + hostile, Kind: "server",
		Dependencies:    []NpmDependency{{Name: "dep-" + hostile, Spec: "file:../" + hostile}},
		DevDependencies: []NpmDependency{{Name: "typescript", Spec: "^" + hostile}},
	}
	var buf bytes.Buffer
	if err := tmpl.ExecuteTemplate(&buf, "package.json.tmpl", s); err != nil {
		t.Fatalf("execute package.json.tmpl: %v", err)
	}
	var manifest struct {
		Name            string            `json:"name"`
		Description     string            `json:"description"`
		Dependencies    map[string]string `json:"dependencies"`
		DevDependencies map[string]string `json:"devDependencies"`
	}
	if err := json.Unmarshal(buf.Bytes(), &manifest); err != nil {
		t.Fatalf("package.json is not JSON: %v\n%s", err, buf.String())
	}
	if manifest.Name != s.Package || manifest.Dependencies["dep-"+hostile] != "file:../"+hostile || manifest.DevDependencies["typescript"] != "^"+hostile {
		t.Errorf("package.json reads %+v, want the server's strings as they are", manifest)
	}
	if !strings.Contains(manifest.Description, "api"+hostile+" of stack shop"+hostile) {
		t.Errorf("the description %q does not name the server as it is", manifest.Description)
	}
}

// TestWorkerdRouterQuotesItsPaths: the multi-isolate workerd router and
// bundle script write a site origin's path, a server's route prefix and a
// module path as string literals that read back to them, whatever they
// hold (#1223).
func TestWorkerdRouterQuotesItsPaths(t *testing.T) {
	const hostile = "q\" b\\ n\n r\r t\t ls\u2028 ps\u2029 c*/ bt` sub${x} s'"
	in := WorkerdInput{
		Servers: []WorkerdServerInput{{Deployable: "api", ModuleRel: "server/" + hostile + "/fetch.ts", RoutePrefix: "/" + hostile, Exposed: true}},
		Site:    &WorkerdSiteInput{Origin: []WorkerdSiteOrigin{{Path: "/o" + hostile, Deployable: "api"}}},
	}
	router := renderWorkerdCapnpRouter(in, nil)
	for _, want := range []string{
		"url.pathname === " + tsutil.QuoteDouble("/"+hostile) + " || url.pathname.startsWith(" + tsutil.QuoteDouble("/"+hostile+"/") + ")",
		"stripPrefix(request, " + tsutil.QuoteDouble("/"+hostile) + ")",
		"stripPrefix(request, " + tsutil.QuoteDouble("/o"+hostile) + ")",
	} {
		if !strings.Contains(router, want) {
			t.Errorf("router.ts lacks %s:\n%s", want, router)
		}
	}
	for _, raw := range []string{"\r", "\u2028", "\u2029", "\t"} {
		if strings.Contains(router, raw) {
			t.Errorf("router.ts holds a raw %q", raw)
		}
	}
	if bundle, err := renderWorkerdCapnpBundleTS(in); err != nil || !strings.Contains(bundle, "{ name: \"api\", entry: resolve(\"./isolates/api.ts\"), modules: [] }") {
		t.Errorf("bundle.ts lacks the isolate's target (%v):\n%s", err, bundle)
	}
	bundle, err := planWorkerdMultiIsolate(in, 8080, "2026-01-01")
	if err != nil {
		t.Fatalf("planWorkerdMultiIsolate: %v", err)
	}
	wrapper := string(bundle.Files["isolates/api.ts"])
	if want := "export { default } from " + tsutil.QuoteDouble("../server/"+hostile+"/fetch.ts") + ";"; !strings.Contains(wrapper, want) {
		t.Errorf("isolates/api.ts = %q, want it to hold %s", wrapper, want)
	}
}
