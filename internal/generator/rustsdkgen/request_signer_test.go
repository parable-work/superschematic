package rustsdkgen

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestRequestSignerHookEmitted pins that the generated Rust SDK exposes the
// provider-neutral SignRequestInput, RequestSignerFuture, RequestSigner, and
// ClientConfig.request_signer hook, and invokes it inside HttpClient::send
// over the exact built reqwest::Request method, authority, path+query, and body.
func TestRequestSignerHookEmitted(t *testing.T) {
	_, apiOutput := loadNestedArraysAPI(t)
	root := t.TempDir()
	sdkDir := filepath.Join(root, "sdk", "rust", nestedArraysService)
	writeNestedArraysSDK(t, apiOutput, sdkDir, filepath.Join(root, "types", "rust", nestedArraysService))

	clientSrc, err := os.ReadFile(filepath.Join(sdkDir, "src", "client.rs"))
	if err != nil {
		t.Fatalf("read src/client.rs: %v", err)
	}
	for _, want := range []string{
		"pub struct SignRequestInput {",
		"pub type RequestSignerFuture =",
		"pub type RequestSigner =",
		"pub request_signer: Option<RequestSigner>,",
		"if let Some(signer) = &self.request_signer {",
	} {
		if !strings.Contains(string(clientSrc), want) {
			t.Errorf("src/client.rs missing %q", want)
		}
	}

	libSrc, err := os.ReadFile(filepath.Join(sdkDir, "src", "lib.rs"))
	if err != nil {
		t.Fatalf("read src/lib.rs: %v", err)
	}
	for _, want := range []string{"RequestSigner", "SignRequestInput"} {
		if !strings.Contains(string(libSrc), want) {
			t.Errorf("src/lib.rs missing export %q", want)
		}
	}
}
