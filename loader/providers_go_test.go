package loader

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestAProviderDirectoryHoldsAGoModule: a provider's directory holds a Go
// module when it has a go.mod, whose module path the loader reads (D184);
// a provider of Go alone declares itself in superschematic.json, and one
// with a package.json too declares one provider in both.
func TestAProviderDirectoryHoldsAGoModule(t *testing.T) {
	write := func(dir, name, text string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	const declaration = `{"name": "relay-c", "implements": "channel", "channelKind": "email", "config": {"URL": {}, "TOKEN": {"secret": true}}, "role": ["messages.relay"]}`

	goAlone := t.TempDir()
	write(goAlone, "superschematic.json", `{"provider": `+declaration+`}`)
	write(goAlone, "go.mod", "module example.com/providers/relay-c // the relay\n\ngo 1.27.3\n")
	p, err := readProvider(goAlone)
	if err != nil {
		t.Fatal(err)
	}
	if p.Name != "relay-c" || p.ChannelKind != "email" || p.Module != "example.com/providers/relay-c" || p.Package != "" || len(p.Operations) != 2 || p.Path != "" {
		t.Fatalf("a Go provider: %+v", p)
	}

	both := t.TempDir()
	write(both, "superschematic.json", `{"provider": `+declaration+`}`)
	write(both, "package.json", `{"name": "@example/relay-c", "superschematic": {"provider": `+declaration+`}}`)
	write(both, "go.mod", "module example.com/providers/relay-c\n")
	if p, err = readProvider(both); err != nil || p.Package != "@example/relay-c" || p.Module != "example.com/providers/relay-c" || p.ChannelKind != "email" {
		t.Fatalf("a package and a module: %+v, %v", p, err)
	}
	write(both, "package.json", `{"name": "@example/relay-c", "superschematic": {"provider": {"name": "relay-c", "implements": "channel", "channelKind": "sms", "config": {"URL": {}, "TOKEN": {"secret": true}}, "role": ["messages.relay"]}}}`)
	if _, err := readProvider(both); err == nil || !strings.Contains(err.Error(), "declare different providers") {
		t.Fatalf("channelKind mismatch between superschematic.json and package.json: %v", err)
	}
	write(both, "package.json", `{"name": "@example/relay-c", "superschematic": {"provider": {"name": "relay-c", "implements": "channel"}}}`)
	if _, err := readProvider(both); err == nil || !strings.Contains(err.Error(), "declare different providers") {
		t.Fatalf("two declarations that differ: %v", err)
	}

	typescript := t.TempDir()
	write(typescript, "package.json", `{"name": "@example/relay-c", "superschematic": {"provider": `+declaration+`}}`)
	if p, err = readProvider(typescript); err != nil || p.Module != "" {
		t.Fatalf("a provider of TypeScript alone: %+v, %v", p, err)
	}

	bad := t.TempDir()
	write(bad, "superschematic.json", `{"provider": {"name": "relay-c", "implements": "payments"}}`)
	if _, err := readProvider(bad); err == nil || !strings.Contains(err.Error(), "no runtime interface") {
		t.Fatalf("a declaration of no interface: %v", err)
	}
	write(bad, "superschematic.json", `{"provider": {"name": "relay-c", "implements": "sandbox", "channelKind": "email"}}`)
	if _, err := readProvider(bad); err == nil || !strings.Contains(err.Error(), "channelKind is only valid on a channel provider") {
		t.Fatalf("channelKind on non-channel in superschematic.json: %v", err)
	}
	write(bad, "superschematic.json", `{"provider": {"name": "relay-c", "implements": "channel", "channelKind": "inapp"}}`)
	if _, err := readProvider(bad); err == nil || !strings.Contains(err.Error(), "inapp is the built-in inbox") {
		t.Fatalf("channelKind inapp in superschematic.json: %v", err)
	}
	write(bad, "superschematic.json", `{"provider": `+declaration+`}`)
	write(bad, "go.mod", "go 1.27.3\n")
	if _, err := readProvider(bad); err == nil || !strings.Contains(err.Error(), "go.mod names no module") {
		t.Fatalf("a go.mod with no module: %v", err)
	}
}

// TestAProviderListedByItsGoModulePath (D184): a provider listed by its Go
// module path is the module the go command resolves in the service's
// directory, here a replace's directory, a Go server's alone, so its
// package and crate are not linked; a module whose directory's go.mod
// names another is refused.
func TestAProviderListedByItsGoModulePath(t *testing.T) {
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("the go command resolves a module path")
	}
	t.Setenv("GOWORK", "off")
	t.Setenv("GOFLAGS", "")
	t.Setenv("GOTOOLCHAIN", "local")
	write := func(path, text string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// The go command names a directory by its real path.
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const declaration = `{"name": "relay-c", "implements": "channel", "config": {"URL": {}}, "role": ["messages.relay"]}`
	const app = "module example.com/app\n\ngo 1.21\n\nrequire example.com/relays/relay-c v0.0.0\n\nreplace example.com/relays/relay-c => ./relays/relay-c\n"
	relay := filepath.Join(root, "relays", "relay-c")
	write(filepath.Join(relay, "superschematic.json"), `{"provider": `+declaration+`}`)
	write(filepath.Join(relay, "package.json"), `{"name": "@example/relay-c", "superschematic": {"provider": `+declaration+`}}`)
	write(filepath.Join(relay, "go.mod"), "module example.com/relays/relay-c\n\ngo 1.21\n")
	write(filepath.Join(root, "go.mod"), app)
	service := filepath.Join(root, "services", "notes-api")
	if err := os.MkdirAll(service, 0o755); err != nil {
		t.Fatal(err)
	}

	p, err := ReadListedProvider(service, "example.com/relays/relay-c")
	if err != nil {
		t.Fatal(err)
	}
	if p.Module != "example.com/relays/relay-c" || p.Dir != relay || p.ModuleVersion != "" || p.Path != "example.com/relays/relay-c" || p.Package != "" || p.Crate != "" || p.Npm != "" {
		t.Errorf("a module path a replace puts in a directory: %+v", p)
	}

	write(filepath.Join(relay, "go.mod"), "module example.com/relays/other\n\ngo 1.21\n")
	if _, err := ReadListedProvider(service, "example.com/relays/relay-c"); err == nil || !strings.Contains(err.Error(), "example.com/relays/other") {
		t.Errorf("a directory whose go.mod names another module: %v", err)
	}
}
