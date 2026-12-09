package bucket

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/parable-work/superschematic/runtime/http/go/stackconfig"
)

// azureVersion is the Blob service version requests name, and a SAS's
// signed version.
const azureVersion = "2021-08-06"

// AzureBucket is a container on Azure Blob Storage (#1088), which Open
// opens for a connection whose provider is azure. It calls the Blob
// service's REST API with net/http, authorized as azureAuth finds: the
// workload holds no key the connection names.
//
// Put reads its body whole and sends one Put Blob: a large object goes to
// the container from the browser, through a signed URL, rather than
// through the server. A put with IfAbsent sends If-None-Match: *, so the
// service writes only when the name is free; the put then reads the blob
// that is there and answers it with Created false (D142). A put's answer
// has no Updated. A list's page token is the service's marker.
//
// A signed URL is a service SAS, signed with the account key, or a user
// delegation SAS, signed with a key the identity's token asks the service
// for. A SAS signs no header, so a PUT URL that names a content type is
// refused rather than made without one, and an upload through a PUT URL
// sends x-ms-blob-type: BlockBlob, as Put Blob reads it.
type AzureBucket struct {
	container string
	account   string
	endpoint  *url.URL
	auth      *azureAuth
	client    *http.Client
	now       func() time.Time
}

var _ Bucket = (*AzureBucket)(nil)

// OpenAzure opens the container an azure connection names: at its
// endpoint, such as Azurite's http://127.0.0.1:10000/devstoreaccount1, or
// at https://<account>.blob.core.windows.net. Opening makes no request;
// the first operation does.
func OpenAzure(conn stackconfig.Bucket) (*AzureBucket, error) {
	return openAzure(conn, os.Getenv, http.DefaultClient)
}

func openAzure(conn stackconfig.Bucket, getenv func(string) string, client *http.Client) (*AzureBucket, error) {
	if conn.Account == "" {
		return nil, fmt.Errorf("bucket %s: open on azure: the connection names no storage account", conn.Name)
	}
	endpoint := conn.Endpoint
	if endpoint == "" {
		endpoint = "https://" + conn.Account + ".blob.core.windows.net"
	}
	u, err := url.Parse(strings.TrimRight(endpoint, "/"))
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return nil, fmt.Errorf("bucket %s: open on azure: endpoint %q is no http or https URL", conn.Name, endpoint)
	}
	auth, err := newAzureAuth(conn.Account, getenv, client)
	if err != nil {
		return nil, fmt.Errorf("bucket %s: open on azure: %w", conn.Name, err)
	}
	return &AzureBucket{container: conn.Name, account: conn.Account, endpoint: u, auth: auth, client: client, now: time.Now}, nil
}

// Name is the container's name.
func (b *AzureBucket) Name() string { return b.container }

// checkBlob refuses a name that is no blob's path of slash-separated
// segments: one with an empty, . or .. segment, or a leading or trailing
// slash.
func (b *AzureBucket) checkBlob(name string) error {
	if err := CheckName(name); err != nil {
		return err
	}
	for _, segment := range strings.Split(name, "/") {
		if segment == "" || segment == "." || segment == ".." {
			return fmt.Errorf("%w: object name %q is no key a bucket on azure takes: want slash-separated segments with no empty, . or .. segment", ErrInvalidObjectName, name)
		}
	}
	return nil
}

// url is the URL of the blob, the container for an empty blob, or the
// service for no container, with query.
func (b *AzureBucket) url(container, blob string, query url.Values) *url.URL {
	u := *b.endpoint
	path := strings.TrimRight(u.Path, "/") + "/"
	if container != "" {
		path += container
		if blob != "" {
			path += "/" + blob
		}
	}
	u.Path = path
	u.RawPath = s3Escape(path, true)
	u.RawQuery = query.Encode()
	return &u
}

func (b *AzureBucket) failed(operation string, err error) error {
	return fmt.Errorf("bucket %s: %s: %w", b.container, operation, err)
}

