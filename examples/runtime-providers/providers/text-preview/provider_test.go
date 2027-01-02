package textpreview

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"go.uber.org/zap"

	"github.com/parable-work/superschematic/runtime/http/go/providers"
)

// TestTheManifestIsTheDefinition holds the package.json this directory
// declares the provider in, which the build reads, to the Go definition
// and to a provider it makes (D159, D184).
func TestTheManifestIsTheDefinition(t *testing.T) {
	manifest, err := providers.ReadManifest(".")
	if err != nil {
		t.Fatal(err)
	}
	definition := Definition()
	instance, err := definition.Create(context.Background(), providers.NewSettings("SLOT", map[string]providers.ConfigValue{}), providers.Context{Slot: "SLOT", Provider: definition.Name, Logger: nopLogger()})
	if err != nil {
		t.Fatal(err)
	}
	if err := providers.CheckManifest(manifest, definition, instance); err != nil {
		t.Fatal(err)
	}
}

func nopLogger() *zap.Logger { return zap.NewNop() }

func TestReadPGMLimits(t *testing.T) {
	for _, tc := range []struct{ input, want string }{
		{"P2\n5001 5000\n255\n", "pixel limit"},
		{"P5\n5000 5000\n255\n", "truncated"},
		{"P5\n9223372036854775807 3\n255\n", "text-preview"},
		{"P2\n18446744073709551616 1\n255\n", "header"},
		{"P2\n1.5 1\n255\n0 0", "header"},
		{"P2\n2 1\n255\n1", "truncated"},
		{"P2\n2 1\n255\n1 # missing second sample", "sample"},
		{"P2\n1 1\n255\n256", "sample"},
		{"P5\n2 1\n255\n\x00", "truncated"},
		{"P5\n1 1\n1\n\x02", "sample"},
	} {
		if _, err := ReadPGM([]byte(tc.input)); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("ReadPGM(%q) error = %v, want %q", tc.input, err, tc.want)
		}
	}
}

func TestReadPGMSamples(t *testing.T) {
	for _, tc := range []struct{ input, pixels string }{
		{"P2\n# comment\n3 1\n15\n0 8 15", "\x00\x88\xff"},
		{"P5\n3 1\n255\n\n#\x00", "\n#\x00"},
	} {
		image, err := ReadPGM([]byte(tc.input))
		if err != nil || image.Width != 3 || image.Height != 1 || !bytes.Equal(image.Pixels, []byte(tc.pixels)) {
			t.Errorf("ReadPGM(%q) = %+v, %v", tc.input, image, err)
		}
	}
}
