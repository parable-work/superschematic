package conformance_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/conformance"
	"github.com/parable-work/superschematic/internal/goldentest"
)

func TestExportTLAGolden(t *testing.T) {
	schemas := buildTestSchemas()
	outDir := t.TempDir()
	written, err := conformance.ExportTLA(schemas, outDir)
	if err != nil {
		t.Fatalf("ExportTLA failed: %v", err)
	}
	if len(written) != 2 {
		t.Fatalf("expected 2 files (.tla and .cfg), got %d: %v", len(written), written)
	}

	goldenDir := filepath.Join("testdata", "golden", "tla")
	for _, path := range written {
		gotBytes, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("reading generated %s: %v", path, err)
		}
		got := string(gotBytes)
		base := filepath.Base(path)

		// Validate basic TLA+ syntactic structure and plain ASCII.
		for i := 0; i < len(got); i++ {
			if got[i] > 0x7f {
				t.Errorf("%s contains non-ASCII byte 0x%x at offset %d", base, got[i], i)
				break
			}
		}
		if strings.HasSuffix(base, ".tla") {
			for _, token := range []string{
				"---- MODULE ",
				"EXTENDS Integers, FiniteSets",
				"CONSTANTS ",
				"VARIABLES ",
				"TypeOK ==",
				"Init ==",
				"Next ==",
				"Inv_NonInterference ==",
				"Inv_StateMachine ==",
				"Inv_FenceMonotonic ==",
				"Inv_GrantRevocation ==",
				"Spec == Init /\\ [][Next]_vars",
				"====",
			} {
				if !strings.Contains(got, token) {
					t.Errorf("%s missing expected TLA+ construct %q", base, token)
				}
			}
		} else if strings.HasSuffix(base, ".cfg") {
			for _, token := range []string{
				"SPECIFICATION Spec",
				"CONSTANTS",
				"INVARIANTS",
				"Inv_NonInterference",
				"Inv_StateMachine",
				"Inv_FenceMonotonic",
				"Inv_GrantRevocation",
			} {
				if !strings.Contains(got, token) {
					t.Errorf("%s missing expected TLC cfg construct %q", base, token)
				}
			}
		}

		goldenPath := filepath.Join(goldenDir, base)
		if goldentest.Updating() {
			if err := os.MkdirAll(goldenDir, 0o755); err != nil {
				t.Fatalf("mkdir %s: %v", goldenDir, err)
			}
			if err := os.WriteFile(goldenPath, gotBytes, 0o644); err != nil {
				t.Fatalf("writing golden %s: %v", goldenPath, err)
			}
			continue
		}
		wantBytes, err := os.ReadFile(goldenPath)
		if err != nil {
			t.Fatalf("reading golden %s (run with -update to create): %v", goldenPath, err)
		}
		if got != string(wantBytes) {
			t.Errorf("golden mismatch for %s:\n--- got ---\n%s\n--- want ---\n%s", base, got, string(wantBytes))
		}
	}
}