// do authorizes and sends a request.
func (b *AzureBucket) do(ctx context.Context, method string, u *url.URL, header http.Header, body []byte) (*http.Response, error) {
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, "", reader)
	if err != nil {
		return nil, err
	}
	req.URL, req.Host = u, u.Host
	for name, values := range header {
		req.Header[name] = values
	}
	req.Header.Set("x-ms-date", b.now().UTC().Format(http.TimeFormat))
	req.Header.Set("x-ms-version", azureVersion)
	if err := b.auth.authorize(ctx, req); err != nil {
		return nil, err
	}
	return b.client.Do(req)
}

// azureError is the error a failed answer says: its status, and the
// service's code and message.
func azureError(resp *http.Response) error {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	var answer struct {
		Code    string `xml:"Code"`
		Message string `xml:"Message"`
	}
	if xml.Unmarshal(body, &answer) == nil && answer.Code != "" {
		message, _, _ := strings.Cut(answer.Message, "\n")
		return fmt.Errorf("%s: %s: %s", resp.Status, answer.Code, strings.TrimSpace(message))
	}
	if code := resp.Header.Get("x-ms-error-code"); code != "" {
		return fmt.Errorf("%s: %s", resp.Status, code)
	}
	return errors.New(resp.Status)
}

// Put writes the blob name from body with one Put Blob.
func (b *AzureBucket) Put(ctx context.Context, name string, body io.Reader, opts PutOptions) (PutResult, error) {
	if err := b.checkBlob(name); err != nil {
		return PutResult{}, err
	}
	if strings.IndexFunc(opts.ContentType, unicode.IsControl) >= 0 {
		return PutResult{}, fmt.Errorf("bucket: content type %q holds a control character", opts.ContentType)
	}
	operation := "put " + name
	data, err := io.ReadAll(body)
	if err != nil {
		return PutResult{}, b.failed(operation, fmt.Errorf("read the body: %w", err))
	}
	header := http.Header{"X-Ms-Blob-Type": {"BlockBlob"}}
	if opts.ContentType != "" {
		header.Set("X-Ms-Blob-Content-Type", opts.ContentType)
	}
	if opts.IfAbsent {
		header.Set("If-None-Match", "*")
	}
	resp, err := b.do(ctx, http.MethodPut, b.url(b.container, name, nil), header, data)
	if err != nil {
		return PutResult{}, b.failed(operation, err)
	}
	defer func() { _ = resp.Body.Close() }()
	switch {
	case resp.StatusCode/100 == 2:
		return PutResult{Object: Object{Name: name, Size: int64(len(data)), ContentType: opts.ContentType}, Created: true}, nil
	case opts.IfAbsent && (resp.StatusCode == http.StatusConflict || resp.StatusCode == http.StatusPreconditionFailed):
		held, found, err := b.Head(ctx, name)
		switch {
		case err != nil:
			return PutResult{}, err
		case !found:
			return PutResult{}, b.failed(operation, errors.New("the object was there when put looked and gone when it read it; put it again"))
		}
		return PutResult{Object: held}, nil
	}
	return PutResult{}, b.failed(operation, azureError(resp))
}

// Head returns what the container holds of the blob name.
func (b *AzureBucket) Head(ctx context.Context, name string) (Object, bool, error) {
	if err := b.checkBlob(name); err != nil {
		return Object{}, false, err
	}
	resp, err := b.do(ctx, http.MethodHead, b.url(b.container, name, nil), nil, nil)
	if err != nil {
		return Object{}, false, b.failed("head "+name, err)
	}
	defer func() { _ = resp.Body.Close() }()
	switch {
	case resp.StatusCode == http.StatusNotFound:
		return Object{}, false, nil
	case resp.StatusCode/100 != 2:
		return Object{}, false, b.failed("head "+name, azureError(resp))
	}
	return objectOfHeaders(name, resp.Header), true, nil
}

