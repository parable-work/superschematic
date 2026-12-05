package tenancy_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/runtime/http/go/tenancy"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestContextCannotDeserialize(t *testing.T) {
	for _, payload := range []string{
		`{"tenantID":"tenant-a","host":"acme.example.com"}`,
		`"tenant-a"`,
		`{}`,
		`null`,
	} {
		var tc tenancy.Context
		err := json.Unmarshal([]byte(payload), &tc)
		require.ErrorIs(t, err, tenancy.ErrCannotDeserialize, "payload %s must fail JSON unmarshal", payload)
		assert.True(t, tc.IsZero())
		assert.Empty(t, tc.TenantID())
	}

	var tc tenancy.Context
	require.ErrorIs(t, tc.UnmarshalText([]byte("tenant-a")), tenancy.ErrCannotDeserialize)
	assert.True(t, tc.IsZero())
}

func TestCheckTenantID(t *testing.T) {
	valid := []string{
		"a",
		"tenant-1",
		"550e8400-e29b-41d4-a716-446655440000",
		"acme.prod_01",
		strings.Repeat("x", tenancy.MaxTenantIDBytes),
	}
	for _, id := range valid {
		assert.NoError(t, tenancy.CheckTenantID(id), "expected valid tenant ID %q", id)
	}

	invalid := []string{
		"",
		strings.Repeat("x", tenancy.MaxTenantIDBytes+1),
		".",
		"..",
		"a..b",
		"a/b",
		`a\b`,
		"tenant:a",
		"tenant*a",
		"tenant?a",
		"tenant[a]",
		"tenant@a",
		"tenant a",
		"tenant\ta",
		"tenant\na",
		"tenant\x00a",
		"tenant\x1fa",
		"tenant\x7fa",
		string([]byte{0xff, 0xfe}),
	}
	for _, id := range invalid {
		err := tenancy.CheckTenantID(id)
		require.Error(t, err, "expected invalid tenant ID %q", id)
		assert.ErrorIs(t, err, tenancy.ErrInvalidTenantID)
	}
}

func TestContextPropagationAndConstructors(t *testing.T) {
	base := context.Background()
	_, ok := tenancy.FromContext(base)
	assert.False(t, ok)
	assert.False(t, tenancy.IsSystemBypass(base))

	// Zero context attached still reports false from FromContext.
	zeroCtx := tenancy.WithContext(base, tenancy.Context{})
	_, ok = tenancy.FromContext(zeroCtx)
	assert.False(t, ok)

	// RestoreForWorker
	workerTC, err := tenancy.RestoreForWorker("tenant-alpha")
	require.NoError(t, err)
	assert.Equal(t, "tenant-alpha", workerTC.TenantID())
	assert.Equal(t, tenancy.ResolvedWorker, workerTC.ResolvedFrom())
	assert.Empty(t, workerTC.Host())
	assert.False(t, workerTC.IsZero())

	_, err = tenancy.RestoreForWorker("../escape")
	require.ErrorIs(t, err, tenancy.ErrInvalidTenantID)

	// NewForTest
	testTC := tenancy.NewForTest("tenant-beta", "beta.example.com")
	assert.Equal(t, "tenant-beta", testTC.TenantID())
	assert.Equal(t, tenancy.ResolvedTest, testTC.ResolvedFrom())
	assert.Equal(t, "beta.example.com", testTC.Host())

	assert.Panics(t, func() {
		tenancy.NewForTest("bad:id", "bad.example.com")
	})

	ctx := tenancy.WithContext(base, testTC)
	got, ok := tenancy.FromContext(ctx)
	require.True(t, ok)
	assert.Equal(t, testTC, got)

	bypassCtx := tenancy.WithSystemBypass(base)
	assert.True(t, tenancy.IsSystemBypass(bypassCtx))
}

