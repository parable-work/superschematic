package pygen

import (
	"fmt"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/graphdesc"
	"github.com/parable-work/superschematic/internal/generator/naming"
	ir "github.com/parable-work/superschematic/ir"
)

// VersionGraphInfo is one version graph's typed facade (D19),
// <module>/versiongraph_<name>.py: its descriptor and a <Name>Graph over the
// Python engine (Naming.VersionGraphPythonModule), which turns typed edits
// into canonical rows through the models' JSON and the rows the engine
// returns into typed trees.
type VersionGraphInfo struct {
	Name     string // PascalCase graph name, e.g. "Recipe"
	FileName string // snake_case graph name, e.g. "recipe"
	// ConstPrefix prefixes the facade's constants, e.g. "RECIPE".
	ConstPrefix string

	// Descriptor is the graph descriptor JSON the engine and its Postgres
	// adapter read, as a Python string literal.
	Descriptor    string
	SchemaEpoch   int64
	SnapshotEvery int64

	// ImportPermission is the DB service's outputs.sql.importPermission
	// (#1043), as a Python string literal: the permission a save, a commit
	// or a merge that names its time needs, which the facade hands its
	// engine. Empty for none, and the facade then carries none: no write
	// takes a time.
	ImportPermission string

	Kinds []VersionGraphKindInfo
}

// VersionGraphKindInfo describes one kind of a typed version graph.
type VersionGraphKindInfo = graphdesc.FacadeKind

// VersionGraphColumnInfo pairs a canonical column with its typed field.
type VersionGraphColumnInfo = graphdesc.FacadeColumn

// versionGraphs builds the facade of every graph schema declares, each with
// importPermission, the DB service's, as its import permission. Without
// versionField (python.version_field = "off") the models hold no row
// version, so no field takes the version column.
func versionGraphs(schema *ir.Schema, versionField bool, importPermission string) ([]VersionGraphInfo, error) {
	described, err := graphdesc.Graphs(schema)
	if err != nil {
		return nil, err
	}
	versionName := ""
	if versionField {
		versionName = graphdesc.VersionColumn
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
			ConstPrefix:   strings.ToUpper(g.FileName),
			Descriptor:    pyTripleQuoted(strings.TrimSuffix(string(descriptor), "\n")),
			SchemaEpoch:   g.Root.VersionGraph.SchemaEpoch,
			SnapshotEvery: g.Root.VersionGraph.SnapshotInterval(),
		}
		if importPermission != "" {
			vg.ImportPermission = pythonQuote(importPermission)
		}
		members := map[string]string{}
		for i, member := range g.Members {
			kind, err := g.FacadeKind(schema, i, kindMember(member.Kind), versionName)
			if err != nil {
				return nil, fmt.Errorf("pygen: version graph %s: %w", g.Name, err)
			}
			if other, taken := members[kind.Member]; taken {
				return nil, fmt.Errorf("pygen: version graph %s: kinds %s and %s both name the attribute %s", g.Name, other, kind.Kind, kind.Member)
			}
			members[kind.Member] = kind.Kind
			vg.Kinds = append(vg.Kinds, kind)
		}
		graphs = append(graphs, vg)
	}
	return graphs, nil
}

// kindMember is the attribute of a graph's tree and edits that holds a
// kind: its name in snake case, with a trailing underscore where that is a
// Python keyword or one of the tree's own attributes.
func kindMember(kind string) string {
	member := codegen.ToSnakeCase(kind)
	if IsKeyword(member) || member == "content_hash" || member == "findings" {
		member += "_"
	}
	return member
}

// pyTripleQuoted writes s as a Python triple-quoted string literal whose
// value is s (pyTripleQuotedBody).
func pyTripleQuoted(s string) string {
	return `"""` + pyTripleQuotedBody(s) + `"""`
}

// pyTripleQuotedBody writes s for the inside of a Python triple-quoted
// string literal, so the literal's value is s: a backslash is escaped, and
// so is a quote that would end the literal, the third of a run or the last
// character; a control character other than a newline or a tab is written
// as its \xNN escape.
func pyTripleQuotedBody(s string) string {
	var b strings.Builder
	quotes := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '\\':
			b.WriteString(`\\`)
			quotes = 0
		case c == '"' && (quotes == 2 || i == len(s)-1):
			b.WriteString(`\"`)
			quotes = 0
		case c == '"':
			b.WriteByte(c)
			quotes++
		case (c < 0x20 && c != '\n' && c != '\t') || c == 0x7f:
			fmt.Fprintf(&b, `\x%02x`, c)
			quotes = 0
		default:
			b.WriteByte(c)
			quotes = 0
		}
	}
	return b.String()
}

// SetVersionGraphPath computes the uv path source for the version graph's
// Python package (Naming.VersionGraphPyPIDist) relative to outputDir, from
// [paths] versiongraph_python. An unset path leaves it empty, and
// pyproject.toml names the dependency without a source, as it does the
// scalar library.
func SetVersionGraphPath(output *ModuleOutput, paths naming.LocalPaths, outputDir string) error {
	rel, err := naming.RelPath(outputDir, paths.VersionGraphPython)
	if err != nil {
		return fmt.Errorf("version graph Python package path: %w", err)
	}
	output.VersionGraphDepPath = rel
	return nil
}

// versionGraphFileName is the module of a graph's facade inside the
// package.
func versionGraphFileName(graph VersionGraphInfo) string {
	return "versiongraph_" + codegen.ToSnakeCase(graph.FileName) + ".py"
}
