package generator

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
)

// TestValuesSchemaWithoutEnvVars: deps-catalog declares no @envVars class,
// and its database edge derives a field. By default its API writes
// values-schema.json, which lists the derived field. Under
// values_schema_without_env_vars = "skip" it writes none, and a build over
// an earlier one removes the file that build wrote. Its config.go is the
// same under either value, and so is every file of deps-orders, which
// declares an @envVars class.
func TestValuesSchemaWithoutEnvVars(t *testing.T) {
	skip := naming.Default()
	skip.ValuesSchemaWithoutEnvVars = naming.ValuesSchemaSkip

	written, skipped := t.TempDir(), t.TempDir()
	buildDeps(t, written, "", naming.LocalPaths{})
	buildDepsNamed(t, skipped, "", naming.LocalPaths{}, skip)

	read := func(root, service, file string) (string, error) {
		data, err := os.ReadFile(filepath.Join(APIDir(root, service), file))
		return string(data), err
	}
	if _, err := read(written, "deps-catalog", "values-schema.json"); err != nil {
		t.Fatalf("by default deps-catalog writes values-schema.json: %v", err)
	}
	if _, err := read(skipped, "deps-catalog", "values-schema.json"); !errors.Is(err, os.ErrNotExist) {
		t.Errorf(`under "skip" deps-catalog has values-schema.json: %v`, err)
	}
	for _, file := range [][2]string{{"deps-catalog", "config.go"}, {"deps-orders", "config.go"}, {"deps-orders", "values-schema.json"}} {
		want, err := read(written, file[0], file[1])
		if err != nil {
			t.Fatal(err)
		}
		got, err := read(skipped, file[0], file[1])
		if err != nil {
			t.Fatalf(`under "skip" %s has no %s: %v`, file[0], file[1], err)
		}
		if got != want {
			t.Errorf(`%s/%s differs under "skip"`, file[0], file[1])
		}
	}

	// A build under "skip" over a default one removes the file.
	buildDepsNamed(t, written, "", naming.LocalPaths{}, skip)
	if _, err := read(written, "deps-catalog", "values-schema.json"); !errors.Is(err, os.ErrNotExist) {
		t.Errorf(`a build under "skip" left the earlier values-schema.json: %v`, err)
	}
	if _, err := read(written, "deps-orders", "values-schema.json"); err != nil {
		t.Errorf(`a build under "skip" removed deps-orders' values-schema.json: %v`, err)
	}
}
