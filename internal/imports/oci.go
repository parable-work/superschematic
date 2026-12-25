package imports

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

const (
	ociManifestMediaType = "application/vnd.oci.image.manifest.v1+json"
)

// OCIRef is a parsed OCI artifact reference (`oci://<host>/<repo>`).
type OCIRef struct {
	Host       string
	Repository string
	Scheme     string
}

// ParseOCIRef parses `oci://<host>/<repository>` into its host and repository.
// Localhost / 127.0.0.1 defaults to http when allowInsecure is true; remote
// registries always use https.
func ParseOCIRef(raw string, allowInsecure bool) (OCIRef, error) {
	if !strings.HasPrefix(raw, "oci://") {
		return OCIRef{}, fmt.Errorf("OCI reference %q must start with oci://", raw)
	}
	rest := strings.TrimPrefix(raw, "oci://")
	slash := strings.IndexByte(rest, '/')
	if slash <= 0 || slash == len(rest)-1 {
		return OCIRef{}, fmt.Errorf("OCI reference %q must have host and repository (oci://<host>/<repo>)", raw)
	}
	host := rest[:slash]
	repo := strings.TrimSuffix(rest[slash+1:], "/")
	scheme := "https"
	if allowInsecure && (strings.HasPrefix(host, "127.0.0.1") || strings.HasPrefix(host, "localhost") || strings.HasPrefix(host, "[::1]")) {
		scheme = "http"
	}
	return OCIRef{Host: host, Repository: repo, Scheme: scheme}, nil
}

// OCIOptions controls OCI registry requests.
type OCIOptions struct {
	HTTPClient    *http.Client
	AllowInsecure bool
	BearerToken   string
}

func (o OCIOptions) client() *http.Client {
	if o.HTTPClient != nil {
		return o.HTTPClient
	}
	return http.DefaultClient
}

type ociDescriptor struct {
	MediaType string `json:"mediaType"`
	Digest    string `json:"digest"`
	Size      int64  `json:"size"`
}

type ociManifest struct {
	SchemaVersion int             `json:"schemaVersion"`
	MediaType     string          `json:"mediaType"`
	Config        ociDescriptor   `json:"config"`
	Layers        []ociDescriptor `json:"layers"`
}

// PushOCI pushes b to an OCI registry at ref with the given tag, returning the
// manifest's sha256 digest.
func PushOCI(ctx context.Context, rawRef, tag string, b *Bundle, opts OCIOptions) (string, error) {
	if tag == "" {
		return "", fmt.Errorf("push OCI %s: tag is required", rawRef)
	}
	ref, err := ParseOCIRef(rawRef, opts.AllowInsecure)
	if err != nil {
		return "", err
	}
	bundleBytes, err := MarshalBundle(b)
	if err != nil {
		return "", err
	}
	configBytes := []byte("{}")

	authHeader, err := resolveOCIAuth(ctx, ref, "push,pull", opts)
	if err != nil {
		return "", err
	}

	configDesc, err := uploadOCIBlob(ctx, ref, configBytes, BundleConfigMediaType, authHeader, opts)
	if err != nil {
		return "", fmt.Errorf("upload bundle config: %w", err)
	}
	layerDesc, err := uploadOCIBlob(ctx, ref, bundleBytes, BundleMediaType, authHeader, opts)
	if err != nil {
		return "", fmt.Errorf("upload bundle layer: %w", err)
	}

	manifest := ociManifest{
		SchemaVersion: 2,
		MediaType:     ociManifestMediaType,
		Config:        configDesc,
		Layers:        []ociDescriptor{layerDesc},
	}
	manifestBytes, err := json.Marshal(manifest)
	if err != nil {
		return "", err
	}
	manifestDigest := sha256Digest(manifestBytes)

	manifestURL := fmt.Sprintf("%s://%s/v2/%s/manifests/%s", ref.Scheme, ref.Host, ref.Repository, url.PathEscape(tag))
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, manifestURL, bytes.NewReader(manifestBytes))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", ociManifestMediaType)
	if authHeader != "" {
		req.Header.Set("Authorization", authHeader)
	}
	resp, err := opts.client().Do(req)
	if err != nil {
		return "", fmt.Errorf("put manifest %s: %w", manifestURL, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return "", fmt.Errorf("put manifest %s: HTTP %d: %s", manifestURL, resp.StatusCode, strings.TrimSpace(string(body)))
	}
	if d := strings.TrimSpace(resp.Header.Get("Docker-Content-Digest")); d != "" {
		return d, nil
	}
	return manifestDigest, nil
}

