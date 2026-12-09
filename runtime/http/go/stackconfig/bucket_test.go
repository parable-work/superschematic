package stackconfig

import (
	"strings"
	"testing"
)

func loadB(pairs ...string) (Bucket, error) {
	env := map[string]string{}
	for i := 0; i+1 < len(pairs); i += 2 {
		env["B_"+pairs[i]] = pairs[i+1]
	}
	return loadBucket("B", func(name string) string { return env[name] })
}

// TestBucketPrefix: a prefix is slash-separated segments, held with a slash
// after the last (#1088).
func TestBucketPrefix(t *testing.T) {
	for _, bad := range []string{"/a", "a//b", "a/../b", ".", `a\b`, "a\nb", "/", "a//"} {
		_, err := loadB("NAME", "m", "PREFIX", bad)
		if err == nil || strings.Count(err.Error(), "\n") != 0 || !strings.HasPrefix(err.Error(), "environment variable B_PREFIX is") {
			t.Errorf("prefix %q: %v", bad, err)
		}
	}
	for ok, want := range map[string]string{"a": "a/", "a/b/": "a/b/", "é/x": "é/x/"} {
		b, err := loadB("NAME", "m", "PREFIX", ok)
		if err != nil || b.Prefix != want {
			t.Errorf("prefix %q: %+v, %v; want %q", ok, b, err, want)
		}
	}
}

// TestBucketURL: a URL stands in for the provider, the name, the prefix
// and the root, and one of no provider's shape is refused (#1088).
func TestBucketURL(t *testing.T) {
	for _, tc := range []struct{ url, provider, name, prefix, root string }{
		{"gs://media", BucketGCS, "media", "", ""},
		{"s3://media/tenant-a", BucketS3, "media", "tenant-a/", ""},
		{"az://media/a/b/", BucketAzure, "media", "a/b/", ""},
		{"file:///srv/media", BucketLocal, "/srv/media", "", "/srv/media"},
	} {
		pairs := []string{"URL", tc.url}
		if tc.provider == BucketAzure {
			pairs = append(pairs, "ACCOUNT", "shopstore")
		}
		b, err := loadB(pairs...)
		if err != nil {
			t.Fatalf("%s: %v", tc.url, err)
		}
		if b.Provider != tc.provider || b.Name != tc.name || b.Prefix != tc.prefix || b.Root != tc.root {
			t.Errorf("%s: %+v", tc.url, b)
		}
	}
	for _, bad := range []string{"ftp://m", "s3://", "s3:///p", "file://host/p", "gs://a:b", "gs://a@b/x"} {
		_, err := loadB("URL", bad)
		if err == nil || !strings.HasPrefix(err.Error(), "environment variable B_URL is") {
			t.Errorf("URL %q: %v", bad, err)
		}
	}
}

// TestBucketDefaultsToGCS: a connection that names no provider reads as it
// did before #1088.
func TestBucketDefaultsToGCS(t *testing.T) {
	b, err := loadB("NAME", "shop-media", "ENDPOINT", "http://127.0.0.1:4443/")
	if err != nil {
		t.Fatal(err)
	}
	if b.Provider != BucketGCS || b.Name != "shop-media" || b.Endpoint != "http://127.0.0.1:4443" || b.Prefix != "" || b.PathStyle != nil {
		t.Errorf("loaded %+v", b)
	}
}
