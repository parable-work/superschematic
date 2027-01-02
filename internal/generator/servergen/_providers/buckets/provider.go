// Package buckets opens the bucket named by each connection using
// bucket.Open. It supplies the GCS client and the runtime handles S3,
// Azure Blob Storage and local directories (D54).
//
// A GCS connection with an endpoint, or a process with STORAGE_EMULATOR_HOST
// set, reaches an emulator, with no credential. On GCS the client takes the
// application default credentials: on Cloud Run, the workload's own account.
//
// A signed URL is a V4 one. On GCS the client signs it as the workload's
// account through IAM's signBlob, which needs the account to hold
// roles/iam.serviceAccountTokenCreator on itself; the gcp target grants it.
// Against an emulator, it signs a V4 URL for the emulator's host with an RSA
// key the process generates once, which nothing checks: fake-gcs-server
// takes a PUT at an object's path only when it carries a V4 signature's
// parameters, and checks no signature.
package buckets

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"cloud.google.com/go/storage"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/iterator"
	"google.golang.org/api/option"

	"github.com/parable-work/superschematic/runtime/http/go/bucket"
	"github.com/parable-work/superschematic/runtime/http/go/stackconfig"
)

// emulatorSigner is the account a signed URL for an emulator names: no
// account, since nothing checks the signature.
const emulatorSigner = "emulator@superschematic.local"

// gcsClients are the process's GCS clients, by endpoint: GCS's under "",
// and each emulator's; and the key it signs an emulator's URLs with, made
// when first needed.
var gcsClients = struct {
	sync.Mutex
	byEndpoint  map[string]*storage.Client
	emulatorKey []byte
}{byEndpoint: map[string]*storage.Client{}}

// Open opens the bucket field named field on the provider its
// connection names, under its prefix. Opening makes no request; the first
// operation does.
func Open(ctx context.Context, field string, conn stackconfig.Bucket) (bucket.Bucket, error) {
	b, err := bucket.Open(ctx, conn, openGCSBucket)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", field, err)
	}
	return b, nil
}

// openGCSBucket opens a bucket on GCS, which the environment names as
// field_NAME, and field_ENDPOINT when an emulator serves the bucket.
func openGCSBucket(ctx context.Context, conn stackconfig.Bucket) (bucket.Bucket, error) {
	endpoint := emulatorEndpoint(conn)
	client, err := gcsClient(ctx, endpoint)
	if err != nil {
		return nil, err
	}
	b := &gcsBucket{name: conn.Name, handle: client.Bucket(conn.Name)}
	if endpoint != "" {
		u, err := url.Parse(endpoint)
		if err != nil {
			return nil, fmt.Errorf("endpoint: %w", err)
		}
		key, err := emulatorKey()
		if err != nil {
			return nil, err
		}
		b.emulator = &emulatorSigning{host: u.Host, insecure: u.Scheme == "http", key: key}
	}
	return b, nil
}

// emulatorEndpoint is the endpoint of the emulator conn reaches: its
// endpoint, or STORAGE_EMULATOR_HOST's, with http:// when it names no
// scheme; empty for GCS itself.
func emulatorEndpoint(conn stackconfig.Bucket) string {
	endpoint := conn.Endpoint
	if endpoint == "" {
		endpoint = os.Getenv("STORAGE_EMULATOR_HOST")
	}
	if endpoint != "" && !strings.Contains(endpoint, "://") {
		endpoint = "http://" + endpoint
	}
	return strings.TrimRight(endpoint, "/")
}

