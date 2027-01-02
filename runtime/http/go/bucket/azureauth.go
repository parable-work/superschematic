package bucket

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/parable-work/superschematic/runtime/http/go/internal/credentials"
)

// azureStorageResource is the resource a token for Azure Storage names.
const azureStorageResource = "https://storage.azure.com"

// azureAuth is how requests to an Azure container are authorized, from
// the first of these the environment names: an account key
// (AZURE_STORAGE_ACCOUNT_KEY, or AZURE_STORAGE_ACCESS_KEY), which signs
// each request with Shared Key and a URL with a service SAS; a shared
// access signature (AZURE_STORAGE_SAS_TOKEN, or AZURE_STORAGE_SAS_KEY),
// which each request carries and which signs no URL; a bearer token
// (AZURE_STORAGE_TOKEN); a client secret (AZURE_CLIENT_SECRET with
// AZURE_CLIENT_ID and AZURE_TENANT_ID); a workload identity's federated
// token (AZURE_FEDERATED_TOKEN_FILE with AZURE_CLIENT_ID and
// AZURE_TENANT_ID); and otherwise a managed identity (IDENTITY_ENDPOINT
// and IDENTITY_HEADER on App Service and Container Apps, or the instance's
// metadata service, with AZURE_CLIENT_ID for a user-assigned identity).
// A token signs a URL with a user delegation SAS.
type azureAuth struct {
	account string
	key     []byte
	sas     url.Values
	tokens  *azureTokenSource
}

func newAzureAuth(account string, getenv func(string) string, client *http.Client) (*azureAuth, error) {
	auth := &azureAuth{account: account}
	first := func(names ...string) string {
		for _, name := range names {
			if v := getenv(name); v != "" {
				return v
			}
		}
		return ""
	}
	if key := first("AZURE_STORAGE_ACCOUNT_KEY", "AZURE_STORAGE_ACCESS_KEY"); key != "" {
		decoded, err := base64.StdEncoding.DecodeString(key)
		if err != nil {
			return nil, errors.New("AZURE_STORAGE_ACCOUNT_KEY is no base64 key")
		}
		auth.key = decoded
		return auth, nil
	}
	if sas := first("AZURE_STORAGE_SAS_TOKEN", "AZURE_STORAGE_SAS_KEY"); sas != "" {
		values, err := url.ParseQuery(strings.TrimPrefix(sas, "?"))
		if err != nil {
			return nil, errors.New("AZURE_STORAGE_SAS_TOKEN is no query string")
		}
		auth.sas = values
		return auth, nil
	}
	auth.tokens = &azureTokenSource{getenv: getenv, client: client}
	return auth, nil
}

// authorize authorizes req, to which body is sent: with Shared Key, the
// SAS, or a bearer token.
func (a *azureAuth) authorize(ctx context.Context, req *http.Request) error {
	switch {
	case a.key != nil:
		req.Header.Set("Authorization", "SharedKey "+a.account+":"+a.sharedKey(req))
	case a.sas != nil:
		query := req.URL.Query()
		for name, values := range a.sas {
			query[name] = values
		}
		req.URL.RawQuery = query.Encode()
	default:
		token, err := a.tokens.get(ctx)
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bearer "+token)
	}
	return nil
}

// sharedKey is req's Shared Key signature.
func (a *azureAuth) sharedKey(req *http.Request) string {
	h := req.Header
	length := ""
	if req.ContentLength > 0 {
		length = strconv.FormatInt(req.ContentLength, 10)
	}
	var ms []string
	for name := range h {
		if lower := strings.ToLower(name); strings.HasPrefix(lower, "x-ms-") {
			ms = append(ms, lower)
		}
	}
	slices.Sort(ms)
	var b strings.Builder
	for _, field := range []string{req.Method, h.Get("Content-Encoding"), h.Get("Content-Language"), length, h.Get("Content-MD5"), h.Get("Content-Type"), h.Get("Date"), h.Get("If-Modified-Since"), h.Get("If-Match"), h.Get("If-None-Match"), h.Get("If-Unmodified-Since"), h.Get("Range")} {
		b.WriteString(field + "\n")
	}
	for _, name := range ms {
		b.WriteString(name + ":" + strings.TrimSpace(h.Get(name)) + "\n")
	}
	b.WriteString("/" + a.account + req.URL.EscapedPath())
	query := req.URL.Query()
	names := slices.Sorted(maps.Keys(query))
	for _, name := range names {
		values := slices.Clone(query[name])
		slices.Sort(values)
		b.WriteString("\n" + strings.ToLower(name) + ":" + strings.Join(values, ","))
	}
	return base64.StdEncoding.EncodeToString(hmacSHA256(a.key, b.String()))
}

