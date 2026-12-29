package stackconfig

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func env(vars map[string]string) func(string) string {
	return func(name string) string { return vars[name] }
}

func TestLoadDatabase(t *testing.T) {
	got, err := LoadDatabaseFrom("SHOP_DB_DATABASE", env(map[string]string{"SHOP_DB_DATABASE_URL": "postgres://localhost/shop_db"}))
	if err != nil || got.URL != "postgres://localhost/shop_db" || got.CloudSQL != nil {
		t.Errorf("connection string: %+v, %v", got, err)
	}

	got, err = LoadDatabaseFrom("SHOP_DB_DATABASE", env(map[string]string{
		"SHOP_DB_DATABASE_CLOUD_SQL_INSTANCE": "acme:us-central1:shop",
		"SHOP_DB_DATABASE_CLOUD_SQL_DATABASE": "shop_db",
		"SHOP_DB_DATABASE_CLOUD_SQL_USER":     "shop-api@acme.iam",
	}))
	want := Database{CloudSQL: &CloudSQL{Instance: "acme:us-central1:shop", Database: "shop_db", User: "shop-api@acme.iam"}}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("cloud sql: %+v, %v", got, err)
	}

	for _, tc := range []struct {
		vars map[string]string
		want string
	}{
		{map[string]string{}, "required environment variable SHOP_DB_DATABASE_URL, or SHOP_DB_DATABASE_CLOUD_SQL_INSTANCE"},
		{map[string]string{"SHOP_DB_DATABASE_URL": "x", "SHOP_DB_DATABASE_CLOUD_SQL_USER": "u"}, "not both"},
		{map[string]string{"SHOP_DB_DATABASE_CLOUD_SQL_INSTANCE": "i"}, "SHOP_DB_DATABASE_CLOUD_SQL_DATABASE, SHOP_DB_DATABASE_CLOUD_SQL_USER is not"},
	} {
		if _, err := LoadDatabaseFrom("SHOP_DB_DATABASE", env(tc.vars)); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("LoadDatabaseFrom(%v) = %v, want an error containing %q", tc.vars, err, tc.want)
		}
	}
}

func TestLoadService(t *testing.T) {
	got, err := loadService("SHOP_API_SERVICE", env(map[string]string{"SHOP_API_SERVICE_URL": "http://127.0.0.1:8080"}))
	if err != nil || got.URL != "http://127.0.0.1:8080" || got.Credential != nil {
		t.Errorf("url only: %+v, %v", got, err)
	}

	got, err = loadService("SHOP_API_SERVICE", env(map[string]string{
		"SHOP_API_SERVICE_URL":                 "https://shop-api.run.app",
		"SHOP_API_SERVICE_CREDENTIAL_SOURCE":   "google-id-token",
		"SHOP_API_SERVICE_CREDENTIAL_AUDIENCE": "https://shop-api.run.app",
		"SHOP_API_SERVICE_CREDENTIAL_HEADERS":  "Service-Authorization,X-Serverless-Authorization",
	}))
	want := Service{URL: "https://shop-api.run.app", Credential: &Credential{
		Source: SourceGoogleIDToken, Audience: "https://shop-api.run.app",
		Headers: []string{"Service-Authorization", "X-Serverless-Authorization"},
	}}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("google id token: %+v, %v", got, err)
	}

	got, err = loadService("SHOP_API_SERVICE", env(map[string]string{
		"SHOP_API_SERVICE_URL":                 "http://127.0.0.1:8081",
		"SHOP_API_SERVICE_CREDENTIAL_SOURCE":   "signed-token",
		"SHOP_API_SERVICE_CREDENTIAL_AUDIENCE": "shop-api",
		"SHOP_API_SERVICE_CREDENTIAL_ISSUER":   "shop-orders",
		"SHOP_API_SERVICE_CREDENTIAL_KEY":      `{"kty":"OKP"}`,
	}))
	if err != nil || got.Credential.Issuer != "shop-orders" || got.Credential.Key != `{"kty":"OKP"}` {
		t.Errorf("signed token: %+v, %v", got, err)
	}
	if headers := got.Credential.HeaderNames(); !reflect.DeepEqual(headers, []string{"Service-Authorization"}) {
		t.Errorf("default headers = %v", headers)
	}

	for _, tc := range []struct {
		vars map[string]string
		want string
	}{
		{map[string]string{}, "required environment variable SHOP_API_SERVICE_URL is not set"},
		{map[string]string{"SHOP_API_SERVICE_URL": "u", "SHOP_API_SERVICE_CREDENTIAL_AUDIENCE": "a"}, "SHOP_API_SERVICE_CREDENTIAL_AUDIENCE is set and SHOP_API_SERVICE_CREDENTIAL_SOURCE is not"},
		{map[string]string{"SHOP_API_SERVICE_URL": "u", "SHOP_API_SERVICE_CREDENTIAL_SOURCE": "api-key"}, `is "api-key"`},
		{map[string]string{"SHOP_API_SERVICE_URL": "u", "SHOP_API_SERVICE_CREDENTIAL_SOURCE": "token-file"}, "SHOP_API_SERVICE_CREDENTIAL_TOKEN_FILE is not set"},
		{map[string]string{"SHOP_API_SERVICE_URL": "u", "SHOP_API_SERVICE_CREDENTIAL_SOURCE": "token-file", "SHOP_API_SERVICE_CREDENTIAL_TOKEN_FILE": "/t", "SHOP_API_SERVICE_CREDENTIAL_KEY": "k"}, "KEY is set, which a token-file credential does not read"},
		{map[string]string{"SHOP_API_SERVICE_URL": "u", "SHOP_API_SERVICE_CREDENTIAL_SOURCE": "token-file", "SHOP_API_SERVICE_CREDENTIAL_TOKEN_FILE": "/t", "SHOP_API_SERVICE_CREDENTIAL_HEADERS": "Authorization"}, "lacks Service-Authorization"},
	} {
		if _, err := loadService("SHOP_API_SERVICE", env(tc.vars)); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("loadService(%v) = %v, want an error containing %q", tc.vars, err, tc.want)
		}
	}
}

