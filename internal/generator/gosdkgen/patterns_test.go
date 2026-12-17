package gosdkgen

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/apigen/sessionauth"
	"github.com/parable-work/superschematic/loader"
)

// patternsService is an API whose two namespaces check query parameters
// against patterns: both check code's, on a value in one and a list's items
// in the other. ahead's is a lookahead, which ECMAScript compiles and Go's
// regexp does not.
const patternsService = "patterns-api"

const patternsSchemaYAML = `name: patterns-api
kind: API
scalars:
  Identity.UUID:
    name: Identity.UUID
    languagePrimitive: string
operationSets:
  - name: PartQueries
    operations:
      - name: countParts
        typeRef: { name: number }
        required: true
        httpMethod: GET
        restPath: "parts/count"
        arguments:
          - name: code
            typeRef: { name: string }
            isQuery: true
            validatePattern: '^[a-z]{2}\d+"?$'
          - name: ahead
            typeRef: { name: string }
            isQuery: true
            validatePattern: "^(?=a)a+$"
          # The types module holds this scalar; it must not be empty.
          - name: id
            typeRef: { name: Identity.UUID }
            isQuery: true
  - name: OrderQueries
    operations:
      - name: countOrders
        typeRef: { name: number }
        required: true
        httpMethod: GET
        restPath: "orders/count"
        arguments:
          - name: codes
            typeRef: { name: string, isArray: true }
            isQuery: true
            validatePattern: '^[a-z]{2}\d+"?$'
`

// TestSDKChecksQueryPatterns: the SDK declares one variable for a pattern
// two namespaces check, and patternsSDKTest passes in the generated SDK: a
// value the pattern matches is sent, one it does not is refused, and a
// pattern Go's regexp cannot compile refuses every value without a panic,
// from several goroutines at once.
func TestSDKChecksQueryPatterns(t *testing.T) {
	dir := filepath.Join(t.TempDir(), patternsService)
	if err := os.MkdirAll(filepath.Join(dir, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "schema.config.json"), []byte(`{"name": "patterns-api", "kind": "API", "outputs": {}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "src", "patterns.schema.yaml"), []byte(patternsSchemaYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	schema, err := loader.LoadService(dir)
	if err != nil {
		t.Fatal(err)
	}
	apiOutput, err := apigen.Generate(schema, apigen.Options{
		Provider:    sessionauth.Provider{},
		SchemaName:  patternsService,
		ModulePath:  "example.com/schemas/api/" + patternsService,
		TypesModule: "example.com/schemas/types/go/" + patternsService,
		Clock:       nestedArraysClock,
	})
	if err != nil {
		t.Fatal(err)
	}
	sdkOutput := runInSDK(t, schema, apiOutput, patternsService, "patterns_test.go", patternsSDKTest)
	if len(sdkOutput.QueryPatterns) != 2 {
		t.Errorf("QueryPatterns = %q, want 2", sdkOutput.QueryPatterns)
	}
}

const patternsSDKTest = `package sdk_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	sdk "example.com/schemas/sdk/go/patterns-api"
	"example.com/schemas/sdk/go/patterns-api/namespaces"
)

func TestQueryPatterns(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, ` + "`" + `{"data":3,"meta":{"requestId":"req-1"}}` + "`" + `)
	}))
	t.Cleanup(server.Close)
	client, err := sdk.New(sdk.SDKConfig{BaseURL: server.URL})
	if err != nil {
		t.Fatal(err)
	}
	text := func(s string) *string { return &s }
	countParts := func(query *namespaces.PartCountPartsQueryParams) error {
		_, err := client.PartNamespace.CountParts(context.Background(), query)
		return err
	}
	countOrders := func(codes ...string) error {
		_, err := client.OrderNamespace.CountOrders(context.Background(), &namespaces.OrderCountOrdersQueryParams{Codes: codes})
		return err
	}
	refused := func(err error, path string) {
		t.Helper()
		var validation *namespaces.ValidationError
		if !errors.As(err, &validation) {
			t.Errorf("err = %v, want a validation error at %s", err, path)
			return
		}
		if got := validation.Errors.GetFieldErrors(path); len(got) != 1 || got[0].Validator != "pattern" {
			t.Errorf("errors at %s = %v, want the pattern's", path, got)
		}
	}

	start := make(chan struct{})
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			<-start
			if err := countParts(&namespaces.PartCountPartsQueryParams{Code: text("ab1\"")}); err != nil {
				t.Errorf("a code the pattern matches: %v", err)
			}
			if err := countOrders("ab1", "cd2"); err != nil {
				t.Errorf("codes the pattern matches: %v", err)
			}
			refused(countParts(&namespaces.PartCountPartsQueryParams{Code: text("1")}), "code")
			refused(countOrders("ab1", "1"), "codes[1]")
			refused(countParts(&namespaces.PartCountPartsQueryParams{Ahead: text("aa")}), "ahead")
		})
	}
	close(start)
	wg.Wait()
}
`
