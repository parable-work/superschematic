package generator

import (
	"maps"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/rustrestgen"
	"github.com/parable-work/superschematic/internal/generator/tsrestgen"
	"github.com/parable-work/superschematic/internal/stack"
	ir "github.com/parable-work/superschematic/ir"
)

// serviceDatabases lists the named databases of svc in resolution order:
// authDb first, then the database dependencies in declaration order.
// A worker without an explicit database uses the first one.
func serviceDatabases(svc stack.Service) []string {
	var databases []string
	if svc.AuthDB != nil && svc.AuthDB.Name != "" {
		databases = append(databases, svc.AuthDB.Name)
	}
	for _, dep := range svc.Dependencies {
		if dep.Kind == ir.SchemaKindDB && dep.Name != "" {
			databases = append(databases, dep.Name)
		}
	}
	return databases
}

// runtimeQueues collects the queues the implementation check leaves to a
// generated server. Go checks declared workers of its primary database
// (authDb, otherwise the first DB). Rust and TypeScript check every DB.
func (r run) runtimeQueues(services []stack.Service, api, language string) map[string]bool {
	out := map[string]bool{}
	if r.Options.LoadDependency == nil {
		return out
	}
	for _, svc := range services {
		if svc.Name != api {
			continue
		}
		databases := serviceDatabases(svc)
		if language == APILanguageGo && len(databases) > 1 {
			databases = databases[:1]
		}
		for _, db := range databases {
			schema, err := r.Options.LoadDependency(db)
			if err != nil || schema == nil {
				// The API build reports missing dependencies.
				continue
			}
			switch language {
			case APILanguageGo:
				w := apigen.WiringOf(schema, false)
				for _, worker := range svc.Workers {
					td := schema.Types[worker.Queue]
					imports := td != nil && td.Imports != nil && td.Imports.Part == ir.ImportsPartWork
					if worker.BehaviorWorker == nil && (imports || w.RuntimeOf(worker.Queue) != "") {
						out[worker.Queue] = true
					}
				}
			case APILanguageRust:
				maps.Copy(out, rustrestgen.RuntimeQueues(schema))
				if work := schema.ImportsPart(ir.ImportsPartWork); work != nil {
					out[work.Name] = true
				}
			case APILanguageTypeScript:
				var deps tsrestgen.DepsInfo
				typeScriptRuntime(&deps, schema)
				// This check recognizes all declared mention queues, but
				// imports are handled by the API's importer plan.
				q := deps.RuntimeQueues()
				q.Mentions = deps.Routes.MentionQueues
				q.Imports = ""
				q.AddTo(out)
			}
		}
	}
	return out
}
