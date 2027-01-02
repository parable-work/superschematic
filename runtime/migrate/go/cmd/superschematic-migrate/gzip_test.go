package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestMaybeGunzip(t *testing.T) {
	plain := []byte(`{"version":1,"service":"shop-db","steps":[]}`)
	got, err := maybeGunzip(plain)
	if err != nil {
		t.Fatalf("plain maybeGunzip: %v", err)
	}
	if !bytes.Equal(got, plain) {
		t.Fatalf("plain mismatch: got %q, want %q", got, plain)
	}

	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(plain); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}

	got, err = maybeGunzip(buf.Bytes())
	if err != nil {
		t.Fatalf("gzip maybeGunzip: %v", err)
	}
	if !bytes.Equal(got, plain) {
		t.Fatalf("gzip mismatch: got %q, want %q", got, plain)
	}

	dir := t.TempDir()
	path := filepath.Join(dir, "plan.json")
	if err := os.WriteFile(path, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err = readPlanDocument(path, options{})
	if err != nil {
		t.Fatalf("readPlanDocument gzip: %v", err)
	}
	if !bytes.Equal(got, plain) {
		t.Fatalf("readPlanDocument gzip mismatch: got %q, want %q", got, plain)
	}

	got, err = (options{}).read(context.Background(), path)
	if err != nil {
		t.Fatalf("options.read gzip: %v", err)
	}
	if !bytes.Equal(got, plain) {
		t.Fatalf("options.read gzip mismatch: got %q, want %q", got, plain)
	}

	// Corrupt gzip header must return an error.
	if _, err := maybeGunzip([]byte{0x1f, 0x8b, 0x00, 0x00}); err == nil {
		t.Fatal("expected error on corrupt gzip payload")
	}
}
