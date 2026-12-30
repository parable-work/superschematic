package cli

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// formulasCheckDB is shop-db with a formula field, total, that gives source.
func formulasCheckDB(source string) map[string]string {
	files := migrateDB(orderIDField, `{"name": "quantity", "typeRef": {"name": "number"}, "required": true}`,
		`{"name": "price", "typeRef": {"name": "number"}}`, `{"name": "total", "typeRef": {"name": "number"}}`)
	const role = `"role": "DBTable", `
	files["src/shop.schema.json"] = strings.Replace(files["src/shop.schema.json"], role, role+`"behaviors": [{"name": "Formulas", "implements": true, "config": {
		"permission": "orders.compute", "fields": {"total": {"from": ["quantity", "price"], "source": "`+source+`"}}}}], `, 1)
	return files
}

// check and build report a formula's source that does not fit its fields
// (#1314), with the place in the source, and build writes nothing.
func TestFormulasCheckReportsASource(t *testing.T) {
	servicesRoot := writeSchemasRoot(t, t.TempDir(), map[string]map[string]string{
		"shop-db": formulasCheckDB("({ quantity, price }) => quantity * price"),
	})
	const want = "type Order: behavior Formulas config: fields: total's source, line 1, column 37: 'price' is possibly 'undefined'."
	report, err := checkJSON(t, servicesRoot)
	require.Error(t, err)
	assert.Equal(t, []checkDiagnostic{{
		Service: "shop-db", File: filepath.Join(servicesRoot, "shop-db", "src", "shop.schema.json"), Severity: "error", Message: want,
	}}, report.Diagnostics)

	out := filepath.Join(t.TempDir(), "out")
	root := New(Config{})
	root.SetOut(new(bytes.Buffer))
	root.SetErr(new(bytes.Buffer))
	root.SetArgs([]string{"build", filepath.Join(servicesRoot, "shop-db"), "--out", out})
	require.ErrorContains(t, root.Execute(), want)
	assert.NoDirExists(t, out)
}

// A plan from a version whose source has a type error is how the error is
// put right (#1314): the previous version's sources are not checked, and
// the new one's are.
func TestFormulasCheckPlansAwayFromASource(t *testing.T) {
	const wrong, right = "({ quantity, price }) => quantity * price", "({ quantity, price = 0 }) => quantity * price"
	before := writeSchemasRoot(t, t.TempDir(), map[string]map[string]string{"shop-db": formulasCheckDB(wrong)})
	after := writeSchemasRoot(t, t.TempDir(), map[string]map[string]string{"shop-db": formulasCheckDB(right)})
	_, _, err := runMigratePlanCmd(t, filepath.Join(after, "shop-db"), "--from", filepath.Join(before, "shop-db"), "--format", "json")
	require.NoError(t, err)
	_, _, err = runMigratePlanCmd(t, filepath.Join(before, "shop-db"), "--from", filepath.Join(after, "shop-db"), "--format", "json")
	require.ErrorContains(t, err, "total's source, line 1, column 37")
}
