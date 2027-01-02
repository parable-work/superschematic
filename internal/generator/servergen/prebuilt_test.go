package servergen

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

// writeRulesCheckout writes a checkout's tools.env and the engine
// workspace's sources the rules family keys on, with a file under a member
// directory's subdirectory and one outside every member, which keys
// nothing.
func writeRulesCheckout(t *testing.T, checkout string) {
	t.Helper()
	sources, err := os.ReadFile(filepath.Join("..", "..", "..", rulesSourcesFile))
	if err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{
		rulesSourcesFile: string(sources),
		"tools.env":      "# The toolchain pins.\nGO_VERSION=" + GoVersion + "\nRUST_VERSION=" + RustVersion + "\n",
		"runtime/schema/rust/src/richtext_core/vocab.rs":                 "pub const VERSION: i64 = 1;\n",
		"runtime/versiongraph/rust/order-keys/Cargo.toml":                "[package]\nname = \"superschematic-order-keys\"\n",
		"runtime/versiongraph/rust/order-keys/src/lib.rs":                "pub fn keys() {}\n",
		"runtime/engine/rust/Cargo.toml":                                 "[workspace]\nmembers = [\"ifc\", \"rules\", \"rules-behaviors\", \"rules-wasm\"]\n",
		"runtime/engine/rust/Cargo.lock":                                 "version = 4\n",
		"runtime/engine/rust/ifc/Cargo.toml":                             "[package]\nname = \"superschematic-ifc\"\n",
		"runtime/engine/rust/ifc/src/lib.rs":                             "pub fn label() {}\n",
		"runtime/engine/rust/patches/loro-internal/src/lib.rs":           "pub fn patch() {}\n",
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

func TestRulesPrebuiltWorkflowPaths(t *testing.T) {
	root := filepath.Join("..", "..", "..")
	data, err := os.ReadFile(filepath.Join(root, ".github", "workflows", "prebuilt-deps.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var workflow struct {
		On struct {
			Push struct {
				Paths []string `yaml:"paths"`
			} `yaml:"push"`
		} `yaml:"on"`
	}
	if err := yaml.Unmarshal(data, &workflow); err != nil {
		t.Fatal(err)
	}
	base, members, ok := rulesPrebuiltSources(root)
	if !ok {
		t.Fatalf("cannot read %s", rulesSourcesFile)
	}
	want := []string{rulesSourcesFile, "tools.env"}
	for _, member := range members {
		name := filepath.ToSlash(filepath.Join(base, member))
		info, err := os.Stat(filepath.Join(root, filepath.FromSlash(name)))
		if err != nil {
			t.Fatal(err)
		}
		if info.IsDir() {
			name += "/**"
		}
		want = append(want, name)
	}
	for _, name := range want {
		if !slices.Contains(workflow.On.Push.Paths, name) {
			t.Errorf("prebuilt-deps.yml on.push.paths lacks %q", name)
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
		// A change to the shared crate must invalidate the rules key too.
		order := filepath.Join(checkout, "runtime/versiongraph/rust/order-keys/src/lib.rs")
		if err := os.WriteFile(order, []byte("pub fn keys() { todo!() }"), 0o644); err != nil {
			t.Fatal(err)
		}
		if changed, ok := rulesPrebuiltKey(checkout); !ok || changed == got || changed != scriptKey(t, copied) {
			t.Errorf("changing the order keys gave %q, %v after %q", changed, ok, got)
		}
		// Both readers must follow this checkout's list, even when the
		// checkout that built the generator uses a different one.
		if err := os.WriteFile(filepath.Join(checkout, rulesSourcesFile), []byte("rules/README.md\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		changed, ok := rulesPrebuiltKey(checkout)
		if !ok || changed == got || changed != scriptKey(t, copied) {
			t.Errorf("changing the source list gave %q, %v after %q", changed, ok, got)
		}
	})
}

func TestRulesPrebuiltKeyRequiresSourceList(t *testing.T) {
	checkout := t.TempDir()
	writeRulesCheckout(t, checkout)
	file := filepath.Join(checkout, rulesSourcesFile)
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	if _, ok := rulesPrebuiltKey(checkout); ok {
		t.Fatal("missing source list produced a key")
	}
	for _, text := range []string{"# empty\n", "@checkout\n", "@checkout\n../outside\n", "../outside\n", "/absolute\n", "rules/*\n"} {
		if err := os.WriteFile(file, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, ok := rulesPrebuiltKey(checkout); ok {
			t.Errorf("invalid source list %q produced a key", text)
		}
	}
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
	var workspace TypeScriptWorkspace
	got := workspace.rulesPrebuilt(checkout)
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
	if workspace.rulesPrebuilt(checkout) != got {
		t.Error("recomputed pin within a build")
	}
	var next TypeScriptWorkspace
	if got := next.rulesPrebuilt(checkout); got != nil {
		t.Errorf("a pin its sources moved past pins %+v", got)
	}
	// The rules engine also compiles the schema runtime's shared vocabulary.
	key, _ = rulesPrebuiltKey(checkout)
	pin(t, "rules_key="+key+"\nrules_manifest_sha256="+digest+"\n")
	if err := os.WriteFile(filepath.Join(checkout, "runtime/schema/rust/src/richtext_core/vocab.rs"), []byte("pub const VERSION: i64 = 2;\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := pinnedRulesPrebuilt(checkout); got != nil {
		t.Errorf("an edit to the shared vocabulary kept pin %+v", got)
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