func TestLoadFromTheEnvironment(t *testing.T) {
	t.Setenv("ORDERS_DB_DATABASE_URL", "postgres://orders")
	t.Setenv("PAYMENTS_SERVICE_URL", "http://payments")
	if db, err := LoadDatabase("ORDERS_DB_DATABASE"); err != nil || db.URL != "postgres://orders" {
		t.Errorf("LoadDatabase = %+v, %v", db, err)
	}
	if svc, err := LoadService("PAYMENTS_SERVICE"); err != nil || svc.URL != "http://payments" {
		t.Errorf("LoadService = %+v, %v", svc, err)
	}
}

// TestLoadMemoryStoreFromTheEnvironment: LoadMemoryStore reads the
// process's environment; a field none of whose variables is set is a
// disabled store, and a set one is enabled, over TLS for rediss (D75).
func TestLoadMemoryStoreFromTheEnvironment(t *testing.T) {
	disabled, err := LoadMemoryStore("SHOP_CACHE_MEMORY_STORE")
	if err != nil || disabled.Enabled() || disabled != (MemoryStore{}) {
		t.Fatalf("unset = %+v, %v; want the zero MemoryStore", disabled, err)
	}
	t.Setenv("SHOP_CACHE_MEMORY_STORE_STORE", "shop-cache")
	t.Setenv("SHOP_CACHE_MEMORY_STORE_URL", "rediss://10.1.2.3:6379")
	t.Setenv("SHOP_CACHE_MEMORY_STORE_AUTH", AuthIAM)
	store, err := LoadMemoryStore("SHOP_CACHE_MEMORY_STORE")
	if err != nil {
		t.Fatal(err)
	}
	if !store.Enabled() || !store.TLS() || store.Store != "shop-cache" || store.Auth != AuthIAM {
		t.Errorf("store = %+v", store)
	}
	t.Setenv("SHOP_CACHE_MEMORY_STORE_URL", "redis://user:secret@10.1.2.3:6379")
	if _, err := LoadMemoryStore("SHOP_CACHE_MEMORY_STORE"); err == nil || strings.Contains(err.Error(), "secret") {
		t.Errorf("err = %v; want a refusal that does not echo the URL", err)
	}
}

// TestCredentialTokenSource: a credential gives the runtime's source for
// what it names, none for an endpoint that asks for none, and an error for a
// source the runtime does not ship.
func TestCredentialTokenSource(t *testing.T) {
	var none *Credential
	if source, err := none.TokenSource(); source != nil || err != nil {
		t.Errorf("no credential gives %v, %v; want no source and no error", source != nil, err)
	}
	file := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(file, []byte("the-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	source, err := (&Credential{Source: SourceTokenFile, TokenFile: file}).TokenSource()
	if err != nil {
		t.Fatal(err)
	}
	if token, err := source(context.Background(), false); err != nil || token != "the-token" {
		t.Errorf("token = %q, %v; want the file's", token, err)
	}
	if source, err := (&Credential{Source: SourceGoogleIDToken, Audience: "https://orders.example"}).TokenSource(); source == nil || err != nil {
		t.Errorf("a google-id-token credential gives %v, %v; want a source", source != nil, err)
	}
	if _, err := (&Credential{Source: SourceSignedToken, Key: "no key", Issuer: "door", Audience: "orders"}).TokenSource(); err == nil {
		t.Error("a signed-token credential with no key passes, want an error")
	}
	if _, err := (&Credential{Source: "kerberos"}).TokenSource(); err == nil || !strings.Contains(err.Error(), `"kerberos" is not one the runtime ships`) {
		t.Errorf("source kerberos = %v, want it refused", err)
	}
}
