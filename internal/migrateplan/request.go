package migrateplan

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"

	"github.com/parable-work/superschematic/internal/loader/verify"
	"github.com/parable-work/superschematic/internal/sqlmigrate"
	"github.com/parable-work/superschematic/ir"
)

// RequestVersion is the version of the request and the response forms of
// `migrate plan --request`, which docs/src/content/docs/reference/cli.md
// specifies for a runtime library that runs the binary.
const RequestVersion = 1

// Request is a plan asked for from schema documents, as a runtime library
// sends it on the binary's stdin (`migrate plan --request -`): the new
// version as one DB service's documents, the model its database recorded,
// and the renames and allowed hazards a publish names (D117).
type Request struct {
	// Version is RequestVersion.
	Version int `json:"version"`
	// Dialect is the database's: postgres or sqlite.
	Dialect sqlmigrate.Dialect `json:"dialect"`
	// Documents are every schema document of the DB service, each as
	// `format --to=json` writes it, or development mode's General
	// documents, which lower to its tables (D117).
	Documents []json.RawMessage `json:"documents"`
	// Service names the DB service General documents lower into; empty
	// takes the name they share. Documents of a DB service must name it
	// when it is given.
	Service string `json:"service,omitempty"`
	// From is the model the database recorded, as
	// `superschematic-migrate status --model` prints it, or null for an
	// empty database. It is required, so a request that leaves it out by
	// mistake is not planned from an empty database.
	From json.RawMessage `json:"from"`
	// BehaviorImpact requests a separate review of rule changes. A SQL
	// model alone cannot reconstruct a previous Behavior configuration.
	BehaviorImpact bool              `json:"behaviorImpact,omitempty"`
	FromDocuments  []json.RawMessage `json:"fromDocuments,omitempty"`
	TimerSnapshot  *TimerSnapshot    `json:"timerSnapshot,omitempty"`
	// Renames are the renames the publish means, as --rename takes them
	// (purchase=order, order.total=order.amount).
	Renames []string `json:"renames,omitempty"`
	// FailOn are hazard classes, or all, whose hazards the response
	// refuses unless Allow names them, as --fail-on takes them.
	FailOn []string `json:"failOn,omitempty"`
	// Allow are hazard ids the publish allows, as --allow takes them.
	Allow []string `json:"allow,omitempty"`
	// Layout asks for the layout document a runtime handler serves the
	// documents' tables through (behaviorlayout.RuntimeOf) beside the
	// plan: a runtime environment records it next to the model the plan
	// takes the database to, since it has no generated code to read one
	// from (D117).
	Layout bool `json:"layout,omitempty"`
	// SQL holds optional outputs.sql settings (viewOwner, sourceSchema,
	// search) that a service directory's schema.config would supply.
	SQL *SQLConfig `json:"sql,omitempty"`
	// Sidecars holds optional registered sidecar documents keyed by
	// document name.
	Sidecars map[string]json.RawMessage `json:"sidecars,omitempty"`
	// CompositeDefaults holds optional platform default JSON values keyed
	// by target type name.
	CompositeDefaults map[string]json.RawMessage `json:"compositeDefaults,omitempty"`
	// Dependencies holds cross-service dependency schemas' documents keyed
	// by service name.
	Dependencies map[string][]json.RawMessage `json:"dependencies,omitempty"`
	// Readers holds reader services' schema documents (each entry is one
	// reader service's documents) whose @source views read the database's
	// tables.
	Readers [][]json.RawMessage `json:"readers,omitempty"`
	// Beside is the service a build made whose tables stand in the same
	// database (#1325): a document may point at one of its types.
	Beside *Beside `json:"beside,omitempty"`
	// DatabaseURL names a Postgres server whose role may create a database,
	// used to prepare Postgres @query declarations on the new model (D86).
	DatabaseURL string `json:"databaseUrl,omitempty"`
}

// Response answers a Request: the plan, with its hazards and the ids of
// those the request refuses, or the error that left it with none.
type Response struct {
	// Plan is the plan's canonical JSON, as --out writes it and
	// superschematic-migrate apply reads it.
	Plan json.RawMessage
	// Hazards are the plan's hazards in step order.
	Hazards []*sqlmigrate.Hazard
	// Refused are the ids of the hazards of a FailOn class that Allow does
	// not name, in step order.
	Refused []string
	// Layout is the layout document of the documents' tables, which a
	// request with layout asks for; nil otherwise.
	Layout         json.RawMessage
	BehaviorImpact *BehaviorImpact
	// Error says why there is no plan; empty when there is one.
	Error string
	// Sources are the places in the documents' formula sources (#1314)
	// Error speaks of, when type errors in them are why there is no plan:
	// a runtime environment refuses the field each is of.
	Sources []RefusedSource
}

