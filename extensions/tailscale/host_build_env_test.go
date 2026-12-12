package tailscale

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// A bun, go or cargo build on the deploy machine runs the project's code:
// it gets none of the credentials the stack command holds and a scratch
// home (childenv), while its toolchain's own home and the extra variables
// the caller names still reach it.
func TestRunLocalGivesBuildsNoCredentialAndAScratchHome(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake tools are shell scripts")
	}
	bin := t.TempDir()
	for _, tool := range []string{"bun", "go", "cargo"} {
		if err := os.WriteFile(filepath.Join(bin, tool), []byte("#!/bin/sh\nenv\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", "/creds/gcp.json")
	t.Setenv("CLOUDFLARE_API_TOKEN", "cf-token")
	t.Setenv("GOPATH", "/gopath")
	t.Setenv("CARGO_HOME", "/cargo-home")
	home, _ := os.UserHomeDir()

	for _, c := range []struct {
		tool  string
		extra []string
		want  map[string]string
	}{
		{"bun", []string{"NODE_ENV=production"}, map[string]string{"NODE_ENV": "production"}},
		{"go", []string{"CGO_ENABLED=0", "GOOS=linux"}, map[string]string{"GOOS": "linux", "CGO_ENABLED": "0", "GOPATH": "/gopath"}},
		{"cargo", nil, map[string]string{"CARGO_HOME": "/cargo-home"}},
	} {
		out, err := hostDeployer{}.runLocal(context.Background(), t.TempDir(), c.extra, c.tool, "build")
		if err != nil {
			t.Fatalf("%s: %v: %s", c.tool, err, out)
		}
		env := map[string]string{}
		for _, line := range strings.Split(string(out), "\n") {
			if k, v, ok := strings.Cut(line, "="); ok {
				env[k] = v
			}
		}
		for _, name := range []string{"GOOGLE_APPLICATION_CREDENTIALS", "CLOUDFLARE_API_TOKEN"} {
			if v, ok := env[name]; ok {
				t.Errorf("%s got %s=%s, a credential", c.tool, name, v)
			}
		}
		if env["HOME"] == "" || env["HOME"] == home {
			t.Errorf("%s's HOME is %q, want a scratch home", c.tool, env["HOME"])
		}
		for name, want := range c.want {
			if env[name] != want {
				t.Errorf("%s's %s is %q, want %q", c.tool, name, env[name], want)
			}
		}
	}
}