// PullOCI fetches a Bundle from an OCI registry at rawRef (by tag or digest),
// verifies the manifest and layer sha256 digests, and returns the decoded
// Bundle alongside the manifest digest.
func PullOCI(ctx context.Context, rawRef, tagOrDigest string, opts OCIOptions) (*Bundle, string, error) {
	if tagOrDigest == "" {
		return nil, "", fmt.Errorf("pull OCI %s: tag or digest is required", rawRef)
	}
	ref, err := ParseOCIRef(rawRef, opts.AllowInsecure)
	if err != nil {
		return nil, "", err
	}
	authHeader, err := resolveOCIAuth(ctx, ref, "pull", opts)
	if err != nil {
		return nil, "", err
	}

	manifestURL := fmt.Sprintf("%s://%s/v2/%s/manifests/%s", ref.Scheme, ref.Host, ref.Repository, tagOrDigest)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, manifestURL, nil)
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("Accept", ociManifestMediaType+", application/vnd.docker.distribution.manifest.v2+json")
	if authHeader != "" {
		req.Header.Set("Authorization", authHeader)
	}
	resp, err := opts.client().Do(req)
	if err != nil {
		return nil, "", fmt.Errorf("get manifest %s: %w", manifestURL, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, "", fmt.Errorf("get manifest %s: HTTP %d: %s", manifestURL, resp.StatusCode, strings.TrimSpace(string(body)))
	}
	manifestBytes, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, "", fmt.Errorf("read manifest %s: %w", manifestURL, err)
	}
	actualDigest := sha256Digest(manifestBytes)
	if strings.HasPrefix(tagOrDigest, "sha256:") && actualDigest != tagOrDigest {
		return nil, "", fmt.Errorf("OCI manifest digest mismatch for %s: got %s, want %s", rawRef, actualDigest, tagOrDigest)
	}

	var manifest ociManifest
	if err := json.Unmarshal(manifestBytes, &manifest); err != nil {
		return nil, "", fmt.Errorf("decode OCI manifest %s: %w", manifestURL, err)
	}
	var layer *ociDescriptor
	for i := range manifest.Layers {
		if manifest.Layers[i].MediaType == BundleMediaType {
			layer = &manifest.Layers[i]
			break
		}
	}
	if layer == nil && len(manifest.Layers) == 1 {
		layer = &manifest.Layers[0]
	}
	if layer == nil {
		return nil, "", fmt.Errorf("OCI manifest %s has no %s layer", manifestURL, BundleMediaType)
	}

	blobURL := fmt.Sprintf("%s://%s/v2/%s/blobs/%s", ref.Scheme, ref.Host, ref.Repository, layer.Digest)
	blobReq, err := http.NewRequestWithContext(ctx, http.MethodGet, blobURL, nil)
	if err != nil {
		return nil, "", err
	}
	if authHeader != "" {
		blobReq.Header.Set("Authorization", authHeader)
	}
	blobResp, err := opts.client().Do(blobReq)
	if err != nil {
		return nil, "", fmt.Errorf("get blob %s: %w", blobURL, err)
	}
	defer func() { _ = blobResp.Body.Close() }()
	if blobResp.StatusCode < 200 || blobResp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(blobResp.Body, 4096))
		return nil, "", fmt.Errorf("get blob %s: HTTP %d: %s", blobURL, blobResp.StatusCode, strings.TrimSpace(string(body)))
	}
	blobBytes, err := io.ReadAll(io.LimitReader(blobResp.Body, 64<<20))
	if err != nil {
		return nil, "", fmt.Errorf("read blob %s: %w", blobURL, err)
	}
	if got := sha256Digest(blobBytes); got != layer.Digest {
		return nil, "", fmt.Errorf("OCI blob digest mismatch for %s: got %s, want %s", blobURL, got, layer.Digest)
	}
	b, err := UnmarshalBundle(blobBytes)
	if err != nil {
		return nil, "", fmt.Errorf("decode bundle from %s: %w", rawRef, err)
	}
	return b, actualDigest, nil
}

