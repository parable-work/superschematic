// Package toolsenv reads the repository's KEY=VALUE pin files: tools.env,
// the toolchain pins the workflows append to $GITHUB_ENV, and
// superscalar.pin.
package toolsenv

import (
	"os"
	"strings"
)

// These mirrors of tools.env are compiled into the CLI so it can generate
// modules without reading files from the superschematic checkout. Update
// both with scripts/bump_version.py sync-toolchains.
const GoVersion = "1.27.3"
const RustVersion = "1.99.0"

// Parse returns the KEY=VALUE lines of data. A line counts when it starts
// with its key, as $GITHUB_ENV and scripts/prebuilt_deps.py's tools_env read
// it: a line that starts with # is a comment, and one with no = is skipped.
// The value is trimmed, and the first line of a key wins.
func Parse(data []byte) map[string]string {
	values := map[string]string{}
	for line := range strings.Lines(string(data)) {
		if strings.HasPrefix(line, "#") {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok || key == "" {
			continue
		}
		if _, seen := values[key]; !seen {
			values[key] = strings.TrimSpace(value)
		}
	}
	return values
}

// ReadFile parses the pin file at path.
func ReadFile(path string) (map[string]string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return Parse(data), nil
}
