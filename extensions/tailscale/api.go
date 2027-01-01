package tailscale

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const defaultAPIBase = "https://api.tailscale.com"

// OAuthCredentials authenticate against Tailscale's REST API using an OAuth
// client (either org-scoped during bootstrap or single-tailnet-scoped during
// peer operations).
type OAuthCredentials struct {
	ClientID     string
	ClientSecret string
}

// CreatedTailnet is the response from creating an isolated tailnet via the
// Tailscale Organizations Tailnets API.
type CreatedTailnet struct {
	ID                string
	DisplayName       string
	DNSName           string
	OAuthClientID     string
	OAuthClientSecret string
}

// CreateAuthKeyRequest describes a single-use external peer onboarding key.
type CreateAuthKeyRequest struct {
	Description   string
	Tags          []string
	Reusable      bool
	Ephemeral     bool
	Preauthorized bool
	ExpirySeconds int
}

// CreatedAuthKey is a newly minted Tailscale auth key.
type CreatedAuthKey struct {
	ID        string
	Key       string
	ExpiresAt time.Time
}

// Device is one device registered on a tailnet.
type Device struct {
	ID         string
	Name       string
	Hostname   string
	Addresses  []string
	OS         string
	Tags       []string
	LastSeen   time.Time
	Connected  bool
	Authorized bool
}

// Client is the minimal Tailscale REST API seam used by bootstrap and external
// peer onboarding (`stack network join|status|revoke`). Tests inject a fake.
type Client interface {
	CreateTailnet(ctx context.Context, org OAuthCredentials, displayName string) (CreatedTailnet, error)
	CreateAuthKey(ctx context.Context, creds OAuthCredentials, tailnet string, req CreateAuthKeyRequest) (CreatedAuthKey, error)
	ListDevices(ctx context.Context, creds OAuthCredentials, tailnet string) ([]Device, error)
	DeleteDevice(ctx context.Context, creds OAuthCredentials, deviceID string) error
}

type httpClient struct {
	baseURL string
	http    *http.Client
}

func (c *httpClient) apiBase() string {
	if c.baseURL != "" {
		return strings.TrimRight(c.baseURL, "/")
	}
	return defaultAPIBase
}

func (c *httpClient) client() *http.Client {
	if c.http != nil {
		return c.http
	}
	return &http.Client{Timeout: 30 * time.Second}
}

