package deploylock

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
)

// File opens a local lock. The short-lived OS lock serializes file access
// across processes, including the generation check and unlink. The JSON
// survives process exit and is still the deploy lock.
func File(path string) Target {
	return Target{Object: &localFile{path: path}, Location: path}
}

type localFile struct {
	path     string
	snapshot []byte
}

func (f *localFile) Create(ctx context.Context, data []byte) (bool, error) {
	dir := filepath.Dir(f.path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return false, err
	}
	guard, err := lockDir(dir)
	if err != nil {
		return false, err
	}
	defer func() { _ = guard.Close() }()
	if err := ctx.Err(); err != nil {
		return false, err
	}
	file, err := os.OpenFile(f.path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if errors.Is(err, fs.ErrExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	_, err = file.Write(data)
	if err = errors.Join(err, file.Close()); err != nil {
		return false, errors.Join(err, os.Remove(f.path))
	}
	return true, nil
}

func (f *localFile) Read(ctx context.Context) ([]byte, error) {
	guard, err := lockDir(filepath.Dir(f.path))
	if err != nil {
		return nil, err
	}
	defer func() { _ = guard.Close() }()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	f.snapshot, err = os.ReadFile(f.path)
	return f.snapshot, err
}

func (f *localFile) DeleteIfUnchanged(ctx context.Context) (bool, error) {
	guard, err := lockDir(filepath.Dir(f.path))
	if err != nil {
		return false, err
	}
	defer func() { _ = guard.Close() }()
	if err := ctx.Err(); err != nil {
		return false, err
	}
	data, err := os.ReadFile(f.path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	// Each hold has a unique ID, included in the snapshot.
	if err != nil || f.snapshot == nil || !bytes.Equal(f.snapshot, data) {
		return false, err
	}
	err = os.Remove(f.path)
	return err == nil, err
}
