package tasks

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func TestCompleteKey(t *testing.T) {
	pre := strings.Repeat("12", 32)
	valA := strings.Repeat("aa", 32)
	valB := strings.Repeat("bb", 32)
	imgVal := "sha256:" + strings.Repeat("cc", 32)

	t.Run("single content", func(t *testing.T) {
		got, err := CompleteKey(pre, []AwaitedValue{
			{Task: "build", Output: "bin", By: AwaitByContent, Value: valA},
		})
		if err != nil {
			t.Fatal(err)
		}
		want := sha256Hex("superschematic-task-key\npre " + pre + "\ncontent build bin " + valA + "\n")
		if got != want {
			t.Errorf("got %s, want %s", got, want)
		}
	})

	t.Run("single content with image digest", func(t *testing.T) {
		got, err := CompleteKey(pre, []AwaitedValue{
			{Task: "image-build", Output: "app", By: AwaitByContent, Value: imgVal},
		})
		if err != nil {
			t.Fatal(err)
		}
		want := sha256Hex("superschematic-task-key\npre " + pre + "\ncontent image-build app " + imgVal + "\n")
		if got != want {
			t.Errorf("got %s, want %s", got, want)
		}
	})

	t.Run("multiple content and order independence", func(t *testing.T) {
		a := AwaitedValue{Task: "gen-a", Output: "out", By: AwaitByContent, Value: valA}
		b := AwaitedValue{Task: "gen-b", Output: "out", By: AwaitByContent, Value: valB}
		k1, err := CompleteKey(pre, []AwaitedValue{a, b})
		if err != nil {
			t.Fatal(err)
		}
		k2, err := CompleteKey(pre, []AwaitedValue{b, a})
		if err != nil {
			t.Fatal(err)
		}
		if k1 != k2 {
			t.Errorf("order changed key: %s != %s", k1, k2)
		}
		want := sha256Hex("superschematic-task-key\npre " + pre + "\ncontent gen-a out " + valA + "\ncontent gen-b out " + valB + "\n")
		if k1 != want {
			t.Errorf("got %s, want %s", k1, want)
		}
	})

	t.Run("mixed content and key", func(t *testing.T) {
		c := AwaitedValue{Task: "zeta", Output: "bin", By: AwaitByContent, Value: valA}
		k := AwaitedValue{Task: "alpha", Output: "pkg", By: AwaitByKey, Value: valB}
		k1, err := CompleteKey(pre, []AwaitedValue{c, k})
		if err != nil {
			t.Fatal(err)
		}
		k2, err := CompleteKey(pre, []AwaitedValue{k, c})
		if err != nil {
			t.Fatal(err)
		}
		if k1 != k2 {
			t.Errorf("mixed order changed key: %s != %s", k1, k2)
		}
		// "content zeta ..." sorts before "use alpha ...".
		want := sha256Hex("superschematic-task-key\npre " + pre + "\ncontent zeta bin " + valA + "\nuse alpha pkg " + valB + "\n")
		if k1 != want {
			t.Errorf("got %s, want %s", k1, want)
		}
	})

	t.Run("domain separation", func(t *testing.T) {
		byContent, err := CompleteKey(pre, []AwaitedValue{
			{Task: "build", Output: "bin", By: AwaitByContent, Value: valA},
		})
		if err != nil {
			t.Fatal(err)
		}
		byKey, err := CompleteKey(pre, []AwaitedValue{
			{Task: "build", Output: "bin", By: AwaitByKey, Value: valA},
		})
		if err != nil {
			t.Fatal(err)
		}
		if byContent == byKey {
			t.Error("AwaitByContent and AwaitByKey collided for identical task/output/value")
		}
		// Must not collide with a direct key payload using "version " instead of "pre ".
		direct := sha256Hex("superschematic-task-key\nversion 3:sha1\nuse build bin " + valA + "\n")
		if byKey == direct {
			t.Error("completed key collided with direct key")
		}
		otherPre, err := CompleteKey(strings.Repeat("34", 32), []AwaitedValue{
			{Task: "build", Output: "bin", By: AwaitByContent, Value: valA},
		})
		if err != nil {
			t.Fatal(err)
		}
		if otherPre == byContent {
			t.Error("different preKeys produced the same completed key")
		}
	})

	t.Run("validation errors", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			preKey  string
			awaited []AwaitedValue
		}{
			{"empty preKey", "", []AwaitedValue{{Task: "a", Output: "b", By: AwaitByContent, Value: valA}}},
			{"short preKey", "abcd", []AwaitedValue{{Task: "a", Output: "b", By: AwaitByContent, Value: valA}}},
			{"uppercase preKey", strings.Repeat("AB", 32), []AwaitedValue{{Task: "a", Output: "b", By: AwaitByContent, Value: valA}}},
			{"prefixed preKey", "sha256:" + pre, []AwaitedValue{{Task: "a", Output: "b", By: AwaitByContent, Value: valA}}},
			{"nil awaited", pre, nil},
			{"empty awaited", pre, []AwaitedValue{}},
			{"invalid task name", pre, []AwaitedValue{{Task: "Bad_Task", Output: "out", By: AwaitByContent, Value: valA}}},
			{"empty task name", pre, []AwaitedValue{{Task: "", Output: "out", By: AwaitByContent, Value: valA}}},
			{"invalid output name", pre, []AwaitedValue{{Task: "build", Output: "Out", By: AwaitByContent, Value: valA}}},
			{"empty output name", pre, []AwaitedValue{{Task: "build", Output: "", By: AwaitByContent, Value: valA}}},
			{"duplicate task and output", pre, []AwaitedValue{
				{Task: "build", Output: "bin", By: AwaitByContent, Value: valA},
				{Task: "build", Output: "bin", By: AwaitByKey, Value: valB},
			}},
			{"empty value", pre, []AwaitedValue{{Task: "build", Output: "bin", By: AwaitByContent, Value: ""}}},
			{"newline in value", pre, []AwaitedValue{{Task: "build", Output: "bin", By: AwaitByContent, Value: valA + "\nextra"}}},
			{"carriage return in value", pre, []AwaitedValue{{Task: "build", Output: "bin", By: AwaitByContent, Value: valA + "\rextra"}}},
			{"unknown by", pre, []AwaitedValue{{Task: "build", Output: "bin", By: "digest", Value: valA}}},
			{"empty by", pre, []AwaitedValue{{Task: "build", Output: "bin", By: "", Value: valA}}},
			{"by key non-digest value", pre, []AwaitedValue{{Task: "build", Output: "bin", By: AwaitByKey, Value: imgVal}}},
			{"by key uppercase digest", pre, []AwaitedValue{{Task: "build", Output: "bin", By: AwaitByKey, Value: strings.Repeat("AA", 32)}}},
			{"by key short digest", pre, []AwaitedValue{{Task: "build", Output: "bin", By: AwaitByKey, Value: "deadbeef"}}},
		} {
			if _, err := CompleteKey(tc.preKey, tc.awaited); err == nil {
				t.Errorf("%s: expected error, got nil", tc.name)
			}
		}
	})
}