// Get opens the blob name for reading.
func (b *AzureBucket) Get(ctx context.Context, name string) (*Reader, error) {
	if err := b.checkBlob(name); err != nil {
		return nil, err
	}
	resp, err := b.do(ctx, http.MethodGet, b.url(b.container, name, nil), nil, nil)
	if err != nil {
		return nil, b.failed("get "+name, err)
	}
	switch {
	case resp.StatusCode == http.StatusNotFound:
		_ = resp.Body.Close()
		return nil, b.failed("get "+name, ErrNotFound)
	case resp.StatusCode/100 != 2:
		err := azureError(resp)
		_ = resp.Body.Close()
		return nil, b.failed("get "+name, err)
	}
	return &Reader{ReadCloser: resp.Body, Object: objectOfHeaders(name, resp.Header)}, nil
}

// Delete removes the blob name.
func (b *AzureBucket) Delete(ctx context.Context, name string) error {
	if err := b.checkBlob(name); err != nil {
		return err
	}
	resp, err := b.do(ctx, http.MethodDelete, b.url(b.container, name, nil), nil, nil)
	if err != nil {
		return b.failed("delete "+name, err)
	}
	defer func() { _ = resp.Body.Close() }()
	switch {
	case resp.StatusCode == http.StatusNotFound:
		return b.failed("delete "+name, ErrNotFound)
	case resp.StatusCode/100 != 2:
		return b.failed("delete "+name, azureError(resp))
	}
	return nil
}

