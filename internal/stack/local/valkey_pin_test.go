package local_test

import (
	"path/filepath"
	"testing"

	"github.com/parable-work/superschematic/internal/stack/local"
	"github.com/parable-work/superschematic/internal/testpaths"
	"github.com/parable-work/superschematic/internal/toolsenv"
)

// TestValkeyMatchesCIPin keeps the image the local target runs a memory
// store on at VALKEY_VERSION in tools.env, the Valkey CI's memory store
// tests run against (D75), so the runtimes are tested on the server stack
// dev runs.
func TestValkeyMatchesCIPin(t *testing.T) {
	pins, err := toolsenv.ReadFile(filepath.Join(testpaths.RepoRoot(t), "tools.env"))
	if err != nil {
		t.Fatal(err)
	}
	pin := pins["VALKEY_VERSION"]
	if pin == "" {
		t.Fatal("tools.env pins no VALKEY_VERSION")
	}
	if want := "valkey/valkey:" + pin + "-alpine"; local.DefaultMemoryStoreImage != want {
		t.Errorf("the local target runs %s; tools.env pins CI's Valkey at %s", local.DefaultMemoryStoreImage, want)
	}
}
