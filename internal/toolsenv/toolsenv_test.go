package toolsenv

import (
	"maps"
	"path/filepath"
	"testing"

	"github.com/parable-work/superschematic/internal/testpaths"
)

func TestParse(t *testing.T) {
	got := Parse([]byte("# A comment, with an = in it.\nGO_VERSION=1.27.3\n\nNO_VALUE\nRUST_VERSION= 1.99.0 \r\nGO_VERSION=9\nLAST=x"))
	want := map[string]string{"GO_VERSION": "1.27.3", "RUST_VERSION": "1.99.0", "LAST": "x"}
	if !maps.Equal(got, want) {
		t.Errorf("Parse = %v, want %v", got, want)
	}
}

func TestTheRepositorysPins(t *testing.T) {
	pins, err := ReadFile(filepath.Join(testpaths.RepoRoot(t), "tools.env"))
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"GO_VERSION", "RUST_VERSION", "NODE_VERSION", "BUN_VERSION"} {
		if pins[key] == "" {
			t.Errorf("tools.env pins no %s", key)
		}
	}
}
