package tsgen

import (
	"fmt"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/graphdesc"
	"github.com/parable-work/superschematic/internal/generator/naming"
	ir "github.com/parable-work/superschematic/ir"
)

// VersionGraphInfo is one version graph's typed facade (D19),
// versiongraph/<name>.ts: its descriptor and a <Name>Graph over the
// TypeScript engine (Naming.VersionGraphNpmPackage), which turns typed edits
// into canonical rows and the rows the engine returns into typed trees.
type VersionGraphInfo struct {
	Name     string // PascalCase graph name, e.g. "Recipe"
	FileName string // snake_case graph name, e.g. "recipe"

	// Descriptor is the graph descriptor JSON the engine and its Postgres
	// adapter read, written as the object literal it also is.
	Descriptor    string
	SchemaEpoch   int64
	SnapshotEvery int64

	// ImportPermission is the DB service's outputs.sql.importPermission
	// (#1043): the permission a save, a commit or a merge that names its
	// time needs, which the facade hands its engine. Empty for none, and
	// the facade then carries none: no write takes a time.
	ImportPermission string

	Kinds []VersionGraphKindInfo

	// Ordered is the type of the members arrange takes, those whose order
	// is a string key (D137): a union of their names as literals, or never.
	Ordered string
}

// VersionGraphKindInfo describes one kind of a typed version graph.
type VersionGraphKindInfo = graphdesc.FacadeKind

// VersionGraphColumnInfo pairs a canonical column with its typed field.
type VersionGraphColumnInfo = graphdesc.FacadeColumn

// versionGraphs builds the facade of every graph schema declares, each with
// importPermission, the DB service's, as its import permission.
func versionGraphs(schema *ir.Schema, importPermission string) ([]VersionGraphInfo, error) {
	described, err := graphdesc.Graphs(schema)
	if err != nil {
		return nil, err
	}
	graphs := make([]VersionGraphInfo, 0, len(described))
	for _, g := range described {
		descriptor, err := g.Descriptor.JSON()
		if err != nil {
			return nil, err
		}
		vg := VersionGraphInfo{
			Name:          g.Name,
			FileName:      g.FileName,
			Descriptor:    strings.TrimSuffix(string(descriptor), "\n"),
			SchemaEpoch:   g.Root.VersionGraph.SchemaEpoch,
			SnapshotEvery: g.Root.VersionGraph.SnapshotInterval(),

			ImportPermission: importPermission,
		}
		var ordered []string
		for i, member := range g.Members {
			kind, err := g.FacadeKind(schema, i, codegen.LowerFirst(member.Type.Name), graphdesc.VersionColumn)
			if err != nil {
				return nil, fmt.Errorf("tsgen: version graph %s: %w", g.Name, err)
			}
			vg.Kinds = append(vg.Kinds, kind)
			if g.Descriptor.Kinds[i].OrderIsKey() {
				ordered = append(ordered, "'"+kind.Member+"'")
			}
		}
		vg.Ordered = "never"
		if len(ordered) > 0 {
			vg.Ordered = strings.Join(ordered, " | ")
		}
		graphs = append(graphs, vg)
	}
	return graphs, nil
}

// SetVersionGraphLibSpec computes the package.json dependency spec for the
// version-graph runtime's npm package (Naming.VersionGraphNpmPackage) as a
// file: path relative to outputDir, from [paths] versiongraph_typescript.
// An unset path leaves the spec empty so package.json names the published
// version instead. A package whose schema declares no graph has no such
// dependency.
func SetVersionGraphLibSpec(output *ModuleOutput, paths naming.LocalPaths, outputDir string) error {
	rel, err := naming.PhysicalRelPath(outputDir, paths.VersionGraphTypeScript)
	if err != nil {
		return fmt.Errorf("version-graph package path: %w", err)
	}
	output.VersionGraphLibSpec = ""
	if rel != "" {
		output.VersionGraphLibSpec = "file:" + rel
	}
	return nil
}
