package cli

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestParallelBuildSharedProfileOutput(t *testing.T) {
	_, services := prepareDepsServicesRoot(t)
	cmd := New(Config{})
	var log bytes.Buffer
	cmd.SetOut(&log)
	cmd.SetErr(&log)
	cmd.SetArgs([]string{"build-all", services, "--out", t.TempDir(), "--parallel", "--profile"})
	require.NoError(t, cmd.Execute())
	for _, service := range []string{"deps-cache", "deps-db", "deps-media"} {
		require.Contains(t, log.String(), "superschematic-profile service="+service+" phase=build.load ")
		require.Contains(t, log.String(), "OK: "+service+" (built)")
	}
	require.Contains(t, log.String(), "Profile summary")
}
