// Package fsutil holds the file-system steps the compiler, its stack
// tooling and the extensions share, so that each is written once.
package fsutil

import (
	"errors"
	"os"
	"path/filepath"
)

// WriteFileAtomic writes data to path with mode by way of a temp file
// beside it, renamed in once written: a reader sees the old file or the new
// one, never part of one. The temp file's name is unique, so writers of the
// same path at once do not write through each other's, and it is removed
// when the write fails.
func WriteFileAtomic(path string, data []byte, mode os.FileMode) error {
	temp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tempName := temp.Name()
	defer func() {
		_ = os.Remove(tempName)
	}()
	if err := temp.Chmod(mode); err != nil {
		return errors.Join(err, temp.Close())
	}
	if _, err := temp.Write(data); err != nil {
		return errors.Join(err, temp.Close())
	}
	if err := temp.Close(); err != nil {
		return err
	}
	return os.Rename(tempName, path)
}

// CleanDirWithKeep removes the entries in dest except those named in keep.
// A missing directory is empty. Symlink entries are removed without following them.
func CleanDirWithKeep(dest string, keep map[string]bool) error {
	entries, err := os.ReadDir(dest)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	for _, entry := range entries {
		if keep[entry.Name()] {
			continue
		}
		path := filepath.Join(dest, entry.Name())
		if entry.IsDir() && entry.Type()&os.ModeSymlink == 0 {
			if err := os.RemoveAll(path); err != nil {
				return err
			}
			continue
		}
		if err := os.Remove(path); err != nil {
			return err
		}
	}
	return nil
}
