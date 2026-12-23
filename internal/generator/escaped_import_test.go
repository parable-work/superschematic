package generator

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestEscapedImport: an import that leaves the implementation's package is
// named, since the image would not hold the file, and one the image does
// hold, or a type the compiler erases, is not.
func TestEscapedImport(t *testing.T) {
	for _, tc := range []struct {
		name, code string
		include    []string
		want       string
	}{
		{name: "a sibling file", code: "import { a } from \"./a.ts\";\n"},
		{name: "up and back into the package", code: "import { a } from \"../orders/a.ts\";\n"},
		{name: "a type alone", code: "import type { A } from \"../../shared/a.ts\";\n"},
		{name: "a file the image holds", code: "import { a } from \"../../shared/a.ts\";\n", include: []string{"shared"}},
		{
			name: "a file outside it",
			code: "// The rates.\nimport { a } from \"../../shared/a.ts\";\n",
			want: "typescript/orders/index.ts:2 imports ../../shared/a.ts, which lies outside the implementation's package",
		},
		{
			name: "a pattern holds no file it is asked about",
			code: "export * from \"../../shared/a.ts\";\n", include: []string{"**/package.json"},
			want: "typescript/orders/index.ts:1 imports ../../shared/a.ts",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			dir := filepath.Join(root, "typescript", "orders")
			require.NoError(t, os.MkdirAll(dir, 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(dir, "index.ts"), []byte(tc.code), 0o644))
			got, err := escapedImport([]string{dir}, root, tc.include)
			require.NoError(t, err)
			if tc.want == "" {
				assert.Empty(t, got)
				return
			}
			assert.Contains(t, got, tc.want)
		})
	}
}
