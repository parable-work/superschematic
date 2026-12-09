package bucket

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// awsCredentials are the keys an S3 request is signed with.
type awsCredentials struct {
	AccessKeyID     string
	SecretAccessKey string
	SessionToken    string
	// Expires is when the keys stop working; zero for keys that do not.
	Expires time.Time
}

// awsCredentialSource finds the keys S3 requests are signed with, as the
// AWS SDKs' default chain does, from the first of these the environment
// names: AWS_ACCESS_KEY_ID and AWS_SECRET_ACCESS_KEY (with
// AWS_SESSION_TOKEN); a web identity token (AWS_WEB_IDENTITY_TOKEN_FILE and
// AWS_ROLE_ARN, as IRSA and EKS Pod Identity's predecessor set them), which
// STS exchanges for keys; a container's credentials endpoint
// (AWS_CONTAINER_CREDENTIALS_RELATIVE_URI or _FULL_URI, on ECS and EKS Pod
// Identity); and otherwise the instance's metadata service (IMDSv2). Keys
// that expire are fetched again five minutes before they do.
type awsCredentialSource struct {
	region string
	client *http.Client
	getenv func(string) string

	mu     sync.Mutex
	cached awsCredentials
}

// newAWSCredentialSource is the source of an S3 connection's keys, in
// region, which STS is reached in.
func newAWSCredentialSource(region string, client *http.Client, getenv func(string) string) *awsCredentialSource {
	return &awsCredentialSource{region: region, client: client, getenv: getenv}
}

// awsRefreshWindow is how long before keys expire they are fetched again.
const awsRefreshWindow = 5 * time.Minute

