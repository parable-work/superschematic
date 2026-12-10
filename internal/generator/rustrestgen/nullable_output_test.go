package rustrestgen

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/rustgen"
	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
)

// TestNullableOutputOperationEmitsOptionAndSerializesNull verifies that an
// operation returning Nullable<T> generates Result<Option<T>, ApiError> on the
// Rust implementation trait and answers 200 {"data": null, "meta": ...} when
// the implementation returns Ok(None), matching sdk-rust's Option<T> decoding.
func TestNullableOutputOperationEmitsOptionAndSerializesNull(t *testing.T) {
	schema := &ir.Schema{
		Name: "nullable-claim-api",
		Kind: ir.SchemaKindAPI,
		Types: map[string]*ir.TypeDef{
			"ClaimView": {
				Name: "ClaimView",
				Role: ir.RoleAPIView,
				Fields: []*ir.FieldDef{
					{Name: "id", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
				},
			},
		},
		OperationSets: []*ir.OperationSet{
			{
				Name: "Queue",
				Operations: []*ir.FieldDef{
					{
						Name:       "nextClaim",
						HTTPMethod: "POST",
						RestPath:   "queue/claim",
						Public:     true,
						TypeRef:    ir.TypeRef{Name: "ClaimView"},
						Required:   false,
					},
					{
						Name:       "getClaim",
						HTTPMethod: "GET",
						RestPath:   "queue/claim/{id}",
						Public:     true,
						TypeRef:    ir.TypeRef{Name: "ClaimView"},
						Required:   true,
						Arguments: []*ir.ArgumentDef{
							{Name: "id", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
						},
					},
				},
			},
		},
	}

	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	typesDir := filepath.Join(root, "types", "rust", schema.Name)
	apiDir := filepath.Join(root, "api", schema.Name)

	typesOutput, err := rustgen.Generate(schema, rustgen.Options{SchemaName: schema.Name, Clock: nestedArraysClock})
	if err != nil {
		t.Fatalf("rustgen.Generate: %v", err)
	}
	if err := rustgen.WriteTypes(typesOutput, typesDir); err != nil {
		t.Fatalf("rustgen.WriteTypes: %v", err)
	}
	output, err := generateFrom(schema, apiSource{}, Options{
		SchemaName: schema.Name,
		TypesCrate: naming.Default().RustTypesCrate(schema.Name),
		TypesDir:   typesDir,
		OutputDir:  apiDir,
		Clock:      nestedArraysClock,
	})
	if err != nil {
		t.Fatalf("generateFrom: %v", err)
	}

	var gotNext, gotGet string
	for _, ep := range output.Endpoints {
		switch ep.Name {
		case "nextClaim":
			gotNext = ep.OutputRustType
		case "getClaim":
			gotGet = ep.OutputRustType
		}
	}
	if gotNext != "Option<types::ClaimView>" {
		t.Fatalf("nextClaim OutputRustType = %q, want %q", gotNext, "Option<types::ClaimView>")
	}
	if gotGet != "types::ClaimView" {
		t.Fatalf("getClaim OutputRustType = %q, want %q", gotGet, "types::ClaimView")
	}

	paths := testpaths.Local(t)
	if err := SetReplacePaths(output, paths, apiDir); err != nil {
		t.Fatalf("SetReplacePaths: %v", err)
	}
	if err := WriteAPI(output, apiDir); err != nil {
		t.Fatalf("WriteAPI: %v", err)
	}

	interfacesBytes, err := os.ReadFile(filepath.Join(apiDir, "src", "interfaces.rs"))
	if err != nil {
		t.Fatal(err)
	}
	interfaces := string(interfacesBytes)
	wantSig := "async fn next_claim(&self, ctx: RequestContext) -> Result<Option<types::ClaimView>, ApiError>;"
	if !strings.Contains(interfaces, wantSig) {
		t.Fatalf("src/interfaces.rs missing nullable signature %q:\n%s", wantSig, interfaces)
	}

	if testing.Short() {
		return
	}
	cargoPath, err := exec.LookPath("cargo")
	if err != nil {
		t.Skip("cargo not available; skipping compile check")
	}

	cargoToml, err := os.ReadFile(filepath.Join(apiDir, "Cargo.toml"))
	if err != nil {
		t.Fatal(err)
	}
	cargoToml = append(cargoToml, []byte("\n"+testpaths.RustPatch(paths, naming.Default()))...)
	if err := os.WriteFile(filepath.Join(apiDir, "Cargo.toml"), cargoToml, 0o644); err != nil {
		t.Fatal(err)
	}

	testSrc := strings.NewReplacer(
		"API_CRATE", strings.ReplaceAll(output.CrateName, "-", "_"),
		"RUNTIME_CRATE", output.RuntimeCrateIdent,
	).Replace(nullableOutputHostlessTest)
	if err := os.MkdirAll(filepath.Join(apiDir, "tests"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(apiDir, "tests", "nullable_output.rs"), []byte(testSrc), 0o644); err != nil {
		t.Fatal(err)
	}

	targetDir := os.Getenv("CARGO_TARGET_DIR")
	if targetDir == "" {
		targetDir = filepath.Join(t.TempDir(), "target")
	}
	cmd := exec.Command(cargoPath, "test", "--no-default-features", "--test", "nullable_output")
	cmd.Dir = apiDir
	cmd.Env = append(os.Environ(), "CARGO_TARGET_DIR="+targetDir)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("cargo test nullable_output failed: %v\n%s", err, out)
	}
}

const nullableOutputHostlessTest = `use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::Arc;

use async_trait::async_trait;
use API_CRATE::{types, Api, Implementations, QueueGetClaimArgs, QueueImplementation};
use RUNTIME_CRATE::{ApiError, Bytes, RequestContext};

struct QueueImpl {
    empty: AtomicBool,
}

#[async_trait]
impl QueueImplementation for QueueImpl {
    async fn next_claim(&self, _ctx: RequestContext) -> Result<Option<types::ClaimView>, ApiError> {
        if self.empty.swap(false, Ordering::SeqCst) {
            Ok(None)
        } else {
            Ok(Some(types::ClaimView {
                id: "chk-1".to_string(),
            }))
        }
    }

    async fn get_claim(
        &self,
        _ctx: RequestContext,
        args: QueueGetClaimArgs,
    ) -> Result<types::ClaimView, ApiError> {
        Ok(types::ClaimView { id: args.id })
    }
}

#[test]
fn nullable_operation_returns_null_and_value_envelopes() {
    let api = Api::new(Implementations {
        queue: Arc::new(QueueImpl {
            empty: AtomicBool::new(true),
        }),
    });

    let req1 = http::Request::builder()
        .method("POST")
        .uri("/api/queue/claim")
        .body(Bytes::new())
        .unwrap();
    let resp1 = RUNTIME_CRATE::block_on(api.handle(req1));
    assert_eq!(resp1.status(), http::StatusCode::OK);
    let body1: serde_json::Value = serde_json::from_slice(resp1.body()).unwrap();
    assert!(body1["data"].is_null(), "expected data: null, got {body1}");
    assert!(body1["meta"]["requestId"].is_string());

    let req2 = http::Request::builder()
        .method("POST")
        .uri("/api/queue/claim")
        .body(Bytes::new())
        .unwrap();
    let resp2 = RUNTIME_CRATE::block_on(api.handle(req2));
    assert_eq!(resp2.status(), http::StatusCode::OK);
    let body2: serde_json::Value = serde_json::from_slice(resp2.body()).unwrap();
    assert_eq!(body2["data"]["id"], "chk-1");
}
`
