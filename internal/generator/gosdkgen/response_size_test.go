package gosdkgen

import "testing"

// TestResponseSizeOverTheLimitIsErrResponseTooLarge runs responseSizeSDKTest
// in the generated SDK. A response body larger than MaxResponseSize fails
// the call with an error that errors.Is reports as ErrResponseTooLarge and
// that names the limit; a body at the limit decodes.
func TestResponseSizeOverTheLimitIsErrResponseTooLarge(t *testing.T) {
	runInNestedArraysSDK(t, "response_size_test.go", responseSizeSDKTest)
}

// responseSizeSDKTest runs in the generated SDK module, in the SDK's own
// package.
const responseSizeSDKTest = `package sdk

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"example.com/schemas/sdk/go/fixture-nested-arrays-api/namespaces"
)

const responseSizeGridID = "0b9a4e1c-6f2d-4c1a-9b7e-2d5f8a3c1e40"

const responseSizeGrid = "{\"data\":{\"id\":\"" + responseSizeGridID + "\",\"labels\":[[\"a\"]],\"shades\":[],\"polygons\":[]},\"meta\":{\"requestId\":\"req-1\"}}"

func replaceLabelsWithin(t *testing.T, limit int64) error {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, responseSizeGrid)
	}))
	defer server.Close()
	client, err := New(SDKConfig{BaseURL: server.URL, MaxResponseSize: limit})
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.GridNamespace.ReplaceLabels(context.Background(), responseSizeGridID, namespaces.GridReplaceLabelsInput{
		Labels: [][]string{{"a"}},
	})
	return err
}

func TestAResponseOverTheLimitIsErrResponseTooLarge(t *testing.T) {
	limit := int64(len(responseSizeGrid) - 1)
	err := replaceLabelsWithin(t, limit)
	if !errors.Is(err, ErrResponseTooLarge) {
		t.Fatalf("err = %v, want ErrResponseTooLarge", err)
	}
	if want := fmt.Sprintf("of %d bytes", limit); !strings.Contains(err.Error(), want) {
		t.Fatalf("err = %q, want it to name the limit (%q)", err, want)
	}
}

func TestAResponseAtTheLimitDecodes(t *testing.T) {
	if err := replaceLabelsWithin(t, int64(len(responseSizeGrid))); err != nil {
		t.Fatal(err)
	}
}
`
