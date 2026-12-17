package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	inttasks "github.com/parable-work/superschematic/internal/tasks"
	"github.com/stretchr/testify/require"
)

func TestTasksTestImpactUsesCommittedFiles(t *testing.T) {
	root := prepareTasksRepo(t)
	writeTasksFiles(t, root, map[string]string{"web/a.ts": "export const a = 1", "web/a.test.ts": `import "./a"`, "web/b.test.ts": "export {}"})
	base := commitAll(t, root, "base")
	writeTasksFiles(t, root, map[string]string{"web/a.ts": "export const a = 2"})
	head := commitAll(t, root, "change")
	writeTasksFiles(t, root, map[string]string{"web/b.test.ts": `import "./a"`})
	inventory := filepath.Join(t.TempDir(), "tests.json")
	require.NoError(t, os.WriteFile(inventory, []byte(`["web/a.test.ts","web/b.test.ts"]`), 0600))
	args := []string{"tasks", "test-impact", base, head, "--kind", "vitest", "--dir", "web", "--repo", root, "--tests", inventory}
	out, errout, err := runTasksSplit(t, args...)
	require.NoError(t, err, errout)
	var report inttasks.TestImpact
	require.NoError(t, json.Unmarshal([]byte(out), &report))
	require.Equal(t, []string{"web/a.test.ts"}, report.Selected)
	for _, flags := range [][]string{{"--suite-dir", "web/unit"}, {"--input", "../untracked"}, {"--shards", "0"}, {"--kind", "unknown"}} {
		_, _, err := runTasksSplit(t, append(args, flags...)...)
		require.Error(t, err)
	}
	require.NoError(t, os.WriteFile(inventory, []byte(`["web/missing.ts"]`), 0600))
	_, _, err = runTasksSplit(t, args...)
	require.ErrorContains(t, err, "tracked")
}
