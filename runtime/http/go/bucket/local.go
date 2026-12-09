package bucket

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"unicode"
)

// localReserved is the directory under a local bucket's root it keeps its
// own files in.
const localReserved = ".superschematic"

// LocalBucket is a bucket on a directory of the host (#1088), which Open
// opens for a connection whose provider is local, for a server, job or
// worker on one host that keeps its objects without an emulator, as the
// Rust runtime's LocalBucket does.
//
// An object is the file at its name under the root, products/a.png at
// <root>/products/a.png, and its content type, when a put gives one, a
// file of the same name under <root>/.superschematic/types/. A put writes
// the bytes to a file under <root>/.superschematic/tmp/ first, then moves
// it into place, so a reader sees an object whole or not at all. A put
// with IfAbsent links the written file at the name, which the file system
// does only when no file has it (D142). A name is the path of a file: it
// has no empty, . or .. segment, no leading or trailing slash and no
// backslash, it does not begin with .superschematic/, and no object's name
// is a directory of another's. A list walks the directory and sorts the
// names.
//
// It signs no URL: no HTTP endpoint serves it.
type LocalBucket struct {
	name string
	root string
}

var _ Bucket = (*LocalBucket)(nil)

// NewLocal is the bucket named name whose objects are under root, an
// absolute path. Opening touches nothing; the first put makes the
// directories it needs.
func NewLocal(name, root string) (*LocalBucket, error) {
	if !filepath.IsAbs(root) {
		return nil, fmt.Errorf("bucket %s: a bucket's directory is %s; want an absolute path", name, root)
	}
	return &LocalBucket{name: name, root: filepath.Clean(root)}, nil
}

// Name is the bucket's name.
func (b *LocalBucket) Name() string { return b.name }

// Root is the directory that holds the objects.
func (b *LocalBucket) Root() string { return b.root }

