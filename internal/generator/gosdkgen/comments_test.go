package gosdkgen

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/apigen/sessionauth"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/typegen"
	"github.com/parable-work/superschematic/internal/goldentest"
	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
	"github.com/parable-work/superschematic/registry"
)

// commentsService is the API that serves fixture-comments-db's tables'
// behavior operations, Comments' with its per-reader view among them
// (#713).
const commentsService = "fixture-comments-api"

// loadCommentsAPI loads fixture-comments-api and its database, and
// generates its API output.
func loadCommentsAPI(t *testing.T) (*ir.Schema, *ir.Schema, *apigen.APIOutput) {
	t.Helper()
	load := func(name string) *ir.Schema {
		schema, err := loader.LoadService(filepath.Join(fixturesDir, name))
		if err != nil {
			t.Fatalf("load %s: %v", name, err)
		}
		return schema
	}
	schema, db := load(commentsService), load("fixture-comments-db")
	apiOutput, err := apigen.Generate(schema, apigen.Options{
		Provider:     sessionauth.Provider{},
		SchemaName:   commentsService,
		ModulePath:   "example.com/schemas/api/" + commentsService,
		TypesModule:  "example.com/schemas/types/go/" + commentsService,
		Dependencies: map[string]*ir.Schema{"fixture-comments-db": db},
		Clock:        nestedArraysClock,
	})
	if err != nil {
		t.Fatalf("apigen.Generate: %v", err)
	}
	return schema, db, apiOutput
}

// TestCommentsSDKGolden pins every file of the Go SDK for
// fixture-comments-api: Comments' view, the caller's per-reader fields of a
// row (#713), is a method of the use's struct beside its operations,
// TicketCommentsNamespace.Comments.View(ctx, id). Regenerate with:
// go test ./internal/generator/gosdkgen -run TestCommentsSDKGolden -update
func TestCommentsSDKGolden(t *testing.T) {
	_, _, apiOutput := loadCommentsAPI(t)
	root := t.TempDir()
	sdkDir := filepath.Join(root, "sdk", "go", commentsService)
	typesDir := filepath.Join(root, "types", "go", commentsService)
	if err := os.MkdirAll(typesDir, 0o755); err != nil {
		t.Fatal(err)
	}
	sdkOutput, err := Generate(apiOutput, "example.com/schemas/sdk/go/"+commentsService, "sdk", nestedArraysClock)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if err := WriteSDKWithTools(sdkOutput, apiOutput, sdkDir, typesDir, nestedArraysClock); err != nil {
		t.Fatalf("WriteSDKWithTools: %v", err)
	}
	goldentest.Tree(t, sdkDir, filepath.Join("testdata", "golden", commentsService))

	views := 0
	for _, ns := range sdkOutput.Namespaces {
		for _, member := range ns.Members {
			for _, ep := range member.Endpoints {
				if ep.MethodName == "View" {
					views++
				}
			}
		}
	}
	if views == 0 {
		t.Error("no namespace's Comments member has View")
	}
}

// TestCommentsSDKBuildsAndViews builds the Go SDK of fixture-comments-api
// over the types modules of the API and its database, and runs a test in it
// against an httptest server: Comments.View gets the route under the key,
// sends no body, and returns the caller's unread, typed.
func TestCommentsSDKBuildsAndViews(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping compile check in -short mode")
	}
	schema, db, apiOutput := loadCommentsAPI(t)
	paths := testpaths.Local(t)
	root := t.TempDir()
	for _, tc := range []struct {
		name   string
		schema *ir.Schema
		deps   map[string]*ir.Schema
	}{
		{"fixture-comments-db", db, nil},
		{commentsService, schema, map[string]*ir.Schema{"fixture-comments-db": db}},
	} {
		modules := map[string]string{}
		for dep := range tc.deps {
			modules[dep] = "example.com/schemas/types/go/" + dep
		}
		output, err := typegen.Generate(tc.schema, typegen.Options{
			SchemaName:        tc.name,
			ModulePath:        "example.com/schemas/types/go/" + tc.name,
			Dependencies:      tc.deps,
			DependencyModules: modules,
			Registry:          registry.New(naming.Default()),
			Clock:             nestedArraysClock,
		})
		if err != nil {
			t.Fatalf("typegen.Generate %s: %v", tc.name, err)
		}
		dir := filepath.Join(root, "types", "go", tc.name)
		if err := typegen.SetReplacePaths(output, paths, dir); err != nil {
			t.Fatal(err)
		}
		if err := typegen.WriteTypes(output, dir); err != nil {
			t.Fatal(err)
		}
	}
	sdkDir := filepath.Join(root, "sdk", "go", commentsService)
	sdkOutput, err := Generate(apiOutput, "example.com/schemas/sdk/go/"+commentsService, "sdk", nestedArraysClock)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if err := WriteSDKWithTools(sdkOutput, apiOutput, sdkDir, filepath.Join(root, "types", "go", commentsService), nestedArraysClock); err != nil {
		t.Fatalf("WriteSDKWithTools: %v", err)
	}
	if err := os.WriteFile(filepath.Join(sdkDir, "comments_view_test.go"), []byte(commentsViewSDKTest), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"mod", "tidy"},
		{"build", "./..."},
		{"vet", "./..."},
		{"test", "-count=1", "./..."},
	} {
		cmd := exec.Command("go", args...)
		cmd.Dir = sdkDir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("go %s in the generated SDK: %v\n%s", strings.Join(args, " "), err, out)
		}
	}
}

// commentsViewSDKTest runs in the generated SDK module against an httptest
// server that answers a view's result in the envelope.
const commentsViewSDKTest = `package sdk_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	sdk "example.com/schemas/sdk/go/fixture-comments-api"
)

const id = "0b9a4e1c-6f2d-4c1a-9b7e-2d5f8a3c1e40"

func TestCommentsView(t *testing.T) {
	var method, path string
	var body []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method, path = r.Method, r.URL.Path
		body, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, ` + "`" + `{"data":{"unread":3},"meta":{"requestId":"req-1"}}` + "`" + `)
	}))
	defer server.Close()
	client, err := sdk.New(sdk.SDKConfig{BaseURL: server.URL})
	if err != nil {
		t.Fatal(err)
	}
	result, err := client.TicketCommentsNamespace.Comments.View(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if method != http.MethodGet || path != "/api/ticket/"+id+"/comments/view" || len(body) != 0 {
		t.Errorf("request = %s %s %q", method, path, body)
	}
	if result.Unread != 3 {
		t.Errorf("result = %+v, want unread 3", result)
	}
}
`
