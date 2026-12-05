package servergen

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// writeRulesCheckout writes a checkout's tools.env and the engine
// workspace's sources the rules family keys on, with a file under a member
// directory's subdirectory and one outside every member, which keys
// nothing.
func writeRulesCheckout(t *testing.T, checkout string) {
	t.Helper()
	for name, content := range map[string]string{
		"tools.env":                                                      "# The toolchain pins.\nGO_VERSION=1.27.3\nRUST_VERSION=1.99.0\n",
		"runtime/engine/rust/Cargo.toml":                                 "[workspace]\nmembers = [\"ifc\", \"rules\", \"rules-behaviors\", \"rules-wasm\"]\n",
		"runtime/engine/rust/Cargo.lock":                                 "version = 4\n",
		"runtime/engine/rust/ifc/Cargo.toml":                             "[package]\nname = \"superschematic-ifc\"\n",
		"runtime/engine/rust/ifc/src/lib.rs":                             "pub fn label() {}\n",
		"runtime/engine/rust/rules/Cargo.toml":                           "[package]\nname = \"superschematic-rules\"\n",
		"runtime/engine/rust/rules/src/lib.rs":                           "pub fn step() {}\n",
		"runtime/engine/rust/rules/src/a/b.rs":                           "pub fn nested() {}\n",
		"runtime/engine/rust/rules/README.md":                            "not a source\n",
		"runtime/engine/rust/rules-wasm/src/x.rs":                        "pub fn wasm() {}\n",
		"runtime/engine/rust/rules-behaviors/declarations/approval.json": "{}\n",
	} {
		path := filepath.Join(checkout, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// scriptKey runs scripts/prebuilt_deps.py key rules as the checkout at
// checkout holds it.
func scriptKey(t *testing.T, script string) string {
	t.Helper()
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 is not on PATH")
	}
	out, err := exec.Command(python, "-I", script, "key", "rules").Output()
	if err != nil {
		t.Fatalf("%s key rules: %v", script, err)
	}
	return strings.TrimSpace(string(out))
}

// TestRulesPrebuiltKeyMatchesTheScript: the key the generator derives for a
// checkout is the one scripts/prebuilt_deps.py derives, which names the
// prerelease and which prebuilt.pin records, both for this repository's
// own checkout, whose files git lists, and for a copy outside git, whose
// files a walk lists.
func TestRulesPrebuiltKeyMatchesTheScript(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", "..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(root, "scripts", "prebuilt_deps.py")
	if _, err := os.Stat(script); err != nil {
		t.Skipf("no %s: %v", script, err)
	}

	t.Run("this checkout", func(t *testing.T) {
		want := scriptKey(t, script)
		got, ok := rulesPrebuiltKey(root)
		if !ok || got != want {
			t.Errorf("rulesPrebuiltKey = %q, %v; scripts/prebuilt_deps.py key rules = %q", got, ok, want)
		}
	})

	t.Run("a checkout outside git", func(t *testing.T) {
		checkout := t.TempDir()
		writeRulesCheckout(t, checkout)
		copied := filepath.Join(checkout, "scripts", "prebuilt_deps.py")
		data, err := os.ReadFile(script)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(copied), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(copied, data, 0o755); err != nil {
			t.Fatal(err)
		}
		want := scriptKey(t, copied)
		got, ok := rulesPrebuiltKey(checkout)
		if !ok || got != want {
			t.Errorf("rulesPrebuiltKey = %q, %v; scripts/prebuilt_deps.py key rules = %q", got, ok, want)
		}
	})
}

// TestPinnedRulesPrebuilt: a checkout's prebuilt.pin pins the prebuilt the
// image fetches only when its rules line is whole and keys the checkout's
// sources; an empty pin, a malformed one, a stale key, or a checkout with
// no tools.env builds from source.
func TestPinnedRulesPrebuilt(t *testing.T) {
	const digest = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	checkout := t.TempDir()
	writeRulesCheckout(t, checkout)
	key, ok := rulesPrebuiltKey(checkout)
	if !ok {
		t.Fatal("no key for the checkout")
	}
	pin := func(t *testing.T, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(checkout, "prebuilt.pin"), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	if got := pinnedRulesPrebuilt(checkout); got != nil {
		t.Errorf("no prebuilt.pin pins %+v", got)
	}
	pin(t, "# comment\nrules_key=\nrules_manifest_sha256=\n")
	if got := pinnedRulesPrebuilt(checkout); got != nil {
		t.Errorf("an empty pin pins %+v", got)
	}
	pin(t, "rules_key="+key+"\nrules_manifest_sha256=not-a-digest\n")
	if got := pinnedRulesPrebuilt(checkout); got != nil {
		t.Errorf("a malformed digest pins %+v", got)
	}
	pin(t, "rules_key=ffffffffffffffff\nrules_manifest_sha256="+digest+"\n")
	if got := pinnedRulesPrebuilt(checkout); got != nil {
		t.Errorf("a stale key pins %+v", got)
	}
	pin(t, "superscalar_key=\nrules_key="+key+"\nrules_manifest_sha256="+digest+"\n")
	got := pinnedRulesPrebuilt(checkout)
	if got == nil || got.Key != key || got.ManifestSHA256 != digest {
		t.Fatalf("pinnedRulesPrebuilt = %+v, want key %s and digest %s", got, key, digest)
	}
	if want := "https://github.com/parable-work/superschematic/releases/download/prebuilt-rules-" + key; got.URL() != want {
		t.Errorf("URL = %s, want %s", got.URL(), want)
	}

	// An edit to a source moves the checkout's key past the pin's.
	if err := os.WriteFile(filepath.Join(checkout, "runtime/engine/rust/rules/src/a/b.rs"), []byte("pub fn edited() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := pinnedRulesPrebuilt(checkout); got != nil {
		t.Errorf("a pin its sources moved past pins %+v", got)
	}
	// A file outside every member keys nothing.
	key, _ = rulesPrebuiltKey(checkout)
	pin(t, "rules_key="+key+"\nrules_manifest_sha256="+digest+"\n")
	if err := os.WriteFile(filepath.Join(checkout, "runtime/engine/rust/rules/README.md"), []byte("edited\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := pinnedRulesPrebuilt(checkout); got == nil {
		t.Error("an edit outside the sources unpinned the prebuilt")
	}
	if err := os.Remove(filepath.Join(checkout, "tools.env")); err != nil {
		t.Fatal(err)
	}
	if got := pinnedRulesPrebuilt(checkout); got != nil {
		t.Errorf("a checkout with no tools.env pins %+v", got)
	}
}
