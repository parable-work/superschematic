package loader

import (
	"strings"
	"testing"
)

func TestLoadServiceDataLocations(t *testing.T) {
	for _, tc := range []struct {
		path, body, want string
	}{
		{"src/single.schema.yaml", `kind: OperationSet
name: Catalog
auth: true
operations: []
`, "src/single.schema.yaml:2:1: Catalog: @auth on a class"},
		{"src/document.schema.yaml", `operationSets:
  - name: Account
    userSessions: {}
    operations:
      - httpMethod: GET
        name: whoami
        typeRef: {name: string}
        required: true
`, "src/document.schema.yaml:6:9: Account: a @userSessions class has no members"},
		{"src/account.schema.json", `{
  "operationSets": [
    {"name": "Account", "operations": [{"name": "whoami", "typeRef": {"name": "string"}, "required": true, "httpMethod": "GET"}], "userSessions": {}}
  ]
}`, "src/account.schema.json: Account: a @userSessions class has no members"},
	} {
		t.Run(tc.path, func(t *testing.T) {
			dir := writeService(t, map[string]string{"schema.config.json": stockAPIConfig, tc.path: tc.body})
			_, err := LoadService(dir)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("LoadService = %v, want an error containing %q", err, tc.want)
			}
		})
	}
}

func TestLoadDocumentsDataLocations(t *testing.T) {
	docs := sourcedDocuments(t, `{"name":"stock-api","kind":"API"}`, `{
  "name":"stock-api","kind":"API",
  "operationSets":[{"name":"Catalog","auth":true,"operations":[]}]
}`)
	docs[1].Source = "request/catalog"
	_, err := LoadDocuments(docs)
	if want := "request/catalog: Catalog: @auth on a class"; err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("LoadDocuments = %v, want an error containing %q", err, want)
	}
}
