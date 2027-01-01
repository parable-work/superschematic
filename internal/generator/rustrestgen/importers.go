package rustrestgen

import (
	"fmt"
	"slices"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/rustgen"
	"github.com/parable-work/superschematic/internal/generator/rustutil"
	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	ir "github.com/parable-work/superschematic/ir"
)

// The importers of an API (#820), as its Rust crate holds them:
// src/importers.rs has the plan of its @importer classes, what their worker
// runs for a line and importers, which builds the HTTP runtime's Imports
// over Deps and Handlers. The router's start and cancel routes,
// Implementations.imports, and a @worker of the @imports("work") queue run
// through one.

// ImportersFile is the file of an API crate that builds its importers.
const ImportersFile = "importers.rs"

// RuntimeImports is the Runtime of a worker of the @imports("work") queue,
// whose handler settles the lines of a part of an import.
const RuntimeImports = sqlutil.RuntimeImports

// ImportersInfo is what src/importers.rs holds.
type ImportersInfo struct {
	// Plan is the plan (importplan.Plan) as the runtimes read it, a Rust
	// raw string literal.
	Plan string
	// Queue is the @imports("work") class.
	Queue string
	// Buckets are the Bucket services the importers name.
	Buckets []string
	// Sets are the importers, in declaration order.
	Sets []ImporterSet
}

// ImporterSet is one @importer class: the read its routes answer with, how
// its start's fields are read, and the operations of a line, each a runtime
// TableOperation as a raw string literal and the input its body is read as.
type ImporterSet struct {
	Name    string
	Get     EndpointInfo
	Start   *InputInfo
	Uploads []UploadFieldInfo

	Read   string
	Find   *InputInfo
	Create *ImporterWrite
	Update *ImporterWrite
}

// ImporterWrite is a create or an update a line runs.
type ImporterWrite struct {
	Operation string
	Input     *InputInfo
}

// ImportRoute is an importer's start or cancel as the router mounts it, run
// by the runtime's Imports. The implementation has no method for it.
type ImportRoute struct {
	// Set is the @importer class, and Kind ir.ImportOperationStart or
	// ir.ImportOperationCancel.
	Set, Kind string
}

// Starts reports whether the route starts an import. It reads its own body.
func (r *ImportRoute) Starts() bool { return r != nil && r.Kind == ir.ImportOperationStart }

// QueueConst is the constant of the database's Rust types that holds the
// queue's descriptor.
func (i *ImportersInfo) QueueConst() string { return rustgen.QueueConst(i.Queue) }

// HasImporters reports whether the API declares an @importer class.
func (o *APIOutput) HasImporters() bool { return o.Importers != nil }

// ImportsWork reports whether queue is the @imports("work") queue of the
// API's importers.
func (o *APIOutput) ImportsWork(queue string) bool {
	return o.Importers != nil && queue != "" && o.Importers.Queue == queue
}

// importRoute reads an importer's start or cancel. A start's arguments are
// its importer's, which importersOf reads, and a cancel's the path's.
func (b *builder) importRoute(ep apigen.EndpointInfo, info *EndpointInfo) error {
	op := ep.ImportOperation()
	set := operationSetOf(b.schema, ep.Operation)
	if set == nil || set.Importer == nil {
		return fmt.Errorf("rustrestgen: %s.%s is an importer's route (#820) of no @importer class; load the schema before generating", info.Namespace, info.Name)
	}
	info.Import = &ImportRoute{Set: set.Name, Kind: op.Kind}
	if info.Import.Starts() {
		output, err := b.outputType(ep.OutputType, 0)
		info.OutputRustType = output
		return err
	}
	return b.params(ep, info)
}

// importersOf reads the importers of the API, their rows through a builder
// whose patterns and specs are nobody's: the worker reads a line's values
// as a body, never as a path.
func (o *APIOutput) importersOf(b *builder, api *apigen.APIOutput, opts Options) error {
	if len(api.ImporterRows) == 0 {
		return nil
	}
	if opts.Importers == nil {
		return fmt.Errorf("rustrestgen: %s has @importer classes (#820), and Options.Importers holds no plan of them", o.SchemaName)
	}
	document, err := opts.Importers.JSON()
	if err != nil {
		return fmt.Errorf("rustrestgen: %w", err)
	}
	own := newBuilder(b.schema, opts)
	info := &ImportersInfo{Plan: rustutil.RawString(document), Queue: opts.Importers.Queue, Buckets: opts.Importers.Buckets()}
	for _, rows := range api.ImporterRows {
		set, err := o.importerSet(own, api, rows, opts)
		if err != nil {
			return err
		}
		info.Sets = append(info.Sets, *set)
	}
	for name, crate := range own.depCrates {
		b.depCrates[name] = crate
	}
	o.Importers = info
	return nil
}

