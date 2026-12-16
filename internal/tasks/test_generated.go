package tasks

import (
	"path"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/tasks"
)

// GeneratedRead identifies a JSON import or an asset glob supplied to a
// test task. ChangedInputs includes edits to upstream tasks' inputs.
type GeneratedRead struct {
	Revision      string   `json:"revision"`
	Kind          string   `json:"kind"`
	Path          string   `json:"path"`
	Task          string   `json:"task"`
	Output        string   `json:"output"`
	ChangedInputs []string `json:"changedInputs,omitempty"`
}

type restoredOutput struct {
	task    string
	output  tasks.Output
	changed []string
}

type testOutputs []restoredOutput

// Only direct uses deliver files into the test workspace. Follow upstream
// edges to find inputs that could change those files, including deletions.
func testRestores(plan *tasks.Plan, file *tasks.File, root string, edited map[string][]string) testOutputs {
	for _, name := range plan.Order {
		if name == root {
			break
		}
		paths, inScope := edited[name]
		if !inScope {
			continue
		}
		for _, use := range plan.Tasks[name].Uses {
			paths = append(paths, edited[use.Task]...)
		}
		slices.Sort(paths)
		edited[name] = slices.Compact(paths)
	}
	var outputs testOutputs
	for _, use := range plan.Tasks[root].Uses {
		producer := plan.Tasks[use.Task]
		declaration := file.Tasks[use.Task]
		if producer.Family != "" || producer.SourceTask != "" {
			declaration.Outputs = producer.Outputs
		}
		if out, ok := findOutput(declaration, use.Output); ok && out.Kind == tasks.OutputPaths {
			outputs = append(outputs, restoredOutput{use.Task, out, edited[use.Task]})
		}
	}
	return outputs
}

// A JSON import needs the exact file. A literal asset glob reads a set,
// possibly empty. A directory covering its entire search area suffices.
// Another restore that can contribute any member defeats the proof.
func (outputs testOutputs) resolve(target string, glob bool) (GeneratedRead, bool) {
	read := GeneratedRead{Kind: "json", Path: target}
	if glob {
		read.Kind = "asset-glob"
	} else if !strings.HasSuffix(target, ".json") || hasMagic(target) {
		return GeneratedRead{}, false
	}
	for _, src := range outputs {
		mayWrite, covers := false, false
		for _, pattern := range src.output.Paths {
			if glob {
				dir := path.Dir(target)
				mayWrite = mayWrite || MayWriteUnder(pattern, dir)
				covers = covers || (!hasMagic(pattern) && Covers(pattern, dir))
			} else {
				mayWrite = mayWrite || Covers(pattern, target)
				covers = covers || pattern == target
			}
		}
		if !mayWrite {
			continue
		}
		if !covers || read.Task != "" || src.output.OutputKeyBy() != tasks.OutputKeyByContent {
			return GeneratedRead{}, false
		}
		read.Task, read.Output, read.ChangedInputs = src.task, src.output.Name, src.changed
	}
	return read, read.Task != ""
}

func (g *testGraph) readGenerated(reader string, edge GeneratedRead) {
	if g.generated == nil {
		g.generated = map[string]GeneratedRead{}
	}
	g.generated[edge.Path] = edge
	g.reads[reader] = append(g.reads[reader], edge.Path)
	// An input may also affect setup or a sibling output. Keep readers,
	// but never let this edge alone explain an untraced producer edit.
	if len(edge.ChangedInputs) > 0 {
		g.gaps[edge.Path] = "generated input changed"
	}
}
