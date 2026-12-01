package rustsdkgen

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// nestedArraysSDKSource writes the Rust SDK crate of
// fixture-nested-arrays-api to a temp directory and returns a reader of
// its files.
func nestedArraysSDKSource(t *testing.T) func(file ...string) string {
	t.Helper()
	_, apiOutput := loadNestedArraysAPI(t)
	root := t.TempDir()
	sdkDir := filepath.Join(root, "sdk", "rust", nestedArraysService)
	writeNestedArraysSDK(t, apiOutput, sdkDir, filepath.Join(root, "types", "rust", nestedArraysService))
	return func(file ...string) string {
		t.Helper()
		source, err := os.ReadFile(filepath.Join(append([]string{sdkDir}, file...)...))
		if err != nil {
			t.Fatal(err)
		}
		return string(source)
	}
}

// TestSDKMethodFormatsItsPathIntoAString: a method whose path takes a value
// binds the formatted String, `let path = format!(...)`, and lends it to
// the client, and one whose path takes none binds the literal. So one
// pattern, `let path = ` and then an optional `format!(` before the quoted
// path, reads the path of every method from the source; a borrow before
// format! would hide the methods whose paths take a value.
func TestSDKMethodFormatsItsPathIntoAString(t *testing.T) {
	grid := nestedArraysSDKSource(t)("src", "namespaces", "grid.rs")
	for _, want := range []string{
		`let path = format!("/api/grids/{}", runtime::path_segment(&id));`,
		`.request_json("GET", &path, &query_params, None, options)`,
		`let path = format!("/api/grids/{}/labels", runtime::path_segment(&id));`,
		`.request_json("PUT", &path, &query_params, body, options)`,
		`let path = "/api/grids";`,
		`.request_json("POST", path, &query_params, body, options)`,
	} {
		if !strings.Contains(grid, want) {
			t.Errorf("src/namespaces/grid.rs lacks %q", want)
		}
	}
	if strings.Contains(grid, "&format!(") {
		t.Error("src/namespaces/grid.rs borrows a format! where it binds a path")
	}
	paths := regexp.MustCompile(`let path = (?:format!\()?"([^"]+)"`).FindAllStringSubmatch(grid, -1)
	var got []string
	for _, match := range paths {
		got = append(got, match[1])
	}
	want := "/api/grids/{} /api/grids/{}/labels /api/grids/{}/labels /api/grids"
	if strings.Join(got, " ") != want {
		t.Errorf("the pattern reads the paths %q, want %q", strings.Join(got, " "), want)
	}
}
