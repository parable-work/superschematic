package tailscale

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// A bun install or build on the deploy machine runs the project's code: it
// gets none of the credentials the stack command holds, and a scratch home
// (childenv), while the extra variables the caller names still reach it.
func TestRunLocalGivesBunNoCredentialAndAScratchHome(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake bun is a shell script")
	}
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "bun"), []byte("#!/bin/sh\nenv\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", "/creds/gcp.json")
	t.Setenv("TS_AUTHKEY_SECRET", "x")
	t.Setenv("CLOUDFLARE_API_TOKEN", "cf-token")
	home, _ := os.UserHomeDir()

	out, err := hostDeployer{}.runLocal(context.Background(), t.TempDir(), []string{"NODE_ENV=production"}, "bun", "install")
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	env := map[string]string{}
	for _, line := range strings.Split(string(out), "\n") {
		if k, v, ok := strings.Cut(line, "="); ok {
			env[k] = v
		}
	}
	for _, name := range []string{"GOOGLE_APPLICATION_CREDENTIALS", "TS_AUTHKEY_SECRET", "CLOUDFLARE_API_TOKEN"} {
		if v, ok := env[name]; ok {
			t.Errorf("bun got %s=%s, which it should not", name, v)
		}
	}
	if env["HOME"] == "" || env["HOME"] == home {
		t.Errorf("bun's HOME is %q, want a scratch home", env["HOME"])
	}
	if env["NODE_ENV"] != "production" {
		t.Errorf("bun's NODE_ENV is %q, want the caller's production", env["NODE_ENV"])
	}
}
