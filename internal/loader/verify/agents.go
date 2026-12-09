package verify

import (
	"strconv"
	"strings"

	"github.com/parable-work/superschematic/internal/loader/agents"
	ir "github.com/parable-work/superschematic/ir"
)

// checkAgents checks a schema's agent orchestration classes (D158), once
// the agents expansion added their parts' fields.
//
// Each part is declared once: the requests part on a @queue class and
// every other on a table. The definitions are @versioned, since a run
// records the version it ran. A schema that declares any part declares
// them all. A field a class declares under a name its part's fields use
// keeps the part's scalar, but for the runs' status, which may be the
// Workflow that Lease and Retries move (D104). The orchestration runs on
// Postgres, SQLite and D1 in TypeScript (D189): its dispatcher enqueues in
// the ORM's dialect and claims over either, and its tokens are D156's
// grants, which the SQLite repositories serve (D182).
func checkAgents(schema *ir.Schema, in Input, r *Result) {
	if !schema.UsesAgents() {
		return
	}
	var first *ir.TypeDef
	for _, name := range sortedTypeNames(schema.Types) {
		if td := schema.Types[name]; td != nil && td.Agents != nil {
			first = td
			break
		}
	}
	if schema.Kind != ir.SchemaKindDB {
		r.errorf(first.Owner, "%s: the agent orchestration's tables are a DB service's, and %s is a %s service (D158)", first.Name, schema.Name, schema.Kind)
		return
	}
	parts := map[string]*ir.TypeDef{}
	for _, name := range sortedTypeNames(schema.Types) {
		td := schema.Types[name]
		if td == nil || td.Agents == nil {
			continue
		}
		decorator := `@agents("` + td.Agents.Part + `")`
		if other := parts[td.Agents.Part]; other != nil {
			r.errorf(td.Owner, "%s marks %s and %s; a schema has one", decorator, other.Name, td.Name)
			continue
		}
		parts[td.Agents.Part] = td
		queue := td.Agents.Part == ir.AgentRequests
		switch {
		case queue && td.Queue == nil:
			r.errorf(td.Owner, "%s on %s: the requests part is the dispatcher's queue; mark the class @queue() too", decorator, td.Name)
		case !queue && (td.Role != ir.RoleDBTable || td.Queue != nil):
			r.errorf(td.Owner, "%s on %s: the class is a table of the database, and no queue", decorator, td.Name)
		case td.Agents.Part == ir.AgentDefinitions && !td.Versioned:
			r.errorf(td.Owner, "%s on %s: agent definitions are @versioned, since a run records the version of the definition it ran; mark the class @versioned", decorator, td.Name)
		}
		checkAgentFields(td, decorator, r)
	}
	var missing []string
	for _, part := range ir.AgentParts {
		if parts[part] == nil {
			missing = append(missing, `@agents("`+part+`")`)
		}
	}
	if len(missing) > 0 {
		r.errorf(first.Owner, "%s uses the agent orchestration (D158), and declares no %s: the dispatcher reads and writes each; declare a class for each", schema.Name, strings.Join(missing, ", "))
	}
}

// checkAgentFields holds a field td declares under one of its part's names
// to the part's scalar and requiredness.
func checkAgentFields(td *ir.TypeDef, decorator string, r *Result) {
	expected := map[string]*ir.FieldDef{}
	fields, _ := agents.PartFields(td.Agents.Part)
	for _, fd := range fields {
		expected[fd.Name] = fd
	}
	for _, fd := range td.Fields {
		if fd == nil || fd.Origin == ir.OriginAgents || fd.Key {
			continue
		}
		want := expected[fd.Name]
		if want == nil {
			continue
		}
		if td.Agents.Part == ir.AgentRuns && fd.Name == "status" {
			continue
		}
		if td.Agents.Part == ir.AgentMemory && fd.Name == "slug" && (fd.TypeRef.Name == "string" || fd.TypeRef.Name == "Identity.Slug") && !fd.TypeRef.IsArray {
			continue
		}
		if td.Agents.Part == ir.AgentMemory && fd.Name == "body" && fd.TypeRef.Name == "string" && !fd.TypeRef.IsArray {
			if fd.ValidateMaxLength != nil && (*fd.ValidateMaxLength <= 0 || *fd.ValidateMaxLength > agents.DefaultMemoryColdMaxBytes) {
				r.errorf(td.Owner, "%s on %s: body maxLength (%d) must be between 1 and %d bytes", decorator, td.Name, *fd.ValidateMaxLength, agents.DefaultMemoryColdMaxBytes)
			}
			continue
		}
		if fd.TypeRef.Name != want.TypeRef.Name || fd.TypeRef.IsArray != want.TypeRef.IsArray {
			r.errorf(td.Owner, "%s on %s: %s is the orchestration's field, a %s; declare it as one or leave it to the build", decorator, td.Name, fd.Name, want.TypeRef.Name)
		}
	}
	if td.Agents.Part == ir.AgentDefinitions || td.Agents.Part == ir.AgentRuns {
		checkAgentExecutionDefaults(td, decorator, r)
	}
}

// checkAgentExecutionDefaults validates any schema-level default on
// executionMode / maxLifetimeSeconds (#930): unknown modes are refused and
// defaulting executionMode to remote-body without a positive default
// maxLifetimeSeconds is refused fail-closed.
func checkAgentExecutionDefaults(td *ir.TypeDef, decorator string, r *Result) {
	var modeDefault string
	var effortDefault string
	var pacingDefault string
	var maxLifetime *int64
	for _, fd := range td.Fields {
		if fd == nil {
			continue
		}
		if fd.Name == "executionMode" && fd.Default != nil && *fd.Default != "" {
			modeDefault = *fd.Default
		}
		if fd.Name == "effort" && fd.Default != nil && *fd.Default != "" {
			effortDefault = *fd.Default
		}
		if fd.Name == "pacing" && fd.Default != nil && *fd.Default != "" {
			pacingDefault = *fd.Default
		}
		if fd.Name == "maxLifetimeSeconds" && fd.Default != nil && *fd.Default != "" {
			n, err := strconv.ParseInt(*fd.Default, 10, 64)
			if err != nil {
				r.errorf(td.Owner, "%s on %s: maxLifetimeSeconds default %q is not an integer (#930)", decorator, td.Name, *fd.Default)
				return
			}
			maxLifetime = &n
		}
	}
	if modeDefault != "" {
		if err := ir.ValidateAgentExecutionConfig(modeDefault, maxLifetime); err != nil {
			r.errorf(td.Owner, "%s on %s: %v", decorator, td.Name, err)
		}
	}
	if td.Agents.Part == ir.AgentDefinitions {
		if effortDefault != "" {
			if err := ir.ValidateAgentEffort(effortDefault); err != nil {
				r.errorf(td.Owner, "%s on %s: %v", decorator, td.Name, err)
			}
		}
		if pacingDefault != "" {
			if err := ir.ValidateAgentPacing(pacingDefault); err != nil {
				r.errorf(td.Owner, "%s on %s: %v", decorator, td.Name, err)
			}
		}
	}
}
