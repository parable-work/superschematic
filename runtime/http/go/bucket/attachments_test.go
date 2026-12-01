package bucket

import (
	"bytes"
	"context"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/parable-work/superschematic/runtime/schema/go/rowrefs"
)

func TestForContentAttachments(t *testing.T) {
	ctx := context.Background()
	raw := newMemBucket()
	content := NewContent(raw, 0)
	adapter := ForContentAttachments(content)

	payload := []byte("hello content bucket attachments")
	put, err := content.Put(ctx, bytes.NewReader(payload), ContentPutOptions{ContentType: "text/plain"})
	if err != nil {
		t.Fatalf("content put: %v", err)
	}
	name, err := adapter.ContentObjectName(put.Hash)
	if err != nil {
		t.Fatalf("ContentObjectName: %v", err)
	}
	if name != ContentPrefix+put.Hash {
		t.Fatalf("ContentObjectName = %q, want %q", name, ContentPrefix+put.Hash)
	}
	has, err := adapter.Has(ctx, put.Hash)
	if err != nil || !has {
		t.Fatalf("Has = (%v, %v), want (true, nil)", has, err)
	}
	size, held, err := adapter.Head(ctx, name)
	if err != nil || !held || size != int64(len(payload)) {
		t.Fatalf("Head = (%d, %v, %v), want (%d, true, nil)", size, held, err, len(payload))
	}
	url, err := adapter.SignedURL(ctx, name, "PUT", time.Minute, "text/plain")
	if err != nil || url == "" {
		t.Fatalf("SignedURL = (%q, %v)", url, err)
	}
	rc, err := adapter.Open(ctx, name)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	got, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("Open bytes = %q, err = %v", got, err)
	}
	if err := adapter.Delete(ctx, name); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := adapter.Open(ctx, name); !errors.Is(err, rowrefs.ErrObjectNotFound) {
		t.Fatalf("Open after Delete = %v, want ErrObjectNotFound", err)
	}
	if err := adapter.Delete(ctx, name); !errors.Is(err, rowrefs.ErrObjectNotFound) {
		t.Fatalf("second Delete = %v, want ErrObjectNotFound", err)
	}
}
