package workerdconfig

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// BinaryEnv selects a workerd binary for both local and workerd targets.
const BinaryEnv = "SUPERSCHEMATIC_WORKERD"

// FindBinary resolves workerd from BinaryEnv, PATH (using the caller's
// LookPath), then the npm dependencies of each project or output directory
// and its parents. A superschematic checkout's test installation is a last
// resort, including when running from the checkout against another project.
func FindBinary(lookPath func(string) (string, error), dirs ...string) (string, error) {
	if override := strings.TrimSpace(os.Getenv(BinaryEnv)); override != "" {
		// The process may run in a different directory from the caller.
		if path, err := filepath.Abs(override); err == nil && regularFile(path) {
			return path, nil
		}
		return "", fmt.Errorf("%s=%q not found", BinaryEnv, override)
	}
	if path, err := lookPath("workerd"); err == nil {
		return path, nil
	}
	var roots []string
	seen := make(map[string]bool)
	for _, start := range dirs {
		if start == "" {
			continue
		}
		root, err := filepath.Abs(start)
		if err != nil {
			continue
		}
		for ; !seen[root]; root = filepath.Dir(root) {
			seen[root] = true
			roots = append(roots, root)
			if path := npmBinary(root); path != "" {
				return path, nil
			}
		}
	}
	if cwd, err := os.Getwd(); err == nil {
		for root := cwd; !seen[root]; root = filepath.Dir(root) {
			seen[root] = true
			roots = append(roots, root)
		}
	}
	for _, root := range roots {
		if path := npmBinary(filepath.Join(root, "runtime", "http", "typescript", "test", "workerd")); path != "" {
			return path, nil
		}
	}
	return "", fmt.Errorf("workerd binary not found on PATH or in node_modules/.bin (install workerd or set %s)", BinaryEnv)
}

func npmBinary(dir string) string {
	path := filepath.Join(dir, "node_modules", ".bin", "workerd")
	if regularFile(path) {
		return path
	}
	return ""
}

func regularFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}
