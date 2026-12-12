package pysdkgen

import (
	"path/filepath"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/apigen/sessionauth"
	"github.com/parable-work/superschematic/internal/goldentest"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
)

// commentsService is the API that serves fixture-comments-db's tables'
// behavior operations, Comments' with its per-reader view among them
// (#713).
const commentsService = "fixture-comments-api"

// TestCommentsSDKGolden pins every file of the Python SDK for
// fixture-comments-api: Comments' view, the caller's per-reader fields of a
// row (#713), is a method of the use's class beside its operations,
// sdk.ticket_comments.comments.view(id), a GET with no body. Regenerate
// with:
// go test ./internal/generator/pysdkgen -run TestCommentsSDKGolden -update
func TestCommentsSDKGolden(t *testing.T) {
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
		Dependencies: map[string]*ir.Schema{"fixture-comments-db": db},
		Clock:        nestedArraysClock,
	})
	if err != nil {
		t.Fatalf("apigen.Generate: %v", err)
	}
	sdkOutput, err := Generate(apiOutput, "", "", nestedArraysClock)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	outDir := t.TempDir()
	if err := WriteSDK(sdkOutput, outDir); err != nil {
		t.Fatalf("WriteSDK: %v", err)
	}
	goldentest.Tree(t, outDir, filepath.Join("testdata", "golden", commentsService))

	views := 0
	for _, ns := range sdkOutput.Namespaces {
		for _, member := range ns.Members {
			for _, ep := range member.Endpoints {
				if ep.MethodName == "view" && ep.HTTPMethod == "GET" {
					views++
				}
			}
		}
	}
	if views == 0 {
		t.Error("no namespace's Comments member has a GET view")
	}
}