func TestNormalizeHost(t *testing.T) {
	cases := []struct {
		raw  string
		want string
		ok   bool
	}{
		{"Acme.Example.COM", "acme.example.com", true},
		{"Acme.Example.COM:8443", "acme.example.com", true},
		{"localhost:3000", "localhost", true},
		{"example.com.", "example.com", true},
		{"[::1]:8080", "::1", true},
		{"[::1]", "::1", true},
		{"", "", false},
		{"bad host", "", false},
		{"acme.com:notaport", "", false},
		{"acme.com:0", "", false},
		{"acme.com:99999", "", false},
		{"acme.com:80:90", "", false},
		{"../evil.com", "", false},
		{"user@acme.com", "", false},
		{"acme.com/path", "", false},
		{"-bad.example.com", "", false},
		{"acme..example.com", "", false},
		{"[not-an-ip]:80", "", false},
	}
	for _, tc := range cases {
		got, err := tenancy.NormalizeHost(tc.raw)
		if tc.ok {
			require.NoError(t, err, "raw=%q", tc.raw)
			assert.Equal(t, tc.want, got, "raw=%q", tc.raw)
		} else {
			require.ErrorIs(t, err, tenancy.ErrInvalidHost, "raw=%q", tc.raw)
		}
	}
}

func decodeProblem(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	assert.Equal(t, "application/problem+json", rec.Header().Get("Content-Type"))
	var body map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	return body
}

func TestMiddleware_ModeHost(t *testing.T) {
	var sawBypass bool
	var sawHost string
	mw := tenancy.Middleware(tenancy.MiddlewareConfig{
		Mode:      tenancy.ModeHost,
		SkipPaths: []string{"/healthz", "/readyz"},
		LookupHost: func(ctx context.Context, host string) (string, bool, error) {
			sawBypass = tenancy.IsSystemBypass(ctx)
			sawHost = host
			switch host {
			case "acme.example.com":
				return "tenant-acme", true, nil
			case "boom.example.com":
				return "", false, errors.New("db password leaked in error")
			case "corrupt.example.com":
				return "bad:tenant", true, nil
			default:
				return "", false, nil
			}
		},
	})

	var captured tenancy.Context
	var capturedOK bool
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		captured, capturedOK = tenancy.FromContext(r.Context())
		w.WriteHeader(http.StatusOK)
	})
	handler := mw(next)

	t.Run("known host resolves and normalizes", func(t *testing.T) {
		sawBypass, sawHost, capturedOK = false, "", false
		req := httptest.NewRequest(http.MethodGet, "https://ACME.Example.COM:8443/projects", nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		assert.Equal(t, http.StatusOK, rec.Code)
		assert.True(t, sawBypass, "LookupHost must run with system bypass")
		assert.Equal(t, "acme.example.com", sawHost)
		require.True(t, capturedOK)
		assert.Equal(t, "tenant-acme", captured.TenantID())
		assert.Equal(t, tenancy.ResolvedHost, captured.ResolvedFrom())
		assert.Equal(t, "acme.example.com", captured.Host())
	})

	t.Run("unknown host fails closed with uniform 404", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "https://unknown-tenant.example.com/projects", nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		assert.Equal(t, http.StatusNotFound, rec.Code)
		body := decodeProblem(t, rec)
		assert.Equal(t, "not_found", body["code"])
		assert.Equal(t, "Not found", body["detail"])
		assert.NotContains(t, rec.Body.String(), "unknown-tenant")
	})

	t.Run("lookup error returns sanitized 500", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "https://boom.example.com/projects", nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		assert.Equal(t, http.StatusInternalServerError, rec.Code)
		body := decodeProblem(t, rec)
		assert.Equal(t, "An unexpected error occurred", body["detail"])
		assert.NotContains(t, rec.Body.String(), "password")
	})

	t.Run("invalid tenant id from lookup fails closed 500", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "https://corrupt.example.com/projects", nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		assert.Equal(t, http.StatusInternalServerError, rec.Code)
		assert.NotContains(t, rec.Body.String(), "bad:tenant")
	})

	t.Run("malformed host rejected 400", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "http://example.com/projects", nil)
		req.Host = "evil@host:badport"
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		assert.Equal(t, http.StatusBadRequest, rec.Code)
	})

	t.Run("skip paths bypass tenant resolution", func(t *testing.T) {
		capturedOK = true
		req := httptest.NewRequest(http.MethodGet, "https://unknown.example.com/healthz", nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		assert.Equal(t, http.StatusOK, rec.Code)
		assert.False(t, capturedOK)
	})

	t.Run("fail open on unknown host passes through without tenant", func(t *testing.T) {
		failClosed := false
		openHandler := tenancy.Middleware(tenancy.MiddlewareConfig{
			Mode:                    tenancy.ModeHost,
			FailClosedOnUnknownHost: &failClosed,
			LookupHost: func(context.Context, string) (string, bool, error) {
				return "", false, nil
			},
		})(next)
		capturedOK = true
		req := httptest.NewRequest(http.MethodGet, "https://public.example.com/docs", nil)
		rec := httptest.NewRecorder()
		openHandler.ServeHTTP(rec, req)

		assert.Equal(t, http.StatusOK, rec.Code)
		assert.False(t, capturedOK)
	})
}

