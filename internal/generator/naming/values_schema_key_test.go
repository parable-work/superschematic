package naming

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestTheValuesSchemaKey: a file without the key, and a zero Naming filled
// by OrDefault, write values-schema.json for a service without @envVars;
// "skip" does not; "write" written out is the default; any other value
// fails the load, naming the key and its values. The repository's own
// naming file lists the key at its default.
func TestTheValuesSchemaKey(t *testing.T) {
	n, err := Parse([]byte("npm_scope = \"@x\"\n"), "test")
	if err != nil {
		t.Fatal(err)
	}
	for name, got := range map[string]Naming{"a parsed file": n, "a zero Naming": (Naming{}).OrDefault(), "Default()": Default()} {
		if got.ValuesSchemaWithoutEnvVars != ValuesSchemaWrite || !got.WritesValuesSchemaWithoutEnvVars() {
			t.Errorf("%s: values_schema_without_env_vars = %q; want %q", name, got.ValuesSchemaWithoutEnvVars, ValuesSchemaWrite)
		}
	}
	n, err = Parse([]byte("values_schema_without_env_vars = \"skip\"\n"), "test")
	if err != nil {
		t.Fatal(err)
	}
	if n.ValuesSchemaWithoutEnvVars != ValuesSchemaSkip || n.WritesValuesSchemaWithoutEnvVars() {
		t.Errorf("values_schema_without_env_vars = %q, WritesValuesSchemaWithoutEnvVars() %t; want skip and false", n.ValuesSchemaWithoutEnvVars, n.WritesValuesSchemaWithoutEnvVars())
	}
	n, err = Parse([]byte("values_schema_without_env_vars = \"write\"\n"), "test")
	if err != nil {
		t.Fatal(err)
	}
	if !n.WritesValuesSchemaWithoutEnvVars() {
		t.Error(`"write" written out does not write the file`)
	}
	for _, value := range []string{"off", "never", "Skip"} {
		_, err := Parse([]byte("values_schema_without_env_vars = \""+value+"\"\n"), "superschematic.toml")
		if want := `values_schema_without_env_vars is "` + value + `": use "write" or "skip"`; err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: err = %v, want it to hold %q", value, err, want)
		}
	}

	data, err := os.ReadFile(filepath.Join("..", "..", "..", FileName))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "\nvalues_schema_without_env_vars = \"write\"\n") {
		t.Errorf("%s does not list values_schema_without_env_vars at its default", FileName)
	}
}
