package loader

import (
	"strings"
	"testing"
)

// These declarations pass the TypeScript reader. Both refusals come from
// the shared verifier after the service's files have been assembled.
func TestTypeScriptVerifierLocations(t *testing.T) {
	dir := writeService(t, map[string]string{
		"schema.config.json": `{"name":"catalog-api", "kind":"API", "outputs":{}}`,
		"tsconfig.json":      viewTSConfig(t),
		"src/a.schema.ts": `import { HttpMethod, rest } from "@superschematic/api";
export class Catalog {
  @rest(HttpMethod.GET, "catalog")
  list(): string[] { return []; }
}`,
		"src/b.schema.ts": `import { HttpMethod, rest } from "@superschematic/api";
export class Entry {
  "bad field": string;
}
export class Other {
  @rest(HttpMethod.GET, "catalog")
  all(): string[] { return []; }
}`,
	})
	_, err := LoadService(dir)
	for _, want := range []string{
		`b.schema.ts:3:3: type Entry: field "bad field"`,
		`b.schema.ts:6:3: Catalog.list is routed at GET /api/catalog, and so is Other.all`,
	} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("LoadService got %v, want %q", err, want)
		}
	}
}