func uploadOCIBlob(ctx context.Context, ref OCIRef, data []byte, mediaType, authHeader string, opts OCIOptions) (ociDescriptor, error) {
	digest := sha256Digest(data)
	initURL := fmt.Sprintf("%s://%s/v2/%s/blobs/uploads/", ref.Scheme, ref.Host, ref.Repository)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, initURL, nil)
	if err != nil {
		return ociDescriptor{}, err
	}
	if authHeader != "" {
		req.Header.Set("Authorization", authHeader)
	}
	resp, err := opts.client().Do(req)
	if err != nil {
		return ociDescriptor{}, err
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted && resp.StatusCode != http.StatusCreated {
		return ociDescriptor{}, fmt.Errorf("start upload %s: HTTP %d", initURL, resp.StatusCode)
	}
	loc := resp.Header.Get("Location")
	if loc == "" {
		return ociDescriptor{}, fmt.Errorf("start upload %s: missing Location header", initURL)
	}
	uploadURL, err := resolveRelativeURL(initURL, loc)
	if err != nil {
		return ociDescriptor{}, err
	}
	sep := "?"
	if strings.Contains(uploadURL, "?") {
		sep = "&"
	}
	putURL := uploadURL + sep + "digest=" + url.QueryEscape(digest)
	putReq, err := http.NewRequestWithContext(ctx, http.MethodPut, putURL, bytes.NewReader(data))
	if err != nil {
		return ociDescriptor{}, err
	}
	putReq.Header.Set("Content-Type", "application/octet-stream")
	if authHeader != "" {
		putReq.Header.Set("Authorization", authHeader)
	}
	putResp, err := opts.client().Do(putReq)
	if err != nil {
		return ociDescriptor{}, err
	}
	defer func() { _ = putResp.Body.Close() }()
	if putResp.StatusCode < 200 || putResp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(putResp.Body, 4096))
		return ociDescriptor{}, fmt.Errorf("put blob %s: HTTP %d: %s", putURL, putResp.StatusCode, strings.TrimSpace(string(body)))
	}
	return ociDescriptor{
		MediaType: mediaType,
		Digest:    digest,
		Size:      int64(len(data)),
	}, nil
}

