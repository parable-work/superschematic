package bucket

// The Bucket contract (D54, D142) on the providers beside GCS (#1088), each
// opened by Open from the variables its bucket field reads: a local
// directory, always, bare and under a prefix; and, when the environment
// names them, an S3-compatible store and an Azure Blob Storage emulator,
// such as these containers, as the Rust runtime's tests/bucket_providers.rs
// runs them:
//
//	docker run --rm -d -p 7070:7070 -e ROOT_ACCESS_KEY=testkey \
//	  -e ROOT_SECRET_KEY=testsecret versity/versitygw posix /tmp
//	docker run --rm -d -p 10000:10000 mcr.microsoft.com/azure-storage/azurite \
//	  azurite-blob --blobHost 0.0.0.0
//	SUPERSCHEMATIC_TEST_S3_ENDPOINT=http://127.0.0.1:7070 \
//	AWS_ACCESS_KEY_ID=testkey AWS_SECRET_ACCESS_KEY=testsecret \
//	SUPERSCHEMATIC_TEST_AZURE_ENDPOINT=http://127.0.0.1:10000/devstoreaccount1 \
//	AZURE_STORAGE_ACCOUNT_KEY=<Azurite's well-known key> \
//	go test ./bucket -run Providers
//
// The S3 run makes its bucket, SUPERSCHEMATIC_TEST_S3_BUCKET or
// test-bucket, when it is missing, and puts its objects under a prefix of
// its own; the Azure run makes a container of its own.

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/parable-work/superschematic/runtime/http/go/stackconfig"
)

// openVars opens the bucket the variables of field B name.
func openVars(t *testing.T, pairs ...string) Bucket {
	t.Helper()
	env := map[string]string{}
	for i := 0; i+1 < len(pairs); i += 2 {
		env["B_"+pairs[i]] = pairs[i+1]
	}
	for name, value := range env {
		t.Setenv(name, value)
	}
	for _, member := range []string{"PROVIDER", "NAME", "ENDPOINT", "PREFIX", "REGION", "PATH_STYLE", "ACCOUNT", "ROOT", "URL"} {
		if _, ok := env["B_"+member]; !ok {
			t.Setenv("B_"+member, "")
		}
	}
	conn, err := stackconfig.LoadBucket("B")
	if err != nil {
		t.Fatalf("the connection loads: %v", err)
	}
	b, err := Open(context.Background(), conn, nil)
	if err != nil {
		t.Fatalf("the bucket opens: %v", err)
	}
	return b
}

func names(page Page) []string {
	out := make([]string, len(page.Objects))
	for i, o := range page.Objects {
		out[i] = o.Name
	}
	return out
}