func TestDigestValue(t *testing.T) {
	if got, want := DigestValue(""), "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"; got != want {
		t.Errorf("DigestValue(\"\") = %s, want %s", got, want)
	}
	if got, want := DigestValue("hello\n"), sha256Hex("hello\n"); got != want {
		t.Errorf("DigestValue(\"hello\\n\") = %s, want %s", got, want)
	}
	if DigestValue("a") == DigestValue("b") {
		t.Error("distinct values produced identical digests")
	}
}

func TestDigestImage(t *testing.T) {
	valid := "sha256:" + strings.Repeat("0a", 32)
	got, err := DigestImage(valid)
	if err != nil || got != valid {
		t.Errorf("DigestImage(%q) = (%q, %v), want (%q, nil)", valid, got, err, valid)
	}
	got, err = DigestImage("  \t" + valid + "\n ")
	if err != nil || got != valid {
		t.Errorf("DigestImage with whitespace = (%q, %v), want (%q, nil)", got, err, valid)
	}
	for _, bad := range []string{
		"",
		"   ",
		strings.Repeat("0a", 32),
		"sha256:" + strings.Repeat("0A", 32),
		"sha256:short",
		"ubuntu:24.04",
		"repo@" + valid,
		"sha512:" + strings.Repeat("0a", 32),
	} {
		if _, err := DigestImage(bad); err == nil {
			t.Errorf("DigestImage(%q): expected error, got nil", bad)
		}
	}
}

func writeTestFile(t *testing.T, path, content string, perm os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), perm); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, perm); err != nil {
		t.Fatal(err)
	}
}

