package tasks

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

var (
	nameRe   = regexp.MustCompile(NamePattern)
	imageRe  = regexp.MustCompile(ImagePattern)
	digestRe = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// AwaitedValue is one resolved upstream output supplied to CompleteKey:
// either a content digest (By == AwaitByContent) or a completed upstream
// task key (By == AwaitByKey).
type AwaitedValue struct {
	Task   string
	Output string
	By     string
	Value  string
}

// CompleteKey turns a pending task's preKey and the resolved values of its
// awaited upstream outputs into the task's final input key.
//
// The result is independent of awaited's order and domain-separated from
// direct task keys via the leading "pre " line.
func CompleteKey(preKey string, awaited []AwaitedValue) (string, error) {
	if !digestRe.MatchString(preKey) {
		return "", fmt.Errorf("complete key: preKey %q is not a 64-character lowercase hex digest", preKey)
	}
	if len(awaited) == 0 {
		return "", fmt.Errorf("complete key: at least one awaited value is required")
	}
	seen := make(map[Use]bool, len(awaited))
	lines := make([]string, 0, len(awaited))
	for i, a := range awaited {
		if !nameRe.MatchString(a.Task) {
			return "", fmt.Errorf("complete key: awaited[%d] has invalid task name %q", i, a.Task)
		}
		if !nameRe.MatchString(a.Output) {
			return "", fmt.Errorf("complete key: awaited[%d] has invalid output name %q", i, a.Output)
		}
		ref := Use{Task: a.Task, Output: a.Output}
		if seen[ref] {
			return "", fmt.Errorf("complete key: duplicate awaited output %s.%s", a.Task, a.Output)
		}
		seen[ref] = true
		if a.Value == "" || strings.ContainsAny(a.Value, "\r\n") {
			return "", fmt.Errorf("complete key: awaited %s.%s value must be non-empty and single-line", a.Task, a.Output)
		}
		switch a.By {
		case AwaitByContent:
			lines = append(lines, "content "+a.Task+" "+a.Output+" "+a.Value)
		case AwaitByKey:
			if !digestRe.MatchString(a.Value) {
				return "", fmt.Errorf("complete key: awaited %s.%s key value %q is not a 64-character lowercase hex digest", a.Task, a.Output, a.Value)
			}
			lines = append(lines, "use "+a.Task+" "+a.Output+" "+a.Value)
		default:
			return "", fmt.Errorf("complete key: awaited %s.%s has unknown kind %q", a.Task, a.Output, a.By)
		}
	}
	sort.Strings(lines)
	payload := "superschematic-task-key\npre " + preKey + "\n" + strings.Join(lines, "\n") + "\n"
	sum := sha256.Sum256([]byte(payload))
	return hex.EncodeToString(sum[:]), nil
}

// DigestValue returns the lowercase hex SHA-256 digest of value's bytes.
func DigestValue(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

// DigestImage trims surrounding whitespace from an OCI image digest,
// validates it against ImagePattern, and returns the canonical digest.
func DigestImage(digest string) (string, error) {
	trimmed := strings.TrimSpace(digest)
	if !imageRe.MatchString(trimmed) {
		return "", fmt.Errorf("digest image: %q does not match %s", digest, ImagePattern)
	}
	return trimmed, nil
}

// DigestPaths computes the canonical content digest over every non-directory
// entry under root whose slash-separated relative path is covered by at least
// one pattern in patterns.
//
// Symlinks are never followed: a matching symlink is hashed by its link
// target with mode 120000. Regular files are hashed by their bytes with mode
// 100755 when the user execute bit is set and 100644 otherwise. Empty
// directories emit no entry. Any other file mode (FIFO, socket, device) is
// refused, as is a pattern list that matches no entries.
func DigestPaths(root string, patterns []string) (string, error) {
	if len(patterns) == 0 {
		return "", fmt.Errorf("digest paths: at least one pattern is required")
	}
	for _, p := range patterns {
		if err := CheckPattern(p); err != nil {
			return "", fmt.Errorf("digest paths: pattern %q: %w", p, err)
		}
	}
	if root == "" {
		return "", fmt.Errorf("digest paths: root directory is empty")
	}
	info, err := os.Stat(root)
	if err != nil {
		return "", fmt.Errorf("digest paths: %w", err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("digest paths: %q is not a directory", root)
	}
	rootClean := filepath.Clean(root)

	seen := make(map[string]bool)
	var lines []string
	record := func(rel, fullPath string, mode fs.FileMode) error {
		if seen[rel] || !matchesAny(patterns, rel) {
			return nil
		}
		seen[rel] = true
		switch {
		case mode.IsRegular():
			modeStr := "100644"
			if mode&0o100 != 0 {
				modeStr = "100755"
			}
			sum, err := hashFile(fullPath)
			if err != nil {
				return fmt.Errorf("digest paths: %q: %w", rel, err)
			}
			lines = append(lines, modeStr+" "+rel+" "+sum)
		case mode&os.ModeSymlink != 0:
			target, err := os.Readlink(fullPath)
			if err != nil {
				return fmt.Errorf("digest paths: %q: %w", rel, err)
			}
			sum := sha256.Sum256([]byte(target))
			lines = append(lines, "120000 "+rel+" "+hex.EncodeToString(sum[:]))
		default:
			return fmt.Errorf("digest paths: %q has unsupported file mode %s", rel, mode.Type())
		}
		return nil
	}

	for _, prefix := range startPrefixes(patterns) {
		var startPath string
		var startInfo fs.FileInfo
		if prefix == "" {
			startPath = rootClean
			startInfo = info
		} else {
			fi, ok, err := resolveNoFollow(rootClean, prefix)
			if err != nil {
				return "", fmt.Errorf("digest paths: %w", err)
			}
			if !ok {
				continue
			}
			startPath = filepath.Join(rootClean, filepath.FromSlash(prefix))
			startInfo = fi
		}
		if !startInfo.IsDir() {
			if err := record(prefix, startPath, startInfo.Mode()); err != nil {
				return "", err
			}
			continue
		}
		err := filepath.WalkDir(startPath, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				return nil
			}
			rel, err := filepath.Rel(rootClean, p)
			if err != nil {
				return err
			}
			rel = filepath.ToSlash(rel)
			if seen[rel] || !matchesAny(patterns, rel) {
				return nil
			}
			fi, err := os.Lstat(p)
			if err != nil {
				return err
			}
			return record(rel, p, fi.Mode())
		})
		if err != nil {
			return "", err
		}
	}

	if len(lines) == 0 {
		return "", fmt.Errorf("digest paths: patterns %v matched no files under %q", patterns, root)
	}
	sort.Strings(lines)
	h := sha256.New()
	for _, line := range lines {
		_, _ = h.Write([]byte(line))
		_, _ = h.Write([]byte{'\n'})
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func matchesAny(patterns []string, rel string) bool {
	for _, p := range patterns {
		if Covers(p, rel) {
			return true
		}
	}
	return false
}

// startPrefixes returns a minimal list of literal prefixes to walk for
// patterns. If any pattern begins with a wildcard, it returns []string{""}
// so the caller walks from root.
func startPrefixes(patterns []string) []string {
	prefixes := make([]string, 0, len(patterns))
	for _, p := range patterns {
		lp := LiteralPrefix(p)
		if lp == "" {
			return []string{""}
		}
		prefixes = append(prefixes, lp)
	}
	sort.Strings(prefixes)
	minimal := make([]string, 0, len(prefixes))
	for _, lp := range prefixes {
		covered := false
		for _, prev := range minimal {
			if lp == prev || strings.HasPrefix(lp, prev+"/") {
				covered = true
				break
			}
		}
		if !covered {
			minimal = append(minimal, lp)
		}
	}
	return minimal
}

// resolveNoFollow walks each segment of prefix under root using os.Lstat so
// an intermediate symlink is never followed. It returns (fi, true, nil) when
// prefix exists and every proper ancestor is a real directory, (nil, false,
// nil) when prefix does not exist or an intermediate segment is not a real
// directory, and an error on unexpected filesystem failures.
func resolveNoFollow(root, prefix string) (fs.FileInfo, bool, error) {
	segs := strings.Split(prefix, "/")
	cur := root
	for i, seg := range segs {
		cur = filepath.Join(cur, seg)
		fi, err := os.Lstat(cur)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil, false, nil
			}
			return nil, false, err
		}
		if i < len(segs)-1 {
			if !fi.IsDir() {
				return nil, false, nil
			}
			continue
		}
		return fi, true, nil
	}
	return nil, false, nil
}

func hashFile(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
