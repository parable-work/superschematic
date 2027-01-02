package fsutil

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestWriteFileAtomicWritersOfOnePathLeaveOneWholeFileAndNoTemp(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "manifest.json")
	var wg sync.WaitGroup
	errs := make([]error, 16)
	for i := range errs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = WriteFileAtomic(path, []byte(fmt.Sprintf("writer %02d", i)), 0o600)
		}()
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("writer %d: %v", i, err)
		}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var whole bool
	for i := range errs {
		whole = whole || string(data) == fmt.Sprintf("writer %02d", i)
	}
	if !whole {
		t.Fatalf("the file is no one writer's whole data: %q", data)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v, want 0600", info.Mode().Perm())
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatalf("a temp file was left behind: %v", entries)
	}
}

func TestWriteFileAtomicLeavesNoTempWhenItFails(t *testing.T) {
	dir := t.TempDir()
	// The rename onto a directory fails once the temp file is written.
	target := filepath.Join(dir, "taken")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(target, "child"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := WriteFileAtomic(target, []byte("x"), 0o600); err == nil {
		t.Fatal("writing over a non-empty directory succeeded")
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatalf("a temp file was left behind: %v", entries)
	}
}

func TestCleanDirWithKeepPreservesNamedEntriesAndSymlinkTargets(t *testing.T) {
	dir, other := t.TempDir(), t.TempDir()
	for _, path := range []string{filepath.Join(dir, "keep"), filepath.Join(dir, "old"), other} {
		if err := os.MkdirAll(path, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(path, "file"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(other, filepath.Join(dir, "link")); err != nil {
		t.Skipf("cannot create symlink: %v", err)
	}
	if err := CleanDirWithKeep(dir, map[string]bool{"keep": true}); err != nil {
		t.Fatal(err)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 1 || entries[0].Name() != "keep" {
		t.Fatalf("remaining entries: %v, %v", entries, err)
	}
	for _, file := range []string{filepath.Join(other, "file"), filepath.Join(dir, "keep", "file")} {
		if _, err := os.Stat(file); err != nil {
			t.Error(err)
		}
	}
}

func TestWriteFileIfChangedKeepsTimesAndPermissions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "file")
	put := func(content string, changed bool) {
		t.Helper()
		if wrote, err := WriteFileIfChanged(path, []byte(content)); err != nil || wrote != changed {
			t.Fatalf("write %q: changed = %v, err = %v", content, wrote, err)
		}
	}
	put("first", true)
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	put("second", true)
	old := time.Unix(100, 0)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	check := func(mode os.FileMode) {
		t.Helper()
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if !info.ModTime().Equal(old) || info.Mode().Perm() != mode {
			t.Fatalf("mtime = %v, mode = %v", info.ModTime(), info.Mode())
		}
	}
	put("second", false)
	check(0o600)
	if err := SyncFile(path, []byte("second"), 0o755); err != nil {
		t.Fatal(err)
	}
	check(0o755)
}

func TestWriteFileIfChangedDoesNotFollowSymlink(t *testing.T) {
	dir := t.TempDir()
	link, target := filepath.Join(dir, "link"), filepath.Join(dir, "user")
	if err := os.WriteFile(target, []byte("user"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if wrote, err := WriteFileIfChanged(link, []byte("generated")); err != nil || !wrote {
		t.Fatalf("write: changed = %v, err = %v", wrote, err)
	}
	if got, err := os.ReadFile(target); err != nil || string(got) != "user" {
		t.Fatalf("symlink target contains %q: %v", got, err)
	}
}
