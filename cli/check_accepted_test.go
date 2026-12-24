package cli

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// writeWarningService writes a services root whose one service, temp-api,
// draws one warning, and returns the services root.
func writeWarningService(t *testing.T) string {
	t.Helper()
	servicesRoot := filepath.Join(t.TempDir(), "schemas", "services")
	service := filepath.Join(servicesRoot, "temp-api")
	require.NoError(t, os.MkdirAll(filepath.Join(service, "src"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(service, "schema.config.json"), []byte(`{"name": "temp-api", "kind": "API", "outputs": {}}`), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(service, "src", "a.schema.json"), []byte(`{
		"types": {
			"Tenant": {
				"name": "Tenant",
				"role": "EmbeddedStruct",
				"fields": [
					{"name": "id", "typeRef": {"name": "string"}, "required": true},
					{"name": "name", "typeRef": {"name": "string"}, "required": true, "sourceMustProject": true}
				]
			},
			"TenantView": {
				"name": "TenantView",
				"role": "APIView",
				"source": {"target": "temp-api.Tenant"},
				"fields": [{"name": "id", "typeRef": {"name": "string"}, "required": true}]
			}
		}
	}`), 0o644))
	return servicesRoot
}

func writeAccepted(t *testing.T, servicesRoot, content string) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(filepath.Dir(servicesRoot), acceptedWarningsFile), []byte(content), 0o644))
}

// TestCheckStrictFailsOnAWarning: --strict exits 1 on a warning, and a
// check without it passes as before.
func TestCheckStrictFailsOnAWarning(t *testing.T) {
	servicesRoot := writeWarningService(t)
	report, err := checkJSON(t, servicesRoot)
	require.NoError(t, err)
	assert.True(t, report.OK)

	report, err = checkJSON(t, "--strict", servicesRoot)
	var exit *ExitError
	require.ErrorAs(t, err, &exit)
	assert.Equal(t, 1, exit.Code)
	assert.EqualError(t, err, "check found 1 warning, which --strict refuses")
	assert.False(t, report.OK)
	assert.Equal(t, 0, report.Errors)
	assert.Equal(t, 1, report.Warnings)
}

// TestCheckStrictPassesAnAcceptedWarning: a warning the file names is
// still reported, with its reason, and fails nothing.
func TestCheckStrictPassesAnAcceptedWarning(t *testing.T) {
	servicesRoot := writeWarningService(t)
	writeAccepted(t, servicesRoot, `{"accepted": [{"service": "temp-api", "message": "omits temp-api.Tenant.name", "reason": "the name is private"}]}`)

	report, err := checkJSON(t, "--strict", servicesRoot)
	require.NoError(t, err)
	assert.True(t, report.OK)
	assert.Equal(t, 1, report.Warnings)
	assert.Equal(t, 1, report.Accepted)
	require.Len(t, report.Diagnostics, 1)
	assert.Equal(t, "the name is private", report.Diagnostics[0].Accepted)

	out, err := runCheckCommand(t, "--strict", servicesRoot)
	require.NoError(t, err)
	assert.Contains(t, out, "warning (accepted: the name is private): ")
	assert.Contains(t, out, ": ok, 1 warning (1 accepted)")
}

// TestCheckReportsAnAcceptedWarningNothingDraws: an entry of another
// service, or of a message no warning holds, is a warning of the file, but
// not in a check of one service, which cannot tell.
func TestCheckReportsAnAcceptedWarningNothingDraws(t *testing.T) {
	servicesRoot := writeWarningService(t)
	writeAccepted(t, servicesRoot, `{"accepted": [
		{"service": "temp-api", "message": "omits temp-api.Tenant.name", "reason": "private"},
		{"service": "other-api", "message": "omits temp-api.Tenant.name", "reason": "stale"}
	]}`)

	report, err := checkJSON(t, "--strict", servicesRoot)
	require.Error(t, err)
	assert.Equal(t, 2, report.Warnings)
	assert.Equal(t, 1, report.Accepted)
	last := report.Diagnostics[len(report.Diagnostics)-1]
	assert.Contains(t, last.File, acceptedWarningsFile)
	assert.Contains(t, last.Message, "service other-api has no warning")

	report, err = checkJSON(t, "--strict", filepath.Join(servicesRoot, "temp-api"))
	require.NoError(t, err)
	assert.Equal(t, 1, report.Warnings)
}

// TestCheckRefusesAMalformedAcceptedWarningsFile: the file is read
// strictly, and each entry gives its three members.
func TestCheckRefusesAMalformedAcceptedWarningsFile(t *testing.T) {
	for name, tc := range map[string]struct{ content, want string }{
		"no JSON":          {`accepted`, "invalid character"},
		"an unknown key":   {`{"accept": []}`, `unknown field "accept"`},
		"no reason":        {`{"accepted": [{"service": "temp-api", "message": "omits"}]}`, "accepted[0] has no reason"},
		"no message":       {`{"accepted": [{"service": "temp-api", "reason": "r"}]}`, "accepted[0] has no message"},
		"null":             {`{"accepted": [null]}`, "accepted[0] is null"},
		"a second value":   {`{"accepted": []} {}`, "more than one JSON value"},
		"a blank, service": {`{"accepted": [{"service": " ", "message": "m", "reason": "r"}]}`, "accepted[0] has no service"},
	} {
		t.Run(name, func(t *testing.T) {
			servicesRoot := writeWarningService(t)
			writeAccepted(t, servicesRoot, tc.content)
			report, err := checkJSON(t, servicesRoot)
			require.Error(t, err)
			assert.Equal(t, 1, report.Errors)
			assert.Contains(t, report.Diagnostics[len(report.Diagnostics)-1].Message, tc.want)
		})
	}
}
