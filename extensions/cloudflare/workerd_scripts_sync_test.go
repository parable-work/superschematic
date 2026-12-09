package cloudflare

import (
	"os"
	"testing"

	"github.com/parable-work/superschematic/stack/workerdconfig"
)

func TestWorkerdConfigEmbeddedScriptsInSync(t *testing.T) {
	files := []struct {
		file string
		got  string
	}{
		{"memorystore-object.js", workerdconfig.MemoryStoreObjectScript},
		{"site.js", workerdconfig.SiteScript},
		{"wake-relay.js", workerdconfig.WakeRelayScript},
	}
	for _, tc := range files {
		want, err := os.ReadFile(tc.file)
		if err != nil {
			t.Fatalf("read %s: %v", tc.file, err)
		}
		if tc.got != string(want) {
			t.Errorf("workerdconfig embedded %s differs from extensions/cloudflare/%s; keep them identical", tc.file, tc.file)
		}
	}
}
