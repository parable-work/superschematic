package bucket

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/parable-work/superschematic/runtime/http/go/stackconfig"
)

// OpenFunc opens the bucket a connection names on one provider, without
// its prefix.
type OpenFunc func(ctx context.Context, conn stackconfig.Bucket) (Bucket, error)

// Open opens the bucket conn names on its provider (#1088), the twin of
// the Rust runtime's bucket::open and the TypeScript runtime's openBucket:
// on s3, Amazon S3 or a store that speaks its API (OpenS3); on azure, Azure
// Blob Storage (OpenAzure); on local, a directory of the host (NewLocal);
// and on gcs, GCS or its emulator, through gcs, since this package imports
// no provider's client: the generated entrypoint's buckets.go passes its
// own, so only a module whose APIs list a bucket requires GCS's. A nil gcs
// refuses a connection on gcs. A connection with a prefix opens the bucket
// under it (NewPrefix). Opening makes no request; the first operation
// does.
func Open(ctx context.Context, conn stackconfig.Bucket, gcs OpenFunc) (Bucket, error) {
	b, err := openProvider(ctx, conn, gcs)
	if err != nil {
		return nil, err
	}
	if conn.Prefix == "" {
		return b, nil
	}
	return NewPrefix(b, conn.Prefix)
}

func openProvider(ctx context.Context, conn stackconfig.Bucket, gcs OpenFunc) (Bucket, error) {
	switch conn.Provider {
	case "", stackconfig.BucketGCS:
		if gcs == nil {
			return nil, fmt.Errorf("bucket %s: open on gcs: this entrypoint opens no bucket on GCS", conn.Name)
		}
		return gcs(ctx, conn)
	case stackconfig.BucketS3:
		return OpenS3(conn)
	case stackconfig.BucketAzure:
		return OpenAzure(conn)
	case stackconfig.BucketLocal:
		if conn.Root == "" {
			return nil, fmt.Errorf("bucket %s: open on local: the connection names no directory", conn.Name)
		}
		return NewLocal(conn.Name, conn.Root)
	}
	return nil, fmt.Errorf("bucket %s: open on %s: no such provider; want gcs, s3, azure or local", conn.Name, conn.Provider)
}

// NewPrefix is the view of b's objects whose names begin with prefix,
// slash-separated segments ending with a slash, as a connection's prefix
// is (#1088): it adds the prefix to every name it is given and strips it
// from every name it answers, so an implementation reads and writes
// products/a.png while the provider holds <prefix>products/a.png. A name
// that would leave the prefix, with a .. or . segment, an empty segment or
// a leading slash, is refused with ErrInvalidObjectName before the provider
// is asked anything; a list's page token goes back to the provider as it
// gave it.
func NewPrefix(b Bucket, prefix string) (Bucket, error) {
	if b == nil {
		return nil, errors.New("bucket: nil bucket")
	}
	if !strings.HasSuffix(prefix, "/") || len(prefix) < 2 {
		return nil, fmt.Errorf("%w: a bucket's prefix is %q; want segments ending with a slash", ErrInvalidObjectName, prefix)
	}
	if err := checkTenantObjectName("", prefix, true); err != nil {
		return nil, err
	}
	return &tenantBucket{base: b, prefix: prefix}, nil
}