func TestMiddleware_ModePathPrefix(t *testing.T) {
	mw := tenancy.Middleware(tenancy.MiddlewareConfig{
		Mode:           tenancy.ModePathPrefix,
		PathPrefixBase: "/t/",
		LookupKey: func(ctx context.Context, key string) (string, bool, error) {
			if !tenancy.IsSystemBypass(ctx) {
				return "", false, errors.New("expected system bypass")
			}
			if key == "acme" {
				return "tenant-acme", true, nil
			}
			return "", false, nil
		},
	})

	var gotPath string
	var gotTC tenancy.Context
	handler := mw(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotTC, _ = tenancy.FromContext(r.Context())
		w.WriteHeader(http.StatusOK)
	}))

	t.Run("extracts key and rewrites path", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "https://app.example.com/t/acme/projects/42", nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		assert.Equal(t, http.StatusOK, rec.Code)
		assert.Equal(t, "/projects/42", gotPath)
		assert.Equal(t, "tenant-acme", gotTC.TenantID())
		assert.Equal(t, tenancy.ResolvedPathPrefix, gotTC.ResolvedFrom())
	})

	t.Run("tenant root rewrites to slash", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "https://app.example.com/t/acme", nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		assert.Equal(t, http.StatusOK, rec.Code)
		assert.Equal(t, "/", gotPath)
	})

	t.Run("missing or unknown prefix fails closed 404", func(t *testing.T) {
		for _, p := range []string{"/projects", "/t/", "/t/unknown/projects", "/t/../etc"} {
			req := httptest.NewRequest(http.MethodGet, "https://app.example.com"+p, nil)
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			assert.Equal(t, http.StatusNotFound, rec.Code, "path=%s", p)
			body := decodeProblem(t, rec)
			assert.Equal(t, "not_found", body["code"])
		}
	})
}

func TestMiddleware_ModeIssuerClaim(t *testing.T) {
	mw := tenancy.Middleware(tenancy.MiddlewareConfig{
		Mode:        tenancy.ModeIssuerClaim,
		IssuerClaim: "org_id",
		ExtractClaim: func(r *http.Request, claim string) (string, bool, error) {
			if claim != "org_id" {
				return "", false, errors.New("unexpected claim name")
			}
			v := r.Header.Get("X-Test-Claim")
			if v == "err" {
				return "", false, errors.New("malformed jwt")
			}
			if v == "" {
				return "", false, nil
			}
			return v, true, nil
		},
		LookupKey: func(ctx context.Context, key string) (string, bool, error) {
			if key == "org-1" {
				return "tenant-org-1", true, nil
			}
			return "", false, nil
		},
	})

	var gotTC tenancy.Context
	handler := mw(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotTC, _ = tenancy.FromContext(r.Context())
		w.WriteHeader(http.StatusOK)
	}))

	t.Run("valid verified claim attaches context", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "https://api.example.com/items", nil)
		req.Header.Set("X-Test-Claim", "org-1")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		assert.Equal(t, http.StatusOK, rec.Code)
		assert.Equal(t, "tenant-org-1", gotTC.TenantID())
		assert.Equal(t, tenancy.ResolvedIssuerClaim, gotTC.ResolvedFrom())
	})

	t.Run("missing claim fails closed 401", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "https://api.example.com/items", nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		assert.Equal(t, http.StatusUnauthorized, rec.Code)
		body := decodeProblem(t, rec)
		assert.Equal(t, "unauthorized", body["code"])
	})

	t.Run("invalid or unknown claim fails closed 403", func(t *testing.T) {
		for _, hdr := range []string{"err", "unknown-org", "bad:claim"} {
			req := httptest.NewRequest(http.MethodGet, "https://api.example.com/items", nil)
			req.Header.Set("X-Test-Claim", hdr)
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)

			assert.Equal(t, http.StatusForbidden, rec.Code, "header=%s", hdr)
			body := decodeProblem(t, rec)
			assert.Equal(t, "forbidden", body["code"])
		}
	})
}
