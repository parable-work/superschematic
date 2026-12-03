package generator

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/loader"
)

// fixtureEnvPythonModule is the module directory of fixture-env-python's
// Python types package under the default naming.
const fixtureEnvPythonModule = "schemas_types_fixture_env_python"

// TestRunWritesThePythonEnvLoaderWithThePythonTypes: a build of
// fixture-env-python, an @envVars class and nothing else, writes config.py
// into its Python types package's module when outputs.types.python is on,
// records it as env-config-python and logs no "no loader" line; with the
// Python types off it writes no Python package and so no config.py.
func TestRunWritesThePythonEnvLoaderWithThePythonTypes(t *testing.T) {
	for _, python := range []bool{true, false} {
		schema, cfg, err := loader.LoadServiceWithConfig(filepath.Join(tsFixtures, "fixture-env-python"))
		if err != nil {
			t.Fatalf("LoadServiceWithConfig: %v", err)
		}
		if !python {
			cfg.Outputs = map[string]any{"types": map[string]any{LangPython: map[string]any{"enabled": false}}}
		}
		out := t.TempDir()
		var log bytes.Buffer
		result, err := Run(schema, cfg, Options{OutputRoot: out, Naming: naming.Default(), Log: &log})
		if err != nil {
			t.Fatalf("Run (python %t): %v", python, err)
		}
		moduleDir := filepath.Join(TypesDir(out, LangPython, "fixture-env-python"), fixtureEnvPythonModule)
		_, statErr := os.Stat(filepath.Join(moduleDir, "config.py"))
		if has := statErr == nil; has != python {
			t.Errorf("python types %t: %s/config.py exists = %t, want %t", python, moduleDir, has, python)
		}
		if python {
			if got := result.Outputs["env-config-python"]; got != moduleDir {
				t.Errorf("env-config-python output = %q, want %q (outputs %v)", got, moduleDir, result.Outputs)
			}
			if strings.Contains(log.String(), envLoaderSkippedLine) {
				t.Errorf("a run with the Python loader logs the no-loader line:\n%s", log.String())
			}
		} else {
			if got, ok := result.Outputs["env-config-python"]; ok {
				t.Errorf("a run without the Python types records env-config-python = %q", got)
			}
			if !strings.Contains(log.String(), envLoaderSkippedLine) {
				t.Errorf("a run with no loader in any language does not log why:\n%s", log.String())
			}
		}
	}
}

// pythonWithPydantic is a python3 that imports pydantic, which the generated
// package needs; the test skips without one, as pygen's runs of generated
// packages do.
func pythonWithPydantic(t *testing.T) string {
	t.Helper()
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not available")
	}
	if err := exec.Command(python, "-c", "import pydantic").Run(); err != nil {
		t.Skip("pydantic not available")
	}
	return python
}

// TestPythonEnvLoader generates fixture-env-python the way build does, so its
// @envVars class gets config.py in the Python types package, then runs
// testdata/python-env-loader/test_loader.py against it. That suite imports
// the loader as a service does and loads it against env maps: parsing,
// defaults, missing and invalid variables named in the error, number ranges
// and Validate rules, and secrets absent from every printed or serialized
// form.
func TestPythonEnvLoader(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping generated-package run in -short mode")
	}
	python := pythonWithPydantic(t)

	schema, cfg, err := loader.LoadServiceWithConfig(filepath.Join(tsFixtures, "fixture-env-python"))
	if err != nil {
		t.Fatalf("LoadServiceWithConfig: %v", err)
	}
	outputRoot := t.TempDir()
	result, err := Run(schema, cfg, Options{OutputRoot: outputRoot, Naming: naming.Default()})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	typesDir := TypesDir(outputRoot, LangPython, "fixture-env-python")
	moduleDir := filepath.Join(typesDir, fixtureEnvPythonModule)
	if result.Outputs["env-config-python"] != moduleDir {
		t.Fatalf("env-config-python output = %q, want %q (outputs %v)",
			result.Outputs["env-config-python"], moduleDir, result.Outputs)
	}

	suite, err := filepath.Abs(filepath.Join("testdata", "python-env-loader", "test_loader.py"))
	if err != nil {
		t.Fatalf("resolve loader suite: %v", err)
	}
	run := exec.Command(python, "-B", "-m", "unittest", "-v", "test_loader")
	run.Dir = filepath.Dir(suite)
	run.Env = append(os.Environ(), "PYTHONPATH="+typesDir, "PYTHONDONTWRITEBYTECODE=1")
	out, err := run.CombinedOutput()
	if err != nil {
		t.Fatalf("generated Python env loader failed its behaviour tests: %v\n%s", err, out)
	}
	t.Logf("%s", out)
}
