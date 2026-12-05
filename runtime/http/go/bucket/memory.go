package bucket

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"
)

type memoryObject struct {
	meta Object
	data []byte
}

type memoryBucket struct {
	name string
	mu   sync.RWMutex
	objs map[string]memoryObject
}

// NewMemory returns a thread-safe in-memory Bucket implementation suitable for
// tests and local development.
func NewMemory(name string) Bucket {
	return &memoryBucket{
		name: name,
		objs: make(map[string]memoryObject),
	}
}

func (m *memoryBucket) Name() string { return m.name }

func (m *memoryBucket) Put(ctx context.Context, name string, body io.Reader, opts PutOptions) (PutResult, error) {
	if err := ctx.Err(); err != nil {
		return PutResult{}, err
	}
	if err := CheckName(name); err != nil {
		return PutResult{}, err
	}
	var data []byte
	if body != nil {
		var err error
		data, err = io.ReadAll(body)
		if err != nil {
			return PutResult{}, fmt.Errorf("bucket %s: read body for %q: %w", m.name, name, err)
		}
	}
	contentType := opts.ContentType
	if contentType == "" {
		contentType = "application/octet-stream"
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if opts.IfAbsent {
		if existing, ok := m.objs[name]; ok {
			return PutResult{Object: existing.meta, Created: false}, nil
		}
	}
	copied := append([]byte(nil), data...)
	meta := Object{
		Name:        name,
		Size:        int64(len(copied)),
		ContentType: contentType,
		Updated:     time.Now().UTC(),
	}
	m.objs[name] = memoryObject{meta: meta, data: copied}
	return PutResult{Object: meta, Created: true}, nil
}

func (m *memoryBucket) Head(ctx context.Context, name string) (Object, bool, error) {
	if err := ctx.Err(); err != nil {
		return Object{}, false, err
	}
	if err := CheckName(name); err != nil {
		return Object{}, false, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	obj, ok := m.objs[name]
	if !ok {
		return Object{}, false, nil
	}
	return obj.meta, true, nil
}

func (m *memoryBucket) Get(ctx context.Context, name string) (*Reader, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := CheckName(name); err != nil {
		return nil, err
	}
	m.mu.RLock()
	obj, ok := m.objs[name]
	m.mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrNotFound, name)
	}
	return &Reader{
		ReadCloser: io.NopCloser(bytes.NewReader(obj.data)),
		Object:     obj.meta,
	}, nil
}

func (m *memoryBucket) Delete(ctx context.Context, name string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := CheckName(name); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.objs[name]; !ok {
		return fmt.Errorf("%w: %s", ErrNotFound, name)
	}
	delete(m.objs, name)
	return nil
}

func (m *memoryBucket) List(ctx context.Context, opts ListOptions) (Page, error) {
	if err := ctx.Err(); err != nil {
		return Page{}, err
	}
	pageSize := opts.PageSize
	if pageSize <= 0 {
		pageSize = DefaultPageSize
	}
	m.mu.RLock()
	keys := make([]string, 0, len(m.objs))
	for k := range m.objs {
		if strings.HasPrefix(k, opts.Prefix) {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	var items []Object
	var nextToken string
	for _, k := range keys {
		if opts.PageToken != "" && k <= opts.PageToken {
			continue
		}
		if len(items) == pageSize {
			nextToken = items[len(items)-1].Name
			break
		}
		items = append(items, m.objs[k].meta)
	}
	m.mu.RUnlock()
	if items == nil {
		items = []Object{}
	}
	return Page{Objects: items, NextPageToken: nextToken}, nil
}

func (m *memoryBucket) SignedURL(ctx context.Context, name string, opts SignedURLOptions) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err := CheckName(name); err != nil {
		return "", err
	}
	if err := opts.Check(); err != nil {
		return "", err
	}
	segments := strings.Split(name, "/")
	for i, seg := range segments {
		segments[i] = url.PathEscape(seg)
	}
	q := url.Values{}
	q.Set("method", opts.Method)
	q.Set("expires", fmt.Sprintf("%d", int64(opts.Expires.Seconds())))
	if opts.ContentType != "" {
		q.Set("contentType", opts.ContentType)
	}
	return fmt.Sprintf("https://memory.bucket.local/%s/%s?%s",
		url.PathEscape(m.name), strings.Join(segments, "/"), q.Encode()), nil
}
