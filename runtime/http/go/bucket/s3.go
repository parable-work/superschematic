package bucket

import (
	"bytes"
	"context"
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

// S3Bucket is a bucket on Amazon S3, or on a store that speaks its API,
// such as R2 or MinIO (#1088), which Open opens for a connection whose
// provider is s3. It calls S3's REST API with net/http, signing each
// request with Signature Version 4, as the identity awsCredentialSource
// finds: the workload holds no key the connection names.
//
// Put reads its body whole and sends one request: a large object goes to
// the bucket from the browser, through a signed URL, rather than through
// the server. A put with IfAbsent sends If-None-Match: *, so the store
// writes only when the name is free; the put then reads the object that is
// there and answers it with Created false (D142). A put's answer has no
// Updated: S3's put does not say when. A list's objects carry no content
// type, which S3's list does not answer. Delete heads the object first,
// since S3 deletes a missing object without a word.
//
// A signed URL is a V4 presigned one, with the Content-Type a PUT must
// send among its signed headers.
type S3Bucket struct {
	name      string
	endpoint  *url.URL
	pathStyle bool
	region    string
	creds     *awsCredentialSource
	client    *http.Client
	now       func() time.Time
}

var _ Bucket = (*S3Bucket)(nil)

// OpenS3 opens the bucket an s3 connection names: at its endpoint, or at
// S3's in its region (its own, AWS_REGION's, AWS_DEFAULT_REGION's, or
// us-east-1), as a path of the endpoint's URL unless PathStyle is false.
// Opening makes no request; the first operation does.
func OpenS3(conn stackconfig.Bucket) (*S3Bucket, error) {
	return openS3(conn, os.Getenv, http.DefaultClient)
}

func openS3(conn stackconfig.Bucket, getenv func(string) string, client *http.Client) (*S3Bucket, error) {
	region := conn.Region
	for _, name := range []string{"AWS_REGION", "AWS_DEFAULT_REGION"} {
		if region == "" {
			region = getenv(name)
		}
	}
	if region == "" {
		region = "us-east-1"
	}
	endpoint := conn.Endpoint
	if endpoint == "" {
		endpoint = "https://s3." + region + ".amazonaws.com"
	}
	u, err := url.Parse(strings.TrimRight(endpoint, "/"))
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return nil, fmt.Errorf("bucket %s: open on s3: endpoint %q is no http or https URL", conn.Name, endpoint)
	}
	return &S3Bucket{
		name:      conn.Name,
		endpoint:  u,
		pathStyle: conn.PathStyle == nil || *conn.PathStyle,
		region:    region,
		creds:     newAWSCredentialSource(region, client, getenv),
		client:    client,
		now:       time.Now,
	}, nil
}

// Name is the bucket's name.
func (b *S3Bucket) Name() string { return b.name }

// checkKey refuses a name that is no key S3 takes as slash-separated
// segments: one with an empty, . or .. segment, or a leading or trailing
// slash.
func (b *S3Bucket) checkKey(name string) error {
	if err := CheckName(name); err != nil {
		return err
	}
	for _, segment := range strings.Split(name, "/") {
		if segment == "" || segment == "." || segment == ".." {
			return fmt.Errorf("%w: object name %q is no key a bucket on s3 takes: want slash-separated segments with no empty, . or .. segment", ErrInvalidObjectName, name)
		}
	}
	return nil
}

// url is the URL of the object key, or of the bucket for an empty key,
// with query.
func (b *S3Bucket) url(key string, query url.Values) *url.URL {
	u := *b.endpoint
	path := strings.TrimRight(u.Path, "/")
	if b.pathStyle {
		path += "/" + b.name
	} else {
		u.Host = b.name + "." + u.Host
	}
	if key != "" || !b.pathStyle {
		path += "/" + key
	}
	u.Path = path
	u.RawPath = s3Escape(path, true)
	u.RawQuery = canonicalQuery(query)
	return &u
}

func (b *S3Bucket) failed(operation string, err error) error {
	return fmt.Errorf("bucket %s: %s: %w", b.name, operation, err)
}