func resolveOCIAuth(ctx context.Context, ref OCIRef, action string, opts OCIOptions) (string, error) {
	if opts.BearerToken != "" {
		return "Bearer " + opts.BearerToken, nil
	}
	if envTok := strings.TrimSpace(os.Getenv("SUPERSCHEMATIC_OCI_TOKEN")); envTok != "" {
		return "Bearer " + envTok, nil
	}
	basicAuth := readDockerBasicAuth(ref.Host)

	pingURL := fmt.Sprintf("%s://%s/v2/", ref.Scheme, ref.Host)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, pingURL, nil)
	if err != nil {
		return "", err
	}
	if basicAuth != "" {
		req.Header.Set("Authorization", "Basic "+basicAuth)
	}
	resp, err := opts.client().Do(req)
	if err != nil {
		// Fall back cleanly if registry doesn't support /v2/ ping.
		if basicAuth != "" {
			return "Basic " + basicAuth, nil
		}
		return "", nil
	}
	_ = resp.Body.Close()
	if resp.StatusCode == http.StatusOK {
		if basicAuth != "" {
			return "Basic " + basicAuth, nil
		}
		return "", nil
	}
	if resp.StatusCode != http.StatusUnauthorized {
		return "", nil
	}
	challenge := resp.Header.Get("Www-Authenticate")
	if !strings.HasPrefix(strings.ToLower(challenge), "bearer ") {
		if basicAuth != "" {
			return "Basic " + basicAuth, nil
		}
		return "", nil
	}
	params := parseAuthParams(strings.TrimSpace(challenge[len("bearer "):]))
	realm := params["realm"]
	if realm == "" {
		return "", nil
	}
	q := url.Values{}
	if svc := params["service"]; svc != "" {
		q.Set("service", svc)
	}
	q.Set("scope", fmt.Sprintf("repository:%s:%s", ref.Repository, action))
	tokenURL := realm
	if strings.Contains(tokenURL, "?") {
		tokenURL += "&" + q.Encode()
	} else {
		tokenURL += "?" + q.Encode()
	}
	tokReq, err := http.NewRequestWithContext(ctx, http.MethodGet, tokenURL, nil)
	if err != nil {
		return "", err
	}
	if basicAuth != "" {
		tokReq.Header.Set("Authorization", "Basic "+basicAuth)
	}
	tokResp, err := opts.client().Do(tokReq)
	if err != nil {
		return "", fmt.Errorf("fetch OCI token from %s: %w", realm, err)
	}
	defer func() { _ = tokResp.Body.Close() }()
	if tokResp.StatusCode < 200 || tokResp.StatusCode >= 300 {
		return "", fmt.Errorf("fetch OCI token from %s: HTTP %d", realm, tokResp.StatusCode)
	}
	var payload struct {
		Token       string `json:"token"`
		AccessToken string `json:"access_token"`
	}
	if err := json.NewDecoder(tokResp.Body).Decode(&payload); err != nil {
		return "", fmt.Errorf("decode OCI token response: %w", err)
	}
	tok := payload.Token
	if tok == "" {
		tok = payload.AccessToken
	}
	if tok == "" {
		return "", nil
	}
	return "Bearer " + tok, nil
}

func readDockerBasicAuth(host string) string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	cfgDir := os.Getenv("DOCKER_CONFIG")
	if cfgDir == "" {
		cfgDir = filepath.Join(home, ".docker")
	}
	data, err := os.ReadFile(filepath.Join(cfgDir, "config.json"))
	if err != nil {
		return ""
	}
	var cfg struct {
		Auths map[string]struct {
			Auth     string `json:"auth"`
			Username string `json:"username"`
			Password string `json:"password"`
		} `json:"auths"`
	}
	if err := json.Unmarshal(data, &cfg); err != nil {
		return ""
	}
	for _, key := range []string{host, "https://" + host, "https://" + host + "/v1/", "https://" + host + "/v2/"} {
		if entry, ok := cfg.Auths[key]; ok {
			if entry.Auth != "" {
				return entry.Auth
			}
			if entry.Username != "" || entry.Password != "" {
				return base64.StdEncoding.EncodeToString([]byte(entry.Username + ":" + entry.Password))
			}
		}
	}
	return ""
}

func parseAuthParams(s string) map[string]string {
	out := map[string]string{}
	for len(s) > 0 {
		s = strings.TrimLeft(s, ", ")
		eq := strings.IndexByte(s, '=')
		if eq <= 0 {
			break
		}
		k := strings.TrimSpace(s[:eq])
		s = s[eq+1:]
		var v string
		if strings.HasPrefix(s, `"`) {
			s = s[1:]
			end := strings.IndexByte(s, '"')
			if end < 0 {
				v = s
				s = ""
			} else {
				v = s[:end]
				s = s[end+1:]
			}
		} else {
			comma := strings.IndexByte(s, ',')
			if comma < 0 {
				v = strings.TrimSpace(s)
				s = ""
			} else {
				v = strings.TrimSpace(s[:comma])
				s = s[comma+1:]
			}
		}
		out[strings.ToLower(k)] = v
	}
	return out
}

func resolveRelativeURL(base, rel string) (string, error) {
	b, err := url.Parse(base)
	if err != nil {
		return "", err
	}
	r, err := url.Parse(rel)
	if err != nil {
		return "", err
	}
	return b.ResolveReference(r).String(), nil
}

func sha256Digest(data []byte) string {
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:])
}