// RefusedSource is a place in the source a formula field gives, and what
// the type checker says of it.
type RefusedSource struct {
	// Type and Field are the table and its formula field.
	Type  string `json:"type"`
	Field string `json:"field"`
	// Line and Column are 1-based, within the source.
	Line    int    `json:"line"`
	Column  int    `json:"column"`
	Message string `json:"message"`
}

// planned and refusal are a Response's two JSON forms.
type planned struct {
	Version        int                  `json:"version"`
	Plan           json.RawMessage      `json:"plan"`
	Hazards        []*sqlmigrate.Hazard `json:"hazards"`
	Refused        []string             `json:"refused"`
	Layout         json.RawMessage      `json:"layout,omitempty"`
	BehaviorImpact *BehaviorImpact      `json:"behaviorImpact,omitempty"`
}

type refusal struct {
	Version int             `json:"version"`
	Error   string          `json:"error"`
	Sources []RefusedSource `json:"sources,omitempty"`
}

// ErrorResponse is the response that says err left the request with no
// plan.
func ErrorResponse(err error) *Response {
	return &Response{Error: err.Error(), Sources: refusedSources(err)}
}

// refusedSources are the places in formula sources err reports, in its
// order.
func refusedSources(err error) []RefusedSource {
	switch err := err.(type) {
	case *verify.Diagnostic:
		if at := err.Source; at != nil {
			return []RefusedSource{{Type: at.Type, Field: at.Field, Line: at.Line, Column: at.Col, Message: at.Msg}}
		}
	case interface{ Unwrap() []error }:
		var out []RefusedSource
		for _, one := range err.Unwrap() {
			out = append(out, refusedSources(one)...)
		}
		return out
	case interface{ Unwrap() error }:
		return refusedSources(err.Unwrap())
	}
	return nil
}

// JSON writes the response as one line of JSON: version, plan, hazards,
// refused and any requested layout or Behavior review when it holds a plan,
// else version, error and any formula sources it speaks of. The plan's
// bytes are its canonical JSON, unescaped.
func (r *Response) JSON() ([]byte, error) {
	var value any = refusal{Version: RequestVersion, Error: r.Error, Sources: r.Sources}
	if r.Error == "" {
		hazards, refused := r.Hazards, r.Refused
		if hazards == nil {
			hazards = []*sqlmigrate.Hazard{}
		}
		if refused == nil {
			refused = []string{}
		}
		value = planned{Version: RequestVersion, Plan: r.Plan, Hazards: hazards, Refused: refused, Layout: r.Layout, BehaviorImpact: r.BehaviorImpact}
	}
	var b bytes.Buffer
	encoder := json.NewEncoder(&b)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

// ReadRequest decodes a request, refusing a member a request does not have,
// a second JSON value after it, and a version this compiler does not read.
func ReadRequest(r io.Reader) (*Request, error) {
	decoder := json.NewDecoder(r)
	decoder.DisallowUnknownFields()
	var req Request
	if err := decoder.Decode(&req); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, errors.New("the request is empty: want a JSON object with version, dialect, documents and from")
		}
		return nil, fmt.Errorf("not a plan request (%w)", err)
	}
	if decoder.More() {
		return nil, errors.New("not a plan request: more than one JSON value")
	}
	if req.Version != RequestVersion {
		return nil, fmt.Errorf("request version %d; this compiler reads version %d", req.Version, RequestVersion)
	}
	return &req, nil
}

