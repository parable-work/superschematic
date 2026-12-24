package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// writeAuditProject writes a project of one TypeScript API whose
// implementation holds code, and returns its services root.
func writeAuditProject(t *testing.T, code string) string {
	t.Helper()
	root := t.TempDir()
	for path, text := range map[string]string{
		"schemas/services/notes-api/schema.config.json":    `{"name": "notes-api", "kind": "API", "outputs": {"types": {"typescript": {"enabled": true}}, "api": {"enabled": true, "language": "TYPESCRIPT"}}}`,
		"schemas/services/notes-api/src/notes.schema.json": `{"types": {"Note": {"name": "Note", "role": "APIView", "fields": [{"name": "id", "typeRef": {"name": "string"}, "required": true}]}}}`,
		"typescript/notes-api/index.ts":                    code,
	} {
		full := filepath.Join(root, filepath.FromSlash(path))
		require.NoError(t, os.MkdirAll(filepath.Dir(full), 0o755))
		require.NoError(t, os.WriteFile(full, []byte(text), 0o644))
	}
	return filepath.Join(root, "schemas", "services")
}

func TestAuditCodeFailsOnAnError(t *testing.T) {
	servicesRoot := writeAuditProject(t, "import { x } from \"../shared/x\";\n")
	out, err := runCoreCmd(t, "audit", "code", "--json", servicesRoot)
	var exit *ExitError
	require.ErrorAs(t, err, &exit, out)
	assert.Equal(t, 1, exit.Code)

	var report auditCodeReport
	require.NoError(t, json.NewDecoder(strings.NewReader(out)).Decode(&report), out)
	assert.False(t, report.OK)
	require.Len(t, report.Findings, 1)
	f := report.Findings[0]
	assert.Equal(t, "escaped-import", f.Rule)
	assert.Equal(t, "notes-api", f.Service)
	assert.Equal(t, "error", f.Severity)
	assert.Equal(t, 1, f.Line)
}

// TestAuditCodeStrictFailsOnAWarning: a warning passes, and --strict
// refuses it.
func TestAuditCodeStrictFailsOnAWarning(t *testing.T) {
	servicesRoot := writeAuditProject(t, "deps.orm.withBehaviorCaller({ subject: ctx.principal.subject });\n")
	out, err := runCoreCmd(t, "audit", "code", servicesRoot)
	require.NoError(t, err, out)
	assert.Contains(t, out, "[manual-behavior-caller]")
	assert.Contains(t, out, "Audited the project's code: 0 errors, 1 warning")

	_, err = runCoreCmd(t, "audit", "code", "--strict", servicesRoot)
	assert.EqualError(t, err, "audit code found 0 errors and 1 warning")

	_, err = runCoreCmd(t, "audit", "code", filepath.Join(servicesRoot, "notes-api"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "name the services root")
}