func (b *LocalBucket) path(name string) (string, error) {
	if err := CheckName(name); err != nil {
		return "", err
	}
	reserved := name == localReserved || strings.HasPrefix(name, localReserved+"/")
	invalid := strings.HasPrefix(name, "/") || strings.HasSuffix(name, "/") || strings.Contains(name, `\`)
	for _, segment := range strings.Split(name, "/") {
		invalid = invalid || segment == "" || segment == "." || segment == ".."
	}
	if invalid || reserved {
		return "", fmt.Errorf("%w: object name %q is no file's path under a bucket's directory: want slash-separated segments with no empty, . or .. segment and no backslash, outside %s/", ErrInvalidObjectName, name, localReserved)
	}
	return filepath.Join(b.root, filepath.FromSlash(name)), nil
}

func (b *LocalBucket) typePath(name string) string {
	return filepath.Join(b.root, localReserved, "types", filepath.FromSlash(name))
}

func (b *LocalBucket) tmpPath() (string, error) {
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return "", err
	}
	return filepath.Join(b.root, localReserved, "tmp", hex.EncodeToString(id[:])), nil
}

// isAbsent reports whether err says the file is not there: not found, or a
// file where a directory of the path should be.
func isAbsent(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR)
}

// object is what the bucket holds of name at path, and false when no file
// is there.
func (b *LocalBucket) object(name, path string) (Object, bool, error) {
	info, err := os.Stat(path)
	switch {
	case isAbsent(err):
		return Object{}, false, nil
	case err != nil:
		return Object{}, false, err
	case !info.Mode().IsRegular():
		return Object{}, false, nil
	}
	contentType, err := b.readType(name)
	if err != nil {
		return Object{}, false, err
	}
	return Object{Name: name, Size: info.Size(), ContentType: contentType, Updated: info.ModTime()}, true, nil
}

func (b *LocalBucket) readType(name string) (string, error) {
	data, err := os.ReadFile(b.typePath(name))
	if isAbsent(err) {
		return "", nil
	}
	return string(data), err
}

// writeTemporary writes body to a new file under the bucket's own
// directory and returns its path and length.
func (b *LocalBucket) writeTemporary(body io.Reader) (string, int64, error) {
	tmp, err := b.tmpPath()
	if err != nil {
		return "", 0, err
	}
	if err := os.MkdirAll(filepath.Dir(tmp), 0o755); err != nil {
		return "", 0, err
	}
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return "", 0, err
	}
	size, err := io.Copy(f, body)
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		_ = os.Remove(tmp)
		return "", 0, err
	}
	return tmp, size, nil
}

// writeType records contentType as name's, or removes the one recorded.
func (b *LocalBucket) writeType(name, contentType string) error {
	path := b.typePath(name)
	if contentType == "" {
		if err := os.Remove(path); err != nil && !isAbsent(err) {
			return err
		}
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp, err := b.tmpPath()
	if err != nil {
		return err
	}
	if err := os.WriteFile(tmp, []byte(contentType), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// prune removes the directories path leaves empty, up to top.
func prune(path, top string) {
	for dir := filepath.Dir(path); dir != top && strings.HasPrefix(dir, top+string(filepath.Separator)); dir = filepath.Dir(dir) {
		if os.Remove(dir) != nil {
			return
		}
	}
}

func (b *LocalBucket) failed(operation string, err error) error {
	return fmt.Errorf("bucket %s: %s: %w", b.name, operation, err)
}

// Put writes the object name from body: to a temporary file, then into
// place, or with opts.IfAbsent linked at the name only when no file has it.
func (b *LocalBucket) Put(_ context.Context, name string, body io.Reader, opts PutOptions) (PutResult, error) {
	path, err := b.path(name)
	if err != nil {
		return PutResult{}, err
	}
	operation := "put " + name
	if strings.IndexFunc(opts.ContentType, unicode.IsControl) >= 0 {
		return PutResult{}, fmt.Errorf("bucket: content type %q holds a control character", opts.ContentType)
	}
	tmp, size, err := b.writeTemporary(body)
	if err != nil {
		return PutResult{}, b.failed(operation, err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		_ = os.Remove(tmp)
		return PutResult{}, b.failed(operation, err)
	}
	if opts.IfAbsent {
		// A link fails when a file has the name: the check and the write
		// are one step (D142).
		err := os.Link(tmp, path)
		_ = os.Remove(tmp)
		if errors.Is(err, fs.ErrExist) {
			held, found, err := b.object(name, path)
			switch {
			case err != nil:
				return PutResult{}, b.failed(operation, err)
			case !found:
				return PutResult{}, b.failed(operation, errors.New("the object was there when put looked and gone when it read it; put it again"))
			}
			return PutResult{Object: held}, nil
		}
		if err != nil {
			return PutResult{}, b.failed(operation, err)
		}
	} else if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return PutResult{}, b.failed(operation, err)
	}
	if err := b.writeType(name, opts.ContentType); err != nil {
		return PutResult{}, b.failed(operation, err)
	}
	object := Object{Name: name, Size: size, ContentType: opts.ContentType}
	if info, err := os.Stat(path); err == nil {
		object.Updated = info.ModTime()
	}
	return PutResult{Object: object, Created: true}, nil
}

// Head returns what the bucket holds of the object name.
func (b *LocalBucket) Head(_ context.Context, name string) (Object, bool, error) {
	path, err := b.path(name)
	if err != nil {
		return Object{}, false, err
	}
	object, found, err := b.object(name, path)
	if err != nil {
		return Object{}, false, b.failed("head "+name, err)
	}
	return object, found, nil
}

// Get opens the object name's file for reading.
func (b *LocalBucket) Get(_ context.Context, name string) (*Reader, error) {
	path, err := b.path(name)
	if err != nil {
		return nil, err
	}
	operation := "get " + name
	f, err := os.Open(path)
	if isAbsent(err) {
		return nil, b.failed(operation, ErrNotFound)
	}
	if err != nil {
		return nil, b.failed(operation, err)
	}
	info, err := f.Stat()
	if err == nil && !info.Mode().IsRegular() {
		err = ErrNotFound
	}
	var contentType string
	if err == nil {
		contentType, err = b.readType(name)
	}
	if err != nil {
		_ = f.Close()
		return nil, b.failed(operation, err)
	}
	return &Reader{ReadCloser: f, Object: Object{Name: name, Size: info.Size(), ContentType: contentType, Updated: info.ModTime()}}, nil
}

// Delete removes the object name's file and its content type, and the
// directories they leave empty.
func (b *LocalBucket) Delete(_ context.Context, name string) error {
	path, err := b.path(name)
	if err != nil {
		return err
	}
	operation := "delete " + name
	info, err := os.Stat(path)
	switch {
	case isAbsent(err):
		return b.failed(operation, ErrNotFound)
	case err != nil:
		return b.failed(operation, err)
	case !info.Mode().IsRegular():
		return b.failed(operation, ErrNotFound)
	}
	if err := os.Remove(path); err != nil {
		if isAbsent(err) {
			return b.failed(operation, ErrNotFound)
		}
		return b.failed(operation, err)
	}
	typePath := b.typePath(name)
	if os.Remove(typePath) == nil {
		prune(typePath, filepath.Join(b.root, localReserved, "types"))
	}
	prune(path, b.root)
	return nil
}

// List walks the directory for the names that begin with opts.Prefix and
// returns a page of them in name order; a page token is the last name of
// the page before.
func (b *LocalBucket) List(_ context.Context, opts ListOptions) (Page, error) {
	size := opts.PageSize
	if size <= 0 {
		size = DefaultPageSize
	}
	var names []string
	if err := walkLocal(b.root, "", opts.Prefix, &names); err != nil {
		return Page{}, b.failed("list", err)
	}
	slices.Sort(names)
	start := 0
	if opts.PageToken != "" {
		start, _ = slices.BinarySearch(names, opts.PageToken)
		if start < len(names) && names[start] == opts.PageToken {
			start++
		}
	}
	end := min(start+size, len(names))
	page := Page{Objects: make([]Object, 0, end-start)}
	for _, name := range names[start:end] {
		// A file removed since the walk is left out.
		object, found, err := b.object(name, filepath.Join(b.root, filepath.FromSlash(name)))
		if err != nil {
			return Page{}, b.failed("list", err)
		}
		if found {
			page.Objects = append(page.Objects, object)
		}
	}
	if end < len(names) {
		page.NextPageToken = names[end-1]
	}
	return page, nil
}

// walkLocal appends to names the names of the files under dir, whose names
// begin with base, that begin with prefix.
func walkLocal(dir, base, prefix string, names *[]string) error {
	entries, err := os.ReadDir(dir)
	if isAbsent(err) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if base == "" && entry.Name() == localReserved {
			continue
		}
		name := base + entry.Name()
		switch {
		case entry.IsDir():
			below := name + "/"
			// Only a directory whose names could begin with the prefix.
			if strings.HasPrefix(below, prefix) || strings.HasPrefix(prefix, below) {
				if err := walkLocal(filepath.Join(dir, entry.Name()), below, prefix, names); err != nil {
					return err
				}
			}
		case entry.Type().IsRegular() && strings.HasPrefix(name, prefix):
			*names = append(*names, name)
		}
	}
	return nil
}

// SignedURL fails: a bucket on a local directory signs no URL, since no
// HTTP endpoint serves it.
func (b *LocalBucket) SignedURL(_ context.Context, name string, opts SignedURLOptions) (string, error) {
	if _, err := b.path(name); err != nil {
		return "", err
	}
	if err := opts.Check(); err != nil {
		return "", err
	}
	return "", b.failed(fmt.Sprintf("sign a %s URL for %s", opts.Method, name), errors.New("a bucket on a local directory signs no URL, since no HTTP endpoint serves it; read and write its objects through the API"))
}
