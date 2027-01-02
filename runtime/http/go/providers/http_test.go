package providers

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestProviderClientPolicy(t *testing.T) {
	supplied := &http.Client{}
	client := (Context{HTTP: supplied}).HTTPClient()
	if supplied.Timeout != 0 || supplied.CheckRedirect != nil || client.Timeout != 30*time.Second {
		t.Fatal("provider client mutated its input or lost its timeout")
	}
	other := &http.Client{Timeout: 5 * time.Second}
	if got := (Context{HTTP: client}).HTTPClient(other); got.Timeout != other.Timeout {
		t.Fatal("client override ignored")
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/start" {
			t.Error("followed redirect")
			return
		}
		http.Redirect(w, r, "/unexpected", http.StatusTemporaryRedirect)
	}))
	defer server.Close()
	res, err := DoJSON(t.Context(), client, http.MethodGet, server.URL+"/start", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	var failed *HTTPStatusError
	if !errors.As(CheckHTTPStatus("relay", res.StatusCode), &failed) || failed.StatusCode != 307 {
		t.Fatalf("redirect status not surfaced: %+v", failed)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := DoJSON(ctx, client, http.MethodGet, server.URL, nil, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("request cancellation: %v", err)
	}
}

func TestProviderCallbackFormat(t *testing.T) {
	const body = "The quick brown fox jumps over the lazy dog"
	const signature = "f7bc83f430538424b13298e6aa6fb143ef4d59a14946175997479dbc2d1a3cd8"
	if !VerifyHMACSHA256Hex("key", body, signature) || VerifyHMACSHA256Hex("key", body+" ", signature) {
		t.Fatal("expected only the signed bytes to verify")
	}
	for _, s := range []string{"", signature[:62], strings.ToUpper(signature), signature[:63] + "g", signature[:63] + "0"} {
		if VerifyHMACSHA256Hex("key", body, s) {
			t.Fatal("accepted an invalid signature")
		}
	}
	at, err := ParseRFC3339("2026-11-25T13:00:00.123+01:00")
	if err != nil || at.UTC().Format(time.RFC3339Nano) != "2026-11-25T12:00:00.123Z" {
		t.Fatalf("offset: %v, %v", at, err)
	}
	for _, s := range []string{"2026-11-25", "2026-02-30T12:00:00Z", "1720000000"} {
		if _, err := ParseRFC3339(s); err == nil {
			t.Errorf("accepted %q", s)
		}
	}
}