func TestDigestPaths(t *testing.T) {
	t.Run("regular files and golden digest", func(t *testing.T) {
		root := t.TempDir()
		writeTestFile(t, filepath.Join(root, "dist/a.txt"), "alpha", 0o644)
		writeTestFile(t, filepath.Join(root, "dist/sub/b.txt"), "beta", 0o644)
		writeTestFile(t, filepath.Join(root, "other/ignore.txt"), "ignored", 0o644)

		got, err := DigestPaths(root, []string{"dist"})
		if err != nil {
			t.Fatal(err)
		}
		want := sha256Hex(
			"100644 dist/a.txt " + sha256Hex("alpha") + "\n" +
				"100644 dist/sub/b.txt " + sha256Hex("beta") + "\n",
		)
		if got != want {
			t.Errorf("got %s, want %s", got, want)
		}
	})

	t.Run("executable bit and mode normalization", func(t *testing.T) {
		digestWithPerm := func(perm os.FileMode) string {
			root := t.TempDir()
			writeTestFile(t, filepath.Join(root, "bin/tool"), "#!/bin/sh\n", perm)
			d, err := DigestPaths(root, []string{"bin/tool"})
			if err != nil {
				t.Fatal(err)
			}
			return d
		}
		d644 := digestWithPerm(0o644)
		d664 := digestWithPerm(0o664)
		d600 := digestWithPerm(0o600)
		d755 := digestWithPerm(0o755)
		d700 := digestWithPerm(0o700)
		d750 := digestWithPerm(0o750)

		if d644 != d664 || d644 != d600 {
			t.Errorf("non-exec permissions did not normalize to 100644: 0644=%s 0664=%s 0600=%s", d644, d664, d600)
		}
		if d755 != d700 || d755 != d750 {
			t.Errorf("exec permissions did not normalize to 100755: 0755=%s 0700=%s 0750=%s", d755, d700, d750)
		}
		if d644 == d755 {
			t.Error("executable bit did not change digest")
		}
		wantExec := sha256Hex("100755 bin/tool " + sha256Hex("#!/bin/sh\n") + "\n")
		if d755 != wantExec {
			t.Errorf("exec golden mismatch: got %s, want %s", d755, wantExec)
		}
	})

	t.Run("symlinks hashed by target and never followed", func(t *testing.T) {
		root := t.TempDir()
		writeTestFile(t, filepath.Join(root, "real/data.txt"), "v1", 0o644)
		linkPath := filepath.Join(root, "out/link")
		if err := os.MkdirAll(filepath.Dir(linkPath), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("../real/data.txt", linkPath); err != nil {
			t.Fatal(err)
		}

		// Match via directory and directly via LiteralPrefix.
		d1, err := DigestPaths(root, []string{"out"})
		if err != nil {
			t.Fatal(err)
		}
		dDirect, err := DigestPaths(root, []string{"out/link"})
		if err != nil {
			t.Fatal(err)
		}
		want := sha256Hex("120000 out/link " + sha256Hex("../real/data.txt") + "\n")
		if d1 != want || dDirect != want {
			t.Errorf("symlink digest got (%s, %s), want %s", d1, dDirect, want)
		}

		// Changing target file contents does NOT change symlink digest.
		writeTestFile(t, filepath.Join(root, "real/data.txt"), "v2-completely-different", 0o644)
		d2, err := DigestPaths(root, []string{"out/link"})
		if err != nil {
			t.Fatal(err)
		}
		if d2 != d1 {
			t.Error("changing symlink target contents changed symlink digest")
		}

		// Dangling symlink still hashes cleanly by target string.
		dangling := filepath.Join(root, "dangling/broken")
		if err := os.MkdirAll(filepath.Dir(dangling), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("does-not-exist", dangling); err != nil {
			t.Fatal(err)
		}
		gotDangling, err := DigestPaths(root, []string{"dangling/broken"})
		if err != nil {
			t.Fatal(err)
		}
		wantDangling := sha256Hex("120000 dangling/broken " + sha256Hex("does-not-exist") + "\n")
		if gotDangling != wantDangling {
			t.Errorf("dangling symlink digest got %s, want %s", gotDangling, wantDangling)
		}

		// Symlink to directory is NOT followed when matched directly or traversed through.
		dirLink := filepath.Join(root, "dirlink")
		if err := os.Symlink("real", dirLink); err != nil {
			t.Fatal(err)
		}
		gotDirLink, err := DigestPaths(root, []string{"dirlink"})
		if err != nil {
			t.Fatal(err)
		}
		wantDirLink := sha256Hex("120000 dirlink " + sha256Hex("real") + "\n")
		if gotDirLink != wantDirLink {
			t.Errorf("dir symlink digest got %s, want %s", gotDirLink, wantDirLink)
		}
		if _, err := DigestPaths(root, []string{"dirlink/data.txt"}); err == nil {
			t.Error("expected pattern traversing through directory symlink to match nothing")
		}
	})

	t.Run("empty dirs ignored", func(t *testing.T) {
		root := t.TempDir()
		writeTestFile(t, filepath.Join(root, "out/file.txt"), "hello", 0o644)
		d1, err := DigestPaths(root, []string{"out"})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(root, "out/empty/nested"), 0o755); err != nil {
			t.Fatal(err)
		}
		d2, err := DigestPaths(root, []string{"out"})
		if err != nil {
			t.Fatal(err)
		}
		if d1 != d2 {
			t.Error("adding empty directories changed digest")
		}
		// Matching only an empty directory yields zero matches error.
		if _, err := DigestPaths(root, []string{"out/empty"}); err == nil {
			t.Error("expected error for pattern matching only empty directories")
		}
	})

	t.Run("overlapping patterns deduplicated and prefix edge cases", func(t *testing.T) {
		root := t.TempDir()
		writeTestFile(t, filepath.Join(root, "a/one.txt"), "1", 0o644)
		writeTestFile(t, filepath.Join(root, "a/sub/two.txt"), "2", 0o644)
		writeTestFile(t, filepath.Join(root, "a-b/three.txt"), "3", 0o644)

		base, err := DigestPaths(root, []string{"a"})
		if err != nil {
			t.Fatal(err)
		}
		overlapping, err := DigestPaths(root, []string{"a/sub/two.txt", "a/**", "a", "a/one.txt"})
		if err != nil {
			t.Fatal(err)
		}
		if base != overlapping {
			t.Errorf("overlapping patterns changed digest: %s != %s", overlapping, base)
		}

		// ASCII '-' (45) < '/' (47): ensure ["a", "a-b", "a/sub"] collects all entries once.
		combined, err := DigestPaths(root, []string{"a", "a-b", "a/sub"})
		if err != nil {
			t.Fatal(err)
		}
		byWildcard, err := DigestPaths(root, []string{"**/*.txt"})
		if err != nil {
			t.Fatal(err)
		}
		if combined != byWildcard {
			t.Errorf("prefix narrowing mismatch vs wildcard: %s != %s", combined, byWildcard)
		}
	})

	t.Run("byte-order sorting of formatted lines", func(t *testing.T) {
		root := t.TempDir()
		// "100644 z.txt ..." < "100755 a.sh ..." < "120000 0link ..."
		writeTestFile(t, filepath.Join(root, "out/z.txt"), "z", 0o644)
		writeTestFile(t, filepath.Join(root, "out/a.sh"), "a", 0o755)
		if err := os.Symlink("target", filepath.Join(root, "out/0link")); err != nil {
			t.Fatal(err)
		}
		got, err := DigestPaths(root, []string{"out"})
		if err != nil {
			t.Fatal(err)
		}
		want := sha256Hex(
			"100644 out/z.txt " + sha256Hex("z") + "\n" +
				"100755 out/a.sh " + sha256Hex("a") + "\n" +
				"120000 out/0link " + sha256Hex("target") + "\n",
		)
		if got != want {
			t.Errorf("byte-order sort mismatch: got %s, want %s", got, want)
		}
	})

	t.Run("fifo refused when matched and ignored when unmatched", func(t *testing.T) {
		root := t.TempDir()
		writeTestFile(t, filepath.Join(root, "ok/file.txt"), "fine", 0o644)
		fifoDir := filepath.Join(root, "pipes")
		if err := os.MkdirAll(fifoDir, 0o755); err != nil {
			t.Fatal(err)
		}
		fifoPath := filepath.Join(fifoDir, "named.pipe")
		if err := syscall.Mkfifo(fifoPath, 0o644); err != nil {
			t.Skipf("mkfifo not supported: %v", err)
		}

		// Matched FIFO is refused.
		if _, err := DigestPaths(root, []string{"pipes"}); err == nil {
			t.Error("expected FIFO under matched directory to be refused")
		}
		if _, err := DigestPaths(root, []string{"pipes/named.pipe"}); err == nil {
			t.Error("expected directly matched FIFO to be refused")
		}
		// Unmatched FIFO does not break digesting other paths (even with root-level wildcard).
		if _, err := DigestPaths(root, []string{"**/*.txt"}); err != nil {
			t.Errorf("unmatched FIFO caused error: %v", err)
		}
	})

	t.Run("errors", func(t *testing.T) {
		root := t.TempDir()
		writeTestFile(t, filepath.Join(root, "a.txt"), "x", 0o644)
		filePath := filepath.Join(root, "a.txt")

		for _, tc := range []struct {
			name     string
			root     string
			patterns []string
		}{
			{"empty patterns", root, nil},
			{"invalid pattern traversal", root, []string{"../escape"}},
			{"invalid pattern absolute", root, []string{"/etc/passwd"}},
			{"invalid pattern empty", root, []string{""}},
			{"empty root", "", []string{"a.txt"}},
			{"nonexistent root", filepath.Join(root, "missing"), []string{"a.txt"}},
			{"root is a file", filePath, []string{"a.txt"}},
			{"zero matches", root, []string{"does-not-exist/**"}},
		} {
			if _, err := DigestPaths(tc.root, tc.patterns); err == nil {
				t.Errorf("%s: expected error, got nil", tc.name)
			}
		}
	})
}
