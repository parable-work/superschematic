package bucket

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestBucketEarlyRefreshFailure(t *testing.T) {
	var calls atomic.Int32
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1)%2 == 0 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		switch r.URL.Path {
		case "/aws":
			_, _ = fmt.Fprintf(w, `{"AccessKeyId":"key","SecretAccessKey":"secret","Token":"session","Expiration":%q}`, time.Now().Add(4*time.Minute).UTC().Format(time.RFC3339))
		case "/azure":
			_, _ = fmt.Fprint(w, `{"access_token":"short","expires_in":240}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer endpoint.Close()
	env := map[string]string{"AWS_CONTAINER_CREDENTIALS_FULL_URI": endpoint.URL + "/aws", "IDENTITY_ENDPOINT": endpoint.URL + "/azure", "IDENTITY_HEADER": "local"}
	getenv := func(key string) string { return env[key] }
	aws := newAWSCredentialSource("test", endpoint.Client(), getenv)
	azure := &azureTokenSource{client: endpoint.Client(), getenv: getenv}
	for range 2 {
		keys, err := aws.get(t.Context())
		if err != nil || keys.AccessKeyID != "key" || keys.SecretAccessKey != "secret" || keys.SessionToken != "session" {
			t.Fatalf("AWS keys missing or changed: %v", err)
		}
	}
	for range 2 {
		token, err := azure.get(t.Context())
		if err != nil || token != "short" {
			t.Fatalf("Azure token missing or changed: %v", err)
		}
	}
	if calls.Load() != 4 {
		t.Fatalf("requests %d", calls.Load())
	}
}
