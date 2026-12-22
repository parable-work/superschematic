package rustsdkgen

import (
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/apigen/sessionauth"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/rustgen"
	"github.com/parable-work/superschematic/internal/testpaths"
	"github.com/parable-work/superschematic/loader"
)

// TestRichTypeSDKCrateBuilds generates the types crate and the SDK crate of
// apigen's rich-type-api and runs cargo clippy and richTypeSDKTest on it:
// the SDK reaches the server with a document (#1348), and refuses one that
// is no document before the request.
func TestRichTypeSDKCrateBuilds(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping cargo build in -short mode")
	}
	cargoPath, err := exec.LookPath("cargo")
	if err != nil {
		t.Skip("cargo not available; skipping the Rust SDK build")
	}
	const service = "rich-type-api"
	schema, err := loader.LoadService(filepath.Join("..", "apigen", "testdata", "services", service))
	if err != nil {
		t.Fatal(err)
	}
	apiOutput, err := apigen.Generate(schema, apigen.Options{Provider: sessionauth.Provider{}, SchemaName: service, Clock: nestedArraysClock})
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	typesDir := filepath.Join(root, "types", "rust", service)
	sdkDir := filepath.Join(root, "sdk", "rust", service)
	typesOutput, err := rustgen.Generate(schema, rustgen.Options{SchemaName: service, Clock: nestedArraysClock})
	if err != nil {
		t.Fatal(err)
	}
	if err := rustgen.WriteTypes(typesOutput, typesDir); err != nil {
		t.Fatal(err)
	}
	sdkOutput, err := Generate(apiOutput, naming.Default().RustSDKCrate(service), naming.Default().RustTypesCrate(service), nestedArraysClock)
	if err != nil {
		t.Fatal(err)
	}
	if err := WriteSDKWithTools(sdkOutput, apiOutput, sdkDir, typesDir, nestedArraysClock); err != nil {
		t.Fatal(err)
	}
	appendToFile(t, filepath.Join(sdkDir, "Cargo.toml"), "\n[dev-dependencies]\ntokio = { version = \"1\", features = [\"macros\", \"rt\"] }\n\n"+testpaths.RustPatch(testpaths.Local(t), naming.Default()))
	writeFile(t, filepath.Join(sdkDir, "tests", "rich_type.rs"), richTypeSDKTest)
	cargoClippyAndTest(t, cargoPath, sdkDir)
}

const richTypeSDKTest = `use schemas_rich_type_api_sdk::types::Memo;
use schemas_rich_type_api_sdk::{ClientConfig, RichTypeApiSdk};
use serde_json::json;

fn memo(body: serde_json::Value) -> Memo {
    serde_json::from_value(json!({"title": "Plan", "body": body})).unwrap()
}

#[tokio::test]
async fn a_document_passes_the_inputs_schema() {
    // Nothing listens there: a request the SDK sends fails to connect.
    let sdk = RichTypeApiSdk::new(ClientConfig::with_base_url("http://127.0.0.1:9".to_string(), None, None)).unwrap();
    let good = memo(json!({"type": "doc", "content": [{"type": "paragraph", "content": [{"type": "text", "text": "Hi"}]}]}));
    assert_eq!(good.body.plain_text(), "Hi");
    let sent = sdk.memos.save_memo(good, None).await.unwrap_err().to_string();
    assert!(!sent.contains("body"), "{sent}");
    let refused = sdk.memos.save_memo(memo(json!({"type": "doc", "content": [{"type": "nope"}]})), None).await.unwrap_err().to_string();
    assert!(refused.contains("body.content[0].type"), "{refused}");
}
`
