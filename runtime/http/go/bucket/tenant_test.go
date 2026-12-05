package bucket_test

import (
	"bytes"
	"context"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/parable-work/superschematic/runtime/http/go/bucket"
	"github.com/parable-work/superschematic/runtime/http/go/tenancy"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMemoryBucket_CRUDAndPagination(t *testing.T) {
	ctx := context.Background()
	mem := bucket.NewMemory("media")
	assert.Equal(t, "media", mem.Name())

	res, err := mem.Put(ctx, "a/1.txt", strings.NewReader("one"), bucket.PutOptions{ContentType: "text/plain", IfAbsent: true})
	require.NoError(t, err)
	assert.True(t, res.Created)
	assert.Equal(t, int64(3), res.Size)
	assert.Equal(t, "text/plain", res.ContentType)

	// IfAbsent returns Created=false and preserves existing bytes.
	res2, err := mem.Put(ctx, "a/1.txt", strings.NewReader("changed"), bucket.PutOptions{IfAbsent: true})
	require.NoError(t, err)
	assert.False(t, res2.Created)
	assert.Equal(t, int64(3), res2.Size)

	_, err = mem.Put(ctx, "a/2.txt", strings.NewReader("two"), bucket.PutOptions{})
	require.NoError(t, err)
	_, err = mem.Put(ctx, "b/1.txt", strings.NewReader("three"), bucket.PutOptions{})
	require.NoError(t, err)

	page1, err := mem.List(ctx, bucket.ListOptions{Prefix: "a/", PageSize: 1})
	require.NoError(t, err)
	require.Len(t, page1.Objects, 1)
	assert.Equal(t, "a/1.txt", page1.Objects[0].Name)
	assert.NotEmpty(t, page1.NextPageToken)

	page2, err := mem.List(ctx, bucket.ListOptions{Prefix: "a/", PageSize: 1, PageToken: page1.NextPageToken})
	require.NoError(t, err)
	require.Len(t, page2.Objects, 1)
	assert.Equal(t, "a/2.txt", page2.Objects[0].Name)
	assert.Empty(t, page2.NextPageToken)

	url, err := mem.SignedURL(ctx, "a/1.txt", bucket.SignedURLOptions{Method: bucket.MethodGet, Expires: time.Minute})
	require.NoError(t, err)
	assert.Contains(t, url, "/media/a/1.txt")
}

func TestForTenant_Isolation(t *testing.T) {
	ctx := context.Background()
	raw := bucket.NewMemory("files")

	tenantA := tenancy.NewForTest("tenant-alpha", "alpha.example.com")
	tenantB := tenancy.NewForTest("tenant-beta", "beta.example.com")

	bucketA, err := bucket.ForTenant(raw, tenantA)
	require.NoError(t, err)
	bucketB, err := bucket.ForTenant(raw, tenantB)
	require.NoError(t, err)

	// Tenant A puts an object.
	putA, err := bucketA.Put(ctx, "docs/secret.txt", strings.NewReader("alpha-secret"), bucket.PutOptions{ContentType: "text/plain"})
	require.NoError(t, err)
	assert.Equal(t, "docs/secret.txt", putA.Name, "returned object name must strip tenant prefix")

	// Verify underlying raw bucket stores it under tenants/<tenantId>/.
	rawObj, found, err := raw.Head(ctx, "tenants/tenant-alpha/docs/secret.txt")
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, int64(len("alpha-secret")), rawObj.Size)

	// Tenant B cannot Head, Get, Delete, or List Tenant A's object.
	_, foundB, err := bucketB.Head(ctx, "docs/secret.txt")
	require.NoError(t, err)
	assert.False(t, foundB)

	_, err = bucketB.Get(ctx, "docs/secret.txt")
	require.ErrorIs(t, err, bucket.ErrNotFound)

	err = bucketB.Delete(ctx, "docs/secret.txt")
	require.ErrorIs(t, err, bucket.ErrNotFound)

	listB, err := bucketB.List(ctx, bucket.ListOptions{})
	require.NoError(t, err)
	assert.Empty(t, listB.Objects)

	// Tenant B putting the same path does not overwrite Tenant A's object.
	putB, err := bucketB.Put(ctx, "docs/secret.txt", strings.NewReader("beta-secret"), bucket.PutOptions{ContentType: "text/plain"})
	require.NoError(t, err)
	assert.Equal(t, "docs/secret.txt", putB.Name)

	rA, err := bucketA.Get(ctx, "docs/secret.txt")
	require.NoError(t, err)
	assert.Equal(t, "docs/secret.txt", rA.Object.Name)
	bodyA, err := io.ReadAll(rA)
	require.NoError(t, err)
	_ = rA.Close()
	assert.Equal(t, "alpha-secret", string(bodyA))

	rB, err := bucketB.Get(ctx, "docs/secret.txt")
	require.NoError(t, err)
	bodyB, err := io.ReadAll(rB)
	require.NoError(t, err)
	_ = rB.Close()
	assert.Equal(t, "beta-secret", string(bodyB))

	// List returns stripped object names strictly for that tenant.
	listA, err := bucketA.List(ctx, bucket.ListOptions{Prefix: "docs/"})
	require.NoError(t, err)
	require.Len(t, listA.Objects, 1)
	assert.Equal(t, "docs/secret.txt", listA.Objects[0].Name)

	// SignedURL points inside the tenant prefix.
	signedA, err := bucketA.SignedURL(ctx, "docs/secret.txt", bucket.SignedURLOptions{Method: bucket.MethodGet, Expires: time.Minute})
	require.NoError(t, err)
	assert.Contains(t, signedA, "tenants/tenant-alpha/docs/secret.txt")

	// Tenant B deleting its own object leaves Tenant A's object intact.
	require.NoError(t, bucketB.Delete(ctx, "docs/secret.txt"))
	_, foundA, err := bucketA.Head(ctx, "docs/secret.txt")
	require.NoError(t, err)
	assert.True(t, foundA)
}

