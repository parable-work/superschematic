package bucket

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/parable-work/superschematic/runtime/schema/go/rowrefs"
)

// ForAttachments is b as the generated ORM's attachments read it (D154,
// D184): the bucket a browser uploads a row's files to through a URL the
// ORM signs, which the ORM reads back to hash, and deletes an object from
// once no file names it.
func ForAttachments(b Bucket) rowrefs.Bucket { return attachmentsBucket{b} }

// ForContentAttachments is b as the generated ORM's attachments read a
// content-addressed bucket (D142, D154): objects are named sha256/<hex> on
// b.Raw(), Begin skips signing an upload URL when the hash is already held
// with matching size, and Release deletes from b.Raw() once no file names it.
func ForContentAttachments(b *ContentBucket) rowrefs.ContentBucket {
	return contentAttachmentsBucket{attachmentsBucket: attachmentsBucket{b: b.Raw()}, content: b}
}

type attachmentsBucket struct{ b Bucket }

type contentAttachmentsBucket struct {
	attachmentsBucket
	content *ContentBucket
}

func (a contentAttachmentsBucket) ContentObjectName(hash string) (string, error) {
	return ContentName(hash)
}

func (a contentAttachmentsBucket) Has(ctx context.Context, hash string) (bool, error) {
	return a.content.Has(ctx, hash)
}

func (a contentAttachmentsBucket) Head(ctx context.Context, name string) (int64, bool, error) {
	obj, held, err := a.b.Head(ctx, name)
	if err != nil || !held {
		return 0, false, err
	}
	return obj.Size, true, nil
}

func (a attachmentsBucket) SignedURL(ctx context.Context, name, method string, expires time.Duration, contentType string) (string, error) {
	return a.b.SignedURL(ctx, name, SignedURLOptions{Method: method, Expires: expires, ContentType: contentType})
}

func (a attachmentsBucket) Open(ctx context.Context, name string) (io.ReadCloser, error) {
	r, err := a.b.Get(ctx, name)
	if errors.Is(err, ErrNotFound) {
		return nil, fmt.Errorf("%w: %w", rowrefs.ErrObjectNotFound, err)
	}
	if err != nil {
		return nil, err
	}
	return r, nil
}

func (a attachmentsBucket) Delete(ctx context.Context, name string) error {
	err := a.b.Delete(ctx, name)
	if errors.Is(err, ErrNotFound) {
		return fmt.Errorf("%w: %w", rowrefs.ErrObjectNotFound, err)
	}
	return err
}

func (a attachmentsBucket) Put(ctx context.Context, name string, data []byte, contentType string) error {
	_, err := a.b.Put(ctx, name, bytes.NewReader(data), PutOptions{ContentType: contentType})
	return err
}
