package sdkgen

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/apigen/sessionauth"
	"github.com/parable-work/superschematic/internal/generator/tsgen"
	"github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
)

const timeoutsService = "fixture-timeouts-api"

// loadService loads a service of fixturesDir, its API and the names of its
// types that a response is parsed as.
func loadService(t *testing.T, service string) (*ir.Schema, *apigen.APIOutput, map[string]bool) {
	t.Helper()
	schema, err := loader.LoadService(filepath.Join(fixturesDir, service))
	if err != nil {
		t.Fatalf("load %s: %v", service, err)
	}
	apiOutput, err := apigen.Generate(schema, apigen.Options{Provider: sessionauth.Provider{}, SchemaName: service, Clock: nestedArraysClock})
	if err != nil {
		t.Fatalf("apigen.Generate: %v", err)
	}
	tsOutput, err := tsgen.Generate(schema, tsgen.Options{SchemaName: service, Clock: nestedArraysClock})
	if err != nil {
		t.Fatalf("tsgen.Generate: %v", err)
	}
	return schema, apiOutput, tsgen.ParseableTypeNames(tsOutput)
}

// TestTheSDKWaitsAsLongAsTheOperationWorks type-checks the TypeScript SDK of
// fixture-timeouts-api, whose operations have a @timeout of 10 seconds to ten
// minutes, then runs test_operation_timeouts.js. An attempt of a call takes
// at most SDKConfig.timeout, else five seconds more than the @timeout when
// that is more than 30, else 30 seconds.
func TestTheSDKWaitsAsLongAsTheOperationWorks(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping compile check in -short mode")
	}
	bunPath, err := exec.LookPath("bun")
	if err != nil {
		requireOrSkipTSTooling(t, fmt.Sprintf("bun not available: %v", err))
	}
	tempRoot, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("resolve temp dir: %v", err)
	}
	schema, apiOutput, parseable := loadService(t, timeoutsService)
	// The client of an API with signed-in callers refreshes a token and sends
	// the call again.
	apiOutput.HasAuth = true
	typesDir := writeTypesPackage(t, bunPath, schema, timeoutsService, tempRoot)
	sdkDir := filepath.Join(tempRoot, "sdk", "typescript", timeoutsService)
	writePagedSDK(t, apiOutput, parseable, sdkDir)
	if err := CompileSDK(sdkDir, typesDir); err != nil {
		t.Fatalf("generated SDK does not type-check: %v", err)
	}
	_, currentFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("resolve current test file path")
	}
	run := exec.Command(bunPath, "test", filepath.Join(filepath.Dir(currentFile), "test_operation_timeouts.js"))
	run.Env = append(os.Environ(), "SDK_DIR="+sdkDir)
	out, err := run.CombinedOutput()
	if err != nil {
		t.Fatalf("test_operation_timeouts.js failed: %v\n%s", err, out)
	}
	t.Logf("test_operation_timeouts.js:\n%s", out)
}

// TestEveryRequestCarriesTheTimeoutOfItsOperation gives each operation of
// APIs with uploads, downloads, streams, pages and argument bodies a @timeout
// of two minutes, and holds each request their methods send to carry it.
func TestEveryRequestCarriesTheTimeoutOfItsOperation(t *testing.T) {
	seconds := 120
	request := regexp.MustCompile(`this\.client\.(?:get|post|put|patch|delete)\w*<`)
	timeout := regexp.MustCompile(`, operationTimeout: 125000 }`)
	for _, service := range []string{"fixture-files-api", "fixture-stream-api", "fixture-paged-api", "fixture-nested-arrays-api"} {
		t.Run(service, func(t *testing.T) {
			_, apiOutput, parseable := loadService(t, service)
			for i := range apiOutput.Endpoints {
				apiOutput.Endpoints[i].Timeout = &seconds
			}
			dir := t.TempDir()
			writePagedSDK(t, apiOutput, parseable, dir)
			files, err := filepath.Glob(filepath.Join(dir, "namespaces", "*.ts"))
			if err != nil {
				t.Fatal(err)
			}
			requests, timeouts := 0, 0
			for _, file := range files {
				source, err := os.ReadFile(file)
				if err != nil {
					t.Fatal(err)
				}
				requests += len(request.FindAll(source, -1))
				timeouts += len(timeout.FindAll(source, -1))
			}
			if requests < len(apiOutput.Endpoints) || timeouts != requests {
				t.Errorf("%d of %d requests of %d operations carry their timeout", timeouts, requests, len(apiOutput.Endpoints))
			}
		})
	}
}