// do signs and sends a request for key with body, which it hashes.
func (b *S3Bucket) do(ctx context.Context, method, key string, query url.Values, header http.Header, body []byte) (*http.Response, error) {
	creds, err := b.creds.get(ctx)
	if err != nil {
		return nil, err
	}
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, "", reader)
	if err != nil {
		return nil, err
	}
	req.URL = b.url(key, query)
	req.Host = req.URL.Host
	for name, values := range header {
		req.Header[name] = values
	}
	hash := emptySHA256
	if body != nil {
		hash = sha256Hex(body)
	}
	signV4(req, creds, b.region, hash, b.now())
	return b.client.Do(req)
}

// s3Error is the error a failed answer says: its status, and S3's code and
// message.
func s3Error(resp *http.Response) error {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	var answer struct {
		Code    string `xml:"Code"`
		Message string `xml:"Message"`
	}
	if xml.Unmarshal(body, &answer) == nil && answer.Code != "" {
		return fmt.Errorf("%s: %s: %s", resp.Status, answer.Code, answer.Message)
	}
	return errors.New(resp.Status)
}

// s3ConflictRetries bounds the puts IfAbsent sends again after S3 answers
// 409, a conditional write of the name in flight.
const s3ConflictRetries = 5

// Put writes the object name from body in one request.
func (b *S3Bucket) Put(ctx context.Context, name string, body io.Reader, opts PutOptions) (PutResult, error) {
	if err := b.checkKey(name); err != nil {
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
	header := http.Header{}
	if opts.ContentType != "" {
		header.Set("Content-Type", opts.ContentType)
	}
	if opts.IfAbsent {
		header.Set("If-None-Match", "*")
	}
	for attempt := 0; ; attempt++ {
		resp, err := b.do(ctx, http.MethodPut, name, nil, header, data)
		if err != nil {
			return PutResult{}, b.failed(operation, err)
		}
		switch {
		case resp.StatusCode/100 == 2:
			_ = resp.Body.Close()
			return PutResult{Object: Object{Name: name, Size: int64(len(data)), ContentType: opts.ContentType}, Created: true}, nil
		case opts.IfAbsent && resp.StatusCode == http.StatusConflict && attempt < s3ConflictRetries:
			// Another conditional write of the name is in flight.
			_ = resp.Body.Close()
			select {
			case <-ctx.Done():
				return PutResult{}, b.failed(operation, ctx.Err())
			case <-time.After(time.Duration(attempt+1) * 50 * time.Millisecond):
			}
			continue
		case opts.IfAbsent && resp.StatusCode == http.StatusPreconditionFailed:
			_ = resp.Body.Close()
			held, found, err := b.Head(ctx, name)
			switch {
			case err != nil:
				return PutResult{}, err
			case !found:
				return PutResult{}, b.failed(operation, errors.New("the object was there when put looked and gone when it read it; put it again"))
			}
			return PutResult{Object: held}, nil
		}
		err = s3Error(resp)
		_ = resp.Body.Close()
		return PutResult{}, b.failed(operation, err)
	}
}

// objectOfHeaders is what an answer's headers say of the object name.
func objectOfHeaders(name string, header http.Header) Object {
	size, _ := strconv.ParseInt(header.Get("Content-Length"), 10, 64)
	updated, _ := http.ParseTime(header.Get("Last-Modified"))
	return Object{Name: name, Size: size, ContentType: header.Get("Content-Type"), Updated: updated}
}

// Head returns what the bucket holds of the object name.
func (b *S3Bucket) Head(ctx context.Context, name string) (Object, bool, error) {
	if err := b.checkKey(name); err != nil {
		return Object{}, false, err
	}
	resp, err := b.do(ctx, http.MethodHead, name, nil, nil, nil)
	if err != nil {
		return Object{}, false, b.failed("head "+name, err)
	}
	defer func() { _ = resp.Body.Close() }()
	switch {
	case resp.StatusCode == http.StatusNotFound:
		return Object{}, false, nil
	case resp.StatusCode/100 != 2:
		return Object{}, false, b.failed("head "+name, errors.New(resp.Status))
	}
	return objectOfHeaders(name, resp.Header), true, nil
}

// Get opens the object name for reading.
func (b *S3Bucket) Get(ctx context.Context, name string) (*Reader, error) {
	if err := b.checkKey(name); err != nil {
		return nil, err
	}
	resp, err := b.do(ctx, http.MethodGet, name, nil, nil, nil)
	if err != nil {
		return nil, b.failed("get "+name, err)
	}
	switch {
	case resp.StatusCode == http.StatusNotFound:
		_ = resp.Body.Close()
		return nil, b.failed("get "+name, ErrNotFound)
	case resp.StatusCode/100 != 2:
		err := s3Error(resp)
		_ = resp.Body.Close()
		return nil, b.failed("get "+name, err)
	}
	return &Reader{ReadCloser: resp.Body, Object: objectOfHeaders(name, resp.Header)}, nil
}

// Delete removes the object name, which it heads first: S3 deletes a
// missing object without a word.
func (b *S3Bucket) Delete(ctx context.Context, name string) error {
	if _, found, err := b.Head(ctx, name); err != nil {
		return err
	} else if !found {
		return b.failed("delete "+name, ErrNotFound)
	}
	resp, err := b.do(ctx, http.MethodDelete, name, nil, nil, nil)
	if err != nil {
		return b.failed("delete "+name, err)
	}
	defer func() { _ = resp.Body.Close() }()
	switch {
	case resp.StatusCode == http.StatusNotFound:
		return b.failed("delete "+name, ErrNotFound)
	case resp.StatusCode/100 != 2:
		return b.failed("delete "+name, s3Error(resp))
	}
	return nil
}

// List returns a page of the objects whose names begin with opts.Prefix
// with S3's ListObjectsV2, in name order; a page token is the last name of
// the page before.
func (b *S3Bucket) List(ctx context.Context, opts ListOptions) (Page, error) {
	size := opts.PageSize
	if size <= 0 {
		size = DefaultPageSize
	}
	query := url.Values{"list-type": {"2"}, "max-keys": {strconv.Itoa(size)}}
	if opts.Prefix != "" {
		query.Set("prefix", opts.Prefix)
	}
	if opts.PageToken != "" {
		query.Set("start-after", opts.PageToken)
	}
	resp, err := b.do(ctx, http.MethodGet, "", query, nil, nil)
	if err != nil {
		return Page{}, b.failed(fmt.Sprintf("list %q", opts.Prefix), err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode/100 != 2 {
		return Page{}, b.failed(fmt.Sprintf("list %q", opts.Prefix), s3Error(resp))
	}
	var answer struct {
		IsTruncated bool `xml:"IsTruncated"`
		Contents    []struct {
			Key          string    `xml:"Key"`
			Size         int64     `xml:"Size"`
			LastModified time.Time `xml:"LastModified"`
		} `xml:"Contents"`
	}
	if err := xml.NewDecoder(resp.Body).Decode(&answer); err != nil {
		return Page{}, b.failed(fmt.Sprintf("list %q", opts.Prefix), err)
	}
	page := Page{Objects: make([]Object, len(answer.Contents))}
	for i, c := range answer.Contents {
		page.Objects[i] = Object{Name: c.Key, Size: c.Size, Updated: c.LastModified}
	}
	if answer.IsTruncated && len(page.Objects) > 0 {
		page.NextPageToken = page.Objects[len(page.Objects)-1].Name
	}
	return page, nil
}

// SignedURL presigns a V4 URL for the object name, which covers the
// Content-Type a PUT must send when opts names one.
func (b *S3Bucket) SignedURL(ctx context.Context, name string, opts SignedURLOptions) (string, error) {
	if err := b.checkKey(name); err != nil {
		return "", err
	}
	if err := opts.Check(); err != nil {
		return "", err
	}
	if strings.IndexFunc(opts.ContentType, unicode.IsControl) >= 0 {
		return "", fmt.Errorf("bucket: content type %q holds a control character", opts.ContentType)
	}
	creds, err := b.creds.get(ctx)
	if err != nil {
		return "", b.failed(fmt.Sprintf("sign a %s URL for %s", opts.Method, name), err)
	}
	return presignV4(opts.Method, b.url(name, nil), creds, b.region, opts.ContentType, opts.Expires, b.now()), nil
}
