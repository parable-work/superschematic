package agentcatalog

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestRuntimeSignaturesAreTheSources: every signature a runtime catalog
// gives is declared, word for word, by the file it names, so a helper that
// is renamed or takes another argument fails here.
func TestRuntimeSignaturesAreTheSources(t *testing.T) {
	flat := func(s string) string { return strings.Join(strings.Fields(s), " ") }
	assert.Len(t, runtimeCatalogs, len(runtimeLanguages))
	for language, page := range runtimeCatalogs {
		needs := map[string]bool{}
		for _, section := range page.sections {
			for _, h := range section.helpers {
				assert.False(t, needs[h.need], "%s lists %q twice", language, h.need)
				needs[h.need] = true
				data, err := os.ReadFile(filepath.Join("..", "..", filepath.FromSlash(h.source)))
				require.NoError(t, err)
				assert.Contains(t, flat(string(data)), flat(h.signature), "%s: %s does not declare %s", language, h.source, h.need)
			}
		}
	}
}

func TestRuntimeCatalogsByLanguage(t *testing.T) {
	for _, language := range RuntimeLanguages() {
		page, err := renderRuntime(language)
		require.NoError(t, err)
		assert.NotContains(t, string(page), "{{", language)
	}
	byDefault, err := renderRuntime("")
	require.NoError(t, err)
	assert.Contains(t, string(byDefault), "# Runtime helpers: TypeScript")
	assert.Contains(t, string(byDefault), "behaviorCaller(ctx)")
	_, err = renderRuntime("python")
	assert.EqualError(t, err, `no runtime catalog for "python"; the languages are typescript, go, rust`)
}
