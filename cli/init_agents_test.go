package cli

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestInitAgentsPointsAtTheCheckoutsSkills: --agents writes AGENTS.md and a
// Claude Code skill beside the schemas root, whose paths exist.
func TestInitAgentsPointsAtTheCheckoutsSkills(t *testing.T) {
	project := t.TempDir()
	t.Chdir(project)
	args := []string{"init", "--agents", "--superschematic", repoCheckout(t), "--go-module-root", "example.com/notes", "--npm-scope", "@notes"}
	out, err := runCoreCmd(t, args...)
	require.NoError(t, err, out)
	assert.Contains(t, out, "Wrote for a coding agent:")

	path := regexp.MustCompile("`([^`]*/agent/skills/[^`]*)`")
	for _, name := range []string{"AGENTS.md", ".claude/skills/superschematic/SKILL.md"} {
		text := readFile(t, filepath.Join(project, name))
		found := path.FindAllStringSubmatch(text, -1)
		assert.Len(t, found, len(agentSkills), name)
		for _, m := range found {
			assert.FileExists(t, filepath.Join(project, filepath.FromSlash(m[1])))
		}
		assert.Contains(t, text, "superschematic check --strict schemas/services")
	}
	assert.True(t, strings.HasPrefix(readFile(t, filepath.Join(project, ".claude/skills/superschematic/SKILL.md")), "---\nname: superschematic\n"))
}

// TestInitAgentsReplacesNoFile: a project with an AGENTS.md of its own is
// refused, and nothing is written.
func TestInitAgentsReplacesNoFile(t *testing.T) {
	project := t.TempDir()
	t.Chdir(project)
	require.NoError(t, os.WriteFile("AGENTS.md", []byte("ours\n"), 0o644))
	_, err := runCoreCmd(t, "init", "--agents", "--superschematic", repoCheckout(t), "--go-module-root", "example.com/notes", "--npm-scope", "@notes")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "AGENTS.md exists")
	assert.NoDirExists(t, filepath.Join(project, "schemas"))
	assert.Equal(t, "ours\n", readFile(t, filepath.Join(project, "AGENTS.md")))
}

// TestAgentSkillsAreTheCheckouts: the skills init names are those the
// repository holds.
func TestAgentSkillsAreTheCheckouts(t *testing.T) {
	entries, err := os.ReadDir(filepath.Join(repoCheckout(t), "agent", "skills"))
	require.NoError(t, err)
	var held, named []string
	for _, e := range entries {
		held = append(held, e.Name())
	}
	for _, s := range agentSkills {
		named = append(named, s.name)
	}
	assert.ElementsMatch(t, held, named)
}