// azureTokenSource fetches the bearer tokens of a Microsoft Entra identity
// for Azure Storage, and keeps each until five minutes before it expires.
type azureTokenSource struct {
	getenv func(string) string
	client *http.Client

	cache credentials.Cache[string]
}

func (s *azureTokenSource) get(ctx context.Context) (string, error) {
	if token := s.getenv("AZURE_STORAGE_TOKEN"); token != "" {
		return token, nil
	}
	return s.cache.Get(ctx, false, time.Now, func() (string, time.Time, error) {
		clientID, tenant := s.getenv("AZURE_CLIENT_ID"), s.getenv("AZURE_TENANT_ID")
		var (
			req *http.Request
			err error
		)
		switch {
		case s.getenv("AZURE_CLIENT_SECRET") != "" && clientID != "" && tenant != "":
			req, err = s.entra(ctx, tenant, url.Values{
				"client_id":     {clientID},
				"client_secret": {s.getenv("AZURE_CLIENT_SECRET")},
			})
		case s.getenv("AZURE_FEDERATED_TOKEN_FILE") != "" && clientID != "" && tenant != "":
			var assertion []byte
			assertion, err = os.ReadFile(s.getenv("AZURE_FEDERATED_TOKEN_FILE"))
			if err == nil {
				req, err = s.entra(ctx, tenant, url.Values{
					"client_id":             {clientID},
					"client_assertion_type": {"urn:ietf:params:oauth:client-assertion-type:jwt-bearer"},
					"client_assertion":      {strings.TrimSpace(string(assertion))},
				})
			}
		default:
			req, err = s.managedIdentity(ctx, clientID)
		}
		if err != nil {
			return "", time.Time{}, fmt.Errorf("an Azure token: %w", err)
		}
		resp, err := s.client.Do(req)
		if err != nil {
			return "", time.Time{}, fmt.Errorf("an Azure token: %w", err)
		}
		defer func() { _ = resp.Body.Close() }()
		body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		if err != nil {
			return "", time.Time{}, fmt.Errorf("an Azure token: %w", err)
		}
		if resp.StatusCode/100 != 2 {
			return "", time.Time{}, fmt.Errorf("an Azure token: %s", resp.Status)
		}
		var answer struct {
			AccessToken string          `json:"access_token"`
			ExpiresIn   json.RawMessage `json:"expires_in"`
			ExpiresOn   json.RawMessage `json:"expires_on"`
		}
		if err := json.Unmarshal(body, &answer); err != nil || answer.AccessToken == "" {
			return "", time.Time{}, errors.New("an Azure token: the answer holds no access_token")
		}
		expires := time.Now().Add(time.Hour)
		if seconds, err := strconv.ParseInt(strings.Trim(string(answer.ExpiresIn), `"`), 10, 64); err == nil {
			expires = time.Now().Add(time.Duration(seconds) * time.Second)
		} else if epoch, err := strconv.ParseInt(strings.Trim(string(answer.ExpiresOn), `"`), 10, 64); err == nil {
			expires = time.Unix(epoch, 0)
		}
		return answer.AccessToken, expires, nil
	})
}

// entra is a request for a token from Microsoft Entra ID's v2.0 endpoint
// for the tenant, with the client's credential in form.
func (s *azureTokenSource) entra(ctx context.Context, tenant string, form url.Values) (*http.Request, error) {
	authority := strings.TrimRight(s.getenv("AZURE_AUTHORITY_HOST"), "/")
	if authority == "" {
		authority = "https://login.microsoftonline.com"
	}
	form.Set("grant_type", "client_credentials")
	form.Set("scope", azureStorageResource+"/.default")
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, authority+"/"+url.PathEscape(tenant)+"/oauth2/v2.0/token", strings.NewReader(form.Encode()))
	if err == nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	return req, err
}

// managedIdentity is a request for a managed identity's token: from
// IDENTITY_ENDPOINT on App Service and Container Apps, or from the
// instance's metadata service.
func (s *azureTokenSource) managedIdentity(ctx context.Context, clientID string) (*http.Request, error) {
	query := url.Values{"resource": {azureStorageResource}}
	if clientID != "" {
		query.Set("client_id", clientID)
	}
	if endpoint := s.getenv("IDENTITY_ENDPOINT"); endpoint != "" && s.getenv("IDENTITY_HEADER") != "" {
		query.Set("api-version", "2019-08-01")
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint+"?"+query.Encode(), nil)
		if err == nil {
			req.Header.Set("X-IDENTITY-HEADER", s.getenv("IDENTITY_HEADER"))
		}
		return req, err
	}
	query.Set("api-version", "2018-02-01")
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://169.254.169.254/metadata/identity/oauth2/token?"+query.Encode(), nil)
	if err == nil {
		req.Header.Set("Metadata", "true")
	}
	return req, err
}