func (o *APIOutput) importerSet(b *builder, api *apigen.APIOutput, rows apigen.ImporterRows, opts Options) (*ImporterSet, error) {
	set := &ImporterSet{Name: rows.Set}
	for _, start := range api.Endpoints {
		op := start.ImportOperation()
		if op == nil || op.Kind != ir.ImportOperationStart || start.Namespace != rows.Read.Namespace {
			continue
		}
		read := endpointInfo(start, false)
		if err := b.params(start, &read); err != nil {
			return nil, err
		}
		set.Start, set.Uploads = read.Input, read.Uploads
		for i := range o.Endpoints {
			if o.Endpoints[i].Namespace == read.Namespace && o.Endpoints[i].Name == op.Read && o.Endpoints[i].Table != nil {
				o.Endpoints[i].Imported = true
				set.Get = o.Endpoints[i]
			}
		}
	}
	if set.Get.Table == nil || set.Start == nil {
		return nil, fmt.Errorf("rustrestgen: %s's @importer %s serves no start, or no read of an import; load the schema before generating", o.SchemaName, rows.Set)
	}
	operation := func(endpoint *apigen.EndpointInfo) (*ImporterWrite, error) {
		info := endpointInfo(*endpoint, false)
		if err := b.params(*endpoint, &info); err != nil {
			return nil, err
		}
		if endpoint == rows.Find {
			return &ImporterWrite{Input: info.Input}, nil
		}
		table, unserved, err := tableInfo(b.schema, o.databases, opts.AuthDB, *endpoint, info)
		if err != nil {
			return nil, err
		}
		if table == nil {
			return nil, fmt.Errorf("rustrestgen: the Rust server cannot run what the @importer class %s (#820) does for a line: %s", rows.Set, unserved)
		}
		return &ImporterWrite{Operation: table.Literal, Input: info.Input}, nil
	}
	read, err := operation(rows.Read)
	if err != nil {
		return nil, err
	}
	find, err := operation(rows.Find)
	if err != nil {
		return nil, err
	}
	set.Read, set.Find = read.Operation, find.Input
	if set.Create, err = operation(rows.Create); err != nil {
		return nil, err
	}
	if rows.Update != nil {
		set.Update, err = operation(rows.Update)
	}
	return set, err
}

// ImporterBucketFields are the members of Deps that hold the importers'
// buckets, by their services.
func (o *APIOutput) ImporterBucketFields() []DepsBucket {
	if o.Importers == nil || o.Deps == nil {
		return nil
	}
	return slices.DeleteFunc(slices.Clone(o.Deps.Buckets), func(b DepsBucket) bool {
		return !slices.Contains(o.Importers.Buckets, b.Service)
	})
}

// checkImporterDeps refuses deps for an API with importers when they hold
// no database, or no plain bucket for each.
func (o *APIOutput) checkImporterDeps() error {
	if o.Importers == nil {
		return nil
	}
	if o.Deps.Database == "" || o.Deps.DatabaseTypesCrate == "" {
		return fmt.Errorf("rustrestgen: %s's @importer classes (#820) run through the repositories of its database's Rust types, and its Deps names none; enable outputs.types.rust in its database's config", o.SchemaName)
	}
	for _, service := range o.Importers.Buckets {
		at := slices.IndexFunc(o.Deps.Buckets, func(b DepsBucket) bool { return b.Service == service })
		if at < 0 {
			return fmt.Errorf("rustrestgen: %s's @importer classes (#820) keep their files in the bucket %s, and Deps holds no member for it: list %s in the API's buckets", o.SchemaName, service, service)
		}
		if o.Deps.Buckets[at].ContentAddressed {
			return fmt.Errorf("rustrestgen: %s's @importer classes (#820) keep their files in %s until their lines are settled, and it is content-addressed, so nothing deletes them; name another bucket", o.SchemaName, service)
		}
	}
	return nil
}