func (s *awsCredentialSource) get(ctx context.Context) (awsCredentials, error) {
	if id, secret := s.getenv("AWS_ACCESS_KEY_ID"), s.getenv("AWS_SECRET_ACCESS_KEY"); id != "" && secret != "" {
		return awsCredentials{AccessKeyID: id, SecretAccessKey: secret, SessionToken: s.getenv("AWS_SESSION_TOKEN")}, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cached.AccessKeyID != "" && (s.cached.Expires.IsZero() || time.Until(s.cached.Expires) > awsRefreshWindow) {
		return s.cached, nil
	}
	var (
		creds awsCredentials
		err   error
	)
	switch {
	case s.getenv("AWS_WEB_IDENTITY_TOKEN_FILE") != "" && s.getenv("AWS_ROLE_ARN") != "":
		creds, err = s.webIdentity(ctx)
	case s.getenv("AWS_CONTAINER_CREDENTIALS_RELATIVE_URI") != "" || s.getenv("AWS_CONTAINER_CREDENTIALS_FULL_URI") != "":
		creds, err = s.container(ctx)
	case strings.EqualFold(s.getenv("AWS_EC2_METADATA_DISABLED"), "true"):
		err = errors.New("no AWS credentials: set AWS_ACCESS_KEY_ID and AWS_SECRET_ACCESS_KEY, or run with a web identity, a container's or the instance's role")
	default:
		creds, err = s.instance(ctx)
	}
	if err != nil {
		return awsCredentials{}, fmt.Errorf("AWS credentials: %w", err)
	}
	s.cached = creds
	return creds, nil
}

// webIdentity exchanges the web identity token for keys with STS's
// AssumeRoleWithWebIdentity, which takes no signature.
func (s *awsCredentialSource) webIdentity(ctx context.Context) (awsCredentials, error) {
	token, err := os.ReadFile(s.getenv("AWS_WEB_IDENTITY_TOKEN_FILE"))
	if err != nil {
		return awsCredentials{}, err
	}
	session := s.getenv("AWS_ROLE_SESSION_NAME")
	if session == "" {
		session = "superschematic-" + strconv.FormatInt(time.Now().Unix(), 10)
	}
	form := url.Values{
		"Action":           {"AssumeRoleWithWebIdentity"},
		"Version":          {"2011-06-15"},
		"RoleArn":          {s.getenv("AWS_ROLE_ARN")},
		"RoleSessionName":  {session},
		"WebIdentityToken": {strings.TrimSpace(string(token))},
	}
	endpoint := s.getenv("AWS_ENDPOINT_URL_STS")
	if endpoint == "" {
		endpoint = "https://sts." + s.region + ".amazonaws.com"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(endpoint, "/")+"/", strings.NewReader(form.Encode()))
	if err != nil {
		return awsCredentials{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	body, err := s.fetch(req)
	if err != nil {
		return awsCredentials{}, fmt.Errorf("STS AssumeRoleWithWebIdentity: %w", err)
	}
	var answer struct {
		Credentials struct {
			AccessKeyID     string    `xml:"AccessKeyId"`
			SecretAccessKey string    `xml:"SecretAccessKey"`
			SessionToken    string    `xml:"SessionToken"`
			Expiration      time.Time `xml:"Expiration"`
		} `xml:"AssumeRoleWithWebIdentityResult>Credentials"`
	}
	if err := xml.Unmarshal(body, &answer); err != nil {
		return awsCredentials{}, fmt.Errorf("STS AssumeRoleWithWebIdentity: %w", err)
	}
	c := answer.Credentials
	return awsCredentials{AccessKeyID: c.AccessKeyID, SecretAccessKey: c.SecretAccessKey, SessionToken: c.SessionToken, Expires: c.Expiration}, nil
}

// container reads the keys a container's credentials endpoint serves.
func (s *awsCredentialSource) container(ctx context.Context) (awsCredentials, error) {
	endpoint := s.getenv("AWS_CONTAINER_CREDENTIALS_FULL_URI")
	if relative := s.getenv("AWS_CONTAINER_CREDENTIALS_RELATIVE_URI"); relative != "" {
		endpoint = "http://169.254.170.2" + relative
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return awsCredentials{}, err
	}
	token := s.getenv("AWS_CONTAINER_AUTHORIZATION_TOKEN")
	if file := s.getenv("AWS_CONTAINER_AUTHORIZATION_TOKEN_FILE"); file != "" {
		data, err := os.ReadFile(file)
		if err != nil {
			return awsCredentials{}, err
		}
		token = strings.TrimSpace(string(data))
	}
	if token != "" {
		req.Header.Set("Authorization", token)
	}
	return s.metadataKeys(req, "the container's credentials endpoint")
}

// instance reads the keys of the instance's role from its metadata
// service, IMDSv2.
func (s *awsCredentialSource) instance(ctx context.Context) (awsCredentials, error) {
	endpoint := strings.TrimRight(s.getenv("AWS_EC2_METADATA_SERVICE_ENDPOINT"), "/")
	if endpoint == "" {
		endpoint = "http://169.254.169.254"
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, endpoint+"/latest/api/token", nil)
	if err != nil {
		return awsCredentials{}, err
	}
	req.Header.Set("X-aws-ec2-metadata-token-ttl-seconds", "21600")
	token, err := s.fetch(req)
	if err != nil {
		return awsCredentials{}, fmt.Errorf("no AWS credentials in the environment, and the instance's metadata service answers none: %w", err)
	}
	get := func(path string) (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint+"/latest/meta-data/iam/security-credentials/"+path, nil)
		if err == nil {
			req.Header.Set("X-aws-ec2-metadata-token", string(token))
		}
		return req, err
	}
	req, err = get("")
	if err != nil {
		return awsCredentials{}, err
	}
	roles, err := s.fetch(req)
	if err != nil {
		return awsCredentials{}, fmt.Errorf("the instance's role: %w", err)
	}
	role, _, _ := strings.Cut(strings.TrimSpace(string(roles)), "\n")
	if role == "" {
		return awsCredentials{}, errors.New("the instance has no role")
	}
	req, err = get(role)
	if err != nil {
		return awsCredentials{}, err
	}
	return s.metadataKeys(req, "the instance's metadata service")
}

// metadataKeys reads the JSON keys a metadata endpoint answers req with.
func (s *awsCredentialSource) metadataKeys(req *http.Request, what string) (awsCredentials, error) {
	body, err := s.fetch(req)
	if err != nil {
		return awsCredentials{}, fmt.Errorf("%s: %w", what, err)
	}
	var keys struct {
		AccessKeyID     string    `json:"AccessKeyId"`
		SecretAccessKey string    `json:"SecretAccessKey"`
		Token           string    `json:"Token"`
		Expiration      time.Time `json:"Expiration"`
	}
	if err := json.Unmarshal(body, &keys); err != nil {
		return awsCredentials{}, fmt.Errorf("%s: %w", what, err)
	}
	if keys.AccessKeyID == "" || keys.SecretAccessKey == "" {
		return awsCredentials{}, fmt.Errorf("%s answered no keys", what)
	}
	return awsCredentials{AccessKeyID: keys.AccessKeyID, SecretAccessKey: keys.SecretAccessKey, SessionToken: keys.Token, Expires: keys.Expiration}, nil
}

// fetch sends req and returns the body of a 2xx answer; the error of
// another holds its status and no more than the start of its body.
func (s *awsCredentialSource) fetch(req *http.Request) ([]byte, error) {
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode/100 != 2 {
		return nil, fmt.Errorf("%s", resp.Status)
	}
	return body, nil
}

// emptySHA256 is the hex SHA-256 of no bytes, a request without a body's
// payload hash.
const emptySHA256 = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"

// sigv4Time is the form of a signature's time, 20060102T150405Z.
const sigv4Time = "20060102T150405Z"

// s3Escape is S3's URI encoding: every byte but A-Z, a-z, 0-9, -, ., _ and
// ~ as %XX, and / too unless keepSlash.
func s3Escape(s string, keepSlash bool) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '.' || c == '_' || c == '~' || keepSlash && c == '/' {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

// canonicalQuery is query as a V4 signature covers it: each name and value
// S3-escaped, in order of name, then value.
func canonicalQuery(query url.Values) string {
	var pairs []string
	for name, values := range query {
		for _, value := range values {
			pairs = append(pairs, s3Escape(name, false)+"="+s3Escape(value, false))
		}
	}
	slices.Sort(pairs)
	return strings.Join(pairs, "&")
}

func hmacSHA256(key []byte, data string) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(data))
	return mac.Sum(nil)
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// sigv4Signature is the V4 signature of canonicalRequest made at stamp in
// region for s3, with secret.
func sigv4Signature(secret, region, stamp, canonicalRequest string) (scope, signature string) {
	day := stamp[:8]
	scope = day + "/" + region + "/s3/aws4_request"
	stringToSign := "AWS4-HMAC-SHA256\n" + stamp + "\n" + scope + "\n" + sha256Hex([]byte(canonicalRequest))
	key := []byte("AWS4" + secret)
	for _, part := range []string{day, region, "s3", "aws4_request"} {
		key = hmacSHA256(key, part)
	}
	return scope, hex.EncodeToString(hmacSHA256(key, stringToSign))
}

// signV4 signs req for S3 with creds at now (AWS Signature Version 4, in
// the Authorization header): it sets X-Amz-Date, X-Amz-Content-Sha256 to
// payloadHash and X-Amz-Security-Token, and signs those, Host, and
// Content-Type and If-None-Match when set. req.URL.RawPath, or its path,
// is the canonical path, as the caller escaped it.
func signV4(req *http.Request, creds awsCredentials, region, payloadHash string, now time.Time) {
	stamp := now.UTC().Format(sigv4Time)
	req.Header.Set("X-Amz-Date", stamp)
	req.Header.Set("X-Amz-Content-Sha256", payloadHash)
	if creds.SessionToken != "" {
		req.Header.Set("X-Amz-Security-Token", creds.SessionToken)
	}
	headers := map[string]string{"host": req.URL.Host}
	for name, values := range req.Header {
		lower := strings.ToLower(name)
		if strings.HasPrefix(lower, "x-amz-") || lower == "content-type" || lower == "if-none-match" {
			headers[lower] = strings.TrimSpace(strings.Join(values, ","))
		}
	}
	names := make([]string, 0, len(headers))
	for name := range headers {
		names = append(names, name)
	}
	slices.Sort(names)
	var canonicalHeaders strings.Builder
	for _, name := range names {
		canonicalHeaders.WriteString(name + ":" + headers[name] + "\n")
	}
	signed := strings.Join(names, ";")
	canonicalRequest := strings.Join([]string{req.Method, req.URL.EscapedPath(), canonicalQuery(req.URL.Query()), canonicalHeaders.String(), signed, payloadHash}, "\n")
	scope, signature := sigv4Signature(creds.SecretAccessKey, region, stamp, canonicalRequest)
	req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential="+creds.AccessKeyID+"/"+scope+", SignedHeaders="+signed+", Signature="+signature)
}

// presignV4 is a V4 presigned URL (query-string authentication) for
// method at u, whose path the caller escaped, made at now and living for
// expires, with an unsigned payload: host, and content-type when
// contentType is set, are its signed headers, so a PUT through it must
// send that Content-Type.
func presignV4(method string, u *url.URL, creds awsCredentials, region, contentType string, expires time.Duration, now time.Time) string {
	stamp := now.UTC().Format(sigv4Time)
	signed := "host"
	canonicalHeaders := "host:" + u.Host + "\n"
	if contentType != "" {
		signed = "content-type;host"
		canonicalHeaders = "content-type:" + strings.TrimSpace(contentType) + "\n" + canonicalHeaders
	}
	query := url.Values{
		"X-Amz-Algorithm":     {"AWS4-HMAC-SHA256"},
		"X-Amz-Credential":    {creds.AccessKeyID + "/" + stamp[:8] + "/" + region + "/s3/aws4_request"},
		"X-Amz-Date":          {stamp},
		"X-Amz-Expires":       {strconv.FormatInt(int64(expires/time.Second), 10)},
		"X-Amz-SignedHeaders": {signed},
	}
	if creds.SessionToken != "" {
		query.Set("X-Amz-Security-Token", creds.SessionToken)
	}
	canonical := canonicalQuery(query)
	canonicalRequest := strings.Join([]string{method, u.EscapedPath(), canonical, canonicalHeaders, signed, "UNSIGNED-PAYLOAD"}, "\n")
	_, signature := sigv4Signature(creds.SecretAccessKey, region, stamp, canonicalRequest)
	return u.Scheme + "://" + u.Host + u.EscapedPath() + "?" + canonical + "&X-Amz-Signature=" + signature
}
