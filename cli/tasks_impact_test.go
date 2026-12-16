package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestTasksImpactFromCompiledService(t *testing.T) {
	root := t.TempDir()
	const schema = `name: shop
kind: API
types:
  Result:
    name: Result
    role: APIView
    fields:
      - { name: message, typeRef: { name: string }, required: true }
operationSets:
  - name: Writes
    operations:
      - name: put
        typeRef: { name: Result }
        permissions: [write, manage]
        httpMethod: POST
        restPath: put
`
	compile := func(name, src string) string {
		t.Helper()
		writeTasksFiles(t, root, map[string]string{
			"services/shop/schema.config.yaml":   "name: shop\nkind: API\noutputs: {}\n",
			"services/shop/src/shop.schema.yaml": src,
		})
		out, err := runTasks(t, "build", filepath.Join(root, "services/shop"), "--emit-ir")
		require.NoError(t, err)
		path := filepath.Join(root, name+".json")
		require.NoError(t, os.WriteFile(path, []byte(out), 0o600))
		return path
	}
	base := compile("base", schema)
	spaces := compile("spaces", "\n"+schema+"\n")
	changed := strings.Replace(schema, "required: true", "required: false", 1)
	head := compile("head", strings.Replace(changed, "write, manage", "write", 1))
	out, err := runTasks(t, "tasks", "impact", base, spaces)
	require.NoError(t, err)
	require.JSONEq(t, `{"version":1,"service":"shop","operations":[],"unknowns":[]}`, out)
	out, err = runTasks(t, "tasks", "impact", base, head)
	require.NoError(t, err)
	require.JSONEq(t, `{"version":1,"service":"shop","operations":[
        {"set":"Writes","name":"put","changes":[
            {"kind":"field_optional","side":"response","type":"Result","field":"message"},
            {"kind":"permissions_changed"}
        ]}
    ],"unknowns":[]}`, out)
	again, err := runTasks(t, "tasks", "impact", base, head)
	require.NoError(t, err)
	require.Equal(t, out, again)
}

func TestTasksImpactRejectsUnreadableIR(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "invalid.json")
	for _, src := range []string{
		`{} {}`,
		`{"name":"shop","kind":"API","futureMetadata":true}`,
		`{"name":"shop","kind":"API","operationSets":[null]}`,
	} {
		require.NoError(t, os.WriteFile(path, []byte(src), 0o600))
		out, err := runTasks(t, "tasks", "impact", path, path)
		require.Error(t, err)
		require.Empty(t, out)
	}
}