func TestForTenant_RejectsPathTraversalAndBadNames(t *testing.T) {
	ctx := context.Background()
	raw := bucket.NewMemory("files")
	tb, err := bucket.ForTenant(raw, tenancy.NewForTest("tenant-alpha", ""))
	require.NoError(t, err)

	badNames := []string{
		"",
		"/leading.txt",
		"trailing/",
		"../tenant-beta/secret.txt",
		"docs/../../tenant-beta/secret.txt",
		"./dot.txt",
		"docs/./dot.txt",
		"docs//double.txt",
		`docs\backslash.txt`,
		"docs/null\x00byte.txt",
		"docs/ctrl\x1fbyte.txt",
		"docs/del\x7fbyte.txt",
	}
	for _, name := range badNames {
		_, err := tb.Put(ctx, name, strings.NewReader("x"), bucket.PutOptions{})
		require.ErrorIs(t, err, bucket.ErrInvalidObjectName, "Put(%q)", name)

		_, _, err = tb.Head(ctx, name)
		require.ErrorIs(t, err, bucket.ErrInvalidObjectName, "Head(%q)", name)

		_, err = tb.Get(ctx, name)
		require.ErrorIs(t, err, bucket.ErrInvalidObjectName, "Get(%q)", name)

		err = tb.Delete(ctx, name)
		require.ErrorIs(t, err, bucket.ErrInvalidObjectName, "Delete(%q)", name)

		_, err = tb.SignedURL(ctx, name, bucket.SignedURLOptions{Method: bucket.MethodGet, Expires: time.Minute})
		require.ErrorIs(t, err, bucket.ErrInvalidObjectName, "SignedURL(%q)", name)
	}

	// ListOptions.Prefix allows empty and directory prefixes like "docs/",
	// but rejects traversal, leading slash, double slashes, backslash, control bytes.
	_, err = tb.List(ctx, bucket.ListOptions{Prefix: ""})
	require.NoError(t, err)
	_, err = tb.List(ctx, bucket.ListOptions{Prefix: "docs/"})
	require.NoError(t, err)

	for _, badPrefix := range []string{"/", "/docs", "../tenant-beta/", "docs/../x", "docs//", `docs\a`, "docs\x00"} {
		_, err := tb.List(ctx, bucket.ListOptions{Prefix: badPrefix})
		require.ErrorIs(t, err, bucket.ErrInvalidObjectName, "List prefix %q", badPrefix)
	}

	// Zero or missing tenant context fails closed.
	_, err = bucket.ForTenant(raw, tenancy.Context{})
	require.ErrorIs(t, err, bucket.ErrInvalidTenant)
	_, err = bucket.ForContext(ctx, raw)
	require.ErrorIs(t, err, bucket.ErrInvalidTenant)
}

func TestForTenantContent_Isolation(t *testing.T) {
	ctx := context.Background()
	raw := bucket.NewMemory("blobs")
	content := bucket.NewContent(raw, 1024)

	cbA, err := bucket.ForTenantContent(content, tenancy.NewForTest("tenant-alpha", ""))
	require.NoError(t, err)
	cbB, err := bucket.ForTenantContent(content, tenancy.NewForTest("tenant-beta", ""))
	require.NoError(t, err)

	payload := []byte("shared identical content")
	objA, err := cbA.Put(ctx, bytes.NewReader(payload), bucket.ContentPutOptions{ContentType: "text/plain"})
	require.NoError(t, err)
	assert.True(t, objA.Created)

	// Verify stored at tenants/tenant-alpha/sha256/<hash>.
	_, foundRawA, err := raw.Head(ctx, "tenants/tenant-alpha/sha256/"+objA.Hash)
	require.NoError(t, err)
	assert.True(t, foundRawA)

	// Tenant B must NOT see Tenant A's content blob.
	hasB, err := cbB.Has(ctx, objA.Hash)
	require.NoError(t, err)
	assert.False(t, hasB)

	_, err = cbB.Get(ctx, objA.Hash)
	require.ErrorIs(t, err, bucket.ErrNotFound)

	// Tenant B uploading the same bytes creates its own isolated copy.
	objB, err := cbB.Put(ctx, bytes.NewReader(payload), bucket.ContentPutOptions{ContentType: "text/plain"})
	require.NoError(t, err)
	assert.True(t, objB.Created)
	assert.Equal(t, objA.Hash, objB.Hash)

	_, foundRawB, err := raw.Head(ctx, "tenants/tenant-beta/sha256/"+objB.Hash)
	require.NoError(t, err)
	assert.True(t, foundRawB)

	// Second Put by Tenant A deduplicates within Tenant A only.
	objA2, err := cbA.Put(ctx, bytes.NewReader(payload), bucket.ContentPutOptions{ContentType: "text/plain"})
	require.NoError(t, err)
	assert.False(t, objA2.Created)
}
