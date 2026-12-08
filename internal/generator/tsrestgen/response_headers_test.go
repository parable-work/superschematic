package tsrestgen

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// The files of a generated API package the test reads.
const (
	interfacesFile = "interfaces.ts"
	routerFile     = "router.ts"
)

// writtenAPI writes output's package and returns its files' text by name.
func writtenAPI(t *testing.T, output *APIOutput) map[string]string {
	t.Helper()
	dir := t.TempDir()
	if err := WriteAPI(output, dir); err != nil {
		t.Fatalf("write the API package: %v", err)
	}
	files := map[string]string{}
	for _, name := range []string{interfacesFile, routerFile} {
		text, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		files[name] = string(text)
	}
	return files
}

// TestImplementationsNameResponseHeaders (#1051): Implementations holds
// responseHeaders, which buildRouter hands the runtime unless the options
// name their own, and interfaces.ts imports its type; an API with an
// operation class of that name keeps the member for the class's
// implementation, and its router reads none.
func TestImplementationsNameResponseHeaders(t *testing.T) {
	output := generateFixtureAPI(t)
	if !output.NamesResponseHeaders() || !slices.Contains(output.InterfaceRuntimeTypes(), "ResponseHeaders") {
		t.Fatalf("fixture-api: NamesResponseHeaders %t, interfaces.ts imports %v", output.NamesResponseHeaders(), output.InterfaceRuntimeTypes())
	}
	files := writtenAPI(t, output)
	for file, wants := range map[string][]string{
		interfacesFile: {"  responseHeaders?: ResponseHeaders;\n}", "RequestContext, ResponseHeaders } from"},
		routerFile: {
			"export function buildRouter<E extends Env = Env>(implementations: Implementations, routerOptions: RouterOptions<E> = {}): Hono<E> {\n",
			"implementations.responseHeaders && !routerOptions?.responseHeaders ? { ...routerOptions, responseHeaders: implementations.responseHeaders } : routerOptions;",
		},
	} {
		for _, want := range wants {
			if !strings.Contains(files[file], want) {
				t.Errorf("%s has no %q", file, want)
			}
		}
	}

	// An operation class named ResponseHeaders is the member's.
	taken := *output
	taken.Namespaces = append(append([]NamespaceInfo(nil), output.Namespaces...), NamespaceInfo{Name: "response-headers", InterfaceName: "ResponseHeadersImplementation", Property: ResponseHeadersProperty})
	if taken.NamesResponseHeaders() || slices.Contains(taken.InterfaceRuntimeTypes(), "ResponseHeaders") {
		t.Fatalf("an operation class named ResponseHeaders: NamesResponseHeaders %t, interfaces.ts imports %v", taken.NamesResponseHeaders(), taken.InterfaceRuntimeTypes())
	}
	files = writtenAPI(t, &taken)
	if interfaces := files[interfacesFile]; strings.Contains(interfaces, "responseHeaders?:") || !strings.Contains(interfaces, "  responseHeaders: ResponseHeadersImplementation;\n") {
		t.Errorf("%s does not keep responseHeaders for the operation class:\n%s", interfacesFile, interfaces)
	}
	if router := files[routerFile]; strings.Contains(router, "routerOptions") || !strings.Contains(router, "(implementations: Implementations, options: RouterOptions<E> = {}): Hono<E> {\n") {
		t.Errorf("%s reads responseHeaders of an API whose operation class has the name", routerFile)
	}
}