func read(t *testing.T, b Bucket, name string) string {
	t.Helper()
	r, err := b.Get(context.Background(), name)
	if err != nil {
		t.Fatalf("get %s: %v", name, err)
	}
	defer func() { _ = r.Close() }()
	data, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// contract is what every provider does alike: put, head, get, a put only
// when absent and a race of them, list in name order a page at a time,
// delete, a content bucket over it, and names no provider stores refused.
func contract(t *testing.T, b Bucket) {
	t.Helper()
	ctx := context.Background()

	put, err := b.Put(ctx, "products/a.png", strings.NewReader("png bytes"), PutOptions{ContentType: "image/png"})
	if err != nil {
		t.Fatal(err)
	}
	if !put.Created || put.Name != "products/a.png" || put.Size != 9 || put.ContentType != "image/png" {
		t.Errorf("Put = %+v", put)
	}
	head, found, err := b.Head(ctx, "products/a.png")
	if err != nil || !found || head.Name != "products/a.png" || head.Size != 9 || head.ContentType != "image/png" || head.Updated.IsZero() {
		t.Errorf("Head = %+v, %v, %v", head, found, err)
	}
	if _, found, err := b.Head(ctx, "products/none.png"); found || err != nil {
		t.Errorf("Head of none = %v, %v", found, err)
	}
	r, err := b.Get(ctx, "products/a.png")
	if err != nil {
		t.Fatal(err)
	}
	data, _ := io.ReadAll(r)
	_ = r.Close()
	if string(data) != "png bytes" || r.Object.ContentType != "image/png" {
		t.Errorf("Get = %q, %+v", data, r.Object)
	}
	streamed, err := b.Put(ctx, "products/b.txt", io.MultiReader(strings.NewReader("streamed "), strings.NewReader("bytes")), PutOptions{ContentType: "text/plain"})
	if err != nil || streamed.Size != 14 {
		t.Fatalf("Put streamed = %+v, %v", streamed, err)
	}
	if got := read(t, b, "products/b.txt"); got != "streamed bytes" {
		t.Errorf("Get streamed = %q", got)
	}

	// A put only when absent leaves the object there (D142).
	again, err := b.Put(ctx, "products/a.png", strings.NewReader("other"), PutOptions{ContentType: "image/png", IfAbsent: true})
	if err != nil || again.Created || again.Size != 9 {
		t.Errorf("Put IfAbsent = %+v, %v", again, err)
	}
	if got := read(t, b, "products/a.png"); got != "png bytes" {
		t.Errorf("after Put IfAbsent: %q", got)
	}
	// Of puts of one name at once, one writes it.
	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		created int
	)
	for i := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, err := b.Put(ctx, "race/x", strings.NewReader(fmt.Sprintf("racer %d", i)), PutOptions{IfAbsent: true})
			if err != nil {
				t.Errorf("racer %d: %v", i, err)
				return
			}
			if res.Created {
				mu.Lock()
				created++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if created != 1 {
		t.Errorf("%d racers created the object; want 1", created)
	}
	if got := read(t, b, "race/x"); !strings.HasPrefix(got, "racer ") {
		t.Errorf("race/x = %q", got)
	}

	// A list reads names in order, a page at a time.
	if _, err := b.Put(ctx, "products/ab.png", strings.NewReader("ab"), PutOptions{}); err != nil {
		t.Fatal(err)
	}
	first, err := b.List(ctx, ListOptions{Prefix: "products/", PageSize: 2})
	if err != nil || !slices.Equal(names(first), []string{"products/a.png", "products/ab.png"}) || first.NextPageToken == "" {
		t.Fatalf("first page = %v, %q, %v", names(first), first.NextPageToken, err)
	}
	second, err := b.List(ctx, ListOptions{Prefix: "products/", PageSize: 2, PageToken: first.NextPageToken})
	if err != nil || !slices.Equal(names(second), []string{"products/b.txt"}) || second.NextPageToken != "" || second.Objects[0].Size != 14 {
		t.Errorf("second page = %+v, %v", second, err)
	}
	partial, err := b.List(ctx, ListOptions{Prefix: "products/a"})
	if err != nil || !slices.Equal(names(partial), []string{"products/a.png", "products/ab.png"}) {
		t.Errorf("partial = %v, %v", names(partial), err)
	}
	all, err := b.List(ctx, ListOptions{})
	if err != nil || !slices.Equal(names(all), []string{"products/a.png", "products/ab.png", "products/b.txt", "race/x"}) {
		t.Errorf("all = %v, %v", names(all), err)
	}
	if none, err := b.List(ctx, ListOptions{Prefix: "none/"}); err != nil || len(none.Objects) != 0 {
		t.Errorf("none = %v, %v", names(none), err)
	}

	// A delete removes the object, and a second finds none.
	if err := b.Delete(ctx, "products/b.txt"); err != nil {
		t.Fatal(err)
	}
	if err := b.Delete(ctx, "products/b.txt"); !errors.Is(err, ErrNotFound) {
		t.Errorf("second Delete = %v", err)
	}
	if _, err := b.Get(ctx, "products/b.txt"); !errors.Is(err, ErrNotFound) {
		t.Errorf("Get after Delete = %v", err)
	}

	// A content bucket over it names each object by its bytes.
	content := NewContent(b, 0)
	one, err := content.Put(ctx, strings.NewReader("same bytes"), ContentPutOptions{ContentType: "text/plain"})
	if err != nil || !one.Created {
		t.Fatalf("content Put = %+v, %v", one, err)
	}
	two, err := content.Put(ctx, strings.NewReader("same bytes"), ContentPutOptions{})
	if err != nil || two.Created || two.Hash != one.Hash {
		t.Errorf("content Put again = %+v, %v", two, err)
	}
	missing := strings.Repeat("0", 64)
	if got, err := content.Missing(ctx, []string{one.Hash, missing}); err != nil || !slices.Equal(got, []string{missing}) {
		t.Errorf("Missing = %v, %v", got, err)
	}
	contentName, _ := ContentName(one.Hash)
	if err := b.Delete(ctx, contentName); err != nil {
		t.Error(err)
	}

	for _, bad := range []string{"a//b", "../a", "a/"} {
		if _, err := b.Put(ctx, bad, strings.NewReader("x"), PutOptions{}); !errors.Is(err, ErrInvalidObjectName) {
			t.Errorf("Put %q = %v; want ErrInvalidObjectName", bad, err)
		}
	}
	for _, name := range []string{"products/a.png", "products/ab.png", "race/x"} {
		if err := b.Delete(ctx, name); err != nil {
			t.Error(err)
		}
	}
}

func tempRoot(t *testing.T) string {
	t.Helper()
	// t.TempDir's name holds the test's, which may hold characters a
	// file URL escapes.
	var id [8]byte
	_, _ = rand.Read(id[:])
	root := filepath.Join(os.TempDir(), "bucket-providers-"+hex.EncodeToString(id[:]))
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	return root
}

func TestProvidersLocal(t *testing.T) {
	root := tempRoot(t)
	b := openVars(t, "PROVIDER", "local", "ROOT", root)
	contract(t, b)

	// The objects are files under the root, and a delete leaves no
	// directory behind.
	ctx := context.Background()
	if _, err := b.Put(ctx, "a/b/c.txt", strings.NewReader("c"), PutOptions{}); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(filepath.Join(root, "a", "b", "c.txt")); err != nil || string(data) != "c" {
		t.Errorf("the file = %q, %v", data, err)
	}
	if err := b.Delete(ctx, "a/b/c.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "a")); !os.IsNotExist(err) {
		t.Errorf("a/ is left: %v", err)
	}
	for _, bad := range []string{".superschematic/x", "./a"} {
		if _, _, err := b.Head(ctx, bad); !errors.Is(err, ErrInvalidObjectName) {
			t.Errorf("Head %q = %v", bad, err)
		}
	}

	// It signs no URL.
	if _, err := b.SignedURL(ctx, "a.png", SignedURLOptions{Method: MethodGet, Expires: time.Minute}); err == nil || !strings.Contains(err.Error(), "signs no URL") {
		t.Errorf("SignedURL = %v", err)
	}
}

func TestProvidersLocalUnderAPrefix(t *testing.T) {
	root := tempRoot(t)
	ctx := context.Background()
	raw := openVars(t, "PROVIDER", "local", "ROOT", root)
	if _, err := raw.Put(ctx, "outside.txt", strings.NewReader("o"), PutOptions{}); err != nil {
		t.Fatal(err)
	}
	scoped := openVars(t, "PROVIDER", "local", "ROOT", root, "PREFIX", "tenant-a")
	contract(t, scoped)
	if _, err := scoped.Put(ctx, "x.txt", strings.NewReader("x"), PutOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "tenant-a", "x.txt")); err != nil {
		t.Error(err)
	}
	if page, err := scoped.List(ctx, ListOptions{}); err != nil || !slices.Equal(names(page), []string{"x.txt"}) {
		t.Errorf("scoped list = %v, %v", names(page), err)
	}
	// The URL shorthand opens the same directory.
	same := openVars(t, "URL", "file://"+filepath.ToSlash(root))
	if page, err := same.List(ctx, ListOptions{}); err != nil || !slices.Equal(names(page), []string{"outside.txt", "tenant-a/x.txt"}) {
		t.Errorf("list through the URL = %v, %v", names(page), err)
	}
}

