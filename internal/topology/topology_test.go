package topology_test

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/imports"
	"github.com/parable-work/superschematic/internal/topology"
	ir "github.com/parable-work/superschematic/ir"
)

func TestBuildAndRoundTrip(t *testing.T) {
	doc, err := topology.Build(topology.Input{
		SchemasRoot: "schemas",
		Naming: naming.Naming{
			NpmScope: "@example",
			Imports: map[string]naming.ImportConfig{
				"compute": {OCI: "oci://registry.example.com/schemas/compute", Tag: "v0.4.2"},
				"runner":  {Git: "https://github.com/example/runner.git", Rev: "abc123", Schemas: "schemas"},
			},
		},
		LockFile: &imports.LockFile{
			Version: imports.LockVersion,
			Imports: map[string]imports.LockEntry{
				"compute": {
					Kind:          "oci",
					Source:        "oci://registry.example.com/schemas/compute",
					Tag:           "v0.4.2",
					Digest:        "sha256:1111111111111111111111111111111111111111111111111111111111111111",
					ContentSHA256: "sha256:2222222222222222222222222222222222222222222222222222222222222222",
				},
			},
		},
		ResolvedImports: map[string]*imports.ResolvedImport{
			"compute": {
				Alias: "compute",
				Bundle: &imports.Bundle{
					Version: imports.BundleVersion,
					Source: imports.BundleSource{
						Repo: "https://github.com/example/compute",
						Tag:  "v0.4.2",
						Rev:  "deadbeef",
					},
				},
			},
		},
		Tasks: []topology.TaskFile{
			{Service: "repo-tasks", Install: "ci/tasks.json"},
		},
		Exports: []topology.ExportedItem{
			{Name: "web-api", Kind: "API"},
			{Name: "web-db", Kind: "DB"},
		},
		Stacks: []*ir.Stack{
			{
				Name: "web-stack",
				Deploy: []ir.ServiceRef{
					{Name: "web-api", Kind: ir.SchemaKindAPI},
					{Name: "compute-api", Kind: ir.SchemaKindAPI, Import: "compute"},
				},
				Expose: []ir.DeployableRef{
					{Service: &ir.ServiceRef{Name: "web-api", Kind: ir.SchemaKindAPI}},
				},
				Environments: []*ir.Environment{
					{Name: "Dev", Target: "local"},
					{
						Name:   "Staging",
						Target: "gke",
						Domain: "staging.example.com",
						Uses: map[string]*ir.StackUse{
							"shared": {
								Stack:       "shared-stack",
								Environment: "Staging",
								Services: []ir.ServiceRef{
									{Name: "runner-api", Kind: ir.SchemaKindAPI, Import: "runner"},
								},
							},
						},
					},
					{
						Name:       "Preview",
						Extends:    "Staging",
						Parameters: []string{"pr"},
					},
					{
						Name:    "Production",
						Extends: "Staging",
						Domain:  "app.example.com",
					},
				},
			},
		},
	})
	require.NoError(t, err)

	// Imports are sorted by alias and enriched from lockfile + resolved bundle.
	require.Len(t, doc.Imports, 2)
	assert.Equal(t, "compute", doc.Imports[0].Alias)
	assert.Equal(t, "https://github.com/example/compute", doc.Imports[0].Repo)
	assert.Equal(t, "v0.4.2", doc.Imports[0].Tag)
	assert.Equal(t, "deadbeef", doc.Imports[0].Rev)
	assert.Equal(t, "sha256:1111111111111111111111111111111111111111111111111111111111111111", doc.Imports[0].Digest)
	assert.Equal(t, "runner", doc.Imports[1].Alias)
	assert.Equal(t, "git", doc.Imports[1].Kind)

	// Environments preserve declaration order and inherit target/domain/uses.
	require.Len(t, doc.Stacks, 1)
	st := doc.Stacks[0]
	assert.Equal(t, []string{"compute", "runner"}, st.Imports)
	require.Len(t, st.Environments, 4)

	assert.Equal(t, "Dev", st.Environments[0].Name)
	assert.True(t, st.Environments[0].Local)
	assert.Equal(t, "local", st.Environments[0].Target)

	assert.Equal(t, "Preview", st.Environments[2].Name)
	assert.Equal(t, "gke", st.Environments[2].Target)
	assert.Equal(t, "staging.example.com", st.Environments[2].Domain)
	assert.Equal(t, []string{"pr"}, st.Environments[2].Parameters)
	assert.Equal(t, []string{"compute", "runner"}, st.Environments[2].Imports)
	require.Len(t, st.Environments[2].Uses, 1)
	assert.Equal(t, "shared-stack", st.Environments[2].Uses[0].Stack)

	assert.Equal(t, "Production", st.Environments[3].Name)
	assert.Equal(t, "gke", st.Environments[3].Target)
	assert.Equal(t, "app.example.com", st.Environments[3].Domain)

	// Canonical round-trip stability.
	raw, err := topology.Marshal(doc)
	require.NoError(t, err)
	parsed, err := topology.Unmarshal(raw)
	require.NoError(t, err)
	again, err := topology.Marshal(parsed)
	require.NoError(t, err)
	assert.True(t, bytes.Equal(raw, again))
}

func TestBuildDetectsExtendsCycle(t *testing.T) {
	_, err := topology.Build(topology.Input{
		Stacks: []*ir.Stack{
			{
				Name: "broken-stack",
				Environments: []*ir.Environment{
					{Name: "A", Extends: "B"},
					{Name: "B", Extends: "A"},
				},
			},
		},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "extends cycle")
}
