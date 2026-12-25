package sdkgen

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/stretchr/testify/require"
)

// plTsShareSDK generates fixture-api's SDK, one of whose endpoints a share
// link alone reaches when open is set.
func plTsShareSDK(t *testing.T, open bool) (*SDKOutput, *apigen.APIOutput) {
	t.Helper()
	_, apiOutput, parseable := loadFixtureAPI(t)
	for i := range apiOutput.Endpoints {
		if op := apiOutput.Endpoints[i].Operation; op != nil {
			op.OpenToLinks = open
			break
		}
	}
	sdkOutput, err := Generate(apiOutput, parseable, codegen.FixedClock(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)))
	require.NoError(t, err)
	return sdkOutput, apiOutput
}

// TestPlTsShareLinkOption runs test_share_link.js on the HttpClient of an API
// with share links (#1360): config.shareLink is sent on every call, with a
// credential and without one. The SDK of an API with none has no option.
func TestPlTsShareLinkOption(t *testing.T) {
	bunPath, err := exec.LookPath("bun")
	if err != nil {
		requireOrSkipTSTooling(t, fmt.Sprintf("bun is required for the TypeScript share link test: %v", err))
	}
	_, currentFile, _, ok := runtime.Caller(0)
	require.True(t, ok, "resolve current test file path")
	clock := codegen.FixedClock(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))
	for _, open := range []bool{true, false} {
		sdkOutput, apiOutput := plTsShareSDK(t, open)
		require.Equal(t, open, sdkOutput.HasShareLinks)
		sdkDir := filepath.Join(t.TempDir(), "sdk")
		require.NoError(t, WriteSDKWithTools(sdkOutput, apiOutput, sdkDir, clock))
		if !open {
			for _, file := range []string{"client.ts", "types.ts"} {
				source, err := os.ReadFile(filepath.Join(sdkDir, file))
				require.NoError(t, err)
				require.NotContains(t, string(source), "shareLink")
			}
			continue
		}
		cmd := exec.Command(bunPath, "test", filepath.Join(filepath.Dir(currentFile), "test_share_link.js"))
		cmd.Env = append(os.Environ(), "SDK_DIR="+sdkDir)
		output, err := cmd.CombinedOutput()
		require.NoErrorf(t, err, "TypeScript share link test failed:\n%s", string(output))
	}
}