func TestOpenRefusesGCSWithoutAnOpener(t *testing.T) {
	_, err := Open(context.Background(), stackconfig.Bucket{Name: "media"}, nil)
	if err == nil || !strings.Contains(err.Error(), "opens no bucket on GCS") {
		t.Errorf("Open = %v", err)
	}
	opened := false
	gcs := func(context.Context, stackconfig.Bucket) (Bucket, error) {
		opened = true
		return NewMemory("media"), nil
	}
	b, err := Open(context.Background(), stackconfig.Bucket{Name: "media", Provider: stackconfig.BucketGCS, Prefix: "a/"}, gcs)
	if err != nil || !opened {
		t.Fatalf("Open = %v, %v", b, err)
	}
	if _, err := b.Put(context.Background(), "x", strings.NewReader("x"), PutOptions{}); err != nil {
		t.Fatal(err)
	}
}

func TestNewPrefixRefusesAPrefixThatIsNoSegments(t *testing.T) {
	for _, bad := range []string{"", "a", "/", "/a/", "a//", "a/../", "./"} {
		if _, err := NewPrefix(NewMemory("m"), bad); !errors.Is(err, ErrInvalidObjectName) {
			t.Errorf("NewPrefix %q = %v", bad, err)
		}
	}
}

// TestS3SignsAPutURLsContentType: a presigned PUT URL covers the
// Content-Type the upload must send, and a session token rides in it.
func TestS3SignsAPutURLsContentType(t *testing.T) {
	path := false
	env := map[string]string{"AWS_ACCESS_KEY_ID": "AKIDEXAMPLE", "AWS_SECRET_ACCESS_KEY": "secret", "AWS_SESSION_TOKEN": "tok"}
	b, err := openS3(stackconfig.Bucket{Name: "media", Provider: stackconfig.BucketS3, Region: "eu-west-1", PathStyle: &path}, func(name string) string { return env[name] }, http.DefaultClient)
	if err != nil {
		t.Fatal(err)
	}
	b.now = func() time.Time { return time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC) }
	got, err := b.SignedURL(context.Background(), "products/a b.png", SignedURLOptions{Method: MethodPut, Expires: 10 * time.Minute, ContentType: "image/png"})
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(got)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	if u.Host != "media.s3.eu-west-1.amazonaws.com" || u.EscapedPath() != "/products/a%20b.png" || q.Get("X-Amz-Expires") != "600" ||
		q.Get("X-Amz-SignedHeaders") != "content-type;host" || q.Get("X-Amz-Security-Token") != "tok" ||
		q.Get("X-Amz-Credential") != "AKIDEXAMPLE/20260102/eu-west-1/s3/aws4_request" || len(q.Get("X-Amz-Signature")) != 64 {
		t.Errorf("signed URL = %s", got)
	}
	if strings.Contains(got, "secret") {
		t.Errorf("the URL holds the secret: %s", got)
	}
	for _, bad := range []string{"/a", "a/", "a//b", "a/../b"} {
		if _, _, err := b.Head(context.Background(), bad); !errors.Is(err, ErrInvalidObjectName) {
			t.Errorf("Head %q = %v", bad, err)
		}
	}
}

