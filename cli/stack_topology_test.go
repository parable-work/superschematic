package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/parable-work/superschematic/internal/stackdeploy"
	"github.com/parable-work/superschematic/internal/topology"
	"github.com/parable-work/superschematic/stack/stacktest"
)

func TestStackServicesRoot(t *testing.T) {
	services := filepath.Dir(demoTree(t))
	t.Chdir(filepath.Dir(filepath.Dir(services)))
	for _, command := range []string{"cost", "topology"} {
		t.Run(command, func(t *testing.T) {
			run := func(root ...string) string {
				t.Helper()
				args := []string{"stack", command}
				if command == "cost" {
					args = append(args, "--json")
				}
				var out bytes.Buffer
				cmd := New(Config{}, &stacktest.Extension{})
				cmd.SetOut(&out)
				cmd.SetErr(&out)
				cmd.SetArgs(append(args, root...))
				require.NoError(t, cmd.Execute(), out.String())
				return out.String()
			}
			implicit := run()
			assert.Contains(t, implicit, "demo-stack")
			assert.JSONEq(t, implicit, run(services))
		})
	}
}

func TestStackTopologyCLI(t *testing.T) {
	stackDir := demoTree(t)
	servicesRoot := filepath.Dir(stackDir)
	repoRoot := filepath.Dir(filepath.Dir(servicesRoot))

	// Add a Tasks service to verify task file discovery in topology output.
	tasksDir := filepath.Join(servicesRoot, "demo-tasks")
	require.NoError(t, os.MkdirAll(filepath.Join(tasksDir, "src"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(tasksDir, "schema.config.yaml"), []byte(`name: demo-tasks
kind: Tasks
outputs:
  tasks:
    install: ci/tasks.json
`), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(tasksDir, "src", "tasks.schema.yaml"), []byte(`name: demo-tasks
kind: Tasks
`), 0o644))

	run := func(args ...string) (string, error) {
		buf := new(bytes.Buffer)
		cmd := New(Config{}, &stacktest.Extension{})
		cmd.SetOut(buf)
		cmd.SetErr(buf)
		cmd.SetArgs(args)
		err := cmd.Execute()
		return buf.String(), err
	}

	// 1. Emit to stdout and verify structure.
	out, err := run("stack", "topology", servicesRoot)
	require.NoError(t, err, out)

	doc, err := topology.Unmarshal([]byte(out))
	require.NoError(t, err)
	assert.Equal(t, topology.Version, doc.Version)
	assert.Equal(t, "schemas", doc.SchemasRoot)
	require.Len(t, doc.Tasks, 1)
	assert.Equal(t, "demo-tasks", doc.Tasks[0].Service)
	assert.Equal(t, "ci/tasks.json", doc.Tasks[0].Install)
	assert.Len(t, doc.Exports, 2) // demo-api, demo-db

	require.Len(t, doc.Stacks, 1)
	st := doc.Stacks[0]
	assert.Equal(t, "demo-stack", st.Name)
	require.Len(t, st.Environments, 3)
	// Data-form YAML environments without explicit order are sorted by name: Dev, Preview, Staging.
	assert.Equal(t, "Dev", st.Environments[0].Name)
	assert.True(t, st.Environments[0].Local)
	assert.Equal(t, "Preview", st.Environments[1].Name)
	assert.Equal(t, "fake", st.Environments[1].Target)
	assert.Equal(t, []string{"pr"}, st.Environments[1].Parameters)
	assert.Equal(t, "Staging", st.Environments[2].Name)
	assert.Equal(t, "fake", st.Environments[2].Target)

	// 2. --check fails when target file is missing.
	outPath := filepath.Join(repoRoot, "ci", "stacks.json")
	_, err = run("stack", "topology", servicesRoot, "--out", outPath, "--check")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "missing")

	// 3. --out writes atomically, then --check passes.
	_, err = run("stack", "topology", servicesRoot, "--out", outPath)
	require.NoError(t, err)
	_, err = run("stack", "topology", servicesRoot, "--out", outPath, "--check")
	require.NoError(t, err)

	// 4. --check fails with differing line when file drifts.
	require.NoError(t, os.WriteFile(outPath, []byte("{\"version\": 1}\n"), 0o644))
	_, err = run("stack", "topology", servicesRoot, "--out", outPath, "--check")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "out of date")
}