func (c *httpClient) accessToken(ctx context.Context, creds OAuthCredentials) (string, error) {
	if creds.ClientID == "" || creds.ClientSecret == "" {
		return "", fmt.Errorf("missing Tailscale OAuth client ID or secret")
	}
	form := url.Values{}
	form.Set("client_id", creds.ClientID)
	form.Set("client_secret", creds.ClientSecret)
	form.Set("grant_type", "client_credentials")

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.apiBase()+"/api/v2/oauth/token", strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := c.client().Do(req)
	if err != nil {
		return "", fmt.Errorf("request Tailscale OAuth token: %w", err)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	_ = resp.Body.Close()
	if err != nil {
		return "", err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("request for Tailscale OAuth token failed (%d): %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var out struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.Unmarshal(body, &out); err != nil || out.AccessToken == "" {
		return "", fmt.Errorf("response from Tailscale OAuth token endpoint held no access_token")
	}
	return out.AccessToken, nil
}

func (c *httpClient) doJSON(ctx context.Context, token, method, path string, in, out any) error {
	var bodyReader io.Reader
	if in != nil {
		data, err := json.Marshal(in)
		if err != nil {
			return err
		}
		bodyReader = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.apiBase()+path, bodyReader)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.client().Do(req)
	if err != nil {
		return fmt.Errorf("request to Tailscale API %s %s: %w", method, path, err)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	_ = resp.Body.Close()
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("request to Tailscale API %s %s returned %d: %s", method, path, resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	if out != nil && len(raw) > 0 {
		if err := json.Unmarshal(raw, out); err != nil {
			return fmt.Errorf("decode Tailscale API %s %s: %w", method, path, err)
		}
	}
	return nil
}

func (c *httpClient) CreateTailnet(ctx context.Context, org OAuthCredentials, displayName string) (CreatedTailnet, error) {
	token, err := c.accessToken(ctx, org)
	if err != nil {
		return CreatedTailnet{}, err
	}
	var resp struct {
		ID          string `json:"id"`
		DisplayName string `json:"displayName"`
		DNSName     string `json:"dnsName"`
		OAuthClient struct {
			ID     string `json:"id"`
			Secret string `json:"secret"`
		} `json:"oauthClient"`
	}
	err = c.doJSON(ctx, token, http.MethodPost, "/api/v2/organizations/-/tailnets", map[string]any{
		"displayName": displayName,
	}, &resp)
	if err != nil {
		return CreatedTailnet{}, err
	}
	if resp.ID == "" || resp.OAuthClient.ID == "" || resp.OAuthClient.Secret == "" {
		return CreatedTailnet{}, fmt.Errorf("call to Tailscale CreateTailnet returned incomplete response (id=%q)", resp.ID)
	}
	return CreatedTailnet{
		ID:                resp.ID,
		DisplayName:       resp.DisplayName,
		DNSName:           resp.DNSName,
		OAuthClientID:     resp.OAuthClient.ID,
		OAuthClientSecret: resp.OAuthClient.Secret,
	}, nil
}

func (c *httpClient) CreateAuthKey(ctx context.Context, creds OAuthCredentials, tailnet string, req CreateAuthKeyRequest) (CreatedAuthKey, error) {
	token, err := c.accessToken(ctx, creds)
	if err != nil {
		return CreatedAuthKey{}, err
	}
	if tailnet == "" {
		tailnet = "-"
	}
	payload := map[string]any{
		"capabilities": map[string]any{
			"devices": map[string]any{
				"create": map[string]any{
					"reusable":      req.Reusable,
					"ephemeral":     req.Ephemeral,
					"preauthorized": req.Preauthorized,
					"tags":          req.Tags,
				},
			},
		},
		"expirySeconds": req.ExpirySeconds,
		"description":   req.Description,
	}
	var resp struct {
		ID      string    `json:"id"`
		Key     string    `json:"key"`
		Expires time.Time `json:"expires"`
	}
	path := fmt.Sprintf("/api/v2/tailnet/%s/keys", url.PathEscape(tailnet))
	if err := c.doJSON(ctx, token, http.MethodPost, path, payload, &resp); err != nil {
		return CreatedAuthKey{}, err
	}
	if resp.Key == "" {
		return CreatedAuthKey{}, fmt.Errorf("call to Tailscale CreateAuthKey returned no key")
	}
	return CreatedAuthKey{ID: resp.ID, Key: resp.Key, ExpiresAt: resp.Expires}, nil
}

func (c *httpClient) ListDevices(ctx context.Context, creds OAuthCredentials, tailnet string) ([]Device, error) {
	token, err := c.accessToken(ctx, creds)
	if err != nil {
		return nil, err
	}
	if tailnet == "" {
		tailnet = "-"
	}
	var resp struct {
		Devices []struct {
			ID                 string    `json:"id"`
			Name               string    `json:"name"`
			Hostname           string    `json:"hostname"`
			Addresses          []string  `json:"addresses"`
			OS                 string    `json:"os"`
			Tags               []string  `json:"tags"`
			LastSeen           time.Time `json:"lastSeen"`
			ConnectedToControl bool      `json:"connectedToControl"`
			Authorized         bool      `json:"authorized"`
		} `json:"devices"`
	}
	path := fmt.Sprintf("/api/v2/tailnet/%s/devices?fields=all", url.PathEscape(tailnet))
	if err := c.doJSON(ctx, token, http.MethodGet, path, nil, &resp); err != nil {
		return nil, err
	}
	out := make([]Device, len(resp.Devices))
	for i, d := range resp.Devices {
		out[i] = Device{
			ID:         d.ID,
			Name:       d.Name,
			Hostname:   d.Hostname,
			Addresses:  d.Addresses,
			OS:         d.OS,
			Tags:       d.Tags,
			LastSeen:   d.LastSeen,
			Connected:  d.ConnectedToControl,
			Authorized: d.Authorized,
		}
	}
	return out, nil
}

func (c *httpClient) DeleteDevice(ctx context.Context, creds OAuthCredentials, deviceID string) error {
	token, err := c.accessToken(ctx, creds)
	if err != nil {
		return err
	}
	path := fmt.Sprintf("/api/v2/device/%s", url.PathEscape(deviceID))
	return c.doJSON(ctx, token, http.MethodDelete, path, nil, nil)
}