// TestSigV4 signs the example of AWS's Signature Version 4 documentation
// for S3: a GET of an object's first ten bytes.
func TestSigV4(t *testing.T) {
	req, _ := http.NewRequest(http.MethodGet, "https://examplebucket.s3.amazonaws.com/test.txt", nil)
	req.Header.Set("Range", "bytes=0-9")
	creds := awsCredentials{AccessKeyID: "AKIAIOSFODNN7EXAMPLE", SecretAccessKey: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY"}
	signV4(req, creds, "us-east-1", emptySHA256, time.Date(2013, 5, 24, 0, 0, 0, 0, time.UTC))
	// The documentation signs Range as well; this signer leaves it out,
	// so the signature differs, and the scope and signed headers are what
	// is checked.
	auth := req.Header.Get("Authorization")
	if !strings.HasPrefix(auth, "AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20130524/us-east-1/s3/aws4_request, SignedHeaders=host;x-amz-content-sha256;x-amz-date, Signature=") {
		t.Errorf("Authorization = %s", auth)
	}
	// The documentation's presigned GET of test.txt, valid for 86400 s.
	u, _ := url.Parse("https://examplebucket.s3.amazonaws.com/test.txt")
	got := presignV4(http.MethodGet, u, creds, "us-east-1", "", 86400*time.Second, time.Date(2013, 5, 24, 0, 0, 0, 0, time.UTC))
	if want := "aeeed9bbccd4d02ee5c0109b86d86835f995330da4c265957d157751f604d404"; !strings.HasSuffix(got, "X-Amz-Signature="+want) {
		t.Errorf("presigned = %s\nwant the signature %s", got, want)
	}
}

// TestProvidersS3 runs the contract against the S3-compatible store
// SUPERSCHEMATIC_TEST_S3_ENDPOINT names, with the keys in
// AWS_ACCESS_KEY_ID and AWS_SECRET_ACCESS_KEY.
func TestProvidersS3(t *testing.T) {
	endpoint := os.Getenv("SUPERSCHEMATIC_TEST_S3_ENDPOINT")
	if endpoint == "" {
		t.Skip("SUPERSCHEMATIC_TEST_S3_ENDPOINT is unset: skipping the S3 run")
	}
	name := os.Getenv("SUPERSCHEMATIC_TEST_S3_BUCKET")
	if name == "" {
		name = "test-bucket"
	}
	ctx := context.Background()
	probe, err := openS3(stackconfig.Bucket{Name: name, Endpoint: endpoint, Region: "us-east-1"}, os.Getenv, http.DefaultClient)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := probe.List(ctx, ListOptions{PageSize: 1}); err != nil {
		resp, err := probe.do(ctx, http.MethodPut, "", nil, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode/100 != 2 {
			t.Fatalf("make bucket %s: %s", name, resp.Status)
		}
	}
	var id [6]byte
	_, _ = rand.Read(id[:])
	b := openVars(t, "PROVIDER", "s3", "NAME", name, "ENDPOINT", endpoint, "REGION", "us-east-1", "PATH_STYLE", "true", "PREFIX", "run-"+hex.EncodeToString(id[:]))
	contract(t, b)

	// A signed URL lets whoever holds it get the object, and put one with
	// the content type it names, and no other.
	if _, err := b.Put(ctx, "signed/a.txt", strings.NewReader("signed"), PutOptions{ContentType: "text/plain"}); err != nil {
		t.Fatal(err)
	}
	get, err := b.SignedURL(ctx, "signed/a.txt", SignedURLOptions{Method: MethodGet, Expires: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	if status, body := send(t, http.MethodGet, get, nil, ""); status != http.StatusOK || body != "signed" {
		t.Errorf("GET through the URL = %d %q", status, body)
	}
	put, err := b.SignedURL(ctx, "signed/b.png", SignedURLOptions{Method: MethodPut, Expires: time.Minute, ContentType: "image/png"})
	if err != nil {
		t.Fatal(err)
	}
	if status, _ := send(t, http.MethodPut, put, http.Header{"Content-Type": {"text/html"}}, "<p>"); status/100 == 2 {
		t.Errorf("a PUT with another content type = %d", status)
	}
	if status, body := send(t, http.MethodPut, put, http.Header{"Content-Type": {"image/png"}}, "png"); status/100 != 2 {
		t.Errorf("a PUT with the content type = %d %s", status, body)
	}
	if head, _, err := b.Head(ctx, "signed/b.png"); err != nil || head.ContentType != "image/png" {
		t.Errorf("Head = %+v, %v", head, err)
	}
	for _, name := range []string{"signed/a.txt", "signed/b.png"} {
		if err := b.Delete(ctx, name); err != nil {
			t.Error(err)
		}
	}
}

// azuriteAccount is Azurite's well-known account.
const azuriteAccount = "devstoreaccount1"

// TestProvidersAzure runs the contract against the Azure Blob Storage
// endpoint SUPERSCHEMATIC_TEST_AZURE_ENDPOINT names, such as an Azurite
// container's account URL, with the account key in
// AZURE_STORAGE_ACCOUNT_KEY.
func TestProvidersAzure(t *testing.T) {
	endpoint := os.Getenv("SUPERSCHEMATIC_TEST_AZURE_ENDPOINT")
	if endpoint == "" {
		t.Skip("SUPERSCHEMATIC_TEST_AZURE_ENDPOINT is unset: skipping the Azure run")
	}
	ctx := context.Background()
	var id [8]byte
	_, _ = rand.Read(id[:])
	container := "run" + hex.EncodeToString(id[:])
	admin, err := openAzure(stackconfig.Bucket{Name: container, Account: azuriteAccount, Endpoint: endpoint}, os.Getenv, http.DefaultClient)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := admin.do(ctx, http.MethodPut, admin.url(container, "", url.Values{"restype": {"container"}}), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		t.Fatalf("make container %s: %s", container, resp.Status)
	}
	b := openVars(t, "PROVIDER", "azure", "NAME", container, "ACCOUNT", azuriteAccount, "ENDPOINT", endpoint, "PREFIX", "media")
	contract(t, b)

	// A signed GET URL reads the object; a PUT URL that names a content
	// type is refused, since a SAS signs no header, and one that names
	// none writes the object.
	if _, err := b.Put(ctx, "signed/a.txt", strings.NewReader("signed"), PutOptions{ContentType: "text/plain"}); err != nil {
		t.Fatal(err)
	}
	get, err := b.SignedURL(ctx, "signed/a.txt", SignedURLOptions{Method: MethodGet, Expires: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	if status, body := send(t, http.MethodGet, get, nil, ""); status != http.StatusOK || body != "signed" {
		t.Errorf("GET through the URL = %d %q", status, body)
	}
	if _, err := b.SignedURL(ctx, "signed/b.png", SignedURLOptions{Method: MethodPut, Expires: time.Minute, ContentType: "image/png"}); err == nil || !strings.Contains(err.Error(), "binds no Content-Type") {
		t.Errorf("a PUT URL with a content type = %v", err)
	}
	put, err := b.SignedURL(ctx, "signed/b.png", SignedURLOptions{Method: MethodPut, Expires: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	if status, body := send(t, http.MethodPut, put, http.Header{"X-Ms-Blob-Type": {"BlockBlob"}, "Content-Type": {"image/png"}}, "png"); status/100 != 2 {
		t.Errorf("a PUT through the URL = %d %s", status, body)
	}
	if head, _, err := b.Head(ctx, "signed/b.png"); err != nil || head.Size != 3 {
		t.Errorf("Head = %+v, %v", head, err)
	}
	for _, name := range []string{"signed/a.txt", "signed/b.png"} {
		if err := b.Delete(ctx, name); err != nil {
			t.Error(err)
		}
	}
}

// send sends a request to a signed URL and returns its status and body.
func send(t *testing.T, method, target string, header http.Header, body string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(method, target, bytes.NewReader([]byte(body)))
	if err != nil {
		t.Fatal(err)
	}
	for name, values := range header {
		req.Header[name] = values
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(data)
}