// List returns a page of the blobs whose names begin with opts.Prefix with
// List Blobs, in name order; a page token is the service's marker.
func (b *AzureBucket) List(ctx context.Context, opts ListOptions) (Page, error) {
	size := opts.PageSize
	if size <= 0 {
		size = DefaultPageSize
	}
	query := url.Values{"restype": {"container"}, "comp": {"list"}, "maxresults": {strconv.Itoa(size)}}
	if opts.Prefix != "" {
		query.Set("prefix", opts.Prefix)
	}
	if opts.PageToken != "" {
		query.Set("marker", opts.PageToken)
	}
	operation := fmt.Sprintf("list %q", opts.Prefix)
	resp, err := b.do(ctx, http.MethodGet, b.url(b.container, "", query), nil, nil)
	if err != nil {
		return Page{}, b.failed(operation, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode/100 != 2 {
		return Page{}, b.failed(operation, azureError(resp))
	}
	var answer struct {
		Blobs []struct {
			Name       string `xml:"Name"`
			Properties struct {
				ContentLength int64  `xml:"Content-Length"`
				ContentType   string `xml:"Content-Type"`
				LastModified  string `xml:"Last-Modified"`
			} `xml:"Properties"`
		} `xml:"Blobs>Blob"`
		NextMarker string `xml:"NextMarker"`
	}
	if err := xml.NewDecoder(resp.Body).Decode(&answer); err != nil {
		return Page{}, b.failed(operation, err)
	}
	page := Page{Objects: make([]Object, len(answer.Blobs)), NextPageToken: answer.NextMarker}
	for i, blob := range answer.Blobs {
		updated, _ := http.ParseTime(blob.Properties.LastModified)
		page.Objects[i] = Object{Name: blob.Name, Size: blob.Properties.ContentLength, ContentType: blob.Properties.ContentType, Updated: updated}
	}
	return page, nil
}

// azureSASTime is the form of a SAS's times.
const azureSASTime = "2006-01-02T15:04:05Z"

// SignedURL signs a SAS URL for the blob name: a service SAS with the
// account key, or a user delegation SAS with the identity's token. A PUT
// URL that names a content type is refused: a SAS binds no header.
func (b *AzureBucket) SignedURL(ctx context.Context, name string, opts SignedURLOptions) (string, error) {
	if err := b.checkBlob(name); err != nil {
		return "", err
	}
	if err := opts.Check(); err != nil {
		return "", err
	}
	operation := fmt.Sprintf("sign a %s URL for %s", opts.Method, name)
	if opts.ContentType != "" {
		return "", b.failed(operation, errors.New("a shared access signature on Azure binds no Content-Type, so it cannot make an upload send one; sign the PUT URL without a content type"))
	}
	permissions := "r"
	if opts.Method == MethodPut {
		permissions = "cw"
	}
	now := b.now().UTC()
	expiry := now.Add(opts.Expires).Format(azureSASTime)
	resource := "/blob/" + b.account + "/" + b.container + "/" + name
	query := url.Values{"sv": {azureVersion}, "sr": {"b"}, "sp": {permissions}, "se": {expiry}}
	var stringToSign string
	var key []byte
	switch {
	case b.auth.key != nil:
		key = b.auth.key
		// The fields of a service SAS, version 2020-12-06 and later.
		stringToSign = strings.Join([]string{permissions, "", expiry, resource, "", "", "", azureVersion, "b", "", "", "", "", "", "", ""}, "\n")
	case b.auth.sas != nil:
		return "", b.failed(operation, errors.New("a container reached with a shared access signature signs no URL; give the workload the account key or an identity"))
	default:
		delegation, err := b.userDelegationKey(ctx, now, now.Add(opts.Expires))
		if err != nil {
			return "", b.failed(operation, err)
		}
		key, err = base64.StdEncoding.DecodeString(delegation.Value)
		if err != nil {
			return "", b.failed(operation, errors.New("the user delegation key is no base64 key"))
		}
		for name, value := range map[string]string{"skoid": delegation.SignedOid, "sktid": delegation.SignedTid, "skt": delegation.SignedStart, "ske": delegation.SignedExpiry, "sks": delegation.SignedService, "skv": delegation.SignedVersion} {
			query.Set(name, value)
		}
		// The fields of a user delegation SAS, version 2020-12-06 and later.
		stringToSign = strings.Join([]string{permissions, "", expiry, resource, delegation.SignedOid, delegation.SignedTid, delegation.SignedStart, delegation.SignedExpiry, delegation.SignedService, delegation.SignedVersion, "", "", "", "", "", azureVersion, "b", "", "", "", "", "", "", ""}, "\n")
	}
	query.Set("sig", base64.StdEncoding.EncodeToString(hmacSHA256(key, stringToSign)))
	return b.url(b.container, name, query).String(), nil
}

// azureDelegationKey is a user delegation key, as Get User Delegation Key
// answers it.
type azureDelegationKey struct {
	SignedOid     string `xml:"SignedOid"`
	SignedTid     string `xml:"SignedTid"`
	SignedStart   string `xml:"SignedStart"`
	SignedExpiry  string `xml:"SignedExpiry"`
	SignedService string `xml:"SignedService"`
	SignedVersion string `xml:"SignedVersion"`
	Value         string `xml:"Value"`
}

// userDelegationKey asks the service for a user delegation key valid from
// start to expiry, which a token authorizes.
func (b *AzureBucket) userDelegationKey(ctx context.Context, start, expiry time.Time) (azureDelegationKey, error) {
	body := fmt.Sprintf("<?xml version=\"1.0\" encoding=\"utf-8\"?><KeyInfo><Start>%s</Start><Expiry>%s</Expiry></KeyInfo>", start.Add(-time.Minute).Format(azureSASTime), expiry.Add(time.Minute).Format(azureSASTime))
	resp, err := b.do(ctx, http.MethodPost, b.url("", "", url.Values{"restype": {"service"}, "comp": {"userdelegationkey"}}), http.Header{"Content-Type": {"application/xml"}}, []byte(body))
	if err != nil {
		return azureDelegationKey{}, fmt.Errorf("a user delegation key: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode/100 != 2 {
		return azureDelegationKey{}, fmt.Errorf("a user delegation key: %w", azureError(resp))
	}
	var key azureDelegationKey
	if err := xml.NewDecoder(resp.Body).Decode(&key); err != nil {
		return azureDelegationKey{}, fmt.Errorf("a user delegation key: %w", err)
	}
	return key, nil
}
