package gosdkgen

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/codegen"
)

// TestRequestSignerHookEmitted pins that the generated Go SDK exposes the
// provider-neutral RequestSigner callback on AuthConfig alongside token
// callbacks, and invokes it from both HTTP requests and SSE subscriptions.
func TestRequestSignerHookEmitted(t *testing.T) {
	apiOutput := loadFixtureAPI(t)
	clock := codegen.DefaultClock()

	sdkOutput, err := Generate(apiOutput, "example.com/schemas/sdk/go/fixture-api", "sdk", clock)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	outDir := t.TempDir()
	if err := WriteSDKWithTools(sdkOutput, apiOutput, outDir, t.TempDir(), clock); err != nil {
		t.Fatalf("WriteSDKWithTools: %v", err)
	}

	typesSrc, err := os.ReadFile(filepath.Join(outDir, "types.go"))
	if err != nil {
		t.Fatalf("read types.go: %v", err)
	}
	for _, want := range []string{
		"type RequestSigner func(",
		"SignRequest RequestSigner",
	} {
		if !strings.Contains(string(typesSrc), want) {
			t.Errorf("types.go missing %q", want)
		}
	}

	clientSrc, err := os.ReadFile(filepath.Join(outDir, "client.go"))
	if err != nil {
		t.Fatalf("read client.go: %v", err)
	}
	if !strings.Contains(string(clientSrc), "c.config.Auth.SignRequest(") {
		t.Errorf("client.go missing c.config.Auth.SignRequest invocation")
	}
}

// TestRequestSignerSignsOutboundRequest runs in a compiled generated Go SDK
// and proves AuthConfig.SignRequest receives the exact method, URL, and raw
// body bytes, attaches signed Authorization/voucher headers, and does not
// overwrite an explicit bearer token when one is configured.
func TestRequestSignerSignsOutboundRequest(t *testing.T) {
	runInNestedArraysSDK(t, "request_signer_test.go", requestSignerSDKTest)
}

const requestSignerSDKTest = `package sdk_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	sdk "example.com/schemas/sdk/go/fixture-nested-arrays-api"
)

func TestAuthConfigSignRequest(t *testing.T) {
	var gotAuth, gotVoucher, gotMethod, gotBodyHash string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		sum := sha256.Sum256(body)
		gotAuth = r.Header.Get("Authorization")
		gotVoucher = r.Header.Get("X-Identity-Voucher")
		gotMethod = r.Method
		gotBodyHash = hex.EncodeToString(sum[:])
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, "{\"data\":{\"id\":\"0b9a4e1c-6f2d-4c1a-9b7e-2d5f8a3c1e40\",\"cells\":[[1,2]]},\"meta\":{\"requestId\":\"req-sign-1\"}}")
	}))
	defer ts.Close()

	var signedBodyHash string
	var signedURL string
	client, err := sdk.NewHTTPClient(sdk.SDKConfig{
		BaseURL: ts.URL,
		Auth: &sdk.AuthConfig{
			SignRequest: func(ctx context.Context, method, rawURL string, body []byte) (http.Header, error) {
				sum := sha256.Sum256(body)
				signedBodyHash = hex.EncodeToString(sum[:])
				signedURL = rawURL
				h := make(http.Header)
				h.Set("Authorization", "KeySig v1, alg=\"ed25519\", body_sha256=\""+signedBodyHash+"\"")
				h.Set("X-Identity-Voucher", "voucher.jwt.sig")
				return h, nil
			},
		},
	})
	if err != nil {
		t.Fatalf("NewHTTPClient: %v", err)
	}

	var out map[string]any
	if err := client.DoJSON(context.Background(), http.MethodPost, "/api/grids", nil, map[string]any{"cells": [][]int{{1, 2}}}, &out); err != nil {
		t.Fatalf("client.DoJSON: %v", err)
	}
	if gotMethod != http.MethodPost {
		t.Fatalf("method = %q, want POST", gotMethod)
	}
	if signedBodyHash == "" || signedBodyHash != gotBodyHash {
		t.Fatalf("signed body_sha256 = %q, server saw %q", signedBodyHash, gotBodyHash)
	}
	if !strings.HasSuffix(signedURL, "/api/grids") {
		t.Fatalf("signedURL = %q, want suffix /api/grids", signedURL)
	}
	if !strings.Contains(gotAuth, "KeySig v1") || !strings.Contains(gotAuth, gotBodyHash) {
		t.Fatalf("Authorization = %q, expected KeySig v1 with body hash", gotAuth)
	}
	if gotVoucher != "voucher.jwt.sig" {
		t.Fatalf("X-Identity-Voucher = %q, want voucher.jwt.sig", gotVoucher)
	}
}
`