// Answer plans what req asks for, with env's registry and naming. An error
// is a request the planner refuses: a dialect, model, rename, hazard class
// or hazard id it does not read, documents that are not one DB service's,
// or a change the diff cannot plan. A hazard the request does not allow is
// no error: the response lists it in Refused, and the caller refuses the
// publish.
func Answer(req *Request, env Env) (*Response, error) {
	switch req.Dialect {
	case sqlmigrate.Postgres, sqlmigrate.SQLite:
	case "":
		return nil, errors.New("the request names no dialect (dialect): want postgres or sqlite")
	default:
		return nil, fmt.Errorf("dialect %q: want postgres or sqlite", req.Dialect)
	}
	var from *sqlmigrate.Model
	switch trimmed := bytes.TrimSpace(req.From); {
	case len(trimmed) == 0:
		return nil, errors.New("the request names no model to plan from (from): give the model the database recorded, as superschematic-migrate status --model prints it, or null for an empty database")
	case string(trimmed) == "null":
	default:
		model, err := ReadModel(trimmed)
		if err != nil {
			return nil, fmt.Errorf("from: %w", err)
		}
		from = model
	}
	var renames []sqlmigrate.Rename
	for _, value := range req.Renames {
		rename, err := sqlmigrate.ParseRename(value)
		if err != nil {
			return nil, fmt.Errorf("renames: %w", err)
		}
		renames = append(renames, rename)
	}
	classes, err := ParseHazardClasses(req.FailOn)
	if err != nil {
		return nil, fmt.Errorf("failOn: %w", err)
	}
	for _, id := range req.Allow {
		if err := CheckHazardID(id); err != nil {
			return nil, fmt.Errorf("allow: %w", err)
		}
	}
	sources := make([]Source, len(req.Documents))
	for i, doc := range req.Documents {
		sources[i] = Source{Name: fmt.Sprintf("documents[%d]", i), Data: doc}
	}
	if req.Service != "" {
		env.Service = req.Service
	}
	// A request with a layout is a runtime environment's, whose handler runs
	// the sources.
	env.checkFormulas = req.Layout
	if req.SQL != nil {
		env.SQL = req.SQL
	}
	if len(req.Sidecars) > 0 {
		sidecars := maps.Clone(env.Sidecars)
		if sidecars == nil {
			sidecars = make(map[string]json.RawMessage, len(req.Sidecars))
		}
		maps.Copy(sidecars, req.Sidecars)
		env.Sidecars = sidecars
	}
	if len(req.CompositeDefaults) > 0 {
		defaults := maps.Clone(env.CompositeDefaults)
		if defaults == nil {
			defaults = make(map[string]json.RawMessage, len(req.CompositeDefaults))
		}
		maps.Copy(defaults, req.CompositeDefaults)
		env.CompositeDefaults = defaults
	}
	if len(req.Dependencies) > 0 {
		deps := maps.Clone(env.Dependencies)
		if deps == nil {
			deps = make(map[string][]Source, len(req.Dependencies))
		}
		for _, svc := range slices.Sorted(maps.Keys(req.Dependencies)) {
			rawDocs := req.Dependencies[svc]
			depSources := make([]Source, len(rawDocs))
			for i, doc := range rawDocs {
				depSources[i] = Source{Name: fmt.Sprintf("dependencies.%s[%d]", svc, i), Data: doc}
			}
			deps[svc] = depSources
		}
		env.Dependencies = deps
	}
	if len(req.Readers) > 0 {
		readers := append([][]Source(nil), env.Readers...)
		for i, rawDocs := range req.Readers {
			readerSources := make([]Source, len(rawDocs))
			for j, doc := range rawDocs {
				readerSources[j] = Source{Name: fmt.Sprintf("readers[%d][%d]", i, j), Data: doc}
			}
			readers = append(readers, readerSources)
		}
		env.Readers = readers
	}
	if req.Beside != nil {
		if env.Beside, err = besideOf(req.Beside); err != nil {
			return nil, err
		}
	}
	if req.DatabaseURL != "" && env.QueryCheck == nil {
		env.QueryCheck = &QueryCheck{DatabaseURL: req.DatabaseURL}
	}

	env = env.forPlan(req.Dialect)
	schema, plan, err := planDocuments(sources, from, req.Dialect, renames, env)
	if err != nil {
		return nil, err
	}
	canonical, err := plan.CanonicalJSON()
	if err != nil {
		return nil, err
	}
	response := &Response{Plan: canonical, Hazards: plan.Hazards()}
	for _, hazard := range plan.Unallowed(classes, req.Allow) {
		response.Refused = append(response.Refused, hazard.ID)
	}
	if req.Layout {
		if response.Layout, err = Layout(schema, req.Dialect, env); err != nil {
			return nil, err
		}
	}
	if req.BehaviorImpact || req.FromDocuments != nil || req.TimerSnapshot != nil {
		if from != nil && len(req.FromDocuments) == 0 {
			return nil, errors.New("behaviorImpact: give fromDocuments with the recorded model to compare previous Behavior configurations")
		}
		var before *ir.Schema
		if req.FromDocuments != nil {
			previous := make([]Source, len(req.FromDocuments))
			for i, doc := range req.FromDocuments {
				previous[i] = Source{Name: fmt.Sprintf("fromDocuments[%d]", i), Data: doc}
			}
			before, err = BehaviorBaseline(previous, from, env)
			if err != nil {
				return nil, fmt.Errorf("fromDocuments: %w", err)
			}
		}
		response.BehaviorImpact, err = CompareBehaviors(before, schema, renames, req.TimerSnapshot)
		if err != nil {
			return nil, fmt.Errorf("behaviorImpact: %w", err)
		}
	}
	return response, nil
}
