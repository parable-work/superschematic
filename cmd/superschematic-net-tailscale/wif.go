package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

const (
	envAuthKey           = "SUPERSCHEMATIC_TS_AUTHKEY"
	gcpMetadataIdentity  = "http://metadata.google.internal/computeMetadata/v1/instance/service-accounts/default/identity"
	maxResponseBodyBytes = 1 << 20
)

// ResolveAuthKey returns the tsnet AuthKey to register this ephemeral workload.
//
// In oauth mode, SUPERSCHEMATIC_TS_AUTHKEY holds either a tag-scoped OAuth
// client secret (`tskey-client-...`), to which `?ephemeral=true&preauthorized=true`
// is appended automatically, or a pre-minted auth key (`tskey-auth-...`).
//
// In gcp-wif mode, an OIDC identity token is fetched from the GCP metadata
// server, exchanged via Tailscale's `/api/v2/oauth/token-exchange` endpoint,
// and used to mint a single-use ephemeral pre-authorized key for cfg.Tags.
func ResolveAuthKey(ctx context.Context, cfg Config, getenv func(string) string, client *http.Client) (string, error) {
	if client == nil {
		client = http.DefaultClient
	}
	switch cfg.AuthMode {
	case AuthModeOAuth:
		raw := strings.TrimSpace(getenv(envAuthKey))
		if raw == "" {
			return "", fmt.Errorf("%s is required when authMode is %q", envAuthKey, AuthModeOAuth)
		}
		return formatOAuthAuthKey(raw, cfg.Tags), nil
	case AuthModeGCPWIF:
		return resolveGCPWIFAuthKey(ctx, cfg, client)
	default:
		return "", fmt.Errorf("unsupported authMode %q", cfg.AuthMode)
	}
}

func formatOAuthAuthKey(raw string, tags []string) string {
	if !strings.HasPrefix(raw, "tskey-client-") || strings.Contains(raw, "?") {
		return raw
	}
	params := url.Values{}
	params.Set("ephemeral", "true")
	params.Set("preauthorized", "true")
	if len(tags) > 0 {
		params.Set("tags", strings.Join(tags, ","))
	}
	return raw + "?" + params.Encode()
}

func resolveGCPWIFAuthKey(ctx context.Context, cfg Config, client *http.Client) (string, error) {
	wif := cfg.WIF
	metaURL := wif.MetadataEndpoint
	if metaURL == "" {
		metaURL = gcpMetadataIdentity + "?audience=" + url.QueryEscape(wif.Audience)
	}
	metaReq, err := http.NewRequestWithContext(ctx, http.MethodGet, metaURL, nil)
	if err != nil {
		return "", fmt.Errorf("build metadata request: %w", err)
	}
	metaReq.Header.Set("Metadata-Flavor", "Google")
	metaResp, err := client.Do(metaReq)
	if err != nil {
		return "", fmt.Errorf("fetch GCP identity token: %w", err)
	}
	metaBody, err := io.ReadAll(io.LimitReader(metaResp.Body, maxResponseBodyBytes))
	_ = metaResp.Body.Close()
	if err != nil {
		return "", fmt.Errorf("read GCP identity token: %w", err)
	}
	if metaResp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("GCP metadata server returned %d: %s", metaResp.StatusCode, strings.TrimSpace(string(metaBody)))
	}
	idToken := strings.TrimSpace(string(metaBody))
	if idToken == "" {
		return "", fmt.Errorf("GCP metadata server returned an empty identity token")
	}

	// Step 2: Exchange OIDC JWT for a short-lived Tailscale access token.
	form := url.Values{}
	form.Set("client_id", wif.ClientID)
	form.Set("jwt", idToken)
	exchangeURL := strings.TrimRight(wif.APIBase, "/") + "/api/v2/oauth/token-exchange"
	exReq, err := http.NewRequestWithContext(ctx, http.MethodPost, exchangeURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", fmt.Errorf("build token-exchange request: %w", err)
	}
	exReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	exResp, err := client.Do(exReq)
	if err != nil {
		return "", fmt.Errorf("exchange Tailscale token: %w", err)
	}
	exBody, err := io.ReadAll(io.LimitReader(exResp.Body, maxResponseBodyBytes))
	_ = exResp.Body.Close()
	if err != nil {
		return "", fmt.Errorf("read token-exchange response: %w", err)
	}
	if exResp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("request to exchange Tailscale token returned %d: %s", exResp.StatusCode, strings.TrimSpace(string(exBody)))
	}
	var tokenResp struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.Unmarshal(exBody, &tokenResp); err != nil || tokenResp.AccessToken == "" {
		return "", fmt.Errorf("request to exchange Tailscale token returned no access_token")
	}

	// Step 3: Mint a single-use ephemeral pre-authorized auth key for cfg.Tags.
	keyPayload := map[string]any{
		"capabilities": map[string]any{
			"devices": map[string]any{
				"create": map[string]any{
					"reusable":      false,
					"ephemeral":     true,
					"preauthorized": true,
					"tags":          cfg.Tags,
				},
			},
		},
		"expirySeconds": 300,
		"description":   "superschematic workload " + cfg.Hostname,
	}
	payloadBytes, err := json.Marshal(keyPayload)
	if err != nil {
		return "", err
	}
	keysURL := fmt.Sprintf("%s/api/v2/tailnet/%s/keys", strings.TrimRight(wif.APIBase, "/"), url.PathEscape(wif.Tailnet))
	keyReq, err := http.NewRequestWithContext(ctx, http.MethodPost, keysURL, bytes.NewReader(payloadBytes))
	if err != nil {
		return "", fmt.Errorf("build Tailscale key request: %w", err)
	}
	keyReq.Header.Set("Authorization", "Bearer "+tokenResp.AccessToken)
	keyReq.Header.Set("Content-Type", "application/json")
	keyResp, err := client.Do(keyReq)
	if err != nil {
		return "", fmt.Errorf("mint ephemeral Tailscale auth key: %w", err)
	}
	keyBody, err := io.ReadAll(io.LimitReader(keyResp.Body, maxResponseBodyBytes))
	_ = keyResp.Body.Close()
	if err != nil {
		return "", fmt.Errorf("read Tailscale key response: %w", err)
	}
	if keyResp.StatusCode < 200 || keyResp.StatusCode >= 300 {
		return "", fmt.Errorf("request to Tailscale keys API returned %d: %s", keyResp.StatusCode, strings.TrimSpace(string(keyBody)))
	}
	var minted struct {
		Key string `json:"key"`
	}
	if err := json.Unmarshal(keyBody, &minted); err != nil || minted.Key == "" {
		return "", fmt.Errorf("request to Tailscale keys API returned no key")
	}
	return minted.Key, nil
}
