// Package goldentest compares a test's output with golden files kept under
// testdata, and rewrites them when the test runs with -update.
//
// Importing it registers the -update flag, so a test package that imports it
// declares no flag of its own and asks Updating instead.
package goldentest

import (
	"bytes"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

var update = flag.Bool("update", false, "rewrite the golden files from the output")

// Updating reports whether the test runs with -update, rewriting its goldens
// instead of comparing with them.
func Updating() bool { return *update }

// File compares got with the golden file at path. With -update it writes got
// there instead, creating the directory.
func File(t testing.TB, path string, got []byte) {
	t.Helper()
	if *update {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, got, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read golden %s (run with -update to write it): %v", path, err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("%s differs from golden (run with -update to accept):\n%s", path, firstDifference(got, want))
	}
}

// Tree compares every file under gotDir with the file at the same path under
// goldenDir, and fails on a file only one of them holds. With -update it
// replaces goldenDir with a copy of gotDir.
func Tree(t testing.TB, gotDir, goldenDir string) {
	t.Helper()
	got := ListFiles(t, gotDir)
	if *update {
		if err := os.RemoveAll(goldenDir); err != nil {
			t.Fatalf("clear golden dir: %v", err)
		}
		for _, rel := range got {
			data, err := os.ReadFile(filepath.Join(gotDir, rel))
			if err != nil {
				t.Fatalf("read generated %s: %v", rel, err)
			}
			dest := filepath.Join(goldenDir, rel)
			if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
				t.Fatalf("create golden dir: %v", err)
			}
			if err := os.WriteFile(dest, data, 0o644); err != nil {
				t.Fatalf("write golden %s: %v", rel, err)
			}
		}
		return
	}
	want := ListFiles(t, goldenDir)
	if len(want) == 0 {
		t.Fatalf("no golden files under %s (run with -update)", goldenDir)
	}
	for _, rel := range want {
		if _, found := slices.BinarySearch(got, rel); !found {
			t.Errorf("golden file %s was not generated", rel)
		}
	}
	for _, rel := range got {
		if _, found := slices.BinarySearch(want, rel); !found {
			t.Errorf("generated unexpected file %s (run with -update to accept)", rel)
			continue
		}
		gotData, err := os.ReadFile(filepath.Join(gotDir, rel))
		if err != nil {
			t.Fatalf("read generated %s: %v", rel, err)
		}
		wantData, err := os.ReadFile(filepath.Join(goldenDir, rel))
		if err != nil {
			t.Fatalf("read golden %s: %v", rel, err)
		}
		if !bytes.Equal(gotData, wantData) {
			t.Errorf("%s differs from golden (run with -update to accept):\n%s", rel, firstDifference(gotData, wantData))
		}
	}
}

// ListFiles returns the files under root, as slash-separated paths relative
// to it, sorted. A root that does not exist holds none.
func ListFiles(t testing.TB, root string) []string {
	t.Helper()
	var names []string
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			if os.IsNotExist(err) && path == root {
				return filepath.SkipDir
			}
			return err
		}
		if entry.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		names = append(names, filepath.ToSlash(rel))
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", root, err)
	}
	slices.Sort(names)
	return names
}

// firstDifference names the first line where got and want part, with a few
// lines of got around it, rather than printing a whole generated file.
func firstDifference(got, want []byte) string {
	gotLines := bytes.Split(got, []byte("\n"))
	wantLines := bytes.Split(want, []byte("\n"))
	line := 0
	for line < len(gotLines) && line < len(wantLines) && bytes.Equal(gotLines[line], wantLines[line]) {
		line++
	}
	var b bytes.Buffer
	fmt.Fprintf(&b, "first difference at line %d (got %d lines, want %d)\n", line+1, len(gotLines), len(wantLines))
	if line < len(wantLines) {
		fmt.Fprintf(&b, "want: %s\n", wantLines[line])
	} else {
		b.WriteString("want: <end of file>\n")
	}
	if line < len(gotLines) {
		fmt.Fprintf(&b, "got:  %s\n", gotLines[line])
	} else {
		b.WriteString("got:  <end of file>\n")
	}
	b.WriteString("--- got, around it ---\n")
	for i := max(0, line-3); i < min(len(gotLines), line+4); i++ {
		fmt.Fprintf(&b, "%5d  %s\n", i+1, gotLines[i])
	}
	return b.String()
}
