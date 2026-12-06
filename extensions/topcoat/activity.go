package topcoat

import (
	"maps"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/generator"
	ir "github.com/parable-work/superschematic/ir"
)

// activityModel holds the semantic Activity Feed UI generated in activity.rs
// for @agents("runs") detail pages (#943).
type activityModel struct {
	Feeds         []*activityFeed
	RecordImports []string
	Tables        []activityTableLabel
	Operations    []activityOpMeta
}

// Empty reports whether the crate has no agent run activity feeds.
func (m *activityModel) Empty() bool {
	return m == nil || len(m.Feeds) == 0
}

// activityFeed is one @agents("runs") detail page's semantic activity feed component.
type activityFeed struct {
	Ident  string
	Record string
}

// activityTableLabel maps a schema table name to its @display noun for activity projection.
type activityTableLabel struct {
	Name  string
	Label string
}

// activityOpMeta carries schema display metadata for an API operation handle.
type activityOpMeta struct {
	Handle   string
	Title    string
	Verb     string
	Table    string
	ReadOnly bool
}

// activityOf inspects out.Pages.Resources for detail pages over @agents("runs")
// records (marked @agents("runs"), sourced from one, or carrying transcript + status
// + agent/agentName) and wires an Activity Feed component into activity.rs (#943).
func activityOf(api *generator.RustAPI, schemas schemaSet, out *crate) *activityModel {
	if out.Pages == nil {
		return nil
	}
	recordByName := map[string]record{}
	for _, rec := range out.Records {
		recordByName[rec.Name] = rec
	}
	m := &activityModel{}
	recordImports := map[string]bool{}
	for _, r := range out.Pages.Resources {
		if r.Detail == nil {
			continue
		}
		retName := r.Detail.c.d.op.TypeRef.Name
		if !isAgentRunType(schemas, retName) {
			continue
		}
		rec, ok := recordByName[r.DetailRecord]
		if !ok {
			continue
		}
		fnName := r.Ident + "_activity_feed"
		r.ActivityFeedFn = fnName
		m.Feeds = append(m.Feeds, &activityFeed{
			Ident:  r.Ident,
			Record: rec.Name,
		})
		recordImports[rec.Name] = true
	}
	if m.Empty() {
		return nil
	}
	m.RecordImports = slices.Sorted(maps.Keys(recordImports))
	m.Tables = collectActivityTableLabels(schemas)
	m.Operations = collectActivityOpMeta(api, schemas)
	return m
}

// isAgentRunType reports whether typeName represents an @agents("runs") record:
// directly marked @agents("runs"), sourced via @source from one, or structurally
// carrying transcript + status + (agentName or agent).
func isAgentRunType(schemas schemaSet, typeName string) bool {
	td := schemas.objectType(typeName)
	if td == nil {
		return false
	}
	if td.Agents != nil && td.Agents.Part == ir.AgentRuns {
		return true
	}
	if srcName := sourceTypeName(td.Source); srcName != "" {
		if src := schemas.objectType(srcName); src != nil &&
			src.Agents != nil && src.Agents.Part == ir.AgentRuns {
			return true
		}
	}
	var hasTranscript, hasStatus, hasAgent bool
	for _, f := range td.Fields {
		switch f.Name {
		case "transcript":
			hasTranscript = true
		case "status":
			hasStatus = true
		case "agentName", "agent":
			hasAgent = true
		}
	}
	return hasTranscript && hasStatus && hasAgent
}

func collectActivityTableLabels(schemas schemaSet) []activityTableLabel {
	seen := map[string]string{}
	for _, s := range schemas {
		for name, td := range s.Types {
			if td == nil || td.Display == nil || td.Display.Noun == "" {
				continue
			}
			if _, ok := seen[name]; !ok {
				seen[name] = td.Display.Noun
			}
		}
	}
	var out []activityTableLabel
	for _, name := range slices.Sorted(maps.Keys(seen)) {
		out = append(out, activityTableLabel{Name: name, Label: seen[name]})
	}
	return out
}

func collectActivityOpMeta(api *generator.RustAPI, schemas schemaSet) []activityOpMeta {
	if api == nil {
		return nil
	}
	opReturnType := map[string]string{}
	for _, s := range schemas {
		for _, os := range s.OperationSets {
			for _, op := range os.Operations {
				if op != nil && op.TypeRef.Name != "" {
					opReturnType[os.Name+"."+op.Name] = op.TypeRef.Name
					if _, ok := opReturnType[op.Name]; !ok {
						opReturnType[op.Name] = op.TypeRef.Name
					}
				}
			}
		}
	}
	seen := map[string]activityOpMeta{}
	for _, e := range api.AllEndpoints() {
		handle := e.SnakeName()
		if handle == "" {
			continue
		}
		if _, exists := seen[handle]; exists {
			continue
		}
		meta := activityOpMeta{
			Handle:   handle,
			ReadOnly: strings.EqualFold(e.Method, "GET") || strings.EqualFold(e.Method, "HEAD"),
		}
		retName := opReturnType[e.Namespace+"."+e.Name]
		if retName == "" {
			retName = opReturnType[e.Name]
		}
		if td := schemas.objectType(retName); td != nil {
			if src := sourceTypeName(td.Source); src != "" {
				meta.Table = src
			} else {
				meta.Table = td.Name
			}
			if td.Display != nil && td.Display.Noun != "" {
				meta.Title = td.Display.Noun
			}
		}
		seen[handle] = meta
		if short := snakeWord(e.Name); short != "" && short != handle {
			if _, exists := seen[short]; !exists {
				shortMeta := meta
				shortMeta.Handle = short
				seen[short] = shortMeta
			}
		}
	}
	var outMeta []activityOpMeta
	for _, h := range slices.Sorted(maps.Keys(seen)) {
		outMeta = append(outMeta, seen[h])
	}
	return outMeta
}
