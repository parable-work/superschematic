package tsrestgen

import (
	"fmt"
	"slices"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/importplan"
	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	"github.com/parable-work/superschematic/internal/generator/tsgen"
)

// The importers of an API (#820), as its TypeScript package holds them:
// importers.ts has the plan of its @importer classes, what their worker runs
// for a line and importersOf, which builds the runtime's Imports over Deps.
// The router's start and cancel routes, RouterOptions.imports, and a @worker
// of the @imports("work") queue run through one.

// ImportersFile is the module of the API package that builds its importers,
// which index.ts exports.
const ImportersFile = "importers.ts"

// WorkerImports is a worker of the @imports("work") queue, whose handler
// settles the lines of a part of an import.
const WorkerImports = sqlutil.RuntimeImports

// ImportersInfo is what importers.ts holds.
type ImportersInfo struct {
	// Plan is the plan (importplan.Plan) as the runtimes read it.
	Plan string
	// Queue is the @imports("work") class.
	Queue string
	// Buckets are the Bucket services the importers name.
	Buckets []string
	// Sets are the importers, in declaration order.
	Sets []ImporterSet

	// ValidatorImports and StateMachineImports are what the operations of
	// the rows import.
	ValidatorImports    []PackageImport
	StateMachineImports []PackageImport
}

// ImporterSet is one @importer class: the read its routes answer with, and
// the operations of a line.
type ImporterSet struct {
	Name                       string
	Get                        *TableRoute
	Read, Find, Create, Update *EndpointInfo
}

// QueueConst is the name the database's types export the queue's definition
// as.
func (i *ImportersInfo) QueueConst() string { return tsgen.QueueConst(i.Queue) }

// HasImporters reports whether the API declares an @importer class.
func (o *APIOutput) HasImporters() bool { return o.Importers != nil }

// importersOf reads the importers of the API, their rows through a builder
// whose imports are importers.ts's alone.
func (o *APIOutput) importersOf(b *builder, api *apigen.APIOutput, plan *importplan.Plan) error {
	if len(api.ImporterRows) == 0 {
		return nil
	}
	if plan == nil {
		return fmt.Errorf("tsrestgen: %s has @importer classes (#820), and Options.Importers holds no plan of them", o.SchemaName)
	}
	document, err := plan.JSON()
	if err != nil {
		return fmt.Errorf("tsrestgen: %w", err)
	}
	own := newBuilder(b.schema, b.opts)
	info := &ImportersInfo{Plan: document, Queue: plan.Queue, Buckets: plan.Buckets()}
	for _, rows := range api.ImporterRows {
		set := ImporterSet{Name: rows.Set}
		for _, endpoint := range o.Endpoints {
			if endpoint.Import != nil && endpoint.Import.Set == rows.Set {
				set.Get = o.tableRouteOf(endpoint.Namespace, endpoint.Import.Read)
			}
		}
		if set.Get == nil {
			return fmt.Errorf("tsrestgen: %s's @importer %s serves no read of an import; load the schema before generating", o.SchemaName, rows.Set)
		}
		for _, row := range []struct {
			endpoint *apigen.EndpointInfo
			into     **EndpointInfo
		}{{rows.Read, &set.Read}, {rows.Create, &set.Create}, {rows.Update, &set.Update}} {
			if row.endpoint == nil {
				continue
			}
			built, err := own.tableEndpoint(*row.endpoint, row.endpoint.Operation.TableOperation)
			if err != nil {
				return err
			}
			*row.into = &built
		}
		find, err := own.endpoint(*rows.Find)
		if err != nil {
			return err
		}
		set.Find = &find
		info.Sets = append(info.Sets, set)
	}
	info.ValidatorImports = own.packageImports(own.validatorImports)
	info.StateMachineImports = own.packageImports(own.stateMachineImports)
	o.Importers = info
	return nil
}

func (o *APIOutput) tableRouteOf(namespace, name string) *TableRoute {
	for _, endpoint := range o.Endpoints {
		if endpoint.Namespace == namespace && endpoint.Name == name {
			return endpoint.Table
		}
	}
	return nil
}

// ImporterBucketFields are the members of Deps that hold the importers'
// buckets, by their services.
func (o *APIOutput) ImporterBucketFields() []DepsBucket {
	var out []DepsBucket
	if o.Importers == nil {
		return nil
	}
	for _, service := range o.Importers.Buckets {
		for _, held := range o.Deps.Buckets {
			if held.Service == service {
				out = append(out, held)
			}
		}
	}
	return out
}

// checkImporterDeps refuses deps for an API with importers when they hold no
// repositories, or no plain bucket for each.
func (o *APIOutput) checkImporterDeps(deps DepsInfo) error {
	if o.Importers == nil {
		return nil
	}
	if !depsORM(deps) {
		return fmt.Errorf("tsrestgen: %s's @importer classes (#820) run through Deps.orm, the repositories its database's TypeScript types export; enable outputs.types.typescript in %s's config", o.SchemaName, deps.Database)
	}
	for _, service := range o.Importers.Buckets {
		at := slices.IndexFunc(deps.Buckets, func(b DepsBucket) bool { return b.Service == service })
		if at < 0 {
			return fmt.Errorf("tsrestgen: %s's @importer classes (#820) keep their files in the bucket %s, and Deps holds no member for it: list %s in the API's buckets", o.SchemaName, service, service)
		}
		if deps.Buckets[at].ContentAddressed {
			return fmt.Errorf("tsrestgen: %s's @importer classes (#820) keep their files in %s until their lines are settled, and it is content-addressed, so nothing deletes them; name another bucket", o.SchemaName, service)
		}
	}
	return nil
}

// ImportRoute is an importer's start or cancel (#820) as the router mounts
// it, run by the runtime's Imports.
type ImportRoute struct {
	// Set is the @importer class, and Kind ir.ImportOperationStart or
	// ir.ImportOperationCancel.
	Set, Kind string
	// Read is the set's operation that reads one import.
	Read string
}

// Starts reports whether the route starts an import. It reads its own body.
func (r *ImportRoute) Starts() bool { return r.Kind == "start" }

// importEndpoint is an importer's start or cancel as the router mounts it.
// The implementation has no method for it.
func (b *builder) importEndpoint(ep apigen.EndpointInfo) (EndpointInfo, error) {
	own := newBuilder(b.schema, b.opts)
	endpoint, err := own.endpoint(ep)
	if err != nil {
		return endpoint, err
	}
	op := ep.ImportOperation()
	endpoint.Import = &ImportRoute{Set: behaviorSet(b.schema, ep.Operation), Kind: op.Kind, Read: op.Read}
	for pkg, symbols := range own.validatorImports {
		for symbol := range symbols {
			b.addImport(b.validatorImports, pkg, symbol)
		}
	}
	return endpoint, nil
}