// gcsClient returns the process's client of endpoint, made when first
// asked for: GCS's with the application default credentials, or an
// emulator's with none.
func gcsClient(ctx context.Context, endpoint string) (*storage.Client, error) {
	gcsClients.Lock()
	defer gcsClients.Unlock()
	if client, ok := gcsClients.byEndpoint[endpoint]; ok {
		return client, nil
	}
	var opts []option.ClientOption
	if endpoint != "" {
		opts = append(opts, option.WithEndpoint(endpoint+"/storage/v1/"), option.WithoutAuthentication())
	}
	client, err := storage.NewClient(ctx, opts...)
	if err != nil {
		return nil, fmt.Errorf("a GCS client: %w", err)
	}
	gcsClients.byEndpoint[endpoint] = client
	return client, nil
}

// emulatorKey is the RSA key, as a PKCS #8 PEM block, the process signs an
// emulator's URLs with.
func emulatorKey() ([]byte, error) {
	gcsClients.Lock()
	defer gcsClients.Unlock()
	if gcsClients.emulatorKey == nil {
		key, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			return nil, fmt.Errorf("a key to sign the emulator's URLs with: %w", err)
		}
		der, err := x509.MarshalPKCS8PrivateKey(key)
		if err != nil {
			return nil, fmt.Errorf("a key to sign the emulator's URLs with: %w", err)
		}
		gcsClients.emulatorKey = pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
	}
	return gcsClients.emulatorKey, nil
}

// Close closes the process's GCS clients.
func Close() {
	gcsClients.Lock()
	defer gcsClients.Unlock()
	for endpoint, client := range gcsClients.byEndpoint {
		_ = client.Close()
		delete(gcsClients.byEndpoint, endpoint)
	}
}

// gcsBucket is a bucket on GCS, or on an emulator that serves its API.
type gcsBucket struct {
	name   string
	handle *storage.BucketHandle

	// emulator, for a bucket on an emulator, is how its URLs are signed.
	emulator *emulatorSigning
}

// emulatorSigning signs URLs for an emulator at host with key.
type emulatorSigning struct {
	host     string
	insecure bool
	key      []byte
}

var _ bucket.Bucket = (*gcsBucket)(nil)

func (b *gcsBucket) Name() string { return b.name }

func (b *gcsBucket) Put(ctx context.Context, name string, body io.Reader, opts bucket.PutOptions) (bucket.PutResult, error) {
	if err := bucket.CheckName(name); err != nil {
		return bucket.PutResult{}, err
	}
	// Cancelling the writer's context abandons the upload, so a failed
	// copy leaves no object.
	writeCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	object := b.handle.Object(name)
	if opts.IfAbsent {
		// GCS writes only when the name is free, ifGenerationMatch=0, and
		// answers 412 when it is not (D142).
		object = object.If(storage.Conditions{DoesNotExist: true})
	}
	w := object.NewWriter(writeCtx)
	w.ContentType = opts.ContentType
	if opts.IfAbsent {
		// One request, as the TypeScript client's resumable: false. Past
		// the writer's chunk size an upload is resumable, and its 412 can
		// come from a write as well as from Close.
		w.ChunkSize = 0
	}
	_, err := io.Copy(w, body)
	if err != nil {
		cancel()
		_ = w.Close()
	} else {
		err = w.Close()
	}
	if err != nil {
		var refused *googleapi.Error
		if opts.IfAbsent && errors.As(err, &refused) && refused.Code == http.StatusPreconditionFailed {
			held, found, err := b.Head(ctx, name)
			switch {
			case err != nil:
				return bucket.PutResult{}, err
			case !found:
				return bucket.PutResult{}, fmt.Errorf("bucket %s: put %s: the object was there when put looked and gone when it read it; put it again", b.name, name)
			}
			return bucket.PutResult{Object: held}, nil
		}
		return bucket.PutResult{}, fmt.Errorf("bucket %s: put %s: %w", b.name, name, err)
	}
	return bucket.PutResult{Object: objectOf(w.Attrs()), Created: true}, nil
}

