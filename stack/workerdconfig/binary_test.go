package workerdconfig_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/stack/workerdconfig"
)

func TestFindBinary(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)
	t.Setenv(workerdconfig.BinaryEnv, "")
	install := func(dir string) string {
		t.Helper()
		file := filepath.Join(dir, "node_modules", ".bin", "workerd")
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, nil, 0o755); err != nil {
			t.Fatal(err)
		}
		return file
	}
	project := filepath.Join(root, "project")
	stack := filepath.Join(project, "schemas", "services", "shop")
	output := filepath.Join(root, "output")
	var onPath string
	lookup := func(name string) (string, error) {
		if name != "workerd" {
			t.Fatalf("unexpected lookup %s", name)
		}
		if onPath == "" {
			return "", os.ErrNotExist
		}
		return onPath, nil
	}
	check := func(want string) {
		t.Helper()
		found, err := workerdconfig.FindBinary(lookup, "", stack, filepath.Join(output, "dist"))
		if err != nil || found != want {
			t.Fatalf("FindBinary = %q, %v, want %q", found, err, want)
		}
	}

	// Search every npm root before considering a checkout's test binary.
	check(install(filepath.Join(project, "runtime", "http", "typescript", "test", "workerd")))
	check(install(output))
	check(install(project))
	check(install(stack))
	onPath = filepath.Join(root, "path", "workerd")
	check(onPath)
	override := install(filepath.Join(root, "override"))
	t.Setenv(workerdconfig.BinaryEnv, "  ./override/node_modules/.bin/workerd ")
	check(override)
	// An explicit but unusable override must never silently select another binary.
	for _, invalid := range []string{"missing", project} {
		t.Setenv(workerdconfig.BinaryEnv, invalid)
		if got, err := workerdconfig.FindBinary(lookup, project); got != "" || err == nil || !strings.Contains(err.Error(), workerdconfig.BinaryEnv) {
			t.Errorf("invalid override %q gave %q, %v", invalid, got, err)
		}
	}
}
