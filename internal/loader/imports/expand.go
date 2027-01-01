// Package imports expands a DB schema's @imports("<part>") declarations
// (#820) into ordinary table and queue fields before verification, sqlgen
// and ormgen run: the imports a database's importers run, their lines'
// results, and the queue whose messages each name a part of an import to
// settle.
package imports

import (
	"maps"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/loader/fielddef"
	ir "github.com/parable-work/superschematic/ir"
)

const (
	uuidScalar     = "Identity.UUID"
	dateTimeScalar = "Temporal.DateTime"
	jsonScalar     = "Generic.JSON"
)

// Expand adds the fields and indexes of every @imports class's part that the
// class does not declare itself. It returns the scalar names used, so the
// loader can hydrate them.
func Expand(schema *ir.Schema) []string {
	if !expand(schema.Types) {
		return nil
	}
	return fielddef.EnsureScalars(schema, []string{uuidScalar, dateTimeScalar, jsonScalar})
}

// ExpandExternal fills the @imports classes of another service's types map,
// whose names are qualified with their service.
func ExpandExternal(types map[string]*ir.TypeDef) {
	expand(types)
}

// Imports resolve the runs table by the service prefix in the map key.
func expand(types map[string]*ir.TypeDef) bool {
	names := slices.Sorted(maps.Keys(types))
	used := false
	for _, name := range names {
		td := types[name]
		if td == nil || td.Imports == nil {
			continue
		}
		service := name[:strings.LastIndex(name, ".")+1]
		runs := ""
		for _, other := range names {
			if held := types[other]; strings.HasPrefix(other, service) && held != nil && held.Imports != nil && held.Imports.Part == ir.ImportsPartRuns && held.Name != "" {
				runs = held.Name
				break
			}
		}
		fields, indexes := PartFields(td.Imports.Part, runs)
		if fielddef.Fill(td, ir.OriginImports, fields, indexes, fielddef.MergeDeclared) {
			used = true
		}
	}
	return used
}

// PartFields returns the fields and indexes of a part. runs is the name of
// the class that is @imports("runs"), which a line belongs to; a schema that
// declares none has a line with no run, and its checks say so.
func PartFields(part, runs string) ([]*ir.FieldDef, []ir.IndexDef) {
	switch part {
	case ir.ImportsPartRuns:
		return runFields()
	case ir.ImportsPartLines:
		return lineFields(runs)
	case ir.ImportsPartWork:
		return []*ir.FieldDef{
			fielddef.Required("importId", uuidScalar, "The import whose lines are settled."),
			fielddef.Required("part", "number", "Which part of its file: the first is 0."),
		}, nil
	}
	return nil, nil
}

func number(name, comment string) *ir.FieldDef {
	zero := "0"
	return fielddef.WithDefault(fielddef.Required(name, "number", comment), &zero)
}

func runFields() ([]*ir.FieldDef, []ir.IndexDef) {
	no := "false"
	caller := fielddef.Required("caller", jsonScalar, "Who started the import and what they might do then, as the worker reads it. A person who has lost any of it since runs with what they have left.")
	return []*ir.FieldDef{
		fielddef.Key(),
		fielddef.Required("importer", "string", "The @importer class the import is of."),
		fielddef.Required("state", "string", "uploading, queued, running, done, cancelled or failed."),
		fielddef.Required("existing", "string", "What a line does whose row exists: update or skip."),
		fielddef.WithDefault(fielddef.Required("dryRun", "boolean", "Whether each line is tried and nothing is kept."), &no),
		fielddef.Required("fileName", "string", "The file's name, as its sender wrote it."),
		fielddef.Optional("columns", jsonScalar, "The field each column of the file sets, by the column's name."),
		fielddef.Optional("ignoredColumns", jsonScalar, "The file's columns no field is read from."),
		number("lineCount", "How many lines the file holds."),
		number("partCount", "How many parts the file is kept in."),
		number("nextPart", "The part the worker settles next."),
		number("nextLine", "The first line of the file that is not settled."),
		number("created", "How many lines made a row."),
		number("updated", "How many lines changed a row."),
		number("skipped", "How many lines left a row that exists as it was."),
		number("refused", "How many lines were refused."),
		fielddef.Optional("problemCode", "string", "Why the import failed, for a program."),
		fielddef.Optional("problemDetail", "string", "Why the import failed, for a person."),
		fielddef.Required("startedBy", "string", "The id of the person who started the import, and whom it acts as."),
		caller,
		fielddef.Optional("requestKey", "string", "The Idempotency-Key the import was started with: a repeat of the request answers this import."),
		fielddef.Optional("requestDigest", "string", "The SHA-256 of the file and what was asked of it, which a repeat under the key must match."),
		fielddef.WithDefault(fielddef.Required("filesKept", "boolean", "Whether the bucket still holds the file's parts."), &no),
		fielddef.WithDefault(fielddef.Required("createdAt", dateTimeScalar, "When the import was started."), fielddef.Now()),
		fielddef.WithDefault(fielddef.Required("movedAt", dateTimeScalar, "When the import last moved on."), fielddef.Now()),
		fielddef.Optional("startedAt", dateTimeScalar, "When its first line was settled."),
		fielddef.Optional("finishedAt", dateTimeScalar, "When it was done, was cancelled or failed."),
	}, []ir.IndexDef{
		{Name: "started_by", Keys: ir.IndexKeys("importer", "startedBy", "createdAt")},
		{Name: "request", Keys: ir.IndexKeys("importer", "startedBy", "requestKey"), Unique: true},
	}
}

func lineFields(runs string) ([]*ir.FieldDef, []ir.IndexDef) {
	run := &ir.FieldDef{
		Name: "run", Comment: "The import the line is of.", Required: true,
		TypeRef: ir.TypeRef{Name: runs}, Relation: &ir.RelationDef{Type: runs, OnDelete: "CASCADE"},
	}
	fields := []*ir.FieldDef{
		fielddef.Key(),
		run,
		fielddef.Required("importer", "string", "The @importer class the import is of."),
		fielddef.Required("startedBy", "string", "The id of the person who started the import."),
		fielddef.Required("line", "number", "The line of the file, the first being 1."),
		fielddef.Required("outcome", "string", "created, updated, skipped or refused."),
		fielddef.Optional("rowId", "string", "The key of the row the line made, changed or left as it was."),
		fielddef.Optional("status", "number", "The HTTP status the row's own request would have been refused with."),
		fielddef.Optional("code", "string", "Why the line was refused, for a program."),
		fielddef.Optional("detail", "string", "Why the line was refused, for a person."),
		fielddef.Optional("errors", jsonScalar, "The line's field errors, by path."),
	}
	return fields, []ir.IndexDef{{Name: "run_line", Keys: ir.IndexKeys("run", "line"), Unique: true}}
}