func (b *gcsBucket) Head(ctx context.Context, name string) (bucket.Object, bool, error) {
	if err := bucket.CheckName(name); err != nil {
		return bucket.Object{}, false, err
	}
	attrs, err := b.handle.Object(name).Attrs(ctx)
	if errors.Is(err, storage.ErrObjectNotExist) {
		return bucket.Object{}, false, nil
	}
	if err != nil {
		return bucket.Object{}, false, fmt.Errorf("bucket %s: head %s: %w", b.name, name, err)
	}
	return objectOf(attrs), true, nil
}

func (b *gcsBucket) Get(ctx context.Context, name string) (*bucket.Reader, error) {
	if err := bucket.CheckName(name); err != nil {
		return nil, err
	}
	r, err := b.handle.Object(name).NewReader(ctx)
	if errors.Is(err, storage.ErrObjectNotExist) {
		return nil, fmt.Errorf("bucket %s: get %s: %w", b.name, name, bucket.ErrNotFound)
	}
	if err != nil {
		return nil, fmt.Errorf("bucket %s: get %s: %w", b.name, name, err)
	}
	return &bucket.Reader{ReadCloser: r, Object: bucket.Object{
		Name:        name,
		Size:        r.Attrs.Size,
		ContentType: r.Attrs.ContentType,
		Updated:     r.Attrs.LastModified,
	}}, nil
}

func (b *gcsBucket) Delete(ctx context.Context, name string) error {
	if err := bucket.CheckName(name); err != nil {
		return err
	}
	err := b.handle.Object(name).Delete(ctx)
	if errors.Is(err, storage.ErrObjectNotExist) {
		return fmt.Errorf("bucket %s: delete %s: %w", b.name, name, bucket.ErrNotFound)
	}
	if err != nil {
		return fmt.Errorf("bucket %s: delete %s: %w", b.name, name, err)
	}
	return nil
}

func (b *gcsBucket) List(ctx context.Context, opts bucket.ListOptions) (bucket.Page, error) {
	size := opts.PageSize
	if size <= 0 {
		size = bucket.DefaultPageSize
	}
	query := &storage.Query{Prefix: opts.Prefix}
	if err := query.SetAttrSelection([]string{"Name", "Size", "ContentType", "Updated"}); err != nil {
		return bucket.Page{}, err
	}
	var attrs []*storage.ObjectAttrs
	next, err := iterator.NewPager(b.handle.Objects(ctx, query), size, opts.PageToken).NextPage(&attrs)
	if err != nil {
		return bucket.Page{}, fmt.Errorf("bucket %s: list %q: %w", b.name, opts.Prefix, err)
	}
	page := bucket.Page{Objects: make([]bucket.Object, len(attrs)), NextPageToken: next}
	for i, a := range attrs {
		page.Objects[i] = objectOf(a)
	}
	return page, nil
}

func (b *gcsBucket) SignedURL(_ context.Context, name string, opts bucket.SignedURLOptions) (string, error) {
	if err := bucket.CheckName(name); err != nil {
		return "", err
	}
	if err := opts.Check(); err != nil {
		return "", err
	}
	signed := &storage.SignedURLOptions{
		Scheme:      storage.SigningSchemeV4,
		Method:      opts.Method,
		Expires:     time.Now().Add(opts.Expires),
		ContentType: opts.ContentType,
	}
	if e := b.emulator; e != nil {
		signed.GoogleAccessID, signed.PrivateKey = emulatorSigner, e.key
		signed.Hostname, signed.Insecure, signed.Style = e.host, e.insecure, storage.PathStyle()
	}
	u, err := b.handle.SignedURL(name, signed)
	if err != nil {
		return "", fmt.Errorf("bucket %s: sign a URL for %s: %w", b.name, name, err)
	}
	return u, nil
}

// objectOf is what the runtime's bucket package holds of an object.
func objectOf(a *storage.ObjectAttrs) bucket.Object {
	if a == nil {
		return bucket.Object{}
	}
	return bucket.Object{Name: a.Name, Size: a.Size, ContentType: a.ContentType, Updated: a.Updated}
}