func TestStackStatusCLI(t *testing.T) {
	stackDir := demoTree(t)
	ext := &stacktest.Extension{}

	run := func(args ...string) (string, error) {
		buf := new(bytes.Buffer)
		cmd := New(Config{}, ext)
		cmd.SetOut(buf)
		cmd.SetErr(buf)
		cmd.SetArgs(args)
		err := cmd.Execute()
		return buf.String(), err
	}

	// Undeployed JSON status.
	out, err := run("stack", "status", "Staging", "--stack", stackDir, "--format", "json")
	require.NoError(t, err, out)
	var before stackdeploy.StatusResult
	require.NoError(t, json.Unmarshal([]byte(out), &before))
	assert.False(t, before.Deployed)
	assert.Equal(t, "demo-stack", before.Stack)
	assert.Equal(t, "Staging", before.Environment)

	// Set required secret and deploy with explicit provenance flags.
	secretFile := filepath.Join(t.TempDir(), "secret")
	require.NoError(t, os.WriteFile(secretFile, []byte("super-secret\n"), 0o600))
	_, err = run("stack", "secrets", "set", "Staging", "DemoConfig.API_KEY", "--stack", stackDir, "--value-file", secretFile)
	require.NoError(t, err)

	imgFlag := demoImage(1)
	img := strings.TrimPrefix(imgFlag, "demo-api=")
	deployOut, err := run(
		"stack", "deploy", "Staging",
		"--stack", stackDir,
		"--no-build",
		"--image", imgFlag,
		"--repo", "https://github.com/example/demo",
		"--commit", "1111111111111111111111111111111111111111",
		"--release-version", "v2.0.0-rc.1",
	)
	require.NoError(t, err, deployOut)

	// Deployed JSON status carries provenance and images.
	statusOut, err := run("stack", "status", "Staging", "--stack", stackDir, "--format", "json")
	require.NoError(t, err, statusOut)
	var after stackdeploy.StatusResult
	require.NoError(t, json.Unmarshal([]byte(statusOut), &after))
	assert.True(t, after.Deployed)
	assert.Equal(t, stackdeploy.StatusDeployed, after.Status)
	require.NotNil(t, after.Provenance)
	assert.Equal(t, "v2.0.0-rc.1", after.Provenance.Version)
	assert.Equal(t, "1111111111111111111111111111111111111111", after.Provenance.Commit)
	assert.Equal(t, "https://github.com/example/demo", after.Provenance.Repo)
	assert.Equal(t, img, after.Images["demo-api"])

	// Text format also renders cleanly.
	textOut, err := run("stack", "status", "Staging", "--stack", stackDir)
	require.NoError(t, err, textOut)
	assert.Contains(t, textOut, "State: deployed")
	assert.Contains(t, textOut, "version: v2.0.0-rc.1")
}

func TestStackTopologyWithCrossRepoImports(t *testing.T) {
	// Export a minimal upstream bundle into a local path, then import it from a
	// downstream consumer repo's stack and verify stack topology captures full
	// cross-repo lineage.
	upstreamStackDir := demoTree(t)
	upstreamServices := filepath.Dir(upstreamStackDir)
	bundleDir := filepath.Join(t.TempDir(), "upstream-bundle")

	run := func(args ...string) (string, error) {
		buf := new(bytes.Buffer)
		cmd := New(Config{}, &stacktest.Extension{})
		cmd.SetOut(buf)
		cmd.SetErr(buf)
		cmd.SetArgs(args)
		err := cmd.Execute()
		return buf.String(), err
	}

	out, err := run(
		"export", upstreamServices,
		"--out", bundleDir,
		"--repo", "https://github.com/example/upstream-svc",
		"--rev", "abcdef0123456789",
		"--tag", "v0.4.2",
	)
	require.NoError(t, err, out)

	consumerRoot := t.TempDir()
	schemasRoot := filepath.Join(consumerRoot, "schemas")
	servicesRoot := filepath.Join(schemasRoot, "services")
	stackDir := filepath.Join(servicesRoot, "platform-stack")
	require.NoError(t, os.MkdirAll(filepath.Join(stackDir, "src"), 0o755))

	relBundle, err := filepath.Rel(schemasRoot, bundleDir)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(schemasRoot, "superschematic.toml"), []byte(
		"npm_scope = \"@platform\"\n\n[imports.upstream]\npath = \""+filepath.ToSlash(relBundle)+"\"\n",
	), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(stackDir, "schema.config.yaml"), []byte(
		"name: platform-stack\nkind: Stack\noutputs: {}\n",
	), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(stackDir, "src", "stack.schema.yaml"), []byte(`kind: Stack
types:
  Platform:
    name: Platform
    role: EmbeddedStruct
    stack:
      deploy:
        - { name: demo-api, kind: API, import: upstream }
  Staging:
    name: Staging
    role: EmbeddedStruct
    environment:
      target: fake
      values: { project: acme-staging, region: us-east1 }
  Production:
    name: Production
    role: EmbeddedStruct
    extends: Staging
    rawHeritage: { extends: Staging }
    environment:
      domain: prod.example.com
`), 0o644))

	syncOut, err := run("import", "sync", schemasRoot)
	require.NoError(t, err, syncOut)

	topoOut, err := run("stack", "topology", servicesRoot)
	require.NoError(t, err, topoOut)

	doc, err := topology.Unmarshal([]byte(topoOut))
	require.NoError(t, err)
	require.Len(t, doc.Imports, 1)
	assert.Equal(t, "upstream", doc.Imports[0].Alias)
	assert.Equal(t, "https://github.com/example/upstream-svc", doc.Imports[0].Repo)
	assert.Equal(t, "v0.4.2", doc.Imports[0].Tag)
	assert.Equal(t, "abcdef0123456789", doc.Imports[0].Rev)
	assert.NotEmpty(t, doc.Imports[0].ContentSHA256)

	require.Len(t, doc.Stacks, 1)
	assert.Equal(t, "platform-stack", doc.Stacks[0].Name)
	assert.Equal(t, []string{"upstream"}, doc.Stacks[0].Imports)
	require.Len(t, doc.Stacks[0].Deploy, 1)
	assert.Equal(t, "upstream", doc.Stacks[0].Deploy[0].Import)
	assert.Equal(t, "demo-api", doc.Stacks[0].Deploy[0].Name)
	require.Len(t, doc.Stacks[0].Environments, 2)
	assert.Equal(t, "Production", doc.Stacks[0].Environments[0].Name)
	assert.Equal(t, "fake", doc.Stacks[0].Environments[0].Target)
	assert.Equal(t, "prod.example.com", doc.Stacks[0].Environments[0].Domain)
	assert.Equal(t, []string{"upstream"}, doc.Stacks[0].Environments[0].Imports)
}
